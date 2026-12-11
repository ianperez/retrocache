package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration wraps time.Duration for human-readable YAML/env parsing (e.g. "24h", "5m").
type Duration struct {
	time.Duration
}

// UnmarshalYAML parses duration strings in YAML.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var raw string
	if err := value.Decode(&raw); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	d.Duration = parsed
	return nil
}

// MarshalYAML encodes duration strings in YAML.
func (d Duration) MarshalYAML() (any, error) {
	return d.Duration.String(), nil
}

// Config is the root configuration for RetroCache.
type Config struct {
	Server        ServerConfig        `yaml:"server"`
	Storage       StorageConfig       `yaml:"storage"`
	ScreenScraper ScreenScraperConfig `yaml:"screenscraper"`
	Freshness     FreshnessConfig     `yaml:"freshness"`
	MITM          MITMConfig          `yaml:"mitm"`
}

// ServerConfig controls HTTP server networking, auth, CORS, and logging.
type ServerConfig struct {
	ListenAddr         string   `yaml:"listen_addr"`
	PublicBaseURL      string   `yaml:"public_base_url"`
	TrustedProxies     []string `yaml:"trusted_proxies"`
	CORSAllowedOrigins []string `yaml:"cors_allowed_origins"`
	APIKey             string   `yaml:"api_key"`
	RefreshCooldown    Duration `yaml:"refresh_cooldown"`
	LogFormat          string   `yaml:"log_format"`
	LogLevel           string   `yaml:"log_level"`
}

// StorageConfig controls SQLite paths, CAS media directory, and eviction budgets.
type StorageConfig struct {
	DBPath           string                       `yaml:"db_path"`
	MediaDir         string                       `yaml:"media_dir"`
	HitFlushInterval Duration                     `yaml:"hit_flush_interval"`
	CleanupInterval  Duration                     `yaml:"cleanup_interval"`
	MediaPolicies    map[string]MediaPolicyConfig `yaml:"media_policies"`
}

// MediaPolicyConfig configures per-category caching and LRU caps.
type MediaPolicyConfig struct {
	Enabled      bool   `yaml:"enabled"`
	MaxBytes     int64  `yaml:"max_bytes"`
	MaxFileBytes int64  `yaml:"max_file_bytes"`
	Eviction     string `yaml:"eviction"`
}

// ScreenScraperConfig holds ScreenScraper API v2 credentials, quotas, and proxy behavior.
type ScreenScraperConfig struct {
	BaseURL                   string   `yaml:"base_url"` // Defaults to https://api.screenscraper.fr/api2 (override in tests)
	MediaBaseURL              string   `yaml:"media_base_url"`
	DevID                     string   `yaml:"devid"`
	DevPassword               string   `yaml:"devpassword"`
	SoftName                  string   `yaml:"softname"`
	SSID                      string   `yaml:"ssid"`
	SSPassword                string   `yaml:"sspassword"`
	CredentialMode            string   `yaml:"credential_mode"` // "server_preferred" | "client_passthrough"
	MaxThreads                int      `yaml:"max_threads"`
	MaxRPM                    int      `yaml:"max_rpm"`
	DailyQuotaReservePct      int      `yaml:"daily_quota_reserve_pct"`
	AdvertiseMaxThreads       int      `yaml:"advertise_max_threads"`
	PreferredRegions          []string `yaml:"preferred_regions"`
	PreferredLanguages        []string `yaml:"preferred_languages"`
	NegativeCacheROMTTL       Duration `yaml:"negative_cache_rom_ttl"`
	NegativeCacheMediaTTL     Duration `yaml:"negative_cache_media_ttl"`
	ListCacheTTL              Duration `yaml:"list_cache_ttl"`
	SearchCacheTTL            Duration `yaml:"search_cache_ttl"`
	UserInfoCacheTTL          Duration `yaml:"user_info_cache_ttl"`
	SynthesizeMode            string   `yaml:"synthesize_mode"` // "prefer_prewarm" | "on_quota_exceeded" | "never"
	PreferPrewarmRequireMedia bool     `yaml:"prefer_prewarm_require_media"`
}

// FreshnessConfig defines the classic-game immutability & recent-title revalidation policy.
type FreshnessConfig struct {
	ImmutableCutoffYear  int      `yaml:"immutable_cutoff_year"`
	MutableSystems       []string `yaml:"mutable_systems"`
	RecentTitleTTL       Duration `yaml:"recent_title_ttl"`
	StaleWhileRevalidate bool     `yaml:"stale_while_revalidate"`
}

