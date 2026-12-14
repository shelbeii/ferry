package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/dbx"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	sqlite "github.com/ncruces/go-sqlite3/driver"
)

// 用桌面端的 JSON 协议跑通执行、落库、本机审计和 CSV 导出。
func TestDBQueryBatch(t *testing.T) {
	const conflict = "INSERT INTO items VALUES(1,'token-one'); INSERT INTO items VALUES(1,'token-two'); INSERT INTO items VALUES(2,'token-three')"
	for _, tc := range []struct {
		name, sql  string
		stop, cont bool
		states, tx string
		rows       int
	}{
		{"default", conflict, false, false, "success failed skipped", "", 1},
		{"explicit-stop", conflict, true, true, "success failed skipped", "", 1},
		{"continue", conflict, false, true, "success failed success", "", 2},
		{"rollback", "BEGIN; INSERT INTO items VALUES (1,'token-one'); ROLLBACK", false, false, "success success success", "rolled_back", 0},
		{"commit", "BEGIN; INSERT INTO items VALUES (1,'token-one'); COMMIT", false, false, "success success success", "committed", 1},
		{"error-rollback", "BEGIN; " + conflict + "; ROLLBACK", false, true, "success success failed success success", "rolled_back", 0},
		{"error-commit", "BEGIN; " + conflict + "; COMMIT", false, true, "success success failed success success", "committed", 2},
		{"no-session", "BEGIN; " + conflict + "; ROLLBACK", false, false, "success success failed skipped skipped", "unknown", 0},
		{"read-error-first", "SELECT * FROM missing; INSERT INTO items VALUES(1,'token-one')", false, false, "failed skipped", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("FERRY_HOME", home)
			appdir.Reset()
			t.Cleanup(appdir.Reset)
			path := filepath.Join(home, "test.sqlite")
			db, err := sqlite.Open(filepath.ToSlash(path))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("CREATE TABLE items(id INTEGER PRIMARY KEY, value TEXT)"); err != nil {
				t.Fatal(err)
			}
			c, err := dbx.Save(dbx.Conn{Kind: dbx.SQLite, File: path, Name: "临时库"}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer dbx.Default.Close(c.ID)
			var stdout, stderr bytes.Buffer
			session := "window"
			if tc.name == "no-session" {
				session = ""
			}
			data, err := json.Marshal(dbReq{Session: session, SQL: tc.sql, Stop: tc.stop, ContinueOnError: tc.cont})
			if err != nil {
				t.Fatal(err)
			}
			code := run([]string{"db", "query", c.ID, "main", "--json"}, &cliIO{
				ctx: t.Context(), stdout: &stdout, stderr: &stderr, served: true,
				getenv: func(k string) string {
					if k == "FERRY_DB_REQ" {
						return string(data)
					}
					return os.Getenv(k)
				},
			})
			var event struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
				Data  struct {
					Results []dbx.Result `json:"results"`
				} `json:"data"`
			}
			lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
			if err := json.Unmarshal([]byte(lines[len(lines)-1]), &event); err != nil {
				t.Fatalf("%v: %s %s", err, stdout.String(), stderr.String())
			}
			failed := strings.Contains(tc.states, "failed")
			rs := event.Data.Results
			want := strings.Fields(tc.states)
			if (code != 0) != failed || event.OK == failed || (event.Error != "") != failed || len(rs) != len(want) {
				t.Fatalf("code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			for i, r := range rs {
				wantTx := tc.tx
				if want[i] == "skipped" {
					wantTx = ""
				}
				if r.State != want[i] || r.Transaction != wantTx || (r.Error != "") != (r.State == "failed") || r.CanExport {
					t.Fatalf("result %d: %+v", i, r)
				}
			}
			var n int
			if err := db.QueryRow("SELECT COUNT(*) FROM items").Scan(&n); err != nil || n != tc.rows {
				t.Fatalf("rows=%d err=%v", n, err)
			}
			if tc.name == "no-session" {
				if _, err := db.Exec("INSERT INTO items VALUES(3, 'after')"); err != nil {
					t.Fatalf("临时事务仍锁住数据库：%v", err)
				}
			}
			entries, err := engine.LocalAuditLog(proto.AuditQuery{Kind: "db-exec"}, "", "")
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "read-error-first" {
				if len(entries) != 0 {
					t.Fatalf("未执行写入，不应登记执行：%+v", entries)
				}
				return
			}
			if len(entries) != 1 {
				t.Fatalf("audit=%+v", entries)
			}
			e := entries[0]
			if (e.Result == "failed") != failed || (e.Error != "") != failed || e.Detail != dbx.QueryAudit(c.Kind, rs) || !strings.Contains(e.Detail, "INSERT items sha256=") || !strings.Contains(e.Detail, "rows=1") {
				t.Fatalf("audit=%+v", e)
			}
			if tc.tx != "" && !strings.Contains(e.Detail, "tx="+tc.tx) || tc.rows == 1 && failed && !strings.HasSuffix(e.Detail, "#3 skipped") {
				t.Fatalf("audit detail=%s", e.Detail)
			}
			csv := filepath.Join(home, "audit.csv")
			if err := writeAuditCSV(csv, entries); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{csv, filepath.Join(home, "audit.jsonl")} {
				b, err := os.ReadFile(p)
				if err != nil || bytes.Contains(b, []byte("token-")) || bytes.Contains(b, []byte("UNIQUE")) || !bytes.Contains(b, []byte("sha256=")) || !bytes.Contains(b, []byte(tc.tx)) || !bytes.Contains(b, []byte("#2 "+want[1])) {
					t.Fatalf("%s: %v %s", p, err, b)
				}
			}
		})
	}
}
