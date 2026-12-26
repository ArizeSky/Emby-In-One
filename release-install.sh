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
# 写入账户备注（GECOS）。卸载时只删除带此备注的账户，须与 emby-in-one-cli.sh 一致。
SERVICE_USER_MARK="Emby In One service"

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
# 忽略 V/v 前缀与 -rc1 等预发布后缀，按点分段数值比较（最多三段，缺段按 0）。
# 大于返回 1，无法比较返回 2，避免非法输入在算术阶段报错或误入免校验窗口。
version_lte() {
  local pattern='^[Vv]?[0-9]{1,18}(\.[0-9]{1,18}){0,2}(-[0-9A-Za-z][0-9A-Za-z.-]*)?$'
  [[ "$1" =~ $pattern && "$2" =~ $pattern ]] || return 2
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
# 非法或过长的数字段不能进入算术比较，以免误入旧版免校验窗口。
if [[ ! "$VERSION_TAG" =~ ^[Vv]?[0-9]{1,18}(\.[0-9]{1,18}){1,2}(-[0-9A-Za-z][0-9A-Za-z.-]*)?$ ]]; then
  error "Release 版本号格式不正确"
fi
RELEASE_TAG="V${VERSION_TAG#[Vv]}"
FILE_VERSION="v${VERSION_TAG#[Vv]}"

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
# 预建空目录按新安装处理。保留数据重装与升级共用快照和回滚流程。
IS_UPGRADE=false
_DIR_PREEXISTED=false
_EMPTY_OWNER=""
_EMPTY_MODE=""
if [[ ( -e "$PROJECT_DIR" || -L "$PROJECT_DIR" ) && ! -d "$PROJECT_DIR" ]]; then
  error "安装目标不是有效目录：${PROJECT_DIR}"
fi
PROJECT_REAL=$(readlink -f -- "$PROJECT_DIR") || error "无法解析安装目录 ${PROJECT_DIR}"
if [[ -z "$PROJECT_REAL" || "$PROJECT_REAL" == / || "$PROJECT_REAL" == /usr || "$PROJECT_REAL" == /var ]]; then
  error "拒绝在危险路径 ${PROJECT_DIR} 上安装"
fi

if [[ -d "$PROJECT_DIR" ]]; then
  _DIR_PREEXISTED=true
  _FIRST_ENTRY=$(find "$PROJECT_REAL" -mindepth 1 -maxdepth 1 -print -quit) || error "无法检查安装目录"
  if [[ -z "$_FIRST_ENTRY" ]]; then
    [[ ! -L "$PROJECT_DIR" ]] || error "新安装请选择非符号链接的空目录"
    exec {_FRESH_FD}< "$PROJECT_DIR" || error "无法打开安装目录"
    _EMPTY_OWNER=$(stat -c '%u:%g' -- "$PROJECT_DIR") || error "无法读取目录属主"
    _EMPTY_MODE=$(stat -c '%a' -- "$PROJECT_DIR") || error "无法读取目录权限"
  else
    [[ ! -L "${PROJECT_DIR}/emby-in-one" ]] || error "拒绝升级符号链接指向的二进制"
    if [[ -f "${PROJECT_DIR}/.eio-deployment.json" || -f "${PROJECT_DIR}/.eio-compose.yml" ]]; then
      error "检测到 ${PROJECT_DIR} 由 Emby-In-One Docker 管理器托管（.eio-deployment.json）。\n  请使用 eio-docker.sh 或 emby-in-one 菜单更新；如确需转换为二进制部署，请先卸载或迁移。"
    fi
    if [[ ! -f "${PROJECT_DIR}/emby-in-one" ]]; then
      if [[ ! -f "${PROJECT_DIR}/config/config.yaml" || -L "${PROJECT_DIR}/config/config.yaml" ]]; then
        error "安装目录非空且无法识别已有安装，请选择空目录。"
      fi
      if [[ -f "${PROJECT_DIR}/docker-compose.yml" ]]; then
        if command -v docker &>/dev/null && docker ps --format '{{.Names}}' 2>/dev/null | grep -qx 'emby-in-one'; then
          error "检测到 Docker 部署的容器 emby-in-one 正在运行，并行安装二进制部署会端口冲突。\n  请先停止容器 (docker stop emby-in-one) 或继续使用 Docker 方式更新。"
        fi
        warn "检测到 ${PROJECT_DIR} 为 Docker 部署布局（容器未在运行），将安装二进制部署"
      fi
    fi
    IS_UPGRADE=true
    warn "检测到已有安装目录 ${PROJECT_DIR}，将执行覆盖安装升级"
  fi
fi

# ── 事务状态 ──
# 卸载后保留的数据需要快照，但没有旧二进制或服务时无需保留停服状态。
_HAD_BINARY_INSTALL=false
if [[ -f "${PROJECT_DIR}/emby-in-one" || -f "/etc/systemd/system/${SERVICE_NAME}.service" ]]; then
  _HAD_BINARY_INSTALL=true
fi

# 本次运行的唯一标识：备份、暂存、变更清单都以它命名，绝不依赖上一代留下的
# 固定名 .bak 文件判断“当前安装前的状态”。
RUN_ID="$(date -u +%Y%m%dT%H%M%SZ).$$"
STAGING_DIR=""
BACKUP_DIR="${PROJECT_DIR}/.eio-install-backup-${RUN_ID}"
CHANGED_MANIFEST="${BACKUP_DIR}/changed.list"
# 本次是否真正改动过磁盘（只有进入安装阶段才可能为真）。
_ROLLBACK_NEEDED=false
_INSTALL_STARTED=false
_ATOMIC_TMP=""
_UNIT_INSTALLED=false
_NEW_ENABLE_LINK=""
_UNIT_BACKED_UP=false
_SERVICE_WAS_RUNNING=false
# 两个事实必须分开记录：_SERVICE_START_ATTEMPTED=本轮已经执行过启动（无论之后
# 是否健康），_SERVICE_HEALTHY=启动观察已通过。只记录"启动过"也用来在回滚前
# 停掉候选；只记录"健康"才允许在失败后按原状态重启旧服务。
_SERVICE_START_ATTEMPTED=false
_SERVICE_HEALTHY=false
_SERVICE_PID=""
_MIGRATED_FROM_ROOT=false
_USER_CREATED=false
_GROUP_CREATED=false
_FRESH_DIR_CREATED=false
_FRESH_SUBDIRS=()
_FRESH_BACKUP=false
TMP_FILE=""
# 本轮数据快照覆盖的真实路径（相对 PROJECT_DIR）；由 detect_snapshot_paths 计算。
_SNAPSHOT_PATHS=()
_SNAPSHOT_ABSENT_PATHS=()
_DATA_DIR_RAW=""
_DATA_DIR_REAL=""
_CONFIG_PATH=""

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
  _ATOMIC_TMP="$tmp"
  cp -f "${src}" "${tmp}" || { rm -f "${tmp}"; return 1; }
  chmod "${mode}" "${tmp}" || { rm -f "${tmp}"; return 1; }
  mv -f "${tmp}" "${dest}" || { rm -f "${tmp}"; return 1; }
  _ATOMIC_TMP=""
  return 0
}

