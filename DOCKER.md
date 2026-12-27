# Docker 部署与运维

[返回 README](README.md) · [English](DOCKER_EN.md)

当前已发布的稳定版官方镜像为 **`ghcr.io/arizesky/emby-in-one:v1.4.4`**（支持 `linux/amd64`、`linux/arm64`，多架构索引 digest 为 `sha256:6463b960fa27b0f407b1a626a0bf81121324cafb4be0a324f15e4ff135e30dd1`）。下方示例均固定到该版本；各版本功能与升级注意事项见[更新日志](Update.md)。

## 1. 选择一种部署方式

同一台机器请只选一种方式维护同一个实例，**不要让两个容器或 systemd 与容器同时读写同一份 `config/` 和 `data/`**。

| 方式 | 入口文件 / 命令 | 更新方式 | 适用场景 |
| --- | --- | --- | --- |
| **托管安装（推荐）** | `install.sh --mode image --image REF` | `eio-docker.sh update` 或 `sudo emby-in-one` | Linux 宿主机，希望自动管理备份、回滚与 SSH 菜单 |
| **手工 Compose（预构建镜像）** | `docker-compose.image.yml` | 修改 `.env.image` 中的镜像引用后 `pull` + `up -d --no-build` | 习惯自行用 Docker Compose 管理容器 |
| **本地源码构建** | `docker-compose.yml` 或 `install.sh --mode source` | 更新源码后重新构建并 `up -d` | 需要改代码，或自行编译测试版本 |
| **Release 二进制** | `release-install.sh` + systemd | `sudo emby-in-one` 或重新运行安装脚本 | 不使用容器，见 [README](README.md#快速安装) |

> `Emby-In-One-docker-v*.tar.gz` 是源码压缩包，不是镜像文件，不能直接 `docker load`。

## 2. 官方镜像与标签说明

- **镜像地址**：`ghcr.io/arizesky/emby-in-one`，公开可匿名拉取，无需登录 GHCR。
- **架构支持**：提供 `linux/amd64` 与 `linux/arm64`，Docker 会自动选择匹配的架构。ARMv7 / MIPS / RISC-V 设备请使用 Release 二进制或自行构建。
- **版本固定**：`latest` 指向当前稳定版（目前为 `v1.4.4`）。生产环境建议明确指定版本标签（如 `:v1.4.4`）或下方完整 `@sha256:...` 摘要，避免日后拉取时意外升级。
- **核验多架构摘要**（需要 Docker Buildx）：

```bash
IMAGE_REFERENCE='ghcr.io/arizesky/emby-in-one@sha256:6463b960fa27b0f407b1a626a0bf81121324cafb4be0a324f15e4ff135e30dd1'
docker buildx imagetools inspect "$IMAGE_REFERENCE"
```

## 3. 方式 A：托管安装（推荐）

适用于 Linux 宿主机（需要 root 权限以及 Docker、Docker Compose v2、Python 3、curl、flock、tar）。安装脚本会自动生成初始配置、锁定镜像摘要并安装管理命令，**不会在本机编译源码**。

```bash
git clone https://github.com/ArizeSky/Emby-In-One.git
cd Emby-In-One

sudo bash install.sh \
  --mode image \
  --image ghcr.io/arizesky/emby-in-one@sha256:6463b960fa27b0f407b1a626a0bf81121324cafb4be0a324f15e4ff135e30dd1
```

默认配置与常用管理命令：

- 默认部署目录：`/opt/emby-in-one`（可用 `--project-dir` 指定其他目录）
- 默认监听地址：`127.0.0.1:8096`（仅本机可访问，可通过 `--bind` / `--port` 调整，建议配合反向代理使用）
- 首次随机管理员密码：保存在 `/opt/emby-in-one/.eio-initial-password`（仅 root 可读）

```bash
# 查看首次密码与运行状态
sudo cat /opt/emby-in-one/.eio-initial-password
sudo bash /opt/emby-in-one/eio-docker.sh status

# 打开交互式 SSH 管理菜单
sudo env EIO_PROJECT_DIR=/opt/emby-in-one emby-in-one

# 升级到指定已发布镜像（替换为目标版本的标签或 digest）
sudo bash /opt/emby-in-one/eio-docker.sh update \
  --image ghcr.io/arizesky/emby-in-one@sha256:6463b960fa27b0f407b1a626a0bf81121324cafb4be0a324f15e4ff135e30dd1
```

**托管部署注意事项：**

- **自动备份与回滚**：执行 `update` 时会先拉取新镜像、确认停服，再完整备份 `config/` 与 `data/`（含 SQLite 的 WAL/SHM）；若新容器健康检查或版本校验失败，会自动回滚到旧镜像与配套数据快照。
- **挂载限制**：托管部署只使用标准的 `config/` 和 `data/` 两个挂载。如需备份到 NAS，建议在管理面板中配置 WebDAV / S3，或由宿主机定期复制 `data/backups/` 到外部目录，不要把 NAS 直接挂到 `data/` 下面，以免升级回滚移动目录时失败。
- **重置密码与卸载**：使用 `eio-docker.sh reset-password`（停服后经 stdin 改密，改完恢复原运行状态）和 `eio-docker.sh uninstall`（移除容器与服务，保留 `config/` 与 `data/`）。
- **不要与手工 Compose 混用**：托管部署与下面「方式 B」各自独立，不要对托管目录直接手改 Compose 启动。

## 4. 方式 B：手工 Docker Compose（预构建镜像）

以下示例面向 Linux + Docker Engine + Compose v2（macOS / Windows 的 Docker Desktop 主要用于开发测试）。

### 4.1 准备目录与配置文件

```bash
sudo mkdir -p /opt/emby-in-one/config /opt/emby-in-one/data
cd /opt/emby-in-one
```

将仓库中的 [docker-compose.image.yml](docker-compose.image.yml) 复制到 `/opt/emby-in-one/`（不要与源码构建用的 `docker-compose.yml` 混用），再创建 `config/config.yaml`，并**把密码占位符替换成强随机密码**：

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

设置目录权限（容器默认以 UID/GID `1000:1000` 运行）：

```bash
sudo chown -R 1000:1000 config data
sudo chmod 700 config data
sudo chmod 600 config/config.yaml
```

> `config/` 目录必须可写：程序会在启动和保存设置时原子更新 `config.yaml`（生成服务器 ID、保存密码哈希与面板配置），不要单独以只读方式挂载 `config.yaml`。如果自定义了 `dataDir`，必须填写**容器内路径**并做好对应挂载。

### 4.2 配置 `.env.image` 并启动

在 `/opt/emby-in-one/` 创建 `.env.image`：

```dotenv
EIO_IMAGE=ghcr.io/arizesky/emby-in-one@sha256:6463b960fa27b0f407b1a626a0bf81121324cafb4be0a324f15e4ff135e30dd1
EIO_BIND_ADDRESS=127.0.0.1
EIO_HTTP_PORT=8096
```

在部署目录启动并检查服务（后续示例共用 `dc` 函数，新开终端需重新定义）：

```bash
dc() { docker compose --env-file .env.image -f docker-compose.image.yml "$@"; }

dc config --quiet
dc pull
dc up -d --no-build
dc ps
dc exec -T emby-in-one /app/emby-in-one --version
curl -fsS http://127.0.0.1:8096/System/Info/Public
```

**网络与端口提示：**

- 示例默认仅监听宿主机回环地址 `127.0.0.1`。如通过宿主机 Nginx 反向代理访问，保持默认即可（反代配置见 [README](README.md#反向代理-nginx)）；若反代在另一个容器中，请通过共享 Docker 网络和服务名连接；如需远程直连，可将 `EIO_BIND_ADDRESS` 设为 `0.0.0.0` 并自行配置防火墙与 HTTPS。
- 只改宿主机端口（例如 `EIO_HTTP_PORT=18096`）时，容器内部仍监听 `8096`。若修改了 `config.yaml` 中的 `server.port`，需同步修改端口映射和 `HEALTHCHECK`。
- 确认健康后访问 `/admin/` 添加上游和普通用户，使用普通用户登录 `/web/`。`passthrough` 模式的上游需要管理员先用真实 Emby 客户端登录一次以采集身份，等待采集期间显示离线属于正常现象。

## 5. 日常管理、密码重置、备份与回滚

### 常用运维命令

```bash
dc restart emby-in-one
dc stop -t 60 emby-in-one
dc up -d --no-build
dc logs --since=30m --tail=200 emby-in-one
cid=$(dc ps -q emby-in-one)
docker inspect --format '{{.Config.Image}} {{.Image}} {{.State.Health.Status}}' "$cid"
```

- `pull` 只拉取镜像，`restart` 只重启旧容器；更换镜像、端口或挂载后必须用 `dc up -d --no-build` 重建容器。
- 容器内已内置全部管理面板与 Web 资源，不要额外挂载旧版 `public/` 覆盖。
- Docker 日志轮转只作用于容器标准输出，`data/emby-in-one.log` 的轮转配置见 [README](README.md#日志系统)。

### 忘记管理员密码（手工 Compose）

日常改密请直接在管理面板操作。忘记密码时，先停止容器，再用同版本镜像通过 stdin 重置（重置会清空已有代理 Token，所有客户端需重新登录）：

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

### 停服备份、升级与回滚（手工 Compose）

日常数据备份推荐直接使用管理面板的「备份与恢复」（支持本机 / S3 / WebDAV 定时备份与一键恢复）。在手工升级容器版本前，也可按以下步骤保留一份完整停服快照和旧镜像标签（**不要在运行中直接复制 `mappings.db`，也不要单独删掉 `-wal`/`-shm` 文件**）：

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

- **升级步骤**：查看目标版本[更新日志](Update.md) → 完成备份 → 修改 `.env.image` 中的 `EIO_IMAGE` → 执行 `dc pull && dc up -d --no-build` → 核验版本、登录与播放，观察无误后再清理旧镜像。
- **回滚步骤**：手工 Compose 无自动回滚。若新版本启动异常，先保留脱敏日志并停服，把 `EIO_IMAGE` 改回旧 digest 或本机标签 `emby-in-one-rollback:<时间戳>`，必要时连同升级前备份的 `config/` 与 `data/` 一并还原（旧版本不一定兼容新版本改过的数据库结构），再 `dc up -d --no-build` 启动。

## 6. 方式 C：本地源码构建

需要自行修改源码或编译指定提交时，可使用仓库根目录的 [docker-compose.yml](docker-compose.yml)（或托管脚本 `sudo bash install.sh --mode source`）。编译过程在构建容器内完成，宿主机不需要安装 Go，但需要预留 CPU/内存并能访问基础镜像和 Debian 软件源。

在干净的源码目录准备好 `config/` 与 `data/` 后执行：

```bash
VERSION="local-$(git rev-parse --short=12 HEAD)"
docker compose config --quiet
docker compose build --build-arg VERSION="$VERSION"
docker compose up -d --no-build
docker compose exec -T emby-in-one /app/emby-in-one --version
```

`docker-compose.yml` 同样默认只监听 `127.0.0.1:8096`，可通过环境变量 `EIO_BIND_ADDRESS` 和 `EIO_HTTP_PORT` 调整。托管源码部署后续升级使用 `eio-docker.sh update --source-dir <源码目录>`。

## 7. 迁移、卸载与常见故障

- **源码构建与预构建镜像互换**：先停服备份 `config/` 和 `data/`，复制到新目录并核对 `1000:1000` 属主后用目标方式启动，确认正常后再移除旧容器；切勿让两个实例同时读写同一份数据库。
- **卸载**：手工 Compose 执行 `dc down` 只移除容器和网络，不会删除宿主机的 `config/` 和 `data/` 目录（请勿随意使用 `down -v`）。
- **`manifest unknown` / `not found`**：核对镜像标签或摘要是否拼写正确，或目标版本是否已发布对应 GHCR 镜像。
- **`no matching manifest` / `exec format error`**：当前宿主机架构不在官方镜像支持的 `amd64` / `arm64` 范围内，请改用对应架构的 Release 二进制或自行构建。
- **`permission denied` / 不断重启**：检查 `config/` 与 `data/` 是否属于 UID `1000` 且可写；开启 SELinux 的系统请按需为挂载补充 `:Z` 标签，不要用 `chmod 777` 或 `--privileged` 绕过。
- **容器运行中但状态为 `unhealthy`**：检查 `config.yaml` 中的 `server.port` 是否与健康检查一致、首次启动是否仍在初始化数据库，并查看 `dc logs` 定位具体报错。
- **容器内连不上上游**：容器里的 `localhost` / `127.0.0.1` 指向容器自身而非宿主机，请改用宿主机实际 IP、域名或 `host.docker.internal`；若宿主机有代理或 VPN，需确认 Docker 网段是否被正确路由。
