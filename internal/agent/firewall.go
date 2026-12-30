package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// 端口与防火墙（ports 只读；portset 放行 / 关闭 / 持久化端口）：
//   - 端口：监听中的 TCP 与 UDP 端口（优先 ss -lntp / ss -lnup，不可用时退回 /proc/net/tcp*、udp*），
//     按 socket 找到进程和它所在的 systemd 单元；加上 Docker 映射到主机的端口，和防火墙放行了但没有程序在用的。
//   - 防火墙：firewalld 在运行就看它（默认路由那张网卡所在的区域），否则看 ufw；
//     都没开时看 INPUT 链里的 iptables / ip6tables 与 nftables（解析规则与原始配置；iptables 拦截模式通过 FERRY-INPUT 托管链安全管理并自动持久化）。
//   - firewalld、ufw、iptables 放行/关闭支持单端口、端口范围及可选来源 IP/CIDR，运行时与永久配置一起改；SSH 端口不许关；
//     临时规则支持直接写入永久配置（不中断流量）。

// fwRule 防火墙里的一条端口规则（展开成端口范围）。
type fwRule struct {
	lo, hi int
	proto  string // tcp | udp；空 = 两种都算（ufw / iptables 不写协议时）
	allow  bool   // 放行；false = 拦截
	source string // 只对这些来源；空 = 全部
	// kind port（单个端口）| service（firewalld 服务）| app（ufw 应用）| range | list（多端口）| rich | complex
	kind      string
	family    string // "" = 双栈/不区分 | "v4" | "v6"
	chain     string // iptables：所在链名（INPUT / FERRY-INPUT / 自定义链）
	spec      string // 删除时用：firewalld 的 8080/tcp 或服务名或富规则原文；ufw 的 To 或应用名；iptables 的规则参数原文
	verb      string // ufw：allow | limit
	label     string // 给人看
	temp      bool   // 只在运行时（没写进永久配置）
	managed   bool   // iptables：是否由 Ferry 托管链/标记创建
	uncertain bool   // 占位哨兵：在此位置遇到了无法静态判定的跳转链或高级放行规则，之后未命中的端口不能硬判为 blocked
}

func (r *fwRule) covers(port int, pr string) bool {
	return port >= r.lo && port <= r.hi && (r.proto == "" || r.proto == pr)
}

func (r *fwRule) isAllPorts() bool {
	return r.lo == 1 && r.hi == 65535
}

// fwState 防火墙与它的端口规则。
type fwState struct {
	proto.Firewall
	rules     []fwRule // 按生效的顺序（ufw / iptables 先匹配的生效）
	deflt     string   // 没有规则匹配时：blocked | open；空 = 看不出来
	defltV6   string   // 双栈场景下 IPv6 的默认策略（为空时与 deflt 一致）
	dualStack bool     // 是否区分 IPv4 / IPv6 分别裁决（UFW 含 v6 规则或双栈 iptables）
	ipt       *iptMeta // iptables 扩展元数据（兜底位置、持久化路径等）
}

// decideFamily 按指定协议族（"" 不区分、"v4" 或 "v6"）裁决端口状态。
func (st *fwState) decideFamily(port int, pr, family string) (string, *fwRule) {
	if !st.Active {
		return "", nil
	}
	deflt := st.deflt
	if family == "v6" && st.defltV6 != "" {
		deflt = st.defltV6
	}
	var partial *fwRule
	uncertain := false
	for i := range st.rules {
		r := &st.rules[i]
		if family != "" && r.family != "" && r.family != family {
			continue
		}
		if !r.covers(port, pr) {
			continue
		}
		if r.uncertain {
			uncertain = true
			continue
		}
		if r.source != "" {
			if r.allow && partial == nil {
				partial = r
			}
			continue
		}
		if r.allow {
			return "open", r
		}
		// 若此前已穿过无法静态判定的自定义链/高级放行规则，不能断言该端口被拦住
		if uncertain {
			return "", nil
		}
		return "blocked", r
	}
	if partial != nil {
		if uncertain {
			return "", nil
		}
		return "partial", partial
	}
	if uncertain && deflt == "blocked" {
		return "", nil
	}
	return deflt, nil
}

// decide 端口在防火墙里的状态与起作用的规则。
// 双栈场景（UFW 含 v6 规则或双栈 iptables）下分别裁决 IPv4 与 IPv6，避免单协议族规则掩盖另一协议族的拦截或暴露。
func (st *fwState) decide(port int, pr string) (string, *fwRule) {
	if !st.Active {
		return "", nil
	}
	if !st.dualStack {
		return st.decideFamily(port, pr, "")
	}
	s4, r4 := st.decideFamily(port, pr, "v4")
	s6, r6 := st.decideFamily(port, pr, "v6")
	switch {
	case s4 == "open":
		return "open", r4
	case s4 == "partial":
		if s6 == "open" {
			if r4 != nil {
				cp := *r4
				cp.label += "；IPv6 全部放行"
				return "partial", &cp
			}
			return "partial", r6
		}
		return "partial", r4
	case s4 == "blocked":
		if s6 == "open" {
			if r6 != nil {
				cp := *r6
				if !strings.Contains(cp.label, "IPv6") {
					cp.label += "（仅 IPv6）"
				}
				return "partial", &cp
			}
			return "partial", nil
		}
		if s6 == "partial" {
			return "partial", r6
		}
		if s6 == "" {
			return "", nil
		}
		if r4 != nil {
			return "blocked", r4
		}
		return "blocked", r6
	default:
		if s6 == "open" && r6 != nil {
			cp := *r6
			if !strings.Contains(cp.label, "IPv6") {
				cp.label += "（仅 IPv6）"
			}
			return "partial", &cp
		}
		return "", nil
	}
}

func (st *fwState) decideSourcesFamily(port int, pr, family string) []string {
	var out []string
	for i := range st.rules {
		r := &st.rules[i]
		if family != "" && r.family != "" && r.family != family {
			continue
		}
		if !r.covers(port, pr) || r.uncertain {
			continue
		}
		if r.source == "" {
			break
		}
		if r.isAllPorts() {
			continue
		}
		if r.allow && !contains(out, r.source) {
			out = append(out, r.source)
		}
	}
	return out
}

