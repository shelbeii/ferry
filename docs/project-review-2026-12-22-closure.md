# Ferry 全量审计问题闭环修复与回归验证报告（2026-12-22）

本文档记录对 Ferry 仓库全部历次优化/审计文档的二次交叉复核结果、全量 19 项实测剩余缺口的闭环修复明细，以及全仓自动化与真实容器/浏览器 E2E 回归验证结果。

覆盖审计文档范围：

- [ui-interaction-audit.md](ui-interaction-audit.md)（17 项）
- [project-review-2026-12-12.md](project-review-2026-12-12.md)（34 项）
- [project-review-2026-12-15.md](project-review-2026-12-15.md)（33 项）
- [project-review-2026-12-18-audit.md](project-review-2026-12-18-audit.md) 与 [project-review-2026-12-19-verification.md](project-review-2026-12-19-verification.md)
- [project-review-2026-12-19-batch-1.md](project-review-2026-12-19-batch-1.md) ～ [project-review-2026-12-21-batch-6.md](project-review-2026-12-21-batch-6.md)
- [project-review-2026-12-21-six-batch-audit.md](project-review-2026-12-21-six-batch-audit.md)（13 项后续追踪）

---

## 一、全量修复闭环总表（7 大工作流 / 19 项实测缺口）

| 工作流 | 对应审计编号 | 问题描述 | 修复落地与关键改动 | 状态 |
| --- | --- | --- | --- | --- |
| W1 | #21 | 独立 CLI `ferry --json forward ...`（`local`/`reverse`/`socks`）非 `serve` 模式下 `con == nil` 触发 nil-pointer panic，且正常退出缺少 JSON `result` | [forward.go](../cmd/ferry/forward.go) 抽取 `waitForward`，`js != nil` 时改用 `js.Info` 并在退出时返回 `ok(info)`；新增 [forward_json_test.go](../cmd/ferry/forward_json_test.go) | 已闭环 |
| W1 | #18 | MCP `db-exec`（离线直写 `saveDirectTaskHist` 与桌面审批流 `McpApprovals`）将原始 SQL 与驱动错误落盘至 `data/tasks/`、摘要缓存与系统通知 | [direct.go](../internal/mcpserver/direct.go) 显式标记 `Operation: "mcp db-exec"`；[McpApprovals.vue](../desktop/src/components/McpApprovals.vue) 传 `operation: 'mcp db-exec'`；前后端脱敏同步至 `summaryVersion = 4` | 已闭环 |
| W1 | 12-12 O03 | `mcp/pending/*.json` 中单条损坏文件会永久阻塞后续全部 MCP 日志合并、读取与清理 | [log_pending.go](../internal/mcpserver/log_pending.go)、[log.go](../internal/mcpserver/log.go)、[mcplog.go](../cmd/ferry/mcplog.go) 将损坏文件自动隔离至 `mcp/pending/corrupt/` 并上报 `corrupt` 计数与告警；扩充 [log_pending_test.go](../internal/mcpserver/log_pending_test.go) | 已闭环 |
| W2 | #02 | `switchStatic` 改端口部署失败回滚时用新版本配置检查端口、覆写旧版本 `v1/nginx-runtime.json` 并跳过旧版本探针复核；`switchNginxInstance` 与自带 nginx 单元回滚也缺少旧版本就绪复核 | [deploy.go](../internal/agent/deploy.go) 增加 `staticRollbackSpec` 与按需撤下已绑定站点；[nginxsites.go](../internal/agent/nginxsites.go) 增加 `publishNginxSiteMode(..., saveRuntime)` 保护旧 `nginx-runtime.json`；[nginxmove.go](../internal/agent/nginxmove.go) 回滚后复核旧探针并在失败时返回 `ROLLBACK_FAILED`；扩充 [nginxmove_test.go](../internal/agent/nginxmove_test.go) | 已闭环 |
| W2 | `six-batch-audit` #3 | 摘流复核缺少 Docker / Compose / 旧 Agent 全容器状态引擎矩阵单测，且容器切非容器失败回滚 `starting` 未按 `a.Type` 判定 | [rollout.go](../internal/engine/rollout.go) 抽取 `confirmStartingWait`/`confirmStartingTick` 并检查 `proto.IsContainer(a.Type) \|\| proto.IsContainer(sp.Type)`；[rollout_probe_test.go](../internal/engine/rollout_probe_test.go) 补齐 14 组容器状态矩阵单测 | 已闭环 |
| W2 | Compose 日志 | `composeServiceTail` 的 `follow` 命令误用新配置 `s.Compose.Project` 而非实装 `cs.Project` | [compose.go](../internal/agent/compose.go) 改用 `cs.Project`；[compose_test.go](../internal/agent/compose_test.go) 补齐回归单测 | 已闭环 |
| W3 | #04 | 备份 `state.json` 损坏导致 `backup-overdue:*` / `backup-calendar:*` 误恢复、`pending-uploads.json` 损坏导致 `backup-upload:*` 误恢复；`backup/config.json` 缺失但存在活跃定时器时静默视为关闭 | [monitor.go](../internal/agent/monitor.go) 分别保护三类活跃备份问题；[backup.go](../internal/agent/backup.go) 增加 `loadBackupConfigWithSys` 检测活跃 `ferry-backup-<hash>-*.timer` 并显式报错 | 已闭环 |
| W3 | #05 | `backupStatus` 对 `ferry.yaml` 新增但尚未同步的新备份项误报 `TimerError` | [backup.go](../internal/agent/backup.go) 将 `TimerError`/`Next`/`systemctl show` 回退限定于已受管项，并 `TrimSpace(out.TimerError)` | 已闭环 |
| W3 | #06 | `localBackupState` 历史空 `q.SHA256` 缺少 `.meta.json` / `checkGzip` 校验；`retry-upload --retry-policy` 缺少审计事件 | [backupupload.go](../internal/agent/backupupload.go) 改为 `checkedBackupMeta` + 空 SHA 回退 `checkGzip` + 可注入阈值 `maxBacklogHashBytes`；[audit.go](../internal/proto/audit.go) 记录 `backup-retry-upload`（不含令牌）；[monitor_backup_safety_test.go](../internal/agent/monitor_backup_safety_test.go) 补齐全部回归用例 | 已闭环 |
| W3 | #08 | 监控通知多轮丢弃同名渠道时 `uniqueResultKey` 未与已有 `pn.Dropped` 去重 | [monitor_delivery.go](../internal/agent/monitor_delivery.go) 增加 `uniqueDroppedKey(results, pn.Dropped, name)` 并在测试中验证 | 已闭环 |
| W4 | #11 & `six-batch-audit` #2 | `batchCommit` 取消错误未包装 `csvWriteError` 导致丢 `committedRows`；真实 DB E2E 缺少 `conflict=skip/replace`、跨批次 >5000 行与 `local_infile=OFF` 回退门禁 | [import.go](../internal/dbx/import.go) 用 `csvWriteError` 包装取消错误；[db_migration_e2e_test.go](../cmd/ferry/db_migration_e2e_test.go) 补齐 MySQL/MariaDB/PG 严格 E2E 并通过真实 Docker 容器实跑 | 已闭环 |
| W4 | #15 | 人大金仓（Kingbase）在 `dump.go`/`query.go` 中漏判 `postgresProtocol(kind)`；`readPGFunctions` 边读边写可能在出错时输出残段；MySQL 例程/触发器缺少取消短路 | [dump.go](../internal/dbx/dump.go) 与 [query.go](../internal/dbx/query.go) 统一 `postgresProtocol(kind)`、缓冲函数定义并增加 `d.ctx.Err()` 短路；新增 [review_workstream4_test.go](../internal/dbx/review_workstream4_test.go) | 已闭环 |
| W4 | #16 & `six-batch-audit` #1 | PG/MySQL 迁移在 DDL 失败时会丢失 `result.Skipped`；真实 PG E2E 缺少 `serial`/`IDENTITY`/共享 sequence/并发/回滚门禁 | [migrate_postgres.go](../internal/dbx/migrate_postgres.go) 与 [migrate_mysql.go](../internal/dbx/migrate_mysql.go) 建表前写入 `result.Skipped`；[db_migration_e2e_test.go](../cmd/ferry/db_migration_e2e_test.go) 补齐 5 类真实 PG 序列推进 E2E 并实跑通过 | 已闭环 |
| W5 | #17 | `SetAppsKeepWithReview` 将 `runtimeVars` 传给 `envVars` 导致大写键被小写化，且吞掉 `ReadLocal` 错误 | [edit.go](../internal/config/edit.go) 改为 `WithRuntimeVars(nil, runtimeVars)` 并向上返回 `ReadLocal` 错误；同步更新 [review_digest.go](../internal/config/review_digest.go)、[review_digest_test.go](../internal/config/review_digest_test.go) 与 [keep.go](../cmd/ferry/keep.go) | 已闭环 |
| W5 | #22 & F05 & `six-batch-audit` #7 | `CheckUploadNames("")` 漏拦；`[".", "/other/same"]` 在建连后才失败；`KeepPaths` 全局按 `/` 排序破坏选择顺序；上传并发窗口未钳制；缺少真实 OpenSSH 软链目录/成环/失效软链 E2E | [files.go](../internal/remote/files.go)、[files.go](../internal/engine/files.go)、[multi.go](../internal/engine/multi.go) 全量修复；扩充 [review_step4_test.go](../internal/remote/review_step4_test.go)、[upload_conflict_test.go](../internal/engine/upload_conflict_test.go)、[forward_ssh_test.go](../internal/engine/forward_ssh_test.go)、[download_ssh_test.go](../internal/mcpserver/download_ssh_test.go) 与 [forward-ssh.sh](../test/e2e/forward-ssh.sh) 并实跑容器通过 | 已闭环 |
| W6 | #18 / #20 / #25 / #26 / #29 / F03 | `db migrate-run`/`db native-run` 前后端白名单与真实结构不一致；`classifyRecord` 产生写盘副作用；超限未优先驱逐可重建摘要且未上报异常目录；`clean --all` 前端清空损坏项；远端审计尾段缺少取消检查；多机回滚未共享进度条；AI 对话重链接未同步 `.summary` | [csv.go](../internal/taskhist/csv.go)、[summary.go](../internal/taskhist/summary.go)、[taskhist.go](../internal/taskhist/taskhist.go)、[tasks.go](../cmd/ferry/tasks.go)、[audit_page.go](../internal/agent/audit_page.go)、[audit.go](../internal/agent/audit.go)、[multi.go](../internal/engine/multi.go)、[rollout.go](../internal/engine/rollout.go)、[history.go](../internal/ai/history.go) 全量修复并补齐单测 | 已闭环 |
| W7 | #13 / #28 / #29 / #30 / #31 / UI #9 #12 | 取消在途崩溃误判为已取消；总览刷新无超时/卸载取消且 `pointer-events:none` 锁死交互；部分检测时已知降级被掩盖；手动断连未即刻标断；`.pmore` `visibility:hidden` 阻断 `Shift+Tab`；`ProjectScene` 缺焦点环；`AiDrawer` 拖图/`NewProjectDialog` 建用户竞态；`DbDrawer.refreshAll` 缺错误捕获 | [state.ts](../desktop/src/state.ts)、[fileTransfer.ts](../desktop/src/fileTransfer.ts)、[FilePanel.vue](../desktop/src/components/FilePanel.vue)、[taskPolicy.ts](../desktop/src/taskPolicy.ts)、[overview.ts](../desktop/src/overview.ts)、[projectCoverage.ts](../desktop/src/projectCoverage.ts)、[OverviewView.vue](../desktop/src/components/OverviewView.vue)、[ProjectView.vue](../desktop/src/components/ProjectView.vue)、[SettingsDialog.vue](../desktop/src/components/SettingsDialog.vue)、[App.vue](../desktop/src/App.vue)、[ProjectScene.vue](../desktop/src/components/ProjectScene.vue)、[AiDrawer.vue](../desktop/src/components/AiDrawer.vue)、[NewProjectDialog.vue](../desktop/src/components/NewProjectDialog.vue)、[DbDrawer.vue](../desktop/src/components/db/DbDrawer.vue)、[BackupDialog.vue](../desktop/src/components/BackupDialog.vue) 全量修复并新增 [workstream7.test.ts](../desktop/src/workstream7.test.ts) | 已闭环 |
| W7 | CLI 帮助 / 文档 / 断链 | `silence`/`unsilence`、`MONGO_PASSWORD`/`MONGO_URI`、`software config apply` `FERRY_FILE_VALUE`、`rollout.drain` 英文说明、`monitor` 部分送达渠道打印及 6 处 `.md#L<n>` 断链 | 同步更新 [main.go](../cmd/ferry/main.go)、[monitor.go](../cmd/ferry/monitor.go)、[software.go](../cmd/ferry/software.go)、[softwareconfig.go](../cmd/ferry/softwareconfig.go)、[cli.md](cli.md)、[config.md](config.md)、[en/config.md](en/config.md)、[software-config.md](software-config.md)、[guides/monitor-backup.md](guides/monitor-backup.md)、[project-review-2026-12-15.md](project-review-2026-12-15.md)、[project-review-2026-12-19-verification.md](project-review-2026-12-19-verification.md) | 已闭环 |

