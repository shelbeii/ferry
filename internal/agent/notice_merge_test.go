package agent

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
)

func TestNoticeSilencedRecoveryRemovesOnlyRecoveredProblem(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "keyed", true: "legacy"}[legacy], func(t *testing.T) {
			sys := newFake(t)
			a := &Agent{Sys: sys, Out: io.Discard, req: &proto.Request{Root: sys.root, FerryDir: t.TempDir()}}
			for _, name := range []string{"api", "worker"} {
				unit := "shop-" + name + ".service"
				if err := os.WriteFile(filepath.Join(sys.unitDir, unit), []byte(ManagedMarker+"\n# project=shop app="+name+" target=prod\n[Service]\n"), 0600); err != nil {
					t.Fatal(err)
				}
				sys.units[unit] = &fakeUnit{active: "failed", sub: "failed", enabled: true}
			}
			e := monitorEntry{Root: sys.root, MonitorSpec: proto.MonitorSpec{Project: "shop", Target: "prod", Channels: []proto.MonitorChannel{{Name: "A", Kind: "webhook", URL: "https://a.invalid"}}, DiskPct: 99, CertDays: 14}}
			if err := a.saveMonitor(&monitorConfig{Entries: []monitorEntry{e}}, nil); err != nil {
				t.Fatal(err)
			}
			var sent []notify.Event
			run := func(d time.Duration) monitorState {
				sys.now = sys.now.Add(d)
				if a.monitorRun(func(ch []proto.MonitorChannel, ev notify.Event) map[string]string {
					sent = append(sent, ev)
					if len(sent) == 1 {
						return map[string]string{"A": "offline"}
					}
					return map[string]string{"A": ""}
				}) != 0 {
					t.Fatal("monitor run")
				}
				_, st := mustLoadMonitor(t, a)
				return st
			}
			st := run(0)
			const k = "shop/prod"
			if len(st.Pending[k]) != 1 || len(st.Pending[k][0].Keys) != 2 {
				t.Fatalf("%+v", st.Pending)
			}
			if legacy {
				st.Pending[k][0].Keys = nil
			}
			e.SilenceUntil = sys.now.Add(3 * time.Minute)
			if err := a.saveMonitor(&monitorConfig{Entries: []monitorEntry{e}}, &st); err != nil {
				t.Fatal(err)
			}
			u := sys.units["shop-api.service"]
			u.active, u.sub = "active", "running"
			st = run(time.Minute)
			if len(sent) != 1 || len(st.Pending[k]) != 1 || len(st.Pending[k][0].Keys) != 1 || st.Pending[k][0].Attempts != 1 {
				t.Fatalf("%+v %+v", sent, st.Pending)
			}
			events := readMonitorEvents(a.monitorDir(), "shop", "prod", 1)
			if len(events) != 1 || !events[0].Silenced || !strings.Contains(events[0].Lines[0], "合并未送达") {
				t.Fatalf("%+v", events)
			}
			st = run(3 * time.Minute)
			if len(st.Pending) != 0 || len(sent) != 2 || len(sent[1].Lines) != 1 || !strings.Contains(sent[1].Lines[0], "worker") {
				t.Fatal(st.Pending, sent)
			}
		})
	}
}

func TestNoticeNewProblemsBypassBackoffAndMergeRecovery(t *testing.T) {
	a := &Agent{Out: io.Discard, req: &proto.Request{FerryDir: t.TempDir()}}
	e := monitorEntry{MonitorSpec: proto.MonitorSpec{Project: "p", Target: "t", Channels: []proto.MonitorChannel{{Name: "a"}, {Name: "b"}}}}
	const key = "p/t"
	now := time.Now()
	later := now.Add(40 * time.Minute)
	pending := map[string][]pendingNotice{key: {{Action: "alert", At: now.Add(-time.Hour), Lines: []string{"down", "same"}, Keys: []string{"api", "other"}, Next: later, Attempts: 6, Remaining: map[string]string{"name:a": "a"}}}}
	var actions []string
	run := func(add, gone []noticeLine, fail bool) {
		t.Helper()
		pending = a.deliverNotices([]monitorEntry{e}, pending, map[string][]noticeLine{key: add}, map[string][]noticeLine{key: gone}, now, func(ch []proto.MonitorChannel, ev notify.Event) map[string]string {
			var names string
			result := map[string]string{}
			for _, c := range ch {
				names += c.Name
				result[c.Name] = ""
				if fail && c.Name == "a" {
					result[c.Name] = "timeout"
				}
			}
			actions = append(actions, names+" "+ev.Action+" "+strings.Join(ev.Lines, ";"))
			return result
		})
	}
	run([]noticeLine{{"disk", "same"}}, nil, true)
	list := pending[key]
	if len(list) != 2 || list[0].Attempts != 6 || !list[0].Next.Equal(later) || list[1].Attempts != 1 || len(list[1].Remaining) != 1 || len(actions) != 1 || actions[0] != "ab alert same" {
		t.Fatal(list, actions)
	}
	history := readMonitorEvents(a.monitorDir(), "p", "t", 1)
	if len(history) != 1 || history[0].Delivered || history[0].Channels["a"] != "timeout" || len(history[0].Channels) != 2 {
		t.Fatal(history)
	}
	run(nil, []noticeLine{{"api", "已恢复：down"}}, true)
	if len(actions) != 2 || !strings.HasPrefix(actions[1], "ab recovered 曾故障") || !strings.Contains(actions[1], "现已恢复") {
		t.Fatal(actions)
	}
	run([]noticeLine{{"api", "down again"}}, nil, false)
	if len(actions) != 3 || !strings.Contains(actions[2], "再次发生") || len(pending[key]) != 2 {
		t.Fatal(actions, pending)
	}
	now = now.Add(time.Minute)
	run(nil, nil, false)
	if len(actions) != 4 || actions[3] != "a alert same" || len(pending[key]) != 1 || pending[key][0].Attempts != 6 {
		t.Fatal(actions, pending)
	}
	now = later
	run(nil, nil, false)
	if len(actions) != 5 || actions[4] != "a alert same" || len(pending) != 0 {
		t.Fatal(actions, pending)
	}
}

func TestNoticeLegacyAmbiguousLinesAreHistorical(t *testing.T) {
	p := map[string][]pendingNotice{"p/t": {{Action: "alert", Lines: []string{"same", "known", "old"}}}}
	restoreNoticeKeys(p, map[string]proto.MonitorProblem{"p/t|1": {Text: "same"}, "p/t|2": {Text: "same"}, "p/t|3": {Text: "known"}, "other/t|3": {Text: "old"}})
	got := p["p/t"][0]
	if strings.Join(got.Keys, ",") != ",3," || !strings.Contains(got.Lines[0], "历史补发") || !strings.Contains(got.Lines[2], "历史补发") {
		t.Fatal(got)
	}
}
