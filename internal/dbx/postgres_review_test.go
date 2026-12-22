package dbx

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 由 test/e2e/database-migration.sh 在专用 PostgreSQL 容器中运行。
// 另建临时数据库，隔离权限变更，不改 postgres 库的系统函数授权。
func TestPostgresReviewE2E(t *testing.T) {
	addr := os.Getenv("FERRY_REVIEW_POSTGRES")
	if addr == "" {
		t.Skip("需要独立的 PostgreSQL 测试容器")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		t.Fatal("仅允许本机临时数据库")
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // 清理数据库和角色时仍需使用
	t.Cleanup(cancel)
	open := func(db, user, pw string) *Client {
		t.Helper()
		m := new(Manager)
		cl, close, err := m.Open(ctx, &Conn{ID: db + user, Name: "test", Kind: Postgres, Host: host, Port: p, Database: db, User: user}, pw, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(close)
		return cl
	}
	exec := func(cl *Client, db, query string) {
		t.Helper()
		pool, err := cl.DB(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	pw := os.Getenv("FERRY_MIGRATION_PASSWORD")
	admin := open("postgres", "postgres", pw)
	db := fmt.Sprintf("review_%d", time.Now().UnixNano())
	role := db + "_reader"

	exec(admin, "postgres", "CREATE ROLE "+role+" LOGIN PASSWORD 'fixture_reader'")
	t.Cleanup(func() { exec(admin, "postgres", "DROP ROLE "+role) })
	exec(admin, "postgres", "CREATE DATABASE "+db)
	t.Cleanup(func() { exec(admin, "postgres", "DROP DATABASE "+db+" WITH (FORCE)") })
	owner := open(db, "postgres", pw)
	exec(owner, db, "CREATE TABLE sample (v text); CREATE SEQUENCE a_private; CREATE SEQUENCE b_readable; CREATE SEQUENCE \"c_private\nextra\"; GRANT SELECT ON sample,b_readable TO "+role)
	exec(owner, db, "CREATE FUNCTION keep_row() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.v='skip' THEN RETURN NULL; END IF; RETURN NEW; END $$; CREATE TRIGGER gate BEFORE INSERT ON sample FOR EACH ROW EXECUTE FUNCTION keep_row()")
	exec(owner, db, "REVOKE EXECUTE ON FUNCTION pg_catalog.pg_get_functiondef(oid) FROM PUBLIC")
	reader := open(db, role, "fixture_reader")
	dir := t.TempDir()
	t.Run("gzip 语句和 COPY 进度", func(t *testing.T) {
		path := filepath.Join(dir, "progress.sql.gz")
		text := "SELECT pg_sleep(0.35);\nCREATE TEMP TABLE progress (v text);\nCOPY progress FROM stdin;\n" + strings.Repeat("a", 10000) + "\n\\.\n"
		for _, stop := range []bool{false, true} {
			script := text
			if stop {
				script += "SELECT * FROM missing_progress_table;\nSELECT 1;\n"
			}
			raw := gzipScript(t, script)
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			var frames [][3]int64
			result, err := owner.ImportSQL(ctx, db, ImportSQLOptions{File: path}, func(done, total, n int64) {
				frames = append(frames, [3]int64{done, total, n})
			})
			if err != nil || result.Stopped != stop || result.LastSuccessfulStatement != 3 || result.LastSuccessfulOffset != 0 || len(frames) < 2 {
				t.Fatalf("result=%+v err=%v frames=%v", result, err, frames)
			}
			for i, f := range frames {
				if (i < len(frames)-1 || stop) && f[1] != 0 || f[0] < 0 || f[1] > 0 && f[0] > f[1] || i > 0 && f[0] < frames[i-1][0] {
					t.Fatalf("进度异常 %v", frames)
				}
			}
			if last := frames[len(frames)-1]; !stop && (last[0] != int64(len(text)) || last[0] != last[1]) || stop && last[2] != 4 {
				t.Fatalf("最终进度错误 %v", frames)
			}
		}
	})
	for _, backup := range []bool{false, true} {
		path := filepath.Join(dir, fmt.Sprintf("dump-%t.sql", backup))
		res, err := reader.Dump(ctx, db, DumpOptions{Out: path, Schema: "public", Data: true, Backup: backup}, nil)
		if backup {
			if err == nil || !strings.Contains(err.Error(), "备份不完整") || !strings.Contains(err.Error(), "a_private") || !strings.Contains(err.Error(), "c_private") || strings.Contains(err.Error(), "25P02") {
				t.Fatalf("保护备份 %v", err)
			}
			if _, err = os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("发布了不完整的备份")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Omissions) != 3 || !strings.Contains(strings.Join(res.Omissions, " "), "42501") {
			t.Fatalf("遗漏 %v", res.Omissions)
		}
		content, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(content), "CREATE TRIGGER") || !strings.Contains(string(content), "setval(") {
			t.Fatalf("后续元数据被遗漏 %s %v", content, err)
		}
		_, notes, ok := strings.Cut(string(content), "-- 没导出的：\n")
		if !ok || !strings.Contains(notes, "\n--   extra") {
			t.Fatalf("多行遗漏说明未正确注释：%q", notes)
		}
	}
	csv := CSVImport{CSVOptions: CSVOptions{File: filepath.Join(dir, "data.csv"), Header: true}, Schema: "public", Table: "sample", Columns: []string{"v"}}
	write := func(s string) {
		if err := os.WriteFile(csv.File, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("v\nkept\nskip\n")
	res, err := owner.ImportCSV(ctx, db, csv, nil)
	if err != nil || res.ReadRows != 2 || res.Rows != 1 || res.Skipped != 1 {
		t.Fatalf("COPY %+v %v", res, err)
	}
	csv.BatchCommit = true
	write("v\n" + strings.Repeat("value\n", 5500) + "bad,extra\n")
	_, err = owner.ImportCSV(ctx, db, csv, nil)
	e, ok := err.(*csvImportError)
	if !ok || e.committed != 5000 || !strings.Contains(err.Error(), "已提交批次含 5000 条输入") {
		t.Fatalf("分批提交 %v", err)
	}
	pool, err := owner.DB(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRowContext(ctx, "SELECT count(*) FROM sample").Scan(&n); err != nil || n != 5001 {
		t.Fatalf("实际行数 %d %v", n, err)
	}
}
