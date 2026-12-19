package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func probeStatus(t *testing.T, f *fakeSys, spec proto.AppSpec) (proto.AppStatus, string) {
	t.Helper()
	r := exec1(t, f, "status", &proto.Request{Apps: []proto.AppSpec{spec}})
	var st []proto.AppStatus
	if r.code != 0 || json.Unmarshal(r.result.Data, &st) != nil || len(st) != 1 {
		t.Fatal(r.dump())
	}
	return st[0], st[0].ProbeState
}

func TestInstalledProbeSurvivesHookRollback(t *testing.T) {
	for _, mode := range []string{"none", "required", "service-to-job"} {
		t.Run(mode, func(t *testing.T) {
			noProbe := mode == "none"
			f := newFake(t)
			old := javaApp("Report")
			if noProbe {
				old.Health = proto.Health{}
			}
			if r := deployReport(t, f, old, id1); r.code != 0 {
				t.Fatal(r.dump())
			}
			next := old
			next.Health = proto.Health{HTTP: "http://localhost/new"}
			if mode == "service-to-job" {
				next = jobApp("daily")
			}
			next.Hooks = &proto.Hooks{AfterSwitch: []proto.Hook{{Run: "warmup.sh", User: "svc"}}}
			f.hookFail = map[string]bool{"warmup.sh": true}
			if r := deployReport(t, f, next, id2); r.code == 0 || !r.has(proto.EvRollback, "已回滚到 "+id1) {
				t.Fatal(r.dump())
			}
			st, state := probeStatus(t, f, next)
			if st.Current == nil || st.Current.ID != id1 || st.Job != nil || st.Problem != "" || st.Active != "active" {
				t.Fatalf("%+v", st)
			}
			if noProbe && (state != "none" || st.Healthy != nil) || !noProbe && (state != "required" || st.Healthy == nil || !*st.Healthy) {
				t.Errorf("probe=%q state=%+v", state, st)
			}
			h, ok := healthOf(monitorEntry{Root: f.root}, old.Name, old.Unit)
			if ok == noProbe || h.TCP != old.Health.TCP || h.HTTP != "" {
				t.Fatal(h)
			}
			if mode == "service-to-job" {
				f.unit(old.Unit).active = "failed"
				if failed, _ := probeStatus(t, f, next); failed.Job != nil || failed.Active != "failed" || failed.Healthy != nil {
					t.Fatalf("failed service misclassified as a job: %+v", failed)
				}
			}
		})
	}
}

func TestInstalledStaticProbeIgnoresNewConfig(t *testing.T) {
	f := newFake(t)
	web := servedApp()
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{web}, id1, map[string][]byte{web.Name: []byte("v1")})); r.code != 0 {
		t.Fatal(r.dump())
	}
	web.Health.TCP = "localhost:wrong"
	st, state := probeStatus(t, f, web)
	if st.Healthy == nil || !*st.Healthy || state != "required" || st.Problem != "" {
		t.Fatalf("%s %+v", state, st)
	}
}

func TestRollbackPlainStaticUsesTargetProbe(t *testing.T) {
	f := newFake(t)
	site := proto.AppSpec{Name: "web", Type: proto.TypeStatic, User: "svc", KeepReleases: 3}
	for _, id := range []string{id1, id2} {
		if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{site}, id, map[string][]byte{"web": []byte(id)})); r.code != 0 {
			t.Fatal(r.dump())
		}
	}
	site.Health.TCP = "localhost:wrong"
	if r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{site}, To: id1}); r.code != 0 || f.current("web") != id1 {
		t.Fatal(r.dump())
	}
}

func TestRollbackProbePreservedAcrossUpgrade(t *testing.T) {
	f := newFake(t)
	s := javaApp("Report")
	if r := deployReport(t, f, s, id1); r.code != 0 {
		t.Fatal(r.dump())
	}
	meta := filepath.Join(f.root, dirMeta)
	if err := os.Remove(filepath.Join(meta, "apps", s.Name, "versions", id1, "probe.json")); err != nil {
		t.Fatal(err)
	}
	// 老版本只在当前记录里保存过探针，没有版本号。
	if err := saveJSON0600(healthFile(meta, s.Name), appHealth{Unit: s.Unit, Health: s.Health}); err != nil {
		t.Fatal(err)
	}
	s.Health = proto.Health{}
	if r := deployReport(t, f, s, id2); r.code != 0 {
		t.Fatal(r.dump())
	}
	if r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{s}, To: id1}); r.code != 0 {
		t.Fatal(r.dump())
	}
	st, state := probeStatus(t, f, s)
	if state != proto.ProbeRequired || st.Healthy == nil || !*st.Healthy || st.Problem != "" {
		t.Fatalf("old probe lost: %+v", st)
	}
}

