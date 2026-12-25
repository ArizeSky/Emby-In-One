#!/usr/bin/env bash
# Explicit Docker deployment. No source/eval of state, no registry credentials.
set -Eeuo pipefail
umask 077
SELF_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
PROJECT_DIR=${EIO_PROJECT_DIR:-/opt/emby-in-one}
ACTION='' REQUEST_MODE='' REQUEST_IMAGE='' SOURCE_DIR='' REQUEST_VERSION=dev
# Provenance of the source tree being built. Only a checksum-verified Release
# archive or a clean Git worktree whose HEAD is exactly tagged may be recorded
# as a formal release version; anything else is an explicit dev/test build.
SOURCE_PROVENANCE='unknown' VERIFIED_RELEASE_DIR='' UPDATE_TMP=''
PORT=8096 BIND=127.0.0.1 PROJECT='' COMPOSE='' MODE='' IMAGE='' IMAGE_ID='' VERSION='' INPUT='' RECOVERY='' MANAGED=true
SERVICE=emby-in-one
usage() {
  cat <<'EOF'
Usage: bash eio-docker.sh [options] ACTION [options]
Actions: install, update, status, start, stop, restart, logs, reset-password,
         update-stable, adopt, uninstall, menu
Options: --project-dir ABSOLUTE_DIR --mode source|image --image TAG_OR_DIGEST
         --source-dir VERIFIED_DIRECTORY --version dev|test-SHA|vSEMVER
         --port HOST_PORT --bind 127.0.0.1|0.0.0.0 --project-name NAME
         --compose-file FILE (adopt only)
Image installs/updates require an explicit non-latest reference and pin its digest.
Source updates require a verified local source directory and never pull an app image.
Initial password is saved in .eio-initial-password (root-only), never printed.
EOF
}
fail(){ printf 'eio-docker: %s\n' "$*" >&2; exit 1; }
while (($#)); do
  case "$1" in
    --project-dir|--mode|--image|--source-dir|--version|--port|--bind|--project-name|--compose-file)
      (($# >= 2)) || fail "missing value for $1"
      case "$1" in
        --project-dir) PROJECT_DIR=$2;; --mode) REQUEST_MODE=$2;; --image) REQUEST_IMAGE=$2;;
        --source-dir) SOURCE_DIR=$2;; --version) REQUEST_VERSION=$2;; --port) PORT=$2;;
        --bind) BIND=$2;; --project-name) PROJECT=$2;; --compose-file) COMPOSE=$2;;
      esac; shift 2;;
    --help|-h) usage; exit 0;;
    install|update|status|start|stop|restart|logs|reset-password|update-stable|adopt|uninstall|menu|change-username)
      [[ -z "$ACTION" ]] || fail 'multiple actions'; ACTION=$1; shift;;
    *) fail "unknown argument: $1";;
  esac
