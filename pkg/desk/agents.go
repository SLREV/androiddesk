package desk

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Crew orchestrates the 6-agent trading desk.
type Crew struct {
	mu          sync.RWMutex
	runMu       sync.Mutex
    loopWG      sync.WaitGroup
	cfg         *Config
	wallet      *WalletClient
	state       DeskState
	rng         *rand.Rand
	httpClient  *http.Client
	stopCh      chan struct{}
	running     bool
	subscribers map[chan []byte]struct{}
	subMu       sync.Mutex
	posSeq      int
}

// NewCrew creates a new 6-Agent Desk Crew.
func NewCrew(cfg *Config) *Crew {
	_ = os.MkdirAll(cfg.DataDir, 0o755)
	armed, liveMsg := cfg.IsLiveExecutionArmed()
	c := &Crew{
		cfg:    cfg,
		wallet: NewWalletClient(cfg),
		rng:    rand.New(rand.NewSource(time.Now().UnixNano())),
		httpClient: &http.Client{
			Timeout: 8 * time.Second,
		},
		subscribers: make(map[chan []byte]struct{}),
		state: DeskState{
			Mode:           cfg.Mode,
			Paper:          cfg.Paper,
			LiveArmed:      armed,
			LiveStatus:     liveMsg,
			EquityUSD:      EquityStartUSD,
			EquityStartUSD: EquityStartUSD,
			OpenPositions:  []Position{},
			ClosedTrades:   []ClosedTrade{},
			RecentLogs:     []LogEntry{},
			EnvFilesLoaded: cfg.EnvFilesLoaded,
			UpdatedAt:      nowISO(),
		},
	}
	c.loadState()
	c.state.Stopped = c.isStopFilePresent()
	if armed && !cfg.Paper && c.wallet.PublicKey() != "" {
		if balSOL, err := c.wallet.GetBalanceSOL(c.wallet.PublicKey()); err == nil {
			realUSD := round2(balSOL * c.wallet.fetchSolPriceUSD())
			if realUSD > 0 {
				c.state.EquityStartUSD = realUSD
				c.state.EquityUSD = realUSD
				c.state.RealizedPnLUSD = 0
				c.state.UnrealizedPnL = 0
				c.state.DayPnLPct = 0
			}
		}
	}
	return c
}

func nowISO() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func (c *Crew) isStopFilePresent() bool {
	_, err := os.Stat(c.cfg.StopFilePath())
	return err == nil
}

// TriggerStop creates the emergency STOP file and halts new entries.
func (c *Crew) TriggerStop(reason string) error {
	if err := os.MkdirAll(c.cfg.DataDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(c.cfg.StopFilePath(), []byte(reason+"\n"), 0o644); err != nil {
		return err
	}
	c.mu.Lock()
	c.state.Stopped = true
	c.addLogLocked("Risk", "WARN", "Emergency STOP activated: "+reason)
	c.persistStateLocked()
	c.mu.Unlock()
	c.broadcastState()
	return nil
}

// Resume removes the STOP file and resumes trading.
func (c *Crew) Resume() error {
	if err := os.Remove(c.cfg.StopFilePath()); err != nil && !os.IsNotExist(err) { return err }
	c.mu.Lock()
	c.state.Stopped = false
	c.addLogLocked("Risk", "INFO", "Trading RESUMED (STOP file removed)")
	c.persistStateLocked()
	c.mu.Unlock()
	c.broadcastState()
	return nil
}

// SetMode switches between "demo" and "live" feed mode.
func (c *Crew) SetMode(mode string) {
	if mode != "live" {
		mode = "demo"
	}
	c.mu.Lock()
	c.cfg.Mode = mode
	c.state.Mode = mode
	c.addLogLocked("Crew", "INFO", "Feed mode switched to "+mode)
	c.persistStateLocked()
	c.mu.Unlock()
	c.broadcastState()
}

// StartLoop starts the background crew loop.
func (c *Crew) StartLoop() {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return
	}
	c.running = true
	c.state.CrewRunning = true
	c.stopCh = make(chan struct{})
	stopCh := c.stopCh
	interval := time.Duration(math.Max(2.0, c.cfg.IntervalSec) * float64(time.Second))
	c.loopWG.Add(1)
	c.mu.Unlock()

	go func() {
        defer c.loopWG.Done()
		c.RunOnce()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				c.RunOnce()
			}
		}
	}()
}

