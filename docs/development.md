# 开发与测试

相对链接、标题锚点和图片路径通过 `python3 scripts/checklinks` 检查。Windows 使用 `python scripts/checklinks`。文档链接检查也在 GitHub Actions 中运行。

```bash
go vet ./... && go test -count=1 ./...
gofmt -l internal cmd scripts                                                 # 应该没有输出
FERRY_TEST_JAR=/path/to/app.jar go test ./internal/zipx ./internal/artifact   # 用真实 fat jar 测拼装与检查
bash test/e2e/run-all.sh                                                      # 发版级全量端到端（按序跑完 10 大套件；Windows 用 Git Bash）
bash test/e2e/run-all.sh --fast                                               # PR 快速门禁子集（框架自检 + 自更新 + 自定义软件 + sudo）
bash test/e2e/run-all.sh --suite docker-apps --suite network-fleet            # 按名称单独或组合运行指定 E2E 套件
```

- agent 通过 `agent.System` 接口隔离了 systemd、符号链接、用户、锁等系统操作，单元测试用假实现，在任何平台上都能跑。
- 全量端到端测试（`test/e2e/run-all.sh`）将全部发版级套件收敛为统一门禁（任一断言失败即返回非零退出码，绝不吞错），并且全程隔离 `FERRY_HOME`、容器前缀与网络，不会改动开发机自身的数据目录、`%APPDATA%` 或注册表；设置 `KEEP=1` 可保留容器便于排查，各套件详细日志位于 `test/e2e/out/` 下：
  - `selfcheck`（`test/e2e/selfcheck.sh`）：断言框架防吞退出码与不停机采样器自检。
  - `core`（`test/e2e/run.sh`）：双节点 systemd + sshd + sudo 核心部署、增量上传、双槽位与带并发慢请求排空的不停机切换、崩溃自动回滚、接管与回到接管前、静态站点与 nginx、内置软件、应用密钥、Pebble ACME HTTPS 真根证书校验与指纹轮换、防火墙、AI 助手与 MCP 客户端审批。
  - `runtimes`（`E2E_RUNTIME_ONLY=1 test/e2e/run.sh`）：服务器 JDK、Node.js、CPython、.NET / ASP.NET Core 以及真实 Temurin HotSpot JVM 字节码 JAR `zipx` 增量拼装与回滚。
  - `software-custom`（`test/e2e/software-custom.sh`）：深度归档探测、Windows CRLF ZIP、保留失败现场复用缓存重装、端口错配快速诊断（65 秒上界）、在线修改服务配置与 `tar.zst` 原地升级。
  - `docker-apps`（`test/e2e/docker_apps.sh`）：`type: docker` 与 `type: compose` 镜像分层增量直传、0 字节 FastPath、端口占用检测（`portcheck`）、前置 nginx 不停机双槽位切换、定时任务与密钥轮换。
  - `network-fleet`（`test/e2e/network_fleet.sh`）：`detect` → `create` → 真本地构建与变量展开、多机 `hooks.once` / `hooks.secrets` / `rollout.drain` / 回滚钩子、`ssh-config` 安全解析、`ProxyJump` 穿透 `--internal` 纯内网部署，以及常驻 `serve` 下的 `-L`/`--vhost`、`-R`、`-D` SOCKS5 隧道。
  - `backup-db-ops`（`test/e2e/backup_db_ops.sh`）：MinIO S3 + `age` 公钥防勒索加密异地备份与 `appendOnly` 全毁恢复、经 SSH 隧道连接内网数据库的日常管理（建表/改表/增删改查/筛选/EXPLAIN/远程 SQLite 刷新/服务器审计），以及桌面端 `mcp-approvals` 在线审批驳回/批准与 `patch_file` 局部修改。
  - `database-migration` / `database-native`（`test/e2e/database-migration.sh`、`test/e2e/database-native-migration.sh`）：PostgreSQL / MySQL / MariaDB 逻辑迁移（含 `skip` 跳过非空表及半表的哨兵校验）、服务器端原生直传与物理克隆。
  - `update`（`test/e2e/update_e2e.sh`）：正式构建测试公钥隔离、Ed25519 签名校验、缺签名/篡改校验和/篡改二进制/旧版签名重放降级拦截，以及 Linux 容器内原子替换升级。
- Windows 安装包与热升级检查脚本：`powershell -NoProfile -ExecutionPolicy Bypass -File scripts/test-installer-windows.ps1 -CheckOnly`（本机默认保护注册表，仅做静态配置、PE 头、双架构内嵌 agent 与 `ferry serve` 握手校验；在 GitHub Actions `CI=true` 环境下自动执行静默安装、外部占用 `ferry.exe` 自动改名 `.old-*` 热升级与 `data/` 用户数据保留验证）。
- 开发时运行 ferry 建议把 `FERRY_HOME` 设到临时目录，免得动到已安装的 Ferry 的数据。

