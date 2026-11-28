package desk

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type walletTransport func(*http.Request) (*http.Response, error)

func (f walletTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func walletResponse(status int, data string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data)), Header: make(http.Header)}
}

func TestLivePathsNeverSignOrSend(t *testing.T) {
	var calls atomic.Int32
	w := &WalletClient{cfg: &Config{ExecutionMode: "live", SolanaRPCURL: "https://rpc.invalid", SolanaPrivateKey: "key", LiveConfirm: LiveConfirmPhrase}, httpClient: &http.Client{Transport: walletTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, os.ErrPermission
	})}}
	if armed, _ := w.cfg.IsLiveExecutionArmed(); armed {
		t.Fatal("live execution unexpectedly armed")
	}
	if w.ExecuteBuy("mint", 1, true).Error == "" {
		t.Error("live buy permitted")
	}
	if w.ExecuteSell("mint", 1, true).Error == "" {
		t.Error("live sell permitted")
	}
	if w.swapTokens("a", "b", "10", true).Error == "" {
		t.Error("live swap permitted")
	}
	if _, err := w.signSolanaTx("tx"); err == nil {
		t.Error("blind signing permitted")
	}
	if _, err := w.SendTransaction("signed"); err == nil {
		t.Error("broadcast permitted")
	}
	if _, err := w.rpcCall("sendTransaction", []string{"signed"}); err == nil {
		t.Error("RPC broadcast permitted")
	}
	if calls.Load() != 0 {
		t.Fatal("a locked live path made a network request")
	}
}

func TestPrivateKeyMustMatchPublicKey(t *testing.T) {
	seed := bytes.Repeat([]byte{42}, ed25519.SeedSize)
	private := ed25519.NewKeyFromSeed(seed)
	if _, _, _, err := parseSolanaPrivateKey(base58Encode(private)); err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), private...)
	bad[63] ^= 1
	if _, _, _, err := parseSolanaPrivateKey(base58Encode(bad)); err == nil {
		t.Fatal("mismatched key accepted")
	}
	cfg := &Config{SolanaPrivateKey: base58Encode(private), SolanaPublicKey: base58Encode(bytes.Repeat([]byte{7}, 32))}
	if NewWalletClient(cfg).HasSigner() {
		t.Fatal("configured public key mismatch accepted")
	}
}

func TestQuoteValidation(t *testing.T) {
	valid := `{"inputMint":"a","outputMint":"b","inAmount":"100","outAmount":"200","otherAmountThreshold":"197","swapMode":"ExactIn","slippageBps":150}`
	cases := []struct {
		name, body string
		status     int
		valid      bool
	}{
		{"valid", valid, 200, true},
		{"wrong mint", strings.Replace(valid, `"outputMint":"b"`, `"outputMint":"c"`, 1), 200, false},
		{"wrong input", strings.Replace(valid, `"inAmount":"100"`, `"inAmount":"99"`, 1), 200, false},
		{"excessive slippage", strings.Replace(valid, `"otherAmountThreshold":"197"`, `"otherAmountThreshold":"190"`, 1), 200, false},
		{"wrong mode", strings.Replace(valid, `"ExactIn"`, `"ExactOut"`, 1), 200, false},
		{"missing threshold", `{"outAmount":"200"}`, 200, false},
		{"remote error", `{"error":"private-secret"}`, 500, false},
		{"oversized", strings.Repeat("x", maxWalletResponseBytes+1), 200, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := &WalletClient{cfg: &Config{SlippageBps: 150}, httpClient: &http.Client{Transport: walletTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("amount") != "100" {
					t.Error("wrong request")
				}
				return walletResponse(tc.status, tc.body), nil
			})}}
			_, _, err := w.GetJupiterQuote("a", "b", "100")
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
			if err != nil && strings.Contains(err.Error(), "private-secret") {
				t.Fatal("remote error leaked")
			}
		})
	}
	w := &WalletClient{cfg: &Config{SlippageBps: 501}}
	if _, _, err := w.GetJupiterQuote("a", "b", "100"); err == nil {
		t.Fatal("excessive slippage accepted")
	}
}

func TestSimulationFailsClosed(t *testing.T) {
	cases := []struct {
		result string
		ok     bool
	}{
		{`{"value":{"err":null,"logs":[]}}`, true},
		{`{"value":{"err":{"InstructionError":[0,"failure"]}}}`, false},
		{`{"value":{}}`, false},
		{`{"value":null}`, false},
		{`{}`, false},
	}
	for _, tc := range cases {
		w := &WalletClient{cfg: &Config{SolanaRPCURL: "https://rpc.invalid"}, httpClient: &http.Client{Transport: walletTransport(func(*http.Request) (*http.Response, error) {
			return walletResponse(200, `{"jsonrpc":"2.0","id":1,"result":`+tc.result+`}`), nil
		})}}
		ok, _, err := w.SimulateTransaction("tx")
		if ok != tc.ok || (err == nil) != tc.ok {
			t.Fatalf("result=%s ok=%v err=%v", tc.result, ok, err)
		}
	}
}

