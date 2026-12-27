# Docker Deployment and Operations

[README](README_EN.md) · [中文](DOCKER.md)

The current published stable image is **`ghcr.io/arizesky/emby-in-one:v1.4.4`** (`linux/amd64` and `linux/arm64`, multi-platform index digest `sha256:6463b960fa27b0f407b1a626a0bf81121324cafb4be0a324f15e4ff135e30dd1`). The examples below pin that digest; see the [changelog](Update.md) for per-version changes and upgrade notes.

## 1. Choose One Deployment Route

Pick one route per instance and **never let two containers — or systemd and a container — share the same writable `config/` and `data/` directories**.

| Route | Entry point | Updates | Use case |
| --- | --- | --- | --- |
| **Managed install (recommended)** | `install.sh --mode image --image REF` | `eio-docker.sh update` or `sudo emby-in-one` | Linux hosts wanting automatic backups, rollback and the SSH menu |
| **Manual Compose (prebuilt image)** | `docker-compose.image.yml` | Update `.env.image`, then `pull` + `up -d --no-build` | Users who prefer managing Docker Compose directly |
| **Local source build** | `docker-compose.yml` or `install.sh --mode source` | Update source, rebuild, then `up -d` | Custom code changes or local test builds |
| **Release binary** | `release-install.sh` + systemd | `sudo emby-in-one` or rerun installer | Non-container Linux installs; see [README](README_EN.md#quick-installation) |

> `Emby-In-One-docker-v*.tar.gz` is a source archive, not a `docker load` image.

## 2. Official Image and Tags

- **Registry**: `ghcr.io/arizesky/emby-in-one`, publicly pullable without logging in to GHCR.
- **Architectures**: `linux/amd64` and `linux/arm64` (Docker picks the matching platform automatically). For ARMv7 / MIPS / RISC-V hosts, use the Release binary or build locally.
- **Pinning versions**: `latest` points to the current stable release (`v1.4.4`). In production, pin a version tag (`:v1.4.4`) or the full `@sha256:...` digest so future pulls do not upgrade unexpectedly.
- **Inspect the multi-platform digest** (requires Docker Buildx):

```bash
IMAGE_REFERENCE='ghcr.io/arizesky/emby-in-one@sha256:6463b960fa27b0f407b1a626a0bf81121324cafb4be0a324f15e4ff135e30dd1'
docker buildx imagetools inspect "$IMAGE_REFERENCE"
```

## 3. Option A: Managed Installation (Recommended)

Designed for Linux hosts with root access plus Docker, Docker Compose v2, Python 3, `curl`, `flock` and `tar`. The installer creates initial config, pins the resolved image digest, and installs the management helper **without compiling source locally**.

```bash
git clone https://github.com/ArizeSky/Emby-In-One.git
cd Emby-In-One

sudo bash install.sh \
  --mode image \
  --image ghcr.io/arizesky/emby-in-one@sha256:6463b960fa27b0f407b1a626a0bf81121324cafb4be0a324f15e4ff135e30dd1
```

Defaults and common commands:

- Default directory: `/opt/emby-in-one` (override with `--project-dir`)
- Default listener: `127.0.0.1:8096` (loopback only; adjust with `--bind` / `--port`, and prefer a reverse proxy for remote access)
- Initial random admin password: saved in `/opt/emby-in-one/.eio-initial-password` (root-only)

```bash
# Read the initial password and check status
sudo cat /opt/emby-in-one/.eio-initial-password
sudo bash /opt/emby-in-one/eio-docker.sh status

# Open the interactive SSH menu
sudo env EIO_PROJECT_DIR=/opt/emby-in-one emby-in-one

# Upgrade to another published image (replace with the target tag or digest)
sudo bash /opt/emby-in-one/eio-docker.sh update \
  --image ghcr.io/arizesky/emby-in-one@sha256:6463b960fa27b0f407b1a626a0bf81121324cafb4be0a324f15e4ff135e30dd1
```

**Notes for managed deployments:**

- **Automatic backup and rollback**: `update` pulls the new image first, verifies the container stopped, and snapshots `config/` and `data/` (including SQLite WAL/SHM). If health or version checks fail, it automatically restores the previous image and paired data snapshot.
- **Mount layout**: managed Docker supports only the standard `config/` and `data/` mounts. For NAS backups, configure WebDAV or S3 in the admin panel, or copy completed files from `data/backups/` on the host — do not mount a NAS inside `data/`, as rollback moves that directory.
- **Password reset and uninstall**: use `eio-docker.sh reset-password` (stops the container, reads the new password from stdin, and restores the prior state) and `eio-docker.sh uninstall` (removes the container/service while keeping `config/` and `data/`).
- **Do not mix with manual Compose**: keep managed installations separate from Option B below.

## 4. Option B: Manual Docker Compose (Prebuilt Image)

The steps below target Linux with Docker Engine and Compose v2 (Docker Desktop on macOS/Windows is mainly for development and testing).

### 4.1 Prepare Directories and Configuration

```bash
sudo mkdir -p /opt/emby-in-one/config /opt/emby-in-one/data
cd /opt/emby-in-one
```

Copy [docker-compose.image.yml](docker-compose.image.yml) from the repository into `/opt/emby-in-one/` (do not combine it with the source-build `docker-compose.yml`), then create `config/config.yaml` and **replace the password placeholder with a strong random password**:

```yaml
server:
  port: 8096
  name: "Emby-In-One"
  trustProxy: false
admin:
  username: "admin"
  password: "REPLACE_WITH_A_STRONG_RANDOM_PASSWORD"
playback:
  mode: "proxy"
proxies: []
upstream: []
```

Set directory ownership and permissions (the container runs as UID/GID `1000:1000`):

```bash
sudo chown -R 1000:1000 config data
sudo chmod 700 config data
sudo chmod 600 config/config.yaml
```

> Keep the whole `config/` directory writable: the server atomically updates `config.yaml` to store its generated server ID, password hash and panel settings. Do not mount `config.yaml` read-only. If you set a custom `dataDir`, it must be a **container path** backed by a persistent mount.

### 4.2 Create `.env.image` and Start

Create `/opt/emby-in-one/.env.image`:

```dotenv
EIO_IMAGE=ghcr.io/arizesky/emby-in-one@sha256:6463b960fa27b0f407b1a626a0bf81121324cafb4be0a324f15e4ff135e30dd1
EIO_BIND_ADDRESS=127.0.0.1
EIO_HTTP_PORT=8096
```

Start and verify from the deployment directory (redefine the `dc` helper in new shell sessions):

```bash
dc() { docker compose --env-file .env.image -f docker-compose.image.yml "$@"; }

dc config --quiet
dc pull
dc up -d --no-build
dc ps
dc exec -T emby-in-one /app/emby-in-one --version
curl -fsS http://127.0.0.1:8096/System/Info/Public
```

**Networking and ports:**

- The example binds only to host loopback (`127.0.0.1`). Keep this default behind a host reverse proxy (see [Reverse Proxy (Nginx)](README_EN.md#reverse-proxy-nginx)); if the proxy runs in another container, connect over a shared Docker network using the service name. For direct remote access, set `EIO_BIND_ADDRESS=0.0.0.0` with a firewall and TLS.
- Changing only `EIO_HTTP_PORT` (for example `18096`) keeps the container listening on `8096`. If you change `server.port` in `config.yaml`, also update the port mapping and `HEALTHCHECK`.
- Once healthy, open `/admin/` to add upstreams and regular users, then sign in to `/web/` as a regular user. `passthrough` upstreams stay offline until an admin logs in once with a real Emby client to capture its identity — this is normal.

## 5. Routine Operations, Password Reset, Backup and Rollback

### Common Commands

```bash
dc restart emby-in-one
dc stop -t 60 emby-in-one
dc up -d --no-build
dc logs --since=30m --tail=200 emby-in-one
cid=$(dc ps -q emby-in-one)
docker inspect --format '{{.Config.Image}} {{.Image}} {{.State.Health.Status}}' "$cid"
```

- `pull` only downloads images and `restart` reuses the existing container; always run `dc up -d --no-build` to apply a new image, port or mount change.
- UI assets are bundled inside the image; do not mount an older `public/` directory over them.
- Docker log rotation covers stdout only; application log rotation under `data/emby-in-one.log` is configured as described in [Logging System](README_EN.md#logging-system).

### Resetting a Forgotten Admin Password (Manual Compose)

For normal changes, use the admin panel. If locked out, stop the container first and run `--reset-password -` via stdin using the same image (this revokes existing proxy tokens, so clients must sign in again):

```bash
cid=$(dc ps --all -q emby-in-one) || exit 1
dc stop -t 60 emby-in-one || exit 1
test "$(docker inspect --format '{{.State.Status}}' "$cid")" = exited || { echo 'Container is not stopped' >&2; exit 1; }

read -r -s -p 'New administrator password: ' new_password; printf '\n'
if printf '%s\n' "$new_password" | dc run --rm --no-deps -T emby-in-one /app/emby-in-one --reset-password -; then
  unset new_password
  dc up -d --no-build
else
  unset new_password
  echo 'Password reset failed; inspect the error before restarting.' >&2
fi
```

### Backup, Upgrade and Rollback (Manual Compose)

For routine backups, use "Backup and Restore" in the admin panel (local / S3 / WebDAV schedules and one-click restore). Before a manual image upgrade, stop the container to take a clean snapshot and tag the current image for rollback (**never copy a live `mappings.db` or delete `-wal`/`-shm` files**):

```bash
stamp=$(date -u +%Y%m%dT%H%M%SZ)
cid=$(dc ps -q emby-in-one)
old_id=$(docker inspect --format '{{.Image}}' "$cid")
docker image tag "$old_id" "emby-in-one-rollback:$stamp"

sudo install -d -m 700 /opt/emby-in-one-backups
dc stop -t 60 emby-in-one || exit 1
test "$(docker inspect --format '{{.State.Status}}' "$cid")" = exited || { echo 'Container is not stopped' >&2; exit 1; }
sudo sh -c 'umask 077; tar -C /opt/emby-in-one -czf "$1" config data docker-compose.image.yml .env.image' \
  sh "/opt/emby-in-one-backups/$stamp.tar.gz"
dc up -d --no-build
```

- **Upgrade**: review the [changelog](Update.md) → back up → update `EIO_IMAGE` in `.env.image` → run `dc pull && dc up -d --no-build` → verify version, login and playback before pruning old images.
- **Rollback**: manual Compose has no automatic rollback. Save redacted logs, stop the container, switch `EIO_IMAGE` back to the previous digest or `emby-in-one-rollback:<timestamp>`, restore the matching pre-upgrade `config/` and `data/` backup if database schema changed, and start with `dc up -d --no-build`.

## 6. Option C: Local Source Build

When modifying code or building a specific commit, use [docker-compose.yml](docker-compose.yml) (or `sudo bash install.sh --mode source`). Go and C compilation happens inside the builder image, so Go does not need to be installed on the host, though sufficient build resources and access to base images/Debian repositories are required.

With `config/` and `data/` ready in a clean checkout:

```bash
VERSION="local-$(git rev-parse --short=12 HEAD)"
docker compose config --quiet
docker compose build --build-arg VERSION="$VERSION"
docker compose up -d --no-build
docker compose exec -T emby-in-one /app/emby-in-one --version
```

`docker-compose.yml` also binds `127.0.0.1:8096` by default (`EIO_BIND_ADDRESS` and `EIO_HTTP_PORT` can override it). Managed source installs upgrade with `eio-docker.sh update --source-dir <source-dir>`.

## 7. Migration, Removal and Troubleshooting

- **Switching between source build and prebuilt image**: stop the old container, back up `config/` and `data/`, copy them to the new directory with `1000:1000` ownership, start the new deployment and verify before removing the old one. Never run two instances against the same database.
- **Removal**: `dc down` removes the container and network while keeping bind-mounted `config/` and `data/` directories (avoid `down -v`).
- **`manifest unknown` / `not found`**: verify the tag or digest spelling and confirm that the target version has a published GHCR image.
- **`no matching manifest` / `exec format error`**: the host architecture is outside the published `amd64` / `arm64` images; use the matching Release binary or build locally.
- **`permission denied` / restart loops**: verify `config/` and `data/` are owned by UID `1000` and writable; on SELinux hosts add `:Z` mount labels as needed instead of using `chmod 777` or `--privileged`.
- **Running but `unhealthy`**: check that `server.port` matches the health check, allow time for initial database setup, and inspect `dc logs`.
- **Cannot reach upstream from container**: `localhost` / `127.0.0.1` inside a container refers to the container itself; use the host IP, domain name, or `host.docker.internal`, and verify Docker traffic is routed properly if the host uses a VPN or proxy.
