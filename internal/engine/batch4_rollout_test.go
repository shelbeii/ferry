package engine

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
)

type seqAskRep struct {
	*logRep
	answers []bool
}

func (r *seqAskRep) Ask(q string) (bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := len(r.asked)
	r.asked = append(r.asked, q)
	if idx < len(r.answers) {
		return r.answers[idx], true
	}
	return false, true
}

// R01: 灰度批次（canary=2，共 3 台）出现 1 台失败 + 1 台成功且配置 onFailure=continue 时，
// 应先对健康灰度节点执行完整观察期检查，再合并为单次明确确认（避免背靠背弹窗两次），拒绝后保留失败上下文并停止。
func TestSwitchAllCanaryPartialFailureContinueStillRunsCanaryGate(t *testing.T) {
	origTick := observeTick
	observeTick = 5 * time.Millisecond
	t.Cleanup(func() { observeTick = origTick })

	fleet := &fakeFleet{
		delay: 5 * time.Millisecond,
		fail:  map[string]bool{"b": true},
	}
	fleet.install(t)

	// 仅触发 1 次合并确认：已先观察健康灰度节点 a，并汇总失败节点 b 与已上线节点 a，拒绝（false）。
	base := &logRep{}
	rep := &seqAskRep{logRep: base, answers: []bool{false}}
	e := &Engine{File: &config.File{}, Rep: rep}
	plans := []*targetPlan{
		{t: &config.Target{Name: "a"}},
		{t: &config.Target{Name: "b"}},
		{t: &config.Target{Name: "c"}},
	}
	ups := make([]uploaded, len(plans))
	canary := 2
	obs := 15 * time.Millisecond

	_, err := e.switchAll(plans, ups, "20261224-120000-001aaaa", DeployGit{}, "", DeployOptions{
		Rollout: RolloutOptions{
			Canary:    &canary,
			Observe:   &obs,
			OnFailure: config.OnFailureContinue,
		},
	})
	if !errors.Is(err, errCanaryStopped) {
		t.Fatalf("拒绝放行后应保留 errCanaryStopped，实际：%v", err)
	}
	if !strings.Contains(err.Error(), "b：") {
		t.Fatalf("拒绝放行后也应保留先前的失败上下文 b，实际：%v", err)
	}
	if len(base.asked) != 1 {
		t.Fatalf("部分灰度失败应先观察再合并为 1 次确认，不应背靠背弹窗两次，实际 %d 次：%v", len(base.asked), base.asked)
	}
	if !strings.Contains(base.text(), "观察其余灰度节点 a") {
		t.Fatalf("应对健康灰度节点 a 执行观察期检查，日志：\n%s", base.text())
	}
	for _, s := range fleet.switched {
		if s == "c" {
			t.Fatalf("未放行时绝不应部署剩余节点 c，实际已切换：%v", fleet.switched)
		}
	}
}

// R02: 首台准备失败且仅配置 afterSwitch once: true（无必需 beforeSwitch once）时，
// 仅当后续存活目标确实部署了同一应用时才提示移交，否则明确提示该一次性钩子不会执行；
// 且 prepareOnceHooks 按应用维度去重，绝不误剥离仅在非首台部署的应用的 once: true 钩子。
func TestCheckPreparedRolloutLogsAfterSwitchOnceTransfer(t *testing.T) {
	t.Run("same app transfers to surviving target", func(t *testing.T) {
		rep := &logRep{}
		e := &Engine{File: &config.File{}, Rep: rep}
		hook := &proto.Hooks{AfterSwitch: []proto.Hook{{Run: "notify.sh", Once: true}}}
		plans := []*targetPlan{
			{
				t:      &config.Target{Name: "node-1"},
				failed: errors.New("ssh timeout"),
				items:  []*item{{spec: proto.AppSpec{Name: "api", Hooks: hook}}},
			},
			{
				t:     &config.Target{Name: "node-2"},
				items: []*item{{spec: proto.AppSpec{Name: "api", Hooks: hook}}},
			},
		}
		rp := rolloutPlan{onFailure: config.OnFailureContinue}
		ro := RolloutOptions{OnFailure: config.OnFailureContinue}
		if err := e.checkPreparedRollout(plans, rp, &ro); err != nil {
			t.Fatalf("仅有 afterSwitch once: true 时不应阻断续发：%v", err)
		}
		if !strings.Contains(rep.text(), "改由首个部署该应用的存活目标 node-2 执行") {
			t.Fatalf("缺少 afterSwitch once: true 移交告警日志，实际：\n%s", rep.text())
		}
	})

	t.Run("different app on surviving target does not falsely claim transfer", func(t *testing.T) {
		rep := &logRep{}
		e := &Engine{File: &config.File{}, Rep: rep}
		hook := &proto.Hooks{AfterSwitch: []proto.Hook{{Run: "notify.sh", Once: true}}}
		plans := []*targetPlan{
			{
				t:      &config.Target{Name: "node-1"},
				failed: errors.New("ssh timeout"),
				items:  []*item{{spec: proto.AppSpec{Name: "api", Hooks: hook}}},
			},
			{
				t:     &config.Target{Name: "node-2"},
				items: []*item{{spec: proto.AppSpec{Name: "worker"}}},
			},
		}
		rp := rolloutPlan{onFailure: config.OnFailureContinue}
		ro := RolloutOptions{OnFailure: config.OnFailureContinue}
		if err := e.checkPreparedRollout(plans, rp, &ro); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rep.text(), "本次发布不会执行该钩子") {
			t.Fatalf("其余目标不含该应用时不应误报移交执行，实际：\n%s", rep.text())
		}
	})

	t.Run("prepareOnceHooks deduplicates per app so non-first target exclusive app keeps its once hook", func(t *testing.T) {
		rep := &logRep{}
		e := &Engine{File: &config.File{}, Rep: rep}
		wHook1 := &proto.Hooks{AfterSwitch: []proto.Hook{{Run: "worker-once.sh", Once: true}}}
		wHook2 := &proto.Hooks{AfterSwitch: []proto.Hook{{Run: "worker-once.sh", Once: true}}}
		plans := []*targetPlan{
			{t: &config.Target{Name: "node-1"}, items: []*item{{spec: proto.AppSpec{Name: "web"}}}},
			{t: &config.Target{Name: "node-2"}, items: []*item{{spec: proto.AppSpec{Name: "worker", Hooks: wHook1}}}},
			{t: &config.Target{Name: "node-3"}, items: []*item{{spec: proto.AppSpec{Name: "worker", Hooks: wHook2}}}},
		}
		e.prepareOnceHooks(plans, nil)
		if len(plans[1].items[0].spec.Hooks.AfterSwitch) != 1 {
			t.Fatalf("node-2 是首个部署 worker 的目标，必须保留其 once: true 钩子，实际：%v", plans[1].items[0].spec.Hooks.AfterSwitch)
		}
		if len(plans[2].items[0].spec.Hooks.AfterSwitch) != 0 {
			t.Fatalf("node-3 是第二个部署 worker 的目标，应剥离其 once: true 钩子，实际：%v", plans[2].items[0].spec.Hooks.AfterSwitch)
		}
	})
}