func TestSellFractionDoesNotRoundUpToWholeBalance(t *testing.T) {
	var calls atomic.Int32
	w := &WalletClient{cfg: &Config{SolanaRPCURL: "https://rpc.invalid"}, pubKeyB58: "owner", httpClient: &http.Client{Transport: walletTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return walletResponse(200, `{"jsonrpc":"2.0","id":1,"result":{"value":[{"account":{"data":{"parsed":{"info":{"tokenAmount":{"amount":"1"}}}}}}]}}`), nil
	})}}
	for _, frac := range []float64{0, -1, 1.01, math.NaN(), math.Inf(1)} {
		if w.ExecuteSell("mint", frac, false).Error == "" {
			t.Errorf("invalid fraction accepted: %v", frac)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid fraction reached the network")
	}
	if w.ExecuteSell("mint", 0.5, false).Error == "" {
		t.Fatal("zero fractional amount accepted")
	}
	if calls.Load() != 1 {
		t.Fatal("zero fraction should stop before quote")
	}
}

func TestStopDuringDryRunPreventsPosition(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	cfg := &Config{DataDir: t.TempDir(), ExecutionMode: "dryrun", Paper: true, Mode: "live", SolanaRPCURL: "https://rpc.invalid", SolanaPublicKey: "owner", SlippageBps: 150}
	crew := NewCrew(cfg)
	crew.wallet.httpClient = &http.Client{Timeout: 5 * time.Second, Transport: walletTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Host, "dexscreener"):
			return walletResponse(200, `{"pairs":[{"priceUsd":"150"}]}`), nil
		case strings.HasSuffix(r.URL.Path, "/quote"):
			q := r.URL.Query()
			return walletResponse(200, fmt.Sprintf(`{"inputMint":%q,"outputMint":%q,"inAmount":%q,"outAmount":"200","otherAmountThreshold":"197","swapMode":"ExactIn","slippageBps":150}`, q.Get("inputMint"), q.Get("outputMint"), q.Get("amount"))), nil
		case strings.HasSuffix(r.URL.Path, "/swap"):
			return walletResponse(200, `{"swapTransaction":"tx"}`), nil
		default:
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Method != "simulateTransaction" {
				t.Errorf("unexpected RPC %s", req.Method)
			}
			close(started)
			<-release
			return walletResponse(200, `{"jsonrpc":"2.0","id":1,"result":{"value":{"err":null}}}`), nil
		}
	})}
	cfg.JupiterSwapURL = "https://example.invalid/swap"
	done := make(chan struct{})
	go func() { crew.runExecutor(TokenCandidate{Mint: "testmint", Symbol: "TEST", PriceUSD: 1}); close(done) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("simulation did not start")
	}
	if err := crew.TriggerStop("test"); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("executor stuck")
	}
	if got := len(crew.StateSnapshot().OpenPositions); got != 0 {
		t.Fatalf("opened %d positions after STOP", got)
	}
}

func TestInvalidBuyDoesNotContactNetwork(t *testing.T) {
	var calls atomic.Int32
	w := &WalletClient{cfg: &Config{SolanaRPCURL: "https://rpc.invalid"}, pubKeyB58: "owner", httpClient: &http.Client{Transport: walletTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, os.ErrPermission
	})}}
	for _, amount := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		if w.ExecuteBuy("mint", amount, false).Error == "" {
			t.Errorf("invalid amount accepted: %v", amount)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid amount reached the network")
	}
}

func TestRPCFailuresAndInvalidBalancesFailClosed(t *testing.T) {
	cases := []struct {
		status   int
		response string
	}{
		{500, `{"jsonrpc":"2.0","id":1,"result":{"value":{"err":null}}}`},
		{200, `{"jsonrpc":"2.0","id":2,"result":{"value":{"err":null}}}`},
		{200, `{"jsonrpc":"2.0","id":1,"result":null}`},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"private-secret"}}`},
	}
	for _, tc := range cases {
		w := &WalletClient{cfg: &Config{SolanaRPCURL: "https://rpc.invalid"}, httpClient: &http.Client{Transport: walletTransport(func(*http.Request) (*http.Response, error) {
			return walletResponse(tc.status, tc.response), nil
		})}}
		_, _, err := w.SimulateTransaction("tx")
		if err == nil {
			t.Fatalf("accepted invalid RPC response %s", tc.response)
		}
		if strings.Contains(err.Error(), "private-secret") {
			t.Fatal("RPC error leaked sensitive data")
		}
	}
	for _, amounts := range [][]string{{"invalid"}, {"18446744073709551615", "1"}} {
		accounts := make([]string, 0, len(amounts))
		for _, amount := range amounts {
			accounts = append(accounts, fmt.Sprintf(`{"account":{"data":{"parsed":{"info":{"tokenAmount":{"amount":%q}}}}}}`, amount))
		}
		body := `{"jsonrpc":"2.0","id":1,"result":{"value":[` + strings.Join(accounts, ",") + `]}}`
		w := &WalletClient{cfg: &Config{SolanaRPCURL: "https://rpc.invalid"}, httpClient: &http.Client{Transport: walletTransport(func(*http.Request) (*http.Response, error) {
			return walletResponse(200, body), nil
		})}}
		if _, err := w.GetTokenBalanceRaw("owner", "mint"); err == nil {
			t.Fatal("invalid or overflowing balance accepted")
		}
	}
}
