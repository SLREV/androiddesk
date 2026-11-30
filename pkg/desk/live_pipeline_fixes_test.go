package desk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRugCheckLargePayloadHugeSupplyAndTopLevelLP(t *testing.T) {
	const testMint = "DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263"

	// Build a >1.3 MiB RugCheck payload (previously truncated by 1 MiB limit)
	// with supply exceeding uint64 (1e20) and top-level lpLockedPct.
	padding := strings.Repeat("x", 1350*1024)
	payload := `{
		"rugged": false,
		"creator": "CreatorWallet111111111111111111111111111111",
		"creatorBalance": 1000000000000000000,
		"lpLockedPct": 96.5,
		"token": { "supply": 100000000000000000000 },
		"markets": [
			{
				"pubkey": "AmmPool111111111111111111111111111111111111",
				"mintLP": "MintLP1111111111111111111111111111111111111",
				"lp": { "lpLockedPct": 0, "base": "PoolBase11111111111111111111111111111111111" }
			}
		],
		"topHolders": [
			{ "address": "PoolBase11111111111111111111111111111111111", "owner": "AmmPool111111111111111111111111111111111111", "pct": 52.0, "insider": false },
			{ "address": "Holder1111111111111111111111111111111111111", "owner": "Owner11111111111111111111111111111111111111", "pct": 9.0, "insider": false },
			{ "address": "Holder2222222222222222222222222222222222222", "owner": "Owner22222222222222222222222222222222222222", "pct": 5.5, "insider": false }
		],
		"extraPadding": "` + padding + `"
	}`

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()

	c := &Crew{
		cfg:        &Config{RugCheckBaseURL: srv.URL},
		httpClient: srv.Client(),
	}
	rc, err := c.fetchRugCheckReportContext(context.Background(), testMint, nil)
	if err != nil {
		t.Fatalf("expected large RugCheck payload + >uint64 supply to decode cleanly, got err: %v", err)
	}
	if !rc.LPSafe {
		t.Fatalf("expected LPSafe=true from top-level lpLockedPct=96.5, got %+v", rc)
	}
	if rc.Top10Pct != 14.5 {
		t.Fatalf("expected Top10Pct=14.5 (excluding AMM vault), got %.2f", rc.Top10Pct)
	}
	if rc.DevPct != 1.0 {
		t.Fatalf("expected DevPct=1.0 from huge creatorBalance/supply, got %.2f", rc.DevPct)
	}
}

