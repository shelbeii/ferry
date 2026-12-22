package agent

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/settings"
)

func (a *Agent) sendAlert(chs []proto.MonitorChannel, ev notify.Event) map[string]string {
	return sendChannels(chs, 20*time.Second, func(ctx context.Context, c proto.MonitorChannel) error {
		return notify.Send(ctx, notify.Target{Channel: settings.NotifyChannel{Name: c.Name, Kind: c.Kind}, URL: c.URL, Sign: c.Sign}, ev)
	})
}

// 从拿到并发名额开始单独计时，慢渠道不能用尽其他渠道的超时预算。
func sendChannels(chs []proto.MonitorChannel, timeout time.Duration, send func(context.Context, proto.MonitorChannel) error) map[string]string {
	var wg sync.WaitGroup
	lim := make(chan struct{}, 4)
	errs := make([]error, len(chs))
	for i, ch := range chs {
		lim <- struct{}{}
		wg.Go(func() {
			defer func() { <-lim }()
			defer safe.Recover("监控告警投递", &errs[i])
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			errs[i] = send(ctx, ch)
		})
	}
	wg.Wait()
	results := make(map[string]string, len(chs))
	for i, ch := range chs {
		results[ch.Name] = ""
		if errs[i] != nil {
			results[ch.Name] = errs[i].Error()
		}
	}
	return results
}

// 测试通知与历史按显示名展示结果。同类 FERRY_NOTIFY 和旧配置没有 ID，
// 在区分同名显示前按原配置生成稳定标识，重排后仍能找到原来的待发渠道。
func distinguishChannels(chs []proto.MonitorChannel) {
	used := map[string]bool{}
	for i := range chs {
		c := &chs[i]
		if c.ID == "" && c.URL != "" {
			h := sha256.Sum256([]byte(c.Kind + "\x00" + c.Name + "\x00" + c.URL))
			c.ID = fmt.Sprintf("legacy:%x", h[:16])
		}
		base := c.Name
		for n := 2; used[c.Name]; n++ {
			c.Name = fmt.Sprintf("%s（%d）", base, n)
		}
		used[c.Name] = true
	}
}

func noticeKey(c proto.MonitorChannel) string {
	if c.ID != "" {
		return "id:" + c.ID
	}
	return "name:" + c.Name
}

type noticeSender func([]proto.MonitorChannel, notify.Event) map[string]string

// 旧版没有问题键。只在同一项目目标下有唯一的原文匹配时迁移，
// 避免把同名现象或一次性事件错误地归入另一故障。
func restoreNoticeKeys(pending map[string][]pendingNotice, problems map[string]proto.MonitorProblem) {
	for target, list := range pending {
		var known map[string]string
		for i := range list {
			pn := &list[i]
			if len(pn.Keys) == len(pn.Lines) {
				continue
			}
			if known == nil {
				known = map[string]string{}
				for k, p := range problems {
					ek, key, ok := strings.Cut(k, "|")
					if !ok || ek != target {
						continue
					}
					if _, exists := known[p.Text]; exists {
						key = ""
					}
					known[p.Text] = key
				}
			}
			pn.Keys = make([]string, len(pn.Lines))
			for j, line := range pn.Lines {
				if pn.Action == "alert" {
					pn.Keys[j] = known[line]
				}
				if pn.Keys[j] == "" {
					pn.Lines[j] = "历史补发（当前状态未核实）：" + line
				}
			}
		}
	}
}

// 新状态先替换同一问题尚未投递的旧状态。对同批其他问题不改变原渠道、
// 失败次数、事件时间和下次重试时间。静默期间也要执行合并。
func mergeNoticeChanges(list []pendingNotice, changes []noticeLine, action string, now time.Time) ([]pendingNotice, pendingNotice) {
	event := pendingNotice{At: now, Action: action}
	indices := map[string]int{}
	for _, line := range changes {
		if line.Key != "" {
			if i, ok := indices[line.Key]; ok {
				event.Lines[i] = line.Text
				continue
			}
			indices[line.Key] = len(event.Lines)
		}
		event.Keys = append(event.Keys, line.Key)
		event.Lines = append(event.Lines, line.Text)
	}
	if len(indices) == 0 {
		return list, event
	}
	replaced := map[string]pendingNotice{}
	keep := list[:0]
	for _, old := range list {
		n := 0
		for j, line := range old.Lines {
			key := ""
			if j < len(old.Keys) {
				key = old.Keys[j]
			}
			if _, ok := indices[key]; ok {
				replaced[key] = old
				continue
			}
			old.Lines[n] = line
			if n < len(old.Keys) {
				old.Keys[n] = key
			}
			n++
		}
		if n == 0 {
			continue
		}
		old.Lines = old.Lines[:n]
		old.Keys = old.Keys[:min(n, len(old.Keys))]
		keep = append(keep, old)
	}
	for key, old := range replaced {
		i := indices[key]
		if action == "recovered" && old.Action == "alert" {
			event.Lines[i] = fmt.Sprintf("曾故障（%s），现已恢复（合并未送达的告警）：%s", old.At.Format(time.RFC3339), strings.TrimPrefix(event.Lines[i], "已恢复："))
		} else if action == "alert" && old.Action == "recovered" {
			event.Lines[i] = "再次发生（合并未送达的恢复通知）：" + event.Lines[i]
		}
	}
	return keep, event
}

