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
)

func TestXAIConfigIsolationAndDualModeSwitch(t *testing.T) {
	t.Setenv("DESK_LLM_PROVIDER", "")
	t.Setenv("DESK_LLM_BASE_URL", "")
	t.Setenv("DESK_LLM_MODEL", "")
	t.Setenv("DESK_LLM_API_KEY", "")
	t.Setenv("AI_GATEWAY_API_KEY", "")
	t.Setenv("XAI_API_KEY", "")
	t.Setenv("DESK_XAI_MODEL", "")
	t.Setenv("DESK_XAI_X_SEARCH", "")
	t.Setenv("DESK_XAI_WEB_SEARCH", "")
	t.Setenv("DESK_XAI_ALLOWED_HANDLES", "")
	t.Setenv("DESK_ALLOW_SAFE_TOKEN2022", "")

	envPath := filepath.Join(t.TempDir(), ".env")
	raw := strings.Join([]string{
		"DESK_LLM_ENABLED=true",
		"DESK_LLM_PROVIDER=xai",
		"DESK_LLM_BASE_URL=https://openrouter.ai/api/v1",
		"DESK_LLM_MODEL=qwen/qwen3-coder:free",
		"DESK_LLM_API_KEY=sk-or-secret",
		"AI_GATEWAY_API_KEY=vck_secret",
		"XAI_API_KEY=xai-console-secret",
		"DESK_XAI_MODEL=grok-4-1-fast",
		"DESK_XAI_X_SEARCH=true",
		"DESK_XAI_WEB_SEARCH=true",
		"DESK_XAI_ALLOWED_HANDLES=@lookonchain,solana",
		"DESK_ALLOW_SAFE_TOKEN2022=true",
	}, "\n") + "\n"
	if err := os.WriteFile(envPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := LoadConfig(envPath)
	if cfg.LLMProvider != "xai" {
		t.Fatalf("LLMProvider = %q, want xai", cfg.LLMProvider)
	}
	if cfg.LLMBaseURL != XAIBaseURL {
		t.Fatalf("LLMBaseURL = %q, want %q", cfg.LLMBaseURL, XAIBaseURL)
	}
	if cfg.LLMModel != "grok-4-1-fast" {
		t.Fatalf("LLMModel = %q, want grok-4-1-fast", cfg.LLMModel)
	}
	if cfg.LLMAPIKey != "xai-console-secret" {
		t.Fatalf("LLMAPIKey = %q, want xai-console-secret", cfg.LLMAPIKey)
	}
	if !cfg.XAIXSearch || !cfg.XAIWebSearch || cfg.XAIAllowedHandles != "@lookonchain,solana" {
		t.Fatalf("unexpected xAI search config: %+v", cfg)
	}
	if cfg.DirectLLMBaseURL != "https://openrouter.ai/api/v1" || cfg.DirectLLMModel != "qwen/qwen3-coder:free" {
		t.Fatalf("DirectLLM settings not preserved: base=%q model=%q", cfg.DirectLLMBaseURL, cfg.DirectLLMModel)
	}
	if !cfg.AllowSafeToken2022 {
		t.Fatalf("expected AllowSafeToken2022=true when set in .env file")
	}

	// Isolation check: without XAI_API_KEY, xai mode MUST NOT fall back to DESK_LLM_API_KEY or AI_GATEWAY_API_KEY.
	rawNoXAIKey := strings.ReplaceAll(raw, "XAI_API_KEY=xai-console-secret", "")
	if err := os.WriteFile(envPath, []byte(rawNoXAIKey), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgNoKey := LoadConfig(envPath)
	if cfgNoKey.LLMAPIKey != "" {
		t.Fatalf("xai mode leaked another provider key: %q", cfgNoKey.LLMAPIKey)
	}

	// Switch back to openai-compatible: OpenRouter settings immediately take over again.
	rawOpenRouter := strings.ReplaceAll(raw, "DESK_LLM_PROVIDER=xai", "DESK_LLM_PROVIDER=openai-compatible")
	if err := os.WriteFile(envPath, []byte(rawOpenRouter), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgOR := LoadConfig(envPath)
	if cfgOR.LLMProvider != "openai-compatible" || cfgOR.LLMBaseURL != "https://openrouter.ai/api/v1" || cfgOR.LLMModel != "qwen/qwen3-coder:free" || cfgOR.LLMAPIKey != "sk-or-secret" {
		t.Fatalf("OpenRouter switch-back failed: %+v", cfgOR)
	}
}

func TestParseXAIAllowedHandles(t *testing.T) {
	got := parseXAIAllowedHandles("@LookOnChain, solana; @lookonchain bad-handle! user_1 user_2 user_3 user_4 user_5 user_6 user_7 user_8 user_9 user_10")
	if len(got) != 10 {
		t.Fatalf("len(got) = %d (%v), want 10", len(got), got)
	}
	if got[0] != "LookOnChain" || got[1] != "solana" || got[2] != "user_1" || got[9] != "user_8" {
		t.Fatalf("unexpected handles: %v", got)
	}
	if empty := parseXAIAllowedHandles("!!! @@@ toolonghandle123456"); len(empty) != 0 {
		t.Fatalf("expected empty handles for invalid input, got %v", empty)
	}
}

func TestExtractXAIResponseText(t *testing.T) {
	// 1. Realistic 2026 xAI Responses API response with x_search tool call + message output.
	respWithTools := `{
		"id": "resp_123",
		"output": [
			{"type": "custom_tool_call", "name": "x_search", "arguments": "{\"query\":\"$BONK\"}"},
			{"type": "message", "role": "assistant", "content": [
				{"type": "output_text", "text": "{\"verdict\":\"BUY\",\"confidence\":82,\"score_delta\":3,\"summary\":\"Organic X traction\"}"}
			]}
		]
	}`
	if got := extractXAIResponseText([]byte(respWithTools)); !strings.Contains(got, `"verdict":"BUY"`) {
		t.Fatalf("extractXAIResponseText(tool+message) = %q", got)
	}

	// 2. Convenience output_text field.
	if got := extractXAIResponseText([]byte(`{"output_text":"OK"}`)); got != "OK" {
		t.Fatalf("extractXAIResponseText(output_text) = %q, want OK", got)
	}

	// 3. String content fallback.
	if got := extractXAIResponseText([]byte(`{"output":[{"type":"message","content":"plain reply"}]}`)); got != "plain reply" {
		t.Fatalf("extractXAIResponseText(string content) = %q, want plain reply", got)
	}
}

func TestXAIResponsesRequestSchemaAndPingNoSearchTools(t *testing.T) {
	var seenPaths []string
	var seenPayloads []map[string]any

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect/responses" {
			http.Redirect(w, r, "/v1/responses", http.StatusFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer xai-live-test" {
			t.Errorf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		seenPaths = append(seenPaths, r.URL.Path)
		seenPayloads = append(seenPayloads, payload)

		w.Header().Set("Content-Type", "application/json")
		if _, hasTools := payload["tools"]; hasTools {
			_, _ = w.Write([]byte(`{"output":[{"type":"custom_tool_call","name":"x_search"},{"type":"message","content":[{"type":"output_text","text":"{\"verdict\":\"CAUTION\",\"confidence\":71,\"score_delta\":-4,\"summary\":\"Mixed X chatter; watch dev wallet.\"}"}]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"output":[{"type":"message","content":[{"type":"output_text","text":"OK"}]}]}`))
	}))
	defer srv.Close()

	cfg := &Config{
		DataDir:           t.TempDir(),
		LLMProvider:       "xai",
		LLMEnabled:        true,
		LLMBaseURL:        srv.URL + "/v1",
		LLMModel:          "grok-4-1-fast",
		LLMAPIKey:         "xai-live-test",
		XAIModel:          "grok-4-1-fast",
		XAIXSearch:        true,
		XAIWebSearch:      true,
		XAIAllowedHandles: "@lookonchain, solana",
	}
	crew := NewCrew(cfg)
	crew.httpClient = srv.Client()

	// 1. Candidate assessment must hit /v1/responses WITH x_search + web_search tools and include Mint.
	cand := TokenCandidate{
		Symbol:       "WIF",
		Mint:         "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm",
		Score:        78,
		LiquidityUSD: 120000,
		VolumeH1USD:  340000,
	}
	assess, err := crew.llmAssessCandidateContext(context.Background(), cand)
	if err != nil {
		t.Fatalf("llmAssessCandidateContext failed: %v", err)
	}
	if assess.Verdict != "CAUTION" || assess.ScoreDelta != -4 {
		t.Fatalf("unexpected assessment: %+v", assess)
	}

	// 2. Connectivity ping must hit /v1/responses WITHOUT tools (no x_search fee burned).
	reply, prov, model, _, err := crew.TestLLMConnectionContext(context.Background())
	if err != nil {
		t.Fatalf("TestLLMConnectionContext failed: %v", err)
	}
	if reply != "OK" || prov != "xai" || model != "grok-4-1-fast" {
		t.Fatalf("unexpected ping result: reply=%q prov=%q model=%q", reply, prov, model)
	}

	if len(seenPaths) != 2 || seenPaths[0] != "/v1/responses" || seenPaths[1] != "/v1/responses" {
		t.Fatalf("seenPaths = %v, want [/v1/responses /v1/responses]", seenPaths)
	}

	// Verify payload #1 (assessment with tools).
	p0 := seenPayloads[0]
	if store, ok := p0["store"].(bool); !ok || store {
		t.Fatalf("expected store=false, got %v", p0["store"])
	}
	rawP0, _ := json.Marshal(p0)
	if !strings.Contains(string(rawP0), cand.Mint) {
		t.Fatalf("expected candidate mint in x_search prompt, got %s", rawP0)
	}
	tools, ok := p0["tools"].([]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("expected 2 tools (x_search + web_search), got %v", p0["tools"])
	}
	xTool, _ := tools[0].(map[string]any)
	if xTool["type"] != "x_search" || xTool["from_date"] == "" || xTool["to_date"] == "" {
		t.Fatalf("invalid x_search tool spec: %+v", xTool)
	}
	handles, _ := xTool["allowed_x_handles"].([]any)
	if len(handles) != 2 || handles[0] != "lookonchain" || handles[1] != "solana" {
		t.Fatalf("unexpected allowed_x_handles: %v", handles)
	}

	// Verify payload #2 (ping without tools).
	if _, hasTools := seenPayloads[1]["tools"]; hasTools {
		t.Fatalf("ping request must not attach search tools: %+v", seenPayloads[1])
	}

	// 3. Rejects redirects (302) so XAI_API_KEY cannot leak.
	crew.cfg.LLMBaseURL = srv.URL + "/redirect"
	if _, _, _, _, err := crew.TestLLMConnectionContext(context.Background()); err == nil {
		t.Fatal("expected redirect error in xai mode")
	}

	// 4. Rejects Vercel key (vck_...) in xai mode before sending network request.
	crew.cfg.LLMBaseURL = srv.URL + "/v1"
	crew.cfg.LLMAPIKey = "vck_wrong_provider"
	if _, _, _, _, err := crew.TestLLMConnectionContext(context.Background()); err == nil || !strings.Contains(err.Error(), "Vercel") {
		t.Fatalf("expected Vercel key mismatch error, got %v", err)
	}
}

func TestAICommandXAIXSearchVerifiesNewMintsAndDropsHallucinations(t *testing.T) {
	const (
		xRealMint = "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"
		fakeMint  = "So11111111111111111111111111111111111111119"
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/responses":
			respJSON := `{"output":[{"type":"custom_tool_call","name":"x_search"},{"type":"message","content":[{"type":"output_text","text":"{\"analysis\":\"WIF sedang viral organik di X.\",\"directive\":\"\",\"picks\":[{\"mint\":\"` + xRealMint + `\",\"symbol\":\"WIF\",\"verdict\":\"BUY\",\"reason\":\"Traksi organik X\"},{\"mint\":\"` + fakeMint + `\",\"symbol\":\"SCAMFAKE\",\"verdict\":\"BUY\",\"reason\":\"Hallucinated CA\"}]}"}]}]}`
			_, _ = w.Write([]byte(respJSON))
		case strings.HasPrefix(r.URL.Path, "/tokens/"):
			if strings.Contains(r.URL.Path, xRealMint) {
				_, _ = w.Write([]byte(`{"pairs":[{"chainId":"solana","dexId":"raydium","pairAddress":"pairWIF","baseToken":{"address":"` + xRealMint + `","symbol":"WIF","name":"dogwifhat"},"priceUsd":"2.35","liquidity":{"usd":450000},"volume":{"m5":35000,"h1":220000},"priceChange":{"m5":4.2,"h1":18.5},"txns":{"m5":{"buys":88,"sells":25},"h1":{"buys":600,"sells":310}},"marketCap":230000000,"pairCreatedAt":1700000000000}]}`))
				return
			}
			// Unknown/hallucinated mint returns empty pairs.
			_, _ = w.Write([]byte(`{"pairs":[]}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	cfg := &Config{
		DataDir:       t.TempDir(),
		Mode:          "demo",
		ExecutionMode: "paper",
		Paper:         true,
		IntervalSec:   8,
		LLMProvider:   "xai",
		LLMEnabled:    true,
		LLMBaseURL:    srv.URL + "/v1",
		LLMModel:      "grok-4-1-fast",
		LLMAPIKey:     "xai-test-key",
		XAIModel:      "grok-4-1-fast",
		XAIXSearch:    true,
	}
	crew := NewCrew(cfg)
	crew.httpClient = srv.Client()
	crew.dexFeedURLs = []string{srv.URL + "/empty-feed"}
	crew.dexPairsBaseURL = srv.URL + "/tokens/"

	rec, err := crew.RunAICommandContext(context.Background(), AICommandRequest{
		Prompt:      "Cari memecoin Solana viral di X",
		AutoForward: true,
	})
	if err != nil {
		t.Fatalf("RunAICommandContext failed: %v", err)
	}
	if len(rec.Picks) != 1 {
		t.Fatalf("expected 1 verified pick (hallucinated fakeMint dropped), got %+v", rec.Picks)
	}
	if rec.Picks[0].Mint != xRealMint || rec.Picks[0].Symbol != "WIF" || rec.Picks[0].LiquidityUSD != 450000 {
		t.Fatalf("unexpected verified X pick: %+v", rec.Picks[0])
	}
	if rec.ForwardedCount != 1 {
		t.Fatalf("expected ForwardedCount=1, got %d", rec.ForwardedCount)
	}
}

func TestDashboardSettingsXAIAndOpenRouterSwitch(t *testing.T) {
	t.Setenv("DESK_LLM_PROVIDER", "")
	t.Setenv("DESK_LLM_BASE_URL", "")
	t.Setenv("DESK_LLM_MODEL", "")
	t.Setenv("DESK_LLM_API_KEY", "")
	t.Setenv("XAI_API_KEY", "")
	t.Setenv("DESK_XAI_MODEL", "")

	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	initialEnv := strings.Join([]string{
		"DESK_MODE=demo",
		"DESK_EXECUTION_MODE=paper",
		"DESK_LLM_ENABLED=true",
		"DESK_LLM_PROVIDER=openai-compatible",
		"DESK_LLM_BASE_URL=https://openrouter.ai/api/v1",
		"DESK_LLM_MODEL=qwen/qwen3-coder:free",
		"DESK_LLM_API_KEY=sk-or-original",
	}, "\n") + "\n"
	if err := os.WriteFile(envPath, []byte(initialEnv), 0o600); err != nil {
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

	// Switch to xAI Console 2026 via POST /api/settings.
	postBody := `{
		"mode":"demo",
		"execution_mode":"paper",
		"llm_enabled":true,
		"llm_provider":"xai",
		"llm_base_url":"https://openrouter.ai/api/v1",
		"llm_model":"qwen/qwen3-coder:free",
		"xai_model":"grok-4-1-fast",
		"xai_x_search":true,
		"xai_web_search":false,
		"xai_allowed_handles":"@lookonchain, solana",
		"xai_api_key":"xai-saved-key"
	}`
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/settings", strings.NewReader(postBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Desk-CSRF", "1")
	for _, ck := range cookies {
		req.AddCookie(ck)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		OK       bool             `json:"ok"`
		Settings SettingsSnapshot `json:"settings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !out.OK {
		t.Fatalf("POST /api/settings failed: status=%d out=%+v", resp.StatusCode, out)
	}
	if out.Settings.LLMProvider != "xai" || out.Settings.XAIModel != "grok-4-1-fast" || !out.Settings.XAIXSearch || out.Settings.XAIAllowedHandles != "lookonchain,solana" {
		t.Fatalf("unexpected xai settings snapshot: %+v", out.Settings)
	}
	if !out.Settings.HasXAIAPIKey || !out.Settings.HasLLMAPIKey {
		t.Fatalf("expected both xai and openrouter keys preserved: %+v", out.Settings)
	}
	// UI snapshot keeps OpenRouter URL/model ready for instant switch-back!
	if out.Settings.LLMBaseURL != "https://openrouter.ai/api/v1" || out.Settings.LLMModel != "qwen/qwen3-coder:free" {
		t.Fatalf("expected OpenRouter URL/model preserved in snapshot: base=%q model=%q", out.Settings.LLMBaseURL, out.Settings.LLMModel)
	}
	// Active Crew config uses xAI Responses API endpoint + grok-4-1-fast + XAI_API_KEY!
	activeCfg := crew.ConfigSnapshot()
	if activeCfg.LLMBaseURL != XAIBaseURL || activeCfg.LLMModel != "grok-4-1-fast" || activeCfg.LLMAPIKey != "xai-saved-key" {
		t.Fatalf("unexpected active crew config: %+v", activeCfg)
	}

	// Switch back to openai-compatible without retyping any keys: OpenRouter must work immediately!
	switchBack := `{
		"mode":"demo",
		"execution_mode":"paper",
		"llm_enabled":true,
		"llm_provider":"openai-compatible",
		"llm_base_url":"https://openrouter.ai/api/v1",
		"llm_model":"qwen/qwen3-coder:free"
	}`
	req2, _ := http.NewRequest(http.MethodPost, baseURL+"/api/settings", strings.NewReader(switchBack))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Desk-CSRF", "1")
	for _, ck := range cookies {
		req2.AddCookie(ck)
	}
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("switch-back POST /api/settings status = %d, want 200", resp2.StatusCode)
	}
	backCfg := crew.ConfigSnapshot()
	if backCfg.LLMProvider != "openai-compatible" || backCfg.LLMBaseURL != "https://openrouter.ai/api/v1" || backCfg.LLMModel != "qwen/qwen3-coder:free" || backCfg.LLMAPIKey != "sk-or-original" || backCfg.XAIAPIKey != "xai-saved-key" {
		t.Fatalf("unexpected switch-back config: %+v", backCfg)
	}
}
