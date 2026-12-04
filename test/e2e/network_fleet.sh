#!/usr/bin/env bash
# Ferry 网络拓扑（ProxyJump 跳板内网、SSH 隧道 -L/--vhost/-R/-D、ssh-config 解析）、
# 新建向导（detect -> create -> 真本地 build + 变量展开）与多机编排（hooks.once/secrets、rollout.drain、回滚钩子、批量启停）E2E 测试。
set -u -o pipefail

winpwd() { pwd -W 2>/dev/null || pwd; }
E2E=$(cd "$(dirname "$0")" && winpwd)
ROOT=$(cd "$E2E/../.." && winpwd)
source "$E2E/lib.sh"
e2e_enable_finish_trap

OUT=$E2E/out/network-fleet
LOG=$OUT/e2e.log
IMAGE=${E2E_IMAGE:-ferry-e2e:ol9}
NET_PUB=ferry-e2e-nf-pub
NET_INT=ferry-e2e-nf-int
CTR_JUMP=ferry-e2e-nf-jump
CTR_B=ferry-e2e-nf-b
CTR_INNER=ferry-e2e-nf-inner
PORT_JUMP=${E2E_NF_JUMP_PORT:-2236}
PORT_B=${E2E_NF_B_PORT:-2237}
DRV_PORT=${E2E_NF_DRV_PORT:-18893}
HOST_SVC_PORT=${E2E_NF_HOST_PORT:-18894}

rm -rf "$OUT"
mkdir -p "$OUT/home" "$OUT/agents"
: > "$LOG"

e2e_register_container "$CTR_INNER" "$CTR_B" "$CTR_JUMP"
e2e_register_network "$NET_INT" "$NET_PUB"
docker rm -f "$CTR_INNER" "$CTR_B" "$CTR_JUMP" >/dev/null 2>&1 || true
docker network rm "$NET_INT" "$NET_PUB" >/dev/null 2>&1 || true

EXE=$(go env GOEXE)
FERRY=$OUT/ferry$EXE
SERVEDRV=$OUT/servedrv$EXE
MOCKGH=$OUT/mockgh$EXE

step "构建 ferry、双架构 agent、测试服务与常驻 serve 驱动"
(
  cd "$ROOT" || exit 1
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o "$OUT/agents/ferry-agent-linux-amd64" ./cmd/ferry-agent &&
    CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "-s -w" -o "$OUT/agents/ferry-agent-linux-arm64" ./cmd/ferry-agent &&
    mkdir -p internal/agentbin/bin &&
    cp "$OUT/agents/ferry-agent-linux-amd64" internal/agentbin/bin/ferry-agent-linux-amd64 &&
    cp "$OUT/agents/ferry-agent-linux-arm64" internal/agentbin/bin/ferry-agent-linux-arm64 &&
    go build -o "$FERRY" ./cmd/ferry &&
    go build -o "$SERVEDRV" ./test/e2e/servedrv &&
    go build -o "$MOCKGH" ./test/e2e/mockgh &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "-X main.version=v1" -o "$OUT/demo-v1" ./test/e2e/demo &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "-X main.version=v2" -o "$OUT/demo-v2" ./test/e2e/demo
) >> "$LOG" 2>&1 || die "构建网络与多机 E2E 二进制失败（见 $LOG）"

step "启动跳板机、第二节点与纯内网隔离节点（--internal 无宿主机端口映射）"
if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
  docker build -t "$IMAGE" "$E2E" >> "$LOG" 2>&1 || die "构建镜像 $IMAGE 失败"
fi
docker network create "$NET_PUB" >/dev/null || die "创建外部网络失败"
docker network create --internal "$NET_INT" >/dev/null || die "创建纯内网失败"

MSYS_NO_PATHCONV=1 docker run -d --name "$CTR_JUMP" --network "$NET_PUB" --privileged --cgroupns=host \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw -p "127.0.0.1:${PORT_JUMP}:22" "$IMAGE" >/dev/null || die "启动跳板机失败"
docker network connect "$NET_INT" "$CTR_JUMP" || die "跳板机接入内网失败"

