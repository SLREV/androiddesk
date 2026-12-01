package desk

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	LiveConfirmPhrase    = "I_UNDERSTAND_REAL_MONEY"
	EquityStartUSD       = 150.0
	// MaxSizePct is the legacy fallback (share of equity per position) used only when
	// DESK_FIXED_TRADE_USD=0. The default sizing is a fixed USD amount per position.
	MaxSizePct              = 0.08
	DefaultFixedTradeUSD    = 2.0
	MinFixedTradeUSD        = 0.05
	MaxFixedTradeUSD        = MaxLiveTradeCapUSD
	MaxOpenPositions        = 3
	MinAllowedOpenPositions = 1
	MaxAllowedOpenPositions = 20
	// DefaultGhostReconcileSec is how often (in seconds) live positions are re-checked
	// against their real on-chain SPL balance so positions sold outside the bot
	// (e.g. manually from Phantom) release their slot instead of retrying a dead sell.
	DefaultGhostReconcileSec = 60
	MinGhostReconcileSec     = 0 // 0 disables the reconcile pass
	MaxGhostReconcileSec     = 3600
	StopPct     = -6.0
	MaxHoldHours = 4.0

	// Stop loss is configurable so a slow/stale price feed cannot hide a larger drawdown.
	MinStopLossPct = -25.0
	MaxStopLossPct = -1.0
	// Price staleness: warn (and surface it in the dashboard) when a position mark is older than this.
	DefaultPriceStaleSec = 120
	MinPriceStaleSec     = 15
	MaxPriceStaleSec     = 3600

	// Take-profit ladder: sell a fraction of the position at the first target, then let the rest
	// run until the second target or the trailing floor.
	DefaultTakeProfitPct    = 30.0
	MinTakeProfitPct        = 10.0
	MaxTakeProfitPct        = 1000.0
	DefaultTakeProfitFrac   = 0.5
	MinTakeProfitFrac       = 0.1
	MaxTakeProfitFrac       = 1.0
	DefaultTakeProfit2Pct   = 100.0
	// Continuous trailing ratchet: floor = peak - giveback, armed once peak >= arm, never lowering.
	DefaultTrailArmPct      = 10.0
	MinTrailArmPct          = 5.0
	MaxTrailArmPct          = 200.0
	DefaultTrailGivebackPct = 10.0
	MinTrailGivebackPct     = 3.0
	MaxTrailGivebackPct     = 50.0
	BreakevenLockArmPct     = 15.0
	BreakevenLockPct        = 2.0
	DayStopPct           = -15.0
	MinAnalystScore      = 70
	DefaultIntervalSec   = 8.0
	MinIntervalSec       = 2.0
	MaxIntervalSec       = 86400.0
	DefaultCooldownSec   = 300.0
	MaxCooldownSec       = 86400.0
	DefaultPort            = 8789
	DefaultTxConfirmSec    = 45
	MinTxConfirmSec        = 10
	MaxTxConfirmSec        = 180
	DefaultMaxPriceImpact    = 5.0
	DefaultMinLiquidityUSD   = 40000.0
	MinAllowedLiquidityUSD   = 5000.0
	MaxAllowedLiquidityUSD   = 500000.0
	DefaultMaxTop10Pct       = 25.0
	MinAllowedTop10Pct       = 10.0
	MaxAllowedTop10Pct       = 50.0
	DefaultMinLPLockedPct    = 90.0
	MinAllowedLPLockedPct    = 50.0
	DefaultMaxChange1hPct    = 35.0
	MinAllowedChange1hPct    = 20.0
	MaxAllowedChange1hPct    = 300.0

	// DefaultPriorityFeeLamports keeps a swap near 0.00001 SOL of priority fee (~0.2% of a small
	// position) instead of the ~1% charged by the previous 50000-lamport default.
	DefaultPriorityFeeLamports = 10000

	DefaultTrenchesMaxAgeMin = 360.0
	MinAllowedTrenchesAgeMin = 0.0
	MaxAllowedTrenchesAgeMin = 1440.0
	MinLiveSolForGas         = 0.005
	MaxLiveTradeCapUSD       = 10000.0
	MaxEnvFileBytes          = 65536
	DexScreenerBoostsURL     = "https://api.dexscreener.com/token-boosts/latest/v1"
	DexScreenerTopBoostsURL  = "https://api.dexscreener.com/token-boosts/top/v1"
	DexScreenerProfilesURL   = "https://api.dexscreener.com/token-profiles/latest/v1"
	DexScreenerPairsURL      = "https://api.dexscreener.com/latest/dex/tokens/"
	GeckoTerminalTrendingURL = "https://api.geckoterminal.com/api/v2/networks/solana/trending_pools"
	GeckoTerminalNewPoolsURL = "https://api.geckoterminal.com/api/v2/networks/solana/new_pools"
	JupiterQuoteURL          = "https://lite-api.jup.ag/swap/v1/quote"
	JupiterSwapURL           = "https://lite-api.jup.ag/swap/v1/swap"
	JupiterAPIQuoteURL       = "https://api.jup.ag/swap/v1/quote"
	JupiterAPISwapURL        = "https://api.jup.ag/swap/v1/swap"
	SolMint                  = "So11111111111111111111111111111111111111112"
	UsdcMint                 = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	UsdtMint                 = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"
	VercelGatewayBaseURL     = "https://ai-gateway.vercel.sh/v1"
	XAIBaseURL               = "https://api.x.ai/v1"
	DefaultXAIModel          = "grok-4-1-fast"
)

