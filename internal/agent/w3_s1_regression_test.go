package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func parseAgentRun(t *testing.T, code int, raw string) run {
	t.Helper()
	out := run{code: code}
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var env struct {
			T string `json:"t"`
		}
		if json.Unmarshal([]byte(line), &env) != nil {
			continue
		}
		switch env.T {
		case "ev":
			var ev proto.Event
			if json.Unmarshal([]byte(line), &ev) == nil {
				out.events = append(out.events, ev)
			}
		case "result":
			_ = json.Unmarshal([]byte(line), &out.result)
		}
	}
	return out
}

// slotSwitchOnLockSys 模拟在等待部署锁期间，前序 deploy/rollback 将 ZD 活动槽位从 a 切到 b。
type slotSwitchOnLockSys struct {
	*fakeSys
	onLock func()
	fired  bool
}

func (s *slotSwitchOnLockSys) Lock(p string, wait time.Duration) (func(), error) {
	if !s.fired && s.onLock != nil {
		s.fired = true
		s.onLock()
	}
	return s.fakeSys.Lock(p, wait)
}

// B086：排队等待部署锁的 control 与 secretset 必须在拿锁后刷新 ZD 活动槽位，绝不能操作过期旧槽位。
func TestB086ZDApplySlotAfterLockForControlAndSecretset(t *testing.T) {
	f := newFake(t)
	s := zdApp(f, "Api")
	sec := proto.AppSecretValues{"DB_PASS": "secret_v1_1234"}
	s.Secrets = &sec
	for i := range s.ZD.Slots {
		slotDir := filepath.ToSlash(filepath.Join(f.root, "apps", "Api", "slots", s.ZD.Slots[i].Name))
		s.ZD.Slots[i].UnitText += "\n" + proto.AppSecretsDirective(slotDir) + "\n"
	}
	// 先部署 v1 到槽位 a
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{"Api": []byte("v1")})); r.code != 0 {
		t.Fatalf("deploy v1 failed:\n%s", r.dump())
	}
	slotA := s.ZD.Slots[0].Unit
	slotB := s.ZD.Slots[1].Unit
	if f.unit(slotA).active != "active" || f.unit(slotB).active == "active" {
		t.Fatalf("expected slot a active: a=%+v b=%+v", f.unit(slotA), f.unit(slotB))
	}

	// 准备在 control/secretset 等待部署锁时，前序请求完成 v2 部署将活动槽位切到 b。
	switchToB := func() {
		r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id2, map[string][]byte{"Api": []byte("v2")}))
		if r.code != 0 {
			t.Fatalf("concurrent deploy v2 failed:\n%s", r.dump())
		}
	}

	// 1. control stop：排队拿到锁时槽位已变为 b，必须停止槽位 b 而非过期槽位 a。
	f.calls = nil
	sysStop := &slotSwitchOnLockSys{fakeSys: f, onLock: switchToB}
	var out bytes.Buffer
	a := &Agent{Sys: sysStop, Out: &out}
	req := &proto.Request{Proto: proto.Version, Root: f.root, Project: "demo", Target: "prod", Actor: "t", Action: "stop", LockWaitSec: 300, Apps: []proto.AppSpec{s}}
	if rc := a.Run("control", req); rc != proto.CodeOK {
		t.Fatalf("control stop failed: rc=%d out=%s", rc, out.String())
	}
	if f.unit(slotB).active != "inactive" {
		t.Fatalf("expected slot b stopped, got %+v (calls=%v)", f.unit(slotB), f.calls)
	}
	if !strings.Contains(calls(f), "stop "+slotB) {
		t.Fatalf("control stop targeted wrong unit: %v", f.calls)
	}

	// 2. control start：必须启动活动槽位 b（不拉起已停用的槽位 a）。
	f.calls = nil
	out.Reset()
	a2 := &Agent{Sys: f, Out: &out}
	reqStart := &proto.Request{Proto: proto.Version, Root: f.root, Project: "demo", Target: "prod", Actor: "t", Action: "start", LockWaitSec: 300, Apps: []proto.AppSpec{s}}
	if rc := a2.Run("control", reqStart); rc != proto.CodeOK {
		t.Fatalf("control start failed: rc=%d out=%s", rc, out.String())
	}
	if f.unit(slotB).active != "active" || f.unit(slotA).active == "active" {
		t.Fatalf("expected only slot b active: a=%+v b=%+v", f.unit(slotA), f.unit(slotB))
	}

	// 3. secretset：等锁期间槽位从 b 切回 a（v3），拿到锁后必须校验并更新新槽位 a 而非过期槽位 b。
	f.calls = nil
	newSec := proto.AppSecretValues{"DB_PASS": "secret_v3_rotated"}
	sSecret := s
	sSecret.Secrets = &newSec
	sysSec := &slotSwitchOnLockSys{
		fakeSys: f,
		onLock: func() {
			r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id3, map[string][]byte{"Api": []byte("v3")}))
			if r.code != 0 {
				t.Fatalf("concurrent deploy v3 failed:\n%s", r.dump())
			}
		},
	}
	out.Reset()
	a3 := &Agent{Sys: sysSec, Out: &out}
	reqSec := &proto.Request{Proto: proto.Version, Root: f.root, Project: "demo", Target: "prod", Actor: "t", LockWaitSec: 300, RestartSecrets: true, Apps: []proto.AppSpec{sSecret}}
	if rc := a3.Run("secretset", reqSec); rc != proto.CodeOK {
		t.Fatalf("secretset failed after slot switch during lock wait: rc=%d out=%s", rc, out.String())
	}
	if !strings.Contains(calls(f), "restart "+slotA) || strings.Contains(calls(f), "restart "+slotB) {
		t.Fatalf("secretset should restart newly active slot a (%s), got calls=%v", slotA, f.calls)
	}
}

