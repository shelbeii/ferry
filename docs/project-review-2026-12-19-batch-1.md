# 第一批修复与回归复核

2026-12-19 · 对照[独立复核的第一批范围](project-review-2026-12-19-verification.md#5-建议处理顺序和复核边界)和[原审计](project-review-2026-12-18-audit.md)，本批只处理 #02、#18、#01。以下记录工作区的验证结果，不涉及生产部署。

## #02 回滚后何时恢复流量

[发布引擎](../internal/engine/rollout.go#L792)依据 Agent 返回的实装状态核验版本。切换失败后，即使恢复流量成功，发布本身仍报告失败。

| 复现场景 | 当前结果 |
|---|---|
| 旧服务已失败、停止、仍在变更或版本不符，新配置为定时任务 | 保持摘流。只有远端确认是定时任务才检查调度状态，手动暂停的任务保持暂停 |
| 旧服务正常且明确没有探针，新配置新增了探针 | 允许恢复流量 |
| 旧版本需要探针，结果失败或缺失。版本探针损坏、单元或版本不匹配 | 保持摘流。Agent 返回配置错误或未知状态 |
| 旧 Agent 没有探针状态字段 | 常驻服务和站点还需明确的探测成功结果。缺少结果时保持摘流，建议同步升级 Agent |
| 普通静态站点、独立 nginx、托管站点或双槽服务变更探针 | 手动回滚普通站点读取目标版本，独立站点使用已发布探针，托管站点兼容旧运行记录，双槽状态使用已提交的活动槽位记录 |
| 旧版只有当前健康记录，后来部署并手动回滚 | 切换前为已有版本元数据目录保留可确认的旧探针。无法确认的记录保持未知 |
| 回到接管前、恢复冲突单元、首次部署失败、切换或回滚到定时任务 | 不用新版本的端口或容器检查接管前的服务，清理不再适用的健康记录 |

[引擎回归](../internal/engine/rollout_probe_test.go)验证摘流、切换失败、读取实装状态、是否执行恢复命令的顺序。[Agent 回归](../internal/agent/rollback_probe_test.go)覆盖必需钩子失败、旧服务与任务互转、不同站点、升级后回滚、双槽探针写入失败和恢复。远端命令使用测试替身，未连接生产负载均衡器。

## #18 CSV 驱动错误与任务历史

- [导入层](../internal/dbx/import.go#L402)提供安全的错误类别、行号范围和已提交批次的输入量。当前会话可查看原始错误，身份认证交互保持可用。无法确定行号的批量写入报错不推测行号。
- [桌面端](../desktop/src/taskPolicy.ts#L26)在发送历史记录前只选取允许保存的字段，系统通知和 AI 排障文本不带原始驱动错误。[历史存储](../internal/taskhist/csv.go)再次过滤，成功时只保留导入统计，失败时不保留原始日志、进度或数据库回显。
- [旧记录迁移](../internal/taskhist/taskhist.go)在读取列表、详情或桌面启动时执行，兼容旧标题，保留原任务文件修改时间。旧版摘要缓存失效，第一次读取会重建。若正文已清理但旧摘要还在，读取时也会处理。尚未被读取的旧文件不会提前改写。
- [持久化回归](../internal/taskhist/csv_test.go)逐个检查正文和摘要文件，另覆盖[驱动错误](../internal/dbx/csv_error_test.go)、[CLI 输出](../cmd/ferry/tasks_test.go)、[桌面保存](../desktop/src/state-trust.test.ts)和[排障预览](../desktop/src/reviewTasks.test.ts)。
- [数据库端到端用例](../cmd/ferry/db_migration_e2e_test.go#L442)向整数字段导入合成标记，验证导入失败、目标表没有写入该行，任务列表和详情均无标记。没有使用真实业务数据。

## #01 定时器与服务启用状态

[启用状态恢复](../internal/agent/job_rollback.go)区分持久和临时链接。移除持久链接后再次检查是否还有临时链接，必要时使用 `disable --runtime`。关闭运行中的定时器时保留 `--now`。命令返回成功但链接仍存在时报告错误。

[模拟回归](../internal/agent/rollback_probe_test.go#L305)覆盖两类链接共存、停用无效和定时器停止。[Linux 回归](../internal/agent/runtime_links_linux_test.go)用真实 `systemctl --root` 操作临时目录，逐步验证 service 和 timer 在 `/run` 与 `/etc` 下的链接。未重启宿主机，未在运行中的生产 systemd 上触发定时任务。

## 最终验证

| 环境 | 检查 | 结果 |
|---|---|---|
| Windows 工作区 | `gofmt -l internal cmd scripts`、`go vet ./...`、`go test -count=1 ./...` | 格式检查无输出，静态检查通过，36 个包报告测试通过 |
| Windows 竞态检测 | `go test -race -ldflags='-linkmode=external' -count=1`，覆盖 agent、engine、remote、dbx、taskhist、auditpage | 6 个包全部通过 |
| 桌面端 | `npx vue-tsc --noEmit`、`npx vitest run` | 类型检查通过，85 个文件、517 项测试通过 |
| Ubuntu 22.04 隔离容器 | Linux 版 Agent 全套测试，含离线 systemctl 测试 | 通过。另见下方独立发现 |
| 数据库容器 | `test/e2e/database-migration.sh` | PostgreSQL 17、MySQL 8.4、MariaDB 11.4 均通过 |

## 本批之外的独立发现

Linux 运行 [TestServeCancelAndQueues](../internal/agent/serve_test.go#L147) 时，端口扫描取消可能触发已被 Agent 捕获的空指针异常，测试仍然通过。[共享扫描等待](../internal/agent/firewallcache.go#L137)取消时可以返回空值，[报告生成](../internal/agent/firewall.go#L227)直接读取了该值。在隔离容器中对未修改的 `f7b5ed8` 单独运行该测试 5 次，复现相同堆栈。本批未修改端口扫描，建议后续批次单独补充取消时不得出现内部异常的断言。
