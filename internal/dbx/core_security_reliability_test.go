package dbx

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
	"github.com/redis/go-redis/v9"
)

// ============================================================================
// B023: KingbaseES / Dameng Oracle Q-quote 词法解析与 AI 安全护栏回归测试
// ============================================================================

func TestB023_OracleQQuoteLexingAndAIGuardrails(t *testing.T) {
	// 1. 核心触发用例：分号拆分必须拆为 2 条语句，危险检测与 AI 查询/修改全部拦截
	smuggle := "SELECT q'[x' ]'; DROP TABLE users; --'"
	for _, kind := range []string{Kingbase, Dameng} {
		stmts := Split(kind, smuggle)
		if len(stmts) != 2 {
			t.Fatalf("%s Split(%q) = %#v, want 2 statements", kind, smuggle, stmts)
		}
		if stmts[0] != "SELECT q'[x' ]'" || stmts[1] != "DROP TABLE users" {
			t.Fatalf("%s Split unexpected parts: %#v", kind, stmts)
		}
		if dangers := Dangers(kind, stmts, false); len(dangers) == 0 || !strings.Contains(dangers[0], "删掉表") {
			t.Fatalf("%s Dangers 未检出 DROP TABLE：%v", kind, dangers)
		}
		if err := CheckAIQuery(kind, "test", smuggle); err == nil {
			t.Fatalf("%s CheckAIQuery 应拒绝 %q", kind, smuggle)
		}
		if _, err := CheckAIWrite(kind, "test", smuggle); err == nil {
			t.Fatalf("%s CheckAIWrite 应拒绝 %q", kind, smuggle)
		}
	}

	// 2. 块注释失同步绕过用例：/* 被关在 q'[a'/*]' 内，后续 UNION SELECT sys_read_file 完整暴露
	commentBypass := "SELECT q'[a'/*]' UNION SELECT sys_read_file('/etc/passwd') -- */ 'x'"
	flat := aiSQLText(Kingbase, commentBypass)
	if !strings.Contains(flat, "PG_READ_FILE") {
		t.Fatalf("aiSQLText 未暴露 q-quote 后的 sys_read_file：%q", flat)
	}
	if err := CheckAIQuery(Kingbase, "test", commentBypass); err == nil {
		t.Fatal("Kingbase CheckAIQuery 应拦截 Q-quote 块注释失同步绕过")
	}
	if _, err := CheckAIWrite(Kingbase, "test", commentBypass); err == nil {
		t.Fatal("Kingbase CheckAIWrite 应拦截 Q-quote 块注释失同步绕过")
	}

	// 3. 覆盖全部配对定界符与任意单字符定界符、大写 Q'、nq'/NQ'、空字面量与未闭合检测
	splitCases := []struct {
		sql  string
		want []string
	}{
		{"SELECT q'[a;b]'", []string{"SELECT q'[a;b]'"}},
		{"SELECT Q'(a;b)'", []string{"SELECT Q'(a;b)'"}},
		{"SELECT q'{a;b}'", []string{"SELECT q'{a;b}'"}},
		{"SELECT Q'<a;b>'", []string{"SELECT Q'<a;b>'"}},
		{"SELECT q'!a' ; b!'", []string{"SELECT q'!a' ; b!'"}},
		{"SELECT nq'[a;b]'; SELECT 2", []string{"SELECT nq'[a;b]'", "SELECT 2"}},
		{"SELECT NQ'!x'!; DROP TABLE t", []string{"SELECT NQ'!x'!; DROP TABLE t"}}, // 未闭合吞到末尾
		{"SELECT NQ'!x'!'; DROP TABLE t", []string{"SELECT NQ'!x'!'", "DROP TABLE t"}},
		{"SELECT q'[]'; SELECT 1", []string{"SELECT q'[]'", "SELECT 1"}},
	}
	for _, tc := range splitCases {
		got := Split(Kingbase, tc.sql)
		if len(got) != len(tc.want) {
			t.Errorf("Split(Kingbase, %q) = %#v, want %#v", tc.sql, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("Split(Kingbase, %q)[%d] = %q, want %q", tc.sql, i, got[i], tc.want[i])
			}
		}
	}

	// 4. 未闭合 Q-quote 必须被 hasUnterminatedSQL 检出
	if !hasUnterminatedSQL(Kingbase, "SELECT q'[abc'") {
		t.Fatal("未闭合 q'[abc' 应判为 Unterminated")
	}
	if hasUnterminatedSQL(Kingbase, "SELECT q'[abc]'") {
		t.Fatal("合法闭合 q'[abc]' 不应判为 Unterminated")
	}

	// 5. FirstWord 不得将 Q-quote 误判为关键字 Q / NQ
	if fw := FirstWord(Kingbase, "q'[select]'"); fw != "" {
		t.Fatalf("FirstWord(Kingbase, q'[select]') = %q, want empty", fw)
	}
	if fw := FirstWord(Dameng, "nq'!abc!'"); fw != "" {
		t.Fatalf("FirstWord(Dameng, nq'!abc!') = %q, want empty", fw)
	}
	// 普通以 Q/N 开头的词不受影响
	if fw := FirstWord(Kingbase, "SELECT 1"); fw != "SELECT" {
		t.Fatalf("FirstWord(Kingbase, SELECT 1) = %q", fw)
	}
	// 紧跟在词字符后面的 q' 不是 Q-quote（如 aq'...'）
	toks := lexSQL(Kingbase, "SELECT aq'[x]'")
	for _, tok := range toks {
		if tok.QQuote {
			t.Fatalf("aq'[x]' 不应识别为 Q-quote：%#v", toks)
		}
	}

	// 6. 单条顶层 Q-quote 在 AI 路径纵深拒绝（防 Oracle/PG 双模式词法差异）；
	// 例程体内的 Q-quote 同样拒绝，而普通单引号数据字符串（如 'Q''s Coffee'）允许放行（R39）。
	for _, q := range []string{
		"SELECT q'[hello]'",
		"SELECT Q'!hello!'",
		"SELECT nq'(hello)'",
	} {
		if err := CheckAIQuery(Kingbase, "test", q); err == nil {
			t.Errorf("CheckAIQuery(Kingbase, %q) 应拒绝 Q-quote", q)
		}
		if err := CheckAIQuery(Dameng, "DM", q); err == nil {
			t.Errorf("CheckAIQuery(Dameng, %q) 应拒绝 Q-quote", q)
		}
	}
	for _, routineQ := range []string{
		"CREATE FUNCTION f() RETURNS text LANGUAGE sql AS $$ SELECT q'[x]' $$",
		"CREATE FUNCTION f() RETURNS text LANGUAGE sql AS 'SELECT q''[x]'''",
	} {
		lex := inspectTopLevelSQL(Kingbase, routineQ)
		err := checkAIRoutineBody(Kingbase, routineQ, lex.tokens, stmtFlatFromTokens(lex.tokens), aiSQLTextFromTokens(Kingbase, lex.tokens, 0))
		if err == nil || !strings.Contains(err.Error(), "q'…'") {
			t.Errorf("checkAIRoutineBody(Kingbase, %q) 应拒绝例程体 Q-quote，实际 err=%v", routineQ, err)
		}
	}
	// 普通单引号查询在 Kingbase / Dameng 下仍正常放行
	if err := CheckAIQuery(Kingbase, "test", "SELECT 'hello' FROM users WHERE id = 1"); err != nil {
		t.Fatalf("Kingbase 常规单引号查询误报：%v", err)
	}
	if err := CheckAIQuery(Dameng, "DM", "SELECT 'hello' FROM DUAL"); err != nil {
		t.Fatalf("Dameng 常规单引号查询误报：%v", err)
	}
}

// ============================================================================
// B024: 只读 TiDB 导出与可写 SQLite 会话导出只读校验回归测试
// ============================================================================