// B087：activate 在 writeRunning 失败时必须原子撤销目录交换，deactivate 同理；writeRunning 失败不破坏旧 running 指针。
func TestB087ActivateWriteRunningFailureRevertsSwap(t *testing.T) {
	f := newFake(t)
	s := javaApp("System")
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{"System": []byte("v1")})); r.code != 0 {
		t.Fatalf("deploy v1 failed:\n%s", r.dump())
	}
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "demo", Target: "prod"}, appRoots: map[string]string{}}

	// 放置待切换的 v2
	v2Dir := filepath.Join(a.versionsDir("System"), id2)
	if err := os.MkdirAll(v2Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v2Dir, "System.jar"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 将 .ferry/apps/System/running 替换为非空目录，确定性触发 writeFileAtomic 失败（模拟 ENOSPC/只读分区）。
	runMeta := filepath.Join(a.appMetaDir("System"), "running")
	if err := os.Remove(runMeta); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runMeta, "block"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := a.activate(&s, id2); err == nil {
		t.Fatal("expected activate to fail when writeRunning fails")
	}
	// 目录交换必须已撤销：running/ 仍是 v1，versions/<id2> 仍是 v2，且没有残留 versions/<id1>
	if got, err := os.ReadFile(filepath.Join(a.runningDir("System"), "System.jar")); err != nil || string(got) != "v1" {
		t.Fatalf("running/ was not reverted to v1: got=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(v2Dir, "System.jar")); err != nil || string(got) != "v2" {
		t.Fatalf("versions/%s was not restored: got=%q err=%v", id2, got, err)
	}
	if exists(filepath.Join(a.versionsDir("System"), id1)) {
		t.Fatalf("versions/%s must not remain after reverted activate", id1)
	}

	// 直接验证 writeRunning 失败前不会提前删除旧位置（0.12.17）的 oldAppMetaDir/running。
	oldMetaRun := filepath.Join(a.oldAppMetaDir("System"), "running")
	if err := os.MkdirAll(filepath.Dir(oldMetaRun), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldMetaRun, []byte(id1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.writeRunning("System", id2); err == nil {
		t.Fatal("expected writeRunning to fail when running target is a directory")
	}
	if !exists(oldMetaRun) {
		t.Fatal("writeRunning must not delete oldAppMetaDir/running before writeFileAtomic succeeds")
	}

	// deactivate 在 writeRunning(app, "") 失败时（非空目录导致 os.Remove 失败）也必须将 running/ 还原。
	if err := a.deactivate("System"); err == nil {
		t.Fatal("expected deactivate to fail when removing running pointer fails")
	}
	if got, err := os.ReadFile(filepath.Join(a.runningDir("System"), "System.jar")); err != nil || string(got) != "v1" {
		t.Fatalf("deactivate did not revert running/ on writeRunning failure: got=%q err=%v", got, err)
	}
}

// B088：scanLinesLossy 必须流式排空超过 1 MiB 的单行而不中断读取，杜绝管道写满死锁。
func TestB088ScanLinesLossyExceeds1MiB(t *testing.T) {
	huge := strings.Repeat("A", (2<<20)+12345) // > 2 MiB single line
	input := huge + "\nafter-huge\r\nlast-without-nl"
	var lines []string
	scanLinesLossy(strings.NewReader(input), 1<<20, func(l string) {
		lines = append(lines, l)
	})
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(lines))
	}
	if len(lines[0]) != 1<<20 {
		t.Fatalf("expected huge line truncated to 1 MiB, got %d", len(lines[0]))
	}
	if lines[1] != "after-huge" || lines[2] != "last-without-nl" {
		t.Fatalf("unexpected subsequent lines: %q %q", lines[1], lines[2])
	}
}

// B089：validateApp 必须校验 AppSpec.Job（拒绝路径穿越、非受管单元、缺标记/OnCalendar/Unit 不匹配及与 static/ZD 组合），
// 且 jobFor 始终使用 jobTimer(s.Unit)。
func TestB089ValidateAppJob(t *testing.T) {
	good := jobApp("daily")
	if err := validateApp(&good); err != nil {
		t.Fatalf("valid job rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*proto.AppSpec)
	}{
		{"path-traversal", func(s *proto.AppSpec) { s.Job.Timer = "../../../etc/cron.d/evil" }},
		{"foreign-service", func(s *proto.AppSpec) { s.Job.Timer = "sshd.service" }},
		{"leading-dash", func(s *proto.AppSpec) { s.Job.Timer = "-demo-report-schedule.timer" }},
		{"wrong-timer-name", func(s *proto.AppSpec) { s.Job.Timer = "other-schedule.timer" }},
		{"missing-marker", func(s *proto.AppSpec) { s.Job.TimerText = "[Timer]\nOnCalendar=daily\nUnit=demo-report.service\n" }},
		{"missing-oncalendar", func(s *proto.AppSpec) { s.Job.TimerText = ManagedMarker + "\n[Timer]\nUnit=demo-report.service\n" }},
		{"wrong-target-unit", func(s *proto.AppSpec) {
			s.Job.TimerText = ManagedMarker + "\n[Timer]\nOnCalendar=daily\nUnit=sshd.service\n"
		}},
		{"static-with-job", func(s *proto.AppSpec) {
			s.Type = proto.TypeStatic
			s.Unit = ""
			s.UnitText = ""
		}},
		{"zd-with-job", func(s *proto.AppSpec) {
			s.ZD = &proto.ZeroDowntime{
				Slots: [2]proto.Slot{
					{Name: "a", Unit: "demo-report.service", UnitText: ManagedMarker + "\n[Service]\n", Port: 8081},
					{Name: "b", Unit: "demo-report-b.service", UnitText: ManagedMarker + "\n[Service]\n", Port: 8082},
				},
			}
		}},
		{"control-char-schedule", func(s *proto.AppSpec) { s.Job.Schedule = []string{"daily\nExecStart=/bin/sh"} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := jobApp("daily")
			tc.mutate(&spec)
			if err := validateApp(&spec); err == nil {
				t.Fatalf("case %s should be rejected by validateApp", tc.name)
			}
		})
	}

	// jobFor 始终强制 Timer == jobTimer(s.Unit)
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}, appRoots: map[string]string{}}
	metaDir := a.verMetaDir("Report", id1)
	_ = os.MkdirAll(metaDir, 0o755)
	_ = os.WriteFile(filepath.Join(metaDir, jobTimerFile), []byte(good.Job.TimerText), 0o644)
	tampered := good
	tampered.Job = &proto.JobSpec{Timer: "../../../etc/cron.d/pwn"}
	got := a.jobFor(&tampered, id1)
	if got == nil || got.Timer != jobTimer(good.Unit) {
		t.Fatalf("jobFor must force canonical jobTimer, got %+v", got)
	}
}

