package desk

import (
	"encoding/json"
	"path/filepath"
	"sync"
)

// MobileController provides a gomobile-compatible API (only primitive types: string, int, bool, error)
// so `gomobile bind -target=android ./pkg/desk` or `-target=ios ./pkg/desk` works out of the box.
type MobileController struct {
	mu      sync.Mutex
	crew    *Crew
	server  *Server
	running bool
}

var defaultMobile = &MobileController{}

// StartDesk starts the standalone 6-Agent Trading Desk + Dashboard and returns the authenticated URL.
// External .env is loaded from envPath (if non-empty) or from dataDir/.env.
func StartDesk(bind string, port int, mode string, dataDir string, envPath string) (string, error) {
	return defaultMobile.Start(bind, port, mode, dataDir, envPath)
}

// StopDesk stops both the crew loop and HTTP dashboard server.
func StopDesk() error {
	return defaultMobile.Stop()
}

// IsRunning reports whether the mobile desk is currently running.
func IsRunning() bool {
	return defaultMobile.IsRunning()
}

// GetStateJSON returns the current DeskState serialized as JSON.
func GetStateJSON() string {
	return defaultMobile.GetStateJSON()
}

// TriggerEmergencyStop activates the emergency STOP file.
func TriggerEmergencyStop() error {
	return defaultMobile.TriggerEmergencyStop()
}

// ResumeTrading removes the emergency STOP file.
func ResumeTrading() error {
	return defaultMobile.ResumeTrading()
}

func (m *MobileController) Start(bind string, port int, mode string, dataDir string, envPath string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running {
		return "", nil
	}
	if envPath == "" && dataDir != "" {
		envPath = filepath.Join(dataDir, ".env")
	}
	cfg := LoadConfig(envPath)
	if bind != "" {
		cfg.Bind = bind
	}
	if port > 0 && port <= 65535 {
		cfg.Port = port
	}
	if mode == "live" || mode == "demo" {
		cfg.Mode = mode
	}
	if dataDir != "" {
		cfg.DataDir = dataDir
	}
	crew := NewCrew(cfg)
	server := NewServer(cfg, crew)
	url, err := server.Start()
	if err != nil {
		crew.StopLoop()
		return "", err
	}
	crew.StartLoop()
	m.crew = crew
	m.server = server
	m.running = true
	return url, nil
}

func (m *MobileController) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		return nil
	}
	m.crew.StopLoop()
	err := m.server.Stop()
	m.crew = nil
	m.server = nil
	m.running = false
	return err
}

func (m *MobileController) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

func (m *MobileController) GetStateJSON() string {
	m.mu.Lock()
	crew := m.crew
	m.mu.Unlock()
	if crew == nil {
		return "{}"
	}
	b, _ := json.Marshal(crew.StateSnapshot())
	return string(b)
}

func (m *MobileController) TriggerEmergencyStop() error {
	m.mu.Lock()
	crew := m.crew
	m.mu.Unlock()
	if crew == nil {
		return nil
	}
	return crew.TriggerStop("mobile_emergency_stop")
}

func (m *MobileController) ResumeTrading() error {
	m.mu.Lock()
	crew := m.crew
	m.mu.Unlock()
	if crew == nil {
		return nil
	}
	return crew.Resume()
}
