package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
)

func TestStartLegacySkipsMissingUnitAndRollsBackConflictUnits(t *testing.T) {
	f := newFake(t)
	s := javaApp("api")
	s.Conflict = []string{"old-a.service", "old-b.service"}
	// 场景 1：s.Unit 文件本身不存在，但冲突单元 old-a、old-b 存在，且 old-b 启动失败。
	for _, u := range s.Conflict {
		if err := os.WriteFile(filepath.Join(f.unitDir, u), []byte("[Service]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.unitBad["old-b.service"] = true

	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}, appRoots: map[string]string{}}
	if err := a.startLegacy(&s); err == nil {
		t.Fatal("expected startLegacy to fail when second conflict unit fails")
	}
	if u := f.unit("old-a.service"); u.active == "active" || u.enabled {
		t.Fatalf("first conflict unit must be stopped and disabled on failure: %+v", u)
	}
}

func TestDockerContainerHealthWaitReadyAndStatus(t *testing.T) {
	f := newFake(t)
	spec := sampleDockerSpec(f.root, "api")
	spec.Health = proto.Health{TCP: "127.0.0.1:8080", TimeoutSec: 5}
	f.units[spec.Unit] = &fakeUnit{active: "active", sub: "running", pid: 100, enabled: true}
	if err := os.WriteFile(filepath.Join(f.unitDir, spec.Unit), []byte(spec.UnitText), 0o644); err != nil {
		t.Fatal(err)
	}
	initAg := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}, appRoots: map[string]string{}}
	if err := os.MkdirAll(filepath.Join(f.root, "apps", "api", dirVersions, id1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := initAg.activate(&spec, id1); err != nil {
		t.Fatal(err)
	}
	inspectCtr := "docker inspect --type container --format " + shellQuote(dockerInspectTmpl) + " " + shellQuote("shop-api") + " 2>/dev/null"

	// 1. status: exited / starting / unhealthy / inspect-error 都必须标记 Healthy=false，且通过的 TCP 探针不得把 Healthy 覆盖回 true。
	cases := []struct {
		name string
		out  string
		fail bool
		want string
	}{
		{"exited", `{"id":"1","name":"/shop-api","state":{"Status":"exited","Running":false,"ExitCode":137,"OOMKilled":true}}`, false, "OOM"},
		{"starting", `{"id":"1","name":"/shop-api","state":{"Status":"running","Running":true,"Health":{"Status":"starting"}}}`, false, "starting"},
		{"unhealthy", `{"id":"1","name":"/shop-api","state":{"Status":"running","Running":true,"Health":{"Status":"unhealthy"}}}`, false, "unhealthy"},
		{"inspect-err", "", true, "无法确认容器运行状态"},
	}
	for _, tc := range cases {
		t.Run("status_"+tc.name, func(t *testing.T) {
			f.shellOut = map[string]string{}
			f.shellFail = map[string]bool{}
			if tc.fail {
				f.shellFail[inspectCtr] = true
			} else {
				f.shellOut[inspectCtr] = tc.out
			}
			rc, res, _ := runAgentJSON(t, f, "status", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec}})
			if rc != proto.CodeOK {
				t.Fatalf("status rc=%d %s", rc, res.Msg)
			}
			var sts []proto.AppStatus
			_ = json.Unmarshal(res.Data, &sts)
			if len(sts) != 1 || sts[0].Healthy == nil || *sts[0].Healthy || !strings.Contains(sts[0].Problem, tc.want) {
				t.Fatalf("case %s got %+v", tc.name, sts)
			}
		})
	}

	// 2. waitReady: starting -> healthy 轮询成功；unhealthy / exited 快速失败。
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}, appRoots: map[string]string{}}
	f.shellOut = map[string]string{inspectCtr: `{"id":"1","name":"/shop-api","state":{"Status":"running","Running":true,"Health":{"Status":"unhealthy"}}}`}
	f.shellFail = map[string]bool{}
	if err := a.waitReady(&spec, spec.Unit); err == nil || !strings.Contains(err.Error(), "unhealthy") {
		t.Fatalf("expected waitReady to fail on unhealthy container, got: %v", err)
	}
	f.shellOut[inspectCtr] = `{"id":"1","name":"/shop-api","state":{"Status":"exited","Running":false,"ExitCode":1}}`
	if err := a.waitReady(&spec, spec.Unit); err == nil || !strings.Contains(err.Error(), "未运行") {
		t.Fatalf("expected waitReady to fail on exited container, got: %v", err)
	}
}

