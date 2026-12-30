package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

const (
	metricsRetention = 7 * 24 * time.Hour
	metricsMaxLines  = 2500
	metricsPruneAt   = 2650
	eventsMaxLines   = 500
	eventsPruneAt    = 550
)

// monitorStatMount 磁盘和 inode 监控使用的 Statfs 钩子（测试可替换）。
var monitorStatMount = statMount

// isMonitorSkipFS 不纳入全分区告警的只读镜像/容器层/虚拟文件系统。
func isMonitorSkipFS(fsType string) bool {
	if isServerPseudoFS(fsType) || isTemporaryFS(fsType) {
		return true
	}
	switch fsType {
	case "squashfs", "overlay", "iso9660", "udf", "erofs":
		return true
	}
	return false
}

// readRealMountsForMonitor 读取全部真实物理/数据挂载点（按设备去重取最短路径，跳过 tmpfs/squashfs/overlay）。
func readRealMountsForMonitor(proc string, now time.Time) []proto.ServerMount {
	p := &serverInfoProbe{
		proc:         proc,
		mountTimeout: 5 * time.Second,
		now:          func() time.Time { return now },
		statMount:    monitorStatMount,
	}
	mounts, _ := p.readMounts()
	var out []proto.ServerMount
	seenDev := map[string]int{}
	for _, m := range mounts {
		if isMonitorSkipFS(m.FSType) || m.Total == 0 {
			continue
		}
		// 跳过明显属于容器/snap 的只读运行时挂载路径
		if strings.HasPrefix(m.Path, "/snap/") || strings.HasPrefix(m.Path, "/run/") || strings.HasPrefix(m.Path, "/sys/") || strings.HasPrefix(m.Path, "/proc/") {
			continue
		}
		if strings.HasPrefix(m.Device, "/") {
			if idx, ok := seenDev[m.Device]; ok {
				if len(m.Path) < len(out[idx].Path) {
					out[idx] = m
				}
				continue
			}
			seenDev[m.Device] = len(out)
		}
		out = append(out, m)
	}
	return out
}

// diskAndInodeFindings 检查磁盘容量与 inode 使用率；返回告警与全部检测分区中的最高容量使用率。
func (a *Agent) diskAndInodeFindings(entries []monitorEntry, now time.Time) ([]finding, int) {
	var out []finding
	maxPct, maxInodePct := 99, 99
	allMounts := true
	paths := []string{"/"}
	for _, e := range entries {
		paths = append(paths, e.Root)
		maxPct = min(maxPct, clamp(e.DiskPct, 90, 50, 99))
		maxInodePct = min(maxInodePct, clamp(e.InodePct, 90, 50, 99))
		if e.AllMounts != nil && !*e.AllMounts {
			allMounts = false
		}
	}

	seenMount := map[string]bool{}
	highestDiskPct := 0

	// 1. 若开启全分区扫描（默认），先检查所有真实挂载点的容量与 inode
	if allMounts {
		for _, m := range readRealMountsForMonitor(procDir, now) {
			seenMount[m.Path] = true
			if m.Usage != nil {
				pct := int(math.Round(*m.Usage))
				if pct > highestDiskPct {
					highestDiskPct = pct
				}
				if pct >= maxPct {
					out = append(out, finding{proto.MonitorProblem{
						Key:   "disk:" + m.Path,
						Level: "bad",
						Text:  fmt.Sprintf("磁盘 %s 用了 %d%%，只剩 %s", m.Path, pct, sizeText(int64(m.Available))),
					}, ""})
				}
			}
			if m.InodesUsage != nil && m.Inodes > 0 {
				ipct := int(math.Round(*m.InodesUsage))
				if ipct >= maxInodePct {
					freeInodes := m.Inodes - min(m.InodesUsed, m.Inodes)
					out = append(out, finding{proto.MonitorProblem{
						Key:   "inode:" + m.Path,
						Level: "bad",
						Text:  fmt.Sprintf("磁盘 %s 的 inode 用了 %d%%（仅剩 %d 个，小文件过多会导致无法写入）", m.Path, ipct, freeInodes),
					}, ""})
				}
			}
		}
	}

	// 2. 兜底检查 / 与各项目 root（兼容非 Linux / 模拟测试或关闭 AllMounts）
	for _, p := range paths {
		if p == "" {
			continue
		}
		mount, pct, free, err := diskUsage(p)
		if err != nil || seenMount[mount] {
			continue
		}
		seenMount[mount] = true
		if pct > highestDiskPct {
			highestDiskPct = pct
		}
		if pct >= maxPct {
			out = append(out, finding{proto.MonitorProblem{
				Key:   "disk:" + mount,
				Level: "bad",
				Text:  fmt.Sprintf("磁盘 %s 用了 %d%%，只剩 %s", mount, pct, sizeText(int64(free))),
			}, ""})
		}
	}
	return out, highestDiskPct
}

