package dbx

import (
	"context"
	"math"
	"strings"
	"testing"
)

func TestBatch3SQLLexerAndAIBypassBlocking(t *testing.T) {
	// P0-09: PG 嵌套块注释与 E'...' 转义串多语句走私
	nestedSmuggle := `SELECT 1 /* /* */ ' */ ; COMMIT; DROP TABLE users; -- '`
	if stmts := Split(Postgres, nestedSmuggle); len(stmts) < 2 {
		t.Fatalf("PG 嵌套注释走私必须被拆成多条语句，实际：%#v", stmts)
	}
	if err := CheckAIQuery(Postgres, "app", nestedSmuggle); err == nil {
		t.Fatal("PG 嵌套注释走私必须被 CheckAIQuery 拒绝")
	}

	escapeSmuggle := `SELECT E'\'' ; COMMIT; DROP TABLE users; -- '`
	if stmts := Split(Postgres, escapeSmuggle); len(stmts) < 2 {
		t.Fatalf("PG E'...' 转义串走私必须被拆成多条语句，实际：%#v", stmts)
	}
	if err := CheckAIQuery(Postgres, "app", escapeSmuggle); err == nil {
		t.Fatal("PG E'...' 走私必须被 CheckAIQuery 拒绝")
	}

	// P0-10: EstimateRows / stripComments 必须识别美元引号，不能破坏 $a$/*$a$
	dollarSmuggle := "UPDATE t SET a = $a$/*$a$ || $b$*/$a$ ; COMMIT; DROP TABLE t; -- $b$"
	stripped := stripAllComments(Postgres, dollarSmuggle)
	if !strings.Contains(stripped, "$a$/*$a$") {
		t.Fatalf("stripAllComments 不得剥离美元引号内部的 /*：%q", stripped)
	}
	if got := Split(Postgres, stripped); len(got) != 1 {
		t.Fatalf("合法美元引号拼接剥离注释后应仍为 1 条语句：%#v", got)
	}

	// P0-11: /*x*/ 内联注释不能绕过 aiBanned 与 checkAdapterAISQL
	commentBypasses := []struct{ kind, db, sql string }{
		{MySQL, "shop", "SELECT LOAD_FILE/*x*/('/etc/passwd')"},
		{MySQL, "shop", "SELECT * FROM mysql/*x*/.user"},
		{MySQL, "shop", "SELECT * FROM t FOR/*x*/ UPDATE"},
		{Postgres, "app", "SELECT pg_read_file/*x*/('/etc/passwd')"},
		{Postgres, "app", "SELECT pg_terminate_backend/*x*/(123)"},
		{Kingbase, "app", "SELECT sys_sleep/*x*/(10)"},
		{ClickHouse, "app", "SELECT * FROM url/*x*/('http://127.0.0.1/')"},
	}
	for _, c := range commentBypasses {
		if err := CheckAIQuery(c.kind, c.db, c.sql); err == nil {
			t.Errorf("%s (%s) /*x*/ 绕过未被拦截", c.sql, c.kind)
		}
	}

	// P0-12: MySQL --1、MariaDB /*M!...*/、PG $$/*$$ + /*x*/
	p012Cases := []struct{ kind, db, sql string }{
		{MySQL, "shop", "SELECT 1+--1 INTO OUTFILE '/tmp/pwn'"},
		{MySQL, "shop", "SELECT 1 /*M! INTO OUTFILE '/tmp/pwn' */"},
		{MySQL, "shop", "SELECT 1 /*m!100300 INTO OUTFILE '/tmp/pwn' */"},
		{MySQL, "shop", "SELECT 1 /*t! INTO OUTFILE '/tmp/pwn' */"},
	}
	for _, c := range p012Cases {
		if err := CheckAIQuery(c.kind, c.db, c.sql); err == nil {
			t.Errorf("%s 应该被 CheckAIQuery 拒绝", c.sql)
		}
	}
	writeBypasses := []struct{ kind, db, sql string }{
		{MySQL, "shop", "DROP /*M! DATABASE */ shop"},
		{MySQL, "shop", "SELECT 1+--1 INTO/*x*/OUTFILE '/tmp/pwn'"},
		{Postgres, "app", "CREATE FUNCTION f() RETURNS int AS $$/*$$ LANGUAGE/*x*/plpython3u"},
		// P1-20: EXPLAIN ANALYZE 写入在改动模式被禁
		{Postgres, "app", "EXPLAIN ANALYZE DELETE FROM users"},
		// P3-14: ClickHouse 非本地表引擎必须走白名单被拦
		{ClickHouse, "app", "CREATE TABLE t (x Int32) ENGINE = SQLite('/etc/passwd', 't')"},
		{ClickHouse, "app", "CREATE TABLE t (x Int32) ENGINE = Kafka('127.0.0.1:9092', 't', 'g', 'JSON')"},
		{ClickHouse, "app", "CREATE TABLE t (x Int32) ENGINE = MaterializedMySQL('127.0.0.1:3306', 'db', 'u', 'p')"},
	}
	for _, c := range writeBypasses {
		if _, err := CheckAIWrite(c.kind, c.db, c.sql); err == nil {
			t.Errorf("%s (%s) 应该被 CheckAIWrite 拒绝", c.sql, c.kind)
		}
	}
	// ClickHouse 合法本地表引擎放行
	if _, err := CheckAIWrite(ClickHouse, "app", "CREATE TABLE t (id UInt64) ENGINE = MergeTree() ORDER BY id"); err != nil {
		t.Fatalf("ClickHouse MergeTree 本地建表应允许：%v", err)
	}
}

