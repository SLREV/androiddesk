package desk

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Clear these variables even when the developer's shell has provider credentials.
func clearLLMEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"DESK_LLM_PROVIDER", "DESK_LLM_ENABLED", "DESK_LLM_BASE_URL", "DESK_LLM_MODEL", "DESK_LLM_API_KEY", "AI_GATEWAY_API_KEY", "XAI_API_KEY", "DESK_GROK_MODEL"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVercelPresetConfig(t *testing.T) {
	clearLLMEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	content := `DESK_LLM_ENABLED=true
DESK_LLM_PROVIDER=vercel
DESK_LLM_BASE_URL=https://api.x.ai/v1
DESK_LLM_API_KEY=old-generic-key
XAI_API_KEY=old-xai-key
AI_GATEWAY_API_KEY=vercel-key
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(path)
	if !cfg.LLMEnabled || cfg.LLMBaseURL != "https://ai-gateway.vercel.sh/v1" || cfg.LLMModel != "openai/gpt-4o-mini" || cfg.LLMAPIKey != "vercel-key" {
		t.Fatal("Vercel preset did not use the expected endpoint, model and credential")
	}
	// Saved Android settings are re-read on restart without retaining old keys.
	if err := os.WriteFile(path, []byte(strings.Replace(content, "vercel-key", "rotated-key", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if got := LoadConfig(path).LLMAPIKey; got != "rotated-key" {
		t.Fatal("updated Vercel key was not reloaded")
	}
	// An explicit model selects another provider through the gateway.
	t.Setenv("DESK_LLM_MODEL", "anthropic/claude-sonnet-4.6")
	if got := LoadConfig(path).LLMModel; got != "anthropic/claude-sonnet-4.6" {
		t.Fatalf("model = %q", got)
	}
	// The Vercel preset must not fall back to a different provider's key.
	t.Setenv("AI_GATEWAY_API_KEY", "")
	if got := LoadConfig(path).LLMAPIKey; got != "" {
		t.Fatal("Vercel reused a different provider's credential")
	}
}

func TestProviderCompatibilityAndUnknownProvider(t *testing.T) {
	clearLLMEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	content := "XAI_API_KEY=xai-key\nDESK_GROK_MODEL=grok-test\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(path)
	if cfg.LLMBaseURL != "https://api.x.ai/v1" || cfg.LLMAPIKey != "xai-key" || cfg.LLMModel != "grok-test" {
		t.Fatal("legacy xAI configuration changed")
	}
	t.Setenv("DESK_LLM_PROVIDER", "vercell")
	cfg = LoadConfig(path)
	if cfg.LLMBaseURL != "" || cfg.LLMAPIKey != "" {
		t.Fatal("unknown provider did not fail closed")
	}
}

func TestVercelRequest(t *testing.T) {
	clearLLMEnv(t)
	t.Setenv("DESK_LLM_PROVIDER", "vercel")
	t.Setenv("AI_GATEWAY_API_KEY", "test-gateway-key")
	t.Setenv("DESK_LLM_MODEL", "openai/gpt-4o-mini")
	cfg := LoadConfig(filepath.Join(t.TempDir(), "missing.env"))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-gateway-key" {
			t.Error("incorrect request path, method, or authorization")
		}
		var body struct {
			Model string `json:"model"`
			Messages []struct { Content string `json:"content"` } `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "openai/gpt-4o-mini" {
			t.Error("incorrect request body")
		}
		for _, message := range body.Messages {
			if strings.Contains(message.Content, "private-token") {
				t.Error("private data sent to gateway")
			}
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Consider liquidity risk."}}]}`))
	}))
	defer server.Close()
	// The production preset is fixed to Vercel; replace the endpoint only in this test.
	cfg.LLMBaseURL = server.URL + "/v1"
	crew := &Crew{cfg: cfg, httpClient: server.Client()}
	advice, err := crew.llmAdvice(TokenCandidate{Mint: "private-token", LiquidityUSD: 90000})
	if err != nil || advice != "Consider liquidity risk." {
		t.Fatalf("unexpected advice %q or error %v", advice, err)
	}
}

func TestVercelDoesNotFollowRedirects(t *testing.T) {
	clearLLMEnv(t)
	t.Setenv("DESK_LLM_PROVIDER", "vercel")
	t.Setenv("AI_GATEWAY_API_KEY", "test-gateway-key")
	cfg := LoadConfig(filepath.Join(t.TempDir(), "missing.env"))
	var redirected atomic.Bool
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	cfg.LLMBaseURL = server.URL + "/v1"
	crew := &Crew{cfg: cfg, httpClient: server.Client()}
	if _, err := crew.llmAdvice(TokenCandidate{}); err == nil {
		t.Fatal("redirect should have failed")
	}
	if redirected.Load() {
		t.Fatal("gateway key may have been sent to redirect target")
	}
}
