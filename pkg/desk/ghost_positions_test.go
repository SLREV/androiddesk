package desk

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	ghostTestMintGhost  = "7Y2CVbnqZRvR5RUvEJ9RQ73fZEfv7ybNcysytAepump"
	ghostTestMintFunded = "569Mcff7sfW4C1JryZN67YUYjNfE6zMhX1Sx4co8pump"
)

// ghostRPCServer is a minimal Solana JSON-RPC stub that only answers
// getTokenAccountsByOwner with a per-mint balance.
type ghostRPCServer struct {
	mu       sync.Mutex
	balances map[string]uint64
	fail     bool
	calls    int
}

func (g *ghostRPCServer) set(mint string, bal uint64) {
	g.mu.Lock()
	if g.balances == nil {
		g.balances = map[string]uint64{}
	}
	g.balances[mint] = bal
	g.mu.Unlock()
}

func (g *ghostRPCServer) setFail(fail bool) {
	g.mu.Lock()
	g.fail = fail
	g.mu.Unlock()
}

func (g *ghostRPCServer) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

func newGhostRPCServer(t *testing.T, g *ghostRPCServer) *httptest.Server {
	t.Helper()
	if g.balances == nil {
		g.balances = map[string]uint64{}
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.Method != "getTokenAccountsByOwner" {
			http.Error(w, "unsupported rpc method", http.StatusBadRequest)
			return
		}
		mint := ""
		if len(req.Params) > 1 {
			if m, ok := req.Params[1].(map[string]any); ok {
				mint, _ = m["mint"].(string)
			}
		}
		g.mu.Lock()
		g.calls++
		fail := g.fail
		bal := g.balances[mint]
		g.mu.Unlock()
		if fail {
			http.Error(w, "rpc unavailable", http.StatusInternalServerError)
			return
		}
		value := []map[string]any{}
		if bal > 0 {
			value = append(value, map[string]any{
				"account": map[string]any{
					"data": map[string]any{
						"parsed": map[string]any{
							"info": map[string]any{
								"tokenAmount": map[string]any{"amount": strconv.FormatUint(bal, 10)},
							},
						},
					},
				},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"value": value},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

type ghostOfflineTransport struct{}

func (ghostOfflineTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no outbound network in unit test")
}

// newGhostTestCrew builds a live-armed crew whose wallet RPC points at the stub server and
// whose DexScreener client always fails fast (positions keep their stored price).
func newGhostTestCrew(t *testing.T, srv *httptest.Server, mutate ...func(*Config)) *Crew {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		DataDir:             t.TempDir(),
		Mode:                "live",
		ExecutionMode:       "live",
		Paper:               false,
		LiveConfirm:         LiveConfirmPhrase,
		SolanaRPCURL:        srv.URL + "/rpc",
		SolanaPrivateKey:    base58Encode(priv),
		MaxLiveTradeUSD:     2.0,
		MinSolForGas:        0.02,
		SlippageBps:         150,
		TxConfirmTimeoutSec: 5,
		MaxPriceImpactPct:   5.0,
		MaxOpenPositions:    5,
		GhostReconcileSec:   0, // opt-in per test
	}
	for _, m := range mutate {
		m(cfg)
	}
	crew := NewCrew(cfg)
	crew.wallet.httpClient = srv.Client()
	crew.httpClient = &http.Client{Transport: ghostOfflineTransport{}}
	return crew
}

func liveTestPosition(id, mint, symbol string, entry, current float64, openedAgo time.Duration) Position {
	return Position{
		ID:            id,
		Mint:          mint,
		Symbol:        symbol,
		EntryPrice:    entry,
		CurrentPrice:  current,
		PeakPrice:     entry,
		SizeUSD:       2.0,
		RemainingFrac: 1.0,
		OpenedUnix:    time.Now().Add(-openedAgo).Unix(),
		Paper:         false,
	}
}

func TestForceClosePositionReleasesZeroBalanceGhost(t *testing.T) {
	g := &ghostRPCServer{}
	g.set(ghostTestMintGhost, 0)
	srv := newGhostRPCServer(t, g)
	crew := newGhostTestCrew(t, srv)

	crew.mu.Lock()
	crew.state.OpenPositions = []Position{liveTestPosition("POS-0001", ghostTestMintGhost, "GROKOPTIMUS", 1.0, 1.2, time.Hour)}
	crew.mu.Unlock()

	trade, err := crew.ForceClosePosition(context.Background(), "POS-0001")
	if err != nil {
		t.Fatalf("ForceClosePosition: %v", err)
	}
	if trade.Reason != externalCloseReason || trade.TxSig != "" {
		t.Fatalf("unexpected trade: %+v", trade)
	}
	if trade.PnLUSD != 0.4 || trade.PnLPct != 20 {
		t.Fatalf("unexpected estimated PnL: %+v", trade)
	}

	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 0 {
		t.Fatalf("ghost position must be removed, got %+v", st.OpenPositions)
	}
	if len(st.ClosedTrades) != 1 || st.ClosedTrades[0].Reason != externalCloseReason {
		t.Fatalf("ghost close must be recorded, got %+v", st.ClosedTrades)
	}
	if st.RealizedPnLUSD != 0.4 {
		t.Fatalf("RealizedPnLUSD = %v, want 0.4", st.RealizedPnLUSD)
	}

	// The slot must be free again so the Executor can enter a new position.
	crew.mu.RLock()
	slotsFull := len(crew.state.OpenPositions) >= crew.maxOpenPositionsLocked()
	crew.mu.RUnlock()
	if slotsFull {
		t.Fatal("released ghost must free a MaxOpenPositions slot")
	}
}

func TestForceClosePositionRefusesFundedPosition(t *testing.T) {
	g := &ghostRPCServer{}
	g.set(ghostTestMintFunded, 5_000_000)
	srv := newGhostRPCServer(t, g)
	crew := newGhostTestCrew(t, srv)

	crew.mu.Lock()
	crew.state.OpenPositions = []Position{liveTestPosition("POS-0002", ghostTestMintFunded, "REAL", 1.0, 0.8, time.Hour)}
	crew.mu.Unlock()

	_, err := crew.ForceClosePosition(context.Background(), "POS-0002")
	if !errors.Is(err, ErrPositionStillFunded) {
		t.Fatalf("expected ErrPositionStillFunded, got %v", err)
	}
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 1 || len(st.ClosedTrades) != 0 {
		t.Fatalf("funded position must stay open, got open=%+v closed=%+v", st.OpenPositions, st.ClosedTrades)
	}
}

func TestForceClosePositionFailsClosedOnRPCError(t *testing.T) {
	g := &ghostRPCServer{}
	g.setFail(true)
	srv := newGhostRPCServer(t, g)
	crew := newGhostTestCrew(t, srv)

	crew.mu.Lock()
	crew.state.OpenPositions = []Position{liveTestPosition("POS-0003", ghostTestMintGhost, "UNKNOWN", 1.0, 1.0, time.Hour)}
	crew.mu.Unlock()

	if _, err := crew.ForceClosePosition(context.Background(), "POS-0003"); err == nil {
		t.Fatal("RPC failure must keep the position (fail closed)")
	}
	if st := crew.StateSnapshot(); len(st.OpenPositions) != 1 {
		t.Fatalf("position must stay open on RPC error, got %+v", st.OpenPositions)
	}
}

func TestForceClosePositionRejectsPaperAndUnknownIDs(t *testing.T) {
	g := &ghostRPCServer{}
	srv := newGhostRPCServer(t, g)
	crew := newGhostTestCrew(t, srv)

	if _, err := crew.ForceClosePosition(context.Background(), "POS-9999"); !errors.Is(err, ErrPositionNotFound) {
		t.Fatalf("expected ErrPositionNotFound, got %v", err)
	}

	pos := liveTestPosition("POS-0004", ghostTestMintGhost, "PAPER", 1.0, 1.0, time.Hour)
	pos.Paper = true
	crew.mu.Lock()
	crew.state.OpenPositions = []Position{pos}
	crew.mu.Unlock()

	if _, err := crew.ForceClosePosition(context.Background(), "POS-0004"); err == nil {
		t.Fatal("paper positions must use the normal close path")
	}
	if st := crew.StateSnapshot(); len(st.OpenPositions) != 1 {
		t.Fatalf("paper position must not be released, got %+v", st.OpenPositions)
	}
}

func TestGhostPositionsContextGraceAndThrottle(t *testing.T) {
	g := &ghostRPCServer{}
	g.set(ghostTestMintGhost, 0)
	g.set(ghostTestMintFunded, 5_000_000)
	srv := newGhostRPCServer(t, g)
	crew := newGhostTestCrew(t, srv, func(c *Config) { c.GhostReconcileSec = 60 })

	crew.mu.Lock()
	crew.state.OpenPositions = []Position{
		liveTestPosition("POS-0001", ghostTestMintGhost, "GHOST", 1.0, 1.0, time.Hour),
		liveTestPosition("POS-0002", ghostTestMintFunded, "HELD", 1.0, 1.0, time.Hour),
		// Fresh position: still inside the RPC grace window, must not be released.
		liveTestPosition("POS-0003", ghostTestMintGhost, "FRESH", 1.0, 1.0, 5*time.Second),
	}
	crew.mu.Unlock()

	// A single zero reading is not enough: the position must survive one more pass.
	if ghosts := crew.ghostPositionsContext(context.Background()); len(ghosts) != 0 {
		t.Fatalf("one zero reading must not release yet (needs %d), got %+v", ghostZeroConfirmations, ghosts)
	}
	calls := g.callCount()
	if calls != 2 {
		t.Fatalf("expected 2 balance probes (ghost + funded), got %d", calls)
	}

	// Throttle: an immediate re-run must not probe the RPC again.
	if again := crew.ghostPositionsContext(context.Background()); again != nil {
		t.Fatalf("throttled run must return nil, got %+v", again)
	}
	if got := g.callCount(); got != calls {
		t.Fatalf("throttled run must not call RPC, calls went %d -> %d", calls, got)
	}

	// Second confirmation inside a new throttle window releases the ghost.
	crew.mu.Lock()
	crew.lastGhostCheck = time.Time{}
	crew.mu.Unlock()
	ghosts := crew.ghostPositionsContext(context.Background())
	if len(ghosts) != 1 {
		t.Fatalf("expected exactly 1 ghost after %d confirmations, got %+v", ghostZeroConfirmations, ghosts)
	}
	if _, ok := ghosts["POS-0001"]; !ok {
		t.Fatalf("POS-0001 must be reported, got %+v", ghosts)
	}
	if _, ok := ghosts["POS-0003"]; ok {
		t.Fatalf("fresh position must be skipped by the grace window, got %+v", ghosts)
	}
	calls = g.callCount()
	if calls != 4 {
		t.Fatalf("expected 4 balance probes in total, got %d", calls)
	}

	// Disabled reconcile (0) never probes.
	crew.mu.Lock()
	crew.cfg.GhostReconcileSec = 0
	crew.lastGhostCheck = time.Time{}
	crew.mu.Unlock()
	if ghosts := crew.ghostPositionsContext(context.Background()); ghosts != nil {
		t.Fatalf("disabled reconcile must return nil, got %+v", ghosts)
	}
	if got := g.callCount(); got != calls {
		t.Fatalf("disabled reconcile must not call RPC, calls went %d -> %d", calls, got)
	}
}

func TestRunRiskPassFreesGhostSlot(t *testing.T) {
	g := &ghostRPCServer{}
	g.set(ghostTestMintGhost, 0)
	g.set(ghostTestMintFunded, 5_000_000)
	srv := newGhostRPCServer(t, g)
	crew := newGhostTestCrew(t, srv, func(c *Config) { c.GhostReconcileSec = 60 })

	crew.mu.Lock()
	crew.state.OpenPositions = []Position{
		liveTestPosition("POS-0001", ghostTestMintGhost, "GROKOPTIMUS", 1.0, 0.97, 2*time.Hour),
		liveTestPosition("POS-0002", ghostTestMintFunded, "HELD", 1.0, 1.0, 2*time.Hour),
	}
	crew.mu.Unlock()

	// First pass records the zero balance, second pass (new window) releases the slot.
	crew.runRiskPass(context.Background(), "live")
	crew.mu.Lock()
	crew.lastGhostCheck = time.Time{}
	crew.mu.Unlock()
	crew.runRiskPass(context.Background(), "live")

	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 1 || st.OpenPositions[0].ID != "POS-0002" {
		t.Fatalf("ghost must be released and funded position kept, got %+v", st.OpenPositions)
	}
	if len(st.ClosedTrades) != 1 {
		t.Fatalf("expected 1 closed trade, got %+v", st.ClosedTrades)
	}
	trade := st.ClosedTrades[0]
	if trade.ID != "POS-0001" || trade.Reason != externalCloseReason || trade.TxSig != "" {
		t.Fatalf("unexpected ghost trade: %+v", trade)
	}
	if trade.PnLPct != -3 || trade.PnLUSD != -0.06 {
		t.Fatalf("expected estimated -3%% / -$0.06, got %+v", trade)
	}
	// A dead sell must never be queued for a ghost position.
	if len(st.RecentLogs) == 0 {
		t.Fatal("expected a Risk log line for the external close")
	}
	found := false
	for _, l := range st.RecentLogs {
		if l.Agent == "Risk" && strings.Contains(l.Message, "EXTERNAL CLOSE GROKOPTIMUS") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected EXTERNAL CLOSE log, got %+v", st.RecentLogs)
	}
}

func TestResetForceRequiresZeroBalance(t *testing.T) {
	g := &ghostRPCServer{}
	g.set(ghostTestMintFunded, 5_000_000)
	srv := newGhostRPCServer(t, g)

	crew := newGhostTestCrew(t, srv)
	crew.mu.Lock()
	crew.state.OpenPositions = []Position{liveTestPosition("POS-0001", ghostTestMintFunded, "HELD", 1.0, 1.0, time.Hour)}
	crew.mu.Unlock()

	if err := crew.ResetForce(context.Background()); !errors.Is(err, ErrLivePositionsPresent) {
		t.Fatalf("expected ErrLivePositionsPresent for funded position, got %v", err)
	}
	if st := crew.StateSnapshot(); len(st.OpenPositions) != 1 {
		t.Fatalf("funded position must survive ResetForce failure, got %+v", st.OpenPositions)
	}

	// Ghost position: normal Reset still blocks, ResetForce is allowed.
	g.set(ghostTestMintFunded, 0)
	if err := crew.Reset(); !errors.Is(err, ErrLivePositionsPresent) {
		t.Fatalf("plain Reset must stay blocked by live positions, got %v", err)
	}
	if err := crew.ResetForce(context.Background()); err != nil {
		t.Fatalf("ResetForce with zero balances: %v", err)
	}
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 0 || len(st.ClosedTrades) != 0 || st.EquityStartUSD != EquityStartUSD {
		t.Fatalf("state not reset: %+v", st)
	}

	// RPC failure fails closed.
	crew.mu.Lock()
	crew.state.OpenPositions = []Position{liveTestPosition("POS-0002", ghostTestMintGhost, "UNKNOWN", 1.0, 1.0, time.Hour)}
	crew.mu.Unlock()
	g.setFail(true)
	if err := crew.ResetForce(context.Background()); err == nil {
		t.Fatal("ResetForce must fail closed when balances cannot be verified")
	}
}

func TestGhostReconcileConfigClamp(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(envPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Shadow then unset so the process env cannot override the .env file (LookupEnv would
	// otherwise short-circuit the file value), while the original value is restored on exit.
	t.Setenv("DESK_GHOST_RECONCILE_SEC", "")
	if err := os.Unsetenv("DESK_GHOST_RECONCILE_SEC"); err != nil {
		t.Fatal(err)
	}
	write("DESK_MODE=demo\n")
	if got := LoadConfig(envPath).GhostReconcileSec; got != DefaultGhostReconcileSec {
		t.Fatalf("default GhostReconcileSec = %d, want %d", got, DefaultGhostReconcileSec)
	}

	write("DESK_GHOST_RECONCILE_SEC=15\n")
	if got := LoadConfig(envPath).GhostReconcileSec; got != 15 {
		t.Fatalf("GhostReconcileSec = %d, want 15", got)
	}

	write("DESK_GHOST_RECONCILE_SEC=0\n")
	if got := LoadConfig(envPath).GhostReconcileSec; got != 0 {
		t.Fatalf("GhostReconcileSec = %d, want 0 (disabled)", got)
	}

	write("DESK_GHOST_RECONCILE_SEC=-30\n")
	if got := LoadConfig(envPath).GhostReconcileSec; got != MinGhostReconcileSec {
		t.Fatalf("clamped min GhostReconcileSec = %d, want %d", got, MinGhostReconcileSec)
	}

	write("DESK_GHOST_RECONCILE_SEC=999999\n")
	if got := LoadConfig(envPath).GhostReconcileSec; got != MaxGhostReconcileSec {
		t.Fatalf("clamped max GhostReconcileSec = %d, want %d", got, MaxGhostReconcileSec)
	}
}
