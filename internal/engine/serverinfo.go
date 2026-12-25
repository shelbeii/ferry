package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// ServerInfo 是一次只读采样，不要求在服务器上安装监控程序，也用于「新建连接」。
type (
	ServerInfo   = proto.ServerInfo
	ServerCPU    = proto.ServerCPU
	ServerMemory = proto.ServerMemory
	ServerSwap   = proto.ServerSwap
	ServerMount  = proto.ServerMount
	ServerAddr   = proto.ServerAddr
)

// 只读 Linux 自带的 procfs 和 coreutils。df 用 POSIX 的单行格式；含空格的挂载点由解析端保留。
// 临时文件系统也采集，由界面决定是否显示；不加总多个挂载点，避免 bind mount 重复计算容量。
const serverInfoScript = `export LC_ALL=C
[ "$(uname -s)" = Linux ] || { echo '仅支持 Linux 服务器' >&2; exit 2; }
echo @@cpu1
grep '^cpu' /proc/stat 2>/dev/null
_cpu_sleep=
if [ "$FERRY_CPU_PREV" != 1 ]; then
sleep 1 &
_cpu_sleep=$!
fi
echo @@system
printf 'hostname\t%s\n' "$(hostname 2>/dev/null || uname -n)"
printf 'kernel\t'; uname -r
printf 'arch\t'; uname -m
printf 'timezone\t'; date '+%Z %z'
printf 'now\t'; date +%s
printf 'uptime\t'; cat /proc/uptime 2>/dev/null
printf 'virtualization\t'; systemd-detect-virt 2>/dev/null || true
echo @@os
cat /etc/os-release 2>/dev/null || cat /usr/lib/os-release 2>/dev/null
echo @@cpuinfo
grep -m 3 -E '^(model name|Hardware|Processor)[[:space:]]*:' /proc/cpuinfo 2>/dev/null
echo @@cpumodel
lscpu 2>/dev/null
echo @@memory
cat /proc/meminfo 2>/dev/null
echo @@load
cat /proc/loadavg 2>/dev/null
echo @@disks
if command -v timeout >/dev/null 2>&1; then timeout 8 df -a -P -T -k 2>/dev/null; else df -a -P -T -k 2>/dev/null; fi
[ $? = 0 ] || echo '@@note 部分挂载点的容量无法读取（可能未挂载、无权限或网络文件系统超时）'
echo @@inodes
if command -v timeout >/dev/null 2>&1; then timeout 8 df -a -P -i 2>/dev/null; else df -a -P -i 2>/dev/null; fi
echo @@addresses
ip -o address show 2>/dev/null
echo @@selinux
if [ -r /sys/fs/selinux/enforce ]; then printf 'enforce\t%s\n' "$(cat /sys/fs/selinux/enforce 2>/dev/null)"; fi
if command -v getenforce >/dev/null 2>&1; then printf 'getenforce\t%s\n' "$(getenforce 2>/dev/null)"; fi
if [ -r /sys/kernel/security/lsm ]; then printf 'lsm\t%s\n' "$(cat /sys/kernel/security/lsm 2>/dev/null)"; fi
if command -v semanage >/dev/null 2>&1; then printf 'semanage\t1\n'; fi
if [ -r /etc/selinux/config ]; then printf 'config_exists\t1\n'; awk -F= '/^[[:space:]]*SELINUX[[:space:]]*=/{gsub(/[[:space:]"\047]/,"",$2); sub(/#.*/,"",$2); val=$2} END{if(val!="") printf "config\t%s\n", val}' /etc/selinux/config 2>/dev/null; fi
if [ -n "$_cpu_sleep" ]; then
wait "$_cpu_sleep" 2>/dev/null
echo @@cpu2
grep '^cpu' /proc/stat 2>/dev/null
fi
echo @@end
`

// cpuPrevMax 上次读到的 CPU 计数在这么久以内的，这次直接和它比，不用在服务器上等一秒再读一次。
const cpuPrevMax = 10 * time.Minute

