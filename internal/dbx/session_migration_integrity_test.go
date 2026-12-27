package dbx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLiveMySQLTemporarySessionIsolation(t *testing.T) {
	a, b := newRestoreFixture(t, MySQL), newRestoreFixture(t, MySQL)
	a.exec(t, "CREATE TABLE items(id int PRIMARY KEY)", "INSERT INTO items VALUES(1)")
	b.exec(t, "CREATE TABLE items(id int PRIMARY KEY)", "INSERT INTO items VALUES(2)")
	for _, s := range []string{"USE " + b.name, "UPDATE items SET id=42", "SET autocommit=0; INSERT INTO items VALUES(88)", "COMMIT"} {
		if _, err := a.cl.Query(t.Context(), a.name, s, QueryOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	a.number(t, "SELECT COUNT(*) FROM "+a.name+".items", 1)
	a.number(t, "SELECT id FROM "+a.name+".items", 42)
	b.number(t, "SELECT id FROM "+b.name+".items", 2)
}

func TestLiveExportScopeDrift(t *testing.T) {
	for _, kind := range []string{MySQL, Postgres} {
		f := newRestoreFixture(t, kind)
		f.exec(t, "CREATE TABLE items(id int)", "INSERT INTO items VALUES (1)")
		query := func(s string) []Result {
			rs, err := f.cl.Query(t.Context(), f.name, s, QueryOptions{Session: "manual"})
			if err != nil {
				t.Fatal(err)
			}
			return rs
		}
		var r Result
		if kind == Postgres {
			f.exec(t, "CREATE SCHEMA shop", "CREATE TABLE shop.items(id int)", "INSERT INTO shop.items VALUES(2)", "CREATE FUNCTION public.use_public() RETURNS text LANGUAGE sql AS $$ SELECT set_config('search_path','public',false) $$")
			query("SET search_path TO shop")
			r = query("SELECT id,public.use_public() FROM items")[0]
		} else {
			r = query("SET @wanted=1; SELECT id FROM items WHERE id=@wanted; SELECT 2 INTO /**/ @wanted")[1]
		}
		if r.CanExport || r.SessionRev != 0 {
			t.Fatalf("%s %+v", kind, r)
		}
		p := filepath.Join(t.TempDir(), "out.csv")
		if _, err := f.cl.Export(t.Context(), f.name, ExportOptions{Query: r.SQL, Out: p, Session: "manual", SessionRev: r.SessionRev}, nil); err == nil {
			t.Fatal("上下文变化后仍能重放")
		}
		if !query("SELECT id FROM items")[0].CanExport {
			t.Fatal("正常查询仍应允许导出")
		}
	}
}

func TestLiveMySQLMigrationObjectConflicts(t *testing.T) {
	for _, kind := range []string{"trigger", "view", "routine", "retry"} {
		src, dst := newRestoreFixture(t, MySQL), newRestoreFixture(t, MySQL)
		src.exec(t, "CREATE TABLE app(id int primary key)", "CREATE TRIGGER set_label BEFORE INSERT ON app FOR EACH ROW SET NEW.id=NEW.id+100", "CREATE VIEW summary AS SELECT id FROM app", "CREATE FUNCTION plus_one(n INT) RETURNS INT DETERMINISTIC RETURN n+1")
		switch kind {
		case "trigger":
			dst.exec(t, "CREATE TABLE other(id int primary key)", "CREATE TRIGGER set_label BEFORE INSERT ON other FOR EACH ROW SET NEW.id=NEW.id+200")
		case "view":
			dst.exec(t, "CREATE TABLE summary(id int primary key)", "INSERT INTO summary VALUES(9)")
		case "routine":
			dst.exec(t, "CREATE FUNCTION plus_one(n INT) RETURNS INT DETERMINISTIC RETURN n+2")
		}
		opt := MigrationOptions{TargetDB: dst.name, Whole: true, IfExists: "skip"}
		if kind == "view" {
			opt.IfExists = "replace"
		}
		migrate := func() error { _, err := src.cl.Migrate(t.Context(), src.name, dst.cl, opt, nil, nil); return err }
		err := migrate()
		if kind == "retry" {
			if err != nil {
				t.Fatal(err)
			}
			dst.exec(t, "INSERT INTO app VALUES(1)")
			if err := migrate(); err != nil {
				t.Fatal("等价对象应能重试", err)
			}
			dst.number(t, "SELECT id FROM summary", 101)
			continue
		}
		if err == nil {
			t.Fatal(kind, "目标对象冲突未被拦截")
		}
		dst.number(t, "SELECT count(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='app'", 0)
		if kind == "view" {
			dst.number(t, "SELECT id FROM summary", 9)
		}
	}
}

func TestLiveGeneratedColumnMismatch(t *testing.T) {
	for _, kind := range []string{MySQL, Postgres} {
		src, dst := newRestoreFixture(t, kind), newRestoreFixture(t, kind)
		for i, f := range []restoreFixture{src, dst} {
			f.exec(t, fmt.Sprintf("CREATE TABLE orders(id int primary key,n int generated always as (id * %d) stored)", i+2))
		}
		src.exec(t, "INSERT INTO orders(id) VALUES(5)")
		dst.exec(t, "INSERT INTO orders(id) VALUES(6)")
		for _, dataOnly := range []bool{true, false} {
			opt := MigrationOptions{TargetDB: dst.name, Tables: []MigrationTable{{Name: "orders"}}, IfExists: "replace", DataOnly: dataOnly}
			_, err := src.cl.Migrate(t.Context(), src.name, dst.cl, opt, nil, nil)
			if err == nil || !strings.Contains(err.Error(), "生成列") {
				t.Fatal(kind, err)
			}
			dst.number(t, "SELECT n FROM orders WHERE id=6", 18)
		}
		dst.exec(t, "DROP TABLE orders", "CREATE TABLE orders(id int primary key,n int generated always as ( (id*2) ) stored)")
		opt := MigrationOptions{TargetDB: dst.name, Tables: []MigrationTable{{Name: "orders"}}, IfExists: "replace", DataOnly: true}
		if _, err := src.cl.Migrate(t.Context(), src.name, dst.cl, opt, nil, nil); err != nil {
			t.Fatal("等价表达式", kind, err)
		}
		dst.number(t, "SELECT n FROM orders WHERE id=5", 10)
	}
}

func TestLiveCSVBinaryRoundTrip(t *testing.T) {
	for _, kind := range []string{MySQL, Postgres} {
		f := newRestoreFixture(t, kind)
		schema := ""
		if kind == Postgres {
			schema = "public"
			f.exec(t, "CREATE TABLE items(k int, buf bytea, label text)", "INSERT INTO items VALUES(1,decode('00ff','hex'),'00ff'),(2,NULL,'n'),(3,''::bytea,'e')")
		} else {
			f.exec(t, "CREATE TABLE items(k int, buf blob,label text)", "INSERT INTO items VALUES(1,0x00ff,'00ff'),(2,NULL,'n'),(3,'','e')")
		}
		p := filepath.Join(t.TempDir(), "copy.csv")
		_, err := f.cl.Export(t.Context(), f.name, ExportOptions{Schema: schema, Table: "items", Out: p, NullMarker: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		opt := CSVImport{CSVOptions: CSVOptions{File: p, Header: true}, Schema: schema, Table: "items", Columns: []string{"k", "buf", "label"}, Truncate: true, NullMarker: true}
		if _, err := f.cl.ImportCSV(t.Context(), f.name, opt, nil); err == nil {
			t.Fatal("不能猜测二进制编码")
		}
		opt.BinaryEncoding = "hex"
		for _, batch := range []bool{false, true} {
			opt.BatchCommit = batch
			if _, err := f.cl.ImportCSV(t.Context(), f.name, opt, nil); err != nil {
				t.Fatal(err)
			}
			var value []byte
			if err := f.db.QueryRow("SELECT buf FROM items WHERE k=1 AND label='00ff'").Scan(&value); err != nil || fmt.Sprintf("%x", value) != "00ff" {
				t.Fatal(kind, err, value)
			}
			f.number(t, "SELECT COUNT(*) FROM items WHERE k=2 AND buf IS NULL", 1)
			f.number(t, "SELECT COUNT(*) FROM items WHERE k=3 AND octet_length(buf)=0", 1)
		}
		if err := os.WriteFile(p, []byte("k,buf,label\n4,ZZ,txt\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.cl.ImportCSV(t.Context(), f.name, opt, nil); err == nil {
			t.Fatal("无效十六进制")
		}
		f.number(t, "SELECT count(*) FROM items", 3)
		opt.BinaryEncoding = "text"
		if _, err := f.cl.ImportCSV(t.Context(), f.name, opt, nil); err != nil {
			t.Fatal(err)
		}
		f.number(t, "SELECT octet_length(buf) FROM items WHERE k=4", 2)
	}
}