// decideSources 返回端口上所有针对该端口的按来源放行列表（在遇到全网规则之前生效的；不含全端口通用来源规则，避免页面误展示单端口删除按钮）。
func (st *fwState) decideSources(port int, pr string) []string {
	if !st.Active {
		return nil
	}
	if !st.dualStack {
		return st.decideSourcesFamily(port, pr, "")
	}
	out := st.decideSourcesFamily(port, pr, "v4")
	for _, s := range st.decideSourcesFamily(port, pr, "v6") {
		if !contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func (st *fwState) decideGlobalSourcesFamily(port int, pr, family string) []string {
	var out []string
	for i := range st.rules {
		r := &st.rules[i]
		if family != "" && r.family != "" && r.family != family {
			continue
		}
		if !r.covers(port, pr) || r.uncertain {
			continue
		}
		if r.source == "" {
			break
		}
		if r.allow && r.isAllPorts() && !contains(out, r.source) {
			out = append(out, r.source)
		}
	}
	return out
}

// decideGlobalSources 返回覆盖所有端口的来源白名单列表（在遇到全网规则之前生效的）。
func (st *fwState) decideGlobalSources(port int, pr string) []string {
	if !st.Active {
		return nil
	}
	if !st.dualStack {
		return st.decideGlobalSourcesFamily(port, pr, "")
	}
	out := st.decideGlobalSourcesFamily(port, pr, "v4")
	for _, s := range st.decideGlobalSourcesFamily(port, pr, "v6") {
		if !contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// findSourceRule 查找指定端口/范围和来源地址的放行规则（关闭特定来源白名单时使用）。
func (st *fwState) findSourceRule(port, portEnd int, pr, source string) *fwRule {
	if portEnd < port {
		portEnd = port
	}
	wantFam := ""
	if source != "" {
		if strings.Contains(source, ":") {
			wantFam = "v6"
		} else {
			wantFam = "v4"
		}
	}
	for i := range st.rules {
		r := &st.rules[i]
		if !r.allow || r.source == "" || r.uncertain {
			continue
		}
		if wantFam != "" && r.family != "" && r.family != wantFam {
			continue
		}
		if r.lo == port && r.hi == portEnd && (r.proto == "" || r.proto == pr) && sourcesEqual(r.source, source) {
			return r
		}
	}
	return nil
}

// fwScan 一次查看。依赖的系统操作都是字段，测试时换成假的。
type fwScan struct {
	proc     string // /proc
	root     string // 读 firewalld 服务定义的根目录（/）
	unitDir  string
	run      func(cmd string, timeout time.Duration) (string, error)
	keep     []int                    // 不许关闭的端口（Ferry 连服务器用的 SSH 端口）
	ferryDir string                   // 拦着的 Docker 端口记在这里（docker-guard.json）
	ifaces   func() map[string]string // 地址 → 所在的网卡；nil = 不看
	// runtimeOnly 只读运行时的规则、不和永久配置对比（看不出哪些规则只在运行时）：
	// 应用状态里只要知道拦没拦，少起一次 firewall-cmd
	runtimeOnly bool
	// cached 用常驻 agent 里的缓存版结果（应用状态、端口页）；nil 时现查（改防火墙的命令要最新的）
	cached func(runtimeOnly bool) *fwState

	ssh map[int]bool // sshd 监听的端口
}

func (a *Agent) fwScanner() *fwScan {
	return a.fwScannerWith(a.Sys)
}

func (a *Agent) fwScannerWith(sys System) *fwScan {
	return &fwScan{proc: "/proc", root: "/", unitDir: sys.UnitDir(), run: sys.Shell, keep: a.req.KeepPorts, ferryDir: a.ferryDir(), ifaces: hostIfaces}
}

func (a *Agent) ports() int {
	sc := a.fwScanner()
	sc.cached = a.firewallState
	rep, _ := sc.report()
	if ctx := a.reqCtx(); ctx != nil && ctx.Err() != nil {
		return a.result(proto.CodeFailed, "已取消", nil)
	}
	if rep == nil {
		return a.result(proto.CodeFailed, "未能读取防火墙状态", nil)
	}
	return a.result(proto.CodeOK, "", rep)
}

// firewallState 读防火墙：有缓存版就用缓存版，否则现查。
func (sc *fwScan) firewallState() *fwState {
	if sc.cached != nil {
		return sc.cached(sc.runtimeOnly)
	}
	return sc.firewall()
}

const fwTimeout = 30 * time.Second

// report 查看端口与防火墙。
func (sc *fwScan) report() (*proto.PortReport, *fwState) {
	rep := &proto.PortReport{Ports: []proto.PortInfo{}}
	byKey := map[string]*proto.PortInfo{}
	var st *fwState
	var names map[string]string
	var dockerNote string
	var dockerOut string
	var dockerErr error
	var dockerActive bool
	var invKV map[string]string
	// 读防火墙（要起 firewall-cmd，最慢）、读监听端口、查 Docker 容器端口、查 docker 服务状态、探测防火墙安装清单同时做：互不相干
	eachParallel(5, 5, func(i int) {
		switch i {
		case 0:
			st = sc.firewallState()
		case 1:
			sc.scanListen(byKey)
		case 2:
			dockerOut, dockerErr = sc.run("command -v docker >/dev/null 2>&1 || exit 0; docker ps --no-trunc --format '{{.ID}}\t{{.Names}}\t{{.Ports}}\t{{.Labels}}' 2>&1", 15*time.Second)
		case 3:
			out, _ := sc.run("systemctl is-active docker 2>/dev/null", 10*time.Second)
			dockerActive = strings.TrimSpace(out) == "active"
		case 4:
			if out, err := sc.run(fwInventoryProbeCmd, 15*time.Second); err == nil {
				invKV = parseKVOutput(out)
			}
		}
	})
	names, dockerNote = parseDockerPorts(dockerOut, dockerErr, func(port int, pr string) *proto.PortInfo { return addPort(byKey, port, pr) })
	if st == nil {
		// 端口页取消等待共享扫描后没有可用状态，不能继续生成报告。
		return nil, nil
	}
	rep.Firewall = st.Firewall
	if dockerNote != "" {
		rep.Notes = append(rep.Notes, dockerNote)
	}
	add := func(port int, pr string) *proto.PortInfo { return addPort(byKey, port, pr) }

	// 2. 用主机网络的容器里的进程换成容器名
	for _, p := range byKey {
		if n := names[p.Container]; n != "" {
			p.Container = n
		}
	}
	sc.dockerGuard(rep, byKey, add)

	// 3. 防火墙放行了的单个端口（没有程序在用的也列出来，可以关掉）
	for _, r := range st.rules {
		if r.allow && r.lo == r.hi && r.kind != "complex" {
			pr := r.proto
			if pr == "" {
				pr = "tcp"
			}
			add(r.lo, pr)
		}
	}
	return sc.finish(rep, st, byKey, dockerActive, invKV)
}

// addPort 端口 / 协议对应的那一项，没有时加上。
func addPort(byKey map[string]*proto.PortInfo, port int, pr string) *proto.PortInfo {
	k := strconv.Itoa(port) + "/" + pr
	if p := byKey[k]; p != nil {
		return p
	}
	p := &proto.PortInfo{Port: port, Proto: pr}
	byKey[k] = p
	return p
}

// scanListen 1. 正在监听的 TCP 与 UDP 端口，和它的进程、systemd 单元、容器；记下 sshd 与 ssh.socket 监听的端口。
// 优先用 ss -lntp / ss -lnup 读取监听地址与进程号（免去遍历全机 /proc/<pid>/fd）；不可用时退回读 /proc。
func (sc *fwScan) scanListen(byKey map[string]*proto.PortInfo) {
	sc.ssh = map[int]bool{}
	if entries := sc.ssListen("tcp"); len(entries) > 0 {
		for _, e := range entries {
			p := addPort(byKey, e.port, "tcp")
			p.Listen = addHost(p.Listen, e.host)
			sc.fillListenPID(p, e.port, "tcp", e.pid)
			if e.isSSHD {
				sc.ssh[e.port] = true
			}
		}
		if udpEntries := sc.ssListen("udp"); len(udpEntries) > 0 {
			for _, e := range udpEntries {
				p := addPort(byKey, e.port, "udp")
				p.Listen = addHost(p.Listen, e.host)
				sc.fillListenPID(p, e.port, "udp", e.pid)
			}
		} else {
			sc.scanProcUDP(byKey)
		}
		sc.detectSSHPorts(byKey)
		return
	}
	tcpSocks := readListen(sc.proc)
	udpSocks := readListenUDP(sc.proc)
	want := map[string]bool{}
	for _, s := range tcpSocks {
		want[s.inode] = true
	}
	for _, s := range udpSocks {
		want[s.inode] = true
	}
	owners := socketPIDs(sc.proc, want)
	for _, s := range tcpSocks {
		p := addPort(byKey, s.port, "tcp")
		p.Listen = addHost(p.Listen, s.host)
		sc.fillListenPID(p, s.port, "tcp", owners[s.inode])
	}
	for _, s := range udpSocks {
		p := addPort(byKey, s.port, "udp")
		p.Listen = addHost(p.Listen, s.host)
		sc.fillListenPID(p, s.port, "udp", owners[s.inode])
	}
	sc.detectSSHPorts(byKey)
}

// detectSSHPorts 补充探测 systemd socket activation（Ubuntu 22.10+/24.04 默认 ssh.socket / sshd.socket 由 PID 1 systemd 监听）
// 以及 sshd_config / sshd_config.d/*.conf 中配置并实际监听的 SSH 端口，防止 NAT 映射或多 SSH 端口场景被误关锁死。
func (sc *fwScan) detectSSHPorts(byKey map[string]*proto.PortInfo) {
	if sc.run != nil {
		if out, err := sc.run("systemctl show ssh.socket sshd.socket -p ActiveState -p Listen --no-pager 2>/dev/null", 5*time.Second); err == nil && strings.TrimSpace(out) != "" {
			for _, port := range parseSystemdSocketPorts(out) {
				sc.ssh[port] = true
			}
		}
	}
	if sc.root != "" {
		for _, port := range readSSHDConfigPorts(sc.root) {
			p := byKey[strconv.Itoa(port)+"/tcp"]
			if p == nil {
				continue
			}
			if p.Process == "" || p.Process == "sshd" || p.Process == "systemd" {
				sc.ssh[port] = true
			}
		}
	}
}

// parseSystemdSocketPorts 解析 systemctl show ssh.socket sshd.socket -p ActiveState -p Listen --no-pager 输出中
// 处于活跃状态的 Stream 监听端口（支持 [::]:22、0.0.0.0:2222、22 等格式）。
func parseSystemdSocketPorts(out string) []int {
	var ports []int
	seen := map[int]bool{}
	add := func(p int) {
		if p >= 1 && p <= 65535 && !seen[p] {
			seen[p] = true
			ports = append(ports, p)
		}
	}
	flushBlock := func(active bool, listens []string) {
		if !active {
			return
		}
		for _, raw := range listens {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			// systemctl show -p Listen 输出形如 "[::]:22 (Stream)" 或 "0.0.0.0:2222 (Stream)"
			if i := strings.LastIndex(s, " ("); i >= 0 && strings.HasSuffix(s, ")") {
				kind := strings.TrimSpace(s[i+2 : len(s)-1])
				if !strings.EqualFold(kind, "Stream") {
					continue
				}
				s = strings.TrimSpace(s[:i])
			}
			if s == "" || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "@") {
				continue
			}
			portStr := s
			if i := strings.LastIndexByte(s, ':'); i >= 0 {
				portStr = s[i+1:]
			}
			if p, err := strconv.Atoi(strings.TrimSpace(portStr)); err == nil {
				add(p)
			}
		}
	}
	active := false
	var listens []string
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			flushBlock(active, listens)
			active = false
			listens = nil
			continue
		}
		if v, ok := strings.CutPrefix(t, "ActiveState="); ok {
			switch strings.TrimSpace(v) {
			case "active", "activating", "reloading", "listening":
				active = true
			default:
				active = false
			}
		} else if v, ok := strings.CutPrefix(t, "Listen="); ok {
			listens = append(listens, v)
		} else if v, ok := strings.CutPrefix(t, "ListenStream="); ok {
			listens = append(listens, v)
		}
	}
	flushBlock(active, listens)
	sort.Ints(ports)
	return ports
}

// readSSHDConfigPorts 从 <root>/etc/ssh/sshd_config 及其 Include（含 sshd_config.d/*.conf）解析全局 Port 指令。
func readSSHDConfigPorts(root string) []int {
	mainPath := filepath.Join(root, "etc", "ssh", "sshd_config")
	if _, err := os.Stat(mainPath); err != nil {
		return nil
	}
	var ports []int
	seenPort := map[int]bool{}
	seenFile := map[string]bool{}
	addPort := func(p int) {
		if p >= 1 && p <= 65535 && !seenPort[p] {
			seenPort[p] = true
			ports = append(ports, p)
		}
	}
	var parseFile func(p string, depth int)
	parseFile = func(p string, depth int) {
		if depth > 3 {
			return
		}
		clean := filepath.Clean(p)
		if seenFile[clean] {
			return
		}
		seenFile[clean] = true
		b, err := os.ReadFile(clean)
		if err != nil {
			return
		}
		for _, raw := range strings.Split(string(b), "\n") {
			if idx := strings.IndexByte(raw, '#'); idx >= 0 {
				raw = raw[:idx]
			}
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				continue
			}
			// OpenSSH 允许 "Port 2222" 或 "Port=2222" 语法
			fields := strings.Fields(trimmed)
			var key string
			var vals []string
			if len(fields) >= 2 && !strings.Contains(fields[0], "=") {
				key = strings.ToLower(fields[0])
				vals = fields[1:]
			} else if k, v, ok := strings.Cut(trimmed, "="); ok {
				key = strings.ToLower(strings.TrimSpace(k))
				vals = strings.Fields(v)
			}
			if key == "" || len(vals) == 0 {
				continue
			}
			if key == "match" {
				break
			}
			switch key {
			case "port":
				if port, err := strconv.Atoi(strings.Trim(vals[0], `"'`)); err == nil {
					addPort(port)
				}
			case "listenaddress":
				addr := strings.Trim(vals[0], `"'`)
				// 仅在显式携带端口时提取（如 0.0.0.0:2222、[2001:db8::1]:2222），跳过纯 IPv6 地址
				if strings.HasPrefix(addr, "[") {
					if idx := strings.LastIndex(addr, "]:"); idx >= 0 {
						if port, err := strconv.Atoi(addr[idx+2:]); err == nil {
							addPort(port)
						}
					}
				} else if strings.Count(addr, ":") == 1 {
					if _, ps, ok := strings.Cut(addr, ":"); ok {
						if port, err := strconv.Atoi(ps); err == nil {
							addPort(port)
						}
					}
				}
			case "include":
				for _, pat := range vals {
					pat = strings.Trim(pat, `"'`)
					if pat == "" {
						continue
					}
					var fullPat string
					if strings.HasPrefix(pat, "/") {
						fullPat = filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(pat, "/")))
					} else {
						fullPat = filepath.Join(root, "etc", "ssh", filepath.FromSlash(pat))
					}
					matches, _ := filepath.Glob(fullPat)
					sort.Strings(matches)
					for _, m := range matches {
						parseFile(m, depth+1)
					}
				}
			}
		}
	}
	parseFile(mainPath, 0)
	if len(ports) == 0 {
		addPort(22)
	}
	sort.Ints(ports)
	return ports
}

