package desk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	maxAICommandPromptRunes = 600
	maxAIDirectiveRunes     = 280
	maxAIWatchlistTokens    = 5
	maxRecentAICommands     = 10
	watchlistTTL            = 60 * time.Minute
)

var promptMintCandidateRe = regexp.MustCompile(`\b[1-9A-HJ-NP-Za-km-z]{32,44}\b`)

// AICommandRequest represents a manual prompt submitted by the user from the dashboard.
type AICommandRequest struct {
	Prompt        string `json:"prompt"`
	AutoForward   bool   `json:"auto_forward"`
	SaveDirective bool   `json:"save_directive"`
	RunPass       bool   `json:"run_pass"`
}

func extractSolanaMintsFromPrompt(prompt string) []string {
	matches := promptMintCandidateRe.FindAllString(prompt, 12)
	seen := make(map[string]bool, len(matches))
	var out []string
	for _, m := range matches {
		if seen[m] || !isValidSolanaMint(m) {
			continue
		}
		// Skip pure-lowercase English words or long hex-like noise; real Solana mints have mixed case/digits.
		if m == strings.ToLower(m) || m == strings.ToUpper(m) {
			continue
		}
		seen[m] = true
		out = append(out, m)
		if len(out) >= 5 {
			break
		}
	}
	return out
}

func sanitizeUserPromptText(raw string, maxRunes int) string {
	clean := strings.ReplaceAll(raw, "\r", " ")
	clean = strings.ReplaceAll(clean, "\n", " ")
	clean = strings.ReplaceAll(clean, "\x00", "")
	clean = strings.Join(strings.Fields(clean), " ")
	return truncate(clean, maxRunes)
}

func (c *Crew) pruneExpiredWatchlistLocked(nowUnix int64) {
	if len(c.state.AIWatchlist) == 0 {
		return
	}
	kept := c.state.AIWatchlist[:0]
	for _, w := range c.state.AIWatchlist {
		if w.ExpiresUnix == 0 || w.ExpiresUnix >= nowUnix {
			kept = append(kept, w)
		}
	}
	c.state.AIWatchlist = kept
}

// AddToWatchlist inserts or refreshes a verified Solana mint in Scout/Analyst priority watchlist.
func (c *Crew) AddToWatchlist(tok WatchlistToken) bool {
	tok.Mint = strings.TrimSpace(tok.Mint)
	if !isValidSolanaMint(tok.Mint) {
		return false
	}
	tok.Symbol = truncate(strings.TrimSpace(tok.Symbol), 24)
	if tok.Symbol == "" {
		tok.Symbol = tok.Mint[:6]
	}
	tok.Reason = truncate(sanitizeUserPromptText(tok.Reason, 160), 160)
	if tok.Verdict == "" {
		tok.Verdict = "WATCH"
	}
	now := time.Now()
	tok.AddedAtWIB = nowWIBClock()
	if tok.ExpiresUnix <= 0 {
		tok.ExpiresUnix = now.Add(watchlistTTL).Unix()
	}

	c.mu.Lock()
	c.pruneExpiredWatchlistLocked(now.Unix())
	updated := false
	for i := range c.state.AIWatchlist {
		if c.state.AIWatchlist[i].Mint == tok.Mint {
			c.state.AIWatchlist[i] = tok
			updated = true
			break
		}
	}
	if !updated {
		c.state.AIWatchlist = append([]WatchlistToken{tok}, c.state.AIWatchlist...)
		if len(c.state.AIWatchlist) > maxAIWatchlistTokens {
			c.state.AIWatchlist = c.state.AIWatchlist[:maxAIWatchlistTokens]
		}
	}
	c.addLogLocked("Scout", "INFO", fmt.Sprintf("Watchlist AI → Scout/Analyst: $%s (%s) — %s", tok.Symbol, tok.Verdict, tok.Reason))
	c.state.UpdatedAt = nowISO()
	c.persistStateLocked()
	c.mu.Unlock()

	c.broadcastState()
	return true
}

// RemoveFromWatchlist removes a mint from the Scout/Analyst AI Watchlist.
func (c *Crew) RemoveFromWatchlist(mint string) {
	mint = strings.TrimSpace(mint)
	if mint == "" {
		return
	}
	c.mu.Lock()
	kept := make([]WatchlistToken, 0, len(c.state.AIWatchlist))
	for _, w := range c.state.AIWatchlist {
		if w.Mint != mint {
			kept = append(kept, w)
		}
	}
	c.state.AIWatchlist = kept
	c.state.UpdatedAt = nowISO()
	c.persistStateLocked()
	c.mu.Unlock()
	c.broadcastState()
}