---

## 二、终审对抗复查补充闭环（4 路独立复审 / 20 项深层细节缺陷）

在全量修复基础上，对全部改动与发版链路执行了第二轮 4 路独立对抗审查（Agent/回滚、DB/配置/传输、任务历史/MCP/AI、桌面端/文档），发现并全部闭环以下 20 项细节缺口：

| 批次 | 问题描述 | 修复落地与关键改动 | 状态 |
| --- | --- | --- | --- |
| F1 | `switchStatic` 首次发布回滚残留 `nginx-site.json`、发布前失败误报 `ROLLBACK_FAILED`、`site-disabled` 站点回滚未保停用状态、`staticRollbackSpec` 损坏探针时泄露新配置探针；`publishNginxSiteMode` 重载后写元数据失败未撤回生效配置 | [deploy.go](../internal/agent/deploy.go) 跟踪 `published` 与 `disabled`、清理回滚绑定与 `prev == ""` 撤销激活；[nginxsites.go](../internal/agent/nginxsites.go) 空文件卸载直接返回并在元数据写入失败时回滚重载 | 已闭环 |
| F1 | `switchNginxInstance` 旧配置缺少 `nginx-runtime.json` 时先保存再读探针且未兜底 `verFile/nginx.conf`、早期失败未标 failed、旧实例停用时误判探针失败；`ops.go` 手工回滚未兜底解析 `nginx.conf` | [nginxmove.go](../internal/agent/nginxmove.go) 先清零旧探针并回退 `verFile/nginx.conf` 解析后再保存、`oldWasRunning` 守卫回滚探针并记录早期失败；[ops.go](../internal/agent/ops.go) 补齐 `nginx.conf` 端口/域名回退 | 已闭环 |
| F1 | 跨类型（容器 ↔ 非容器）与 Docker 容器改名在 `appStatus` / `restoreService` / `rollbackService` / `startOne` 误用新配置类型或新容器名；`composeServiceTail` 按新配置校验 `AllServices`；多应用摘流复核遇 `starting` 早退拖慢致命错误发现 | [docker.go](../internal/proto/docker.go) 记录 `Container`；[docker.go](../internal/agent/docker.go) 新增 `installedRuntimeSpec` 与单元解析；[compose.go](../internal/agent/compose.go) 持久化 `AllServices` 并按实装校验；[ops.go](../internal/agent/ops.go)、[deploy.go](../internal/agent/deploy.go) 切换为实装运行态；[rollout.go](../internal/engine/rollout.go) 扫描完所有应用再返回可重试错误；新增 [final_audit_test.go](../internal/agent/final_audit_test.go) | 已闭环 |
| F2 | `retryPendingUploads` 未拦截历史损坏/空字节/空 SHA 元数据副本；`checkedBackupMeta` 接受 `{}` 空摘要；普通 `retry-upload` 缺审计；`applyBackup` 缺互斥锁、`!cfg.On` 漏报残留活跃定时器、`BackupRun` 未归一化 `root`；远端审计取消归一化与 `cmd/ferry/audit.go` 硬写 `os.Stdout` | [backupupload.go](../internal/agent/backupupload.go) 接入 `localBackupState(..., true, true)`；[backup.go](../internal/agent/backup.go) 强制校验 64 位 SHA-256、加锁 `applyBackup`、检测残留活跃 timer 与 `filepath.Clean(root)`；[audit.go](../internal/proto/audit.go) 与 [ferry.ts](../desktop/src/ferry.ts) 补全 `backup-retry-upload` 审计与分组；[audit_page.go](../internal/agent/audit_page.go)、[page.go](../internal/auditpage/page.go)、[audit.go](../cmd/ferry/audit.go) 补齐取消与 `cio.stdout` | 已闭环 |
| F3 | `software service save` 误读 `os.Getenv` 破坏桌面 `ferry serve`；`forward` 独立 CLI 未监听 `os.Interrupt`；`keep set` 未走 `SetKeepsWithReview`；`validate --from-env/--from-stdin` 吞掉 `ReadLocal` 错误；Kingbase 在 `filter`/`edit`/`estimate`/`import`/`import_inserts`/`ops`/`mcpserver/db` 仍有遗漏；`import.go` 取消未 `%w` 包装 `ctx.Err()`；`review_step4_test.go` 在 Linux CI 传相对路径给 `KeepPaths`；`engine/files.go` 顶层软链与 `UploadTree` 不一致；`multi.go` `needPins` 下载失败缺状态上报与 `continue` 支持 | [software.go](../cmd/ferry/software.go)、[forward.go](../cmd/ferry/forward.go)、[keep.go](../cmd/ferry/keep.go)、[main.go](../cmd/ferry/main.go)、[filter.go](../internal/dbx/filter.go)、[edit.go](../internal/dbx/edit.go)、[estimate.go](../internal/dbx/estimate.go)、[import.go](../internal/dbx/import.go)、[import_inserts.go](../internal/dbx/import_inserts.go)、[ops.go](../internal/dbx/ops.go)、[db.go](../internal/mcpserver/db.go)、[files.go](../internal/remote/files.go)、[review_step4_test.go](../internal/remote/review_step4_test.go)、[files.go](../internal/engine/files.go)、[multi.go](../internal/engine/multi.go) 全量修复；新增 [final_audit_kingbase_test.go](../internal/dbx/final_audit_kingbase_test.go) 并强化 [db_migration_e2e_test.go](../cmd/ferry/db_migration_e2e_test.go) 中事务中段回滚与多块回退用例 | 已闭环 |
| F4 | 旧单库 MCP `db-exec` 标题为 `改数据库 …`（操作 `db ai-exec`）未被前后端脱敏识别；`task-history list` 与 `clean --all --max-mb` 缺摘要告警透传和摘要驱逐；`mcp-log clean --all` 未清 `pending/corrupt/`、多行 JSON 暂存未压缩为单行 JSONL；AI 历史清理孤立 `.summary` 缺文件锁且 `relinkConversation` 未使用原子写入 | [csv.go](../internal/taskhist/csv.go)、[taskPolicy.ts](../desktop/src/taskPolicy.ts) 补齐 `改数据库 `/ `db ai-exec` 识别并升至 `summaryVersion = 5`；[summary.go](../internal/taskhist/summary.go)、[taskhist.go](../internal/taskhist/taskhist.go)、[tasks.go](../cmd/ferry/tasks.go) 新增 `ListWithWarnings` 与 `CleanAllWithLimit`；[log.go](../internal/mcpserver/log.go)、[log_pending.go](../internal/mcpserver/log_pending.go) 支持隔离目录清理与 `json.Compact`；[history.go](../internal/ai/history.go) 加锁复核并改用 `WriteFileAtomic`；新增 [final_audit_test.go](../internal/taskhist/final_audit_test.go) 与 [final_audit_test.go](../internal/mcpserver/final_audit_test.go) | 已闭环 |
| F5 | `diagnosticTargets` 在单机日志中按中文冒号伪造假目标名；`killDelivered` 存在 `Promise.race` 5s 宽限时序倒挂及已退出返回 `false` 误判；`ProjectView.disconnect` 未取消在途状态读取；`NewProjectDialog` 建用户与探测并发竞态；`AiDrawer` 拖图缺少遮挡校验与 `adding` 计数；`OverviewView.loadTunnels` 未走 `overviewReads` 且降级胶囊缺 `已查` 标识；`docs/en/config.md` 中 `rollout.drain.host: local` 与构建日志路径矛盾；`docs/config.md` DNS 服务商缺少 `huaweicloud`/`route53`；`test/e2e` 缺少 `.dockerignore` 导致构建镜像传输 2 GB 临时目录 | [platform.ts](../desktop/src/platform.ts)、[ferry.ts](../desktop/src/ferry.ts)、[state.ts](../desktop/src/state.ts)、[fileTransfer.ts](../desktop/src/fileTransfer.ts)、[FilePanel.vue](../desktop/src/components/FilePanel.vue) 引入 `wasCancelDelivered` 在取消帧送达瞬间即刻标记；[taskPolicy.ts](../desktop/src/taskPolicy.ts)、[ProjectView.vue](../desktop/src/components/ProjectView.vue)、[NewProjectDialog.vue](../desktop/src/components/NewProjectDialog.vue)、[AiDrawer.vue](../desktop/src/components/AiDrawer.vue)、[OverviewView.vue](../desktop/src/components/OverviewView.vue)、[SettingsDialog.vue](../desktop/src/components/SettingsDialog.vue) 补齐全部守卫；同步修正 [en/config.md](en/config.md)、[config.md](config.md)、[cli.md](cli.md) 与 [test/e2e/.dockerignore](../test/e2e/.dockerignore)；新增 [finalAudit.test.ts](../desktop/src/finalAudit.test.ts) | 已闭环 |