// Config holds runtime settings loaded from external .env and environment variables.
type Config struct {
	DataDir             string
	EnvPath             string
	EnvFilesLoaded      []string
	ExecutionMode       string // "paper", "dryrun", or "live"
	Paper               bool
	LiveConfirm         string
	MaxLiveTradeUSD     float64
	// FixedTradeUSD is the notional USD size of every new position (0 = legacy % of equity).
	FixedTradeUSD       float64
	MinSolForGas        float64
	GrokModel           string
	GrokCooldownSec     float64
	XAIAPIKey           string
	AIGatewayAPIKey     string
	DirectLLMAPIKey     string
	LLMProvider         string
	LLMGate             string // "advisory" or "veto"
	LLMBaseURL          string
	LLMModel            string
	LLMAPIKey           string
	DirectLLMBaseURL    string
	DirectLLMModel      string
	XAIModel            string
	XAIXSearch          bool
	XAIWebSearch        bool
	XAIAllowedHandles   string
	LLMEnabled          bool
	Bind                string
	Port                int
	Mode                string
	IntervalSec         float64
	SolanaRPCURL        string
	SolanaPublicKey     string
	SolanaPrivateKey    string
	JupiterAPIKey       string
	JupiterSwapURL      string
	RugCheckBaseURL     string
	SlippageBps         int
	PriorityFeeLamports int
	TxConfirmTimeoutSec int
	MaxPriceImpactPct   float64
	MinLiquidityUSD     float64
	MaxTop10Pct         float64
	MinLPLockedPct      float64
	MaxChange1hPct      float64
	StopLossPct         float64
	PriceStaleSec       int
	TakeProfitPct       float64
	TakeProfitFrac      float64
	TakeProfit2Pct      float64
	TrailArmPct         float64
	TrailGivebackPct    float64
	AllowSafeToken2022  bool
	TrenchesEnabled     bool
	TrenchesMaxAgeMin   float64
	MaxOpenPositions    int
	GhostReconcileSec   int
	// AutoCloseATA closes a token account (recovering its rent) once the bot fully exits the
	// position, and enables the one-click "Klaim Rent" sweep.
	AutoCloseATA bool
}

// ValidateHTTPSURL enforces an HTTPS endpoint with a non-empty host and no credentials, query, or fragment.
func ValidateHTTPSURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("endpoint must be a valid HTTPS URL without query or credentials")
	}
	return u, nil
}

