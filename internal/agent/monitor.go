package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
)

// 服务器监控（ferry monitor）：服务器上的 ferry-monitor.timer 每隔几分钟运行 <ferryDir>/ferry-monitor monitor-run，检查
//
//	应用停了、启动失败在反复重启、不是部署引起的重启   （Ferry 生成的单元，按单元文件里的 project=、target=）
//	磁盘快满了                                         （/ 和各部署目录所在的分区）
//	HTTPS 证书快到期、一直是临时证书                   （.ferry/apps/*/tls）
//	防火墙被关了、新出现对外开放的端口
//
// 问题出现时、恢复时各发一次通知（发到开监控时选的地方），不会每次检查都发。
//
//	<ferryDir>/monitor/config.json   各「项目 / 目标」的设置和通知地址（只有 root 能读）
//	<ferryDir>/monitor/state.json    上次检查的时间、现在的问题、单元的启动时间、对外开放的端口

const monitorUnit = "ferry-monitor"

type monitorEntry struct {
	proto.MonitorSpec
	EnabledAt     time.Time `json:"enabledAt,omitzero"`
	Root          string    `json:"root"`
	SilenceUntil  time.Time `json:"silenceUntil,omitzero"`
	SilenceReason string    `json:"silenceReason,omitempty"`
}

type monitorConfig struct {
	Entries []monitorEntry `json:"entries"`
}

type noticeLine struct {
	Key  string // 空键为一次性事件，不和别的事件合并
	Text string
}

type pendingNotice struct {
	Keys      []string          `json:"keys,omitempty"`      // 与 Lines 一一对应，旧版只有 Lines
	Remaining map[string]string `json:"remaining,omitempty"` // 渠道标识 → 名称，不保存凭据
	Dropped   map[string]string `json:"dropped,omitempty"`   // 已移除/永久放弃的渠道名 → 原因
	Attempts  int               `json:"attempts,omitempty"`
	Next      time.Time         `json:"next,omitzero"`
	Action    string            `json:"action"` // alert | recovered
	Lines     []string          `json:"lines"`
	At        time.Time         `json:"at"`
}

type monitorState struct {
	LastRun   time.Time                       `json:"lastRun"`
	Problems  map[string]proto.MonitorProblem `json:"problems"`  // 键：<项目>/<目标>|<问题>
	UnitSince map[string]string               `json:"unitSince"` // 单元 → 上次看到的启动时间和主进程号
	Ports     []string                        `json:"ports"`     // 对外开放的端口（8080/tcp），第一次检查时记下
	FwActive  *bool                           `json:"fwActive,omitempty"`
	// PingErrors 上次访问各心跳地址的结果（地址 → 错误；成功的不记）
	PingErrors map[string]string `json:"pingErrors,omitempty"`
	// Pending 发送失败待重试的通知（按 <项目>/<目标> 分组，绝不静默丢告警）
	Pending    map[string][]pendingNotice `json:"pending,omitempty"`
	Suppressed map[string]bool            `json:"suppressed,omitempty"` // 静默期间新增且尚未发出的持续性问题
	// 上次采样的 CPU 与网卡累计字节基线（计算区间 CPU% 与网络吞吐）
	PrevCPU      []string  `json:"prevCpu,omitempty"`
	PrevNetRx    uint64    `json:"prevNetRx,omitempty"`
	PrevNetTx    uint64    `json:"prevNetTx,omitempty"`
	PrevSampleAt time.Time `json:"prevSampleAt,omitzero"`
}

func (a *Agent) monitorDir() string { return filepath.Join(a.ferryDir(), "monitor") }

func readJSON(p string, v any) bool {
	b, err := os.ReadFile(p)
	return err == nil && json.Unmarshal(b, v) == nil
}

// 只有文件确实不存在，才能按首次使用处理。解析错误不能带出通知凭据。
func readOptionalJSON(path, kind string, dst any) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取%s失败：%w", kind, err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s %s 不是普通文件，请检查", kind, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf("读取%s失败：%w", kind, err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return false, fmt.Errorf("%s %s 损坏，请修复后重试", kind, path)
	}
	return true, nil
}

func (a *Agent) loadMonitor() (monitorConfig, monitorState, error) {
	var c monitorConfig
	var st monitorState
	path := filepath.Join(a.monitorDir(), "config.json")
	found, err := readOptionalJSON(path, "监控配置", &c)
	if err != nil {
		return monitorConfig{}, monitorState{}, err
	}
	if !found {
		// 定时器仍在运行时丢了配置，也不能当作从未启用。
		if monitorTimerInUse(a.Sys.UnitProps(monitorUnit + ".timer")) {
			return monitorConfig{}, monitorState{}, fmt.Errorf("监控定时器仍在使用，配置 %s 缺失，请恢复原文件", path)
		}
	} else if c.Entries == nil {
		return monitorConfig{}, monitorState{}, fmt.Errorf("监控配置 %s 缺少有效的 entries 列表，请修复后重试", path)
	}
	keys := make(map[string]bool, len(c.Entries))
	for i, e := range c.Entries {
		key := entryKey(e.Project, e.Target)
		if strings.TrimSpace(e.Project) == "" || strings.TrimSpace(e.Target) == "" || strings.TrimSpace(e.Root) == "" || keys[key] {
			return monitorConfig{}, monitorState{}, fmt.Errorf("监控配置 %s 第 %d 项信息不完整或重复，请修复后重试", path, i+1)
		}
		keys[key] = true
		if err := validateMonitorChannels(e.Channels); err != nil {
			return monitorConfig{}, monitorState{}, fmt.Errorf("监控配置 %s 第 %d 项错误：%w", path, i+1, err)
		}
	}
	path = filepath.Join(a.monitorDir(), "state.json")
	found, err = readOptionalJSON(path, "监控状态", &st)
	if err != nil {
		return monitorConfig{}, monitorState{}, err
	}
	if !found {
		st.Problems = map[string]proto.MonitorProblem{}
		st.UnitSince = map[string]string{}
	} else if st.Problems == nil || st.UnitSince == nil {
		return monitorConfig{}, monitorState{}, fmt.Errorf("监控状态 %s 缺少问题记录或单元状态，请修复后重试", path)
	}
	return c, st, nil
}

