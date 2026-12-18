# Clients & Transparent HTTPS MITM Proxy

RetroCache supports both **native API clients** and **unmodified legacy scrapers** (ES-DE, Skyscraper, Skraper, Batocera, RetroBat) that hardcode `https://api.screenscraper.fr`.

- [Choosing an Integration Mode](#choosing-an-integration-mode)
- [Native ES-DE RetroCache Scraper](#native-es-de-retrocache-scraper)
- [Root CA Management & Client Trust](#root-ca-management--client-trust)
  - [Initializing & Downloading the Root CA](#initializing--downloading-the-root-ca)
  - [Installing `retrocache-ca.crt` on Clients](#installing-retrocache-cacrt-on-clients)
- [Mode 1 — Explicit HTTP `CONNECT` Proxy (`:8888`)](#mode-1--explicit-http-connect-proxy-8888)
- [Mode 2 — DNS-Override Direct TLS (`:8443` / Host `:443`)](#mode-2--dns-override-direct-tls-8443--host-443)
- [Endpoint Scope & Security Boundaries](#endpoint-scope--security-boundaries)
- [Troubleshooting](#troubleshooting)

---

## Choosing an Integration Mode

| Mode | Best For | Client Changes Required | Extra Infrastructure |
|---|---|---|---|
| **Native `/v1/*` REST API** | Native ES-DE integration (`feat/retrocache-scraper`), custom frontends, scripts, batch tools | Target `http(s)://<retrocache>/v1/...` | None |
| **Direct ScreenScraper Reverse Proxy** | Forked/configurable scrapers that allow a custom ScreenScraper base URL | Point API base URL to `http(s)://<retrocache>/api2` | None |
| **MITM Mode 1 (`CONNECT :8888`)** | Unmodified scrapers on PC, Linux, Steam Deck, macOS, Windows | Trust `retrocache-ca.crt` + set `HTTP_PROXY` & `HTTPS_PROXY` | None |
| **MITM Mode 2 (DNS-Override TLS `:8443`)** | Handhelds / consoles with no proxy settings | Trust `retrocache-ca.crt` | Pi-hole / AdGuard Home / router local DNS overrides + host port `443 -> 8443` |

> [!IMPORTANT]
> **MITM mode is disabled by default (`mitm.enabled: false`).** When disabled, no CA private key is created, no MITM ports are bound, and `GET /v1/ca.crt` returns `404`.

---

## Native ES-DE RetroCache Scraper

When running an ES-DE build with the native **RetroCache** scraper (`feat/retrocache-scraper`), you can scrape directly against RetroCache's `/v1/*` REST API over plain LAN HTTP or your own reverse-proxy HTTPS **without enabling MITM or installing a custom Root CA**.

### Configuration in ES-DE

1. Open **Main Menu → Scraper**.
2. Set **SCRAPE FROM** to **RETROCACHE**.
3. Open **ACCOUNT SETTINGS** and configure:
   - **RETROCACHE SERVER URL**: Base URL of your RetroCache instance (for example `http://192.168.1.40:8080` or `https://retrocache.example.com`). Trailing slashes are trimmed automatically.
   - **FETCH UPSTREAM ON CACHE MISS**:
     - **On (default)**: Passes `fetch=true` on automatic `/v1/games/lookup` misses and downloads missing enabled media types on demand for the accepted game via `/v1/games/{id}/media/{type}?region=...&fetch=true` (falling back through RetroCache's configured upstream providers: ScreenScraper, Hasheous, IGDB, SteamGridDB).
     - **Off (cache-only)**: Passes `fetch=false` and serves strictly from RetroCache's local SQLite catalog and MediaCAS blobs — zero upstream API calls or quota usage.
4. Select your systems and content types as usual (all ES-DE media slots and ratings are supported) and press **START**.

Equivalent `es_settings.xml` keys:

```xml
<string name="Scraper" value="retrocache" />
<string name="ScraperRetroCacheURL" value="http://192.168.1.40:8080" />
<bool name="ScraperRetroCacheFetchUpstream" value="true" />
```

### How It Works

- **Automatic mode**: Calculates the ROM MD5 hash (respecting ES-DE's `ScraperSearchFileHash` and max file size settings) and queries `GET /v1/games/lookup?system=...&md5=...&filename=...&size=...&allow_filename_fallback=true&fetch=...`. Exact hash matches (`X-RetroCache-Match: md5|sha1|crc32`) are marked as verified hash hits; if lookup returns `404`, ES-DE automatically falls back to `GET /v1/games/search?q=...&system=...&limit=7&include_media=true` (expanding arcade MAME short names via `mamenames.xml`).
- **Interactive / Refine Search mode**: Queries `GET /v1/games/search?q=...&system=...&limit=7&include_media=true` and previews **cached-only** thumbnails so scrolling through candidates never triggers upstream fetch storms. On-demand `?fetch=true` media downloads only occur after you accept a game.
- **Progress & Quota Display**: Displays `RETROCACHE: HIT` / `SYNTHETIC` / `MISS` (plus upstream `used/max` counters when ScreenScraper quota data is present) and surfaces `503` `X-RetroCache-Error: quota_exceeded` cleanly as a quota-reached pause.

---

## Root CA Management & Client Trust

### Initializing & Downloading the Root CA

RetroCache automatically generates an **ECDSA P-256** Root CA (`retrocache-ca.crt` with `0644` permissions and `retrocache-ca.key` with `0600` permissions) in `mitm.ca_dir` on first startup with `mitm.enabled: true` — or you can pre-initialize and inspect it offline without opening SQLite:

```bash
# Pre-initialize (or load existing) Root CA (config-only, never touches SQLite)
retrocache ca init

# Print subject, SHA-256 fingerprint, validity window, paths, and intercept_domains (read-only)
retrocache ca info

# Export public PEM to stdout or a file (read-only)
retrocache ca export -o retrocache-ca.crt
```

Once RetroCache is running with `mitm.enabled: true`, clients on your LAN can also fetch the public Root CA PEM directly over HTTP:

```bash
curl -fsSL http://<retrocache-host>:8080/v1/ca.crt -o retrocache-ca.crt
```

(`GET /v1/ca.crt` serves the public PEM from memory with `Cache-Control: no-store` and `X-Content-Type-Options: nosniff`.)

**CA Lifecycle & Safety Details:**
- **Root CA**: ECDSA P-256, 10-year validity (backdated 24h for handheld clock skew), `MaxPathLenZero: true` (cannot sign intermediate CAs), RFC 7093 SHA-256[:20] `SubjectKeyId`.
- **Partial-state protection**: If only one of `retrocache-ca.crt` or `retrocache-ca.key` exists in `ca_dir`, RetroCache fails fast instead of silently regenerating a new CA that would break existing clients.
- **Leaf certificates**: Minted on demand in memory (`singleflight`-coalesced), 30-day validity (backdated 12h), auto-renewed `<24h` before expiry, strictly limited to exact hostnames in `mitm.intercept_domains`.

### Installing `retrocache-ca.crt` on Clients

- **Debian / Ubuntu / Mint**:
  ```bash
  sudo cp retrocache-ca.crt /usr/local/share/ca-certificates/retrocache-ca.crt
  sudo update-ca-certificates
  ```
- **Arch Linux / SteamOS**:
  ```bash
  sudo trust anchor --store retrocache-ca.crt
  ```
  > [!TIP]
  > **Flatpak ES-DE (Steam Deck / Linux)**: Flatpak sandboxes do not always inherit host-installed CA anchors. Prefer setting `SSL_CERT_FILE` via Flatseal or `flatpak override --user --env=SSL_CERT_FILE=/path/to/retrocache-ca.crt org.es_de.frontend` (pointing to a combined CA bundle containing system CAs + `retrocache-ca.crt` if the app also contacts other HTTPS hosts).
- **Batocera / Linux Handhelds**:
  Install into `/etc/ssl/certs/` (or append to the distro CA bundle), then run `batocera-save-overlay` so the trust change persists across reboots.
- **Windows (Skraper / RetroBat / ES-DE)**:
  - For Windows / .NET apps (e.g. **Skraper**): double-click `retrocache-ca.crt` → **Install Certificate** → **Local Machine** (or Current User) → **Place all certificates in the following store** → **Trusted Root Certification Authorities** (or `certutil -addstore -f "ROOT" retrocache-ca.crt` in an elevated prompt).
  - For bundled `libcurl` / OpenSSL builds (e.g. **ES-DE** on Windows): also set `CURL_CA_BUNDLE` or `SSL_CERT_FILE` if the app ships its own `cacert.pem` instead of reading the Windows Certificate Store.
- **macOS**:
  ```bash
  sudo security add-trusted-cert -d -r trustRoot \
    -k /Library/Keychains/System.keychain retrocache-ca.crt
  ```
- **Android**:
  Copy `retrocache-ca.crt` to device storage → **Settings → Security → Encryption & credentials → Install a certificate → CA certificate**. *(Note: Android apps targeting API 24+ only trust user CAs if configured in their `network_security_config.xml`.)*
- **Single-process / curl verification (zero OS changes)**:
  ```bash
  curl --cacert retrocache-ca.crt --proxy http://<retrocache-host>:8888 \
    "https://api.screenscraper.fr/api2/ssuserInfos.php?output=json"
  ```

---

## Mode 1 — Explicit HTTP `CONNECT` Proxy (`:8888`)

Mode 1 requires **no DNS changes** and is the easiest option for PCs, laptops, and Steam Deck.

1. Enable MITM in RetroCache (`RETROCACHE_MITM_ENABLED=true`; optionally disable Mode 2 with `RETROCACHE_MITM_DNS_TLS_LISTEN_ADDR=off`) and expose port `8888`.
2. Launch your scraper with **both** `HTTP_PROXY` and `HTTPS_PROXY` set so both HTTPS API calls and any legacy HTTP media links route through RetroCache:
   ```bash
   HTTP_PROXY=http://<retrocache-host>:8888 \
   HTTPS_PROXY=http://<retrocache-host>:8888 \
   es-de
   ```
   *(For Skyscraper, RetroBat, or Skraper on Windows/Linux, set the same `HTTP_PROXY` / `HTTPS_PROXY` environment variables or system/app proxy settings.)*

**Mode 1 Protocol Rules:**
- **`CONNECT` tunnels** are restricted strictly to **port `443`** and use **HTTP/1.1** (`h2` disabled on the proxy hop). Requests with bodies or non-443 ports are rejected (`400` / `403`).
- **Plain `HTTP_PROXY` requests** are restricted strictly to **port `80`** and **`mitm.intercept_domains` only** (never passed through to arbitrary hosts).
- **Closed by default (`mitm.allow_passthrough: false`)**: `CONNECT` to any domain outside `mitm.intercept_domains` immediately returns **`403 Forbidden`** so RetroCache never acts as an open proxy.
- **Optional passthrough (`mitm.allow_passthrough: true`)**: If a scraper also contacts another HTTPS API (e.g. TheGamesDB or SteamGridDB) through the same system proxy, opting into passthrough tunnels non-intercepted port-443 hosts **raw (uninspected, never MITM'd)** with strict SSRF protection blocking loopback, RFC 1918 private networks, link-local / cloud metadata (`169.254.0.0/16`), CGNAT (`100.64.0.0/10`), zoned IPv6 (`fe80::1%eth0`), and all special-use ranges (`403 Forbidden`).

---

## Mode 2 — DNS-Override Direct TLS (`:8443` / Host `:443`)

Mode 2 is designed for handhelds and consoles that lack proxy configuration.

1. **Set `mitm.upstream_dns`** in RetroCache (e.g. `RETROCACHE_MITM_UPSTREAM_DNS="1.1.1.1:53"` or `"[2606:4700:4700::1111]:53"`). This makes RetroCache resolve `screenscraper.fr` directly via an external DNS server, bypassing your LAN DNS override so RetroCache never connects to itself.
2. **Expose container `:8443` on host port `443`** (`ports: ["443:8443"]` in Docker Compose — compatible with `cap_drop: [ALL]`), or bind `dns_tls_listen_addr: ":443"` directly if running natively with `CAP_NET_BIND_SERVICE`.
3. **Create local DNS overrides** in Pi-hole, AdGuard Home, or your router pointing all 6 default ScreenScraper domains to your RetroCache LAN IP:
   - `api.screenscraper.fr`
   - `www.screenscraper.fr`
   - `neoclone.screenscraper.fr`
   - `media.screenscraper.fr`
   - `medias.screenscraper.fr`
   - `screenscraper.fr`
4. **Verify from a client**:
   ```bash
   curl --resolve api.screenscraper.fr:443:<retrocache-ip> \
     --cacert retrocache-ca.crt \
     "https://api.screenscraper.fr/api2/ssuserInfos.php?output=json"
   ```

**Mode 2 Protocol Details:**
- Negotiates **HTTP/2 (`h2`) and HTTP/1.1** via `ServeTLS`.
- **Strictly requires TLS SNI** and exact agreement between normalized TLS SNI and HTTP `Host` (both must be in `mitm.intercept_domains`). By contrast, Mode 1 falls back to the `CONNECT` target host if a legacy client omits SNI, while still enforcing `Host == CONNECT target`.
- **Why no port-80 listener is needed**: Whenever RetroCache serves a cached or synthesized ScreenScraper response in MITM mode, it automatically upgrades `http://*.screenscraper.fr` media links to `https://` (stripping `:80`) and rewrites any unlisted ScreenScraper subdomains to the active intercepted host.
- **DNS Loop Protection**: When `mitm.enabled: true`, RetroCache stamps `X-RetroCache-Hop: 1` on its own outbound ScreenScraper requests. If a misconfigured DNS override causes RetroCache to hit its own MITM listener, the dispatcher immediately aborts the loop with **`508 Loop Detected`**.

---

## Endpoint Scope & Security Boundaries

MITM listeners (`:8888` and `:8443`) **strictly isolate** intercepted traffic:

- **Served routes**: Only the **13 core ScreenScraper `/api2/*.php` endpoints** (`jeuInfos.php`, `ssuserInfos.php`, `jeuRecherche.php`, `systemesListe.php`, `genresListe.php`, `regionsListe.php`, `languesListe.php`, `mediasJeuListe.php`, `mediaJeu.php`, `mediaVideoJeu.php`, `mediasJeu.php`, `mediaSysteme.php`, `mediaVideoSysteme.php`) plus `/medias/{path...}`.
- **Route isolation**: All other paths — including `/`, `/assets/*`, `/v1/*`, and `/v1/admin/*` — return **`404 Not Found`** on MITM listeners.
- **Unspoofable MITM context**: MITM mode is propagated via an internal typed `context.Context` key (never via HTTP headers), so requests to port `:8080` cannot spoof MITM URL rewriting.
- **Header hygiene**: `Proxy-*` (including `Proxy-Authorization`, never logged) and `Connection`-nominated hop-by-hop headers are stripped before dispatch.

---

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `HTTP 508 Loop Detected` on MITM requests | RetroCache's outbound ScreenScraper request routed back into its own MITM listener (DNS override or `HTTPS_PROXY` env var set on RetroCache itself) | Set `mitm.upstream_dns: "1.1.1.1:53"` and ensure `HTTP_PROXY`/`HTTPS_PROXY` are **not** set in RetroCache's own environment. |
| `HTTP 403 Forbidden` from Mode 1 proxy (`:8888`) | Client connected to a non-ScreenScraper host with `mitm.allow_passthrough: false`, used a non-443 port, or targeted a private/loopback IP | Add a `NO_PROXY` list on the client or opt into `mitm.allow_passthrough: true` (port 443 public IPs only). |
| SSL certificate verify failed on Linux / Flatpak / Batocera / Windows | Client app uses its own CA bundle or didn't pick up the system store | On Flatpak ES-DE set `SSL_CERT_FILE`; on Batocera run `batocera-save-overlay`; on Windows verify both Windows Root store (Skraper/.NET) and `CURL_CA_BUNDLE` (ES-DE/libcurl). |
| Pre-warmed DAT-only games still hit ScreenScraper online instead of returning `SYNTHETIC` | `screenscraper.prefer_prewarm_require_media` defaults to `true` so barebones entries without cached artwork still fetch media when online | Import media first (e.g. `import esde` or `snapshot import`), or set `RETROCACHE_SCREENSCRAPER_PREFER_PREWARM_REQUIRE_MEDIA=false` if you prefer metadata-only synthesis. |
| Startup fails with `partial MITM CA state` | Only one of `retrocache-ca.crt` or `retrocache-ca.key` exists in `mitm.ca_dir` | Restore the missing file from backup, or remove both files to generate a fresh Root CA (clients will need to re-trust the new CA). |