# ── 数据快照路径解析 ──
# config.yaml 的顶层 dataDir 决定服务真实写入目录（相对路径按 systemd
# WorkingDirectory，也就是 PROJECT_DIR 解析）。本轮事务只能回滚项目目录内的
# 路径，所以目录外的自定义数据目录必须在停服/写入之前显式拒绝，而不是照常
# 备份项目内的 data/ 却漏掉真正的数据。
#
# 成功时写入 _DATA_DIR_RAW/_DATA_DIR_REAL/_SNAPSHOT_PATHS（相对 PROJECT_DIR），
# 返回非零表示真实数据目录不是 PROJECT_DIR 的子目录，无法安全纳入快照。
detect_snapshot_paths() {
  local cfg rel path lexical
  _SNAPSHOT_PATHS=()
  _SNAPSHOT_ABSENT_PATHS=()
  _DATA_DIR_RAW=""
  _DATA_DIR_REAL=""
  _CONFIG_PATH=""
  # DetectConfigPath order. Only configuration under this installation can be restored.
  for cfg in /app/config/config.yaml "${PROJECT_DIR}/config/config.yaml" \
    "${PROJECT_DIR}/config.yaml" "${PROJECT_DIR}/../config/config.yaml" "${PROJECT_DIR}/../config.yaml"; do
    [[ -e "${cfg}" || -L "${cfg}" ]] || continue
    _CONFIG_PATH="${cfg}"
    case "${cfg}" in
      "${PROJECT_DIR}/config/config.yaml"|"${PROJECT_DIR}/config.yaml") ;;
      *) return 1 ;;
    esac
    [[ -f "${cfg}" && ! -L "${cfg}" ]] || return 1
    # Match top-level indentation, last assignment, and the Go scalar quoting rules.
    # Refuse character ranges where shell and Go whitespace rules differ.
    _DATA_DIR_RAW=$(LC_ALL=C awk '
      function trim(s) { sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$/, "", s); return s }
      BEGIN { single = sprintf("%c", 39); double = sprintf("%c", 34) }
      /^ / { next }
      {
        line = $0; quote = ""
        for (i = 1; i <= length(line); i++) {
          char = substr(line, i, 1)
          if (char == quote) quote = ""
          else if (quote == "" && (char == single || char == double)) quote = char
          else if (quote == "" && char == "#") { line = substr(line, 1, i-1); break }
        }
        colon = index(line, ":")
        key = trim(colon ? substr(line, 1, colon-1) : line)
        if (key ~ /[^ -~]/) { invalid = 1; exit }
        if (key != "dataDir") next
        value = trim(colon ? substr(line, colon+1) : "")
        if (value ~ /[^ -~]/) { invalid = 1; exit }
        if (value == "null") value = ""
        first = substr(value, 1, 1)
        if (length(value) >= 2 && (first == single || first == double) && first == substr(value, length(value), 1)) {
          value = substr(value, 2, length(value)-2)
          if (first == single) gsub(single single, single, value)
        }
      }
      END { if (invalid) exit 1; print value }
    ' "${cfg}") || return 1
    break
  done
  [[ ! -L "${PROJECT_DIR}/config" && ! -L "${PROJECT_DIR}/data" ]] || return 1
  if [[ -z "${_DATA_DIR_RAW}" ]]; then
    if [[ -e /app/data ]]; then _DATA_DIR_REAL=/app/data; return 1; fi
    path="${PROJECT_DIR}/data"
  elif [[ "${_DATA_DIR_RAW}" == /* ]]; then
    path="${_DATA_DIR_RAW}"
  else
    path="${PROJECT_DIR}/${_DATA_DIR_RAW}"
  fi
  _DATA_DIR_REAL=$(readlink -m -- "${path}") || return 1
  [[ -n "${PROJECT_REAL:-}" ]] || PROJECT_REAL="${PROJECT_DIR}"
  [[ "${_DATA_DIR_REAL}" == "${PROJECT_REAL}/"* ]] || return 1
  # Tar preserves symlinks and would not capture the contents of an indirect path.
  if [[ "${path}" == "${PROJECT_DIR}/"* ]]; then
    lexical="${PROJECT_REAL}/${path#"${PROJECT_DIR}/"}"
  else
    lexical="${path}"
  fi
  [[ "${_DATA_DIR_REAL}" == "$(readlink -ms -- "${lexical}")" ]] || return 1
  for path in config data; do
    if [[ -e "${PROJECT_DIR}/${path}" ]]; then
      _SNAPSHOT_PATHS+=("${path}")
    else
      _SNAPSHOT_ABSENT_PATHS+=("${path}")
    fi
  done
  if [[ "${_CONFIG_PATH}" == "${PROJECT_DIR}/config.yaml" ]]; then _SNAPSHOT_PATHS+=(config.yaml); fi
  rel="${_DATA_DIR_REAL#"${PROJECT_REAL}/"}"
  case "${rel}" in
    data|config|data/*|config/*) ;;
    *)
      if [[ -e "${PROJECT_DIR}/${rel}" ]]; then
        _SNAPSHOT_PATHS+=("${rel}")
      else
        _SNAPSHOT_ABSENT_PATHS+=("${rel}")
      fi
      ;;
  esac
  for path in ${_SNAPSHOT_PATHS[@]+"${_SNAPSHOT_PATHS[@]}"}; do
    local indirect
    indirect=$(find "${PROJECT_DIR}/${path}" -type l -print -quit) || return 1
    [[ -z "${indirect}" ]] || return 1
  done
  return 0
}

# 验证数据快照归档：必须可读，且本轮记录的每个快照路径都在归档里。
# 只看 tar 退出码不够：归档可能是空/截断的，恢复时会把"没恢复数据"当成功。
snapshot_archive_valid() {
  local archive="$1" listing path
  [[ -f "${archive}" ]] || return 1
  listing=$(tar -tf "${archive}" 2>/dev/null) || return 1
  [[ -n "${listing}" ]] || return 1
  for path in ${_SNAPSHOT_PATHS[@]+"${_SNAPSHOT_PATHS[@]}"}; do
    # 读完整份清单，避免 grep 提前退出时上游 SIGPIPE 被 pipefail 误判为归档损坏。
    printf '%s\n' "${listing}" | sed 's:/$::' | grep -xF -- "${path}" >/dev/null || return 1
  done
  return 0
}

# 从本轮 config/data 快照恢复。先解包到项目内暂存目录并逐项核对，确认解包结果
# 完整后才把当前现场搬进备份目录、把快照换入。任何一步失败都保留备份现场并返回
# 非零，绝不在解包失败后把实时目录当成已恢复。
restore_data_snapshot() {
  local archive="${BACKUP_DIR}/config-data.tar" stage failed path moved_name ok=true
  [[ -f "${archive}" ]] || return 0
  if (( ${#_SNAPSHOT_PATHS[@]} == 0 )); then
    echo -e "${RED}[错误]${NC} 备份没有记录 config/data 路径，无法恢复" >&2
    return 1
  fi
  if ! snapshot_archive_valid "${archive}"; then
    echo -e "${RED}[错误]${NC} 备份归档不可读或不完整，未覆盖当前 config/data" >&2
    return 1
  fi
  stage=$(mktemp -d "${PROJECT_DIR}/.eio-restore.XXXXXX" 2>/dev/null) || {
    echo -e "${RED}[错误]${NC} 无法创建恢复暂存目录，未覆盖当前 config/data" >&2
    return 1
  }
  if ! tar -xpf "${archive}" -C "${stage}" 2>/dev/null; then
    rm -rf "${stage}" 2>/dev/null || true
    echo -e "${RED}[错误]${NC} 备份归档解包失败，未覆盖当前 config/data" >&2
    return 1
  fi
  for path in ${_SNAPSHOT_PATHS[@]+"${_SNAPSHOT_PATHS[@]}"}; do
    if [[ ! -e "${stage}/${path}" ]]; then
      rm -rf "${stage}" 2>/dev/null || true
      echo -e "${RED}[错误]${NC} 解包结果缺少 ${path}，未覆盖当前 config/data" >&2
      return 1
    fi
  done
  failed="${BACKUP_DIR}/failed"
  mkdir -p "${failed}" 2>/dev/null || {
    rm -rf "${stage}" 2>/dev/null || true
    echo -e "${RED}[错误]${NC} 无法创建失败现场目录，未覆盖当前 config/data" >&2
    return 1
  }
  for path in ${_SNAPSHOT_PATHS[@]+"${_SNAPSHOT_PATHS[@]}"} ${_SNAPSHOT_ABSENT_PATHS[@]+"${_SNAPSHOT_ABSENT_PATHS[@]}"}; do
    moved_name="${path}"
    if [[ -e "${PROJECT_DIR}/${path}" || -L "${PROJECT_DIR}/${path}" ]]; then
      mkdir -p "$(dirname "${failed}/${moved_name}")" && \
        mv "${PROJECT_DIR}/${path}" "${failed}/${moved_name}" 2>/dev/null || { ok=false; break; }
    fi
  done
  if [[ "${ok}" == true ]]; then
    for path in ${_SNAPSHOT_PATHS[@]+"${_SNAPSHOT_PATHS[@]}"}; do
      mkdir -p "$(dirname "${PROJECT_DIR}/${path}")" 2>/dev/null || { ok=false; break; }
      mv "${stage}/${path}" "${PROJECT_DIR}/${path}" 2>/dev/null || { ok=false; break; }
    done
  fi
  if [[ "${ok}" != true ]]; then
    # 尽力把已移走的现场放回；剩下的失败现场保留在备份目录里供人工排查。
    for path in ${_SNAPSHOT_PATHS[@]+"${_SNAPSHOT_PATHS[@]}"} ${_SNAPSHOT_ABSENT_PATHS[@]+"${_SNAPSHOT_ABSENT_PATHS[@]}"}; do
      moved_name="${path}"
      if [[ ( -e "${failed}/${moved_name}" || -L "${failed}/${moved_name}" ) && ! -e "${PROJECT_DIR}/${path}" ]]; then
        mv "${failed}/${moved_name}" "${PROJECT_DIR}/${path}" 2>/dev/null || true
      fi
    done
    rm -rf "${stage}" 2>/dev/null || true
    echo -e "${RED}[错误]${NC} 恢复 config/data 失败，失败现场保留在 ${failed}" >&2
    return 1
  fi
  rm -rf "${stage}" 2>/dev/null || true
  return 0
}

# 按清单恢复本次改动的路径：有备份的拷回，原本不存在的删除。
# 任何一项恢复失败都返回非零；调用方据此保留失败现场，不得打印"已恢复"。
restore_round() {
  local kind path backup failed=0
  if [[ -f "${CHANGED_MANIFEST}" ]]; then
    while IFS='|' read -r kind path backup; do
      [[ -n "${path}" ]] || continue
      if [[ "${_FRESH_BACKUP:-false}" == true ]]; then
        backup="$BACKUP_DIR/files/${backup##*/}"
        if [[ "$kind" == project ]]; then
          [[ "$path" == "$PROJECT_DIR/"* ]] || return 1
          path="/proc/$$/fd/$_FRESH_FD/${path#"$PROJECT_DIR/"}"
        fi
      fi
      case "${kind}" in
        project|system)
          if [[ -e "${backup}" ]]; then
            mkdir -p "$(dirname "${path}")" 2>/dev/null \
              && cp -a "${backup}" "${path}" 2>/dev/null \
              || { echo -e "${RED}[错误]${NC} 恢复 ${path} 失败" >&2; failed=1; }
          else
            rm -f "${path}" 2>/dev/null \
              || { echo -e "${RED}[错误]${NC} 移除 ${path} 失败" >&2; failed=1; }
          fi
          ;;
      esac
    done < "${CHANGED_MANIFEST}"
  fi
  if [[ -f "${BACKUP_DIR}/config-data.tar" ]]; then
    restore_data_snapshot || failed=1
  fi
  (( failed == 0 ))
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