// 所有项目和 monitor-run 共用同一对文件。读改写期间互斥，防止旧快照覆盖另一项目的变更。
func (a *Agent) lockMonitor() (func(), error) {
	if err := os.MkdirAll(a.monitorDir(), 0o700); err != nil {
		return nil, err
	}
	return a.Sys.Lock(filepath.Join(a.monitorDir(), "lock"), 5*time.Second)
}

func (a *Agent) saveMonitor(c *monitorConfig, st *monitorState) error {
	// 监控采集、通知可能耗时较长，保留期间被外部改坏的原件。
	if _, _, err := a.loadMonitor(); err != nil {
		return err
	}
	if c != nil {
		if err := saveJSON0600(filepath.Join(a.monitorDir(), "config.json"), c); err != nil {
			return err
		}
	}
	if st != nil {
		return saveJSON0600(filepath.Join(a.monitorDir(), "state.json"), st)
	}
	return nil
}

func entryKey(project, target string) string { return project + "/" + target }

// 配置加载和开启监控使用同一套验证，避免写出自己无法读取的配置。
func validateMonitorChannels(channels []proto.MonitorChannel) error {
	if len(channels) == 0 {
		return fmt.Errorf("没有选告警发到哪（在设置 → 通知里添加）")
	}
	distinguishChannels(channels)
	ids := map[string]bool{}
	for _, c := range channels {
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Kind) == "" || strings.TrimSpace(c.URL) == "" {
			return fmt.Errorf("告警渠道信息不完整，请检查通知设置")
		}
		if ids[noticeKey(c)] {
			return fmt.Errorf("告警渠道标识重复，请检查通知设置")
		}
		ids[noticeKey(c)] = true
	}
	return nil
}

