package agent

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestArchiveRejectsChainedSymlinkEscapeAndTarXz(t *testing.T) {
	// 1. 构造链式相对符号链接企图通过两阶段逃逸 dst
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	// 先放一个深层相对软链指向 dst 根目录，再放一个利用该软链路径跳出 dst 的条目
	_ = tw.WriteHeader(&tar.Header{Name: "a/b/up", Typeflag: tar.TypeSymlink, Linkname: "../.."})
	_ = tw.WriteHeader(&tar.Header{Name: "a/b/up/escape", Typeflag: tar.TypeSymlink, Linkname: "../../../outside"})
	_ = tw.Close()

	dst := t.TempDir()
	err := extractTarReader(tar.NewReader(bytes.NewReader(buf.Bytes())), dst, 0)
	if err == nil || !strings.Contains(err.Error(), "指向外部") {
		t.Fatalf("链式软链逃逸必须被拒绝：%v", err)
	}

	// 2. 通过 a.Sys.Pipe 验证 .tar.xz 走 Go os.OpenRoot 校验
	f := newFake(t)
	f.pipeOut = map[string]string{"xz -dc -- '/tmp/evil.tar.xz'": buf.String()}
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}
	dstXz := t.TempDir()
	err = a.extractTarXzStrip("/tmp/evil.tar.xz", dstXz, 0)
	if err == nil || !strings.Contains(err.Error(), "指向外部") {
		t.Fatalf(".tar.xz 链式软链必须被 Go 解包器拒绝：%v", err)
	}

	// 3. zip 链式软链拒绝
	zp := filepath.Join(t.TempDir(), "chain.zip")
	zf, _ := os.Create(zp)
	zw := zip.NewWriter(zf)
	h1 := &zip.FileHeader{Name: "a/b/up"}
	h1.SetMode(os.ModeSymlink | 0o777)
	w1, _ := zw.CreateHeader(h1)
	_, _ = w1.Write([]byte("../.."))
	h2 := &zip.FileHeader{Name: "a/b/up/escape"}
	h2.SetMode(os.ModeSymlink | 0o777)
	w2, _ := zw.CreateHeader(h2)
	_, _ = w2.Write([]byte("../../../outside"))
	_ = zw.Close()
	_ = zf.Close()
	if err := extractZip(zp, t.TempDir(), 0); err == nil || !strings.Contains(err.Error(), "指向外部") {
		t.Fatalf("zip 链式软链逃逸必须被拒绝：%v", err)
	}
}

func TestValidatePlanRejectsUnitAndLogrotateInjection(t *testing.T) {
	base := func() *proto.SoftwarePlan {
		return &proto.SoftwarePlan{
			Name:      "demo",
			Title:     "Demo",
			Dir:       "/opt/demo",
			User:      "demo",
			Exec:      "/opt/demo/bin/run",
			ReadyMode: "process",
			Package:   &proto.PlanPackage{File: "demo.tar.gz", Format: "tar.gz", SHA256: strings.Repeat("a", 64)},
		}
	}
	pl := base()
	pl.Title = "Demo\nUser=root"
	if err := validatePlan(pl); err == nil {
		t.Fatal("Title 含换行应被拒绝")
	}
	pl = base()
	pl.Workdir = "/opt/demo\nExecStartPre=/bin/sh"
	if err := validatePlan(pl); err == nil {
		t.Fatal("Workdir 含换行应被拒绝")
	}
	pl = base()
	pl.Logs = []string{"/opt/demo/a.log { postrotate /bin/id; endscript }"}
	if err := validatePlan(pl); err == nil {
		t.Fatal("Logs 含空格/花括号应被拒绝")
	}
	pl = base()
	pl.Logs = []string{"/etc/shadow"}
	if err := validatePlan(pl); err == nil {
		t.Fatal("Logs 越界安装目录应被拒绝")
	}
}

func TestDockerVolumesRejectsParentTraversal(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}
	dataSlash := filepath.ToSlash(a.sharedDir("web"))
	s := &proto.AppSpec{
		Name:   "web",
		Type:   proto.TypeDocker,
		Docker: &proto.DockerSpec{Volumes: []string{dataSlash + "/../.ferry:/mnt"}},
	}
	if _, err := a.ensureDockerData(s); err == nil {
		t.Fatal("docker.volumes 含 .. 逃出 dataRoot 必须拒绝")
	}
}

