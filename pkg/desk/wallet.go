package desk

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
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
	"sync"
	"time"
)

const maxWalletHTTPBytes = 1 << 20 // 1 MiB cap for RPC / Jupiter / DexScreener responses

// ErrTxConfirmTimeout is returned when a broadcast transaction does not reach confirmed status in time.
var ErrTxConfirmTimeout = errors.New("transaction confirmation timed out")

// WalletClient handles Solana JSON-RPC, Jupiter Quote/Swap, Stage 2 simulateTransaction,
// and Stage 3 verified pure-Go Ed25519 signing + sendTransaction + confirmation reconciliation.
type WalletClient struct {
	mu           sync.RWMutex
	cfg          *Config
	httpClient   *http.Client
	privKey      ed25519.PrivateKey
	pubKey       ed25519.PublicKey
	pubKeyB58    string
	quoteURL     string        // optional override for tests; defaults to JupiterQuoteURL
	pollInterval time.Duration // optional override for tests; defaults to 1500ms
}

// NewWalletClient initializes a WalletClient from Config (loads keypair if SOLANA_PRIVATE_KEY is set).
func NewWalletClient(cfg *Config) *WalletClient {
	w := &WalletClient{
		cfg:        cfg,
		httpClient: newMobileHTTPClient(22 * time.Second),
		pubKeyB58:  strings.TrimSpace(cfg.SolanaPublicKey),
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

// Close scrubs in-memory private key bytes.
func (w *WalletClient) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := range w.privKey {
		w.privKey[i] = 0
	}
	w.privKey = nil
}

// PublicKey returns the Base58 public key (derived from private key if available, else SOLANA_PUBLIC_KEY).
func (w *WalletClient) PublicKey() string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.pubKeyB58
}

// HasSigner reports whether a valid Ed25519 private key is loaded.
func (w *WalletClient) HasSigner() bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return len(w.privKey) == ed25519.PrivateKeySize
}

func (w *WalletClient) client() *http.Client {
	if w.httpClient != nil {
		return w.httpClient
	}
	return newMobileHTTPClient(22 * time.Second)
}

// SwapResult holds the outcome of a Stage 2 dry-run or Stage 3 live swap.
type SwapResult struct {
	Mode            string `json:"mode"` // "dryrun" or "live"
	Signature       string `json:"signature,omitempty"`
	OutAmount       string `json:"out_amount,omitempty"`
	SimOK           bool   `json:"sim_ok"`
	SimLogs         string `json:"sim_logs,omitempty"`
	Confirmed       bool   `json:"confirmed"`
	ConfirmTimedOut bool   `json:"confirm_timed_out,omitempty"`
	BoughtRaw       uint64 `json:"bought_raw,omitempty"`
	RemainingRaw    uint64 `json:"remaining_raw,omitempty"`
	Error           string `json:"error,omitempty"`
}

// ExecuteBuy runs Stage 2 (dryrun simulateTransaction) or Stage 3 (live verified signed sendTransaction)
// swapping SOL -> targetMint for roughly usdAmount (capped by MaxLiveTradeUSD in live mode).
func (w *WalletClient) ExecuteBuy(targetMint string, usdAmount float64, live bool) SwapResult {
	return w.ExecuteBuyContext(context.Background(), targetMint, usdAmount, live)
}

