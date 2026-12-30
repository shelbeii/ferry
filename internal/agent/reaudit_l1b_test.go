package agent

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/captain/ferry/internal/proto"
)

// ---------------------------------------------------------------- R03 + R41

func TestR03R41NginxDropPrivNumericUIDFallbackAndBindHint(t *testing.T) {
	inner := "'/usr/sbin/nginx' -t -p '/opt/ngx/' -c '/opt/ngx/nginx.conf'"

	// 1. 数字 UID 必须走 getent passwd + /etc/passwd awk 解析，绝不调用 id -nu/-u/-g
	cmdNum, err := nginxDropPrivCommand("33", inner)
	if err != nil {
		t.Fatalf("nginxDropPrivCommand(33) failed: %v", err)
	}
	for _, forbidden := range []string{"id -nu", "id -u", "id -g"} {
		if strings.Contains(cmdNum, forbidden) {
			t.Fatalf("numeric UID must never invoke %q (fails on real Linux): %s", forbidden, cmdNum)
		}
	}
	for _, want := range []string{
		"getent passwd '33'",
		"/etc/passwd",
		"--ambient-caps=+net_bind_service",
		`command -v runuser`,
		`command -v su`,
		`su -s /bin/sh "$_n" -c ` + shellQuote(inner),
		"util-linux",
	} {
		if !strings.Contains(cmdNum, want) {
			t.Fatalf("nginxDropPrivCommand(33) missing %q:\n%s", want, cmdNum)
		}
	}

	// 2. 非数字用户名优先 getent + /etc/passwd，保留 id 兜底，并具备完整 setpriv -> runuser -> su 回退链
	cmdName, err := nginxDropPrivCommand("www-data", inner)
	if err != nil {
		t.Fatalf("nginxDropPrivCommand(www-data) failed: %v", err)
	}
	for _, want := range []string{
		"getent passwd 'www-data'",
		"id -nu 'www-data'",
		`command -v runuser`,
		`su -s /bin/sh "$_n" -c ` + shellQuote(inner),
	} {
		if !strings.Contains(cmdName, want) {
			t.Fatalf("nginxDropPrivCommand(www-data) missing %q:\n%s", want, cmdName)
		}
	}

	// 3. parsePasswdNameForUID 精确匹配 UID 并忽略异常行
	passwdOut := "\n#comment\ninvalid:line\nother:x:330:330::/nonexistent:/bin/false\nwww-data:x:33:33:www-data:/var/www:/usr/sbin/nologin\n"
	if got := parsePasswdNameForUID(passwdOut, "33"); got != "www-data" {
		t.Fatalf("parsePasswdNameForUID got %q, want www-data", got)
	}
	if got := parsePasswdNameForUID(passwdOut, "999"); got != "" {
		t.Fatalf("parsePasswdNameForUID unknown UID got %q, want empty", got)
	}

	// 4. checkHostingNginx 在非 root 降权回退遇 80/443 bind() Permission denied 时必须给出 setcap 与 util-linux >= 2.31 提示
	f := newFake(t)
	bindOut := "nginx: [emerg] bind() to 0.0.0.0:80 failed (13: Permission denied)\nnginx: configuration file /opt/ngx/nginx.conf test failed"
	hosted := &proto.SoftwareInstance{
		Name: "edge", Kind: "nginx", Dir: filepath.Join(f.root, "sw", "edge"),
		Unit: "ferry-sw-edge.service", User: "www-data",
		Hosting: &proto.NginxHosting{
			Binary: "/opt/ngx/sbin/nginx",
			Prefix: filepath.Join(f.root, "sw", "edge"),
			Config: filepath.Join(f.root, "sw", "edge", "nginx.conf"),
			Sites:  filepath.Join(f.root, "sw", "edge", "sites"),
		},
	}
	failBindSys := &customShellSys{
		fakeSys: f,
		shell: func(cmd string, _ time.Duration) (string, error) {
			if strings.Contains(cmd, "systemctl show") {
				return "LoadState=loaded\nUser=\nExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx }\n", nil
			}
			return bindOut, errors.New("exit status 1")
		},
	}
	a := &Agent{Sys: failBindSys, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: f.root}}
	err = a.checkHostingNginx(hosted)
	if err == nil {
		t.Fatal("expected checkHostingNginx error on bind permission denied")
	}
	if !strings.Contains(err.Error(), "setcap cap_net_bind_service=+ep /opt/ngx/sbin/nginx") || !strings.Contains(err.Error(), "util-linux >= 2.31") {
		t.Fatalf("checkHostingNginx error must include setcap & util-linux >= 2.31 hint, got: %v", err)
	}

	// 5. root-master 系统 nginx 报 bind denied 不应误附 util-linux ambient-caps 提示
	sysRoot := &proto.SoftwareInstance{
		Name: proto.SystemNginxInstance, Kind: "nginx", Dir: "/etc/nginx",
		Unit: "nginx.service", User: "www-data",
		Hosting: &proto.NginxHosting{Binary: "/usr/sbin/nginx", Prefix: "/usr/share/nginx", Config: "/etc/nginx/nginx.conf", Sites: "/etc/nginx/conf.d", System: true},
	}
	errRoot := a.checkHostingNginx(sysRoot)
	if errRoot == nil {
		t.Fatal("expected error for root system nginx")
	}
	if strings.Contains(errRoot.Error(), "util-linux >= 2.31") {
		t.Fatalf("root-master system nginx must not emit ambient-caps fallback hint, got: %v", errRoot)
	}

	// 6. 独立后端 HTTPS nginx -t 遇 bind Permission denied 同样给出清晰提示
	validBin := filepath.Join(f.root, "runtimes", "nginx-1.26", "nginx")
	prefix := filepath.Join(a.appMetaDir("api"), "https-nginx")
	confPath := filepath.Join(a.appMetaDir("api"), "https.conf")
	_ = os.MkdirAll(filepath.Dir(confPath), 0o755)
	f.users = map[string]bool{"appuser": true}
	spec := &proto.AppSpec{
		Name: "api", Type: proto.TypeBinary, Unit: "demo-api.service", User: "appuser", RuntimeNginx: "nginx-1.26",
		HTTPS: &proto.BackendHTTPS{
			Port: 443, Unit: "demo-api-https.service", UnitText: ManagedMarker + "\n[Unit]\n",
			Binary: validBin, Prefix: prefix, Upstream: "127.0.0.1:8080",
			Config: ManagedMarker + "\nserver { listen 443 ssl; }\n",
		},
	}
	errHTTPS := a.installBackendProxy(spec, confPath, []byte(spec.HTTPS.Config), nil)
	if errHTTPS == nil || !strings.Contains(errHTTPS.Error(), "setcap cap_net_bind_service=+ep "+validBin) || !strings.Contains(errHTTPS.Error(), "util-linux >= 2.31") {
		t.Fatalf("installBackendProxy must include setcap & util-linux >= 2.31 hint, got: %v", errHTTPS)
	}

	// 7. DiscoverSystemNginx 遇非 root User=33 且 bind denied 时也附带提示
	_, errDisc := DiscoverSystemNginx(func(cmd string, _ time.Duration) (string, error) {
		switch {
		case strings.HasPrefix(cmd, "systemctl show nginx.service"):
			return "LoadState=loaded\nUser=33\nExecStart={ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx -c /etc/nginx/nginx.conf ; }\n", nil
		case strings.HasPrefix(cmd, "e=$(readlink -f "):
			return "/usr/sbin/nginx\n", nil
		case cmd == "'/usr/sbin/nginx' -V 2>&1":
			return "nginx version: nginx/1.24.0\nconfigure arguments: --prefix=/usr/share/nginx --conf-path=/etc/nginx/nginx.conf\n", nil
		default:
			return bindOut, errors.New("exit status 1")
		}
	})
	if errDisc == nil || !strings.Contains(errDisc.Error(), "setcap cap_net_bind_service=+ep /usr/sbin/nginx") || !strings.Contains(errDisc.Error(), "util-linux >= 2.31") {
		t.Fatalf("DiscoverSystemNginx must include setcap & util-linux >= 2.31 hint, got: %v", errDisc)
	}
}

