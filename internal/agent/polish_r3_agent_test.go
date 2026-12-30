package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

// ---------------------------------------------------------------- Item 2: rollbackStaticToStandalone

type tlsOrderFakeSys struct {
	*fakeSys
	userGIDs      map[string]int
	lchownLog     []string
	lastGID       map[string]int
	requireReload map[string]int // key: certKeyFile base -> required GID during shared nginx reload/check
	acmeMutate    func()
	mutated       bool
}

func (s *tlsOrderFakeSys) LookupUser(name string) (int, int, error) {
	if gid, ok := s.userGIDs[name]; ok {
		return gid, gid, nil
	}
	return s.fakeSys.LookupUser(name)
}

func (s *tlsOrderFakeSys) Lchown(p string, uid, gid int) error {
	base := filepath.Base(p)
	s.lchownLog = append(s.lchownLog, fmt.Sprintf("%s:%d", base, gid))
	if s.lastGID == nil {
		s.lastGID = map[string]int{}
	}
	s.lastGID[base] = gid
	return s.fakeSys.Lchown(p, uid, gid)
}

func (s *tlsOrderFakeSys) Systemctl(args ...string) error {
	if len(args) >= 2 && args[0] == "restart" && s.acmeMutate != nil && !s.mutated {
		s.mutated = true
		s.acmeMutate()
	}
	if len(args) >= 2 && args[0] == "reload" {
		for base, wantGID := range s.requireReload {
			if got := s.lastGID[base]; got != wantGID {
				return fmt.Errorf("reload %s failed: %s gid=%d want=%d (permission denied)", args[1], base, got, wantGID)
			}
		}
	}
	return s.fakeSys.Systemctl(args...)
}

func (s *tlsOrderFakeSys) Shell(cmd string, d time.Duration) (string, error) {
	if strings.Contains(cmd, " -t") {
		for base, wantGID := range s.requireReload {
			if got := s.lastGID[base]; got != wantGID {
				return "nginx: [emerg] cannot load certificate key: Permission denied", fmt.Errorf("nginx -t failed: %s gid=%d want=%d", base, got, wantGID)
			}
		}
	}
	return s.fakeSys.Shell(cmd, d)
}

