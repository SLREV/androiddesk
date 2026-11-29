package desk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestFetchPairDetailsEnrichedMetricsAndAnalystScore(t *testing.T) {
	const testMint = "DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263"
	createdMs := time.Now().Add(-90 * time.Minute).UnixMilli()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/"+testMint) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pairs": []map[string]any{
				{
					"chainId":       "solana",
					"dexId":         "raydium",
					"pairCreatedAt": createdMs,
					"baseToken": map[string]any{
						"address": testMint,
						"symbol":  "BONK",
						"name":    "Bonk",
					},
					"priceUsd":  "0.000025",
					"marketCap": 2500000,
					"fdv":       2600000,
					"liquidity": map[string]any{"usd": 120000},
					"volume":    map[string]any{"m5": 8500, "h1": 95000, "h24": 880000},
					"priceChange": map[string]any{
						"m5": 6.4,
						"h1": 22.5,
					},
					"txns": map[string]any{
						"m5": map[string]any{"buys": 42, "sells": 14},
						"h1": map[string]any{"buys": 210, "sells": 95},
					},
				},
			},
		})
	}))
	defer srv.Close()

	c := &Crew{
		httpClient:      srv.Client(),
		dexPairsBaseURL: srv.URL + "/tokens/",
	}
	tc, ok := c.fetchPairDetailsContext(context.Background(), testMint)
	if !ok {
		t.Fatal("expected fetchPairDetailsContext to succeed")
	}
	if tc.Symbol != "BONK" || tc.LiquidityUSD != 120000 || tc.VolumeM5USD != 8500 || tc.VolumeH1USD != 95000 || tc.VolumeH24USD != 880000 {
		t.Fatalf("unexpected volume/liquidity metrics: %+v", tc)
	}
	if tc.BuysM5 != 42 || tc.SellsM5 != 14 || tc.BuysH1 != 210 || tc.SellsH1 != 95 {
		t.Fatalf("unexpected txns metrics: %+v", tc)
	}
	if tc.MarketCapUSD != 2500000 || tc.FDVUSD != 2600000 || tc.PairAgeMin < 80 {
		t.Fatalf("unexpected mcap/age metrics: %+v", tc)
	}
	if tc.DataComplete {
		t.Fatal("DataComplete must remain false until RPC + RugCheck complete")
	}

	scored := c.runAnalyst(tc)
	if !strings.Contains(scored.AnalystNote, "b/s5m=42/14") || !strings.Contains(scored.AnalystNote, "mcap=$2500k") {
		t.Fatalf("expected enriched analyst note, got %q", scored.AnalystNote)
	}
}