// ValidateHTTPSRPCURL enforces an HTTPS RPC URL with a non-empty host and no userinfo/fragment.
// Query parameters (e.g. Helius ?api-key=...) are allowed because RPC requests POST directly to the URL.
func ValidateHTTPSRPCURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty URL")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return nil, errors.New("invalid characters in URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("SOLANA_RPC_URL must be a valid HTTPS URL without userinfo or fragment")
	}
	return u, nil
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func parseFiniteFloat(raw string, fallback float64) float64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || !isFinite(v) {
		return fallback
	}
	return v
}

func clampIntervalSec(v float64) float64 {
	if !isFinite(v) || v <= 0 {
		return DefaultIntervalSec
	}
	if v < MinIntervalSec {
		return MinIntervalSec
	}
	if v > MaxIntervalSec {
		return MaxIntervalSec
	}
	return v
}

func clampCooldownSec(v float64) float64 {
	if !isFinite(v) || v < 0 {
		return DefaultCooldownSec
	}
	if v > MaxCooldownSec {
		return MaxCooldownSec
	}
	return v
}

func parseDotEnvValue(raw string) string {
	val := strings.TrimSpace(raw)
	if val == "" {
		return ""
	}
	if val[0] == '"' || val[0] == '\'' {
		quote := val[0]
		if end := strings.IndexByte(val[1:], quote); end >= 0 {
			inner := val[1 : end+1]
			rest := strings.TrimSpace(val[end+2:])
			if rest == "" || strings.HasPrefix(rest, "#") {
				return inner
			}
		}
	}
	if i := strings.Index(val, " #"); i >= 0 {
		val = strings.TrimSpace(val[:i])
	}
	return val
}

func readDotEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	values := map[string]string{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), 128*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		if !isValidEnvKey(key) {
			continue
		}
		val := parseDotEnvValue(line[idx+1:])
		if strings.ContainsAny(val, "\r\n\x00") {
			continue
		}
		values[key] = val
	}
	return values, scanner.Err()
}

// LoadDotEnvFile is retained for callers that explicitly want process environment mutation.
func LoadDotEnvFile(path string) bool {
	values, err := readDotEnvFile(path)
	if err != nil {
		return false
	}
	for key, val := range values {
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return true
}

func isValidEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i, r := range k {
		if i == 0 && !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_') {
			return false
		}
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}

