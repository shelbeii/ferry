#!/usr/bin/env bash
# Docker（type: docker）与 Docker Compose（type: compose）真实端到端测试。
# 目标容器内运行完整的 systemd + sshd + Docker Engine + Docker Compose v2。
# 不会修改本机 Ferry 数据目录或真实服务器（FERRY_HOME 与凭据库均完全隔离）。
set -uo pipefail
cd "$(dirname "$0")"
source "./lib.sh"
E2E=$(winpwd)
ROOT=$(cd ../.. && winpwd)
OUT=$E2E/out/docker-e2e
LOG=$OUT/e2e.log
export MSYS_NO_PATHCONV=1
export FERRY_KEYRING_SERVICE=ferry-e2e-docker-test
export FERRY_AGENT_DIR="$OUT/agents"
IMAGE=ferry-e2e:docker
CTR=ferry-e2e-docker-host
SSH_PORT=2229

rm -rf "$OUT"
mkdir -p "$OUT/home" "$OUT/agents" "$OUT/app" "$OUT/compose" "$OUT/job"
: > "$LOG"
e2e_register_container "$CTR"
e2e_enable_finish_trap

dx() { docker exec "$CTR" sh -c "$1"; }
F() { FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$FERRY" -c "$OUT/ferry.yaml" "$@"; }
F_secret() { local envname=$1 varname=$2; shift 2; env "${envname}=${!varname}" FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$FERRY" -c "$OUT/ferry.yaml" "$@"; }
FC() { FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$FERRY" -c "$OUT/compose-ferry.yaml" "$@"; }
FC_secret() { local envname=$1 varname=$2; shift 2; env "${envname}=${!varname}" FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$FERRY" -c "$OUT/compose-ferry.yaml" "$@"; }

step "构建 ferry、ferry-agent 与容器测试服务"
command -v docker >/dev/null || die "需要 docker"
docker info >/dev/null 2>&1 || die "docker 没有运行"

EXE=$(go env GOEXE)
FERRY="$OUT/ferry$EXE"
(
  cd "$ROOT" || exit 1
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$OUT/agents/ferry-agent-linux-amd64" ./cmd/ferry-agent || exit 1
  go build -o "$FERRY" ./cmd/ferry || exit 1
) || die "构建 ferry / agent 失败"

# 编写监听 0.0.0.0:8080 的微型 Go 测试服务（用于容器内部）
cat > "$OUT/app/main.go" <<'EOF'
package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--seed" {
		time.Sleep(4*time.Second)
		fmt.Println("seed-complete")
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--oneshot" {
		fmt.Println("oneshot-done", os.Getenv("JOB_TAG"))
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--sleep" {
		fmt.Println("registry-ok", os.Getenv("JOB_TAG"))
		for {
			time.Sleep(time.Hour)
		}
	}
	port := os.Getenv("LISTEN_PORT")
	if port == "" {
		port = "8080"
	}
	http.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		b, _ := os.ReadFile("/app/version.txt")
		fmt.Fprintln(w, "UP", strings.TrimSpace(string(b)))
	})
	http.HandleFunc("/env-digest", func(w http.ResponseWriter, r *http.Request) {
		val, ok := os.LookupEnv(r.URL.Query().Get("name"))
		if !ok {
			fmt.Fprintln(w, "unset")
			return
		}
		fmt.Fprintf(w, "%x\n", sha256.Sum256([]byte(val)))
	})
	http.HandleFunc("/conf", func(w http.ResponseWriter, _ *http.Request) {
		b, err := os.ReadFile("/app/conf/app.txt")
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		w.Write(b)
	})
	http.HandleFunc("/data", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			_ = os.WriteFile("/data/marker.txt", []byte(r.URL.Query().Get("v")), 0o644)
			fmt.Fprintln(w, "saved")
			return
		}
		b, err := os.ReadFile("/data/marker.txt")
		if err != nil {
			http.Error(w, "missing", 404)
			return
		}
		w.Write(b)
	})
	fmt.Println("docker-demo listening on :" + port)
	if err := http.ListenAndServe("0.0.0.0:"+port, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
EOF
(
  cd "$OUT/app" || exit 1
  go mod init dockerdemo >/dev/null 2>&1 || true
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$OUT/app/server" . || exit 1
) || die "构建容器测试服务失败"

# 生成一个 3MB 稳定基座文件，确保 v1 -> v2 增量层复用效果可验证
head -c 3145728 /dev/zero | tr '\0' 'A' > "$OUT/app/base.bin"
printf 'v1\n' > "$OUT/app/version.txt"
printf 'conf-v1\n' > "$OUT/app/app.txt"
cat > "$OUT/app/Dockerfile" <<'EOF'
FROM scratch
WORKDIR /app
COPY base.bin /app/base.bin
COPY server /app/server
COPY version.txt /app/version.txt
EXPOSE 8080
ENTRYPOINT ["/app/server"]
EOF

# 构建一个纯离线微型基础镜像，用于测试 transfer: registry、第三方容器与 Compose oneShot 服务
mkdir -p "$OUT/baseimg"
cp "$OUT/app/server" "$OUT/baseimg/server"
cat > "$OUT/baseimg/Dockerfile" <<'EOF'
FROM scratch
COPY server /server
ENTRYPOINT ["/server"]
EOF
docker build --platform linux/amd64 -t ferry-e2e-base:local "$OUT/baseimg" >> "$LOG" 2>&1 || die "构建离线测试镜像 ferry-e2e-base:local 失败"

step "准备 systemd + Docker Engine 目标容器"
if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
  if ! docker image inspect ferry-e2e:ol9 >/dev/null 2>&1; then
    docker build -t ferry-e2e:ol9 "$E2E" >> "$LOG" 2>&1 || die "构建基础镜像 ferry-e2e:ol9 失败（见 $LOG）"
  fi
  docker build -f "$E2E/Dockerfile.docker" -t "$IMAGE" "$E2E" >> "$LOG" 2>&1 || die "构建 $IMAGE 失败（见 $LOG）"
fi
docker rm -f "$CTR" >/dev/null 2>&1 || true
docker run -d --name "$CTR" --privileged --cgroupns=host \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw \
  -v /var/lib/docker \
  -p "127.0.0.1:${SSH_PORT}:22" \
  "$IMAGE" >/dev/null || die "启动 $CTR 失败"

ssh-keygen -t ed25519 -N '' -f "$OUT/id_test" -q
PUB=$(cat "$OUT/id_test.pub")
for i in $(seq 1 40); do
  if dx "systemctl is-active sshd >/dev/null 2>&1 && docker info >/dev/null 2>&1"; then
    break
  fi
  sleep 1
done
dx "docker info >/dev/null 2>&1" || die "目标容器内 dockerd 未启动"
dx "printf '%s\n' '$PUB' > /root/.ssh/authorized_keys && chmod 600 /root/.ssh/authorized_keys"
dx "printf '%s\n' '$PUB' > /home/deployer/.ssh/authorized_keys && chown deployer: /home/deployer/.ssh/authorized_keys && chmod 600 /home/deployer/.ssh/authorized_keys"
# 将纯离线基础镜像灌入目标 DinD，不依赖任何外网仓库
docker save --platform linux/amd64 ferry-e2e-base:local | docker exec -i "$CTR" docker load >> "$LOG" 2>&1 || die "预加载 ferry-e2e-base:local 到目标容器失败"
# 启动一个无关的第三方容器，确保 software 页仍能发现它，但绝不泄露 Ferry 托管容器
dx "docker run -d --name thirdparty-demo ferry-e2e-base:local --sleep >/dev/null" || die "启动第三方测试容器 thirdparty-demo 失败"

cat > "$OUT/ferry.yaml" <<EOF
version: 1
project: e2edock
targets:
  dhost:
    host: 127.0.0.1
    port: ${SSH_PORT}
    user: root
    identityFile: id_test
    keepReleases: 2
    confirm: false
apps:
  - name: api
    type: docker
    order: 10
    docker:
      build: app
      transfer: save
      ports: ["127.0.0.1:18601:8080"]
      volumes:
        - "\${data}:/data"
        - "\${running}/app.txt:/app/conf/app.txt:ro"
      stopTimeout: 10s
      logMaxSize: 10m
    artifact:
      files:
        - {from: app/app.txt, to: app.txt}
    service:
      env:
        APP_ENV: e2e
      secrets: [TEST_TOKEN]
      health: {http: "http://127.0.0.1:18601/health", timeout: 30s, stable: 1s}

  - name: zdapi
    type: docker
    order: 20
    docker:
      build: app
      transfer: save
      ports: ["127.0.0.1:\${port}:8080"]
      stopTimeout: 10s
    service:
      user: demo
      zeroDowntime: {ports: [18610, 18611], listen: 18609, drain: 1s}
      health: {http: "http://127.0.0.1:\${port}/health", timeout: 30s, stable: 1s}

  - name: task
    type: docker
    order: 30
    docker:
      build: app
      transfer: save
      command: ["--oneshot"]
    service:
      env: {JOB_TAG: "batch-ok"}
    job:
      schedule: ["yearly"]
      timeout: 30s

  - name: regapp
    type: docker
    order: 40
    docker:
      image: ferry-e2e-base:local
      transfer: registry
      pull: never
      command: ["--sleep"]
    service:
      health: {stable: 1s}
EOF

F trust dhost -y >> "$LOG" 2>&1 || die "trust 失败"

step "1. type: docker 预检、增量直传（save）、FastPath、回滚、密钥轮换与隔离检查"
t "配置校验通过" ok '' -- F validate
t "preflight 检测目标 Docker Engine 与 Compose" ok '预检通过' -- F preflight dhost api

secret_v1="ferry-dock-s3cr\$t'\" space"
secret_v2="ferry-dock-rotated\$99"
expect_digest() {
  local port=$1 key=$2 varname=$3
  local expect_val=${!varname}
  local want got
  want=$(printf '%s' "$expect_val" | sha256sum | cut -d' ' -f1)
  got=$(dx "curl -fsS --max-time 5 'http://127.0.0.1:${port}/env-digest?name=${key}'")
  [[ "$got" == "$want" ]]
}

t "首次部署 api（v1，save 增量模式 + secrets + files + data 卷）" ok '部署完成' -- \
  F_secret FERRY_SECRET_API_TEST_TOKEN secret_v1 deploy dhost api -v -y
t "v1 /health 返回 UP v1" ok 'UP v1' -- dx "curl -fsS http://127.0.0.1:18601/health"
t "v1 /conf 读取附带文件 conf-v1" ok 'conf-v1' -- dx "curl -fsS http://127.0.0.1:18601/conf"
t "v1 收到准确的应用密钥（含 \$、引号和空格）" ok '' -- expect_digest 18601 TEST_TOKEN secret_v1
t "持久化卷 \${data} 可写" ok 'saved' -- dx "curl -fsS -X POST 'http://127.0.0.1:18601/data?v=persisted-ok'"

# 修改顶层 version.txt 和 app.txt，验证 v2 复用基座层
printf 'v2\n' > "$OUT/app/version.txt"
printf 'conf-v2\n' > "$OUT/app/app.txt"
t "第二次部署 api（v2，只改顶层，必须命中镜像增量层复用）" ok '复用' -- \
  F_secret FERRY_SECRET_API_TEST_TOKEN secret_v1 deploy dhost api -v -y
t "v2 /health 返回 UP v2" ok 'UP v2' -- dx "curl -fsS http://127.0.0.1:18601/health"
t "v2 /conf 更新为 conf-v2" ok 'conf-v2' -- dx "curl -fsS http://127.0.0.1:18601/conf"
t "跨版本切换后 \${data} 持久化数据完好" ok 'persisted-ok' -- dx "curl -fsS http://127.0.0.1:18601/data"

# 镜像未变再次部署，验证 0 字节 FastPath
t "第三次部署 api（镜像未变，命中 0 字节 FastPath）" ok '0 字节跳过上传' -- \
  F_secret FERRY_SECRET_API_TEST_TOKEN secret_v1 deploy dhost api -v -y

# 密钥轮换（不重新构建）
t "保存轮换后的容器密钥" ok '已保存' -- F_secret FERRY_SECRET_VALUE secret_v2 secrets dhost set api TEST_TOKEN
t "推送新密钥并重启容器" ok '服务已重启' -- F secrets dhost push api
t "容器重启后读取到轮换后的新密钥" ok '' -- expect_digest 18601 TEST_TOKEN secret_v2

# 验证 status / app-info / logs / software / portcheck
t "status 显示运行中且健康" ok '健康' -- F status dhost api
t "app-info 包含容器详情与已应用密钥名" ok '"appliedSecrets":["TEST_TOKEN"]' -- F app-info dhost api --json
t "logs 可直接读取容器标准输出" ok 'docker-demo listening' -- F logs dhost api -n 50
t_lacks "已部署容器再次 changes 预览（portcheck）不会误报端口自冲突" '"app":"api"' '"ports":[' -- F changes dhost api --json
dx "docker run -d --name port-occupier -p 127.0.0.1:18699:8080 ferry-e2e-base:local >/dev/null"
sed 's/18601/18699/g' "$OUT/ferry.yaml" > "$OUT/ferry-conflict.yaml"
t "其他容器占用目标端口时 changes 预览（portcheck）准确报出容器占用冲突" ok '端口 18699 已被 Docker 容器' -- env FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$FERRY" -c "$OUT/ferry-conflict.yaml" changes dhost api --json
dx "docker rm -f port-occupier >/dev/null 2>&1 || true"
t_lacks "software 列表保留第三方容器且不泄露 Ferry 托管容器" '"thirdparty-demo"' 'e2edock-api' -- F software dhost --json
t "部署 transfer: registry（pull: never）纯镜像应用" ok '部署完成' -- F deploy dhost regapp -y
t "registry 应用日志正常输出" ok 'registry-ok' -- F logs dhost regapp -n 20

# 回滚到上一版本（v2）
t "回滚 api 到上一版本" ok '回滚完成' -- F rollback dhost api -y
t "回滚后恢复上一版本的密钥" ok '' -- expect_digest 18601 TEST_TOKEN secret_v1

step "2. type: docker 不停机双槽位发布（zeroDowntime）与定时任务（job）"
NGX=$E2E/.cache/nginx-1.30.5-x86_64-linux
if [[ ! -s $NGX ]]; then
  mkdir -p "$E2E/.cache"
  curl -fsSL -o "$NGX.tmp" https://jirutka.github.io/nginx-binaries/nginx-1.30.5-x86_64-linux && mv "$NGX.tmp" "$NGX" || die "下载 nginx 失败"
fi
t "导入静态 nginx 供 Docker 不停机前置代理使用" ok 'nginx' -- F runtime import --nginx "$NGX"
docker cp "$E2E/zd_traffic.sh" "$CTR:/tmp/zt.sh" >/dev/null
printf 'zd-v1\n' > "$OUT/app/version.txt"
t "部署 zdapi v1（槽位 a + 统一监听 18609）" ok '部署完成' -- F deploy dhost zdapi -y
t "zdapi 统一入口（18609）响应 UP zd-v1" ok 'UP zd-v1' -- dx "curl -fsS http://127.0.0.1:18609/health"

printf 'zd-v2\n' > "$OUT/app/version.txt"
docker_zd_cutover() {
  local sample
  dx "rm -f /tmp/dzt /tmp/dzt.stop && setsid sh /tmp/zt.sh http://127.0.0.1:18609/health /tmp/dzt /tmp/dzt.stop >/dev/null 2>&1 < /dev/null &"
  sleep 0.4
  F deploy dhost zdapi -y || { dx "touch /tmp/dzt.stop" || true; return 1; }
  dx "touch /tmp/dzt.stop"
  for _ in $(seq 1 80); do dx "grep -qx done /tmp/dzt 2>/dev/null" && break; sleep 0.2; done
  sample=$(dx "cat /tmp/dzt 2>/dev/null || true")
  zd_verify_sample "$sample" 15 "UP zd-"
}
t "部署 zdapi v2 期间统一入口持续请求零失败" ok '失败 0 次' -- docker_zd_cutover
t "zdapi 统一入口（18609）已切换到 UP zd-v2" ok 'UP zd-v2' -- dx "curl -fsS http://127.0.0.1:18609/health"
t "zdapi 槽位 b（18611）响应 UP zd-v2 且旧槽位 a 已停用" ok 'UP zd-v2' -- bash -c 'docker exec "'"$CTR"'" curl -fsS http://127.0.0.1:18611/health && ! docker exec "'"$CTR"'" curl -fsS --max-time 1 http://127.0.0.1:18610/health >/dev/null 2>&1'

t "部署 Docker 定时任务 task" ok '部署完成' -- F deploy dhost task -y
t "手动触发 Docker 定时任务运行一次" ok '' -- F run-job dhost task
t "定时任务日志包含预期输出" ok 'oneshot-done batch-ok' -- F logs dhost task -n 50

step "3. type: compose 端到端部署、Compose ps 状态、密钥轮换与回滚"
cp "$OUT/app/server" "$OUT/compose/server"
cp "$OUT/app/base.bin" "$OUT/compose/base.bin"
printf 'cmp-v1\n' > "$OUT/compose/version.txt"
cat > "$OUT/compose/Dockerfile" <<'EOF'
FROM scratch
WORKDIR /app
COPY base.bin /app/base.bin
COPY server /app/server
COPY version.txt /app/version.txt
EXPOSE 8080
ENTRYPOINT ["/app/server"]
EOF
cat > "$OUT/compose/compose.yaml" <<'EOF'
services:
  api:
    build: .
    ports:
      - "127.0.0.1:18621:8080"
    volumes:
      - "${data}:/data"
    environment:
      - STACK_ENV=${STACK_ENV}
  seed:
    image: ferry-e2e-base:local
    command: ["--seed"]
    deploy:
      replicas: 2
  debug:
    image: ferry-e2e-base:local
    profiles: ["debug"]
  migrate:
    image: ferry-e2e-base:local
    command: ["--oneshot"]
EOF
cat > "$OUT/compose-ferry.yaml" <<EOF
version: 1
project: e2ecmp
targets:
  dhost:
    host: 127.0.0.1
    port: ${SSH_PORT}
    user: root
    identityFile: id_test
    keepReleases: 2
    confirm: false
apps:
  - name: stack
    type: compose
    compose:
      file: compose/compose.yaml
      transfer: save
      pull: missing
      secretsServices: [api]
      oneShotServices: [migrate]
      completionServices: [seed]
      stopTimeout: 10s
    service:
      env:
        STACK_ENV: prod-stack
      secrets: [CMP_SECRET]
      health: {http: "http://127.0.0.1:18621/health", timeout: 45s, stable: 1s}
EOF

cmp_sec1='  compose-s3cr$t`"\'\''-v1  '
cmp_sec2='compose-s3cr$t-v2'
t "部署 Compose 栈 v1（本地 build + oneShot migrate + secrets + \${data}）" ok '部署完成' -- \
  FC_secret FERRY_SECRET_STACK_CMP_SECRET cmp_sec1 deploy dhost stack -v -y
t "应用探针可提前通过，部署成功时两个 seed 副本必须都已正常退出" ok '' -- dx 'test "$(docker ps -aq --filter label=com.docker.compose.service=seed --filter exited=0 | wc -l)" -eq 2'
t "未启用的 debug profile 不启动" ok '' -- dx 'test -z "$(docker ps -aq --filter label=com.docker.compose.service=debug)"'
t "Compose api 返回 UP cmp-v1" ok 'UP cmp-v1' -- dx "curl -fsS http://127.0.0.1:18621/health"
t "Compose api 收到未转义的原始密钥（保留 \$、反引号、引号与首尾空格）" ok '' -- expect_digest 18621 CMP_SECRET cmp_sec1
cmp_status=$(FC status dhost stack --json 2>&1)
has "Compose status 包含 running 的 api 子服务" '"service":"api"' "$cmp_status"
has "Compose status 包含 oneShot migrate 子服务" '"service":"migrate"' "$cmp_status"
has "Compose stack 整体处于 active 运行态" '"active":"active"' "$cmp_status"
t "Compose app-info 列出已应用密钥名" ok '"appliedSecrets":["CMP_SECRET"]' -- FC app-info dhost stack --json
t "Compose 按子服务 api 读取容器日志" ok 'docker-demo listening' -- FC logs dhost stack --service api -n 50
t "Compose 按子服务 api 搜索关键字日志" ok 'docker-demo listening' -- FC logs dhost stack --service api --grep listening
t "Compose 按子服务 migrate 读取一次性任务日志" ok 'oneshot-done' -- FC logs dhost stack --service migrate -n 20
t "禁止将 .ferry-compose-runtime.env 作为应用日志读取" fail '' -- FC logs dhost stack --log .ferry-compose-runtime.env
t "移除一个已完成的 seed 副本" ok '' -- dx 'docker rm "$(docker ps -aq --filter label=com.docker.compose.service=seed | head -n 1)"'
t "Compose status 检出缺少 seed 副本" ok '副本数不符' -- FC status dhost stack --json

# 修改顶层再发布 Compose v2，验证增量层复用与回滚
printf 'cmp-v2\n' > "$OUT/compose/version.txt"
t "部署 Compose 栈 v2（增量层复用）" ok '复用' -- \
  FC_secret FERRY_SECRET_STACK_CMP_SECRET cmp_sec1 deploy dhost stack -v -y
t "Compose v2 返回 UP cmp-v2" ok 'UP cmp-v2' -- dx "curl -fsS http://127.0.0.1:18621/health"

# Compose 密钥独立轮换
t "保存 Compose 轮换密钥" ok '已保存' -- FC_secret FERRY_SECRET_VALUE cmp_sec2 secrets dhost set stack CMP_SECRET
t "推送 Compose 新密钥并重启栈" ok '服务已重启' -- FC secrets dhost push stack
t "Compose api 读取到轮换后的新密钥" ok '' -- expect_digest 18621 CMP_SECRET cmp_sec2

# Compose 回滚到 v1
t "回滚 Compose 栈到 v1" ok '回滚完成' -- FC rollback dhost stack -y
t "Compose 回滚后恢复 UP cmp-v1" ok 'UP cmp-v1' -- dx "curl -fsS http://127.0.0.1:18621/health"
t "Compose 回滚后恢复 v1 密钥" ok '' -- expect_digest 18621 CMP_SECRET cmp_sec1

# 密钥防泄露最终审计：日志、systemd 单元、app-info 均绝不能出现任何密钥明文
no_secret_leaks() {
  for s in "$secret_v1" "$secret_v2" "$cmp_sec1" "$cmp_sec2"; do
    if grep -qF -- "$s" "$LOG"; then
      echo "LEAK in LOG: $s"
      return 1
    fi
    if printf '%s' "$s" | docker exec -i "$CTR" sh -c 'needle=$(cat); grep -rnF -- "$needle" /etc/systemd/system/e2edock* /etc/systemd/system/e2ecmp* 2>/dev/null'; then
      echo "LEAK in systemd unit: $s"
      return 1
    fi
  done
}
t "全程日志与 systemd 单元零密钥明文泄露" ok '' -- no_secret_leaks

# 清理测试凭据
F secrets dhost unset api TEST_TOKEN >/dev/null 2>&1 || true
FC secrets dhost unset stack CMP_SECRET >/dev/null 2>&1 || true
