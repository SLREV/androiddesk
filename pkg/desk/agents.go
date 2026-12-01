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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxDexHTTPBytes = 1 << 20 // 1 MiB cap for DexScreener responses
	maxLogFileBytes = 2 << 20 // 2 MiB rotation threshold for desk_log.jsonl

	// externalCloseReason marks positions released because the wallet no longer holds
	// the token (sold manually from Phantom or another wallet).
	externalCloseReason = "external_close"
	// ghostReconcileGrace keeps freshly opened positions out of the ghost check so an
	// RPC node that has not yet indexed the new token account cannot drop a real position.
	ghostReconcileGrace = 90 * time.Second
	// ghostReconcileRPCTimeout bounds each on-chain balance probe during the reconcile pass.
	ghostReconcileRPCTimeout = 8 * time.Second
	// ghostZeroConfirmations is how many consecutive zero-balance readings are required before a
	// position is released. A single flaky or partial RPC response can never close a real position.
	ghostZeroConfirmations = 2
)

// ErrLivePositionsPresent is returned when a reset is blocked by open non-paper positions.
var ErrLivePositionsPresent = errors.New("reset blocked: live positions require manual reconciliation")

// ErrPositionNotFound is returned when a requested position ID does not exist.
var ErrPositionNotFound = errors.New("position not found")

// ErrPositionStillFunded is returned when a ghost release is attempted for a live position
// whose token balance is not zero yet (the sell must go through Jupiter instead).
var ErrPositionStillFunded = errors.New("posisi masih memegang token di wallet")

type safetyCacheEntry struct {
	MintRevoked   bool
	FreezeRevoked bool
	LPSafe        bool
	Top10Pct      float64
	DevPct        float64
	BundledPct    float64
	DataComplete  bool
	ErrMsg        string
	ExpiresAt     time.Time
}

// Crew orchestrates the 6-agent trading desk.
type Crew struct {
	mu              sync.RWMutex
	runMu           sync.Mutex
	loopWG          sync.WaitGroup
	cfg             *Config
	wallet          *WalletClient
	state           DeskState
	rng             *rand.Rand
	httpClient      *http.Client
	stopCh          chan struct{}
	intervalCh      chan time.Duration
	loopCancel      context.CancelFunc
	running         bool
	subscribers     map[chan []byte]struct{}
	subMu           sync.Mutex
	posSeq          int
	aiCmdSeq        int
	lastLLMCall     time.Time
	lastGhostCheck  time.Time
	ghostStreak     map[string]int
	safetyCache     map[string]safetyCacheEntry
	lastSafetyErr    string
	lastExecErr      string
	dexFeedURLs      []string // optional override for tests
	dexPairsBaseURL  string   // optional override for tests
	geckoTrendingURL string   // optional override for tests
	geckoNewPoolsURL string   // optional override for tests
	priceURL         string   // optional Jupiter price endpoint override for tests
	stalePriceWarn   map[string]time.Time
}

type filterThresholds struct {
	MinLiquidityUSD float64
	MaxTop10Pct     float64
	MinLPLockedPct  float64
	MaxChange1hPct  float64
}

func defaultFilterThresholds() filterThresholds {
	return filterThresholds{
		MinLiquidityUSD: DefaultMinLiquidityUSD,
		MaxTop10Pct:     DefaultMaxTop10Pct,
		MinLPLockedPct:  DefaultMinLPLockedPct,
		MaxChange1hPct:  DefaultMaxChange1hPct,
	}
}

func (c *Crew) filterThresholds() filterThresholds {
	ft := defaultFilterThresholds()
	c.mu.RLock()
	cfg := c.cfg
	c.mu.RUnlock()
	if cfg == nil {
		return ft
	}
	if isFinite(cfg.MinLiquidityUSD) && cfg.MinLiquidityUSD >= MinAllowedLiquidityUSD && cfg.MinLiquidityUSD <= MaxAllowedLiquidityUSD {
		ft.MinLiquidityUSD = cfg.MinLiquidityUSD
	}
	if isFinite(cfg.MaxTop10Pct) && cfg.MaxTop10Pct >= MinAllowedTop10Pct && cfg.MaxTop10Pct <= MaxAllowedTop10Pct {
		ft.MaxTop10Pct = cfg.MaxTop10Pct
	}
	if isFinite(cfg.MinLPLockedPct) && cfg.MinLPLockedPct >= MinAllowedLPLockedPct && cfg.MinLPLockedPct <= 100.0 {
		ft.MinLPLockedPct = cfg.MinLPLockedPct
	}
	if isFinite(cfg.MaxChange1hPct) && cfg.MaxChange1hPct >= MinAllowedChange1hPct && cfg.MaxChange1hPct <= MaxAllowedChange1hPct {
		ft.MaxChange1hPct = cfg.MaxChange1hPct
	}
	return ft
}

func (c *Crew) maxOpenPositionsLocked() int {
	if c.cfg == nil || c.cfg.MaxOpenPositions <= 0 {
		return MaxOpenPositions
	}
	if c.cfg.MaxOpenPositions < MinAllowedOpenPositions {
		return MinAllowedOpenPositions
	}
	if c.cfg.MaxOpenPositions > MaxAllowedOpenPositions {
		return MaxAllowedOpenPositions
	}
	return c.cfg.MaxOpenPositions
}

// change1hBucketLabel is the "why rejected" bucket for the anti-pump entry filter. It tracks the
// default threshold so the dashboard label stays in sync with DefaultMaxChange1hPct.
func change1hBucketLabel() string {
	return fmt.Sprintf("+%.0f%% 1h", DefaultMaxChange1hPct)
}

