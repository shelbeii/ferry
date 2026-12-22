# 告警与数据备份

## 服务器告警

![服务器告警设置与检查项目](../images/server-alerts-dark.png)

- 在桌面版的「服务器告警」里打开（或 `ferry monitor <目标> on`）：服务器上的 Ferry 每隔几分钟检查一次，这台电脑不用开着。
- 检查应用停了 / 启动失败在反复重启、应用在运行但健康检查不通（`service.health` 平时也探，假死也能发现）、不是部署引起的重启、内存快用完（附上占得最多的进程）、负载太高、内存不够系统杀了进程（OOM）、**所有真实挂载分区的磁盘空间与 inode 使用率**（`--inode`）、HTTPS 证书快到期、防火墙被关、新出现对外开放的端口、数据备份失败或没传到异地。问题出现时、恢复时各发一次，不会每次检查都发。
- **通知补发与按问题键合并**　每条事件按问题键独立跟踪，只重试尚未成功的渠道，每个渠道有独立的 20 秒超时，同一事件最多同时发送到 4 个渠道。待发记录保存在服务器的 `monitor/state.json`。从 1 分钟开始加倍退避，最长 64 分钟，到期后的首次非静默检查再尝试。事件满 24 小时或渠道被移除后停止补发；若同一事件只有部分渠道送达、其余渠道被移除或失败，最近告警历史会明确记录部分未送达及已送达渠道。网络超时后若对端实际已收到，重试可能产生重复通知。
- **维护静默与恢复抑制**　可用 `ferry monitor <目标> silence 2h [--reason 原因]` / `ferry monitor <目标> unsilence` 或桌面端设置。静默期间继续检查和记历史，暂停外发和重试，24 小时期限照常计算。静默期间新增的持续性问题在解除静默后仍存在时补发一次；静默前未曾发出告警且在静默期内自行恢复的问题会被抑制恢复通知，仅保留历史记录。
- **轻量历史曲线**：`ferry-monitor` 本地保留最近 7 天（约 2000 条）CPU、内存、负载与磁盘峰值采样（`metrics.jsonl`）及告警事件流（`events.jsonl`），可在桌面版切换查看 24h / 7d 趋势曲线或执行 `ferry monitor <目标> metrics --range 7d`。
- **心跳**：服务器整台宕机、断网时它自己发不出告警。在 [Healthchecks.io](https://healthchecks.io) 或 Uptime Kuma（Push 类型）建一个检查，把地址填进「心跳地址」（`--ping URL`）：每次检查完访问一下，那边超过间隔没收到就由那边告警。
- 可以发测试告警、现在检查一次；随时关闭。

## 数据备份

- 配置里写 `backups`（**MySQL、PostgreSQL、Redis、MongoDB、SQLite**、目录、自己写的命令），在桌面版的「数据备份」里打开后服务器上按时备份（每项一个 systemd 定时器），也可以部署前先备份一次（`beforeDeploy`，失败就不部署）。随时可以关，关掉后已有的备份留着。
- 数据库在 Docker 容器里（1Panel 装的）也能备份；MySQL 自动探测 GTID 并安全添加 `--set-gtid-purged=OFF`；SQLite 优先采用 `.backup` 在线一致性备份；密码放在服务器上的 `envFile` 里，不写进配置。
- **恢复前校验**　Ferry 先读完整个 gzip 文件，核对已有的 SHA-256 和备份类型，校验通过才创建恢复前快照。目录备份还会核对归档中的目标路径与当前 `paths` 是否一致。旧文件没有摘要时会告警。`--force` 只允许在创建快照失败时继续，无法跳过源文件校验。
- **完整性校验**　`ferry backup <目标> verify` 逐份区分摘要匹配、仅可读和校验失败。批量校验失败时仍返回每份结果。下载时同步核对大小及已有摘要。
- **补传积压与放弃补传**　待补传文件不占用普通保留份数。监控独立报告积压数量、最早失败时间、占用空间和缺失文件。下一次定时上传成功后会补传，也可手动点击「立即补传」或运行 `ferry backup <目标> retry-upload [名字] [--retry-policy <令牌>]`；需要确认本次备份已送达异地时可加 `--require-upload`。确认不再补传某一份时可运行 `ferry backup <目标> keep-local <名字> <文件> --confirm-local <令牌>` 仅移出队列并恢复本地轮换（不计为异地送达）。请监控磁盘空间。
- **多目录恢复**　请先暂停业务写入。中途失败会逆序回退。中断后下次取得备份锁时，先按持久化记录回退未完成的切换或清理已提交的批次。详见[备份配置和恢复说明](../config.md#数据备份backups)。
- **公钥加密取回**　在 `upload.publicKey` 或 `upload.recipients` 填入 age X25519 公钥。取回前，在运行 Ferry 的可信电脑上用 `FERRY_BACKUP_AGE_IDENTITY` 提供备份专用私钥。兼容显式设置的 `FERRY_AGE_IDENTITY`，不再自动读取团队凭据库。请为本机临时目录预留一份密文的空间。客户端通过 SSH 收取密文，在本机解密，再把解密后的压缩包传回目标服务器。只向可信的恢复目标取回备份。口令加密仍使用服务器的 `FERRY_BACKUP_PASSWORD`。
- **异地保留**　`appendOnly: true` 让 Ferry 跳过远端清理。要限制其他程序删除或覆盖历史版本，请在存储端配置并验证权限、版本控制和对象锁。Ferry 不会自动验证桶策略。
- `ferry backup <目标> [on | off | run | list | restore | download | remote | fetch | verify | retry-upload …]`，见 [docs/config.md](../config.md)。

## 服务器端数据库迁移

在桌面版「数据库」中右键库或表，选择「服务器端迁移」。选择能访问源库和目标库的 Linux SSH 服务器。整库迁移使用空目标库，指定表迁移可以写入有其他表的库。迁移期间保留 Ferry 和 SSH 会话。

| 引擎 | 执行服务器所需工具 |
| --- | --- |
| MySQL | 目标允许 `local_infile` 时优先用 `mysqlsh`，也可以用 `mydumper` 和 `myloader`。含视图、函数或触发器的整库复制应使用同名目标库。 |
| MariaDB | `mydumper` 和 `myloader`。 |
| PostgreSQL | `pg_dump` 和 `pg_restore`，客户端版本兼容源库。 |

右键数据库连接可选「实例物理克隆」。已有数据库服务与新目录分开管理。用兼容版本启动新实例前，按数据库服务账号设置目录所有权。

- MySQL 两端启用 Clone Plugin，在接收端配置 `clone_valid_donor_list`。新数据目录在接收 MySQL 实例所在服务器上。
- PostgreSQL 执行服务器需要 `pg_basebackup` 和 `pg_verifybackup`，源账号需要复制权限。新数据目录在执行服务器上。
- MariaDB 执行服务器需要 `mariadb-backup` 和 `mbstream`。源库在另一台服务器时，执行服务器通过预先配置且验证过主机公钥的 SSH 别名调用源端 `mariadb-backup`。新数据目录在执行服务器上。