// 每个事件只保留尚未送达的渠道。新问题不继承同一渠道上其他问题的退避。
func (a *Agent) deliverNotices(entries []monitorEntry, pending map[string][]pendingNotice, added, gone map[string][]noticeLine, now time.Time, send noticeSender) map[string][]pendingNotice {
	next := map[string][]pendingNotice{}
	for _, e := range entries {
		key := entryKey(e.Project, e.Target)
		silent := now.Before(e.SilenceUntil)
		record := func(ev proto.MonitorEvent) {
			ev.Time, ev.Project, ev.Target = now, e.Project, e.Target
			if err := appendMonitorEvent(a.monitorDir(), ev); err != nil {
				fmt.Fprintf(a.Out, "%s 写入告警历史失败：%v\n", key, err)
			}
			if ev.Error != "" {
				fmt.Fprintf(a.Out, "%s %s\n", key, ev.Error)
			}
		}
		list := pending[key]
		for _, action := range []string{"alert", "recovered"} {
			lines := added[key]
			if action == "recovered" {
				lines = gone[key]
			}
			if len(lines) == 0 {
				continue
			}
			var event pendingNotice
			list, event = mergeNoticeChanges(list, lines, action, now)
			fmt.Fprintf(a.Out, "%s %s：%s\n", key, action, strings.Join(event.Lines, "；"))
			if silent {
				record(proto.MonitorEvent{Action: action, Lines: event.Lines, Silenced: true})
				continue
			}
			list = append(list, event)
		}
		for _, pn := range list {
			if pn.Remaining == nil {
				pn.Remaining = map[string]string{}
				for _, c := range e.Channels {
					pn.Remaining[noticeKey(c)] = c.Name
				}
			}
			expired := !now.Before(pn.At.Add(24 * time.Hour))
			if !expired && (silent || now.Before(pn.Next)) {
				next[key] = append(next[key], pn)
				continue
			}
			var todo []proto.MonitorChannel
			results := map[string]string{}
			attempted := map[string]bool{}
			for _, c := range e.Channels {
				if _, ok := pn.Remaining[noticeKey(c)]; ok && !expired {
					pn.Remaining[noticeKey(c)] = c.Name
					attempted[noticeKey(c)] = true
					todo = append(todo, c)
				}
			}
			var errs []string
			if len(todo) > 0 {
				res := send(todo, notify.Event{Action: pn.Action, Project: e.Project, Target: e.Target, Host: e.Host, Time: pn.At, Lines: pn.Lines})
				for _, c := range todo {
					msg, ok := res[c.Name]
					if !ok {
						msg = "渠道未返回投递结果"
					}
					results[c.Name] = msg
					if msg == "" {
						delete(pn.Remaining, noticeKey(c))
					} else {
						errs = append(errs, c.Name+"："+msg)
					}
				}
			}
			droppedNow := map[string]bool{}
			for id, name := range pn.Remaining {
				if attempted[id] {
					continue
				}
				key := uniqueDroppedKey(results, pn.Dropped, name)
				msg := "渠道已移除，未送达"
				if expired {
					msg = "超过 24 小时，未送达"
				}
				errs = append(errs, key+"："+msg)
				results[key] = msg
				if !expired {
					if pn.Dropped == nil {
						pn.Dropped = map[string]string{}
					}
					pn.Dropped[key] = msg
					droppedNow[key] = true
				}
				delete(pn.Remaining, id)
			}
			// 若先前已有被移除的渠道永久未送达，剩余渠道补发成功时仍需在事件记录中明确体现部分未送达；
			// 即使现存渠道后来改成了同名的名称，也要区分展示，不能覆盖已移除渠道的失败记录。
			if len(pn.Remaining) == 0 && len(pn.Dropped) > 0 {
				names := make([]string, 0, len(pn.Dropped))
				for name := range pn.Dropped {
					names = append(names, name)
				}
				sort.Strings(names)
				for _, name := range names {
					if droppedNow[name] {
						continue
					}
					key := uniqueResultKey(results, name)
					reason := pn.Dropped[name]
					results[key] = reason
					errs = append(errs, key+"："+reason)
				}
			}
			if len(results) == 0 {
				errs = append(errs, "没有可用的告警渠道，未送达")
			}
			sort.Strings(errs)
			record(proto.MonitorEvent{EventTime: pn.At, Action: pn.Action, Lines: pn.Lines, Channels: results, Delivered: len(errs) == 0 && len(pn.Remaining) == 0, Error: strings.Join(errs, "；")})
			if len(pn.Remaining) > 0 && len(todo) > 0 {
				pn.Next = now.Add(time.Minute * time.Duration(1<<min(max(0, pn.Attempts), 6)))
				pn.Attempts++
				next[key] = append(next[key], pn)
			}
		}
	}
	return next
}

func uniqueResultKey(results map[string]string, name string) string {
	return uniqueDroppedKey(results, nil, name)
}

func uniqueDroppedKey(results, dropped map[string]string, name string) string {
	taken := func(k string) bool {
		if _, ok := results[k]; ok {
			return true
		}
		_, ok := dropped[k]
		return ok
	}
	if !taken(name) {
		return name
	}
	cand := name + "（原渠道）"
	if !taken(cand) {
		return cand
	}
	for n := 2; ; n++ {
		cand = fmt.Sprintf("%s（原渠道 %d）", name, n)
		if !taken(cand) {
			return cand
		}
	}
}
