package desk

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func buildTestSolanaTx(t *testing.T, versioned bool, feePayer ed25519.PublicKey, programs []string, ixs []struct {
	progIdx byte
	data    []byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	// 1 signature slot (64 zero bytes)
	buf.WriteByte(1)
	buf.Write(make([]byte, 64))

	if versioned {
		buf.WriteByte(0x80) // v0 version prefix
	}
	// Message header: numReqSigs=1, numROSigned=0, numROUnsigned=len(programs)
	buf.WriteByte(1)
	buf.WriteByte(0)
	buf.WriteByte(byte(len(programs)))

	// Static account keys: [feePayer, programs...]
	totalKeys := 1 + len(programs)
	buf.WriteByte(byte(totalKeys))
	buf.Write(feePayer)
	for _, p := range programs {
		k, err := base58Decode(p)
		if err != nil || len(k) != 32 {
			t.Fatalf("bad test program key %s: %v len=%d", p, err, len(k))
		}
		buf.Write(k)
	}

	// Recent blockhash (32 bytes)
	buf.Write(bytes.Repeat([]byte{0x42}, 32))

	// Instructions
	buf.WriteByte(byte(len(ixs)))
	for _, ix := range ixs {
		buf.WriteByte(ix.progIdx)
		buf.WriteByte(1) // 1 account index
		buf.WriteByte(0) // fee payer index
		buf.WriteByte(byte(len(ix.data)))
		buf.Write(ix.data)
	}

	if versioned {
		// 0 address table lookups
		buf.WriteByte(0)
	}
	return buf.Bytes()
}

func makeSystemTransferData(lamports uint64) []byte {
	b := make([]byte, 12)
	binary.LittleEndian.PutUint32(b[0:4], 2) // SystemProgram::Transfer
	binary.LittleEndian.PutUint64(b[4:12], lamports)
	return b
}

func TestSolanaTxParserAndVerification(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	otherPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	w := NewWalletClient(&Config{SolanaPrivateKey: base58Encode(priv)})
	progs := []string{ComputeBudgetProgramID, SystemProgramID, JupiterV6ProgramID}

	for _, versioned := range []bool{false, true} {
		raw := buildTestSolanaTx(t, versioned, pub, progs, []struct {
			progIdx byte
			data    []byte
		}{
			{progIdx: 1, data: []byte{2, 100, 0, 0, 0}},              // ComputeBudget
			{progIdx: 2, data: makeSystemTransferData(100_000_000)}, // 0.1 SOL transfer
			{progIdx: 3, data: []byte{0xe5, 0x17, 0xcb, 0x97}},      // Jupiter v6 route
		})

		signedB64, err := w.verifyAndSignSolanaTx(base64.StdEncoding.EncodeToString(raw), 100_000_000)
		if err != nil {
			t.Fatalf("versioned=%v valid tx rejected: %v", versioned, err)
		}
		signedRaw, err := base64.StdEncoding.DecodeString(signedB64)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parseSolanaTransaction(signedRaw)
		if err != nil {
			t.Fatal(err)
		}
		sig := signedRaw[parsed.SigOffset : parsed.SigOffset+64]
		if !ed25519.Verify(pub, signedRaw[parsed.MsgOffset:], sig) {
			t.Fatalf("versioned=%v ed25519 signature invalid", versioned)
		}

		// Exceeding SOL cap must be rejected.
		if _, err := w.verifyAndSignSolanaTx(base64.StdEncoding.EncodeToString(raw), 10_000_000); err == nil {
			t.Fatalf("versioned=%v expected SOL outflow cap rejection", versioned)
		}
	}

	// Wrong fee payer must be rejected.
	wrongPayer := buildTestSolanaTx(t, true, otherPub, progs, []struct {
		progIdx byte
		data    []byte
	}{{progIdx: 3, data: []byte{1, 2, 3, 4}}})
	if _, err := w.verifyAndSignSolanaTx(base64.StdEncoding.EncodeToString(wrongPayer), 0); err == nil {
		t.Fatal("wrong fee payer should be rejected")
	}

	// Missing Jupiter v6 instruction must be rejected.
	noJup := buildTestSolanaTx(t, true, pub, []string{SystemProgramID}, []struct {
		progIdx byte
		data    []byte
	}{{progIdx: 1, data: makeSystemTransferData(1000)}})
	if _, err := w.verifyAndSignSolanaTx(base64.StdEncoding.EncodeToString(noJup), 1000); err == nil {
		t.Fatal("tx without Jupiter v6 must be rejected")
	}

	// Disallowed program must be rejected.
	badProg := base58Encode(otherPub)
	disallowed := buildTestSolanaTx(t, true, pub, []string{JupiterV6ProgramID, badProg}, []struct {
		progIdx byte
		data    []byte
	}{
		{progIdx: 1, data: []byte{1, 2, 3, 4}},
		{progIdx: 2, data: []byte{9, 9}},
	})
	if _, err := w.verifyAndSignSolanaTx(base64.StdEncoding.EncodeToString(disallowed), 0); err == nil {
		t.Fatal("disallowed program must be rejected")
	}

	// Disallowed SystemProgram opcode (TransferWithSeed = 11) must be rejected.
	badSysData := make([]byte, 12)
	binary.LittleEndian.PutUint32(badSysData[0:4], 11)
	badSys := buildTestSolanaTx(t, true, pub, []string{SystemProgramID, JupiterV6ProgramID}, []struct {
		progIdx byte
		data    []byte
	}{
		{progIdx: 1, data: badSysData},
		{progIdx: 2, data: []byte{1, 2, 3, 4}},
	})
	if _, err := w.verifyAndSignSolanaTx(base64.StdEncoding.EncodeToString(badSys), 0); err == nil {
		t.Fatal("SystemProgram TransferWithSeed must be rejected")
	}

	// SPL SetAuthority (opcode 6) must be rejected.
	badTok := buildTestSolanaTx(t, true, pub, []string{TokenProgramID, JupiterV6ProgramID}, []struct {
		progIdx byte
		data    []byte
	}{
		{progIdx: 1, data: []byte{6, 0, 0}},
		{progIdx: 2, data: []byte{1, 2, 3, 4}},
	})
	if _, err := w.verifyAndSignSolanaTx(base64.StdEncoding.EncodeToString(badTok), 0); err == nil {
		t.Fatal("SPL SetAuthority must be rejected")
	}

	// Trailing garbage bytes must be rejected.
	validRaw := buildTestSolanaTx(t, true, pub, []string{JupiterV6ProgramID}, []struct {
		progIdx byte
		data    []byte
	}{{progIdx: 1, data: []byte{1, 2, 3, 4}}})
	trailing := append(append([]byte(nil), validRaw...), 0xff)
	if _, err := w.verifyAndSignSolanaTx(base64.StdEncoding.EncodeToString(trailing), 0); err == nil {
		t.Fatal("trailing bytes must be rejected")
	}
}

func TestLiveExecutionMultiLayerArming(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	base := &Config{
		ExecutionMode:    "live",
		LiveConfirm:      LiveConfirmPhrase,
		Mode:             "live",
		SolanaRPCURL:     "https://mainnet.helius-rpc.com/?api-key=test-key",
		SolanaPrivateKey: base58Encode(priv),
		MaxLiveTradeUSD:  2.0,
		MinSolForGas:     0.02,
	}
	if armed, reason := base.IsLiveExecutionArmed(); !armed {
		t.Fatalf("expected armed with all 6 conditions satisfied, got reason=%q", reason)
	}

	unarmedCases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"wrong_exec", func(c *Config) { c.ExecutionMode = "paper" }},
		{"missing_confirm", func(c *Config) { c.LiveConfirm = "" }},
		{"demo_mode", func(c *Config) { c.Mode = "demo" }},
		{"http_rpc", func(c *Config) { c.SolanaRPCURL = "http://127.0.0.1:8899" }},
		{"bad_privkey", func(c *Config) { c.SolanaPrivateKey = "invalid" }},
		{"zero_cap", func(c *Config) { c.MaxLiveTradeUSD = 0 }},
		{"tiny_gas", func(c *Config) { c.MinSolForGas = 0.001 }},
	}
	for _, tc := range unarmedCases {
		cp := *base
		tc.mutate(&cp)
		if armed, _ := cp.IsLiveExecutionArmed(); armed {
			t.Fatalf("case %s should NOT be armed", tc.name)
		}
	}
}

