# Ferry 深度缺陷审查 · 2026-12-23

审查对象为 `main` 分支 `d0af754d034538172d352633930ee79f7fa5e335` 加 12 月 23 日上午的本地改动。开始时 `git status --porcelain` 共 243 条，其中 211 个已跟踪文件有差异，32 条未跟踪记录。仅检出该提交无法还原本次样本。代码链接指向本次工作区，后续改动可按函数名定位。

## 结论与处置顺序

记录 **29 项**，其中 **P1 高优先级 12 项、P2 中优先级 14 项、P3 低优先级 3 项**。本次只做复现和记录，未改产品代码。这里按需要独立验收的行为计数，M01 的两种外键方向合为一项，M02 和 C01 虽然都涉及 MyISAM，但经过不同的写入入口。个别问题涉及产品语义，正文标明了确认范围。

**建议优先处理会覆盖现有数据的写入路径。无法保证可恢复性时，备份任务应明确报错。** 本轮运行的常规测试通过后，专项实验仍出现了以下结果。

|优先处理|实际观察|修复前的操作建议|
|---|---|---|
|M01、M02、C01 · MySQL 写入|分别复现了成功后外键悬空、失败后原表变空、失败后仅留新行|避免覆盖带外部引用的表或直接清空非事务表。先在独立空库验证数据、约束和存储引擎|
|B01–B05 · 备份恢复|SQLite 校验通过但缺已提交行。PostgreSQL 本地备份导入零报错，结构和行为仍有差异|SQLite 使用在线快照工具。PostgreSQL 保留独立原生备份，在隔离环境回放并核对结构、序列和例程|
|A01、A02 · 数据目录与本机配置|目标有同名文件时源文件被清理。旧计划能改到另一项目的本机设置|迁移到新建空目录，保留独立副本。确认配置变更期间避免替换项目文件|
|R01、R02 · 发布与恢复|模拟回滚期间四台机器一度全部摘流。Linux 实测中，包内文件替换了含保留配置的目录|为回滚预留独立可用实例。上线前校验新包的路径类型和线上保留目录|

### 阅读与证据

- **P1** 涉及现有数据丢失、错误写入、恢复不完整、重要失败被报为成功，或整组服务可能短时不可用。建议相关功能发版前处理。**P2** 涉及有条件的错误行为、静默转换、状态不一致或遗漏。**P3** 主要影响查询复现、显示或需要明确约定的文本格式。
- **实测** 使用真实临时文件或数据库，直接调用项目代码并读回结果。**隔离复现** 保留所审查的真实逻辑，用替身代替远程主机、外部命令或桌面后台。**分段验证** 表示分别验证了关键组件，再按调用链判断影响，未跑完整产品流程。
- [复现实验与测试代码](project-review-2026-12-23-repro.md)保留构造数据、调用方式和对照条件。下文每项的验收条件描述修复后的预期。观察用代码能正常退出只是说明取得了结果。
- 对照了[上一轮闭环报告](project-review-2026-12-22-closure.md)。本报告只讨论本次快照能够验证的行为，不据此推断引入版本或把全部问题归因于未提交改动。

|领域|P1|P2|P3|
|---|---|---|---|
|本地数据与桌面状态|A01、A02|A03–A08|—|
|发布与回滚|R01、R02|R03|—|
|备份恢复|B01–B05|B06|—|
|数据库直迁|M01、M02|M03、M04|—|
|CSV 导入导出|C01|C02、C03|C04|
|表格与查询|—|D01|D02|
|文件传输|—|F01|F02|

## 1. MySQL、PostgreSQL 数据库直迁

使用真实 MySQL 8.4、PostgreSQL 17。每种数据库在同一实例创建不同的源库和目标库，通过 `Manager.Open`、`PlanMigration`、`Migrate` 完成调用，再直接查询目标。除另有说明，均选择单表、`DataOnly=true`、`IfExists="replace"`。MySQL 开启 `local_infile`，专项结果对应 `LOAD DATA LOCAL INFILE`。服务器原生工具迁移走另一条路径。

### M01 · P1 · MySQL 覆盖已有表会留下孤立外键

**实测。** 相关表均使用 InnoDB，`parent(id INT PRIMARY KEY)` 和 `child(p INT, FOREIGN KEY(p) REFERENCES parent(id))` 有真实外键约束。以下每个场景独立初始化。

|操作|源库|目标库初始状态|结果|
|---|---|---|---|
|只覆盖父表|父键 2|父键 1，子行引用 1|报告完成 1 行。旧子行仍引用 1，关联父表查得 1 条孤儿记录|
|只覆盖子表|父键 2，子行引用 2|父键 1，子行引用 1|报告完成 1 行。新子行引用不存在的 2，孤儿记录 1 条|
|对照，子表最初为空|同上|只有父键 1|目标返回警告 1452，迁移报错，子表仍为 0 行|

