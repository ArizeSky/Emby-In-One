# Emby-In-One

> **Current stable: V1.4.4** | **Latest preview: V1.4.5-rc1**

[![License: GPL v3](https://img.shields.io/github/license/ArizeSky/Emby-In-One?color=blue)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27.5+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![SQLite](https://img.shields.io/badge/SQLite-3-003B57?logo=sqlite&logoColor=white)](https://www.sqlite.org/)
[![Docker](https://img.shields.io/badge/Docker-20.10+-2496ED?logo=docker&logoColor=white)](https://www.docker.com/)
[![GitHub Release](https://img.shields.io/github/v/release/ArizeSky/Emby-In-One?color=green)](https://github.com/ArizeSky/Emby-In-One/releases)
[![GitHub Stars](https://img.shields.io/github/stars/ArizeSky/Emby-In-One?style=social)](https://github.com/ArizeSky/Emby-In-One)

[Docker operations](DOCKER_EN.md) | [Changelog](Update.md) | [中文文档](README.md) | [Security Policy](SECURITY.md) | [V1.2.1 Legacy Docs](README_V1.2.1.md) | [GitHub](https://github.com/ArizeSky/Emby-In-One)

Based on Go language, it implements a multi-server Emby aggregation proxy — merges media libraries from multiple upstream Emby servers into a single unified endpoint accessible by any standard Emby client. Supports multi-user management, independent watch history, UA spoofing, concurrent playback limits, and role-based access control.

## Table of Contents

- [Preview](#preview)
- [Features Overview](#features-overview)
- [Quick Installation](#quick-installation)
- [Reverse Proxy (Nginx)](#reverse-proxy-nginx)
- [System Requirements](#system-requirements)
- [Configuration Reference](#configuration-reference)
- [Multi-User Management](#multi-user-management)
- [Advanced Config & Core Principles](#advanced-config--core-principles)
- [Health Check](#health-check)
- [Security Hardening](#security-hardening)
- [Logging System](#logging-system)
- [Admin Panel](#admin-panel)
- [SSH Management Menu](#ssh-management-menu)
- [Data Directory Description](#data-directory-description)
- [Backup and Restore](#backup-and-restore)
- [FAQ](#faq)
- [Disclaimer](#disclaimer)
- [Project Architecture](#project-architecture-developer-reference)
- [Star History](#star-history)
- [License](#license)

## Preview

![Preview 1](https://cdn.nodeimage.com/i/D293pIQcFNx4gXkfskPbnXFzmgCQ1JPx.webp)
![Preview 2](https://cdn.nodeimage.com/i/iDAXrYaIXdm9efhwl2BtqJjRUmGfTSKU.webp)
![Preview 3](https://cdn.nodeimage.com/i/K4jhTTMjv8rkHYiPNbXKUC0kXIzAXgq0.webp)
![Preview 4](https://cdn.nodeimage.com/i/jCilzHTw7vzRJYaQFtbvd8ZOEaTxZvk6.webp)

> Image hosting provided by [NodeImage](https://www.nodeimage.com), thanks for the support.

---

## Features Overview

> Current stable is V1.4.4; this guide also covers the latest V1.4.5-rc1 changes. See the [changelog](Update.md) for per-version differences.

**Aggregation and proxying**

- **Multi-server aggregation** — Queries several Emby upstreams at once and merges libraries and search results, so a slow server does not hold up the rest; when an upstream goes offline, another online copy is used automatically.
- **Smart deduplication** — The same movie or series appears once, keeps every source version, and shows metadata chosen by priority.
- **Playback relay** — Media is relayed through this site by default, with HLS and Range support; STRM external links can be handed straight to the player, and direct playback can be enabled per upstream. See [Playback Mode Explained](#playback-mode-explained).
- **Client identity** — Talks to upstreams with the identity of the admin's real client, or a custom identity per upstream; upstreams are not logged in before an identity is captured, so no phantom devices appear.
- **Proxy pool** — Each upstream can use its own HTTP/HTTPS proxy, with a one-click connectivity test; when its proxy is unusable, that upstream stays offline instead of connecting directly.
- **Stable sessions** — Logins to this site do not expire from inactivity, and expired upstream tokens are renewed automatically.

**Multiple users**

- **Independent accounts** — Regular users have their own watch progress, played state, favorites, Continue Watching and Next Up. See [Independent Watch History](#independent-watch-history).
- **Permissions and limits** — Assign accessible upstreams, a parental rating cap and hidden home libraries per user; cap concurrent playback per upstream.
- **Emby client compatibility** — Standard Emby clients connect directly; played state, progress, Continue Watching and home settings follow each user's own records.

**Built-in Web client**

- **Browsing and interface** — Browse libraries, search, favorite and resume in the browser; the cinema-style interface tints pages from the artwork, uses Logo titles (switchable to text titles) and landscape Continue Watching cards; light/dark themes and theme packages, a bottom tab bar on phones, and installation as a desktop app (PWA).
- **Playback** — Source versions, audio tracks and text / ASS / PGS subtitles; subtitle timing offset, styling and local import; chapters, skip intro/credits and a next-episode countdown; playback speed, picture-in-picture and a playback info panel.
- **Episode switching** — The player reuses the episode list within a series. Outside watch rooms, it briefly caches details for the next episode when the list is complete and the next episode is clear. Video loading starts only when you switch. If the details page reports missing versions, choose Retry to wait for slower sources.
- **External players** — Create a short-lived single-file link, or open IINA, Infuse, VLC, PotPlayer, MPV and other local players in one click.
- **Watch together and playlists** — Optional synchronized watch rooms; personal playlists mixing items from several upstreams, plus shared collections.

**Operations**

- **Admin panel and SSH menu** — Manage upstreams, users and settings from the Web admin panel or the SSH menu, for binary and Docker deployments; the Release installer backs up before upgrading and restores automatically if the new version fails to start.
- **Real-time performance and low-resource mode** — The overview page tracks CPU, memory, active requests and forwarded media traffic over the last 5 minutes; a low-resource mode for 1–2 core, 1–2 GB RAM hosts can be enabled and restarted from the panel.
- **Series repair and ID reset** — Re-resolve individual mis-merged or missing-source series, or back up and reset all ID mappings while migrating favorites, watch progress and local lists.
- **Dynamic log level** — Switch the log level live in the admin panel (takes effect immediately, restored on restart), with filtering, download and clearing.
- **Backup and restore** — Back up configuration, users and watch history from the admin panel, manually or on a schedule, to a local directory, S3-compatible storage and WebDAV, with encryption and one-click restore. See [Backup and Restore](#backup-and-restore).

---

## Quick Installation

Choose one route. For an existing deployment, check its directory and ports first; never let two instances share writable configuration or data.

| Installation method | Use case | Local compilation required? |
| --- | --- | --- |
| **Method 1: Release binary (primary recommendation)** | Standard Linux deployment managed by systemd | No |
| **Method 2: Prebuilt Docker image** | Container-based deployment and management | No |
| **Method 3: Docker source build** | Code changes or custom image builds | Yes |
| **Method 4: Run Go source** | Development and debugging | Yes |

> **Version selection:** The current stable release is **V1.4.4**. The binary installer defaults to the latest stable Release; select other versions explicitly. See the [changelog](Update.md) for parental-control limitations.

### Method 1: Release Binary One-Click Install (Primary Recommendation)

Downloads the precompiled binary for your CPU architecture; no Go build environment is needed.

```bash
curl -fsSL -o release-install.sh https://raw.githubusercontent.com/ArizeSky/Emby-In-One/main/release-install.sh
sudo bash release-install.sh
```

To install or upgrade to a specific version:

```bash
sudo bash release-install.sh V1.4.4
```

The script initializes `/opt/emby-in-one/{config,data,log}`, generates a random administrator password, and installs a systemd service. Save the initial password shown in the terminal and follow the installation output to access the admin panel. Once the management script is installed, open the SSH menu with `sudo emby-in-one`.

On upgrade, the Release installer first confirms the old service stopped, then backs up the effective configuration and data (including the SQLite WAL/SHM files). If the new version fails its startup check, the installer stops it first and restores the previous version and backup.

> The historical official V1.4.3 binary reports `dev` through `--version`; this does not mean the development branch was installed.

### Method 2: Prebuilt Docker Image (No Local Compilation)

**`ghcr.io/arizesky/emby-in-one:v1.4.4`** ships with the V1.4.4 Release for **linux/amd64 and linux/arm64**; Docker selects the matching architecture automatically. See the [Docker guide](DOCKER_EN.md) for the pinned digest and how to verify it.

Get the current repository's installation tools and explicitly select image mode:

```bash
git clone https://github.com/ArizeSky/Emby-In-One.git
cd Emby-In-One

sudo bash install.sh \
  --mode image \
  --image ghcr.io/arizesky/emby-in-one:v1.4.4
```

This route only pulls the prebuilt image and **does not compile the project source**. The installer resolves and pins the image digest; subsequent updates stay on the image route.

- Default deployment directory: `/opt/emby-in-one`
- Default listener: `127.0.0.1:8096`, not directly exposed to the Internet
- Administrator username: `admin`
- Initial random password: saved in `.eio-initial-password` in the deployment directory, readable only by root and not printed to installation logs

Read the initial password and check service status:

```bash
sudo cat /opt/emby-in-one/.eio-initial-password
sudo bash /opt/emby-in-one/eio-docker.sh status
```

> `latest` points to the current stable release; pin a version or digest when deploying. See [Docker deployment and operations](DOCKER_EN.md) for manual Compose, digest pinning, updates and recovery.

### Method 3: Docker Source Build (For Developers)

Use the complete project source when changing code or building a custom image:

```bash
git clone https://github.com/ArizeSky/Emby-In-One.git
cd Emby-In-One

sudo bash install.sh --mode source
```

This route compiles on the local machine. Allow enough build resources and access to base images and dependency repositories. Ordinary source builds default to `dev`, not an official Release identity.

> If you only want to run the project, prefer Method 1 or Method 2. See [Docker deployment and operations](DOCKER_EN.md) for manual builds and Compose configuration.

### Method 4: Run Go Source (For Developers)

Requires Go 1.27.5+ and a C toolchain for SQLite's CGO support (on Debian/Ubuntu, install the C toolchain with `sudo apt install build-essential`).

Docker source builds use Go from the builder image. For direct builds, an older Go installation can download the required toolchain with `GOTOOLCHAIN=auto`. If offline or the download fails, install Go 1.27.5 or later first and verify with `go version` in the project directory.

```bash
mkdir -p config data
# Create config/config.yaml using the Configuration Reference below
go run ./cmd/emby-in-one
```

### Access After Installation

- **Site home:** `/` opens the Web client or the admin panel. Emby clients connect to the site base URL.
- **Admin panel:** `/admin/`, using an administrator account.
- **Web client:** `/web/`, using a regular user created by the administrator. Administrator accounts cannot sign in to the Web client.
- **Web appearance:** light/dark/system modes, dark by default; the player stays dark. Administrators can install, update, enable/disable, set defaults and preview theme packages (a single ZIP upload, up to 1.5 MiB). Packages allow only restricted colors, radius, density and PNG/JPEG assets, never executable code. Signed-in preferences are saved to the account and read on login/refresh across devices; anonymous preferences stay browser-local. See the [theme package guide](docs/web-theme-format.md).
- **Player theme v2:** configure played, buffered, track and thumb colors while retaining v1 compatibility. See the [v2 format guide](docs/web-theme-format-v2.md) and [complete example](docs/theme-example-v2/).
- **Experimental large cache:** enable `playback.dualCache` in the admin global settings; disabled by default and limited to eligible MSE on-demand playback. HLS, non-MSE paths and audio-only containers are outside full admission coverage. H.264/HEVC in TS is supported (HEVC depends on the browser's MSE support). Media the strict plan cannot yet account for (such as a TS whose codec parameters change mid-stream) automatically replays the same direct stream on ordinary MSE, and the playback information panel shows "not enabled" with the reason. The 300MB budget excludes internal browser SourceBuffer memory; 120 seconds is a ceiling, not a guarantee.
- **Watch Together (optional):** set `watchParty: true` under `playback` in `config.yaml` to enable it (off by default). Rooms live in memory only and must be recreated after a restart.
- **Emby clients:** use the address through which you actually expose the service.

Managed Docker installs listen only on localhost by default. For initial remote access, create an SSH tunnel from your own computer:

```bash
ssh -L 18096:127.0.0.1:8096 user@server-ip
```

Then open `http://127.0.0.1:18096/admin/`. Binary deployments listen on port `8096` by default and can also be accessed through an SSH tunnel.

For regular use, expose the service through an [HTTPS reverse proxy](#reverse-proxy-nginx). A managed Docker install can listen on all IPv4 interfaces with `--bind 0.0.0.0`, with your own access controls; a manual Compose setup can set the host address and port with `EIO_BIND_ADDRESS` and `EIO_HTTP_PORT`. Do not expose the admin panel without protection.

> For legacy Node.js V1.2.1 installation and usage, see the [legacy documentation](README_V1.2.1.md). The repository's `legacy/` directory is reference-only and is not part of Go builds or installation.

---

### URL Credential Policy

- **API requests** prefer the `X-Emby-Token` header; the `api_key` query parameter is kept only for Emby client compatibility and is never echoed in server logs, error responses, or redirects.
- **Direct browser element URLs (images, subtitles, etc.)** use the `api_key` query parameter because browser elements cannot attach custom headers; they grant access only to resources visible to that account.
- **Playback credentials**: Web playback capabilities are bound to the negotiated stream URL and work via either `api_key` or an auth header. External-player links activate on the first successful fetch and remain valid for that file until they expire or are revoked.
- Reverse proxies, CDNs and access logs sit outside this boundary: sanitize query strings as described under "Credentials in access logs" below.

## Reverse Proxy (Nginx)

This project itself listens on `8096` (HTTP). In production, place it behind Nginx and let Nginx terminate TLS and forward. Below is a complete, ready-to-use configuration.

### 1. Enable `trustProxy` in the backend first

With `server.trustProxy: true`, login rate limiting prefers `X-Real-IP` and otherwise takes the first entry of `X-Forwarded-For`; `/System/Info/Public` also uses `X-Forwarded-Proto` and `X-Forwarded-Host`. When it is off, rate limiting uses the TCP peer address and the advertised address uses the received `Host` and the backend connection scheme.

`config/config.yaml`:

```yaml
server:
  port: 8096
  trustProxy: true
```

> Security prerequisite: enable `trustProxy` only when "the backend can be reached solely by your own Nginx". If `8096` is exposed directly to the public internet, anyone can forge `X-Real-IP` to bypass login rate limiting.

### 2. Nginx configuration

`/etc/nginx/conf.d/emby-in-one.conf` (in the `http {}` context, which `conf.d` is by default):

```nginx
upstream emby_in_one {
    server 127.0.0.1:8096;
    keepalive 32;
}

# HTTP -> HTTPS
server {
    listen 80;
    listen [::]:80;
    server_name media.example.com;
    return 301 https://$host$request_uri;
}

server {
    listen 443 ssl;
    listen [::]:443 ssl;
    http2 on;                    # nginx < 1.25.1: change to: listen 443 ssl http2;
    server_name media.example.com;

    ssl_certificate     /etc/letsencrypt/live/media.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/media.example.com/privkey.pem;
    ssl_protocols       TLSv1.2 TLSv1.3;
    ssl_ciphers         HIGH:!aNULL:!MD5;
    ssl_session_cache   shared:SSL:10m;

    # HSTS only once the site is reliably HTTPS; validate with max-age=300 first.
    # While set, browsers hard-fail if the domain stops serving valid HTTPS.
    # add_header Strict-Transport-Security "max-age=300" always;

    # Request body: the backend itself limits API requests to 2 MiB; leave headroom so Nginx does not return 413 first
    client_max_body_size 16m;
    # Emby token / UA headers are long
    large_client_header_buffers 4 16k;

    # ---- Forward to Emby-In-One ----
    proxy_http_version 1.1;
    proxy_set_header Host              $host;
    proxy_set_header X-Real-IP         $remote_addr;
    proxy_set_header X-Forwarded-For   $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-Host  $host;
    # Empty Connection enables upstream keepalive (backend has no WebSocket, no Upgrade needed)
    proxy_set_header Connection        "";

    # Long playback: relax timeouts
    proxy_connect_timeout 60s;
    proxy_send_timeout    3600s;
    proxy_read_timeout    3600s;
    send_timeout          3600s;

    # Do not buffer or spool media streams: send as received, ensuring seek and long playback
    proxy_buffering         off;
    proxy_request_buffering off;
    proxy_max_temp_file_size 0;

    # Pass through Range / If-Range (Nginx forwards client headers by default; written out explicitly for clarity)
    proxy_set_header Range    $http_range;
    proxy_set_header If-Range $http_if_range;

    # ⚠ Never hide the following response headers the backend sets for /web/, or the WASM player's
    #   SharedArrayBuffer (multi-threaded decoding) will break:
    #     Cross-Origin-Opener-Policy: same-origin
    #     Cross-Origin-Embedder-Policy: require-corp
    #   Do not configure proxy_hide_header Cross-Origin-*.

    location / {
        proxy_pass http://emby_in_one;
    }
}
```

Replace `media.example.com` and the certificate paths, then reload:

```bash
sudo nginx -t && sudo systemctl reload nginx
```

Then visit `https://media.example.com/web` (Web client) and `https://media.example.com/admin` (admin panel).

### 3. Key points

- **HTTPS is required**: the `/web` player relies on `SharedArrayBuffer`, which is only available in a secure context (HTTPS or localhost); a plain HTTP deployment degrades WASM multi-threaded decoding.
- **Do not strip COOP/COEP**: these two headers are set by the backend for `/web/` and are a prerequisite for `SharedArrayBuffer`; Nginx passes them through by default — just do not add `proxy_hide_header`.
- **Streaming must disable buffering**: `proxy_buffering off` + a large `proxy_read_timeout` keep HLS/large direct files flowing as received, so seeking and long playback are not interrupted.
- **`trustProxy` and rate limiting**: when enabled, login rate limiting is computed from the real client IP; when disabled, all requests through Nginx share a single IP quota.
- **WebSocket**: the backend currently does not implement WebSocket, so real-time push / remote-control features degrade for Emby clients through this proxy; no extra Upgrade configuration is needed on the Nginx side.
- **HTTP only (no TLS)**: if you really want no TLS, remove the 80→443 redirect, change the `listen 443 ssl...` server block to `listen 80;` and drop the `ssl_*` directives; but you lose WASM multi-threading (see above).
- **HSTS**: once the domain and certificate can serve HTTPS long term, uncomment the HSTS directive in the example. Validate with `max-age=300` first.
- **Credentials in access logs**: ordinary API tokens use request headers; image/subtitle/playback element URLs use Emby-compatible `api_key` query parameters, and external-player tickets / strict playback capabilities are short-lived URL credentials. If your reverse proxy logs full query strings, redact `api_key`, `X-Emby-Token`, and playback ticket parameters (for example by omitting query parameters from Nginx's `log_format`).

---

## System Requirements

**Release Binary Deployment (Recommended):**
- Linux with systemd: amd64, arm64, ARMv7, mips, mipsle, riscv64.
- No Go compilation environment needed, directly run pre-compiled binaries

**Docker Deployment:**
- Docker 20.10+, Docker Compose v2; published images target linux/amd64 and linux/arm64
- Pulling needs no Go/C toolchain; local builds need extra CPU/RAM and access to base images/package repositories, separate from runtime requirements
- Linux: Debian 11/12/13, Ubuntu 22/24 (recommended), other distros need self-verification
- The managed installers require Linux and root. Windows and macOS can run Compose manually with Docker Desktop for development and testing.

**Go Source Build:**
- Go 1.27.5+
- C Toolchain (CGO used for SQLite): Debian/Ubuntu run `apt install build-essential`

---

## Configuration Reference

The config file is usually `config/config.yaml`. The program checks `/app/config/config.yaml`, `config/config.yaml`, `config.yaml`, `../config/config.yaml` and `../config.yaml` in that order and uses the first file that exists.

```yaml
# dataDir: "/opt/emby-in-one/data"    # Runtime data directory (top-level key; defaults are in "Data Directory" below)

server:
  port: 8096
  name: "Emby-In-One"        # Example name; the backend uses "Emby In One" when omitted
  # id: Auto-generated on first boot, do not modify manually
  resourceProfile: standard
  # trustProxy: true        # Set to true when behind a reverse proxy (see below)

admin:
  username: "admin"
  password: "your-strong-password"    # A plaintext password is hashed with scrypt at startup

playback:
  mode: "proxy"          # Only "proxy"; direct playback is set per upstream
  dualCache: false       # Web large cache (in testing): true enables the 300MB / 120-second large cache with active strict-MSE filling and replenishment; off keeps the mature default behaviour with only ~2s of buffering, which demands a stronger network; default off
  watchParty: false      # EIO web watch party: true enables room creation/joining and synchronized controls; default off

timeouts:
  api: 30000             # Single upstream API request timeout (ms)
  global: 15000          # Aggregation request max total timeout — waiting for all servers (ms)
  login: 30000           # Upstream login timeout (ms) — applies to login and API-key validation; exceeding it fails the login
  healthCheck: 30000     # Health check timeout (ms) — applies to reconnect probes of offline servers
  healthInterval: 60000  # Health check interval (ms)
  retryJitterPercent: 30  # Retry jitter percentage, 0–50, 0 disables jitter
  searchGracePeriod: 3000     # Grace period for search and PlaybackInfo aggregation — wait for other servers after the first usable result (ms), 0 waits for all servers
  metadataGracePeriod: 3000   # Item detail (metadata) grace period — wait for versions from other servers after the first usable one (ms), 0 waits for all servers
  latestGracePeriod: 0        # "Latest Added" grace period — 0 means wait for all servers (ms)
  streamIdle: 0               # Idle bound for one upstream media read (ms); 0 disables it and slow reads are unaffected

proxies: []
  # - id: "abc123"
  #   name: "Japan Proxy"
  #   url: "http://user:pass@ip:port"

upstream:
  - name: "Server A"
    url: "https://emby-a.example.com"
    username: "user"
    password: "pass"

  - name: "Server B"
    url: "https://emby-b.example.com"
    apiKey: "your-api-key"
    playbackMode: "proxy"                      # "proxy" or "direct" (see Playback Mode Explained)
    spoofClient: "passthrough"                  # passthrough | custom | resident
    streamingUrls: ["https://cdn.example.com", "https://backup.example.com"]   # Streaming lines, ordered; the first is primary. A single line can use streamingUrl.
    followRedirects: true                      # Follow upstream redirects; on by default
    directRedirect: false                      # In proxy mode, hand eligible external playback redirects to the client; off by default
    directImages: false                        # In direct mode, 302-redirect images for admins and authorized users to the upstream; off by default
    proxyId: null                              # Associate with proxy ID from proxy pool
    priorityMetadata: false                    # Prefer using this server's metadata when merging
    aggregationDisabled: false                 # Set true to exclude from content aggregation while keeping config and health checks
    pagedScan: false                           # Use narrow-window paged scans for modified upstreams that reject Limit=5000; off by default
    maxConcurrent: 3                           # Max concurrent playbacks, 0 means unlimited (affects regular users only)

  - name: "Server C (custom spoof example)"
    url: "https://emby-c.example.com"
    apiKey: "your-api-key"
    spoofClient: "custom"
    customUserAgent: "MyClient/1.0 (Windows; Win64; x64)"
    customClient: "MyClient"
    customClientVersion: "1.0.0"
    customDeviceName: "My Device"
    customDeviceId: "your-custom-device-id"
```

Settings saved in the admin panel (server name, playback switches and timeouts) apply immediately without a restart. The playback mode is set on each upstream node — see Playback Mode Explained.

The "Web large cache (in testing)" switch also lives in the admin panel's global settings; saving applies it to new playback sessions immediately (a session already playing keeps its original path until it ends). When off, the default behaviour is more mature but buffers only about 2 seconds, which demands a stronger network; when on, the large cache (300MB / 120 seconds) raises requirements on client-side device performance. It covers eligible MSE on-demand playback; unsupported media falls back to ordinary playback or reports an explicit error. The feature is still under testing — if you hit problems, turn it back off.

### Real-time performance

The admin panel's overview page shows CPU usage, memory usage, requests in progress and forwarded media traffic for the last 5 minutes, updated every 2 seconds. CPU and memory show both this program and the whole machine; when a container has resource limits, the figures are relative to those limits. Expand the details section for uptime, cache usage, database size and more.

Data is collected only while the page is open. It is not written to the database and is cleared when the page is closed or reloaded. Direct playback (302) does not pass through this machine and is not counted as forwarded traffic. On systems other than Linux, some figures are shown as unknown.

### Low-resource mode

Choose low-resource mode in the admin panel or set `resourceProfile: low` under `server` in the configuration file. The default is `standard`. **Restart after changing this setting.**

In standard mode, the overview page recommends low-resource mode when at most 2 GB of memory or fewer than 2 CPU cores are available. The program never switches on its own, and the recommendation disappears once you choose "enable and restart" or keep standard mode.

After changing the resource mode in the global settings, use "Restart now" (立即重启) on the overview page. The program finishes open requests (waiting up to about 10 seconds) and then starts itself again. Running playback is interrupted; logins are kept. This works with systemd, Docker and when the program is run directly; on Windows, restart it manually.

This mode targets machines with 1–2 CPU cores and 1–2 GB of RAM. It reduces cache sizes, scan windows and concurrency. Large libraries may need several loads before they are complete. Fewer cache hits can increase upstream requests. Unplayed counts may more often be unknown. Partial totals are lower bounds. Scans can resume only while their snapshots remain cached, and very large listings may stay incomplete. For large libraries across multiple upstreams, we still recommend at least 2 cores and 4 GB of RAM.

Low-resource mode allows two concurrent metadata lookups per request. Queue time counts toward the global timeout for libraries, categories and search hints. Continue Watching prioritizes batch lookups. If the request budget runs out, confirmed items are returned with `X-EIO-Incomplete-Reason: metadata-budget`.

Explicit `GOMEMLIMIT` and `GOMAXPROCS` values take precedence over automatic estimates. The Go soft memory limit excludes native allocations such as SQLite memory.

For temporary diagnostics, set `EIO_PPROF_ADDR=127.0.0.1:6060`. Profiling is off by default and accepts only loopback listeners and local Host values. Mutex and blocking samples add overhead while enabled. Keep the endpoint behind the loopback interface, avoid publishing it through a reverse proxy, and unset the variable and restart after troubleshooting.

### Reverse Proxy Trust (`trustProxy`)

| Value | Behavior | Applicable Scenario |
|-------|----------|--------------------|
| `false` (default) | Login rate limiting uses the TCP connection IP (`RemoteAddr`) | Directly exposed to the internet, no reverse proxy |
| `true` | Login rate limiting trusts `X-Real-IP` / `X-Forwarded-For` headers | Deployed behind Nginx / Caddy or other reverse proxies |

> **Important**: If your Emby-In-One instance is behind a reverse proxy (Nginx, Caddy, Cloudflare, etc.), you **must** add `trustProxy: true` under the `server` section in `config.yaml`. Otherwise all client requests will appear to come from the same IP, and after 5 failed login attempts all users will be rate-limited for 15 minutes.

> **Precondition: the last trusted reverse proxy must overwrite these headers.** The backend prefers `X-Real-IP` and otherwise takes the first entry of `X-Forwarded-For`; use the overwrite configuration below.
>
> ```nginx
> proxy_set_header X-Real-IP $remote_addr;
> proxy_set_header X-Forwarded-For $remote_addr;
> ```
> As long as the proxy sets `X-Real-IP` (preferred here, and not forgeable by appending), the rate limit can be trusted.
>
> **Conversely: when there is no trusted reverse proxy in front, it must stay `false`.** `trustProxy: true` makes the server take `X-Real-IP` / `X-Forwarded-For` on faith, with no check of where the request came from. If the instance is directly exposed to the internet (or nothing along the path overwrites those headers), anyone can supply an arbitrary IP: rotate a fake IP on every failed login to bypass the failure counter and the 15-minute lockout on `POST /Users/AuthenticateByName`, or put someone else's IP there to lock that IP out.
>
> The test is simple: **enable it only when the last hop that can reach this service is certain to be your own reverse proxy.** If you are not sure, leave it off.

### Data Directory (`dataDir`)

`dataDir` is a **top-level key** in the config file (a sibling of `server`, `admin` and `playback`) that decides where runtime data is written.

| Item | Value |
|------|-------|
| Default | `/app/data` when that directory exists (the official Docker image creates it); otherwise `data/` under the process working directory |
| Contents | `mappings.db` (virtual ID mappings, user data, watch history), `tokens.json` (proxy-layer tokens), `captured-headers.json` (passthrough client headers), `emby-in-one.log` (log file) |

> **This key has nothing to do with the config file itself.** `dataDir` only decides where runtime data lives; the actual config file follows the lookup order above. See [Data Directory Description](#data-directory-description) for what each file holds.

**When to change it**:

- **Binary / source deployments**: `data/` is resolved against the **process working directory**. If the service starts from a directory other than the project directory (for example a systemd `WorkingDirectory` of `/opt/emby-in-one`) and you want the data pinned to an absolute path, or mounted separately from `config/`, set `dataDir` explicitly.
- **Docker deployments**: the container already defaults to `/app/data`, and `docker-compose.yml` mounts the host's `./data` there, so you normally **do not** need to change it; only a custom mount point would require it.
- **Migrating / reusing existing data**: point `dataDir` at the directory that already holds your data — no need to move files by hand.

**Notes**:

- Setting it in the config file is enough (`dataDir: "/opt/emby-in-one/data"`); the admin panel does not expose it, and a **service restart** is required;
- **Automatic binary upgrades** stop if the installer cannot confirm the effective configuration, data directory, or shutdown. Data directories outside the installation require a manual backup and upgrade.
- **Legacy identity migration** rewrites populated tables only when old records carry both the index and `server_id`, or an operator confirms the historical mapping. Image source hints are used for routing. If the mapping cannot be proven, startup preserves the database and writes `<dataDir>/mappings.db.legacy-server-id-mapping.json`. Verify the entries against the old deployment, set `confirmed` to `true`, and restart. Incorrect mappings can send historical grants and watch records to another upstream.
- Prefer an **absolute path** in production — a relative path follows the startup working directory and can look like data loss when it is really just a different directory being read and written;
- The directory must be readable and writable by the process user.

---

## Multi-User Management

V1.4 adds multi-user support, allowing admins to create multiple regular users, each independently configurable with accessible upstream servers.

### Role Descriptions

| Role | Permissions |
|------|-------------|
| Admin (admin) | Can access all servers, admin panel, admin API; Watch history shared with upstream servers |
| Regular User (user) | Can only access assigned servers; Has independent watch history (isolated from other users and upstream accounts) |

> **Tokens expire immediately when a user is disabled or deleted**: besides revoking the user's issued tokens, the proxy re-checks the account status on every request carrying a user-role token — a disabled or deleted account gets 401 right away, without waiting for the token to age out.

### Independent Watch History

Because all distributed users share the same upstream Emby account, upstream watch progress, played status, and favorites are shared. Starting from V1.4, a regular user's watch data is **local state**, isolated from the upstream account:

| Feature | Admin | Regular User |
|---------|-------|--------------|
| Resume (Continue Watching) | Upstream server data | Local independent data |
| Next Up | Upstream server data | Calculated based on local progress |
| Played Status | Upstream server data | Local independent record |
| Favorite | Upstream server data | Local independent record |
| UserData in browsing pages | Direct passthrough from upstream | Overlay local state over it |
| List filtering (favorite / played / unplayed / continue watching) | Upstream server filtering | Local record filtering |

**List filtering (local since V1.4.4):**

- `Filters=IsFavorite`, `IsPlayed` and `IsResumable` use **local records**. Ordinary root, `/Items`, and container queries first resolve the user's matching local IDs, fetch those IDs in bounded batches from authorized upstreams, then merge, sort and page locally. A favorite no longer disappears because it lies beyond the upstream's first 5000 library rows. `ParentId`, `Recursive`, `IncludeItemTypes`, search and other predicates remain upstream constraints combined with `Ids`; this requires the upstream to support their intersection. Parental controls still check which candidates are visible.
- If a batch lookup fails, Continue Watching and Favorites try the user-specific endpoint and can fetch individual items within the request limit. Items whose filters cannot be verified are skipped and the results are marked incomplete.
- Catalogs and locally filtered lists support `DateLastContentAdded` and `DateLastMediaAdded` sorting, using `DateCreated` when the requested date is missing. You can also sort by name, year, premiere date, runtime, community rating, critic rating, season and episode number, airing order, album, artist, favorites, last played or play count, or choose random order. Favorite and playback sorting uses each regular user's local records.
- Unrecognized filter values (e.g. `IsFolder`) are forwarded upstream untouched, so the client's intent is never silently dropped.

> **Known limitation**: `Filters=IsUnplayed` excludes the items this user has already played locally from the currently visible directory candidates. `Likes`, `Dislikes` and `IsFavoriteOrLiked` still use the shared upstream account's data; the response carries `X-Emby-In-One-Filter-Notice` and at most one WARN line per filter per minute is logged.

**Paging:** the first page of an aggregate list, library, season list or episode list starts a browse round with fixed members and order. Later pages still show the current user's watch progress and favorites. Clients can pass back `EioBrowseId`. Standard clients that send only `StartIndex` use the active round for their login session. A continuation returns 409 when its round expires or the content view changes. Refresh from the first page to continue.

Candidate limits, the upstream request budget and the global timeout bound scans. Partial responses carry `X-EIO-Results-Incomplete: true` and `EioIncompleteResults: true`. Their `TotalRecordCount` is the number of confirmed entries in the round. Refreshing can resume the saved candidate scan and include newly found entries. Each fill adds at most 5000 candidates per upstream. The raw scan cache holds up to 128 snapshots (one per upstream and query) and 64 MiB of serialized candidates, with up to 50000 candidates per snapshot and a 60-second absolute lifetime.

For regular users, series and season unwatched counts come from local watch records for individual episodes. When the visible episode set cannot be verified, the page omits the count and a bulk played or unplayed action asks the user to retry later.

**Narrow upstream windows (`pagedScan`):** the default scan window remains `Limit=5000`. For modified upstreams that reject wide windows, set `pagedScan: true` to use 200-row pages, falling back to 100 after an initial rejection and retaining that window across continuations. Local Resume history scans and NextUp series counts retain independent 5000-record/series guards; the aggregate snapshot ceiling does not enlarge them.

**Working Principle:**

- Playback events (start, progress, stop) simultaneously write to the upstream server and the local database (dual write)
- Playback completion (progress ≥ 90%) is automatically marked as "played"
- Mark played / favorite and other user operations are also dual written
- When a user is deleted, their local watch data is automatically cleared
- Upon first playback of an item, the system automatically fetches metadata from upstream (series name, seasons, episodes) to support NextUp calculations

### Creating Regular Users

Admins can create and manage regular users through the following ways:

1. **Admin Panel** — Visual operations in the "User Management" page
2. **SSH menu (binary deployments)** — Run `sudo emby-in-one` and select "Add Regular User" or "Delete Regular User".
3. **REST API** — `POST /admin/api/users` (requires admin Token)

### Configuring Accessible Servers

Each regular user can be assigned a set of accessible upstream servers (bound by persistent server ID, unaffected by reordering or removing other servers). After the user logs in, they can only see and play content on assigned servers. When editing a user, choose either all servers or only selected servers; with only selected servers and none ticked, the user cannot access any server. Tokens already issued follow the new grants on their next request.

### Concurrent Playback Limits

Each upstream server can independently configure `maxConcurrent` (maximum concurrent playback number):

- `0` (default): No limit
- Positive integer: Limits the number of regular users playing simultaneously on that server
- Admins are not subject to this limit
- Returning `429 Too Many Requests` when limit exceeded
- Based on 3-minute heartbeat timeout for auto-release of occupation

---

## Advanced Config & Core Principles

### Upstream Server Authentication (Complete Mechanism)

Each upstream server supports two authentication methods (choose one):

| Method | Config Fields | Working Principle |
|--------|--------------|-------------------|
| Username/Password | `username` + `password` | The proxy calls upstream's `AuthenticateByName` login interface for a Session Token, then reuses the session for future requests |
| API Key | `apiKey` | Directly carries API Key for requests, no login flow needed (Recommended) |

Authentication decision and fault tolerance logic:
- If both are configured, `apiKey` takes precedence.
- When login fails, an error is recorded and affects health check, but does not block concurrent aggregation of other upstreams.
- Health checking and auto-reconnect reuse the context from the most recent successful authentication for that upstream.

### Playback Mode Explained

`playbackMode` determines how the media stream is delivered to the client.

| Mode | Working Principle | Applicable Scenarios |
|------|-------------------|----------------------|
| `proxy` | Traffic is forwarded via the proxy server. Fragment URLs in HLS manifests (`.m3u8`) are rewritten as relative proxy paths. Supports Range requests, subtitles, and attachments. | Upstream lacks public IP; Need to hide upstream address from clients; Requires reverse proxy/public domain compatibility |
| `direct` | Video, audio and subtitle requests from administrators and authorized users get a 302 to the upstream, and the client downloads from it directly without passing through this site; `directImages` can optionally be enabled for images (off by default). Other users, the built-in web player, attachments, and anonymous/conditional image requests are still relayed. | Saving traffic on this site when the authorized users are trusted |

`proxy` is used when `playbackMode` is omitted. `direct` can only be set on an individual upstream; the global `playback.mode` supports only `proxy`.

> **Before enabling direct playback**
>
> - The player receives the token of the shared upstream account and could use it to reach everything that account can see, bypassing this site.
> - Revoking the permission or disabling the user does not invalidate a token already received. Revoke that token on the upstream or replace the API key.
> - The upstream sees the user's own IP address and client, and may restrict or ban the account because of it.
>
> Only administrators play directly by default. To authorize a regular user, edit them under User Management and turn on "允许直连播放" (Allow direct playback). Users with a parental rating limit cannot be authorized.

> **The old `redirect` mode has been removed.** Existing configurations are converted to `proxy` with "Playback 302 passthrough" and "Follow upstream redirects" enabled. They never become `direct`.

> **Playback 302 passthrough (`directRedirect`, off by default)** — In proxy mode, an external media link that the upstream issued for this fetch and that passes validation (for example a STRM netdisk link) can be handed to the player, which then connects to the external target directly. Strict web playback and users under a parental rating cap are still relayed by this site; hops this site must follow stay governed by `followRedirects`.

> **Direct images (`directImages`, off by default)** — Effective only in direct mode. When enabled, image GET requests (posters, backdrops, etc.) from administrators and authorized users are also answered with a 302 to the upstream (carrying the shared account token), reducing host bandwidth. Anonymous, HEAD, and conditional cache requests remain relayed. Enabling this bypasses multi-upstream missing-image fallback, and HTTPS pages paired with HTTP upstreams may fail to load images due to browser mixed-content rules.

An upstream can configure **multiple streaming lines** (`streamingUrls`, an ordered list): the first entry is the primary line, the rest are fallbacks. All lines must point to the same Emby server (multiple lines are multiple routes to one server, not mirrored servers — transcoding sessions live on the server itself, so switching lines across mirrors causes 404s).

- **Streaming line failover**: the proxy tries available lines in configured order and switches to a fallback on a connect-level failure (refused / timeout / TLS error); any HTTP status the upstream returns is not a line failure. With multiple lines, the health check probes the lines that differ from the API address with that upstream's client User-Agent (no probing until one is available); a failure mark expires after 60 seconds, and when every line is marked failed the proxy returns to the configured order.
- When left empty the stream base equals `url` (the front-end address), same as a single `streamingUrl`.

### Client Identity Explained (`spoofClient`)

 Controls what client identity the proxy communicates with the upstream server. Affects login, API requests, health checks, and stream proxying.

 | Value | User-Agent | X-Emby-Client | Usage Scenario |
 |-------|------------|---------------|----------------|
 | `passthrough` (default) | Real client UA captured at admin login | Real client value | Servers with client whitelists; all users share the captured identity |
 | `custom` | Custom value (required) | Custom value | Servers needing complete control over client markings |
| `resident` | Fixed resident identity | Resident identity value | Servers that need multiple servers to share one stable, controllable identity |

 > **Note**: The `official` mode from V1.2 has been automatically migrated to `custom` in V1.3. As of V1.4.5, unmodified migrated defaults use the Hills Windows client identity, with a device name and device ID that are random per installation and upstream and stay the same afterwards. As of V1.4.4 the built-in `none` (Emby Aggregator) and `infuse` (fabricated Infuse) modes are removed, and existing configurations migrate to `passthrough` automatically.
 >
 > **Current behavior**: In `custom` mode, the configured `User-Agent`, `X-Emby-Client`, `X-Emby-Client-Version`, `X-Emby-Device-Name`, and `X-Emby-Device-Id` are applied to upstream login, normal API requests, health checks, image proxying, and stream proxying. After saving in the admin panel, these values are persisted to the config file and correctly restored when editing the upstream again. `customUserAgent` is required — a custom identity without a User-Agent would degrade into a UA-less outbound request, which is exactly the behaviour that was removed.

 > **Redirect boundaries**: A login carrying saved upstream credentials cannot replay its body outside the current API origin (scheme, host and effective port). Upstreams requiring cross-origin authentication may therefore fail to log in. This restriction does not disable legitimate media GET/HEAD redirects. External targets in a proxied fetch chain receive only the public UA/transport headers, not private device or upstream authentication headers. An exact media redirect URL explicitly issued by a trusted upstream GET/HEAD response may retain its existing token and signed bytes. This single-hop URL delegation adds no external authentication and excludes local credentials, HTTPS downgrades, images and ordinary APIs. Resource URLs requiring credential edits fail explicitly and require renegotiation when signed material or uncertain parameter ownership prevents safe changes; the proxy does not guess which parameters to remove. Once the player receives an external link it is allowed to open directly, later requests use the player's own client identity.

> **Strict Web playback identity**: `/web` creates a distinct attempt and playback capability for each candidate in every negotiation. Media, derived HLS resources, subtitles and session events share that candidate's immutable identity. Compatible upstream token refresh remains supported; account/identity/configuration incompatibility, revoked access, expiry or a process restart explicitly rejects old requests. The UI stops the old attempt and retries must negotiate again, never downgrade to ordinary-token playback. A playback capability cannot authenticate metadata/legacy APIs. It is bound to its originating local login session and becomes invalid when that session's parent token is revoked.
>
> Web follows each upstream's `spoofClient`: passthrough uses the existing capture resolution, custom uses configured values, and resident uses its assigned identity; no Hills version is hardcoded. DeviceProfile independently declares conservative Web playback capabilities, with transcoding dimensions in TranscodingProfile. Playing/Progress report actual playback state, and pause, resume, rate, volume, and track changes send prompt Progress updates. Unknown track indexes are omitted; Stopped uses its separate stop DTO.
>
> Strict Web playback is always relayed by this site, including when the upstream's playback mode is `direct`; native/legacy modes are unchanged. Registered resources use opaque URLs and retain original signed query bytes. Unknown ownership, or private credentials that cannot be removed without breaking a signature, fails explicitly. Stop and encoding cleanup each require their own upstream confirmation. Beginning cleanup closes admission to new playback operations; failures allow only bounded cleanup retries. Disabling aggregation still permits cleanup with a live server grant. Page unload is best-effort, not guaranteed delivery; bounded server capacity and TTL provide reclamation.

> **Emby client versions and subtitles**: Video, subtitles and session events stay bound to the selected physical item, including multiple versions on the same server. Verified historical aliases are folded in Continue Watching / Next Up; season and episode reads retain available results when a copy times out. Conflicting source IDs are rejected. Reopen playback after updating to refresh cached URLs.

#### Passthrough Mode Principles

Regular users and anonymous requests always share an administrator’s client identity. The proxy selects an identity in the following order. Regular users and anonymous requests start at step 3.

1. **Live administrator request** — Only authenticated administrators can use the client identity in their current request.
2. **Capture for the current administrator token** — If the request has no client identity, the proxy uses the identity captured when that administrator signed in with this token.
3. **Last successful login for this server** — Each server retains the administrator client identity used for its last successful login, including across restarts.
4. **Latest administrator capture** — If the server has no previous successful login, the proxy uses the most recent client identity captured at administrator login.

If no administrator identity is available, the proxy waits for an administrator to sign in with a real client. It replaces client and device fields supplied by regular users with the selected identity and removes fields missing from that identity. Playback capabilities (`DeviceProfile`) still come from the actual player.

When an administrator signs in with a real client, all offline passthrough servers automatically use the newly captured headers to attempt re-login (API-key upstreams included: the `/Users/Me` validation carries the captured identity and records it on success). The successfully logged-in headers are persistently stored per-server; both health checks and reconnections post-reboot will use that server's last successful headers. Upon token revocation or expiration, its respective captured headers are cleaned as well.

#### Resident Mode (`spoofClient: resident`)

`resident` mode lets one or more upstream servers share a single **resident client identity** saved by the administrator. The identity comes from the "UA Management" page: after the administrator logs in to this proxy with a real client, the proxy records the 10 most recent full client identities (`User-Agent`, `X-Emby-Client`, `X-Emby-Client-Version`, `X-Emby-Device-Name`, `X-Emby-Device-Id`, `Accept`, `Accept-Language`), and the first capture automatically saves one resident identity; afterwards the administrator can save, rename, update, or delete resident identities in the panel and bind one to a server via "Assign" (config key `uaProfileId`).

- The resident identity is fixed on outbound: login, API, images, health checks, and stream proxying all use the same identity, unaffected by live requests, token cache, or the latest capture.
- A resident identity captured more than 30 days ago still works normally; it only hints that you may capture a newer UA, and is never auto-disabled or deleted.
- A resident identity referenced by a server cannot be deleted directly; unbind it or rebind to another resident identity first.
- Example config:

```yaml
upstream:
  - name: "Server A"
    url: "https://emby-a.example.com"
    username: "user"
    password: "pass"
    spoofClient: "resident"
    uaProfileId: "the resident UA ID (see UA Management)"
```

### Metadata Priority (`priorityMetadata`)

When the exact same movie/episode appears on multiple servers, the proxy needs to pick one server's metadata (title, summary, picture) as the "primary" version. The rules are:

| Priority | Rule | Reason |
|----------|------|--------|
| 1 | Server styled with `priorityMetadata: true` | Manually designated preferred metadata source |
| 2 | Overview contains Chinese characters | Prioritize using Chinese localized metadata |
| 3 | Overview text is longer | A more complete description prioritized |
| 4 | Smaller server index (ordered ahead in config) | Stable fallback rule |

This priority solely affects which metadata to display—all servers' MediaSource versions are uniformly retained and clients can pick flexibly.

### Media Merge Strategy

| Content Type | Dedup Criterion | Behavior |
|--------------|-----------------|----------|
| **Movies** | TMDB ID, or Title + Year | Merged into a solitary entry containing multiple MediaSources |
| **Series** | TMDB ID, or Title + Year | Deduplicated at the series layer |
| **Seasons** | Season Number `IndexNumber` | Deduplication by season number |
| **Episodes** | Season:Episode number | Deduplicated; greatest metadata grabbed by the priority algorithm above |
| **Libraries (Views)** | — | Keeps available libraries and adds server name suffixes when multiple sources are available. Missing or truncated upstream results are marked incomplete. |

Cross-server entries are initially interleaved (Round-Robin) before duplicated merging.

### ID Virtualization

Each upstream Item ID is mapped globally to a lone virtual ID — 16 random bytes (128 bits) from `crypto/rand`, rendered as a 32-character lowercase hex string with no dashes. Any IDs visible to clients are virtual.

- **Storage**: SQLite (WAL pattern) persistence tied with memory cache aiding lookup speeds
- **Mapping**: `virtualId <-> { originalId, serverId }`, saving additionally persisted `otherInstances` mapping interactions
- **Persistence**: Re-mapping unnecessary post-restart; chief and appendage instance relationships are retrieved
- **Cleanup**: Purging an upstream server automatically clears that server's mappings without affecting other servers' mappings or order

---

## Health Check

- Health checks use a base interval of 60 seconds, configurable via `timeouts.healthInterval`. Offline upstreams retry automatically after their backoff expires.
- A 401 doubles the delay from 1 minute to 24 hours per account, even if the device changes. A 403 doubles it from 1 minute to 6 hours per identity. When an authenticated user searches or browses, an authorized upstream participating in aggregation and offline after a 403 can retry in the background if no login has been attempted for an hour. Manual reconnects and connection tests can run immediately.
- A 429 honors `Retry-After` up to 24 hours or doubles the delay from 1 to 30 minutes without that header. Network and 5xx errors back off from 15 seconds to 5 minutes.
- `timeouts.retryJitterPercent` defaults to 30. Login retries, health checks and failed episode inventory refreshes add a random delay of up to this percentage of the base interval, capped at one extra hour. With jitter enabled, consecutive logins in one health check are spaced 0–3 seconds apart. Changes apply to newly calculated delays.
- Passthrough servers preferentially apply the server's prior successful login headers (persisted storage), relying next on the most recently captured headers guarding against nginx declines
- Traces logs on state alterations (ONLINE → OFFLINE / OFFLINE → ONLINE)
- Timers for health assessment instantly clear during graceful shutdowns

---

## Security Hardening

- **Admin plaintext password auto-hashed on startup**: The Go backend automatically migrates plaintext `admin.password` to scrypt hash format on service startup, without waiting for the first login
- **CLI password reset support**:

```bash
cd /opt/emby-in-one
sudo ./emby-in-one --reset-password '<new-password>'
# Or use the SSH menu option "Change Admin Password" (the menu stops the service, resets, then starts it again)
```

  - A password argument of `-` is **read from stdin**, so it never shows up in the process list (`ps`) or the shell history — this is the form the install and management scripts use: `printf '%s' "$pass" | ./emby-in-one --reset-password -`
  - Stop the service first: the command probes `127.0.0.1:<port from config.yaml>/System/Info/Public` and **refuses to run while the service is still up**, telling you to `systemctl stop emby-in-one` first
  - `--force` skips that probe; use it only when you are sure you need it
  - The reset clears `tokens.json` with an **atomic write** (keeping `_proxyUserId`), so a truncated file can no longer stop the service from booting; **every issued proxy token is invalidated** and clients must sign in again

  > A running instance can rewrite tokens from memory: verify stop before resetting. Managed Docker deployments use menu/manager `reset-password` with stdin; do not bypass the guard with force.

- **Stricter `data/tokens.json` permissions**: Written with `0600` permissions on Unix/Linux
- **Secure `config.yaml` writes**: Atomic replacement + `0600` permissions, reducing corruption risk and preventing other users from reading passwords
- **Request body size limit**: All API request bodies limited to 2MB (`http.MaxBytesReader`), preventing malicious large requests from consuming memory
- **Login rate limiting**: After 5 consecutive login failures from the same IP, locked for 15 minutes with `429 Too Many Requests`; atomic operations prevent TOCTOU race conditions; supports real IP detection behind reverse proxies (`X-Real-IP` / `X-Forwarded-For` / IPv6)
- **`trustProxy` only behind a trusted reverse proxy**: login rate limiting counts by IP, and with `server.trustProxy: true` the server takes the first entry of `X-Real-IP` / `X-Forwarded-For` **without checking where it came from**. Enabling it with no trusted reverse proxy in front hands the rate-limit key to the client — an attacker can rotate forged IPs to bypass the 5-failure lockout, or aim one at a victim to lock that IP out. See [Reverse Proxy Trust](#reverse-proxy-trust-trustproxy) for the configuration details
- **Unauthenticated image endpoint (a known trade-off, not an oversight)**: `GET /Items/{itemId}/Images/{imageType}` **does not require a token**. Clients embed image URLs in their UI and cache them for a long time, so requiring auth would leave posters broken across the board once a token rotates or a cache entry expires. Its safety rests on the **virtual ID being a capability URL**: the `itemId` in the path is a 128-bit `crypto/rand` value that only a user who actually fetched that item's metadata can know. Two consequences worth stating plainly: (1) **anyone who obtains that URL can fetch that image**, even without a token — so an unauthenticated request skips the `AllowedServers` check (authenticated requests are still checked as usual); (2) the fetch goes upstream under that upstream's shared identity. If per-user, revocable image access is needed, this can move to short-lived signed URLs
- **Graceful shutdown**: On receiving `SIGINT` / `SIGTERM`, drains active connections (up to 10 seconds) before closing the HTTP server and health check timers
- **Admin panel CSP**: the admin panel returns a strict `Content-Security-Policy` - `default-src 'self'`, with no third-party origin and no `'unsafe-inline'` in `script-src` / `style-src` / `font-src` / `connect-src`. Vue, the compiled Tailwind CSS and the Inter font are self-hosted under `public/vendor/`, and admin panel icons render as precompiled inline SVGs (`admin-icons.js`, while `lucide.min.js` is self-hosted for `/web/`), so the panel loads nothing from and connects to nothing on an external origin. Only `'unsafe-eval'` remains, which Vue needs to compile its in-DOM template at runtime
- **Upstream TLS baseline**: HTTPS upstream connections reject SHA-1 signatures in TLS 1.2 handshakes and RSA certificate keys shorter than 1024 bits; upstreams with legacy TLS configurations will fail login until their certificate or TLS settings are upgraded
- **Stream URL cache auto-eviction**: `IDStore` stream URL cache entries expire after 4 hours, cleaned every 30 minutes, preventing unbounded memory growth during long-running operation
- **Proxy connectivity test SSRF protection**: The admin panel's proxy test endpoint includes DNS rebinding protection, blocking connections to private/reserved IP addresses (`127.x`, `10.x`, `172.16-31.x`, `192.168.x`, etc.); the pre-check DNS lookup is bounded by the request context plus a 5-second cap, so a stuck resolver fails open quickly (the connect-time check remains the enforcement point) instead of hanging the admin request
- **Log file permissions**: `data/emby-in-one.log` and its rotated backups are written `0600` (same class as `tokens.json`); files left world-readable by older builds are tightened on open and rotation. Windows keeps its default
- **Credential redaction in logs and errors**: `user:pass@` credentials inside proxy URLs are redacted before reaching log lines or error messages; outbound request logs redact sensitive query parameters (tokens, passwords) the same way
- **Immediate token invalidation on user disable/delete**: besides revoking a user's issued tokens, the proxy re-checks the account status on every request carrying a user-role token — a disabled or deleted account gets 401 right away
- **YAML comment-safe parsing**: Config file parsing correctly handles `#` characters inside quotes, no longer incorrectly truncating values containing `#`

---

## Logging System

### Log Levels

| Level | Output | Content |
|-------|--------|---------|
| DEBUG | Admin panel in-memory log; also emitted once the console or file level is set to debug | Redacted requests, routes and diagnostics |
| INFO  | File + Console | Logins, server status changes, config changes |
| WARN  | File + Console | 401/403 responses, server disconnections |
| ERROR | File + Console | Request failures, login failures, exceptions |

### Log Files

- The file is `<dataDir>/emby-in-one.log`: Release uses `/opt/emby-in-one/data/`, Docker uses `/app/data/`; rotation defaults to 10 MiB with three backups kept
- Capable of being downloaded and cleared inside the admin panel (clearing also deletes the backups)
- Permissions: written `0600` on Unix/Linux (logs can carry parameterized URLs), rotated backups included; Windows keeps its default

### Log Configuration

HTTP responses return a server-generated `X-Eio-Trace-Id`; ingress, outbound-hop and query-credential policy logs share this correlation ID. Default INFO files retain outbound redirects and credential-policy actions, while WARN retains upstream denials and transport errors. Diagnostics report target class, an origin digest, status, timing and the presence of authentication/identity carriers, without credential values, complete device identities or signed URLs. Successful request details remain DEBUG; the administrator's bounded in-memory log retains all levels.

When one show instance fails, aggregation retains confirmed seasons/episodes from other instances and marks `X-EIO-Results-Incomplete: true` / `EioIncompleteResults`; its total is a lower bound. If every instance fails, the response is explicitly 502.

Default log level is `info`. Enable full debug logging via environment variables when troubleshooting:

```bash
export LOG_LEVEL=debug FILE_LOG_LEVEL=debug
```

This applies to a process started later in the same shell. A systemd deployment sets the variables in the service environment; a Docker deployment sets them through Compose `environment`.

In Docker Compose:

```yaml
environment:
  - LOG_LEVEL=debug
  - FILE_LOG_LEVEL=debug
  - LOG_MAX_SIZE_MB=10   # per-file size limit (MB), default 10
  - LOG_KEEP=3           # rotated backups to keep, default 3
```

---

## Admin Panel

Access `http://your-ip:8096/admin`, logging in with the admin credentials from the config file.

| Page | Functions |
|------|-----------|
| **System Overview** | Online and direct-playback node counts, ID mapping count, storage engine (SQLite), real-time performance and node status |
| **Upstream Nodes** | Add / edit / delete / reconnect servers, filter by status, search by name/URL and expand details (including login failure reasons and next retry time); drag the handle on the left in the default view (or use ↑ / ↓ while focused) to reorder; configure `maxConcurrent`, toggle aggregation, view activity/retention status and open per-node retention settings |
| **Current Playback** | Read-only view of the playback units counted against the concurrency limit: per-server usage / limit, and for each unit the user, state (playing / reserved / switching / no session / external player), item ID, last heartbeat and remaining lifetime; refreshes every 10 seconds (can be turned off) |
| **User Mgmt** | Create, edit, enable/disable, delete regular users, and configure accessible servers, the parental rating cap, blocking unrated items, direct playback permission and hidden home libraries |
| **UA Management** | View recently captured administrator client identities, save, rename, update or delete resident identities, and assign them to upstream servers |
| **Network Proxies** | HTTP/HTTPS proxy pool management, supports one-click connectivity testing; a proxy in use by an upstream cannot be deleted, and an upstream whose proxy is unusable stays offline instead of connecting directly |
| **Global Settings** | System name, resource profile, log level, Web large cache, admin account, timeout & grace period configuration, series repair, and ID mapping reset; changing the admin username or password requires the current password |
| **Theme Management** | Upload, update, enable/disable, set default and preview Web client theme packages (v1 / v2 formats) |
| **Backup and Restore** | Manual and scheduled backups, destinations (local directory / S3 / WebDAV), encryption, download, upload and restore; see [Backup and Restore](#backup-and-restore) |
| **Runtime Logs** | Real-time log viewing, supports level filtering (ERROR/WARN/INFO/DEBUG), keyword search, temporarily switching the log level (restored on restart), downloading raw log files, and clearing logs |

> The admin panel sidebar displays the current running version number. For adding/editing `spoofClient: passthrough` upstreams (password or API key), if there is no captured client identity available, the admin API will still save the configuration but return a warning, keeping the upstream as offline until the admin logs in once with a real client and triggers automatic retry; a brand-new deployment can also switch to `custom` mode and define the identity explicitly.

**Upstream aggregation switch**: each row in the upstream node list has an aggregation toggle (keyboard accessible). When off, the server keeps its configuration, online checks, manual reconnect, UA binding and history, but no longer participates in content aggregation for `/web` and Emby clients (libraries, search, latest, resume, next-up, cross-server copies, playback version lists, etc.), and admin content access is equally restricted; already-started playback progress/stop, `PlayingItems` delete and transcoding cleanup still work under authorization only. The switch takes effect immediately — no restart, no re-login, no full upstream reconnect. The persisted field is `aggregationDisabled` (default / `false` means aggregation is on), bound to the persistent server ID, unaffected by reordering or renaming.

**Series repair**: when two different series are merged into one, or a series is missing its source from an upstream, open "全局设置 → 剧集修复" (Global Settings → Series repair), then search for and pick that series. The information is read again from every upstream involved: different series are split apart; otherwise the cache of that series is cleared and its sources are searched again. Favorites and watch progress stay on the original item. Every upstream involved must be online, or nothing is changed.

**Reset all ID mappings**: for widespread incorrect merges, choose “全局设置 → 重置全部 ID 映射” (Global Settings → Reset all ID mappings). The program creates a local backup and restarts, interrupting playback. Favorites, watch progress, preferences and local list entries are migrated; records that cannot be matched are kept as they are. Refresh or sign in again on every client.

**Viewing activity and retention reminders (local observation, off by default)**: the upstream node list gains "Viewing activity" and "Retention reminder" columns, and each row can open its own retention settings dialog. Recent activity only counts playback events this proxy observed and successfully reported upstream (2xx); qualified watching requires the same reliable session to accumulate at least the minimum duration (60 seconds by default). The two are displayed separately, the reference is labelled "manual calibration" or "automatic observation", and the second-precise tooltip shows both local time and UTC; missing records read "no record yet" instead of 1970.

- **Settings**: an enable switch, cycle unit (days / UTC calendar months), cycle value, minimum qualified-watching seconds, and a clearable manual reference date. Disabled by default with a 30-day default cycle. The manual reference is entered in local time and stored as UTC RFC3339; leaving it empty means no manual reference — it is never auto-filled with the current time and cannot be later than the server time.
- **State and remaining time**: the server computes normal / warning / urgent / overdue from its own current time and the due date, plus disabled, unknown and unavailable. Green / yellow / orange / red and gray badges always carry Chinese text, so color is never the only signal. Remaining time is derived from the server's `serverNow` and due time; the browser clock never decides the state and there is no high-frequency polling.
- **Filtering and sorting**: risk filtering and "sort by retention risk" only build a derived view — they never change the upstream list order and never call the reorder API. While that view is active drag ordering is disabled, and edit/reconnect/delete keep using the original server IDs and indexes. Inside the same risk tier rows are ordered by least remaining time first; disabled / unknown / unavailable are not reordered by remaining time.
- **Requests and saving**: closing the dialog or switching it to another node cancels unfinished requests, so an old GET/PUT response cannot overwrite the new dialog. Duplicate submits are blocked while saving; save failures and conflicts (409) stay visible and a conflict requires a refresh; unavailable data can be refreshed but cannot be saved with a default revision.
- **Limits**: a reminder is only a local observation by this proxy and **does not guarantee the upstream account stayed alive**; it never plays media automatically or performs scheduled keep-alive. Cycles use the UTC calendar (rolling calendar months, month-end clamped to the last day of the target month) while the UI shows local time. An account-scope change (for example a different upstream URL, username or API key) resets that node's statistics and manual reference; the old scope is never reused. The page never shows the account-scope digest, credentials or any user's viewing entries.

**Current playback (read-only)**: one unit means "one user on one server", the same rule `maxConcurrent` counts by; a unit with no heartbeat for 3 minutes expires and is neither shown nor counted. Remaining lifetime is computed from the server time returned by the backend, not the browser clock. The page is read-only: it offers no release or stop action and does not show session identifiers or external-player links.

### Admin API

All APIs require authentication (`X-Emby-Token` header or `api_key` query parameter). For security reasons, `/admin/api/*` endpoints only open to same-origin requests, denying unhindered cross-origin acceptances.

| Method | Path | Description |
|--------|------|-------------|
| GET | `/admin/api/status` | System status |
| GET | `/admin/api/metrics` | Real-time performance metrics |
| POST | `/admin/api/restart` | Gracefully restart the server (manual restart required on Windows) |
| GET | `/admin/api/playback/active` | Read-only list of playback units counted against the concurrency limit |
| GET | `/admin/api/upstream` | List upstream servers |
| POST | `/admin/api/upstream` | Add upstream server |
| PUT | `/admin/api/upstream/:id` | Modify upstream server (persistent server ID; legacy index accepted) |
| DELETE | `/admin/api/upstream/:id` | Delete upstream server (auto-cleans ID mappings) |
| POST | `/admin/api/upstream/:id/reconnect` | Reconnect upstream server |
| PATCH | `/admin/api/upstream/:id/aggregation` | Toggle upstream aggregation for that server |
| GET | `/admin/api/upstream/:id/libraries` | List libraries on an upstream server |
| GET | `/admin/api/upstream/:id/activity` | Read a node's viewing activity, retention policy and server-computed state |
| PUT | `/admin/api/upstream/:id/activity` | Save a node's retention policy (complete fields + `expectedRevision`, 409 on conflict) |
| GET / PUT | `/admin/api/home-libraries` | Read or save home-page library visibility settings |
| GET / POST | `/admin/api/themes` | List or install Web theme packages (ZIP) |
| PUT | `/admin/api/themes/:id/package` | Update an installed theme package (`If-Match` required) |
| PATCH / DELETE | `/admin/api/themes/:id` | Enable/disable or delete a theme package |
| PUT | `/admin/api/theme-site` | Set the site-wide default theme |
| GET | `/admin/api/ua` | List recent captures, resident UAs, and server bindings |
| POST | `/admin/api/ua/resident` | Save a recent capture as a resident UA |
| PATCH | `/admin/api/ua/resident/:id` | Rename a resident UA |
| POST | `/admin/api/ua/resident/:id/replace` | Update the resident identity from a recent capture |
| DELETE | `/admin/api/ua/resident/:id` | Delete a resident UA (returns 409 if referenced by a server) |
| POST | `/admin/api/ua/resident/:id/assignments` | Batch assign/unbind server bindings |
| POST | `/admin/api/upstream/reorder` | Adjust server ordering |
| GET | `/admin/api/proxies` | List proxies |
| POST | `/admin/api/proxies` | Add proxy |
| POST | `/admin/api/proxies/test` | Test proxy connectivity |
| DELETE | `/admin/api/proxies/:id` | Delete proxy |
| GET | `/admin/api/settings` | Get global settings |
| PUT | `/admin/api/settings` | Modify global settings |
| GET | `/admin/api/logs?limit=500` | Get in-memory logs |
| GET | `/admin/api/logs/download` | Download the persistent log file |
| DELETE | `/admin/api/logs` | Clear logs |
| GET / PUT | `/admin/api/logs/level` | Read or switch the log level; applies immediately, restored on restart |
| POST | `/admin/api/series-repair` | Repair how one series is merged; body `{"itemId":"<series ID>"}` |
| GET / POST / DELETE | `/admin/api/id-reset` | Preview or schedule a reset, cancel a pending reset, or clear the last result |
| GET | `/admin/api/client-info` | Get captured client info |
| GET | `/admin/api/users` | List all regular users |
| POST | `/admin/api/users` | Create a regular user |
| PUT | `/admin/api/users/:id` | Modify a regular user |
| DELETE | `/admin/api/users/:id` | Delete a regular user (auto-clears watch data) |
| POST | `/admin/api/logout` | Admin logout |
| GET | `/admin/api/backup` | Backup settings, latest results, current job and restore state (never returns secrets) |
| PUT | `/admin/api/backup/settings` | Save backup settings (requires the current admin password) |
| POST | `/admin/api/backup/test` | Test whether a destination can be written, read and deleted from |
| POST | `/admin/api/backup/run` | Back up to every enabled destination now |
| GET | `/admin/api/backup/archives/:target` | List the backups at a destination (`local` / `s3` / `webdav`) |
| DELETE | `/admin/api/backup/archives/:target/:name` | Delete a backup |
| POST | `/admin/api/backup/download` | Get a single-use download link (requires the current admin password) |
| POST / PUT | `/admin/api/backup/upload`, `/admin/api/backup/upload/:id?offset=N` | Upload a backup file in pieces |
| POST | `/admin/api/backup/restore/prepare` | Read and check a backup without changing any data |
| POST | `/admin/api/backup/restore/apply` | Confirm the restore and restart (requires the current admin password) |
| DELETE | `/admin/api/backup/restore` | Cancel a restore that has not run yet, or clear the last restore result |

---

## SSH Management Menu

After installation, open the SSH menu with `sudo emby-in-one`. The binary (systemd) menu supports:

- Start / restart / stop service
- Online update (latest version) / download specific version; the install directory must be `/opt/emby-in-one`
- View service status, public IP
- View admin credentials (username and whether the password is hashed), modify admin username / password
- View user list, add regular user, delete regular user
- View logs
- Uninstall service (supports preserving config and data)

The Docker menu offers start/stop, status, logs, admin username and password changes, and updates; an image update takes a version tag or digest, a source update takes a verified source directory. Regular-user management, credential viewing and uninstall are not in the Docker menu; uninstall with `eio-docker.sh uninstall`, which keeps config and data.

> New Docker menus identify source/image through `.eio-deployment.json` and read the actual runtime version. `EIO_PROJECT_DIR` selects the project; unknown/custom deployments cannot auto-upgrade. Binary/systemd management remains independent. See [Docker guide](DOCKER_EN.md).

---

## Data Directory Description

Runtime directories:

- `config/` — Stores config file `config.yaml`
- `data/` — Stores runtime data:
  - `mappings.db` — Virtual IDs and additional instances, users and watch history, theme settings, and upstream viewing-activity summaries
  - `mappings.db-wal` / `mappings.db-shm` — Companion files SQLite may create while running
  - `tokens.json` — Proxy layer token storage
  - `captured-headers.json` — Passthrough client headers persistence
  - `ua-library.json` — Recently captured and resident client identity library
  - `themes/` — Installed theme resources and quarantine/staging content
  - `backup.json` — Backup settings (including S3 and WebDAV credentials); never part of a backup
  - `backups/` — Default directory for local backups
  - `restore/`, `backup-work/` — Temporary content while restoring and backing up
  - `emby-in-one.log` — Log file and its rotated backups

The actual location of `data/` can be changed with the top-level [`dataDir`](#data-directory-datadir) key in the config file.

---

## Backup and Restore

Configure it under "备份与恢复" (Backup and Restore) in the admin panel. Scheduled backups are off by default. The service keeps running during a backup.

**Contents**: `config.yaml`, the database (users, watch history, favorites, playlists, ID mappings and so on), login tokens, client UAs and installed themes. Logs, media files and the backup settings themselves are not included.

**Destinations** (several can be enabled at once):

| Destination | Use with |
|-------------|----------|
| Local directory | `backups/` in the data directory by default. Binary installs also accept the absolute path of a mounted NAS (SMB / NFS), external drive or rclone mount |
| S3-compatible storage | AWS S3, Cloudflare R2 (region `auto`), Backblaze B2, MinIO, Alibaba Cloud OSS, Tencent Cloud COS and others |
| WebDAV | Nextcloud, Jianguoyun (with an app password), Synology and others; other cloud drives through OpenList or `rclone serve webdav` |

**Managed Docker** supports only the standard `config/` and `data/` mounts. For NAS backups, use WebDAV or S3 directly, or have the host copy completed backups from `data/backups/` to a NAS outside the project. Do not add container mounts or mount a NAS under `data/`. Update snapshots include all of `data/`, including local backups. Rollback moves that directory and can fail with nested mounts.

Binary installs use strict systemd write restrictions. For backups outside the installation directory, create the directory and grant the service user write access. Run `systemctl edit emby-in-one`, add `ReadWritePaths=/mnt/nas/backups` under `[Service]` using your actual path, save and run `systemctl restart emby-in-one`. Upgrades rewrite only the main unit and preserve this drop-in.

Backups can also be downloaded to your computer from the panel. S3 and WebDAV can use a proxy from "Network Proxies".

- **Schedule**: runs every 1–30 days at a set time (server time zone). Each destination keeps the latest N scheduled backups (7 by default); manual backups are never deleted automatically. A failed destination is retried without affecting the others.
- **Encryption**: backups contain upstream accounts and passwords. A backup password (at least 8 characters) is required when S3 or WebDAV is enabled. **Keep the backup password somewhere else: without it, a backup cannot be restored on another machine.**

**Restore**: choose an existing backup in the panel or upload a backup file, check its details and confirm. The program first backs up the current data locally, then restarts and swaps the backup in. If it cannot start with the restored data, it returns to the previous data automatically.

- The admin account, password and logins become those of the backup. The port, data directory and backup settings of the current machine stay.
- On Windows, restart the program manually to apply the restore.
- To move to a new machine, install, log in to the panel, then upload and restore the backup from the old machine.

When the admin panel is not reachable, restore from the command line, then restart the service to apply it. The backup password is asked for if the backup is encrypted:

```bash
# Binary deployment
cd /opt/emby-in-one
sudo ./emby-in-one --restore /path/to/eio-backup-xxxx.tar.gz.enc
sudo systemctl restart emby-in-one

# Docker: put the backup file into the data/ directory first
docker exec -it <container> ./emby-in-one --restore /app/data/eio-backup-xxxx.tar.gz.enc
docker restart <container>
```

The command line does not make another backup. The replaced files are kept in `data/restore/previous/`; delete them once everything works.

---

## FAQ

### Passthrough Upstream Login Failure (403)

 On a fresh installation no client identity has been captured yet, so passthrough upstreams stay offline and wait for a capture (no fabricated identity is used to log in). If the upstream requires a specific client identity:
 1. Log into Emby-in-One using any Emby client (Infuse, Emby iOS, etc.) with the **admin** account
 2. The proxy will automatically capture the client header arrays and retry login over the passthrough server
 3. Upon a successful log-in, this server's specific client identity will become persisted; requiring no manual re-attempts after future restarts
 4. Monitor logs mapping `source` fields to verify which header source was used (`last-success` = last successful headers, `override` = retry using captured headers, `no-identity` = no captured identity, login deferred)
 5. If the naturally captured client UA itself is also rejected by the upstream, explicitly log in using an allowed client to capture appropriate identities safely
 6. On a brand-new deployment where a seed login is not possible yet, switch to `custom` mode and define the identity explicitly

### Upstream Shows Offline / Login Timeout

`timeouts.login` (30s default) and `timeouts.healthCheck` (30s default) used to have no effect — every request inherited `timeouts.api`. Both are enforced now, and this is the most likely reason an upstream goes offline right after an upgrade:

- A login that takes longer than `timeouts.login` fails → the server shows offline. Raise it in "Global Settings" for upstreams that need 10–30s to log in
- Health-check probes only run for **offline** servers and are bounded by `timeouts.healthCheck`; a timeout merely means that round did not recover, and the next round retries — online servers are never marked offline by it
- These values can only tighten the timeout below `timeouts.api`; raise `api` as well to allow longer probes
- `Timeouts are now enforced` in the startup log means your config carries values below `api`

### Only Admin Login Can Capture Client UA

In passthrough mode, the proxy needs to capture the real client's UA / Device and other Emby identity headers. **Only when logging in with the admin account will the proxy capture and store these client header information**. Regular user logins do not trigger UA capture.

Reason: The admin is the only role that maps directly to the upstream Emby account. Only the admin's login session needs to maintain a real client identity to pass through to upstream servers. Regular users' requests are sent by the proxy using the admin's previously captured client identity.

If your passthrough upstream consistently fails to auto-login, please verify:
1. You have logged into Emby-in-One using a real Emby client (Infuse, Emby iOS, etc.) with the **admin** account
2. Open "UA Management → Recent Captures" to confirm an identity record
3. To change the captured client identity, log in once with the desired client using the admin account

### Playback 403 / 401

Possible causes:
- Upstream token expired → Click "Reconnect" in the admin panel
- Passthrough upstream refuses playback → Confirm the captured client identity under "UA Management"; when web playback fails, use the fault number on the error card to look up the server log
- Media merge switching → MediaSourceId translates precisely and points correctly to the mapped upstream

### Loading Delay / Incomplete Library Merging

- Default search grace period is 3 seconds — after the first server responds, up to 3 more seconds are allowed for remaining servers; timed-out server data is silently backfilled in the background
- If upstream servers have generally high latency, increase `searchGracePeriod` and `metadataGracePeriod` in the admin panel "Global Settings" or `config.yaml` `timeouts` section
- `latestGracePeriod` defaults to 0 (wait for all servers); set to a positive value if "Latest Added" on the home page loads slowly
- After a server times out twice in a row on the same kind of list, lists no longer wait out the full timeout for it and are marked incomplete; normal waiting resumes once it answers again
- "Latest Added" for a single library shows its previous result (at most 10 minutes old) while the server is slow or failing
- Check logs for `timeout` or `abort` keywords
- You can also increase `api` (single request timeout) and `global` (aggregation total timeout) values

### Admin Password Lost

The admin password is hashed with scrypt automatically when the service starts. Recovery methods:

**Method 1: Edit the effective config file** — Stop the service first, then change `admin.password` to the new plaintext password. After a restart the program stores it as a scrypt hash.

**Method 2: SSH menu** — Run `sudo emby-in-one` and select `8`. The menu restores the service to its previous running state after changing the password.

### Reverse Proxy Users Rate-Limited (429)

If all users receive `429 Too Many Requests` after 5 failed login attempts, `trustProxy` is not enabled:
1. Add `trustProxy: true` under the `server` section in `config.yaml`
2. Restart the service
3. Verify the reverse proxy **overwrites** `X-Real-IP` or `X-Forwarded-For` — with the appending form `$proxy_add_x_forwarded_for` a client can forge its IP (bypassing the limit, or locking someone else out). See [Reverse Proxy Trust](#reverse-proxy-trust-trustproxy)

### Docker Containers Fail to Reach Upstream

- Check if the upstream URL uses `localhost` → Inside a container, `localhost` points to the container itself. Use the host's actual IP or domain.
- To access host-machine services, use `host.docker.internal` (Docker Desktop) or the actual local IP address.

---

## Disclaimer

> **Notice**: This project communicates with upstream servers by simulating and masking Emby client behavior. There resides inherent risk of upstream operators or associated platforms detecting proxies and enforcing bans against your account or API Key. Utilization of this project equates to your self-assumption of these risks. The author bears zero responsibility for account bans, data loss, or other damages resulting from its use.

---

## Project Architecture (Developer Reference)

The main source and engineering entry points are shown below; individual files are not exhaustively listed. `config/` and `data/` are created or mounted at runtime; see [Data Directory Description](#data-directory-description).

```text
Emby-In-One/
├── cmd/emby-in-one/         Go entry point
├── internal/backend/       Aggregation, authorization, virtual IDs, playback, user data and admin APIs
├── public/
│   ├── embed.go            Embeds the admin panel, Web client and dependencies into the Go binary
│   ├── admin.html          Admin panel page
│   ├── admin.js            Main admin module
│   ├── admin-activity.js   Upstream viewing-activity management
│   ├── admin-playback.js   Read-only active playback panel
│   ├── admin-icons.js      Admin panel icons (generated)
│   ├── admin-reorder.js    Upstream server ordering
│   ├── admin-upstream.js   Upstream node form and actions
│   ├── admin-logs.js       Runtime logs and log level
│   ├── admin-series-repair.js Series repair
│   ├── admin-id-reset.js Reset all ID mappings
│   ├── admin-theme.js      Theme management
│   ├── admin-metrics.js    Real-time performance
│   ├── admin-backup.js     Backup and restore
│   ├── web/               Web client, playback sessions, subtitles and appearance modules
│   └── vendor/            Local static assets, including the maintained web/libmedia/ player and Worker/WASM files
├── web-src/                Maintained player shared-module sources, synchronized with vendor; not served directly
├── assets/                 Shared admin/Web Tailwind CSS build inputs
├── third_party/sqlite/     SQLite amalgamation used by the CGO build
├── scripts/                Docker deployment, image verification and release-policy helpers
├── .github/workflows/      Build checks, Release and Docker workflows
├── docs/                   Theme formats and example packages
├── legacy/                 V1.2.1 Node.js reference; excluded from the current Go build
├── go.mod / go.sum         Go module, required Go version and dependency checksums
├── package.json            Panel CSS build command
├── tailwind.config.js      Tailwind scanning and stylesheet build configuration
├── Dockerfile              Container build for Go and embedded static assets
├── docker-compose.yml      Docker deployment built from source
├── docker-compose.image.yml Docker deployment using a prebuilt image
├── eio-docker.sh           Managed Docker deployment and lifecycle operations
├── emby-in-one-cli.sh      SSH operations menu
├── install.sh              Docker installer supporting source/image modes
└── release-install.sh      Release binary installer
```

- See [DOCKER_EN.md](DOCKER_EN.md) for container deployment and operations.

---

## Star History

[![Star History Chart](https://api.star-history.com/svg?repos=ArizeSky/Emby-In-One&type=Date)](https://star-history.com/#ArizeSky/Emby-In-One&Date)

---

## License

GNU General Public License v3.0
