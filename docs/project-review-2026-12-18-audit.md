# Ferry 评审修复复核报告（针对 30 项整改）

**复核日期**：2026-12-18  
**对应原始评审**：[project-review-2026-12-15.md](project-review-2026-12-15.md)（共 33 项：3 项 P0 + 30 项 P1/P2）  
**复核对象**：当前工作区源码（基于 `f7b5ed8` 之上的本地未提交修改，含全部 5 批次整改）

---

## 1. 复核结论总览

### 1.1 自动化验证结果（全绿）

| 检查项 | 命令 | 结果 |
| --- | --- | --- |
| Go 代码格式 | `gofmt -l internal cmd scripts` | 通过（无输出） |
| Go 静态检查 | `go vet ./...` | 通过 |
| Go 全量单测 | `go test -count=1 ./...` | 全包通过 |
| Go 竞态检测（6 个核心包） | `go test -race -ldflags='-linkmode=external' -count=1 ./internal/agent ./internal/engine ./internal/remote ./internal/dbx ./internal/taskhist ./internal/auditpage` | **全部通过（0 竞态）** |
| 桌面端类型检查 | `cd desktop && npx --no-install vue-tsc --noEmit` | 通过 |
| 桌面端单元测试 | `cd desktop && npx --no-install vitest run` | 通过（81 个文件，494 项测试） |

### 1.2 33 项总体状态分布

- **3 项 P0（#01、#04、#10）**：已在上一轮复核验收通过（`#01` 仅余 1 处 `enabled-runtime` 清理边角、`rollout.go` 已并入 `#02`；`#04` 遗留的 `monitor off` 归入 `#05`）。
- **本轮 5 批次共 30 项（19 P1 + 11 P2）复核结果**：

| 结论分级 | 数量 | 对应编号 | 说明 |
| --- | :---: | --- | --- |
| **完全完善** | **3** | `#14`、`#23`、`#25` | 端到端逻辑、边界、测试均已闭环，无需返工 |
| **基本完善但有小遗留** | **19** | `#03, #05, #06, #07, #11, #12, #13, #15, #16, #17*, #20, #21, #22, #24, #26, #27, #28, #31, #33` | 核心修复方向正确，存在边界/遗漏入口或体验瑕疵（**注：`#17` 引入 2 处真实回归需优先修**） |
| **部分修复仍有明显缺口** | **8** | `#02, #08, #09*, #18, #19, #29, #30, #32` | 存在明确回归、关键路径漏改，或核心验收要求未落地（**注：`#09` 含 100% 必败回归**） |
| **未修复** | **0** | — | 全部 30 项均有实质代码改动 |

---

## 2. 第一优先级：阻断回归与真实 Bug（必须优先修复）

以下 7 项存在**会直接破坏现有功能、造成数据/连接问题或使新功能失效**的真实缺陷，建议最先返工并补充对应回归测试。

### 2.1 【#09 · 严重回归】AI / MCP 修改软件配置并生效（`apply: true`）100% 必败；Docker `HEALTHCHECK` 误判失败

- **问题 1（100% 回归）**：
  - **现状**：`internal/agent/softwareconfig.go:92` 改为强制校验 `q.Revision != "" && doc.Revision == q.Revision`；但 `internal/engine/ai_patch.go:456-464`（同时服务内置 AI 助手和 MCP `software_config_edit`）在 `save` 成功后发起 `apply` 时构造 `applyReq, _, _ := a.toReq("apply")`，**未从 `saveRes` 提取并填充新的 `Revision`**，导致所有 `apply: true` 调用 100% 报错「配置版本已变化或未经审阅，请重新查看差异后操作」。
  - 同时 `internal/engine/ai_patch.go:463` 仍硬编码 `"，并已重载/重启生效。"`，未透出 agent 返回的诚实消息；工具描述 `ai_patch.go:357, 368, 409` 与 `internal/mcpserver/aitools.go:195` 也仍写“立即重载/重启生效”。
  - （附带发现：`ai_patch.go:275-280, 315-330` 预期 `read` 返回嵌套 `file.path`/`file.readOnly`/`file.apply`，而 `agent.readConfig` 返回扁平 `filetext.Document`，可一并核对。）
