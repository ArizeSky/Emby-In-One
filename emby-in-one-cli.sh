#!/usr/bin/env bash

# ╔══════════════════════════════════════╗
# ║   Emby In One 管理菜单 V1.4.4-rc6    ║
# ╚══════════════════════════════════════╝

PROJECT_DIR="${EIO_PROJECT_DIR:-/opt/emby-in-one}"
VERSION="1.4.4-rc6"
SERVICE_NAME="emby-in-one"
GITHUB_REPO="ArizeSky/Emby-In-One"

# ── 颜色 ──
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
BLUE='\033[0;34m'
MAGENTA='\033[0;35m'
BOLD='\033[1m'
DIM='\033[2m'
NC='\033[0m'

# ── 权限检查 ──
# binary 模式要操作 systemd 并读取 0600 的 config.yaml；docker 模式下
# docker 组成员能借 --reset-password 重置管理员密码（提权），因此一律要求 root。
if [[ "$EUID" -ne 0 ]]; then
  echo -e "${RED}[错误] 请使用 root 权限运行管理菜单 (sudo emby-in-one)${NC}"
  exit 1
fi

# ── 检测部署方式：binary（systemd）或 docker ──
detect_deploy_mode() {
  if [[ -f "${PROJECT_DIR}/.eio-deployment.json" ]]; then echo "docker"; return; fi
  # 注意: systemctl list-unit-files <unit> 在没有匹配项时同样返回 0，
  # 必须自己匹配输出，否则没有 systemd 服务的 Docker 部署会被误判为 binary。
  if [[ -x "${PROJECT_DIR}/emby-in-one" ]] \
    && systemctl list-unit-files --type=service 2>/dev/null | grep -q "^${SERVICE_NAME}\.service"; then
    echo "binary"
  else
    echo "docker"
  fi
}

DEPLOY_MODE=$(detect_deploy_mode)

# Docker lifecycle is centralized. Binary/systemd mode keeps this standalone CLI.
if [[ "$DEPLOY_MODE" == docker ]]; then
  CLI_DIR="$(cd "$(dirname "$0")" && pwd)"
  MANAGER="$PROJECT_DIR/eio-docker.sh"
  [[ -f "$MANAGER" ]] || MANAGER="$CLI_DIR/eio-docker.sh"
  if [[ ! -f "$MANAGER" ]]; then
    echo 'Docker manager not installed. Use a verified new deployment bundle; existing files are unchanged.' >&2
    exit 1
  fi
  exec bash "$MANAGER" --project-dir "$PROJECT_DIR" "${@:-menu}"
fi

# ── 检测 compose 命令 ──
compose_cmd() {
  if docker compose version &>/dev/null; then
    docker compose "$@"
  elif command -v docker-compose &>/dev/null; then
    docker-compose "$@"
  else
    echo -e "${RED}[错误] 未找到 Docker Compose${NC}"
    return 1
  fi
}

# ── JSON 安全转义（防注入）──
json_escape() {
  local s="$1"
  s="${s//\\/\\\\}"   # \ -> \\
  s="${s//\"/\\\"}"   # " -> \\"
  printf '%s' "$s"
}

