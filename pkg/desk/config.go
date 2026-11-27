package desk

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	LiveConfirmPhrase      = "I_UNDERSTAND_REAL_MONEY"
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
	MinSolForGas        float64
	GrokModel           string
	GrokCooldownSec     float64
	XAIAPIKey           string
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
func LoadDotEnvFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(line[7:])
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		if !isValidEnvKey(key) {
			continue
		}
		val := strings.TrimSpace(line[idx+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		} else if cIdx := strings.Index(val, " #"); cIdx >= 0 {
			val = strings.TrimSpace(val[:cIdx])
		}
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
	for _, p := range candidates {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		if LoadDotEnvFile(abs) {
			loaded = append(loaded, abs)
		}
	}

	defaultDataDir := "data"
	if exe, err := os.Executable(); err == nil {
		defaultDataDir = filepath.Join(filepath.Dir(exe), "data")
	}

	execMode := strings.ToLower(strings.TrimSpace(getEnv("DESK_EXECUTION_MODE", "paper")))
	if execMode != "live" && execMode != "dryrun" {
		execMode = "paper"
	}
	cfg := &Config{
		DataDir:             getEnv("DESK_DATA_DIR", defaultDataDir),
		EnvFilesLoaded:      loaded,
		ExecutionMode:       execMode,
		Paper:               execMode != "live",
		LiveConfirm:         strings.TrimSpace(os.Getenv("DESK_LIVE_CONFIRM")),
		MaxLiveTradeUSD:     getEnvFloat("DESK_MAX_LIVE_TRADE_USD", 5.0),
		MinSolForGas:        getEnvFloat("DESK_MIN_SOL_FOR_GAS", 0.01),
		GrokModel:           getEnv("DESK_GROK_MODEL", "grok-4.7"),
		GrokCooldownSec:     getEnvFloat("DESK_GROK_COOLDOWN_SEC", 0.0),
		XAIAPIKey:           strings.TrimSpace(os.Getenv("XAI_API_KEY")),
		Bind:                getEnv("DESK_BIND", "127.0.0.1"),
		Port:                getEnvInt("DESK_PORT", 8788),
		Mode:                strings.ToLower(getEnv("DESK_MODE", "demo")),
		IntervalSec:         getEnvFloat("DESK_INTERVAL_SEC", 8.0),
		SolanaRPCURL:        strings.TrimSpace(os.Getenv("SOLANA_RPC_URL")),
		SolanaPublicKey:     strings.TrimSpace(os.Getenv("SOLANA_PUBLIC_KEY")),
		SolanaPrivateKey:    strings.TrimSpace(os.Getenv("SOLANA_PRIVATE_KEY")),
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
	if c.Paper {
		return false, "PAPER=True (mode paper aktif)"
	}
	if c.LiveConfirm != LiveConfirmPhrase {
		return false, "DESK_LIVE_CONFIRM harus diisi '" + LiveConfirmPhrase + "'"
	}
	if c.SolanaRPCURL == "" {
		return false, "SOLANA_RPC_URL belum diset"
	}
	if c.SolanaPrivateKey == "" {
		return false, "SOLANA_PRIVATE_KEY belum diset"
	}
	return true, "armed (live on-chain burner cap)"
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
