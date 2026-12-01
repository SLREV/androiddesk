package desk

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	rentTestMintToken   = "8J69rbLTzWWgUJziFY8jeu5tDwEPBwUz4pKBMr5rpump"
	rentTestMintToken2  = "9FCtZNTw99wDGQ7yMqyL3nMW53c15c8xAxfphnAEpump"
	rentTestMintFunded  = "569Mcff7sfW4C1JryZN67YUYjNfE6zMhX1Sx4co8pump"
	rentTestBlockhashB58 = "11111111111111111111111111111111"
)

// rentRPCStub answers the handful of Solana RPC methods a rent sweep needs.
type rentRPCStub struct {
	mu        sync.Mutex
	accounts  map[string][]map[string]any // programID -> getTokenAccountsByOwner rows
	sentTxs   []string
	simTxs    []string
	sentCalls int
	simCalls  int
	rpcCalls  map[string]int
}

func newRentRPCStub() *rentRPCStub {
	return &rentRPCStub{
		accounts: map[string][]map[string]any{},
		rpcCalls: map[string]int{},
	}
}

func (s *rentRPCStub) counts() (sent, sim int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sentCalls, s.simCalls
}

func (s *rentRPCStub) firstSentTx() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sentTxs) == 0 {
		return ""
	}
	return s.sentTxs[0]
}

func (s *rentRPCStub) addAccount(programID, account, mint string, amount, lamports uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts[programID] = append(s.accounts[programID], map[string]any{
		"pubkey": account,
		"account": map[string]any{
			"lamports": lamports,
			"data": map[string]any{
				"program": "spl-token",
				"parsed": map[string]any{
					"type": "account",
					"info": map[string]any{
						"mint":        mint,
						"state":       "initialized",
						"tokenAmount": map[string]any{"amount": u64str(amount), "decimals": 6},
					},
				},
			},
		},
	})
}