func TestOnChainSafetyAndRugCheckEnrichment(t *testing.T) {
	var mintOwner atomic.Value
	mintOwner.Store(TokenProgramID)
	var mintAuth atomic.Value
	mintAuth.Store("")
	var lpBurned atomic.Int64
	lpBurned.Store(98)

	rpcSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		owner := mintOwner.Load().(string)
		ma := mintAuth.Load().(string)
		maJSON := "null"
		if ma != "" {
			maJSON = `"` + ma + `"`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":{"owner":"` + owner + `","data":{"program":"spl-token","parsed":{"type":"mint","info":{"mintAuthority":` + maJSON + `,"freezeAuthority":null,"supply":"1000000000000","decimals":6}}}}}}`))
	}))
	defer rpcSrv.Close()

	rugSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/tokens/") || !strings.HasSuffix(r.URL.Path, "/report") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		burned := lpBurned.Load()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rugged":         false,
			"creator":        "CreatorWallet111111111111111111111111111111",
			"creatorBalance": 10000000000, // 1% of supply
			"markets": []map[string]any{
				{"pubkey": "AmmPool111111111111111111111111111111111111", "lp": map[string]any{"lpBurnedPct": float64(burned)}},
			},
			"topHolders": []map[string]any{
				{"address": "AmmPool111111111111111111111111111111111111", "owner": "AmmPool111111111111111111111111111111111111", "pct": 45.0, "insider": false},
				{"address": "Holder1111111111111111111111111111111111111", "owner": "Holder1111111111111111111111111111111111111", "pct": 8.5, "insider": false},
				{"address": "Holder2222222222222222222222222222222222222", "owner": "Holder2222222222222222222222222222222222222", "pct": 6.5, "insider": true},
			},
		})
	}))
	defer rugSrv.Close()

	cfg := &Config{
		DataDir:         t.TempDir(),
		SolanaRPCURL:    rpcSrv.URL,
		RugCheckBaseURL: rugSrv.URL,
	}
	crew := NewCrew(cfg)
	crew.wallet.httpClient = rpcSrv.Client()
	crew.httpClient = rugSrv.Client()

	cand := TokenCandidate{
		Mint:         UsdcMint,
		Symbol:       "SAFE",
		PriceUSD:     0.01,
		LiquidityUSD: 90000,
		VolumeH1USD:  70000,
		ChangeH1Pct:  18,
	}
	if err := crew.enrichTokenSafetyContext(context.Background(), &cand); err != nil {
		t.Fatalf("enrichment failed: %v", err)
	}
	if !cand.DataComplete || !cand.MintRevoked || !cand.FreezeRevoked || !cand.LPSafe || cand.Top10Pct != 15.0 || cand.DevPct != 1.0 || cand.BundledPct != 6.5 {
		t.Fatalf("unexpected enriched safety fields: %+v", cand)
	}
	if ok, reason := runFilter(cand); !ok {
		t.Fatalf("safe enriched candidate should pass filter, got %s", reason)
	}

	// Token-2022 mint must fail closed.
	mintOwner.Store(Token2022ProgramID)
	cand2 := cand
	if err := crew.enrichTokenSafetyContext(context.Background(), &cand2); err == nil || cand2.DataComplete {
		t.Fatal("Token-2022 mint should fail closed")
	}

	// Non-revoked mint authority must fail rule #2.
	mintOwner.Store(TokenProgramID)
	mintAuth.Store("ActiveMintAuth11111111111111111111111111111")
	cand3 := cand
	if err := crew.enrichTokenSafetyContext(context.Background(), &cand3); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if ok, _ := runFilter(cand3); ok {
		t.Fatal("active mint authority must be rejected by filter")
	}

	// Low LP burn/lock must fail rule #3.
	mintAuth.Store("")
	lpBurned.Store(40)
	cand4 := cand
	if err := crew.enrichTokenSafetyContext(context.Background(), &cand4); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if ok, _ := runFilter(cand4); ok {
		t.Fatal("low LP lock must be rejected by filter")
	}
}

