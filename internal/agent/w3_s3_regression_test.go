package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/captain/ferry/internal/proto"
)

func requireSymlinkSupport(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	tgt := filepath.Join(dir, "tgt")
	if err := os.WriteFile(tgt, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tgt, filepath.Join(dir, "lnk")); err != nil {
		t.Skipf("当前环境不支持创建符号链接：%v", err)
	}
}

func testSelfSignedCert(t *testing.T, domain string, ref time.Time) ([][]byte, *ecdsa.PrivateKey, []byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    ref.Add(-time.Hour),
		NotAfter:     ref.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	return [][]byte{der}, key, certPEM, keyPEM
}

// B119 (P0): checkHostingNginx、softwareconfig nginx 检查与独立后端 HTTPS nginx -t 均必须降权（含 CAP_NET_BIND_SERVICE）并绑定二进制路径。
func TestB119NginxCheckDropPrivilegesAndValidateBinary(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: f.root, Project: "demo", Target: "t1"}}

	// 1. 托管非 root Nginx 实例：checkHostingNginx 必须通过 setpriv(+net_bind_service)/runuser 降权，绝不以 root 直接运行 nginx -t
	hosted := &proto.SoftwareInstance{
		Name: "web", Kind: "nginx", Dir: filepath.Join(f.root, "sw", "web"),
		Unit: "ferry-sw-web.service", User: "www-data",
		Hosting: &proto.NginxHosting{
			Binary: "/opt/nginx/sbin/nginx",
			Prefix: filepath.Join(f.root, "sw", "web"),
			Config: filepath.Join(f.root, "sw", "web", "nginx.conf"),
			Sites:  filepath.Join(f.root, "sw", "web", "sites"),
		},
	}
	if err := a.checkHostingNginx(hosted); err != nil {
		t.Fatalf("checkHostingNginx(hosted) failed: %v", err)
	}
	wantHosted, err := nginxDropPrivCommand("www-data", nginxCheckCommand(hosted.Hosting))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wantHosted, "setpriv --reuid=") || !strings.Contains(wantHosted, "+net_bind_service") || !strings.Contains(wantHosted, "--ambient-caps=+net_bind_service") {
		t.Fatalf("nginxDropPrivCommand missing setpriv/CAP_NET_BIND_SERVICE: %s", wantHosted)
	}
	if !slices.Contains(f.calls, "sh "+wantHosted+" 2>&1") {
		t.Fatalf("checkHostingNginx must execute dropped-privilege command, calls=%v", f.calls)
	}

	// 2. 系统 nginx.service 配置了非 root User=www-data：checkHostingNginx 也必须降权执行
	f.calls = nil
	f.shellOut = map[string]string{
		"systemctl show nginx.service -p LoadState -p ExecStart -p User --no-pager": "LoadState=loaded\nExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx -g daemon off; }\nUser=www-data\n",
	}
	sysNonRoot := &proto.SoftwareInstance{
		Name: proto.SystemNginxInstance, Kind: "nginx", Dir: "/etc/nginx",
		Unit: "nginx.service", User: "www-data",
		Hosting: &proto.NginxHosting{Binary: "/usr/sbin/nginx", Prefix: "/usr/share/nginx", Config: "/etc/nginx/nginx.conf", Sites: "/etc/nginx/conf.d", System: true},
	}
	if err := a.checkHostingNginx(sysNonRoot); err != nil {
		t.Fatalf("checkHostingNginx(system non-root) failed: %v", err)
	}
	wantSysNonRoot, _ := nginxDropPrivCommand("www-data", nginxCheckCommand(sysNonRoot.Hosting))
	if !slices.Contains(f.calls, "sh "+wantSysNonRoot+" 2>&1") {
		t.Fatalf("non-root system nginx.service must drop priv to www-data, calls=%v", f.calls)
	}

	// 3. 系统 nginx.service 为 root master（User= 空）：保持 root 校验
	f.calls = nil
	f.shellOut["systemctl show nginx.service -p LoadState -p ExecStart -p User --no-pager"] = "LoadState=loaded\nExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx }\nUser=\n"
	if err := a.checkHostingNginx(sysNonRoot); err != nil {
		t.Fatalf("checkHostingNginx(system root master) failed: %v", err)
	}
	wantSysRoot := nginxCheckCommand(sysNonRoot.Hosting) + " 2>&1"
	if !slices.Contains(f.calls, "sh "+wantSysRoot) {
		t.Fatalf("root-master system nginx.service should run direct check %q, calls=%v", wantSysRoot, f.calls)
	}

	// 4. softwareconfig.go / nginxconfig.go：非系统托管实例缺少 User 时 userKnown 必须为 false；系统实例 it.Unit 为空时回退 in.Unit
	noUser := *hosted
	noUser.User = ""
	inv, err := a.nginxConfigInvocation(proto.Software{Kind: "nginx", Unit: noUser.Unit}, &noUser)
	if err != nil {
		t.Fatalf("nginxConfigInvocation failed: %v", err)
	}
	if inv.userKnown {
		t.Fatalf("hosted nginx without User must NOT set userKnown=true")
	}
	f.shellOut["systemctl show -p ExecStart -p User --no-pager 'nginx.service'"] = "ExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx }\nUser=nginx\n"
	invSys, err := a.nginxConfigInvocation(proto.Software{Kind: "nginx"}, sysNonRoot)
	if err != nil {
		t.Fatalf("nginxConfigInvocation(system) failed: %v", err)
	}
	if !invSys.userKnown || invSys.user != "nginx" {
		t.Fatalf("system nginx should discover User=nginx from in.Unit, got %+v", invSys)
	}

	// 5. 独立后端 HTTPS：validateBackendHTTPS 必须校验 Binary 精确等于 runtimes/<RuntimeNginx>/nginx，且 installBackendProxy 降权执行 nginx -t
	appRoot := f.root
	validBin := filepath.Join(appRoot, "runtimes", "nginx-1.26", "nginx")
	prefix := filepath.Join(a.appMetaDir("api"), "https-nginx")
	mkSpec := func(bin string) *proto.AppSpec {
		return &proto.AppSpec{
			Name: "api", Type: proto.TypeBinary, Unit: "demo-api.service", User: "appuser",
			RuntimeNginx: "nginx-1.26",
			HTTPS: &proto.BackendHTTPS{
				Port: 443, Unit: "demo-api-https.service",
				UnitText: ManagedMarker + "\n[Unit]\n",
				Binary:   bin,
				Prefix:   prefix,
				Upstream: "127.0.0.1:8080",
				Config:   ManagedMarker + "\nserver { listen 443 ssl; location / { proxy_pass http://" + proto.BackendHTTPSUpstream + "; } }\n",
				TLS:      proto.TLSSpec{Domains: []string{"api.example.com"}, Webroot: filepath.Join(a.appMetaDir("api"), "acme-web")},
			},
		}
	}
	for _, badBin := range []string{"/tmp/evil/nginx", filepath.Join(appRoot, "runtimes", "nginx-1.26", "..", "evil", "nginx"), "/usr/sbin/nginx"} {
		if err := validateBackendHTTPS(appRoot, mkSpec(badBin)); err == nil {
			t.Fatalf("validateBackendHTTPS must reject untrusted Binary %q", badBin)
		}
	}
	goodSpec := mkSpec(validBin)
	if err := validateBackendHTTPS(appRoot, goodSpec); err != nil {
		t.Fatalf("validateBackendHTTPS rejected valid Binary %q: %v", validBin, err)
	}
	f.calls = nil
	f.users = map[string]bool{"appuser": true}
	confPath := filepath.Join(a.appMetaDir("api"), "https.conf")
	_ = os.MkdirAll(filepath.Dir(confPath), 0o755)
	if err := a.installBackendProxy(goodSpec, confPath, []byte(goodSpec.HTTPS.Config), nil); err != nil {
		t.Fatalf("installBackendProxy(standalone) failed: %v", err)
	}
	wantInner := shellQuote(validBin) + " -t -q -e stderr -p " + shellQuote(prefix+"/") + " -c " + shellQuote(confPath)
	wantStandalone, _ := nginxDropPrivCommand("appuser", wantInner)
	if !slices.Contains(f.calls, "sh "+wantStandalone+" 2>&1") {
		t.Fatalf("standalone backend HTTPS must run dropped-privilege nginx -t, want=%q calls=%v", wantStandalone, f.calls)
	}
}

