package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRun 按命令里的关键字返回输出；没有对应的返回错误。
func fakeRun(out map[string]string) func(string, time.Duration) (string, error) {
	return func(cmd string, _ time.Duration) (string, error) {
		best := ""
		for k := range out {
			if strings.Contains(cmd, k) && len(k) > len(best) {
				best = k
			}
		}
		if best == "" {
			return "", errors.New("exit 1")
		}
		return out[best], nil
	}
}

const zonePublic = `public (active)
  target: default
  icmp-block-inversion: no
  interfaces: eth0
  sources:
  services: dhcpv6-client http ssh
  ports: 8080/tcp 9000-9100/tcp 5353/udp
  protocols:
  forward: yes
  masquerade: no
  forward-ports:
  source-ports:
  icmp-blocks:
  rich rules:
	rule family="ipv4" source address="10.0.0.0/8" port port="3306" protocol="tcp" accept
	rule family="ipv4" port port="6379" protocol="tcp" reject
`

func TestFirewalld(t *testing.T) {
	root := t.TempDir()
	svc := filepath.Join(root, "usr", "lib", "firewalld", "services")
	os.MkdirAll(svc, 0o755)
	os.WriteFile(filepath.Join(svc, "ssh.xml"), []byte(`<?xml version="1.0"?><service><short>SSH</short><port protocol="tcp" port="22"/></service>`), 0o644)
	os.WriteFile(filepath.Join(svc, "http.xml"), []byte(`<service><port protocol="tcp" port="80"/></service>`), 0o644)
	os.WriteFile(filepath.Join(svc, "dhcpv6-client.xml"), []byte(`<service><port protocol="udp" port="546"/></service>`), 0o644)
	proc := t.TempDir()
	os.MkdirAll(filepath.Join(proc, "net"), 0o755)
	os.WriteFile(filepath.Join(proc, "net", "route"), []byte("Iface\tDestination\tGateway\neth0\t00000000\t0101A8C0\n"), 0o644)
	sc := &fwScan{proc: proc, root: root, run: fakeRun(map[string]string{
		"firewall-cmd --state":                 "running\n",
		"--get-zone-of-interface=eth0":         "public\n",
		"--zone=public --list-all":             zonePublic,
		"--permanent --zone=public --list-all": strings.Replace(zonePublic, " 8080/tcp", "", 1),
		"command -v docker":                    "",
	})}
	st := sc.firewall()
	if st.Kind != "firewalld" || !st.Active || !st.Manage || st.Zone != "public" {
		t.Fatalf("%+v", st.Firewall)
	}
	cases := []struct {
		port  int
		pr    string
		state string
		kind  string
	}{
		{22, "tcp", "open", "service"},
		{80, "tcp", "open", "service"},
		{8080, "tcp", "open", "port"},
		{9050, "tcp", "open", "range"},
		{5353, "udp", "open", "port"},
		{5353, "tcp", "blocked", ""},
		{3306, "tcp", "partial", "rich"},
		{6379, "tcp", "blocked", "rich"},
		{8081, "tcp", "blocked", ""},
	}
	for _, c := range cases {
		state, r := st.decide(c.port, c.pr)
		kind := ""
		if r != nil {
			kind = r.kind
		}
		if state != c.state || kind != c.kind {
			t.Errorf("%d/%s：%s %s", c.port, c.pr, state, kind)
		}
	}
	if _, r := st.decide(8080, "tcp"); !r.temp {
		t.Error("8080 只在运行时放行，应标为临时")
	}
	if _, r := st.decide(22, "tcp"); r.temp || r.label != "服务 ssh（22/tcp）" {
		t.Errorf("%+v", r)
	}
	if !contains(st.Rules, "3306/tcp 只允许 10.0.0.0/8") || !contains(st.Rules, "范围 9000-9100/tcp") {
		t.Errorf("%q", st.Rules)
	}

	// 关闭服务放行的端口：去掉服务；关闭单个端口：去掉端口
	_, r := st.decide(80, "tcp")
	if got := strings.Join(closeCmds(st, r), ";"); got != "firewall-cmd --zone=public --remove-service=http;firewall-cmd --permanent --zone=public --remove-service=http" {
		t.Error(got)
	}
	_, r = st.decide(8080, "tcp")
	if got := closeCmds(st, r)[1]; got != "firewall-cmd --permanent --zone=public --remove-port=8080/tcp" {
		t.Error(got)
	}
	if got := openCmds(st, 8443, "tcp")[0]; got != "firewall-cmd --zone=public --add-port=8443/tcp" {
		t.Error(got)
	}

	// 区域放行全部：不能改
	sc.run = fakeRun(map[string]string{"firewall-cmd --state": "running", "--list-all": "trusted (active)\n  target: ACCEPT\n  interfaces: eth0\n"})
	st = sc.firewall()
	if st.Manage || st.Why == "" || st.Zone != "trusted" {
		t.Fatalf("%+v", st.Firewall)
	}
	if s, _ := st.decide(1234, "tcp"); s != "open" {
		t.Error(s)
	}
}

