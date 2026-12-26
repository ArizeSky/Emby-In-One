#!/usr/bin/env bash

# ╔══════════════════════════════════════╗
# ║   Emby In One 管理菜单 V1.4.5-rc1    ║
# ╚══════════════════════════════════════╝

PROJECT_DIR="${EIO_PROJECT_DIR:-/opt/emby-in-one}"
VERSION="1.4.5-rc1"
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
# （Docker 部署随后交给 eio-docker.sh，本脚本其余部分只处理 binary 部署。）
if [[ "$EUID" -ne 0 ]]; then
  echo -e "${RED}[错误] 请使用 root 权限运行管理菜单 (sudo emby-in-one)${NC}"
  exit 1
fi

# ── 检查项目目录 ──
if [[ ! -d "${PROJECT_DIR}" ]]; then
  echo -e "${RED}[错误] 项目目录 ${PROJECT_DIR} 不存在${NC}"
  echo -e "${YELLOW}请先运行 install.sh 安装 Emby In One${NC}"
  exit 1
fi

# ── 检测部署方式：binary（systemd）或 docker ──
# 只凭明确证据判定，不再"不是 binary 就当 docker"：二进制部署的 unit 缺失或
# 二进制没有执行权限时，旧逻辑会把它误判成 Docker，报一条看不懂的英文错误。
detect_deploy_mode() {
  if [[ -f "${PROJECT_DIR}/.eio-deployment.json" ]]; then echo "docker"; return; fi
  # 注意: systemctl list-unit-files <unit> 在没有匹配项时同样返回 0，必须自己匹配输出。
  if [[ -x "${PROJECT_DIR}/emby-in-one" ]] \
    && systemctl list-unit-files --type=service 2>/dev/null | grep -q "^${SERVICE_NAME}\.service"; then
    echo "binary"; return
  fi
  if [[ -f "${PROJECT_DIR}/docker-compose.yml" ]]; then echo "docker"; return; fi
  echo "unknown"
}

DEPLOY_MODE=$(detect_deploy_mode)

# Docker 部署的全部生命周期由 eio-docker.sh 负责（备份、失败恢复、健康检查、
# 改密码与指定版本更新）；本脚本只服务 binary/systemd 部署。
if [[ "$DEPLOY_MODE" == docker ]]; then
  CLI_DIR="$(cd "$(dirname "$0")" && pwd)"
  MANAGER="$PROJECT_DIR/eio-docker.sh"
  [[ -f "$MANAGER" ]] || MANAGER="$CLI_DIR/eio-docker.sh"
  if [[ ! -f "$MANAGER" ]]; then
    echo -e "${RED}[错误] 检测到 Docker 部署，但未找到 Docker 管理脚本 eio-docker.sh${NC}" >&2
    echo -e "${YELLOW}请使用经过校验的新部署包重新安装；现有文件未做任何改动${NC}" >&2
    exit 1
  fi
  exec bash "$MANAGER" --project-dir "$PROJECT_DIR" "${@:-menu}"
fi

if [[ "$DEPLOY_MODE" != binary ]]; then
  echo -e "${RED}[错误] 无法识别 ${PROJECT_DIR} 中的部署方式${NC}" >&2
  echo -e "${YELLOW}二进制部署需要可执行的 ${PROJECT_DIR}/emby-in-one 和 systemd 服务 ${SERVICE_NAME}.service；${NC}" >&2
  echo -e "${YELLOW}Docker 部署需要 ${PROJECT_DIR}/.eio-deployment.json 或 docker-compose.yml${NC}" >&2
  exit 1
fi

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

# GitHub Release 标签统一使用一个大写 V，空输入仍表示未获取到版本。
normalize_release_tag() {
  [[ -n "$1" ]] || return 1
  printf 'V%s\n' "${1#[Vv]}"
}

running_version_tag() {
  local v=""
  if [[ -x "${PROJECT_DIR}/emby-in-one" ]]; then
    v=$("${PROJECT_DIR}/emby-in-one" --version 2>/dev/null | head -1 | tr -d '\r')
  fi
  if [[ -z "$v" || "$v" == "dev" ]]; then
    # 菜单展示可回退到脚本版本，自动更新必须确认实际运行版本。
    [[ "${1:-}" != --require-binary ]] || return 1
    v="${VERSION}"
  fi
  normalize_release_tag "$v"
}