func newKilledByRuleMap() map[string]int {
	return map[string]int{
		"liq < $40k":          0,
		"mint/freeze":         0,
		"LP unsafe":           0,
		"top10 > 25%":         0,
		"dev > 3%":            0,
		"bundled > 10%":       0,
		change1hBucketLabel(): 0,
		"missing data":        0,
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
		return change1hBucketLabel()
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
	c.safetyCache = nil
	c.lastLLMCall = time.Time{}
	c.lastGhostCheck = time.Time{}
	c.ghostStreak = nil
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
	// Run a lightweight Jupiter quote probe in live/dryrun mode so users immediately see
	// if Jupiter requires DESK_JUPITER_API_KEY (401/403) or is healthy.
	if wallet != nil && cfg != nil && (cfg.Mode == "live" || cfg.ExecutionMode == "live" || cfg.ExecutionMode == "dryrun") {
		jCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		_, _, jErr := wallet.GetJupiterQuoteContext(jCtx, SolMint, UsdcMint, "1000000")
		cancel()
		if jErr == nil {
			out["jupiter_ok"] = true
			out["jupiter_status"] = "Jupiter Quote OK"
		} else {
			out["jupiter_ok"] = false
			out["jupiter_status"] = jErr.Error()
		}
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
		c.autoCloseTokenAccountsForMint(ctx, trade.Mint)
		c.syncWalletBalanceContext(ctx)
	}
	c.broadcastState()
	return trade, nil
}

// ForceClosePosition releases a live position without sending any swap. It is only allowed
// when the wallet no longer holds the token (balance 0), which is exactly the "ghost position"
// left behind by a manual sell in Phantom. The slot is freed immediately so auto-entry can
// resume, and the position is moved to the closed-trade ledger with reason "external_close".
func (c *Crew) ForceClosePosition(ctx context.Context, posID string) (ClosedTrade, error) {
	c.runMu.Lock()
	defer c.runMu.Unlock()

	posID = strings.TrimSpace(posID)
	if posID == "" {
		return ClosedTrade{}, ErrPositionNotFound
	}
	if ctx == nil {
		ctx = context.Background()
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
	c.mu.RUnlock()
	if idx < 0 {
		return ClosedTrade{}, ErrPositionNotFound
	}
	if pos.Paper {
		return ClosedTrade{}, errors.New("posisi paper: gunakan Close biasa")
	}
	if wallet == nil {
		return ClosedTrade{}, errors.New("wallet client tidak tersedia")
	}
	pub := wallet.PublicKey()
	if pub == "" {
		return ClosedTrade{}, errors.New("wallet public key tidak tersedia")
	}
	rpcCtx, cancel := context.WithTimeout(ctx, ghostReconcileRPCTimeout)
	raw, err := wallet.GetTokenBalanceRawContext(rpcCtx, pub, pos.Mint)
	cancel()
	if err != nil {
		return ClosedTrade{}, fmt.Errorf("gagal cek saldo token on-chain: %w", err)
	}
	if raw > 0 {
		return ClosedTrade{}, fmt.Errorf("%w (%d unit masih ada) — gunakan Close untuk menjual via Jupiter", ErrPositionStillFunded, raw)
	}

	c.mu.Lock()
	curIdx := -1
	for i, p := range c.state.OpenPositions {
		if p.ID == posID {
			curIdx = i
			pos = p
			break
		}
	}
	if curIdx < 0 {
		c.mu.Unlock()
		return ClosedTrade{}, ErrPositionNotFound
	}
	pnlPct := 0.0
	if isFinite(pos.EntryPrice) && pos.EntryPrice > 0 && isFinite(pos.CurrentPrice) && pos.CurrentPrice > 0 {
		pnlPct = ((pos.CurrentPrice - pos.EntryPrice) / pos.EntryPrice) * 100.0
	}
	c.state.OpenPositions = append(c.state.OpenPositions[:curIdx], c.state.OpenPositions[curIdx+1:]...)
	trade := c.releaseGhostPositionLocked(pos, pnlPct, "FORCE RELEASE")
	c.recalcEquityLocked()
	c.state.UpdatedAt = nowISO()
	c.persistStateLocked()
	c.mu.Unlock()

	c.broadcastState()
	return trade, nil
}

// Reset resets paper trading state safely without racing with active cycles.
func (c *Crew) Reset() error {
	return c.resetContext(context.Background(), false)
}

// ResetForce resets state even when live positions are present, but only after verifying that
// every live position holds zero tokens on-chain (ghost positions left by manual sells).
// Funded positions still block the reset and must be sold from the dashboard first.
func (c *Crew) ResetForce(ctx context.Context) error {
	return c.resetContext(ctx, true)
}

func (c *Crew) resetContext(ctx context.Context, force bool) error {
	c.runMu.Lock()
	defer c.runMu.Unlock()

	if force {
		if err := c.verifyLivePositionsEmptyContext(ctx); err != nil {
			return err
		}
	}

	c.mu.Lock()
	if !force {
		for _, pos := range c.state.OpenPositions {
			if !pos.Paper {
				c.mu.Unlock()
				return ErrLivePositionsPresent
			}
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

// verifyLivePositionsEmptyContext reports whether every live position has zero token balance
// on-chain. RPC failures fail closed (reset stays blocked).
func (c *Crew) verifyLivePositionsEmptyContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.RLock()
	wallet := c.wallet
	poss := make([]Position, 0, len(c.state.OpenPositions))
	for _, p := range c.state.OpenPositions {
		if !p.Paper {
			poss = append(poss, p)
		}
	}
	c.mu.RUnlock()
	if len(poss) == 0 {
		return nil
	}
	if wallet == nil {
		return ErrLivePositionsPresent
	}
	pub := wallet.PublicKey()
	if pub == "" {
		return ErrLivePositionsPresent
	}
	for _, p := range poss {
		rpcCtx, cancel := context.WithTimeout(ctx, ghostReconcileRPCTimeout)
		raw, err := wallet.GetTokenBalanceRawContext(rpcCtx, pub, p.Mint)
		cancel()
		if err != nil {
			return fmt.Errorf("gagal verifikasi saldo on-chain %s: %w", p.Symbol, err)
		}
		if raw > 0 {
			return ErrLivePositionsPresent
		}
	}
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
	st.AIWatchlist = append([]WatchlistToken(nil), c.state.AIWatchlist...)
	if len(c.state.RecentAICommands) > 0 {
		cmds := make([]AICommandRecord, len(c.state.RecentAICommands))
		for i, rec := range c.state.RecentAICommands {
			rec.Picks = append([]AICommandPick(nil), rec.Picks...)
			cmds[i] = rec
		}
		st.RecentAICommands = cmds
	}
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

	c.mu.Lock()
	c.lastSafetyErr = ""
	c.lastExecErr = ""
	c.mu.Unlock()

	// 2. Scout scan (in live mode: DexScreener batch + on-chain RPC mint check + RugCheck LP/holders)
	candidates := c.runScoutContext(ctx, mode)
	if ctx.Err() != nil {
		return c.StateSnapshot()
	}

	ft := c.filterThresholds()
	diag := CycleDiagnostic{
		Scanned:      len(candidates),
		UpdatedAtWIB: nowWIBClock(),
	}
	for _, tok := range candidates {
		if tok.LiquidityUSD >= ft.MinLiquidityUSD && tok.ChangeH1Pct <= ft.MaxChange1hPct {
			diag.Liquid++
		}
		if tok.DataComplete {
			diag.SafetyOK++
		}
	}

	c.mu.Lock()
	c.state.ScannedTotal += len(candidates)
	c.addLogLocked("Scout", "INFO", fmt.Sprintf("Cycle #%d (%s): scanned %d candidate pairs (%d liq≥$%.0fk, %d safety OK)", cycle, mode, len(candidates), diag.Liquid, ft.MinLiquidityUSD/1000.0, diag.SafetyOK))
	c.mu.Unlock()

	// 3. Filter (8 deterministic hard-kill rules, fail-closed)
	var survivors []TokenCandidate
	cycleKills := map[string]int{}
	for _, tok := range candidates {
		ok, reason := runFilterWithThresholds(tok, ft)
		if ok {
			survivors = append(survivors, tok)
		} else {
			bucket := ruleBucket(reason)
			cycleKills[bucket]++
			c.mu.Lock()
			c.state.KilledTotal++
			if c.state.KilledByRule == nil {
				c.state.KilledByRule = newKilledByRuleMap()
			}
			c.state.KilledByRule[bucket]++
			c.addLogLocked("Filter", "DEBUG", fmt.Sprintf("REJECT %s: %s", tok.Symbol, reason))
			c.mu.Unlock()
		}
	}
	diag.FilterPass = len(survivors)

	// 4. Analyst (deterministic score 70+ gate + optional LLM API advisory / veto gate)
	var approved []TokenCandidate
	bestSkipScore := 0
	for _, tok := range survivors {
		scored := c.runAnalyst(tok)
		if scored.Score >= MinAnalystScore {
			approved = append(approved, scored)
			c.mu.Lock()
			c.addLogLocked("Analyst", "INFO", fmt.Sprintf("PASS %s score=%d (%s)", scored.Symbol, scored.Score, scored.AnalystNote))
			c.mu.Unlock()
		} else {
			if scored.Score > bestSkipScore {
				bestSkipScore = scored.Score
			}
			c.mu.Lock()
			c.addLogLocked("Analyst", "DEBUG", fmt.Sprintf("SKIP %s score=%d (<%d)", scored.Symbol, scored.Score, MinAnalystScore))
			c.mu.Unlock()
		}
	}

	preGateCount := len(approved)
	approved = c.applyLLMGateContext(ctx, stopped, survivors, approved)
	diag.AnalystPass = len(approved)

	// 5. Executor (8% max equity, capped by DESK_MAX_LIVE_TRADE_USD in live mode, max 3 open positions, respects STOP)
	c.mu.RLock()
	tradedBefore := c.state.TradedTotal
	c.mu.RUnlock()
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

	// 6. Logger: compute cycle diagnostics, atomic persist + broadcast
	c.mu.Lock()
	diag.Executed = c.state.TradedTotal - tradedBefore
	if diag.Executed < 0 {
		diag.Executed = 0
	}
	switch {
	case diag.Executed > 0:
		diag.TopBlocker = fmt.Sprintf("Berhasil eksekusi %d posisi", diag.Executed)
	case stopped:
		diag.TopBlocker = "STOP darurat aktif"
	case len(c.state.OpenPositions) >= c.maxOpenPositionsLocked():
		maxOpen := c.maxOpenPositionsLocked()
		diag.TopBlocker = fmt.Sprintf("Slot penuh (%d/%d posisi terbuka) — cek posisi ghost (token 0 di wallet)", len(c.state.OpenPositions), maxOpen)
	case c.lastExecErr != "":
		diag.TopBlocker = c.lastExecErr
	case diag.AnalystPass > 0 && diag.Executed == 0:
		diag.TopBlocker = "Koin lolos sudah ada di Open Positions atau terhenti di Executor"
	case preGateCount > 0 && diag.AnalystPass == 0:
		diag.TopBlocker = "Diblokir AI Veto / Cooldown AI aktif"
	case diag.FilterPass > 0 && preGateCount == 0:
		diag.TopBlocker = fmt.Sprintf("Skor Analyst tertinggi %d (< %d)", bestSkipScore, MinAnalystScore)
	case diag.Scanned == 0:
		diag.TopBlocker = "Gagal ambil feed DexScreener (cek koneksi HP)"
	case diag.Liquid == 0:
		diag.TopBlocker = fmt.Sprintf("Semua kandidat < $%.0fk liq atau sudah pump > +%.0f%% 1h", ft.MinLiquidityUSD/1000.0, ft.MaxChange1hPct)
	case diag.SafetyOK == 0 && c.lastSafetyErr != "":
		diag.TopBlocker = "Verifikasi safety gagal: " + c.lastSafetyErr
	default:
		topBucket := ""
		topCnt := 0
		for k, v := range cycleKills {
			if v > topCnt || (v == topCnt && k < topBucket) {
				topCnt = v
				topBucket = k
			}
		}
		if topBucket != "" {
			diag.TopBlocker = fmt.Sprintf("Terhenti di Filter: %s (%d/%d koin)", topBucket, topCnt, diag.Scanned)
		}
	}
	c.state.LastCycleDiag = diag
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

func (c *Crew) dexDiscoveryFeeds() []string {
	if len(c.dexFeedURLs) > 0 {
		return c.dexFeedURLs
	}
	// Prioritize Top Boosts (higher liquidity established trending pairs) before Latest Boosts & Profiles.
	return []string{DexScreenerTopBoostsURL, DexScreenerBoostsURL, DexScreenerProfilesURL}
}

func (c *Crew) dexPairsURLPrefix() string {
	if strings.TrimSpace(c.dexPairsBaseURL) != "" {
		return c.dexPairsBaseURL
	}
	return DexScreenerPairsURL
}

func parseGeckoTerminalTrendingMints(body io.Reader, limit int) []string {
	var payload struct {
		Data []struct {
			Relationships struct {
				BaseToken struct {
					Data struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"base_token"`
			} `json:"relationships"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxDexHTTPBytes)).Decode(&payload); err != nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool, len(payload.Data))
	for _, item := range payload.Data {
		rawID := strings.TrimSpace(item.Relationships.BaseToken.Data.ID)
		mint := strings.TrimPrefix(rawID, "solana_")
		if !isValidSolanaMint(mint) || seen[mint] {
			continue
		}
		if mint == SolMint || mint == UsdcMint || mint == UsdtMint {
			continue
		}
		seen[mint] = true
		out = append(out, mint)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (c *Crew) fetchGeckoTerminalTrendingMintsContext(ctx context.Context, limit int) []string {
	if c.httpClient == nil {
		return nil
	}
	// Keep offline test mocks deterministic when custom DexScreener test feeds are injected
	// unless geckoTrendingURL is explicitly configured.
	if len(c.dexFeedURLs) > 0 && strings.TrimSpace(c.geckoTrendingURL) == "" {
		return nil
	}
	endpoint := strings.TrimSpace(c.geckoTrendingURL)
	if endpoint == "" {
		endpoint = GeckoTerminalTrendingURL
	}
	gCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(gCtx, http.MethodGet, endpoint, nil)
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
	return parseGeckoTerminalTrendingMints(resp.Body, limit)
}

// isGraduatedSolanaDex returns true for graduated Solana AMM/CLMM DEXes (PumpSwap, Raydium,
// Meteora, Orca, etc.) routable on Jupiter v6, and false for pre-migration bonding curves.
func isGraduatedSolanaDex(dexID string) bool {
	d := strings.ToLower(strings.TrimSpace(dexID))
	if d == "" {
		return true
	}
	if strings.Contains(d, "bonding") || strings.Contains(d, "moonshot") || strings.Contains(d, "boop") {
		return false
	}
	switch d {
	case "pump-fun", "pumpfun", "pump_fun", "letsbonk":
		return false
	}
	if strings.HasPrefix(d, "pumpswap") || strings.HasPrefix(d, "pump-swap") || strings.HasPrefix(d, "pump_swap") || strings.HasPrefix(d, "pump-amm") {
		return true
	}
	if strings.HasPrefix(d, "raydium") || strings.HasPrefix(d, "meteora") || strings.HasPrefix(d, "orca") || strings.HasPrefix(d, "whirlpool") || strings.HasPrefix(d, "fluxbeam") || strings.HasPrefix(d, "lifinity") {
		return true
	}
	return false
}

func parseGeckoTerminalNewPoolsMints(body io.Reader, limit int, minLiqUSD, maxAgeMin float64, now time.Time) []string {
	var payload struct {
		Data []struct {
			Attributes struct {
				ReserveInUSD  string `json:"reserve_in_usd"`
				PoolCreatedAt string `json:"pool_created_at"`
			} `json:"attributes"`
			Relationships struct {
				BaseToken struct {
					Data struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"base_token"`
				Dex struct {
					Data struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"dex"`
			} `json:"relationships"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxDexHTTPBytes)).Decode(&payload); err != nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool, len(payload.Data))
	for _, item := range payload.Data {
		if !isGraduatedSolanaDex(item.Relationships.Dex.Data.ID) {
			continue
		}
		// Pre-filter obvious dust pools using a 50% margin; exact MinLiquidityUSD is enforced later on DexScreener data.
		if minLiqUSD > 0 && strings.TrimSpace(item.Attributes.ReserveInUSD) != "" {
			if reserve, err := strconv.ParseFloat(strings.TrimSpace(item.Attributes.ReserveInUSD), 64); err == nil && isFinite(reserve) && reserve > 0 && reserve < minLiqUSD*0.5 {
				continue
			}
		}
		if maxAgeMin > 0 && strings.TrimSpace(item.Attributes.PoolCreatedAt) != "" {
			if createdAt, err := time.Parse(time.RFC3339, strings.TrimSpace(item.Attributes.PoolCreatedAt)); err == nil {
				if ageMin := now.Sub(createdAt).Minutes(); ageMin > maxAgeMin {
					continue
				}
			}
		}
		rawID := strings.TrimSpace(item.Relationships.BaseToken.Data.ID)
		mint := strings.TrimPrefix(rawID, "solana_")
		if !isValidSolanaMint(mint) || seen[mint] {
			continue
		}
		if mint == SolMint || mint == UsdcMint || mint == UsdtMint {
			continue
		}
		seen[mint] = true
		out = append(out, mint)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (c *Crew) fetchGeckoTerminalNewPoolsMintsContext(ctx context.Context, limit int) []string {
	if c.httpClient == nil {
		return nil
	}
	c.mu.RLock()
	cfg := c.cfg
	c.mu.RUnlock()
	enabled := cfg != nil && cfg.TrenchesEnabled
	if !enabled {
		return nil
	}
	endpoint := strings.TrimSpace(c.geckoNewPoolsURL)
	// Keep offline test mocks deterministic when custom DexScreener test feeds are injected
	// unless geckoNewPoolsURL is explicitly configured.
	if len(c.dexFeedURLs) > 0 && endpoint == "" {
		return nil
	}
	if endpoint == "" {
		endpoint = GeckoTerminalNewPoolsURL
	}
	ft := c.filterThresholds()
	maxAgeMin := DefaultTrenchesMaxAgeMin
	if cfg != nil && isFinite(cfg.TrenchesMaxAgeMin) && cfg.TrenchesMaxAgeMin >= MinAllowedTrenchesAgeMin {
		maxAgeMin = cfg.TrenchesMaxAgeMin
	}
	gCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(gCtx, http.MethodGet, endpoint, nil)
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
	return parseGeckoTerminalNewPoolsMints(resp.Body, limit, ft.MinLiquidityUSD, maxAgeMin, time.Now())
}

func (c *Crew) fetchDexFeedMintsContext(ctx context.Context, feedURL string, limit int) []string {
	if c.httpClient == nil {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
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
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDexHTTPBytes)).Decode(&raw); err != nil {
		return nil
	}
	var out []string
	for _, item := range raw {
		if strings.ToLower(item.ChainID) != "solana" || !isValidSolanaMint(item.TokenAddress) {
			continue
		}
		if item.TokenAddress == SolMint || item.TokenAddress == UsdcMint || item.TokenAddress == UsdtMint {
			continue
		}
		out = append(out, item.TokenAddress)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// enrichWithScoutCacheContext caches per-mint on-chain RPC + RugCheck safety results inside the
// Scout loop so rapid 8s cycles do not trigger RugCheck HTTP 429 or RPC rate limits on unchanged mints.
func (c *Crew) enrichWithScoutCacheContext(ctx context.Context, tc *TokenCandidate) (fromCache bool, err error) {
	if tc == nil {
		return false, errors.New("nil candidate")
	}
	now := time.Now()
	c.mu.RLock()
	entry, hasCache := c.safetyCache[tc.Mint]
	c.mu.RUnlock()

	if hasCache && now.Before(entry.ExpiresAt) {
		if entry.DataComplete {
			tc.MintRevoked = entry.MintRevoked
			tc.FreezeRevoked = entry.FreezeRevoked
			tc.LPSafe = entry.LPSafe
			tc.Top10Pct = entry.Top10Pct
			tc.DevPct = entry.DevPct
			tc.BundledPct = entry.BundledPct
			tc.DataComplete = true
			tc.SafetyErr = ""
			return true, nil
		}
		tc.DataComplete = false
		tc.SafetyErr = entry.ErrMsg
		if entry.ErrMsg != "" {
			return true, errors.New(entry.ErrMsg)
		}
		return true, errors.New("safety cache miss")
	}

	err = c.enrichTokenSafetyContext(ctx, tc)
	ttl := 90 * time.Second
	cacheVal := safetyCacheEntry{
		MintRevoked:   tc.MintRevoked,
		FreezeRevoked: tc.FreezeRevoked,
		LPSafe:        tc.LPSafe,
		Top10Pct:      tc.Top10Pct,
		DevPct:        tc.DevPct,
		BundledPct:    tc.BundledPct,
		DataComplete:  tc.DataComplete,
	}
	if err != nil {
		cacheVal.DataComplete = false
		cacheVal.ErrMsg = err.Error()
		lowerErr := strings.ToLower(err.Error())
		if strings.Contains(lowerErr, "unsupported token program") || strings.Contains(lowerErr, "rugged") || strings.Contains(lowerErr, "not an spl mint") {
			ttl = 120 * time.Second
		} else {
			ttl = 25 * time.Second
		}
	}
	cacheVal.ExpiresAt = time.Now().Add(ttl)

	c.mu.Lock()
	if c.safetyCache == nil {
		c.safetyCache = make(map[string]safetyCacheEntry, 32)
	}
	if len(c.safetyCache) > 200 {
		for k, v := range c.safetyCache {
			if now.After(v.ExpiresAt) {
				delete(c.safetyCache, k)
			}
		}
	}
	c.safetyCache[tc.Mint] = cacheVal
	c.mu.Unlock()
	return false, err
}

// discoverLiveCandidatesContext fetches live DexScreener candidates (buy/sell 5m & 1h, volume 5m/1h/24h,
// MCap/FDV, pair age) prioritizing explicitMints + active AI Watchlist + multi-feed DexScreener Solana discovery.
// Uses DexScreener's batch token endpoint (up to 30 mints/request) so liquid coins are always found quickly.
func (c *Crew) discoverLiveCandidatesContext(ctx context.Context, explicitMints []string, maxCount int, enrichSafety bool) []TokenCandidate {
	if maxCount <= 0 {
		maxCount = 10
	}
	nowUnix := time.Now().Unix()

	type mintSpec struct {
		mint   string
		source string
	}
	const maxDiscoveryMints = 30
	seen := make(map[string]bool, maxDiscoveryMints)
	var queue []mintSpec
	enqueue := func(mint, source string) {
		if len(queue) >= maxDiscoveryMints {
			return
		}
		m := strings.TrimSpace(mint)
		if !isValidSolanaMint(m) || seen[m] {
			return
		}
		seen[m] = true
		queue = append(queue, mintSpec{mint: m, source: source})
	}

	// 1. Explicit mints (e.g. pasted in manual AI command prompt).
	for _, m := range explicitMints {
		enqueue(m, "prompt_mint")
	}

	// 2. Active AI Watchlist mints forwarded to Scout & Analyst.
	c.mu.RLock()
	wlCopy := append([]WatchlistToken(nil), c.state.AIWatchlist...)
	openMints := make(map[string]bool, len(c.state.OpenPositions))
	for _, p := range c.state.OpenPositions {
		openMints[p.Mint] = true
	}
	c.mu.RUnlock()
	for _, w := range wlCopy {
		if w.ExpiresUnix > 0 && w.ExpiresUnix < nowUnix {
			continue
		}
		enqueue(w.Mint, "ai_watchlist")
	}

	// 3. Opt-in Graduated Trenches feed (fresh PumpSwap/Raydium/Meteora/Orca pools from GeckoTerminal new_pools).
	if ctx.Err() == nil && len(queue) < maxDiscoveryMints {
		for _, m := range c.fetchGeckoTerminalNewPoolsMintsContext(ctx, 10) {
			enqueue(m, "trenches")
		}
	}

	// 4. Organic Solana trending pools from GeckoTerminal (real liquid volume, no API key needed).
	if ctx.Err() == nil && len(queue) < maxDiscoveryMints {
		for _, m := range c.fetchGeckoTerminalTrendingMintsContext(ctx, 12) {
			enqueue(m, "geckoterminal")
		}
	}

	// 4. Multi-feed DexScreener discovery (Top Boosts first, then Latest Boosts, then Latest Profiles).
	// Cap per-feed pull so one feed never starves higher-liquidity feeds.
	feeds := c.dexDiscoveryFeeds()
	perFeedCap := 10
	if len(feeds) == 1 {
		perFeedCap = maxDiscoveryMints
	}
	for _, feedURL := range feeds {
		if ctx.Err() != nil || len(queue) >= maxDiscoveryMints {
			break
		}
		for _, m := range c.fetchDexFeedMintsContext(ctx, feedURL, perFeedCap) {
			enqueue(m, "dexscreener")
		}
	}
	if len(queue) == 0 {
		return nil
	}

	// Fetch pair metrics via 1 batch DexScreener request (with automatic per-mint fallback).
	mints := make([]string, len(queue))
	sourceByMint := make(map[string]string, len(queue))
	for i, spec := range queue {
		mints[i] = spec.mint
		sourceByMint[spec.mint] = spec.source
	}
	fetchedMap := c.fetchBatchPairDetailsContext(ctx, mints)

	var all []TokenCandidate
	nonZeroCount := 0
	for _, spec := range queue {
		if tc, ok := fetchedMap[spec.mint]; ok {
			tc.Source = sourceByMint[spec.mint]
			if tc.LiquidityUSD > 0 {
				nonZeroCount++
			}
			all = append(all, tc)
		}
	}
	if len(all) == 0 {
		return nil
	}
	// Drop $0-liquidity ghost pairs when real liquid pairs exist (always preserve prompt_mint/ai_watchlist).
	if nonZeroCount > 0 {
		filtered := make([]TokenCandidate, 0, len(all))
		for _, tc := range all {
			if tc.LiquidityUSD > 0 || tc.Source == "prompt_mint" || tc.Source == "ai_watchlist" {
				filtered = append(filtered, tc)
			}
		}
		if len(filtered) > 0 {
			all = filtered
		}
	}

	ft := c.filterThresholds()
	// Prioritize: (0) prompt_mint/ai_watchlist -> (1) liquid & non-overextended pairs -> (2) others.
	// Within each tier, sort by VolumeH1USD desc then LiquidityUSD desc.
	tierOf := func(tc TokenCandidate) int {
		if tc.Source == "prompt_mint" || tc.Source == "ai_watchlist" {
			return 0
		}
		if tc.LiquidityUSD >= ft.MinLiquidityUSD && tc.ChangeH1Pct <= ft.MaxChange1hPct {
			return 1
		}
		return 2
	}
	sort.SliceStable(all, func(i, j int) bool {
		ti, tj := tierOf(all[i]), tierOf(all[j])
		if ti != tj {
			return ti < tj
		}
		if all[i].VolumeH1USD != all[j].VolumeH1USD {
			return all[i].VolumeH1USD > all[j].VolumeH1USD
		}
		return all[i].LiquidityUSD > all[j].LiquidityUSD
	})

	if len(all) > maxCount {
		all = all[:maxCount]
	}

	if enrichSafety {
		liveChecksThisCycle := 0
		const maxFreshSafetyChecksPerCycle = 5
		firstErr := ""
		for i := range all {
			if ctx.Err() != nil {
				break
			}
			tc := &all[i]
			if openMints[tc.Mint] {
				continue
			}
			eligible := tc.Source == "ai_watchlist" || (tc.LiquidityUSD >= ft.MinLiquidityUSD && tc.ChangeH1Pct <= ft.MaxChange1hPct)
			if !eligible {
				continue
			}
			// Check cache before enforcing fresh-call rate limit.
			c.mu.RLock()
			ce, cached := c.safetyCache[tc.Mint]
			isCached := cached && time.Now().Before(ce.ExpiresAt)
			c.mu.RUnlock()
			if !isCached && liveChecksThisCycle >= maxFreshSafetyChecksPerCycle {
				continue
			}
			if !isCached && liveChecksThisCycle > 0 {
				select {
				case <-ctx.Done():
					return all
				case <-time.After(120 * time.Millisecond):
				}
			}
			fromCache, err := c.enrichWithScoutCacheContext(ctx, tc)
			if !fromCache {
				liveChecksThisCycle++
			}
			if err != nil {
				if firstErr == "" {
					firstErr = fmt.Sprintf("%s: %s", tc.Symbol, err.Error())
				}
				if !fromCache {
					c.mu.Lock()
					c.addLogLocked("Scout", "WARN", fmt.Sprintf("Safety check %s gagal: %s", tc.Symbol, err.Error()))
					c.mu.Unlock()
				}
			}
		}
		if firstErr != "" {
			c.mu.Lock()
			c.lastSafetyErr = firstErr
			c.mu.Unlock()
		}
	}
	return all
}

func (c *Crew) fetchDexScreenerLiveContext(ctx context.Context) []TokenCandidate {
	return c.discoverLiveCandidatesContext(ctx, nil, 10, true)
}

type dexPairsPayload struct {
	Pairs []struct {
		ChainID       string `json:"chainId"`
		DexID         string `json:"dexId"`
		PairCreatedAt int64  `json:"pairCreatedAt"`
		BaseToken     struct {
			Address string `json:"address"`
			Symbol  string `json:"symbol"`
			Name    string `json:"name"`
		} `json:"baseToken"`
		PriceUSD  string  `json:"priceUsd"`
		MarketCap float64 `json:"marketCap"`
		FDV       float64 `json:"fdv"`
		Liquidity struct {
			USD float64 `json:"usd"`
		} `json:"liquidity"`
		Volume struct {
			M5  float64 `json:"m5"`
			H1  float64 `json:"h1"`
			H24 float64 `json:"h24"`
		} `json:"volume"`
		PriceChange struct {
			M5 float64 `json:"m5"`
			H1 float64 `json:"h1"`
		} `json:"priceChange"`
		Txns struct {
			M5 struct {
				Buys  int `json:"buys"`
				Sells int `json:"sells"`
			} `json:"m5"`
			H1 struct {
				Buys  int `json:"buys"`
				Sells int `json:"sells"`
			} `json:"h1"`
		} `json:"txns"`
	} `json:"pairs"`
}

func parseBestCandidatesByMint(payload dexPairsPayload, allowed map[string]bool) map[string]TokenCandidate {
	bestLiqByMint := make(map[string]float64, len(payload.Pairs))
	out := make(map[string]TokenCandidate, len(payload.Pairs))
	nowMs := time.Now().UnixMilli()

	for _, p := range payload.Pairs {
		if p.ChainID != "" && !strings.EqualFold(p.ChainID, "solana") {
			continue
		}
		mint := strings.TrimSpace(p.BaseToken.Address)
		if mint == "" {
			continue
		}
		if len(allowed) > 0 && !allowed[mint] {
			continue
		}
		price, err := strconv.ParseFloat(strings.TrimSpace(p.PriceUSD), 64)
		if err != nil || !isFinite(price) || price <= 0 {
			continue
		}
		liq := p.Liquidity.USD
		if !isFinite(liq) || liq < 0 {
			liq = 0
		}
		if prevLiq, exists := bestLiqByMint[mint]; exists && liq <= prevLiq {
			continue
		}
		bestLiqByMint[mint] = liq

		mcap := p.MarketCap
		if !isFinite(mcap) || mcap <= 0 {
			mcap = p.FDV
		}
		if !isFinite(mcap) || mcap < 0 {
			mcap = 0
		}
		fdv := p.FDV
		if !isFinite(fdv) || fdv < 0 {
			fdv = 0
		}
		volM5 := p.Volume.M5
		if !isFinite(volM5) || volM5 < 0 {
			volM5 = 0
		}
		volH24 := p.Volume.H24
		if !isFinite(volH24) || volH24 < 0 {
			volH24 = 0
		}
		chgM5 := p.PriceChange.M5
		if !isFinite(chgM5) {
			chgM5 = 0
		}
		pairAgeMin := 0.0
		if p.PairCreatedAt > 0 {
			ageMs := nowMs - p.PairCreatedAt
			if ageMs > 0 {
				pairAgeMin = round2(float64(ageMs) / 60000.0)
			}
		}
		out[mint] = TokenCandidate{
			Mint:         mint,
			Symbol:       p.BaseToken.Symbol,
			Name:         p.BaseToken.Name,
			DEX:          p.DexID,
			PriceUSD:     price,
			LiquidityUSD: liq,
			VolumeM5USD:  round2(volM5),
			VolumeH1USD:  p.Volume.H1,
			VolumeH24USD: round2(volH24),
			ChangeM5Pct:  round2(chgM5),
			ChangeH1Pct:  p.PriceChange.H1,
			BuysM5:       p.Txns.M5.Buys,
			SellsM5:      p.Txns.M5.Sells,
			BuysH1:       p.Txns.H1.Buys,
			SellsH1:      p.Txns.H1.Sells,
			MarketCapUSD: round2(mcap),
			FDVUSD:       round2(fdv),
			PairAgeMin:   pairAgeMin,
			// DataComplete stays false until BOTH on-chain RPC mint check AND RugCheck report succeed.
			DataComplete: false,
		}
	}
	return out
}

func (c *Crew) fetchBatchPairDetailsContext(ctx context.Context, mints []string) map[string]TokenCandidate {
	out := make(map[string]TokenCandidate, len(mints))
	if c.httpClient == nil || len(mints) == 0 {
		return out
	}
	var valid []string
	allowed := make(map[string]bool, len(mints))
	for _, m := range mints {
		if isValidSolanaMint(m) && !allowed[m] {
			allowed[m] = true
			valid = append(valid, m)
		}
	}
	if len(valid) == 0 {
		return out
	}

	// DexScreener /latest/dex/tokens/{m1,m2,...,m30} accepts up to 30 comma-separated addresses.
	const batchLimit = 30
	for start := 0; start < len(valid); start += batchLimit {
		if ctx.Err() != nil {
			break
		}
		end := start + batchLimit
		if end > len(valid) {
			end = len(valid)
		}
		chunk := valid[start:end]
		batchOK := false
		if len(chunk) > 1 {
			escaped := make([]string, len(chunk))
			for i, m := range chunk {
				escaped[i] = url.PathEscape(m)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.dexPairsURLPrefix()+strings.Join(escaped, ","), nil)
			if err == nil {
				setStandardJSONHeaders(req)
				resp, doErr := c.httpClient.Do(req)
				if doErr == nil {
					if resp.StatusCode == http.StatusOK {
						var payload dexPairsPayload
						if json.NewDecoder(io.LimitReader(resp.Body, 4*maxDexHTTPBytes)).Decode(&payload) == nil && len(payload.Pairs) > 0 {
							parsed := parseBestCandidatesByMint(payload, allowed)
							for k, v := range parsed {
								out[k] = v
							}
							batchOK = true
						}
					}
					resp.Body.Close()
				}
			}
		}
		// Fallback to per-mint lookup if single item or batch endpoint unsupported (e.g. unit test mocks).
		if !batchOK {
			for _, m := range chunk {
				if ctx.Err() != nil {
					break
				}
				if tc, ok := c.fetchPairDetailsContext(ctx, m); ok {
					out[m] = tc
				}
			}
		}
	}
	return out
}

func (c *Crew) fetchPairDetailsContext(ctx context.Context, mint string) (TokenCandidate, bool) {
	if !isValidSolanaMint(mint) || c.httpClient == nil {
		return TokenCandidate{}, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.dexPairsURLPrefix()+url.PathEscape(mint), nil)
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
	var payload dexPairsPayload
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDexHTTPBytes)).Decode(&payload); err != nil || len(payload.Pairs) == 0 {
		return TokenCandidate{}, false
	}
	// Match by exact mint if present, otherwise pick highest-liquidity Solana pair for this single-mint query.
	parsed := parseBestCandidatesByMint(payload, map[string]bool{mint: true})
	if tc, ok := parsed[mint]; ok {
		return tc, true
	}
	anyParsed := parseBestCandidatesByMint(payload, nil)
	bestLiq := -1.0
	var best TokenCandidate
	found := false
	for _, tc := range anyParsed {
		if tc.LiquidityUSD > bestLiq {
			bestLiq = tc.LiquidityUSD
			tc.Mint = mint
			best = tc
			found = true
		}
	}
	return best, found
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
			VolumeM5USD:   round2(1800 + c.rng.Float64()*18000),
			VolumeH1USD:   round2(15000 + c.rng.Float64()*200000),
			ChangeM5Pct:   round2(-4 + c.rng.Float64()*18),
			ChangeH1Pct:   round2(-10 + c.rng.Float64()*110),
			BuysM5:        12 + c.rng.Intn(45),
			SellsM5:       8 + c.rng.Intn(30),
			BuysH1:        80 + c.rng.Intn(280),
			SellsH1:       60 + c.rng.Intn(220),
			MarketCapUSD:  round2(150000 + c.rng.Float64()*2500000),
			PairAgeMin:    round2(20 + c.rng.Float64()*600),
			Source:        "demo",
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
			tc.VolumeM5USD = round2(6000 + c.rng.Float64()*22000)
			tc.ChangeM5Pct = round2(2 + c.rng.Float64()*12)
			tc.ChangeH1Pct = round2(8 + c.rng.Float64()*45)
			tc.BuysM5 = 28 + c.rng.Intn(40)
			tc.SellsM5 = 8 + c.rng.Intn(16)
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
	return runFilterWithThresholds(t, defaultFilterThresholds())
}

func runFilterWithThresholds(t TokenCandidate, ft filterThresholds) (bool, string) {
	if !isFinite(ft.MinLiquidityUSD) || ft.MinLiquidityUSD < MinAllowedLiquidityUSD {
		ft.MinLiquidityUSD = DefaultMinLiquidityUSD
	}
	if !isFinite(ft.MaxTop10Pct) || ft.MaxTop10Pct < MinAllowedTop10Pct {
		ft.MaxTop10Pct = DefaultMaxTop10Pct
	}
	if !isFinite(ft.MaxChange1hPct) || ft.MaxChange1hPct < MinAllowedChange1hPct {
		ft.MaxChange1hPct = DefaultMaxChange1hPct
	}
	if t.Mint == "" || t.Symbol == "" ||
		!isFinite(t.PriceUSD) || t.PriceUSD <= 0 ||
		!isFinite(t.LiquidityUSD) || t.LiquidityUSD < 0 ||
		!isFinite(t.VolumeH1USD) || t.VolumeH1USD < 0 ||
		!isFinite(t.ChangeH1Pct) {
		return false, "rule #8: incomplete/missing data (fail-closed)"
	}
	// Check DexScreener-only bounds first so low-liquidity / already-pumped tokens report accurate reasons
	// instead of falsely inflating "missing data" when Scout skips RPC+RugCheck on ineligible pairs.
	if t.LiquidityUSD < ft.MinLiquidityUSD {
		return false, fmt.Sprintf("rule #1: liq $%.0f < $%.0fk", t.LiquidityUSD, ft.MinLiquidityUSD/1000.0)
	}
	if t.ChangeH1Pct > ft.MaxChange1hPct {
		return false, fmt.Sprintf("rule #7: already +%.1f%% in 1h (>%.0f%%)", t.ChangeH1Pct, ft.MaxChange1hPct)
	}
	if !t.DataComplete ||
		!isFinite(t.Top10Pct) || t.Top10Pct < 0 ||
		!isFinite(t.DevPct) || t.DevPct < 0 ||
		!isFinite(t.BundledPct) || t.BundledPct < 0 {
		if detail := strings.TrimSpace(t.SafetyErr); detail != "" {
			return false, fmt.Sprintf("rule #8: missing data (%s)", detail)
		}
		return false, "rule #8: incomplete/missing data (fail-closed)"
	}
	if !t.MintRevoked || !t.FreezeRevoked {
		return false, "rule #2: mint/freeze authority not revoked"
	}
	if !t.LPSafe {
		return false, "rule #3: LP not burned/locked"
	}
	if t.Top10Pct > ft.MaxTop10Pct {
		return false, fmt.Sprintf("rule #4: top10 %.1f%% > %.0f%%", t.Top10Pct, ft.MaxTop10Pct)
	}
	if t.DevPct > 3.0 {
		return false, fmt.Sprintf("rule #5: dev %.1f%% > 3%%", t.DevPct)
	}
	if t.BundledPct > 10.0 {
		return false, fmt.Sprintf("rule #6: bundled %.1f%% > 10%%", t.BundledPct)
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
	} else if t.LiquidityUSD >= 40000 {
		score += 4
	} else if t.LiquidityUSD >= 15000 {
		score += 2
	}
	if t.VolumeH1USD >= 60000 {
		score += 12
	} else if t.VolumeH1USD >= 25000 {
		score += 6
	} else if t.VolumeH1USD >= 15000 {
		score += 3
	}
	if t.ChangeH1Pct >= 5 && t.ChangeH1Pct <= 45 {
		score += 10
	} else if t.ChangeH1Pct >= 0 && t.ChangeH1Pct < 5 {
		score += 5
	}
	if t.Top10Pct <= 18 && t.DevPct <= 2.0 {
		score += 8
	} else if t.Top10Pct <= 22 && t.DevPct <= 2.5 {
		score += 4
	}
	if t.BuysM5 > 0 || t.SellsM5 > 0 {
		if t.BuysM5 > t.SellsM5 && t.VolumeM5USD >= 3000 {
			score += 4
		} else if t.SellsM5 >= 10 && t.SellsM5 > t.BuysM5*2 {
			score -= 4
		}
	}
	if score > 99 {
		score = 99
	}
	if score < 0 {
		score = 0
	}
	t.Score = score
	note := fmt.Sprintf("liq=$%.0fk vol1h=$%.0fk chg1h=%+.1f%%", t.LiquidityUSD/1000, t.VolumeH1USD/1000, t.ChangeH1Pct)
	if t.VolumeM5USD > 0 || t.BuysM5 > 0 || t.SellsM5 > 0 {
		note += fmt.Sprintf(" vol5m=$%.1fk b/s5m=%d/%d", t.VolumeM5USD/1000, t.BuysM5, t.SellsM5)
	}
	if t.MarketCapUSD > 0 {
		note += fmt.Sprintf(" mcap=$%.0fk", t.MarketCapUSD/1000)
	}
	t.AnalystNote = note
	return t
}

// --- Agent 4: Executor ---

// positionSizeUSD returns the notional size of one new position. A fixed USD amount
// (DESK_FIXED_TRADE_USD, default $2) keeps the cost per trade predictable instead of scaling with
// equity; setting DESK_FIXED_TRADE_USD=0 restores the legacy percentage sizing (MaxSizePct).
func positionSizeUSD(cfg *Config, baseEquity float64) float64 {
	if cfg != nil && isFinite(cfg.FixedTradeUSD) && cfg.FixedTradeUSD > 0 {
		return round2(cfg.FixedTradeUSD)
	}
	if !isFinite(baseEquity) || baseEquity <= 0 {
		return 0
	}
	return round2(baseEquity * MaxSizePct)
}

func (c *Crew) runExecutor(ctx context.Context, t TokenCandidate) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.state.Stopped || c.isStopFilePresent() {
		return
	}
	if len(c.state.OpenPositions) >= c.maxOpenPositionsLocked() {
		return
	}
	for _, p := range c.state.OpenPositions {
		if strings.EqualFold(p.Symbol, t.Symbol) || p.Mint == t.Mint {
			return
		}
	}

	execMode := c.cfg.ExecutionMode
	sizeUSD := positionSizeUSD(c.cfg, c.state.EquityUSD)
	// Paper/demo positions cannot exceed the simulated equity; live sizes are clamped later by
	// the spendable SOL balance and DESK_MAX_LIVE_TRADE_USD.
	if c.state.EquityUSD > 0 && sizeUSD > c.state.EquityUSD {
		sizeUSD = round2(c.state.EquityUSD)
	}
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
			c.lastExecErr = "Live terkunci: " + reason
			c.addLogLocked("Executor", "WARN", "Live execution belum aktif: "+reason)
			return
		}
		if !c.state.WalletSynced {
			c.mu.Unlock()
			c.syncWalletBalanceContext(ctx)
			c.mu.Lock()
			if ctx.Err() != nil || c.state.Stopped || c.isStopFilePresent() || len(c.state.OpenPositions) >= c.maxOpenPositionsLocked() {
				return
			}
			for _, p := range c.state.OpenPositions {
				if strings.EqualFold(p.Symbol, t.Symbol) || p.Mint == t.Mint {
					return
				}
			}
		}
		if !c.state.WalletSynced || !isFinite(c.state.WalletBalanceUSD) {
			c.lastExecErr = "Saldo SOL belum tersinkron: " + c.state.WalletBalanceErr
			c.addLogLocked("Executor", "WARN", fmt.Sprintf("LIVE BUY %s dilewati: saldo wallet on-chain belum tersinkron (%s)", t.Symbol, c.state.WalletBalanceErr))
			return
		}
		liveBase := c.state.LiveEquityUSD
		if !isFinite(liveBase) || liveBase <= 0 {
			liveBase = c.state.WalletBalanceUSD
		}
		requestedUSD := positionSizeUSD(c.cfg, liveBase)
		sizeUSD = requestedUSD
		spendableSOL := c.state.WalletSolBalance - c.cfg.MinSolForGas
		if spendableSOL <= 0.0001 {
			c.lastExecErr = fmt.Sprintf("Saldo %.6f SOL <= cadangan gas %.4f SOL", c.state.WalletSolBalance, c.cfg.MinSolForGas)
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
		if sizeUSD < requestedUSD {
			c.addLogLocked("Executor", "INFO", fmt.Sprintf("Size %s disesuaikan $%.2f → $%.2f (saldo spendable / cap live)", t.Symbol, requestedUSD, sizeUSD))
		}
		if !isFinite(sizeUSD) || sizeUSD < 0.05 {
			c.lastExecErr = fmt.Sprintf("Ukuran posisi $%.2f < $0.05", sizeUSD)
			c.addLogLocked("Executor", "WARN", fmt.Sprintf("LIVE BUY %s dilewati: ukuran posisi $%.2f terlalu kecil", t.Symbol, sizeUSD))
			return
		}
		wallet := c.wallet
		c.mu.Unlock()
		res := wallet.ExecuteBuyContext(ctx, t.Mint, sizeUSD, true)
		c.mu.Lock()
		if !res.Confirmed {
			if res.ConfirmTimedOut && res.Signature != "" {
				c.lastExecErr = fmt.Sprintf("Konfirmasi tx timeout (%s)", t.Symbol)
				c.addLogLocked("Wallet", "WARN", fmt.Sprintf("LIVE BUY %s tx=%s konfirmasi timeout — cek wallet sebelum retry", t.Symbol, res.Signature))
			} else {
				c.lastExecErr = fmt.Sprintf("LIVE BUY %s gagal: %s", t.Symbol, truncate(res.Error, 160))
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
		if ctx.Err() != nil || c.state.Stopped || c.isStopFilePresent() || len(c.state.OpenPositions) >= c.maxOpenPositionsLocked() {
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
		PriceSource:    "entry",
		LastPriceUnix:  time.Now().Unix(),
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
	// Jupiter's aggregated price tracks the on-chain curve closely; DexScreener caches per-pair
	// prices for minutes and made the dashboard lag behind Phantom.
	if px, ok := c.fetchJupiterPricesContext(ctx, []string{mint})[mint]; ok {
		return px, true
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

// ghostPositionsContext returns the IDs of live positions whose SPL balance is already zero
// on-chain, i.e. the token was sold outside the bot (manual Phantom sell, another terminal,
// or a transfer to a different wallet). Such positions can never be closed by a Jupiter sell
// ("saldo token 0"), so they would otherwise occupy a MaxOpenPositions slot forever.
//
// The probe is throttled by DESK_GHOST_RECONCILE_SEC, skips positions younger than
// ghostReconcileGrace, and fails open on RPC errors: a position is only reported when the
// node explicitly answers zero.
func (c *Crew) ghostPositionsContext(ctx context.Context) map[string]uint64 {
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.RLock()
	wallet := c.wallet
	cfg := c.cfg
	if wallet == nil || cfg == nil {
		c.mu.RUnlock()
		return nil
	}
	interval := time.Duration(cfg.GhostReconcileSec) * time.Second
	if interval <= 0 {
		c.mu.RUnlock()
		return nil
	}
	now := time.Now()
	if !c.lastGhostCheck.IsZero() && now.Sub(c.lastGhostCheck) < interval {
		c.mu.RUnlock()
		return nil
	}
	pub := wallet.PublicKey()
	if pub == "" {
		c.mu.RUnlock()
		return nil
	}

	type ghostCandidate struct {
		id   string
		mint string
	}
	cands := make([]ghostCandidate, 0, len(c.state.OpenPositions))
	for _, p := range c.state.OpenPositions {
		if p.Paper || p.RemainingFrac <= 0 {
			continue
		}
		if p.ID == "" || !isValidSolanaMint(p.Mint) {
			continue
		}
		if p.OpenedUnix > 0 && now.Unix()-p.OpenedUnix < int64(ghostReconcileGrace/time.Second) {
			continue
		}
		cands = append(cands, ghostCandidate{id: p.ID, mint: p.Mint})
	}
	prevStreak := make(map[string]int, len(cands))
	for _, cand := range cands {
		prevStreak[cand.id] = c.ghostStreak[cand.id]
	}
	c.mu.RUnlock()

	// Record the attempt before any network I/O so a slow or hanging RPC cannot make the
	// reconcile pass run on every single cycle.
	c.mu.Lock()
	if c.wallet != wallet {
		c.mu.Unlock()
		return nil
	}
	c.lastGhostCheck = now
	c.mu.Unlock()

	if len(cands) == 0 {
		return nil
	}

	next := make(map[string]int, len(cands))
	ghosts := make(map[string]uint64, len(cands))
	for _, cand := range cands {
		if ctx.Err() != nil {
			break
		}
		rpcCtx, cancel := context.WithTimeout(ctx, ghostReconcileRPCTimeout)
		raw, err := wallet.GetTokenBalanceRawContext(rpcCtx, pub, cand.mint)
		cancel()
		if err != nil {
			// Fail open: an unverifiable read keeps the previous streak and never releases.
			next[cand.id] = prevStreak[cand.id]
			continue
		}
		if raw > 0 {
			next[cand.id] = 0
			continue
		}
		streak := prevStreak[cand.id] + 1
		next[cand.id] = streak
		if streak >= ghostZeroConfirmations {
			ghosts[cand.id] = 0
		}
	}

	// The wallet may have been replaced by a settings reload while probing; in that case the
	// readings belong to the old client and must not be applied.
	c.mu.Lock()
	walletChanged := c.wallet != wallet
	if !walletChanged {
		c.ghostStreak = next
	}
	c.mu.Unlock()
	if walletChanged {
		return nil
	}
	if len(ghosts) == 0 {
		return nil
	}
	return ghosts
}

// releaseGhostPositionLocked moves a position whose token balance is already zero into the
// closed-trade ledger so its slot is freed. Expected to run with c.mu held.
func (c *Crew) releaseGhostPositionLocked(pos Position, pnlPct float64, source string) ClosedTrade {
	if !isFinite(pos.CurrentPrice) || pos.CurrentPrice <= 0 {
		pnlPct = 0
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
		Reason:     externalCloseReason,
		ClosedAt:   nowISO(),
		Paper:      false,
	}
	c.state.ClosedTrades = append([]ClosedTrade{trade}, c.state.ClosedTrades...)
	if len(c.state.ClosedTrades) > 50 {
		c.state.ClosedTrades = c.state.ClosedTrades[:50]
	}
	c.addLogLocked("Risk", "WARN", fmt.Sprintf(
		"%s %s: saldo token on-chain 0 (dijual di luar bot) — slot dibebaskan, PnL estimasi %+.1f%% ($%+.2f)",
		source, pos.Symbol, pnlPct, realized))
	return trade
}

// exitTuning groups the take-profit ladder and continuous trailing parameters, falling back to
// defaults whenever a Config field is missing/invalid (e.g. hand-built test configs).
type exitTuning struct {
	stopPct     float64
	tp1Pct      float64
	tp1Frac     float64
	tp2Pct      float64
	armPct      float64
	givebackPct float64
}

func (c *Crew) exitTuningLocked() exitTuning {
	t := exitTuning{
		stopPct:     StopPct,
		tp1Pct:      DefaultTakeProfitPct,
		tp1Frac:     DefaultTakeProfitFrac,
		tp2Pct:      DefaultTakeProfit2Pct,
		armPct:      DefaultTrailArmPct,
		givebackPct: DefaultTrailGivebackPct,
	}
	cfg := c.cfg
	if cfg == nil {
		return t
	}
	if isFinite(cfg.StopLossPct) && cfg.StopLossPct < 0 && cfg.StopLossPct >= MinStopLossPct {
		t.stopPct = cfg.StopLossPct
	}
	if isFinite(cfg.TakeProfitPct) && cfg.TakeProfitPct >= MinTakeProfitPct && cfg.TakeProfitPct <= MaxTakeProfitPct {
		t.tp1Pct = cfg.TakeProfitPct
	}
	if isFinite(cfg.TakeProfitFrac) && cfg.TakeProfitFrac >= MinTakeProfitFrac && cfg.TakeProfitFrac <= MaxTakeProfitFrac {
		t.tp1Frac = cfg.TakeProfitFrac
	}
	switch {
	case isFinite(cfg.TakeProfit2Pct) && cfg.TakeProfit2Pct > t.tp1Pct && cfg.TakeProfit2Pct <= MaxTakeProfitPct:
		t.tp2Pct = cfg.TakeProfit2Pct
	case DefaultTakeProfit2Pct > t.tp1Pct:
		t.tp2Pct = DefaultTakeProfit2Pct
	default:
		t.tp2Pct = t.tp1Pct * 2
	}
	if isFinite(cfg.TrailArmPct) && cfg.TrailArmPct >= MinTrailArmPct && cfg.TrailArmPct <= MaxTrailArmPct {
		t.armPct = cfg.TrailArmPct
	}
	if isFinite(cfg.TrailGivebackPct) && cfg.TrailGivebackPct >= MinTrailGivebackPct && cfg.TrailGivebackPct <= MaxTrailGivebackPct {
		t.givebackPct = cfg.TrailGivebackPct
	}
	if t.givebackPct > t.armPct {
		t.givebackPct = t.armPct
	}
	return t
}

// stopFloor returns the trailing stop floor for a peak gain. Once the position has reached armPct
// the floor follows the peak with a fixed giveback distance (peak - giveback), locks in at least
// BreakevenLockPct after BreakevenLockArmPct, and never moves down (monotonic ratchet).
func (t exitTuning) stopFloor(peakPct, prevFloor float64) float64 {
	floor := t.stopPct
	if !isFinite(floor) || floor >= 0 || floor < MinStopLossPct {
		floor = StopPct
	}
	if isFinite(peakPct) && peakPct >= t.armPct {
		floor = peakPct - t.givebackPct
		if peakPct >= BreakevenLockArmPct && floor < BreakevenLockPct {
			floor = BreakevenLockPct
		}
	}
	if isFinite(prevFloor) && prevFloor > floor {
		floor = prevFloor
	}
	if isFinite(peakPct) && floor > peakPct {
		floor = peakPct
	}
	return round2(floor)
}

// warnStalePriceLocked reports a stale mark at most once a minute per position so a flaky feed
// cannot flood the log while still making the problem visible.
func (c *Crew) warnStalePriceLocked(pos Position, ageSec int64) {
	if c.stalePriceWarn == nil {
		c.stalePriceWarn = map[string]time.Time{}
	}
	now := time.Now()
	if last, ok := c.stalePriceWarn[pos.ID]; ok && now.Sub(last) < 60*time.Second {
		return
	}
	c.stalePriceWarn[pos.ID] = now
	detail := "belum pernah dapat harga"
	if ageSec >= 0 {
		detail = fmt.Sprintf("%ds lalu", ageSec)
	}
	c.addLogLocked("Risk", "WARN", fmt.Sprintf(
		"HARGA BASI %s (mark %s, sumber %q) — PnL/stop memakai harga terakhir; cek koneksi RPC/feed",
		pos.Symbol, detail, pos.PriceSource))
}

func (c *Crew) runRiskPass(ctx context.Context, mode string) {
	// Phase A: Fetch fresh mark prices (Jupiter, DexScreener fallback) outside the lock so SSE/HTTP
	// never blocks. Stale per-pair caches were the reason the dashboard lagged behind Phantom.
	c.mu.RLock()
	mints := make([]string, 0, len(c.state.OpenPositions))
	for _, p := range c.state.OpenPositions {
		if mode == "live" || !p.Paper {
			mints = append(mints, p.Mint)
		}
	}
	c.mu.RUnlock()

	marks := c.refreshMarkPricesContext(ctx, mints)

	// Phase A2: Detect positions already sold outside the bot (token balance 0 on-chain).
	ghostIDs := c.ghostPositionsContext(ctx)

	// Phase B: Evaluate stops, take-half, and exits under lock; defer live on-chain sells outside lock.
	var liveActions []pendingLiveAction

	c.mu.Lock()
	if len(c.state.OpenPositions) == 0 {
		c.mu.Unlock()
		return
	}

	tuning := c.exitTuningLocked()
	var remaining []Position
	nowUnix := time.Now().Unix()
	ghostsClosed := 0
	ghostMints := make([]string, 0, 2)

	for _, pos := range c.state.OpenPositions {
		if !isFinite(pos.EntryPrice) || pos.EntryPrice <= 0 {
			remaining = append(remaining, pos)
			continue
		}
		if mark, ok := marks[pos.Mint]; ok && mark.Price > 0 {
			pos.CurrentPrice = mark.Price
			pos.PriceSource = mark.Source
			pos.LastPriceUnix = mark.At
		} else if mode == "demo" && pos.Paper {
			delta := (c.rng.Float64() - 0.46) * 0.14
			pos.CurrentPrice = round6(math.Max(0.000001, pos.CurrentPrice*(1.0+delta)))
			pos.PriceSource = "demo"
			pos.LastPriceUnix = nowUnix
		}
		// A stale mark can silently hide a stop: surface it instead of pretending the PnL is live.
		priceAge := int64(-1)
		if pos.LastPriceUnix > 0 {
			priceAge = nowUnix - pos.LastPriceUnix
		}
		staleLimit := int64(stalePriceLimitSec(c.cfg))
		pos.PriceStale = priceAge < 0 || priceAge > staleLimit
		if pos.PriceStale {
			c.warnStalePriceLocked(pos, priceAge)
		}
		if pos.CurrentPrice > pos.PeakPrice {
			pos.PeakPrice = pos.CurrentPrice
		}

		pnlPct := ((pos.CurrentPrice - pos.EntryPrice) / pos.EntryPrice) * 100.0
		peakPct := ((pos.PeakPrice - pos.EntryPrice) / pos.EntryPrice) * 100.0
		pos.PnLPct = round2(pnlPct)
		pos.PnLUSD = round2(pos.SizeUSD * pos.RemainingFrac * (pnlPct / 100.0))

		// External close: the wallet no longer holds this token, so a Jupiter sell would fail
		// forever with "saldo token 0". Release the slot and record an estimated result.
		if _, isGhost := ghostIDs[pos.ID]; isGhost {
			c.releaseGhostPositionLocked(pos, pnlPct, "EXTERNAL CLOSE")
			ghostsClosed++
			ghostMints = append(ghostMints, pos.Mint)
			continue
		}

		// Continuous trailing floor: ratchets up with the peak and never moves down.
		floor := tuning.stopFloor(peakPct, pos.StopFloorPct)
		pos.StopFloorPct = floor
		wasTookHalf := pos.TookHalf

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
		} else if wasTookHalf && pnlPct >= tuning.tp2Pct && pos.RemainingFrac > 0.001 {
			exitReason = fmt.Sprintf("take_profit_2 (+%.1f%%)", pnlPct)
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
			} else if !wasTookHalf && pnlPct >= tuning.tp1Pct {
				liveActions = append(liveActions, pendingLiveAction{
					posID:        pos.ID,
					mint:         pos.Mint,
					symbol:       pos.Symbol,
					frac:         tuning.tp1Frac,
					isExit:       false,
					reason:       "take_profit_1",
					pnlPct:       pnlPct,
					currentPrice: pos.CurrentPrice,
				})
			}
			remaining = append(remaining, pos)
			continue
		}

		// Paper take-profit 1 (partial), same ladder as live execution.
		if exitReason == "" && !wasTookHalf && pnlPct >= tuning.tp1Pct {
			soldFrac := tuning.tp1Frac
			partPnL := round2(pos.SizeUSD * pos.RemainingFrac * soldFrac * (pnlPct / 100.0))
			c.state.RealizedPnLUSD = round2(c.state.RealizedPnLUSD + partPnL)
			pos.RemainingFrac = round2(pos.RemainingFrac * (1 - soldFrac))
			pos.TookHalf = true
			pos.PnLUSD = round2(pos.SizeUSD * pos.RemainingFrac * (pnlPct / 100.0))
			c.addLogLocked("Risk", "INFO", fmt.Sprintf("TAKE-PROFIT 1 %s sold %.0f%% at +%.1f%% (+$%.2f)", pos.Symbol, soldFrac*100, pnlPct, partPnL))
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
	if ghostsClosed > 0 {
		c.state.UpdatedAt = nowISO()
		c.recalcEquityLocked()
		c.persistStateLocked()
	}
	c.mu.Unlock()

	// Ghost positions were sold outside the bot: close their leftover zero-balance ATAs so the
	// rent is not stranded on the wallet.
	for _, mint := range ghostMints {
		if ctx.Err() != nil {
			break
		}
		c.autoCloseTokenAccountsForMint(ctx, mint)
	}

	// Phase C: Execute queued live on-chain Take-Half / Exit sells without holding c.mu.
	closedMints := make([]string, 0, len(liveActions))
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
			soldFrac := act.frac
			if !isFinite(soldFrac) || soldFrac <= 0 || soldFrac > 1 {
				soldFrac = 0.5
			}
			partPnL := round2(pos.SizeUSD * pos.RemainingFrac * soldFrac * (act.pnlPct / 100.0))
			c.state.RealizedPnLUSD = round2(c.state.RealizedPnLUSD + partPnL)
			pos.RemainingFrac = round2(pos.RemainingFrac * (1 - soldFrac))
			pos.TookHalf = true
			pos.TokenRawAmount = res.RemainingRaw
			pos.PnLUSD = round2(pos.SizeUSD * pos.RemainingFrac * (act.pnlPct / 100.0))
			c.state.OpenPositions[idx] = pos
			c.addLogLocked("Risk", "INFO", fmt.Sprintf("LIVE TAKE-PROFIT 1 OK %s tx=%s sold %.0f%% at +%.1f%% (+$%.2f)", pos.Symbol, res.Signature, soldFrac*100, act.pnlPct, partPnL))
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
			if act.frac >= 0.999 {
				closedMints = append(closedMints, pos.Mint)
			}
		}
		c.persistStateLocked()
		c.mu.Unlock()
	}

	// Position fully sold: close the now-empty ATA and recover its rent.
	for _, mint := range closedMints {
		if ctx.Err() != nil {
			break
		}
		c.autoCloseTokenAccountsForMint(ctx, mint)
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
