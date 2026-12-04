package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func TestIptablesFullParsingAndPersistence(t *testing.T) {
	root := t.TempDir()
	sysconfigDir := filepath.Join(root, "etc", "sysconfig")
	os.MkdirAll(sysconfigDir, 0o755)
	// 已持久化文件里没有 27310/tcp，因此 27310 应标为临时规则（Temp=true）
	os.WriteFile(filepath.Join(sysconfigDir, "iptables"), []byte(`*filter
:INPUT ACCEPT [0:0]
:FERRY-INPUT - [0:0]
-A INPUT -m state --state RELATED,ESTABLISHED -j ACCEPT
-A INPUT -p tcp -m state --state NEW -m tcp --dport 22 -j ACCEPT
-A INPUT -p tcp -m multiport --dports 80,443 -j ACCEPT
-A INPUT -s 10.0.0.0/8 -p tcp --dport 3306 -j ACCEPT
-A INPUT -j FERRY-INPUT
-A INPUT -j REJECT --reject-with icmp-host-prohibited
COMMIT
`), 0o600)

	inputRules := `-P INPUT ACCEPT
-A INPUT -m state --state RELATED,ESTABLISHED -j ACCEPT
-A INPUT -p icmp -j ACCEPT
-A INPUT -i lo -j ACCEPT
-A INPUT -p tcp -m multiport --dports 22 -j f2b-sshd
-A INPUT -p tcp -m state --state NEW -m tcp --dport 22 -j ACCEPT
-A INPUT -p tcp -m multiport --dports 80,443 -j ACCEPT
-A INPUT -s 10.0.0.0/8 -p tcp --dport 3306 -j ACCEPT
-A INPUT -s 192.168.1.5/32 -p tcp --dport 3306 -j ACCEPT
-A INPUT -p tcp --dport 6379 -j DROP
-A INPUT -j FERRY-INPUT
-A INPUT -j REJECT --reject-with icmp-host-prohibited
`
	ferryChain := `-N FERRY-INPUT
-A FERRY-INPUT -p tcp --dport 27310 -m comment --comment ferry-port -j ACCEPT
-A FERRY-INPUT -p udp --dport 8000:8100 -m comment --comment ferry-port -j ACCEPT
`

	sc := &fwScan{
		proc: t.TempDir(),
		root: root,
		run: fakeRun(map[string]string{
			"firewall-cmd":              "none",
			"command -v ufw":            "none",
			"iptables -S INPUT":         inputRules,
			"iptables -S 'FERRY-INPUT'": ferryChain,
			"ip6tables -S INPUT":        "-P INPUT ACCEPT\n",
			"nft list ruleset":          "",
		}),
	}
	st := sc.firewall()
	if st.Kind != "iptables" || !st.Active || !st.Manage || st.deflt != "blocked" {
		t.Fatalf("iptables 解析异常：%+v", st.Firewall)
	}
	if !strings.Contains(st.RawRules, "FERRY-INPUT") || !strings.Contains(st.PersistHint, "/etc/sysconfig/iptables") {
		t.Fatalf("RawRules 或 PersistHint 缺失：%+v", st.Firewall)
	}
	if st.ipt == nil || st.ipt.catchAllPos != 11 {
		t.Fatalf("catchAllPos 应指向尾部的 REJECT 规则（第 11 条），实际：%+v", st.ipt)
	}

	cases := []struct {
		port  int
		pr    string
		state string
		kind  string
		temp  bool
	}{
		{22, "tcp", "open", "port", false},
		{80, "tcp", "open", "list", false},
		{443, "tcp", "open", "list", false},
		{3306, "tcp", "partial", "port", false},
		{6379, "tcp", "blocked", "port", false},
		{27310, "tcp", "open", "port", true}, // FERRY-INPUT 放行且尚未写入 /etc/sysconfig/iptables
		{8050, "udp", "open", "range", true}, // 范围放行
		{9999, "tcp", "blocked", "", false},  // 命中尾部 REJECT 兜底
	}
	for _, c := range cases {
		got, r := st.decide(c.port, c.pr)
		kind := ""
		temp := false
		if r != nil {
			kind = r.kind
			temp = r.temp
		}
		if got != c.state || kind != c.kind || temp != c.temp {
			t.Errorf("%d/%s：得到 (%s, %s, temp=%v)，期望 (%s, %s, temp=%v)", c.port, c.pr, got, kind, temp, c.state, c.kind, c.temp)
		}
	}
	srcs := st.decideSources(3306, "tcp")
	if len(srcs) != 2 || srcs[0] != "10.0.0.0/8" || srcs[1] != "192.168.1.5/32" {
		t.Fatalf("3306 多来源解析异常：%v", srcs)
	}
}