func TestR3RollbackStaticToStandaloneRestoresTLSOwnershipAndACME(t *testing.T) {
	f := newFake(t)
	ts := &tlsOrderFakeSys{
		fakeSys:  f,
		userGIDs: map[string]int{"svc": 1000, "usera": 2001},
		lastGID:  map[string]int{},
	}
	ferryDir := filepath.Join(f.root, "ferry")
	instances := map[string]*proto.SoftwareInstance{}
	helper := &Agent{
		Sys: ts, Out: io.Discard,
		req:      &proto.Request{Root: f.root, FerryDir: ferryDir, Project: "demo", Target: "prod"},
		appRoots: map[string]string{},
	}
	in := setupHostingNginx(t, f, helper, instances, "edge", true)
	in.User = "usera"

	runAg := func(cmd string, req *proto.Request) run {
		t.Helper()
		req.Proto, req.Root, req.Project, req.Target, req.Actor, req.FerryDir = proto.Version, f.root, "demo", "prod", "t", ferryDir
		var out bytes.Buffer
		ag := &Agent{Sys: ts, Out: &out, instanceLookup: helper.instanceLookup}
		code := ag.Run(cmd, req)
		return parseAgentRun(t, code, out.String())
	}

	tlsSpec := &proto.TLSSpec{Domains: []string{"web.example.com"}, Webroot: filepath.Join(f.root, "acme-web"), CA: "http://127.0.0.1:1/acme"}
	// v1：独立 Ferry Nginx（User=svc，gid=1000）
	standalone := proto.AppSpec{
		Name:         "web",
		Type:         proto.TypeStatic,
		User:         "svc",
		Unit:         "demo-web.service",
		UnitText:     ManagedMarker + "\n# project=demo app=web target=prod\n[Service]\nUser=svc\nExecStart=/usr/local/lib/ferry/nginx/nginx -c nginx.conf\n",
		RuntimeNginx: "nginx",
		SitePort:     "443",
		NginxConf:    "# 由 ferry 生成（project=demo app=web target=prod）\nevents {}\nhttp { server { listen 443 ssl; root /opt/running/www; } }\n",
		TLS:          tlsSpec,
		Health:       proto.Health{TCP: "127.0.0.1:web", TimeoutSec: 5},
		KeepReleases: 5,
	}
	f.appOf[standalone.Unit] = "web"
	f.appOf[in.Unit] = "web"
	if r := runAg("deploy", f.stage(t, []proto.AppSpec{standalone}, id1, map[string][]byte{"web": []byte("<h1>standalone</h1>")})); r.code != 0 {
		t.Fatalf("deploy standalone v1 failed:\n%s", r.dump())
	}

	// v2：迁移到共享 Nginx 实例 edge（User=usera，gid=2001）
	shared := proto.AppSpec{
		Name:          "web",
		Type:          proto.TypeStatic,
		NginxInstance: in.Name,
		SitePort:      "443",
		NginxConf:     ManagedMarker + "\nserver { listen 443 ssl; root /opt/running; }\n",
		TLS:           tlsSpec,
		Health:        proto.Health{TCP: "127.0.0.1:web", TimeoutSec: 5},
		KeepReleases:  5,
	}
	if r := runAg("deploy", f.stage(t, []proto.AppSpec{shared}, id2, map[string][]byte{"web": []byte("<h1>shared</h1>")})); r.code != 0 {
		t.Fatalf("deploy shared v2 failed:\n%s", r.dump())
	}

	// 写入指向共享实例 edge（usera）的 ACME 续期记录
	origACME, err := json.Marshal(acmeRecord{App: "web", Unit: in.Unit, User: in.User, TLS: *tlsSpec})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(helper.acmeRecordPath("web")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helper.acmeRecordPath("web"), origACME, 0o600); err != nil {
		t.Fatal(err)
	}

	// 模拟独立 Nginx 启动失败，同时：
	// 1) 启动前模拟 ACME 记录被改写，验证 restoreShared 会完整还原；
	// 2) 严格要求恢复阶段 reloadHosting(sharedInst) 前 privkey.pem 与 tls 目录属组已经回到 usera (2001)！
	f.unitBad[standalone.Unit] = true
	ts.lchownLog = nil
	ts.requireReload = map[string]int{certKeyFile: 2001, "tls": 2001}
	ts.acmeMutate = func() {
		_ = os.WriteFile(helper.acmeRecordPath("web"), []byte(`{"app":"web","unit":"demo-web.service","user":"svc"}`), 0o600)
	}

	r := runAg("rollback", &proto.Request{Apps: []proto.AppSpec{shared}, To: id1})
	if r.code == 0 {
		t.Fatal("expected rollback to fail when standalone unit crashes")
	}
	if strings.Contains(r.result.Msg, "恢复回滚前共享 Nginx 状态也失败") {
		t.Fatalf("restoreShared failed (TLS ownership was not restored before reloadHosting?): %s", r.result.Msg)
	}

	// 验证 tlsPrepare 先将 privkey.pem 改为 svc(1000)，随后 restoreShared 恢复为 usera(2001)
	sawSvc, sawRestoredUserA := false, false
	for _, entry := range ts.lchownLog {
		if entry == certKeyFile+":1000" {
			sawSvc = true
		}
		if sawSvc && entry == certKeyFile+":2001" {
			sawRestoredUserA = true
		}
	}
	if !sawSvc || !sawRestoredUserA {
		t.Fatalf("expected privkey.pem chowned 1000 -> 2001, log=%v", ts.lchownLog)
	}
	if ts.lastGID[certKeyFile] != 2001 || ts.lastGID["tls"] != 2001 {
		t.Fatalf("final TLS gid must be 2001 (usera), got %+v", ts.lastGID)
	}

	// 验证 ACME 续期记录恢复为回滚前的共享实例记录
	gotACME, err := os.ReadFile(helper.acmeRecordPath("web"))
	if err != nil {
		t.Fatalf("acme record missing after failed rollback: %v", err)
	}
	if !bytes.Equal(gotACME, origACME) {
		t.Fatalf("acme record not restored:\ngot:  %s\nwant: %s", gotACME, origACME)
	}
	if f.current("web") != id2 || !exists(helper.nginxSitePath(&shared, in)) {
		t.Fatalf("shared nginx state not restored cleanly: cur=%s", f.current("web"))
	}
}