func TestLiveSwapBuyTakeHalfAndClosePipeline(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	var tokenBalRaw atomic.Uint64
	var sentCount atomic.Int32
	var quoteImpact atomic.Value
	quoteImpact.Store("0.8")

	var swapB64 atomic.Value
	setSwapTx := func(solOut uint64) {
		ixs := []struct {
			progIdx byte
			data    []byte
		}{
			{progIdx: 2, data: []byte{0xe5, 0x17, 0xcb, 0x97}},
		}
		if solOut > 0 {
			ixs = append([]struct {
				progIdx byte
				data    []byte
			}{{progIdx: 1, data: makeSystemTransferData(solOut)}}, ixs...)
		}
		raw := buildTestSolanaTx(t, true, pub, []string{SystemProgramID, JupiterV6ProgramID}, ixs)
		swapB64.Store(base64.StdEncoding.EncodeToString(raw))
	}
	setSwapTx(10_000_000)

	mockSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/quote":
			q := r.URL.Query()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"inputMint":      q.Get("inputMint"),
				"outputMint":     q.Get("outputMint"),
				"inAmount":       q.Get("amount"),
				"outAmount":      "5000000",
				"priceImpactPct": quoteImpact.Load().(string),
			})
		case "/swap":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"swapTransaction": swapB64.Load().(string),
			})
		case "/rpc":
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "getBalance":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":500000000}}`)) // 0.5 SOL
			case "getTokenAccountsByOwner":
				bal := tokenBalRaw.Load()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result": map[string]any{
						"value": []map[string]any{
							{"account": map[string]any{"data": map[string]any{"parsed": map[string]any{"info": map[string]any{"tokenAmount": map[string]any{"amount": uintToStr(bal)}}}}}},
						},
					},
				})
			case "simulateTransaction":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":{"err":null,"logs":["Program JUP6... success"]}}}`))
			case "sendTransaction":
				n := sentCount.Add(1)
				if n == 1 {
					tokenBalRaw.Store(5000000) // buy filled
				} else if n == 2 {
					tokenBalRaw.Store(2500000) // take-half filled
				} else {
					tokenBalRaw.Store(0) // full exit filled
				}
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"}`))
			case "getSignatureStatuses":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":[{"err":null,"confirmationStatus":"confirmed"}]}}`))
			default:
				http.Error(w, "unknown rpc method", http.StatusBadRequest)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSrv.Close()

	cfg := &Config{
		DataDir:             t.TempDir(),
		Mode:                "live",
		ExecutionMode:       "live",
		Paper:               false,
		LiveConfirm:         LiveConfirmPhrase,
		SolanaRPCURL:        mockSrv.URL + "/rpc",
		SolanaPrivateKey:    base58Encode(priv),
		JupiterSwapURL:      mockSrv.URL + "/swap",
		MaxLiveTradeUSD:     2.0,
		MinSolForGas:        0.02,
		SlippageBps:         150,
		TxConfirmTimeoutSec: 15,
		MaxPriceImpactPct:   5.0,
	}
	crew := NewCrew(cfg)
	crew.wallet.httpClient = mockSrv.Client()
	crew.wallet.quoteURL = mockSrv.URL + "/quote"
	crew.wallet.pollInterval = 5 * time.Millisecond
	crew.httpClient = mockSrv.Client()

	// 1. Price impact above limit must be rejected before swap.
	quoteImpact.Store("12.5")
	if _, _, err := crew.wallet.GetJupiterQuoteContext(context.Background(), SolMint, UsdcMint, "1000000"); err == nil {
		t.Fatal("excessive price impact should be rejected")
	}
	quoteImpact.Store("0.8")

	// 2. Live BUY via Executor.
	cand := TokenCandidate{
		Mint:         UsdcMint,
		Symbol:       "LIVECOIN",
		PriceUSD:     0.01,
		LiquidityUSD: 95000,
		VolumeH1USD:  80000,
		ChangeH1Pct:  15,
		Score:        88,
		DataComplete: true,
	}
	crew.runExecutor(context.Background(), cand)
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 1 || st.OpenPositions[0].Paper || st.OpenPositions[0].TokenRawAmount != 5000000 || st.OpenPositions[0].TxSig == "" {
		t.Fatalf("expected 1 confirmed live position, got %+v", st.OpenPositions)
	}
	if st.OpenPositions[0].SizeUSD != 2.0 {
		t.Fatalf("expected size capped to MaxLiveTradeUSD=2.0, got %v", st.OpenPositions[0].SizeUSD)
	}

	// 3. Live TAKE-HALF via Risk pass (+120% gain).
	setSwapTx(0) // sell transaction must not send SOL out
	crew.mu.Lock()
	crew.state.OpenPositions[0].CurrentPrice = 0.022
	crew.state.OpenPositions[0].PeakPrice = 0.022
	crew.mu.Unlock()

	crew.runRiskPass(context.Background(), "demo")
	st = crew.StateSnapshot()
	if len(st.OpenPositions) != 1 || !st.OpenPositions[0].TookHalf || st.OpenPositions[0].RemainingFrac != 0.5 || st.OpenPositions[0].TokenRawAmount != 2500000 {
		t.Fatalf("expected live take-half applied, got %+v", st.OpenPositions)
	}

	// 4. Live manual CLOSE via ClosePosition.
	trade, err := crew.ClosePosition(context.Background(), st.OpenPositions[0].ID)
	if err != nil {
		t.Fatalf("ClosePosition failed: %v", err)
	}
	if trade.Paper || trade.TxSig == "" || trade.Reason != "manual_close" {
		t.Fatalf("unexpected closed live trade: %+v", trade)
	}
	if len(crew.StateSnapshot().OpenPositions) != 0 {
		t.Fatal("expected 0 open positions after manual live close")
	}
}