# stop_started_instance [STOP_SECONDS]
#
# 停止本轮启动的候选实例，并确认它（包括 systemd 自动重启、仍在
# activating/deactivating 的服务）确实已经停下。候选是通过 systemctl start 拉起
# 的，健康检查失败后 unit 很可能处在 Restart=on-failure 的自动重启循环里，
# 仅凭 `_SERVICE_HEALTHY=false` 就跳过停止会让候选继续写 config/data。
# 只有确认停止（或强杀后确认停止）才返回 0；否则返回 1，由调用方保留失败现场。
stop_started_instance() {
  local limit="${1:-15}" waited=0 state pid=""
  if command -v systemctl &>/dev/null; then
    systemctl stop "${SERVICE_NAME}" 2>/dev/null || true
    while (( waited < limit )); do
      if state=$(systemctl show -p ActiveState --value "${SERVICE_NAME}" 2>/dev/null); then
        case "${state}" in inactive|failed) break ;; esac
      fi
      sleep 1
      waited=$((waited + 1))
    done
    if (( waited >= limit )); then
      warn "候选服务在 ${limit}s 内没有停止（ActiveState=${state:-unknown}），尝试强制结束进程"
      systemctl kill -s KILL "${SERVICE_NAME}" 2>/dev/null || true
      systemctl stop "${SERVICE_NAME}" 2>/dev/null || true
      waited=0
      while (( waited < 5 )); do
        if state=$(systemctl show -p ActiveState --value "${SERVICE_NAME}" 2>/dev/null); then
          case "${state}" in inactive|failed) break ;; esac
        fi
        sleep 1
        waited=$((waited + 1))
      done
      (( waited < 5 )) || return 1
    fi
    verify_no_binary_writer
    return $?
  fi
  pid="${_SERVICE_PID:-}"
  if [[ -n "${pid}" ]] && kill -0 "${pid}" 2>/dev/null; then
    kill -TERM "${pid}" 2>/dev/null || true
    while (( waited < limit )) && kill -0 "${pid}" 2>/dev/null; do
      sleep 1
      waited=$((waited + 1))
    done
    if kill -0 "${pid}" 2>/dev/null; then
      warn "候选进程 ${pid} 在 ${limit}s 内没有退出，发送 SIGKILL"
      kill -KILL "${pid}" 2>/dev/null || true
      sleep 1
      if kill -0 "${pid}" 2>/dev/null; then return 1; fi
    fi
  fi
  verify_no_binary_writer
}

