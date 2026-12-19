package agent

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
)

func TestPlan14MetricsRetrySilenceAndMounts(t *testing.T) {
	// 构造模拟 /proc 目录（stat / meminfo / loadavg / mounts / net/dev）
	proc := t.TempDir()
	_ = os.MkdirAll(filepath.Join(proc, "net"), 0o755)
	_ = os.WriteFile(filepath.Join(proc, "stat"), []byte("cpu  100 0 50 850 0 0 0 0 0 0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(proc, "meminfo"), []byte("MemTotal: 1000000 kB\nMemAvailable: 400000 kB\n"), 0o644)
	_ = os.WriteFile(filepath.Join(proc, "loadavg"), []byte("0.50 0.40 0.30 1/100 123\n"), 0o644)
	_ = os.WriteFile(filepath.Join(proc, "net", "dev"), []byte("Inter-|\n face |\n  lo: 99999 0 0 0 0 0 0 0 99999 0\n  eth0: 10000 0 0 0 0 0 0 0 20000 0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(proc, "mounts"), []byte(
		"/dev/sda1 / ext4 rw 0 0\n"+
			"/dev/sdb1 /data ext4 rw 0 0\n"+
			"tmpfs /run tmpfs rw 0 0\n"+
			"overlay /var/lib/docker/overlay2/abc overlay rw 0 0\n",
	), 0o644)

	oldProc, oldStat := procDir, monitorStatMount
	procDir = proc
	monitorStatMount = func(mp string) (mountStat, error) {
		if mp == "/data" {
			// 容量 50%，但 inode 占用 95%（触发 inode 告警）
			return mountStat{bsize: 4096, blocks: 1000, bfree: 500, bavail: 500, files: 1000, ffree: 50}, nil
		}
		return mountStat{bsize: 4096, blocks: 1000, bfree: 700, bavail: 700, files: 1000, ffree: 900}, nil
	}
	t.Cleanup(func() { procDir, monitorStatMount = oldProc, oldStat })

	ferryDir := t.TempDir()
	root := t.TempDir()
	sys := newFake(t)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	sys.now = t0

	// 1. 打开监控并确认全挂载点 inode 告警检出
	var buf bytes.Buffer
	a := &Agent{Sys: sys, Out: &buf, req: &proto.Request{Proto: proto.Version, Root: root, FerryDir: ferryDir}, appRoots: map[string]string{}}
	cfg := monitorConfig{
		Entries: []monitorEntry{{
			MonitorSpec: proto.MonitorSpec{
				Project: "shop", Target: "prod", Host: "10.0.0.1",
				IntervalMin: 5, DiskPct: 90, InodePct: 90, CertDays: 14, MemPct: 90, LoadX: 2,
				Channels: []proto.MonitorChannel{{Name: "ops", Kind: "webhook", URL: "https://example.invalid"}},
			},
			Root: root,
		}},
	}
	if err := a.saveMonitor(&cfg, &monitorState{Problems: map[string]proto.MonitorProblem{}, UnitSince: map[string]string{}}); err != nil {
		t.Fatal(err)
	}

	// 2. 第一轮：模拟全部渠道发送失败 → 必须进入 Pending 队列而不丢告警
	failSend := func([]proto.MonitorChannel, notify.Event) map[string]string {
		return map[string]string{"ops": "network timeout"}
	}
	if rc := a.monitorRun(failSend); rc != 0 {
		t.Fatalf("monitorRun 失败: %d %s", rc, buf.String())
	}
	_, st := mustLoadMonitor(t, a)
	if len(st.Problems) == 0 {
		t.Fatal("预期检出 /data inode >= 90% 告警")
	}
	if len(st.Pending["shop/prod"]) != 1 {
		t.Fatalf("渠道发送失败时必须保留到 Pending 队列等待补发: %+v", st.Pending)
	}

	// 3. 推进 5 分钟，更新 /proc/stat & /proc/net/dev，第二轮发送恢复正常 → 必须自动补发第一轮失败的告警并清空 Pending，且 metrics.jsonl 算出 CPU% 和网速
	sys.now = t0.Add(5 * time.Minute)
	_ = os.WriteFile(filepath.Join(proc, "stat"), []byte("cpu  300 0 150 1550 0 0 0 0 0 0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(proc, "net", "dev"), []byte("Inter-|\n face |\n  lo: 99999 0 0 0 0 0 0 0 99999 0\n  eth0: 310000 0 0 0 0 0 0 0 620000 0\n"), 0o644)
	var delivered []notify.Event
	okSend := func(_ []proto.MonitorChannel, ev notify.Event) map[string]string {
		delivered = append(delivered, ev)
		return map[string]string{"ops": ""}
	}
	if rc := a.monitorRun(okSend); rc != 0 {
		t.Fatalf("第二轮 monitorRun 失败: %d", rc)
	}
	if len(delivered) != 1 || !strings.Contains(strings.Join(delivered[0].Lines, " "), "inode") {
		t.Fatalf("第二轮应补发首轮失败的 inode 告警: %+v", delivered)
	}
	_, st2 := mustLoadMonitor(t, a)
	if len(st2.Pending) != 0 {
		t.Fatalf("补发成功后 Pending 应清空: %+v", st2.Pending)
	}

	// 4. 查询 metrics：应有 2 个采样点，第二个采样点包含正的 CPU% 与网络吞吐（1000 B/s rx, 2000 B/s tx）
	samples := readMetricSamples(a.monitorDir(), "24h", sys.now)
	if len(samples) != 2 {
		t.Fatalf("预期 2 条历史指标，实际 %d", len(samples))
	}
	last := samples[1]
	if last.CPUPct <= 0 || last.MemPct != 60 || last.NetRxBps != 1000 || last.NetTxBps != 2000 {
		t.Fatalf("第二条指标采样不符预期: %+v", last)
	}

	// 5. 维护静默：静默 60 分钟后，即使问题恢复也不应外发群消息，但会记入 events.jsonl（silenced=true）
	buf.Reset()
	a.req.Monitor = &proto.MonitorSpec{Action: "silence", Project: "shop", Target: "prod", SilenceMinutes: 60, SilenceReason: "磁盘清理维护"}
	if rc := a.monitor(); rc != proto.CodeOK {
		t.Fatalf("silence 失败: %d %s", rc, buf.String())
	}
	monitorStatMount = func(mp string) (mountStat, error) {
		return mountStat{bsize: 4096, blocks: 1000, bfree: 700, bavail: 700, files: 1000, ffree: 900}, nil
	}
	delivered = nil
	sys.now = t0.Add(10 * time.Minute)
	if rc := a.monitorRun(okSend); rc != 0 {
		t.Fatalf("静默期 monitorRun 失败: %d", rc)
	}
	if len(delivered) != 0 {
		t.Fatalf("静默期内不应外发群通知: %+v", delivered)
	}
	events := readMonitorEvents(a.monitorDir(), "shop", "prod", 10)
	if len(events) == 0 || !events[0].Silenced || events[0].Action != "recovered" {
		b, _ := json.Marshal(events)
		t.Fatalf("静默期恢复事件应记为 silenced=true: %s", b)
	}
}