func TestR3RollbackStaticToStandaloneHostingValidationAndRootHardening(t *testing.T) {
	setup := func(t *testing.T) (*fakeSys, *Agent, *proto.SoftwareInstance, proto.AppSpec) {
		t.Helper()
		f := newFake(t)
		ferryDir := filepath.Join(f.root, "ferry")
		instances := map[string]*proto.SoftwareInstance{}
		a := &Agent{
			Sys: f, Out: io.Discard,
			req:      &proto.Request{Proto: proto.Version, Root: f.root, FerryDir: ferryDir, Project: "demo", Target: "prod"},
			appRoots: map[string]string{},
		}
		in := setupHostingNginx(t, f, a, instances, "edge", true)

		// 准备历史独立版本 id1
		_ = os.MkdirAll(a.releaseDir("web", id1), 0o755)
		_ = os.MkdirAll(a.verMetaDir("web", id1), 0o755)
		unitText := ManagedMarker + "\n[Service]\nUser=svc\nExecStart=/usr/local/lib/ferry/nginx/nginx -c nginx.conf\n"
		_ = os.WriteFile(a.verFile("web", id1, "unit.service"), []byte(unitText), 0o644)
		_ = os.WriteFile(a.verFile("web", id1, "nginx.conf"), []byte(ManagedMarker+"\nevents {}\nhttp { server { listen 8080; root /opt/running; } }\n"), 0o644)
		_ = os.MkdirAll(a.releaseDir("web", id2), 0o755)
		_ = os.MkdirAll(a.verMetaDir("web", id2), 0o755)
		_ = os.MkdirAll(a.appMetaDir("web"), 0o755)
		_ = a.activate(&proto.AppSpec{Name: "web", Type: proto.TypeStatic}, id2)

		s := proto.AppSpec{
			Name:          "web",
			Type:          proto.TypeStatic,
			NginxInstance: in.Name,
			SitePort:      "8080",
		}
		sitePath := a.nginxSitePath(&s, in)
		_ = os.MkdirAll(filepath.Dir(sitePath), 0o755)
		_ = os.WriteFile(sitePath, []byte(ManagedMarker+"\nserver { listen 8080; }\n"), 0o644)
		bindBytes, _ := json.Marshal(nginxSiteBinding{Instance: in.Name, File: sitePath})
		_ = os.WriteFile(a.siteBindingFile("web"), bindBytes, 0o644)
		return f, a, in, s
	}

	t.Run("rejects_non_nginx_kind", func(t *testing.T) {
		_, a, in, s := setup(t)
		in.Kind = "mysql"
		err := a.rollbackStaticToStandalone(&s, id1, id2)
		if err == nil || !strings.Contains(err.Error(), "托管信息无效") {
			t.Fatalf("expected invalid hosting kind error, got: %v", err)
		}
	})

	t.Run("rejects_spoofed_system_instance", func(t *testing.T) {
		_, a, in, s := setup(t)
		in.Hosting.System = true
		err := a.rollbackStaticToStandalone(&s, id1, id2)
		if err == nil || !strings.Contains(err.Error(), "托管信息无效") {
			t.Fatalf("expected spoofed system instance rejection, got: %v", err)
		}
	})

	t.Run("rejects_sites_outside_instance_dir", func(t *testing.T) {
		_, a, in, s := setup(t)
		outside := t.TempDir()
		in.Hosting.Sites = outside
		err := a.rollbackStaticToStandalone(&s, id1, id2)
		if err == nil || !strings.Contains(err.Error(), "托管路径记录无效") {
			t.Fatalf("expected validateHostingPaths error, got: %v", err)
		}
	})

	t.Run("rejects_mismatched_binding_file", func(t *testing.T) {
		_, a, in, s := setup(t)
		victim := filepath.Join(t.TempDir(), "victim.conf")
		_ = os.WriteFile(victim, []byte(ManagedMarker+"\nimportant\n"), 0o644)
		bindBytes, _ := json.Marshal(nginxSiteBinding{Instance: in.Name, File: victim})
		_ = os.WriteFile(a.siteBindingFile("web"), bindBytes, 0o644)
		err := a.rollbackStaticToStandalone(&s, id1, id2)
		if err == nil || !strings.Contains(err.Error(), "不匹配") {
			t.Fatalf("expected mismatched binding file error, got: %v", err)
		}
		if !exists(victim) {
			t.Fatal("victim file outside sites root must not be removed")
		}
	})

	t.Run("rejects_symlink_site_file_in_sites_root", func(t *testing.T) {
		canSymlink(t)
		_, a, in, s := setup(t)
		victim := filepath.Join(t.TempDir(), "external.conf")
		_ = os.WriteFile(victim, []byte(ManagedMarker+"\nexternal-secret\n"), 0o600)
		sitePath := a.nginxSitePath(&s, in)
		_ = os.Remove(sitePath)
		if err := os.Symlink(victim, sitePath); err != nil {
			t.Fatal(err)
		}
		err := a.rollbackStaticToStandalone(&s, id1, id2)
		if err == nil {
			t.Fatal("expected symlink site file to be rejected by openHostingSitesRoot/readHostingSiteFile")
		}
		if got, rerr := os.ReadFile(victim); rerr != nil || string(got) != ManagedMarker+"\nexternal-secret\n" {
			t.Fatalf("external symlink target must remain untouched: got=%q err=%v", got, rerr)
		}
	})
}

