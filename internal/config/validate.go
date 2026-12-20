package config

import (
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

func normalizeListenerAddr(addr string) string {
	s := strings.TrimSpace(addr)
	switch strings.ToLower(s) {
	case "", "off", "disabled", "none":
		return ""
	default:
		return s
	}
}

func cleanUniqueStrings(vals []string, trimSuffix string) []string {
	cleaned := make([]string, 0, len(vals))
	seen := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		v = strings.ToLower(strings.TrimSpace(v))
		if trimSuffix != "" {
			v = strings.TrimSuffix(v, trimSuffix)
		}
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		cleaned = append(cleaned, v)
	}
	return cleaned
}

func normalize(cfg *Config) {
	cfg.Server.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.Server.PublicBaseURL), "/")
	cfg.ScreenScraper.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.ScreenScraper.BaseURL), "/")
	cfg.ScreenScraper.MediaBaseURL = strings.TrimRight(strings.TrimSpace(cfg.ScreenScraper.MediaBaseURL), "/")
	cfg.Hasheous.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Hasheous.BaseURL), "/")
	cfg.IGDB.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.IGDB.BaseURL), "/")
	cfg.IGDB.AuthURL = strings.TrimRight(strings.TrimSpace(cfg.IGDB.AuthURL), "/")
	cfg.IGDB.ImageBaseURL = strings.TrimRight(strings.TrimSpace(cfg.IGDB.ImageBaseURL), "/")
	cfg.IGDB.ClientID = strings.TrimSpace(cfg.IGDB.ClientID)
	cfg.IGDB.ClientSecret = strings.TrimSpace(cfg.IGDB.ClientSecret)
	cfg.SteamGridDB.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.SteamGridDB.BaseURL), "/")
	cfg.SteamGridDB.APIKey = strings.TrimSpace(cfg.SteamGridDB.APIKey)

	cfg.Server.LogFormat = strings.ToLower(strings.TrimSpace(cfg.Server.LogFormat))
	cfg.Server.LogLevel = strings.ToLower(strings.TrimSpace(cfg.Server.LogLevel))
	cfg.ScreenScraper.CredentialMode = strings.ToLower(strings.TrimSpace(cfg.ScreenScraper.CredentialMode))
	cfg.ScreenScraper.SynthesizeMode = strings.ToLower(strings.TrimSpace(cfg.ScreenScraper.SynthesizeMode))

	if cleaned := cleanUniqueStrings(cfg.Providers.Order, ""); len(cleaned) == 0 {
		cfg.Providers.Order = slices.Clone(defaultProviderOrder)
	} else {
		cfg.Providers.Order = cleaned
	}

	if len(cfg.Freshness.MutableSystems) > 0 {
		cfg.Freshness.MutableSystems = cleanUniqueStrings(cfg.Freshness.MutableSystems, "")
	}

	// Clamp IGDB max_threads <= 2 so Scheduler burst (= maxThreads*2) never exceeds IGDB's 4 req/s cap.
	if cfg.IGDB.MaxThreads > 2 {
		cfg.IGDB.MaxThreads = 2
	}

	// Normalize MITM listener addresses and intercept_domains.
	cfg.MITM.ConnectListen = normalizeListenerAddr(cfg.MITM.ConnectListen)
	cfg.MITM.DNSTLSListen = normalizeListenerAddr(cfg.MITM.DNSTLSListen)
	cfg.MITM.CADir = strings.TrimSpace(cfg.MITM.CADir)
	cfg.MITM.UpstreamDNS = strings.TrimSpace(cfg.MITM.UpstreamDNS)
	if len(cfg.MITM.InterceptDomains) > 0 {
		cfg.MITM.InterceptDomains = cleanUniqueStrings(cfg.MITM.InterceptDomains, ".")
	}

	if cfg.Storage.MediaPolicies == nil {
		cfg.Storage.MediaPolicies = maps.Clone(defaultMediaPolicies)
	} else {
		for cat, def := range defaultMediaPolicies {
			if _, exists := cfg.Storage.MediaPolicies[cat]; !exists {
				cfg.Storage.MediaPolicies[cat] = def
			}
		}
	}
}