- **问题 2（Docker 容器误判）**：
  - **现状**：`internal/agent/softwareconfig.go:98-103, 794-804` 在重载/重启后仅等 500ms 即检查 `docker inspect` 输出，要求 `v == "running" || v == "running healthy"`。对于配置了 `HEALTHCHECK` 的正常容器，重启后 `start-period` 或首次探活期间状态为 `"running starting"`，会在 500ms 处被误判失败。
- **修改建议**：
  1. 在 `ai_patch.go:449-464` 从 `saveRes` 解析出保存后的 `Revision` 赋给 `applyReq.Revision`，并将 agent 返回的 `message` 透出到结果文案中。
  2. `checkAppliedService` 对 Docker `running starting` 做宽限/轮询等待或明确返回“容器已启动、健康检查进行中”而非直接报失败（并对 `exited` 留心 Debian/Ubuntu 下 `postgresql.service` 等 `RemainAfterExit=yes` 伞状单元）。
  3. 补充 `aiSoftwareConfigEdit(..., apply=true)` 与 Docker `running starting` / `running unhealthy` 的单测。

### 2.2 【#17 · 严重回归】`DeployDialog.vue` 阻塞无 `changes` 目标部署 & 切换运行环境后无法部署

- **问题 1（阻塞首次/未缓存密码服务器部署）**：
  - **现状**：`desktop/src/components/DeployDialog.vue:60` 的 `canStart` 新增了 `targets.value.every(t => !!reviews.value[t]?.data && !reviews.value[t].loading)`。而 `loadChanges`（`DeployDialog.vue:74-84`）不触发 `trustRequest` / `secretRequest`，首次连接未知指纹或密码未缓存的服务器时会落入 `reviews[t].error`，导致**「部署」按钮永久置灰**——与同文件 `L67` 注释及 `L394` 页面提示「读不到 … 上运行的版本：… 仍可部署，开始后会执行预检」直接矛盾。
- **问题 2（切换运行环境后必定报错关闭弹框）**：
  - **现状**：`desktop/src/components/DeployDialog.vue:69` 将 `const reviewedConfig = JSON.stringify(props.info)` 固化为初始化常量，从未随 `watch(() => props.info, ...)` 更新。用户在弹框内点击「切换运行环境」（`ProjectView.vue:1235` 更新了 `props.info`）后再点「部署」，`L236` 必触发「项目配置已经变化，请重新打开部署审阅」并强制关闭弹框。
- **问题 3（总览仍对成功备份展示“重跑”）**：
  - **现状**：`desktop/src/components/OverviewView.vue:929-949` 对所有非运行中任务（含 `status === 'ok'`）只要有 `tk.retry` 就展示「重跑」按钮，且对 `db backup` 仍标「重跑」而非像 `TaskDrawer.vue:514` 仅在失败/中断态标「仅重做备份，不还原」。
- **修改建议**：
  1. `canStart` 允许目标处于“加载完成且无冲突（即使 `changes` 报错）”时可部署，但对无法对比变更的目标在提交前二次核对或给出显式确认提示；同时处理 `L245` 在原本就是 `error` 态时的比对逻辑。
  2. 将 `reviewedConfig` 改为响应 `props.info` 合法更新（如切换运行环境回调后同步刷新基准快照，仅在外部未通过本弹框修改 `ferry.yaml` 时拦截）。
  3. `OverviewView.vue:941` 仅对 `failed` / `interrupted` 展示重试，并与 `TaskDrawer.vue` 文案保持一致。

### 2.3 【#19 · 真实 Bug】凭据清理失败时前端无 `try/catch` 静默异常、保存进入重名死胡同

- **现状**：
  - Go 侧版本化凭据引用与待清理 WAL（`internal/dbx/store.go` + `internal/dbx/credentials.go`）本身实现扎实、无明文泄露。
  - **缺口 1（删除静默异常）**：当 `dbx.Remove` 已删掉 `connections.json` 中的连接、但 `cleanupStore(next)` 清理旧凭据失败时，`cmd/ferry/db.go:476-477` 返回 `fail(err)` → `desktop/src/db.ts:946` 抛错（跳过 `removeQueryHistory`、`delete sessionEnv`、`loadDbConns()`）→ **`desktop/src/components/db/DbDrawer.vue:1335` 调用 `await removeDbConn(d.conn.id)` 没有任何 `try/catch`**，变成静默 unhandled rejection：用户看不到任何报错，树上仍残留已删连接。
  - **缺口 2（保存状态错位与新建重名死胡同）**：当 `persistDBStore(next)` 已落盘、但 `cleanupStore(next)` 失败（包括清理历史遗留的无关 `old.Pending` 失败）时，`dbx.Save` 返回 `(nil, err)`（`store.go:356-358`）：
    - `cmd/ferry/db.go:466-469` 直接 `return fail(err)`，**跳过了 `dbx.Default.Close(saved.ID)`**（旧连接池留在缓存）；
    - `desktop/src/db.ts:927-933` 抛错跳过 `loadDbConns()`；
    - `desktop/src/components/db/DbConnDialog.vue:395-400` 保持弹窗处于「新建」态，用户再点保存撞上 `store.go:308` 报「已经有叫『…』的连接了」而卡死。
  - **缺口 3（无待清理凭据的展示与重试入口）**：连接删除后若凭据清理失败，用户刷新/重启后列表里已无该连接，界面没有任何地方展示 `pending` 待清理项或提供「重试清理」按钮。
