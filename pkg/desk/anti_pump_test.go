package desk

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func antiPumpCandidate() TokenCandidate {
	return TokenCandidate{
		Mint:          "8J69rbLTzWWgUJziFY8jeu5tDwEPBwUz4pKBMr5rpump",
		Symbol:        "TEST",
		PriceUSD:      0.0012,
		LiquidityUSD:  60000,
		VolumeH1USD:   45000,
		ChangeH1Pct:   10,
		MintRevoked:   true,
		FreezeRevoked: true,
		LPSafe:        true,
		Top10Pct:      18,
		DevPct:        1.5,
		BundledPct:    3,
		DataComplete:  true,
	}
}

func TestAntiPumpFilterBlocksLateEntries(t *testing.T) {
	if DefaultMaxChange1hPct != 35 {
		t.Fatalf("DefaultMaxChange1hPct = %v, want 35 (anti-pump)", DefaultMaxChange1hPct)
	}

	// +30% in 1h must still pass the entry filter.
	ok := antiPumpCandidate()
	ok.ChangeH1Pct = 30
	if passed, reason := runFilter(ok); !passed {
		t.Fatalf("+30%% 1h candidate should pass, got: %s", reason)
	}

	// +40% in 1h (previously allowed by the +80% default) must be rejected by rule #7.
	late := antiPumpCandidate()
	late.ChangeH1Pct = 40
	passed, reason := runFilter(late)
	if passed {
		t.Fatal("+40% 1h candidate must be rejected by the anti-pump filter")
	}
	if !strings.Contains(reason, "rule #7") {
		t.Fatalf("expected rule #7 rejection, got: %s", reason)
	}
	if ruleBucket(reason) != change1hBucketLabel() {
		t.Fatalf("bucket = %q, want %q", ruleBucket(reason), change1hBucketLabel())
	}
	if change1hBucketLabel() != "+35% 1h" {
		t.Fatalf("bucket label = %q, want +35%% 1h", change1hBucketLabel())
	}

	// Explicit threshold override must keep working.
	ft := defaultFilterThresholds()
	ft.MaxChange1hPct = 120
	if passed, reason := runFilterWithThresholds(late, ft); !passed {
		t.Fatalf("+40%% 1h should pass with DESK_MAX_CHANGE_1H_PCT=120, got: %s", reason)
	}
	ft.MaxChange1hPct = 20
	if passed, _ := runFilterWithThresholds(ok, ft); passed {
		t.Fatal("+30% 1h should fail when the threshold is 20%")
	}
}

func TestDefaultPriorityFeeLamports(t *testing.T) {
	if DefaultPriorityFeeLamports != 10000 {
		t.Fatalf("DefaultPriorityFeeLamports = %d, want 10000", DefaultPriorityFeeLamports)
	}
}

func TestConfigAntiPumpAndRentDefaults(t *testing.T) {
	clearDeskEnv(t)
	for _, key := range []string{"DESK_MAX_CHANGE_1H_PCT", "DESK_AUTO_CLOSE_ATA"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte("DESK_MODE=demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(path)
	if cfg.MaxChange1hPct != 35 {
		t.Fatalf("default MaxChange1hPct = %v, want 35", cfg.MaxChange1hPct)
	}
	if cfg.PriorityFeeLamports != 10000 {
		t.Fatalf("default PriorityFeeLamports = %d, want 10000", cfg.PriorityFeeLamports)
	}
	if !cfg.AutoCloseATA {
		t.Fatal("AutoCloseATA must default to true")
	}

	// Explicit overrides still win.
	path2 := filepath.Join(dir, "custom.env")
	body := "DESK_MODE=demo\nDESK_MAX_CHANGE_1H_PCT=120\nDESK_AUTO_CLOSE_ATA=false\nDESK_PRIORITY_FEE_LAMPORTS=5000\n"
	if err := os.WriteFile(path2, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg2 := LoadConfig(path2)
	if cfg2.MaxChange1hPct != 120 || cfg2.AutoCloseATA || cfg2.PriorityFeeLamports != 5000 {
		t.Fatalf("unexpected overrides: maxChg=%v autoClose=%v fee=%d", cfg2.MaxChange1hPct, cfg2.AutoCloseATA, cfg2.PriorityFeeLamports)
	}
}
