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
	return c.chatCompletionWithOptions(ctx, systemPrompt, userPrompt, maxTokens, 300, 20*time.Second)
}

func (c *Crew) chatCompletionWithOptions(ctx context.Context, systemPrompt, userPrompt string, maxTokens, maxRunes int, timeout time.Duration) (string, error) {
	c.mu.RLock()
	cfg := c.cfg
	httpClient := c.httpClient
	c.mu.RUnlock()

	if cfg == nil {
		return "", errors.New("invalid LLM configuration")
	}
	apiKey := cleanAPIKey(cfg.LLMAPIKey)
	u, err := ValidateHTTPSURL(strings.TrimRight(cfg.LLMBaseURL, "/"))
	if err != nil || apiKey == "" || cfg.LLMModel == "" {
		return "", errors.New("invalid LLM configuration")
	}
	if cfg.LLMProvider == "openai-compatible" && strings.HasPrefix(apiKey, "vck_") && !strings.Contains(strings.ToLower(u.Host), "vercel") {
		return "", errors.New("konfigurasi tidak cocok: API key Vercel (vck_...) dipakai pada provider OpenAI-Compatible — ubah Provider AI ke Vercel AI Gateway di Pengaturan")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/chat/completions"

	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	if maxRunes <= 0 {
		maxRunes = 300
	}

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

	var client http.Client
	if httpClient != nil {
		client = *httpClient
	} else {
		client = *newMobileHTTPClient(timeout)
	}
	client.Timeout = timeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	var resp *http.Response
	for attempt := 0; attempt < 2; attempt++ {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(data))
		if reqErr != nil {
			return "", reqErr
		}
		req.Header.Set("Content-Type", "application/json")
		setStandardJSONHeaders(req)
		req.Header.Set("Authorization", "Bearer "+apiKey)

		resp, err = client.Do(req)
		if err == nil {
			break
		}
		if attempt == 0 && isTransientNetworkError(ctx, err) {
			client.CloseIdleConnections()
			select {
			case <-ctx.Done():
				return "", errors.New(sanitizeNetworkError(ctx.Err()))
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}
		return "", errors.New(sanitizeNetworkError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return "", errors.New(formatLLMHTTPError(resp.StatusCode, cfg.LLMProvider, errBody))
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 128*1024)).Decode(&result); err != nil || len(result.Choices) == 0 {
		return "", errors.New("invalid provider response")
	}
	rawText := strings.TrimSpace(result.Choices[0].Message.Content)
	if rawText == "" {
		rawText = strings.TrimSpace(result.Choices[0].Message.Reasoning)
	}
	if rawText == "" {
		rawText = strings.TrimSpace(result.Choices[0].Message.ReasoningContent)
	}
	text := strings.Join(strings.Fields(rawText), " ")
	if text == "" {
		return "", errors.New("empty provider response")
	}
	runes := []rune(text)
	if len(runes) > maxRunes {
		text = string(runes[:maxRunes])
	}
	return text, nil
}

func extractProviderErrorDetail(body []byte) (detail, errType string) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "", ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "<!doctype") || strings.HasPrefix(lower, "<html") {
		if strings.Contains(lower, "vercel security checkpoint") || strings.Contains(lower, "vercel") {
			return "diblokir Vercel Security Checkpoint", "waf_block"
		}
		if strings.Contains(lower, "cloudflare") || strings.Contains(lower, "just a moment") {
			return "diblokir Cloudflare WAF", "waf_block"
		}
		return "halaman HTML blokir dari gateway/WAF", "waf_block"
	}
	var envelope struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		switch e := envelope.Error.(type) {
		case map[string]any:
			if m, ok := e["message"].(string); ok && strings.TrimSpace(m) != "" {
				detail = strings.TrimSpace(m)
			}
			if t, ok := e["type"].(string); ok && strings.TrimSpace(t) != "" {
				errType = strings.TrimSpace(t)
			} else if c, ok := e["code"].(string); ok && strings.TrimSpace(c) != "" {
				errType = strings.TrimSpace(c)
			}
		case string:
			if strings.TrimSpace(e) != "" {
				detail = strings.TrimSpace(e)
			}
		}
		if detail == "" && strings.TrimSpace(envelope.Message) != "" {
			detail = strings.TrimSpace(envelope.Message)
		}
		if detail == "" && strings.TrimSpace(envelope.Detail) != "" {
			detail = strings.TrimSpace(envelope.Detail)
		}
	}
	if detail == "" {
		detail = strings.Join(strings.Fields(trimmed), " ")
	}
	detail = truncate(redactSecretsInText(detail), 180)
	return detail, errType
}

