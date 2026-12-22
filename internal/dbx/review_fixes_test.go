package dbx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/captain/ferry/internal/appdir"
)

type stubWarningRow struct {
	level   string
	code    int
	message string
}

type stubWarningSpec struct {
	count int64
	rows  []stubWarningRow
}

var (
	stubWarnMu     sync.Mutex
	stubWarnSpecs  = map[string]stubWarningSpec{}
	stubWarnDriver sync.Once
	stubWarnSeq    int
)

type stubWarnSQLDriver struct{}

func (stubWarnSQLDriver) Open(name string) (driver.Conn, error) {
	stubWarnMu.Lock()
	spec := stubWarnSpecs[name]
	stubWarnMu.Unlock()
	return &stubWarnConn{spec: spec}, nil
}

type stubWarnConn struct{ spec stubWarningSpec }

func (c *stubWarnConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *stubWarnConn) Close() error                        { return nil }
func (c *stubWarnConn) Begin() (driver.Tx, error)           { return stubWarnTx{}, nil }
func (c *stubWarnConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return stubWarnTx{}, nil
}
func (c *stubWarnConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	q := strings.TrimSpace(strings.ToUpper(query))
	switch q {
	case "SHOW COUNT(*) WARNINGS":
		return &stubWarnRows{cols: []string{"warnings"}, data: [][]driver.Value{{c.spec.count}}}, nil
	case "SHOW WARNINGS", "SHOW WARNINGS LIMIT 1":
		limit := len(c.spec.rows)
		if strings.HasSuffix(q, "LIMIT 1") && limit > 1 {
			limit = 1
		}
		data := make([][]driver.Value, 0, limit)
		for i := 0; i < limit; i++ {
			r := c.spec.rows[i]
			data = append(data, []driver.Value{r.level, int64(r.code), r.message})
		}
		return &stubWarnRows{cols: []string{"Level", "Code", "Message"}, data: data}, nil
	default:
		return nil, errors.New("unexpected query: " + query)
	}
}

type stubWarnTx struct{}

func (stubWarnTx) Commit() error   { return nil }
func (stubWarnTx) Rollback() error { return nil }

type stubWarnRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *stubWarnRows) Columns() []string { return r.cols }
func (r *stubWarnRows) Close() error      { return nil }
func (r *stubWarnRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func openStubWarningTx(t *testing.T, spec stubWarningSpec) *sql.Tx {
	t.Helper()
	stubWarnDriver.Do(func() {
		sql.Register("ferry_stub_mysql_warnings", stubWarnSQLDriver{})
	})
	stubWarnMu.Lock()
	stubWarnSeq++
	dsn := "case_" + strings.Repeat("x", 0) + string(rune('a'+stubWarnSeq%26)) + "_" + t.Name()
	stubWarnSpecs[dsn] = spec
	stubWarnMu.Unlock()
	db, err := sql.Open("ferry_stub_mysql_warnings", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func TestMySQLCSVCheckWarnings(t *testing.T) {
	t.Run("skip allows duplicate key only", func(t *testing.T) {
		tx := openStubWarningTx(t, stubWarningSpec{
			count: 2,
			rows: []stubWarningRow{
				{level: "Warning", code: 1062, message: "Duplicate entry '1' for key 'PRIMARY'"},
				{level: "Warning", code: 1062, message: "Duplicate entry '2' for key 'PRIMARY'"},
			},
		})
		if err := mySQLCSVCheckWarnings(t.Context(), tx, "skip"); err != nil {
			t.Fatalf("only 1062 warnings should be allowed in skip mode, got: %v", err)
		}
	})

	t.Run("skip rejects data coercion warning", func(t *testing.T) {
		tx := openStubWarningTx(t, stubWarningSpec{
			count: 2,
			rows: []stubWarningRow{
				{level: "Warning", code: 1062, message: "Duplicate entry '1' for key 'PRIMARY'"},
				{level: "Warning", code: 1366, message: "Incorrect integer value: 'abc' for column 'age' at row 2"},
			},
		})
		err := mySQLCSVCheckWarnings(t.Context(), tx, "skip")
		if err == nil || !strings.Contains(err.Error(), "1366") {
			t.Fatalf("expected non-1062 warning to be rejected, got: %v", err)
		}
	})

	t.Run("skip rejects truncated warning buffer", func(t *testing.T) {
		tx := openStubWarningTx(t, stubWarningSpec{
			count: 100,
			rows: []stubWarningRow{
				{level: "Warning", code: 1062, message: "Duplicate entry '1' for key 'PRIMARY'"},
			},
		})
		err := mySQLCSVCheckWarnings(t.Context(), tx, "skip")
		if err == nil || !strings.Contains(err.Error(), "缓冲上限") {
			t.Fatalf("expected truncated SHOW WARNINGS buffer to fail closed, got: %v", err)
		}
	})

	t.Run("replace and fail reject any warning", func(t *testing.T) {
		for _, mode := range []string{"", "fail", "replace"} {
			tx := openStubWarningTx(t, stubWarningSpec{
				count: 1,
				rows: []stubWarningRow{
					{level: "Warning", code: 1265, message: "Data truncated for column 'name' at row 1"},
				},
			})
			err := mySQLCSVCheckWarnings(t.Context(), tx, mode)
			if err == nil || !strings.Contains(err.Error(), "1265") {
				t.Fatalf("mode %q should reject warning, got: %v", mode, err)
			}
		}
	})
}

func TestPGCopyStopDoesNotDrainOrMaskError(t *testing.T) {
	t.Run("does not read trailing stream on early stop", func(t *testing.T) {
		fault := errors.New("trailing read error must not be touched")
		input := io.MultiReader(
			strings.NewReader("COPY t FROM stdin;\n"+strings.Repeat("1\ta\n", 32)),
			iotest.ErrReader(fault),
		)
		var read int64
		copyCalls := 0
		err := eachStatementWithCopy(t.Context(), Postgres, input, 32, &read,
			func([]string, []int64) bool { t.Fatal("unexpected normal SQL"); return false },
			func(stmt string, r io.Reader, _ func() int64) bool {
				copyCalls++
				// 模拟 PostgreSQL 服务端在第一行报约束错误后提前返回，未把 COPY 读到 EOF。
				buf := make([]byte, 4)
				_, _ = r.Read(buf)
				return false
			},
		)
		if err != nil {
			t.Fatalf("copyFn stop with cr.err==nil should not drain or mask error, got: %v", err)
		}
		if copyCalls != 1 {
			t.Fatalf("expected 1 copy call, got %d", copyCalls)
		}
	})

	t.Run("missing terminator after early stop does not overwrite DB stop", func(t *testing.T) {
		var read int64
		err := eachStatementWithCopy(t.Context(), Postgres, strings.NewReader("COPY t FROM stdin;\n1\ta\n2\tb\n"), 64, &read,
			func([]string, []int64) bool { t.Fatal("unexpected normal SQL"); return false },
			func(_ string, r io.Reader, _ func() int64) bool {
				buf := make([]byte, 4)
				_, _ = r.Read(buf)
				return false
			},
		)
		if err != nil {
			t.Fatalf("early stop must not drain into errMissingCopyEnd, got: %v", err)
		}
	})
}

func TestPGCopyInlineTerminator(t *testing.T) {
	var read int64
	var copyData string
	var trailing []string
	err := eachStatementWithCopy(t.Context(), Postgres, strings.NewReader("COPY t FROM stdin;\\.\nSELECT 1;\n"), 64, &read,
		func(stmts []string, _ []int64) bool {
			trailing = append(trailing, stmts...)
			return true
		},
		func(_ string, r io.Reader, _ func() int64) bool {
			b, err := io.ReadAll(r)
			if err != nil {
				t.Fatalf("unexpected read err: %v", err)
			}
			copyData = string(b)
			return true
		},
	)
	if err != nil {
		t.Fatalf("inline terminator failed: %v", err)
	}
	if copyData != "" || len(trailing) != 1 || strings.TrimSpace(trailing[0]) != "SELECT 1" {
		t.Fatalf("unexpected copyData=%q trailing=%v", copyData, trailing)
	}
}

func TestMigrationActiveTablesAndSkippedPGSequence(t *testing.T) {
	p := &MigrationPlan{
		checks: []migrationTableCheck{
			{
				MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Schema: "public", Name: "keep_tbl"}, Skip: true},
				source:             &TableInfo{Schema: "public", Name: "keep_tbl"},
			},
			{
				MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Schema: "public", Name: "copy_tbl"}, Create: true, Skip: false},
				source:             &TableInfo{Schema: "public", Name: "copy_tbl"},
			},
		},
	}
	active := migrationActiveTables(p)
	if len(active) != 1 || active[0].Name != "copy_tbl" {
		t.Fatalf("skipped table should be excluded from active tables: %+v", active)
	}
	ownedSkipped := pgSeq{schema: "public", name: "keep_tbl_id_seq", dep: "a", ownSchema: "public", ownTable: "keep_tbl"}
	ownedActive := pgSeq{schema: "public", name: "copy_tbl_id_seq", dep: "a", ownSchema: "public", ownTable: "copy_tbl"}
	standalone := pgSeq{schema: "public", name: "global_seq", dep: ""}
	if !migrationSkipsPGSequence(p, ownedSkipped) {
		t.Fatal("owned sequence of skipped table must be skipped")
	}
	if migrationSkipsPGSequence(p, ownedActive) {
		t.Fatal("owned sequence of active table must not be skipped")
	}
	if migrationSkipsPGSequence(p, standalone) {
		t.Fatal("standalone sequence must not be marked as table-skipped")
	}
}