MSYS_NO_PATHCONV=1 docker run -d --name "$CTR_B" --network "$NET_PUB" --privileged --cgroupns=host \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw -p "127.0.0.1:${PORT_B}:22" "$IMAGE" >/dev/null || die "启动节点 b 失败"

MSYS_NO_PATHCONV=1 docker run -d --name "$CTR_INNER" --network "$NET_INT" --privileged --cgroupns=host \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw "$IMAGE" >/dev/null || die "启动纯内网节点失败"

ssh-keygen -t ed25519 -N '' -f "$OUT/id_test" -q
for c in "$CTR_JUMP" "$CTR_B" "$CTR_INNER"; do
  for _ in $(seq 1 30); do
    [[ $(MSYS_NO_PATHCONV=1 docker exec "$c" systemctl is-active sshd 2>/dev/null) == active ]] && break
    sleep 1
  done
  MSYS_NO_PATHCONV=1 docker exec -i "$c" sh -c 'cat > /root/.ssh/authorized_keys && chmod 600 /root/.ssh/authorized_keys' < "$OUT/id_test.pub"
  # 允许跳板机 sshd 处理本地/反向/动态端口转发
  MSYS_NO_PATHCONV=1 docker exec "$c" sh -c 'printf "AllowTcpForwarding yes\nGatewayPorts no\n" > /etc/ssh/sshd_config.d/20-fwd.conf && systemctl reload sshd'
done

INNER_IP=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET_INT\").IPAddress}}" "$CTR_INNER")
[[ -n $INNER_IP ]] || die "读取纯内网节点 IP 失败"

dx_jump()  { MSYS_NO_PATHCONV=1 docker exec "$CTR_JUMP" sh -c "$1"; }
dx_b()     { MSYS_NO_PATHCONV=1 docker exec "$CTR_B" sh -c "$1"; }
dx_inner() { MSYS_NO_PATHCONV=1 docker exec "$CTR_INNER" sh -c "$1"; }

step "1. 新建项目向导闭环：detect -> create -> 真本地构建（无 --skip-build）与内置/命令行变量展开"
PROJ=$OUT/realproj
mkdir -p "$PROJ"
cat > "$PROJ/go.mod" <<'EOF'
module example.com/realproj

go 1.22
EOF
cat > "$PROJ/main.go" <<'EOF'
package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "18710"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("REAL_BUILD_OK\n"))
	})
	mux.HandleFunc("/meta", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "REL=%s|GIT=%s|TAG=%s|HOST=%s\n",
			os.Getenv("APP_RELEASE"), os.Getenv("APP_GIT"), os.Getenv("CUSTOM_TAG"), r.Host)
	})
	_ = http.ListenAndServe(":"+port, mux)
}
EOF
(
  cd "$PROJ" || exit 1
  git init -q &&
    git config user.email "e2e@ferry.test" &&
    git config user.name "Ferry E2E" &&
    git add go.mod main.go &&
    git commit -q -m "initial realproj commit"
) || die "初始化 realproj Git 仓库失败"
GIT_SHORT=$(git -C "$PROJ" rev-parse --short HEAD)

detect_json=$(FERRY_HOME="$OUT/home" "$FERRY" detect "$PROJ" --json)
has "ferry detect 识别本地 Go 工程" '"apps":[' "$detect_json"
has "ferry detect 生成 go build 构建命令建议" 'go build' "$detect_json"

