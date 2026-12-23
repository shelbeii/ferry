package dbx

import (
	"context"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/secret"
)

func TestAuditAIWriteDefinerExplainAndNestedDollarQuotes(t *testing.T) {
	// 1. DEFINER = CURRENT_USER/*x*/() 和带空格反引号标识必须拦截（EVENT 禁止、TRIGGER 标高危）
	for _, sqlText := range []string{
		"CREATE DEFINER = CURRENT_USER/*x*/() EVENT e1 ON SCHEDULE EVERY 1 HOUR DO SELECT 1",
		"CREATE DEFINER = `a b`@`localhost` EVENT e2 ON SCHEDULE EVERY 1 HOUR DO SELECT 1",
	} {
		if err := CheckAIWriteStmts(MySQL, "app", []string{sqlText}); err == nil {
			t.Fatalf("应拦截 DEFINER EVENT 语句：%s", sqlText)
		}
	}
	for _, sqlText := range []string{
		"CREATE DEFINER = CURRENT_USER/*x*/() TRIGGER t1 BEFORE INSERT ON users FOR EACH ROW SET NEW.x = 1",
		"CREATE DEFINER = `a b`@`localhost` TRIGGER t2 BEFORE INSERT ON users FOR EACH ROW SET NEW.x = 1",
	} {
		if d := Dangers(MySQL, []string{sqlText}, true); len(d) == 0 {
			t.Fatalf("DEFINER TRIGGER 应被 Dangers 标为高危：%s", sqlText)
		}
	}

	// 2. EXPLAIN(ANALYZE) DELETE 无空格写法必须触发 Dangers 高危告警
	if d := Dangers(Postgres, []string{"EXPLAIN(ANALYZE) DELETE FROM users"}, false); len(d) == 0 {
		t.Fatalf("EXPLAIN(ANALYZE) DELETE 应被 Dangers 标为高危")
	}

	// 3. 超过 2 层嵌套 dollar-quote 仍应剥离内部注释以命中危险操作
	nested := "DO $a$ BEGIN EXECUTE $b$ SELECT $c$ /* inner */ DROP TABLE users $c$ $b$; END $a$"
	cleaned := aiSQLText(Postgres, nested)
	if strings.Contains(cleaned, "inner") {
		t.Fatalf("3 层嵌套 dollar-quote 内注释未被剥离：%s", cleaned)
	}
}

func TestAuditDDLPGCreateRejectsInvalidIndexMethodEvenWithDef(t *testing.T) {
	d := Design{
		Name: "items",
		Columns: []ColumnDef{
			{Name: "id", Type: "bigint"},
		},
		PrimaryKey: []string{"id"},
		Indexes: []IndexDef{
			{Name: "idx_bad", Columns: []string{"id"}, Method: "btree; DROP TABLE items--", Def: "CREATE INDEX idx_bad ON items(id)"},
		},
	}
	if _, err := DesignSQL(Postgres, "app", d, nil); err == nil {
		t.Fatalf("即使 IndexDef.Def 非空，非法 Method 也必须被拦截")
	}
}

func TestAuditRedisBigChecksDuplicateOptionsAndKeyNamedLimit(t *testing.T) {
	ctx := context.Background()
	// 1. 重复 COUNT 绕过：第一个合法、第二个超大必须拒绝
	if err := aiRedisTooBig(ctx, nil, []string{"SCAN", "0", "COUNT", "10", "COUNT", "999999"}); err == nil {
		t.Fatalf("SCAN 重复 COUNT 超限必须被拦截")
	}
	// 2. 重复 LIMIT 绕过：第一个合法、第二个超大必须拒绝
	if err := aiRedisTooBig(ctx, nil, []string{"ZRANGEBYSCORE", "z", "0", "100", "LIMIT", "0", "10", "LIMIT", "0", "999999"}); err == nil {
		t.Fatalf("ZRANGEBYSCORE 重复 LIMIT 超限必须被拦截")
	}
	// 3. key 名字恰好叫 COUNT / LIMIT 时不应误解析为选项
	if err := aiRedisTooBig(ctx, nil, []string{"HSCAN", "COUNT", "0", "COUNT", "100"}); err != nil {
		t.Fatalf("键名恰好为 COUNT 的合法 HSCAN 不应误报：%v", err)
	}
}

