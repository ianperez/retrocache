# RetroCache

A lightweight, self-hosted retro game metadata caching proxy and multi-source aggregator written in Go.

- **License**: `AGPL-3.0-or-later` (see [LICENSE](./LICENSE))
- **Status**: ScreenScraper API v2 reverse proxy, multi-provider `/v1/*` aggregator (**ScreenScraper**, **Hasheous**, **IGDB v4**, **SteamGridDB v2**), extensionless SHA-256 CAS media store with LRU eviction, SQLite WAL + FTS5 canonical index, open-dataset/ES-DE/Skyscraper pre-warmers, safe-by-default `.tar.zst` snapshots, and hardened distroless Docker packaging.

## Quick Start (Docker Compose)

```bash
# 1. Copy example env file and add any provider keys you want to enable
cp .env.example .env

# 2. Build and start the distroless container (non-root UID 65532, read-only rootfs, native HEALTHCHECK)
docker compose up -d --build

# 3. Verify health & provider status
curl -s http://localhost:8080/v1/health
curl -s http://localhost:8080/v1/stats

# 4. Run CLI maintenance commands inside the container
docker compose exec retrocache /retrocache stats
docker compose exec retrocache /retrocache prewarm --missing-db --provider hasheous
```

> **Note on bind mounts & custom `config.yaml`**: `docker-compose.yml` uses named volumes by default so permissions work out of the box with distroless `nonroot` (`UID/GID 65532`). If switching to host bind mounts, run `mkdir -p ./data ./media && sudo chown -R 65532:65532 ./data ./media` (and keep any mounted `config.yaml` readable by UID `65532`, e.g. `chmod 0644`, while keeping secrets in `.env`).

## Quick Start (Native Go Binary)

```bash
# Build static binary (no CGO required)
CGO_ENABLED=0 go build -o ./retrocache ./cmd/retrocache

# Copy and edit config (or set RETROCACHE_* environment variables)
cp config.example.yaml config.yaml

# Run server
./retrocache serve --config config.yaml
```

### Key Environment Overrides
- `RETROCACHE_CONFIG` (optional config file path fallback when `--config` is omitted)
- `RETROCACHE_LISTEN_ADDR` (default `:8080`)
- `RETROCACHE_PUBLIC_BASE_URL` (optional explicit base URL for rewritten media links)
- `RETROCACHE_DB_PATH` (default `./data/retrocache.db`)
- `RETROCACHE_MEDIA_DIR` (default `./media`)
- `RETROCACHE_API_KEY` (required to enable `/v1/admin/*` endpoints)
- `RETROCACHE_PROVIDERS_ORDER` (default `screenscraper,hasheous,igdb,steamgriddb`)
- **ScreenScraper**: `RETROCACHE_SCREENSCRAPER_DEVID`, `RETROCACHE_SCREENSCRAPER_DEVPASSWORD`, `RETROCACHE_SCREENSCRAPER_SOFTNAME`, `RETROCACHE_SCREENSCRAPER_SSID`, `RETROCACHE_SCREENSCRAPER_SSPASSWORD`
- **Hasheous** (keyless, enabled by default): `RETROCACHE_HASHEOUS_ENABLED`, `RETROCACHE_HASHEOUS_BASE_URL`
- **IGDB v4** (auto-enables when set): `RETROCACHE_IGDB_CLIENT_ID`, `RETROCACHE_IGDB_CLIENT_SECRET`, `RETROCACHE_IGDB_ENABLED`
- **SteamGridDB v2** (auto-enables when set): `RETROCACHE_STEAMGRIDDB_API_KEY`, `RETROCACHE_STEAMGRIDDB_ENABLED`, `RETROCACHE_STEAMGRIDDB_ALLOW_NSFW`, `RETROCACHE_STEAMGRIDDB_ALLOW_HUMOR`

## Multi-Provider Resolution (`/v1/*`)

