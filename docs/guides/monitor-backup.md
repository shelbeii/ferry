# 告警与数据备份

## 服务器告警

![服务器告警设置与检查项目](../images/server-alerts-dark.png)

- 在桌面版的「服务器告警」里打开（或 `ferry monitor <目标> on`）：服务器上的 Ferry 每隔几分钟检查一次，这台电脑不用开着。
- 检查应用停了 / 启动失败在反复重启、应用在运行但健康检查不通（`service.health` 平时也探，假死也能发现）、不是部署引起的重启、内存快用完（附上占得最多的进程）、负载太高、内存不够系统杀了进程（OOM）、**所有真实挂载分区的磁盘空间与 inode 使用率**（`--inode`）、HTTPS 证书快到期、防火墙被关、新出现对外开放的端口、数据备份失败或没传到异地。问题出现时、恢复时各发一次，不会每次检查都发。
- **多渠道通知与重试静默**：支持企业微信、钉钉、飞书、**Slack、Telegram、SMTP 邮件**及自定义 Webhook（支持 HMAC 签名）。发送失败的通知自动进入 `pending-notify.json` 队列在后续周期指数退避重试；维护窗口可用 `ferry monitor <目标> silence 2h` 或桌面端一键静默告警（静默期间仍照常记录监控事件与恢复状态）。
- **轻量历史曲线**：`ferry-monitor` 本地保留最近 7 天（约 2000 条）CPU、内存、负载与磁盘峰值采样（`metrics.jsonl`）及告警事件流（`events.jsonl`），可在桌面版切换查看 24h / 7d 趋势曲线或执行 `ferry monitor <目标> metrics --range 7d`。
- **心跳**：服务器整台宕机、断网时它自己发不出告警。在 [Healthchecks.io](https://healthchecks.io) 或 Uptime Kuma（Push 类型）建一个检查，把地址填进「心跳地址」（`--ping URL`）：每次检查完访问一下，那边超过间隔没收到就由那边告警。
- 可以发测试告警、现在检查一次；随时关闭。

## 数据备份

- 配置里写 `backups`（**MySQL、PostgreSQL、Redis、MongoDB、SQLite**、目录、自己写的命令），在桌面版的「数据备份」里打开后服务器上按时备份（每项一个 systemd 定时器），也可以部署前先备份一次（`beforeDeploy`，失败就不部署）。随时可以关，关掉后已有的备份留着。
- 数据库在 Docker 容器里（1Panel 装的）也能备份；MySQL 自动探测 GTID 并安全添加 `--set-gtid-purged=OFF`；SQLite 优先采用 `.backup` 在线一致性备份；密码放在服务器上的 `envFile` 里，不写进配置。
- 一键恢复：恢复前自动先备份一份现在的，恢复错了还能回去；可以把备份下载到这台电脑。保留最近 N 份。定时备份失败时，开着服务器告警就会发告警。
- **完整性校验与上传重试**：每次备份自动生成 SHA-256 摘要侧车文件，可通过 `ferry backup <目标> verify` 或桌面端校验归档完整性与 gzip 结构；异地上传失败自动入队，下次运行或手动点击「重试上传」（`retry-upload`）自动补传。
- **防勒索异地加密**（`upload`）：支持 `age` **X25519 公钥非对称加密**（`publicKey` / `recipients`）与只追加模式（`appendOnly: true`，不删除远端历史备份）。服务器仅持有公钥，即使服务器被攻破也无法解密或擦除历史备份；恢复取回时由管理员本机通过私钥（自动联动团队 `age` 私钥或指定身份文件）在内存中解密。也兼容原有的口令加密方式。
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