- **修改建议**：
  1. `dbx.Save` / `dbx.Remove` 区分「连接配置提交失败」与「配置已提交但有待清理凭据告警」（返回已保存结果 + `CleanupWarning` / `PendingCount`），确保提交成功后 `dbx.Default.Close`、前端刷新列表、关闭弹窗并弹出带重试入口的 warning。
  2. 为 `DbDrawer.vue:1335` 补齐 `try/catch` 错误展示，并增加查看/重试清理待回收系统凭据的轻量入口（CLI + 桌面端）。

### 2.4 【#29 · 真实 Bug】多机 AI 排障在真实部署中会滤空全部 `step`/`info`/`warn`/`error` 日志

- **现状**：
  - `desktop/src/taskPolicy.ts:45` 过滤多机日志的条件为：`t.lines.filter(l => l.target === target || (!multi && !l.target))`。
  - 但 Go 后端 `internal/engine/multi.go:663-674` 的 `targetReporter.Step / Info / Warn / Error` **从未设置 JSON 的 `"target"` 字段**，只是把服务器名拼进 `msg` 前缀（如 `{"kind":"error","msg":"node-b：..."}`）；只有 `ui.JSON.Event`（`internal/ui/console.go:338-340`）设置了 `target`。
  - 导致真实多机部署失败点击「让 AI 看看」时，该失败节点的预检、SSH、上传、灰度、回滚警告等全部 `step/info/warn/error` 日志被静默滤空（单测 `desktop/src/reviewTasks.test.ts:9-16` 人工构造了带 `l.target` 的假数据，未暴露此问题）。
  - 另：`taskPolicy.ts:37-38` 当多机任务 `interrupted`/`cancelled` 且同时已有 1 台 `failed` 时（如 `onFailure: continue`），`options` 仅包含 `failed` 节点，排除了仍处未知态的被中断节点。
- **修改建议**：
  1. 在 `internal/ui` + `internal/engine/multi.go` 的 `targetReporter` 中为 JSON 输出的 `step`/`info`/`warn`/`error` 同步透传结构化 `target` 字段（并在 `taskPolicy.ts:45` 兼容历史日志的 `l.msg?.startsWith(target + '：')`）。
  2. 当任务为 `interrupted`/`cancelled` 时，将未明确成功的节点也纳入 `diagnosticTargets` 可选范围；将 `TaskDrawer.vue:226-228` 的手打目标名改为可点选列表体验更佳。

### 2.5 【#15 · 真实 Bug】PostgreSQL 只读事务 `d.tx` 缺 `SAVEPOINT` 触发 `25P02`

- **现状**：`internal/dbx/dump.go:108` 在 PostgreSQL 上开启只读事务 `d.tx`。当 `pgFunctions`（`dump.go:501`）或序列当前值读取（`dump.go:390`）因权限不足报错时，代码记入 `d.notes` 后继续沿用同一 `d.tx` 执行后续查询。在 PG 中事务内任意语句失败都会进入 aborted 状态（`SQLSTATE 25P02`），导致后续全部查询立即失败：
  - 普通用户导出（`Backup: false`）：无法按设计带警告完成，整份导出直接报 `current transaction is aborted`；
  - 保护性备份（`Backup: true`）：虽仍会阻断还原，但丢失了 `checkDumpComplete` 的清晰遗漏清单。
- **修改建议**：在 PG 转储的可降级元数据查询（`pgFunctions`、序列 `last_value`）外包裹 `SAVEPOINT` / `ROLLBACK TO SAVEPOINT` / `RELEASE SAVEPOINT`，并补一例权限受限 PG 查询报错后继续收集遗漏的回归测试。

