package desk

import (
    "bytes"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "net/http"
    "net/url"
    "strings"
    "time"
)

// llmAdvice uses the OpenAI-compatible chat completions API. It is deliberately
// advisory: neither its output nor a failure can modify the trading decision.
func (c *Crew) llmAdvice(t TokenCandidate) (string, error) {
    u, err := url.Parse(strings.TrimRight(c.cfg.LLMBaseURL, "/"))
    if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || c.cfg.LLMAPIKey == "" || c.cfg.LLMModel == "" {
        return "", errors.New("invalid LLM configuration")
    }
    u.Path = strings.TrimRight(u.Path, "/") + "/chat/completions"
    payload := map[string]any{
        "model": c.cfg.LLMModel,
        "messages": []map[string]string{
            {"role": "system", "content": "Briefly describe market risks based only on the supplied numeric data. This is advisory, not trading instructions. Reply in one short sentence."},
            {"role": "user", "content": fmt.Sprintf("Liquidity USD: %.2f; volume 1h USD: %.2f; price change 1h percent: %.2f.", t.LiquidityUSD, t.VolumeH1USD, t.ChangeH1Pct)},
        },
        "max_tokens": 100,
    }
    data, err := json.Marshal(payload)
    if err != nil { return "", err }
    req, err := http.NewRequest(http.MethodPost, u.String(), bytes.NewReader(data))
    if err != nil { return "", err }
    req.Header.Set("Content-Type", "application/json")
    req.Header.Set("Authorization", "Bearer " + c.cfg.LLMAPIKey)
    client := *c.httpClient
    client.Timeout = 12 * time.Second
    client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
    resp, err := client.Do(req)
    if err != nil { return "", err }
    defer resp.Body.Close()
    if resp.StatusCode < 200 || resp.StatusCode >= 300 { return "", errors.New("provider request failed") }
    var result struct { Choices []struct { Message struct { Content string `json:"content"` } `json:"message"` } `json:"choices"` }
    if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&result); err != nil || len(result.Choices) == 0 { return "", errors.New("invalid provider response") }
    text := strings.Join(strings.Fields(result.Choices[0].Message.Content), " ")
    if text == "" { return "", errors.New("empty provider response") }
    // Limit untrusted provider output stored in logs.
    runes := []rune(text)
    if len(runes) > 300 { text = string(runes[:300]) }
    return text, nil
}
