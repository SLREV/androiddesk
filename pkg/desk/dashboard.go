package desk

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

//go:embed ui_main.html
var uiMainHTML string

//go:embed ui_login.html
var uiLoginHTML string

//go:embed icons/*.png
var iconsFS embed.FS

// Server hosts the 6-Agent Trading Desk web dashboard and SSE API.
type Server struct {
	cfg      *Config
	crew     *Crew
	token    string
	httpSrv  *http.Server
	mu       sync.Mutex
	listener net.Listener
}

// NewServer creates a dashboard Server with a persistent auth token.
func NewServer(cfg *Config, crew *Crew) *Server {
	tok := loadOrCreateToken(cfg.TokenFilePath())
	return &Server{
		cfg:   cfg,
		crew:  crew,
		token: tok,
	}
}

func loadOrCreateToken(path string) string {
	if b, err := os.ReadFile(path); err == nil {
		if t := strings.TrimSpace(string(b)); len(t) >= 16 {
			return t
		}
	}
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	tok := base64.RawURLEncoding.EncodeToString(buf)
	_ = os.WriteFile(path, []byte(tok+"\n"), 0o600)
	return tok
}

// Token returns the dashboard authentication token.
func (s *Server) Token() string { return s.token }

// Start binds and serves the dashboard HTTP server in the background.
func (s *Server) Start() (string, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/icon.png", s.handleIcon)
	mux.HandleFunc("/favicon.ico", s.handleIcon)
	mux.HandleFunc("/icons/", s.handleAgentIcon)
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/auth", s.handleAuth)
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/events", s.handleStream)
	mux.HandleFunc("/api/stream", s.handleStream)
	mux.HandleFunc("/api/pass", s.handlePass)
	mux.HandleFunc("/api/control", s.handleControl)
	mux.HandleFunc("/api/reset", s.handleReset)

	var ln net.Listener
	var err error
	actualPort := s.cfg.Port
	for i := 0; i < 10; i++ {
		addr := fmt.Sprintf("%s:%d", s.cfg.Bind, actualPort)
		ln, err = net.Listen("tcp", addr)
		if err == nil {
			break
		}
		actualPort++
	}
	if err != nil {
		return "", err
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		actualPort = tcpAddr.Port
	}
	s.cfg.Port = actualPort

	s.mu.Lock()
	s.listener = ln
	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.mu.Unlock()

	go func() {
		_ = s.httpSrv.Serve(ln)
	}()

	host := s.cfg.Bind
	if host == "0.0.0.0" || host == "" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s:%d/?token=%s", host, s.cfg.Port, s.token), nil
}

// Stop gracefully shuts down the HTTP server.
func (s *Server) Stop() error {
	s.mu.Lock()
	srv := s.httpSrv
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		// SSE connections can outlive graceful shutdown. Close them so the
		// mobile controller can reliably reload and bind a fresh server.
		return srv.Close()
	}
	return nil
}

func tokenEqual(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *Server) isAuthed(r *http.Request) bool {
	if tokenEqual(r.URL.Query().Get("token"), s.token) {
		return true
	}
	if c, err := r.Cookie("desk_token"); err == nil && tokenEqual(c.Value, s.token) {
		return true
	}
	if h := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); tokenEqual(h, s.token) {
		return true
	}
	if tokenEqual(r.Header.Get("X-Desk-Token"), s.token) {
		return true
	}
	return false
}

func (s *Server) setSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     "desk_token",
		Value:    s.token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if q := r.URL.Query().Get("token"); tokenEqual(q, s.token) {
		s.setSessionCookie(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(uiMainHTML))
		return
	}
	if !s.isAuthed(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(uiLoginHTML))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(uiMainHTML))
}

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !tokenEqual(strings.TrimSpace(req.Token), s.token) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid token"})
		return
	}
	s.setSessionCookie(w)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Server) handleIcon(w http.ResponseWriter, r *http.Request) {
	b, err := iconsFS.ReadFile("icons/grokbot.png")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(b)
}

func (s *Server) handleAgentIcon(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/icons/")
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	b, err := iconsFS.ReadFile("icons/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(b)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":   true,
		"mode": s.cfg.Mode,
		"time": nowISO(),
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.buildUIState(s.crew.StateSnapshot()))
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	if b, err := json.Marshal(s.buildUIState(s.crew.StateSnapshot())); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	ch := s.crew.Subscribe()
	defer s.crew.Unsubscribe(ch)

	for {
		select {
		case <-r.Context().Done():
			return
		case _, open := <-ch:
			if !open {
				return
			}
			if b, err := json.Marshal(s.buildUIState(s.crew.StateSnapshot())); err == nil {
				fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
			}
		}
	}
}

func (s *Server) handlePass(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	st := s.crew.RunOnce()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.buildUIState(st))
}

func (s *Server) handleControl(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		Action string `json:"action"`
		Mode   string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	switch req.Action {
	case "stop":
        if err := s.crew.TriggerStop("manual_dashboard_stop"); err != nil { http.Error(w, "stop failed", http.StatusInternalServerError); return }
	case "resume":
        if err := s.crew.Resume(); err != nil { http.Error(w, "resume failed", http.StatusInternalServerError); return }
	case "mode", "set_mode":
		s.crew.SetMode(req.Mode)
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.buildUIState(s.crew.StateSnapshot()))
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.crew.mu.Lock()
    for _, pos := range s.crew.state.OpenPositions {
        if !pos.Paper {
            s.crew.mu.Unlock()
            http.Error(w, "reset blocked: live positions require manual reconciliation", http.StatusConflict)
            return
        }
    }
	s.crew.state.EquityUSD = EquityStartUSD
	s.crew.state.RealizedPnLUSD = 0
	s.crew.state.UnrealizedPnL = 0
	s.crew.state.DayPnLPct = 0
	s.crew.state.CycleCount = 0
	s.crew.state.OpenPositions = []Position{}
	s.crew.state.ClosedTrades = []ClosedTrade{}
	s.crew.state.RecentLogs = []LogEntry{}
	s.crew.addLogLocked("Crew", "INFO", "State reset to $150.00")
	s.crew.persistStateLocked()
	s.crew.mu.Unlock()
	s.crew.broadcastState()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.buildUIState(s.crew.StateSnapshot()))
}

