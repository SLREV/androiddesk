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

// Strictly benign Token-2022 metadata/group extensions. Dangerous extensions
// (transferHook, permanentDelegate, transferFeeConfig, defaultAccountState,
// nonTransferable, mintCloseAuthority, confidentialTransfer*, etc.) are always blocked.
var allowedToken2022Extensions = map[string]bool{
	"metadataPointer":    true,
	"tokenMetadata":      true,
	"groupPointer":       true,
	"groupMemberPointer": true,
	"tokenGroup":         true,
	"tokenGroupMember":   true,
}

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

func parseJSONBool(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	if s == "true" {
		return true
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	return false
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
// revocation, and positive supply directly against SOLANA_RPC_URL (rejects Token-2022 by default).
func (w *WalletClient) GetMintSafetyOnChainContext(ctx context.Context, mint string) (onChainMintInfo, error) {
	return w.GetMintSafetyOnChainWithOptsContext(ctx, mint, false)
}

// GetMintSafetyOnChainWithOptsContext verifies SPL Token (or strictly metadata-only Token-2022
// when allowSafeToken2022 is true) ownership, mint/freeze revocation, and positive supply on-chain.
func (w *WalletClient) GetMintSafetyOnChainWithOptsContext(ctx context.Context, mint string, allowSafeToken2022 bool) (onChainMintInfo, error) {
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
						Extensions      []struct {
							Extension string `json:"extension"`
						} `json:"extensions"`
					} `json:"info"`
				} `json:"parsed"`
			} `json:"data"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Value == nil {
		return onChainMintInfo{}, errors.New("mint account not found")
	}
	switch res.Value.Owner {
	case TokenProgramID:
		// Classic SPL Token program.
	case Token2022ProgramID:
		if !allowSafeToken2022 {
			return onChainMintInfo{}, errors.New("unsupported token program (Token-2022 — aktifkan di Pengaturan jika ingin cek ekstensi aman)")
		}
		for _, ext := range res.Value.Data.Parsed.Info.Extensions {
			name := strings.TrimSpace(ext.Extension)
			if name == "" || !allowedToken2022Extensions[name] {
				if name == "" {
					name = "unknown"
				}
				return onChainMintInfo{}, fmt.Errorf("unsupported token program (Token-2022 unsafe extension: %s)", name)
			}
		}
	default:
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

	// Decode dynamically into map[string]json.RawMessage so real RugCheck schema quirks
	// (e.g. numeric lp.base/quote, object mintLPAccount/liquidityAAccount, null arrays)
	// can never crash JSON unmarshaling.
	var rawReport map[string]json.RawMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRugCheckHTTPBytes)).Decode(&rawReport); err != nil {
		return rugCheckSafety{}, fmt.Errorf("rugcheck decode: %w", err)
	}
	if parseJSONBool(rawReport["rugged"]) {
		return rugCheckSafety{Rugged: true}, nil
	}

	var markets []map[string]json.RawMessage
	if len(rawReport["markets"]) > 0 {
		_ = json.Unmarshal(rawReport["markets"], &markets)
	}
	var topHolders []map[string]json.RawMessage
	if len(rawReport["topHolders"]) > 0 {
		_ = json.Unmarshal(rawReport["topHolders"], &topHolders)
	}
	if len(markets) == 0 {
		return rugCheckSafety{}, errors.New("incomplete rugcheck market report")
	}
	if len(topHolders) == 0 {
		return rugCheckSafety{}, errors.New("incomplete rugcheck holder report")
	}

	creatorAddr := parseJSONString(rawReport["creator"])
	excluded := map[string]bool{}
	maxLPLocked := parseJSONFloat64(rawReport["lpLockedPct"])

	for _, m := range markets {
		for _, key := range []string{"pubkey", "mintLP", "liquidityA", "liquidityB"} {
			if addr := parseJSONString(m[key]); addr != "" {
				excluded[addr] = true
			}
		}
		if len(m["lp"]) > 0 {
			var lp map[string]json.RawMessage
			if json.Unmarshal(m["lp"], &lp) == nil {
				// Real RugCheck sends numeric amounts for base/quote, while legacy mocks send address strings.
				for _, key := range []string{"base", "quote"} {
					if addr := parseJSONString(lp[key]); addr != "" {
						excluded[addr] = true
					}
				}
				if lpPct := parseJSONFloat64(lp["lpLockedPct"]); lpPct > maxLPLocked {
					maxLPLocked = lpPct
				}
				if burnPct := parseJSONFloat64(lp["lpBurnedPct"]); burnPct > maxLPLocked {
					maxLPLocked = burnPct
				}
				totalPoolUSD := parseJSONFloat64(lp["baseUSD"]) + parseJSONFloat64(lp["quoteUSD"])
				lpLockedUSD := parseJSONFloat64(lp["lpLockedUSD"])
				if lpLockedUSD > 0 && totalPoolUSD > 0 {
					derivedPct := (lpLockedUSD / totalPoolUSD) * 100.0
					if isFinite(derivedPct) && derivedPct > maxLPLocked {
						maxLPLocked = derivedPct
					}
				}
			}
		}
	}

	if len(rawReport["knownAccounts"]) > 0 {
		var known map[string]map[string]json.RawMessage
		if json.Unmarshal(rawReport["knownAccounts"], &known) == nil {
			for addr, ka := range known {
				t := strings.ToUpper(parseJSONString(ka["type"]))
				if t == "AMM" || t == "LOCKER" || t == "BURN" || t == "POOL" || t == "CREATOR_VAULT" || t == "BONDING_CURVE" {
					excluded[addr] = true
				}
			}
		}
	}

	top10Pct := 0.0
	bundledPct := 0.0
	devPct := 0.0
	counted := 0
	for _, h := range topHolders {
		addr := parseJSONString(h["address"])
		owner := parseJSONString(h["owner"])
		pct := parseJSONFloat64(h["pct"])
		insider := parseJSONBool(h["insider"])
		if excluded[addr] || excluded[owner] {
			continue
		}
		if counted < 10 {
			top10Pct += pct
			counted++
		}
		if insider {
			bundledPct += pct
		}
		if creatorAddr != "" && (owner == creatorAddr || addr == creatorAddr) && pct > devPct {
			devPct = pct
		}
	}
	if counted == 0 {
		return rugCheckSafety{}, errors.New("no non-AMM holders reported")
	}

	if len(rawReport["insiderNetworks"]) > 0 {
		var nets []map[string]json.RawMessage
		if json.Unmarshal(rawReport["insiderNetworks"], &nets) == nil {
			for _, net := range nets {
				if p := parseJSONFloat64(net["tokenPercentage"]); p > bundledPct {
					bundledPct = p
				}
			}
		}
	}

	// Derive dev% from creatorBalance / supply if higher than topHolders figure.
	creatorBal := parseJSONFloat64(rawReport["creatorBalance"])
	if creatorBal > 0 {
		var denom float64
		if supplyRaw != nil && supplyRaw.Sign() > 0 {
			denom, _ = new(big.Float).SetInt(supplyRaw).Float64()
		} else if len(rawReport["token"]) > 0 {
			var tok map[string]json.RawMessage
			if json.Unmarshal(rawReport["token"], &tok) == nil {
				denom = parseJSONFloat64(tok["supply"])
			}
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
	allowSafeToken2022 := false
	if c.cfg != nil {
		rpcURL = c.cfg.SolanaRPCURL
		allowSafeToken2022 = c.cfg.AllowSafeToken2022
	}
	c.mu.RUnlock()

	if wallet == nil || strings.TrimSpace(rpcURL) == "" {
		err := errors.New("SOLANA_RPC_URL belum diset")
		tc.SafetyErr = err.Error()
		return err
	}
	mintInfo, err := wallet.GetMintSafetyOnChainWithOptsContext(ctx, tc.Mint, allowSafeToken2022)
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
