package desk

// TokenCandidate represents a scanned Solana meme pair from Scout.
type TokenCandidate struct {
	Mint          string  `json:"mint"`
	Symbol        string  `json:"symbol"`
	Name          string  `json:"name"`
	DEX           string  `json:"dex"`
	PriceUSD      float64 `json:"price_usd"`
	LiquidityUSD  float64 `json:"liquidity_usd"`
	VolumeM5USD   float64 `json:"volume_m5_usd,omitempty"`
	VolumeH1USD   float64 `json:"volume_h1_usd"`
	VolumeH24USD  float64 `json:"volume_h24_usd,omitempty"`
	ChangeM5Pct   float64 `json:"change_m5_pct,omitempty"`
	ChangeH1Pct   float64 `json:"change_h1_pct"`
	BuysM5        int     `json:"buys_m5,omitempty"`
	SellsM5       int     `json:"sells_m5,omitempty"`
	BuysH1        int     `json:"buys_h1,omitempty"`
	SellsH1       int     `json:"sells_h1,omitempty"`
	MarketCapUSD  float64 `json:"market_cap_usd,omitempty"`
	FDVUSD        float64 `json:"fdv_usd,omitempty"`
	PairAgeMin    float64 `json:"pair_age_min,omitempty"`
	Source        string  `json:"source,omitempty"`
	MintRevoked   bool    `json:"mint_revoked"`
	FreezeRevoked bool    `json:"freeze_revoked"`
	LPSafe        bool    `json:"lp_safe"`
	Top10Pct      float64 `json:"top10_pct"`
	DevPct        float64 `json:"dev_pct"`
	BundledPct    float64 `json:"bundled_pct"`
	DataComplete  bool    `json:"data_complete"`
	SafetyErr     string  `json:"safety_err,omitempty"`
	Score         int     `json:"score"`
	AnalystNote   string  `json:"analyst_note,omitempty"`
}

// WatchlistToken is a Solana token forwarded from manual AI commands to Scout/Analyst.
type WatchlistToken struct {
	Mint         string  `json:"mint"`
	Symbol       string  `json:"symbol"`
	Verdict      string  `json:"verdict,omitempty"`
	Reason       string  `json:"reason,omitempty"`
	LiquidityUSD float64 `json:"liquidity_usd,omitempty"`
	VolumeM5USD  float64 `json:"volume_m5_usd,omitempty"`
	VolumeH1USD  float64 `json:"volume_h1_usd,omitempty"`
	ChangeM5Pct  float64 `json:"change_m5_pct,omitempty"`
	BuysM5       int     `json:"buys_m5,omitempty"`
	SellsM5      int     `json:"sells_m5,omitempty"`
	MarketCapUSD float64 `json:"market_cap_usd,omitempty"`
	AddedAtWIB   string  `json:"added_at_wib,omitempty"`
	ExpiresUnix  int64   `json:"expires_unix,omitempty"`
}

// AICommandPick is a verified real-data token recommendation returned by an AI command.
type AICommandPick struct {
	Mint         string  `json:"mint"`
	Symbol       string  `json:"symbol"`
	Verdict      string  `json:"verdict"` // "WATCH", "BUY", or "AVOID"
	Reason       string  `json:"reason"`
	PriceUSD     float64 `json:"price_usd,omitempty"`
	LiquidityUSD float64 `json:"liquidity_usd,omitempty"`
	VolumeM5USD  float64 `json:"volume_m5_usd,omitempty"`
	VolumeH1USD  float64 `json:"volume_h1_usd,omitempty"`
	ChangeM5Pct  float64 `json:"change_m5_pct,omitempty"`
	ChangeH1Pct  float64 `json:"change_h1_pct,omitempty"`
	BuysM5       int     `json:"buys_m5,omitempty"`
	SellsM5      int     `json:"sells_m5,omitempty"`
	MarketCapUSD float64 `json:"market_cap_usd,omitempty"`
	PairAgeMin   float64 `json:"pair_age_min,omitempty"`
	Forwarded    bool    `json:"forwarded,omitempty"`
}

// AICommandRecord records a user's manual AI command, live-data analysis, and forwarded picks.
type AICommandRecord struct {
	ID            string          `json:"id"`
	TimeWIB       string          `json:"time_wib"`
	Prompt        string          `json:"prompt"`
	Analysis      string          `json:"analysis"`
	Directive     string          `json:"directive,omitempty"`
	Picks         []AICommandPick `json:"picks,omitempty"`
	ScannedCount  int             `json:"scanned_count"`
	ForwardedCnt  int             `json:"forwarded_count"`
	Provider      string          `json:"provider,omitempty"`
	Model         string          `json:"model,omitempty"`
	LatencyMs     int64           `json:"latency_ms,omitempty"`
	Error         string          `json:"error,omitempty"`
}

