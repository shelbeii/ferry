package engine

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
)

func TestPreparedRolloutPreservesSelectedCanaryAndLeader(t *testing.T) {
	rp := rolloutPlan{canary: 2, onFailure: "continue"}
	plans := fleet("a", "b", "c", "d")
	plans[0].failed = errors.New("upload failed")
	o := RolloutOptions{}
	e := &Engine{Rep: &logRep{}, Yes: true}
	if err := e.checkPreparedRollout(plans, rp, &o); err == nil {
		t.Fatal("silently replaced failed canary")
	}
	yes := true
	rep := &logRep{answer: &yes}
	e.Rep = askRep{rep}
	if err := e.checkPreparedRollout(plans, rp, &o); err != nil || o.Canary == nil || *o.Canary != 1 || len(rep.asked) != 1 {
		t.Fatalf("unexpected canary %v %v", o, err)
	}
	plans[0].items = []*item{{spec: onceSpec()}}
	if err := e.checkPreparedRollout(plans, rp, &o); err == nil || len(rep.asked) != 1 {
		t.Fatal("skipped mandatory leader")
	}
}

func TestCanaryChecksCompleteCurrentVersion(t *testing.T) {
	old := drainStatus
	t.Cleanup(func() { drainStatus = old })
	p := fleet("a")[0]
	p.items = []*item{{spec: proto.AppSpec{Name: "api"}}}
	e := &Engine{}
	drainStatus = func(*targetPlan, []proto.AppSpec) ([]proto.AppStatus, error) { return nil, nil }
	if e.unhealthy(p, "r1") == "" {
		t.Fatal("missing app status accepted")
	}
}

func TestFailedCanaryNeedsExplicitAnswer(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		observe, interactive, yes bool
	}{
		{"switch-no-prompt", false, false, false},
		{"switch-approved", false, true, true},
		{"observation-denied", true, true, false},
		{"observation-approved", true, true, true},
		{"observation-no-prompt", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Rollout{Canary: 1, OnFailure: "continue"}
			f := &fakeFleet{delay: time.Millisecond}
			failed := 0
			if tc.observe {
				d := config.Duration(time.Millisecond)
				cfg.Canary = 2
				cfg.Observe = &d
				f.unhealthy = map[string]bool{"b": true}
				failed = 1
			} else {
				f.fail = map[string]bool{"a": true}
			}
			f.install(t)
			rep := &logRep{answer: &tc.yes}
			e := &Engine{File: &config.File{Rollout: cfg}, Rep: rep, Yes: true}
			if tc.interactive {
				e.Rep = askRep{rep}
			}
			rs, err := e.switchAll(fleet("a", "b", "c"), make([]uploaded, 3), "r1", DeployGit{}, t.TempDir(), DeployOptions{})
			want := cfg.Canary
			if tc.yes {
				want = 3
			}
			if err == nil || len(rs) != want || len(f.switched) != want || rs[failed].Error == "" || (tc.observe && rs[0].Error != "") {
				t.Fatalf("reports=%+v switched=%v err=%v", rs, f.switched, err)
			}
			if tc.interactive && (len(rep.asked) != 1 || !strings.Contains(rep.asked[0], "灰度异常")) {
				t.Fatalf("unexpected prompts %v", rep.asked)
			}
		})
	}
}

func onceSpec() proto.AppSpec {
	return proto.AppSpec{Name: "api", Hooks: &proto.Hooks{BeforeSwitch: []proto.Hook{{Run: "migrate", Once: true}}}}
}

