package desk

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestLiveLimitsDefaultsAndHardCaps(t *testing.T) {
	keys := []string{"DESK_MAX_LIVE_TRADE_USD", "DESK_MAX_DAILY_BUY_USD", "DESK_MAX_DAILY_LOSS_USD"}
	for _, k := range keys {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), ".env")
	cfg := LoadConfig(path)
	if cfg.MaxLiveTradeUSD != 1 || cfg.MaxDailyBuyUSD != 5 || cfg.MaxDailyLossUSD != 2 {
		t.Fatal("wrong default limits")
	}
	if err := cfg.validateLiveLimits(); err != nil {
		t.Fatal(err)
	}
	if armed, _ := cfg.IsLiveExecutionArmed(); armed {
		t.Fatal("valid caps must not enable live trading")
	}
	for _, content := range []string{
		"DESK_MAX_LIVE_TRADE_USD=1.01\n",
		"DESK_MAX_DAILY_BUY_USD=5.01\n",
		"DESK_MAX_DAILY_LOSS_USD=2.01\n",
		"DESK_MAX_DAILY_LOSS_USD=NaN\n",
		"DESK_MAX_DAILY_BUY_USD=garbage\n",
		"DESK_MAX_LIVE_TRADE_USD=-1\n",
		"DESK_MAX_LIVE_TRADE_USD=1\nDESK_MAX_DAILY_BUY_USD=0.5\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		bad := LoadConfig(path)
		if err := bad.validateLiveLimits(); err == nil {
			t.Fatalf("limits accepted: %q", content)
		}
		if armed, _ := bad.IsLiveExecutionArmed(); armed {
			t.Fatalf("invalid caps armed live: %q", content)
		}
	}
}

func TestFilterRejectsInvalidSafetyMetrics(t *testing.T) {
	valid := TokenCandidate{Mint: "mint", Symbol: "token", PriceUSD: 1, LiquidityUSD: 80000, VolumeH1USD: 10000, ChangeH1Pct: 10, DataComplete: true, MintRevoked: true, FreezeRevoked: true, LPSafe: true, Top10Pct: 15, DevPct: 2, BundledPct: 3}
	if ok, reason := runFilter(valid); !ok {
		t.Fatalf("valid candidate rejected: %s", reason)
	}
	cases := []TokenCandidate{valid, valid, valid, valid, valid, valid}
	cases[0].PriceUSD = math.NaN()
	cases[1].LiquidityUSD = math.Inf(1)
	cases[2].Top10Pct = math.NaN()
	cases[3].DevPct = -1
	cases[4].BundledPct = 101
	cases[5].DataComplete = false
	for _, candidate := range cases {
		if ok, _ := runFilter(candidate); ok {
			t.Fatalf("unsafe candidate passed: %+v", candidate)
		}
	}
}
