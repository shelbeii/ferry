package dbx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLiveIntegrityMySQLReplaceAtomic(t *testing.T) {
	a, b := newRestoreFixture(t, MySQL), newRestoreFixture(t, MySQL)
	for _, f := range []restoreFixture{a, b} {
		f.exec(t, "CREATE TABLE parent(id int primary key) ENGINE=InnoDB", "CREATE TABLE child(id int primary key,pid int,foreign key(pid) references parent(id)) ENGINE=InnoDB")
	}
	a.exec(t, "INSERT INTO parent VALUES(2)", "INSERT INTO child VALUES(2,2)")
	b.exec(t, "INSERT INTO parent VALUES(1)", "INSERT INTO child VALUES(1,1)")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err := a.cl.Migrate(ctx, a.name, b.cl, MigrationOptions{TargetDB: b.name, IfExists: "replace", Tables: []MigrationTable{{Name: "child"}, {Name: "parent"}}}, func(s string) {
		if s == "复制 child" {
			cancel()
		}
	}, nil)
	if err == nil || ctx.Err() == nil || len(r.Completed) != 0 {
		t.Fatalf("取消时已提交部分数据: %+v %v", r, err)
	}
	b.number(t, "SELECT id FROM parent", 1)
	b.number(t, "SELECT pid FROM child", 1)
	r, err = a.cl.Migrate(t.Context(), a.name, b.cl, MigrationOptions{TargetDB: b.name, IfExists: "replace", Tables: []MigrationTable{{Name: "child"}, {Name: "parent"}}}, nil, nil)
	if err != nil || len(r.Completed) != 2 || r.Rows != 2 {
		t.Fatalf("重试覆盖失败: %+v %v", r, err)
	}
	b.number(t, "SELECT id FROM parent", 2)
	b.number(t, "SELECT pid FROM child", 2)
	b.number(t, "SELECT count(*) FROM child c LEFT JOIN parent p ON p.id=c.pid WHERE p.id IS NULL", 0)
}

func reviewCSV(t *testing.T, f restoreFixture, table string, cols []string, path string, clear bool) (*ImportResult, error) {
	schema := ""
	if f.cl.Conn.Kind == Postgres {
		schema = "public"
	}
	return f.cl.ImportCSV(t.Context(), f.name, CSVImport{CSVOptions: CSVOptions{File: path, Header: true}, Schema: schema, Table: table, Columns: cols, Truncate: clear, NullMarker: true, BinaryEncoding: "hex"}, nil)
}

func TestLiveIntegrityCSVProtectDependents(t *testing.T) {
	for _, k := range []string{Postgres, MySQL} {
		t.Run(k, func(t *testing.T) {
			f := newRestoreFixture(t, k)
			f.exec(t, "CREATE TABLE orders(id int primary key)", "CREATE TABLE items(id int primary key,oid int,foreign key(oid) references orders(id) ON DELETE CASCADE)", "INSERT INTO orders VALUES(1)", "INSERT INTO items VALUES(1,1)")
			r, e := reviewCSV(t, f, "orders", []string{"id"}, writeRestoreScript(t, "id\n1\n"), true)
			if e == nil || !strings.Contains(e.Error(), "items") {
				t.Fatal(r, e)
			}
			f.number(t, "SELECT count(*) FROM items", 1)
		})
	}
}

func TestLiveIntegrityExpiredSessions(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE TABLE idlecheck(id int)")
	c := f.cl
	m := &Manager{clients: map[string]*Client{c.Conn.ID: c}}
	c.mu.Lock()
	c.users++
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.users--; c.mu.Unlock() }()
	for _, sid := range []string{"idle1", "idle2"} {
		if _, e := c.Query(t.Context(), f.name, "BEGIN; INSERT INTO idlecheck VALUES(1)", QueryOptions{Session: sid}); e != nil {
			t.Fatal(e)
		}
		c.mu.Lock()
		c.sessions[sid].lastUsed = time.Now().Add(-IdleClose - time.Minute)
		c.mu.Unlock()
	}
	m.reapIdle()
	r, e := c.Query(t.Context(), f.name, "COMMIT", QueryOptions{Session: "idle1"})
	t.Log(r, e)
	f.number(t, "SELECT count(*) FROM idlecheck", 0)
	if e == nil || len(r) > 0 {
		t.Error("原写入未生效却返回 committed")
	}
	r, e = c.Query(t.Context(), f.name, "INSERT INTO idlecheck VALUES(2); ROLLBACK", QueryOptions{Session: "idle2"})
	if e == nil {
		t.Fatal(r)
	}
	m.CloseSession(c.Conn.ID, "idle2")
	if _, err := c.Query(t.Context(), f.name, "SELECT 1", QueryOptions{Session: "idle2"}); err != nil {
		t.Fatal(err)
	}
	f.number(t, "SELECT count(*) FROM idlecheck WHERE id=2", 0)
}