// B090：fixAccess/fixRootDir/checkRootDir/checkTree 绝不跟随符号链接，且 modeBits 正确屏蔽 setuid/setgid/sticky 与 0777 放大。
func TestB090FixPermsRejectsSymlinksAndMasksModeBits(t *testing.T) {
	// 1. modeBits：普通文件剥离 setuid/setgid/sticky；目录剥离 setuid/setgid。
	if got := modeBits(os.ModeSetuid | os.ModeSetgid | os.ModeSticky | 0o755); got != 0o755 {
		t.Fatalf("regular file modeBits should strip special bits, got %v", got)
	}
	if got := modeBits(os.ModeDir | os.ModeSetuid | os.ModeSetgid | os.ModeSticky | 0o755); got != (os.ModeSticky | 0o755) {
		t.Fatalf("dir modeBits should strip setuid/setgid, got %v", got)
	}

	// 2. fixAccess 拒绝 os.ModeSymlink 目标与真实磁盘符号链接。
	f := newFake(t)
	a := &Agent{Sys: f, req: &proto.Request{Root: f.root, FixPerms: FixApply, AllowPublicPerms: true}}
	f.owners = map[string]Ownership{
		"/data/app/link.xml": {UID: 0, GID: 0, User: "root", Group: "root", Perm: os.ModeSymlink | 0o777},
	}
	if desc, ok := a.fixAccess("svc", "/data/app/link.xml", 'r', false, true); ok || desc != "" || len(f.calls) != 0 {
		t.Fatalf("fixAccess must reject symlink ownership: desc=%q ok=%v calls=%v", desc, ok, f.calls)
	}
	// fixRootDir 同样拒绝符号链接
	f.owners["/data/shop"] = Ownership{UID: 1000, GID: 1000, User: "svc", Group: "svc", Perm: os.ModeSymlink | 0o777}
	if desc, ok := a.fixRootDir("/data/shop", "/data/shop", true); ok || desc != "" || len(f.calls) != 0 {
		t.Fatalf("fixRootDir must reject symlink root: desc=%q ok=%v calls=%v", desc, ok, f.calls)
	}

	// 3. checkTree 修正 0577|setuid 文件时不得变成 0777 或保留 setuid/setgid/sticky。
	f2, s2, _, _, _ := permFixture(t)
	base, _ := os.Getwd()
	root := filepath.ToSlash(strings.TrimPrefix(base, filepath.VolumeName(base)))
	logs := root + "/app/logs/special"
	_ = os.MkdirAll(filepath.FromSlash(logs), 0o755)
	targetFile := logs + "/weird.log"
	_ = os.WriteFile(filepath.FromSlash(targetFile), []byte("x"), 0o644)
	s2.UnitText = strings.Replace(s2.UnitText, " -Djava.io.tmpdir=", " -DJM.LOG.PATH="+logs+" -Djava.io.tmpdir=", 1)
	f2.owners = map[string]Ownership{
		targetFile: {UID: 1000, GID: 1000, User: "svc", Group: "svc", Perm: os.ModeSetuid | os.ModeSetgid | 0o577},
	}
	f2.denied = map[string]bool{targetFile + "|w": true}
	p := runAccess(f2, &s2, FixApply)
	if len(p.Problems) != 0 || len(p.Fixed) != 1 {
		t.Fatalf("checkTree failed: problems=%v fixed=%v", p.Problems, p.Fixed)
	}
	joinedCalls := strings.Join(f2.calls, "\n")
	if !strings.Contains(joinedCalls, "chmod 755 "+targetFile) || strings.Contains(joinedCalls, "chmod 777 ") {
		t.Fatalf("checkTree must mask go-w and special bits (0577->0755, not 0777), calls:\n%s", joinedCalls)
	}

	// 4. 在支持符号链接的环境下，验证 checkRootDir 遇到符号链接 root 立即中止而不调用 fixRootDir。
	tmp := t.TempDir()
	realTarget := filepath.Join(tmp, "real")
	linkRoot := filepath.Join(tmp, "link-root")
	_ = os.MkdirAll(realTarget, 0o777)
	if err := os.Symlink(realTarget, linkRoot); err == nil {
		f3 := newFake(t)
		f3.owners = map[string]Ownership{
			linkRoot: {UID: 1000, GID: 1000, User: "svc", Group: "svc", Perm: os.ModeDir | 0o777},
		}
		a3 := &Agent{Sys: f3, req: &proto.Request{Root: linkRoot, FixPerms: FixApply}}
		pf := &proto.Preflight{}
		a3.checkRootDir(linkRoot, pf)
		if len(pf.Fixed) != 0 || len(f3.calls) != 0 {
			t.Fatalf("checkRootDir must break on symlink root without calling fixRootDir: fixed=%v calls=%v", pf.Fixed, f3.calls)
		}
		if !strings.Contains(strings.Join(pf.Problems, "\n"), "是符号链接") {
			t.Fatalf("expected symlink problem, got %v", pf.Problems)
		}
		// fixAccess 对真实磁盘叶子符号链接同样拒绝
		victim := filepath.Join(tmp, "victim.txt")
		_ = os.WriteFile(victim, []byte("secret"), 0o600)
		leafLink := filepath.Join(tmp, "logback.xml")
		_ = os.Symlink(victim, leafLink)
		f3.owners[filepath.ToSlash(leafLink)] = Ownership{UID: 0, GID: 0, User: "root", Group: "root", Perm: 0o640}
		if _, ok := a3.fixAccess("svc", filepath.ToSlash(leafLink), 'r', false, true); ok {
			t.Fatal("fixAccess must reject real leaf symlink on disk")
		}
	}
}

// B091：dirapp.go 的 Python/Node/npm 版本与 venv 探测绝不以 root 身份直接执行用户家目录中的二进制。
func TestB091DirAppProbesDropPrivileges(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}

	// 1. preflight checkDirRuntimes（Python venv 探测）
	pySpec := proto.AppSpec{
		Name: "pyapp", Type: proto.TypePython, User: "svc",
		Unit:     "demo-py.service",
		UnitText: ManagedMarker + "\n[Service]\nExecStart=/home/svc/.pyenv/versions/3.12/bin/python3 app.py\n",
		Deps:     &proto.Deps{Kind: proto.TypePython, Python: "/home/svc/.pyenv/versions/3.12/bin/python3"},
	}
	a.req.Apps = []proto.AppSpec{pySpec}
	pf := &proto.Preflight{}
	a.checkDirRuntimes(pf)
	foundVenvProbe := false
	for _, c := range f.calls {
		if strings.Contains(c, "import venv, ensurepip") {
			foundVenvProbe = true
			if !strings.Contains(c, "runuser -u 'svc' -- env -i ") {
				t.Fatalf("python venv probe must drop privileges to s.User, got: %s", c)
			}
		}
	}
	if !foundVenvProbe {
		t.Fatalf("expected venv probe call, got %v", f.calls)
	}

	// 2. installDeps（Node 版本探测）
	f.calls = nil
	nodeRelease := t.TempDir()
	_ = os.WriteFile(filepath.Join(nodeRelease, "package.json"), []byte(`{"dependencies":{"express":"^4.0.0"}}`), 0o644)
	_ = os.MkdirAll(filepath.Join(nodeRelease, "node_modules"), 0o755)
	_ = os.RemoveAll(filepath.Join(nodeRelease, "node_modules"))
	nodeSpec := proto.AppSpec{
		Name: "webapi", Type: proto.TypeNode, User: "svc",
		Deps: &proto.Deps{Kind: proto.TypeNode, Node: "/home/svc/.nvm/versions/node/v20/bin/node"},
	}
	// installDeps 在 fakeSys 上会在最后的 os.Rename(node_modules) 或 symlink 处停止，但版本探测一定会先执行。
	_ = a.installDeps(&nodeSpec, nodeRelease, 1000)
	foundNodeProbe := false
	for _, c := range f.calls {
		if strings.Contains(c, "/home/svc/.nvm/versions/node/v20/bin/node") && strings.Contains(c, "-v") {
			foundNodeProbe = true
			if !strings.Contains(c, "runuser -u 'svc' -- env -i ") {
				t.Fatalf("node/npm probe must drop privileges to s.User, got: %s", c)
			}
		}
	}
	if !foundNodeProbe {
		t.Fatalf("expected node version probe call, got %v", f.calls)
	}

	// 3. 运行用户不存在时降权为 nobody，绝不裸以 root 执行。
	f.calls = nil
	missingUserSpec := pySpec
	missingUserSpec.User = "notexist"
	a.req.Apps = []proto.AppSpec{missingUserSpec}
	a.checkDirRuntimes(&proto.Preflight{})
	for _, c := range f.calls {
		if strings.Contains(c, "import venv, ensurepip") && !strings.Contains(c, "runuser -u nobody -- env -i ") {
			t.Fatalf("missing-user python probe must drop privileges to nobody, got: %s", c)
		}
	}
}