// ---------------------------------------------------------------- Item 3: probeRuntimeShell safePath

func TestR3ProbeRuntimeShellPreservesVerifiedCustomRootOwnedPath(t *testing.T) {
	origDirCheck := safeRuntimePathDirCheck
	origBinsCheck := probeRuntimeBinsRootOwned
	defer func() {
		safeRuntimePathDirCheck = origDirCheck
		probeRuntimeBinsRootOwned = origBinsCheck
	}()

	allowed := map[string]bool{
		"/opt/node-v20/bin": true,
		"/usr/local/bin":    true,
		"/usr/bin":          true,
		"/bin":              true,
	}
	safeRuntimePathDirCheck = func(dir string) bool {
		return allowed[dir]
	}

	// 1. safeRootOwnedPath 保留通过校验的自定义目录（置于 servicePath 之前）、去重并剔除不可信/相对目录
	rawPath := "/opt/node-v20/bin:/tmp/evil:/home/dev/.nvm/bin:relative/dir:/opt/node-v20/bin/:" + servicePath
	gotSafe := safeRootOwnedPath(rawPath)
	wantSafe := "/opt/node-v20/bin:/usr/local/bin:/usr/bin:/bin"
	if gotSafe != wantSafe {
		t.Fatalf("safeRootOwnedPath(%q) = %q, want %q", rawPath, gotSafe, wantSafe)
	}

	// 2. 全部目录均未通过时回退到 servicePath
	if fallback := safeRootOwnedPath("/tmp/evil:/home/user/bin"); fallback != servicePath {
		t.Fatalf("expected fallback to servicePath %q, got %q", servicePath, fallback)
	}

	// 3. probeRuntimeShell 在 root / 空用户且二进制通过 root 属主校验时，必须使用 safePath 而非丢弃自定义目录的 servicePath
	probeRuntimeBinsRootOwned = func(_ System, _ string, _ []string) bool { return true }
	for _, user := range []string{"root", ""} {
		t.Run("user_"+user, func(t *testing.T) {
			f := newFake(t)
			a := &Agent{Sys: f, Out: io.Discard}
			spec := &proto.AppSpec{Name: "web", User: user}
			nodePath := "/opt/node-v20/bin:/tmp/evil:" + servicePath
			subCmd := "'/opt/node-v20/bin/node' -v && 'npm' -v"
			if _, err := a.probeRuntimeShell(spec, nodePath, subCmd, []string{"/opt/node-v20/bin/node", "npm"}, 10*time.Second); err != nil {
				t.Fatalf("probeRuntimeShell failed: %v", err)
			}
			if len(f.calls) != 1 {
				t.Fatalf("expected 1 shell call, got %v", f.calls)
			}
			gotCmd := f.calls[0]
			if strings.Contains(gotCmd, "runuser") {
				t.Fatalf("verified root-owned binaries should run directly without runuser, got: %s", gotCmd)
			}
			if !strings.Contains(gotCmd, "PATH="+shellQuote(wantSafe)) {
				t.Fatalf("probeRuntimeShell must pass filtered safePath %q, got cmd: %s", wantSafe, gotCmd)
			}
			if strings.Contains(gotCmd, "/tmp/evil") {
				t.Fatalf("untrusted directory must be stripped from safePath, got cmd: %s", gotCmd)
			}
		})
	}

	// 4. 若二进制未通过 root 属主校验，必须降权为 nobody
	probeRuntimeBinsRootOwned = func(_ System, _ string, _ []string) bool { return false }
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard}
	if _, err := a.probeRuntimeShell(&proto.AppSpec{Name: "web", User: "root"}, "/home/dev/.nvm/bin:"+servicePath, "node -v", []string{"node"}, 10*time.Second); err != nil {
		t.Fatalf("probeRuntimeShell nobody fallback failed: %v", err)
	}
	if len(f.calls) != 1 || !strings.Contains(f.calls[0], "runuser -u nobody -- ") {
		t.Fatalf("expected nobody fallback when bins not root-owned, got: %v", f.calls)
	}
}