---

## 三、全量构建与发版级回归/E2E 实测结果

全部验证均在 Windows 11 amd64 工作区（Go 1.26.9、Node 24、Rust Cargo、Docker Desktop、Python Playwright）使用最新重编的双架构内置 `ferry-agent`（`linux/amd64` `ac771cb4b1b2`、`linux/arm64` `fd2d9b17383e`）与 Windows Sidecar 实跑通过：

### 3.1 静态检查、单测、竞态检测与打包核验

| 验证维度 | 执行命令 | 实测结果 |
| --- | --- | --- |
| Go 代码格式 | `gofmt -l internal cmd scripts` | **PASS**（输出为空，0 个未格式化文件） |
| Go 静态检查 | `go vet ./...` | **PASS**（0 告警） |
| Go 全仓单测 | `go test -count=1 ./...` | **PASS**（全部 **37/37** 含测试包通过） |
| Go 竞态检测（11 核心并发包） | `go test -race -ldflags='-linkmode=external' -count=1 ./internal/agent ./internal/engine ./internal/remote ./internal/dbx ./internal/taskhist ./internal/gitinfo ./internal/config ./internal/mcpserver ./internal/ai ./internal/ui ./cmd/ferry` | **PASS**（**11/11** 包通过，**0 data races**） |
| Desktop 类型检查 | `cd desktop && npx vue-tsc --noEmit` | **PASS**（0 TS 错误） |
| Desktop 全量单测 | `cd desktop && npx vitest run` | **PASS**（**100/100** 文件，**655/655** 测试全部通过） |
| Desktop 生产构建校验 | `cd desktop && npx vite build` | **PASS**（1.61s，0 报错） |
| Tauri / Rust 单元测试 | `cd desktop/src-tauri && cargo test --locked --offline --lib` | **PASS**（**16/16** 通过） |
| 文档本地链接与锚点校验 | `python scripts/checklinks` | **PASS**（1138 links / 52 Markdown files，0 errors） |
| 双架构 Agent + Sidecar 重编 | `scripts/build.ps1` + `cd desktop && npm run sidecar` | **PASS**（`linux/amd64` 16.2 MB、`linux/arm64` 14.8 MB、`ferry.exe` 80.2 MB + Sidecar 更新完成） |
| 发布流程脚本测试 | `scripts/test-release.ps1` | **PASS**（**35/35** 通过） |
| Windows 安装包与 Sidecar 检查 | `scripts/test-installer-windows.ps1 -CheckOnly` | **PASS**（**20/20** 通过，`ferry serve` 握手与内嵌双架构 Agent SHA-256 核验通过） |
| Release Notes 生成测试 | `node --test scripts/release-notes.test.mjs` | **PASS**（**6/6** 通过） |

