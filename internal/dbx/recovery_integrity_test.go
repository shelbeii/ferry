package dbx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLiveDisconnectStopsTransactionBatch(t *testing.T) {
	for _, kind := range []string{MySQL, Postgres} {
		for _, batch := range []string{
			"SELECT COUNT(*) FROM items; INSERT INTO items VALUES(2); ROLLBACK",
			"INSERT INTO items VALUES(2); ROLLBACK",
		} {
			for _, idle := range []bool{false, true} {
				f := newRestoreFixture(t, kind)
				f.exec(t, "CREATE TABLE items(id int PRIMARY KEY)")
				query := func(sql string) ([]Result, error) {
					return f.cl.Query(t.Context(), f.name, sql, QueryOptions{Session: "manual"})
				}
				if _, err := query("BEGIN; INSERT INTO items VALUES (1)"); err != nil {
					t.Fatal(err)
				}
				f.cl.mu.Lock()
				sess := f.cl.sessions["manual"]
				id := sess.id
				if idle {
					sess.lastUsed = time.Now().Add(-time.Minute)
				}
				f.cl.mu.Unlock()
				if kind == Postgres {
					f.exec(t, "SELECT pg_terminate_backend("+id+")")
				} else {
					f.exec(t, "KILL CONNECTION "+id)
				}
				time.Sleep(100 * time.Millisecond)
				r, err := query(batch)
				if err == nil || (!idle && len(r) != len(Split(kind, batch))) {
					t.Fatalf("%s idle=%v: %+v %v", kind, idle, r, err)
				}
				for i, result := range r {
					if (i == 0 && result.State != "failed") || (i > 0 && result.State != "skipped") {
						t.Fatalf("%s idle=%v: %+v", kind, idle, r)
					}
				}
				f.number(t, "SELECT count(*) FROM items", 0)
			}
		}
	}
}

