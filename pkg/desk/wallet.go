package desk

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// WalletClient handles Solana JSON-RPC, Jupiter Quote/Swap, Stage 2 simulateTransaction,
// and Stage 3 pure-Go Ed25519 signing + sendTransaction (0 external dependencies).
type WalletClient struct {
	cfg        *Config
	httpClient *http.Client
	privKey    ed25519.PrivateKey
	pubKey     ed25519.PublicKey
	pubKeyB58  string
}

// NewWalletClient initializes a WalletClient from Config (loads keypair if SOLANA_PRIVATE_KEY is set).
func NewWalletClient(cfg *Config) *WalletClient {
	w := &WalletClient{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
		pubKeyB58: strings.TrimSpace(cfg.SolanaPublicKey),
	}
	if cfg.SolanaPrivateKey != "" {
		if priv, pub, b58, err := parseSolanaPrivateKey(cfg.SolanaPrivateKey); err == nil {
			w.privKey = priv
			w.pubKey = pub
			w.pubKeyB58 = b58
		}
	}
	return w
}

// PublicKey returns the Base58 public key (derived from private key if available, else SOLANA_PUBLIC_KEY).
func (w *WalletClient) PublicKey() string {
	return w.pubKeyB58
}

// HasSigner reports whether a valid Ed25519 private key is loaded.
func (w *WalletClient) HasSigner() bool {
	return len(w.privKey) == ed25519.PrivateKeySize
}

