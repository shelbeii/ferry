package agent

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func TestStaticRollbackSkipsDeploymentHooks(t *testing.T) {
	for _, failedHook := range []string{"", "notify-release", "after-rb"} {
		f := newFake(t)
		site := proto.AppSpec{Name: "web", Type: proto.TypeStatic, User: "svc", KeepReleases: 3}
		for _, id := range []string{id1, id2} {
			if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{site}, id, map[string][]byte{"web": []byte(id)})); r.code != 0 {
				t.Fatal(r.dump())
			}
		}
		site.Hooks = &proto.Hooks{BeforeRollback: []proto.Hook{{Run: "before-rb", User: "svc"}}, AfterRollback: []proto.Hook{{Run: "after-rb", User: "svc"}}, AfterSwitch: []proto.Hook{{Run: "notify-release", User: "svc"}}}
		f.hookFail = map[string]bool{failedHook: true}
		r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{site}, To: id1})
		var cmds []string
		for _, h := range f.hooks {
			cmds = append(cmds, h.Cmd)
		}
		a := &Agent{Sys: f, req: &proto.Request{Root: f.root}}
		if (r.code != 0) != (failedHook == "after-rb") || f.current("web") != id1 || !slices.Equal(cmds, []string{"before-rb", "after-rb"}) || a.isFailed("web", id1) {
			t.Fatalf("failedHook=%s code=%d current=%s commands=%v", failedHook, r.code, f.current("web"), cmds)
		}
	}
}

func TestForceRestoreSQLiteIsolatesHotJournal(t *testing.T) {
	f, a := backupAgent(t)
	dbPath := filepath.Join(t.TempDir(), "runtime.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE items(k INTEGER PRIMARY KEY,v TEXT); INSERT INTO items VALUES(1,'FROM_BACKUP')"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// 模拟最后一个伴随文件无法隔离，已移走的文件和主库都必须原样保留。
	image, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(t.TempDir(), "old.db")
	if err := os.WriteFile(old, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.WriteFile(old+suffix, []byte(suffix), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(old+"-journal", 0700); err != nil {
		t.Fatal(err)
	}
	if err := a.restoreSQLite(bytes.NewReader(image), proto.BackupItem{SQLitePath: old}); err == nil || !strings.Contains(err.Error(), "-journal") {
		t.Fatal(err)
	}
	for suffix, want := range map[string]string{"": "original", "-wal": "-wal", "-shm": "-shm"} {
		if got, err := os.ReadFile(old + suffix); err != nil || string(got) != want {
			t.Fatal(suffix, err, string(got))
		}
	}
	it := proto.BackupItem{Name: "appdb", Kind: "sqlite", SQLitePath: dbPath, Keep: 3}
	r := a.runBackup(f.root, it, "手动", "", "")
	if !r.OK {
		t.Fatal(r)
	}
	// 复制未提交事务的主库和热日志，模拟进程在缓存写回后退出。
	live := filepath.Join(t.TempDir(), "live.db")
	src, err := sql.Open("sqlite3", live)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	src.SetMaxOpenConns(1)
	for _, q := range []string{"PRAGMA journal_mode=DELETE", "PRAGMA synchronous=FULL", "PRAGMA cache_size=4", "CREATE TABLE items(k INTEGER PRIMARY KEY,v TEXT)", "INSERT INTO items VALUES(1,'OLD_VALUE')", "BEGIN IMMEDIATE", "UPDATE items SET v='PENDING'", "WITH RECURSIVE r(i) AS (VALUES (1) UNION ALL SELECT i+1 FROM r WHERE i<300) INSERT INTO items(v) SELECT zeroblob(3000) FROM r"} {
		if _, err := src.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, suffix := range []string{"", "-journal"} {
		b, err := os.ReadFile(live + suffix)
		if err != nil || len(b) == 0 {
			t.Fatal(suffix, err)
		}
		if err := os.WriteFile(dbPath+suffix, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := src.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	journal := dbPath + "-journal"
	req := proto.BackupSpec{Action: "restore", Project: "test", Target: "sandbox", Items: []proto.BackupItem{it}, Name: it.Name, File: r.File}
	rc, st := execBackupStatus(t, a, req)
	if rc == 0 || st.RestoreFailure == nil {
		t.Fatal(rc, a.lastMsg)
	}

	req.Force = true
	req.ExpectedSHA, req.RestoreID = st.RestoreFailure.SHA256, st.RestoreFailure.RestoreID
	rc, _ = execBackupStatus(t, a, req)
	_, jerr := os.Stat(journal)
	if rc != 0 || !os.IsNotExist(jerr) {
		t.Fatal(rc, a.lastMsg, jerr)
	}
	db, e := sql.Open("sqlite3", dbPath)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	var v string
	e = db.QueryRow("SELECT v FROM items WHERE k=1").Scan(&v)
	if e != nil || v != "FROM_BACKUP" {
		t.Fatal(v, e)
	}
}
