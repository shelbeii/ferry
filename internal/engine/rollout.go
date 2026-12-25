package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/logmask"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
)

// 一次部署到多台服务器时怎么切换（ferry.yaml 的 rollout，命令行、部署对话框可以覆盖）：
// 分批（同一批同时切换）、先切换几台后暂停确认（可以先观察一会儿）、有一台失败时停下或把这次已经切换的回滚。
// 上传在这之前已经同时做完（uploadAll）；不写 rollout 时和以前一样：一台一台切换，一台失败就停。

// RolloutOptions 这次部署的切换方式；没给的项用 ferry.yaml 的 rollout。
type RolloutOptions struct {
	Parallel  bool           // 全部目标同时切换（等同于 batch = 目标数）
	Batch     int            // 一次切换几台；0 = 用配置
	Canary    *int           // 先切换几台；nil = 用配置
	Observe   *time.Duration // 先切换的观察多久；nil = 用配置
	OnFailure string         // stop | rollback | continue；空 = 用配置
}

// Asker 能在部署中途问用户、等回答的输出（桌面版：弹窗；回答经 ferry serve 的 input 交回）。
// asked 为 false：问不了（没有回答的通道）。
type Asker interface {
	Ask(prompt string) (yes, asked bool)
}

// rolloutPlan 合并后的切换方式。
type rolloutPlan struct {
	batch, canary int
	parallel      bool
	observe       time.Duration
	onFailure     string // stop | rollback | continue
	drain         *config.RolloutDrain
}

func (r rolloutPlan) rollback() bool { return r.onFailure == config.OnFailureRollback }
func (r rolloutPlan) cont() bool     { return r.onFailure == config.OnFailureContinue }

func requireBaselines(plans []*targetPlan) error {
	for _, p := range plans {
		for _, it := range p.items {
			if _, ok := p.before[it.spec.Name]; !ok {
				return fmt.Errorf("%s 未读到 %s 的部署前版本，无法保证多机回滚，停止部署", p.t.Name, it.spec.Name)
			}
		}
	}
	return nil
}

func (r rolloutPlan) effectiveBatch(n int) int {
	if r.parallel && n > 1 {
		return n
	}
	if r.batch < 1 {
		return 1
	}
	return r.batch
}

// RolloutOf 这次的切换方式：选项优先，其次 ferry.yaml 的 rollout，再其次设置（deploy.parallel / deploy.onFailure），都没有 = 一台一台、不暂停、失败就停。
func (e *Engine) rolloutOf(o RolloutOptions) rolloutPlan {
	r := rolloutPlan{batch: 1, onFailure: config.OnFailureStop}
	if e.Settings.Deploy.Parallel {
		r.parallel = true
	}
	if e.Settings.Deploy.OnFailure != "" {
		r.onFailure = e.Settings.Deploy.OnFailure
	}
	if c := e.File.Rollout; c != nil {
		if c.Batch > 0 {
			r.batch = c.Batch
			r.parallel = false
		}
		r.canary = c.Canary
		if c.Observe != nil {
			r.observe = c.Observe.Std()
		}
		if c.OnFailure != "" {
			r.onFailure = c.OnFailure
		}
		r.drain = c.Drain
	}
	if o.Parallel {
		r.parallel = true
	}
	if o.Batch > 0 {
		r.batch = o.Batch
		r.parallel = false
	}
	if o.Canary != nil {
		r.canary = *o.Canary
	}
	if o.Observe != nil {
		r.observe = *o.Observe
	}
	if o.OnFailure != "" {
		r.onFailure = o.OnFailure
	}
	if r.canary <= 0 {
		r.canary, r.observe = 0, 0
	}
	return r
}

// RolloutText 部署到 n 台时的切换方式（给人看；和默认一样时为空）。
func (e *Engine) RolloutText(o RolloutOptions, n int) string { return e.rolloutOf(o).describe(n) }

// RolloutCanary 部署到 n 台时会不会先发几台、暂停确认。
func (e *Engine) RolloutCanary(o RolloutOptions, n int) bool {
	r := e.rolloutOf(o)
	return r.canary > 0 && r.canary < n
}

// CheckRollout 命令行、部署对话框给的切换方式对不对。
func CheckRollout(o RolloutOptions) error {
	switch {
	case o.Batch < 0 || o.Batch > config.RolloutMaxBatch:
		return fmt.Errorf("一次切换几台：写 1～%d", config.RolloutMaxBatch)
	case o.Canary != nil && (*o.Canary < 0 || *o.Canary > config.RolloutMaxBatch):
		return fmt.Errorf("先切换几台：写 0～%d", config.RolloutMaxBatch)
	case o.Observe != nil && (*o.Observe < 0 || *o.Observe > config.RolloutMaxObserve):
		return errors.New("观察多久：写 0～1h，如 2m")
	case o.OnFailure != "" && o.OnFailure != config.OnFailureStop && o.OnFailure != config.OnFailureRollback && o.OnFailure != config.OnFailureContinue:
		return fmt.Errorf("失败时：写 stop、rollback 或 continue（当前 %q）", o.OnFailure)
	}
	return nil
}

// describe 给人看的切换方式（n 台）；和默认（一台一台、失败就停）一样时为空。
func (r rolloutPlan) describe(n int) string {
	var parts []string
	hasCanary := r.canary > 0 && r.canary < n
	if hasCanary {
		s := fmt.Sprintf("先切换 %d 台", r.canary)
		if r.observe > 0 {
			s += "，观察 " + humanDuration(r.observe)
		}
		parts = append(parts, s+"，确认后再部署其余的")
	}
	b := r.effectiveBatch(n)
	switch {
	case n > 1 && r.parallel && hasCanary:
		parts = append(parts, "其余全部同时切换")
	case n > 1 && (r.parallel || (!hasCanary && b >= n)):
		parts = append(parts, fmt.Sprintf("全部 %d 台同时切换", n))
	case b > 1:
		parts = append(parts, fmt.Sprintf("每次 %d 台同时切换", b))
	}
	switch r.onFailure {
	case config.OnFailureRollback:
		parts = append(parts, "有一台失败时把这次已经切换的回滚到部署前的版本")
	case config.OnFailureContinue:
		parts = append(parts, "普通节点失败后继续，灰度异常须确认，必需的一次性前置任务未确认成功时停止")
	}
	if r.drain != nil {
		parts = append(parts, r.drain.Summary("当前切换的目标"))
	}
	return strings.Join(parts, "；")
}

// splitBatches n 台分批：先 canary 台（>0 且少于 n 时单独一批），其余每批 batch 台。
func splitBatches(n, canary, batch int) [][]int {
	if batch < 1 {
		batch = 1
	}
	var out [][]int
	i := 0
	if canary > 0 && canary < n {
		b := make([]int, canary)
		for j := range b {
			b[j] = j
		}
		out = append(out, b)
		i = canary
	}
	for i < n {
		end := min(i+batch, n)
		b := make([]int, 0, end-i)
		for j := i; j < end; j++ {
			b = append(b, j)
		}
		out = append(out, b)
		i = end
	}
	return out
}