latest_release_tag() {
  local tag=""
  tag=$(curl -sL --max-time 15 "https://api.github.com/repos/${GITHUB_REPO}/releases/latest" 2>/dev/null \
    | grep -o '"tag_name" *: *"[^"]*"' | head -1 | sed 's/.*: *"//;s/"$//')
  normalize_release_tag "$tag"
}

# ── 版本比较：$1 < $2 ──
# 忽略 V/v 前缀与 -rc1 等预发布后缀，按点分段数值比较（最多三段，缺段按 0）。
# 非小于返回 1，无法比较返回 2。先校验所有段，最多 18 位以免有符号整数溢出。
version_lt() {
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
  return 1
}

# ── 版本比较：$1 ≤ $2 ──
# 与 version_lt 同样的归一化规则；相等返回 0，大于返回 1，无法比较返回 2。
# 用于校验和兼容窗口判断（返回 2 时不进入免校验分支）。
version_le() {
  local rc=0
  version_lt "$2" "$1" || rc=$?
  case "$rc" in
    1) return 0 ;;
    0) return 1 ;;
    *) return 2 ;;
  esac
}

reset_password_via_cli() {
  local new_password="$1"
  # 密码经 stdin 传给内置 CLI（`--reset-password -`），不进进程列表、不进 shell 历史。
  # 注意: CLI 默认会探测本机配置端口上是否已有实例在跑并拒绝重置，
  # 因此调用方必须先停服务（见 do_change_password）。
  ( cd "${PROJECT_DIR}" && printf '%s' "$new_password" | ./emby-in-one --reset-password - )
}

# ── root 写入后还原属主 ──
# 本菜单以 root 运行，而服务以专用用户（见 systemd unit 的 User=）运行。
# root 重写 config/tokens/二进制后若不还原属主，服务重启即因读权限被拒而崩溃。
restore_ownership() {
  local owner=""
  if command -v systemctl >/dev/null 2>&1; then
    owner=$(systemctl show -p User --value "${SERVICE_NAME}" 2>/dev/null)
  fi
  # unit 未写 User= 时退回目录属主；root 属主（旧式 root 部署）无需还原
  if [[ -z "$owner" ]] && command -v stat >/dev/null 2>&1; then
    owner=$(stat -c '%U' "${PROJECT_DIR}" 2>/dev/null)
  fi
  if [[ -z "$owner" || "$owner" == "root" ]]; then
    return 0
  fi
  chown -R "${owner}:${owner}" "${PROJECT_DIR}" 2>/dev/null || true
}

# ── 服务是否在运行 ──
service_is_running() {
  systemctl is-active --quiet "${SERVICE_NAME}" 2>/dev/null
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
  if ! systemctl start "${SERVICE_NAME}"; then
    echo -e "${RED}✘ 启动失败，请查看: journalctl -u ${SERVICE_NAME} -n 50${NC}"
    return 1
  fi
  echo ""
  echo -e "${GREEN}✔ 服务已启动${NC}"
}

do_restart() {
  echo -e "${YELLOW}▶ 正在重启服务...${NC}"
  echo ""
  if ! systemctl restart "${SERVICE_NAME}"; then
    echo -e "${RED}✘ 重启失败，请查看: journalctl -u ${SERVICE_NAME} -n 50${NC}"
    return 1
  fi
  echo ""
  echo -e "${GREEN}✔ 服务已重启${NC}"
}

do_stop() {
  echo -e "${RED}▶ 正在关闭服务...${NC}"
  echo ""
  if ! systemctl stop "${SERVICE_NAME}"; then
    echo -e "${RED}✘ 关闭失败，请查看: systemctl status ${SERVICE_NAME}${NC}"
    return 1
  fi
  echo ""
  echo -e "${GREEN}✔ 服务已关闭${NC}"
}

