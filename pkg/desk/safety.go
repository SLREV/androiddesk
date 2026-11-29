package desk

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
)

const (
	DefaultRugCheckBaseURL = "https://api.rugcheck.xyz"
	MinLPLockedSafePct     = 90.0
)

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

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return rugCheckSafety{}, err
	}
	setStandardJSONHeaders(req)
	if httpClient == nil {
		return rugCheckSafety{}, errors.New("http client unavailable")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return rugCheckSafety{}, errors.New(sanitizeNetworkError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return rugCheckSafety{}, errors.New("rugcheck unavailable")
	}

	var report struct {
		Rugged         bool   `json:"rugged"`
		Creator        string `json:"creator"`
		CreatorBalance uint64 `json:"creatorBalance"`
		Token          struct {
			Supply uint64 `json:"supply"`
		} `json:"token"`
		Markets []struct {
			Pubkey string `json:"pubkey"`
			LP     struct {
				LPLockedPct float64 `json:"lpLockedPct"`
				LPBurnedPct float64 `json:"lpBurnedPct"`
				Base        string  `json:"base"`
				Quote       string  `json:"quote"`
			} `json:"lp"`
		} `json:"markets"`
		TopHolders []struct {
			Address string  `json:"address"`
			Owner   string  `json:"owner"`
			Pct     float64 `json:"pct"`
			Insider bool    `json:"insider"`
		} `json:"topHolders"`
		KnownAccounts map[string]struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"knownAccounts"`
		InsiderNetworks []struct {
			TokenPercentage float64 `json:"tokenPercentage"`
		} `json:"insiderNetworks"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDexHTTPBytes)).Decode(&report); err != nil {
		return rugCheckSafety{}, err
	}
	if report.Rugged {
		return rugCheckSafety{Rugged: true}, nil
	}
	if len(report.Markets) == 0 || len(report.TopHolders) == 0 {
		return rugCheckSafety{}, errors.New("incomplete rugcheck market/holder report")
	}

	excluded := map[string]bool{}
	maxLPLocked := 0.0
	for _, m := range report.Markets {
		if m.Pubkey != "" {
			excluded[m.Pubkey] = true
		}
		if m.LP.Base != "" {
			excluded[m.LP.Base] = true
		}
		if m.LP.Quote != "" {
			excluded[m.LP.Quote] = true
		}
		if isFinite(m.LP.LPLockedPct) && m.LP.LPLockedPct > maxLPLocked {
			maxLPLocked = m.LP.LPLockedPct
		}
		if isFinite(m.LP.LPBurnedPct) && m.LP.LPBurnedPct > maxLPLocked {
			maxLPLocked = m.LP.LPBurnedPct
		}
	}
	for addr, ka := range report.KnownAccounts {
		t := strings.ToUpper(strings.TrimSpace(ka.Type))
		if t == "AMM" || t == "LOCKER" || t == "BURN" {
			excluded[addr] = true
		}
	}

	top10Pct := 0.0
	bundledPct := 0.0
	devPct := 0.0
	counted := 0
	for _, h := range report.TopHolders {
		if !isFinite(h.Pct) || h.Pct < 0 {
			continue
		}
		if excluded[h.Address] || excluded[h.Owner] {
			continue
		}
		if counted < 10 {
			top10Pct += h.Pct
			counted++
		}
		if h.Insider {
			bundledPct += h.Pct
		}
		if report.Creator != "" && (h.Owner == report.Creator || h.Address == report.Creator) && h.Pct > devPct {
			devPct = h.Pct
		}
	}
	if counted == 0 {
		return rugCheckSafety{}, errors.New("no non-AMM holders reported")
	}

	for _, net := range report.InsiderNetworks {
		if isFinite(net.TokenPercentage) && net.TokenPercentage > bundledPct {
			bundledPct = net.TokenPercentage
		}
	}

	// Derive dev% from creatorBalance / supply if higher than topHolders figure.
	if report.CreatorBalance > 0 {
		var denom float64
		if supplyRaw != nil && supplyRaw.Sign() > 0 {
			denom, _ = new(big.Float).SetInt(supplyRaw).Float64()
		} else if report.Token.Supply > 0 {
			denom = float64(report.Token.Supply)
		}
		if denom > 0 {
			calcDev := (float64(report.CreatorBalance) / denom) * 100.0
			if isFinite(calcDev) && calcDev > devPct {
				devPct = calcDev
			}
		}
	}

	return rugCheckSafety{
		Rugged:     false,
		LPSafe:     maxLPLocked >= MinLPLockedSafePct,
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
	c.mu.RLock()
	wallet := c.wallet
	rpcURL := ""
	if c.cfg != nil {
		rpcURL = c.cfg.SolanaRPCURL
	}
	c.mu.RUnlock()

	if wallet == nil || strings.TrimSpace(rpcURL) == "" {
		return errors.New("SOLANA_RPC_URL belum diset")
	}
	mintInfo, err := wallet.GetMintSafetyOnChainContext(ctx, tc.Mint)
	if err != nil {
		return err
	}
	rug, err := c.fetchRugCheckReportContext(ctx, tc.Mint, mintInfo.SupplyRaw)
	if err != nil {
		return err
	}
	if rug.Rugged {
		return errors.New("token ditandai rugged oleh RugCheck")
	}

	tc.MintRevoked = mintInfo.MintRevoked
	tc.FreezeRevoked = mintInfo.FreezeRevoked
	tc.LPSafe = rug.LPSafe
	tc.Top10Pct = rug.Top10Pct
	tc.DevPct = rug.DevPct
	tc.BundledPct = rug.BundledPct
	tc.DataComplete = true
	return nil
}