func (w *WalletClient) ExecuteBuyContext(ctx context.Context, targetMint string, usdAmount float64, live bool) SwapResult {
	res := SwapResult{Mode: "dryrun"}
	if live {
		res.Mode = "live"
	}
	if w.cfg == nil {
		res.Error = "konfigurasi wallet belum siap"
		return res
	}
	if live {
		if armed, reason := w.cfg.IsLiveExecutionArmed(); !armed {
			res.Error = "live trading belum aktif: " + reason
			return res
		}
		if !w.HasSigner() {
			res.Error = "SOLANA_PRIVATE_KEY tidak valid untuk signing"
			return res
		}
	}
	if _, err := ValidateHTTPSRPCURL(w.cfg.SolanaRPCURL); err != nil {
		res.Error = "SOLANA_RPC_URL harus berupa URL HTTPS yang valid"
		return res
	}
	if !isValidSolanaMint(targetMint) {
		res.Error = "mint token tidak valid"
		return res
	}
	pub := w.PublicKey()
	if pub == "" {
		res.Error = "SOLANA_PUBLIC_KEY / SOLANA_PRIVATE_KEY belum diset"
		return res
	}
	if !isFinite(usdAmount) || usdAmount <= 0 {
		res.Error = "nominal pembelian tidak valid"
		return res
	}
	if live && usdAmount > w.cfg.MaxLiveTradeUSD {
		usdAmount = w.cfg.MaxLiveTradeUSD
	}

	solPrice := w.fetchSolPriceUSDContext(ctx)
	if !isFinite(solPrice) || solPrice <= 0 {
		solPrice = 150.0
	}
	solAmount := usdAmount / solPrice
	lamportsFloat := solAmount * 1e9
	if !isFinite(lamportsFloat) || lamportsFloat <= 0 || lamportsFloat > float64(math.MaxUint64/2) {
		res.Error = "perhitungan lamports tidak valid"
		return res
	}
	lamports := uint64(lamportsFloat)
	if lamports < 100000 {
		lamports = 100000 // min 0.0001 SOL
	}

	var preTokenBal uint64
	if live {
		bal, err := w.GetBalanceSOLContext(ctx, pub)
		if err != nil {
			res.Error = "gagal cek saldo SOL: " + err.Error()
			return res
		}
		if bal < solAmount+w.cfg.MinSolForGas {
			res.Error = fmt.Sprintf("saldo SOL %.4f kurang (butuh %.4f + gas %.4f)", bal, solAmount, w.cfg.MinSolForGas)
			return res
		}
		if b, err := w.GetTokenBalanceRawContext(ctx, pub, targetMint); err == nil {
			preTokenBal = b
		}
	}

	res = w.swapTokensContext(ctx, SolMint, targetMint, strconv.FormatUint(lamports, 10), lamports, live)
	if !live || (res.Error != "" && !res.ConfirmTimedOut) {
		return res
	}

	// Post-buy on-chain SPL balance reconciliation.
	if postBal, err := w.GetTokenBalanceRawContext(ctx, pub, targetMint); err == nil {
		if postBal > preTokenBal {
			res.BoughtRaw = postBal - preTokenBal
			if res.ConfirmTimedOut {
				// Confirmed via on-chain token balance delta despite RPC status poll timeout.
				res.Confirmed = true
				res.ConfirmTimedOut = false
				res.Error = ""
			}
		}
	}
	return res
}

// ExecuteSell sells a fraction (e.g. 0.5 for take-half, 1.0 for full exit) of tokenMint -> SOL.
func (w *WalletClient) ExecuteSell(tokenMint string, frac float64, live bool) SwapResult {
	return w.ExecuteSellContext(context.Background(), tokenMint, frac, live)
}

func (w *WalletClient) ExecuteSellContext(ctx context.Context, tokenMint string, frac float64, live bool) SwapResult {
	res := SwapResult{Mode: "dryrun"}
	if live {
		res.Mode = "live"
	}
	if w.cfg == nil {
		res.Error = "konfigurasi wallet belum siap"
		return res
	}
	if live {
		if armed, reason := w.cfg.IsLiveExecutionArmed(); !armed {
			res.Error = "live trading belum aktif: " + reason
			return res
		}
		if !w.HasSigner() {
			res.Error = "SOLANA_PRIVATE_KEY tidak valid untuk signing"
			return res
		}
	}
	if _, err := ValidateHTTPSRPCURL(w.cfg.SolanaRPCURL); err != nil {
		res.Error = "SOLANA_RPC_URL harus berupa URL HTTPS yang valid"
		return res
	}
	if !isValidSolanaMint(tokenMint) {
		res.Error = "mint token tidak valid"
		return res
	}
	pub := w.PublicKey()
	if pub == "" {
		res.Error = "RPC / wallet belum diset"
		return res
	}
	if !isFinite(frac) || frac <= 0 || frac > 1.0 {
		res.Error = "fraksi jual tidak valid"
		return res
	}
	rawBal, err := w.GetTokenBalanceRawContext(ctx, pub, tokenMint)
	if err != nil || rawBal == 0 {
		res.Error = "saldo token 0 atau gagal baca SPL balance"
		return res
	}
	sellRaw := scaleUint64Fraction(rawBal, frac)
	// maxSolLamports=0 forbids any SOL outflow beyond rent buffer on sell transactions.
	res = w.swapTokensContext(ctx, tokenMint, SolMint, strconv.FormatUint(sellRaw, 10), 0, live)
	if !live || (res.Error != "" && !res.ConfirmTimedOut) {
		return res
	}

	// Post-sell on-chain SPL balance reconciliation.
	if postBal, err := w.GetTokenBalanceRawContext(ctx, pub, tokenMint); err == nil {
		res.RemainingRaw = postBal
		if res.ConfirmTimedOut && postBal < rawBal {
			res.Confirmed = true
			res.ConfirmTimedOut = false
			res.Error = ""
		}
	}
	return res
}