func (sc *fwScan) scanProcUDP(byKey map[string]*proto.PortInfo) {
	udpSocks := readListenUDP(sc.proc)
	if len(udpSocks) == 0 {
		return
	}
	want := map[string]bool{}
	for _, s := range udpSocks {
		want[s.inode] = true
	}
	owners := socketPIDs(sc.proc, want)
	for _, s := range udpSocks {
		p := addPort(byKey, s.port, "udp")
		p.Listen = addHost(p.Listen, s.host)
		sc.fillListenPID(p, s.port, "udp", owners[s.inode])
	}
}

func (sc *fwScan) fillListenPID(p *proto.PortInfo, port int, pr string, pid int) {
	if pid <= 0 || (p.PID > 0 && p.PID < pid) {
		return
	}
	p.PID = pid
	b, _ := os.ReadFile(filepath.Join(sc.proc, strconv.Itoa(pid), "comm"))
	p.Process = strings.TrimSpace(string(b))
	if cg, err := os.ReadFile(filepath.Join(sc.proc, strconv.Itoa(pid), "cgroup")); err == nil {
		unit, ctr := cgroupOwner(string(cg))
		p.Unit, p.Container = unit, shortID(ctr)
	}
	p.Ferry = p.Unit != "" && sc.ferryUnit(p.Unit)
	p.Docker = p.Process == "docker-proxy"
	if pr == "tcp" && p.Process == "sshd" {
		sc.ssh[port] = true
	}
}

type ssListenEntry struct {
	port   int
	host   string
	pid    int
	isSSHD bool
}

// splitPortSSAddr 解析 ss -lntp / ss -lnup 的本端地址，兼容带网卡后缀的监听（如 127.0.0.53%lo:53、0.0.0.0%eth0:80、[fe80::1%eth0]:22）。
func splitPortSSAddr(addr string) (host, port string, ok bool) {
	i := strings.LastIndexByte(addr, ':')
	if i < 0 {
		return "", "", false
	}
	h, p := addr[:i], addr[i+1:]
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if pct := strings.IndexByte(h, '%'); pct >= 0 {
		h = h[:pct]
	}
	return splitSSAddr(h + ":" + p)
}