func humanDuration(d time.Duration) string {
	switch {
	case d%time.Second != 0:
		return fmt.Sprintf("%g 秒", d.Seconds())
	case d >= time.Minute && d%time.Minute == 0:
		return fmt.Sprintf("%d 分钟", int(d/time.Minute))
	case d >= time.Minute:
		return fmt.Sprintf("%d 分 %d 秒", int(d/time.Minute), int(d%time.Minute/time.Second))
	}
	return fmt.Sprintf("%d 秒", int(d/time.Second))
}

// errCanaryStopped 先发的上线后用户选了不继续。
var errCanaryStopped = errors.New("先发的已上线，没有继续部署其余的")

// 预检或上传失败后，不把首台任务或首批名额悄悄转给下一台。
func (e *Engine) checkPreparedRollout(plans []*targetPlan, rp rolloutPlan, o *RolloutOptions) error {
	if len(plans) < 2 || !rp.cont() {
		return nil
	}
	if plans[0].failed != nil {
		required, err := requiredOnceApps(plans, nil)
		if err != nil {
			return err
		}
		if len(required) > 0 {
			return fmt.Errorf("首台 %s 的一次性前置任务未执行，停止后续发布：%w", plans[0].t.Name, plans[0].failed)
		}
		if onceApps := transferableOnceApps(plans[0]); len(onceApps) > 0 {
			for _, app := range onceApps {
				receiver := ""
				for _, next := range plans[1:] {
					if next.failed == nil && planHasApp(next, app.name) {
						receiver = next.t.Name
						break
					}
				}
				if receiver != "" {
					e.Rep.Warn("首台 %s 准备失败，应用 %s 的 %s 一次性钩子（once: true）将改由首个部署该应用的存活目标 %s 执行", plans[0].t.Name, app.name, app.phases, receiver)
				} else {
					e.Rep.Warn("首台 %s 准备失败，应用 %s 的 %s 一次性钩子（once: true）在其余存活目标上不存在，本次发布不会执行该钩子", plans[0].t.Name, app.name, app.phases)
				}
			}
		}
	}
	if rp.canary <= 0 || rp.canary >= len(plans) {
		return nil
	}
	var failed, left []string
	for i, p := range plans {
		if p.failed == nil {
			left = append(left, p.t.Name)
		} else if i < rp.canary {
			failed = append(failed, p.t.Name)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	cause := fmt.Errorf("灰度节点 %s 准备失败", strings.Join(failed, "、"))
	if !e.allowFailedCanary(cause, left) {
		return cause
	}
	remaining := rp.canary - len(failed)
	o.Canary = &remaining
	return nil
}

// switchAll 按切换方式把已上传的切换上线。reports 按目标的顺序（没切换的不在里面）。
func (e *Engine) switchAll(plans []*targetPlan, ups []uploaded, id string, git DeployGit, tmp string, o DeployOptions) ([]*DeployReport, error) {
	return e.switchAllWithMulti(plans, len(plans) > 1, ups, id, git, tmp, o)
}

func (e *Engine) switchAllWithMulti(plans []*targetPlan, multiTarget bool, ups []uploaded, id string, git DeployGit, tmp string, o DeployOptions) ([]*DeployReport, error) {
	rp := e.rolloutOf(o.Rollout)
	n := len(plans)
	if n == 0 {
		return nil, nil
	}
	batches := [][]int{{0}}
	canaryBatchIdx := -1
	var required []string
	if n > 1 {
		var err error
		required, err = requiredOnceApps(plans, ups)
		if err != nil {
			e.dropStages(plans, ups)
			return nil, err
		}
		batches = splitBatches(n, rp.canary, rp.effectiveBatch(n))
		if rp.canary > 0 && rp.canary < n {
			canaryBatchIdx = 0
		}
		if e.prepareOnceHooks(plans, ups) && len(batches[0]) > 1 {
			first := batches[0][0]
			restFirst := append([]int(nil), batches[0][1:]...)
			batches = append([][]int{{first}, restFirst}, batches[1:]...)
			if canaryBatchIdx == 0 {
				canaryBatchIdx = 1
			}
		}
		if d := rp.describe(n); d != "" {
			e.Rep.Info("切换方式：%s", d)
		}
	}
	reports := make([]*DeployReport, n)
	errs := make([]error, n)
	collect := func() []*DeployReport {
		var out []*DeployReport
		for _, r := range reports {
			if r != nil {
				out = append(out, r)
			}
		}
		return out
	}
	var tried []int // 已经切换过（成功或失败）的
	var allFailed []string
	var firstAllErr error
	for bi, b := range batches {
		e.switchBatch(plans, multiTarget, ups, b, id, git, tmp, o, rp.drain, reports, errs)
		tried = append(tried, b...)
		var onceErr error
		if bi == 0 && len(required) > 0 {
			onceErr = e.confirmOnce(plans[0], id, required, reports[0])
			if onceErr != nil {
				errs[0] = errors.Join(onceErr, errs[0])
				e.emitTargetState(plans[0].t.Name, "failed", errs[0].Error())
			}
		}
		var failed []string
		var first error
		canceled := false
		for _, i := range b {
			if errs[i] != nil {
				if shouldAbortContinue(errs[i]) {
					canceled = true
				}
				failed = append(failed, plans[i].t.Name)
				if first == nil {
					first = fmt.Errorf("%s：%w", plans[i].t.Name, errs[i])
				}
				if reports[i] == nil {
					reports[i] = &DeployReport{Target: plans[i].t.Name, Release: id}
				}
				reports[i].Error = errs[i].Error()
			}
		}
		var stop error
		head := strings.Join(failed, "、") + " 失败"
		batchErr := first
		if len(failed) > 1 && first != nil {
			batchErr = fmt.Errorf("%s（%w）", head, first)
		}
		isCanaryGate := bi == canaryBatchIdx && bi < len(batches)-1
		if isCanaryGate {
			left := rest(plans, batches[bi+1:])
			var canaryOK []int
			for _, idx := range tried {
				if errs[idx] == nil {
					canaryOK = append(canaryOK, idx)
				}
			}
			if first != nil {
				if !rp.cont() || canceled || onceErr != nil || e.ctx().Err() != nil {
					stop = batchErr
				} else if len(canaryOK) == 0 {
					// 全部灰度节点均失败：由操作者一次性二次确认是否继续后续批次
					if e.allowFailedCanary(batchErr, left) {
						allFailed = append(allFailed, failed...)
						if firstAllErr == nil {
							firstAllErr = batchErr
						}
						e.Rep.Warn("%s，按配置忽略失败，继续部署其余服务器：%s", head, strings.Join(left, "、"))
					} else {
						stop = batchErr
					}
				} else {
					// 部分灰度节点失败但仍有健康灰度节点：先观察健康灰度节点，再合并为单次明确确认，避免背靠背弹窗两次。
					allFailed = append(allFailed, failed...)
					if firstAllErr == nil {
						firstAllErr = batchErr
					}
					obsFailed, obsErr, obsNote, surviving := e.observeCanaryResilient(plans, canaryOK, rp.observe, reports, errs, id)
					for _, fi := range obsFailed {
						failed = append(failed, plans[fi].t.Name)
						allFailed = append(allFailed, plans[fi].t.Name)
					}
					if errors.Is(obsErr, ErrCanceled) {
						stop = ErrCanceled
					} else {
						var summary string
						if len(surviving) > 0 {
							var okNames []string
							for _, si := range surviving {
								okNames = append(okNames, plans[si].t.Name)
							}
							summary = fmt.Sprintf("灰度部分失败（%s）；其余灰度节点 %s 已上线%s", strings.Join(failed, "、"), strings.Join(okNames, "、"), obsNote)
						} else {
							summary = fmt.Sprintf("灰度节点全部异常（%s）", strings.Join(failed, "、"))
						}
						cause := fmt.Errorf("%s（%w）", summary, firstAllErr)
						if e.allowFailedCanary(cause, left) {
							e.Rep.Warn("%s，已确认继续部署其余服务器：%s", summary, strings.Join(left, "、"))
						} else {
							stop = errors.Join(firstAllErr, errCanaryStopped)
							head = summary
						}
					}
				}
			} else if len(canaryOK) > 0 {
				// 全部灰度节点切换成功：若开启 onFailure=continue，对所有灰度节点完整观察后再合并为单次确认；
				// 否则沿用严格模式 canaryGate（任意节点观察期异常立即停止）。
				if rp.cont() {
					obsFailed, obsErr, obsNote, surviving := e.observeCanaryResilient(plans, canaryOK, rp.observe, reports, errs, id)
					if errors.Is(obsErr, ErrCanceled) {
						stop = ErrCanceled
					} else if len(obsFailed) > 0 {
						var degNames []string
						var firstObsErr error
						for _, fi := range obsFailed {
							degNames = append(degNames, plans[fi].t.Name)
							allFailed = append(allFailed, plans[fi].t.Name)
							if firstObsErr == nil {
								firstObsErr = errs[fi]
							}
						}
						if firstAllErr == nil {
							firstAllErr = firstObsErr
						}
						cause := firstObsErr
						if len(obsFailed) > 1 {
							cause = fmt.Errorf("%s 观察期间出了问题（%w）", strings.Join(degNames, "、"), firstObsErr)
						}
						if e.allowFailedCanary(cause, left) {
							e.Rep.Warn("%v，已确认继续部署：%s", cause, strings.Join(left, "、"))
						} else {
							stop = cause
							head = "先发的之后停下了"
						}
					} else {
						// 全部灰度节点观察均健康，执行常规放行确认
						var okNames []string
						for _, si := range surviving {
							okNames = append(okNames, plans[si].t.Name)
						}
						if err := e.confirmHealthyCanary(strings.Join(okNames, "、"), obsNote, left); err != nil {
							stop = err
							head = "先发的之后停下了"
						}
					}
				} else if failedIdx, err := e.canaryGate(plans, canaryOK, left, rp, id); err != nil {
					if failedIdx >= 0 {
						if reports[failedIdx] == nil {
							reports[failedIdx] = &DeployReport{Target: plans[failedIdx].t.Name, Release: id}
						}
						reports[failedIdx].Error = err.Error()
						errs[failedIdx] = err
						e.emitTargetState(plans[failedIdx].t.Name, "failed", err.Error())
					}
					stop, head = err, "先发的之后停下了"
				}
			}
		} else if first != nil {
			if rp.cont() && !canceled && onceErr == nil && e.ctx().Err() == nil &&
				(bi > canaryBatchIdx || e.allowFailedCanary(batchErr, rest(plans, batches[bi+1:]))) {
				allFailed = append(allFailed, failed...)
				if firstAllErr == nil {
					firstAllErr = batchErr
				}
				if left := rest(plans, batches[bi+1:]); len(left) > 0 {
					e.Rep.Warn("%s，按配置忽略失败，继续部署其余服务器：%s", head, strings.Join(left, "、"))
				}
			} else {
				stop = batchErr
			}
		}
		if stop == nil {
			continue
		}
		if left := rest(plans, batches[bi+1:]); len(left) > 0 {
			e.Rep.Error("%s，未部署：%s", head, strings.Join(left, "、"))
			for _, nb := range batches[bi+1:] {
				for _, i := range nb {
					e.emitTargetState(plans[i].t.Name, "skipped", "前面失败已停止")
					e.dropStages(plans[i:i+1], ups[i:i+1])
				}
			}
		}
		if rp.rollback() && n > 1 {
			e.revertSwitchedWithMulti(plans, multiTarget, tried, reports, rp.drain)
		}
		return collect(), stop
	}
	if len(allFailed) > 0 {
		if len(allFailed) == 1 {
			return collect(), firstAllErr
		}
		return collect(), fmt.Errorf("%s 失败（%w）", strings.Join(allFailed, "、"), firstAllErr)
	}
	return collect(), nil
}

// rest 这几批的服务器名。
func rest(plans []*targetPlan, batches [][]int) []string {
	var out []string
	for _, b := range batches {
		for _, i := range b {
			out = append(out, plans[i].t.Name)
		}
	}
	return out
}

// switchBatch 同一批同时切换（单目标部署照常输出；多目标部署即使本批仅 1 台也必须带上结构化服务器归属）。
func (e *Engine) switchBatch(plans []*targetPlan, multiTarget bool, ups []uploaded, b []int, id string, git DeployGit, tmp string, o DeployOptions, drain *config.RolloutDrain, reports []*DeployReport, errs []error) {
	if len(b) == 1 {
		i := b[0]
		ec := e
		if multiTarget || len(plans) > 1 {
			cp := *e
			prog := &mergedProgress{rep: e.Rep, done: []int64{0}, total: []int64{0}}
			defer prog.finish()
			cp.Rep = &targetReporter{Reporter: e.Rep, target: plans[i].t.Name, prog: prog}
			ec = &cp
			defer plans[i].s.useEngine(&cp)()
		}
		ec.emitTargetState(plans[i].t.Name, "switching", "切换上线")
		reports[i], errs[i] = ec.switchTargetWithDrain(plans[i], ups[i], id, git, filepath.Join(tmp, plans[i].t.Name), o, drain)
		if errs[i] != nil {
			ec.emitTargetState(plans[i].t.Name, "failed", errs[i].Error())
		} else {
			ec.emitTargetState(plans[i].t.Name, "ok", "部署成功")
		}
		return
	}
	names := make([]string, len(b))
	for k, i := range b {
		names[k] = plans[i].t.Name
	}
	e.Rep.Step("同时切换 %s", strings.Join(names, "、"))
	prog := &mergedProgress{rep: e.Rep, done: make([]int64, len(b)), total: make([]int64, len(b))}
	var wg sync.WaitGroup
	for k, i := range b {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer safe.Recover("切换 "+plans[i].t.Name, &errs[i])
			ec := *e
			ec.Rep = &targetReporter{Reporter: e.Rep, target: plans[i].t.Name, prog: prog, i: k}
			defer plans[i].s.useEngine(&ec)()
			ec.emitTargetState(plans[i].t.Name, "switching", "切换上线")
			reports[i], errs[i] = ec.switchTargetWithDrain(plans[i], ups[i], id, git, filepath.Join(tmp, plans[i].t.Name), o, drain)
			if errs[i] != nil {
				ec.emitTargetState(plans[i].t.Name, "failed", errs[i].Error())
			} else {
				ec.emitTargetState(plans[i].t.Name, "ok", "部署成功")
			}
		}()
	}
	wg.Wait()
	prog.finish()
}

// 只有首台包含对应的必需钩子，后续节点才能省略它。目标允许的应用可能不同。
func requiredOnceApps(plans []*targetPlan, ups []uploaded) ([]string, error) {
	var required []string
	leader := map[string]bool{}
	for i, p := range plans {
		var specs []proto.AppSpec
		if i < len(ups) && ups[i].req != nil {
			specs = ups[i].req.Apps
		} else {
			for _, it := range p.items {
				specs = append(specs, it.spec)
			}
		}
		for _, sp := range specs {
			if sp.Hooks == nil {
				continue
			}
			for _, h := range sp.Hooks.BeforeSwitch {
				if !h.Once || h.Optional {
					continue
				}
				if i == 0 {
					leader[sp.Name] = true
					required = append(required, sp.Name)
				} else if !leader[sp.Name] {
					return nil, fmt.Errorf("%s 的一次性前置任务不在首台 %s，未开始切换", sp.Name, plans[0].t.Name)
				}
				break
			}
		}
	}
	return required, nil
}

// 按发布 ID 核对首台结果。丢失回执时只读历史，不重试可能有副作用的钩子。
func (e *Engine) confirmOnce(p *targetPlan, id string, required []string, r *DeployReport) error {
	states := map[string]string{}
	if r != nil && r.Release == id && r.Target == p.t.Name {
		for _, app := range r.Apps {
			if app.Result == "SKIPPED" {
				states[app.App] = "not-started"
			} else if app.Release == id {
				states[app.App] = app.BeforeOnce
			}
		}
	}
	// 原部署连接可能已经断开。HistoryPage 单独建立只读连接。
	var missing []string
	for _, name := range required {
		if states[name] == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 && e.ctx().Err() == nil && e.File != nil && e.File.Targets[p.t.Name] != nil {
		ctx, cancel := context.WithTimeout(e.ctx(), 15*time.Second)
		defer cancel()
		ec := *e
		ec.Ctx = ctx
		page, err := onceHistory(&ec, p.t.Name, missing, proto.HistoryQuery{Action: []string{"deploy"}, Text: id, Limit: len(missing)})
		if err == nil && page != nil {
			for _, h := range page.Items {
				if h.Release == id && h.Action == "deploy" && states[h.App] == "" {
					states[h.App] = h.BeforeOnce
				}
			}
		}
	}
	for _, name := range required {
		switch states[name] {
		case "completed":
			e.Rep.Info("%s 的一次性前置任务已在 %s 完成（%s）", name, p.t.Name, id)
		case "failed":
			return fmt.Errorf("%s 一次性前置任务失败，停止后续发布", name)
		case "not-started":
			return fmt.Errorf("%s 一次性前置任务未开始，停止后续发布", name)
		default:
			return fmt.Errorf("%s 一次性前置任务结果未知，请核实 %s 的版本 %s，未自动重试", name, p.t.Name, id)
		}
	}
	return nil
}

// prepareOnceHooks 按应用维度去重 once: true 钩子：
// 每个应用首个包含该钩子的存活目标保留执行，后续部署同一应用的目标剥离并记录归属，
// 避免不同目标部署不同应用时误剥离非首台独占应用的 once: true 钩子。
func (e *Engine) prepareOnceHooks(plans []*targetPlan, ups []uploaded) bool {
	if len(plans) <= 1 {
		return false
	}
	ownerBefore := map[string]string{}
	ownerAfter := map[string]string{}
	firstHasBefore := false

	hasOnceBefore := func(h *proto.Hooks) bool {
		if h == nil {
			return false
		}
		for _, item := range h.BeforeSwitch {
			if item.Once {
				return true
			}
		}
		return false
	}
	hasOnceAfter := func(h *proto.Hooks) bool {
		if h == nil {
			return false
		}
		for _, item := range h.AfterSwitch {
			if item.Once {
				return true
			}
		}
		return false
	}
	stripPhaseOnce := func(h *proto.Hooks, dropBefore, dropAfter bool) (*proto.Hooks, int, int) {
		if h == nil || (!dropBefore && !dropAfter) {
			return h, 0, 0
		}
		cp := *h
		var sb, sa int
		if dropBefore && len(h.BeforeSwitch) > 0 {
			keep := make([]proto.Hook, 0, len(h.BeforeSwitch))
			for _, item := range h.BeforeSwitch {
				if item.Once {
					sb++
					continue
				}
				keep = append(keep, item)
			}
			cp.BeforeSwitch = keep
		}
		if dropAfter && len(h.AfterSwitch) > 0 {
			keep := make([]proto.Hook, 0, len(h.AfterSwitch))
			for _, item := range h.AfterSwitch {
				if item.Once {
					sa++
					continue
				}
				keep = append(keep, item)
			}
			cp.AfterSwitch = keep
		}
		return &cp, sb, sa
	}

	for i := 0; i < len(plans); i++ {
		targetName := plans[i].t.Name
		logged := map[string]bool{}
		logSkip := func(app, phase, owner string) {
			k := app + ":" + phase
			if logged[k] {
				return
			}
			logged[k] = true
			e.Rep.Info("%s：%s 的 %s 钩子设了 once: true，计划仅在 %s 执行", targetName, app, phase, owner)
		}
		appDropBefore := map[string]bool{}
		appDropAfter := map[string]bool{}
		inspectApp := func(appName string, h *proto.Hooks) {
			if hasOnceBefore(h) {
				if owner, ok := ownerBefore[appName]; ok && owner != targetName {
					appDropBefore[appName] = true
				} else if !ok {
					ownerBefore[appName] = targetName
					if i == 0 {
						firstHasBefore = true
					}
				}
			}
			if hasOnceAfter(h) {
				if owner, ok := ownerAfter[appName]; ok && owner != targetName {
					appDropAfter[appName] = true
				} else if !ok {
					ownerAfter[appName] = targetName
				}
			}
		}
		for _, it := range plans[i].items {
			if it != nil {
				inspectApp(it.spec.Name, it.spec.Hooks)
			}
		}
		if i < len(ups) && ups[i].req != nil {
			for k := range ups[i].req.Apps {
				sp := &ups[i].req.Apps[k]
				inspectApp(sp.Name, sp.Hooks)
			}
		}
		for _, it := range plans[i].items {
			if it == nil || it.spec.Hooks == nil {
				continue
			}
			h, sb, sa := stripPhaseOnce(it.spec.Hooks, appDropBefore[it.spec.Name], appDropAfter[it.spec.Name])
			it.spec.Hooks = h
			if sb > 0 {
				logSkip(it.spec.Name, "beforeSwitch", ownerBefore[it.spec.Name])
			}
			if sa > 0 {
				logSkip(it.spec.Name, "afterSwitch", ownerAfter[it.spec.Name])
			}
		}
		if i < len(ups) && ups[i].req != nil {
			for k := range ups[i].req.Apps {
				sp := &ups[i].req.Apps[k]
				if sp.Hooks == nil {
					continue
				}
				h, sb, sa := stripPhaseOnce(sp.Hooks, appDropBefore[sp.Name], appDropAfter[sp.Name])
				sp.Hooks = h
				if sb > 0 {
					logSkip(sp.Name, "beforeSwitch", ownerBefore[sp.Name])
				}
				if sa > 0 {
					logSkip(sp.Name, "afterSwitch", ownerAfter[sp.Name])
				}
			}
		}
	}
	return firstHasBefore
}

type transferableOnceApp struct {
	name   string
	phases string
}

func transferableOnceApps(p *targetPlan) []transferableOnceApp {
	if p == nil {
		return nil
	}
	var out []transferableOnceApp
	for _, it := range p.items {
		if it == nil || it.spec.Hooks == nil {
			continue
		}
		var phases []string
		for _, h := range it.spec.Hooks.BeforeSwitch {
			if h.Once && h.Optional {
				phases = append(phases, "beforeSwitch(optional)")
				break
			}
		}
		for _, h := range it.spec.Hooks.AfterSwitch {
			if h.Once {
				phases = append(phases, "afterSwitch")
				break
			}
		}
		if len(phases) > 0 {
			out = append(out, transferableOnceApp{name: it.spec.Name, phases: strings.Join(phases, " / ")})
		}
	}
	return out
}

func planHasApp(p *targetPlan, appName string) bool {
	if p == nil {
		return false
	}
	for _, it := range p.items {
		if it != nil && it.spec.Name == appName {
			return true
		}
	}
	return false
}

func stripOnceHooks(in *proto.Hooks) (*proto.Hooks, int, int) {
	if in == nil {
		return nil, 0, 0
	}
	filter := func(hs []proto.Hook) ([]proto.Hook, int) {
		var out []proto.Hook
		removed := 0
		for _, h := range hs {
			if h.Once {
				removed++
				continue
			}
			out = append(out, h)
		}
		return out, removed
	}
	bs, sb := filter(in.BeforeSwitch)
	as, sa := filter(in.AfterSwitch)
	if sb == 0 && sa == 0 {
		return in, 0, 0
	}
	cp := *in
	cp.BeforeSwitch = bs
	cp.AfterSwitch = as
	return &cp, sb, sa
}

// expandDrainCmd 展开 rollout.drain 命令中的 ${target.name}、${target.host}、${project} 以及配置变量 / ${env:...}。
func expandDrainCmd(f *config.File, tmpl string, t *config.Target) (string, error) {
	project := ""
	var layers []map[string]string
	if f != nil {
		project = f.Project
		layers = f.VarLayers(t.Vars)
	} else if t != nil && len(t.Vars) > 0 {
		layers = []map[string]string{t.Vars}
	}
	sc := &config.Scope{
		Builtins: map[string]string{
			"target.name": t.Name,
			"target.host": t.Host,
			"target":      t.Name,
			"host":        t.Host,
			"project":     project,
			"root":        t.Root,
		},
		Layers: layers,
	}
	cmd, err := sc.Expand(tmpl)
	if err != nil {
		// 未闭合、过深等语法错误可能引用整段模板，只保留安全的定位信息。
		var missing *config.UnsetEnvVarError
		var undef *config.UndefinedVarError
		if errors.As(err, &missing) || errors.As(err, &undef) {
			return "", err
		}
		return "", errors.New("流量命令变量展开失败，请检查变量引用和括号")
	}
	return cmd, nil
}

func (e *Engine) commandMask(t *config.Target, cmd string) *logmask.Mask {
	var vars map[string]string
	if t != nil {
		vars = t.Vars
	}
	layers := []map[string]string{vars}
	if e.File != nil {
		layers = e.File.VarLayers(vars)
	}
	return logmask.New(cmd, os.Environ(), layers...)
}

// 所有摘流、恢复和补偿路径在构造报告、通知及重试信息前经过同一出口。
func runDrain(e *Engine, host string, p *targetPlan, cmd string, timeout time.Duration) error {
	if err := drainExec(e, host, p, cmd, timeout); err != nil {
		return e.commandMask(p.t, cmd).Error(err)
	}
	return nil
}

func (e *Engine) switchTargetWithDrain(p *targetPlan, u uploaded, id string, git DeployGit, tmp string, o DeployOptions, drain *config.RolloutDrain) (*DeployReport, error) {
	if drain == nil {
		return switchOne(e, p, u, id, git, tmp, o)
	}
	afterCmd := ""
	if strings.TrimSpace(drain.After) != "" {
		var err error
		if afterCmd, err = expandDrainCmd(e.File, drain.After, p.t); err != nil {
			return nil, fmt.Errorf("rollout.drain.after：%w", err)
		}
	}
	drained := false
	if strings.TrimSpace(drain.Before) != "" {
		beforeCmd, err := expandDrainCmd(e.File, drain.Before, p.t)
		if err != nil {
			return nil, fmt.Errorf("rollout.drain.before：%w", err)
		}
		e.Rep.Info("摘除 %s 流量", p.t.Name)
		if err := runDrain(e, drain.Host, p, beforeCmd, drain.TimeoutOr()); err != nil {
			return &DeployReport{Target: p.t.Name, Release: id, Traffic: "unknown"}, fmt.Errorf("摘流失败（未切换）：%w", err)
		}
		drained = true
		if w := drain.WaitOr(); w > 0 {
			e.Rep.Info("等待 %s 连接排空（%s）…", p.t.Name, humanDuration(w))
			if err := drainWait(e, w); err != nil {
				r := &DeployReport{Target: p.t.Name, Release: id, Traffic: "drained"}
				if afterCmd != "" {
					// 操作尚未开始。补偿不能复用已经取消的上下文，也不能无限等待。
					ec := *e
					ctx, cancel := context.WithTimeout(context.WithoutCancel(e.ctx()), drain.TimeoutOr())
					defer cancel()
					ec.Ctx = ctx
					defer p.s.useEngine(&ec)()
					if checkErr := ec.confirmTargetVersions(p, p.before); checkErr != nil {
						e.Rep.Warn("排空取消，%s 保持摘流（%v），核实后请手动恢复流量", p.t.Name, checkErr)
					} else if aerr := runDrain(&ec, drain.Host, p, afterCmd, drain.TimeoutOr()); aerr != nil {
						r.Traffic = "unknown"
						e.Rep.Warn("恢复 %s 流量失败（请手动检查负载均衡）：%v", p.t.Name, aerr)
					} else {
						r.Traffic = "restored"
					}
				}
				return r, err
			}
		}
	}

	rep, err := switchOne(e, p, u, id, git, tmp, o)
	if rep == nil && drained {
		rep = &DeployReport{Target: p.t.Name, Release: id}
	}
	if drained {
		rep.Traffic = "drained"
	}
	if afterCmd == "" {
		return rep, err
	}
	if err != nil && !drained {
		return rep, err
	}
	expected, checkErr := drainVersions(p, rep, id, err != nil, o.NoRollback)
	if checkErr == nil {
		checkErr = e.confirmTargetVersions(p, expected)
	}
	if checkErr != nil {
		e.Rep.Warn("%s 状态未确认，保持摘流状态（%v）。核实版本和健康后请手动恢复流量", p.t.Name, checkErr)
		return rep, errors.Join(err, fmt.Errorf("未恢复流量：%w", checkErr))
	}
	e.Rep.Info("已确认版本及健康状态，恢复 %s 流量", p.t.Name)
	if aerr := runDrain(e, drain.Host, p, afterCmd, drain.TimeoutOr()); aerr != nil {
		rep.Traffic = "unknown"
		return rep, errors.Join(err, fmt.Errorf("恢复流量失败：%w", aerr))
	}
	rep.Traffic = "restored"
	return rep, err
}

// 只有完整、可解释的切换报告才允许进入健康复核。缺少旧版本时不能把首发失败当作回滚。
func drainVersions(p *targetPlan, r *DeployReport, id string, failed, noRollback bool) (map[string]string, error) {
	if r == nil || len(r.Apps) == 0 || len(r.Apps) != len(p.items) || (failed && noRollback) {
		return nil, errors.New("切换结果未知或没有回滚")
	}
	expected := make(map[string]string, len(r.Apps))
	rolledBack := false
	for _, app := range r.Apps {
		if _, ok := expected[app.App]; ok {
			return nil, fmt.Errorf("%s 的切换结果重复", app.App)
		}
		switch app.Result {
		case "OK":
			if id == "" || (app.Release != "" && app.Release != id) {
				return nil, fmt.Errorf("%s 新版本不符", app.App)
			}
			expected[app.App] = id
		case "ROLLED_BACK", "REVERTED", "SKIPPED":
			if !failed {
				return nil, fmt.Errorf("%s 未确认上线", app.App)
			}
			expected[app.App] = p.before[app.App]
			rolledBack = rolledBack || app.Result != "SKIPPED"
		default:
			return nil, fmt.Errorf("%s 切换结果为 %q", app.App, app.Result)
		}
	}
	if failed && !rolledBack {
		return nil, errors.New("未确认回滚结果")
	}
	return expected, nil
}

func (e *Engine) confirmTargetVersions(p *targetPlan, expected map[string]string) error {
	if len(p.items) == 0 {
		return errors.New("没有可核对的应用")
	}
	specs := make([]proto.AppSpec, 0, len(p.items))
	for _, it := range p.items {
		if expected[it.spec.Name] == "" {
			return fmt.Errorf("%s 没有可核对的版本", it.spec.Name)
		}
		specs = append(specs, it.spec)
	}
	checkOnce := func() (retryable bool, err error) {
		st, err := drainStatus(p, specs)
		if err != nil {
			return false, fmt.Errorf("读取状态失败：%w", err)
		}
		byName := make(map[string]proto.AppStatus, len(st))
		for _, a := range st {
			if _, ok := byName[a.Name]; ok {
				return false, fmt.Errorf("%s 的状态重复", a.Name)
			}
			byName[a.Name] = a
		}
		var retryErr error
		for _, sp := range specs {
			a := byName[sp.Name]
			if a.Busy != nil {
				return false, fmt.Errorf("%s 所在的服务器仍在变更中", sp.Name)
			}
			if a.Current == nil || a.Current.ID != expected[sp.Name] {
				return false, fmt.Errorf("%s 未确认运行版本 %s", sp.Name, expected[sp.Name])
			}
			if a.Problem != "" || (a.Healthy != nil && !*a.Healthy) {
				if (proto.IsContainer(a.Type) || proto.IsContainer(sp.Type)) && strings.Contains(a.Problem, "（starting）") {
					if retryErr == nil {
						retryErr = fmt.Errorf("%s 健康检查未通过 %s", sp.Name, a.Problem)
					}
					continue
				}
				return false, fmt.Errorf("%s 健康检查未通过 %s", sp.Name, a.Problem)
			}
			// 失败回滚时本地计划可能是另一种服务。只有远端确认的定时任务
			// 才能跳过常驻进程检查，手动暂停的调度仍保持暂停。
			if a.Job != nil {
				if !a.Stopped && !a.Job.TimerActive {
					return false, fmt.Errorf("%s 定时器未运行", sp.Name)
				}
				continue
			}
			// 只有不依赖服务单元的静态站点没有进程状态。托管站点会返回 nginx 单元。
			if a.Stopped || ((a.Unit != "" || a.Type != proto.TypeStatic) && a.Active != "active") {
				return false, fmt.Errorf("%s 没在运行", sp.Name)
			}
			switch a.ProbeState {
			case proto.ProbeNone:
			case proto.ProbeRequired:
				if a.Healthy == nil {
					return false, fmt.Errorf("%s 缺少实装版本的健康检查结果", sp.Name)
				}
			case "": // 旧 agent 只有明确返回探测成功，才足以确认健康。
				if a.Healthy == nil {
					return false, fmt.Errorf("%s 未确认健康检查结果", sp.Name)
				}
			default:
				return false, fmt.Errorf("%s 无法确认实装版本的健康检查配置", sp.Name)
			}
		}
		if retryErr != nil {
			return true, retryErr
		}
		return false, nil
	}
	deadline := time.Now().Add(confirmStartingWait)
	for {
		retryable, err := checkOnce()
		if err == nil || !retryable || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-e.ctx().Done():
			return e.ctx().Err()
		case <-time.After(confirmStartingTick):
		}
	}
}

var (
	confirmStartingWait = 15 * time.Second
	confirmStartingTick = time.Second
)

func (e *Engine) execDrainCmd(drainHost string, p *targetPlan, cmd string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = time.Minute
	}
	ctx, cancel := context.WithTimeout(e.ctx(), timeout)
	defer cancel()

	var s *session
	var closeAfter bool
	if drainHost == "" || drainHost == p.t.Name {
		s = p.s
	} else {
		if e.File == nil {
			return fmt.Errorf("未配置 rollout.drain.host 目标 %q", drainHost)
		}
		ht, err := e.File.Target(drainHost)
		if err != nil {
			return fmt.Errorf("rollout.drain.host：%w", err)
		}
		s, err = e.connectSSH(ht)
		if err != nil {
			return fmt.Errorf("连接摘流主机 %s 失败：%w", drainHost, err)
		}
		closeAfter = true
	}
	if closeAfter {
		defer s.close()
	}
	if s == nil || s.conn == nil || s.c == nil {
		return errors.New("没有可用的 SSH 连接")
	}
	return e.reportDrain(ctx, timeout, e.commandMask(p.t, cmd), func(onLine func(string)) (remote.RunResult, error) {
		if s.sudo != "" && s.allowsSudo() {
			return s.runPriv(ctx, "sh -c "+shQuote(cmd), nil, onLine)
		}
		return s.c.RunContext(ctx, cmd, nil, onLine)
	})
}