func scaleUint64Fraction(rawBal uint64, frac float64) uint64 {
	if rawBal == 0 {
		return 0
	}
	if frac >= 1.0 {
		return rawBal
	}
	bps := uint64(math.Round(frac * 10000.0))
	if bps >= 10000 {
		return rawBal
	}
	if bps == 0 {
		return 1
	}
	n := new(big.Int).SetUint64(rawBal)
	n.Mul(n, new(big.Int).SetUint64(bps))
	n.Quo(n, big.NewInt(10000))
	out := n.Uint64()
	if out == 0 {
		return 1
	}
	if out > rawBal {
		return rawBal
	}
	return out
}

func (w *WalletClient) swapTokens(inputMint, outputMint, amountRaw string, live bool) SwapResult {
	return w.swapTokensContext(context.Background(), inputMint, outputMint, amountRaw, 0, live)
}

func (w *WalletClient) swapTokensContext(ctx context.Context, inputMint, outputMint, amountRaw string, maxSolLamports uint64, live bool) SwapResult {
	res := SwapResult{Mode: "dryrun"}
	if live {
		res.Mode = "live"
		if w.cfg == nil {
			res.Error = "live execution blocked: wallet config missing"
			return res
		}
		if armed, reason := w.cfg.IsLiveExecutionArmed(); !armed {
			res.Error = "live execution blocked: " + reason
			return res
		}
		if !w.HasSigner() {
			res.Error = "live execution blocked: no Ed25519 signer loaded"
			return res
		}
	}

	// 1. Jupiter Quote (with mint, amount, and price-impact verification)
	quoteRaw, outAmt, err := w.GetJupiterQuoteContext(ctx, inputMint, outputMint, amountRaw)
	if err != nil {
		res.Error = "Jupiter quote error: " + err.Error()
		return res
	}
	res.OutAmount = outAmt

	// 2. Jupiter Swap Transaction
	txB64, err := w.BuildJupiterSwapTxContext(ctx, quoteRaw)
	if err != nil {
		res.Error = "Jupiter swap tx error: " + err.Error()
		return res
	}

	// 3. Stage 2: Dry-Run simulateTransaction (no private key needed)
	if !live {
		ok, logs, err := w.SimulateTransactionContext(ctx, txB64)
		res.SimOK = ok
		res.SimLogs = logs
		if err != nil {
			res.Error = err.Error()
		}
		return res
	}

	// 4. Stage 3 Live: Verify transaction structure, signer, allowlisted programs & SOL cap BEFORE signing.
	signedB64, err := w.verifyAndSignSolanaTx(txB64, maxSolLamports)
	if err != nil {
		res.Error = "verifikasi/sign tx gagal: " + err.Error()
		return res
	}

	// 5. Mandatory preflight simulation before broadcasting real funds.
	simOK, simLogs, simErr := w.SimulateTransactionContext(ctx, txB64)
	res.SimOK = simOK
	res.SimLogs = simLogs
	if !simOK || simErr != nil {
		if simErr != nil {
			res.Error = "preflight simulation gagal: " + simErr.Error()
		} else {
			res.Error = "preflight simulation gagal"
		}
		return res
	}

	// 6. Broadcast signed transaction to Solana RPC.
	sig, err := w.SendTransactionContext(ctx, signedB64)
	if err != nil {
		res.Error = "sendTransaction error: " + err.Error()
		return res
	}
	res.Signature = sig

	// 7. Wait for on-chain confirmation (confirmed/finalized).
	timeoutSec := DefaultTxConfirmSec
	if w.cfg != nil && w.cfg.TxConfirmTimeoutSec >= MinTxConfirmSec {
		timeoutSec = w.cfg.TxConfirmTimeoutSec
	}
	if err := w.ConfirmTransactionContext(ctx, sig, time.Duration(timeoutSec)*time.Second); err != nil {
		if errors.Is(err, ErrTxConfirmTimeout) {
			res.ConfirmTimedOut = true
			res.Error = fmt.Sprintf("tx %s dikirim tetapi konfirmasi timeout (%ds)", sig, timeoutSec)
			return res
		}
		res.Error = "tx on-chain gagal: " + err.Error()
		return res
	}

	res.Confirmed = true
	return res
}

