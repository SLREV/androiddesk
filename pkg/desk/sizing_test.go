package desk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPositionSizeFixedUSDIgnoresEquity(t *testing.T) {
	cfg := &Config{FixedTradeUSD: 2.5}
	for _, equity := range []float64{10, 150, 5000} {
		if got := positionSizeUSD(cfg, equity); got != 2.5 {
			t.Fatalf("equity %.0f: size = %.2f, want fixed 2.50", equity, got)
		}
	}
	// Missing/invalid fixed size falls back to the legacy percentage.
	if got := positionSizeUSD(&Config{}, 100); got != 8.0 {
		t.Fatalf("legacy percent size = %.2f, want 8.00 (8%% of 100)", got)
	}
	if got := positionSizeUSD(&Config{FixedTradeUSD: 0}, 250); got != 20.0 {
		t.Fatalf("legacy percent size = %.2f, want 20.00 (8%% of 250)", got)
	}
	if got := positionSizeUSD(nil, 100); got != 8.0 {
		t.Fatalf("nil cfg size = %.2f, want 8.00", got)
	}
	if got := positionSizeUSD(&Config{}, 0); got != 0 {
		t.Fatalf("zero equity size = %.2f, want 0", got)
	}
}

func TestConfigFixedTradeUSDDefaultsAndBounds(t *testing.T) {
	clearDeskEnv(t)
	for _, key := range []string{"DESK_FIXED_TRADE_USD"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")

	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("DESK_MODE=demo\n")
	if got := LoadConfig(path).FixedTradeUSD; got != DefaultFixedTradeUSD {
		t.Fatalf("default FixedTradeUSD = %v, want %v", got, DefaultFixedTradeUSD)
	}

	write("DESK_MODE=demo\nDESK_FIXED_TRADE_USD=3.5\n")
	if got := LoadConfig(path).FixedTradeUSD; got != 3.5 {
		t.Fatalf("override FixedTradeUSD = %v, want 3.5", got)
	}

	// 0 keeps the legacy percentage mode on purpose.
	write("DESK_MODE=demo\nDESK_FIXED_TRADE_USD=0\n")
	if got := LoadConfig(path).FixedTradeUSD; got != 0 {
		t.Fatalf("explicit 0 FixedTradeUSD = %v, want 0 (percent mode)", got)
	}

	// Non-zero values below the exchange-friendly minimum clamp up.
	write("DESK_MODE=demo\nDESK_FIXED_TRADE_USD=0.001\n")
	if got := LoadConfig(path).FixedTradeUSD; got != MinFixedTradeUSD {
		t.Fatalf("clamped min FixedTradeUSD = %v, want %v", got, MinFixedTradeUSD)
	}

	// Absurd sizes clamp to the hard cap.
	write("DESK_MODE=demo\nDESK_FIXED_TRADE_USD=999999\n")
	if got := LoadConfig(path).FixedTradeUSD; got != MaxFixedTradeUSD {
		t.Fatalf("clamped max FixedTradeUSD = %v, want %v", got, MaxFixedTradeUSD)
	}
}

func TestExecutorUsesFixedTradeSize(t *testing.T) {
	cfg := &Config{
		DataDir:          t.TempDir(),
		Mode:             "demo",
		ExecutionMode:    "paper",
		Paper:            true,
		MaxOpenPositions: 2,
		FixedTradeUSD:    1.75,
	}
	crew := NewCrew(cfg)
	crew.runExecutor(context.Background(), TokenCandidate{Mint: "DemoFixed1", Symbol: "FIX1", PriceUSD: 1.0, Score: 80})
	crew.runExecutor(context.Background(), TokenCandidate{Mint: "DemoFixed2", Symbol: "FIX2", PriceUSD: 1.0, Score: 80})

	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 2 {
		t.Fatalf("expected 2 paper positions, got %d", len(st.OpenPositions))
	}
	for _, p := range st.OpenPositions {
		if p.SizeUSD != 1.75 {
			t.Fatalf("position %s size = %.2f, want fixed 1.75 regardless of equity %.2f", p.Symbol, p.SizeUSD, st.EquityUSD)
		}
	}
}

func TestDashboardSettingsFixedTradeUSDRoundTrip(t *testing.T) {
	for _, key := range []string{"DESK_FIXED_TRADE_USD", "DESK_MODE", "DESK_EXECUTION_MODE"} {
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
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	loginResp, err := client.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	cookies := loginResp.Cookies()
	loginResp.Body.Close()

	postSettings := func(body string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/settings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Desk-CSRF", "1")
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Out-of-range fixed size is rejected (0 is the only sub-minimum value allowed).
	bad := postSettings(`{"mode":"demo","execution_mode":"paper","fixed_trade_usd":0.01}`)
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("out-of-range fixed_trade_usd status = %d, want 400", bad.StatusCode)
	}

	ok := postSettings(`{"mode":"demo","execution_mode":"paper","fixed_trade_usd":3.25}`)
	if ok.StatusCode != http.StatusOK {
		ok.Body.Close()
		t.Fatalf("POST /api/settings status = %d, want 200", ok.StatusCode)
	}
	var out struct {
		OK       bool             `json:"ok"`
		Settings SettingsSnapshot `json:"settings"`
		State    map[string]any   `json:"state"`
	}
	if err := json.NewDecoder(ok.Body).Decode(&out); err != nil {
		ok.Body.Close()
		t.Fatal(err)
	}
	ok.Body.Close()
	if !out.OK || out.Settings.FixedTradeUSD != 3.25 {
		t.Fatalf("unexpected settings snapshot: ok=%v fixed=%v", out.OK, out.Settings.FixedTradeUSD)
	}
	if v, _ := out.State["fixed_trade_usd"].(float64); v != 3.25 {
		t.Fatalf("state.fixed_trade_usd = %v, want 3.25", out.State["fixed_trade_usd"])
	}
	if active := crew.ConfigSnapshot(); active.FixedTradeUSD != 3.25 {
		t.Fatalf("active config FixedTradeUSD = %v, want 3.25", active.FixedTradeUSD)
	}
	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "DESK_FIXED_TRADE_USD=3.25") {
		t.Fatalf("env file not persisted: %s", string(raw))
	}
}
