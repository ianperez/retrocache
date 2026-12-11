# RetroCache

A lightweight, self-hosted retro game metadata caching proxy and multi-source aggregator written in Go.

- **License**: `AGPL-3.0-or-later` (see [LICENSE](./LICENSE))
- **Status**: Milestone 1 (Phases 1–2) implemented — ScreenScraper API v2 reverse proxy, extensionless CAS media cache with LRU eviction, SQLite WAL + FTS5 canonical index, and unified `/v1/*` REST API.

## Quick Start

```bash
# Build static binary (no CGO required)
CGO_ENABLED=0 go build -o ./retrocache ./cmd/retrocache

# Copy and edit config (or set RETROCACHE_* environment variables)
cp config.example.yaml config.yaml

# Run server
./retrocache serve --config config.yaml
```

### Key Environment Overrides
- `RETROCACHE_LISTEN_ADDR` (default `:8080`)
- `RETROCACHE_PUBLIC_BASE_URL` (optional explicit base URL for rewritten media links)
- `RETROCACHE_DB_PATH` (default `./data/retrocache.db`)
- `RETROCACHE_MEDIA_DIR` (default `./media`)
- `RETROCACHE_API_KEY` (required to enable `/v1/admin/*` endpoints)
- `RETROCACHE_SCREENSCRAPER_DEVID`, `RETROCACHE_SCREENSCRAPER_DEVPASSWORD`, `RETROCACHE_SCREENSCRAPER_SOFTNAME`
- `RETROCACHE_SCREENSCRAPER_SSID`, `RETROCACHE_SCREENSCRAPER_SSPASSWORD`

## Endpoints (Milestone 1)

### ScreenScraper API v2 Proxy
- `GET /api2/jeuInfos.php`
- `GET /api2/mediaJeu.php`, `/api2/mediaVideoJeu.php`, `/api2/mediasJeu.php`, `/api2/mediaSysteme.php`, `/api2/mediaVideoSysteme.php`
- `GET /api2/jeuRecherche.php`
- `GET /api2/ssuserInfos.php`
- `GET /api2/systemesListe.php`, `genresListe.php`, `regionsListe.php`, `languesListe.php`, `mediasJeuListe.php`
- `GET /medias/{path...}`

### Unified REST API (`/v1/*`)
- `GET /v1/health`
- `GET /v1/stats`
- `GET /v1/systems`
- `GET /v1/games/lookup` (`crc32`, `md5`, `sha1`, `system`, `filename`, `size`, `fetch`, `refresh`)
- `POST /v1/games/lookup/batch` (up to 200 items, `fetch=false` default)
- `GET /v1/games/search?q=...&system=...&limit=25&offset=0`
- `GET /v1/games/{id}`
- `GET /v1/games/{id}/media/{type}` (supports both ScreenScraper slugs like `box-2D` and ES-DE folder aliases like `covers`, `screenshots`, `marquees`, `miximages`, `manuals`, `videos`)
- `POST /v1/admin/sweep` (requires `X-API-Key` or `Authorization: Bearer`)

## Development & Tests

```bash
go test -race -v ./...
go vet ./...
CGO_ENABLED=0 go build -o ./retrocache ./cmd/retrocache
```
