package agent

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func setupHostingNginx(t *testing.T, f *fakeSys, a *Agent, instances map[string]*proto.SoftwareInstance, name string, running bool) *proto.SoftwareInstance {
	t.Helper()
	dir := filepath.Join(f.root, "sw", name)
	sites := filepath.Join(dir, "sites")
	conf := filepath.Join(dir, "nginx.conf")
	bin := filepath.Join(dir, "sbin", "nginx")
	for _, d := range []string{sites, filepath.Dir(bin)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(conf, []byte("events{}\n"), 0o644)
	_ = os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	in := &proto.SoftwareInstance{
		Name: name,
		Kind: "nginx",
		Dir:  dir,
		Unit: swUnit(name),
		User: "www-data",
		Hosting: &proto.NginxHosting{
			Prefix: dir,
			Config: conf,
			Sites:  sites,
			Binary: bin,
		},
	}
	instances[name] = in
	a.instanceLookup = func(n string) (*proto.SoftwareInstance, error) {
		if hit, ok := instances[n]; ok {
			return hit, nil
		}
		return nil, os.ErrNotExist
	}
	if f.users == nil {
		f.users = map[string]bool{}
	}
	f.users["www-data"] = true
	if running {
		f.units[in.Unit] = &fakeUnit{active: "active", sub: "running", pid: 4242, enabled: true}
	} else {
		f.units[in.Unit] = &fakeUnit{active: "inactive", sub: "dead"}
	}
	return in
}

func TestSwitchStaticRollbackCleansBindingAndPrePublishAndDisabled(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, cmd: "deploy", req: &proto.Request{Root: f.root, FerryDir: filepath.Join(f.root, "ferry"), Project: "demo", Target: "prod"}, appRoots: map[string]string{}}
	instances := map[string]*proto.SoftwareInstance{}
	in := setupHostingNginx(t, f, a, instances, "ngx1", true)

	makeRelease := func(id, port string) {
		if err := os.MkdirAll(a.releaseDir("web", id), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(a.verMetaDir("web", id), 0o755); err != nil {
			t.Fatal(err)
		}
		conf := ManagedMarker + "\nserver { listen " + port + "; server_name demo.local; root /tmp; }\n"
		if err := os.WriteFile(a.verFile("web", id, "nginx.conf"), []byte(conf), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 首次部署在 waitProbe 失败：回滚必须撤下站点配置且清理 nginx-site.json 绑定。
	makeRelease("v1", "8081")
	s1 := &proto.AppSpec{
		Name: "web", Type: proto.TypeStatic, NginxInstance: in.Name, SitePort: "8081",
		Health: proto.Health{TCP: "127.0.0.1:8081", TimeoutSec: 1},
	}
	res, msg := a.switchStatic(s1, "v1", "")
	if res != "ROLLED_BACK" {
		t.Fatalf("first deploy probe failure expected ROLLED_BACK, got %s (%s)", res, msg)
	}
	reloads := 0
	for _, c := range f.calls {
		if c == "reload "+in.Unit {
			reloads++
		}
	}
	if reloads != 2 {
		t.Fatalf("expected 2 reloads (publish + rollback teardown), got %d (calls=%v)", reloads, f.calls)
	}
	if exists(a.nginxSitePath(s1, in)) {
		t.Fatalf("site config must be removed on first-deploy rollback")
	}
	if exists(a.siteBindingFile("web")) {
		t.Fatalf("nginx-site.json binding must be removed on first-deploy rollback")
	}

	// 2. 首次部署在发布前失败（Nginx 实例未运行）：不得误报 ROLLBACK_FAILED。
	f.units[in.Unit] = &fakeUnit{active: "inactive", sub: "dead"}
	makeRelease("v2", "8082")
	res, _ = a.switchStatic(s1, "v2", "")
	if res != "ROLLED_BACK" {
		t.Fatalf("pre-publish failure with prev=='' must return ROLLED_BACK, got %s", res)
	}

	// 3. staticRollbackSpec 在缺少 nginx-runtime.json 且 probe.json 损坏时，必须清零 Health 而不是保留新版本探针。
	makeRelease("v-corrupt", "8083")
	_ = os.WriteFile(filepath.Join(a.verMetaDir("web", "v-corrupt"), "probe.json"), []byte("{bad"), 0o600)
	prevSpec := a.staticRollbackSpec(s1, "v-corrupt")
	if prevSpec.Health.HTTP != "" || prevSpec.Health.TCP != "" {
		t.Fatalf("staticRollbackSpec leaked new Health when runtime missing & probe corrupt: %+v", prevSpec.Health)
	}
	if prevSpec.SitePort != "8083" {
		t.Fatalf("staticRollbackSpec should fallback SitePort from nginx.conf, got %q", prevSpec.SitePort)
	}

	// 4. 原站点处于 site-disabled 停用状态时，新版本部署失败回滚必须保持 site-disabled 且不探测旧版本。
	f.units[in.Unit] = &fakeUnit{active: "active", sub: "running", pid: 4242, enabled: true}
	if err := os.MkdirAll(a.appMetaDir("web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.appMetaDir("web"), "site-disabled"), []byte("disabled\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	makeRelease("v-prev", "8084")
	makeRelease("v-next", "8085")
	sNext := &proto.AppSpec{
		Name: "web", Type: proto.TypeStatic, NginxInstance: in.Name, SitePort: "8085",
		Health: proto.Health{TCP: "127.0.0.1:8085", TimeoutSec: 1},
	}
	res, msg = a.switchStatic(sNext, "v-next", "v-prev")
	if res != "ROLLED_BACK" {
		t.Fatalf("disabled-site rollback must preserve disabled state and skip old probe, got %s (%s)", res, msg)
	}
	if !exists(filepath.Join(a.appMetaDir("web"), "site-disabled")) {
		t.Fatalf("site-disabled marker must be restored on rollback")
	}
	if exists(a.nginxSitePath(sNext, in)) {
		t.Fatalf("disabled site must not leave live nginx site config after rollback")
	}
}

func TestSwitchNginxInstanceLegacyHealthAndStoppedOld(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, cmd: "deploy", req: &proto.Request{Root: f.root, FerryDir: filepath.Join(f.root, "ferry"), Project: "demo", Target: "prod"}, appRoots: map[string]string{}}
	instances := map[string]*proto.SoftwareInstance{}
	oldIn := setupHostingNginx(t, f, a, instances, "ngx-old", false) // 原实例未运行
	nextIn := setupHostingNginx(t, f, a, instances, "ngx-next", true)

	for _, id := range []string{"v1", "v2"} {
		_ = os.MkdirAll(a.releaseDir("web", id), 0o755)
		_ = os.MkdirAll(a.verMetaDir("web", id), 0o755)
	}
	_ = os.WriteFile(a.verFile("web", "v1", "nginx.conf"), []byte(ManagedMarker+"\nserver { listen 8091; server_name old.local; }\n"), 0o644)
	_ = os.WriteFile(a.verFile("web", "v2", "nginx.conf"), []byte(ManagedMarker+"\nserver { listen 8092; server_name new.local; }\n"), 0o644)
	_ = saveJSON0600(filepath.Join(a.verMetaDir("web", "v1"), "probe.json"), appHealth{Health: proto.Health{TCP: "127.0.0.1:8091", TimeoutSec: 1}, Release: "v1"})
	_ = os.MkdirAll(a.appMetaDir("web"), 0o755)
	oldSite := a.nginxSitePath(&proto.AppSpec{Name: "web", NginxInstance: oldIn.Name}, oldIn)
	bindBytes, _ := json.Marshal(nginxSiteBinding{Instance: oldIn.Name, File: oldSite})
	_ = os.WriteFile(a.siteBindingFile("web"), bindBytes, 0o644)

	s := &proto.AppSpec{
		Name: "web", Type: proto.TypeStatic, NginxInstance: nextIn.Name, SitePort: "8092",
		Health: proto.Health{TCP: "127.0.0.1:8092", TimeoutSec: 1},
	}
	res, msg := a.switchStatic(s, "v2", "v1")
	if res != "ROLLED_BACK" {
		t.Fatalf("stopped old nginx instance rollback should succeed as ROLLED_BACK, got %s (%s)", res, msg)
	}
	// 验证 nginx-runtime.json 中保存的是旧探针（而非新版本的 8092）和旧端口 8091。
	var rec proto.AppSpec
	rec.Name = "web"
	if !a.loadNginxRuntime(&rec, "v1") {
		t.Fatal("expected nginx-runtime.json to be created for v1")
	}
	if rec.SitePort != "8091" || rec.Health.TCP != "127.0.0.1:8091" {
		t.Fatalf("saved v1 nginx-runtime.json corrupted: port=%q health=%+v", rec.SitePort, rec.Health)
	}
}

func TestInstalledRuntimeSpecCrossTypeAndComposeAllServices(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "demo", Target: "prod"}, appRoots: map[string]string{}}

	// 1. 实装版本是普通 binary，本地新配置改为 docker：appStatus 不得调 docker inspect，且类型应回退为非容器。
	binID := "20261222-100001-aaaa"
	_ = os.MkdirAll(a.releaseDir("api", binID), 0o755)
	_ = os.MkdirAll(a.verMetaDir("api", binID), 0o755)
	_ = os.WriteFile(a.verFile("api", binID, "unit.service"), []byte(ManagedMarker+"\n[Service]\nExecStart=/opt/app/api\n"), 0o644)
	_ = os.WriteFile(a.unitPath("demo-api.service"), []byte(ManagedMarker+"\n[Service]\nExecStart=/opt/app/api\n"), 0o644)
	_ = saveJSON0600(filepath.Join(a.verMetaDir("api", binID), "probe.json"), appHealth{Unit: "demo-api.service", Release: binID})
	a.writeRunning("api", binID)
	f.units["demo-api.service"] = &fakeUnit{active: "active", sub: "running", pid: 1234, enabled: true}

	dockerSpec := &proto.AppSpec{
		Name: "api", Type: proto.TypeDocker, Unit: "demo-api.service",
		Docker: &proto.DockerSpec{Container: "new-ctr"},
	}
	st := a.appStatus(dockerSpec, nil)
	if proto.IsContainer(st.Type) || st.Container != "" || st.Problem != "" {
		t.Fatalf("binary release with new docker config must not run docker inspect: %+v", st)
	}

	// 2. 实装版本是 docker（记录了旧容器名 old-ctr），本地配置改为 binary 或新容器名 new-ctr：应识别出 old-ctr。
	dkID := "20261222-100002-bbbb"
	_ = os.MkdirAll(a.releaseDir("svc", dkID), 0o755)
	_ = os.MkdirAll(a.verMetaDir("svc", dkID), 0o755)
	dmBytes, _ := json.Marshal(&proto.ReleaseDockerMeta{ImageID: "sha256:1234", Container: "old-ctr"})
	_ = os.WriteFile(filepath.Join(a.verMetaDir("svc", dkID), proto.DockerImageMetaFile), dmBytes, 0o644)
	resolved, err := a.installedRuntimeSpec(&proto.AppSpec{
		Name: "svc", Type: proto.TypeDocker, Unit: "demo-svc.service",
		Docker: &proto.DockerSpec{Container: "new-ctr"},
	}, dkID, nil)
	if err != nil || resolved.Type != proto.TypeDocker || resolved.Docker == nil || resolved.Docker.Container != "old-ctr" {
		t.Fatalf("expected installed docker container old-ctr, got %+v err=%v", resolved, err)
	}

	// 3. Compose logs --service 按已安装版本的 AllServices 校验，而不是新本地配置的 AllServices。
	compID := "20261222-100003-cccc"
	_ = os.MkdirAll(a.releaseDir("stack", compID), 0o755)
	_ = os.MkdirAll(a.verMetaDir("stack", compID), 0o755)
	chkBytes, _ := json.Marshal(composeReleaseCheck{
		Project: "old-proj", Files: []string{"compose.yaml"}, AllServices: []string{"old-web"},
	})
	_ = os.WriteFile(a.verFile("stack", compID, composeCheckFile), chkBytes, 0o600)
	a.writeRunning("stack", compID)
	f.shellOut = map[string]string{
		"docker compose -p 'old-proj' logs --no-color --timestamps --tail 10 -- 'old-web' 2>&1": "2026-12-22T01:00:00Z ok\n",
	}
	newStackSpec := &proto.AppSpec{
		Name: "stack", Type: proto.TypeCompose, Unit: "demo-stack.service",
		Compose: &proto.ComposeSpec{Project: "new-proj", AllServices: []string{"new-web"}},
	}
	if _, err := a.composeServiceTail(newStackSpec, "old-web", proto.LogRun{Current: true}, 10, false); err != nil {
		t.Fatalf("installed compose service old-web should succeed: %v", err)
	}
	if _, err := a.composeServiceTail(newStackSpec, "new-web", proto.LogRun{Current: true}, 10, false); err == nil {
		t.Fatal("uninstalled compose service new-web should be rejected against installed AllServices")
	}
}

func TestRetryPendingUploadsRejectsCorruptLegacyAndAuditsAlways(t *testing.T) {
	f, a := backupAgent(t)
	item := proto.BackupItem{
		Name: "db",
		Kind: "paths",
		Keep: 1,
		Upload: &proto.BackupUpload{
			Endpoint: "http://127.0.0.1:1",
			Bucket:   "b",
		},
	}
	dir := backupItemDir(f.root, "db")
	_ = os.MkdirAll(dir, 0o700)
	file := "db-20261222-010000.tar.gz"
	p := filepath.Join(dir, file)
	// 写损坏 gzip 且无 entry.SHA256，加上缺有效 SHA256 的空 meta 文件
	_ = os.WriteFile(p, []byte("not-a-valid-gzip-stream"), 0o600)
	_ = os.WriteFile(p+".meta.json", []byte(`{}`), 0o600)
	if _, err := checkedBackupMeta(p); err == nil {
		t.Fatal("checkedBackupMeta must reject empty SHA-256 meta file")
	}
	_ = savePendingUploads(f.root, []pendingUpload{{
		Item:        "db",
		File:        file,
		Policy:      deliveryPolicy(item.Upload),
		FirstFailed: time.Now(),
	}})
	_, okCount, err := a.retryPendingUploads(f.root, []proto.BackupItem{item}, "db")
	if okCount != 0 || err == nil {
		t.Fatalf("corrupt legacy pending upload must fail and not upload: ok=%d err=%v", okCount, err)
	}
	remain, _ := loadPendingUploads(f.root)
	if len(remain) != 1 || !remain[0].Corrupt {
		t.Fatalf("corrupt pending upload must be marked Corrupt=true: %+v", remain)
	}

	// 审计覆盖无 RetryPolicy 的普通 retry-upload 与中文名映射。
	kind, obj, _, audited := proto.AuditOf("backup", &proto.Request{
		Backup: &proto.BackupSpec{Action: "retry-upload", Name: "db"},
	})
	if !audited || kind != "backup-retry-upload" || obj != "db" {
		t.Fatalf("ordinary retry-upload must be audited: audited=%v kind=%q obj=%q", audited, kind, obj)
	}
	if txt := proto.AuditKindText("backup-retry-upload"); txt != "补传异地备份" {
		t.Fatalf("unexpected AuditKindText: %q", txt)
	}

	// 关闭备份后若仍有残留活动定时器，backupStatus 与 backupProblemsAt 必须报告异常。
	cfg := backupConfig{On: false, Project: "demo", Target: "prod"}
	_ = saveJSON0600(backupConfigPath(f.root), cfg)
	strayTimer := backupUnitBase(f.root, "db") + ".timer"
	_ = os.WriteFile(filepath.Join(f.UnitDir(), strayTimer), []byte("[Timer]\n"), 0o644)
	f.units[strayTimer] = &fakeUnit{active: "active", sub: "waiting", enabled: true}
	st := a.backupStatus(f.root, cfg, backupState{}, nil)
	if !strings.Contains(st.TimerError, strayTimer) {
		t.Fatalf("backupStatus must report stray active timer when off, got TimerError=%q", st.TimerError)
	}
	probs := backupProblemsAt(f.root, "demo", "prod", f)
	if len(probs) == 0 || probs[0].Key != "backup-timer-stray" {
		t.Fatalf("backupProblemsAt must report stray active timer when off, got %+v", probs)
	}
}