func uintToStr(v uint64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestLLMGateVetoAndDashboardEndpoints(t *testing.T) {
	var llmReply atomic.Value
	llmReply.Store(`{"verdict":"AVOID","confidence":91,"score_delta":-12,"summary":"Suspicious volume spike."}`)

	llmSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": llmReply.Load().(string)}},
			},
		})
	}))
	defer llmSrv.Close()

	cfg := &Config{
		DataDir:         t.TempDir(),
		Bind:            "127.0.0.1",
		Port:            0,
		Mode:            "demo",
		ExecutionMode:   "paper",
		Paper:           true,
		LLMEnabled:      true,
		LLMProvider:     "openai-compatible",
		LLMGate:         "veto",
		LLMBaseURL:      llmSrv.URL + "/v1",
		LLMModel:        "gpt-4o-mini",
		LLMAPIKey:       "test-key",
		GrokCooldownSec: 0,
	}
	crew := NewCrew(cfg)
	crew.httpClient = llmSrv.Client()

	cand := TokenCandidate{Symbol: "RISKY", Score: 78, LiquidityUSD: 85000, VolumeH1USD: 60000, ChangeH1Pct: 20}
	// 1. Veto mode rejects AVOID verdict.
	gated := crew.applyLLMGateContext(context.Background(), false, []TokenCandidate{cand}, []TokenCandidate{cand})
	if len(gated) != 0 {
		t.Fatalf("expected AVOID candidate vetoed, got %d", len(gated))
	}

	// 2. Veto mode approves BUY with bounded ScoreDelta (+5 max).
	llmReply.Store("```json\n{\"verdict\":\"BUY\",\"confidence\":85,\"score_delta\":20,\"summary\":\"Healthy liquidity.\"}\n```")
	gated = crew.applyLLMGateContext(context.Background(), false, []TokenCandidate{cand}, []TokenCandidate{cand})
	if len(gated) != 1 || gated[0].Score != 83 {
		t.Fatalf("expected approved candidate with clamped +5 delta (78->83), got %+v", gated)
	}

	// 3. Dashboard /api/llm/test and /api/wallet endpoints work cleanly.
	server := NewServer(cfg, crew)
	address, err := server.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()

	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + u.Host
	client := &http.Client{Timeout: 5 * time.Second}
	cookie := &http.Cookie{Name: "desk_token", Value: server.Token()}

	llmReply.Store("OK")
	reqTest, _ := http.NewRequest(http.MethodPost, baseURL+"/api/llm/test", strings.NewReader("{}"))
	reqTest.AddCookie(cookie)
	reqTest.Header.Set("X-Desk-CSRF", "1")
	resp, err := client.Do(reqTest)
	if err != nil {
		t.Fatal(err)
	}
	var llmRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&llmRes)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || llmRes["ok"] != true || llmRes["reply"] != "OK" {
		t.Fatalf("unexpected /api/llm/test response status=%d body=%+v", resp.StatusCode, llmRes)
	}

	reqWallet, _ := http.NewRequest(http.MethodGet, baseURL+"/api/wallet", nil)
	reqWallet.AddCookie(cookie)
	resp, err = client.Do(reqWallet)
	if err != nil {
		t.Fatal(err)
	}
	var walletRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&walletRes)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || walletRes["ok"] != true {
		t.Fatalf("unexpected /api/wallet response status=%d body=%+v", resp.StatusCode, walletRes)
	}
}

