package main

import (
	"fmt"
	"strings"
	"sync"

	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/ui"
)

// splitTargets 解析逗号分隔的多个目标名（去空、保序去重）。
func splitTargets(raw string) []string {
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// MultiTargetResult 多目标并发运维时的单目标聚合结果。
type MultiTargetResult[T any] struct {
	Target string `json:"target"`
	OK     bool   `json:"ok"`
	Data   T      `json:"data,omitempty"`
	Error  string `json:"error,omitempty"`
}

func runMultiTargets[T any](targets []string, limit int, fn func(target string) (T, error)) []MultiTargetResult[T] {
	if limit <= 0 {
		limit = 8
	}
	out := make([]MultiTargetResult[T], len(targets))
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, target string) {
			defer wg.Done()
			defer func() { <-sem }()
			var (
				data T
				err  error
			)
			func() {
				defer safe.Recover("多目标并发执行 "+target, &err)
				data, err = fn(target)
			}()
			res := MultiTargetResult[T]{Target: target, OK: err == nil, Data: data}
			if err != nil {
				res.Error = err.Error()
			}
			out[i] = res
		}(i, target)
	}
	wg.Wait()
	return out
}

func cloneEngineForTarget(e *engine.Engine) *engine.Engine {
	cp := *e
	return &cp
}

func multiStatusCmd(e *engine.Engine, targets []string, apps []string, js *ui.JSON, con *ui.Console) int {
	results := runMultiTargets(targets, 8, func(t string) ([]proto.AppStatus, error) {
		return cloneEngineForTarget(e).Status(t, apps)
	})
	anyErr := false
	for _, r := range results {
		if !r.OK {
			anyErr = true
		}
	}
	if js != nil {
		if anyErr {
			js.Result(false, results, fmt.Errorf("部分目标状态查询失败"))
			return 1
		}
		return ok0(js, results)
	}
	for i, r := range results {
		if i > 0 {
			fmt.Println()
		}
		con.Step("目标 %s", r.Target)
		if !r.OK {
			con.Error("%s", r.Error)
			continue
		}
		printStatus(con, r.Data)
	}
	if anyErr {
		return 1
	}
	return 0
}

func multiPreflightCmd(e *engine.Engine, targets []string, apps []string, cio *cliIO, js *ui.JSON, con *ui.Console) int {
	results := runMultiTargets(targets, 8, func(t string) (*proto.Preflight, error) {
		return cloneEngineForTarget(e).Preflight(t, apps)
	})
	anyErr := false
	anyProblem := false
	for _, r := range results {
		if !r.OK {
			anyErr = true
		} else if r.Data != nil && len(r.Data.Problems) > 0 {
			anyProblem = true
		}
	}
	if js != nil {
		if anyErr {
			js.Result(false, results, fmt.Errorf("部分目标预检连接失败"))
			return 1
		}
		js.Result(true, results, nil)
		if anyProblem && !cio.served {
			return 1
		}
		return 0
	}
	for i, r := range results {
		if i > 0 {
			fmt.Println()
		}
		con.Step("目标 %s", r.Target)
		if !r.OK {
			con.Error("%s", r.Error)
			continue
		}
		printPreflight(con, r.Data)
	}
	if anyErr || anyProblem {
		return 1
	}
	return 0
}

func multiControlCmd(e *engine.Engine, targets []string, apps []string, action string, js *ui.JSON, con *ui.Console, fail func(error) int) int {
	// 生产目标批量停止/重启前做一次汇总确认，避免多协程竞争 stdin
	if action != "start" && !e.Yes {
		var prod []string
		for _, tn := range targets {
			if t, err := e.File.Target(tn); err == nil && t.Production {
				prod = append(prod, t.Name)
			}
		}
		if len(prod) > 0 {
			label := map[string]string{"stop": "停止", "restart": "重启"}[action]
			if !e.ConfirmProduction(fmt.Sprintf("%s 生产服务器 %s 上的应用？", label, strings.Join(prod, "、")), prod) {
				return fail(engine.ErrCanceled)
			}
		}
	}
	results := runMultiTargets(targets, 8, func(t string) ([]proto.AppOutcome, error) {
		ec := cloneEngineForTarget(e)
		ec.Yes = true // 已经在上面做过汇总确认
		return ec.Control(t, apps, action)
	})
	anyErr := false
	for _, r := range results {
		if !r.OK {
			anyErr = true
		}
	}
	if js != nil {
		if anyErr {
			js.Result(false, results, fmt.Errorf("部分目标 %s 失败", action))
			return 1
		}
		return ok0(js, results)
	}
	for i, r := range results {
		if i > 0 {
			fmt.Println()
		}
		con.Step("目标 %s", r.Target)
		if len(r.Data) > 0 {
			printOutcome(con, r.Data)
		}
		if !r.OK {
			con.Error("%s", r.Error)
		}
	}
	if anyErr {
		return 1
	}
	con.OK("%s 完成（%d 台）", action, len(targets))
	return 0
}

func multiRollbackCmd(e *engine.Engine, targets []string, app, to string, js *ui.JSON, con *ui.Console, fail func(error) int) int {
	if !e.Yes {
		var prod []string
		for _, tn := range targets {
			if t, err := e.File.Target(tn); err == nil && t.Production {
				prod = append(prod, t.Name)
			}
		}
		if !e.ConfirmProduction(fmt.Sprintf("批量回滚 %s 上的 %s？", strings.Join(targets, "、"), app), prod) {
			return fail(engine.ErrCanceled)
		}
	}
	results := runMultiTargets(targets, 8, func(t string) (map[string]any, error) {
		ec := cloneEngineForTarget(e)
		ec.Yes = true
		if err := ec.Rollback(t, app, to); err != nil {
			return nil, err
		}
		return map[string]any{"app": app, "to": to}, nil
	})
	anyErr := false
	for _, r := range results {
		if !r.OK {
			anyErr = true
		}
	}
	if js != nil {
		if anyErr {
			js.Result(false, results, fmt.Errorf("部分目标回滚失败"))
			return 1
		}
		return ok0(js, results)
	}
	for _, r := range results {
		if r.OK {
			con.OK("%s：回滚完成", r.Target)
		} else {
			con.Error("%s：%s", r.Target, r.Error)
		}
	}
	if anyErr {
		return 1
	}
	return 0
}