func TestIptablesBlocklistCustomChainAndIPv6(t *testing.T) {
	// 1. 默认放行 + 仅单端口拦截（黑名单模式）：应标为只读并精准区分 open/blocked
	sc := &fwScan{
		proc: t.TempDir(),
		root: t.TempDir(),
		run: fakeRun(map[string]string{
			"firewall-cmd":      "none",
			"command -v ufw":    "none",
			"iptables -S INPUT": "-P INPUT ACCEPT\n-A INPUT -p tcp --dport 3306 -j DROP\n",
		}),
	}
	st := sc.firewall()
	if st.Kind != "iptables" || !st.Active || st.Manage || st.deflt != "open" {
		t.Fatalf("黑名单模式识别异常：%+v", st.Firewall)
	}
	if s, _ := st.decide(3306, "tcp"); s != "blocked" {
		t.Errorf("3306 应为 blocked，实际 %s", s)
	}
	if s, _ := st.decide(8080, "tcp"); s != "open" {
		t.Errorf("8080 应为 open，实际 %s", s)
	}

	// 2. 自定义子链里含无条件 DROP：不应误报“没有防火墙”
	sc2 := &fwScan{
		proc: t.TempDir(),
		root: t.TempDir(),
		run: fakeRun(map[string]string{
			"firewall-cmd":        "none",
			"command -v ufw":      "none",
			"iptables -S INPUT":   "-P INPUT ACCEPT\n-A INPUT -j MY_FW\n",
			"iptables -S 'MY_FW'": "-N MY_FW\n-A MY_FW -p tcp --dport 22 -j ACCEPT\n-A MY_FW -j DROP\n",
		}),
	}
	st2 := sc2.firewall()
	if st2.Kind != "iptables" || !st2.Active || st2.deflt != "blocked" {
		t.Fatalf("自定义链过滤识别异常：%+v", st2.Firewall)
	}
	if s, _ := st2.decide(22, "tcp"); s != "open" {
		t.Errorf("子链放行的 22 应为 open，实际 %s", s)
	}
	if s, _ := st2.decide(8080, "tcp"); s != "blocked" {
		t.Errorf("子链拦截的 8080 应为 blocked，实际 %s", s)
	}

	// 3. IPv4 无拦截但 IPv6 有 DROP：应能检出 iptables 过滤
	sc3 := &fwScan{
		proc: t.TempDir(),
		root: t.TempDir(),
		run: fakeRun(map[string]string{
			"firewall-cmd":       "none",
			"command -v ufw":     "none",
			"iptables -S INPUT":  "-P INPUT ACCEPT\n",
			"ip6tables -S INPUT": "-P INPUT DROP\n-A INPUT -p tcp --dport 22 -j ACCEPT\n",
		}),
	}
	st3 := sc3.firewall()
	if st3.Kind != "iptables" || !st3.Active || st3.deflt != "blocked" {
		t.Fatalf("IPv6 独立过滤识别异常：%+v", st3.Firewall)
	}
}