func TestAuditR2PGQuoteContinueClickHouseDDLAndRedisBypasses(t *testing.T) {
	// 1. PostgreSQL E'...' 跨行续接字面量 + 嵌套注释同步绕过（单语句零审批读文件 / 创建不受信语言函数）
	pgReadBypass := "SELECT E'a'\n'\\'' -- ''/*\nUNION SELECT pg_read_file($$/etc/passwd$$) -- '"
	if err := CheckAIQuery(Postgres, "app", pgReadBypass); err == nil {
		t.Fatalf("PG E'...' 跨行续接绕过 pg_read_file 必须被拦截")
	}
	pgLangBypass := "CREATE FUNCTION f() RETURNS text AS E'pass#'\n'\\'' -- ''/*\nLANGUAGE plpython3u -- '"
	if err := CheckAIWriteStmts(Postgres, "app", []string{pgLangBypass}); err == nil {
		t.Fatalf("PG E'...' 跨行续接绕过 LANGUAGE plpython3u 必须被拦截")
	}
	if IsReadOnly(Postgres, "USE otherdb") {
		t.Fatal("PostgreSQL 不应放行 USE 为只读语句")
	}

	// 2. TRUSTED/PROCEDURAL LANGUAGE、CREATE OR REPLACE DATABASE、双反引号 DEFINER、INTO OUTFILE
	for _, tc := range []struct {
		kind string
		sql  string
	}{
		{Postgres, "CREATE TRUSTED PROCEDURAL LANGUAGE plperl"},
		{MySQL, "CREATE OR REPLACE DATABASE app2"},
		{MySQL, "CREATE DEFINER = `a``b`@`localhost` EVENT e3 ON SCHEDULE EVERY 1 HOUR DO SELECT 1"},
	} {
		if err := CheckAIWriteStmts(tc.kind, "app", []string{tc.sql}); err == nil {
			t.Fatalf("%s 应拒绝危险写语句：%s", tc.kind, tc.sql)
		}
	}
	if err := CheckAIQuery(MySQL, "app", "SELECT 1 INTO OUTFILE '/tmp/x'"); err == nil {
		t.Fatal("MySQL SELECT ... INTO OUTFILE 必须被 CheckAIQuery 拒绝")
	}

	// 3. ClickHouse 无等号 ENGINE SQLite(...) 与外部表函数 sqlite(...)
	if err := CheckAIWriteStmts(ClickHouse, "app", []string{"CREATE TABLE t (x Int32) ENGINE SQLite('/etc/passwd', 't')"}); err == nil {
		t.Fatal("ClickHouse 无等号 ENGINE SQLite(...) 必须被拒绝")
	}
	if err := CheckAIQuery(ClickHouse, "app", "SELECT * FROM sqlite('/tmp/a.db', 'users')"); err == nil {
		t.Fatal("ClickHouse sqlite() 表函数必须被拒绝")
	}

	// 4. DDL 顶层逗号注入必须被 validDDLClause 拦截
	if validDDLClause(MySQL, "0, DROP COLUMN secret", false) {
		t.Fatal("validDDLClause 必须拒绝顶层逗号注入")
	}
	if !validDDLClause(MySQL, "coalesce(a, b)", false) {
		t.Fatal("validDDLClause 应允许括号内的正常函数逗号")
	}

	// 5. Redis RESTORE-ASKING、MATCH count / GET limit 伪装、XREAD、SRANDMEMBER 超限
	if _, err := CheckAIRedisWrite("RESTORE-ASKING k 0 payload"); err == nil {
		t.Fatal("RESTORE-ASKING 必须被 CheckAIRedisWrite 拦截")
	}
	ctx := context.Background()
	if err := aiRedisTooBig(ctx, nil, []string{"SORT_RO", "k", "GET", "limit", "GET", "0", "LIMIT", "0", "999999"}); err == nil {
		t.Fatal("SORT_RO GET limit 后的超大 LIMIT 必须被拦截")
	}
	if err := aiRedisTooBig(ctx, nil, []string{"SCAN", "0", "MATCH", "count", "COUNT", "999999"}); err == nil {
		t.Fatal("SCAN MATCH count 后的超大 COUNT 必须被拦截")
	}
	if err := aiRedisTooBig(ctx, nil, []string{"XREAD", "COUNT", "999999", "STREAMS", "s1", "0"}); err == nil {
		t.Fatal("XREAD 超大 COUNT 必须被拦截")
	}
	if err := aiRedisTooBig(ctx, nil, []string{"SRANDMEMBER", "s1", "-999999"}); err == nil {
		t.Fatal("SRANDMEMBER 负超大计数必须被拦截")
	}
}