func TestLivePartialDumpSequenceScope(t *testing.T) {
	f := newRestoreFixture(t, Postgres)
	f.exec(t, "CREATE SEQUENCE ticket", "CREATE TABLE ledger(id int DEFAULT nextval('ticket') PRIMARY KEY)", "INSERT INTO ledger DEFAULT VALUES", "CREATE TABLE shipments(note text DEFAULT 'ticket issued')", "CREATE SEQUENCE shared", "CREATE SCHEMA counters", "CREATE SEQUENCE counters.ticket START 90", "CREATE TABLE labels(id int DEFAULT nextval('shared'), n int DEFAULT nextval('counters.ticket'))", "INSERT INTO labels DEFAULT VALUES")
	p := filepath.Join(t.TempDir(), "part.sql")
	_, err := f.cl.Dump(t.Context(), f.name, DumpOptions{Out: p, Tables: []string{"shipments", "labels"}, Data: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil || strings.Contains(string(b), `"public"."ticket"`) {
		t.Fatal(string(b), err)
	}
	f.exec(t, "INSERT INTO ledger DEFAULT VALUES", "SELECT nextval('shared')")
	f.restore(t, p)
	f.number(t, "INSERT INTO ledger DEFAULT VALUES RETURNING id", 3)
	f.number(t, "SELECT nextval('shared')", 3)
	dst := newRestoreFixture(t, Postgres)
	dst.restore(t, p)
	dst.number(t, "INSERT INTO labels DEFAULT VALUES RETURNING id", 2)
	dst.number(t, "SELECT max(n) FROM labels", 91)
}

func TestLiveSkipKeepsRestartedSequence(t *testing.T) {
	for _, whole := range []bool{true, false} {
		src, dst := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
		src.exec(t, "CREATE TABLE orders(id SERIAL PRIMARY KEY)", "INSERT INTO orders DEFAULT VALUES", "CREATE SEQUENCE shared")
		dst.exec(t, "CREATE TABLE orders(id SERIAL PRIMARY KEY)", "INSERT INTO orders DEFAULT VALUES", "INSERT INTO orders DEFAULT VALUES", "INSERT INTO orders DEFAULT VALUES", "ALTER SEQUENCE orders_id_seq RESTART WITH 4", "CREATE SEQUENCE shared", "ALTER SEQUENCE shared RESTART WITH 19")
		opts := MigrationOptions{Whole: whole, TargetDB: dst.name, IfExists: "skip"}
		if !whole {
			opts.Tables = []MigrationTable{{Schema: "public", Name: "orders"}}
		}
		r, err := src.cl.Migrate(t.Context(), src.name, dst.cl, opts, nil, nil)
		if err != nil || len(r.Skipped) != 1 {
			t.Fatal(r, err)
		}
		dst.number(t, "INSERT INTO orders DEFAULT VALUES RETURNING id", 4)
		dst.number(t, "SELECT nextval('shared')", 19)
	}
}

func TestLiveMySQLPartialChildRestore(t *testing.T) {
	for _, mode := range []string{"schema", "data", "dump"} {
		src, dst := newRestoreFixture(t, MySQL), newRestoreFixture(t, MySQL)
		for i, f := range []restoreFixture{src, dst} {
			f.exec(t, "CREATE TABLE customer(id int primary key)", "CREATE TABLE orders(id int primary key,cid int,CONSTRAINT fk_customer FOREIGN KEY(cid) REFERENCES customer(id))")
			id := []string{"1", "2"}[i]
			f.exec(t, "INSERT INTO customer VALUES("+id+")", "INSERT INTO orders VALUES(10,"+id+")")
		}
		if mode == "dump" {
			p := filepath.Join(t.TempDir(), "one.sql")
			_, err := src.cl.Dump(t.Context(), src.name, DumpOptions{Tables: []string{"orders"}, Data: true, Out: p}, nil)
			if err != nil {
				t.Fatal(err)
			}
			dst.blocked(t, p)
		} else {
			opt := MigrationOptions{TargetDB: dst.name, Tables: []MigrationTable{{Name: "orders"}}, DataOnly: mode == "data", IfExists: "replace"}
			if _, err := src.cl.Migrate(t.Context(), src.name, dst.cl, opt, nil, nil); err == nil {
				t.Fatal(mode, "应阻止孤儿行")
			}
		}
		dst.number(t, "SELECT cid FROM orders WHERE id=10", 2)
	}
}

func TestLiveCSVNonTransactionalRollback(t *testing.T) {
	for _, engine := range []string{"MyISAM", "InnoDB"} {
		for _, batch := range []bool{false, true} {
			f := newRestoreFixture(t, MySQL)
			f.exec(t, "CREATE TABLE orders(id int primary key,n int not null) ENGINE="+engine, "INSERT INTO orders VALUES(42,99)")
			p := filepath.Join(t.TempDir(), "order.csv")
			if err := os.WriteFile(p, []byte("id,n\n1,10\n2,invalid\n"), 0600); err != nil {
				t.Fatal(err)
			}
			o := CSVImport{CSVOptions: CSVOptions{File: p, Header: true}, Table: "orders", Columns: []string{"id", "n"}, Truncate: true, BatchCommit: batch}
			prev, err := PreviewCSV(o.CSVOptions)
			if err != nil {
				t.Fatal(err)
			}
			o.PreviewID = prev.PreviewID
			if _, err := f.cl.ImportCSV(t.Context(), f.name, o, nil); err == nil {
				t.Fatal(engine, batch, "应失败")
			}
			f.number(t, "SELECT count(*) FROM orders", 1)
			f.number(t, "SELECT n FROM orders WHERE id=42", 99)
		}
	}
}

func TestLivePGBCEraRoundTrip(t *testing.T) {
	src, dst := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
	src.exec(t, "CREATE TABLE dates(d date, ts timestamp, tz timestamptz)",
		"INSERT INTO dates VALUES ('0004-05-05 BC','0004-05-05 10:00:00.123456 BC','0004-05-05 10:00+00 BC'), ('0001-02-29 BC','0001-02-29 11:00 BC','0001-02-29 11:00+00 BC'), ('0001-01-01','0001-01-01','0001-01-01 00:00+00')")
	dst.restore(t, src.dump(t))
	const q = "SELECT string_agg(d::text||ts::text||(tz AT TIME ZONE 'UTC')::text, ',' ORDER BY d) FROM dates"
	var want, got string
	if err := src.db.QueryRow(q).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if err := dst.db.QueryRow(q).Scan(&got); err != nil || want != got {
		t.Fatalf("want=%s got=%s err=%v", want, got, err)
	}
}

func TestLivePGIdentitySequenceOptions(t *testing.T) {
	for _, spec := range []string{"ALWAYS AS IDENTITY (START WITH 10 INCREMENT BY 10)", "BY DEFAULT AS IDENTITY (INCREMENT BY -1 START WITH -10)", "ALWAYS AS IDENTITY (START WITH 5 INCREMENT BY 3 MINVALUE 2 MAXVALUE 9 CYCLE)", "BY DEFAULT AS IDENTITY (START WITH 37 CACHE 8)"} {
		src, dst := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
		src.exec(t, "CREATE TABLE ids(id integer GENERATED "+spec+")")
		if !strings.Contains(spec, "CACHE 8") {
			src.exec(t, "INSERT INTO ids DEFAULT VALUES")
		}
		dst.restore(t, src.dump(t))
		const params = "SELECT concat_ws(',',seqstart,seqincrement,seqmax,seqmin,seqcache,seqcycle) FROM pg_sequence WHERE seqrelid=pg_get_serial_sequence('ids','id')::regclass"
		var left, right string
		if err := src.db.QueryRow(params).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if err := dst.db.QueryRow(params).Scan(&right); err != nil || left != right {
			t.Fatal(spec, left, right, err)
		}
		for range 3 {
			var want int
			const q = "INSERT INTO ids DEFAULT VALUES RETURNING id"
			if err := src.db.QueryRow(q).Scan(&want); err != nil {
				t.Fatal(err)
			}
			dst.number(t, q, want)
		}
	}
}

func TestLivePGDumpRejectsLossyHierarchy(t *testing.T) {
	for _, ddl := range [][]string{
		{"CREATE TABLE stats(k int) PARTITION BY RANGE(k)", "CREATE TABLE stats1 PARTITION OF stats FOR VALUES FROM (1) TO (10)"},
		{"CREATE TABLE parent(k int)", "CREATE TABLE child(extra int) INHERITS(parent)"},
	} {
		f := newRestoreFixture(t, Postgres)
		f.exec(t, ddl...)
		p := filepath.Join(t.TempDir(), "full.sql")
		_, err := f.cl.Dump(t.Context(), f.name, DumpOptions{Out: p, Data: true, Backup: true}, nil)
		if err == nil || !strings.Contains(err.Error(), "pg_dump") {
			t.Fatal(err)
		}
		if _, e := os.Stat(p); !os.IsNotExist(e) {
			t.Fatal("不应留下残缺备份", e)
		}
	}
}

func TestLivePGDumpTablelessSchema(t *testing.T) {
	for _, withTable := range []bool{false, true} {
		src, dst := newRestoreFixture(t, Postgres), newRestoreFixture(t, Postgres)
		if withTable {
			src.exec(t, "CREATE TABLE orders(id integer)")
		}
		src.exec(t, "CREATE SCHEMA util", "CREATE SEQUENCE util.numbering START 12", "CREATE FUNCTION util.price() RETURNS integer LANGUAGE sql AS 'SELECT 42'", "CREATE TYPE util.size AS ENUM ('big','small')")
		dst.restore(t, src.dump(t))
		dst.number(t, "SELECT util.price()", 42)
		dst.number(t, "SELECT nextval('util.numbering')", 12)
		dst.number(t, "SELECT cardinality(enum_range(NULL::util.size))", 2)
	}
}

func TestLiveMySQLRestoreRoutineBeforeView(t *testing.T) {
	for _, existing := range []bool{false, true} {
		src, dst := newRestoreFixture(t, MySQL), newRestoreFixture(t, MySQL)
		src.exec(t, "CREATE TABLE orders(id int primary key)", "INSERT INTO orders VALUES(123)", "CREATE FUNCTION inc(n INT) RETURNS INT DETERMINISTIC RETURN n+1", "CREATE VIEW v AS SELECT inc(id) AS n FROM orders")
		if existing {
			dst.exec(t, "CREATE TABLE orders(id int primary key)", "INSERT INTO orders VALUES(456)")
		}
		dst.restore(t, src.dump(t))
		dst.number(t, "SELECT n FROM v", 124)
	}
}