func TestNftablesFilteringAndParsing(t *testing.T) {
	// policy accept + 链尾 reject（旧逻辑漏检）+ 端口集合 + 来源限制
	ruleset := `table inet filter {
	chain input {
		type filter hook input priority 0; policy accept;
		iif "lo" accept
		ct state established,related accept
		tcp dport { 22, 80, 443, 8000-8100 } accept
		ip saddr 10.0.0.0/8 tcp dport 3306 accept
		udp dport 51820 accept
		reject with icmpx type admin-prohibited
	}
}`
	if !nftFiltering(ruleset) {
		t.Fatal("policy accept + 链尾 reject 应被识别为 nftables 拦截")
	}
	st := nftState(ruleset)
	if st.Kind != "nftables" || !st.Active || st.Manage || st.deflt != "blocked" {
		t.Fatalf("nftState 异常：%+v", st.Firewall)
	}
	if s, _ := st.decide(22, "tcp"); s != "open" {
		t.Errorf("22/tcp：%s", s)
	}
	if s, _ := st.decide(8050, "tcp"); s != "open" {
		t.Errorf("8050/tcp：%s", s)
	}
	if s, _ := st.decide(3306, "tcp"); s != "partial" {
		t.Errorf("3306/tcp：%s", s)
	}
	if s, _ := st.decide(51820, "udp"); s != "open" {
		t.Errorf("51820/udp：%s", s)
	}
	if s, _ := st.decide(6379, "tcp"); s != "blocked" {
		t.Errorf("6379/tcp：%s", s)
	}
}

func TestNormalizePortSourceValidation(t *testing.T) {
	good := []struct {
		in, norm, fam string
	}{
		{"", "", ""},
		{"192.168.1.5", "192.168.1.5", "ipv4"},
		{"10.0.0.0/8", "10.0.0.0/8", "ipv4"},
		{"2001:db8::1", "2001:db8::1", "ipv6"},
		{"2001:db8::/32", "2001:db8::/32", "ipv6"},
	}
	for _, c := range good {
		n, f, err := normalizePortSource(c.in)
		if err != nil || n != c.norm || f != c.fam {
			t.Errorf("normalizePortSource(%q) = (%q, %q, %v)", c.in, n, f, err)
		}
	}
	for _, bad := range []string{"0.0.0.0/0", "::/0", "not-an-ip", "10.0.0.1; rm -rf /", "10.0.0.1/99"} {
		if _, _, err := normalizePortSource(bad); err == nil {
			t.Errorf("非法来源 %q 应报错", bad)
		}
	}
}

