package dbx

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDumpCatalogNames(t *testing.T) {
	for _, kind := range []string{MySQL, Postgres} {
		for _, name := range []string{"public.items", " items ", "`items`", "\"items\"", "a.b.c"} {
			all := []Table{{Schema: "public", Name: "items"}, {Schema: "public", Name: name}}
			for _, literal := range []bool{true, false} {
				got, err := resolveDumpNames(kind, "public", []string{name}, all, literal, "shop")
				if err != nil || len(got) != 1 || got[0].Name != name {
					t.Fatalf("%s %q: %v %v", kind, name, got, err)
				}
			}
			if _, err := resolveDumpNames(kind, "public", []string{name}, all[:1], true, "shop"); err == nil {
				t.Errorf("%s: 已删除的 %q 不应导出 items", kind, name)
			}
		}
	}
}

func TestImportRejectsTruncatedCopyBeforeOpeningDatabase(t *testing.T) {
	cl := Client{Conn: Conn{Kind: Postgres}}
	p := writeRestoreScript(t, "DROP TABLE items CASCADE;\nCOPY items FROM STDIN;\n1\tprivate_secret_row\n")
	if _, err := cl.CheckRestoreSQL(t.Context(), "app", p); !errors.Is(err, errMissingCopyEnd) || strings.Contains(err.Error(), "private_secret_row") || strings.Contains(err.Error(), "SQL 预检失败") {
		t.Fatalf("CheckRestoreSQL 应返回脱敏且不含重复前缀的错误，实际：%v", err)
	}
	for _, ack := range []bool{false, true} {
		res, err := cl.ImportSQL(t.Context(), "app", ImportSQLOptions{File: p, AllowExternalDeps: ack, Continue: true}, nil)
		if res != nil || !errors.Is(err, errMissingCopyEnd) {
			t.Fatalf("应在获取执行连接前拒绝 ack=%t res=%+v err=%v", ack, res, err)
		}
		var stopped *ImportSQLStoppedError
		if !errors.As(err, &stopped) || !stopped.Preflight {
			t.Fatalf("预检截断应返回结构化 *ImportSQLStoppedError，实际：%T %v", err, err)
		}
		d := stopped.JSONDetail()
		if d["kind"] != "sql-import-stopped" || d["phase"] != "SQL 预检" || d["stopReason"] != "copy-end" || d["attempted"] != int64(0) || d["failed"] != int64(0) || d["lastSuccessfulStatement"] != int64(0) {
			t.Fatalf("预检结构化明细异常：%+v", d)
		}
		if strings.Contains(err.Error(), "private_secret_row") {
			t.Fatalf("错误信息泄露文件内容：%v", err)
		}
	}
}

func TestPGFunctionRestoreStages(t *testing.T) {
	views := []*TableInfo{{Schema: "public", Name: "v1"}, {Schema: "shop", Name: "v2"}}
	funcs := []pgFuncEntry{
		{name: "fromTable", rowTypes: []string{"public\x00items"}},
		{name: "fromFirst", rowTypes: []string{"public\x00v1"}},
		{name: "fromBoth", rowTypes: []string{"shop\x00v2", "public\x00v1"}},
	}
	batches := pgRowFunctionsByView(funcs, views)
	for i, fn := range funcs {
		if len(batches[i]) != 1 || batches[i][0].name != fn.name {
			t.Fatalf("stage %d: %+v", i, batches)
		}
	}
}

func TestRestoreScanForeignChecks(t *testing.T) {
	stmt := "SET FOREIGN_KEY_CHECKS = 0; DROP TABLE a; SET FOREIGN_KEY_CHECKS = 1; DROP TABLE b;"
	targets, _, err := scanRestoreDropTargets(t.Context(), MySQL, strings.NewReader(stmt))
	if err != nil || len(targets) != 2 || !targets[0].fkChecksDisabled || targets[1].fkChecksDisabled {
		t.Fatalf("%+v %v", targets, err)
	}
}

func TestBatchSessionChangeTokens(t *testing.T) {
	for _, s := range []string{"SELECT set_config ('search_path','public',false)", `SELECT pg_catalog."set_config"/**/('search_path','public',false)`, "SELECT SET_CONFIG\n('a','b',false)"} {
		if !mutatesSessionState(Postgres, s) {
			t.Error(s)
		}
	}
	if mutatesSessionState(Postgres, "SELECT 'set_config(' /*set_config()*/") {
		t.Error("误判字面量")
	}
}