// ---------------------------------------------------------------- R11

type r11Sys struct {
	*fakeSys
	users           map[string][2]int
	lastGID         map[string]int
	requireRestartG map[string]int
	restartErr      error
}

func (s *r11Sys) LookupUser(name string) (int, int, error) {
	if ug, ok := s.users[name]; ok {
		return ug[0], ug[1], nil
	}
	return s.fakeSys.LookupUser(name)
}

func (s *r11Sys) Lchown(p string, uid, gid int) error {
	base := filepath.Base(p)
	if base == "tls" || base == certKeyFile || base == certFile {
		s.lastGID[base] = gid
	}
	return s.fakeSys.Lchown(p, uid, gid)
}

func (s *r11Sys) Systemctl(args ...string) error {
	if len(args) >= 2 && (args[0] == "restart" || args[0] == "start") && len(s.requireRestartG) > 0 {
		for base, wantGID := range s.requireRestartG {
			if got := s.lastGID[base]; got != wantGID {
				s.restartErr = fmt.Errorf("systemctl %s %s ran while %s had gid=%d want=%d", args[0], args[1], base, got, wantGID)
				return s.restartErr
			}
		}
	}
	return s.fakeSys.Systemctl(args...)
}

func TestR11RollbackStaticToStandaloneSyncsACMEAndChownTLS(t *testing.T) {
	for _, tc := range []struct {
		name      string
		nilTLS    bool
		wantEvent bool
	}{
		{name: "with_tls_and_different_default_user", nilTLS: false},
		{name: "with_nil_tls_and_different_default_user", nilTLS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			ferryDir := filepath.Join(f.root, "ferry")
			ts := &r11Sys{
				fakeSys: f,
				users: map[string][2]int{
					"oldsvc":     {1001, 1001},
					"edgeuser":   {2001, 2001},
					"newdefault": {3001, 3001},
				},
				lastGID: map[string]int{},
			}
			instances := map[string]*proto.SoftwareInstance{}
			helper := &Agent{Sys: ts, Out: io.Discard, req: &proto.Request{Proto: proto.Version, Root: f.root, FerryDir: ferryDir, Project: "demo", Target: "prod"}}
			in := setupHostingNginx(t, f, helper, instances, "edge", true)
			in.User = "edgeuser"

			runAg := func(cmd string, req *proto.Request) run {
				t.Helper()
				req.Proto, req.Root, req.Project, req.Target, req.Actor, req.FerryDir = proto.Version, f.root, "demo", "prod", "t", ferryDir
				var out bytes.Buffer
				ag := &Agent{Sys: ts, Out: &out, instanceLookup: helper.instanceLookup}
				code := ag.Run(cmd, req)
				return parseAgentRun(t, code, out.String())
			}

			tlsSpec := &proto.TLSSpec{
				Domains: []string{"web.example.com"},
				Webroot: filepath.Join(helper.appMetaDir("web"), "acme-web"),
				CA:      "http://127.0.0.1:1/acme",
			}

			standalone := proto.AppSpec{
				Name:         "web",
				Type:         proto.TypeStatic,
				User:         "oldsvc",
				Unit:         "demo-web.service",
				UnitText:     ManagedMarker + "\n# project=demo app=web target=prod\n[Service]\nUser=oldsvc\nExecStart=/usr/local/lib/ferry/nginx/nginx -c nginx.conf\n",
				RuntimeNginx: "nginx",
				SitePort:     "443",
				NginxConf:    ManagedMarker + "\nevents {}\nhttp { server { listen 443 ssl; root /opt/running/www; } }\n",
				TLS:          tlsSpec,
				Health:       proto.Health{TCP: "127.0.0.1:web", TimeoutSec: 5},
				KeepReleases: 5,
			}
			f.appOf[standalone.Unit] = "web"
			f.appOf[in.Unit] = "web"
			if r := runAg("deploy", f.stage(t, []proto.AppSpec{standalone}, id1, map[string][]byte{"web": []byte("v1")})); r.code != 0 {
				t.Fatalf("deploy v1 standalone failed:\n%s", r.dump())
			}

			// 替换成 90 天有效正式证书，避免 ACME 申请触发网络请求
			longChain, longKey := testLongValidCert(t, "web.example.com", f.now)
			if err := helper.writeCert(helper.tlsDir("web"), longChain, longKey, 1001); err != nil {
				t.Fatal(err)
			}

			// v2 迁移到共享 Nginx 实例（edgeuser, gid=2001）
			shared := proto.AppSpec{
				Name:          "web",
				Type:          proto.TypeStatic,
				User:          "newdefault", // 模拟目标默认 runAs 与历史独立版本 User=oldsvc 不同
				NginxInstance: in.Name,
				SitePort:      "443",
				NginxConf:     ManagedMarker + "\nserver { listen 443 ssl; root /opt/running; }\n",
				TLS:           tlsSpec,
				Health:        proto.Health{TCP: "127.0.0.1:web", TimeoutSec: 5},
				KeepReleases:  5,
			}
			if r := runAg("deploy", f.stage(t, []proto.AppSpec{shared}, id2, map[string][]byte{"web": []byte("v2")})); r.code != 0 {
				t.Fatalf("deploy v2 shared failed:\n%s", r.dump())
			}

			// 确认当前 ACME 续期记录指向共享实例 edgeuser，且 tls/ 属组为 edgeuser (2001)
			rawBefore, err := os.ReadFile(helper.acmeRecordPath("web"))
			if err != nil {
				t.Fatalf("acme record missing before rollback: %v", err)
			}
			var recBefore acmeRecord
			if err := json.Unmarshal(rawBefore, &recBefore); err != nil {
				t.Fatal(err)
			}
			if recBefore.Unit != in.Unit || recBefore.User != "edgeuser" {
				t.Fatalf("pre-rollback acme record unexpected: %+v", recBefore)
			}
			if ts.lastGID[certKeyFile] != 2001 {
				t.Fatalf("pre-rollback privkey gid=%d want=2001", ts.lastGID[certKeyFile])
			}

			// 执行回滚到 v1：严格要求重启 demo-web.service 时 privkey.pem 与 tls 已切回历史独立用户 oldsvc (1001)！
			rollbackSpec := shared
			if tc.nilTLS {
				rollbackSpec.TLS = nil
			}
			ts.requireRestartG = map[string]int{"tls": 1001, certKeyFile: 1001}
			r := runAg("rollback", &proto.Request{Apps: []proto.AppSpec{rollbackSpec}, To: id1})
			if r.code != 0 {
				t.Fatalf("rollbackStaticToStandalone failed (restartErr=%v):\n%s", ts.restartErr, r.dump())
			}
			if ts.lastGID["tls"] != 1001 || ts.lastGID[certKeyFile] != 1001 {
				t.Fatalf("post-rollback TLS gid must be 1001 (oldsvc), got %+v", ts.lastGID)
			}
			if exists(helper.siteBindingFile("web")) {
				t.Fatalf("nginx-site.json must be cleaned after standalone rollback")
			}

			// 核验 ACME 续期记录已同步回历史独立 Nginx 的 Unit 与 User (oldsvc)
			rawAfter, err := os.ReadFile(helper.acmeRecordPath("web"))
			if err != nil {
				t.Fatalf("acme record missing after standalone rollback: %v", err)
			}
			var recAfter acmeRecord
			if err := json.Unmarshal(rawAfter, &recAfter); err != nil {
				t.Fatal(err)
			}
			if recAfter.Unit != standalone.Unit || recAfter.User != "oldsvc" {
				t.Fatalf("post-rollback acme record must align with standalone unit/user: got %+v want unit=%s user=oldsvc", recAfter, standalone.Unit)
			}
		})
	}
}