func TestWIBTimezoneHelpers(t *testing.T) {
	iso := nowISO()
	if !strings.HasSuffix(iso, "+07:00") {
		t.Fatalf("expected WIB +07:00 RFC3339 timestamp, got %q", iso)
	}
	clock := nowWIBClock()
	if !strings.HasSuffix(clock, " WIB") || len(clock) != len("15:04:05 WIB") {
		t.Fatalf("unexpected WIB clock format: %q", clock)
	}
	if today := todayWIB(); today != nowWIB().Format("2006-01-02") {
		t.Fatalf("todayWIB mismatch: %q", today)
	}
	got := formatWIBTimestamp("2026-05-01T10:15:30Z")
	if got != "01 May 2026 17:15:30 WIB" {
		t.Fatalf("expected 01 May 2026 17:15:30 WIB, got %q", got)
	}
}

func TestParseSolanaPrivateKeyMultiFormats(t *testing.T) {
	seed := bytes.Repeat([]byte{0x42}, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	expectedPub := base58Encode(priv.Public().(ed25519.PublicKey))

	// Build comma-separated & JSON array representations.
	parts := make([]string, len(priv))
	for i, b := range priv {
		parts[i] = strconv.Itoa(int(b))
	}
	comma := strings.Join(parts, ",")
	jsonArr := "[" + comma + "]"

	cases := map[string]string{
		"base58_64":       base58Encode(priv),
		"base58_32":       base58Encode(seed),
		"json_array":      jsonArr,
		"json_quoted":     `"` + jsonArr + `"`,
		"comma_separated": comma,
		"hex_128":         hex.EncodeToString(priv),
		"hex_64_prefixed": "0x" + hex.EncodeToString(seed),
	}
	for name, raw := range cases {
		parsedPriv, parsedPub, gotPubB58, err := parseSolanaPrivateKey(raw)
		if err != nil {
			t.Fatalf("%s: unexpected parse error: %v", name, err)
		}
		if len(parsedPriv) != ed25519.PrivateKeySize || len(parsedPub) != ed25519.PublicKeySize {
			t.Fatalf("%s: unexpected key lengths priv=%d pub=%d", name, len(parsedPriv), len(parsedPub))
		}
		if gotPubB58 != expectedPub {
			t.Fatalf("%s: pubkey mismatch got=%s want=%s", name, gotPubB58, expectedPub)
		}
	}
}

func TestSyncWalletBalanceAndLiveUIState(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{0x33}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	mockSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "getBalance" {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":1500000000}}`)) // 1.5 SOL
			return
		}
		http.Error(w, "unknown method", http.StatusBadRequest)
	}))
	defer mockSrv.Close()

	cfg := &Config{
		DataDir:             t.TempDir(),
		Bind:                "127.0.0.1",
		Port:                0,
		Mode:                "live",
		ExecutionMode:       "live",
		Paper:               false,
		LiveConfirm:         LiveConfirmPhrase,
		SolanaRPCURL:        mockSrv.URL + "/rpc",
		SolanaPrivateKey:    base58Encode(priv),
		MaxLiveTradeUSD:     2.0,
		MinSolForGas:        0.02,
		SlippageBps:         150,
		TxConfirmTimeoutSec: 15,
	}
	crew := NewCrew(cfg)
	crew.wallet.httpClient = mockSrv.Client()
	crew.httpClient = mockSrv.Client()

	crew.syncWalletBalanceContext(context.Background())
	st := crew.StateSnapshot()
	if !st.WalletSynced {
		t.Fatalf("expected WalletSynced=true, err=%q", st.WalletBalanceErr)
	}
	if st.WalletPubKey != base58Encode(pub) || !st.WalletHasSigner {
		t.Fatalf("unexpected wallet identity pub=%q hasSigner=%v", st.WalletPubKey, st.WalletHasSigner)
	}
	if st.WalletSolBalance != 1.5 {
		t.Fatalf("expected 1.5 SOL, got %v", st.WalletSolBalance)
	}
	if st.WalletBalanceUSD != round2(1.5*st.WalletSolPriceUSD) || st.LiveEquityUSD != st.WalletBalanceUSD {
		t.Fatalf("expected LiveEquityUSD=%v, got %v", st.WalletBalanceUSD, st.LiveEquityUSD)
	}
	if !strings.HasSuffix(st.WalletSyncedAt, " WIB") {
		t.Fatalf("expected WIB synced timestamp, got %q", st.WalletSyncedAt)
	}

	server := NewServer(cfg, crew)
	ui := server.buildUIState(st)
	if ui["wallet_synced"] != true || ui["wallet_sol_balance"] != 1.5 {
		t.Fatalf("missing synced wallet fields in buildUIState: %+v", ui)
	}
	if sTime, _ := ui["server_time_wib"].(string); !strings.HasSuffix(sTime, " WIB") {
		t.Fatalf("expected server_time_wib in buildUIState, got %q", sTime)
	}
	if logs, ok := ui["logs"].([]map[string]any); ok && len(logs) > 0 {
		if ts, _ := logs[0]["hhmm"].(string); len(ts) != len("15:04:05") {
			t.Fatalf("expected full HH:MM:SS log time, got %q", ts)
		}
	}
}