// 复用项目已有的 FERRY_TEST_* 连接开关。每个样本使用独立新库，绝不覆盖同名库。
type restoreFixture struct {
	cl   *Client
	name string
	db   *sql.DB
}

func newRestoreFixture(t *testing.T, kind string) restoreFixture {
	t.Helper()
	open, admin := livePGClient, "postgres"
	if kind == MySQL {
		open, admin = liveMySQLClient, ""
	}
	root, err := open(t, admin).DB(t.Context(), admin)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("ferry_check_%d", time.Now().UnixNano())
	if _, err = root.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := root.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Error(err)
		}
	})
	cl := open(t, name)
	db, err := cl.DB(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return restoreFixture{cl, name, db}
}

func (f restoreFixture) exec(t *testing.T, stmts ...string) {
	t.Helper()
	for _, q := range stmts {
		if _, err := f.db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(q, err)
		}
	}
}
func (f restoreFixture) number(t *testing.T, q string, want int) {
	t.Helper()
	var got int
	if err := f.db.QueryRowContext(t.Context(), q).Scan(&got); err != nil || got != want {
		t.Fatalf("%s got %d want %d err=%v", q, got, want, err)
	}
}
func (f restoreFixture) dump(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "full.sql")
	if _, err := f.cl.Dump(t.Context(), f.name, DumpOptions{Out: path, Backup: true, Data: true}, nil); err != nil {
		t.Fatal(err)
	}
	return path
}
func (f restoreFixture) restore(t *testing.T, path string) {
	t.Helper()
	res, err := f.cl.ImportSQL(t.Context(), f.name, ImportSQLOptions{File: path}, nil)
	if err != nil || res == nil || res.Stopped || res.Failed != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}
func (f restoreFixture) blocked(t *testing.T, path string) {
	t.Helper()
	for _, ack := range []bool{false, true} {
		res, err := f.cl.ImportSQL(t.Context(), f.name, ImportSQLOptions{File: path, AllowExternalDeps: ack, Continue: true}, nil)
		if err == nil || res != nil {
			t.Fatalf("ack=%t 预检应在写入前失败 %v %v", ack, res, err)
		}
	}
}
func writeRestoreScript(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "data.sql")
	if err := os.WriteFile(p, []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLiveMySQLDropPlan(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE aa(id int primary key)", "INSERT INTO aa VALUES(42)", "CREATE TABLE bb(id int primary key)", "CREATE TABLE cc(id int primary key,x int)")
	path := f.dump(t)
	f.exec(t, "ALTER TABLE cc ADD CONSTRAINT fk_new FOREIGN KEY(x) REFERENCES bb(id)")
	f.blocked(t, path)
	f.number(t, "SELECT id FROM aa", 42)
	other := newRestoreFixture(t, MySQL)
	other.blocked(t, writeRestoreScript(t, "USE "+Quote(MySQL, f.name)+"; DROP TABLE aa; DROP TABLE bb; DROP TABLE cc;"))
	other.blocked(t, writeRestoreScript(t, fmt.Sprintf("DROP TABLE %[1]s.aa; DROP TABLE %[1]s.bb; DROP TABLE %[1]s.cc;", Quote(MySQL, f.name))))
	f.number(t, "SELECT id FROM aa", 42)
	// 目标中合法的先子后父顺序以及显式关闭检查的内部循环仍可还原。
	f.restore(t, f.dump(t))
	f.exec(t, "ALTER TABLE bb ADD COLUMN c int, ADD CONSTRAINT fk_cycle FOREIGN KEY(c) REFERENCES cc(id)")
	f.restore(t, f.dump(t))
	f.exec(t, "CREATE TABLE extra(x int, CONSTRAINT newer FOREIGN KEY(x) REFERENCES bb(id))")
	f.blocked(t, path)
	f.blocked(t, writeRestoreScript(t, "SET FOREIGN_KEY_CHECKS=0; DROP TABLE aa; DROP TABLE bb;"))
	f.number(t, "SELECT id FROM aa", 42)
}

func TestLivePostgresRestorePlan(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE TABLE items(id int primary key)", "INSERT INTO items VALUES(7)", "CREATE FUNCTION get_num(i items) RETURNS integer LANGUAGE sql AS 'SELECT i.id'", "CREATE VIEW report AS SELECT get_num(i) AS n FROM items i",
		"CREATE FUNCTION get_many(i items[]) RETURNS integer LANGUAGE sql AS 'SELECT (i[1]).id'",
		"CREATE FUNCTION report_row(r report) RETURNS integer LANGUAGE sql AS 'SELECT r.n'",
		"CREATE VIEW second_report AS SELECT report_row(r) AS n FROM report r")
	f.blocked(t, writeRestoreScript(t, "DROP TABLE IF EXISTS public.items CASCADE;\nCREATE TABLE items(id int primary key);\nCOPY items(id) FROM STDIN;\n1\n"))
	f.number(t, "SELECT n FROM report", 7)
	path := f.dump(t)
	for _, dst := range []restoreFixture{newRestoreFixture(t, Postgres), f} {
		dst.restore(t, path)
		dst.number(t, "SELECT n FROM report", 7)
		dst.number(t, "SELECT n FROM second_report", 7)
		dst.number(t, "SELECT get_many(ARRAY[i]) FROM items i", 7)
	}
	dst := newRestoreFixture(t, Postgres)
	if _, err := f.cl.Migrate(t.Context(), f.name, dst.cl, MigrationOptions{Whole: true, TargetDB: dst.name}, nil, nil); err != nil {
		t.Fatal(err)
	}
	dst.number(t, "SELECT n FROM report", 7)
}

