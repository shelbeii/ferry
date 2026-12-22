# 第三批修复与回归复核

2026-12-20 · 本批依据[独立复核第 5 节](project-review-2026-12-19-verification.md)和[原审计](project-review-2026-12-18-audit.md)，处理 #15、#29、#06、#05、#11。前一批见[第二批记录](project-review-2026-12-19-batch-2.md)。

## #15 PostgreSQL 可选元数据读取

[导出流程](../internal/dbx/dump.go)在同一只读快照内为函数定义查询和每条序列的当前值查询分别创建保存点。权限错误发生后，先回到保存点并释放，再记录遗漏。取消、恢复失败、释放失败和必需数据读取失败都会中止导出。普通导出保留遗漏清单，多行内容逐行写成 SQL 注释。保护性备份仍拒绝发布不完整文件。

[PostgreSQL 实测](../internal/dbx/postgres_review_test.go)在临时数据库中撤销函数定义读取权限，并让受限账号仅能读三条序列中的一条。普通导出列出三项遗漏，仍包含可读序列的 setval 和后续触发器。保护性备份返回不完整错误，输出路径没有残留文件。两种模式都未再遇到后续语句因事务中止报 25P02 的问题。

## #29 多机任务的 AI 排障

[多机报告器](../internal/engine/multi.go)给 step、info、warn 和 error 四类 JSON 行附加所属服务器，保留终端原有的可读前缀。[诊断筛选](../desktop/src/taskPolicy.ts)优先采用结构化归属，多机旧日志只有以完整目标名和全角冒号开头的普通行才会作为该机日志。缺少逐机阶段的历史部署可从结构化日志恢复目标。中断和取消时，已失败及结果未确定的节点都可点选，已明确成功的节点排除。发送前仍需[预览并确认](../desktop/src/components/TaskDrawer.vue)。

[Go 测试](../internal/engine/multi_log_test.go)直接解码真实 JSON 输出，覆盖普通和交互包装两条路径。[桌面测试](../desktop/src/reviewTasks.test.ts)验证相似节点名、前缀与结构化字段冲突、缺少阶段和报告、成功与失败及未决节点并存，以及导入内容隔离。

## #06 放弃指定归档的异地补传

[状态统计和确认选项](../internal/agent/backup_backlog.go)共用一次队列读取。[命令行](../cmd/ferry/backup.go)和[桌面版](../desktop/src/components/BackupDialog.vue)显示策略差异，允许保留原队列、批准迁移，或逐份放弃补传。用法见[备份配置](config.md#数据备份backups)。

[放弃补传](../internal/agent/backupupload.go)执行前持锁重读并核对目标、文件、队列摘要、原策略、当前目的地与副本可用状态。文件令牌与迁移令牌分开。操作通过部署权限和生产确认流程，审计记录包含文件及决定，不含令牌。成功只移除指定条目，不触发上传或删除，也不更新最近异地成功时间。**文件会重新参与本地轮换。** 若文件已缺失，界面会单独提示风险。

[双端点测试](../internal/agent/review_followup_test.go)覆盖凭据轮换、未确认反复重试、目的地或前缀变化、旧令牌和错文件、移除单份后重新确认迁移、本地文件缺失和后续定时备份。[桌面测试](../desktop/src/components/ScheduleDialogs.test.ts)覆盖取消、生产核对失败、确认后命令参数及刷新。另有[命令行参数](../cmd/ferry/backup_strict_test.go)和[审计字段](../internal/proto/audit_test.go)回归。

## #05 备份与监控定时器

[备份计划](../internal/agent/backup_schedule.go)按数字偏移解析时区。常用时刻、星期列表与范围、每小时等计划可从已有的历史基准计算。依赖 systemd 的复杂表达式若无法核实，会明确告警。命令行逐项显示备份定时器异常，桌面版展示下次备份时间。备份与监控开关失败后都会刷新状态并保留原始错误。

[监控](../internal/agent/monitor.go)仅在成功读取空项目列表后允许清理残留定时器，停用后复查实际状态。缺失、损坏的配置及仍有其他项目使用的定时器受保护。监控状态可显示绝对时间，也能根据单调时钟和开机时间换算下次检查。按共享定时器的最短周期，以最近检查和启用时间中更晚者为基准，经过一个周期再加至少两分钟或一个周期的宽限后提示逾期。

[回归用例](../internal/agent/review_followup_test.go)覆盖停用无效及重试、项目共享、逾期与恢复、相对时间、数字时区及历史基准不足。Linux 测试直接调用 systemd-analyze calendar，验证 UTC+8 的 15 时对应 UTC 07 时。

## #11 CSV 导入导出

[树菜单](../desktop/src/components/db/DbDrawer.vue)、[对象页](../desktop/src/components/db/DbObjects.vue)、[查询结果](../desktop/src/components/db/DbQuery.vue)、[通用表视图](../desktop/src/components/db/DbBrowseTable.vue)与[表格视图](../desktop/src/components/db/DbTableView.vue)均可选择普通 CSV 或用 \N 区分 NULL 和空串。筛选导出保留当前条件。[导入反馈](../desktop/src/components/db/DbCsvImport.vue)区分写入数未知和新增、覆盖无法分开统计。

[PostgreSQL COPY](../internal/dbx/import.go)按数据库命令返回的影响行数统计写入，单独保留读取数。实测读取两行，触发器跳过一行，写入一行。分批提交后的格式错误计数在第一批已随 #18 修复，本批增加真实数据库验证。输入 5,500 条有效记录后遇到格式错误，错误报告已提交 5,000 条，查表确认只有该批落库。桌面测试核对两类 CSV 的请求参数、文件扩展名、筛选条件和结果文案。

## 验证结果与边界

| 检查 | 结果 |
| --- | --- |
| `gofmt -l internal cmd scripts`、`go vet ./...`、`git diff --check` | 无格式问题，静态检查通过 |
| `go test -count=1 ./...` | 36 个包通过 |
| `go test -race -ldflags='-linkmode=external' -count=1` | agent、engine、dbx、proto、ui、cmd/ferry 六个包通过，新增确认、审计和调度用例另做定向复测 |
| [数据库容器脚本](../test/e2e/database-migration.sh) | PostgreSQL 17 权限与 CSV 用例通过，PostgreSQL 17、MySQL 8.4、MariaDB 11.4 迁移均通过 |
| Ubuntu 22.04 和 Oracle Linux 9 隔离容器 | 每个环境 4 项定向测试通过，分别调用 systemd 249 和 252 的日历工具 |
| `npx vue-tsc --noEmit`、`npx vitest run` | 类型检查通过，91 个文件、577 项测试通过 |
| Vite 生产配置内存构建 | 生成 202 个输出，核对页面入口，未覆盖现有 dist |

本轮使用本地模拟 S3、隔离数据库、真实日历工具和模拟定时器状态。未在运行中的 systemd 上启停服务，未实测 systemd 219，未连接生产服务器、真实云存储或外部 AI。桌面验证覆盖 Vue 组件和构建，未进行打包后原生窗口实机操作。