# ── 用 Release 自带的 release-install.sh 安装指定版本 ──
# 选项 4 与选项 15 共用这一条路径：安装脚本负责下载与校验二进制、面板资产和
# CLI，并在服务启动失败或启动后很快退出时回滚，菜单不再维护第二套更新逻辑。
run_release_installer() {
  local target="$1"
  # release-install.sh 固定安装到 /opt/emby-in-one；目录不同时执行它会把新版本
  # 装到别处，而当前部署原样不动。
  if [[ "${PROJECT_DIR}" != "/opt/emby-in-one" ]]; then
    echo -e "${RED}✘ 在线更新只支持默认安装目录 /opt/emby-in-one（当前: ${PROJECT_DIR}）${NC}"
    echo -e "${DIM}  请手动下载 ${target} 的 Release 资产并按 README 更新${NC}"
    return 1
  fi
  echo -e "${CYAN}▶ 正在通过 release-install.sh 安装 ${target}...${NC}"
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
    echo -e "${RED}✘ 获取更新脚本失败（Release ${target} 不存在或未附带 release-install.sh）${NC}"
    return 1
  fi
  bash "${installer}" "${target}"
  local rc=$?
  rm -f "${tmp_script}"
  if [[ $rc -ne 0 ]]; then
    echo -e "${RED}✘ 更新脚本执行失败 (退出码 ${rc})，请查看上方输出${NC}"
    return 1
  fi
  echo ""
  echo -e "${GREEN}✔ 已更新到 ${target}${NC}"
}

do_update() {
  # 目标始终是"最新稳定版"（GitHub releases/latest 不含预发布）。
  # 更新前先做版本比较：禁止把更高的运行版本（如 rc1 预发布）降级成更低的稳定版。
  local current target
  if ! current=$(running_version_tag --require-binary); then
    echo -e "${RED}✘ 无法确认当前运行版本，已取消更新${NC}"
    echo -e "${DIM}  旧版本或本地编译的程序可能无法报告版本号；如需安装正式版请用菜单选项 [15] 指定版本${NC}"
    return 1
  fi
  if ! target=$(latest_release_tag) || [[ -z "$target" ]]; then
    echo -e "${RED}✘ 无法获取最新 Release 版本号，请检查网络（或改用菜单选项 [15] 指定版本）${NC}"
    return 1
  fi
  if [[ ! "$target" =~ ^V[0-9]{1,18}\.[0-9]{1,18}\.[0-9]{1,18}$ ]]; then
    echo -e "${RED}✘ 最新稳定版本号格式不正确，已取消更新${NC}"
    return 1
  fi
  if [[ "${target}" == "${current}" ]]; then
    echo -e "${GREEN}✔ 已是最新版本 ${target}，无需更新${NC}"
    return 0
  fi
  if version_lt "${target}" "${current}"; then
    echo -e "${YELLOW}⚠ 当前运行版本 ${current} 已高于最新稳定版 ${target}，已取消更新（不降级）${NC}"
    echo -e "${DIM}  预发布版本不会出现在最新稳定版里；如需安装其他版本请用菜单选项 [15]${NC}"
    return 1
  elif [[ $? -ne 1 ]]; then
    echo -e "${RED}✘ 无法比较版本号，已取消更新${NC}"
    return 1
  fi
  run_release_installer "${target}"
}