type jupiterTarget struct {
	rawURL string
	useKey bool
}

func (w *WalletClient) jupiterTargets(overrideURL, defaultLiteURL, defaultAPIURL string) []jupiterTarget {
	key := ""
	if w.cfg != nil {
		key = cleanAPIKey(w.cfg.JupiterAPIKey)
	}
	trimmed := strings.TrimSpace(overrideURL)
	if trimmed != "" && trimmed != defaultLiteURL && trimmed != defaultAPIURL {
		// Explicit custom or mock test URL: respect it without redirecting away.
		return []jupiterTarget{{rawURL: trimmed, useKey: key != ""}}
	}
	if key != "" {
		return []jupiterTarget{
			{rawURL: defaultAPIURL, useKey: true},
			{rawURL: defaultLiteURL, useKey: false},
		}
	}
	return []jupiterTarget{
		{rawURL: defaultLiteURL, useKey: false},
		{rawURL: defaultAPIURL, useKey: false},
	}
}

func formatJupiterHTTPError(status int, hasKey bool, body []byte) error {
	snippet := truncate(redactSecretsInText(strings.TrimSpace(string(body))), 160)
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		if !hasKey {
			return fmt.Errorf("HTTP %d — Jupiter membutuhkan API key gratis (portal.jup.ag); isi DESK_JUPITER_API_KEY di Pengaturan → Wallet & RPC", status)
		}
		return fmt.Errorf("HTTP %d — DESK_JUPITER_API_KEY ditolak Jupiter (%s)", status, snippet)
	}
	if status == http.StatusTooManyRequests {
		return fmt.Errorf("HTTP 429 (rate limit Jupiter) — disarankan isi DESK_JUPITER_API_KEY gratis dari portal.jup.ag")
	}
	return fmt.Errorf("HTTP %d: %s", status, snippet)
}

func shouldFallbackJupiterStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests || status >= 500
}

// GetJupiterQuote fetches a swap quote from Jupiter v1 API.
func (w *WalletClient) GetJupiterQuote(inputMint, outputMint, amountRaw string) (json.RawMessage, string, error) {
	return w.GetJupiterQuoteContext(context.Background(), inputMint, outputMint, amountRaw)
}