func TestLiveIntegrityExpiredClient(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE TABLE idlecheck(id int)")
	m := &Manager{keep: true, clients: make(map[string]*Client)}
	defer m.Close("")
	conn := f.cl.Conn
	pass := os.Getenv("FERRY_TEST_PG_PASS")
	if pass == "" {
		pass = "postgres"
	}
	open := func() (*Client, func()) {
		cl, release, err := m.Open(t.Context(), &conn, pass, nil)
		if err != nil {
			t.Fatal(err)
		}
		return cl, release
	}
	c, release := open()
	o := QueryOptions{Session: "client-reaped"}
	_, err := c.Query(t.Context(), f.name, "BEGIN; INSERT INTO idlecheck VALUES(1)", o)
	release()
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.lastUsed = time.Now().Add(-IdleClose - time.Minute)
	c.mu.Unlock()
	m.reapIdle()
	next, done := open()
	defer done()
	if c == next {
		t.Fatal("客户端没有被回收")
	}
	for _, q := range []string{"COMMIT", "INSERT INTO idlecheck VALUES(2)"} {
		if _, err := next.Query(t.Context(), f.name, q, o); err == nil {
			t.Fatalf("过期窗口被复用 %s", q)
		}
	}
	m.CloseSession(conn.ID, o.Session)
	if _, err := next.Query(t.Context(), f.name, "INSERT INTO idlecheck VALUES(3)", o); err != nil {
		t.Fatal(err)
	}
	f.number(t, "SELECT sum(id) FROM idlecheck", 3)
}

func TestLiveIntegrityAnonymousPGIsolation(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE SCHEMA shop", "CREATE TABLE public.orders(id int)", "CREATE TABLE shop.orders(id int)", "INSERT INTO public.orders VALUES(10)", "INSERT INTO shop.orders VALUES(20)")
	for _, q := range []string{"SET search_path = shop", "SELECT * FROM orders", "UPDATE orders SET id=42"} {
		r, e := f.cl.Query(t.Context(), f.name, q, QueryOptions{})
		if e != nil {
			t.Fatal(e)
		}
		t.Log(r)
	}
	var public, shop int
	if err := f.db.QueryRow("SELECT p.id,s.id FROM public.orders p CROSS JOIN shop.orders s").Scan(&public, &shop); err != nil {
		t.Fatal(err)
	}
	t.Log("public", public, "shop", shop)
	f.number(t, "SELECT id FROM shop.orders", 20)
	f.number(t, "SELECT id FROM public.orders", 42)
}

func TestLiveIntegrityRestoreSequenceRollback(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE SEQUENCE sharedseq", "SELECT setval('sharedseq',5)", "CREATE TABLE witness(id int)", "INSERT INTO witness VALUES(1)")
	path := f.dump(t)
	b, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	i := strings.LastIndex(string(b), "COMMIT;")
	if i < 0 {
		t.Fatal("missing COMMIT")
	}
	bad := writeRestoreScript(t, string(b[:i])+"SELECT 1/0;\n"+string(b[i:]))
	f.exec(t, "SELECT setval('sharedseq',500)", "UPDATE witness SET id=2")
	r, e := f.cl.ImportSQL(t.Context(), f.name, ImportSQLOptions{File: bad}, nil)
	t.Log(r, e)
	if e == nil && r != nil && r.Failed == 0 {
		t.Fatal("未注入预期错误")
	}
	f.number(t, "SELECT id FROM witness", 2)
	f.number(t, "SELECT last_value FROM sharedseq", 500)
}