func TestB024_ReadOnlyTiDBAndSQLiteSessionExportGuard(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	// 1. 只读 TiDB 导出必须拦截 EXPLAIN ANALYZE DELETE、带 DML 的 WITH 及会话变量
	tidbRO := &Client{
		Conn:    Conn{Kind: MySQL, ReadOnly: true, Database: "app"},
		Version: "8.0.11-TiDB-v7.5.0",
	}
	for _, q := range []string{
		"EXPLAIN ANALYZE DELETE FROM users WHERE id = 1",
		"EXPLAIN ANALYZE UPDATE users SET name = 'x'",
		"WITH c AS (SELECT 1) DELETE FROM users",
		"SELECT @x := 1",
		"SELECT /*+ MAX_EXECUTION_TIME(0) */ * FROM users",
	} {
		if _, err := tidbRO.Export(ctx, "app", ExportOptions{Format: "csv", Query: q, Out: filepath.Join(dir, "tidb.csv")}, nil); err == nil {
			t.Fatalf("只读 TiDB Export 应拒绝 %q", q)
		}
	}

	// 2. 可写 SQLite 携带活跃会话导出：拦截 WITH ... DELETE / 写 PRAGMA，同时允许同会话临时表导出且不破坏后续写入
	dbPath := filepath.Join(dir, "b024.sqlite")
	rawDB, err := sqlitedriver.Open(sqliteURI(dbPath, "rwc"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT); INSERT INTO users VALUES (1, 'alice'), (2, 'bob');`); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	m := &Manager{}
	cl, rel, err := m.Open(ctx, &Conn{ID: "b024-sq", Kind: SQLite, File: dbPath}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		rel()
		m.Close("b024-sq")
	}()

	rs, err := cl.Query(ctx, "main", "CREATE TEMP TABLE tmp_e(v TEXT); INSERT INTO tmp_e VALUES ('ok'); SELECT v FROM tmp_e;", QueryOptions{Session: "tab1"})
	if err != nil {
		t.Fatal(err)
	}
	rev := rs[len(rs)-1].SessionRev
	if rev == 0 {
		t.Fatal("预期获得有效 SessionRev")
	}

	for _, badQ := range []string{
		"WITH c AS (SELECT 1) DELETE FROM users",
		"WITH c AS (SELECT 1) UPDATE users SET name = 'pwned'",
		"WITH c AS (SELECT 1) INSERT INTO users VALUES (3, 'x')",
		"PRAGMA user_version = 9",
	} {
		if _, err := cl.Export(ctx, "main", ExportOptions{
			Format:     "csv",
			Query:      badQ,
			Session:    "tab1",
			SessionRev: rev,
			Out:        filepath.Join(dir, "bad.csv"),
		}, nil); err == nil {
			t.Fatalf("可写 SQLite 会话 Export 应拒绝 %q", badQ)
		}
	}

	// 验证 users 表完好无损
	cnt, err := cl.Count(ctx, "main", "", "users", BrowseOptions{})
	if err != nil || cnt != 2 {
		t.Fatalf("users 表数据不应被改动：cnt=%d err=%v", cnt, err)
	}

	// 合法同会话临时表导出应成功
	okCSV := filepath.Join(dir, "ok.csv")
	if _, err := cl.Export(ctx, "main", ExportOptions{
		Format:     "csv",
		Query:      "SELECT v FROM tmp_e",
		Session:    "tab1",
		SessionRev: rev,
		Out:        okCSV,
	}, nil); err != nil {
		t.Fatalf("同会话临时表合法导出失败：%v", err)
	}
	raw, _ := os.ReadFile(okCSV)
	if !strings.Contains(string(raw), "ok") {
		t.Fatalf("导出内容不符：%q", raw)
	}

	// 导出后同会话 authorizer 必须已恢复 sqliteWritable，后续写入仍正常
	if _, err := cl.Query(ctx, "main", "INSERT INTO tmp_e VALUES ('after-export');", QueryOptions{Session: "tab1"}); err != nil {
		t.Fatalf("导出后同会话应恢复可写权限：%v", err)
	}
}

// ============================================================================
// B025: SQL Server scanSQLServer ALTER 批次无分号走私防护回归测试
// ============================================================================

func TestB025_SQLServerAlterSmugglingBlocked(t *testing.T) {
	smuggled := []string{
		"ALTER TABLE dbo.t CHECK CONSTRAINT ALL ALTER AUTHORIZATION ON SCHEMA::dbo TO [lowpriv]",
		"ALTER TABLE dbo.t CHECK CONSTRAINT ALL DROP USER [app_user]",
		"ALTER TABLE dbo.t CHECK CONSTRAINT ALL DROP SCHEMA [dbo]",
		"ALTER TABLE dbo.t CHECK CONSTRAINT ALL DROP ROLE [db_owner]",
		"ALTER TABLE dbo.t CHECK CONSTRAINT ALL DROP LOGIN [sa]",
		"ALTER TABLE dbo.t CHECK CONSTRAINT ALL DROP PROCEDURE [dbo].[p]",
		"ALTER TABLE dbo.t CHECK CONSTRAINT ALL DROP TRIGGER [dbo].[tg]",
		"ALTER TABLE dbo.t CHECK CONSTRAINT ALL DROP TABLE dbo.other",
		"ALTER TABLE dbo.t NOCHECK CONSTRAINT ALL DROP USER [app_user]",
		"ALTER TABLE dbo.t REBUILD DROP USER [app_user]",
		"ALTER INDEX ix ON dbo.t REBUILD DROP USER [app_user]",
		"ALTER INDEX ix ON dbo.t REBUILD ALTER AUTHORIZATION ON SCHEMA::dbo TO [lowpriv]",
		"ALTER VIEW dbo.v AS SELECT 1 DROP USER [app_user]",
		"ALTER TABLE dbo.t ALTER AUTHORIZATION ON SCHEMA::dbo TO [lowpriv]",
		"ALTER TABLE dbo.t DROP USER [app_user]",
		"ALTER TABLE dbo.t ADD SIGNATURE TO OBJECT::dbo.p BY CERTIFICATE c",
		"ALTER TABLE dbo.t WITH NOCHECK DROP USER [app_user]",
		"ALTER TABLE dbo.t ADD c INT DROP USER [app_user]",
		"ALTER TABLE dbo.t DROP COLUMN c1 DROP USER [app_user]",
		"ALTER TABLE dbo.t ALTER COLUMN c1 INT ALTER AUTHORIZATION ON SCHEMA::dbo TO [lowpriv]",
	}
	for _, sqlText := range smuggled {
		if _, err := scanSQLServer(sqlText, true); err == nil {
			t.Errorf("scanSQLServer(write=true) 应拦截走私语句：%q", sqlText)
		}
		if _, err := CheckAIWrite(SQLServer, "app", sqlText); err == nil {
			t.Errorf("CheckAIWrite(SQLServer) 应拦截走私语句：%q", sqlText)
		}
	}

	// 合法 SQL Server ALTER 语句必须继续放行
	valid := []string{
		"ALTER TABLE dbo.t ADD added INT",
		"ALTER TABLE [test schema].[a]]b] ADD [col] NVARCHAR(50)",
		"ALTER TABLE [mydb].[dbo].[t] WITH NOCHECK ADD CONSTRAINT fk FOREIGN KEY (uid) REFERENCES dbo.u (id)",
		"ALTER TABLE dbo.t DROP COLUMN old_col",
		"ALTER TABLE dbo.t DROP CONSTRAINT fk_1",
		"ALTER TABLE dbo.t ALTER COLUMN name NVARCHAR(100) NOT NULL",
		"ALTER TABLE dbo.t CHECK CONSTRAINT ALL",
		"ALTER INDEX ix_t ON dbo.t REBUILD",
		"ALTER VIEW dbo.v AS SELECT 1 AS id",
	}
	for _, sqlText := range valid {
		if _, err := CheckAIWrite(SQLServer, "app", sqlText); err != nil {
			t.Errorf("CheckAIWrite(SQLServer) 不应误拦合法语句 %q：%v", sqlText, err)
		}
	}

	// Dangers 对 ALTER AUTHORIZATION 标红
	if d := AIWriteDanger(SQLServer, []string{"ALTER AUTHORIZATION ON SCHEMA::dbo TO [lowpriv]"}); !strings.Contains(d, "所有者") {
		t.Fatalf("AIWriteDanger 未标记 ALTER AUTHORIZATION：%q", d)
	}
}

// ============================================================================
// B026: PostgreSQL / MySQL 例程体内禁控 DDL / 权限 / 角色 / 扩展 / 动态 EXECUTE 拦截
// ============================================================================

func TestB026_AIWriteRoutineBodyPrivilegeAndDDLGuard(t *testing.T) {
	blocked := []struct {
		kind string
		sql  string
	}{
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN ALTER ROLE app WITH SUPERUSER; CREATE EXTENSION plpython3u; GRANT ALL PRIVILEGES ON SCHEMA public TO app; END $$; SELECT pwn();"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN ALTER ROLE app WITH SUPERUSER; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN CREATE EXTENSION plpython3u; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN DROP SCHEMA public CASCADE; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN CREATE DATABASE hacked; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN GRANT ALL PRIVILEGES ON SCHEMA public TO app; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN REVOKE ALL ON TABLE users FROM app; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN SET ROLE postgres; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN SET SESSION AUTHORIZATION postgres; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN RESET ROLE; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN LOAD '/tmp/evil.so'; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN EXECUTE 'ALT' || 'ER ROLE app WITH SUPERUSER'; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN DO $x$ BEGIN PERFORM 1; END $x$; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN REASSIGN OWNED BY app TO postgres; END $$"},
		{Postgres, "CREATE PROCEDURE pwn() LANGUAGE plpgsql AS $$ BEGIN ALTER SYSTEM SET shared_preload_libraries = 'x'; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE sql AS 'GRANT ALL ON TABLE users TO app'"},
		{MySQL, "CREATE PROCEDURE pwn() BEGIN GRANT ALL ON *.* TO 'u'@'%'; END"},
		{MySQL, "CREATE PROCEDURE pwn() BEGIN CREATE USER 'x'@'%' IDENTIFIED BY 'p'; END"},
	}
	for _, tc := range blocked {
		if _, err := CheckAIWrite(tc.kind, "app", tc.sql); err == nil {
			t.Errorf("%s CheckAIWrite 应拦截例程体越权语句：%s", tc.kind, tc.sql)
		}
	}

	// 严禁误伤常见合法 DDL 与例程定义
	allowed := []struct {
		kind string
		sql  string
	}{
		{Postgres, `ALTER TABLE "public"."t" ALTER COLUMN "b" DROP DEFAULT`},
		{MySQL, "ALTER TABLE orders DROP FOREIGN KEY fk_uid"},
		{Postgres, "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $$ SELECT 1 $$"},
		{Postgres, "CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS $$ BEGIN INSERT INTO t VALUES (1) ON CONFLICT DO NOTHING; END $$"},
		{Postgres, "CREATE TRIGGER tg AFTER INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.fn()"},
	}
	for _, tc := range allowed {
		if _, err := CheckAIWrite(tc.kind, "app", tc.sql); err != nil {
			t.Errorf("%s CheckAIWrite 不应误伤合法语句 %q：%v", tc.kind, tc.sql, err)
		}
	}
}

// ============================================================================
// 通用轻量级 mock database/sql/driver（供 B027 / B035 / B040 / B042 确定性单测复用）
// ============================================================================

type mockDriver struct {
	mu      sync.Mutex
	nextID  int
	onOpen  func(id int) *mockConn
	openCnt int
}

type mockConn struct {
	id         int
	dead       bool
	txStatus   byte
	execFn     func(ctx context.Context, c *mockConn, query string) (driver.Result, error)
	queryFn    func(ctx context.Context, c *mockConn, query string) (driver.Rows, error)
	beginTxFn  func(ctx context.Context, c *mockConn, opts driver.TxOptions) (driver.Tx, error)
	closeFn    func(c *mockConn)
	onRollback func()
	onCommit   func()
}

func (d *mockDriver) Open(string) (driver.Conn, error) {
	d.mu.Lock()
	d.nextID++
	d.openCnt++
	id := d.nextID
	fn := d.onOpen
	d.mu.Unlock()
	if fn != nil {
		return fn(id), nil
	}
	return &mockConn{id: id}, nil
}

func (d *mockDriver) OpenConnector(string) (driver.Connector, error) {
	return mockConnector{d: d}, nil
}

type mockConnector struct{ d *mockDriver }

func (mc mockConnector) Connect(context.Context) (driver.Conn, error) { return mc.d.Open("") }
func (mc mockConnector) Driver() driver.Driver                        { return mc.d }

func (c *mockConn) PgTxStatus() byte                    { return c.txStatus }
func (c *mockConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *mockConn) Close() error {
	if c.closeFn != nil {
		c.closeFn(c)
	}
	return nil
}
func (c *mockConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *mockConn) Ping(context.Context) error {
	if c.dead {
		return driver.ErrBadConn
	}
	return nil
}
func (c *mockConn) ResetSession(context.Context) error {
	if c.dead {
		return driver.ErrBadConn
	}
	return nil
}
func (c *mockConn) IsValid() bool { return !c.dead }
func (c *mockConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.dead {
		return nil, driver.ErrBadConn
	}
	if c.beginTxFn != nil {
		return c.beginTxFn(ctx, c, opts)
	}
	return &mockTx{c: c}, nil
}

func (c *mockConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if c.dead {
		return nil, driver.ErrBadConn
	}
	if c.execFn != nil {
		return c.execFn(ctx, c, query)
	}
	return driver.RowsAffected(0), nil
}

func (c *mockConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.dead {
		return nil, driver.ErrBadConn
	}
	if c.queryFn != nil {
		return c.queryFn(ctx, c, query)
	}
	return &mockRows{}, nil
}

type mockTx struct{ c *mockConn }

func (tx *mockTx) Commit() error {
	if tx.c.onCommit != nil {
		tx.c.onCommit()
	}
	return nil
}

func (tx *mockTx) Rollback() error {
	if tx.c.onRollback != nil {
		tx.c.onRollback()
	}
	return nil
}

type mockRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *mockRows) Columns() []string { return r.cols }
func (r *mockRows) Close() error      { return nil }
func (r *mockRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

// ============================================================================
// B027: MySQL 修改例程/触发器失败或取消时用独立 ctx 与健康连接恢复原对象
// ============================================================================

func TestB027_MySQLRoutineAndTriggerRollbackOnCancelAndDeadConn(t *testing.T) {
	for _, kindTest := range []string{"routine", "trigger", "trigger-definer-fallback"} {
		t.Run(kindTest, func(t *testing.T) {
			const origRoutine = "CREATE DEFINER=`admin`@`%` PROCEDURE `p_old`() SELECT 1"
			const origTrigger = "CREATE DEFINER=`admin`@`%` TRIGGER `tg_old` AFTER INSERT ON `t` FOR EACH ROW SET @x = 1"

			var mu sync.Mutex
			var restoreConnID int
			var restoreHadDeadline bool
			var restoreCtxLive bool
			var restoredSQL string
			var droppedConnID int

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			drv := &mockDriver{
				onOpen: func(id int) *mockConn {
					return &mockConn{
						id: id,
						queryFn: func(_ context.Context, _ *mockConn, q string) (driver.Rows, error) {
							switch {
							case strings.HasPrefix(q, "SHOW CREATE PROCEDURE"):
								return &mockRows{
									cols: []string{"Procedure", "sql_mode", "Create Procedure"},
									data: [][]driver.Value{{"p_old", "", origRoutine}},
								}, nil
							case strings.HasPrefix(q, "SHOW CREATE TRIGGER"):
								return &mockRows{
									cols: []string{"Trigger", "sql_mode", "SQL Original Statement"},
									data: [][]driver.Value{{"tg_old", "", origTrigger}},
								}, nil
							case strings.Contains(q, "CONNECTION_ID()"):
								return &mockRows{cols: []string{"id"}, data: [][]driver.Value{{int64(77)}}}, nil
							}
							return &mockRows{}, nil
						},
						execFn: func(ectx context.Context, mc *mockConn, q string) (driver.Result, error) {
							mu.Lock()
							defer mu.Unlock()
							switch {
							case strings.HasPrefix(q, "DROP PROCEDURE"), strings.HasPrefix(q, "DROP TRIGGER"):
								droppedConnID = mc.id
								return driver.RowsAffected(0), nil
							case strings.Contains(q, "p_new"), strings.Contains(q, "tg_new"):
								// 模拟等待 MDL 期间用户取消请求且原连接被驱动作废
								cancel()
								mc.dead = true
								return nil, context.Canceled
							case strings.Contains(q, "p_old"), strings.Contains(q, "tg_old"):
								if kindTest == "trigger-definer-fallback" && strings.Contains(q, "DEFINER=") {
									return nil, errors.New("Access denied; you need SUPER privilege")
								}
								restoreConnID = mc.id
								_, restoreHadDeadline = ectx.Deadline()
								restoreCtxLive = ectx.Err() == nil
								restoredSQL = q
								return driver.RowsAffected(0), nil
							}
							return driver.RowsAffected(0), nil
						},
					}
				},
			}
			db := sql.OpenDB(mockConnector{d: drv})
			defer db.Close()
			ctrlDB := sql.OpenDB(mockConnector{d: &mockDriver{}})
			defer ctrlDB.Close()

			cl := &Client{
				Conn: Conn{Kind: MySQL, Database: "shop"},
				dbs: map[string]*sql.DB{
					"shop":                                 db,
					fmt.Sprintf("shop\x00%d", roleControl): ctrlDB,
				},
			}

			var err error
			if kindTest == "routine" {
				err = cl.SaveRoutine(ctx, "shop", &RoutineRef{Name: "p_old", Type: "procedure"}, "CREATE PROCEDURE `p_new`() SELECT 2")
			} else {
				err = cl.SaveTrigger(ctx, "shop", &TriggerRef{Name: "tg_old"}, "CREATE TRIGGER `tg_new` AFTER INSERT ON `t` FOR EACH ROW SET @x = 2")
			}
			if err == nil {
				t.Fatal("CREATE 失败后必须返回错误")
			}
			if !strings.Contains(err.Error(), "还在") {
				t.Fatalf("应成功恢复原对象并提示还在，实际错误：%v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if restoreConnID == 0 || restoreConnID == droppedConnID {
				t.Fatalf("恢复应走新健康连接，droppedConn=%d restoreConn=%d", droppedConnID, restoreConnID)
			}
			if !restoreCtxLive || !restoreHadDeadline {
				t.Fatalf("恢复应使用未取消且带超时的独立 ctx：live=%v hasDeadline=%v", restoreCtxLive, restoreHadDeadline)
			}
			if kindTest == "trigger-definer-fallback" && strings.Contains(restoredSQL, "DEFINER=") {
				t.Fatalf("DEFINER 权限失败后应回退剥离 DEFINER 重建：%q", restoredSQL)
			}
		})
	}
}

// ============================================================================
// B028: Manager.Open 在并发 m.gen 变化的两条路径下均保留 expiredSessions 墓碑
// ============================================================================

type blockingTunnel struct {
	entered chan struct{}
	proceed chan struct{}
	once    sync.Once
}

func (bt *blockingTunnel) Dial(context.Context, string) (net.Conn, error) {
	return nil, errors.New("unused")
}
func (bt *blockingTunnel) Alive() bool { return true }
func (bt *blockingTunnel) Close()      {}
func (bt *blockingTunnel) ContainerAddr(context.Context, string, int) (string, error) {
	return "", nil
}
func (bt *blockingTunnel) FetchSQLiteSnapshot(_ context.Context, src, dst string) error {
	bt.once.Do(func() {
		close(bt.entered)
		<-bt.proceed
	})
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o600)
}

func TestB028_ManagerOpenPreservesExpiredSessionsAcrossGenChange(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "b028.sqlite")
	rawDB, err := sqlitedriver.Open(sqliteURI(dbPath, "rwc"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE orders(id INT); INSERT INTO orders VALUES (1);`); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	// 场景 A：connect() 执行期间发生 m.Close("other") 导致 m.gen++（第二处 m.gen != entryGen 分支）
	// 场景 B：在 m.opening["conn-a"] 等待期间发生 m.InvalidateAll() 导致 m.gen++（第一处 m.gen != entryGen 分支）
	t.Run("during_connect_and_while_waiting_opening", func(t *testing.T) {
		m := &Manager{
			clients:         map[string]*Client{},
			expiredSessions: map[string]map[string]bool{"conn-a": {"tab1": true}},
			keep:            true,
		}
		bt := &blockingTunnel{entered: make(chan struct{}), proceed: make(chan struct{})}
		connA := &Conn{ID: "conn-a", Kind: SQLite, File: dbPath, Via: &Via{Config: "-", Target: "-"}}
		openFn := func(*Via) (Tunnel, error) { return bt, nil }

		type res struct {
			cl  *Client
			rel func()
			err error
		}
		ch1 := make(chan res, 1)
		go func() {
			cl, rel, err := m.Open(ctx, connA, "", openFn)
			ch1 <- res{cl, rel, err}
		}()

		// 等 goroutine 1 进入 connect()
		<-bt.entered

		// 启动 goroutine 2，让它卡在 m.opening["conn-a"] 上
		ch2 := make(chan res, 1)
		go func() {
			cl, rel, err := m.Open(ctx, connA, "", openFn)
			ch2 <- res{cl, rel, err}
		}()

		// 确定性等待直到 goroutine 2 拿到 entryGen（先推进一个 unrelated Close 前确认 opening 已挂起）
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			m.mu.Lock()
			hasOpening := m.opening["conn-a"] != nil
			m.mu.Unlock()
			if hasOpening {
				break
			}
			time.Sleep(time.Millisecond)
		}
		// 让 goroutine 2 进入 select(<-ch) 后触发无关连接的 Close("conn-b")，递增 m.gen 但保留 conn-a 墓碑
		time.Sleep(15 * time.Millisecond)
		m.Close("conn-b")

		// 放行 connect()
		close(bt.proceed)

		r1 := <-ch1
		if r1.err != nil {
			t.Fatalf("goroutine 1 Open 失败：%v", r1.err)
		}
		defer r1.rel()

		r2 := <-ch2
		if r2.err != nil {
			t.Fatalf("goroutine 2 Open 失败：%v", r2.err)
		}
		defer r2.rel()

		// 两条路径返回的临时 Client 都必须持有 tab1 墓碑并拒绝会话复用
		for idx, cl := range []*Client{r1.cl, r2.cl} {
			if _, _, _, _, err := cl.acquireSessionRef(ctx, "tab1", "main"); !errors.Is(err, errSessionExpired) {
				t.Fatalf("路径 #%d 返回的临时 Client 丢失了 expiredSessions 墓碑：err=%v", idx+1, err)
			}
		}

		// m.expiredSessions["conn-a"]["tab1"] 仍须保留给后续入缓存的新 Client
		m.mu.Lock()
		stillMarked := m.expiredSessions["conn-a"]["tab1"]
		m.mu.Unlock()
		if !stillMarked {
			t.Fatal("临时 Client 不应删除 m.expiredSessions[conn-a] 墓碑")
		}
	})
}