func (w *WalletClient) GetJupiterQuoteContext(ctx context.Context, inputMint, outputMint, amountRaw string) (json.RawMessage, string, error) {
	targets := w.jupiterTargets(w.quoteURL, JupiterQuoteURL, JupiterAPIQuoteURL)
	slippage := 150
	maxImpact := DefaultMaxPriceImpact
	apiKey := ""
	if w.cfg != nil {
		apiKey = cleanAPIKey(w.cfg.JupiterAPIKey)
		if w.cfg.SlippageBps > 0 {
			slippage = w.cfg.SlippageBps
		}
		if isFinite(w.cfg.MaxPriceImpactPct) && w.cfg.MaxPriceImpactPct > 0 {
			maxImpact = w.cfg.MaxPriceImpactPct
		}
	}

	client := w.client()
	var body []byte
	var lastErr error
	for ti, target := range targets {
		u, err := ValidateHTTPSURL(target.rawURL)
		if err != nil {
			lastErr = err
			continue
		}
		q := u.Query()
		q.Set("inputMint", inputMint)
		q.Set("outputMint", outputMint)
		q.Set("amount", amountRaw)
		q.Set("slippageBps", strconv.Itoa(slippage))
		u.RawQuery = q.Encode()

		var resp *http.Response
		for attempt := 0; attempt < 2; attempt++ {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
			if reqErr != nil {
				return nil, "", reqErr
			}
			setStandardJSONHeaders(req)
			if target.useKey && apiKey != "" {
				req.Header.Set("x-api-key", apiKey)
			}
			resp, err = client.Do(req)
			if err == nil {
				break
			}
			if attempt == 0 && isTransientNetworkError(ctx, err) {
				client.CloseIdleConnections()
				select {
				case <-ctx.Done():
					return nil, "", errors.New(sanitizeNetworkError(ctx.Err()))
				case <-time.After(250 * time.Millisecond):
				}
				continue
			}
			lastErr = errors.New(sanitizeNetworkError(err))
			break
		}
		if err != nil {
			if ti+1 < len(targets) && ctx.Err() == nil {
				continue
			}
			return nil, "", lastErr
		}
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxWalletHTTPBytes))
		status := resp.StatusCode
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if status == http.StatusOK {
			body = respBody
			lastErr = nil
			break
		}
		lastErr = formatJupiterHTTPError(status, apiKey != "", respBody)
		if ti+1 < len(targets) && shouldFallbackJupiterStatus(status) && ctx.Err() == nil {
			continue
		}
		return nil, "", lastErr
	}
	if lastErr != nil {
		return nil, "", lastErr
	}
	var parsed struct {
		InputMint      string `json:"inputMint"`
		OutputMint     string `json:"outputMint"`
		InAmount       string `json:"inAmount"`
		OutAmount      string `json:"outAmount"`
		PriceImpactPct string `json:"priceImpactPct"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.OutAmount == "" {
		return nil, "", errors.New("invalid quote response")
	}
	if parsed.InputMint != "" && parsed.InputMint != inputMint {
		return nil, "", errors.New("quote inputMint mismatch")
	}
	if parsed.OutputMint != "" && parsed.OutputMint != outputMint {
		return nil, "", errors.New("quote outputMint mismatch")
	}
	if parsed.InAmount != "" && parsed.InAmount != amountRaw {
		return nil, "", errors.New("quote inAmount mismatch")
	}
	if outNum, err := strconv.ParseUint(parsed.OutAmount, 10, 64); err != nil || outNum == 0 {
		return nil, "", errors.New("invalid quote outAmount")
	}
	if impactStr := strings.TrimSpace(parsed.PriceImpactPct); impactStr != "" {
		if impact, err := strconv.ParseFloat(impactStr, 64); err == nil {
			if !isFinite(impact) || math.Abs(impact) > maxImpact {
				return nil, "", fmt.Errorf("price impact %.2f%% melebihi batas %.1f%%", impact, maxImpact)
			}
		}
	}
	return json.RawMessage(body), parsed.OutAmount, nil
}

// BuildJupiterSwapTx requests a serialized base64 transaction from Jupiter Swap API.
func (w *WalletClient) BuildJupiterSwapTx(quoteResponse json.RawMessage) (string, error) {
	return w.BuildJupiterSwapTxContext(context.Background(), quoteResponse)
}

func (w *WalletClient) BuildJupiterSwapTxContext(ctx context.Context, quoteResponse json.RawMessage) (string, error) {
	if w.cfg == nil {
		return "", errors.New("wallet config missing")
	}
	if _, err := ValidateHTTPSURL(w.cfg.JupiterSwapURL); err != nil {
		return "", fmt.Errorf("invalid DESK_JUPITER_SWAP_URL: %w", err)
	}
	apiKey := cleanAPIKey(w.cfg.JupiterAPIKey)
	targets := w.jupiterTargets(w.cfg.JupiterSwapURL, JupiterSwapURL, JupiterAPISwapURL)
	payload := map[string]any{
		"quoteResponse":             quoteResponse,
		"userPublicKey":             w.PublicKey(),
		"wrapAndUnwrapSol":          true,
		"dynamicComputeUnitLimit":   true,
		"prioritizationFeeLamports": w.cfg.PriorityFeeLamports,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	var body []byte
	var lastErr error
	for ti, target := range targets {
		u, err := ValidateHTTPSURL(target.rawURL)
		if err != nil {
			lastErr = err
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(b))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		setStandardJSONHeaders(req)
		if target.useKey && apiKey != "" {
			req.Header.Set("x-api-key", apiKey)
		}
		resp, doErr := w.client().Do(req)
		if doErr != nil {
			lastErr = errors.New(sanitizeNetworkError(doErr))
			if ti+1 < len(targets) && ctx.Err() == nil {
				continue
			}
			return "", lastErr
		}
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxWalletHTTPBytes))
		status := resp.StatusCode
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if status == http.StatusOK {
			body = respBody
			lastErr = nil
			break
		}
		lastErr = formatJupiterHTTPError(status, apiKey != "", respBody)
		if ti+1 < len(targets) && shouldFallbackJupiterStatus(status) && ctx.Err() == nil {
			continue
		}
		return "", lastErr
	}
	if lastErr != nil {
		return "", lastErr
	}
	var parsed struct {
		SwapTransaction string `json:"swapTransaction"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.SwapTransaction == "" {
		return "", errors.New("missing swapTransaction in Jupiter response")
	}
	return parsed.SwapTransaction, nil
}