verify_no_binary_writer() {
  local rc
  if pgrep -x emby-in-one >/dev/null 2>&1; then
    warn "检测到仍有 emby-in-one 进程，无法确认数据目录已停止写入"
    return 1
  else
    rc=$?
    [[ "$rc" -eq 1 ]]
  fi
}

fresh_target_ok() {
  [[ -d "$PROJECT_DIR" && ! -L "$PROJECT_DIR" && "$PROJECT_DIR" -ef "/proc/$$/fd/$_FRESH_FD" ]] || return 1
  local path
  for path in "$BACKUP_DIR" "$PROJECT_DIR"/{config,data,log,public}; do
    [[ ! -L "$path" ]] || return 1
  done
}

# mkdir 成功到记账完成之间只记录信号，避免回滚遗漏本轮目录。
fresh_mkdir() {
  local path="$1" pending=0
  trap 'pending=129' HUP
  trap 'pending=130' INT
  trap 'pending=143' TERM
  trap 'pending=141' PIPE
  mkdir -m 700 -- "$path" || error "无法创建目录 $path"
  case "$path" in
    "$PROJECT_DIR")
      exec {_FRESH_FD}< "$PROJECT_DIR" || error "无法打开安装目录"
      _FRESH_DIR_CREATED=true ;;
    "$BACKUP_DIR") _FRESH_BACKUP=true ;;
    *) _FRESH_SUBDIRS+=("$path") ;;
  esac
  install_signal_traps
  if (( pending )); then exit "$pending"; fi
}