func TestPortSetIptablesOpenCloseAndPersist(t *testing.T) {
	f := newFake(t)
	ferryDir := t.TempDir()
	ferryChainLines := []string{"-N FERRY-INPUT"}
	var ranCmds []string
	savedCount := 0

	sys := &fwMockSys{
		fakeSys: f,
		handler: func(cmd string) (string, error) {
			ranCmds = append(ranCmds, cmd)
			switch {
			case strings.Contains(cmd, "firewall-cmd"):
				return "none\n", nil
			case strings.Contains(cmd, "command -v ufw"):
				return "none\n", nil
			case strings.Contains(cmd, "iptables -S INPUT"):
				return "-P INPUT DROP\n-A INPUT -p tcp --dport 22 -j ACCEPT\n-A INPUT -j FERRY-INPUT\n", nil
			case strings.Contains(cmd, "iptables -S 'FERRY-INPUT'"):
				return strings.Join(ferryChainLines, "\n") + "\n", nil
			case strings.Contains(cmd, "ip6tables -S INPUT"):
				return "", errors.New("exit 1")
			case strings.Contains(cmd, "systemctl cat iptables.service"):
				return "sysconfig\n", nil
			case strings.Contains(cmd, "iptables-save >"):
				savedCount++
				return "", nil
			case strings.Contains(cmd, "iptables -C FERRY-INPUT") && strings.Contains(cmd, "-A FERRY-INPUT"):
				// 模拟放行写入 FERRY-INPUT
				if idx := strings.Index(cmd, "|| iptables "); idx >= 0 {
					rule := strings.TrimSpace(cmd[idx+len("|| iptables "):])
					rule = strings.TrimSuffix(rule, " 2>&1")
					rule = strings.ReplaceAll(rule, "'", "")
					ferryChainLines = append(ferryChainLines, rule)
				}
				return "", nil
			case strings.Contains(cmd, "iptables -D FERRY-INPUT"):
				// 移除匹配端口的规则
				var next []string
				for _, l := range ferryChainLines {
					if strings.Contains(l, "--dport 27310") && (!strings.Contains(cmd, "10.0.0.0/8") || strings.Contains(l, "10.0.0.0/8")) {
						continue
					}
					next = append(next, l)
				}
				ferryChainLines = next
				return "", nil
			case strings.Contains(cmd, "iptables -N FERRY-INPUT"), strings.Contains(cmd, "iptables -C INPUT -j FERRY-INPUT"):
				return "", nil
			case strings.Contains(cmd, "ss -lntp"), strings.Contains(cmd, "ss -lnup"), strings.Contains(cmd, "docker ps"), strings.Contains(cmd, "systemctl is-active docker"):
				return "", nil
			case strings.Contains(cmd, "pkg=\"\""):
				return "pkg=dnf\nipt_svc=active\npkg_iptables=1\n", nil
			}
			return "", nil
		},
	}

	run := func(cmd string, req *proto.Request) (int, proto.Result) {
		var buf bytes.Buffer
		req.Proto = proto.Version
		req.Root = f.root
		req.FerryDir = ferryDir
		req.Actor = "admin"
		req.KeepPorts = []int{22}
		a := &Agent{Sys: sys, Out: &buf}
		code := a.Run(cmd, req)
		return code, decodeAgentResult(t, &buf)
	}

	// 1. 尝试关闭 SSH 22 端口：绝不允许
	if code, res := run("portset", &proto.Request{Action: "close", Port: 22, PortProto: "tcp"}); code != proto.CodeBadInput || !strings.Contains(res.Msg, "SSH") {
		t.Fatalf("关闭 SSH 端口应被拦截：code=%d msg=%q", code, res.Msg)
	}

	// 2. 按来源放行 27310/tcp（10.0.0.0/8）
	if code, res := run("portset", &proto.Request{Action: "open", Port: 27310, PortProto: "tcp", PortSource: "10.0.0.0/8"}); code != proto.CodeOK {
		t.Fatalf("按来源放行失败：code=%d msg=%q", code, res.Msg)
	}
	if savedCount == 0 {
		t.Fatalf("放行后应自动执行 iptables 持久化保存")
	}

	// 3. 检查返回报告中 27310/tcp 状态为 partial 且含 Sources
	_, res := run("ports", &proto.Request{})
	var rep proto.PortReport
	if err := json.Unmarshal(res.Data, &rep); err != nil {
		t.Fatal(err)
	}
	found27310 := false
	for _, p := range rep.Ports {
		if p.Port == 27310 && p.Proto == "tcp" {
			found27310 = true
			if p.Firewall != "partial" || len(p.Sources) != 1 || p.Sources[0] != "10.0.0.0/8" {
				t.Fatalf("27310 状态异常：%+v", p)
			}
		}
	}
	if !found27310 {
		t.Fatalf("端口列表未包含 27310/tcp：%+v", rep.Ports)
	}

	// 4. 移除指定来源 10.0.0.0/8
	if code, res := run("portset", &proto.Request{Action: "close", Port: 27310, PortProto: "tcp", PortSource: "10.0.0.0/8"}); code != proto.CodeOK {
		t.Fatalf("移除指定来源失败：code=%d msg=%q", code, res.Msg)
	}

	// 5. 全网放行 27310/tcp
	if code, res := run("portset", &proto.Request{Action: "open", Port: 27310, PortProto: "tcp"}); code != proto.CodeOK {
		t.Fatalf("全网放行 27310 失败：code=%d msg=%q", code, res.Msg)
	}
	// 6. 持久化命令单独执行
	before := savedCount
	if code, res := run("portset", &proto.Request{Action: "persist", Port: 27310, PortProto: "tcp"}); code != proto.CodeOK {
		t.Fatalf("persist 失败：code=%d msg=%q", code, res.Msg)
	}
	if savedCount <= before {
		t.Fatalf("persist 未调用 iptables-save")
	}
	_ = ranCmds
}