func testLongValidCert(t *testing.T, domain string, ref time.Time) ([][]byte, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(ref.UnixNano()),
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    ref.Add(-time.Hour),
		NotAfter:     ref.Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return [][]byte{der}, key
}

// ---------------------------------------------------------------- R28

type r28Sys struct {
	*fakeSys
	users           map[string][2]int
	lastGID         map[string]int
	failProbe       bool
	onProbe         func()
	requireStartGID map[string]int
	startErr        error
}

func (s *r28Sys) LookupUser(name string) (int, int, error) {
	if ug, ok := s.users[name]; ok {
		return ug[0], ug[1], nil
	}
	return s.fakeSys.LookupUser(name)
}

func (s *r28Sys) Lchown(p string, uid, gid int) error {
	base := filepath.Base(p)
	if base == "tls" || base == certKeyFile || base == certFile {
		s.lastGID[base] = gid
	}
	return s.fakeSys.Lchown(p, uid, gid)
}

func (s *r28Sys) Probe(h proto.Health) error {
	if s.onProbe != nil {
		s.onProbe()
	}
	if s.failProbe {
		return errors.New("probe failed during migration")
	}
	return s.fakeSys.Probe(h)
}

func (s *r28Sys) Systemctl(args ...string) error {
	if len(args) >= 2 && args[0] == "start" && len(s.requireStartGID) > 0 {
		for base, wantGID := range s.requireStartGID {
			if got := s.lastGID[base]; got != wantGID {
				s.startErr = fmt.Errorf("systemctl start %s ran while %s had gid=%d want=%d", args[1], base, got, wantGID)
				return s.startErr
			}
		}
	}
	return s.fakeSys.Systemctl(args...)
}