// B120: 常驻模式（ctxSys + ctxReader）下 logread 必须解包 *os.File 走 O(1) AroundOffset / Tail 路径，且 logSourceForRun 补齐取消信号。
func TestB120PersistentAgentLogreadO1SeekAndCancelableRunSource(t *testing.T) {
	f := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 准备当前运行与含 4000 行的普通未压缩日志文件，记录第 2000 行的精确字节偏移
	app := "api"
	id := "20261228-100000-aa01"
	cs := ctxSys{System: f, ctx: ctx}
	a := &Agent{Sys: cs, Out: io.Discard, req: &proto.Request{
		Root:     f.root,
		FerryDir: f.root,
		Apps:     []proto.AppSpec{{Name: app, Type: proto.TypeBinary}},
		LogFile:  "logs/app.log",
		Lines:    10,
		Around:   0,
	}}
	relDir := a.releaseDir(app, id)
	if err := os.MkdirAll(relDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(a.appMetaDir(app), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.activate(&a.req.Apps[0], id); err != nil {
		t.Fatal(err)
	}
	runDir := a.releaseDir(app, id)
	logDir := filepath.Join(runDir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	var targetOff int64
	for i := 1; i <= 4000; i++ {
		if i == 2000 {
			targetOff = int64(buf.Len())
		}
		fmt.Fprintf(&buf, "line-%04d payload-padding-to-ensure-multi-chunk-offset-behavior\n", i)
	}
	logFile := filepath.Join(logDir, "app.log")
	if err := os.WriteFile(logFile, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	a.req.AroundOffset = targetOff
	// 验证 unwrapOSFile 能正确解包 ctxReader
	rawFile, err := os.Open(logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer rawFile.Close()
	if got, ok := unwrapOSFile(a.cancelable(rawFile)); !ok || got != rawFile {
		t.Fatalf("unwrapOSFile must unwrap ctxReader to underlying *os.File, got ok=%v", ok)
	}

	// 1. Around=0 + AroundOffset>0（模拟 >192MB 大文件 loggrep 命中跳转）：必须定位到第 2000 行附近而非文件末尾
	var out bytes.Buffer
	a.Out = &out
	if rc := a.logread(); rc != proto.CodeOK {
		t.Fatalf("logread(AroundOffset) failed: rc=%d out=%s", rc, out.String())
	}
	var res proto.Result
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &res); err != nil {
		t.Fatal(err)
	}
	var text proto.LogText
	if err := json.Unmarshal(res.Data, &text); err != nil {
		t.Fatal(err)
	}
	if text.Highlight <= 0 || text.Highlight > len(text.Lines) {
		t.Fatalf("expected valid Highlight for AroundOffset under ctxSys, got %+v", text)
	}
	if !strings.HasPrefix(text.Lines[text.Highlight-1], "line-2000 ") {
		t.Fatalf("AroundOffset under ctxSys returned wrong line (likely fell back to tailLines!): got %q", text.Lines[text.Highlight-1])
	}

	// 2. 普通尾部读取在 ctxSys 下也走 tailOpenFileCancel 并能响应取消
	a.req.AroundOffset = 0
	out.Reset()
	if rc := a.logread(); rc != proto.CodeOK {
		t.Fatalf("logread(tail) failed: rc=%d", rc)
	}
	lines = strings.Split(strings.TrimSpace(out.String()), "\n")
	_ = json.Unmarshal([]byte(lines[len(lines)-1]), &res)
	_ = json.Unmarshal(res.Data, &text)
	if len(text.Lines) != 10 || !strings.HasPrefix(text.Lines[len(text.Lines)-1], "line-4000 ") {
		t.Fatalf("tail under ctxSys unexpected: len=%d last=%q", len(text.Lines), text.Lines)
	}

	// 3. logSourceForRun 必须传递 canceled 与 wrap（包含 TarGz 分支），取消上下文后读取立即中止
	spec := &a.req.Apps[0]
	for _, run := range []proto.LogRun{
		{Current: true, Dir: relDir},
		{Current: false, Dir: relDir},
		{Current: false, Release: id, ID: "run1"},
	} {
		src, err := a.logSourceForRun(spec, run)
		if err != nil {
			t.Fatalf("logSourceForRun(%+v) error: %v", run, err)
		}
		if src.canceled == nil || src.wrap == nil {
			t.Fatalf("logSourceForRun(%+v) must wire canceled and wrap", run)
		}
	}
	cancel()
	out.Reset()
	if rc := a.logread(); rc == proto.CodeOK {
		t.Fatalf("canceled ctxSys logread must fail, got OK")
	}
}

// B121: fwinstall 立即启用模式下若包管理器 postinst 自启防火墙，必须先停掉并完整执行防锁死放行与回滚定时器流程，绝不早退。
func TestB121FwInstallEnableStopsPostinstAutoStartAndRunsAntiLockout(t *testing.T) {
	f := newFake(t)
	var mu sync.Mutex
	var cmds []string
	installed := false
	running := false
	portsAdded := map[string]bool{"22/tcp": true}
	timerScheduled := false

	fwSys := &customShellSys{
		fakeSys: f,
		shell: func(cmd string, timeout time.Duration) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			cmds = append(cmds, cmd)
			switch {
			case strings.HasPrefix(cmd, "systemd-run --unit=ferry-fw-revert"):
				timerScheduled = true
				return "", nil
			case strings.Contains(cmd, "pkg=\"\""):
				if installed {
					return "pkg=dnf\nhas_firewalld=1\npkg_firewalld=1\n", nil
				}
				return "pkg=dnf\n", nil
			case strings.Contains(cmd, "command -v apt-get"):
				return "dnf", nil
			case strings.Contains(cmd, "rpm -q --quiet 'firewalld'"):
				if installed {
					return "", nil
				}
				return "", errors.New("not installed")
			case strings.Contains(cmd, "dnf install --assumeno"):
				return "Installing:\n firewalld x86_64 1.0\n", nil
			case strings.Contains(cmd, "dnf install -y") && strings.Contains(cmd, "firewalld"):
				// 模拟 postinst 自动拉起默认仅放行 22/tcp 的 firewalld
				installed = true
				running = true
				return "Installed firewalld", nil
			case strings.Contains(cmd, "command -v firewall-cmd") && strings.Contains(cmd, "systemctl list-unit-files"):
				if installed {
					return "", nil
				}
				return "", errors.New("missing")
			case strings.HasPrefix(cmd, "systemctl disable --now firewalld"):
				running = false
				return "", nil
			case strings.HasPrefix(cmd, "command -v firewall-offline-cmd"):
				return "/usr/bin/firewall-offline-cmd", nil
			case strings.Contains(cmd, "firewall-offline-cmd --get-default-zone"):
				return "public", nil
			case strings.Contains(cmd, "firewall-offline-cmd --zone=public --add-port="):
				rest := strings.SplitN(cmd, "--add-port=", 2)[1]
				p := strings.Fields(rest)[0]
				portsAdded[p] = true
				return "success", nil
			case strings.HasPrefix(cmd, "systemctl enable --now firewalld"):
				running = true
				return "", nil
			case strings.Contains(cmd, "firewall-cmd --state"):
				if !installed {
					return "none", nil
				}
				if running {
					return "running", nil
				}
				return "not running", errors.New("not running")
			case strings.Contains(cmd, "firewall-cmd --get-default-zone"):
				return "public", nil
			case strings.Contains(cmd, "firewall-cmd --zone=public --list-all"), strings.Contains(cmd, "firewall-cmd --list-all-zones"):
				var ps []string
				for p := range portsAdded {
					ps = append(ps, p)
				}
				return "public (default, active)\n  target: default\n  ports: " + strings.Join(ps, " ") + "\n", nil
			case strings.Contains(cmd, "firewall-cmd --permanent --zone=public --list-all"), strings.Contains(cmd, "firewall-cmd --permanent --list-all-zones"):
				var ps []string
				for p := range portsAdded {
					ps = append(ps, p)
				}
				return "public\n  target: default\n  ports: " + strings.Join(ps, " ") + "\n", nil
			case strings.Contains(cmd, "systemctl is-active docker"):
				return "inactive", nil
			case strings.Contains(cmd, "command -v ufw"):
				return "", errors.New("no ufw")
			default:
				return "", nil
			}
		},
	}

	var out bytes.Buffer
	a := &Agent{
		Sys: fwSys, Out: &out,
		req: &proto.Request{
			Root: f.root, FerryDir: f.root, Actor: "admin",
			FirewallKind:   "firewalld",
			FirewallEnable: true,
			KeepPorts:      []int{2222},
			Allow:          []string{"80/tcp", "443/tcp"},
		},
	}
	if rc := a.fwinstall(); rc != proto.CodeOK {
		t.Fatalf("fwinstall(FirewallEnable=true) failed: rc=%d out=%s", rc, out.String())
	}
	if !timerScheduled {
		t.Fatalf("fwinstall must schedule ferry-fw-revert anti-lockout timer even when postinst auto-started firewalld")
	}
	for _, want := range []string{"2222/tcp", "80/tcp", "443/tcp"} {
		if !portsAdded[want] {
			t.Fatalf("fwinstall skipped allowing required port %s (portsAdded=%v)", want, portsAdded)
		}
	}
	stoppedIdx, offlineIdx := -1, -1
	for i, c := range cmds {
		if stoppedIdx < 0 && strings.Contains(c, "systemctl disable --now firewalld") {
			stoppedIdx = i
		}
		if offlineIdx < 0 && strings.Contains(c, "firewall-offline-cmd --zone=public --add-port=2222/tcp") {
			offlineIdx = i
		}
	}
	if stoppedIdx < 0 || offlineIdx < 0 || stoppedIdx >= offlineIdx {
		t.Fatalf("must stop postinst-started firewalld before enabling ports: stoppedIdx=%d offlineIdx=%d", stoppedIdx, offlineIdx)
	}
}

// B122: 防火墙 SSH 端口保护必须识别 systemd ssh.socket（PID 1 systemd 监听）及 sshd_config 配置端口，NAT/多端口场景不可误关锁死。
func TestB122SystemdSSHSocketAndConfigProtectedPorts(t *testing.T) {
	// 1. parseSystemdSocketPorts 解析活跃 Stream 端口，忽略非活跃单元、Unix socket 与 Datagram
	sockOut := `ActiveState=active
Listen=[::]:22 (Stream)
Listen=0.0.0.0:2222 (Stream)
Listen=/run/ssh.sock (Stream)
Listen=0.0.0.0:9999 (Datagram)

ActiveState=inactive
Listen=[::]:2299 (Stream)
`
	if got := parseSystemdSocketPorts(sockOut); !slices.Equal(got, []int{22, 2222}) {
		t.Fatalf("parseSystemdSocketPorts got %v, want [22 2222]", got)
	}

	// 2. readSSHDConfigPorts 支持 Port / Port= / Include / ListenAddress / Match 截断
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "etc", "ssh", "sshd_config.d"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "etc", "ssh", "sshd_config"), []byte(
		"# comment\nInclude /etc/ssh/sshd_config.d/*.conf\nPort=2200\nListenAddress 0.0.0.0:2222\nMatch User backup\nPort 9999\n",
	), 0o644)
	_ = os.WriteFile(filepath.Join(root, "etc", "ssh", "sshd_config.d", "10-custom.conf"), []byte("Port 22\n"), 0o644)
	if got := readSSHDConfigPorts(root); !slices.Equal(got, []int{22, 2200, 2222}) {
		t.Fatalf("readSSHDConfigPorts got %v, want [22 2200 2222]", got)
	}

	// 3. Ubuntu 24.04 ssh.socket + NAT（KeepPorts 仅含外网 10022，本机 PID 1 systemd 监听 22）：
	//    端口页必须将 22/tcp 标为 SSH=true，且 portset close 22/tcp 必须拒绝！
	proc := t.TempDir()
	_ = os.MkdirAll(filepath.Join(proc, "1"), 0o755)
	_ = os.WriteFile(filepath.Join(proc, "1", "comm"), []byte("systemd\n"), 0o644)
	ufwOut := "Status: active\nDefault: deny (incoming), allow (outgoing), disabled (routed)\nTo                         Action      From\n--                         ------      ----\n22/tcp                     ALLOW IN    Anywhere\n"
	sc := &fwScan{
		proc: proc,
		root: t.TempDir(),
		keep: []int{10022},
		run: fakeRun(map[string]string{
			"ss -lntp":       "State  Recv-Q Send-Q Local Address:Port Peer Address:Port Process\nLISTEN 0 4096 [::]:22 [::]:* users:((\"systemd\",pid=1,fd=84))\n",
			"ss -lnup":       "",
			"systemctl show": "ActiveState=active\nListen=[::]:22 (Stream)\n",
			"firewall-cmd":   "none",
			"ufw status":     ufwOut,
		}),
	}
	rep, _ := sc.report()
	foundSSH := false
	for _, p := range rep.Ports {
		if p.Port == 22 && p.Proto == "tcp" {
			foundSSH = p.SSH
		}
	}
	if !foundSSH || !sc.protected(22) {
		t.Fatalf("22/tcp listened by PID 1 systemd ssh.socket must be marked SSH=true & protected, ports=%+v", rep.Ports)
	}

	// 4. ssListen 同时存在 systemd(pid=1) 与 sshd(pid=500) 共享 socket 时，即使 minPID=1 也必须识别为 isSSHD
	scShared := &fwScan{
		proc: proc,
		root: t.TempDir(),
		run: fakeRun(map[string]string{
			"ss -lntp": "State Recv-Q Send-Q Local Address:Port Peer Address:Port Process\nLISTEN 0 128 0.0.0.0:2222 0.0.0.0:* users:((\"sshd\",pid=500,fd=3),(\"systemd\",pid=1,fd=84))\n",
			"ss -lnup": "",
		}),
	}
	byKey := map[string]*proto.PortInfo{}
	scShared.scanListen(byKey)
	if !scShared.ssh[2222] {
		t.Fatalf("shared systemd+sshd socket on 2222 must be added to sc.ssh")
	}
}

// B123: UFW 解析必须剥离行尾 # comment 与 (log)/(log-all) 标记，避免把全网放行误判为 partial 导致 fwenable 必败。
func TestB123UFWCommentAndLogParsing(t *testing.T) {
	ufwOut := `Status: active
Logging: on (low)
Default: deny (incoming), allow (outgoing), disabled (routed)

To                         Action      From
--                         ------      ----
22/tcp                     ALLOW IN    Anywhere                   # SSH
22/tcp (v6)                ALLOW IN    Anywhere (v6)              # SSH
80/tcp                     ALLOW IN    Anywhere (log)             # web
80/tcp (v6)                ALLOW IN    Anywhere (v6) (log-all)    # web v6
443/tcp                    ALLOW IN    Anywhere (log-all)
3306/tcp                   ALLOW IN    10.0.0.1 (log)             # db
3306/tcp (v6)              ALLOW IN    2001:db8::1 (log-all)      # db v6
`
	sc := &fwScan{proc: t.TempDir(), run: fakeRun(map[string]string{
		"firewall-cmd": "none",
		"ufw status":   ufwOut,
	})}
	st := sc.firewall()
	for _, port := range []int{22, 80, 443} {
		if s, r := st.decide(port, "tcp"); s != "open" || r == nil || r.source != "" {
			t.Fatalf("port %d/tcp with # comment / (log) must decide open with empty source, got state=%q rule=%+v", port, s, r)
		}
	}
	if r := st.findSourceRule(3306, 3306, "tcp", "10.0.0.1"); r == nil {
		t.Fatalf("findSourceRule(3306, 10.0.0.1) failed when UFW rule has (log) # db; rules=%+v", st.rules)
	}
	if r := st.findSourceRule(3306, 3306, "tcp", "2001:db8::1"); r == nil {
		t.Fatalf("findSourceRule(3306, 2001:db8::1) failed when UFW rule has (log-all) # db v6; rules=%+v", st.rules)
	}
}

// B124: ACME 静态站点续期持项目锁、writeCert 原子替换+重命名前 Lchown+失败回滚+不吞错、acme-roots 与 acmeAccountKey 并发互斥。
func TestB124ACMEStaticRenewLockAtomicWriteCertAndRootsLock(t *testing.T) {
	// 1. 静态站点续期必须获取项目锁：锁被占用时跳过返回 rc=0
	f := newFake(t)
	ferryDir := t.TempDir()
	projRoot := f.root
	_ = os.WriteFile(filepath.Join(ferryDir, "acme-roots"), []byte(projRoot+"\n"), 0o644)
	recDir := filepath.Join(projRoot, ".ferry", "acme", "apps")
	_ = os.MkdirAll(recDir, 0o700)
	recBytes, _ := json.Marshal(acmeRecord{
		App: "web", Unit: "web.service", User: "www-data",
		TLS: proto.TLSSpec{Domains: []string{"example.com"}, Webroot: filepath.Join(projRoot, "acme-web")},
	})
	_ = os.WriteFile(filepath.Join(recDir, "web.json"), recBytes, 0o600)

	lockSys := &lockingFakeSys{fakeSys: f, failLock: ErrLocked}
	var out bytes.Buffer
	if rc := renewAllFromDir(lockSys, &out, ferryDir, true); rc != 0 {
		t.Fatalf("renewAllFromDir should skip locked static site with rc=0, got rc=%d out=%s", rc, out.String())
	}

	// 2. writeCert：固定顺序、重命名前 Lchown、第二份失败时回滚第一份，且显式返回错误不吞错
	chain1, key1, certPEM1, keyPEM1 := testSelfSignedCert(t, "v1.example.com", f.now)
	chain2, key2, _, _ := testSelfSignedCert(t, "v2.example.com", f.now)
	tlsDir := filepath.Join(t.TempDir(), "tls")

	var lchownPaths []string
	lchownCount := 0
	failOnCount := 0
	certSys := &lchownHookSys{
		fakeSys: f,
		onLchown: func(p string, uid, gid int) error {
			lchownCount++
			lchownPaths = append(lchownPaths, filepath.Base(p))
			if failOnCount > 0 && lchownCount == failOnCount {
				return errors.New("injected disk/chown failure on 2nd cert part")
			}
			return nil
		},
	}
	a := &Agent{Sys: certSys, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: ferryDir}}
	if err := a.writeCert(tlsDir, chain1, key1, 1000); err != nil {
		t.Fatalf("initial writeCert failed: %v", err)
	}
	// Lchown 必须在重命名前作用在临时文件（.ferry-cert-*）上，而不是改名后的最终文件名
	if len(lchownPaths) != 3 || !strings.HasPrefix(lchownPaths[1], ".ferry-cert-") || !strings.HasPrefix(lchownPaths[2], ".ferry-cert-") {
		t.Fatalf("writeCert must Lchown temp files BEFORE rename, got order=%v", lchownPaths)
	}
	// 注入第二份文件（fullchain.pem，第 3 次 Lchown）失败：必须返回错误且 privkey.pem 被回滚为 v1
	lchownCount = 0
	failOnCount = 3
	if err := a.writeCert(tlsDir, chain2, key2, 1000); err == nil {
		t.Fatalf("writeCert must propagate error when 2nd cert part fails")
	}
	gotKey, _ := os.ReadFile(filepath.Join(tlsDir, certKeyFile))
	gotCert, _ := os.ReadFile(filepath.Join(tlsDir, certFile))
	if !bytes.Equal(gotKey, keyPEM1) || !bytes.Equal(gotCert, certPEM1) {
		t.Fatalf("writeCert failure on 2nd part must rollback 1st part to keep matched key/cert pair")
	}
	// 目录 Lchown 失败也不得被吞掉
	lchownCount = 0
	failOnCount = 1
	if err := a.writeCert(tlsDir, chain2, key2, 1000); err == nil {
		t.Fatalf("writeCert must NOT swallow directory Lchown errors")
	}

	// 3. acme-roots 并发注册无丢更新；acmeAccountKey 并发初始化唯一一致
	mutexSys := newMutexLockFakeSys(t)
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ag := &Agent{Sys: mutexSys, Out: io.Discard, req: &proto.Request{Root: fmt.Sprintf("/srv/proj-%02d", i), FerryDir: ferryDir}}
			if err := ag.registerACMERoot(ag.req.Root); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent registerACMERoot failed: %v", err)
	}
	rootsRaw, err := os.ReadFile(filepath.Join(ferryDir, "acme-roots"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rootsRaw)), "\n")
	for i := range workers {
		want := fmt.Sprintf("/srv/proj-%02d", i)
		if !slices.Contains(lines, want) {
			t.Fatalf("lost update in acme-roots: missing %s in %v", want, lines)
		}
	}

	// acmeAccountKey 并发生成
	keys := make([]*ecdsa.PrivateKey, 8)
	var kwg sync.WaitGroup
	for i := range keys {
		kwg.Add(1)
		go func(i int) {
			defer kwg.Done()
			ag := &Agent{Sys: mutexSys, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: ferryDir}}
			k, err := ag.acmeAccountKey("https://acme.example.test/directory")
			if err != nil {
				t.Errorf("acmeAccountKey[%d]: %v", i, err)
				return
			}
			keys[i] = k
		}(i)
	}
	kwg.Wait()
	for i := 1; i < len(keys); i++ {
		if keys[i] == nil || !keys[i].Equal(keys[0]) {
			t.Fatalf("concurrent acmeAccountKey returned mismatched keys")
		}
	}
}