func TestLiveIntegritySelfReferencingIndex(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE TABLE tree(id int,parent int)", "CREATE UNIQUE INDEX uniq ON tree(id)", "ALTER TABLE tree ADD FOREIGN KEY(parent) REFERENCES tree(id)", "INSERT INTO tree VALUES(1,NULL)")
	f.restore(t, f.dump(t))
}

func TestMySQLSnapshotAutoIncrement(t *testing.T) {
	const base = "CREATE TABLE t (id int AUTO_INCREMENT) ENGINE=InnoDB"
	const comment = " COMMENT='AUTO_INCREMENT=2'"
	if mysqlSnapshotDDL(base+" AUTO_INCREMENT=124"+comment) != base+comment ||
		mysqlSnapshotDDL(base+comment) != base+comment {
		t.Fatal("比较表定义时误改列或注释")
	}
}

func TestLiveIntegrityDumpConcurrentInsert(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE shift(id int AUTO_INCREMENT PRIMARY KEY)", "INSERT INTO shift VALUES(NULL)")
	inserted := false
	_, err := f.cl.Dump(t.Context(), f.name, DumpOptions{Out: filepath.Join(t.TempDir(), "auto.sql"), Backup: true, Data: true}, func(msg string) {
		if !inserted && strings.Contains(msg, "shift") && strings.Contains(msg, "数据") {
			f.exec(t, "INSERT INTO shift VALUES(NULL)")
			inserted = true
		}
	})
	if err != nil || !inserted {
		t.Fatalf("正常并发写入应可备份 %t %v", inserted, err)
	}
}