### 2.6 【#18 · 明显缺口】`import-csv` 失败仍把含业务数据的原始 DB 报错写入长期任务文件

- **现状**：
  - `import-sql` 路径的脱敏与旧记录迁移已完整闭环。
  - 但 **`import-csv` 失败路径未脱敏**：`internal/dbx/import.go:527, 529, 639, 711, 717` 返回 `cl.explain(err)`，而 `client.go:920` 对非认证/网络错误原样返回驱动错误（含 MySQL `Duplicate entry '<业务值>'`、`Incorrect value: '<单元格原文>'` 或 PG `COPY line N: "<原文>"` / `DETAIL: Key=(<原文>)`）。
  - `cmd/ferry/db.go:1062` 在 `auditDB` 中对该错误做了脱敏，但 `L1064` 直接 `return fail(err)` 下发原文；`desktop/src/state.ts:369` 仅给 `import-sql` 标 `sqlFile: true`；`internal/taskhist/taskhist.go:125` 未覆盖 `db import-csv`，导致含敏感业务值的报错被长期持久化到 `tasks/<hid>.json` 与 `summaries/<hid>.json`。
- **修改建议**：统一将 `db import-csv` 的持久化错误纳入 `taskhist` 脱敏（保留行号/阶段/错误类别与安全摘要，不持久化驱动回显的单元格值与键值），并补充 `import-csv` 含合成敏感标记的落盘与摘要缓存测试。

### 2.7 【#24 · 真实资源泄漏】并行上传早退或 `len(tasks) == 0` 时泄漏复用连接 `opts.Extra`

- **现状**：
  - `te.unhealthy` 竞态与 `registerExtra` 中止后归还已修复，6 包 `-race` 全绿。
  - 但在 `internal/remote/parallel.go:364-482, 873-880, 1024-1027` 中，调用方通过 `s.conn.takeUploadExtras(...)` 借入并记入 `uploadActive` 的 `opts.Extra`，**直到 `L873`（`if len(tasks) > 0` 内部）才加入 `extras`**。
  - 只要在 `L873` 之前提前返回（ctx 已取消、`primary.sftpClient()` 失败、`.part` 创建/stat/truncate 失败、`os.Open` 失败），或走 `else` 分支（`len(tasks) == 0`，如断点续传已全部完成或 0 字节文件），`finishExtras()` 面对的是空 `extras`（或未执行），导致 `opts.OnExtraDone` 永不被调用；且 `conn.closeUploadPool()`（`session.go:208-225`）不关闭 `uploadActive`，连接永久泄漏。
- **修改建议**：在函数入口处尽早注册 `opts.Extra` 并通过统一的 `defer`（受一次性保护）确保每条 `opts.Extra` 在任意返回路径都精确回调一次 `OnExtraDone(c, ok)`；在 `parallel_test.go` 补充早退、0 任务及取消时的 `OnExtraDone` 精确计数测试。

---

## 3. 第二优先级：核心缺口补齐（#02、#08、#06、#30、#32、#28）

### 3.1 【#02 · 明显缺口】摘流回滚复核、接管前恢复与 `servedStatic` 仍用新探针/新类型

- **现状**：
  1. `internal/engine/rollout.go:822, 828`：`confirmTargetVersions` 仍用本地**新配置** `sp.Job != nil` 和 `sp.Health` 判活（而不是远端 `appStatus` 已按实装版本返回的 `a.Job != nil` 及已安装版本探针状态）：
     - 旧常驻 → 新 job 失败回滚后，`sp.Job != nil` 直接 `continue`，跳过活性与健康检查即恢复 LB 流量；
     - 旧无探针 → 新有探针失败回滚后，`a.Healthy == nil` 与新 `sp.Health != ""` 冲突，误拒恢复流量。
  2. `internal/agent/ops.go:287-359`（`toLegacy`/`startLegacy`）未清空 `target.Health`，`L322`/`L353` 用新探针等待接管前旧服务，且未清 `health.json`；`internal/agent/deploy.go:1009` 恢复被停冲突单元 `c` 同样传入新 `s.Health`。
  3. `internal/agent/ops.go:846`：`appStatus` 条件为 `s.ZD == nil && s.Type != proto.TypeStatic`，漏了 `servedStatic`（而 `deploy.go:576` 已为其写 `probe.json`）。
  4. 部署/回滚到 job 或首次部署失败尾段未清理先前常驻服务留下的 `health.json`（`deploy.go:824-847, 999`、`ops.go:226-234`）。
