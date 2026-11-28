package desk

import (
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPaperStopAndTrailingTiers(t *testing.T) {
	cases := []struct {
		name                 string
		peak, current, floor float64
		triggered            bool
	}{
		{"above hard stop", 100, 95, -6, false},
		{"hard stop at minus six", 100, 94, -6, true},
		{"hard stop gap", 100, 70, -6, true},
		{"break-even tier", 112, 100, 0, true},
		{"12 percent floor", 125, 112, 12, true},
		{"35 percent floor", 160, 135, 35, true},
		{"80 percent floor", 220, 180, 80, true},
		{"peak updates from quote", 100, 130, 12, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, floor, peak, stop, err := evaluatePaperStop(100, tc.peak, tc.current)
			if err != nil || floor != tc.floor || stop != tc.triggered || peak < tc.current {
				t.Fatalf("floor=%v peak=%v stop=%v err=%v", floor, peak, stop, err)
			}
		})
	}
	for _, price := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		if _, _, _, _, err := evaluatePaperStop(100, 100, price); err == nil {
			t.Errorf("accepted invalid price %v", price)
		}
	}
}

func TestPaperRiskPassNeverClosesLivePositionsOrUsesStaleQuotes(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir(), Paper: true, Mode: "live"}
	crew := NewCrew(cfg)
	position := Position{ID: "POS-1", Mint: "mint", Symbol: "TEST", EntryPrice: 100, CurrentPrice: 94, PeakPrice: 100, SizeUSD: 10, RemainingFrac: 1, OpenedUnix: time.Now().Unix() - 5*3600, Paper: true}
	crew.state.OpenPositions = []Position{position}
	crew.httpClient = &http.Client{Transport: walletTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	crew.runRiskPass("live")
	if st := crew.StateSnapshot(); len(st.OpenPositions) != 1 || len(st.ClosedTrades) != 0 {
		t.Fatal("paper position was closed without a fresh quote")
	}
	// Even a quote below -6% never changes the state of a real position while
	// on-chain execution is disabled; the wallet must be managed separately.
	position.Paper = false
	crew.state.OpenPositions = []Position{position}
	crew.httpClient = &http.Client{Transport: walletTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"pairs":[{"priceUsd":"90"}]}`))}, nil
	})}
	crew.runRiskPass("live")
	if st := crew.StateSnapshot(); len(st.OpenPositions) != 1 || len(st.ClosedTrades) != 0 {
		t.Fatal("live position was altered while execution is locked")
	}
}

func TestFreshQuoteTriggersOnlyPaperExits(t *testing.T) {
	for _, tc := range []struct {
		name, price, reason string
		peak                float64
	}{
		{"hard stop", "94", "hard_stop", 100},
		{"trailing stop", "112", "trailing_stop", 125},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{DataDir: t.TempDir(), Paper: true, Mode: "live"}
			crew := NewCrew(cfg)
			crew.state.OpenPositions = []Position{{ID: "POS-1", Mint: "mint", Symbol: "TEST", EntryPrice: 100, CurrentPrice: 100, PeakPrice: tc.peak, SizeUSD: 10, RemainingFrac: 1, OpenedUnix: time.Now().Unix(), Paper: true}}
			crew.httpClient = &http.Client{Transport: walletTransport(func(*http.Request) (*http.Response, error) {
				return walletResponse(200, `{"pairs":[{"priceUsd":"`+tc.price+`"}]}`), nil
			})}
			crew.runRiskPass("live")
			st := crew.StateSnapshot()
			if len(st.OpenPositions) != 0 || len(st.ClosedTrades) != 1 || !strings.HasPrefix(st.ClosedTrades[0].Reason, tc.reason) {
				t.Fatalf("wrong paper outcome: %+v", st)
			}
		})
	}
}