// StopLoop stops the background crew loop.
func (c *Crew) StopLoop() {
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return
	}
	c.running = false
	c.state.CrewRunning = false
	close(c.stopCh)
	c.mu.Unlock()
    c.loopWG.Wait()
	c.broadcastState()
}

// StateSnapshot returns a copy of the current DeskState.
func (c *Crew) StateSnapshot() DeskState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	st := c.state
	st.OpenPositions = append([]Position(nil), c.state.OpenPositions...)
	st.ClosedTrades = append([]ClosedTrade(nil), c.state.ClosedTrades...)
	st.RecentLogs = append([]LogEntry(nil), c.state.RecentLogs...)
	return st
}

// Subscribe registers an SSE subscriber channel.
func (c *Crew) Subscribe() chan []byte {
	ch := make(chan []byte, 8)
	c.subMu.Lock()
	c.subscribers[ch] = struct{}{}
	c.subMu.Unlock()
	return ch
}

// Unsubscribe removes an SSE subscriber channel.
func (c *Crew) Unsubscribe(ch chan []byte) {
	c.subMu.Lock()
	delete(c.subscribers, ch)
	c.subMu.Unlock()
	close(ch)
}

func (c *Crew) broadcastState() {
	data, err := json.Marshal(c.StateSnapshot())
	if err != nil {
		return
	}
	c.subMu.Lock()
	for ch := range c.subscribers {
		select {
		case ch <- data:
		default:
		}
	}
	c.subMu.Unlock()
}

// RunOnce executes one full 6-agent cycle: Scout -> Filter -> Analyst -> Executor -> Risk -> Logger.
func (c *Crew) RunOnce() DeskState {
 c.runMu.Lock()
 defer c.runMu.Unlock()
	c.mu.Lock()
	c.state.CycleCount++
	cycle := c.state.CycleCount
	mode := c.state.Mode
	c.state.Stopped = c.isStopFilePresent()
	stopped := c.state.Stopped
	c.mu.Unlock()

	// 1. Risk update on existing positions first
	c.runRiskPass(mode)

	// 2. Scout scan
	candidates := c.runScout(mode)

	c.mu.Lock()
	c.addLogLocked("Scout", "INFO", fmt.Sprintf("Cycle #%d (%s): scanned %d candidate pairs", cycle, mode, len(candidates)))
	c.mu.Unlock()

	// 3. Filter (8 deterministic hard-kill rules, fail-closed)
	var survivors []TokenCandidate
	for _, tok := range candidates {
		ok, reason := runFilter(tok)
		if ok {
			survivors = append(survivors, tok)
		} else {
			c.mu.Lock()
			c.addLogLocked("Filter", "DEBUG", fmt.Sprintf("REJECT %s: %s", tok.Symbol, reason))
			c.mu.Unlock()
		}
	}

	// 4. Analyst (score 70+ gate)
	var approved []TokenCandidate
	for _, tok := range survivors {
		scored := c.runAnalyst(tok)
		if scored.Score >= MinAnalystScore {
			approved = append(approved, scored)
			c.mu.Lock()
			c.addLogLocked("Analyst", "INFO", fmt.Sprintf("PASS %s score=%d (%s)", scored.Symbol, scored.Score, scored.AnalystNote))
			c.mu.Unlock()
		} else {
			c.mu.Lock()
			c.addLogLocked("Analyst", "DEBUG", fmt.Sprintf("SKIP %s score=%d (<%d)", scored.Symbol, scored.Score, MinAnalystScore))
			c.mu.Unlock()
		}
	}

    // AI advice is informational only and never changes scoring or execution.
    if c.cfg.LLMEnabled && len(survivors) > 0 {
        advice, err := c.llmAdvice(survivors[0])
        c.mu.Lock()
        if err != nil { c.addLogLocked("Analyst", "WARN", "AI advice unavailable; deterministic rules unchanged") } else { c.addLogLocked("Analyst", "INFO", "AI advisory: " + advice) }
        c.mu.Unlock()
    }

	// 5. Executor (8% max equity, max 3 open positions, respects STOP)
	if !stopped {
		for _, tok := range approved {
			c.runExecutor(tok)
		}
	} else if len(approved) > 0 {
		c.mu.Lock()
		c.addLogLocked("Executor", "WARN", "Entries halted: STOP file active")
		c.mu.Unlock()
	}

	// 6. Logger: atomic persist + broadcast
	c.mu.Lock()
	c.recalcEquityLocked()
	c.state.UpdatedAt = nowISO()
	c.persistStateLocked()
	c.mu.Unlock()

	c.broadcastState()
	return c.StateSnapshot()
}

