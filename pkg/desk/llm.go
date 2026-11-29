package desk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

func (c *Crew) chatCompletionContext(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) (string, error) {
	c.mu.RLock()
	cfg := c.cfg
	httpClient := c.httpClient
	c.mu.RUnlock()

	if cfg == nil {
		return "", errors.New("invalid LLM configuration")
	}
	u, err := ValidateHTTPSURL(strings.TrimRight(cfg.LLMBaseURL, "/"))
	if err != nil || cfg.LLMAPIKey == "" || cfg.LLMModel == "" {
		return "", errors.New("invalid LLM configuration")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/chat/completions"

	payload := map[string]any{
		"model": cfg.LLMModel,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userPrompt},
		},
		"max_tokens": maxTokens,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.LLMAPIKey)

	var client http.Client
	if httpClient != nil {
		client = *httpClient
	}
	client.Timeout = 12 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("provider HTTP %d", resp.StatusCode)
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&result); err != nil || len(result.Choices) == 0 {
		return "", errors.New("invalid provider response")
	}
	text := strings.Join(strings.Fields(result.Choices[0].Message.Content), " ")
	if text == "" {
		return "", errors.New("empty provider response")
	}
	runes := []rune(text)
	if len(runes) > 300 {
		text = string(runes[:300])
	}
	return text, nil
}

// llmAdvice uses the OpenAI-compatible chat completions API for concise advisory risk commentary.
func (c *Crew) llmAdvice(t TokenCandidate) (string, error) {
	return c.llmAdviceWithContext(context.Background(), t)
}

func (c *Crew) llmAdviceWithContext(ctx context.Context, t TokenCandidate) (string, error) {
	system := "Briefly describe market risks based only on the supplied numeric data. This is advisory, not trading instructions. Reply in one short sentence."
	user := fmt.Sprintf("Liquidity USD: %.2f; volume 1h USD: %.2f; price change 1h percent: %.2f.", t.LiquidityUSD, t.VolumeH1USD, t.ChangeH1Pct)
	return c.chatCompletionContext(ctx, system, user, 100)
}

// llmAssessCandidateContext asks the configured LLM API for a structured JSON risk assessment
// using only verified numeric and on-chain safety metrics (never private keys or raw token descriptions).
func (c *Crew) llmAssessCandidateContext(ctx context.Context, t TokenCandidate) (LLMAssessment, error) {
	system := `You are a conservative Solana meme-token risk analyst. Assess the supplied verified numeric metrics only. Reply with compact JSON only: {"verdict":"BUY|CAUTION|AVOID","confidence":0-100,"score_delta":-15..5,"summary":"one short sentence"}.`
	user := fmt.Sprintf(
		"DeterministicScore=%d; LiquidityUSD=%.2f; Volume1hUSD=%.2f; Change1hPct=%.2f; Top10Pct=%.2f; DevPct=%.2f; BundledPct=%.2f; MintRevoked=%t; FreezeRevoked=%t; LPSafe=%t.",
		t.Score, t.LiquidityUSD, t.VolumeH1USD, t.ChangeH1Pct, t.Top10Pct, t.DevPct, t.BundledPct, t.MintRevoked, t.FreezeRevoked, t.LPSafe,
	)
	raw, err := c.chatCompletionContext(ctx, system, user, 140)
	if err != nil {
		return LLMAssessment{}, err
	}
	return parseLLMAssessment(raw), nil
}

func parseLLMAssessment(raw string) LLMAssessment {
	clean := strings.TrimSpace(raw)
	if strings.HasPrefix(clean, "```") {
		clean = strings.TrimPrefix(clean, "```json")
		clean = strings.TrimPrefix(clean, "```JSON")
		clean = strings.TrimPrefix(clean, "```")
		clean = strings.TrimSuffix(clean, "```")
		clean = strings.TrimSpace(clean)
	}
	if start := strings.IndexByte(clean, '{'); start >= 0 {
		if end := strings.LastIndexByte(clean, '}'); end > start {
			var parsed LLMAssessment
			if err := json.Unmarshal([]byte(clean[start:end+1]), &parsed); err == nil {
				verdict := strings.ToUpper(strings.TrimSpace(parsed.Verdict))
				if verdict != "BUY" && verdict != "AVOID" {
					verdict = "CAUTION"
				}
				parsed.Verdict = verdict
				if parsed.Confidence < 0 {
					parsed.Confidence = 0
				} else if parsed.Confidence > 100 {
					parsed.Confidence = 100
				}
				if parsed.ScoreDelta < -15 {
					parsed.ScoreDelta = -15
				} else if parsed.ScoreDelta > 5 {
					parsed.ScoreDelta = 5
				}
				summary := strings.Join(strings.Fields(parsed.Summary), " ")
				if summary == "" {
					summary = clean
				}
				parsed.Summary = truncate(summary, 240)
				return parsed
			}
		}
	}
	return LLMAssessment{
		Verdict:    "CAUTION",
		Confidence: 50,
		ScoreDelta: 0,
		Summary:    truncate(clean, 240),
	}
}

// TestLLMConnectionContext performs a minimal live connectivity check against the configured LLM API.
func (c *Crew) TestLLMConnectionContext(ctx context.Context) (reply, provider, model string, latencyMs int64, err error) {
	cfg := c.ConfigSnapshot()
	provider = cfg.LLMProvider
	model = cfg.LLMModel
	start := time.Now()
	reply, err = c.chatCompletionContext(ctx, "Reply with OK and nothing else.", "ping", 20)
	latencyMs = time.Since(start).Milliseconds()
	return reply, provider, model, latencyMs, err
}
