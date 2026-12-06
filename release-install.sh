#!/usr/bin/env bash
set -euo pipefail
umask 077

# ╔════════════════════════════════════════════════════╗
# ║       Emby In One (Go) Release 一键安装脚本         ║
# ║       https://github.com/ArizeSky/Emby-In-One     ║
# ╚════════════════════════════════════════════════════╝

GITHUB_REPO="ArizeSky/Emby-In-One"
PROJECT_DIR="/opt/emby-in-one"
SERVICE_NAME="emby-in-one"
DEFAULT_PORT=8096
SERVICE_USER="eio"

# ── 颜色 ──
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
BOLD='\033[1m'
DIM='\033[2m'
NC='\033[0m'

info()  { echo -e "${GREEN}[信息]${NC} $*"; }
warn()  { echo -e "${YELLOW}[警告]${NC} $*"; }
error() { echo -e "${RED}[错误]${NC} $*"; exit 1; }

# ── 检测操作系统 ──
if [[ "$(uname -s)" != "Linux" ]]; then
  error "本脚本仅支持 Linux 系统"
fi

if [[ "$EUID" -ne 0 ]]; then
  error "请使用 root 权限运行此脚本 (sudo bash release-install.sh)"
fi

# ── 检测架构 ──
detect_arch() {
  local machine
  machine=$(uname -m)
  case "$machine" in
    x86_64|amd64)   echo "amd64" ;;
    aarch64|arm64)   echo "arm64" ;;
    armv7*|armv6*)   echo "arm" ;;
    mips)            echo "mips" ;;
    mipsel|mipsle)   echo "mipsle" ;;
    riscv64)         echo "riscv64" ;;
    *)               echo "" ;;
  esac
}

ARCH=$(detect_arch)
if [[ -z "$ARCH" ]]; then
  error "不支持的系统架构: $(uname -m)"
fi

info "系统架构: ${ARCH}"

# ── 检测依赖 ──
for cmd in curl grep sed sha256sum tar awk; do
  if ! command -v "$cmd" &>/dev/null; then
    error "缺少必要工具: ${cmd}，请先安装"
  fi
done

