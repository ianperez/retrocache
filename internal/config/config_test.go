package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"gopkg.in/yaml.v3"
)

func TestLoadYAMLNormalizationAndInlineProviderRates(t *testing.T) {
	yamlContent := `
server:
  listen_addr: "127.0.0.1:9090"
  public_base_url: "https://cache.example.com///"
  log_format: "JSON"
  log_level: "DEBUG"
storage:
  db_path: "/tmp/rc.db"
  media_dir: "/tmp/media"
  media_policies:
    image:
      enabled: true
      max_bytes: 1048576
      max_file_bytes: 65536
      eviction: "lru"
providers:
  order: ["IGDB", "hasheous", "igdb", "  "]
hasheous:
  enabled: true
  base_url: "https://hasheous.local/"
  max_threads: 3
  max_rpm: 90
  negative_cache_ttl: "12h"
igdb:
  base_url: "https://api.igdb.com/v4/"
  client_id: "  cid  "
  client_secret: "  csec  "
  max_threads: 8
  max_rpm: 120
  negative_cache_ttl: "6h"
steamgriddb:
  api_key: "  sgdb-key  "
  max_threads: 4
  max_rpm: 45
  negative_cache_ttl: "3h"
freshness:
  mutable_systems: ["Switch", "PC", "switch", " "]
mitm:
  enabled: false
  connect_listen_addr: "disabled"
  dns_tls_listen_addr: "off"
  intercept_domains: ["API.ScreenScraper.fr.", "api.screenscraper.fr"]
`
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config yaml: %v", err)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	if cfg.Server.PublicBaseURL != "https://cache.example.com" {
		t.Errorf("PublicBaseURL = %q", cfg.Server.PublicBaseURL)
	}
	if cfg.Server.LogFormat != "json" || cfg.Server.LogLevel != "debug" {
		t.Errorf("log settings = (%q, %q), want (json, debug)", cfg.Server.LogFormat, cfg.Server.LogLevel)
	}

	// Partial media_policies override must retain default video/manual categories.
	if cfg.MediaPolicy("image").MaxBytes != 1048576 {
		t.Errorf("image policy max_bytes = %d, want 1048576", cfg.MediaPolicy("image").MaxBytes)
	}
	if cfg.MediaPolicy("video").MaxBytes != config.Default().MediaPolicy("video").MaxBytes {
		t.Errorf("video default media policy was not backfilled")
	}
	if cfg.MediaPolicy("unknown-cat").MaxBytes != config.Default().MediaPolicy("image").MaxBytes {
		t.Errorf("unknown category should fall back to default image policy")
	}

	// Inline ProviderRateConfig fields must unmarshal cleanly and clamp IGDB max_threads <= 2.
	if cfg.Hasheous.MaxThreads != 3 || cfg.Hasheous.MaxRPM != 90 || cfg.Hasheous.NegativeCacheTTL.Duration != 12*time.Hour {
		t.Errorf("unexpected Hasheous rate config: %+v", cfg.Hasheous.ProviderRateConfig)
	}
	if cfg.IGDB.MaxThreads != 2 || cfg.IGDB.MaxRPM != 120 || cfg.IGDB.NegativeCacheTTL.Duration != 6*time.Hour {
		t.Errorf("expected IGDB max_threads clamped to 2 and rate parsed, got %+v", cfg.IGDB.ProviderRateConfig)
	}
	if cfg.SteamGridDB.MaxThreads != 4 || cfg.SteamGridDB.MaxRPM != 45 || cfg.SteamGridDB.NegativeCacheTTL.Duration != 3*time.Hour {
		t.Errorf("unexpected SteamGridDB rate config: %+v", cfg.SteamGridDB.ProviderRateConfig)
	}

	// Auto-enable & defensive ProviderOrder copy.
	if !cfg.IsIGDBEnabled() || !cfg.IsSteamGridDBEnabled() || !cfg.IsHasheousEnabled() {
		t.Errorf("expected all three providers enabled: igdb=%v sgdb=%v hasheous=%v",
			cfg.IsIGDBEnabled(), cfg.IsSteamGridDBEnabled(), cfg.IsHasheousEnabled())
	}
	order := cfg.ProviderOrder()
	if len(order) != 2 || order[0] != "igdb" || order[1] != "hasheous" {
		t.Fatalf("unexpected ProviderOrder: %v", order)
	}
	order[0] = "mutated"
	if cfg.ProviderOrder()[0] != "igdb" {
		t.Fatalf("ProviderOrder did not return a defensive clone")
	}

	// MutableSystems normalized and case-insensitive.
	if !cfg.IsMutableSystem("SWITCH") || !cfg.IsMutableSystem("pc") || cfg.IsMutableSystem("snes") {
		t.Errorf("unexpected IsMutableSystem behavior: %v", cfg.Freshness.MutableSystems)
	}

	// MITM listener normalization & domain dedup.
	if cfg.MITM.ConnectListen != "" || cfg.MITM.DNSTLSListen != "" {
		t.Errorf("expected disabled/off listeners normalized to empty, got (%q, %q)", cfg.MITM.ConnectListen, cfg.MITM.DNSTLSListen)
	}
	if len(cfg.MITM.InterceptDomains) != 1 || cfg.MITM.InterceptDomains[0] != "api.screenscraper.fr" {
		t.Errorf("unexpected InterceptDomains: %v", cfg.MITM.InterceptDomains)
	}

	// Duration round-trip YAML marshaling.
	d := config.Duration{Duration: 90 * time.Second}
	b, err := yaml.Marshal(d)
	if err != nil || !strings.Contains(string(b), "1m30s") {
		t.Fatalf("Duration MarshalYAML = (%q, %v)", string(b), err)
	}
}

