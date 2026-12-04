# 16. 备份防勒索非对称加密、完整性校验与多引擎原生备份

## 现状

- **异地备份存在防勒索短板**：`internal/agent/backupupload.go` 目前仅支持对称 `age` scrypt 加密（`FERRY_BACKUP_PASSWORD`），口令与具备删除权限的 S3 访问密钥一同明文保存在服务器 `envFile` 中；若服务器 root 被攻破，攻击者可同步解密或删除异地备份。
- **仅原生支持 MySQL / PostgreSQL**：`internal/config/backup.go` 与 `internal/agent/backup.go` 尚无 Redis、MongoDB、SQLite 的声明式原生备份与恢复驱动（尽管 Ferry 数据库客户端已全面支持它们）。
- **可靠性与完整性细节**：
  - 本地备份仅检查文件大小 `> 0`，未生成/验证 SHA-256 校验和；
  - `mysqldump` 缺少 `--set-gtid-purged=OFF` 兼容选项（在开启 GTID 的 MySQL 8 / RDS 上恢复易报错）；
  - 异地上传失败仅记入 `UploadError` 告警，缺少待重传队列（下次备份或 `ferry backup upload-pending` 自动补传）。

## 目标与不做

**目标**：
1. **防勒索非对称公钥加密**：
   - `backups[].upload` 支持 `publicKey: "age1..."`（或 `recipients: ["age1...", ...]`）；
   - 服务器上**只需保存公钥**即可使用 `age.ParseX25519Recipient` 加密上传，完全不需要 `FERRY_BACKUP_PASSWORD` 留在服务器上；
   - 可选 `keep: 0`（`appendOnly: true`）：服务器不执行远程 `Delete`（配合对象存储的只写凭证或 Object Lock 策略，即使服务器 root 沦陷也无法删改历史备份）；
   - 拉取恢复（`backup fetch`）时，由本机系统凭据库里的 `age-identity` 或显式传入的私钥解密，兼容原有口令加密方式。
2. **多引擎原生备份**：
   - `backups[].redis`：支持本地/容器 Redis `redis-cli --rdb -` 或 `SAVE` + 复制 `dump.rdb`（支持密码环境变量 `REDISCLI_AUTH`）；
   - `backups[].mongodb`：支持 `mongodump --archive --gzip` 与 `mongorestore --archive --gzip --drop`（支持 `MONGO_URI` / 认证库 / 容器）；
   - `backups[].sqlite`：使用 `sqlite3 <file> ".backup <tmp>"`（或纯 Go 在线安全拷贝）生成一致性快照并 gzip 打包，支持一键原子恢复。
3. **备份校验与可靠性**：
   - 每次备份生成并记录 `sha256` 到 `<name>.meta.json`（或 manifest），提供 `ferry backup <target> verify <name> [<file>]`（校验 SHA-256 与 gzip 完整性，不破坏线上数据）；
   - `mysqldump` 自动兼容 `--set-gtid-purged=OFF`（针对支持该选项的 mysqldump，MariaDB dump 自动跳过）；
   - 异地上传失败记录到 `<root>/.ferry/backup/pending-uploads.json`，下一次定时运行或手动执行 `ferry backup <target> retry-upload` 时自动补传。

**不做**：
- 不做数据库 binlog/WAL 连续归档的秒级 PITR；
- 不引入 restic 等外部二进制依赖（保持 agent 单文件零依赖）。

## 配置怎么写

```yaml
backups:
  - name: db-prod
    mysql: { database: shop }
    envFile: /etc/ferry-backup/prod.env
    schedule: daily
    keep: 7
    upload:
      s3: { endpoint: https://oss-cn-hangzhou.aliyuncs.com, bucket: company-bak }
      publicKey: age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p   # 仅公钥，防勒索
      appendOnly: true                                                             # 不删远端，配合 S3 只写权限/生命周期

  - name: cache
    redis: { host: 127.0.0.1, port: 6379 }
    envFile: /etc/ferry-backup/redis.env
    schedule: daily

  - name: docs-mongo
    mongodb: { database: app, authSource: admin }
    envFile: /etc/ferry-backup/mongo.env
    schedule: daily

  - name: app-sqlite
    sqlite: { path: /opt/gitea/data/gitea.db }
    schedule: daily
```

## 各层改动

- **`internal/config`**：
  - `backup.go`：`Backup` 新增 `Redis *RedisBackup`、`Mongo *MongoBackup`、`SQLite *SQLiteBackup`；`BackupUpload` 新增 `PublicKey string`、`Recipients []string`、`AppendOnly bool`；
  - 校验仅可选择一种备份源；有 `PublicKey`/`Recipients` 时用 `age.ParseX25519Recipient` 校验合法性且不再要求 `FERRY_BACKUP_PASSWORD`；
  - 同步 `schema.ts`、`schema.json`、`fields.txt`。
- **`internal/proto`**：扩展 `BackupSpec`、`BackupUploadSpec`、`BackupFile`（增加 `SHA256`、`EncryptedMode`）、`BackupVerifyResult`。
- **`internal/agent`**：
  - `backup.go`：实现 `redis`、`mongodb`、`sqlite` 备份与恢复分支、`mysqldump` GTID 兼容、生成与持久化 `sha256`、新增 `verify` 动作；
  - `backupupload.go`：支持 X25519 公钥加密上传、`AppendOnly` 跳过远端删除、支持传入 X25519 私钥解密 `fetch`、持久化并重放 `pending-uploads.json`。
- **`internal/engine` / `cmd/ferry` / 桌面端**：
  - `backup.go` + `cmd/ferry/backup.go`：新增 `verify`、`retry-upload` 子命令，`fetch` 自动从本机 keyring / `FERRY_AGE_IDENTITY` 提供解密身份；
  - `BackupDialog.vue`：显示备份类型图标、SHA-256 校验按钮、防勒索公钥标识与失败重传按钮。

## 测试与验收

- 单元测试：
  - `internal/config`：新备份源互斥校验、合法/非法 `age1...` 公钥校验、`appendOnly` 规则；
  - `internal/agent`：X25519 公钥加密上传 + 私钥 `fetch` 解密往返（无服务器口令）、`AppendOnly` 不调用 S3 `Delete`、篡改字节导致 `verify` 失败、Redis/Mongo/SQLite 备份命令构造与 SQLite 真文件在线备份恢复、上传失败入队与重试清空队列。
- 验收：`go test ./...` 与前端测试全绿。
