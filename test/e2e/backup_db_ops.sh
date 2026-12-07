#!/usr/bin/env bash
# Ferry 异地防勒索公钥加密备份（MinIO S3 + age X25519 + appendOnly + 全毁灾难恢复）、
# 日常数据库管理客户端（经 SSH 隧道连接内网 PostgreSQL 17 建表/改表/增删改查/筛选排序/EXPLAIN/审计 + 远程 SQLite 快照刷新）、
# 以及桌面端在线审批中心（mcp-approvals 订阅 -> 驳回 / 批准 -> mcp-exec -> patch_file 局部修改与工具组禁用）端到端测试。
set -u -o pipefail

winpwd() { pwd -W 2>/dev/null || pwd; }
E2E=$(cd "$(dirname "$0")" && winpwd)
ROOT=$(cd "$E2E/../.." && winpwd)
source "$E2E/lib.sh"
e2e_enable_finish_trap

OUT=$E2E/out/backup-db-ops
LOG=$OUT/e2e.log
IMAGE=${E2E_IMAGE:-ferry-e2e:ol9}
MINIO_IMG=${E2E_MINIO_IMAGE:-}
S3_LOCAL_IMG=ferry-e2e-s3:local
PG_IMG=${E2E_PG_IMAGE:-postgres:17}

NET=ferry-e2e-bkp-net
CTR_SRV=ferry-e2e-bkp-srv
CTR_MINIO=ferry-e2e-bkp-minio
CTR_PG=ferry-e2e-bkp-pg
SSH_PORT=${E2E_BKP_SSH_PORT:-2238}
MINIO_PORT=${E2E_BKP_MINIO_PORT:-19009}
DRV_PORT=${E2E_BKP_DRV_PORT:-18895}

rm -rf "$OUT"
mkdir -p "$OUT/home" "$OUT/agents" "$OUT/mcpdir"
: > "$LOG"

e2e_register_container "$CTR_SRV" "$CTR_MINIO" "$CTR_PG"
e2e_register_network "$NET"
docker rm -f "$CTR_SRV" "$CTR_MINIO" "$CTR_PG" >/dev/null 2>&1 || true
docker network rm "$NET" >/dev/null 2>&1 || true

EXE=$(go env GOEXE)
FERRY=$OUT/ferry$EXE
SERVEDRV=$OUT/servedrv$EXE
MKAGE=$OUT/mkage$EXE
MCPCALL=$OUT/mcpcall$EXE

step "构建 ferry、双架构 agent、servedrv、mkage 与 mcpcall"
DOCKER_GOARCH=amd64
case "$(docker info -f '{{.Architecture}}' 2>/dev/null || uname -m)" in
  aarch64|arm64) DOCKER_GOARCH=arm64 ;;
esac
(
  cd "$ROOT" || exit 1
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o "$OUT/agents/ferry-agent-linux-amd64" ./cmd/ferry-agent &&
    CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "-s -w" -o "$OUT/agents/ferry-agent-linux-arm64" ./cmd/ferry-agent &&
    mkdir -p internal/agentbin/bin &&
    cp "$OUT/agents/ferry-agent-linux-amd64" internal/agentbin/bin/ferry-agent-linux-amd64 &&
    cp "$OUT/agents/ferry-agent-linux-arm64" internal/agentbin/bin/ferry-agent-linux-arm64 &&
    go build -o "$FERRY" ./cmd/ferry &&
    go build -o "$SERVEDRV" ./test/e2e/servedrv &&
    go build -o "$MKAGE" ./test/e2e/mkage &&
    CGO_ENABLED=0 GOOS=linux GOARCH="$DOCKER_GOARCH" go build -ldflags "-s -w" -o "$OUT/mkage-linux" ./test/e2e/mkage &&
    go build -o "$MCPCALL" ./test/e2e/mcpcall &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "-X main.version=v1" -o "$OUT/demo-v1" ./test/e2e/demo
) >> "$LOG" 2>&1 || die "构建备份与数据库 E2E 二进制失败（见 $LOG）"