// SwapResult holds the outcome of a Stage 2 dry-run or Stage 3 live swap.
type SwapResult struct {
	Mode      string `json:"mode"` // "dryrun" or "live"
	Signature string `json:"signature,omitempty"`
	OutAmount string `json:"out_amount,omitempty"`
	SimOK     bool   `json:"sim_ok"`
	SimLogs   string `json:"sim_logs,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ExecuteBuy runs Stage 2 (dryrun simulateTransaction) or Stage 3 (live signed sendTransaction)
// swapping SOL -> targetMint for roughly usdAmount (capped by MaxLiveTradeUSD in live mode).
func (w *WalletClient) ExecuteBuy(targetMint string, usdAmount float64, live bool) SwapResult {
	res := SwapResult{Mode: "dryrun"}
	if live {
		res.Mode = "live"
	}
	if w.cfg.SolanaRPCURL == "" {
		res.Error = "SOLANA_RPC_URL belum diset"
		return res
	}
	if w.pubKeyB58 == "" {
		res.Error = "SOLANA_PUBLIC_KEY / SOLANA_PRIVATE_KEY belum diset"
		return res
	}
	if live && !w.HasSigner() {
		res.Error = "SOLANA_PRIVATE_KEY tidak valid untuk signing"
		return res
	}

	// Estimate SOL lamports (using conservative $150/SOL fallback if needed; capped by burner limit)
	if live && usdAmount > w.cfg.MaxLiveTradeUSD {
		usdAmount = w.cfg.MaxLiveTradeUSD
	}
	solPrice := w.fetchSolPriceUSD()
	solAmount := usdAmount / solPrice
	lamports := uint64(solAmount * 1e9)
	if lamports < 100000 {
		lamports = 100000 // min 0.0001 SOL
	}

	// Gas balance guard in live mode
	if live {
		bal, err := w.GetBalanceSOL(w.pubKeyB58)
		if err != nil {
			res.Error = "gagal cek saldo SOL: " + err.Error()
			return res
		}
		if bal < solAmount+w.cfg.MinSolForGas {
			res.Error = fmt.Sprintf("saldo SOL %.4f kurang (butuh %.4f + gas %.4f)", bal, solAmount, w.cfg.MinSolForGas)
			return res
		}
	}

	return w.swapTokens(SolMint, targetMint, strconv.FormatUint(lamports, 10), live)
}

// ExecuteSell sells a fraction (e.g. 0.5 for take-half, 1.0 for full exit) of tokenMint -> SOL.
func (w *WalletClient) ExecuteSell(tokenMint string, frac float64, live bool) SwapResult {
	res := SwapResult{Mode: "dryrun"}
	if live {
		res.Mode = "live"
	}
	if w.cfg.SolanaRPCURL == "" || w.pubKeyB58 == "" {
		res.Error = "RPC / wallet belum diset"
		return res
	}
	rawBal, err := w.GetTokenBalanceRaw(w.pubKeyB58, tokenMint)
	if err != nil || rawBal == 0 {
		res.Error = "saldo token 0 atau gagal baca SPL balance"
		return res
	}
	sellRaw := uint64(float64(rawBal) * frac)
	if sellRaw == 0 {
		sellRaw = rawBal
	}
	return w.swapTokens(tokenMint, SolMint, strconv.FormatUint(sellRaw, 10), live)
}

func (w *WalletClient) swapTokens(inputMint, outputMint, amountRaw string, live bool) SwapResult {
	if live { return SwapResult{Mode: "live", Error: "live execution disabled pending safety audit"} }
	res := SwapResult{Mode: "dryrun"}
	if live {
		res.Mode = "live"
	}

	// 1. Jupiter Quote
	quoteRaw, outAmt, err := w.GetJupiterQuote(inputMint, outputMint, amountRaw)
	if err != nil {
		res.Error = "Jupiter quote error: " + err.Error()
		return res
	}
	res.OutAmount = outAmt

	// 2. Jupiter Swap Transaction
	txB64, err := w.BuildJupiterSwapTx(quoteRaw)
	if err != nil {
		res.Error = "Jupiter swap tx error: " + err.Error()
		return res
	}

	// 3. Stage 2: Dry-Run simulateTransaction (no private key needed)
	if !live {
		ok, logs, err := w.SimulateTransaction(txB64)
		res.SimOK = ok
		res.SimLogs = logs
		if err != nil {
			res.Error = err.Error()
		}
		return res
	}

	// 4. Stage 3: Sign with Ed25519 and broadcast sendTransaction
	signedB64, err := w.signSolanaTx(txB64)
	if err != nil {
		res.Error = "sign tx error: " + err.Error()
		return res
	}
	sig, err := w.SendTransaction(signedB64)
	if err != nil {
		res.Error = "sendTransaction error: " + err.Error()
		return res
	}
	res.SimOK = true
	res.Signature = sig
	return res
}

// GetJupiterQuote fetches a swap quote from Jupiter v1 API.
func (w *WalletClient) GetJupiterQuote(inputMint, outputMint, amountRaw string) (json.RawMessage, string, error) {
	u, _ := url.Parse(JupiterQuoteURL)
	q := u.Query()
	q.Set("inputMint", inputMint)
	q.Set("outputMint", outputMint)
	q.Set("amount", amountRaw)
	q.Set("slippageBps", strconv.Itoa(w.cfg.SlippageBps))
	u.RawQuery = q.Encode()

	resp, err := w.httpClient.Get(u.String())
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 180))
	}
	var parsed struct {
		OutAmount string `json:"outAmount"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.OutAmount == "" {
		return nil, "", errors.New("invalid quote response")
	}
	return json.RawMessage(body), parsed.OutAmount, nil
}