func TestLLMReasoningFallbackWhenContentEmpty(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"","reasoning":"OK"}}]}`))
	}))
	defer srv.Close()

	c := &Crew{
		cfg: &Config{
			LLMProvider: "openai-compatible",
			LLMBaseURL:  srv.URL + "/v1",
			LLMAPIKey:   "sk-or-test-key",
			LLMModel:    "nvidia/nemotron-3-ultra-550b-a55b:free",
		},
		httpClient: srv.Client(),
	}
	reply, _, _, _, err := c.TestLLMConnectionContext(context.Background())
	if err != nil {
		t.Fatalf("expected reasoning fallback to succeed, got err: %v", err)
	}
	if reply != "OK" {
		t.Fatalf("reply = %q, want OK", reply)
	}
}

func TestRunAICommandAntiHallucinationAndWatchlistForwarding(t *testing.T) {
	const (
		goodMint   = "DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263"
		avoidMint  = "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"
		promptMint = "JUPyiwrYJFskUPiHa7hkeR8VUtAeFoSYbKedZNsDvCN"
		fakeMint   = "FakeHallucinatedMint11111111111111111111111"
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/feed/boosts":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"chainId": "solana", "tokenAddress": goodMint},
				{"chainId": "solana", "tokenAddress": avoidMint},
			})
		case "/tokens/" + goodMint:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pairs": []map[string]any{{
					"chainId": "solana", "dexId": "raydium",
					"baseToken":   map[string]any{"address": goodMint, "symbol": "BONK", "name": "Bonk"},
					"priceUsd":    "0.00003",
					"marketCap":   1500000,
					"liquidity":   map[string]any{"usd": 110000},
					"volume":      map[string]any{"m5": 9200, "h1": 84000, "h24": 600000},
					"priceChange": map[string]any{"m5": 5.5, "h1": 18.2},
					"txns":        map[string]any{"m5": map[string]any{"buys": 35, "sells": 10}, "h1": map[string]any{"buys": 180, "sells": 70}},
				}},
			})
		case "/tokens/" + avoidMint:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pairs": []map[string]any{{
					"chainId": "solana", "dexId": "raydium",
					"baseToken":   map[string]any{"address": avoidMint, "symbol": "DUMP", "name": "Dump"},
					"priceUsd":    "0.0012",
					"marketCap":   300000,
					"liquidity":   map[string]any{"usd": 18000},
					"volume":      map[string]any{"m5": 2100, "h1": 12000},
					"priceChange": map[string]any{"m5": -14.0, "h1": -32.0},
					"txns":        map[string]any{"m5": map[string]any{"buys": 4, "sells": 29}},
				}},
			})
		case "/tokens/" + promptMint:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pairs": []map[string]any{{
					"chainId": "solana", "dexId": "orca",
					"baseToken":   map[string]any{"address": promptMint, "symbol": "JUPX", "name": "JupX"},
					"priceUsd":    "0.85",
					"marketCap":   900000,
					"liquidity":   map[string]any{"usd": 85000},
					"volume":      map[string]any{"m5": 4500, "h1": 40000},
					"priceChange": map[string]any{"m5": 3.1, "h1": 11.4},
					"txns":        map[string]any{"m5": map[string]any{"buys": 20, "sells": 8}},
				}},
			})
		case "/v1/chat/completions":
			// Verify prompt mint was included in live table sent to LLM.
			var reqBody struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			if len(reqBody.Messages) < 2 || !strings.Contains(reqBody.Messages[1].Content, promptMint) {
				t.Errorf("expected explicit prompt mint %s in LLM user message", promptMint)
			}
			replyJSON, _ := json.Marshal(map[string]any{
				"analysis":  "BONK dan JUPX menunjukkan momentum 5m kuat dengan rasio beli sehat.",
				"directive": "Prioritaskan koin dengan buys 5m > 2x sells 5m dan likuiditas > $60k.",
				"picks": []map[string]any{
					{"mint": goodMint, "symbol": "BONK", "verdict": "BUY", "reason": "Tekanan beli 5m kuat (35/10)"},
					{"mint": avoidMint, "symbol": "DUMP", "verdict": "AVOID", "reason": "Likuiditas tipis & distribusi"},
					{"mint": fakeMint, "symbol": "FAKE", "verdict": "BUY", "reason": "Hallucinated coin not in feed"},
				},
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"content": string(replyJSON)}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &Config{
		DataDir:       t.TempDir(),
		Mode:          "live",
		ExecutionMode: "paper",
		Paper:         true,
		IntervalSec:   8,
		LLMProvider:   "openai-compatible",
		LLMBaseURL:    srv.URL + "/v1",
		LLMModel:      "nvidia/nemotron-3-ultra-550b-a55b:free",
		LLMAPIKey:     "sk-or-test",
	}
	crew := NewCrew(cfg)
	crew.httpClient = srv.Client()
	crew.dexFeedURLs = []string{srv.URL + "/feed/boosts"}
	crew.dexPairsBaseURL = srv.URL + "/tokens/"

	rec, err := crew.RunAICommandContext(context.Background(), AICommandRequest{
		Prompt:        "Cek koin potensial termasuk " + promptMint + " dan teruskan ke Scout & Analyst",
		AutoForward:   true,
		SaveDirective: true,
	})
	if err != nil {
		t.Fatalf("RunAICommandContext failed: %v", err)
	}
	if rec.ScannedCount != 3 {
		t.Fatalf("ScannedCount = %d, want 3", rec.ScannedCount)
	}
	if len(rec.Picks) != 2 {
		t.Fatalf("expected 2 verified picks (fake stripped), got %d: %+v", len(rec.Picks), rec.Picks)
	}
	for _, pk := range rec.Picks {
		if pk.Mint == fakeMint {
			t.Fatal("hallucinated mint was not filtered out")
		}
	}
	if rec.ForwardedCnt != 1 {
		t.Fatalf("ForwardedCnt = %d, want 1 (only non-AVOID BONK)", rec.ForwardedCnt)
	}

	st := crew.StateSnapshot()
	if len(st.AIWatchlist) != 1 || st.AIWatchlist[0].Mint != goodMint {
		t.Fatalf("unexpected AIWatchlist: %+v", st.AIWatchlist)
	}
	if !strings.Contains(st.AIStrategyPrompt, "buys 5m") {
		t.Fatalf("expected saved AIStrategyPrompt, got %q", st.AIStrategyPrompt)
	}

	// Verify Scout picks up AI Watchlist with source="ai_watchlist" and Filter STILL fails closed without RPC/RugCheck.
	discovered := crew.discoverLiveCandidatesContext(context.Background(), nil, 5, false)
	if len(discovered) == 0 || discovered[0].Mint != goodMint || discovered[0].Source != "ai_watchlist" {
		t.Fatalf("expected AI watchlist priority in Scout, got %+v", discovered)
	}
	if ok, reason := runFilter(discovered[0]); ok || !strings.Contains(reason, "rule #8") {
		t.Fatalf("AI watchlist coin must still fail closed on rule #8 without complete safety data: ok=%v reason=%q", ok, reason)
	}
}

func TestDashboardAICommandEndpointAuthCSRFAndWatchlistControls(t *testing.T) {
	const testMint = "DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263"

	mockLLM := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"analysis\":\"Analisa demo berhasil.\",\"picks\":[]}"}}]}`))
	}))
	defer mockLLM.Close()

	cfg := &Config{
		DataDir:       t.TempDir(),
		Bind:          "127.0.0.1",
		Port:          0,
		Mode:          "demo",
		ExecutionMode: "paper",
		Paper:         true,
		IntervalSec:   8,
		LLMProvider:   "openai-compatible",
		LLMBaseURL:    mockLLM.URL + "/v1",
		LLMModel:      "test-model",
		LLMAPIKey:     "secret-key",
	}
	crew := NewCrew(cfg)
	crew.httpClient = mockLLM.Client()
	crew.dexFeedURLs = []string{mockLLM.URL + "/empty-feed"} // forces clean fallback to demo candidates
	crew.dexPairsBaseURL = mockLLM.URL + "/tokens/"

	srv := NewServer(cfg, crew)
	address, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := u.Scheme + "://" + u.Host

	// 1. Unauthenticated request must return 401.
	resp, err := http.Post(baseURL+"/api/ai/command", "application/json", strings.NewReader(`{"prompt":"cek koin"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", resp.StatusCode)
	}

	// Obtain auth session cookie via login redirect URL (?token=...).
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	loginResp, err := client.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	cookies := loginResp.Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}

	// 2. Missing CSRF header must return 403.
	reqNoCSRF, _ := http.NewRequest(http.MethodPost, baseURL+"/api/ai/command", strings.NewReader(`{"prompt":"cek koin"}`))
	reqNoCSRF.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		reqNoCSRF.AddCookie(c)
	}
	resp2, err := client.Do(reqNoCSRF)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("missing CSRF status = %d, want 403", resp2.StatusCode)
	}

	// 3. Valid authenticated + CSRF POST /api/ai/command succeeds.
	reqOK, _ := http.NewRequest(http.MethodPost, baseURL+"/api/ai/command", strings.NewReader(`{"prompt":"cek koin potensial","auto_forward":true,"save_directive":true}`))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.Header.Set("X-Desk-CSRF", "1")
	for _, c := range cookies {
		reqOK.AddCookie(c)
	}
	resp3, err := client.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("valid /api/ai/command status = %d, want 200", resp3.StatusCode)
	}
	var cmdOut struct {
		OK     bool            `json:"ok"`
		Record AICommandRecord `json:"record"`
	}
	if err := json.NewDecoder(resp3.Body).Decode(&cmdOut); err != nil {
		t.Fatal(err)
	}
	if !cmdOut.OK || cmdOut.Record.Analysis != "Analisa demo berhasil." {
		t.Fatalf("unexpected /api/ai/command payload: %+v", cmdOut)
	}

	// 4. Test manual forward_watchlist + clear_watchlist via /api/control.
	postCtrl := func(body string) int {
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/control", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Desk-CSRF", "1")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		return r.StatusCode
	}
	if code := postCtrl(`{"action":"forward_watchlist","mint":"` + testMint + `","symbol":"BONK","verdict":"WATCH","reason":"test"}`); code != http.StatusOK {
		t.Fatalf("forward_watchlist status = %d, want 200", code)
	}
	if got := len(crew.StateSnapshot().AIWatchlist); got != 1 {
		t.Fatalf("AIWatchlist len = %d, want 1", got)
	}
	if code := postCtrl(`{"action":"clear_watchlist"}`); code != http.StatusOK {
		t.Fatalf("clear_watchlist status = %d, want 200", code)
	}
	if got := len(crew.StateSnapshot().AIWatchlist); got != 0 {
		t.Fatalf("AIWatchlist len after clear = %d, want 0", got)
	}
}