do_update_custom() {
  local current
  current=$(running_version_tag --require-binary) || current="未知（程序未报告版本）"
  echo -e "${CYAN}▶ 安装指定版本（Release 二进制）${NC}"
  echo ""
  echo -e "  当前版本: ${CYAN}${current}${NC}"
  echo -e "  ${DIM}输入 Release 版本号，例如 1.4.3 或 V1.4.4${NC}"
  echo ""
  read -e -rp "  请输入版本号: " ver_input
  if [[ -z "$ver_input" ]]; then
    echo -e "${YELLOW}版本号不能为空，操作取消${NC}"
    return
  fi
  # 版本号会拼进下载地址，只接受 Release tag 的形状（与 release-install.sh 一致）
  if [[ ! "$ver_input" =~ ^[Vv]?[0-9]{1,18}(\.[0-9]{1,18}){1,2}(-[0-9A-Za-z][0-9A-Za-z.-]*)?$ ]]; then
    echo -e "${RED}版本号格式不正确，例如 1.4.3 或 V1.4.4${NC}"
    return
  fi
  local target
  target=$(normalize_release_tag "$ver_input") || return 1

  echo ""
  echo -e "  将安装版本: ${GREEN}${target}${NC}"
  read -e -rp "  确认下载并安装？(y/N): " confirm
  if [[ ! "$confirm" =~ ^[yY] ]]; then
    echo -e "${YELLOW}操作已取消${NC}"
    return
  fi
  run_release_installer "${target}"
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

do_status() {
  echo -e "${CYAN}▶ 正在获取服务状态...${NC}"
  echo ""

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
  print_kv "运行版本" "$(running_version_tag)"
  print_kv "监听端口" "$port"
  [[ -n "$pid" && "$pid" != "0" ]] && print_kv "PID" "$pid"
  [[ -n "$mem" ]] && print_kv "内存占用" "$mem"
  print_kv "安装目录" "${PROJECT_DIR}"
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

# ── 改配置前停服务，返回停服前是否在运行（0=在运行）──
# 运行中的服务可能把内存里的旧配置回写，覆盖刚改的内容；改完按原状态恢复。
stop_for_config_change() {
  if service_is_running; then
    echo -e "${YELLOW}▶ 正在停止服务...${NC}"
    systemctl stop "${SERVICE_NAME}" >/dev/null 2>&1 || true
    return 0
  fi
  return 1
}

# 服务停服前在运行才重新启动；启动失败要说出来，不能照样报"完成"。
resume_after_config_change() {
  local was_running="$1" note="$2"
  if [[ "$was_running" != true ]]; then
    echo -e "${DIM}  服务此前未在运行，不自动启动；${note}${NC}"
    return 0
  fi
  echo -e "${YELLOW}▶ 正在启动服务...${NC}"
  if ! systemctl start "${SERVICE_NAME}" >/dev/null 2>&1; then
    echo -e "${RED}✘ 服务启动失败，请查看: journalctl -u ${SERVICE_NAME} -n 50${NC}"
    return 1
  fi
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
  local was_running=false
  stop_for_config_change && was_running=true
  local config="${PROJECT_DIR}/config/config.yaml"
  if ! awk -v val="$new_username" '/^  username:/{print "  username: \x27" val "\x27"; next}1' "${config}" > "${config}.tmp" \
    || ! mv "${config}.tmp" "${config}"; then
    rm -f "${config}.tmp"
    echo -e "${RED}✘ 写入配置失败，用户名未修改${NC}"
    resume_after_config_change "$was_running" ""
    return 1
  fi
  chmod 600 "${config}" 2>/dev/null || true
  # awk+mv 以 root 重写了 config.yaml，必须把属主还原给服务用户
  restore_ownership
  echo ""
  echo -e "${GREEN}✔ 用户名已修改为: ${new_username}${NC}"
  resume_after_config_change "$was_running" "下次启动时新用户名生效" || return 1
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
  # 所以先停服务，重置后按停服前的状态恢复（此前没在运行就不擅自启动）。
  local was_running=false failed=false
  stop_for_config_change && was_running=true
  echo -e "${YELLOW}▶ 正在调用内置 reset-password CLI...${NC}"
  if reset_password_via_cli "$new_password"; then
    echo ""
    echo -e "${GREEN}✔ 密码已修改${NC}"
  else
    failed=true
    echo ""
    echo -e "${RED}✘ 密码重置失败${NC}"
    echo -e "${DIM}  若因服务仍在运行而失败，可停服后加 --force 重试: ./emby-in-one --reset-password - --force${NC}"
  fi
  unset new_password
  # 无论成败都还原属主: 旧版二进制以 root 重写 config/tokens 后不会自己恢复属主，
  # 不还原的话服务一启动就因 permission denied 崩溃循环
  restore_ownership
  resume_after_config_change "$was_running" "下次启动时新密码生效" || return 1
  [[ "$failed" == true ]] && return 1
  echo -e "${GREEN}✔ 完成${NC}"
}

do_logs() {
  echo -e "${CYAN}显示最近 50 条日志 (Ctrl+C 退出):${NC}"
  echo ""
  journalctl -u "${SERVICE_NAME}" -f -n 50
}

# ── 调用本机管理接口 ──
# 正文写入 ADMIN_API_BODY，HTTP 状态码写入 ADMIN_API_STATUS（连接失败为 000）。
# 必须直接调用、不能放进 $(...)：子 shell 里设置的变量传不回来。
# 只看正文里有没有 "error" 会把连接失败、超时和空响应当成成功。
ADMIN_API_STATUS=""
ADMIN_API_BODY=""
admin_api() {
  local method="$1" path="$2" token="$3" port raw
  port=$(get_port)
  port=${port:-8096}
  if [[ "$method" == POST ]]; then
    raw=$(curl -s --max-time 5 -w '\n%{http_code}' -X POST "http://127.0.0.1:${port}${path}" \
      -H 'Content-Type: application/json' -H "X-Emby-Token: ${token}" --data @- 2>/dev/null)
  else
    raw=$(curl -s --max-time 5 -w '\n%{http_code}' -X "$method" "http://127.0.0.1:${port}${path}" \
      -H "X-Emby-Token: ${token}" 2>/dev/null)
  fi
  ADMIN_API_STATUS="${raw##*$'\n'}"
  [[ "$ADMIN_API_STATUS" =~ ^[0-9]{3}$ ]] || ADMIN_API_STATUS="000"
  ADMIN_API_BODY="${raw%$'\n'*}"
  [[ "$raw" == *$'\n'* ]] || ADMIN_API_BODY=""
}

# 失败原因：优先用接口返回的 error 文案，否则按状态码说明
admin_api_error() {
  local body="$1" err
  err=$(printf '%s' "$body" | grep -o '"error" *: *"[^"]*"' | head -1 | sed 's/.*: *"//;s/"$//')
  if [[ -n "$err" ]]; then printf '%s' "$err"
  elif [[ "$ADMIN_API_STATUS" == 000 ]]; then printf '无法连接服务'
  elif [[ "$ADMIN_API_STATUS" == 401 || "$ADMIN_API_STATUS" == 403 ]]; then printf '管理员令牌无效或已失效（HTTP %s），请重新以管理员身份登录一次' "$ADMIN_API_STATUS"
  else printf 'HTTP %s' "$ADMIN_API_STATUS"
  fi
}

require_running_service() {
  if ! service_is_running; then
    echo -e "${RED}[错误] 服务未运行，请先启动服务${NC}"
    return 1
  fi
}

require_admin_token() {
  ADMIN_TOKEN=$(get_admin_token)
  if [[ -z "$ADMIN_TOKEN" ]]; then
    echo -e "${RED}[错误] 未找到有效的管理员令牌，请先通过 Web 面板或 Emby 客户端以管理员身份登录一次${NC}"
    return 1
  fi
}

do_user_list() {
  echo -e "${CYAN}▶ 正在获取用户列表...${NC}"
  echo ""
  require_running_service || return
  local port result
  port=$(get_port)
  port=${port:-8096}
  result=$(curl -s --max-time 5 "http://127.0.0.1:${port}/Users/Public" 2>/dev/null)
  if [[ -z "$result" ]]; then
    echo -e "${RED}[错误] 无法连接服务${NC}"
    return
  fi
  print_line
  echo -e "  ${BOLD}可用用户列表${NC}  ${DIM}(已禁用的用户不显示)${NC}"
  print_line
  echo "$result" | grep -o '"Name" *: *"[^"]*"' | sed 's/.*: *"//;s/"$//' | while read -r name; do
    echo -e "  ${GREEN}●${NC} $name"
  done
  print_line
}

do_user_add() {
  require_running_service || return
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
  # json_escape 只处理反斜杠和引号；控制字符（如 Tab）会写出非法 JSON，直接拒绝
  if [[ "$new_user" == *[[:cntrl:]]* || "$new_pass" == *[[:cntrl:]]* ]]; then
    echo -e "${RED}用户名和密码不能包含控制字符${NC}"
    return
  fi

  # 管理员 token 从 tokens.json 读取，无需密码登录
  require_admin_token || return
  # 密码经 stdin (--data @-) 传给 curl，避免出现在进程列表里
  admin_api POST /admin/api/users "$ADMIN_TOKEN" <<JSON
{"username":"$(json_escape "${new_user}")","password":"$(json_escape "${new_pass}")"}
JSON
  unset new_pass
  if [[ "$ADMIN_API_STATUS" == 2* ]] && ! printf '%s' "$ADMIN_API_BODY" | grep -q '"error"'; then
    echo -e "${GREEN}✔ 用户 ${new_user} 创建成功${NC}"
  else
    echo -e "${RED}✘ 创建失败: $(admin_api_error "$ADMIN_API_BODY")${NC}"
    return 1
  fi
}

do_user_delete() {
  require_running_service || return
  echo ""
  read -e -rp "  请输入要删除的用户名: " del_user
  if [[ -z "$del_user" ]]; then
    echo -e "${YELLOW}用户名不能为空，操作取消${NC}"
    return
  fi

  require_admin_token || return

  # 获取用户列表查找 ID
  # 用户名用 grep -F 做字面匹配: 直接把用户输入拼进正则时，输入 `.*` 会匹配到别的用户。
  # 记录按 {...} 切分（该接口没有嵌套对象），再按用户名筛选，不依赖字段顺序。
  local users_result user_id
  admin_api GET /admin/api/users "$ADMIN_TOKEN"
  users_result="$ADMIN_API_BODY"
  if [[ "$ADMIN_API_STATUS" != 2* ]]; then
    echo -e "${RED}✘ 获取用户列表失败: $(admin_api_error "$users_result")${NC}"
    return 1
  fi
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

  admin_api DELETE "/admin/api/users/${user_id}" "$ADMIN_TOKEN"
  local del_result="$ADMIN_API_BODY"
  if [[ "$ADMIN_API_STATUS" == 2* ]] && printf '%s' "$del_result" | grep -q '"success"'; then
    echo -e "${GREEN}✔ 用户 ${del_user} 已删除${NC}"
  else
    echo -e "${RED}✘ 删除失败: $(admin_api_error "$del_result")${NC}"
    return 1
  fi
}

# ── 卸载前的目录保护 ──
# PROJECT_DIR 可由 EIO_PROJECT_DIR 覆盖；误设成 / 或系统目录时 rm -rf 的后果不可挽回。
safe_project_dir() {
  local resolved
  resolved=$(realpath -m "${PROJECT_DIR}" 2>/dev/null) || return 1
  case "$resolved" in
    ""|/|/bin|/boot|/dev|/etc|/home|/lib|/lib32|/lib64|/media|/mnt|/opt|/proc|/root|/run|/sbin|/srv|/sys|/tmp|/usr|/usr/*bin|/usr/lib*|/usr/local|/var|/var/lib)
      return 1 ;;
  esac
  # 只删真正的安装目录：必须有本程序的二进制或配置
  [[ -e "${resolved}/emby-in-one" || -e "${resolved}/config/config.yaml" ]]
}

# 只删除 release-install.sh 创建并写了备注的运行账户。没有备注的可能是用户自己的，
# 也可能是 V1.4.4 及更早版本创建的，无法区分，保留并给出命令。
# unit 的 User= 可能被改成别的系统账户，不能据此删除。
remove_service_account() {
  local entry
  entry=$(getent passwd eio) || return 0
  if [[ "$(cut -d: -f5 <<< "$entry")" != "Emby In One service" ]]; then
    echo -e "${YELLOW}▶ 保留系统账户 eio：无法确认它由本程序创建。确认不再使用后可执行: userdel eio${NC}"
    return 0
  fi
  echo -e "${YELLOW}▶ 正在删除专用运行用户 eio...${NC}"
  if ! userdel eio 2>/dev/null; then
    echo -e "${YELLOW}  未能删除，可稍后手动执行: userdel eio${NC}"
    return 0
  fi
  # 多数系统的 userdel 已连带删除同名组
  if getent group eio &>/dev/null; then groupdel eio 2>/dev/null || true; fi
}

do_uninstall() {
  echo -e "${RED}${BOLD}⚠  即将卸载 Emby In One${NC}"
  echo ""
  if ! safe_project_dir; then
    echo -e "${RED}[错误] ${PROJECT_DIR} 不像 Emby In One 的安装目录，拒绝卸载以免误删${NC}"
    return 1
  fi
  echo -e "  此操作将停止 systemd 服务并删除二进制文件。"
  echo ""

  read -e -rp "  确认卸载？(输入 yes 继续): " confirm
  if [[ "$confirm" != "yes" ]]; then
    echo -e "${YELLOW}操作已取消${NC}"
    return
  fi

  echo ""

  read -e -rp "  是否删除配置和数据？(y/N): " del_data

  echo ""
  echo -e "${YELLOW}▶ 正在停止并禁用 systemd 服务...${NC}"
  systemctl stop "${SERVICE_NAME}" 2>/dev/null || true
  systemctl disable "${SERVICE_NAME}" 2>/dev/null || true
  rm -f "/etc/systemd/system/${SERVICE_NAME}.service"
  systemctl daemon-reload 2>/dev/null || true
  remove_service_account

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
