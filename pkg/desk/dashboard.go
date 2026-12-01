package desk

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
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

const (
	maxPostBodyBytes   = 64 * 1024
	authRateMaxFails   = 10
	authRateWindow     = time.Minute
	dashboardCSPHeader = "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
)

// Server hosts the 6-Agent Trading Desk web dashboard and SSE API.
type Server struct {
	cfg          *Config
	crew         *Crew
	token        string
	httpSrv      *http.Server
	mu           sync.Mutex
	listener     net.Listener
	done         chan struct{}
	doneOnce     sync.Once
	authMu       sync.Mutex
	authFailures []time.Time
}

// NewServer creates a dashboard Server with a persistent auth token.
func NewServer(cfg *Config, crew *Crew) *Server {
	tok := loadOrCreateToken(cfg.TokenFilePath())
	return &Server{
		cfg:   cfg,
		crew:  crew,
		token: tok,
		done:  make(chan struct{}),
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
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(tok+"\n"), 0o600); err == nil {
		_ = os.Rename(tmp, path)
	}
	return tok
}

// Token returns the dashboard authentication token.
func (s *Server) Token() string { return s.token }

func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", dashboardCSPHeader)
		if !strings.HasPrefix(r.URL.Path, "/icons/") && r.URL.Path != "/icon.png" && r.URL.Path != "/favicon.ico" &&
			r.URL.Path != "/api/events" && r.URL.Path != "/api/stream" {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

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
	mux.HandleFunc("/api/settings", s.handleSettings)
	mux.HandleFunc("/api/llm/test", s.handleLLMTest)
	mux.HandleFunc("/api/ai/command", s.handleAICommand)
	mux.HandleFunc("/api/wallet", s.handleWallet)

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
		Handler:           s.withSecurityHeaders(mux),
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

// Stop gracefully shuts down the HTTP server and immediately ends active SSE streams.
func (s *Server) Stop() error {
	s.doneOnce.Do(func() {
		if s.done != nil {
			close(s.done)
		}
	})
	s.mu.Lock()
	srv := s.httpSrv
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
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

func (s *Server) hasHeaderToken(r *http.Request) bool {
	if h := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); tokenEqual(h, s.token) {
		return true
	}
	if tokenEqual(r.Header.Get("X-Desk-Token"), s.token) {
		return true
	}
	return false
}

func (s *Server) isAuthed(r *http.Request) bool {
	if tokenEqual(r.URL.Query().Get("token"), s.token) {
		return true
	}
	if c, err := r.Cookie("desk_token"); err == nil && tokenEqual(c.Value, s.token) {
		return true
	}
	return s.hasHeaderToken(r)
}

func (s *Server) isValidOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func (s *Server) isValidCSRF(r *http.Request) bool {
	if !s.isValidOrigin(r) {
		return false
	}
	if r.Header.Get("X-Desk-CSRF") == "1" {
		return true
	}
	return s.hasHeaderToken(r)
}

func (s *Server) isAuthRateLimited(now time.Time) bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	cutoff := now.Add(-authRateWindow)
	kept := s.authFailures[:0]
	for _, ts := range s.authFailures {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	s.authFailures = kept
	return len(kept) >= authRateMaxFails
}

func (s *Server) recordAuthFailure(now time.Time) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.authFailures = append(s.authFailures, now)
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
	if !s.isValidOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	now := time.Now()
	if s.isAuthRateLimited(now) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "too many attempts, try again later"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPostBodyBytes)
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !tokenEqual(strings.TrimSpace(req.Token), s.token) {
		s.recordAuthFailure(now)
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
		"ok":       true,
		"mode":     s.crew.Mode(),
		"time":     nowISO(),
		"time_wib": nowWIBClock(),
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
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return
		}
		flusher.Flush()
	}

	ch := s.crew.Subscribe()
	defer s.crew.Unsubscribe(ch)

	for {
		select {
		case <-s.done:
			return
		case <-r.Context().Done():
			return
		case _, open := <-ch:
			if !open {
				return
			}
			if b, err := json.Marshal(s.buildUIState(s.crew.StateSnapshot())); err == nil {
				if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
					return
				}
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
	if !s.isValidCSRF(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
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
	if !s.isValidCSRF(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPostBodyBytes)
	var req struct {
		Action     string `json:"action"`
		Mode       string `json:"mode"`
		PositionID string `json:"position_id"`
		Mint       string `json:"mint"`
		Symbol     string `json:"symbol"`
		Verdict    string `json:"verdict"`
		Reason     string `json:"reason"`
		Prompt     string `json:"prompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	switch req.Action {
	case "stop":
		if err := s.crew.TriggerStop("manual_dashboard_stop"); err != nil {
			http.Error(w, "stop failed", http.StatusInternalServerError)
			return
		}
	case "resume":
		if err := s.crew.Resume(); err != nil {
			http.Error(w, "resume failed", http.StatusInternalServerError)
			return
		}
	case "mode", "set_mode":
		s.crew.SetMode(req.Mode)
	case "sync_wallet":
		s.crew.syncWalletBalanceContext(r.Context())
		s.crew.broadcastState()
	case "reclaim_rent":
		// Close every zero-balance token account (ATA) and recover the ~0.0015 SOL rent each
		// one holds. This is the biggest recoverable "hidden cost" of small positions.
		res, err := s.crew.ReclaimRent(r.Context())
		if err != nil && res.Closed == 0 && res.Simulated == 0 {
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
		st := s.buildUIState(s.crew.StateSnapshot())
		st["rent_reclaim"] = res
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(st)
		return
	case "forward_watchlist":
		if !s.crew.AddToWatchlist(WatchlistToken{
			Mint:    req.Mint,
			Symbol:  req.Symbol,
			Verdict: req.Verdict,
			Reason:  req.Reason,
		}) {
			writeJSONError(w, http.StatusBadRequest, "alamat mint Solana tidak valid")
			return
		}
	case "remove_watchlist":
		s.crew.RemoveFromWatchlist(req.Mint)
	case "clear_watchlist":
		s.crew.ClearWatchlist()
	case "set_ai_directive":
		s.crew.SetAIStrategyPrompt(req.Prompt)
	case "close_position":
		if _, err := s.crew.ClosePosition(r.Context(), req.PositionID); err != nil {
			if errors.Is(err, ErrPositionNotFound) {
				writeJSONError(w, http.StatusNotFound, "posisi tidak ditemukan")
				return
			}
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
	case "force_close_position":
		// Release a "ghost" position: the token is already gone from the wallet (manual sell
		// in Phantom), so no swap is sent and the MaxOpenPositions slot is freed immediately.
		if _, err := s.crew.ForceClosePosition(r.Context(), req.PositionID); err != nil {
			switch {
			case errors.Is(err, ErrPositionNotFound):
				writeJSONError(w, http.StatusNotFound, "posisi tidak ditemukan")
			case errors.Is(err, ErrPositionStillFunded):
				writeJSONError(w, http.StatusConflict, err.Error())
			default:
				writeJSONError(w, http.StatusBadGateway, err.Error())
			}
			return
		}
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
	if !s.isValidCSRF(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPostBodyBytes)
	var req struct {
		Force bool `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	var err error
	if req.Force {
		err = s.crew.ResetForce(r.Context())
	} else {
		err = s.crew.Reset()
	}
	if err != nil {
		if errors.Is(err, ErrLivePositionsPresent) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, "reset failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.buildUIState(s.crew.StateSnapshot()))
}

func (s *Server) buildSettingsSnapshot() SettingsSnapshot {
	cfg := s.crew.ConfigSnapshot()
	armed, liveStatus := cfg.IsLiveExecutionArmed()
	uiBaseURL := cfg.LLMBaseURL
	uiModel := cfg.LLMModel
	if cfg.LLMProvider == "xai" {
		if cfg.DirectLLMBaseURL != "" {
			uiBaseURL = cfg.DirectLLMBaseURL
		}
		if cfg.DirectLLMModel != "" {
			uiModel = cfg.DirectLLMModel
		}
	}
	maxOpen := cfg.MaxOpenPositions
	if maxOpen < MinAllowedOpenPositions {
		maxOpen = MaxOpenPositions
	} else if maxOpen > MaxAllowedOpenPositions {
		maxOpen = MaxAllowedOpenPositions
	}
	return SettingsSnapshot{
		Mode:                cfg.Mode,
		ExecutionMode:       cfg.ExecutionMode,
		LiveConfirm:         cfg.LiveConfirm,
		HasLiveConfirm:      cfg.LiveConfirm == LiveConfirmPhrase,
		IntervalSec:         cfg.IntervalSec,
		LLMEnabled:          cfg.LLMEnabled,
		LLMProvider:         cfg.LLMProvider,
		LLMGate:             cfg.LLMGate,
		LLMBaseURL:          uiBaseURL,
		LLMModel:            uiModel,
		XAIModel:            cfg.XAIModel,
		XAIXSearch:          cfg.XAIXSearch,
		XAIWebSearch:        cfg.XAIWebSearch,
		XAIAllowedHandles:   cfg.XAIAllowedHandles,
		LLMCooldownSec:      cfg.GrokCooldownSec,
		HasLLMAPIKey:        cfg.DirectLLMAPIKey != "",
		HasAIGatewayKey:     cfg.AIGatewayAPIKey != "",
		HasXAIAPIKey:        cfg.XAIAPIKey != "",
		SolanaRPCURL:        cfg.SolanaRPCURL,
		SolanaPublicKey:     cfg.SolanaPublicKey,
		HasSolanaPrivateKey: cfg.SolanaPrivateKey != "",
		HasJupiterAPIKey:    cfg.JupiterAPIKey != "",
		MaxLiveTradeUSD:     cfg.MaxLiveTradeUSD,
		FixedTradeUSD:       cfg.FixedTradeUSD,
		MinSolForGas:        cfg.MinSolForGas,
		SlippageBps:         cfg.SlippageBps,
		PriorityFeeLamports: cfg.PriorityFeeLamports,
		TxConfirmTimeoutSec: cfg.TxConfirmTimeoutSec,
		MaxPriceImpactPct:   cfg.MaxPriceImpactPct,
		RugCheckBaseURL:     cfg.RugCheckBaseURL,
		MinLiquidityUSD:     cfg.MinLiquidityUSD,
		MaxTop10Pct:         cfg.MaxTop10Pct,
		MinLPLockedPct:      cfg.MinLPLockedPct,
		MaxChange1hPct:      cfg.MaxChange1hPct,
		StopLossPct:         cfg.StopLossPct,
		PriceStaleSec:       cfg.PriceStaleSec,
		TakeProfitPct:       cfg.TakeProfitPct,
		TakeProfitFracPct:   round2(cfg.TakeProfitFrac * 100),
		TakeProfit2Pct:      cfg.TakeProfit2Pct,
		TrailArmPct:         cfg.TrailArmPct,
		TrailGivebackPct:    cfg.TrailGivebackPct,
		AllowSafeToken2022:  cfg.AllowSafeToken2022,
		TrenchesEnabled:     cfg.TrenchesEnabled,
		TrenchesMaxAgeMin:   cfg.TrenchesMaxAgeMin,
		MaxOpenPositions:    maxOpen,
		LiveArmed:           armed,
		LiveStatus:          liveStatus,
		EnvWritable:         strings.TrimSpace(cfg.EnvPath) != "",
		EnvFilesLoaded:      append([]string(nil), cfg.EnvFilesLoaded...),
	}
}

func (s *Server) handleLLMTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !s.isValidCSRF(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	reply, provider, model, latencyMs, err := s.crew.TestLLMConnectionContext(r.Context())
	cfgSnap := s.crew.ConfigSnapshot()
	xSearchOn := cfgSnap.LLMProvider == "xai" && cfgSnap.XAIXSearch
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "invalid LLM configuration") || strings.Contains(err.Error(), "konfigurasi tidak cocok") {
			status = http.StatusBadRequest
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":               false,
			"error":            err.Error(),
			"provider":         provider,
			"model":            model,
			"latency_ms":       latencyMs,
			"x_search_enabled": xSearchOn,
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":               true,
		"reply":            reply,
		"provider":         provider,
		"model":            model,
		"latency_ms":       latencyMs,
		"x_search_enabled": xSearchOn,
	})
}

func (s *Server) handleAICommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !s.isValidCSRF(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPostBodyBytes)
	var req AICommandRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "format permintaan JSON tidak valid")
		return
	}
	rec, err := s.crew.RunAICommandContext(r.Context(), req)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "tidak boleh kosong") ||
			strings.Contains(err.Error(), "invalid LLM configuration") ||
			strings.Contains(err.Error(), "konfigurasi tidak cocok") {
			status = http.StatusBadRequest
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     false,
			"error":  err.Error(),
			"record": rec,
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":     true,
		"record": rec,
		"state":  s.buildUIState(s.crew.StateSnapshot()),
	})
}

