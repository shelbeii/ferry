# 第二批修复与回归复核

2026-12-19 · 本批按[独立复核](project-review-2026-12-19-verification.md)的处理顺序，核对[原审计](project-review-2026-12-18-audit.md)中的 #09、#17、#19、#08、#24。前一批见[第一批记录](project-review-2026-12-19-batch-1.md)。

## #09 软件配置保存和重载

[AI 与 MCP 共用的编辑流程](../internal/engine/ai_patch.go)读取扁平配置文档，检查实际路径、只读原因和完整性。确认时绑定原始版本，保存后使用 Agent 返回的新版本请求重载或重启。若保存后无法核对路径或版本，不执行后续命令。已保存但命令失败时明确告知用户，避免重复编辑。

[Agent](../internal/agent/softwareconfig.go)写入后复核目标与写入内容，执行命令前后分别核对版本。保留两次运行状态检查。Docker 的 `running starting` 表示仍在探活，`running unhealthy` 和已退出的容器按失败处理。systemd 的 `active (exited)` 提示核实具体服务实例。待核实状态在桌面端显示警告。运行状态通过时仍明确说明未核实进程实际使用的配置值。

- [编辑工具测试](../internal/engine/ai_config_apply_test.go)覆盖只保存、保存后重载、缺少新版本、审阅后变更、只读、禁止读取的路径和重载报错。
- [Agent 协议测试](../internal/agent/config_apply_test.go)覆盖真实临时配置文件读写、新旧版本校验、启动中转健康或不健康、无探活容器、退出状态和 systemd 伞状单元。
- 用隔离的 Alpine 容器执行与 Agent 相同的 Docker 状态查询，依次读到 `running starting`、`running healthy`、`running unhealthy`。完整重载流程中的服务管理命令使用测试替身。

## #17 部署审阅与重试入口

[审阅弹窗](../desktop/src/components/DeployDialog.vue)遇到未知主机或缺少密码时进入已有的认证流程，认证完成后只重读仍有效的目标。比较成功且返回空列表可以继续。读取失败、目标失效或提交复核不一致会拦截部署。关闭弹窗后认证回调失效。