# ── 读取配置（正确处理 YAML 引号）──
get_config_value() {
  local key="$1"
  local raw
  raw=$(grep "^  ${key}:" "${PROJECT_DIR}/config/config.yaml" 2>/dev/null | head -1 | sed "s/^  ${key}:[[:space:]]*//" )
  # 去除 YAML 单引号或双引号包裹
  raw="${raw#\'}" ; raw="${raw%\'}"
  raw="${raw#\"}" ; raw="${raw%\"}"
  # 去除行尾空白
  raw="${raw%"${raw##*[![:space:]]}"}"
  echo "$raw"
}

get_port() {
  get_config_value "port"
}

is_hashed_password() {
  [[ "$1" =~ ^[0-9a-fA-F]{32}:[0-9a-fA-F]{128}$ ]]
}

# 从 tokens.json 读取管理员 Token（无需密码登录）
get_admin_token() {
  local token_file="${PROJECT_DIR}/data/tokens.json"
  [[ -f "$token_file" ]] || return 1
  # tokens.json 由 Go json.MarshalIndent 生成，格式固定：
  #   "hextoken": {
  #     ...
  #     "role": "admin",
  # role 字段固定为 4 空格缩进（token 对象自身的字段），按缩进锚定，
  # 避免未来出现嵌套对象时误取非管理员 token。
  awk -F'"' '
    /^  "[0-9a-fA-F]+".*\{/ { key=$2 }
    /^    "role": *"admin"/ { if (key != "") { print key; exit } }
  ' "$token_file"
}

# ── 当前运行版本对应的 Release Tag ──
# 用于按 tag 拉取脚本（不再跟随 main 分支）。
running_version_tag() {
  local v=""
  if [[ "$DEPLOY_MODE" == "binary" && -x "${PROJECT_DIR}/emby-in-one" ]]; then
    v=$("${PROJECT_DIR}/emby-in-one" --version 2>/dev/null | head -1 | tr -d '[:space:]')
  fi
  if [[ -z "$v" || "$v" == "dev" ]]; then
    v="${VERSION}"
  fi
  # GitHub Release 的 tag 惯例为大写 V 开头（见 release-install.sh 的大小写处理）。
  # 两步前缀处理同时兼容 v1.4.4 / V1.4.4 / 1.4.4 三种输入，避免拼出 VV 前缀。
  v="V${v#v}"; v="V${v#V}"
  echo "${v}"
}

# ── 最新稳定版本的 Release Tag ──
# 与 release-install.sh 的"获取最新稳定版本"逻辑一致，用于 Docker 模式的在线更新。
latest_release_tag() {
  local tag=""
  tag=$(curl -sL --max-time 15 "https://api.github.com/repos/${GITHUB_REPO}/releases/latest" 2>/dev/null \
    | grep -o '"tag_name" *: *"[^"]*"' | head -1 | sed 's/.*: *"//;s/"$//')
  if [[ -n "${tag}" ]]; then
    tag="V${tag#v}"; tag="V${tag#V}"
  fi
  echo "${tag}"
}

# ── 版本比较：$1 < $2 ──
# 忽略 V/v 前缀与 -rc1 等预发布后缀，按点分段数值比较（最多三段，缺段按 0）。
# 相等返回 1（非小于）；用于更新前拦截"把更高的运行版本降级成更低的稳定版"。
version_lt() {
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
  return 1
}

# ── 版本比较：$1 ≤ $2 ──
# 与 version_lt 同样的归一化规则；相等返回 0。用于校验和兼容窗口判断。
version_le() {
  if [[ "$1" == "$2" ]]; then return 0; fi
  version_lt "$1" "$2"
}

reset_password_via_cli() {
  local new_password="$1"
  # 密码经 stdin 传给内置 CLI（`--reset-password -`），不进进程列表、不进 shell 历史。
  # 注意: CLI 默认会探测本机配置端口上是否已有实例在跑并拒绝重置，
  # 因此调用方必须先停服务（见 do_change_password）。
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    ( cd "${PROJECT_DIR}" && printf '%s' "$new_password" | ./emby-in-one --reset-password - )
  elif docker ps --format '{{.Names}}' 2>/dev/null | grep -qx 'emby-in-one'; then
    printf '%s' "$new_password" | docker exec -i emby-in-one /app/emby-in-one --reset-password -
  else
    # -T: stdin 是管道而非 TTY，必须关掉 TTY 分配
    ( cd "${PROJECT_DIR}" && printf '%s' "$new_password" | compose_cmd run --rm --no-deps -T emby-in-one /app/emby-in-one --reset-password - )
  fi
}

# ── root 写入后还原属主 ──
# 本菜单以 root 运行，而服务以专用用户（binary 模式，见 systemd unit 的 User=）
# 或 uid 1000（docker 模式，见 docker-compose.yml 的 user 字段）运行。
# root 重写 config/tokens/二进制后若不还原属主，服务重启即因读权限被拒而崩溃。
restore_ownership() {
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    local owner=""
    if command -v systemctl >/dev/null 2>&1; then
      owner=$(systemctl show -p User --value "${SERVICE_NAME}" 2>/dev/null)
    fi
    # 非 systemd 部署退回目录属主；root 属主（旧式 root 部署）无需还原
    if [[ -z "$owner" ]] && command -v stat >/dev/null 2>&1; then
      owner=$(stat -c '%U' "${PROJECT_DIR}" 2>/dev/null)
    fi
    if [[ -z "$owner" || "$owner" == "root" ]]; then
      return 0
    fi
    chown -R "${owner}:${owner}" "${PROJECT_DIR}" 2>/dev/null || true
  else
    chown -R 1000:1000 "${PROJECT_DIR}/config" "${PROJECT_DIR}/data" 2>/dev/null || true
  fi
}

# ── 按任意键返回 ──
pause_return() {
  echo ""
  read -n 1 -s -r -p "按任意键返回主菜单..."
  echo ""
}

# ── 分隔线辅助 ──
print_line() {
  echo -e "${CYAN}──────────────────────────────────────────${NC}"
}

print_kv() {
  local label="$1"
  local value="$2"
  printf "  ${DIM}%-14s${NC} %b\n" "$label" "$value"
}

# ── 将秒数转为可读时长 ──
format_duration() {
  local total=$1
  local days=$((total / 86400))
  local hours=$(( (total % 86400) / 3600 ))
  local mins=$(( (total % 3600) / 60 ))
  local result=""
  if (( days > 0 )); then result="${days} 天 "; fi
  if (( hours > 0 )); then result="${result}${hours} 小时 "; fi
  if (( days == 0 )); then result="${result}${mins} 分钟"; fi
  echo "$result"
}

# ── 菜单函数 ──

do_start() {
  echo -e "${GREEN}▶ 正在启动服务...${NC}"
  echo ""
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    if ! systemctl start "${SERVICE_NAME}"; then
      echo -e "${RED}✘ 启动失败，请查看: journalctl -u ${SERVICE_NAME} -n 50${NC}"
      return 1
    fi
  else
    if ! ( cd "${PROJECT_DIR}" && compose_cmd up -d ); then
      echo -e "${RED}✘ 启动失败，请检查容器日志 (菜单选项 [10])${NC}"
      return 1
    fi
  fi
  echo ""
  echo -e "${GREEN}✔ 服务已启动${NC}"
}

do_restart() {
  echo -e "${YELLOW}▶ 正在重启服务...${NC}"
  echo ""
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    if ! systemctl restart "${SERVICE_NAME}"; then
      echo -e "${RED}✘ 重启失败，请查看: journalctl -u ${SERVICE_NAME} -n 50${NC}"
      return 1
    fi
  else
    if ! ( cd "${PROJECT_DIR}" && compose_cmd restart ); then
      echo -e "${RED}✘ 重启失败，请检查容器日志 (菜单选项 [10])${NC}"
      return 1
    fi
  fi
  echo ""
  echo -e "${GREEN}✔ 服务已重启${NC}"
}

do_stop() {
  echo -e "${RED}▶ 正在关闭服务...${NC}"
  echo ""
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    if ! systemctl stop "${SERVICE_NAME}"; then
      echo -e "${RED}✘ 关闭失败，请查看: systemctl status ${SERVICE_NAME}${NC}"
      return 1
    fi
  else
    if ! ( cd "${PROJECT_DIR}" && compose_cmd down ); then
      echo -e "${RED}✘ 关闭失败，请检查容器状态 (菜单选项 [5])${NC}"
      return 1
    fi
  fi
  echo ""
  echo -e "${GREEN}✔ 服务已关闭${NC}"
}

do_update() {
  # 目标始终是"最新稳定版"（GitHub releases/latest 不含预发布）。
  # 更新前先做版本比较：禁止把更高的运行版本（如 rc1 预发布）降级成更低的稳定版。
  local current target
  current=$(running_version_tag)
  target=$(latest_release_tag)
  if [[ -z "${target}" ]]; then
    echo -e "${RED}✘ 无法获取最新 Release 版本号，请检查网络（或改用菜单选项 [15] 指定版本）${NC}"
    return 1
  fi
  if [[ -n "${current}" && "${target}" == "${current}" ]]; then
    echo -e "${GREEN}✔ 已是最新版本 ${target}，无需更新${NC}"
    return 0
  fi
  if [[ -n "${current}" ]] && version_lt "${target}" "${current}"; then
    echo -e "${YELLOW}⚠ 当前运行版本 ${current} 已高于最新稳定版 ${target}，已取消更新（不降级）${NC}"
    echo -e "${DIM}  预发布版本不会出现在最新稳定版里；如需安装其他版本请用菜单选项 [15]${NC}"
    return 1
  fi

  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    # ── Binary 模式：通过 release-install.sh 更新 ──
    echo -e "${CYAN}▶ 正在通过 release-install.sh 更新到 ${target}...${NC}"
    echo ""
    local tmp_script="" installer=""
    # mktemp 生成不可预测的名字：/tmp 是共享可写目录，固定的 ...-$$.sh 可以被本地
    # 其它用户预先创建或用符号链接抢占，而这个文件随后会被 bash 以 root 执行。
    # 模板必须以 X 序列结尾（后缀式 ...XXXX.sh 只有 GNU 接受，BSD mktemp 不接受）。
    # mktemp 预建的 0600 空文件由 curl -o 直接覆盖，判据是 curl 的退出码。
    if ! tmp_script=$(mktemp /tmp/emby-in-one-release-install.XXXXXX); then
      echo -e "${RED}✘ 无法创建临时文件，已中止更新${NC}"
      return 1
    fi
    # 只执行经过校验的安装脚本：
    #   - Release 资产（与目标版本配套）走 verify_download，校验通过才执行；
    #   - raw.githubusercontent / 分支快照没有校验和，绝不自动执行；
    #   - 磁盘上已安装的旧副本（安装时经校验落盘）仅作离线兜底。
    # 版本号显式传参，安装脚本不自行二次解析。
    local installer_url="https://github.com/${GITHUB_REPO}/releases/download/${target}/release-install.sh"
    if curl -fsSL --max-time 30 -o "${tmp_script}" "${installer_url}"; then
      if ! verify_download "${tmp_script}" "${installer_url}"; then
        rm -f "${tmp_script}"
        echo -e "${RED}✘ 安装脚本完整性校验未通过，已中止更新（不执行未校验脚本）${NC}"
        return 1
      fi
      installer="${tmp_script}"
      echo -e "  ${DIM}已获取并校验 ${target} 的安装脚本${NC}"
    elif [[ -f "${PROJECT_DIR}/release-install.sh" ]]; then
      installer="${PROJECT_DIR}/release-install.sh"
      echo -e "  ${DIM}网络获取失败，使用已安装的 ${installer}${NC}"
    else
      rm -f "${tmp_script}"
      echo -e "${RED}✘ 获取更新脚本失败（Release ${target} 可能未附带 release-install.sh）${NC}"
      echo -e "${DIM}  可改用菜单选项 [15] 指定版本更新${NC}"
      return 1
    fi
    bash "${installer}" "${target}"
    local rc=$?
    rm -f "${tmp_script}"
    if [[ $rc -ne 0 ]]; then
      echo -e "${RED}✘ 更新脚本执行失败 (退出码 ${rc})${NC}"
      return 1
    fi
  else
    # ── Docker 模式：下载目标 Release 的源码包（带校验和）并重新构建 ──
    echo -e "${CYAN}▶ 正在获取 Release ${target} 并重新构建...${NC}"
    echo ""
    # 不再拉 main 分支 tarball：该路径无校验和，且内容与运行版本不对应。
    # Release 的 docker 源码包走 download_and_install_docker 的 sha256 校验。
    download_and_install_docker "${target}" || return 1
  fi
  echo ""
  echo -e "${GREEN}✔ 服务已更新${NC}"
}

do_update_custom() {
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    echo -e "${CYAN}▶ 下载自定义版本（Release 二进制）${NC}"
  else
    echo -e "${CYAN}▶ 下载自定义版本（Docker 源码重建）${NC}"
  fi
  echo ""

  local arch
  arch=$(detect_arch)
  if [[ -z "$arch" ]]; then
    echo -e "${RED}[错误] 无法识别当前系统架构${NC}"
    return
  fi

  echo -e "  系统架构: ${CYAN}${arch}${NC}"
  echo -e "  ${DIM}输入版本号即可下载，例如输入 \"1.4\" 将下载 v1.4${NC}"
  echo ""
  read -e -rp "  请输入版本号: " ver_input
  if [[ -z "$ver_input" ]]; then
    echo -e "${YELLOW}版本号不能为空，操作取消${NC}"
    return
  fi

  # 自动补全 v 前缀
  local version_tag="v${ver_input#v}"

  echo ""
  echo -e "  将下载版本: ${GREEN}${version_tag}${NC}"
  read -e -rp "  确认下载并安装？(y/N): " confirm
  if [[ ! "$confirm" =~ ^[yY] ]]; then
    echo -e "${YELLOW}操作已取消${NC}"
    return
  fi

  download_and_install "${version_tag}" "${arch}"
}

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

download_and_install() {
  local version_tag="$1"
  local arch="$2"

  if [[ "$DEPLOY_MODE" == "docker" ]]; then
    download_and_install_docker "${version_tag}"
  else
    download_and_install_binary "${version_tag}" "${arch}"
  fi
}

# ── 下载产物的 sha256 校验 ──
# 校验和与资产同源（来自同一 Release 的 .sha256），能检出传输损坏与篡改；
# 官方源被攻破时它不构成第二道防线，不做超出这一点的承诺。
#
# fail closed，任何一步失败都必须中止安装：
#   - 系统缺少 sha256sum
#   - 校验和文件缺失或无法下载
#   - 校验和文件里没有与资产名对应的条目 / 格式无法识别
#     （绝不退回"任意首行"，多文件 Release 里校验错文件等于没校验）
#   - 哈希不匹配
# 唯一例外：V1.4.3 及更早的 Release 未附带 .sha256 产物，无从校验，
# 告警后放行（与 release-install.sh 的 SKIP_SHA256 兼容窗口一致）。
verify_download() {
  local file="$1" url="$2"
  if ! command -v sha256sum &>/dev/null; then
    echo -e "${RED}✘ 系统缺少 sha256sum，无法校验下载内容，已中止安装${NC}"
    return 1
  fi
  local asset_name="${url##*/}"
  # V1.4.3 及更早的 Release 未附带校验和产物；仅对确实带有 .sha256 的
  # 新版本强制校验。tag 从下载地址解析，避免调用方各自传参。
  if [[ "$url" == *"/releases/download/"* ]]; then
    local release_tag="${url#*/releases/download/}"
    release_tag="${release_tag%%/*}"
    if [[ -n "$release_tag" ]] && version_le "$release_tag" "V1.4.3"; then
      echo -e "${YELLOW}  ⚠ 目标版本 ${release_tag} 未附带校验和产物，跳过完整性校验${NC}"
      return 0
    fi
  fi
  local sha_file="${file}.sha256" expected actual
  if ! curl -fsSL --max-time 30 -o "${sha_file}" "${url}.sha256" 2>/dev/null; then
    rm -f "${sha_file}"
    echo -e "${RED}✘ 未找到校验和文件: ${url}.sha256，无校验不安装，已中止${NC}"
    return 1
  fi
  expected=$(awk -v want="${asset_name}" '
    { name=$2; sub(/^\*/, "", name); sub(/^\.\//, "", name) }
    name == want { print $1; exit }
  ' "${sha_file}" | grep -oE '^[0-9a-fA-F]{64}$' | head -1)
  rm -f "${sha_file}"
  if [[ -z "$expected" ]]; then
    echo -e "${RED}✘ 校验和文件中未找到 ${asset_name} 的条目，或格式无法识别: ${url}.sha256${NC}"
    return 1
  fi
  actual=$(sha256sum "${file}" | awk '{print $1}')
  if [[ "${expected,,}" != "${actual,,}" ]]; then
    echo -e "${RED}✘ 校验失败！下载内容可能已损坏或被篡改${NC}"
    echo -e "${DIM}    期望: ${expected}${NC}"
    echo -e "${DIM}    实际: ${actual}${NC}"
    return 1
  fi
  echo -e "${DIM}  完整性校验通过: ${asset_name}${NC}"
  return 0
}

download_and_install_docker() {
  local version_tag="$1"
  # GitHub Release 的 tag 为大写 V 开头，归档文件名中的版本为小写 v 开头
  # （与 release-install.sh 的大小写处理一致；tag 大小写错误会 404）
  local release_tag="V${version_tag#v}"
  release_tag="V${release_tag#V}"
  local file_version="v${release_tag#V}"
  local archive_name="Emby-In-One-docker-${file_version}.tar.gz"
  local download_url="https://github.com/${GITHUB_REPO}/releases/download/${release_tag}/${archive_name}"

  echo ""
  echo -e "${CYAN}▶ 正在下载 Docker 源码包 ${archive_name}...${NC}"

  local tmp_dir
  tmp_dir=$(mktemp -d)
  if ! curl -fSL --max-time 120 --progress-bar -o "${tmp_dir}/${archive_name}" "${download_url}" 2>&1; then
    rm -rf "${tmp_dir}"
    echo -e "${RED}[错误] 下载失败，请检查版本号 ${version_tag} 是否存在${NC}"
    echo -e "${DIM}  下载地址: ${download_url}${NC}"
    return 1
  fi
  if ! verify_download "${tmp_dir}/${archive_name}" "${download_url}"; then
    rm -rf "${tmp_dir}"
    echo -e "${RED}[错误] 完整性校验未通过，已中止安装${NC}"
    return 1
  fi

  # 解压源码包
  echo -e "  ${DIM}解压源码包...${NC}"
  if ! tar -xzf "${tmp_dir}/${archive_name}" -C "${tmp_dir}" 2>/dev/null; then
    rm -rf "${tmp_dir}"
    echo -e "${RED}[错误] 解压失败${NC}"
    return 1
  fi

  # 定位源码根目录
  local src_dir=""
  if [[ -d "${tmp_dir}/emby-in-one/cmd" && -f "${tmp_dir}/emby-in-one/go.mod" ]]; then
    src_dir="${tmp_dir}/emby-in-one"
  elif [[ -d "${tmp_dir}/cmd" && -f "${tmp_dir}/go.mod" ]]; then
    src_dir="${tmp_dir}"
  fi

  if [[ -z "$src_dir" ]]; then
    rm -rf "${tmp_dir}"
    echo -e "${RED}✘ 源码包中未找到可部署的 Go 项目文件${NC}"
    return 1
  fi

  # ── 替换源码（保留 config/ data/ log/ 用户数据）──
  # 源码替换必须可回退：旧代码如果先被 rm -rf 掉，构建失败时用户既不能重试，
  # 也无法退回上一版（镜像还是旧的）。改成三步，全部在 ${PROJECT_DIR} 内完成
  # （同一文件系统，mv 才是原子重命名）：
  #   1) 新源码先复制到暂存目录（旧文件原地不动）
  #   2) 现有的 cmd/internal/third_party/public/go.mod 整体 mv 到备份目录（不删）
  #   3) 暂存目录里的对应项 mv 到位
  # 目录名用 .eio-src-* 前缀：.dockerignore 已排除 .eio-*，备份源码不会进构建上下文。
  echo -e "  ${DIM}更新项目文件...${NC}"
  # 三个目录都用 mktemp -d：名字不可预测，PID 复用也不会撞上上一轮遗留的目录。
  # discard_dir 是回退时的落点——不能再用暂存目录，因为它可能已不可写；
  # 更不能直接 mv 旧源码到「还留着新源码的原位置」，那会把旧目录塞进新目录里。
  local stage_dir="" backup_dir="" discard_dir="" item
  # 本次真正做过的动作，回退只认这两份清单。按"目标位置有没有东西"猜是错的：
  # 阶段 2 中途失败时，还没搬走的那几项仍然躺在 PROJECT_DIR 里且是**旧源码**，
  # 把它们当成新源码挪走再删，就等于把旧源码删了。
  local backed_up=() installed=()
  local restore_failed=false

  # 成功后：三个目录都属于本次运行，直接删。
  drop_docker_stage() {
    rm -rf "${stage_dir}" "${discard_dir}" "${backup_dir}" 2>/dev/null || true
  }
  # 失败后：暂存/丢弃目录可以删，备份目录只在**空**的时候删——里面还有东西说明
  # 旧源码没搬回去，删掉就是再丢一次。
  rollback_cleanup() {
    rm -rf "${stage_dir}" "${discard_dir}" 2>/dev/null || true
    [[ "${restore_failed}" == true ]] && return 0 # restore_docker_sources 已经报过
    [[ -n "${backup_dir}" ]] || return 0
    rmdir "${backup_dir}" 2>/dev/null && return 0
    echo -e "${YELLOW}⚠ 回退未完成，未恢复的旧源码保留在 ${backup_dir}，请人工确认后再删除${NC}"
    return 0
  }
  # 回退本次真正动过的项：先把新源码挪进丢弃目录（空目录，mv 绝不会嵌套），
  # 再把备份的旧源码搬回原位。任何一步失败都置 restore_failed=true 并保留备份，
  # 恢复结果只在这里报告，调用方不能无条件宣称"已回退"。
  restore_docker_sources() {
    local restore_item touched=()
    for restore_item in "${backed_up[@]:-}" "${installed[@]:-}"; do
      [[ -n "${restore_item}" ]] || continue
      case " ${touched[*]-} " in *" ${restore_item} "*) continue ;; esac
      touched+=("${restore_item}")
    done
    for restore_item in "${touched[@]:-}"; do
      [[ -n "${restore_item}" ]] || continue
      if [[ -e "${PROJECT_DIR}/${restore_item}" ]]; then
        if ! mv "${PROJECT_DIR}/${restore_item}" "${discard_dir}/${restore_item}" 2>/dev/null; then
          restore_failed=true
          echo -e "${RED}  ✘ 无法移走 ${PROJECT_DIR}/${restore_item}，其旧源码仍在备份目录${NC}"
          continue
        fi
      fi
      if [[ -e "${backup_dir}/${restore_item}" ]]; then
        if ! mv "${backup_dir}/${restore_item}" "${PROJECT_DIR}/${restore_item}" 2>/dev/null; then
          restore_failed=true
        fi
      fi
    done
    if [[ "${restore_failed}" == true ]]; then
      echo -e "${RED}✘ 回退未能完成，旧源码仍在 ${backup_dir}，请人工恢复后再重试更新${NC}"
    else
      echo -e "${GREEN}✔ 已回退到更新前的源码${NC}"
    fi
    return 0
  }
  if ! stage_dir=$(mktemp -d "${PROJECT_DIR}/.eio-src-staging.XXXXXX"); then
    echo -e "${RED}✘ 无法创建源码暂存目录，已中止更新（现有文件未改动）${NC}"
    rm -rf "${tmp_dir}"
    return 1
  fi
  if ! backup_dir=$(mktemp -d "${PROJECT_DIR}/.eio-src-backup.XXXXXX"); then
    echo -e "${RED}✘ 无法创建源码备份目录，已中止更新（现有文件未改动）${NC}"
    rm -rf "${stage_dir}"
    rm -rf "${tmp_dir}"
    return 1
  fi
  if ! discard_dir=$(mktemp -d "${PROJECT_DIR}/.eio-src-discard.XXXXXX"); then
    echo -e "${RED}✘ 无法创建源码回退暂存目录，已中止更新（现有文件未改动）${NC}"
    rm -rf "${stage_dir}" "${backup_dir}"
    rm -rf "${tmp_dir}"
    return 1
  fi

  # 阶段 1: 新源码先进暂存目录
  for item in cmd internal third_party public go.mod; do
    if [[ -e "${src_dir}/${item}" ]]; then
      if ! cp -r "${src_dir}/${item}" "${stage_dir}/"; then
        echo -e "${RED}✘ 复制新源码到暂存目录失败，已中止更新（现有文件未改动）${NC}"
        rollback_cleanup
        rm -rf "${tmp_dir}"
        return 1
      fi
    fi
  done

  # 阶段 2: 旧源码整体搬进备份目录
  for item in cmd internal third_party public go.mod; do
    if [[ -e "${PROJECT_DIR}/${item}" ]]; then
      if ! mv "${PROJECT_DIR}/${item}" "${backup_dir}/${item}"; then
        echo -e "${RED}✘ 备份现有源码失败，正在回退到更新前的源码${NC}"
        restore_docker_sources
        rollback_cleanup
        rm -rf "${tmp_dir}"
        return 1
      fi
      backed_up+=("${item}")
    fi
  done

  # 阶段 3: 暂存目录里的新源码 mv 到位
  for item in cmd internal third_party public go.mod; do
    if [[ -e "${stage_dir}/${item}" ]]; then
      if ! mv "${stage_dir}/${item}" "${PROJECT_DIR}/${item}"; then
        echo -e "${RED}✘ 换入新源码失败，正在回退到更新前的源码${NC}"
        restore_docker_sources
        rollback_cleanup
        rm -rf "${tmp_dir}"
        return 1
      fi
      installed+=("${item}")
    fi
  done

  for item in emby-in-one-cli.sh .dockerignore; do
    if [[ -e "${src_dir}/${item}" ]]; then
      cp -f "${src_dir}/${item}" "${PROJECT_DIR}/"
    fi
  done

  # 生成新模板（源码包自带 Dockerfile 优先），先落在临时目录再决定去处：
  # 升级时不动用户现有的 Dockerfile，新模板放独立文件供比对；
  # 全新安装（磁盘上本来没有）才自动创建。
  local dockerfile_tpl="${tmp_dir}/Dockerfile.new"
  if [[ -f "${src_dir}/Dockerfile" ]]; then
    cp -f "${src_dir}/Dockerfile" "${dockerfile_tpl}"
  else
    cat > "${dockerfile_tpl}" <<'DEOF'
FROM golang:1.23-bookworm AS builder
ARG VERSION=dev
RUN apt-get update && apt-get install -y --no-install-recommends build-essential ca-certificates && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY go.mod ./
COPY third_party ./third_party
COPY cmd ./cmd
COPY internal ./internal
COPY public ./public
RUN CGO_ENABLED=1 go build -ldflags="-s -w -X main.Version=${VERSION}" -o /out/emby-in-one ./cmd/emby-in-one

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata wget && rm -rf /var/lib/apt/lists/*
WORKDIR /app
RUN mkdir -p /app/config /app/data /app/public
COPY public ./public
COPY --from=builder /out/emby-in-one ./emby-in-one
# 非 root 运行 (uid 1000，与 docker-compose.yml 的 user 一致)
RUN useradd -r -u 1000 -U -s /usr/sbin/nologin eio && chown -R eio:eio /app
USER eio
EXPOSE 8096
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8096/System/Info/Public || exit 1
CMD ["./emby-in-one"]
DEOF
  fi
  if [[ ! -f "${PROJECT_DIR}/Dockerfile" ]]; then
    cp -f "${dockerfile_tpl}" "${PROJECT_DIR}/Dockerfile"
  else
    cp -f "${dockerfile_tpl}" "${PROJECT_DIR}/Dockerfile.release"
    echo -e "  ${DIM}已有 Dockerfile 保持不变；新版本模板已写入 Dockerfile.release 供比对${NC}"
  fi

  # 生成 docker-compose.yml 模板（注入目标版本号，统一使用解析后的 release_tag）。
  # 与 Dockerfile 相同：已有配置不自动覆盖，仅提供独立比对文件。
  local compose_tpl="${tmp_dir}/docker-compose.yml.new"
  cat > "${compose_tpl}" <<EOF
services:
  emby-in-one:
    build:
      context: .
      args:
        VERSION: ${release_tag}
    container_name: emby-in-one
    # 容器以 uid 1000 运行，挂载目录需先 chown 1000:1000
    user: "1000:1000"
    ports:
      - "8096:8096"
    volumes:
      - ./config:/app/config
      - ./data:/app/data
    restart: unless-stopped
    security_opt:
      - no-new-privileges:true
    logging:
      driver: json-file
      options:
        max-size: "10m"
        max-file: "3"
EOF
  if [[ ! -f "${PROJECT_DIR}/docker-compose.yml" ]]; then
    cp -f "${compose_tpl}" "${PROJECT_DIR}/docker-compose.yml"
  else
    cp -f "${compose_tpl}" "${PROJECT_DIR}/docker-compose.yml.release"
    echo -e "  ${DIM}已有 docker-compose.yml 保持不变；新模板已写入 docker-compose.yml.release 供比对${NC}"
  fi

  # 重建镜像并启动。构建/启动失败都不能留下"旧源码已删、镜像还是旧的、也没法重试"
  # 的状态：失败时把备份源码原样搬回，并保留 ${tmp_dir}（新源码包）供排查与重试。
  echo -e "  ${DIM}构建 Docker 镜像（首次可能需要数分钟）...${NC}"
  # 容器以非 root (uid 1000) 运行，挂载目录必须可写
  chown -R 1000:1000 "${PROJECT_DIR}/config" "${PROJECT_DIR}/data" 2>/dev/null || true
  # 构建放进子 shell：不把 CLI 的当前目录改到 ${PROJECT_DIR}
  if ! ( cd "${PROJECT_DIR}" && compose_cmd build --no-cache ); then
    # 构建失败：镜像没被替换，把旧源码逐项搬回、删掉暂存目录，${tmp_dir} 保留
    echo -e "${RED}✘ 构建镜像失败，正在回退到更新前的源码${NC}"
    restore_docker_sources
    rollback_cleanup
    echo -e "${DIM}  新源码包仍保留在 ${tmp_dir}，排查后可重新执行更新${NC}"
    return 1
  fi

  if ! ( cd "${PROJECT_DIR}" && compose_cmd up -d ); then
    # 启动失败：源码照原样回退。但镜像已经用新源码重建过——--no-cache 覆盖了同名
    # tag，旧镜像层在这里无法还原。这是本路径的已知限制（源码回退 + 明确报错），
    # 镜像层面的回退需要重新获取旧 Release 源码包再构建。
    echo -e "${RED}✘ 启动容器失败，正在回退源码${NC}"
    restore_docker_sources
    rollback_cleanup
    echo -e "${DIM}  注意: 镜像可能已被新源码重建，无法自动还原旧镜像；${NC}"
    echo -e "${DIM}        如需旧版本，请重新下载旧 Release 源码包并构建${NC}"
    return 1
  fi

  # 启动成功后才丢弃备份源码与下载的源码包
  drop_docker_stage
  rm -rf "${tmp_dir}"

  # 安全替换 CLI 脚本（原子操作）
  if [[ -f "${PROJECT_DIR}/emby-in-one-cli.sh" ]]; then
    local tmp_cli="/usr/local/bin/emby-in-one.tmp.$$"
    cp -f "${PROJECT_DIR}/emby-in-one-cli.sh" "${tmp_cli}"
    mv -f "${tmp_cli}" /usr/local/bin/emby-in-one
    chmod +x /usr/local/bin/emby-in-one
  fi

  echo ""
  echo -e "${GREEN}✔ Docker 更新完成！版本: ${version_tag}${NC}"
}

download_and_install_binary() {
  local version_tag="$1"
  local arch="$2"
  # Release tag 大写 V、文件名版本小写 v（与 release-install.sh 一致；tag 大小写错误会 404）
  local release_tag="V${version_tag#v}"
  release_tag="V${release_tag#V}"
  local file_version="v${release_tag#V}"
  local binary_name="Emby-In-One-linux-${arch}-${file_version}"
  local download_url="https://github.com/${GITHUB_REPO}/releases/download/${release_tag}/${binary_name}"

  echo ""
  echo -e "${CYAN}▶ 正在下载 ${binary_name}...${NC}"

  local tmp_file
  # mktemp: 二进制同样不能落在可预测的 /tmp/emby-in-one-update-$$ 上（可被抢占，
  # 或在校验通过之后被替换成别的文件）。模板结尾必须是 X 序列（BSD 兼容）。
  if ! tmp_file=$(mktemp /tmp/emby-in-one-update.XXXXXX); then
    echo -e "${RED}[错误] 无法创建临时文件，已中止更新${NC}"
    return 1
  fi
  if ! curl -fSL --max-time 120 --progress-bar -o "${tmp_file}" "${download_url}" 2>&1; then
    rm -f "${tmp_file}"
    echo -e "${RED}[错误] 下载失败，请检查版本号 ${version_tag} 是否存在${NC}"
    echo -e "${DIM}  下载地址: ${download_url}${NC}"
    return 1
  fi
  if ! verify_download "${tmp_file}" "${download_url}"; then
    rm -f "${tmp_file}"
    echo -e "${RED}[错误] 完整性校验未通过，已中止更新（服务未改动）${NC}"
    return 1
  fi

  # 停止当前服务
  local was_running=false
  if systemctl is-active --quiet emby-in-one 2>/dev/null; then
    was_running=true
    echo -e "${YELLOW}▶ 正在停止服务...${NC}"
    systemctl stop emby-in-one
  fi

  # 备份旧二进制
  if [[ -f "${PROJECT_DIR}/emby-in-one" ]]; then
    cp "${PROJECT_DIR}/emby-in-one" "${PROJECT_DIR}/emby-in-one.bak"
    echo -e "${DIM}  已备份旧版本到 emby-in-one.bak${NC}"
  fi

  # 安装新二进制。mktemp 建出来的文件是 0600，mv 之后必须显式给 755，
  # 否则二进制的权限会从原来的 0755 退化成 0700（等价于 root-only）。
  mv "${tmp_file}" "${PROJECT_DIR}/emby-in-one"
  chmod 755 "${PROJECT_DIR}/emby-in-one"
  echo -e "${GREEN}✔ 二进制文件已更新${NC}"

  # 更新 CLI 脚本（安全原子替换，避免覆盖运行中脚本）
  if [[ -f "${PROJECT_DIR}/emby-in-one-cli.sh" ]]; then
    local tmp_cli="/usr/local/bin/emby-in-one.tmp.$$"
    cp -f "${PROJECT_DIR}/emby-in-one-cli.sh" "${tmp_cli}" 2>/dev/null || true
    mv -f "${tmp_cli}" /usr/local/bin/emby-in-one 2>/dev/null || true
    chmod +x /usr/local/bin/emby-in-one 2>/dev/null || true
  fi

  # 更新管理面板前端文件
  # 先下载到临时文件再原子替换，避免下载中断在 public/ 留下半个文件。
  # 面板 HTML 与二进制的 CSP 是配套的，所以刷新失败必须明确告警：
  # 留着旧副本会让新 CSP 拦掉旧页面的内联样式与 CDN 引用，表现为白屏。
  if [[ -d "${PROJECT_DIR}/public" ]]; then
    for asset in admin.html admin.js; do
      # 面板资产与二进制同属一个 Release，统一使用解析后的大写 V release_tag
      # （version_tag 可能是小写 v，拼错 tag 会 404 并落不到校验那一步）
      local asset_url="https://github.com/${GITHUB_REPO}/releases/download/${release_tag}/${asset}"
      local asset_tmp="${PROJECT_DIR}/public/${asset}.tmp.$$"
      if curl -fsSL --max-time 30 -o "${asset_tmp}" "${asset_url}" 2>/dev/null; then
        if ! verify_download "${asset_tmp}" "${asset_url}"; then
          rm -f "${asset_tmp}"
          echo -e "${RED}  ✘ ${asset} 校验未通过，磁盘上的旧副本保持原样${NC}"
          continue
        fi
        mv -f "${asset_tmp}" "${PROJECT_DIR}/public/${asset}"
        echo -e "${DIM}  已更新 ${asset}${NC}"
      else
        rm -f "${asset_tmp}"
        echo -e "${YELLOW}  ⚠ ${asset} 更新失败，磁盘上的旧副本保持原样${NC}"
        echo -e "${DIM}    旧面板可能与新版本的 CSP 不匹配；删除 ${PROJECT_DIR}/public/${asset} 即可改用二进制内嵌版本${NC}"
      fi
    done
  fi

  # root 下载的二进制/面板文件同样要还原属主，保持与服务运行用户一致
  restore_ownership

  # 重启服务
  if [[ "$was_running" == true ]]; then
    echo -e "${YELLOW}▶ 正在重启服务...${NC}"
    systemctl start "${SERVICE_NAME}"
  fi

  echo ""
  echo -e "${GREEN}✔ 更新完成！版本: ${version_tag}${NC}"
  echo -e "${DIM}  如需回滚，将 emby-in-one.bak 改名为 emby-in-one 并重启${NC}"
}

do_status() {
  echo -e "${CYAN}▶ 正在获取服务状态...${NC}"
  echo ""

  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    local active_state sub_state pid mem uptime_display="N/A"
    active_state=$(systemctl show -p ActiveState --value "${SERVICE_NAME}" 2>/dev/null)
    sub_state=$(systemctl show -p SubState --value "${SERVICE_NAME}" 2>/dev/null)
    pid=$(systemctl show -p MainPID --value "${SERVICE_NAME}" 2>/dev/null)

    local status_text
    if [[ "$active_state" == "active" ]]; then
      status_text="${GREEN}● 运行中 (${sub_state})${NC}"
      local started_at
      started_at=$(systemctl show -p ActiveEnterTimestamp --value "${SERVICE_NAME}" 2>/dev/null)
      if [[ -n "$started_at" ]]; then
        local start_epoch now_epoch diff
        start_epoch=$(date -d "$started_at" +%s 2>/dev/null)
        now_epoch=$(date +%s)
        if [[ -n "$start_epoch" ]]; then
          diff=$((now_epoch - start_epoch))
          uptime_display=$(format_duration "$diff")
        fi
      fi
      if [[ -n "$pid" && "$pid" != "0" ]]; then
        mem=$(ps -o rss= -p "$pid" 2>/dev/null | awk '{printf "%.1f MB", $1/1024}')
      fi
    elif [[ "$active_state" == "inactive" || "$active_state" == "failed" ]]; then
      status_text="${RED}● 未运行 (${active_state})${NC}"
    else
      status_text="${YELLOW}● ${active_state}${NC}"
    fi

    local port
    port=$(get_port)
    port=${port:-8096}

    print_line
    echo -e "  ${BOLD}Emby In One 服务状态${NC}  ${DIM}(Binary 部署)${NC}"
    print_line
    echo -e "  服务状态     ${status_text}"
    print_kv "运行时长" "$uptime_display"
    print_kv "监听端口" "$port"
    [[ -n "$pid" && "$pid" != "0" ]] && print_kv "PID" "$pid"
    [[ -n "$mem" ]] && print_kv "内存占用" "$mem"
    print_kv "安装目录" "${PROJECT_DIR}"
    print_line
    return
  fi

  # Docker 部署
  local container
  container=$(cd "${PROJECT_DIR}" && compose_cmd ps -q 2>/dev/null | head -1)

  if [[ -z "$container" ]]; then
    print_line
    echo -e "  ${BOLD}Emby In One 服务状态${NC}"
    print_line
    echo -e "  容器状态     ${RED}● 未运行${NC}"
    print_line
    return
  fi

  local status started_at image container_id
  status=$(docker inspect --format '{{.State.Status}}' "$container" 2>/dev/null)
  started_at=$(docker inspect --format '{{.State.StartedAt}}' "$container" 2>/dev/null)
  image=$(docker inspect --format '{{.Config.Image}}' "$container" 2>/dev/null)
  container_id=$(docker inspect --format '{{.Id}}' "$container" 2>/dev/null)
  container_id="${container_id:0:12}"

  local port_display
  port_display=$(docker inspect --format '{{range $p, $conf := .NetworkSettings.Ports}}{{$p}} -> {{(index $conf 0).HostPort}}{{"\n"}}{{end}}' "$container" 2>/dev/null | head -1)
  if [[ -z "$port_display" ]]; then
    port_display="无端口映射"
  else
    port_display=$(echo "$port_display" | sed 's|/tcp||g; s|/udp||g')
  fi

  local uptime_display="N/A"
  if [[ "$status" == "running" && -n "$started_at" ]]; then
    local start_epoch now_epoch diff
    start_epoch=$(date -d "$started_at" +%s 2>/dev/null)
    now_epoch=$(date +%s)
    if [[ -n "$start_epoch" ]]; then
      diff=$((now_epoch - start_epoch))
      uptime_display=$(format_duration "$diff")
    fi
  fi

  local status_text
  if [[ "$status" == "running" ]]; then
    status_text="${GREEN}● 运行中${NC}"
  elif [[ "$status" == "exited" ]]; then
    status_text="${RED}● 已停止${NC}"
  else
    status_text="${YELLOW}● ${status}${NC}"
  fi

  print_line
  echo -e "  ${BOLD}Emby In One 服务状态${NC}  ${DIM}(Docker 部署)${NC}"
  print_line
  echo -e "  容器状态     ${status_text}"
  print_kv "运行时长" "$uptime_display"
  print_kv "端口映射" "$port_display"
  print_kv "镜像" "$image"
  print_kv "容器 ID" "$container_id"
  print_line
}

# ── 本机出口地址 ──
# 只查本机路由表，不再查询第三方 ip.sb（避免把服务器 IP 泄露给外部服务）
detect_outbound_ip() {
  local family="$1" ip=""
  if command -v ip &>/dev/null; then
    if [[ "$family" == "6" ]]; then
      ip=$(ip -6 route get 2001:4860:4860::8888 2>/dev/null | grep -oE 'src [0-9a-fA-F:]+' | awk '{print $2}' | head -1)
    else
      ip=$(ip route get 1.1.1.1 2>/dev/null | grep -oE 'src [0-9.]+' | awk '{print $2}' | head -1)
    fi
  fi
  if [[ -z "$ip" && "$family" == "4" ]] && command -v hostname &>/dev/null; then
    ip=$(hostname -I 2>/dev/null | awk '{print $1}')
  fi
  echo "$ip"
}

do_show_ip() {
  local port
  port=$(get_port)
  port=${port:-8096}

  echo -e "${CYAN}▶ 正在获取本机地址...${NC}"
  local ipv4 ipv6
  ipv4=$(detect_outbound_ip 4)
  ipv6=$(detect_outbound_ip 6)

  echo ""
  print_line
  echo -e "  ${BOLD}服务器 IP 地址${NC}"
  print_line
  if [[ -n "$ipv4" ]]; then
    print_kv "IPv4" "${GREEN}${ipv4}${NC}"
  else
    print_kv "IPv4" "${RED}无法获取${NC}"
  fi
  if [[ -n "$ipv6" ]]; then
    print_kv "IPv6" "${GREEN}${ipv6}${NC}"
  else
    print_kv "IPv6" "${YELLOW}无法获取或不支持${NC}"
  fi
  echo ""
  echo -e "  ${BOLD}访问地址${NC}"
  print_line
  if [[ -n "$ipv4" ]]; then
    print_kv "客户端地址" "${GREEN}http://${ipv4}:${port}${NC}"
    print_kv "管理面板" "${GREEN}http://${ipv4}:${port}/admin${NC}"
  fi
  if [[ -n "$ipv6" ]]; then
    print_kv "IPv6 访问" "${GREEN}http://[${ipv6}]:${port}${NC}"
  fi
  print_line
  echo ""
  echo -e "  ${DIM}说明: 地址取自本机路由表（未查询第三方服务）；NAT 环境下显示的是内网地址${NC}"
  echo ""
}

do_show_admin() {
  local username password password_display
  username=$(get_config_value "username")
  password=$(get_config_value "password")

  if is_hashed_password "$password"; then
    password_display="${DIM}已加密存储（不可直接查看）${NC}"
  else
    password_display="$password"
  fi

  echo ""
  print_line
  echo -e "  ${BOLD}管理员凭据${NC}"
  print_line
  print_kv "用户名" "$username"
  echo -e "  ${DIM}密码${NC}           $password_display"
  print_line
  if is_hashed_password "$password"; then
    echo -e "  ${YELLOW}提示：密码已加密存储，如需重置请使用菜单选项 [8]${NC}"
  fi
  echo ""
}

do_change_username() {
  local current
  current=$(get_config_value "username")
  echo -e "  当前用户名: ${CYAN}${current}${NC}"
  echo ""
  read -e -rp "  请输入新用户名: " new_username
  if [[ -z "$new_username" ]]; then
    echo -e "${YELLOW}用户名不能为空，操作取消${NC}"
    return
  fi
  # 用户名会写进 config.yaml，必须先限定字符集: 否则含引号/换行的输入会写出非法 YAML，
  # 反斜杠还会被 awk -v 解释成转义序列（与 Go 侧用户名校验保持一致）。
  if [[ ! "$new_username" =~ ^[A-Za-z0-9_-]+$ ]]; then
    echo -e "${RED}用户名只能包含字母、数字、下划线和连字符${NC}"
    return
  fi
  # 与选项 8 一致：改配置前先停服务，避免运行中的服务把内存里的旧配置
  # 回写覆盖掉刚改的用户名；之前是否在跑，改完就恢复到什么状态
  local was_running=false
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    if systemctl is-active --quiet "${SERVICE_NAME}" 2>/dev/null; then
      was_running=true
      echo -e "${YELLOW}▶ 正在停止服务...${NC}"
      systemctl stop "${SERVICE_NAME}" >/dev/null 2>&1 || true
    fi
  else
    if docker ps --format '{{.Names}}' 2>/dev/null | grep -qx 'emby-in-one'; then
      was_running=true
      echo -e "${YELLOW}▶ 正在停止容器...${NC}"
      ( cd "${PROJECT_DIR}" && compose_cmd stop ) >/dev/null 2>&1 || true
    fi
  fi
  awk -v val="$new_username" '/^  username:/{print "  username: \x27" val "\x27"; next}1' "${PROJECT_DIR}/config/config.yaml" > "${PROJECT_DIR}/config/config.yaml.tmp" && mv "${PROJECT_DIR}/config/config.yaml.tmp" "${PROJECT_DIR}/config/config.yaml"
  chmod 600 "${PROJECT_DIR}/config/config.yaml" 2>/dev/null || true
  # awk+mv 以 root 重写了 config.yaml，必须把属主还原给服务用户
  restore_ownership
  echo ""
  echo -e "${GREEN}✔ 用户名已修改为: ${new_username}${NC}"
  if [[ "$was_running" == true ]]; then
    echo -e "${YELLOW}▶ 正在启动服务使配置生效...${NC}"
    if [[ "$DEPLOY_MODE" == "binary" ]]; then
      systemctl start "${SERVICE_NAME}"
    else
      ( cd "${PROJECT_DIR}" && compose_cmd up -d )
    fi
  else
    echo -e "${DIM}  服务此前未在运行，不自动启动；下次启动时新用户名生效${NC}"
  fi
  echo -e "${GREEN}✔ 完成${NC}"
}

do_change_password() {
  read -s -e -rp "  请输入新密码: " new_password
  echo ""
  if [[ -z "$new_password" ]]; then
    echo -e "${YELLOW}密码不能为空，操作取消${NC}"
    return
  fi
  # 内置 CLI 默认拒绝在服务运行中重置（避免与运行实例竞争 config/tokens），
  # 所以先停服务，重置完成后无论成败都重新拉起。
  echo -e "${YELLOW}▶ 正在停止服务...${NC}"
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    systemctl stop "${SERVICE_NAME}" >/dev/null 2>&1 || true
  else
    ( cd "${PROJECT_DIR}" && compose_cmd stop ) >/dev/null 2>&1 || true
  fi
  echo -e "${YELLOW}▶ 正在调用内置 reset-password CLI...${NC}"
  if reset_password_via_cli "$new_password"; then
    echo ""
    echo -e "${GREEN}✔ 密码已修改${NC}"
  else
    echo ""
    echo -e "${RED}✘ 密码重置失败${NC}"
    if [[ "$DEPLOY_MODE" == "binary" ]]; then
      echo -e "${DIM}  若因服务仍在运行而失败，可停服后加 --force 重试: ./emby-in-one --reset-password - --force${NC}"
    else
      echo -e "${DIM}  若因服务仍在运行而失败，可手动执行 (服务需先停):${NC}"
      echo -e "${DIM}  docker compose -f ${PROJECT_DIR}/docker-compose.yml run --rm -T emby-in-one /app/emby-in-one --reset-password - --force${NC}"
    fi
  fi
  # 无论成败都还原属主: 旧版二进制以 root 重写 config/tokens 后不会自己恢复属主，
  # 不还原的话服务一启动就因 permission denied 崩溃循环
  restore_ownership
  echo -e "${YELLOW}▶ 正在启动服务...${NC}"
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    systemctl start "${SERVICE_NAME}" >/dev/null 2>&1 || true
  else
    ( cd "${PROJECT_DIR}" && compose_cmd up -d ) >/dev/null 2>&1 || true
  fi
  echo -e "${GREEN}✔ 完成${NC}"
}

do_logs() {
  echo -e "${CYAN}显示最近 50 条日志 (Ctrl+C 退出):${NC}"
  echo ""
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    journalctl -u "${SERVICE_NAME}" -f -n 50
  else
    cd "${PROJECT_DIR}" && compose_cmd logs -f --tail 50
  fi
}

do_user_list() {
  echo -e "${CYAN}▶ 正在获取用户列表...${NC}"
  echo ""
  local service_running=false
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    systemctl is-active --quiet "${SERVICE_NAME}" 2>/dev/null && service_running=true
  else
    docker ps --format '{{.Names}}' 2>/dev/null | grep -qx 'emby-in-one' && service_running=true
  fi
  if [[ "$service_running" != true ]]; then
    echo -e "${RED}[错误] 服务未运行，请先启动服务${NC}"
    return
  fi
  local port
  port=$(get_port)
  port=${port:-8096}
  local result
  result=$(curl -s --max-time 5 "http://127.0.0.1:${port}/Users/Public" 2>/dev/null)
  if [[ -z "$result" ]]; then
    echo -e "${RED}[错误] 无法连接服务${NC}"
    return
  fi
  print_line
  echo -e "  ${BOLD}可用用户列表${NC}"
  print_line
  echo "$result" | grep -o '"Name" *: *"[^"]*"' | sed 's/.*: *"//;s/"$//' | while read -r name; do
    echo -e "  ${GREEN}●${NC} $name"
  done
  print_line
}

do_user_add() {
  local service_running=false
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    systemctl is-active --quiet "${SERVICE_NAME}" 2>/dev/null && service_running=true
  else
    docker ps --format '{{.Names}}' 2>/dev/null | grep -qx 'emby-in-one' && service_running=true
  fi
  if [[ "$service_running" != true ]]; then
    echo -e "${RED}[错误] 服务未运行，请先启动服务${NC}"
    return
  fi
  echo ""
  read -e -rp "  请输入新用户名: " new_user
  if [[ -z "$new_user" ]]; then
    echo -e "${YELLOW}用户名不能为空，操作取消${NC}"
    return
  fi
  read -e -rsp "  请输入密码: " new_pass
  echo ""
  if [[ -z "$new_pass" ]]; then
    echo -e "${YELLOW}密码不能为空，操作取消${NC}"
    return
  fi

  # 获取管理员 token（优先从 tokens.json 读取，无需密码登录）
  local port token
  port=$(get_port)
  port=${port:-8096}
  token=$(get_admin_token)
  if [[ -z "$token" ]]; then
    echo -e "${RED}[错误] 未找到有效的管理员令牌，请先通过 Web 面板或 Emby 客户端以管理员身份登录一次${NC}"
    return
  fi

  local create_result
  # 密码经 stdin (--data @-) 传给 curl，避免出现在进程列表里
  create_result=$(curl -s --max-time 5 -X POST "http://127.0.0.1:${port}/admin/api/users" \
    -H 'Content-Type: application/json' \
    -H "X-Emby-Token: ${token}" \
    --data @- 2>/dev/null <<JSON
{"username":"$(json_escape "${new_user}")","password":"$(json_escape "${new_pass}")"}
JSON
)
  if echo "$create_result" | grep -q '"error"'; then
    local err
    err=$(echo "$create_result" | grep -o '"error" *: *"[^"]*"' | head -1 | sed 's/.*: *"//;s/"$//')
    echo -e "${RED}✘ 创建失败: ${err}${NC}"
  else
    echo -e "${GREEN}✔ 用户 ${new_user} 创建成功${NC}"
  fi
}

do_user_delete() {
  local service_running=false
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    systemctl is-active --quiet "${SERVICE_NAME}" 2>/dev/null && service_running=true
  else
    docker ps --format '{{.Names}}' 2>/dev/null | grep -qx 'emby-in-one' && service_running=true
  fi
  if [[ "$service_running" != true ]]; then
    echo -e "${RED}[错误] 服务未运行，请先启动服务${NC}"
    return
  fi
  echo ""
  read -e -rp "  请输入要删除的用户名: " del_user
  if [[ -z "$del_user" ]]; then
    echo -e "${YELLOW}用户名不能为空，操作取消${NC}"
    return
  fi

  # 获取管理员 token（优先从 tokens.json 读取，无需密码登录）
  local port token
  port=$(get_port)
  port=${port:-8096}
  token=$(get_admin_token)
  if [[ -z "$token" ]]; then
    echo -e "${RED}[错误] 未找到有效的管理员令牌，请先通过 Web 面板或 Emby 客户端以管理员身份登录一次${NC}"
    return
  fi

  # 获取用户列表查找 ID
  # 用户名用 grep -F 做字面匹配: 直接把用户输入拼进正则时，输入 `.*` 会匹配到别的用户。
  # 记录按 {...} 切分（该接口没有嵌套对象），再按用户名筛选，不依赖字段顺序。
  local users_result user_id
  users_result=$(curl -s --max-time 5 "http://127.0.0.1:${port}/admin/api/users" \
    -H "X-Emby-Token: ${token}" 2>/dev/null)
  user_id=$(echo "$users_result" \
    | grep -oE '\{[^{}]*"username":"[^"]*"[^{}]*\}' \
    | grep -F "\"username\":\"${del_user}\"" \
    | head -1 \
    | grep -oE '"id":"[^"]*"' \
    | head -1 \
    | sed 's/.*"id":"//;s/"$//')
  if [[ -z "$user_id" ]]; then
    echo -e "${RED}[错误] 未找到用户 ${del_user}（注意：不能删除管理员账号）${NC}"
    return
  fi

  read -e -rp "  确认删除用户 ${del_user}？(y/N): " confirm
  if [[ ! "$confirm" =~ ^[yY] ]]; then
    echo -e "${YELLOW}操作已取消${NC}"
    return
  fi

  local del_result
  del_result=$(curl -s --max-time 5 -X DELETE "http://127.0.0.1:${port}/admin/api/users/${user_id}" \
    -H "X-Emby-Token: ${token}" 2>/dev/null)
  if echo "$del_result" | grep -q '"success"'; then
    echo -e "${GREEN}✔ 用户 ${del_user} 已删除${NC}"
  else
    local err
    err=$(echo "$del_result" | grep -o '"error" *: *"[^"]*"' | head -1 | sed 's/.*: *"//;s/"$//')
    echo -e "${RED}✘ 删除失败: ${err:-未知错误}${NC}"
  fi
}

do_uninstall() {
  echo -e "${RED}${BOLD}⚠  即将卸载 Emby In One${NC}"
  echo ""
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    echo -e "  此操作将停止 systemd 服务并删除二进制文件。"
  else
    echo -e "  此操作将停止并删除容器和镜像。"
  fi
  echo ""

  read -e -rp "  确认卸载？(输入 yes 继续): " confirm
  if [[ "$confirm" != "yes" ]]; then
    echo -e "${YELLOW}操作已取消${NC}"
    return
  fi

  echo ""

  read -e -rp "  是否删除配置和数据？(y/N): " del_data

  echo ""
  if [[ "$DEPLOY_MODE" == "binary" ]]; then
    echo -e "${YELLOW}▶ 正在停止并禁用 systemd 服务...${NC}"
    systemctl stop "${SERVICE_NAME}" 2>/dev/null || true
    systemctl disable "${SERVICE_NAME}" 2>/dev/null || true
    rm -f "/etc/systemd/system/${SERVICE_NAME}.service"
    systemctl daemon-reload 2>/dev/null || true
    # 清理专用运行用户与用户组（release-install.sh 创建；Docker 部署不使用主机用户）
    if id -u eio &>/dev/null; then
      echo -e "${YELLOW}▶ 正在删除专用运行用户 eio...${NC}"
      userdel eio 2>/dev/null || true
    fi
    if getent group eio &>/dev/null; then
      groupdel eio 2>/dev/null || true
    fi
  else
    echo -e "${YELLOW}▶ 正在停止并删除容器和镜像...${NC}"
    cd "${PROJECT_DIR}" && compose_cmd down --rmi all 2>/dev/null
  fi

  if [[ "$del_data" =~ ^[yY] ]]; then
    echo -e "${YELLOW}▶ 正在删除所有数据和配置...${NC}"
    rm -rf "${PROJECT_DIR}"
  else
    echo -e "${YELLOW}▶ 保留 config/ data/ log/ 目录，删除其他文件...${NC}"
    find "${PROJECT_DIR}" -mindepth 1 -maxdepth 1 ! -name config ! -name data ! -name log -exec rm -rf {} +
  fi

  echo -e "${YELLOW}▶ 正在删除 CLI 工具...${NC}"
  rm -f /usr/local/bin/emby-in-one
  hash -d emby-in-one 2>/dev/null

  echo ""
  echo -e "${GREEN}✔ 卸载完成${NC}"
  if [[ ! "$del_data" =~ ^[yY] ]]; then
    echo -e "${DIM}  配置和数据已保留在 ${PROJECT_DIR}/config、${PROJECT_DIR}/data 和 ${PROJECT_DIR}/log${NC}"
  fi
  echo ""
  echo -e "${DIM}  提示: 如果当前 shell 仍能找到 emby-in-one 命令，请执行 hash -r 或重新打开终端${NC}"
  echo ""
  exit 0
}

# ── 主菜单 ──
show_menu() {
  echo ""
  echo -e "${BOLD}${BLUE}  ┌──────────────────────────────────────┐${NC}"
  echo -e "${BOLD}${BLUE}  │     Emby In One 管理菜单  ${DIM}v${VERSION}${NC}${BOLD}${BLUE}     │${NC}"
  echo -e "${BOLD}${BLUE}  └──────────────────────────────────────┘${NC}"
  echo ""
  echo -e "  ${BOLD}服务管理${NC}"
  echo -e "    ${GREEN}1${NC}) 启动服务          ${GREEN}2${NC}) 重启服务"
  echo -e "    ${GREEN}3${NC}) 关闭服务          ${GREEN}4${NC}) 在线更新（最新版）"
  echo ""
  echo -e "  ${BOLD}信息查看${NC}"
  echo -e "    ${CYAN}5${NC}) 查看服务状态      ${CYAN}6${NC}) 查看服务器 IP"
  echo ""
  echo -e "  ${BOLD}账号管理${NC}"
  echo -e "    ${MAGENTA}7${NC}) 查看管理员凭据    ${MAGENTA}8${NC}) 修改管理员密码"
  echo -e "    ${MAGENTA}9${NC}) 修改管理员账号"
  echo ""
  echo -e "  ${BOLD}多用户管理${NC}"
  echo -e "   ${MAGENTA}12${NC}) 查看用户列表     ${MAGENTA}13${NC}) 添加普通用户"
  echo -e "   ${MAGENTA}14${NC}) 删除普通用户"
  echo ""
  echo -e "  ${BOLD}系统维护${NC}"
  echo -e "   ${YELLOW}10${NC}) 查看日志         ${RED}11${NC}) 卸载 Emby In One"
  echo -e "   ${CYAN}15${NC}) 下载指定版本"
  echo ""
  echo -e "    ${DIM}0${NC}) 退出"
  echo ""
}

# ── 检查项目目录 ──
if [[ ! -d "${PROJECT_DIR}" ]]; then
  echo -e "${RED}[错误] 项目目录 ${PROJECT_DIR} 不存在${NC}"
  echo -e "${YELLOW}请先运行 install.sh 安装 Emby In One${NC}"
  exit 1
fi

# ── 主循环 ──
while true; do
  clear
  show_menu
  read -e -rp "请选择操作 [0-15]: " choice
  echo ""
  case $choice in
    1) do_start; pause_return ;;
    2) do_restart; pause_return ;;
    3) do_stop; pause_return ;;
    4) do_update; pause_return ;;
    5) do_status; pause_return ;;
    6) do_show_ip; pause_return ;;
    7) do_show_admin; pause_return ;;
    8) do_change_password; pause_return ;;
    9) do_change_username; pause_return ;;
    10) do_logs; pause_return ;;
    11) do_uninstall ;;
    12) do_user_list; pause_return ;;
    13) do_user_add; pause_return ;;
    14) do_user_delete; pause_return ;;
    15) do_update_custom; pause_return ;;
    0) clear; echo -e "${GREEN}再见！${NC}"; exit 0 ;;
    *) echo -e "${RED}无效选择，请重试${NC}"; pause_return ;;
  esac
done
