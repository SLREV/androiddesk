package desk

import (
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "strings"
    "testing"
)

func TestLLMAdvisoryOpenAICompatible(t *testing.T) {
    server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer secret" { t.Errorf("unexpected request: %s", r.URL.Path) }
        var body struct { Model string `json:"model"`; Messages []struct { Content string `json:"content"` } `json:"messages"` }
        if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "test-model" { t.Errorf("bad request body: %v", err) }
        for _, msg := range body.Messages { if strings.Contains(msg.Content, "private-key") { t.Error("private information sent") } }
        w.Header().Set("Content-Type", "application/json")
        _, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Liquidity is risky."}}]}`))
    }))
    defer server.Close()
    c := &Crew{cfg: &Config{LLMBaseURL: server.URL + "/v1", LLMAPIKey: "secret", LLMModel: "test-model"}, httpClient: server.Client()}
    advice, err := c.llmAdvice(TokenCandidate{Mint: "private-key", LiquidityUSD: 42})
    if err != nil || advice != "Liquidity is risky." { t.Fatalf("advice=%q error=%v", advice, err) }
    c.cfg.LLMBaseURL = "http://example.com/v1"
    if _, err = c.llmAdvice(TokenCandidate{}); err == nil { t.Fatal("plaintext endpoint accepted") }
}

func TestConfigReloadAndLiveLocked(t *testing.T) {
    t.Setenv("DESK_LLM_MODEL", "")
    path := filepath.Join(t.TempDir(), ".env")
    write := func(text string) { t.Helper(); if err := os.WriteFile(path, []byte(text), 0600); err != nil { t.Fatal(err) } }
    write("DESK_EXECUTION_MODE=live\nDESK_LLM_API_KEY=one\n")
    first := LoadConfig(path)
    if first.LLMAPIKey != "one" { t.Fatalf("key = %q", first.LLMAPIKey) }
    if armed, _ := first.IsLiveExecutionArmed(); armed { t.Fatal("live trading armed") }
    write("DESK_LLM_API_KEY=two\n")
    second := LoadConfig(path)
    if second.LLMAPIKey != "two" || second.ExecutionMode != "paper" { t.Fatal("settings did not reload") }
}

func TestLiveSwapDisabled(t *testing.T) {
    w := &WalletClient{}
    if result := w.swapTokens("a", "b", "1", true); result.Error == "" { t.Fatal("live swap permitted") }
}

func TestLiveScoutDoesNotFallBackToDemo(t *testing.T) {
    c := &Crew{httpClient: &http.Client{Transport: failingTransport{}}}
    if got := c.runScout("live"); len(got) != 0 { t.Fatalf("unexpected candidates: %v", got) }
}

type failingTransport struct{}
func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, os.ErrNotExist }
