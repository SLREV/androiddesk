package desk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultRugCheckBaseURL = "https://api.rugcheck.xyz"
	MinLPLockedSafePct     = 90.0
	maxRugCheckHTTPBytes   = 8 << 20 // 8 MiB: liquid Solana RugCheck /report JSON often exceeds 1 MiB
)

func parseJSONFloat64(raw json.RawMessage) float64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	s = strings.Trim(s, `"`)
	if v, err := strconv.ParseFloat(s, 64); err == nil && isFinite(v) && v >= 0 {
		return v
	}
	if bf, _, err := big.ParseFloat(s, 10, 128, big.ToNearestEven); err == nil {
		if v, _ := bf.Float64(); isFinite(v) && v >= 0 {
			return v
		}
	}
	return 0
}

func parseJSONString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if len(s) < 2 || s[0] != '"' {
		return ""
	}
	var out string
	if json.Unmarshal(raw, &out) == nil {
		return strings.TrimSpace(out)
	}
	return ""
}

type onChainMintInfo struct {
	MintRevoked   bool
	FreezeRevoked bool
	SupplyRaw     *big.Int
	Decimals      int
}

type rugCheckSafety struct {
	Rugged     bool
	LPSafe     bool
	Top10Pct   float64
	DevPct     float64
	BundledPct float64
}