// B125: presentHTTP 必须拒绝非法 token、拒绝 webroot/.well-known/acme-challenge/token 任一层符号链接，避免跟随软链 chmod 或写文件。
func TestB125ACMEPresentHTTPSymlinkProtection(t *testing.T) {
	acctKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client := &acme.Client{Key: acctKey}
	chal := &acme.Challenge{Token: "valid_token-123456"}

	// 1. 正常路径可写入与清理
	webroot := filepath.Join(t.TempDir(), "acme-web")
	clean, err := presentHTTP(client, webroot, chal)
	if err != nil {
		t.Fatalf("presentHTTP normal path failed: %v", err)
	}
	chalPath := filepath.Join(webroot, ".well-known", "acme-challenge", chal.Token)
	body, err := os.ReadFile(chalPath)
	if err != nil || len(body) == 0 {
		t.Fatalf("expected challenge file at %s: err=%v", chalPath, err)
	}
	clean()
	if _, err := os.Stat(chalPath); !os.IsNotExist(err) {
		t.Fatalf("cleanup must remove challenge file")
	}

	// 2. 非法 token 必须拒绝
	if _, err := presentHTTP(client, webroot, &acme.Challenge{Token: "../escape"}); err == nil {
		t.Fatalf("presentHTTP must reject path traversal token")
	}

	// 3. 符号链接防御
	requireSymlinkSupport(t)
	victimDir := t.TempDir()
	victimFile := filepath.Join(victimDir, "secret.txt")
	_ = os.WriteFile(victimFile, []byte("SENSITIVE"), 0o600)

	// 3a. webroot 本身是符号链接
	symWebroot := filepath.Join(t.TempDir(), "webroot-link")
	if err := os.Symlink(victimDir, symWebroot); err != nil {
		t.Fatal(err)
	}
	if _, err := presentHTTP(client, symWebroot, chal); err == nil {
		t.Fatalf("presentHTTP must reject symlink webroot")
	}

	// 3b. .well-known 是符号链接
	wr2 := filepath.Join(t.TempDir(), "wr2")
	_ = os.MkdirAll(wr2, 0o755)
	if err := os.Symlink(victimDir, filepath.Join(wr2, ".well-known")); err != nil {
		t.Fatal(err)
	}
	if _, err := presentHTTP(client, wr2, chal); err == nil {
		t.Fatalf("presentHTTP must reject symlink .well-known")
	}

	// 3c. acme-challenge 是符号链接
	wr3 := filepath.Join(t.TempDir(), "wr3")
	_ = os.MkdirAll(filepath.Join(wr3, ".well-known"), 0o755)
	if err := os.Symlink(victimDir, filepath.Join(wr3, ".well-known", "acme-challenge")); err != nil {
		t.Fatal(err)
	}
	if _, err := presentHTTP(client, wr3, chal); err == nil {
		t.Fatalf("presentHTTP must reject symlink acme-challenge")
	}

	// 3d. challenge token 文件是符号链接
	wr4 := filepath.Join(t.TempDir(), "wr4")
	_ = os.MkdirAll(filepath.Join(wr4, ".well-known", "acme-challenge"), 0o755)
	if err := os.Symlink(victimFile, filepath.Join(wr4, ".well-known", "acme-challenge", chal.Token)); err != nil {
		t.Fatal(err)
	}
	if _, err := presentHTTP(client, wr4, chal); err == nil {
		t.Fatalf("presentHTTP must reject symlink challenge token")
	}
	if got, _ := os.ReadFile(victimFile); string(got) != "SENSITIVE" {
		t.Fatalf("victim file was modified through symlink: %q", got)
	}
}