func (s *Server) handleWallet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.crew.WalletStatus(r.Context()))
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.buildSettingsSnapshot())
	case http.MethodPost:
		if !s.isValidCSRF(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxPostBodyBytes)
		var req SettingsUpdate
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "format JSON tidak valid")
			return
		}
		cur := s.crew.ConfigSnapshot()
		if strings.TrimSpace(cur.EnvPath) == "" {
			writeJSONError(w, http.StatusBadRequest, "path file .env tidak tersedia")
			return
		}

		updates := map[string]string{}
		var removals []string

		if req.Mode != "" {
			mode := strings.ToLower(strings.TrimSpace(req.Mode))
			if mode != "demo" && mode != "live" {
				writeJSONError(w, http.StatusBadRequest, "DESK_MODE harus demo atau live")
				return
			}
			updates["DESK_MODE"] = mode
		}
		if req.ExecutionMode != "" {
			execMode := strings.ToLower(strings.TrimSpace(req.ExecutionMode))
			if execMode != "paper" && execMode != "dryrun" && execMode != "live" {
				writeJSONError(w, http.StatusBadRequest, "DESK_EXECUTION_MODE harus paper, dryrun, atau live")
				return
			}
			updates["DESK_EXECUTION_MODE"] = execMode
		}
		if req.LiveConfirm != nil {
			lc := strings.TrimSpace(*req.LiveConfirm)
			if lc == "" {
				removals = append(removals, "DESK_LIVE_CONFIRM")
			} else if lc != "I_UNDERSTAND_REAL_MONEY" {
				writeJSONError(w, http.StatusBadRequest, "DESK_LIVE_CONFIRM harus persis I_UNDERSTAND_REAL_MONEY (atau dikosongkan)")
				return
			} else {
				updates["DESK_LIVE_CONFIRM"] = lc
			}
		}
		if req.IntervalSec != nil {
			v := *req.IntervalSec
			if !isFinite(v) || v < MinIntervalSec || v > MaxIntervalSec {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Interval harus antara %.0f dan %.0f detik", MinIntervalSec, MaxIntervalSec))
				return
			}
			updates["DESK_INTERVAL_SEC"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.LLMCooldownSec != nil {
			v := *req.LLMCooldownSec
			if !isFinite(v) || v < 0 || v > MaxCooldownSec {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Cooldown AI harus antara 0 dan %.0f detik", MaxCooldownSec))
				return
			}
			updates["DESK_GROK_COOLDOWN_SEC"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.LLMEnabled != nil {
			if *req.LLMEnabled {
				updates["DESK_LLM_ENABLED"] = "true"
			} else {
				updates["DESK_LLM_ENABLED"] = "false"
			}
		}
		if strings.TrimSpace(req.LLMGate) != "" {
			gate := strings.ToLower(strings.TrimSpace(req.LLMGate))
			if gate != "advisory" && gate != "veto" {
				writeJSONError(w, http.StatusBadRequest, "DESK_LLM_GATE harus advisory atau veto")
				return
			}
			updates["DESK_LLM_GATE"] = gate
		}

		provider := cur.LLMProvider
		if strings.TrimSpace(req.LLMProvider) != "" {
			provider = strings.ToLower(strings.TrimSpace(req.LLMProvider))
			if provider != "openai-compatible" && provider != "xai" && provider != "vercel" {
				writeJSONError(w, http.StatusBadRequest, "Provider AI harus openai-compatible, xai, atau vercel")
				return
			}
			updates["DESK_LLM_PROVIDER"] = provider
		}

		if provider == "openai-compatible" {
			baseURL := strings.TrimSpace(req.LLMBaseURL)
			if baseURL != "" {
				if _, err := ValidateHTTPSURL(baseURL); err != nil {
					writeJSONError(w, http.StatusBadRequest, "DESK_LLM_BASE_URL harus berupa URL HTTPS yang valid")
					return
				}
				updates["DESK_LLM_BASE_URL"] = baseURL
			}
		}
		if provider != "xai" {
			if model := strings.TrimSpace(req.LLMModel); model != "" {
				if strings.ContainsAny(model, "\r\n\x00") {
					writeJSONError(w, http.StatusBadRequest, "DESK_LLM_MODEL tidak valid")
					return
				}
				updates["DESK_LLM_MODEL"] = model
			}
		}
		if xaiModel := strings.TrimSpace(req.XAIModel); xaiModel != "" {
			if strings.ContainsAny(xaiModel, "\r\n\x00") {
				writeJSONError(w, http.StatusBadRequest, "DESK_XAI_MODEL tidak valid")
				return
			}
			updates["DESK_XAI_MODEL"] = xaiModel
		}
		if req.XAIXSearch != nil {
			if *req.XAIXSearch {
				updates["DESK_XAI_X_SEARCH"] = "true"
			} else {
				updates["DESK_XAI_X_SEARCH"] = "false"
			}
		}
		if req.XAIWebSearch != nil {
			if *req.XAIWebSearch {
				updates["DESK_XAI_WEB_SEARCH"] = "true"
			} else {
				updates["DESK_XAI_WEB_SEARCH"] = "false"
			}
		}
		if req.XAIAllowedHandles != nil {
			rawHandles := strings.TrimSpace(*req.XAIAllowedHandles)
			if rawHandles == "" {
				removals = append(removals, "DESK_XAI_ALLOWED_HANDLES")
			} else {
				if strings.ContainsAny(rawHandles, "\r\n\x00") {
					writeJSONError(w, http.StatusBadRequest, "DESK_XAI_ALLOWED_HANDLES tidak valid")
					return
				}
				handles := parseXAIAllowedHandles(rawHandles)
				if len(handles) == 0 {
					writeJSONError(w, http.StatusBadRequest, "DESK_XAI_ALLOWED_HANDLES berisi handle X tidak valid (gunakan huruf/angka/underscore, maks 10 akun)")
					return
				}
				updates["DESK_XAI_ALLOWED_HANDLES"] = strings.Join(handles, ",")
			}
		}

		// Secret fields: keep existing unless explicitly cleared or replaced.
		if req.ClearLLMAPIKey {
			removals = append(removals, "DESK_LLM_API_KEY")
		} else if k := strings.TrimSpace(req.LLMAPIKey); k != "" {
			updates["DESK_LLM_API_KEY"] = k
		}
		if req.ClearAIGatewayKey {
			removals = append(removals, "AI_GATEWAY_API_KEY")
		} else if k := strings.TrimSpace(req.AIGatewayAPIKey); k != "" {
			updates["AI_GATEWAY_API_KEY"] = k
		}
		if req.ClearXAIAPIKey {
			removals = append(removals, "XAI_API_KEY")
		} else if k := strings.TrimSpace(req.XAIAPIKey); k != "" {
			updates["XAI_API_KEY"] = k
		}

		if req.SolanaRPCURL != nil {
			rpcURL := strings.TrimSpace(*req.SolanaRPCURL)
			if rpcURL != "" {
				if _, err := ValidateHTTPSRPCURL(rpcURL); err != nil {
					writeJSONError(w, http.StatusBadRequest, "SOLANA_RPC_URL harus berupa URL HTTPS yang valid")
					return
				}
				updates["SOLANA_RPC_URL"] = rpcURL
			} else if cur.SolanaRPCURL != "" {
				removals = append(removals, "SOLANA_RPC_URL")
			}
		}

		if req.SolanaPublicKey != nil {
			pubKey := strings.TrimSpace(*req.SolanaPublicKey)
			if pubKey != "" {
				if !isValidSolanaMint(pubKey) {
					writeJSONError(w, http.StatusBadRequest, "SOLANA_PUBLIC_KEY bukan alamat Base58 Solana yang valid")
					return
				}
				updates["SOLANA_PUBLIC_KEY"] = pubKey
			} else if cur.SolanaPublicKey != "" {
				removals = append(removals, "SOLANA_PUBLIC_KEY")
			}
		}

		if req.ClearSolanaPrivateKey {
			removals = append(removals, "SOLANA_PRIVATE_KEY")
		} else if k := strings.TrimSpace(req.SolanaPrivateKey); k != "" {
			if _, _, _, err := parseSolanaPrivateKey(k); err != nil {
				writeJSONError(w, http.StatusBadRequest, "SOLANA_PRIVATE_KEY tidak valid: "+err.Error())
				return
			}
			updates["SOLANA_PRIVATE_KEY"] = k
		}

		if req.ClearJupiterAPIKey {
			removals = append(removals, "DESK_JUPITER_API_KEY", "JUPITER_API_KEY")
		} else if k := cleanAPIKey(req.JupiterAPIKey); k != "" {
			updates["DESK_JUPITER_API_KEY"] = k
		}

		if req.MaxLiveTradeUSD != nil {
			v := *req.MaxLiveTradeUSD
			if !isFinite(v) || v <= 0 || v > MaxLiveTradeCapUSD {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_MAX_LIVE_TRADE_USD harus antara 0.1 dan %.0f", MaxLiveTradeCapUSD))
				return
			}
			updates["DESK_MAX_LIVE_TRADE_USD"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.FixedTradeUSD != nil {
			v := *req.FixedTradeUSD
			if !isFinite(v) || v < 0 || (v > 0 && v < MinFixedTradeUSD) || v > MaxFixedTradeUSD {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_FIXED_TRADE_USD harus 0 (pakai persentase) atau antara %.2f dan %.0f", MinFixedTradeUSD, MaxFixedTradeUSD))
				return
			}
			updates["DESK_FIXED_TRADE_USD"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.MinSolForGas != nil {
			v := *req.MinSolForGas
			if !isFinite(v) || v < MinLiveSolForGas || v > 10.0 {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_MIN_SOL_FOR_GAS harus antara %.3f dan 10", MinLiveSolForGas))
				return
			}
			updates["DESK_MIN_SOL_FOR_GAS"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.SlippageBps != nil {
			v := *req.SlippageBps
			if v < 1 || v > 5000 {
				writeJSONError(w, http.StatusBadRequest, "DESK_SLIPPAGE_BPS harus antara 1 dan 5000")
				return
			}
			updates["DESK_SLIPPAGE_BPS"] = strconv.Itoa(v)
		}
		if req.PriorityFeeLamports != nil {
			v := *req.PriorityFeeLamports
			if v < 0 || v > 10000000 {
				writeJSONError(w, http.StatusBadRequest, "DESK_PRIORITY_FEE_LAMPORTS harus antara 0 dan 10000000")
				return
			}
			updates["DESK_PRIORITY_FEE_LAMPORTS"] = strconv.Itoa(v)
		}
		if req.TxConfirmTimeoutSec != nil {
			v := *req.TxConfirmTimeoutSec
			if v < MinTxConfirmSec || v > MaxTxConfirmSec {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_TX_CONFIRM_TIMEOUT_SEC harus antara %d dan %d", MinTxConfirmSec, MaxTxConfirmSec))
				return
			}
			updates["DESK_TX_CONFIRM_TIMEOUT_SEC"] = strconv.Itoa(v)
		}
		if req.MaxPriceImpactPct != nil {
			v := *req.MaxPriceImpactPct
			if !isFinite(v) || v < 0.5 || v > 25.0 {
				writeJSONError(w, http.StatusBadRequest, "DESK_MAX_PRICE_IMPACT_PCT harus antara 0.5 dan 25")
				return
			}
			updates["DESK_MAX_PRICE_IMPACT_PCT"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.RugCheckBaseURL != nil {
			rc := strings.TrimSpace(*req.RugCheckBaseURL)
			if rc == "" {
				removals = append(removals, "DESK_RUGCHECK_BASE_URL")
			} else {
				if _, err := ValidateHTTPSURL(rc); err != nil {
					writeJSONError(w, http.StatusBadRequest, "DESK_RUGCHECK_BASE_URL harus berupa URL HTTPS yang valid")
					return
				}
				updates["DESK_RUGCHECK_BASE_URL"] = rc
			}
		}
		if req.MinLiquidityUSD != nil {
			v := *req.MinLiquidityUSD
			if !isFinite(v) || v < MinAllowedLiquidityUSD || v > MaxAllowedLiquidityUSD {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_MIN_LIQUIDITY_USD harus antara %.0f dan %.0f", MinAllowedLiquidityUSD, MaxAllowedLiquidityUSD))
				return
			}
			updates["DESK_MIN_LIQUIDITY_USD"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.MaxTop10Pct != nil {
			v := *req.MaxTop10Pct
			if !isFinite(v) || v < MinAllowedTop10Pct || v > MaxAllowedTop10Pct {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_MAX_TOP10_PCT harus antara %.0f dan %.0f", MinAllowedTop10Pct, MaxAllowedTop10Pct))
				return
			}
			updates["DESK_MAX_TOP10_PCT"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.MinLPLockedPct != nil {
			v := *req.MinLPLockedPct
			if !isFinite(v) || v < MinAllowedLPLockedPct || v > 100.0 {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_MIN_LP_LOCKED_PCT harus antara %.0f dan 100", MinAllowedLPLockedPct))
				return
			}
			updates["DESK_MIN_LP_LOCKED_PCT"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.StopLossPct != nil {
			v := *req.StopLossPct
			if !isFinite(v) || v >= 0 || v < MinStopLossPct {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_STOP_LOSS_PCT harus antara %.0f dan %.0f", MinStopLossPct, MaxStopLossPct))
				return
			}
			updates["DESK_STOP_LOSS_PCT"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.PriceStaleSec != nil {
			v := *req.PriceStaleSec
			if v < MinPriceStaleSec || v > MaxPriceStaleSec {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_PRICE_STALE_SEC harus antara %d dan %d", MinPriceStaleSec, MaxPriceStaleSec))
				return
			}
			updates["DESK_PRICE_STALE_SEC"] = strconv.Itoa(v)
		}
		if req.TakeProfitPct != nil {
			v := *req.TakeProfitPct
			if !isFinite(v) || v < MinTakeProfitPct || v > MaxTakeProfitPct {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_TAKE_PROFIT_PCT harus antara %.0f dan %.0f", MinTakeProfitPct, MaxTakeProfitPct))
				return
			}
			updates["DESK_TAKE_PROFIT_PCT"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.TakeProfitFracPct != nil {
			v := *req.TakeProfitFracPct
			if !isFinite(v) || v < MinTakeProfitFrac*100 || v > MaxTakeProfitFrac*100 {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Porsi TP1 harus antara %.0f%% dan %.0f%%", MinTakeProfitFrac*100, MaxTakeProfitFrac*100))
				return
			}
			updates["DESK_TAKE_PROFIT_FRAC"] = strconv.FormatFloat(round2(v/100), 'f', -1, 64)
		}
		if req.TakeProfit2Pct != nil {
			v := *req.TakeProfit2Pct
			if !isFinite(v) || v < MinTakeProfitPct || v > MaxTakeProfitPct {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_TAKE_PROFIT2_PCT harus antara %.0f dan %.0f", MinTakeProfitPct, MaxTakeProfitPct))
				return
			}
			updates["DESK_TAKE_PROFIT2_PCT"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.TrailArmPct != nil {
			v := *req.TrailArmPct
			if !isFinite(v) || v < MinTrailArmPct || v > MaxTrailArmPct {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Trailing arm harus antara %.0f%% dan %.0f%%", MinTrailArmPct, MaxTrailArmPct))
				return
			}
			updates["DESK_TRAIL_ARM_PCT"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.TrailGivebackPct != nil {
			v := *req.TrailGivebackPct
			if !isFinite(v) || v < MinTrailGivebackPct || v > MaxTrailGivebackPct {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Trailing giveback harus antara %.0f%% dan %.0f%%", MinTrailGivebackPct, MaxTrailGivebackPct))
				return
			}
			updates["DESK_TRAIL_GIVEBACK_PCT"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.MaxChange1hPct != nil {
			v := *req.MaxChange1hPct
			if !isFinite(v) || v < MinAllowedChange1hPct || v > MaxAllowedChange1hPct {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_MAX_CHANGE_1H_PCT harus antara %.0f dan %.0f", MinAllowedChange1hPct, MaxAllowedChange1hPct))
				return
			}
			updates["DESK_MAX_CHANGE_1H_PCT"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.AllowSafeToken2022 != nil {
			updates["DESK_ALLOW_SAFE_TOKEN2022"] = strconv.FormatBool(*req.AllowSafeToken2022)
		}
		if req.TrenchesEnabled != nil {
			updates["DESK_TRENCHES_ENABLED"] = strconv.FormatBool(*req.TrenchesEnabled)
		}
		if req.TrenchesMaxAgeMin != nil {
			v := *req.TrenchesMaxAgeMin
			if !isFinite(v) || v < MinAllowedTrenchesAgeMin || v > MaxAllowedTrenchesAgeMin {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_TRENCHES_MAX_AGE_MIN harus antara %.0f dan %.0f menit", MinAllowedTrenchesAgeMin, MaxAllowedTrenchesAgeMin))
				return
			}
			updates["DESK_TRENCHES_MAX_AGE_MIN"] = strconv.FormatFloat(v, 'f', -1, 64)
		}
		if req.MaxOpenPositions != nil {
			v := *req.MaxOpenPositions
			if v < MinAllowedOpenPositions || v > MaxAllowedOpenPositions {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("DESK_MAX_OPEN_POSITIONS harus antara %d dan %d", MinAllowedOpenPositions, MaxAllowedOpenPositions))
				return
			}
			updates["DESK_MAX_OPEN_POSITIONS"] = strconv.Itoa(v)
		}

		if err := UpdateDotEnvFile(cur.EnvPath, updates, removals); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "gagal menyimpan .env: "+err.Error())
			return
		}

		reloaded := LoadConfig(cur.EnvPath)
		reloaded.DataDir = cur.DataDir
		reloaded.Bind = cur.Bind
		reloaded.Port = cur.Port
		s.crew.ApplyConfig(reloaded)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"settings": s.buildSettingsSnapshot(),
			"state":    s.buildUIState(s.crew.StateSnapshot()),
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg})
}

// buildUIState maps DeskState to the JSON schema consumed by ui_main.html.
// positionPriceAgeSec returns how old the mark price of a position is, or -1 when it was never
// refreshed (so the dashboard can flag stale data instead of showing a frozen PnL).
func positionPriceAgeSec(p Position) int64 {
	if p.LastPriceUnix <= 0 {
		return -1
	}
	age := time.Now().Unix() - p.LastPriceUnix
	if age < 0 {
		return 0
	}
	return age
}

// positionPeakPct returns the peak gain of a position in percent (0 when entry price is unset).
func positionPeakPct(p Position) float64 {
	if !isFinite(p.EntryPrice) || p.EntryPrice <= 0 || !isFinite(p.PeakPrice) {
		return 0
	}
	return round2((p.PeakPrice - p.EntryPrice) / p.EntryPrice * 100.0)
}

func (s *Server) buildUIState(st DeskState) map[string]any {
	cfg := s.crew.ConfigSnapshot()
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
			"id":          p.ID,
			"mint":        p.Mint,
			"symbol":      p.Symbol,
			"execution":   execTag,
			"score":       p.Score,
			"stop_pct":    p.StopFloorPct,
			"current_usd": round2(p.SizeUSD*p.RemainingFrac + p.PnLUSD),
			"gain_pct":    p.PnLPct,
			"peak_pct":    positionPeakPct(p),
			"price_source": p.PriceSource,
			"price_age_sec": positionPriceAgeSec(p),
			"price_stale":  p.PriceStale,
			"floor_pct":   p.StopFloorPct,
			"tx_sig":      p.TxSig,
			"took_half":   p.TookHalf,
		})
		ticker = append(ticker, map[string]any{
			"symbol": p.Symbol,
			"price":  p.CurrentPrice,
			"chg":    p.PnLPct,
		})
	}

	logs := make([]map[string]any, 0, len(st.RecentLogs))
	agentLast := map[string]string{}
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
		logs = append(logs, map[string]any{
			"hhmm":  l.Time,
			"agent": l.Agent,
			"msg":   l.Message,
			"level": lvl,
		})
	}

	killedByRule := newKilledByRuleMap()
	for k, v := range st.KilledByRule {
		killedByRule[k] = v
	}
	killedTotal := st.KilledTotal
	scanned := st.ScannedTotal
	traded := st.TradedTotal
	if minTraded := len(st.OpenPositions) + len(st.ClosedTrades); traded < minTraded {
		traded = minTraded
	}

	updatedAtWIB := formatWIBTimestamp(st.UpdatedAt)
	loggerLast := agentLast["logger"]
	if loggerLast == "" {
		if updatedAtWIB != "" {
			loggerLast = "State saved · " + updatedAtWIB
		} else {
			loggerLast = "Ready"
		}
	}

	walletPub := st.WalletPubKey
	hasSigner := st.WalletHasSigner
	if walletPub == "" {
		walletPub = cfg.SolanaPublicKey
	}
	s.crew.mu.RLock()
	if s.crew.wallet != nil {
		if pub := s.crew.wallet.PublicKey(); pub != "" {
			walletPub = pub
		}
		hasSigner = s.crew.wallet.HasSigner()
	}
	s.crew.mu.RUnlock()
	_, rpcErr := ValidateHTTPSRPCURL(cfg.SolanaRPCURL)
	rpcConfigured := rpcErr == nil

	analystBadge := "70+"
	if cfg.LLMEnabled {
		if cfg.LLMGate == "veto" {
			analystBadge = "70+ · AI VETO"
		} else {
			analystBadge = "70+ · AI ADV"
		}
	}

	scoutBadge := fmt.Sprintf("%d cyc", st.CycleCount)
	if len(st.AIWatchlist) > 0 {
		scoutBadge = fmt.Sprintf("%d cyc · %d WL", st.CycleCount, len(st.AIWatchlist))
	}

	maxOpen := cfg.MaxOpenPositions
	if maxOpen < MinAllowedOpenPositions {
		maxOpen = MaxOpenPositions
	} else if maxOpen > MaxAllowedOpenPositions {
		maxOpen = MaxAllowedOpenPositions
	}

	agents := map[string]any{
		"scout":    map[string]any{"last": agentLast["scout"], "badge": scoutBadge},
		"filter":   map[string]any{"last": agentLast["filter"], "badge": fmt.Sprintf("%d killed", killedTotal)},
		"analyst":  map[string]any{"last": agentLast["analyst"], "badge": analystBadge},
		"executor": map[string]any{"last": agentLast["executor"], "badge": fmt.Sprintf("%d/%d open", len(st.OpenPositions), maxOpen)},
		"risk":     map[string]any{"last": agentLast["risk"], "badge": "-6% / trail"},
		"logger":   map[string]any{"last": loggerLast, "badge": fmt.Sprintf("%d logs", len(st.RecentLogs))},
	}

	llmConfigured := cleanAPIKey(cfg.LLMAPIKey) != "" && cfg.LLMModel != ""
	watchlist := st.AIWatchlist
	if watchlist == nil {
		watchlist = []WatchlistToken{}
	}
	recentCmds := st.RecentAICommands
	if recentCmds == nil {
		recentCmds = []AICommandRecord{}
	}

	return map[string]any{
		"stopped":              st.Stopped,
		"live_armed":           st.LiveArmed,
		"live_status":          st.LiveStatus,
		"max_live_trade_usd":   cfg.MaxLiveTradeUSD,
		"fixed_trade_usd":      cfg.FixedTradeUSD,
		"min_sol_for_gas":      cfg.MinSolForGas,
		"paper":                st.Paper,
		"execution_mode":       cfg.ExecutionMode,
		"mode":                 st.Mode,
		"llm_enabled":          cfg.LLMEnabled,
		"llm_configured":       llmConfigured,
		"llm_gate":             cfg.LLMGate,
		"llm_provider":         cfg.LLMProvider,
		"llm_model":            cfg.LLMModel,
		"xai_x_search":         cfg.LLMProvider == "xai" && cfg.XAIXSearch,
		"trenches_enabled":     cfg.TrenchesEnabled,
		"trenches_max_age_min": cfg.TrenchesMaxAgeMin,
		"max_open_positions":   maxOpen,
		"rpc_configured":       rpcConfigured,
		"wallet_pubkey":        walletPub,
		"has_signer":           hasSigner,
		"wallet_sol_balance":   st.WalletSolBalance,
		"wallet_sol_price_usd": st.WalletSolPriceUSD,
		"wallet_balance_usd":   st.WalletBalanceUSD,
		"wallet_synced":        st.WalletSynced,
		"wallet_balance_err":   st.WalletBalanceErr,
		"wallet_synced_at":     st.WalletSyncedAt,
		"live_equity_usd":      st.LiveEquityUSD,
		"live_start_usd":       st.LiveStartUSD,
		"live_pnl_usd":         st.LivePnLUSD,
		"live_pnl_pct":         st.LivePnLPct,
		"server_time_wib":      nowWIBClock(),
		"updated_at_wib":       updatedAtWIB,
		"equity_usd":           st.EquityUSD,
		"pnl_usd":              pnlUSD,
		"pnl_pct":              st.DayPnLPct,
		"multiplier":           round2(mult),
		"scanned":              scanned,
		"traded":               traded,
		"killed_total":         killedTotal,
		"ticker":               ticker,
		"agents":               agents,
		"open_positions":       openPos,
		"logs":                 logs,
		"killed_by_rule":       killedByRule,
		"ai_strategy_prompt":   st.AIStrategyPrompt,
		"ai_watchlist":         watchlist,
		"recent_ai_commands":   recentCmds,
		"last_cycle_diag":      st.LastCycleDiag,
	}
}