cleanup() {
  local exit_code=$?
  trap '' HUP INT TERM PIPE
  trap - EXIT
  # 断开的终端和管道可能使任何诊断输出失败。恢复步骤单独检查结果，
  # 不让日志写入失败触发 errexit，也不让清理命令覆盖进入 trap 时的状态。
  set +e
  local target_ok=true pinned="" dir evidence="$BACKUP_DIR"
  # 目录检查后仍可能发生重命名，回滚写入始终锚定已打开的目录。
  if [[ "${_FRESH_BACKUP:-false}" == true ]]; then
    pinned="/proc/$$/fd/$_FRESH_FD"
    local BACKUP_DIR="$pinned/${BACKUP_DIR##*/}"
    local CHANGED_MANIFEST="$BACKUP_DIR/changed.list"
    if [[ "${_ATOMIC_TMP:-}" == "$PROJECT_DIR/"* ]]; then
      _ATOMIC_TMP="$pinned/${_ATOMIC_TMP#"$PROJECT_DIR/"}"
    fi
  fi
  if [[ "${_FRESH_BACKUP:-false}" == true || "${_FRESH_DIR_CREATED:-false}" == true ]]; then
    fresh_target_ok || target_ok=false
  fi
  if [[ "$target_ok" == true && -n "${_ATOMIC_TMP:-}" ]]; then
    rm -f -- "$_ATOMIC_TMP" 2>/dev/null
  fi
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
  if [[ "$_ROLLBACK_NEEDED" != true || $exit_code -eq 0 ]]; then
    exit "$exit_code"
  fi
  if [[ "${_FRESH_DIR_CREATED:-false}" == true && "$_FRESH_BACKUP" != true ]]; then
    if [[ "$target_ok" == true ]]; then rmdir -- "$PROJECT_DIR" || warn "安装目录已非空，保留现场"; fi
    exit "$exit_code"
  fi
  if [[ "${_FRESH_BACKUP:-false}" != true && $exit_code -ge 128 && "$_INSTALL_STARTED" != true && "$_SERVICE_WAS_RUNNING" != true ]]; then
    exit "$exit_code"
  fi
  warn "安装失败，正在回滚..."
  local rollback_ok="$target_ok" stop_ok=true
  if [[ "$_INSTALL_STARTED" == true ]]; then
    # 只要本轮尝试过启动，就必须在恢复文件与数据之前确认候选确实停下。
    # _SERVICE_HEALTHY 只说明启动观察是否通过，不能用来决定要不要停。
    if [[ "$_SERVICE_START_ATTEMPTED" == true ]]; then
      info "正在确认候选服务已停止..."
      if ! stop_started_instance; then
        stop_ok=false
        rollback_ok=false
      fi
    fi
    if [[ "${_FRESH_BACKUP:-false}" == true ]]; then fresh_target_ok || rollback_ok=false; fi
    if [[ "$rollback_ok" == true ]]; then
      if restore_round; then
        if [[ -f "${BACKUP_DIR}/config-data.tar" ]]; then
          info "已恢复本次安装前的文件与 config/data 快照"
        else
          info "已恢复本次安装前的文件"
        fi
      else
        rollback_ok=false
      fi
    fi
    if [[ "$rollback_ok" == true ]]; then
      # 只撤销本轮 enable 新建的链接，保留原有启用状态和其他依赖。
      if [[ -n "${_NEW_ENABLE_LINK:-}" && -L "$_NEW_ENABLE_LINK" ]]; then
        if [[ "$_NEW_ENABLE_LINK" -ef "/etc/systemd/system/${SERVICE_NAME}.service" ]]; then
          rm -f -- "$_NEW_ENABLE_LINK" || rollback_ok=false
        else
          rollback_ok=false
        fi
      fi
      # 还原/清理 systemd unit。必须放在"重新启动服务"之前:
      # 旧部署的 unit 是 User=root，先恢复它再启动才不会再撞上非 root 的目录属主。
      if [[ "$_UNIT_BACKED_UP" == true && -f "${BACKUP_DIR}/unit.service" ]]; then
        if cp -a "${BACKUP_DIR}/unit.service" "/etc/systemd/system/${SERVICE_NAME}.service" 2>/dev/null; then
          if systemctl daemon-reload >/dev/null 2>&1; then
            info "已还原原有 systemd 服务文件"
          else
            rollback_ok=false
          fi
        else
          rollback_ok=false
        fi
      elif [[ "$_UNIT_INSTALLED" == true ]]; then
        if rm -f "/etc/systemd/system/${SERVICE_NAME}.service" 2>/dev/null; then
          systemctl daemon-reload >/dev/null 2>&1 || rollback_ok=false
          info "已移除本次生成的 systemd 服务文件"
        else
          rollback_ok=false
        fi
      fi
    fi
  fi
  # 先恢复服务文件，再清理本轮创建的子目录和备份。
  if [[ "$rollback_ok" == true && "${_FRESH_BACKUP:-false}" == true ]]; then
    if ! fresh_target_ok; then
      rollback_ok=false
    elif [[ -n "$_EMPTY_OWNER" ]]; then
      chown -- "$_EMPTY_OWNER" "$pinned" || rollback_ok=false
      chmod -- "$_EMPTY_MODE" "$pinned" || rollback_ok=false
      fresh_target_ok || rollback_ok=false
    fi
    if [[ "$rollback_ok" == true && -n "${_FRESH_SUBDIRS[0]:-}" ]]; then
      for dir in "${_FRESH_SUBDIRS[@]}"; do
        rm -rf -- "$pinned/${dir##*/}" || rollback_ok=false
      done
    fi
    if [[ "$rollback_ok" == true ]]; then
      rm -rf -- "$BACKUP_DIR" || rollback_ok=false
      if [[ "$_FRESH_DIR_CREATED" == true ]]; then
        fresh_target_ok && rmdir -- "$PROJECT_DIR" || rollback_ok=false
      fi
    fi
  fi
  if [[ "$rollback_ok" != true ]]; then
    # 回滚不完整时保留失败现场：不删备份、不删用户/组、不重启旧服务、也不
    # 打印"已恢复/已回滚"，避免用户以为当前状态与安装前一致。
    if [[ "$stop_ok" != true ]]; then
      echo -e "${RED}[错误]${NC} 无法确认候选服务已停止；为避免覆盖正在写入的 config/data，未执行自动恢复。" >&2
    else
      echo -e "${RED}[错误]${NC} 恢复安装前文件/config-data 快照失败；已停止继续覆盖，失败现场保留。" >&2
    fi
    echo -e "  失败现场保留在: ${evidence}" >&2
    echo -e "  请先确认服务已停止: systemctl stop ${SERVICE_NAME}" >&2
    echo -e "  再从上述目录人工恢复；不要直接启动服务，以免与残留写入者并发。" >&2
    exit "$exit_code"
  fi
  if [[ "$IS_UPGRADE" == true ]]; then
    warn "原有 config/ data/ log/ 目录已保留；失败现场保留在 ${BACKUP_DIR}"
  fi
  if [[ "$IS_UPGRADE" == true && "$_SERVICE_WAS_RUNNING" == true ]] && command -v systemctl &>/dev/null; then
    # 升级过程中服务已被停止，回滚后必须重新拉起，否则用户侧一直停机。
    # 这也覆盖“停在备份阶段、尚未替换文件”的失败路径。
    if systemctl start "${SERVICE_NAME}" >/dev/null 2>&1 && service_stays_active "${SERVICE_NAME}"; then
      info "已重新启动服务"
    else
      warn "旧版本服务未能恢复健康；备份和失败现场保留在 ${BACKUP_DIR}"
      exit "$exit_code"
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
  exit "$exit_code"
}

install_signal_traps() {
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 141' PIPE
}
trap cleanup EXIT
install_signal_traps

# ── 开始安装 ──
echo ""
echo -e "${BOLD}${CYAN}╔════════════════════════════════════════════════════╗${NC}"
echo -e "${BOLD}${CYAN}║        Emby In One (Release) 安装程序  ${VERSION_TAG}    ║${NC}"
echo -e "${BOLD}${CYAN}╚════════════════════════════════════════════════════╝${NC}"
echo ""