// --- Agent 1: Scout ---

func (c *Crew) runScout(mode string) []TokenCandidate {
	if mode == "live" {
		if live := c.fetchDexScreenerLive(); len(live) > 0 {
			return live
		}
	}
	if mode == "live" { return nil }
	return c.generateDemoCandidates()
}

func (c *Crew) fetchDexScreenerLive() []TokenCandidate {
	resp, err := c.httpClient.Get(DexScreenerBoostsURL)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	var raw []struct {
		ChainID      string `json:"chainId"`
		TokenAddress string `json:"tokenAddress"`
		Description  string `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil
	}
	var out []TokenCandidate
	for _, item := range raw {
		if strings.ToLower(item.ChainID) != "solana" || item.TokenAddress == "" {
			continue
		}
		if len(out) >= 5 {
			break
		}
		if tc, ok := c.fetchPairDetails(item.TokenAddress); ok {
			out = append(out, tc)
		}
	}
	return out
}

func (c *Crew) fetchPairDetails(mint string) (TokenCandidate, bool) {
	resp, err := c.httpClient.Get(DexScreenerPairsURL + mint)
	if err != nil {
		return TokenCandidate{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return TokenCandidate{}, false
	}
	var payload struct {
		Pairs []struct {
			DexID     string `json:"dexId"`
			BaseToken struct {
				Address string `json:"address"`
				Symbol  string `json:"symbol"`
				Name    string `json:"name"`
			} `json:"baseToken"`
			PriceUSD  string `json:"priceUsd"`
			Liquidity struct {
				USD float64 `json:"usd"`
			} `json:"liquidity"`
			Volume struct {
				H1 float64 `json:"h1"`
			} `json:"volume"`
			PriceChange struct {
				H1 float64 `json:"h1"`
			} `json:"priceChange"`
		} `json:"pairs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil || len(payload.Pairs) == 0 {
		return TokenCandidate{}, false
	}
	p := payload.Pairs[0]
	var price float64
	fmt.Sscanf(p.PriceUSD, "%f", &price)
	if price <= 0 {
		return TokenCandidate{}, false
	}
	return TokenCandidate{
		Mint:          mint,
		Symbol:        p.BaseToken.Symbol,
		Name:          p.BaseToken.Name,
		DEX:           p.DexID,
		PriceUSD:      price,
		LiquidityUSD:  p.Liquidity.USD,
		VolumeH1USD:   p.Volume.H1,
		ChangeH1Pct:   p.PriceChange.H1,
		// DexScreener does not supply authority, LP lock or holder data.
        // Never manufacture safety evidence for the fail-closed filter.
        DataComplete: false,
	}, true
}