func formatLLMHTTPError(status int, provider string, body []byte) string {
	detail, errType := extractProviderErrorDetail(body)
	base := fmt.Sprintf("provider HTTP %d", status)
	if detail != "" {
		if errType != "" && !strings.Contains(strings.ToLower(detail), strings.ToLower(errType)) {
			base = fmt.Sprintf("provider HTTP %d (%s): %s", status, errType, detail)
		} else {
			base = fmt.Sprintf("provider HTTP %d: %s", status, detail)
		}
	}
	lowerDetail := strings.ToLower(detail + " " + errType)
	switch status {
	case http.StatusUnauthorized:
		return base + " — periksa API key di Pengaturan"
	case http.StatusForbidden:
		if strings.Contains(lowerDetail, "credit card") || strings.Contains(lowerDetail, "customer_verification_required") || strings.Contains(lowerDetail, "billing") || strings.Contains(lowerDetail, "credits") {
			return base + " — Vercel AI Gateway butuh kartu kredit/billing aktif (atau pakai OpenAI-Compatible: OpenRouter/Groq/xAI/OpenAI)"
		}
		if provider == "vercel" {
			return base + " — pastikan memakai AI Gateway Key (vck_...) dengan billing/kredit aktif & team sesuai, atau ganti provider ke OpenAI-Compatible (OpenRouter/Groq/xAI/OpenAI)"
		}
		return base + " — cek izin API key, saldo/billing provider, atau ganti Base URL/model"
	case http.StatusNotFound:
		return base + " — periksa nama model atau Base URL di Pengaturan"
	case http.StatusTooManyRequests:
		return base + " — rate limit / kuota API habis"
	default:
		return base
	}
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
	c.mu.RLock()
	directive := strings.TrimSpace(c.state.AIStrategyPrompt)
	c.mu.RUnlock()

	system := `You are a conservative Solana meme-token risk analyst. Assess momentum, buy/sell pressure, liquidity-to-mcap ratio, and on-chain safety using ONLY the supplied verified numeric metrics. Never override deterministic hard rules. Reply with compact JSON only: {"verdict":"BUY|CAUTION|AVOID","confidence":0-100,"score_delta":-15..5,"summary":"one short sentence"}.`
	if directive != "" {
		system += " User strategy preference (strictly within safety bounds): " + truncate(directive, 260)
	}
	user := fmt.Sprintf(
		"Symbol=%s; DeterministicScore=%d; LiquidityUSD=%.2f; MarketCapUSD=%.2f; Volume5mUSD=%.2f; Volume1hUSD=%.2f; Change5mPct=%.2f; Change1hPct=%.2f; Buys5m=%d; Sells5m=%d; Buys1h=%d; Sells1h=%d; PairAgeMin=%.0f; Top10Pct=%.2f; DevPct=%.2f; BundledPct=%.2f; MintRevoked=%t; FreezeRevoked=%t; LPSafe=%t.",
		t.Symbol, t.Score, t.LiquidityUSD, t.MarketCapUSD, t.VolumeM5USD, t.VolumeH1USD, t.ChangeM5Pct, t.ChangeH1Pct,
		t.BuysM5, t.SellsM5, t.BuysH1, t.SellsH1, t.PairAgeMin, t.Top10Pct, t.DevPct, t.BundledPct, t.MintRevoked, t.FreezeRevoked, t.LPSafe,
	)
	raw, err := c.chatCompletionWithOptions(ctx, system, user, 220, 450, 22*time.Second)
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
	reply, err = c.chatCompletionWithOptions(ctx, "Reply with OK and nothing else.", "ping", 120, 120, 22*time.Second)
	latencyMs = time.Since(start).Milliseconds()
	return reply, provider, model, latencyMs, err
}