// ---------------------------------------------------------------- Item 4: post-order directory chmod/chown/chtimes

func makeWritableRecursive(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
}

func TestR3CopyTreePostOrderReadOnlySubdirsAndMtime(t *testing.T) {
	wantMtime := time.Date(2024, 5, 10, 12, 34, 56, 0, time.UTC)

	buildSrc := func(t *testing.T) string {
		t.Helper()
		src := filepath.Join(t.TempDir(), "src")
		roParent := filepath.Join(src, "ro-parent")
		roChild := filepath.Join(roParent, "ro-child")
		normalDir := filepath.Join(src, "normal")
		if err := os.MkdirAll(roChild, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(normalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(roChild, "secret.txt"), []byte("inside-readonly"), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(normalDir, "plain.txt"), []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		// 写入子文件之后再设置目录历史 mtime，随后由深到浅设为只读 0500 / 0555
		for _, d := range []string{roChild, roParent, normalDir, src} {
			if err := os.Chtimes(d, wantMtime, wantMtime); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(roChild, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roParent, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { makeWritableRecursive(src) })
		return src
	}

	verifyCopied := func(t *testing.T, dst string) {
		t.Helper()
		t.Cleanup(func() { makeWritableRecursive(dst) })

		gotSecret, err := os.ReadFile(filepath.Join(dst, "ro-parent", "ro-child", "secret.txt"))
		if err != nil || string(gotSecret) != "inside-readonly" {
			t.Fatalf("read copied file in read-only nested subdir failed: got=%q err=%v", gotSecret, err)
		}
		gotPlain, err := os.ReadFile(filepath.Join(dst, "normal", "plain.txt"))
		if err != nil || string(gotPlain) != "hello" {
			t.Fatalf("read copied normal file failed: got=%q err=%v", gotPlain, err)
		}

		for _, tc := range []struct {
			rel      string
			wantPerm os.FileMode
		}{
			{"ro-parent", 0o555},
			{filepath.Join("ro-parent", "ro-child"), 0o500},
			{"normal", 0o755},
		} {
			st, err := os.Lstat(filepath.Join(dst, tc.rel))
			if err != nil {
				t.Fatalf("lstat %s failed: %v", tc.rel, err)
			}
			if runtime.GOOS != "windows" && st.Mode().Perm() != tc.wantPerm {
				t.Fatalf("%s perm = %04o, want %04o", tc.rel, st.Mode().Perm(), tc.wantPerm)
			}
			gotTime := st.ModTime().UTC().Truncate(time.Second)
			if !gotTime.Equal(wantMtime) {
				t.Fatalf("%s mtime not preserved post-order: got=%v want=%v", tc.rel, gotTime, wantMtime)
			}
		}
	}

	t.Run("safeCopyTreeIntoRoot", func(t *testing.T) {
		src := buildSrc(t)
		rootDir := t.TempDir()
		root, err := safeOpenRoot(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if err := safeCopyTreeIntoRoot(src, root, "copied", 0, 0, false); err != nil {
			t.Fatalf("safeCopyTreeIntoRoot failed on non-empty read-only subdirs: %v", err)
		}
		verifyCopied(t, filepath.Join(rootDir, "copied"))
	})

	t.Run("copyTree", func(t *testing.T) {
		src := buildSrc(t)
		dst := filepath.Join(t.TempDir(), "copied")
		if err := copyTree(src, dst); err != nil {
			t.Fatalf("copyTree failed on non-empty read-only subdirs: %v", err)
		}
		verifyCopied(t, dst)
	})

	t.Run("copyTreeOwned", func(t *testing.T) {
		src := buildSrc(t)
		dst := filepath.Join(t.TempDir(), "copied")
		if err := copyTreeOwned(src, dst); err != nil {
			t.Fatalf("copyTreeOwned failed on non-empty read-only subdirs: %v", err)
		}
		verifyCopied(t, dst)
	})
}

// ---------------------------------------------------------------- Item 5: verifyDockerStage deduplication

func TestR3VerifyDockerStageVerifiesSharedAndPromotedLayersOnce(t *testing.T) {
	f := newFake(t)
	ag := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}}
	if err := os.MkdirAll(ag.meta(), 0o755); err != nil {
		t.Fatal(err)
	}
	cacheDir, err := ag.ensureDockerLayerCache()
	if err != nil {
		t.Fatal(err)
	}

	reusedBaseGz, reusedBaseDiff, _ := makeTestGzipLayer(t, strings.Repeat("shared-base-layer-", 64))
	reusedMidGz, reusedMidDiff, _ := makeTestGzipLayer(t, strings.Repeat("shared-mid-layer-", 64))
	sharedNewGz, sharedNewDiff, sharedNewBlob := makeTestGzipLayer(t, strings.Repeat("shared-new-layer-", 64))
	uniqueNewGz, uniqueNewDiff, uniqueNewBlob := makeTestGzipLayer(t, strings.Repeat("unique-new-layer-", 64))

	// 预置两个已缓存层
	if err := os.WriteFile(filepath.Join(cacheDir, reusedBaseDiff+".tar.gz"), reusedBaseGz, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, reusedMidDiff+".tar.gz"), reusedMidGz, 0o644); err != nil {
		t.Fatal(err)
	}

	stage := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stage, "docker-layers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "docker-layers", sharedNewDiff+".tar.gz"), sharedNewGz, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "docker-layers", uniqueNewDiff+".tar.gz"), uniqueNewGz, 0o644); err != nil {
		t.Fatal(err)
	}

	writePlan := func(prefix string, layers []proto.DockerPlanLayer) proto.DockerRelease {
		t.Helper()
		diffs := make([]string, len(layers))
		for i, l := range layers {
			diffs[i] = "sha256:" + l.DiffID
		}
		cfgBytes, _ := json.Marshal(map[string]any{
			"os":           "linux",
			"architecture": "amd64",
			"rootfs":       map[string]any{"type": "layers", "diff_ids": diffs},
		})
		cfgSum := sha256.Sum256(cfgBytes)
		imgID := "sha256:" + hex.EncodeToString(cfgSum[:])
		cfgFile := prefix + ".config.json"
		if err := os.WriteFile(filepath.Join(stage, cfgFile), cfgBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		plan := proto.DockerPlan{
			ImageID:      imgID,
			Arch:         "amd64",
			ConfigFile:   cfgFile,
			ConfigSHA256: hex.EncodeToString(cfgSum[:]),
			ConfigSize:   int64(len(cfgBytes)),
			Layers:       layers,
		}
		pb, _ := json.Marshal(plan)
		planFile := prefix + ".docker-plan.json"
		planPath := filepath.Join(stage, planFile)
		if err := os.WriteFile(planPath, pb, 0o644); err != nil {
			t.Fatal(err)
		}
		planSHA, _, err := zipx.FileSHA256(planPath)
		if err != nil {
			t.Fatal(err)
		}
		return proto.DockerRelease{
			ImageID:     imgID,
			SourceImage: prefix + ":v1",
			Transfer:    proto.DockerTransferSave,
			Arch:        "amd64",
			Plan:        planFile,
			PlanSHA256:  planSHA,
			Layers:      len(layers),
		}
	}

	drAPI := writePlan("api", []proto.DockerPlanLayer{
		{DiffID: reusedBaseDiff, Reused: true},
		{DiffID: sharedNewDiff, BlobSHA256: sharedNewBlob, Size: int64(len(sharedNewGz)), Reused: false},
	})
	drSvc1 := writePlan("svc1", []proto.DockerPlanLayer{
		{DiffID: reusedBaseDiff, Reused: true},
		{DiffID: reusedMidDiff, Reused: true},
		{DiffID: sharedNewDiff, BlobSHA256: sharedNewBlob, Size: int64(len(sharedNewGz)), Reused: false},
	})
	drSvc2 := writePlan("svc2", []proto.DockerPlanLayer{
		{DiffID: reusedBaseDiff, Reused: true},
		{DiffID: sharedNewDiff, BlobSHA256: sharedNewBlob, Size: int64(len(sharedNewGz)), Reused: false},
		{DiffID: uniqueNewDiff, BlobSHA256: uniqueNewBlob, Size: int64(len(uniqueNewGz)), Reused: false},
	})
	drSvc3 := writePlan("svc3", []proto.DockerPlanLayer{
		{DiffID: reusedBaseDiff, Reused: true},
		{DiffID: reusedMidDiff, Reused: true},
		{DiffID: sharedNewDiff, Reused: true},
	})

	verifyCounts := map[string]int{}
	promoteCounts := map[string]int{}
	origVerify := verifyCachedDockerLayerFn
	origPromote := promoteDockerLayerFn
	defer func() {
		verifyCachedDockerLayerFn = origVerify
		promoteDockerLayerFn = origPromote
	}()
	verifyCachedDockerLayerFn = func(cacheRoot *os.Root, diffID string) error {
		verifyCounts[diffID]++
		return origVerify(cacheRoot, diffID)
	}
	promoteDockerLayerFn = func(stageRoot, cacheRoot *os.Root, cacheDir string, layer proto.DockerPlanLayer) error {
		promoteCounts[layer.DiffID]++
		return origPromote(stageRoot, cacheRoot, cacheDir, layer)
	}

	apps := []proto.AppSpec{
		{Name: "api", Type: proto.TypeDocker},
		{Name: "stack", Type: proto.TypeCompose},
	}
	rels := map[string]proto.ReleaseSpec{
		"api": {App: "api", ID: id1, Docker: &drAPI},
		"stack": {
			App: "stack", ID: id1,
			Compose: &proto.ComposeRelease{
				Services: map[string]proto.DockerRelease{
					"svc1": drSvc1,
					"svc2": drSvc2,
					"svc3": drSvc3,
				},
			},
		},
	}

	if err := ag.verifyDockerStage(stage, apps, rels); err != nil {
		t.Fatalf("verifyDockerStage failed: %v", err)
	}

	if verifyCounts[reusedBaseDiff] != 1 {
		t.Fatalf("reusedBase shared across 4 images must be verified once, got %d", verifyCounts[reusedBaseDiff])
	}
	if verifyCounts[reusedMidDiff] != 1 {
		t.Fatalf("reusedMid shared across 2 services must be verified once, got %d", verifyCounts[reusedMidDiff])
	}
	if promoteCounts[sharedNewDiff] != 1 || verifyCounts[sharedNewDiff] != 0 {
		t.Fatalf("sharedNew must be promoted once and never re-verified from cache: promote=%d verify=%d",
			promoteCounts[sharedNewDiff], verifyCounts[sharedNewDiff])
	}
	if promoteCounts[uniqueNewDiff] != 1 || verifyCounts[uniqueNewDiff] != 0 {
		t.Fatalf("uniqueNew must be promoted once and never re-verified from cache: promote=%d verify=%d",
			promoteCounts[uniqueNewDiff], verifyCounts[uniqueNewDiff])
	}
}