# ── 自定义数据目录安全检查（任何停服/备份/写入之前） ──
# 快照只能覆盖 PROJECT_DIR 内的路径。真实 dataDir 落在项目目录之外时，升级失败
# 无法把它恢复，所以必须在改动之前显式拒绝并说明，而不是照常"备份成功"。
if [[ "$IS_UPGRADE" == true ]]; then
  if ! detect_snapshot_paths; then
    error "无法对生效配置或数据目录制作可恢复的快照（config: ${_CONFIG_PATH:-未知}，dataDir: ${_DATA_DIR_REAL:-未知}），已在改动前中止（未停服、未写入）。\n  自动升级仅支持安装目录内可直接归档的配置和数据。"
  fi
fi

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
  if command -v systemctl &>/dev/null; then
    _UNIT_STATE=$(systemctl show -p ActiveState --value "${SERVICE_NAME}" 2>/dev/null) \
      || error "无法查询 ${SERVICE_NAME} 的运行状态，已中止安装（未停服、未写入）。"
    _UNIT_LAYOUT=$(systemctl show -p LoadState -p WorkingDirectory -p RootDirectory -p RootImage "${SERVICE_NAME}" 2>/dev/null) \
      || error "无法核实 ${SERVICE_NAME} 的工作目录，已中止安装（未停服、未写入）。"
    _UNIT_LOAD_STATE=""
    _UNIT_WORKDIR=""
    while IFS='=' read -r _property _value; do
      case "${_property}" in
        LoadState) _UNIT_LOAD_STATE="${_value}" ;;
        WorkingDirectory) _UNIT_WORKDIR="${_value}" ;;
        RootDirectory) [[ -z "${_value}" || "${_value}" == / ]] || error "服务使用独立根目录，已中止安装。" ;;
        RootImage) [[ -z "${_value}" ]] || error "服务使用独立根镜像，已中止安装。" ;;
      esac
    done <<< "${_UNIT_LAYOUT}"
    if [[ "${_UNIT_LOAD_STATE}" == loaded ]]; then
      if [[ -z "${_UNIT_WORKDIR}" || "$(readlink -f -- "${_UNIT_WORKDIR}")" != "${PROJECT_REAL}" ]]; then
        error "无法核实服务使用本安装目录作为工作目录，已中止安装（未停服、未写入）。"
      fi
      # systemd 也可能从其他搜索路径加载已有的服务单元。
      _HAD_BINARY_INSTALL=true
    elif [[ "${_UNIT_LOAD_STATE}" != not-found || "${_UNIT_STATE}" != inactive ]]; then
      error "无法核实服务配置，已中止安装（未停服、未写入）。"
    fi
    case "${_UNIT_STATE}" in
      active|activating|reloading)
        info "正在停止服务..."
        _SERVICE_WAS_RUNNING=true
        systemctl stop "${SERVICE_NAME}" || error "无法停止服务 ${SERVICE_NAME}，已中止安装（未改动任何文件）。"
        _UNIT_STATE=$(systemctl show -p ActiveState --value "${SERVICE_NAME}" 2>/dev/null) \
          || error "停服后无法确认服务状态，已中止安装（未改动任何文件）。"
        ;;
    esac
    case "${_UNIT_STATE}" in
      inactive|failed) ;;
      *) error "无法确认 ${SERVICE_NAME} 已停止，已中止安装（未改动任何文件）。" ;;
    esac
  fi
  verify_no_binary_writer || error "无法确认安装目录没有写入者，已中止安装（未改动任何文件）。"
fi

# ── 创建事务备份
if [[ "$IS_UPGRADE" == true ]]; then
  mkdir -p "${BACKUP_DIR}" || error "无法创建备份目录 ${BACKUP_DIR}"
else
  if [[ "$_DIR_PREEXISTED" != true ]]; then
    mkdir -p -- "${PROJECT_DIR%/*}" || error "无法创建安装目录的上级目录"
    fresh_mkdir "$PROJECT_DIR"
  fi
  fresh_target_ok || error "安装目录已被替换或包含符号链接"
  _FIRST_ENTRY=$(find "$PROJECT_DIR" -mindepth 1 -maxdepth 1 -print -quit) || error "无法检查安装目录"
  [[ -z "$_FIRST_ENTRY" ]] || error "安装目录已非空"
  fresh_mkdir "$BACKUP_DIR"
fi
chmod 700 "${BACKUP_DIR}"
: > "${CHANGED_MANIFEST}" || error "无法写入备份清单"