// readLoadAvgs 读取 /proc/loadavg 的 1 / 5 / 15 分钟平均负载。
func readLoadAvgs(proc string) (l1, l5, l15 float64) {
	b, err := os.ReadFile(filepath.Join(proc, "loadavg"))
	if err != nil {
		return 0, 0, 0
	}
	f := strings.Fields(string(b))
	if len(f) >= 3 {
		l1, _ = strconv.ParseFloat(f[0], 64)
		l5, _ = strconv.ParseFloat(f[1], 64)
		l15, _ = strconv.ParseFloat(f[2], 64)
	}
	return l1, l5, l15
}

// readNetDevBytes 读取 /proc/net/dev 除 lo 外所有网卡累计收发字节数。
func readNetDevBytes(proc string) (rx, tx uint64, ok bool) {
	b, err := os.ReadFile(filepath.Join(proc, "net", "dev"))
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		iface, rest, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		iface = strings.TrimSpace(iface)
		if iface == "" || iface == "lo" {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 9 {
			continue
		}
		r, err1 := strconv.ParseUint(fields[0], 10, 64)
		t, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 == nil && err2 == nil {
			rx += r
			tx += t
			ok = true
		}
	}
	return rx, tx, ok
}

// collectMetricSample 采集本次轻量系统指标快照，同时返回最新 CPU 与网卡基线供下次差值计算。
func collectMetricSample(proc string, st *monitorState, now time.Time, diskMaxPct, problemCount int) (proto.MetricSample, []string, uint64, uint64) {
	s := proto.MetricSample{
		TS:           now.Unix(),
		DiskMaxPct:   diskMaxPct,
		ProblemCount: problemCount,
	}
	curCPU := readCPUStat(proc)
	if len(st.PrevCPU) > 0 && len(curCPU) > 0 {
		if pct := calcCPUUsage(st.PrevCPU, curCPU); pct != nil {
			s.CPUPct = *pct
		}
	}
	if totalKB, availKB, hasAvail := memInfoKB(filepath.Join(proc, "meminfo")); totalKB > 0 && hasAvail {
		usedKB := totalKB - min(max(availKB, 0), totalKB)
		s.MemPct = math.Round(float64(usedKB)*1000/float64(totalKB)) / 10
	}
	s.Load1, s.Load5, s.Load15 = readLoadAvgs(proc)

	curRx, curTx, netOK := readNetDevBytes(proc)
	if netOK && !st.PrevSampleAt.IsZero() {
		dt := now.Sub(st.PrevSampleAt).Seconds()
		if dt >= 1 && dt <= 24*3600 {
			if curRx >= st.PrevNetRx {
				s.NetRxBps = int64(float64(curRx-st.PrevNetRx) / dt)
			}
			if curTx >= st.PrevNetTx {
				s.NetTxBps = int64(float64(curTx-st.PrevNetTx) / dt)
			}
		}
	}
	return s, curCPU, curRx, curTx
}

