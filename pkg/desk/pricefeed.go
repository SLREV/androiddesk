package desk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// JupiterPriceURL is the aggregated price endpoint used as the primary mark source for open
// positions. DexScreener remains the fallback: its per-pair cache can lag several minutes, which
// made the dashboard show a loss (or miss a stop) while Phantom already priced the token higher.
const JupiterPriceURL = "https://lite-api.jup.ag/price/v3"

// priceMark is one freshly fetched mark price for a mint.
type priceMark struct {
	Price  float64
	Source string
	At     int64
}

func (c *Crew) priceFeedURL() string {
	if c == nil {
		return JupiterPriceURL
	}
	if strings.TrimSpace(c.priceURL) != "" {
		return c.priceURL
	}
	return JupiterPriceURL
}

// fetchJupiterPricesContext batch-fetches USD prices (max 50 mints per request) from Jupiter.
func (c *Crew) fetchJupiterPricesContext(ctx context.Context, mints []string) map[string]float64 {
	out := make(map[string]float64, len(mints))
	if c == nil || c.httpClient == nil || len(mints) == 0 {
		return out
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unique := make([]string, 0, len(mints))
	seen := map[string]bool{}
	for _, m := range mints {
		if !isValidSolanaMint(m) || seen[m] {
			continue
		}
		seen[m] = true
		unique = append(unique, m)
	}
	const batch = 50
	for start := 0; start < len(unique); start += batch {
		if ctx.Err() != nil {
			return out
		}
		end := start + batch
		if end > len(unique) {
			end = len(unique)
		}
		ids := strings.Join(unique[start:end], ",")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.priceFeedURL()+"?ids="+url.QueryEscape(ids), nil)
		if err != nil {
			return out
		}
		setStandardJSONHeaders(req)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			continue
		}
		var payload map[string]struct {
			UsdPrice float64 `json:"usdPrice"`
			Price    float64 `json:"price"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, maxWalletHTTPBytes)).Decode(&payload)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		for mint, v := range payload {
			px := v.UsdPrice
			if !isFinite(px) || px <= 0 {
				px = v.Price
			}
			if isFinite(px) && px > 0 && seen[mint] {
				out[mint] = px
			}
		}
	}
	return out
}

// refreshMarkPricesContext returns the freshest mark price per mint: Jupiter first (fast, on-chain
// aggregated), DexScreener as fallback for mints Jupiter does not quote.
func (c *Crew) refreshMarkPricesContext(ctx context.Context, mints []string) map[string]priceMark {
	marks := make(map[string]priceMark, len(mints))
	if len(mints) == 0 {
		return marks
	}
	now := time.Now().Unix()
	for mint, px := range c.fetchJupiterPricesContext(ctx, mints) {
		marks[mint] = priceMark{Price: px, Source: "jupiter", At: now}
	}
	missing := make([]string, 0, len(mints))
	for _, m := range mints {
		if _, ok := marks[m]; !ok && isValidSolanaMint(m) {
			missing = append(missing, m)
		}
	}
	for _, m := range missing {
		if ctx.Err() != nil {
			break
		}
		tc, ok := c.fetchPairDetailsContext(ctx, m)
		if !ok || !isFinite(tc.PriceUSD) || tc.PriceUSD <= 0 {
			continue
		}
		marks[m] = priceMark{Price: tc.PriceUSD, Source: "dexscreener", At: now}
	}
	return marks
}

// stalePriceLimitSec returns how long a mark price may stay unchanged before it is reported as stale.
func stalePriceLimitSec(cfg *Config) int {
	if cfg != nil && cfg.PriceStaleSec > 0 {
		return cfg.PriceStaleSec
	}
	return DefaultPriceStaleSec
}