// GetMintSafetyOnChainContext verifies standard SPL Token ownership, mint/freeze authority
// revocation, and positive supply directly against SOLANA_RPC_URL.
func (w *WalletClient) GetMintSafetyOnChainContext(ctx context.Context, mint string) (onChainMintInfo, error) {
	if !isValidSolanaMint(mint) {
		return onChainMintInfo{}, errors.New("invalid mint address")
	}
	raw, err := w.rpcCallContext(ctx, "getAccountInfo", []any{
		mint,
		map[string]any{"encoding": "jsonParsed", "commitment": "confirmed"},
	})
	if err != nil {
		return onChainMintInfo{}, err
	}
	var res struct {
		Value *struct {
			Owner string `json:"owner"`
			Data  struct {
				Program string `json:"program"`
				Parsed  struct {
					Type string `json:"type"`
					Info struct {
						MintAuthority   *string `json:"mintAuthority"`
						FreezeAuthority *string `json:"freezeAuthority"`
						Supply          string  `json:"supply"`
						Decimals        int     `json:"decimals"`
					} `json:"info"`
				} `json:"parsed"`
			} `json:"data"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Value == nil {
		return onChainMintInfo{}, errors.New("mint account not found")
	}
	// Require classic SPL Token program (rejects Token-2022 transfer-hook / permanent-delegate risks).
	if res.Value.Owner != TokenProgramID {
		return onChainMintInfo{}, errors.New("unsupported token program (non-SPL Token)")
	}
	if res.Value.Data.Parsed.Type != "mint" {
		return onChainMintInfo{}, errors.New("account is not an SPL mint")
	}
	supply, ok := new(big.Int).SetString(strings.TrimSpace(res.Value.Data.Parsed.Info.Supply), 10)
	if !ok || supply.Sign() <= 0 {
		return onChainMintInfo{}, errors.New("invalid token supply")
	}
	mintRevoked := res.Value.Data.Parsed.Info.MintAuthority == nil || strings.TrimSpace(*res.Value.Data.Parsed.Info.MintAuthority) == ""
	freezeRevoked := res.Value.Data.Parsed.Info.FreezeAuthority == nil || strings.TrimSpace(*res.Value.Data.Parsed.Info.FreezeAuthority) == ""
	return onChainMintInfo{
		MintRevoked:   mintRevoked,
		FreezeRevoked: freezeRevoked,
		SupplyRaw:     supply,
		Decimals:      res.Value.Data.Parsed.Info.Decimals,
	}, nil
}

func (c *Crew) fetchRugCheckReportContext(ctx context.Context, mint string, supplyRaw *big.Int) (rugCheckSafety, error) {
	c.mu.RLock()
	baseURL := DefaultRugCheckBaseURL
	if c.cfg != nil && strings.TrimSpace(c.cfg.RugCheckBaseURL) != "" {
		baseURL = strings.TrimSpace(c.cfg.RugCheckBaseURL)
	}
	httpClient := c.httpClient
	c.mu.RUnlock()

	u, err := ValidateHTTPSURL(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return rugCheckSafety{}, err
	}
	basePath := strings.TrimRight(u.Path, "/")
	if basePath == "" {
		u.Path = "/v1/tokens/" + url.PathEscape(mint) + "/report"
	} else {
		u.Path = basePath + "/" + url.PathEscape(mint) + "/report"
	}

	if httpClient == nil {
		return rugCheckSafety{}, errors.New("http client unavailable")
	}
	var resp *http.Response
	for attempt := 0; attempt < 2; attempt++ {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if reqErr != nil {
			return rugCheckSafety{}, reqErr
		}
		setStandardJSONHeaders(req)
		resp, err = httpClient.Do(req)
		if err == nil {
			if resp.StatusCode >= 500 && attempt == 0 {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				select {
				case <-ctx.Done():
					return rugCheckSafety{}, errors.New(sanitizeNetworkError(ctx.Err()))
				case <-time.After(300 * time.Millisecond):
				}
				continue
			}
			break
		}
		if attempt == 0 && isTransientNetworkError(ctx, err) {
			select {
			case <-ctx.Done():
				return rugCheckSafety{}, errors.New(sanitizeNetworkError(ctx.Err()))
			case <-time.After(300 * time.Millisecond):
			}
			continue
		}
		return rugCheckSafety{}, errors.New(sanitizeNetworkError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return rugCheckSafety{}, errors.New("rugcheck HTTP 429 (rate limit)")
	}
	if resp.StatusCode != http.StatusOK {
		return rugCheckSafety{}, fmt.Errorf("rugcheck HTTP %d", resp.StatusCode)
	}

	var report struct {
		Rugged         bool            `json:"rugged"`
		Creator        json.RawMessage `json:"creator"`
		CreatorBalance json.RawMessage `json:"creatorBalance"`
		LPLockedPct    json.RawMessage `json:"lpLockedPct"`
		Token          struct {
			Supply json.RawMessage `json:"supply"`
		} `json:"token"`
		Markets []struct {
			Pubkey        string `json:"pubkey"`
			MintLP        string `json:"mintLP"`
			MintLPAccount string `json:"mintLPAccount"`
			LiquidityA    string `json:"liquidityA"`
			LiquidityB    string `json:"liquidityB"`
			LP            struct {
				LPLockedPct json.RawMessage `json:"lpLockedPct"`
				LPBurnedPct json.RawMessage `json:"lpBurnedPct"`
				LPLockedUSD json.RawMessage `json:"lpLockedUSD"`
				BaseUSD     json.RawMessage `json:"baseUSD"`
				QuoteUSD    json.RawMessage `json:"quoteUSD"`
				// Real RugCheck returns numeric token amounts for base/quote (f64),
				// while some mocks/legacy payloads send vault addresses as strings.
				Base  json.RawMessage `json:"base"`
				Quote json.RawMessage `json:"quote"`
			} `json:"lp"`
		} `json:"markets"`
		TopHolders []struct {
			Address string          `json:"address"`
			Owner   string          `json:"owner"`
			Pct     json.RawMessage `json:"pct"`
			Insider bool            `json:"insider"`
		} `json:"topHolders"`
		KnownAccounts map[string]struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"knownAccounts"`
		InsiderNetworks json.RawMessage `json:"insiderNetworks"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRugCheckHTTPBytes)).Decode(&report); err != nil {
		return rugCheckSafety{}, fmt.Errorf("rugcheck decode: %w", err)
	}
	if report.Rugged {
		return rugCheckSafety{Rugged: true}, nil
	}
	if len(report.Markets) == 0 || len(report.TopHolders) == 0 {
		return rugCheckSafety{}, errors.New("incomplete rugcheck market/holder report")
	}

	creatorAddr := parseJSONString(report.Creator)
	excluded := map[string]bool{}
	maxLPLocked := parseJSONFloat64(report.LPLockedPct)
	for _, m := range report.Markets {
		for _, addr := range []string{
			m.Pubkey, m.MintLP, m.MintLPAccount, m.LiquidityA, m.LiquidityB,
			parseJSONString(m.LP.Base), parseJSONString(m.LP.Quote),
		} {
			if addr != "" {
				excluded[addr] = true
			}
		}
		if lpPct := parseJSONFloat64(m.LP.LPLockedPct); lpPct > maxLPLocked {
			maxLPLocked = lpPct
		}
		if burnPct := parseJSONFloat64(m.LP.LPBurnedPct); burnPct > maxLPLocked {
			maxLPLocked = burnPct
		}
		totalPoolUSD := parseJSONFloat64(m.LP.BaseUSD) + parseJSONFloat64(m.LP.QuoteUSD)
		lpLockedUSD := parseJSONFloat64(m.LP.LPLockedUSD)
		if lpLockedUSD > 0 && totalPoolUSD > 0 {
			derivedPct := (lpLockedUSD / totalPoolUSD) * 100.0
			if isFinite(derivedPct) && derivedPct > maxLPLocked {
				maxLPLocked = derivedPct
			}
		}
	}
	for addr, ka := range report.KnownAccounts {
		t := strings.ToUpper(strings.TrimSpace(ka.Type))
		if t == "AMM" || t == "LOCKER" || t == "BURN" || t == "POOL" || t == "CREATOR_VAULT" || t == "BONDING_CURVE" {
			excluded[addr] = true
		}
	}

	top10Pct := 0.0
	bundledPct := 0.0
	devPct := 0.0
	counted := 0
	for _, h := range report.TopHolders {
		pct := parseJSONFloat64(h.Pct)
		if excluded[h.Address] || excluded[h.Owner] {
			continue
		}
		if counted < 10 {
			top10Pct += pct
			counted++
		}
		if h.Insider {
			bundledPct += pct
		}
		if creatorAddr != "" && (h.Owner == creatorAddr || h.Address == creatorAddr) && pct > devPct {
			devPct = pct
		}
	}
	if counted == 0 {
		return rugCheckSafety{}, errors.New("no non-AMM holders reported")
	}

	if len(report.InsiderNetworks) > 0 {
		var nets []struct {
			TokenPercentage json.RawMessage `json:"tokenPercentage"`
		}
		if json.Unmarshal(report.InsiderNetworks, &nets) == nil {
			for _, net := range nets {
				if p := parseJSONFloat64(net.TokenPercentage); p > bundledPct {
					bundledPct = p
				}
			}
		}
	}

	// Derive dev% from creatorBalance / supply if higher than topHolders figure.
	creatorBal := parseJSONFloat64(report.CreatorBalance)
	if creatorBal > 0 {
		var denom float64
		if supplyRaw != nil && supplyRaw.Sign() > 0 {
			denom, _ = new(big.Float).SetInt(supplyRaw).Float64()
		} else {
			denom = parseJSONFloat64(report.Token.Supply)
		}
		if denom > 0 {
			calcDev := (creatorBal / denom) * 100.0
			if isFinite(calcDev) && calcDev > devPct {
				devPct = calcDev
			}
		}
	}

	minLP := MinLPLockedSafePct
	c.mu.RLock()
	if c.cfg != nil && isFinite(c.cfg.MinLPLockedPct) && c.cfg.MinLPLockedPct >= MinAllowedLPLockedPct {
		minLP = c.cfg.MinLPLockedPct
	}
	c.mu.RUnlock()

	return rugCheckSafety{
		Rugged:     false,
		LPSafe:     maxLPLocked >= minLP,
		Top10Pct:   round2(top10Pct),
		DevPct:     round2(devPct),
		BundledPct: round2(bundledPct),
	}, nil
}

// enrichTokenSafetyContext verifies token safety on-chain (Solana RPC) and via RugCheck HTTPS API.
// It fails closed: DataComplete is set true only when all verification checks succeed.
func (c *Crew) enrichTokenSafetyContext(ctx context.Context, tc *TokenCandidate) error {
	if tc == nil {
		return errors.New("nil candidate")
	}
	tc.DataComplete = false
	tc.SafetyErr = ""
	c.mu.RLock()
	wallet := c.wallet
	rpcURL := ""
	if c.cfg != nil {
		rpcURL = c.cfg.SolanaRPCURL
	}
	c.mu.RUnlock()

	if wallet == nil || strings.TrimSpace(rpcURL) == "" {
		err := errors.New("SOLANA_RPC_URL belum diset")
		tc.SafetyErr = err.Error()
		return err
	}
	mintInfo, err := wallet.GetMintSafetyOnChainContext(ctx, tc.Mint)
	if err != nil {
		tc.SafetyErr = err.Error()
		return err
	}
	rug, err := c.fetchRugCheckReportContext(ctx, tc.Mint, mintInfo.SupplyRaw)
	if err != nil {
		tc.SafetyErr = err.Error()
		return err
	}
	if rug.Rugged {
		err := errors.New("token ditandai rugged oleh RugCheck")
		tc.SafetyErr = err.Error()
		return err
	}

	tc.MintRevoked = mintInfo.MintRevoked
	tc.FreezeRevoked = mintInfo.FreezeRevoked
	tc.LPSafe = rug.LPSafe
	tc.Top10Pct = rug.Top10Pct
	tc.DevPct = rug.DevPct
	tc.BundledPct = rug.BundledPct
	tc.DataComplete = true
	tc.SafetyErr = ""
	return nil
}