// MITMConfig holds optional Phase 4 MITM listener settings.
type MITMConfig struct {
	Enabled          bool     `yaml:"enabled"`
	ConnectListen    string   `yaml:"connect_listen_addr"`
	DNSTLSListen     string   `yaml:"dns_tls_listen_addr"`
	CADir            string   `yaml:"ca_dir"`
	InterceptDomains []string `yaml:"intercept_domains"`
	AllowPassthrough bool     `yaml:"allow_passthrough"`
	UpstreamDNS      string   `yaml:"upstream_dns"`
}

// Default returns a Config populated with safe, production-ready defaults.
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			ListenAddr:      ":8080",
			RefreshCooldown: Duration{5 * time.Minute},
			LogFormat:       "text",
			LogLevel:        "info",
		},
		Storage: StorageConfig{
			DBPath:           "./data/retrocache.db",
			MediaDir:         "./media",
			HitFlushInterval: Duration{5 * time.Second},
			CleanupInterval:  Duration{15 * time.Minute},
			MediaPolicies: map[string]MediaPolicyConfig{
				"image": {
					Enabled:      true,
					MaxBytes:     50 << 30, // 50 GiB
					MaxFileBytes: 25 << 20, // 25 MiB
					Eviction:     "lru",
				},
				"video": {
					Enabled:      true,
					MaxBytes:     100 << 30, // 100 GiB
					MaxFileBytes: 256 << 20, // 256 MiB
					Eviction:     "lru",
				},
				"manual": {
					Enabled:      true,
					MaxBytes:     20 << 30,  // 20 GiB
					MaxFileBytes: 100 << 20, // 100 MiB
					Eviction:     "lru",
				},
			},
		},
		ScreenScraper: ScreenScraperConfig{
			BaseURL:                   "https://api.screenscraper.fr/api2",
			MediaBaseURL:              "https://neoclone.screenscraper.fr",
			SoftName:                  "retrocache",
			CredentialMode:            "server_preferred",
			MaxThreads:                2,
			MaxRPM:                    60,
			DailyQuotaReservePct:      20,
			AdvertiseMaxThreads:       8,
			PreferredRegions:          []string{"us", "wor", "eu", "ss", "jp"},
			PreferredLanguages:        []string{"en"},
			NegativeCacheROMTTL:       Duration{24 * time.Hour},
			NegativeCacheMediaTTL:     Duration{168 * time.Hour},
			ListCacheTTL:              Duration{720 * time.Hour},
			SearchCacheTTL:            Duration{720 * time.Hour},
			UserInfoCacheTTL:          Duration{5 * time.Minute},
			SynthesizeMode:            "prefer_prewarm",
			PreferPrewarmRequireMedia: true,
		},
		Freshness: FreshnessConfig{
			ImmutableCutoffYear:  2015,
			MutableSystems:       []string{"switch", "ps4", "ps5", "xboxone", "xboxseries", "pc", "windows"},
			RecentTitleTTL:       Duration{720 * time.Hour},
			StaleWhileRevalidate: true,
		},
		MITM: MITMConfig{
			Enabled:       false,
			ConnectListen: ":8888",
			DNSTLSListen:  ":8443",
			CADir:         "./data/ca",
			InterceptDomains: []string{
				"api.screenscraper.fr",
				"www.screenscraper.fr",
				"neoclone.screenscraper.fr",
				"media.screenscraper.fr",
				"screenscraper.fr",
			},
			AllowPassthrough: false,
		},
	}
}