// monitor 命令：开、关、查看、立即检查、发测试告警。
func (a *Agent) monitor() int {
	m := a.req.Monitor
	if m == nil || strings.TrimSpace(m.Project) == "" || strings.TrimSpace(m.Target) == "" {
		return a.result(proto.CodeBadInput, "缺少监控的设置", nil)
	}
	switch m.Action {
	case "on", "off", "silence", "unsilence":
		unlock, err := a.lockMonitor()
		if err != nil {
			return a.result(proto.CodeFailed, "监控配置加锁失败："+err.Error(), nil)
		}
		defer unlock()
	}
	cfg, st, err := a.loadMonitor()
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	key := entryKey(m.Project, m.Target)
	idx := slices.IndexFunc(cfg.Entries, func(e monitorEntry) bool { return entryKey(e.Project, e.Target) == key })
	switch m.Action {
	case "on":
		if strings.TrimSpace(a.req.Root) == "" {
			return a.result(proto.CodeBadInput, "缺少监控的部署目录", nil)
		}
		if err := validateMonitorChannels(m.Channels); err != nil {
			return a.result(proto.CodeBadInput, err.Error(), nil)
		}
		if m.PingURL != "" && !validPingURL(m.PingURL) {
			return a.result(proto.CodeBadInput, "心跳地址要以 http:// 或 https:// 开头", nil)
		}
		e := monitorEntry{MonitorSpec: *m, Root: a.req.Root, EnabledAt: a.Sys.Now()}
		e.Action = ""
		e.IntervalMin = clamp(e.IntervalMin, 5, 1, 1440)
		e.DiskPct = clamp(e.DiskPct, 90, 50, 99)
		e.InodePct = clamp(e.InodePct, 90, 50, 99)
		e.CertDays = clamp(e.CertDays, 14, 1, 60)
		e.MemPct = clamp(e.MemPct, 90, 50, 99)
		e.LoadX = clamp(e.LoadX, 2, 1, 100)
		if idx >= 0 {
			// 更新设置时保留正在生效的维护静默窗口
			e.SilenceUntil = cfg.Entries[idx].SilenceUntil
			e.SilenceReason = cfg.Entries[idx].SilenceReason
			cfg.Entries[idx] = e
		} else {
			cfg.Entries = append(cfg.Entries, e)
		}
		if err := a.saveMonitor(&cfg, nil); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		if err := a.installMonitorTimer(cfg); err != nil {
			return a.result(proto.CodeFailed, "装定时器失败："+err.Error(), nil)
		}
		a.info(proto.EvInfo, "", "监控已打开：每 %d 分钟检查一次，有问题发到 %s", e.IntervalMin, channelNames(e.Channels))
	case "off":
		if idx >= 0 {
			delete(st.Pending, key)
			cfg.Entries = slices.Delete(cfg.Entries, idx, idx+1)
			for k := range st.Problems {
				if strings.HasPrefix(k, key+"|") {
					delete(st.Problems, k)
					delete(st.Suppressed, k)
				}
			}
			// 定时器更新失败时保留原项目及其待发通知，允许重试关闭。
			if err := a.installMonitorTimer(cfg); err != nil {
				return a.result(proto.CodeFailed, err.Error(), nil)
			}
			if err := a.saveMonitor(&cfg, &st); err != nil {
				// 文件写入可能只完成了一部分，按当前磁盘配置恢复调度。
				if actual, _, readErr := a.loadMonitor(); readErr == nil {
					err = errors.Join(err, a.installMonitorTimer(actual))
				}
				return a.result(proto.CodeFailed, err.Error(), nil)
			}
		} else if cfg.Entries != nil && len(cfg.Entries) == 0 && monitorTimerInUse(a.Sys.UnitProps(monitorUnit+".timer")) {
			// 只有成功读取了空配置才可清理残留。配置缺失、损坏由 loadMonitor 拦截。
			if err := a.installMonitorTimer(cfg); err != nil {
				return a.result(proto.CodeFailed, err.Error(), nil)
			}
		}
		a.info(proto.EvInfo, "", "监控已关闭")
	case "check":
		e := monitorEntry{MonitorSpec: *m, Root: a.req.Root}
		if idx >= 0 {
			e = cfg.Entries[idx]
			if len(m.Apps) > 0 {
				e.Apps = m.Apps // 项目里最新的健康检查
			}
		}
		e.DiskPct, e.InodePct, e.CertDays = clamp(e.DiskPct, 90, 50, 99), clamp(e.InodePct, 90, 50, 99), clamp(e.CertDays, 14, 1, 60)
		probs, _ := a.monitorCheck([]monitorEntry{e}, &monitorState{UnitSince: map[string]string{}})
		out := proto.MonitorStatus{On: idx >= 0, Problems: []proto.MonitorProblem{}}
		for _, p := range probs {
			out.Problems = append(out.Problems, p.MonitorProblem)
		}
		return a.result(proto.CodeOK, "", out)
	case "test":
		if idx < 0 {
			return a.result(proto.CodeBadInput, "这台服务器上还没打开监控", nil)
		}
		e := cfg.Entries[idx]
		ev := notify.Event{Action: "alert", Project: e.Project, Target: e.Target, Host: e.Host, Time: a.Sys.Now(),
			Lines: []string{"这是一条测试告警：服务器上的 Ferry 能把告警发到这里。"}}
		out := proto.MonitorStatus{On: true, Problems: []proto.MonitorProblem{}, Sent: a.sendAlert(e.Channels, ev)}
		return a.result(proto.CodeOK, "", out)
	case "metrics":
		rng := m.Range
		if rng != "7d" {
			rng = "24h"
		}
		res := proto.MonitorMetricsResult{
			Range:   rng,
			Samples: readMetricSamples(a.monitorDir(), rng, a.Sys.Now()),
			Events:  readMonitorEvents(a.monitorDir(), m.Project, m.Target, 50),
		}
		return a.result(proto.CodeOK, "", res)
	case "silence":
		if idx < 0 {
			return a.result(proto.CodeBadInput, "这台服务器上还没打开监控", nil)
		}
		mins := m.SilenceMinutes
		if mins <= 0 || mins > 30*24*60 {
			return a.result(proto.CodeBadInput, "静默时长需在 1 分钟到 30 天之间", nil)
		}
		until := a.Sys.Now().Add(time.Duration(mins) * time.Minute)
		cfg.Entries[idx].SilenceUntil = until
		cfg.Entries[idx].SilenceReason = strings.TrimSpace(m.SilenceReason)
		if err := a.saveMonitor(&cfg, nil); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		a.info(proto.EvInfo, "", "告警已静默至 %s", until.Local().Format("2006-01-02 15:04"))
	case "unsilence":
		if idx < 0 {
			return a.result(proto.CodeBadInput, "这台服务器上还没打开监控", nil)
		}
		cfg.Entries[idx].SilenceUntil = time.Time{}
		cfg.Entries[idx].SilenceReason = ""
		if err := a.saveMonitor(&cfg, nil); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		a.info(proto.EvInfo, "", "已解除告警静默")
	}
	return a.result(proto.CodeOK, "", a.monitorStatus(cfg, st, key))
}

func clamp(v, def, lo, hi int) int {
	if v <= 0 {
		return def
	}
	return min(max(v, lo), hi)
}

func channelNames(cs []proto.MonitorChannel) string {
	var n []string
	for _, c := range cs {
		n = append(n, c.Name)
	}
	return strings.Join(n, "、")
}

