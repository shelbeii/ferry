#!/usr/bin/env bash
# Ferry 自更新（ferry update）端到端测试：
# 验证生产构建拒绝环境变量注入测试公钥、Ed25519 签名校验、缺签名/篡改校验和/篡改二进制/旧版本签名重放降级拦截，
# 以及在真实 Linux 容器中原子替换正在运行的 /usr/local/bin/ferry（0.20.8 -> 0.20.9）与非 root 权限拒绝提示。
set -u -o pipefail
# Windows Git Bash（MSYS2）会把以 "/" 开头的环境变量值当路径改写，随机生成的 base64 密钥有约 3% 概率以 "/" 开头。
export MSYS2_ENV_CONV_EXCL='FERRY_UPDATE_TESTKEY;FERRY_SIGN_KEY'

winpwd() { pwd -W 2>/dev/null || pwd; }
E2E=$(cd "$(dirname "$0")" && winpwd)
ROOT=$(cd "$E2E/../.." && winpwd)
source "$E2E/lib.sh"
e2e_enable_finish_trap

OUT=$E2E/out/update-e2e
LOG=$OUT/e2e.log
CTR=ferry-e2e-update
GH_PORT=${E2E_UPDATE_PORT:-18891}
GH_URL="http://127.0.0.1:${GH_PORT}"

rm -rf "$OUT"
mkdir -p "$OUT/home" "$OUT/keys" "$OUT/assets/0.20.9"
: > "$LOG"
e2e_register_container "$CTR"
docker rm -f "$CTR" >/dev/null 2>&1 || true

EXE=$(go env GOEXE)
HOST_GOOS=$(go env GOOS)
HOST_GOARCH=$(go env GOARCH)

step "构建测试版与正式版 ferry、Linux 新旧版本及模拟 GitHub 服务"
(
  cd "$ROOT" || exit 1
  go build -tags testkeys -ldflags "-X main.Version=0.20.8" -o "$OUT/ferry-testkeys$EXE" ./cmd/ferry &&
    go build -ldflags "-X main.Version=0.20.8" -o "$OUT/ferry-release$EXE" ./cmd/ferry &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -tags testkeys -ldflags "-X main.Version=0.20.8" -o "$OUT/ferry-linux-0.20.8" ./cmd/ferry &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -tags testkeys -ldflags "-X main.Version=0.20.9" -o "$OUT/ferry-linux-0.20.9" ./cmd/ferry &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$OUT/mockgh-linux" ./test/e2e/mockgh
) >> "$LOG" 2>&1 || die "构建自更新测试二进制失败（见 $LOG）"

step "生成临时 Ed25519 签名密钥并签发版本绑定 SHA256SUMS.txt.sig"
KEY_OUT=$(cd "$ROOT" && go run ./scripts/signsums genkey "$OUT/keys") || die "生成签名密钥失败"
PUB=$(printf '%s\n' "$KEY_OUT" | sed -n 's/^公钥：//p' | tr -d '\r\n')
KEY_FILE=$(ls "$OUT/keys"/ferry-sign-*.key | head -1)
SEED=$(tr -d '\r\n' < "$KEY_FILE")
[[ -n $PUB && -n $SEED ]] || die "解析生成的测试密钥失败"

# 同时准备各宿主平台的安装包名，确保 update check / download 在 Windows、Linux、macOS 上均可端到端执行。
cp "$OUT/ferry-linux-0.20.9" "$OUT/assets/0.20.9/ferry-linux-amd64"
cp "$OUT/ferry-linux-0.20.9" "$OUT/assets/0.20.9/ferry-linux-arm64"
printf 'fake-windows-installer-0.20.9\n' > "$OUT/assets/0.20.9/Ferry_0.20.9_x64-setup.exe"
printf 'fake-macos-dmg-0.20.9-arm64\n' > "$OUT/assets/0.20.9/Ferry_0.20.9_aarch64.dmg"
printf 'fake-macos-dmg-0.20.9-x64\n' > "$OUT/assets/0.20.9/Ferry_0.20.9_x64.dmg"

(
  cd "$OUT/assets/0.20.9" || exit 1
  sha256sum ferry-linux-amd64 ferry-linux-arm64 Ferry_0.20.9_x64-setup.exe Ferry_0.20.9_aarch64.dmg Ferry_0.20.9_x64.dmg > SHA256SUMS.txt
) || die "生成 0.20.9 SHA256SUMS.txt 失败"

(
  cd "$ROOT" || exit 1
  FERRY_UPDATE_TESTKEY="$PUB" FERRY_SIGN_KEY="$SEED" \
    go run -tags testkeys ./scripts/signsums sign -key-env FERRY_SIGN_KEY -version 0.20.9 "$OUT/assets/0.20.9/SHA256SUMS.txt" >/dev/null
) || die "签发 0.20.9 SHA256SUMS.txt.sig 失败"

