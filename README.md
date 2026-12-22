# Ferry

[English](README.en.md)

Ferry 通过 SSH 将后端应用、前端静态站点和容器服务部署到 Linux，用 systemd 运行和管理，并内置桌面端运维工作台。

[下载桌面版或 CLI](https://github.com/shelbeii/ferry/releases/latest) · [5 分钟上手](docs/quickstart.md) · [配置参考](docs/config.md) · [常见问题](docs/faq.md)

![Ferry 桌面端工作台：展示 shop 项目的运行状态与多标签管理](docs/images/hero-workbench.png)

## 能做什么

- **多形态构建与安全发布**：在桌面版选择应用，或运行 `ferry deploy prod`。支持 Spring Boot JAR、Go 等 Linux 原生程序、前端静态站点、Python、Node.js 服务端、.NET、Docker 单容器（`type: docker`）、Docker Compose（`type: compose`）及定时任务（`job`）。自动完成预检、构建、产物校验、增量上传（fat jar 依赖复用、Docker 镜像分层增量传输、多连接切片）、健康检查与失败自动回滚；支持多台分批与灰度观察、摘流钩子（`rollout.drain`）、双槽位不停机切换、团队共享加密应用密钥与自动 HTTPS 证书。
- **一体化服务器运维工作台**：支持多项目与独立 SSH 连接（含跳板机 `ProxyJump`、SOCKS5/HTTP 代理、`~/.ssh/config` 导入与交互式 MFA）；提供全局总览、`Ctrl+K` 命令面板、SSH 终端（多标签 / 命令片段 / 广播输入）、提权文件管理器、SSH 隧道（`-L` / `-R` / `-D`）、内置浏览器、网络测速与服务器时钟同步；内置软件与运行环境管理（JDK / Node.js / Python / .NET）、端口与防火墙管理、服务器告警与 24h / 7d 监控曲线、多引擎加密异地数据备份（MySQL / PostgreSQL / Redis / MongoDB / SQLite / 目录，支持 `age` 公钥防勒索加密与 S3 兼容存储）及团队审计记录。
- **多引擎数据库客户端与 AI / MCP**：内置数据库客户端，支持直连或经 SSH 隧道管理 MySQL / MariaDB、PostgreSQL、Redis / Valkey、MongoDB、本机与远端 SQLite、SQL Server、ClickHouse、达梦 DM8、人大金仓、OceanBase 与 TiDB，提供 SQL 补全、EXPLAIN 执行计划分析与服务器端迁移；内置 AI 助手并原生提供 MCP 服务（可接入 Claude Code、Cursor、VS Code、Codex，支持 MCP Apps 卡片确认），默认逐项审批。非生产目标可选自动确认单个受管应用的启停或重启，每条消息最多一次；生产目标、高危 SQL/Redis 与 MCP 数据库写入始终逐次审批（非生产且非高危的内置助手数据库写入可在确认卡片内按需选择 5 分钟同目标相同语句不再询问）。外部编辑器可按设置承接部分审批，详见 [AI 与 MCP 权限](docs/guides/ai-mcp.md)。

## 界面预览

### 全局工作台总览与 SSH 隧道

![Ferry 全局工作台总览：汇总项目、独立连接、活跃隧道与最近任务](docs/images/overview-light.png)

### 多引擎数据库客户端

![Ferry 内置数据库客户端：支持多引擎连接与表数据浏览](docs/images/db-client.png)

### AI 助手排查与诊断

![Ferry AI 助手：结合日志与只读数据库查询定位线上问题](docs/images/ai-assistant.png)

## 安装

| 平台 | 下载后怎么用 |
| --- | --- |
| Windows | 运行 `Ferry_<版本>_x64-setup.exe`。需要在终端用 `ferry` 时，安装时勾选加入 PATH。 |
| macOS | 下载匹配 Apple 芯片或 Intel 的 `.dmg`，将 Ferry 拖入「应用程序」。 |
| Linux | 下载匹配架构的 `ferry-linux-amd64` 或 `ferry-linux-arm64`，赋予执行权限后放入 PATH。 |

安装包和 CLI 在 [GitHub Releases](https://github.com/shelbeii/ferry/releases) 下载（校验文件带 Ed25519 签名）。从源码构建见[开发与测试](docs/development.md)。

如果 macOS 提示无法验证开发者，确认安装包来自 Ferry 的 Releases 后，参照 [Apple 的打开应用说明](https://support.apple.com/zh-cn/102445)。

## 文档

| 要做什么 | 文档 |
| --- | --- |
| 第一次部署 Spring Boot | [5 分钟上手](docs/quickstart.md) |
| 按报错排查 | [常见问题](docs/faq.md) |
| 写 `ferry.yaml`、查询命令 | [配置参考](docs/config.md) · [命令参考](docs/cli.md) · [示例项目](examples/shop/) |
| 构建、发布、运行情况、日志与回滚 | [部署与回滚](docs/guides/deploy.md) · [查看应用运行情况](docs/app-info.md) · [在 CI 部署](docs/ci.md) |
| 管理服务器、数据库、告警与备份 | [服务器运维](docs/guides/servers.md) · [软件配置](docs/software-config.md) · [告警与备份](docs/guides/monitor-backup.md) |
| 团队协作、应用密钥与安全 | [团队协作](docs/guides/team.md) · [安全与本机数据](docs/guides/security.md) |
| 使用 AI 助手或接入编程软件 | [AI 助手与 MCP](docs/guides/ai-mcp.md) |
| 架构、开发调试和发布 | [架构设计](docs/design.md) · [开发与测试](docs/development.md) · [桌面版](desktop/README.md) · [发布说明](docs/releases/README.md) |

[MIT License](LICENSE)
