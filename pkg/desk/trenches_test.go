package desk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIsGraduatedSolanaDex(t *testing.T) {
	allowed := []string{"pumpswap", "pump-swap", "raydium", "raydium-clmm", "raydium-cpmm", "meteora", "meteora-damm-v2", "orca", "whirlpool", ""}
	for _, d := range allowed {
		if !isGraduatedSolanaDex(d) {
			t.Fatalf("expected isGraduatedSolanaDex(%q) = true", d)
		}
	}
	blocked := []string{"pump-fun", "pumpfun", "pump_fun", "moonshot", "boop-fun", "letsbonk", "launchlab-bonding"}
	for _, d := range blocked {
		if isGraduatedSolanaDex(d) {
			t.Fatalf("expected isGraduatedSolanaDex(%q) = false", d)
		}
	}
}

func TestParseGeckoTerminalNewPoolsGraduatedFilter(t *testing.T) {
	const (
		gradPumpSwap = "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"
		gradRaydium  = "DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263"
		bondingMint  = "7GCihgDB8fe6KNjn2MYtkzZcRjQy3t9GHdC8uHYmW2hr"
		staleMint    = "MEW1gQWJ3nEXg2qgERiKu7FAFj79PHvQVREQUzScPP5"
		dustMint     = "ukHH6c7mMyiWCf1b9pnWe25TSpkDDt3H5pQZgZ74J82"
	)

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	freshTime := now.Add(-25 * time.Minute).Format(time.RFC3339)
	staleTime := now.Add(-500 * time.Minute).Format(time.RFC3339)

	body := `{
		"data": [
			{
				"attributes": {"reserve_in_usd": "32000", "pool_created_at": "` + freshTime + `"},
				"relationships": {"base_token": {"data": {"id": "solana_` + gradPumpSwap + `"}}, "dex": {"data": {"id": "pumpswap"}}}
			},
			{
				"attributes": {"reserve_in_usd": "28000", "pool_created_at": "` + freshTime + `"},
				"relationships": {"base_token": {"data": {"id": "solana_` + bondingMint + `"}}, "dex": {"data": {"id": "pump-fun"}}}
			},
			{
				"attributes": {"reserve_in_usd": "45000", "pool_created_at": "` + staleTime + `"},
				"relationships": {"base_token": {"data": {"id": "solana_` + staleMint + `"}}, "dex": {"data": {"id": "raydium"}}}
			},
			{
				"attributes": {"reserve_in_usd": "1200", "pool_created_at": "` + freshTime + `"},
				"relationships": {"base_token": {"data": {"id": "solana_` + dustMint + `"}}, "dex": {"data": {"id": "meteora-damm-v2"}}}
			},
			{
				"attributes": {"reserve_in_usd": "18000", "pool_created_at": "` + freshTime + `"},
				"relationships": {"base_token": {"data": {"id": "solana_` + gradRaydium + `"}}, "dex": {"data": {"id": "raydium-cpmm"}}}
			},
			{
				"attributes": {"reserve_in_usd": "99000", "pool_created_at": "` + freshTime + `"},
				"relationships": {"base_token": {"data": {"id": "solana_` + SolMint + `"}}, "dex": {"data": {"id": "raydium"}}}
			}
		]
	}`

	got := parseGeckoTerminalNewPoolsMints(strings.NewReader(body), 10, 10000, 180, now)
	if len(got) != 2 || got[0] != gradPumpSwap || got[1] != gradRaydium {
		t.Fatalf("got = %v, want [%s %s]", got, gradPumpSwap, gradRaydium)
	}
}