# ── 备份已有数据和文件 ──
if [[ "$IS_UPGRADE" == true ]]; then
  # 停服后再解析一次真实数据路径并打包，保证 SQLite 主库与 WAL/SHM 处于同一时刻。
  # 自定义 dataDir 只允许落在项目目录内；项目目录外的布局在进入本阶段之前已拒绝。
  if ! detect_snapshot_paths; then
    error "自定义 dataDir 无法纳入安全快照: ${_DATA_DIR_REAL}，已中止安装（未替换任何文件）。"
  fi
  if (( ${#_SNAPSHOT_PATHS[@]} == 0 )); then
    error "没有找到可快照的 config/ 数据目录，已中止安装（未替换任何文件）。"
  fi
  # 备份空间预检：本轮快照路径需要与现有体积同量级（含 20% 余量）。
  _SNAPSHOT_BYTES=0
  for _SNAP_PATH in ${_SNAPSHOT_PATHS[@]+"${_SNAPSHOT_PATHS[@]}"}; do
    _PATH_BYTES=$(du -sb "${PROJECT_DIR}/${_SNAP_PATH}" 2>/dev/null | awk '{print $1}' || true)
    _SNAPSHOT_BYTES=$(( _SNAPSHOT_BYTES + ${_PATH_BYTES:-0} ))
  done
  unset _SNAP_PATH _PATH_BYTES
  _AVAIL_BYTES=$(df -B1 --output=avail "${PROJECT_DIR}" 2>/dev/null | tail -1 | tr -d ' ' || true)
  if [[ -n "${_AVAIL_BYTES}" ]] && (( _SNAPSHOT_BYTES > 0 )) && (( _AVAIL_BYTES < _SNAPSHOT_BYTES + _SNAPSHOT_BYTES / 5 + 64 * 1024 * 1024 )); then
    error "可用磁盘空间不足，无法安全备份 config/data（需要约 $((_SNAPSHOT_BYTES / 1024 / 1024)) MiB 余量），已中止安装。"
  fi
  tar -cpf "${BACKUP_DIR}/config-data.tar" -C "${PROJECT_DIR}" -- "${_SNAPSHOT_PATHS[@]}" 2>/dev/null \
    || error "备份 ${PROJECT_DIR} 的 ${_SNAPSHOT_PATHS[*]} 失败，已中止安装（未替换任何文件）。"
  # 分阶段验证：归档必须可读，而且本轮记录的每个真实数据路径都确实在归档里。
  _SNAPSHOT_LISTING=$(tar -tf "${BACKUP_DIR}/config-data.tar" 2>/dev/null) \
    || error "备份归档不可读，已中止安装（未替换任何文件）。"
  if [[ -z "${_SNAPSHOT_LISTING}" ]]; then
    error "备份归档为空，已中止安装（未替换任何文件）。"
  fi
  for _SNAP_PATH in ${_SNAPSHOT_PATHS[@]+"${_SNAPSHOT_PATHS[@]}"}; do
    if ! printf '%s\n' "${_SNAPSHOT_LISTING}" | sed 's:/$::' | grep -xF -- "${_SNAP_PATH}" >/dev/null; then
      error "备份归档缺少 ${_SNAP_PATH}，已中止安装（未替换任何文件）。"
    fi
  done
  unset _SNAPSHOT_LISTING _SNAP_PATH
  info "已备份本次安装前的 config/data 快照（路径: ${_SNAPSHOT_PATHS[*]}）"
fi

# 记录并备份本轮要替换的路径；备份不完整就不进入替换阶段。
backup_path project "${PROJECT_DIR}/emby-in-one" || error "备份旧二进制失败，已中止安装"
backup_path project "${PROJECT_DIR}/public/admin.html" || error "备份旧面板 admin.html 失败，已中止安装"
backup_path project "${PROJECT_DIR}/public/admin.js" || error "备份旧面板 admin.js 失败，已中止安装"
backup_path project "${PROJECT_DIR}/emby-in-one-cli.sh" || error "备份旧 CLI 脚本失败，已中止安装"
backup_path project "${PROJECT_DIR}/release-install.sh" || error "备份旧安装脚本失败，已中止安装"
if [[ -f "/etc/systemd/system/${SERVICE_NAME}.service" ]]; then
  cp -a "/etc/systemd/system/${SERVICE_NAME}.service" "${BACKUP_DIR}/unit.service" \
    || error "备份现有 systemd 服务文件失败，已中止安装（未替换任何文件）。"
  _UNIT_BACKED_UP=true
fi
backup_path system "/usr/local/bin/emby-in-one" || error "备份旧 /usr/local/bin/emby-in-one 失败，已中止安装"

# ── 安装阶段 ──
_INSTALL_STARTED=true
if [[ "$IS_UPGRADE" == true ]]; then
  mkdir -p "${PROJECT_DIR}"/{config,data,log,public}
else
  for _dir in "${PROJECT_DIR}"/{config,data,log,public}; do
    fresh_mkdir "$_dir"
  done
fi

install_atomic "${TMP_FILE}" "${PROJECT_DIR}/emby-in-one" 0755 || error "替换二进制失败，将回滚"
rm -f "${TMP_FILE}"; TMP_FILE=""
info "二进制文件已成功安装到 ${PROJECT_DIR}/emby-in-one"

# 安装后核对真实版本；Release 二进制必须自报与文件名一致的版本。
_ACTUAL_VERSION=$("${PROJECT_DIR}/emby-in-one" --version 2>/dev/null | head -1 | tr -d '\r' || true)
_EXPECTED_VERSION="${FILE_VERSION#[Vv]}"
_ACTUAL_VERSION_STRIPPED="${_ACTUAL_VERSION#[Vv]}"
if [[ -n "${_ACTUAL_VERSION}" && "${_ACTUAL_VERSION}" != "dev" && "${_ACTUAL_VERSION_STRIPPED}" != "${_EXPECTED_VERSION}" ]]; then
  error "安装后的二进制自报版本 ${_ACTUAL_VERSION} 与目标 ${_EXPECTED_VERSION} 不一致，将回滚"
fi

# ── 生成默认配置（仅首次安装） ──
if [[ -z "${_CONFIG_PATH}" && ! -f "${PROJECT_DIR}/config/config.yaml" ]]; then
  ADMIN_PASS=$(head -c 24 /dev/urandom | base64 | tr -d '/+=' | head -c 16)
  if [[ ${#ADMIN_PASS} -lt 12 ]]; then
    error "生成初始管理员密码失败，将回滚"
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
  install_atomic "${STAGING_DIR}/admin.html" "${PROJECT_DIR}/public/admin.html" 0644 || error "安装 admin.html 失败，将回滚"
else
  rm -f "${PROJECT_DIR}/public/admin.html"
fi
if [[ "$STAGED_ADMIN_JS" == true ]]; then
  install_atomic "${STAGING_DIR}/admin.js" "${PROJECT_DIR}/public/admin.js" 0644 || error "安装 admin.js 失败，将回滚"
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
    || error "安装 emby-in-one-cli.sh 失败，将回滚"
  install_cli_script || error "安装 /usr/local/bin/emby-in-one 失败，将回滚"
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
# 同名组原本就存在时不写备注：userdel 会连带删除同名主组，卸载不能碰它。
USERADD_ARGS=(-r)
if ! getent group "${SERVICE_USER}" &>/dev/null; then
  USERADD_ARGS+=(-c "${SERVICE_USER_MARK}")
fi
if ! getent group "${SERVICE_USER}" &>/dev/null && command -v groupadd &>/dev/null; then
  if groupadd -r "${SERVICE_USER}" 2>/dev/null; then
    _GROUP_CREATED=true
  fi
fi
if ! id -u "${SERVICE_USER}" &>/dev/null; then
  if command -v useradd &>/dev/null; then
    # 同名组已存在时必须显式 -g 指定，否则 useradd 会尝试再建同名组而失败
    # （"group eio exists - if you want to add this user to that group, use -g."）
    if getent group "${SERVICE_USER}" &>/dev/null; then
      USERADD_ARGS+=(-g "${SERVICE_USER}")
    fi
    if useradd "${USERADD_ARGS[@]}" -s /usr/sbin/nologin "${SERVICE_USER}" 2>/dev/null \
      || useradd "${USERADD_ARGS[@]}" -s /sbin/nologin "${SERVICE_USER}" 2>/dev/null; then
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
_OLD_OWNER=$(stat -c '%U' "${PROJECT_REAL}" 2>/dev/null || echo "")
if [[ "$IS_UPGRADE" == true && -n "$_OLD_OWNER" && "$_OLD_OWNER" != "${SERVICE_USER}" ]]; then
  _MIGRATED_FROM_ROOT=true
  info "检测到旧部署属主为 ${_OLD_OWNER}，正在迁移到 ${SERVICE_USER}"
fi
chown "${SERVICE_USER}:${SERVICE_USER}" "${PROJECT_DIR}" \
  || error "无法将 ${PROJECT_DIR} 属主改为 ${SERVICE_USER}"
find "${PROJECT_REAL}" -mindepth 1 -maxdepth 1 ! -name '.eio-install-backup-*' \
  -exec chown -R "${SERVICE_USER}:${SERVICE_USER}" {} + \
  || error "无法变更安装文件属主，将回滚"
# 运行期数据目录只给服务用户可写，其他本地用户不可读（库内含口令哈希与观看历史）。
chmod 700 "${PROJECT_DIR}/data" 2>/dev/null || true
chmod 700 "${BACKUP_DIR}" 2>/dev/null || true

# ── 创建 systemd 服务 ──
if command -v systemctl &>/dev/null; then
  _UNIT_INSTALLED=true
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
  systemctl daemon-reload
  _ENABLE_LINK="/etc/systemd/system/multi-user.target.wants/${SERVICE_NAME}.service"
  if [[ ! -e "$_ENABLE_LINK" && ! -L "$_ENABLE_LINK" ]]; then _NEW_ENABLE_LINK="$_ENABLE_LINK"; fi
  systemctl enable "${SERVICE_NAME}" >/dev/null 2>&1
  info "systemd 服务已配置并设为开机启动（运行用户: ${SERVICE_USER}）"
fi

# ── 启动服务 ──
# 全新安装和仅保留数据的重装都启动；已有部署沿用安装前的运行状态。
_SHOULD_START=false
if [[ "$_HAD_BINARY_INSTALL" != true || "$_SERVICE_WAS_RUNNING" == true ]]; then
  _SHOULD_START=true
fi

if command -v systemctl &>/dev/null; then
  if [[ "$_SHOULD_START" == true ]]; then
    # 先记录"本轮已尝试启动"，再执行 start：健康检查失败的候选可能仍在
    # 运行/自动重启，cleanup 必须据此先停掉它。
    _SERVICE_START_ATTEMPTED=true
    # start 自身失败不在这里退出：交给下面的有界轮询统一判定并打印诊断
    systemctl start "${SERVICE_NAME}" || true
    if service_stays_active "${SERVICE_NAME}"; then
      _SERVICE_HEALTHY=true
    fi
    if [[ "$_SERVICE_HEALTHY" != true ]]; then
      # 只打印 unit 状态与最近日志行；不读 config.yaml，避免把管理员口令带进日志
      warn "服务未能启动，最近状态:"
      systemctl status "${SERVICE_NAME}" --no-pager -l 2>&1 | tail -n 20 || true
      error "服务启动失败，将回滚到安装前的状态。\n  请手动检查: systemctl status ${SERVICE_NAME}"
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
    _SERVICE_START_ATTEMPTED=true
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
      error "服务启动失败，将回滚到安装前的状态 (PID: ${_SERVICE_PID})"
    fi
    _SERVICE_HEALTHY=true
    info "服务已在后台以 ${_SERVICE_OWNER} 身份启动 (PID: ${_SERVICE_PID})"
  else
    info "安装前服务处于停止状态，本次保持停止"
  fi
fi

# ── 收尾（升级） ──
# 新安装要等初始密码输出成功后再提交。
if [[ "$IS_UPGRADE" == true ]]; then
  _ROLLBACK_NEEDED=false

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
fi

# ── 安装完成 ──
echo ""
echo -e "${BOLD}${GREEN}╔════════════════════════════════════════════════════╗${NC}"
if [[ "$_SERVICE_HEALTHY" == true ]]; then
  echo -e "${BOLD}${GREEN}║                  安装与启动完成！                  ║${NC}"
else
  echo -e "${BOLD}${GREEN}║               安装完成（服务未启动）               ║${NC}"
fi
echo -e "${BOLD}${GREEN}╚════════════════════════════════════════════════════╝${NC}"
echo ""

PORT=${DEFAULT_PORT}
if [[ -f "${_CONFIG_PATH:-${PROJECT_DIR}/config/config.yaml}" ]]; then
  CONFIGURED_PORT=$(grep "^  port:" "${_CONFIG_PATH:-${PROJECT_DIR}/config/config.yaml}" 2>/dev/null | head -1 | sed 's/.*port:[[:space:]]*//' | tr -d "'\"" || true)
  if [[ -n "$CONFIGURED_PORT" ]]; then
    PORT=$CONFIGURED_PORT
  fi
fi

# 取本机出口地址（不查询第三方 ip.sb，避免把服务器 IP 泄露给外部服务）
PUBLIC_IP=$(ip route get 1.1.1.1 2>/dev/null | grep -oE 'src [0-9.]+' | awk '{print $2}' | head -1 || true)
if [[ -z "$PUBLIC_IP" ]]; then
  PUBLIC_IP=$(hostname -I 2>/dev/null | awk '{print $1}' || true)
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
if [[ "${_FRESH_BACKUP:-false}" == true ]]; then
  _ROLLBACK_NEEDED=false
  rm -rf -- "/proc/$$/fd/$_FRESH_FD/${BACKUP_DIR##*/}" 2>/dev/null || true
fi

echo ""
echo -e "  ${DIM}------------------- 日常用法备忘 -------------------${NC}"
echo -e "  ${DIM}1. 呼出管理菜单并重置密码: ${BOLD}emby-in-one${NC}"
echo -e "  ${DIM}2. 查看引擎实时运行情况:   journalctl -u ${SERVICE_NAME} -f${NC}"
echo -e "  ${DIM}3. 重启/启停聚合代理服务:  systemctl {start|stop|restart} ${SERVICE_NAME}${NC}"
echo ""