桌面版（需要 Go 1.26、Node 20+、Rust）：

```bash
cd desktop
npm install
npx vue-tsc --noEmit -p .     # 类型检查
npm run tauri dev             # 开发
npm run tauri build           # Windows 安装包：src-tauri/target/release/bundle/nsis/
```

发布前先提交需要发布的代码。在 Windows 上运行 `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/release.ps1 -DryRun` 预览版本号，再双击 `scripts/release.cmd`。全量 E2E 的提示中输入 `y` 或直接回车会运行，输入 `n` 会跳过。选好后输入 `y` 确认发布。

版本已经发布且 main 上有新提交时，脚本会按本地打包的规则递增版本号，同步 npm、Tauri 和 Cargo 的版本记录，生成版本提交并一起推送 main 和标签。已手动升到新版本时，脚本使用该版本。同一提交已有远程发布标签时，可以到 Actions 重跑失败的工作流。仅本地打好标签而推送失败时，可重新运行发布脚本，沿用标签记录的 E2E 选择。

自动发布用 `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/release.ps1 -Yes -NoOpen`，追加 `-SkipE2E` 可跳过全量 E2E。直接推送普通版本标签默认会运行全量 E2E。

GitHub Actions 的发布工作流（`.github/workflows/release.yml`）会并行执行 Linux 双架构构建、Windows NSIS 安装包构建与占用热升级冒烟、macOS 双芯片 `.dmg` 构建，以及本次选择启用的全量 E2E（含原生 `linux/arm64` 容器部署与回滚冒烟）。本次运行的门禁全部通过后，才使用 `-version` 绑定版本签名并创建 Release。脚本集成检查可运行 `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/test-release.ps1`，测试中的推送都指向临时本地仓库。仅构建 macOS 安装包或手动运行全量 E2E 时，可在 Actions 对应工作流中选择 Run workflow。桌面调试见 [desktop/README.md](../desktop/README.md)。

版本号写在 `desktop/package.json`、`desktop/src-tauri/tauri.conf.json`、`desktop/src-tauri/Cargo.toml`（以及 `desktop/package-lock.json`）里，四处要一起改。用打包脚本可以一步完成改版本号和打包：

```bash
powershell -File scripts\package.ps1 -Bump          # 先检查（go vet、gofmt、go test、界面类型检查），版本号末位加 1，再打 Windows 安装包
```

检查有一项没过就停下，版本号也不改；`-SkipCheck` 跳过检查。还可以用 `-Version x.y.z` 指定版本号，不加参数就用现在的版本号打包；`-Open` 打好后在资源管理器里选中安装包。脚本只改文件、不提交。

## 源码结构

| 路径 | 内容 |
| --- | --- |
| `cmd/ferry` | 命令行、常驻模式 `serve`、MCP 入口 |
| `cmd/ferry-agent` | 服务器端 agent |
| `internal/config` | `ferry.yaml` 的结构、变量、校验、保留注释的改写（按路径改：patch.go）、配置项的说明（schema.json，由桌面版的 schema.ts 导出） |
| `internal/engine` | 部署编排、systemd 单元与 nginx 配置生成、和 agent 通信、AI 助手的工具 |
| `internal/agent` | 服务器端逻辑：版本、切换、systemd、就绪判断、回滚、接管、缓存、锁、日志、软件 |
| `internal/agentbin` | 内嵌的 agent 程序 |
| `internal/proto` | 引擎 ↔ agent 协议 |
| `internal/remote` | SSH、主机公钥、SFTP |
| `internal/build` | 构建命令、构建锁、构建日志 |
| `internal/artifact` | 产物检查、静态目录打包 |
| `internal/zipx` | fat jar 增量拆分与拼装 |
| `internal/jdk` / `internal/nginxrt` | Ferry 提供的 JDK、nginx（本机库、下载、导入） |
| `internal/swtpl` / `internal/swpkg` | 软件模板、本机的安装包库 |
| `internal/ai` | AI 助手：模型接口、只读命令判断、改动确认、遮住密码密钥 |
| `internal/mcpserver` | MCP 服务：查看的工具、配置项的说明，改配置、部署、启停、回滚、改防火墙、断开 SSH 连接、现在备份（经桌面版确认） |
| `internal/approve` | 编程软件请求改动时，交给打开着的桌面版由用户确认 |
| `internal/scaffold` | 新建项目向导：识别应用、生成配置 |
| `internal/settings` / `internal/appdir` | 设置、数据目录的位置与迁移 |
| `internal/secret` | 系统凭据库 |
| `internal/gitinfo` | 部署记录里的提交信息 |
| `internal/flock` | 本机文件锁 |
| `internal/ui` | 终端与 JSON 输出 |
| `desktop/` | 桌面版（Tauri 2 + Vue 3 + Element Plus） |
| `test/e2e` | 端到端测试（systemd 容器） |
| `examples/shop` | 商城项目的配置示例 |
| `docs/` | 设计与配置说明 |