func TestBatch3DangersAndExplainAndRedis(t *testing.T) {
	// P1-20: 美元引号内单引号不破坏 stmtFlat；T-SQL/MySQL 多表 CTE DELETE 触发无 WHERE 告警
	if got := AIWriteDanger(Postgres, []string{"WITH x AS (SELECT $$'$$) DELETE FROM users"}); !strings.Contains(got, "DELETE 没写 WHERE") {
		t.Fatalf("美元引号单引号绕过未被 Dangers 检出：%q", got)
	}
	if got := AIWriteDanger(MySQL, []string{"WITH c AS (SELECT 1) DELETE u FROM users u"}); !strings.Contains(got, "DELETE 没写 WHERE") {
		t.Fatalf("MySQL 多表 CTE DELETE 未被 Dangers 检出：%q", got)
	}
	if got := AIWriteDanger(Postgres, []string{"EXPLAIN ANALYZE DELETE FROM users"}); !strings.Contains(got, "DELETE 没写 WHERE") {
		t.Fatalf("EXPLAIN ANALYZE DELETE 未被 Dangers 检出：%q", got)
	}

	// P2-22: AIExec 对 Redis 必须先校验 AI/AIWrite 权限
	redisCl := &Client{Conn: Conn{Kind: Redis, AI: false, AIWrite: false}}
	if _, err := redisCl.AIExec(context.Background(), "0", []string{"SET k v"}); err != ErrAIWriteNotAllowed {
		t.Fatalf("未开启 AIWrite 的 Redis 必须拒绝 AIExec：%v", err)
	}
	if _, err := redisCl.AIRedisExec(context.Background(), "0", []string{"SET k v"}); err != ErrAIWriteNotAllowed {
		t.Fatalf("未开启 AIWrite 的 Redis 必须拒绝 AIRedisExec：%v", err)
	}

	// P3-13: Explain 拒绝 MySQL 可执行指令与 SQL Server
	myCl := &Client{Conn: Conn{Kind: MySQL}}
	if _, err := myCl.Explain(context.Background(), "shop", "SELECT /*M! ANALYZE */ 1"); err == nil {
		t.Fatal("Explain 必须拒绝 MariaDB 可执行注释")
	}
	msCl := &Client{Conn: Conn{Kind: SQLServer}}
	if _, err := msCl.Explain(context.Background(), "master", "SELECT 1"); err == nil {
		t.Fatal("Explain 应对 SQL Server 返回明确错误而不是拼非法 EXPLAIN")
	}

	// P3-14: Redis RESTORE / MEMORY PURGE / LATENCY RESET / COPY REPLACE / 数值 LIMIT
	for _, cmd := range []string{"RESTORE k 0 payload", "MEMORY PURGE", "LATENCY RESET"} {
		if _, err := CheckAIRedisWrite(cmd); err == nil {
			t.Errorf("Redis %q 应被禁止", cmd)
		}
	}
	if got := AIRedisDanger([]string{"COPY a b REPLACE"}); !strings.Contains(got, "COPY REPLACE") {
		t.Fatalf("COPY REPLACE 应标为危险：%q", got)
	}
	if err := aiRedisTooBig(context.Background(), nil, []string{"ZRANGEBYSCORE", "k", "-inf", "+inf", "LIMIT", "0", "-1"}); err == nil {
		t.Fatal("LIMIT 0 -1 必须被拒绝")
	}
	if err := aiRedisTooBig(context.Background(), nil, []string{"XRANGE", "s", "-", "+", "COUNT", "999999"}); err == nil {
		t.Fatal("超大 COUNT 必须被拒绝")
	}
}