func TestPersistCmdsFirewalld(t *testing.T) {
	st := &fwState{Firewall: proto.Firewall{Kind: "firewalld", Zone: "public"}}
	if got := persistCmds(st, &fwRule{kind: "port", spec: "8080/tcp"}); len(got) != 1 || got[0] != "firewall-cmd --permanent --zone=public --add-port=8080/tcp" {
		t.Fatalf("port persistCmds：%v", got)
	}
	if got := persistCmds(st, &fwRule{kind: "service", spec: "http"}); len(got) != 1 || got[0] != "firewall-cmd --permanent --zone=public --add-service=http" {
		t.Fatalf("service persistCmds：%v", got)
	}
	if got := persistCmds(st, &fwRule{kind: "rich", spec: `rule family="ipv4" source address="10.0.0.0/8" port port="3306" protocol="tcp" accept`}); len(got) != 1 || !strings.Contains(got[0], "--add-rich-rule=") {
		t.Fatalf("rich persistCmds：%v", got)
	}
}

// 真实 UFW 底层 iptables 全链布局（INPUT -> ufw-before-input -> ufw-not-local / ufw-user-input + ufw-after-input -> ufw-skip-to-policy-input + FERRY-INPUT）：
// 应一次性完整解析多层子链，不因 ufw-not-local 提前终止，也不因 ufw-after-input / ufw-user-limit 误触发 Uncertain 或把 22/80 错判成 blocked。
func TestIptablesUFWNestedChainsFullDump(t *testing.T) {
	v4Full := `-P INPUT DROP
-P FORWARD DROP
-P OUTPUT ACCEPT
-N DOCKER
-N FERRY-INPUT
-N ufw-after-input
-N ufw-after-logging-input
-N ufw-before-input
-N ufw-before-logging-input
-N ufw-logging-deny
-N ufw-not-local
-N ufw-reject-input
-N ufw-skip-to-policy-input
-N ufw-track-input
-N ufw-user-input
-N ufw-user-limit
-N ufw-user-limit-accept
-A INPUT -j ufw-before-logging-input
-A INPUT -j ufw-before-input
-A INPUT -j ufw-after-input
-A INPUT -j ufw-after-logging-input
-A INPUT -j ufw-reject-input
-A INPUT -j ufw-track-input
-A INPUT -j FERRY-INPUT
-A FERRY-INPUT -p tcp -m tcp --dport 27310 -m comment --comment ferry-port -j ACCEPT
-A ufw-before-input -i lo -j ACCEPT
-A ufw-before-input -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A ufw-before-input -m conntrack --ctstate INVALID -j ufw-logging-deny
-A ufw-before-input -m conntrack --ctstate INVALID -j DROP
-A ufw-before-input -p icmp -m icmp --icmp-type 3 -j ACCEPT
-A ufw-before-input -p icmp -m icmp --icmp-type 11 -j ACCEPT
-A ufw-before-input -p icmp -m icmp --icmp-type 12 -j ACCEPT
-A ufw-before-input -p icmp -m icmp --icmp-type 8 -j ACCEPT
-A ufw-before-input -p udp -m udp --sport 67 --dport 68 -j ACCEPT
-A ufw-before-input -j ufw-not-local
-A ufw-before-input -d 224.0.0.251/32 -p udp -m udp --dport 5353 -j ACCEPT
-A ufw-before-input -d 239.255.255.250/32 -p udp -m udp --dport 1900 -j ACCEPT
-A ufw-before-input -j ufw-user-input
-A ufw-not-local -m addrtype --dst-type LOCAL -j RETURN
-A ufw-not-local -m addrtype --dst-type MULTICAST -j RETURN
-A ufw-not-local -m addrtype --dst-type BROADCAST -j RETURN
-A ufw-not-local -m limit --limit 3/min --limit-burst 10 -j ufw-logging-deny
-A ufw-not-local -j DROP
-A ufw-logging-deny -m conntrack --ctstate INVALID -m limit --limit 3/min --limit-burst 10 -j RETURN
-A ufw-logging-deny -m limit --limit 3/min --limit-burst 10 -j LOG --log-prefix "[UFW BLOCK] "
-A ufw-user-input -p tcp -m tcp --dport 22 -m conntrack --ctstate NEW -m recent --set --name DEFAULT --mask 255.255.255.255 --rsource
-A ufw-user-input -p tcp -m tcp --dport 22 -m conntrack --ctstate NEW -m recent --update --seconds 30 --hitcount 6 --rttl --name DEFAULT --mask 255.255.255.255 --rsource -j ufw-user-limit
-A ufw-user-input -p tcp -m tcp --dport 22 -j ufw-user-limit-accept
-A ufw-user-input -p tcp -m tcp --dport 80 -j ACCEPT
-A ufw-user-input -s 10.0.0.0/8 -p tcp -m tcp --dport 3306 -j ACCEPT
-A ufw-user-limit -m limit --limit 3/min -j LOG --log-prefix "[UFW LIMIT BLOCK] "
-A ufw-user-limit -j REJECT --reject-with icmp-port-unreachable
-A ufw-user-limit-accept -j ACCEPT
-A ufw-after-input -p udp -m udp --dport 137 -j ufw-skip-to-policy-input
-A ufw-after-input -p udp -m udp --dport 138 -j ufw-skip-to-policy-input
-A ufw-after-input -p tcp -m tcp --dport 139 -j ufw-skip-to-policy-input
-A ufw-after-input -p tcp -m tcp --dport 445 -j ufw-skip-to-policy-input
-A ufw-after-input -p udp -m udp --dport 67 -j ufw-skip-to-policy-input
-A ufw-after-input -p udp -m udp --dport 68 -j ufw-skip-to-policy-input
-A ufw-after-input -m addrtype --dst-type BROADCAST -j ufw-skip-to-policy-input
-A ufw-skip-to-policy-input -j DROP
-A ufw-after-logging-input -m limit --limit 3/min --limit-burst 10 -j LOG --log-prefix "[UFW BLOCK] "
-A DOCKER -p tcp -m tcp --dport 9999 -j ACCEPT
`
	v6Full := `-P INPUT DROP
-N FERRY-INPUT
-N ufw6-before-input
-A INPUT -j ufw6-before-input
-A INPUT -j FERRY-INPUT
`
	sc := &fwScan{
		proc: t.TempDir(),
		root: t.TempDir(),
		run: fakeRun(map[string]string{
			"firewall-cmd":   "none",
			"command -v ufw": "none",
			"iptables -S":    v4Full,
			"ip6tables -S":   v6Full,
		}),
	}
	st := sc.firewall()
	if st.Kind != "iptables" || !st.Active || !st.Manage || st.deflt != "blocked" {
		t.Fatalf("UFW 底层 iptables 识别异常：%+v", st.Firewall)
	}
	if st.Uncertain {
		t.Fatalf("标准 UFW 多级子链不应触发 Uncertain：why=%q rules=%v", st.Why, st.Rules)
	}
	if !strings.Contains(st.RawRules, "ufw-user-input") || strings.Contains(st.RawRules, "# iptables -S DOCKER") {
		t.Fatalf("RawRules 应包含可达的 ufw-user-input 且排除无关的 DOCKER 链：%s", st.RawRules)
	}

	want := []struct {
		port  int
		pr    string
		state string
	}{
		{22, "tcp", "open"},      // ufw limit 22/tcp -> ufw-user-limit-accept
		{80, "tcp", "open"},      // ufw-user-input 放行
		{27310, "tcp", "open"},   // FERRY-INPUT 放行
		{3306, "tcp", "partial"}, // ufw-user-input 按来源 10.0.0.0/8 放行
		{139, "tcp", "blocked"},  // ufw-after-input -> ufw-skip-to-policy-input (DROP)
		{445, "tcp", "blocked"},  // ufw-after-input -> ufw-skip-to-policy-input (DROP)
		{5353, "udp", "blocked"}, // mDNS 组播目标 224.0.0.251/32 不算外部单播开放
		{1900, "udp", "blocked"}, // SSDP 组播目标 239.255.255.250/32 不算外部单播开放
		{68, "udp", "blocked"},   // DHCP --sport 67 --dport 68 不算外部开放
		{631, "udp", "blocked"},  // 命中默认 DROP
		{9999, "tcp", "blocked"}, // DOCKER 链不属于 INPUT，不误判为开放
	}
	for _, c := range want {
		if got, _ := st.decide(c.port, c.pr); got != c.state {
			t.Errorf("%d/%s：得到 %q，期望 %q", c.port, c.pr, got, c.state)
		}
	}
	if srcs := st.decideSources(3306, "tcp"); len(srcs) != 1 || srcs[0] != "10.0.0.0/8" {
		t.Fatalf("3306 来源列表异常：%v", srcs)
	}
}

