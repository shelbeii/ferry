package engine

import (
	"sync"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
)

type captureMultiRep struct {
	logRep
	mu       sync.Mutex
	emitted  []map[string]any
	progress []struct {
		label       string
		done, total int64
	}
}

func (r *captureMultiRep) Emit(kind string, fields map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := map[string]any{"kind": kind}
	for k, v := range fields {
		cp[k] = v
	}
	r.emitted = append(r.emitted, cp)
}

func (r *captureMultiRep) Progress(label string, done, total int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.progress = append(r.progress, struct {
		label       string
		done, total int64
	}{label, done, total})
}

func TestMergedProgressLabelPassthroughAndSharedRevertFinish(t *testing.T) {
	// 1. 单目标 mergedProgress 应透传原始 label，多目标保持 "N 台服务器"。
	rep1 := &captureMultiRep{}
	m1 := &mergedProgress{rep: rep1, done: []int64{0}, total: []int64{0}}
	m1.set(0, "上传 api.jar", 50, 100)
	if len(rep1.progress) != 1 || rep1.progress[0].label != "上传 api.jar" {
		t.Fatalf("单目标应透传 label：%+v", rep1.progress)
	}

	rep2 := &captureMultiRep{}
	m2 := &mergedProgress{rep: rep2, done: make([]int64, 2), total: make([]int64, 2)}
	m2.set(0, "上传 api.jar", 50, 100)
	if len(rep2.progress) != 1 || rep2.progress[0].label != "2 台服务器" {
		t.Fatalf("多目标应汇总为 '2 台服务器'：%+v", rep2.progress)
	}

	// 2. revertSwitchedWithMulti 在多机并发回滚时共享同一个 mergedProgress，只在 wg.Wait() 后 finish 一次。
	oldRevert := revertOne
	t.Cleanup(func() { revertOne = oldRevert })
	revertOne = func(_ *Engine, p *targetPlan, r *DeployReport, rep Reporter) []string {
		rep.Progress("回滚 "+p.t.Name, 50, 100)
		time.Sleep(15 * time.Millisecond)
		rep.Info("已完成回滚")
		r.Apps[0].Result = "REVERTED"
		return nil
	}

	rep := &captureMultiRep{}
	e := &Engine{Rep: rep, File: &config.File{Project: "shop"}}
	plans := []*targetPlan{
		{t: &config.Target{Name: "node-a"}, s: &session{e: e}},
		{t: &config.Target{Name: "node-b"}, s: &session{e: e}},
	}
	reports := []*DeployReport{
		{Target: "node-a", Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}},
		{Target: "node-b", Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}},
	}
	e.revertSwitchedWithMulti(plans, true, []int{0, 1}, reports, nil)

	finishes := 0
	for _, p := range rep.progress {
		if p.label == "" && p.done == p.total {
			finishes++
		}
	}
	if finishes != 1 {
		t.Fatalf("多机并发回滚应只调用一次 finish()，实际 %d 次：%+v", finishes, rep.progress)
	}
	seenTargets := map[string]bool{}
	for _, ev := range rep.emitted {
		if ev["kind"] == "info" {
			if tgt, ok := ev["target"].(string); ok {
				seenTargets[tgt] = true
			}
		}
	}
	if !seenTargets["node-a"] || !seenTargets["node-b"] {
		t.Fatalf("多机回滚日志缺少结构化 target 归属：%v", seenTargets)
	}
}