// 新的读法：运行时、永久配置的全部区域各读一次（同时），网卡所在的区域从 interfaces 里找；
// 不再单独问区域、单独读这个区域。
func TestFirewalldAllZones(t *testing.T) {
	proc := t.TempDir()
	os.MkdirAll(filepath.Join(proc, "net"), 0o755)
	os.WriteFile(filepath.Join(proc, "net", "route"), []byte("Iface\tDestination\tGateway\neth0\t00000000\t0101A8C0\n"), 0o644)
	docker := "docker (active)\n  target: ACCEPT\n  interfaces: br-851ce7f0d41d docker0\n  ports: \n\n"
	block := "block\n  target: %%REJECT%%\n  interfaces: \n  ports: \n\n"
	pub := zonePublic + "\n"
	var calls []string
	var mu sync.Mutex
	runtime, perm := block+docker+pub, block+docker+strings.Replace(pub, " 8080/tcp", "", 1)
	sc := &fwScan{proc: proc, root: t.TempDir(), run: func(cmd string, _ time.Duration) (string, error) {
		mu.Lock()
		calls = append(calls, cmd)
		mu.Unlock()
		switch {
		case strings.Contains(cmd, "firewall-cmd --state"):
			return "running\n", nil
		case strings.Contains(cmd, "--permanent --list-all-zones"):
			return perm, nil
		case strings.Contains(cmd, "--list-all-zones"):
			return runtime, nil
		}
		return "", errors.New("exit 1")
	}}
	st := sc.firewall()
	if st.Kind != "firewalld" || !st.Active || !st.Manage || st.Zone != "public" {
		t.Fatalf("%+v", st.Firewall)
	}
	fw := 0
	for _, c := range calls {
		if !strings.Contains(c, "--info-service") { // 这里没放服务定义文件，服务的端口要问 firewall-cmd
			fw++
		}
	}
	if fw != 3 {
		t.Errorf("应只运行 3 条命令（状态 + 两次全部区域），实际：%q", calls)
	}
	if s, r := st.decide(8080, "tcp"); s != "open" || !r.temp {
		t.Errorf("8080：%s %+v", s, r)
	}
	if s, r := st.decide(9050, "tcp"); s != "open" || r.temp {
		t.Errorf("9050：%s %+v", s, r)
	}
	if s, _ := st.decide(6379, "tcp"); s != "blocked" {
		t.Errorf("6379：%s", s)
	}
	if s, _ := st.decide(3306, "tcp"); s != "partial" {
		t.Errorf("3306：%s", s)
	}

	// 网卡不在任何区域里：用默认区域
	os.WriteFile(filepath.Join(proc, "net", "route"), []byte("Iface\tDestination\tGateway\nens3\t00000000\t0101A8C0\n"), 0o644)
	calls = nil
	base := sc.run
	sc.run = func(cmd string, d time.Duration) (string, error) {
		if strings.Contains(cmd, "--get-default-zone") {
			return "public\n", nil
		}
		return base(cmd, d)
	}
	if st = sc.firewall(); st.Zone != "public" || !st.Manage {
		t.Fatalf("%+v", st.Firewall)
	}
}