func (c *Crew) generateDemoCandidates() []TokenCandidate {
	symbols := []string{"BONKAI", "SOLCAT", "PEPEWIF", "MEOWX", "DOGE99", "JUPPUP", "RAYBOT", "PUMPKIN"}
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 3
	out := make([]TokenCandidate, 0, count)
	for i := 0; i < count; i++ {
		sym := symbols[c.rng.Intn(len(symbols))]
		good := c.rng.Float64() < 0.45
		tc := TokenCandidate{
			Mint:          fmt.Sprintf("Demo%s%04d", sym, c.rng.Intn(9999)),
			Symbol:        sym,
			Name:          sym + " Token",
			DEX:           "raydium",
			PriceUSD:      round6(0.0005 + c.rng.Float64()*0.05),
			LiquidityUSD:  round2(25000 + c.rng.Float64()*140000),
			VolumeH1USD:   round2(15000 + c.rng.Float64()*200000),
			ChangeH1Pct:   round2(-10 + c.rng.Float64()*110),
			MintRevoked:   true,
			FreezeRevoked: true,
			LPSafe:        true,
			Top10Pct:      round2(10 + c.rng.Float64()*22),
			DevPct:        round2(c.rng.Float64() * 4.5),
			BundledPct:    round2(c.rng.Float64() * 14.0),
			DataComplete:  true,
		}
		if good {
			tc.LiquidityUSD = round2(55000 + c.rng.Float64()*120000)
			tc.ChangeH1Pct = round2(8 + c.rng.Float64()*45)
			tc.Top10Pct = round2(12 + c.rng.Float64()*10)
			tc.DevPct = round2(0.5 + c.rng.Float64()*2.0)
			tc.BundledPct = round2(1.0 + c.rng.Float64()*6.0)
		}
		out = append(out, tc)
	}
	return out
}

// --- Agent 2: Filter (8 hard kill rules, fail-closed) ---

func runFilter(t TokenCandidate) (bool, string) {
	if !t.DataComplete || t.Mint == "" || t.Symbol == "" || t.PriceUSD <= 0 {
		return false, "rule #8: incomplete/missing data (fail-closed)"
	}
    // NaN, infinity and impossible percentages must not pass comparisons.
    metrics := []float64{t.PriceUSD, t.LiquidityUSD, t.VolumeH1USD, t.ChangeH1Pct, t.Top10Pct, t.DevPct, t.BundledPct}
    for _, value := range metrics {
        if math.IsNaN(value) || math.IsInf(value, 0) { return false, "rule #8: invalid numeric data" }
    }
    if t.LiquidityUSD < 0 || t.VolumeH1USD < 0 || t.ChangeH1Pct < -100 || t.Top10Pct < 0 || t.Top10Pct > 100 || t.DevPct < 0 || t.DevPct > 100 || t.BundledPct < 0 || t.BundledPct > 100 {
        return false, "rule #8: invalid numeric data"
    }
	if t.LiquidityUSD < 40000.0 {
		return false, fmt.Sprintf("rule #1: liq $%.0f < $40k", t.LiquidityUSD)
	}
	if !t.MintRevoked || !t.FreezeRevoked {
		return false, "rule #2: mint/freeze authority not revoked"
	}
	if !t.LPSafe {
		return false, "rule #3: LP not burned/locked"
	}
	if t.Top10Pct > 25.0 {
		return false, fmt.Sprintf("rule #4: top10 %.1f%% > 25%%", t.Top10Pct)
	}
	if t.DevPct > 3.0 {
		return false, fmt.Sprintf("rule #5: dev %.1f%% > 3%%", t.DevPct)
	}
	if t.BundledPct > 10.0 {
		return false, fmt.Sprintf("rule #6: bundled %.1f%% > 10%%", t.BundledPct)
	}
	if t.ChangeH1Pct > 80.0 {
		return false, fmt.Sprintf("rule #7: already +%.1f%% in 1h", t.ChangeH1Pct)
	}
	return true, "passed all 8 rules"
}

// --- Agent 3: Analyst ---

func (c *Crew) runAnalyst(t TokenCandidate) TokenCandidate {
	score := 55
	if t.LiquidityUSD >= 80000 {
		score += 12
	} else if t.LiquidityUSD >= 50000 {
		score += 7
	}
	if t.VolumeH1USD >= 60000 {
		score += 12
	} else if t.VolumeH1USD >= 25000 {
		score += 6
	}
	if t.ChangeH1Pct >= 5 && t.ChangeH1Pct <= 45 {
		score += 10
	}
	if t.Top10Pct <= 18 && t.DevPct <= 2.0 {
		score += 8
	}
	if score > 99 {
		score = 99
	}
	t.Score = score
	t.AnalystNote = fmt.Sprintf("liq=$%.0fk vol1h=$%.0fk chg1h=+%.1f%%", t.LiquidityUSD/1000, t.VolumeH1USD/1000, t.ChangeH1Pct)
	return t
}

