package agent

import (
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

const (
	ferryInputChain  = "FERRY-INPUT"
	ferryPortComment = "ferry-port"
	maxRawRulesBytes = 64 * 1024
)

// clipRawRules 截断过长的原始规则文本（例如包含大黑名单集合的规则集），避免撑爆协议报文。
func clipRawRules(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxRawRulesBytes {
		return s
	}
	cut := s[:maxRawRulesBytes]
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i]
	}
	return cut + "\n# ...（规则过长，已截断）"
}

// normalizePortSource 校验并规范化端口放行来源（单个 IP 或 CIDR）。
// 返回规范字符串与协议族（ipv4 | ipv6）；空字符串返回 "", "", nil。
func normalizePortSource(raw string) (string, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", nil
	}
	if strings.ContainsAny(s, " \t\r\n;'\"`$|&<>\\()") {
		return "", "", fmt.Errorf("来源地址无效：%q", raw)
	}
	if strings.Contains(s, "/") {
		ip, ipNet, err := net.ParseCIDR(s)
		if err != nil || ip == nil || ipNet == nil {
			return "", "", fmt.Errorf("来源网段无效：%q（请写如 10.0.0.0/8 或 192.168.1.5）", raw)
		}
		ones, _ := ipNet.Mask.Size()
		if ones == 0 {
			return "", "", fmt.Errorf("来源网段 %q 覆盖全部地址，若需全部放行请留空", raw)
		}
		fam := "ipv6"
		if ip.To4() != nil {
			fam = "ipv4"
		}
		return ipNet.String(), fam, nil
	}
	ip := net.ParseIP(s)
	if ip == nil {
		return "", "", fmt.Errorf("来源地址无效：%q（请写 IP 或 CIDR，如 192.168.1.5 或 10.0.0.0/8）", raw)
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String(), "ipv4", nil
	}
	return ip.String(), "ipv6", nil
}

// sourcesEqual 判断两条规则的来源地址是否等价（如 192.168.1.5 与 192.168.1.5/32）。
func sourcesEqual(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == b {
		return true
	}
	norm := func(s string) string {
		if ip := net.ParseIP(s); ip != nil {
			if v4 := ip.To4(); v4 != nil {
				return v4.String() + "/32"
			}
			return ip.String() + "/128"
		}
		if _, n, err := net.ParseCIDR(s); err == nil && n != nil {
			return n.String()
		}
		return s
	}
	return norm(a) == norm(b)
}

// ---------------------------------------------------------------- iptables 探测与解析