func (e *Engine) ServerInfo(target string) (*ServerInfo, error) {
	var out *ServerInfo
	err := e.withConn(target, func(s *session) error {
		// 连接上已经准备好常驻 agent 时（如桌面版已查看过应用状态/软件/端口），直接走常驻 agent 原生采集：
		// 不新开 SSH 通道、不派生 shell/df/lscpu，且利用启动时预采的 CPU 基线免去首次 sleep 1。
		// 未准备 agent 的连接（如未提权的 sudo 目标、纯 SSH「新建连接」）走原脚本路径，绝不触发 sudo 提示。
		if !s.t.Plain && s.agent != "" {
			var rep proto.ServerInfo
			err := s.callData("serverinfo", &proto.Request{}, &rep)
			if err == nil {
				out = &rep
				return nil
			}
			if errors.Is(err, ErrCanceled) || s.e.ctx().Err() != nil {
				return err
			}
		}
		ctx, cancel := context.WithTimeout(e.ctx(), 25*time.Second)
		defer cancel()
		prev, prevAt := s.cpuSample()
		age := time.Since(prevAt)
		cmd := "sh -s"
		if prev == nil || age < time.Second || age > cpuPrevMax {
			prev = nil
		} else {
			cmd = "FERRY_CPU_PREV=1 sh -s"
		}
		var lines []string
		res, err := s.c.RunContext(ctx, cmd, []byte(serverInfoScript), func(line string) { lines = append(lines, line) })
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return errors.New("读取服务器信息超时，请稍后刷新")
			}
			return err
		}
		if res.Code != 0 {
			return fmt.Errorf("读取服务器信息失败：%s", strings.TrimSpace(res.Stderr))
		}
		var sample []string
		out, sample, err = parseServerInfoWith(lines, prev, age)
		if err == nil {
			s.setCPUSample(sample)
		}
		return err
	})
	return out, err
}

func parseServerInfo(lines []string) (*ServerInfo, error) {
	r, _, err := parseServerInfoWith(lines, nil, 0)
	return r, err
}

