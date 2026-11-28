package desk

import (
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestStopClosesActiveEventStreams(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir(), Bind: "127.0.0.1", Port: 0, Paper: true, Mode: "demo"}
	crew := NewCrew(cfg)
	server := NewServer(cfg, crew)
	address, err := server.Start()
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/api/events"
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if err := server.Stop(); err != nil {
		t.Fatalf("stop with SSE: %v", err)
	}
}