// ============================================================================
// B034: SaveRoutine / SaveTrigger 单语句强校验回归测试（SQLite + Postgres/Kingbase）
// ============================================================================

func TestB034_SaveRoutineAndSaveTriggerSingleStatement(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "b034.sqlite")
	rawDB, err := sqlitedriver.Open(sqliteURI(dbPath, "rwc"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
		CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT, updated INTEGER DEFAULT 0);
		CREATE TABLE logs (msg TEXT);
		INSERT INTO items (id, name) VALUES (1, 'keep');
		CREATE TRIGGER trg_existing AFTER INSERT ON items BEGIN INSERT INTO logs VALUES ('init'); END;
	`); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	m := &Manager{}
	cl, rel, err := m.Open(ctx, &Conn{ID: "b034-sq", Kind: SQLite, File: dbPath}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		rel()
		m.Close("b034-sq")
	}()

	// 1. SQLite 新建触发器尾部附加 DROP TABLE 必须被拦截，且表与触发器均未受影响
	injectCreate := `CREATE TRIGGER trg_bad AFTER INSERT ON items BEGIN INSERT INTO logs VALUES ('x'); END; DROP TABLE items;`
	if err := cl.SaveTrigger(ctx, "main", nil, injectCreate); err == nil {
		t.Fatal("SQLite SaveTrigger(create) 应拒绝尾部附带的 DROP TABLE")
	}
	if cnt, err := cl.Count(ctx, "main", "", "items", BrowseOptions{}); err != nil || cnt != 1 {
		t.Fatalf("items 表被附加语句破坏：cnt=%d err=%v", cnt, err)
	}
	if _, err := cl.TriggerDef(ctx, "main", TriggerRef{Name: "trg_bad"}); err == nil {
		t.Fatal("被拒绝的 trg_bad 不应被创建")
	}

	// 2. SQLite 修改触发器尾部附加 DROP TABLE 必须回滚并保留原触发器
	injectReplace := `CREATE TRIGGER trg_existing AFTER INSERT ON items BEGIN INSERT INTO logs VALUES ('v2'); END; DROP TABLE items`
	if err := cl.SaveTrigger(ctx, "main", &TriggerRef{Name: "trg_existing"}, injectReplace); err == nil {
		t.Fatal("SQLite SaveTrigger(replace) 应拒绝尾部附带的 DROP TABLE")
	}
	if cnt, err := cl.Count(ctx, "main", "", "items", BrowseOptions{}); err != nil || cnt != 1 {
		t.Fatalf("items 表被破坏：cnt=%d err=%v", cnt, err)
	}
	if def, err := cl.TriggerDef(ctx, "main", TriggerRef{Name: "trg_existing"}); err != nil || !strings.Contains(def, "init") {
		t.Fatalf("原触发器 trg_existing 应保持完好：def=%q err=%v", def, err)
	}

	// 3. SQLite 合法多语句 BEGIN ...; ...; END 触发器（含尾部注释）必须放行
	validMulti := `CREATE TRIGGER trg_multi AFTER INSERT ON items BEGIN
		INSERT INTO logs VALUES (NEW.name);
		UPDATE items SET updated = 1 WHERE id = NEW.id;
	END; -- trailing comment`
	if err := cl.SaveTrigger(ctx, "main", nil, validMulti); err != nil {
		t.Fatalf("合法 SQLite 多语句触发器体被误拦：%v", err)
	}

	// 4. PostgreSQL & Kingbase SaveRoutine / SaveTrigger 拒绝附加分号多语句
	for _, kind := range []string{Postgres, Kingbase} {
		pgCl := &Client{Conn: Conn{Kind: kind}}
		if err := pgCl.SaveRoutine(ctx, "app", nil, "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $$ SELECT 1 $$; DROP TABLE users"); err == nil {
			t.Errorf("%s SaveRoutine 应拒绝多语句", kind)
		}
		if err := pgCl.SaveTrigger(ctx, "app", nil, "CREATE TRIGGER tg AFTER INSERT ON users FOR EACH ROW EXECUTE FUNCTION f(); DROP TABLE users"); err == nil {
			t.Errorf("%s SaveTrigger 应拒绝多语句", kind)
		}
	}
}

// ============================================================================
// B035: explainPostgres SAVEPOINT 防止 25P02 覆盖真实错误且修复纯文本回退
// ============================================================================

func TestB035_ExplainPostgresSavepointAndFallback(t *testing.T) {
	for _, kind := range []string{Postgres, Kingbase} {
		t.Run(kind, func(t *testing.T) {
			runCase := func(mode string) (*ExplainResult, error) {
				aborted := false
				hasSavepoint := false
				drv := &mockDriver{
					onOpen: func(id int) *mockConn {
						return &mockConn{
							id: id,
							execFn: func(_ context.Context, _ *mockConn, q string) (driver.Result, error) {
								switch q {
								case "SAVEPOINT ferry_explain":
									hasSavepoint = true
									return driver.RowsAffected(0), nil
								case "ROLLBACK TO SAVEPOINT ferry_explain":
									if !hasSavepoint {
										return nil, &pgconn.PgError{Code: "3B001", Message: "savepoint does not exist"}
									}
									aborted = false
									return driver.RowsAffected(0), nil
								}
								return driver.RowsAffected(0), nil
							},
							queryFn: func(_ context.Context, _ *mockConn, q string) (driver.Rows, error) {
								if aborted {
									return nil, &pgconn.PgError{Code: "25P02", Message: "current transaction is aborted"}
								}
								if strings.HasPrefix(q, "EXPLAIN (FORMAT JSON)") {
									switch mode {
									case "missing-table":
										aborted = true
										return nil, &pgconn.PgError{Code: "42P01", Message: `relation "nonexistent" does not exist`}
									case "unsupported-json":
										aborted = true
										return nil, &pgconn.PgError{Code: "0A000", Message: "EXPLAIN FORMAT JSON is not supported"}
									case "syntax-error":
										aborted = true
										return nil, &pgconn.PgError{Code: "42601", Message: `syntax error at or near "FROM"`}
									}
								}
								if strings.HasPrefix(q, "EXPLAIN ") {
									switch mode {
									case "unsupported-json":
										return &mockRows{
											cols: []string{"QUERY PLAN"},
											data: [][]driver.Value{{"Seq Scan on users (cost=0.00..10.00 rows=100 width=32)"}},
										}, nil
									case "syntax-error":
										aborted = true
										return nil, &pgconn.PgError{Code: "42601", Message: `syntax error at or near "FROM"`}
									}
								}
								return &mockRows{}, nil
							},
						}
					},
				}
				db := sql.OpenDB(mockConnector{d: drv})
				defer db.Close()
				cl := &Client{
					Conn: Conn{Kind: kind, Database: "app"},
					dbs:  map[string]*sql.DB{"app": db},
				}
				return cl.Explain(t.Context(), "app", "SELECT * FROM nonexistent")
			}

			// 1. 表不存在（42P01）：直接返回真实错误，绝不能被 25P02 覆盖
			if _, err := runCase("missing-table"); err == nil || ErrorCode(err) != "42P01" {
				t.Fatalf("期望 42P01，实际 err=%v code=%q", err, ErrorCode(err))
			}

			// 2. 不支持 FORMAT JSON（0A000）：回滚 SAVEPOINT 后成功走普通 EXPLAIN 文本回退
			res, err := runCase("unsupported-json")
			if err != nil {
				t.Fatalf("回退普通 EXPLAIN 应成功，实际 err=%v", err)
			}
			if res.Format != "table" || len(res.Steps) != 1 || res.Steps[0].Access != "Seq Scan" {
				t.Fatalf("回退执行计划内容不符：%+v", res)
			}

			// 3. SQL 语法错误（42601）：回滚 SAVEPOINT 后返回真实 42601 而非 25P02
			if _, err := runCase("syntax-error"); err == nil || ErrorCode(err) != "42601" {
				t.Fatalf("期望 42601，实际 err=%v code=%q", err, ErrorCode(err))
			}
		})
	}
}

// ============================================================================
// B036: Redis 命令行会话 rsession 可取消互斥锁、锁外关连接、指针比对与 reapIdle
// ============================================================================

func TestB036_RedisSessionConcurrencyLockingAndReapIdle(t *testing.T) {
	blockStarted := make(chan struct{})
	releaseBlock := make(chan struct{})
	var blockOnce sync.Once

	srv := startFakeRESP(t, func(args []string) string {
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "HELLO":
			return "-ERR unknown command 'HELLO'\r\n"
		case "CLIENT", "PING", "SELECT":
			return "+OK\r\n"
		case "COMMAND":
			// 全部标为只读以便测试
			return "*1\r\n*3\r\n" + respBulk(args[2]) + ":1\r\n*1\r\n+readonly\r\n"
		case "BLPOP":
			blockOnce.Do(func() { close(blockStarted) })
			<-releaseBlock
			return "$-1\r\n"
		case "GET":
			return respBulk("ok")
		}
		return "+OK\r\n"
	})

	cl := &Client{
		Conn: Conn{Kind: Redis},
		addr: srv.addr,
	}
	defer cl.close()

	// 1. 同一 sid 上并发第二条命令：必须响应 ctx 取消，而非永久死卡在 go-redis StickyConnPool.Get
	done1 := make(chan error, 1)
	go func() {
		_, err := cl.RedisCommand(context.Background(), "w1", 0, "BLPOP q 30", false)
		done1 <- err
	}()
	select {
	case <-blockStarted:
	case err := <-done1:
		t.Fatalf("BLPOP 提前返回：%v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("等待 BLPOP 到达 fakeRESPServer 超时")
	}

	cctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err2 := cl.RedisCommand(cctx, "w1", 0, "GET k", false)
	if !errors.Is(err2, context.DeadlineExceeded) {
		t.Fatalf("同会话并发请求应随 ctx 超时返回 DeadlineExceeded，实际：%v", err2)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("并发请求取消响应过慢：%v", time.Since(start))
	}

	// 2. reapIdle 不得回收正在执行命令的活跃 rsession
	cl.mu.Lock()
	s1 := cl.rsess["w1"]
	if s1 == nil {
		cl.mu.Unlock()
		t.Fatal("w1 会话应存在")
	}
	s1.lastUsed = time.Now().Add(-2 * IdleClose)
	cl.mu.Unlock()

	mgr := &Manager{clients: map[string]*Client{"r1": cl}}
	cl.mu.Lock()
	cl.users = 1
	cl.mu.Unlock()
	mgr.reapIdle()

	cl.mu.Lock()
	stillBusy := cl.rsess["w1"] == s1
	cl.mu.Unlock()
	if !stillBusy {
		t.Fatal("reapIdle 不得回收正在执行命令的活跃 rsession")
	}

	// 3. 另一协程切库重建新会话 s2 后，s1 的超时/报错清理不得误杀 s2
	resSwitch, err := cl.RedisCommand(context.Background(), "w1", 1, "GET k", false)
	if err != nil || resSwitch.Reply == nil || resSwitch.Reply.V != "ok" {
		t.Fatalf("切库新建会话执行失败：%v %+v", err, resSwitch)
	}
	cl.mu.Lock()
	s2 := cl.rsess["w1"]
	cl.mu.Unlock()
	if s2 == nil || s2 == s1 {
		t.Fatal("切库应创建新的 rsession s2")
	}

	// 模拟 s1 出错尝试按旧指针摘除：不得影响 s2
	if detached := cl.detachRedisSessionIf("w1", s1); detached != nil {
		t.Fatal("detachRedisSessionIf 不应摘除不匹配的 s2")
	}
	cl.mu.Lock()
	if cl.rsess["w1"] != s2 {
		cl.mu.Unlock()
		t.Fatal("s2 不应被旧会话清理误杀")
	}
	cl.mu.Unlock()

	// 放行 s1 的 BLPOP 并等待其结束
	close(releaseBlock)
	<-done1

	// 4. 空闲后 reapIdle 应正常回收 s2
	cl.mu.Lock()
	s2.lastUsed = time.Now().Add(-2 * IdleClose)
	cl.mu.Unlock()
	mgr.reapIdle()
	cl.mu.Lock()
	_, exists := cl.rsess["w1"]
	cl.mu.Unlock()
	if exists {
		t.Fatal("空闲超时的 rsession 应被 reapIdle 回收")
	}
}

// ============================================================================
// B037: redisReadOnlyOK 瞬态错误不得污染只读命令缓存 cl.rcmdRO
// ============================================================================

func TestB037_RedisReadOnlyOKNoTransientCachePoisoning(t *testing.T) {
	var cmdInfoCalls atomic.Int32

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					args, err := readRESPArray(r)
					if err != nil {
						return
					}
					cmd := strings.ToUpper(args[0])
					switch cmd {
					case "HELLO":
						_, _ = io.WriteString(conn, "-ERR unknown command 'HELLO'\r\n")
					case "PING", "SELECT", "CLIENT":
						_, _ = io.WriteString(conn, "+OK\r\n")
					case "COMMAND":
						n := cmdInfoCalls.Add(1)
						target := ""
						if len(args) >= 3 {
							target = strings.ToLower(args[2])
						}
						if target == "get" && n == 1 {
							// 第 1 次：直接断开连接模拟瞬态 EOF
							return
						}
						if target == "mget" && n == 2 {
							// 第 2 次：模拟临时性 LOADING 状态错误
							_, _ = io.WriteString(conn, "-LOADING Redis is loading the dataset in memory\r\n")
							continue
						}
						if target == "set" {
							_, _ = io.WriteString(conn, "*1\r\n*3\r\n"+respBulk("set")+":3\r\n*1\r\n+write\r\n")
							continue
						}
						_, _ = io.WriteString(conn, "*1\r\n*3\r\n"+respBulk(target)+":2\r\n*1\r\n+readonly\r\n")
					case "GET":
						_, _ = io.WriteString(conn, respBulk("hello"))
					case "STRLEN":
						_, _ = io.WriteString(conn, ":5\r\n")
					case "MGET":
						_, _ = io.WriteString(conn, "*1\r\n"+respBulk("world"))
					default:
						_, _ = io.WriteString(conn, "+OK\r\n")
					}
				}
			}(c)
		}
	}()

	cl := &Client{
		Conn: Conn{Kind: Redis, ReadOnly: true, AI: true},
		addr: ln.Addr().String(),
	}
	defer cl.close()

	// 1. 首次 GET 遇瞬态 EOF：应返回网络错误而非「只读不能执行」，且不写入 cl.rcmdRO["GET"]
	if _, err := cl.RedisCommand(context.Background(), "", 0, "GET k", false); err == nil || strings.Contains(err.Error(), "只读") {
		t.Fatalf("首次瞬态 EOF 应返回底层错误而非误报只读：%v", err)
	}
	cl.mu.Lock()
	_, poisoned := cl.rcmdRO["GET"]
	cl.mu.Unlock()
	if poisoned {
		t.Fatal("瞬态 EOF 不得污染 cl.rcmdRO[\"GET\"] 缓存")
	}

	// 2. 首次 MGET 遇 LOADING 临时状态：同样不得污染缓存
	if _, err := cl.AIRedisQuery(context.Background(), "0", "MGET k"); err == nil || strings.Contains(err.Error(), "会改数据") {
		t.Fatalf("LOADING 瞬态错误不应误报会改数据：%v", err)
	}
	cl.mu.Lock()
	_, poisonedMGet := cl.rcmdRO["MGET"]
	cl.mu.Unlock()
	if poisonedMGet {
		t.Fatal("LOADING 临时错误不得污染 cl.rcmdRO[\"MGET\"] 缓存")
	}

	// 3. 网络/状态恢复后，GET 与 MGET 均正常成功并缓存为 true
	res, err := cl.RedisCommand(context.Background(), "", 0, "GET k", false)
	if err != nil || res.Reply == nil || res.Reply.V != "hello" {
		t.Fatalf("恢复后 GET 应成功：res=%+v err=%v", res, err)
	}
	aiRes, err := cl.AIRedisQuery(context.Background(), "0", "MGET k")
	if err != nil || !strings.Contains(aiRes.Text, "world") {
		t.Fatalf("恢复后 AIRedisQuery MGET 应成功：res=%+v err=%v", aiRes, err)
	}

	// 4. 明确的写命令 SET 应缓存为 false 并被只读拒绝
	if _, err := cl.RedisCommand(context.Background(), "", 0, "SET k v", false); err == nil || !strings.Contains(err.Error(), "只读") {
		t.Fatalf("写命令 SET 应被只读拒绝：%v", err)
	}
	cl.mu.Lock()
	setVal, setCached := cl.rcmdRO["SET"]
	cl.mu.Unlock()
	if !setCached || setVal {
		t.Fatalf("SET 应被明确缓存为 false：cached=%v val=%v", setCached, setVal)
	}
}

// ============================================================================
// B038: redisClusterClient 关闭竞态防泄漏 + TLSVerify 集群跳转主机名校验
// ============================================================================

func TestB038_RedisClusterClientClosedLeakAndTLSVerifyHostname(t *testing.T) {
	// 1. 已关闭的 Client 不得创建或挂载新的 ClusterClient
	cl := &Client{Conn: Conn{Kind: Redis, Host: "node1.example.test", Port: 6379}, addr: "127.0.0.1:6379"}
	cl.close()
	if cc, err := cl.redisClusterClient(); err == nil || cc != nil {
		t.Fatalf("已关闭 Client 调用 redisClusterClient 应报错且返回 nil：cc=%v err=%v", cc, err)
	}
	if cl.rcluster != nil {
		t.Fatal("已关闭 Client 的 rcluster 必须保持为 nil，不得泄漏")
	}

	// 2. tlsConfigForAddr 覆盖 4 种集群拓扑
	cases := []struct {
		name     string
		tlsMode  string
		seedHost string
		addr     string
		wantSN   string
		wantSkip bool
	}{
		{"domain_to_domain", TLSVerify, "node1.example.test", "node2.example.test:6379", "node2.example.test", false},
		{"cloud_domain_to_ip", TLSVerify, "cluster.cloud.example.test", "10.0.1.5:6379", "cluster.cloud.example.test", false},
		{"ip_to_ip", TLSVerify, "10.0.0.1", "10.0.0.2:6379", "10.0.0.2", false},
		{"empty_addr_seed", TLSVerify, "node1.example.test", "", "node1.example.test", false},
		{"tls_require_skip", TLSRequire, "node1.example.test", "node2.example.test:6379", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{Conn: Conn{Kind: Redis, Host: tc.seedHost, TLS: tc.tlsMode}}
			cfg := c.tlsConfigForAddr(tc.addr)
			if cfg.InsecureSkipVerify != tc.wantSkip {
				t.Fatalf("InsecureSkipVerify = %v, want %v", cfg.InsecureSkipVerify, tc.wantSkip)
			}
			if cfg.ServerName != tc.wantSN {
				t.Fatalf("ServerName = %q, want %q", cfg.ServerName, tc.wantSN)
			}
		})
	}

	// 3. 真实内存 TLS 握手验证：node2.example.test 独立证书在 tlsConfigForAddr 下校验通过，而错用种子域名会失败
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Ferry Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "node2.example.test"},
		DNSNames:     []string{"node2.example.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	srvCert := tls.Certificate{Certificate: [][]byte{srvDER}, PrivateKey: srvKey}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	handshakeWith := func(cfg *tls.Config) error {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		defer ln.Close()
		errCh := make(chan error, 1)
		go func() {
			c2, err := ln.Accept()
			if err != nil {
				errCh <- err
				return
			}
			defer c2.Close()
			sc := tls.Server(c2, &tls.Config{Certificates: []tls.Certificate{srvCert}})
			errCh <- sc.Handshake()
		}()
		c1, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			return err
		}
		cfg = cfg.Clone()
		cfg.RootCAs = roots
		cc := tls.Client(c1, cfg)
		err = cc.Handshake()
		_ = c1.Close()
		<-errCh
		return err
	}

	clusterCl := &Client{Conn: Conn{Kind: Redis, Host: "node1.example.test", TLS: TLSVerify}}
	if err := handshakeWith(clusterCl.tlsConfig()); err == nil {
		t.Fatal("使用种子主机名 node1.example.test 校验 node2 证书应失败")
	}
	if err := handshakeWith(clusterCl.tlsConfigForAddr("node2.example.test:6379")); err != nil {
		t.Fatalf("使用 tlsConfigForAddr(node2.example.test:6379) 握手应成功：%v", err)
	}
}

// ============================================================================
// B039: Redis AI 大键保护覆盖 MGET / SUBSTR / ZUNION / ZINTER / ZDIFF / HMGET
// ============================================================================

func TestB039_RedisAIBigKeyGuard(t *testing.T) {
	srv := startFakeRESP(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			return "-ERR unknown command 'HELLO'\r\n"
		case "CLIENT", "PING", "SELECT":
			return "+OK\r\n"
		case "STRLEN":
			switch args[1] {
			case "big_str":
				return fmt.Sprintf(":%d\r\n", 2<<20) // 2 MB
			case "med_str":
				return fmt.Sprintf(":%d\r\n", 600<<10) // 600 KB
			default:
				return ":100\r\n"
			}
		case "ZCARD":
			switch args[1] {
			case "big_zset":
				return ":20000\r\n"
			case "med_zset":
				return ":6000\r\n"
			default:
				return ":50\r\n"
			}
		case "HSTRLEN":
			if len(args) >= 3 && args[2] == "big_field" {
				return fmt.Sprintf(":%d\r\n", 600<<10) // 600 KB
			}
			return ":32\r\n"
		}
		return "+OK\r\n"
	})

	rc := redis.NewClient(&redis.Options{Addr: srv.addr, Protocol: 2, DisableIdentity: true})
	defer rc.Close()
	ctx := context.Background()

	blocked := [][]string{
		{"MGET", "big_str"},
		{"MGET", "med_str", "med_str"}, // 重复键累加 > 1 MB
		{"SUBSTR", "big_str", "0", "-1"},
		{"ZUNION", "1", "big_zset"},
		{"ZINTER", "2", "med_zset", "med_zset"}, // 12,000 > 10,000
		{"ZDIFF", "1", "big_zset"},
		{"HMGET", "h", "big_field", "big_field"}, // 1.2 MB > 1 MB
	}
	for _, args := range blocked {
		if err := aiRedisTooBig(ctx, rc, args); err == nil {
			t.Errorf("aiRedisTooBig 应拦截 %v", args)
		}
	}

	allowed := [][]string{
		{"MGET", "small1", "small2"},
		{"SUBSTR", "big_str", "0", "1023"},
		{"ZUNION", "1", "small_zset"},
		{"ZINTER", "2", "small_zset", "med_zset"},
		{"ZDIFF", "1", "small_zset"},
		{"HMGET", "h", "small_field"},
	}
	for _, args := range allowed {
		if err := aiRedisTooBig(ctx, rc, args); err != nil {
			t.Errorf("aiRedisTooBig 不应误拦 %v：%v", args, err)
		}
	}
}

// ============================================================================
// B040: MySQL AIQuery/AIExec 取消时下发 KILL QUERY + /*+ ... */ 优化器提示拦截
// ============================================================================

func TestB040_MySQLAICancelKillQueryAndOptimizerHintGuard(t *testing.T) {
	// 1. 静态拦截 MySQL 优化器提示注释 /*+ ... */
	for _, q := range []string{
		"SELECT /*+ MAX_EXECUTION_TIME(0) */ * FROM users",
		"SELECT /*+ SET_VAR(max_execution_time=0) */ 1",
		"SELECT /*+MAX_EXECUTION_TIME(0)*/ 1",
	} {
		if err := CheckAIQuery(MySQL, "shop", q); err == nil {
			t.Errorf("CheckAIQuery 应拦截优化器提示 %q", q)
		}
		if err := checkTiDBRead("shop", q); err == nil {
			t.Errorf("checkTiDBRead 应拦截优化器提示 %q", q)
		}
	}
	for _, w := range []string{
		"UPDATE /*+ SET_VAR(lock_wait_timeout=3600) */ users SET name='x' WHERE id=1",
		"DELETE /*+ MAX_EXECUTION_TIME(0) */ FROM users WHERE id=1",
	} {
		if _, err := CheckAIWrite(MySQL, "shop", w); err == nil {
			t.Errorf("CheckAIWrite 应拦截优化器提示 %q", w)
		}
	}
	// 普通注释与字符串里的 /*+ 不受误伤
	if err := CheckAIQuery(MySQL, "shop", "SELECT /* normal */ '/*+ MAX_EXECUTION_TIME(0) */' FROM users"); err != nil {
		t.Fatalf("普通注释与字符串不应被误判为优化器提示：%v", err)
	}

	// 2. 验证 AIQuery 与 AIExec 在 ctx 取消时均通过 roleControl 发送 KILL QUERY <connID>
	testCancelKill := func(t *testing.T, isWrite bool) {
		t.Helper()
		queryStarted := make(chan struct{})
		killed := make(chan string, 1)

		mainDrv := &mockDriver{
			onOpen: func(id int) *mockConn {
				return &mockConn{
					id: id,
					queryFn: func(qctx context.Context, _ *mockConn, q string) (driver.Rows, error) {
						if strings.Contains(q, "CONNECTION_ID()") {
							return &mockRows{cols: []string{"id"}, data: [][]driver.Value{{int64(4242)}}}, nil
						}
						close(queryStarted)
						<-qctx.Done()
						return nil, qctx.Err()
					},
					execFn: func(ectx context.Context, _ *mockConn, q string) (driver.Result, error) {
						if strings.HasPrefix(q, "SET SESSION ") {
							return driver.RowsAffected(0), nil
						}
						close(queryStarted)
						<-ectx.Done()
						return nil, ectx.Err()
					},
				}
			},
		}
		ctrlDrv := &mockDriver{
			onOpen: func(id int) *mockConn {
				return &mockConn{
					id: id,
					execFn: func(_ context.Context, _ *mockConn, q string) (driver.Result, error) {
						if strings.HasPrefix(q, "KILL QUERY ") {
							select {
							case killed <- q:
							default:
							}
						}
						return driver.RowsAffected(0), nil
					},
				}
			},
		}
		mainDB := sql.OpenDB(mockConnector{d: mainDrv})
		defer mainDB.Close()
		ctrlDB := sql.OpenDB(mockConnector{d: ctrlDrv})
		defer ctrlDB.Close()

		cl := &Client{
			Conn: Conn{Kind: MySQL, Database: "shop", AI: true, AIWrite: true},
			dbs: map[string]*sql.DB{
				"shop":                                 mainDB,
				fmt.Sprintf("shop\x00%d", roleRead):    mainDB,
				fmt.Sprintf("shop\x00%d", roleControl): ctrlDB,
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			if isWrite {
				_, _ = cl.AIExec(ctx, "shop", []string{"UPDATE users SET name='x' WHERE id=1"})
			} else {
				_, _ = cl.AIQuery(ctx, "shop", "SELECT * FROM users", 10)
			}
		}()

		<-queryStarted
		cancel()

		select {
		case got := <-killed:
			if got != "KILL QUERY 4242" {
				t.Fatalf("期望 KILL QUERY 4242，实际：%q", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("取消后未通过控制连接下发 KILL QUERY 4242")
		}
		<-done
	}

	t.Run("AIQuery_cancel_sends_KILL_QUERY", func(t *testing.T) { testCancelKill(t, false) })
	t.Run("AIExec_cancel_sends_KILL_QUERY", func(t *testing.T) { testCancelKill(t, true) })
}

// ============================================================================
// B041: Client.Query 无会话模式丢弃 SQLite 连接防止污染 rolePlain 共享连接池
// ============================================================================

func TestB041_AnonymousQueryDiscardsSQLiteConnPreventingPoolPollution(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "b041.sqlite")
	rawDB, err := sqlitedriver.Open(sqliteURI(dbPath, "rwc"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY); INSERT INTO users VALUES (1);`); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	m := &Manager{}
	cl, rel, err := m.Open(ctx, &Conn{ID: "b041-sq", Kind: SQLite, File: dbPath}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		rel()
		m.Close("b041-sq")
	}()

	// 无会话执行 CREATE TEMP TABLE users 遮蔽主表
	if _, err := cl.Query(ctx, "main", "CREATE TEMP TABLE users(id INT); INSERT INTO temp.users VALUES (999);", QueryOptions{Session: ""}); err != nil {
		t.Fatalf("无会话建临时表失败：%v", err)
	}

	// 后续共享连接池与无会话查询绝不能看到 temp.users 里的 999
	db, err := cl.DB(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		var id int
		if err := db.QueryRowContext(ctx, "SELECT id FROM users").Scan(&id); err != nil {
			t.Fatal(err)
		}
		if id != 1 {
			t.Fatalf("rolePlain 共享连接池被无会话临时表污染：读到 id=%d，期望 1", id)
		}
	}
	rs, err := cl.Query(ctx, "main", "SELECT id FROM users", QueryOptions{Session: ""})
	if err != nil || len(rs) != 1 || len(rs[0].Rows) != 1 || rs[0].Rows[0][0] != "1" {
		t.Fatalf("后续无会话查询异常：%+v err=%v", rs, err)
	}

	// 无会话开启未提交事务也必须丢弃连接并自动回滚
	if _, err := cl.Query(ctx, "main", "BEGIN; INSERT INTO users VALUES (2);", QueryOptions{Session: ""}); err != nil {
		t.Fatalf("无会话未提交事务失败：%v", err)
	}
	if cnt, err := cl.Count(ctx, "main", "", "users", BrowseOptions{}); err != nil || cnt != 1 {
		t.Fatalf("未提交事务的匿名连接应被丢弃回滚：cnt=%d err=%v", cnt, err)
	}
}

