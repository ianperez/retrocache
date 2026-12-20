package config

import (
	"fmt"
	"maps"
	"slices"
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
	Providers     ProvidersConfig     `yaml:"providers"`
	ScreenScraper ScreenScraperConfig `yaml:"screenscraper"`
	Hasheous      HasheousConfig      `yaml:"hasheous"`
	IGDB          IGDBConfig          `yaml:"igdb"`
	SteamGridDB   SteamGridDBConfig   `yaml:"steamgriddb"`
	Freshness     FreshnessConfig     `yaml:"freshness"`
	MITM          MITMConfig          `yaml:"mitm"`
}

// ProvidersConfig controls multi-provider resolution order for unified /v1/* endpoints.
type ProvidersConfig struct {
	Order []string `yaml:"order"`
}

// ProviderRateConfig holds shared concurrency, RPM, and negative-cache TTL settings for providers.
type ProviderRateConfig struct {
	MaxThreads       int      `yaml:"max_threads"`
	MaxRPM           int      `yaml:"max_rpm"`
	NegativeCacheTTL Duration `yaml:"negative_cache_ttl"`
}

// HasheousConfig holds keyless ROM hash-to-ID lookup settings (hasheous.org or self-hosted).
type HasheousConfig struct {
	Enabled            bool   `yaml:"enabled"`
	BaseURL            string `yaml:"base_url"`
	ProviderRateConfig `yaml:",inline"`
}

// IGDBConfig holds Twitch OAuth2 + IGDB v4 metadata and artwork settings.
type IGDBConfig struct {
	Enabled            *bool  `yaml:"enabled"` // nil = auto-enable when client_id & client_secret are set
	BaseURL            string `yaml:"base_url"`
	AuthURL            string `yaml:"auth_url"`
	ImageBaseURL       string `yaml:"image_base_url"`
	ClientID           string `yaml:"client_id"`
	ClientSecret       string `yaml:"client_secret"`
	ProviderRateConfig `yaml:",inline"`
}

// SteamGridDBConfig holds SteamGridDB v2 community artwork provider settings.
type SteamGridDBConfig struct {
	Enabled            *bool  `yaml:"enabled"` // nil = auto-enable when api_key is set
	BaseURL            string `yaml:"base_url"`
	APIKey             string `yaml:"api_key"`
	AllowNSFW          bool   `yaml:"allow_nsfw"`
	AllowHumor         bool   `yaml:"allow_humor"`
	ProviderRateConfig `yaml:",inline"`
}