// 存在无法静态解析的跳转链或 ipset 高级放行规则时：
// 1）其前面的确定规则照常生效；2）其后未命中明确放行的端口必须降级为 ""（看不出来），绝不谎称 "blocked"（防火墙拦着）。
func TestIptablesUncertainDegradesUnmatchedToUnknown(t *testing.T) {
	v4Full := `-P INPUT DROP
-A INPUT -p tcp --dport 22 -j ACCEPT
-A INPUT -p tcp --dport 6379 -j DROP
-A INPUT -p tcp -m set --match-set allow_ports dst -j ACCEPT
-A INPUT -p tcp --dport 27310 -j ACCEPT
-A INPUT -p tcp --dport 8080 -j DROP
`
	sc := &fwScan{
		proc: t.TempDir(),
		root: t.TempDir(),
		run: fakeRun(map[string]string{
			"firewall-cmd":   "none",
			"command -v ufw": "none",
			"iptables -S":    v4Full,
		}),
	}
	st := sc.firewall()
	if !st.Uncertain || !st.Manage {
		t.Fatalf("含 ipset 放行规则应置 Uncertain 且保留管理能力：%+v", st.Firewall)
	}
	if s, _ := st.decide(22, "tcp"); s != "open" {
		t.Errorf("22/tcp 在不确定规则之前放行，应为 open，实际 %q", s)
	}
	if s, _ := st.decide(6379, "tcp"); s != "blocked" {
		t.Errorf("6379/tcp 在不确定规则之前显式拦截，应为 blocked，实际 %q", s)
	}
	if s, _ := st.decide(27310, "tcp"); s != "open" {
		t.Errorf("27310/tcp 显式放行，应为 open，实际 %q", s)
	}
	if s, _ := st.decide(80, "tcp"); s != "" {
		t.Errorf("80/tcp 穿过 ipset 放行规则后未命中，应降级为 unknown(\"\") 而不误报 blocked，实际 %q", s)
	}
	if s, _ := st.decide(8080, "tcp"); s != "" {
		t.Errorf("8080/tcp 在 ipset 放行规则之后才出现 DROP，应降级为 unknown(\"\")，实际 %q", s)
	}
	// ipset 仅限 -p tcp，因此 UDP 端口不受影响，仍可准确判为 blocked
	if s, _ := st.decide(5353, "udp"); s != "blocked" {
		t.Errorf("5353/udp 不受仅匹配 tcp 的 ipset 规则影响，应为 blocked，实际 %q", s)
	}
}