# 另行签发一份绑定 0.20.8 的合法签名，用于验证镜像重放旧签名降级攻击拦截。
mkdir -p "$OUT/replay-0.20.8"
cp "$OUT/ferry-linux-0.20.8" "$OUT/replay-0.20.8/ferry-linux-amd64"
printf 'fake-windows-installer-0.20.8\n' > "$OUT/replay-0.20.8/Ferry_0.20.9_x64-setup.exe"
printf 'fake-macos-dmg-0.20.8\n' > "$OUT/replay-0.20.8/Ferry_0.20.9_aarch64.dmg"
printf 'fake-macos-dmg-0.20.8\n' > "$OUT/replay-0.20.8/Ferry_0.20.9_x64.dmg"
(
  cd "$OUT/replay-0.20.8" || exit 1
  sha256sum ferry-linux-amd64 Ferry_0.20.9_x64-setup.exe Ferry_0.20.9_aarch64.dmg Ferry_0.20.9_x64.dmg > SHA256SUMS.txt
  cd "$ROOT" || exit 1
  FERRY_UPDATE_TESTKEY="$PUB" FERRY_SIGN_KEY="$SEED" \
    go run -tags testkeys ./scripts/signsums sign -key-env FERRY_SIGN_KEY -version 0.20.8 "$OUT/replay-0.20.8/SHA256SUMS.txt" >/dev/null
) || die "签发 0.20.8 重放测试签名失败"

step "启动 Linux 容器与离线 GitHub Release 模拟端"
if ! docker image inspect alpine:3.22 >/dev/null 2>&1; then
  docker pull --platform linux/amd64 alpine:3.22 >> "$LOG" 2>&1 || die "拉取 alpine:3.22 失败"
fi
MSYS_NO_PATHCONV=1 docker run -d --platform linux/amd64 --name "$CTR" \
  -p "127.0.0.1:${GH_PORT}:18891" \
  alpine:3.22 sh -c 'sleep 3600' >/dev/null 2>&1 < /dev/null || die "启动容器 $CTR 失败"

dx() { MSYS_NO_PATHCONV=1 docker exec "$CTR" sh -c "$1"; }
dx 'mkdir -p /srv/gh/0.20.9 /srv/backup /srv/replay /usr/local/bin /tmp/ferry-home'
MSYS_NO_PATHCONV=1 docker cp "$OUT/mockgh-linux" "$CTR:/usr/local/bin/mockgh" || die "复制 mockgh 失败"
MSYS_NO_PATHCONV=1 docker cp "$OUT/ferry-linux-0.20.8" "$CTR:/usr/local/bin/ferry" || die "复制 ferry-linux 失败"
tar -C "$OUT/assets/0.20.9" -cf - . | MSYS_NO_PATHCONV=1 docker exec -i "$CTR" tar -C /srv/backup -xf - || die "传入 0.20.9 资产失败"
tar -C "$OUT/replay-0.20.8" -cf - . | MSYS_NO_PATHCONV=1 docker exec -i "$CTR" tar -C /srv/replay -xf - || die "传入 0.20.8 重放资产失败"
dx 'cp -a /srv/backup/. /srv/gh/0.20.9/ && chmod 755 /usr/local/bin/mockgh /usr/local/bin/ferry'
MSYS_NO_PATHCONV=1 docker exec -d "$CTR" /usr/local/bin/mockgh 0.0.0.0:18891 0.20.9 /srv/gh >/dev/null 2>&1 < /dev/null

for _ in $(seq 1 30); do
  curl -fsS "$GH_URL/healthz" >/dev/null 2>&1 && break
  sleep 0.3
done
curl -fsS "$GH_URL/healthz" >/dev/null 2>&1 || die "mockgh 未就绪"

restore_clean_assets() {
  rm -rf "$OUT/home/updates"
  dx 'rm -rf /srv/gh/0.20.9/* /tmp/ferry-home/updates && cp -a /srv/backup/. /srv/gh/0.20.9/'
}

FT() {
  FERRY_HOME="$OUT/home" FERRY_UPDATE_BASE="$GH_URL" FERRY_UPDATE_API="$GH_URL" FERRY_UPDATE_TESTKEY="$PUB" \
    "$OUT/ferry-testkeys$EXE" "$@"
}
FR() {
  FERRY_HOME="$OUT/home" FERRY_UPDATE_BASE="$GH_URL" FERRY_UPDATE_API="$GH_URL" FERRY_UPDATE_TESTKEY="$PUB" \
    "$OUT/ferry-release$EXE" "$@"
}