func TestLiveExecutorSizesFromRealWalletBalance(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{0x55}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	ixs := []struct {
		progIdx byte
		data    []byte
	}{
		{progIdx: 1, data: makeSystemTransferData(5_000_000)},
		{progIdx: 2, data: []byte{0xe5, 0x17, 0xcb, 0x97}},
	}
	swapB64 := base64.StdEncoding.EncodeToString(buildTestSolanaTx(t, true, pub, []string{SystemProgramID, JupiterV6ProgramID}, ixs))

	var sent atomic.Int32
	mockSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/quote":
			q := r.URL.Query()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"inputMint":      q.Get("inputMint"),
				"outputMint":     q.Get("outputMint"),
				"inAmount":       q.Get("amount"),
				"outAmount":      "1000000",
				"priceImpactPct": "0.5",
			})
		case "/swap":
			_ = json.NewEncoder(w).Encode(map[string]any{"swapTransaction": swapB64})
		case "/rpc":
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "getBalance":
				// 0.10 SOL total -> 0.08 SOL spendable above 0.02 gas reserve (~$12 @ $150/SOL).
				// 8% of $15 live equity = $1.20 (NOT 8% of $150 paper = $12.00!).
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":100000000}}`))
			case "getTokenAccountsByOwner":
				bal := uint64(0)
				if sent.Load() > 0 {
					bal = 1000000
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": 1,
					"result": map[string]any{
						"value": []map[string]any{
							{"account": map[string]any{"data": map[string]any{"parsed": map[string]any{"info": map[string]any{"tokenAmount": map[string]any{"amount": uintToStr(bal)}}}}}},
						},
					},
				})
			case "simulateTransaction":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":{"err":null,"logs":[]}}}`))
			case "sendTransaction":
				sent.Add(1)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"}`))
			case "getSignatureStatuses":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":[{"err":null,"confirmationStatus":"confirmed"}]}}`))
			}
		}
	}))
	defer mockSrv.Close()

	cfg := &Config{
		DataDir:             t.TempDir(),
		Mode:                "live",
		ExecutionMode:       "live",
		Paper:               false,
		LiveConfirm:         LiveConfirmPhrase,
		SolanaRPCURL:        mockSrv.URL + "/rpc",
		SolanaPrivateKey:    base58Encode(priv),
		JupiterSwapURL:      mockSrv.URL + "/swap",
		MaxLiveTradeUSD:     50.0, // High cap so sizing comes from 8% of real wallet equity
		MinSolForGas:        0.02,
		SlippageBps:         150,
		TxConfirmTimeoutSec: 15,
		MaxPriceImpactPct:   5.0,
	}
	crew := NewCrew(cfg)
	crew.wallet.httpClient = mockSrv.Client()
	crew.wallet.quoteURL = mockSrv.URL + "/quote"
	crew.wallet.pollInterval = 5 * time.Millisecond
	crew.httpClient = mockSrv.Client()

	crew.runExecutor(context.Background(), TokenCandidate{
		Mint:         UsdcMint,
		Symbol:       "REALSIZE",
		PriceUSD:     0.01,
		LiquidityUSD: 90000,
		VolumeH1USD:  70000,
		ChangeH1Pct:  12,
		Score:        85,
		DataComplete: true,
	})
	st := crew.StateSnapshot()
	if len(st.OpenPositions) != 1 {
		t.Fatalf("expected 1 live position, got %d (logs: %+v)", len(st.OpenPositions), st.RecentLogs)
	}
	// Real wallet has 0.10 SOL ($15 @ $150/SOL); 8% = $1.20 (well below $12 paper size).
	if st.OpenPositions[0].SizeUSD >= 5.0 || st.OpenPositions[0].SizeUSD < 1.0 {
		t.Fatalf("expected live trade sized from real 0.10 SOL wallet (~$1.20), got $%.2f", st.OpenPositions[0].SizeUSD)
	}
}