func TestLiveMigrationNameCollision(t *testing.T) {
	for _, kind := range []string{Postgres, MySQL} {
		t.Run(kind, func(t *testing.T) {
			src, dst := newRestoreFixture(t, kind), newRestoreFixture(t, kind)
			src.exec(t, "CREATE TABLE a(id int primary key)", "INSERT INTO a VALUES(1)")
			collision := "a_pkey"
			if kind == Postgres {
				dst.exec(t, "CREATE TABLE a(id int not null)", "CREATE TABLE unrelated(id int)", "CREATE INDEX a_pkey ON unrelated(id)")
			} else {
				collision = "fk_shared"
				src.exec(t, "CREATE TABLE b(id int primary key,x int,CONSTRAINT fk_shared FOREIGN KEY(x) REFERENCES a(id))", "INSERT INTO b VALUES(1,1)")
				dst.exec(t, "CREATE TABLE a(id int primary key)", "CREATE TABLE b(id int primary key,x int,KEY fk_shared(x))", "CREATE TABLE other(id int primary key)", "CREATE TABLE unrelated(x int,CONSTRAINT fk_shared FOREIGN KEY(x) REFERENCES other(id))")
			}
			dst.exec(t, "INSERT INTO a VALUES(42)")
			opt := MigrationOptions{Whole: true, TargetDB: dst.name, IfExists: "replace", Concurrency: 2}
			if _, err := src.cl.Migrate(t.Context(), src.name, dst.cl, opt, nil, nil); err == nil || !strings.Contains(err.Error(), collision) {
				t.Fatalf("未报告冲突 %v", err)
			}
			dst.number(t, "SELECT id FROM a", 42)
			dst.exec(t, "DROP TABLE unrelated")
			if _, err := src.cl.Migrate(t.Context(), src.name, dst.cl, opt, nil, nil); err != nil {
				t.Fatal(err)
			}
			bad := "INSERT INTO a VALUES(1)"
			if kind == MySQL {
				bad = "INSERT INTO b VALUES(2,999)"
			}
			if _, err := dst.db.Exec(bad); err == nil {
				t.Fatalf("约束未生效 %s", bad)
			}
		})
	}
}