// Validate checks configuration invariants and fails fast on dangerous misconfigurations.
func (c *Config) Validate() error {
	if c.Server.ListenAddr == "" {
		return fmt.Errorf("server.listen_addr must not be empty")
	}
	if _, _, err := parseListenAddr(c.Server.ListenAddr); err != nil {
		return fmt.Errorf("invalid server.listen_addr %q: %w", c.Server.ListenAddr, err)
	}
	if c.Storage.DBPath == "" {
		return fmt.Errorf("storage.db_path must not be empty")
	}
	if c.Storage.MediaDir == "" {
		return fmt.Errorf("storage.media_dir must not be empty")
	}
	switch c.ScreenScraper.CredentialMode {
	case "server_preferred", "client_passthrough":
	default:
		return fmt.Errorf("invalid screenscraper.credential_mode %q (want server_preferred or client_passthrough)", c.ScreenScraper.CredentialMode)
	}
	if c.ScreenScraper.CredentialMode == "client_passthrough" && !c.HasServerScreenScraperCreds() {
		return fmt.Errorf("screenscraper.credential_mode=client_passthrough requires server devid/devpassword because scrubbed media URLs cannot forward client credentials on media misses")
	}
	switch c.ScreenScraper.SynthesizeMode {
	case "prefer_prewarm", "on_quota_exceeded", "never":
	default:
		return fmt.Errorf("invalid screenscraper.synthesize_mode %q (want prefer_prewarm, on_quota_exceeded, or never)", c.ScreenScraper.SynthesizeMode)
	}
	if c.ScreenScraper.MaxThreads < 1 {
		return fmt.Errorf("screenscraper.max_threads must be >= 1")
	}
	if c.ScreenScraper.MaxRPM < 1 {
		return fmt.Errorf("screenscraper.max_rpm must be >= 1")
	}
	if c.ScreenScraper.DailyQuotaReservePct < 0 || c.ScreenScraper.DailyQuotaReservePct > 100 {
		return fmt.Errorf("screenscraper.daily_quota_reserve_pct must be between 0 and 100")
	}
	for _, pr := range []struct {
		name string
		rate ProviderRateConfig
	}{
		{"hasheous", c.Hasheous.ProviderRateConfig},
		{"igdb", c.IGDB.ProviderRateConfig},
		{"steamgriddb", c.SteamGridDB.ProviderRateConfig},
	} {
		if pr.rate.MaxThreads < 1 || pr.rate.MaxRPM < 1 {
			return fmt.Errorf("%s.max_threads and %s.max_rpm must be >= 1", pr.name, pr.name)
		}
	}
	if c.MITM.UpstreamDNS != "" {
		if _, _, err := ParseUpstreamDNS(c.MITM.UpstreamDNS); err != nil {
			return fmt.Errorf("invalid mitm.upstream_dns %q: %w", c.MITM.UpstreamDNS, err)
		}
	}
	if c.MITM.Enabled {
		if err := c.validateMITM(); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateMITM() error {
	if c.MITM.CADir == "" {
		return fmt.Errorf("mitm.ca_dir must not be empty when mitm.enabled is true")
	}
	if c.MITM.ConnectListen == "" && c.MITM.DNSTLSListen == "" {
		return fmt.Errorf("at least one of mitm.connect_listen_addr or mitm.dns_tls_listen_addr must be set when mitm.enabled is true")
	}
	if len(c.MITM.InterceptDomains) == 0 {
		return fmt.Errorf("mitm.intercept_domains must contain at least one domain when mitm.enabled is true")
	}
	for _, d := range c.MITM.InterceptDomains {
		if !isValidInterceptDomain(d) {
			return fmt.Errorf("invalid mitm.intercept_domains entry %q (must be a concrete DNS hostname without wildcards, IP literals, schemes, or ports)", d)
		}
	}
	type parsedListener struct {
		name     string
		host     string
		port     int
		wildcard bool
	}
	var active []parsedListener
	for _, l := range []struct {
		name string
		addr string
	}{
		{"server.listen_addr", c.Server.ListenAddr},
		{"mitm.connect_listen_addr", c.MITM.ConnectListen},
		{"mitm.dns_tls_listen_addr", c.MITM.DNSTLSListen},
	} {
		if l.addr == "" {
			continue
		}
		h, p, err := parseListenAddr(l.addr)
		if err != nil {
			return fmt.Errorf("invalid %s %q: %w", l.name, l.addr, err)
		}
		wc := h == "" || h == "0.0.0.0" || h == "::" || h == "*"
		pl := parsedListener{name: l.name, host: h, port: p, wildcard: wc}
		for _, prev := range active {
			if pl.port == 0 || prev.port == 0 || pl.port != prev.port {
				continue
			}
			if pl.wildcard || prev.wildcard || strings.EqualFold(pl.host, prev.host) {
				return fmt.Errorf("%s (%q) collides with %s on port %d", pl.name, l.addr, prev.name, pl.port)
			}
		}
		active = append(active, pl)
	}
	return nil
}

func parseListenAddr(addr string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return "", 0, err
	}
	if portStr == "" {
		return "", 0, fmt.Errorf("port must not be empty")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return "", 0, fmt.Errorf("port %q must be between 0 and 65535", portStr)
	}
	return strings.TrimSpace(host), port, nil
}

// ParseUpstreamDNS parses and validates a DNS resolver address (IPv4, bare/bracketed IPv6,
// or hostname with optional :port, defaulting omitted port to "53"). Returns ("", "", nil) for empty input.
func ParseUpstreamDNS(raw string) (host, port string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", nil
	}
	var portStr string
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		// Bracketed IPv6 literal without port, e.g. "[2606:4700:4700::1111]"
		host = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
		portStr = "53"
	} else if h, p, splitErr := net.SplitHostPort(s); splitErr == nil {
		host = h
		portStr = p
		if portStr == "" {
			return "", "", fmt.Errorf("port must not be empty")
		}
	} else {
		// Bare IPv4, IPv6, or hostname without port.
		if strings.HasPrefix(s, "[") || strings.HasSuffix(s, "]") {
			return "", "", fmt.Errorf("malformed IPv6 bracket syntax")
		}
		if strings.Count(s, ":") == 1 {
			return "", "", fmt.Errorf("invalid host:port %q", s)
		}
		host = s
		portStr = "53"
	}
	portNum, convErr := strconv.Atoi(portStr)
	if convErr != nil || portNum < 1 || portNum > 65535 {
		return "", "", fmt.Errorf("port %q must be between 1 and 65535", portStr)
	}
	if host == "" {
		return "", "", fmt.Errorf("host must not be empty")
	}
	if _, parseErr := netip.ParseAddr(host); parseErr == nil {
		return host, strconv.Itoa(portNum), nil
	}
	if !isValidHostname(strings.TrimSuffix(strings.ToLower(host), "."), 1) {
		return "", "", fmt.Errorf("invalid DNS host %q", host)
	}
	return host, strconv.Itoa(portNum), nil
}

func isValidInterceptDomain(d string) bool {
	return isValidHostname(d, 2)
}

func isValidHostname(d string, minLabels int) bool {
	if d == "" || len(d) > 253 {
		return false
	}
	if strings.ContainsAny(d, "*:/\\ \t\r\n?#@") {
		return false
	}
	if _, err := netip.ParseAddr(d); err == nil {
		return false
	}
	labels := strings.Split(d, ".")
	if len(labels) < minLabels {
		return false
	}
	for _, lbl := range labels {
		if len(lbl) == 0 || len(lbl) > 63 {
			return false
		}
		if lbl[0] == '-' || lbl[len(lbl)-1] == '-' {
			return false
		}
		for i := range len(lbl) {
			ch := lbl[i]
			if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-') {
				return false
			}
		}
	}
	return true
}
