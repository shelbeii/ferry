# 14. 服务端轻量历史曲线、告警可靠重试/静默、全分区监控与通知渠道扩展

## 现状

- **无历史时序曲线**：`ferry-monitor.timer` 每隔几分钟在服务器上运行 `monitor-run`（`internal/agent/monitor.go`），但不留存采样历史；桌面端 `desktop/src/components/ResourceTrend.vue` 只能绘制“本次打开会话”的瞬时采样。
- **告警失败静默丢失**：`internal/agent/monitor.go` 在 `monitorRun` 中发送通知失败后只打印错误，依然将 `st.Problems = current` 落盘；因告警仅在状态跳变时发送，临时网络抖动会导致告警永久丢失。
- **告警维度与运维控制缺口**：
  - 磁盘检查仅扫 `/` 与项目 `root`，漏掉独立挂载的 `/var/lib/docker`、`/var/lib/mysql`、`/data` 等分区，且未告警 inode 耗尽；
  - 无告警历史事件记录，无维护窗口静默（silence）；
  - `internal/notify/notify.go` 仅支持企微、钉钉、飞书和无签名的通用 webhook，缺少 Slack、邮件（SMTP）、Telegram，且通用 webhook 未利用签名密钥。

## 目标与不做

**目标**：
1. **服务端轻量时序指标（无外部依赖）**：每次 `monitor-run` 将 1 行紧凑 JSON 写入 `<ferryDir>/monitor/metrics.jsonl`（约 180 字节/条，保留最近 7 天或 2,500 条自动裁剪，整文件 <500 KB），记录 `ts`、`cpuPct`、`memPct`、`load1`/`load5`/`load15`、`diskMaxPct`、`netRxBps`/`netTxBps`、`problemCount`；同步在 `<ferryDir>/monitor/events.jsonl` 记录告警触发与恢复历史（最多保留 500 条）。
2. **可靠告警投递与维护静默**：
   - `notify.Send` 增加短重试（最多 2 次指数退避，仅对网络错误/429/5xx）；
   - `monitorState` 记录 `PendingAlerts` / `PendingRecoveries`（或仅在至少一个渠道投递成功后才确认已通知），发送失败时下轮检查自动补发，绝不静默丢告警；
   - 支持维护静默：`ferry monitor <target> silence <duration> [--reason ...]` / `unsilence`，静默期内仍采集指标与更新状态，但不发群告警（状态页清晰显示剩余静默时长）。
3. **监控盲区补全**：
   - 磁盘监控默认扫描全部真实挂载点（复用 `serverinfo` 的去重/过滤逻辑，跳过 tmpfs/squashfs/overlay 等虚拟文件系统），同时检查容量使用率与 **inode 使用率**（默认 >= 90%）；
   - 采集网卡累计字节（`/proc/net/dev`，排除 `lo`）计算区间平均网络吞吐写入 `metrics.jsonl`。
4. **通知渠道扩展**：
   - `internal/notify` 新增 `slack`（Incoming Webhook）、`telegram`（Bot API）、`email`（标准库 `net/smtp` + STARTTLS/TLS）；
   - `webhook` 支持 `X-Ferry-Timestamp` + `X-Ferry-Signature: sha256=<hmac>`（当配置了签名密钥时）。
5. **桌面端 & MCP / AI 接入**：
   - 新增 agent 命令 `monitor-metrics`（支持 `range=24h|7d`）和 `monitor-events`；
   - `ServerInfoPanel.vue` / `ResourceTrend.vue` 增加「实时 / 24 小时 / 7 天」切换，绘制 CPU、内存、负载、磁盘与网络趋势；
   - `MonitorDialog.vue` 新增「维护静默」开关与「最近告警历史」列表；`NotifyChannels.vue` 支持新渠道配置；
   - MCP `monitor_status` 透出静默状态、最近告警事件与可选指标摘要。

**不做**：
- 不引入 Prometheus/InfluxDB/SQLite 时序库（保持 agent 零外部依赖、单文件轻量）；
- 不做多级值班排班（PagerDuty 复杂升级策略）。

## 各层改动

- **`internal/proto`**：
  - 新增 `MetricSample`、`MonitorEvent`、`MonitorMetricsResult`；
  - `MonitorSpec` 新增 `SilenceUntil`、`SilenceReason`、`AllMounts *bool`、`InodePct int`；`MonitorStatus` 新增 `SilencedUntil`、`SilenceReason`、`RecentEvents []MonitorEvent`。
- **`internal/agent`**：
  - `monitor.go` / `monitorhealth.go` / `monitormetrics.go`：实现指标采集与环形持久化、事件日志、告警投递失败保留重试、静默判断、全挂载点容量与 inode 告警；
  - `agent.go`：注册 `monitor-metrics` 分发（含只读常驻 `serve.go` 支持）。
- **`internal/notify` & `internal/settings`**：
  - `settings.NotifyKinds` 增加 `slack`、`telegram`、`email`；
  - `notify.go`：实现 Slack / Telegram / SMTP Email 发送器、webhook HMAC-SHA256 签名头、瞬时错误重试。
- **`internal/engine` & `cmd/ferry`**：
  - `monitor.go` + `cmd/ferry/monitor.go`：新增 `ferry monitor <t> metrics [--range 24h|7d]`、`ferry monitor <t> silence <dur> [--reason ...]`、`ferry monitor <t> unsilence`。
- **`desktop/src` & `internal/mcpserver`**：
  - 升级 `ResourceTrend.vue`、`ServerInfoPanel.vue`、`MonitorDialog.vue`、`NotifyChannels.vue`；
  - MCP `monitor_status` 返回静默与事件信息。

## 测试与验收

- Go 单元测试：
  - `internal/agent`：指标环形裁剪、网络字节差值计算、告警发送失败下轮重试成功、静默期抑制通知但保留状态、全挂载点与 inode 超阈值告警；
  - `internal/notify`：Slack/Telegram/Email（mock SMTP/HTTP）格式化与发送、webhook HMAC 验签、5xx 重试；
  - `internal/engine` / `cmd/ferry`：silence/metrics CLI 解析与 JSON 输出。
- 前端 Vitest：`resourceTrend.ts` 历史曲线分段渲染、`MonitorDialog` 静默展示、`NotifyChannels` 新渠道表单校验。
- 验收：`go test ./...` 与前端测试全绿。
