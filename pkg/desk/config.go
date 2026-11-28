package desk

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"math"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	LiveConfirmPhrase      = "I_UNDERSTAND_REAL_MONEY"
	// Upper bounds requested by the user; these are not permission to trade.
	HardMaxLiveTradeUSD    = 1.0
	HardMaxDailyBuyUSD     = 5.0
	HardMaxDailyLossUSD    = 2.0
	EquityStartUSD         = 150.0
	MaxSizePct             = 0.08
	MaxOpenPositions       = 3
	StopPct                = -6.0
	TakeHalfAtPct          = 100.0
	MaxHoldHours           = 4.0
	DayStopPct             = -15.0
	MinAnalystScore        = 70
	DexScreenerBoostsURL   = "https://api.dexscreener.com/token-boosts/latest/v1"
	DexScreenerPairsURL    = "https://api.dexscreener.com/latest/dex/tokens/"
	JupiterQuoteURL        = "https://lite-api.jup.ag/swap/v1/quote"
	SolMint                = "So11111111111111111111111111111111111111112"
	UsdcMint               = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
)

// TrailLevel defines a (peak_gain_pct, stop_floor_pct) trailing stop tier.
type TrailLevel struct {
	PeakPct  float64
	FloorPct float64
}

var TrailLevels = []TrailLevel{
	{PeakPct: 120.0, FloorPct: 80.0},
	{PeakPct: 60.0, FloorPct: 35.0},
	{PeakPct: 25.0, FloorPct: 12.0},
	{PeakPct: 12.0, FloorPct: 0.0},
}

// Config holds runtime settings loaded from external .env and environment variables.
type Config struct {
	DataDir             string
	EnvFilesLoaded      []string
	ExecutionMode       string // "paper", "dryrun", or "live"
	Paper               bool
	LiveConfirm         string
	MaxLiveTradeUSD     float64
	MaxDailyBuyUSD      float64
	MaxDailyLossUSD     float64
	MinSolForGas        float64
	GrokModel           string
	GrokCooldownSec     float64
	XAIAPIKey           string
	LLMBaseURL          string
	LLMModel            string
	LLMAPIKey           string
	LLMEnabled          bool
	Bind                string
	Port                int
	Mode                string
	IntervalSec         float64
	SolanaRPCURL        string
	SolanaPublicKey     string
	SolanaPrivateKey    string
	JupiterSwapURL      string
	SlippageBps         int
	PriorityFeeLamports int
}

// LoadDotEnvFile loads KEY=VALUE pairs from a .env file without overriding existing env vars.
func readDotEnvFile(path string) (map[string]string, error) {
 f, err := os.Open(path)
 if err != nil { return nil, err }
 defer f.Close()
 values := map[string]string{}
 scanner := bufio.NewScanner(f)
 for scanner.Scan() {
  line := strings.TrimSpace(scanner.Text())
  if line == "" || strings.HasPrefix(line, "#") { continue }
  line = strings.TrimPrefix(line, "export ")
  idx := strings.IndexByte(line, '=')
  if idx <= 0 { continue }
  key, val := strings.TrimSpace(line[:idx]), strings.TrimSpace(line[idx+1:])
  if !isValidEnvKey(key) { continue }
  if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) { val = val[1:len(val)-1] } else if i := strings.Index(val, " #"); i >= 0 { val = strings.TrimSpace(val[:i]) }
  values[key] = val
 }
 return values, scanner.Err()
}

