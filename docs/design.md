# 设计

## 目标

把「配置一次、一条命令部署」做成通用工具：后端（JAR、原生程序、Python、Node 服务端、.NET）、前端静态站点、Docker 单容器 / Compose 栈与定时任务，部署到 Linux（systemd），并提供一体化的桌面端运维工作台、数据库客户端、AI 助手与 MCP 服务。
来源是商城项目 `cmd/linux-server` 那套 PowerShell + bash 脚本里已经验证过的做法（产物检查、增量上传、逐个部署、崩溃检测、自动回滚、互斥），去掉项目相关的部分并补上通用化需要的东西。

## 架构

```text
本机 ferry（Go 单文件）                                   服务器
┌────────────────────────────────────┐   SSH / SFTP   ┌──────────────────────────────┐
│ config  读取校验 ferry.yaml         │ ─────────────▶ │ ferry-agent（静态 Go，root）  │
│ build   构建（构建锁、日志）          │  请求 JSON     │  preflight prepare deploy     │
│ artifact 产物检查、静态打包          │ ◀───────────── │  rollback control status      │
│ zipx    fat jar 增量拆分             │  事件 JSON 行   │  releases history monitor     │
│ engine  编排、生成 systemd 单元      │                │ systemd / journald / flock    │
│ remote  SSH、主机公钥、SFTP          │                └──────────────────────────────┘
│ ui      终端 / --json                │
└────────────────────────────────────┘
```

- **无需在服务器上预装**：agent 内嵌在 ferry 里（linux amd64/arm64），按 sha256 命名上传到 `/usr/local/lib/ferry`，每次连接先 `ferry-agent version` 核对，不一致才上传。引擎与 agent 总是同一版本，协议不用做兼容。
- **单元文件在本机生成**：变量、引号、默认值都在引擎里处理，agent 只是「内容变了就写、daemon-reload」。`ferry plan --units` 可以在部署前审阅。
- **服务器上的定时任务也是 agent**：服务器告警（`ferry-monitor.timer`）、数据备份（每项一个 `ferry-backup-*.timer`）、HTTPS 证书续期（`ferry-acme.timer`）由 systemd 定时运行 agent 的一份拷贝（`<ferryDir>/ferry-monitor` 等），这台电脑不用开着。
  它们要的设置（告警发到哪、备份什么）在打开时存到服务器上（只有 root 能读），之后部署时同步。
- **agent 是唯一碰系统的地方**：所有系统调用经 `agent.System` 接口（systemctl、journald、用户、chown、符号链接、锁、健康检查、时间），单元测试用假实现。

### 常驻连接（ferry serve）

命令行每次执行建立一条 SSH 连接、用完关闭。桌面版启动一个常驻的 `ferry serve`，所有操作都发给它，到服务器的连接在操作之间复用（像终端工具的会话）：

- 协议：stdin 每行一个请求 `{"id","op":"run","args":[…],"env":{…}}` 或 `{"id","op":"cancel"}`；stdout 每行 `{"id","out":行}`、`{"id","err":行}`，最后 `{"id","exit":码}`。
  请求并发执行，各自有自己的输出、环境变量（密码只在本次请求里）和取消；`args` 就是命令行参数，除 `logs` 外都按 `--json` 输出。
- 连接池（`engine.Pool`）：键是 用户、主机、端口、登录方式、私钥（路径 + 修改时间 + 大小）、固定的主机公钥、sudo。一条连接建好后核对一次 agent，之后的操作直接调用。
  同时请求同一台服务器只建一条；多路上传的额外连接是临时的，上传完就关。
- 存活：每 30 秒 keepalive；复用前若空闲超过 10 秒或上次操作因连接出错，先 ping，不通就重连（服务器重启、网络断开后的下一次操作自动恢复）。
- 空闲断开：设置 `connect.idleMinutes`（默认 15 分钟）。目标的配置变了（换了私钥、固定主机公钥等）就用新连接，旧连接关闭；保存凭据、核对主机公钥、生成密钥、换数据目录后全部连接作废，下次用到时重建。
- 取消只关闭这次请求的 SSH 通道（远程命令、上传）或结束本机的构建进程树，连接本身继续可用。
- `pool -c <配置>` 返回各目标的连接状态，`disconnect <目标> -c <配置>` 手动断开（只在 serve 里有）。
- 终端：`terminal <目标> -c <配置> --cols N --rows N`（只在 serve 里有）在连接池里那条连接上开一个通道，申请 `xterm-256color` 伪终端，以登录用户启动 shell（sudo 目标就是登录用户，需要 root 时自己 sudo）。
  键盘输入 `{"id","op":"input","data":…}`（或 `b64` 原样字节）放进队列、不阻塞读请求；窗口大小 `{"id","op":"resize","cols","rows"}`；输出 `{"id","tty":文字}` 攒 10 毫秒或 64 KB 一起发，末尾被切开的 UTF-8 字符留到下一批。
  桌面版（xterm.js）积压超过 512 KB 时发 `{"id","op":"flow","pause":true}`，serve 停止读这个通道，SSH 流控让服务器上的程序也停下，显示完再继续。关闭终端 = cancel：关闭通道，shell 收到 SIGHUP 退出。