func (e *Engine) reportDrain(ctx context.Context, timeout time.Duration, mask *logmask.Mask, run func(func(string)) (remote.RunResult, error)) error {
	var outLines []string
	filter := mask.Lines()
	onLine := func(l string) {
		l = filter(l)
		if len(outLines) < 20 {
			outLines = append(outLines, l)
		}
		e.Rep.Info("  %s", l)
	}
	res, err := run(onLine)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("命令超时（%s）", humanDuration(timeout))
		}
		return mask.Error(err)
	}
	if res.Code != 0 {
		msg := mask.Text(strings.TrimSpace(res.Stderr))
		if msg == "" && len(outLines) > 0 {
			msg = strings.Join(outLines, "\n")
		}
		if msg != "" {
			return fmt.Errorf("退出码 %d：%s", res.Code, msg)
		}
		return fmt.Errorf("退出码 %d", res.Code)
	}
	return nil
}

func (e *Engine) waitDrain(d time.Duration) error {
	if d <= 0 {
		return nil
	}
	select {
	case <-time.After(d):
		return nil
	case <-e.ctx().Done():
		return ErrCanceled
	}
}

// observeTick 观察期间多久查一次。
var observeTick = 10 * time.Second

// observeCanaryResilient 观察已切换成功的灰度节点（支持部分失败后先观察再统一确认，不再背靠背弹窗两次）。
func (e *Engine) observeCanaryResilient(plans []*targetPlan, alive []int, dur time.Duration, reports []*DeployReport, errs []error, id string) (degraded []int, fatalErr error, note string, surviving []int) {
	surviving = append([]int(nil), alive...)
	if dur <= 0 || len(surviving) == 0 {
		return nil, nil, "", surviving
	}
	var names []string
	for _, i := range surviving {
		names = append(names, plans[i].t.Name)
	}
	e.Rep.Step("观察其余灰度节点 %s %s：健康检查一直要通过", strings.Join(names, "、"), humanDuration(dur))
	end := time.Now().Add(dur)
	for len(surviving) > 0 {
		next := make([]int, 0, len(surviving))
		for _, i := range surviving {
			if p := healthOf(e, plans[i], id); p != "" {
				if e.ctx().Err() != nil {
					return degraded, ErrCanceled, "", next
				}
				obsErr := fmt.Errorf("%s 观察期间出了问题：%s", plans[i].t.Name, p)
				errs[i] = obsErr
				if reports[i] == nil {
					reports[i] = &DeployReport{Target: plans[i].t.Name, Release: id}
				}
				reports[i].Error = obsErr.Error()
				e.emitTargetState(plans[i].t.Name, "failed", obsErr.Error())
				degraded = append(degraded, i)
				continue
			}
			next = append(next, i)
		}
		surviving = next
		if len(surviving) == 0 {
			break
		}
		rem := time.Until(end)
		if rem <= 0 {
			break
		}
		select {
		case <-time.After(min(rem, observeTick)):
		case <-e.ctx().Done():
			return degraded, ErrCanceled, "", surviving
		}
	}
	if len(surviving) > 0 {
		note = "，观察了 " + humanDuration(dur) + "，一直正常"
	}
	return degraded, nil, note, surviving
}

