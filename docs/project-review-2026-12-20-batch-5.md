# 第五批修复与回归复核

2026-12-20 · 接续[第四批记录](project-review-2026-12-20-batch-4.md)。本批按[独立复核](project-review-2026-12-19-verification.md)中的影响和调用关系，集中处理数据库操作、手动备份和审计读取。

## #12、#13 SQL 文件中止和进度

[导入器](../internal/dbx/import.go)对 COPY 缺少 `\.`、取消、超时、gzip 文件头或校验失败、意外截断和其他读取异常提供固定分类。命令输出保留计数和安全原因。[任务历史](../internal/taskhist/taskhist.go)与[桌面端](../desktop/src/taskPolicy.ts)都过滤未知分类和驱动原文。[任务详情](../desktop/src/components/TaskDrawer.vue)展示最后成功返回的语句编号，提醒用户核对数据库中的实际提交状态。没有成功语句时不显示虚构的第 0 条。

非零手动偏移仍在执行前拒绝，已删除内部按字节续传分支。普通文件沿用源文件字节数。解压或转码时，按解析后的字节和已尝试语句数报告进展，读完前不计算百分比或剩余时间，中止时不把解析位置作为源文件断点。另修复了把 gzip 流截断误判为正常短读的问题。

[流式读取测试](../internal/dbx/sql_stream_test.go)覆盖普通文件、BOM、GB18030、gzip 及组合、文件头与 COPY 读错、缺少结束标记、小文件和跨块损坏。[历史测试](../internal/taskhist/sql_test.go)和[桌面测试](../desktop/src/reviewTasks.test.ts)检查了原因白名单和编号。真实 PostgreSQL 还验证了继续执行开关的两种取值，缺少结束标记均中止，异常 COPY 的数据未写入。

## #16 迁移结果与跳过策略

[迁移向导](../desktop/src/components/db/DbMigrate.vue)区分整库、指定表、直连和服务器迁移。直连跳过非空表时不验证数据完整性，也不补齐缺行。覆盖模式明确提示清空数据。[命令输出和审计](../cmd/ferry/db.go)共用执行结果中的已提交表数、行数与跳过数。

复核中用一张已有数据的表和一张会触发约束错误的表复现了遗漏。PostgreSQL 单事务迁移失败后，原结果中没有已跳过的表。[修复后](../internal/dbx/migrate_postgres.go)跳过项在排除复制时记录，提交数量仍以实际提交为准。[数据库回归用例](../cmd/ferry/db_migration_e2e_test.go)同时检查结构化结果、任务日志、审计记录与目标表内容。

## #07 手动备份

[备份弹窗](../desktop/src/components/BackupDialog.vue)按本次手动结果反馈，单项只取选中项，全部备份汇总本次返回值。旧积压和队列故障留在状态区。上传异常、缺少结果和部分失败不显示全部成功，失败后刷新状态并保留操作错误。[组件测试](../desktop/src/components/ScheduleDialogs.test.ts)覆盖了这些组合。

[严格模式](../cmd/ferry/backup.go)按本次请求核对异地送达，拒绝缺失的结果。适用范围检查已移至下载等操作之前。顶层帮助已列出该参数，本批补齐了 [CLI 文档](cli.md)和[参数测试](../cmd/ferry/backup_strict_test.go)。

## #26 本机审计取消

[逆序读取](../internal/jsonlines/reverse.go)区分正常达到条数上限与取消。[本机审计](../internal/engine/audit.go)对分页、预览和非分页入口传递取消状态，发送预览前再次检查。桌面端只接受当前请求的预览，保留最大等待上限，切换筛选、超时或收到最终结果后忽略迟到预览。

[读取测试](../internal/engine/audit_cancel_test.go)覆盖同块中途取消和超时。[命令测试](../cmd/ferry/audit_cancel_test.go)验证两种本机查询取消后均不生成导出文件。[请求测试](../desktop/src/readRequests.test.ts)与[弹窗测试](../desktop/src/components/AuditDialog.test.ts)用模拟时钟检查预览续期、迟到帧以及重试隔离。

## 验证结果与边界

| 检查 | 结果 |
| --- | --- |
| `gofmt -l internal cmd scripts`、`go vet ./...`、`git diff --check` | 通过。Git 对已有文件提示换行符转换 |
| `go test -count=1 ./...` | 37 个有测试的包通过 |
| `go test -race -ldflags='-linkmode=external' -count=1` | dbx、cmd/ferry、taskhist、engine、auditpage、jsonlines、agent 共 7 个包通过，最后改动的 dbx 与 cmd/ferry 已再次通过 |
| desktop 下 `npx vitest run`、`npx vue-tsc --noEmit` | 95 个文件、628 项测试及类型检查通过 |
| Vite 生产配置内存构建 | 204 个输出，包含任务、备份、审计及数据库入口，未覆盖 dist |
| [本机 Docker 端到端测试](../test/e2e/database-migration.sh) | PostgreSQL 17、MySQL 8.4、MariaDB 11.4 均通过，包含失败回滚、跳过、覆盖、导入和取消 |

桌面交互采用 Vue 组件测试和模拟命令响应。未在打包后的 Tauri 窗口实测，未连接生产数据库、实际备份服务器或外部对象存储。SQL 文件可能包含单独提交的语句，中止后仍需核对已提交内容。

按原复核编号，后续剩余 #03、#21、#22、#27、#33。