// B092 & B094：syncSiteFiles 首次部署到空目录时必须放入包内默认 keep 文件/目录，二次部署保留已有文件，且在 os.OpenRoot 内安全同步。
func TestB092AndB094SyncSiteFilesSafeAndFirstDeployKeep(t *testing.T) {
	src1 := t.TempDir()
	dst := filepath.Join(t.TempDir(), "site")
	write := func(base, rel, body string) {
		p := filepath.Join(base, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(base, rel string) string {
		b, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(rel)))
		if err != nil {
			return "<missing>"
		}
		return string(b)
	}
	keep := []proto.KeepItem{
		{Path: "config.json"},
		{Path: "uploads"},
		{Path: "conf/*.json"},
	}

	// 首次部署到空目录：keep 路径尚不存在，必须复制包内默认文件/目录。
	write(src1, "index.html", "<h1>v1</h1>")
	write(src1, "assets/app.js", "v1")
	write(src1, "config.json", `{"env":"default"}`)
	write(src1, "uploads/readme.txt", "pkg-upload")
	write(src1, "conf/a.json", `{"a":1}`)
	write(src1, ".well-known/acme-challenge/pkg", "should-skip")

	n, err := syncSiteFiles(src1, dst, keep)
	if err != nil {
		t.Fatalf("first syncSiteFiles failed: %v", err)
	}
	if n == 0 {
		t.Fatal("expected files placed on first deploy")
	}
	if read(dst, "config.json") != `{"env":"default"}` || read(dst, "uploads/readme.txt") != "pkg-upload" || read(dst, "conf/a.json") != `{"a":1}` {
		t.Fatalf("first deploy missing default keep files: cfg=%q up=%q a=%q",
			read(dst, "config.json"), read(dst, "uploads/readme.txt"), read(dst, "conf/a.json"))
	}
	if read(dst, ".well-known/acme-challenge/pkg") != "<missing>" {
		t.Fatal(".well-known must always be untouched")
	}

	// 模拟线上已修改 keep 文件并新增用户上传文件与证书验证文件。
	write(dst, "config.json", `{"env":"prod"}`)
	write(dst, "uploads/user.png", "user-data")
	write(dst, ".well-known/acme-challenge/live", "live-token")

	// 第二次部署：已有 keep 必须保留；新增的 keep 项（conf/b.json）目标不存在必须补齐；过期文件 assets/app.js 必须清理。
	src2 := t.TempDir()
	write(src2, "index.html", "<h1>v2</h1>")
	write(src2, "config.json", `{"env":"default-v2"}`)
	write(src2, "uploads/readme.txt", "pkg-upload-v2")
	write(src2, "conf/a.json", `{"a":2}`)
	write(src2, "conf/b.json", `{"b":2}`)

	if _, err := syncSiteFiles(src2, dst, keep); err != nil {
		t.Fatalf("second syncSiteFiles failed: %v", err)
	}
	if read(dst, "index.html") != "<h1>v2</h1>" || read(dst, "assets/app.js") != "<missing>" {
		t.Fatalf("normal files not synced: index=%q old=%q", read(dst, "index.html"), read(dst, "assets/app.js"))
	}
	if read(dst, "config.json") != `{"env":"prod"}` || read(dst, "uploads/user.png") != "user-data" ||
		read(dst, "uploads/readme.txt") != "pkg-upload" || read(dst, "conf/a.json") != `{"a":1}` {
		t.Fatalf("existing keep files were overwritten: cfg=%q user=%q up=%q a=%q",
			read(dst, "config.json"), read(dst, "uploads/user.png"), read(dst, "uploads/readme.txt"), read(dst, "conf/a.json"))
	}
	if read(dst, "conf/b.json") != `{"b":2}` {
		t.Fatalf("new missing keep glob file should be copied from package, got %q", read(dst, "conf/b.json"))
	}
	if read(dst, ".well-known/acme-challenge/live") != "live-token" {
		t.Fatal("existing .well-known file was deleted")
	}

	// B092：dst 为符号链接时必须直接拒绝
	realDst := t.TempDir()
	linkDst := filepath.Join(t.TempDir(), "dst-link")
	if err := os.Symlink(realDst, linkDst); err == nil {
		if _, err := syncSiteFiles(src2, linkDst, keep); err == nil {
			t.Fatal("syncSiteFiles must reject symlink dst")
		}
	}
}

// B093：密钥轮换后脱敏器必须同时脱敏新旧密钥值；回滚钩子仅注入目标 release 自身密钥，绝不跨版本回退读取 running/。
func TestB093SecretRedactionAcrossRotationAndReleaseScopedHooks(t *testing.T) {
	f := newFake(t)
	s1 := javaApp("Api")
	sec1 := proto.AppSecretValues{"DB_PASS": "old_secret_1111"}
	s1.Secrets = &sec1
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s1}, id1, map[string][]byte{"Api": []byte("v1")})); r.code != 0 {
		t.Fatalf("deploy v1:\n%s", r.dump())
	}

	// 部署 v2 轮换同名键 DB_PASS -> new_secret_2222；v2 启动崩溃回滚到 v1，检查脱敏器同时覆盖新旧值。
	s2 := javaApp("Api")
	sec2 := proto.AppSecretValues{"DB_PASS": "new_secret_2222"}
	s2.Secrets = &sec2
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}, appRoots: map[string]string{}}
	// running/ 是 v1（old_secret_1111），请求 s2.Secrets 是 new_secret_2222
	red := a.appSecretRedactor(&s2, "")
	got := red.Redact("v1=old_secret_1111 v2=new_secret_2222")
	if strings.Contains(got, "old_secret_1111") || strings.Contains(got, "new_secret_2222") {
		t.Fatalf("redactor lost rotated secret value: %q", got)
	}

	// 场景 2：v1 无密钥，v2 有密钥；回滚到 v1 时 beforeRollback 钩子绝不能收到 v2 的密钥。
	f2 := newFake(t)
	noSec := javaApp("Web")
	if r := exec1(t, f2, "deploy", f2.stage(t, []proto.AppSpec{noSec}, id1, map[string][]byte{"Web": []byte("v1")})); r.code != 0 {
		t.Fatalf("deploy v1 (no secrets):\n%s", r.dump())
	}
	withSec := javaApp("Web")
	v2Sec := proto.AppSecretValues{"API_TOKEN": "v2_only_token_9999"}
	withSec.Secrets = &v2Sec
	if r := exec1(t, f2, "deploy", f2.stage(t, []proto.AppSpec{withSec}, id2, map[string][]byte{"Web": []byte("v2")})); r.code != 0 {
		t.Fatalf("deploy v2 (with secrets):\n%s", r.dump())
	}
	withSec.Hooks = &proto.Hooks{
		BeforeRollback: []proto.Hook{{Run: "check-rollback.sh", User: "svc", SecretsAll: true}},
	}
	f2.hooks = nil
	if r := exec1(t, f2, "rollback", &proto.Request{Apps: []proto.AppSpec{withSec}, To: id1}); r.code != 0 {
		t.Fatalf("rollback to v1:\n%s", r.dump())
	}
	if len(f2.hooks) != 1 {
		t.Fatalf("expected 1 beforeRollback hook, got %d", len(f2.hooks))
	}
	for _, kv := range f2.hooks[0].Env {
		if strings.HasPrefix(kv, "API_TOKEN=") {
			t.Fatalf("v1 had no secrets, but beforeRollback received v2 secret: %s", kv)
		}
	}
}