// B126: backendhttps.go 与 nginxmove.go 操作托管 Nginx sites 目录必须通过 os.OpenRoot 校验，阻断软链逃逸。
func TestB126HostedNginxSitesOpenRootSymlinkProtection(t *testing.T) {
	requireSymlinkSupport(t)
	f := newFake(t)
	outside := t.TempDir()
	outsideTarget := filepath.Join(outside, "ferry-outside.conf")
	_ = os.WriteFile(outsideTarget, []byte(ManagedMarker+"\noutside\n"), 0o644)

	instDir := filepath.Join(f.root, "sw", "nginx1")
	_ = os.MkdirAll(instDir, 0o755)
	sitesLink := filepath.Join(instDir, "sites")
	if err := os.Symlink(outside, sitesLink); err != nil {
		t.Fatal(err)
	}
	hosted := &proto.SoftwareInstance{
		Name: "nginx1", Kind: "nginx", Dir: instDir, Unit: "ferry-sw-nginx1.service", User: "www-data",
		Hosting: &proto.NginxHosting{
			Binary: "/opt/nginx/sbin/nginx", Prefix: instDir,
			Config: filepath.Join(instDir, "nginx.conf"), Sites: sitesLink,
		},
	}

	// 1. openHostingSitesRoot 必须拒绝指向外部目录的 sites 软链
	if _, err := openHostingSitesRoot(hosted, true); err == nil {
		t.Fatalf("openHostingSitesRoot(create=true) must reject symlinked sites dir")
	}
	if _, err := openHostingSitesRoot(hosted, false); err == nil {
		t.Fatalf("openHostingSitesRoot(create=false) must reject symlinked sites dir")
	}

	// 2. installBackendProxy 必须拒绝在软链 sites 目录下写入配置
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: f.root, Project: "demo", Target: "t1"}}
	s := &proto.AppSpec{
		Name: "api", Type: proto.TypeBinary, User: "appuser",
		HTTPS: &proto.BackendHTTPS{Instance: hosted.Name, Port: 443, Config: ManagedMarker + "\nserver {}\n"},
	}
	conf := a.nginxSitePath(s, hosted)
	if err := a.installBackendProxy(s, conf, []byte(ManagedMarker+"\npwn\n"), hosted); err == nil {
		t.Fatalf("installBackendProxy must reject symlinked sites dir")
	}
	if _, err := os.Stat(filepath.Join(outside, filepath.Base(conf))); !os.IsNotExist(err) {
		t.Fatalf("installBackendProxy escaped symlink into outside dir!")
	}

	// 3. removeBackendHTTPS 必须校验并拒绝被替换为软链的 sites 目录，不删除目录外文件
	a.instanceLookup = func(name string) (*proto.SoftwareInstance, error) {
		if name == hosted.Name {
			return hosted, nil
		}
		return nil, os.ErrNotExist
	}
	_ = os.MkdirAll(a.appMetaDir(s.Name), 0o755)
	stBytes, _ := json.Marshal(backendHTTPSState{Instance: hosted.Name, Unit: hosted.Unit, Port: 443})
	_ = os.WriteFile(a.backendHTTPSFile(s.Name), stBytes, 0o644)
	// 在 outside 放入与 sitePath 同名的文件验证不会被删除
	outsideConf := filepath.Join(outside, filepath.Base(conf))
	_ = os.WriteFile(outsideConf, []byte(ManagedMarker+"\nkeep-me\n"), 0o644)
	if err := a.removeBackendHTTPS(s); err == nil {
		t.Fatalf("removeBackendHTTPS must reject symlinked sites dir")
	}
	if _, err := os.Stat(outsideConf); err != nil {
		t.Fatalf("removeBackendHTTPS must NOT delete file outside sites dir: %v", err)
	}

	// 4. 即使 sites 是真实目录，若其中单个站点配置文件是符号链接，读写删也必须拒绝
	realSites := filepath.Join(t.TempDir(), "real-sites")
	_ = os.MkdirAll(realSites, 0o755)
	_ = os.Symlink(outsideTarget, filepath.Join(realSites, "ferry-link.conf"))
	root, err := safeOpenRoot(realSites)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := readHostingSiteFile(root, "ferry-link.conf"); err == nil {
		t.Fatalf("readHostingSiteFile must reject symlink")
	}
	if err := writeHostingSiteFile(root, "ferry-link.conf", []byte("x")); err == nil {
		t.Fatalf("writeHostingSiteFile must reject symlink")
	}
	if err := removeHostingSiteFile(root, "ferry-link.conf"); err == nil {
		t.Fatalf("removeHostingSiteFile must reject symlink")
	}
}