func metricsFilePath(dir string) string { return filepath.Join(dir, "metrics.jsonl") }
func eventsFilePath(dir string) string  { return filepath.Join(dir, "events.jsonl") }

// appendMetricSample 追加一条轻量指标，超限时按 7 天与 2500 条上限原子裁剪。
func appendMetricSample(dir string, s proto.MetricSample, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	p := metricsFilePath(dir)
	line, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(line, '\n'))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	return pruneMetricsIfNeeded(p, now)
}

func pruneMetricsIfNeeded(p string, now time.Time) error {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	var raw [][]byte
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 8<<10), 256<<10)
	for sc.Scan() {
		b := bytesTrimSpace(sc.Bytes())
		if len(b) > 0 {
			cp := make([]byte, len(b))
			copy(cp, b)
			raw = append(raw, cp)
		}
	}
	_ = f.Close()

	cutoff := now.Add(-metricsRetention).Unix()
	needPrune := len(raw) > metricsPruneAt
	if !needPrune && len(raw) > 0 {
		var first proto.MetricSample
		if json.Unmarshal(raw[0], &first) == nil && first.TS > 0 && first.TS < now.Add(-8*24*time.Hour).Unix() {
			needPrune = true
		}
	}
	if !needPrune {
		return nil
	}
	var kept [][]byte
	for _, b := range raw {
		var item proto.MetricSample
		if json.Unmarshal(b, &item) == nil && item.TS >= cutoff {
			kept = append(kept, b)
		}
	}
	if len(kept) > metricsMaxLines {
		kept = kept[len(kept)-metricsMaxLines:]
	}
	var out []byte
	for _, b := range kept {
		out = append(out, b...)
		out = append(out, '\n')
	}
	return writeFileAtomic(p, out, 0o600)
}

func readMetricSamples(dir, rng string, now time.Time) []proto.MetricSample {
	window := 24 * time.Hour
	if rng == "7d" {
		window = 7 * 24 * time.Hour
	}
	cutoff := now.Add(-window).Unix()
	f, err := os.Open(metricsFilePath(dir))
	if err != nil {
		return []proto.MetricSample{}
	}
	defer f.Close()
	out := []proto.MetricSample{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 8<<10), 256<<10)
	for sc.Scan() {
		var s proto.MetricSample
		if json.Unmarshal(sc.Bytes(), &s) == nil && s.TS >= cutoff {
			out = append(out, s)
		}
	}
	return out
}

func appendMonitorEvent(dir string, ev proto.MonitorEvent) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	p := eventsFilePath(dir)
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(line, '\n'))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	// 超出上限时裁剪至最近 eventsMaxLines 条
	rf, err := os.Open(p)
	if err != nil {
		return nil
	}
	var raw [][]byte
	sc := bufio.NewScanner(rf)
	sc.Buffer(make([]byte, 8<<10), 256<<10)
	for sc.Scan() {
		b := bytesTrimSpace(sc.Bytes())
		if len(b) > 0 {
			cp := make([]byte, len(b))
			copy(cp, b)
			raw = append(raw, cp)
		}
	}
	_ = rf.Close()
	if len(raw) <= eventsPruneAt {
		return nil
	}
	kept := raw[len(raw)-eventsMaxLines:]
	var out []byte
	for _, b := range kept {
		out = append(out, b...)
		out = append(out, '\n')
	}
	return writeFileAtomic(p, out, 0o600)
}

func readMonitorEvents(dir, project, target string, limit int) []proto.MonitorEvent {
	if limit <= 0 {
		limit = 30
	}
	f, err := os.Open(eventsFilePath(dir))
	if err != nil {
		return nil
	}
	defer f.Close()
	var all []proto.MonitorEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 8<<10), 256<<10)
	for sc.Scan() {
		var ev proto.MonitorEvent
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		if project != "" && ev.Project != "" && ev.Project != project {
			continue
		}
		if target != "" && ev.Target != "" && ev.Target != target {
			continue
		}
		all = append(all, ev)
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	slices.Reverse(all) // 最新在前
	return all
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