// ClearWatchlist empties the Scout/Analyst AI Watchlist.
func (c *Crew) ClearWatchlist() {
	c.mu.Lock()
	c.state.AIWatchlist = nil
	c.addLogLocked("Scout", "INFO", "AI Watchlist dibersihkan")
	c.state.UpdatedAt = nowISO()
	c.persistStateLocked()
	c.mu.Unlock()
	c.broadcastState()
}

// SetAIStrategyPrompt updates or clears the persistent Analyst strategy directive.
func (c *Crew) SetAIStrategyPrompt(prompt string) {
	clean := sanitizeUserPromptText(prompt, maxAIDirectiveRunes)
	c.mu.Lock()
	c.state.AIStrategyPrompt = clean
	if clean == "" {
		c.addLogLocked("Analyst", "INFO", "Aturan strategi rutin AI dihapus (kembali ke default)")
	} else {
		c.addLogLocked("Analyst", "INFO", "Aturan strategi rutin AI diperbarui: "+clean)
	}
	c.state.UpdatedAt = nowISO()
	c.persistStateLocked()
	c.mu.Unlock()
	c.broadcastState()
}

type parsedAICommand struct {
	Analysis  string `json:"analysis"`
	Directive string `json:"directive"`
	Picks     []struct {
		Mint    string `json:"mint"`
		Symbol  string `json:"symbol"`
		Verdict string `json:"verdict"`
		Reason  string `json:"reason"`
	} `json:"picks"`
}

func parseAICommandResponse(raw string) parsedAICommand {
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
			var parsed parsedAICommand
			if err := json.Unmarshal([]byte(clean[start:end+1]), &parsed); err == nil {
				parsed.Analysis = truncate(strings.Join(strings.Fields(parsed.Analysis), " "), 900)
				parsed.Directive = truncate(strings.Join(strings.Fields(parsed.Directive), " "), maxAIDirectiveRunes)
				if parsed.Analysis == "" {
					parsed.Analysis = truncate(strings.Join(strings.Fields(clean), " "), 900)
				}
				return parsed
			}
		}
	}
	return parsedAICommand{
		Analysis: truncate(strings.Join(strings.Fields(clean), " "), 900),
	}
}