// --- Agent 4: Executor ---

func (c *Crew) runExecutor(t TokenCandidate) {
	c.mu.Lock()
	defer c.mu.Unlock()

    if c.state.Stopped || c.isStopFilePresent() { return }
	if len(c.state.OpenPositions) >= MaxOpenPositions {
		return
	}
	for _, p := range c.state.OpenPositions {
		if strings.EqualFold(p.Symbol, t.Symbol) || p.Mint == t.Mint {
			return
		}
	}

	if c.cfg.ExecutionMode == "live" {
        c.addLogLocked("Executor", "WARN", "Live execution disabled pending safety audit")
        return
    }
	sizeUSD := round2(c.state.EquityUSD * MaxSizePct)
	armed, _ := c.cfg.IsLiveExecutionArmed()
	isLiveExec := c.cfg.ExecutionMode == "live" && armed && !strings.HasPrefix(t.Mint, "Demo")
	isDryRun := c.cfg.ExecutionMode == "dryrun" && !strings.HasPrefix(t.Mint, "Demo")

	if isLiveExec && sizeUSD > c.cfg.MaxLiveTradeUSD {
		sizeUSD = c.cfg.MaxLiveTradeUSD
	}
	if sizeUSD <= 0 {
		return
	}

	txSig := ""
	if isLiveExec || isDryRun {
		c.mu.Unlock()
		res := c.wallet.ExecuteBuy(t.Mint, sizeUSD, isLiveExec)
		c.mu.Lock()
		if res.Error != "" {
			c.addLogLocked("Wallet", "WARN", fmt.Sprintf("%s BUY %s failed: %s", strings.ToUpper(res.Mode), t.Symbol, res.Error))
            return
		} else if !res.SimOK {
			c.addLogLocked("Wallet", "WARN", "Simulation failed")
			return
		} else if isLiveExec {
			txSig = res.Signature
			c.addLogLocked("Wallet", "INFO", fmt.Sprintf("LIVE BUY %s tx=%s", t.Symbol, txSig))
		} else {
			c.addLogLocked("Wallet", "INFO", fmt.Sprintf("DRYRUN SIM OK %s out=%s", t.Symbol, res.OutAmount))
		}
	}
	// STOP may have been activated while the network simulation was in progress.
	if c.state.Stopped || c.isStopFilePresent() { return }

	c.posSeq++
	pos := Position{
		ID:            fmt.Sprintf("POS-%04d", c.posSeq),
		Mint:          t.Mint,
		Symbol:        t.Symbol,
		EntryPrice:    t.PriceUSD,
		CurrentPrice:  t.PriceUSD,
		PeakPrice:     t.PriceUSD,
		SizeUSD:       sizeUSD,
		RemainingFrac: 1.0,
		StopFloorPct:  StopPct,
		OpenedAt:      nowISO(),
		OpenedUnix:    time.Now().Unix(),
		Paper:         !isLiveExec,
		TxSig:         txSig,
	}
	c.state.OpenPositions = append(c.state.OpenPositions, pos)
	c.addLogLocked("Executor", "INFO", fmt.Sprintf("OPEN %s (%s) size=$%.2f @ $%.6f [mode=%s]", pos.Symbol, pos.ID, pos.SizeUSD, pos.EntryPrice, c.cfg.ExecutionMode))
}

// --- Agent 5: Risk ---

func (c *Crew) fetchLivePriceUSD(mint string) (float64, bool) {
	if mint == "" || strings.HasPrefix(mint, "Demo") {
		return 0, false
	}
	tc, ok := c.fetchPairDetails(mint)
	if !ok || tc.PriceUSD <= 0 {
		return 0, false
	}
	return tc.PriceUSD, true
}