// tokenizeIptablesLine 按 iptables -S 规则语法拆词（保留引号内的注释等完整参数）。
func tokenizeIptablesLine(line string) []string {
	var out []string
	var cur strings.Builder
	inQuote := byte(0)
	escaped := false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if inQuote != 0 {
			if c == '\\' && inQuote == '"' {
				escaped = true
				continue
			}
			if c == inQuote {
				inQuote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case '"', '\'':
			inQuote = c
		case ' ', '\t':
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out
}

// isBuiltinIptTarget 内建或非跳转目标。
func isBuiltinIptTarget(target string) bool {
	switch target {
	case "ACCEPT", "DROP", "REJECT", "RETURN", "LOG", "NFLOG", "ULOG", "MARK", "CONNMARK", "QUEUE", "NFQUEUE", "AUDIT", "TCPMSS", "NOTRACK", "CT":
		return true
	}
	return false
}

// isFail2BanChain 跳过 fail2ban 等只按攻击源 IP 封禁的链。
func isFail2BanChain(name string) bool {
	l := strings.ToLower(name)
	return strings.HasPrefix(l, "f2b-") || strings.HasPrefix(l, "fail2ban-")
}

// iptChainTargets 提取 iptables -S <chain> 里跳转到的自定义链名。
func iptChainTargets(out string) []string {
	var names []string
	seen := map[string]bool{}
	for _, l := range splitLines(out) {
		toks := tokenizeIptablesLine(l)
		if len(toks) < 4 || toks[0] != "-A" {
			continue
		}
		for i := 2; i < len(toks)-1; i++ {
			if toks[i] == "-j" || toks[i] == "--jump" {
				t := toks[i+1]
				if !isBuiltinIptTarget(t) && !isFail2BanChain(t) && reSafe.MatchString(t) && !seen[t] {
					seen[t] = true
					names = append(names, t)
				}
				break
			}
		}
	}
	return names
}

// splitIptablesDump 将单条 `iptables -S` 全表输出按链名拆分为 INPUT 规则与自定义子链映射。
func splitIptablesDump(full string) (inputOut string, chains map[string]string) {
	var inLines []string
	chainLines := map[string][]string{}
	for _, raw := range splitLines(full) {
		l := strings.TrimSpace(raw)
		if l == "" {
			continue
		}
		toks := tokenizeIptablesLine(l)
		if len(toks) < 2 {
			continue
		}
		switch toks[0] {
		case "-P":
			if toks[1] == "INPUT" {
				inLines = append(inLines, l)
			}
		case "-N":
			if toks[1] != "INPUT" && toks[1] != "FORWARD" && toks[1] != "OUTPUT" {
				chainLines[toks[1]] = append(chainLines[toks[1]], l)
			}
		case "-A":
			if toks[1] == "INPUT" {
				inLines = append(inLines, l)
			} else if toks[1] != "FORWARD" && toks[1] != "OUTPUT" {
				chainLines[toks[1]] = append(chainLines[toks[1]], l)
			}
		}
	}
	if len(chainLines) > 0 {
		chains = make(map[string]string, len(chainLines))
		for k, ls := range chainLines {
			chains[k] = strings.Join(ls, "\n") + "\n"
		}
	}
	if len(inLines) > 0 {
		inputOut = strings.Join(inLines, "\n") + "\n"
	}
	return inputOut, chains
}

// reachableIptChains 从 INPUT 规则出发按 BFS 顺序收集所有可达自定义子链（含 2～5 层嵌套子链，跳过 fail2ban）。
func reachableIptChains(inputOut string, all map[string]string) (map[string]string, []string) {
	if len(all) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	var order []string
	queue := iptChainTargets(inputOut)
	seen := map[string]bool{"INPUT": true}
	for len(queue) > 0 && len(order) < 64 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		text, ok := all[name]
		if !ok {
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

func isMulticastCIDR(dest string) bool {
	if dest == "" {
		return false
	}
	if ip, _, err := net.ParseCIDR(dest); err == nil && ip != nil {
		return ip.IsMulticast()
	}
	if ip := net.ParseIP(dest); ip != nil {
		return ip.IsMulticast()
	}
	return false
}

func isInternalIface(iface string) bool {
	return iface == "lo" || (iface != "" && reInnerIface.MatchString(iface))
}

func isUnconditionalReturn(pr iptParsedRule, defaultIfc string) bool {
	return len(pr.dports) == 0 &&
		pr.source == "" &&
		pr.dest == "" &&
		!pr.negated &&
		!pr.complex &&
		!pr.rateLimit &&
		!pr.hasSport &&
		(pr.proto == "" || pr.proto == "all") &&
		(pr.iface == "" || pr.iface == defaultIfc) &&
		(pr.dstType == "" || pr.dstType == "LOCAL")
}

// isLogOnlyChain 判断一条自定义链是否仅包含日志/标记/返回（或空链），绝不产生 ACCEPT/DROP/REJECT 判决。
func isLogOnlyChain(chains map[string]string, name string, depth int) bool {
	if depth >= 5 {
		return false
	}
	text, ok := chains[name]
	if !ok {
		return false
	}
	for _, l := range splitLines(text) {
		toks := tokenizeIptablesLine(l)
		if len(toks) < 4 || toks[0] != "-A" {
			continue
		}
		pr := parseIptRuleTokens(toks, l)
		switch pr.target {
		case "", "LOG", "NFLOG", "ULOG", "MARK", "CONNMARK", "AUDIT", "RETURN":
			continue
		default:
			if isBuiltinIptTarget(pr.target) {
				return false
			}
			if isFail2BanChain(pr.target) {
				continue
			}
			if !isLogOnlyChain(chains, pr.target, depth+1) {
				return false
			}
		}
	}
	return true
}

// simpleChainVerdict 判断自定义子链是否只执行单一无条件判决（如 ufw-skip-to-policy-input -> DROP、ufw-user-limit-accept -> ACCEPT）。
func simpleChainVerdict(chains map[string]string, name string, depth int) string {
	if depth >= 4 {
		return ""
	}
	text, ok := chains[name]
	if !ok {
		return ""
	}
	for _, l := range splitLines(text) {
		toks := tokenizeIptablesLine(l)
		if len(toks) < 4 || toks[0] != "-A" {
			continue
		}
		pr := parseIptRuleTokens(toks, l)
		switch pr.target {
		case "", "LOG", "NFLOG", "ULOG", "MARK", "CONNMARK", "AUDIT":
			continue
		}
		if !isBuiltinIptTarget(pr.target) && isLogOnlyChain(chains, pr.target, 0) {
			continue
		}
		unconditional := len(pr.dports) == 0 && pr.source == "" && pr.dest == "" &&
			pr.iface == "" && !pr.negated && !pr.complex && !pr.rateLimit && !pr.hasSport &&
			(pr.proto == "" || pr.proto == "all") && (pr.dstType == "" || pr.dstType == "LOCAL")
		if !unconditional {
			return ""
		}
		switch pr.target {
		case "ACCEPT", "DROP", "REJECT":
			return pr.target
		case "RETURN":
			return ""
		default:
			if !isBuiltinIptTarget(pr.target) {
				return simpleChainVerdict(chains, pr.target, depth+1)
			}
			return ""
		}
	}
	return ""
}

// iptablesFiltering iptables -S INPUT 里有没有拦截：默认策略是 DROP，或有不限来源的 DROP / REJECT。
// fail2ban 之类只封某些地址的不算。
func iptablesFiltering(out string) bool {
	return iptablesFilteringWithChains(out, nil)
}

func iptablesFilteringWithChains(out string, chains map[string]string) bool {
	seen := map[string]bool{}
	var check func(text string, depth int) bool
	check = func(text string, depth int) bool {
		for _, l := range splitLines(text) {
			toks := tokenizeIptablesLine(l)
			if len(toks) >= 3 && toks[0] == "-P" && toks[1] == "INPUT" && toks[2] == "DROP" {
				return true
			}
			if len(toks) < 4 || toks[0] != "-A" {
				continue
			}
			parsed := parseIptRuleTokens(toks, l)
			if isInternalIface(parsed.iface) || parsed.establishedOnly || parsed.invalidOnly ||
				parsed.dstType == "BROADCAST" || parsed.dstType == "MULTICAST" || isMulticastCIDR(parsed.dest) {
				continue
			}
			if parsed.target == "RETURN" && depth > 0 && isUnconditionalReturn(parsed, "") {
				return false
			}
			if (parsed.target == "DROP" || parsed.target == "REJECT") && parsed.source == "" && !parsed.negated && !parsed.rateLimit {
				return true
			}
			if depth < 5 && parsed.target != "" && !isBuiltinIptTarget(parsed.target) && !isFail2BanChain(parsed.target) {
				if sub, ok := chains[parsed.target]; ok && !seen[parsed.target] {
					seen[parsed.target] = true
					if check(sub, depth+1) {
						return true
					}
					delete(seen, parsed.target)
				}
			}
		}
		return false
	}
	return check(out, 0)
}

type iptParsedRule struct {
	chain           string
	rawSpec         string // -A <chain> 之后完整的规则参数原文，删除时精确使用
	proto           string // tcp | udp | icmp | all | ...
	source          string
	dest            string
	iface           string
	nonLoopback     bool     // ! -i lo：所有外部非回环流量
	dstType         string   // addrtype --dst-type：LOCAL | BROADCAST | MULTICAST | ...
	dports          []string // 单个端口或 lo:hi 范围
	multiport       bool
	target          string
	comment         string
	negated         bool
	complex         bool
	rateLimit       bool // -m limit / recent / hashlimit / connlimit：限速保护规则，不等于永久封禁端口
	hasSport        bool // 含 --sport / --sports 源端口限定
	establishedOnly bool
	invalidOnly     bool
}

func parseIptRuleTokens(toks []string, rawLine string) iptParsedRule {
	var r iptParsedRule
	if len(toks) < 2 {
		return r
	}
	r.chain = toks[1]
	prefix := "-A " + r.chain + " "
	if strings.HasPrefix(rawLine, prefix) {
		r.rawSpec = strings.TrimSpace(strings.TrimPrefix(rawLine, prefix))
	}
	negNext := false
	for i := 2; i < len(toks); i++ {
		t := toks[i]
		if t == "!" {
			negNext = true
			continue
		}
		neg := negNext
		negNext = false
		next := func() (string, bool) {
			if i+1 < len(toks) {
				i++
				return toks[i], true
			}
			return "", false
		}
		switch t {
		case "-p", "--protocol":
			if v, ok := next(); ok {
				if neg {
					r.negated, r.complex = true, true
				} else {
					r.proto = strings.ToLower(v)
				}
			}
		case "-s", "--source", "--src":
			if v, ok := next(); ok {
				if neg {
					r.negated, r.complex = true, true
				} else if v != "0.0.0.0/0" && v != "::/0" {
					r.source = v
				}
			}
		case "-d", "--destination", "--dst":
			if v, ok := next(); ok {
				if neg {
					r.negated, r.complex = true, true
				} else if v != "0.0.0.0/0" && v != "::/0" {
					r.dest = v
					r.complex = true
				}
			}
		case "-i", "--in-interface":
			if v, ok := next(); ok {
				if neg {
					if v == "lo" {
						r.nonLoopback = true
					} else {
						r.negated, r.complex = true, true
					}
				} else {
					r.iface = v
				}
			}
		case "--dport", "--destination-port":
			if v, ok := next(); ok {
				if neg {
					r.negated, r.complex = true, true
				} else {
					r.dports = append(r.dports, v)
				}
			}
		case "--dports", "--destination-ports":
			if v, ok := next(); ok {
				if neg {
					r.negated, r.complex = true, true
				} else {
					r.multiport = true
					for _, part := range strings.Split(v, ",") {
						if part = strings.TrimSpace(part); part != "" {
							r.dports = append(r.dports, part)
						}
					}
				}
			}
		case "--sport", "--source-port", "--sports", "--source-ports":
			_, _ = next()
			r.hasSport = true
			r.complex = true
		case "--match-set", "--src-range", "--dst-range", "--uid-owner", "--gid-owner", "--src-type":
			_, _ = next()
			r.complex = true
		case "--dst-type":
			if v, ok := next(); ok {
				if neg {
					r.negated, r.complex = true, true
				} else {
					r.dstType = strings.ToUpper(v)
					if r.dstType != "LOCAL" && r.dstType != "BROADCAST" && r.dstType != "MULTICAST" {
						r.complex = true
					}
				}
			}
		case "-m", "--match":
			if v, ok := next(); ok {
				switch v {
				case "tcp", "udp", "multiport", "comment", "state", "conntrack", "addrtype":
				case "limit", "recent", "hashlimit", "connlimit":
					r.rateLimit = true
				default:
					r.complex = true
				}
			}
		case "--state", "--ctstate":
			if v, ok := next(); ok {
				states := strings.Split(strings.ToUpper(v), ",")
				hasNew := false
				hasEst := false
				hasInv := false
				for _, s := range states {
					switch strings.TrimSpace(s) {
					case "NEW":
						hasNew = true
					case "ESTABLISHED", "RELATED":
						hasEst = true
					case "INVALID":
						hasInv = true
					}
				}
				if hasEst && !hasNew {
					r.establishedOnly = true
				}
				if hasInv && !hasNew && !hasEst {
					r.invalidOnly = true
				}
			}
		case "--comment":
			if v, ok := next(); ok {
				r.comment = v
			}
		case "-j", "--jump":
			if v, ok := next(); ok {
				r.target = v
			}
		case "--reject-with", "--limit", "--limit-burst", "--log-prefix", "--log-level":
			_, _ = next()
		}
	}
	return r
}

type iptMeta struct {
	catchAllPos   int  // IPv4 INPUT 链中第一条无条件兜底 DROP/REJECT（含子链兜底对应的 INPUT 跳转）的 1-based 位置（0 = 无）
	catchAllPosV6 int  // IPv6 INPUT 链中第一条无条件兜底 DROP/REJECT 的 1-based 位置（0 = 无）
	ferryChainPos int  // INPUT 链中 -j FERRY-INPUT 的 1-based 位置（0 = 未挂载）
	v4Active      bool // iptables（IPv4）在拦截
	v6Active      bool // ip6tables（IPv6）在拦截
	hasV6Rules    bool // ip6tables 存在需持久化的 IPv6 规则（含仅配置 IPv6 来源规则场景）
	persistKind   string
	persistPathV4 string
	persistPathV6 string
}

// iptablesState 完整探测并解析 iptables（含多层自定义链、ip6tables 与持久化方式）。
func (sc *fwScan) iptablesState(v4Out, v6Out string, v4Chains, v6Chains map[string]string, v4Order, v6Order []string) *fwState {
	st := &fwState{
		Firewall: proto.Firewall{
			Kind:   "iptables",
			Active: true,
		},
	}
	ifc := defaultIface(sc.proc)
	meta := &iptMeta{
		v4Active: iptablesFilteringWithChains(v4Out, v4Chains),
		v6Active: iptablesFilteringWithChains(v6Out, v6Chains),
	}
	st.ipt = meta

	// 组装原始规则文本（供桌面端只读查看，按 BFS 发现顺序输出而非随机 map 顺序）
	appendChains := func(raw *strings.Builder, bin string, chains map[string]string, order []string) {
		written := map[string]bool{}
		for _, name := range order {
			if text := strings.TrimSpace(chains[name]); text != "" {
				raw.WriteString("\n\n# " + bin + " -S " + name + "\n")
				raw.WriteString(text)
				written[name] = true
			}
		}
		for name, text := range chains {
			if !written[name] && strings.TrimSpace(text) != "" {
				raw.WriteString("\n\n# " + bin + " -S " + name + "\n")
				raw.WriteString(strings.TrimSpace(text))
			}
		}
	}
	var raw strings.Builder
	if strings.TrimSpace(v4Out) != "" {
		raw.WriteString("# iptables -S INPUT\n")
		raw.WriteString(strings.TrimSpace(v4Out))
		appendChains(&raw, "iptables", v4Chains, v4Order)
	}
	if strings.TrimSpace(v6Out) != "" && meta.v6Active {
		if raw.Len() > 0 {
			raw.WriteString("\n\n")
		}
		raw.WriteString("# ip6tables -S INPUT\n")
		raw.WriteString(strings.TrimSpace(v6Out))
		appendChains(&raw, "ip6tables", v6Chains, v6Order)
	}
	st.RawRules = clipRawRules(raw.String())

	// 解析 IPv4 INPUT（若仅 IPv6 在拦截，则解析 IPv6）；
	// 双栈均拦截时同时保留 IPv4 与 IPv6 的全部端口/来源规则（各自标记 family="v4"/"v6"），避免漏判或关闭端口时漏删 IPv6 规则；
	// 仅 IPv4 拦截时仍合并 IPv6 来源放行规则，确保可见且可删。
	primaryOut := v4Out
	primaryChains := v4Chains
	primaryFamily := "v4"
	if !meta.v4Active && meta.v6Active {
		primaryOut = v6Out
		primaryChains = v6Chains
		primaryFamily = "v6"
	}
	parseIptablesIntoState(st, meta, primaryOut, primaryChains, ifc, primaryFamily)
	if !meta.v4Active && meta.v6Active {
		meta.catchAllPosV6 = meta.catchAllPos
	}
	var v6SourceRules []fwRule
	if meta.v4Active && strings.TrimSpace(v6Out) != "" {
		v6st := &fwState{Firewall: proto.Firewall{Kind: "iptables", Active: true}}
		v6meta := &iptMeta{v6Active: true}
		parseIptablesIntoState(v6st, v6meta, v6Out, v6Chains, ifc, "v6")
		meta.catchAllPosV6 = v6meta.catchAllPos
		if meta.v6Active {
			st.dualStack = true
			st.defltV6 = v6st.deflt
			if len(v6st.rules) > 0 {
				meta.hasV6Rules = true
				st.rules = append(st.rules, v6st.rules...)
				for _, r := range v6st.rules {
					if r.label != "" && !contains(st.Rules, r.label) {
						st.Rules = append(st.Rules, r.label)
					}
				}
			}
		} else {
			for _, r := range v6st.rules {
				if r.source != "" && strings.Contains(r.source, ":") {
					v6SourceRules = append(v6SourceRules, r)
					if r.label != "" && !contains(st.Rules, r.label) {
						st.Rules = append(st.Rules, r.label)
					}
				}
			}
			if len(v6SourceRules) > 0 {
				meta.hasV6Rules = true
				// 插在首条无来源（source == ""）IPv4 规则之前，避免 decideSources 在遇到 IPv4 全网规则时提前 break 遮蔽 IPv6 来源规则
				ins := len(st.rules)
				for i := range st.rules {
					if st.rules[i].source == "" {
						ins = i
						break
					}
				}
				merged := make([]fwRule, 0, len(st.rules)+len(v6SourceRules))
				merged = append(merged, st.rules[:ins]...)
				merged = append(merged, v6SourceRules...)
				merged = append(merged, st.rules[ins:]...)
				st.rules = merged
			}
		}
	}
	if strings.TrimSpace(v6Out) != "" && !meta.v6Active && len(v6SourceRules) > 0 {
		var raw strings.Builder
		raw.WriteString(st.RawRules)
		if raw.Len() > 0 {
			raw.WriteString("\n\n")
		}
		raw.WriteString("# ip6tables -S INPUT\n")
		raw.WriteString(strings.TrimSpace(v6Out))
		appendChains(&raw, "ip6tables", v6Chains, v6Order)
		st.RawRules = clipRawRules(raw.String())
	}

	// 探测持久化后端及检查运行时规则是否已落盘
	sc.detectIptablesPersist(st, meta)

	switch {
	case !meta.v4Active && meta.v6Active:
		st.Manage = false
		st.Uncertain = true
		st.Why = "仅检测到 ip6tables（IPv6）拦截规则，IPv4（iptables）未配置拦截：经 IPv4 访问的端口不会被拦住"
	case st.deflt == "blocked":
		st.Manage = true
		if st.Uncertain {
			st.Why = "检测到无法静态判定的自定义 iptables 跳转链或高级匹配规则，未命中已知规则的端口已标为「看不出来」，请结合本机测试确认"
		}
	case st.deflt == "open":
		st.Manage = false
		st.Why = "iptables 默认策略为放行全部，仅拦截部分指定端口：端口状态已解析展示，如需修改请在终端处理"
	default:
		st.Manage = false
		st.Why = "这台服务器的 iptables 规则较复杂，无法判定默认策略：Ferry 只展示原始规则，不自动修改"
	}
	return st
}

func addUncertainRule(st *fwState, protoStr, family string) {
	st.Uncertain = true
	if protoStr == "all" {
		protoStr = ""
	}
	st.rules = append(st.rules, fwRule{
		lo:        1,
		hi:        65535,
		proto:     protoStr,
		family:    family,
		uncertain: true,
	})
}

func parseIptablesIntoState(st *fwState, meta *iptMeta, inputOut string, chains map[string]string, defaultIfc, family string) {
	policy := ""
	for _, l := range splitLines(inputOut) {
		toks := tokenizeIptablesLine(l)
		if len(toks) >= 3 && toks[0] == "-P" && toks[1] == "INPUT" {
			policy = toks[2]
			break
		}
	}
	switch policy {
	case "DROP":
		st.deflt = "blocked"
	case "ACCEPT":
		st.deflt = "open"
	}

	seen := map[string]bool{"INPUT": true}
	inputPos := 0
	terminated := false

	var walk func(chainName, text string, depth int, inheritProto, inheritSource string)
	walk = func(chainName, text string, depth int, inheritProto, inheritSource string) {
		for _, l := range splitLines(text) {
			toks := tokenizeIptablesLine(l)
			if len(toks) < 4 || toks[0] != "-A" {
				continue
			}
			if chainName == "INPUT" {
				inputPos++
			}
			pr := parseIptRuleTokens(toks, l)
			if pr.target == ferryInputChain && chainName == "INPUT" && meta.ferryChainPos == 0 {
				meta.ferryChainPos = inputPos
			}
			if terminated {
				continue
			}
			if isInternalIface(pr.iface) || pr.establishedOnly || pr.invalidOnly {
				continue
			}
			// 广播 / 组播目标规则（如 224.0.0.251 mDNS、239.255.255.250 SSDP、--dst-type BROADCAST）不影响外部单播连接
			if pr.dstType == "BROADCAST" || pr.dstType == "MULTICAST" || isMulticastCIDR(pr.dest) {
				continue
			}
			if pr.iface != "" && defaultIfc != "" && pr.iface != defaultIfc {
				pr.complex = true
			}
			// 继承外层跳转规则携带的协议与来源条件
			if inheritProto != "" {
				if pr.proto == "" || pr.proto == "all" {
					pr.proto = inheritProto
				} else if pr.proto != inheritProto {
					continue
				}
			}
			if inheritSource != "" {
				if pr.source == "" {
					pr.source = inheritSource
				} else if !sourcesEqual(pr.source, inheritSource) {
					pr.complex = true
				}
			}
			switch pr.proto {
			case "", "all", "tcp", "udp":
			default:
				// icmp / icmpv6 / esp / ah 等非 TCP/UDP 规则不影响端口判断
				continue
			}
			switch pr.target {
			case "", "LOG", "NFLOG", "ULOG", "MARK", "CONNMARK", "AUDIT":
				continue
			case "RETURN":
				if chainName != "INPUT" && isUnconditionalReturn(pr, defaultIfc) {
					return
				}
				continue
			}

			// 跳转到自定义链
			if !isBuiltinIptTarget(pr.target) {
				if isFail2BanChain(pr.target) {
					continue
				}
				sub, ok := chains[pr.target]
				if ok && isLogOnlyChain(chains, pr.target, 0) {
					continue
				}
				// 带端口的跳转（如 ufw-after-input -> ufw-skip-to-policy-input，或 ufw limit -> ufw-user-limit-accept）：
				// 若目标链是单一无条件判决链，则等价折叠为该判决；否则仅对这几个端口标记不确定。
				if len(pr.dports) > 0 {
					if ok {
						if verdict := simpleChainVerdict(chains, pr.target, 0); verdict != "" {
							pr.target = verdict
							goto builtinVerdict
						}
					}
					protoStr := pr.proto
					if protoStr == "all" {
						protoStr = ""
					}
					st.Uncertain = true
					for _, dp := range pr.dports {
						if lo, hi, _, pok := parsePortProto(dp, ":"); pok {
							st.rules = append(st.rules, fwRule{lo: lo, hi: hi, proto: protoStr, family: family, uncertain: true})
						}
					}
					continue
				}
				// 无端口跳转：允许进入最深 5 层子链，并把外层的协议 / 来源条件透传给子链
				if ok && depth < 5 && !seen[pr.target] && !pr.complex && !pr.negated && !pr.rateLimit {
					childProto := pr.proto
					if childProto == "all" {
						childProto = ""
					}
					seen[pr.target] = true
					walk(pr.target, sub, depth+1, childProto, pr.source)
					delete(seen, pr.target)
				} else {
					addUncertainRule(st, pr.proto, family)
				}
				continue
			}

		builtinVerdict:
			allow := pr.target == "ACCEPT"
			if !allow && pr.target != "DROP" && pr.target != "REJECT" {
				continue
			}

			// 限速拦截规则（如 ufw limit 的 -m recent --hitcount 6 -j DROP/REJECT）只拦截超频突发流量，不等于永久封禁端口
			if !allow && pr.rateLimit {
				continue
			}
			// 仅限定源端口的放行（如 DHCP --sport 67 --dport 68）不构成面向普通外部客户端的对外开放
			if allow && pr.hasSport {
				continue
			}

			// 无端口规则：来源白名单、按协议全放行/全拦截、兜底规则或高级匹配放行
			if len(pr.dports) == 0 {
				if pr.complex || pr.negated {
					if allow {
						addUncertainRule(st, pr.proto, family)
					}
					continue
				}
				protoStr := pr.proto
				if protoStr == "all" {
					protoStr = ""
				}
				if pr.source != "" {
					if allow {
						lbl := "所有端口 只允许 " + pr.source
						if protoStr != "" {
							lbl = "所有 " + strings.ToUpper(protoStr) + " 端口 只允许 " + pr.source
						}
						if !contains(st.Rules, lbl) {
							st.Rules = append(st.Rules, lbl)
						}
						st.rules = append(st.rules, fwRule{
							lo:      1,
							hi:      65535,
							proto:   protoStr,
							allow:   true,
							source:  pr.source,
							kind:    "complex",
							family:  family,
							chain:   chainName,
							spec:    pr.rawSpec,
							label:   lbl,
							managed: chainName == ferryInputChain || pr.comment == ferryPortComment,
						})
					}
					continue
				}
				if protoStr == "tcp" || protoStr == "udp" {
					lbl := "拦截所有 " + strings.ToUpper(protoStr)
					if allow {
						lbl = "放行所有 " + strings.ToUpper(protoStr)
					}
					if !contains(st.Rules, lbl) {
						st.Rules = append(st.Rules, lbl)
					}
					st.rules = append(st.rules, fwRule{
						lo:      1,
						hi:      65535,
						proto:   protoStr,
						allow:   allow,
						kind:    "complex",
						family:  family,
						chain:   chainName,
						spec:    pr.rawSpec,
						label:   lbl,
						managed: chainName == ferryInputChain || pr.comment == ferryPortComment,
					})
					continue
				}
				// 无端口、无来源、全协议兜底（包括自定义子链无条件兜底 DROP/REJECT：inputPos 指向对应的 INPUT 跳转行号）
				if !allow {
					st.deflt = "blocked"
					if inputPos > 0 && meta.catchAllPos == 0 {
						meta.catchAllPos = inputPos
					}
					terminated = true
				} else {
					st.deflt = "open"
					terminated = true
				}
				continue
			}

			// 端口规则
			protoStr := pr.proto
			if protoStr == "all" {
				protoStr = ""
			}
			isDirectChain := chainName == "INPUT" || chainName == ferryInputChain
			baseKind := "port"
			switch {
			case pr.complex || !isDirectChain:
				baseKind = "complex"
			case pr.multiport && len(pr.dports) > 1:
				baseKind = "list"
			}

			for _, dp := range pr.dports {
				lo, hi, _, ok := parsePortProto(dp, ":")
				if !ok {
					continue
				}
				k := baseKind
				if k == "port" && lo != hi {
					k = "range"
				}
				portLabel := strconv.Itoa(lo)
				if hi != lo {
					portLabel += "-" + strconv.Itoa(hi)
				}
				if protoStr != "" {
					portLabel += "/" + protoStr
				}
				label := portLabel
				switch {
				case !allow && pr.source != "":
					label = "拦截 " + portLabel + "（来自 " + pr.source + "）"
				case !allow:
					label = "拦截 " + portLabel
				case k == "range" && pr.source != "":
					label = "范围 " + portLabel + " 只允许 " + pr.source
				case k == "range":
					label = "范围 " + portLabel
				case k == "list" && pr.source != "":
					label = "多端口 " + portLabel + " 只允许 " + pr.source
				case k == "list":
					label = "多端口 " + portLabel
				case pr.source != "":
					label = portLabel + " 只允许 " + pr.source
				}
				if chainName != "INPUT" && chainName != ferryInputChain {
					label += "（链 " + chainName + "）"
				}
				rule := fwRule{
					lo:      lo,
					hi:      hi,
					proto:   protoStr,
					allow:   allow,
					source:  pr.source,
					kind:    k,
					family:  family,
					chain:   chainName,
					spec:    pr.rawSpec,
					label:   label,
					managed: chainName == ferryInputChain || pr.comment == ferryPortComment,
				}
				st.rules = append(st.rules, rule)
				if !contains(st.Rules, label) {
					st.Rules = append(st.Rules, label)
				}
			}
		}
	}

	walk("INPUT", inputOut, 0, "", "")
}

// detectIptablesPersist 识别服务器上的 iptables 持久化机制，并尽量对比标出仅在运行时的临时规则。
func (sc *fwScan) detectIptablesPersist(st *fwState, meta *iptMeta) {
	if sc.run == nil {
		return
	}
	// 先查常见的持久化配置路径（直接读本地文件极快，无需额外起子进程）
	root := sc.root
	if root == "" {
		root = "/"
	}
	sysconfigV4 := rootJoin(root, "etc/sysconfig/iptables")
	sysconfigV6 := rootJoin(root, "etc/sysconfig/ip6tables")
	debianV4 := rootJoin(root, "etc/iptables/rules.v4")
	debianV6 := rootJoin(root, "etc/iptables/rules.v6")

	hasSysconfig := fileExists(sysconfigV4)
	hasDebian := fileExists(debianV4)
	if !hasSysconfig && !hasDebian {
		if out, err := sc.run("if systemctl cat iptables.service >/dev/null 2>&1; then echo sysconfig; elif command -v netfilter-persistent >/dev/null 2>&1 || systemctl cat netfilter-persistent.service >/dev/null 2>&1; then echo netfilter; fi", 5*time.Second); err == nil {
			switch strings.TrimSpace(out) {
			case "sysconfig":
				hasSysconfig = true
			case "netfilter":
				hasDebian = true
			}
		}
	}

	switch {
	case hasSysconfig:
		meta.persistKind = "sysconfig"
		meta.persistPathV4 = sysconfigV4
		meta.persistPathV6 = sysconfigV6
		st.PersistHint = "持久化：/etc/sysconfig/iptables（iptables.service）"
	case hasDebian:
		meta.persistKind = "netfilter-persistent"
		meta.persistPathV4 = debianV4
		meta.persistPathV6 = debianV6
		st.PersistHint = "持久化：/etc/iptables/rules.v4（netfilter-persistent）"
	default:
		st.PersistHint = "未检测到 iptables 持久化服务（修改仅在当前运行时生效，重启可能失效）"
		return
	}

	// 对比持久化文件中的 filter 规则，标出仅在运行时的临时规则（双栈同时比对 IPv4 与 IPv6 持久化文件）
	if sc.runtimeOnly || meta.persistPathV4 == "" {
		return
	}
	saved, err := os.ReadFile(meta.persistPathV4)
	if err != nil {
		return
	}
	savedLines := extractSavedFilterRules(string(saved))
	if len(savedLines) == 0 {
		return
	}
	var savedLinesV6 []string
	if meta.persistPathV6 != "" {
		if saved6, err6 := os.ReadFile(meta.persistPathV6); err6 == nil {
			savedLinesV6 = extractSavedFilterRules(string(saved6))
		}
	}
	for i := range st.rules {
		r := &st.rules[i]
		if !r.allow || r.spec == "" {
			continue
		}
		if r.family == "v6" || (r.source != "" && strings.Contains(r.source, ":")) {
			if !savedRuleMatches(savedLinesV6, r) {
				r.temp = true
			}
			continue
		}
		if !savedRuleMatches(savedLines, r) {
			r.temp = true
		}
	}
}

func rootJoin(root, rel string) string {
	if root == "/" || root == "" {
		return "/" + rel
	}
	return strings.TrimRight(root, "/") + "/" + rel
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// extractSavedFilterRules 从 iptables-save 文件中提取 *filter 段的 -A 规则行。
func extractSavedFilterRules(text string) []string {
	var out []string
	inFilter := false
	for _, raw := range splitLines(text) {
		l := strings.TrimSpace(raw)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if strings.HasPrefix(l, "*") {
			inFilter = l == "*filter"
			continue
		}
		if l == "COMMIT" {
			inFilter = false
			continue
		}
		if inFilter && strings.HasPrefix(l, "-A ") {
			out = append(out, l)
		}
	}
	return out
}

func savedRuleMatches(saved []string, r *fwRule) bool {
	wantProto := r.proto
	wantPort := strconv.Itoa(r.lo)
	if r.hi != r.lo {
		wantPort += ":" + strconv.Itoa(r.hi)
	}
	for _, line := range saved {
		toks := tokenizeIptablesLine(line)
		if len(toks) < 4 || toks[0] != "-A" {
			continue
		}
		if r.chain != "" && toks[1] != r.chain {
			continue
		}
		pr := parseIptRuleTokens(toks, line)
		if pr.target != "ACCEPT" {
			continue
		}
		pProto := pr.proto
		if pProto == "all" {
			pProto = ""
		}
		if pProto != wantProto {
			continue
		}
		if !sourcesEqual(pr.source, r.source) {
			continue
		}
		if r.isAllPorts() && len(pr.dports) == 0 && !pr.complex && !pr.negated && !pr.hasSport && !pr.establishedOnly && !pr.invalidOnly && !isInternalIface(pr.iface) {
			return true
		}
		for _, dp := range pr.dports {
			if dp == wantPort {
				return true
			}
			if lo, hi, _, ok := parsePortProto(dp, ":"); ok && lo == r.lo && hi == r.hi {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------- nftables 探测与只读解析

var (
	reNftChainStart = regexp.MustCompile(`^\s*chain\s+([A-Za-z0-9_.-]+)\s*\{`)
	reNftPortRule   = regexp.MustCompile(`\b(tcp|udp)\s+dport\s+(\{[^}]+\}|[0-9]+(?:-[0-9]+)?\b)`)
	reNftSrcV4      = regexp.MustCompile(`\bip\s+saddr\s+([0-9a-fA-F.:/]+)\b`)
	reNftSrcV6      = regexp.MustCompile(`\bip6\s+saddr\s+([0-9a-fA-F.:/]+)\b`)
	reNftCtState    = regexp.MustCompile(`\bct\s+state\s+(?:\{([^}]+)\}|([a-zA-Z,]+))`)
)

// isNftConnTrackOnly 判断规则行是否仅用于已建立/关联/无效连接的连接跟踪处理（不含 new 且不含 dport 端口匹配）。
func isNftConnTrackOnly(line string) bool {
	if !strings.Contains(line, "ct state") {
		return false
	}
	hasDport := strings.Contains(line, "dport")
	if strings.Contains(line, "ct state vmap") && !hasDport {
		return true
	}
	m := reNftCtState.FindStringSubmatch(line)
	if m == nil {
		return false
	}
	raw := m[1]
	if raw == "" {
		raw = m[2]
	}
	hasNew, hasEst, hasInv := false, false, false
	for _, part := range strings.Split(raw, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "new":
			hasNew = true
		case "established", "related":
			hasEst = true
		case "invalid":
			hasInv = true
		}
	}
	return !hasNew && !hasDport && (hasEst || hasInv)
}

// nftFiltering nft list ruleset 里有没有入站拦截：hook input 的链默认 policy drop，或含无来源限制的 drop / reject。
func nftFiltering(out string) bool {
	inChain := false
	isInput := false
	hasFilter := false
	for _, raw := range splitLines(out) {
		l := strings.TrimSpace(raw)
		if reNftChainStart.MatchString(raw) {
			inChain = true
			isInput = false
			hasFilter = false
			continue
		}
		if inChain && l == "}" {
			if isInput && hasFilter {
				return true
			}
			inChain = false
			isInput = false
			hasFilter = false
			continue
		}
		if !inChain {
			// 单行链定义兜底
			if strings.Contains(l, "hook input") && strings.Contains(l, "policy drop") {
				return true
			}
			continue
		}
		if strings.Contains(l, "hook input") {
			isInput = true
			if strings.Contains(l, "policy drop") {
				return true
			}
		}
		if isInput && isUnconditionalNftDeny(l) {
			hasFilter = true
		}
	}
	return isInput && hasFilter
}

func isUnconditionalNftDeny(line string) bool {
	if strings.Contains(line, "saddr") || strings.Contains(line, "iifname \"lo\"") || strings.Contains(line, "iif \"lo\"") || isNftConnTrackOnly(line) {
		return false
	}
	f := strings.Fields(line)
	for _, tok := range f {
		if tok == "drop" || tok == "reject" {
			return true
		}
	}
	return false
}

// nftState 对 nftables 进行只读解析并保留原始规则（不自动修改，避免破坏自定义表/集合结构）。
func nftState(out string) *fwState {
	st := &fwState{
		Firewall: proto.Firewall{
			Kind:     "nftables",
			Active:   true,
			Manage:   false,
			RawRules: clipRawRules(out),
			Why:      "这台服务器使用 nftables 规则拦截端口：Ferry 已解析基础规则并支持查看原始配置，修改请在终端编辑 /etc/nftables.conf",
		},
	}
	inChain := false
	isInput := false
	terminated := false
	for _, raw := range splitLines(out) {
		l := strings.TrimSpace(raw)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if reNftChainStart.MatchString(raw) {
			inChain = true
			isInput = false
			terminated = false
			continue
		}
		if inChain && l == "}" {
			inChain = false
			isInput = false
			terminated = false
			continue
		}
		if !inChain {
			if strings.Contains(l, "hook input") && strings.Contains(l, "policy drop") {
				st.deflt = "blocked"
			}
			continue
		}
		if strings.Contains(l, "hook input") {
			isInput = true
			if strings.Contains(l, "policy drop") {
				st.deflt = "blocked"
			} else if strings.Contains(l, "policy accept") && st.deflt == "" {
				st.deflt = "open"
			}
			continue
		}
		if !isInput || terminated {
			continue
		}
		if strings.Contains(l, "iif \"lo\"") || strings.Contains(l, "iifname \"lo\"") || isNftConnTrackOnly(l) {
			continue
		}
		if strings.Contains(l, "jump ") || strings.Contains(l, "goto ") || strings.Contains(l, "@") {
			addUncertainRule(st, "", "")
		}
		allow := containsWord(l, "accept")
		deny := containsWord(l, "drop") || containsWord(l, "reject")
		if !allow && !deny {
			continue
		}
		src := ""
		if m := reNftSrcV4.FindStringSubmatch(l); m != nil {
			src = m[1]
		} else if m := reNftSrcV6.FindStringSubmatch(l); m != nil {
			src = m[1]
		}
		if pm := reNftPortRule.FindStringSubmatch(l); pm != nil {
			pr := pm[1]
			portSpec := strings.TrimSpace(pm[2])
			var items []string
			if strings.HasPrefix(portSpec, "{") && strings.HasSuffix(portSpec, "}") {
				for _, part := range strings.Split(portSpec[1:len(portSpec)-1], ",") {
					if part = strings.TrimSpace(part); part != "" {
						items = append(items, part)
					}
				}
			} else {
				items = []string{portSpec}
			}
			for _, it := range items {
				lo, hi, _, ok := parsePortProto(it, "-")
				if !ok {
					continue
				}
				lbl := fmt.Sprintf("%d/%s", lo, pr)
				if hi != lo {
					lbl = fmt.Sprintf("范围 %d-%d/%s", lo, hi, pr)
				}
				if src != "" {
					lbl += " 只允许 " + src
				}
				if !allow {
					lbl = "拦截 " + lbl
				}
				st.rules = append(st.rules, fwRule{
					lo: lo, hi: hi, proto: pr, allow: allow, source: src, kind: "complex", label: lbl,
				})
				if !contains(st.Rules, lbl) {
					st.Rules = append(st.Rules, lbl)
				}
			}
			continue
		}
		// 无端口限制的兜底丢弃 / 放行（注意 reject with icmpx/icmp 是通用拒绝，不是 icmp 协议匹配规则）
		isIcmpMatch := strings.HasPrefix(l, "icmp ") || strings.HasPrefix(l, "icmpv6 ") ||
			strings.Contains(l, "ip protocol icmp") || strings.Contains(l, "meta l4proto icmp") || strings.Contains(l, "meta l4proto ipv6-icmp")
		if src == "" && !isIcmpMatch && !strings.Contains(l, "dport") && !strings.Contains(l, "sport") {
			if deny {
				st.deflt = "blocked"
				terminated = true
			} else if allow {
				st.deflt = "open"
				terminated = true
			}
		}
	}
	return st
}

func containsWord(s, w string) bool {
	for _, f := range strings.Fields(s) {
		if strings.Trim(f, ";,") == w {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- iptables 安全写操作（FERRY-INPUT + 持久化）

// iptablesOpenCmds 构造通过 FERRY-INPUT 链放行端口（支持范围、可选来源 IP/CIDR）的命令。
func iptablesOpenCmds(st *fwState, port, portEnd int, pr, source, sourceFamily string) []string {
	portArg := strconv.Itoa(port)
	if portEnd > port {
		portArg = fmt.Sprintf("%d:%d", port, portEnd)
	}
	buildFor := func(bin string) []string {
		var cmds []string
		// 1. 确保 FERRY-INPUT 链存在
		cmds = append(cmds, fmt.Sprintf("%s -N %s 2>/dev/null || true", bin, ferryInputChain))
		// 2. 确保 INPUT 已挂载 FERRY-INPUT（插在第一条无条件兜底 DROP/REJECT 或兜底拦截子链之前）
		mountCmd := fmt.Sprintf("if ! %s -C INPUT -j %s 2>/dev/null; then ", bin, ferryInputChain)
		catchAll := 0
		if st.ipt != nil {
			if bin == "iptables" {
				catchAll = st.ipt.catchAllPos
			} else if bin == "ip6tables" {
				catchAll = st.ipt.catchAllPosV6
			}
		}
		if catchAll > 0 {
			mountCmd += fmt.Sprintf("%s -I INPUT %d -j %s; ", bin, catchAll, ferryInputChain)
		} else {
			// 自动寻找 INPUT 中首条真正的无条件全协议 DROP/REJECT 之前插入，排除 --ctstate/-p/-i/-d/--sport/限速等条件规则；找不到则追加
			mountCmd += fmt.Sprintf(
				`pos=$(%s -S INPUT | awk 'BEGIN{n=0} /^-A INPUT /{n++; if ($0 !~ / -s / && $0 !~ / -d / && $0 !~ / -i / && $0 !~ / -p / && $0 !~ / --dport/ && $0 !~ / --sport/ && $0 !~ / --ctstate / && $0 !~ / --state / && $0 !~ / -m limit / && $0 !~ / -m recent / && $0 !~ / -m hashlimit / && $0 !~ / -m connlimit / && $0 !~ / ! / && ($0 ~ / -j DROP$/ || $0 ~ / -j REJECT/)) {print n; exit}}'); `+
					`if [ -n "$pos" ]; then %s -I INPUT "$pos" -j %s; else %s -A INPUT -j %s; fi; `,
				bin, bin, ferryInputChain, bin, ferryInputChain)
		}
		mountCmd += "fi"
		cmds = append(cmds, mountCmd)
		// 3. 幂等添加放行规则（-C 查不存在才 -A）
		var ruleArgs strings.Builder
		if source != "" {
			ruleArgs.WriteString("-s " + shellQuote(source) + " ")
		}
		ruleArgs.WriteString(fmt.Sprintf("-p %s --dport %s -m comment --comment %s -j ACCEPT", pr, portArg, ferryPortComment))
		spec := ruleArgs.String()
		cmds = append(cmds, fmt.Sprintf("%s -C %s %s 2>/dev/null || %s -A %s %s", bin, ferryInputChain, spec, bin, ferryInputChain, spec))
		return cmds
	}

	var all []string
	if sourceFamily != "ipv6" {
		all = append(all, buildFor("iptables")...)
	}
	if sourceFamily == "ipv6" || (source == "" && st.ipt != nil && st.ipt.v6Active) {
		all = append(all, buildFor("ip6tables")...)
	}
	return all
}

// matchingV6CloseRule 在双栈 iptables 下查找与 IPv4 无来源规则对应的实际 IPv6 放行规则（使用 IPv6 自己的 chain 与 rawSpec）。
func matchingV6CloseRule(st *fwState, r *fwRule, pr string) *fwRule {
	if st == nil || st.Kind != "iptables" || !st.dualStack || r == nil || r.family == "v6" || r.source != "" {
		return nil
	}
	if pr == "" {
		pr = r.proto
	}
	if pr == "" {
		pr = "tcp"
	}
	s6, r6 := st.decideFamily(r.lo, pr, "v6")
	if s6 == "open" && r6 != nil && r6.source == "" && r6.family == "v6" {
		return r6
	}
	return nil
}

// iptablesCloseSingleCmd 按单条规则实际解析出的协议族、链名与原始参数精确生成删除命令（绝不静默吞错）。
func iptablesCloseSingleCmd(r *fwRule) string {
	chain := r.chain
	if chain == "" {
		chain = "INPUT"
	}
	bin := "iptables"
	if r.family == "v6" || (r.source != "" && strings.Contains(r.source, ":")) {
		bin = "ip6tables"
	}
	// 将规则原文拆词再逐个 shellQuote，杜绝任何 shell 注入
	toks := tokenizeIptablesLine(r.spec)
	var quoted []string
	for _, tok := range toks {
		quoted = append(quoted, shellQuote(tok))
	}
	delSpec := strings.Join(quoted, " ")
	return fmt.Sprintf("%s -D %s %s", bin, chain, delSpec)
}

// iptablesCloseCmds 删除单条明确放行规则（精确使用解析出的协议族、chain 与 rawSpec；双栈 IPv6 规则由调用方按实际解析结果配对删除）。
func iptablesCloseCmds(st *fwState, r *fwRule) []string {
	return []string{iptablesCloseSingleCmd(r)}
}

// iptablesPersistCmd 持久化保存当前 iptables 规则到系统配置文件（无持久化服务返回空）。
func iptablesPersistCmd(st *fwState) string {
	if st == nil || st.ipt == nil {
		return ""
	}
	switch st.ipt.persistKind {
	case "sysconfig":
		cmd := `tmp=$(mktemp /etc/sysconfig/.iptables.ferry.XXXXXX) && iptables-save > "$tmp" && chmod 600 "$tmp" && mv -f "$tmp" /etc/sysconfig/iptables`
		if st.ipt.v6Active || st.ipt.hasV6Rules || fileExists(st.ipt.persistPathV6) {
			cmd += ` && if command -v ip6tables-save >/dev/null 2>&1; then tmp6=$(mktemp /etc/sysconfig/.ip6tables.ferry.XXXXXX) && ip6tables-save > "$tmp6" && chmod 600 "$tmp6" && mv -f "$tmp6" /etc/sysconfig/ip6tables; fi`
		}
		return cmd
	case "netfilter-persistent":
		return `if command -v netfilter-persistent >/dev/null 2>&1; then netfilter-persistent save; else mkdir -p /etc/iptables && tmp=$(mktemp /etc/iptables/.rules.v4.XXXXXX) && iptables-save > "$tmp" && chmod 600 "$tmp" && mv -f "$tmp" /etc/iptables/rules.v4 && if command -v ip6tables-save >/dev/null 2>&1; then tmp6=$(mktemp /etc/iptables/.rules.v6.XXXXXX) && ip6tables-save > "$tmp6" && chmod 600 "$tmp6" && mv -f "$tmp6" /etc/iptables/rules.v6; fi; fi`
	}
	return ""
}
