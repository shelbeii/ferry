package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/secret"
)

// NotifyTargets 要发通知的地方：设置里的（地址、加签密钥从凭据库取），加上环境变量 FERRY_NOTIFY 里的。
// 没保存地址的跳过，并说明原因（missing）。
func (e *Engine) NotifyTargets() (out []notify.Target, missing []string, err error) {
	for _, ch := range e.Settings.Notify.Channels {
		if ch.Off {
			continue
		}
		u, _, err := secret.Lookup(e.getenv, "", secret.NotifyURLAccount(ch.ID))
		if err != nil || u == "" {
			missing = append(missing, ch.Name)
			continue
		}
		sign, _, _ := secret.Lookup(e.getenv, "", secret.NotifySignAccount(ch.ID))
		out = append(out, notify.Target{Channel: ch, URL: u, Sign: sign})
	}
	env, err := notify.EnvTargets(e.getenv)
	return append(out, env...), missing, err
}

type notifyJob struct {
	target notify.Target
	event  notify.Event
}

// sendNotifyJobs 并发发送多条（通常每渠道一条）通知；失败只提示，不影响部署结果。
func (e *Engine) sendNotifyJobs(jobs []notifyJob, missing []string, lookupErr error) {
	if lookupErr != nil {
		e.Rep.Warn("部署通知：%v", lookupErr)
	}
	if len(missing) > 0 && len(e.Settings.Notify.Channels) > 0 {
		e.Rep.Warn("部署通知：%s 没有保存地址，没有发（在设置 → 通知里填上）", strings.Join(missing, "、"))
	}
	if len(jobs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer safe.Recover("发部署通知", &errs[i])
			errs[i] = notify.Send(ctx, job.target, job.event)
		}()
	}
	wg.Wait()
	var sent []string
	for i, job := range jobs {
		if errs[i] != nil {
			e.Rep.Warn("部署通知没有发到「%s」：%v", job.target.Channel.Name, errs[i])
		} else {
			sent = append(sent, job.target.Channel.Name)
		}
	}
	if len(sent) > 0 {
		e.Rep.Info("已发送部署通知：%s", strings.Join(sent, "、"))
	}
}

// sendNotify 发给匹配的各个地方（同时发，各自最多 10 秒）。失败只提示，不影响部署的结果。
// 用单独的上下文：部署中途点了停止（服务器上照常做完），结果也要通知。
func (e *Engine) sendNotify(ev notify.Event) {
	targets, missing, err := e.NotifyTargets()
	var jobs []notifyJob
	for _, t := range targets {
		if notify.Match(t.Channel, ev) {
			jobs = append(jobs, notifyJob{target: t, event: ev})
		}
	}
	e.sendNotifyJobs(jobs, missing, err)
}

// baseEvent 一条通知里和目标有关的部分。
func (e *Engine) baseEvent(action string, t *config.Target) notify.Event {
	ev := notify.Event{Action: action, Project: e.File.Project, Actor: e.actor(), Time: time.Now()}
	if t != nil {
		ev.Target, ev.Host, ev.Production = t.Name, t.Host, t.Production
	}
	return ev
}