func TestLivePostgresExportRevision(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE TABLE public.items(v text)", "INSERT INTO public.items VALUES('public')", "CREATE SCHEMA shop", "CREATE TABLE shop.items(v text)", "INSERT INTO shop.items VALUES('shop')")
	query := func(s string) []Result {
		r, e := f.cl.Query(t.Context(), f.name, s, QueryOptions{Session: "q"})
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	reject := func(r Result) {
		p := filepath.Join(t.TempDir(), "out.csv")
		if _, err := f.cl.Export(t.Context(), f.name, ExportOptions{Query: r.SQL, Out: p, Session: "q", SessionRev: r.SessionRev}, nil); err == nil {
			t.Fatal("错误来源未拦截")
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("不应生成文件 %v", err)
		}
	}
	r := query("SET search_path TO shop; SELECT * FROM items; SELECT set_config /**/ ('search_path','public',false)")[1]
	if r.CanExport {
		t.Fatal("批次前部结果已失效")
	}
	reject(r)
	f.exec(t, "CREATE FUNCTION public.change_path() RETURNS text LANGUAGE sql AS $$ SELECT set_config('search_path','public',false) $$")
	r = query("SET search_path TO shop; SELECT * FROM items; SELECT public.change_path()")[1]
	if r.CanExport {
		t.Fatal("用户函数内变更搜索路径后仍可导出旧结果")
	}
	reject(r)
	same := query("SET search_path TO shop; SELECT * FROM items; SELECT COUNT(*) FROM items")
	if !same[1].CanExport || !same[2].CanExport {
		t.Fatal("同一搜索路径的多条查询应可导出")
	}
	r = query("SET search_path TO shop; SELECT * FROM items")[1]
	if !r.CanExport || r.SessionRev == 0 {
		t.Fatal("正常结果应允许导出")
	}
	query("SELECT set_config ('search_path','public',false)")
	reject(r)
	f.cl.DropSession("q")
	query("SET search_path TO public")
	reject(r)
}

func TestLiveMySQLTransactionBoundaries(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE items(id int primary key) ENGINE=InnoDB")
	f.restore(t, writeRestoreScript(t, "INSERT INTO items VALUES(1);"))
	f.number(t, "SELECT id FROM items", 1)
	rs, err := f.cl.Query(t.Context(), f.name, "SELECT * FROM items", QueryOptions{Session: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.cl.Export(t.Context(), f.name, ExportOptions{Session: "q", SessionRev: rs[0].SessionRev, Query: rs[0].SQL, Out: filepath.Join(t.TempDir(), "ok.csv")}, nil); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{
		"SET autocommit=0; INSERT INTO items VALUES(1); COMMIT;",
		"START TRANSACTION; INSERT INTO items VALUES(1); COMMIT AND CHAIN;",
		"SET @@session.autocommit=OFF; INSERT INTO items VALUES(1); COMMIT;",
		"/*!40101 SET AUTOCOMMIT=0 */; INSERT INTO items VALUES(1); COMMIT;",
	} {
		f.exec(t, "DELETE FROM items")
		p := writeRestoreScript(t, prefix+" INSERT INTO items VALUES(2);")
		res, err := f.cl.ImportSQL(t.Context(), f.name, ImportSQLOptions{File: p}, nil)
		if !errors.Is(err, errUncommittedTx) || res == nil || !res.UncommittedTx || res.LastSuccessfulStatement != 3 || res.LastSuccessfulOffset != int64(len(prefix)) {
			t.Fatalf("%s %+v %v", prefix, res, err)
		}
		f.number(t, "SELECT SUM(id) FROM items", 1)
	}
}

func TestLiveMySQLNonTxApplyProgress(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE users(id int primary key) ENGINE=MyISAM", "INSERT INTO users VALUES(1)")
	for _, prefix := range []int{0, 1} {
		stmts := []Stmt{{SQL: "INSERT INTO users VALUES(2)", One: true}, {SQL: "INSERT INTO users VALUES(1)", One: true}, {SQL: "INSERT INTO users VALUES(3)", One: true}}
		_, err := f.cl.ApplyTable(t.Context(), f.name, &TableInfo{Engine: "MyISAM"}, stmts[1-prefix:])
		var failure *nonTxApplyError
		if !errors.As(err, &failure) || failure.JSONDetail()["completed"] != prefix || failure.outcome != "not-applied" {
			t.Fatalf("prefix=%d err=%v", prefix, err)
		}
		f.number(t, "SELECT COUNT(*) FROM users", 1+prefix)
		f.number(t, "SELECT COUNT(*) FROM users WHERE id=3", 0)
	}
}

func TestLiveDumpLiteralTable(t *testing.T) {
	for _, kind := range []string{Postgres, MySQL} {
		t.Run(kind, func(t *testing.T) {
			f := newRestoreFixture(t, kind)
			dotted := Quote(kind, "public.items")
			f.exec(t, "CREATE TABLE items(id int primary key)", "INSERT INTO items VALUES(111)", "CREATE TABLE "+dotted+"(id int primary key)", "INSERT INTO "+dotted+" VALUES(222)")
			opt := DumpOptions{Data: true, Out: filepath.Join(t.TempDir(), "out.sql"), Tables: []string{"public.items"}, LiteralTables: true}
			if kind == Postgres {
				opt.Schema = "public"
			}
			if _, err := f.cl.Dump(t.Context(), f.name, opt, nil); err != nil {
				t.Fatal(err)
			}
			f.exec(t, "DELETE FROM "+dotted)
			f.restore(t, opt.Out)
			f.number(t, "SELECT id FROM "+dotted, 222)
			f.number(t, "SELECT id FROM items", 111)
			f.exec(t, "DROP TABLE "+dotted)
			if _, err := f.cl.Dump(t.Context(), f.name, opt, nil); err == nil {
				t.Fatal("原表已删除，不能转而导出同名对象")
			}
		})
	}
}
