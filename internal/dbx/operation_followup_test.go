package dbx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRetireBusySession(t *testing.T) {
	s := newSession("db", nil, "pid")
	if !s.tryLock() {
		t.Fatal("未取得会话锁")
	}
	defer s.unlock()
	c := &Client{Conn: Conn{ID: "active"}, sessions: map[string]*session{"tab": s}, users: 1}
	m := &Manager{clients: map[string]*Client{c.Conn.ID: c}}
	m.Retire(c.Conn.ID, c)
	if c.closed || !m.expiredSessions[c.Conn.ID]["tab"] {
		t.Fatal("应保留失效标记且不中断正在运行的语句")
	}
	if _, _, _, _, err := c.acquireSessionRef(t.Context(), "new-tab", "db"); !errors.Is(err, errSessionExpired) {
		t.Fatalf("已淘汰的实例不能为旧窗口建立新会话 %v", err)
	}
	m.CloseSession(c.Conn.ID, "tab")
	if len(m.expiredSessions) != 0 {
		t.Fatal("已关闭窗口的标记未清理")
	}
}

func TestLiveIntegrityLostSession(t *testing.T) {
	for _, mode := range []string{"ping", "statement", "export", "retire", "invalidate"} {
		t.Run(mode, func(t *testing.T) {
			f := newRestoreFixture(t, Postgres)
			f.exec(t, "CREATE TABLE probe(id int)")
			m := &Manager{keep: true, clients: make(map[string]*Client)}
			c, release, err := m.Open(t.Context(), &f.cl.Conn, f.cl.password, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			defer m.Close("")
			o := QueryOptions{Session: "lost"}
			if _, err := c.Query(t.Context(), f.name, "BEGIN; INSERT INTO probe VALUES(1)", o); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			s := c.sessions[o.Session]
			if mode == "ping" {
				s.lastUsed = time.Now().Add(-time.Minute)
			}
			c.mu.Unlock()
			switch mode {
			case "retire", "invalidate":
				release()
				if mode == "retire" {
					m.Retire(c.Conn.ID, c)
				} else {
					m.InvalidateAll()
				}
				next, done, err := m.Open(t.Context(), &c.Conn, c.password, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer done()
				c = next
			default:
				f.exec(t, "SELECT pg_terminate_backend("+s.id+",5000)")
				if mode == "export" {
					if _, _, release, err := c.acquireExistingSession(t.Context(), o.Session, f.name); err == nil {
						release()
						t.Fatal("导出复用了失效连接")
					}
				} else if r, err := c.Query(t.Context(), f.name, "SELECT 1", o); err == nil {
					t.Fatalf("断线后无报错 %+v", r)
				}
			}
			for _, q := range []string{"COMMIT", "INSERT INTO probe VALUES(2)"} {
				if r, err := c.Query(t.Context(), f.name, q, o); !errors.Is(err, errSessionExpired) {
					t.Errorf("会话失效后仍能执行 %s %+v %v", q, r, err)
				}
			}
			m.CloseSession(c.Conn.ID, o.Session)
			if _, err := c.Query(t.Context(), f.name, "INSERT INTO probe VALUES(3)", o); err != nil {
				t.Fatal(err)
			}
			f.number(t, "SELECT sum(id) FROM probe", 3)
		})
	}
}

func TestLiveIntegrityPGLateDependency(t *testing.T) {
	for _, concurrency := range []int{1, 2} {
		t.Run(fmt.Sprint(concurrency), func(t *testing.T) {
			a, b := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
			for _, f := range []restoreFixture{a, b} {
				f.exec(t, "CREATE TABLE orders(id int primary key)", "CREATE TABLE other(id int)")
			}
			a.exec(t, "INSERT INTO orders VALUES (2)")
			b.exec(t, "INSERT INTO orders VALUES (1)", "CREATE TABLE items(oid int)", "INSERT INTO items VALUES(1)", "SET lock_timeout='3s'")
			changed := false
			r, err := a.cl.Migrate(t.Context(), a.name, b.cl, MigrationOptions{Concurrency: concurrency, TargetDB: b.name, IfExists: "replace", Tables: []MigrationTable{{Name: "orders"}, {Name: "other"}}}, func(msg string) {
				if msg == "准备目标表" {
					b.exec(t, "ALTER TABLE items ADD FOREIGN KEY(oid) REFERENCES orders(id) ON DELETE CASCADE")
					changed = true
				}
			}, nil)
			if !changed || err == nil || !strings.Contains(err.Error(), "items") {
				t.Errorf("外键复核失败 %+v %v", r, err)
			}
			b.number(t, "SELECT count(*) FROM items", 1)
			b.number(t, "SELECT id FROM orders", 1)
		})
	}
}

func TestLiveIntegrityCSVUpdateCascade(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE TABLE orders(id int primary key,code int unique,amount int)", "CREATE TABLE items(code int references orders(code) ON UPDATE CASCADE)", "INSERT INTO orders VALUES(1,2,3)", "INSERT INTO items VALUES(2)")
	o := CSVImport{CSVOptions: CSVOptions{File: writeRestoreScript(t, "id,code\n1,9\n"), Header: true}, Schema: "public", Table: "orders", Columns: []string{"id", "code"}, Conflict: "replace"}
	if r, err := f.cl.ImportCSV(t.Context(), f.name, o, nil); err == nil || !strings.Contains(err.Error(), "items") {
		t.Errorf("未保护关联表 %+v %v", r, err)
	}
	f.number(t, "SELECT code FROM items", 2)
	o.Columns[1] = "amount"
	if _, err := f.cl.ImportCSV(t.Context(), f.name, o, nil); err != nil {
		t.Fatal(err)
	}
	f.number(t, "SELECT amount FROM orders", 9)
}

func TestLiveIntegrityCSVNextBatch(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE orders(id int primary key)", "CREATE TABLE items(oid int)")
	var rows strings.Builder
	rows.WriteString("id\n")
	for i := 1; i <= 5000; i++ {
		fmt.Fprintln(&rows, i)
	}
	rows.WriteString("1\n")
	o := CSVImport{CSVOptions: CSVOptions{File: writeRestoreScript(t, rows.String()), Header: true}, Table: "orders", Columns: []string{"id"}, Conflict: "replace", Truncate: true, BatchCommit: true}
	old := csvProgressInterval
	csvProgressInterval = 0
	defer func() { csvProgressInterval = old }()
	changed := false
	r, err := f.cl.ImportCSV(t.Context(), f.name, o, func(_, _, read int64) {
		if !changed && read == 5000 {
			changed = true
			f.exec(t, "ALTER TABLE items ADD FOREIGN KEY(oid) REFERENCES orders(id) ON DELETE CASCADE", "INSERT INTO items VALUES(1)")
		}
	})
	if !changed || err == nil || !strings.Contains(err.Error(), "items") {
		t.Fatalf("未重新核对下一批次 %+v %v", r, err)
	}
	f.number(t, "SELECT count(*) FROM orders", 5000)
	f.number(t, "SELECT count(*) FROM items", 1)
}

func TestLiveIntegrityCSVWideBit(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE sample(id int primary key, flags bit(64))", "INSERT INTO sample VALUES(1,18446744073709551615),(2,0),(3,NULL)")
	p := filepath.Join(t.TempDir(), "wide.csv")
	if _, err := f.cl.Export(t.Context(), f.name, ExportOptions{Table: "sample", Format: "csv", Out: p, NullMarker: true}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := reviewCSV(t, f, "sample", []string{"id", "flags"}, p, true); err != nil {
		t.Fatal(err)
	}
	f.number(t, "SELECT count(*) FROM sample WHERE (id=1 AND HEX(flags)='FFFFFFFFFFFFFFFF') OR (id=2 AND flags+0=0) OR (id=3 AND flags IS NULL)", 3)
}

func TestLiveIntegrityDumpColumnTypeDrift(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE drift(id int primary key)", "INSERT INTO drift VALUES(1)")
	p := filepath.Join(t.TempDir(), "drift.sql")
	_, err := f.cl.Dump(t.Context(), f.name, DumpOptions{Out: p, Backup: true, Data: true}, func(msg string) {
		if strings.Contains(msg, "drift") && strings.Contains(msg, "数据") {
			f.exec(t, "ALTER TABLE drift MODIFY COLUMN id bigint NOT NULL")
		}
	})
	if err == nil || !strings.Contains(err.Error(), "结构发生变化") {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("未清理失败备份 %v", err)
	}
}

func TestLiveIntegrityMySQLLateDependency(t *testing.T) {
	a, b := newRestoreFixture(t, MySQL), newRestoreFixture(t, MySQL)
	a.exec(t, "CREATE TABLE orders(id int primary key)", "INSERT INTO orders VALUES(2)")
	b.exec(t, "CREATE TABLE orders(id int primary key)", "INSERT INTO orders VALUES(1)", "CREATE TABLE items(oid int)", "INSERT INTO items VALUES(1)")
	changed := false
	r, err := a.cl.Migrate(t.Context(), a.name, b.cl, MigrationOptions{TargetDB: b.name, IfExists: "replace", Tables: []MigrationTable{{Name: "orders"}}}, func(msg string) {
		if msg == "准备目标表" {
			b.exec(t, "ALTER TABLE items ADD FOREIGN KEY(oid) REFERENCES orders(id) ON DELETE CASCADE")
			changed = true
		}
	}, nil)
	if !changed || err == nil || !strings.Contains(err.Error(), "items") || len(r.Completed) != 0 {
		t.Errorf("外键复核失败 %+v %v", r, err)
	}
	b.number(t, "SELECT count(*) FROM items", 1)
	b.number(t, "SELECT id FROM orders", 1)
}

func TestLiveIntegrityCSVImplicitDelete(t *testing.T) {
	f := newRestoreFixture(t, MySQL)
	f.exec(t, "CREATE TABLE orders(id int primary key)", "CREATE TABLE items(oid int, FOREIGN KEY(oid) REFERENCES orders(id) ON DELETE CASCADE)", "INSERT INTO orders VALUES(1)", "INSERT INTO items VALUES(1)")
	o := CSVImport{CSVOptions: CSVOptions{File: writeRestoreScript(t, "id\n1\n"), Header: true}, Table: "orders", Columns: []string{"id"}, Conflict: "replace"}
	for _, batch := range []bool{false, true} {
		o.BatchCommit = batch
		r, err := f.cl.ImportCSV(t.Context(), f.name, o, nil)
		if err == nil || !strings.Contains(err.Error(), "items") {
			t.Errorf("batch=%t: %+v %v", batch, r, err)
		}
		f.number(t, "SELECT count(*) FROM items", 1)
	}
	o.Conflict = "skip"
	if _, err := f.cl.ImportCSV(t.Context(), f.name, o, nil); err != nil {
		t.Fatal(err)
	}
	f.number(t, "SELECT count(*) FROM items", 1)
}

func TestLiveIntegrityExistingSharedSequenceCancel(t *testing.T) {
	a, b := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
	for _, f := range []restoreFixture{a, b} {
		f.exec(t, "CREATE SEQUENCE shared", "CREATE TABLE a(id int default nextval('shared') primary key)", "CREATE TABLE b(id int default nextval('shared') primary key)")
	}
	a.exec(t, "INSERT INTO a DEFAULT VALUES", "INSERT INTO b DEFAULT VALUES")
	b.exec(t, "INSERT INTO a VALUES(20)", "INSERT INTO b VALUES(21)", "ALTER SEQUENCE shared RESTART WITH 22")
	o := MigrationOptions{Whole: true, TargetDB: b.name, Concurrency: 2, IfExists: "replace"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err := a.cl.Migrate(ctx, a.name, b.cl, o, func(msg string) {
		if msg == "恢复索引、约束和其他对象" {
			cancel()
		}
	}, nil)
	if err == nil || ctx.Err() == nil || len(r.Completed) != 0 {
		t.Fatalf("旧序列与两表未共同回滚 %+v %v", r, err)
	}
	b.number(t, "SELECT id FROM a", 20)
	b.number(t, "SELECT id FROM b", 21)
	b.number(t, "SELECT nextval('shared')", 22)
	if _, err := a.cl.Migrate(t.Context(), a.name, b.cl, o, nil, nil); err != nil {
		t.Fatal(err)
	}
	b.number(t, "INSERT INTO a DEFAULT VALUES RETURNING id", 3)
	b.number(t, "INSERT INTO b DEFAULT VALUES RETURNING id", 4)
}

func TestLiveIntegritySharedSequenceResume(t *testing.T) {
	a, b := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
	a.exec(t, "CREATE SEQUENCE shared", "CREATE TABLE a(id int default nextval('shared') primary key)", "CREATE TABLE b(id int default nextval('shared') primary key)", "INSERT INTO a DEFAULT VALUES", "INSERT INTO b DEFAULT VALUES")
	o := MigrationOptions{Whole: true, TargetDB: b.name, Concurrency: 2}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err := a.cl.Migrate(ctx, a.name, b.cl, o, func(msg string) {
		if msg == "恢复索引、约束和其他对象" {
			cancel()
		}
	}, nil)
	if err == nil || ctx.Err() == nil || len(r.Completed) != 2 {
		t.Fatalf("未命中并行提交后的中断点 %+v %v", r, err)
	}
	o.IfExists = "skip"
	if _, err := a.cl.Migrate(t.Context(), a.name, b.cl, o, nil, nil); err != nil {
		t.Fatal(err)
	}
	b.exec(t, "INSERT INTO a DEFAULT VALUES", "INSERT INTO b DEFAULT VALUES")
	b.number(t, "SELECT max(id) FROM a", 3)
	b.number(t, "SELECT max(id) FROM b", 4)
}

func TestLiveIntegrityCSVChangedDefault(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE TABLE orders(id serial primary key)", "CREATE SEQUENCE replacement", "ALTER TABLE orders ALTER COLUMN id SET DEFAULT nextval('replacement')")
	if _, err := reviewCSV(t, f, "orders", []string{"id"}, writeRestoreScript(t, "id\n1\n"), false); err == nil {
		t.Error("不应推进与默认值无关的 OWNED BY 序列")
	}
	f.number(t, "SELECT count(*) FROM orders", 0)
	f.number(t, "SELECT nextval('orders_id_seq')", 1)
	f.number(t, "SELECT nextval('replacement')", 1)
}

func TestLiveIntegrityCSVAlwaysIdentity(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE TABLE orders(id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY)")
	o := CSVImport{CSVOptions: CSVOptions{File: writeRestoreScript(t, "id\n6\n"), Header: true}, Schema: "public", Table: "orders", Columns: []string{"id"}, BatchCommit: true}
	if _, err := f.cl.ImportCSV(t.Context(), f.name, o, nil); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "INSERT INTO orders DEFAULT VALUES")
	f.number(t, "SELECT max(id) FROM orders", 7)
}

func TestLiveIntegrityPGStorageConflict(t *testing.T) {
	for _, tc := range []struct{ name, src, dst string }{
		{"logged", "CREATE UNLOGGED TABLE sample(id int)", "CREATE TABLE sample(id int)"},
		{"populated", "CREATE MATERIALIZED VIEW mv AS SELECT 1 AS n WITH NO DATA", "CREATE MATERIALIZED VIEW mv AS SELECT 1 AS n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
			a.exec(t, tc.src, "CREATE TABLE app(id int)", "INSERT INTO app VALUES(2)")
			b.exec(t, tc.dst, "CREATE TABLE app(id int)", "INSERT INTO app VALUES(1)")
			if r, err := a.cl.Migrate(t.Context(), a.name, b.cl, MigrationOptions{Whole: true, TargetDB: b.name, IfExists: "replace"}, nil, nil); err == nil {
				t.Errorf("目标结构不一致却已覆盖 %+v", r)
			}
			b.number(t, "SELECT id FROM app", 1)
		})
	}
}
