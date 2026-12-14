package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/settings"
	"github.com/captain/ferry/internal/ui"
)

func TestBuildLogMaskEndToEnd(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FERRY_HOME", dir)
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	t.Setenv("FERRY_SECRET_TEST_TOKEN", "sentinel-plain")
	for _, fail := range []bool{false, true} {
		suffix := ""
		if fail {
			suffix = " && exit 7"
		}
		p := filepath.Join(dir, "ferry.yaml")
		src := `version: 1
project: demo
targets:
  prod: {host: h, runAs: u}
apps:
  - name: api
    type: java
    artifact: {path: a.jar}
    build:
      command: 'echo compiling && echo ${env:FERRY_SECRET_TEST_TOKEN} && echo --password sentinel-cli && echo api_key=sentinel-field` + suffix + `'
`
		if err := os.WriteFile(p, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := config.Load(p)
		if err != nil {
			t.Fatal(err)
		}
		target, err := f.Target("prod")
		if err != nil {
			t.Fatal(err)
		}
		apps, err := f.Select(target, nil)
		if err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		rep := ui.NewJSON(&output)
		rep.Verbose = true
		e := &Engine{File: f, Rep: rep}
		err = e.runBuilds(target, apps, nil, map[string]time.Time{})
		if (err != nil) != fail {
			t.Fatalf("build error=%v", err)
		}
		rep.Result(err == nil, nil, err)
		logs := e.BuildLogs(1)
		if len(logs) == 0 {
			t.Fatal("missing build log")
		}
		b, err := os.ReadFile(logs[0].Path)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{output.String(), string(b)} {
			if strings.Contains(s, "sentinel-") || strings.Contains(s, "echo compiling") || !strings.Contains(s, "compiling") || !strings.Contains(s, "******") || fail && !strings.Contains(s, "exit status 7") {
				t.Fatalf("build output: %s", s)
			}
		}
	}
}

func TestDrainLogMaskOutput(t *testing.T) {
	var out bytes.Buffer
	e := &Engine{Rep: ui.NewJSON(&out)}
	m := e.commandMask(nil, "loadbalancer --token sentinel-only")
	for _, code := range []int{0, 17} {
		err := e.reportDrain(t.Context(), time.Minute, m, func(line func(string)) (remote.RunResult, error) {
			line("switch node: sentinel-only")
			line("Authorization: Bearer sentinel-header")
			return remote.RunResult{Code: code, Stderr: "service unavailable api-key=sentinel-stderr"}, nil
		})
		if code != 0 && (err == nil || !strings.Contains(err.Error(), "17") || !strings.Contains(err.Error(), "service unavailable") || strings.Contains(err.Error(), "sentinel-")) {
			t.Fatal(err)
		}
		if code == 0 && err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(out.String(), "sentinel-") || !strings.Contains(out.String(), "switch node") {
		t.Fatal(out.String())
	}
}

func TestDrainLogMaskRecoveryAndNotification(t *testing.T) {
	const marker = "sentinel-drain"
	f := &fakeFleet{}
	f.install(t)
	prev := drainExec
	t.Cleanup(func() { drainExec = prev })
	p := fleet("prod")[0]
	p.t.Vars = map[string]string{"accessToken": marker}
	var buf bytes.Buffer
	rep := ui.NewJSON(&buf)
	e := &Engine{File: &config.File{Project: "demo", Targets: map[string]*config.Target{"prod": p.t}}, Rep: rep}
	d := &config.RolloutDrain{Before: "disable --token ${accessToken}", After: "enable --token ${accessToken}"}
	var calls int
	drainExec = func(_ *Engine, _ string, _ *targetPlan, cmd string, _ time.Duration) error {
		calls++
		if !strings.Contains(cmd, marker) {
			t.Fatal("命令内容被替换")
		}
		return fmt.Errorf("退出码 19：%s (%s)，password=sentinel-server", cmd, marker)
	}
	r, err := e.switchTargetWithDrain(p, uploaded{}, "r1", nil, "", DeployOptions{}, d)
	if err == nil || r == nil {
		t.Fatalf("expected drain failure: %v", err)
	}
	rep.Result(false, r, err)
	r = &DeployReport{Target: "prod", Release: "r1", Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}}
	e.revertSwitched([]*targetPlan{p}, []int{0}, []*DeployReport{r}, d)
	if calls != 2 || len(r.RecoveryIssues) == 0 {
		t.Fatalf("calls=%d %+v", calls, r)
	}
	jobs := e.buildDeployNotifyJobs([]string{"prod"}, []*DeployReport{r}, time.Second, errors.New(r.Error), []notify.Target{{Channel: settings.NotifyChannel{Name: "test", Kind: "webhook"}}})
	if len(jobs) != 1 {
		t.Fatal(len(jobs))
	}
	b, _ := json.Marshal(r)
	body, _ := json.Marshal(jobs[0].event)
	for _, s := range []string{buf.String(), string(b), string(body)} {
		if strings.Contains(s, "sentinel-") || strings.Contains(s, "disable --") || !strings.Contains(s, "19") {
			t.Fatalf("unexpected output: %s", s)
		}
	}
}
