package agent

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
)

func monitorAction(a *Agent, project, op string) int {
	a.req.Monitor = &proto.MonitorSpec{Action: op, Project: project, Target: "qa", SilenceMinutes: 1, Channels: []proto.MonitorChannel{{Name: "stub", Kind: "webhook", URL: "https://example.invalid"}}}
	return a.monitor()
}

func TestMonitorInvalidFilesProtectAllProjects(t *testing.T) {
	f, a := backupAgent(t)
	for _, k := range []string{"alpha", "beta"} {
		if monitorAction(a, k, "on") != 0 {
			t.Fatal(a.lastMsg)
		}
	}
	p := filepath.Join(a.monitorDir(), "config.json")
	state := filepath.Join(a.monitorDir(), "state.json")
	original, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	a.Out = &out
	for _, tc := range []struct{ name, path, content string }{
		{"invalid-channel", p, `{"entries":[{"project":"a","target":"b","root":"/srv","channels":[{}]}]}`},
		{"truncated", p, "{"},
		{"null", p, "null"},
		{"no-entries", p, "{}"},
		{"null-entries", p, `{"entries":null}`},
		{"invalid-entry", p, `{"entries":[{}]}`},
		{"bad-type", p, `{"entries":"secret"}`},
		{"directory", p, ""},
		{"state", state, "{"},
		{"empty-state", state, "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.content == "" {
				if err := os.Remove(tc.path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(tc.path, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(tc.path, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			f.calls = nil
			out.Reset()
			if rc := a.monitorRun(func([]proto.MonitorChannel, notify.Event) map[string]string { t.Error("不应投递"); return nil }); rc == 0 ||
				!strings.Contains(out.String(), filepath.Base(tc.path)) {
				t.Errorf("monitor-run rc=%d: %s", rc, out.String())
			}
			for _, op := range []string{"status", "check", "metrics", "silence", "unsilence", "off", "on"} {
				if rc := monitorAction(a, "alpha", op); rc != proto.CodeFailed ||
					!strings.Contains(a.lastMsg, filepath.Base(tc.path)) || strings.Contains(a.lastMsg, "secret") {
					t.Errorf("%s rc=%d: %s", op, rc, a.lastMsg)
				}
			}
			if len(f.calls) > 0 || !f.unit(monitorUnit+".timer").enabled || !isRunning(f.UnitProps(monitorUnit+".timer")) {
				t.Errorf("共享监控定时器被修改\n%s", calls(f))
			}
			if tc.content != "" && !sameFile(tc.path, []byte(tc.content)) {
				t.Error("原文件被覆盖")
			}
			if tc.path == state && !sameFile(p, original) {
				t.Error("读取状态失败后修改了配置")
			}
			if err := os.Remove(tc.path); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, original, 0600); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBackupInvalidStatePreserved(t *testing.T) {
	f, a := backupAgent(t)
	it := proto.BackupItem{Name: "db", Kind: "mysql", BeforeDeploy: true}
	cfg := backupConfig{Project: "alpha", Target: "qa", On: true, Items: []proto.BackupItem{it}}
	if err := saveJSON0600(backupConfigPath(f.root), cfg); err != nil {
		t.Fatal(err)
	}
	p := backupStatePath(f.root)
	for _, data := range []string{"{", "null", "{}", `{"runs":null}`, `{"runs":"bad"}`, `{"runs":{"db":[{}]}}`} {
		t.Run(data, func(t *testing.T) {
			if err := os.WriteFile(p, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			a.req.Backup = &proto.BackupSpec{Project: "alpha", Target: "qa", Name: "db", Items: cfg.Items}
			for _, op := range []string{"status", "before", "run", "restore", "retry-upload", "on", "off"} {
				a.req.Backup.Action = op
				if rc := a.backup(); rc != proto.CodeFailed || !strings.Contains(a.lastMsg, "state.json") {
					t.Errorf("%s rc=%d msg=%s", op, rc, a.lastMsg)
				}
			}
			a.req.Backup.Action = "list"
			if rc := a.backup(); rc != 0 {
				t.Error(a.lastMsg)
			}
			var out bytes.Buffer
			if rc := BackupRun(f, &out, f.root, it.Name); rc == 0 || !strings.Contains(out.String(), "state.json") {
				t.Errorf("定时备份 rc=%d: %s", rc, out.String())
			}
			problems := backupProblems(f.root, "alpha", "qa")
			if len(problems) != 1 || problems[0].Key != "backup-state" || problems[0].Level != "bad" {
				t.Errorf("监控未报告状态错误 %+v", problems)
			}
			if len(backupProblems(f.root, "beta", "qa")) != 0 {
				t.Error("不应发到其他项目")
			}
			if err := a.recordDelivery(f.root, it, "file", ""); err == nil {
				t.Error("错误记录异地投递")
			}
			if err := a.recordRun(f.root, it.Name, proto.BackupRun{Time: f.Now(), OK: true}); err == nil {
				t.Error("写入运行记录未报错")
			}
			if !sameFile(p, []byte(data)) || exists(backupDir(f.root)) {
				t.Error("状态被覆盖或已执行备份")
			}
		})
	}
}

func TestMonitorSharedTimerAndBackupStateRecovery(t *testing.T) {
	f, a := backupAgent(t)
	if rc := monitorAction(a, "alpha", "status"); rc != 0 {
		t.Fatal(a.lastMsg)
	}
	for _, k := range []string{"alpha", "beta"} {
		if monitorAction(a, k, "on") != 0 {
			t.Fatal(a.lastMsg)
		}
	}
	timer := monitorUnit + ".timer"
	path := filepath.Join(a.monitorDir(), "config.json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := a.lockMonitor()
	if err != nil {
		t.Fatal(err)
	}
	if rc := monitorAction(a, "alpha", "off"); rc == 0 || !sameFile(path, original) {
		t.Error("配置锁未阻止并发更新")
	}
	unlock()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if rc := monitorAction(a, "alpha", "on"); rc == 0 || exists(path) {
		t.Error("已有监控丢失配置后被重新初始化")
	}
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := backupConfig{On: true, Project: "alpha", Target: "qa"}
	if err := saveJSON0600(backupConfigPath(f.root), cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(backupStatePath(f.root), 0700); err != nil {
		t.Fatal(err)
	}
	var sent []string
	send := func(_ []proto.MonitorChannel, e notify.Event) map[string]string {
		if strings.Contains(strings.Join(e.Lines, " "), "state.json") {
			sent = append(sent, e.Project+"/"+e.Action)
		}
		return map[string]string{"stub": ""}
	}
	for i := 0; i < 2; i++ {
		if rc := a.monitorRun(send); rc != 0 {
			t.Fatal(rc)
		}
	}
	if err := os.Remove(backupStatePath(f.root)); err != nil {
		t.Fatal(err)
	}
	if err := a.recordRun(f.root, "db", proto.BackupRun{Time: f.Now(), OK: true}); err != nil {
		t.Fatal(err)
	}
	if rc := a.monitorRun(send); rc != 0 {
		t.Fatal(rc)
	}
	if strings.Join(sent, ",") != "alpha/alert,alpha/recovered" {
		t.Fatalf("错误告警路由或重复通知 %v", sent)
	}
	if rc := monitorAction(a, "alpha", "off"); rc != 0 {
		t.Fatal(a.lastMsg)
	}
	c, _ := mustLoadMonitor(t, a)
	if len(c.Entries) != 1 || c.Entries[0].Project != "beta" || !isRunning(f.UnitProps(timer)) || !f.unit(timer).enabled {
		t.Fatal("另一项目的监控受到影响")
	}
	if rc := monitorAction(a, "beta", "off"); rc != 0 {
		t.Fatal(a.lastMsg)
	}
	c, _ = mustLoadMonitor(t, a)
	if len(c.Entries) != 0 || isRunning(f.UnitProps(timer)) || f.unit(timer).enabled {
		t.Fatal("关闭最后一个项目后未停止定时器")
	}
}

type stateBrokenDuringDump struct{ *fakeSys }

func (s stateBrokenDuringDump) Pipe(cmd string, env []string, stdin io.Reader, stdout io.Writer, d time.Duration) error {
	if stdin == nil {
		if err := os.WriteFile(backupStatePath(s.root), []byte("{"), 0600); err != nil {
			return err
		}
	}
	return s.fakeSys.Pipe(cmd, env, stdin, stdout, d)
}

func TestBackupStateCorruptDuringDump(t *testing.T) {
	for _, action := range []string{"before", "run", "restore", "scheduled"} {
		t.Run(action, func(t *testing.T) {
			f, a := backupAgent(t)
			it := proto.BackupItem{Name: "db", Kind: "mysql", Database: "sample", BeforeDeploy: true, Keep: 2}
			f.pipeOut = map[string]string{dumpCommand(it, nil, false): "sample"}
			cfg := backupConfig{Project: "alpha", Target: "qa", On: true, Items: []proto.BackupItem{it}}
			if err := saveJSON0600(backupConfigPath(f.root), cfg); err != nil {
				t.Fatal(err)
			}
			a.req.Backup = &proto.BackupSpec{Action: action, Project: cfg.Project, Target: cfg.Target, Name: it.Name, Items: cfg.Items}
			if action == "restore" {
				r := a.runBackup(f.root, it, "手动", "", "")
				if !r.OK {
					t.Fatal(r.Error)
				}
				a.req.Backup.File = r.File
			}
			a.Sys = stateBrokenDuringDump{f}
			if action == "scheduled" {
				var out bytes.Buffer
				if BackupRun(a.Sys, &out, f.root, it.Name) == 0 || !strings.Contains(out.String(), "state.json") {
					t.Fatal(out.String())
				}
			} else if rc := a.backup(); rc == 0 || !strings.Contains(a.lastMsg, "state.json") {
				t.Fatalf("rc=%d msg=%s", rc, a.lastMsg)
			}
			if _, wrote := f.pipeIn[dumpCommand(it, nil, true)]; wrote || !sameFile(backupStatePath(f.root), []byte("{")) {
				t.Fatal("覆盖了损坏记录或继续恢复了数据")
			}
		})
	}
}

func TestBackupDeliveryStateWriteFailureProtectsQueue(t *testing.T) {
	f, a := backupAgent(t)
	bucket := &memS3{objs: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			if err := os.WriteFile(backupStatePath(f.root), []byte("{"), 0600); err != nil {
				t.Error(err)
			}
		}
		bucket.ServeHTTP(w, r)
	}))
	defer srv.Close()
	env := filepath.Join(t.TempDir(), "s3.env")
	if err := os.WriteFile(env, []byte("S3_ACCESS_KEY_ID=AKID\nS3_SECRET_ACCESS_KEY=test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	it := proto.BackupItem{Name: "data", Kind: "command", Command: "dump", EnvFiles: []string{env}, Keep: 1, Upload: &proto.BackupUpload{Endpoint: srv.URL, Bucket: "bkt", Keep: 10}}
	f.pipeOut = map[string]string{"dump": "data"}
	r := a.runBackup(f.root, it, "定时", "", "")
	if !r.OK || !strings.Contains(r.UploadError, "state.json") {
		t.Fatalf("%+v", r)
	}
	if err := os.Remove(backupStatePath(f.root)); err != nil {
		t.Fatal(err)
	}
	if n, ok, err := a.retryPendingUploads(f.root, []proto.BackupItem{it}, it.Name); err == nil || n != 1 || ok != 0 {
		t.Fatalf("补传状态 %d %d %v", n, ok, err)
	}
	q, err := loadPendingUploads(f.root)
	if err != nil || len(q) != 1 || q[0].File != r.File || !sameFile(backupStatePath(f.root), []byte("{")) {
		t.Fatalf("补传队列 %+v %v", q, err)
	}
}

func TestMonitorStateCorruptDuringNotification(t *testing.T) {
	f, a := backupAgent(t)
	if monitorAction(a, "alpha", "on") != 0 {
		t.Fatal(a.lastMsg)
	}
	if err := os.MkdirAll(backupMeta(f.root), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupConfigPath(f.root), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.monitorDir(), "state.json")
	var out bytes.Buffer
	a.Out = &out
	rc := a.monitorRun(func(_ []proto.MonitorChannel, e notify.Event) map[string]string {
		if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		return map[string]string{"stub": ""}
	})
	if rc == 0 || !strings.Contains(out.String(), "state.json") || !sameFile(path, []byte("{")) {
		t.Fatalf("rc=%d %s", rc, out.String())
	}
}

func TestBackupStateWriteErrorAndDisabledPlan(t *testing.T) {
	f, a := backupAgent(t)
	if err := a.recordRun(f.root, "db", proto.BackupRun{Time: f.Now(), OK: true}); err != nil {
		t.Fatal(err)
	}
	path := backupStatePath(f.root)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// 无效的时间无法编码，原有成功记录仍须保留。
	if err := a.recordRun(f.root, "db", proto.BackupRun{Time: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}); err == nil ||
		!sameFile(path, data) {
		t.Fatal("状态写入失败未上报，或已覆盖原件")
	}
	if err := saveJSON0600(backupConfigPath(f.root), backupConfig{On: false}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	a.req.Backup = &proto.BackupSpec{Project: "alpha", Target: "qa", Action: "before"}
	if rc := a.backup(); rc != 0 || !sameFile(path, []byte("{")) {
		t.Fatalf("显式关闭的备份不应执行或更改历史，rc=%d", rc)
	}
}

func TestMonitorBackupReadErrorDoesNotResolveFailure(t *testing.T) {
	f, a := backupAgent(t)
	if monitorAction(a, "alpha", "on") != 0 {
		t.Fatal(a.lastMsg)
	}
	cfg := backupConfig{Project: "alpha", Target: "qa", On: true, Items: []proto.BackupItem{{Name: "db"}}}
	if err := saveJSON0600(backupConfigPath(f.root), cfg); err != nil {
		t.Fatal(err)
	}
	if err := a.recordRun(f.root, "db", proto.BackupRun{Time: f.Now(), Error: "dump failed"}); err != nil {
		t.Fatal(err)
	}
	var notices []string
	check := func() {
		t.Helper()
		if rc := a.monitorRun(func(_ []proto.MonitorChannel, e notify.Event) map[string]string {
			if strings.Contains(strings.Join(e.Lines, " "), "dump failed") {
				notices = append(notices, e.Action)
			}
			return map[string]string{"stub": ""}
		}); rc != 0 {
			t.Fatal(rc)
		}
	}
	check()
	for _, path := range []string{backupStatePath(f.root), backupConfigPath(f.root)} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		check()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		check()
	}
	if err := a.recordRun(f.root, "db", proto.BackupRun{Time: f.Now(), OK: true}); err != nil {
		t.Fatal(err)
	}
	check()
	if strings.Join(notices, ",") != "alert,recovered" {
		t.Fatalf("不应在无法读取时误报恢复或再次告警 %v", notices)
	}
}
