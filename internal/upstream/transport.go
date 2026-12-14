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
	AddHopHeader     bool     // Sets X-RetroCache-Hop: 1 on outbound requests to detect MITM DNS loops
	RequestTimeout   time.Duration
}

// HopHeaderName is stamped on outbound upstream requests when MITM is enabled to prevent DNS loops.
const HopHeaderName = "X-RetroCache-Hop"

// NewCustomResolver returns a Go-native *net.Resolver targeting upstreamDNS (handling IPv4,
// bare or bracketed IPv6, and host:port, defaulting empty/omitted port to 53). Returns nil if empty.
func NewCustomResolver(upstreamDNS string) *net.Resolver {
	dnsAddr := strings.TrimSpace(upstreamDNS)
	if dnsAddr == "" {
		return nil
	}
	if strings.HasPrefix(dnsAddr, "[") && strings.HasSuffix(dnsAddr, "]") {
		host := strings.TrimSuffix(strings.TrimPrefix(dnsAddr, "["), "]")
		dnsAddr = net.JoinHostPort(host, "53")
	} else if h, p, err := net.SplitHostPort(dnsAddr); err == nil {
		if p == "" {
			p = "53"
		}
		dnsAddr = net.JoinHostPort(h, p)
	} else {
		dnsAddr = net.JoinHostPort(dnsAddr, "53")
	}
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, network, dnsAddr)
		},
	}
}

type hopHeaderTransport struct {
	base *http.Transport
}

func (h *hopHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r2 := req.Clone(req.Context())
	if r2.Header == nil {
		r2.Header = make(http.Header)
	}
	r2.Header.Set(HopHeaderName, "1")
	return h.base.RoundTrip(r2)
}

func (h *hopHeaderTransport) CloseIdleConnections() {
	h.base.CloseIdleConnections()
}

// NewHTTPClient constructs an outbound HTTP client with SSRF-guarded redirects
// (restricting redirects to HTTPS AllowedDomains unless AllowLoopback is set),
// cross-host auth header stripping, optional custom upstream DNS, and optional MITM loop-guard header.
func NewHTTPClient(opts TransportOptions) *http.Client {
	allowed := opts.AllowedDomains
	if len(allowed) == 0 {
		allowed = []string{"screenscraper.fr"}
	}
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	if resolver := NewCustomResolver(opts.UpstreamDNS); resolver != nil {
		dialer.Resolver = resolver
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

	var rt http.RoundTripper = tr
	if opts.AddHopHeader {
		rt = &hopHeaderTransport{base: tr}
	}

	return &http.Client{
		Transport: rt,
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