// 覆盖条件 RETURN、! -i lo、带来源/协议的子链跳转、全端口来源白名单以及按协议全放行。
func TestIptablesConditionalReturnNotLoAndWildcardRules(t *testing.T) {
	// 1. 子链内含条件 RETURN（-s 1.2.3.4 -j RETURN）不应截断后续 ACCEPT；! -i lo 应正常进入子链；
	//    带来源跳转（-s 10.0.0.0/8 -j LAN_PORTS）与全端口来源白名单（-s 41.68.0.0/16 -j ACCEPT）应准确归为 partial。
	v4Full := `-P INPUT DROP
-N EXT_IN
-N LAN_PORTS
-A INPUT ! -i lo -j EXT_IN
-A INPUT -s 10.0.0.0/8 -j LAN_PORTS
-A INPUT -s 41.68.0.0/16 -j ACCEPT
-A EXT_IN -s 1.2.3.4/32 -j RETURN
-A EXT_IN -p tcp --dport 80 -j ACCEPT
-A LAN_PORTS -p tcp --dport 9000 -j ACCEPT
`
	sc := &fwScan{
		proc: t.TempDir(),
		root: t.TempDir(),
		run: fakeRun(map[string]string{
			"firewall-cmd":   "none",
			"command -v ufw": "none",
			"iptables -S":    v4Full,
		}),
	}
	st := sc.firewall()
	if st.Uncertain {
		t.Fatalf("标准条件 RETURN / ! -i lo / 来源子链不应触发 Uncertain：%+v", st.Firewall)
	}
	if s, _ := st.decide(80, "tcp"); s != "open" {
		t.Errorf("条件 RETURN 后的 80/tcp 应为 open，实际 %q", s)
	}
	if s, _ := st.decide(9000, "tcp"); s != "partial" {
		t.Errorf("来源子链放行的 9000/tcp 应为 partial，实际 %q", s)
	}
	if srcs := st.decideSources(9000, "tcp"); len(srcs) != 1 || srcs[0] != "10.0.0.0/8" {
		t.Errorf("9000/tcp 来源应为 10.0.0.0/8，实际 %v", srcs)
	}
	if s, r := st.decide(3306, "tcp"); s != "partial" || r == nil || !strings.Contains(r.label, "41.68.0.0/16") {
		t.Errorf("命中全端口来源白名单的 3306/tcp 应为 partial，实际 (%q, %+v)", s, r)
	}
	// 全端口来源规则不放入单端口可删 Sources 列表，避免 UI 展示无法生效的单端口删除按钮
	if srcs := st.decideSources(3306, "tcp"); len(srcs) != 0 {
		t.Errorf("全端口来源规则不应混入单端口 decideSources：%v", srcs)
	}

	// 2. 无端口按协议全放行（-A INPUT -p tcp -j ACCEPT）
	sc2 := &fwScan{
		proc: t.TempDir(),
		root: t.TempDir(),
		run: fakeRun(map[string]string{
			"firewall-cmd":   "none",
			"command -v ufw": "none",
			"iptables -S":    "-P INPUT DROP\n-A INPUT -p tcp -j ACCEPT\n",
		}),
	}
	st2 := sc2.firewall()
	if s, _ := st2.decide(80, "tcp"); s != "open" {
		t.Errorf("-p tcp -j ACCEPT 下 80/tcp 应为 open，实际 %q", s)
	}
	if s, _ := st2.decide(53, "udp"); s != "blocked" {
		t.Errorf("-p tcp -j ACCEPT 下 53/udp 仍应为 blocked，实际 %q", s)
	}
}