// ServerConfig controls HTTP server networking, auth, CORS, and logging.
type ServerConfig struct {
	ListenAddr         string   `yaml:"listen_addr"`
	PublicBaseURL      string   `yaml:"public_base_url"`
	TrustedProxies     []string `yaml:"trusted_proxies"`
	CORSAllowedOrigins []string `yaml:"cors_allowed_origins"`
	APIKey             string   `yaml:"api_key"`
	UIEnabled          bool     `yaml:"ui_enabled"`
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

var (
	defaultProviderOrder      = []string{"screenscraper", "hasheous", "igdb", "steamgriddb"}
	defaultPreferredRegions   = []string{"us", "wor", "eu", "ss", "jp"}
	defaultPreferredLanguages = []string{"en"}
	defaultMutableSystems     = []string{"switch", "ps4", "ps5", "xboxone", "xboxseries", "pc", "windows"}
	defaultInterceptDomains   = []string{
		"api.screenscraper.fr",
		"www.screenscraper.fr",
		"neoclone.screenscraper.fr",
		"media.screenscraper.fr",
		"medias.screenscraper.fr",
		"screenscraper.fr",
	}
	defaultMediaPolicies = map[string]MediaPolicyConfig{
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
	}
)

// Default returns a Config populated with safe, production-ready defaults.
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			ListenAddr:      ":8080",
			UIEnabled:       true,
			RefreshCooldown: Duration{5 * time.Minute},
			LogFormat:       "text",
			LogLevel:        "info",
		},
		Storage: StorageConfig{
			DBPath:           "./data/retrocache.db",
			MediaDir:         "./media",
			HitFlushInterval: Duration{5 * time.Second},
			CleanupInterval:  Duration{15 * time.Minute},
			MediaPolicies:    maps.Clone(defaultMediaPolicies),
		},
		Providers: ProvidersConfig{
			Order: slices.Clone(defaultProviderOrder),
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
			PreferredRegions:          slices.Clone(defaultPreferredRegions),
			PreferredLanguages:        slices.Clone(defaultPreferredLanguages),
			NegativeCacheROMTTL:       Duration{24 * time.Hour},
			NegativeCacheMediaTTL:     Duration{168 * time.Hour},
			ListCacheTTL:              Duration{720 * time.Hour},
			SearchCacheTTL:            Duration{720 * time.Hour},
			UserInfoCacheTTL:          Duration{5 * time.Minute},
			SynthesizeMode:            "prefer_prewarm",
			PreferPrewarmRequireMedia: true,
		},
		Hasheous: HasheousConfig{
			Enabled: true,
			BaseURL: "https://hasheous.org",
			ProviderRateConfig: ProviderRateConfig{
				MaxThreads:       2,
				MaxRPM:           60,
				NegativeCacheTTL: Duration{24 * time.Hour},
			},
		},
		IGDB: IGDBConfig{
			Enabled:      nil,
			BaseURL:      "https://api.igdb.com/v4",
			AuthURL:      "https://id.twitch.tv/oauth2/token",
			ImageBaseURL: "https://images.igdb.com/igdb/image/upload",
			ProviderRateConfig: ProviderRateConfig{
				MaxThreads:       2,
				MaxRPM:           180,
				NegativeCacheTTL: Duration{24 * time.Hour},
			},
		},
		SteamGridDB: SteamGridDBConfig{
			Enabled:    nil,
			BaseURL:    "https://www.steamgriddb.com/api/v2",
			AllowNSFW:  false,
			AllowHumor: false,
			ProviderRateConfig: ProviderRateConfig{
				MaxThreads:       2,
				MaxRPM:           60,
				NegativeCacheTTL: Duration{24 * time.Hour},
			},
		},
		Freshness: FreshnessConfig{
			ImmutableCutoffYear:  2015,
			MutableSystems:       slices.Clone(defaultMutableSystems),
			RecentTitleTTL:       Duration{720 * time.Hour},
			StaleWhileRevalidate: true,
		},
		MITM: MITMConfig{
			Enabled:          false,
			ConnectListen:    ":8888",
			DNSTLSListen:     ":8443",
			CADir:            "./data/ca",
			InterceptDomains: slices.Clone(defaultInterceptDomains),
			AllowPassthrough: false,
		},
	}
}

func isAutoEnabled(hasCreds bool, explicit *bool) bool {
	if !hasCreds {
		return false
	}
	if explicit != nil {
		return *explicit
	}
	return true
}

// HasServerScreenScraperCreds reports whether server-side developer credentials are configured.
func (c *Config) HasServerScreenScraperCreds() bool {
	return c.ScreenScraper.DevID != "" && c.ScreenScraper.DevPassword != ""
}

// IsHasheousEnabled reports whether the keyless Hasheous provider is enabled.
func (c *Config) IsHasheousEnabled() bool {
	return c.Hasheous.Enabled && c.Hasheous.BaseURL != ""
}

// HasIGDBCreds reports whether Twitch OAuth2 credentials for IGDB are configured.
func (c *Config) HasIGDBCreds() bool {
	return c.IGDB.ClientID != "" && c.IGDB.ClientSecret != ""
}

// IsIGDBEnabled reports whether the IGDB provider is enabled and has credentials configured.
func (c *Config) IsIGDBEnabled() bool {
	return isAutoEnabled(c.HasIGDBCreds(), c.IGDB.Enabled)
}

// HasSteamGridDBCreds reports whether a SteamGridDB API key is configured.
func (c *Config) HasSteamGridDBCreds() bool {
	return c.SteamGridDB.APIKey != ""
}

// IsSteamGridDBEnabled reports whether the SteamGridDB provider is enabled and has an API key configured.
func (c *Config) IsSteamGridDBEnabled() bool {
	return isAutoEnabled(c.HasSteamGridDBCreds(), c.SteamGridDB.Enabled)
}

// ProviderOrder returns a copy of the configured multi-provider resolution order.
func (c *Config) ProviderOrder() []string {
	if len(c.Providers.Order) == 0 {
		return slices.Clone(defaultProviderOrder)
	}
	return slices.Clone(c.Providers.Order)
}

// MediaPolicy returns the configured policy for a media category ("image", "video", "manual").
func (c *Config) MediaPolicy(category string) MediaPolicyConfig {
	if p, ok := c.Storage.MediaPolicies[category]; ok {
		return p
	}
	return defaultMediaPolicies["image"]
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