[预检](../internal/dbx/migrate.go#L273)仅在 PostgreSQL 覆盖时专门检查反向外键。[MySQL 写入](../internal/dbx/migrate_mysql.go#L434)在替换分支关闭该会话的外键检查，删除旧行后继续导入，结束时才重新打开。重新打开后两种孤儿记录仍能查到。只查有无外部子表会漏掉第二种情况。

**修复与验收。** 同时检查被引用和引用方向，包括未选表与跳过表。不能保证整个关联集合一致时，在删除前拒绝。若支持暂存并统一切换，应在提交前校验最终引用。两个反例都应保留原目标，另测合法父子集合的成功路径和中途失败路径。

### M02 · P1 · MyISAM 目标表迁移失败后丢失原数据

**实测。** 源表 InnoDB，`id INT PRIMARY KEY`，只有 2。目标相同列，使用 `ENGINE=MyISAM` 和 `CHECK(id<2)`，原值 1。预检只提示将清空已有数据。复制遇到警告 3819，结果的已完成表列表为空，**目标从 1 行变成 0 行**。

[引擎检测](../internal/dbx/migrate_schema.go#L45)把非 InnoDB 作为快照警告。[目标表预检](../internal/dbx/migrate.go#L213)丢弃该警告，[清表和复制](../internal/dbx/migrate_mysql.go#L425)依靠事务回滚。目标引擎无法撤销已经执行的删除。

**修复与验收。** 将目标能否撤销写入设为执行前条件。预览和执行均检查，覆盖非事务表时在首条修改前失败。用上述约束错误同时覆盖 LOAD 和 INSERT 路径，断言目标仍为 `{1}`，失败报告能区分未写入与可能部分写入。

### M03 · P2 · 两端生成列公式不同，兼容性检查仍通过

**实测。** 两端均建 `calc(i INT, result INT GENERATED ALWAYS AS (...) STORED)`。源端公式 `i*2`，目标为 `i*3`。源表写入 `i=7`，目标预置一行。MySQL 和 PostgreSQL 都报告成功复制 1 行，读回 `result` 分别为源端 **14**、目标端 **21**。

[兼容性判断](../internal/dbx/migrate_schema.go#L68)比较列的类型、是否为生成列等属性，未比较表达式。[MySQL](../internal/dbx/migrate_mysql.go#L383)与[PostgreSQL](../internal/dbx/migrate_postgres.go#L753)都跳过生成列，目标按本地公式重算。在“仅迁数据”模式下保留目标公式可以是合理选择，当前缺口是预览没有揭示数值会变化。

**修复与验收。** 读取并比较生成表达式。无法确认相同时列出具体列、两端定义和重算影响，严格模式拒绝。相同公式正常完成，不同公式不能静默通过。

### M04 · P2 · 预览为空表，执行时可自动升级为清空已有数据

**实测后端，核对桌面调用。** PostgreSQL 源表 `fresh(x INT)` 含 5，目标为空。选择覆盖策略，预检结果对应[复制到空表](../desktop/src/components/db/DbMigrate.vue#L566)。向目标插入 42 后提交原参数，迁移完成后只剩 **5**。用户已经选择过覆盖策略，但实际清空的表超出了上一次预览标记的范围。

[界面预检](../desktop/src/components/db/DbMigrate.vue#L309)保存计划，[开始任务](../desktop/src/components/db/DbMigrate.vue#L391)只提交请求参数。[后端执行](../internal/dbx/migrate.go#L405)加锁后重新规划，[发现目标非空](../internal/dbx/migrate.go#L223)便采用覆盖策略，缺少与已展示计划的比较。

**修复与验收。** 绑定源和目标、表集合、结构与每表操作类型。执行时复核，新增清表或覆盖对象时要求重新预检。用两条连接重放，旧请求应停止并保住 42，明确接受新计划后才允许替换。

## 2. CSV 导入导出

### C01 · P1 · CSV 默认回滚模式在 MyISAM 上会留下半次导入

**实测。** 建 `t(id INT PRIMARY KEY, CHECK(id<3))`，原行 1。CSV 含表头 `id` 和两行 `2`、`3`。开启“导入前清空表”，默认失败回滚，关闭分批提交。仅改变存储引擎，得到以下结果。

|引擎|接口结果|失败后实际主键集合|
|---|---|---|
|InnoDB|警告 3819，导入失败|`{1}`|
|MyISAM|警告 3819，导入失败|`{2}`|

[界面承诺回滚](../desktop/src/components/db/DbCsvImport.vue#L196)，[高速导入](../internal/dbx/import.go#L754)直接打开事务并删除旧行。[普通导入](../internal/dbx/import.go#L551)也有清表路径，本次对照只跑了高速路径。

**修复与验收。** 与 M02 共享目标引擎能力判断，并覆盖普通写入和高速写入。默认模式若无法回滚，应在清表前返回明确错误，界面不给出错误保证。两种引擎在本例失败后都应保有 `{1}`。

### C02–C04 的共同样本

用 Ferry `Export` 导出 1 行，保留原始 CSV，不经电子表格软件，再用 `ImportCSV` 导入同结构的空表。指定表头、一一映射并开启 `NullMarker`。文件中的字段为 `0`、`00ff41` 和双引号包裹的 `L\r\nR`（转义代表实际字节）。两个数据库都报告 `Rows=1, Failed=0, Skipped=0`。

|字段|源值|MySQL 目标|PostgreSQL 目标|
|---|---|---|---|
|`id`|0|1|0，普通整数主键对照|
|`b` 的十六进制|`00ff41`|`303066663431`|`303066663431`|
|`msg` 的十六进制|`4c0d0a52`|`4c0a52`|`4c0a52`|

### C02 · P2 · MySQL 显式主键 0 在 CSV 导入中被重新编号

MySQL 列为 `AUTO_INCREMENT`，源端启用 `NO_AUTO_VALUE_ON_ZERO` 保存合法的 0。目标使用默认模式。文件第一列确为 0，导入后主键变成 1。若另一个文件含引用该编号的记录，关联可能发生变化。

[CSV 会话配置](../internal/dbx/import.go#L833)追加严格模式，[直迁路径](../internal/dbx/migrate_mysql.go#L27)还设置了保留零值的模式。应区分未提供主键与提供了数字 0，明确提供按原值导入的选项，所有写入路径保持一致。验收需覆盖显式 0、空值、未映射自增列以及后续自动编号。

### C03 · P2 · 二进制数据导出成十六进制，导回时成为文本字节

MySQL `BLOB` 与 PostgreSQL `bytea` 都从 3 字节变成了 6 字节。目标字节恰好为字符串 `00ff41` 的编码。长度和内容都变化，单看成功行数无法发现。

[值转换](../internal/dbx/ops.go#L169)将二进制格式化为十六进制，[导出器](../internal/dbx/export.go#L219)按文本写出，[导入器](../internal/dbx/import.go#L923)只按普通字段及 NULL 规则处理。CSV 本身不携带类型，不能把所有看起来像十六进制的文本自动解码。

**修复与验收。** 增加明确的二进制列编码选择，预览显示解码结果或不支持的提示。覆盖 `00ff41`、空字节串、NULL、非法十六进制、普通字符串 `00ff41`。二进制列按字节比对，文本列保持原样。

### C04 · P3 · 引号内的 CRLF 在 CSV 往返后变成 LF

原 CSV 中 `L` 和 `R` 之间仍有 `0d 0a`，两个目标库都只剩 `0a`。[CSV 读取器](../internal/dbx/import.go#L365)使用 Go `encoding/csv`，该路径会规范化字段内的换行。一般文本交换可接受，逐字节比对、模板或带固定行尾的内容会受影响。

**修复与验收。** 界面明确换行规则，需要精确往返时提供保留选项或推荐经验证的替代格式。回归样本同时覆盖字段内 CRLF、LF、独立 CR 与记录分隔符，检查原始字节。

## 3. 备份与恢复

### B01 · P1 · SQLite 在无命令行工具时会备份出缺行的数据库

**真实 SQLite 文件，隔离工具探测。** 使用项目依赖的 SQLite 驱动创建临时库，连接保持打开。依次执行以下语句，让表结构进入主文件，最后的已提交行仍在 WAL。

```sql
PRAGMA journal_mode=WAL;
PRAGMA wal_autocheckpoint=0;
CREATE TABLE t(v INTEGER);
PRAGMA wal_checkpoint(TRUNCATE);
INSERT INTO t VALUES(1);
```

模拟 `sqlite3` 命令不可用，调用 Agent 的 `runBackup`。返回 `OK=true`，`verifyArchive` 为 `matched`，`checkRestoreSource` 通过。将归档解压为独立数据库重新打开，`SELECT count(*) FROM t` 在原库为 **1**，副本为 **0**。

[SQLite 备份](../internal/agent/backup.go#L1245)检测到 WAL 时发出警告，但仍[只复制主文件](../internal/agent/backup.go#L1286)。[成功标记](../internal/agent/backup.go#L1031)与归档完整性校验均无法识别漏掉的事务。[恢复前自动备份](../internal/agent/backup.go#L1546)复用此路径，因而也需覆盖。实验只打开副本，未覆盖原库。

**修复与验收。** 优先使用在线备份 API 或 `sqlite3 .backup`。无法取得一致快照就返回失败，避免计为成功恢复点。保持连接打开并继续写入，读取独立恢复库检查已提交行、事务边界与 `integrity_check`。不要用简单依次复制多个活动文件替代快照。

### B02 · P1 · PostgreSQL 全实例恢复可能把 SQL 错误当成功

**分段验证。** `database: "*"` 的[恢复命令](../internal/agent/backup.go#L1150)使用 `psql -q … -d postgres`，单库分支还有 `-v ON_ERROR_STOP=1`。用PostgreSQL 17 容器内的真实 `psql` 从**标准输入**分两行送入 `SELECT 1/0;` 和 `SELECT 'continued';`。

|参数|可见结果|进程退出|
|---|---|---|
|全实例分支的默认错误处理|报除零错误，随后仍输出 `continued`|0|
|增加 `-v ON_ERROR_STOP=1`|报除零错误，第二条未执行|非零|

[系统管道](../internal/agent/system.go#L481)只有命令失败时才将 stderr 合入错误，[恢复处理](../internal/agent/backup.go#L1591)按返回值报告成功。该组合可漏报部分失败。验证了命令生成和客户端真实退出行为，未在真实业务集群执行全实例覆盖恢复。

**修复与验收。** 全实例恢复也要可靠捕获 SQL 错误，启动时隔离用户的 psql 配置。单独处理 `pg_dumpall --clean` 中已知的当前连接库、当前角色等冲突，避免一律忽略错误。用独立实例分别回放可正常恢复的归档及中段故意失败的归档，后者须进入失败状态并指出可能已有部分语句生效。

### B03–B05 的共同实验

**真实 PostgreSQL 17。** 测的是[桌面和 CLI 的本地整库备份](../cmd/ferry/db.go#L1144)，内部使用 `Dump(Backup=true, Data=true)`。[接口约定](../internal/dbx/dump.go#L22)要求此模式完整导出。Agent 调用原生 `pg_dump` 的路径没有参与本实验。

```sql
CREATE TABLE custom(id integer GENERATED ALWAYS AS IDENTITY
  (START WITH 10 INCREMENT BY 10) PRIMARY KEY);
INSERT INTO custom DEFAULT VALUES;
CREATE TABLE ranged(id int) PARTITION BY RANGE(id);
CREATE TABLE ranged_a PARTITION OF ranged FOR VALUES FROM (1) TO (10);
INSERT INTO ranged VALUES(5);
CREATE SCHEMA onlyfunc;
CREATE FUNCTION onlyfunc.f() RETURNS int LANGUAGE sql AS 'SELECT 1';
```

备份报告 2 表、2 行，遗漏列表为空。向空白目标库调用 `ImportSQL`，共 11 条语句，失败 0 条。逐项核对结果如下。

|检查项|源库|恢复库|
|---|---|---|
|再插入一行 `custom` 返回的 id|20|11|
|`pg_class.relkind` 中的 `ranged`|`p`，分区表|`r`，普通表。行 5 仍在|
|`pg_namespace` 中名为 `onlyfunc` 的记录数|1|0，函数所在的模式缺失|

### B03 · P1 · PostgreSQL 恢复后 identity 步长回到默认值

[元数据](../internal/dbx/meta.go#L693)与[列定义](../internal/dbx/ddl.go#L464)保留了 identity 类型。[备份序列循环](../internal/dbx/dump.go#L358)跳过依附 identity 的序列，再[恢复当前值](../internal/dbx/dump.go#L417)，没有还原该序列的步长。旧行正确，后续写入才体现差异。

**修复与验收。** 随 identity 定义保存起点、步长、边界、缓存和循环属性，之后恢复当前值及 `is_called`。空表、已使用和负步长三组都要对照。该样本恢复后两次新插入应为 20、30。

### B04 · P1 · PostgreSQL 分区表恢复为普通表

[表清单](../internal/dbx/meta.go#L253)排除了子分区，但保留父表。[备份器](../internal/dbx/dump.go#L385)调用[普通建表逻辑](../internal/dbx/meta.go#L826)，读父表时又能读到子表数据，因而行数正确也会丢失分区定义和边界。原有分区维护与路由规则无法照常工作。

**修复与验收。** 优先在严格备份中拒绝不支持的结构并说明可用原生工具，已有[直迁预检](../internal/dbx/migrate_schema.go#L58)可参考。完整支持后比对 `pg_partition_tree`、边界、行数和越界插入行为，确保子分区数据只写一次。

### B05 · P1 · PostgreSQL 只有函数的模式会从整库备份消失

[备份器构造模式清单](../internal/dbx/dump.go#L321)时只遍历表和视图。[函数读取](../internal/dbx/dump.go#L373)复用这份清单，因而没有访问 `onlyfunc`，不会生成读取失败或遗漏提示。相同清单还用于枚举和序列，本次已实测的缺失对象为函数所在模式及其函数。

**修复与验收。** 整库模式应独立枚举用户模式和受支持对象，严格模式下把无法处理的对象列明并阻止成功。回放后调用 `SELECT onlyfunc.f()` 应返回 1。增加仅有枚举、仅有序列以及受模式过滤的对照。

### B06 · P2 · 重叠路径可备份成功，但原配置无法执行恢复

**隔离复现。** 一个 `paths` 项同时选取临时目录 `d` 和 `d/sub`。`runBackup` 成功，归档摘要匹配。同一项、同一份归档调用 `checkRestoreSource`，返回“恢复目录重叠”。仍可单独处理归档内容，受影响的是 Ferry 自带的恢复流程。

[配置检查](../internal/config/backup.go#L356)和[变量展开后的检查](../internal/engine/backup.go#L218)主要约束绝对路径，[打包](../internal/agent/backup.go#L1438)接受重叠目录。[恢复侧](../internal/agent/backup.go#L1649)才调用[目录关系检查](../internal/agent/backup_paths.go#L61)。

**修复与验收。** 在变量展开后和 Agent 开始打包前执行同样的规范化和冲突检测。重复项、父子目录须提前报错，`/data/a` 与 `/data/ab` 应正常备份并通过恢复预检。已有归档需给出提取指引，避免直接改清单导致路径匹配失败。

## 4. 多机回滚与静态站点

### R01 · P1 · 每批一台发布，补偿回滚却可把全部目标同时摘流

**隔离复现。** 真实 `Engine.switchAll`，四个目标 `a,b,c,d`，`batch=1`、`onFailure=rollback`、`drain.before=off`、`drain.after=on`。替代远程切换、状态、摘流命令和回滚 RPC，记录尚未恢复流量的集合。前三台回执正常，第四台模拟回执丢失。给回滚响应增加等待，全部摘流或超时后返回，模拟多台机器回滚重叠。

|阶段|观测结果|
|---|---|
|正向发布|同时摘流峰值 1|
|第四台结果未知，前三台开始补偿|同时摘流峰值 **4**|
|补偿结束|前三台已回滚且重新接流，第四台仍摘流待核实|

[失败补偿](../internal/engine/rollout.go#L1091)收集已成功的目标，[并发启动](../internal/engine/rollout.go#L1117)每台的回滚。[单台恢复](../internal/engine/rollout.go#L1185)先摘流再回滚和复核。单台保持未知目标摘流有合理性，但整个组没有为其余机器保留可服务容量。若这四台是全部后端，存在短时全不可用窗口。未使用真实负载均衡器，未测线上停机时长。

**修复与验收。** 让补偿调度考虑 `batch`、已摘流目标及最小可用数。容量不足时暂停或转人工，逐批确认健康并接流后再继续。测试同时断言全过程峰值、最终状态、失败节点不被误接流。需要覆盖回滚慢、摘流失败、恢复流量失败和取消。

### R02 · P1 · 新包中的同名文件能替换整个目录，删除受保护的配置

**Linux 隔离复现。** 静态应用使用 `siteDir`、`keep: ["conf/*.json"]`。目标存在 `conf/config.json=live`，新包含 `index.html` 及名为 `conf` 的普通文件。通过真实压缩包、校验值、[部署准备](../internal/agent/deploy.go#L709)和[发布入口](../internal/agent/deploy.go#L1174)，外部系统操作由测试替身接管。返回码 0，新版本已切换，读取配置报 `not a directory`。

[写入文件](../internal/agent/sitedir.go#L246)遇同名目录直接 `RemoveAll`，发生在[后续清理中的保留判断](../internal/agent/sitedir.go#L347)之前。首次接管可能仍有[站点备份](../internal/agent/sitedir.go#L128)，实验确认的是在用目录中文件消失。

**修复与验收。** 写入前统一预检文件和目录类型变化，检查待替换子树是否含保留项。遇到冲突应在改任何文件前拒绝，旧配置、旧入口和当前版本均保持不变。增加普通文件、链接及嵌套通配符测试。

### R03 · P2 · 站点缺少保留项时，包内默认配置没有落地

**Linux 隔离复现。** 沿用 R02，目标只有空 `conf/`，包内含 `conf/config.json=default`。发布返回 0，站点配置仍不存在。对照组在目标提前写入 `live`，同包发布后正常保留 `live`。

[使用说明](guides/deploy.md#版本切换与回滚)约定服务器缺少时使用包内文件。[网站目录同步](../internal/agent/sitedir.go#L201)遍历源目录时命中 `kept(rel)` 就跳过，未区分目标是否存在。

**修复与验收。** 区分固定不操作的面板目录和用户配置的保留规则。用户保留项存在时不覆盖，缺失时按包补齐，连续发布不覆盖用户后续更改。面板自管路径仍需保持原行为。

## 5. 本地数据目录、配置和桌面状态

### A01 · P1 · 搬迁数据目录时跳过冲突文件，随后仍清理源文件

**Windows 和 Linux 实测。** 两个临时目录分别代表当前和新位置，调用 `appdir.Move(from,to)`。以下两个冲突在一次调用中返回成功。

|相对位置|原位置|目标已有内容|调用成功后|
|---|---|---|---|
|`settings.json`|文件 `active`|文件 `stale`|目标仍为 `stale`，源文件消失|
|`projects/demo/local.json`|文件 `active2`|同名目录|目标仍为目录，源文件消失|

[桌面“搬过去”](../desktop/src/components/SettingsDialog.vue#L750)和[命令行](../cmd/ferry/main.go#L2291)均可进入此路径。[复制](../internal/appdir/migrate.go#L265)对已存在的目标直接跳过，未核对类型、内容或是否合并成功。[清理](../internal/appdir/migrate.go#L282)按顶层条目删除，也未返回删除错误。保留目的地现有文件是显式设计，风险在于未复制的源内容随后也被删掉。命令行还在 `Move` 之后才更新位置记录。

**修复与验收。** 全量预检并列出冲突。仅在类型相同、内容一致时自动复用，其他情况默认保留两份并中止。完成复制、校验和位置切换后才清理已确认条目。上述两种冲突、跨盘复制失败及位置记录写入失败都应保留可用的原数据。

### A02 · P1 · 本机设置编辑计划可校验旧项目，却写入新项目

**实测计划及写入函数。** 同一 `ferry.yaml` 先指向项目 `alpha`。在 `local.json` 缺失时生成修改 `vars.src` 为 `/work/a` 的 `PlanLocalEdit`。换成项目 `bravo` 后重新规划，两个 `File` 不同，两个 `Base` 均为 `absent`。再为 bravo 写入 `vars.src=/work/b`，执行旧计划的 `Write()`，返回成功，bravo 的值变成了 **`/work/a`**。

[计划生成](../internal/config/edit_plan.go#L223)的基准只表示本机文件内容或缺失状态。[写入](../internal/config/edit_plan.go#L110)检查旧 `p.File` 后重新加载项目，再由 [WriteLocal](../internal/config/local.go#L67)决定新落点。[AI 入口](../internal/engine/aiconfig.go#L474)和[MCP 入口](../internal/mcpserver/direct.go#L427)有重新规划及 Base 比较。两份缺失文件基准相同，以及最终规划与写入之间仍可能换项目，是两个相关窗口。未跑完整审批会话。

**修复与验收。** 将配置路径、项目名、共享配置内容版本及实际本机文件路径并入确认状态。写入前核对同一份快照，落点变化直接要求重新确认。两边文件都不存在、内容相同、第二个项目已有不同设置三种情况都不能串写。

### A03 · P2 · 切换数据目录后，旧项目列表会覆盖新目录的项目索引

**桌面状态隔离复现。** 使用真实 `state.ts` 和模拟设置后台。在 A 加载仅含 A 的列表，模拟“只改位置”切至已有项目 B 的数据目录，按界面调用 `loadSettings()`。当前项目仍为 A。此时新增 C，截获的 `FERRY_SETTINGS_VALUE.desktop.projects` 为 **`[A,C]`**，B 的索引条目消失。影响设置内的项目列表，未观察到项目 YAML 被删除。

[设置弹窗](../desktop/src/components/SettingsDialog.vue#L759)改完目录只刷新[设置对象](../desktop/src/state.ts#L26)，[项目列表和当前项](../desktop/src/state.ts#L210)独立维护。[保存项目](../desktop/src/state.ts#L225)将旧列表拼回新设置，[后台](../cmd/ferry/main.go#L2221)接收完整设置。

**修复与验收。** 切换时等待前一目录的写入完成，按新目录一次性更新设置、项目和当前项，隔离旧请求的迟到结果。A 切至 B 再新增 C，应保存 `[B,C]`，切回 A 仍仅见 A。

### A04 · P2 · Linux 上仅路径大小写不同的同名项目共用本机数据目录

**实测路径计算。** Linux 下 `ProjectPath("demo", "/srv/Foo/ferry.yaml")` 和 `ProjectPath("demo", "/srv/foo/ferry.yaml")` 返回相同结果。在大小写敏感的文件系统上可分别存在两个不同项目。

[目录键生成](../internal/appdir/appdir.go#L280)无条件将绝对路径转小写，导致两者指向同一[本机配置](../internal/config/local.go#L45)与项目存储空间。实验验证了目录相等，未触碰实际项目数据。

**修复与验收。** 按文件系统的路径语义计算键，区分大小写的卷保留原始路径。提供旧键回迁与冲突提示，避免把两个项目静默合并。回归应分别写入两个项目并确认互不影响，同时保留 Windows 既有数据可达性。

### A05 · P2 · 同大小且保留旧修改时间的配置更新会命中旧缓存

**实测。** 在固定路径把目标主机 `10.0.0.1` 修改为 `10.0.0.2`，两次写后都用 `os.Chtimes` 恢复到 Unix 时间 `1700000000`。同进程中 `config.LoadWithLocal` 读到 `.2`，[缓存读取](../internal/configcache/cache.go#L117)仍返回 `.1`。可能影响保留时间戳的同步或恢复流程，普通修改时间发生变化的保存不符合该触发条件。

[缓存命中判断](../internal/configcache/cache.go#L51)依赖大小和修改时间，近期写入保护只能覆盖时间戳较新的文件。入口包括[桌面常驻进程](../cmd/ferry/main.go#L550)与[MCP 缓存](../internal/mcpserver/cache.go#L16)。本次只读取配置，未向任何目标发起部署。

**修复与验收。** 对执行前的关键配置重新核验内容，并确保缓存存入的签名与解析内容来自同一版本。保留时间戳的同长替换、普通写入和本机设置变更均需测试。上例第二次读取必须返回 `.2`。

### A06 · P2 · 搬迁合并 known_hosts 时可能拼接两条记录或截断后续记录

**Windows 和 Linux 实测。** 使用标记行代替实际主机记录。目标为无末尾换行的 `server1`，源为 `server2\n`，合并结果为 `server1server2\n`。另用 `ok`、70,000 个 `x` 组成的一行、`after` 三行作为源，返回成功，但目标缺少 `after`，源文件已清理。

[mergeLines](../internal/appdir/migrate.go#L322)追加前未补行分隔符，扫描结束后未检查 `Scanner.Err()`。长行是合成边界条件，前例只需目标缺少最后一个换行即可触发。未使用真实 SSH 主机密钥，也未验证连接结果。

**修复与验收。** 先完整读取并检查两端错误，按记录合并，保证分隔符并原子写入。超限时须明确失败并保留源文件。重复执行不产生重复记录。

### A07 · P2 · 删除最后一个项目后，旧版项目列表会再次导入

**桌面状态隔离复现。** 给模拟旧存储保留 1 个项目。新设置为空时调用 `loadProjects`，执行一次迁移。删除最后一个项目并确认保存空数组后，再加载项目列表，旧项目再次出现并被重新保存。

[加载逻辑](../desktop/src/state.ts#L214)以数组长度为 0 作为首次迁移标志，[旧存储](../desktop/src/platform.ts#L299)中的 `projects.json` 或浏览器旧值仍可用。用户主动清空与从未迁移无法区分。

**修复与验收。** 保存迁移完成状态，成功持久化后才标记。区分设置缺失与明确空列表。覆盖迁移失败重试、删除最后一项、切换新目录与重启。

### A08 · P2 · 新增项目保存失败后，下一次无关操作仍会保存它

**桌面状态隔离复现。** 初始仅有 `orig`。模拟下一次设置写入失败，调用 `addProject(new)` 收到拒绝，但 `currentPath` 已变为 `new`，列表和 `appSettings.desktop.projects` 均有两项。随后仅调用 `selectProject(orig)`，下一份成功提交仍包含 `[orig,new]`。

[列表加载](../desktop/src/state.ts#L210)共享设置数组，[新增](../desktop/src/state.ts#L232)先原地修改再等待保存。[设置队列](../desktop/src/state.ts#L225)串行处理写入，未回退失败前的列表状态。

**修复与验收。** 在队列内从上次成功状态复制草稿，提交成功再同步显示状态。失败时保留原列表和当前项，下一次切换不应携带失败变更。再测删除失败、连续添加及执行期间切换目录。

## 6. 表格浏览与查询复现

### D01 · P2 · 大字段提前结束一页后，按固定页长翻页会跳过记录

**真实 PostgreSQL 结果与桌面代码分段验证。** 建 `big(id INT PRIMARY KEY, v TEXT)`，写入 210 行，按 id 升序，页长 200。

```sql
INSERT INTO big SELECT i, repeat('x',262144) FROM generate_series(1,210) i;
```

|请求|返回行数|首尾 id|More|
|---|---|---|---|
|`offset=0, limit=200`|128|1–128|true|
|按桌面算法发出 `offset=200, limit=200`|10|201–210|false|

[后端读取器](../internal/dbx/values.go#L98)还受[32 MiB 限制](../internal/dbx/values.go#L64)影响。[桌面可编辑表格](../desktop/src/components/db/DbTableView.vue#L177)按配置页长增加偏移。结果是按下一页浏览时跳过 **129–200 共 72 行**，数据库内数据仍在。实际调用了 `Rows` 两次，未自动点击 WebView。

**修复与验收。** 参考[只读浏览组件](../desktop/src/components/db/DbBrowseTable.vue#L135)，按实际返回数量推进并保存每页起点。排序、过滤和改变页长时重置。断言前后翻页能连续遍历 1–210，无重复、无遗漏，保留内存限制。

### D02 · P3 · 从第二页“在查询里打开”丢失 OFFSET

**分段验证。** D01 的第二次调用确实返回 201–210，但 `Result.SQL` 只有 `LIMIT 200`，没有 `OFFSET 200`。[查询构造](../internal/dbx/filter.go#L233)执行时追加偏移，[展示 SQL](../internal/dbx/filter.go#L242)单独拼接时漏掉了它。[表格按钮](../desktop/src/components/db/DbTableView.vue#L387)将原样结果传给[查询窗口](../desktop/src/components/db/DbDrawer.vue#L1820)。

**修复与验收。** 共用分页构造逻辑，保留排序、条件、参数、页长与非零偏移，去掉内部用来探测下一页的额外行。如果功能定义是打开从头查询，应明确标注。用普通小表第二页复核，避免和 D01 的字节上限混淆。

## 7. 文件传输

### F01 · P2 · 扫描后远端文件被截短，下载仍成功覆盖旧文件

**隔离复现。** SFTP 使用 `InMemHandler`，本地为真实临时文件系统。远端 `/a` 初始 1024 字节，本地同名文件内容为 `old complete`。开启覆盖，在“扫描完成”回调将远端文件截为 0 字节。`DownloadTreeWithOverwrite` 返回 `nil`，累计进度 **0/1024**，本地旧文件被替换为 0 字节。

[扫描和调度](../internal/remote/files.go#L995)未把预期大小传给单文件下载。[复制](../internal/remote/files.go#L1034)按当时读到的 EOF 结束，随后[直接替换](../internal/remote/files.go#L1049)。这是源文件变化场景，未模拟网络断流。若产品允许取最新内容，也需保证总量和用户对覆盖内容的预期一致。

**修复与验收。** 下载前后核对远端文件标识、大小、时间及实际读取字节。发现变化时保留原目标并提示重试。回归覆盖截短、增大、稳定空文件、取消和正常覆盖，确认没有残留临时文件。

### F02 · P3 · 并发传输的累计进度回调会倒退

**隔离复现。** 8 个 goroutine 各调用真实 `transfer.add` 10,000 次，每次增加 1 字节，定期让出调度。一次运行中 80,000 次回调出现 5,542 次下降，例如 `79536 → 79522`。具体次数随调度改变，未把它作为现场发生频率。

[计数器](../internal/remote/files.go#L556)先原子递增，再取锁发送先前保存的值。较小的值可能更晚拿到锁。[文件面板](../desktop/src/components/FilePanel.vue#L1015)直接采用事件中的进度。该现象属于事件顺序异常，竞态检测通过仍可能发生。

**修复与验收。** 在同一串行区间内产生并发布新累计值，或持锁时读取最新值。并发测试逐次断言 `done` 单调不减，最后等于总量，同时验证失败和取消分支。

## 8. 自检、证据边界与后续验收

|范围|本轮命令或入口|结果|
|---|---|---|
|Go 格式及静态检查|`gofmt -l internal cmd scripts`、`go vet ./...`|格式列表为空，vet 通过|
|Go 全仓单测|`go test -count=1 ./...`|通过|
|Go 竞态检测 · Windows|`go test -race -count=1 ./...`|默认链接的测试进程启动失败，退出码 `0xc0000139`，该次无法用于判断竞态|
|Go 竞态检测 · 外部链接|`go test -race -ldflags='-linkmode=external' -count=1 ./...`|按项目既有方式复跑全仓，通过|
|桌面前端 · `desktop/`|`npx vitest run`、`npx vue-tsc --noEmit`|104 个测试文件、668 个测试通过，类型检查通过|
|桌面 Rust · `desktop/src-tauri/`|`cargo test --lib --locked`|21 个测试通过|
|[数据库迁移 E2E](../test/e2e/database-migration.sh)|Git Bash 执行 `test/e2e/database-migration.sh`|`TestPostgresReviewE2E` 与 `TestDatabaseMigrationE2E` 通过，含 MySQL 8.4 高速及回退、MariaDB 11.4 和 PostgreSQL 17|
|专项实验|Go overlay、Linux 测试二进制、临时 Vitest、隔离数据库与真实 psql|结果按编号列于上文，不计入现有用例总数|

**验证范围。** 这次重点检查数据迁移、失败后的实际状态及恢复能力。未运行完整 `test/e2e/run-all.sh`、生产环境发布、真实四机负载均衡、全实例破坏性恢复或完整桌面 WebView 自动化。没有据此断言其他模块无缺陷。实测使用临时路径、合成数据与隔离容器，无需业务连接及真实项目凭据。

**建议的回归顺序**

1. 先让 M01、M02、C01、A01、A02 的失败案例逐一断言原数据保持不变。高风险操作首次写入之前应完成条件校验。
2. 为 B01–B06 建立隔离恢复测试。验证读回值、对象集合、下一次写入与工具退出状态，避免只检查文件存在、行数或摘要。
3. 以全过程断言覆盖 R01–R03。持续记录仍在服务的机器数与网站目录内容，尤其要看中间状态。
4. 把 A03–A08、M03–M04、C02–C04、D01–D02、F01–F02 转成有明确期望的常驻测试。对产品语义尚可选择的项目先明确界面承诺，再固定测试预期。