// ============================================================================
// B042: KingbaseES 查询窗口 search_path 漂移检测与 SessionRev 递增
// ============================================================================

func TestB042_KingbaseSearchPathDriftAndSessionRev(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	searchPath := "shop"

	drv := &mockDriver{
		onOpen: func(id int) *mockConn {
			return &mockConn{
				id:       id,
				txStatus: 'I',
				queryFn: func(_ context.Context, _ *mockConn, q string) (driver.Rows, error) {
					mu.Lock()
					defer mu.Unlock()
					if strings.Contains(q, "pg_catalog.json_build_array") {
						return &mockRows{
							cols: []string{"scope"},
							data: [][]driver.Value{{fmt.Sprintf(`["system","%s",["%s"]]`, searchPath, searchPath)}},
						}, nil
					}
					if strings.Contains(q, "use_public()") {
						searchPath = "public"
						return &mockRows{
							cols: []string{"id"},
							data: [][]driver.Value{{int64(1)}},
						}, nil
					}
					return &mockRows{
						cols: []string{"id"},
						data: [][]driver.Value{{int64(1)}},
					}, nil
				},
			}
		},
	}
	sessDB := sql.OpenDB(mockConnector{d: drv})
	defer sessDB.Close()

	cl := &Client{
		Conn: Conn{Kind: Kingbase, Database: "test"},
		dbs: map[string]*sql.DB{
			"test":                                 sessDB,
			fmt.Sprintf("test\x00%d", roleSession): sessDB,
		},
		sessions: map[string]*session{},
	}

	// 批次 1：稳定 search_path 下的 SELECT 可导出且携带 SessionRev=rev1
	rs1, err := cl.Query(ctx, "test", "SELECT * FROM items", QueryOptions{Session: "kb-tab"})
	if err != nil {
		t.Fatalf("Kingbase 批次 1 失败：%v", err)
	}
	if len(rs1) != 1 || !rs1[0].CanExport || rs1[0].SessionRev == 0 {
		t.Fatalf("批次 1 应可导出且有 SessionRev：%+v", rs1)
	}
	rev1 := rs1[0].SessionRev

	// 批次 2：SELECT 调用隐式修改 search_path 的用户函数 -> CanExport=false、sess.stateful=true、SessionRev 递增
	rs2, err := cl.Query(ctx, "test", "SELECT id, public.use_public() FROM items", QueryOptions{Session: "kb-tab"})
	if err != nil {
		t.Fatalf("Kingbase 批次 2 失败：%v", err)
	}
	if len(rs2) != 1 || rs2[0].CanExport {
		t.Fatalf("发生 search_path 漂移的 Kingbase 查询不得允许导出：%+v", rs2)
	}

	cl.mu.Lock()
	sess := cl.sessions["kb-tab"]
	stateful := sess != nil && sess.stateful
	curRev := uint64(0)
	if sess != nil {
		curRev = sess.rev
	}
	cl.mu.Unlock()
	if !stateful || curRev <= rev1 {
		t.Fatalf("Kingbase search_path 漂移后应标记 stateful=true 且递增 SessionRev：stateful=%v rev1=%d curRev=%d", stateful, rev1, curRev)
	}

	// 携带批次 1 旧 SessionRev 导出必须被拒绝
	if _, err := cl.Export(ctx, "test", ExportOptions{
		Format:     "csv",
		Query:      "SELECT * FROM items",
		Session:    "kb-tab",
		SessionRev: rev1,
		Out:        filepath.Join(t.TempDir(), "stale.csv"),
	}, nil); err == nil || !strings.Contains(err.Error(), "会话状态已变化") {
		t.Fatalf("旧 SessionRev 导出应被拒绝：%v", err)
	}
}