// Load reads YAML config (if path is non-empty and exists), applies RETROCACHE_* env overrides,
// normalizes values, and validates invariants.
func Load(path string) (*Config, error) {
	cfg := Default()

	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %q: %w", path, err)
		}
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config %q: %w", path, err)
		}
	}

	applyEnvOverrides(cfg)
	normalize(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyEnvOverrides(cfg *Config) {
	setStr := func(env string, dst *string) {
		if v, ok := os.LookupEnv(env); ok {
			*dst = v
		}
	}
	setInt := func(env string, dst *int) {
		if v, ok := os.LookupEnv(env); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				*dst = n
			}
		}
	}
	setBool := func(env string, dst *bool) {
		if v, ok := os.LookupEnv(env); ok {
			if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
				*dst = b
			}
		}
	}

	setStr("RETROCACHE_LISTEN_ADDR", &cfg.Server.ListenAddr)
	setStr("RETROCACHE_PUBLIC_BASE_URL", &cfg.Server.PublicBaseURL)
	setStr("RETROCACHE_API_KEY", &cfg.Server.APIKey)
	setStr("RETROCACHE_LOG_FORMAT", &cfg.Server.LogFormat)
	setStr("RETROCACHE_LOG_LEVEL", &cfg.Server.LogLevel)

	setStr("RETROCACHE_DB_PATH", &cfg.Storage.DBPath)
	setStr("RETROCACHE_MEDIA_DIR", &cfg.Storage.MediaDir)

	setStr("RETROCACHE_SCREENSCRAPER_BASE_URL", &cfg.ScreenScraper.BaseURL)
	setStr("RETROCACHE_SCREENSCRAPER_DEVID", &cfg.ScreenScraper.DevID)
	setStr("RETROCACHE_SCREENSCRAPER_DEVPASSWORD", &cfg.ScreenScraper.DevPassword)
	setStr("RETROCACHE_SCREENSCRAPER_SOFTNAME", &cfg.ScreenScraper.SoftName)
	setStr("RETROCACHE_SCREENSCRAPER_SSID", &cfg.ScreenScraper.SSID)
	setStr("RETROCACHE_SCREENSCRAPER_SSPASSWORD", &cfg.ScreenScraper.SSPassword)
	setStr("RETROCACHE_SCREENSCRAPER_CREDENTIAL_MODE", &cfg.ScreenScraper.CredentialMode)
	setInt("RETROCACHE_SCREENSCRAPER_MAX_THREADS", &cfg.ScreenScraper.MaxThreads)
	setInt("RETROCACHE_SCREENSCRAPER_MAX_RPM", &cfg.ScreenScraper.MaxRPM)
	setInt("RETROCACHE_SCREENSCRAPER_ADVERTISE_MAX_THREADS", &cfg.ScreenScraper.AdvertiseMaxThreads)
	setStr("RETROCACHE_SCREENSCRAPER_SYNTHESIZE_MODE", &cfg.ScreenScraper.SynthesizeMode)
	setBool("RETROCACHE_SCREENSCRAPER_PREFER_PREWARM_REQUIRE_MEDIA", &cfg.ScreenScraper.PreferPrewarmRequireMedia)

	setInt("RETROCACHE_IMMUTABLE_CUTOFF_YEAR", &cfg.Freshness.ImmutableCutoffYear)
	setBool("RETROCACHE_STALE_WHILE_REVALIDATE", &cfg.Freshness.StaleWhileRevalidate)

	setBool("RETROCACHE_MITM_ENABLED", &cfg.MITM.Enabled)
	setStr("RETROCACHE_MITM_UPSTREAM_DNS", &cfg.MITM.UpstreamDNS)
}

func normalize(cfg *Config) {
	cfg.Server.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.Server.PublicBaseURL), "/")
	cfg.ScreenScraper.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.ScreenScraper.BaseURL), "/")
	cfg.ScreenScraper.MediaBaseURL = strings.TrimRight(strings.TrimSpace(cfg.ScreenScraper.MediaBaseURL), "/")
	cfg.Server.LogFormat = strings.ToLower(strings.TrimSpace(cfg.Server.LogFormat))
	cfg.Server.LogLevel = strings.ToLower(strings.TrimSpace(cfg.Server.LogLevel))
	cfg.ScreenScraper.CredentialMode = strings.ToLower(strings.TrimSpace(cfg.ScreenScraper.CredentialMode))
	cfg.ScreenScraper.SynthesizeMode = strings.ToLower(strings.TrimSpace(cfg.ScreenScraper.SynthesizeMode))

	if cfg.Storage.MediaPolicies == nil {
		cfg.Storage.MediaPolicies = Default().Storage.MediaPolicies
	}
	defaults := Default().Storage.MediaPolicies
	for cat, def := range defaults {
		if _, exists := cfg.Storage.MediaPolicies[cat]; !exists {
			cfg.Storage.MediaPolicies[cat] = def
		}
	}
}

// Validate checks configuration invariants and fails fast on dangerous misconfigurations.
func (c *Config) Validate() error {
	if c.Server.ListenAddr == "" {
		return fmt.Errorf("server.listen_addr must not be empty")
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
	return nil
}

// HasServerScreenScraperCreds reports whether server-side developer credentials are configured.
func (c *Config) HasServerScreenScraperCreds() bool {
	return c.ScreenScraper.DevID != "" && c.ScreenScraper.DevPassword != ""
}

// MediaPolicy returns the configured policy for a media category ("image", "video", "manual").
func (c *Config) MediaPolicy(category string) MediaPolicyConfig {
	if p, ok := c.Storage.MediaPolicies[category]; ok {
		return p
	}
	return Default().Storage.MediaPolicies["image"]
}

// IsMutableSystem reports whether a system slug is configured as mutable (e.g. Switch, PS4, Windows).
func (c *Config) IsMutableSystem(slug string) bool {
	s := strings.ToLower(strings.TrimSpace(slug))
	for _, m := range c.Freshness.MutableSystems {
		if strings.ToLower(strings.TrimSpace(m)) == s {
			return true
		}
	}
	return false
}