func TestBatch3MetadataExportDDLAndPreview(t *testing.T) {
	// P1-18 & P2-28: PG UNIQUE 约束 + pg_get_indexdef + 双引号反转义
	if got := unquotePGIdent(`"a""b"`); got != `a"b` {
		t.Fatalf("unquotePGIdent 错误：%q", got)
	}
	ti := &TableInfo{
		Schema:  "public",
		Name:    "users",
		Columns: []ColumnInfo{{Name: "id", Type: "bigint"}, {Name: "email", Type: "text"}},
		Indexes: []IndexInfo{
			{Name: "users_email_key", Unique: true, Method: "btree（约束 users_email_key）", Columns: []string{"email"}},
			{Name: "idx_email_desc", Method: "btree", Columns: []string{"email"}, rawDef: `CREATE INDEX idx_email_desc ON public.users USING btree (email DESC NULLS LAST)`},
		},
	}
	ddl := pgDDL(ti, []string{`CONSTRAINT "users_email_key" UNIQUE (email)`})
	if !strings.Contains(ddl, `CONSTRAINT "users_email_key" UNIQUE (email)`) {
		t.Fatalf("pgDDL 丢失 UNIQUE 约束：%s", ddl)
	}
	if !strings.Contains(ddl, "DESC NULLS LAST") {
		t.Fatalf("pgDDL 丢失 pg_get_indexdef 排序选项：%s", ddl)
	}

	// P1-23: PG 非有限浮点引号包裹 & ClickHouse Literal 反斜杠转义
	if got := exportText(math.NaN(), "float8", true, Postgres); got != "'NaN'" {
		t.Fatalf("NaN 应加引号：%q", got)
	}
	if got := exportText(math.Inf(1), "float8", true, Postgres); got != "'Infinity'" {
		t.Fatalf("+Inf 应为 'Infinity'：%q", got)
	}
	if got := exportText(math.Inf(-1), "float8", true, Postgres); got != "'-Infinity'" {
		t.Fatalf("-Inf 应为 '-Infinity'：%q", got)
	}
	if got := Literal(ClickHouse, `a\b'c`); got != `'a\\b''c'` {
		t.Fatalf("ClickHouse Literal 未转义反斜杠：%q", got)
	}

	// P2-21: DesignSQL / OpSQL 子句注入阻断
	badDrop, err := OpSQL(Postgres, "app", "public", "drop-function", []string{"f", ") CASCADE, other("})
	if err == nil {
		t.Fatalf("drop-function 括号逃逸应被拒绝：%v", badDrop)
	}
	if _, err := OpSQL(MySQL, "app", "", "create-db", []string{"d", "utf8mb4\nDROP"}); err == nil {
		t.Fatal("create-db 含换行字符集应被拒绝")
	}
	badDef := "1; DROP TABLE x"
	if _, err := DesignSQL(MySQL, "app", Design{
		Name:    "t",
		Columns: []ColumnDef{{Name: "id", Type: "int", Default: &badDef}},
	}, nil); err == nil {
		t.Fatal("DesignSQL Default 含分号应被拒绝")
	}

	// P2-29: Stmt.Preview 跳过引号内 ? / $1，WhereSQL 拒绝原始 WHERE 混入未加引号占位符
	previewMy := Stmt{SQL: "SELECT '?' AS q, * FROM t WHERE id = ?", Args: []any{"42"}}.Preview(MySQL)
	if previewMy != "SELECT '?' AS q, * FROM t WHERE id = '42'" {
		t.Fatalf("MySQL Preview 误替换引号内 ?：%q", previewMy)
	}
	previewPG := Stmt{SQL: "SELECT '$1' AS s, * FROM t WHERE id = $1", Args: []any{"42"}}.Preview(Postgres)
	if previewPG != "SELECT '$1' AS s, * FROM t WHERE id = '42'" {
		t.Fatalf("PG Preview 误替换引号内 $1：%q", previewPG)
	}
	if _, _, err := WhereSQL(MySQL, "note = ?", []Filter{{Col: "id", Op: "=", Value: "1"}}); err == nil {
		t.Fatal("MySQL WhereSQL 应拒绝 raw WHERE 中的未加引号 ? 与 Filters 混用")
	}
}