step "启动目标服务器、S3 对象存储与纯内网 PostgreSQL 17 容器"
for img in "$IMAGE" "$PG_IMG"; do
  if ! docker image inspect "$img" >/dev/null 2>&1; then
    if [[ $img == "$IMAGE" ]]; then
      docker build -t "$IMAGE" "$E2E" >> "$LOG" 2>&1 || die "构建 $IMAGE 失败"
    else
      docker pull "$img" >> "$LOG" 2>&1 || die "拉取 $img 失败"
    fi
  fi
done
if [[ -n $MINIO_IMG ]]; then
  if ! docker image inspect "$MINIO_IMG" >/dev/null 2>&1; then
    docker pull "$MINIO_IMG" >> "$LOG" 2>&1 || die "拉取 $MINIO_IMG 失败"
  fi
else
  mkdir -p "$OUT/s3img"
  cp "$OUT/mkage-linux" "$OUT/s3img/mkage"
  cat > "$OUT/s3img/Dockerfile" <<'EOF'
FROM scratch
COPY mkage /mkage
EXPOSE 9000
ENTRYPOINT ["/mkage"]
EOF
  docker build -t "$S3_LOCAL_IMG" "$OUT/s3img" >> "$LOG" 2>&1 || die "构建离线 SigV4 S3 测试镜像 $S3_LOCAL_IMG 失败"
fi

docker network create "$NET" >/dev/null || die "创建网络 $NET 失败"

if [[ -n $MINIO_IMG ]]; then
  MSYS_NO_PATHCONV=1 docker run -d --name "$CTR_MINIO" --network "$NET" \
    -p "127.0.0.1:${MINIO_PORT}:9000" \
    -e MINIO_ROOT_USER=minioadmin -e MINIO_ROOT_PASSWORD=minioadminpass \
    "$MINIO_IMG" server /data >/dev/null 2>&1 < /dev/null || die "启动 MinIO 失败"
else
  MSYS_NO_PATHCONV=1 docker run -d --name "$CTR_MINIO" --network "$NET" \
    -p "127.0.0.1:${MINIO_PORT}:9000" \
    "$S3_LOCAL_IMG" serve-s3 :9000 minioadmin minioadminpass >/dev/null 2>&1 < /dev/null || die "启动离线 SigV4 S3 服务失败"
fi

# PostgreSQL 仅挂载在容器网络内，不暴露宿主机端口，强制后续日常客户端经 SSH 隧道访问
MSYS_NO_PATHCONV=1 docker run -d --name "$CTR_PG" --network "$NET" \
  -e POSTGRES_PASSWORD=pgsecret -e POSTGRES_DB=opsdb \
  "$PG_IMG" >/dev/null 2>&1 < /dev/null || die "启动 PostgreSQL 失败"

MSYS_NO_PATHCONV=1 docker run -d --name "$CTR_SRV" --network "$NET" --privileged --cgroupns=host \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw \
  -p "127.0.0.1:${SSH_PORT}:22" \
  "$IMAGE" >/dev/null 2>&1 < /dev/null || die "启动目标容器失败"

ssh-keygen -t ed25519 -N '' -f "$OUT/id_test" -q
dx() { MSYS_NO_PATHCONV=1 docker exec "$CTR_SRV" sh -c "$1"; }

for _ in $(seq 1 30); do
  [[ $(dx 'systemctl is-active sshd' 2>/dev/null) == active ]] && break
  sleep 1
done
MSYS_NO_PATHCONV=1 docker exec -i "$CTR_SRV" sh -c 'cat > /root/.ssh/authorized_keys && chmod 600 /root/.ssh/authorized_keys' < "$OUT/id_test.pub"
dx 'printf "AllowTcpForwarding yes\n" > /etc/ssh/sshd_config.d/20-fwd.conf && systemctl reload sshd'

for _ in $(seq 1 30); do
  curl -fsS "http://127.0.0.1:${MINIO_PORT}/minio/health/live" >/dev/null 2>&1 && break
  sleep 0.5
done
"$MKAGE" mkbucket "http://127.0.0.1:${MINIO_PORT}" ferrybkp minioadmin minioadminpass >/dev/null || die "创建 MinIO 桶 ferrybkp 失败"

for _ in $(seq 1 30); do
  MSYS_NO_PATHCONV=1 docker exec "$CTR_PG" pg_isready -U postgres -d opsdb >/dev/null 2>&1 && break
  sleep 1
