#!/usr/bin/env bash
# 在无桌面环境的 Linux（如 GitHub Actions ubuntu-latest）下，拉起临时 D-Bus 会话与已解锁的
# gnome-keyring-daemon（org.freedesktop.secrets），让依赖系统凭据库的 E2E 套件可真实运行。
set -euo pipefail

if [[ $# -eq 0 ]]; then
  echo "usage: with-keyring.sh <command> [args...]" >&2
  exit 2
fi

# 非 Linux 或当前会话已存在可用的 org.freedesktop.secrets 时直接执行
if [[ "$(uname -s)" != "Linux" ]]; then
  exec "$@"
fi

if [[ -n "${DBUS_SESSION_BUS_ADDRESS:-}" ]] && command -v gdbus >/dev/null 2>&1; then
  if gdbus call --session --dest org.freedesktop.DBus --object-path /org/freedesktop/DBus \
       --method org.freedesktop.DBus.NameHasOwner org.freedesktop.secrets 2>/dev/null | grep -q 'true'; then
    exec "$@"
  fi
fi

command -v dbus-run-session >/dev/null 2>&1 || { echo "缺少 dbus-run-session（请安装 dbus / dbus-x11）" >&2; exit 2; }
command -v gnome-keyring-daemon >/dev/null 2>&1 || { echo "缺少 gnome-keyring-daemon（请安装 gnome-keyring）" >&2; exit 2; }

# 在临时 XDG_DATA_HOME 下准备免密默认凭据库，避免触碰宿主机用户目录，也避免弹出图形解锁框
KR_DATA=$(mktemp -d "${TMPDIR:-/tmp}/ferry-e2e-keyring.XXXXXX")
trap 'rm -rf "$KR_DATA"' EXIT
mkdir -p "$KR_DATA/keyrings"
printf 'Default_keyring' > "$KR_DATA/keyrings/default"
cat > "$KR_DATA/keyrings/Default_keyring.keyring" <<'EOF'
[keyring]
display-name=Default keyring
ctime=0
mtime=0
lock-on-idle=false
lock-after=false
EOF
chmod 700 "$KR_DATA/keyrings"
chmod 600 "$KR_DATA/keyrings/Default_keyring.keyring"

ORIG_XDG_DATA_HOME_SET=0
ORIG_XDG_DATA_HOME=""
if [[ ${XDG_DATA_HOME+x} ]]; then
  ORIG_XDG_DATA_HOME_SET=1
  ORIG_XDG_DATA_HOME=$XDG_DATA_HOME
fi

rc=0
env \
  XDG_DATA_HOME="$KR_DATA" \
  FERRY_E2E_KR_DATA="$KR_DATA" \
  FERRY_E2E_ORIG_XDG_DATA_HOME_SET="$ORIG_XDG_DATA_HOME_SET" \
  FERRY_E2E_ORIG_XDG_DATA_HOME="$ORIG_XDG_DATA_HOME" \
  dbus-run-session -- bash -c '
    set -euo pipefail
    export_kv() {
      local line k v
      while IFS= read -r line; do
        if [[ $line == *=* ]]; then
          k=${line%%=*}
          v=${line#*=}
          if [[ $k =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]]; then
            export "$k=$v"
          fi
        fi
      done <<< "${1:-}"
    }

    run_with_timeout() {
      if command -v timeout >/dev/null 2>&1; then
        timeout 10 "$@"
      else
        "$@"
      fi
    }

    probe_keyring() {
      if ! command -v secret-tool >/dev/null 2>&1; then
        return 0
      fi
      local got
      printf "ok" | run_with_timeout secret-tool store --label="ferry-e2e-probe" service ferry-e2e-probe username probe || return 1
      got=$(run_with_timeout secret-tool lookup service ferry-e2e-probe username probe) || return 1
      if [[ "$got" != "ok" ]]; then
        echo "无头凭据服务探活值不匹配：got=$got" >&2
        return 1
      fi
      run_with_timeout secret-tool clear service ferry-e2e-probe username probe >/dev/null 2>&1 || true
      return 0
    }

    # 注意：后台守护进程的 stderr 必须落到文件而非 2>&1 到 $() 管道，否则后台进程不关 fd 2 会卡死命令替换
    err1="$FERRY_E2E_KR_DATA/try1.err"
    err2="$FERRY_E2E_KR_DATA/try2.err"
    err3="$FERRY_E2E_KR_DATA/try3.err"
    out=$(gnome-keyring-daemon --replace --daemonize --components=secrets 2>"$err1" || true)
    export_kv "$out"
    if ! probe_keyring 2>/dev/null; then
      out2=$(printf "\n" | gnome-keyring-daemon --replace --daemonize --unlock --components=secrets 2>"$err2" || true)
      export_kv "$out2"
      if ! probe_keyring 2>/dev/null; then
        out3=$(printf "ferry-ci\n" | gnome-keyring-daemon --replace --daemonize --login --components=secrets 2>"$err3" || true)
        export_kv "$out3"
        if ! probe_keyring; then
          echo "=== 无头 gnome-keyring 启动与探活失败 ===" >&2
          echo "DBUS_SESSION_BUS_ADDRESS=${DBUS_SESSION_BUS_ADDRESS:-}" >&2
          echo "XDG_DATA_HOME=${XDG_DATA_HOME:-}" >&2
          echo "try1 stdout: $out" >&2
          echo "try1 stderr: $(cat "$err1" 2>/dev/null || true)" >&2
          echo "try2 stdout: $out2" >&2
          echo "try2 stderr: $(cat "$err2" 2>/dev/null || true)" >&2
          echo "try3 stdout: $out3" >&2
          echo "try3 stderr: $(cat "$err3" 2>/dev/null || true)" >&2
          exit 1
        fi
      fi
    fi

    if [[ "${FERRY_E2E_ORIG_XDG_DATA_HOME_SET:-0}" == "1" ]]; then
      export XDG_DATA_HOME="$FERRY_E2E_ORIG_XDG_DATA_HOME"
    else
      unset XDG_DATA_HOME
    fi
    unset FERRY_E2E_KR_DATA FERRY_E2E_ORIG_XDG_DATA_HOME_SET FERRY_E2E_ORIG_XDG_DATA_HOME

    exec "$@"
  ' _ "$@" || rc=$?

exit "$rc"
