package desk

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// WalletClient supports quote and simulation only. Signing and broadcasting are disabled.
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
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		pubKeyB58: strings.TrimSpace(cfg.SolanaPublicKey),
	}
	if cfg.SolanaPrivateKey != "" {
		if priv, pub, b58, err := parseSolanaPrivateKey(cfg.SolanaPrivateKey); err == nil && (w.pubKeyB58 == "" || w.pubKeyB58 == b58) {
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

// ExecuteBuy simulates a SOL -> token swap. Live execution is disabled.
func (w *WalletClient) ExecuteBuy(targetMint string, usdAmount float64, live bool) SwapResult {
	res := SwapResult{Mode: "dryrun"}
	if live {
		return SwapResult{Mode: "live", Error: "live execution disabled pending safety audit"}
	}
	if math.IsNaN(usdAmount) || math.IsInf(usdAmount, 0) || usdAmount <= 0 {
		res.Error = "invalid buy amount"
		return res
	}
	if w.cfg.SolanaRPCURL == "" {
		res.Error = "SOLANA_RPC_URL belum diset"
		return res
	}
	if w.pubKeyB58 == "" {
		res.Error = "SOLANA_PUBLIC_KEY / SOLANA_PRIVATE_KEY belum diset"
		return res
	}
	// Dry-run estimation only; the fallback price is not suitable for real trading.
	solPrice := w.fetchSolPriceUSD()
	solAmount := usdAmount / solPrice
	if math.IsNaN(solAmount) || math.IsInf(solAmount, 0) || solAmount*1e9 >= float64(math.MaxUint64) || solAmount*1e9 < 100000 {
		res.Error = "buy amount outside supported range"
		return res
	}
	lamports := uint64(solAmount * 1e9)

	return w.swapTokens(SolMint, targetMint, strconv.FormatUint(lamports, 10), false)
}

// ExecuteSell simulates selling a fraction of a token balance. Live execution is disabled.
func (w *WalletClient) ExecuteSell(tokenMint string, frac float64, live bool) SwapResult {
	if live {
		return SwapResult{Mode: "live", Error: "live execution disabled pending safety audit"}
	}
	res := SwapResult{Mode: "dryrun"}
	if math.IsNaN(frac) || math.IsInf(frac, 0) || frac <= 0 || frac > 1 {
		res.Error = "invalid sell fraction"
		return res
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
	// Multiplying through a rational avoids float64 overflow or rounding a large
	// balance up to a full sale. Never replace a tiny fraction with the full balance.
	fraction := new(big.Rat).SetFloat64(frac)
	amount := new(big.Int).Mul(new(big.Int).SetUint64(rawBal), fraction.Num())
	amount.Quo(amount, fraction.Denom())
	if amount.Sign() <= 0 || !amount.IsUint64() {
		res.Error = "sell amount rounds to zero or exceeds balance"
		return res
	}
	return w.swapTokens(tokenMint, SolMint, amount.String(), false)
}

func (w *WalletClient) swapTokens(inputMint, outputMint, amountRaw string, live bool) SwapResult {
	if live {
		return SwapResult{Mode: "live", Error: "live execution disabled pending safety audit"}
	}
	res := SwapResult{Mode: "dryrun"}
	quoteRaw, outAmt, err := w.GetJupiterQuote(inputMint, outputMint, amountRaw)
	if err != nil {
		res.Error = "Jupiter quote error: " + err.Error()
		return res
	}
	res.OutAmount = outAmt
	txB64, err := w.BuildJupiterSwapTx(quoteRaw)
	if err != nil {
		res.Error = "Jupiter swap tx error: " + err.Error()
		return res
	}
	ok, logs, err := w.SimulateTransaction(txB64)
	res.SimOK, res.SimLogs = ok, logs
	if err != nil {
		res.Error = err.Error()
	} else if !ok {
		res.Error = "transaction simulation failed"
	}
	return res
}

// GetJupiterQuote fetches a swap quote from Jupiter v1 API.
func (w *WalletClient) GetJupiterQuote(inputMint, outputMint, amountRaw string) (json.RawMessage, string, error) {
	amount, err := strconv.ParseUint(amountRaw, 10, 64)
	if err != nil || amount == 0 || inputMint == "" || outputMint == "" || inputMint == outputMint || w.cfg.SlippageBps < 0 || w.cfg.SlippageBps > 500 {
		return nil, "", errors.New("invalid quote request or slippage over 5%")
	}
	u, _ := url.Parse(JupiterQuoteURL)
	q := u.Query()
	q.Set("inputMint", inputMint)
	q.Set("outputMint", outputMint)
	q.Set("amount", amountRaw)
	q.Set("slippageBps", strconv.Itoa(w.cfg.SlippageBps))
	u.RawQuery = q.Encode()

	resp, err := w.httpClient.Get(u.String())
	if err != nil {
		return nil, "", errors.New("quote request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("quote HTTP %d", resp.StatusCode)
	}
	body, err := readLimitedResponse(resp.Body)
	if err != nil {
		return nil, "", err
	}
	var parsed struct {
		InputMint   string `json:"inputMint"`
		OutputMint  string `json:"outputMint"`
		InAmount    string `json:"inAmount"`
		OutAmount   string `json:"outAmount"`
		Threshold   string `json:"otherAmountThreshold"`
		SwapMode    string `json:"swapMode"`
		SlippageBps *int   `json:"slippageBps"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, "", errors.New("invalid quote response")
	}
	in, inErr := strconv.ParseUint(parsed.InAmount, 10, 64)
	out, outErr := strconv.ParseUint(parsed.OutAmount, 10, 64)
	threshold, thresholdErr := strconv.ParseUint(parsed.Threshold, 10, 64)
	if inErr != nil || outErr != nil || thresholdErr != nil || parsed.InputMint != inputMint || parsed.OutputMint != outputMint || in != amount || out == 0 || threshold == 0 || threshold > out || parsed.SwapMode != "ExactIn" || parsed.SlippageBps == nil || *parsed.SlippageBps < 0 || *parsed.SlippageBps > w.cfg.SlippageBps {
		return nil, "", errors.New("quote does not match requested trade")
	}
	// Compute the minimum output with integer arithmetic, without overflowing uint64.
	min := new(big.Int).Mul(new(big.Int).SetUint64(out), big.NewInt(int64(10000-w.cfg.SlippageBps)))
	min.Quo(min, big.NewInt(10000))
	if new(big.Int).SetUint64(threshold).Cmp(min) < 0 {
		return nil, "", errors.New("quote minimum output exceeds slippage limit")
	}
	return json.RawMessage(body), parsed.OutAmount, nil
}

const maxWalletResponseBytes = 1 << 20

func readLimitedResponse(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxWalletResponseBytes+1))
	if err != nil || len(body) > maxWalletResponseBytes {
		return nil, errors.New("invalid or oversized response")
	}
	return body, nil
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
		return "", errors.New("swap request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("swap HTTP %d", resp.StatusCode)
	}
	body, err := readLimitedResponse(resp.Body)
	if err != nil {
		return "", err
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
		map[string]any{"encoding": "base64", "sigVerify": false, "replaceRecentBlockhash": true, "commitment": "processed"},
	}
	raw, err := w.rpcCall("simulateTransaction", params)
	if err != nil {
		return false, "", err
	}
	var res struct {
		Value *struct {
			Err  json.RawMessage `json:"err"`
			Logs []string        `json:"logs"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Value == nil || len(res.Value.Err) == 0 {
		return false, "", errors.New("invalid simulation response")
	}
	if !bytes.Equal(bytes.TrimSpace(res.Value.Err), []byte("null")) {
		return false, "", errors.New("transaction simulation failed")
	}
	return true, truncate(strings.Join(res.Value.Logs, " | "), 200), nil
}

// SendTransaction is intentionally disabled, even for already signed transactions.
func (w *WalletClient) SendTransaction(_ string) (string, error) {
	return "", errors.New("live transaction broadcast disabled pending safety audit")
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
		n, err := strconv.ParseUint(acc.Account.Data.Parsed.Info.TokenAmount.Amount, 10, 64)
		if err != nil || n > math.MaxUint64-total {
			return 0, errors.New("invalid token balance")
		}
		total += n
	}
	return total, nil
}

func (w *WalletClient) rpcCall(method string, params any) (json.RawMessage, error) {
	if strings.EqualFold(method, "sendTransaction") {
		return nil, errors.New("live transaction broadcast disabled pending safety audit")
	}
	reqBody, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return nil, errors.New("invalid RPC request")
	}
	resp, err := w.httpClient.Post(w.cfg.SolanaRPCURL, "application/json", bytes.NewReader(reqBody))
	if err != nil {
		return nil, errors.New("RPC request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("RPC HTTP %d", resp.StatusCode)
	}
	body, err := readLimitedResponse(resp.Body)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      *int            `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.JSONRPC != "2.0" || envelope.ID == nil || *envelope.ID != 1 {
		return nil, errors.New("invalid RPC response")
	}
	if envelope.Error != nil {
		return nil, fmt.Errorf("RPC error %d", envelope.Error.Code)
	}
	if len(envelope.Result) == 0 || bytes.Equal(bytes.TrimSpace(envelope.Result), []byte("null")) {
		return nil, errors.New("missing RPC result")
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
		if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, maxWalletResponseBytes)).Decode(&p) == nil && len(p.Pairs) > 0 {
			if f, err := strconv.ParseFloat(p.Pairs[0].PriceUSD, 64); err == nil && f > 10 {
				return f
			}
		}
	}
	return 150.0
}

// signSolanaTx is intentionally disabled until transaction verification is implemented.
func (w *WalletClient) signSolanaTx(_ string) (string, error) {
	return "", errors.New("transaction signing disabled pending safety audit")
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
		priv := ed25519.NewKeyFromSeed(raw[:32])
		if !bytes.Equal(priv, raw) {
			return nil, nil, "", errors.New("inconsistent private key and public key")
		}
		pub := priv.Public().(ed25519.PublicKey)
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