// LLMAssessment holds a structured AI verdict from an OpenAI-compatible or Vercel AI Gateway model.
type LLMAssessment struct {
	Verdict    string `json:"verdict"`     // "BUY", "CAUTION", or "AVOID"
	Confidence int    `json:"confidence"`  // 0..100
	ScoreDelta int    `json:"score_delta"` // clamped to [-15, +5]
	Summary    string `json:"summary"`
}

// Position represents an open trading position.
type Position struct {
	ID             string  `json:"id"`
	Mint           string  `json:"mint"`
	Symbol         string  `json:"symbol"`
	Score          int     `json:"score,omitempty"`
	EntryPrice     float64 `json:"entry_price"`
	CurrentPrice   float64 `json:"current_price"`
	PeakPrice      float64 `json:"peak_price"`
	SizeUSD        float64 `json:"size_usd"`
	RemainingFrac  float64 `json:"remaining_frac"`
	TookHalf       bool    `json:"took_half"`
	PnLPct         float64 `json:"pnl_pct"`
	PnLUSD         float64 `json:"pnl_usd"`
	StopFloorPct   float64 `json:"stop_floor_pct"`
	OpenedAt       string  `json:"opened_at"`
	OpenedUnix     int64   `json:"opened_unix"`
	Paper          bool    `json:"paper"`
	TxSig          string  `json:"tx_sig,omitempty"`
	TokenRawAmount uint64  `json:"token_raw_amount,omitempty"`
	// Mark-price bookkeeping so the dashboard can show how fresh the PnL really is.
	PriceSource   string `json:"price_source,omitempty"`
	LastPriceUnix int64  `json:"last_price_unix,omitempty"`
	PriceStale    bool   `json:"price_stale,omitempty"`
}

// ClosedTrade records a completed trade.
type ClosedTrade struct {
	ID         string  `json:"id"`
	Symbol     string  `json:"symbol"`
	Mint       string  `json:"mint"`
	EntryPrice float64 `json:"entry_price"`
	ExitPrice  float64 `json:"exit_price"`
	SizeUSD    float64 `json:"size_usd"`
	PnLPct     float64 `json:"pnl_pct"`
	PnLUSD     float64 `json:"pnl_usd"`
	Reason     string  `json:"reason"`
	ClosedAt   string  `json:"closed_at"`
	Paper      bool    `json:"paper"`
	TxSig      string  `json:"tx_sig,omitempty"`
}