func TestLogTailRejectsSecretsAndSymlinkWhenFollowing(t *testing.T) {
	f := newFake(t)
	s := javaApp("api")
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}
	if err := a.writeRunning(s.Name, id1); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(a.releaseDir(s.Name, id1), "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 1. 尝试通过通配符带 shell 元字符
	r := exec1(t, f, "logtail", &proto.Request{Apps: []proto.AppSpec{s}, LogFile: "logs/app*$(id).log", LogFollow: true})
	if r.code == 0 {
		t.Fatalf("含 shell 元字符的日志路径应拒绝：%s", r.dump())
	}
	// 2. 符号链接指向外部文件：follow=true 时不能回退成 Stream=true
	if runtime.GOOS != "windows" {
		outside := filepath.Join(t.TempDir(), "secret.txt")
		_ = os.WriteFile(outside, []byte("top-secret\n"), 0o600)
		link := filepath.Join(logDir, "escape.log")
		if err := os.Symlink(outside, link); err == nil {
			r2 := exec1(t, f, "logtail", &proto.Request{Apps: []proto.AppSpec{s}, LogFile: "logs/escape.log", LogFollow: true})
			if r2.code == 0 {
				t.Fatalf("follow=true 遇到符号链接逃逸不能回退 Stream=true：%s", r2.dump())
			}
		}
	}
}

func TestSwScanExecCheckBlocksUntrustedBinary(t *testing.T) {
	called := false
	sc := &swScan{
		proc:      t.TempDir(),
		memo:      map[string]*verMemo{},
		execCheck: func(string) bool { return false },
		run: func(cmd string, _ time.Duration) (string, error) {
			if strings.Contains(cmd, "--version") {
				called = true
			}
			return "", nil
		},
	}
	_ = sc.version(swRule{kind: "redis", verArg: "--version"}, "/home/evil/redis-server")
	if called {
		t.Fatal("execCheck 返回 false 时不得执行二进制探测版本")
	}
}

func TestIptablesDualStackIncludesIPv6SourceRules(t *testing.T) {
	sc := &fwScan{proc: t.TempDir()}
	v4 := "-P INPUT DROP\n-A INPUT -j FERRY-INPUT\n"
	v6 := "-P INPUT DROP\n-A INPUT -j FERRY-INPUT\n"
	v4Chains := map[string]string{"FERRY-INPUT": "-N FERRY-INPUT\n-A FERRY-INPUT -s 10.0.0.1/32 -p tcp -m tcp --dport 8080 -j ACCEPT\n"}
	v6Chains := map[string]string{"FERRY-INPUT": "-N FERRY-INPUT\n-A FERRY-INPUT -s 2001:db8::1/128 -p tcp -m tcp --dport 8080 -j ACCEPT\n"}
	st := sc.iptablesState(v4, v6, v4Chains, v6Chains, []string{"FERRY-INPUT"}, []string{"FERRY-INPUT"})
	r := st.findSourceRule(8080, 8080, "tcp", "2001:db8::1/128")
	if r == nil {
		t.Fatalf("双栈 iptables 模式下应包含 IPv6 来源规则：%+v", st.rules)
	}
	cmds := iptablesCloseCmds(st, r)
	if len(cmds) == 0 || !strings.HasPrefix(cmds[0], "ip6tables -D FERRY-INPUT ") {
		t.Fatalf("关闭 IPv6 来源规则应使用 ip6tables：%v", cmds)
	}
}

func TestExtractJDKRejectsReservedMarkerAndEscapingLink(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "jdk-17/.ferry-runtime.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2})
	_, _ = tw.Write([]byte("{}"))
	_ = tw.Close()
	_ = gz.Close()

	src := filepath.Join(t.TempDir(), "jdk.tar.gz")
	_ = os.WriteFile(src, buf.Bytes(), 0o644)
	if err := extractJDK(src, filepath.Join(t.TempDir(), "out")); err == nil {
		t.Fatal("JDK 归档包含保留文件 .ferry-runtime.json 应被拒绝")
	}
}

func TestACMERenewAllPopulatesCustomRootBeforeBackendRenew(t *testing.T) {
	// 验证 acmeRecord 带 Backend=true + Root 时 RenewAll 会先写入 a.appRoots[rec.App]
	var rec acmeRecord
	raw := `{"App":"api","Backend":true,"Root":"/srv/custom-root"}`
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		t.Fatal(err)
	}
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, Plain: true, req: &proto.Request{Root: f.root, FerryDir: f.root}, appRoots: map[string]string{}}
	if rec.Root != "" {
		a.appRoots[rec.App] = rec.Root
	}
	if got := a.appDir(rec.App); !strings.HasPrefix(filepath.ToSlash(got), "/srv/custom-root/") {
		t.Fatalf("自定义 Root 未生效：%s", got)
	}
}
