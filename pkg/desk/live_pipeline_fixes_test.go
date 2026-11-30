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

func TestRugCheckRealWorldNumericLPBaseQuoteAndVaults(t *testing.T) {
	// Real RugCheck /v1/tokens/{mint}/report returns numeric floats for markets[].lp.base & quote,
	// AMM vault addresses in liquidityA/liquidityB, and frequently null creator/insiderNetworks.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"rugged": false,
			"creator": null,
			"creatorBalance": 0,
			"token": {"supply": 999999999999999},
			"markets": [{
				"pubkey": "PoolMarketAddr111111111111111111111111111",
				"mintLP": "MintLPAddr1111111111111111111111111111111",
				"mintLPAccount": {"mintAuthority": null, "supply": "0", "decimals": 6},
				"liquidityAAccount": {"owner": "VaultOwnerObj111"},
				"liquidityA": "VaultA11111111111111111111111111111111111",
				"liquidityB": "VaultB11111111111111111111111111111111111",
				"lp": {
					"base": 12345678.901234,
					"quote": 48.25,
					"baseUSD": 35000.5,
					"quoteUSD": 35000.5,
					"lpLockedPct": 84.5,
					"lpLockedUSD": 59150.8
				}
			}],
			"topHolders": [
				{"address": "VaultA11111111111111111111111111111111111", "owner": "PoolOwner111", "pct": 42.0, "insider": false},
				{"address": "Holder1", "owner": "Owner1", "pct": 6.5, "insider": false},
				{"address": "Holder2", "owner": "Owner2", "pct": 4.2, "insider": false}
			],
			"knownAccounts": {},
			"insiderNetworks": null
		}`))
	}))
	defer srv.Close()

	cfg := &Config{
		DataDir:         t.TempDir(),
		RugCheckBaseURL: srv.URL,
		MinLPLockedPct:  80.0,
	}
	crew := NewCrew(cfg)
	crew.httpClient = srv.Client()

	res, err := crew.fetchRugCheckReportContext(context.Background(), UsdcMint, nil)
	if err != nil {
		t.Fatalf("real-world numeric lp.base/quote RugCheck decode should succeed, got: %v", err)
	}
	if !res.LPSafe {
		t.Fatalf("expected LPSafe=true with 84.5%% locked >= 80%% configured min, got %+v", res)
	}
	// VaultA (42%) must be excluded via liquidityA, leaving only Holder1 (6.5) + Holder2 (4.2) = 10.7%.
	if res.Top10Pct < 10.6 || res.Top10Pct > 10.8 {
		t.Fatalf("expected VaultA excluded and top10Pct=10.7, got %.2f", res.Top10Pct)
	}
}

func TestConfigurableFilterThresholdsAndGeckoTrending(t *testing.T) {
	tok := TokenCandidate{
		Mint:          "7GCihgDB8fe6KNjn2MYtkzZcRjQy3t9GHdC8uHYmW2hr",
		Symbol:        "HAKIMI",
		PriceUSD:      0.012,
		LiquidityUSD:  24733.0,
		VolumeH1USD:   42000.0,
		ChangeH1Pct:   95.0,
		MintRevoked:   true,
		FreezeRevoked: true,
		LPSafe:        true,
		Top10Pct:      29.5,
		DevPct:        1.2,
		BundledPct:    3.0,
		DataComplete:  true,
	}
	if ok, reason := runFilter(tok); ok || !strings.Contains(reason, "rule #1") {
		t.Fatalf("expected default strict filter to kill $24.7k liq at rule #1, got ok=%v reason=%q", ok, reason)
	}
	balanced := filterThresholds{
		MinLiquidityUSD: 15000.0,
		MaxTop10Pct:     35.0,
		MinLPLockedPct:  80.0,
		MaxChange1hPct:  120.0,
	}
	if ok, reason := runFilterWithThresholds(tok, balanced); !ok {
		t.Fatalf("expected balanced filter thresholds to pass clean mid-cap token, got reason=%q", reason)
	}

	// Verify exact SafetyErr surfaces in rule #8 logs.
	broken := tok
	broken.DataComplete = false
	broken.SafetyErr = "unsupported token program (Token-2022)"
	ok, reason := runFilterWithThresholds(broken, balanced)
	if ok || !strings.Contains(reason, "rule #8") || !strings.Contains(reason, "Token-2022") {
		t.Fatalf("expected rule #8 to include SafetyErr detail, got ok=%v reason=%q", ok, reason)
	}

	// Verify GeckoTerminal trending parser extracts real Solana mints and skips SOL/USDC/USDT.
	geckoJSON := `{
		"data": [
			{"id": "solana_pool1", "relationships": {"base_token": {"data": {"id": "solana_` + SolMint + `"}}}},
			{"id": "solana_pool2", "relationships": {"base_token": {"data": {"id": "solana_` + UsdcMint + `"}}}},
			{"id": "solana_pool3", "relationships": {"base_token": {"data": {"id": "solana_` + UsdtMint + `"}}}},
			{"id": "solana_pool4", "relationships": {"base_token": {"data": {"id": "solana_7GCihgDB8fe6KNjn2MYtkzZcRjQy3t9GHdC8uHYmW2hr"}}}},
			{"id": "solana_pool5", "relationships": {"base_token": {"data": {"id": "solana_DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263"}}}}
		]
	}`
	mints := parseGeckoTerminalTrendingMints(strings.NewReader(geckoJSON), 10)
	if len(mints) != 2 || mints[0] != "7GCihgDB8fe6KNjn2MYtkzZcRjQy3t9GHdC8uHYmW2hr" || mints[1] != "DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263" {
		t.Fatalf("unexpected parsed GeckoTerminal mints: %+v", mints)
	}

	// Verify discoverLiveCandidatesContext pulls GeckoTerminal mints and drops $0 liquidity ghost pairs.
	zeroMint := "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"
	liqMint := "7GCihgDB8fe6KNjn2MYtkzZcRjQy3t9GHdC8uHYmW2hr"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/gecko":
			_, _ = w.Write([]byte(`{"data":[{"relationships":{"base_token":{"data":{"id":"solana_` + liqMint + `"}}}}]}`))
		case r.URL.Path == "/dexfeed":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"chainId": "solana", "tokenAddress": zeroMint},
			})
		case strings.HasPrefix(r.URL.Path, "/tokens/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pairs": []map[string]any{
					{
						"chainId": "solana", "dexId": "pumpswap",
						"baseToken":   map[string]any{"address": zeroMint, "symbol": "DEAD0", "name": "Dead Zero"},
						"priceUsd":    "0.0001",
						"liquidity":   map[string]any{"usd": 0},
						"volume":      map[string]any{"h1": 50},
						"priceChange": map[string]any{"h1": 0},
					},
					{
						"chainId": "solana", "dexId": "raydium",
						"baseToken":   map[string]any{"address": liqMint, "symbol": "POPCAT", "name": "Popcat"},
						"priceUsd":    "0.55",
						"liquidity":   map[string]any{"usd": 180000},
						"volume":      map[string]any{"h1": 95000},
						"priceChange": map[string]any{"h1": 8.5},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	crew := NewCrew(&Config{DataDir: t.TempDir(), Mode: "live", Paper: true})
	crew.httpClient = srv.Client()
	crew.geckoTrendingURL = srv.URL + "/gecko"
	crew.dexFeedURLs = []string{srv.URL + "/dexfeed"}
	crew.dexPairsBaseURL = srv.URL + "/tokens/"

	got := crew.discoverLiveCandidatesContext(context.Background(), nil, 10, false)
	if len(got) != 1 || got[0].Symbol != "POPCAT" || got[0].Source != "geckoterminal" {
		t.Fatalf("expected only liquid GeckoTerminal candidate POPCAT (dropping $0 ghost pair), got %+v", got)
	}
}

func TestToken2022SafeExtensionInspection(t *testing.T) {
	var extJSON atomic.Value
	extJSON.Store(`[{"extension":"metadataPointer","state":{}},{"extension":"tokenMetadata","state":{}}]`)

	rpcSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		exts := extJSON.Load().(string)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":{"owner":"` + Token2022ProgramID + `","data":{"program":"spl-token-2022","parsed":{"type":"mint","info":{"mintAuthority":null,"freezeAuthority":null,"supply":"1000000000000","decimals":6,"extensions":` + exts + `}}}}}}`))
	}))
	defer rpcSrv.Close()

	wallet := NewWalletClient(&Config{SolanaRPCURL: rpcSrv.URL})
	wallet.httpClient = rpcSrv.Client()

	// Default strict mode (allowSafeToken2022=false) must reject Token-2022.
	if _, err := wallet.GetMintSafetyOnChainWithOptsContext(context.Background(), UsdcMint, false); err == nil {
		t.Fatal("expected Token-2022 to be rejected when allowSafeToken2022=false")
	}

	// Metadata-only Token-2022 must pass when allowSafeToken2022=true.
	info, err := wallet.GetMintSafetyOnChainWithOptsContext(context.Background(), UsdcMint, true)
	if err != nil {
		t.Fatalf("expected metadata-only Token-2022 to pass when enabled, got: %v", err)
	}
	if !info.MintRevoked || !info.FreezeRevoked {
		t.Fatalf("expected revoked authorities, got %+v", info)
	}

	// Dangerous extensions must ALWAYS fail closed even when allowSafeToken2022=true.
	for _, bad := range []string{"transferHook", "permanentDelegate", "transferFeeConfig", "nonTransferable"} {
		extJSON.Store(`[{"extension":"metadataPointer"},{"extension":"` + bad + `"}]`)
		_, err := wallet.GetMintSafetyOnChainWithOptsContext(context.Background(), UsdcMint, true)
		if err == nil || !strings.Contains(err.Error(), bad) {
			t.Fatalf("expected dangerous Token-2022 extension %s to fail closed, got err=%v", bad, err)
		}
	}
}