// ssListen 用 ss -lntp / ss -lnup 读出宿主机全部监听端口及最小进程号；没有 ss 或读不到进程号（非 root）时返回 nil。
func (sc *fwScan) ssListen(pr string) []ssListenEntry {
	cmd, wantState := "ss -lntp 2>/dev/null", "LISTEN"
	if pr == "udp" {
		cmd, wantState = "ss -lnup 2>/dev/null", "UNCONN"
	}
	out, err := sc.run(cmd, 10*time.Second)
	if err != nil || !strings.Contains(out, wantState) {
		return nil
	}
	var entries []ssListenEntry
	sawPID := false
	for _, line := range splitLines(out) {
		f := strings.Fields(line)
		if len(f) < 5 || f[0] != wantState {
			continue
		}
		if pr == "udp" {
			// 只收未指定对端（监听态）的 UDP socket
			peer := f[4]
			if !strings.HasSuffix(peer, ":*") && !strings.HasSuffix(peer, ":0") {
				continue
			}
		}
		host, portStr, ok := splitPortSSAddr(f[3])
		if !ok {
			continue
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 {
			continue
		}
		minPID := 0
		for _, m := range reSSPid.FindAllStringSubmatch(line, -1) {
			pid, err := strconv.Atoi(m[1])
			if err != nil || pid <= 0 {
				continue
			}
			sawPID = true
			if minPID == 0 || pid < minPID {
				minPID = pid
			}
		}
		isSSHD := pr == "tcp" && strings.Contains(line, `"sshd",pid=`)
		entries = append(entries, ssListenEntry{port: port, host: host, pid: minPID, isSSHD: isSSHD})
	}
	if !sawPID {
		return nil
	}
	return entries
}

// finish 给每个端口标上防火墙的状态，排好序。
func (sc *fwScan) finish(rep *proto.PortReport, st *fwState, byKey map[string]*proto.PortInfo, dockerActive bool, invKV map[string]string) (*proto.PortReport, *fwState) {
	var ifaces map[string]string
	if sc.ifaces != nil {
		ifaces = sc.ifaces()
	}
	for _, p := range byKey {
		if len(p.Listen) > 0 && p.Listen[0] == "*" {
			p.Listen = []string{"*"}
		}
		markIfaces(p, ifaces)
		state, rule := st.decide(p.Port, p.Proto)
		p.Firewall = state
		if rule != nil {
			p.Rule, p.Temp = rule.label, rule.temp
		}
		if state == "partial" {
			v6Open := rule != nil && strings.Contains(rule.label, "IPv6 全部放行")
			if !v6Open && st.dualStack {
				if s6, _ := st.decideFamily(p.Port, p.Proto, "v6"); s6 == "open" {
					v6Open = true
				}
			}
			p.Sources = st.decideSources(p.Port, p.Proto)
			if len(p.Sources) > 1 {
				p.Rule = fmt.Sprintf("%d/%s 只允许 %s 等 %d 个来源", p.Port, p.Proto, p.Sources[0], len(p.Sources))
				if v6Open {
					p.Rule += "；IPv6 全部放行"
				}
			} else if len(p.Sources) == 0 {
				if gsrcs := st.decideGlobalSources(p.Port, p.Proto); len(gsrcs) > 1 {
					p.Rule = fmt.Sprintf("所有端口 只允许 %s 等 %d 个来源", gsrcs[0], len(gsrcs))
					if v6Open {
						p.Rule += "；IPv6 全部放行"
					}
				}
			}
		}
		// 若仅 ip6tables（IPv6）在拦截而 IPv4（iptables）未拦截，对外监听 IPv4 地址（含 *）的端口经 IPv4 实际可直接连通，不能标为「防火墙拦着」。
		if st.Kind == "iptables" && st.ipt != nil && !st.ipt.v4Active && st.ipt.v6Active && listensExternalIPv4(p.Listen) && p.Firewall != "open" {
			p.Firewall = "open"
			p.Sources = nil
			p.Temp = false
			p.Rule = "仅 IPv6 拦截（IPv4 未拦截）"
		}
		p.SSH = p.Proto == "tcp" && sc.protected(p.Port)
		rep.Ports = append(rep.Ports, *p)
	}
	sort.Slice(rep.Ports, func(i, j int) bool {
		a, b := rep.Ports[i], rep.Ports[j]
		if a.Port != b.Port {
			return a.Port < b.Port
		}
		return a.Proto < b.Proto
	})
	if os.Geteuid() != 0 && sc.proc == "/proc" {
		rep.Notes = append(rep.Notes, "agent 没有以 root 运行，其他用户的进程可能看不到")
	}
	// 复制一份再填 Disable / Docker / Installed，避免并发读 fwCache 时改写共享缓存里的状态
	cp := *st
	st = &cp
	st.Disable = st.Active && (st.Kind == "firewalld" || st.Kind == "ufw")
	sc.applyFirewallInventory(st, invKV)
	if st.Enable || st.Disable || st.Kind == "" || len(st.Installed) > 0 {
		st.Docker = dockerActive
	}
	rep.Firewall = st.Firewall
	return rep, st
}

// protected SSH 端口：sshd 监听的，和 Ferry 连服务器用的。
func (sc *fwScan) protected(port int) bool {
	if sc.ssh[port] {
		return true
	}
	for _, k := range sc.keep {
		if k == port {
			return true
		}
	}
	return false
}

// addHost 把监听地址加进列表（不重复，排好序）。
func addHost(list []string, h string) []string {
	for _, v := range list {
		if v == h {
			return list
		}
	}
	list = append(list, h)
	sort.Slice(list, func(i, j int) bool { return list[i] == "*" || (list[j] != "*" && list[i] < list[j]) })
	return list
}

func (sc *fwScan) ferryUnit(unit string) bool {
	b, err := os.ReadFile(filepath.Join(sc.unitDir, unit))
	return err == nil && strings.HasPrefix(string(b), ManagedMarker)
}

// ---------------------------------------------------------------- 监听的 socket

type listenSock struct {
	port  int
	host  string // *、127.0.0.1、[::1]……
	inode string
}

// readListen /proc/net/tcp、tcp6 里处于监听状态的 socket（主机的网络；容器自己网络里的看不到）。
func readListen(proc string) []listenSock {
	var out []listenSock
	for _, name := range []string{"tcp", "tcp6"} {
		b, err := os.ReadFile(filepath.Join(proc, "net", name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 10 || f[3] != "0A" { // 0A = LISTEN
				continue
			}
			hostHex, portHex, ok := strings.Cut(f[1], ":")
			if !ok {
				continue
			}
			port, err := strconv.ParseInt(portHex, 16, 32)
			if err != nil || port <= 0 {
				continue
			}
			out = append(out, listenSock{port: int(port), host: hexHost(hostHex), inode: f[9]})
		}
	}
	return out
}

// readListenUDP /proc/net/udp、udp6 里处于未绑定对端（监听）状态的 socket。
func readListenUDP(proc string) []listenSock {
	var out []listenSock
	for _, name := range []string{"udp", "udp6"} {
		b, err := os.ReadFile(filepath.Join(proc, "net", name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 10 || f[3] != "07" { // 07 = UDP UNCONN / CLOSE (listening)
				continue
			}
			if _, remPortHex, ok := strings.Cut(f[2], ":"); !ok || remPortHex != "0000" {
				continue
			}
			hostHex, portHex, ok := strings.Cut(f[1], ":")
			if !ok {
				continue
			}
			port, err := strconv.ParseInt(portHex, 16, 32)
			if err != nil || port <= 0 {
				continue
			}
			out = append(out, listenSock{port: int(port), host: hexHost(hostHex), inode: f[9]})
		}
	}
	return out
}

// socketPIDs 这些 socket 属于哪个进程（有多个时取进程号最小的）。
func socketPIDs(proc string, want map[string]bool) map[string]int {
	out := map[string]int{}
	if len(want) == 0 {
		return out
	}
	ents, _ := os.ReadDir(proc)
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join(proc, e.Name(), "fd")
		fds, _ := os.ReadDir(dir)
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err != nil || !strings.HasPrefix(link, "socket:[") {
				continue
			}
			ino := strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")
			if want[ino] {
				if cur, ok := out[ino]; !ok || pid < cur {
					out[ino] = pid
				}
			}
		}
	}
	return out
}

// ---------------------------------------------------------------- Docker

// docker 运行中的容器映射到主机的端口，以及容器是怎么建的（1Panel、compose）。返回容器短 ID → 容器名，读不到时返回说明。
func (sc *fwScan) docker(add func(int, string) *proto.PortInfo) (map[string]string, string) {
	out, err := sc.run("command -v docker >/dev/null 2>&1 || exit 0; docker ps --no-trunc --format '{{.ID}}\t{{.Names}}\t{{.Ports}}\t{{.Labels}}' 2>&1", 15*time.Second)
	return parseDockerPorts(out, err, add)
}

func parseDockerPorts(out string, err error, add func(int, string) *proto.PortInfo) (map[string]string, string) {
	if err != nil {
		msg := strings.TrimSpace(out)
		if strings.Contains(msg, "Cannot connect to the Docker daemon") || strings.Contains(msg, "Is the docker daemon running") {
			return nil, ""
		}
		return nil, "读取 Docker 容器的端口映射失败：" + clipLine(msg)
	}
	names := map[string]string{}
	for _, line := range splitLines(out) {
		f := strings.SplitN(line, "\t", 4)
		if len(f) < 2 {
			continue
		}
		name := strings.TrimPrefix(strings.Split(f[1], ",")[0], "/")
		names[shortID(f[0])] = name
		if len(f) < 3 {
			continue
		}
		var labels map[string]string
		if len(f) == 4 {
			labels = parseLabels(f[3])
		}
		for _, m := range dockerMaps(f[2]) {
			p := add(m.port, m.proto)
			p.Listen = addHost(p.Listen, m.host)
			p.Docker, p.Container, p.CtrPort = true, name, m.ctr
			switch {
			case labels["createdBy"] == "1Panel" || strings.HasPrefix(name, "1Panel-"):
				p.Manager = "1Panel"
			case labels["com.docker.compose.project"] != "":
				p.Manager = "compose"
				p.ComposeFile, _, _ = strings.Cut(labels["com.docker.compose.project.config_files"], ",")
				p.ComposeDir = labels["com.docker.compose.project.working_dir"]
				p.ComposeService = labels["com.docker.compose.service"]
			}
		}
	}
	return names, ""
}

// dockerMap 一条端口映射：主机地址:端口 → 容器端口。
type dockerMap struct {
	host      string // *、127.0.0.1、[::1]
	port, ctr int
	proto     string
}

// dockerMaps docker ps 的 Ports：0.0.0.0:3306->3306/tcp, :::3306->3306/tcp, 33060/tcp, 0.0.0.0:8000-8002->8000-8002/tcp
// → 映射到主机的每个端口（范围展开，最多 100 个）。
func dockerMaps(s string) []dockerMap {
	var out []dockerMap
	seen := map[string]bool{}
	rng := func(v string) (int, int, bool) {
		a, b, isRange := strings.Cut(v, "-")
		lo, err1 := strconv.Atoi(a)
		hi, err2 := lo, error(nil)
		if isRange {
			hi, err2 = strconv.Atoi(b)
		}
		return lo, hi, err1 == nil && err2 == nil && lo > 0 && lo <= hi && hi <= 65535
	}
	for _, part := range strings.Split(s, ",") {
		host, ctr, ok := strings.Cut(strings.TrimSpace(part), "->")
		if !ok {
			continue
		}
		pr := "tcp"
		if c, p, ok := strings.Cut(ctr, "/"); ok {
			ctr, pr = c, p
		}
		i := strings.LastIndexByte(host, ':')
		if i < 0 {
			continue
		}
		addr := host[:i]
		switch addr {
		case "0.0.0.0", "::", "[::]", "":
			addr = "*"
		}
		if strings.Contains(addr, ":") && !strings.HasPrefix(addr, "[") {
			addr = "[" + addr + "]"
		}
		hlo, hhi, ok1 := rng(host[i+1:])
		clo, chi, ok2 := rng(ctr)
		if !ok1 || !ok2 || hhi-hlo != chi-clo || hhi-hlo > 100 {
			continue
		}
		for k := 0; k <= hhi-hlo; k++ {
			key := fmt.Sprintf("%s:%d/%s", addr, hlo+k, pr)
			if !seen[key] {
				seen[key] = true
				out = append(out, dockerMap{host: addr, port: hlo + k, ctr: clo + k, proto: pr})
			}
		}
	}
	return out
}

// ---------------------------------------------------------------- 防火墙

// firewall 看服务器用的是哪种防火墙，读出端口规则。
func (sc *fwScan) firewall() *fwState {
	// firewall-cmd 每次都要启动 Python、连 D-Bus（CentOS 7 上一次约 0.65 秒）：在运行没有先问 systemd（几毫秒）
	fwd, _ := sc.run("if ! command -v firewall-cmd >/dev/null 2>&1; then echo none; "+
		"elif systemctl is-active --quiet firewalld 2>/dev/null; then echo running; "+
		"else LC_ALL=C firewall-cmd --state 2>&1; fi", fwTimeout)
	fwd = strings.TrimSpace(fwd)
	if fwd == "running" {
		return sc.firewalld()
	}
	kind := ""
	if fwd != "none" && fwd != "" {
		kind = "firewalld" // 装了没运行
	}
	if out, err := sc.run("if command -v ufw >/dev/null 2>&1; then LC_ALL=C ufw status verbose 2>&1; else echo none; fi", fwTimeout); err == nil {
		if st, lines := parseUFW(out); st != nil {
			if st.Active {
				sc.ufwRules(st, lines)
				return st
			}
			kind = "ufw"
		}
	}
	// 都没开：INPUT 链里有没有别的拦截规则（含多级自定义子链与 IPv6），IPv4 与 IPv6 并行探测
	var (
		v4Out, v6Out       string
		v4Chains, v6Chains map[string]string
		v4Order, v6Order   []string
		v4OK, v6OK         bool
	)
	eachParallel(2, 2, func(i int) {
		if i == 0 {
			v4Out, v4Chains, v4Order, v4OK = sc.fetchIptablesFilter("iptables")
		} else {
			v6Out, v6Chains, v6Order, v6OK = sc.fetchIptablesFilter("ip6tables")
		}
	})
	if (v4OK && iptablesFilteringWithChains(v4Out, v4Chains)) || (v6OK && iptablesFilteringWithChains(v6Out, v6Chains)) {
		return sc.iptablesState(v4Out, v6Out, v4Chains, v6Chains, v4Order, v6Order)
	}
	if out, err := sc.run("nft list ruleset 2>/dev/null", fwTimeout); err == nil && nftFiltering(out) {
		return nftState(out)
	}
	why := "服务器上没有防火墙（firewalld 或 ufw）：所有端口都不拦"
	switch kind {
	case "firewalld":
		why = "firewalld 装了但没有运行：所有端口都不拦"
	case "ufw":
		why = "ufw 装了但没有启用：所有端口都不拦"
	}
	return &fwState{Firewall: proto.Firewall{Kind: kind, Why: why, Enable: kind != ""}}
}

// listensExternalIPv4 判断端口监听地址列表是否包含非回环 IPv4 地址（含通配 *）。
func listensExternalIPv4(listen []string) bool {
	for _, h := range listen {
		if h == "*" {
			return true
		}
		if strings.HasPrefix(h, "[") || strings.Contains(h, ":") {
			continue
		}
		if !strings.HasPrefix(h, "127.") {
			return true
		}
	}
	return false
}

// fetchIptablesFilter 读取整个 filter 表规则：优先单次执行 `iptables -S` 一次性拿到 INPUT 与全部嵌套子链；
// 若命令不可用或测试桩仅模拟 `iptables -S INPUT`，则自动退回 BFS 逐链递归拉取（最深支持多级子链）。
func (sc *fwScan) fetchIptablesFilter(bin string) (inputOut string, chains map[string]string, order []string, ok bool) {
	if fullOut, err := sc.run(bin+" -S 2>/dev/null", fwTimeout); err == nil && strings.TrimSpace(fullOut) != "" {
		inOut, allChains := splitIptablesDump(fullOut)
		if strings.TrimSpace(inOut) != "" {
			ch, ord := reachableIptChains(inOut, allChains)
			return inOut, ch, ord, true
		}
	}
	inOut, err := sc.run(bin+" -S INPUT 2>/dev/null", fwTimeout)
	if err != nil || strings.TrimSpace(inOut) == "" {
		return "", nil, nil, false
	}
	ch, ord := sc.fetchIptablesChainsBFS(bin, inOut)
	return inOut, ch, ord, true
}

// fetchIptablesChainsBFS 按广度优先递归读取 INPUT 跳转到的所有自定义子链规则（最多 32 条链，跳过 fail2ban）。
func (sc *fwScan) fetchIptablesChainsBFS(bin, inputOut string) (map[string]string, []string) {
	queue := iptChainTargets(inputOut)
	if len(queue) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	var order []string
	seen := map[string]bool{"INPUT": true}
	for len(queue) > 0 && len(order) < 32 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		text, err := sc.run(bin+" -S "+shellQuote(name)+" 2>/dev/null", fwTimeout)
		if err != nil || strings.TrimSpace(text) == "" {
			continue
		}
		out[name] = text
		order = append(order, name)
		for _, sub := range iptChainTargets(text) {
			if !seen[sub] {
				queue = append(queue, sub)
			}
		}
	}
	return out, order
}