### 3.2 发版级全量 E2E 测试矩阵（`test/e2e/run-all.sh` 10 大套件 + OpenSSH + Playwright）

| # | E2E 套件 | 覆盖范围 | 实测结果 | 耗时 |
| --- | --- | --- | --- | --- |
| 1 | `selfcheck` | E2E 断言框架与不停机采样守卫自检 | **PASS**（15 通过，0 失败） | 2s |
| 2 | `update` | 签验更新（Ed25519 + SHA-256）、跨版本与模拟 GitHub 服务 | **PASS**（16 通过，0 失败） | 76s |
| 3 | `software-custom` | 自定义软件模板安装、无模板 `--package` 升级、回滚与备份 | **PASS**（42 通过，0 失败） | 95s |
| 4 | `database-migration` | PG 17（含 5 类序列推进、DataOnly/replace 与事务中段回滚）、MySQL 8.4（`local_infile=ON/OFF` 与多块严格 CSV）、MariaDB 11.4 | **PASS**（0 失败） | 50s |
| 5 | `database-native` | 服务器端原生 `mysqldump`/`mariadb-dump`/`pg_dump` 迁移与中继物理克隆 | **PASS**（0 失败） | 158s |
| 6 | `docker-apps` | Docker 单容器、Compose 栈、增量层缓存、不停机槽位与回滚 | **PASS**（58 通过，0 失败） | 115s |
| 7 | `network-fleet` | 多机分组滚动、灰度观测、摘流恢复、跳板机与故障策略 | **PASS**（52 通过，0 失败） | 52s |
| 8 | `backup-db-ops` | 定时备份、离线 SigV4 S3 异地加密补传/放弃、数据库维护与 MCP 审批流 | **PASS**（48 通过，0 失败） | 50s |
| 9 | `runtimes` | 服务器 JDK / Node.js / Python / .NET 离线与镜像安装、自定义目录与安全卸载 | **PASS**（171 通过，0 失败） | 127s |
| 10 | `core` | 真实 systemd 双机部署、不停机切换、静态站点/Nginx 托管与迁移、HTTPS/ACME、应用与团队 age 密钥、防火墙、SSH 会话、审计与历史 | **PASS**（1352 通过，0 失败） | 928s |
| 11 | `forward-ssh.sh` | 真实 OpenSSH 容器端口转发、目录排空与软链/成环/失效软链下载 | **PASS**（0 失败） | 8s |
| 12 | `overview-keyboard.py` | 真实 Playwright 浏览器全局工作台键盘导航、激活与焦点环校验 | **PASS**（9/9 通过） | 6s |

结论：全部 12 项发版级 E2E 套件（总计 **1,763+** 项壳层与浏览器断言 + 全部真实数据库/OpenSSH Go E2E 用例）与全仓静态/单测/竞态/打包校验均达到 **100% 零失败**，满足正式发版门禁标准。