// B095：共享 Nginx 静态站点产物包含 www/ 子目录时，siteDir 必须返回 running/（而非 running/www/），
// 保证 keep 保留与增量部署正常，且 appinfo 展示正确的部署布局目录。
func TestB095SharedNginxSiteWithWWWSubdir(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, cmd: "deploy", req: &proto.Request{Root: f.root, FerryDir: filepath.Join(f.root, "ferry"), Project: "demo", Target: "prod"}, appRoots: map[string]string{}}
	instances := map[string]*proto.SoftwareInstance{}
	in := setupHostingNginx(t, f, a, instances, "edge", true)

	web := proto.AppSpec{
		Name:          "web",
		Type:          proto.TypeStatic,
		NginxInstance: in.Name,
		SitePort:      "8080",
		NginxConf:     ManagedMarker + "\nserver { listen 8080; root /tmp; }\n",
		KeepReleases:  5,
		Keep:          []proto.KeepItem{{Path: "config.json"}},
	}
	runWithLookup := func(cmd string, req *proto.Request) run {
		t.Helper()
		req.Proto, req.Root, req.Project, req.Target, req.Actor, req.FerryDir = proto.Version, f.root, "demo", "prod", "t", filepath.Join(f.root, "ferry")
		var out bytes.Buffer
		ag := &Agent{Sys: f, Out: &out, instanceLookup: a.instanceLookup}
		code := ag.Run(cmd, req)
		return parseAgentRun(t, code, out.String())
	}

	v1 := map[string]string{"index.html": "v1", "config.json": "pkg1", "www/docs.html": "doc1"}
	req1, _ := f.stageSite(t, web, id1, v1, nil)
	if r := runWithLookup("deploy", req1); r.code != 0 {
		t.Fatalf("deploy v1 failed:\n%s", r.dump())
	}
	// 共享 Nginx 实例不应写入非空 unit.service，siteDir 必须是 running/ 而非 running/www/
	if a.isStandaloneStaticRelease("web", id1) {
		t.Fatal("shared nginx release must not be detected as standalone")
	}
	if got := a.siteDir("web", id1); got != a.runningDir("web") {
		t.Fatalf("siteDir misdetected www/ subdir: got=%s want=%s", got, a.runningDir("web"))
	}

	// 服务器修改根目录下的 config.json，然后增量部署 v2
	if err := os.WriteFile(filepath.Join(a.runningDir("web"), "config.json"), []byte("server-kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	v2 := map[string]string{"index.html": "v2", "config.json": "pkg2", "www/docs.html": "doc1"}
	req2, _ := f.stageSite(t, web, id2, v2, []string{"index.html", "config.json"})
	if r := runWithLookup("deploy", req2); r.code != 0 {
		t.Fatalf("delta deploy v2 failed:\n%s", r.dump())
	}
	if got, _ := os.ReadFile(filepath.Join(a.runningDir("web"), "config.json")); string(got) != "server-kept" {
		t.Fatalf("keep lost due to siteDir misdetection: got=%q", got)
	}

	// appinfo 展示的部署布局路径应为 running 而非 running/www
	infoRes := runWithLookup("appinfo", &proto.Request{Apps: []proto.AppSpec{web}})
	if infoRes.code != 0 {
		t.Fatalf("appinfo failed:\n%s", infoRes.dump())
	}
	var info proto.AppInfo
	if err := json.Unmarshal(infoRes.result.Data, &info); err != nil {
		t.Fatal(err)
	}
	wantDir := filepath.ToSlash(a.runningDir("web"))
	foundLayout := false
	for _, sec := range info.Sections {
		for _, fld := range sec.Fields {
			if fld.Label == "站点文件目录（部署布局）" {
				foundLayout = true
				if filepath.ToSlash(fld.Value) != wantDir {
					t.Fatalf("appinfo static layout path wrong: got=%q want=%q", fld.Value, wantDir)
				}
			}
		}
	}
	if !foundLayout {
		t.Fatalf("expected layout field in appinfo: %+v", info.Sections)
	}
}

// B096：回滚路径复用 switchStatic / switchNginxInstance / zdSwitch / reconcileZD 失败时，绝不能将健康历史版本标记为 failed。
func TestB096FailedRollbackDoesNotMarkHealthyReleaseFailed(t *testing.T) {
	// 1. 静态站点 switchStatic 回滚失败
	t.Run("static-rollback", func(t *testing.T) {
		f := newFake(t)
		web := proto.AppSpec{Name: "web", Type: proto.TypeStatic, Reload: "nginx -s reload", KeepReleases: 5}
		if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{web}, id1, map[string][]byte{"web": []byte("v1")})); r.code != 0 {
			t.Fatal(r.dump())
		}
		if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{web}, id2, map[string][]byte{"web": []byte("v2")})); r.code != 0 {
			t.Fatal(r.dump())
		}
		f.shellFail["nginx -s reload"] = true
		if r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{web}, To: id1}); r.code == 0 {
			t.Fatal("expected rollback to fail")
		}
		a := &Agent{Sys: f, req: &proto.Request{Root: f.root}}
		if a.isFailed("web", id1) {
			t.Fatal("healthy historical release id1 must NOT be marked failed on rollback failure")
		}
	})

	// 1b. 共享 Nginx 跨实例迁移 switchNginxInstance 回滚失败
	t.Run("nginx-instance-rollback", func(t *testing.T) {
		f := newFake(t)
		a := &Agent{Sys: f, Out: io.Discard, cmd: "rollback", req: &proto.Request{Root: f.root, FerryDir: filepath.Join(f.root, "ferry"), Project: "demo", Target: "prod"}, appRoots: map[string]string{}}
		instances := map[string]*proto.SoftwareInstance{}
		in1 := setupHostingNginx(t, f, a, instances, "ngx1", true)
		in2 := setupHostingNginx(t, f, a, instances, "ngx2", true)
		for _, id := range []string{id1, id2} {
			_ = os.MkdirAll(a.releaseDir("web", id), 0o755)
			_ = os.MkdirAll(a.verMetaDir("web", id), 0o755)
		}
		_ = os.WriteFile(a.verFile("web", id1, "nginx.conf"), []byte(ManagedMarker+"\nserver { listen 8081; }\n"), 0o644)
		_ = os.WriteFile(a.verFile("web", id2, "nginx.conf"), []byte(ManagedMarker+"\nserver { listen 8082; }\n"), 0o644)
		_ = os.MkdirAll(a.appMetaDir("web"), 0o755)
		curSite := a.nginxSitePath(&proto.AppSpec{Name: "web", NginxInstance: in2.Name}, in2)
		_ = os.WriteFile(curSite, []byte(ManagedMarker+"\nserver { listen 8082; }\n"), 0o644)
		bindBytes, _ := json.Marshal(nginxSiteBinding{Instance: in2.Name, File: curSite})
		_ = os.WriteFile(a.siteBindingFile("web"), bindBytes, 0o644)
		s := &proto.AppSpec{
			Name: "web", Type: proto.TypeStatic, NginxInstance: in1.Name, SitePort: "8081",
			Health: proto.Health{TCP: "127.0.0.1:missing-probe", TimeoutSec: 1},
		}
		if res, _ := a.switchStatic(s, id1, id2); res == "OK" {
			t.Fatal("expected cross-instance nginx rollback to fail probe")
		}
		if a.isFailed("web", id1) {
			t.Fatal("switchNginxInstance rollback failure must NOT mark healthy release id1 failed")
		}
	})

	// 2. ZD 应用 zdSwitch 回滚失败（空闲槽位端口被占用）
	t.Run("zd-rollback", func(t *testing.T) {
		f := newFake(t)
		s := zdApp(f, "Api")
		if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{"Api": []byte("v1")})); r.code != 0 {
			t.Fatal(r.dump())
		}
		if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id2, map[string][]byte{"Api": []byte("v2")})); r.code != 0 {
			t.Fatal(r.dump())
		}
		// 占住空闲槽位 a 的端口 18101，导致回滚到 id1 失败
		other := "other.service"
		f.unit(other).active = "active"
		f.appOf[other] = "18101"
		if r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{s}, To: id1}); r.code == 0 {
			t.Fatal("expected ZD rollback to fail when free slot port is occupied")
		}
		a := &Agent{Sys: f, req: &proto.Request{Root: f.root}}
		if a.isFailed("Api", id1) {
			t.Fatal("healthy ZD release id1 must NOT be marked failed when rollback fails")
		}
	})

	// 3. ZD reconcileZD 恢复中断的回滚（Rollback: true）不标记 failed；恢复中断的部署（Rollback: false）照常标记 failed。
	t.Run("zd-reconcile-rollback", func(t *testing.T) {
		f := newFake(t)
		s := zdApp(f, "Api")
		if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{"Api": []byte("v1")})); r.code != 0 {
			t.Fatal(r.dump())
		}
		if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id2, map[string][]byte{"Api": []byte("v2")})); r.code != 0 {
			t.Fatal(r.dump())
		}
		a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}
		// 当前活动槽位是 b（id2），模拟中断的回滚到槽位 a（id1）
		p := zdPending{
			ID: id1, Prev: id2, Slot: 0, Unit: s.ZD.Slots[0].Unit, Port: s.ZD.Slots[0].Port,
			OldUnit: s.ZD.Slots[1].Unit, OldPort: s.ZD.Slots[1].Port,
			Started: f.now, Finishing: false, OldActiveZD: true, Rollback: true,
		}
		if err := saveJSON0600(a.zdPendingFile("Api"), p); err != nil {
			t.Fatal(err)
		}
		if err := a.reconcileZD(&s); err != nil {
			t.Fatalf("reconcileZD failed: %v", err)
		}
		if a.isFailed("Api", id1) {
			t.Fatal("reconcileZD must NOT mark historical release id1 failed when recovering an interrupted rollback")
		}
	})
}