// 仅 IPv6（ip6tables）配置了拦截而 IPv4（iptables）未拦截时：
// 对外监听 IPv4（含 *）的端口不能标为 blocked，仅纯 IPv6 监听端口按 ip6tables 判定。
func TestIptablesIPv6OnlyDoesNotMarkIPv4PortsBlocked(t *testing.T) {
	sc := &fwScan{
		proc: t.TempDir(),
		root: t.TempDir(),
		run: fakeRun(map[string]string{
			"firewall-cmd":   "none",
			"command -v ufw": "none",
			"iptables -S":    "-P INPUT ACCEPT\n",
			"ip6tables -S":   "-P INPUT DROP\n-A INPUT -p tcp --dport 22 -j ACCEPT\n",
		}),
	}
	st := sc.firewall()
	if st.Manage {
		t.Fatalf("仅 IPv6 拦截时不应标记 Manage=true：%+v", st.Firewall)
	}
	rep := &proto.PortReport{Ports: []proto.PortInfo{}}
	byKey := map[string]*proto.PortInfo{
		"80/tcp":   {Port: 80, Proto: "tcp", Listen: []string{"*"}},
		"8080/tcp": {Port: 8080, Proto: "tcp", Listen: []string{"[2001:db8::1]"}},
	}
	rep, _ = sc.finish(rep, st, byKey, false, nil)
	for _, p := range rep.Ports {
		switch p.Port {
		case 80:
			if p.Firewall != "open" || !strings.Contains(p.Rule, "IPv4 未拦截") {
				t.Errorf("80/tcp 监听 * 且 IPv4 未拦截，应标为 open，实际：%+v", p)
			}
		case 8080:
			if p.Firewall != "blocked" {
				t.Errorf("8080/tcp 仅监听 IPv6 且被 ip6tables 拦截，应为 blocked，实际：%+v", p)
			}
		}
	}
}