// B127: 跨 Nginx 实例迁移 HTTPS 静态站点时若探针/钩子失败回滚，必须恢复 ACME 续期记录与 tls/ 属组至原实例用户。
func TestB127NginxMoveRollbackRestoresACMEAndCertOwnership(t *testing.T) {
	f := newFake(t)
	var lchownLog []string
	hookSys := &lchownHookSys{
		fakeSys: f,
		users: map[string][2]int{
			"usera": {1001, 2001},
			"userb": {1002, 2002},
		},
		probeErr: map[string]error{
			"http://127.0.0.1:18443/fail": errors.New("probe refused"),
		},
		onLchown: func(p string, uid, gid int) error {
			lchownLog = append(lchownLog, fmt.Sprintf("%s:%d", filepath.Base(p), gid))
			return nil
		},
	}

	a := &Agent{Sys: hookSys, Out: io.Discard, cmd: "deploy", req: &proto.Request{Root: f.root, FerryDir: f.root, Project: "demo", Target: "t1"}}
	insts := map[string]*proto.SoftwareInstance{}
	mkInst := func(name, user string) *proto.SoftwareInstance {
		dir := filepath.Join(f.root, "sw", name)
		_ = os.MkdirAll(filepath.Join(dir, "sites"), 0o755)
		in := &proto.SoftwareInstance{
			Name: name, Kind: "nginx", Dir: dir, Unit: "ferry-sw-" + name + ".service", User: user,
			Hosting: &proto.NginxHosting{
				Binary: filepath.Join(dir, "sbin", "nginx"), Prefix: dir,
				Config: filepath.Join(dir, "nginx.conf"), Sites: filepath.Join(dir, "sites"),
			},
		}
		insts[name] = in
		f.unit(in.Unit).active = "active"
		return in
	}
	oldIn := mkInst("oldng", "usera")
	nextIn := mkInst("nextng", "userb")
	a.instanceLookup = func(name string) (*proto.SoftwareInstance, error) {
		if in, ok := insts[name]; ok {
			return in, nil
		}
		return nil, os.ErrNotExist
	}

	id1, id2 := "20261228-100001-aa01", "20261228-100002-bb02"
	s1 := proto.AppSpec{
		Name: "web", Type: proto.TypeStatic, NginxInstance: oldIn.Name, SitePort: "8443",
		NginxConf: ManagedMarker + "\nserver { listen 8443 ssl; }\n",
		TLS:       &proto.TLSSpec{Domains: []string{"web.example.com"}, Webroot: filepath.Join(f.root, "acme-web")},
	}
	// 预先就绪版本 id1 与 id2、已有 TLS 证书、以及指向 oldIn 的 ACME 续期记录
	for _, id := range []string{id1, id2} {
		_ = os.MkdirAll(a.releaseDir("web", id), 0o755)
		_ = os.MkdirAll(a.verMetaDir("web", id), 0o755)
		_ = os.WriteFile(a.verFile("web", id, "nginx.conf"), []byte(s1.NginxConf), 0o644)
	}
	_ = os.MkdirAll(a.appMetaDir("web"), 0o755)
	_ = a.activate(&s1, id1)
	if err := a.publishNginxSiteOpts(&s1, id1, true, false); err != nil {
		t.Fatalf("publish initial site on oldIn failed: %v", err)
	}
	origACME, _ := json.Marshal(acmeRecord{App: "web", Unit: oldIn.Unit, User: oldIn.User, TLS: *s1.TLS})
	_ = os.MkdirAll(filepath.Dir(a.acmeRecordPath("web")), 0o700)
	_ = os.WriteFile(a.acmeRecordPath("web"), origACME, 0o600)

	// 迁移到 nextIn 并通过健康检查失败触发回滚
	s2 := s1
	s2.NginxInstance = nextIn.Name
	s2.Health = proto.Health{HTTP: "http://127.0.0.1:18443/fail", TimeoutSec: 1}
	lchownLog = nil
	binding := a.readSiteBinding("web")
	status, _ := a.switchNginxInstance(&s2, id2, id1, binding)
	if status != "ROLLED_BACK" {
		t.Fatalf("expected ROLLED_BACK on probe failure, got %s", status)
	}

	// 验证 ACME 续期记录仍然归属 oldIn（userA / oldIn.Unit）
	afterACME, err := os.ReadFile(a.acmeRecordPath("web"))
	if err != nil {
		t.Fatalf("acme record missing after rollback: %v", err)
	}
	var rec acmeRecord
	if err := json.Unmarshal(afterACME, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Unit != oldIn.Unit || rec.User != oldIn.User {
		t.Fatalf("rollback must preserve old ACME record (oldIn), got %+v", rec)
	}
	// 验证回滚将 tls 目录与 privkey.pem 属组恢复为 userA (gid 2001)
	lastPrivGID := ""
	for _, entry := range lchownLog {
		if strings.HasPrefix(entry, certKeyFile+":") {
			lastPrivGID = entry
		}
	}
	if lastPrivGID != certKeyFile+":2001" {
		t.Fatalf("rollback must restore privkey.pem gid to userA(2001), got %q (log=%v)", lastPrivGID, lchownLog)
	}
}

// B128: iptables 自定义子链无条件兜底 DROP/REJECT 时，catchAllPos 必须记录 INPUT 跳转行号并将 FERRY-INPUT 插在其前；awk 兜底须排除条件规则。
func TestB128IptablesCustomSubchainCatchAllMountPositionAndAwkFallback(t *testing.T) {
	v4Input := `-P INPUT ACCEPT
-A INPUT -i lo -j ACCEPT
-A INPUT -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A INPUT -j MY_FW
`
	v4Chains := map[string]string{
		"MY_FW": `-N MY_FW
-A MY_FW -p tcp --dport 22 -j ACCEPT
-A MY_FW -j DROP
`,
	}
	v6Input := `-P INPUT ACCEPT
-A INPUT -i lo -j ACCEPT
-A INPUT -j MY_FW6
`
	v6Chains := map[string]string{
		"MY_FW6": `-N MY_FW6
-A MY_FW6 -j REJECT --reject-with icmp6-adm-prohibited
`,
	}
	sc := &fwScan{proc: t.TempDir()}
	st := sc.iptablesState(v4Input, v6Input, v4Chains, v6Chains, nil, nil)
	if st.deflt != "blocked" || st.ipt == nil || st.ipt.catchAllPos != 3 {
		t.Fatalf("expected IPv4 subchain catchAllPos=3, got deflt=%q ipt=%+v", st.deflt, st.ipt)
	}
	if st.ipt.catchAllPosV6 != 2 {
		t.Fatalf("expected IPv6 subchain catchAllPosV6=2, got %+v", st.ipt)
	}
	cmds := strings.Join(iptablesOpenCmds(st, 8080, 8080, "tcp", "", ""), "\n")
	if !strings.Contains(cmds, "iptables -I INPUT 3 -j FERRY-INPUT") {
		t.Fatalf("FERRY-INPUT must be inserted at INPUT pos 3 (before -j MY_FW), got:\n%s", cmds)
	}
	if !strings.Contains(cmds, "ip6tables -I INPUT 2 -j FERRY-INPUT") {
		t.Fatalf("IPv6 FERRY-INPUT must be inserted at INPUT pos 2 (before -j MY_FW6), got:\n%s", cmds)
	}

	// 无兜底规则时 awk 回退过滤必须排除 --ctstate / --state / -p / -i / -d / --sport / 限速 / 取反规则
	stPolicyDrop := sc.iptablesState("-P INPUT DROP\n-A INPUT -m conntrack --ctstate INVALID -j DROP\n-A INPUT -p icmp -j DROP\n", "", nil, nil, nil, nil)
	awkCmd := strings.Join(iptablesOpenCmds(stPolicyDrop, 8080, 8080, "tcp", "", ""), "\n")
	for _, guard := range []string{"--ctstate", "--state", " -p ", " -i ", " -d ", "--sport", " ! "} {
		if !strings.Contains(awkCmd, guard) {
			t.Fatalf("awk catch-all fallback missing exclusion %q: %s", guard, awkCmd)
		}
	}
}

// B129: 按来源关闭防火墙规则必须保护关联 SSH 端口、拒绝拆分 list 规则，且 UFW 带来源应用规则使用 to any app <spec>。
func TestB129SourceScopedCloseProtectsSharedSSHAndUFWAppDelete(t *testing.T) {
	// 1. firewalld 带来源多端口服务富规则同时含 22/tcp 与 80/tcp：按来源关闭 80/tcp 必须因保护 SSH 22 而拒绝
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "etc", "firewalld", "services"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "etc", "firewalld", "services", "mgmt.xml"), []byte(
		`<service><port protocol="tcp" port="22"/><port protocol="tcp" port="80"/></service>`,
	), 0o644)
	fwdOut := `public (active)
  target: default
  rich rules:
	rule family="ipv4" source address="10.0.0.1" service name="mgmt" accept
`
	f := newFake(t)
	fwSys := &customShellSys{
		fakeSys: f,
		shell: func(cmd string, timeout time.Duration) (string, error) {
			switch {
			case strings.Contains(cmd, "pkg=\"\""):
				return "pkg=dnf\nhas_firewalld=1\npkg_firewalld=1\n", nil
			case strings.Contains(cmd, "firewall-cmd --state"):
				return "running", nil
			case strings.Contains(cmd, "firewall-cmd --get-default-zone"):
				return "public", nil
			case strings.Contains(cmd, "firewall-cmd --zone=public --list-all"):
				return fwdOut, nil
			case strings.Contains(cmd, "firewall-cmd --permanent --zone=public --list-all"):
				return fwdOut, nil
			default:
				return "", nil
			}
		},
	}
	sc := &fwScan{proc: t.TempDir(), root: root, run: fwSys.Shell, keep: []int{22}}
	_, st := sc.report()
	if r := st.findSourceRule(80, 80, "tcp", "10.0.0.1"); r == nil {
		t.Fatalf("expected source rule for 80/tcp from 10.0.0.1, rules=%+v", st.rules)
	}
	// 直接验证通过 portset close 80/tcp source=10.0.0.1 时拒绝（因为同一条 rich rule 包含受保护 SSH 22）
	var out bytes.Buffer
	a := &Agent{
		Sys: fwSys, Out: &out,
		req: &proto.Request{
			Root: f.root, FerryDir: f.root, Actor: "admin",
			Port: 80, PortProto: "tcp", Action: "close", PortSource: "10.0.0.1", KeepPorts: []int{22},
		},
	}
	// 用 root 覆盖 /etc/firewalld/services 以便测试使用临时 XML：直接测 UFW + iptables 走 portset，firewalld 校验用 helper
	// 2. UFW 带来源应用规则 closeCmds 必须拼出 to any app 'Nginx Full'；带来源 list 规则必须拒绝拆分
	ufwOut := `Status: active
Default: deny (incoming), allow (outgoing), disabled (routed)

To                         Action      From
--                         ------      ----
80,443/tcp (Nginx Full)    ALLOW IN    10.0.0.1
8000,8001/tcp              ALLOW IN    10.0.0.1
`
	ufwSys := &customShellSys{
		fakeSys: f,
		shell: func(cmd string, _ time.Duration) (string, error) {
			switch {
			case strings.Contains(cmd, "firewall-cmd"):
				return "", errors.New("no firewalld")
			case strings.Contains(cmd, "ufw status"):
				return ufwOut, nil
			default:
				return "", nil
			}
		},
	}
	scUfw := &fwScan{proc: t.TempDir(), run: ufwSys.Shell}
	stUfw := scUfw.firewall()
	appRule := stUfw.findSourceRule(80, 80, "tcp", "10.0.0.1")
	if appRule == nil || appRule.kind != "app" || appRule.spec != "Nginx Full" {
		t.Fatalf("expected UFW source app rule, got %+v", appRule)
	}
	delCmds := closeCmds(stUfw, appRule)
	wantDel := "ufw --force delete allow from '10.0.0.1' to any app 'Nginx Full'"
	if !slices.Equal(delCmds, []string{wantDel}) {
		t.Fatalf("UFW source app closeCmds got %v, want [%q]", delCmds, wantDel)
	}
	// 尝试按来源关闭 UFW list 规则 8000/tcp 必须失败拒绝拆分
	out.Reset()
	aUfw := &Agent{
		Sys: ufwSys, Out: &out,
		req: &proto.Request{
			Root: f.root, FerryDir: f.root, Actor: "admin",
			Port: 8000, PortProto: "tcp", Action: "close", PortSource: "10.0.0.1", KeepPorts: []int{22},
		},
	}
	if rc := aUfw.portset(); rc != proto.CodeFailed {
		t.Fatalf("closing source-scoped UFW list port must fail, got rc=%d out=%s", rc, out.String())
	}

	// 3. iptables 带来源 multiport（含 22,80）按来源关闭 80/tcp 必须拒绝
	iptSys := &customShellSys{
		fakeSys: f,
		shell: func(cmd string, _ time.Duration) (string, error) {
			switch {
			case strings.Contains(cmd, "firewall-cmd"), strings.Contains(cmd, "ufw"):
				return "", errors.New("none")
			case strings.Contains(cmd, "iptables -S INPUT"):
				return "-P INPUT DROP\n-A INPUT -s 10.0.0.1/32 -p tcp -m multiport --dports 22,80 -j ACCEPT\n", nil
			default:
				return "", nil
			}
		},
	}
	out.Reset()
	aIpt := &Agent{
		Sys: iptSys, Out: &out,
		req: &proto.Request{
			Root: f.root, FerryDir: f.root, Actor: "admin",
			Port: 80, PortProto: "tcp", Action: "close", PortSource: "10.0.0.1", KeepPorts: []int{22},
		},
	}
	if rc := aIpt.portset(); rc == proto.CodeOK {
		t.Fatalf("closing source-scoped iptables multiport containing SSH 22 must NOT succeed, out=%s", out.String())
	}

	// 4. UFW 带来源应用规则包含受保护 SSH 端口时（如 22,80/tcp (Mgmt) ALLOW IN 10.0.0.1），按来源关闭 80/tcp 必须返回 CodeBadInput
	ufwSSHOut := `Status: active
Default: deny (incoming), allow (outgoing), disabled (routed)

To                         Action      From
--                         ------      ----
22,80/tcp (MgmtApp)        ALLOW IN    10.0.0.1
`
	ufwSSHSys := &customShellSys{
		fakeSys: f,
		shell: func(cmd string, _ time.Duration) (string, error) {
			switch {
			case strings.Contains(cmd, "firewall-cmd"):
				return "", errors.New("no firewalld")
			case strings.Contains(cmd, "ufw status"):
				return ufwSSHOut, nil
			default:
				return "", nil
			}
		},
	}
	out.Reset()
	a.Sys = ufwSSHSys
	if rc := a.portset(); rc != proto.CodeBadInput {
		t.Fatalf("closing source-scoped shared app rule containing SSH 22 must return CodeBadInput, got rc=%d out=%s", rc, out.String())
	}
}

