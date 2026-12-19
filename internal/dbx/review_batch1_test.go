package dbx

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/csv"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
)

func TestReviewCSV(t *testing.T) {
	for _, mysql := range []bool{true, false} {
		for _, bad := range []string{"", "a,b\n", "v,x,y\n"} {
			rr := csv.NewReader(strings.NewReader("v\n\"\"\n\\N\n\\\\N\n\"two\nlines\"\n" + bad))
			var w bytes.Buffer
			n, err := streamCSVAsTSV(t.Context(), rr, &countReader{}, 0, []int{0}, CSVImport{CSVOptions: CSVOptions{Header: true}, NullMarker: true}, mysql, &w, nil)
			if bad != "" {
				if err == nil || !strings.Contains(err.Error(), "第 6 行") {
					t.Fatalf("err=%v", err)
				}
				continue
			}
			if err != nil || n != 4 || w.String() != "\n\\N\n\\\\N\ntwo\\nlines\n" {
				t.Fatalf("%q n=%d err=%v", w.String(), n, err)
			}
		}
	}
	var r ImportResult
	r.addCSVResult(3, "skip", driver.RowsAffected(2))
	if r.Rows != 2 || r.Skipped != 1 || r.ReadRows != 3 {
		t.Fatal(r)
	}
	r.addCSVResult(1, "replace", driver.RowsAffected(2))
	if !r.Mixed || !strings.Contains(r.CSVSummary(), "无法") {
		t.Fatal(r)
	}
}
func TestReviewSQL(t *testing.T) {
	for _, off := range []int64{-1, 2, 1024} {
		if _, err := new(Client).ImportSQL(t.Context(), "", ImportSQLOptions{StartOffset: off}, nil); err == nil || !strings.Contains(err.Error(), "续传") {
			t.Fatal(err)
		}
	}
	e := &ImportSQLStoppedError{Result: ImportResult{Stmts: 3, Failed: 1}, Cause: errors.New("SECRET SQL")}
	if strings.Contains(e.Error(), "SECRET") || e.JSONDetail()["kind"] != "sql-import-partial" || !strings.Contains(e.Error(), "成功返回 2") {
		t.Fatal(e)
	}
}
func TestReviewBackupCommit(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	now := time.Now()
	paths := make(chan string, 2)
	for range 2 {
		go func() {
			p, err := NewBackupPath("db", "shop", now)
			if err != nil {
				t.Error(err)
			}
			paths <- p
		}()
	}
	a, b := <-paths, <-paths
	if a == b {
		t.Fatal(a)
	}
	for _, p := range []string{a, b, a} {
		o, err := createOut(p)
		if err != nil {
			t.Fatal(err)
		}
		o.exclusive = true
		_, _ = o.w.Write([]byte(p))
		_, err = o.finish()
		if (err != nil) != (p == a && lenMust(t, b) > 0) {
			t.Fatal(err)
		}
	}
	o, err := createOut(a)
	if err != nil {
		t.Fatal(err)
	}
	o.abort()
	if lenMust(t, a) == 0 || lenMust(t, b) == 0 {
		t.Fatal("丢失副本")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if checkDumpComplete(ctx, DumpOptions{Backup: true}, nil) == nil || checkDumpComplete(t.Context(), DumpOptions{Backup: true}, []string{"trigger x"}) == nil || checkDumpComplete(t.Context(), DumpOptions{}, []string{"x"}) != nil {
		t.Fatal("保护备份检查")
	}
}
func lenMust(t *testing.T, p string) int {
	t.Helper()
	d, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return len(d)
}
func TestReviewCredentialTransaction(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	origLookup := lookupDBPassword
	t.Cleanup(func() { lookupDBPassword = origLookup })
	origSet, origDel, origWrite := setDBPassword, removeDBPassword, persistDBStore
	t.Cleanup(func() { setDBPassword, removeDBPassword, persistDBStore = origSet, origDel, origWrite })
	vault := map[string]string{}
	lookupDBPassword = func(k string) (string, bool, error) { v, ok := vault[k]; return v, ok, nil }
	badAI, badDelete := false, false
	setDBPassword = func(k, v, l string) error {
		if badAI && strings.Contains(k, ":ai:") {
			vault[k] = v // 模拟后端写入后才报错
			return errors.New("AI")
		}
		vault[k] = v
		return nil
	}
	removeDBPassword = func(k string) error {
		if badDelete && strings.Contains(k, ":ai:") {
			return errors.New("blocked")
		}
		delete(vault, k)
		return nil
	}
	old, next := "test-old-password", "new-password"
	c, err := Save(Conn{Name: "pg", Kind: Postgres, Host: "localhost", Port: 5432, User: "u", SavePassword: true, AI: true, AIUser: "reader"}, &old, &old)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"ai", "disk"} {
		badAI = mode == "ai"
		persistDBStore = func(f storeFile) error {
			if mode == "disk" && len(f.Connections) > 0 && f.Connections[0].PasswordRevision != c.PasswordRevision {
				return errors.New("disk")
			}
			return writeStore(f)
		}
		if _, err := Save(*c, &next, &next); err == nil {
			t.Fatal(mode)
		}
		current, err := Get(c.ID)
		if err != nil || len(vault) != 2 || vault[current.ref(true).account()] != old || vault[current.ref(false).account()] != old {
			t.Fatal("旧凭据被改动", mode)
		}
	}
	persistDBStore = origWrite
	if _, err := Save(*c, &next, &next); err != nil || len(vault) != 2 {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Clean(storePath()))
	if err != nil || bytes.Contains(data, []byte("password\"")) || bytes.Contains(data, []byte(next)) {
		t.Fatal("连接文件泄露明文")
	}
	badDelete = true
	status, err := RemoveWithStatus(c.ID)
	if err != nil || status.PendingCount != 1 || status.CleanupWarning == "" || len(vault) != 1 {
		t.Fatal(status, err)
	}
	if _, err := Get(c.ID); err == nil {
		t.Fatal("removed connection visible")
	}
	// 无关的旧凭据清理失败时，另一连接已提交且必须返回 ID。
	saved, err := SaveWithStatus(Conn{Name: "another", Kind: Postgres, Host: "localhost", Port: 5432, User: "u", SavePassword: true}, &next, nil)
	if err != nil || saved.ID == "" || saved.PendingCount != 1 || saved.CleanupWarning == "" {
		t.Fatal(saved, err)
	}
	rows, pending, err := ListWithCleanup()
	if err != nil || len(rows) != 1 || rows[0].ID != saved.ID || pending.PendingCount != 1 {
		t.Fatal(rows, pending, err)
	}
	if s, err := RetryCredentialCleanup(); err != nil || s.PendingCount != 1 || s.CleanupWarning == "" {
		t.Fatal(s, err)
	}
	badDelete = false
	// 清理完成后如果进度写盘失败，重试仍然幂等，不触碰新版本。
	persistDBStore = func(storeFile) error { return errors.New("disk") }
	if s, err := RetryCredentialCleanup(); err != nil || s.PendingCount != 1 || s.CleanupWarning == "" {
		t.Fatal(s, err)
	}
	persistDBStore = origWrite
	if s, err := RetryCredentialCleanup(); err != nil || s.PendingCount != 0 || s.CleanupWarning != "" || len(vault) != 1 || vault[saved.ref(false).account()] != next {
		t.Fatal(s, err)
	}
	if err := Remove(saved.ID); err != nil || len(vault) != 0 {
		t.Fatal(err)
	}
}

func TestCleanupProtectsActiveRefs(t *testing.T) {
	c := Conn{ID: "current", SavePassword: true, AIUser: "user", PasswordRevision: "active"}
	origDel, origPersist := removeDBPassword, persistDBStore
	t.Cleanup(func() { removeDBPassword, persistDBStore = origDel, origPersist })
	removeDBPassword = func(k string) error { t.Fatalf("deleting active reference %s", k); return nil }
	persistDBStore = func(f storeFile) error {
		if len(f.Pending) != 0 || len(f.Connections) != 1 {
			t.Fatal(f)
		}
		return nil
	}
	if result := cleanupStore(storeFile{Connections: []Conn{c}, Pending: []credentialRef{c.ref(false), c.ref(true)}}); result.PendingCount != 0 {
		t.Fatal(result)
	}
}
