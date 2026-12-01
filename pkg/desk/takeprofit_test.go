package desk

import (
	"context"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tpTestCrew(t *testing.T, mutate ...func(*Config)) *Crew {
	t.Helper()
	cfg := &Config{
		DataDir:           t.TempDir(),
		Mode:              "live", // keeps paper prices deterministic (no demo random walk)
		ExecutionMode:     "paper",
		Paper:             true,
		MaxOpenPositions:  3,
		GhostReconcileSec: 0,
	}
	for _, m := range mutate {
		m(cfg)
	}
	crew := NewCrew(cfg)
	crew.httpClient = &http.Client{Transport: ghostOfflineTransport{}}
	return crew
}

func near(got, want float64) bool { return math.Abs(got-want) < 1e-6 }

func tpTestPosition(id string, entry, current, peak float64) Position {
	return Position{
		ID:            id,
		Mint:          "Demo" + strings.ToUpper(id),
		Symbol:        "TP" + id,
		EntryPrice:    entry,
		CurrentPrice:  current,
		PeakPrice:     peak,
		SizeUSD:       4.0,
		RemainingFrac: 1.0,
		StopFloorPct:  StopPct,
		OpenedUnix:    time.Now().Unix(),
		Paper:         true,
	}
}

func TestStopFloorRatchet(t *testing.T) {
	tuning := exitTuning{tp1Pct: 30, tp1Frac: 0.5, tp2Pct: 100, armPct: 10, givebackPct: 10}

	cases := []struct {
		name      string
		peak      float64
		prevFloor float64
		want      float64
	}{
		{"below arm keeps hard stop", 9, StopPct, StopPct},
		{"arm reaches breakeven", 10, StopPct, 0},
		{"peak 12 -> +2", 12, StopPct, 2},
		{"peak 25", 25, StopPct, 15},
		{"peak 40 -> floor 30", 40, StopPct, 30},
		{"peak 80 -> floor 70", 80, StopPct, 70},
		{"monotonic: never lowers", 35, 30, 30},
		{"previous higher floor wins", 20, 12, 12},
		{"floor never above peak", 12, 30, 12},
	}
	for _, tc := range cases {
		if got := tuning.stopFloor(tc.peak, tc.prevFloor); got != tc.want {
			t.Fatalf("%s: stopFloor(peak=%v, prev=%v) = %v, want %v", tc.name, tc.peak, tc.prevFloor, got, tc.want)
		}
	}

	// Wide giveback (14pp) makes the breakeven lock kick in between +15% and +16% peaks.
	wide := tuning
	wide.givebackPct = 14
	if got := wide.stopFloor(15, StopPct); got != BreakevenLockPct {
		t.Fatalf("breakeven lock: stopFloor(peak=15, prev=%v) = %v, want %v", StopPct, got, BreakevenLockPct)
	}
	if got := wide.stopFloor(20, StopPct); got != 6 {
		t.Fatalf("wide giveback: stopFloor(peak=20) = %v, want 6", got)
	}
}

func TestTakeProfitOneSellsHalfAndRatchetHolds(t *testing.T) {
	crew := tpTestCrew(t)
	crew.mu.Lock()
	crew.state.OpenPositions = []Position{tpTestPosition("0001", 1.0, 1.35, 1.35)} // +35%
	crew.mu.Unlock()

	crew.runRiskPass(context.Background(), "live")
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 1 {
		t.Fatalf("position should still be open after TP1, got %+v", st.OpenPositions)
	}
	pos := st.OpenPositions[0]
	if !pos.TookHalf {
		t.Fatal("TP1 must mark the position as having taken profit")
	}
	if pos.RemainingFrac != 0.5 {
		t.Fatalf("TP1 should keep 50%% of the position, got %.2f", pos.RemainingFrac)
	}
	if pos.StopFloorPct != 25 {
		t.Fatalf("trailing floor at peak +35%% must be +25%%, got %v", pos.StopFloorPct)
	}
	// Half sold at +35% on a $4 position => $0.70 realized.
	if !near(st.RealizedPnLUSD, 0.7) {
		t.Fatalf("realized PnL after TP1 = %v, want 0.70", st.RealizedPnLUSD)
	}
	if !near(pos.PnLUSD, 0.7) {
		t.Fatalf("unrealized PnL of remaining half = %v, want 0.70", pos.PnLUSD)
	}
}

func TestTrailingExitAfterGiveBack(t *testing.T) {
	crew := tpTestCrew(t)
	pos := tpTestPosition("0002", 1.0, 1.35, 1.35) // +35% -> TP1, floor +25%
	crew.mu.Lock()
	crew.state.OpenPositions = []Position{pos}
	crew.mu.Unlock()

	crew.runRiskPass(context.Background(), "live")
	// Price gives back to +24%, just below the +25% floor.
	crew.mu.Lock()
	crew.state.OpenPositions[0].CurrentPrice = 1.24
	crew.mu.Unlock()
	crew.runRiskPass(context.Background(), "live")

	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 0 {
		t.Fatalf("trailing floor must close the position, still open: %+v", st.OpenPositions)
	}
	if len(st.ClosedTrades) != 1 || !strings.Contains(st.ClosedTrades[0].Reason, "trailing_stop") {
		t.Fatalf("expected a trailing_stop close, got %+v", st.ClosedTrades)
	}
	// 50% at +35% (0.70) + 50% at +24% (0.48) = 1.18
	if !near(st.RealizedPnLUSD, 1.18) {
		t.Fatalf("realized PnL = %v, want 1.18", st.RealizedPnLUSD)
	}
}

func TestTrailingFloorNeverDecreases(t *testing.T) {
	crew := tpTestCrew(t)
	pos := tpTestPosition("0003", 1.0, 1.60, 1.60) // +60% -> floor +50%
	pos.TookHalf = true
	pos.RemainingFrac = 0.5
	crew.mu.Lock()
	crew.state.OpenPositions = []Position{pos}
	crew.mu.Unlock()

	crew.runRiskPass(context.Background(), "live")
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 1 || st.OpenPositions[0].StopFloorPct != 50 {
		t.Fatalf("expected floor +50%% at peak +60%%, got %+v", st.OpenPositions)
	}

	// Peak stays recorded at +60% even when price drops: floor must not regress below +50%.
	crew.mu.Lock()
	crew.state.OpenPositions[0].CurrentPrice = 1.55 // +55%, still above floor
	crew.mu.Unlock()
	crew.runRiskPass(context.Background(), "live")
	st = crew.StateSnapshot()
	if st.OpenPositions[0].StopFloorPct < 50 {
		t.Fatalf("trailing floor regressed to %v, must stay >= 50", st.OpenPositions[0].StopFloorPct)
	}
}

func TestTakeProfitTwoClosesRemainder(t *testing.T) {
	crew := tpTestCrew(t)
	pos := tpTestPosition("0004", 1.0, 2.10, 2.10) // +110%
	pos.TookHalf = true
	pos.RemainingFrac = 0.5
	pos.StopFloorPct = 20 // below current price so the trailing floor does not fire first
	pos.SizeUSD = 4.0
	crew.mu.Lock()
	crew.state.OpenPositions = []Position{pos}
	crew.mu.Unlock()

	crew.runRiskPass(context.Background(), "live")
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 0 {
		t.Fatalf("TP2 must close the remainder, still open: %+v", st.OpenPositions)
	}
	if len(st.ClosedTrades) != 1 || !strings.Contains(st.ClosedTrades[0].Reason, "take_profit_2") {
		t.Fatalf("expected take_profit_2 close, got %+v", st.ClosedTrades)
	}
	// Remaining 50% of $4 at +110% = $2.20
	if !near(st.RealizedPnLUSD, 2.2) {
		t.Fatalf("realized PnL = %v, want 2.20", st.RealizedPnLUSD)
	}
}

func TestHardStopStillAppliesBeforeTrailingArms(t *testing.T) {
	crew := tpTestCrew(t)
	crew.mu.Lock()
	crew.state.OpenPositions = []Position{tpTestPosition("0005", 1.0, 0.93, 1.0)} // -7%
	crew.mu.Unlock()

	crew.runRiskPass(context.Background(), "live")
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 0 || len(st.ClosedTrades) != 1 || !strings.Contains(st.ClosedTrades[0].Reason, "hard_stop") {
		t.Fatalf("expected hard stop close, got open=%+v closed=%+v", st.OpenPositions, st.ClosedTrades)
	}
}

func TestConfigTakeProfitAndTrailingDefaults(t *testing.T) {
	clearDeskEnv(t)
	for _, key := range []string{"DESK_TAKE_PROFIT_PCT", "DESK_TAKE_PROFIT_FRAC", "DESK_TAKE_PROFIT2_PCT", "DESK_TRAIL_ARM_PCT", "DESK_TRAIL_GIVEBACK_PCT"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("DESK_MODE=demo\n")
	cfg := LoadConfig(path)
	if cfg.TakeProfitPct != 30 || cfg.TakeProfitFrac != 0.5 || cfg.TakeProfit2Pct != 100 {
		t.Fatalf("unexpected TP defaults: %v / %v / %v", cfg.TakeProfitPct, cfg.TakeProfitFrac, cfg.TakeProfit2Pct)
	}
	if cfg.TrailArmPct != 10 || cfg.TrailGivebackPct != 10 {
		t.Fatalf("unexpected trailing defaults: arm %v giveback %v", cfg.TrailArmPct, cfg.TrailGivebackPct)
	}

	write("DESK_MODE=demo\nDESK_TAKE_PROFIT_PCT=45\nDESK_TAKE_PROFIT_FRAC=0.75\nDESK_TAKE_PROFIT2_PCT=150\nDESK_TRAIL_ARM_PCT=12\nDESK_TRAIL_GIVEBACK_PCT=8\n")
	cfg = LoadConfig(path)
	if cfg.TakeProfitPct != 45 || cfg.TakeProfitFrac != 0.75 || cfg.TakeProfit2Pct != 150 || cfg.TrailArmPct != 12 || cfg.TrailGivebackPct != 8 {
		t.Fatalf("overrides not applied: %+v", cfg)
	}

	// Invalid values fall back / clamp instead of breaking the bot.
	write("DESK_MODE=demo\nDESK_TAKE_PROFIT_FRAC=5\nDESK_TAKE_PROFIT2_PCT=20\nDESK_TRAIL_ARM_PCT=5\nDESK_TRAIL_GIVEBACK_PCT=40\n")
	cfg = LoadConfig(path)
	if cfg.TakeProfitFrac != DefaultTakeProfitFrac {
		t.Fatalf("invalid frac should fall back to %v, got %v", DefaultTakeProfitFrac, cfg.TakeProfitFrac)
	}
	if cfg.TakeProfit2Pct <= cfg.TakeProfitPct {
		t.Fatalf("TP2 (%v) must stay above TP1 (%v)", cfg.TakeProfit2Pct, cfg.TakeProfitPct)
	}
	if cfg.TrailGivebackPct > cfg.TrailArmPct {
		t.Fatalf("giveback (%v) must not exceed arm (%v)", cfg.TrailGivebackPct, cfg.TrailArmPct)
	}
}

func TestExitTuningFallsBackForBareConfig(t *testing.T) {
	crew := NewCrew(&Config{DataDir: t.TempDir(), Mode: "demo", ExecutionMode: "paper", Paper: true})
	crew.mu.RLock()
	tuning := crew.exitTuningLocked()
	crew.mu.RUnlock()
	if tuning.tp1Pct != DefaultTakeProfitPct || tuning.tp1Frac != DefaultTakeProfitFrac || tuning.tp2Pct != DefaultTakeProfit2Pct {
		t.Fatalf("unexpected fallback tuning: %+v", tuning)
	}
	if tuning.armPct != DefaultTrailArmPct || tuning.givebackPct != DefaultTrailGivebackPct {
		t.Fatalf("unexpected fallback trailing: %+v", tuning)
	}
}