- 文件：`files ls|mkdir|mv|rm|upload|download <目标> …` 用同一条连接上的 SFTP，以登录用户的身份操作。上传先写 `.part` 再改名（覆盖时保留原来的权限），下载也先写 `.part`；
  同名的先报 `files-exist`，界面问过后带 `--overwrite` 重试。进度按 `kind=progress`（当前文件、全部已传 / 全部字节）输出，取消即中止。
- 新建连接：桌面版「添加 → 新建连接」把服务器存进数据目录的 `connections.yaml`（`kind: connections`，只有 targets，`ferry connection list|save|remove|import-ssh` 读写，支持跳板机 `jump`、代理 `proxy` 与交互式 MFA）。
  这些目标默认只登录，不要求 root / sudo 即可使用终端、文件浏览、SSH 隧道、网络测速与只读状态查看；具备 root / sudo 权限时同样可以使用软件管理、运行环境、端口/防火墙、登录用户、服务器信息与 AI / MCP 工具。密码不写进文件：记住的在系统凭据库，否则只在桌面版这次运行的内存里。
- 桌面版退出时 stdin 关闭，serve 断开全部连接后退出；serve 意外退出时进行中的操作按失败结束，下一次操作自动重新启动它。

### 协议（internal/proto）

`ferry-agent <命令>`，stdin 为 `Request` JSON；stdout 每行一个 JSON：若干 `{"t":"ev",…}` 事件，最后一行 `{"t":"result","rc":…,"data":…}`。退出码与 `rc` 一致：
0 成功、1 有应用失败（已按要求回滚）、2 请求无效、3 上传校验失败（未改动任何应用）、4 被锁。

### 一次部署

1. 读配置、生成各应用的 AppSpec（单元文件），读 git 信息（`requireClean` 时有改动直接拒绝）。
2. 连接（主机公钥校验）→ 确保 agent → `preflight`（有问题直接停止，此时还没构建）。
3. 构建（同一条构建只执行一次，同名构建锁串行）→ 检查产物（修改时间不能早于构建开始）。
4. 确认 → `prepare`：服务器建上传目录，从各 Java 应用当前版本和最新未切换版本提取依赖到本次上传独占的 `cache/<id>/lib`，返回可复用的 sha256。
5. 拆分 fat jar（可复用的依赖不到 20% 时直接全量），SFTP 上传（并发写，进度显示）。
6. `deploy`：收下新依赖（校验文件名即 sha256）→ 拼装 → 核对所有文件的 sha256 与大小 → 任何一项不对返回 3，引擎改全量重试一次。
7. 按顺序逐个应用：放置版本目录（`.tmp-<id>` 里准备好再改名）→ 停止冲突的单元和本应用 → 切换（`running/` 里的放回 `versions/`，要运行的改名进 `running/`；没有服务的静态站点用 renameat2 原子交换）→ 写单元 → 启动 → 等待就绪。
8. 失败：输出诊断、标记版本失败、回滚（切回上一版本、还原单元文件、按部署前的状态拉起，接管场景下恢复旧单元或冲突单元），其余应用标记 SKIPPED。
9. 成功：取消冲突单元的开机自启、清理超出保留数的旧版本（当前和上一个可用版本始终保留）。无论成功、失败、校验失败或拿不到部署锁，均删除本次上传目录和依赖缓存；引擎在上传取消、上传失败、备份失败或跳过目标时调用 `discard` 清理。交给 agent 执行后，连接中断也由 agent 自己完成清理，避免提前删除仍在使用的文件。未交给 agent 且连接已断的上传残留，在下次 `prepare` 时按 12 小时回收；没有对应上传目录的孤立缓存和空闲时的旧全局缓存同时回收。
10. 汇总，本机与服务器各写一条历史。

### 就绪判断

每 2 秒看一次 `systemctl show` 的 ActiveState / SubState / MainPID（systemd 219 没有 `--value` 和 NRestarts）：
`failed`、`inactive`、`auto-restart` 或主进程号变化立即判崩溃；`active` 且健康检查（TCP / HTTP）通过并持续 `stable` 秒即就绪；超时判失败。

### 安全

