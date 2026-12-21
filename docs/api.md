# API Reference

RetroCache exposes three HTTP surfaces on `server.listen_addr` (default `:8080`):
1. The **Embedded Web Dashboard (`/` & `/assets/*`)** for browsing cached games, monitoring quota/providers, and optional Admin controls (disable via `server.ui_enabled: false`).
2. The **Unified REST API (`/v1/*`)** for modern frontends (such as RetroShelf), scripts, and batch tools — also published as an OpenAPI 3.1 contract in [`docs/openapi.yaml`](openapi.yaml).
3. The **ScreenScraper API v2 Reverse Proxy (`/api2/*` & `/medias/*`)** for ScreenScraper-compatible clients.

- [Conventions, Headers & Auth](#conventions-headers--auth)
- [Unified REST API (`/v1/*`)](#unified-rest-api-v1)
  - [Health, Stats, Systems & CA](#health-stats-systems--ca)
  - [Browse Catalog (`GET /v1/games`)](#browse-catalog-get-v1games)
  - [Letter Scroll-Jump (`GET /v1/games/jump`)](#letter-scroll-jump-get-v1gamesjump)
  - [Game Lookup (`GET /v1/games/lookup`)](#game-lookup-get-v1gameslookup)
  - [Batch Lookup (`POST /v1/games/lookup/batch`)](#batch-lookup-post-v1gameslookupbatch)
  - [Full-Text Search (`GET /v1/games/search`)](#full-text-search-get-v1gamessearch)
  - [Game Detail & Media Streaming](#game-detail--media-streaming)
  - [Media Type Aliases](#media-type-aliases)
  - [Admin Endpoints (`/v1/admin/*`)](#admin-endpoints-v1admin)
- [ScreenScraper API v2 Proxy (`/api2/*` & `/medias/*`)](#screenscraper-api-v2-proxy-api2--medias)

---

## Conventions, Headers & Auth

### Error Envelope

JSON API errors use a consistent envelope:

```json
{
  "error": {
    "code": "quota_exceeded",
    "message": "screenscraper daily quota circuit breaker open",
    "retry_after_seconds": 3600
  }
}
```

> [!NOTE]
> On `GET /v1/games/{id}/media/{type}`, request-validation and unknown-game errors return the JSON envelope above, while downstream media-miss (`404`), quota (`503`), and upstream errors inside the media streaming handler return plain-text HTTP responses (`http.Error` / `http.NotFound`).

### Cache & Diagnostic Headers

| Header | Values | Meaning |
|---|---|---|
| `X-RetroCache` | `HIT` | Served directly from local SQLite / MediaCAS cache. |
| `X-RetroCache` | `HIT-ALIAS` | Matched via canonical ROM hash alias or cross-format JSON↔XML conversion. |
| `X-RetroCache` | `SYNTHETIC` | Synthesized on the fly from pre-warmed canonical metadata/media (`prefer_prewarm` or `on_quota_exceeded`). |
| `X-RetroCache` | `NEGATIVE-HIT` | Served from local negative cache (`404` ROM/media not found). |
| `X-RetroCache` | `MISS` | Fetched live from upstream provider(s) (or not found when `fetch=false`). |
| `X-RetroCache` | `BYPASS` | Media streamed directly from upstream without caching (category `enabled: false` or file > `max_file_bytes`). |
| `X-RetroCache-Refresh` | `COOLDOWN` | Emitted on `/api2/jeuInfos.php` when a `?refresh=true` request fell within `server.refresh_cooldown`. *(On `/v1/games/lookup`, cooldown silently clears `forceRefresh` without emitting this header.)* |
| `X-RetroCache-Match` | `screenscraper_id`, `igdb_id`, `steamgriddb_id`, `sha1`, `md5`, `crc32`, `filename` | Emitted on `GET /v1/games/lookup` to indicate which precedence step matched (kept in a header so `/v1/games/lookup` and `/v1/games/{id}` share identical JSON & `ETag`s). |
| `X-RetroCache-Quota-Used` / `X-RetroCache-Quota-Max` | integer | Emitted on `GET /v1/games/lookup` when ScreenScraper daily quota limits are known. |
| `X-RetroCache-Error` | `quota_exceeded` | Emitted on `503 Service Unavailable` responses caused by the upstream quota circuit breaker so clients can distinguish quota exhaustion from transient proxy `503`s. |

### `ETag`, `Cache-Control` & Conditional Requests

- **`/v1/systems`, `/v1/games/lookup`, `/v1/games/{id}`**: Emit a strong 128-bit SHA-256 `ETag` and `Cache-Control: public, max-age=60, must-revalidate`, honoring `If-None-Match` (including weak `W/"..."`, comma-separated lists, and `*`) with `304 Not Modified`.
- **`/v1/games/{id}/media/{type}`**: Emits the full blob SHA-256 `ETag: "<sha256>"`, `Cache-Control: public, max-age=3600`, `If-None-Match` (`304`), and full HTTP `Range` (`206 Partial Content`) support.
- **`/v1/ca.crt`**: Emits `Cache-Control: no-store` and `X-Content-Type-Options: nosniff`.
- **`/v1/health`, `/v1/stats`, `/v1/games`, `/v1/games/jump`, `/v1/games/search`**: Do not emit `ETag` caching headers.

### CORS & Admin Authentication

- **CORS** (`server.cors_allowed_origins`): Emits `Access-Control-Allow-Methods: GET, POST, DELETE, OPTIONS`, `Access-Control-Allow-Headers: Authorization, Content-Type, X-API-Key, If-None-Match`, and `Access-Control-Expose-Headers: ETag, X-RetroCache, X-RetroCache-Refresh, X-RetroCache-Match, X-RetroCache-Quota-Used, X-RetroCache-Quota-Max, X-RetroCache-Error, Retry-After`.
- **Admin Authentication (`/v1/admin/*`)**: Supply `X-API-Key: <key>` or `Authorization: Bearer <key>` matching `server.api_key`.
  - If `server.api_key` is empty, **all** `/v1/admin/*` endpoints (including read-only `GET` routes) return **`403 Forbidden`** (`admin_disabled`).
  - If the header is missing or invalid, they return **`401 Unauthorized`** (`unauthorized`).

---

## Unified REST API (`/v1/*`)

### Health, Stats, Systems & CA

- **`GET /v1/health`** — Probes SQLite (`200 OK` with `{"status":"ok","database":"ok","timestamp":...}`, or `503 Service Unavailable` when degraded).
- **`GET /v1/stats`** — Returns running `version`, storage counts/sizes (`games_count`, `rom_hashes_count`, `media_blobs_count`, per-category bytes, and per-source breakdowns `games_by_source`, `rom_hashes_by_source`, `media_assets_by_source`), ScreenScraper `quota` snapshot, per-provider `providers` status, active `prewarm` job status, and non-sensitive `mitm` status (never leaks filesystem paths or `upstream_dns`).
- **`GET /v1/systems`** — Returns all registered canonical systems (104 built-in systems with ScreenScraper IDs, IGDB platform IDs, LaunchBox names, ES-DE aliases, and Libretro aliases). Supports `ETag` / `304`.
- **`GET /v1/ca.crt`** — Downloads the public MITM Root CA PEM (`application/x-pem-file`) when `mitm.enabled: true`. Returns **`404 Not Found`** when MITM is disabled.

### Browse Catalog (`GET /v1/games`)

Returns a paginated alphabetical (`sort_title COLLATE NOCASE ASC, id ASC`, ignoring a leading English `"The "` while preserving full `canonical_title` for display) list of cached canonical games backed by covering SQLite indexes (`idx_games_sort_title`, `idx_games_system_sort_title`, `idx_games_release_type_sort_title`, and `idx_games_system_release_type_sort_title`).

| Parameter | Default | Constraints |
|---|---|---|
| `system` | `""` | Optional system slug/alias filter. |
| `release_type` | `""` | Optional exact canonical release type filter: `official`, `rom_hack`, `homebrew`, `unlicensed`, `prototype`, `demo`, `bios`. Invalid values return `400 Bad Request` (`invalid_release_type`). Takes precedence over `hide_unofficial`. |
| `hide_unofficial` | `false` | Set `true` to hide unofficial classifications (`rom_hack`, `homebrew`, `unlicensed`, `prototype`, `demo`, `bios`), keeping `official` and unclassified (`""`) games. *(Enabled by default in the Web Dashboard.)* |
| `limit` | `25` | Clamped to `1..200`. |
| `offset` | `0` | Non-negative pagination offset. |

Returns `{"items": [...], "limit": 25, "offset": 0, "total": 213705, "has_more": true}` (`"items": []` and `"total": 0` when empty). `total` is the full matching count independent of `limit` and `offset`, computed inside the same read-only WAL snapshot as `items`. Each item includes `"release_type"` when classified (omitted when unknown).

### Letter Scroll-Jump (`GET /v1/games/jump`)

Returns the 0-based alphabetical `offset` of the first canonical game whose `sort_title` (ignoring a leading `"The "`) starts at or after `letter` under SQLite `COLLATE NOCASE`, together with the `total` matching count from the same read-only WAL snapshot (used by the Web Dashboard's `# A–Z` virtual scroll jump bar).

| Parameter | Default | Constraints |
|---|---|---|
| `letter` *(required)* | — | `#` (URL-encoded as `%23`, returning `offset: 0`) or a single ASCII letter `A`–`Z` (case-insensitive). Invalid or missing values return `400 Bad Request` (`invalid_letter`). |
| `system` | `""` | Optional system slug/alias filter. |
| `release_type` | `""` | Optional exact canonical release type filter. Takes precedence over `hide_unofficial`. |
| `hide_unofficial` | `false` | Set `true` to exclude unofficial classifications. |

> [!NOTE]
> When jumping to `#`, always percent-encode `#` as `%23` in the query string (`?letter=%23`) so browsers and HTTP clients do not interpret `#` as a URL fragment.

```bash
curl -s "http://localhost:8080/v1/games/jump?letter=B&hide_unofficial=true"
# {"letter":"B","offset":12456,"total":213705}

curl -s "http://localhost:8080/v1/games/jump?letter=%23&hide_unofficial=true"
# {"letter":"#","offset":0,"total":213705}
```

### Game Lookup (`GET /v1/games/lookup`)

Looks up a single game in the canonical cache and optionally fetches missing metadata across `providers.order`.

**Query Parameters:**

| Parameter | Aliases | Default | Description |
|---|---|---|---|
| `system` | — | `""` | System slug or alias (e.g. `snes`, `Super Nintendo`, `4`). |
| `sha1` | — | `""` | ROM SHA-1 hex digest. |
| `md5` | — | `""` | ROM MD5 hex digest. |
| `crc32` | `crc` | `""` | ROM CRC32 hex digest. |
| `filename` | `romnom` | `""` | ROM filename (fallback when no strong hash is supplied, or when `allow_filename_fallback=true`). |
| `allow_filename_fallback` | — | `false` | Set `true` to fall back to unique non-generic local filename matching when a supplied hash misses cache. |
| `size` | `romtaille` | `0` | ROM file size in bytes. |
| `screenscraper_id` | `jeuid` | `0` | Exact ScreenScraper game ID. |
| `igdb_id` | — | `0` | Exact IGDB game ID. |
| `steamgriddb_id` | — | `0` | Exact SteamGridDB game ID. |
| `fetch` | — | `false` | Set `true` to query upstream providers on cache miss. |
| `refresh` | — | `false` | Force upstream re-fetch (subject to `server.refresh_cooldown`). Also triggered by `Cache-Control: no-cache`. |
| `providers` | — | `providers.order` | Comma-separated provider override (e.g. `hasheous,igdb`). |

**Lookup Precedence & Ambiguity Guards:**
1. Exact match precedence: `screenscraper_id` → `igdb_id` → `steamgriddb_id` → `sha1` → `md5` → `crc32` → `filename`.
2. `igdb_id` and `steamgriddb_id` without `system` match only if unambiguous (unique across the DB).
3. `filename` fallback runs only when no strong hash is provided, **requires `system`**, rejects generic names (`disc1.bin`, `eboot.pbp`, `game.iso`, etc.), and matches only if unique.

> [!WARNING]
> Passing `refresh=true` (or `Cache-Control: no-cache`) **without `fetch=true`** skips the local cache hit and returns `404 not_found`. Always pair `refresh=true` with `fetch=true` on `/v1/games/lookup`.

**Example Request & Response:**

```bash
curl -s "http://localhost:8080/v1/games/lookup?system=snes&crc32=B19ED489&fetch=true"
```

```json
{
  "id": 1,
  "system_slug": "snes",
  "canonical_title": "Super Mario World",
  "release_date": "1990-11-21",
  "release_type": "official",
  "age_ratings": ["CERO:A", "ESRB:E", "PEGI:3"],
  "developer": "Nintendo",
  "publisher": "Nintendo",
  "genres": ["Platform", "Adventure"],
  "rating": 0.9584,
  "screenscraper_id": 2144,
  "igdb_id": 1070,
  "steamgriddb_id": 36886,
  "launchbox_id": 136,
  "media": [
    {
      "media_type": "box-2D",
      "esde_alias": "covers",
      "category": "image",
      "region": "us",
      "content_type": "image/png",
      "size_bytes": 19912,
      "sha256": "...",
      "url": "/v1/games/1/media/box-2D?region=us"
    }
  ]
}
```

### Batch Lookup (`POST /v1/games/lookup/batch`)

Executes up to **200 items** in a single read-only SQLite transaction (`1 MiB` max request body). Does not accept `providers` or `refresh`.

- Setting `"fetch": true` performs inline upstream fetches for at most **10 cache misses** per batch request.
- Each item supports optional `"allow_filename_fallback": true` to fall back to unique non-generic local filename matching when a supplied hash misses cache (useful for compressed disc images like `.chd` when `size` is omitted/0).
- Always returns HTTP `200 OK` with per-item `status: "hit" | "miss" | "error"`.

```bash
curl -s -X POST http://localhost:8080/v1/games/lookup/batch \
  -H "Content-Type: application/json" \
  -d '{
    "fetch": false,
    "items": [
      {"system": "snes", "crc32": "B19ED489"},
      {"system": "nes", "filename": "Super Mario Bros. (World).nes"}
    ]
  }'
```

### Full-Text Search (`GET /v1/games/search`)

Searches `canonical_title`, `alt_titles`, and `description` via SQLite FTS5 (`games_fts`) using calibrated weighted BM25 scoring (`bm25(games_fts, 10.0, 5.0, 1.0)`). The final search token is queried as `("tok" OR "tok"*)` (filtering punctuation-only tokens cleanly) so exact word matches strongly outrank prefix-only matches while preserving search-as-you-type responsiveness. To counteract SQLite FTS5's whole-document length penalty on rich descriptions and deprioritize barebones stubs, scores are scaled by a `0..4` metadata-richness factor (`description`, `release_date`, `developer`/`publisher`, `genres`) and clamped community rating: `official` rows receive `1.15 + 0.05×richness + 0.20×rating`, unclassified rows receive `0.70 + 0.075×richness`, unofficial rows (`rom_hack`, `homebrew`, `unlicensed`, `prototype`, `demo`, `bios`) receive `0.65×` plus a `+0.5` tie-breaker, ties break by `rating DESC, id ASC`, and exact normalized title matches receive a tiered boost (`-15.0` for `official`, `-8.0` for populated unclassified, `0.0` for barebones unclassified stubs and unofficial) so complete official releases surface first without preventing exact multi-token ROM-hack searches from ranking #1.

| Parameter | Default | Constraints |
|---|---|---|
| `q` *(required)* | — | Search query string. |
| `system` | `""` | Optional system slug/alias filter. |
| `release_type` | `""` | Optional exact canonical release type filter (`official`, `rom_hack`, `homebrew`, `unlicensed`, `prototype`, `demo`, `bios`). Invalid values return `400 Bad Request` (`invalid_release_type`). Takes precedence over `hide_unofficial`. |
| `hide_unofficial` | `false` | Set `true` to exclude unofficial classifications (`rom_hack`, `homebrew`, `unlicensed`, `prototype`, `demo`, `bios`). |
| `include_media` | `false` | Set `true` to embed each item's cached `"media": [...]` summary array (using a single batched SQL query). |
| `limit` | `25` | Clamped to `1..200`. |
| `offset` | `0` | Non-negative pagination offset. |

Returns `{"items": [...], "limit": 25, "offset": 0, "total": 127, "has_more": true}` (`total` is the full matching FTS5 count independent of `limit` and `offset`).

### Game Detail & Media Streaming

- **`GET /v1/games/{id}`** — Returns the canonical game record plus its `media` summary array (with `ETag` / `304`).
- **`GET /v1/games/{id}/media/{type}`** — Streams the cached media file (with `ETag`, `304`, and HTTP `Range` support) or fetches it on demand into `MediaCAS`:
  - `type` accepts any ScreenScraper slug (`box-2D`, `ss`, `wheel`, `video`, etc.) or ES-DE / SteamGridDB alias (`covers`, `grids`, `screenshots`, `marquees`, `logos`, `heroes`, etc.).
  - `region` *(optional)* — Preferred region code (e.g. `us`, `eu`, `jp`).
  - `fetch` — Unlike `/v1/games/lookup`, **`fetch` dynamically defaults to `true`** whenever an enabled provider can supply that game's media type:
    - ScreenScraper: server creds configured **and** `game.screenscraper_id > 0`
    - IGDB: enabled **and** `game.igdb_id > 0` **and** supports the media type (`box-2D`, `ss`, `fanart`)
    - SteamGridDB: enabled **and** supports the media type (`box-2D`, `fanart`, `wheel`, `icon`; resolves by title on demand)
    Pass `?fetch=false` for strictly cache-only requests.
  - `refresh` — Supports `?refresh=true` and `Cache-Control: no-cache` to bypass cached media and re-fetch.
  - Returns `503 Service Unavailable` with `Retry-After` if upstream quota circuit breaker is open.

### Media Type Aliases

| ES-DE / SteamGridDB Alias | Canonical ScreenScraper Slug | Reverse Mapping (`esde_alias`) |
|---|---|---|
| `covers`, `grids` | `box-2D` | `box-2D` → `covers` |
| `3dboxes` | `box-3D` | `box-3D` → `3dboxes` |
| `backcovers` | `box-2D-back` | `box-2D-back` → `backcovers` |
| `screenshots` | `ss` | `ss` → `screenshots` |
| `titlescreens` | `sstitle` | `sstitle` → `titlescreens` |
| `marquees`, `logos` | `wheel` | `wheel`, `wheel-hd`, `wheel-steel`, `screenmarquee` → `marquees` |
| `miximages` | `mixrbv2` | `mixrbv2`, `mixrbv1` → `miximages` |
| `physicalmedia` | `support-2D` | `support-2D`, `support-texture` → `physicalmedia` |
| `fanart`, `heroes` | `fanart` | `fanart` → `fanart` |
| `icons` | `icon` | `icon` → `icons` |
| `manuals` | `manuel` | `manuel` → `manuals` |
| `videos` | `video` | `video`, `video-normalized` → `videos` |

### Admin Endpoints (`/v1/admin/*`)

All `/v1/admin/*` endpoints require `X-API-Key` or `Authorization: Bearer` matching `server.api_key`:

- **`POST /v1/admin/sweep`** — Immediately purges expired cache rows and runs LRU media eviction (`{"expired_rows_purged": ..., "blobs_evicted": ...}`).
- **`GET /v1/admin/status`** — Authenticated alias of `GET /v1/stats`.
- **`POST /v1/admin/prewarm`** — Starts a background `PriorityLow` trickle pre-warm job (`64 KiB` max JSON body). Returns `202 Accepted` with job status, or `409 Conflict` (`already_running`) if a job is already active:
  ```json
  {
    "mode": "missing_db",
    "provider": "hasheous",
    "system": "snes",
    "media_types": ["box-2D", "ss"],
    "limit": 500,
    "daemon": false
  }
  ```
- **`GET /v1/admin/prewarm`** — Returns current/last trickle job status and counters.
- **`DELETE /v1/admin/prewarm`** — Cancels the running trickle pre-warm job.

---

## ScreenScraper API v2 Proxy (`/api2/*` & `/medias/*`)

RetroCache implements a strict allowlist of **13 `/api2/*.php` endpoints** plus static `/medias/{path...}` (identical on port `:8080` and MITM ports `:8888` / `:8443`):

- **Metadata & Search**:
  - `GET /api2/jeuInfos.php`
  - `GET /api2/jeuRecherche.php`
  - `GET /api2/ssuserInfos.php`
- **Static Lists** (cached for `list_cache_ttl`, default `720h`):
  - `GET /api2/systemesListe.php`
  - `GET /api2/genresListe.php`
  - `GET /api2/regionsListe.php`
  - `GET /api2/languesListe.php`
  - `GET /api2/mediasJeuListe.php`
- **Media Endpoints** (backed by `MediaCAS`):
  - `GET /api2/mediaJeu.php`
  - `GET /api2/mediaVideoJeu.php`
  - `GET /api2/mediasJeu.php`
  - `GET /api2/mediaSysteme.php`
  - `GET /api2/mediaVideoSysteme.php`
  - `GET /medias/{path...}`

**Key ScreenScraper Proxy Behaviors:**
- **Default output format**: Matches upstream ScreenScraper — omitted `output` defaults to **`xml`** (`output=json` or `output=xml` supported; cached raw JSON↔XML is converted on the fly across formats on `HIT-ALIAS`).
- **O(1) local checksum validation**: When a client passes `crc`, `md5`, or `sha1` to a cached media endpoint, RetroCache validates the hash against the stored blob metadata in O(1) and returns `CRCOK` / `MD5OK` / `SHA1OK` without transferring bytes.
- **Credential scrubbing & URL rewriting**: Server credentials (`devid`, `devpassword`, `ssid`, `sspassword`) are stripped before caching `provider_responses` and rewritten media URLs. In reverse-proxy mode (`:8080`), media URLs point at RetroCache's public base URL; in MITM mode, they stay on `https://<intercepted-host>` (with `http://` upgraded to `https://` and `:80` stripped).
- **Thread amplification**: `ssuserInfos.php` rewrites `maxthreads` to `screenscraper.advertise_max_threads` (default `8`) so scrapers parallelize LAN cache hits while upstream misses stay capped at `screenscraper.max_threads`.
- **Pre-warm synthesis**: When `synthesize_mode: "prefer_prewarm"` (default) and a game has canonical metadata (+ media if `prefer_prewarm_require_media: true`), RetroCache synthesizes a complete ScreenScraper JSON/XML response (`X-RetroCache: SYNTHETIC`) with zero upstream calls. Synthetic game IDs for games without a real `screenscraper_id` start at **`900000001`** (`900000000 + game.ID`).
- **Developer debug mode**: Requests containing `devdebugpassword` bypass both cache and `refresh_cooldown`, and `devdebugpassword` is redacted from all logs and error messages.