// canaryGate 先切换的那几台上线后：观察一会儿（健康检查一直要通过），再问要不要继续。
func (e *Engine) canaryGate(plans []*targetPlan, first []int, left []string, rp rolloutPlan, id string) (int, error) {
	var names []string
	for _, i := range first {
		names = append(names, plans[i].t.Name)
	}
	who := strings.Join(names, "、")
	note := ""
	if rp.observe > 0 {
		e.Rep.Step("观察 %s %s：健康检查一直要通过", who, humanDuration(rp.observe))
		end := time.Now().Add(rp.observe)
		for {
			for _, i := range first {
				if p := healthOf(e, plans[i], id); p != "" {
					if e.ctx().Err() != nil {
						return -1, ErrCanceled
					}
					return i, fmt.Errorf("%s 观察期间出了问题：%s", plans[i].t.Name, p)
				}
			}
			left := time.Until(end)
			if left <= 0 {
				break
			}
			select {
			case <-time.After(min(left, observeTick)):
			case <-e.ctx().Done():
				return -1, ErrCanceled
			}
		}
		note = "，观察了 " + humanDuration(rp.observe) + "，一直正常"
		e.Rep.Info("%s 观察结束%s", who, note)
	}
	if e.ctx().Err() != nil {
		return -1, ErrCanceled
	}
	if err := e.confirmHealthyCanary(who, note, left); err != nil {
		return -1, err
	}
	return -1, nil
}

