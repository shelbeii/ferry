package dbx

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestQueryBatchAuditPrivacy(t *testing.T) {
	sqls := []string{
		"UPDATE users SET email='hidden@example.test', pw='hidden-pw' WHERE id=172623",
		"/* hidden-comment */ ALTER USER alice PASSWORD 'hidden-password'",
		"CREATE FUNCTION f() RETURNS text AS $$ SELECT 'hidden-body' $$ LANGUAGE sql",
		"INSERT INTO \"hidden-table\" VALUES ('hidden-secret')",
		"hidden-invalid-command",
	}
	rs := make([]Result, len(sqls))
	for i, sql := range sqls {
		rs[i] = Result{SQL: sql}
	}
	rs[1].Error = "duplicate key hidden-driver-detail"
	rs, err := finishQuery(Postgres, sqls, rs)
	if err == nil {
		t.Fatal("expected batch failure")
	}
	got := SQLSummary(Postgres, sqls) + "\n" + QueryAudit(Postgres, rs) + "\n" + err.Error()
	for _, secret := range []string{"hidden", "172623", "alice", "password", "where", "example.test"} {
		if strings.Contains(strings.ToLower(got), secret) {
			t.Fatalf("unexpected SQL fragment %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, "UPDATE users sha256=") || !strings.Contains(got, "#2 failed") {
		t.Fatal(got)
	}
	audit, err := ExecAudit(Postgres, sqls, rs[:2], nil)
	if err == nil || !strings.Contains(audit, "#3 skipped") || strings.Contains(audit, "hidden") {
		t.Fatalf("exec: %s %v", audit, err)
	}
	if _, err := ExecAudit(Postgres, sqls, nil, errors.New("unavailable")); err == nil {
		t.Fatal("missed execution error")
	}
}

func TestQueryBatchClassification(t *testing.T) {
	for _, sql := range []string{
		"WITH x AS (DELETE FROM t RETURNING id) SELECT * FROM x",
		"EXPLAIN ANALYZE UPDATE t SET a=2",
		"SELECT * INTO t FROM source", "INSERT INTO t VALUES(1) RETURNING id",
	} {
		if !queryWrite(Postgres, sql) {
			t.Fatal(sql)
		}
		rs, err := finishQuery(Postgres, []string{sql}, []Result{{SQL: sql, Columns: []Column{{}}}})
		if err != nil || rs[0].CanExport || QueryAudit(Postgres, rs) == "" {
			t.Fatalf("write: %+v %v", rs, err)
		}
		cl := &Client{Conn: Conn{Kind: Postgres}}
		if _, err := cl.Export(t.Context(), "", ExportOptions{Query: sql}, nil); err == nil {
			t.Fatalf("export replayed %s", sql)
		}
	}
	read := "WITH t AS (SELECT 'DELETE') SELECT * FROM t"
	rs, err := finishQuery(Postgres, []string{read}, []Result{{SQL: read, Columns: []Column{{}}}})
	if err != nil || !rs[0].CanExport || QueryAudit(Postgres, rs) != "" {
		t.Fatalf("read: %+v %v", rs, err)
	}
}

func TestQueryBatchTransactionBoundaries(t *testing.T) {
	for _, tc := range []struct{ sql, tx string }{
		{"BEGIN; UPDATE t SET a=1", "pending"},
		{"BEGIN; UPDATE t SET a=1; SAVEPOINT s; ROLLBACK TO s; COMMIT", "unknown"},
		{"BEGIN; UPDATE t SET a=1; CREATE TABLE x(a int); ROLLBACK", "unknown"},
		{"START TRANSACTION; UPDATE t SET a=1; COMMIT; BEGIN; ROLLBACK", "committed"},
	} {
		stmts := Split(MySQL, tc.sql)
		var rs []Result
		for _, s := range stmts {
			rs = append(rs, Result{SQL: s})
		}
		rs, err := finishQuery(MySQL, stmts, rs)
		if err != nil || rs[1].Transaction != tc.tx {
			t.Fatalf("%s: %+v %v", tc.sql, rs, err)
		}
	}
}

// 使用项目现有的可选实库测试配置，只建当前会话可见的临时表。
func TestLiveQueryBatch(t *testing.T) {
	spec := os.Getenv("FERRY_DBX_LIVE")
	if spec == "" {
		t.Skip("未配置实库测试")
	}
	for part := range strings.SplitSeq(spec, ",") {
		name, addr, _ := strings.Cut(part, "=")
		t.Run(name, func(t *testing.T) {
			host, port, _ := strings.Cut(addr, ":")
			pn, err := strconv.Atoi(port)
			if err != nil {
				t.Fatal(err)
			}
			kind, user, db := MySQL, "root", "mysql"
			if name == "postgres" {
				kind, user, db = Postgres, "postgres", "postgres"
			}
			c := &Conn{ID: "batch-" + name, Name: name, Kind: kind, Host: host, Port: pn, User: user}
			m := &Manager{}
			cl, release, err := m.Open(t.Context(), c, os.Getenv("FERRY_DBX_PASSWORD"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			const sql = "INSERT INTO ferry_batch_test VALUES(1); INSERT INTO ferry_batch_test VALUES(1); INSERT INTO ferry_batch_test VALUES(2)"
			for _, tc := range []struct {
				stmt            string
				cont            bool
				rows, state, tx string
			}{
				{sql, false, "1", "skipped", ""},
				{sql, true, "2", "success", ""},
				{"BEGIN; " + sql + "; ROLLBACK", false, "0", "skipped", "pending"},
				{"BEGIN; " + sql + "; ROLLBACK", true, "0", "success", "rolled_back"},
				{"BEGIN; " + sql + "; COMMIT", true, "2", "success", "committed"},
			} {
				o := QueryOptions{Session: "batch", ContinueOnError: tc.cont}
				if _, err := cl.Query(t.Context(), db, "CREATE TEMPORARY TABLE ferry_batch_test(id INTEGER PRIMARY KEY)", o); err != nil {
					t.Fatal(err)
				}
				rs, err := cl.Query(t.Context(), db, tc.stmt, o)
				if kind == Postgres && tc.tx == "committed" {
					tc.rows, tc.tx = "0", "rolled_back"
				}
				if err == nil || len(rs) < 3 || rs[len(rs)-1].State != tc.state || rs[1].Transaction != tc.tx {
					t.Fatalf("batch: %+v %v", rs, err)
				}
				if tc.tx == "pending" {
					if rs[len(rs)-1].Transaction != "" {
						t.Fatal("不能把跳过的 ROLLBACK 记成已执行")
					}
					rollback, err := cl.Query(t.Context(), db, "ROLLBACK", o)
					if err != nil || rollback[0].Transaction != "rolled_back" {
						t.Fatalf("同一窗口回滚：%+v %v", rollback, err)
					}
				}
				count, err := cl.Query(t.Context(), db, "SELECT COUNT(*) FROM ferry_batch_test", o)
				if err != nil || count[0].Rows[0][0] != tc.rows {
					t.Fatalf("rows want=%s got=%+v %v", tc.rows, count, err)
				}
				t.Logf("%s %s rows=%s", tc.state, tc.tx, tc.rows)
				cl.DropSession(o.Session)
			}
		})
	}
}