// UpdateDotEnvFile updates or removes specific KEY=VALUE pairs in a .env file atomically
// while preserving comments, formatting, and untouched keys.
func UpdateDotEnvFile(path string, updates map[string]string, removals []string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("env file path is not configured")
	}
	removeSet := make(map[string]bool, len(removals))
	for _, k := range removals {
		if !isValidEnvKey(k) {
			return fmt.Errorf("invalid env key: %q", k)
		}
		removeSet[k] = true
	}
	cleanUpdates := make(map[string]string, len(updates))
	for k, v := range updates {
		if !isValidEnvKey(k) {
			return fmt.Errorf("invalid env key: %q", k)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("invalid control character in value for %s", k)
		}
		if !removeSet[k] {
			cleanUpdates[k] = v
		}
	}

	var existingLines []string
	if data, err := os.ReadFile(path); err == nil {
		if len(data) > MaxEnvFileBytes {
			return errors.New("existing .env file exceeds 64 KB limit")
		}
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		existingLines = strings.Split(text, "\n")
		for len(existingLines) > 0 && existingLines[len(existingLines)-1] == "" {
			existingLines = existingLines[:len(existingLines)-1]
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	written := make(map[string]bool, len(cleanUpdates))
	outLines := make([]string, 0, len(existingLines)+len(cleanUpdates))
	for _, rawLine := range existingLines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			candidate := strings.TrimSpace(strings.TrimPrefix(trimmed, "export "))
			if idx := strings.IndexByte(candidate, '='); idx > 0 {
				key := strings.TrimSpace(candidate[:idx])
				if removeSet[key] {
					continue
				}
				if newVal, ok := cleanUpdates[key]; ok {
					if !written[key] {
						outLines = append(outLines, formatEnvLine(key, newVal))
						written[key] = true
					}
					continue
				}
			}
		}
		outLines = append(outLines, rawLine)
	}

	remainingKeys := make([]string, 0, len(cleanUpdates))
	for k := range cleanUpdates {
		if !written[k] {
			remainingKeys = append(remainingKeys, k)
		}
	}
	sort.Strings(remainingKeys)
	for _, k := range remainingKeys {
		outLines = append(outLines, formatEnvLine(k, cleanUpdates[k]))
	}

	content := strings.Join(outLines, "\n")
	if content != "" {
		content += "\n"
	}
	if len(content) > MaxEnvFileBytes {
		return errors.New("updated .env exceeds 64 KB limit")
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func formatEnvLine(key, val string) string {
	if strings.Contains(val, " #") || strings.HasPrefix(val, " ") || strings.HasSuffix(val, " ") {
		if !strings.Contains(val, "\"") {
			return fmt.Sprintf("%s=%q", key, val)
		}
	}
	return key + "=" + val
}

// LoadConfig loads external .env files (explicit envPath, or next to executable/cwd when envPath is empty) and builds Config.
func LoadConfig(envPath string) *Config {
	var candidates []string
	resolvedEnvPath := ""
	if strings.TrimSpace(envPath) != "" {
		abs, err := filepath.Abs(envPath)
		if err != nil {
			abs = envPath
		}
		resolvedEnvPath = abs
		candidates = append(candidates, abs)
	} else {
		if exe, err := os.Executable(); err == nil {
			exeDir := filepath.Dir(exe)
			candidates = append(candidates, filepath.Join(exeDir, ".env"))
		}
		if cwd, err := os.Getwd(); err == nil {
			candidates = append(candidates, filepath.Join(cwd, ".env"))
			candidates = append(candidates, filepath.Join(cwd, "desk", ".env"))
		}
	}

	seen := map[string]bool{}
	var loaded []string
	values := map[string]string{}
	for _, p := range candidates {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		if fileValues, err := readDotEnvFile(abs); err == nil {
			loaded = append(loaded, abs)
			if resolvedEnvPath == "" {
				resolvedEnvPath = abs
			}
			for k, v := range fileValues {
				if _, exists := values[k]; !exists {
					values[k] = v
				}
			}
		}
	}

	lookup := func(key string) string {
		if value, ok := os.LookupEnv(key); ok {
			return value
		}
		return values[key]
	}
	getEnv := func(key, fallback string) string {
		if v := strings.TrimSpace(lookup(key)); v != "" {
			return v
		}
		return fallback
	}
	getEnvFloat := func(key string, fallback float64) float64 {
		return parseFiniteFloat(lookup(key), fallback)
	}
	getEnvInt := func(key string, fallback int) int {
		if v, err := strconv.Atoi(strings.TrimSpace(lookup(key))); err == nil {
			return v
		}
		return fallback
	}

	defaultDataDir := "data"
	if exe, err := os.Executable(); err == nil {
		defaultDataDir = filepath.Join(filepath.Dir(exe), "data")
	}

	execMode := strings.ToLower(strings.TrimSpace(getEnv("DESK_EXECUTION_MODE", "paper")))
	if execMode != "live" && execMode != "dryrun" {
		execMode = "paper"
	}

	// Vercel and xAI 2026 presets each have a fixed endpoint and separate credential.
	// This prevents keys or custom base URLs from leaking across providers.
	provider := strings.ToLower(getEnv("DESK_LLM_PROVIDER", "openai-compatible"))
	directLLMKey := cleanAPIKey(lookup("DESK_LLM_API_KEY"))
	xaiKey := cleanAPIKey(lookup("XAI_API_KEY"))
	aiGatewayKey := cleanAPIKey(lookup("AI_GATEWAY_API_KEY"))

	xaiModel := getEnv("DESK_XAI_MODEL", DefaultXAIModel)
	xaiXSearch := !strings.EqualFold(getEnv("DESK_XAI_X_SEARCH", "true"), "false")
	xaiWebSearch := strings.EqualFold(getEnv("DESK_XAI_WEB_SEARCH", "false"), "true")
	xaiAllowedHandles := strings.TrimSpace(lookup("DESK_XAI_ALLOWED_HANDLES"))

	directLLMBaseURL := getEnv("DESK_LLM_BASE_URL", XAIBaseURL)
	directLLMModel := getEnv("DESK_LLM_MODEL", getEnv("DESK_GROK_MODEL", "grok-4.7"))
	llmBaseURL := directLLMBaseURL
	llmModel := directLLMModel
	llmAPIKey := directLLMKey
	if llmAPIKey == "" {
		llmAPIKey = xaiKey
	}
	switch provider {
	case "vercel":
		llmBaseURL = VercelGatewayBaseURL
		llmModel = getEnv("DESK_LLM_MODEL", "openai/gpt-4o-mini")
		llmAPIKey = aiGatewayKey
	case "xai":
		llmBaseURL = XAIBaseURL
		llmModel = xaiModel
		llmAPIKey = xaiKey
	case "openai-compatible":
		// Keep the existing custom endpoint and xAI fallback behavior.
	default:
		// Reject misspelled providers rather than routing a key to the wrong host.
		llmBaseURL, llmAPIKey = "", ""
	}

	port := getEnvInt("DESK_PORT", DefaultPort)
	if port < 0 || port > 65535 {
		port = DefaultPort
	}

	maxLiveTradeUSD := getEnvFloat("DESK_MAX_LIVE_TRADE_USD", 2.0)
	if maxLiveTradeUSD <= 0 {
		maxLiveTradeUSD = 2.0
	} else if maxLiveTradeUSD > MaxLiveTradeCapUSD {
		maxLiveTradeUSD = MaxLiveTradeCapUSD
	}
	fixedTradeUSD := getEnvFloat("DESK_FIXED_TRADE_USD", DefaultFixedTradeUSD)
	if !isFinite(fixedTradeUSD) || fixedTradeUSD < 0 {
		fixedTradeUSD = DefaultFixedTradeUSD
	} else if fixedTradeUSD > 0 && fixedTradeUSD < MinFixedTradeUSD {
		fixedTradeUSD = MinFixedTradeUSD
	} else if fixedTradeUSD > MaxFixedTradeUSD {
		fixedTradeUSD = MaxFixedTradeUSD
	}
	minSolForGas := getEnvFloat("DESK_MIN_SOL_FOR_GAS", 0.01)
	if minSolForGas < 0 {
		minSolForGas = 0.01
	}

	slippageBps := getEnvInt("DESK_SLIPPAGE_BPS", 150)
	if slippageBps < 1 {
		slippageBps = 1
	} else if slippageBps > 5000 {
		slippageBps = 5000
	}

	priorityFee := getEnvInt("DESK_PRIORITY_FEE_LAMPORTS", DefaultPriorityFeeLamports)
	if priorityFee < 0 {
		priorityFee = 0
	} else if priorityFee > 10000000 {
		priorityFee = 10000000
	}

	txConfirmSec := getEnvInt("DESK_TX_CONFIRM_TIMEOUT_SEC", DefaultTxConfirmSec)
	if txConfirmSec < MinTxConfirmSec {
		txConfirmSec = MinTxConfirmSec
	} else if txConfirmSec > MaxTxConfirmSec {
		txConfirmSec = MaxTxConfirmSec
	}

	maxPriceImpact := getEnvFloat("DESK_MAX_PRICE_IMPACT_PCT", DefaultMaxPriceImpact)
	if maxPriceImpact < 0.5 {
		maxPriceImpact = 0.5
	} else if maxPriceImpact > 25.0 {
		maxPriceImpact = 25.0
	}

	minLiquidityUSD := getEnvFloat("DESK_MIN_LIQUIDITY_USD", DefaultMinLiquidityUSD)
	if minLiquidityUSD < MinAllowedLiquidityUSD {
		minLiquidityUSD = MinAllowedLiquidityUSD
	} else if minLiquidityUSD > MaxAllowedLiquidityUSD {
		minLiquidityUSD = MaxAllowedLiquidityUSD
	}

	maxTop10Pct := getEnvFloat("DESK_MAX_TOP10_PCT", DefaultMaxTop10Pct)
	if maxTop10Pct < MinAllowedTop10Pct {
		maxTop10Pct = MinAllowedTop10Pct
	} else if maxTop10Pct > MaxAllowedTop10Pct {
		maxTop10Pct = MaxAllowedTop10Pct
	}

	minLPLockedPct := getEnvFloat("DESK_MIN_LP_LOCKED_PCT", DefaultMinLPLockedPct)
	if minLPLockedPct < MinAllowedLPLockedPct {
		minLPLockedPct = MinAllowedLPLockedPct
	} else if minLPLockedPct > 100.0 {
		minLPLockedPct = 100.0
	}

	maxChange1hPct := getEnvFloat("DESK_MAX_CHANGE_1H_PCT", DefaultMaxChange1hPct)
	if maxChange1hPct < MinAllowedChange1hPct {
		maxChange1hPct = MinAllowedChange1hPct
	} else if maxChange1hPct > MaxAllowedChange1hPct {
		maxChange1hPct = MaxAllowedChange1hPct
	}
	stopLossPct := getEnvFloat("DESK_STOP_LOSS_PCT", StopPct)
	if !isFinite(stopLossPct) || stopLossPct >= 0 || stopLossPct < MinStopLossPct {
		stopLossPct = StopPct
	} else if stopLossPct > MaxStopLossPct {
		stopLossPct = MaxStopLossPct
	}
	priceStaleSec := getEnvInt("DESK_PRICE_STALE_SEC", DefaultPriceStaleSec)
	if priceStaleSec < MinPriceStaleSec {
		priceStaleSec = MinPriceStaleSec
	} else if priceStaleSec > MaxPriceStaleSec {
		priceStaleSec = MaxPriceStaleSec
	}

	takeProfitPct := getEnvFloat("DESK_TAKE_PROFIT_PCT", DefaultTakeProfitPct)
	if !isFinite(takeProfitPct) || takeProfitPct < MinTakeProfitPct {
		takeProfitPct = DefaultTakeProfitPct
	} else if takeProfitPct > MaxTakeProfitPct {
		takeProfitPct = MaxTakeProfitPct
	}
	takeProfitFrac := getEnvFloat("DESK_TAKE_PROFIT_FRAC", DefaultTakeProfitFrac)
	if !isFinite(takeProfitFrac) || takeProfitFrac < MinTakeProfitFrac || takeProfitFrac > MaxTakeProfitFrac {
		takeProfitFrac = DefaultTakeProfitFrac
	}
	takeProfit2Pct := getEnvFloat("DESK_TAKE_PROFIT2_PCT", DefaultTakeProfit2Pct)
	if !isFinite(takeProfit2Pct) || takeProfit2Pct > MaxTakeProfitPct {
		takeProfit2Pct = DefaultTakeProfit2Pct
	}
	if takeProfit2Pct <= takeProfitPct {
		takeProfit2Pct = round2(takeProfitPct * 2)
	}
	trailArmPct := getEnvFloat("DESK_TRAIL_ARM_PCT", DefaultTrailArmPct)
	if !isFinite(trailArmPct) || trailArmPct < MinTrailArmPct {
		trailArmPct = DefaultTrailArmPct
	} else if trailArmPct > MaxTrailArmPct {
		trailArmPct = MaxTrailArmPct
	}
	trailGivebackPct := getEnvFloat("DESK_TRAIL_GIVEBACK_PCT", DefaultTrailGivebackPct)
	if !isFinite(trailGivebackPct) || trailGivebackPct < MinTrailGivebackPct {
		trailGivebackPct = DefaultTrailGivebackPct
	} else if trailGivebackPct > MaxTrailGivebackPct {
		trailGivebackPct = MaxTrailGivebackPct
	}
	if trailGivebackPct > trailArmPct {
		trailGivebackPct = trailArmPct
	}

	allowSafeToken2022 := strings.EqualFold(getEnv("DESK_ALLOW_SAFE_TOKEN2022", "false"), "true")
	trenchesEnabled := strings.EqualFold(getEnv("DESK_TRENCHES_ENABLED", "false"), "true")
	trenchesMaxAgeMin := getEnvFloat("DESK_TRENCHES_MAX_AGE_MIN", DefaultTrenchesMaxAgeMin)
	if trenchesMaxAgeMin < MinAllowedTrenchesAgeMin {
		trenchesMaxAgeMin = MinAllowedTrenchesAgeMin
	} else if trenchesMaxAgeMin > MaxAllowedTrenchesAgeMin {
		trenchesMaxAgeMin = MaxAllowedTrenchesAgeMin
	}
	maxOpenPositions := getEnvInt("DESK_MAX_OPEN_POSITIONS", MaxOpenPositions)
	if maxOpenPositions < MinAllowedOpenPositions {
		maxOpenPositions = MinAllowedOpenPositions
	} else if maxOpenPositions > MaxAllowedOpenPositions {
		maxOpenPositions = MaxAllowedOpenPositions
	}
	autoCloseATA := !strings.EqualFold(strings.TrimSpace(getEnv("DESK_AUTO_CLOSE_ATA", "true")), "false")
	ghostReconcileSec := getEnvInt("DESK_GHOST_RECONCILE_SEC", DefaultGhostReconcileSec)
	if ghostReconcileSec < MinGhostReconcileSec {
		ghostReconcileSec = MinGhostReconcileSec
	} else if ghostReconcileSec > MaxGhostReconcileSec {
		ghostReconcileSec = MaxGhostReconcileSec
	}

	llmGate := strings.ToLower(strings.TrimSpace(getEnv("DESK_LLM_GATE", "advisory")))
	if llmGate != "veto" {
		llmGate = "advisory"
	}

	dataDir := getEnv("DESK_DATA_DIR", defaultDataDir)
	if resolvedEnvPath == "" {
		resolvedEnvPath = filepath.Join(dataDir, ".env")
	}

	rugCheckURL := strings.TrimSpace(lookup("DESK_RUGCHECK_BASE_URL"))
	if rugCheckURL == "" {
		rugCheckURL = getEnv("DESK_RUGCHECK_URL", DefaultRugCheckBaseURL)
	}
	jupiterAPIKey := cleanAPIKey(lookup("DESK_JUPITER_API_KEY"))
	if jupiterAPIKey == "" {
		jupiterAPIKey = cleanAPIKey(lookup("JUPITER_API_KEY"))
	}

	cfg := &Config{
		DataDir:             dataDir,
		EnvPath:             resolvedEnvPath,
		EnvFilesLoaded:      loaded,
		ExecutionMode:       execMode,
		Paper:               execMode != "live",
		LiveConfirm:         strings.TrimSpace(lookup("DESK_LIVE_CONFIRM")),
		MaxLiveTradeUSD:     maxLiveTradeUSD,
		FixedTradeUSD:       fixedTradeUSD,
		MinSolForGas:        minSolForGas,
		GrokModel:           getEnv("DESK_GROK_MODEL", "grok-4.7"),
		GrokCooldownSec:     clampCooldownSec(getEnvFloat("DESK_GROK_COOLDOWN_SEC", DefaultCooldownSec)),
		XAIAPIKey:           xaiKey,
		AIGatewayAPIKey:     aiGatewayKey,
		DirectLLMAPIKey:     directLLMKey,
		LLMProvider:         provider,
		LLMGate:             llmGate,
		LLMEnabled:          strings.EqualFold(getEnv("DESK_LLM_ENABLED", "false"), "true"),
		LLMBaseURL:          llmBaseURL,
		LLMModel:            llmModel,
		LLMAPIKey:           llmAPIKey,
		DirectLLMBaseURL:    directLLMBaseURL,
		DirectLLMModel:      directLLMModel,
		XAIModel:            xaiModel,
		XAIXSearch:          xaiXSearch,
		XAIWebSearch:        xaiWebSearch,
		XAIAllowedHandles:   xaiAllowedHandles,
		Bind:                getEnv("DESK_BIND", "127.0.0.1"),
		Port:                port,
		Mode:                strings.ToLower(getEnv("DESK_MODE", "demo")),
		IntervalSec:         clampIntervalSec(getEnvFloat("DESK_INTERVAL_SEC", DefaultIntervalSec)),
		SolanaRPCURL:        strings.TrimSpace(lookup("SOLANA_RPC_URL")),
		SolanaPublicKey:     strings.TrimSpace(lookup("SOLANA_PUBLIC_KEY")),
		SolanaPrivateKey:    strings.TrimSpace(lookup("SOLANA_PRIVATE_KEY")),
		JupiterAPIKey:       jupiterAPIKey,
		JupiterSwapURL:      getEnv("DESK_JUPITER_SWAP_URL", JupiterSwapURL),
		RugCheckBaseURL:     rugCheckURL,
		SlippageBps:         slippageBps,
		PriorityFeeLamports: priorityFee,
		TxConfirmTimeoutSec: txConfirmSec,
		MaxPriceImpactPct:   maxPriceImpact,
		MinLiquidityUSD:     minLiquidityUSD,
		MaxTop10Pct:         maxTop10Pct,
		MinLPLockedPct:      minLPLockedPct,
		MaxChange1hPct:      maxChange1hPct,
		StopLossPct:         stopLossPct,
		PriceStaleSec:       priceStaleSec,
		TakeProfitPct:       takeProfitPct,
		TakeProfitFrac:      takeProfitFrac,
		TakeProfit2Pct:      takeProfit2Pct,
		TrailArmPct:         trailArmPct,
		TrailGivebackPct:    trailGivebackPct,
		AllowSafeToken2022:  allowSafeToken2022,
		TrenchesEnabled:     trenchesEnabled,
		TrenchesMaxAgeMin:   trenchesMaxAgeMin,
		MaxOpenPositions:    maxOpenPositions,
		GhostReconcileSec:   ghostReconcileSec,
		AutoCloseATA:        autoCloseATA,
	}
	if cfg.Mode != "live" {
		cfg.Mode = "demo"
	}
	return cfg
}

// IsLiveExecutionArmed verifies the full multi-layer safety lock required before any
// real-money Solana swap can be signed and broadcast on-chain.
func (c *Config) IsLiveExecutionArmed() (bool, string) {
	if c == nil {
		return false, "Konfigurasi tidak tersedia"
	}
	if c.ExecutionMode != "live" {
		return false, fmt.Sprintf("Mode eksekusi=%s (bukan live)", c.ExecutionMode)
	}
	if c.LiveConfirm != LiveConfirmPhrase {
		return false, "DESK_LIVE_CONFIRM belum diisi " + LiveConfirmPhrase
	}
	if c.Mode != "live" {
		return false, "DESK_MODE harus live untuk eksekusi on-chain"
	}
	if _, err := ValidateHTTPSRPCURL(c.SolanaRPCURL); err != nil {
		return false, "SOLANA_RPC_URL harus berupa URL HTTPS yang valid"
	}
	if _, _, _, err := parseSolanaPrivateKey(c.SolanaPrivateKey); err != nil {
		return false, "SOLANA_PRIVATE_KEY belum diset atau tidak valid"
	}
	if !isFinite(c.MaxLiveTradeUSD) || c.MaxLiveTradeUSD <= 0 {
		return false, "DESK_MAX_LIVE_TRADE_USD harus > 0"
	}
	if !isFinite(c.MinSolForGas) || c.MinSolForGas < MinLiveSolForGas {
		return false, fmt.Sprintf("DESK_MIN_SOL_FOR_GAS minimal %.3f SOL", MinLiveSolForGas)
	}
	return true, fmt.Sprintf("LIVE ARMED (cap $%.2f/trade · min gas %.3f SOL)", c.MaxLiveTradeUSD, c.MinSolForGas)
}

func (c *Config) StopFilePath() string  { return filepath.Join(c.DataDir, "STOP") }
func (c *Config) StateFilePath() string { return filepath.Join(c.DataDir, "state.json") }
func (c *Config) LogFilePath() string   { return filepath.Join(c.DataDir, "desk_log.jsonl") }
func (c *Config) TokenFilePath() string { return filepath.Join(c.DataDir, ".auth_token") }
