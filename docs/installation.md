# Installation & Deployment

RetroCache ships as a single static Go binary (no CGO, pure-Go SQLite via `modernc.org/sqlite`, embedded IANA `tzdata`) and a minimal distroless Docker image.

- [Docker Compose (Recommended)](#docker-compose-recommended)
  - [Named Volumes vs. Host Bind Mounts](#named-volumes-vs-host-bind-mounts)
  - [Hardened Container Runtime & `/tmp` Sizing](#hardened-container-runtime--tmp-sizing)
  - [Optional MITM Ports](#optional-mitm-ports)
- [Native Go Binary & `systemd`](#native-go-binary--systemd)
  - [Pre-Built Static Binaries (GitHub Releases)](#pre-built-static-binaries-github-releases)
  - [Build from Source](#build-from-source)
  - [Sample `systemd` Unit](#sample-systemd-unit)
- [Reverse Proxy Examples](#reverse-proxy-examples)
  - [Caddy (LAN-Only Example)](#caddy-lan-only-example)
  - [Nginx](#nginx)
  - [Traefik](#traefik)
- [Upgrading & Backups](#upgrading--backups)
- [Troubleshooting](#troubleshooting)

---

## Docker Compose (Recommended)

Official multi-arch (`linux/amd64`, `linux/arm64`) distroless images are published to GitHub Container Registry at **`ghcr.io/ianperez/retrocache`** (pin a minor/patch tag like `:0.1` or `:0.1.0` for production). Because `.env` is optional (`required: false`), you can download [docker-compose.yml](../docker-compose.yml) standalone without cloning the repository:

```bash
# 1. Optional: copy example environment file and configure any provider keys you want
cp .env.example .env

# 2. Pull and start the distroless container
docker compose up -d

# 3. Open the embedded Web Dashboard (http://localhost:8080/) or verify via curl
curl -s http://localhost:8080/v1/health
curl -s http://localhost:8080/v1/stats
```

*(To build locally from a source checkout instead of pulling from GHCR, uncomment the `build:` block in [docker-compose.yml](../docker-compose.yml) or add a `docker-compose.override.yml` and run `docker compose up -d --build`.)*

Verify container build provenance (optional, requires [GitHub CLI](https://cli.github.com/)):

```bash
gh attestation verify oci://ghcr.io/ianperez/retrocache:0.1.0 -R ianperez/retrocache
```

> [!NOTE]
> The distroless image (`gcr.io/distroless/static-debian12:nonroot`) intentionally has **no shell**. Run maintenance commands directly against `/retrocache`, and bind-mount any host directories containing DATs, ROMs, or snapshot files into the container:
> ```bash
> docker compose exec retrocache /retrocache stats
> docker compose exec retrocache /retrocache prewarm --missing-db --provider hasheous
> ```

> [!IMPORTANT]
> In the default [docker-compose.yml](../docker-compose.yml), five variables (`RETROCACHE_LISTEN_ADDR`, `RETROCACHE_DB_PATH`, `RETROCACHE_MEDIA_DIR`, `RETROCACHE_MITM_CA_DIR`, and `RETROCACHE_LOG_FORMAT: "json"`) are set under `environment:`. In Docker Compose, `environment:` **overrides** `env_file:` (`.env`) — edit `docker-compose.yml` if you want to change any of those five values.

### Named Volumes vs. Host Bind Mounts

The default [docker-compose.yml](../docker-compose.yml) uses Docker named volumes (`retrocache_data:/data`, `retrocache_media:/media`), which inherit `65532:65532` ownership from the image's distroless `nonroot` directories and work out of the box.

If you prefer **host bind mounts**, you have two options:

1. **Keep the default distroless UID/GID (`65532:65532`)**:
   ```bash
   mkdir -p ./data ./media
   sudo chown -R 65532:65532 ./data ./media
   chmod 0644 ./config.yaml   # if mounting a custom config.yaml:ro
   ```
2. **Run as your host user** (e.g. `user: "1000:1000"` in `docker-compose.yml`) with host directories owned by `1000:1000`.

> [!WARNING]
> Only use `user: "1000:1000"` with `1000:1000`-owned **host bind mounts**. Pairing `user: "1000:1000"` with Docker named volumes fails with permission errors because named volumes are initialized from the image as `65532:65532`.

### Hardened Container Runtime & `/tmp` Sizing

The shipped [docker-compose.yml](../docker-compose.yml) runs with strict security defaults:

- `read_only: true` — root filesystem is immutable.
- `cap_drop: [ALL]` and `security_opt: [no-new-privileges:true]` — zero Linux capabilities.
- `stop_grace_period: 25s` — gives RetroCache's 15-second internal HTTP + MITM drain budget enough headroom to flush hit counters and close SQLite WAL cleanly.
- Native `HEALTHCHECK` invoking `/retrocache healthcheck` (probes `GET /v1/health` directly without requiring `curl` or `wget`).
- `tmpfs: [/tmp:size=512m,mode=1777,noexec,nosuid]` — writable temp directory used for SQLite temp files and CLI staging.

> [!IMPORTANT]
> **Size `/tmp` tmpfs for your largest CLI operation**, and always write outputs to a mounted volume under `read_only: true`:
> - `retrocache import launchbox --download` downloads `Metadata.zip` (up to `1 GiB` cap) into `/tmp`.
> - `retrocache snapshot export` writes `retrocache.db` via `VACUUM INTO` into `/tmp` and runs a second `VACUUM` on it, temporarily requiring **~2× your database size** in `/tmp`. Because it creates the temporary `.tar.zst` archive in `filepath.Dir(output)`, always pass `-o` pointing to a writable mount (e.g. `-o /data/backup.tar.zst`), never `/` or `./`.
> - `retrocache snapshot import` extracts `retrocache.db` **plus every media blob** (up to `512 MiB`/blob, `2 GiB` DB, `10 GiB` total) into `/tmp` before merging into MediaCAS. If you import media-bearing snapshots larger than `512 MiB` uncompressed, increase the `/tmp` tmpfs size (or bind-mount a temporary scratch directory at `/tmp`).

### Optional MITM Ports

MITM mode is **disabled by default** (`mitm.enabled: false`). If you enable it (see [Clients & MITM Proxy](./clients-and-mitm.md)), uncomment the ports you need in `docker-compose.yml`:

```yaml
ports:
  - "8080:8080"
  - "8888:8888"   # Mode 1: Explicit HTTP CONNECT proxy
  - "443:8443"    # Mode 2: DNS-override direct TLS listener (host 443 -> container 8443)
```

Mapping host port `443` to unprivileged container port `8443` keeps Mode 2 fully compatible with `cap_drop: [ALL]` and non-root execution.

---

## Native Go Binary & `systemd`

### Pre-Built Static Binaries (GitHub Releases)

Pre-built static `CGO_ENABLED=0` archives for `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, and `windows/amd64` (plus SHA-256 `checksums.txt`) are published on [GitHub Releases](https://github.com/ianperez/retrocache/releases):

```bash
# Example: download and verify Linux amd64 v0.1.0
VER=0.1.0
curl -fsSLO "https://github.com/ianperez/retrocache/releases/download/v${VER}/retrocache_${VER}_linux_amd64.tar.gz"
curl -fsSLO "https://github.com/ianperez/retrocache/releases/download/v${VER}/checksums.txt"

# Verify SHA-256 checksum (Linux)
sha256sum -c --ignore-missing checksums.txt
# On macOS:
# grep "retrocache_${VER}_darwin_arm64.tar.gz" checksums.txt | shasum -a 256 -c

# Optional: verify GitHub Artifact Attestation
gh attestation verify "retrocache_${VER}_linux_amd64.tar.gz" -R ianperez/retrocache

# Extract and run
tar -xzf "retrocache_${VER}_linux_amd64.tar.gz"
cd "retrocache_${VER}_linux_amd64"
cp config.example.yaml config.yaml
./retrocache serve --config config.yaml
```

### Build from Source

Requires **Go `1.26.6+`** (matching `go.mod`).

```bash
git clone https://github.com/ianperez/retrocache.git
cd retrocache
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ./retrocache ./cmd/retrocache

cp config.example.yaml config.yaml
./retrocache serve --config config.yaml
```

### Sample `systemd` Unit

Create a dedicated system user and data directories:

```bash
sudo useradd --system --home /var/lib/retrocache --shell /usr/sbin/nologin retrocache
sudo mkdir -p /etc/retrocache /var/lib/retrocache/data /var/lib/retrocache/media
sudo install -m 0755 ./retrocache /usr/local/bin/retrocache
sudo cp config.example.yaml /etc/retrocache/config.yaml
sudo chown -R retrocache:retrocache /var/lib/retrocache
sudo chown root:retrocache /etc/retrocache/config.yaml
sudo chmod 0640 /etc/retrocache/config.yaml
```

Save `/etc/systemd/system/retrocache.service`:

```ini
[Unit]
Description=RetroCache Metadata Caching Proxy
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=retrocache
Group=retrocache
WorkingDirectory=/var/lib/retrocache
EnvironmentFile=-/etc/retrocache/retrocache.env
ExecStart=/usr/local/bin/retrocache serve --config /etc/retrocache/config.yaml
Restart=on-failure
RestartSec=5s
TimeoutStopSec=25s

# Hardening
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/lib/retrocache/data /var/lib/retrocache/media

[Install]
WantedBy=multi-user.target
```

Enable and start:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now retrocache
sudo systemctl status retrocache
```

---

## Reverse Proxy Examples

When exposing RetroCache behind a reverse proxy for ScreenScraper `/api2/*` reverse-proxy clients or `/v1/*` frontends, RetroCache needs to know its external scheme and host so rewritten media URLs resolve properly:

- **Docker `.env`-only setups**: set `RETROCACHE_PUBLIC_BASE_URL="https://retrocache.example.com"` (recommended, because `server.trusted_proxies` is YAML-only).
- **YAML setups**: either set `server.public_base_url` explicitly, **or** list your reverse proxy's CIDR/IP in `server.trusted_proxies` (e.g. `["127.0.0.1/32", "::1/128"]`) so RetroCache trusts `X-Forwarded-Proto` and `X-Forwarded-Host`.

### Caddy (LAN-Only Example)

```caddyfile
retrocache.example.com {
    @lan remote_ip private_ranges
    handle @lan {
        reverse_proxy 127.0.0.1:8080
    }
    handle {
        respond "Forbidden" 403
    }
}
```

### Nginx

```nginx
server {
    listen 443 ssl http2;
    server_name retrocache.example.com;

    # ssl_certificate / ssl_certificate_key ...

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Host $host;
        proxy_buffering off; # allow smooth streaming of cached video previews
    }
}
```

### Traefik

```yaml
labels:
  - "traefik.enable=true"
  - "traefik.http.routers.retrocache.rule=Host(`retrocache.example.com`)"
  - "traefik.http.routers.retrocache.entrypoints=websecure"
  - "traefik.http.routers.retrocache.tls.certresolver=letsencrypt"
  - "traefik.http.services.retrocache.loadbalancer.server.port=8080"
```

---

## Upgrading & Backups

### Upgrading

RetroCache applies SQLite schema and Go data migrations automatically on startup (`schema_migrations`). To upgrade with Docker Compose:

```bash
docker compose pull
docker compose up -d
```

*(If building locally from source, run `git pull && docker compose up -d --build` after uncommenting `build:` in `docker-compose.yml`.)*

### Backups

> [!CAUTION]
> **Never copy `retrocache.db` alone while RetroCache is running.** RetroCache runs SQLite in WAL mode (`journal_mode=WAL`); copying the main `.db` file without stopping the service or atomically capturing `-wal`/`-shm` risks a corrupted or truncated backup.

Choose one of two safe backup methods:

1. **Online portable snapshot (zero downtime)**:
   ```bash
   # Personal backup including ScreenScraper/IGDB/SteamGridDB entries (NOT redistributable):
   docker compose exec retrocache /retrocache snapshot export \
     --include-restricted \
     -o /data/backups/retrocache-backup.tar.zst
   ```
   `snapshot export` uses SQLite's online `VACUUM INTO` API to produce a consistent database copy without stopping the server.
2. **Offline directory copy**:
   ```bash
   docker compose stop retrocache
   # Copy /data (including retrocache.db, -wal, -shm, and ca/) and /media
   docker compose start retrocache
   ```

> [!IMPORTANT]
> **Snapshots do not include the MITM Root CA** (`<ca_dir>/retrocache-ca.crt` and `retrocache-ca.key`). If you use MITM mode, back up `<ca_dir>` separately (keeping `retrocache-ca.key` at `0600`) so clients do not have to re-trust a new Root CA after a restore.

---

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `permission denied` opening `/data/retrocache.db` or `/media` in Docker | Host bind mounts owned by `root` or wrong UID, or `user: "1000:1000"` paired with named volumes | `sudo chown -R 65532:65532 ./data ./media` for default nonroot, or match `user:` to bind-mount owner (never pair custom `user:` with named volumes). |
| `no space left on device` during `snapshot export`, `snapshot import`, or `import launchbox --download` | `/tmp` tmpfs (`512m` default) is smaller than the staged operation | Increase `/tmp` tmpfs size (`~2×` DB size for export, `> uncompressed snapshot` for import, `>= 1 GiB` for LaunchBox download) or bind-mount a disk scratch dir at `/tmp`. |
| `read-only file system` when running `snapshot export -o out.tar.zst` | Output path resolves inside the read-only container rootfs | Pass a path inside a writable mount, e.g. `-o /data/out.tar.zst`. |
| Rewritten ScreenScraper media URLs point to `http://127.0.0.1:8080` behind Caddy/Nginx | `RETROCACHE_PUBLIC_BASE_URL` unset and proxy IP not in `server.trusted_proxies` | Set `RETROCACHE_PUBLIC_BASE_URL="https://retrocache.example.com"` (or add the proxy CIDR to `server.trusted_proxies` in YAML). |
| Secrets configured in `config.yaml` appear empty at runtime | `.env` has uncommented blank lines like `RETROCACHE_SCREENSCRAPER_DEVID=` | Comment out or remove unused keys from `.env`; see [Precedence & Loading Rules](./configuration.md#precedence--loading-rules). |
| Startup fails: `credential_mode "client_passthrough" requires server devid/devpassword` | `client_passthrough` still needs server credentials to re-fetch scrubbed cached media URLs on cache miss | Provide `screenscraper.devid` and `screenscraper.devpassword`, or keep `credential_mode: "server_preferred"`. |
