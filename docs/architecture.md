# Architecture & Security Design

This document describes RetroCache's internal architecture, storage model, request scheduling, MITM proxy mechanics, and security invariants for operators and contributors.

- [High-Level System Overview](#high-level-system-overview)
- [Storage Engine (`internal/storage`)](#storage-engine-internalstorage)
  - [SQLite WAL + FTS5 Schema](#sqlite-wal--fts5-schema)
  - [Canonical Merge Precedence & Provenance](#canonical-merge-precedence--provenance)
  - [Extensionless MediaCAS & LRU Eviction](#extensionless-mediacas--lru-eviction)
- [Upstream Scheduling, Quota & Freshness](#upstream-scheduling-quota--freshness)
- [MITM Proxy Architecture & Security Invariants](#mitm-proxy-architecture--security-invariants)
- [Graceful Shutdown Hierarchy](#graceful-shutdown-hierarchy)
- [Package Map](#package-map)

---

## High-Level System Overview

```mermaid
flowchart LR
    subgraph Clients["Clients & Scrapers"]
        Native["Native Frontends (RetroShelf / Scripts)"]
        Unmod["Unmodified Scrapers (ES-DE / Skyscraper / Skraper)"]
    end

    subgraph Edge["HTTP & Optional MITM Listeners"]
        API["Main HTTP Server (:8080)"]
        M1["MITM Mode 1: CONNECT Proxy (:8888)"]
        M2["MITM Mode 2: DNS-TLS (:8443)"]
        Disp["MITM Dispatcher (WithMITMContext + 508 Loop Guard)"]
    end

    subgraph Core["Core Caching & Aggregation"]
        SS["ScreenScraper Service (/api2/* & /medias/*)"]
        Agg["Multi-Provider Aggregator (/v1/*)"]
        Sched["singleflight + PrioritySemaphore + QuotaGuard"]
    end

    subgraph Store["Local Persistence"]
        DB["SQLite WAL + FTS5 (Read & Write Pools)"]
        CAS["MediaCAS (<media_dir>/blobs/aa/bb/sha256)"]
    end

    subgraph Upstreams["Upstream Providers"]
        UpSS["ScreenScraper.fr"]
        UpH["Hasheous"]
        UpIGDB["IGDB v4 (Twitch OAuth2)"]
        UpSGDB["SteamGridDB v2"]
    end

    Native --> API
    Unmod -->|"HTTPS_PROXY=:8888"| M1
    Unmod -->|"Pi-hole DNS -> :8443"| M2
    M1 --> Disp
    M2 --> Disp
    Disp --> SS
    API --> SS
    API --> Agg
    Agg --> SS
    SS --> DB
    SS --> CAS
    Agg --> DB
    Agg --> CAS
    SS --> Sched
    Agg --> Sched
    Sched --> UpSS
    Sched --> UpH
    Sched --> UpIGDB
    Sched --> UpSGDB
```

---

## Storage Engine (`internal/storage`)

### SQLite WAL + FTS5 Schema

RetroCache embeds pure-Go SQLite (`modernc.org/sqlite`, `CGO_ENABLED=0`) using **separate read and write connection pools** in WAL mode (`journal_mode=WAL`, `busy_timeout=5000`, foreign keys enforced) so concurrent readers never stall behind write transactions.

| Table | Purpose |
|---|---|
| `systems` | 104 built-in systems seeded from [systems_map.yaml](../internal/config/systems_map.yaml) plus auto-provisioned `ss-<id>` entries. |
| `games` | Canonical deduplicated game records with per-system unique external IDs (`screenscraper_id`, `igdb_id`, `steamgriddb_id`, `launchbox_id`), `sort_title` (ignoring leading `"The "` for alphabetical browse/jump), `normalized_title`, canonical `release_type`, and `field_sources_json`. |
| `game_alt_titles` | Indexed `(system_slug, normalized_title)` alternate-title lookup table (`ON DELETE CASCADE`) for deterministic regional/alias merge matching. |
| `games_fts` | FTS5 virtual table synchronized via triggers across `canonical_title`, `alt_titles`, and `description`. |
| `rom_hashes` | CRC32 / MD5 / SHA-1 / filename / size indexes linking multiple regional ROM variants to a single canonical `games.id`. |
| `provider_responses` | zstd-compressed raw upstream API payloads (`jeuInfos`, lists, searches, negative `404` entries) with scrubbed credentials and hit counters. |
| `media_blobs` | Content-addressed binary metadata (`sha256`, `media_category`, `content_type`, `size_bytes`, `last_accessed_at`, `access_count`). |
| `media_assets` | Maps `(game_id, media_type, region, source)` to `media_blobs.sha256` (including negative `404` media markers). |
| `provider_state` | Persisted quota counters and circuit-breaker state across restarts (always excluded from snapshots). |
| `schema_migrations` | Tracks SQL migrations (`001_initial.sql`, `003_per_system_provider_ids.sql`, `004_games_browse_indexes.sql`, `005_release_type.sql`, `006_game_alt_titles.sql`, `007_source_stats_indexes.sql`, `008_sort_title.sql`) and Go data migrations (`go_002_backfill_normalized_title`, `go_005_backfill_release_type`, `go_006_backfill_alt_titles_and_dedup`). |

- **Per-system provider IDs (`003_per_system_provider_ids.sql`)**: `igdb_id` and `steamgriddb_id` uniqueness is scoped per `(system_slug, <id>)` so multi-platform titles (e.g. *Chrono Trigger* on SNES, PS1, and NDS) coexist cleanly as distinct canonical games.
- **Batched `HitFlusher`**: Cache hits increment in-memory counters and flush asynchronously to SQLite every `storage.hit_flush_interval` (default `5s`), eliminating write contention on hot read paths.

### Canonical Merge Precedence & Provenance

When multiple sources describe the same game (matched deterministically by external ID → strong ROM hash → `(system_slug, normalized_title)`), `UpsertGame` and `UpsertGamesBatch` apply strict per-field source ranks (`internal/storage/canonical.go`):

| Source | Rank | Notes |
|---|---|---|
| `screenscraper` | `100` | Highest-priority retro metadata & media. |
| `igdb` | `90` | Authoritative synopsis, release dates, developer/publisher, genres, ratings. |
| `launchbox` | `70` | Open LaunchBox `Metadata.zip` catalog, canonical titles, `<ReleaseType>`, & alternate titles. |
| `steamgriddb` | `60` | Community artwork ID link & media (outranks local ES-DE art in `FindGameMediaByType`). |
| `esde` | `55` | Local ES-DE / Skyscraper library imports (media + ROM hashes only by default; opt-in `--import-metadata` fallback). |
| `hasheous` | `45` | Keyless ROM hash-to-ID bridge + fallback DAT metadata/description. |
| `libretro` | `40` | Open No-Intro / Redump / Libretro DAT & RDB hashes. |

- **Trailing-article normalization**: `NormalizeTitle` reorders anchored trailing articles (`, The`, `, A`, `, An` at end-of-string or before ` - ` / `:`) without mangling appositive commas so LaunchBox and No-Intro/Redump titles merge cleanly.
- **Collision-safe title & regional alt-title matching (`game_alt_titles`)**: Title-based matching guards against conflicting same-provider external IDs (e.g. distinct LaunchBox `DatabaseID`s sharing a parenthetical-stripped `normalized_title`), separates pre-release variants (`prototype`, `demo`) from distinct unofficial works (`rom_hack`, `homebrew`, `unlicensed`, `bios`), allows order-independent `libretro` `homebrew` ↔ authoritative `unlicensed` merging (No-Intro `(Aftermarket) (Unl)` vs LaunchBox `Unlicensed`), blocks retail DAT dumps from attaching to `homebrew` or parenthetically disambiguated unofficial rows, and supports transient `MatchFallbackTitles` (e.g. ES-DE ROM filename stems when `<name>` drops a publisher prefix). When direct `(system_slug, normalized_title)` misses, `findExistingGameTx` checks `game_alt_titles` (and reverse-direction `libretro` stubs on incoming `AltTitles`), merging strictly when unambiguous (`count == 1`). `go_006_backfill_alt_titles_and_dedup` and `AppendAltTitlesByLaunchBoxID` also deduplicate regional `libretro`-only stubs in place while preserving `rom_hashes`, `media_assets`, `provider_responses`, and orphan `alt_titles`.
- **Canonical `release_type` & DAT merge guards (`internal/storage/release_type.go`)**: Source-specific labels (LaunchBox `<ReleaseType>`, IGDB `game_type`, MAME `isbios="yes"`, and Libretro/No-Intro/Redump title tags with strictly distinct priority tiers `bios > rom_hack > pirate/bootleg > homebrew/aftermarket > unl > prototype > demo`, excluding generic `(Program)` from `bios`) normalize at write time to `""` (unknown), `official`, `rom_hack`, `homebrew`, `unlicensed`, `prototype`, `demo`, or `bios`. During merges, equal-rank `libretro` variant dumps (`(Beta)`, `(Proto)`, `(Sample)`, `(bootleg)`) cannot overwrite an untagged retail `canonical_title`, `libretro` cannot downgrade an `official` classification or taint an untagged retail game, and arriving untagged retail entries clear stale `libretro`-only pre-release (`prototype`/`demo`) tags without disturbing distinct unofficial classifications or LaunchBox/IGDB values.
- **Per-field provenance (`field_sources_json`)**: Every merged field tracks its originating provider. When a higher-priority source supplies an *identical* value to an existing open source, the open-source attribution is preserved so default snapshot exports (`--include-restricted=false`) retain open data while cleanly scrubbing restricted fields.

### Extensionless MediaCAS & LRU Eviction

Binary media files are stored content-addressed without file extensions (MIME type lives in `media_blobs.content_type`):

```text
<media_dir>/
├── blobs/
│   └── <aa>/
│       └── <bb>/
│           └── <64-char-sha256>
└── tmp/
    └── (atomic write staging before os.Rename under bucket lock)
```

- **Zero duplicates**: Identical artwork across systems, regions, or providers occupies a single blob on disk.
- **Per-category LRU eviction**: `SweepLRU` independently enforces `storage.media_policies` (`image`, `video`, `manual`) by evicting least-recently-accessed blobs when a category exceeds `max_bytes`. Files exceeding `max_file_bytes` (or categories with `enabled: false`) stream straight through with `X-RetroCache: BYPASS`.

---

## Upstream Scheduling, Quota & Freshness

- **Request Coalescing (`singleflight`)**: Concurrent cache misses for the same key share a single upstream fetch.
- **Strict Two-Tier FIFO `PrioritySemaphore`**: `internal/upstream/semaphore.go` maintains separate `highWaiters` and `lowWaiters` queues — live scraping (`PriorityHigh`) **strictly preempts** background trickle pre-warming and Stale-While-Revalidate (`PriorityLow`).
- **Quota Circuit Breaker (`QuotaGuard`)**: Tracks ScreenScraper daily request counts against `maxrequestsperday`, pauses `PriorityLow` work once remaining quota reaches `daily_quota_reserve_pct`, opens on HTTP `430` / quota exhaustion, and resets at midnight **Europe/Paris (CET/CEST)** using embedded IANA `tzdata`.
- **Hardened Outbound Transport (`internal/upstream/transport.go`)**:
  - Enforces per-provider HTTPS domain allowlists on redirects (max 5 hops; disabled entirely for Twitch OAuth2 token POST).
  - Strips `Authorization` and `Client-ID` headers whenever a redirect crosses hostnames.
  - Supports custom `NewCustomResolver(mitm.upstream_dns)` (IPv4 and bracketed IPv6) and `hopHeaderTransport` stamping `X-RetroCache-Hop: 1` when `mitm.enabled: true`.
- **Freshness & Stale-While-Revalidate**: Classic games released on or before `freshness.immutable_cutoff_year` (default `2015`) and outside `freshness.mutable_systems` are treated as permanently fresh once cached. Newer/mutable titles use `recent_title_ttl` (default `720h`) and serve stale hits immediately while revalidating at `PriorityLow` when `stale_while_revalidate: true`.

---

## MITM Proxy Architecture & Security Invariants

```mermaid
flowchart LR
    C1["Mode 1 Client (HTTPS_PROXY=:8888)"] --> Outer["Outer Plaintext CONNECT Server (HTTP/1.1 Only)"]
    Outer -->|"Hijack + 200 Established"| BC["bufferedConn (drains pipelined bytes + stores expectedHost)"]
    BC --> TLSW["Raw Unwrapped *tls.Conn (TLSConfigForHost)"]
    TLSW -->|"Unbuffered chanListener"| Inner["Shared Internal mitmHTTPSrv (native r.TLS)"]
    Inner --> Disp["MITM Dispatcher"]

    C2["Mode 2 Client (DNS Override -> :8443)"] -->|"ServeTLS (h2 + http/1.1, strict SNI)"| Disp
    Disp -->|"WithMITMContext (typed ctx key)"| SS["ScreenScraper /api2/* & /medias/* Only"]
```

Key engineering and security invariants in `internal/mitm/`:

1. **Raw unwrapped `*tls.Conn` handoff**: Go's `net/http` server performs a concrete type assertion `c.rwc.(*tls.Conn)` to drive `HandshakeContext` under `ReadHeaderTimeout` and populate `r.TLS`. Mode 1 stores `expectedHost` on the **inner** `*bufferedConn` passed into `tls.Server(...)`, enqueues the **raw unwrapped `*tls.Conn`** into an unbuffered `chanListener`, and reads `expectedHost` in `mitmHTTPSrv.ConnContext` via `tc.NetConn().(*bufferedConn)`.
2. **Allowlist-only Root CA & leaf minting (`ca.go`)**:
   - ECDSA P-256 Root CA (`MaxPathLenZero: true`, RFC 7093 SHA-256[:20] `SubjectKeyId`, positive 127-bit serial), atomically written inside `ca_dir` (`.key` at `0600` committed before `.crt` at `0644` with rollback on failure) and fail-fast on partial state.
   - Leaf certs are `singleflight`-coalesced strictly for normalized exact hostnames in `mitm.intercept_domains` (`KeyUsageDigitalSignature` only — no `KeyUsageKeyEncipherment`, root CA omitted from TLS chain, `<24h` renewal guarded against Root CA final-24h spin).
3. **Host / SNI / Tunnel agreement (`dispatcher.go`)**: Rejects `X-RetroCache-Hop` with `508 Loop Detected`, requires normalized HTTP `Host`, TLS `ServerName` (when present), and CONNECT `expectedHost` to all be allowlisted and identical, strips `Proxy-*` and `Connection`-nominated hop-by-hop headers (never logging `Proxy-Authorization`), injects an unspoofable typed `context.Context` key (`screenscraper.WithMITMContext`), and routes strictly to `/api2/*` and `/medias/*` (`404` otherwise).
4. **No open proxy & zone-aware SSRF defense (`connect_proxy.go`)**: Non-allowlisted hosts return `403 Forbidden` by default. When `allow_passthrough: true`, passthrough is restricted to port `443` and enforces a fail-closed `net.Dialer.Control` hook that rejects zoned IPv6 (`addr.Zone() != ""`, since `netip.Prefix.Contains` returns `false` on zoned IPs), unmaps IPv4-mapped IPv6, checks all non-public `netip.Addr` predicates, and blocks special-use IPv4/IPv6 CIDRs (`0.0.0.0/8`, `100.64.0.0/10`, `169.254.0.0/16`, `192.0.0.0/24`, `198.18.0.0/15`, `240.0.0.0/4`, `::/96`, `64:ff9b::/96`, `64:ff9b:1::/48`, `100::/64`, `2001:db8::/32`, `2002::/16`, `fec0::/10`).

---

## Graceful Shutdown Hierarchy

On `SIGINT` or `SIGTERM`, `cmd/retrocache/main.go` executes a deterministic 4-stage shutdown designed to fit comfortably inside Docker's `stop_grace_period: 25s`:

1. **Drain HTTP & MITM listeners concurrently (15s shared timeout)**:
   - Main `:8080` `httpSrv.Shutdown(ctx)` runs alongside `mitm.Manager.Shutdown(ctx)`.
   - Inside `mitm.Manager.Shutdown(ctx)`, a strict 3-stage race-free sequence runs:
     1. Under mutex, mark CONNECT proxy `closed = true`, cancel passthrough dials, and close active passthrough sockets (preventing any new `Hijack()` or `WaitGroup.Add`).
     2. Concurrently drain outer CONNECT `http.Server`, Mode 2 DNS-TLS `http.Server`, `passthroughWG`, and `handoffWG` (while `mitmHTTPSrv` still accepts in-flight handoffs).
     3. Only after Step 2 finishes (zero future `chanListener.Enqueue` calls), drain `mitmHTTPSrv` (closing `chanListener` and draining keep-alive TLS sockets; forcing `Close()` on timeout).
2. **Cancel root context (`cancelRoot()`)**: Signals `HitFlusher` final flush, LRU sweeper, SWR workers, trickle pre-warmer, and provider schedulers.
3. **Wait for all background workers**: `trickleMgr.Wait()`, `bgWG.Wait()`, and `waitProviders()`.
4. **Close SQLite pools**: Closes the read pool, then the write pool cleanly (checkpointing WAL).

---

## Package Map

| Path | Responsibility |
|---|---|
| `cmd/retrocache` | Cobra CLI entrypoint (`serve`, `stats`, `import`, `snapshot`, `prewarm`, `ca`, `healthcheck`, `version`) and lifecycle wiring. |
| `internal/api` | Main `:8080` HTTP router, `/v1/*` handlers, CORS, admin auth, ETag helpers, panic recovery, redacted access logging. |
| `internal/config` | Defaults, YAML + `RETROCACHE_*` loading/normalization/validation, 104-system registry (`systems_map.yaml`), media alias tables. |
| `internal/logging` | Structured `slog` setup and secret redaction (URLs, Bearer tokens, form-encoded secrets, JSON fields, `devdebugpassword`). |
| `internal/mitm` | Local Root CA & leaf minter (`ca.go`), dispatcher (`dispatcher.go`), Mode 1 CONNECT proxy (`connect_proxy.go`), Mode 2 DNS-TLS (`tls_listener.go`), ordered lifecycle `Manager` (`manager.go`). |
| `internal/prewarm` | LaunchBox, Libretro/No-Intro/Redump (`.dat`/`.zip`/`.rdb`), and ES-DE/Skyscraper importers; `.tar.zst` snapshot export/import; `PriorityLow` trickle manager. |
| `internal/provider` | Multi-provider `Aggregator` plus provider packages (`screenscraper`, `hasheous`, `igdb`, `steamgriddb`). |
| `internal/storage` | SQLite WAL + FTS5 pools, SQL/Go migrations, canonical merge & provenance, `HitFlusher`, and extensionless `MediaCAS` + LRU sweeper. |
| `internal/upstream` | `PrioritySemaphore`, `Scheduler`, `QuotaGuard` circuit breaker, custom DNS resolver, `hopHeaderTransport`, and SSRF-guarded HTTP client. |
| `internal/webui` | Embedded offline-first Web Dashboard (`//go:embed` HTML/CSS/JS/SVG) with allowlisted `ETag` asset serving and strict CSP headers. |
