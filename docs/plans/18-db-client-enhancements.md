# 18. 数据库与 Redis 工具链补齐（列补全/EXPLAIN、远程 SQLite、MongoDB 编辑与 Redis 监控）

## 现状

- **SQL 编辑器体验短板**：
  - `desktop/src/components/db/DbQuery.vue` 传给 CodeMirror 的 schema 表列映射全是空数组（`ns[t.name] = []`），只能补全表名，无法补全列名；
  - `desktop/src/editor/sqlEditor.ts` 的 `statementAt` 用简单 `indexOf(';')` 切分语句，遇到字符串字面量、注释或 PostgreSQL `$$ ... $$` 代码块会错误截断；
  - 无一键 `EXPLAIN` 可视化执行计划视图。
- **远程 SQLite 被显式禁止**：`internal/dbx/store.go` 在 `SQLite` 分支拒绝 `Via != nil`（`SQLite 连接使用本机文件`），导致部署在 Linux 服务器上的自托管应用（PocketBase、Gitea、Uptime Kuma 等）的 SQLite 文件无法直接打开浏览与查询。
- **MongoDB / Redis / 人大金仓能力缺口**：
  - `DbMongoDocuments.vue` 仅 99 行纯只读 `<pre>` 展示（固定 25 条、无排序与投影、无文档增删改），而后端 `internal/dbx/aiwrite.go` 已具备完整的 MongoDB Extended JSON 读写能力；
  - `DbRedis.vue` 缺少服务端信息视图（`INFO`、内存统计、慢日志 `SLOWLOG GET`、活跃客户端 `CLIENT LIST`）以及 Redis Cluster 槽位自动路由；
  - 人大金仓（KingbaseES，基于 PG 协议）被归在 `LimitedDesktop()` 中，无法使用表浏览筛选、排序与数据编辑。

## 目标与不做

**目标**：
1. **SQL 编辑器升级**：
   - 词法感知 SQL 语句切分器（正确处理单/双引号、反引号、转义、`--`、`/* ... */` 与 PostgreSQL `$$...$$` / `$tag$...$tag$`），修复“执行当前语句”；
   - 按需缓存当前库各表列名并喂给 CodeMirror SQL 补全（支持 `table.col` 与上下文补全）；
   - 新增「执行计划（EXPLAIN）」按钮：对 MySQL/MariaDB/PG/SQLite 执行 `EXPLAIN`（MySQL/PG 支持 JSON/表格展示关键扫描类型、估算行数、索引命中与全表扫描警告）。
2. **远程 SQLite over SSH**：
   - 放宽 `dbx.Conn` 的 `SQLite` 校验，允许配置 `via`（选择已有服务器或连接 + 远端绝对路径 `file`）；
   - 连接时经 SSH 在服务器安全创建只读一致性快照（优先 `sqlite3 <file> ".timeout 5000" ".backup <tmp>"`，回退只读拷贝含 `-wal`/`-shm` 或 SFTP 同步到本地临时缓存），支持浏览表结构、SQL 查询、CSV 导出与一键「刷新远端快照」（默认只读，防止并发写坏线上 SQLite）。
3. **MongoDB 桌面端读写与查询增强**：
   - `internal/dbx/mongodb.go` 新增 `MongoBrowse` 的 `sort` / `projection` 参数与 `MongoInsert` / `MongoUpdate` / `MongoDelete` / `MongoIndexes` 方法；
   - `DbMongoDocuments.vue` 升级为结构化文档列表：支持 Filter + Sort + Projection、可折叠高亮 JSON 视图、新增/编辑/删除文档（遵循只读锁与确认提示）及索引查看标签页。
4. **Redis 监控面板与 Cluster 支持**：
   - `internal/dbx/redis.go` 新增 `RedisServerStats`（聚合 `INFO` 关键指标、内存占用、`SLOWLOG GET 50`、`CLIENT LIST`），并对 Cluster 节点在只读/命令执行路径支持 Cluster 模式自动路由（`go-redis` `UniversalClient`）；
   - `DbRedis.vue` 新增「概览 / 慢日志 / 客户端」子页签。
5. **解除 KingbaseES 不必要的桌面只读限制**：在 PG 协议兼容前提下放开浏览筛选、排序、行数统计与表结构详情。

**不做**：
- 不做数据库 ER 图建模器或复杂跨库双向实时同步；
- 远程 SQLite 首版保持安全只读快照模式（不直接通过 SFTP 写回线上活跃 WAL 数据库文件，避免损坏数据）。

## 各层改动

- **`internal/dbx`**：
  - `store.go`：允许 `SQLite` 带 `Via`（强制远程 SQLite 默认只读）；调整 `LimitedDesktop()` 规则合理释放 Kingbase 浏览/筛选能力；
  - `sqlite.go` / `client.go`：新增远端 SQLite 快照拉取与刷新钩子（经 `engine` 提供的 SSH 回调执行）；
  - `query.go`：新增 `Explain(ctx, id, db, sql)`；
  - `mongodb.go`：扩展 `sort`/`projection`、单文档增删改与 `ListIndexes`；
  - `redis.go`：新增 `RedisStats`（`INFO` / `SLOWLOG` / `CLIENT LIST`）及 Cluster `UniversalClient` 路由支持。
- **`cmd/ferry/db.go` & `internal/engine`**：
  - 暴露 `db explain`、`db mongo-write`、`db mongo-indexes`、`db redis-stats`、`db sqlite-refresh` 子命令；
  - 接通远程 SQLite 经 SSH 拉取一致性快照到本地缓存目录的逻辑（连接关闭自动清理临时文件）。
- **`desktop/src`**：
  - `editor/sqlEditor.ts`：词法感知 `splitStatements` / `statementAt`；
  - `components/db/DbQuery.vue`：异步填充表列 schema 补全 + 「执行计划」按钮与可视化结果面板；
  - `components/db/DbConnDialog.vue`：SQLite 支持切换「本机文件 / 服务器上的文件（经 SSH）」；
  - `components/db/DbMongoDocuments.vue`：支持 Sort/Projection、JSON 格式化折叠、文档增删改与索引查看；
  - `components/db/DbRedis.vue`：新增「服务概览 / 慢日志 / 客户端」标签。

## 测试与验收

- Go 单元测试：
  - `internal/dbx`：远程 SQLite 校验与本地快照查询、SQLite `EXPLAIN`、MongoDB Extended JSON 写操作/排序投影校验、Redis `INFO`/`SLOWLOG`/`CLIENT LIST` 解析测试；
  - `cmd/ferry`：新 `db` 子命令分发测试。
- 前端 Vitest：
  - `editor/sqlEditor.test.ts`：引号、注释、PG `$$` 块下的语句切分全覆盖；
  - `db.test.ts`：远程 SQLite 连接标题与校验、EXPLAIN 展示数据处理。
- 验收：`go test ./...`、`npm test`、`vue-tsc` 全绿。