func TestAuditR3CRCommentsDELCommentsPGEscapesDefinerAndClickHouse(t *testing.T) {
	// 1. PG / Kingbase / SQL Server 裸 \r 终止 -- 行注释（单语句与多语句拆分）
	if err := CheckAIQuery(Postgres, "app", "SELECT 1 --\r UNION SELECT pg_read_file('/etc/passwd')"); err == nil {
		t.Fatal("PG 裸 CR 终止 -- 注释绕过 pg_read_file 必须被拦截")
	}
	if err := CheckAIQuery(SQLServer, "app", "SELECT 1 --\r UNION SELECT name FROM sys.sql_logins"); err == nil {
		t.Fatal("SQL Server 裸 CR 终止 -- 注释绕过 sys.sql_logins 必须被拦截")
	}
	if _, err := CheckAIWrite(Postgres, "app", "EXPLAIN --\r ANALYZE DELETE FROM users"); err == nil {
		t.Fatal("PG EXPLAIN --\\r ANALYZE DELETE 必须被拦截")
	}
	if d := Dangers(Postgres, []string{"WITH c AS (SELECT 1) --\r DELETE FROM users"}, false); len(d) == 0 {
		t.Fatal("PG WITH ... --\\r DELETE 必须被 Dangers 标为高危")
	}
	if stmts := Split(Postgres, "UPDATE t SET a=1 --\r; DROP TABLE users"); len(stmts) != 2 {
		t.Fatalf("PG --\\r; 必须拆成 2 条语句，实际 %d: %#v", len(stmts), stmts)
	}

	// 2. MySQL --\x7f (DEL) 注释失同步
	if err := CheckAIQuery(MySQL, "app", "SELECT 1 --\x7f/*\n INTO OUTFILE '/tmp/pwn' -- */"); err == nil {
		t.Fatal("MySQL --\\x7f/* 绕过 INTO OUTFILE 必须被拦截")
	}
	if _, err := CheckAIWrite(MySQL, "app", "CREATE --\x7f/*\n USER evil IDENTIFIED BY 'x' -- */"); err == nil {
		t.Fatal("MySQL --\\x7f/* 绕过 CREATE USER 必须被拦截")
	}

	// 3. PG E'...' \n / \t / \x50 反转义不得拼成字母破坏关键字边界
	for _, sqlText := range []string{
		`CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS E'BEGIN\nCOPY (SELECT 1) TO\nPROGRAM ''id'';\nEND'`,
		`CREATE FUNCTION f() RETURNS text LANGUAGE plpgsql AS E'BEGIN RETURN\tpg_read_file(''/etc/passwd''); END'`,
		`CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS E'BEGIN COPY (SELECT 1) TO \x50ROGRAM ''id''; END'`,
	} {
		if _, err := CheckAIWrite(Postgres, "app", sqlText); err == nil {
			t.Fatalf("PG E'...' 转义绕过必须被拦截：%s", sqlText)
		}
	}

	// 4. MySQL DEFINER 无尾随空格写法（CURRENT_USER()EVENT / `a b`@`c d`EVENT / CURRENT_USER()TRIGGER）
	for _, sqlText := range []string{
		"CREATE DEFINER=CURRENT_USER()EVENT e ON SCHEDULE EVERY 1 HOUR DO SELECT 1",
		"CREATE DEFINER=`a b`@`c d`EVENT e ON SCHEDULE EVERY 1 HOUR DO SELECT 1",
	} {
		if _, err := CheckAIWrite(MySQL, "app", sqlText); err == nil {
			t.Fatalf("MySQL 无空格 DEFINER EVENT 必须被拦截：%s", sqlText)
		}
	}
	if d := Dangers(MySQL, []string{"CREATE DEFINER=CURRENT_USER()TRIGGER t BEFORE INSERT ON u FOR EACH ROW SET NEW.a=1"}, true); len(d) == 0 {
		t.Fatal("MySQL 无空格 DEFINER TRIGGER 必须标为高危")
	}

	// 5. ClickHouse 十六进制反斜杠标识与 merge('system',...) 拦截 + 合法含 engine 列名/表名语句不误杀
	if err := CheckAIQuery(ClickHouse, "app", "SELECT * FROM `\\x73ystem`.`users`"); err == nil {
		t.Fatal("ClickHouse \\x73ystem 标识绕过必须被拦截")
	}
	if err := CheckAIQuery(ClickHouse, "app", "SELECT * FROM merge('system', '^users$')"); err == nil {
		t.Fatal("ClickHouse merge('system', ...) 必须被拦截")
	}
	for _, okSQL := range []string{
		"CREATE TABLE t (id Int32, engine String) ENGINE = MergeTree ORDER BY engine",
		"ALTER TABLE t ADD COLUMN engine String",
		"DROP TABLE engine",
	} {
		if !clickHouseLocalEngineOK(okSQL) {
			t.Fatalf("合法 ClickHouse 含 engine 标识语句不应被 clickHouseLocalEngineOK 误拒：%s", okSQL)
		}
	}
}