// BuildJupiterSwapTx requests a serialized base64 transaction from Jupiter Swap API.
func (w *WalletClient) BuildJupiterSwapTx(quoteResponse json.RawMessage) (string, error) {
	payload := map[string]any{
		"quoteResponse":             quoteResponse,
		"userPublicKey":             w.pubKeyB58,
		"wrapAndUnwrapSol":          true,
		"dynamicComputeUnitLimit":   true,
		"prioritizationFeeLamports": w.cfg.PriorityFeeLamports,
	}
	b, _ := json.Marshal(payload)
	resp, err := w.httpClient.Post(w.cfg.JupiterSwapURL, "application/json", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 180))
	}
	var parsed struct {
		SwapTransaction string `json:"swapTransaction"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.SwapTransaction == "" {
		return "", errors.New("missing swapTransaction in Jupiter response")
	}
	return parsed.SwapTransaction, nil
}

// SimulateTransaction runs Solana RPC simulateTransaction (Stage 2 dry-run).
func (w *WalletClient) SimulateTransaction(txB64 string) (bool, string, error) {
	params := []any{
		txB64,
		map[string]any{
			"encoding":               "base64",
			"sigVerify":              false,
			"replaceRecentBlockhash": true,
			"commitment":             "processed",
		},
	}
	raw, err := w.rpcCall("simulateTransaction", params)
	if err != nil {
		return false, "", err
	}
	var res struct {
		Value struct {
			Err  any      `json:"err"`
			Logs []string `json:"logs"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return false, "", err
	}
	logsStr := strings.Join(res.Value.Logs, " | ")
	if res.Value.Err != nil {
		errB, _ := json.Marshal(res.Value.Err)
		return false, truncate(logsStr, 200), fmt.Errorf("sim err: %s", string(errB))
	}
	return true, truncate(logsStr, 200), nil
}

// SendTransaction broadcasts a signed base64 transaction to Solana RPC (Stage 3 live).
func (w *WalletClient) SendTransaction(signedTxB64 string) (string, error) {
	params := []any{
		signedTxB64,
		map[string]any{
			"encoding":            "base64",
			"skipPreflight":       false,
			"preflightCommitment": "confirmed",
			"maxRetries":          3,
		},
	}
	raw, err := w.rpcCall("sendTransaction", params)
	if err != nil {
		return "", err
	}
	var sig string
	if err := json.Unmarshal(raw, &sig); err != nil || sig == "" {
		return "", errors.New("empty signature from sendTransaction")
	}
	return sig, nil
}

// GetBalanceSOL queries native SOL balance via Solana RPC.
func (w *WalletClient) GetBalanceSOL(pubkey string) (float64, error) {
	raw, err := w.rpcCall("getBalance", []any{pubkey, map[string]any{"commitment": "confirmed"}})
	if err != nil {
		return 0, err
	}
	var res struct {
		Value uint64 `json:"value"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return 0, err
	}
	return float64(res.Value) / 1e9, nil
}

// GetTokenBalanceRaw queries raw SPL token balance for a mint.
func (w *WalletClient) GetTokenBalanceRaw(ownerPubkey, mint string) (uint64, error) {
	raw, err := w.rpcCall("getTokenAccountsByOwner", []any{
		ownerPubkey,
		map[string]any{"mint": mint},
		map[string]any{"encoding": "jsonParsed"},
	})
	if err != nil {
		return 0, err
	}
	var res struct {
		Value []struct {
			Account struct {
				Data struct {
					Parsed struct {
						Info struct {
							TokenAmount struct {
								Amount string `json:"amount"`
							} `json:"tokenAmount"`
						} `json:"info"`
					} `json:"parsed"`
				} `json:"data"`
			} `json:"account"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return 0, err
	}
	var total uint64
	for _, acc := range res.Value {
		if n, err := strconv.ParseUint(acc.Account.Data.Parsed.Info.TokenAmount.Amount, 10, 64); err == nil {
			total += n
		}
	}
	return total, nil
}

func (w *WalletClient) rpcCall(method string, params any) (json.RawMessage, error) {
	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	resp, err := w.httpClient.Post(w.cfg.SolanaRPCURL, "application/json", bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("rpc decode error: %v", err)
	}
	if envelope.Error != nil {
		return nil, fmt.Errorf("rpc error %d: %s", envelope.Error.Code, envelope.Error.Message)
	}
	return envelope.Result, nil
}