func (e *Engine) confirmHealthyCanary(who, note string, left []string) error {
	if e.ctx().Err() != nil {
		return ErrCanceled
	}
	q := fmt.Sprintf("先发的 %s 已上线%s。继续部署剩下的 %s？", who, note, strings.Join(left, "、"))
	if a, ok := e.Rep.(Asker); ok {
		if yes, asked := a.Ask(q); asked {
			if e.ctx().Err() != nil {
				return ErrCanceled
			}
			if !yes {
				return errCanaryStopped
			}
			return nil
		}
	}
	if e.Yes {
		if e.ctx().Err() != nil {
			return ErrCanceled
		}
		e.Rep.Info("先发的 %s 已上线%s，接着部署剩下的（--yes 不暂停）", who, note)
		return nil
	}
	if !e.Rep.Confirm(q) {
		if e.ctx().Err() != nil {
			return ErrCanceled
		}
		return errCanaryStopped
	}
	if e.ctx().Err() != nil {
		return ErrCanceled
	}
	return nil
}

// 灰度异常时 --yes 不代替二次确认。无交互通道时停止。
func (e *Engine) allowFailedCanary(cause error, left []string) bool {
	if e.ctx().Err() != nil {
		return false
	}
	q := fmt.Sprintf("灰度异常（%v）。继续部署剩下的 %s？", cause, strings.Join(left, "、"))
	if a, ok := e.Rep.(Asker); ok {
		if yes, asked := a.Ask(q); asked {
			return yes && e.ctx().Err() == nil
		}
	}
	if e.Yes {
		e.Rep.Warn("灰度异常未获二次确认，停止后续批次")
		return false
	}
	return e.Rep.Confirm(q) && e.ctx().Err() == nil
}

