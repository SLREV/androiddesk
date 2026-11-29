package desk

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const defaultHTTPUserAgent = "GrokBotDesk/1.0"

var (
	secretQueryParamRe = regexp.MustCompile(`(?i)([?&](?:api[-_]?key|apikey|token|key|secret|auth|password)=)[^&\s"'<>]+`)
	bearerSecretRe     = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-+/=]+`)
)

// newMobileTransport builds an HTTP/1.1 transport hardened for Android mobile networks:
//   - Prefers IPv4 first (avoiding broken carrier IPv6 blackholes) with automatic IPv6 fallback.
//   - Disables HTTP/2 multiplexing to prevent stalled/dead pooled streams across Wi-Fi <-> cellular switches.
//   - Bounds dial, TLS handshake, response header, and idle socket lifetimes.
func newMobileTransport() *http.Transport {
	dialer := &net.Dialer{
		Timeout:   8 * time.Second,
		KeepAlive: 15 * time.Second,
	}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network == "tcp" && !strings.HasPrefix(addr, "[") {
				v4Ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				conn, err := dialer.DialContext(v4Ctx, "tcp4", addr)
				cancel()
				if err == nil {
					return conn, nil
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
			return dialer.DialContext(ctx, network, addr)
		},
		ForceAttemptHTTP2:     false,
		TLSNextProto:          make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       20 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 18 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func newMobileHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 22 * time.Second
	}
	return &http.Client{
		Transport: newMobileTransport(),
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func redactURLSecrets(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return secretQueryParamRe.ReplaceAllString(trimmed, "${1}<redacted>")
	}
	hasQuery := u.RawQuery != ""
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	out := u.String()
	if hasQuery {
		out += "?<redacted>"
	}
	return out
}

func redactSecretsInText(s string) string {
	s = secretQueryParamRe.ReplaceAllString(s, "${1}<redacted>")
	s = bearerSecretRe.ReplaceAllString(s, "Bearer <redacted>")
	return s
}

// sanitizeNetworkError formats transport/RPC errors cleanly without ever exposing
// API keys in URL query parameters (such as Helius ?api-key=...) or Bearer tokens.
func sanitizeNetworkError(err error) string {
	if err == nil {
		return ""
	}
	var urlErr *url.Error
	target := ""
	inner := err
	if errors.As(err, &urlErr) && urlErr != nil {
		target = redactURLSecrets(urlErr.URL)
		if urlErr.Err != nil {
			inner = urlErr.Err
		}
	}
	rawMsg := redactSecretsInText(err.Error())
	if urlErr != nil && urlErr.URL != "" && target != "" {
		rawMsg = strings.ReplaceAll(rawMsg, urlErr.URL, target)
	}

	isTimeout := errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(rawMsg, "Client.Timeout") ||
		strings.Contains(rawMsg, "timeout awaiting response headers") ||
		strings.Contains(rawMsg, "TLS handshake timeout")
	if !isTimeout {
		var netErr net.Error
		if errors.As(inner, &netErr) && netErr.Timeout() {
			isTimeout = true
		}
	}
	if isTimeout {
		if target != "" {
			return fmt.Sprintf("timeout koneksi ke %s (server tidak merespons — cek jaringan/VPN atau ganti endpoint RPC)", target)
		}
		return "timeout koneksi jaringan (server tidak merespons — cek jaringan/VPN atau coba lagi)"
	}
	return truncate(rawMsg, 220)
}

func isTransientNetworkError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"client.timeout",
		"timeout awaiting response headers",
		"tls handshake timeout",
		"connection reset",
		"broken pipe",
		"unexpected eof",
		"use of closed network connection",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func setStandardJSONHeaders(req *http.Request) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", defaultHTTPUserAgent)
}

func cleanAPIKey(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'`)
	s = strings.TrimSpace(s)
	if len(s) > 7 && strings.EqualFold(s[:7], "bearer ") {
		s = strings.TrimSpace(s[7:])
	}
	return s
}