// buildDeployNotifyJobs 按渠道过滤后聚合本次部署涉及的所有服务器，每个命中渠道只发送 1 条通知：
// 单台命中保持单台格式；多台命中合并为 1 条汇总消息（含成功、失败、已回滚、未部署）。
func (e *Engine) buildDeployNotifyJobs(plannedTargets []string, reports []*DeployReport, totalElapsed time.Duration, deployErr error, channels []notify.Target) []notifyJob {
	if errors.Is(deployErr, ErrCanceled) || len(reports) == 0 || len(channels) == 0 {
		return nil
	}
	anyErr := false
	for _, r := range reports {
		anyErr = anyErr || r.Error != ""
	}
	// 先把每台报告整理成统一的明细，并保留原始提交信息用于后续合并。
	type targetRecord struct {
		summary notify.TargetSummary
		report  *DeployReport
	}
	byName := make(map[string]targetRecord, len(reports))
	var order []string
	seen := map[string]bool{}
	for _, name := range plannedTargets {
		if t, err := e.File.Target(name); err == nil {
			name = t.Name
		}
		if name != "" && !seen[name] {
			seen[name] = true
			order = append(order, name)
		}
	}
	for i, r := range reports {
		if !seen[r.Target] {
			seen[r.Target] = true
			order = append(order, r.Target)
		}
		t, _ := e.File.Target(r.Target)
		mask := e.commandMask(t, "")
		ts := notify.TargetSummary{
			Target:     r.Target,
			OK:         true,
			Reverted:   r.Reverted,
			Traffic:    r.Traffic,
			ElapsedSec: int(r.Elapsed / time.Second),
		}
		if t != nil {
			ts.Host, ts.Production = t.Host, t.Production
		}
		for _, issue := range r.RecoveryIssues {
			ts.RecoveryIssues = append(ts.RecoveryIssues, mask.Text(issue))
		}
		for _, a := range r.Apps {
			na := notify.App{Name: a.App, Result: a.Result, Msg: mask.Text(a.Msg)}
			if g := r.AppGit[a.App]; r.Git.Commit == "" && g.Commit != "" {
				na.Commit, na.Branch, na.Dirty = strings.TrimSuffix(g.Short(), "*"), g.Branch, g.Dirty
			}
			ts.Apps = append(ts.Apps, na)
			ts.OK = ts.OK && a.Result == "OK"
		}
		switch {
		case r.Error != "":
			ts.OK, ts.Error = false, mask.Text(r.Error)
		case !anyErr && deployErr != nil && i == len(reports)-1 && !errors.Is(deployErr, errCanaryStopped):
			ts.OK, ts.Error = false, mask.Text(deployErr.Error())
		}
		if ts.Reverted {
			ts.OK = false
		}
		byName[r.Target] = targetRecord{summary: ts, report: r}
	}
	var all []targetRecord
	for _, name := range order {
		if rec, ok := byName[name]; ok {
			all = append(all, rec)
			continue
		}
		// 计划里包含但未进入切换（因前序失败或金丝雀停止而跳过）
		t, _ := e.File.Target(name)
		ts := notify.TargetSummary{Target: name, OK: false, Skipped: true}
		if t != nil {
			ts.Host, ts.Production = t.Host, t.Production
		}
		all = append(all, targetRecord{summary: ts})
	}
	if len(all) == 0 {
		return nil
	}

	now := time.Now()
	actorName := e.actor()
	var jobs []notifyJob
	for _, ch := range channels {
		var matched []targetRecord
		for _, rec := range all {
			if notify.MatchTarget(ch.Channel, e.File.Project, rec.summary.Target, rec.summary.Production) {
				matched = append(matched, rec)
			}
		}
		if len(matched) == 0 {
			continue
		}
		// 仅保留与该渠道匹配的服务器结果；若全是未部署（从未尝试过该渠道的服务器），不发噪音通知
		anyAttempted := false
		allOK := true
		for _, rec := range matched {
			if !rec.summary.Skipped {
				anyAttempted = true
			}
			if !rec.summary.OK || rec.summary.Reverted || rec.summary.Skipped {
				allOK = false
			}
		}
		if !anyAttempted {
			continue
		}
		if !notify.MatchOutcome(ch.Channel, allOK) {
			continue
		}
		if len(matched) == 1 {
			rec := matched[0]
			ev := notify.Event{
				Action:     "deploy",
				OK:         rec.summary.OK,
				Project:    e.File.Project,
				Target:     rec.summary.Target,
				Host:       rec.summary.Host,
				Production: rec.summary.Production,
				Actor:      actorName,
				Apps:       rec.summary.Apps,
				Error:      rec.summary.Error,
				ElapsedSec: rec.summary.ElapsedSec,
				Time:       now,
			}
			if rec.report != nil {
				ev.Release = rec.report.Release
				if rec.report.Git.Commit != "" {
					ev.Commit, ev.Branch, ev.Dirty = strings.TrimSuffix(rec.report.Git.Short(), "*"), rec.report.Git.Branch, rec.report.Git.Dirty
				}
			}
			jobs = append(jobs, notifyJob{target: ch, event: ev})
			continue
		}

		// 多台命中：合并为 1 条汇总消息
		ev := notify.Event{
			Action:     "deploy",
			OK:         allOK,
			Project:    e.File.Project,
			Target:     fmt.Sprintf("%s 等 %d 台", matched[0].summary.Target, len(matched)),
			Actor:      actorName,
			ElapsedSec: int(totalElapsed / time.Second),
			Time:       now,
		}
		seenApp := map[string]bool{}
		var commonCommit, commonBranch string
		var commonDirty bool
		commitInit, commitSame := false, true
		for _, rec := range matched {
			ev.Targets = append(ev.Targets, rec.summary)
			if rec.summary.Production {
				ev.Production = true
			}
			if ev.Error == "" && rec.summary.Error != "" {
				ev.Error = rec.summary.Target + "：" + rec.summary.Error
			}
			if rec.report != nil {
				if ev.Release == "" && rec.report.Release != "" {
					ev.Release = rec.report.Release
				}
				if rec.report.Git.Commit != "" {
					c := strings.TrimSuffix(rec.report.Git.Short(), "*")
					if !commitInit {
						commitInit = true
						commonCommit, commonBranch, commonDirty = c, rec.report.Git.Branch, rec.report.Git.Dirty
					} else if commonCommit != c || commonBranch != rec.report.Git.Branch || commonDirty != rec.report.Git.Dirty {
						commitSame = false
					}
				} else if len(rec.report.Apps) > 0 {
					commitSame = false
				}
			}
			for _, a := range rec.summary.Apps {
				if !seenApp[a.Name] {
					seenApp[a.Name] = true
					ev.Apps = append(ev.Apps, notify.App{Name: a.Name, Result: a.Result, Commit: a.Commit, Branch: a.Branch, Dirty: a.Dirty})
				}
			}
		}
		if commitInit && commitSame {
			ev.Commit, ev.Branch, ev.Dirty = commonCommit, commonBranch, commonDirty
		}
		if ev.ElapsedSec == 0 {
			for _, rec := range matched {
				if rec.summary.ElapsedSec > ev.ElapsedSec {
					ev.ElapsedSec = rec.summary.ElapsedSec
				}
			}
		}
		if ev.Error == "" && !ev.OK && deployErr != nil {
			ev.Error = e.commandMask(nil, "").Text(deployErr.Error())
		}
		jobs = append(jobs, notifyJob{target: ch, event: ev})
	}
	return jobs
}

