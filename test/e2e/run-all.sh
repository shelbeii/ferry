#!/usr/bin/env bash
# Ferry 全量端到端测试总控入口（达到正式发版验收标准）：
#   bash test/e2e/run-all.sh                     # 按序执行全部 10 大 E2E 套件（零遗漏、任一失败总退出码必为 1）
#   bash test/e2e/run-all.sh --fast              # 快速门禁子集（selfcheck + update + software-custom + sudo）
#   bash test/e2e/run-all.sh --suite <名称>      # 单独或多次指定套件（如 --suite docker-apps --suite network-fleet）
set -u -o pipefail

winpwd() { pwd -W 2>/dev/null || pwd; }
E2E=$(cd "$(dirname "$0")" && winpwd)
ROOT=$(cd "$E2E/../.." && winpwd)

MODE="full"
SELECTED=()

usage() {
  cat <<'EOF'
用法：
  bash test/e2e/run-all.sh                     运行全部发版级 E2E 套件
  bash test/e2e/run-all.sh --fast              运行 PR 快速门禁子集
  bash test/e2e/run-all.sh --suite <suite>     运行指定套件（可多次传入）

可选套件名：
  selfcheck | update | software-custom | database-migration | database-native |
  docker-apps | network-fleet | backup-db-ops | sudo | jdk | runtimes | core
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --fast)
      MODE="fast"
      shift
      ;;
    --suite)
      [[ $# -ge 2 ]] || { usage >&2; exit 2; }
      MODE="custom"
      SELECTED+=("$2")
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "未知参数：$1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

case "$MODE" in
  full)
    SUITES=(
      selfcheck
      update
      software-custom
      database-migration
      database-native
      docker-apps
      network-fleet
      backup-db-ops
      runtimes
      core
    )
    ;;
  fast)
    SUITES=(
      selfcheck
      update
      software-custom
      sudo
    )
    ;;
  custom)
    SUITES=("${SELECTED[@]}")
    ;;
esac

SUMMARY_DIR=$E2E/out/run-all
mkdir -p "$SUMMARY_DIR"

NAMES=()
STATUSES=()
TIMES=()
LOGS=()
TOTAL_FAIL=0
START_ALL=$SECONDS

run_suite() {
  local name=$1
  local cmd="" log_file="$SUMMARY_DIR/${name}.stdout.log"
  case "$name" in
    selfcheck)          cmd="bash \"$E2E/selfcheck.sh\"" ;;
    update)             cmd="bash \"$E2E/update_e2e.sh\"" ;;
    software-custom)    cmd="bash \"$E2E/software-custom.sh\"" ;;
    database-migration) cmd="bash \"$E2E/database-migration.sh\"" ;;
    database-native)    cmd="bash \"$E2E/database-native-migration.sh\"" ;;
    docker-apps)        cmd="bash \"$E2E/docker_apps.sh\"" ;;
    network-fleet)      cmd="bash \"$E2E/network_fleet.sh\"" ;;
    backup-db-ops)      cmd="bash \"$E2E/backup_db_ops.sh\"" ;;
    sudo)               cmd="E2E_SUDO_ONLY=1 bash \"$E2E/run.sh\"" ;;
    jdk)                cmd="E2E_JDK_ONLY=1 bash \"$E2E/run.sh\"" ;;
    runtimes)           cmd="E2E_RUNTIME_ONLY=1 bash \"$E2E/run.sh\"" ;;
    core)               cmd="bash \"$E2E/run.sh\"" ;;
    *)
      echo "未知套件名：$name" >&2
      usage >&2
      exit 2
      ;;
  esac

  printf '\n================================================================\n'
  printf '>>> 开始套件：%-22s\n' "$name"
  printf '================================================================\n'
  local t0=$SECONDS rc=0
  (cd "$ROOT" && eval "$cmd") 2>&1 | tee "$log_file"
  rc=${PIPESTATUS[0]}
  local dt=$((SECONDS - t0))

  NAMES+=("$name")
  TIMES+=("${dt}s")
  LOGS+=("$log_file")
  if (( rc == 0 )); then
    STATUSES+=("PASS")
    printf '<<< 套件通过：%s（%ds）\n' "$name" "$dt"
  else
    STATUSES+=("FAIL(rc=$rc)")
    TOTAL_FAIL=$((TOTAL_FAIL + 1))
    printf '<<< 套件失败：%s（rc=%d，%ds，日志：%s）\n' "$name" "$rc" "$dt" "$log_file"
  fi
}

for s in "${SUITES[@]}"; do
  run_suite "$s"
done

TOTAL_ELAPSED=$((SECONDS - START_ALL))
printf '\n================================================================\n'
printf 'Ferry E2E 汇总报告（总耗时 %ds）\n' "$TOTAL_ELAPSED"
printf '================================================================\n'
printf '%-22s %-14s %-10s %s\n' "SUITE" "STATUS" "TIME" "STDOUT LOG"
printf '%-22s %-14s %-10s %s\n' "----------------------" "--------------" "----------" "------------------------------"
for i in "${!NAMES[@]}"; do
  printf '%-22s %-14s %-10s %s\n' "${NAMES[$i]}" "${STATUSES[$i]}" "${TIMES[$i]}" "${LOGS[$i]}"
done
printf '================================================================\n'

if (( TOTAL_FAIL > 0 )); then
  printf '结果：%d / %d 个套件失败，未达到发版门禁标准！\n' "$TOTAL_FAIL" "${#NAMES[@]}"
  exit 1
fi
printf '结果：全部 %d 个套件零失败通过，达到发版门禁标准！\n' "${#NAMES[@]}"
exit 0