done
[[ -n "$ACTION" ]] || { usage; exit 2; }
[[ "$EUID" == 0 ]] || fail 'root required for protected configuration and backups'
# Capture sensitive stdin before Compose preflight can touch the inherited stream.
PASSWORD_INPUT=''
if [[ "$ACTION" == reset-password || "$ACTION" == change-username ]]; then PASSWORD_INPUT=$(cat); fi
for tool in docker python3 curl flock tar sha256sum; do command -v "$tool" >/dev/null || fail "$tool is required"; done
[[ "$PROJECT_DIR" == /* && "$PROJECT_DIR" != / && "$PROJECT_DIR" != *$'\n'* ]] || fail 'unsafe project directory'
mkdir -p "$PROJECT_DIR"
PROJECT_DIR=$(cd "$PROJECT_DIR" && pwd -P)
STATE="$PROJECT_DIR/.eio-deployment.json"
exec 9>"$PROJECT_DIR/.eio-operation.lock"
flock -n 9 || fail 'another project operation is active'
compose(){
  if docker compose version >/dev/null 2>&1; then docker compose "$@"
  elif command -v docker-compose >/dev/null; then docker-compose "$@"
  else fail 'Docker Compose required'; fi
}
dc(){ EIO_IMAGE="$IMAGE" EIO_HTTP_PORT="$PORT" EIO_BIND_ADDRESS="$BIND" compose --project-directory "$PROJECT_DIR" -p "$PROJECT" -f "$COMPOSE" "$@"; }
cid(){ dc ps --all -q "$SERVICE"; }
is_running(){ [[ -n "${1:-}" && "$(docker inspect -f '{{.State.Running}}' "$1")" == true ]]; }
state_load(){
  local fields
  fields=$(python3 - "$STATE" "$PROJECT_DIR" <<'PY'
import json,sys,re,os
s=json.load(open(sys.argv[1])); keys=['mode','project','compose','image','image_id','version','input','port','bind','recovery','managed']
if set(s)!=set(keys) or s['mode'] not in ['source','image']: raise SystemExit('invalid deployment state')
if not re.fullmatch(r'[a-z0-9][a-z0-9_-]*',s['project']): raise SystemExit('invalid project')
if os.path.dirname(os.path.realpath(s['compose']))!=sys.argv[2]: raise SystemExit('compose must be in deployment directory')
if not re.fullmatch(r'sha256:[0-9a-f]{64}',s['image_id']): raise SystemExit('invalid image identity')
if not (str(s['port']).isdigit() and 0<int(s['port'])<65536): raise SystemExit('invalid port')
if s['bind'] not in ['127.0.0.1','0.0.0.0']: raise SystemExit('invalid bind')
for k in keys:
 v=str(s[k]);
 if '\n' in v or '\r' in v: raise SystemExit('invalid state value')
 print(v if v else '-')
PY
) || fail 'deployment state is invalid (never executed)'
  local a; mapfile -t a <<< "$fields"
  MODE=${a[0]} PROJECT=${a[1]} COMPOSE=${a[2]} IMAGE=${a[3]} IMAGE_ID=${a[4]} VERSION=${a[5]} INPUT=${a[6]} PORT=${a[7]} BIND=${a[8]} RECOVERY=${a[9]} MANAGED=${a[10]}
  [[ "$RECOVERY" != - ]] || RECOVERY=''
}
state_write(){
  python3 - "$STATE" "$MODE" "$PROJECT" "$COMPOSE" "$IMAGE" "$IMAGE_ID" "$VERSION" "$INPUT" "$PORT" "$BIND" "$RECOVERY" "$MANAGED" <<'PY'
import json,sys,os
p=sys.argv[1]; keys=['mode','project','compose','image','image_id','version','input','port','bind','recovery','managed']
t=p+'.tmp'; fd=os.open(t,os.O_WRONLY|os.O_CREAT|os.O_TRUNC,0o600)
with os.fdopen(fd,'w') as f: json.dump(dict(zip(keys,sys.argv[2:])),f,indent=2); f.write('\n'); f.flush(); os.fsync(f.fileno())
os.replace(t,p)
PY
}
validate_context(){
  [[ -f "$COMPOSE" && ! -L "$COMPOSE" ]] || fail 'missing/unsafe Compose file'
  dc config --format json | python3 -c '
import json,sys,os
c=json.load(sys.stdin); p=sys.argv[1]; s=c["services"]
if set(s)!={"emby-in-one"}: raise SystemExit("only a single managed service is supported")
x=s["emby-in-one"]
if str(x.get("user"))!="1000:1000": raise SystemExit("UID must be 1000:1000")
v=x.get("volumes",[])
if len(v)!=2 or {z.get("target") for z in v}!={"/app/config","/app/data"}: raise SystemExit("nonstandard mounts: automatic operation refused")
for z in v:
 if z.get("type")!="bind" or os.path.realpath(z["source"])!=os.path.join(p,z["target"].split("/")[-1]) or z.get("read_only",False): raise SystemExit("nonstandard/shared mount")
if x.get("image")!=sys.argv[2] and not (sys.argv[3]=="false" and "build" in x and not x.get("image")): raise SystemExit("state and Compose image disagree")
if "build" in x and sys.argv[3]=="true": raise SystemExit("managed runtime must not build implicitly")
' "$PROJECT_DIR" "$IMAGE" "$MANAGED" || fail 'Compose/state cross-check failed'
  [[ ! -L "$PROJECT_DIR/config" && ! -L "$PROJECT_DIR/data" ]] || fail 'symlink data directories unsupported'
  if grep -Eq '^[[:space:]]*dataDir:' "$PROJECT_DIR/config/config.yaml"; then
    grep -Eq '^[[:space:]]*dataDir:[[:space:]]*["\x27]?(/app/data|data)["\x27]?[[:space:]]*$' "$PROJECT_DIR/config/config.yaml" || fail 'external dataDir is not managed'
  fi
}
check_writers(){
  local allowed=${1:-} id source ids
  if command -v systemctl >/dev/null 2>&1 && systemctl is-active --quiet emby-in-one.service 2>/dev/null; then
    [[ "$(systemctl show -p WorkingDirectory --value emby-in-one.service)" != "$PROJECT_DIR" ]] || fail 'systemd instance writes this deployment'
  fi
  [[ ! -L "$PROJECT_DIR/config/config.yaml" ]] || fail 'symlink config file unsupported'
  ids=$(docker ps --no-trunc -q) || fail 'cannot verify running container writers'
  while read -r id; do
    [[ -n "$id" && "$id" != "$allowed" ]] || continue
    docker inspect "$id" | python3 -c 'import json,sys,os;x=json.load(sys.stdin)[0];p=sys.argv[1];targets=[p+"/config",p+"/data"];assert all(not z.get("RW",False) or not any(os.path.commonpath([os.path.realpath(z["Source"]),t]) in [os.path.realpath(z["Source"]),t] for t in targets) for z in x["Mounts"] if z.get("Type")=="bind"),"another container writes overlapping data"' "$PROJECT_DIR" || fail 'cannot exclude another writer to deployment data'
  done <<< "$ids"
}
stop_checked(){
  local id status
  id=$(cid) || return 1
  [[ -n "$id" ]] || return 0
  [[ "$id" != *$'\n'* ]] || return 1
  dc stop -t 60 "$SERVICE" >/dev/null || return 1
  status=$(docker inspect -f '{{.State.Status}}' "$id") || return 1
  [[ "$status" == exited || "$status" == created ]]
}
health(){
  local id i actual
  id=$(cid); [[ -n "$id" && "$id" != *$'\n'* ]] || return 1
  for ((i=0;i<${EIO_HEALTH_ATTEMPTS:-45};i++)); do
    if is_running "$id" && curl -fsS --max-time 2 "http://127.0.0.1:$PORT/System/Info/Public" >/dev/null 2>&1; then
      actual=$(docker exec "$id" /app/emby-in-one --version 2>/dev/null || true)
      if [[ "$actual" == "$VERSION" && "$(docker inspect -f '{{.Image}}' "$id")" == "$IMAGE_ID" && "$(docker inspect -f '{{.Config.User}}' "$id")" == 1000:1000 ]]; then
        docker inspect "$id" | python3 -c 'import json,sys,os;x=json.load(sys.stdin)[0];p=sys.argv[1];m=x["Mounts"];assert len(m)==2 and {z["Destination"] for z in m}=={"/app/config","/app/data"};assert all(z["Type"]=="bind" and z["RW"] and os.path.realpath(z["Source"])==os.path.join(p,z["Destination"].split("/")[-1]) for z in m)' "$PROJECT_DIR" || return 1
        return 0
      fi
    fi
    sleep 2
  done
  return 1
}
prepare_image(){
  local req=$1
  [[ "$req" =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/@-]*$ && ( "$req" == *@sha256:* || "$req" == *:* ) && "$req" != *:latest ]] || fail 'explicit image tag/digest required; latest is not accepted'
  docker pull "$req" || fail 'pull failed; old deployment untouched (no source fallback)'
  TARGET_IMAGE=$(docker image inspect "$req" --format '{{json .RepoDigests}}' | python3 -c 'import json,sys; a=json.load(sys.stdin); repo=sys.argv[1].split("@")[0]; repo=repo[:repo.rfind(":")] if ":" in repo.split("/")[-1] else repo; matches=[x for x in a or [] if x.split("@")[0]==repo]; print(matches[0] if len(matches)==1 else "")' "$req")
  [[ "$TARGET_IMAGE" == *@sha256:* ]] || fail 'registry did not supply an unambiguous immutable digest'
  TARGET_ID=$(docker image inspect -f '{{.Id}}' "$TARGET_IMAGE")
  TARGET_VERSION=$(docker run --rm --entrypoint /app/emby-in-one "$TARGET_IMAGE" --version) || fail 'target cannot execute on this architecture'
  [[ -n "$TARGET_VERSION" && "$TARGET_VERSION" != *$'\n'* ]] || fail 'invalid target version'
}
# Classify where the source tree came from. This is process-internal state set
# only after the corresponding verification succeeded; it is never accepted from
# the command line, so a caller cannot claim a Release identity for arbitrary
# files:
#   verified-release  extracted from the checksum-verified Release source archive
#   git-tag           Git worktree whose HEAD carries an exact tag
#   unknown           anything else (no .git, untagged/dirty tree, user path)
source_provenance(){
  local dir="${SOURCE_DIR:-}"
  SOURCE_PROVENANCE='unknown'
  [[ -n "$dir" ]] || return 0
  if [[ -n "$VERIFIED_RELEASE_DIR" ]]; then
    if [[ "$(readlink -m -- "$dir" 2>/dev/null)" == "$(readlink -m -- "$VERIFIED_RELEASE_DIR" 2>/dev/null)" ]]; then
      SOURCE_PROVENANCE='verified-release'
      return 0
    fi
  fi
  if git -C "$dir" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    if git -C "$dir" describe --tags --exact-match HEAD >/dev/null 2>&1; then
      SOURCE_PROVENANCE='git-tag'
    fi
  fi
  return 0
}

prepare_source(){
  [[ -n "$SOURCE_DIR" && -f "$SOURCE_DIR/Dockerfile" && -f "$SOURCE_DIR/go.mod" ]] || fail 'source mode requires a trusted complete source directory'
  local revision=unknown actual
  source_provenance
  case "$SOURCE_PROVENANCE" in
    verified-release)
      # The archive was checksum-verified against the Release asset; its formal
      # version is the tag it was downloaded for. Recording it here is what makes
      # the next stable update see a known current version.
      [[ "$REQUEST_VERSION" =~ ^[vV][0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$ ]] || fail 'verified Release archive requires its formal release version'
      revision=${REQUEST_VERSION}
      ;;
    git-tag)
      revision=$(git -C "$SOURCE_DIR" rev-parse HEAD) || fail 'cannot read verified source revision'
      if [[ "$REQUEST_VERSION" == v* || "$REQUEST_VERSION" == V* ]]; then
        actual=$(git -C "$SOURCE_DIR" describe --tags --exact-match HEAD) || fail 'release version requires exact Git tag'
        [[ "${actual#[Vv]}" == "${REQUEST_VERSION#[Vv]}" ]] || fail 'source version/tag mismatch'
        [[ -z "$(git -C "$SOURCE_DIR" status --porcelain --untracked-files=no)" ]] || fail 'release source must be clean'
      fi
      ;;
    *)
      # Untrusted source: it may still be a development build with an explicit
      # dev/test identity, but a formal release version would be a claim this
      # tree cannot back up.
      if git -C "$SOURCE_DIR" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
        revision=$(git -C "$SOURCE_DIR" rev-parse HEAD) || revision=unknown
        if [[ "$REQUEST_VERSION" == v* || "$REQUEST_VERSION" == V* ]]; then
          fail 'source identity unverified: release version requires an exact Git tag or the checksum-verified Release archive'
        fi
      elif [[ "$REQUEST_VERSION" != dev && "$REQUEST_VERSION" != test-* ]]; then
        fail 'unverified source must use dev/test identity'
      fi
      ;;
  esac
  [[ "$REQUEST_VERSION" =~ ^(dev|test-[a-zA-Z0-9.-]+|[vV][0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?)$ ]] || fail 'invalid version'
  TARGET_VERSION=${REQUEST_VERSION/#V/v}
  TARGET_IMAGE="eio-source:${PROJECT}-$(date +%s)-$$"
  docker build --build-arg "VERSION=$TARGET_VERSION" --build-arg "REVISION=$revision" -t "$TARGET_IMAGE" "$SOURCE_DIR" || fail 'source build failed; old deployment untouched'
  TARGET_ID=$(docker image inspect -f '{{.Id}}' "$TARGET_IMAGE") || fail 'source image identity unavailable'
}

write_compose(){
  local tpl="$SELF_DIR/docker-compose.image.yml"
  [[ -f "$tpl" ]] || fail 'trusted image Compose template missing'
  if [[ -e "$COMPOSE" ]]; then cmp -s "$tpl" "$COMPOSE" || fail 'existing custom managed Compose retained; review manually'; else cp "$tpl" "$COMPOSE"; fi
}
init_config(){
  mkdir -p "$PROJECT_DIR/config" "$PROJECT_DIR/data"
  if [[ ! -f "$PROJECT_DIR/config/config.yaml" ]]; then
    local pass; pass=$(head -c 32 /dev/urandom | base64 | tr -d '\n')
    printf '%s\n' "$pass" > "$PROJECT_DIR/.eio-initial-password"
    printf 'server:\n  port: 8096\n  name: Emby-In-One\nadmin:\n  username: admin\n  password: "%s"\nplayback:\n  mode: proxy\nproxies: []\nupstream: []\n' "$pass" > "$PROJECT_DIR/config/config.yaml"
    unset pass
  fi
  chmod 700 "$PROJECT_DIR/config" "$PROJECT_DIR/data"; chmod 600 "$PROJECT_DIR/config/config.yaml"
  chown -R 1000:1000 "$PROJECT_DIR/config" "$PROJECT_DIR/data"
}
backup(){
  local needed free
  needed=$(du -sk "$PROJECT_DIR/config" "$PROJECT_DIR/data" | awk '{s+=$1}END{print s*2+102400}')
  free=$(df -Pk "$PROJECT_DIR" | awk 'END{print $4}')
  (( free > needed )) || return 1
  BACKUP="$PROJECT_DIR/.eio-recovery-$(date -u +%Y%m%dT%H%M%SZ)-$$"
  mkdir -m 700 "$BACKUP" || return 1
  cp -p "$STATE" "$BACKUP/state.json" || return 1
  cp -p "$COMPOSE" "$BACKUP/compose.yml" || return 1
  tar -cpf "$BACKUP/data.tar" -C "$PROJECT_DIR" config data || return 1
  tar -tf "$BACKUP/data.tar" >/dev/null || return 1
  ROLLBACK_TAG="eio-rollback:${PROJECT}-$(date +%s)-$$"
  docker tag "$IMAGE_ID" "$ROLLBACK_TAG" || return 1
}
SWITCHING=false BACKUP='' OLD_RUNNING=false ROLLBACK_TAG=''
restore(){
  SWITCHING=false
  printf 'Deployment failed; restoring paired pre-upgrade image/config/data snapshot.\n' >&2 || true
  stop_checked || { printf 'Cannot stop failed target. Do NOT restore over a writer. Evidence: %s\n' "$BACKUP" >&2 || true; return 1; }
  mkdir -m 700 "$BACKUP/failed" || return 1
  mv "$PROJECT_DIR/config" "$PROJECT_DIR/data" "$BACKUP/failed/" || return 1
  cp -p "$STATE" "$BACKUP/failed/state.json" || true
  tar -xpf "$BACKUP/data.tar" -C "$PROJECT_DIR" || return 1
  cp -p "$BACKUP/state.json" "$STATE" || return 1
  state_load || return 1
  cp -p "$BACKUP/compose.yml" "$COMPOSE" || return 1
  docker image inspect "$IMAGE_ID" >/dev/null || return 1
  dc up -d --no-build --pull never "$SERVICE" >/dev/null || return 1
  health || return 1
  if [[ "$OLD_RUNNING" == false ]]; then stop_checked || return 1; fi
  printf 'Rollback verified; failed-stage evidence: %s\n' "$BACKUP" >&2 || true
}
recover_deployment(){
  if [[ "$SWITCHING" == backup ]]; then
    # The original files are still live until the snapshot is complete.
    dc start "$SERVICE" >/dev/null && health
  else
    restore
  fi
}
on_exit(){
  local code=$?
  trap - EXIT
  trap '' HUP INT TERM PIPE
  set +e
  if [[ "$SWITCHING" == true || ( "$SWITCHING" == backup && "$OLD_RUNNING" == true ) ]]; then
    # Drain both streams in the parent, even if the terminal has gone away.
    # Keep only a fixed result on disk. Compose diagnostics can contain secrets.
    local diagnostics result
    if diagnostics=$(recover_deployment 2>&1); then
      result='Recovery verified'
    else
      code=1
      result='ROLLBACK FAILED'
      if [[ "$SWITCHING" == backup ]]; then result='Old service did not recover health.'; fi
    fi
    if [[ -n "$BACKUP" && -d "$BACKUP" && ! -L "$BACKUP" ]]; then
      (umask 077; set -C; printf '%s: %s\n' "$SWITCHING" "$result" > "$BACKUP/recovery.log") 2>/dev/null || true
    fi
    if [[ -n "$diagnostics" ]]; then printf '%s\n' "$diagnostics" >&2 || true; fi
    if [[ "$result" != 'Recovery verified' ]]; then
      printf '%s Preserve evidence at %s\n' "$result" "${BACKUP:-${PROJECT_DIR:-.}}" >&2 || true
    fi
  fi
  if [[ -n "$UPDATE_TMP" ]]; then rm -rf "$UPDATE_TMP" 2>/dev/null || true; fi
  exit "$code"
}
trap on_exit EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 141' PIPE
if [[ -f "$STATE" ]]; then state_load; fi
[[ -n "$PROJECT" ]] || PROJECT="$(basename "$PROJECT_DIR" | tr '[:upper:]_' '[:lower:]-')"
[[ "$PROJECT" =~ ^[a-z0-9][a-z0-9_-]*$ ]] || fail 'invalid Compose project name'
[[ "$PORT" =~ ^[0-9]{1,5}$ ]] && ((10#$PORT>0 && 10#$PORT<65536)) || fail 'invalid port'
[[ "$BIND" == 127.0.0.1 || "$BIND" == 0.0.0.0 ]] || fail 'unsupported bind address'
require_state(){ [[ -f "$STATE" ]] || fail 'no managed state; use adopt with an explicit Compose file, or install in a fresh directory'; validate_context; }
apply(){
  local exists=false
  if [[ -f "$STATE" ]]; then
    exists=true; validate_context
    [[ "$MANAGED" == true ]] || fail 'legacy custom deployment: update requires reviewed migration; no implicit conversion'
    [[ -z "$REQUEST_MODE" || "$REQUEST_MODE" == "$MODE" ]] || fail 'deployment modes cannot change silently'
  else
    [[ "$ACTION" == install ]] || fail 'install before update'
    [[ "$REQUEST_MODE" == source || "$REQUEST_MODE" == image ]] || fail 'install requires --mode source|image'
    MODE=$REQUEST_MODE COMPOSE="$PROJECT_DIR/.eio-compose.yml"
    [[ ! -e "$PROJECT_DIR/docker-compose.yml" && ! -e "$PROJECT_DIR/docker-compose.image.yml" && ! -e "$COMPOSE" ]] || fail 'existing Compose retained; adopt explicitly or use a fresh directory'
  fi
  # Fetch/build BEFORE stopping or changing any old config/state.
  if [[ "$MODE" == image ]]; then [[ -n "$REQUEST_IMAGE" && -z "$SOURCE_DIR" ]] || fail 'image mode requires --image and forbids --source-dir'; prepare_image "$REQUEST_IMAGE"
  else [[ -z "$REQUEST_IMAGE" ]] || fail 'source mode never accepts an image update'; prepare_source; fi
  local old_id=''
  if [[ "$exists" == true ]]; then
    old_id=$(cid); check_writers "$old_id"
    if is_running "$old_id"; then OLD_RUNNING=true; fi
    SWITCHING=backup
    stop_checked || fail 'old service did not stop; backup/switch refused'
    backup || fail 'backup failed; target not applied'
    SWITCHING=true
  else
    check_writers
    init_config
    write_compose
  fi
  IMAGE=$TARGET_IMAGE IMAGE_ID=$TARGET_ID VERSION=$TARGET_VERSION
  if [[ "$MODE" == image ]]; then INPUT=$REQUEST_IMAGE; else INPUT=$SOURCE_DIR; fi
  RECOVERY=$BACKUP MANAGED=true
  state_write
  validate_context
  dc up -d --no-build --pull never "$SERVICE" >/dev/null || fail 'target start failed'
  if ! health; then
    if [[ "$exists" == false ]]; then stop_checked || true; fi
    fail 'target failed bounded health/version/image validation'
  fi
  # Uninstall retains managed state but removes the container. A reinstall should start it.
  local kept_stopped=false
  if [[ "$exists" == true && "$OLD_RUNNING" == false && ( "$ACTION" != install || -n "$old_id" ) ]]; then
    stop_checked || fail 'could not preserve prior stopped state'
    kept_stopped=true
  fi
  SWITCHING=false
  prune_recovery_artifacts
  printf 'Verified deployment mode=%s version=%s image=%s\n' "$MODE" "$VERSION" "$IMAGE"
  if [[ "$kept_stopped" == true ]]; then
    printf 'Service remains stopped as before. Use the start action to run it.\n'
  fi
}

# Keep managed recovery artifacts bounded: the two newest snapshots (and their
# rollback tags) are enough to undo the current and previous deployment; older
# ones are deleted here rather than growing without limit. Only objects this
# project named are touched.
prune_recovery_artifacts(){
  local keep=2 dir index=0
  while IFS= read -r dir; do
    [[ -n "$dir" ]] || continue
    index=$((index + 1))
    if (( index > keep )); then rm -rf "$dir" 2>/dev/null || true; fi
  done < <(ls -1dt "$PROJECT_DIR"/.eio-recovery-* 2>/dev/null || true)
  local image
  index=0
  if [[ -n "$ROLLBACK_TAG" ]]; then index=1; fi
  while IFS= read -r image; do
    [[ "$image" != "$ROLLBACK_TAG" ]] || continue
    index=$((index + 1))
    if (( index > keep )); then docker rmi "$image" >/dev/null 2>&1 || true; fi
  done < <(docker images --format '{{.Repository}}:{{.Tag}}' 2>/dev/null \
    | awk -v prefix="eio-rollback:${PROJECT}-" 'index($0,prefix)==1 {
        suffix=substr($0,length(prefix)+1)
        if (suffix ~ /^[0-9]+-[0-9]+$/) { split(suffix,parts,"-"); print parts[1],parts[2],$0 }
      }' | sort -k1,1nr -k2,2nr | cut -d ' ' -f3)
}
reset_password(){
  local pw old=false id rc=0
  pw=$PASSWORD_INPUT; unset PASSWORD_INPUT; [[ -n "$pw" ]] || fail 'password must be supplied via stdin'
  id=$(cid); check_writers "$id"
  if is_running "$id"; then old=true; fi
  stop_checked || fail 'service still running; refusing password reset'
  local diagnostic="$PROJECT_DIR/.eio-password-diagnostic.$$"
  printf '%s' "$pw" | dc run --rm --no-deps -T --pull never "$SERVICE" /app/emby-in-one --reset-password - >"$diagnostic" 2>&1 || rc=$?
  unset pw
  if ((rc!=0)); then
    printf 'eio-docker: password reset CLI exit=%s\n' "$rc" >&2
    if grep -qi 'unknown.*flag' "$diagnostic"; then printf 'eio-docker: reset diagnostic=unsupported-compose-option\n' >&2; fi
    if grep -qi 'still running' "$diagnostic"; then printf 'eio-docker: reset diagnostic=service-stop-guard\n' >&2; fi
    if grep -qi 'permission denied' "$diagnostic"; then printf 'eio-docker: reset diagnostic=permission-denied\n' >&2; fi
    if grep -qi 'password.*empty' "$diagnostic"; then printf 'eio-docker: reset diagnostic=empty-stdin\n' >&2; fi
  else rm -f "$diagnostic"; fi
  if [[ "$old" == true ]]; then dc start "$SERVICE" >/dev/null && health || fail 'password operation ended but service recovery failed'; fi
  ((rc==0)) || fail 'password reset failed'
  printf 'Password reset completed; prior running state preserved.\n'
}
# change-username is a function, not inline case text: the previous version used
# `local` after stop_checked in the top-level case body, where bash rejects
# `local` and exits immediately - the service was already stopped and every
# recovery branch below was unreachable.
#
# Contract: the previous config.yaml is backed up before the service is touched;
# a failed write restores it; a failed restart/health after a successful write
# restores the previous username and the prior running state. When recovery
# itself fails the evidence is preserved and the error says where it is.
change_username(){
  local username="$PASSWORD_INPUT" cfg tmp config_backup rc=0 running=false id status
  unset PASSWORD_INPUT
  [[ "$username" =~ ^[A-Za-z0-9_-]+$ ]] || fail 'invalid username'
  require_state
  cfg="$PROJECT_DIR/config/config.yaml"
  id=$(cid) || fail 'cannot determine the current container state'
  if [[ -n "$id" ]]; then
    [[ "$id" != *$'\n'* ]] || fail 'cannot determine the current container state'
    status=$(docker inspect -f '{{.State.Status}}' "$id") || fail 'cannot determine the current container state'
    case "$status" in
      running) running=true ;;
      exited|created) ;;
      *) fail 'cannot change username while the container state is unsettled' ;;
    esac
  fi
  check_writers "$id"
  # Back up before stopping: a backup failure must leave the running state alone.
  config_backup="$PROJECT_DIR/.eio-username-backup.$$"
  if ! cp -a "$cfg" "$config_backup"; then
    rm -f "$config_backup" 2>/dev/null || true
    fail 'cannot back up config.yaml; username unchanged and service untouched'
  fi
  if ! stop_checked; then
    fail "cannot verify that the service stopped; username unchanged; evidence preserved at $config_backup"
  fi
  tmp="$cfg.tmp.$$"
  awk -v val="$username" '/^  username:/{print "  username: " val; next}1' "$cfg" > "$tmp" || rc=1
  if ((rc == 0)); then chmod 600 "$tmp" || rc=1; fi
  if ((rc == 0)); then chown 1000:1000 "$tmp" || rc=1; fi
  if ((rc == 0)); then mv -f "$tmp" "$cfg" || rc=1; fi
  if ((rc != 0)); then
    rm -f "$tmp" 2>/dev/null || true
    # The original file may still be intact (failure before mv) or partially
    # replaced; restoring the backup is correct in both cases.
    if ! cp -a "$config_backup" "$cfg"; then
      chown 1000:1000 "$cfg" 2>/dev/null || true
      fail "username write failed and restoring config.yaml failed; evidence preserved at $config_backup; service remains stopped"
    fi
    chown 1000:1000 "$cfg" 2>/dev/null || true
    if [[ "$running" == true ]]; then
      if ! dc start "$SERVICE" >/dev/null 2>&1 || ! health; then
        fail "username write failed; original config restored but service recovery failed; evidence preserved at $config_backup"
      fi
    fi
    rm -f "$config_backup" 2>/dev/null || true
    fail 'username update failed; original config kept and prior running state preserved'
  fi
  if [[ "$running" == true ]]; then
    if ! dc start "$SERVICE" >/dev/null 2>&1 || ! health; then
      if ! stop_checked; then
        fail "cannot verify that the failed candidate stopped; config left in place; evidence preserved at $config_backup"
      fi
      if ! cp -a "$config_backup" "$cfg"; then
        chown 1000:1000 "$cfg" 2>/dev/null || true
        fail "username change did not start and restoring config.yaml failed; evidence preserved at $config_backup; service remains stopped"
      fi
      chown 1000:1000 "$cfg" 2>/dev/null || true
      if ! dc start "$SERVICE" >/dev/null 2>&1 || ! health; then
        fail "previous username restored but the service is still unhealthy; evidence preserved at $config_backup"
      fi
      rm -f "$config_backup" 2>/dev/null || true
      fail 'username change did not start; previous username and running state restored'
    fi
  fi
  # Originally stopped deployments stay stopped: no start was attempted above.
  rm -f "$config_backup" 2>/dev/null || true
  printf 'Username updated; file permissions and prior running state preserved.\n'
}

# Stable updates only run from a deployment whose recorded version is a formal
# release. A source build that was recorded as dev has no comparable current
# version: the operator must name the target explicitly with `update`, so this
# guard is the preserved "dev needs an explicit upgrade" restriction.
# Downgrades to an older stable release are refused as well.
check_stable_target(){
  local target="$1"
  python3 - "$VERSION" "$target" <<'PY'
import re,sys
current,target=sys.argv[1],sys.argv[2]
pat=r'[vV]?\d+\.\d+\.\d+(?:-[A-Za-z0-9.-]+)?'
if not re.fullmatch(pat,current or ''):
    raise SystemExit('current version %r is not a formal release; the dev/test identity requires an explicit update target' % (current or 'unknown'))
if not re.fullmatch(pat,target):
    raise SystemExit('latest stable Release version is invalid: %s' % target)
a,b=[tuple(map(int,re.match(r'[vV]?(\d+)\.(\d+)\.(\d+)',v).groups())) for v in (current,target)]
if b<a:
    raise SystemExit('stable update would downgrade %s to %s' % (current,target))
PY
}

# Verify a downloaded Release source package against its same-name .sha256 and
# unpack it after rejecting links/absolute/.. members. Prints the extracted
# source root on success; any failure returns non-zero and leaves no usable
# identity. Only the caller of this function may set VERIFIED_RELEASE_DIR.
install_verified_release_source(){
  local dir="$1" asset="$2" root
  [[ -n "$dir" && -n "$asset" ]] || return 1
  python3 - "$dir" "$asset" <<'PY' || return 1
import hashlib,os,pathlib,sys,tarfile
p=pathlib.Path(sys.argv[1]); asset=sys.argv[2]
sumfile=p/'source.sha256'; src=p/'source.tar.gz'
rows=[line.split() for line in sumfile.read_text().splitlines()]
matches=[r[0] for r in rows if len(r)==2 and r[1].lstrip('*')==asset]
if len(matches)!=1: raise SystemExit('source checksum file lacks exactly one entry for %s' % asset)
if matches[0].lower()!=hashlib.sha256(src.read_bytes()).hexdigest(): raise SystemExit('source checksum mismatch')
extract=p/'source'
with tarfile.open(src) as t:
    members=t.getmembers()
    # Keep extraction compatible with distro Python builds without filter=.
    for m in members:
        if not (m.isfile() or m.isdir()) or m.name.startswith('/') or '..' in pathlib.PurePosixPath(m.name).parts:
            raise SystemExit('unsafe source archive member: %s' % m.name)
        m.uid,m.gid=os.getuid(),os.getgid()
        m.mode=0o755 if m.isdir() or m.mode & 0o100 else 0o644
    t.extractall(extract,members=members,numeric_owner=True)
PY
  [[ -d "$dir/source" ]] || return 1
  root=$(find "$dir/source" -name go.mod -print -quit 2>/dev/null) || return 1
  root=${root%/go.mod}
  [[ -n "$root" && -f "$root/go.mod" && -f "$root/Dockerfile" ]] || return 1
  printf '%s\n' "$root"
}

update_stable(){
  local tag tmp ref root
  tag=$(curl -fsS --max-time 20 https://api.github.com/repos/ArizeSky/Emby-In-One/releases/latest | python3 -c 'import sys,json,re; r=json.load(sys.stdin); t=r["tag_name"]; assert not r["draft"] and not r["prerelease"] and re.fullmatch(r"[Vv][0-9]+\.[0-9]+\.[0-9]+",t); print(t)') || fail 'cannot verify latest stable Release'
  if ! root=$(check_stable_target "$tag" 2>&1); then fail "$root"; fi
  if [[ "$MODE" == image ]]; then REQUEST_IMAGE="ghcr.io/arizesky/emby-in-one:v${tag#[Vv]}"; apply
  else
    tmp=$(mktemp -d) || fail 'cannot create temporary directory for the stable update'
    UPDATE_TMP=$tmp
    ref="https://github.com/ArizeSky/Emby-In-One/releases/download/$tag/Emby-In-One-docker-v${tag#[Vv]}.tar.gz"
    if ! curl -fsS --max-time 120 "$ref" -o "$tmp/source.tar.gz" || ! curl -fsS --max-time 30 "$ref.sha256" -o "$tmp/source.sha256"; then
      rm -rf "$tmp"; UPDATE_TMP=''
      fail 'verified source package unavailable; old deployment untouched'
    fi
    if ! root=$(install_verified_release_source "$tmp" "${ref##*/}"); then
      rm -rf "$tmp"; UPDATE_TMP=''
      fail 'source package failed checksum/archive verification; old deployment untouched'
    fi
    # Both facts below are produced by our own verified extraction: the archive
    # checksum matched the Release asset and the unpacked tree is exactly the one
    # that was extracted. Only then is the formal Release identity recorded.
    SOURCE_DIR=$root
    VERIFIED_RELEASE_DIR=$root
    SOURCE_PROVENANCE='verified-release'
    REQUEST_VERSION="v${tag#[Vv]}"
    apply
    rm -rf "$tmp"; UPDATE_TMP=''
  fi
}
case "$ACTION" in
  install|update) apply;;
  adopt)
    [[ ! -f "$STATE" && -n "$COMPOSE" && "$COMPOSE" == "$PROJECT_DIR/"* ]] || fail 'adopt requires an explicit in-project Compose file and no existing state'
    MANAGED=false
    local_json=$(compose --project-directory "$PROJECT_DIR" -p "$PROJECT" -f "$COMPOSE" config --format json)
    MODE=$(printf '%s' "$local_json" | python3 -c 'import json,sys;s=json.load(sys.stdin)["services"]["emby-in-one"];b="build" in s;i="image" in s; assert b!=i,"ambiguous build/image"; print("source" if b else "image")')
    old=$(compose --project-directory "$PROJECT_DIR" -p "$PROJECT" -f "$COMPOSE" ps --all -q "$SERVICE")
    [[ -n "$old" && "$old" != *$'\n'* ]] || fail 'adopt needs exactly one existing service container'
    IMAGE=$(docker inspect -f '{{.Config.Image}}' "$old"); IMAGE_ID=$(docker inspect -f '{{.Image}}' "$old"); VERSION=$(docker exec "$old" /app/emby-in-one --version); INPUT=$IMAGE
    validate_context; state_write; printf 'Legacy deployment adopted for lifecycle only; updates require reviewed migration.\n';;
  status)
    require_state; dc ps --all "$SERVICE"; id=$(cid)
    if [[ -n "$id" ]]; then
      [[ "$(docker inspect -f '{{.Image}}' "$id")" == "$IMAGE_ID" ]] || fail 'running/container image differs from managed state'
      if is_running "$id"; then
        actual=$(docker exec "$id" /app/emby-in-one --version)
        [[ "$actual" == "$VERSION" ]] || fail 'runtime version differs from state'
        printf 'runtime_version=%s\n' "$actual"
      fi
    fi
    printf 'mode=%s recorded_version=%s image=%s recovery=%s\n' "$MODE" "$VERSION" "$IMAGE" "$RECOVERY";;
  start|restart) require_state; check_writers "$(cid)"; if [[ "$ACTION" == restart ]]; then stop_checked || fail 'stop failed'; fi; dc up -d --no-build --pull never "$SERVICE" >/dev/null; health || fail 'service did not become healthy';;
  stop) require_state; stop_checked || fail 'service did not stop';;
  logs) require_state; dc logs --tail 100 "$SERVICE";;
  reset-password) require_state; reset_password;;
  change-username) change_username;;
  update-stable) require_state; update_stable;;
  uninstall) require_state; dc down; printf 'Service removed; config/data retained at %s; the two newest recovery snapshots/rollback images are retained (see status/output), older ones are pruned automatically.\n' "$PROJECT_DIR";;
  menu)
    require_state
    # Release the operation lock between menu actions; children take their own lock.
    flock -u 9
    while :; do
      printf '\nEmby In One (%s) %s\n1 start  2 restart  3 stop  4 stable update  5 status  7 username  8 reset password  9 logs  15 explicit update  0 exit\n' "$MODE" "$VERSION"
      read -r -p '> ' choice || break
      case "$choice" in
        0) break;; 1) cmd=start;; 2) cmd=restart;; 3) cmd=stop;; 4) cmd=update-stable;; 5) cmd=status;; 9) cmd=logs;;
        7) read -r -p 'New username: ' username; printf '%s' "$username" | bash "$0" --project-dir "$PROJECT_DIR" change-username; continue;;
        8) read -r -s -p 'New password: ' pw; printf '\n'; printf '%s' "$pw" | bash "$0" --project-dir "$PROJECT_DIR" reset-password; unset pw; continue;;
        15) if [[ "$MODE" == image ]]; then read -r -p 'Exact image tag/digest (no latest): ' ref; bash "$0" --project-dir "$PROJECT_DIR" update --image "$ref" || true; else read -r -p 'Verified extracted source directory: ' ref; bash "$0" --project-dir "$PROJECT_DIR" update --source-dir "$ref" || true; fi; continue;;
        *) continue;;
      esac
      bash "$0" --project-dir "$PROJECT_DIR" "$cmd" || true
    done;;
  *) fail 'unsupported action';;
esac
