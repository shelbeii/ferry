package agent

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestReviewUploadPolicyEndToEnd(t *testing.T) {
	f, a := backupAgent(t)
	first, second := &memS3{objs: map[string][]byte{}}, &memS3{objs: map[string][]byte{}}
	src, dst := httptest.NewServer(first), httptest.NewServer(second)
	defer src.Close()
	defer dst.Close()
	count := func(bucket *memS3) int { bucket.mu.Lock(); defer bucket.mu.Unlock(); return len(bucket.objs) }
	data, env := t.TempDir(), filepath.Join(t.TempDir(), "s3.env")
	if err := os.WriteFile(filepath.Join(data, "a"), []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	creds := func(id string) {
		t.Helper()
		if err := os.WriteFile(env, []byte("S3_ACCESS_KEY_ID="+id+"\nS3_SECRET_ACCESS_KEY=secret\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	it := proto.BackupItem{Name: "docs", Kind: "paths", Paths: []string{data}, EnvFiles: []string{env}, Keep: 10, Upload: &proto.BackupUpload{Endpoint: src.URL, Bucket: "bkt", Prefix: "old/", Keep: 10}}
	pending := func() string {
		t.Helper()
		f.now = f.now.Add(time.Second)
		creds("BAD")
		r := a.runBackup(f.root, it, "定时", "", "")
		if !r.OK || r.UploadError == "" {
			t.Fatal(r)
		}
		creds("AKID")
		return r.File
	}
	act := func(action, file, token string, success bool) proto.BackupStatus {
		t.Helper()
		b := proto.BackupSpec{Action: action, Project: "demo", Target: "qa", Items: []proto.BackupItem{it}}
		if action == "keep-local" {
			b.Name = it.Name
			b.File = file
			b.ConfirmLocal = token
		} else {
			b.RetryPolicy = token
		}
		rc, status := execBackupStatus(t, a, b)
		if (rc == 0) != success {
			t.Fatalf("%s rc=%d %s", action, rc, a.lastMsg)
		}
		return status
	}
	pending()
	if s := act("retry-upload", "", "", true); s.PendingUploads != 0 || count(first) != 1 {
		t.Fatal("仅换凭据应可续传", s)
	}
	pending()
	file := pending()
	it.Upload.Endpoint = dst.URL
	old := act("status", "", "", true)
	if len(old.LocalChoices) != 2 || old.RetryPolicy == "" || len(old.PolicyChanges) != 1 {
		t.Fatal(old)
	}
	for range 2 {
		act("retry-upload", "", "", false)
	}
	it.Upload.Prefix = "new/"
	act("retry-upload", "", old.RetryPolicy, false)
	act("keep-local", file, old.LocalChoices[1].Token, false)
	if count(second) != 0 {
		t.Fatal("未经确认就迁移了旧归档")
	}
	before := act("status", "", "", true)
	token := before.LocalChoices[1].Token
	act("keep-local", file, "", false)
	act("keep-local", file, before.RetryPolicy, false)
	act("keep-local", before.LocalChoices[0].File, token, false)
	local := filepath.Join(backupItemDir(f.root, it.Name), file)
	saved, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	after := act("keep-local", file, token, true)
	if after.PendingUploads != 1 || len(after.LocalChoices) != 1 || count(second) != 0 || !sameFile(local, saved) || !after.Backlog[0].LastUpload.Equal(*before.Backlog[0].LastUpload) {
		t.Fatal(after)
	}
	act("keep-local", file, token, false)
	act("retry-upload", "", before.RetryPolicy, false)
	if count(second) != 0 {
		t.Fatal("队列变化后旧迁移确认仍有效")
	}
	if s := act("retry-upload", "", after.RetryPolicy, true); s.PendingUploads != 0 || count(second) != 1 {
		t.Fatal(s)
	}
	it.Upload.Endpoint = src.URL
	missing := pending()
	path := filepath.Join(backupItemDir(f.root, it.Name), missing)
	it.Upload.Endpoint = dst.URL
	last := act("status", "", "", true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	act("keep-local", missing, last.LocalChoices[0].Token, false)
	last = act("status", "", "", true)
	if !last.LocalChoices[0].Missing {
		t.Fatal("缺失文件未提示")
	}
	if s := act("keep-local", missing, last.LocalChoices[0].Token, true); s.PendingUploads != 0 {
		t.Fatal(s)
	}
	if err := saveJSON0600(backupConfigPath(f.root), backupConfig{Project: "demo", Target: "qa", On: true, Items: []proto.BackupItem{it}}); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	f.now = f.now.Add(time.Second)
	if BackupRun(f, &log, f.root, it.Name) != 0 || count(second) != 2 {
		t.Fatal(log.String())
	}
	if !sameFile(local, saved) {
		t.Fatal("本地副本未保留")
	}
}

func TestReviewMonitorOrphanAndOverdue(t *testing.T) {
	f, a := backupAgent(t)
	timer := monitorUnit + ".timer"
	if monitorAction(a, "one", "on") != 0 {
		t.Fatal(a.lastMsg)
	}
	if monitorAction(a, "other", "off") != 0 || !f.unit(timer).enabled {
		t.Fatal("关闭无关项目误停共用定时器")
	}
	cfg, st := mustLoadMonitor(t, a)
	f.unit(timer).nextElapse = "2026-12-21 10:15:00 CST"
	st.LastRun = f.Now()
	f.now = f.now.Add(20 * time.Minute)
	status := a.monitorStatus(cfg, st, "one/qa")
	if !strings.Contains(status.TimerError, "逾期") || status.Next != f.unit(timer).nextElapse {
		t.Fatal(status)
	}
	st.LastRun = f.Now()
	if s := a.monitorStatus(cfg, st, "one/qa"); s.TimerError != "" {
		t.Fatal(s)
	}
	if err := a.saveMonitor(&monitorConfig{Entries: []monitorEntry{}}, nil); err != nil {
		t.Fatal(err)
	}
	cfg, st = mustLoadMonitor(t, a)
	if a.monitorStatus(cfg, st, "one/qa").TimerError == "" {
		t.Fatal("未提示残留")
	}
	a.Sys = ignoreDisable{f}
	if monitorAction(a, "one", "off") == 0 {
		t.Fatal("未验证关闭结果")
	}
	a.Sys = f
	if monitorAction(a, "one", "off") != 0 || f.unit(timer).enabled || f.unit(timer).active != "inactive" {
		t.Fatal(a.lastMsg)
	}
	if monitorAction(a, "one", "off") != 0 {
		t.Fatal("重复关闭", a.lastMsg)
	}
}

func TestMonitorMonotonicNext(t *testing.T) {
	p := parseProps("NextElapseUSecRealtime=n/a\nNextElapseUSecMonotonic=1h 5min\n")
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.Local)
	want := now.Add(5 * time.Minute).Format("Mon 2006-01-02 15:04:05 MST")
	if next := monitorNext(p, now, func() (time.Duration, bool) { return time.Hour, true }); next != want {
		t.Fatalf("next=%q want=%q", next, want)
	}
	if next := monitorNext(p, now, func() (time.Duration, bool) { return 0, false }); next != "" {
		t.Fatalf("无法读取开机时间时不应推测下次执行时间：%s", next)
	}
	p.NextElapse = want
	if next := monitorNext(p, now, nil); next != want {
		t.Fatal(next)
	}
}

func TestReviewCalendarOffsetsAndFallback(t *testing.T) {
	for zone, want := range map[string]int{"+08": 7, "+0800": 7, "+08:00": 7, "-04": 19, "UTC": 15} {
		stamp, err := calendarTimestamp("Mon 2026-12-21 15:00:00 " + zone)
		if err != nil || stamp.UTC().Hour() != want {
			t.Fatal(zone, stamp, err)
		}
	}
	base := time.Date(2026, 12, 18, 16, 0, 0, 0, time.Local)
	due, err := expectedBackup(nil, base, "Mon..Fri 15:00")
	if err != nil || due.Weekday() != time.Monday || due.Day() != 21 {
		t.Fatal(due, err)
	}
	if _, err := expectedBackup(nil, base, "*-*-01 01:00"); err == nil {
		t.Fatal("无法核实时不能猜测时间")
	}
	f := newFake(t)
	f.shellOut = map[string]string{}
	expr := "*-*-01 15:00:00"
	f.shellOut[fmt.Sprintf("LC_ALL=C systemd-analyze calendar --base-time=@%d -- %s", base.Unix(), shellQuote(expr))] = "Next elapse: Fri 2027-01-01 15:00:00 +08"
	if got, err := expectedBackup(f, base, expr); err != nil || got.UTC().Hour() != 7 {
		t.Fatal(got, err)
	}
}

// 只调用 calendar 子命令，不需要 PID 1 运行 systemd，也不访问主机定时器。
func TestReviewCalendarSystemd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("需要 Linux 上的 systemd-analyze")
	}
	help, err := exec.Command("systemd-analyze", "--help").Output()
	if err != nil || !bytes.Contains(help, []byte("--base-time")) {
		t.Skip("当前 systemd-analyze 不支持 --base-time")
	}
	t.Setenv("TZ", "<+08>-8")
	base := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
	want := time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC)
	got, err := expectedBackup(NewSystem(), base, "*-*-01 15:00:00")
	if err != nil || !got.Equal(want) {
		t.Fatalf("systemd 实际输出解析得到 %v，期望 %v，错误 %v", got, want, err)
	}
}