func TestEnvOverridesTriStateAndCSV(t *testing.T) {
	t.Setenv("RETROCACHE_IGDB_CLIENT_ID", "cid")
	t.Setenv("RETROCACHE_IGDB_CLIENT_SECRET", "csec")
	t.Setenv("RETROCACHE_IGDB_ENABLED", "false")
	t.Setenv("RETROCACHE_STEAMGRIDDB_API_KEY", "key")
	t.Setenv("RETROCACHE_STEAMGRIDDB_ENABLED", "true")
	t.Setenv("RETROCACHE_PROVIDERS_ORDER", "Hasheous, ScreenScraper, hasheous")

	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.IsIGDBEnabled() {
		t.Errorf("explicit RETROCACHE_IGDB_ENABLED=false must disable IGDB even with creds")
	}
	if !cfg.IsSteamGridDBEnabled() {
		t.Errorf("expected SteamGridDB enabled")
	}
	if got := cfg.ProviderOrder(); len(got) != 2 || got[0] != "hasheous" || got[1] != "screenscraper" {
		t.Errorf("ProviderOrder = %v, want [hasheous screenscraper]", got)
	}
}

func TestValidateInvariantsAndPortCollisions(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*config.Config)
		wantOK bool
	}{
		{
			name:   "defaults valid",
			mutate: func(_ *config.Config) {},
			wantOK: true,
		},
		{
			name:   "client_passthrough requires server creds",
			mutate: func(c *config.Config) { c.ScreenScraper.CredentialMode = "client_passthrough" },
			wantOK: false,
		},
		{
			name:   "invalid synthesize_mode",
			mutate: func(c *config.Config) { c.ScreenScraper.SynthesizeMode = "bogus" },
			wantOK: false,
		},
		{
			name:   "reserve pct > 100",
			mutate: func(c *config.Config) { c.ScreenScraper.DailyQuotaReservePct = 101 },
			wantOK: false,
		},
		{
			name:   "hasheous max_rpm < 1",
			mutate: func(c *config.Config) { c.Hasheous.MaxRPM = 0 },
			wantOK: false,
		},
		{
			name: "MITM wildcard vs specific IP port collision",
			mutate: func(c *config.Config) {
				c.MITM.Enabled = true
				c.Server.ListenAddr = ":8080"
				c.MITM.ConnectListen = "127.0.0.1:8080"
				c.MITM.DNSTLSListen = ""
			},
			wantOK: false,
		},
		{
			name: "MITM ephemeral port :0 exempt from collision",
			mutate: func(c *config.Config) {
				c.MITM.Enabled = true
				c.Server.ListenAddr = "127.0.0.1:0"
				c.MITM.ConnectListen = "127.0.0.1:0"
				c.MITM.DNSTLSListen = "127.0.0.1:0"
			},
			wantOK: true,
		},
		{
			name: "MITM rejects wildcard intercept domain",
			mutate: func(c *config.Config) {
				c.MITM.Enabled = true
				c.MITM.InterceptDomains = []string{"*.screenscraper.fr"}
			},
			wantOK: false,
		},
		{
			name: "MITM rejects IP literal intercept domain",
			mutate: func(c *config.Config) {
				c.MITM.Enabled = true
				c.MITM.InterceptDomains = []string{"1.1.1.1"}
			},
			wantOK: false,
		},
		{
			name: "MITM requires at least one listener",
			mutate: func(c *config.Config) {
				c.MITM.Enabled = true
				c.MITM.ConnectListen = ""
				c.MITM.DNSTLSListen = ""
			},
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			tc.mutate(cfg)
			err := cfg.Validate()
			if tc.wantOK && err != nil {
				t.Fatalf("expected valid config, got error: %v", err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("expected validation error, got nil")
			}
		})
	}
}

func TestParseUpstreamDNS(t *testing.T) {
	valid := []struct {
		in       string
		wantHost string
		wantPort string
	}{
		{"", "", ""},
		{"1.1.1.1", "1.1.1.1", "53"},
		{"1.1.1.1:5353", "1.1.1.1", "5353"},
		{"2606:4700:4700::1111", "2606:4700:4700::1111", "53"},
		{"[2606:4700:4700::1111]", "2606:4700:4700::1111", "53"},
		{"[2606:4700:4700::1111]:8053", "2606:4700:4700::1111", "8053"},
		{"pihole", "pihole", "53"},
		{"pihole:8053", "pihole", "8053"},
		{"dns.quad9.net.", "dns.quad9.net.", "53"},
	}
	for _, tc := range valid {
		h, p, err := config.ParseUpstreamDNS(tc.in)
		if err != nil {
			t.Errorf("ParseUpstreamDNS(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if h != tc.wantHost || p != tc.wantPort {
			t.Errorf("ParseUpstreamDNS(%q) = (%q, %q), want (%q, %q)", tc.in, h, p, tc.wantHost, tc.wantPort)
		}
	}

	invalid := []string{
		"1.1.1.1:",
		"1.1.1.1:0",
		"1.1.1.1:70000",
		"[::1",
		"::1]",
		":53",
		"bad host:53",
		"*.example.com:53",
	}
	for _, in := range invalid {
		if h, p, err := config.ParseUpstreamDNS(in); err == nil {
			t.Errorf("ParseUpstreamDNS(%q) expected error, got (%q, %q)", in, h, p)
		}
	}
}