// 灰度观察必须核实本批版本，漏报应用或另一任务已切换版本时不得放行。
func (e *Engine) unhealthy(p *targetPlan, id string) string {
	expected := make(map[string]string, len(p.items))
	for _, it := range p.items {
		expected[it.spec.Name] = id
	}
	if err := e.confirmTargetVersions(p, expected); err != nil {
		return err.Error()
	}
	return ""
}

// revertSwitched 有一台失败（或先发的之后不继续）：把这次已经切换上线的应用回滚到部署前的版本，让各台保持同一个版本。
// 各台同时回滚；回滚不了的（第一次部署、回滚失败）写清楚，要人工处理。
func (e *Engine) revertSwitched(plans []*targetPlan, tried []int, reports []*DeployReport, drain *config.RolloutDrain) {
	e.revertSwitchedWithMulti(plans, len(plans) > 1, tried, reports, drain)
}

func (e *Engine) revertSwitchedWithMulti(plans []*targetPlan, multiTarget bool, tried []int, reports []*DeployReport, drain *config.RolloutDrain) {
	var todo []int
	for _, i := range tried {
		if r := reports[i]; r != nil {
			for _, a := range r.Apps {
				if a.Result == "OK" {
					todo = append(todo, i)
					break
				}
			}
		}
	}
	if len(todo) == 0 {
		return
	}
	e.Rep.Step("把这次已经切换的回滚到部署前的版本")
	var mu sync.Mutex
	var manual []string
	var wg sync.WaitGroup
	useMulti := multiTarget || len(plans) > 1 || len(todo) > 1
	var prog *mergedProgress
	if useMulti {
		prog = &mergedProgress{rep: e.Rep, done: make([]int64, len(todo)), total: make([]int64, len(todo))}
	}
	revCtx, revCancel := context.WithTimeout(context.WithoutCancel(e.ctx()), 5*time.Minute)
	defer revCancel()
	for idx, i := range todo {
		wg.Add(1)
		go func(idx, i int) {
			defer wg.Done()
			cp := *e
			cp.Ctx = revCtx
			if useMulti {
				cp.Rep = &targetReporter{Reporter: e.Rep, target: plans[i].t.Name, prog: prog, i: idx}
			}
			ec := &cp
			if plans[i].s != nil {
				defer plans[i].s.useEngine(&cp)()
			}
			r := reports[i]
			bad := func() (issues []string) {
				var err error
				defer func() {
					if err != nil {
						issues = []string{err.Error()}
					}
				}()
				defer safe.Recover("回滚 "+plans[i].t.Name, &err)
				return ec.recoverTarget(plans[i], r, drain)
			}()
			r.RecoveryIssues = bad
			r.Reverted = len(bad) == 0
			if r.Reverted {
				e.emitTargetState(plans[i].t.Name, "reverted", "已回滚到部署前版本")
			} else {
				state := "恢复未完成"
				for _, a := range r.Apps {
					if a.Result == "REVERTED" || a.Result == "ROLLED_BACK" {
						state = "部分恢复"
						break
					}
				}
				msg := fmt.Sprintf("%s，需处理 %d 项：%s", state, len(bad), strings.Join(bad, "；"))
				if r.Error != "" {
					msg += "。原失败原因：" + r.Error
				}
				r.Error = msg
				e.emitTargetState(plans[i].t.Name, "failed", msg)
			}
			mu.Lock()
			manual = append(manual, bad...)
			mu.Unlock()
		}(idx, i)
	}
	wg.Wait()
	if prog != nil {
		prog.finish()
	}
	if len(manual) > 0 {
		e.Rep.Error("这几个没能回滚，要人工处理：%s", strings.Join(manual, "；"))
	}
}

