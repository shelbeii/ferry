#!/usr/bin/env bash
# Ferry E2E 公共断言与生命周期管理基础库。
# 设计目标：
#   1. 杜绝 EXIT trap 吞掉失败断言退出码（FAILED > 0 必返回非零退出码，准备期 die 保留原退出码）；
#   2. 统一登记并清理测试容器、Docker 网络与宿主机后台子进程（KEEP=1 时保留容器供排查）；
#   3. 提供要求正向成功退出码的否定断言 t_lacks、带耗时上界的 t_within，以及不停机采样校验 zd_verify_sample。

PASS=${PASS:-0}
FAILED=${FAILED:-0}
E2E_CONTAINERS=()
E2E_NETWORKS=()
E2E_PIDS=()
E2E_CLEANUP_FNS=()

winpwd() { pwd -W 2>/dev/null || pwd; }
step() { printf '\n== %s\n' "$*"; }
die() { echo "错误：$*" >&2; exit 2; }

e2e_register_container() { E2E_CONTAINERS+=("$@"); }
e2e_register_network() { E2E_NETWORKS+=("$@"); }
e2e_register_pid() { E2E_PIDS+=("$@"); }
e2e_register_cleanup() { E2E_CLEANUP_FNS+=("$@"); }

e2e_finish() {
  local ec=$?
  trap - EXIT
  local fn p
  for fn in "${E2E_CLEANUP_FNS[@]}"; do
    [[ -n $fn ]] && "$fn" >/dev/null 2>&1 || true
  done
  if (( ${#E2E_PIDS[@]} > 0 )); then
    for p in "${E2E_PIDS[@]}"; do
      [[ -n $p ]] && kill "$p" >/dev/null 2>&1 || true
    done
    for p in "${E2E_PIDS[@]}"; do
      [[ -n $p ]] && wait "$p" >/dev/null 2>&1 || true
    done
  fi
  if [[ ${KEEP:-} != 1 ]]; then
    if (( ${#E2E_CONTAINERS[@]} > 0 )); then
      docker rm -f "${E2E_CONTAINERS[@]}" >/dev/null 2>&1 || true
    fi
    if (( ${#E2E_NETWORKS[@]} > 0 )); then
      docker network rm "${E2E_NETWORKS[@]}" >/dev/null 2>&1 || true
    fi
  fi
  if [[ -n ${LOG:-} ]]; then
    printf '\n通过 %d，失败 %d（详细输出：%s）\n' "$PASS" "$FAILED" "$LOG"
  else
    printf '\n通过 %d，失败 %d\n' "$PASS" "$FAILED"
  fi
  if (( ec != 0 )); then
    exit "$ec"
  fi
  (( FAILED == 0 )) || exit 1
}

e2e_enable_finish_trap() {
  trap e2e_finish EXIT
}

# t <描述> <ok|fail> <输出须包含（可空）> -- <命令…>
t() {
  local desc=$1 want=$2 needle=$3
  shift 4
  local out rc good=1
  out=$("$@" 2>&1)
  rc=$?
  if [[ -n ${LOG:-} ]]; then
    printf '\n### %s\n$ %s\n%s\n(rc=%d)\n' "$desc" "$*" "$out" "$rc" >> "$LOG"
  fi
  [[ $want == ok && $rc -ne 0 ]] && good=0
  [[ $want == fail && $rc -eq 0 ]] && good=0
  [[ -n $needle && $out != *"$needle"* ]] && good=0
  if (( good )); then
    PASS=$((PASS + 1))
    echo "  ✔ $desc"
  else
    FAILED=$((FAILED + 1))
    echo "  ✗ $desc（rc=$rc，期望 $want${needle:+，包含「$needle」}）"
    echo "$out" | tail -n 15 | sed 's/^/      /'
  fi
}

# t_lacks <描述> <正向须含（可空）> <不能包含> -- <命令…>
# 先强制验证命令本身成功（rc == 0）且包含正向业务标志，再验证输出不包含禁止文本，杜绝命令崩溃被误判为“未出现异常”。
t_lacks() {
  local desc=$1 must_have=$2 forbidden=$3
  if [[ ${4:-} != "--" ]]; then
    FAILED=$((FAILED + 1))
    echo "  ✗ $desc（t_lacks 调用语法错误：第 4 个参数必须是 --，实际是「${4:-}」）"
    return 0
  fi
  shift 4
  local out rc reason=""
  out=$("$@" 2>&1)
  rc=$?
  if [[ -n ${LOG:-} ]]; then
    printf '\n### %s\n$ %s\n%s\n(rc=%d)\n' "$desc" "$*" "$out" "$rc" >> "$LOG"
  fi
  if (( rc != 0 )); then
    reason="rc=$rc，期望命令成功(0)"
  elif [[ -n $must_have && $out != *"$must_have"* ]]; then
    reason="缺少正向输出「$must_have」"
  elif [[ $out == *"$forbidden"* ]]; then
    reason="输出中不该有「$forbidden」"
  fi
  if [[ -z $reason ]]; then
    PASS=$((PASS + 1))
    echo "  ✔ $desc"
  else
    FAILED=$((FAILED + 1))
    echo "  ✗ $desc（$reason）"
    echo "$out" | tail -n 15 | sed 's/^/      /'
  fi
}

# t_within <秒数上限> <描述> <ok|fail> <输出须包含（可空）> -- <命令…>
t_within() {
  local max_sec=$1 desc=$2 want=$3 needle=$4
  shift 5
  local out rc t0=$SECONDS elapsed good=1
  out=$("$@" 2>&1)
  rc=$?
  elapsed=$((SECONDS - t0))
  if [[ -n ${LOG:-} ]]; then
    printf '\n### %s\n$ %s\n%s\n(rc=%d, elapsed=%ds)\n' "$desc" "$*" "$out" "$rc" "$elapsed" >> "$LOG"
  fi
  [[ $want == ok && $rc -ne 0 ]] && good=0
  [[ $want == fail && $rc -eq 0 ]] && good=0
  [[ -n $needle && $out != *"$needle"* ]] && good=0
  (( elapsed > max_sec )) && good=0
  if (( good )); then
    PASS=$((PASS + 1))
    echo "  ✔ $desc（${elapsed}s <= ${max_sec}s）"
  else
    FAILED=$((FAILED + 1))
    echo "  ✗ $desc（rc=$rc，耗时 ${elapsed}s/上限 ${max_sec}s，期望 $want${needle:+，包含「$needle」}）"
    echo "$out" | tail -n 15 | sed 's/^/      /'
  fi
}

# has <描述> <须包含> <文本>
has() {
  if [[ $3 == *"$2"* ]]; then
    PASS=$((PASS + 1))
    echo "  ✔ $1"
  else
    FAILED=$((FAILED + 1))
    echo "  ✗ $1（输出中没有「$2」）"
  fi
}

# lacks <描述> <不能包含> <文本>
lacks() {
  if [[ $3 != *"$2"* ]]; then
    PASS=$((PASS + 1))
    echo "  ✔ $1"
  else
    FAILED=$((FAILED + 1))
    echo "  ✗ $1（输出中不该有「$2」）"
  fi
}

# zd_verify_sample <采样文本> [最少请求数=15] [期望正文前缀="UP "]
# 严格校验不停机发布采样结果：
#   1. 必须以 done 收尾（证明压测完整覆盖切换前中后窗口）；
#   2. 总采样数 >= min_reqs（0 次请求严禁通过）；
#   3. 所有采样行均须为 "200|<前缀>..."。
zd_verify_sample() {
  local content=$1 min_reqs=${2:-15} body_prefix=${3:-"UP "}
  local total=0 bad=0 has_done=0 line code body
  while IFS= read -r line || [[ -n $line ]]; do
    line=${line%$'\r'}
    [[ -z $line ]] && continue
    if [[ $line == "done" ]]; then
      has_done=1
      continue
    fi
    if [[ $line == "timeout" ]]; then
      echo "压测探针超时未收到停止信号" >&2
      return 1
    fi
    total=$((total + 1))
    code=${line%%|*}
    body=${line#*|}
    if [[ $code != "200" || $body != "${body_prefix}"* ]]; then
      bad=$((bad + 1))
    fi
  done <<< "$content"

  echo "采样统计：请求 ${total} 次，失败 ${bad} 次，完成标记=${has_done}"
  (( has_done == 1 && total >= min_reqs && bad == 0 ))
}