func TestScoutBatchDiscoveryPrioritizesLiquidCoinsAndCachesSafety(t *testing.T) {
	const (
		tinyMint   = "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"
		liquidMint = "DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263"
	)

	var batchCalls atomic.Int32
	var rugCalls atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/feed":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"chainId": "solana", "tokenAddress": tinyMint},
				{"chainId": "solana", "tokenAddress": liquidMint},
			})
		case strings.HasPrefix(r.URL.Path, "/tokens/"):
			if strings.Contains(r.URL.Path, ",") {
				batchCalls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pairs": []map[string]any{
					{
						"chainId": "solana", "dexId": "pumpfun",
						"baseToken":   map[string]any{"address": tinyMint, "symbol": "TINY", "name": "Tiny"},
						"priceUsd":    "0.0001",
						"liquidity":   map[string]any{"usd": 8500},
						"volume":      map[string]any{"h1": 5000},
						"priceChange": map[string]any{"h1": 12.0},
					},
					{
						"chainId": "solana", "dexId": "raydium",
						"baseToken":   map[string]any{"address": liquidMint, "symbol": "LIQUID", "name": "Liquid"},
						"priceUsd":    "0.0025",
						"liquidity":   map[string]any{"usd": 125000},
						"volume":      map[string]any{"m5": 9000, "h1": 95000},
						"priceChange": map[string]any{"m5": 4.2, "h1": 16.0},
						"txns":        map[string]any{"m5": map[string]any{"buys": 32, "sells": 11}},
					},
				},
			})
		case r.URL.Path == "/rpc":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":{"owner":"` + TokenProgramID + `","data":{"program":"spl-token","parsed":{"type":"mint","info":{"mintAuthority":null,"freezeAuthority":null,"supply":"1000000000000","decimals":6}}}}}}`))
		case strings.HasPrefix(r.URL.Path, "/v1/tokens/"):
			rugCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rugged":         false,
				"creator":        "Creator111111111111111111111111111111111111",
				"creatorBalance": 5000000000,
				"markets": []map[string]any{
					{"pubkey": "Amm1111111111111111111111111111111111111111", "lp": map[string]any{"lpLockedPct": 99.0}},
				},
				"topHolders": []map[string]any{
					{"address": "H111111111111111111111111111111111111111111", "owner": "O111111111111111111111111111111111111111111", "pct": 11.0, "insider": false},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &Config{
		DataDir:         t.TempDir(),
		Mode:            "live",
		ExecutionMode:   "paper",
		Paper:           true,
		SolanaRPCURL:    srv.URL + "/rpc",
		RugCheckBaseURL: srv.URL,
	}
	crew := NewCrew(cfg)
	crew.httpClient = srv.Client()
	crew.wallet.httpClient = srv.Client()
	crew.dexFeedURLs = []string{srv.URL + "/feed"}
	crew.dexPairsBaseURL = srv.URL + "/tokens/"

	first := crew.discoverLiveCandidatesContext(context.Background(), nil, 5, true)
	if len(first) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(first))
	}
	if batchCalls.Load() != 1 {
		t.Fatalf("expected 1 batch DexScreener lookup, got %d", batchCalls.Load())
	}
	// Liquid coin must be prioritized ahead of low-liquidity coin.
	if first[0].Mint != liquidMint || !first[0].DataComplete {
		t.Fatalf("expected liquid verified coin first, got %+v", first[0])
	}
	// Tiny coin ($8.5k) must bucket under rule #1 (liq < $40k), NOT rule #8 (missing data).
	if ok, reason := runFilter(first[1]); ok || !strings.Contains(reason, "rule #1") {
		t.Fatalf("expected low-liq candidate to report rule #1, got ok=%v reason=%q", ok, reason)
	}
	// Liquid coin with incomplete data must STILL fail closed on rule #8.
	incompleteLiquid := first[0]
	incompleteLiquid.DataComplete = false
	if ok, reason := runFilter(incompleteLiquid); ok || !strings.Contains(reason, "rule #8") {
		t.Fatalf("expected incomplete liquid coin to fail closed on rule #8, got ok=%v reason=%q", ok, reason)
	}

	// Second scan within 90s must reuse Scout safety cache and NOT re-query RugCheck (prevents 429).
	second := crew.discoverLiveCandidatesContext(context.Background(), nil, 5, true)
	if len(second) != 2 || !second[0].DataComplete {
		t.Fatalf("expected cached safety data on second pass, got %+v", second)
	}
	if got := rugCalls.Load(); got != 1 {
		t.Fatalf("expected RugCheck to be called only once across two rapid cycles, got %d", got)
	}
}