func (a *Agent) monitorStatus(cfg monitorConfig, st monitorState, key string) proto.MonitorStatus {
	now := a.Sys.Now()
	out := proto.MonitorStatus{Problems: []proto.MonitorProblem{}, LastRun: st.LastRun}
	if cfg.Entries != nil && len(cfg.Entries) == 0 && monitorTimerInUse(a.Sys.UnitProps(monitorUnit+".timer")) {
		out.TimerError = "没有启用监控的项目，但监控定时器仍在使用，请重试关闭"
	}
	project, target, _ := strings.Cut(key, "/")
	for _, e := range cfg.Entries {
		if entryKey(e.Project, e.Target) == key {
			out.On, out.IntervalMin, out.DiskPct, out.CertDays = true, e.IntervalMin, e.DiskPct, e.CertDays
			p := a.Sys.UnitProps(monitorUnit + ".timer")
			out.TimerError = timerFault(p)
			if out.TimerError == "" {
				out.Next = monitorNext(p, now, sinceBoot)
				base := st.LastRun
				if e.EnabledAt.After(base) {
					base = e.EnabledAt
				}
				if base.IsZero() {
					if fi, err := os.Stat(filepath.Join(a.monitorDir(), "config.json")); err == nil {
						base = fi.ModTime()
					}
				}
				interval := time.Duration(monitorInterval(cfg)) * time.Minute
				if !base.IsZero() && now.After(base.Add(interval+max(interval, 2*time.Minute))) {
					out.TimerError = "监控检查已逾期，请检查定时器和监控服务日志"
				}
			}
			out.InodePct = clamp(e.InodePct, 90, 50, 99)
			out.AllMounts = e.AllMounts
			out.MemPct, out.LoadX, out.PingURL = clamp(e.MemPct, 90, 50, 99), clamp(e.LoadX, 2, 1, 100), e.PingURL
			if e.PingURL != "" {
				out.PingError = st.PingErrors[e.PingURL]
			}
			if !e.SilenceUntil.IsZero() && now.Before(e.SilenceUntil) {
				out.SilencedUntil = e.SilenceUntil
				out.SilenceReason = e.SilenceReason
			}
			for _, c := range e.Channels {
				out.Channels = append(out.Channels, c.Name)
			}
		}
	}
	out.PendingCount = len(st.Pending[key])
	out.RecentEvents = readMonitorEvents(a.monitorDir(), project, target, 20)
	keys := make([]string, 0, len(st.Problems))
	for k := range st.Problems {
		if strings.HasPrefix(k, key+"|") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		out.Problems = append(out.Problems, st.Problems[k])
	}
	return out
}

func monitorTimerInUse(p UnitProps) bool {
	return isRunning(p) || p.Enabled == "enabled" || p.Enabled == "enabled-runtime"
}

func monitorNext(p UnitProps, now time.Time, readUptime func() (time.Duration, bool)) string {
	if next := sdNext(p.NextElapse); next != "" {
		return next
	}
	if us, ok := sdTimespan(p.NextMonotonic); ok && us > 0 {
		if uptime, ok := readUptime(); ok {
			return now.Add(time.Duration(us)*time.Microsecond - uptime).Local().Format("Mon 2006-01-02 15:04:05 MST")
		}
	}
	return ""
}

func monitorInterval(cfg monitorConfig) int {
	interval := 1440
	for _, e := range cfg.Entries {
		interval = min(interval, clamp(e.IntervalMin, 5, 1, 1440))
	}
	return interval
}

