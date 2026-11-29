package desk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxDexHTTPBytes = 1 << 20 // 1 MiB cap for DexScreener responses
	maxLogFileBytes = 2 << 20 // 2 MiB rotation threshold for desk_log.jsonl
)

// ErrLivePositionsPresent is returned when a reset is blocked by open non-paper positions.
var ErrLivePositionsPresent = errors.New("reset blocked: live positions require manual reconciliation")

// ErrPositionNotFound is returned when a requested position ID does not exist.
var ErrPositionNotFound = errors.New("position not found")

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
	intervalCh  chan time.Duration
	loopCancel  context.CancelFunc
	running     bool
	subscribers map[chan []byte]struct{}
	subMu       sync.Mutex
	posSeq      int
	lastLLMCall time.Time
}

func newKilledByRuleMap() map[string]int {
	return map[string]int{
		"liq < $40k":    0,
		"mint/freeze":   0,
		"LP unsafe":     0,
		"top10 > 25%":   0,
		"dev > 3%":      0,
		"bundled > 10%": 0,
		"+80% 1h":       0,
		"missing data":  0,
	}
}

func ruleBucket(reason string) string {
	switch {
	case strings.Contains(reason, "rule #1"):
		return "liq < $40k"
	case strings.Contains(reason, "rule #2"):
		return "mint/freeze"
	case strings.Contains(reason, "rule #3"):
		return "LP unsafe"
	case strings.Contains(reason, "rule #4"):
		return "top10 > 25%"
	case strings.Contains(reason, "rule #5"):
		return "dev > 3%"
	case strings.Contains(reason, "rule #6"):
		return "bundled > 10%"
	case strings.Contains(reason, "rule #7"):
		return "+80% 1h"
	default:
		return "missing data"
	}
}

// wibZone is fixed UTC+7 (Waktu Indonesia Barat / Asia/Jakarta) so timestamps stay exact
// on Android and minimal containers even when OS tzdata is absent.
var wibZone = time.FixedZone("WIB", 7*60*60)

func nowWIB() time.Time {
	return time.Now().In(wibZone)
}

func todayWIB() string {
	return nowWIB().Format("2006-01-02")
}

func nowISO() string {
	return nowWIB().Format(time.RFC3339)
}

func nowWIBClock() string {
	return nowWIB().Format("15:04:05") + " WIB"
}

func formatWIBTimestamp(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t.In(wibZone).Format("02 Jan 2006 15:04:05") + " WIB"
	}
	return trimmed
}

// NewCrew creates a new 6-Agent Desk Crew.
func NewCrew(cfg *Config) *Crew {
	_ = os.MkdirAll(cfg.DataDir, 0o700)
	armed, liveMsg := cfg.IsLiveExecutionArmed()
	wallet := NewWalletClient(cfg)
	c := &Crew{
		cfg:         cfg,
		wallet:      wallet,
		rng:         rand.New(rand.NewSource(time.Now().UnixNano())),
		httpClient:  newMobileHTTPClient(15 * time.Second),
		intervalCh:  make(chan time.Duration, 1),
		subscribers: make(map[chan []byte]struct{}),
		state: DeskState{
			Mode:              cfg.Mode,
			Paper:             cfg.Paper,
			LiveArmed:         armed,
			LiveStatus:        liveMsg,
			KilledByRule:      newKilledByRuleMap(),
			EquityUSD:         EquityStartUSD,
			EquityStartUSD:    EquityStartUSD,
			DayStartDate:      todayWIB(),
			DayStartEquityUSD: EquityStartUSD,
			OpenPositions:     []Position{},
			ClosedTrades:      []ClosedTrade{},
			RecentLogs:        []LogEntry{},
			EnvFilesLoaded:    append([]string(nil), cfg.EnvFilesLoaded...),
			UpdatedAt:         nowISO(),
			WalletPubKey:      wallet.PublicKey(),
			WalletHasSigner:   wallet.HasSigner(),
		},
	}
	c.loadState()
	c.state.Stopped = c.isStopFilePresent()
	return c
}

func (c *Crew) isStopFilePresent() bool {
	if c.cfg == nil {
		return false
	}
	_, err := os.Stat(c.cfg.StopFilePath())
	return err == nil
}

// Mode returns the current feed mode ("demo" or "live") safely.
func (c *Crew) Mode() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state.Mode
}

// ConfigSnapshot returns a safe copy of the current runtime configuration.
func (c *Crew) ConfigSnapshot() Config {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.cfg == nil {
		return Config{}
	}
	cp := *c.cfg
	cp.EnvFilesLoaded = append([]string(nil), c.cfg.EnvFilesLoaded...)
	return cp
}

// ApplyConfig reloads runtime configuration safely without losing state.
func (c *Crew) ApplyConfig(newCfg *Config) {
	if newCfg == nil {
		return
	}
	armed, liveMsg := newCfg.IsLiveExecutionArmed()
	newWallet := NewWalletClient(newCfg)
	newInterval := time.Duration(clampIntervalSec(newCfg.IntervalSec) * float64(time.Second))

	c.mu.Lock()
	oldWallet := c.wallet
	c.cfg = newCfg
	c.wallet = newWallet
	c.state.Mode = newCfg.Mode
	c.state.Paper = newCfg.Paper
	c.state.LiveArmed = armed
	c.state.LiveStatus = liveMsg
	c.state.EnvFilesLoaded = append([]string(nil), newCfg.EnvFilesLoaded...)
	c.state.WalletPubKey = newWallet.PublicKey()
	c.state.WalletHasSigner = newWallet.HasSigner()
	c.state.WalletSynced = false
	c.state.WalletBalanceErr = ""
	c.lastLLMCall = time.Time{}
	c.addLogLocked("Crew", "INFO", fmt.Sprintf("Settings reloaded (mode=%s exec=%s armed=%t llm=%v gate=%s)", newCfg.Mode, newCfg.ExecutionMode, armed, newCfg.LLMEnabled, newCfg.LLMGate))
	c.persistStateLocked()
	running := c.running
	intervalCh := c.intervalCh
	c.mu.Unlock()

	if oldWallet != nil {
		oldWallet.Close()
	}
	if running && intervalCh != nil {
		select {
		case intervalCh <- newInterval:
		default:
			select {
			case <-intervalCh:
			default:
			}
			select {
			case intervalCh <- newInterval:
			default:
			}
		}
	}
	c.broadcastState()
}

