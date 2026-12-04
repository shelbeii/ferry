package engine

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
)

func TestPlan15RolloutDrainOrderAndFailureRecovery(t *testing.T) {
	origSwitch, origDrain, origWait := switchOne, drainExec, drainWait
	t.Cleanup(func() { switchOne, drainExec, drainWait = origSwitch, origDrain, origWait })

	var mu sync.Mutex
	var events []string
	var failSwitch map[string]string
	var failBefore string

	drainExec = func(_ *Engine, host string, p *targetPlan, cmd string, _ time.Duration) error {
		mu.Lock()
		events = append(events, "drain@"+host+":"+cmd)
		mu.Unlock()
		if failBefore != "" && strings.Contains(cmd, failBefore) {
			return errors.New("lb unreachable")
		}
		return nil
	}
	drainWait = func(_ *Engine, d time.Duration) error {
		mu.Lock()
		events = append(events, "wait:"+d.String())
		mu.Unlock()
		return nil
	}
	switchOne = func(_ *Engine, p *targetPlan, _ uploaded, id string, _ DeployGit, _ string, _ DeployOptions) (*DeployReport, error) {
		mu.Lock()
		events = append(events, "switch:"+p.t.Name)
		mu.Unlock()
		if mode, ok := failSwitch[p.t.Name]; ok {
			return &DeployReport{
				Target:  p.t.Name,
				Release: id,
				Apps:    []proto.AppOutcome{{App: "api", Result: mode}},
			}, errors.New("start failed")
		}
		return &DeployReport{
			Target:  p.t.Name,
			Release: id,
			Apps:    []proto.AppOutcome{{App: "api", Result: "OK"}},
		}, nil
	}

	wait := config.Duration(5 * time.Second)
	drainCfg := &config.RolloutDrain{
		Host:   "lb",
		Before: "/opt/lb.sh off ${project} ${target.name} ${target.host}",
		After:  "/opt/lb.sh on ${project} ${target.name} ${target.host}",
		Wait:   &wait,
	}
	makePlans := func() []*targetPlan {
		return []*targetPlan{
			{t: &config.Target{Name: "web1", Host: "10.0.0.1"}, s: &session{}},
			{t: &config.Target{Name: "web2", Host: "10.0.0.2"}, s: &session{}},
		}
	}

	// 1. 正常双节点：按 web1(before -> wait -> switch -> after) -> web2(...) 顺序执行
	events = nil
	e := &Engine{
		File: &config.File{Project: "shop", Rollout: &config.Rollout{Batch: 1, Drain: drainCfg}},
		Rep:  &logRep{},
		Yes:  true,
	}
	plans := makePlans()
	rs, err := e.switchAll(plans, make([]uploaded, len(plans)), "r1", DeployGit{}, t.TempDir(), DeployOptions{})
	if err != nil || len(rs) != 2 {
		t.Fatalf("正常摘流切换失败：%v %+v", err, rs)
	}
	want := []string{
		"drain@lb:/opt/lb.sh off shop web1 10.0.0.1",
		"wait:5s",
		"switch:web1",
		"drain@lb:/opt/lb.sh on shop web1 10.0.0.1",
		"drain@lb:/opt/lb.sh off shop web2 10.0.0.2",
		"wait:5s",
		"switch:web2",
		"drain@lb:/opt/lb.sh on shop web2 10.0.0.2",
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("事件顺序不符：\ngot:  %v\nwant: %v", events, want)
	}

	// 2. 摘流 before 失败：不切换
	events = nil
	failBefore = "off shop web1"
	_, err = e.switchAll(makePlans(), make([]uploaded, 2), "r1", DeployGit{}, t.TempDir(), DeployOptions{})
	if err == nil || !strings.Contains(err.Error(), "摘流失败") {
		t.Fatalf("摘流失败应中止切换：%v", err)
	}
	if len(events) != 1 {
		t.Fatalf("before 失败不应触发 wait/switch/after：%v", events)
	}
	failBefore = ""

	// 3. 切换失败但已回滚到旧版本（ROLLED_BACK）：应调用 after 恢复旧版本流量
	events = nil
	failSwitch = map[string]string{"web1": "ROLLED_BACK"}
	_, err = e.switchAll(makePlans(), make([]uploaded, 2), "r1", DeployGit{}, t.TempDir(), DeployOptions{})
	if err == nil {
		t.Fatal("预期返回切换失败")
	}
	wantRolled := []string{
		"drain@lb:/opt/lb.sh off shop web1 10.0.0.1",
		"wait:5s",
		"switch:web1",
		"drain@lb:/opt/lb.sh on shop web1 10.0.0.1",
	}
	if !reflect.DeepEqual(events, wantRolled) {
		t.Fatalf("ROLLED_BACK 时应恢复旧版流量：\ngot:  %v\nwant: %v", events, wantRolled)
	}

	// 4. 切换失败且回滚失败（ROLLBACK_FAILED）：保持摘流状态，不盲目放回流量
	events = nil
	failSwitch = map[string]string{"web1": "ROLLBACK_FAILED"}
	rep := &logRep{}
	e.Rep = rep
	_, err = e.switchAll(makePlans(), make([]uploaded, 2), "r1", DeployGit{}, t.TempDir(), DeployOptions{})
	if err == nil {
		t.Fatal("预期返回切换失败")
	}
	wantBroken := []string{
		"drain@lb:/opt/lb.sh off shop web1 10.0.0.1",
		"wait:5s",
		"switch:web1",
	}
	if !reflect.DeepEqual(events, wantBroken) {
		t.Fatalf("ROLLBACK_FAILED 不应恢复流量：\ngot:  %v\nwant: %v", events, wantBroken)
	}
	if !strings.Contains(rep.text(), "保持摘流状态") {
		t.Fatalf("应明确告警保持摘流状态：%s", rep.text())
	}
}