func TestScoutDiscoverTrenchesGraduatedFeedAndSafetyFailClosed(t *testing.T) {
	const trenchesMint = "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"
	freshTime := time.Now().UTC().Add(-15 * time.Minute).Format(time.RFC3339)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/new_pools":
			_, _ = w.Write([]byte(`{"data":[{"attributes":{"reserve_in_usd":"25000","pool_created_at":"` + freshTime + `"},"relationships":{"base_token":{"data":{"id":"solana_` + trenchesMint + `"}},"dex":{"data":{"id":"pumpswap"}}}}]}`))
		case strings.HasPrefix(r.URL.Path, "/tokens/"):
			_, _ = w.Write([]byte(`{"pairs":[{"chainId":"solana","dexId":"pumpswap","pairAddress":"pairTRENCH","baseToken":{"address":"` + trenchesMint + `","symbol":"GRAD","name":"Graduated"},"priceUsd":"0.0042","liquidity":{"usd":26000},"volume":{"m5":12000,"h1":65000},"priceChange":{"m5":8.1,"h1":35.0},"txns":{"m5":{"buys":60,"sells":18},"h1":{"buys":210,"sells":90}},"marketCap":240000,"pairCreatedAt":1700000000000}]}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	cfg := &Config{
		DataDir:           t.TempDir(),
		Mode:              "live",
		ExecutionMode:     "paper",
		Paper:             true,
		MinLiquidityUSD:   10000,
		MaxTop10Pct:       40,
		MinLPLockedPct:    70,
		MaxChange1hPct:    150,
		TrenchesEnabled:   false,
		TrenchesMaxAgeMin: 180,
	}
	crew := NewCrew(cfg)
	crew.httpClient = srv.Client()
	crew.dexFeedURLs = []string{srv.URL + "/empty-feed"}
	crew.dexPairsBaseURL = srv.URL + "/tokens/"
	crew.geckoNewPoolsURL = srv.URL + "/new_pools"

	// Disabled by default: Scout must NOT pull trenches new_pools.
	if disabled := crew.discoverLiveCandidatesContext(context.Background(), nil, 10, false); len(disabled) != 0 {
		t.Fatalf("expected 0 candidates when TrenchesEnabled=false, got %+v", disabled)
	}

	// Enabled: Scout pulls graduated trenches pool with source="trenches",
	// and Filter STILL fails closed without complete RPC + RugCheck data.
	cfg.TrenchesEnabled = true
	got := crew.discoverLiveCandidatesContext(context.Background(), nil, 10, false)
	if len(got) != 1 || got[0].Mint != trenchesMint || got[0].Source != "trenches" || got[0].Symbol != "GRAD" {
		t.Fatalf("unexpected trenches discovery result: %+v", got)
	}
	if ok, reason := runFilterWithThresholds(got[0], crew.filterThresholds()); ok || !strings.Contains(reason, "rule #8") {
		t.Fatalf("trenches coin must still fail closed on rule #8 without complete RPC/RugCheck data: ok=%v reason=%q", ok, reason)
	}
}

func TestMaxOpenPositionsConfigExecutorAndSettings(t *testing.T) {
	t.Setenv("DESK_MAX_OPEN_POSITIONS", "")
	if err := os.Unsetenv("DESK_MAX_OPEN_POSITIONS"); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("DESK_MODE=demo\nDESK_EXECUTION_MODE=paper\nDESK_MAX_OPEN_POSITIONS=5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := LoadConfig(envPath)
	if cfg.MaxOpenPositions != 5 {
		t.Fatalf("LoadConfig MaxOpenPositions = %d, want 5", cfg.MaxOpenPositions)
	}

	// Verify clamping lower and upper bounds.
	if err := os.WriteFile(envPath, []byte("DESK_MAX_OPEN_POSITIONS=0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LoadConfig(envPath).MaxOpenPositions; got != MinAllowedOpenPositions {
		t.Fatalf("clamped min MaxOpenPositions = %d, want %d", got, MinAllowedOpenPositions)
	}
	if err := os.WriteFile(envPath, []byte("DESK_MAX_OPEN_POSITIONS=99\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LoadConfig(envPath).MaxOpenPositions; got != MaxAllowedOpenPositions {
		t.Fatalf("clamped max MaxOpenPositions = %d, want %d", got, MaxAllowedOpenPositions)
	}

	// Verify runExecutor enforces MaxOpenPositions=1 (blocks 2nd) and MaxOpenPositions=5 (allows 5).
	cfgExec := &Config{
		DataDir:          t.TempDir(),
		Mode:             "demo",
		ExecutionMode:    "paper",
		Paper:            true,
		MaxOpenPositions: 1,
	}
	crew := NewCrew(cfgExec)
	crew.runExecutor(context.Background(), TokenCandidate{Mint: "DemoMint1", Symbol: "TOK1", PriceUSD: 1.0, Score: 80})
	crew.runExecutor(context.Background(), TokenCandidate{Mint: "DemoMint2", Symbol: "TOK2", PriceUSD: 1.0, Score: 80})
	if n := len(crew.StateSnapshot().OpenPositions); n != 1 {
		t.Fatalf("expected 1 open position when MaxOpenPositions=1, got %d", n)
	}

	cfgExec.MaxOpenPositions = 5
	crew.ApplyConfig(cfgExec)
	crew.runExecutor(context.Background(), TokenCandidate{Mint: "DemoMint2", Symbol: "TOK2", PriceUSD: 1.0, Score: 80})
	crew.runExecutor(context.Background(), TokenCandidate{Mint: "DemoMint3", Symbol: "TOK3", PriceUSD: 1.0, Score: 80})
	crew.runExecutor(context.Background(), TokenCandidate{Mint: "DemoMint4", Symbol: "TOK4", PriceUSD: 1.0, Score: 80})
	crew.runExecutor(context.Background(), TokenCandidate{Mint: "DemoMint5", Symbol: "TOK5", PriceUSD: 1.0, Score: 80})
	crew.runExecutor(context.Background(), TokenCandidate{Mint: "DemoMint6", Symbol: "TOK6", PriceUSD: 1.0, Score: 80})
	if n := len(crew.StateSnapshot().OpenPositions); n != 5 {
		t.Fatalf("expected 5 open positions when MaxOpenPositions=5, got %d", n)
	}
}

func TestDashboardSettingsTrenchesRoundTrip(t *testing.T) {
	for _, key := range []string{"DESK_TRENCHES_ENABLED", "DESK_TRENCHES_MAX_AGE_MIN", "DESK_MIN_LIQUIDITY_USD", "DESK_MAX_OPEN_POSITIONS"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("DESK_MODE=demo\nDESK_EXECUTION_MODE=paper\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := LoadConfig(envPath)
	cfg.Port = 0
	cfg.DataDir = dir
	crew := NewCrew(cfg)
	srv := NewServer(cfg, crew)
	address, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	u, _ := url.Parse(address)
	baseURL := u.Scheme + "://" + u.Host
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	loginResp, err := client.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	cookies := loginResp.Cookies()
	loginResp.Body.Close()

	postJSON := func(body string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/settings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Desk-CSRF", "1")
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		return client.Do(req)
	}

	// Out-of-range age or max_open_positions rejected with HTTP 400.
	badResp, err := postJSON(`{"mode":"demo","execution_mode":"paper","trenches_enabled":true,"trenches_max_age_min":5000}`)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("out-of-range trenches_max_age_min status = %d, want 400", badResp.StatusCode)
	}
	badOpenResp, err := postJSON(`{"mode":"demo","execution_mode":"paper","max_open_positions":25}`)
	if err != nil {
		t.Fatal(err)
	}
	badOpenResp.Body.Close()
	if badOpenResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("out-of-range max_open_positions status = %d, want 400", badOpenResp.StatusCode)
	}

	// Valid trenches + max_open_positions update persisted & reflected in snapshot + active config.
	okResp, err := postJSON(`{"mode":"demo","execution_mode":"paper","min_liquidity_usd":10000,"trenches_enabled":true,"trenches_max_age_min":180,"max_open_positions":6}`)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		OK       bool             `json:"ok"`
		Settings SettingsSnapshot `json:"settings"`
		State    map[string]any   `json:"state"`
	}
	if err := json.NewDecoder(okResp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK || !out.OK {
		t.Fatalf("POST /api/settings failed: status=%d out=%+v", okResp.StatusCode, out)
	}
	if !out.Settings.TrenchesEnabled || out.Settings.TrenchesMaxAgeMin != 180 || out.Settings.MaxOpenPositions != 6 {
		t.Fatalf("unexpected trenches/open-positions settings snapshot: %+v", out.Settings)
	}
	if enabled, _ := out.State["trenches_enabled"].(bool); !enabled {
		t.Fatalf("expected state.trenches_enabled=true, got %v", out.State["trenches_enabled"])
	}
	if maxOpenVal, _ := out.State["max_open_positions"].(float64); int(maxOpenVal) != 6 {
		t.Fatalf("expected state.max_open_positions=6, got %v", out.State["max_open_positions"])
	}
	active := crew.ConfigSnapshot()
	if !active.TrenchesEnabled || active.TrenchesMaxAgeMin != 180 || active.MaxOpenPositions != 6 {
		t.Fatalf("unexpected active crew trenches/open-positions config: %+v", active)
	}
}
