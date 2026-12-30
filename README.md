# Emby-In-One

> **当前稳定版：V1.4.4** | **最新预览版：V1.4.5-rc1**

[![License: GPL v3](https://img.shields.io/github/license/ArizeSky/Emby-In-One?color=blue)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27.5+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![SQLite](https://img.shields.io/badge/SQLite-3-003B57?logo=sqlite&logoColor=white)](https://www.sqlite.org/)
[![Docker](https://img.shields.io/badge/Docker-20.10+-2496ED?logo=docker&logoColor=white)](https://www.docker.com/)
[![GitHub Release](https://img.shields.io/github/v/release/ArizeSky/Emby-In-One?color=green)](https://github.com/ArizeSky/Emby-In-One/releases)
[![GitHub Stars](https://img.shields.io/github/stars/ArizeSky/Emby-In-One?style=social)](https://github.com/ArizeSky/Emby-In-One)

[Docker 部署与运维](DOCKER.md) | [更新日志](Update.md) | [English README](README_EN.md) | [安全策略](SECURITY.md) | [V1.2.1 旧版文档](README_V1.2.1.md) | [GitHub](https://github.com/ArizeSky/Emby-In-One)

基于Go语言实现的多台 Emby 服务器聚合代理，将多个上游 Emby 服务器的媒体库合并为一个统一入口，支持任何标准 Emby 客户端访问。支持多用户管理、独立观看历史、UA伪装、并发播放数限制和角色权限隔离。

## 目录

- [预览](#预览)
- [功能概览](#功能概览)
- [快速安装](#快速安装)
- [反向代理 (Nginx)](#反向代理-nginx)
- [系统要求](#系统要求)
- [配置文件说明](#配置文件说明)
- [多用户管理](#多用户管理)
- [进阶配置与核心原理](#进阶配置与核心原理)
- [健康检查](#健康检查)
- [安全加固](#安全加固)
- [日志系统](#日志系统)
- [管理面板](#管理面板)
- [SSH 管理菜单](#ssh-管理菜单)
- [数据目录说明](#数据目录说明)
- [备份与恢复](#备份与恢复)
- [常见问题](#常见问题)
- [免责声明](#免责声明)
- [项目架构](#项目架构-供开发者查阅)
- [Star History](#star-history)
- [许可证](#许可证)

## 预览

![预览图1](https://cdn.nodeimage.com/i/D293pIQcFNx4gXkfskPbnXFzmgCQ1JPx.webp)
![预览图2](https://cdn.nodeimage.com/i/iDAXrYaIXdm9efhwl2BtqJjRUmGfTSKU.webp)
![预览图3](https://cdn.nodeimage.com/i/K4jhTTMjv8rkHYiPNbXKUC0kXIzAXgq0.webp)
![预览图4](https://cdn.nodeimage.com/i/jCilzHTw7vzRJYaQFtbvd8ZOEaTxZvk6.webp)

> 图床服务由 [NodeImage](https://www.nodeimage.com) 提供，感谢支持。

---

## 功能概览

> 当前稳定版为 V1.4.4；本文档同步涵盖 V1.4.5-rc1 的最新功能与改动，各版本差异见[更新日志](Update.md)。

**聚合与代理**

- **多服务器聚合** — 同时查询多台 Emby 上游，合并媒体库与搜索结果，慢服务器不会拖慢整体；某台上游离线时自动改用其他在线副本。
- **智能去重** — 同一影片或剧集合并为一条，保留多版本片源，按元数据优先级选择展示信息。
- **播放转发** — 默认由本站转发媒体流，支持 HLS 与 Range；也可把 STRM 外链交给播放器直接下载，或为单台上游开启直连，详见[播放模式详解](#播放模式详解)。
- **客户端身份** — 使用管理员真实客户端的身份与上游通信，或为每台上游自定义身份；采集到身份前不登录上游，避免产生虚假设备记录。
- **网络代理池** — 每台上游可单独配置 HTTP/HTTPS 代理，并可一键测试连通性；代理不可用时停止连接该上游，不会改为直连。
- **会话稳定** — 本站登录不会因长时间空闲失效，上游 Token 过期时自动重新登录。

**多用户**

- **独立账户** — 普通用户拥有独立的观看进度、已看状态、收藏、继续观看和接下来观看，详见[独立观看历史](#独立观看历史)。
- **权限与限制** — 按用户分配可访问的上游、内容分级上限和首页隐藏的媒体库；每台上游可限制最大并发播放数。
- **Emby 客户端兼容** — 标准 Emby 客户端可直接连接，已看、进度、继续观看和首页设置都按各用户自己的记录处理。

**内置 Web 客户端**

- **浏览与界面** — 在浏览器中浏览媒体库、搜索、收藏和继续观看；影院式界面按海报取色、以 Logo 作标题（可切换为文字标题），「继续观看」使用横版卡片；支持明暗主题与主题包、手机端底部导航，并可安装为桌面应用（PWA）。
- **播放** — 多版本、音轨与文本 / ASS / PGS 字幕；字幕时间轴微调、样式调整和本地导入；章节跳转、跳过片头片尾、下一集倒计时；倍速、画中画和播放信息面板。
- **连续播放** — 同剧切集复用剧集列表。普通播放时，列表完整且下一集明确后，播放器会短暂缓存下一集详情，不会提前播放或下载视频。若详情页提示版本列表不完整，可点“重试”等待慢速来源。
- **外部播放器** — 生成短期有效的单文件链接，或一键唤起 IINA、Infuse、VLC、PotPlayer、MPV 等本机播放器。
- **一起看与播放列表** — 可选的同步观看房间；可混合多台上游条目的个人播放列表和共享合集。

**运维**

- **管理面板与 SSH 菜单** — 在 Web 管理面板或 SSH 菜单中管理上游、用户与设置，支持二进制与 Docker 部署；Release 安装器升级前自动备份，新版本启动失败时自动恢复。
- **实时性能与低配模式** — 面板展示近 5 分钟 CPU、内存、在途请求与转发流量；面向 1–2 核、1–2 GB 内存主机提供低配模式，可在面板中一键重启生效。
- **剧集修复与 ID 重置** — 支持对单部串剧或缺失来源的剧集重新整理，也支持备份后重置全部 ID 映射并迁移收藏与观看进度。
- **动态日志级别** — 可在管理面板实时切换日志级别（立即生效，重启后恢复默认），支持在线筛选、下载与清空。
- **备份与恢复** — 在管理面板手动或定时备份配置、用户与观看记录，可保存到本机目录、S3 兼容存储和 WebDAV，支持加密，并可在面板中一键恢复，详见[备份与恢复](#备份与恢复)。

---

## 快速安装

以下方式任选一种；已有部署请先核对目录和端口，不要让两个实例共用可写配置或数据。

| 安装方式 | 适用场景 | 是否需要本机编译 |
| --- | --- | --- |
| **方式一：Release 二进制（首推）** | 常规 Linux 部署，使用 systemd 管理 | 否 |
| **方式二：Docker 预构建镜像** | 希望使用容器部署和管理 | 否 |
| **方式三：Docker 源码构建** | 修改源码或自行构建镜像 | 是 |
| **方式四：Go 源码运行** | 开发与调试 | 是 |

> **版本选择**：当前稳定版为 **V1.4.4**。二进制安装默认选择最新稳定 Release，其他版本需显式指定。年龄分级限制见[更新日志](Update.md)。

### 方式一：Release 二进制一键安装（首推）

自动下载适合当前 CPU 架构的预编译二进制，无需安装 Go 编译环境。

```bash
curl -fsSL -o release-install.sh https://raw.githubusercontent.com/ArizeSky/Emby-In-One/main/release-install.sh
sudo bash release-install.sh
```

安装或升级到指定版本：

```bash
sudo bash release-install.sh V1.4.4
```

安装脚本会初始化 `/opt/emby-in-one/{config,data,log}`、生成随机管理员密码，并安装 systemd 服务。安装完成后，按终端提示保存初始密码并访问管理面板；成功安装管理脚本后，可用 `sudo emby-in-one` 打开 SSH 管理菜单。

升级时，Release 安装器会先确认旧服务停止，并备份实际生效的配置与数据（含 SQLite 的 WAL/SHM）；新版本未通过启动检查时，安装器会先停止它，再恢复旧版本与备份。

> 历史 V1.4.3 官方二进制的 `--version` 显示为 `dev`，不代表安装了开发分支。

### 方式二：Docker 预构建镜像（无需本机编译）

**`ghcr.io/arizesky/emby-in-one:v1.4.4`** 随 V1.4.4 Release 一同发布，支持 **linux/amd64、linux/arm64**，Docker 会自动选择对应架构。固定 digest 与核验方法见 [Docker 文档](DOCKER.md)。

获取当前仓库中的安装工具，然后明确选择镜像安装模式：

```bash
git clone https://github.com/ArizeSky/Emby-In-One.git
cd Emby-In-One

sudo bash install.sh \
  --mode image \
  --image ghcr.io/arizesky/emby-in-one:v1.4.4
```

此方式只拉取预构建镜像，**不会编译项目源码**；安装器会将所选镜像解析并锁定为 digest，后续更新也保持镜像部署路线。

- 默认部署目录：`/opt/emby-in-one`
- 默认监听地址：`127.0.0.1:8096`，不直接暴露公网
- 管理员用户名：`admin`
- 首次随机密码：保存在部署目录的 `.eio-initial-password`，仅 root 可读，不输出到安装日志

查看首次密码和服务状态：

```bash
sudo cat /opt/emby-in-one/.eio-initial-password
sudo bash /opt/emby-in-one/eio-docker.sh status
```

> `latest` 指向当前稳定版，部署时建议明确指定版本或固定 digest。手动 Compose、固定 digest、更新与恢复操作见 [Docker 部署与运维](DOCKER.md)。

### 方式三：Docker 源码构建（适合开发者）

需要修改代码或自行构建镜像时，使用完整项目源码：

```bash
git clone https://github.com/ArizeSky/Emby-In-One.git
cd Emby-In-One

sudo bash install.sh --mode source
```

此方式会在本机编译，需预留构建资源并能访问基础镜像及依赖软件源。普通源码构建默认标识为 `dev`，不代表某个正式 Release。

> 仅希望运行项目、无需修改源码的用户，优先选择方式一或方式二。手动构建与 Compose 配置见 [Docker 部署与运维](DOCKER.md)。

### 方式四：Go 源码运行（适合开发者）

需要 Go 1.27.5+ 和 C 编译链，SQLite 使用 CGO（Debian/Ubuntu 可运行 `sudo apt install build-essential` 安装 C 编译链）。

Docker 源码安装使用构建镜像内的 Go，宿主机无需安装 Go。直接运行源码时，较旧的 Go 可通过 `GOTOOLCHAIN=auto` 下载工具链。离线或下载失败时，请预装 Go 1.27.5 或更高版本，再在项目目录运行 `go version` 确认。

```bash
mkdir -p config data
# 按下方「配置文件说明」创建 config/config.yaml
go run ./cmd/emby-in-one
```

### 安装后的访问方式

- **站点首页**：访问 `/` 可打开 Web 客户端或管理面板。Emby 客户端使用站点基址连接。
- **管理面板**：`/admin/`，使用管理员账号。
- **Web 客户端**：`/web/`，使用管理员创建的普通用户；管理员账号不能登录 Web 客户端。
- **Web 外观**：支持明亮/暗色/跟随系统，默认暗色；播放器保持深色。管理员可安装、更新、启停、设置默认及预览主题包（上传单一 ZIP，上限 1.5 MiB）；包内只允许受限配色、圆角、密度及 PNG/JPEG，不执行代码。登录用户的偏好保存在账号中，登录/刷新时跨设备读取；匿名偏好仅本机缓存。见[主题包指南](docs/web-theme-format.md)。
- **播放器主题 v2**：支持已播、缓冲、底轨和滑块配色，兼容 v1 包。见[v2 格式说明](docs/web-theme-format-v2.md)和[完整示例](docs/theme-example-v2/)。
- **实验性大缓存**：在管理面板全局设置开启 `playback.dualCache`，默认关闭，仅适用于符合条件的 MSE 点播；HLS、非 MSE 与纯音频容器不在完整准入覆盖范围内。支持 H.264/HEVC 的 TS（HEVC 取决于浏览器的 MSE 支持）；严格计划暂不支持的媒体（如播放中途更换编码参数的 TS）会自动改用普通 MSE 播放同一直连流，播放信息面板显示「未启用」及原因。300MB 预算不含浏览器内部 SourceBuffer 内存，120 秒是上限而非保证。
- **一起看（可选）**：在 `config.yaml` 的 `playback` 下设置 `watchParty: true` 后启用，默认关闭；房间只保存在内存中，重启后需要重新创建。
- **Emby 客户端**：填写实际对外提供服务的地址。

Docker 托管安装默认仅监听本机。远程初次访问可建立 SSH 隧道，在自己的电脑执行：

```bash
ssh -L 18096:127.0.0.1:8096 用户名@服务器IP
```

然后打开 `http://127.0.0.1:18096/admin/`。二进制部署默认监听 `8096`，也可通过 SSH 隧道访问。

长期使用建议通过 [HTTPS 反向代理](#反向代理-nginx)提供访问。Docker 托管安装可用 `--bind 0.0.0.0` 监听所有 IPv4 网卡，并自行配置访问控制；手工 Compose 可通过 `EIO_BIND_ADDRESS` 和 `EIO_HTTP_PORT` 设置宿主机地址和端口。不要将管理入口无保护地暴露公网。

> 旧版 Node.js V1.2.1 的安装与使用见 [旧版文档](README_V1.2.1.md)；仓库 `legacy/` 仅供参考，不参与 Go 版构建或安装。

---

### URL 中的凭据策略

- **API 请求**优先使用 `X-Emby-Token` 请求头；`api_key` 查询参数仅为 Emby 客户端兼容保留，服务端日志、错误响应与重定向不会回显它。
- **图片、字幕等由浏览器元素直接加载的地址**使用 `api_key` 查询参数（元素请求无法自定义请求头），这是兼容契约的一部分；它们只授予当前账号可见范围内的资源。
- **播放凭据**：网页播放凭据绑定本次播放地址，可随 `api_key` 或认证请求头发送。外部播放器链接在首次成功取流后激活，有效期内可继续用同一链接读取该文件，直至过期或被撤销。
- 反向代理、CDN 与访问日志属于该策略之外的一环：请按下文「访问日志里的凭据」处理查询参数。

## 反向代理 (Nginx)

本项目自身监听 `8096`（HTTP）。生产环境建议放在 Nginx 之后，由 Nginx 终止 TLS 并转发。下面是一份可直接使用的完整配置。

### 1. 先在后端开启 `trustProxy`

开启 `server.trustProxy: true` 后，登录限速优先取 `X-Real-IP`，其次取 `X-Forwarded-For` 的第一项；`/System/Info/Public` 也会使用 `X-Forwarded-Proto` 和 `X-Forwarded-Host`。关闭时，限速按 TCP 对端 IP，公开地址按收到的 `Host` 和后端连接协议计算。

`config/config.yaml`：

```yaml
server:
  port: 8096
  trustProxy: true
```

> 安全前提：`trustProxy` 只在“后端仅能被你自己的 Nginx 访问”时开启。若 `8096` 直接暴露公网，任何人都能伪造 `X-Real-IP` 绕过登录限速。

### 2. Nginx 配置

`/etc/nginx/conf.d/emby-in-one.conf`（位于 `http {}` 上下文，`conf.d` 默认即是）：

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
    http2 on;                    # nginx < 1.25.1 请改为：listen 443 ssl http2;
    server_name media.example.com;

    ssl_certificate     /etc/letsencrypt/live/media.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/media.example.com/privkey.pem;
    ssl_protocols       TLSv1.2 TLSv1.3;
    ssl_ciphers         HIGH:!aNULL:!MD5;
    ssl_session_cache   shared:SSL:10m;

    # HSTS 只在确认整站 HTTPS 长期可用后启用；建议先 max-age=300 验证，再逐步加长。
    # 启用后浏览器会强制该域名走 HTTPS，撤销期间会以 hard-fail 拦截访问。
    # add_header Strict-Transport-Security "max-age=300" always;

    # 请求体：后端对 API 请求自身限制 2 MiB，这里给余量避免 Nginx 先返回 413
    client_max_body_size 16m;
    # Emby 的 token / UA 等头部较长
    large_client_header_buffers 4 16k;

    # ---- 转发到 Emby-In-One ----
    proxy_http_version 1.1;
    proxy_set_header Host              $host;
    proxy_set_header X-Real-IP         $remote_addr;
    proxy_set_header X-Forwarded-For   $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-Host  $host;
    # 空 Connection 让 upstream keepalive 生效（后端未实现 WebSocket，无需 Upgrade）
    proxy_set_header Connection        "";

    # 长时播放：放宽超时
    proxy_connect_timeout 60s;
    proxy_send_timeout    3600s;
    proxy_read_timeout    3600s;
    send_timeout          3600s;

    # 媒体流不缓冲、不落盘：边收边发，保证拖动(seek)与长时间播放
    proxy_buffering         off;
    proxy_request_buffering off;
    proxy_max_temp_file_size 0;

    # Range / If-Range 透传（Nginx 默认已转发客户端头，此处显式写出便于理解）
    proxy_set_header Range    $http_range;
    proxy_set_header If-Range $http_if_range;

    # ⚠ 切勿隐藏后端为 /web/ 设置的以下响应头，否则 WASM 播放器的
    #   SharedArrayBuffer（多线程解码）会失效：
    #     Cross-Origin-Opener-Policy: same-origin
    #     Cross-Origin-Embedder-Policy: require-corp
    #   不要配置 proxy_hide_header Cross-Origin-*。

    location / {
        proxy_pass http://emby_in_one;
    }
}
```

替换 `media.example.com` 与证书路径后重载：

```bash
sudo nginx -t && sudo systemctl reload nginx
```

随后访问 `https://media.example.com/web`（Web 客户端）与 `https://media.example.com/admin`（管理面板）。

### 3. 关键点说明

- **必须用 HTTPS**：`/web` 播放器依赖 `SharedArrayBuffer`，而它只在安全上下文（HTTPS 或 localhost）下可用；纯 HTTP 部署会让 WASM 多线程解码退化。
- **不要剥离 COOP/COEP**：这两个头由后端针对 `/web/` 设置，是 `SharedArrayBuffer` 的前提；Nginx 默认原样透传，只要不写 `proxy_hide_header` 即可。
- **流式必须关缓冲**：`proxy_buffering off` + 大 `proxy_read_timeout` 保证 HLS/直连大文件边收边发，拖动与长时间播放不中断。
- **`trustProxy` 与限速**：开启后登录限速按真实客户端 IP 计算；未开启则所有经 Nginx 的请求共享同一个 IP 额度。
- **WebSocket**：后端目前不实现 WebSocket，Emby 客户端经本代理时实时推送 / 遥控类特性会退化；Nginx 侧无需额外 Upgrade 配置。
- **仅 HTTP（无 TLS）**：若确实不做 TLS，可删掉 80→443 跳转，把 `listen 443 ssl...` 的 server 块改成 `listen 80;` 并去掉 `ssl_*` 指令；但会失去 WASM 多线程（见上）。
- **HSTS**：确认域名和证书可长期提供 HTTPS 后，可取消示例中 HSTS 指令的注释。先用 `max-age=300` 验证。
- **访问日志里的凭据**：普通 API 令牌走请求头；图片/字幕/播放元素沿用 Emby 兼容的 `api_key` 查询参数；外部播放票据与严格播放能力是短时 URL 凭据。反代若记录完整 query，请对 `api_key`、`X-Emby-Token`、播放票据参数做脱敏（例如 Nginx `log_format` 中不记录 `$request` 的 query，或使用去除参数的自定义变量）。

---

## 系统要求

**Release 二进制部署（推荐）：**
- Linux，使用 systemd，支持 amd64、arm64、ARMv7、mips、mipsle、riscv64。
- 无需 Go 编译环境，直接运行预编译二进制

**Docker 部署：**
- Docker 20.10+，Docker Compose v2；预构建镜像目前面向 linux/amd64、linux/arm64
- 拉镜像无需 Go/C 编译环境；本地构建需额外 CPU/内存及基础镜像、软件源网络，不与运行时资源需求混为一谈
- Linux：Debian 11/12/13、Ubuntu 22/24（推荐），其他发行版需自行验证
- 托管安装脚本需要 Linux 和 root。Windows、macOS 可用 Docker Desktop 手工运行 Compose，用于开发测试。

**Go 源码编译：**
- Go 1.27.5+
- C 编译链（CGO 用于 SQLite）：Debian/Ubuntu 运行 `apt install build-essential`

---

## 配置文件说明

配置文件通常为 `config/config.yaml`。程序依次查找 `/app/config/config.yaml`、`config/config.yaml`、`config.yaml`、`../config/config.yaml`、`../config.yaml`，使用第一个存在的文件。

```yaml
# dataDir: "/opt/emby-in-one/data"    # 运行时数据目录（顶层键，默认值见下方「数据目录」说明）

server:
  port: 8096
  name: "Emby-In-One"        # 示例名称，省略时后端使用 "Emby In One"
  # id: 首次启动自动生成，请勿手动修改
  resourceProfile: standard
  # trustProxy: true        # 部署在反向代理后面时设为 true（见下方说明）

admin:
  username: "admin"
  password: "your-strong-password"    # 启动时将明文密码转为 scrypt 哈希

playback:
  mode: "proxy"          # 只支持 "proxy"；直连在单台上游中设置
  dualCache: false       # Web 大缓存（测试中）：true 启用 300MB / 120 秒大缓存，严格 MSE 主动填充、消费后补充；关闭时为默认行为，较成熟但缓存仅约 2 秒，对网络环境要求较高；默认关闭
  watchParty: false      # EIO 网页一起看：true 启用房间创建/加入与同步控制；默认关闭

timeouts:
  api: 30000             # 单次上游 API 请求超时（ms）
  global: 15000          # 聚合请求总超时——等待所有服务器的最大时长（ms）
  login: 30000           # 上游登录超时（ms）——作用于登录与 API Key 校验，超过即判为登录失败
  healthCheck: 30000     # 健康检查超时（ms）——作用于离线服务器的重连探测
  healthInterval: 60000  # 健康检查间隔（ms）
  retryJitterPercent: 30  # 重试随机延迟百分比，0–50，0 关闭
  searchGracePeriod: 3000     # 搜索与播放信息的聚合宽恕期——收到首个可用结果后继续等待其他服务器的时长（ms），0 表示等待全部服务器
  metadataGracePeriod: 3000   # 条目详情（元数据）宽恕期——首个可用版本返回后，继续等待其他服务器版本的时长（ms），0 表示等待全部服务器
  latestGracePeriod: 0        # "最新添加"宽恕期——0 表示等待全部服务器（ms）
  streamIdle: 0               # 单个上游媒体读取的空闲上限（ms），0=关闭；仅用于检测上游停流，不影响正常慢读

proxies: []
  # - id: "abc123"
  #   name: "日本代理"
  #   url: "http://user:pass@ip:port"

upstream:
  - name: "服务器A"
    url: "https://emby-a.example.com"
    username: "user"
    password: "pass"

  - name: "服务器B"
    url: "https://emby-b.example.com"
    apiKey: "your-api-key"
    playbackMode: "proxy"                      # "proxy" 或 "direct"（直连，见「播放模式详解」）
    spoofClient: "passthrough"                  # passthrough | custom | resident
    streamingUrls: ["https://cdn.example.com", "https://backup.example.com"]   # 推流线路，有序；首条为主线路。单条可用 streamingUrl。
    followRedirects: true                      # 是否跟随上游重定向，默认开启
    directRedirect: false                      # 代理模式下允许符合条件的外部播放跳转直通，默认关闭
    directImages: false                        # 直连模式下允许管理员和已授权用户的图片请求 302 到上游，默认关闭
    proxyId: null                              # 关联代理池中的代理 ID
    priorityMetadata: false                    # 合并时优先使用此服务器的元数据
    aggregationDisabled: false                 # 设为 true 时暂停参与内容聚合，但保留配置与在线检测
    pagedScan: false                           # 针对拒绝大查询窗口的魔改上游启用窄窗口分页扫描，默认关闭
    maxConcurrent: 3                           # 最大并发播放数，0表示不限制（仅影响普通用户）

  - name: "服务器C（custom 伪装示例）"
    url: "https://emby-c.example.com"
    apiKey: "your-api-key"
    spoofClient: "custom"
    customUserAgent: "MyClient/1.0 (Windows; Win64; x64)"
    customClient: "MyClient"
    customClientVersion: "1.0.0"
    customDeviceName: "My Device"
    customDeviceId: "your-custom-device-id"
```

管理面板保存系统名称、播放开关和超时设置后会热生效。播放模式在各上游节点中设置，详见「播放模式详解」。

「Web 大缓存（测试中）」开关同样在管理面板的全局设置中，保存后立即对新的播放会话生效（正在播放的会话保持原路径直到结束）。关闭时为默认行为，较成熟，但缓存仅有约 2 秒，对网络环境要求较高；开启后启用大缓存（300MB / 120 秒），对用户侧设备性能要求较高。当前仅覆盖符合条件的 MSE 点播，不支持的媒体会自动回退普通播放或明确提示失败；该功能仍处于测试中，遇到问题请回退关闭。

### 实时性能

管理面板「系统概览」显示最近 5 分钟的 CPU 占用、内存占用、处理中的请求数和媒体转发流量，每 2 秒更新一次。CPU 和内存同时显示本程序与整机的用量；容器设有资源限额时，按容器限额计算。展开「详细信息」可查看运行时间、缓存用量、数据库大小等。

数据只在打开该页面时采集，不写入数据库，关闭或刷新页面后清空。直连播放（302）的流量不经过本机，不计入转发流量。非 Linux 系统上，部分数据显示为未知。

### 低配模式

在管理面板的「全局设置」中选择「低配」，或在配置文件的 `server` 下设置 `resourceProfile: low`。默认值是 `standard`。**修改后需重启。**

当前为标准模式，且可用内存不超过 2 GB 或可用 CPU 不足 2 核时，「系统概览」会建议启用低配模式。程序不会自行切换；选择「启用低配模式并重启」或「保持标准模式」后不再提示。

在「全局设置」中修改资源模式后，可在「系统概览」点击「立即重启」。程序会先结束现有请求（最多等待约 10 秒），再自行重新启动，正在播放的视频会中断，登录状态保留。该功能适用于 systemd、Docker 和直接运行的方式；Windows 需手动重启。

低配模式适合 1–2 核、1–2 GB 内存的机器。它会缩小缓存和单轮扫描范围，减少并发。大媒体库可能需要多次加载才完整，缓存命中率下降时上游请求会增多。未看集数更容易显示为未知。部分结果的总数只是下界，只有快照仍保留时才能续扫，超大列表可能持续显示不完整。多上游大库仍建议至少 2 核、4 GB 内存。

低配模式下，每个请求最多并行查询两路元数据。媒体库、分类和搜索提示的排队时间计入全局超时。继续观看优先批量查询，预算耗尽时保留已确认结果，并通过 `X-EIO-Incomplete-Reason: metadata-budget` 标明原因。

显式设置的 `GOMEMLIMIT` 和 `GOMAXPROCS` 优先于自动估算。Go 内存软上限不包含 SQLite 等原生内存。

临时排障可设置 `EIO_PPROF_ADDR=127.0.0.1:6060`。pprof 默认关闭，仅接受本机回环地址和本机 Host。开启后会持续采样锁竞争和阻塞事件，产生额外开销。请勿通过反向代理公开，排障结束后取消设置并重启。

### 反向代理信任 (`trustProxy`)

| 配置值 | 行为 | 适用场景 |
|--------|------|----------|
| `false`（默认） | 登录限速使用 TCP 直连 IP（`RemoteAddr`） | 直接暴露在公网，无反向代理 |
| `true` | 登录限速信任 `X-Real-IP` / `X-Forwarded-For` 头 | 部署在 Nginx / Caddy 等反向代理之后 |

> **重要**：如果您的 Emby-In-One 部署在反向代理后面（Nginx、Caddy、Cloudflare 等），**必须**在 `config.yaml` 的 `server` 段添加 `trustProxy: true`，否则所有客户端请求将被视为来自同一 IP，5 次登录失败后所有用户均会被限速 15 分钟。

> **前提：最后一层可信反向代理必须覆写这两个头。** 后端优先取 `X-Real-IP`，缺省时取 `X-Forwarded-For` 的第一项，请使用下面的覆写配置。
>
> ```nginx
> proxy_set_header X-Real-IP $remote_addr;
> proxy_set_header X-Forwarded-For $remote_addr;
> ```
> 只要代理写入了 `X-Real-IP`（本程序优先使用，且该头无法靠追加伪造），限流就值得信任。
>
> **反过来说：前面没有可信反向代理时，必须保持 `false`。** `trustProxy: true` 意味着服务端**无条件**采信请求头里的 `X-Real-IP` / `X-Forwarded-For`，不做任何来源校验。如果实例直接暴露在公网（或链路中没有任何一层会覆写这两个头），任何人都能自行填入任意 IP：每次登录失败换一个假 IP，就能绕过 `POST /Users/AuthenticateByName` 的失败计数与 15 分钟锁定；也可以填上别人的 IP，定向把那个 IP 锁死。
>
> 判断标准很简单：**只有当「能访问到本服务的最后一道入口必然是您自己的反向代理」时才开启它**；不能确定就不要开。

### 数据目录 (`dataDir`)

`dataDir` 是配置文件里的**顶层键**（与 `server`、`admin`、`playback` 同级），决定运行时数据的落盘位置。

| 项 | 值 |
|----|-----|
| 默认值 | 若 `/app/data` 存在（官方 Docker 镜像内置该目录）则用 `/app/data`；否则用进程工作目录下的 `data/` |
| 落盘内容 | `mappings.db`（虚拟 ID 映射、用户数据、观看历史）、`tokens.json`（代理层 token）、`captured-headers.json`（passthrough 客户端头）、`emby-in-one.log`（日志文件） |

> **该键与配置文件本身无关。** `dataDir` 只决定运行数据的位置，实际配置文件由上述查找顺序决定。各文件的说明见[数据目录说明](#数据目录说明)。

**什么时候需要改**：

- **二进制 / 源码部署**：`data/` 是相对**进程工作目录**解析的。如果服务的启动目录不是项目目录（例如 systemd 的 `WorkingDirectory` 指向 `/opt/emby-in-one`），而你想把数据固定到某个绝对路径、或与 `config/` 分开挂载，就显式指定 `dataDir`。
- **Docker 部署**：容器内默认即 `/app/data`，而 `docker-compose.yml` 已把宿主的 `./data` 挂载到这里，通常**不需要**改；只有自定义挂载点时才需要。
- **迁移 / 复用旧数据**：把 `dataDir` 指向已有数据所在目录即可，无需手动搬文件。

**注意事项**：

- 只写在配置文件里即可（`dataDir: "/opt/emby-in-one/data"`），管理面板不提供此项，修改后需**重启服务**生效；
- 生产环境请使用**绝对路径**——相对路径会随启动时的工作目录变化，可能表现为「数据丢失」（实际是换了个目录读写）；
- 该目录需要进程用户可读写；
- **二进制自动升级**：安装器在无法确定生效配置、数据目录或停服状态时中止。项目目录外的数据目录需由运维手动备份和升级。
- **旧库身份迁移**：只有旧记录同时保存了序号与 `server_id`，或运维确认了历史映射，才会改写有数据的旧表。图片来源提示只用于路由。无法证明时会拒绝启动、保留旧库，并写出 `<dataDir>/mappings.db.legacy-server-id-mapping.json`。按旧部署的上游顺序核对模板后，将 `confirmed` 改为 `true` 并重启。错误映射会把历史授权和观看记录指向其它服务器。

---

## 多用户管理

V1.4 新增多用户支持，允许管理员创建多个普通用户，每个用户可独立配置可访问的上游服务器。

### 角色说明

| 角色 | 权限 |
|------|------|
| 管理员 (admin) | 可访问所有服务器、管理面板、管理 API；观看历史与上游服务器共享 |
| 普通用户 (user) | 仅可访问被分配的服务器；拥有独立的观看历史（与其他用户、上游账户隔离） |

> **禁用/删除用户后令牌立即失效**：管理面板禁用或删除普通用户时，除撤销其已签发令牌外，代理对 user 角色令牌逐请求复查用户状态，被禁用或已删除的账户立即返回 401，无需等待令牌自然过期。

### 独立观看历史

由于所有分发用户共享同一个上游 Emby 账户，上游的观看进度、已播放状态和收藏是共享的。V1.4 起，普通用户的观看数据以**本地记录**为准，隔离在上游账户之外：

| 功能 | 管理员 | 普通用户 |
|------|--------|----------|
| 继续观看 (Resume) | 上游服务器数据 | 本地独立数据 |
| 接下来观看 (NextUp) | 上游服务器数据 | 基于本地进度计算 |
| 已播放状态 (Played) | 上游服务器数据 | 本地独立记录 |
| 收藏 (Favorite) | 上游服务器数据 | 本地独立记录 |
| 浏览页面中的 UserData | 直接透传上游 | 叠加本地状态覆盖 |
| 列表筛选（收藏 / 已看 / 未看 / 继续观看中） | 上游服务器筛选 | 本地记录筛选 |

**列表筛选（V1.4.4 起本地化）：**

- `Filters=IsFavorite`、`IsPlayed`、`IsResumable` 由**本地记录**筛选。普通根目录、`/Items` 和容器查询先取该用户的本地匹配 ID，再按授权上游分批查询这些条目，随后合并、排序、分页；收藏不再受上游库中前 5000 条的位置限制。`ParentId`、`Recursive`、`IncludeItemTypes`、搜索等约束仍交给上游与 `Ids` 共同执行；需要上游支持这些条件取交集。家长控制仍会校验候选条目的可见性。
- 上游批量查询失败时，继续观看和收藏会尝试按用户查询，必要时在请求限额内逐条获取详情。无法确认筛选条件的条目会暂时略过，结果标记为不完整。
- 聚合目录和本地筛选支持按最近添加内容（`DateLastContentAdded`、`DateLastMediaAdded`）排序，缺少对应日期时使用 `DateCreated`。也可按名称、年份、首映日期、片长、社区评分、影评人评分、季集号、播出顺序、专辑、艺术家、收藏、最近播放、播放次数或随机顺序排列；普通用户的收藏与播放排序使用本地记录。
- 无法识别的筛选值（如 `IsFolder`）原样转发上游，客户端意图不会被静默丢弃。

> **已知限制**：`Filters=IsUnplayed` 从当前可见的目录候选中排除该用户在本地已看过的条目。`Likes`、`Dislikes` 和 `IsFavoriteOrLiked` 仍使用上游共享账号的数据，响应包含 `X-Emby-In-One-Filter-Notice`，同一组筛选每分钟最多记录一条 WARN。

**分页：** 聚合列表、媒体库、剧集的季和分集在首页建立浏览轮次。该轮次中的条目和顺序固定，续页仍会显示当前用户的观看进度和收藏状态。分页请求可以回传 `EioBrowseId`，标准客户端只发送 `StartIndex` 时使用同一登录会话的活动轮次。轮次到期或内容视图变化时，续页返回 409，请从首页刷新。

扫描受候选集、上游请求次数和全局超时限制。部分结果通过 `X-EIO-Results-Incomplete: true` 和 `EioIncompleteResults: true` 标记，`TotalRecordCount` 是本轮已确认的条目数。刷新可继续已保存的候选扫描，纳入后来找到的条目。聚合扫描每台上游每轮最多新增 5000 条。原始扫描快照最多保留 128 个（每台上游每个查询一个）、合计 64 MiB 序列化候选数据，每个最多 50000 条，绝对有效期 60 秒。

普通用户的剧集未看数按本地逐集观看记录计算。来源或可见范围暂时无法确认时，页面省略未看数，整剧或整季标记操作会提示稍后重试。

**大查询窗口（`pagedScan`）：** 默认每次扫描窗口为 `Limit=5000`；拒绝大窗口的魔改 Emby 可配置 `pagedScan: true`，改为 200 条一页，首次窗口被拒时降至 100 并在后续续扫中保持。继续观看的本地历史扫描和下一集的系列数量仍各有独立的 5000 保护上限，不随聚合快照上限增加。

**工作原理：**

- 播放事件（开始、进度、停止）会同时写入上游服务器和本地数据库（双写）
- 播放完成（进度 ≥ 90%）自动标记为"已看"
- 标记已播放 / 收藏等用户操作同样双写
- 删除用户时，其本地观看数据自动清除
- 首次播放某项目时，系统自动从上游获取元数据（剧名、季数、集数）以支持 NextUp 计算

### 创建普通用户

管理员可通过以下方式创建和管理普通用户：

1. **管理面板** — 在「用户管理」页面可视化操作
2. **二进制部署的 SSH 菜单** — 运行 `sudo emby-in-one`，选择「添加普通用户」或「删除普通用户」。
3. **REST API** — `POST /admin/api/users`（需管理员 Token）

### 配置可访问服务器

每个普通用户可被分配一组可访问的上游服务器（按持久服务器 ID 绑定，调整上游顺序或删除其他节点不受影响）。用户登录后，只能看到和播放被分配服务器上的内容。编辑用户时可选择「全部服务器」或「仅指定服务器」；选择「仅指定服务器」但未勾选任何服务器时，该用户无法访问任何服务器。已签发的令牌在下一次请求时按新权限生效。

### 并发播放数限制

每台上游服务器可独立配置 `maxConcurrent`（最大并发播放数）：

- `0`（默认）：不限制
- 正整数：限制该服务器上同时播放的普通用户数量
- 管理员不受此限制
- 超出限制时返回 `429 Too Many Requests`
- 基于 3 分钟心跳超时自动释放占用

---

## 进阶配置与核心原理

### 上游服务器认证（完整机制）

每台上游服务器支持两种认证方式（二选一）：

| 方式 | 配置字段 | 工作原理 |
|------|---------|---------|
| 用户名/密码 | `username` + `password` | 代理向上游调用 `AuthenticateByName` 登录接口换取 Session Token，后续请求复用会话 |
| API Key | `apiKey` | 直接携带 API Key 请求上游，无需登录流程（推荐） |

认证决策与容错逻辑：
- 同一上游若同时填写，优先使用 `apiKey`。
- 登录失败时会记录错误并参与健康检查，不影响其他上游并发聚合。
- 健康检查与自动重连沿用该上游最近一次成功认证上下文。

### 播放模式详解

`playbackMode` 决定媒体流如何交付给客户端。

| 模式 | 工作原理 | 适用场景 |
|------|---------|---------|
| `proxy` | 流量经代理服务器转发。HLS 清单（`.m3u8`）中的分片 URL 会被重写为相对代理路径。支持 Range 请求、字幕、附件。 | 上游无公网 IP；需要对客户端隐藏上游地址；需要兼容反向代理/公网域名 |
| `direct` | 管理员和已授权用户的视频、音频与字幕请求会 302 到上游，由客户端直接下载，不经过本站；可选开启 `directImages` 让图片也直连（默认关闭）。其他用户、内置网页播放、附件以及匿名/条件缓存图片请求仍由本站转发。 | 需要节省本站流量，且信任获得授权的用户 |

未填写 `playbackMode` 时使用 `proxy`。`direct` 只能在单台上游中设置，全局 `playback.mode` 只支持 `proxy`。

> **开启直连前请了解**
>
> - 播放器会拿到上游共享账号的令牌，可以绕过本站访问该账号的全部内容。
> - 取消授权或停用用户后，已拿到的令牌仍然有效，需要在上游注销该令牌或更换 API Key。
> - 上游会看到用户本人的 IP 和客户端，可能因此限制或封禁账号。
>
> 开启后默认只有管理员直连。如需授权普通用户，请在「用户管理」中编辑该用户，打开「允许直连播放」。设有内容分级限制的用户不能授权。

> **旧的 `redirect` 模式已移除。** 旧配置会自动转为 `proxy`，并开启「播放 302 直通」和「跟随上游重定向」，不会转为直连。

> **播放 302 直通（`directRedirect`，默认关闭）** — 代理模式下，可把上游为本次取流签发并校验通过的外部媒体链接（例如 STRM 网盘链接）交给播放器，此后由播放器直连外部目标。网页严格播放和启用内容分级限制的用户仍由本站转发；需要本站跟随的跳转受 `followRedirects` 控制。

> **图片直连（`directImages`，默认关闭）** — 仅在直连模式下生效。开启后，管理员和已授权用户的海报、背景图等图片 GET 请求也会 302 到上游（含共享账号令牌），减少本机带宽；匿名请求、HEAD 请求和带条件缓存头的请求仍由本站转发。开启后不再走多上游缺图兜底，且 HTTPS 页面配 HTTP 上游可能因浏览器混合内容限制而无法加载。

上游可以配置**多条推流线路**（`streamingUrls`，有序列表）：第 1 条为主线路，其余为备用。所有线路必须指向同一台 Emby 服务器（多条线路 = 到同一服务器的多条路由，而不是多台镜像服务器——转码会话存在服务器本地，跨镜像切换线路会导致 404）。

- **推流线路切换**：代理按配置顺序尝试可用线路，连接级故障（拒绝 / 超时 / TLS 错误）切换到备用线路，上游返回的 HTTP 状态不算线路故障。多线路时健康检查会使用该上游的客户端 UA 探测区别于 API 地址的线路（尚无可用 UA 时不探测）；失败标记 60 秒后过期，全部线路被标记失败时恢复按配置顺序尝试。
- 留空时与 `url`（前端地址）一致，行为与单条 `streamingUrl` 相同。

### 客户端身份详解 (`spoofClient`)

 控制代理以什么客户端身份与上游服务器通信。影响登录、API 请求、健康检查和流媒体代理。

 | 值 | User-Agent | X-Emby-Client | 使用场景 |
 |----|-----------|----------------|---------|
 | `passthrough`（默认） | 管理员登录时捕获的真实客户端 UA | 真实客户端值 | 有客户端白名单的服务器；所有用户共用该捕获身份 |
 | `custom` | 自定义值（必填） | 自定义值 | 需要完全控制客户端标识的服务器 |
| `resident` | 固定的常驻身份 | 常驻身份值 | 需要多台服务器共用一条稳定、可控身份的服务器 |

 > **注**：V1.2 中的 `official` 模式已在 V1.3 中自动迁移为 `custom`。自 V1.4.5 起，未修改过的迁移默认值改为 Hills Windows 客户端身份，设备名与设备 ID 按每套安装、每台上游随机生成并保持不变。V1.4.4 起内置的 `none`（Emby Aggregator）与 `infuse`（Infuse 伪造）模式已移除，存量配置自动迁移为 `passthrough`。
 >
 > **当前行为**：`custom` 模式下配置的 `User-Agent`、`X-Emby-Client`、`X-Emby-Client-Version`、`X-Emby-Device-Name`、`X-Emby-Device-Id` 会同时应用于上游登录认证、常规 API 请求、健康检查、图片代理和流媒体代理；管理面板保存后会持久化到配置文件，并在再次编辑时正确回填。`customUserAgent` 为必填项——没有 User-Agent 的自定义身份会退化成无 UA 出站请求，这正是被移除的行为。

 > **重定向边界**：携带已保存上游账号密码的登录请求，不能通过重定向向当前 API origin（scheme、host、有效端口）之外重发请求体；需要跨源统一认证的上游可能因此登录失败。媒体 GET/HEAD 的合法跳转不受这一限制影响。代理获取链的外部目标仅接收公共 UA/传输头，不接收设备私有头或上游认证头。可信上游媒体 GET/HEAD 响应明确签发的精确跳转 URL 可保留其原有 token 和签名字节；这是单跳 URL 委托，不为外部目标新增认证，也不适用于本地凭据、HTTPS 降级、图片或普通 API。需要修改凭据但包含签名材料、或无法确认认证参数归属的资源 URL 会明确失败并要求重新协商，而不是猜测删改参数。播放器接到允许直通的外部链接后，后续请求使用播放器自己的客户端身份。

> **Web 严格播放身份**：`/web` 为每次协商的每个候选创建独立 attempt 和播放 capability；媒体、HLS 派生资源、字幕及会话事件共用该候选的冻结身份。相容的上游 token 刷新不会冻结旧凭据，但账号/身份/配置不相容、撤权、绑定过期或进程重启会明确拒绝旧请求；界面停止旧尝试，重试必须重新协商，不会退回普通 token 播放。播放 capability 不能用于元数据/legacy API，绑定创建它的本地登录会话，父 token 被撤销后失效。
>
> Web 同样遵循每台上游的 `spoofClient`：透传使用既有捕获解析，自定义使用配置值，常驻使用绑定身份；不会固定成某个 Hills 版本。DeviceProfile 独立声明保守的 Web 播放能力，转码宽高限制放在 TranscodingProfile。Playing/Progress 上报实际播放状态，暂停、继续、倍速、音量和轨道变化及时发送 Progress；未知轨道索引省略，Stopped 使用独立的停止 DTO。
>
> 严格 Web 播放始终由本站转发，包括上游的播放模式设为 `direct` 时；native/legacy 路径仍保持原模式。已注册资源使用不透明 URL，原始签名查询不改写；无法证明归属或必须破坏签名才能去除私有凭据时明确失败。停止与转码清理各自等待上游确认；开始清理即停止接纳新播放操作，失败后只允许有界清理重试。关闭聚合不阻止仍有实例授权的清理；页面卸载仅尽力发送，不保证送达，服务端以容量/TTL 回收兜底。

> **Emby 客户端版本与字幕**：视频、字幕及会话事件绑定所选实际条目，支持同一服务器的多份版本；继续观看与 NextUp 合并已验证的历史别名，季、集请求保留慢源超时前的可用结果。来源冲突时明确拒绝，升级后请重新打开播放以刷新缓存地址。

#### Passthrough 模式工作原理

普通用户和匿名请求始终共用管理员的客户端身份。代理按以下顺序选择身份，普通用户和匿名请求直接从第 3 步开始。

1. **管理员实时请求头** — 仅当已登录的管理员使用真实 Emby 客户端发出请求时，优先使用本次请求的客户端身份。
2. **管理员当前 Token 的捕获记录** — 若管理员本次请求未提供身份，使用该管理员 Token 登录时捕获的客户端信息。
3. **该服务器上次成功登录的身份** — 每台服务器独立保存成功登录所用的管理员客户端身份，重启后仍可复用。
4. **最近捕获的管理员身份** — 若该服务器没有成功登录记录，使用最近一次管理员登录时捕获的客户端信息。

如果没有可用的管理员身份，代理会等待管理员通过真实客户端登录。普通用户提交的客户端名、设备名和设备 ID 等身份字段会按选定身份替换，缺失的字段会移除。播放能力（`DeviceProfile`）仍由实际播放器提供。

当管理员通过真实客户端登录时，所有离线的 passthrough 服务器会自动使用新捕获的头重新尝试登录（API Key 上游同样适用：验证 `/Users/Me` 时携带捕获身份，成功后同样落盘）。成功登录的 headers 按服务器维度持久化存储，重启后健康检查和重连均使用该服务器上次成功的 headers。Token 撤销或过期时，其对应捕获头也会一并清理。

#### Resident 模式 (`spoofClient: resident`)

`resident` 模式让一台或多台上游服务器共用一条管理员保存的**常驻客户端身份**。身份来源是「UA 管理」页：管理员用真实客户端登录本代理后，代理会记录最近 10 种完整客户端身份（`User-Agent`、`X-Emby-Client`、`X-Emby-Client-Version`、`X-Emby-Device-Name`、`X-Emby-Device-Id`、`Accept`、`Accept-Language`），首次采集会自动保存一条常驻身份；之后由管理员在面板中保存、重命名、更新或删除常驻身份，并通过「分配」把常驻身份绑定到服务器（配置项 `uaProfileId`）。

- 常驻身份在出站时固定不变：登录、API、图片、健康检查和流媒体代理都使用同一条身份，不受实时请求、Token 缓存或最新采集影响。
- 常驻身份采集超过 30 天仍可正常使用，仅提示建议采集新版 UA；不会自动停用或删除。
- 被服务器引用的常驻身份不能直接删除；先解除绑定或改绑其它常驻身份。
- 配置示例：

```yaml
upstream:
  - name: "服务器A"
    url: "https://emby-a.example.com"
    username: "user"
    password: "pass"
    spoofClient: "resident"
    uaProfileId: "常驻 UA 的 ID（在「UA 管理」中查看）"
```

### 元数据优先级 (`priorityMetadata`)

当同一影片/集出现在多台服务器上时，代理需要选择一台服务器的元数据（标题、简介、图片）作为"主要"版本。选择规则如下：

| 优先级 | 规则 | 原因 |
|--------|------|------|
| 1 | `priorityMetadata: true` 的服务器 | 手动指定的首选元数据源 |
| 2 | 简介 (Overview) 包含中文字符 | 优先使用中文本地化元数据 |
| 3 | 简介文本更长 | 更完整的描述优先 |
| 4 | 服务器索引更小（配置中排序靠前） | 稳定的兜底规则 |

此优先级仅影响显示哪个元数据——所有服务器的 MediaSource 版本始终保留，用户可自由选择。

### 媒体合并策略

| 内容类型 | 去重依据 | 行为 |
|---------|---------|------|
| **电影** | TMDB ID，或 标题+年份 | 合并为一个条目，包含多个 MediaSource |
| **剧集 (Series)** | TMDB ID，或 标题+年份 | 在剧集层级去重 |
| **季 (Seasons)** | 季号 `IndexNumber` | 按季号去重 |
| **集 (Episodes)** | 季号:集号 | 去重后由上述优先级算法选择最佳元数据 |
| **媒体库 (Views)** | — | 保留可用库，多源时追加服务器名后缀。缺失或截断的上游结果会标记为不完整。 |

跨服务器的条目先交错合并（Round-Robin），再去重。

### ID 虚拟化

每个上游 Item ID 被映射为全局唯一的虚拟 ID——由 `crypto/rand` 生成的 16 字节（128 位）随机数构成，对外表现为 32 位小写十六进制字符串（不带连字符）。客户端看到的所有 ID 都是虚拟的。

- **存储**：SQLite（WAL 模式）持久化，配合内存缓存加速访问
- **映射关系**：`virtualId <-> { originalId, serverId }`，并额外持久化附加实例关系 `otherInstances`
- **持久化**：重启后无需重新建立映射；主实例与附加实例关系都会恢复
- **清理**：删除上游服务器时自动清理该服务器的映射，不影响其他服务器的映射与顺序

---

## 健康检查

- 健康检查的基础间隔由 `timeouts.healthInterval` 设置，默认为 60 秒。离线上游在退避窗口结束后才会自动登录。
- 401 按账号从 1 分钟翻倍至 24 小时，换设备身份不会重置。403 按身份从 1 分钟翻倍至 6 小时。已登录用户搜索或浏览时，若获准聚合的上游因 403 离线且已有一小时未尝试登录，可在后台补试一次。手动重连和测试连接可立即执行。
- 429 优先采用 `Retry-After`（最多 24 小时），缺失时从 1 分钟翻倍至 30 分钟。网络错误和 5xx 从 15 秒翻倍至 5 分钟。
- `timeouts.retryJitterPercent` 默认为 30。登录重试、健康检查周期和剧集清单失败重试会在基础间隔上随机增加 0 至该百分比的时间，最多多等 1 小时。启用时，同一轮健康检查的多次登录之间随机等待 0–3 秒。保存后对新计算的间隔生效。
- Passthrough 服务器优先使用该服务器上次成功登录的 headers（持久化存储），其次使用最近捕获的客户端头，避免被 nginx 拒绝
- 状态变化时记录日志（ONLINE → OFFLINE / OFFLINE → ONLINE）
- 健康检查定时器在优雅关机（graceful shutdown）时自动清理

---

## 安全加固

- **管理员明文密码启动即哈希化**：Go 后端在服务启动时自动把明文 `admin.password` 迁移为 scrypt 哈希格式，无需等待首次登录
- **支持 CLI 重置密码**：

```bash
cd /opt/emby-in-one
sudo ./emby-in-one --reset-password '<新密码>'
# 或通过 SSH 菜单选择「修改管理员密码」（菜单会自动先停服务、重置、再启动）
```

  - 密码参数为 `-` 时**从 stdin 读取**，不进入进程列表（`ps`）也不进入 shell 历史——安装/管理脚本用的就是这个形式：`printf '%s' "$pass" | ./emby-in-one --reset-password -`
  - 重置前先停止服务：程序会先探测 `127.0.0.1:<config.yaml 里的 port>/System/Info/Public`，**只要服务还在运行就拒绝执行**，并提示先 `systemctl stop emby-in-one`
  - `--force` 跳过该探测；仅在明确知道自己在做什么时使用
  - 重置时 `tokens.json` 以**原子写**方式清空（保留 `_proxyUserId`），不会再出现文件写坏导致服务起不来的情况；**所有已签发的代理 Token 随之失效**，客户端需要重新登录

  > 运行中的实例会重写内存 token，故必须确认停服后再重置。Docker 托管部署使用菜单或 manager 的 `reset-password`（密码经 stdin）；不要用 force 绕过保护。

- **`data/tokens.json` 权限更严格**：Unix/Linux 上按 `0600` 写入
- **`config.yaml` 安全写入**：原子替换方式保存 + `0600` 权限，减少配置损坏风险并防止其他用户读取密码
- **请求体大小限制**：所有 API 请求体限制 2MB（`http.MaxBytesReader`），防止恶意大请求消耗内存
- **登录速率限制**：同一 IP 连续登录失败 5 次后锁定 15 分钟，返回 `429 Too Many Requests`；原子操作避免 TOCTOU 竞态条件；支持反向代理场景下的真实 IP 识别（`X-Real-IP` / `X-Forwarded-For` / IPv6）
- **`trustProxy` 只在可信反代之后开启**：登录限流按 IP 计数，而 `server.trustProxy: true` 时服务端对来源**不做任何校验**就采信 `X-Real-IP` / `X-Forwarded-For` 的第一段。前面没有可信反向代理却开启它，等于把限流的键交给客户端——攻击者可以不断伪造 IP 绕过 5 次失败锁定，也可以定向锁死他人 IP。配置细节见[反向代理信任](#反向代理信任-trustproxy)
- **图片端点免认证（已知取舍，非疏漏）**：`GET /Items/{itemId}/Images/{imageType}` **不要求 token**。原因是客户端会把图片 URL 内嵌进界面并长期缓存，若强制鉴权，token 轮换或缓存失效后客户端会大面积刷不出海报。它的安全性建立在**虚拟 ID 本身就是能力 URL** 之上：URL 里的 `itemId` 是 `crypto/rand` 生成的 128 位随机数，只有真正取到过该媒体元数据的用户才知道它，猜不出来。两点明确含义：(1) **任何拿到该 URL 的人都能取到那张图**，即使他没有 token——因此未认证请求不会经过 `AllowedServers` 白名单校验（已认证请求仍会正常校验）；(2) 取图时使用该上游的共享身份向上游请求。如需按用户签发、可撤销的图片访问控制，可改为短时效签名 URL
- **优雅关机**：收到 `SIGINT` / `SIGTERM` 信号后，先排空当前活动连接（最多等待 10 秒），再关闭 HTTP 服务器和健康检查定时器
- **管理面板 CSP**：Admin 面板返回严格的 `Content-Security-Policy`——`default-src 'self'`，且 `script-src` / `style-src` / `font-src` / `connect-src` 中不含任何第三方源、不含 `'unsafe-inline'`。Vue、Tailwind CSS 产物与 Inter 字体自托管于 `public/vendor/`，管理面板图标通过预编译的内联 SVG（`admin-icons.js`）渲染（`lucide.min.js` 自托管供 `/web/` 使用），面板既不加载也不外连任何外部地址。仅保留 `'unsafe-eval'`（Vue 运行时编译 DOM 内模板所需）
- **上游 TLS 安全基线**：与 HTTPS 上游建立连接时，拒绝 TLS 1.2 握手中的 SHA-1 签名以及短于 1024 位的 RSA 证书密钥；使用过旧 TLS 配置的上游会登录失败，需升级其证书或 TLS 配置
- **流媒体 URL 缓存自动淘汰**：`IDStore` 中的 `streamURLs` 缓存条目 4 小时后自动过期，每 30 分钟清理一次，防止长期运行后内存无限增长
- **代理连通性测试 SSRF 防护**：管理面板的代理测试接口内置 DNS 重绑定防护，阻止请求连接到私有/保留 IP 地址（`127.x`、`10.x`、`172.16-31.x`、`192.168.x` 等）；预检 DNS 解析带请求上下文与 5 秒上限，解析器无响应时快速放行（连接时检查仍是执法点），不会挂起管理请求
- **日志文件权限**：`data/emby-in-one.log` 与轮转备份按 `0600` 写入（与 `tokens.json` 同级），旧版本遗留的 0644 文件在打开与轮转时自动收紧；Windows 保持系统默认
- **日志与错误信息脱敏**：代理 URL 中的 `user:pass@` 凭据在写入日志与错误信息前自动脱敏；出站请求日志对敏感查询参数（令牌、密码等）同样脱敏
- **禁用/删除用户的令牌即时失效**：管理面板禁用或删除普通用户时，除撤销其已签发令牌外，代理对 user 角色令牌逐请求复查用户状态，被禁用或已删除的账户立即返回 401
- **YAML 注释安全解析**：配置文件解析时正确处理引号内的 `#` 字符，不再错误截断含 `#` 的值

---

## 日志系统

### 日志级别

| 级别 | 输出位置 | 内容 |
|------|---------|------|
| DEBUG | 管理面板内存日志；终端或文件设为 debug 后也会输出 | 脱敏后的请求、路由与诊断信息 |
| INFO | 文件 + 终端 | 登录、服务器状态、配置变更 |
| WARN | 文件 + 终端 | 401/403 响应、服务器掉线 |
| ERROR | 文件 + 终端 | 请求失败、登录失败、异常 |

### 日志文件

- 文件为 `<dataDir>/emby-in-one.log`，Release 默认在 `/opt/emby-in-one/data/`，Docker 默认在 `/app/data/`；默认轮转阈值为 10 MiB，保留三个备份
- 管理面板可下载和清空（清空会连同备份一起删除）
- 权限：Unix/Linux 上按 `0600` 写入（日志可能包含带参数的 URL），轮转备份一并收紧；Windows 保持系统默认

### 日志配置

HTTP 响应通过 `X-Eio-Trace-Id` 返回服务端生成的排障关联号；入口日志、出站逐跳日志和查询凭据处理日志使用同一关联号。默认 INFO 文件保留出站重定向和凭据处理动作，WARN 保留上游拒绝及传输错误。记录目标类别、origin 摘要、状态码、耗时及认证/身份载体是否存在，不记录凭据值、完整设备身份或签名 URL。正常成功请求的详细记录仍为 DEBUG，管理员内存日志保留各级别的有界缓冲。

剧集聚合中一个实例失败时，仍返回其他实例已确认的季/集并标记 `X-EIO-Results-Incomplete: true` / `EioIncompleteResults`；总数是已确认结果的下界。全部实例都失败时明确返回 502。

默认日志级别为 `info`。排查故障时通过环境变量开启完整调试日志：

```bash
export LOG_LEVEL=debug FILE_LOG_LEVEL=debug
```

此命令用于随后在同一 shell 启动的进程。systemd 部署需在服务环境中设置变量，Docker 部署通过 Compose 的 `environment` 设置。

Docker Compose 中设置：

```yaml
environment:
  - LOG_LEVEL=debug
  - FILE_LOG_LEVEL=debug
  - LOG_MAX_SIZE_MB=10   # 单个日志文件上限（MB），默认 10
  - LOG_KEEP=3           # 保留的轮转备份数，默认 3
```

---

## 管理面板

访问 `http://your-ip:8096/admin`，使用配置文件中的 admin 账户登录。

| 页面 | 功能 |
|------|------|
| **系统概览** | 在线与直连节点数、ID 映射数、存储引擎（SQLite）、实时性能与各节点状态 |
| **上游节点** | 添加/编辑/删除/重连服务器，支持按状态筛选、按名称/地址搜索和展开详情（含登录失败原因与下次重试时间）；默认视图中可拖动左侧手柄调序（也可用 ↑ / ↓ 键）；支持配置 `maxConcurrent`、切换「聚合开关」，查看观看活动与保活提醒并打开独立保活设置 |
| **当前播放** | 只读查看当前计入并发限制的播放名额：每台服务器的占用/上限，以及每个名额的用户、状态（播放中/已预留/切换中/无会话/外部播放器）、条目 ID、最后心跳与剩余有效期；每 10 秒自动刷新，可关闭 |
| **用户管理** | 创建、编辑、启用/禁用、删除普通用户，配置可访问服务器、内容分级上限、拦截未分级内容、允许直连播放和首页隐藏库 |
| **UA 管理** | 查看最近采集的管理员客户端身份，保存、重命名、更新或删除常驻身份，并批量分配给上游服务器 |
| **网络代理** | HTTP/HTTPS 代理池管理，支持一键连通性测试；正在被上游使用的代理不能删除，代理不可用时对应上游保持离线，不会改为直连 |
| **全局设置** | 系统名称、资源模式、日志级别、Web 大缓存、管理员账号、超时与宽恕期配置，以及「剧集修复」和「重置全部 ID 映射」；修改管理员用户名或密码时需验证当前密码 |
| **主题管理** | 上传、更新、启停、设置默认及预览 Web 客户端主题包（支持 v1 / v2 格式） |
| **备份与恢复** | 手动与定时备份、保存位置（本机目录 / S3 / WebDAV）、加密、下载、上传与恢复，见[备份与恢复](#备份与恢复) |
| **运行日志** | 实时日志查看，支持级别筛选（ERROR/WARN/INFO/DEBUG）、关键词搜索、临时切换日志级别（重启后恢复）、下载原始日志文件、清空日志 |

> 管理面板侧边栏底部显示当前运行版本号。对于 `spoofClient: passthrough` 的新增/编辑（无论密码还是 API Key），如果当前没有已捕获的客户端身份，管理 API 仍会保存配置，但会返回 warning，并把该上游保留为 offline，等待管理员用真实客户端登录一次后自动重试；全新部署也可改用 `custom` 模式显式定义身份。

**上游聚合开关**：上游节点列表每行提供一个聚合开关（可键盘操作）。关闭后，该服务器仍保留配置、在线检测、管理员重连、UA 绑定与历史数据，但不再参与 `/web` 与 Emby 客户端的内容聚合（媒体库、搜索、最新、继续观看、下一集、跨服副本与播放版本列表等），管理员访问内容时同样受限；已开始的播放进度/停止、`PlayingItems` 删除与转码清理仍按授权正常进行。开关即时生效，不重启、不重新登录、不触发全量上游重连。持久化字段 `aggregationDisabled`（缺省或 `false` 表示开启聚合），按持久服务器 ID 绑定，排序/改名不受影响。

**剧集修复**：两部不同的剧被合并成一部，或某部剧缺少某个上游的来源时，在「全局设置 → 剧集修复」中搜索并选择这部剧。程序会重新读取各上游的信息：确认是不同的剧就拆开，否则清除这部剧的缓存并重新查找来源。收藏与观看进度保留在原条目上。相关上游必须全部在线，否则不做任何改动。

**重置全部 ID 映射**：大量条目合并错误时，在「全局设置 → 重置全部 ID 映射」中确认操作。程序会先在本机备份，再重启并迁移收藏、观看进度、偏好与本地列表项，无法对应的记录原样保留。重启会中断播放，所有客户端都需要刷新或重新登录。

**观看活动与保活提醒（本地观察，默认关闭）**：上游节点列表新增「观看活动」与「保活提醒」两列，每行可为该节点单独打开保活设置弹窗。最近活动只统计本代理观察到、且向上游上报成功（2xx）的播放事件；有效观看要求同一可靠会话内累计达到最低时长（默认 60 秒）。两者分开显示，来源标明「人工校准」或「自动观测」，精确到秒的悬停提示同时给出本地时间与 UTC；没有记录时显示「暂无记录」，不会显示 1970。

- **设置项**：启用开关、周期单位（天 / UTC 自然月）、周期值、最低有效观看秒数、可清空的人工参考日期。默认不启用，周期默认 30 天。人工参考日期按本地时间输入、以 UTC RFC3339 保存；留空表示不使用人工参考，不会用当前时间自动填充，也不能晚于服务器时间。
- **状态与剩余时间**：状态由服务端按服务器当前时间与截止时间计算为正常/留意/紧急/超期，另有未启用、未知、不可用；绿/黄/橙/红与灰色徽章都带中文文字，颜色不是唯一信息。剩余时间按服务端返回的服务器时间与截止时间推算，不用浏览器时钟判定状态，也没有高频轮询。
- **筛选与排序**：风险筛选和「按保活风险排序」只生成派生视图，不改动上游列表顺序、不调用排序接口；派生视图下禁用拖动调序，编辑/重连/删除仍使用原始服务器 ID 与顺序。同一风险档内按剩余时间从少到多排列，未启用/未知/不可用不按剩余时间重排。
- **请求与保存**：关闭或将弹窗切换到另一节点会取消未完成请求，旧的 GET/PUT 响应不会覆盖新弹窗；保存中禁止重复提交，保存失败或冲突（409）可见，冲突需刷新后重试；数据不可用时可刷新，但不能用缺省版本保存。
- **边界**：提醒只是本代理的本地观察，**不保证上游账号保活成功**，也不会自动播放、定时保活。周期按 UTC 日历计算（自然月滚动，月末夹到目标月最后一天），界面按本地时区展示。账号范围变化（例如更换上游地址、用户名或 API Key）会重置对应统计与人工参考，旧范围不会沿用；页面不展示账号范围摘要、凭据或任何用户观看条目。

**当前播放（只读）**：一个名额对应「一个用户在一台服务器上」，与 `maxConcurrent` 的计数口径一致；超过 3 分钟没有心跳的名额会自动过期，不再显示也不再计入。剩余有效期按服务端返回的服务器时间计算，不用浏览器时钟。页面只读，不提供释放或停止播放的操作，也不展示会话标识或外部播放器链接。

### 管理 API

所有 API 需要认证（`X-Emby-Token` 头或 `api_key` 查询参数）。出于安全考虑，`/admin/api/*` 仅按同源方式开放，不为任意跨域来源返回放行头。

| 方法 | 路径 | 说明 |
|------|------|------|
| GET | `/admin/api/status` | 系统状态 |
| GET | `/admin/api/metrics` | 实时性能监控数据 |
| POST | `/admin/api/restart` | 优雅重启程序（Windows 需手动重启） |
| GET | `/admin/api/playback/active` | 只读查看当前计入并发限制的播放名额 |
| GET | `/admin/api/upstream` | 列出上游服务器 |
| POST | `/admin/api/upstream` | 添加上游服务器 |
| PUT | `/admin/api/upstream/:id` | 修改上游服务器（持久服务器 ID，兼容旧索引） |
| DELETE | `/admin/api/upstream/:id` | 删除上游服务器（自动清理 ID 映射） |
| POST | `/admin/api/upstream/:id/reconnect` | 重连上游服务器 |
| PATCH | `/admin/api/upstream/:id/aggregation` | 切换该服务器的上游聚合开关 |
| GET | `/admin/api/upstream/:id/libraries` | 读取该上游的媒体库列表 |
| GET | `/admin/api/upstream/:id/activity` | 读取该节点的观看活动、保活设置与服务端计算的状态 |
| PUT | `/admin/api/upstream/:id/activity` | 保存该节点保活设置（完整字段 + `expectedRevision`，冲突返回 409） |
| GET / PUT | `/admin/api/home-libraries` | 读取或保存首页媒体库显示配置 |
| GET / POST | `/admin/api/themes` | 列出或上传安装主题包（ZIP） |
| PUT | `/admin/api/themes/:id/package` | 更新已安装主题包（需 `If-Match`） |
| PATCH / DELETE | `/admin/api/themes/:id` | 启停或删除主题包 |
| PUT | `/admin/api/theme-site` | 设置站点默认主题 |
| GET | `/admin/api/ua` | 列出最近采集、常驻 UA 及服务器绑定 |
| POST | `/admin/api/ua/resident` | 将最近采集保存为常驻 UA |
| PATCH | `/admin/api/ua/resident/:id` | 重命名常驻 UA |
| POST | `/admin/api/ua/resident/:id/replace` | 用最近采集更新常驻身份 |
| DELETE | `/admin/api/ua/resident/:id` | 删除常驻 UA（被服务器引用时返回 409） |
| POST | `/admin/api/ua/resident/:id/assignments` | 批量分配/解除服务器绑定 |
| POST | `/admin/api/upstream/reorder` | 调整服务器顺序 |
| GET | `/admin/api/proxies` | 列出代理 |
| POST | `/admin/api/proxies` | 添加代理 |
| POST | `/admin/api/proxies/test` | 测试代理连通性 |
| DELETE | `/admin/api/proxies/:id` | 删除代理 |
| GET | `/admin/api/settings` | 获取全局设置 |
| PUT | `/admin/api/settings` | 修改全局设置 |
| GET | `/admin/api/logs?limit=500` | 获取内存日志 |
| GET | `/admin/api/logs/download` | 下载持久化日志文件 |
| DELETE | `/admin/api/logs` | 清空日志 |
| GET / PUT | `/admin/api/logs/level` | 查看或切换日志级别，立即生效，重启后恢复默认 |
| POST | `/admin/api/series-repair` | 修复一部剧的合并结果，请求为 `{"itemId":"<剧 ID>"}` |
| GET / POST / DELETE | `/admin/api/id-reset` | 预览或安排重置，取消等待中的重置或清除上次结果 |
| GET | `/admin/api/client-info` | 获取已捕获的客户端信息 |
| GET | `/admin/api/users` | 列出所有普通用户 |
| POST | `/admin/api/users` | 创建普通用户 |
| PUT | `/admin/api/users/:id` | 修改普通用户 |
| DELETE | `/admin/api/users/:id` | 删除普通用户（自动清除观看数据） |
| POST | `/admin/api/logout` | 管理员登出 |
| GET | `/admin/api/backup` | 备份设置、最近结果、当前任务与恢复状态（不返回密钥） |
| PUT | `/admin/api/backup/settings` | 保存备份设置（需当前管理员密码） |
| POST | `/admin/api/backup/test` | 测试一个保存位置能否写入、读取和删除 |
| POST | `/admin/api/backup/run` | 立即备份到所有已启用的位置 |
| GET | `/admin/api/backup/archives/:target` | 列出某个位置（`local` / `s3` / `webdav`）的备份 |
| DELETE | `/admin/api/backup/archives/:target/:name` | 删除一份备份 |
| POST | `/admin/api/backup/download` | 获取一次性下载链接（需当前管理员密码） |
| POST / PUT | `/admin/api/backup/upload`、`/admin/api/backup/upload/:id?offset=N` | 分片上传备份文件 |
| POST | `/admin/api/backup/restore/prepare` | 读取并检查一份备份，不改动数据 |
| POST | `/admin/api/backup/restore/apply` | 确认恢复并重启（需当前管理员密码） |
| DELETE | `/admin/api/backup/restore` | 取消尚未执行的恢复，或清除上次恢复的结果 |

---

## SSH 管理菜单

安装脚本执行完成后，可用 `sudo emby-in-one` 打开 SSH 管理菜单。二进制（systemd）菜单支持：

- 启动 / 重启 / 停止服务
- 在线更新（最新版）/ 下载指定版本，要求安装目录为 `/opt/emby-in-one`
- 查看服务状态、公网 IP
- 查看管理员凭据（只显示用户名和密码是否已哈希）、修改管理员用户名 / 密码
- 查看用户列表、添加普通用户、删除普通用户
- 查看日志
- 卸载服务（支持保留配置和数据）

Docker 菜单提供启停、状态、日志、管理员账号与密码修改及更新；镜像更新填写版本标签或 digest，源码更新填写已核验的源码目录。普通用户管理、查看凭据与卸载不在 Docker 菜单内，卸载使用 `eio-docker.sh uninstall`，保留配置和数据。

> 新版 Docker 菜单通过 `.eio-deployment.json` 识别 source/image 并读取真实运行版本。`EIO_PROJECT_DIR` 可选择目录；未知/自定义部署不自动升级。Binary/systemd 路线仍独立。详见 [Docker 指南](DOCKER.md)。

---

## 数据目录说明

运行时目录：

- `config/` — 保存配置文件 `config.yaml`
- `data/` — 保存以下运行时数据：
  - `mappings.db` — 虚拟 ID 与附加实例映射、用户及观看记录、主题设置与上游观看活动汇总
  - `mappings.db-wal` / `mappings.db-shm` — SQLite 运行中可能生成的配套文件
  - `tokens.json` — 代理层 token 存储
  - `captured-headers.json` — passthrough 客户端头持久化
  - `ua-library.json` — 最近采集及常驻客户端身份库
  - `themes/` — 已安装主题的资源与隔离/暂存内容
  - `backup.json` — 备份设置（含 S3、WebDAV 凭据），不会写入备份文件
  - `backups/` — 本机备份的默认保存目录
  - `restore/`、`backup-work/` — 恢复与备份过程中的暂存内容
  - `emby-in-one.log` — 日志文件及其轮转备份

`data/` 的实际位置可以通过配置文件顶层的 [`dataDir`](#数据目录-datadir) 键改写。

---

## 备份与恢复

在管理面板「备份与恢复」中设置。定时备份默认关闭，备份时无需停止服务。

**备份内容**：`config.yaml`、数据库（用户、观看记录、收藏、播放列表、ID 映射等）、登录令牌、客户端 UA 与已安装的主题。日志、媒体文件和备份设置本身不在其中。

**保存位置**（可同时启用多个）：

| 位置 | 适用 |
|------|------|
| 本机目录 | 默认为数据目录下的 `backups/`；二进制安装也可填写已挂载的 NAS（SMB / NFS）、移动硬盘或 rclone 挂载目录的绝对路径 |
| S3 兼容存储 | AWS S3、Cloudflare R2（区域填 `auto`）、Backblaze B2、MinIO、阿里云 OSS、腾讯云 COS 等 |
| WebDAV | Nextcloud、坚果云（使用应用密码）、群晖等；其他网盘可通过 OpenList 或 `rclone serve webdav` 转接 |

**托管 Docker** 只支持标准的 `config/` 和 `data/` 两个挂载。备份到 NAS 时，可直接使用 WebDAV 或 S3，也可由宿主机把 `data/backups/` 中已完成的备份复制到项目外的 NAS。不要增加容器挂载或把 NAS 挂在 `data/` 下。更新快照会包含整个 `data/`（包括本地备份），回滚时还要移动该目录，嵌套挂载可能导致恢复失败。

二进制安装使用严格的 systemd 写入限制。若备份目录位于安装目录外，请先创建目录并授予服务用户写权限，运行 `systemctl edit emby-in-one`，在 `[Service]` 下添加 `ReadWritePaths=/mnt/nas/backups`（替换为实际路径），保存后运行 `systemctl restart emby-in-one`。升级只重写主服务文件，会保留此覆盖配置。

备份也可以直接从面板下载到电脑。S3 与 WebDAV 可使用「网络代理」中的代理。

- **定时**：每 1–30 天在指定时间（服务器时区）执行，每个位置各保留最近 N 份定时备份（默认 7 份），手动备份不会自动删除。某个位置失败时自动重试，不影响其他位置。
- **加密**：备份含有上游账号与密码。启用 S3 或 WebDAV 时必须设置备份密码（至少 8 个字符）。**请另外保存备份密码，忘记后无法在其他机器上恢复。**

**恢复**：在面板中选择已有的备份，或上传备份文件，核对信息后确认。程序会先在本机备份当前数据，再重启并换入备份内容；如果无法用恢复的数据启动，会自动换回原来的数据。

- 管理员账号、密码与登录状态会变为备份时的内容；端口、数据目录与备份设置保持当前机器的值。
- Windows 上需手动重启程序后才会恢复。
- 迁移到新机器：安装后登录面板，上传旧机器的备份并恢复即可。

无法打开管理面板时，可以用命令行恢复，命令完成后重启服务生效。加密的备份会提示输入备份密码：

```bash
# 二进制部署
cd /opt/emby-in-one
sudo ./emby-in-one --restore /path/to/eio-backup-xxxx.tar.gz.enc
sudo systemctl restart emby-in-one

# Docker：先把备份文件放入 data/ 目录
docker exec -it <容器名> ./emby-in-one --restore /app/data/eio-backup-xxxx.tar.gz.enc
docker restart <容器名>
```

命令行恢复不会另外制作备份，被替换的原文件保留在 `data/restore/previous/`，确认无误后可自行删除。

---

## 常见问题

### Passthrough 服务器登录失败 (403)

 首次安装时没有客户端身份记录，passthrough 上游会保持离线并等待捕获（不会伪造身份登录）。如果上游对客户端身份有要求：
 1. 用任意 Emby 客户端（Infuse、Emby iOS 等）以 **admin** 身份登录一次 Emby-in-One
 2. 代理自动捕获客户端头并重试 passthrough 服务器登录
 3. 成功登录后，该服务器的客户端身份会持久化，后续重启无需再次操作
 4. 查看日志中 `source` 字段确认使用了哪个头源（`last-success` = 使用上次成功的 headers，`override` = 登录重试使用已捕获头，`no-identity` = 无捕获身份、已延迟登录）
 5. 如果捕获的客户端 UA 本身也被上游拒绝，需从上游允许的客户端登录一次以捕获合适的身份
 6. 全新部署且暂时无法做种子登录时，可改用 `custom` 模式显式定义客户端身份

### 上游服务器显示离线 / 登录超时

`timeouts.login`（默认 30 秒）与 `timeouts.healthCheck`（默认 30 秒）此前未真正生效——所有请求都继承 `timeouts.api`。现在两者已生效，升级后如遇上游突然显示离线，多半是这个原因：

- 上游登录耗时超过 `timeouts.login` 即判为登录失败 → 服务器显示离线。登录较慢（10–30 秒）的上游请在「全局设置」调大该值
- 健康检查探测只针对**已离线**的服务器，受 `timeouts.healthCheck` 约束；超时只是"本轮未恢复"，下一轮会重试，不会把在线服务器误判为离线
- 这两个值只能把超时收紧到 `timeouts.api` 以下；若要放宽探测，需同时调大 `api`
- 启动日志里出现 `Timeouts are now enforced` 即表示你的配置中这两个值小于 `api`

### 只有 Admin 登录能录入客户端 UA

Passthrough 模式下，代理需要捕获真实客户端的 UA / Device 等 Emby 标识头。**只有通过管理员（admin）账户登录时，代理才会捕获并存储这些客户端头信息**。普通用户登录不会触发 UA 捕获。

原因：管理员是唯一直接映射到上游 Emby 账户的角色，只有管理员的登录会话需要与上游保持真实的客户端身份传递。普通用户的请求由代理使用已捕获的管理员客户端身份代为发送。

如果您的 passthrough 上游始终未能自动登录，请确认：
1. 您已使用真实 Emby 客户端（Infuse、Emby iOS 等）以 **admin** 身份登录过 Emby-in-One
2. 打开「UA 管理 → 最近采集」确认身份记录
3. 如需更换客户端身份，以 admin 身份使用目标客户端登录一次即可

### 播放 403 / 401

可能的原因：
- 上游 token 过期 → 在管理面板点击「重连」
- passthrough 上游拒绝播放 → 在「UA 管理」确认已采集的客户端身份；网页播放失败时，可用错误卡上的故障编号查询服务端日志
- 多合一合并后的版本切换 → MediaSourceId 会自动解析到正确的上游服务器

### 首页加载慢 / 媒体库不全

- 默认搜索宽恕期 3 秒——收到第一个服务器的结果后，最多再等 3 秒让其余服务器响应；超时服务器的数据会在后台静默补全
- 如果上游服务器网络延迟普遍较高，可在管理面板「全局设置」或 `config.yaml` 的 `timeouts` 中调大 `searchGracePeriod`、`metadataGracePeriod`
- `latestGracePeriod` 默认为 0（等待全部服务器），如首页"最新添加"加载慢可设为正数
- 某台服务器在同一类列表上连续两次超时后，列表不再为它等满超时时间，结果标记为不完整；它恢复应答后自动恢复等待
- 单个媒体库的"最新添加"在服务器响应慢或出错时，显示 10 分钟内的上一次结果
- 查看日志中 `timeout` 或 `abort` 关键词
- 也可适当调大 `api`（单次请求超时）和 `global`（聚合总超时）值

### 忘记管理员密码

管理员密码在服务启动时会自动转为 scrypt 哈希。重置方法：

**方法一：编辑生效的配置文件** — 先停止服务，再将 `admin.password` 改为新的明文密码。重新启动后，程序会将该密码保存为 scrypt 哈希。

**方法二：SSH 管理菜单** — 运行 `sudo emby-in-one` 并选择 `8`。菜单修改密码后恢复服务原先的运行状态。

### 反向代理用户登录被限速 (429)

如果所有用户在 5 次登录失败后都收到 `429 Too Many Requests`，说明 `trustProxy` 未开启：
1. 在 `config.yaml` 的 `server` 段添加 `trustProxy: true`
2. 重启服务
3. 确认反向代理**覆写**了 `X-Real-IP` 或 `X-Forwarded-For` 头——用追加语义的 `$proxy_add_x_forwarded_for` 会让客户端可以伪造 IP（既能绕过限流，也能定向锁死他人），详见[反向代理信任](#反向代理信任-trustproxy)

### Docker 容器无法访问上游服务器

- 检查上游 URL 是否使用了 `localhost` → 容器内 localhost 指向容器本身，应改为宿主机 IP 或域名
- 如需访问宿主机服务，使用 `host.docker.internal`（Docker Desktop）或宿主机实际 IP

---

## 免责声明

> **注意**：本项目通过模拟 Emby 客户端行为与上游服务器通信，存在被上游或相关平台识别并封禁账号/API Key 的风险。使用本项目即表示您已自行承担上述风险，对于因使用不当或上游政策调整导致的封号及数据损失，作者不承担任何责任。

---

## 项目架构 (供开发者查阅)

以下为主要源码与工程入口，不展开全部文件；`config/`、`data/` 是运行时创建或挂载的目录，见[数据目录说明](#数据目录说明)。

```text
Emby-In-One/
├── cmd/emby-in-one/         Go 程序入口
├── internal/backend/       聚合、授权、虚拟 ID、播放代理、用户数据与管理 API
├── public/
│   ├── embed.go            将管理面板、Web 客户端与依赖嵌入 Go 二进制
│   ├── admin.html          管理面板页面
│   ├── admin.js            管理面板主模块
│   ├── admin-activity.js   上游观看活动管理
│   ├── admin-playback.js   当前播放只读面板
│   ├── admin-icons.js      管理面板图标（生成文件）
│   ├── admin-reorder.js    上游节点调序
│   ├── admin-upstream.js   上游节点表单与操作
│   ├── admin-logs.js       运行日志与日志级别
│   ├── admin-series-repair.js 剧集修复
│   ├── admin-id-reset.js 重置全部 ID 映射
│   ├── admin-theme.js      主题管理
│   ├── admin-metrics.js    实时性能
│   ├── admin-backup.js     备份与恢复
│   ├── web/               Web 客户端、播放会话、字幕及外观模块
│   └── vendor/            本地静态资源，含 web/libmedia/ 播放器及其 Worker/WASM
├── web-src/                播放器共享模块维护源，与 vendor 接线同步；不直接发布为静态目录
├── assets/                 管理面板与 Web 共用的 Tailwind CSS 构建输入
├── third_party/sqlite/     SQLite amalgamation，供 CGO 构建使用
├── scripts/                Docker 部署、镜像验证与发布策略辅助工具
├── .github/workflows/      构建校验、Release 与 Docker 工作流
├── docs/                   主题格式与主题包示例
├── legacy/                 V1.2.1 Node.js 参考实现，不参与当前 Go 构建
├── go.mod / go.sum         Go 模块、版本要求与依赖校验
├── package.json            面板 CSS 构建命令
├── tailwind.config.js      Tailwind 扫描与样式构建配置
├── Dockerfile              Go 程序及内置静态资源的容器构建
├── docker-compose.yml      Docker 源码构建部署
├── docker-compose.image.yml Docker 预构建镜像部署
├── eio-docker.sh           Docker 托管部署与生命周期操作
├── emby-in-one-cli.sh      SSH 运维菜单
├── install.sh              Docker 安装入口，支持 source/image 模式
└── release-install.sh      Release 二进制安装入口
```

- 容器部署与运维见 [DOCKER.md](DOCKER.md)。

---

## Star History

[![Star History Chart](https://api.star-history.com/svg?repos=ArizeSky/Emby-In-One&type=Date)](https://star-history.com/#ArizeSky/Emby-In-One&Date)

---

## 许可证

GNU General Public License v3.0