func TestInstalledProbeUsesCurrentSlot(t *testing.T) {
	f := newFake(t)
	s := zdApp(f, "Api")
	for i, id := range []string{id1, id2} {
		if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id, map[string][]byte{s.Name: []byte(id)})); r.code != 0 {
			t.Fatal(r.dump())
		}
		sl := &s.ZD.Slots[i]
		sl.Health.TCP = "localhost:wrong"
		st, state := probeStatus(t, f, s)
		if st.Unit != sl.Unit || state != proto.ProbeRequired || st.Healthy == nil || !*st.Healthy || st.Problem != "" {
			t.Fatalf("slot %s uses pending config: %+v", sl.Name, st)
		}
	}
	if err := os.Remove(healthFile(filepath.Join(f.root, dirMeta), s.Name)); err != nil {
		t.Fatal(err)
	}
	if st, state := probeStatus(t, f, s); state != proto.ProbeUnknown || st.Healthy != nil {
		t.Fatalf("missing slot record: %+v", st)
	}
}

func TestInstalledSlotProbeWriteFailureBlocksRestore(t *testing.T) {
	f := newFake(t)
	s := zdApp(f, "Api")
	file := healthFile(filepath.Join(f.root, dirMeta), s.Name)
	if err := os.MkdirAll(file, 0700); err != nil {
		t.Fatal(err)
	}
	r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{s.Name: []byte("v1")}))
	if r.code == 0 || !strings.Contains(string(r.result.Data), "ROLLBACK_FAILED") || !strings.Contains(r.dump(), "保存活动槽位") {
		t.Fatal(r.dump())
	}
	if st, _ := probeStatus(t, f, s); !strings.Contains(st.Problem, "双槽切换未完成") {
		t.Fatalf("%+v", st)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if r := exec1(t, f, "control", &proto.Request{Apps: []proto.AppSpec{s}, Action: "start"}); r.code != 0 {
		t.Fatal(r.dump())
	}
	if st, state := probeStatus(t, f, s); st.Problem != "" || state != proto.ProbeRequired || st.Healthy == nil || !*st.Healthy {
		t.Fatalf("%+v", st)
	}
}

func TestRollbackProbeAbsentOrDamaged(t *testing.T) {
	f := newFake(t)
	s := javaApp("Report")
	if r := deployReport(t, f, s, id1); r.code != 0 {
		t.Fatal(r.dump())
	}
	p := filepath.Join(f.root, dirMeta, "apps", s.Name, "versions", id1, "probe.json")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	s.Health.TCP = "localhost:wrong"
	st, state := probeStatus(t, f, s)
	if state != "required" || st.Healthy == nil || !*st.Healthy {
		t.Errorf("legacy with current record %s %+v", state, st)
	}
	if err := os.Remove(healthFile(filepath.Join(f.root, dirMeta), s.Name)); err != nil {
		t.Fatal(err)
	}
	st, state = probeStatus(t, f, s)
	if state != "unknown" || st.Healthy != nil {
		t.Errorf("legacy unknown %s %+v", state, st)
	}
	for _, bad := range []string{"{", `{"unit":"demo-report.service"}`, `{"unit":"demo-report.service","health":null}`, `{"unit":"other.service","health":{}}`, `{"unit":"demo-report.service","health":{},"release":"wrong"}`} {
		if err := os.WriteFile(p, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		st, state = probeStatus(t, f, s)
		if st.Problem == "" || st.Healthy != nil || state != "unknown" {
			t.Errorf("broken probe %q: %s %+v", bad, state, st)
		}
	}
}

func TestRollbackClearsObsoleteHealth(t *testing.T) {
	for _, mode := range []string{"legacy", "conflict", "first-failure", "job", "rollback-to-job", "restore-job"} {
		t.Run(mode, func(t *testing.T) {
			f := newFake(t)
			s := javaApp("Report")
			j := jobApp("daily")
			file := healthFile(filepath.Join(f.root, dirMeta), s.Name)
			unit := s.Unit
			if mode == "legacy" || mode == "conflict" || mode == "first-failure" {
				if mode != "legacy" {
					unit = "other.service"
					s.Conflict = []string{unit}
				}
				if err := os.WriteFile(filepath.Join(f.unitDir, unit), []byte("[Service]\nExecStart=/bin/true\n"), 0644); err != nil {
					t.Fatal(err)
				}
				f.unit(unit).active = "active"
			}
			deploy := func(spec proto.AppSpec, id string) {
				t.Helper()
				if r := deployReport(t, f, spec, id); r.code != 0 {
					t.Fatal(r.dump())
				}
			}
			rollback := func(to string) {
				t.Helper()
				s.Health.TCP = "localhost:wrong"
				if r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{s}, To: to}); r.code != 0 {
					t.Fatal(r.dump())
				}
			}
			stale := func() {
				t.Helper()
				if err := saveJSON0600(file, appHealth{Unit: s.Unit, Health: s.Health}); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "legacy", "conflict":
				deploy(s, id1)
				rollback(LegacyID)
				if !isRunning(f.UnitProps(unit)) {
					t.Fatal("legacy inactive")
				}
			case "first-failure":
				stale()
				s.Health.TCP = "localhost:wrong"
				r := deployReport(t, f, s, id1)
				if r.code == 0 || !strings.Contains(string(r.result.Data), "ROLLED_BACK") || !isRunning(f.UnitProps(unit)) {
					t.Fatal(r.dump())
				}
			case "job":
				deploy(s, id1)
				deploy(j, id2)
			case "rollback-to-job":
				deploy(j, id1)
				deploy(s, id2)
				rollback(id1)
			case "restore-job":
				deploy(j, id1)
				stale()
				s.Health.TCP = "localhost:wrong"
				if r := deployReport(t, f, s, id2); r.code == 0 || !strings.Contains(string(r.result.Data), "ROLLED_BACK") {
					t.Fatal(r.dump())
				}
			}
			if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale monitor record: %v", err)
			}
		})
	}
}

