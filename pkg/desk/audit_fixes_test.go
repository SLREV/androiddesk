package desk

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func clearDeskEnv(t *testing.T) {
	t.Helper()
	clearLLMEnv(t)
	for _, key := range []string{
		"DESK_MODE", "DESK_EXECUTION_MODE", "DESK_INTERVAL_SEC",
		"DESK_GROK_COOLDOWN_SEC", "DESK_DATA_DIR", "DESK_PORT", "DESK_BIND",
		"SOLANA_RPC_URL", "SOLANA_PUBLIC_KEY", "SOLANA_PRIVATE_KEY",
		"DESK_SLIPPAGE_BPS", "DESK_PRIORITY_FEE_LAMPORTS",
	} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEnvParserQuotedInlineCommentAndExplicitPath(t *testing.T) {
	clearDeskEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "custom.env")
	content := strings.Join([]string{
		`DESK_LLM_PROVIDER='vercel' # preset comment`,
		`DESK_LLM_ENABLED="true" # enabled`,
		`AI_GATEWAY_API_KEY="vck_quoted_123" # prod key`,
		`DESK_INTERVAL_SEC=15 # seconds`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := LoadConfig(path)
	if cfg.LLMProvider != "vercel" || !cfg.LLMEnabled || cfg.LLMAPIKey != "vck_quoted_123" || cfg.IntervalSec != 15 {
		t.Fatalf("unexpected parsed config: provider=%q enabled=%v key=%q interval=%v", cfg.LLMProvider, cfg.LLMEnabled, cfg.LLMAPIKey, cfg.IntervalSec)
	}
	if len(cfg.EnvFilesLoaded) != 1 || cfg.EnvFilesLoaded[0] != path {
		t.Fatalf("unexpected EnvFilesLoaded: %v", cfg.EnvFilesLoaded)
	}
}

func TestIntervalNaNAndBoundsNeverPanic(t *testing.T) {
	clearDeskEnv(t)
	for _, raw := range []string{"NaN", "Inf", "-Inf", "-10", "0", "1e20"} {
		dir := t.TempDir()
		envPath := filepath.Join(dir, ".env")
		if err := os.WriteFile(envPath, []byte("DESK_INTERVAL_SEC="+raw+"\nDESK_DATA_DIR="+dir+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := LoadConfig(envPath)
		if !isFinite(cfg.IntervalSec) || cfg.IntervalSec < MinIntervalSec || cfg.IntervalSec > MaxIntervalSec {
			t.Fatalf("raw=%q produced unsafe IntervalSec=%v", raw, cfg.IntervalSec)
		}
		crew := NewCrew(cfg)
		crew.StartLoop()
		crew.StopLoop()
	}
}

func TestLLMCooldownAndStopGuard(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"High volatility."}}]}`))
	}))
	defer srv.Close()

	cfg := &Config{
		DataDir:         t.TempDir(),
		Mode:            "demo",
		ExecutionMode:   "paper",
		Paper:           true,
		IntervalSec:     8,
		LLMEnabled:      true,
		LLMProvider:     "openai-compatible",
		LLMBaseURL:      srv.URL + "/v1",
		LLMModel:        "test-model",
		LLMAPIKey:       "secret-key",
		GrokCooldownSec: 3600,
	}
	crew := NewCrew(cfg)
	crew.httpClient = srv.Client()

	// While STOP is active, LLM must not be called.
	if err := crew.TriggerStop("test_stop"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		crew.RunOnce()
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 LLM calls while STOP active, got %d", got)
	}

	// After Resume, cooldown=3600s must cap LLM calls to at most 1 across many cycles.
	if err := crew.Resume(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		crew.RunOnce()
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 LLM call under cooldown, got %d", got)
	}
}

func TestHealthModeNoDataRace(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir(), Bind: "127.0.0.1", Port: 0, Paper: true, Mode: "demo"}
	crew := NewCrew(cfg)
	server := NewServer(cfg, crew)
	address, err := server.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()

	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/api/health"
	u.RawQuery = ""

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			if i%2 == 0 {
				crew.SetMode("live")
			} else {
				crew.SetMode("demo")
			}
		}
	}()
	go func() {
		defer wg.Done()
		client := &http.Client{Timeout: 5 * time.Second}
		for i := 0; i < 40; i++ {
			resp, err := client.Get(u.String())
			if err == nil {
				_ = resp.Body.Close()
			}
		}
	}()
	wg.Wait()
}

func TestResetResetsEquityStartPosSeqAndBlocksLive(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir(), Mode: "demo", ExecutionMode: "paper", Paper: true}
	crew := NewCrew(cfg)
	crew.mu.Lock()
	crew.state.EquityStartUSD = 500
	crew.state.EquityUSD = 420
	crew.state.ScannedTotal = 12
	crew.state.KilledTotal = 9
	crew.posSeq = 7
	crew.state.OpenPositions = []Position{{ID: "POS-0007", Symbol: "BONK", Paper: true}}
	crew.mu.Unlock()

	if err := crew.Reset(); err != nil {
		t.Fatalf("unexpected reset error: %v", err)
	}
	st := crew.StateSnapshot()
	if st.EquityStartUSD != EquityStartUSD || st.EquityUSD != EquityStartUSD || st.ScannedTotal != 0 || st.KilledTotal != 0 || len(st.OpenPositions) != 0 {
		t.Fatalf("state not cleanly reset: %+v", st)
	}
	crew.mu.RLock()
	seq := crew.posSeq
	crew.mu.RUnlock()
	if seq != 0 {
		t.Fatalf("expected posSeq=0 after reset, got %d", seq)
	}

	// Non-paper live position must block reset.
	crew.mu.Lock()
	crew.state.OpenPositions = []Position{{ID: "POS-0001", Symbol: "SOLCAT", Paper: false}}
	crew.mu.Unlock()
	if err := crew.Reset(); err != ErrLivePositionsPresent {
		t.Fatalf("expected ErrLivePositionsPresent, got %v", err)
	}
}

func TestTakeHalfDoesNotDoubleCountPnL(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir(), Mode: "live", ExecutionMode: "paper", Paper: true}
	crew := NewCrew(cfg)
	crew.mu.Lock()
	crew.state.OpenPositions = []Position{
		{
			ID:            "POS-0001",
			Mint:          "DemoDOUBLE0001",
			Symbol:        "DOUBLE",
			EntryPrice:    1.0,
			CurrentPrice:  2.0,
			PeakPrice:     2.0,
			SizeUSD:       12.0,
			RemainingFrac: 1.0,
			OpenedUnix:    time.Now().Unix(),
			Paper:         true,
		},
	}
	crew.mu.Unlock()

	crew.runRiskPass(context.Background(), "live")
	st := crew.StateSnapshot()
	if st.RealizedPnLUSD != 6.0 || st.UnrealizedPnL != 6.0 || st.EquityUSD != 162.0 {
		t.Fatalf("expected realized=6 unrealized=6 equity=162, got realized=%v unrealized=%v equity=%v",
			st.RealizedPnLUSD, st.UnrealizedPnL, st.EquityUSD)
	}
	if len(st.OpenPositions) != 1 || st.OpenPositions[0].PnLUSD != 6.0 || st.OpenPositions[0].RemainingFrac != 0.5 || !st.OpenPositions[0].TookHalf {
		t.Fatalf("unexpected open position after take-half: %+v", st.OpenPositions)
	}
}

func TestPosSeqRestoredOnLoadState(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{DataDir: dir, Mode: "demo", ExecutionMode: "paper", Paper: true}
	seed := DeskState{
		EquityStartUSD: EquityStartUSD,
		EquityUSD:      EquityStartUSD,
		OpenPositions:  []Position{{ID: "POS-0008", Symbol: "AAA", Paper: true}},
		ClosedTrades:   []ClosedTrade{{ID: "POS-0005", Symbol: "BBB", Paper: true}},
	}
	b, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.StateFilePath(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	crew := NewCrew(cfg)
	if crew.posSeq != 8 {
		t.Fatalf("expected posSeq=8 restored from state.json, got %d", crew.posSeq)
	}
}

func TestFilterRejectsNaNAndNegative(t *testing.T) {
	base := TokenCandidate{
		Mint:          "DemoGOOD0001",
		Symbol:        "GOOD",
		PriceUSD:      0.01,
		LiquidityUSD:  50000,
		VolumeH1USD:   30000,
		ChangeH1Pct:   10,
		MintRevoked:   true,
		FreezeRevoked: true,
		LPSafe:        true,
		Top10Pct:      15,
		DevPct:        1,
		BundledPct:    2,
		DataComplete:  true,
	}
	if ok, _ := runFilter(base); !ok {
		t.Fatal("valid candidate unexpectedly rejected")
	}

	cases := []TokenCandidate{
		func() TokenCandidate { c := base; c.PriceUSD = math.NaN(); return c }(),
		func() TokenCandidate { c := base; c.LiquidityUSD = math.NaN(); return c }(),
		func() TokenCandidate { c := base; c.Top10Pct = math.NaN(); return c }(),
		func() TokenCandidate { c := base; c.DevPct = -1; return c }(),
		func() TokenCandidate { c := base; c.ChangeH1Pct = math.Inf(1); return c }(),
	}
	for i, tc := range cases {
		if ok, _ := runFilter(tc); ok {
			t.Fatalf("case %d should have been rejected by fail-closed filter", i)
		}
	}
}

func TestWalletHTTPSKeypairAndHelpers(t *testing.T) {
	w := NewWalletClient(&Config{
		SolanaRPCURL:    "http://127.0.0.1:8899",
		SolanaPublicKey: SolMint,
		JupiterSwapURL:  "http://example.com/swap",
	})
	if _, err := w.GetBalanceSOL(SolMint); err == nil {
		t.Fatal("plaintext http RPC URL should be rejected")
	}
	if res := w.ExecuteBuy(UsdcMint, 5.0, false); res.Error == "" {
		t.Fatal("plaintext http RPC URL should be rejected in ExecuteBuy")
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	validB58 := base58Encode(priv)
	if _, gotPub, _, err := parseSolanaPrivateKey(validB58); err != nil || !bytes.Equal(gotPub, pub) {
		t.Fatalf("valid 64-byte keypair failed: %v", err)
	}
	corrupted := append([]byte(nil), priv...)
	corrupted[63] ^= 0xff
	if _, _, _, err := parseSolanaPrivateKey(base58Encode(corrupted)); err == nil {
		t.Fatal("mismatched 64-byte keypair should be rejected")
	}

	if got := scaleUint64Fraction(math.MaxUint64-1, 1.0); got != math.MaxUint64-1 {
		t.Fatalf("expected exact full balance, got %d", got)
	}
	if got := scaleUint64Fraction(math.MaxUint64-1, 0.5); got == 0 || got >= math.MaxUint64-1 {
		t.Fatalf("unexpected scaled half balance: %d", got)
	}

	trunc := truncate("Halo 🌍 dunia", 6)
	if !utf8.ValidString(trunc) {
		t.Fatalf("truncate produced invalid UTF-8: %q", trunc)
	}
}

func TestDashboardSecurityCSRFSettingsAndFastStop(t *testing.T) {
	clearDeskEnv(t)
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	initialEnv := strings.Join([]string{
		"DESK_MODE=demo",
		"DESK_EXECUTION_MODE=paper",
		"DESK_LLM_PROVIDER=vercel",
		"AI_GATEWAY_API_KEY=super_secret_gateway_token",
		"SOLANA_PRIVATE_KEY=super_secret_private_key",
	}, "\n") + "\n"
	if err := os.WriteFile(envPath, []byte(initialEnv), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := LoadConfig(envPath)
	cfg.DataDir = dir
	cfg.Bind = "127.0.0.1"
	cfg.Port = 0

	crew := NewCrew(cfg)
	server := NewServer(cfg, crew)
	address, err := server.Start()
	if err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + u.Host
	client := &http.Client{Timeout: 5 * time.Second}

	// 1. Security headers on /api/health
	resp, err := client.Get(baseURL + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.Header.Get("X-Frame-Options") != "DENY" ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("missing security headers: %v", resp.Header)
	}

	// 2. Cookie-authenticated POST without X-Desk-CSRF must be rejected (403)
	cookie := &http.Cookie{Name: "desk_token", Value: server.Token()}
	reqNoCSRF, _ := http.NewRequest(http.MethodPost, baseURL+"/api/control", strings.NewReader(`{"action":"mode","mode":"live"}`))
	reqNoCSRF.AddCookie(cookie)
	resp, err = client.Do(reqNoCSRF)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF header, got %d", resp.StatusCode)
	}

	// 3. GET /api/settings must mask all secrets
	reqGetSet, _ := http.NewRequest(http.MethodGet, baseURL+"/api/settings", nil)
	reqGetSet.AddCookie(cookie)
	resp, err = client.Do(reqGetSet)
	if err != nil {
		t.Fatal(err)
	}
	var snap SettingsSnapshot
	var rawBuf bytes.Buffer
	_, _ = rawBuf.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/settings status=%d", resp.StatusCode)
	}
	if strings.Contains(rawBuf.String(), "super_secret_gateway_token") || strings.Contains(rawBuf.String(), "super_secret_private_key") {
		t.Fatal("GET /api/settings leaked raw secret material")
	}
	if err := json.Unmarshal(rawBuf.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if !snap.HasAIGatewayKey || !snap.HasSolanaPrivateKey {
		t.Fatalf("expected masked key presence flags true, got %+v", snap)
	}

	// 4. POST /api/settings updates config, keeps AI_GATEWAY_API_KEY, clears SOLANA_PRIVATE_KEY
	postBody := `{"mode":"live","execution_mode":"paper","interval_sec":20,"clear_solana_private_key":true}`
	reqPostSet, _ := http.NewRequest(http.MethodPost, baseURL+"/api/settings", strings.NewReader(postBody))
	reqPostSet.AddCookie(cookie)
	reqPostSet.Header.Set("X-Desk-CSRF", "1")
	reqPostSet.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(reqPostSet)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/settings status=%d", resp.StatusCode)
	}
	reloaded := LoadConfig(envPath)
	if reloaded.Mode != "live" || reloaded.IntervalSec != 20 || reloaded.AIGatewayAPIKey != "super_secret_gateway_token" || reloaded.SolanaPrivateKey != "" {
		t.Fatalf("unexpected reloaded config: mode=%q interval=%v gw=%q priv=%q", reloaded.Mode, reloaded.IntervalSec, reloaded.AIGatewayAPIKey, reloaded.SolanaPrivateKey)
	}

	// 5. Auth rate limiting returns 429 after repeated failures
	got429 := false
	for i := 0; i < authRateMaxFails+2; i++ {
		r, err := client.Post(baseURL+"/api/auth", "application/json", strings.NewReader(`{"token":"wrong"}`))
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected HTTP 429 rate limit on repeated invalid auth attempts")
	}

	// 6. Active SSE stream must close immediately on Server.Stop() (well under 3s timeout)
	sseResp, err := client.Get(baseURL + "/api/events?token=" + server.Token())
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	start := time.Now()
	if err := server.Stop(); err != nil {
		t.Fatalf("server.Stop failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("Server.Stop with active SSE took too long: %v", elapsed)
	}
}