func TestR28SwitchStaticStandaloneToSharedRollbackRestoresACMEAndTLS(t *testing.T) {
	f := newFake(t)
	ferryDir := filepath.Join(f.root, "ferry")
	ts := &r28Sys{
		fakeSys: f,
		users: map[string][2]int{
			"oldsvc":   {1001, 1001},
			"edgeuser": {2001, 2001},
		},
		lastGID: map[string]int{},
	}
	instances := map[string]*proto.SoftwareInstance{}
	helper := &Agent{Sys: ts, Out: io.Discard, req: &proto.Request{Proto: proto.Version, Root: f.root, FerryDir: ferryDir, Project: "demo", Target: "prod"}}
	in := setupHostingNginx(t, f, helper, instances, "edge", true)
	in.User = "edgeuser"

	runAg := func(cmd string, req *proto.Request) run {
		t.Helper()
		req.Proto, req.Root, req.Project, req.Target, req.Actor, req.FerryDir = proto.Version, f.root, "demo", "prod", "t", ferryDir
		var out bytes.Buffer
		ag := &Agent{Sys: ts, Out: &out, instanceLookup: helper.instanceLookup}
		code := ag.Run(cmd, req)
		return parseAgentRun(t, code, out.String())
	}

	tlsSpec := &proto.TLSSpec{
		Domains: []string{"shop.example.com"},
		Webroot: filepath.Join(helper.appMetaDir("web"), "acme-web"),
		CA:      "http://127.0.0.1:1/acme",
	}
	standalone := proto.AppSpec{
		Name:         "web",
		Type:         proto.TypeStatic,
		User:         "oldsvc",
		Unit:         "demo-web.service",
		UnitText:     ManagedMarker + "\n# project=demo app=web target=prod\n[Service]\nUser=oldsvc\nExecStart=/usr/local/lib/ferry/nginx/nginx -c nginx.conf\n",
		RuntimeNginx: "nginx",
		SitePort:     "443",
		NginxConf:    ManagedMarker + "\nevents {}\nhttp { server { listen 443 ssl; root /opt/running/www; } }\n",
		TLS:          tlsSpec,
		Health:       proto.Health{TCP: "127.0.0.1:web", TimeoutSec: 5},
		KeepReleases: 5,
	}
	f.appOf[standalone.Unit] = "web"
	f.appOf[in.Unit] = "web"
	if r := runAg("deploy", f.stage(t, []proto.AppSpec{standalone}, id1, map[string][]byte{"web": []byte("v1")})); r.code != 0 {
		t.Fatalf("deploy standalone v1 failed:\n%s", r.dump())
	}
	longChain, longKey := testLongValidCert(t, "shop.example.com", f.now)
	if err := helper.writeCert(helper.tlsDir("web"), longChain, longKey, 1001); err != nil {
		t.Fatal(err)
	}
	origACME, err := os.ReadFile(helper.acmeRecordPath("web"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. 独立 -> 共享迁移在 waitProbe 失败并回滚：
	//    - waitProbe 期间 ACME 记录必须尚未被改写为共享实例；
	//    - 回滚启动原 demo-web.service 之前必须已恢复 ACME 记录与 tls/ 属组至 oldsvc (1001)！
	shared := proto.AppSpec{
		Name:          "web",
		Type:          proto.TypeStatic,
		User:          "newdefault",
		NginxInstance: in.Name,
		SitePort:      "443",
		NginxConf:     ManagedMarker + "\nserver { listen 443 ssl; root /opt/running; }\n",
		TLS:           tlsSpec,
		Health:        proto.Health{HTTP: "http://127.0.0.1:18443/health", TimeoutSec: 1},
		KeepReleases:  5,
	}
	var acmeUnitDuringProbe string
	ts.failProbe = true
	ts.onProbe = func() {
		if raw, rerr := os.ReadFile(helper.acmeRecordPath("web")); rerr == nil {
			var rec acmeRecord
			if json.Unmarshal(raw, &rec) == nil {
				acmeUnitDuringProbe = rec.Unit
			}
		}
	}
	ts.requireStartGID = map[string]int{"tls": 1001, certKeyFile: 1001}

	rFail := runAg("deploy", f.stage(t, []proto.AppSpec{shared}, id2, map[string][]byte{"web": []byte("v2")}))
	if rFail.code == 0 {
		t.Fatalf("expected deploy to fail and roll back:\n%s", rFail.dump())
	}
	if ts.startErr != nil {
		t.Fatalf("TLS group ownership was not restored before starting old standalone unit: %v", ts.startErr)
	}
	if acmeUnitDuringProbe != standalone.Unit {
		t.Fatalf("tlsAfterStart must NOT overwrite ACME record before waitProbe succeeds: during probe unit=%q want=%q", acmeUnitDuringProbe, standalone.Unit)
	}
	afterRollbackACME, err := os.ReadFile(helper.acmeRecordPath("web"))
	if err != nil {
		t.Fatalf("acme record missing after rollback: %v", err)
	}
	if !bytes.Equal(afterRollbackACME, origACME) {
		t.Fatalf("acme record must be restored after rollback:\ngot:  %s\nwant: %s", afterRollbackACME, origACME)
	}
	if ts.lastGID["tls"] != 1001 || ts.lastGID[certKeyFile] != 1001 {
		t.Fatalf("final TLS gid after rollback must be 1001, got %+v", ts.lastGID)
	}
	if f.current("web") != id1 || f.unit(standalone.Unit).active != "active" {
		t.Fatalf("standalone unit not cleanly restored: cur=%q active=%q", f.current("web"), f.unit(standalone.Unit).active)
	}

	// 2. 独立 -> 共享迁移成功：waitProbe 通过后才调用 tlsAfterStart 更新 ACME 记录到共享实例
	ts.failProbe = false
	ts.requireStartGID = nil
	acmeUnitDuringProbe = ""
	if rOK := runAg("deploy", f.stage(t, []proto.AppSpec{shared}, id3, map[string][]byte{"web": []byte("v3")})); rOK.code != 0 {
		t.Fatalf("deploy standalone -> shared success failed:\n%s", rOK.dump())
	}
	if acmeUnitDuringProbe != standalone.Unit {
		t.Fatalf("ACME record should remain standalone unit during probe before commit, got %q", acmeUnitDuringProbe)
	}
	var finalRec acmeRecord
	rawFinal, err := os.ReadFile(helper.acmeRecordPath("web"))
	if err != nil || json.Unmarshal(rawFinal, &finalRec) != nil {
		t.Fatalf("read final acme record: err=%v raw=%s", err, rawFinal)
	}
	if finalRec.Unit != in.Unit || finalRec.User != "edgeuser" {
		t.Fatalf("successful migration must update ACME record to shared instance: got %+v", finalRec)
	}
}

// ---------------------------------------------------------------- R12

func TestR12PresentHTTPNoTOCTOUBothWebrootsAndSymlinkRejection(t *testing.T) {
	acctKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client := &acme.Client{Key: acctKey}
	chal := &acme.Challenge{Token: "r12_token_ABC-9"}

	root := t.TempDir()
	// 1. 新结构：root 所有的 .ferry/apps/<app>/acme-web
	ferryWebroot := filepath.Join(root, ".ferry", "apps", "web", "acme-web")
	clean1, err := presentHTTP(client, ferryWebroot, chal)
	if err != nil {
		t.Fatalf("presentHTTP(.ferry/apps/web/acme-web) failed: %v", err)
	}
	p1 := filepath.Join(ferryWebroot, ".well-known", "acme-challenge", chal.Token)
	if b, rerr := os.ReadFile(p1); rerr != nil || len(b) == 0 {
		t.Fatalf("expected challenge file at %s: err=%v", p1, rerr)
	}
	clean1()
	if exists(p1) {
		t.Fatal("cleanup did not remove challenge file in .ferry webroot")
	}

	// 2. 遗留结构：<appDir>/data/acme-web（模拟 <appDir> 归 root 0755，data/ 归非 root svc 0750）
	appDir := filepath.Join(root, "apps", "legacy")
	dataDir := filepath.Join(appDir, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	origOwnerOf := ancestorOwnerOf
	defer func() { ancestorOwnerOf = origOwnerOf }()
	ancestorOwnerOf = func(p string) (int, os.FileMode, error) {
		uid, m, err := origOwnerOf(p)
		if err != nil {
			return uid, m, err
		}
		if filepath.Clean(p) == filepath.Clean(dataDir) {
			return 1000, os.ModeDir | 0o750, nil // 非 root 服务用户所有
		}
		return uid, m, nil
	}
	legacyWebroot := filepath.Join(dataDir, "acme-web")
	clean2, err := presentHTTP(client, legacyWebroot, chal)
	if err != nil {
		t.Fatalf("presentHTTP(legacy data/acme-web) failed: %v", err)
	}
	p2 := filepath.Join(legacyWebroot, ".well-known", "acme-challenge", chal.Token)
	if b, rerr := os.ReadFile(p2); rerr != nil || len(b) == 0 {
		t.Fatalf("expected challenge file at %s: err=%v", p2, rerr)
	}
	clean2()

	// 3. 符号链接防御（含通过父 os.Root 阻断内部软链与外部软链）
	t.Run("symlinks", func(t *testing.T) {
		requireSymlinkSupport(t)

		// 3a. 遗留非 root 服务用户将 data/ 替换为符号链接指向 victimDir（在 root Docker 容器下模拟非 root 属主 uid=1000）
		victim := t.TempDir()
		evilApp := filepath.Join(root, "apps", "evil")
		_ = os.MkdirAll(evilApp, 0o755)
		evilData := filepath.Join(evilApp, "data")
		if err := os.Symlink(victim, evilData); err != nil {
			t.Fatal(err)
		}
		ancestorOwnerOf = func(p string) (int, os.FileMode, error) {
			uid, m, err := origOwnerOf(p)
			if err != nil {
				return uid, m, err
			}
			if filepath.Clean(p) == filepath.Clean(evilData) {
				return 1000, m, nil
			}
			return uid, m, nil
		}
		if _, err := presentHTTP(client, filepath.Join(evilData, "acme-web"), chal); err == nil {
			t.Fatal("presentHTTP must reject non-root symlinked parent data dir")
		}
		if exists(filepath.Join(victim, "acme-web")) {
			t.Fatal("presentHTTP created directory inside symlinked parent victim!")
		}

		// 3a-2. 叶子 webroot 目录 acme-web 本身被替换为符号链接（即便由 root 创建也必须无条件拒绝）
		ancestorOwnerOf = origOwnerOf
		leafVictim := t.TempDir()
		evilLeafApp := filepath.Join(root, "apps", "evil-leaf", "data")
		_ = os.MkdirAll(evilLeafApp, 0o755)
		if err := os.Symlink(leafVictim, filepath.Join(evilLeafApp, "acme-web")); err != nil {
			t.Fatal(err)
		}
		if _, err := presentHTTP(client, filepath.Join(evilLeafApp, "acme-web"), chal); err == nil {
			t.Fatal("presentHTTP must reject symlinked leaf acme-web dir")
		}
		if exists(filepath.Join(leafVictim, ".well-known")) {
			t.Fatal("presentHTTP created .well-known inside symlinked leaf victim!")
		}

		// 3b. safeOpenSubRoot 拒绝 root 内指向兄弟目录的内部符号链接
		parent := t.TempDir()
		_ = os.MkdirAll(filepath.Join(parent, "real-sibling"), 0o755)
		if err := os.Symlink("real-sibling", filepath.Join(parent, "inner-link")); err != nil {
			t.Fatal(err)
		}
		pr, err := safeOpenRoot(parent)
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		if sr, err := safeOpenSubRoot(pr, "inner-link"); err == nil {
			sr.Close()
			t.Fatal("safeOpenSubRoot must reject internal symlink inside parentRoot")
		}
		if sr, err := safeOpenSubRoot(pr, "real-sibling"); err != nil {
			t.Fatalf("safeOpenSubRoot failed on valid real subdir: %v", err)
		} else {
			sr.Close()
		}
	})
}

// ---------------------------------------------------------------- R13

func TestR13OpenHostingSitesRootUsesDirRootOpenRootAndRejectsSymlinks(t *testing.T) {
	instDir := filepath.Join(t.TempDir(), "ngx1")
	_ = os.MkdirAll(instDir, 0o755)
	in := &proto.SoftwareInstance{
		Name: "ngx1", Kind: "nginx", Dir: instDir, Unit: "ferry-sw-ngx1.service", User: "nginx",
		Hosting: &proto.NginxHosting{
			Binary: filepath.Join(instDir, "sbin", "nginx"),
			Prefix: instDir,
			Config: filepath.Join(instDir, "nginx.conf"),
			Sites:  filepath.Join(instDir, "sites"),
		},
	}

	// 1. sites 尚未存在时 create=false 返回 os.ErrNotExist，create=true 安全创建并打开
	if _, err := openHostingSitesRoot(in, false); !os.IsNotExist(err) {
		t.Fatalf("openHostingSitesRoot(create=false) missing sites want ErrNotExist, got %v", err)
	}
	r1, err := openHostingSitesRoot(in, true)
	if err != nil {
		t.Fatalf("openHostingSitesRoot(create=true) failed: %v", err)
	}
	if err := writeHostingSiteFile(r1, "ferry-a.conf", []byte(ManagedMarker+"\nserver {}\n")); err != nil {
		r1.Close()
		t.Fatalf("writeHostingSiteFile failed: %v", err)
	}
	r1.Close()

	r2, err := openHostingSitesRoot(in, false)
	if err != nil {
		t.Fatalf("openHostingSitesRoot(create=false) existing sites failed: %v", err)
	}
	got, err := readHostingSiteFile(r2, "ferry-a.conf")
	r2.Close()
	if err != nil || !strings.Contains(string(got), "server {}") {
		t.Fatalf("readHostingSiteFile failed: got=%q err=%v", got, err)
	}

	// 2. 拒绝实例目录内的内部符号链接（sites -> sibling）与越界符号链接（sites -> outside）
	t.Run("internal_symlink_rejected", func(t *testing.T) {
		requireSymlinkSupport(t)
		_ = os.RemoveAll(in.Hosting.Sites)
		_ = os.MkdirAll(filepath.Join(instDir, "conf-sibling"), 0o755)
		if err := os.Symlink("conf-sibling", in.Hosting.Sites); err != nil {
			t.Fatal(err)
		}
		if sr, err := openHostingSitesRoot(in, true); err == nil {
			sr.Close()
			t.Fatal("openHostingSitesRoot(create=true) must reject internal symlink sites -> conf-sibling")
		}
		if sr, err := openHostingSitesRoot(in, false); err == nil {
			sr.Close()
			t.Fatal("openHostingSitesRoot(create=false) must reject internal symlink sites -> conf-sibling")
		}
	})
}

// ---------------------------------------------------------------- R46

type r46LockHookSys struct {
	*fakeSys
	onLock func()
	users  []string
}

func (s *r46LockHookSys) Lock(string, time.Duration) (func(), error) {
	if s.onLock != nil {
		s.onLock()
	}
	return func() {}, nil
}

func (s *r46LockHookSys) LookupUser(name string) (int, int, error) {
	s.users = append(s.users, name)
	return s.fakeSys.LookupUser(name)
}

func TestR46RenewStaticRecordReReadsAfterLock(t *testing.T) {
	t.Run("deleted_before_lock_skips_cleanly", func(t *testing.T) {
		f := newFake(t)
		var out bytes.Buffer
		ls := &r46LockHookSys{fakeSys: f}
		a := &Agent{Sys: ls, Out: &out, Plain: true, req: &proto.Request{Root: f.root, FerryDir: f.root}, appRoots: map[string]string{}}
		stale := acmeRecord{
			App: "web", Unit: "demo-web.service", User: "svc",
			TLS: proto.TLSSpec{Domains: []string{"old.example.com"}, CA: "https://127.0.0.1:1/bad"},
		}
		_ = os.MkdirAll(filepath.Dir(a.acmeRecordPath("web")), 0o700)
		b, _ := json.Marshal(stale)
		_ = os.WriteFile(a.acmeRecordPath("web"), b, 0o600)

		// 模拟部署在扫描与获取锁之间移除了 HTTPS 记录
		ls.onLock = func() {
			_ = os.Remove(a.acmeRecordPath("web"))
		}
		if err := a.renewStaticRecord(stale, true); err != nil {
			t.Fatalf("deleted acme record before lock must skip cleanly, got err=%v", err)
		}
		if len(ls.users) != 0 {
			t.Fatalf("deleted record must not proceed to ensureCert/LookupUser, users=%v", ls.users)
		}
	})

	t.Run("updated_before_lock_uses_fresh_record", func(t *testing.T) {
		f := newFake(t)
		var out bytes.Buffer
		ls := &r46LockHookSys{fakeSys: f}
		a := &Agent{Sys: ls, Out: &out, Plain: true, req: &proto.Request{Root: f.root, FerryDir: f.root}, appRoots: map[string]string{}}

		// 已装有 new.example.com 的 90 天有效证书
		longChain, longKey := testLongValidCert(t, "new.example.com", f.now)
		if err := a.writeCert(a.tlsDir("web"), longChain, longKey, 1000); err != nil {
			t.Fatal(err)
		}

		stale := acmeRecord{
			App: "web", Unit: "old.service", User: "olduser",
			TLS: proto.TLSSpec{Domains: []string{"old.example.com"}, CA: "https://127.0.0.1:1/must-not-dial"},
		}
		fresh := acmeRecord{
			App: "web", Unit: "new.service", User: "freshuser",
			TLS: proto.TLSSpec{Domains: []string{"new.example.com"}, CA: "https://127.0.0.1:1/must-not-dial"},
		}
		_ = os.MkdirAll(filepath.Dir(a.acmeRecordPath("web")), 0o700)
		sb, _ := json.Marshal(stale)
		_ = os.WriteFile(a.acmeRecordPath("web"), sb, 0o600)

		// 模拟部署在扫描与获取锁之间将域名更新为 new.example.com
		ls.onLock = func() {
			fb, _ := json.Marshal(fresh)
			_ = os.WriteFile(a.acmeRecordPath("web"), fb, 0o600)
		}
		// 若错误地使用了 stale（old.example.com），会与证书域名不匹配进而尝试拨号 CA 失败；
		// 正确重读 fresh（new.example.com）后，needCert 返回 false，零网络直接返回 nil！
		if err := a.renewStaticRecord(stale, false); err != nil {
			t.Fatalf("renewStaticRecord must use freshly read record after lock, got err=%v", err)
		}
		if !strings.Contains(out.String(), "new.example.com") {
			t.Fatalf("expected renewal log to reference fresh domain, out=%s", out.String())
		}
	})

	t.Run("switched_to_backend_before_lock_skips", func(t *testing.T) {
		f := newFake(t)
		ls := &r46LockHookSys{fakeSys: f}
		a := &Agent{Sys: ls, Out: io.Discard, Plain: true, req: &proto.Request{Root: f.root, FerryDir: f.root}, appRoots: map[string]string{}}
		stale := acmeRecord{App: "web", Unit: "old.service", User: "svc", TLS: proto.TLSSpec{Domains: []string{"a.example.com"}}}
		_ = os.MkdirAll(filepath.Dir(a.acmeRecordPath("web")), 0o700)
		ls.onLock = func() {
			fb, _ := json.Marshal(acmeRecord{App: "web", Unit: "backend.service", User: "svc", Backend: true, TLS: stale.TLS})
			_ = os.WriteFile(a.acmeRecordPath("web"), fb, 0o600)
		}
		if err := a.renewStaticRecord(stale, true); err != nil {
			t.Fatalf("record switched to Backend=true must skip cleanly, got %v", err)
		}
	})
}

// ---------------------------------------------------------------- R10 + R19

func TestR10R19LogTailSafeFollowOffsetAndRotatedSymlinks(t *testing.T) {
	// R10: 已有非通配符应用日志 follow=true 不得下发裸 tail -F 命令，改由 Stream=true + FollowOffset=size+1
	f := newFake(t)
	s := logApp()
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{"Job": []byte("v1")})); r.code != 0 {
		t.Fatalf("deploy failed:\n%s", r.dump())
	}
	payload := "alpha\nbeta\ngamma\n"
	writeLog(t, f, "Job", "logs/app.log", payload)

	r := exec1(t, f, "logtail", &proto.Request{
		Apps:      []proto.AppSpec{s},
		LogFile:   "logs/app.log",
		LogFollow: true,
		Lines:     50,
	})
	if r.code != proto.CodeOK {
		t.Fatalf("logtail existing file follow failed:\n%s", r.dump())
	}
	var tail proto.LogTail
	if err := json.Unmarshal(r.result.Data, &tail); err != nil {
		t.Fatalf("unmarshal LogTail: %v", err)
	}
	if tail.Follow != "" {
		t.Fatalf("R10 violation: existing log follow must NOT emit raw Follow command, got %q", tail.Follow)
	}
	if !tail.Stream {
		t.Fatalf("R10: expected Stream=true for existing non-glob log follow, got %+v", tail)
	}
	wantPath := path.Join(tail.Run.Dir, "logs/app.log")
	if tail.Path != wantPath {
		t.Fatalf("Path=%q want %q", tail.Path, wantPath)
	}
	wantOff := int64(len(payload)) + 1
	if tail.FollowOffset != wantOff {
		t.Fatalf("FollowOffset=%d want %d", tail.FollowOffset, wantOff)
	}
	if tail.Text.File != "logs/app.log" || len(tail.Text.Lines) != 3 || tail.Text.Lines[2] != "gamma" {
		t.Fatalf("initial lines mismatch: %+v", tail.Text)
	}

	// 空文件偏移应为 1
	writeLog(t, f, "Job", "logs/empty.log", "")
	rEmpty := exec1(t, f, "logtail", &proto.Request{Apps: []proto.AppSpec{s}, LogFile: "logs/empty.log", LogFollow: true, Lines: 50})
	if rEmpty.code != proto.CodeOK {
		t.Fatalf("logtail empty file follow failed:\n%s", rEmpty.dump())
	}
	var tailEmpty proto.LogTail
	_ = json.Unmarshal(rEmpty.result.Data, &tailEmpty)
	if !tailEmpty.Stream || tailEmpty.Follow != "" || tailEmpty.FollowOffset != 1 {
		t.Fatalf("empty file follow expected Stream=true Follow='' FollowOffset=1, got %+v", tailEmpty)
	}

	// R19-1: validateLogGlobTargets 与 logtail 对通配符中的叶子轮转软链（current.log -> server.log）必须安全跳过而非中止
	t.Run("R19_symlinks", func(t *testing.T) {
		requireSymlinkSupport(t)
		a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}
		runDir := a.releaseDir(s.Name, id1)
		if _, err := os.Stat(filepath.Join(runDir, "logs")); err != nil {
			// 使用实际 run.Dir（可能是 shared/data）
			runDir = filepath.FromSlash(tail.Run.Dir)
		}
		realLog := filepath.Join(runDir, "logs", "server-2026-12-29.log")
		_ = os.WriteFile(realLog, []byte("ok\n"), 0o644)
		if err := os.Symlink(realLog, filepath.Join(runDir, "logs", "current.log")); err != nil {
			t.Fatal(err)
		}
		rGlob := exec1(t, f, "logtail", &proto.Request{Apps: []proto.AppSpec{s}, LogFile: "logs/*.log", LogFollow: true})
		if rGlob.code != proto.CodeOK {
			t.Fatalf("R19: glob logtail with rotated leaf symlink current.log must succeed:\n%s", rGlob.dump())
		}
		// 但中间通配符软链目录必须继续拒绝
		outside := t.TempDir()
		_ = os.WriteFile(filepath.Join(outside, "leak.log"), []byte("secret\n"), 0o644)
		if err := os.Symlink(outside, filepath.Join(runDir, "logs", "sub-link")); err != nil {
			t.Fatal(err)
		}
		if err := validateLogGlobTargets(runDir, "logs/*/*.log"); err == nil {
			t.Fatal("validateLogGlobTargets must still reject intermediate wildcard symlink directory")
		}

		// R19-2: validateExternalDiagLog 允许 root 所有的祖先数据盘软链（如 /var/log -> /mnt/data/log）与通配符叶子轮转软链，
		//        同时拒绝非 root 祖先软链与非通配符叶子软链。
		extBase := t.TempDir()
		realDataLog := filepath.Join(extBase, "mnt-data-log", "app")
		_ = os.MkdirAll(realDataLog, 0o755)
		_ = os.WriteFile(filepath.Join(realDataLog, "server.log"), []byte("hi\n"), 0o644)
		_ = os.Symlink(filepath.Join(realDataLog, "server.log"), filepath.Join(realDataLog, "current.log"))

		varLogLink := filepath.Join(extBase, "var-log-link")
		if err := os.Symlink(filepath.Join(extBase, "mnt-data-log"), varLogLink); err != nil {
			t.Fatal(err)
		}

		// 模拟 root 所有且不可写的祖先链（/ -> ... -> var-log-link）
		origOwnerOf := ancestorOwnerOf
		defer func() { ancestorOwnerOf = origOwnerOf }()
		ancestorOwnerOf = func(p string) (int, os.FileMode, error) {
			st, err := os.Lstat(p)
			if err != nil {
				return 0, 0, err
			}
			if st.Mode()&os.ModeSymlink != 0 {
				return 0, os.ModeSymlink | 0o777, nil // root 所有的系统软链
			}
			return 0, os.ModeDir | 0o755, nil // root 所有不可组/其他写的祖先目录
		}
		if err := validateExternalDiagLog(filepath.Join(varLogLink, "app", "server.log")); err != nil {
			t.Fatalf("R19: validateExternalDiagLog must allow root-owned ancestor symlink: %v", err)
		}
		if err := validateExternalDiagLog(filepath.Join(varLogLink, "app", "*.log")); err != nil {
			t.Fatalf("R19: validateExternalDiagLog must allow glob with rotated leaf symlink under root-owned ancestor: %v", err)
		}
		// 非通配符直接叶子软链仍必须拒绝
		if err := validateExternalDiagLog(filepath.Join(varLogLink, "app", "current.log")); err == nil {
			t.Fatal("validateExternalDiagLog must still reject direct non-glob leaf symlink")
		}

		// 模拟非 root 拥有的祖先软链：必须拒绝
		ancestorOwnerOf = func(p string) (int, os.FileMode, error) {
			if _, err := os.Lstat(p); err != nil {
				return 0, 0, err
			}
			if filepath.Clean(p) == filepath.Clean(varLogLink) {
				return 1000, os.ModeSymlink | 0o777, nil
			}
			return 0, os.ModeDir | 0o755, nil
		}
		if err := validateExternalDiagLog(filepath.Join(varLogLink, "app", "server.log")); err == nil {
			t.Fatal("validateExternalDiagLog must reject non-root ancestor symlink")
		}
	})

	// R19-3: 跨平台（无需 symlink 权限）直接验证 checkAncestorsNoUntrustedSymlink 与 validateExternalDiagLog 对模拟 root 软链祖先与非 root 软链祖先的裁决
	t.Run("R19_ancestor_symlink_policy_cross_platform", func(t *testing.T) {
		extDir := filepath.Join(t.TempDir(), "var-log", "app")
		_ = os.MkdirAll(extDir, 0o755)
		logFile := filepath.Join(extDir, "app.log")
		_ = os.WriteFile(logFile, []byte("hello\n"), 0o644)
		varLogDir := filepath.Dir(extDir)

		origOwnerOf := ancestorOwnerOf
		defer func() { ancestorOwnerOf = origOwnerOf }()

		// 模拟 var-log 为 root 所有的系统/数据盘软链，上级均为 root 0755
		ancestorOwnerOf = func(p string) (int, os.FileMode, error) {
			if filepath.Clean(p) == filepath.Clean(varLogDir) {
				return 0, os.ModeSymlink | 0o777, nil
			}
			return 0, os.ModeDir | 0o755, nil
		}
		if err := validateExternalDiagLog(logFile); err != nil {
			t.Fatalf("root-owned ancestor symlink must be allowed in validateExternalDiagLog: %v", err)
		}

		// 模拟 var-log 为非 root 用户拥有的软链 -> 必须拒绝
		ancestorOwnerOf = func(p string) (int, os.FileMode, error) {
			if filepath.Clean(p) == filepath.Clean(varLogDir) {
				return 1000, os.ModeSymlink | 0o777, nil
			}
			return 0, os.ModeDir | 0o755, nil
		}
		if err := validateExternalDiagLog(logFile); err == nil {
			t.Fatal("non-root ancestor symlink must be rejected in validateExternalDiagLog")
		}
	})
}