func TestSplitZones(t *testing.T) {
	z := splitZones("block\n  target: %%REJECT%%\n\npublic (active)\n  interfaces: eth0\n  rich rules: \n\trule port port=\"6379\" protocol=\"tcp\" reject\n\t\n")
	if len(z) != 2 {
		t.Fatalf("%q", z)
	}
	p := parseZone(z["public"])
	if !contains(p.interfaces, "eth0") || len(p.rich) != 1 {
		t.Errorf("%+v", p)
	}
	if strings.Contains(z["block"], "public") {
		t.Errorf("%q", z["block"])
	}
}

const ufwStatus = `Status: active
Logging: on (low)
Default: deny (incoming), allow (outgoing), disabled (routed)
New profiles: skip

To                         Action      From
--                         ------      ----
22/tcp                     ALLOW IN    Anywhere
8443/tcp                   DENY IN     Anywhere
8443                       ALLOW IN    Anywhere
80,443/tcp (Nginx Full)    ALLOW IN    Anywhere
3306                       ALLOW IN    10.0.0.0/8
OpenSSH                    LIMIT IN    Anywhere
9000:9100/tcp              ALLOW IN    Anywhere
8000,8001/tcp              ALLOW IN    Anywhere
192.168.1.5 7000/tcp       ALLOW IN    Anywhere
Anywhere                   ALLOW IN    172.16.0.9
8080/tcp                   ALLOW OUT   Anywhere
22/tcp (v6)                ALLOW IN    Anywhere (v6)
8443/tcp (v6)              DENY IN     Anywhere (v6)
8443 (v6)                  ALLOW IN    Anywhere (v6)
`

func TestUFW(t *testing.T) {
	sc := &fwScan{proc: t.TempDir(), run: fakeRun(map[string]string{
		"firewall-cmd": "none",
		"ufw status":   ufwStatus,
		"ufw app info 'OpenSSH'": `Profile: OpenSSH
Title: Secure shell server, an rshd replacement
Description: OpenSSH is a free implementation of the Secure Shell protocol.

Port:
  22/tcp
`,
	})}
	st := sc.firewall()
	if st.Kind != "ufw" || !st.Active || !st.Manage {
		t.Fatalf("%+v", st.Firewall)
	}
	cases := []struct {
		port  int
		pr    string
		state string
		kind  string
	}{
		{22, "tcp", "open", "port"},
		{8443, "tcp", "blocked", "port"}, // 先匹配的拦截规则生效
		{8443, "udp", "open", "port"},
		{443, "tcp", "open", "app"},
		{3306, "tcp", "partial", "port"},
		{9050, "tcp", "open", "range"},
		{8001, "tcp", "open", "list"},
		{7000, "tcp", "open", "complex"},
		{8080, "tcp", "blocked", ""}, // OUT 不算
		{5000, "tcp", "blocked", ""},
	}
	for _, c := range cases {
		state, r := st.decide(c.port, c.pr)
		kind := ""
		if r != nil {
			kind = r.kind
		}
		if state != c.state || kind != c.kind {
			t.Errorf("%d/%s：%s %s", c.port, c.pr, state, kind)
		}
	}
	if !contains(st.Rules, "应用 Nginx Full（80/tcp 443/tcp）") || !contains(st.Rules, "应用 OpenSSH（22/tcp）") || !contains(st.Rules, "3306 只允许 10.0.0.0/8") {
		t.Errorf("%q", st.Rules)
	}
	_, r := st.decide(443, "tcp")
	if got := closeCmds(st, r)[0]; got != "ufw --force delete allow 'Nginx Full'" {
		t.Error(got)
	}
	_, r = st.decide(8443, "udp")
	if got := closeCmds(st, r)[0]; got != "ufw --force delete allow '8443'" {
		t.Error(got)
	}
	if got := openCmds(st, 5000, "tcp")[0]; got != "ufw allow 5000/tcp" {
		t.Error(got)
	}

	// 没启用
	sc.run = fakeRun(map[string]string{"firewall-cmd": "none", "ufw status": "Status: inactive\n"})
	st = sc.firewall()
	if st.Kind != "ufw" || st.Active || st.Manage || !strings.Contains(st.Why, "没有启用") {
		t.Fatalf("%+v", st.Firewall)
	}
	if s, _ := st.decide(22, "tcp"); s != "" {
		t.Error(s)
	}
	// 默认放行
	sc.run = fakeRun(map[string]string{"firewall-cmd": "none", "ufw status": "Status: active\nDefault: allow (incoming), allow (outgoing)\n"})
	if st = sc.firewall(); st.Manage || st.deflt != "open" {
		t.Fatalf("%+v", st)
	}
}