// buildUIState maps DeskState to the exact JSON schema expected by desk/dashboard.py's HTML UI.
func (s *Server) buildUIState(st DeskState) map[string]any {
	pnlUSD := round2(st.EquityUSD - st.EquityStartUSD)
	mult := 1.0
	if st.EquityStartUSD > 0 {
		mult = st.EquityUSD / st.EquityStartUSD
	}

	openPos := make([]map[string]any, 0, len(st.OpenPositions))
	ticker := make([]map[string]any, 0, len(st.OpenPositions))
	for _, p := range st.OpenPositions {
		execTag := "paper"
		if !p.Paper {
			execTag = "live"
		}
		openPos = append(openPos, map[string]any{
			"symbol":      p.Symbol,
			"execution":   execTag,
			"score":       80,
			"stop_pct":    p.StopFloorPct,
			"current_usd": round2(p.SizeUSD*p.RemainingFrac + p.PnLUSD),
			"gain_pct":    p.PnLPct,
			"tx_sig":      p.TxSig,
		})
		ticker = append(ticker, map[string]any{
			"symbol": p.Symbol,
			"price":  p.CurrentPrice,
			"chg":    p.PnLPct,
		})
	}

	logs := make([]map[string]any, 0, len(st.RecentLogs))
	agentLast := map[string]string{}
	killedTotal := 0
	killedByRule := map[string]int{
		"liq < $40k": 0, "mint/freeze": 0, "LP unsafe": 0,
		"top10 > 25%": 0, "dev > 3%": 0, "bundled > 10%": 0,
		"+80% 1h": 0, "missing data": 0,
	}
	for _, l := range st.RecentLogs {
		agKey := strings.ToLower(l.Agent)
		if _, exists := agentLast[agKey]; !exists {
			agentLast[agKey] = l.Message
		}
		lvl := ""
		if l.Level == "INFO" {
			lvl = "ok"
		} else if l.Level == "WARN" {
			lvl = "err"
		}
		hhmm := l.Time
		if len(hhmm) >= 5 {
			hhmm = hhmm[:5]
		}
		logs = append(logs, map[string]any{
			"hhmm":  hhmm,
			"agent": l.Agent,
			"msg":   l.Message,
			"level": lvl,
		})
		if agKey == "filter" && strings.HasPrefix(l.Message, "REJECT") {
			killedTotal++
			switch {
			case strings.Contains(l.Message, "rule #1"):
				killedByRule["liq < $40k"]++
			case strings.Contains(l.Message, "rule #2"):
				killedByRule["mint/freeze"]++
			case strings.Contains(l.Message, "rule #3"):
				killedByRule["LP unsafe"]++
			case strings.Contains(l.Message, "rule #4"):
				killedByRule["top10 > 25%"]++
			case strings.Contains(l.Message, "rule #5"):
				killedByRule["dev > 3%"]++
			case strings.Contains(l.Message, "rule #6"):
				killedByRule["bundled > 10%"]++
			case strings.Contains(l.Message, "rule #7"):
				killedByRule["+80% 1h"]++
			default:
				killedByRule["missing data"]++
			}
		}
	}

	agents := map[string]any{
		"scout":    map[string]any{"last": agentLast["scout"], "badge": fmt.Sprintf("%d cyc", st.CycleCount)},
		"filter":   map[string]any{"last": agentLast["filter"], "badge": fmt.Sprintf("%d killed", killedTotal)},
		"analyst":  map[string]any{"last": agentLast["analyst"], "badge": "70+"},
		"executor": map[string]any{"last": agentLast["executor"], "badge": fmt.Sprintf("%d open", len(st.OpenPositions))},
		"risk":     map[string]any{"last": agentLast["risk"], "badge": "-6% / trail"},
		"logger":   map[string]any{"last": agentLast["logger"], "badge": fmt.Sprintf("%d logs", len(st.RecentLogs))},
	}

	return map[string]any{
		"stopped":            st.Stopped,
		"live_armed":         st.LiveArmed,
		"live_status":        st.LiveStatus,
		"max_live_trade_usd": s.cfg.MaxLiveTradeUSD,
		"max_daily_buy_usd":  s.cfg.MaxDailyBuyUSD,
		"max_daily_loss_usd": s.cfg.MaxDailyLossUSD,
		"paper":              st.Paper,
		"mode":               st.Mode,
		"equity_usd":         st.EquityUSD,
		"pnl_usd":            pnlUSD,
		"pnl_pct":            st.DayPnLPct,
		"multiplier":         round2(mult),
		"scanned":            st.CycleCount * 3,
		"traded":             len(st.OpenPositions) + len(st.ClosedTrades),
		"killed_total":       killedTotal,
		"ticker":             ticker,
		"agents":             agents,
		"open_positions":     openPos,
		"logs":               logs,
		"killed_by_rule":     killedByRule,
	}
}