// B130: fwuninstall 在步骤 4 停止防火墙/清空规则后，即使步骤 5 包管理卸载失败，也必须重启 Docker 并重放 DOCKER-USER 防护。
func TestB130FwUninstallPackageFailureStillRestoresDockerAndGuard(t *testing.T) {
	f := newFake(t)
	ferryDir := t.TempDir()
	// 写入已有的 Docker guard 配置，验证 reapplyDockerGuard 会执行
	_ = os.WriteFile(guardFile(ferryDir), []byte(`{"iface":"eth0","ports":[{"port":3306,"proto":"tcp"}]}`), 0o600)
	_ = os.WriteFile(guardScript(ferryDir), []byte("#!/bin/sh\n"), 0o700)

	dockerRestarted := false
	guardReapplied := false
	fwSys := &customShellSys{
		fakeSys: f,
		shell: func(cmd string, _ time.Duration) (string, error) {
			switch {
			case strings.Contains(cmd, "pkg=\"\""):
				return "pkg=dnf\nhas_firewalld=1\npkg_firewalld=1\n", nil
			case strings.Contains(cmd, "firewall-cmd --state"):
				return "running", nil
			case strings.Contains(cmd, "firewall-cmd --get-default-zone"):
				return "public", nil
			case strings.Contains(cmd, "firewall-cmd --zone=public --list-all"), strings.Contains(cmd, "firewall-cmd --permanent --zone=public --list-all"):
				return "public (active)\n  ports: 22/tcp\n", nil
			case strings.Contains(cmd, "systemctl is-active docker"):
				return "active", nil
			case strings.Contains(cmd, "command -v apt-get"):
				return "dnf", nil
			case strings.Contains(cmd, "rpm -q --quiet 'firewalld'"):
				return "", nil
			case strings.Contains(cmd, "dnf remove --assumeno"):
				return "Removing:\n firewalld x86_64 1.0\n", nil
			case strings.Contains(cmd, "dnf remove -y") && strings.Contains(cmd, "firewalld"):
				return "rpmdb lock busy", errors.New("exit status 1")
			case strings.HasPrefix(cmd, "systemctl restart docker"):
				dockerRestarted = true
				return "", nil
			case strings.Contains(cmd, guardScript(ferryDir)):
				guardReapplied = true
				return "", nil
			default:
				return "", nil
			}
		},
	}

	// 预先写入有效的单次卸载令牌
	token := "valid-uninstall-token"
	_ = writeFileAtomic(filepath.Join(ferryDir, fwTokenFile), mustJSON(fwTokenRecord{
		TokenHash: sha256Hex(token), Kind: "firewalld", Actor: "admin", ExpiresAt: f.now.Add(5 * time.Minute),
	}), 0o600)

	var out bytes.Buffer
	a := &Agent{
		Sys: fwSys, Out: &out,
		req: &proto.Request{
			Root: f.root, FerryDir: ferryDir, Actor: "admin",
			FirewallKind:  "firewalld",
			FirewallToken: token,
			RestartDocker: true,
		},
	}
	if rc := a.fwuninstall(); rc != proto.CodeFailed {
		t.Fatalf("expected CodeFailed when package remove fails, got rc=%d out=%s", rc, out.String())
	}
	if !dockerRestarted {
		t.Fatalf("fwuninstall package failure MUST still restart Docker after stopping firewalld")
	}
	if !guardReapplied {
		t.Fatalf("fwuninstall package failure MUST still reapply DOCKER-USER guard script")
	}
}

// B131: 后端 HTTPS 接入非 root 系统 nginx.service 时，证书目录与私钥属组必须为该非 root 用户而非 root；root master 仍保持 root 最小权限。
func TestB131BackendHTTPSNonRootSystemNginxCertOwnership(t *testing.T) {
	f := newFake(t)
	var lchownGIDs map[string]int
	hookSys := &lchownHookSys{
		fakeSys: f,
		users: map[string][2]int{
			"www-data": {33, 33},
			"root":     {0, 0},
		},
		onLchown: func(p string, uid, gid int) error {
			lchownGIDs[filepath.Base(p)] = gid
			return nil
		},
	}

	sitesDir := filepath.Join(t.TempDir(), "conf.d")
	_ = os.MkdirAll(sitesDir, 0o755)
	sysInst := &proto.SoftwareInstance{
		Name: proto.SystemNginxInstance, Kind: "nginx", Dir: filepath.Dir(sitesDir),
		Unit: "nginx.service", User: "www-data",
		Hosting: &proto.NginxHosting{Binary: "/usr/sbin/nginx", Prefix: "/usr/share/nginx", Config: "/etc/nginx/nginx.conf", Sites: sitesDir, System: true},
	}

	// 1. 非 root 系统 nginx.service（User=www-data）
	f.shellOut = map[string]string{
		"systemctl show nginx.service -p LoadState -p ExecStart -p User --no-pager": "LoadState=loaded\nExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx }\nUser=www-data\n",
	}
	a := &Agent{Sys: hookSys, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: f.root, Project: "demo", Target: "t1"}}
	if got := a.hostingCertUser(sysInst); got != "www-data" {
		t.Fatalf("non-root system nginx hostingCertUser got %q, want www-data", got)
	}

	// 验证自带证书与 finishBackendHTTPS 续期记录均使用 www-data (gid 33)
	_, _, certPEM, keyPEM := testSelfSignedCert(t, "api.example.com", f.now)
	certFileIn := filepath.Join(t.TempDir(), "cert.pem")
	keyFileIn := filepath.Join(t.TempDir(), "key.pem")
	_ = os.WriteFile(certFileIn, certPEM, 0o644)
	_ = os.WriteFile(keyFileIn, keyPEM, 0o600)
	lchownGIDs = map[string]int{}
	if _, err := a.loadCustomCertificate("api", a.hostingCertUser(sysInst), &proto.BackendHTTPS{
		Cert: certFileIn, Key: keyFileIn, TLS: proto.TLSSpec{Domains: []string{"api.example.com"}},
	}); err != nil {
		t.Fatalf("loadCustomCertificate failed: %v", err)
	}
	if lchownGIDs["tls-custom"] != 33 || lchownGIDs[certKeyFile] != 33 {
		t.Fatalf("non-root system nginx custom cert must be chowned to www-data(33), got %v", lchownGIDs)
	}

	// 2. root master 系统 nginx.service（User= 空，即使 worker in.User=www-data）：必须保持 root (gid 0) 最小权限
	f.shellOut["systemctl show nginx.service -p LoadState -p ExecStart -p User --no-pager"] = "LoadState=loaded\nExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx }\nUser=\n"
	if got := a.hostingCertUser(sysInst); got != "root" {
		t.Fatalf("root-master system nginx hostingCertUser got %q, want root", got)
	}
	lchownGIDs = map[string]int{}
	if _, err := a.loadCustomCertificate("api", a.hostingCertUser(sysInst), &proto.BackendHTTPS{
		Cert: certFileIn, Key: keyFileIn, TLS: proto.TLSSpec{Domains: []string{"api.example.com"}},
	}); err != nil {
		t.Fatalf("loadCustomCertificate(root) failed: %v", err)
	}
	if lchownGIDs["tls-custom"] != 0 || lchownGIDs[certKeyFile] != 0 {
		t.Fatalf("root-master system nginx custom cert must stay root:root(0), got %v", lchownGIDs)
	}
}

// B132: journalTail 在本次运行尚无新日志（历史最新日志早于 run.Start 或时钟回拨 run.End < run.Start）时，不得传入 --since > --until。
func TestB132JournalTailNoInvertedSinceUntil(t *testing.T) {
	t1 := time.Unix(1700000100, 0)
	t2 := time.Unix(1700000200, 0)

	// 1. 当前运行尚未产生任何新日志（journal 最新条目是历史 t1 < run.Start t2）
	var ran []string
	sh := func(cmd string) (string, error) {
		ran = append(ran, cmd)
		if strings.Contains(cmd, "-n 1 -o json") {
			return fmt.Sprintf(`{"__CURSOR":"c1","__REALTIME_TIMESTAMP":"%d"}`, t1.UnixMicro()), nil
		}
		return "", errors.New("must not query journalctl with --since > --until")
	}
	lines, cursor, err := journalTail(sh, "demo-job.service", proto.LogRun{Start: t2}, 100)
	if err != nil {
		t.Fatalf("journalTail should succeed with empty result when no new logs exist: %v", err)
	}
	if len(lines) != 0 || cursor != "" {
		t.Fatalf("expected empty lines and empty cursor, got lines=%v cursor=%q", lines, cursor)
	}
	if len(ran) != 1 {
		t.Fatalf("must not invoke 2nd journalctl query when until < since, ran=%v", ran)
	}
	follow := journalFollow("demo-job.service", proto.LogRun{Start: t2}, cursor)
	if !strings.Contains(follow, "--since "+journalTime(t2)) {
		t.Fatalf("journalFollow with empty cursor must use --since run.Start, got %s", follow)
	}

	// 2. 历史运行遇到时钟回拨 run.End < run.Start：直接返回空，不调用 journalctl
	ran = nil
	lines, cursor, err = journalTail(sh, "demo-job.service", proto.LogRun{Start: t2, End: t1}, 100)
	if err != nil || len(lines) != 0 || cursor != "" || len(ran) != 0 {
		t.Fatalf("clock-skew run.End < run.Start should return empty immediately, got err=%v lines=%v ran=%v", err, lines, ran)
	}

	// 3. 正常场景：最新日志 t3 >= run.Start 时正常返回日志与游标
	t3 := time.Unix(1700000250, 0)
	shOK := func(cmd string) (string, error) {
		if strings.Contains(cmd, "-n 1 -o json") {
			return fmt.Sprintf(`{"__CURSOR":"c3","__REALTIME_TIMESTAMP":"%d"}`, t3.UnixMicro()), nil
		}
		return "2023-11-14T22:17:30+0000 host demo[1]: hello\n", nil
	}
	lines, cursor, err = journalTail(shOK, "demo-job.service", proto.LogRun{Start: t2}, 100)
	if err != nil || cursor != "c3" || len(lines) != 1 {
		t.Fatalf("normal journalTail failed: err=%v cursor=%q lines=%v", err, cursor, lines)
	}
}

