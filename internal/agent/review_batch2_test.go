package agent

import (
	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
	"strings"
	"testing"
	"time"
)

func TestReviewProbeRollback(t *testing.T) {
	f := newFake(t)
	old := javaApp("Report")
	old.Health = proto.Health{TCP: "localhost:Report"}
	if r := deployReport(t, f, old, id1); r.code != 0 {
		t.Fatal(r.dump())
	}
	next := old
	next.Health.TCP = "localhost:wrong"
	if r := deployReport(t, f, next, id2); r.code == 0 || !strings.Contains(string(r.result.Data), "ROLLED_BACK") {
		t.Fatal(r.dump())
	}
	e := monitorEntry{Root: f.root}
	if h, ok := healthOf(e, old.Name, old.Unit); !ok || h.TCP != old.Health.TCP {
		t.Fatal(h)
	}
	next.Health = proto.Health{}
	if r := deployReport(t, f, next, id3); r.code != 0 {
		t.Fatal(r.dump())
	}
	if r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{next}, To: id1}); r.code != 0 {
		t.Fatal(r.dump())
	}
	if h, ok := healthOf(e, old.Name, old.Unit); !ok || h.TCP != old.Health.TCP {
		t.Fatal(h)
	}
}
func TestReviewScheduledAlerts(t *testing.T) {
	f, a := backupAgent(t)
	it := proto.BackupItem{Name: "archive", OnCalendar: "Sun *-*-* 03:00:00"}
	cfg := backupConfig{On: true, Items: []proto.BackupItem{it}, Project: "p", Target: "t", EnabledAt: map[string]time.Time{it.Name: f.Now().AddDate(0, 0, -9)}}
	if err := saveJSON0600(backupConfigPath(f.root), cfg); err != nil {
		t.Fatal(err)
	}
	if err := a.recordRun(f.root, it.Name, proto.BackupRun{Time: f.Now(), Reason: "手动", OK: true}); err != nil {
		t.Fatal(err)
	}
	if p := backupProblemsAt(f.root, "p", "t", f); len(p) != 2 {
		t.Fatal(p)
	}
	if err := a.recordRun(f.root, it.Name, proto.BackupRun{Time: f.Now(), Reason: "定时", OK: true}); err != nil {
		t.Fatal(err)
	}
	if p := backupProblemsAt(f.root, "p", "t", f); len(p) != 1 || !strings.Contains(p[0].Key, "timer") {
		t.Fatal(p)
	}
	if monitorAction(a, "p", "on") != 0 {
		t.Fatal(a.lastMsg)
	}
	f.unit(monitorUnit + ".timer").active = "inactive"
	c, st := mustLoadMonitor(t, a)
	if a.monitorStatus(c, st, "p/qa").TimerError == "" {
		t.Fatal("inactive monitor")
	}
}
func TestReviewDeliveryPolicy(t *testing.T) {
	orig := proto.BackupUpload{Endpoint: "https://a", Bucket: "b", Encrypt: true, Recipients: []string{"x", "y"}}
	q := []pendingUpload{{Item: "i", File: "archive", Policy: deliveryPolicy(&orig)}}
	next := orig
	items := []proto.BackupItem{{Name: "i", Upload: &next}}
	next.Recipients = []string{"y", "x"}
	if token, _ := deliveryChanges(q, items); token != "" {
		t.Fatal(token)
	}
	next.Bucket = "other"
	first, changes := deliveryChanges(q, items)
	if first == "" || len(changes) != 1 {
		t.Fatal(changes)
	}
	next.Encrypt = false
	second, _ := deliveryChanges(q, items)
	if first == second {
		t.Fatal("stale policy token")
	}
}
func TestReviewNoticeOrder(t *testing.T) {
	f, a := backupAgent(t)
	e := monitorEntry{MonitorSpec: proto.MonitorSpec{Project: "p", Target: "t", Channels: []proto.MonitorChannel{{Name: "a"}, {Name: "b"}}}}
	var pending map[string][]pendingNotice
	got := map[string]string{}
	for i := 0; i <= 3; i++ {
		add, gone := map[string][]noticeLine{}, map[string][]noticeLine{}
		if i == 0 {
			add["p/t"] = []noticeLine{{"api", "down"}, {"db", "other"}}
		}
		if i == 2 {
			gone["p/t"] = []noticeLine{{"api", "已恢复：down"}}
		}
		pending = a.deliverNotices([]monitorEntry{e}, pending, add, gone, f.Now().Add(time.Duration(i)*time.Minute), func(chs []proto.MonitorChannel, ev notify.Event) map[string]string {
			r := map[string]string{}
			for _, c := range chs {
				if c.Name == "a" && i < 2 {
					r[c.Name] = "offline"
				} else {
					r[c.Name] = ""
					got[c.Name] += ev.Action + " "
					if c.Name == "a" && ev.Action == "alert" && strings.Join(ev.Lines, ",") != "other" {
						t.Fatal("补发了已恢复的问题", ev.Lines)
					}
					if ev.Action == "recovered" && !strings.Contains(ev.Lines[0], "现已恢复") {
						t.Fatal(ev.Lines)
					}
				}
			}
			return r
		})
	}
	if len(pending) != 0 || got["a"] != "recovered alert " || got["b"] != "alert recovered " {
		t.Fatalf("%v %+v", got, pending)
	}
}

type ignoreDisable struct{ *fakeSys }

func (s ignoreDisable) Systemctl(args ...string) error {
	if len(args) > 0 && args[0] == "disable" {
		return nil
	}
	return s.fakeSys.Systemctl(args...)
}
func TestReviewTimerDisableMustTakeEffect(t *testing.T) {
	f, a := backupAgent(t)
	cfg := backupConfig{On: true, Project: "alpha", Target: "qa", Items: []proto.BackupItem{{Name: "db", OnCalendar: "daily"}}}
	if err := a.applyBackup(f.root, cfg); err != nil {
		t.Fatal(err)
	}
	if monitorAction(a, "alpha", "on") != 0 {
		t.Fatal(a.lastMsg)
	}
	a.Sys = ignoreDisable{f}
	cfg.On = false
	if err := a.applyBackup(f.root, cfg); err == nil {
		t.Fatal("timer still active")
	}
	if got, err := loadBackupConfig(f.root); err != nil || !got.On {
		t.Fatalf("backup %v %v", got, err)
	}
	if monitorAction(a, "alpha", "off") == 0 {
		t.Fatal("monitor timer still active")
	}
	if m, _, err := a.loadMonitor(); err != nil || len(m.Entries) != 1 {
		t.Fatalf("monitor %v %v", m, err)
	}
	a.Sys = f
	if err := a.applyBackup(f.root, cfg); err != nil {
		t.Fatal(err)
	}
	if monitorAction(a, "alpha", "off") != 0 {
		t.Fatal(a.lastMsg)
	}
}