// recoverTarget 把摘流、回滚、复核、恢复流量作为一次补偿，任何一步不明确都需要人工处理。
func (e *Engine) recoverTarget(p *targetPlan, r *DeployReport, d *config.RolloutDrain) (bad []string) {
	name := p.t.Name
	after := ""
	if d != nil {
		var err error
		if strings.TrimSpace(d.After) != "" {
			if after, err = expandDrainCmd(e.File, d.After, p.t); err != nil {
				return []string{name + " 恢复流量命令无效：" + err.Error()}
			}
		}
		if strings.TrimSpace(d.Before) != "" && r.Traffic != "drained" {
			cmd, err := expandDrainCmd(e.File, d.Before, p.t)
			if err != nil {
				return []string{name + " 摘流命令无效：" + err.Error()}
			}
			e.Rep.Info("回滚前摘除 %s 流量", name)
			if err := runDrain(e, d.Host, p, cmd, d.TimeoutOr()); err != nil {
				r.Traffic = "unknown"
				return []string{name + " 摘流失败，已停止回滚：" + err.Error()}
			}
			r.Traffic = "drained"
			if w := d.WaitOr(); w > 0 {
				if err := drainWait(e, w); err != nil {
					return []string{name + " 排空中断，保持摘流"}
				}
			}
		}
	}
	bad = revertOne(e, p, r, e.Rep)
	if len(bad) == 0 {
		for _, o := range r.Apps {
			switch o.Result {
			case "REVERTED", "ROLLED_BACK", "SKIPPED":
			default:
				bad = append(bad, o.App+"@"+name+" 未确认恢复")
			}
		}
	}
	if len(bad) > 0 {
		if r.Traffic == "drained" {
			e.Rep.Warn("%s 未全部回滚，保持摘流状态，请人工核实", name)
		}
		return bad
	}
	if after != "" {
		expected, err := drainVersions(p, r, "", true, false)
		if err == nil {
			err = e.confirmTargetVersions(p, expected)
		}
		if err != nil {
			return []string{name + " 回滚复核失败，未恢复流量：" + err.Error()}
		}
		if err := runDrain(e, d.Host, p, after, d.TimeoutOr()); err != nil {
			r.Traffic = "unknown"
			return []string{name + " 回滚后恢复流量失败：" + err.Error()}
		}
		r.Traffic = "restored"
	}
	return nil
}