// 仅带 --runtime 的 disable 能删除 /run 下的链接。模拟 systemctl 没报错但链接未变的情况。
type runtimeLinks struct {
	*fakeSys
	runtime map[string]bool
	ignore  bool
}

func (s *runtimeLinks) UnitProps(name string) UnitProps {
	p := s.fakeSys.UnitProps(name)
	if !s.unit(name).enabled && s.runtime[name] {
		p.Enabled = "enabled-runtime"
	}
	return p
}
func (s *runtimeLinks) Systemctl(args ...string) error {
	if !slices.Contains(args, "--runtime") {
		if s.ignore && args[0] == "disable" {
			return nil
		}
		return s.fakeSys.Systemctl(args...)
	}
	name := args[len(args)-1]
	if !s.ignore {
		s.runtime[name] = args[0] == "enable"
	}
	if slices.Contains(args, "--now") && args[0] == "disable" {
		return s.fakeSys.Systemctl("stop", name)
	}
	return nil
}
func TestRestoreRuntimeLinks(t *testing.T) {
	for _, state := range []string{"disabled", "enabled", "enabled-runtime", "ignore", "ignore-persistent", "both", "stop-timer"} {
		t.Run(state, func(t *testing.T) {
			name := "demo-report-schedule.timer"
			sys := &runtimeLinks{fakeSys: newFake(t), runtime: map[string]bool{name: true}, ignore: strings.HasPrefix(state, "ignore")}
			a := &Agent{Sys: sys}
			if state == "enabled-runtime" {
				sys.runtime[name] = false
				sys.unit(name).enabled = true
			}
			if state == "ignore-persistent" || state == "both" {
				sys.unit(name).enabled = true
			}
			if sys.ignore {
				if err := a.restoreEnabled(name, "disabled"); err == nil {
					t.Fatal("ignored disable not detected")
				}
				return
			}
			if state == "stop-timer" {
				sys.unit(name).active = "active"
				if err := a.disableTimer(name); err != nil {
					t.Fatal(err)
				}
				if sys.runtime[name] || isRunning(sys.UnitProps(name)) {
					t.Fatal("timer remains enabled or active")
				}
				return
			}
			if state == "both" {
				state = "disabled"
			}
			if err := a.restoreEnabled(name, state); err != nil {
				t.Fatal(err)
			}
			if got := sys.UnitProps(name).Enabled; got != state || sys.runtime[name] != (state == "enabled-runtime") {
				t.Fatalf("wanted %s got %s runtime=%v", state, got, sys.runtime)
			}
		})
	}
}