func TestLegacyUnversionedCredentialCannotResurrectFromPending(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	origLookup, origSet, origDel, origWrite := lookupDBPassword, setDBPassword, removeDBPassword, persistDBStore
	t.Cleanup(func() {
		lookupDBPassword, setDBPassword, removeDBPassword, persistDBStore = origLookup, origSet, origDel, origWrite
	})
	vault := map[string]string{
		PasswordAccount("legacy1"):   "retired-main-secret",
		AIPasswordAccount("legacy1"): "retired-ai-secret",
	}
	lookupDBPassword = func(k string) (string, bool, error) { v, ok := vault[k]; return v, ok, nil }
	setDBPassword = func(k, v, _ string) error { vault[k] = v; return nil }
	blockDelete := true
	removeDBPassword = func(k string) error {
		if blockDelete {
			return errors.New("keyring locked")
		}
		delete(vault, k)
		return nil
	}
	persistDBStore = writeStore

	// 写入旧版未分版本（Revision == ""）连接。
	if err := writeStore(storeFile{
		Connections: []Conn{{
			ID:           "legacy1",
			Name:         "legacy-pg",
			Kind:         Postgres,
			Host:         "127.0.0.1",
			Port:         5432,
			User:         "postgres",
			SavePassword: true,
			AI:           true,
			AIUser:       "reader",
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// 关闭 SavePassword 和 AIUser，凭据库锁定导致旧凭据进入 Pending。
	c, err := Get("legacy1")
	if err != nil {
		t.Fatal(err)
	}
	c.SavePassword = false
	c.AIUser = ""
	saved, err := SaveWithStatus(*c, nil, nil)
	if err != nil || saved.PendingCount != 2 {
		t.Fatalf("expected 2 pending credentials, got saved=%+v err=%v", saved, err)
	}

	// 不提供新密码直接重新开启 SavePassword：必须拒绝，且不能复活或移出 Pending！
	reEnableMain := saved.Conn
	reEnableMain.SavePassword = true
	if _, err := SaveWithStatus(reEnableMain, nil, nil); err == nil || !strings.Contains(err.Error(), "等待清理") {
		t.Fatalf("expected resurrection of pending legacy main password to be blocked, got: %v", err)
	}

	// 不提供新密码直接重新开启 AIUser：同样必须拒绝！
	reEnableAI := saved.Conn
	reEnableAI.AIUser = "reader"
	if _, err := SaveWithStatus(reEnableAI, nil, nil); err == nil || !strings.Contains(err.Error(), "等待清理") {
		t.Fatalf("expected resurrection of pending legacy AI password to be blocked, got: %v", err)
	}

	// 验证两条旧凭据仍在 Pending 中，解锁后可以被彻底清理。
	f, err := readStore()
	if err != nil || len(f.Pending) != 2 {
		t.Fatalf("pending list should stay intact, got %+v err=%v", f.Pending, err)
	}

	// 填写新密码重新启用应成功切换到新 revision，且保留旧未分版本凭据在 Pending。
	newMain, newAI := "fresh-main", "fresh-ai"
	reEnableBoth := saved.Conn
	reEnableBoth.SavePassword = true
	reEnableBoth.AIUser = "reader"
	updated, err := SaveWithStatus(reEnableBoth, &newMain, &newAI)
	if err != nil || updated.PasswordRevision == "" || updated.AIRevision == "" || updated.PendingCount != 2 {
		t.Fatalf("re-enabling with new passwords should allocate revisions and keep old pending, got %+v err=%v", updated, err)
	}

	blockDelete = false
	status, err := RetryCredentialCleanup()
	if err != nil || status.PendingCount != 0 {
		t.Fatalf("cleanup after unlock failed: status=%+v err=%v", status, err)
	}
	if _, stillOld := vault[PasswordAccount("legacy1")]; stillOld {
		t.Fatal("retired unversioned main password was not deleted")
	}
	if _, stillOldAI := vault[AIPasswordAccount("legacy1")]; stillOldAI {
		t.Fatal("retired unversioned AI password was not deleted")
	}
	if vault[updated.ref(false).account()] != newMain || vault[updated.ref(true).account()] != newAI {
		t.Fatalf("new versioned passwords missing: %+v", vault)
	}
}

type stubMultiBatchConn struct {
	batchCalls   int
	warnOnBatch  int
	lastHadWarns bool
}

func (c *stubMultiBatchConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *stubMultiBatchConn) Close() error                        { return nil }
func (c *stubMultiBatchConn) Begin() (driver.Tx, error)           { return stubWarnTx{}, nil }
func (c *stubMultiBatchConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return stubWarnTx{}, nil
}
func (c *stubMultiBatchConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "INSERT INTO ") {
		c.batchCalls++
		c.lastHadWarns = c.batchCalls == c.warnOnBatch
		return driver.RowsAffected(int64(len(args))), nil
	}
	return driver.RowsAffected(0), nil
}
func (c *stubMultiBatchConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	q := strings.TrimSpace(strings.ToUpper(query))
	switch {
	case q == "SELECT @@MAX_ALLOWED_PACKET":
		return &stubWarnRows{cols: []string{"p"}, data: [][]driver.Value{{int64(16 << 20)}}}, nil
	case q == "SHOW COUNT(*) WARNINGS":
		var cnt int64
		if c.lastHadWarns {
			cnt = 1
		}
		return &stubWarnRows{cols: []string{"warnings"}, data: [][]driver.Value{{cnt}}}, nil
	case q == "SHOW WARNINGS LIMIT 1":
		return &stubWarnRows{cols: []string{"Level", "Code", "Message"}, data: [][]driver.Value{{"Warning", int64(1265), "Data truncated in batch 1"}}}, nil
	case strings.Contains(q, "FROM PG_CLASS"):
		return &stubWarnRows{cols: []string{"nspname", "relname"}, data: [][]driver.Value{
			{"public", "global_seq"},
			{"MySchema", "OrderSeq"},
		}}, nil
	case strings.HasPrefix(q, "SELECT ID FROM SRC"):
		rows := make([][]driver.Value, 501)
		for i := range rows {
			rows[i] = []driver.Value{int64(i + 1)}
		}
		return &stubWarnRows{cols: []string{"id"}, data: rows}, nil
	default:
		return nil, errors.New("unexpected query: " + query)
	}
}

type stubMultiBatchDriver struct{}

var (
	stubMultiOnce sync.Once
	stubMultiConn *stubMultiBatchConn
)

func (stubMultiBatchDriver) Open(string) (driver.Conn, error) {
	return stubMultiConn, nil
}

func TestPGExistingSequencesKeyMatchesReg(t *testing.T) {
	stubMultiOnce.Do(func() { sql.Register("ferry_stub_multi_batch", stubMultiBatchDriver{}) })
	stubMultiConn = &stubMultiBatchConn{}
	db, err := sql.Open("ferry_stub_multi_batch", "pg_seq")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	existing, err := pgExistingSequences(t.Context(), tx, []string{"public"})
	if err != nil {
		t.Fatal(err)
	}
	lower := pgSeq{schema: "public", name: "global_seq"}
	mixed := pgSeq{schema: "MySchema", name: "OrderSeq"}
	if !existing[lower.reg()] {
		t.Fatalf("lowercase sequence key %q must match pgExistingSequences map %v", lower.reg(), existing)
	}
	if !existing[mixed.reg()] {
		t.Fatalf("mixed-case sequence key %q must match pgExistingSequences map %v", mixed.reg(), existing)
	}
}

func TestMySQLMigrationInsertChecksWarningsPerBatch(t *testing.T) {
	stubMultiOnce.Do(func() { sql.Register("ferry_stub_multi_batch", stubMultiBatchDriver{}) })
	stubMultiConn = &stubMultiBatchConn{warnOnBatch: 1}
	db, err := sql.Open("ferry_stub_multi_batch", "mysql_batch")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := db.QueryContext(t.Context(), "SELECT id FROM src")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	cols := []mysqlMigrationColumn{{name: "`id`", insert: "?"}}
	_, err = mySQLMigrationInsert(t.Context(), tx, MigrationTable{Name: "dst"}, cols, rows, &migrationCounter{})
	if err == nil || !strings.Contains(err.Error(), "1265") {
		t.Fatalf("warning on batch 1 must fail before batch 2 overwrites SHOW WARNINGS, got err=%v batchCalls=%d", err, stubMultiConn.batchCalls)
	}
	if stubMultiConn.batchCalls != 1 {
		t.Fatalf("expected abort right after batch 1, got %d batches", stubMultiConn.batchCalls)
	}
}

type dataThenErrReader struct {
	data []byte
	err  error
	done bool
}

func (r *dataThenErrReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	n := copy(p, r.data)
	return n, r.err
}

func TestPGCopyStreamCapturesBufferedErrorPastTerminator(t *testing.T) {
	corruptErr := errors.New("corrupt gzip trailer")
	// 单个 Read 调用同时返回 COPY 结束符 \.、后续 SQL 和底层解压校验错误
	src := io.MultiReader(
		strings.NewReader("COPY t FROM stdin;\n"),
		&dataThenErrReader{
			data: []byte("1\ta\n\\.\nSELECT 1;\n"),
			err:  corruptErr,
		},
	)
	var read int64
	trailingRan := false
	err := eachStatementWithCopy(t.Context(), Postgres, src, 64, &read,
		func(stmts []string, _ []int64) bool {
			trailingRan = true
			return true
		},
		func(_ string, r io.Reader, _ func() int64) bool {
			_, _ = io.ReadAll(r)
			return true
		},
	)
	if !errors.Is(err, corruptErr) {
		t.Fatalf("expected buffered read error %v, got %v", corruptErr, err)
	}
	if trailingRan {
		t.Fatal("trailing SQL must not execute when buffered gzip stream already returned a read error")
	}
}
