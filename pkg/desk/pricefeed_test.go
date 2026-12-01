package desk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const priceTestMint = "8J69rbLTzWWgUJziFY8jeu5tDwEPBwUz4pKBMr5rpump"

// priceTestServer serves a Jupiter-style price endpoint and a DexScreener-style pairs endpoint.
type priceTestServer struct {
	jupStatus  int
	jupPayload map[string]any
	dexPrice   string
	dexStatus  int
}

func newPriceTestServer(t *testing.T, s priceTestServer) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/price"):
			w.Header().Set("Content-Type", "application/json")
			if s.jupStatus != 0 && s.jupStatus != http.StatusOK {
				w.WriteHeader(s.jupStatus)
				_, _ = w.Write([]byte(`{"error":"unavailable"}`))
				return
			}
			payload := s.jupPayload
			if payload == nil {
				payload = map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(payload)
		case strings.HasPrefix(r.URL.Path, "/pairs/"):
			if s.dexStatus != 0 && s.dexStatus != http.StatusOK {
				w.WriteHeader(s.dexStatus)
				_, _ = w.Write([]byte(`{"pairs":[]}`))
				return
			}
			price := s.dexPrice
			if price == "" {
				price = "0.001"
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pairs":[{"chainId":"solana","dexId":"pumpswap","pairAddress":"pairPRICE1",` +
				`"baseToken":{"address":"` + priceTestMint + `","symbol":"PRICE","name":"Price Test"},` +
				`"priceUsd":"` + price + `","liquidity":{"usd":55000},"volume":{"m5":5000,"h1":40000},` +
				`"priceChange":{"m5":1.2,"h1":8.5},"txns":{"m5":{"buys":40,"sells":12},"h1":{"buys":150,"sells":70}},` +
				`"marketCap":320000,"pairCreatedAt":1700000000000}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newPriceTestCrew(t *testing.T, srv *httptest.Server, mutate ...func(*Config)) *Crew {
	t.Helper()
	cfg := &Config{
		DataDir:           t.TempDir(),
		Mode:              "live",
		ExecutionMode:     "paper",
		Paper:             true,
		MaxOpenPositions:  3,
		GhostReconcileSec: 0,
	}
	for _, m := range mutate {
		m(cfg)
	}
	crew := NewCrew(cfg)
	crew.httpClient = srv.Client()
	crew.priceURL = srv.URL + "/price"
	crew.dexPairsBaseURL = srv.URL + "/pairs/"
	return crew
}

func TestRefreshMarkPricesPrefersJupiter(t *testing.T) {
	srv := newPriceTestServer(t, priceTestServer{
		jupPayload: map[string]any{
			priceTestMint: map[string]any{"usdPrice": 0.002, "decimals": 6},
		},
		dexPrice: "0.001",
	})
	crew := newPriceTestCrew(t, srv)

	marks := crew.refreshMarkPricesContext(context.Background(), []string{priceTestMint})
	mark, ok := marks[priceTestMint]
	if !ok {
		t.Fatal("expected a mark price for the mint")
	}
	if mark.Price != 0.002 || mark.Source != "jupiter" {
		t.Fatalf("unexpected mark: %+v (Jupiter must win over the cached DexScreener price)", mark)
	}
	if mark.At == 0 {
		t.Fatal("mark must carry a timestamp")
	}
}

func TestRefreshMarkPricesFallsBackToDexScreener(t *testing.T) {
	srv := newPriceTestServer(t, priceTestServer{dexPrice: "0.0013"})
	crew := newPriceTestCrew(t, srv)

	marks := crew.refreshMarkPricesContext(context.Background(), []string{priceTestMint})
	mark, ok := marks[priceTestMint]
	if !ok || mark.Source != "dexscreener" || mark.Price != 0.0013 {
		t.Fatalf("expected DexScreener fallback mark, got %+v (ok=%v)", mark, ok)
	}
}

func TestRiskPassUsesFreshMarkPrice(t *testing.T) {
	srv := newPriceTestServer(t, priceTestServer{
		jupPayload: map[string]any{priceTestMint: map[string]any{"usdPrice": 1.5}},
	})
	crew := newPriceTestCrew(t, srv)

	crew.mu.Lock()
	crew.state.OpenPositions = []Position{{
		ID:            "POS-9001",
		Mint:          priceTestMint,
		Symbol:        "PRICE",
		EntryPrice:    1.0,
		CurrentPrice:  1.0, // stale stored price
		PeakPrice:     1.0,
		SizeUSD:       4.0,
		RemainingFrac: 1.0,
		StopFloorPct:  StopPct,
		OpenedUnix:    time.Now().Unix(),
		Paper:         true,
		LastPriceUnix: time.Now().Unix() - 600,
	}}
	crew.mu.Unlock()

	crew.runRiskPass(context.Background(), "live")
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 1 {
		t.Fatalf("expected the position to stay open after TP1, got %+v", st.OpenPositions)
	}
	pos := st.OpenPositions[0]
	if pos.CurrentPrice != 1.5 || pos.PriceSource != "jupiter" {
		t.Fatalf("risk pass must mark the position with the fresh Jupiter price, got price=%v source=%q", pos.CurrentPrice, pos.PriceSource)
	}
	if pos.PriceStale {
		t.Fatal("a freshly fetched mark must not be flagged stale")
	}
	if !pos.TookHalf || pos.RemainingFrac != 0.5 {
		t.Fatalf("TP1 should fire on the fresh +50%% mark, got %+v", pos)
	}
	if pos.StopFloorPct != 40 {
		t.Fatalf("trailing floor at peak +50%% must be +40%%, got %v", pos.StopFloorPct)
	}
}

func TestRiskPassFlagsStalePriceAndStillStops(t *testing.T) {
	srv := newPriceTestServer(t, priceTestServer{jupStatus: http.StatusTooManyRequests, dexStatus: http.StatusBadGateway})
	crew := newPriceTestCrew(t, srv)

	crew.mu.Lock()
	crew.state.OpenPositions = []Position{{
		ID:            "POS-9002",
		Mint:          priceTestMint,
		Symbol:        "STALE",
		EntryPrice:    1.0,
		CurrentPrice:  0.90, // -10% from the last known mark
		PeakPrice:     1.0,
		SizeUSD:       4.0,
		RemainingFrac: 1.0,
		StopFloorPct:  StopPct,
		OpenedUnix:    time.Now().Unix(),
		Paper:         true,
		PriceSource:   "jupiter",
		LastPriceUnix: time.Now().Unix() - 900,
	}}
	crew.mu.Unlock()

	crew.runRiskPass(context.Background(), "live")
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 0 || len(st.ClosedTrades) != 1 {
		t.Fatalf("stale mark must not prevent the stop loss, got open=%+v closed=%+v", st.OpenPositions, st.ClosedTrades)
	}
	if !strings.Contains(st.ClosedTrades[0].Reason, "hard_stop") {
		t.Fatalf("expected hard_stop, got %q", st.ClosedTrades[0].Reason)
	}
	found := false
	for _, l := range st.RecentLogs {
		if strings.Contains(l.Message, "HARGA BASI") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected a HARGA BASI warning, got %+v", st.RecentLogs)
	}
}

func TestStalePriceFlagOnOpenPosition(t *testing.T) {
	srv := newPriceTestServer(t, priceTestServer{jupStatus: http.StatusInternalServerError, dexStatus: http.StatusBadGateway})
	crew := newPriceTestCrew(t, srv)

	crew.mu.Lock()
	crew.state.OpenPositions = []Position{{
		ID:            "POS-9003",
		Mint:          priceTestMint,
		Symbol:        "FLAT",
		EntryPrice:    1.0,
		CurrentPrice:  1.0,
		PeakPrice:     1.0,
		SizeUSD:       4.0,
		RemainingFrac: 1.0,
		StopFloorPct:  StopPct,
		OpenedUnix:    time.Now().Unix(),
		Paper:         true,
		LastPriceUnix: time.Now().Unix() - 700,
	}}
	crew.mu.Unlock()

	crew.runRiskPass(context.Background(), "live")
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 1 {
		t.Fatalf("position must stay open, got %+v", st.OpenPositions)
	}
	if !st.OpenPositions[0].PriceStale {
		t.Fatal("position with an old mark must be flagged stale")
	}
	if age := positionPriceAgeSec(st.OpenPositions[0]); age < 700 {
		t.Fatalf("reported price age = %d, want >= 700", age)
	}
}

func TestStopLossIsConfigurable(t *testing.T) {
	srv := newPriceTestServer(t, priceTestServer{
		jupPayload: map[string]any{priceTestMint: map[string]any{"usdPrice": 0.96}}, // -4%
	})
	tight := newPriceTestCrew(t, srv, func(c *Config) { c.StopLossPct = -3 })
	tight.mu.Lock()
	tight.state.OpenPositions = []Position{tpTestPosition("9004", 1.0, 1.0, 1.0)}
	tight.state.OpenPositions[0].Mint = priceTestMint
	tight.mu.Unlock()

	tight.runRiskPass(context.Background(), "live")
	if st := tight.StateSnapshot(); len(st.OpenPositions) != 0 {
		t.Fatalf("stop loss -3%% must close a -4%% position, got %+v", st.OpenPositions)
	}

	loose := newPriceTestCrew(t, srv)
	loose.mu.Lock()
	loose.state.OpenPositions = []Position{tpTestPosition("9005", 1.0, 1.0, 1.0)}
	loose.state.OpenPositions[0].Mint = priceTestMint
	loose.mu.Unlock()

	loose.runRiskPass(context.Background(), "live")
	if st := loose.StateSnapshot(); len(st.OpenPositions) != 1 {
		t.Fatalf("default stop loss -6%% must keep a -4%% position open, got %+v", st.OpenPositions)
	}
}

func TestConfigStopLossAndPriceStaleness(t *testing.T) {
	clearDeskEnv(t)
	for _, key := range []string{"DESK_STOP_LOSS_PCT", "DESK_PRICE_STALE_SEC"} {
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
	if cfg.StopLossPct != StopPct || cfg.PriceStaleSec != DefaultPriceStaleSec {
		t.Fatalf("unexpected defaults: stop=%v stale=%d", cfg.StopLossPct, cfg.PriceStaleSec)
	}

	write("DESK_MODE=demo\nDESK_STOP_LOSS_PCT=-2.5\nDESK_PRICE_STALE_SEC=45\n")
	cfg = LoadConfig(path)
	if cfg.StopLossPct != -2.5 || cfg.PriceStaleSec != 45 {
		t.Fatalf("overrides not applied: stop=%v stale=%d", cfg.StopLossPct, cfg.PriceStaleSec)
	}

	write("DESK_MODE=demo\nDESK_STOP_LOSS_PCT=5\nDESK_PRICE_STALE_SEC=1\n")
	cfg = LoadConfig(path)
	if cfg.StopLossPct != StopPct {
		t.Fatalf("positive stop loss must fall back to %v, got %v", StopPct, cfg.StopLossPct)
	}
	if cfg.PriceStaleSec != MinPriceStaleSec {
		t.Fatalf("stale sec clamped to %d, got %d", MinPriceStaleSec, cfg.PriceStaleSec)
	}

	write("DESK_MODE=demo\nDESK_STOP_LOSS_PCT=-40\nDESK_PRICE_STALE_SEC=99999\n")
	cfg = LoadConfig(path)
	if cfg.StopLossPct != StopPct {
		t.Fatalf("stop loss below the lower bound must fall back to %v, got %v", StopPct, cfg.StopLossPct)
	}
	if cfg.PriceStaleSec != MaxPriceStaleSec {
		t.Fatalf("stale sec clamped to %d, got %d", MaxPriceStaleSec, cfg.PriceStaleSec)
	}
}