// revertTarget 只回滚本次成功的应用，目标和前序版本均来自同一次持锁切换。
func (e *Engine) revertTarget(p *targetPlan, r *DeployReport, rep Reporter) []string {
	var bad []string
	for k := range r.Apps {
		a := &r.Apps[k]
		where := a.App + "@" + p.t.Name
		switch a.Result {
		case "ROLLED_BACK", "SKIPPED", "REVERTED":
			continue
		case "OK":
		default:
			bad = append(bad, where+" 未确认恢复："+a.Msg)
			continue
		}
		fail := func(msg string) {
			a.Result, a.Msg = "ROLLBACK_FAILED", msg
			bad = append(bad, where+" "+msg)
			rep.Error("回滚 %s 失败：%s", a.App, msg)
		}
		if a.Previous == nil || r.Release == "" || a.Release != r.Release {
			fail("未确认本次发布或前序版本，未自动回滚")
			continue
		}
		to := *a.Previous
		if to == "" {
			fail("首次部署，没有部署前的版本，保留新版本")
			continue
		}
		var sp proto.AppSpec
		for _, it := range p.items {
			if it.spec.Name == a.App {
				sp = it.spec
				break
			}
		}
		if sp.Name == "" {
			fail("未找到部署时的应用配置")
			continue
		}
		rep.Info("回滚 %s 到 %s", a.App, to)
		if p.s == nil {
			fail("连接不可用，无法执行自动回滚")
			continue
		}
		expected := r.Release
		var out proto.AppOutcome
		if err := rollbackApp(p.s, "rollback", &proto.Request{Apps: []proto.AppSpec{sp}, To: to, ExpectCurrent: &expected}, &out); err != nil {
			fail(err.Error())
			continue
		}
		if out.App != a.App || out.Release != to || out.Result != "OK" {
			fail("未收到目标版本的成功回执")
			continue
		}
		a.Result, a.Msg = "REVERTED", "已回滚到部署前的版本 "+to
	}
	return bad
}

// useEngine 这个连接上 agent 报的事件交给 ec（同时切换几台时，事件前面带上服务器名）；返回的函数换回原来的。
func (s *session) useEngine(ec *Engine) func() {
	if s == nil {
		return func() {}
	}
	old := s.e
	s.e = ec
	return func() { s.e = old }
}

// 测试时换成假的：切换一台、看一台的状态、回滚一台、摘流命令与排空等待。
var (
	switchOne   = (*Engine).switchTarget
	healthOf    = (*Engine).unhealthy
	revertOne   = (*Engine).revertTarget
	rollbackApp = (*session).callData
	onceHistory = (*Engine).HistoryPage
	drainExec   = (*Engine).execDrainCmd
	drainWait   = (*Engine).waitDrain
	drainStatus = func(p *targetPlan, specs []proto.AppSpec) ([]proto.AppStatus, error) {
		var st []proto.AppStatus
		err := p.s.callData("status", &proto.Request{Apps: specs}, &st)
		return st, err
	}
)
