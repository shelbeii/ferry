package dbx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

func TestKingbasePostgresProtocolParity(t *testing.T) {
	// 1. 未闭合的 dollar-quote 在 Kingbase 下与 Postgres 一致，不应被分号拆散。
	src := "CREATE FUNCTION f() RETURNS int AS $body$ SELECT 1; SELECT 2;"
	got := Split(Kingbase, src)
	if len(got) != 1 {
		t.Fatalf("Kingbase 未闭合 dollar-quote 被拆分：%#v", got)
	}
	// 2. INSERT ... RETURNING 在 Kingbase 下应识别为返回结果集。
	if !returnsRows(Kingbase, "INSERT INTO items(name) VALUES ('ok') RETURNING id") {
		t.Fatal("Kingbase INSERT ... RETURNING 应识别为 returnsRows=true")
	}
	if returnsRows(Kingbase, "INSERT INTO items(name) VALUES ('ok')") {
		t.Fatal("普通 INSERT 不应识别为 returnsRows=true")
	}
}

func TestCSVBatchCommitCancelWrapsCommittedRows(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FERRY_HOME", filepath.Join(dir, "ferry"))
	dbFile := filepath.Join(dir, "test.sqlite")
	db, err := sqlitedriver.Open(sqliteURI(dbFile, "rwc"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT)"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	var buf bytes.Buffer
	buf.WriteString("id,name\n")
	for i := 1; i <= 12000; i++ {
		fmt.Fprintf(&buf, "%d,secret_val_%d\n", i, i)
	}
	csvPath := filepath.Join(dir, "rows.csv")
	if err := os.WriteFile(csvPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Save(Conn{Name: "sqlite-cancel", Kind: SQLite, File: dbFile}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := Manager{}
	cl, release, err := m.Open(t.Context(), c, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	oldInterval := csvProgressInterval
	csvProgressInterval = 0
	t.Cleanup(func() { csvProgressInterval = oldInterval })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	_, err = cl.ImportCSV(ctx, "main", CSVImport{
		CSVOptions:  CSVOptions{File: csvPath, Header: true},
		Table:       "items",
		Columns:     []string{"id", "name"},
		BatchCommit: true,
	}, func(_, _, rows int64) {
		if rows >= 5000 {
			cancel()
		}
	})
	if err == nil {
		t.Fatal("中途取消应返回错误")
	}
	var ce *csvImportError
	if !errors.As(err, &ce) {
		t.Fatalf("batchCommit 取消错误必须包装为 csvImportError 以便保留已提交行数：%T %v", err, err)
	}
	if ce.kind != "csv-write" || ce.committed < 5000 {
		t.Fatalf("csvImportError=%+v，期望 kind=csv-write 且 committed>=5000", ce)
	}
}
