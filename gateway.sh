#!/usr/bin/env bash
# gateway.sh — rosetta-gateway 一键脚本：编译 + 启动 + 停止（Linux / macOS）
#
# 用法：
#   ./gateway.sh                  # 编译后端并前台运行，Ctrl+C 停止
#   ./gateway.sh --detached       # 编译并后台启动，日志落 bin/logs/
#   ./gateway.sh --stop           # 停止本脚本启动的网关
#   ./gateway.sh --status         # 查看运行状态与 /healthz
#   ./gateway.sh --no-build       # 跳过编译，直接运行 bin/gateway
#   ./gateway.sh --build-web      # 先重建前端产物再编译（需要 Node.js）
#
# 配置（网关不接受任何命令行参数）：
#   配置固定在状态目录的 config.json：默认 <仓库>/bin/config.json；
#   设 ROSETTA_GW_HOME 可重定向状态目录，脚本的端口探测也跟随它。
#   配置文件不存在时，网关首次启动会自动生成一份默认配置。
#
# 密钥（优先级：命令行参数 > 环境变量 > 网关自动生成 master.key）：
#   --master-key / ROSETTA_GW_MASTER_KEY
#   --deepseek-key / DEEPSEEK_API_KEY
#   --anthropic-key / ANTHROPIC_API_KEY
#   主密钥不要用短口令：库里上游凭据用它加密，换掉 = 全部凭据作废。
#
# 与 gateway.ps1 的差异：前端产物已入库（internal/webui/dist），默认不构建
# 前端；只有显式 --build-web 才会调用 npm。产物是 bin/gateway。

if [ -z "${BASH_VERSION:-}" ]; then
  echo "gateway.sh 需要 bash，请用 ./gateway.sh 或 bash gateway.sh 运行。" >&2
  exit 1
fi

set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
BIN="$ROOT/bin/gateway"
PID_FILE="$ROOT/bin/gateway.pid"
LOG_DIR="$ROOT/bin/logs"
OUT_LOG="$LOG_DIR/gateway.out.log"
ERR_LOG="$LOG_DIR/gateway.err.log"
STATE_DIR="${ROSETTA_GW_HOME:-$ROOT/bin}"
CONFIG="$STATE_DIR/config.json"