// RunAICommandContext executes a manual user prompt grounded in live DexScreener market metrics
// (Buy/Sell 5m & 1h, Volume 5m/1h, MCap, Liquidity, Pair Age), verifies picks against real fetched
// candidates (anti-hallucination), and optionally forwards picks to Scout & Analyst.
func (c *Crew) RunAICommandContext(ctx context.Context, req AICommandRequest) (AICommandRecord, error) {
	prompt := sanitizeUserPromptText(req.Prompt, maxAICommandPromptRunes)
	if prompt == "" {
		return AICommandRecord{}, errors.New("perintah AI tidak boleh kosong")
	}

	cfg := c.ConfigSnapshot()
	if cleanAPIKey(cfg.LLMAPIKey) == "" || cfg.LLMModel == "" {
		return AICommandRecord{}, errors.New("invalid LLM configuration: atur Provider AI, Model, dan API Key di ikon ⚙ terlebih dahulu")
	}
	if _, err := ValidateHTTPSURL(strings.TrimRight(cfg.LLMBaseURL, "/")); err != nil {
		return AICommandRecord{}, errors.New("invalid LLM configuration: DESK_LLM_BASE_URL HTTPS belum valid")
	}

	if ctx == nil {
		ctx = context.Background()
	}

	start := time.Now()
	explicitMints := extractSolanaMintsFromPrompt(prompt)
	candidates := c.discoverLiveCandidatesContext(ctx, explicitMints, 10, false)
	if len(candidates) == 0 && cfg.Mode == "demo" {
		candidates = c.generateDemoCandidates()
	}

	// Build verified candidate table for the LLM (never private keys or raw token descriptions).
	byMint := make(map[string]TokenCandidate, len(candidates))
	bySymbol := make(map[string][]TokenCandidate, len(candidates))
	var table strings.Builder
	for i, tc := range candidates {
		byMint[tc.Mint] = tc
		symKey := strings.ToUpper(strings.TrimSpace(tc.Symbol))
		if symKey != "" {
			bySymbol[symKey] = append(bySymbol[symKey], tc)
		}
		fmt.Fprintf(
			&table,
			"[%d] %s | mint=%s | px=$%.6f | liq=$%.0f | mcap=$%.0f | vol5m=$%.0f | vol1h=$%.0f | chg5m=%+.1f%% | chg1h=%+.1f%% | bs5m=%d/%d | bs1h=%d/%d | age=%.0fm\n",
			i+1, tc.Symbol, tc.Mint, tc.PriceUSD, tc.LiquidityUSD, tc.MarketCapUSD,
			tc.VolumeM5USD, tc.VolumeH1USD, tc.ChangeM5Pct, tc.ChangeH1Pct,
			tc.BuysM5, tc.SellsM5, tc.BuysH1, tc.SellsH1, tc.PairAgeMin,
		)
	}

	c.mu.RLock()
	openPos := append([]Position(nil), c.state.OpenPositions...)
	currentDirective := c.state.AIStrategyPrompt
	liveArmed := c.state.LiveArmed
	c.mu.RUnlock()

	var posSummary strings.Builder
	if len(openPos) == 0 {
		posSummary.WriteString("Tidak ada posisi terbuka.")
	} else {
		for _, p := range openPos {
			fmt.Fprintf(&posSummary, "%s (size=$%.2f, pnl=%+.1f%%, stop=%+.1f%%); ", p.Symbol, p.SizeUSD, p.PnLPct, p.StopFloorPct)
		}
	}

	useXSearch := cfg.LLMProvider == "xai" && cfg.XAIXSearch
	var systemPrompt string
	cmdTimeout := 35 * time.Second
	if useXSearch {
		cmdTimeout = 45 * time.Second
		systemPrompt = `Kamu adalah Asisten Analis Memecoin Solana profesional untuk Grok Bot 6-Agent Desk dengan akses x_search (X/Twitter real-time).
TUGAS:
1. Jawab perintah pengguna dalam Bahasa Indonesia yang padat, jelas, dan objektif dengan menggabungkan DATA LIVE DexScreener di bawah DAN pencarian sentimen/narasi X (Twitter) terkini via x_search.
2. Cek apakah koin di tabel sedang dibahas organik di X atau ada peringatan rug/scam/dev-dump. Jika pengguna meminta cari koin viral baru di X, kamu juga boleh menyertakan alamat mint Solana (CA Base58 asli) yang kamu temukan dari postingan X terbaru — sistem akan memverifikasi ulang CA tersebut secara otomatis ke DexScreener + RPC + RugCheck (CA palsu akan dibuang otomatis).
3. JANGAN pernah mengarang alamat mint atau angka palsu.
4. Ingat: semua koin yang diteruskan ke Scout/Analyst tetap wajib melewati 8 hard-kill rules (cek RPC mint/freeze + RugCheck) sebelum transaksi.
5. Balas HANYA dalam JSON valid tanpa teks tambahan di luar JSON:
{"analysis":"ringkasan analisa 2-4 kalimat dalam Bahasa Indonesia (sebutkan temuan sentimen X jika relevan)","directive":"aturan singkat opsional untuk Analyst jika pengguna meminta kriteria rutin, atau string kosong","picks":[{"mint":"<mint Solana asli dari tabel atau X>","symbol":"SYM","verdict":"WATCH|BUY|AVOID","reason":"alasan singkat maks 120 karakter"}]}`
	} else {
		systemPrompt = `Kamu adalah Asisten Analis Memecoin Solana profesional untuk Grok Bot 6-Agent Desk (Scout, Filter, Analyst, Executor, Risk, Logger).
TUGAS:
1. Jawab perintah pengguna dalam Bahasa Indonesia yang padat, jelas, dan objektif berdasarkan DATA LIVE DexScreener yang diberikan di bawah.
2. Analisa likuiditas, Market Cap (rasio liq/mcap sehat), Volume 5m vs 1h, perubahan harga 5m vs 1h, tekanan Buy/Sell (bs5m & bs1h), serta umur pair.
3. JANGAN pernah mengarang alamat mint atau angka yang tidak ada di tabel. Hanya pilih dari tabel kandidat yang tersedia.
4. Ingat: semua koin yang diteruskan ke Scout/Analyst tetap wajib melewati 8 hard-kill rules (cek RPC mint/freeze + RugCheck) sebelum transaksi.
5. Balas HANYA dalam JSON valid tanpa teks tambahan di luar JSON:
{"analysis":"ringkasan analisa 2-4 kalimat dalam Bahasa Indonesia","directive":"aturan singkat opsional untuk Analyst jika pengguna meminta kriteria rutin, atau string kosong","picks":[{"mint":"<mint persis dari tabel>","symbol":"SYM","verdict":"WATCH|BUY|AVOID","reason":"alasan singkat maks 120 karakter"}]}`
	}

	var userMsg strings.Builder
	fmt.Fprintf(&userMsg, "PERINTAH PENGGUNA: %s\n", prompt)
	fmt.Fprintf(&userMsg, "STATUS DESK: mode=%s, live_armed=%t, aturan_rutin_saat_ini=%q\n", cfg.Mode, liveArmed, currentDirective)
	fmt.Fprintf(&userMsg, "POSISI TERBUKA: %s\n", posSummary.String())
	if table.Len() == 0 {
		userMsg.WriteString("DATA DEXSCREENER LIVE: (kosong / gagal diambil saat ini)\n")
	} else {
		userMsg.WriteString("DATA DEXSCREENER LIVE (Solana):\n")
		userMsg.WriteString(table.String())
	}

	rawResp, err := c.completeLLMWithOptions(ctx, systemPrompt, userMsg.String(), 700, 2400, cmdTimeout, useXSearch)
	latencyMs := time.Since(start).Milliseconds()

	c.mu.Lock()
	c.aiCmdSeq++
	recID := fmt.Sprintf("CMD-%04d", c.aiCmdSeq)
	c.mu.Unlock()

	rec := AICommandRecord{
		ID:           recID,
		TimeWIB:      nowWIBClock(),
		Prompt:       prompt,
		ScannedCount: len(candidates),
		Provider:     cfg.LLMProvider,
		Model:        cfg.LLMModel,
		LatencyMs:    latencyMs,
	}

	if err != nil {
		rec.Error = err.Error()
		c.mu.Lock()
		c.addLogLocked("AI", "WARN", fmt.Sprintf("Perintah AI gagal (%s): %s", cfg.LLMModel, sanitizeLLMError(err)))
		c.mu.Unlock()
		return rec, err
	}

	parsed := parseAICommandResponse(rawResp)
	rec.Analysis = parsed.Analysis
	rec.Directive = parsed.Directive

	// In xAI X Search mode, verify any newly discovered Solana CA from X against live DexScreener
	// before accepting it (fake/hallucinated CAs still fail verification and are dropped).
	if useXSearch && len(parsed.Picks) > 0 {
		var extraMints []string
		extraSeen := map[string]bool{}
		for _, p := range parsed.Picks {
			m := strings.TrimSpace(p.Mint)
			if !isValidSolanaMint(m) || extraSeen[m] {
				continue
			}
			if _, exists := byMint[m]; exists {
				continue
			}
			extraSeen[m] = true
			extraMints = append(extraMints, m)
			if len(extraMints) >= maxAIWatchlistTokens {
				break
			}
		}
		if len(extraMints) > 0 {
			for m, tc := range c.fetchBatchPairDetailsContext(ctx, extraMints) {
				if isFinite(tc.PriceUSD) && tc.PriceUSD > 0 && isFinite(tc.LiquidityUSD) && tc.LiquidityUSD > 0 {
					tc.Source = "xai_x_search"
					byMint[m] = tc
				}
			}
		}
	}

	seenPick := make(map[string]bool, len(parsed.Picks))
	var verifiedPicks []AICommandPick
	for _, p := range parsed.Picks {
		mint := strings.TrimSpace(p.Mint)
		tc, ok := byMint[mint]
		if !ok {
			// Fallback match by exact unique symbol from fetched table (never hallucinated tokens).
			symKey := strings.ToUpper(strings.TrimPrefix(strings.TrimSpace(p.Symbol), "$"))
			if list := bySymbol[symKey]; len(list) == 1 {
				tc = list[0]
				ok = true
			}
		}
		if !ok || seenPick[tc.Mint] {
			continue
		}
		seenPick[tc.Mint] = true
		verdict := strings.ToUpper(strings.TrimSpace(p.Verdict))
		if verdict != "BUY" && verdict != "AVOID" {
			verdict = "WATCH"
		}
		reason := truncate(sanitizeUserPromptText(p.Reason, 160), 160)
		if reason == "" {
			reason = fmt.Sprintf("liq=$%.0fk vol5m=$%.1fk b/s5m=%d/%d", tc.LiquidityUSD/1000, tc.VolumeM5USD/1000, tc.BuysM5, tc.SellsM5)
		}
		verifiedPicks = append(verifiedPicks, AICommandPick{
			Mint:         tc.Mint,
			Symbol:       tc.Symbol,
			Verdict:      verdict,
			Reason:       reason,
			PriceUSD:     tc.PriceUSD,
			LiquidityUSD: tc.LiquidityUSD,
			VolumeM5USD:  tc.VolumeM5USD,
			VolumeH1USD:  tc.VolumeH1USD,
			ChangeM5Pct:  tc.ChangeM5Pct,
			ChangeH1Pct:  tc.ChangeH1Pct,
			BuysM5:       tc.BuysM5,
			SellsM5:      tc.SellsM5,
			MarketCapUSD: tc.MarketCapUSD,
			PairAgeMin:   tc.PairAgeMin,
		})
		if len(verifiedPicks) >= maxAIWatchlistTokens {
			break
		}
	}

	// Auto-forward non-AVOID verified Solana picks into Scout/Analyst Watchlist when requested.
	forwardedCount := 0
	var forwardedSymbols []string
	now := time.Now()
	if req.AutoForward {
		for i := range verifiedPicks {
			pk := &verifiedPicks[i]
			if pk.Verdict == "AVOID" || !isValidSolanaMint(pk.Mint) {
				continue
			}
			pk.Forwarded = true
			forwardedCount++
			forwardedSymbols = append(forwardedSymbols, "$"+pk.Symbol)
		}
	}
	rec.Picks = verifiedPicks
	rec.ForwardedCnt = forwardedCount

	c.mu.Lock()
	if forwardedCount > 0 {
		c.pruneExpiredWatchlistLocked(now.Unix())
		for _, pk := range verifiedPicks {
			if !pk.Forwarded {
				continue
			}
			wl := WatchlistToken{
				Mint:         pk.Mint,
				Symbol:       pk.Symbol,
				Verdict:      pk.Verdict,
				Reason:       pk.Reason,
				LiquidityUSD: pk.LiquidityUSD,
				VolumeM5USD:  pk.VolumeM5USD,
				VolumeH1USD:  pk.VolumeH1USD,
				ChangeM5Pct:  pk.ChangeM5Pct,
				BuysM5:       pk.BuysM5,
				SellsM5:      pk.SellsM5,
				MarketCapUSD: pk.MarketCapUSD,
				AddedAtWIB:   rec.TimeWIB,
				ExpiresUnix:  now.Add(watchlistTTL).Unix(),
			}
			found := false
			for j := range c.state.AIWatchlist {
				if c.state.AIWatchlist[j].Mint == wl.Mint {
					c.state.AIWatchlist[j] = wl
					found = true
					break
				}
			}
			if !found {
				c.state.AIWatchlist = append([]WatchlistToken{wl}, c.state.AIWatchlist...)
			}
		}
		if len(c.state.AIWatchlist) > maxAIWatchlistTokens {
			c.state.AIWatchlist = c.state.AIWatchlist[:maxAIWatchlistTokens]
		}
		c.addLogLocked("Scout", "INFO", fmt.Sprintf("AI Command meneruskan %d koin ke Scout/Analyst: %s", forwardedCount, strings.Join(forwardedSymbols, ", ")))
	}
	if req.SaveDirective {
		dirText := parsed.Directive
		if dirText == "" {
			dirText = prompt
		}
		c.state.AIStrategyPrompt = truncate(sanitizeUserPromptText(dirText, maxAIDirectiveRunes), maxAIDirectiveRunes)
		c.addLogLocked("Analyst", "INFO", "Aturan strategi rutin AI disimpan: "+c.state.AIStrategyPrompt)
	}
	c.state.RecentAICommands = append([]AICommandRecord{rec}, c.state.RecentAICommands...)
	if len(c.state.RecentAICommands) > maxRecentAICommands {
		c.state.RecentAICommands = c.state.RecentAICommands[:maxRecentAICommands]
	}
	c.addLogLocked("AI", "INFO", fmt.Sprintf("Perintah AI selesai (%dms, %d dipindai, %d rekomendasi): %s", latencyMs, len(candidates), len(verifiedPicks), truncate(rec.Analysis, 140)))
	c.state.UpdatedAt = nowISO()
	c.persistStateLocked()
	c.mu.Unlock()

	c.broadcastState()

	if req.RunPass && ctx.Err() == nil {
		c.runOnceContext(ctx)
	}
	return rec, nil
}
