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

// 每个事件只保留未送达的渠道。旧版待发项代表全部失败，首次重试时展开。
func (a *Agent) deliverNotices(entries []monitorEntry, pending map[string][]pendingNotice, added, gone map[string][]string, now time.Time, send noticeSender) map[string][]pendingNotice {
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
			fmt.Fprintf(a.Out, "%s %s：%s\n", key, action, strings.Join(lines, "；"))
			if silent {
				record(proto.MonitorEvent{Action: action, Lines: lines, Silenced: true})
				continue
			}
			list = append(list, pendingNotice{At: now, Action: action, Lines: lines})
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
			for id, name := range pn.Remaining {
				if attempted[id] {
					continue
				}
				if _, reused := results[name]; reused {
					name += "（原渠道）"
				}
				msg := "渠道已移除，未送达"
				if expired {
					msg = "超过 24 小时，未送达"
				}
				errs = append(errs, name+"："+msg)
				results[name] = msg
				delete(pn.Remaining, id)
			}
			sort.Strings(errs)
			record(proto.MonitorEvent{EventTime: pn.At, Action: pn.Action, Lines: pn.Lines, Channels: results, Delivered: len(errs) == 0, Error: strings.Join(errs, "；")})
			if len(pn.Remaining) > 0 {
				pn.Next = now.Add(time.Minute * time.Duration(1<<min(max(0, pn.Attempts), 6)))
				pn.Attempts++
				next[key] = append(next[key], pn)
			}
		}
	}
	return next
}