// ============================================================================
// B043: filter.go 多方言占位符/Preview 与 SQL Server / TiDB Count WHERE 防注入
// ============================================================================

func TestB043_FilterPlaceholdersAndSQLServerCountWhereGuard(t *testing.T) {
	// 1. 多方言结构化筛选占位符与 ESCAPE 语法
	filters := []Filter{
		{Col: "id", Op: "=", Value: "42"},
		{Col: "name", Op: "contains", Value: "a_b%c"},
	}

	wSS, argsSS, err := WhereSQL(SQLServer, "", filters)
	if err != nil {
		t.Fatalf("SQLServer WhereSQL 失败：%v", err)
	}
	if wSS != `[id] = @p1 AND [name] LIKE @p2 ESCAPE '\'` || len(argsSS) != 2 {
		t.Fatalf("SQLServer WhereSQL = %q args=%v", wSS, argsSS)
	}

	wCH, argsCH, err := WhereSQL(ClickHouse, "", filters)
	if err != nil {
		t.Fatalf("ClickHouse WhereSQL 失败：%v", err)
	}
	if wCH != "`id` = ? AND `name` LIKE ?" || len(argsCH) != 2 {
		t.Fatalf("ClickHouse WhereSQL = %q args=%v", wCH, argsCH)
	}

	wDM, argsDM, err := WhereSQL(Dameng, "", filters)
	if err != nil {
		t.Fatalf("Dameng WhereSQL 失败：%v", err)
	}
	if wDM != `"id" = ? AND "name" LIKE ? ESCAPE '\'` || len(argsDM) != 2 {
		t.Fatalf("Dameng WhereSQL = %q args=%v", wDM, argsDM)
	}

	wSQ, argsSQ, err := WhereSQL(SQLite, "", filters)
	if err != nil {
		t.Fatalf("SQLite WhereSQL 失败：%v", err)
	}
	if wSQ != `"id" = ? AND "name" LIKE ? ESCAPE '\'` || len(argsSQ) != 2 {
		t.Fatalf("SQLite WhereSQL = %q args=%v", wSQ, argsSQ)
	}

	// 2. rawHasPlaceholder 各方言混用检查
	if _, _, err := WhereSQL(SQLServer, "note = @p1", []Filter{{Col: "id", Op: "=", Value: "1"}}); err == nil {
		t.Fatal("SQLServer WhereSQL 应拒绝 raw WHERE 混入未加引号 @p1")
	}
	if _, _, err := WhereSQL(SQLServer, "note = '@p1'", []Filter{{Col: "id", Op: "=", Value: "1"}}); err != nil {
		t.Fatalf("SQLServer WhereSQL 引号内 '@p1' 不应误报：%v", err)
	}
	for _, kind := range []string{SQLite, ClickHouse, Dameng} {
		if _, _, err := WhereSQL(kind, "note = ?", []Filter{{Col: "id", Op: "=", Value: "1"}}); err == nil {
			t.Errorf("%s WhereSQL 应拒绝 raw WHERE 混入未加引号 ?", kind)
		}
	}

	// 3. Stmt.Preview 多方言占位符代入
	if got := (Stmt{SQL: "SELECT '@p1', * FROM [t] WHERE [id] = @p1 AND [name] = @p2", Args: []any{"1", "bob"}}).Preview(SQLServer); got != "SELECT '@p1', * FROM [t] WHERE [id] = '1' AND [name] = 'bob'" {
		t.Fatalf("SQLServer Stmt.Preview = %q", got)
	}
	if got := (Stmt{SQL: "SELECT '?', * FROM \"t\" WHERE \"id\" = ?", Args: []any{"7"}}).Preview(SQLite); got != "SELECT '?', * FROM \"t\" WHERE \"id\" = '7'" {
		t.Fatalf("SQLite Stmt.Preview = %q", got)
	}

	// 4. SQL Server WhereSQL 与 Client.Count 拦截无分号写语句注入（含 ReadOnly=true）
	for _, badWhere := range []string{
		"1=1 DELETE FROM dbo.users",
		"1=1) DELETE FROM dbo.users --",
		"1=1 EXEC sp_who",
		"1=1 UPDATE dbo.users SET a=1",
		"1=1; DROP TABLE dbo.users",
	} {
		if _, _, err := WhereSQL(SQLServer, badWhere, nil); err == nil {
			t.Errorf("WhereSQL(SQLServer, %q) 应拒绝注入", badWhere)
		}
		ssRO := &Client{Conn: Conn{Kind: SQLServer, ReadOnly: true, Database: "app"}}
		if _, err := ssRO.Count(t.Context(), "app", "dbo", "users", BrowseOptions{Where: badWhere}); err == nil {
			t.Errorf("SQLServer Count(ReadOnly) 应拒绝注入 %q", badWhere)
		}
	}
	// 合法手写 SQL Server WHERE 应通过校验
	if w, _, err := WhereSQL(SQLServer, "id > 0 AND status = 'active'", nil); err != nil || w == "" {
		t.Fatalf("合法 SQL Server WHERE 应放行：w=%q err=%v", w, err)
	}

	// 5. TiDB Client.Count 手写 WHERE 走 checkTiDBRead 防护
	tidbCl := &Client{Conn: Conn{Kind: MySQL, Database: "app"}, Version: "8.0.11-TiDB-v7.5.0"}
	if _, err := tidbCl.Count(t.Context(), "app", "", "users", BrowseOptions{Where: "SLEEP(10) = 0"}); err == nil {
		t.Fatal("TiDB Count 应拦截手写 WHERE 中的 SLEEP()")
	}

	// 6. 真实 SQLite Client.Count 结构化 Filters 端到端验证（? 占位符）
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "b043.sqlite")
	rawDB, err := sqlitedriver.Open(sqliteURI(dbPath, "rwc"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE items(id INT, name TEXT); INSERT INTO items VALUES (1, 'a_b%c'), (2, 'axbyc'), (3, 'other');`); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	m := &Manager{}
	cl, rel, err := m.Open(t.Context(), &Conn{ID: "b043-sq", Kind: SQLite, File: dbPath}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		rel()
		m.Close("b043-sq")
	}()
	n, err := cl.Count(t.Context(), "main", "", "items", BrowseOptions{
		Filters: []Filter{{Col: "name", Op: "contains", Value: "a_b%c"}},
	})
	if err != nil || n != 1 {
		t.Fatalf("SQLite Count(contains a_b%%c) = %d, err=%v, want 1", n, err)
	}
}