// B097：静态站点从独立 Ferry Nginx 迁至共享 Nginx 实例后，直接回滚到独立 Nginx 版本必须成功切换并清理共享绑定；
// 若回滚失败则还原共享 Nginx 且不污染健康历史版本。
func TestB097RollbackStaticFromSharedNginxToStandaloneNginx(t *testing.T) {
	f := newFake(t)
	instances := map[string]*proto.SoftwareInstance{}
	helper := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: filepath.Join(f.root, "ferry"), Project: "demo", Target: "prod"}, appRoots: map[string]string{}}
	in := setupHostingNginx(t, f, helper, instances, "edge", true)

	runAg := func(cmd string, req *proto.Request) run {
		t.Helper()
		req.Proto, req.Root, req.Project, req.Target, req.Actor, req.FerryDir = proto.Version, f.root, "demo", "prod", "t", filepath.Join(f.root, "ferry")
		var out bytes.Buffer
		ag := &Agent{Sys: f, Out: &out, instanceLookup: helper.instanceLookup}
		code := ag.Run(cmd, req)
		return parseAgentRun(t, code, out.String())
	}

	// v1：独立 Ferry Nginx（static.port）
	standalone := proto.AppSpec{
		Name:         "web",
		Type:         proto.TypeStatic,
		User:         "svc",
		Unit:         "demo-web.service",
		UnitText:     ManagedMarker + "\n# project=demo app=web target=prod\n[Service]\nUser=svc\nExecStart=/usr/local/lib/ferry/nginx/nginx -c nginx.conf\n",
		RuntimeNginx: "nginx",
		SitePort:     "8080",
		NginxConf:    "# 由 ferry 生成（project=demo app=web target=prod）\nevents {}\nhttp { server { listen 8080; root /opt/running/www; } }\n",
		Health:       proto.Health{TCP: "127.0.0.1:web", TimeoutSec: 5},
		KeepReleases: 5,
	}
	f.appOf[standalone.Unit] = "web"
	f.appOf[in.Unit] = "web"
	if r := runAg("deploy", f.stage(t, []proto.AppSpec{standalone}, id1, map[string][]byte{"web": []byte("<h1>standalone</h1>")})); r.code != 0 {
		t.Fatalf("deploy standalone v1 failed:\n%s", r.dump())
	}

	// v2：迁移到共享 Nginx 实例 edge（无 Unit）
	shared := proto.AppSpec{
		Name:          "web",
		Type:          proto.TypeStatic,
		NginxInstance: in.Name,
		SitePort:      "8080",
		NginxConf:     ManagedMarker + "\nserver { listen 8080; root /opt/running; }\n",
		Health:        proto.Health{TCP: "127.0.0.1:web", TimeoutSec: 5},
		KeepReleases:  5,
	}
	if r := runAg("deploy", f.stage(t, []proto.AppSpec{shared}, id2, map[string][]byte{"web": []byte("<h1>shared</h1>")})); r.code != 0 {
		t.Fatalf("deploy shared v2 failed:\n%s", r.dump())
	}
	siteConf := helper.nginxSitePath(&shared, in)
	if !exists(siteConf) || exists(filepath.Join(f.unitDir, standalone.Unit)) {
		t.Fatalf("expected shared site published and standalone unit retired")
	}

	// 测试 1：若独立 Nginx 启动崩溃，回滚失败但必须还原共享 Nginx 且不给 v1 打 failed 标记。
	f.unitBad[standalone.Unit] = true
	if r := runAg("rollback", &proto.Request{Apps: []proto.AppSpec{shared}, To: id1}); r.code == 0 {
		t.Fatal("expected rollback to fail when standalone unit crashes")
	}
	if f.current("web") != id2 || !exists(siteConf) || !exists(helper.siteBindingFile("web")) {
		t.Fatalf("failed standalone rollback must restore v2 and shared nginx site: cur=%s site=%v bind=%v",
			f.current("web"), exists(siteConf), exists(helper.siteBindingFile("web")))
	}
	if helper.isFailed("web", id1) {
		t.Fatal("healthy standalone release v1 must not be marked failed")
	}

	// 测试 2：恢复正常后，在当前共享 Nginx 配置下直接回滚到独立 Nginx 版本 v1 必须成功！
	delete(f.unitBad, standalone.Unit)
	if r := runAg("rollback", &proto.Request{Apps: []proto.AppSpec{shared}, To: id1}); r.code != 0 {
		t.Fatalf("rollback from shared nginx to standalone nginx failed:\n%s", r.dump())
	}
	if f.current("web") != id1 {
		t.Fatalf("expected current=%s, got %s", id1, f.current("web"))
	}
	if exists(siteConf) || exists(helper.siteBindingFile("web")) {
		t.Fatalf("shared nginx site and binding must be removed after rollback to standalone")
	}
	if f.unit(standalone.Unit).active != "active" || !f.unit(standalone.Unit).enabled {
		t.Fatalf("standalone unit not active/enabled after rollback: %+v", f.unit(standalone.Unit))
	}
}

