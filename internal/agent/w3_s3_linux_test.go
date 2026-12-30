//go:build linux

package agent

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/acme"

	"github.com/captain/ferry/internal/proto"
)

// B125 (Linux): 真实 Linux O_NOFOLLOW / os.OpenRoot 校验：presentHTTP 绝不跟随 .well-known 或 acme-challenge 软链修改目标敏感目录权限（0700 保持不变）。
func TestB125LinuxPresentHTTPNeverChmodsSymlinkTarget(t *testing.T) {
	acctKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client := &acme.Client{Key: acctKey}
	chal := &acme.Challenge{Token: "linux_token_123"}

	victimDir := filepath.Join(t.TempDir(), "private-root-dir")
	if err := os.MkdirAll(victimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(victimDir, 0o700); err != nil {
		t.Fatal(err)
	}

	webroot := filepath.Join(t.TempDir(), "acme-web")
	if err := os.MkdirAll(webroot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, filepath.Join(webroot, ".well-known")); err != nil {
		t.Fatal(err)
	}

	if _, err := presentHTTP(client, webroot, chal); err == nil {
		t.Fatalf("presentHTTP must reject .well-known symlink on Linux")
	}
	fi, err := os.Lstat(victimDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("victim dir mode was altered by symlink traversal! got %o want 0700", fi.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(victimDir, "acme-challenge")); !os.IsNotExist(err) {
		t.Fatalf("victim dir must remain completely clean")
	}
}

// B138 (Linux): selinuxApplyFix 遇到指向敏感系统文件/根目录的符号链接或悬空符号链接、或祖先目录符号链接时，必须返回 CodeBadInput 且不调用 semanage/restorecon。
func TestB138LinuxSELinuxApplyFixRejectsSymlinkToSensitiveAndDangling(t *testing.T) {
	p := stubSELinuxPaths(t)
	_ = os.WriteFile(p.enforce, []byte("1\n"), 0o644)
	_ = os.WriteFile(p.config, []byte("SELINUX=enforcing\nSELINUXTYPE=targeted\n"), 0o644)
	_ = os.WriteFile(p.lsm, []byte("capability,selinux\n"), 0o644)

	base := t.TempDir()
	binDir := filepath.Join(base, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. 启动程序是指向 /etc/passwd（真实存在的敏感系统文件）的符号链接
	symPasswd := filepath.Join(binDir, "run-passwd")
	if err := os.Symlink("/etc/passwd", symPasswd); err != nil {
		t.Fatal(err)
	}
	f1 := newFake(t)
	r1 := exec1(t, f1, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{
			Action: "apply-fix",
			Fix:    &proto.SELinuxFixSpec{ExecPaths: []string{symPasswd}},
		},
	})
	if r1.result.RC != proto.CodeBadInput {
		t.Fatalf("symlink ExecPath -> /etc/passwd must return CodeBadInput, got:\n%s", r1.dump())
	}
	if strings.Contains(strings.Join(f1.calls, "\n"), "semanage fcontext") {
		t.Fatalf("must NOT execute semanage fcontext for symlink to /etc/passwd: %v", f1.calls)
	}

	// 2. 启动程序是指向根目录 / 的符号链接
	symRoot := filepath.Join(binDir, "run-root")
	if err := os.Symlink("/", symRoot); err != nil {
		t.Fatal(err)
	}
	f2 := newFake(t)
	r2 := exec1(t, f2, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{
			Action: "apply-fix",
			Fix:    &proto.SELinuxFixSpec{ExecPaths: []string{symRoot}},
		},
	})
	if r2.result.RC != proto.CodeBadInput {
		t.Fatalf("symlink ExecPath -> / must return CodeBadInput, got:\n%s", r2.dump())
	}

	// 3. 悬空符号链接
	symDangling := filepath.Join(binDir, "run-dangling")
	if err := os.Symlink("/nonexistent/ferry-target", symDangling); err != nil {
		t.Fatal(err)
	}
	f3 := newFake(t)
	r3 := exec1(t, f3, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{
			Action: "apply-fix",
			Fix:    &proto.SELinuxFixSpec{ExecPaths: []string{symDangling}},
		},
	})
	if r3.result.RC != proto.CodeBadInput {
		t.Fatalf("dangling symlink ExecPath must return CodeBadInput, got:\n%s", r3.dump())
	}

	// 4. EnvPaths 的祖先目录是符号链接指向 /etc（/tmp/.../etc-link/passwd -> /etc/passwd）
	etcLink := filepath.Join(base, "etc-link")
	if err := os.Symlink("/etc", etcLink); err != nil {
		t.Fatal(err)
	}
	f4 := newFake(t)
	r4 := exec1(t, f4, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{
			Action: "apply-fix",
			Fix:    &proto.SELinuxFixSpec{EnvPaths: []string{filepath.Join(etcLink, "passwd")}},
		},
	})
	if r4.result.RC != proto.CodeBadInput {
		t.Fatalf("EnvPath via symlinked parent dir -> /etc/passwd must return CodeBadInput, got:\n%s", r4.dump())
	}
	if strings.Contains(strings.Join(f4.calls, "\n"), "semanage fcontext") {
		t.Fatalf("must NOT execute semanage fcontext for symlinked parent dir: %v", f4.calls)
	}
}