- 主机公钥：未知主机默认拒绝（`ferry trust` 核对后记录，或 `hostKey` 固定，或显式 `--accept-new-host-key`）；公钥变化直接中止。
- 配置里从不保存明文密码：支持私钥 / ssh-agent、密码登录（`auth: password`）、独立 sudo 密码（`sudoAuth: password`）以及 `service.secrets` 应用密钥（本机系统凭据库或 `age` X25519 团队共享加密文件）；服务密码也可放服务器上的 `envFile`（由 systemd 以 root 读取）。
- agent 以 root 运行，所以：
  - agent 本身放在 root 所有的 `/usr/local/lib/ferry`，不放在部署目录里。
  - 部署根目录及其所有上级必须归 root 且其他用户不可写，否则 preflight 拒绝。服务用户能改名或替换的目录里，root 写文件可能被符号链接劫持。
  - 版本目录与程序归 root（组为运行用户，只读），服务进程不能改自己的程序；root 写的 release.json、.failed、unit.service 都在 root 目录里。
  - 只在 `data/` 与版本的 `logs/` 里替运行用户建目录，所有 chown 都用 `Lchown`，不跟随链接。
  - 服务不能以 root 运行；上传目录必须是 `prepare` 创建的那一个；静态包解压拒绝越界路径和链接。
- 非 root 登录：`sudo -n` 执行 agent；`prepare` 把上传目录交给 `SUDO_UID`，SFTP 以登录用户身份写入。

## 与原部署脚本的对应

| 原部署脚本 | ferry |
| --- | --- |
| `scripts/services.json` + `servers/*.psd1` | `ferry.yaml` 的 apps + targets |
| `build-guard.ps1`：构建互斥、Test-GzBootJar、ELF 检查 | `build` 构建锁、`artifact.Check` |
| `jar-delta.ps1` + `assemble_jar`（dd/cat） | `zipx.Split` / `zipx.Assemble` |
| `deploy-shop.sh`：校验 → 逐个部署 → 回滚 → ABORT | `agent.deploy` |
| `backup/<服务>/backup-<时间>/`（复制） | `versions/<id>/`（程序与这个版本的日志）+ `running/`（切换即回滚） |
| `wait_ready` / `diag_service` | `waitReady` / `diag` |
| `acquire_deploy_lock`（flock 命令） | `syscall.Flock` |
| `install_payload` 的属主修复 | 版本目录 root:运行用户组 只读，不再依赖 chown 时机 |
| `tune-sshd.sh` / `harden-sshd.sh` | 不在 ferry 范围内（服务器初始化） |

## 阶段

| 阶段 | 内容 | 状态 |
| --- | --- | --- |
| 0 | 引擎 + CLI：java / binary / static，增量上传，回滚，接管，preflight，多目标，日志，`--json` | 完成 |
| 1 | 桌面 GUI（Tauri 2 + 常驻 ferry sidecar，`desktop/`）：项目列表、状态面板、部署（多目标）、启停、版本与回滚、日志、历史、主机公钥核对、系统凭据库、表单 + YAML 双模式配置编辑、自动更新（Ed25519 验签）、连接复用 | 完成 |
| 2 | 部署钩子、部署通知、不停机发布、前后端自动 HTTPS、部署对比、服务器告警与历史曲线、多引擎加密异地备份、Python / Node 服务端 / .NET / Docker / Compose 应用、定时任务、多机灰度与摘流滚动（`rollout.drain`） | 完成 |
| 3 | 多人协作与工作台：服务器部署历史与审计、`deployers` 名单、`age` 团队应用密钥、跳板机与代理、全局总览 / 命令面板 / SSH 隧道 / 内置浏览器、多引擎数据库客户端、AI 助手与 MCP（含 MCP Apps 内嵌审批） | 完成；历史规划见 [docs/plans/README.md](plans/README.md) |

## 测试

- 单元测试：`go vet ./...`、`go test -count=1 ./...`、`npx vue-tsc --noEmit`、`npx vitest run`。agent 用假 System 隔离 systemd、符号链接、用户、锁与健康检查，跨平台可跑。
- 发版级全量端到端（`bash test/e2e/run-all.sh`）：10 大隔离套件覆盖 `selfcheck`、`core`（双节点 systemd + sshd + sudo、增量上传、双槽位与并发排空、崩溃回滚、接管、nginx、应用密钥、Pebble ACME HTTPS、防火墙、AI/MCP 审批）、`runtimes`（JDK / Node / Python / .NET 与真实 JVM JAR 增量拼装）、`software-custom`、`docker-apps`（Docker / Compose 镜像层增量传输与双槽切换）、`network-fleet`（`ProxyJump`、`-L`/`-R`/`-D` 隧道、`hooks.once`/`rollout.drain`）、`backup-db-ops`（MinIO S3 + `age` 防勒索加密备份、经 SSH 管理数据库、`patch_file`）、`database-migration` / `database-native` 与 `update`（Ed25519 签名与重放防护）。详见 [开发与测试](development.md)。