// parseServerInfoWith 解析采样输出。prev 不为空时，这次只读了一次 CPU 计数（cpu1），和 prev（age 之前读的）比；
// 返回这次最后读到的 CPU 计数，下次用。
func parseServerInfoWith(lines []string, prev []string, age time.Duration) (*ServerInfo, []string, error) {
	sections := map[string][]string{}
	var section string
	r := &ServerInfo{Mounts: []ServerMount{}, Addresses: []ServerAddr{}}
	for _, line := range lines {
		if note, ok := strings.CutPrefix(line, "@@note "); ok {
			r.Notes = append(r.Notes, note)
			continue
		}
		if strings.HasPrefix(line, "@@") {
			section = strings.TrimSpace(strings.TrimPrefix(line, "@@"))
			continue
		}
		sections[section] = append(sections[section], line)
	}
	for _, line := range sections["system"] {
		key, val, _ := strings.Cut(line, "\t")
		val = strings.TrimSpace(val)
		switch key {
		case "hostname":
			r.Hostname = val
		case "kernel":
			r.Kernel = val
		case "arch":
			r.Arch = val
		case "timezone":
			r.Timezone = val
		case "virtualization":
			r.Virtualization = val
		case "now":
			r.Now, _ = strconv.ParseInt(val, 10, 64)
		case "uptime":
			if f := strings.Fields(val); len(f) > 0 {
				r.Uptime, _ = strconv.ParseFloat(f[0], 64)
			}
		}
	}
	if r.Kernel == "" || section != "end" {
		return nil, nil, errors.New("服务器信息不完整，请确认服务器是 Linux 并重新刷新")
	}
	os := map[string]string{}
	for _, line := range sections["os"] {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if unquoted, err := strconv.Unquote(value); err == nil {
			value = unquoted
		} else {
			value = strings.Trim(value, "\"'")
		}
		os[key] = value
	}
	r.OS = os["PRETTY_NAME"]
	if r.OS == "" {
		r.OS = strings.TrimSpace(os["NAME"] + " " + os["VERSION"])
	}
	for _, line := range sections["cpuinfo"] {
		key, value, _ := strings.Cut(line, ":")
		switch strings.TrimSpace(key) {
		case "model name", "Hardware", "Processor":
			if r.CPU.Model == "" {
				r.CPU.Model = strings.TrimSpace(value)
			}
		}
	}
	if r.CPU.Model == "" {
		for _, line := range sections["cpumodel"] {
			if key, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "Model name" {
				r.CPU.Model = strings.TrimSpace(value)
				break
			}
		}
	}
	before, after, window := sections["cpu1"], sections["cpu2"], 1.0
	if prev != nil {
		before, after, window = prev, sections["cpu1"], math.Round(age.Seconds())
	}
	for _, line := range after {
		f := strings.Fields(line)
		if len(f) > 0 && len(f[0]) > 3 && strings.HasPrefix(f[0], "cpu") {
			r.CPU.Cores++
		}
	}
	if r.CPU.Usage = serverCPUUsage(before, after); r.CPU.Usage != nil {
		r.CPU.Window = window
	}
	if r.CPU.Usage == nil {
		r.Notes = append(r.Notes, "未能读取 CPU 使用率")
	}
	for _, field := range strings.Fields(strings.Join(sections["load"], " ")) {
		if len(r.CPU.Load) == 3 {
			break
		}
		v, err := strconv.ParseFloat(field, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			break
		}
		r.CPU.Load = append(r.CPU.Load, v)
	}
	mem := map[string]uint64{}
	for _, line := range sections["memory"] {
		key, value, _ := strings.Cut(line, ":")
		if f := strings.Fields(value); len(f) > 0 {
			mem[key] = serverUint(f[0]) * 1024
		}
	}
	m := &r.Memory
	m.Total, m.Free = mem["MemTotal"], mem["MemFree"]
	m.Cached = serverSub(mem["Buffers"]+mem["Cached"]+mem["SReclaimable"], mem["Shmem"])
	available, ok := mem["MemAvailable"]
	if !ok { // 老内核没有 MemAvailable
		available = m.Free + m.Cached
	}
	m.Available = min(available, m.Total)
	m.Used = m.Total - m.Available
	r.Swap.Total, r.Swap.Free = mem["SwapTotal"], min(mem["SwapFree"], mem["SwapTotal"])
	r.Swap.Used = r.Swap.Total - r.Swap.Free
	if m.Total == 0 {
		r.Notes = append(r.Notes, "未能读取内存信息")
	}
	inodes := map[string][]string{}
	for _, line := range sections["inodes"] {
		if f := strings.Fields(line); len(f) >= 6 {
			inodes[strings.Join(f[5:], " ")] = f
		}
	}
	for _, line := range sections["disks"] {
		f := strings.Fields(line)
		if len(f) < 7 || !strings.HasPrefix(f[6], "/") {
			continue
		}
		mount := ServerMount{Device: f[0], FSType: f[1], Path: strings.Join(f[6:], " "),
			Total: serverUint(f[2]) * 1024, Used: serverUint(f[3]) * 1024, Available: serverUint(f[4]) * 1024,
			Usage: serverPercent(f[5])}
		switch mount.FSType {
		case "tmpfs", "devtmpfs", "ramfs", "proc", "sysfs", "devpts", "cgroup", "cgroup2", "mqueue", "hugetlbfs",
			"securityfs", "debugfs", "tracefs", "pstore", "configfs", "fusectl", "autofs", "binfmt_misc", "bpf", "rpc_pipefs", "nsfs", "efivarfs":
			mount.Temporary = true
		}
		if inode := inodes[mount.Path]; inode != nil {
			mount.Inodes, mount.InodesUsed = serverUint(inode[1]), serverUint(inode[2])
			mount.InodesUsage = serverPercent(inode[4])
		}
		r.Mounts = append(r.Mounts, mount)
	}
	sort.SliceStable(r.Mounts, func(i, j int) bool { return r.Mounts[i].Path < r.Mounts[j].Path })
	if len(r.Mounts) == 0 {
		r.Notes = append(r.Notes, "未能读取挂载点容量")
	}
	for _, line := range sections["addresses"] {
		f := strings.Fields(line)
		if len(f) >= 4 && (f[2] == "inet" || f[2] == "inet6") {
			r.Addresses = append(r.Addresses, ServerAddr{Interface: strings.TrimSuffix(f[1], ":"), Family: f[2], Address: f[3]})
		}
	}
	r.SELinux = parseServerSELinux(sections["selinux"], os["ID"], r.OS)
	return r, after, nil
}