// installMonitorTimer 装上（或去掉）定时器：间隔取各项目里最短的。没有项目开着就停掉。
func (a *Agent) installMonitorTimer(cfg monitorConfig) error {
	if len(cfg.Entries) == 0 {
		p := a.Sys.UnitProps(monitorUnit + ".timer")
		if !monitorTimerInUse(p) && !exists(a.unitPath(monitorUnit+".timer")) {
			return nil
		}
		return a.disableTimer(monitorUnit + ".timer")
	}
	interval := monitorInterval(cfg)
	bin, err := a.selfCopy(monitorUnit)
	if err != nil {
		return err
	}
	svc := ManagedMarker + " — 由 ferry 生成：检查应用、磁盘、证书、端口，有问题发通知\n[Unit]\nDescription=Ferry 服务器监控\nAfter=network-online.target\n\n" +
		"[Service]\nType=oneshot\nExecStart=" + bin + " monitor-run\n"
	timer := ManagedMarker + " — 由 ferry 生成\n[Unit]\nDescription=Ferry 服务器监控（定时）\n\n" +
		fmt.Sprintf("[Timer]\nOnBootSec=2min\nOnUnitActiveSec=%dmin\nAccuracySec=30s\n\n", interval) +
		"[Install]\nWantedBy=timers.target\n"
	if err := a.installUnit("", monitorUnit+".service", []byte(svc)); err != nil {
		return err
	}
	if err := a.installUnit("", monitorUnit+".timer", []byte(timer)); err != nil {
		return err
	}
	if err := a.Sys.Systemctl("restart", monitorUnit+".timer"); err != nil { // 间隔改了，重新开始计时
		return err
	}
	if err := a.Sys.Systemctl("enable", "--now", monitorUnit+".timer"); err != nil {
		return err
	}
	if msg := timerFault(a.Sys.UnitProps(monitorUnit + ".timer")); msg != "" {
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// selfCopy 把自己复制成 <ferryDir>/<name>（定时器用固定的路径；agent 按内容命名、旧的会被清理）。
// 使用进程独占的 os.CreateTemp + fchmod + fsync + 原子 Rename，防止多项目并发同步时竞态破坏共享二进制。
func (a *Agent) selfCopy(name string) (string, error) {
	if !reSafe.MatchString(name) {
		return "", fmt.Errorf("无效的可执行文件名：%q", name)
	}
	dir := a.ferryDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dst := filepath.Join(dir, name)
	if sameContent(exe, dst) {
		return dst, nil
	}
	if err := copyFileAtomic(exe, dst, 0o755); err != nil {
		return "", err
	}
	return dst, nil
}

// ---------------------------------------------------------------- 检查

// finding 一次检查发现的：持续的问题（Key 不为空，恢复时再通知一次）或一次性的事（Key 为空：重启过、新端口）。
type finding struct {
	proto.MonitorProblem
	entry string // 属于哪个「项目 / 目标」；空 = 整台服务器的（发给所有开着的）
}

// unitNoAutostart 单元文件第二行带 autostart=no（service.autostart: false）。
func unitNoAutostart(path string) bool {
	b, _ := os.ReadFile(path)
	for i, l := range strings.Split(string(b), "\n") {
		if i > 3 {
			break
		}
		if strings.HasPrefix(l, "# project=") && slices.Contains(strings.Fields(l), "autostart=no") {
			return true
		}
	}
	return false
}

// unitBootDelay 单元文件第二行的 bootDelay=秒（service.autostartDelay）；没有时 0。
func unitBootDelay(path string) int {
	b, _ := os.ReadFile(path)
	for i, l := range strings.Split(string(b), "\n") {
		if i > 3 {
			break
		}
		if strings.HasPrefix(l, "# project=") {
			for _, kv := range strings.Fields(l) {
				if v, ok := strings.CutPrefix(kv, "bootDelay="); ok {
					n, _ := strconv.Atoi(v)
					return n
				}
			}
		}
	}
	return 0
}

// sinceBoot 开机多久了（读 /proc/uptime；测试时换掉）。读不到时 ok 为 false。
var sinceBoot = func() (time.Duration, bool) {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, false
	}
	sec, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(sec * float64(time.Second)), true
}

// zdIdleSlot 不停机发布空着的槽位（不是 slot 文件里正在用的那个）。
func zdIdleSlot(root, app, unit string) bool {
	b, err := os.ReadFile(filepath.Join(root, dirMeta, "apps", app, "slot"))
	if err != nil {
		return false
	}
	var st zdState
	if json.Unmarshal(b, &st) != nil || len(st.Units) != 2 {
		return false
	}
	active := st.Units[0]
	if st.Slot == "b" {
		active = st.Units[1]
	}
	return unit != active && slices.Contains(st.Units, unit)
}

// managedUnits Ferry 生成的应用单元：单元 → 项目、应用、目标（单元文件第二行 # project=… app=… target=…）。
func (a *Agent) managedUnits() map[string][3]string {
	out := map[string][3]string{}
	ents, _ := os.ReadDir(a.Sys.UnitDir())
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".service") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(a.Sys.UnitDir(), e.Name()))
		if err != nil || !strings.HasPrefix(string(b), ManagedMarker) {
			continue
		}
		var p, app, t string
		for i, l := range strings.Split(string(b), "\n") {
			if i > 3 {
				break
			}
			if strings.HasPrefix(l, "# project=") {
				for _, kv := range strings.Fields(strings.TrimPrefix(l, "# ")) {
					k, v, _ := strings.Cut(kv, "=")
					switch k {
					case "project":
						p = v
					case "app":
						app = v
					case "target":
						t = v
					}
				}
			}
		}
		if p != "" && app != "" {
			out[e.Name()] = [3]string{p, app, t}
		}
	}
	return out
}

// plannedSince 这个应用在 since 之后有没有部署、回滚、启停（部署历史里有）：有的话重启是计划内的。
func plannedSince(root, app string, since time.Time) bool {
	lines, _ := tailFile(filepath.Join(root, ".ferry", "history.jsonl"), 200)
	for _, l := range lines {
		var h proto.HistoryEntry
		if json.Unmarshal([]byte(l), &h) == nil && h.App == app && !h.Time.Before(since) {
			return true
		}
	}
	return false
}

func (a *Agent) monitorCheck(entries []monitorEntry, st *monitorState) ([]finding, map[string]string) {
	out, since, _ := a.monitorCheckFull(entries, st)
	return out, since
}