func TestSanitizeNetworkErrorRedactsRPCAPIKey(t *testing.T) {
	rawErr := &url.Error{
		Op:  "Post",
		URL: "https://mainnet.helius-rpc.com/?api-key=super-secret-helius-key",
		Err: context.DeadlineExceeded,
	}
	sanitized := sanitizeNetworkError(rawErr)
	if strings.Contains(sanitized, "super-secret-helius-key") {
		t.Fatalf("API key leaked in sanitized network error: %q", sanitized)
	}
	if !strings.Contains(sanitized, "https://mainnet.helius-rpc.com/?<redacted>") {
		t.Fatalf("expected redacted URL in sanitized error, got %q", sanitized)
	}
	if !strings.Contains(strings.ToLower(sanitized), "timeout") {
		t.Fatalf("expected timeout diagnostic, got %q", sanitized)
	}
	if got := cleanAPIKey(`"Bearer vck_test123"`); got != "vck_test123" {
		t.Fatalf("cleanAPIKey failed: got %q", got)
	}
}

func TestRPCRetryAndSecretRedactionOnTimeout(t *testing.T) {
	var attempts atomic.Int32
	mockSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != defaultHTTPUserAgent {
			t.Errorf("expected User-Agent %q, got %q", defaultHTTPUserAgent, r.Header.Get("User-Agent"))
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"temporary upstream busy"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"value":750000000}}`)) // 0.75 SOL
	}))
	defer mockSrv.Close()

	w := NewWalletClient(&Config{SolanaRPCURL: mockSrv.URL + "/?api-key=secret-helius-retry"})
	w.httpClient = mockSrv.Client()
	bal, err := w.GetBalanceSOLContext(context.Background(), SolMint)
	if err != nil {
		t.Fatalf("expected retry to succeed, got err: %v", err)
	}
	if bal != 0.75 || attempts.Load() != 2 {
		t.Fatalf("expected 0.75 SOL on attempt 2, got bal=%v attempts=%d", bal, attempts.Load())
	}

	// Verify timeout errors redact ?api-key=... completely.
	slowSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slowSrv.Close()

	slowClient := slowSrv.Client()
	slowClient.Timeout = 80 * time.Millisecond
	wSlow := NewWalletClient(&Config{SolanaRPCURL: slowSrv.URL + "/?api-key=secret-timeout-xyz"})
	wSlow.httpClient = slowClient
	_, err = wSlow.GetBalanceSOLContext(context.Background(), SolMint)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if strings.Contains(err.Error(), "secret-timeout-xyz") {
		t.Fatalf("RPC secret leaked on timeout: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("expected <redacted> in timeout error, got %q", err.Error())
	}
}

func TestLLMHTTPError403DetailsAndHeaders(t *testing.T) {
	var gotUA, gotAccept string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"AI Gateway requires a valid credit card on file","type":"customer_verification_required"}}`))
	}))
	defer srv.Close()

	cfg := &Config{
		DataDir:     t.TempDir(),
		LLMEnabled:  true,
		LLMProvider: "vercel",
		LLMBaseURL:  srv.URL + "/v1",
		LLMModel:    "openai/gpt-4o-mini",
		LLMAPIKey:   "Bearer vck_test_key",
	}
	crew := NewCrew(cfg)
	crew.httpClient = srv.Client()

	_, _, _, _, err := crew.TestLLMConnectionContext(context.Background())
	if err == nil {
		t.Fatal("expected HTTP 403 error")
	}
	if gotUA != defaultHTTPUserAgent || gotAccept != "application/json" {
		t.Fatalf("unexpected headers UA=%q Accept=%q", gotUA, gotAccept)
	}
	msg := err.Error()
	if !strings.Contains(msg, "provider HTTP 403") || !strings.Contains(msg, "credit card") || !strings.Contains(msg, "kartu kredit") {
		t.Fatalf("expected detailed 403 error + Indonesian hint, got %q", msg)
	}

	// Detect Vercel vck_ key accidentally used with openai-compatible provider.
	mismatchCrew := NewCrew(&Config{
		DataDir:     t.TempDir(),
		LLMEnabled:  true,
		LLMProvider: "openai-compatible",
		LLMBaseURL:  "https://api.x.ai/v1",
		LLMModel:    "grok-4.7",
		LLMAPIKey:   "vck_live_example",
	})
	_, _, _, _, err = mismatchCrew.TestLLMConnectionContext(context.Background())
	if err == nil || !strings.Contains(err.Error(), "konfigurasi tidak cocok") {
		t.Fatalf("expected provider/key mismatch hint, got %v", err)
	}
}