func TestOnceHistoryRecoveryAfterDisconnect(t *testing.T) {
	old := onceHistory
	t.Cleanup(func() { onceHistory = old })
	e := &Engine{File: &config.File{Targets: map[string]*config.Target{"a": {}}}, Rep: &logRep{}}
	p := fleet("a")[0]
	p.s = nil
	entry := proto.HistoryEntry{App: "api", Action: "deploy", Release: "other", BeforeOnce: "completed"}
	calls := 0
	onceHistory = func(ec *Engine, target string, apps []string, query proto.HistoryQuery) (*proto.HistoryPage, error) {
		calls++
		if _, ok := ec.ctx().Deadline(); !ok || target != "a" || len(apps) != 1 || apps[0] != "api" || query.Text != "r1" {
			t.Fatalf("unbounded or unrelated history read: %s %v %+v", target, apps, query)
		}
		return &proto.HistoryPage{Items: []proto.HistoryEntry{entry}}, nil
	}
	if err := e.confirmOnce(p, "r1", []string{"api"}, nil); err == nil {
		t.Fatal("accepted unrelated release")
	}
	entry.Release = "r1"
	if err := e.confirmOnce(p, "r1", []string{"api"}, nil); err != nil {
		t.Fatal(err)
	}
	entry.BeforeOnce = "failed"
	if err := e.confirmOnce(p, "r1", []string{"api"}, nil); err == nil || calls != 3 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestRequiredOnceBlocksContinue(t *testing.T) {
	for _, state := range []string{"not-started", "failed", "unknown", "different-release", "completed"} {
		t.Run(state, func(t *testing.T) {
			old := switchOne
			t.Cleanup(func() { switchOne = old })
			var switched []string
			switchOne = func(e *Engine, p *targetPlan, _ uploaded, id string, _ DeployGit, _ string, _ DeployOptions) (*DeployReport, error) {
				switched = append(switched, p.t.Name)
				r := &DeployReport{Target: p.t.Name, Release: id}
				if p.t.Name != "a" {
					return r, nil
				}
				if state == "unknown" {
					return nil, errors.New("disconnected")
				}
				app := proto.AppOutcome{App: "api", Release: id, Result: "FAILED", BeforeOnce: state}
				if state == "different-release" {
					app.Release, app.BeforeOnce = "r0", "completed"
				}
				r.Apps = []proto.AppOutcome{app}
				return r, errors.New("failed")
			}
			ups := make([]uploaded, 3)
			for i := range ups {
				ups[i].req = &proto.Request{Apps: []proto.AppSpec{onceSpec()}}
			}
			e := &Engine{File: &config.File{Rollout: &config.Rollout{OnFailure: "continue"}}, Rep: &logRep{}, Yes: true}
			_, err := e.switchAll(fleet("a", "b", "c"), ups, "r1", DeployGit{}, t.TempDir(), DeployOptions{})
			want := "a"
			if state == "completed" {
				want = "abc"
			}
			if err == nil || strings.Join(switched, "") != want {
				t.Fatalf("switched=%v err=%v", switched, err)
			}
		})
	}
}

func TestRollbackBaselineRequiresKnownVersion(t *testing.T) {
	plans := fleet("a", "b")
	plans[0].items = []*item{{spec: proto.AppSpec{Name: "api"}}}
	delete(plans[0].before, "api")
	if requireBaselines(plans) == nil {
		t.Fatal("unknown baseline accepted")
	}
	plans[0].before["api"] = ""
	if err := requireBaselines(plans); err != nil {
		t.Fatal(err)
	}
}

func TestPartialRecoveryUsesAgentBaselineAndReleaseGuard(t *testing.T) {
	plans := fleet("a")
	for _, name := range []string{"api", "web"} {
		plans[0].items = append(plans[0].items, &item{spec: proto.AppSpec{Name: name}})
	}
	before := "newer-than-preview"
	r := &DeployReport{Target: "a", Release: "r1", Apps: []proto.AppOutcome{
		{App: "api", Release: "r1", Previous: &before, Result: "OK"},
		{App: "web", Release: "r1", Previous: &before, Result: "OK"},
	}}
	old := rollbackApp
	t.Cleanup(func() { rollbackApp = old })
	calls := 0
	rollbackApp = func(_ *session, cmd string, req *proto.Request, out any) error {
		calls++
		if cmd != "rollback" || req.ExpectCurrent == nil || *req.ExpectCurrent != "r1" || req.To != before {
			t.Errorf("unexpected rollback %+v", req)
		}
		if req.Apps[0].Name == "web" {
			return errors.New("version changed")
		}
		*out.(*proto.AppOutcome) = proto.AppOutcome{App: "api", Release: req.To, Result: "OK"}
		return nil
	}
	e := &Engine{File: &config.File{}, Rep: &logRep{}}
	e.revertSwitched(plans, []int{0}, []*DeployReport{r}, nil)
	if calls != 2 || r.Reverted || len(r.RecoveryIssues) != 1 || !strings.Contains(r.Error, "部分恢复，需处理 1 项") || r.Apps[0].Result != "REVERTED" || r.Apps[1].Result != "ROLLBACK_FAILED" {
		t.Fatalf("calls=%d report=%+v", calls, r)
	}
}

func TestRecoveryStopsOnDrainFailure(t *testing.T) {
	f := &fakeFleet{}
	f.install(t)
	old := drainExec
	t.Cleanup(func() { drainExec = old })
	drainExec = func(*Engine, string, *targetPlan, string, time.Duration) error { return errors.New("unavailable") }
	r := &DeployReport{Target: "a", Release: "r1", Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}}
	e := &Engine{File: &config.File{}, Rep: &logRep{}}
	e.revertSwitched(fleet("a"), []int{0}, []*DeployReport{r}, &config.RolloutDrain{Before: "drain", After: "resume"})
	if len(f.reverted) != 0 || r.Reverted || r.Traffic != "unknown" || !strings.Contains(r.Error, "摘流失败") {
		t.Fatalf("unexpected rollback %+v", r)
	}
}
