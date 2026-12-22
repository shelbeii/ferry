# 命令参考

`ferry help` 显示全部用法。选项可以写在命令前后任意位置；应用可以写多个或用逗号分隔，不写就是目标上的全部应用（按 `order` 顺序）。

## 配置与项目

| 命令 | 说明 |
| --- | --- |
| `init` | 在当前目录生成 `ferry.yaml` 模板 |
| `validate [--from-env \| --from-stdin] [--target <目标>]` | 校验配置（未知字段、变量、路径、重名都会报错）；`--from-env` / `--from-stdin` 从环境变量或标准输入校验草稿（编辑器边写边校验用） |
| `config-schema [<路径>] [--query <关键字>]` | 查看配置项说明（类型、可选值、默认值与用途，与桌面表单和 AI 共用同一份 schema） |
| `config-get [<路径>] [--local]` | 查看当前配置原文与展开值（`--local` 看这台电脑的本机设置） |
| `config-edit [--local] [--dry-run]` | 按路径精确改写配置（修改由 `FERRY_CONFIG_EDIT` JSON 传入），只改目标行并保留注释，校验通过才写 |
| `plan <目标> [应用…] [--units]` | 不连接服务器，列出构建、产物、systemd 单元、健康检查 |
| `inspect` | 规范化后的配置（配合 `--json`） |
| `detect <目录> [--ai [--model <模型 ID>]]` / `create -c <路径> [--dry-run \| --check]` | 新建项目向导用：识别目录里的应用（`--ai` 结合大模型补充）；按 `FERRY_CREATE_VALUE` 里的 JSON 生成 ferry.yaml（先校验，不覆盖已有文件） |
| `probe prepare` / `probe <目标> -c <临时配置> [--create-user <用户>]` | 新建项目向导的「测试连接」：只登录、不改动服务器，检查权限、运行用户、端口、磁盘、java；可以创建运行用户 |
| `runtime use <应用> --java N` | 让应用改用 Ferry 提供的 JDK（改写 ferry.yaml，保留注释） |

## 连接与凭据