func (c *Crew) runRiskPass(mode string) {
	// Fetch live prices from DexScreener outside the lock so SSE/HTTP never blocks.
	livePrices := map[string]float64{}
	if mode == "live" {
		c.mu.RLock()
		mints := make([]string, 0, len(c.state.OpenPositions))
		for _, p := range c.state.OpenPositions {
			mints = append(mints, p.Mint)
		}
		c.mu.RUnlock()
		for _, m := range mints {
			if px, ok := c.fetchLivePriceUSD(m); ok {
				livePrices[m] = px
			}
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.state.OpenPositions) == 0 {
		return
	}

	var remaining []Position
	nowUnix := time.Now().Unix()

	for _, pos := range c.state.OpenPositions {
        // Live positions require manual reconciliation while on-chain execution is disabled.
        if !pos.Paper {
            remaining = append(remaining, pos)
            continue
        }
		// Never simulate a live-feed exit using a stale price.
		if mode == "demo" {
			delta := (c.rng.Float64() - 0.46) * 0.14
			pos.CurrentPrice = round6(math.Max(0.000001, pos.CurrentPrice*(1.0+delta)))
		} else if px, ok := livePrices[pos.Mint]; ok && px > 0 {
			pos.CurrentPrice = px
		} else {
			c.addLogLocked("Risk", "WARN", "No fresh price for "+pos.Symbol+"; paper exit deferred")
			remaining = append(remaining, pos)
			continue
		}
		pnlPct, floor, peakPrice, stopTriggered, err := evaluatePaperStop(pos.EntryPrice, pos.PeakPrice, pos.CurrentPrice)
		if err != nil {
			c.addLogLocked("Risk", "WARN", "Invalid position price for "+pos.Symbol+"; paper exit deferred")
			remaining = append(remaining, pos)
			continue
		}
		pos.PeakPrice = peakPrice
		pos.PnLPct = round2(pnlPct)
		pos.PnLUSD = round2(pos.SizeUSD * pos.RemainingFrac * (pnlPct / 100.0))
		pos.StopFloorPct = floor

		// Take-half at +100%
		if !pos.TookHalf && pnlPct >= TakeHalfAtPct {
			if !pos.Paper && !strings.HasPrefix(pos.Mint, "Demo") {
				res := c.wallet.ExecuteSell(pos.Mint, 0.5, true)
				if res.Error != "" {
					c.addLogLocked("Wallet", "WARN", fmt.Sprintf("LIVE TAKE-HALF %s failed: %s", pos.Symbol, res.Error))
                    remaining = append(remaining, pos)
                    continue
				} else {
					c.addLogLocked("Wallet", "INFO", fmt.Sprintf("LIVE TAKE-HALF %s tx=%s", pos.Symbol, res.Signature))
				}
			}
			halfPnL := round2(pos.SizeUSD * 0.5 * (pnlPct / 100.0))
			c.state.RealizedPnLUSD = round2(c.state.RealizedPnLUSD + halfPnL)
			pos.RemainingFrac = 0.5
			pos.TookHalf = true
			c.addLogLocked("Risk", "INFO", fmt.Sprintf("TAKE-HALF %s at +%.1f%% (+$%.2f)", pos.Symbol, pnlPct, halfPnL))
		}

		// Exit checks
		holdHours := float64(nowUnix-pos.OpenedUnix) / 3600.0
		exitReason := ""
		if stopTriggered {
			if floor < 0 {
				exitReason = fmt.Sprintf("hard_stop (%.1f%% <= %.1f%%)", pnlPct, floor)
			} else {
				exitReason = fmt.Sprintf("trailing_stop (%.1f%% <= +%.1f%%)", pnlPct, floor)
			}
		} else if holdHours >= MaxHoldHours {
			exitReason = fmt.Sprintf("max_hold (%.1fh)", holdHours)
		}

		if exitReason != "" {
			if !pos.Paper && !strings.HasPrefix(pos.Mint, "Demo") {
				res := c.wallet.ExecuteSell(pos.Mint, 1.0, true)
				if res.Error != "" {
					c.addLogLocked("Wallet", "WARN", fmt.Sprintf("LIVE EXIT %s failed: %s", pos.Symbol, res.Error))
                    remaining = append(remaining, pos)
                    continue
				} else {
					c.addLogLocked("Wallet", "INFO", fmt.Sprintf("LIVE EXIT %s tx=%s", pos.Symbol, res.Signature))
				}
			}
			realized := round2(pos.SizeUSD * pos.RemainingFrac * (pnlPct / 100.0))
			c.state.RealizedPnLUSD = round2(c.state.RealizedPnLUSD + realized)
			trade := ClosedTrade{
				ID:         pos.ID,
				Symbol:     pos.Symbol,
				Mint:       pos.Mint,
				EntryPrice: pos.EntryPrice,
				ExitPrice:  pos.CurrentPrice,
				SizeUSD:    round2(pos.SizeUSD * pos.RemainingFrac),
				PnLPct:     pos.PnLPct,
				PnLUSD:     realized,
				Reason:     exitReason,
				ClosedAt:   nowISO(),
				Paper:      pos.Paper,
			}
			c.state.ClosedTrades = append([]ClosedTrade{trade}, c.state.ClosedTrades...)
			if len(c.state.ClosedTrades) > 50 {
				c.state.ClosedTrades = c.state.ClosedTrades[:50]
			}
			c.addLogLocked("Risk", "INFO", fmt.Sprintf("CLOSE %s (%s) PnL=%+.1f%% ($%+.2f)", pos.Symbol, exitReason, pnlPct, realized))
		} else {
			remaining = append(remaining, pos)
		}
	}

	c.state.OpenPositions = remaining
	c.recalcEquityLocked()

	// Daily circuit breaker (-15%)
	if c.state.DayPnLPct <= DayStopPct && !c.state.Stopped {
		_ = os.WriteFile(c.cfg.StopFilePath(), []byte("day_circuit_breaker\n"), 0o644)
		c.state.Stopped = true
		c.addLogLocked("Risk", "WARN", fmt.Sprintf("CIRCUIT BREAKER triggered: day PnL %.2f%% <= %.1f%%", c.state.DayPnLPct, DayStopPct))
	}
}

func (c *Crew) recalcEquityLocked() {
	var unreal float64
	for _, p := range c.state.OpenPositions {
		unreal += p.PnLUSD
	}
	c.state.UnrealizedPnL = round2(unreal)
	c.state.EquityUSD = round2(c.state.EquityStartUSD + c.state.RealizedPnLUSD + c.state.UnrealizedPnL)
	c.state.DayPnLPct = round2(((c.state.EquityUSD - c.state.EquityStartUSD) / c.state.EquityStartUSD) * 100.0)
}

// --- Agent 6: Logger ---

func (c *Crew) addLogLocked(agent, level, msg string) {
	entry := LogEntry{
		Time:    time.Now().Format("15:04:05"),
		Agent:   agent,
		Level:   level,
		Message: msg,
	}
	c.state.RecentLogs = append([]LogEntry{entry}, c.state.RecentLogs...)
	if len(c.state.RecentLogs) > 80 {
		c.state.RecentLogs = c.state.RecentLogs[:80]
	}
	// Append to desk_log.jsonl
	if f, err := os.OpenFile(c.cfg.LogFilePath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		if b, err := json.Marshal(entry); err == nil {
			_, _ = f.Write(append(b, '\n'))
		}
		_ = f.Close()
	}
}

func (c *Crew) persistStateLocked() {
	b, err := json.MarshalIndent(c.state, "", "  ")
	if err != nil {
		return
	}
	tmp := c.cfg.StateFilePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		_ = os.Rename(tmp, c.cfg.StateFilePath())
	}
}

func (c *Crew) loadState() {
	b, err := os.ReadFile(c.cfg.StateFilePath())
	if err != nil {
		return
	}
	var loaded DeskState
	if err := json.Unmarshal(b, &loaded); err == nil && loaded.EquityStartUSD > 0 {
		loaded.Mode = c.cfg.Mode
		loaded.Paper = c.cfg.Paper
		loaded.EnvFilesLoaded = c.cfg.EnvFilesLoaded
		armed, msg := c.cfg.IsLiveExecutionArmed()
		loaded.LiveArmed = armed
		loaded.LiveStatus = msg
		c.state = loaded
	}
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round6(v float64) float64 { return math.Round(v*1000000) / 1000000 }