// SimulateTransaction runs Solana RPC simulateTransaction (Stage 2 dry-run & Stage 3 preflight).
func (w *WalletClient) SimulateTransaction(txB64 string) (bool, string, error) {
	return w.SimulateTransactionContext(context.Background(), txB64)
}

func (w *WalletClient) SimulateTransactionContext(ctx context.Context, txB64 string) (bool, string, error) {
	params := []any{
		txB64,
		map[string]any{
			"encoding":               "base64",
			"sigVerify":              false,
			"replaceRecentBlockhash": true,
			"commitment":             "processed",
		},
	}
	raw, err := w.rpcCallContext(ctx, "simulateTransaction", params)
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

// SendTransaction broadcasts a signed base64 transaction to Solana RPC when live mode is armed.
func (w *WalletClient) SendTransaction(signedTxB64 string) (string, error) {
	return w.SendTransactionContext(context.Background(), signedTxB64)
}

func (w *WalletClient) SendTransactionContext(ctx context.Context, signedTxB64 string) (string, error) {
	if w.cfg == nil {
		return "", errors.New("wallet config missing")
	}
	if armed, reason := w.cfg.IsLiveExecutionArmed(); !armed {
		return "", errors.New("live execution blocked: " + reason)
	}
	params := []any{
		signedTxB64,
		map[string]any{
			"encoding":            "base64",
			"skipPreflight":       false,
			"preflightCommitment": "confirmed",
			"maxRetries":          3,
		},
	}
	raw, err := w.rpcCallContext(ctx, "sendTransaction", params)
	if err != nil {
		return "", err
	}
	var sig string
	if err := json.Unmarshal(raw, &sig); err != nil || sig == "" {
		return "", errors.New("empty signature from sendTransaction")
	}
	return sig, nil
}

// ConfirmTransactionContext polls Solana RPC getSignatureStatuses until the transaction reaches
// confirmed/finalized status, fails on-chain, or hits the timeout.
func (w *WalletClient) ConfirmTransactionContext(ctx context.Context, sig string, timeout time.Duration) error {
	if strings.TrimSpace(sig) == "" {
		return errors.New("empty signature")
	}
	if timeout <= 0 {
		timeout = time.Duration(DefaultTxConfirmSec) * time.Second
	}
	interval := w.pollInterval
	if interval <= 0 {
		interval = 1500 * time.Millisecond
	}
	confirmCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		raw, err := w.rpcCallContext(confirmCtx, "getSignatureStatuses", []any{
			[]string{sig},
			map[string]any{"searchTransactionHistory": true},
		})
		if err == nil {
			var res struct {
				Value []*struct {
					Err                any    `json:"err"`
					ConfirmationStatus string `json:"confirmationStatus"`
				} `json:"value"`
			}
			if json.Unmarshal(raw, &res) == nil && len(res.Value) > 0 && res.Value[0] != nil {
				st := res.Value[0]
				if st.Err != nil {
					errB, _ := json.Marshal(st.Err)
					return fmt.Errorf("tx error: %s", string(errB))
				}
				if st.ConfirmationStatus == "confirmed" || st.ConfirmationStatus == "finalized" {
					return nil
				}
			}
		}

		timer := time.NewTimer(interval)
		select {
		case <-confirmCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrTxConfirmTimeout
		case <-timer.C:
		}
	}
}