func TestNoFirewall(t *testing.T) {
	sc := &fwScan{proc: t.TempDir(), run: fakeRun(map[string]string{
		"firewall-cmd":     "not running",
		"command -v ufw":   "none",
		"iptables -S":      "-P INPUT ACCEPT\n-A INPUT -p tcp -m multiport --dports 22 -j f2b-sshd\n",
		"nft list ruleset": "",
	})}
	st := sc.firewall()
	if st.Kind != "firewalld" || st.Active || st.Manage || !strings.Contains(st.Why, "没有运行") {
		t.Fatalf("%+v", st.Firewall)
	}
	sc.run = fakeRun(map[string]string{"firewall-cmd": "none", "command -v ufw": "none", "iptables -S": "-P INPUT DROP\n"})
	if st = sc.firewall(); st.Kind != "iptables" || !st.Active || !st.Manage || st.deflt != "blocked" {
		t.Fatalf("%+v", st.Firewall)
	}
	if !iptablesFiltering("-P INPUT ACCEPT\n-A INPUT -j REJECT --reject-with icmp-host-prohibited\n") || iptablesFiltering("-A INPUT -s 1.2.3.4/32 -j DROP\n") {
		t.Error("iptablesFiltering")
	}
	if !nftFiltering("table inet filter {\n\tchain input {\n\t\ttype filter hook input priority filter; policy drop;\n") {
		t.Error("nftFiltering")
	}
}

func TestPortsReport(t *testing.T) {
	proc := t.TempDir()
	os.MkdirAll(filepath.Join(proc, "net"), 0o755)
	os.WriteFile(filepath.Join(proc, "net", "tcp"), []byte(`  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:23E1 00000000:0000 0A 00000000:00000000 00:00000000 00000000   995        0 1111 1 0000000000000000 100 0 0 10 0
   1: 00000000:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000   995        0 2222 1 0000000000000000 100 0 0 10 0
   2: 00000000:0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 3333 1 0000000000000000 100 0 0 10 0
`), 0o644)
	os.WriteFile(filepath.Join(proc, "net", "tcp6"), []byte(`  sl  local_address                         remote_address                        st
   0: 00000000000000000000000001000000:23E1 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000   995        0 4444 1 0000000000000000 100 0 0 10 0
`), 0o644)
	sc := &fwScan{proc: proc, keep: []int{22}, run: fakeRun(map[string]string{
		"firewall-cmd": "none", "command -v ufw": "none", "iptables -S": "", "nft list ruleset": "",
		"docker ps": "0123456789abcdef\tmysql\t0.0.0.0:3306->3306/tcp, :::3306->3306/tcp, 33060/tcp\nfedcba9876543210\tdns\t127.0.0.1:53->53/udp\n",
	})}
	rep, _ := sc.report()
	var got []string
	for _, p := range rep.Ports {
		s := strings.Join(p.Listen, ",") + ":" + p.Proto + "/" + p.Container
		if p.SSH {
			s += " ssh"
		}
		got = append(got, s)
	}
	want := "*:tcp/ ssh|127.0.0.1:udp/dns|*:tcp/mysql|*:tcp/|127.0.0.1,[::1]:tcp/"
	if strings.Join(got, "|") != want {
		t.Fatalf("%s", strings.Join(got, "|"))
	}
	if rep.Ports[1].Port != 53 || !rep.Ports[2].Docker || rep.Firewall.Kind != "" || rep.Ports[0].Firewall != "" {
		t.Fatalf("%+v", rep)
	}
}