| 命令 | 说明 |
| --- | --- |
| `trust <目标> [--expect <指纹>]` | 取主机公钥，核对后记录；`--expect` 只在指纹一致时记录（桌面版用） |
| `hostkey <目标>` | 只取主机公钥指纹和记录状态 |
| `keygen <目标> [--key <私钥>] [--local \| --write]` | 配置免密登录，`--local` 把私钥记到这台电脑的本机设置，`--write` 把 `identityFile` 写回配置 |
| `local [check]` | 本机设置（只属于这台电脑的私钥、登录方式、变量的值）和这台电脑缺什么；`check` 只列缺的 |
| `local set <目标> --key <私钥> \| --password \| --default-key` / `local unset <目标>` | 这台电脑上怎么登录这个目标；`unset` 按 ferry.yaml |
| `local var <变量> [<值>]` | 变量在这台电脑上的值；不给值 = 按 ferry.yaml |
| `move-config <新位置> -c <ferry.yaml> [--force]` | 移动配置文件：这台电脑上的本机设置、部署历史、构建日志、项目列表、AI 对话和任务记录跟着改过去；配置里有按它所在文件夹写的相对路径时先拦下 |
| `secret set\|delete\|status <目标>` | 服务器登录密码存到系统凭据库（值从终端输入或 `FERRY_SECRET_VALUE`） |
| `secret set\|delete\|status --passphrase <私钥>` | 私钥密码 |
| `secret set\|delete\|status --sudo <目标>` | 目标的独立 sudo 密码（`sudoAuth: password`） |
| `secret list` / `secret delete --account <账户>` | 已保存的凭据（只列账户，不含值） |
| `dns-key [list] \| set <服务商> [--id <ID>] \| delete <服务商>` | 自动 HTTPS 的 DNS 验证密钥（支持 `aliyun` / `dnspod` / `cloudflare` / `huaweicloud` / `route53`） |
| `secrets <目标> list\|set\|unset\|push` | 查询应用密钥供值状态、填写或删除值、更新正在运行的版本。[应用密钥配置](config.md#应用密钥) |
| `secrets <目标> keygen` / `secrets <目标> team [status\|init\|add\|remove]` | 生成团队共享公钥、初始化团队文件、添加或移除成员。[团队共享](config.md#团队共享) |
| `connection list\|save\|remove <名称> \| import-ssh` | 桌面版「新建连接」保存的服务器（数据目录的 `connections.yaml`）；`import-ssh` 解析 `~/.ssh/config` 批量导入 |
| `ssh-config list [<路径>]` | 只读解析 `~/.ssh/config` 主机清单（不执行 `ProxyCommand`） |

## 部署与运维

| 命令 | 说明 |
| --- | --- |
| `preflight <目标>[,<目标>…] [应用…]` | 检查系统、架构、systemd 版本、SELinux、运行用户、剩余空间、已有单元、部署目录安全性；以运行用户的身份检查单元里用到的程序、脚本、目录能否访问（访问不了时指出卡在哪一级目录）；java 版本和服务器上已有的 JDK；支持逗号分隔多目标并发预检 |
| `deploy <目标>[,<目标>…] [应用…]` | 部署。`--skip-build` 用现有产物；`--full` 全量上传；`--no-rollback` 失败时保留失败版本；`--keep-perms` 不自动修正权限；`--keep-files <JSON>` 覆盖本次保留项；`-y` 不确认；`--var k=v` 传入动态变量。部署到多台时：`--parallel` 或 `--batch N\|all` 控制并行、`--canary N` 先切换几台后确认、`--observe 2m` 先切换的观察多久、`--on-failure stop\|rollback\|continue`（默认用 `rollout`） |
| `status <目标>[,<目标>…] [应用…]` | 运行状态、健康、端口、当前版本与提交（支持逗号分隔多目标并发查询） |
| `app-info <目标> <应用>` / `app-runtimes <目标> <应用>` | 查看应用实际运行环境、进程与部署位置；列出服务器上可切换的运行环境 |
| `keep scan <目标> <应用> [--dir <目录>]` / `keep set\|set-many` | 检查服务器上 `artifact.keep` 文件状态，或将保留项写回 `ferry.yaml` |
| `start` / `stop` / `restart <目标>[,<目标>…] [应用…]` | 启动按顺序、停止按逆序；支持逗号分隔多目标并发操作；还没通过 Ferry 部署过的应用跳过；等别的操作最多 5 分钟 |
| `releases <目标> [应用…]` | 各版本（`*` 当前，标出失败的版本） |
| `changes <目标> [应用…]` | 这次部署会带上线的改动：线上运行的版本、本地的提交、中间新增的提交（不改动服务器） |
| `rollback <目标>[,<目标>…] <应用> [--to <版本ID\|legacy>]` | 回滚（支持逗号分隔多目标并发回滚） |
| `run-job <目标> <应用>` | 现在运行一次定时任务（写了 `job` 的应用），实时显示已脱敏的输出、等它结束 |
| `history <目标> [应用…] [--limit N] [--offset N]` | 服务器上的部署历史。支持 `--since`、`--until`（如 `7d` 或 `2026-11-01`）、`--actor`、`--action`、`--result`、`--q`；操作和结果可用逗号分隔多个值。加 `--json --page` 返回记录、总条数和快照，翻页时可用 `--snapshot` 固定查询范围。 |
| `https-renew <目标> <应用>` | 重新申请后端应用的 HTTPS 证书并重新加载 nginx。 |
| `server-info <目标>` / `server-time <目标> [sync]` | 只读查看系统、CPU、内存、Swap、挂载点容量与 inode、网卡地址；读取服务器时间与本机时差或一键校准 |
| `speedtest <目标> [--streams N] [--duration 1.6s]` | 无落盘测试本机与服务器间的延迟、抖动、单路与多路上传/下载带宽 |
| `audit <目标> [--kind 类型] [--actor 人] [--since 24h\|7d\|2026-11-01] [--limit N] [--offset N] [--local] [--out 文件.csv]` | 按时间倒序查看审计。用 `--kind file-` 按前缀筛选，用 `--kinds deploy,rollback` 匹配多个类型，用 `--exact-actor 人` 精确匹配操作人。加 `--local` 只查本机，省略目标时看本机所有服务器。 |
| `audit <目标> --page --json [--cursor 游标]` | 返回 `items`、总数 `total`、首条游标 `start` 和下一页游标 `next`。后续请求保留原筛选参数，传入 `next`，直到没有下一页。快照最长可用 30 分钟，创建新快照会清理过期和较旧的缓存。请妥善保管游标。 |
| `audit <目标> --all --out 文件.csv` | 逐页导出所有匹配项，可带相同的筛选条件和首条游标复用已有快照。全部写完后才替换目标文件。 |
| `monitor <目标> [status \| on \| off \| check \| test \| metrics [--range 24h\|7d] \| silence <时长> [--reason 原因] \| unsilence]` | 服务器告警：服务器上定时检查，支持历史趋势曲线、告警静默与解除静默、全分区磁盘与 inode 监控（`on` 可加 `--mem 90 --load 2 --inode 90 --ping URL`） |
| `backup <目标> [status \| on \| off \| run [名字] [--require-upload] \| list \| restore \| delete \| download \| remote \| fetch \| verify \| retry-upload [名字] [--retry-policy 令牌] \| keep-local <名字> <文件> --confirm-local 令牌]` | 数据备份：支持 MySQL / PostgreSQL / Redis / MongoDB / SQLite / 目录 / 自定义命令、SHA-256 完整性校验、防勒索公钥加密、异地失败补传重试与放弃补传保留本地 |
| `busy <目标> [应用…] [--kill <进程号>]` | 本机（Windows）正占着要构建的 jar 的进程；`--kill` 结束其中一个 |

`ferry backup <目标> run [名字]` 默认以本地备份结果判断成功。需要确认异地上传时可加 `--require-upload`，例如 `ferry backup prod run db --require-upload`。省略名字时会检查本次所有备份项。任一项仅保存在本地、上传异常或缺少确认结果，命令都会返回非零退出码。其他任务的历史积压单独显示，不影响本次判定。此选项仅适用于 `backup run`。

## 日志

| 命令 | 说明 |
| --- | --- |
| `logs <目标> <应用> [-n 200] [-f] [--service <子服务>]` | 当前运行的 journald 或容器输出（从这次运行开始）；`-f` 持续输出，Ctrl-C 结束；`type: compose` 可用 `--service` 指定子服务 |
| `logs <目标> <应用> --file` / `--log <文件>` | `diagLogs` 的第一个文件 / 日志目录下指定的文件（可以用通配符，如 `logs/app-*.log`） |
| `logs <目标> <应用> --grep <关键字> [--file \| --log <文件> \| --all-files] [--case] [--grep-all] [--context 2]` | 搜索：默认搜服务输出，`--all-files` 搜这次运行的全部日志文件；大文件默认只搜最近 128 MiB，`--grep-all` 搜完整文件 |
| `logs <目标> <应用> --log <文件> --line N` | 看日志文件第 N 行附近 |
| `logs <目标> <应用> --runs` | 列出以往各次运行（每次切换版本时归档） |
| `logs <目标> <应用> --release <版本> [--run <归档>] [--file \| --log <文件>]` | 看以往某次运行的日志 |

## 服务器软件

| 命令 | 说明 |
| --- | --- |
| `software <目标>` | 查看服务器上已有的软件（只读） |
| `software jdk list <目标>` | 列出服务器上 Ferry 管理的 JDK、架构、路径及共享入口 |
| `software jdk install <目标> --java N` 或 `--version V`，可加 `--java-dir <目录>` | 在服务器预装指定 JDK，可指定放置版本文件夹的父目录，如 `/opt/jdks` |
| `software jdk remove <目标> <Java 绝对路径> --yes` | 按清单中的具体路径卸载 JDK。若此版本被服务器上的服务或运行进程使用，卸载会停下并提示原因 |
| `software runtime list <目标>` | 列出目标服务器上 Ferry 管理的 JDK、Node.js、Python 和 .NET |
| `software runtime install <目标> node\|python\|dotnet --channel <系列>` | 安装指定系列，如 Node.js 的 `24`、Python 的 `3.14` 或 .NET 的 `10.0`。也可改用 `--version <完整版本>` |
| `software runtime install <目标> <类型> --version <版本> --package <本机.tar.gz>` | 使用本机 Linux 安装包。可用 `--dir <目录>` 指定安装父目录，.NET 可用 `--component aspnetcore\|runtime\|sdk` 选择组件，默认 `aspnetcore` |
| `software runtime remove <目标> <程序绝对路径> --yes` | 按清单中的程序路径卸载对应的安装 |
| `software install <目标> <模板> [选项]` | 按模板安装；`--conf 名称=值` 补充模板参数没有的配置（可写几次）；`ferry software` 显示全部选项 |
| `software start\|stop\|restart\|remove\|logs\|password <目标> <名称>` | 管理 Ferry 装的软件；`remove --purge` 连数据一起删 |
| `software start\|stop\|restart\|logs <目标> --unit <服务> \| --container <容器>` | 不是 Ferry 装的软件 |
| `software templates` / `template show\|delete\|import\|save\|check` | 软件模板（内置 + 自己的） |
| `software config list\|read\|save\|restore\|apply\|associate <目标> [名称]` | 软件配置；非 Ferry 实例用 `--unit` / `--container`，文件用 `--id` 选择，见 [配置管理](software-config.md) |
| `software latest <模板>` / `software lib …` | 查最新版本；本机的安装包库 |
| `port <目标>` | 端口谁在用、防火墙放行了哪些 |
| `port open\|close <目标> <端口\|起始-结束>[/udp] [--source IP/网段]` | 用防火墙（firewalld / ufw / iptables）放行 / 关闭端口或端口范围，支持限制来源 IP / 网段 |
| `port persist <目标> <端口>[/udp]` | 将临时放行规则写入永久配置（不中断流量） |
| `port check <目标> <端口>…` | 从本机连服务器的端口，看能不能连上 |
| `port enable <目标> [--allow 8080,443/tcp] [--restart-docker]` | 打开装了没开的防火墙（先放行 SSH 端口，连不上自动恢复） |
| `port disable <目标> [--restart-docker]` | 关闭正在运行的防火墙（开机不再启动，放行规则留着） |
| `port install\|uninstall <目标> <firewalld\|ufw\|nftables\|iptables> [选项]` | 安装或卸载服务器防火墙（支持 `--enable`、`--allow`、`--purge`、`--flush-rules`、`--restart-docker`） |
| `who <目标>` | 服务器上连着的 SSH：登录用户、来源 IP、连上的时间、在干什么 |
| `who kick <目标> <PID>…` | 断开 SSH 连接（本机 Ferry 自己的不能断） |

## 服务器文件与终端

| 命令 | 说明 |
| --- | --- |
| `files ls <目标> [目录]` / `mkdir` / `mkfile` / `chmod` / `mv` / `rm` | 服务器上的文件（SFTP，支持 `--as-sudo` 提权会话；`mkdir --owner login\|run-as` 指定目录属主） |
| `files access <目标> <路径> [--as-sudo]` | 按实际执行身份检查读、写、执行或进入权限 |
| `files search <目标> <目录> --q <关键词> [--mode name\|content] [--depth N] [--limit N]` | 在服务器指定目录下递归搜索文件名或文件内容（支持 `--as-sudo`） |
| `files preview <目标> <文件> [--tail]` | 只读预览文本（UTF-8 / UTF-16 / GB18030，前/后 1 MiB）或二进制图片（PNG/JPEG/GIF/WebP，4 MiB 内） |
| `files size <目标> <路径>` | 按需查看文件或目录逻辑大小；目录递归包含目录项，内部符号链接不展开，硬链接按路径累计；最多统计 2 分钟，只提供 SFTP 的连接也可使用 |
| `files save <目标> <文件> [--sudo-if-needed]` | 保存完整文本（最大 1 MiB）；`FERRY_FILE_VALUE` 传入 JSON：`revision` 为预览返回的版本、`content` 为新内容；保留原编码、BOM、换行、权限和所有者，保存前检查远程文件是否变化 |
| `files compress <目标> --to <远程ZIP> <远程路径…>` / `extract <目标> --to <目录> <压缩包>` | 在服务器端压缩或解压归档文件 |
| `files upload <目标> --dir <远程目录> [--overwrite] <本机文件…>` | 上传。同批内同名的目标请先改名或分批传，`--overwrite` 只允许覆盖服务器上已有的内容 |
| `files download <目标> --to <本机目录> [--keep-paths] [--overwrite \| --skip-existing] <远程路径…>` | 下载。`--keep-paths` 从远程根目录起保留目录层级，需要绝对路径。`--skip-existing` 跳过本机已有的选中项，目录会整棵跳过 |
| `forward <目标> <端口> [--host 127.0.0.1 \| --container <容器>] [--local-port 端口]` | 本地端口转发（`-L`），可指定本机监听端口或转发到容器端口 |
| `forward reverse <目标> <远端端口> <本机地址:端口> [--host 127.0.0.1]` | 反向端口转发（`-R`），将服务器端口转到本机开发服务 |
| `forward socks <目标> [--local-port 1080]` | 动态 SOCKS5 代理（`-D`），经 SSH 访问服务器内网 |
| `forward list [--include-failed]` / `forward drain <隧道ID>` / `forward close [<本机端口\|隧道ID>]` | 查看当前进程的隧道、停止接入并等待存量连接结束，或立即关闭。`--include-failed` 还显示近 10 分钟内最多 32 条监听异常 |
| `forward probe <目标> <端口>…` | 从本机探测服务器端口 |
| `terminal <目标>` | 交互式终端（只在 `serve` 里，桌面版使用） |

同批下载的同名项按选择顺序编号，例如 `a.txt`、`a (2).txt`。Ferry 用最终名称检查冲突。默认遇到已有项会在写入前停止，可以选择跳过或显式覆盖。保存新文件时优先使用禁止覆盖的移动操作，系统不支持时尝试硬链接，两者都不可用会报错。

下载完成后终端显示远程路径和实际本机路径。`--json` 结果的 `mappings` 会列出选中项和改名的子项，字段为 `remote`、`local`，改名和跳过时分别带 `renamed` 和 `skipped`。

## AI 助手

| 命令 | 说明 |
| --- | --- |
| `ai <目标> <要问的话> [--conv <对话>] [--model <模型 ID>] [--effort low\|medium\|high\|xhigh\|max\|none]` | 向助手提问；`--conv` 接着某个对话问。`--share-data` 允许读取日志、配置及查询明细并发送给模型 |
| `ai … --image <图片>[;<图片>…]` | 附上截图等图片（PNG、JPEG、GIF、WebP，多张用 `;` 分开，Linux / macOS 用 `:`） |
| `ai … --mode confirm` | 允许改动服务器：遇到改动时停下，用 `ai <目标> --conv <对话> --mode confirm --approval <确认 ID> --decide approve\|reject` 单次执行或拒绝，编号由该次确认输出 |
| `ai-key set\|delete\|status --model <ID>` | 各模型的 API Key（存在系统凭据库） |
| `ai-test [--model <ID>]` | 发一句话测试模型配置 |
| `ai-history list\|show\|export\|delete\|clean` | 历史对话 |

## 本机设置与运行环境

| 命令 | 说明 |
| --- | --- |
| `settings [save [--with-secrets]]` | 查看设置（`--json`）；`save` 从 `FERRY_SETTINGS_VALUE` 读 JSON；加 `--with-secrets` 时同时从 `FERRY_SETTINGS_SECRETS` 读取凭据变更数组，失败时恢复本次已改的凭据 |
| `notify [list] \| save <ID> [--sign] \| forget <ID> [--sign] \| test [<ID>]` | 部署通知：保存机器人地址或加签密钥（系统凭据库，值从 `FERRY_SECRET_VALUE` 读），发测试消息 |
| `datadir [set <目录> \| reset] [--move]` | 查看 / 更改数据目录，`--move` 同时搬数据 |
| `runtime list \| download --java N [--arch x64\|aarch64] \| import <压缩包> \| remove <ID>` | 本机的 JDK 库（下载源在设置里改）；`import --nginx <程序>` 导入 nginx |
| `path [status] \| add \| remove` | 把 ferry 所在目录加进 / 移出当前用户的 PATH（Windows） |
| `update [check] \| download \| install [--restart]` | 检查 GitHub 新版本、验签下载（Ed25519 + SHA-256）并安装更新 |
| `task-history list [--interrupt] \| show <任务> \| delete <任务…> \| clean [--all]` | 查看或清理桌面版任务面板的历史记录 |
| `version` | 版本 |

## 给其他程序用的

| 命令 | 说明 |
| --- | --- |
| `mcp` | 由编程软件启动的 MCP 服务。用 `mcp-tools` 列出工具。 |
| `mcp-log [--offset N] [--limit N] [--tool …] [--client …] [--result ok\|fail] [--changes] [--since …] [--until …] [--q …]` | 查看调用记录。加 `--json` 可查看等待锁的毫秒数 `lockWaitMs`、本次合并条数 `merged`、剩余待合并条数 `pending`、隔离损坏暂存条数 `corrupt` 与告警 `warning`。 |
| `mcp-log clean [--all]` | 按留存设置清理，`--all` 清空（含隔离目录）。锁忙时返回错误，稍后可重试。并发写入超时会暂存在 `mcp/pending/`，下次取得锁后按记录 ID 去重合并；损坏暂存文件自动移入 `mcp/pending/corrupt/` 隔离并提示告警。 |
| `serve` | 常驻模式（桌面版用）：从 stdin 读 JSON 请求并发执行，连接在请求之间复用、空闲后断开；另有 `pool` / `disconnect` 查看和断开连接。协议见 [docs/design.md](design.md) |

## 通用选项与退出码

| 选项 | 说明 |
| --- | --- |
| `-c, --config <文件>` | 配置文件（默认从当前目录向上查找 `ferry.yaml`） |
| `-y, --yes` | 不询问确认 |
| `-v, --verbose` | 实时显示构建输出 |
| `--json` | 以 JSON 行输出（供桌面版等程序调用） |
| `--accept-new-host-key` | 第一次连接时自动记录主机公钥（同 ssh 的 accept-new） |

退出码：`0` 成功；`1` 失败；`2` 用法或配置错误。