func TestAuditR4SQLLexerGuardsAndManagerInvalidate(t *testing.T) {
	// 1. SQLite -- 行注释仅遇 \n 结束（遇裸 \r 不结束），防止 Dangers 与 CheckAIQuery 绕过
	if d := Dangers(SQLite, []string{"DELETE FROM users -- \rWHERE id = 1"}, false); len(d) == 0 {
		t.Fatal("SQLite `DELETE FROM users -- \\rWHERE id = 1` 实际无 WHERE 条件，必须标为高危")
	}
	if err := CheckAIQuery(SQLite, "main", "SELECT 1 -- \r/*\nUNION SELECT load_extension('evil') -- \r*/"); err == nil {
		t.Fatal("SQLite -- \\r/* 注释失同步绕过 load_extension 必须被拦截")
	}

	// 2. ClickHouse 与 Dameng 的 // 单行注释支持（阻止 // /* 注释失同步）
	if err := CheckAIQuery(ClickHouse, "default", "SELECT 1 // /*\nUNION ALL SELECT * FROM url('http://127.0.0.1/', 'Raw') // */"); err == nil {
		t.Fatal("ClickHouse // /* 注释失同步绕过 url() 必须被拦截")
	}
	if err := CheckAIQuery(Dameng, "APP", "SELECT 1 // /*\nUNION SELECT USERNAME FROM DBA_USERS // */"); err == nil {
		t.Fatal("Dameng // /* 注释失同步绕过 DBA_USERS 必须被拦截")
	}
	if stmts := Split(ClickHouse, "SELECT 1 // comment; not split\n; SELECT 2"); len(stmts) != 2 {
		t.Fatalf("ClickHouse // 注释里的分号不应拆分语句，实际 %d: %#v", len(stmts), stmts)
	}

	// 3. PG E'...'：\X 不是十六进制转义、跨行 quotecontinue 逐段解码、解码后递归查 U&"..."
	if got := unquotePGEscapeString(`E'\X27'`); got != "X27" {
		t.Fatalf("PG E'\\X27' 应按字面 X27 解码，实际 %q", got)
	}
	if got := unquotePGEscapeString("E'\\x2'\n'7'"); got != "\x027" {
		t.Fatalf("PG quotecontinue 必须逐段解码防止 \\x2 + 7 合并为单引号，实际 %q", got)
	}
	if _, err := CheckAIWrite(Postgres, "app", `CREATE FUNCTION f() RETURNS text LANGUAGE plpgsql AS E'BEGIN PERFORM U\x26"pg\\005fread_file"(''/etc/passwd''); END;'`); err == nil {
		t.Fatal("PG E'...' 内部编码的 U&\"pg\\005fread_file\" 必须被 hasPGUnicodeEscape 拦截")
	}
	if err := CheckAIQuery(Postgres, "app", `SELECT $$U&"pg\005fsleep"(5)$$`); err == nil {
		t.Fatal("PG 美元引号内的 U&\"...\" 必须被拦截")
	}

	// 4. MySQL 单引号反斜杠反转义与 DEFINER 双引号反斜杠
	if err := CheckAIQuery(MySQL, "app", `SELECT 'SELECT 1 INTO\nOUTFILE ''/tmp/pwn'''`); err == nil {
		t.Fatal("MySQL 单引号内 INTO\\nOUTFILE 必须被反转义后拦截")
	}
	if _, err := CheckAIWrite(MySQL, "app", `CREATE DEFINER = "a\" b" EVENT ev ON SCHEDULE EVERY 1 HOUR DO SELECT 1`); err == nil {
		t.Fatal("MySQL DEFINER 双引号内含转义引号的 CREATE EVENT 必须被拦截")
	}

	// 5. ClickHouse 表名/源表名绕过 clickHouseLocalEngineOK、loop()/azure*() 拦截、合法 VIEW/PRIMARY KEY engine 放行
	for _, badSQL := range []string{
		"CREATE TABLE index ENGINE = Distributed(cluster, db, tbl)",
		"CREATE TABLE engine ENGINE = Distributed(cluster, db, tbl)",
		"CREATE TABLE t AS db.view ENGINE = KeeperMap('k')",
		"CREATE TABLE t AS db.by ENGINE = KeeperMap('k')",
		"CREATE MATERIALIZED VIEW mv ENGINE = KeeperMap('k') AS SELECT 1",
		"CREATE TABLE t ENGINE SQLite('/etc/passwd', 'u')",
	} {
		if _, err := CheckAIWrite(ClickHouse, "app", badSQL); err == nil {
			t.Fatalf("ClickHouse 非本地表引擎绕过必须被拦截：%s", badSQL)
		}
	}
	for _, badQuery := range []string{
		"SELECT * FROM loop(system, users)",
		"SELECT * FROM azureBlobStorage('https://acct.blob.core.windows.net/c/f')",
		"SELECT * FROM dataLakeCatalog('http://127.0.0.1:8181')",
	} {
		if err := CheckAIQuery(ClickHouse, "app", badQuery); err == nil {
			t.Fatalf("ClickHouse 外部表函数必须被拦截：%s", badQuery)
		}
	}
	for _, goodSQL := range []string{
		"CREATE TABLE t (id UInt64, engine String) ENGINE = MergeTree() PRIMARY KEY engine ORDER BY id",
		"CREATE VIEW v AS SELECT 1 + engine FROM t",
		"CREATE TABLE engine (id UInt64) ENGINE = MergeTree() ORDER BY id",
	} {
		if _, err := CheckAIWrite(ClickHouse, "app", goodSQL); err != nil {
			t.Fatalf("合法 ClickHouse 语句不应被误拦：%s -> %v", goodSQL, err)
		}
	}

	// 6. Manager.InvalidateAll 清除缓存但不中断活跃查询（users > 0 仅 retire，release 后才 close），且推进 gen 阻止并发回填
	mgr := &Manager{clients: map[string]*Client{}, keep: true}
	busy := &Client{Conn: Conn{ID: "busy", Kind: MySQL}, users: 1}
	idle := &Client{Conn: Conn{ID: "idle", Kind: MySQL}, users: 0}
	mgr.clients["busy"] = busy
	mgr.clients["idle"] = idle
	genBefore := mgr.gen
	mgr.InvalidateAll()
	if mgr.gen <= genBefore {
		t.Fatal("InvalidateAll 必须递增 gen 代次")
	}
	if len(mgr.Opened()) != 0 {
		t.Fatalf("InvalidateAll 后缓存应清空，实际：%v", mgr.Opened())
	}
	if !idle.closed {
		t.Fatal("空闲连接应在 InvalidateAll 时立即关闭")
	}
	if busy.closed || !busy.stale {
		t.Fatalf("活跃连接在 InvalidateAll 时只能 retire 不得硬关闭：closed=%v stale=%v", busy.closed, busy.stale)
	}
	mgr.releaser(busy)()
	if !busy.closed {
		t.Fatal("活跃连接在最后一次 release 后必须自动关闭")
	}
}

