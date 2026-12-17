# Pre-Warming & Portable Snapshots

RetroCache lets you populate hundreds of thousands of classic retro games and ROM hashes **before** making a single live ScreenScraper API request, and export/import portable `.tar.zst` cache snapshots across machines.

- [Recommended Pre-Warm Workflow](#recommended-pre-warm-workflow)
  - [1. LaunchBox Public Metadata](#1-launchbox-public-metadata)
  - [2. Libretro / No-Intro / Redump DATs & RDBs](#2-libretro--no-intro--redump-dats--rdbs)
  - [3. Existing ES-DE / Skyscraper Libraries](#3-existing-es-de--skyscraper-libraries)
  - [4. Quota-Aware Trickle Pre-Warmer](#4-quota-aware-trickle-pre-warmer)
- [Portable `.tar.zst` Snapshots](#portable-tarzst-snapshots)
  - [Exporting & Importing](#exporting--importing)
  - [Restricted-Provider Scrubbing & Licensing](#restricted-provider-scrubbing--licensing)
  - [Archive Limits & Docker `/tmp` Sizing](#archive-limits--docker-tmp-sizing)

---

## Recommended Pre-Warm Workflow

All import commands merge deterministically into RetroCache's canonical SQLite index (`games` + `rom_hashes` + `games_fts`) using per-field provenance and trailing-article title normalization (`Legend of Zelda, The` ↔ `The Legend of Zelda`). Running them in the order below gives the highest cross-source merge rate with zero API quota usage.

> [!NOTE]
> When running inside Docker, prefix commands with `docker compose exec retrocache /retrocache ...` and bind-mount any host folders containing DATs, ROMs, or ES-DE libraries. Every command accepts `-c` / `--config <path>` (or `RETROCACHE_CONFIG`).

### 1. LaunchBox Public Metadata

Downloads and streams LaunchBox's open `Metadata.zip` (or imports a local `Metadata.zip` / `Metadata.xml`), populating synopses, release dates, canonical `release_type` classifications (from `<ReleaseType>`: `Released` → `official`, `ROM Hack` → `rom_hack`, `Homebrew` → `homebrew`, `Unlicensed` → `unlicensed`, `Prototype`/`Unreleased` → `prototype`), developers, publishers, genres, ratings, and `<GameAlternateName>` FTS5 aliases.

> [!TIP]
> Upgrading an existing RetroCache database? Re-running `retrocache import launchbox --download` (or `--file /path/to/Metadata.zip`) backfills `release_type` across all previously imported LaunchBox games while preserving higher-priority ScreenScraper/IGDB fields.

```bash
# Download official LaunchBox Metadata.zip directly and import all known systems
retrocache import launchbox --download

# Or import a local archive filtered to specific system slugs
retrocache import launchbox \
  --file /path/to/Metadata.zip \
  --systems snes,nes,gba,psx,psp \
  --batch-size 2000
```

| Flag | Default | Description |
|---|---|---|
| `--download` | `false` | Download official public `Metadata.zip` from LaunchBox (stages up to `1 GiB` in `/tmp`). |
| `--file` | `""` | Path to a local `Metadata.zip` or `Metadata.xml`. |
| `--systems` | `""` | Comma-separated canonical system slugs to import (default: all known). |
| `--batch-size` | `2000` | SQLite batch transaction size. |

### 2. Libretro / No-Intro / Redump DATs & RDBs

Streams **ClrMamePro `.dat`**, **Logiqx XML `.dat`**, **`.zip` DAT archives** (e.g. No-Intro & Redump), and binary **RetroArch `.rdb`** files in constant memory, indexing CRC32/MD5/SHA-1 hashes, automatically resolving system names from filenames and headers, and inferring `release_type` from MAME `isbios="yes"` attributes and parenthetical/bracketed DAT tags (`[BIOS]`, `(Hack)`, `(Homebrew)`, `(Aftermarket)`, `(Unl)`, `(Pirate)`, `(Proto)`, `(Beta)`, `(Demo)`, `(Kiosk)`, etc.).

```bash
# Import a single DAT/ZIP/RDB or recursively walk a directory of DATs
retrocache import libretro --path /path/to/dats --skip-unknown-systems

# Force an explicit system slug if a custom DAT header is unrecognized
retrocache import libretro --path /path/to/custom.dat --system snes --batch-size 2000
```

| Flag | Default | Description |
|---|---|---|
| `--path` *(required)* | — | Path to a `.dat`, `.zip`, or `.rdb` file or directory. |
| `--system` | `""` | Optional explicit system slug override. |
| `--batch-size` | `2000` | SQLite batch transaction size. |
| `--skip-unknown-systems` | `false` | Skip files whose system cannot be resolved instead of aborting. |

### 3. Existing ES-DE / Skyscraper Libraries

Harvests local artwork/videos/manuals into `MediaCAS` and optionally hashes local ROMs in a single streaming pass, matching entries against your existing canonical catalog (by ROM hash, normalized title, or alternate titles).

> [!WARNING]
> **Media + ROM hashes only by default (`--import-metadata=false`):** ES-DE `gamelist.xml` files do not record their upstream scraping source and often contain unscraped filenames, region-tagged `<name>` values (e.g. `(USA)(En,Fr,Es)`), partial/stale scrapes, or previously scraped ScreenScraper data. By default, `retrocache import esde` **skips `gamelist.xml` text metadata** so curated LaunchBox/IGDB/ScreenScraper records remain untouched. Pass `--import-metadata` only if you want `gamelist.xml` / Skyscraper `db.xml` text fields imported as a low-priority fallback (`rank 55 < LaunchBox 70`). Keep in mind that imported local media (and opt-in metadata) may originate from restricted providers such as ScreenScraper if previously scraped, which matters if you later share snapshots.

```bash
# Harvest existing ES-DE media + ROM hashes only (default; preserves curated LaunchBox titles/metadata)
retrocache import esde \
  --esde-dir /path/to/ES-DE \
  --roms-dir /path/to/roms

# Opt in to also importing gamelist/Skyscraper text metadata as a low-priority fallback
retrocache import esde \
  --format skyscraper \
  --esde-dir /path/to/.skyscraper/cache \
  --roms-dir /path/to/roms \
  --system psx \
  --import-metadata \
  --max-hash-bytes 0
```

| Flag | Default | Description |
|---|---|---|
| `--esde-dir` *(required)* | — | Path to ES-DE root directory (`gamelists/` + `downloaded_media/`) or Skyscraper cache directory. |
| `--roms-dir` | `""` | Optional path to ROMs root (`<roms>/<sys>/*`) for hash indexing. |
| `--system` | `""` | Optional single system slug filter. |
| `--format` | `"esde"` | Library format: `"esde"` or `"skyscraper"`. |
| `--import-media` | `true` | Ingest local artwork/videos/manuals into `MediaCAS`. |
| `--import-metadata` | `false` | Opt-in: also import `gamelist.xml` / Skyscraper `db.xml` text metadata as a low-priority fallback (`rank 55 < LaunchBox 70`). |
| `--max-hash-bytes` | `134217728` (`128 MiB`) | Skip full hashing for ROMs larger than `N` bytes. **`0` disables the cap (hashes all files).** |

### 4. Quota-Aware Trickle Pre-Warmer

Background enrichment strictly runs at **`PriorityLow`** so live scraping (`PriorityHigh`) always preempts it immediately, and pauses automatically when ScreenScraper daily quota reaches `screenscraper.daily_quota_reserve_pct` (default `20%`).

Supported providers: **`screenscraper`**, **`hasheous`**, and **`igdb`** *(SteamGridDB artwork is fetched on demand via `/v1/games/{id}/media/{type}`)*.

```bash
# Enrich canonical DB games missing Hasheous IDs (free, keyless)
retrocache prewarm --missing-db --provider hasheous --limit 5000

# Enrich SNES games from ScreenScraper with covers, screenshots, and marquees
retrocache prewarm \
  --missing-db \
  --provider screenscraper \
  --system snes \
  --media box-2D,ss,wheel \
  --daemon

# Pre-warm directly from a ROM directory or DAT/ZIP file
retrocache prewarm --roms-dir /path/to/roms --provider hasheous
retrocache prewarm --dat /path/to/snes.zip --provider screenscraper --limit 500
```

| Flag | Default | Description |
|---|---|---|
| `--roms-dir` | `""` | Walk `<roms>/<sys>/*` and trickle pre-warm matched ROMs. |
| `--dat` | `""` | Stream a ClrMamePro/Logiqx XML `.dat` or `.zip` archive *(does not accept `.rdb`)*. |
| `--missing-db` | `false` | Enrich canonical DB games not yet fetched from `--provider` *(default mode if neither `--roms-dir` nor `--dat` is set)*. |
| `--provider` | `"screenscraper"` | Target provider: `"screenscraper"`, `"hasheous"`, or `"igdb"`. |
| `--system` | `""` | Optional canonical system slug filter. |
| `--media` | `""` | Comma-separated media types to fetch alongside metadata (e.g. `box-2D,ss,wheel`). |
| `--daemon` | `false` | Sleep until midnight CET/CEST quota reset when ScreenScraper quota reserve is hit, then resume automatically. |
| `--limit` | `0` | Maximum games to process. **Note:** `0` defaults to **`1000`** in `--missing-db` mode, and **unlimited** in `--roms-dir` / `--dat` modes. |
| `--max-hash-bytes` | `134217728` (`128 MiB`) | Skip full hashing for ROMs larger than `N` bytes in `--roms-dir` mode. **Note:** Unlike `import esde`, passing `0` here falls back to `128 MiB`; pass a larger positive value (or `-1`) to hash larger disc images. |

> [!NOTE]
> If multiple mode flags are supplied together, CLI precedence is `--roms-dir` > `--dat` > `--missing-db`. You can also start, monitor, and cancel trickle jobs remotely on a running server via `POST`/`GET`/`DELETE /v1/admin/prewarm` (see [API Reference](./api.md#admin-endpoints-v1admin)).

---

## Portable `.tar.zst` Snapshots

Snapshots package a consistent SQLite database copy (via online `VACUUM INTO`), a JSON manifest, and optional verified MediaCAS blobs into a single zstd-compressed `.tar.zst` archive. Credentials and `provider_state` quota counters are **always stripped**.

### Exporting & Importing

```bash
# Export a shareable, open-license snapshot (strips ScreenScraper, IGDB, and SteamGridDB)
retrocache snapshot export -o /data/seed.tar.zst

# Export metadata only, filtered to specific open sources
retrocache snapshot export \
  --metadata-only \
  --sources libretro,launchbox,hasheous \
  -o /data/seed-meta.tar.zst

# Export a personal multi-device backup including restricted API entries (NOT redistributable)
retrocache snapshot export \
  --include-restricted \
  --media-types covers,screenshots,marquees \
  -o /data/personal-backup.tar.zst

# Import and merge a snapshot into another RetroCache instance (verifies SHA-256 of every blob)
retrocache snapshot import -i /data/seed.tar.zst
```

| Export Flag | Default | Description |
|---|---|---|
| `-o`, `--output` *(required)* | — | Output `.tar.zst` file path (under Docker `read_only: true`, must point to a writable mount like `/data/...`). |
| `--metadata-only` | `false` | Export SQLite database only (omit binary media blobs). |
| `--sources` | `""` | Comma-separated source filter (e.g. `libretro,launchbox,esde,hasheous`). |
| `--media-types` | `""` | Comma-separated media type filter; accepts both ScreenScraper slugs (`box-2D`, `ss`, `wheel`) and ES-DE aliases (`covers`, `screenshots`, `marquees`). |
| `--include-restricted` | `false` | Include restricted third-party API cache entries (`screenscraper`, `igdb`, `steamgriddb`). Personal backup only — **not redistributable**. |

| Import Flag | Default | Description |
|---|---|---|
| `-i`, `--input` *(required)* | — | Input `.tar.zst` snapshot file path to verify and merge into local SQLite + MediaCAS. |

### Restricted-Provider Scrubbing & Licensing

- **Default (`--include-restricted=false`)**: RetroCache automatically removes all `provider_responses`, `media_assets`, unreferenced `media_blobs`, and individual merged fields (including `release_type`, tracked via `field_sources_json`) sourced from restricted third-party APIs (**ScreenScraper**, **IGDB**, **SteamGridDB**), rebuilds FTS5, and runs `VACUUM` to wipe free pages. Only open/local sources (`libretro`, `launchbox`, `esde`, `hasheous`) remain, and the manifest records `"redistributable": true`.
- **Personal backups (`--include-restricted`)**: Preserves ScreenScraper, IGDB, and SteamGridDB cache entries, prints a warning to `stderr` referencing ScreenScraper's [API terms](https://www.screenscraper.fr/webapi2.php) and [CC BY-NC-SA 4.0](https://creativecommons.org/licenses/by-nc-sa/4.0/), and stamps `"redistributable": false` in the snapshot manifest.
- **Backward compatibility**: `snapshot import` automatically detects older snapshots created before migration `005_release_type.sql` and infers `release_type` from Libretro titles during merge.

### Archive Limits & Docker `/tmp` Sizing

`snapshot import` rejects symlinks, hardlinks, zip-slip paths, SHA-256 mismatches, and oversized entries:
- Maximum individual media blob: **`512 MiB`**
- Maximum SQLite database size: **`2 GiB`**
- Maximum total uncompressed archive size: **`10 GiB`**

> [!IMPORTANT]
> **Docker `/tmp` tmpfs sizing**:
> - `snapshot export` runs `VACUUM INTO` followed by a second `VACUUM` inside `/tmp`, requiring roughly **2× your database size** of free space in `/tmp` (plus space for the output `.tar.zst` in `filepath.Dir(output)`).
> - `snapshot import` extracts `retrocache.db` **and all media blobs** into `/tmp` before merging into MediaCAS. If your uncompressed snapshot exceeds Docker's default `512m` `/tmp` tmpfs, increase the tmpfs size in `docker-compose.yml` or bind-mount a temporary scratch directory at `/tmp`.
> - Snapshots do **not** include the MITM Root CA (`<ca_dir>/retrocache-ca.{crt,key}`); back up `ca_dir` separately.