func TestLiveIntegrityDumpDDLDrift(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE shift(id int primary key)", "INSERT INTO shift VALUES(1)")
	p := filepath.Join(t.TempDir(), "shift.sql")
	r, e := f.cl.Dump(t.Context(), f.name, DumpOptions{Out: p, Data: true, Backup: true, Tables: []string{"shift"}}, func(s string) {
		if strings.Contains(s, "shift") && strings.Contains(s, "数据") {
			f.exec(t, "ALTER TABLE shift ADD COLUMN msg text", "INSERT INTO shift VALUES(2,'new')")
		}
	})
	if e != nil {
		if !strings.Contains(e.Error(), "结构发生变化") {
			t.Fatal(e)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return
	}
	b, e := os.ReadFile(p)
	if e != nil {
		t.Fatal(e)
	}
	t.Log(r, string(b))
	if r.Rows == 2 && !strings.Contains(string(b), "'new'") {
		t.Error("含第二行但缺少 msg 值")
	}
}

func TestLiveIntegrityDomainRestore(t *testing.T) {
	a, b := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
	a.exec(t, "CREATE DOMAIN dollars AS numeric(10,2) DEFAULT 7 NOT NULL CHECK(VALUE>=0)",
		"CREATE TABLE sale(amount dollars)", "INSERT INTO sale VALUES(9)")
	path := a.dump(t)
	b.restore(t, path)
	b.number(t, "SELECT amount::int FROM sale", 9)
	b.exec(t, "INSERT INTO sale DEFAULT VALUES")
	b.number(t, "SELECT sum(amount)::int FROM sale", 16)
	for _, value := range []string{"NULL", "-1"} {
		if _, err := b.db.Exec("INSERT INTO sale VALUES(" + value + ")"); err == nil {
			t.Fatalf("域约束丢失 %s", value)
		}
	}
	b.restore(t, path)
	b.number(t, "SELECT count(*) FROM sale", 1)
	b.exec(t, "ALTER DOMAIN dollars DROP NOT NULL")
	if r, err := b.cl.ImportSQL(t.Context(), b.name, ImportSQLOptions{File: path}, nil); err == nil && (r == nil || r.Failed == 0) {
		t.Fatal("同名不同定义的域应阻断恢复")
	}
	b.number(t, "SELECT count(*) FROM sale", 1)
}

func TestLiveIntegrityDomainPreflight(t *testing.T) {
	a := newRestoreFixture(t, Postgres)
	a.exec(t, "CREATE FUNCTION check_amount(numeric) RETURNS bool LANGUAGE SQL AS 'SELECT $1>=0'", "CREATE DOMAIN dollars AS numeric(10,2) CHECK(check_amount(VALUE))", "CREATE TABLE sale(amount dollars)", "INSERT INTO sale VALUES(9)")
	_, e := a.cl.Dump(t.Context(), a.name, DumpOptions{Out: filepath.Join(t.TempDir(), "domain.sql"), Backup: true, Data: true}, nil)
	if e == nil || !strings.Contains(e.Error(), "dollars") {
		t.Fatal(e)
	}
}

func TestLiveIntegrityCSVTextBytes(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE notes(id int primary key,msg text)", "INSERT INTO notes VALUES(1,CONCAT('a',CHAR(0),'b')),(2,CONCAT('a',CHAR(13),CHAR(10),'b'))")
	p := filepath.Join(t.TempDir(), "notes.csv")
	if _, e := f.cl.Export(t.Context(), f.name, ExportOptions{Table: "notes", Format: "csv", Out: p, NullMarker: true}, nil); e != nil {
		t.Fatal(e)
	}
	if _, e := reviewCSV(t, f, "notes", []string{"id", "msg"}, p, true); e != nil {
		t.Fatal(e)
	}
	var got string
	if e := f.db.QueryRow("SELECT GROUP_CONCAT(HEX(msg) ORDER BY id) FROM notes").Scan(&got); e != nil {
		t.Fatal(e)
	}
	if got != "610062,610D0A62" {
		t.Errorf("got %s", got)
	}
}

func TestLiveIntegrityParallelSequenceResume(t *testing.T) {
	a, b := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
	a.exec(t, "CREATE TABLE a(id serial primary key)", "CREATE TABLE b(id serial primary key)", "INSERT INTO a DEFAULT VALUES", "INSERT INTO b DEFAULT VALUES")
	o := MigrationOptions{Whole: true, TargetDB: b.name, Concurrency: 2}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, e := a.cl.Migrate(ctx, a.name, b.cl, o, func(s string) {
		if s == "恢复索引、约束和其他对象" {
			cancel()
		}
	}, nil)
	t.Logf("first=%+v %v", r, e)
	if e == nil {
		t.Fatal("未命中中断点")
	}
	o.IfExists = "skip"
	r, e = a.cl.Migrate(t.Context(), a.name, b.cl, o, nil, nil)
	t.Logf("retry=%+v %v", r, e)
	if e != nil {
		t.Fatal(e)
	}
	b.exec(t, "INSERT INTO a DEFAULT VALUES")
}

func TestLiveIntegritySwitchDatabaseCleanup(t *testing.T) {
	b, a := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
	o := QueryOptions{Session: "switch-db"}
	if _, e := a.cl.Query(t.Context(), a.name, "BEGIN; SELECT 1", o); e != nil {
		t.Fatal(e)
	}
	pool, e := a.cl.pool(a.name, roleSession)
	if e != nil {
		t.Fatal(e)
	}
	old := a.cl.sessions[o.Session]
	defer old.conn.Close()
	if _, e := a.cl.Query(t.Context(), b.name, "SELECT 1", o); e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(time.Second)
	for pool.Stats().InUse > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond * 10)
	}
	if pool.Stats().InUse != 0 {
		var state string
		if e := a.db.QueryRow("SELECT state FROM pg_stat_activity WHERE pid=" + old.id).Scan(&state); e != nil {
			t.Fatal(e)
		}
		t.Errorf("in use %d, state %q", pool.Stats().InUse, state)
	}
}

func TestLiveIntegrityIndexLiteralDrift(t *testing.T) {
	a, b := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
	a.exec(t, "CREATE TABLE items(code text)", "CREATE UNIQUE INDEX idxcode ON items(code) WHERE code <> 'a  b'", "INSERT INTO items VALUES('abc')")
	b.exec(t, "CREATE TABLE items(code text)", "CREATE UNIQUE INDEX idxcode ON items(code) WHERE code <> 'a b'")
	r, e := a.cl.Migrate(t.Context(), a.name, b.cl, MigrationOptions{TargetDB: b.name, Tables: []MigrationTable{{Name: "items"}}}, nil, nil)
	t.Logf("result=%+v %v", r, e)
	if e == nil || !strings.Contains(e.Error(), "idxcode") {
		t.Fatal(e)
	}
	b.number(t, "SELECT count(*) FROM items", 0)
}