# ── 版本比较：$1 ≤ $2 ──
# 忽略 V/v 前缀与 -rc1 等预发布后缀，按点分段数值比较（最多三段，缺段按 0）
version_lte() {
  local a="${1#[Vv]}" b="${2#[Vv]}"
  a="${a%%-*}"; b="${b%%-*}"
  local A B i x y
  IFS='.' read -r -a A <<< "$a"
  IFS='.' read -r -a B <<< "$b"
  for i in 0 1 2; do
    x=$((10#${A[i]:-0})); y=$((10#${B[i]:-0}))
    (( x < y )) && return 0
    (( x > y )) && return 1
  done
  return 0
}

# ── 校验和验证 ──
# 发布流程必须为每个产物生成同名的 .sha256 文件，例如:
#   sha256sum Emby-In-One-linux-amd64-v1.4.5 > Emby-In-One-linux-amd64-v1.4.5.sha256
#   sha256sum admin.html admin.js emby-in-one-cli.sh > <各自同名>.sha256
verify_sha256() {
  local file="$1" url="$2"
  # V1.4.3 及更早的 Release 未附带 .sha256 产物，无从校验；默认跳过保证一键安装可用
  if [[ "${SKIP_SHA256:-false}" == true ]]; then
    return 0
  fi
  # 校验和文件里记录的是发布产物名，即 URL 的最后一段
  local asset_name
  asset_name=$(basename "${url}")
  local sha_file="${file}.sha256"
  if ! curl -fsSL --max-time 30 -o "${sha_file}" "${url}.sha256" 2>/dev/null; then
    rm -f "${sha_file}"
    # SKIP_SHA256 is true only for releases that predate the .sha256 artifacts
    # (<= V1.4.3) and that path already returned above. Reaching here means a
    # release that should publish a checksum did not: fail closed, because
    # installing an unverified binary is exactly what this check exists to
    # prevent. The documented escape hatch is SKIP_SHA256=true.
    error "未找到校验和文件: ${url}.sha256\n  该 Release 未附带校验和产物，无法确认下载内容是否被篡改，已中止安装。\n  确认信任该来源后可设置 SKIP_SHA256=true 重新运行。"
  fi
  local expected actual
  # 多文件合并的校验和必须包含与本资产名对应的条目；找不到就判定该文件
  # 无效并中止，绝不退回"任意首行"（同一 Release 里校验错文件等于没校验）。
  expected=$(awk -v want="${asset_name}" '
    { name=$2; sub(/^\*/, "", name); sub(/^\.\//, "", name) }
    name == want { print $1; exit }
  ' "${sha_file}" | grep -oE '^[0-9a-fA-F]{64}$' | head -1)
  rm -f "${sha_file}"
  if [[ -z "$expected" ]]; then
    error "校验和文件中未找到 ${asset_name} 的条目，或格式无法识别: ${url}.sha256\n  已中止安装。"
  fi
  actual=$(sha256sum "${file}" | awk '{print $1}')
  if [[ "${expected,,}" != "${actual,,}" ]]; then
    error "校验失败！下载内容可能已损坏或被篡改。\n  文件: ${url}\n  期望: ${expected}\n  实际: ${actual}"
  fi
  info "完整性校验通过: ${asset_name}"
}

# 下载并校验单个产物；先落到临时文件，校验通过后才原子替换目标文件，
# 这样下载失败不会破坏磁盘上已有的可用副本（例如已安装的 CLI 脚本）。
# 目标路径只允许是本脚本自己创建的临时/暂存目录，安装阶段才替换正式文件。
download_verified() {
  local url="$1" dest="$2"
  shift 2
  local tmp="${dest}.download.$$"
  if ! curl -fsSL --max-time 180 "$@" -o "${tmp}" "${url}"; then
    rm -f "${tmp}"
    return 1
  fi
  verify_sha256 "${tmp}" "${url}"
  mv -f "${tmp}" "${dest}"
}

# ── 检测版本（参数或自动获取最新） ──
if [[ -n "${1:-}" ]]; then
  VERSION_TAG="$1"
  info "指定安装版本: ${VERSION_TAG}"
else
  info "正在获取最新稳定版本..."
  VERSION_TAG=$(curl -sL --max-time 15 "https://api.github.com/repos/${GITHUB_REPO}/releases/latest" 2>/dev/null | grep -o '"tag_name" *: *"[^"]*"' | head -1 | sed 's/.*: *"//;s/"$//')
  if [[ -z "$VERSION_TAG" ]]; then
    error "无法获取最新版本信息，请检查网络连接。\n  如果处于 Pre-release 测试期，请指定版本安装: bash release-install.sh V1.3.0"
  fi
  info "最新稳定版本: ${VERSION_TAG}"
fi

# ── 处理大小写差异（GitHub Tag 为 V，文件名 为 v） ──
# 确保 URL 的 Tag 总是大写 V 开头
RELEASE_TAG="$VERSION_TAG"
if [[ "$RELEASE_TAG" =~ ^v(.*) ]]; then
  RELEASE_TAG="V${BASH_REMATCH[1]}"
elif [[ ! "$RELEASE_TAG" =~ ^[Vv] ]]; then
  RELEASE_TAG="V${RELEASE_TAG}"
fi

# 确保文件名的版本总是小写 v 开头
FILE_VERSION="$RELEASE_TAG"
if [[ "$FILE_VERSION" =~ ^V(.*) ]]; then
  FILE_VERSION="v${BASH_REMATCH[1]}"
fi

# 根据 build 目录里的命名规范构建二进制文件名
BINARY_NAME="Emby-In-One-linux-${ARCH}-${FILE_VERSION}"
DOWNLOAD_URL="https://github.com/${GITHUB_REPO}/releases/download/${RELEASE_TAG}/${BINARY_NAME}"

# ── 旧版 Release 无校验和产物 ──
# .sha256 产物自 V1.4.4-rc1 起才随 Release 发布。未指定版本时脚本会解析"最新稳定版"，
# 在 V1.4.4 正式版发布前那是 V1.4.3——没有校验和可校验，对这些版本默认跳过校验。
SKIP_SHA256=false
if version_lte "${RELEASE_TAG}" "V1.4.3"; then
  SKIP_SHA256=true
  warn "目标版本 ${RELEASE_TAG} 为 V1.4.3 及以下旧版 Release，未附带校验和产物，跳过完整性校验"
fi

# ── 目标识别（任何写入/停服之前完成） ──
# 目录已存在即视为已有安装: Docker 部署（或上次安装失败残留）的目录里没有
# emby-in-one 二进制，只按二进制判断会把它们误判为全新安装，
# 回滚时整目录删除，用户的 config/data 一并丢失。
IS_UPGRADE=false
_DIR_PREEXISTED=false
if [[ -d "${PROJECT_DIR}" ]]; then
  _DIR_PREEXISTED=true
  IS_UPGRADE=true
  warn "检测到已有安装目录 ${PROJECT_DIR}，将执行覆盖安装升级"
fi

# 解析真实路径，拒绝把项目目录指向系统根等危险位置。
PROJECT_REAL=$(readlink -f "${PROJECT_DIR}" 2>/dev/null || printf '%s' "${PROJECT_DIR}")
if [[ -z "${PROJECT_REAL}" || "${PROJECT_REAL}" == "/" || "${PROJECT_REAL}" == "/usr" || "${PROJECT_REAL}" == "/var" ]]; then
  error "拒绝在危险路径 ${PROJECT_DIR} 上安装"
fi

# 托管 Docker 布局检测（eio-docker.sh 管理）: 这些目录由管理器维护，
# 二进制安装会与同一份 config/data 形成两套更新路径。
if [[ "$IS_UPGRADE" == true && ! -f "${PROJECT_DIR}/emby-in-one" ]]; then
  if [[ -f "${PROJECT_DIR}/.eio-deployment.json" || -f "${PROJECT_DIR}/.eio-compose.yml" ]]; then
    error "检测到 ${PROJECT_DIR} 由 Emby-In-One Docker 管理器托管（.eio-deployment.json）。\n  请使用 eio-docker.sh 或 emby-in-one 菜单更新；如确需转换为二进制部署，请先卸载或迁移。"
  fi
  if [[ -f "${PROJECT_DIR}/docker-compose.yml" ]]; then
    if command -v docker &>/dev/null && docker ps --format '{{.Names}}' 2>/dev/null | grep -qx 'emby-in-one'; then
      error "检测到 Docker 部署的容器 emby-in-one 正在运行，并行安装二进制部署会端口冲突。\n  请先停止容器 (docker stop emby-in-one) 或继续使用 Docker 方式更新。"
    fi
    warn "检测到 ${PROJECT_DIR} 为 Docker 部署布局（容器未在运行），将安装二进制部署"
  fi
fi

# ── 事务状态 ──
# 本次运行的唯一标识：备份、暂存、变更清单都以它命名，绝不依赖上一代留下的
# 固定名 .bak 文件判断“当前安装前的状态”。
RUN_ID="$(date -u +%Y%m%dT%H%M%SZ).$$"
STAGING_DIR=""
BACKUP_DIR="${PROJECT_DIR}/.eio-install-backup-${RUN_ID}"
CHANGED_MANIFEST="${BACKUP_DIR}/changed.list"
# 本次是否真正改动过磁盘（只有进入安装阶段才可能为真）。
_ROLLBACK_NEEDED=false
_INSTALL_STARTED=false
_BINARY_INSTALLED=false
_UNIT_INSTALLED=false
_UNIT_BACKED_UP=false
_SERVICE_WAS_RUNNING=false
_SERVICE_STARTED=false
_MIGRATED_FROM_ROOT=false
_USER_CREATED=false
_GROUP_CREATED=false
_FRESH_DIR_CREATED=false
TMP_FILE=""

cleanup_staging() {
  if [[ -n "${STAGING_DIR:-}" && -d "${STAGING_DIR}" ]]; then
    rm -rf "${STAGING_DIR}" 2>/dev/null || true
  fi
  STAGING_DIR=""
}

# 记录并备份一个将被替换的路径；restore_round() 只按本清单恢复。
backup_path() {
  local kind="$1" path="$2" backup
  mkdir -p "${BACKUP_DIR}/files" || return 1
  backup="${BACKUP_DIR}/files/$(printf '%s' "${kind}-${path}" | tr '/ ' '__')"
  printf '%s|%s|%s\n' "${kind}" "${path}" "${backup}" >> "${CHANGED_MANIFEST}" || return 1
  if [[ -e "${path}" ]]; then
    cp -a "${path}" "${backup}" || return 1
  fi
  return 0
}

# 原子安装一个暂存文件到目标位置：先写同目录临时名，再 rename，
# 目标文件不可能出现半写状态。
install_atomic() {
  local src="$1" dest="$2" mode="${3:-0644}"
  local tmp="${dest}.eio-new.${RUN_ID}"
  cp -f "${src}" "${tmp}" || { rm -f "${tmp}"; return 1; }
  chmod "${mode}" "${tmp}" || { rm -f "${tmp}"; return 1; }
  mv -f "${tmp}" "${dest}" || { rm -f "${tmp}"; return 1; }
  return 0
}

# 按清单恢复本次改动的路径：有备份的拷回，原本不存在的删除。
restore_round() {
  local kind path backup
  [[ -f "${CHANGED_MANIFEST}" ]] || return 0
  while IFS='|' read -r kind path backup; do
    [[ -n "${path}" ]] || continue
    case "${kind}" in
      project|system)
        if [[ -e "${backup}" ]]; then
          mkdir -p "$(dirname "${path}")"
          cp -a "${backup}" "${path}" 2>/dev/null || true
        else
          rm -f "${path}" 2>/dev/null || true
        fi
        ;;
    esac
  done < "${CHANGED_MANIFEST}"
  if [[ -f "${BACKUP_DIR}/config-data.tar" ]]; then
    # Only a readable archive is a usable snapshot: never delete the live data
    # directory when the archive was truncated.
    if tar -tf "${BACKUP_DIR}/config-data.tar" >/dev/null 2>&1; then
      rm -rf "${PROJECT_DIR}/config" "${PROJECT_DIR}/data"
      tar -xpf "${BACKUP_DIR}/config-data.tar" -C "${PROJECT_DIR}" 2>/dev/null || true
    fi
  fi
}

# service_stays_active UNIT [WARM_SECONDS] [STABLE_SECONDS]
#
# 先把 UNIT 等成 active（有界），再要求它在随后 STABLE_SECONDS 秒里持续 active。
# Type=simple 的进程可能在 systemctl start 返回后一两百毫秒内就崩掉，但那一眼
# is-active 已经翻过 active 了；只认第一次成功会让脚本在服务已死的情况下关掉
# 回滚、以 0 退出。两个时长做成参数，只为了能用秒级窗口测试这段逻辑。
service_stays_active() {
  local unit="$1" warm_seconds="${2:-10}" stable_seconds="${3:-3}"
  local waited=0
  while (( waited < warm_seconds )); do
    if systemctl is-active --quiet "${unit}"; then
      break
    fi
    waited=$((waited + 1))
    sleep 1
  done
  if ! systemctl is-active --quiet "${unit}"; then
    return 1
  fi
  local stable=0
  while (( stable < stable_seconds )); do
    stable=$((stable + 1))
    sleep 1
    if ! systemctl is-active --quiet "${unit}"; then
      return 1
    fi
  done
  return 0
}

cleanup() {
  local exit_code=$?
  if [[ "$_ROLLBACK_NEEDED" != true || $exit_code -eq 0 ]]; then
    cleanup_staging
    return
  fi
  warn "安装失败，正在回滚..."
  # 只删本次真正创建的文件。TMP_FILE 由 mktemp 生成随机名，不能再用
  # /tmp/emby-in-one-install-$$* 这类 $$ 前缀 glob：$$ 可预测，pid 复用时会误删
  # 其它进程的文件。TMP_FILE 要到下载前才赋值，而 trap 更早装好，所以必须用
  # :- 兜底，避免 set -e 下 cleanup 因未定义变量自己失败、回滚半途而废。
  if [[ -n "${TMP_FILE:-}" ]]; then
    # download_verified 的下载中间文件是 "${TMP_FILE}.download.<pid>"；
    # 校验失败会经 error/exit 直接进 cleanup，必须一并清掉。
    rm -f "${TMP_FILE}" "${TMP_FILE}".download.* 2>/dev/null || true
  fi
  cleanup_staging
  if [[ "$_INSTALL_STARTED" == true ]]; then
    # 新版本已经被启动过：先停掉它，再恢复本次改动的文件与配置/数据快照。
    if [[ "$_SERVICE_STARTED" == true ]] && command -v systemctl &>/dev/null; then
      systemctl stop "${SERVICE_NAME}" 2>/dev/null || true
    fi
    restore_round
    if [[ "$IS_UPGRADE" == true && -f "${BACKUP_DIR}/config-data.tar" ]]; then
      info "已恢复本次安装前的 config/data 快照"
    fi
    if [[ "$_FRESH_DIR_CREATED" == true && "$IS_UPGRADE" != true ]]; then
      rm -rf "${PROJECT_DIR}"
      info "已清理本次安装创建的目录"
    fi
    # 还原/清理 systemd unit。必须放在"重新启动服务"之前:
    # 旧部署的 unit 是 User=root，先恢复它再启动才不会再撞上非 root 的目录属主。
    if [[ "$_UNIT_BACKED_UP" == true && -f "${BACKUP_DIR}/unit.service" ]]; then
      cp -a "${BACKUP_DIR}/unit.service" "/etc/systemd/system/${SERVICE_NAME}.service"
      if command -v systemctl &>/dev/null; then
        systemctl daemon-reload 2>/dev/null || true
      fi
      info "已还原原有 systemd 服务文件"
    elif [[ "$_UNIT_INSTALLED" == true ]]; then
      rm -f "/etc/systemd/system/${SERVICE_NAME}.service"
      if command -v systemctl &>/dev/null; then
        systemctl daemon-reload 2>/dev/null || true
      fi
      info "已移除本次生成的 systemd 服务文件"
    fi
    if [[ "$IS_UPGRADE" == true ]]; then
      warn "原有 config/ data/ log/ 目录已保留；失败现场保留在 ${BACKUP_DIR}"
    fi
  fi
  if [[ "$IS_UPGRADE" == true && "$_SERVICE_WAS_RUNNING" == true && "$_SERVICE_STARTED" != true ]] && command -v systemctl &>/dev/null; then
    # 升级过程中服务已被停止，回滚后必须重新拉起，否则用户侧一直停机。
    # 这也覆盖“停在备份阶段、尚未替换文件”的失败路径。
    if systemctl start "${SERVICE_NAME}" 2>/dev/null; then
      info "已重新启动服务"
    else
      warn "旧版本服务启动失败，请手动执行: systemctl start ${SERVICE_NAME}"
    fi
  fi
  # 清理本次运行创建的专用用户/组（安装前已存在的不动）
  if [[ "$_USER_CREATED" == true ]]; then
    userdel "${SERVICE_USER}" 2>/dev/null || true
  fi
  if [[ "$_GROUP_CREATED" == true ]]; then
    groupdel "${SERVICE_USER}" 2>/dev/null || true
  fi
  echo -e "${RED}[错误]${NC} 安装已回滚。请查看上方错误信息后重试。"
}

trap cleanup EXIT

# ── 开始安装 ──
echo ""
echo -e "${BOLD}${CYAN}╔════════════════════════════════════════════════════╗${NC}"
echo -e "${BOLD}${CYAN}║        Emby In One (Release) 安装程序  ${VERSION_TAG}    ║${NC}"
echo -e "${BOLD}${CYAN}╚════════════════════════════════════════════════════╝${NC}"
echo ""

# ── 准备阶段：只写临时目录，不触碰现有安装 ──
# mktemp 生成不可预测的名字：/tmp 是共享可写目录，固定的 ...-$$ 可以被本地其它
# 用户预先创建（同名文件或符号链接）抢占，也能在下载与校验之间被替换内容。
# 模板必须以 X 序列结尾（GNU 接受 ...XXXX.sh 这种后缀写法，BSD mktemp 不接受）。
# mktemp 会先建一个 0600 空文件，download_verified 用 curl -o 直接覆盖它、
# 判据是 curl 的退出码，不看文件是否存在/大小。
STAGING_DIR=$(mktemp -d /tmp/emby-in-one-stage.XXXXXX) || error "无法创建暂存目录（/tmp 不可写？），已中止安装"
TMP_FILE=$(mktemp /tmp/emby-in-one-install.XXXXXX) || error "无法创建临时文件（/tmp 不可写？），已中止安装"

info "正在下载 ${BINARY_NAME}..."
if ! download_verified "${DOWNLOAD_URL}" "${TMP_FILE}" --progress-bar; then
  error "下载失败！\n  请检查版本 ${VERSION_TAG} 和架构 ${ARCH} 是否存在该 release。\n  下载地址: ${DOWNLOAD_URL}"
fi

# 面板资产与 CLI 都先落到暂存目录；Release 缺产物时保留“使用内嵌副本/保留旧副本”
# 的既有语义，但暂存失败不会动磁盘上的正式文件。
STAGED_ADMIN_HTML=false
STAGED_ADMIN_JS=false
STAGED_CLI=false
info "正在获取配套资源文件..."
for ASSET_FILE in admin.html admin.js; do
  ASSET_URL="https://github.com/${GITHUB_REPO}/releases/download/${RELEASE_TAG}/${ASSET_FILE}"
  if download_verified "${ASSET_URL}" "${STAGING_DIR}/${ASSET_FILE}" -s; then
    case "${ASSET_FILE}" in
      admin.html) STAGED_ADMIN_HTML=true ;;
      admin.js)   STAGED_ADMIN_JS=true ;;
    esac
  else
    warn "未在 Release ${RELEASE_TAG} 中找到 ${ASSET_FILE}，安装后将使用二进制内嵌副本"
  fi
done

CLI_URL="https://github.com/${GITHUB_REPO}/releases/download/${RELEASE_TAG}/emby-in-one-cli.sh"
if download_verified "${CLI_URL}" "${STAGING_DIR}/emby-in-one-cli.sh" -s; then
  STAGED_CLI=true
fi

# ── 停服与备份 ──
# 从这里开始才允许改动现有安装。先停服务，再完整备份本轮可能改动的路径。
_ROLLBACK_NEEDED=true

if [[ "$IS_UPGRADE" == true ]]; then
  if command -v systemctl &>/dev/null && systemctl is-active --quiet "${SERVICE_NAME}" 2>/dev/null; then
    info "正在停止服务..."
    systemctl stop "${SERVICE_NAME}"
    _SERVICE_WAS_RUNNING=true
  elif ! command -v systemctl &>/dev/null; then
    # 非 systemd 环境按进程名判断（只读检查，不强行结束未知进程）
    if pgrep -x emby-in-one &>/dev/null; then
      warn "检测到 emby-in-one 进程但无法用 systemctl 停止；继续安装前请确认它来自本安装目录"
    fi
  fi
fi

mkdir -p "${BACKUP_DIR}" || error "无法创建备份目录 ${BACKUP_DIR}"
chmod 700 "${BACKUP_DIR}"
: > "${CHANGED_MANIFEST}" || error "无法写入备份清单"

if [[ "$IS_UPGRADE" == true ]]; then
  # 备份空间预检：config + data 快照需要与现有体积同量级（含 20% 余量）。
  _SNAPSHOT_BYTES=$(du -sb "${PROJECT_DIR}/config" "${PROJECT_DIR}/data" 2>/dev/null | awk '{s+=$1} END {print s+0}' || true)
  _SNAPSHOT_BYTES=${_SNAPSHOT_BYTES:-0}
  _AVAIL_BYTES=$(df -B1 --output=avail "${PROJECT_DIR}" 2>/dev/null | tail -1 | tr -d ' ' || true)
  if [[ -n "${_AVAIL_BYTES}" ]] && (( _SNAPSHOT_BYTES > 0 )) && (( _AVAIL_BYTES < _SNAPSHOT_BYTES + _SNAPSHOT_BYTES / 5 + 64 * 1024 * 1024 )); then
    error "可用磁盘空间不足，无法安全备份 config/data（需要约 $((_SNAPSHOT_BYTES / 1024 / 1024)) MiB 余量），已中止安装。"
  fi
  # 停服后再打包，保证 SQLite 主库与 WAL/SHM 处于同一时刻。
  tar -cpf "${BACKUP_DIR}/config-data.tar" -C "${PROJECT_DIR}" config data 2>/dev/null \
    || error "备份 ${PROJECT_DIR}/config 与 data 失败，已中止安装（未替换任何文件）。"
  info "已备份本次安装前的 config/data 快照"
fi

# 记录并备份本轮要替换的路径；备份不完整就不进入替换阶段。
backup_path project "${PROJECT_DIR}/emby-in-one" || error "备份旧二进制失败，已中止安装"
backup_path project "${PROJECT_DIR}/public/admin.html" || error "备份旧面板 admin.html 失败，已中止安装"
backup_path project "${PROJECT_DIR}/public/admin.js" || error "备份旧面板 admin.js 失败，已中止安装"
backup_path project "${PROJECT_DIR}/emby-in-one-cli.sh" || error "备份旧 CLI 脚本失败，已中止安装"
backup_path project "${PROJECT_DIR}/release-install.sh" || error "备份旧安装脚本失败，已中止安装"
if [[ -f "/etc/systemd/system/${SERVICE_NAME}.service" ]]; then
  cp -a "/etc/systemd/system/${SERVICE_NAME}.service" "${BACKUP_DIR}/unit.service"
  _UNIT_BACKED_UP=true
fi
backup_path system "/usr/local/bin/emby-in-one" || true

# ── 安装阶段 ──
_INSTALL_STARTED=true
mkdir -p "${PROJECT_DIR}"/{config,data,log,public}
if [[ "$IS_UPGRADE" != true ]]; then
  _FRESH_DIR_CREATED=true
fi

install_atomic "${TMP_FILE}" "${PROJECT_DIR}/emby-in-one" 0755 || error "替换二进制失败，已回滚"
_BINARY_INSTALLED=true
rm -f "${TMP_FILE}"; TMP_FILE=""
info "二进制文件已成功安装到 ${PROJECT_DIR}/emby-in-one"

# 安装后核对真实版本；Release 二进制必须自报与文件名一致的版本。
_ACTUAL_VERSION=$("${PROJECT_DIR}/emby-in-one" --version 2>/dev/null | head -1 | tr -d '\r' || true)
_EXPECTED_VERSION="${FILE_VERSION#[Vv]}"
_ACTUAL_VERSION_STRIPPED="${_ACTUAL_VERSION#[Vv]}"
if [[ -n "${_ACTUAL_VERSION}" && "${_ACTUAL_VERSION}" != "dev" && "${_ACTUAL_VERSION_STRIPPED}" != "${_EXPECTED_VERSION}" ]]; then
  error "安装后的二进制自报版本 ${_ACTUAL_VERSION} 与目标 ${_EXPECTED_VERSION} 不一致，已回滚"
fi

# ── 生成默认配置（仅首次安装） ──
if [[ ! -f "${PROJECT_DIR}/config/config.yaml" ]]; then
  ADMIN_PASS=$(head -c 24 /dev/urandom | base64 | tr -d '/+=' | head -c 16)
  if [[ ${#ADMIN_PASS} -lt 12 ]]; then
    error "生成初始管理员密码失败，已回滚"
  fi
  cat > "${PROJECT_DIR}/config/config.yaml" << EOF
server:
  port: ${DEFAULT_PORT}
  name: "Emby-In-One"

admin:
  username: "admin"
  password: '${ADMIN_PASS}'

playback:
  mode: "proxy"

timeouts:
  api: 30000
  global: 15000
  login: 30000
  healthCheck: 30000
  healthInterval: 60000

proxies: []

upstream: []
EOF
  chmod 600 "${PROJECT_DIR}/config/config.yaml"
  info "已生成默认配置（管理员密码将在下方显示）"
fi

# ── 安装面板资产（暂存成功才替换；缺失则回退内嵌/保留旧副本） ──
if [[ "$STAGED_ADMIN_HTML" == true ]]; then
  install_atomic "${STAGING_DIR}/admin.html" "${PROJECT_DIR}/public/admin.html" 0644 || error "安装 admin.html 失败，已回滚"
else
  rm -f "${PROJECT_DIR}/public/admin.html"
fi
if [[ "$STAGED_ADMIN_JS" == true ]]; then
  install_atomic "${STAGING_DIR}/admin.js" "${PROJECT_DIR}/public/admin.js" 0644 || error "安装 admin.js 失败，已回滚"
else
  rm -f "${PROJECT_DIR}/public/admin.js"
fi

# ── 安装 SSH 管理脚本 ──
install_cli_script() {
  install_atomic "${PROJECT_DIR}/emby-in-one-cli.sh" /usr/local/bin/emby-in-one 0755 || return 1
  return 0
}
if [[ "$STAGED_CLI" == true ]]; then
  install_atomic "${STAGING_DIR}/emby-in-one-cli.sh" "${PROJECT_DIR}/emby-in-one-cli.sh" 0755 \
    || error "安装 emby-in-one-cli.sh 失败，已回滚"
  install_cli_script || error "安装 /usr/local/bin/emby-in-one 失败，已回滚"
  info "SSH 管理菜单已安装 (使用 'emby-in-one' 命令即可呼出)"
else
  # download_verified 失败不会破坏磁盘上已有的副本；升级场景下保留旧版并继续安装，
  # 全新安装则留待手动补充。
  if [[ -f "${PROJECT_DIR}/emby-in-one-cli.sh" ]]; then
    install_cli_script || warn "更新 /usr/local/bin/emby-in-one 失败，保留旧命令"
    warn "未在 Release ${RELEASE_TAG} 中找到 emby-in-one-cli.sh，保留磁盘上已有的副本"
  else
    warn "SSH 管理脚本拉取失败。之后可手动补充。"
  fi
fi

# ── 把本脚本留在安装目录 ──
# SSH 菜单更新时优先复用这份磁盘副本，避免每次更新都从网络拉取脚本。
# 如果脚本本身就是从安装目录运行的，跳过复制，避免同文件自我覆盖。
_SCRIPT_SELF=$(readlink -f "$0" 2>/dev/null || printf '%s' "$0")
_SCRIPT_DEST=$(readlink -f "${PROJECT_DIR}/release-install.sh" 2>/dev/null || printf '%s' "${PROJECT_DIR}/release-install.sh")
if [[ -f "$0" && "${_SCRIPT_SELF}" != "${_SCRIPT_DEST}" ]]; then
  install_atomic "$0" "${PROJECT_DIR}/release-install.sh" 0755 || warn "保存安装脚本副本失败，可稍后手动补充"
fi

# ── 创建专用运行用户（服务不以 root 运行） ──
if ! getent group "${SERVICE_USER}" &>/dev/null && command -v groupadd &>/dev/null; then
  if groupadd -r "${SERVICE_USER}" 2>/dev/null; then
    _GROUP_CREATED=true
  fi
fi
if ! id -u "${SERVICE_USER}" &>/dev/null; then
  if command -v useradd &>/dev/null; then
    # 同名组已存在时必须显式 -g 指定，否则 useradd 会尝试再建同名组而失败
    # （"group eio exists - if you want to add this user to that group, use -g."）
    USERADD_GROUP_ARGS=()
    if getent group "${SERVICE_USER}" &>/dev/null; then
      USERADD_GROUP_ARGS=(-g "${SERVICE_USER}")
    fi
    if useradd -r "${USERADD_GROUP_ARGS[@]}" -s /usr/sbin/nologin "${SERVICE_USER}" 2>/dev/null \
      || useradd -r "${USERADD_GROUP_ARGS[@]}" -s /sbin/nologin "${SERVICE_USER}" 2>/dev/null; then
      _USER_CREATED=true
      info "已创建专用运行用户: ${SERVICE_USER}"
    else
      error "无法创建专用运行用户 ${SERVICE_USER}"
    fi
  else
    error "缺少 useradd，无法创建专用运行用户 ${SERVICE_USER}"
  fi
fi

# 升级既有 root 部署时，把属主迁移到专用用户（含 config/data/log）
_OLD_OWNER=$(stat -c '%U' "${PROJECT_DIR}" 2>/dev/null || echo "")
if [[ "$_DIR_PREEXISTED" == true && -n "$_OLD_OWNER" && "$_OLD_OWNER" != "${SERVICE_USER}" ]]; then
  _MIGRATED_FROM_ROOT=true
  info "检测到旧部署属主为 ${_OLD_OWNER}，正在迁移到 ${SERVICE_USER}"
fi
if ! chown -R "${SERVICE_USER}:${SERVICE_USER}" "${PROJECT_DIR}" 2>/dev/null; then
  chown -R "${SERVICE_USER}" "${PROJECT_DIR}" 2>/dev/null \
    || error "无法将 ${PROJECT_DIR} 属主改为 ${SERVICE_USER}"
fi
# 运行期数据目录只给服务用户可写，其他本地用户不可读（库内含口令哈希与观看历史）。
chmod 700 "${PROJECT_DIR}/data" 2>/dev/null || true
chmod 700 "${BACKUP_DIR}" 2>/dev/null || true

# ── 创建 systemd 服务 ──
if command -v systemctl &>/dev/null; then
  cat > /etc/systemd/system/${SERVICE_NAME}.service << EOF
[Unit]
Description=Emby In One Aggregator
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${SERVICE_USER}
WorkingDirectory=${PROJECT_DIR}
ExecStart=${PROJECT_DIR}/emby-in-one
Restart=on-failure
RestartSec=5
LimitNOFILE=65536

# 安全加固
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=${PROJECT_DIR}

[Install]
WantedBy=multi-user.target
EOF
  _UNIT_INSTALLED=true
  systemctl daemon-reload
  systemctl enable "${SERVICE_NAME}" >/dev/null 2>&1
  info "systemd 服务已配置并设为开机启动（运行用户: ${SERVICE_USER}）"
fi

# ── 启动服务 ──
# 只对“原本就应运行”的实例执行启动：全新安装启动；升级时只有安装前服务在运行
# 才重新启动，原本停服的实例保持停服，不擅自改变运维状态。
_SHOULD_START=false
if [[ "$IS_UPGRADE" != true || "$_SERVICE_WAS_RUNNING" == true ]]; then
  _SHOULD_START=true
fi

if command -v systemctl &>/dev/null; then
  if [[ "$_SHOULD_START" == true ]]; then
    # start 自身失败不在这里退出：交给下面的有界轮询统一判定并打印诊断
    systemctl start "${SERVICE_NAME}" || true
    if service_stays_active "${SERVICE_NAME}"; then
      _SERVICE_STARTED=true
    fi
    if [[ "$_SERVICE_STARTED" != true ]]; then
      # 只打印 unit 状态与最近日志行；不读 config.yaml，避免把管理员口令带进日志
      warn "服务未能启动，最近状态:"
      systemctl status "${SERVICE_NAME}" --no-pager -l 2>&1 | tail -n 20 || true
      error "服务启动失败，已回滚到安装前的状态。\n  请手动检查: systemctl status ${SERVICE_NAME}"
    fi
    info "服务已成功启动！"
  else
    info "安装前服务处于停止状态，本次保持停止；需要时执行: systemctl start ${SERVICE_NAME}"
  fi
else
  if [[ "$_SHOULD_START" == true ]]; then
    cd "${PROJECT_DIR}"
    _SERVICE_PID=""
    _SERVICE_OWNER="root"
    # 非 systemd 环境同样尽量降权运行
    if command -v runuser &>/dev/null; then
      nohup runuser -u "${SERVICE_USER}" -- ./emby-in-one > "${PROJECT_DIR}/log/stdout.log" 2>&1 &
      _SERVICE_PID=$!
      _SERVICE_OWNER="${SERVICE_USER}"
    else
      nohup ./emby-in-one > "${PROJECT_DIR}/log/stdout.log" 2>&1 &
      _SERVICE_PID=$!
      warn "未找到 runuser，服务以 root 身份在后台启动"
    fi
    # 后台进程可能起完就崩，必须确认 PID 还活着；两条启动分支共用这段检查。
    sleep 3
    if ! kill -0 "${_SERVICE_PID}" 2>/dev/null; then
      warn "服务进程启动后已退出，最近日志:"
      tail -n 20 "${PROJECT_DIR}/log/stdout.log" 2>/dev/null || true
      error "服务启动失败，已回滚到安装前的状态 (PID: ${_SERVICE_PID})"
    fi
    info "服务已在后台以 ${_SERVICE_OWNER} 身份启动 (PID: ${_SERVICE_PID})"
  else
    info "安装前服务处于停止状态，本次保持停止"
  fi
fi

_ROLLBACK_NEEDED=false

# ── 收尾：只清理本轮明确可清理的内容 ──
# 固定名的历史 .bak 一律不再作为当前事务依据，成功后清除以免下一轮误用；
# 失败现场（本轮备份目录）在成功时删除，历史目录最多保留一份便于人工排查。
rm -f "/etc/systemd/system/${SERVICE_NAME}.service.bak" 2>/dev/null || true
rm -f "${PROJECT_DIR}/emby-in-one.bak" 2>/dev/null || true
rm -rf "${BACKUP_DIR}" 2>/dev/null || true
cleanup_staging
_OLD_BACKUPS=$(ls -1dt "${PROJECT_DIR}"/.eio-install-backup-* 2>/dev/null || true)
if [[ -n "${_OLD_BACKUPS}" ]]; then
  printf '%s\n' "${_OLD_BACKUPS}" | tail -n +2 | while read -r _OLD_BACKUP; do
    [[ -n "${_OLD_BACKUP}" ]] && rm -rf "${_OLD_BACKUP}" 2>/dev/null || true
  done
fi

# ── 安装完成 ──
echo ""
echo -e "${BOLD}${GREEN}╔════════════════════════════════════════════════════╗${NC}"
echo -e "${BOLD}${GREEN}║           安装与启动完成！                          ║${NC}"
echo -e "${BOLD}${GREEN}╚════════════════════════════════════════════════════╝${NC}"
echo ""

PORT=${DEFAULT_PORT}
if [[ -f "${PROJECT_DIR}/config/config.yaml" ]]; then
  CONFIGURED_PORT=$(grep "^  port:" "${PROJECT_DIR}/config/config.yaml" 2>/dev/null | head -1 | sed 's/.*port:[[:space:]]*//' | tr -d "'\"")
  if [[ -n "$CONFIGURED_PORT" ]]; then
    PORT=$CONFIGURED_PORT
  fi
fi

# 取本机出口地址（不查询第三方 ip.sb，避免把服务器 IP 泄露给外部服务）
PUBLIC_IP=$(ip route get 1.1.1.1 2>/dev/null | grep -oE 'src [0-9.]+' | awk '{print $2}' | head -1)
if [[ -z "$PUBLIC_IP" ]]; then
  PUBLIC_IP=$(hostname -I 2>/dev/null | awk '{print $1}')
fi
PUBLIC_IP=${PUBLIC_IP:-your-server-ip}

echo -e "  ${BOLD}版本号${NC}         ${VERSION_TAG}"
echo -e "  ${BOLD}安装目录${NC}       ${PROJECT_DIR}"
echo -e "  ${BOLD}运行用户${NC}       ${SERVICE_USER} (非 root)"
echo -e "  ${BOLD}用户访问地址${NC}   ${GREEN}http://${PUBLIC_IP}:${PORT}${NC}"
echo -e "  ${BOLD}管理面板地址${NC}   ${GREEN}http://${PUBLIC_IP}:${PORT}/admin${NC}"
if [[ "$PUBLIC_IP" =~ ^(10\.|127\.|192\.168\.|172\.(1[6-9]|2[0-9]|3[01])\.) ]]; then
  echo -e "  ${YELLOW}提示${NC}             检测到内网地址（NAT / 端口映射环境），请以实际公网地址访问"
fi
if [[ "$_MIGRATED_FROM_ROOT" == true ]]; then
  echo ""
  echo -e "  ${YELLOW}说明${NC}             本次升级已把 ${PROJECT_DIR} 属主从 ${_OLD_OWNER} 迁移到 ${SERVICE_USER}，"
  echo -e "                   服务不再以 root 运行；如有外部脚本以 root 读写 config/ data/ 需自行调整"
fi

if [[ -n "${ADMIN_PASS:-}" ]]; then
  echo ""
  echo -e "  ${BOLD}管理员账号${NC}     admin"
  echo -e "  ${BOLD}初始随机密码${NC}   ${YELLOW}${ADMIN_PASS}${NC}"
  echo -e "  ${RED}🚨 请务必保存！由于使用了哈希加密，关闭提示后无法查询，只能使用 SSH 菜单重置${NC}"
fi

echo ""
echo -e "  ${DIM}------------------- 日常用法备忘 -------------------${NC}"
echo -e "  ${DIM}1. 呼出管理菜单并重置密码: ${BOLD}emby-in-one${NC}"
echo -e "  ${DIM}2. 查看引擎实时运行情况:   journalctl -u ${SERVICE_NAME} -f${NC}"
echo -e "  ${DIM}3. 重启/启停聚合代理服务:  systemctl {start|stop|restart} ${SERVICE_NAME}${NC}"
echo ""