- **修改建议**：在 `proto.AppStatus` 区分“版本配置了探针 / 明确无探针 / 历史无探针记录”；`confirmTargetVersions` 改为依据 `a.Job` 与该标志核验；清理 `toLegacy`、冲突单元、`servedStatic` 与切到 job 时的探针残留；补 `afterSwitch` 钩子失败与 `confirmTargetVersions` 测试。

### 3.2 【#08 · 明显缺口】仅做了按渠道 FIFO 阻塞，未按问题键合并且引入 3 个新问题

- **现状**（`internal/agent/monitor_delivery.go:78-186`、`internal/agent/monitor.go:45-52`）：
  1. **无问题键追踪与合并**：`pendingNotice` 未记录问题键，渠道恢复后仍先发原样旧 `alert`（无历史补发或当前状态说明），再发 `recovered`；若后者遇限流失败，值班人仍会只看到过时故障。
  2. **跨问题队头阻塞（回归）**：按整个 `project/target + channel` 阻塞导致某条老消息退避到 32–64 分钟时，同项目下**其他完全无关的新紧急故障**也会被同一渠道阻塞长达 64 分钟。
  3. **静默窗口内恢复留下“幽灵告警”（Bug）**：静默前某 `alert` 失败入队，静默期间恢复时 `monitor_delivery.go:102-104` 直接丢弃 `recovered`，不消除队列中的旧 `alert`；静默结束后会补发一条永远不会收到恢复的旧告警。
  4. **多渠道误记送达与误加退避（Bug）**：`monitor_delivery.go:169-182` 中渠道 `b` 发送成功而渠道 `a` 因前置消息被阻塞跳过时，`errs` 为空导致事件历史误记 `Delivered: true`，同时对从未向 `a` 发过请求的 `pn1` 施加了 `Next = now + 1m` 退避，反而把 `recovered` 拖延到下个巡检周期。
- **修改建议**：在 `pendingNotice` 中增加向后兼容的问题条目结构（`Key` + `Action` + `Text`），按 `project/target + channel + problemKey` 维护合并与顺序——同问题已恢复时合并为“曾故障（时间），现已恢复”并在历史中记录合并原因；不同问题互不阻塞；静默期间恢复也能消解/标注队列中的旧 `alert`；未尝试发送的渠道不计失败退避，且仅在全部剩余渠道送达后才记 `Delivered: true`。

### 3.3 【#06 · 重要运营缺口】拒绝迁往新存储时缺少“放弃补传/仅保留本地”出口

- **现状**：策略指纹与确认令牌（`backupupload.go:46-56, 201-253, 600-657`）已做好，但当操作者切换存储/接收人并**决定不把旧归档发往新目的地**时，CLI 与 UI 均无「放弃补传 / 仅留本地」操作（即使删文件也会被标为缺失保留在队列）。导致此后每次定时 `BackupRun`（`backup.go:1605-1610`）都会因旧积压策略不匹配持续返回退出码 `1`，systemd 与监控持续告警。
- **补充**：`BackupDialog.vue:358-366` 积压告警条未直接展示策略变更差异；`cmd/ferry/backup.go:15` 帮助文本漏了 `--retry-policy`；`review_batch2_test.go:66-85` 只测了纯函数 `deliveryChanges()`，缺少**双模拟 S3 桶**端到端测试（未确认不发新桶、仅换凭据可续传、正确令牌可迁移、过期令牌拒绝）。
- **修改建议**：增加带确认的「仅保留本地 / 移出补传队列」动作（或按策略将拒迁条目归档出待传队列），补齐双模拟桶端到端测试。

### 3.4 【#30 · 明显缺口】取消态徽章前后矛盾，桌面文件传输未接入

- **现状**：
  1. `TaskDrawer.vue:398` 与通知显示橙色「取消后待核对」，但 **`TaskDrawer.vue:424`（详情顶栏徽章）** 和 **`OverviewView.vue:356-364, 909`（最近任务）** 未判断 `cancelled`，仍显示红色「失败」。
  2. 桌面文件管理器上传/下载/压缩/解压直接走 `desktop/src/components/FilePanel.vue:944-977, 1296-1303`，不经 `startTask()`，导致 `taskPolicy.ts:15` 的 `files ` 分支在桌面端为死代码，`FilePanel.vue:960` 仍只弹「已取消」。
  3. `desktop/src/App.vue:238` 关闭窗口确认框仍硬编码「服务器上已经开始的切换会继续完成」；`taskPolicy.ts:10-12` 对 `connecting`/`preflight`/`uploading` 阶段及本地 `runtime` 下载的文案可更精准。