// ---------------------------------------------------------------- firewalld

func (sc *fwScan) firewalld() *fwState {
	st := &fwState{Firewall: proto.Firewall{Kind: "firewalld", Active: true, Manage: true}, deflt: "blocked"}
	ifc := defaultIface(sc.proc)
	if !reSafe.MatchString(ifc) {
		ifc = ""
	}
	// firewall-cmd 每次约 0.65 秒（CentOS 7）：运行时、永久配置的全部区域同时各读一次，
	// 区域从运行时的 interfaces 里找，不再一条一条地问（原来要连着起 4 次）。
	var all [2]string
	var allErr [2]error
	n := 2
	if sc.runtimeOnly {
		n = 1
	}
	eachParallel(n, 2, func(i int) {
		perm := ""
		if i == 1 {
			perm = " --permanent"
		}
		all[i], allErr[i] = sc.run("LC_ALL=C firewall-cmd"+perm+" --list-all-zones 2>&1", fwTimeout)
	})
	var zones, permZones map[string]string
	if allErr[0] == nil {
		zones = splitZones(all[0])
	}
	if allErr[1] == nil {
		permZones = splitZones(all[1])
	}
	zone := ""
	if ifc != "" {
		for name, text := range zones {
			if contains(parseZone(text).interfaces, ifc) {
				zone = name
				break
			}
		}
		if zone == "" && zones == nil { // 读不了全部区域（很老的版本）：照旧问网卡在哪个区域
			if out, err := sc.run("LC_ALL=C firewall-cmd --get-zone-of-interface="+ifc+" 2>/dev/null", fwTimeout); err == nil {
				zone = strings.TrimSpace(out)
			}
		}
	}
	if zone == "" {
		zone = defaultZoneFromAll(zones)
	}
	if zone == "" {
		out, _ := sc.run("LC_ALL=C firewall-cmd --get-default-zone 2>&1", fwTimeout)
		zone = strings.TrimSpace(out)
	}
	if !reSafe.MatchString(zone) {
		st.Manage, st.deflt, st.Why = false, "", "读不到 firewalld 的区域："+clipLine(zone)
		return st
	}
	st.Zone = zone
	if len(zones) > 0 {
		var znames []string
		for name, ztext := range zones {
			zp := parseZone(ztext)
			if name == zone || len(zp.interfaces) > 0 || strings.Contains(strings.SplitN(ztext, "\n", 2)[0], "active") {
				item := name
				if len(zp.interfaces) > 0 {
					item += " (" + strings.Join(zp.interfaces, ",") + ")"
				}
				znames = append(znames, item)
			}
		}
		sort.Strings(znames)
		st.Zones = znames
	}
	text, ok := zones[zone]
	if !ok {
		out, err := sc.run("LC_ALL=C firewall-cmd --zone="+zone+" --list-all 2>&1", fwTimeout)
		if err != nil {
			st.Manage, st.deflt, st.Why = false, "", "读取 firewalld 的规则失败："+clipLine(strings.TrimSpace(out))
			return st
		}
		text = out
	}
	st.RawRules = clipRawRules(text)
	z := parseZone(text)
	var perm *fwZone // 永久配置：对比出只在运行时的规则
	if p, ok := permZones[zone]; ok {
		perm = parseZone(p)
	} else if !sc.runtimeOnly {
		if out, err := sc.run("LC_ALL=C firewall-cmd --permanent --zone="+zone+" --list-all 2>&1", fwTimeout); err == nil {
			perm = parseZone(out)
		}
	}
	temp := func(list func(*fwZone) []string, v string) bool { return perm != nil && !contains(list(perm), v) }
	if z.target == "ACCEPT" {
		st.deflt, st.Manage = "open", false
		st.Why = "区域 " + zone + " 设成了放行全部（target: ACCEPT），不需要逐个放行端口"
	}

	// 富规则里不限来源的拦截先生效；其余都是放行，顺序无所谓
	var rich []fwRule
	for _, rr := range z.rich {
		for _, r := range sc.richRule(rr) {
			r.temp = temp(func(z *fwZone) []string { return z.rich }, rr)
			rich = append(rich, r)
		}
	}
	for _, r := range rich {
		if !r.allow && r.source == "" {
			st.rules = append(st.rules, r)
		}
	}
	for _, svc := range z.services {
		ports := sc.servicePorts(svc)
		label := "服务 " + svc
		if len(ports) > 0 {
			label += "（" + strings.Join(ports, " ") + "）"
		}
		st.Rules = append(st.Rules, label)
		for _, p := range ports {
			if lo, hi, pr, ok := parsePortProto(p, "-"); ok {
				st.rules = append(st.rules, fwRule{lo: lo, hi: hi, proto: pr, allow: true, kind: "service", spec: svc, label: label,
					temp: temp(func(z *fwZone) []string { return z.services }, svc)})
			}
		}
	}
	for _, p := range z.ports {
		lo, hi, pr, ok := parsePortProto(p, "-")
		if !ok {
			continue
		}
		r := fwRule{lo: lo, hi: hi, proto: pr, allow: true, kind: "port", spec: p, label: p, temp: temp(func(z *fwZone) []string { return z.ports }, p)}
		if lo != hi {
			r.kind, r.label = "range", "范围 "+p
		}
		st.Rules = append(st.Rules, r.label)
		st.rules = append(st.rules, r)
	}
	for _, r := range rich {
		if r.allow || r.source != "" {
			st.rules = append(st.rules, r)
		}
		if !contains(st.Rules, r.label) {
			st.Rules = append(st.Rules, r.label)
		}
	}
	return st
}

// fwZone firewall-cmd --list-all 的内容。
type fwZone struct {
	target                            string
	interfaces, services, ports, rich []string
}

// splitZones firewall-cmd --list-all-zones 的输出按区域分开：区域名 → 这个区域的 --list-all 内容。
// 区域名那行顶格（public (active)），其余各行缩进。
// defaultZoneFromAll 新版 firewalld 的 --list-all-zones 首行会标明默认区域，如 "public (default, active)"。
// 能直接认出来就不用再起一次 firewall-cmd --get-default-zone。
func defaultZoneFromAll(zones map[string]string) string {
	for name, text := range zones {
		head, _, _ := strings.Cut(text, "\n")
		_, rest, ok := strings.Cut(head, "(")
		if !ok {
			continue
		}
		inside, _, ok := strings.Cut(rest, ")")
		if !ok {
			continue
		}
		for _, tag := range strings.Split(inside, ",") {
			if strings.TrimSpace(tag) == "default" {
				return name
			}
		}
	}
	return ""
}