func TestAuditR5PGQuoteContinueIdentMaskCTEDMLAndCacheGen(t *testing.T) {
	// 1. P0-12: PostgreSQL 普通 '...' 跨行续串 <xq>{quotecontinue} 不得拆分关键字或 U&"..."
	for _, badPG := range []string{
		"CREATE FUNCTION f() RETURNS int LANGUAGE 'plpy'\n'thon3u' AS $$ import os $$",
		"CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS 'BEGIN EXECUTE ''COPY (SELECT 1) TO PRO'\n'GRAM ''''id''''''; END;'",
		"CREATE FUNCTION f() RETURNS text LANGUAGE plpgsql AS 'BEGIN RETURN pg_'\n'read_file(''/etc/passwd''); END;'",
		"CREATE FUNCTION f() RETURNS text LANGUAGE plpgsql AS 'BEGIN RETURN U'\n'&\"pg\\005fread_file\"(''/etc/passwd''); END;'",
	} {
		if _, err := CheckAIWrite(Postgres, "app", badPG); err == nil {
			t.Fatalf("PG 普通单引号跨行续串绕过必须被拦截：%s", badPG)
		}
	}

	// 2. P1-20: stmtFlat 必须屏蔽 tokIdentQuote，阻断 "where" / `where` / [where] 绕过无 WHERE 高危告警，且不误伤合法语句
	for _, tc := range []struct {
		kind string
		sql  string
	}{
		{Postgres, `DELETE FROM users AS "where"`},
		{Postgres, `UPDATE users AS "where" SET a = 1`},
		{Postgres, `WITH c AS (SELECT 1) DELETE FROM users AS "where"`},
		{MySQL, `UPDATE users SET note = "where"`},
		{MySQL, "UPDATE users AS `where` SET a = 1"},
		{SQLServer, `DELETE FROM [where]`},
		{SQLite, `UPDATE users SET [where] = 1`},
	} {
		if d := Dangers(tc.kind, []string{tc.sql}, false); len(d) == 0 {
			t.Fatalf("%s 引号标识/双引号字符串伪造 WHERE 必须触发高危告警：%s", tc.kind, tc.sql)
		}
	}
	if err := CheckAIQuery(MySQL, "shop", `SELECT "into" AS word FROM users`); err != nil {
		t.Fatalf("MySQL 双引号字符串 \"into\" 不应误报 SELECT INTO：%v", err)
	}
	if err := CheckAIQuery(Postgres, "app", `SELECT "into" FROM users`); err != nil {
		t.Fatalf("PG 引号列名 \"into\" 不应误报 SELECT INTO：%v", err)
	}
	if err := CheckAIQuery(MySQL, "shop", `EXPLAIN SELECT "analyze" FROM users`); err != nil {
		t.Fatalf("EXPLAIN SELECT \"analyze\" 不应误报 EXPLAIN ANALYZE：%v", err)
	}
	if queryWrite(Postgres, `WITH c AS (SELECT "update" FROM t) SELECT * FROM c`) {
		t.Fatal("纯只读 WITH SELECT \"update\" 不应被判为写语句")
	}

	// 3. P1-20: cteDMLDanger 不误报标准 CTE Upsert / FOR UPDATE，但仍拦截真实无 WHERE DELETE/UPDATE
	for _, tc := range []struct {
		kind string
		sql  string
	}{
		{Postgres, `WITH src AS (SELECT id, name FROM staging) INSERT INTO users (id, name) SELECT id, name FROM src ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name`},
		{MySQL, `WITH src AS (SELECT id, name FROM staging) INSERT INTO users (id, name) SELECT id, name FROM src ON DUPLICATE KEY UPDATE name = VALUES(name)`},
		{Postgres, `WITH c AS (SELECT id FROM users WHERE id = 1) SELECT * FROM c FOR UPDATE`},
	} {
		if d := Dangers(tc.kind, []string{tc.sql}, true); len(d) != 0 {
			t.Fatalf("合法 CTE Upsert / FOR UPDATE 不应误报整表覆写高危：%s -> %v", tc.sql, d)
		}
	}
	if d := Dangers(Postgres, []string{`WITH c AS (SELECT id FROM t FOR UPDATE) DELETE FROM users`}, false); len(d) == 0 {
		t.Fatal("WITH 内含 FOR UPDATE 后跟无 WHERE DELETE 必须仍被拦为高危")
	}

	// 4. P1-31: OpenCached 对未保存密码且无软件密码的连接，envPassword == "" 不得复用临时密码缓存；Close(id) 与 CloseByCredential 必递增 gen
	mgr := &Manager{clients: map[string]*Client{}, keep: true}
	cTmp := &Conn{ID: "tmp1", Kind: MySQL, Host: "127.0.0.1", Port: 3306, SavePassword: false}
	mgr.clients["tmp1"] = &Client{Conn: *cTmp, connKey: cTmp.ApprovalKey(), password: "temp-secret"}
	if _, _, ok := mgr.OpenCached(cTmp, ""); ok {
		t.Fatal("SavePassword=false 的临时密码缓存不得在 envPassword 为空时被 OpenCached 免密复用")
	}
	if _, rel, ok := mgr.OpenCached(cTmp, "temp-secret"); !ok {
		t.Fatal("传入匹配 envPassword 时 OpenCached 应正常复用")
	} else {
		rel()
	}
	g0 := mgr.gen
	mgr.Close("tmp1")
	if mgr.gen <= g0 {
		t.Fatal("Close(id) 必须递增 gen 阻止并发 Open 回填")
	}
	g1 := mgr.gen
	mgr.CloseByCredential("software:mysql@127.0.0.1:22")
	if mgr.gen <= g1 {
		t.Fatal("CloseByCredential(software:...) 必须递增 gen")
	}
	if got := secret.SessionEnv("db:my-prod-1"); got != PasswordEnv("my-prod-1") {
		t.Fatalf("secret.SessionEnv(db:...) 必须与 dbx.PasswordEnv 对齐：got=%q want=%q", got, PasswordEnv("my-prod-1"))
	}
	if got := secret.SessionEnv("db:my-prod-1:ai"); got != "" {
		t.Fatalf("AI 子账号凭据不应映射到主连接会话环境变量：%q", got)
	}
}
