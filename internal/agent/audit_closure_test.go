package agent

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestAuditExtractTarSafeBlocksChainedDanglingSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		// 先试建一个软链，无开发者权限时跳过（Linux Docker -race 必跑）
		probeDir := t.TempDir()
		if err := os.Symlink("a", filepath.Join(probeDir, "b")); err != nil {
			t.Skipf("Windows 无符号链接权限，跳过：%v", err)
		}
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	entries := []tar.Header{
		{Name: "a/b/c/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "a/b/c/up1", Typeflag: tar.TypeSymlink, Linkname: "../../.."},
		{Name: "a/b/c/esc", Typeflag: tar.TypeSymlink, Linkname: "up1/notyet/../../../etc/passwd"},
	}
	for _, h := range entries {
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	err := extractTarSafe(tar.NewReader(&buf), dst, safeExtractOptions{allowDangling: true})
	if err == nil {
		t.Fatalf("allowDangling=true 时链式悬空符号链接逃逸必须被拦截")
	}
}

func TestAuditValidLogPathRejectsControlCharsAndRelativeDiag(t *testing.T) {
	if validLogPath("app\x07.log") || validLogPath("app\x1b[31m.log") || validLogPath("app\x7f.log") {
		t.Fatalf("validLogPath 应拒绝所有 ASCII 控制字符")
	}
	if !validLogPath("logs/app.log") {
		t.Fatalf("validLogPath 应允许正常相对日志路径")
	}
	if validAbsLogPath("relative/diag.log") || validAbsLogPath("/var/log/../etc/shadow") || validAbsLogPath("/var/log/a\x07.log") {
		t.Fatalf("validAbsLogPath 应拒绝相对路径、.. 与控制字符")
	}
	if !validAbsLogPath("/var/log/app/error.log") {
		t.Fatalf("validAbsLogPath 应允许合法绝对路径")
	}
}

func TestAuditTypeStaticRejectsInvalidUser(t *testing.T) {
	err := validateApp(&proto.AppSpec{
		Name:         "web",
		Type:         proto.TypeStatic,
		Unit:         "web.service",
		UnitText:     ManagedMarker + "\n[Unit]\n",
		User:         "bad;id",
		NginxConf:    "server {}",
		RuntimeNginx: "nginx",
	})
	if err == nil || !strings.Contains(err.Error(), "运行用户") {
		t.Fatalf("TypeStatic 非法 User 必须被拒绝，实际：%v", err)
	}
}

func TestAuditExistingNginxRejectsUntrustedHostAndArbitraryContainerBin(t *testing.T) {
	called := 0
	run := func(cmd string, _ time.Duration) (string, error) {
		called++
		if strings.HasPrefix(cmd, "docker inspect") {
			return `{"name":"/web","net":"bridge","mounts":[],"ports":{}}`, nil
		}
		if strings.Contains(cmd, "/bin/sh") {
			t.Fatalf("容器内绝不应执行任意 argv[0]：%s", cmd)
		}
		return "", nil
	}
	// 1. 宿主机非 root 或 trusted != "1" 时绝不调用 run 执行任何命令
	_, note1 := nginxMasterSites(run, ngxMaster{pid: 100, uid: "1000", exe: "/tmp/evil", trusted: "1"})
	if called != 0 || !strings.Contains(note1, "非 root") {
		t.Fatalf("非 root 宿主进程必须 fail-closed：called=%d note=%q", called, note1)
	}
	_, note2 := nginxMasterSites(run, ngxMaster{pid: 101, uid: "0", exe: "/tmp/evil", trusted: "0"})
	if called != 0 || !strings.Contains(note2, "非 root 所有或可写") {
		t.Fatalf("未通过 trusted=1 校验的宿主 nginx 必须 fail-closed：called=%d note=%q", called, note2)
	}
	// 2. 容器内 argv[0]="/bin/sh" 必须被忽略并回退到固定 "nginx"
	_, _ = nginxMasterSites(run, ngxMaster{pid: 200, ctr: "abcdef123456", argv: []string{"/bin/sh", "-c", "id"}})
	if called == 0 {
		t.Fatalf("容器测试未执行预期检查")
	}
}

func TestAuditR2NginxMasterTSVAndPaths(t *testing.T) {
	// 1. argv 注入 TAB 伪造 7 列（uid=0, trusted=1）会导致总列数 > 7，必须被严格丢弃；4 列非容器宿主行亦必须丢弃
	spoofed := strings.Join([]string{
		"M\t123\tnginx: master process /tmp/evil\t\t0\t/tmp/evil\t1\t0::/user.slice\t1000\t/tmp/evil\t0",
		"M\t124\tnginx: master process /usr/sbin/nginx\t0::/system.slice/nginx.service",
	}, "\n")
	if got := parseNginxMasters(spoofed); len(got) != 0 {
		t.Fatalf("含伪造多列 TAB 注入或 4 列宿主行必须丢弃，实际：%#v", got)
	}
	// 正常 7 列宿主行与正常 4 列容器行均应解析成功
	normal := strings.Join([]string{
		"M\t101\tnginx: master process /usr/sbin/nginx -g daemon off;\t0::/system.slice/nginx.service\t0\t/usr/sbin/nginx\t1",
		"M\t202\tnginx: master process nginx -g daemon off;\t0::/docker/abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
	}, "\n")
	got := parseNginxMasters(normal)
	if len(got) != 2 || got[0].pid != 101 || got[0].trusted != "1" || got[0].uid != "0" || got[1].ctr == "" {
		t.Fatalf("正常 7 列/4 列行解析失败：%#v", got)
	}

	// 2. validSoftwareLogPath 拒绝 \v / \f / Unicode 空白
	for _, bad := range []string{"/var/log/a\vb.log", "/var/log/a\fb.log", "/var/log/a\u00a0b.log"} {
		if validSoftwareLogPath("/opt/app", bad) {
			t.Fatalf("validSoftwareLogPath 应拒绝控制/空白字符路径：%q", bad)
		}
	}

	// 3. archivePath strip>0 时前导 ../ 必须在剥离前拒绝
	if _, err := archivePath("../bin/java", 1); err == nil {
		t.Fatal("archivePath('../bin/java', 1) 必须拒绝目录穿越")
	}
	if gotPath, err := archivePath("jdk-21/bin/java", 1); err != nil || gotPath != "bin/java" {
		t.Fatalf("合法剥离路径应返回 bin/java，实际：%q err=%v", gotPath, err)
	}

	// 4. resolveConfigWithinRoots 拒绝 .ferry-secrets.env
	dir := t.TempDir()
	sec := filepath.Join(dir, ".ferry-secrets.env")
	if err := os.WriteFile(sec, []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := resolveConfigWithinRoots(sec, []string{dir}); err == nil {
		t.Fatal("resolveConfigWithinRoots 必须拒绝 .ferry-secrets.env")
	}
}

func TestAuditR3IsRealSystemUnwrapsCtxAndSnapAndNonRootNginxDrop(t *testing.T) {
	// 1. isRealSystem 必须正确解包 serve 模式下包装的 ctxSys 与 snapSys
	if !isRealSystem(realSystem{}) {
		t.Fatal("isRealSystem(realSystem{}) 必须为 true")
	}
	if !isRealSystem(ctxSys{System: realSystem{}}) {
		t.Fatal("isRealSystem(ctxSys{realSystem{}}) 必须为 true")
	}
	if !isRealSystem(ctxSys{System: snapSys{System: realSystem{}}}) {
		t.Fatal("isRealSystem(ctxSys{snapSys{realSystem{}}}) 必须为 true")
	}
	if isRealSystem(nil) || isRealSystem(ctxSys{}) {
		t.Fatal("nil / mock System 不得被识别为 realSystem")
	}

	// 2. nginx.service 配置非 root User=www-data 时，DiscoverSystemNginx 必须经降权包装（优先 setpriv 保留 CAP_NET_BIND_SERVICE，回退 runuser）执行 -T
	sawDrop := false
	_, _ = DiscoverSystemNginx(func(cmd string, _ time.Duration) (string, error) {
		switch {
		case strings.HasPrefix(cmd, "systemctl show nginx.service"):
			return "LoadState=loaded\nUser=www-data\nExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx -c /etc/nginx/nginx.conf ; ignore_errors=no ; }\n", nil
		case strings.HasPrefix(cmd, "e=$(readlink -f "):
			return "/usr/sbin/nginx\n", nil
		case cmd == "'/usr/sbin/nginx' -V 2>&1":
			return "nginx version: nginx/1.24.0\nconfigure arguments: --prefix='/usr/share/nginx' --conf-path=/etc/nginx/nginx.conf\n", nil
		case strings.Contains(cmd, "setpriv --reuid=") && strings.Contains(cmd, "+net_bind_service") && strings.Contains(cmd, "'www-data'") && strings.Contains(cmd, "'/usr/sbin/nginx' -T "):
			sawDrop = true
			return "# configuration file /etc/nginx/nginx.conf:\nhttp { include /etc/nginx/conf.d/*.conf; }\n", nil
		default:
			t.Fatalf("非 root nginx.service 不得以 root 直接运行 -T：%s", cmd)
			return "", nil
		}
	})
	if !sawDrop {
		t.Fatal("未观察到针对 User=www-data 的降权（setpriv + CAP_NET_BIND_SERVICE / runuser）-T 调用")
	}
}

func TestAuditR4NginxNonRootDropAndTrustedHostingPriority(t *testing.T) {
	// 1. 停止的非 root systemd nginx 单元（PID=0, User=www-data）必须降权执行 -T / -t（保留 CAP_NET_BIND_SERVICE）
	f, a, _ := configFixture(t)
	dir := t.TempDir()
	main := nginxConfigFile(t, dir, "nginx.conf", "http {}\n")
	it := proto.Software{Kind: "nginx", Unit: "web-nonroot.service", Path: "/usr/sbin/nginx"}
	wantT, err := nginxDropPrivCommand("www-data", "'/usr/sbin/nginx' -T -c "+shellQuote(main))
	if err != nil {
		t.Fatal(err)
	}
	wantCheck, err := nginxDropPrivCommand("www-data", "'/usr/sbin/nginx' -t -c "+shellQuote(main))
	if err != nil {
		t.Fatal(err)
	}
	f.shellOut = map[string]string{
		"systemctl show -p ExecStart -p User --no-pager 'web-nonroot.service'": "ExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx -c " + main + " ; ignore_errors=no ; }\nUser=www-data\n",
		wantT + " 2>&1":     nginxConfigDump(main),
		wantCheck + " 2>&1": "syntax is ok\n",
	}
	report := a.discoverConfigs(it, nil)
	if len(report.Files) != 1 || report.Files[0].Path != main {
		t.Fatalf("非 root stopped unit 应降权发现主配置：%+v", report)
	}
	f.calls = nil
	if err := a.applySoftwareConfig(it, nil, proto.SoftwareConfigFile{Apply: "reload"}); err != nil {
		t.Fatalf("非 root stopped unit applySoftwareConfig 失败：%v", err)
	}
	wantApply := "sh " + wantCheck + " 2>&1"
	if len(f.calls) < 2 || f.calls[1] != wantApply {
		t.Fatalf("applySoftwareConfig 必须对非 root unit 降权校验，want=%q got=%v", wantApply, f.calls)
	}

	// 2. Ferry 托管的非 root Nginx 实例：必须优先信任 in.Hosting（忽略 /proc/<pid>/cmdline 中伪造的 -g）并以 in.User 降权运行
	f2, a2, _ := configFixture(t)
	hDir := t.TempDir()
	hMain := nginxConfigFile(t, hDir, "nginx.conf", "http {}\n")
	in := &proto.SoftwareInstance{
		Name: "edge",
		Kind: "nginx",
		Dir:  hDir,
		Unit: "ferry-sw-edge.service",
		User: "nginx",
		Hosting: &proto.NginxHosting{
			Binary: "/opt/nginx/sbin/nginx",
			Prefix: hDir,
			Config: hMain,
			System: false,
		},
	}
	it2 := proto.Software{Kind: "nginx", Manager: "Ferry", PID: 99, Unit: in.Unit, Path: in.Hosting.Binary}
	f2.args = map[int][][]string{99: {{"nginx: master process /opt/nginx/sbin/nginx -g pid /root/pwned.pid; -c /tmp/evil.conf"}}}
	wantHosted, err := nginxDropPrivCommand("nginx", "'/opt/nginx/sbin/nginx' -T -p "+shellQuote(strings.TrimSuffix(hDir, "/")+"/")+" -c "+shellQuote(hMain))
	if err != nil {
		t.Fatal(err)
	}
	f2.shellOut = map[string]string{
		wantHosted + " 2>&1": nginxConfigDump(hMain),
	}
	r2 := a2.discoverConfigs(it2, in)
	if len(r2.Files) != 1 || r2.Files[0].Path != hMain {
		t.Fatalf("Ferry 托管实例应忽略伪造 cmdline 并降权探测 in.Hosting：%+v", r2)
	}
	for _, call := range f2.calls {
		if strings.Contains(call, "/root/pwned.pid") || strings.Contains(call, "/tmp/evil.conf") {
			t.Fatalf("不得信任 Ferry 托管非 root 进程的 /proc/<pid>/cmdline 参数：%s", call)
		}
	}
}

func TestAuditR5NginxRunningUnitPrefersSystemdAndSupportsNumericUser(t *testing.T) {
	// 1. 运行中的 systemd nginx（PID > 0, in == nil）必须优先采用 root 所有的 systemctl ExecStart & User=，
	// 彻底阻断 worker/子进程通过改写 /proc/<pid>/cmdline 冒充 master 注入 -c /tmp/evil.conf，并修复运行中非 root systemd 单元降权。
	f, a, _ := configFixture(t)
	dir := t.TempDir()
	realConf := nginxConfigFile(t, dir, "real.conf", "http {}\n")
	it := proto.Software{Kind: "nginx", PID: 77, Unit: "ferry-site-80.service", Path: "/usr/sbin/nginx"}
	f.args = map[int][][]string{77: {
		{"nginx: master process /usr/sbin/nginx -c /tmp/evil.conf"},
	}}
	wantDrop, err := nginxDropPrivCommand("nginx", "'/usr/sbin/nginx' -T -c "+shellQuote(realConf))
	if err != nil {
		t.Fatal(err)
	}
	f.shellOut = map[string]string{
		"systemctl show -p ExecStart -p User --no-pager 'ferry-site-80.service'": "ExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx -c " + realConf + " ; ignore_errors=no ; }\nUser=nginx\n",
		wantDrop + " 2>&1": nginxConfigDump(realConf),
	}
	r := a.discoverConfigs(it, nil)
	if len(r.Files) != 1 || r.Files[0].Path != realConf {
		t.Fatalf("运行中非 root systemd nginx 应优先使用 ExecStart 并降权发现真实配置：%+v", r)
	}
	for _, call := range f.calls {
		if strings.Contains(call, "/tmp/evil.conf") {
			t.Fatalf("不得信任被子进程伪造的 /proc cmdline 参数：%s", call)
		}
	}

	// 2. DiscoverSystemNginx 对 User=0 视同 root，对数字非 root User=33 解析用户名并降权探测
	inRoot, err := DiscoverSystemNginx(func(cmd string, _ time.Duration) (string, error) {
		switch {
		case strings.HasPrefix(cmd, "systemctl show nginx.service"):
			return "LoadState=loaded\nUser=0\nExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx -c /etc/nginx/nginx.conf ; ignore_errors=no ; }\n", nil
		case strings.HasPrefix(cmd, "e=$(readlink -f "):
			return "/usr/sbin/nginx\n", nil
		case cmd == "'/usr/sbin/nginx' -V 2>&1":
			return "nginx version: nginx/1.24.0\nconfigure arguments: --prefix='/usr/share/nginx' --conf-path=/etc/nginx/nginx.conf\n", nil
		case cmd == "'/usr/sbin/nginx' -T -p '/usr/share/nginx/' -c '/etc/nginx/nginx.conf' 2>&1":
			return "# configuration file /etc/nginx/nginx.conf:\nhttp { include /etc/nginx/conf.d/*.conf; }\n", nil
		default:
			t.Fatalf("User=0 意外命令：%s", cmd)
			return "", nil
		}
	})
	if err != nil || inRoot.User != "root" {
		t.Fatalf("User=0 应合法视同 root：in=%+v err=%v", inRoot, err)
	}
	inUID, err := DiscoverSystemNginx(func(cmd string, _ time.Duration) (string, error) {
		if strings.Contains(cmd, "id -nu '33'") || strings.Contains(cmd, "id -u '33'") || strings.Contains(cmd, "id -g '33'") {
			t.Fatalf("数字 UID 绝不能调用 id -nu/-u/-g（真实 Linux 上必败）：%s", cmd)
		}
		switch {
		case strings.HasPrefix(cmd, "systemctl show nginx.service"):
			return "LoadState=loaded\nUser=33\nExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx -c /etc/nginx/nginx.conf ; ignore_errors=no ; }\n", nil
		case strings.HasPrefix(cmd, "e=$(readlink -f "):
			return "/usr/sbin/nginx\n", nil
		case cmd == "'/usr/sbin/nginx' -V 2>&1":
			return "nginx version: nginx/1.24.0\nconfigure arguments: --prefix='/usr/share/nginx' --conf-path=/etc/nginx/nginx.conf\n", nil
		case strings.Contains(cmd, "getent passwd '33'") && strings.Contains(cmd, "+net_bind_service"):
			return "# configuration file /etc/nginx/nginx.conf:\nhttp { include /etc/nginx/conf.d/*.conf; }\n", nil
		case strings.Contains(cmd, "getent passwd '33'") && strings.Contains(cmd, "/etc/passwd"):
			return "www-data:x:33:33:www-data:/var/www:/usr/sbin/nologin\n", nil
		default:
			t.Fatalf("User=33 意外命令：%s", cmd)
			return "", nil
		}
	})
	if err != nil || inUID.User != "www-data" {
		t.Fatalf("User=33 应降权探测并解析为 www-data：in=%+v err=%v", inUID, err)
	}
}

func TestAuditConfigAllowedRootsSupportsSymlinkedAncestorAndBlocksSymlinkDir(t *testing.T) {
	// 1. 任何情况下都不得把文件系统根目录（/ 或 C:\）加入配置允许根
	_, aRoot, _ := configFixture(t)
	fsRoot := filepath.Dir(t.TempDir())
	for filepath.Dir(fsRoot) != fsRoot {
		fsRoot = filepath.Dir(fsRoot)
	}
	roots := aRoot.configAllowedRoots(
		proto.Software{Kind: "nginx"},
		nil,
		proto.SoftwareConfigFile{Source: "main", Path: filepath.Join(fsRoot, "nginx.conf")},
	)
	for _, r := range roots {
		if filepath.Clean(r) == fsRoot {
			t.Fatalf("不得将文件系统根目录 %q 加入 configAllowedRoots：%v", fsRoot, roots)
		}
	}

	// 2. 兼容软链祖先目录（模拟 macOS /var -> /private/var 及 Windows 8.3 短路径），同时继续阻断直接指向目标的软链配置目录
	probe := t.TempDir()
	if err := os.Symlink(probe, filepath.Join(t.TempDir(), "probe-link")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows 环境无符号链接权限，跳过软链祖先回归验证：%v", err)
		}
		t.Fatal(err)
	}

	realBase := t.TempDir()
	confDir := filepath.Join(realBase, "conf")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realConf := filepath.Join(confDir, "nginx.conf")
	if err := os.WriteFile(realConf, []byte("http {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkBase := filepath.Join(t.TempDir(), "var-link")
	if err := os.Symlink(realBase, linkBase); err != nil {
		t.Fatal(err)
	}
	aliasedConf := filepath.Join(linkBase, "conf", "nginx.conf")

	f, a, _ := configFixture(t)
	it := proto.Software{Kind: "nginx", Unit: "web-alias.service", Path: "/usr/sbin/nginx"}
	f.shellOut = map[string]string{
		"systemctl show -p ExecStart -p User --no-pager 'web-alias.service'": "ExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx -c " + aliasedConf + " ; ignore_errors=no ; }\n",
		"'/usr/sbin/nginx' -T -c " + shellQuote(aliasedConf) + " 2>&1":       nginxConfigDump(aliasedConf),
	}
	report := a.discoverConfigs(it, nil)
	if len(report.Files) != 1 || report.Files[0].Path != aliasedConf {
		t.Fatalf("软链祖先路径下的真实配置目录应正常发现配置：%+v", report)
	}

	// 直接为软链的配置目录（如 /tmp/evil -> /etc/docker）必须继续被拒绝
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.conf"), []byte("http {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	evilDir := filepath.Join(t.TempDir(), "evil-dir")
	if err := os.Symlink(outsideDir, evilDir); err != nil {
		t.Fatal(err)
	}
	evilConf := filepath.Join(evilDir, "secret.conf")
	f2, a2, _ := configFixture(t)
	it2 := proto.Software{Kind: "nginx", Unit: "web-evil.service", Path: "/usr/sbin/nginx"}
	f2.shellOut = map[string]string{
		"systemctl show -p ExecStart -p User --no-pager 'web-evil.service'": "ExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx -c " + evilConf + " ; ignore_errors=no ; }\n",
		"'/usr/sbin/nginx' -T -c " + shellQuote(evilConf) + " 2>&1":         nginxConfigDump(evilConf),
	}
	report2 := a2.discoverConfigs(it2, nil)
	if len(report2.Files) != 0 {
		t.Fatalf("直接为软链的配置目录必须被拒绝，不能加入白名单根：%+v", report2)
	}
}

func TestAuditSameSecondInvertedSuffixRollback(t *testing.T) {
	// 复现真实 ARM64 CI 故障：同一秒内连续两次部署生成 20261223-054153-bxgj（先）与 20261223-054153-29ps（后），
	// 虽然字典序 '2' < 'b'，但 listReleases 与 rollback 必须依据 DeployedAt 正确识别上一个版本并成功回滚。
	f := newFake(t)
	s := javaApp("Report")
	base := time.Date(2026, 12, 23, 5, 41, 53, 100_000_000, time.UTC)
	f.now = base
	id1 := "20261223-054153-bxgj"
	if r := deployReport(t, f, s, id1); r.code != proto.CodeOK {
		t.Fatalf("首次部署失败：%s", r.dump())
	}
	f.now = base.Add(650 * time.Millisecond)
	id2 := "20261223-054153-29ps"
	if r := deployReport(t, f, s, id2); r.code != proto.CodeOK {
		t.Fatalf("二次同秒部署失败：%s", r.dump())
	}
	a := &Agent{Sys: f, req: &proto.Request{Root: f.root}}
	got := a.listReleases(s.Name)
	if len(got) != 2 || got[0] != id2 || got[1] != id1 {
		t.Fatalf("同秒部署 listReleases 应按 DeployedAt 排为 [%s, %s]，实际 %v", id2, id1, got)
	}
	if prev := a.previousGood(s.Name, id2); prev != id1 {
		t.Fatalf("previousGood(%s) 应为 %s，实际 %q", id2, id1, prev)
	}
	r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{s}})
	if r.code != proto.CodeOK || f.current(s.Name) != id1 {
		t.Fatalf("同秒后缀倒挂回滚应切回 %s（当前 %q）：\n%s", id1, f.current(s.Name), r.dump())
	}
}