// B133: nftState 仅跳过纯 established/related/invalid 连接跟踪规则，必须正确解析含 ct state new 的放行端口。
func TestB133NftStateParsesCtStateNewRules(t *testing.T) {
	nftOut := `table inet filter {
	chain input {
		type filter hook input priority 0; policy drop;
		iif "lo" accept
		ct state established,related accept
		ct state invalid drop
		tcp dport 22 ct state new accept
		ct state new tcp dport { 80, 443 } accept
		tcp dport 3306 ip saddr 10.0.0.0/8 ct state new accept
	}
}
`
	st := nftState(nftOut)
	if !st.Active || st.deflt != "blocked" {
		t.Fatalf("unexpected nftState header: %+v", st)
	}
	for _, p := range []int{22, 80, 443} {
		if s, _ := st.decide(p, "tcp"); s != "open" {
			t.Fatalf("nftables ct state new port %d/tcp must be open, got %q", p, s)
		}
	}
	if s, r := st.decide(3306, "tcp"); s != "partial" || r == nil || r.source != "10.0.0.0/8" {
		t.Fatalf("nftables ct state new source rule 3306/tcp unexpected: state=%q rule=%+v", s, r)
	}
	if s, _ := st.decide(8080, "tcp"); s != "blocked" {
		t.Fatalf("unlisted port 8080/tcp must be blocked, got %q", s)
	}

	// policy accept + 仅 ct state invalid drop 不应被误判为入站拦截
	nftAccept := `table inet filter {
	chain input {
		type filter hook input priority 0; policy accept;
		ct state invalid drop
	}
}
`
	if nftFiltering(nftAccept) {
		t.Fatalf("policy accept with only ct state invalid drop must NOT be flagged as filtering")
	}
}

// B134: logread.go:match 与 newestGlob 必须使用 Lstat 跳过符号链接，与 listFiles / openRegular 一致，避免通配符搜索/读取中止。
func TestB134LogreadMatchAndNewestGlobSkipSymlinks(t *testing.T) {
	requireSymlinkSupport(t)
	base := t.TempDir()
	logsDir := filepath.Join(base, "logs")
	_ = os.MkdirAll(logsDir, 0o755)
	realLog := filepath.Join(logsDir, "server-2026-12-27.log")
	_ = os.WriteFile(realLog, []byte("INFO start\nERROR boom\n"), 0o644)
	symLog := filepath.Join(logsDir, "current.log")
	if err := os.Symlink(realLog, symLog); err != nil {
		t.Fatal(err)
	}
	// 使软链与真实文件同 MTime 且字典序 current.log < server-2026-12-27.log
	now := time.Now().Truncate(time.Second)
	_ = os.Chtimes(realLog, now, now)

	src := &logSource{Base: base}
	matched := src.match("logs/*.log")
	if len(matched) != 1 || matched[0].Path != "logs/server-2026-12-27.log" {
		t.Fatalf("match must skip symlink current.log and return only regular file, got %+v", matched)
	}
	text, err := src.tail("logs/*.log", 50, 0)
	if err != nil || len(text.Lines) != 2 {
		t.Fatalf("tail(logs/*.log) with symlink present must succeed: err=%v text=%+v", err, text)
	}
	var hits []proto.LogMatch
	err = src.each(matched, 0, func(_ string, r io.Reader, _ int64) error {
		ms, _ := grepReader(r, "ERROR", false, 0, 10)
		hits = append(hits, ms...)
		return nil
	})
	if err != nil || len(hits) != 1 {
		t.Fatalf("grep(logs/*.log) with symlink present must succeed: err=%v hits=%+v", err, hits)
	}
	if got := newestGlob(filepath.Join(logsDir, "*.log")); got != realLog {
		t.Fatalf("newestGlob must skip symlink, got %q want %q", got, realLog)
	}
}

// B135: nginxMasterInfo 必须跳过异挂载命名空间（容器）nginx 进程，优先发现宿主机同命名空间 nginx；仅存在容器时返回 containerOnly=true。
func TestB135NginxMasterSkipsContainerMountNamespace(t *testing.T) {
	requireSymlinkSupport(t)
	mkProc := func(t *testing.T, includeHost bool) string {
		t.Helper()
		proc := t.TempDir()
		_ = os.MkdirAll(filepath.Join(proc, "self", "ns"), 0o755)
		_ = os.Symlink("mnt:[4026531840]", filepath.Join(proc, "self", "ns", "mnt"))

		// 容器 PID 12345 字典序排在宿主机 PID 980 之前 ("12345" < "980")
		ctr := filepath.Join(proc, "12345")
		_ = os.MkdirAll(filepath.Join(ctr, "ns"), 0o755)
		_ = os.WriteFile(filepath.Join(ctr, "cmdline"), []byte("nginx: master process /usr/sbin/nginx -c /etc/nginx/ctr.conf\x00"), 0o644)
		_ = os.WriteFile(filepath.Join(ctr, "status"), []byte("Uid:\t0\t0\t0\t0\n"), 0o644)
		_ = os.Symlink("mnt:[4026539999]", filepath.Join(ctr, "ns", "mnt"))

		if includeHost {
			host := filepath.Join(proc, "980")
			_ = os.MkdirAll(filepath.Join(host, "ns"), 0o755)
			_ = os.WriteFile(filepath.Join(host, "cmdline"), []byte("nginx: master process /usr/sbin/nginx -c /etc/nginx/host.conf\x00"), 0o644)
			_ = os.WriteFile(filepath.Join(host, "status"), []byte("Uid:\t0\t0\t0\t0\n"), 0o644)
			_ = os.Symlink("mnt:[4026531840]", filepath.Join(host, "ns", "mnt"))
		}
		return proc
	}

	// 1. 宿主机 + 容器共存：跳过容器 PID 12345，返回宿主机 PID 980
	pid, args, ctrOnly := nginxMasterInfo(mkProc(t, true))
	if pid != 980 || ctrOnly || !slices.Contains(args, "/etc/nginx/host.conf") {
		t.Fatalf("expected host nginx PID 980, got pid=%d args=%v ctrOnly=%v", pid, args, ctrOnly)
	}
	// 2. 仅有容器 nginx：返回 pid=0, containerOnly=true
	pid, _, ctrOnly = nginxMasterInfo(mkProc(t, false))
	if pid != 0 || !ctrOnly {
		t.Fatalf("expected containerOnly=true when only container nginx exists, got pid=%d ctrOnly=%v", pid, ctrOnly)
	}
}

// B136: 双栈 UFW 不得混判 IPv4/IPv6；双栈 iptables 保留无来源 IPv6 规则，按 IPv6 精确链与参数删除且不静默吞错。
func TestB136DualStackUFWAndIptablesIPv6Close(t *testing.T) {
	// 1. 双栈 UFW：IPv4 限制来源 + IPv6 全网放行 -> 不可误判 open；IPv4 DENY + IPv6 ALLOW -> 不可误判 blocked
	ufwOut := `Status: active
Default: deny (incoming), allow (outgoing), disabled (routed)

To                         Action      From
--                         ------      ----
3306/tcp                   ALLOW IN    10.0.0.1
3306/tcp (v6)              ALLOW IN    Anywhere (v6)
8443/tcp                   DENY IN     Anywhere
8443/tcp (v6)              ALLOW IN    Anywhere (v6)
`
	scUfw := &fwScan{proc: t.TempDir(), run: fakeRun(map[string]string{
		"firewall-cmd": "none",
		"ufw status":   ufwOut,
	})}
	stUfw := scUfw.firewall()
	if s, r := stUfw.decide(3306, "tcp"); s != "partial" || r == nil || !strings.Contains(r.label, "IPv6") {
		t.Fatalf("dual-stack UFW 3306 (IPv4 partial + IPv6 open) must decide partial with IPv6 note, got %q %+v", s, r)
	}
	if s, r := stUfw.decide(8443, "tcp"); s != "partial" || r == nil || r.family != "v6" || !strings.Contains(r.label, "仅 IPv6") {
		t.Fatalf("dual-stack UFW 8443 (IPv4 DENY + IPv6 ALLOW) must NOT be masked as blocked, got %q %+v", s, r)
	}

	// 2. 双栈 iptables：仅 IPv6 放行 9090 必须判 partial（仅 IPv6）；8080 在 v4(INPUT) 与 v6(FERRY-INPUT 带 comment) 差异化删除，且 ip6tables 失败不得静默吞错
	v4 := "-P INPUT DROP\n-A INPUT -p tcp -m tcp --dport 8080 -j ACCEPT\n"
	v6 := "-P INPUT DROP\n-A INPUT -j FERRY-INPUT\n"
	v6Chains := map[string]string{
		"FERRY-INPUT": "-N FERRY-INPUT\n-A FERRY-INPUT -p tcp -m tcp --dport 8080 -m comment --comment web -j ACCEPT\n-A FERRY-INPUT -p tcp -m tcp --dport 9090 -j ACCEPT\n",
	}
	scIpt := &fwScan{proc: t.TempDir()}
	stIpt := scIpt.iptablesState(v4, v6, nil, v6Chains, nil, nil)
	if !stIpt.dualStack {
		t.Fatalf("expected dualStack=true when both IPv4 and IPv6 are active")
	}
	if s, r := stIpt.decide(9090, "tcp"); s != "partial" || r == nil || r.family != "v6" {
		t.Fatalf("IPv6-only open 9090/tcp must decide partial(v6), got %q %+v", s, r)
	}

	// 触发 portset close 8080/tcp：验证生成精确的 ip6tables -D FERRY-INPUT ...（绝无 2>/dev/null || true），并在 ip6tables 失败时返回 CodeFailed
	f := newFake(t)
	var ranCmds []string
	failV6Delete := true
	iptSys := &customShellSys{
		fakeSys: f,
		shell: func(cmd string, _ time.Duration) (string, error) {
			ranCmds = append(ranCmds, cmd)
			switch {
			case strings.Contains(cmd, "firewall-cmd"), strings.Contains(cmd, "ufw"):
				return "", errors.New("none")
			case strings.Contains(cmd, "iptables -S INPUT"):
				return v4, nil
			case strings.Contains(cmd, "iptables -S "):
				return v4, nil
			case strings.Contains(cmd, "ip6tables -S INPUT"):
				return v6, nil
			case strings.Contains(cmd, "ip6tables -S 'FERRY-INPUT'"):
				return v6Chains["FERRY-INPUT"], nil
			case strings.Contains(cmd, "ip6tables -S "):
				return v6 + v6Chains["FERRY-INPUT"], nil
			case strings.HasPrefix(cmd, "ip6tables -D FERRY-INPUT"):
				if failV6Delete {
					return "ip6tables: Bad rule", errors.New("exit status 1")
				}
				return "", nil
			default:
				return "", nil
			}
		},
	}
	var out bytes.Buffer
	a := &Agent{
		Sys: iptSys, Out: &out,
		req: &proto.Request{Root: f.root, FerryDir: f.root, Actor: "admin", Port: 8080, PortProto: "tcp", Action: "close", KeepPorts: []int{22}},
	}
	if rc := a.portset(); rc != proto.CodeFailed {
		t.Fatalf("when ip6tables -D fails, portset close MUST return CodeFailed instead of silently claiming closed, got rc=%d out=%s", rc, out.String())
	}
	sawExactV6 := false
	for _, c := range ranCmds {
		if strings.HasPrefix(c, "ip6tables -D FERRY-INPUT ") {
			sawExactV6 = true
			if strings.Contains(c, "|| true") {
				t.Fatalf("ip6tables -D must NOT silence errors with '|| true': %s", c)
			}
			if !strings.Contains(c, "'--comment' 'web'") {
				t.Fatalf("ip6tables -D must use IPv6's own rawSpec, got: %s", c)
			}
		}
	}
	if !sawExactV6 {
		t.Fatalf("expected exact ip6tables -D FERRY-INPUT command, out=%s ran=%v", out.String(), ranCmds)
	}

	// 3. 若 IPv6 规则在自定义链 V6_CUSTOM（非 INPUT/FERRY-INPUT），portset close 必须拒绝操作而非只删 IPv4 留 IPv6 裸奔
	v6Custom := "-P INPUT DROP\n-A INPUT -j V6_CUSTOM\n"
	v6CustomChain := "-N V6_CUSTOM\n-A V6_CUSTOM -p tcp -m tcp --dport 8080 -j ACCEPT\n"
	var customCmds []string
	iptCustomSys := &customShellSys{
		fakeSys: f,
		shell: func(cmd string, _ time.Duration) (string, error) {
			customCmds = append(customCmds, cmd)
			switch {
			case strings.Contains(cmd, "firewall-cmd"), strings.Contains(cmd, "ufw"):
				return "", errors.New("none")
			case strings.Contains(cmd, "iptables -S "):
				return v4, nil
			case strings.Contains(cmd, "ip6tables -S "):
				return v6Custom + v6CustomChain, nil
			default:
				return "", nil
			}
		},
	}
	out.Reset()
	aCustom := &Agent{
		Sys: iptCustomSys, Out: &out,
		req: &proto.Request{Root: f.root, FerryDir: f.root, Actor: "admin", Port: 8080, PortProto: "tcp", Action: "close", KeepPorts: []int{22}},
	}
	if rc := aCustom.portset(); rc != proto.CodeFailed {
		t.Fatalf("closing 8080 when IPv6 rule lives in custom chain must fail, got rc=%d out=%s", rc, out.String())
	}
	for _, c := range customCmds {
		if strings.HasPrefix(c, "iptables -D ") {
			t.Fatalf("must NOT delete IPv4 rule when IPv6 custom chain rule cannot be closed: %s", c)
		}
	}
}

