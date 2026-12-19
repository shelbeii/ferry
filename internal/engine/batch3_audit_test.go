package engine

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
)

func TestBackupItemsUsesRuntimeVarsExpandsRegionAndValidates(t *testing.T) {
	f := loadEngineConfig(t, `
version: 1
project: demo
vars:
  db_name: default_db
  s3_region: us-east-1
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service: { exec: ["${artifact}"] }
backups:
  - name: main
    mysql:
      database: "${db_name}"
    envFile: /etc/ferry/backup.env
    upload:
      s3:
        endpoint: "https://oss-${s3_region}.aliyuncs.com"
        bucket: "my-bucket"
        region: "${s3_region}"
`)
	f2, err := f.WithRuntimeVars(nil, map[string]string{
		"db_name":   "override_db",
		"s3_region": "cn-hangzhou",
	})
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{File: f2}
	items, err := e.backupItems(f2.Targets["prod"])
	if err != nil {
		t.Fatalf("backupItems failed: %v", err)
	}
	if len(items) != 1 || items[0].Database != "override_db" {
		t.Fatalf("expected --var runtime override db_name=override_db, got %+v", items)
	}
	if items[0].Upload == nil || items[0].Upload.Region != "cn-hangzhou" || items[0].Upload.Endpoint != "https://oss-cn-hangzhou.aliyuncs.com" {
		t.Fatalf("expected expanded s3 region & endpoint, got %+v", items[0].Upload)
	}

	// Invalid expanded database name should be rejected
	fBad, err := f.WithRuntimeVars(nil, map[string]string{"db_name": "bad db;rm"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&Engine{File: fBad}).backupItems(fBad.Targets["prod"]); err == nil {
		t.Fatal("expected backupItems to reject invalid expanded database name")
	}
}

func TestBackupMutatingActionChecksDeployers(t *testing.T) {
	f := loadEngineConfig(t, `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
    deployers: ["only-alice-not-me"]
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service: { exec: ["${artifact}"] }
backups:
  - name: main
    mysql: { database: app }
`)
	e := &Engine{File: f}
	for _, action := range []string{"restore", "delete", "run", "on", "off"} {
		_, err := e.Backup("prod", action, BackupOptions{Name: "main"})
		if err == nil || !strings.Contains(err.Error(), "deployers") {
			t.Fatalf("action=%s expected deployers rejection, got: %v", action, err)
		}
	}
}

func TestExpandDrainCmdSupportsVarsAndBuiltins(t *testing.T) {
	f := loadEngineConfig(t, `
version: 1
project: shop
vars:
  lb_pool: backend-a
targets:
  prod-1:
    host: 10.0.0.11
    user: root
    runAs: app
    root: /opt/shop
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service: { exec: ["${artifact}"] }
`)
	f2, err := f.WithRuntimeVars(nil, map[string]string{"lb_pool": "backend-canary"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := expandDrainCmd(f2, "lbctl drain --project ${project} --pool ${lb_pool} --node ${target.name}@${target.host}", f2.Targets["prod-1"])
	if err != nil {
		t.Fatalf("expandDrainCmd failed: %v", err)
	}
	want := "lbctl drain --project shop --pool backend-canary --node prod-1@10.0.0.11"
	if got != want {
		t.Fatalf("expandDrainCmd = %q, want %q", got, want)
	}
}

func TestRolloutOnceBeforeSwitchSerializesCanaryGt1AndDrainsOnRevert(t *testing.T) {
	origStatus := drainStatus
	t.Cleanup(func() { drainStatus = origStatus })
	var reverted sync.Map
	drainStatus = func(p *targetPlan, _ []proto.AppSpec) ([]proto.AppStatus, error) {
		id := "r1"
		if _, ok := reverted.Load(p); ok {
			id = "r0"
		}
		return []proto.AppStatus{{Name: "api", Active: "active", Current: &proto.ReleaseMeta{ID: id}, ProbeState: proto.ProbeNone}}, nil
	}
	origSwitch, origHealth, origRevert, origDrain, origWait := switchOne, healthOf, revertOne, drainExec, drainWait
	t.Cleanup(func() {
		switchOne, healthOf, revertOne, drainExec, drainWait = origSwitch, origHealth, origRevert, origDrain, origWait
	})

	var mu sync.Mutex
	var events []string
	record := func(s string) {
		mu.Lock()
		events = append(events, s)
		mu.Unlock()
	}

	switchOne = func(_ *Engine, p *targetPlan, _ uploaded, id string, _ DeployGit, _ string, _ DeployOptions) (*DeployReport, error) {
		record("switch:" + p.t.Name)
		if p.t.Name == "t3" {
			return &DeployReport{Target: p.t.Name, Release: id, Error: "boom"}, errors.New("boom")
		}
		return &DeployReport{
			Target:  p.t.Name,
			Release: id,
			Apps:    []proto.AppOutcome{{App: "api", Result: "OK", Release: id, BeforeOnce: "completed"}},
		}, nil
	}
	var observed []string
	healthOf = func(_ *Engine, p *targetPlan, _ string) string {
		mu.Lock()
		observed = append(observed, p.t.Name)
		mu.Unlock()
		return ""
	}
	revertOne = func(_ *Engine, p *targetPlan, r *DeployReport, _ Reporter) []string {
		record("revert:" + p.t.Name)
		reverted.Store(p, true)
		r.Apps[0].Result = "REVERTED"
		r.Reverted = true
		return nil
	}
	drainExec = func(_ *Engine, _ string, p *targetPlan, cmd string, _ time.Duration) error {
		record("drain:" + p.t.Name + ":" + cmd)
		return nil
	}
	drainWait = func(_ *Engine, _ time.Duration) error { return nil }

	mkPlan := func(name string) *targetPlan {
		return &targetPlan{
			t:      &config.Target{Name: name, Host: "10.0.0." + name[1:]},
			s:      &session{},
			before: map[string]string{"api": "r0"},
			items:  drainItems(),
		}
	}
	plans := []*targetPlan{mkPlan("t1"), mkPlan("t2"), mkPlan("t3")}
	ups := make([]uploaded, len(plans))
	for i := range ups {
		ups[i] = uploaded{
			req: &proto.Request{
				Apps: []proto.AppSpec{{
					Name: "api",
					Unit: "demo-api.service",
					Hooks: &proto.Hooks{
						BeforeSwitch: []proto.Hook{{Run: "migrate", Once: true}},
					},
				}},
			},
		}
	}

	canary := 2
	obs := 1 * time.Millisecond
	e := &Engine{
		File: &config.File{
			Project: "demo",
			Rollout: &config.Rollout{
				Canary:    canary,
				OnFailure: config.OnFailureRollback,
				Drain:     &config.RolloutDrain{Before: "off ${target.name}", After: "on ${target.name}"},
			},
		},
		Rep: &logRep{},
		Yes: true,
	}
	_, err := e.switchAll(plans, ups, "r1", DeployGit{}, t.TempDir(), DeployOptions{
		Rollout: RolloutOptions{Canary: &canary, Observe: &obs, OnFailure: config.OnFailureRollback},
	})
	if err == nil {
		t.Fatal("expected deploy error from t3 failure")
	}

	// Verify t1 finished switch BEFORE t2 started switch (because beforeSwitch has once: true even with canary: 2)
	idxT1, idxT2 := -1, -1
	for i, ev := range events {
		if ev == "switch:t1" && idxT1 < 0 {
			idxT1 = i
		}
		if ev == "switch:t2" && idxT2 < 0 {
			idxT2 = i
		}
	}
	if idxT1 < 0 || idxT2 < 0 || idxT1 >= idxT2 {
		t.Fatalf("expected t1 to switch before t2 under canary=2 + once beforeSwitch, events=%v", events)
	}
	// Verify canaryGate observed BOTH t1 and t2
	obsStr := strings.Join(observed, ",")
	if !strings.Contains(obsStr, "t1") || !strings.Contains(obsStr, "t2") {
		t.Fatalf("expected canaryGate to observe both t1 and t2, observed=%v", observed)
	}
	// Verify revertSwitched wrapped reverts with drain before/after
	evAll := strings.Join(events, "\n")
	if strings.Count(evAll, "drain:t1:off t1") < 2 || strings.Count(evAll, "drain:t1:on t1") < 2 {
		t.Fatalf("expected drain before/after on both deploy AND rollback revert for t1, events=%v", events)
	}
}

func TestArchiveLogsSetPropagatedToSpec(t *testing.T) {
	f := loadEngineConfig(t, `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: disabled
    type: binary
    artifact: { path: dist/a }
    service:
      exec: ["${artifact}"]
      archiveLogs: []
  - name: defaulted
    type: binary
    artifact: { path: dist/b }
    service:
      exec: ["${artifact}"]
`)
	spDisabled, err := Spec(f, f.Targets["prod"], f.App("disabled"))
	if err != nil {
		t.Fatal(err)
	}
	if !spDisabled.ArchiveLogsSet || len(spDisabled.ArchiveLogs) != 0 {
		t.Fatalf("expected ArchiveLogsSet=true & empty ArchiveLogs, got set=%v logs=%v", spDisabled.ArchiveLogsSet, spDisabled.ArchiveLogs)
	}
	spDefault, err := Spec(f, f.Targets["prod"], f.App("defaulted"))
	if err != nil {
		t.Fatal(err)
	}
	if spDefault.ArchiveLogsSet {
		t.Fatalf("expected ArchiveLogsSet=false when omitted, got true")
	}
}
