package desk

// TokenCandidate represents a scanned Solana meme pair from Scout.
type TokenCandidate struct {
	Mint          string  `json:"mint"`
	Symbol        string  `json:"symbol"`
	Name          string  `json:"name"`
	DEX           string  `json:"dex"`
	PriceUSD      float64 `json:"price_usd"`
	LiquidityUSD  float64 `json:"liquidity_usd"`
	VolumeH1USD   float64 `json:"volume_h1_usd"`
	ChangeH1Pct   float64 `json:"change_h1_pct"`
	MintRevoked   bool    `json:"mint_revoked"`
	FreezeRevoked bool    `json:"freeze_revoked"`
	LPSafe        bool    `json:"lp_safe"`
	Top10Pct      float64 `json:"top10_pct"`
	DevPct        float64 `json:"dev_pct"`
	BundledPct    float64 `json:"bundled_pct"`
	DataComplete  bool    `json:"data_complete"`
	Score         int     `json:"score"`
	AnalystNote   string  `json:"analyst_note,omitempty"`
}

// Position represents an open trading position.
type Position struct {
	ID            string  `json:"id"`
	Mint          string  `json:"mint"`
	Symbol        string  `json:"symbol"`
	EntryPrice    float64 `json:"entry_price"`
	CurrentPrice  float64 `json:"current_price"`
	PeakPrice     float64 `json:"peak_price"`
	SizeUSD       float64 `json:"size_usd"`
	RemainingFrac float64 `json:"remaining_frac"`
	TookHalf      bool    `json:"took_half"`
	PnLPct        float64 `json:"pnl_pct"`
	PnLUSD        float64 `json:"pnl_usd"`
	StopFloorPct  float64 `json:"stop_floor_pct"`
	OpenedAt      string  `json:"opened_at"`
	OpenedUnix    int64   `json:"opened_unix"`
	Paper         bool    `json:"paper"`
	TxSig         string  `json:"tx_sig,omitempty"`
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
}

// LogEntry is a structured event emitted by any of the 6 agents.
type LogEntry struct {
	Time    string `json:"time"`
	Agent   string `json:"agent"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

// DeskState is the full snapshot served to the dashboard and saved to state.json.
type DeskState struct {
	Mode            string        `json:"mode"`
	Paper           bool          `json:"paper"`
	LiveArmed       bool          `json:"live_armed"`
	LiveStatus      string        `json:"live_status"`
	Stopped         bool          `json:"stopped"`
	CrewRunning     bool          `json:"crew_running"`
	CycleCount      int           `json:"cycle_count"`
	EquityUSD       float64       `json:"equity_usd"`
	EquityStartUSD  float64       `json:"equity_start_usd"`
	RealizedPnLUSD  float64       `json:"realized_pnl_usd"`
	UnrealizedPnL   float64       `json:"unrealized_pnl_usd"`
	DayPnLPct       float64       `json:"day_pnl_pct"`
	OpenPositions   []Position    `json:"open_positions"`
	ClosedTrades    []ClosedTrade `json:"closed_trades"`
	RecentLogs      []LogEntry    `json:"recent_logs"`
	EnvFilesLoaded  []string      `json:"env_files_loaded"`
	UpdatedAt       string        `json:"updated_at"`
}