CREATE_SPEC=$(cat <<EOF
{
  "projectDir": "$PROJ",
  "project": "realproj",
  "targets": [
    {
      "name": "nf-jump",
      "host": "127.0.0.1",
      "port": $PORT_JUMP,
      "user": "root",
      "auth": "key",
      "identityFile": "$OUT/id_test",
      "runAs": "demo",
      "vars": {"custom_tag": "default-tag"}
    }
  ],
  "apps": [
    {
      "name": "realapp",
      "type": "binary",
      "workdir": ".",
      "command": "go build -o dist/realapp .",
      "env": {"CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "amd64"},
      "artifact": "dist/realapp",
      "port": 18710,
      "health": "http",
      "healthUrl": "http://127.0.0.1:18710/health",
      "serviceEnv": {
        "PORT": "18710",
        "APP_RELEASE": "\${release}",
        "APP_GIT": "\${git.short}",
        "CUSTOM_TAG": "\${custom_tag}"
      }
    }
  ]
}
EOF
)
t "ferry create 生成合法的 ferry.yaml" ok '"path":' -- \
  env FERRY_HOME="$OUT/home" FERRY_CREATE_VALUE="$CREATE_SPEC" "$FERRY" create -c "$PROJ/ferry.yaml" --json

FP() { MSYS_NO_PATHCONV=1 FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$FERRY" -c "$PROJ/ferry.yaml" "$@"; }
t "信任 nf-jump 主机公钥" ok "已记录" -- FP trust nf-jump --yes
t "部署前本地尚未生成构建产物 dist/realapp" ok "absent" -- bash -c 'test ! -e "'"$PROJ/dist/realapp"'" && echo absent'
t "执行不带 --skip-build 的真实本地构建并部署（含 --var 覆盖）" ok "部署完成" -- \
  FP deploy nf-jump realapp --var custom_tag=cli-override-42 -y
t "真实本地构建已产出 dist/realapp" ok "built" -- bash -c 'test -s "'"$PROJ/dist/realapp"'" && echo built'
t "部署后的服务健康接口返回 REAL_BUILD_OK" ok "REAL_BUILD_OK" -- dx_jump 'curl -fsS http://127.0.0.1:18710/health'
meta_out=$(dx_jump 'curl -fsS http://127.0.0.1:18710/meta')
has "内置变量 \${git.short} 注入真实 Git 提交短哈希" "GIT=$GIT_SHORT" "$meta_out"
has "命令行 --var 覆盖配置默认变量" "TAG=cli-override-42" "$meta_out"
t "内置变量 \${release} 注入非空发布号" ok "" -- bash -c '[[ "'"$meta_out"'" =~ REL=20[0-9]{6}-[0-9]{6}- ]]'

step "2. 多机编排：hooks.once 单次迁移钩子 + 钩子密钥隔离注入 + rollout.drain 摘流恢复 + 回滚前后钩子"
cp "$OUT/demo-v1" "$OUT/fleet-svc"
cat > "$OUT/fleet.yaml" <<EOF
version: 1
project: fleetproj
rollout:
  batch: 1
  drain:
    before: "printf 'drain-before-%s\n' '\${target.name}' >> /tmp/ferry-drain.log"
    after: "printf 'drain-after-%s\n' '\${target.name}' >> /tmp/ferry-drain.log"
    wait: 1s
targets:
  nf-a:
    host: 127.0.0.1
    port: $PORT_JUMP
    user: root
    identityFile: id_test
    runAs: demo
    confirm: false
  nf-b:
    host: 127.0.0.1
    port: $PORT_B
    user: root
    identityFile: id_test
    runAs: demo
    confirm: false
apps:
  - name: svc
    type: binary
    artifact: {path: fleet-svc}
    service:
      env: {PORT: "18715"}
      secrets: [MIGRATE_SECRET]
      health: {http: "http://127.0.0.1:18715/health", contains: UP, timeout: 20s}
    hooks:
      beforeSwitch:
        - run: "printf 'once-%s\n' \"\$(hostname)\" >> /tmp/ferry-once.log && printf '%s' \"\$MIGRATE_SECRET\" | sha256sum | cut -d' ' -f1 > /tmp/ferry-hook-secret.sha256"
          user: root
          once: true
          secrets: [MIGRATE_SECRET]
      beforeRollback:
        - run: "printf 'before-rb\n' >> /tmp/ferry-rb.log"
          user: root
      afterRollback:
        - run: "printf 'after-rb\n' >> /tmp/ferry-rb.log"
          user: root
EOF
FF() { FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$FERRY" -c "$OUT/fleet.yaml" "$@"; }
t "信任多机目标 nf-b" ok "已记录" -- FF trust nf-b --yes

HOOK_SEC="hook_super_secret_val_99"
HOOK_SEC_SHA=$(printf '%s' "$HOOK_SEC" | sha256sum | awk '{print $1}')
save_hook_sec() { FERRY_SECRET_VALUE="$HOOK_SEC" FF secrets "$@"; }
t "写入 nf-a 应用密钥" ok "已保存" -- save_hook_sec nf-a set svc MIGRATE_SECRET
t "写入 nf-b 应用密钥" ok "已保存" -- save_hook_sec nf-b set svc MIGRATE_SECRET

t "多目标首次部署 svc v1（nf-a,nf-b）" ok "部署完成" -- FF deploy nf-a,nf-b svc --skip-build -y
dx_jump 'rm -f /tmp/ferry-once.log /tmp/ferry-drain.log /tmp/ferry-rb.log'
dx_b    'rm -f /tmp/ferry-once.log /tmp/ferry-drain.log /tmp/ferry-rb.log'
cp "$OUT/demo-v2" "$OUT/fleet-svc"
t "多目标滚动升级 svc v2（触发 once 钩子与 drain 摘流恢复）" ok "部署完成" -- FF deploy nf-a,nf-b svc --skip-build -y
t "hooks.once: true 仅在首个目标 nf-a 执行 1 次" ok "1" -- dx_jump 'wc -l < /tmp/ferry-once.log | tr -d " "'
t "hooks.once: true 在其余目标 nf-b 被准确跳过" ok "skipped" -- dx_b 'test ! -e /tmp/ferry-once.log && echo skipped'
t "hooks.secrets 向钩子注入准确的密钥值" ok "$HOOK_SEC_SHA" -- dx_jump 'cat /tmp/ferry-hook-secret.sha256'
t "rollout.drain 在 nf-a 依次执行摘流与恢复" ok "drain-before-nf-a|drain-after-nf-a" -- dx_jump 'paste -sd"|" /tmp/ferry-drain.log'
t "rollout.drain 在 nf-b 依次执行摘流与恢复" ok "drain-before-nf-b|drain-after-nf-b" -- dx_b 'paste -sd"|" /tmp/ferry-drain.log'

t "多目标批量回滚 nf-a,nf-b 到 v1" ok "回滚" -- FF rollback nf-a,nf-b svc -y
t "回滚后 nf-a 恢复 v1 且依次执行 beforeRollback/afterRollback" ok "UP v1|before-rb|after-rb" -- \
  dx_jump 'printf "%s|%s\n" "$(curl -fsS http://127.0.0.1:18715/health)" "$(paste -sd"|" /tmp/ferry-rb.log)"'
t "回滚后 nf-b 恢复 v1 且依次执行 beforeRollback/afterRollback" ok "UP v1|before-rb|after-rb" -- \
  dx_b 'printf "%s|%s\n" "$(curl -fsS http://127.0.0.1:18715/health)" "$(paste -sd"|" /tmp/ferry-rb.log)"'
t "钩子密钥明文未泄露到测试日志" ok "clean" -- bash -c '! grep -Fq "'"$HOOK_SEC"'" "'"$LOG"'" && echo clean'

step "3. 多机批量运维命令（preflight / status / stop / start）与单节点不可达部分失败退出码"
t "多机批量 preflight nf-a,nf-b 通过" ok "nf-b" -- FF preflight nf-a,nf-b svc
st_both=$(FF status nf-a,nf-b svc --json)
has "多机 status --json 包含 nf-a 运行态" '"target":"nf-a"' "$st_both"
has "多机 status --json 包含 nf-b 运行态" '"target":"nf-b"' "$st_both"
t "多机批量 stop nf-a,nf-b" ok "" -- FF stop nf-a,nf-b svc -y
t "stop 后两台节点服务均已停止" ok "inactive|inactive" -- \
  bash -c 'printf "%s|%s\n" "$(MSYS_NO_PATHCONV=1 docker exec "'"$CTR_JUMP"'" systemctl is-active fleetproj-svc)" "$(MSYS_NO_PATHCONV=1 docker exec "'"$CTR_B"'" systemctl is-active fleetproj-svc)"'
t "多机批量 start nf-a,nf-b" ok "" -- FF start nf-a,nf-b svc -y
t "start 后两台节点均恢复健康响应" ok "UP v1|UP v1" -- \
  bash -c 'printf "%s|%s\n" "$(MSYS_NO_PATHCONV=1 docker exec "'"$CTR_JUMP"'" curl -fsS http://127.0.0.1:18715/health)" "$(MSYS_NO_PATHCONV=1 docker exec "'"$CTR_B"'" curl -fsS http://127.0.0.1:18715/health)"'

cat "$OUT/fleet.yaml" > "$OUT/fleet-partial.yaml"
# 插入一个端口不可达的节点 nf-dead，验证部分失败时返回非零退出码
python_or_awk_insert() {
  awk '
    /^apps:/ {
      print "  nf-dead:"
      print "    host: 127.0.0.1"
      print "    port: 2299"
      print "    user: root"
      print "    identityFile: id_test"
      print "    runAs: demo"
      print "    confirm: false"
    }
    { print }
  ' "$OUT/fleet.yaml" > "$OUT/fleet-partial.yaml"
}
python_or_awk_insert
t "多机 status 含不可达节点时必须非零退出并标出失败目标" fail "nf-dead" -- \
  env FERRY_HOME="$OUT/home" "$FERRY" -c "$OUT/fleet-partial.yaml" status nf-a,nf-dead svc

step "4. ssh-config 解析、ProxyJump 穿透纯内网部署、文件搜索与 SSH 隧道（-L/--vhost/-R/-D）"
cat > "$OUT/sample_ssh_config" <<EOF
Host jump-box
  HostName 127.0.0.1
  Port $PORT_JUMP
  User root

Host inner-prod
  HostName $INNER_IP
  User root
  ProxyJump jump-box
  ProxyCommand sh -c "touch $OUT/pwned-by-proxycommand"
EOF
ssh_cfg_json=$(FERRY_HOME="$OUT/home" "$FERRY" ssh-config list "$OUT/sample_ssh_config" --json)
has "ssh-config list 解析出内网主机别名与 ProxyJump" '"proxyJump":"jump-box"' "$ssh_cfg_json"
has "ssh-config list 标记已安全忽略 ProxyCommand" '"ignoredProxyCommand":true' "$ssh_cfg_json"
t "ssh-config list 绝不执行 ProxyCommand" ok "safe" -- bash -c 'test ! -e "'"$OUT/pwned-by-proxycommand"'" && echo safe'

cp "$PROJ/dist/realapp" "$OUT/inner-app"
cat > "$OUT/jump.yaml" <<EOF
version: 1
project: jumpproj
targets:
  nf-jump:
    host: 127.0.0.1
    port: $PORT_JUMP
    user: root
    identityFile: id_test
    runAs: demo
    confirm: false
  nf-inner:
    host: $INNER_IP
    port: 22
    user: root
    identityFile: id_test
    jump: nf-jump
    runAs: demo
    confirm: false
apps:
  - name: innerapi
    type: binary
    artifact: {path: inner-app}
    service:
      env: {PORT: "18720"}
      health: {http: "http://127.0.0.1:18720/health", contains: REAL_BUILD_OK, timeout: 20s}
EOF
FJ() { MSYS_NO_PATHCONV=1 FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$FERRY" -c "$OUT/jump.yaml" "$@"; }
t "经跳板机 nf-jump 核对并信任纯内网节点 nf-inner 主机公钥" ok "已记录" -- FJ trust nf-inner --yes
t "经 ProxyJump 将应用部署到无公网/宿主机端口的纯内网节点 nf-inner" ok "部署完成" -- FJ deploy nf-inner innerapi --skip-build -y
t "纯内网节点 nf-inner 服务启动正常" ok "REAL_BUILD_OK" -- dx_inner 'curl -fsS http://127.0.0.1:18720/health'

dx_inner 'mkdir -p /srv/search-area/sub && printf "alpha\nINNER_SECRET_TOKEN_77\nomega\n" > /srv/search-area/sub/target-notes.txt'
t "经 ProxyJump 按文件名搜索内网服务器文件" ok "target-notes.txt" -- FJ files search nf-inner /srv/search-area --q target-notes --mode name --json
t "经 ProxyJump 按文件内容搜索内网服务器文件" ok "INNER_SECRET_TOKEN_77" -- FJ files search nf-inner /srv/search-area --q INNER_SECRET_TOKEN_77 --mode content --json

# 启动本机 HTTP 桩用于验证反向隧道 (-R)
mkdir -p "$OUT/host-web/1.0.0"
printf 'host-reverse-ok\n' > "$OUT/host-web/1.0.0/ping.txt"
"$MOCKGH" "127.0.0.1:${HOST_SVC_PORT}" 1.0.0 "$OUT/host-web" >/dev/null 2>&1 &
e2e_register_pid "$!"
FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$SERVEDRV" "127.0.0.1:${DRV_PORT}" "$FERRY" >> "$LOG" 2>&1 &
e2e_register_pid "$!"
for _ in $(seq 1 30); do
  curl -fsS "http://127.0.0.1:${DRV_PORT}/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done
curl -fsS "http://127.0.0.1:${DRV_PORT}/healthz" >/dev/null 2>&1 || die "servedrv 未就绪"

srun() {
  curl -fsS -X POST "http://127.0.0.1:${DRV_PORT}/run" -H "Content-Type: application/json" -d "$1"
}

# 4a. 本地转发 (-L) + --vhost 穿透两跳到 nf-inner:18720 并改写 Host 头
fwd_l=$(srun "{\"args\":[\"-c\",\"$OUT/jump.yaml\",\"forward\",\"nf-inner\",\"18720\",\"--vhost\",\"internal.corp.test\"]}")
LPORT=$(printf '%s\n' "$fwd_l" | sed -n 's/.*"local":\([0-9][0-9]*\).*/\1/p' | head -1)
t "开启经跳板机的本地端口转发 (-L + --vhost)" ok "" -- test -n "$LPORT"
t "访问本机转发端口直达纯内网服务且自动改写 Host 为 vhost 域名" ok "HOST=internal.corp.test" -- \
  curl -fsS "http://127.0.0.1:${LPORT}/meta"

# 4b. 反向转发 (-R)：让服务器回连宿主机本地服务
fwd_r=$(srun "{\"args\":[\"-c\",\"$OUT/jump.yaml\",\"forward\",\"reverse\",\"nf-jump\",\"18792\",\"127.0.0.1:${HOST_SVC_PORT}\"]}")
has "开启 SSH 反向端口转发 (-R)" '"kind":"reverse"' "$fwd_r"
t "服务器容器内经反向隧道访问宿主机本地 HTTP 服务成功" ok "ok" -- dx_jump 'curl -fsS http://127.0.0.1:18792/healthz'

# 4c. 动态 SOCKS5 代理 (-D)：宿主机经 SOCKS5 直接访问纯内网 IP
fwd_d=$(srun "{\"args\":[\"-c\",\"$OUT/jump.yaml\",\"forward\",\"socks\",\"nf-jump\"]}")
SPORT=$(printf '%s\n' "$fwd_d" | sed -n 's/.*"local":\([0-9][0-9]*\).*/\1/p' | head -1)
t "开启 SSH 动态 SOCKS5 代理 (-D)" ok "" -- test -n "$SPORT"
t "经 SOCKS5 代理直接访问无公网路由的纯内网容器 IP" ok "REAL_BUILD_OK" -- \
  curl -fsS --socks5-hostname "127.0.0.1:${SPORT}" "http://${INNER_IP}:18720/health"

# 4d. 列出并一键关闭全部活跃隧道
fwd_list=$(srun "{\"args\":[\"-c\",\"$OUT/jump.yaml\",\"forward\",\"list\"]}")
has "forward list 包含 local 转发记录" '"kind":"local"' "$fwd_list"
has "forward list 包含 reverse 转发记录" '"kind":"reverse"' "$fwd_list"
has "forward list 包含 socks 转发记录" '"kind":"socks"' "$fwd_list"
fwd_close=$(srun "{\"args\":[\"-c\",\"$OUT/jump.yaml\",\"forward\",\"close\"]}")
has "forward close 关闭全部 3 条活跃隧道" '"closed":3' "$fwd_close"
t "关闭隧道后原本地转发端口立即不可连接" fail "" -- curl -fsS --connect-timeout 2 "http://127.0.0.1:${LPORT}/meta"

curl -sS -X POST "http://127.0.0.1:${DRV_PORT}/quit" >/dev/null 2>&1 || true
