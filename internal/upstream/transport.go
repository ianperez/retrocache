package upstream

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// TransportOptions configures the hardened outbound HTTP client.
type TransportOptions struct {
	UpstreamDNS    string
	AllowLoopback  bool // Enabled in tests with httptest.NewServer/NewTLSServer
	RequestTimeout time.Duration
}

// NewHTTPClient constructs an outbound HTTP client with SSRF-guarded redirects
// (restricting redirects to HTTPS *.screenscraper.fr unless AllowLoopback is set)
// and optional custom upstream DNS (used only when MITM DNS-override is enabled).
func NewHTTPClient(opts TransportOptions) *http.Client {
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	if dnsAddr := strings.TrimSpace(opts.UpstreamDNS); dnsAddr != "" {
		if _, _, err := net.SplitHostPort(dnsAddr); err != nil {
			dnsAddr = net.JoinHostPort(dnsAddr, "53")
		}
		dialer.Resolver = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				d := &net.Dialer{Timeout: 5 * time.Second}
				return d.DialContext(ctx, network, dnsAddr)
			},
		}
	}

	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	return &http.Client{
		Transport: tr,
		Timeout:   opts.RequestTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("stopped after 5 redirects")
			}
			if !IsAllowedScreenScraperURL(req.URL.Scheme, req.URL.Hostname(), opts.AllowLoopback) {
				return fmt.Errorf("blocked unsafe upstream redirect to %s://%s", req.URL.Scheme, req.URL.Hostname())
			}
			return nil
		},
	}
}

// IsAllowedScreenScraperURL validates that an outbound host belongs to *.screenscraper.fr over HTTPS
// (or loopback when AllowLoopback is enabled for local mock testing).
func IsAllowedScreenScraperURL(scheme, host string, allowLoopback bool) bool {
	s := strings.ToLower(strings.TrimSpace(scheme))
	h := strings.ToLower(strings.TrimSpace(host))
	if allowLoopback {
		if h == "localhost" || h == "127.0.0.1" || h == "::1" {
			return s == "http" || s == "https"
		}
	}
	if s != "https" {
		return false
	}
	return h == "screenscraper.fr" || strings.HasSuffix(h, ".screenscraper.fr")
}