- **修改建议**：统一 `TaskDrawer` 详情徽章与 `OverviewView` 的取消态样式；在 `FilePanel.vue` 取消按钮/提示及 `App.vue` 关窗确认中按当前操作展示作用域说明。

### 3.5 【#32 · 明显缺口】4 处高频入口文案仍与实际自动确认设置直接冲突

- **现状**：本轮仅改了 `README.md:15` 与 `AiDrawer.vue:1419`，以下 4 处仍保留旧的“每一步/每个改动都先问你”表述：
  1. `desktop/src/components/ProjectView.vue:1352`（AI 助手主入口按钮 tooltip）；
  2. `desktop/src/components/SettingsDialog.vue:1282`（设置 → AI 首次配置说明）；
  3. `desktop/src/components/AiDrawer.vue:1449`（开启允许改动后的空对话引导文案）；
  4. `README.en.md:15`（英文首页未同步非生产有限自动确认、生产/数据库写入限制与外部 IDE 审批说明）。
- **修改建议**：统一同步上述 4 处文案，并在 `docs/guides/ai-mcp.md` 补充“测试环境启停 / 生产请求 / 数据库写入”三组对照场景说明。

### 3.6 【#28 · 界面逻辑 Bug】未探测项目误标黄并计入 `detected`、侧栏忽略过期

- **现状**：
  1. `OverviewView.vue:126` / `ProjectView.vue:475` 调用 `configureCoverage` 后即写入 `{ checked: 0, expected: N, ... }`；`desktop/src/overview.ts:95-100` 只要 `summary[p.path]` 为 truthy 就计入 `detected++`，导致从未打开的项目在点刷新后顶栏变成「已读 N/N 个项目 · 状态未核全」、卡片从灰色「未检测」变成**黄色警告「已查 0/N 台」**。
  2. `desktop/src/App.vue:498` 给侧栏 `ProjectScene` 传 `:summary` 时只查 `checked === expected && !failed`，**未查 `expired(...)` 和 `checked > 0`**，导致 5 分钟过期后侧栏一直绿灯；`App.vue:522` 也会显示 `已查 0/2 台 · 0/0 运行中`。
  3. `OverviewView.vue:130` 传 `--background` 仅复用活跃连接，若已授权目标 SSH 空闲断开，手动点刷新会报失败并弹警告；`ProjectView.vue:511, 541-554` 整页刷新超时（60s）被 `signal.aborted` 拦截未记为 `failed: 1`。
- **修改建议**：`computeProjectHealth` 仅把 `checked > 0 || failed > 0` 计入 `detected`；卡片在 `checked === 0 && failed === 0` 时继续显示灰色「未检测」；`App.vue:498, 522` 复用 `complete()` / `expired()`；明确提示刷新依赖活跃连接或在手动刷新时允许重连已授权免交互目标。

---

## 4. 第三优先级：其余基本完善项的剩余细项（按 5 批次整理）

以下条目主干均已修通，剩余为边界完善、入口补齐或测试补强，可按需一并收尾：

### 第一批（#11、#12、#13）
- **#11（CSV 导出/导入细节）**：
  - `csv-null`（`\N` 无损导出）目前仅接在 `DbTableView.vue:307`（且漏了“按当前筛选”文字），以下 4 个导出入口漏接：`DbDrawer.vue:1185`（树右键）、`DbObjects.vue:299`（对象页）、`DbQuery.vue:420`（查询结果）、`DbBrowseTable.vue:153`（SQLite/ClickHouse/达梦等表视图）。
  - `internal/dbx/import.go:555-558`：分批提交模式下后续行报 CSV 格式错时，漏提示「已提交批次含 N 条输入」。
  - `DbCsvImport.vue:151`：`r?.mixed || r?.unknown` 共用文案，导致 `skip/fail` 触发 `unknown` 时误出现「覆盖」字样；`import.go:917`（PG COPY）可优先采用 `CommandTag.RowsAffected()`。