func (a *Agent) monitorCheckFull(entries []monitorEntry, st *monitorState) ([]finding, map[string]string, int) {
	var out []finding
	now := a.Sys.Now()
	byProject := map[string]monitorEntry{}
	for _, e := range entries {
		byProject[entryKey(e.Project, e.Target)] = e
	}
	since := map[string]string{}
	// 1. 应用 + Ferry 软件统一批量读一次 UnitPropsMany（含 UnitFileState），替代 2*(N+M) 次串行 systemctl 子进程
	units := a.managedUnits()
	names := make([]string, 0, len(units))
	for u := range units {
		names = append(names, u)
	}
	sort.Strings(names)
	instances := a.instances()
	var batchUnits []string
	seenBatch := map[string]bool{}
	addBatch := func(u string) {
		if u != "" && !seenBatch[u] {
			seenBatch[u] = true
			batchUnits = append(batchUnits, u)
		}
	}
	for _, u := range names {
		addBatch(u)
		if a.hasBootTimer(u) {
			addBatch(bootTimer(u))
		}
	}
	for _, in := range instances {
		addBatch(in.Unit)
	}
	var allProps map[string]UnitProps
	if len(batchUnits) > 0 {
		allProps = a.Sys.UnitPropsMany(batchUnits)
		prevProps := a.props
		a.props = allProps
		defer func() { a.props = prevProps }()
	}
	type activeProbe struct {
		unit, app, ek string
		path          string
		e             monitorEntry
	}
	var activeProbes []activeProbe
	for _, u := range names {
		info := units[u]
		ek := entryKey(info[0], info[2])
		e, ok := byProject[ek]
		if !ok {
			continue
		}
		if exists(stoppedFile(filepath.Join(e.Root, dirMeta), info[1])) || zdIdleSlot(e.Root, info[1], u) {
			continue // 在 Ferry 里手动停的、不停机发布空着的槽位
		}
		if unitIsJob(filepath.Join(a.Sys.UnitDir(), u)) {
			out = append(out, a.jobFindings(u, info[1], ek)...) // 定时任务：平时就是停着的，看定时器和上次运行
			continue
		}
		p := a.unitProps(u)
		enabled := strings.TrimSpace(p.Enabled)
		if enabled == "" {
			// 仅当模拟系统或极老 systemd 未返回 UnitFileState 时回退 is-enabled
			enabled, _ = a.Sys.Shell("systemctl is-enabled "+shellQuote(u)+" 2>/dev/null", 10*time.Second)
			enabled = strings.TrimSpace(enabled)
		}
		path := filepath.Join(a.Sys.UnitDir(), u)
		delay := unitBootDelay(path)
		if enabled != "enabled" && delay > 0 && a.hasBootTimer(u) {
			enabled = a.bootEnabled(u, enabled) // 开机自启交给了定时器
		}
		if enabled != "enabled" && !unitNoAutostart(path) {
			continue // 没设开机自启的：在服务器上用 systemctl 停掉、关掉的（autostart: false 的应用除外，它也应该在运行）
		}
		if up, ok := sinceBoot(); ok && delay > 0 && up < time.Duration(delay)*time.Second+2*time.Minute && (p.Active == "inactive" || p.Active == "activating") {
			continue // 开机后还在等 autostartDelay（多留 2 分钟启动）
		}
		switch {
		case p.Sub == "auto-restart" || p.Active == "activating" && p.Sub == "auto-restart":
			out = append(out, finding{proto.MonitorProblem{Key: "unit:" + u, Level: "bad", Text: fmt.Sprintf("应用 %s 启动失败，正在反复重启（%s）", info[1], u)}, ek})
		case p.Active == "failed" || p.Active == "inactive":
			out = append(out, finding{proto.MonitorProblem{Key: "unit:" + u, Level: "bad", Text: fmt.Sprintf("应用 %s 停了（%s，%s）", info[1], u, p.Active)}, ek})
		case p.Active == "active":
			// 启动时间只精确到秒：同一秒里重启过看不出来，加上主进程号
			cur := fmt.Sprintf("%s pid %d", p.Since, p.PID)
			if p.Since != "" {
				since[u] = cur
			}
			old, ok := st.UnitSince[u]
			if ok && !strings.Contains(old, " pid ") { // 老版本只记了启动时间
				cur = p.Since
			}
			if ok && old != cur && p.Since != "" && !plannedSince(e.Root, info[1], st.LastRun) {
				out = append(out, finding{proto.MonitorProblem{Level: "warn", Text: fmt.Sprintf("应用 %s 重启过（%s 起），不是部署、启停引起的：可能崩溃后自动重启了，看看日志", info[1], sinceShort(p.Since))}, ek})
			}
			activeProbes = append(activeProbes, activeProbe{unit: u, app: info[1], ek: ek, path: path, e: e})
		}
	}
	// 健康探针与 Compose 栈检查并发执行，避免单个超时应用拖慢其余应用的检查
	if len(activeProbes) > 0 {
		probeFindings := make([][]finding, len(activeProbes))
		eachParallel(len(activeProbes), 6, func(i int) {
			ap := activeProbes[i]
			if h, ok := healthOf(ap.e, ap.app, ap.unit); ok {
				if err := a.probeAgain(h); err != nil {
					probeFindings[i] = append(probeFindings[i], finding{proto.MonitorProblem{Key: "health:" + ap.unit, Level: "bad", Text: fmt.Sprintf("应用 %s 在运行，但健康检查不通过：%v", ap.app, err)}, ap.ek})
				}
			}
			if spec := unitComposeInfo(ap.path); spec.Project != "" {
				if _, ok, prob := a.checkComposeHealth(&spec, nil); !ok {
					probeFindings[i] = append(probeFindings[i], finding{proto.MonitorProblem{Key: "compose:" + ap.unit, Level: "bad", Text: fmt.Sprintf("应用 %s（Compose 栈 %s）：%s", ap.app, spec.Project, prob)}, ap.ek})
				}
			}
		})
		for _, pf := range probeFindings {
			out = append(out, pf...)
		}
	}
	// 1b. Ferry 装的软件（复用已批量查询的 a.props）
	out = append(out, a.swMonitorInstances(instances)...)
	// 2. 磁盘（默认扫描全部真实挂载点容量 + inode 使用率）
	diskFindings, diskMaxPct := a.diskAndInodeFindings(entries, now)
	out = append(out, diskFindings...)
	// 2b. 内存、负载、OOM
	out = append(out, a.resourceFindings(entries, st.LastRun)...)
	// 3. 证书
	for _, e := range entries {
		dirs, _ := filepath.Glob(filepath.Join(e.Root, ".ferry", "apps", "*", "tls"))
		for _, d := range dirs {
			app := filepath.Base(filepath.Dir(d))
			var https backendHTTPSState
			if data, err := os.ReadFile(filepath.Join(filepath.Dir(d), "https.json")); err == nil {
				json.Unmarshal(data, &https)
			}
			if https.Custom {
				continue
			}
			c, err := certInfo(d)
			if err != nil {
				continue
			}
			days := int(c.NotAfter.Sub(now).Hours() / 24)
			switch {
			case c.Subject.CommonName == tempCertName && now.Sub(c.NotBefore) > 24*time.Hour:
				out = append(out, finding{proto.MonitorProblem{Key: "cert:" + app, Level: "warn", Text: fmt.Sprintf("%s 的 HTTPS 一直是临时证书（正式证书申请不下来，看 journalctl -u ferry-acme）", app)}, entryKey(e.Project, e.Target)})
			case c.Subject.CommonName != tempCertName && days < e.CertDays:
				out = append(out, finding{proto.MonitorProblem{Key: "cert:" + app, Level: "warn", Text: fmt.Sprintf("%s 的 HTTPS 证书 %d 天后到期（续期没成功？看 journalctl -u ferry-acme）", app, days)}, entryKey(e.Project, e.Target)})
			}
		}
		httpsApps, _ := filepath.Glob(filepath.Join(e.Root, ".ferry", "apps", "*", "https.json"))
		for _, file := range httpsApps {
			data, err := os.ReadFile(file)
			var https backendHTTPSState
			if err != nil || json.Unmarshal(data, &https) != nil || !https.Custom {
				continue
			}
			cert, err := certInfo(filepath.Join(filepath.Dir(file), "tls-custom"))
			if err != nil {
				continue
			}
			app := filepath.Base(filepath.Dir(file))
			if days := int(cert.NotAfter.Sub(now).Hours() / 24); days < e.CertDays {
				out = append(out, finding{proto.MonitorProblem{Key: "cert:" + app, Level: "warn", Text: fmt.Sprintf("%s 的自带 HTTPS 证书有效期至 %s，请更新证书", app, cert.NotAfter.Format("2006-01-02"))}, entryKey(e.Project, e.Target)})
			}
		}
		problems, _ := filepath.Glob(filepath.Join(e.Root, ".ferry", "apps", "*", "https*-error"))
		for _, file := range problems {
			if data, err := os.ReadFile(file); err == nil {
				app := filepath.Base(filepath.Dir(file))
				out = append(out, finding{proto.MonitorProblem{Key: filepath.Base(file) + ":" + app, Level: "warn", Text: app + " HTTPS：" + string(data)}, entryKey(e.Project, e.Target)})
			}
		}
	}
	// 4. 数据备份失败了
	for _, e := range entries {
		for _, p := range backupProblemsAt(e.Root, e.Project, e.Target, a.Sys) {
			out = append(out, finding{p, entryKey(e.Project, e.Target)})
		}
	}
	// 5. 防火墙、对外开放的端口
	rep, _ := a.fwScanner().report()
	if rep != nil {
		fw := rep.Firewall
		if st.FwActive != nil && *st.FwActive && fw.Kind != "" && !fw.Active {
			out = append(out, finding{proto.MonitorProblem{Key: "firewall", Level: "bad", Text: "防火墙（" + fw.Kind + "）被关了：所有端口都能从外面连"}, ""})
		}
		active := fw.Active
		if st.FwActive == nil || active || !(st.FwActive != nil && *st.FwActive) {
			st.FwActive = &active // 关着的一直关着不再报；打开后再关才报
		}
		var open []string
		desc := map[string]string{}
		for _, p := range rep.Ports {
			if exposed(p) {
				k := fmt.Sprintf("%d/%s", p.Port, p.Proto)
				open = append(open, k)
				desc[k] = strings.TrimSpace(p.Process + " " + p.Unit + " " + p.Container)
			}
		}
		if st.Ports != nil {
			for _, k := range open {
				if !slices.Contains(st.Ports, k) {
					out = append(out, finding{proto.MonitorProblem{Level: "warn", Text: fmt.Sprintf("新出现对外开放的端口 %s（%s）：不是有意开的话在 Ferry 的「端口」里关掉", k, orNone(desc[k]))}, ""})
				}
			}
		}
		if open == nil {
			open = []string{}
		}
		st.Ports = open
	}
	return out, since, diskMaxPct
}