func (w *WalletClient) fetchSolPriceUSD() float64 {
	resp, err := w.httpClient.Get(DexScreenerPairsURL + SolMint)
	if err == nil {
		defer resp.Body.Close()
		var p struct {
			Pairs []struct {
				PriceUSD string `json:"priceUsd"`
			} `json:"pairs"`
		}
		if json.NewDecoder(resp.Body).Decode(&p) == nil && len(p.Pairs) > 0 {
			if f, err := strconv.ParseFloat(p.Pairs[0].PriceUSD, 64); err == nil && f > 10 {
				return f
			}
		}
	}
	return 150.0
}

// signSolanaTx signs a base64-encoded Solana legacy or versioned transaction in slot 0 using Ed25519.
func (w *WalletClient) signSolanaTx(txB64 string) (string, error) {
	if !w.HasSigner() {
		return "", errors.New("no Ed25519 private key loaded")
	}
	raw, err := base64.StdEncoding.DecodeString(txB64)
	if err != nil {
		return "", err
	}
	sigCount, offset := readCompactU16(raw)
	if sigCount < 1 || len(raw) < offset+sigCount*64+1 {
		return "", errors.New("malformed Solana transaction")
	}
	msgBytes := raw[offset+sigCount*64:]
	sig := ed25519.Sign(w.privKey, msgBytes)
	copy(raw[offset:offset+64], sig)
	return base64.StdEncoding.EncodeToString(raw), nil
}

func readCompactU16(b []byte) (int, int) {
	var val, shift int
	for i := 0; i < len(b) && i < 3; i++ {
		val |= int(b[i]&0x7f) << shift
		if b[i]&0x80 == 0 {
			return val, i + 1
		}
		shift += 7
	}
	return 0, 0
}

// parseSolanaPrivateKey accepts Base58 64-byte keypair, JSON byte array "[1,2,...]", or path to keypair.json.
func parseSolanaPrivateKey(input string) (ed25519.PrivateKey, ed25519.PublicKey, string, error) {
	s := strings.TrimSpace(input)
	if _, err := os.Stat(s); err == nil {
		if b, err := os.ReadFile(s); err == nil {
			s = strings.TrimSpace(string(b))
		}
	}
	var raw []byte
	if strings.HasPrefix(s, "[") {
		var nums []byte
		if err := json.Unmarshal([]byte(s), &nums); err != nil {
			return nil, nil, "", err
		}
		raw = nums
	} else {
		var err error
		raw, err = base58Decode(s)
		if err != nil {
			return nil, nil, "", err
		}
	}
	if len(raw) == 32 {
		priv := ed25519.NewKeyFromSeed(raw)
		pub := priv.Public().(ed25519.PublicKey)
		return priv, pub, base58Encode(pub), nil
	}
	if len(raw) == 64 {
		priv := ed25519.PrivateKey(raw)
		pub := ed25519.PublicKey(raw[32:])
		return priv, pub, base58Encode(pub), nil
	}
	return nil, nil, "", fmt.Errorf("invalid keypair length: %d", len(raw))
}

const b58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func base58Encode(input []byte) string {
	x := new(big.Int).SetBytes(input)
	base := big.NewInt(58)
	zero := big.NewInt(0)
	mod := new(big.Int)
	var out []byte
	for x.Cmp(zero) > 0 {
		x.QuoRem(x, base, mod)
		out = append(out, b58Alphabet[mod.Int64()])
	}
	for _, b := range input {
		if b == 0 {
			out = append(out, b58Alphabet[0])
		} else {
			break
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

func base58Decode(s string) ([]byte, error) {
	x := big.NewInt(0)
	base := big.NewInt(58)
	for i := 0; i < len(s); i++ {
		idx := strings.IndexByte(b58Alphabet, s[i])
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 char: %c", s[i])
		}
		x.Mul(x, base)
		x.Add(x, big.NewInt(int64(idx)))
	}
	decoded := x.Bytes()
	leadingZeros := 0
	for i := 0; i < len(s) && s[i] == b58Alphabet[0]; i++ {
		leadingZeros++
	}
	out := make([]byte, leadingZeros+len(decoded))
	copy(out[leadingZeros:], decoded)
	return out, nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