// LoadDotEnvFile is retained for callers that explicitly want process environment mutation.
func LoadDotEnvFile(path string) bool {
 values, err := readDotEnvFile(path)
 if err != nil { return false }
 for key, val := range values { if _, exists := os.LookupEnv(key); !exists { _ = os.Setenv(key, val) } }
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

// LoadConfig loads external .env files (next to executable, cwd, or explicit envPath) and builds Config.
func LoadConfig(envPath string) *Config {
	var candidates []string
	if envPath != "" {
		candidates = append(candidates, envPath)
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates, filepath.Join(exeDir, ".env"))
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, ".env"))
		candidates = append(candidates, filepath.Join(cwd, "desk", ".env"))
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
            for k, v := range fileValues { if _, exists := values[k]; !exists { values[k] = v } }
        }
	}

	lookup := func(key string) string {
        if value, ok := os.LookupEnv(key); ok { return value }
        return values[key]
    }
    getEnv := func(key, fallback string) string { if v := strings.TrimSpace(lookup(key)); v != "" { return v }; return fallback }
    getEnvFloat := func(key string, fallback float64) float64 { if v, err := strconv.ParseFloat(strings.TrimSpace(lookup(key)), 64); err == nil { return v }; return fallback }
    getEnvInt := func(key string, fallback int) int { if v, err := strconv.Atoi(strings.TrimSpace(lookup(key))); err == nil { return v }; return fallback }
    // Malformed explicit safety limits must fail closed, not silently fall back.
    safetyLimit := func(key string, fallback float64) float64 {
        raw := strings.TrimSpace(lookup(key))
        if raw == "" { return fallback }
        value, err := strconv.ParseFloat(raw, 64)
        if err != nil || math.IsNaN(value) || math.IsInf(value, 0) { return 0 }
        return value
    }
	defaultDataDir := "data"
	if exe, err := os.Executable(); err == nil {
		defaultDataDir = filepath.Join(filepath.Dir(exe), "data")
	}

	execMode := strings.ToLower(strings.TrimSpace(getEnv("DESK_EXECUTION_MODE", "paper")))
	if execMode != "live" && execMode != "dryrun" {
		execMode = "paper"
	}
	// The Vercel preset has a fixed endpoint and a separate credential. This
	// prevents a leftover xAI key or custom base URL from being reused there.
	provider := strings.ToLower(getEnv("DESK_LLM_PROVIDER", "openai-compatible"))
	llmBaseURL := getEnv("DESK_LLM_BASE_URL", "https://api.x.ai/v1")
	llmModel := getEnv("DESK_LLM_MODEL", getEnv("DESK_GROK_MODEL", "grok-4.7"))
	llmAPIKey := getEnv("DESK_LLM_API_KEY", strings.TrimSpace(lookup("XAI_API_KEY")))
	switch provider {
	case "vercel":
		llmBaseURL = "https://ai-gateway.vercel.sh/v1"
		llmModel = getEnv("DESK_LLM_MODEL", "openai/gpt-4o-mini")
		llmAPIKey = strings.TrimSpace(lookup("AI_GATEWAY_API_KEY"))
	case "openai-compatible":
		// Keep the existing custom endpoint and xAI fallback behavior.
	default:
		// Reject misspelled providers rather than routing a key to the wrong host.
		llmBaseURL, llmAPIKey = "", ""
	}
	cfg := &Config{
		DataDir:             getEnv("DESK_DATA_DIR", defaultDataDir),
		EnvFilesLoaded:      loaded,
		ExecutionMode:       execMode,
		Paper:               execMode != "live",
		LiveConfirm:         strings.TrimSpace(lookup("DESK_LIVE_CONFIRM")),
		MaxLiveTradeUSD:     safetyLimit("DESK_MAX_LIVE_TRADE_USD", HardMaxLiveTradeUSD),
		MaxDailyBuyUSD:      safetyLimit("DESK_MAX_DAILY_BUY_USD", HardMaxDailyBuyUSD),
		MaxDailyLossUSD:     safetyLimit("DESK_MAX_DAILY_LOSS_USD", HardMaxDailyLossUSD),
		MinSolForGas:        getEnvFloat("DESK_MIN_SOL_FOR_GAS", 0.01),
		GrokModel:           getEnv("DESK_GROK_MODEL", "grok-4.7"),
		GrokCooldownSec:     getEnvFloat("DESK_GROK_COOLDOWN_SEC", 0.0),
		XAIAPIKey:           strings.TrimSpace(lookup("XAI_API_KEY")),
        LLMEnabled:          strings.EqualFold(getEnv("DESK_LLM_ENABLED", "false"), "true"),
        LLMBaseURL:          llmBaseURL,
        LLMModel:            llmModel,
        LLMAPIKey:           llmAPIKey,
		Bind:                getEnv("DESK_BIND", "127.0.0.1"),
		Port:                getEnvInt("DESK_PORT", 8788),
		Mode:                strings.ToLower(getEnv("DESK_MODE", "demo")),
		IntervalSec:         getEnvFloat("DESK_INTERVAL_SEC", 8.0),
		SolanaRPCURL:        strings.TrimSpace(lookup("SOLANA_RPC_URL")),
		SolanaPublicKey:     strings.TrimSpace(lookup("SOLANA_PUBLIC_KEY")),
		SolanaPrivateKey:    strings.TrimSpace(lookup("SOLANA_PRIVATE_KEY")),
		JupiterSwapURL:      getEnv("DESK_JUPITER_SWAP_URL", "https://lite-api.jup.ag/swap/v1/swap"),
		SlippageBps:         getEnvInt("DESK_SLIPPAGE_BPS", 150),
		PriorityFeeLamports: getEnvInt("DESK_PRIORITY_FEE_LAMPORTS", 50000),
	}
	if cfg.Mode != "live" {
		cfg.Mode = "demo"
	}
	return cfg
}

// IsLiveExecutionArmed checks the double-lock safety guard.
func (c *Config) IsLiveExecutionArmed() (bool, string) {
 if err := c.validateLiveLimits(); err != nil { return false, err.Error() }
 return false, "Live trading dinonaktifkan: validasi keamanan dan transaksi belum memadai. Gunakan paper/dryrun."
}

// validateLiveLimits checks configured upper bounds only. It is not a daily
// spending/loss ledger and must never be used to authorize broadcasting.
func (c *Config) validateLiveLimits() error {
    limits := []struct { name string; value, max float64 }{
        {"DESK_MAX_LIVE_TRADE_USD", c.MaxLiveTradeUSD, HardMaxLiveTradeUSD},
        {"DESK_MAX_DAILY_BUY_USD", c.MaxDailyBuyUSD, HardMaxDailyBuyUSD},
        {"DESK_MAX_DAILY_LOSS_USD", c.MaxDailyLossUSD, HardMaxDailyLossUSD},
    }
    for _, limit := range limits {
        if math.IsNaN(limit.value) || math.IsInf(limit.value, 0) || limit.value <= 0 || limit.value > limit.max {
            return fmt.Errorf("%s harus lebih dari 0 dan tidak melebihi $%.2f", limit.name, limit.max)
        }
    }
    if c.MaxLiveTradeUSD > c.MaxDailyBuyUSD { return errors.New("batas per trade melebihi batas pembelian harian") }
    return nil
}

func (c *Config) StopFilePath() string  { return filepath.Join(c.DataDir, "STOP") }
func (c *Config) StateFilePath() string { return filepath.Join(c.DataDir, "state.json") }
func (c *Config) LogFilePath() string   { return filepath.Join(c.DataDir, "desk_log.jsonl") }
func (c *Config) TokenFilePath() string { return filepath.Join(c.DataDir, ".auth_token") }

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func getEnvFloat(key string, fallback float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}