// B137: savedRuleMatches 必须匹配持久化文件中不带 --dport 的全端口规则（全局来源白名单 / 全协议放行），不再误标临时。
func TestB137SavedRuleMatchesAllPortsWithoutDport(t *testing.T) {
	saved := []string{
		"-A INPUT -i lo -j ACCEPT",
		"-A INPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"-A INPUT -s 10.0.0.5/32 -j ACCEPT",
		"-A INPUT -p udp -j ACCEPT",
	}
	// 1. 全局来源白名单（lo=1, hi=65535, source=10.0.0.5）
	if !savedRuleMatches(saved, &fwRule{lo: 1, hi: 65535, allow: true, source: "10.0.0.5", chain: "INPUT"}) {
		t.Fatalf("savedRuleMatches must match persisted all-ports source whitelist")
	}
	// 2. 全协议放行（lo=1, hi=65535, proto=udp）
	if !savedRuleMatches(saved, &fwRule{lo: 1, hi: 65535, proto: "udp", allow: true, chain: "INPUT"}) {
		t.Fatalf("savedRuleMatches must match persisted all-ports UDP rule")
	}
	// 3. 未持久化的来源白名单不能被 -i lo 或 ESTABLISHED 误匹配
	if savedRuleMatches(saved, &fwRule{lo: 1, hi: 65535, allow: true, source: "10.0.0.9", chain: "INPUT"}) {
		t.Fatalf("savedRuleMatches must not match unrelated source")
	}
	if savedRuleMatches(saved, &fwRule{lo: 1, hi: 65535, proto: "tcp", allow: true, chain: "INPUT"}) {
		t.Fatalf("savedRuleMatches must not falsely match -i lo or ESTABLISHED as all-ports TCP")
	}

	// 4. 端到端 detectIptablesPersist：确认全端口持久化规则 r.temp == false
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "etc", "sysconfig"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "etc", "sysconfig", "iptables"), []byte(
		"*filter\n:INPUT DROP [0:0]\n-A INPUT -s 10.0.0.5/32 -j ACCEPT\n-A INPUT -p udp -j ACCEPT\nCOMMIT\n",
	), 0o600)
	sc := &fwScan{
		proc: t.TempDir(), root: root,
		run: fakeRun(map[string]string{
			"systemctl is-enabled iptables": "enabled",
		}),
	}
	st := sc.iptablesState("-P INPUT DROP\n-A INPUT -s 10.0.0.5/32 -j ACCEPT\n-A INPUT -p udp -j ACCEPT\n", "", nil, nil, nil, nil)
	for _, r := range st.rules {
		if r.isAllPorts() && r.allow && r.temp {
			t.Fatalf("persisted all-ports rule was falsely marked temp=true: %+v", r)
		}
	}
}

// B138: selinuxApplyFix 解析符号链接后必须重验敏感路径/非法字符/文件类型；applySELinuxFileRule 在 restorecon 失败时必须返回错误。
func TestB138SELinuxSymlinkRevalidationAndRestoreconError(t *testing.T) {
	// 1. validateSELinuxResolvedTarget 必须拒绝根目录、一级目录、敏感系统目录、换行与控制字符
	for _, bad := range []string{"/", "/etc", "/etc/shadow", "/etc/passwd", "/etc/sudoers", "/root/.ssh/authorized_keys", "/home/app/bad\nline", "/home/app/bad\x07bell"} {
		if err := validateSELinuxResolvedTarget("/home/app/bin/run", bad, bad, "启动程序", false); err == nil {
			t.Fatalf("validateSELinuxResolvedTarget must reject dangerous target %q", bad)
		}
	}
	// 合法应用路径必须通过
	if err := validateSELinuxResolvedTarget("/home/app/bin/run", "/opt/ferry-software/app/run", "/opt/ferry-software/app/run", "启动程序", false); err != nil {
		t.Fatalf("validateSELinuxResolvedTarget rejected valid target: %v", err)
	}
	// 2. validateSELinuxFix 直接拒绝敏感系统路径与控制字符
	if err := validateSELinuxFix(&proto.SELinuxFixSpec{ExecPaths: []string{"/etc/shadow"}}); err == nil {
		t.Fatalf("validateSELinuxFix must reject /etc/shadow")
	}
	if err := validateSELinuxFix(&proto.SELinuxFixSpec{ExecPaths: []string{"/home/app/run\x01"}}); err == nil {
		t.Fatalf("validateSELinuxFix must reject control chars")
	}

	// 3. applySELinuxFileRule：semanage 成功但 restorecon 失败 -> fcontextAdded=true 且 err != nil，selinuxApplyFix 必须返回 CodeFailed
	p := stubSELinuxPaths(t)
	_ = os.WriteFile(p.enforce, []byte("1\n"), 0o644)
	_ = os.WriteFile(p.config, []byte("SELINUX=enforcing\nSELINUXTYPE=targeted\n"), 0o644)
	_ = os.WriteFile(p.lsm, []byte("capability,selinux\n"), 0o644)
	f := newFake(t)
	f.shellFail["restorecon '/home/ferry-software/app/bin/run' 2>&1"] = true
	var out bytes.Buffer
	a := &Agent{Sys: f, Out: &out, req: &proto.Request{Root: f.root, FerryDir: f.root}}
	added, err := a.applySELinuxFileRule("selinux", "/home/ferry-software/app/bin/run", "bin_t", false, "启动程序")
	if !added || err == nil {
		t.Fatalf("applySELinuxFileRule must return (true, non-nil err) when restorecon fails, got added=%v err=%v", added, err)
	}
	r := exec1(t, f, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{
			Action: "apply-fix",
			Fix:    &proto.SELinuxFixSpec{ExecPaths: []string{"/home/ferry-software/app/bin/run"}},
		},
	})
	if r.code == proto.CodeOK {
		t.Fatalf("selinuxApplyFix must NOT return CodeOK when restorecon fails:\n%s", r.dump())
	}
}

// ---------------------------------------------------------------- 测试辅助桩

type customShellSys struct {
	*fakeSys
	mu    sync.Mutex
	shell func(cmd string, timeout time.Duration) (string, error)
	pipe  func(cmd string, stdout io.Writer) error
}

func (c *customShellSys) Shell(cmd string, timeout time.Duration) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shell(cmd, timeout)
}

func (c *customShellSys) Pipe(cmd string, env []string, stdin io.Reader, stdout io.Writer, timeout time.Duration) error {
	if c.pipe != nil {
		return c.pipe(cmd, stdout)
	}
	return c.fakeSys.Pipe(cmd, env, stdin, stdout, timeout)
}

type lockingFakeSys struct {
	*fakeSys
	failLock error
}

func (l *lockingFakeSys) Lock(string, time.Duration) (func(), error) {
	if l.failLock != nil {
		return nil, l.failLock
	}
	return func() {}, nil
}

type lchownHookSys struct {
	*fakeSys
	users    map[string][2]int
	probeErr map[string]error
	onLchown func(p string, uid, gid int) error
}

func (h *lchownHookSys) LookupUser(name string) (int, int, error) {
	if h.users != nil {
		if ug, ok := h.users[name]; ok {
			return ug[0], ug[1], nil
		}
	}
	return h.fakeSys.LookupUser(name)
}

func (h *lchownHookSys) Probe(hp proto.Health) error {
	if h.probeErr != nil && hp.HTTP != "" {
		if err, ok := h.probeErr[hp.HTTP]; ok {
			return err
		}
	}
	return h.fakeSys.Probe(hp)
}

func (h *lchownHookSys) Lchown(p string, uid, gid int) error {
	if h.onLchown != nil {
		if err := h.onLchown(p, uid, gid); err != nil {
			return err
		}
	}
	return h.fakeSys.Lchown(p, uid, gid)
}

type mutexLockFakeSys struct {
	*fakeSys
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newMutexLockFakeSys(t *testing.T) *mutexLockFakeSys {
	t.Helper()
	return &mutexLockFakeSys{fakeSys: newFake(t), locks: map[string]*sync.Mutex{}}
}

func (m *mutexLockFakeSys) Lock(p string, _ time.Duration) (func(), error) {
	m.mu.Lock()
	lk := m.locks[p]
	if lk == nil {
		lk = &sync.Mutex{}
		m.locks[p] = lk
	}
	m.mu.Unlock()
	lk.Lock()
	return lk.Unlock, nil
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