// LogEntry is a structured event emitted by any of the 6 agents.
type LogEntry struct {
	Time    string `json:"time"`
	Agent   string `json:"agent"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

// CycleDiagnostic summarizes why candidates passed or were blocked in the latest cycle.
type CycleDiagnostic struct {
	Scanned      int    `json:"scanned"`
	Liquid       int    `json:"liquid"`
	SafetyOK     int    `json:"safety_ok"`
	FilterPass   int    `json:"filter_pass"`
	AnalystPass  int    `json:"analyst_pass"`
	Executed     int    `json:"executed"`
	TopBlocker   string `json:"top_blocker,omitempty"`
	UpdatedAtWIB string `json:"updated_at_wib,omitempty"`
}

// DeskState is the full snapshot served to the dashboard and saved to state.json.
type DeskState struct {
	Mode              string         `json:"mode"`
	Paper             bool           `json:"paper"`
	LiveArmed         bool           `json:"live_armed"`
	LiveStatus        string         `json:"live_status"`
	Stopped           bool           `json:"stopped"`
	CrewRunning       bool           `json:"crew_running"`
	CycleCount        int            `json:"cycle_count"`
	ScannedTotal      int            `json:"scanned_total"`
	TradedTotal       int            `json:"traded_total"`
	KilledTotal       int            `json:"killed_total"`
	KilledByRule      map[string]int `json:"killed_by_rule,omitempty"`
	EquityUSD         float64        `json:"equity_usd"`
	EquityStartUSD    float64        `json:"equity_start_usd"`
	DayStartDate      string         `json:"day_start_date,omitempty"`
	DayStartEquityUSD float64        `json:"day_start_equity_usd,omitempty"`
	RealizedPnLUSD    float64        `json:"realized_pnl_usd"`
	UnrealizedPnL     float64        `json:"unrealized_pnl_usd"`
	DayPnLPct         float64        `json:"day_pnl_pct"`
	OpenPositions     []Position     `json:"open_positions"`
	ClosedTrades      []ClosedTrade  `json:"closed_trades"`
	RecentLogs        []LogEntry     `json:"recent_logs"`
	EnvFilesLoaded    []string       `json:"env_files_loaded"`
	UpdatedAt         string         `json:"updated_at"`
	WalletPubKey      string         `json:"wallet_pubkey,omitempty"`
	WalletHasSigner   bool           `json:"wallet_has_signer"`
	WalletSolBalance  float64        `json:"wallet_sol_balance"`
	WalletSolPriceUSD float64        `json:"wallet_sol_price_usd"`
	WalletBalanceUSD  float64        `json:"wallet_balance_usd"`
	WalletSynced      bool           `json:"wallet_synced"`
	WalletBalanceErr  string         `json:"wallet_balance_err,omitempty"`
	WalletSyncedAt    string         `json:"wallet_synced_at,omitempty"`
	LiveStartUSD      float64        `json:"live_start_usd,omitempty"`
	LiveDayStartUSD   float64        `json:"live_day_start_usd,omitempty"`
	LiveEquityUSD     float64           `json:"live_equity_usd,omitempty"`
	LivePnLUSD        float64           `json:"live_pnl_usd,omitempty"`
	LivePnLPct        float64           `json:"live_pnl_pct,omitempty"`
	AIStrategyPrompt  string            `json:"ai_strategy_prompt,omitempty"`
	AIWatchlist       []WatchlistToken  `json:"ai_watchlist,omitempty"`
	RecentAICommands  []AICommandRecord `json:"recent_ai_commands,omitempty"`
	LastCycleDiag     CycleDiagnostic   `json:"last_cycle_diag,omitempty"`
}

// SettingsSnapshot is the secret-masked configuration view returned by GET /api/settings.
// Raw secret values (API keys and Solana private key) are never serialized here.
type SettingsSnapshot struct {
	Mode                string   `json:"mode"`
	ExecutionMode       string   `json:"execution_mode"`
	LiveConfirm         string   `json:"live_confirm"`
	HasLiveConfirm      bool     `json:"has_live_confirm"`
	MaxLiveTradeUSD     float64  `json:"max_live_trade_usd"`
	FixedTradeUSD       float64  `json:"fixed_trade_usd"`
	MinSolForGas        float64  `json:"min_sol_for_gas"`
	TxConfirmTimeoutSec int      `json:"tx_confirm_timeout_sec"`
	MaxPriceImpactPct   float64  `json:"max_price_impact_pct"`
	RugCheckBaseURL     string   `json:"rugcheck_base_url"`
	MinLiquidityUSD     float64  `json:"min_liquidity_usd"`
	MaxTop10Pct         float64  `json:"max_top10_pct"`
	MinLPLockedPct      float64  `json:"min_lp_locked_pct"`
	MaxChange1hPct      float64  `json:"max_change_1h_pct"`
	StopLossPct         float64  `json:"stop_loss_pct"`
	PriceStaleSec       int      `json:"price_stale_sec"`
	TakeProfitPct       float64  `json:"take_profit_pct"`
	TakeProfitFracPct   float64  `json:"take_profit_frac_pct"`
	TakeProfit2Pct      float64  `json:"take_profit2_pct"`
	TrailArmPct         float64  `json:"trail_arm_pct"`
	TrailGivebackPct    float64  `json:"trail_giveback_pct"`
	AllowSafeToken2022  bool     `json:"allow_safe_token2022"`
	TrenchesEnabled     bool     `json:"trenches_enabled"`
	TrenchesMaxAgeMin   float64  `json:"trenches_max_age_min"`
	MaxOpenPositions    int      `json:"max_open_positions"`
	IntervalSec         float64  `json:"interval_sec"`
	LLMEnabled          bool     `json:"llm_enabled"`
	LLMGate             string   `json:"llm_gate"`
	LLMProvider         string   `json:"llm_provider"`
	LLMBaseURL          string   `json:"llm_base_url"`
	LLMModel            string   `json:"llm_model"`
	XAIModel            string   `json:"xai_model"`
	XAIXSearch          bool     `json:"xai_x_search"`
	XAIWebSearch        bool     `json:"xai_web_search"`
	XAIAllowedHandles   string   `json:"xai_allowed_handles"`
	LLMCooldownSec      float64  `json:"llm_cooldown_sec"`
	HasLLMAPIKey        bool     `json:"has_llm_api_key"`
	HasAIGatewayKey     bool     `json:"has_ai_gateway_key"`
	HasXAIAPIKey        bool     `json:"has_xai_api_key"`
	SolanaRPCURL        string   `json:"solana_rpc_url"`
	SolanaPublicKey     string   `json:"solana_public_key"`
	HasSolanaPrivateKey bool     `json:"has_solana_private_key"`
	HasJupiterAPIKey    bool     `json:"has_jupiter_api_key"`
	SlippageBps         int      `json:"slippage_bps"`
	PriorityFeeLamports int      `json:"priority_fee_lamports"`
	LiveArmed           bool     `json:"live_armed"`
	LiveStatus          string   `json:"live_status"`
	EnvWritable         bool     `json:"env_writable"`
	EnvFilesLoaded      []string `json:"env_files_loaded"`
}

// SettingsUpdate is the payload accepted by POST /api/settings.
// Empty secret fields leave existing keys untouched unless the matching Clear* flag is true.
type SettingsUpdate struct {
	Mode                  string   `json:"mode"`
	ExecutionMode         string   `json:"execution_mode"`
	LiveConfirm           *string  `json:"live_confirm,omitempty"`
	MaxLiveTradeUSD       *float64 `json:"max_live_trade_usd,omitempty"`
	FixedTradeUSD         *float64 `json:"fixed_trade_usd,omitempty"`
	MinSolForGas          *float64 `json:"min_sol_for_gas,omitempty"`
	TxConfirmTimeoutSec   *int     `json:"tx_confirm_timeout_sec,omitempty"`
	MaxPriceImpactPct     *float64 `json:"max_price_impact_pct,omitempty"`
	RugCheckBaseURL       *string  `json:"rugcheck_base_url,omitempty"`
	MinLiquidityUSD       *float64 `json:"min_liquidity_usd,omitempty"`
	MaxTop10Pct           *float64 `json:"max_top10_pct,omitempty"`
	MinLPLockedPct        *float64 `json:"min_lp_locked_pct,omitempty"`
	MaxChange1hPct        *float64 `json:"max_change_1h_pct,omitempty"`
	StopLossPct           *float64 `json:"stop_loss_pct,omitempty"`
	PriceStaleSec         *int     `json:"price_stale_sec,omitempty"`
	TakeProfitPct         *float64 `json:"take_profit_pct,omitempty"`
	TakeProfitFracPct     *float64 `json:"take_profit_frac_pct,omitempty"`
	TakeProfit2Pct        *float64 `json:"take_profit2_pct,omitempty"`
	TrailArmPct           *float64 `json:"trail_arm_pct,omitempty"`
	TrailGivebackPct      *float64 `json:"trail_giveback_pct,omitempty"`
	AllowSafeToken2022    *bool    `json:"allow_safe_token2022,omitempty"`
	TrenchesEnabled       *bool    `json:"trenches_enabled,omitempty"`
	TrenchesMaxAgeMin     *float64 `json:"trenches_max_age_min,omitempty"`
	MaxOpenPositions      *int     `json:"max_open_positions,omitempty"`
	IntervalSec           *float64 `json:"interval_sec,omitempty"`
	LLMEnabled            *bool    `json:"llm_enabled,omitempty"`
	LLMGate               string   `json:"llm_gate,omitempty"`
	LLMProvider           string   `json:"llm_provider"`
	LLMBaseURL            string   `json:"llm_base_url"`
	LLMModel              string   `json:"llm_model"`
	XAIModel              string   `json:"xai_model,omitempty"`
	XAIXSearch            *bool    `json:"xai_x_search,omitempty"`
	XAIWebSearch          *bool    `json:"xai_web_search,omitempty"`
	XAIAllowedHandles     *string  `json:"xai_allowed_handles,omitempty"`
	LLMCooldownSec        *float64 `json:"llm_cooldown_sec,omitempty"`
	LLMAPIKey             string   `json:"llm_api_key,omitempty"`
	ClearLLMAPIKey        bool     `json:"clear_llm_api_key,omitempty"`
	AIGatewayAPIKey       string   `json:"ai_gateway_api_key,omitempty"`
	ClearAIGatewayKey     bool     `json:"clear_ai_gateway_key,omitempty"`
	XAIAPIKey             string   `json:"xai_api_key,omitempty"`
	ClearXAIAPIKey        bool     `json:"clear_xai_api_key,omitempty"`
	SolanaRPCURL          *string  `json:"solana_rpc_url,omitempty"`
	SolanaPublicKey       *string  `json:"solana_public_key,omitempty"`
	SolanaPrivateKey      string   `json:"solana_private_key,omitempty"`
	ClearSolanaPrivateKey bool     `json:"clear_solana_private_key,omitempty"`
	JupiterAPIKey         string   `json:"jupiter_api_key,omitempty"`
	ClearJupiterAPIKey    bool     `json:"clear_jupiter_api_key,omitempty"`
	SlippageBps           *int     `json:"slippage_bps,omitempty"`
	PriorityFeeLamports   *int     `json:"priority_fee_lamports,omitempty"`
}