if [[ "$STATE_DIR" != /* ]]; then
  # 网关按自己的进程工作目录解析相对 ROSETTA_GW_HOME；脚本也在同一目录下
  # 启动它，所以这里按当前目录补成绝对路径，后续探测端口才有一致的口径。
  STATE_DIR="$PWD/$STATE_DIR"
  CONFIG="$STATE_DIR/config.json"
fi

DETACHED=0
NO_BUILD=0
BUILD_WEB=0
DO_STOP=0
DO_STATUS=0
MASTER_KEY="${ROSETTA_GW_MASTER_KEY:-}"
DEEPSEEK_KEY="${DEEPSEEK_API_KEY:-}"
ANTHROPIC_KEY="${ANTHROPIC_API_KEY:-}"
TMP_BIN=""

if [[ -t 1 ]]; then
  C_RED=$'\033[31m'; C_GREEN=$'\033[32m'; C_YELLOW=$'\033[33m'
  C_DIM=$'\033[2m'; C_RESET=$'\033[0m'
else
  C_RED=""; C_GREEN=""; C_YELLOW=""; C_DIM=""; C_RESET=""
fi

die()  { printf '%s[X] %s%s\n' "$C_RED" "$*" "$C_RESET" >&2; exit 1; }
info() { printf '%s-> %s%s\n' "$C_DIM" "$*" "$C_RESET"; }
ok()   { printf '%s[OK] %s%s\n' "$C_GREEN" "$*" "$C_RESET"; }
warn() { printf '%s[!] %s%s\n' "$C_YELLOW" "$*" "$C_RESET"; }

usage() {
  cat <<'EOF'
用法: ./gateway.sh [选项]

  -h, --help              显示本帮助
  -d, --detached          后台运行（日志落 bin/logs/，关终端不影响）
      --stop              停止网关（只结束能证明属于本项目的进程）
      --status            查看运行状态与健康检查
      --no-build          跳过编译，直接运行 bin/gateway
      --build-web         先重建管理界面（npm ci/build/sync）再编译后端
      --master-key KEY    网关主密钥（也可用 ROSETTA_GW_MASTER_KEY）
      --deepseek-key KEY  DEEPSEEK_API_KEY
      --anthropic-key KEY ANTHROPIC_API_KEY

不传 --detached 时前台运行，Ctrl+C 停止。端口从状态目录的 config.json
（默认 bin/config.json）读取，缺省 8666。
EOF
}

while (($#)); do
  case "$1" in
    -h|--help) usage; exit 0 ;;
    -d|--detached) DETACHED=1 ;;
    --stop) DO_STOP=1 ;;
    --status) DO_STATUS=1 ;;
    --no-build) NO_BUILD=1 ;;
    --build-web) BUILD_WEB=1 ;;
    --master-key)
      [[ $# -ge 2 ]] || die "--master-key 缺参数"
      MASTER_KEY="$2"; shift ;;
    --master-key=*) MASTER_KEY="${1#*=}" ;;
    --deepseek-key)
      [[ $# -ge 2 ]] || die "--deepseek-key 缺参数"
      DEEPSEEK_KEY="$2"; shift ;;
    --deepseek-key=*) DEEPSEEK_KEY="${1#*=}" ;;
    --anthropic-key)
      [[ $# -ge 2 ]] || die "--anthropic-key 缺参数"
      ANTHROPIC_KEY="$2"; shift ;;
    --anthropic-key=*) ANTHROPIC_KEY="${1#*=}" ;;
    *) usage >&2; die "未知参数：$1" ;;
  esac
  shift
done

if (( NO_BUILD && BUILD_WEB )); then
  die "--no-build 与 --build-web 不能同时使用（前端产物必须重新 embed 进二进制）"
fi

# ---------- 从配置读监听地址与端口 ----------
# 只为端口探测 / 健康检查 / 停止时精确匹配进程。配置缺失或解析失败都回落到
# 网关自己的默认值 127.0.0.1:8666。IPv6 地址自带冒号（如 "[::1]:8666"），
# 端口必须取最后一个冒号之后的部分。
LISTEN="127.0.0.1:8666"
if [[ -r "$CONFIG" ]]; then
  parsed="$(sed -n 's/.*"listen"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$CONFIG" | head -n 1 || true)"
  if [[ -n "$parsed" ]]; then
    LISTEN="$parsed"
  fi
fi
PORT="${LISTEN##*:}"
PORT="${PORT//[[:space:]]/}"
if ! [[ "$PORT" =~ ^[0-9]+$ ]] || ((PORT < 1 || PORT > 65535)); then
  PORT=8666
fi
HOST="${LISTEN%:*}"
case "$HOST" in
  ""|0.0.0.0|::|"[::]"|"[::0]") HOST=127.0.0.1 ;;
  *:*)
    [[ "$HOST" == \[*\] ]] || HOST="[$HOST]"
    ;;
esac
ADMIN_URL="http://$HOST:$PORT/admin/"
HEALTH_URL="http://$HOST:$PORT/healthz"

# ---------- 进程工具 ----------
read_pidfile() {
  [[ -f "$PID_FILE" ]] || return 0
  grep -oE '[0-9]+' "$PID_FILE" 2>/dev/null | head -n 1 || true
}

listener_pid() {
  local port="$1" out=""
  if command -v ss >/dev/null 2>&1; then
    out="$(ss -H -ltnp "sport = :$port" 2>/dev/null || true)"
    if [[ "$out" == *"pid="* ]]; then
      out="${out#*pid=}"
      printf '%s\n' "${out%%,*}"
      return 0
    fi
  fi
  if command -v lsof >/dev/null 2>&1; then
    out="$(lsof -nP -iTCP:"$port" -sTCP:LISTEN -t 2>/dev/null | head -n 1 || true)"
    if [[ -n "$out" ]]; then
      printf '%s\n' "$out"
      return 0
    fi
  fi
  if command -v fuser >/dev/null 2>&1; then
    out="$(fuser -n tcp "$port" 2>/dev/null | tr -s ' ' '\n' | grep -E '^[0-9]+$' | head -n 1 || true)"
    if [[ -n "$out" ]]; then
      printf '%s\n' "$out"
      return 0
    fi
  fi
  return 0
}

listening_on_port() {
  local port="$1"
  if command -v ss >/dev/null 2>&1; then
    ss -H -ltn "sport = :$port" 2>/dev/null | grep -q .
    return
  fi
  # 没有 ss 时退化成连一下本机端口。只用于判断「是否已被占用」。
  (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null
}

# 只结束能证明属于本项目的进程：pid 文件 / 端口可能属于无关进程，PID 也会回收。
# Linux 用 /proc/<pid>/exe 精确比对；没有 procfs 时退回命令行匹配。
pid_is_gateway() {
  local pid="$1" exe="" want=""
  [[ "$pid" =~ ^[0-9]+$ ]] || return 1
  if [[ -e "/proc/$pid/exe" ]]; then
    exe="$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)"
    exe="${exe% (deleted)}"
    [[ -n "$exe" ]] || return 1
    want="$(readlink -f "$BIN" 2>/dev/null || printf '%s' "$BIN")"
    [[ "$exe" == "$want" ]] && return 0
    [[ "$exe" == "$ROOT/gateway" ]] && return 0
    return 1
  fi
  local cmd=""
  cmd="$(ps -p "$pid" -o command= 2>/dev/null || true)"
  [[ "$cmd" == *"$BIN"* || "$cmd" == *"$ROOT/gateway"* ]]
}

stop_process() {
  local pid="$1" i
  kill -TERM "$pid" 2>/dev/null || return 0
  for ((i = 0; i < 50; i++)); do
    kill -0 "$pid" 2>/dev/null || return 0
    sleep 0.1
  done
  warn "PID $pid 未在 5 秒内退出，强制结束"
  kill -KILL "$pid" 2>/dev/null || true
}

# 返回 0 表示确实停掉了一个网关；1 表示没有发现。
stop_verified_gateway() {
  local pid lp
  pid="$(read_pidfile)"
  if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
    if pid_is_gateway "$pid"; then
      stop_process "$pid"
      rm -f "$PID_FILE"
      ok "已停止网关（PID $pid）"
      return 0
    fi
    warn "忽略陈旧 pid 文件：PID $pid 不属于本项目"
  fi
  rm -f "$PID_FILE"

  lp="$(listener_pid "$PORT")"
  if [[ -n "$lp" ]] && pid_is_gateway "$lp"; then
    stop_process "$lp"
    ok "已停止占用端口 $PORT 的旧网关（PID $lp）"
    return 0
  fi
  return 1
}

http_ok() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsS -m 2 -o /dev/null "$HEALTH_URL" 2>/dev/null
  elif command -v wget >/dev/null 2>&1; then
    wget -q -T 2 -O /dev/null "$HEALTH_URL" 2>/dev/null
  else
    return 2
  fi
}

wait_health() {
  local pid="$1" i
  if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
    warn "未找到 curl/wget，跳过健康检查"
    return 0
  fi
  for ((i = 0; i < 40; i++)); do
    http_ok && return 0
    kill -0 "$pid" 2>/dev/null || return 1
    sleep 0.25
  done
  return 1
}

# ---------- --stop / --status ----------
if (( DO_STOP )); then
  stop_verified_gateway || printf '[i] 没有发现正在运行的网关\n'
  exit 0
fi

if (( DO_STATUS )); then
  status_pid="$(read_pidfile)"
  if [[ -n "$status_pid" ]] && pid_is_gateway "$status_pid"; then
    ok "网关运行中（PID $status_pid）"
  else
    printf '[i] pid 文件未指向运行中的网关\n'
  fi
  lp="$(listener_pid "$PORT")"
  if [[ -n "$lp" ]]; then
    if pid_is_gateway "$lp"; then
      printf '  端口 %s 监听 PID: %s\n' "$PORT" "$lp"
    else
      warn "端口 $PORT 被其他进程占用（PID $lp）"
    fi
  elif listening_on_port "$PORT"; then
    warn "端口 $PORT 正在监听，但无法识别占用进程"
  fi
  if command -v curl >/dev/null 2>&1 || command -v wget >/dev/null 2>&1; then
    if http_ok; then
      ok "健康检查通过：$HEALTH_URL"
    else
      warn "健康检查未通过：$HEALTH_URL"
    fi
  fi
  exit 0
fi

# ---------- 编译 ----------
build_web() {
  command -v npm >/dev/null 2>&1 || die "未找到 npm。请安装 Node.js，或去掉 --build-web。"
  [[ -f "$ROOT/web/package.json" ]] || die "缺少 $ROOT/web/package.json"
  if [[ ! -d "$ROOT/web/node_modules" ]]; then
    info "安装前端依赖（npm ci）..."
    (cd "$ROOT/web" && npm ci) || die "npm ci 失败"
  fi
  info "构建管理界面（vite build + sync-embed）..."
  (cd "$ROOT/web" && npm run build && npm run sync) || die "前端构建失败"
  ok "前端产物已同步：$ROOT/internal/webui/dist"
}

build_gateway() {
  if (( NO_BUILD )); then
    [[ -x "$BIN" ]] || die "二进制不存在：$BIN（去掉 --no-build 先编译一次）"
    return 0
  fi
  command -v go >/dev/null 2>&1 || die "未找到 go。请安装 Go，或加 --no-build 使用现有二进制。"
  [[ -f "$ROOT/internal/webui/dist/index.html" ]] || \
    die "缺少前端产物 internal/webui/dist。请加 --build-web，或先在 web/ 下 npm run build && npm run sync。"
  info "编译中（go build ./cmd/gateway）..."
  # 先写临时文件，等旧进程停掉后再原子替换：直接覆盖正在运行的二进制会让
  # 旧进程的 /proc/<pid>/exe 变成 "(deleted)"，身份校验和停止都会失准。
  TMP_BIN="$BIN.tmp.$$"
  if ! (cd "$ROOT" && go build -o "$TMP_BIN" ./cmd/gateway); then
    rm -f "$TMP_BIN"
    TMP_BIN=""
    die "编译失败"
  fi
  ok "编译完成：$BIN"
}

cleanup() {
  if [[ -n "$TMP_BIN" && -f "$TMP_BIN" ]]; then
    rm -f "$TMP_BIN"
  fi
}
trap cleanup EXIT

mkdir -p "$ROOT/bin" "$LOG_DIR"
if ! mkdir -p "$STATE_DIR" 2>/dev/null; then
  die "无法创建状态目录：$STATE_DIR"
fi

if (( BUILD_WEB )); then
  build_web
fi
build_gateway

# ---------- 启动前：停掉旧网关、检查端口 ----------
# 编译到临时文件之后再停旧进程：编译期间旧网关仍可服务。
stop_verified_gateway || true

lp="$(listener_pid "$PORT")"
if [[ -n "$lp" ]]; then
  die "端口 $PORT 被无关进程占用（PID $lp），未结束它。请改配置端口或自行停止该进程。"
fi
if listening_on_port "$PORT"; then
  die "端口 $PORT 已被占用，但无法识别占用进程（可能权限不足，或在容器/其他 PID 命名空间里）。未启动。"
fi

if [[ -n "$TMP_BIN" ]]; then
  mv -f "$TMP_BIN" "$BIN"
  TMP_BIN=""
fi

# ---------- 密钥 ----------
if [[ -n "$MASTER_KEY" ]]; then export ROSETTA_GW_MASTER_KEY="$MASTER_KEY"; fi
if [[ -n "$DEEPSEEK_KEY" ]]; then export DEEPSEEK_API_KEY="$DEEPSEEK_KEY"; fi
if [[ -n "$ANTHROPIC_KEY" ]]; then export ANTHROPIC_API_KEY="$ANTHROPIC_KEY"; fi

if [[ -z "${ROSETTA_GW_MASTER_KEY:-}" ]]; then
  if [[ -f "$STATE_DIR/master.key" ]]; then
    printf '%s[i] 主密钥复用 %s%s\n' "$C_DIM" "$STATE_DIR/master.key" "$C_RESET"
  else
    warn "未提供主密钥，网关首次启动会自动生成并保存到 $STATE_DIR/master.key（请备份）"
  fi
fi
if [[ -z "${DEEPSEEK_API_KEY:-}" && -z "${ANTHROPIC_API_KEY:-}" ]]; then
  printf '%s[i] 未设置上游 API Key：网关能启动，但转发请求会报上游鉴权失败。%s\n' \
    "$C_YELLOW" "$C_RESET"
fi
# ---------- 启动 ----------
if (( ! DETACHED )); then
  printf '\n%s-> 启动 %s（前台运行，Ctrl+C 停止；后台运行用 --detached）%s\n\n' \
    "$C_DIM" "$ADMIN_URL" "$C_RESET"
  exec "$BIN"
fi

# 每次后台启动都换新日志，上一轮留成 *.1：既避免把历史里的旧错误当成这次
# 启动的失败，也保留一次现场。日志按追加写，崩溃记录不会丢在缓冲区里。
if [[ -s "$OUT_LOG" ]]; then mv -f "$OUT_LOG" "$OUT_LOG.1"; fi
if [[ -s "$ERR_LOG" ]]; then mv -f "$ERR_LOG" "$ERR_LOG.1"; fi
printf '[gateway.sh] ---- 启动于 %s ----\n' "$(date '+%Y-%m-%d %H:%M:%S')" >>"$OUT_LOG"
# nohup + 重定向：脚本退出后网关继续跑，日志落文件；stdin 断开避免占住终端。
nohup "$BIN" >>"$OUT_LOG" 2>>"$ERR_LOG" </dev/null &
GW_PID=$!
printf '%s\n' "$GW_PID" >"$PID_FILE"

sleep 1.5
if ! kill -0 "$GW_PID" 2>/dev/null; then
  rm -f "$PID_FILE"
  printf '\n%s----- 最近日志（%s）-----%s\n' "$C_DIM" "$ERR_LOG" "$C_RESET" >&2
  tail -n 40 "$ERR_LOG" >&2 2>/dev/null || true
  tail -n 40 "$OUT_LOG" >&2 2>/dev/null || true
  die "网关启动后立即退出。完整日志：$OUT_LOG / $ERR_LOG"
fi

printf '\n'
if wait_health "$GW_PID"; then
  ok "网关已启动（后台运行，PID $GW_PID）"
else
  warn "网关进程在运行（PID $GW_PID），但 /healthz 尚未通过；请看日志"
fi
# 凭据解密失败 = 当前主密钥与建库时不一致，转发必然 502 —— 明说，别让人去猜。
if tail -n 80 "$OUT_LOG" 2>/dev/null | grep -qi 'failed to decrypt credential'; then
  warn "数据库凭据解密失败：当前主密钥与首次建库时不一致，转发请求会报上游鉴权失败。"
  printf '    修复：停掉网关后删除数据库文件（配置里的 db_path），重启时带上真实上游 Key 重新 bootstrap。\n'
fi
printf '  管理界面:   %s\n' "$ADMIN_URL"
printf '  配置:       %s\n' "$CONFIG"
printf '  日志:       %s / %s\n' "$OUT_LOG" "$ERR_LOG"
printf '  停止:       %s --stop\n' "$0"
printf '\n%s[i] 脚本退出属预期：网关已在后台独立运行，关闭本终端不影响。%s\n' \
  "$C_DIM" "$C_RESET"
printf '%s    实时跟踪日志：tail -f %s%s\n' "$C_DIM" "$OUT_LOG" "$C_RESET"