func parseServerSELinux(lines []string, osID, osPretty string) *proto.SELinuxStatus {
	if len(lines) == 0 {
		return nil
	}
	kv := map[string]string{}
	for _, line := range lines {
		k, v, ok := strings.Cut(line, "\t")
		if ok {
			kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	rt := ""
	switch kv["enforce"] {
	case "1":
		rt = "Enforcing"
	case "0":
		rt = "Permissive"
	}
	if rt == "" {
		switch strings.ToLower(kv["getenforce"]) {
		case "enforcing":
			rt = "Enforcing"
		case "permissive":
			rt = "Permissive"
		case "disabled":
			rt = "Disabled"
		}
	}
	cfg := strings.ToLower(kv["config"])
	if cfg != "enforcing" && cfg != "permissive" && cfg != "disabled" {
		cfg = ""
	}
	lsmActive := kv["enforce"] == "0" || kv["enforce"] == "1"
	if !lsmActive && kv["lsm"] != "" {
		for _, tok := range strings.Split(kv["lsm"], ",") {
			if strings.TrimSpace(tok) == "selinux" {
				lsmActive = true
				break
			}
		}
	}
	if rt == "" && cfg == "" && !lsmActive {
		return nil
	}
	if rt == "" && cfg != "" {
		rt = "Disabled"
	}
	st := &proto.SELinuxStatus{
		Runtime:     rt,
		Config:      cfg,
		LSMActive:   lsmActive,
		HasSemanage: kv["semanage"] == "1",
		StrictInit:  strings.EqualFold(osID, "openEuler"),
		OS:          osPretty,
	}
	if kv["config_exists"] == "1" || cfg != "" {
		st.ConfigPath = "/etc/selinux/config"
	}
	rtLow := strings.ToLower(st.Runtime)
	if rtLow != "" && cfg != "" && rtLow != cfg {
		switch cfg {
		case "enforcing":
			st.Mismatch = true
			if st.LSMActive {
				st.MismatchKind = "reboot-enforcing"
			} else {
				st.MismatchKind = "lsm-inactive-enforcing"
			}
		case "permissive":
			if rtLow == "enforcing" {
				st.Mismatch = true
				st.MismatchKind = "reboot-permissive"
			}
		case "disabled":
			st.Mismatch = true
			st.MismatchKind = "reboot-disabled"
		}
	}
	return st
}

func serverCPUUsage(before, after []string) *float64 {
	read := func(lines []string) (total, idle uint64, ok bool) {
		for _, line := range lines {
			f := strings.Fields(line)
			if len(f) < 5 || f[0] != "cpu" {
				continue
			}
			// guest、guest_nice 已包含在 user、nice 中，不能重复相加。
			for i := 1; i < min(len(f), 9); i++ {
				n, err := strconv.ParseUint(f[i], 10, 64)
				if err != nil {
					return 0, 0, false
				}
				total += n
				if i == 4 || i == 5 {
					idle += n
				}
			}
			return total, idle, true
		}
		return 0, 0, false
	}
	t1, i1, ok1 := read(before)
	t2, i2, ok2 := read(after)
	if !ok1 || !ok2 || t2 <= t1 || i2 < i1 || i2-i1 > t2-t1 {
		return nil
	}
	v := math.Round(1000*float64((t2-t1)-(i2-i1))/float64(t2-t1)) / 10
	return &v
}

func serverUint(s string) uint64   { n, _ := strconv.ParseUint(s, 10, 64); return n }
func serverSub(a, b uint64) uint64 { return a - min(a, b) }
func serverPercent(s string) *float64 {
	v, err := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}