// TriggerStop creates the emergency STOP file and halts new entries.
func (c *Crew) TriggerStop(reason string) error {
	c.mu.RLock()
	dataDir := c.cfg.DataDir
	stopPath := c.cfg.StopFilePath()
	c.mu.RUnlock()

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(stopPath, []byte(reason+"\n"), 0o600); err != nil {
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
	c.mu.RLock()
	stopPath := c.cfg.StopFilePath()
	c.mu.RUnlock()

	if err := os.Remove(stopPath); err != nil && !os.IsNotExist(err) {
		return err
	}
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
	armed, liveMsg := c.cfg.IsLiveExecutionArmed()
	c.state.LiveArmed = armed
	c.state.LiveStatus = liveMsg
	c.addLogLocked("Crew", "INFO", fmt.Sprintf("Feed mode switched to %s (live_armed=%t)", mode, armed))
	c.persistStateLocked()
	c.mu.Unlock()
	c.broadcastState()
}

// syncWalletBalanceContext fetches real on-chain SOL balance and SOL/USD price from SOLANA_RPC_URL
// outside c.mu and updates DeskState so the live dashboard always reflects the real wallet balance.
func (c *Crew) syncWalletBalanceContext(ctx context.Context) {
	c.mu.RLock()
	cfg := c.cfg
	wallet := c.wallet
	c.mu.RUnlock()

	if cfg == nil || wallet == nil {
		return
	}
	pub := wallet.PublicKey()
	hasSigner := wallet.HasSigner()

	c.mu.Lock()
	c.state.WalletPubKey = pub
	c.state.WalletHasSigner = hasSigner
	c.mu.Unlock()

	if pub == "" {
		return
	}
	if _, err := ValidateHTTPSRPCURL(cfg.SolanaRPCURL); err != nil {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}

	bal, err := wallet.GetBalanceSOLContext(ctx, pub)
	if ctx != nil && ctx.Err() != nil {
		return
	}
	if err != nil {
		c.mu.Lock()
		if c.wallet != wallet {
			c.mu.Unlock()
			return
		}
		prevErr := c.state.WalletBalanceErr
		c.state.WalletSynced = false
		c.state.WalletBalanceErr = err.Error()
		if err.Error() != prevErr {
			c.addLogLocked("Wallet", "WARN", "Gagal sinkronisasi saldo SOL on-chain: "+err.Error())
		}
		c.persistStateLocked()
		c.mu.Unlock()
		return
	}

	solPrice := wallet.fetchSolPriceUSDContext(ctx)
	if !isFinite(solPrice) || solPrice <= 0 {
		solPrice = 150.0
	}

	c.mu.Lock()
	if c.wallet != wallet {
		c.mu.Unlock()
		return
	}
	wasSynced := c.state.WalletSynced
	c.state.WalletPubKey = pub
	c.state.WalletHasSigner = hasSigner
	c.state.WalletSolBalance = round6(bal)
	c.state.WalletSolPriceUSD = round2(solPrice)
	c.state.WalletBalanceUSD = round2(bal * solPrice)
	c.state.WalletSynced = true
	c.state.WalletBalanceErr = ""
	c.state.WalletSyncedAt = nowWIBClock()
	c.recalcEquityLocked()
	if !wasSynced {
		c.addLogLocked("Wallet", "INFO", fmt.Sprintf("Saldo on-chain tersinkron: %.6f SOL ($%.2f @ $%.2f/SOL)", c.state.WalletSolBalance, c.state.WalletBalanceUSD, c.state.WalletSolPriceUSD))
	}
	c.state.UpdatedAt = nowISO()
	c.persistStateLocked()
	c.mu.Unlock()
}

// WalletStatus returns wallet connectivity, live arming state, and on-chain SOL balance when configured.
func (c *Crew) WalletStatus(ctx context.Context) map[string]any {
	c.syncWalletBalanceContext(ctx)
	c.broadcastState()

	c.mu.RLock()
	cfg := c.cfg
	wallet := c.wallet
	st := c.state
	c.mu.RUnlock()

	out := map[string]any{
		"ok":             true,
		"execution_mode": "paper",
		"live_armed":     false,
		"live_status":    "Paper mode",
		"has_signer":     false,
		"rpc_configured": false,
		"public_key":     "",
		"synced_at":      st.WalletSyncedAt,
		"time_wib":       nowWIBClock(),
	}
	if cfg != nil {
		armed, status := cfg.IsLiveExecutionArmed()
		out["execution_mode"] = cfg.ExecutionMode
		out["live_armed"] = armed
		out["live_status"] = status
		out["max_live_trade_usd"] = cfg.MaxLiveTradeUSD
		out["min_sol_for_gas"] = cfg.MinSolForGas
		_, rpcErr := ValidateHTTPSRPCURL(cfg.SolanaRPCURL)
		out["rpc_configured"] = rpcErr == nil
	}
	if wallet != nil {
		out["public_key"] = wallet.PublicKey()
		out["has_signer"] = wallet.HasSigner()
	}
	if st.WalletSynced {
		out["sol_balance"] = st.WalletSolBalance
		out["sol_price_usd"] = st.WalletSolPriceUSD
		out["sol_balance_usd"] = st.WalletBalanceUSD
		out["live_equity_usd"] = st.LiveEquityUSD
	} else if st.WalletBalanceErr != "" {
		out["balance_error"] = st.WalletBalanceErr
	}
	return out
}

// ClosePosition closes a specific open position (executes a live on-chain sell for real positions).
func (c *Crew) ClosePosition(ctx context.Context, posID string) (ClosedTrade, error) {
	c.runMu.Lock()
	defer c.runMu.Unlock()

	posID = strings.TrimSpace(posID)
	if posID == "" {
		return ClosedTrade{}, ErrPositionNotFound
	}

	c.mu.RLock()
	idx := -1
	var pos Position
	for i, p := range c.state.OpenPositions {
		if p.ID == posID {
			idx = i
			pos = p
			break
		}
	}
	wallet := c.wallet
	cfg := c.cfg
	c.mu.RUnlock()

	if idx < 0 {
		return ClosedTrade{}, ErrPositionNotFound
	}

	// Refresh live price outside lock if non-demo.
	if px, ok := c.fetchLivePriceUSDContext(ctx, pos.Mint); ok && px > 0 {
		pos.CurrentPrice = px
	}

	txSig := ""
	if !pos.Paper {
		if cfg == nil || wallet == nil {
			return ClosedTrade{}, errors.New("wallet client tidak tersedia")
		}
		if armed, reason := cfg.IsLiveExecutionArmed(); !armed {
			return ClosedTrade{}, errors.New("live close diblokir: " + reason)
		}
		res := wallet.ExecuteSellContext(ctx, pos.Mint, 1.0, true)
		if !res.Confirmed {
			msg := res.Error
			if msg == "" {
				msg = "tx jual tidak terkonfirmasi"
			}
			c.mu.Lock()
			c.addLogLocked("Risk", "WARN", fmt.Sprintf("MANUAL LIVE CLOSE %s gagal: %s", pos.Symbol, msg))
			c.persistStateLocked()
			c.mu.Unlock()
			c.broadcastState()
			return ClosedTrade{}, errors.New(msg)
		}
		txSig = res.Signature
	}

	c.mu.Lock()
	// Re-locate position in case slice changed.
	curIdx := -1
	for i, p := range c.state.OpenPositions {
		if p.ID == posID {
			curIdx = i
			pos.RemainingFrac = p.RemainingFrac
			pos.EntryPrice = p.EntryPrice
			pos.SizeUSD = p.SizeUSD
			break
		}
	}
	if curIdx < 0 {
		c.mu.Unlock()
		return ClosedTrade{}, ErrPositionNotFound
	}

	pnlPct := 0.0
	if isFinite(pos.EntryPrice) && pos.EntryPrice > 0 {
		pnlPct = ((pos.CurrentPrice - pos.EntryPrice) / pos.EntryPrice) * 100.0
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
		PnLPct:     round2(pnlPct),
		PnLUSD:     realized,
		Reason:     "manual_close",
		ClosedAt:   nowISO(),
		Paper:      pos.Paper,
		TxSig:      txSig,
	}
	c.state.OpenPositions = append(c.state.OpenPositions[:curIdx], c.state.OpenPositions[curIdx+1:]...)
	c.state.ClosedTrades = append([]ClosedTrade{trade}, c.state.ClosedTrades...)
	if len(c.state.ClosedTrades) > 50 {
		c.state.ClosedTrades = c.state.ClosedTrades[:50]
	}
	if txSig != "" {
		c.addLogLocked("Risk", "INFO", fmt.Sprintf("MANUAL LIVE CLOSE %s tx=%s PnL=%+.1f%% ($%+.2f)", pos.Symbol, txSig, pnlPct, realized))
	} else {
		c.addLogLocked("Risk", "INFO", fmt.Sprintf("MANUAL CLOSE %s PnL=%+.1f%% ($%+.2f)", pos.Symbol, pnlPct, realized))
	}
	c.recalcEquityLocked()
	c.state.UpdatedAt = nowISO()
	c.persistStateLocked()
	c.mu.Unlock()

	if !trade.Paper {
		c.syncWalletBalanceContext(ctx)
	}
	c.broadcastState()
	return trade, nil
}

// Reset resets paper trading state safely without racing with active cycles.
func (c *Crew) Reset() error {
	c.runMu.Lock()
	defer c.runMu.Unlock()

	c.mu.Lock()
	for _, pos := range c.state.OpenPositions {
		if !pos.Paper {
			c.mu.Unlock()
			return ErrLivePositionsPresent
		}
	}
	c.state.EquityStartUSD = EquityStartUSD
	c.state.EquityUSD = EquityStartUSD
	c.state.DayStartDate = todayWIB()
	c.state.DayStartEquityUSD = EquityStartUSD
	c.state.RealizedPnLUSD = 0
	c.state.UnrealizedPnL = 0
	c.state.DayPnLPct = 0
	c.state.CycleCount = 0
	c.state.ScannedTotal = 0
	c.state.TradedTotal = 0
	c.state.KilledTotal = 0
	c.state.KilledByRule = newKilledByRuleMap()
	c.state.OpenPositions = []Position{}
	c.state.ClosedTrades = []ClosedTrade{}
	c.state.RecentLogs = []LogEntry{}
	c.posSeq = 0
	c.lastLLMCall = time.Time{}
	c.addLogLocked("Crew", "INFO", "State reset to $150.00")
	c.state.UpdatedAt = nowISO()
	c.persistStateLocked()
	c.mu.Unlock()

	c.broadcastState()
	return nil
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
	if c.intervalCh == nil {
		c.intervalCh = make(chan time.Duration, 1)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.loopCancel = cancel
	stopCh := c.stopCh
	intervalCh := c.intervalCh
	intervalSec := DefaultIntervalSec
	if c.cfg != nil {
		intervalSec = clampIntervalSec(c.cfg.IntervalSec)
	}
	interval := time.Duration(intervalSec * float64(time.Second))
	c.loopWG.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.loopWG.Done()
		c.runOnceContext(ctx)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case newInterval := <-intervalCh:
				if newInterval >= time.Duration(MinIntervalSec*float64(time.Second)) {
					ticker.Reset(newInterval)
				}
			case <-ticker.C:
				c.runOnceContext(ctx)
			}
		}
	}()
}