// GetBalanceSOL queries native SOL balance via Solana RPC.
func (w *WalletClient) GetBalanceSOL(pubkey string) (float64, error) {
	return w.GetBalanceSOLContext(context.Background(), pubkey)
}

func (w *WalletClient) GetBalanceSOLContext(ctx context.Context, pubkey string) (float64, error) {
	raw, err := w.rpcCallContext(ctx, "getBalance", []any{pubkey, map[string]any{"commitment": "confirmed"}})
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
	return w.GetTokenBalanceRawContext(context.Background(), ownerPubkey, mint)
}

func (w *WalletClient) GetTokenBalanceRawContext(ctx context.Context, ownerPubkey, mint string) (uint64, error) {
	raw, err := w.rpcCallContext(ctx, "getTokenAccountsByOwner", []any{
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
	return w.rpcCallContext(context.Background(), method, params)
}

func isIdempotentRPCMethod(method string) bool {
	switch method {
	case "getBalance", "getTokenAccountsByOwner", "getAccountInfo", "getSignatureStatuses", "simulateTransaction", "getLatestBlockhash":
		return true
	default:
		return false
	}
}

func (w *WalletClient) rpcCallContext(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if w.cfg == nil {
		return nil, errors.New("wallet config missing")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	u, err := ValidateHTTPSRPCURL(w.cfg.SolanaRPCURL)
	if err != nil {
		return nil, fmt.Errorf("invalid SOLANA_RPC_URL: %w", err)
	}
	reqBody, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}

	client := w.client()
	maxAttempts := 1
	if isIdempotentRPCMethod(method) {
		maxAttempts = 2
	}

	var resp *http.Response
	var body []byte
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(reqBody))
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("Content-Type", "application/json")
		setStandardJSONHeaders(req)

		resp, err = client.Do(req)
		if err != nil {
			if attempt+1 < maxAttempts && isTransientNetworkError(ctx, err) {
				client.CloseIdleConnections()
				select {
				case <-ctx.Done():
					return nil, errors.New(sanitizeNetworkError(ctx.Err()))
				case <-time.After(250 * time.Millisecond):
				}
				continue
			}
			return nil, errors.New(sanitizeNetworkError(err))
		}
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxWalletHTTPBytes))
		_ = resp.Body.Close()
		if err != nil {
			if attempt+1 < maxAttempts && isTransientNetworkError(ctx, err) {
				client.CloseIdleConnections()
				continue
			}
			return nil, errors.New(sanitizeNetworkError(err))
		}
		if (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout) && attempt+1 < maxAttempts {
			client.CloseIdleConnections()
			select {
			case <-ctx.Done():
				return nil, errors.New(sanitizeNetworkError(ctx.Err()))
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}
		break
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail, _ := extractProviderErrorDetail(body)
		if detail != "" {
			return nil, fmt.Errorf("rpc HTTP %d: %s", resp.StatusCode, detail)
		}
		return nil, fmt.Errorf("rpc HTTP %d", resp.StatusCode)
	}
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
		return nil, fmt.Errorf("rpc error %d: %s", envelope.Error.Code, redactSecretsInText(envelope.Error.Message))
	}
	return envelope.Result, nil
}

func (w *WalletClient) fetchSolPriceUSD() float64 {
	return w.fetchSolPriceUSDContext(context.Background())
}