func TestJupiterAPIKeyRoutingAndClear401Diagnostic(t *testing.T) {
	wWithKey := &WalletClient{cfg: &Config{JupiterAPIKey: "jup_secret_12345"}}
	targetsKey := wWithKey.jupiterTargets("", JupiterQuoteURL, JupiterAPIQuoteURL)
	if len(targetsKey) != 2 || targetsKey[0].rawURL != JupiterAPIQuoteURL || !targetsKey[0].useKey || targetsKey[1].rawURL != JupiterQuoteURL {
		t.Fatalf("unexpected targets with API key: %+v", targetsKey)
	}

	wNoKey := &WalletClient{cfg: &Config{}}
	targetsNoKey := wNoKey.jupiterTargets("", JupiterQuoteURL, JupiterAPIQuoteURL)
	if len(targetsNoKey) != 2 || targetsNoKey[0].rawURL != JupiterQuoteURL || targetsNoKey[1].rawURL != JupiterAPIQuoteURL {
		t.Fatalf("unexpected targets without API key: %+v", targetsNoKey)
	}

	var gotHeader string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("x-api-key")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"Unauthorized"}`))
	}))
	defer srv.Close()

	// Without API key: HTTP 401 message must instruct user about portal.jup.ag & DESK_JUPITER_API_KEY.
	w1 := &WalletClient{cfg: &Config{}, httpClient: srv.Client(), quoteURL: srv.URL + "/quote"}
	_, _, err := w1.GetJupiterQuoteContext(context.Background(), SolMint, UsdcMint, "1000000")
	if err == nil || !strings.Contains(err.Error(), "DESK_JUPITER_API_KEY") || !strings.Contains(err.Error(), "portal.jup.ag") {
		t.Fatalf("expected clear 401 Jupiter API key hint, got: %v", err)
	}

	// With API key: x-api-key header must be sent, and error must not leak the secret key.
	w2 := &WalletClient{cfg: &Config{JupiterAPIKey: "my_super_secret_jup_key"}, httpClient: srv.Client(), quoteURL: srv.URL + "/quote"}
	_, _, err2 := w2.GetJupiterQuoteContext(context.Background(), SolMint, UsdcMint, "1000000")
	if gotHeader != "my_super_secret_jup_key" {
		t.Fatalf("expected x-api-key header sent, got %q", gotHeader)
	}
	if err2 == nil || strings.Contains(err2.Error(), "my_super_secret_jup_key") {
		t.Fatalf("unexpected error or leaked secret: %v", err2)
	}
}

func TestCycleDiagnosticCapturesExactRugCheck429Blocker(t *testing.T) {
	const liquidMint = "DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/feed":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"chainId": "solana", "tokenAddress": liquidMint},
			})
		case strings.HasPrefix(r.URL.Path, "/tokens/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pairs": []map[string]any{{
					"chainId": "solana", "dexId": "raydium",
					"baseToken":   map[string]any{"address": liquidMint, "symbol": "BONK", "name": "Bonk"},
					"priceUsd":    "0.00002",
					"liquidity":   map[string]any{"usd": 110000},
					"volume":      map[string]any{"h1": 75000},
					"priceChange": map[string]any{"h1": 10.0},
				}},
			})
		case r.URL.Path == "/rpc":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":{"owner":"` + TokenProgramID + `","data":{"program":"spl-token","parsed":{"type":"mint","info":{"mintAuthority":null,"freezeAuthority":null,"supply":"1000000000000","decimals":6}}}}}}`))
		case strings.HasPrefix(r.URL.Path, "/v1/tokens/"):
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`rate limited`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &Config{
		DataDir:         t.TempDir(),
		Mode:            "live",
		ExecutionMode:   "paper",
		Paper:           true,
		SolanaRPCURL:    srv.URL + "/rpc",
		RugCheckBaseURL: srv.URL,
	}
	crew := NewCrew(cfg)
	crew.httpClient = srv.Client()
	crew.wallet.httpClient = srv.Client()
	crew.dexFeedURLs = []string{srv.URL + "/feed"}
	crew.dexPairsBaseURL = srv.URL + "/tokens/"

	st := crew.RunOnce()
	if st.LastCycleDiag.Scanned != 1 || st.LastCycleDiag.Liquid != 1 || st.LastCycleDiag.SafetyOK != 0 {
		t.Fatalf("unexpected LastCycleDiag counts: %+v", st.LastCycleDiag)
	}
	if !strings.Contains(st.LastCycleDiag.TopBlocker, "HTTP 429") {
		t.Fatalf("expected TopBlocker to report RugCheck HTTP 429, got %q", st.LastCycleDiag.TopBlocker)
	}
}