// B098：checkZDProxy 对托管 Nginx HTTPS 入口必须核对站点配置文件存在性及上游槽位端口。
func TestB098CheckZDProxyVerifiesManagedHTTPSConfigAndPort(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: filepath.Join(f.root, "ferry"), Project: "demo", Target: "prod"}, appRoots: map[string]string{}}
	instances := map[string]*proto.SoftwareInstance{}
	in := setupHostingNginx(t, f, a, instances, "edge", true)

	s := zdApp(f, "Api")
	s.HTTPS = &proto.BackendHTTPS{
		Instance: in.Name,
		Port:     443,
		Upstream: "127.0.0.1:" + proto.ProxyPort,
		Config:   ManagedMarker + "\nserver { listen 443 ssl; location / { proxy_pass http://" + proto.BackendHTTPSUpstream + "; } }\n",
		TLS:      proto.TLSSpec{Domains: []string{"api.example.com"}},
	}
	_ = os.MkdirAll(a.appMetaDir("Api"), 0o755)
	stBytes, _ := json.Marshal(backendHTTPSState{Domains: []string{"api.example.com"}, Port: 443, Unit: in.Unit, Instance: in.Name})
	_ = os.WriteFile(a.backendHTTPSFile("Api"), stBytes, 0o644)

	siteConf := a.nginxSitePath(&s, in)
	// 1. 站点配置缺失：即使共享实例 active 也必须报错
	if err := a.checkZDProxy(&s, 18101); err == nil {
		t.Fatal("checkZDProxy must fail when managed HTTPS site config is missing")
	}

	// 2. 站点配置指向 18101：校验 18101 通过，校验 18102 必须报端口漂移
	conf18101 := strings.ReplaceAll(s.HTTPS.Config, proto.BackendHTTPSUpstream, "127.0.0.1:18101")
	if err := os.WriteFile(siteConf, []byte(conf18101), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.checkZDProxy(&s, 18101); err != nil {
		t.Fatalf("checkZDProxy should succeed for matching port 18101: %v", err)
	}
	if err := a.checkZDProxy(&s, 18102); err == nil || !strings.Contains(err.Error(), "18102") {
		t.Fatalf("checkZDProxy must detect drifted upstream slot port 18102, got: %v", err)
	}
}

// B099：switchZDProxy 在独立 HTTPS 初始化失败时，必须识别引擎生成的 "# 由 ferry 生成" HTTP ProxyConf 并降级到 zdProxy，
// 同时绝不对仅 HTTPS 占位注释错误降级。
func TestB099SwitchZDProxyHTTPFallbackWithChineseHeader(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "demo", Target: "prod"}, appRoots: map[string]string{}}
	s := zdApp(f, "Api")
	s.RuntimeNginx = "nginx"
	s.ZD.ProxyUnit = "demo-api-proxy.service"
	s.ZD.ProxyUnitText = ManagedMarker + "\n[Service]\nExecStart=/usr/bin/nginx\n"
	s.ZD.ProxyConf = "# 由 ferry 生成（project=demo app=Api target=prod）：不停机发布时转发到运行中的版本\n" +
		"daemon off;\nhttp { upstream app { server 127.0.0.1:" + proto.ProxyPort + "; } }\n"
	s.HTTPS = &proto.BackendHTTPS{
		Unit:     s.ZD.ProxyUnit,
		UnitText: s.ZD.ProxyUnitText,
		Prefix:   filepath.Join(a.appMetaDir("Api"), "https-nginx"),
		Binary:   "/usr/local/lib/ferry/nginx/nginx",
		Port:     443,
		Upstream: "127.0.0.1:" + proto.ProxyPort,
		Config:   ManagedMarker + "\nserver { proxy_pass http://" + proto.BackendHTTPSUpstream + "; }\n",
		Cert:     "/nonexistent/cert.pem", // 故意使 HTTPS 初始化失败
		Key:      "/nonexistent/key.pem",
		TLS:      proto.TLSSpec{Domains: []string{"api.example.com"}},
	}

	if err := a.switchZDProxy(&s, 18101); err != nil {
		t.Fatalf("switchZDProxy should fallback to HTTP zdProxy when ProxyConf has real Chinese header: %v", err)
	}
	gotConf, err := os.ReadFile(filepath.Join(a.appMetaDir("Api"), "proxy.conf"))
	if err != nil || !strings.Contains(string(gotConf), "127.0.0.1:18101") {
		t.Fatalf("expected fallback HTTP proxy.conf pointing to 18101, got %q err=%v", gotConf, err)
	}

	// 对比：仅 HTTPS 模式下的占位注释（无 zeroDowntime.listen）不得走 HTTP 降级
	sPlaceholder := s
	sPlaceholder.ZD = &proto.ZeroDowntime{
		Slots:         s.ZD.Slots,
		ProxyUnit:     s.ZD.ProxyUnit,
		ProxyUnitText: s.ZD.ProxyUnitText,
		ProxyConf:     "# HTTPS 由后端代理配置生成\n# " + proto.ProxyPort,
	}
	if err := a.switchZDProxy(&sPlaceholder, 18102); err == nil {
		t.Fatal("switchZDProxy must NOT fallback to HTTP when ProxyConf is HTTPS-only placeholder")
	}
}

type staleJobSys struct {
	*fakeSys
	unit       string
	showOutput func() string
}

func (s *staleJobSys) UnitProps(u string) UnitProps {
	if u == s.unit {
		return UnitProps{Load: "loaded", Active: "inactive", Sub: "dead", Enabled: "disabled"}
	}
	return s.fakeSys.UnitProps(u)
}

func (s *staleJobSys) Shell(cmd string, timeout time.Duration) (string, error) {
	if strings.Contains(cmd, "InvocationID") && s.showOutput != nil {
		return s.showOutput(), nil
	}
	return s.fakeSys.Shell(cmd, timeout)
}