func u64str(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func (s *rentRPCStub) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.rpcCalls[req.Method]++
		s.mu.Unlock()

		var result any
		switch req.Method {
		case "getTokenAccountsByOwner":
			programID := ""
			if len(req.Params) > 1 {
				if m, ok := req.Params[1].(map[string]any); ok {
					programID, _ = m["programId"].(string)
				}
			}
			s.mu.Lock()
			rows := s.accounts[programID]
			s.mu.Unlock()
			if rows == nil {
				rows = []map[string]any{}
			}
			result = map[string]any{"value": rows}
		case "getLatestBlockhash":
			result = map[string]any{"value": map[string]any{"blockhash": rentTestBlockhashB58, "lastValidBlockHeight": 1000}}
		case "simulateTransaction":
			if len(req.Params) > 0 {
				if txB64, ok := req.Params[0].(string); ok {
					s.mu.Lock()
					s.simCalls++
					s.simTxs = append(s.simTxs, txB64)
					s.mu.Unlock()
				}
			}
			result = map[string]any{"value": map[string]any{"err": nil, "logs": []string{}}}
		case "sendTransaction":
			if len(req.Params) > 0 {
				if txB64, ok := req.Params[0].(string); ok {
					s.mu.Lock()
					s.sentCalls++
					s.sentTxs = append(s.sentTxs, txB64)
					s.mu.Unlock()
				}
			}
			result = "5j7s6NiJS3JAkvgkoc18WVAsiSaci2pxB2A6ueCJP4tprA2TFg9wSyTLeYouxPBJEMzJinENTkpA52YStRW5Dia7"
		case "getSignatureStatuses":
			result = map[string]any{"value": []map[string]any{{
				"slot": 1, "confirmations": 1, "err": nil, "confirmationStatus": "confirmed",
			}}}
		case "getBalance":
			result = map[string]any{"value": 30_000_000}
		default:
			result = nil
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func rentTestConfig(srvURL, privB58 string) *Config {
	return &Config{
		DataDir:             "/tmp",
		Mode:                "live",
		ExecutionMode:       "live",
		Paper:               false,
		LiveConfirm:         LiveConfirmPhrase,
		SolanaRPCURL:        srvURL,
		SolanaPrivateKey:    privB58,
		MaxLiveTradeUSD:     2.0,
		MinSolForGas:        0.02,
		SlippageBps:         150,
		TxConfirmTimeoutSec: 5,
		MaxPriceImpactPct:   5.0,
		MaxOpenPositions:    5,
		AutoCloseATA:        true,
	}
}

func TestBuildCloseAccountsTxSignsAndVerifies(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	w := NewWalletClient(&Config{SolanaPrivateKey: base58Encode(priv)})

	accounts := []TokenAccountInfo{
		{Account: rentTestMintFunded, Mint: rentTestMintToken, ProgramID: TokenProgramID, Amount: 0, Lamports: 2039280},
		{Account: rentTestMintToken2, Mint: rentTestMintToken2, ProgramID: Token2022ProgramID, Amount: 0, Lamports: 2039280},
	}
	raw, err := buildCloseAccountsTx(pub, accounts, make([]byte, 32))
	if err != nil {
		t.Fatalf("buildCloseAccountsTx: %v", err)
	}
	parsed, err := verifyCloseAccountsTx(raw, pub)
	if err != nil {
		t.Fatalf("verifyCloseAccountsTx: %v", err)
	}
	if len(parsed.Instructions) != 2 {
		t.Fatalf("expected 2 close instructions, got %d", len(parsed.Instructions))
	}

	signedB64, err := w.signCloseAccountsTx(raw)
	if err != nil {
		t.Fatalf("signCloseAccountsTx: %v", err)
	}
	signed := mustDecodeB64(t, signedB64)
	parsedSigned, err := parseSolanaTransaction(signed)
	if err != nil {
		t.Fatalf("parse signed: %v", err)
	}
	if !ed25519.Verify(pub, signed[parsedSigned.MsgOffset:], signed[parsedSigned.SigOffset:parsedSigned.SigOffset+64]) {
		t.Fatal("invalid ed25519 signature on close transaction")
	}

	// Funded accounts must never be closed.
	if _, err := buildCloseAccountsTx(pub, []TokenAccountInfo{{
		Account: rentTestMintFunded, ProgramID: TokenProgramID, Amount: 1,
	}}, make([]byte, 32)); err == nil {
		t.Fatal("expected funded account to be rejected")
	}
	// Disallowed program.
	if _, err := buildCloseAccountsTx(pub, []TokenAccountInfo{{
		Account: rentTestMintFunded, ProgramID: SystemProgramID, Amount: 0,
	}}, make([]byte, 32)); err == nil {
		t.Fatal("expected SystemProgram account to be rejected")
	}
}

func TestVerifyCloseAccountsTxRejectsForeignInstructions(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := buildCloseAccountsTx(pub, []TokenAccountInfo{{
		Account: rentTestMintFunded, ProgramID: TokenProgramID, Amount: 0, Lamports: 2039280,
	}}, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}

	// Tamper the CloseAccount opcode into SetAuthority (6).
	tampered := append([]byte(nil), raw...)
	last := len(tampered) - 1
	tampered[last] = 6
	if _, err := verifyCloseAccountsTx(tampered, pub); err == nil {
		t.Fatal("expected SetAuthority opcode to be rejected")
	}

	// Tamper the destination account index (must stay the wallet index 0). Layout of a close
	// instruction payload is [progIdx][3][acct][dest][owner][dataLen][opcode].
	tampered2 := append([]byte(nil), raw...)
	tampered2[len(tampered2)-4] = 1
	if _, err := verifyCloseAccountsTx(tampered2, pub); err == nil {
		t.Fatal("expected non-wallet destination to be rejected")
	}

	// Wrong fee payer.
	otherPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyCloseAccountsTx(raw, otherPub); err == nil {
		t.Fatal("expected foreign fee payer to be rejected")
	}
}

func TestReclaimRentClosesOnlyEmptyAccounts(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	stub := newRentRPCStub()
	stub.addAccount(TokenProgramID, base58Encode(otherKey(t)), rentTestMintToken, 0, 2039280)
	stub.addAccount(Token2022ProgramID, base58Encode(otherKey(t)), rentTestMintToken2, 0, 2039280)
	stub.addAccount(TokenProgramID, base58Encode(otherKey(t)), rentTestMintFunded, 5_000_000, 2039280)
	srv := stub.server(t)

	w := NewWalletClient(rentTestConfig(srv.URL, base58Encode(priv)))
	w.httpClient = srv.Client()

	accounts, err := w.ListTokenAccountsContext(context.Background(), w.PublicKey())
	if err != nil {
		t.Fatalf("ListTokenAccountsContext: %v", err)
	}
	if len(accounts) != 3 {
		t.Fatalf("expected 3 token accounts, got %d", len(accounts))
	}

	res, err := w.CloseTokenAccountsContext(context.Background(), accounts, true)
	if err != nil {
		t.Fatalf("CloseTokenAccountsContext: %v", err)
	}
	if res.Closed != 2 {
		t.Fatalf("expected 2 closed accounts, got %d (err=%s)", res.Closed, res.LastError)
	}
	if res.ReclaimedLamports != 2*2039280 {
		t.Fatalf("expected 4078560 lamports reclaimed, got %d", res.ReclaimedLamports)
	}
	sentCalls, simCalls := stub.counts()
	if len(res.Signatures) != 1 || sentCalls != 1 {
		t.Fatalf("expected exactly 1 broadcast close tx, got signatures=%v sent=%d", res.Signatures, sentCalls)
	}
	if simCalls != 1 {
		t.Fatalf("expected preflight simulation before broadcast, got %d", simCalls)
	}

	// The broadcast transaction must be a valid, wallet-signed close batch.
	sent := mustDecodeB64(t, stub.firstSentTx())
	parsed, err := verifyCloseAccountsTx(sent, ed25519.PublicKey(mustBase58(t, w.PublicKey())))
	if err != nil {
		t.Fatalf("broadcast tx failed verification: %v", err)
	}
	if len(parsed.Instructions) != 2 {
		t.Fatalf("expected 2 close instructions on chain, got %d", len(parsed.Instructions))
	}
	for _, ix := range parsed.Instructions {
		if parsed.StaticKeysB58[ix.AccountIndexes[1]] != w.PublicKey() {
			t.Fatalf("rent must be returned to the wallet, got %s", parsed.StaticKeysB58[ix.AccountIndexes[1]])
		}
	}
}

func TestReclaimRentSimulatesWhenNotArmed(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	stub := newRentRPCStub()
	stub.addAccount(TokenProgramID, base58Encode(otherKey(t)), rentTestMintToken, 0, 2039280)
	srv := stub.server(t)

	cfg := rentTestConfig(srv.URL, base58Encode(priv))
	cfg.ExecutionMode = "dryrun"
	w := NewWalletClient(cfg)
	w.httpClient = srv.Client()

	accounts, err := w.ListTokenAccountsContext(context.Background(), w.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	res, err := w.CloseTokenAccountsContext(context.Background(), accounts, false)
	if err != nil {
		t.Fatalf("dry run sweep: %v", err)
	}
	if res.Closed != 0 || res.Simulated != 1 {
		t.Fatalf("expected dry-run simulation only, got %+v", res)
	}
	if sent, _ := stub.counts(); sent != 0 {
		t.Fatalf("dry run must not broadcast, got %d sends", sent)
	}
}

func TestAutoCloseTokenAccountsForMint(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	stub := newRentRPCStub()
	stub.addAccount(TokenProgramID, base58Encode(otherKey(t)), rentTestMintToken, 0, 2039280)
	stub.addAccount(TokenProgramID, base58Encode(otherKey(t)), rentTestMintFunded, 77, 2039280)
	srv := stub.server(t)

	cfg := rentTestConfig(srv.URL, base58Encode(priv))
	cfg.DataDir = t.TempDir()
	crew := NewCrew(cfg)
	crew.wallet.httpClient = srv.Client()
	crew.httpClient = &http.Client{Transport: ghostOfflineTransport{}}

	crew.autoCloseTokenAccountsForMint(context.Background(), rentTestMintToken)
	if sent, _ := stub.counts(); sent != 1 {
		t.Fatalf("expected the empty ATA to be closed, got %d sends", sent)
	}
	sent := mustDecodeB64(t, stub.firstSentTx())
	parsed, err := verifyCloseAccountsTx(sent, ed25519.PublicKey(mustBase58(t, crew.wallet.PublicKey())))
	if err != nil || len(parsed.Instructions) != 1 {
		t.Fatalf("unexpected close tx: err=%v ixs=%d", err, len(parsed.Instructions))
	}

	// Opt-out keeps ATAs open.
	stub2 := newRentRPCStub()
	stub2.addAccount(TokenProgramID, base58Encode(otherKey(t)), rentTestMintToken, 0, 2039280)
	srv2 := stub2.server(t)
	cfg2 := rentTestConfig(srv2.URL, base58Encode(priv))
	cfg2.DataDir = t.TempDir()
	cfg2.AutoCloseATA = false
	crew2 := NewCrew(cfg2)
	crew2.wallet.httpClient = srv2.Client()
	crew2.httpClient = &http.Client{Transport: ghostOfflineTransport{}}
	crew2.autoCloseTokenAccountsForMint(context.Background(), rentTestMintToken)
	if sent, _ := stub2.counts(); sent != 0 {
		t.Fatalf("DESK_AUTO_CLOSE_ATA=false must not close anything, got %d sends", sent)
	}
}

func TestReclaimRentCrewActionLogsSweep(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	stub := newRentRPCStub()
	stub.addAccount(TokenProgramID, base58Encode(otherKey(t)), rentTestMintToken, 0, 2039280)
	stub.addAccount(Token2022ProgramID, base58Encode(otherKey(t)), rentTestMintToken2, 0, 2039280)
	srv := stub.server(t)

	cfg := rentTestConfig(srv.URL, base58Encode(priv))
	cfg.DataDir = t.TempDir()
	crew := NewCrew(cfg)
	crew.wallet.httpClient = srv.Client()
	crew.httpClient = &http.Client{Transport: ghostOfflineTransport{}}

	res, err := crew.ReclaimRent(context.Background())
	if err != nil {
		t.Fatalf("ReclaimRent: %v", err)
	}
	if res.Closed != 2 || res.ReclaimedSOL < 0.004 {
		t.Fatalf("unexpected reclaim result: %+v", res)
	}
	st := crew.StateSnapshot()
	found := false
	for _, l := range st.RecentLogs {
		if strings.Contains(l.Message, "KLAIM RENT") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a KLAIM RENT log entry, got %+v", st.RecentLogs)
	}
}

func otherKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func mustDecodeB64(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	return raw
}

func mustBase58(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base58Decode(s)
	if err != nil {
		t.Fatalf("base58Decode(%s): %v", s, err)
	}
	return b
}