// StopLoop stops the background crew loop and cancels in-flight network calls.
func (c *Crew) StopLoop() {
	c.mu.Lock()
	if !c.running {
		wallet := c.wallet
		c.mu.Unlock()
		if wallet != nil {
			wallet.Close()
		}
		return
	}
	c.running = false
	c.state.CrewRunning = false
	cancel := c.loopCancel
	c.loopCancel = nil
	close(c.stopCh)
	wallet := c.wallet
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	c.loopWG.Wait()
	if wallet != nil {
		wallet.Close()
	}
	c.broadcastState()
}

// StateSnapshot returns a deep copy of the current DeskState.
func (c *Crew) StateSnapshot() DeskState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	st := c.state
	st.OpenPositions = append([]Position(nil), c.state.OpenPositions...)
	st.ClosedTrades = append([]ClosedTrade(nil), c.state.ClosedTrades...)
	st.RecentLogs = append([]LogEntry(nil), c.state.RecentLogs...)
	st.EnvFilesLoaded = append([]string(nil), c.state.EnvFilesLoaded...)
	st.KilledByRule = newKilledByRuleMap()
	for k, v := range c.state.KilledByRule {
		st.KilledByRule[k] = v
	}
	return st
}

// Subscribe registers an SSE subscriber channel.
func (c *Crew) Subscribe() chan []byte {
	ch := make(chan []byte, 4)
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
	c.subMu.Lock()
	for ch := range c.subscribers {
		select {
		case ch <- nil:
		default:
		}
	}
	c.subMu.Unlock()
}

// RunOnce executes one full 6-agent cycle: Scout -> Filter -> Analyst -> Executor -> Risk -> Logger.
func (c *Crew) RunOnce() DeskState {
	return c.runOnceContext(context.Background())
}