- **#12（SQL 文件部分失败细节）**：
  - `internal/dbx/import.go:223-225`：当非 SQL 异常中止（如 `COPY` 缺少 `\.` 或 I/O 读错）时，`ImportSQLStoppedError.Error()`（`L79-85`）未输出 `Cause`，用户看不到中止原因；`TaskDrawer.vue` 可补充展示已落盘的 `lastSuccessfulStatement`。
- **#13（SQL 文件续传细节）**：
  - `internal/dbx/import.go:842, 888-897` 仍残留不可达的 `startOffset > 0` Seek 分支；`L183, 209` 对 GBK / `.sql.gz` 仍拿解压/转码后的字节数比原始文件大小 `total`，进度条会超 100%。

### 第二批（#03、#05）
- **#03（Git 工作区核验细节）**：
  - `internal/engine/gitsource.go:35-79`：产物路径在仓库外（如 `../dist/app.jar`）或纯拉取镜像的 Docker 应用，在 `requireClean: true` 下会被误判 `Unverified` 拦住；`gitsource.go:46-50` 仅查 `Compose.File[0]` 且未查 `artifact.files`。
  - 展示层（`gitinfo.go:56-68`、`gitsource.go:106-113, 149-176`、`changes.go:168-200`）未标示 `Unverified`，且 `git` 命令不可用时仍提示「不在 git 仓库里」。
  - `docs/en/config.md:54`、`internal/config/schema.json:58`、`desktop/src/schema.ts:516` 需同步更新文案；补 `internal/engine/` 级 `requireClean` 单测。
- **#05（备份/监控定时器细节）**：
  - `BackupDialog.vue:378-391` 定义了 `next?: string` 却未在表格中渲染下次触发时间；`cmd/ferry/backup.go:161-191` 未展示逐项 `it.TimerError`。
  - `internal/agent/monitor.go:241-263, 347-365`：`monitor off` 在 `idx < 0` 时不清理残留活动定时器（历史部分失败后无法通过重试 `off` 停掉）。
  - `BackupDialog.vue:209-212` 与 `MonitorDialog.vue:102-108`：开启失败时也应 `await load()` 以刷新展示 `timerError` 异常态；监控状态建议补充 `Next` 下次触发时间与 `LastRun` 逾期检查。
  - `internal/agent/backup_schedule.go:49-58`：`systemd-analyze calendar --base-time` 兼容旧版 systemd 及数字时区（如 `+08`）解析。

### 第三批（#21、#22、#33）
- **#21（反向隧道细节）**：
  - `cmd/ferry/forward.go:93-96, 112-115, 208-211`：独立 CLI 前台模式仅等 `<-cio.ctx.Done()`，监听异常退出后 CLI 静默挂起不退出。
  - 监听异常退出直接从 `forwards.m` 删除，UI 无法区分「正常关闭」与「监听异常失效」；`OverviewView.vue:630` 未标 `t.draining`；`--vhost`（`forward.go:711-781`）drain 不断开无 `IdleTimeout` 的空闲 HTTP/1.1 keep-alive 连接。
  - `internal/engine/forward_ssh_test.go:20-23, 127-135` 未接入 CI 且 `round == 1` 未断言 drain 期间拒绝新连接及尾连接退出自动完成。
- **#22（多路径下载重名细节）**：
  - CLI、AI `files_download`（`ai_files.go:290`）、MCP `files_download`（`mcpserver/files.go:220`）均未返回改名后的实际本机文件名清单（AI/模型不知道 `/two/a.txt` 被存成了 `a (2).txt`）；也未提供保留相对目录/跳过等选项。
  - `Engine.Download` 预检（`internal/engine/files.go:811-821`）只 Lstat 原 `Base`，与实际改名目标 `a (2).txt` 存在错位。
  - `Upload` / `UploadTree`（`internal/engine/files.go:769-804`、`internal/remote/files.go:347-449`）仍无同批重名保护；`os.Link` 在 FAT32/exFAT 等不支持硬链接卷上缺说明或降级策略。
- **#33（并发测试与 CI 细节）**：
  - `internal/engine/agentserve.go:291-293`：后台探活协程内直接读全局变量 `serveProbeTimeout`，建议在启动协程前捕获局部变量。
  - `.github/workflows/test.yml:33-43`：`race` job 建议扩大到全仓库或至少加入 `dbx`/`taskhist`/`auditpage`/`mcpserver`/`ai`，并在运行前先执行 `bash scripts/build.sh` 避免跳过内嵌 `agentbin` 路径测试。

