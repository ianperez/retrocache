# RetroCache

A lightweight, self-hosted retro game metadata caching proxy and multi-source aggregator written in Go.

- **License**: `AGPL-3.0-or-later` (see [LICENSE](./LICENSE))
- **Status**: ScreenScraper API v2 reverse proxy (13 `/api2/*.php` endpoints + `/medias/*`), optional transparent HTTPS MITM proxy (Mode 1 `CONNECT` & Mode 2 DNS-override TLS), multi-provider `/v1/*` aggregator (**ScreenScraper**, **Hasheous**, **IGDB v4**, **SteamGridDB v2**), extensionless SHA-256 CAS media store with LRU eviction, SQLite WAL + FTS5 canonical index, open-dataset/ES-DE/Skyscraper pre-warmers, safe-by-default `.tar.zst` snapshots, and minimal distroless Docker packaging.

> [!NOTE]
> **AI-Assisted Development**: This project was developed with substantial assistance from AI coding tools under human direction. All architecture decisions, security invariants, and features were reviewed, covered by automated tests (`go test -race ./...`), and verified against live providers and real ROM datasets; however, as with any self-hosted network service, please review the configuration and security defaults (such as keeping `mitm.enabled: false` unless needed) before deploying.

## Key Features

- **ScreenScraper API v2 Reverse Proxy & Opt-In MITM**: Cache ScreenScraper metadata and artwork across all LAN devices; optionally intercept unmodified scrapers (ES-DE, Skyscraper, Skraper, Batocera, RetroBat) via explicit `CONNECT` proxy (`:8888`) or DNS-override TLS (`:8443`) with allowlist-only leaf certificates and loop protection.
- **Multi-Provider `/v1/*` Aggregator**: Automatically falls through **ScreenScraper → Hasheous (keyless hash-to-ID bridge) → IGDB v4 → SteamGridDB v2** with `ETag` caching, batch lookup, and FTS5 search.
- **Deduplicated MediaCAS & SQLite WAL**: Pure-Go `CGO_ENABLED=0` static binary with extensionless SHA-256 media deduplication, per-category (`image`/`video`/`manual`) LRU caps, and classic-game immutability + Stale-While-Revalidate.
- **Embedded Web Dashboard (`/`)**: Offline-first status, provider/quota monitor, FTS5 catalog browser with cached media previews, MITM Root CA download, and optional `sessionStorage`-unlocked Admin controls.
- **Zero-Quota Pre-Warming & Portable Snapshots**: Pre-populate from LaunchBox, No-Intro/Redump/Libretro (`.dat`/`.zip`/`.rdb`), and existing ES-DE/Skyscraper caches, or move libraries via `.tar.zst` snapshots (restricted third-party API entries stripped by default).

## Quick Start (Docker Compose)

```bash
# 1. Optional: copy example env file and add any provider keys you want to enable
cp .env.example .env

# 2. Pull and start the official multi-arch distroless container (UID 65532, read-only rootfs, native HEALTHCHECK)
docker compose up -d

# 3. Open the embedded Web Dashboard or verify health/stats via curl
#    http://localhost:8080/
curl -s http://localhost:8080/v1/health
curl -s http://localhost:8080/v1/stats

# 4. Run CLI maintenance commands inside the container
docker compose exec retrocache /retrocache stats
docker compose exec retrocache /retrocache prewarm --missing-db --provider hasheous
```

For host bind mounts, pre-built static binaries ([GitHub Releases](https://github.com/ianperez/retrocache/releases)), local source builds (`CGO_ENABLED=0`), `systemd`, and Caddy/Nginx/Traefik reverse proxies, see the [Installation & Deployment Guide](./docs/installation.md).

## Documentation

| Guide | Contents |
|---|---|
| [Installation & Deployment](./docs/installation.md) | Docker Compose (volumes, permissions, `/tmp` sizing), native binary & `systemd`, Caddy/Nginx/Traefik reverse proxies, safe WAL backups, troubleshooting |
| [Configuration, Providers & CLI](./docs/configuration.md) | Full `config.yaml` & `RETROCACHE_*` reference, env-over-YAML precedence rules, provider capability matrix, API key setup, complete CLI reference |
| [Clients & MITM Proxy](./docs/clients-and-mitm.md) | Onboarding unmodified scrapers, Root CA installation (Linux/SteamOS/Flatpak/Batocera/Windows/macOS/Android), Mode 1 (`CONNECT`) & Mode 2 (DNS-TLS), troubleshooting |
| [Pre-Warming & Snapshots](./docs/prewarming-and-snapshots.md) | LaunchBox, Libretro/No-Intro/Redump (`.dat`/`.zip`/`.rdb`), ES-DE/Skyscraper ingestion, `PriorityLow` trickle pre-warming, `.tar.zst` snapshots & licensing |
| [API Reference](./docs/api.md) | Unified `/v1/*` REST API (lookup, batch, FTS5 search, media aliases, `ETag`/CORS/admin auth) and ScreenScraper `/api2/*` proxy behavior |
| [Architecture & Security](./docs/architecture.md) | System diagrams, SQLite WAL+FTS5 schema & merge ranks, MediaCAS layout, `PrioritySemaphore` & `QuotaGuard`, MITM security invariants, graceful shutdown, package map |

## Development & Tests

```bash
go test -race -count=1 ./...
go vet ./...
CGO_ENABLED=0 go build -o ./retrocache ./cmd/retrocache
```
