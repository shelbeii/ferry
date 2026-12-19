package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func execBackupStatus(t *testing.T, a *Agent, b proto.BackupSpec) (int, proto.BackupStatus) {
	t.Helper()
	var out bytes.Buffer
	a.Out = &out
	a.req.Backup = &b
	rc := a.backup()
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var r proto.Result
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &r); err != nil {
		t.Fatal(err)
	}
	var status proto.BackupStatus
	if len(r.Data) > 0 {
		if err := json.Unmarshal(r.Data, &status); err != nil {
			t.Fatal(err)
		}
	}
	a.Out = io.Discard
	return rc, status
}

func TestBackupOfflineRetentionAndSameSecond(t *testing.T) {
	f, a := backupAgent(t)
	f.now = time.Date(2026, 12, 12, 3, 0, 0, 0, time.Local)
	bucket := &memS3{objs: map[string][]byte{}}
	srv := httptest.NewServer(bucket)
	defer srv.Close()
	env := filepath.Join(t.TempDir(), "s3.env")
	keys := func(k string) {
		if err := os.WriteFile(env, []byte("S3_ACCESS_KEY_ID="+k+"\nS3_SECRET_ACCESS_KEY=test\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	keys("BAD")
	it := proto.BackupItem{Name: "archive", Keep: 1, Kind: "command", Command: "dump", EnvFiles: []string{env}, Upload: &proto.BackupUpload{Endpoint: srv.URL, Bucket: "bkt", Keep: 10}}
	cfg := backupConfig{On: true, Project: "demo", Target: "prod", Items: []proto.BackupItem{it}}
	if err := saveJSON0600(backupConfigPath(f.root), cfg); err != nil {
		t.Fatal(err)
	}
	saved := map[string]string{}
	for i := 0; i < 4; i++ {
		f.pipeOut = map[string]string{"dump": fmt.Sprint(i)}
		r := a.runBackup(f.root, it, "定时", "", "")
		if !r.OK || r.UploadError == "" || !proto.ValidBackupFile(it.Name, r.File) {
			t.Fatalf("bad run %+v", r)
		}
		saved[r.File] = r.SHA256
	}
	if len(saved) != 4 || len(listBackupFiles(f.root, it.Name)) != 4 {
		t.Fatal("same-second overwrite or early pruning")
	}
	keys("AKID")
	f.pipeOut["dump"] = "online"
	r := a.runBackup(f.root, it, "定时", "", "")
	if !r.OK || r.UploadError != "" {
		t.Fatalf("online %+v", r)
	}
	if len(listBackupFiles(f.root, it.Name)) != 5 {
		t.Fatal("pending copies counted against keep")
	}
	st, err := loadBackupState(f.root)
	if err != nil {
		t.Fatal(err)
	}
	status := a.backupStatus(f.root, cfg, st, cfg.Items)
	if status.PendingUploads != 4 || len(status.Backlog) != 1 || status.Backlog[0].Bytes <= 0 || status.Backlog[0].Oldest == nil || status.Backlog[0].LastUpload == nil {
		t.Fatalf("backlog %+v", status)
	}
	if p := backupProblems(f.root, "demo", "prod"); len(p) != 1 || !strings.Contains(p[0].Text, "未送达 4 份") {
		t.Fatalf("hidden by later success: %+v", p)
	}
	if n, ok, err := a.retryPendingUploads(f.root, cfg.Items, it.Name); err != nil || n != 4 || ok != 4 {
		t.Fatalf("retry %d %d %v", n, ok, err)
	}
	if len(bucket.objs) != 5 || len(listBackupFiles(f.root, it.Name)) != 1 {
		t.Fatalf("delivery or retention failed %v", keysOf(bucket.objs))
	}
	for file, want := range saved {
		if _, err := a.fetchBackup(f.root, it, file); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(backupItemDir(f.root, it.Name), file)
		if res := verifyArchive(p, it.Name, file); res.State != "matched" || res.ActualSHA != want {
			t.Fatalf("wrong content %+v", res)
		}
	}
	if p := backupProblems(f.root, "demo", "prod"); len(p) > 0 {
		t.Fatalf("stale alarm: %+v", p)
	}
	if !proto.ValidBackupFile(it.Name, "archive-20261010-180000-pre-restore.gz") {
		t.Fatal("legacy name rejected")
	}
}

func TestBackupQueueDurabilityAndMissingCopies(t *testing.T) {
	f, a := backupAgent(t)
	it := proto.BackupItem{Name: "db", Keep: 1, Kind: "command", Command: "dump"}
	f.pipeOut = map[string]string{"dump": "payload"}
	original := a.runBackup(f.root, it, "手动", "", "")
	if !original.OK {
		t.Fatal(original.Error)
	}
	list := []pendingUpload{}
	for i := 0; i < 201; i++ {
		list = append(list, pendingUpload{Item: "db", File: fmt.Sprintf("db-20261212-%06d.gz", i), FirstFailed: f.Now()})
	}
	if err := savePendingUploads(f.root, list); err != nil {
		t.Fatal(err)
	}
	if err := registerUpload(f.root, it, original); err != nil {
		t.Fatal(err)
	}
	if n, ok, err := a.retryPendingUploads(f.root, nil, ""); n != 202 || ok != 0 || err == nil {
		t.Fatalf("retry %d %d %v", n, ok, err)
	}
	status := a.backupStatus(f.root, backupConfig{}, backupState{}, []proto.BackupItem{it})
	if status.PendingUploads != 202 || len(status.Backlog[0].Missing) != 201 {
		t.Fatalf("lost records: %d", status.PendingUploads)
	}
	if err := os.WriteFile(pendingUploadsPath(f.root), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := pruneBackups(f.root, it.Name, 0, "", ""); err == nil || len(listBackupFiles(f.root, it.Name)) != 1 {
		t.Fatal("pruned despite corrupt queue")
	}
	if err := os.Remove(pendingUploadsPath(f.root)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(pendingUploadsPath(f.root), 0700); err != nil {
		t.Fatal(err)
	}
	if err := savePendingUploads(f.root, list); err == nil {
		t.Fatal("ignored queue write failure")
	}
}

func TestBackupVerifyMixedBatch(t *testing.T) {
	f, a := backupAgent(t)
	it := proto.BackupItem{Name: "db", Keep: 5, Kind: "command", Command: "dump"}
	f.pipeOut = map[string]string{"dump": "contents"}
	cases := map[string]string{}
	for _, state := range []string{"matched", "readable", "failed"} {
		r := a.runBackup(f.root, it, "手动", "", "")
		if !r.OK {
			t.Fatal(r.Error)
		}
		cases[r.File] = state
		p := filepath.Join(backupItemDir(f.root, it.Name), r.File)
		switch state {
		case "readable":
			if err := os.Remove(backupMetaFile(p)); err != nil {
				t.Fatal(err)
			}
		case "failed":
			if err := writeBackupMeta(p, backupFileMeta{SHA256: strings.Repeat("0", 64)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	rc, status := execBackupStatus(t, a, proto.BackupSpec{Action: "verify", Project: "demo", Target: "prod", Items: []proto.BackupItem{it}})
	if rc == 0 || len(status.Verified) != 3 {
		t.Fatalf("rc=%d %+v", rc, status)
	}
	for _, v := range status.Verified {
		if !v.GzipOK || v.State != cases[v.File] || v.OK == (v.State == "failed") {
			t.Fatalf("%+v", v)
		}
	}
	// 用同名普通文件阻止创建元数据目录，不能声称已生成可核对的备份。
	it.Name = "blocked"
	if err := os.WriteFile(filepath.Join(backupMeta(f.root), "meta", it.Name), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if r := a.runBackup(f.root, it, "手动", "", ""); r.OK || !strings.Contains(r.Error, "元数据") {
		t.Fatalf("silent metadata error %+v", r)
	}
}

func TestBackupForceBoundToFailure(t *testing.T) {
	f, a := backupAgent(t)
	it := proto.BackupItem{Name: "db", Keep: 5, Kind: "command", Command: "dump", Restore: "load"}
	f.pipeOut = map[string]string{"dump": "original"}
	r := a.runBackup(f.root, it, "手动", "", "")
	other := a.runBackup(f.root, it, "手动", "", "")
	if !r.OK || !other.OK {
		t.Fatal("prepare failed")
	}
	f.pipeFail = map[string]string{"dump": "snapshot refused"}
	req := proto.BackupSpec{Action: "restore", Project: "test", Target: "prod", Items: []proto.BackupItem{it}, Name: it.Name, File: r.File}
	rc, st := execBackupStatus(t, a, req)
	failed := st.RestoreFailure
	if rc == 0 || failed == nil || failed.Code != "snapshot_failed" || failed.Target != "prod" || failed.File != r.File || failed.SHA256 != r.SHA256 || failed.RestoreID == "" {
		t.Fatalf("failure %+v", failed)
	}
	req.Force = true
	req.ExpectedSHA, req.RestoreID = failed.SHA256, failed.RestoreID
	for _, tc := range []string{"file", "target", "digest", "request", "config"} {
		bad := req
		switch tc {
		case "file":
			bad.File = other.File
		case "target":
			bad.Target = "test"
		case "digest":
			bad.ExpectedSHA = strings.Repeat("0", 64)
		case "request":
			bad.RestoreID = ""
		case "config":
			changed := it
			changed.Restore = "load2"
			bad.Items = []proto.BackupItem{changed}
		}
		if rc, _ := execBackupStatus(t, a, bad); rc == 0 || len(f.pipeIn) != 0 {
			t.Fatalf("stale confirmation accepted: %s", tc)
		}
	}
	if rc, _ := execBackupStatus(t, a, req); rc != 0 || f.pipeIn["load"] != "original" {
		t.Fatalf("bound request failed %d %s", rc, a.lastMsg)
	}
	req.Action = "delete"
	req.ExpectedSHA = strings.Repeat("0", 64)
	if rc, _ := execBackupStatus(t, a, req); rc == 0 {
		t.Fatal("changed delete accepted")
	}
}

func TestBackupPathsUndoAndRestart(t *testing.T) {
	for _, mode := range []string{"second-rename", "success", "restart", "committed"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := backupAgent(t)
			base := t.TempDir()
			paths := []string{filepath.Join(base, "a"), filepath.Join(base, "b")}
			write := func(path, value string) {
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "data"), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, p := range paths {
				write(p, "archive")
			}
			var buf bytes.Buffer
			if err := writePathsTar(&buf, paths); err != nil {
				t.Fatal(err)
			}
			for _, p := range paths {
				write(p, "original")
			}
			switch mode {
			case "second-rename", "success":
				err := restorePathsTar(f.root, &buf, f, paths, func(src, dst string) error {
					if mode == "second-rename" && dst == paths[1] {
						return errors.New("injected")
					}
					return os.Rename(src, dst)
				})
				if mode == "second-rename" && (err == nil || !strings.Contains(err.Error(), "injected")) || mode == "success" && err != nil {
					t.Fatalf("restore %v", err)
				}
			default:
				j := restoreJournal{Switching: 2, Committed: mode == "committed"}
				for i, p := range paths {
					dir, err := os.MkdirTemp(base, ".ferry-restore-")
					if err != nil {
						t.Fatal(err)
					}
					e := restoreEntry{Path: p, Work: dir, Existed: true}
					j.Entries = append(j.Entries, e)
					if err := os.Rename(p, e.old()); err != nil {
						t.Fatal(err)
					}
					write(e.stage(), "archive")
					if i == 0 || j.Committed {
						if err := os.Rename(e.stage(), p); err != nil {
							t.Fatal(err)
						}
					}
				}
				if err := saveJSON0600(restoreJournalPath(f.root), j); err != nil {
					t.Fatal(err)
				}
				unlock, err := lockBackup(f, f.root)
				if err != nil {
					t.Fatal(err)
				}
				unlock()
				if err := recoverPathRestore(f.root); err != nil {
					t.Fatal(err)
				}
			}
			want := "original"
			if mode == "success" || mode == "committed" {
				want = "archive"
			}
			for _, p := range paths {
				if b, err := os.ReadFile(filepath.Join(p, "data")); err != nil || string(b) != want {
					t.Fatalf("mixed state %s=%q error=%v", p, b, err)
				}
			}
			entries, _ := os.ReadDir(base)
			if exists(restoreJournalPath(f.root)) || len(entries) != 2 {
				t.Fatal("incomplete cleanup")
			}
		})
	}
}

// 子进程在第二项原目录移走后立即退出，跳过所有 defer，下一次获取备份锁必须回退两项。
func TestBackupRestoreProcessExit(t *testing.T) {
	if os.Getenv("FERRY_TEST_BACKUP_CHILD") == "restore-exit" {
		root, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		paths := []string{filepath.Join(root, "a"), filepath.Join(root, "b")}
		err = restorePathsTar(root, os.Stdin, &fakeSys{}, paths, func(from, to string) error {
			if err := os.Rename(from, to); err != nil {
				return err
			}
			if from == paths[1] {
				os.Exit(47)
			}
			return nil
		})
		t.Fatalf("expected exit, got %v", err)
	}
	f, _ := backupAgent(t)
	paths := []string{filepath.Join(f.root, "a"), filepath.Join(f.root, "b")}
	for _, p := range paths {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "value"), []byte("archive"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var archive bytes.Buffer
	if err := writePathsTar(&archive, paths); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if err := os.WriteFile(filepath.Join(p, "value"), []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestBackupRestoreProcessExit$")
	cmd.Dir = f.root
	cmd.Stdin = &archive
	// 设置 Dir 后再取子进程环境，让 Getwd 保留归档使用的路径（如 macOS 的 /var 而非 /private/var）。
	cmd.Env = append(cmd.Environ(), "FERRY_TEST_BACKUP_CHILD=restore-exit")
	if output, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 47 {
		t.Fatalf("unexpected exit %v: %s", err, output)
	}
	if !exists(restoreJournalPath(f.root)) || exists(paths[1]) {
		t.Fatal("expected interrupted restore")
	}
	unlock, err := lockBackup(f, f.root)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for _, p := range paths {
		got, err := os.ReadFile(filepath.Join(p, "value"))
		if err != nil || string(got) != "original" {
			t.Fatalf("%s was not recovered: %s %v", p, got, err)
		}
	}
}