[运行环境切换](../desktop/src/components/ProjectView.vue#L1274)保存后，在重新读取项目信息前后核对配置文件内容，只接受这次保存对应的审阅基准。期间不能提交，配置更新后重新比较并清空生产确认输入。总览只在失败或中断时提供重试，备份按钮写明“仅重做备份，不还原”。

[部署组件回归](../desktop/src/components/DeployDialog.test.ts)用 Vue 渲染器运行真实组件逻辑，替换远端请求，覆盖首次信任与密码连续认证、空比较、运行环境变更、外部变更、提交时离线和弹窗关闭后的旧回调。[总览回归](../desktop/src/components/OverviewKeys.test.ts)核对操作数量和按钮文案。

## #19 数据库连接提交与凭据回收

[连接存储](../internal/dbx/store.go)和[凭据清理](../internal/dbx/credentials.go)区分提交失败与提交后的清理告警。连接已提交时返回连接 ID、待清理数量及必要的告警，保存、删除都会关闭旧连接池。清理重试在持有锁后重新读取持久记录，并跳过仍被使用的凭据版本。

[桌面端](../desktop/src/db.ts#L708)先同步已提交的连接和本地会话，再刷新列表。删除失败时向用户显示原因。清理失败时，即使已无连接，仍能从数据库侧栏重试。命令行用 `ferry db list` 查看 `pendingCount`，用 `ferry db cleanup-credentials` 单独重试，无需重新保存或删除连接。

- [凭据事务回归](../internal/dbx/review_batch1_test.go#L109)用内存凭据库模拟删除失败、无关连接新建、清理进度写盘失败、幂等重试及在用版本保护。未修改个人系统凭据。
- [命令测试](../cmd/ferry/db_cleanup_test.go)和[桌面端测试](../desktop/src/dbCleanup.test.ts)覆盖返回结构、列表刷新失败、本地会话与历史清理、空列表重试。
- [数据库端到端测试](../cmd/ferry/db_migration_e2e_test.go#L240)在同一桌面服务进程中打开连接，编辑后核对连接池已关闭且记录保留，重新打开并删除后核对连接池和记录都已清除。PostgreSQL 17、MySQL 8.4、MariaDB 11.4 均通过。

## #08 告警恢复、静默和多渠道投递

[采集](../internal/agent/monitor.go)保留持续问题的标识。[投递](../internal/agent/monitor_delivery.go)按项目和目标合并同一问题的旧状态，各次投递只保留失败渠道。不同问题不相互继承退避。只有全部送达且未发生投递错误时才记为已送达。

| 复现条件 | 验收结果 |
|---|---|
| 一批中只有部分问题恢复 | 恢复消息写明曾故障的时间及当前状态，其他问题保留原本的渠道、次数和重试时间 |
| 静默前投递失败，静默中恢复 | 合并原因写入静默历史，解除静默后不再补发已恢复的故障 |
| 渠道 A 在退避，渠道 B 已成功，出现新问题 | 新问题可以独立投递。旧问题未被尝试时不增加失败次数，B 不重复接收已成功的旧通知 |
| 旧恢复消息仍在队列，问题再次发生 | 删除过时的恢复内容，提示再次发生 |
| 旧状态文件缺少问题标识 | 仅在原文能唯一对应同一项目和目标下的问题时迁移。无法确定的通知标记为历史补发、当前状态未核实 |

[队列回归](../internal/agent/notice_merge_test.go)覆盖完整巡检与持久状态重读、旧版状态、相同文本不同问题、退避与复发。[顺序回归](../internal/agent/review_batch2_test.go#L86)检查多渠道时序和具体内容。外发使用模拟渠道，没有向真实告警群发送消息。

## #24 并行上传提前退出

[上传入口](../internal/remote/parallel.go#L360)收到已借入的额外连接后立即登记，统一在返回时归还或关闭。忽略空项、重复项与误传的主连接。后台建连与上传工作结束后再回收，取消钩子也须退出。

[本机 SFTP 测试](../internal/remote/parallel_test.go#L304)覆盖预先取消、本地文件不存在、远端创建失败、零字节、空列表、续传已完成、正常上传和没有回调时默认关闭。[引擎测试](../internal/engine/upload_pool_test.go#L59)使用拒绝 SFTP 子系统的本机 SSH 服务，验证主连接初始化失败后活跃表归零，健康的额外连接恰好归还一次。

## 最终验证

| 检查 | 结果 |
|---|---|
| `gofmt -l internal cmd scripts`、`go vet ./...` | 格式检查无输出，静态检查通过 |
| `go test -count=1 ./...` | 36 个包报告测试通过 |
| `go test -race -ldflags='-linkmode=external' -count=1` | agent、engine、remote、dbx、mcpserver、cmd/ferry 六个包通过 |
| Ubuntu 22.04 隔离容器 | Linux Agent 全套测试通过 |
| `test/e2e/database-migration.sh` | 三种数据库均通过，临时容器已清理 |
| `npx vue-tsc --noEmit`、`npx vitest run` | 类型检查通过，87 个文件、532 项测试通过 |

首次桌面端全量测试还发现[粒子绘制用例](../desktop/src/fx/particleEngine.test.ts)偶发失败。单独复跑 10 次均通过，固定随机值为 0.65 后复现。原因是粒子随机延迟会使第一次动画回调没有绘制内容。测试改用两组固定输入，在有限帧内检查前两次实际绘制，保留位置和次数断言。动画实现未改动。

以上验证使用本地工作区、测试替身和隔离服务。未部署到生产服务器，也未使用真实业务凭据或向外部渠道发送告警。
