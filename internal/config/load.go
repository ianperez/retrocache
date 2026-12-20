package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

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

	if err := applyEnvOverrides(cfg); err != nil {
		return nil, err
	}
	normalize(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyEnvOverrides(cfg *Config) error {
	var firstErr error
	recordErr := func(err error) {
		if firstErr == nil && err != nil {
			firstErr = err
		}
	}
	setStr := func(env string, dst *string) {
		if v, ok := os.LookupEnv(env); ok {
			*dst = v
		}
	}
	setNonEmptyStr := func(env string, dst *string) {
		if v, ok := os.LookupEnv(env); ok && strings.TrimSpace(v) != "" {
			*dst = strings.TrimSpace(v)
		}
	}
	setInt := func(env string, dst *int) {
		if v, ok := os.LookupEnv(env); ok && strings.TrimSpace(v) != "" {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				recordErr(fmt.Errorf("invalid integer for %s=%q: %w", env, v, err))
				return
			}
			*dst = n
		}
	}
	setBool := func(env string, dst *bool) {
		if v, ok := os.LookupEnv(env); ok && strings.TrimSpace(v) != "" {
			b, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				recordErr(fmt.Errorf("invalid boolean for %s=%q: %w", env, v, err))
				return
			}
			*dst = b
		}
	}
	setBoolPtr := func(env string, dst **bool) {
		if v, ok := os.LookupEnv(env); ok && strings.TrimSpace(v) != "" {
			b, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				recordErr(fmt.Errorf("invalid boolean for %s=%q: %w", env, v, err))
				return
			}
			*dst = &b
		}
	}
	setCSV := func(env string, dst *[]string) {
		if v, ok := os.LookupEnv(env); ok && strings.TrimSpace(v) != "" {
			var parts []string
			for p := range strings.SplitSeq(v, ",") {
				if t := strings.ToLower(strings.TrimSpace(p)); t != "" {
					parts = append(parts, t)
				}
			}
			if len(parts) > 0 {
				*dst = parts
			}
		}
	}

	setNonEmptyStr("RETROCACHE_LISTEN_ADDR", &cfg.Server.ListenAddr)
	setStr("RETROCACHE_PUBLIC_BASE_URL", &cfg.Server.PublicBaseURL)
	setStr("RETROCACHE_API_KEY", &cfg.Server.APIKey)
	setBool("RETROCACHE_UI_ENABLED", &cfg.Server.UIEnabled)
	setNonEmptyStr("RETROCACHE_LOG_FORMAT", &cfg.Server.LogFormat)
	setNonEmptyStr("RETROCACHE_LOG_LEVEL", &cfg.Server.LogLevel)

	setNonEmptyStr("RETROCACHE_DB_PATH", &cfg.Storage.DBPath)
	setNonEmptyStr("RETROCACHE_MEDIA_DIR", &cfg.Storage.MediaDir)

	setCSV("RETROCACHE_PROVIDERS_ORDER", &cfg.Providers.Order)

	setNonEmptyStr("RETROCACHE_SCREENSCRAPER_BASE_URL", &cfg.ScreenScraper.BaseURL)
	setStr("RETROCACHE_SCREENSCRAPER_DEVID", &cfg.ScreenScraper.DevID)
	setStr("RETROCACHE_SCREENSCRAPER_DEVPASSWORD", &cfg.ScreenScraper.DevPassword)
	setNonEmptyStr("RETROCACHE_SCREENSCRAPER_SOFTNAME", &cfg.ScreenScraper.SoftName)
	setStr("RETROCACHE_SCREENSCRAPER_SSID", &cfg.ScreenScraper.SSID)
	setStr("RETROCACHE_SCREENSCRAPER_SSPASSWORD", &cfg.ScreenScraper.SSPassword)
	setNonEmptyStr("RETROCACHE_SCREENSCRAPER_CREDENTIAL_MODE", &cfg.ScreenScraper.CredentialMode)
	setInt("RETROCACHE_SCREENSCRAPER_MAX_THREADS", &cfg.ScreenScraper.MaxThreads)
	setInt("RETROCACHE_SCREENSCRAPER_MAX_RPM", &cfg.ScreenScraper.MaxRPM)
	setInt("RETROCACHE_SCREENSCRAPER_ADVERTISE_MAX_THREADS", &cfg.ScreenScraper.AdvertiseMaxThreads)
	setNonEmptyStr("RETROCACHE_SCREENSCRAPER_SYNTHESIZE_MODE", &cfg.ScreenScraper.SynthesizeMode)
	setBool("RETROCACHE_SCREENSCRAPER_PREFER_PREWARM_REQUIRE_MEDIA", &cfg.ScreenScraper.PreferPrewarmRequireMedia)

	setBool("RETROCACHE_HASHEOUS_ENABLED", &cfg.Hasheous.Enabled)
	setNonEmptyStr("RETROCACHE_HASHEOUS_BASE_URL", &cfg.Hasheous.BaseURL)
	setInt("RETROCACHE_HASHEOUS_MAX_THREADS", &cfg.Hasheous.MaxThreads)
	setInt("RETROCACHE_HASHEOUS_MAX_RPM", &cfg.Hasheous.MaxRPM)

	setBoolPtr("RETROCACHE_IGDB_ENABLED", &cfg.IGDB.Enabled)
	setNonEmptyStr("RETROCACHE_IGDB_BASE_URL", &cfg.IGDB.BaseURL)
	setNonEmptyStr("RETROCACHE_IGDB_AUTH_URL", &cfg.IGDB.AuthURL)
	setNonEmptyStr("RETROCACHE_IGDB_IMAGE_BASE_URL", &cfg.IGDB.ImageBaseURL)
	setStr("RETROCACHE_IGDB_CLIENT_ID", &cfg.IGDB.ClientID)
	setStr("RETROCACHE_IGDB_CLIENT_SECRET", &cfg.IGDB.ClientSecret)
	setInt("RETROCACHE_IGDB_MAX_THREADS", &cfg.IGDB.MaxThreads)
	setInt("RETROCACHE_IGDB_MAX_RPM", &cfg.IGDB.MaxRPM)

	setBoolPtr("RETROCACHE_STEAMGRIDDB_ENABLED", &cfg.SteamGridDB.Enabled)
	setNonEmptyStr("RETROCACHE_STEAMGRIDDB_BASE_URL", &cfg.SteamGridDB.BaseURL)
	setStr("RETROCACHE_STEAMGRIDDB_API_KEY", &cfg.SteamGridDB.APIKey)
	setInt("RETROCACHE_STEAMGRIDDB_MAX_THREADS", &cfg.SteamGridDB.MaxThreads)
	setInt("RETROCACHE_STEAMGRIDDB_MAX_RPM", &cfg.SteamGridDB.MaxRPM)
	setBool("RETROCACHE_STEAMGRIDDB_ALLOW_NSFW", &cfg.SteamGridDB.AllowNSFW)
	setBool("RETROCACHE_STEAMGRIDDB_ALLOW_HUMOR", &cfg.SteamGridDB.AllowHumor)

	setInt("RETROCACHE_IMMUTABLE_CUTOFF_YEAR", &cfg.Freshness.ImmutableCutoffYear)
	setBool("RETROCACHE_STALE_WHILE_REVALIDATE", &cfg.Freshness.StaleWhileRevalidate)

	setBool("RETROCACHE_MITM_ENABLED", &cfg.MITM.Enabled)
	setStr("RETROCACHE_MITM_CONNECT_LISTEN_ADDR", &cfg.MITM.ConnectListen)
	setStr("RETROCACHE_MITM_DNS_TLS_LISTEN_ADDR", &cfg.MITM.DNSTLSListen)
	setNonEmptyStr("RETROCACHE_MITM_CA_DIR", &cfg.MITM.CADir)
	setBool("RETROCACHE_MITM_ALLOW_PASSTHROUGH", &cfg.MITM.AllowPassthrough)
	setStr("RETROCACHE_MITM_UPSTREAM_DNS", &cfg.MITM.UpstreamDNS)
	setCSV("RETROCACHE_MITM_INTERCEPT_DOMAINS", &cfg.MITM.InterceptDomains)
	return firstErr
}