func TestPlan15HooksOnceStrippedOnPeerTargets(t *testing.T) {
	origSwitch := switchOne
	t.Cleanup(func() { switchOne = origSwitch })

	var mu sync.Mutex
	seenHooks := map[string]proto.Hooks{}
	var order []string
	switchOne = func(_ *Engine, p *targetPlan, u uploaded, id string, _ DeployGit, _ string, _ DeployOptions) (*DeployReport, error) {
		mu.Lock()
		order = append(order, p.t.Name)
		if u.req != nil && len(u.req.Apps) > 0 && u.req.Apps[0].Hooks != nil {
			seenHooks[p.t.Name] = *u.req.Apps[0].Hooks
		}
		mu.Unlock()
		return &DeployReport{Target: p.t.Name, Release: id, Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}}, nil
	}

	mkSpec := func() proto.AppSpec {
		return proto.AppSpec{
			Name: "api",
			Hooks: &proto.Hooks{
				BeforeSwitch: []proto.Hook{
					{Run: "./migrate.sh", Once: true, SecretNames: []string{"DB_PASSWORD"}},
					{Run: "./local-prep.sh"},
				},
				AfterSwitch: []proto.Hook{
					{Run: "./notify-once.sh", Once: true},
				},
			},
		}
	}
	var plans []*targetPlan
	var ups []uploaded
	for _, n := range []string{"web1", "web2", "web3"} {
		sp := mkSpec()
		plans = append(plans, &targetPlan{
			t:     &config.Target{Name: n},
			s:     &session{},
			items: []*item{{app: &config.App{Name: "api"}, spec: sp}},
		})
		ups = append(ups, uploaded{req: &proto.Request{Apps: []proto.AppSpec{mkSpec()}}})
	}
	rep := &logRep{}
	e := &Engine{
		File: &config.File{Project: "shop", Rollout: &config.Rollout{Batch: 3}},
		Rep:  rep,
		Yes:  true,
	}
	if _, err := e.switchAll(plans, ups, "r1", DeployGit{}, t.TempDir(), DeployOptions{}); err != nil {
		t.Fatalf("switchAll 失败：%v", err)
	}
	if len(order) != 3 || order[0] != "web1" {
		t.Fatalf("含 once beforeSwitch 时首台应先单独切换完成再切后续节点：%v", order)
	}
	if len(seenHooks["web1"].BeforeSwitch) != 2 || len(seenHooks["web1"].AfterSwitch) != 1 {
		t.Fatalf("首台 web1 应保留全部钩子：%+v", seenHooks["web1"])
	}
	for _, peer := range []string{"web2", "web3"} {
		h := seenHooks[peer]
		if len(h.BeforeSwitch) != 1 || h.BeforeSwitch[0].Run != "./local-prep.sh" || len(h.AfterSwitch) != 0 {
			t.Fatalf("非首台 %s 应剥离 once 钩子：%+v", peer, h)
		}
	}
	if !strings.Contains(rep.text(), "设了 once: true，已在首台 web1 执行，跳过") {
		t.Fatalf("应记录跳过日志：%s", rep.text())
	}
}

func TestPlan15RenderHooksFields(t *testing.T) {
	y := `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    runAs: svc
apps:
  - name: api
    type: binary
    artifact: {path: api}
    service:
      secrets: [DB_PASSWORD]
    hooks:
      beforeSwitch:
        - run: ./migrate.sh
          once: true
          secrets: [DB_PASSWORD]
      beforeRollback:
        - run: ./pre-rb.sh
          secrets: true
      afterRollback:
        - run: ./post-rb.sh
          optional: true
`
	f, err := config.LoadContent([]byte(y), filepath.Join(t.TempDir(), "ferry.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := Spec(f, f.Targets["prod"], f.Apps[0])
	if err != nil {
		t.Fatal(err)
	}
	if spec.Hooks == nil || len(spec.Hooks.BeforeSwitch) != 1 || !spec.Hooks.BeforeSwitch[0].Once || !reflect.DeepEqual(spec.Hooks.BeforeSwitch[0].SecretNames, []string{"DB_PASSWORD"}) {
		t.Fatalf("beforeSwitch 渲染异常：%+v", spec.Hooks)
	}
	if len(spec.Hooks.BeforeRollback) != 1 || !spec.Hooks.BeforeRollback[0].SecretsAll {
		t.Fatalf("beforeRollback 渲染异常：%+v", spec.Hooks.BeforeRollback)
	}
	if len(spec.Hooks.AfterRollback) != 1 || !spec.Hooks.AfterRollback[0].Optional {
		t.Fatalf("afterRollback 渲染异常：%+v", spec.Hooks.AfterRollback)
	}
}