done
MSYS_NO_PATHCONV=1 docker exec "$CTR_PG" pg_isready -U postgres -d opsdb >/dev/null 2>&1 || die "PostgreSQL 未就绪"

step "1. 异地防勒索公钥加密备份（MinIO S3 + age X25519 + appendOnly）与本地全毁恢复"
AGE_PAIR=$("$MKAGE" genkey | tr -d '\r')
AGE_PUB=${AGE_PAIR%%	*}
AGE_SEC=${AGE_PAIR#*	}
[[ $AGE_PUB == age1* && $AGE_SEC == AGE-SECRET-KEY-1* ]] || die "生成 age 密钥对失败"

# 服务器上只存 S3 写入凭据，绝不存放 age 私钥 AGE_SEC
dx 'umask 077 && printf "S3_ACCESS_KEY_ID=minioadmin\nS3_SECRET_ACCESS_KEY=minioadminpass\n" > /etc/ferry-s3.env'
dx 'mkdir -p /srv/app/files && printf "doc-v1\n" > /srv/app/files/readme.txt'
dx 'python3 -c "import sqlite3; c=sqlite3.connect(\"/srv/app/state.db\"); c.execute(\"CREATE TABLE kv(k TEXT PRIMARY KEY, v TEXT)\"); c.execute(\"INSERT INTO kv VALUES (\x27token\x27, \x27ransom-safe-v1\x27)\"); c.commit()"'

cp "$OUT/demo-v1" "$OUT/mcpdir/app"
cp "$OUT/id_test" "$OUT/mcpdir/id_test"
chmod 600 "$OUT/mcpdir/id_test" 2>/dev/null || true

cat > "$OUT/mcpdir/ferry.yaml" <<EOF
version: 1
project: bkpproj
targets:
  bkp-srv:
    host: 127.0.0.1
    port: $SSH_PORT
    user: root
    identityFile: id_test
    runAs: demo
    confirm: false
apps:
  - name: app
    type: binary
    artifact: {path: app}
    service:
      env: {PORT: "18730"}
      health: {http: "http://127.0.0.1:18730/health", contains: UP, timeout: 20s}
backups:
  - name: sqldb
    sqlite: {path: /srv/app/state.db}
    envFile: /etc/ferry-s3.env
    keep: 1
    upload:
      s3:
        endpoint: http://ferry-e2e-bkp-minio:9000
        bucket: ferrybkp
        pathStyle: true
      publicKey: "$AGE_PUB"
      appendOnly: true
  - name: appfiles
    paths: [/srv/app/files]
    envFile: /etc/ferry-s3.env
    keep: 1
    upload:
      s3:
        endpoint: http://ferry-e2e-bkp-minio:9000
        bucket: ferrybkp
        pathStyle: true
      publicKey: "$AGE_PUB"
      appendOnly: true
EOF
CFG=$OUT/mcpdir/ferry.yaml
F() { MSYS_NO_PATHCONV=1 FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$FERRY" -c "$CFG" "$@"; }

t "信任目标服务器 bkp-srv 主机密钥" ok "已记录" -- F trust bkp-srv --yes
t "备份状态显示防勒索公钥加密与仅追加模式" ok "防勒索公钥加密，仅追加不删远端" -- F backup bkp-srv
t "首次执行备份并自动加密上传至 MinIO S3" ok "已传到异地" -- F backup bkp-srv run
t "本地备份完整性校验（SHA-256 + gzip）全部通过" ok "校验通过" -- F backup bkp-srv verify

FIRST_REMOTE_SQL=$(F backup bkp-srv remote sqldb --json | tr ',' '\n' | sed -n 's/.*"name":"\([^"]*\.age\)".*/\1/p' | head -1)
FIRST_REMOTE_FILES=$(F backup bkp-srv remote appfiles --json | tr ',' '\n' | sed -n 's/.*"name":"\([^"]*\.age\)".*/\1/p' | head -1)
t "MinIO 远端已生成 .age 非对称加密对象" ok "" -- test -n "$FIRST_REMOTE_SQL" -a -n "$FIRST_REMOTE_FILES"

# 修改 SQLite 为第二版并再次备份，验证本地 keep: 1 清理旧备份，但远端 appendOnly: true 保留两份！
sleep 1.2
dx 'python3 -c "import sqlite3; c=sqlite3.connect(\"/srv/app/state.db\"); c.execute(\"UPDATE kv SET v=\x27mutated-v2\x27 WHERE k=\x27token\x27\"); c.commit()"'
t "第二次执行 sqldb 备份上传" ok "已传到异地" -- F backup bkp-srv run sqldb
t "本地 keep: 1 只保留最新 1 份 sqldb 备份" ok "1" -- dx 'ls /opt/bkpproj/backups/sqldb/sqldb-*.gz 2>/dev/null | wc -l | tr -d " "'
s3_objs=$("$MKAGE" list "http://127.0.0.1:${MINIO_PORT}" ferrybkp "ferry/bkpproj/bkp-srv/sqldb/" minioadmin minioadminpass)
s3_cnt=$(printf '%s\n' "$s3_objs" | grep -c '\.age	' || true)
t "远端 appendOnly: true 完整保留新旧全部 2 份 .age 备份（防删库）" ok "2" -- echo "$s3_cnt"

# 模拟勒索/毁灭现场：彻底清空服务器本地备份目录 + 篡改破坏线上 SQLite 与文件目录
dx 'rm -rf /opt/bkpproj/backups /srv/app/files && printf "CORRUPTED_GARBAGE" > /srv/app/state.db'
t "未提供 FERRY_AGE_IDENTITY 私钥时拒绝解密取回防勒索备份" fail "FERRY_AGE_IDENTITY" -- F backup bkp-srv fetch sqldb "$FIRST_REMOTE_SQL"

fetch_with_key() { FERRY_AGE_IDENTITY="$AGE_SEC" F backup bkp-srv fetch "$@"; }
t "本机提供离线 age 私钥取回并解密第 1 版 sqldb 备份" ok "已取回服务器" -- fetch_with_key sqldb "$FIRST_REMOTE_SQL"
t "本机提供离线 age 私钥取回并解密 appfiles 备份" ok "已取回服务器" -- fetch_with_key appfiles "$FIRST_REMOTE_FILES"

PLAIN_SQL=${FIRST_REMOTE_SQL%.age}
PLAIN_FILES=${FIRST_REMOTE_FILES%.age}
t "恢复已取回的第 1 版 SQLite 数据库（--force 跳过已损坏现场预备）" ok "已恢复 sqldb" -- F backup bkp-srv restore sqldb "$PLAIN_SQL" --force -y
t "恢复已取回的应用目录文件" ok "已恢复 appfiles" -- F backup bkp-srv restore appfiles "$PLAIN_FILES" --force -y
t "灾难恢复后 SQLite 数据精确回到第 1 版（ransom-safe-v1）" ok "ransom-safe-v1" -- \
  dx 'python3 -c "import sqlite3; c=sqlite3.connect(\"/srv/app/state.db\"); print(c.execute(\"SELECT v FROM kv WHERE k=\x27token\x27\").fetchone()[0])"'
t "灾难恢复后目录文件精确回到第 1 版（doc-v1）" ok "doc-v1" -- dx 'cat /srv/app/files/readme.txt'
t "服务器全盘配置与备份目录从未落盘 age 私钥" ok "clean" -- dx '! grep -rn "AGE-SECRET-KEY-" /etc/ferry-s3.env /opt/bkpproj 2>/dev/null && echo clean'

step "2. 日常数据库管理客户端（经 SSH 隧道连接内网 PostgreSQL 17 建表/改表/增删改查/筛选/EXPLAIN/审计 + 远程 SQLite 刷新）"
t "命令行直接调用 ferry db exec 被桌面专属护栏拦截" fail "只能由 Ferry 桌面版调用" -- F db exec dummy opsdb

FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$SERVEDRV" "127.0.0.1:${DRV_PORT}" "$FERRY" >> "$LOG" 2>&1 &
e2e_register_pid "$!"
for _ in $(seq 1 30); do
  curl -fsS "http://127.0.0.1:${DRV_PORT}/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done
curl -fsS "http://127.0.0.1:${DRV_PORT}/healthz" >/dev/null 2>&1 || die "servedrv 未就绪"

srun() {
  printf '%s' "$1" | curl -fsS -X POST "http://127.0.0.1:${DRV_PORT}/run" -H "Content-Type: application/json; charset=utf-8" --data-binary @-
}
srun_any() {
  printf '%s' "$1" | curl -sS -X POST "http://127.0.0.1:${DRV_PORT}/run" -H "Content-Type: application/json; charset=utf-8" --data-binary @-
}

PG_CONN="{\"name\":\"inner-pg-e2e\",\"kind\":\"postgres\",\"host\":\"ferry-e2e-bkp-pg\",\"port\":5432,\"user\":\"postgres\",\"database\":\"opsdb\",\"savePassword\":false,\"via\":{\"config\":\"$CFG\",\"target\":\"bkp-srv\"}}"
PG_CONN_ESCAPED=$(printf '%s' "$PG_CONN" | sed 's/\\/\\\\/g; s/"/\\"/g')

# 错误密码测试
bad_test=$(srun_any "{\"args\":[\"db\",\"test\"],\"env\":{\"FERRY_DB_CONN\":\"$PG_CONN_ESCAPED\",\"FERRY_DB_NEW_PASSWORD\":\"wrongpass\"}}")
has "db test 拦截错误的数据库密码" '密码不对' "$bad_test"

# 正确密码经 SSH 隧道连通内网 PostgreSQL
ok_test=$(srun "{\"args\":[\"db\",\"test\"],\"env\":{\"FERRY_DB_CONN\":\"$PG_CONN_ESCAPED\",\"FERRY_DB_NEW_PASSWORD\":\"pgsecret\"}}")
has "db test 经 SSH 隧道连通无宿主机端口的内网 PG 17" '"viaSSH":true' "$ok_test"
has "db test 返回目标库 opsdb" '"opsdb"' "$ok_test"

# 保存连接（ID 为空新建，savePassword:false 不写宿主机凭据库）
saved_pg=$(srun "{\"args\":[\"db\",\"save\"],\"env\":{\"FERRY_DB_CONN\":\"$PG_CONN_ESCAPED\"}}")
PG_ID=$(printf '%s\n' "$saved_pg" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p' | head -1)
t "db save 保存内网数据库连接配置" ok "" -- test -n "$PG_ID"
PG_PW_ENV="FERRY_DB_PASSWORD_$(printf '%s' "$PG_ID" | tr '[:lower:]' '[:upper:]' | sed 's/[^A-Z0-9]/_/g')"

db_pg() {
  local sub=$1 req_json=$2
  local req_esc
  req_esc=$(printf '%s' "$req_json" | sed 's/\\/\\\\/g; s/"/\\"/g')
  srun "{\"args\":[\"db\",\"$sub\",\"$PG_ID\",\"opsdb\"],\"env\":{\"$PG_PW_ENV\":\"pgsecret\",\"FERRY_DB_REQ\":\"$req_esc\"}}"
}

dbs_out=$(db_pg databases '{}')
has "db databases 列出 opsdb" '"opsdb"' "$dbs_out"

# 表结构设计器：新建表 orders -> 执行 DDL -> 修改表新增列 note -> 执行 DDL
DESIGN_CREATE='{"design":{"schema":"public","name":"orders","columns":[{"name":"id","type":"int4","nullable":false},{"name":"item","type":"varchar(64)","nullable":false},{"name":"amount","type":"int4","nullable":false}],"primaryKey":["id"]}}'
ddl_create=$(db_pg design "$DESIGN_CREATE")
has "db design 生成 CREATE TABLE DDL" 'CREATE TABLE' "$ddl_create"
exec_create=$(db_pg exec '{"stmts":["CREATE TABLE \"public\".\"orders\" (\"id\" int4 NOT NULL, \"item\" varchar(64) NOT NULL, \"amount\" int4 NOT NULL, PRIMARY KEY (\"id\"))"]}')
has "db exec 执行建表 DDL 成功" '"results":[' "$exec_create"

DESIGN_ALTER='{"design":{"schema":"public","name":"orders","orig":"orders","columns":[{"name":"id","orig":"id","type":"int4","nullable":false},{"name":"item","orig":"item","type":"varchar(64)","nullable":false},{"name":"amount","orig":"amount","type":"int4","nullable":false},{"name":"note","type":"text","nullable":true}],"primaryKey":["id"]}}'
ddl_alter=$(db_pg design "$DESIGN_ALTER")
has "db design 对比现有表生成 ADD COLUMN DDL" 'ADD COLUMN' "$ddl_alter"
exec_alter=$(db_pg exec '{"stmts":["ALTER TABLE \"public\".\"orders\" ADD COLUMN \"note\" text"]}')
has "db exec 执行加列 DDL 成功" '"results":[' "$exec_alter"

# 表格行级增删改预览与应用（apply preview + apply commit）
APPLY_INS='{"schema":"public","table":"orders","preview":true,"changes":[{"op":"insert","values":{"id":"1","item":"apple","amount":"30","note":"first"}},{"op":"insert","values":{"id":"2","item":"banana","amount":"10","note":"second"}},{"op":"insert","values":{"id":"3","item":"cherry","amount":"50","note":"third"}}]}'
prev_out=$(db_pg apply "$APPLY_INS")
has "db apply preview 生成参数化预览 SQL 且不落库" 'INSERT INTO' "$prev_out"
cnt0=$(db_pg count '{"schema":"public","table":"orders"}')
has "preview 后表行数仍为 0" '"count":0' "$cnt0"

APPLY_COMMIT=${APPLY_INS/\"preview\":true/\"preview\":false}
t "db apply 提交插入 3 行数据" ok '"affected":3' -- db_pg apply "$APPLY_COMMIT"

APPLY_MIX='{"schema":"public","table":"orders","changes":[{"op":"update","key":{"id":"2"},"values":{"amount":"25"}},{"op":"delete","key":{"id":"1"}}]}'
t "db apply 提交单事务更新与删除" ok '"affected":2' -- db_pg apply "$APPLY_MIX"

# 筛选与排序浏览（amount >= 20 且按 amount 降序 -> cherry(50), banana(25)）
BROWSE_REQ='{"schema":"public","table":"orders","filters":[{"col":"amount","op":">=","value":"20"}],"sorts":[{"col":"amount","desc":true}],"limit":20}'
cnt_filtered=$(db_pg count "$BROWSE_REQ")
has "db count 按筛选条件统计出 2 行" '"count":2' "$cnt_filtered"
rows_filtered=$(db_pg rows "$BROWSE_REQ")
has "db rows 按 amount 降序返回 cherry 在 banana 之前" '"rows":[["3","cherry","50","third"],["2","banana","25","second"]]' "$rows_filtered"
lacks "db rows 已过滤掉不满足条件或已删除的 apple" 'apple' "$rows_filtered"

# EXPLAIN 执行计划
exp_out=$(db_pg explain '{"sql":"SELECT * FROM orders WHERE id = 2"}')
has "db explain 返回 PostgreSQL 查询执行计划" 'Scan' "$exp_out"

# 远程 SQLite 快照读取与在线刷新（sqlite-refresh）
SQ_CONN="{\"name\":\"remote-sqlite-e2e\",\"kind\":\"sqlite\",\"file\":\"/srv/app/state.db\",\"via\":{\"config\":\"$CFG\",\"target\":\"bkp-srv\"}}"
SQ_CONN_ESC=$(printf '%s' "$SQ_CONN" | sed 's/\\/\\\\/g; s/"/\\"/g')
saved_sq=$(srun "{\"args\":[\"db\",\"save\"],\"env\":{\"FERRY_DB_CONN\":\"$SQ_CONN_ESC\"}}")
SQ_ID=$(printf '%s\n' "$saved_sq" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p' | head -1)
sq_rows1=$(srun "{\"args\":[\"db\",\"rows\",\"$SQ_ID\",\"\"],\"env\":{\"FERRY_DB_REQ\":\"{\\\"table\\\":\\\"kv\\\",\\\"limit\\\":10}\"}}")
has "远程 SQLite 首次打开读取当前快照值 ransom-safe-v1" 'ransom-safe-v1' "$sq_rows1"
dx 'python3 -c "import sqlite3; c=sqlite3.connect(\"/srv/app/state.db\"); c.execute(\"UPDATE kv SET v=\x27sqlite-refreshed-v3\x27 WHERE k=\x27token\x27\"); c.commit()"'
srun "{\"args\":[\"db\",\"sqlite-refresh\",\"$SQ_ID\"]}" >/dev/null
sq_rows2=$(srun "{\"args\":[\"db\",\"rows\",\"$SQ_ID\",\"\"],\"env\":{\"FERRY_DB_REQ\":\"{\\\"table\\\":\\\"kv\\\",\\\"limit\\\":10}\"}}")
has "db sqlite-refresh 拉取远端更新后的新快照值" 'sqlite-refreshed-v3' "$sq_rows2"

# 等待后台远程审计落盘并检查服务器审计日志
sleep 1
t "经 SSH 隧道的数据库写操作已记入服务器 db-exec 审计" ok '"kind":"db-exec"' -- F audit bkp-srv --kind db-exec --json

step "3. 桌面端在线审批中心（mcp-approvals -> 驳回 / 批准 -> mcp-exec）、patch_file 与工具模块开关"
FERRY_HOME="$OUT/home" FERRY_SETTINGS_VALUE='{"mcp":{"allowChanges":true}}' "$FERRY" settings save >/dev/null || die "开启 allowChanges 失败"
# 同步失效常驻 serve 内的设置缓存并订阅在线审批流
srun '{"args":["settings","save"],"env":{"FERRY_SETTINGS_VALUE":"{\"mcp\":{\"allowChanges\":true}}"}}' >/dev/null
curl -fsS -X POST "http://127.0.0.1:${DRV_PORT}/bg" -H "Content-Type: application/json" -d '{"args":["mcp-approvals"]}' >/dev/null || die "订阅 mcp-approvals 失败"
sleep 0.4

dx 'mkdir -p /srv/conf && printf "worker_processes 2;\nkeepalive_timeout 65;\n# dup_line\n# dup_line\n" > /srv/conf/nginx-demo.conf && chmod 640 /srv/conf/nginx-demo.conf'

# 3a. patch_file 唯一匹配预检保护：存在多处相同 old_text 时在预检阶段直接拦截且不改原文件
t "patch_file 遇到多处重复匹配且未开 replace_all 时拒绝修改" fail "没有执行局部修改文件" -- \
  env FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$MCPCALL" "$FERRY" "$OUT/mcpdir" \
  patch_file '{"target":"bkp-srv","path":"/srv/conf/nginx-demo.conf","old_text":"# dup_line","new_text":"# changed","reason":"test ambiguous"}'
t "重复匹配被拒后服务器重复行保持原样" ok "2" -- dx 'grep -c "^# dup_line$" /srv/conf/nginx-demo.conf | tr -d " "'

# 3b. 桌面在线审批：人工驳回（reject）
MCP_REJ_OUT=$OUT/mcp-reject.out
FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$MCPCALL" "$FERRY" "$OUT/mcpdir" \
  patch_file '{"target":"bkp-srv","path":"/srv/conf/nginx-demo.conf","old_text":"worker_processes 2;","new_text":"worker_processes 8;","reason":"scale workers"}' \
  > "$MCP_REJ_OUT" 2>&1 &
MCP_REJ_PID=$!
e2e_register_pid "$MCP_REJ_PID"

REJ_ID=""
for _ in $(seq 1 40); do
  ev=$(curl -fsS "http://127.0.0.1:${DRV_PORT}/events")
  REJ_ID=$(printf '%s\n' "$ev" | grep '"kind":"mcp-request"' | tail -n 1 | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  [[ -n $REJ_ID ]] && break
  sleep 0.25
done
t "桌面端 mcp-approvals 实时收到待确认的 patch_file 请求" ok "" -- test -n "$REJ_ID"
srun "{\"args\":[\"mcp-decide\",\"$REJ_ID\",\"reject\",\"--note\",\"E2E-desktop-operator-rejected\"]}" >/dev/null
wait "$MCP_REJ_PID"
rej_rc=$?
t "桌面端驳回后 MCP 客户端返回失败且带回驳回原因" ok "E2E-desktop-operator-rejected" -- bash -c 'test "'"$rej_rc"'" -ne 0 && cat "'"$MCP_REJ_OUT"'"'
t "驳回后服务器原文件纹丝未动" ok "worker_processes 2;" -- dx 'head -n 1 /srv/conf/nginx-demo.conf'

# 3c. 桌面在线审批：人工批准（approve）-> 统一执行器 mcp-exec -> 回传 done
MCP_APP_OUT=$OUT/mcp-approve.out
FERRY_HOME="$OUT/home" FERRY_AGENT_DIR="$OUT/agents" "$MCPCALL" "$FERRY" "$OUT/mcpdir" \
  patch_file '{"target":"bkp-srv","path":"/srv/conf/nginx-demo.conf","old_text":"worker_processes 2;","new_text":"worker_processes 8;","reason":"scale workers approved"}' \
  > "$MCP_APP_OUT" 2>&1 &
MCP_APP_PID=$!
e2e_register_pid "$MCP_APP_PID"

APP_ID=""
APP_REQ_LINE=""
for _ in $(seq 1 40); do
  ev=$(curl -fsS "http://127.0.0.1:${DRV_PORT}/events")
  line=$(printf '%s\n' "$ev" | grep '"kind":"mcp-request"' | tail -n 1)
  cand=$(printf '%s\n' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  if [[ -n $cand && $cand != "$REJ_ID" ]]; then
    APP_ID=$cand
    APP_REQ_LINE=$line
    break
  fi
  sleep 0.25
done
t "桌面端收到第二次待批准请求" ok "" -- test -n "$APP_ID"
srun "{\"args\":[\"mcp-decide\",\"$APP_ID\",\"approve\"]}" >/dev/null
APP_REQ_ESC=$(printf '%s' "$APP_REQ_LINE" | sed 's/\\/\\\\/g; s/"/\\"/g')
exec_res=$(srun "{\"args\":[\"mcp-exec\",\"-c\",\"$CFG\",\"bkp-srv\"],\"env\":{\"FERRY_MCP_REQ\":\"$APP_REQ_ESC\"}}")
has "mcp-exec 统一执行器完成远端 patch_file" '"ok":true' "$exec_res"
srun "{\"args\":[\"mcp-decide\",\"$APP_ID\",\"done\"],\"env\":{\"FERRY_MCP_OUTCOME\":\"{\\\"ok\\\":true,\\\"data\\\":{\\\"patched\\\":true}}\"}}" >/dev/null
wait "$MCP_APP_PID"
app_rc=$?
t "桌面端回传 done 后 MCP 客户端正常退出并收到结果" ok '"patched": true' -- bash -c 'test "'"$app_rc"'" -eq 0 && cat "'"$MCP_APP_OUT"'"'
t "patch_file 局部替换生效、保留 640 权限并自动生成备份文件" ok "worker_processes 8;|640|1" -- \
  dx 'printf "%s|%s|%s\n" "$(head -n 1 /srv/conf/nginx-demo.conf)" "$(stat -c "%a" /srv/conf/nginx-demo.conf)" "$(ls /srv/conf/nginx-demo.conf.ferry-bak-* 2>/dev/null | wc -l | tr -d " ")"'

# 3d. DisabledToolGroups 关闭 files 工具组后拦截该组工具，但保留核心工具可用
srun '{"args":["settings","save"],"env":{"FERRY_SETTINGS_VALUE":"{\"mcp\":{\"allowChanges\":true,\"disabledToolGroups\":[\"files\"]}}"}}' >/dev/null
t "关闭 files 工具模块后调用 files_list 被拒绝" fail "" -- \
  env FERRY_HOME="$OUT/home" "$MCPCALL" "$FERRY" "$OUT/mcpdir" files_list '{"target":"bkp-srv","path":"/srv/conf"}'
t "关闭 files 工具模块后核心工具 list_projects 仍正常可用" ok "bkpproj" -- \
  env FERRY_HOME="$OUT/home" "$MCPCALL" "$FERRY" "$OUT/mcpdir" list_projects '{}'

curl -sS -X POST "http://127.0.0.1:${DRV_PORT}/quit" >/dev/null 2>&1 || true