// B100：runJob 5 秒内未启动绝不复用历史 Result=success；快任务出现新 InvocationID 时可正常确认成功；
// runjobCmd 必须调用 useInstalledJob，拒绝把已回滚为常驻服务的应用按定时任务运行。
func TestB100RunJobNoStaleReuseAndRunjobCmdChecksInstalledType(t *testing.T) {
	// 1. 历史运行成功，本次 5 秒内一直未启动（InvocationID 不变）→ 必须返回失败 not-started
	f := newFake(t)
	job := jobApp("daily")
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{job}, id1, map[string][]byte{"Report": []byte("v1")})); r.code != 0 {
		t.Fatal(r.dump())
	}
	oldShow := "ActiveState=active\n---\nActiveState=inactive\nResult=success\nExecMainStatus=0\n" +
		"ExecMainStartTimestamp=Thu 2026-11-12 02:30:00 CST\nExecMainExitTimestamp=Thu 2026-11-12 02:30:05 CST\n" +
		"InvocationID=old-inv-1111\nExecMainStartTimestampMonotonic=1000000\n"
	staleSys := &staleJobSys{fakeSys: f, unit: job.Unit, showOutput: func() string { return oldShow }}
	a := &Agent{Sys: staleSys, Out: io.Discard, req: &proto.Request{Root: f.root, Apps: []proto.AppSpec{job}}}
	runRes := a.runJob(&job)
	if runRes.OK || runRes.Result != "not-started" {
		t.Fatalf("runJob must not reuse stale historical success when job never started: %+v", runRes)
	}

	// 2. 快任务 1 秒内跑完且产生新 InvocationID → 立即识别为本次成功
	callsCount := 0
	fastSys := &staleJobSys{
		fakeSys: f,
		unit:    job.Unit,
		showOutput: func() string {
			callsCount++
			if callsCount == 1 {
				return oldShow
			}
			return "ActiveState=active\n---\nActiveState=inactive\nResult=success\nExecMainStatus=0\n" +
				"ExecMainStartTimestamp=Fri 2026-11-13 02:30:00 CST\nExecMainExitTimestamp=Fri 2026-11-13 02:30:01 CST\n" +
				"InvocationID=new-inv-2222\nExecMainStartTimestampMonotonic=2000000\n"
		},
	}
	aFast := &Agent{Sys: fastSys, Out: io.Discard, req: &proto.Request{Root: f.root, Apps: []proto.AppSpec{job}}}
	fastRes := aFast.runJob(&job)
	if !fastRes.OK || fastRes.Result != "success" {
		t.Fatalf("fast job with new InvocationID should succeed: %+v", fastRes)
	}

	// 3. 跨类型回滚后（常驻服务 → 定时任务 → 回滚到常驻服务），配置仍带 job 时执行 runjob 必须立即拒绝而非卡死。
	f2 := newFake(t)
	svc := javaApp("Report")
	if r := exec1(t, f2, "deploy", f2.stage(t, []proto.AppSpec{svc}, id1, map[string][]byte{"Report": []byte("v1")})); r.code != 0 {
		t.Fatal(r.dump())
	}
	if r := exec1(t, f2, "deploy", f2.stage(t, []proto.AppSpec{job}, id2, map[string][]byte{"Report": []byte("v2")})); r.code != 0 {
		t.Fatal(r.dump())
	}
	if r := exec1(t, f2, "rollback", &proto.Request{Apps: []proto.AppSpec{job}, To: id1}); r.code != 0 {
		t.Fatal(r.dump())
	}
	f2.calls = nil
	r := exec1(t, f2, "runjob", &proto.Request{Apps: []proto.AppSpec{job}})
	if r.code != proto.CodeFailed || !strings.Contains(r.result.Msg, "不是定时任务") {
		t.Fatalf("runjobCmd must reject rolled-back daemon service: %s", r.dump())
	}
	if strings.Contains(calls(f2), "start --no-block") {
		t.Fatalf("runjobCmd must not start daemon service as a job: %v", f2.calls)
	}
}

// B101：keepShared 使用 os.OpenRoot 操作 data/，安全支持嵌套路径，并拒绝 data/ 中的符号链接逃逸。
func TestB101KeepSharedSafeInDataDir(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}, appRoots: map[string]string{}}
	s := javaApp("Api")

	// 1. 嵌套共用路径：从包里迁移进 data/sub/uploads
	dst := filepath.Join(a.versionsDir("Api"), ".tmp-"+id1)
	_ = os.MkdirAll(filepath.Join(dst, "sub", "uploads"), 0o755)
	_ = os.WriteFile(filepath.Join(dst, "sub", "uploads", "seed.txt"), []byte("hello"), 0o644)
	if err := a.keepShared(&s, proto.KeepItem{Path: "sub/uploads", Shared: true}, "", dst, 1000, 1000); err != nil {
		// Windows 无管理员权限建符号链接时，仅验证 data/ 已安全落位
		if !errors.Is(err, os.ErrPermission) && !strings.Contains(err.Error(), "privilege") {
			t.Fatalf("keepShared nested pkg migration failed: %v", err)
		}
	}
	dataFile := filepath.Join(a.sharedDir("Api"), "sub", "uploads", "seed.txt")
	if got, err := os.ReadFile(dataFile); err != nil || string(got) != "hello" {
		t.Fatalf("expected nested file moved into data/: got=%q err=%v", got, err)
	}

	// 2. 若 data/ 中间目录为符号链接（指向宿主机外部目录），必须直接拒绝且绝不向外部目录写入。
	outside := t.TempDir()
	evilParent := filepath.Join(a.sharedDir("Api"), "evil")
	if err := os.Symlink(outside, evilParent); err == nil {
		dst2 := filepath.Join(a.versionsDir("Api"), ".tmp-"+id2)
		_ = os.MkdirAll(filepath.Join(dst2, "evil", "pwn"), 0o755)
		_ = os.WriteFile(filepath.Join(dst2, "evil", "pwn", "cron"), []byte("* * * * * root id"), 0o644)
		if err := a.keepShared(&s, proto.KeepItem{Path: "evil/pwn", Shared: true}, "", dst2, 1000, 1000); err == nil {
			t.Fatal("keepShared must reject symlink intermediate dir inside data/")
		}
		if exists(filepath.Join(outside, "pwn")) {
			t.Fatal("keepShared escaped symlink into outside directory!")
		}
	}
}

// B102：首次部署接管运行中冲突服务失败回滚后，必须输出「已恢复到接管前的服务」而非「首次部署失败，保持停止」。
func TestB102RestoreServiceLogsRestoredConflicts(t *testing.T) {
	f := newFake(t)
	s := javaApp("System")
	s.Conflict = []string{"legacy-old.service"}
	if err := os.WriteFile(filepath.Join(f.unitDir, "legacy-old.service"), []byte("[Service]\nExecStart=/bin/old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := f.unit("legacy-old.service")
	old.active, old.sub, old.pid, old.enabled = "active", "running", 77, true
	// 让新版本启动崩溃触发首次部署自动回滚
	f.bad[id1] = true

	r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{"System": []byte("v1")}))
	if r.code == 0 {
		t.Fatalf("expected failed first deploy:\n%s", r.dump())
	}
	if old.active != "active" {
		t.Fatalf("legacy conflict service should be restored to running, got %+v", old)
	}
	if !r.has(proto.EvRollback, "已恢复到接管前的服务") {
		t.Fatalf("expected rollback log '已恢复到接管前的服务', got:\n%s", r.dump())
	}
	if r.has(proto.EvRollback, "首次部署失败，保持停止") {
		t.Fatalf("must not emit misleading '首次部署失败，保持停止' when conflict service was restored:\n%s", r.dump())
	}
}