step "1. 正式版密钥隔离与新版本元数据发现"
t "正式构建（无 testkeys）忽略 FERRY_UPDATE_TESTKEY 并拒绝未知签名" fail "更新包的签名不对" -- FR update download
chk=$(FT update check --json)
has "update check 识别当前版本 0.20.8" '"current":"0.20.8"' "$chk"
has "update check 识别最新版本 0.20.9 且 newer=true" '"latest":"0.20.9","newer":true' "$chk"
has "update check 拉取发布说明" '0.20.9 E2E Release Notes' "$chk"

step "2. 签名缺失、校验和篡改、版本回放降级与二进制篡改全链路拦截"
dx 'rm -f /srv/gh/0.20.9/SHA256SUMS.txt.sig'
t "缺少 SHA256SUMS.txt.sig 时拒绝下载" fail "取不到签名文件 SHA256SUMS.txt.sig" -- FT update download

restore_clean_assets
dx 'printf "\n# tampered\n" >> /srv/gh/0.20.9/SHA256SUMS.txt'
t "篡改 SHA256SUMS.txt 内容时 Ed25519 验签拒绝" fail "校验和文件和签名对不上" -- FT update download

restore_clean_assets
dx 'cp -f /srv/replay/SHA256SUMS.txt /srv/gh/0.20.9/SHA256SUMS.txt && cp -f /srv/replay/SHA256SUMS.txt.sig /srv/gh/0.20.9/SHA256SUMS.txt.sig'
t "用旧版 0.20.8 合法签名重放到 0.20.9 目录时拦截降级攻击" fail "拒绝回放降级" -- FT update download

restore_clean_assets
case "${HOST_GOOS}/${HOST_GOARCH}" in
  windows/amd64) host_asset="Ferry_0.20.9_x64-setup.exe" ;;
  darwin/arm64)  host_asset="Ferry_0.20.9_aarch64.dmg" ;;
  darwin/amd64)  host_asset="Ferry_0.20.9_x64.dmg" ;;
  linux/arm64)   host_asset="ferry-linux-arm64" ;;
  *)             host_asset="ferry-linux-amd64" ;;
esac
dx "printf 'TAMPER' | dd of=/srv/gh/0.20.9/$host_asset bs=1 seek=0 conv=notrunc status=none"
t "篡改安装包二进制时按 SHA-256 拒绝落盘" fail "下载的文件校验不对" -- FT update download
t "校验失败后本地 updates 目录不留未校验文件或 .part" ok "empty" -- bash -c 'test -z "$(ls -A "'"$OUT/home/updates"'" 2>/dev/null)" && echo empty'

restore_clean_assets
t "签名与哈希全部匹配时成功下载并记录校验和" ok "已下载并校验" -- FT update download

step "3. Linux 容器内权限保护与原地原子替换升级（0.20.8 -> 0.20.9）"
t "升级前容器内 /usr/local/bin/ferry 版本为 0.20.8" ok "ferry 0.20.8" -- dx '/usr/local/bin/ferry version'
t "非 root 用户执行 update install 时提示使用 sudo 且不破坏原程序" fail "用 sudo 运行 ferry update install" -- \
  dx "su -s /bin/sh nobody -c 'HOME=/tmp/nobody-home FERRY_HOME=/tmp/nobody-home FERRY_UPDATE_BASE=http://127.0.0.1:18891 FERRY_UPDATE_API=http://127.0.0.1:18891 FERRY_UPDATE_TESTKEY=$PUB /usr/local/bin/ferry update install'"
t "权限拒绝后 /usr/local/bin/ferry 仍完好保持 0.20.8" ok "ferry 0.20.8" -- dx '/usr/local/bin/ferry version'

t "root 执行 ferry update install 完成原子替换升级" ok "已更新 /usr/local/bin/ferry" -- \
  dx "FERRY_HOME=/tmp/ferry-home FERRY_UPDATE_BASE=http://127.0.0.1:18891 FERRY_UPDATE_API=http://127.0.0.1:18891 FERRY_UPDATE_TESTKEY=$PUB /usr/local/bin/ferry update install"
t "升级后 /usr/local/bin/ferry version 变为 0.20.9 且无残留 .new 临时文件" ok "ferry 0.20.9" -- \
  dx 'test ! -e /usr/local/bin/ferry.new && /usr/local/bin/ferry version'
t "升级到 0.20.9 后再次 update check 显示已是最新版本" ok "已是最新版本（0.20.9）" -- \
  dx "FERRY_HOME=/tmp/ferry-home FERRY_UPDATE_BASE=http://127.0.0.1:18891 FERRY_UPDATE_API=http://127.0.0.1:18891 FERRY_UPDATE_TESTKEY=$PUB /usr/local/bin/ferry update check"