func splitZones(s string) map[string]string {
	out := map[string]string{}
	name := ""
	var b strings.Builder
	flush := func() {
		if name != "" {
			out[name] = b.String()
		}
		b.Reset()
	}
	for _, line := range strings.Split(s, "\n") {
		if line != "" && line[0] != ' ' && line[0] != '\t' {
			flush()
			name = strings.Fields(line)[0]
		}
		if name != "" {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	flush()
	return out
}

func parseZone(s string) *fwZone {
	z := &fwZone{}
	inRich := false
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if inRich {
			if strings.HasPrefix(t, "rule ") {
				z.rich = append(z.rich, t)
				continue
			}
			inRich = false
		}
		k, v, ok := strings.Cut(t, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "target":
			z.target = v
		case "interfaces":
			z.interfaces = strings.Fields(v)
		case "services":
			z.services = strings.Fields(v)
		case "ports":
			z.ports = strings.Fields(v)
		case "rich rules":
			inRich = true
		}
	}
	return z
}

var (
	reRichPort = regexp.MustCompile(`port port="?([0-9]+(?:-[0-9]+)?)"? protocol="?(tcp|udp)"?`)
	reRichSvc  = regexp.MustCompile(`service name="?([A-Za-z0-9._-]+)"?`)
	reRichSrc  = regexp.MustCompile(`source (not )?address="?([^" ]+)"?`)
	reSvcPort  = regexp.MustCompile(`<port\s+([^>]*)/?>`)
	reXMLAttr  = regexp.MustCompile(`(\w+)="([^"]*)"`)
)

// richRule 富规则里的端口（不认识的、只拦某些来源的不算）。
func (sc *fwScan) richRule(rr string) []fwRule {
	allow := strings.HasSuffix(rr, " accept") || strings.Contains(rr, " accept ")
	if !allow && !strings.Contains(rr, " reject") && !strings.Contains(rr, " drop") {
		return nil
	}
	src := ""
	if m := reRichSrc.FindStringSubmatch(rr); m != nil {
		if m[1] != "" { // source not address：太复杂，不算
			return nil
		}
		src = m[2]
	}
	if !allow && src != "" {
		return nil
	}
	var ports []string
	if m := reRichPort.FindStringSubmatch(rr); m != nil {
		ports = []string{m[1] + "/" + m[2]}
	} else if m := reRichSvc.FindStringSubmatch(rr); m != nil {
		ports = sc.servicePorts(m[1])
	}
	var out []fwRule
	for _, p := range ports {
		lo, hi, pr, ok := parsePortProto(p, "-")
		if !ok {
			continue
		}
		label := p
		switch {
		case !allow:
			label = "拦截 " + p + "（富规则）"
		case src != "":
			label = p + " 只允许 " + src
		default:
			label = p + "（富规则）"
		}
		out = append(out, fwRule{lo: lo, hi: hi, proto: pr, allow: allow, source: src, kind: "rich", spec: rr, label: label})
	}
	return out
}

// servicePorts firewalld 服务带的端口（22/tcp……）：先看 /etc/firewalld/services，再看 /usr/lib/firewalld/services。
func (sc *fwScan) servicePorts(svc string) []string {
	if !reSafe.MatchString(svc) {
		return nil
	}
	for _, d := range []string{"etc/firewalld/services", "usr/lib/firewalld/services"} {
		b, err := os.ReadFile(filepath.Join(sc.root, d, svc+".xml"))
		if err != nil {
			continue
		}
		var out []string
		for _, m := range reSvcPort.FindAllStringSubmatch(string(b), -1) {
			at := map[string]string{}
			for _, kv := range reXMLAttr.FindAllStringSubmatch(m[1], -1) {
				at[kv[1]] = kv[2]
			}
			if at["port"] != "" && (at["protocol"] == "tcp" || at["protocol"] == "udp") {
				out = append(out, at["port"]+"/"+at["protocol"])
			}
		}
		return out
	}
	// 没有定义文件（老版本放在别处）：问 firewall-cmd
	out, err := sc.run("LC_ALL=C firewall-cmd --info-service="+svc+" 2>/dev/null", fwTimeout)
	if err != nil {
		return nil
	}
	for _, l := range splitLines(out) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "ports:"); ok {
			return strings.Fields(v)
		}
	}
	return nil
}

// parsePortProto 8080/tcp、8000-8100/tcp（ufw 的范围用 :）→ 范围与协议；没写协议时 pr 为空。
func parsePortProto(s, rangeSep string) (lo, hi int, pr string, ok bool) {
	p, pr, _ := strings.Cut(s, "/")
	if pr != "" && pr != "tcp" && pr != "udp" {
		return 0, 0, "", false
	}
	a, b, isRange := strings.Cut(p, rangeSep)
	lo, err1 := strconv.Atoi(a)
	hi, err2 := lo, error(nil)
	if isRange {
		hi, err2 = strconv.Atoi(b)
	}
	if err1 != nil || err2 != nil || lo < 1 || hi > 65535 || lo > hi {
		return 0, 0, "", false
	}
	return lo, hi, pr, true
}

// defaultIface 默认路由走的网卡（/proc/net/route 里目标为 0 的那条）。
func defaultIface(proc string) string {
	b, err := os.ReadFile(filepath.Join(proc, "net", "route"))
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(b), "\n")[1:] {
		f := strings.Fields(l)
		if len(f) >= 2 && f[1] == "00000000" {
			return f[0]
		}
	}
	return ""
}

// ---------------------------------------------------------------- ufw

// ufwLine ufw status 里的一条入站规则。
type ufwLine struct {
	to, app, verb, from string
	v6                  bool
}

var (
	reUFWRule  = regexp.MustCompile(`^(.*?)\s+(ALLOW|DENY|REJECT|LIMIT)(?: (IN|OUT|FWD))?\s+(.*)$`)
	reUFWPorts = regexp.MustCompile(`^[0-9][0-9,:]*(/(tcp|udp))?$`)
)

