# 17. 多机批量运维 CLI、全局总览仪表盘、Ctrl+K 面板、SSH 隧道管理与终端/文件增强

## 现状

- **CLI 多目标不对称**：除 `deploy` 外，`status`、`preflight`、`start`/`stop`/`restart`、`rollback` 仅支持单目标参数（`cmd/ferry/main.go`）。
- **多项目/多服务器全局视图缺失**：桌面端需要逐个点开左侧项目和服务器才能查看状态，缺少跨项目/跨服务器的全局健康总览与全局快捷键命令面板（`Ctrl+K`）。
- **SSH 隧道隐藏在“打开网页”背后**：`internal/engine/forward.go` 已支持本地转发与容器转发，但缺少自定义本地端口（`--local-port`）、反向转发（`-R`）、动态 SOCKS5（`-D`）以及桌面端独立隧道管理面板。
- **终端与文件管理器高频缺口**：
  - `TerminalView.vue` 无终端内搜索（`@xterm/addon-search`）、无点击 URL（`@xterm/addon-web-links`）、字号/回滚行数写死，无常用命令片段库与多终端广播输入；
  - `FilePanel.vue` 无远端递归文件名/内容搜索（`find`/`grep`）；`FilePreviewDialog.vue` 的“对比改动”仅为两个无高亮的 `<pre>` 并排，且不支持图片预览，代码高亮仅覆盖 6 种类型。

## 目标与不做

**目标**：
1. **CLI 多目标批量支持**：`status`、`preflight`、`start`、`stop`、`restart`、`rollback` 支持逗号分隔多目标（如 `ferry status a,b,c`、`ferry restart a,b api`），并发执行并按目标聚合表格/JSON 输出。
2. **SSH 隧道增强与管理 UI**：
   - `ferry forward` 新增 `--local-port <port>`（指定本机端口，默认仍自动分配）、`reverse <target> <remotePort> <localAddr>`（`-R` 反向转发，便于把本机开发服务暴露给服务器联调）、`socks <target> [--local-port 1080]`（`-D` 本机 SOCKS5 代理经 SSH 访问服务器内网）；
   - 桌面端新增独立「SSH 隧道」管理抽屉/面板（查看活跃隧道、新建本地/反向/SOCKS 隧道、一键复制地址、关闭隧道）。
3. **全局多机总览 + `Ctrl+K` 命令面板**：
   - 桌面端新增「总览」入口：汇总全部项目、目标服务器、独立连接的在线状态、应用运行数、活跃告警与最近任务，一键直达；
   - 新增 `Ctrl+K` / `Cmd+K` 全局命令面板：模糊搜索并秒跳任意项目、服务器、独立连接、数据库、终端、隧道及常用动作。
4. **终端增强**：
   - 集成终端内搜索栏（`Ctrl+Shift+F` / 按钮，支持正则与大小写）、可点击链接、字号调整、**本地命令片段库**（增删改 + 一键发送到当前终端）与「同步广播输入到多个打开的终端」开关。
5. **文件管理器增强**：
   - `FilePanel.vue` 新增远端目录搜索（按文件名或内容 `grep`，支持限深与超时保护，点击结果直达文件）；
   - `FilePreviewDialog.vue` 改用基于 `diffHunks` 的真实行级增删高亮 Diff，补充常用语言高亮（Go/JS/TS/Python/Java/HTML/CSS/XML/Nginx/Markdown）及常见图片（PNG/JPEG/GIF/WebP/SVG）安全预览。

**不做**：
- 不做重型自定义拖拽仪表盘编排器；
- 不做完整 IDE 级多光标代码编辑器（保持轻量可靠的运维编辑体验）。

## 各层改动

- **`cmd/ferry` & `internal/engine`**：
  - `main.go`：`status`/`preflight`/`start`/`stop`/`restart`/`rollback` 支持逗号多目标分发与并发聚合；
  - `forward.go` & `cmd/ferry/forward.go`：支持 `LocalPort`、反向转发 `OpenReverseForward`、动态 SOCKS5 `OpenSocksForward`（复用纯 Go SOCKS5 服务端）；
  - `files.go` & `internal/remote/files.go`：新增 `SearchFiles(target, dir, query, mode)`（安全参数化调用 `find` / `grep -rn`，限制最大结果数与超时，复用现有 sudo 权限模式）。
- **`desktop/src`**：
  - 新增 `components/OverviewView.vue`（全局总览）、`components/CommandPalette.vue`（`Ctrl+K` 命令面板）、`components/TunnelDrawer.vue`（SSH 隧道管理）、`components/TerminalSnippets.vue`；
  - 升级 `TerminalView.vue` / `TerminalHost.vue`（搜索、字号、片段发送、多端广播）；
  - 升级 `FilePanel.vue` / `FilePreviewDialog.vue` / `fileHighlight.ts`（远端搜索、真实行级 Diff 高亮、扩展语法高亮、图片预览）。

## 测试与验收

- Go 单元测试：
  - `cmd/ferry`：多目标 `status`/`preflight`/`control` 参数解析与聚合输出；
  - `internal/engine`：`LocalPort`、反向转发 `-R`、动态 SOCKS5 `-D`（本地回环真实流量往返测试）、`SearchFiles` 结果解析与路径/参数注入防护。
- 前端 Vitest：`CommandPalette` 模糊匹配、`diffHunks` 预览对比、`fileHighlight` 新语言识别、`TerminalSnippets` 增删、广播输入逻辑。
- 验收：`go test ./...`、`npm test`、`vue-tsc` 全绿。
