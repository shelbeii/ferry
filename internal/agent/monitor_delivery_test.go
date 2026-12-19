package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
)

func TestMonitorChannelRetryAndSilence(t *testing.T) {
	sys := newFake(t)
	sys.now = time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	unit := "shop-api.service"
	if err := os.WriteFile(filepath.Join(sys.unitDir, unit), []byte(ManagedMarker+"\n# project=shop app=api target=prod\n[Service]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sys.units[unit] = &fakeUnit{active: "failed", sub: "failed", enabled: true}
	a := &Agent{Sys: sys, Out: io.Discard, req: &proto.Request{FerryDir: t.TempDir()}, appRoots: map[string]string{}}
	e := monitorEntry{MonitorSpec: proto.MonitorSpec{Project: "shop", Target: "prod", Channels: []proto.MonitorChannel{{ID: "1", Name: "A", Kind: "webhook", URL: "https://a.invalid"}, {ID: "2", Name: "B", Kind: "webhook", URL: "https://b.invalid"}}, DiskPct: 99, CertDays: 14}, Root: t.TempDir(), SilenceUntil: sys.now.Add(time.Minute)}
	cfg := monitorConfig{Entries: []monitorEntry{e}}
	if err := a.saveMonitor(&cfg, nil); err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	send := func(chs []proto.MonitorChannel, ev notify.Event) map[string]string {
		out := map[string]string{}
		for _, ch := range chs {
			calls[ch.Name]++
			out[ch.Name] = ""
			if ch.ID == "2" && calls[ch.Name] == 1 {
				out[ch.Name] = "timeout"
			}
		}
		return out
	}
	run := func(d time.Duration) monitorState {
		sys.now = sys.now.Add(d)
		if a.monitorRun(send) != 0 {
			t.Fatal("monitor run")
		}
		_, st := mustLoadMonitor(t, a)
		return st
	}
	if st := run(0); len(calls) != 0 || len(st.Suppressed) == 0 {
		t.Fatalf("silenced: %v %+v", calls, st)
	}
	if st := run(time.Minute); len(st.Pending["shop/prod"]) != 1 || calls["A"] != 1 || calls["B"] != 1 {
		t.Fatalf("first: %v %+v", calls, st.Pending)
	}
	if st := run(30 * time.Second); calls["B"] != 1 || len(st.Pending) == 0 {
		t.Fatalf("backoff: %v", calls)
	}
	if st := run(30 * time.Second); len(st.Pending) != 0 {
		t.Fatal(st.Pending)
	}
	run(time.Hour)
	if calls["A"] != 1 || calls["B"] != 2 {
		t.Fatal(calls)
	}
	events := readMonitorEvents(a.monitorDir(), "shop", "prod", 10)
	if len(events) != 3 || !events[0].Delivered || events[1].Delivered || events[1].Channels["B"] != "timeout" || !events[0].EventTime.Equal(events[1].EventTime) {
		t.Fatalf("%+v", events)
	}
}

func TestMonitorLegacyPendingExpiry(t *testing.T) {
	now := time.Now()
	a := &Agent{Out: io.Discard, req: &proto.Request{FerryDir: t.TempDir()}}
	e := monitorEntry{MonitorSpec: proto.MonitorSpec{Project: "p", Target: "t", Channels: []proto.MonitorChannel{{Name: "A"}, {Name: "B"}}}}
	list := map[string][]pendingNotice{"p/t": {{Action: "alert", Lines: []string{"down"}, At: now.Add(-time.Hour)}}}
	send := func(chs []proto.MonitorChannel, ev notify.Event) map[string]string { return map[string]string{"A": ""} }
	left := a.deliverNotices([]monitorEntry{e}, list, nil, nil, now, send)
	if len(left["p/t"]) != 1 || len(left["p/t"][0].Remaining) != 1 {
		t.Fatal(left)
	}
	e.SilenceUntil = now.Add(30 * time.Hour)
	left = a.deliverNotices([]monitorEntry{e}, left, nil, nil, now.Add(23*time.Hour), nil)
	ev := readMonitorEvents(a.monitorDir(), "p", "t", 1)
	if len(left) != 0 || len(ev) != 1 || !strings.Contains(ev[0].Error, "B：超过 24 小时，未送达") {
		t.Fatalf("%+v %+v", left, ev)
	}
}

func TestMonitorSameNameRetryAfterReorder(t *testing.T) {
	sys := newFake(t)
	a := &Agent{Sys: sys, Out: io.Discard, req: &proto.Request{Root: sys.root, FerryDir: t.TempDir()}}
	channel := func(url string) proto.MonitorChannel {
		return proto.MonitorChannel{Name: "告警群", Kind: "webhook", URL: url}
	}
	first, second := channel("https://first.invalid"), channel("https://second.invalid")
	configure := func(chs ...proto.MonitorChannel) []monitorEntry {
		a.req.Monitor = &proto.MonitorSpec{Action: "on", Project: "shop", Target: "prod", Channels: chs}
		if rc := a.monitor(); rc != 0 {
			t.Fatal("同名渠道打开监控失败")
		}
		cfg, _ := mustLoadMonitor(t, a)
		return cfg.Entries
	}
	entries := configure(first, second)
	now := time.Now()
	pending := a.deliverNotices(entries, nil, map[string][]noticeLine{"shop/prod": {{"unit:api", "down"}}}, nil, now,
		func(chs []proto.MonitorChannel, _ notify.Event) map[string]string {
			if len(chs) != 2 || chs[0].Name == chs[1].Name {
				t.Fatal("同名渠道投递结果无法区分")
			}
			return map[string]string{chs[0].Name: "", chs[1].Name: "timeout"}
		})
	entries = configure(second, first)
	var retried []proto.MonitorChannel
	left := a.deliverNotices(entries, pending, nil, nil, now.Add(time.Minute),
		func(chs []proto.MonitorChannel, _ notify.Event) map[string]string {
			retried = chs
			return map[string]string{chs[0].Name: ""}
		})
	if len(left) != 0 || len(retried) != 1 || retried[0].URL != second.URL {
		t.Fatal("渠道排序变化后未正确补发")
	}
}

func TestMonitorIndependentChannelTimeout(t *testing.T) {
	var active, peak atomic.Int32
	chs := []proto.MonitorChannel{{Name: "A"}, {Name: "B"}, {Name: "C"}, {Name: "D"}, {Name: "E"}}
	fast := make(chan struct{})
	out := sendChannels(chs, 150*time.Millisecond, func(ctx context.Context, ch proto.MonitorChannel) error {
		n := active.Add(1)
		defer active.Add(-1)
		for v := peak.Load(); n > v && !peak.CompareAndSwap(v, n); v = peak.Load() {
		}
		if ch.Name == "B" {
			close(fast)
			return nil
		}
		if ch.Name == "E" {
			if d, _ := ctx.Deadline(); time.Until(d) < 50*time.Millisecond {
				return errors.New("未获得独立超时")
			}
			return nil
		}
		select {
		case <-fast:
		case <-ctx.Done():
			return errors.New("串行阻塞")
		}
		<-ctx.Done()
		return ctx.Err()
	})
	if out["A"] != context.DeadlineExceeded.Error() || out["B"] != "" || out["E"] != "" || peak.Load() > 4 {
		t.Fatalf("%v %d", out, peak.Load())
	}
}
