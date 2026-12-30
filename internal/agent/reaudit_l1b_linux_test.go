//go:build linux

package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// R03 + R41 (Linux): 真实 /bin/sh 执行 nginxDropPrivCommand 生成的脚本，验证：
// 1. 数字 UID 通过 getent passwd 或 /etc/passwd awk 解析，绝不调用 id -nu；
// 2. setpriv --ambient-caps 不可用时依次回退 runuser -> BusyBox su -s /bin/sh "$_n" -c ...；
// 3. 三者均缺失时输出 util-linux 安装提示并以非零码退出。
func TestR03R41LinuxNginxDropPrivRealShellExecution(t *testing.T) {
	inner := "'/usr/sbin/nginx' -t -p '/opt/ngx/' -c '/opt/ngx/nginx.conf'"

	mkBin := func(dir, name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	linkHostBin := func(dir, name string) {
		t.Helper()
		if src, err := exec.LookPath(name); err == nil {
			_ = os.Symlink(src, filepath.Join(dir, name))
		}
	}

	t.Run("numeric_uid_via_getent_and_su_fallback", func(t *testing.T) {
		binDir := t.TempDir()
		linkHostBin(binDir, "awk")
		mkBin(binDir, "getent", `if [ "$1" = "passwd" ] && [ "$2" = "33" ]; then echo "www-data:x:33:33:www-data:/var/www:/usr/sbin/nologin"; exit 0; fi; exit 2`)
		mkBin(binDir, "id", `echo "ID_SHOULD_NOT_BE_CALLED $*" >&2; exit 99`)
		// 模拟旧 util-linux < 2.31（setpriv 不支持 --ambient-caps），且无 runuser（Alpine/BusyBox），仅存在 su
		mkBin(binDir, "setpriv", `exit 1`)
		mkBin(binDir, "su", `printf 'SU_ARGS:%s\n' "$*"`)

		cmdStr, err := nginxDropPrivCommand("33", inner)
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command("/bin/sh", "-c", cmdStr)
		c.Env = []string{"PATH=" + binDir}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("real sh execution failed: %v\nout=%s", err, out)
		}
		got := string(out)
		if strings.Contains(got, "ID_SHOULD_NOT_BE_CALLED") {
			t.Fatalf("numeric UID must not invoke id: %s", got)
		}
		wantSub := "SU_ARGS:-s /bin/sh www-data -c " + inner
		if !strings.Contains(got, wantSub) {
			t.Fatalf("su fallback args mismatch:\ngot:  %s\nwant: %s", got, wantSub)
		}
	})

	t.Run("numeric_uid_via_awk_etc_passwd_when_getent_missing", func(t *testing.T) {
		binDir := t.TempDir()
		linkHostBin(binDir, "awk")
		// 不提供 getent，且将 /etc/passwd 中当前真实存在用户的 UID 0 以外首个 UID 拿来测试
		passwdData, err := os.ReadFile("/etc/passwd")
		if err != nil {
			t.Skip("/etc/passwd unavailable")
		}
		var sampleUID, sampleName string
		for _, line := range strings.Split(string(passwdData), "\n") {
			f := strings.Split(strings.TrimSpace(line), ":")
			if len(f) >= 4 && reNumericUID.MatchString(f[2]) && reUserName.MatchString(f[0]) {
				sampleName, sampleUID = f[0], f[2]
				break
			}
		}
		if sampleUID == "" {
			t.Skip("no non-zero numeric UID in /etc/passwd")
		}
		mkBin(binDir, "runuser", `printf 'RUNUSER:%s\n' "$*"`)

		cmdStr, err := nginxDropPrivCommand(sampleUID, inner)
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command("/bin/sh", "-c", cmdStr)
		c.Env = []string{"PATH=" + binDir}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("awk /etc/passwd fallback failed: %v\nout=%s", err, out)
		}
		if !strings.Contains(string(out), "RUNUSER:-u "+sampleName+" -- ") {
			t.Fatalf("expected runuser with resolved user %q, got: %s", sampleName, out)
		}
	})

	t.Run("missing_all_priv_drop_tools_reports_util_linux_hint", func(t *testing.T) {
		binDir := t.TempDir()
		linkHostBin(binDir, "awk")
		mkBin(binDir, "getent", `echo "www-data:x:33:33::/var/www:/usr/sbin/nologin"`)

		cmdStr, err := nginxDropPrivCommand("33", inner)
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command("/bin/sh", "-c", cmdStr)
		c.Env = []string{"PATH=" + binDir}
		out, err := c.CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit when setpriv/runuser/su are all missing, out=%s", out)
		}
		if !strings.Contains(string(out), "util-linux") {
			t.Fatalf("expected util-linux installation hint, got: %s", out)
		}
	})
}