### 第四批（#20、#31）
- **#20（任务清理与重启恢复细节）**：
  - `cmd/ferry/tasks.go` 与 `taskhist.Clean` 尚未在运行中任务导致超出 `TaskMaxMB` 时返回/展示空间超限告警；`TaskDrawer.vue:294-300, 472-486` 在 `status === 'interrupted'` 时，目标芯片不应继续显示闪烁蓝点「切换中」，应改为静态「最后已知阶段」。
- **#31（总览键盘无障碍细节）**：
  - 键盘双击与 Space 劫持已完全解决；遗留：外层容器 `role="button"` 嵌套原生 `<button>` 不符合 ARIA 规范，且 `.ov-panel`/`.ov-conn-table`/`.ov-task-list` 的 `overflow` 会裁切外扩 3px 的 `:focus-visible` 轮廓（建议改为内嵌焦点样式 `outline-offset: -2px`）；补充 `.ov-conn-tile`/`.ov-tunnel-item`/`.ov-retry-btn` 键测。

### 第五批（#07、#16、#26、#27）
- **#07（手动备份提示细节）**：
  - `BackupDialog.vue:219-223`：点击单项「现在备份」时用目标全局 `result.pendingUploads` 判断告警，若其他备份项有旧积压会误伤当前纯本地项或已成功上传项的提示；`cmd/ferry/main.go:118` 顶层 usage 与 `docs/cli.md` 漏列 `--require-upload`。
- **#16（迁移“跳过非空表”细节）**：
  - `DbMigrate.vue:528-531` 仍保留旧静态提示「已有目标表必须为空」，与上方下拉选项矛盾；`cmd/ferry/db.go:422, 445` 的审计与任务完成日志均漏写了 `len(r.Skipped)`。
- **#26（本机审计取消与索引细节）**：
  - `internal/engine/audit.go:285-293`：`jsonlines.Reverse` 取消时返回 `nil`，可能仍发出一帧不完整 `audit-preview`；`LocalAuditLog`（`audit.go:407`）仍传 `canceled = nil`；`readRequests.ts:79-103` 收到 `audit-preview` 时建议 `touch()` 重置 60s 读超时。
- **#27（大目录枚举进度细节）**：
  - `internal/ui/console.go:126-129`：`Console.Progress` 遇 `total <= 0` 直接 `return`，而扫描进度以 `(label, 0, 0)` 上报，导致非 JSON 终端 CLI 完全看不到「扫描中，已发现 N 项」；`DownloadTreeWithOverwrite` 扫描结束可补发「扫描完成，共 N 项」与上传对齐。

### 此前 P0（#01）的极细微边角
- `internal/agent/job_rollback.go:114-118`：`restoreEnabled` 清理现存 `enabled-runtime` 链接时需传 `disable --runtime`。

---

## 5. 已确认完全完善、无需返工项（6 项）

- **#01 (P0)** 定时任务自动/手动回滚定时器恢复（除上述 1 行 `disable --runtime` 边角与并入 `#02` 的 `rollout.go`）
- **#04 (P0)** 备份与监控配置/状态防损坏拦截与防覆写（`monitor off` 残留清理并入 `#05`）
- **#10 (P0)** CSV 文件/预览/列映射乱序防护与后端 `PreviewID` 校验
- **#14 (P1)** 本机 SQL 备份并发唯一命名、防覆盖提交与仅清理自身临时文件
- **#23 (P1)** SFTP `sshIn` 单一写/关所有权消除竞态
- **#25 (P2)** 任务摘要轻索引缓存 `summaries/<id>.json` 与损坏显式暴露

---

## 6. 返工后验收门禁清单

返工完成后，请确保以下检查全部通过，并重点覆盖新增的回归用例：

```powershell
# 1. Go 格式、静态检查与全量单测
gofmt -l internal cmd scripts
go vet ./...
go test -count=1 ./...

# 2. Go 竞态检测（扩展覆盖主要并发包）
go test -race -ldflags='-linkmode=external' -count=1 ./internal/agent ./internal/engine ./internal/remote ./internal/dbx ./internal/taskhist ./internal/auditpage

# 3. 桌面端类型检查与全量单测
Set-Location desktop
npx --no-install vue-tsc --noEmit
npx --no-install vitest run
```