func TestFirewalldDefaultZoneFromAllZones(t *testing.T) {
	proc := t.TempDir()
	os.MkdirAll(filepath.Join(proc, "net"), 0o755)
	os.WriteFile(filepath.Join(proc, "net", "route"), []byte("Iface\tDestination\tGateway\nens3\t00000000\t0101A8C0\n"), 0o644)
	pubDefault := strings.Replace(zonePublic, "public (active)", "public (default, active)", 1)
	pubDefault = strings.Replace(pubDefault, "interfaces: eth0", "interfaces: ", 1)
	var calledDefault bool
	sc := &fwScan{proc: proc, root: t.TempDir(), run: func(cmd string, _ time.Duration) (string, error) {
		switch {
		case strings.Contains(cmd, "firewall-cmd --state"):
			return "running\n", nil
		case strings.Contains(cmd, "--get-default-zone"):
			calledDefault = true
			return "public\n", nil
		case strings.Contains(cmd, "--list-all-zones"):
			return "block\n  target: %%REJECT%%\n\n" + pubDefault + "\n", nil
		}
		return "", errors.New("exit 1")
	}}
	st := sc.firewall()
	if st.Zone != "public" || !st.Manage {
		t.Fatalf("%+v", st.Firewall)
	}
	if calledDefault {
		t.Fatalf("已从 --list-all-zones 首行认出默认区域，不应再调用 --get-default-zone")
	}
}

func TestPortsReportViaSS(t *testing.T) {
	proc := t.TempDir()
	unitDir := t.TempDir()
	os.WriteFile(filepath.Join(unitDir, "ferry-mysql.service"), []byte(ManagedMarker+"\n[Service]\n"), 0o644)
	for _, p := range []struct {
		pid, comm, cg string
	}{
		{"100", "sshd", "0::/system.slice/sshd.service\n"},
		{"200", "mysqld", "0::/system.slice/ferry-mysql.service\n"},
		{"300", "nginx", "0::/system.slice/nginx.service\n"},
	} {
		dir := filepath.Join(proc, p.pid)
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "comm"), []byte(p.comm+"\n"), 0o644)
		os.WriteFile(filepath.Join(dir, "cgroup"), []byte(p.cg), 0o644)
	}
	sc := &fwScan{proc: proc, unitDir: unitDir, run: fakeRun(map[string]string{
		"firewall-cmd": "none", "command -v ufw": "none", "iptables -S": "", "nft list ruleset": "",
		"ss -lntp": "State Recv-Q Send-Q Local Address:Port Peer Address:Port Process\n" +
			"LISTEN 0 128 0.0.0.0:22 0.0.0.0:* users:((\"sshd\",pid=100,fd=3))\n" +
			"LISTEN 0 128 [::]:3306 [::]:* users:((\"mysqld\",pid=250,fd=12),(\"mysqld\",pid=200,fd=11))\n" +
			"LISTEN 0 511 127.0.0.1:8080 0.0.0.0:* users:((\"nginx\",pid=300,fd=6))\n",
	})}
	rep, _ := sc.report()
	if len(rep.Ports) != 3 {
		t.Fatalf("应读出 3 个端口：%+v", rep.Ports)
	}
	if !rep.Ports[0].SSH || rep.Ports[0].PID != 100 || rep.Ports[0].Unit != "sshd.service" {
		t.Errorf("22 端口：%+v", rep.Ports[0])
	}
	if rep.Ports[1].Port != 3306 || rep.Ports[1].PID != 200 || !rep.Ports[1].Ferry || rep.Ports[1].Process != "mysqld" {
		t.Errorf("3306 端口应取最小 PID 并标出 Ferry 单元：%+v", rep.Ports[1])
	}
	if rep.Ports[2].Port != 8080 || strings.Join(rep.Ports[2].Listen, ",") != "127.0.0.1" {
		t.Errorf("8080 端口：%+v", rep.Ports[2])
	}
}

