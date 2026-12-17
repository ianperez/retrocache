# Configuration, Providers & CLI Reference

RetroCache can be configured via a YAML file, `RETROCACHE_*` environment variables, or both. See [config.example.yaml](../config.example.yaml) and [.env.example](../.env.example) for ready-to-edit templates.

- [Precedence & Loading Rules](#precedence--loading-rules)
- [Configuration Reference](#configuration-reference)
  - [`server`](#server)
  - [`storage`](#storage)
  - [`providers`](#providers)
  - [`screenscraper`](#screenscraper)
  - [`hasheous`](#hasheous)
  - [`igdb`](#igdb)
  - [`steamgriddb`](#steamgriddb)
  - [`freshness`](#freshness)
  - [`mitm`](#mitm)
- [Provider Capability Matrix](#provider-capability-matrix)
- [Obtaining Provider API Credentials](#obtaining-provider-api-credentials)
- [CLI Reference](#cli-reference)

---

## Precedence & Loading Rules

Configuration is loaded in three layers (later layers win):

1. **Built-in defaults** (`config.Default()`).
2. **YAML file** specified by `--config` / `-c`, or fallback env var `RETROCACHE_CONFIG`.
3. **`RETROCACHE_*` environment variables**.

> [!WARNING]
> **Blank `.env` keys overwrite `config.yaml` for secrets and MITM addresses!**
> RetroCache applies string env vars in two distinct ways (`internal/config/config.go`):
> - **Empty-overwriting (`setStr`)** — If the variable exists in the environment (even with an empty value like `RETROCACHE_SCREENSCRAPER_DEVID=`), it **replaces** the YAML value with `""`:
>   `RETROCACHE_PUBLIC_BASE_URL`, `RETROCACHE_API_KEY`, `RETROCACHE_SCREENSCRAPER_DEVID`, `RETROCACHE_SCREENSCRAPER_DEVPASSWORD`, `RETROCACHE_SCREENSCRAPER_SSID`, `RETROCACHE_SCREENSCRAPER_SSPASSWORD`, `RETROCACHE_IGDB_CLIENT_ID`, `RETROCACHE_IGDB_CLIENT_SECRET`, `RETROCACHE_STEAMGRIDDB_API_KEY`, `RETROCACHE_MITM_CONNECT_LISTEN_ADDR`, `RETROCACHE_MITM_DNS_TLS_LISTEN_ADDR`, `RETROCACHE_MITM_UPSTREAM_DNS`.
> - **Non-empty-only (`setNonEmptyStr` / `setBool` / `setBoolPtr` / `setInt` / `setCSV`)** — Blank values are ignored so defaults or YAML values remain intact.
>
> Because [.env.example](../.env.example) leaves provider credential keys uncommented and empty, **comment out or delete unused keys in `.env`** if you store credentials in `config.yaml`.

> [!NOTE]
> **Docker & Docker Compose env overrides**:
> - [Dockerfile](../Dockerfile) bakes in 4 `ENV` defaults: `RETROCACHE_LISTEN_ADDR=":8080"`, `RETROCACHE_DB_PATH="/data/retrocache.db"`, `RETROCACHE_MEDIA_DIR="/media"`, and `RETROCACHE_MITM_CA_DIR="/data/ca"`. Because env vars override YAML, these take precedence over matching keys in a mounted `config.yaml`.
> - [docker-compose.yml](../docker-compose.yml) sets those 4 plus `RETROCACHE_LOG_FORMAT: "json"` under `environment:`, which also takes precedence over `.env` (`env_file:`).

---

## Configuration Reference

Keys marked **YAML-only** have no corresponding `RETROCACHE_*` environment variable.

### `server`

| YAML Key | Env Var | Default | Description |
|---|---|---|---|
| `server.listen_addr` | `RETROCACHE_LISTEN_ADDR` | `":8080"` | Main HTTP listen address for `/api2/*`, `/medias/*`, and `/v1/*`. |
| `server.public_base_url` | `RETROCACHE_PUBLIC_BASE_URL` *(setStr)* | `""` | Explicit external base URL for rewritten ScreenScraper media links (e.g. `https://retrocache.example.com`). When empty, derived from request `Host`/TLS (and `X-Forwarded-*` for `trusted_proxies`). |
| `server.trusted_proxies` | *(YAML-only)* | `[]` | List of proxy IPs/CIDRs allowed to supply `X-Forwarded-Proto` / `X-Forwarded-Host`. |
| `server.cors_allowed_origins` | *(YAML-only)* | `[]` | Allowed browser CORS origins (`*` or exact origin strings). |
| `server.api_key` | `RETROCACHE_API_KEY` *(setStr)* | `""` | Admin API key. Gates **all** `/v1/admin/*` endpoints (including read-only `GET /v1/admin/status` and `GET /v1/admin/prewarm`). When empty, all `/v1/admin/*` routes return `403`. |
| `server.ui_enabled` | `RETROCACHE_UI_ENABLED` | `true` | Serve the embedded Web Dashboard at `/` and `/assets/*` (set `false` to return `404` for API-only deployments). |
| `server.refresh_cooldown` | *(YAML-only)* | `"5m"` | Per-item cooldown throttling `?refresh=true` / `Cache-Control: no-cache` upstream re-fetches. |
| `server.log_format` | `RETROCACHE_LOG_FORMAT` | `"text"` | Log encoding: `"text"` or `"json"`. |
| `server.log_level` | `RETROCACHE_LOG_LEVEL` | `"info"` | Log verbosity: `"debug"`, `"info"`, `"warn"`, or `"error"`. |

### `storage`

| YAML Key | Env Var | Default | Description |
|---|---|---|---|
| `storage.db_path` | `RETROCACHE_DB_PATH` | `"./data/retrocache.db"` | Path to SQLite WAL database (`/data/retrocache.db` in Docker). |
| `storage.media_dir` | `RETROCACHE_MEDIA_DIR` | `"./media"` | Root directory for extensionless SHA-256 MediaCAS (`/media` in Docker). |
| `storage.hit_flush_interval` | *(YAML-only)* | `"5s"` | Interval for flushing batched cache hit counters / `last_accessed_at` updates to SQLite. |
| `storage.cleanup_interval` | *(YAML-only)* | `"15m"` | Periodic expired-row purge and LRU media eviction interval. |
| `storage.media_policies.<cat>.enabled` | *(YAML-only)* | `true` | Enable caching for category (`image`, `video`, `manual`). When `false`, media streams through with `X-RetroCache: BYPASS`. |
| `storage.media_policies.<cat>.max_bytes` | *(YAML-only)* | `image`: `50 GiB`, `video`: `100 GiB`, `manual`: `20 GiB` | Per-category LRU disk budget in bytes. |
| `storage.media_policies.<cat>.max_file_bytes` | *(YAML-only)* | `image`: `25 MiB`, `video`: `256 MiB`, `manual`: `100 MiB` | Maximum single file size cached; larger files stream through with `X-RetroCache: BYPASS`. |
| `storage.media_policies.<cat>.eviction` | *(YAML-only)* | `"lru"` | Eviction policy (`"lru"`). |

### `providers`

| YAML Key | Env Var | Default | Description |
|---|---|---|---|
| `providers.order` | `RETROCACHE_PROVIDERS_ORDER` *(CSV)* | `["screenscraper", "hasheous", "igdb", "steamgriddb"]` | Resolution order for `/v1/games/lookup?fetch=true` and `/v1/games/{id}/media/{type}` misses. |

### `screenscraper`

| YAML Key | Env Var | Default | Description |
|---|---|---|---|
| `screenscraper.base_url` | `RETROCACHE_SCREENSCRAPER_BASE_URL` | `"https://api.screenscraper.fr/api2"` | Upstream ScreenScraper API v2 base URL. |
| `screenscraper.media_base_url` | *(YAML-only)* | `"https://neoclone.screenscraper.fr"` | Upstream base URL for static `/medias/*` fetches. |
| `screenscraper.devid` | `RETROCACHE_SCREENSCRAPER_DEVID` *(setStr)* | `""` | ScreenScraper developer ID. |
| `screenscraper.devpassword` | `RETROCACHE_SCREENSCRAPER_DEVPASSWORD` *(setStr)* | `""` | ScreenScraper developer password. |
| `screenscraper.softname` | `RETROCACHE_SCREENSCRAPER_SOFTNAME` | `"retrocache"` | Client software name reported to ScreenScraper. |
| `screenscraper.ssid` | `RETROCACHE_SCREENSCRAPER_SSID` *(setStr)* | `""` | Optional ScreenScraper user account login (increases thread/daily quota). |
| `screenscraper.sspassword` | `RETROCACHE_SCREENSCRAPER_SSPASSWORD` *(setStr)* | `""` | Optional ScreenScraper user account password. |
| `screenscraper.credential_mode` | `RETROCACHE_SCREENSCRAPER_CREDENTIAL_MODE` | `"server_preferred"` | `"server_preferred"` uses server creds (falling back to client creds) and scrubs credentials from cached media URLs. `"client_passthrough"` forwards client creds on metadata requests, **and fails fast at startup unless server `devid` + `devpassword` are also configured** (needed to fetch scrubbed media URLs on cache miss). |
| `screenscraper.max_threads` | `RETROCACHE_SCREENSCRAPER_MAX_THREADS` | `2` | Maximum concurrent upstream requests to ScreenScraper (dynamically auto-adjusted from `ssuser.maxthreads`). |
| `screenscraper.max_rpm` | `RETROCACHE_SCREENSCRAPER_MAX_RPM` | `60` | Upstream request rate limit (requests per minute). |
| `screenscraper.daily_quota_reserve_pct` | *(YAML-only)* | `20` | Percentage of daily quota reserved for live `PriorityHigh` scraping (background `PriorityLow` trickle pre-warming pauses when remaining quota drops below this reserve). |
| `screenscraper.advertise_max_threads` | `RETROCACHE_SCREENSCRAPER_ADVERTISE_MAX_THREADS` | `8` | Thread count advertised to LAN scrapers in `ssuserInfos.php` so clients query local cache in parallel while RetroCache caps real upstream misses to `max_threads`. |
| `screenscraper.preferred_regions` | *(YAML-only)* | `["us", "wor", "eu", "ss", "jp"]` | Region priority order for canonical metadata & media selection. |
| `screenscraper.preferred_languages` | *(YAML-only)* | `["en"]` | Language priority order for descriptions and genres. |
| `screenscraper.negative_cache_rom_ttl` | *(YAML-only)* | `"24h"` | TTL for caching `404` ROM-not-found responses. |
| `screenscraper.negative_cache_media_ttl` | *(YAML-only)* | `"168h"` | TTL for caching missing media responses. |
| `screenscraper.list_cache_ttl` | *(YAML-only)* | `"720h"` | TTL for static list endpoints (`systemesListe`, `genresListe`, etc.). |
| `screenscraper.search_cache_ttl` | *(YAML-only)* | `"720h"` | TTL for `jeuRecherche.php` results. |
| `screenscraper.user_info_cache_ttl` | *(YAML-only)* | `"5m"` | TTL for `ssuserInfos.php` responses. |
| `screenscraper.synthesize_mode` | `RETROCACHE_SCREENSCRAPER_SYNTHESIZE_MODE` | `"prefer_prewarm"` | When to synthesize `/api2/jeuInfos.php` directly from canonical DB: `"prefer_prewarm"`, `"on_quota_exceeded"`, or `"never"`. |
| `screenscraper.prefer_prewarm_require_media` | `RETROCACHE_SCREENSCRAPER_PREFER_PREWARM_REQUIRE_MEDIA` | `true` | Under `"prefer_prewarm"`, require at least one cached media asset before short-circuiting online ScreenScraper lookups (so barebones DAT-only games still fetch artwork when online). |

### `hasheous`

| YAML Key | Env Var | Default | Description |
|---|---|---|---|
| `hasheous.enabled` | `RETROCACHE_HASHEOUS_ENABLED` | `true` | Enable keyless Hasheous hash-to-ID resolver. |
| `hasheous.base_url` | `RETROCACHE_HASHEOUS_BASE_URL` | `"https://hasheous.org"` | Hasheous API base URL (override for self-hosted instances). |
| `hasheous.max_threads` | `RETROCACHE_HASHEOUS_MAX_THREADS` | `2` | Maximum concurrent Hasheous requests. |
| `hasheous.max_rpm` | `RETROCACHE_HASHEOUS_MAX_RPM` | `60` | Hasheous rate limit (requests per minute). |
| `hasheous.negative_cache_ttl` | *(YAML-only)* | `"24h"` | TTL for negative lookup caching. |

### `igdb`

| YAML Key | Env Var | Default | Description |
|---|---|---|---|
| `igdb.enabled` | `RETROCACHE_IGDB_ENABLED` | `nil` *(auto)* | Auto-enables when both `client_id` and `client_secret` are set; set `false` to explicitly disable. |
| `igdb.base_url` | `RETROCACHE_IGDB_BASE_URL` | `"https://api.igdb.com/v4"` | IGDB v4 API base URL. |
| `igdb.auth_url` | `RETROCACHE_IGDB_AUTH_URL` | `"https://id.twitch.tv/oauth2/token"` | Twitch OAuth2 token endpoint. |
| `igdb.image_base_url` | `RETROCACHE_IGDB_IMAGE_BASE_URL` | `"https://images.igdb.com/igdb/image/upload"` | IGDB image CDN base URL. |
| `igdb.client_id` | `RETROCACHE_IGDB_CLIENT_ID` *(setStr)* | `""` | Twitch application Client ID. |
| `igdb.client_secret` | `RETROCACHE_IGDB_CLIENT_SECRET` *(setStr)* | `""` | Twitch application Client Secret. |
| `igdb.max_threads` | `RETROCACHE_IGDB_MAX_THREADS` | `2` | Maximum concurrent IGDB requests (clamped `<= 2` so scheduler burst never exceeds IGDB's 4 req/s cap). |
| `igdb.max_rpm` | `RETROCACHE_IGDB_MAX_RPM` | `180` | IGDB rate limit (3 req/s sustained). |
| `igdb.negative_cache_ttl` | *(YAML-only)* | `"24h"` | TTL for negative lookup caching. |

### `steamgriddb`

| YAML Key | Env Var | Default | Description |
|---|---|---|---|
| `steamgriddb.enabled` | `RETROCACHE_STEAMGRIDDB_ENABLED` | `nil` *(auto)* | Auto-enables when `api_key` is set; set `false` to explicitly disable. |
| `steamgriddb.base_url` | `RETROCACHE_STEAMGRIDDB_BASE_URL` | `"https://www.steamgriddb.com/api/v2"` | SteamGridDB v2 API base URL. |
| `steamgriddb.api_key` | `RETROCACHE_STEAMGRIDDB_API_KEY` *(setStr)* | `""` | SteamGridDB Bearer API key. |
| `steamgriddb.max_threads` | `RETROCACHE_STEAMGRIDDB_MAX_THREADS` | `2` | Maximum concurrent SteamGridDB requests. |
| `steamgriddb.max_rpm` | `RETROCACHE_STEAMGRIDDB_MAX_RPM` | `60` | SteamGridDB rate limit (requests per minute). |
| `steamgriddb.allow_nsfw` | `RETROCACHE_STEAMGRIDDB_ALLOW_NSFW` | `false` | Allow NSFW artwork (`nsfw=any` when `true`, `nsfw=false` when `false`). |
| `steamgriddb.allow_humor` | `RETROCACHE_STEAMGRIDDB_ALLOW_HUMOR` | `false` | Allow humor/meme artwork (`humor=any` when `true`, `humor=false` when `false`). |
| `steamgriddb.negative_cache_ttl` | *(YAML-only)* | `"24h"` | TTL for negative lookup caching. |

### `freshness`

> [!NOTE]
> The two freshness environment variables intentionally omit `_FRESHNESS_`: `RETROCACHE_IMMUTABLE_CUTOFF_YEAR` and `RETROCACHE_STALE_WHILE_REVALIDATE`.

| YAML Key | Env Var | Default | Description |
|---|---|---|---|
| `freshness.immutable_cutoff_year` | `RETROCACHE_IMMUTABLE_CUTOFF_YEAR` | `2015` | Games released on or before this year (and not on `mutable_systems`) are treated as permanently fresh once cached. |
| `freshness.mutable_systems` | *(YAML-only)* | `["switch", "ps4", "ps5", "xboxone", "xboxseries", "pc", "windows"]` | Systems whose titles always expire after `recent_title_ttl`. |
| `freshness.recent_title_ttl` | *(YAML-only)* | `"720h"` | Freshness TTL for recent or mutable-system titles. |
| `freshness.stale_while_revalidate` | `RETROCACHE_STALE_WHILE_REVALIDATE` | `true` | Serve stale cached entries immediately while refreshing asynchronously in the background. |

### `mitm`

| YAML Key | Env Var | Default | Description |
|---|---|---|---|
| `mitm.enabled` | `RETROCACHE_MITM_ENABLED` | `false` | Opt-in toggle for transparent HTTPS MITM interception. When `false`, no CA files are generated, no MITM ports open, and `GET /v1/ca.crt` returns `404`. |
| `mitm.connect_listen_addr` | `RETROCACHE_MITM_CONNECT_LISTEN_ADDR` *(setStr)* | `":8888"` | Mode 1 explicit HTTP `CONNECT` proxy listen address. Set to `""`, `"off"`, `"disabled"`, or `"none"` to disable Mode 1. |
| `mitm.dns_tls_listen_addr` | `RETROCACHE_MITM_DNS_TLS_LISTEN_ADDR` *(setStr)* | `":8443"` | Mode 2 DNS-override direct TLS listen address. Set to `""`, `"off"`, `"disabled"`, or `"none"` to disable Mode 2. |
| `mitm.ca_dir` | `RETROCACHE_MITM_CA_DIR` | `"./data/ca"` | Directory storing `retrocache-ca.crt` (`0644`) and `retrocache-ca.key` (`0600`). Baked to `/data/ca` in Docker. |
| `mitm.intercept_domains` | `RETROCACHE_MITM_INTERCEPT_DOMAINS` *(CSV)* | `api.screenscraper.fr`, `www.screenscraper.fr`, `neoclone.screenscraper.fr`, `media.screenscraper.fr`, `medias.screenscraper.fr`, `screenscraper.fr` | Strict exact-hostname allowlist for leaf cert minting and interception (no wildcards, IPs, ports, or schemes). |
| `mitm.allow_passthrough` | `RETROCACHE_MITM_ALLOW_PASSTHROUGH` | `false` | When `false`, non-allowlisted hosts on Mode 1 return `403 Forbidden`. When `true`, allows raw SSRF-hardened TCP passthrough on port `443` only. |
| `mitm.upstream_dns` | `RETROCACHE_MITM_UPSTREAM_DNS` *(setStr)* | `""` | Custom upstream DNS resolver (e.g. `1.1.1.1:53` or `[2606:4700:4700::1111]:53`). Strongly recommended with Mode 2 to bypass LAN DNS overrides and avoid loops. Validated whenever non-empty (even if `mitm.enabled` is `false`). |

---

## Provider Capability Matrix

| Provider | Auth Required | Lookup Keys | Metadata Provided | Supported Media Types | `prewarm --provider` | Restricted in Snapshots? |
|---|---|---|---|---|---|---|
| **ScreenScraper** | Dev creds (+ optional user account) | SHA-1, MD5, CRC32, filename, `screenscraper_id` | Full retro metadata (rank `100`) | All ScreenScraper types (covers, 3D boxes, screenshots, marquees, miximages, fanart, manuals, videos) | Yes | Yes (stripped by default) |
| **Hasheous** | None (keyless) | SHA-1, MD5, CRC32 | Cross-provider ID bridge (`igdb_id`, `steamgriddb_id`, `screenscraper_id`, `launchbox_id`), DAT-verified hashes/filenames, title, release year, publisher, system, fallback description (rank `45`) | None | Yes | No (preserved) |
| **IGDB v4** | Twitch OAuth2 (`client_id` + `client_secret`) | `igdb_id`, or exact title + platform | Authoritative title, synopsis, release date, developer, publisher, genres, rating (rank `90`) | `box-2D` (`covers`), `ss` (`screenshots`), `fanart` | Yes | Yes (stripped by default) |
| **SteamGridDB v2** | Bearer `api_key` | `steamgriddb_id`, or exact title lookup | `steamgriddb_id` link (rank `60`) | `box-2D` (`covers`/`grids`), `fanart` (`heroes`), `wheel` (`marquees`/`logos`), `icon` (`icons`) | No (fetched on demand via `/v1/games/{id}/media/{type}`) | Yes (stripped by default) |

---

## Obtaining Provider API Credentials

- **ScreenScraper.fr**: Create an account at [screenscraper.fr](https://www.screenscraper.fr/) and request developer credentials (`devid` / `devpassword`) via their developer forum. Optional supporter/user credentials (`ssid` / `sspassword`) raise your daily request cap and thread count.
- **Hasheous**: Enabled by default with zero registration. To point at a self-hosted Hasheous instance, set `RETROCACHE_HASHEOUS_BASE_URL`.
- **IGDB v4 (Twitch OAuth2)**: Enable 2FA on a Twitch account, open the [Twitch Developer Console](https://dev.twitch.tv/console), register a **Confidential** application (any localhost redirect URL is fine), generate a Client Secret, and set `RETROCACHE_IGDB_CLIENT_ID` and `RETROCACHE_IGDB_CLIENT_SECRET`.
- **SteamGridDB v2**: Sign in at [steamgriddb.com/profile/preferences/api](https://www.steamgriddb.com/profile/preferences/api), generate an API key, and set `RETROCACHE_STEAMGRIDDB_API_KEY`.

---

## CLI Reference

Every command accepts the global persistent flag `-c` / `--config <path>` (or `RETROCACHE_CONFIG`).

| Command | Purpose | Details |
|---|---|---|
| `retrocache serve` | Start the HTTP server (and optional MITM listeners) | [Installation](./installation.md) |
| `retrocache stats` | Print local SQLite and MediaCAS statistics as JSON | — |
| `retrocache import libretro` | Import ClrMamePro `.dat`, Logiqx XML `.dat`, `.zip` DAT archives, or RetroArch `.rdb` files | [Pre-Warming & Snapshots](./prewarming-and-snapshots.md#2-libretro--no-intro--redump-dats--rdbs) |
| `retrocache import launchbox` | Import LaunchBox `Metadata.zip` / `Metadata.xml` (local or `--download`) | [Pre-Warming & Snapshots](./prewarming-and-snapshots.md#1-launchbox-public-metadata) |
| `retrocache import esde` | Harvest local media and ROM hashes (plus opt-in `--import-metadata`) from ES-DE or Skyscraper caches | [Pre-Warming & Snapshots](./prewarming-and-snapshots.md#3-existing-es-de--skyscraper-libraries) |
| `retrocache snapshot export` | Export a portable `.tar.zst` cache snapshot (strips restricted providers by default) | [Pre-Warming & Snapshots](./prewarming-and-snapshots.md#portable-tarzst-snapshots) |
| `retrocache snapshot import` | Import and merge a `.tar.zst` snapshot into local SQLite + MediaCAS | [Pre-Warming & Snapshots](./prewarming-and-snapshots.md#portable-tarzst-snapshots) |
| `retrocache prewarm` | Run quota-aware `PriorityLow` trickle enrichment (`screenscraper`, `hasheous`, `igdb`) | [Pre-Warming & Snapshots](./prewarming-and-snapshots.md#4-quota-aware-trickle-pre-warmer) |
| `retrocache ca init` | Initialize (or load existing) MITM Root CA in `mitm.ca_dir` *(config-only, never touches SQLite)* | [Clients & MITM Proxy](./clients-and-mitm.md#root-ca-management--client-trust) |
| `retrocache ca info` | Print Root CA subject, SHA-256 fingerprint, validity, and paths *(read-only, config-only)* | [Clients & MITM Proxy](./clients-and-mitm.md#root-ca-management--client-trust) |
| `retrocache ca export [-o path]` | Export public Root CA PEM to `stdout` or file *(read-only, config-only)* | [Clients & MITM Proxy](./clients-and-mitm.md#root-ca-management--client-trust) |
| `retrocache healthcheck` | Probe running `/v1/health` endpoint (used by Docker `HEALTHCHECK`) | [Installation](./installation.md#hardened-container-runtime--tmp-sizing) |
| `retrocache version` | Print RetroCache version | — |