// notifyDeploy 部署结束后通知：按渠道过滤后将多台服务器合并为一条汇总消息。还没动服务器就停下的（取消、构建失败、上传失败）不发。
func (e *Engine) notifyDeploy(plannedTargets []string, reports []*DeployReport, totalElapsed time.Duration, err error) {
	if errors.Is(err, ErrCanceled) || len(reports) == 0 {
		return
	}
	channels, missing, lookupErr := e.NotifyTargets()
	jobs := e.buildDeployNotifyJobs(plannedTargets, reports, totalElapsed, err, channels)
	e.sendNotifyJobs(jobs, missing, lookupErr)
}

// notifyRollback 手动回滚结束后通知。
func (e *Engine) notifyRollback(t *config.Target, app, to string, start time.Time, err error) {
	if errors.Is(err, ErrCanceled) {
		return
	}
	ev := e.baseEvent("rollback", t)
	ev.OK, ev.Release, ev.ElapsedSec = err == nil, to, int(time.Since(start)/time.Second)
	res := notify.App{Name: app, Result: "OK"}
	if err != nil {
		res.Result, ev.Error = "FAILED", e.commandMask(t, "").Text(err.Error())
	}
	ev.Apps = []notify.App{res}
	e.sendNotify(ev)
}

// TestNotify 给一个地方发测试消息。
func TestNotify(t notify.Target) error {
	ev := notify.Event{Action: "test", OK: true, Actor: actor(), Time: time.Now()}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return notify.Send(ctx, t, ev)
}
