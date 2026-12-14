package upstream

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TransportOptions configures the hardened outbound HTTP client.
type TransportOptions struct {
	UpstreamDNS      string
	AllowedDomains   []string // Defaults to ["screenscraper.fr"] when empty
	AllowLoopback    bool     // Enabled in tests with httptest.NewServer/NewTLSServer
	DisableRedirects bool     // Rejects all redirects (e.g. OAuth2 token POST)
	RequestTimeout   time.Duration
}

// NewHTTPClient constructs an outbound HTTP client with SSRF-guarded redirects
// (restricting redirects to HTTPS AllowedDomains unless AllowLoopback is set),
// cross-host auth header stripping, and optional custom upstream DNS.
func NewHTTPClient(opts TransportOptions) *http.Client {
	allowed := opts.AllowedDomains
	if len(allowed) == 0 {
		allowed = []string{"screenscraper.fr"}
	}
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
			if opts.DisableRedirects {
				return http.ErrUseLastResponse
			}
			if len(via) >= 5 {
				return fmt.Errorf("stopped after 5 redirects")
			}
			if !IsAllowedDomainURL(req.URL.Scheme, req.URL.Hostname(), allowed, opts.AllowLoopback) {
				return fmt.Errorf("blocked unsafe upstream redirect to %s://%s", req.URL.Scheme, req.URL.Hostname())
			}
			// Strip sensitive auth headers whenever a redirect changes hostname from the initial request.
			if len(via) > 0 && !strings.EqualFold(req.URL.Hostname(), via[0].URL.Hostname()) {
				req.Header.Del("Authorization")
				req.Header.Del("Client-ID")
			}
			return nil
		},
	}
}

// IsAllowedDomainURL validates that an outbound host belongs to one of allowedDomains over HTTPS
// (or loopback when allowLoopback is enabled for local mock testing).
func IsAllowedDomainURL(scheme, host string, allowedDomains []string, allowLoopback bool) bool {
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
	for _, dom := range allowedDomains {
		d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(dom), "."))
		if d == "" {
			continue
		}
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}

// AppendURLHost appends the hostname of rawURL (if valid and non-empty) to domains.
// Used so self-hosted or custom provider base URLs work with SSRF allowlists.
func AppendURLHost(domains []string, rawURL string) []string {
	out := make([]string, 0, len(domains)+1)
	out = append(out, domains...)
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && u.Hostname() != "" {
		out = append(out, strings.ToLower(u.Hostname()))
	}
	return out
}

// IsAllowedScreenScraperURL validates that an outbound host belongs to *.screenscraper.fr over HTTPS
// (or loopback when AllowLoopback is enabled for local mock testing).
func IsAllowedScreenScraperURL(scheme, host string, allowLoopback bool) bool {
	return IsAllowedDomainURL(scheme, host, []string{"screenscraper.fr"}, allowLoopback)
}