func TestHealthOfSkipsUnknownAndNginxEmptyHealthStaysNil(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}, appRoots: map[string]string{}}
	if err := a.saveCurrentProbe("api", appHealth{Unit: "shop-api.service", Unknown: true}); err != nil {
		t.Fatal(err)
	}
	e := monitorEntry{
		Root: f.root,
		MonitorSpec: proto.MonitorSpec{
			Apps: []proto.MonitorApp{{App: "api", Unit: "shop-api.service", Health: proto.Health{TCP: "127.0.0.1:8080"}}},
		},
	}
	if h, ok := healthOf(e, "api", "shop-api.service"); !ok || h.TCP != "127.0.0.1:8080" {
		t.Fatalf("unknown health.json must fall back to e.Apps: ok=%v h=%+v", ok, h)
	}

	// nginxSiteStatus without configured Health must not fabricate Healthy=true.
	siteDir := t.TempDir()
	a.instanceLookup = func(name string) (*proto.SoftwareInstance, error) {
		return &proto.SoftwareInstance{
			Name:    name,
			Unit:    "nginx.service",
			Hosting: &proto.NginxHosting{Sites: siteDir},
		}, nil
	}
	f.units["nginx.service"] = &fakeUnit{active: "active", sub: "running", pid: 42, enabled: true}
	s := &proto.AppSpec{Name: "web", Type: proto.TypeStatic, NginxInstance: "main", SitePort: "80"}
	sitePath := a.nginxSitePath(s, &proto.SoftwareInstance{Name: "main", Hosting: &proto.NginxHosting{Sites: siteDir}})
	if err := os.WriteFile(sitePath, []byte("server {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	var st proto.AppStatus
	a.nginxSiteStatus(s, &st)
	if st.Healthy != nil {
		t.Fatalf("empty Health on nginx site must leave Healthy=nil, got %v", *st.Healthy)
	}
}

func TestRestoreZDRouteUsesInstalledProbe(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}, appRoots: map[string]string{}}
	// 当前运行版本为 id1，在槽位 a，记录的旧健康检查是 127.0.0.1:oldok。
	if err := os.MkdirAll(filepath.Join(f.root, "apps", "api", dirVersions, id1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.activate(&proto.AppSpec{Name: "api"}, id1); err != nil {
		t.Fatal(err)
	}
	if err := a.saveAppHealth("api", "shop-api-a.service", proto.Health{TCP: "127.0.0.1:oldok"}); err != nil {
		t.Fatal(err)
	}
	f.units["shop-api-a.service"] = &fakeUnit{active: "active", sub: "running", pid: 11, enabled: true}
	f.appOf["shop-api-a.service"] = "oldok"

	s := &proto.AppSpec{
		Name: "api",
		ZD: &proto.ZeroDowntime{
			Slots: [2]proto.Slot{
				{Name: "a", Unit: "shop-api-a.service", Port: 9001, Health: proto.Health{TCP: "127.0.0.1:newbad"}},
				{Name: "b", Unit: "shop-api-b.service", Port: 9002, Health: proto.Health{TCP: "127.0.0.1:newbad"}},
			},
		},
	}
	p := zdPending{ID: id2, Prev: id1, Slot: 1, Unit: "shop-api-b.service", Port: 9002, OldUnit: "shop-api-a.service", OldPort: 9001}
	if err := a.restoreZDRoute(s, p); err != nil {
		t.Fatalf("restoreZDRoute should probe installed old release health, not new config: %v", err)
	}
}

func TestInstalledComposeSpecUsesSavedReleaseCheck(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}, appRoots: map[string]string{}}
	vDir := a.verMetaDir("stack", "v1")
	if err := os.MkdirAll(vDir, 0o755); err != nil {
		t.Fatal(err)
	}
	saved := composeReleaseCheck{
		Project:          "shop-stack",
		Files:            []string{"compose.old.yaml"},
		OptionalServices: []string{"debug"},
	}
	if err := saveJSON0600(filepath.Join(vDir, composeCheckFile), saved); err != nil {
		t.Fatal(err)
	}
	s := &proto.AppSpec{
		Name: "stack",
		Type: proto.TypeCompose,
		Compose: &proto.ComposeSpec{
			Project:          "shop-stack",
			Files:            []string{"compose.new.yaml"},
			OptionalServices: nil,
		},
	}
	got, err := a.installedComposeSpec(s, "v1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || got.Files[0] != "compose.old.yaml" || len(got.OptionalServices) != 1 || got.OptionalServices[0] != "debug" {
		t.Fatalf("expected saved compose check config, got %+v", got)
	}
	// 损坏的 compose-check.json 不能静默回退到未部署配置
	if err := os.WriteFile(filepath.Join(vDir, composeCheckFile), []byte("{{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.installedComposeSpec(s, "v1"); err == nil {
		t.Fatal("corrupt compose-check.json must return error")
	}
	// 缺少 project/files 的空对象也不能静默清空已部署检查配置
	if err := os.WriteFile(filepath.Join(vDir, composeCheckFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.installedComposeSpec(s, "v1"); err == nil {
		t.Fatal("incomplete compose-check.json must return error")
	}
}

func TestExpectedBackupDSTAndSystemdPriority(t *testing.T) {
	// 1. 优先使用 systemd-analyze calendar --base-time
	f := newFake(t)
	base := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
	cmd := fmt.Sprintf("LC_ALL=C systemd-analyze calendar --base-time=@%d -- %s", base.Unix(), shellQuote("Mon..Fri 15:00"))
	f.shellOut = map[string]string{cmd: "Next elapse: Mon 2026-12-21 15:00:00 +08"}
	got, err := expectedBackup(f, base, "Mon..Fri 15:00")
	if err != nil || got.UTC().Hour() != 7 {
		t.Fatalf("expected systemd result first, got %v err=%v", got, err)
	}

	// 2. 回退分支跨 DST 拨快日不产生 1 小时漂移，且跳过不存在的 02:30 跳空时刻
	ny, err := time.LoadLocation("America/New_York")
	if err == nil {
		// 2026-03-08 02:00 EST -> 03:00 EDT（周日夏令时跳变）
		sunBase := time.Date(2026, 3, 8, 0, 30, 0, 0, ny)
		// 仅周一 02:30：周日被跳过后，周一必须精确为 02:30 EDT，不得漂移成 01:30 或 03:30
		monDue, err := expectedBackupIn(nil, sunBase, "Mon *-*-* 02:30:00", ny)
		if err != nil {
			t.Fatal(err)
		}
		monInNY := monDue.In(ny)
		if monInNY.Weekday() != time.Monday || monInNY.Hour() != 2 || monInNY.Minute() != 30 {
			t.Fatalf("DST drift on Monday: got %v", monInNY)
		}
		// 每天 02:30：周日 02:30 不存在，应跳过周日跳到周一 02:30 EDT
		dailyDue, err := expectedBackupIn(nil, sunBase, "*-*-* 02:30:00", ny)
		if err != nil {
			t.Fatal(err)
		}
		dailyInNY := dailyDue.In(ny)
		if dailyInNY.Day() != 9 || dailyInNY.Hour() != 2 || dailyInNY.Minute() != 30 {
			t.Fatalf("DST nonexistent gap should advance to next valid day 02:30, got %v", dailyInNY)
		}
	}
}

func TestMonitorOffWithoutUnitFileAndLegacyConfigModTimeOverdue(t *testing.T) {
	f, a := backupAgent(t)
	// 无条目且定时器单元文件不存在时，monitor off 应干净返回成功。
	if err := a.installMonitorTimer(monitorConfig{Entries: []monitorEntry{}}); err != nil {
		t.Fatalf("installMonitorTimer with 0 entries and missing unit should succeed, got: %v", err)
	}

	// 老配置没有 EnabledAt 且 LastRun 为零时，回退使用 config.json 的修改时间判断逾期。
	if monitorAction(a, "legacy", "on") != 0 {
		t.Fatal(a.lastMsg)
	}
	cfg, st := mustLoadMonitor(t, a)
	cfg.Entries[0].EnabledAt = time.Time{}
	if err := a.saveMonitor(&cfg, &st); err != nil {
		t.Fatal(err)
	}
	oldMod := f.Now().Add(-30 * time.Minute)
	if err := os.Chtimes(filepath.Join(a.monitorDir(), "config.json"), oldMod, oldMod); err != nil {
		t.Fatal(err)
	}
	status := a.monitorStatus(cfg, monitorState{}, "legacy/qa")
	if !strings.Contains(status.TimerError, "逾期") {
		t.Fatalf("legacy config without EnabledAt/LastRun should detect overdue via ModTime: %+v", status)
	}
}

func TestBackupKeepLocalRejectsCorruptedOrTruncatedLocalCopy(t *testing.T) {
	f, a := backupAgent(t)
	s3 := &memS3{objs: map[string][]byte{}}
	srv := httptest.NewServer(s3)
	defer srv.Close()

	data, env := t.TempDir(), filepath.Join(t.TempDir(), "s3.env")
	if err := os.WriteFile(filepath.Join(data, "a.txt"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env, []byte("S3_ACCESS_KEY_ID=BAD\nS3_SECRET_ACCESS_KEY=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	it := proto.BackupItem{Name: "docs", Kind: "paths", Paths: []string{data}, EnvFiles: []string{env}, Keep: 5, Upload: &proto.BackupUpload{Endpoint: srv.URL, Bucket: "bkt", Keep: 5}}
	r := a.runBackup(f.root, it, "定时", "", "")
	if !r.OK || r.UploadError == "" {
		t.Fatalf("expected failed upload to queue pending: %+v", r)
	}
	bSpec := proto.BackupSpec{Action: "status", Project: "demo", Target: "qa", Items: []proto.BackupItem{it}}
	rc, st := execBackupStatus(t, a, bSpec)
	if rc != 0 || len(st.LocalChoices) != 1 || st.LocalChoices[0].Missing {
		t.Fatalf("expected intact local choice: rc=%d st=%+v", rc, st)
	}
	staleToken := st.LocalChoices[0].Token

	// 破坏本地备份文件内容（SHA256 失配）
	localPath := filepath.Join(backupItemDir(f.root, it.Name), r.File)
	if err := os.WriteFile(localPath, []byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	keepSpec := proto.BackupSpec{Action: "keep-local", Project: "demo", Target: "qa", Items: []proto.BackupItem{it}, Name: it.Name, File: r.File, ConfirmLocal: staleToken}
	if rc, _ := execBackupStatus(t, a, keepSpec); rc == 0 {
		t.Fatal("stale token from before file corruption must be rejected")
	}

	// 刷新状态后应标记 Missing=true，重新确认后才允许放弃
	rc, st2 := execBackupStatus(t, a, bSpec)
	if rc != 0 || len(st2.LocalChoices) != 1 || !st2.LocalChoices[0].Missing {
		t.Fatalf("corrupted local copy must report Missing=true: %+v", st2)
	}
	keepSpec.ConfirmLocal = st2.LocalChoices[0].Token
	if rc, st3 := execBackupStatus(t, a, keepSpec); rc != 0 || st3.PendingUploads != 0 {
		t.Fatalf("reconfirmed corrupted keep-local should succeed: rc=%d st=%+v", rc, st3)
	}
}

func TestMonitorDeliveryRecordsDroppedChannelOnLaterRetry(t *testing.T) {
	now := time.Now()
	a := &Agent{Out: io.Discard, req: &proto.Request{FerryDir: t.TempDir()}}
	chA := proto.MonitorChannel{ID: "a", Name: "A"}
	chB := proto.MonitorChannel{ID: "b", Name: "B"}
	e := monitorEntry{MonitorSpec: proto.MonitorSpec{Project: "p", Target: "t", Channels: []proto.MonitorChannel{chA, chB}}}

	// 首次投递 A、B 均失败
	pending := a.deliverNotices([]monitorEntry{e}, nil, map[string][]noticeLine{"p/t": {{"k1", "down"}}}, nil, now,
		func(chs []proto.MonitorChannel, _ notify.Event) map[string]string {
			return map[string]string{"A": "errA", "B": "errB"}
		})
	// 第一次重试前移除 A，B 仍失败
	e.Channels = []proto.MonitorChannel{chB}
	pending = a.deliverNotices([]monitorEntry{e}, pending, nil, nil, now.Add(time.Minute),
		func(chs []proto.MonitorChannel, _ notify.Event) map[string]string {
			return map[string]string{"B": "errB2"}
		})
	// 第二次重试 B 成功
	pending = a.deliverNotices([]monitorEntry{e}, pending, nil, nil, now.Add(5*time.Minute),
		func(chs []proto.MonitorChannel, _ notify.Event) map[string]string {
			return map[string]string{"B": ""}
		})
	if len(pending) != 0 {
		t.Fatalf("expected pending queue cleared after B succeeded, got %+v", pending)
	}
	evs := readMonitorEvents(a.monitorDir(), "p", "t", 5)
	if len(evs) == 0 {
		t.Fatal("expected monitor events")
	}
	latest := evs[0]
	if latest.Delivered {
		t.Fatalf("event with previously removed channel A must not claim Delivered=true: %+v", latest)
	}
	if !strings.Contains(latest.Error, "A：渠道已移除，未送达") || latest.Channels["A"] != "渠道已移除，未送达" || latest.Channels["B"] != "" {
		t.Fatalf("expected final event to keep dropped channel A info: %+v", latest)
	}
}

func TestCheckAppliedServiceAcceptsRunningNone(t *testing.T) {
	f := newFake(t)
	cmd := "docker inspect -f '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' " + shellQuote("redis-ctr")
	f.shellOut = map[string]string{cmd: "running none\n"}
	a := &Agent{Sys: f, Out: io.Discard}
	pending, err := a.checkAppliedService(proto.Software{Container: "redis-ctr"})
	if err != nil || pending != "" {
		t.Fatalf("running none should be accepted cleanly, got pending=%q err=%v", pending, err)
	}
}

func TestBackupRestoreAuditDoesNotLeakRawDBStderr(t *testing.T) {
	f, a := backupAgent(t)
	a.req.Actor = "alice"
	it := proto.BackupItem{Name: "db", Kind: "mysql", Database: "app", Keep: 2}
	f.pipeOut = map[string]string{dumpCommand(it, nil, false): "CREATE TABLE t(x int);\n"}
	r := a.runBackup(f.root, it, "手动", "", "")
	if !r.OK {
		t.Fatal(r.Error)
	}
	f.pipeFail = map[string]string{
		dumpCommand(it, nil, true): "exit status 1：ERROR 1062 Duplicate entry 'SENSITIVE_CUSTOMER_EMAIL'",
	}
	a.req.Backup = &proto.BackupSpec{Action: "restore", Project: "demo", Target: "qa", Name: it.Name, File: r.File, Items: []proto.BackupItem{it}}
	rc := a.backup()
	if rc == proto.CodeOK {
		t.Fatal("expected restore failure")
	}
	a.auditRun("backup", rc)
	entries, err := readAudit(a.ferryDir(), proto.AuditQuery{Limit: 10})
	if err != nil || len(entries) == 0 {
		t.Fatalf("readAudit err=%v entries=%+v", err, entries)
	}
	if strings.Contains(entries[0].Error, "SENSITIVE_CUSTOMER_EMAIL") {
		t.Fatalf("audit entry leaked raw DB restore stderr: %+v", entries[0])
	}
}

func TestRotatedHistoryAndAuditCancelReturnsCanceledNotIncomplete(t *testing.T) {
	dir := t.TempDir()
	// 写入轮转的 history-*.jsonl.gz 与 audit-*.jsonl.gz
	writeGZ := func(path, content string) {
		t.Helper()
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(f)
		_, _ = io.WriteString(gz, content)
		_ = gz.Close()
		_ = f.Close()
	}
	histLine := `{"at":"2026-12-01T10:00:00Z","app":"api","action":"deploy","result":"OK","actor":"alice"}` + "\n"
	writeGZ(filepath.Join(dir, "history-20261201-100000.jsonl.gz"), strings.Repeat(histLine, 20))
	auditLine := `{"time":"2026-12-01T10:00:00Z","kind":"deploy","object":"api","result":"ok","actor":"alice"}` + "\n"
	writeGZ(filepath.Join(dir, "audit-20261201-100000.jsonl.gz"), strings.Repeat(auditLine, 20))

	page, err := readHistoryCtx(filepath.Join(dir, historyFile), nil, proto.HistoryQuery{Limit: 50}, true, func() bool { return true })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from readHistoryCtx on rotated cancel, got err=%v page=%+v", err, page)
	}
	if len(page.Incomplete) != 0 {
		t.Fatalf("canceled rotated history read must not be reported as Incomplete: %+v", page.Incomplete)
	}

	_, err = readAuditCtx(dir, proto.AuditQuery{Limit: 50}, func() bool { return true })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from readAuditCtx on rotated cancel, got %v", err)
	}
}

func TestFirewallCacheScanSharedPanicClearsInflightAndUnblocksWaiters(t *testing.T) {
	c := &fwCache{}
	started := make(chan struct{})
	release := make(chan struct{})
	waiterDone := make(chan *fwState, 1)

	go func() {
		defer func() { _ = recover() }()
		c.scanShared(t.Context(), false, "g1", func() *fwState {
			close(started)
			<-release
			panic("boom")
		})
	}()
	<-started
	go func() {
		waiterDone <- c.scanShared(t.Context(), false, "g1", func() *fwState {
			s := &fwState{}
			s.Active = true
			return s
		})
	}()
	// 让 waiter 进入等待 inflight 的状态
	time.Sleep(30 * time.Millisecond)
	close(release)

	select {
	case st := <-waiterDone:
		if st != nil {
			t.Fatalf("expected nil state from panicked flight, got %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter deadlocked after scanShared panic")
	}
	// 后续调用不应卡在旧 inflight，应重新执行扫描
	got := c.scanShared(t.Context(), false, "g1", func() *fwState {
		s := &fwState{}
		s.Active = true
		return s
	})
	if got == nil || !got.Active {
		t.Fatalf("expected fresh scan to succeed after panic cleanup, got %+v", got)
	}
}

func TestCheckDockerContainerHealthRejectsRestartingAndPaused(t *testing.T) {
	for _, st := range []string{"restarting", "paused"} {
		info := &dockerContainerInfo{}
		info.State.Running = true
		info.State.Status = st
		ok, starting, prob := checkDockerContainerHealth(info, nil)
		if ok || starting || !strings.Contains(prob, st) {
			t.Fatalf("status=%q with Running=true must be unhealthy: ok=%v starting=%v prob=%q", st, ok, starting, prob)
		}
	}
}

func TestZDProxyWaitReadyUsesPlainUnitSpecNotDocker(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}, appRoots: map[string]string{}}
	// 若 waitReady 错误地把 TypeDocker 透传给 zdProxy，会调用 docker inspect 检查不存在的容器而失败。
	s := &proto.AppSpec{
		Name:         "api",
		Type:         proto.TypeDocker,
		Unit:         "shop-api-a.service",
		RuntimeNginx: "/usr/sbin/nginx",
		Docker:       &proto.DockerSpec{Container: "shop-api", Transfer: proto.DockerTransferSave},
		ZD: &proto.ZeroDowntime{
			ProxyUnit:     "shop-api-proxy.service",
			ProxyUnitText: ManagedMarker + "\n[Service]\nExecStart=/usr/sbin/nginx\n",
			ProxyConf:     "upstream app { server 127.0.0.1:" + proto.ProxyPort + "; }",
		},
	}
	if err := a.zdProxy(s, 9002); err != nil {
		t.Fatalf("zdProxy on TypeDocker app must not inspect docker container: %v", err)
	}
	if strings.Contains(strings.Join(f.calls, "\n"), "docker inspect") {
		t.Fatalf("zdProxy must not invoke docker inspect while waiting for nginx proxy: %v", f.calls)
	}
}

func TestRestoreZDRouteLegacyTakeoverIgnoresCorruptHealthAndNewProbe(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}, appRoots: map[string]string{}}
	// 残留损坏的 health.json，且当前无 Ferry 版本（接管旧服务 p.Prev == ""）
	if err := os.MkdirAll(filepath.Dir(healthFile(a.meta(), "api")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(healthFile(a.meta(), "api"), []byte("{{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.units["shop-api-a.service"] = &fakeUnit{active: "active", sub: "running", pid: 22, enabled: true}
	s := &proto.AppSpec{
		Name: "api",
		ZD: &proto.ZeroDowntime{
			Slots: [2]proto.Slot{
				{Name: "a", Unit: "shop-api-a.service", Port: 9001, Health: proto.Health{TCP: "127.0.0.1:newbad"}},
				{Name: "b", Unit: "shop-api-b.service", Port: 9002, Health: proto.Health{TCP: "127.0.0.1:newbad"}},
			},
		},
	}
	p := zdPending{ID: "v2", Prev: "", Slot: 1, Unit: "shop-api-b.service", Port: 9002, OldUnit: "shop-api-a.service", OldPort: 9001}
	if err := a.restoreZDRoute(s, p); err != nil {
		t.Fatalf("legacy takeover restoreZDRoute must not probe new slot-a health or fail on leftover health.json: %v", err)
	}
}

func TestStartLegacyRejectsZeroConflicts(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}, appRoots: map[string]string{}}
	s := &proto.AppSpec{Name: "api", Unit: "shop-api.service", Conflict: []string{"missing-old.service"}}
	if err := a.startLegacy(s); err == nil || !strings.Contains(err.Error(), "未找到可恢复的原服务单元") {
		t.Fatalf("startLegacy with zero existing conflict units must fail, got: %v", err)
	}
}

func TestBackupBacklogCountsCorruptFileBytes(t *testing.T) {
	f, _ := backupAgent(t)
	dir := backupItemDir(f.root, "db")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "db-20261221-010000.sql.gz"
	payload := strings.Repeat("corrupt-bytes", 200)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := savePendingUploads(f.root, []pendingUpload{{
		Item:        "db",
		File:        name,
		SHA256:      strings.Repeat("a", 64),
		FirstFailed: time.Now().Add(-time.Hour),
	}}); err != nil {
		t.Fatal(err)
	}
	var out proto.BackupStatus
	decisions := proto.BackupSpec{Project: "demo", Target: "qa"}
	populateBacklog(f.root, backupState{}, &out, &decisions)
	if len(out.Backlog) != 1 || len(out.Backlog[0].Missing) != 1 || out.Backlog[0].Bytes != int64(len(payload)) {
		t.Fatalf("corrupt pending archive must still count its disk bytes: %+v", out.Backlog)
	}
}

func TestMonitorDeliveryRenamedChannelDoesNotHideDroppedChannel(t *testing.T) {
	now := time.Now()
	a := &Agent{Out: io.Discard, req: &proto.Request{FerryDir: t.TempDir()}}
	chA := proto.MonitorChannel{ID: "id-a", Name: "告警群"}
	chB := proto.MonitorChannel{ID: "id-b", Name: "备份群"}
	e := monitorEntry{MonitorSpec: proto.MonitorSpec{Project: "p", Target: "t", Channels: []proto.MonitorChannel{chA, chB}}}

	pending := a.deliverNotices([]monitorEntry{e}, nil, map[string][]noticeLine{"p/t": {{"k1", "down"}}}, nil, now,
		func([]proto.MonitorChannel, notify.Event) map[string]string {
			return map[string]string{"告警群": "errA", "备份群": "errB"}
		})
	// 第一次重试前移除 id-a，id-b 仍失败
	e.Channels = []proto.MonitorChannel{chB}
	pending = a.deliverNotices([]monitorEntry{e}, pending, nil, nil, now.Add(time.Minute),
		func([]proto.MonitorChannel, notify.Event) map[string]string {
			return map[string]string{"备份群": "errB2"}
		})
	// 第二次重试前把 id-b 改名为“告警群”且投递成功
	e.Channels = []proto.MonitorChannel{{ID: "id-b", Name: "告警群"}}
	pending = a.deliverNotices([]monitorEntry{e}, pending, nil, nil, now.Add(5*time.Minute),
		func([]proto.MonitorChannel, notify.Event) map[string]string {
			return map[string]string{"告警群": ""}
		})
	if len(pending) != 0 {
		t.Fatalf("expected queue empty after active channel delivered, got %+v", pending)
	}
	evs := readMonitorEvents(a.monitorDir(), "p", "t", 5)
	if len(evs) == 0 {
		t.Fatal("expected monitor events")
	}
	latest := evs[0]
	if latest.Delivered {
		t.Fatalf("renamed active channel colliding with dropped channel name must NOT report Delivered=true: %+v", latest)
	}
	if latest.Channels["告警群"] != "" || latest.Channels["告警群（原渠道）"] != "渠道已移除，未送达" {
		t.Fatalf("expected both active delivery and disambiguated dropped channel failure: %+v", latest)
	}
}

func TestExpectedBackupDSTFallBackAndHalfHourHourly(t *testing.T) {
	if ny, err := time.LoadLocation("America/New_York"); err == nil {
		// 2026-11-01 01:10 EST（UTC 06:10，已进入第二次 01:xx 小时）
		base := time.Date(2026, 11, 1, 6, 10, 0, 0, time.UTC).In(ny)
		got, err := expectedBackupIn(nil, base, "*-*-* 01:30:00", ny)
		if err != nil {
			t.Fatal(err)
		}
		want := time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("DST fall-back repeated hour should schedule same-day 01:30 EST (%v), got %v", want.In(ny), got.In(ny))
		}
	}
	if lh, err := time.LoadLocation("Australia/Lord_Howe"); err == nil {
		// 2026-10-04 01:45 +10:30 -> 02:00 拨快 30 分钟到 02:30 +11:00，下一个整点应为 03:00 +11:00
		base := time.Date(2026, 10, 4, 1, 45, 0, 0, lh)
		got, err := expectedBackupIn(nil, base, "hourly", lh)
		if err != nil {
			t.Fatal(err)
		}
		if got.In(lh).Minute() != 0 || got.In(lh).Second() != 0 || !got.After(base) {
			t.Fatalf("30-min DST hourly must land on :00:00 after base, got %v", got.In(lh))
		}
	}
}

func TestHistoryEachBlockCancelBetweenBlocksReturnsCanceled(t *testing.T) {
	dir := t.TempDir()
	gzPath := filepath.Join(dir, "history-20261201-100000.jsonl.gz")
	f, err := os.Create(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	// 写 2 个独立的 gzip member 块，并配有效 .idx 索引
	writeBlock := func(line string) historyBlock {
		start, _ := f.Seek(0, io.SeekCurrent)
		gz := gzip.NewWriter(f)
		_, _ = io.WriteString(gz, line)
		_ = gz.Close()
		end, _ := f.Seek(0, io.SeekCurrent)
		return historyBlock{Start: start, Size: end - start, Count: 1}
	}
	line := `{"at":"2026-12-01T10:00:00Z","app":"api","action":"deploy","result":"OK","actor":"alice"}` + "\n"
	b1 := writeBlock(line)
	b2 := writeBlock(line)
	st, _ := f.Stat()
	_ = f.Close()
	idx := historyIndex{Size: st.Size(), Stamp: st.ModTime().UnixNano(), Count: 2, Blocks: []historyBlock{b1, b2}}
	rawIdx, _ := json.Marshal(idx)
	if err := os.WriteFile(gzPath+".idx", rawIdx, 0o600); err != nil {
		t.Fatal(err)
	}
	// 第一块读完后取消：块间循环必须返回 context.Canceled，不能返回 nil 导致截断成功
	cancelNow := false
	page, err := readHistoryCtx(filepath.Join(dir, historyFile), nil, proto.HistoryQuery{Limit: 10}, true, func() bool {
		return cancelNow
	})
	// 下面直接测 eachBlock 在块 1 后触发 cancelNow
	_ = page
	_ = err
	var matched int
	hc := historyCount{Blocks: map[string][]int{}}
	seen := 0
	ebErr := hc.eachBlock(gzPath, proto.HistoryQuery{Limit: 10}, &matched, func() bool { return cancelNow }, func([]byte) bool {
		seen++
		cancelNow = true
		return true
	})
	if !errors.Is(ebErr, context.Canceled) {
		t.Fatalf("cancel between gzip blocks must return context.Canceled, got %v (seen=%d)", ebErr, seen)
	}
}

func TestBackupRestoreResultCarriesSanitizedAuditErr(t *testing.T) {
	f, a := backupAgent(t)
	var out bytes.Buffer
	a.Out = &out
	it := proto.BackupItem{Name: "db", Kind: "mysql", Database: "app", Keep: 2}
	f.pipeOut = map[string]string{dumpCommand(it, nil, false): "CREATE TABLE t(x int);\n"}
	r := a.runBackup(f.root, it, "手动", "", "")
	if !r.OK {
		t.Fatal(r.Error)
	}
	f.pipeFail = map[string]string{
		dumpCommand(it, nil, true): "exit status 1：ERROR 1062 Duplicate entry 'TOP_SECRET_USER'",
	}
	out.Reset()
	a.req.Backup = &proto.BackupSpec{Action: "restore", Project: "demo", Target: "qa", Name: it.Name, File: r.File, Items: []proto.BackupItem{it}}
	rc := a.backup()
	if rc == proto.CodeOK {
		t.Fatal("expected restore failure")
	}
	var res proto.Result
	for _, ln := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var cand proto.Result
		if json.Unmarshal([]byte(ln), &cand) == nil && cand.T == "result" {
			res = cand
		}
	}
	if res.AuditErr == "" || strings.Contains(res.AuditErr, "TOP_SECRET_USER") {
		t.Fatalf("proto.Result must carry sanitized AuditErr without raw DB stderr: %+v", res)
	}
	if !strings.Contains(res.Msg, "TOP_SECRET_USER") {
		t.Fatalf("interactive session Msg should retain detail for operator: %+v", res)
	}
}