// exposed 外部能连上的端口：监听的不只是本机、不是只在内部网卡上，防火墙没拦（Docker 映射的端口 Ferry 没拦）。
func exposed(p proto.PortInfo) bool {
	if len(p.Listen) == 0 || p.Internal || p.Firewall == "blocked" || (p.Docker && p.Guard) {
		return false
	}
	for _, h := range p.Listen {
		if !strings.HasPrefix(h, "127.") && h != "[::1]" && h != "::1" && h != "localhost" {
			return true
		}
	}
	return false
}

func sinceShort(s string) string {
	if m := strings.Fields(s); len(m) >= 3 {
		return m[1] + " " + m[2]
	}
	return s
}

// MonitorRun ferry-monitor monitor-run：定时器每隔几分钟运行一次。
func MonitorRun(sys System, out io.Writer) int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	a := &Agent{Sys: sys, Out: out, Plain: true, req: &proto.Request{FerryDir: filepath.Dir(exe)}, appRoots: map[string]string{}}
	return a.monitorRun(a.sendAlert)
}

// monitorRun 检查一次，采集轻量指标，新出现/恢复的问题带可靠重试投递并写入事件历史，静默期抑制外部通知。
func (a *Agent) monitorRun(send func([]proto.MonitorChannel, notify.Event) map[string]string) int {
	out := a.Out
	unlock, err := a.lockMonitor()
	if err != nil {
		fmt.Fprintln(out, "监控加锁失败：", err)
		return 1
	}
	defer unlock()
	cfg, st, err := a.loadMonitor()
	if err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	if len(cfg.Entries) == 0 {
		return 0
	}
	a.req.Root = cfg.Entries[0].Root
	found, since, diskMaxPct := a.monitorCheckFull(cfg.Entries, &st)
	sys := a.Sys
	now := sys.Now()
	// 按「项目 / 目标」分：新出现的问题、恢复了的问题、一次性的事
	newBy, goneBy := map[string][]noticeLine{}, map[string][]noticeLine{}
	current := map[string]proto.MonitorProblem{}
	suppressed := map[string]bool{}
	silent := map[string]bool{}
	for _, e := range cfg.Entries {
		ek := entryKey(e.Project, e.Target)
		silent[ek] = now.Before(e.SilenceUntil)
		for _, f := range found {
			if f.entry != "" && f.entry != ek {
				continue
			}
			if f.Key == "" {
				newBy[ek] = append(newBy[ek], noticeLine{f.Key, f.Text})
				continue
			}
			k := ek + "|" + f.Key
			p := f.MonitorProblem
			if old, ok := st.Problems[k]; ok {
				p.Since = old.Since
				if st.Suppressed[k] && !now.Before(e.SilenceUntil) {
					newBy[ek] = append(newBy[ek], noticeLine{f.Key, f.Text})
				}
			} else {
				p.Since = now
				newBy[ek] = append(newBy[ek], noticeLine{f.Key, f.Text})
			}
			if _, existed := st.Problems[k]; now.Before(e.SilenceUntil) && (!existed || st.Suppressed[k]) {
				suppressed[k] = true
			}
			current[k] = p
		}
	}
	for k, p := range st.Problems {
		if _, ok := current[k]; !ok {
			ek, key, _ := strings.Cut(k, "|")
			// 历史或队列读不到时无法判断上次失败/逾期/待补传的备份是否恢复，保留原告警和静默状态。
			_, badConfig := current[ek+"|backup-config"]
			_, badState := current[ek+"|backup-state"]
			_, badQueue := current[ek+"|backup-queue"]
			if (badConfig && strings.HasPrefix(key, "backup")) ||
				(badState && (strings.HasPrefix(key, "backup:") || strings.HasPrefix(key, "backup-overdue:") || strings.HasPrefix(key, "backup-calendar:"))) ||
				(badQueue && strings.HasPrefix(key, "backup-upload:")) {
				current[k] = p
				if st.Suppressed[k] {
					suppressed[k] = true
				}
				continue
			}
			if st.Suppressed[k] && !silent[ek] {
				continue
			}
			goneBy[ek] = append(goneBy[ek], noticeLine{key, "已恢复：" + p.Text})
		}
	}

	st.Suppressed = suppressed
	restoreNoticeKeys(st.Pending, st.Problems)
	st.Pending = a.deliverNotices(cfg.Entries, st.Pending, newBy, goneBy, now, send)

	// 采集并持久化轻量时序指标（metrics.jsonl）
	sample, curCPU, curRx, curTx := collectMetricSample(procDir, &st, now, diskMaxPct, len(current))
	_ = appendMetricSample(a.monitorDir(), sample, now)
	st.PrevCPU, st.PrevNetRx, st.PrevNetTx, st.PrevSampleAt = curCPU, curRx, curTx, now

	st.Problems, st.UnitSince, st.LastRun = current, since, now
	// 心跳：检查做完了，告诉外面的监控「我还活着」；服务器宕机、断网时那边收不到，由那边告警
	st.PingErrors = nil
	for u, err := range a.ping(cfg.Entries) {
		if err != "" {
			if st.PingErrors == nil {
				st.PingErrors = map[string]string{}
			}
			st.PingErrors[u] = err
			fmt.Fprintf(out, "心跳：%s\n", err)
		}
	}
	if err := a.saveMonitor(nil, &st); err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	return 0
}