func TestLiveIntegrityProgramConflict(t *testing.T) {
	a, b := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
	a.exec(t, "CREATE TABLE app(id int)", "INSERT INTO app VALUES(1)", "CREATE VIEW v AS SELECT 1 AS n", "CREATE FUNCTION fn() RETURNS int LANGUAGE sql AS 'SELECT 1'")
	b.exec(t, "CREATE TABLE app(id int)", "INSERT INTO app VALUES(2)", "CREATE VIEW v AS SELECT 2 AS n", "CREATE FUNCTION fn() RETURNS int LANGUAGE sql AS 'SELECT 2'")
	r, e := a.cl.Migrate(t.Context(), a.name, b.cl, MigrationOptions{TargetDB: b.name, Whole: true, IfExists: "replace"}, nil, nil)
	t.Logf("result=%+v %v", r, e)
	if e == nil || !strings.Contains(e.Error(), "冲突") {
		t.Fatal(e)
	}
	b.number(t, "SELECT id FROM app", 2)
	b.exec(t, "DROP FUNCTION fn()")
	if _, err := a.cl.Migrate(t.Context(), a.name, b.cl, MigrationOptions{TargetDB: b.name, Whole: true, IfExists: "replace"}, nil, nil); err == nil || !strings.Contains(err.Error(), "冲突") {
		t.Fatal(err)
	}
	b.number(t, "SELECT id FROM app", 2)
}

func TestLiveIntegrityPGPersistence(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE UNLOGGED TABLE sample(id int)", "INSERT INTO sample VALUES(1)", "CREATE MATERIALIZED VIEW mv AS SELECT * FROM sample WITH NO DATA")
	f.restore(t, f.dump(t))
	f.number(t, "SELECT count(*) FROM pg_class WHERE (oid='sample'::regclass AND relpersistence='u') OR (oid='mv'::regclass AND NOT relispopulated)", 2)
}

func TestLiveIntegrityCSVBit(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE sample(id int primary key,flags BIT(8))", "INSERT INTO sample VALUES(1,65)")
	p := filepath.Join(t.TempDir(), "flags.csv")
	if _, e := f.cl.Export(t.Context(), f.name, ExportOptions{Table: "sample", Format: "csv", Out: p, NullMarker: true}, nil); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(p)
	if e != nil {
		t.Fatal(e)
	}
	t.Logf("CSV %q", b)
	if _, e := reviewCSV(t, f, "sample", []string{"id", "flags"}, p, true); e != nil {
		t.Fatal(e)
	}
	f.number(t, "SELECT flags+0 FROM sample", 65)
}

func TestLiveIntegrityCSVSerial(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE TABLE orders(id serial primary key)")
	r, e := reviewCSV(t, f, "orders", []string{"id"}, writeRestoreScript(t, "id\n1\n"), false)
	if e != nil {
		t.Fatal(e)
	}
	t.Logf("result=%+v", r)
	f.exec(t, "INSERT INTO orders DEFAULT VALUES")
	f.number(t, "SELECT max(id) FROM orders", 2)
	f.exec(t, "ALTER SEQUENCE orders_id_seq RESTART WITH 100")
	if _, err := reviewCSV(t, f, "orders", []string{"id"}, writeRestoreScript(t, "id\n3\n"), false); err != nil {
		t.Fatal(err)
	}
	f.number(t, "SELECT nextval('orders_id_seq')", 100)
	f.exec(t, "CREATE TABLE backwards(id int GENERATED BY DEFAULT AS IDENTITY (INCREMENT BY -3 START WITH -1) PRIMARY KEY)")
	if _, err := reviewCSV(t, f, "backwards", []string{"id"}, writeRestoreScript(t, "id\n-8\n"), false); err != nil {
		t.Fatal(err)
	}
	f.number(t, "SELECT nextval('backwards_id_seq')", -10)
	f.exec(t, "CREATE TABLE others(id int DEFAULT nextval('orders_id_seq'))")
	if _, err := reviewCSV(t, f, "orders", []string{"id"}, writeRestoreScript(t, "id\n500\n"), false); err == nil || !strings.Contains(err.Error(), "共享") {
		t.Fatal(err)
	}
	f.number(t, "SELECT count(*) FROM orders WHERE id=500", 0)
	f.number(t, "SELECT nextval('orders_id_seq')", 101)
}