// ---------------------------------------------------------------- R37

func TestR37DockerLayerVerifiedSidecarFastPathBitrotAndPurge(t *testing.T) {
	f := newFake(t)
	ag := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}}
	_ = os.MkdirAll(ag.meta(), 0o755)
	cacheDir, err := ag.ensureDockerLayerCache()
	if err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	_ = os.MkdirAll(filepath.Join(stage, "docker-layers"), 0o755)

	layerGz, layerDiff, layerBlob := makeTestGzipLayer(t, strings.Repeat("base-image-layer-payload-", 256))
	stageRel := filepath.Join(stage, "docker-layers", layerDiff+".tar.gz")
	if err := os.WriteFile(stageRel, layerGz, 0o644); err != nil {
		t.Fatal(err)
	}

	stageRoot, err := safeOpenRoot(stage)
	if err != nil {
		t.Fatal(err)
	}
	defer stageRoot.Close()
	cacheRoot, err := safeOpenRoot(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	defer cacheRoot.Close()

	// 1. promoteDockerLayer 成功后应原子写入 .tar.gz.verified 侧车
	layer := proto.DockerPlanLayer{DiffID: layerDiff, BlobSHA256: layerBlob, Size: int64(len(layerGz)), Reused: false}
	if err := promoteDockerLayer(stageRoot, cacheRoot, cacheDir, layer); err != nil {
		t.Fatalf("promoteDockerLayer failed: %v", err)
	}
	sidecarPath := filepath.Join(cacheDir, dockerLayerVerifiedName(layerDiff))
	meta, ok := readDockerLayerVerifiedMeta(cacheRoot, layerDiff)
	if !ok || meta.DiffID != layerDiff || meta.BlobSHA256 != layerBlob || meta.Size != int64(len(layerGz)) {
		t.Fatalf("unexpected sidecar meta: ok=%v meta=%+v", ok, meta)
	}

	// 2. 热路径 verifyCachedDockerLayer 命中侧车快路径，零 gunzip CPU 调用
	gunzips := 0
	origHook := onDockerLayerGunzip
	onDockerLayerGunzip = func(string) { gunzips++ }
	defer func() { onDockerLayerGunzip = origHook }()

	if err := verifyCachedDockerLayer(cacheRoot, layerDiff); err != nil {
		t.Fatalf("fast-path verifyCachedDockerLayer failed: %v", err)
	}
	if gunzips != 0 {
		t.Fatalf("fast-path verifyCachedDockerLayer must skip gunzip, got gunzips=%d", gunzips)
	}

	// 3. 位翻转（同大小修改 1 字节）必须被压缩态 SHA-256 100% 捕获
	layerPath := filepath.Join(cacheDir, layerDiff+".tar.gz")
	corrupted := append([]byte(nil), layerGz...)
	corrupted[len(corrupted)/2] ^= 0xff
	if err := os.WriteFile(layerPath, corrupted, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyCachedDockerLayer(cacheRoot, layerDiff); err == nil {
		t.Fatal("fast-path verifyCachedDockerLayer must catch 1-byte bitrot via compressed SHA-256")
	}
	if gunzips != 0 {
		t.Fatalf("bitrot should be caught before gunzip, got gunzips=%d", gunzips)
	}

	// 4. 截断文件必须立即捕获
	if err := os.WriteFile(layerPath, layerGz[:len(layerGz)-5], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyCachedDockerLayer(cacheRoot, layerDiff); err == nil {
		t.Fatal("fast-path verifyCachedDockerLayer must catch truncation")
	}

	// 5. 侧车缺失时回退全量 gunzip + DiffID 深检，并在通过后自动补写侧车供下次快路径命中
	if err := os.WriteFile(layerPath, layerGz, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sidecarPath); err != nil {
		t.Fatal(err)
	}
	if err := verifyCachedDockerLayer(cacheRoot, layerDiff); err != nil {
		t.Fatalf("fallback gunzip verify failed: %v", err)
	}
	if gunzips != 1 {
		t.Fatalf("missing sidecar must trigger 1 fallback gunzip, got %d", gunzips)
	}
	if !exists(sidecarPath) {
		t.Fatal("fallback verify must repopulate .verified sidecar")
	}
	if err := verifyCachedDockerLayer(cacheRoot, layerDiff); err != nil {
		t.Fatalf("second verify after repopulate failed: %v", err)
	}
	if gunzips != 1 {
		t.Fatalf("second verify should hit repopulated sidecar without gunzip, got gunzips=%d", gunzips)
	}

	// 6. purgeBadDockerLayers 损坏时必须同时清理 .tar.gz 与 .tar.gz.verified 侧车
	if err := os.WriteFile(layerPath, corrupted, 0o644); err != nil {
		t.Fatal(err)
	}
	purged := ag.purgeBadDockerLayers("api", cacheRoot, []string{layerDiff})
	if len(purged) != 1 {
		t.Fatalf("expected 1 purged layer, got %v", purged)
	}
	if exists(layerPath) || exists(sidecarPath) {
		t.Fatalf("purgeBadDockerLayers must remove both layer and sidecar: layer=%v sidecar=%v", exists(layerPath), exists(sidecarPath))
	}

	// 7. pruneDockerLayerCache 清理孤儿侧车，并在 LRU 驱逐层时同步删除其侧车
	oldCap := dockerLayerCacheCap
	dockerLayerCacheCap = 10
	defer func() { dockerLayerCacheCap = oldCap }()

	orphanDiff := strings.Repeat("a", 64)
	orphanSidecar := filepath.Join(cacheDir, dockerLayerVerifiedName(orphanDiff))
	_ = os.WriteFile(orphanSidecar, []byte(`{"diffId":"`+orphanDiff+`","blobSha256":"`+orphanDiff+`","size":10}`), 0o600)
	_ = os.WriteFile(layerPath, layerGz, 0o644)
	_ = writeDockerLayerVerifiedMeta(cacheRoot, cacheDir, meta)

	ag.pruneDockerLayerCache()
	if exists(orphanSidecar) {
		t.Fatal("pruneDockerLayerCache must clean up orphaned .verified sidecar")
	}
	if exists(layerPath) || exists(sidecarPath) {
		t.Fatalf("pruneDockerLayerCache must remove evicted layer and its sidecar: layer=%v sidecar=%v", exists(layerPath), exists(sidecarPath))
	}
}

// ---------------------------------------------------------------- R45

func TestR45DeliveryPolicyAndLabelNormalizeS3Prefix(t *testing.T) {
	base := proto.BackupUpload{
		Endpoint:   "https://s3.example.com",
		Bucket:     "backups",
		Region:     "us-east-1",
		Prefix:     "ferry/prod/",
		PathStyle:  true,
		Encrypt:    true,
		Recipients: []string{"age1a", "age1b"},
	}
	wantPolicy := deliveryPolicy(&base)
	wantLabel := deliveryLabel(&base)

	for _, variant := range []string{
		"ferry//prod/",
		"ferry/prod",
		"/ferry/./prod/",
		"  ferry///prod//  ",
		`ferry\prod\`,
	} {
		u := base
		u.Prefix = variant
		if got := deliveryPolicy(&u); got != wantPolicy {
			t.Fatalf("deliveryPolicy(%q) = %s, want %s", variant, got, wantPolicy)
		}
		if got := deliveryLabel(&u); got != wantLabel {
			t.Fatalf("deliveryLabel(%q) = %q, want %q", variant, got, wantLabel)
		}
		q := []pendingUpload{{Item: "db", File: "db-1.sql.gz", Policy: wantPolicy, Destination: wantLabel}}
		if tok, lines := deliveryChanges(q, []proto.BackupItem{{Name: "db", Upload: &u}}); tok != "" || len(lines) != 0 {
			t.Fatalf("normalizing prefix %q -> %q must not trigger policy change: tok=%q lines=%v", base.Prefix, variant, tok, lines)
		}
	}

	diff := base
	diff.Prefix = "ferry/staging/"
	if deliveryPolicy(&diff) == wantPolicy {
		t.Fatal("different logical prefix must still produce distinct deliveryPolicy")
	}
}

// ---------------------------------------------------------------- R52

func TestR52FirewallFinishMultiSourceRetainsIPv6OpenWarning(t *testing.T) {
	// 1. 双栈 UFW：3306 端口配置 2 个 IPv4 来源白名单 + IPv6 全网放行 -> 保留「；IPv6 全部放行」
	ufwOut := `Status: active
Default: deny (incoming), allow (outgoing), disabled (routed)

To                         Action      From
--                         ------      ----
3306/tcp                   ALLOW IN    10.0.0.1
3306/tcp                   ALLOW IN    10.0.0.2
3306/tcp (v6)              ALLOW IN    Anywhere (v6)
5432/tcp                   ALLOW IN    10.0.0.1
5432/tcp                   ALLOW IN    10.0.0.2
`
	sc := &fwScan{proc: t.TempDir(), run: fakeRun(map[string]string{
		"firewall-cmd": "none",
		"ufw status":   ufwOut,
	})}
	st := sc.firewall()
	rep := &proto.PortReport{}
	byKey := map[string]*proto.PortInfo{
		"3306/tcp": {Port: 3306, Proto: "tcp", Listen: []string{"*"}},
		"5432/tcp": {Port: 5432, Proto: "tcp", Listen: []string{"*"}},
	}
	rep, _ = sc.finish(rep, st, byKey, false, nil)
	byPort := map[int]proto.PortInfo{}
	for _, p := range rep.Ports {
		byPort[p.Port] = p
	}
	p3306 := byPort[3306]
	if p3306.Firewall != "partial" || len(p3306.Sources) != 2 {
		t.Fatalf("3306/tcp unexpected state/sources: %+v", p3306)
	}
	if !strings.Contains(p3306.Rule, "3306/tcp 只允许 10.0.0.1 等 2 个来源") || !strings.Contains(p3306.Rule, "；IPv6 全部放行") {
		t.Fatalf("R52: dual-stack multi-source port rule must retain '；IPv6 全部放行', got %q", p3306.Rule)
	}
	p5432 := byPort[5432]
	if p5432.Firewall != "partial" || strings.Contains(p5432.Rule, "IPv6 全部放行") {
		t.Fatalf("5432/tcp (IPv6 blocked) must not show IPv6 open warning, got %+v", p5432)
	}

	// 2. 双栈 iptables：2 个全局 IPv4 来源白名单 + IPv6 全网放行 -> 保留「；IPv6 全部放行」
	v4 := "-P INPUT DROP\n-A INPUT -s 10.0.0.1/32 -j ACCEPT\n-A INPUT -s 10.0.0.2/32 -j ACCEPT\n"
	v6 := "-P INPUT DROP\n-A INPUT -p tcp -m tcp --dport 6379 -j ACCEPT\n"
	scIpt := &fwScan{proc: t.TempDir()}
	stIpt := scIpt.iptablesState(v4, v6, nil, nil, nil, nil)
	rep2, _ := scIpt.finish(&proto.PortReport{}, stIpt, map[string]*proto.PortInfo{
		"6379/tcp": {Port: 6379, Proto: "tcp", Listen: []string{"*"}},
	}, false, nil)
	if len(rep2.Ports) != 1 {
		t.Fatalf("unexpected ports: %+v", rep2.Ports)
	}
	p6379 := rep2.Ports[0]
	if p6379.Firewall != "partial" || !strings.Contains(p6379.Rule, "所有端口 只允许 10.0.0.1/32 等 2 个来源") || !strings.Contains(p6379.Rule, "；IPv6 全部放行") {
		t.Fatalf("R52: dual-stack global multi-source rule must retain '；IPv6 全部放行', got %+v", p6379)
	}
}