func (c *Crew) runOnceContext(ctx context.Context) DeskState {
	c.runMu.Lock()
	defer c.runMu.Unlock()

	if ctx.Err() != nil {
		return c.StateSnapshot()
	}

	c.mu.Lock()
	c.ensureCurrentDayLocked()
	c.state.CycleCount++
	cycle := c.state.CycleCount
	mode := c.state.Mode
	c.state.Stopped = c.isStopFilePresent()
	stopped := c.state.Stopped
	c.mu.Unlock()

	// 1. Risk update on existing positions first (includes live Take-Half / Stop / Exit)
	c.runRiskPass(ctx, mode)
	if ctx.Err() != nil {
		return c.StateSnapshot()
	}

	// Sync real on-chain SOL balance when RPC + wallet are configured so Live never shows stale paper equity.
	c.syncWalletBalanceContext(ctx)
	if ctx.Err() != nil {
		return c.StateSnapshot()
	}

	// Re-read stopped flag in case daily circuit breaker triggered in runRiskPass
	c.mu.RLock()
	stopped = c.state.Stopped
	c.mu.RUnlock()

	// 2. Scout scan (in live mode: DexScreener + on-chain RPC mint check + RugCheck LP/holders)
	candidates := c.runScoutContext(ctx, mode)
	if ctx.Err() != nil {
		return c.StateSnapshot()
	}

	c.mu.Lock()
	c.state.ScannedTotal += len(candidates)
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
			c.state.KilledTotal++
			if c.state.KilledByRule == nil {
				c.state.KilledByRule = newKilledByRuleMap()
			}
			c.state.KilledByRule[ruleBucket(reason)]++
			c.addLogLocked("Filter", "DEBUG", fmt.Sprintf("REJECT %s: %s", tok.Symbol, reason))
			c.mu.Unlock()
		}
	}

	// 4. Analyst (deterministic score 70+ gate + optional LLM API advisory / veto gate)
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

	approved = c.applyLLMGateContext(ctx, stopped, survivors, approved)

	// 5. Executor (8% max equity, capped by DESK_MAX_LIVE_TRADE_USD in live mode, max 3 open positions, respects STOP)
	if ctx.Err() == nil {
		if !stopped {
			for _, tok := range approved {
				if ctx.Err() != nil {
					break
				}
				c.runExecutor(ctx, tok)
			}
			c.mu.RLock()
			needPostBuySync := c.state.LiveArmed && len(approved) > 0
			c.mu.RUnlock()
			if needPostBuySync {
				c.syncWalletBalanceContext(ctx)
			}
		} else if len(approved) > 0 {
			c.mu.Lock()
			c.addLogLocked("Executor", "WARN", "Entries halted: STOP file active")
			c.mu.Unlock()
		}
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

// applyLLMGateContext executes structured LLM risk assessment with cooldown protection.
// In "advisory" mode it logs structured commentary without altering trade execution.
// In "veto" mode it applies bounded ScoreDelta [-15, +5] and blocks entries on AVOID, low score,
// provider error, or active cooldown (fail-closed).
func (c *Crew) applyLLMGateContext(ctx context.Context, stopped bool, survivors, approved []TokenCandidate) []TokenCandidate {
	c.mu.RLock()
	cfg := c.cfg
	lastCall := c.lastLLMCall
	c.mu.RUnlock()

	if cfg == nil || !cfg.LLMEnabled || stopped || ctx.Err() != nil {
		return approved
	}
	cooldown := time.Duration(clampCooldownSec(cfg.GrokCooldownSec) * float64(time.Second))
	gate := strings.ToLower(strings.TrimSpace(cfg.LLMGate))

	if gate == "veto" {
		if len(approved) == 0 {
			return nil
		}
		var gated []TokenCandidate
		for _, tok := range approved {
			if ctx.Err() != nil {
				break
			}
			c.mu.Lock()
			ready := cooldown == 0 || c.lastLLMCall.IsZero() || time.Since(c.lastLLMCall) >= cooldown
			if ready {
				c.lastLLMCall = time.Now()
			}
			c.mu.Unlock()

			if !ready {
				c.mu.Lock()
				c.addLogLocked("Analyst", "DEBUG", fmt.Sprintf("SKIP %s: AI veto cooldown aktif (%.0fs)", tok.Symbol, cfg.GrokCooldownSec))
				c.mu.Unlock()
				continue
			}

			assess, err := c.llmAssessCandidateContext(ctx, tok)
			if ctx.Err() != nil {
				break
			}
			if err != nil {
				c.mu.Lock()
				c.addLogLocked("Analyst", "WARN", fmt.Sprintf("VETO %s: AI gate error (%s) — fail-closed", tok.Symbol, sanitizeLLMError(err)))
				c.mu.Unlock()
				continue
			}
			newScore := tok.Score + assess.ScoreDelta
			if newScore < 0 {
				newScore = 0
			} else if newScore > 99 {
				newScore = 99
			}
			tok.Score = newScore
			tok.AnalystNote = fmt.Sprintf("%s | AI:%s(%d%% %+d)", tok.AnalystNote, assess.Verdict, assess.Confidence, assess.ScoreDelta)
			if assess.Verdict == "AVOID" || tok.Score < MinAnalystScore {
				c.mu.Lock()
				c.addLogLocked("Analyst", "WARN", fmt.Sprintf("VETO %s by AI [%s %d%% delta=%+d score=%d]: %s", tok.Symbol, assess.Verdict, assess.Confidence, assess.ScoreDelta, tok.Score, assess.Summary))
				c.mu.Unlock()
				continue
			}
			c.mu.Lock()
			c.addLogLocked("Analyst", "INFO", fmt.Sprintf("AI APPROVE %s [%s %d%% delta=%+d score=%d]: %s", tok.Symbol, assess.Verdict, assess.Confidence, assess.ScoreDelta, tok.Score, assess.Summary))
			c.mu.Unlock()
			gated = append(gated, tok)
		}
		return gated
	}

	// Default "advisory" mode: evaluate top candidate without changing deterministic execution.
	if len(survivors) == 0 {
		return approved
	}
	target := survivors[0]
	if len(approved) > 0 {
		target = approved[0]
	}
	if cooldown > 0 && !lastCall.IsZero() && time.Since(lastCall) < cooldown {
		return approved
	}
	c.mu.Lock()
	c.lastLLMCall = time.Now()
	c.mu.Unlock()

	assess, err := c.llmAssessCandidateContext(ctx, target)
	if ctx.Err() == nil {
		c.mu.Lock()
		if err != nil {
			c.addLogLocked("Analyst", "WARN", fmt.Sprintf("AI advice unavailable (%s); deterministic rules unchanged", sanitizeLLMError(err)))
		} else {
			c.addLogLocked("Analyst", "INFO", fmt.Sprintf("AI advisory [%s %d%%] %s: %s", assess.Verdict, assess.Confidence, target.Symbol, assess.Summary))
		}
		c.mu.Unlock()
	}
	return approved
}

func sanitizeLLMError(err error) string {
	if err == nil {
		return ""
	}
	msg := redactSecretsInText(err.Error())
	switch {
	case strings.Contains(msg, "invalid LLM configuration"):
		return "config"
	case strings.HasPrefix(msg, "konfigurasi tidak cocok:"):
		return truncate(msg, 180)
	case strings.HasPrefix(msg, "provider HTTP "):
		return truncate(msg, 220)
	case strings.HasPrefix(msg, "timeout koneksi"):
		return truncate(msg, 180)
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "network/response error"
	}
}

func (c *Crew) ensureCurrentDayLocked() {
	today := todayWIB()
	if c.state.DayStartDate == "" {
		c.state.DayStartDate = today
		if c.state.DayStartEquityUSD <= 0 {
			c.state.DayStartEquityUSD = c.state.EquityStartUSD
		}
		if c.state.LiveDayStartUSD <= 0 && c.state.LiveEquityUSD > 0 {
			c.state.LiveDayStartUSD = c.state.LiveEquityUSD
		}
		return
	}
	if c.state.DayStartDate != today {
		c.state.DayStartDate = today
		if isFinite(c.state.EquityUSD) && c.state.EquityUSD > 0 {
			c.state.DayStartEquityUSD = c.state.EquityUSD
		} else {
			c.state.DayStartEquityUSD = EquityStartUSD
		}
		if c.state.WalletSynced && isFinite(c.state.LiveEquityUSD) && c.state.LiveEquityUSD > 0 {
			c.state.LiveDayStartUSD = c.state.LiveEquityUSD
		}
	}
}

// --- Agent 1: Scout ---

func (c *Crew) runScout(mode string) []TokenCandidate {
	return c.runScoutContext(context.Background(), mode)
}

func (c *Crew) runScoutContext(ctx context.Context, mode string) []TokenCandidate {
	if mode == "live" {
		if live := c.fetchDexScreenerLiveContext(ctx); len(live) > 0 {
			return live
		}
		return nil
	}
	return c.generateDemoCandidates()
}

func (c *Crew) fetchDexScreenerLiveContext(ctx context.Context) []TokenCandidate {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DexScreenerBoostsURL, nil)
	if err != nil {
		return nil
	}
	setStandardJSONHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var raw []struct {
		ChainID      string `json:"chainId"`
		TokenAddress string `json:"tokenAddress"`
		Description  string `json:"description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDexHTTPBytes)).Decode(&raw); err != nil {
		return nil
	}
	seenMints := make(map[string]bool, 8)
	var out []TokenCandidate
	for _, item := range raw {
		if ctx.Err() != nil {
			break
		}
		if strings.ToLower(item.ChainID) != "solana" || !isValidSolanaMint(item.TokenAddress) {
			continue
		}
		if seenMints[item.TokenAddress] {
			continue
		}
		seenMints[item.TokenAddress] = true
		if len(out) >= 5 {
			break
		}
		if tc, ok := c.fetchPairDetailsContext(ctx, item.TokenAddress); ok {
			// Only spend RPC + RugCheck calls on candidates that pass basic DexScreener liquidity/momentum bounds.
			if tc.LiquidityUSD >= 40000.0 && tc.ChangeH1Pct <= 80.0 {
				if err := c.enrichTokenSafetyContext(ctx, &tc); err != nil {
					c.mu.Lock()
					c.addLogLocked("Scout", "DEBUG", fmt.Sprintf("Safety check %s incomplete: %s", tc.Symbol, err.Error()))
					c.mu.Unlock()
				}
			}
			out = append(out, tc)
		}
	}
	return out
}

func (c *Crew) fetchPairDetailsContext(ctx context.Context, mint string) (TokenCandidate, bool) {
	if !isValidSolanaMint(mint) {
		return TokenCandidate{}, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DexScreenerPairsURL+url.PathEscape(mint), nil)
	if err != nil {
		return TokenCandidate{}, false
	}
	setStandardJSONHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return TokenCandidate{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return TokenCandidate{}, false
	}
	var payload struct {
		Pairs []struct {
			ChainID   string `json:"chainId"`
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
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDexHTTPBytes)).Decode(&payload); err != nil || len(payload.Pairs) == 0 {
		return TokenCandidate{}, false
	}

	bestIdx := -1
	bestLiq := -1.0
	bestPrice := 0.0
	for i, pair := range payload.Pairs {
		if pair.ChainID != "" && !strings.EqualFold(pair.ChainID, "solana") {
			continue
		}
		price, err := strconv.ParseFloat(strings.TrimSpace(pair.PriceUSD), 64)
		if err != nil || !isFinite(price) || price <= 0 {
			continue
		}
		liq := pair.Liquidity.USD
		if !isFinite(liq) || liq < 0 {
			liq = 0
		}
		if liq > bestLiq {
			bestLiq = liq
			bestIdx = i
			bestPrice = price
		}
	}
	if bestIdx < 0 {
		return TokenCandidate{}, false
	}
	p := payload.Pairs[bestIdx]
	return TokenCandidate{
		Mint:         mint,
		Symbol:       p.BaseToken.Symbol,
		Name:         p.BaseToken.Name,
		DEX:          p.DexID,
		PriceUSD:     bestPrice,
		LiquidityUSD: p.Liquidity.USD,
		VolumeH1USD:  p.Volume.H1,
		ChangeH1Pct:  p.PriceChange.H1,
		// DataComplete stays false until BOTH on-chain RPC mint check AND RugCheck report succeed.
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
	if !t.DataComplete || t.Mint == "" || t.Symbol == "" ||
		!isFinite(t.PriceUSD) || t.PriceUSD <= 0 ||
		!isFinite(t.LiquidityUSD) || t.LiquidityUSD < 0 ||
		!isFinite(t.VolumeH1USD) || t.VolumeH1USD < 0 ||
		!isFinite(t.ChangeH1Pct) ||
		!isFinite(t.Top10Pct) || t.Top10Pct < 0 ||
		!isFinite(t.DevPct) || t.DevPct < 0 ||
		!isFinite(t.BundledPct) || t.BundledPct < 0 {
		return false, "rule #8: incomplete/missing data (fail-closed)"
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

func (c *Crew) runExecutor(ctx context.Context, t TokenCandidate) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.state.Stopped || c.isStopFilePresent() {
		return
	}
	if len(c.state.OpenPositions) >= MaxOpenPositions {
		return
	}
	for _, p := range c.state.OpenPositions {
		if strings.EqualFold(p.Symbol, t.Symbol) || p.Mint == t.Mint {
			return
		}
	}

	execMode := c.cfg.ExecutionMode
	sizeUSD := round2(c.state.EquityUSD * MaxSizePct)
	if !isFinite(sizeUSD) || sizeUSD <= 0 {
		return
	}

	isLive := execMode == "live"
	isDryRun := execMode == "dryrun" && !strings.HasPrefix(t.Mint, "Demo")
	txSig := ""
	boughtRaw := uint64(0)
	isPaperPos := true

	if isLive {
		if strings.HasPrefix(t.Mint, "Demo") {
			c.addLogLocked("Executor", "WARN", fmt.Sprintf("LIVE BUY %s diblokir: mint demo tidak dapat dieksekusi on-chain", t.Symbol))
			return
		}
		if armed, reason := c.cfg.IsLiveExecutionArmed(); !armed {
			c.addLogLocked("Executor", "WARN", "Live execution belum aktif: "+reason)
			return
		}
		if !c.state.WalletSynced {
			c.mu.Unlock()
			c.syncWalletBalanceContext(ctx)
			c.mu.Lock()
			if ctx.Err() != nil || c.state.Stopped || c.isStopFilePresent() || len(c.state.OpenPositions) >= MaxOpenPositions {
				return
			}
			for _, p := range c.state.OpenPositions {
				if strings.EqualFold(p.Symbol, t.Symbol) || p.Mint == t.Mint {
					return
				}
			}
		}
		if !c.state.WalletSynced || !isFinite(c.state.WalletBalanceUSD) {
			c.addLogLocked("Executor", "WARN", fmt.Sprintf("LIVE BUY %s dilewati: saldo wallet on-chain belum tersinkron (%s)", t.Symbol, c.state.WalletBalanceErr))
			return
		}
		liveBase := c.state.LiveEquityUSD
		if !isFinite(liveBase) || liveBase <= 0 {
			liveBase = c.state.WalletBalanceUSD
		}
		sizeUSD = round2(liveBase * MaxSizePct)
		spendableSOL := c.state.WalletSolBalance - c.cfg.MinSolForGas
		if spendableSOL <= 0.0001 {
			c.addLogLocked("Executor", "WARN", fmt.Sprintf("LIVE BUY %s dilewati: saldo %.6f SOL <= cadangan gas %.4f SOL", t.Symbol, c.state.WalletSolBalance, c.cfg.MinSolForGas))
			return
		}
		solPrice := c.state.WalletSolPriceUSD
		if !isFinite(solPrice) || solPrice <= 0 {
			solPrice = 150.0
		}
		spendableUSD := round2(spendableSOL * solPrice)
		if sizeUSD > spendableUSD {
			sizeUSD = spendableUSD
		}
		if sizeUSD > c.cfg.MaxLiveTradeUSD {
			sizeUSD = round2(c.cfg.MaxLiveTradeUSD)
		}
		if !isFinite(sizeUSD) || sizeUSD < 0.05 {
			c.addLogLocked("Executor", "WARN", fmt.Sprintf("LIVE BUY %s dilewati: ukuran posisi $%.2f terlalu kecil", t.Symbol, sizeUSD))
			return
		}
		wallet := c.wallet
		c.mu.Unlock()
		res := wallet.ExecuteBuyContext(ctx, t.Mint, sizeUSD, true)
		c.mu.Lock()
		if !res.Confirmed {
			if res.ConfirmTimedOut && res.Signature != "" {
				c.addLogLocked("Wallet", "WARN", fmt.Sprintf("LIVE BUY %s tx=%s konfirmasi timeout — cek wallet sebelum retry", t.Symbol, res.Signature))
			} else {
				c.addLogLocked("Wallet", "WARN", fmt.Sprintf("LIVE BUY %s gagal: %s", t.Symbol, res.Error))
			}
			return
		}
		txSig = res.Signature
		boughtRaw = res.BoughtRaw
		isPaperPos = false
		c.addLogLocked("Wallet", "INFO", fmt.Sprintf("LIVE BUY CONFIRMED %s tx=%s raw=%d size=$%.2f", t.Symbol, txSig, boughtRaw, sizeUSD))
		// Always record a confirmed on-chain buy even if shutdown raced with confirmation.
	} else if isDryRun {
		wallet := c.wallet
		c.mu.Unlock()
		res := wallet.ExecuteBuyContext(ctx, t.Mint, sizeUSD, false)
		c.mu.Lock()
		if res.Error != "" {
			c.addLogLocked("Wallet", "WARN", fmt.Sprintf("%s BUY %s failed: %s", strings.ToUpper(res.Mode), t.Symbol, res.Error))
			return
		}
		c.addLogLocked("Wallet", "INFO", fmt.Sprintf("DRYRUN SIM OK %s out=%s", t.Symbol, res.OutAmount))
		if ctx.Err() != nil || c.state.Stopped || c.isStopFilePresent() || len(c.state.OpenPositions) >= MaxOpenPositions {
			return
		}
		for _, p := range c.state.OpenPositions {
			if strings.EqualFold(p.Symbol, t.Symbol) || p.Mint == t.Mint {
				return
			}
		}
	}

	c.posSeq++
	pos := Position{
		ID:             fmt.Sprintf("POS-%04d", c.posSeq),
		Mint:           t.Mint,
		Symbol:         t.Symbol,
		Score:          t.Score,
		EntryPrice:     t.PriceUSD,
		CurrentPrice:   t.PriceUSD,
		PeakPrice:      t.PriceUSD,
		SizeUSD:        sizeUSD,
		RemainingFrac:  1.0,
		StopFloorPct:   StopPct,
		OpenedAt:       nowISO(),
		OpenedUnix:     time.Now().Unix(),
		Paper:          isPaperPos,
		TxSig:          txSig,
		TokenRawAmount: boughtRaw,
	}
	c.state.OpenPositions = append(c.state.OpenPositions, pos)
	c.state.TradedTotal++
	c.addLogLocked("Executor", "INFO", fmt.Sprintf("OPEN %s (%s) size=$%.2f @ $%.6f [mode=%s paper=%t]", pos.Symbol, pos.ID, pos.SizeUSD, pos.EntryPrice, execMode, pos.Paper))
	if !pos.Paper {
		c.persistStateLocked()
	}
}

// --- Agent 5: Risk ---

func (c *Crew) fetchLivePriceUSDContext(ctx context.Context, mint string) (float64, bool) {
	if mint == "" || strings.HasPrefix(mint, "Demo") {
		return 0, false
	}
	tc, ok := c.fetchPairDetailsContext(ctx, mint)
	if !ok || !isFinite(tc.PriceUSD) || tc.PriceUSD <= 0 {
		return 0, false
	}
	return tc.PriceUSD, true
}

type pendingLiveAction struct {
	posID        string
	mint         string
	symbol       string
	frac         float64
	isExit       bool
	reason       string
	pnlPct       float64
	currentPrice float64
}

func (c *Crew) runRiskPass(ctx context.Context, mode string) {
	// Phase A: Fetch live prices from DexScreener outside the lock so SSE/HTTP never blocks.
	livePrices := map[string]float64{}
	c.mu.RLock()
	mints := make([]string, 0, len(c.state.OpenPositions))
	for _, p := range c.state.OpenPositions {
		if mode == "live" || !p.Paper {
			mints = append(mints, p.Mint)
		}
	}
	c.mu.RUnlock()

	for _, m := range mints {
		if ctx.Err() != nil {
			return
		}
		if px, ok := c.fetchLivePriceUSDContext(ctx, m); ok {
			livePrices[m] = px
		}
	}

	// Phase B: Evaluate stops, take-half, and exits under lock; defer live on-chain sells outside lock.
	var liveActions []pendingLiveAction

	c.mu.Lock()
	if len(c.state.OpenPositions) == 0 {
		c.mu.Unlock()
		return
	}

	var remaining []Position
	nowUnix := time.Now().Unix()

	for _, pos := range c.state.OpenPositions {
		if !isFinite(pos.EntryPrice) || pos.EntryPrice <= 0 {
			remaining = append(remaining, pos)
			continue
		}
		if mode == "demo" && pos.Paper {
			delta := (c.rng.Float64() - 0.46) * 0.14
			pos.CurrentPrice = round6(math.Max(0.000001, pos.CurrentPrice*(1.0+delta)))
		} else if px, ok := livePrices[pos.Mint]; ok && px > 0 {
			pos.CurrentPrice = px
		}
		if pos.CurrentPrice > pos.PeakPrice {
			pos.PeakPrice = pos.CurrentPrice
		}

		pnlPct := ((pos.CurrentPrice - pos.EntryPrice) / pos.EntryPrice) * 100.0
		peakPct := ((pos.PeakPrice - pos.EntryPrice) / pos.EntryPrice) * 100.0
		pos.PnLPct = round2(pnlPct)
		pos.PnLUSD = round2(pos.SizeUSD * pos.RemainingFrac * (pnlPct / 100.0))

		// Trailing stop floor
		floor := StopPct
		for _, lvl := range TrailLevels {
			if peakPct >= lvl.PeakPct {
				floor = lvl.FloorPct
				break
			}
		}
		pos.StopFloorPct = floor

		holdHours := float64(nowUnix-pos.OpenedUnix) / 3600.0
		exitReason := ""
		if pnlPct <= floor {
			if floor < 0 {
				exitReason = fmt.Sprintf("hard_stop (%.1f%% <= %.1f%%)", pnlPct, floor)
			} else {
				exitReason = fmt.Sprintf("trailing_stop (%.1f%% <= +%.1f%%)", pnlPct, floor)
			}
		} else if holdHours >= MaxHoldHours {
			exitReason = fmt.Sprintf("max_hold (%.1fh)", holdHours)
		}

		// Live on-chain positions execute real Jupiter sells outside c.mu before mutating position state.
		if !pos.Paper {
			if exitReason != "" {
				liveActions = append(liveActions, pendingLiveAction{
					posID:        pos.ID,
					mint:         pos.Mint,
					symbol:       pos.Symbol,
					frac:         1.0,
					isExit:       true,
					reason:       exitReason,
					pnlPct:       pnlPct,
					currentPrice: pos.CurrentPrice,
				})
			} else if !pos.TookHalf && pnlPct >= TakeHalfAtPct {
				liveActions = append(liveActions, pendingLiveAction{
					posID:        pos.ID,
					mint:         pos.Mint,
					symbol:       pos.Symbol,
					frac:         0.5,
					isExit:       false,
					reason:       "take_half",
					pnlPct:       pnlPct,
					currentPrice: pos.CurrentPrice,
				})
			}
			remaining = append(remaining, pos)
			continue
		}

		// Paper Take-Half at +100%
		if !pos.TookHalf && pnlPct >= TakeHalfAtPct {
			halfPnL := round2(pos.SizeUSD * 0.5 * (pnlPct / 100.0))
			c.state.RealizedPnLUSD = round2(c.state.RealizedPnLUSD + halfPnL)
			pos.RemainingFrac = 0.5
			pos.TookHalf = true
			pos.PnLUSD = round2(pos.SizeUSD * pos.RemainingFrac * (pnlPct / 100.0))
			c.addLogLocked("Risk", "INFO", fmt.Sprintf("TAKE-HALF %s at +%.1f%% (+$%.2f)", pos.Symbol, pnlPct, halfPnL))
		}

		// Paper Exit
		if exitReason != "" {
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
	c.mu.Unlock()

	// Phase C: Execute queued live on-chain Take-Half / Exit sells without holding c.mu.
	for _, act := range liveActions {
		if ctx.Err() != nil {
			break
		}
		c.mu.RLock()
		cfg := c.cfg
		wallet := c.wallet
		c.mu.RUnlock()

		if cfg == nil || wallet == nil {
			continue
		}
		if armed, reason := cfg.IsLiveExecutionArmed(); !armed {
			c.mu.Lock()
			c.addLogLocked("Risk", "WARN", fmt.Sprintf("LIVE SELL %s dilewati (live belum aktif: %s)", act.symbol, reason))
			c.mu.Unlock()
			continue
		}

		res := wallet.ExecuteSellContext(ctx, act.mint, act.frac, true)

		c.mu.Lock()
		idx := -1
		for i, p := range c.state.OpenPositions {
			if p.ID == act.posID {
				idx = i
				break
			}
		}
		if idx < 0 {
			c.mu.Unlock()
			continue
		}
		if !res.Confirmed {
			c.addLogLocked("Risk", "WARN", fmt.Sprintf("LIVE SELL %s (%s) gagal: %s — posisi tetap terbuka untuk retry", act.symbol, act.reason, res.Error))
			c.mu.Unlock()
			continue
		}

		pos := c.state.OpenPositions[idx]
		if !act.isExit {
			halfPnL := round2(pos.SizeUSD * 0.5 * (act.pnlPct / 100.0))
			c.state.RealizedPnLUSD = round2(c.state.RealizedPnLUSD + halfPnL)
			pos.RemainingFrac = 0.5
			pos.TookHalf = true
			pos.TokenRawAmount = res.RemainingRaw
			pos.PnLUSD = round2(pos.SizeUSD * pos.RemainingFrac * (act.pnlPct / 100.0))
			c.state.OpenPositions[idx] = pos
			c.addLogLocked("Risk", "INFO", fmt.Sprintf("LIVE TAKE-HALF OK %s tx=%s at +%.1f%% (+$%.2f)", pos.Symbol, res.Signature, act.pnlPct, halfPnL))
		} else {
			realized := round2(pos.SizeUSD * pos.RemainingFrac * (act.pnlPct / 100.0))
			c.state.RealizedPnLUSD = round2(c.state.RealizedPnLUSD + realized)
			trade := ClosedTrade{
				ID:         pos.ID,
				Symbol:     pos.Symbol,
				Mint:       pos.Mint,
				EntryPrice: pos.EntryPrice,
				ExitPrice:  act.currentPrice,
				SizeUSD:    round2(pos.SizeUSD * pos.RemainingFrac),
				PnLPct:     round2(act.pnlPct),
				PnLUSD:     realized,
				Reason:     act.reason,
				ClosedAt:   nowISO(),
				Paper:      false,
				TxSig:      res.Signature,
			}
			c.state.OpenPositions = append(c.state.OpenPositions[:idx], c.state.OpenPositions[idx+1:]...)
			c.state.ClosedTrades = append([]ClosedTrade{trade}, c.state.ClosedTrades...)
			if len(c.state.ClosedTrades) > 50 {
				c.state.ClosedTrades = c.state.ClosedTrades[:50]
			}
			c.addLogLocked("Risk", "INFO", fmt.Sprintf("LIVE CLOSE OK %s (%s) tx=%s PnL=%+.1f%% ($%+.2f)", pos.Symbol, act.reason, res.Signature, act.pnlPct, realized))
		}
		c.persistStateLocked()
		c.mu.Unlock()
	}

	// Phase D: Recompute equity and check daily circuit breaker (-15%).
	c.mu.Lock()
	c.recalcEquityLocked()
	activeDayPnLPct := c.state.DayPnLPct
	if c.state.LiveArmed && c.state.WalletSynced && c.state.LiveDayStartUSD > 0 {
		activeDayPnLPct = c.state.LivePnLPct
	}
	if activeDayPnLPct <= DayStopPct && !c.state.Stopped {
		_ = os.WriteFile(c.cfg.StopFilePath(), []byte("day_circuit_breaker\n"), 0o600)
		c.state.Stopped = true
		c.addLogLocked("Risk", "WARN", fmt.Sprintf("CIRCUIT BREAKER triggered: day PnL %.2f%% <= %.1f%%", activeDayPnLPct, DayStopPct))
	}
	c.mu.Unlock()
}

func (c *Crew) recalcEquityLocked() {
	var unreal float64
	var liveOpenUSD float64
	for _, p := range c.state.OpenPositions {
		if isFinite(p.PnLUSD) {
			unreal += p.PnLUSD
		}
		if !p.Paper {
			val := p.SizeUSD*p.RemainingFrac + p.PnLUSD
			if isFinite(val) && val > 0 {
				liveOpenUSD += val
			}
		}
	}
	c.state.UnrealizedPnL = round2(unreal)
	if !isFinite(c.state.EquityStartUSD) || c.state.EquityStartUSD <= 0 {
		c.state.EquityStartUSD = EquityStartUSD
	}
	c.state.EquityUSD = round2(c.state.EquityStartUSD + c.state.RealizedPnLUSD + c.state.UnrealizedPnL)
	dayBase := c.state.DayStartEquityUSD
	if !isFinite(dayBase) || dayBase <= 0 {
		dayBase = c.state.EquityStartUSD
		c.state.DayStartEquityUSD = dayBase
	}
	c.state.DayPnLPct = round2(((c.state.EquityUSD - dayBase) / dayBase) * 100.0)

	if c.state.WalletSynced {
		c.state.LiveEquityUSD = round2(c.state.WalletBalanceUSD + liveOpenUSD)
		if !isFinite(c.state.LiveStartUSD) || c.state.LiveStartUSD <= 0 {
			c.state.LiveStartUSD = c.state.LiveEquityUSD
		}
		if !isFinite(c.state.LiveDayStartUSD) || c.state.LiveDayStartUSD <= 0 {
			c.state.LiveDayStartUSD = c.state.LiveEquityUSD
		}
		c.state.LivePnLUSD = round2(c.state.LiveEquityUSD - c.state.LiveStartUSD)
		if c.state.LiveDayStartUSD > 0 {
			c.state.LivePnLPct = round2(((c.state.LiveEquityUSD - c.state.LiveDayStartUSD) / c.state.LiveDayStartUSD) * 100.0)
		} else {
			c.state.LivePnLPct = 0
		}
	}
}

// --- Agent 6: Logger ---

func (c *Crew) addLogLocked(agent, level, msg string) {
	entry := LogEntry{
		Time:    nowWIB().Format("15:04:05"),
		Agent:   agent,
		Level:   level,
		Message: msg,
	}
	c.state.RecentLogs = append([]LogEntry{entry}, c.state.RecentLogs...)
	if len(c.state.RecentLogs) > 80 {
		c.state.RecentLogs = c.state.RecentLogs[:80]
	}
	if c.cfg == nil {
		return
	}
	logPath := c.cfg.LogFilePath()
	if info, err := os.Stat(logPath); err == nil && info.Size() >= maxLogFileBytes {
		_ = os.Rename(logPath, logPath+".1")
	}
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		if b, err := json.Marshal(entry); err == nil {
			_, _ = f.Write(append(b, '\n'))
		}
		_ = f.Close()
	}
}

func (c *Crew) persistStateLocked() {
	if c.cfg == nil {
		return
	}
	b, err := json.MarshalIndent(c.state, "", "  ")
	if err != nil {
		return
	}
	tmp := c.cfg.StateFilePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		_ = os.Rename(tmp, c.cfg.StateFilePath())
	}
}

func (c *Crew) loadState() {
	if c.cfg == nil {
		return
	}
	b, err := os.ReadFile(c.cfg.StateFilePath())
	if err != nil {
		return
	}
	var loaded DeskState
	if err := json.Unmarshal(b, &loaded); err == nil && isFinite(loaded.EquityStartUSD) && loaded.EquityStartUSD > 0 {
		loaded.Mode = c.cfg.Mode
		loaded.Paper = c.cfg.Paper
		loaded.EnvFilesLoaded = append([]string(nil), c.cfg.EnvFilesLoaded...)
		armed, msg := c.cfg.IsLiveExecutionArmed()
		loaded.LiveArmed = armed
		loaded.LiveStatus = msg
		if c.wallet != nil {
			loaded.WalletPubKey = c.wallet.PublicKey()
			loaded.WalletHasSigner = c.wallet.HasSigner()
		}
		if loaded.KilledByRule == nil {
			loaded.KilledByRule = newKilledByRuleMap()
		}
		if loaded.DayStartDate == "" {
			loaded.DayStartDate = todayWIB()
		}
		if !isFinite(loaded.DayStartEquityUSD) || loaded.DayStartEquityUSD <= 0 {
			loaded.DayStartEquityUSD = loaded.EquityStartUSD
		}
		c.state = loaded
		c.posSeq = maxPositionSeq(loaded.OpenPositions, loaded.ClosedTrades)
	}
}

func maxPositionSeq(open []Position, closed []ClosedTrade) int {
	maxSeq := 0
	parseSeq := func(id string) {
		if !strings.HasPrefix(id, "POS-") {
			return
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(id, "POS-")); err == nil && n > maxSeq {
			maxSeq = n
		}
	}
	for _, p := range open {
		parseSeq(p.ID)
	}
	for _, t := range closed {
		parseSeq(t.ID)
	}
	return maxSeq
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round6(v float64) float64 { return math.Round(v*1000000) / 1000000 }