// parseUFWFrom 清理 ufw status verbose 的 From 列：先剥离行尾 # comment，再循环剥离 (log-all)、(log) 与 (v6) 标记。
func parseUFWFrom(raw string) (from string, v6 bool) {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, " #"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if idx := strings.Index(s, "\t#"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if strings.HasPrefix(s, "#") {
		s = ""
	}
	for {
		changed := false
		for _, suf := range []string{"(log-all)", "(log)", "(v6)"} {
			if strings.HasSuffix(s, suf) {
				if suf == "(v6)" {
					v6 = true
				}
				s = strings.TrimSpace(strings.TrimSuffix(s, suf))
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	if s == "Anywhere" {
		s = ""
	}
	if strings.Contains(s, ":") {
		v6 = true
	}
	return s, v6
}

// parseUFW ufw status verbose 的结果；不是 ufw 的输出时为 nil。
func parseUFW(out string) (*fwState, []ufwLine) {
	st := &fwState{Firewall: proto.Firewall{Kind: "ufw"}, deflt: "blocked"}
	found, inRules := false, false
	var lines []ufwLine
	hasV6 := false
	for _, l := range splitLines(out) {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(t, "Status:"):
			found = true
			st.Active = strings.TrimSpace(strings.TrimPrefix(t, "Status:")) == "active"
		case strings.HasPrefix(t, "Default:"):
			// Default: deny (incoming), allow (outgoing), disabled (routed)
			for _, part := range strings.Split(strings.TrimPrefix(t, "Default:"), ",") {
				if f := strings.Fields(part); len(f) >= 2 && f[1] == "(incoming)" && f[0] == "allow" {
					st.deflt = "open"
				}
			}
		case strings.HasPrefix(t, "--"):
			inRules = true
		case inRules && t != "":
			m := reUFWRule.FindStringSubmatch(t)
			if m == nil || (m[3] != "" && m[3] != "IN") {
				continue
			}
			toRaw := strings.TrimSpace(m[1])
			toV6 := false
			if strings.HasSuffix(toRaw, " (v6)") {
				toV6 = true
				toRaw = strings.TrimSpace(strings.TrimSuffix(toRaw, " (v6)"))
			}
			from, fromV6 := parseUFWFrom(m[4])
			isV6 := toV6 || fromV6
			if isV6 {
				hasV6 = true
			}
			ln := ufwLine{to: toRaw, verb: strings.ToLower(m[2]), from: from, v6: isV6}
			// 80,443/tcp (Nginx Full)：应用的规则，verbose 时带展开的端口
			if i := strings.LastIndex(toRaw, " ("); i > 0 && strings.HasSuffix(toRaw, ")") {
				ln.to, ln.app = toRaw[:i], toRaw[i+2:len(toRaw)-1]
			}
			lines = append(lines, ln)
		}
	}
	if !found {
		return nil, nil
	}
	if hasV6 {
		st.dualStack = true
		st.defltV6 = st.deflt
	}
	if st.Active {
		st.RawRules = clipRawRules(out)
	}
	if st.deflt == "open" {
		st.Why = "ufw 设成了默认放行所有入站连接，不需要逐个放行端口"
	} else {
		st.Manage = st.Active
	}
	return st, lines
}

// ufwRules 把 ufw 的规则展开成端口（应用名要问 ufw app info）。
func (sc *fwScan) ufwRules(st *fwState, lines []ufwLine) {
	for _, ln := range lines {
		if strings.HasPrefix(ln.to, "Anywhere") { // 只按来源放行（某个地址的全部端口）：不是端口规则
			continue
		}
		allow := ln.verb == "allow" || ln.verb == "limit"
		specs := []string{ln.to}
		kind, spec := "port", ln.to
		switch {
		case ln.app != "":
			kind, spec = "app", ln.app
		case ln.to != "" && (ln.to[0] < '0' || ln.to[0] > '9'): // 只写了应用名
			kind, spec = "app", ln.to
			specs = sc.ufwApp(ln.to)
		case strings.ContainsAny(ln.to, " "): // 带目标地址、网卡：192.168.1.5 22/tcp、22/tcp on eth0
			kind, specs = "complex", nil
			for _, f := range strings.Fields(ln.to) {
				if reUFWPorts.MatchString(f) {
					specs = []string{f}
				}
			}
		}
		var ports []string
		for _, s := range specs {
			p, pr, _ := strings.Cut(s, "/")
			for _, one := range strings.Split(p, ",") {
				if pr != "" {
					one += "/" + pr
				}
				ports = append(ports, one)
			}
		}
		if kind == "port" && len(ports) > 1 {
			kind = "list"
		}
		label := ln.to
		if ln.app != "" || kind == "app" {
			label = "应用 " + spec
			if len(ports) > 0 {
				label += "（" + strings.Join(ports, " ") + "）"
			}
		}
		if ln.from != "" {
			label += " 只允许 " + ln.from
		}
		if !allow {
			label = "拦截 " + label
		}
		fam := "v4"
		if ln.v6 {
			fam = "v6"
		}
		for _, p := range ports {
			lo, hi, pr, ok := parsePortProto(p, ":")
			if !ok {
				continue
			}
			k := kind
			if k == "port" && lo != hi {
				k = "range"
			}
			st.rules = append(st.rules, fwRule{lo: lo, hi: hi, proto: pr, allow: allow, source: ln.from, kind: k, family: fam, spec: spec, verb: ln.verb, label: label})
		}
		if !contains(st.Rules, label) {
			st.Rules = append(st.Rules, label)
		}
	}
}

// ufwApp ufw 应用的端口（ufw app info 的 Ports）。
func (sc *fwScan) ufwApp(name string) []string {
	out, err := sc.run("LC_ALL=C ufw app info "+shellQuote(name)+" 2>/dev/null", fwTimeout)
	if err != nil {
		return nil
	}
	var ports []string
	in := false
	for _, l := range splitLines(out) {
		t := strings.TrimSpace(l)
		switch {
		case t == "Ports:" || t == "Port:":
			in = true
		case in && t != "":
			ports = append(ports, t)
		}
	}
	return ports
}

// ---------------------------------------------------------------- 放行 / 关闭 / 持久化

func (a *Agent) portset() int {
	port, portEnd, pr, action := a.req.Port, a.req.PortEnd, a.req.PortProto, a.req.Action
	if pr == "" {
		pr = "tcp"
	}
	if portEnd == 0 {
		portEnd = port
	}
	switch {
	case port < 1 || port > 65535:
		return a.result(proto.CodeBadInput, fmt.Sprintf("端口无效：%d", port), nil)
	case portEnd < port || portEnd > 65535:
		return a.result(proto.CodeBadInput, fmt.Sprintf("端口范围无效：%d-%d", port, portEnd), nil)
	case pr != "tcp" && pr != "udp":
		return a.result(proto.CodeBadInput, "协议只能是 tcp 或 udp："+pr, nil)
	case action != "open" && action != "close" && action != "persist":
		return a.result(proto.CodeBadInput, "未知操作："+action, nil)
	}
	source, srcFamily, err := normalizePortSource(a.req.PortSource)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	isRange := portEnd > port
	what := fmt.Sprintf("%d/%s", port, pr)
	if isRange {
		what = fmt.Sprintf("%d-%d/%s", port, portEnd, pr)
	}
	if source != "" {
		what += "（来源 " + source + "）"
	}

	unlock, err := a.fwLock()
	if err != nil {
		return a.result(proto.CodeLocked, "另一个防火墙操作正在进行："+err.Error(), nil)
	}
	defer unlock()
	sc := a.fwScanner()
	rep, st := sc.report()
	// Docker 映射的端口不经过防火墙：在 DOCKER-USER 里拦（单端口无来源时）
	if !isRange && source == "" && action != "persist" {
		for i := range rep.Ports {
			if p := &rep.Ports[i]; p.Port == port && p.Proto == pr && p.Docker {
				return a.dockerPortSet(sc, rep, p, action)
			}
		}
	}
	if !st.Manage {
		why := st.Why
		if why == "" {
			why = "Ferry 改不了这台服务器的防火墙"
		}
		if st.Enable {
			why += "：先打开防火墙（ferry port enable，或桌面版「端口」里的「打开防火墙」）"
		}
		return a.result(proto.CodeFailed, why, nil)
	}
	if action == "close" && pr == "tcp" {
		for p := port; p <= portEnd; p++ {
			if sc.protected(p) {
				return a.result(proto.CodeBadInput, fmt.Sprintf("%d 是 SSH 端口（Ferry 用它连服务器），关掉就连不上了：不能关闭", p), nil)
			}
		}
	}

	state, rule := st.decide(port, pr)
	var cmds []string
	label := map[string]string{"open": "放行", "close": "关闭", "persist": "持久化"}[action]

	switch action {
	case "persist":
		if st.Kind == "iptables" {
			pcmd := iptablesPersistCmd(st)
			if pcmd == "" {
				return a.result(proto.CodeFailed, "服务器未安装 iptables 持久化服务（iptables-services 或 iptables-persistent），无法写入永久配置", nil)
			}
			cmds = []string{pcmd}
		} else if st.Kind == "firewalld" {
			if rule == nil || !rule.temp {
				a.info(proto.EvFirewall, "", "%s 已经在永久配置中", what)
				return a.portDone(sc)
			}
			cmds = persistCmds(st, rule)
			if len(cmds) == 0 {
				return a.result(proto.CodeFailed, fmt.Sprintf("规则（%s）暂不支持自动写入永久配置，请在终端处理", rule.label), nil)
			}
		} else {
			a.info(proto.EvFirewall, "", "%s 的规则本身即永久生效", st.Kind)
			return a.portDone(sc)
		}

	case "open":
		if source == "" && !isRange {
			switch {
			case state == "open":
				a.info(proto.EvFirewall, "", "%s 已经放行了", what)
				return a.portDone(sc)
			case rule != nil && !rule.allow:
				return a.result(proto.CodeFailed, fmt.Sprintf("有一条拦截 %s 的规则（%s）：Ferry 不改拦截规则，请在终端处理", what, rule.label), nil)
			}
		} else if source != "" {
			if st.findSourceRule(port, portEnd, pr, source) != nil {
				a.info(proto.EvFirewall, "", "%s 已经放行了", what)
				return a.portDone(sc)
			}
			if rule != nil && !rule.allow && rule.source == "" {
				return a.result(proto.CodeFailed, fmt.Sprintf("有一条拦截 %d/%s 的规则（%s）：Ferry 不改拦截规则，请在终端处理", port, pr, rule.label), nil)
			}
		}
		cmds = openCmdsWithOpts(st, port, portEnd, pr, source, srcFamily)

	case "close":
		checkSharedClose := func(target *fwRule) (int, string) {
			var others []string
			for _, r := range st.rules {
				if r.kind != target.kind || r.spec != target.spec || r.chain != target.chain || r.family != target.family {
					continue
				}
				if (r.source == "") != (target.source == "") || (target.source != "" && !sourcesEqual(r.source, target.source)) {
					continue
				}
				for p := r.lo; p <= r.hi; p++ {
					if (r.proto == "" || r.proto == "tcp") && sc.protected(p) {
						return proto.CodeBadInput, fmt.Sprintf("放行 %s 的规则（%s）也放行了 SSH 端口 %d，关掉就连不上了：不能关闭", what, target.label, p)
					}
				}
				if r.lo != port || r.hi != portEnd || (r.proto != "" && r.proto != pr) {
					txt := portText(r)
					if !contains(others, txt) {
						others = append(others, txt)
					}
				}
			}
			if len(others) > 0 {
				a.warn(proto.EvFirewall, "", "%s 是「%s」放行的：这条规则带的 %s 也会一起关闭", what, target.label, strings.Join(others, "、"))
			}
			return proto.CodeOK, ""
		}
		checkUnscopedRule := func(target *fwRule) (int, string) {
			switch target.kind {
			case "port", "service", "app":
			case "range":
				if isRange && target.lo == port && target.hi == portEnd {
					// 整段范围精确匹配：允许关闭
				} else {
					return proto.CodeFailed, fmt.Sprintf("%d 在放行的端口范围里（%s）：Ferry 不拆分范围，请在终端处理", port, target.label)
				}
			case "list":
				return proto.CodeFailed, fmt.Sprintf("%d 和别的端口写在同一条规则里（%s）：Ferry 不拆这种规则，请在终端处理", port, target.label)
			default:
				return proto.CodeFailed, fmt.Sprintf("放行 %s 的是一条复杂规则（%s）：Ferry 不改，请在终端处理", what, target.label)
			}
			if target.kind != "port" {
				if code, msg := checkSharedClose(target); code != proto.CodeOK {
					return code, msg
				}
			}
			if target.kind == "port" && target.proto == "" {
				a.warn(proto.EvFirewall, "", "放行 %s 的规则（%s）没写协议，tcp、udp 会一起关闭", what, target.label)
			}
			return proto.CodeOK, ""
		}
		if source != "" {
			srcRule := st.findSourceRule(port, portEnd, pr, source)
			if srcRule == nil {
				a.info(proto.EvFirewall, "", "%s 没有匹配的来源放行规则", what)
				return a.portDone(sc)
			}
			if srcRule.kind == "list" {
				return a.result(proto.CodeFailed, fmt.Sprintf("%d 和别的端口写在同一条规则里（%s）：Ferry 不拆这种规则，请在终端处理", port, srcRule.label), nil)
			}
			if srcRule.kind == "complex" && st.Kind != "iptables" {
				return a.result(proto.CodeFailed, fmt.Sprintf("放行 %s 的是一条复杂规则（%s）：Ferry 不改，请在终端处理", what, srcRule.label), nil)
			}
			if code, msg := checkSharedClose(srcRule); code != proto.CodeOK {
				return a.result(code, msg, nil)
			}
			cmds = closeCmds(st, srcRule)
		} else {
			switch {
			case state == "blocked" || state == "":
				a.info(proto.EvFirewall, "", "%s 本来就没有放行", what)
				return a.portDone(sc)
			case state == "partial":
				if rule != nil && rule.source == "" && rule.family == "v6" {
					// 仅 IPv6 全网放行：允许按全网关闭直接移除该 IPv6 放行规则
				} else {
					return a.result(proto.CodeFailed, fmt.Sprintf("%s 只对部分来源放行（%s）：请指定具体来源关闭，或在终端处理", what, rule.label), nil)
				}
			case rule == nil:
				return a.result(proto.CodeFailed, "找不到放行 "+what+" 的规则", nil)
			}
			if code, msg := checkUnscopedRule(rule); code != proto.CodeOK {
				return a.result(code, msg, nil)
			}
			if v6Rule := matchingV6CloseRule(st, rule, pr); v6Rule != nil {
				if code, msg := checkUnscopedRule(v6Rule); code != proto.CodeOK {
					return a.result(code, msg, nil)
				}
				cmds = append(closeCmds(st, rule), iptablesCloseSingleCmd(v6Rule))
			} else {
				cmds = closeCmds(st, rule)
			}
		}
	}

	a.info(proto.EvFirewall, "", "%s %s（%s）", label, what, fwWhere(st))
	for _, c := range cmds {
		out, err := a.Sys.Shell(c+" 2>&1", 2*time.Minute)
		if err != nil {
			msg := strings.TrimSpace(out)
			a.fail(proto.EvFail, "", "%s：%s", c, clipLine(msg))
			return a.result(proto.CodeFailed, label+"失败："+clipLine(msg), nil)
		}
	}
	// iptables 放行/关闭后自动写入持久化配置（若有持久化服务）
	if st.Kind == "iptables" && action != "persist" {
		if source != "" && strings.Contains(source, ":") && st.ipt != nil {
			st.ipt.hasV6Rules = true
		}
		if pcmd := iptablesPersistCmd(st); pcmd != "" {
			if out, err := a.Sys.Shell(pcmd+" 2>&1", 30*time.Second); err != nil {
				a.warn(proto.EvWarn, "", "运行时规则已生效，但写入持久化配置失败（%s）：重启后可能失效", clipLine(strings.TrimSpace(out)))
			}
		} else {
			a.warn(proto.EvWarn, "", "运行时 iptables 规则已生效，但服务器未安装持久化服务（重启后可能恢复原样）")
		}
	}
	a.Sys.Shell(fmt.Sprintf("logger -t ferry -- %s 2>/dev/null", shellQuote(fmt.Sprintf("%s 用防火墙%s %s", a.req.Actor, label, what))), 10*time.Second)
	rep, st2 := sc.report()
	switch action {
	case "persist":
		a.info(proto.EvFirewall, "", "已将 %s 写入永久配置", what)
	case "open":
		now, _ := st2.decide(port, pr)
		if (source == "" && now != "open") || (source != "" && st2.findSourceRule(port, portEnd, pr, source) == nil && now != "open") {
			a.warn(proto.EvWarn, "", "改完再看，%s 现在是 %s：可能还有别的规则在起作用", what, fwStateText(now))
		} else {
			a.info(proto.EvFirewall, "", "已%s %s", label, what)
		}
	case "close":
		now, _ := st2.decide(port, pr)
		stillOpenV6 := false
		if source == "" && st2.dualStack {
			if s6, _ := st2.decideFamily(port, pr, "v6"); s6 == "open" {
				stillOpenV6 = true
			}
		}
		if (source == "" && (now == "open" || stillOpenV6)) || (source != "" && st2.findSourceRule(port, portEnd, pr, source) != nil) {
			a.warn(proto.EvWarn, "", "改完再看，%s 现在是 %s：可能还有别的规则在起作用", what, fwStateText(now))
		} else {
			a.info(proto.EvFirewall, "", "已%s %s", label, what)
		}
	}
	return a.result(proto.CodeOK, "", rep)
}

// portText 规则的端口：8080/tcp、8000-8100/tcp；没写协议时只写端口。
func portText(r fwRule) string {
	s := strconv.Itoa(r.lo)
	if r.hi != r.lo {
		s += "-" + strconv.Itoa(r.hi)
	}
	if r.proto != "" {
		s += "/" + r.proto
	}
	return s
}

func fwStateText(s string) string {
	if s == "" {
		return "（看不出来）"
	}
	return s
}

// portDone 不需要改：返回现在的情况。
func (a *Agent) portDone(sc *fwScan) int {
	rep, _ := sc.report()
	return a.result(proto.CodeOK, "", rep)
}

func fwWhere(st *fwState) string {
	switch st.Kind {
	case "firewalld":
		return "firewalld 区域 " + st.Zone + "，运行时和永久配置"
	case "iptables":
		if st.ipt != nil && st.ipt.persistKind != "" {
			return "iptables（FERRY-INPUT 链，运行时和永久配置）"
		}
		return "iptables（FERRY-INPUT 链，仅运行时）"
	default:
		return st.Kind
	}
}

// openCmds 放行单个端口的命令（兼容旧调用）。
func openCmds(st *fwState, port int, pr string) []string {
	return openCmdsWithOpts(st, port, port, pr, "", "")
}

// openCmdsWithOpts 放行端口（支持单端口/范围、可选来源 IP/CIDR，支持 firewalld / ufw / iptables）。
func openCmdsWithOpts(st *fwState, port, portEnd int, pr, source, sourceFamily string) []string {
	if portEnd < port {
		portEnd = port
	}
	if st.Kind == "iptables" {
		return iptablesOpenCmds(st, port, portEnd, pr, source, sourceFamily)
	}
	if st.Kind == "firewalld" {
		portSpec := strconv.Itoa(port)
		if portEnd > port {
			portSpec = fmt.Sprintf("%d-%d", port, portEnd)
		}
		if source != "" {
			fam := sourceFamily
			if fam == "" {
				fam = "ipv4"
				if strings.Contains(source, ":") {
					fam = "ipv6"
				}
			}
			rich := fmt.Sprintf(`rule family="%s" source address="%s" port port="%s" protocol="%s" accept`, fam, source, portSpec, pr)
			return []string{
				"firewall-cmd --zone=" + st.Zone + " --add-rich-rule=" + shellQuote(rich),
				"firewall-cmd --permanent --zone=" + st.Zone + " --add-rich-rule=" + shellQuote(rich),
			}
		}
		p := portSpec + "/" + pr
		return []string{
			"firewall-cmd --zone=" + st.Zone + " --add-port=" + p,
			"firewall-cmd --permanent --zone=" + st.Zone + " --add-port=" + p,
		}
	}
	// ufw
	portSpec := strconv.Itoa(port)
	if portEnd > port {
		portSpec = fmt.Sprintf("%d:%d", port, portEnd)
	}
	if source != "" {
		return []string{fmt.Sprintf("ufw allow from %s to any port %s proto %s", shellQuote(source), portSpec, pr)}
	}
	return []string{"ufw allow " + portSpec + "/" + pr}
}

// closeCmds 去掉放行它的规则。只在永久配置（或只在运行时）里有的那一边，firewall-cmd 只报个 NOT_ENABLED，不算失败。
func closeCmds(st *fwState, r *fwRule) []string {
	if st.Kind == "iptables" {
		return iptablesCloseCmds(st, r)
	}
	if st.Kind == "firewalld" {
		var opt string
		switch r.kind {
		case "service":
			opt = "--remove-service=" + r.spec
		case "rich":
			opt = "--remove-rich-rule=" + shellQuote(r.spec)
		default:
			opt = "--remove-port=" + r.spec
		}
		return []string{
			"firewall-cmd --zone=" + st.Zone + " " + opt,
			"firewall-cmd --permanent --zone=" + st.Zone + " " + opt,
		}
	}
	verb := r.verb
	if verb != "limit" {
		verb = "allow"
	}
	if r.source != "" {
		if r.kind == "app" {
			return []string{fmt.Sprintf("ufw --force delete %s from %s to any app %s", verb, shellQuote(r.source), shellQuote(r.spec))}
		}
		portSpec := strconv.Itoa(r.lo)
		if r.hi > r.lo {
			portSpec = fmt.Sprintf("%d:%d", r.lo, r.hi)
		}
		if r.proto != "" {
			return []string{fmt.Sprintf("ufw --force delete %s from %s to any port %s proto %s", verb, shellQuote(r.source), portSpec, r.proto)}
		}
		return []string{fmt.Sprintf("ufw --force delete %s from %s to any port %s", verb, shellQuote(r.source), portSpec)}
	}
	return []string{"ufw --force delete " + verb + " " + shellQuote(r.spec)}
}

// persistCmds 将 firewalld 中只在运行时生效的规则写入永久配置（零中断）。
func persistCmds(st *fwState, r *fwRule) []string {
	if st.Kind != "firewalld" || r == nil {
		return nil
	}
	switch r.kind {
	case "port", "range":
		return []string{"firewall-cmd --permanent --zone=" + st.Zone + " --add-port=" + r.spec}
	case "service":
		return []string{"firewall-cmd --permanent --zone=" + st.Zone + " --add-service=" + r.spec}
	case "rich":
		return []string{"firewall-cmd --permanent --zone=" + st.Zone + " --add-rich-rule=" + shellQuote(r.spec)}
	}
	return nil
}
