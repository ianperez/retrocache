package config_test

import (
	"testing"

	"github.com/ianperez/retrocache/internal/config"
)

func TestESDEMediaAliasCaseInsensitive(t *testing.T) {
	cases := map[string]string{
		"box-2D":       "covers",
		"box-2d":       "covers",
		"BOX-2D":       "covers",
		"box-3d":       "3dboxes",
		"box-2d-back":  "backcovers",
		"support-2d":   "physicalmedia",
		"  wheel-HD  ": "marquees",
		"unknown-type": "",
	}
	for in, want := range cases {
		if got := config.ESDEMediaAlias(in); got != want {
			t.Errorf("ESDEMediaAlias(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadEnvOverridesStrictParsingAndEmptyAllowed(t *testing.T) {
	t.Run("malformed int returns error", func(t *testing.T) {
		t.Setenv("RETROCACHE_SCREENSCRAPER_MAX_THREADS", "not-a-number")
		if _, err := config.Load(""); err == nil {
			t.Fatalf("expected error for malformed int env var")
		}
	})

	t.Run("malformed bool returns error", func(t *testing.T) {
		t.Setenv("RETROCACHE_UI_ENABLED", "definitely-maybe")
		if _, err := config.Load(""); err == nil {
			t.Fatalf("expected error for malformed bool env var")
		}
	})

	t.Run("empty int and bool env vars treated as unset", func(t *testing.T) {
		t.Setenv("RETROCACHE_SCREENSCRAPER_MAX_THREADS", "   ")
		t.Setenv("RETROCACHE_UI_ENABLED", "")
		t.Setenv("RETROCACHE_IGDB_ENABLED", " ")
		cfg, err := config.Load("")
		if err != nil {
			t.Fatalf("unexpected error for blank int/bool env vars: %v", err)
		}
		if cfg.ScreenScraper.MaxThreads != config.Default().ScreenScraper.MaxThreads {
			t.Fatalf("MaxThreads = %d, want default %d", cfg.ScreenScraper.MaxThreads, config.Default().ScreenScraper.MaxThreads)
		}
		if !cfg.Server.UIEnabled {
			t.Fatalf("UIEnabled should keep default true")
		}
	})

	t.Run("empty string env var disables MITM connect listener", func(t *testing.T) {
		t.Setenv("RETROCACHE_MITM_CONNECT_LISTEN_ADDR", "")
		cfg, err := config.Load("")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.MITM.ConnectListen != "" {
			t.Fatalf("ConnectListen = %q, want empty", cfg.MITM.ConnectListen)
		}
	})
}

func TestValidateListenAddrAlwaysAndSingleLabelUpstreamDNS(t *testing.T) {
	cfg := config.Default()
	cfg.MITM.Enabled = false
	cfg.Server.ListenAddr = "not-a-valid-listen-addr"
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected invalid server.listen_addr to fail Validate even when MITM is disabled")
	}

	cfg = config.Default()
	cfg.MITM.UpstreamDNS = "pihole:53"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected single-label upstream DNS pihole:53 to be valid, got: %v", err)
	}

	cfg = config.Default()
	cfg.MITM.Enabled = true
	cfg.MITM.InterceptDomains = []string{"singlelabel"}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected single-label intercept domain to still be rejected")
	}
}