When a `/v1/games/lookup?fetch=true` request misses the local cache, RetroCache walks `providers.order`:
1. **ScreenScraper** (if configured & daily quota breaker closed) — exact ROM hash match + rich retro metadata/media.
2. **Hasheous** (free, keyless) — resolves ROM `CRC32`/`MD5`/`SHA1` against No-Intro/Redump/TOSEC/Libretro DATs and extracts exact `igdb_id`, `steamgriddb_id`, `screenscraper_id`, and `launchbox_id` cross-references.
3. **IGDB v4** (Twitch OAuth2) — fetches authoritative metadata (`summary`, `release_date`, `developer`, `publisher`, `genres`, `rating`) and artwork (`covers`, `screenshots`, `fanart`) using the exact `igdb_id` from Hasheous (or exact-title + platform fallback).
4. **SteamGridDB v2** — fetches high-resolution community artwork (`covers`/`grids`, `fanart`/`heroes`, `marquees`/`logos`, `icons`) into `MediaCAS`.

You can also target specific providers explicitly via `?fetch=true&providers=hasheous,igdb`.

## Endpoints

### ScreenScraper API v2 Proxy
- `GET /api2/jeuInfos.php`
- `GET /api2/mediaJeu.php`, `/api2/mediaVideoJeu.php`, `/api2/mediasJeu.php`, `/api2/mediaSysteme.php`, `/api2/mediaVideoSysteme.php`
- `GET /api2/jeuRecherche.php`
- `GET /api2/ssuserInfos.php`
- `GET /api2/systemesListe.php`, `genresListe.php`, `regionsListe.php`, `languesListe.php`, `mediasJeuListe.php`
- `GET /medias/{path...}`

### Unified REST API (`/v1/*`)
- `GET /v1/health`
- `GET /v1/stats` (storage metrics, ScreenScraper quota snapshot, per-provider status, prewarm status)
- `GET /v1/systems`
- `GET /v1/games/lookup` (`crc32`, `md5`, `sha1`, `system`, `filename`, `size`, `screenscraper_id`, `igdb_id`, `steamgriddb_id`, `fetch`, `refresh`, `providers`)
- `POST /v1/games/lookup/batch` (up to 200 items, `fetch=false` default)
- `GET /v1/games/search?q=...&system=...&limit=25&offset=0`
- `GET /v1/games/{id}`
- `GET /v1/games/{id}/media/{type}` (supports ScreenScraper slugs like `box-2D` and ES-DE/SteamGridDB aliases like `covers`, `grids`, `screenshots`, `marquees`, `logos`, `fanart`, `heroes`, `icons`, `miximages`, `manuals`, `videos`)
- `POST /v1/admin/sweep` (requires `X-API-Key` or `Authorization: Bearer`)
- `POST /v1/admin/prewarm`, `GET /v1/admin/prewarm`, `DELETE /v1/admin/prewarm` (supports `provider`: `screenscraper`, `hasheous`, `igdb`)

## Pre-Warming & Portable Snapshots

```bash
# 1. Import Libretro/No-Intro/Redump .dat, .zip DAT archives, or RetroArch .rdb files
./retrocache import libretro --path /path/to/dats

# 2. Enrich with LaunchBox public Metadata.zip / Metadata.xml
./retrocache import launchbox --download
# or from a local file:
./retrocache import launchbox --file /path/to/Metadata.zip

# 3. Ingest an existing ES-DE (gamelist.xml + downloaded_media) or Skyscraper cache
./retrocache import esde --esde-dir /path/to/ES-DE --roms-dir /path/to/roms

# 4. Export/import portable .tar.zst snapshots
#    Default export strips restricted third-party API data (ScreenScraper, IGDB, SteamGridDB)
#    so only open/local sources (libretro, launchbox, esde, hasheous) remain.
./retrocache snapshot export -o seed.tar.zst
#    For personal multi-device backups only (NOT redistributable):
./retrocache snapshot export -o personal-backup.tar.zst --include-restricted
./retrocache snapshot import -i seed.tar.zst

# 5. Quota-aware PriorityLow background trickle pre-warmer
./retrocache prewarm --missing-db --provider hasheous
./retrocache prewarm --missing-db --provider screenscraper --media box-2D,ss,wheel
```

## Reverse Proxy Example (Caddy)

```caddyfile
retrocache.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

## Development & Tests

```bash
go test -race -count=1 ./...
go vet ./...
CGO_ENABLED=0 go build -o ./retrocache ./cmd/retrocache
```
