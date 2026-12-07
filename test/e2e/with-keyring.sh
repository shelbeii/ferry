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
  FERRY_E2E_ORIG_XDG_DATA_HOME_SET="$ORIG_XDG_DATA_HOME_SET" \
  FERRY_E2E_ORIG_XDG_DATA_HOME="$ORIG_XDG_DATA_HOME" \
  dbus-run-session -- bash -c '
    set -euo pipefail
    start_keyring() {
      local out k v
      out=$(gnome-keyring-daemon --start --components=secrets 2>/dev/null || true)
      while IFS="=" read -r k v; do
        [[ $k =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] && export "$k=$v"
      done <<< "$out"
    }
    unlock_keyring() {
      local out k v
      out=$(printf "\n" | gnome-keyring-daemon --replace --daemonize --unlock --components=secrets 2>/dev/null || true)
      while IFS="=" read -r k v; do
        [[ $k =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] && export "$k=$v"
      done <<< "$out"
    }

    start_keyring
    if command -v secret-tool >/dev/null 2>&1; then
      if ! printf "ok" | secret-tool store --label="ferry-e2e-probe" service ferry-e2e-probe username probe 2>/dev/null; then
        unlock_keyring
        printf "ok" | secret-tool store --label="ferry-e2e-probe" service ferry-e2e-probe username probe
      fi
      got=$(secret-tool lookup service ferry-e2e-probe username probe)
      if [[ "$got" != "ok" ]]; then
        echo "无头凭据服务自检失败（读取值：$got）" >&2
        exit 1
      fi
      secret-tool clear service ferry-e2e-probe username probe >/dev/null 2>&1 || true
    fi

    if [[ "${FERRY_E2E_ORIG_XDG_DATA_HOME_SET:-0}" == "1" ]]; then
      export XDG_DATA_HOME="$FERRY_E2E_ORIG_XDG_DATA_HOME"
    else
      unset XDG_DATA_HOME
    fi
    unset FERRY_E2E_ORIG_XDG_DATA_HOME_SET FERRY_E2E_ORIG_XDG_DATA_HOME

    exec "$@"
  ' _ "$@" || rc=$?

exit "$rc"
