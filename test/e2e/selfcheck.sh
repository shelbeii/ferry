#!/usr/bin/env bash
# E2E 测试运行器与严格断言自检：验证不存在“断言失败仍退出 0 / 0 请求误判通过 / 命令报错被反向断言放行”的假绿灯。
set -uo pipefail
cd "$(dirname "$0")"
source "./lib.sh"
LOG=""
e2e_enable_finish_trap

step "E2E 框架防假绿灯回归自检"

# 1. 验证失败断言后即使跟 true，EXIT trap 依然返回退出码 1（修复原 docker_apps.sh / software-custom.sh 漏洞）
sub_fail_exit() {
  (
    source "./lib.sh"
    LOG=""
    e2e_enable_finish_trap
    t "故意失败的断言" ok "impossible-needle" -- echo "actual-output"
    true
  ) >/dev/null 2>&1
  [[ $? -eq 1 ]]
}
t "断言失败且末尾命令为 true 时，子套件退出码必为 1" ok "" -- sub_fail_exit

# 2. 验证显式 exit 0 分支（如专项早退）在有失败断言时仍被拦截为退出码 1
sub_early_exit0() {
  (
    source "./lib.sh"
    LOG=""
    e2e_enable_finish_trap
    t "故意失败的早退断言" ok "missing" -- echo "x"
    exit 0
  ) >/dev/null 2>&1
  [[ $? -eq 1 ]]
}
t "专项分支显式 exit 0 时，若存在失败断言仍强制返回 1" ok "" -- sub_early_exit0

# 3. 验证准备阶段 die 保留退出码 2
sub_die_exit2() {
  (
    source "./lib.sh"
    LOG=""
    e2e_enable_finish_trap
    die "模拟环境未就绪"
  ) >/dev/null 2>&1
  [[ $? -eq 2 ]]
}
t "准备期 die 退出保留退出码 2" ok "" -- sub_die_exit2

# 4. 验证全部断言通过时返回 0
sub_all_pass() {
  (
    source "./lib.sh"
    LOG=""
    e2e_enable_finish_trap
    t "正向成功" ok "hello" -- echo "hello world"
  ) >/dev/null 2>&1
}
t "全部断言通过时退出码为 0" ok "" -- sub_all_pass

# 5. 验证 t_lacks 拒绝被测命令非零退出（防止命令崩溃冒充“未重复上传/无告警”）
sub_tlacks_crash() {
  (
    source "./lib.sh"
    LOG=""
    e2e_enable_finish_trap
    t_lacks "崩溃命令不能算通过" "" "上传 JDK" -- sh -c 'echo "fatal error" >&2; exit 42'
  ) >/dev/null 2>&1
  [[ $? -eq 1 ]]
}
t "t_lacks 在被测命令退出非 0 时必判失败" ok "" -- sub_tlacks_crash

sub_tlacks_forbidden() {
  (
    source "./lib.sh"
    LOG=""
    e2e_enable_finish_trap
    t_lacks "出现禁止词必判失败" "部署完成" "上传 JDK" -- echo "上传 JDK 后 部署完成"
  ) >/dev/null 2>&1
  [[ $? -eq 1 ]]
}
t "t_lacks 在出现禁止词时必判失败" ok "" -- sub_tlacks_forbidden

sub_tlacks_ok() {
  (
    source "./lib.sh"
    LOG=""
    e2e_enable_finish_trap
    t_lacks "命令成功且无禁止词通过" "部署完成" "上传 JDK" -- echo "复用已有环境，部署完成"
  ) >/dev/null 2>&1
}
t "t_lacks 在正向成功且无禁止词时通过" ok "" -- sub_tlacks_ok

# 6. 验证 t_within 超时拦截
sub_within_exceeded() {
  (
    source "./lib.sh"
    LOG=""
    e2e_enable_finish_trap
    t_within 0 "超时应失败" ok "done" -- sh -c 'sleep 1; echo done'
  ) >/dev/null 2>&1
  [[ $? -eq 1 ]]
}
t "t_within 超过耗时上界时必判失败" ok "" -- sub_within_exceeded

# 7. 验证 zd_verify_sample 对空采样、缺 done、请求不足、非 200、错误正文的拦截
t "不停机采样：空采样必判失败" fail "" -- zd_verify_sample "" 5
t "不停机采样：仅有 done 无请求必判失败" fail "" -- zd_verify_sample "done" 5
t "不停机采样：缺少 done 收尾标记必判失败" fail "" -- zd_verify_sample $'200|UP v1\n200|UP v1\n200|UP v1' 2
t "不停机采样：请求次数不足必判失败" fail "" -- zd_verify_sample $'200|UP v1\n200|UP v2\ndone' 5
t "不停机采样：含 502 错误码必判失败" fail "" -- zd_verify_sample $'200|UP v1\n502|Bad Gateway\n200|UP v2\ndone' 2
t "不停机采样：200 但正文非预期服务响应必判失败" fail "" -- zd_verify_sample $'200|<html>fallback</html>\n200|UP v2\ndone' 2
t "不停机采样：覆盖 v1->v2 全部 200 且含 done 通过" ok "失败 0 次" -- zd_verify_sample $'200|UP v1\n200|UP v1\n200|UP v2\n200|UP v2\ndone' 4