func TestSplitSSAddrWithIfaceAndUDPScan(t *testing.T) {
	cases := []struct {
		in       string
		wantHost string
		wantPort string
		wantOK   bool
	}{
		{"127.0.0.53%lo:53", "127.0.0.53", "53", true},
		{"0.0.0.0%eth0:80", "*", "80", true},
		{"[fe80::1%eth0]:22", "[fe80::1]", "22", true},
		{"[::]:51820", "*", "51820", true},
	}
	for _, c := range cases {
		h, p, ok := splitPortSSAddr(c.in)
		if ok != c.wantOK || h != c.wantHost || p != c.wantPort {
			t.Errorf("splitPortSSAddr(%q) = (%q, %q, %v), want (%q, %q, %v)", c.in, h, p, ok, c.wantHost, c.wantPort, c.wantOK)
		}
	}

	// ss -lntp + ss -lnup 同时扫出 TCP 与 UDP（含 %lo 后缀，跳过已连接 UDP）
	proc := t.TempDir()
	for _, p := range []struct{ pid, comm string }{
		{"100", "sshd"},
		{"200", "systemd-resolve"},
		{"300", "wg-quick"},
	} {
		dir := filepath.Join(proc, p.pid)
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "comm"), []byte(p.comm+"\n"), 0o644)
	}
	sc := &fwScan{proc: proc, run: fakeRun(map[string]string{
		"firewall-cmd": "none", "command -v ufw": "none", "iptables -S": "", "nft list ruleset": "",
		"ss -lntp": "State Recv-Q Send-Q Local Address:Port Peer Address:Port Process\n" +
			"LISTEN 0 128 0.0.0.0:22 0.0.0.0:* users:((\"sshd\",pid=100,fd=3))\n",
		"ss -lnup": "State Recv-Q Send-Q Local Address:Port Peer Address:Port Process\n" +
			"UNCONN 0 0 127.0.0.53%lo:53 0.0.0.0:* users:((\"systemd-resolve\",pid=200,fd=12))\n" +
			"UNCONN 0 0 0.0.0.0:51820 0.0.0.0:* users:((\"wg-quick\",pid=300,fd=7))\n" +
			"UNCONN 0 0 10.0.0.2:44444 8.8.8.8:53 users:((\"client\",pid=400,fd=5))\n",
	})}
	rep, _ := sc.report()
	byKey := map[string]struct {
		host string
		proc string
	}{}
	for _, p := range rep.Ports {
		byKey[p.Proto+":"+strconv.Itoa(p.Port)] = struct{ host, proc string }{strings.Join(p.Listen, ","), p.Process}
	}
	if _, ok := byKey["udp:44444"]; ok {
		t.Fatalf("已连接对端的 UDP socket 不应算作监听端口：%+v", rep.Ports)
	}
	if got := byKey["udp:53"]; got.host != "127.0.0.53" || got.proc != "systemd-resolve" {
		t.Errorf("带 %%lo 后缀的 UDP 53 解析失败：%+v", got)
	}
	if got := byKey["udp:51820"]; got.host != "*" || got.proc != "wg-quick" {
		t.Errorf("UDP 51820 解析失败：%+v", got)
	}

	// /proc/net/udp 兜底解析
	proc2 := t.TempDir()
	os.MkdirAll(filepath.Join(proc2, "net"), 0o755)
	os.WriteFile(filepath.Join(proc2, "net", "udp"), []byte(`  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:CA6C 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 9001 2 0000000000000000 0
   1: 0100007F:9999 08080808:0035 07 00000000:00000000 00:00000000 00000000     0        0 9002 2 0000000000000000 0
`), 0o644)
	udpSocks := readListenUDP(proc2)
	if len(udpSocks) != 1 || udpSocks[0].port != 0xCA6C || udpSocks[0].host != "*" {
		t.Fatalf("/proc/net/udp 解析异常：%+v", udpSocks)
	}
}
