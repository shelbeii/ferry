# 12. AI 助手与 MCP 能力统一、局部文件编辑与日志/配置工作流增强

## 现状

- **独立连接工具割裂**：`internal/engine/ai.go` 中 `if t.Plain { return tools }` 直接截断了独立连接（`connections.yaml`）上的 `server_info`、`server_ports`、`server_software`、`software_*`、`files_*`、`port_control`、`firewall_enable`、`ssh_sessions`、`ssh_disconnect`、`server_check`、`port_check`；MCP 侧（`internal/mcpserver/server.go`）同样在独立连接上阻断 `server_software`、`server_ports`、`software_logs` 等工具。
- **文件编辑仅有全量覆写**：`write_file` 上限 32 KiB 且要求模型输出完整文件，修改大型 `nginx.conf` / `my.cnf` / `application.yml` 成本高且容易误改上下文；缺少结构化的软件配置查询与编辑工具（`software_config_get` / `software_config_edit`）。
- **AI 与日志/数据库割裂**：
  - `desktop/src/components/LogsDialog.vue` 无 Compose `--service` 筛选器，也无「让 AI 看看这段日志」入口；内置 AI 的 `app_logs` 工具缺少 `service` 与 `caseSensitive` 参数；
  - `internal/engine/dbai.go` 的 `AIDBOnTarget` 仅展示本地 SQLite 或经当前服务器 SSH 转发的连接，直连云数据库对内置 AI 不可见。
- **桌面端大配置校验静默失效**：`desktop/src/components/ConfigEditor.vue` 超过 30,000 字符因 Windows 环境变量长度限制直接跳过实时校验。

## 目标与不做

**目标**：
1. 独立连接（`t.Plain == true`）在内置 AI 与 MCP 中开放全部不依赖项目 `ferry.yaml` 的服务器运维工具（只读直接可用，改动走既有审批/确认机制，保持无 agent 时不自动安装 agent 的红线）。
2. 新增 `patch_file` 工具（AI 助手 + MCP）：支持精确片段替换（`old_text` → `new_text`，支持 `replace_all` 或唯一性校验）或行范围替换，解除 32 KiB 整文件重写限制（支持读取最大 2 MiB 文本文件做局部补丁），保留版本乐观锁校验、`.ferry-bak-*` 自动备份与 unified diff 审批预览。
3. 新增 `software_config_get`（只读）与 `software_config_edit`（改动需审批）工具，打通 `internal/engine/softwareconfig.go`。
4. 内置 AI `app_logs` 与桌面端 `LogsDialog.vue` 补齐 Compose `--service` 筛选、前端关键字/级别快速过滤、日志导出与「让 AI 分析日志」一键带入上下文；`AiDrawer.vue` 支持用户自定义可复用运维 Runbook 模板，并支持勾选挂载已授权 AI 查询的直连数据库。
5. 修复 `ConfigEditor.vue` 大于 30 KB 时校验静默失效（CLI `validate --from-stdin` + `ferry serve` stdin 传参或临时文件校验）。

**不做**：
- 不自动在独立连接上静默安装 `ferry-agent`（遵循既有只读不自动装 agent 原则，需要 agent 的工具明确返回引导提示）；
- 不绕过 `production: true`、`aiChanges: false`、`shareData` 或逐项确认红线。

## 各层改动

- **`internal/engine`**：
  - `ai.go`：拆分项目级工具（`app_*`/`deploy`/`rollback`/`config_*`/`backup_*`/`monitor_*`/`keep_scan`）与服务器级工具（`server_info`/`server_ports`/`server_software`/`software_*`/`files_*`/`ssh_sessions`/`port_*`/`firewall_*`），`t.Plain` 时开放服务器级工具；`app_logs` 补 `service`、`caseSensitive`；
  - `ai_files.go`：实现 `PatchFilePreview` / `PatchFileExec`（基于精确文本匹配/行范围，生成 unified diff，复用现有版本校验、备份与权限保留）；
  - `ai_software.go`：封装 `software_config_get` / `software_config_edit`；
  - `dbai.go`：新增 `AIDBConnections(target string, includeDirect bool)`，允许内置 AI 按需访问已勾选 `aiRead` 的直连数据库。
- **`internal/mcpserver`**：
  - `files.go`：注册 `patch_file`（改动需审批）；
  - `software.go` / `aitools.go` / `groups.go`：注册 `software_config_get`、`software_config_edit`，放宽独立连接对服务器级工具的 `withEngineAny` 支持；
  - 同步更新 `confirm.go`、`McpApprovals.vue` 的 `AI_ACTIONS` 与 `docs/guides/ai-mcp.md`。
- **`cmd/ferry`**：`validate` 新增 `--from-stdin`（兼容 `ferry serve` `input` 传递大配置内容，规避 Windows 32KB 环境变量上限）；`aiexec.go` 注册 `patch_file`、`software_config_edit`。
- **`desktop/src`**：
  - `LogsDialog.vue`：新增 Compose 服务下拉选择（`--service`）、日志级别/文本前端过滤、下载日志、一键「让 AI 看看」；
  - `AiDrawer.vue`：支持自定义 Runbook 快捷指令（本地持久化到 `localStorage`/设置）与“包含直连数据库”开关；
  - `ConfigEditor.vue`：大于 24 KB 改走 `--from-stdin` / `input` 实时校验；
  - `McpApprovals.vue`：支持 `patch_file` 与 `software_config_edit` 审批卡片展示 diff。

## 测试与验收

- Go 单元测试：
  - `internal/engine`：`t.Plain` 工具集断言、`PatchFile` 唯一匹配/多处匹配拦截/版本冲突拦截/超限保护、`software_config_get/edit`、`AIDBConnections` 直连开关；
  - `internal/mcpserver`：`patch_file` / `software_config_*` 注册、分组过滤、审批预览与独立连接调用测试；
  - `cmd/ferry`：`validate --from-stdin` 超过 40 KB 正常校验。
- 前端 Vitest：`LogsDialog` 过滤与 AI 上下文拼装、Runbook 存储、`ConfigEditor` 大文件校验路径、`McpApprovals` 新动作展示。
- 验收：`go test ./...`、`npm test`、`vue-tsc` 全绿。