func (w *WalletClient) fetchSolPriceUSDContext(ctx context.Context) float64 {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DexScreenerPairsURL+url.PathEscape(SolMint), nil)
	if err != nil {
		return 150.0
	}
	setStandardJSONHeaders(req)
	resp, err := w.client().Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var p struct {
				Pairs []struct {
					ChainID   string `json:"chainId"`
					PriceUSD  string `json:"priceUsd"`
					Liquidity struct {
						USD float64 `json:"usd"`
					} `json:"liquidity"`
				} `json:"pairs"`
			}
			if json.NewDecoder(io.LimitReader(resp.Body, maxWalletHTTPBytes)).Decode(&p) == nil {
				bestPrice := 0.0
				bestLiq := -1.0
				for _, pair := range p.Pairs {
					if pair.ChainID != "" && !strings.EqualFold(pair.ChainID, "solana") {
						continue
					}
					f, err := strconv.ParseFloat(pair.PriceUSD, 64)
					if err != nil || !isFinite(f) || f <= 1.0 {
						continue
					}
					liq := pair.Liquidity.USD
					if !isFinite(liq) || liq < 0 {
						liq = 0
					}
					if liq > bestLiq {
						bestLiq = liq
						bestPrice = f
					}
				}
				if bestPrice > 1.0 {
					return bestPrice
				}
			}
		}
	}
	// Fallback: Jupiter Price API v2 for SOL/USD.
	jupReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.jup.ag/price/v2?ids="+SolMint, nil)
	if err == nil {
		setStandardJSONHeaders(jupReq)
		jupResp, err := w.client().Do(jupReq)
		if err == nil {
			defer jupResp.Body.Close()
			if jupResp.StatusCode == http.StatusOK {
				var jp struct {
					Data map[string]struct {
						Price string `json:"price"`
					} `json:"data"`
				}
				if json.NewDecoder(io.LimitReader(jupResp.Body, maxWalletHTTPBytes)).Decode(&jp) == nil {
					if entry, ok := jp.Data[SolMint]; ok {
						if f, err := strconv.ParseFloat(strings.TrimSpace(entry.Price), 64); err == nil && isFinite(f) && f > 1.0 {
							return f
						}
					}
				}
			}
		}
	}
	return 150.0
}

// parseSolanaPrivateKey accepts Base58 64-byte/32-byte keypair, JSON byte array "[1,2,...]",
// comma-separated byte list "1,2,...", 64/128-char hex (with optional 0x prefix),
// or a small regular file path (<= 4 KiB) to keypair.json.
func parseSolanaPrivateKey(input string) (ed25519.PrivateKey, ed25519.PublicKey, string, error) {
	s := strings.TrimSpace(input)
	s = strings.Trim(s, `"'`)
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil, "", errors.New("empty private key")
	}
	if info, err := os.Stat(s); err == nil && info.Mode().IsRegular() && info.Size() <= 4096 {
		if b, err := os.ReadFile(s); err == nil {
			s = strings.TrimSpace(strings.Trim(strings.TrimSpace(string(b)), `"'`))
		}
	}
	var raw []byte
	parseJSONBytes := func(src string) ([]byte, error) {
		var nums []int
		if err := json.Unmarshal([]byte(src), &nums); err != nil {
			return nil, err
		}
		out := make([]byte, len(nums))
		for i, v := range nums {
			if v < 0 || v > 255 {
				return nil, fmt.Errorf("byte out of range at index %d: %d", i, v)
			}
			out[i] = byte(v)
		}
		return out, nil
	}
	switch {
	case strings.HasPrefix(s, "["):
		var err error
		raw, err = parseJSONBytes(s)
		if err != nil {
			return nil, nil, "", err
		}
	case strings.Contains(s, ","):
		var err error
		raw, err = parseJSONBytes("[" + s + "]")
		if err != nil {
			return nil, nil, "", err
		}
	default:
		hexCandidate := strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
		if len(hexCandidate) == 64 || len(hexCandidate) == 128 {
			if decoded, err := hex.DecodeString(hexCandidate); err == nil {
				raw = decoded
			}
		}
		if len(raw) == 0 {
			var err error
			raw, err = base58Decode(s)
			if err != nil {
				return nil, nil, "", err
			}
		}
	}
	if len(raw) == 32 {
		priv := ed25519.NewKeyFromSeed(raw)
		pub := priv.Public().(ed25519.PublicKey)
		return priv, pub, base58Encode(pub), nil
	}
	if len(raw) == 64 {
		derived := ed25519.NewKeyFromSeed(raw[:32])
		derivedPub := derived.Public().(ed25519.PublicKey)
		if !bytes.Equal(derivedPub, raw[32:]) {
			return nil, nil, "", errors.New("keypair public key does not match seed")
		}
		return derived, derivedPub, base58Encode(derivedPub), nil
	}
	return nil, nil, "", fmt.Errorf("invalid keypair length: %d", len(raw))
}

const b58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func isValidSolanaMint(s string) bool {
	if len(s) < 32 || len(s) > 44 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(b58Alphabet, s[i]) < 0 {
			return false
		}
	}
	return true
}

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
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	return string(runes[:max]) + "..."
}
