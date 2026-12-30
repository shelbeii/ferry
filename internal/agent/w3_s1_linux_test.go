//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Linux 真实内核测试：SafeFS 原语（O_NOFOLLOW、O_NONBLOCK、os.OpenRoot、renameat2）与 RunHook 超长行/孤儿进程组 SIGKILL。

func TestSafeFSLinuxNoFollowAndRootIsolation(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}

	// 1. safeChmodNoFollow 绝不跟随符号链接修改目标权限
	if err := safeChmodNoFollow(link, 0o644); err == nil {
		t.Fatal("safeChmodNoFollow must fail on symlink")
	}
	st, err := os.Lstat(victim)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("victim permissions must remain 0600, got %v err=%v", st.Mode().Perm(), err)
	}

	// 2. openNoFollowFileOrDir 拒绝 FIFO（O_NONBLOCK 不阻塞）
	fifo := filepath.Join(dir, "pipe.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if f, _, err := openNoFollowFileOrDir(fifo); err == nil {
		f.Close()
		t.Fatal("openNoFollowFileOrDir must reject FIFO without blocking")
	}

	// 3. openNoFollowInRoot 拒绝 root 内符号链接（含内部符号链接）与越界符号链接
	rootDir := filepath.Join(dir, "root")
	_ = os.MkdirAll(filepath.Join(rootDir, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "sub", "ok.txt"), []byte("ok"), 0o644)
	_ = os.Symlink("ok.txt", filepath.Join(rootDir, "sub", "inner-link"))
	_ = os.Symlink(victim, filepath.Join(rootDir, "sub", "escape-link"))

	root, err := safeOpenRoot(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if f, _, err := openNoFollowInRoot(root, "sub/ok.txt"); err != nil {
		t.Fatalf("openNoFollowInRoot regular failed: %v", err)
	} else {
		f.Close()
	}
	if f, _, err := openNoFollowInRoot(root, "sub/inner-link"); err == nil {
		f.Close()
		t.Fatal("openNoFollowInRoot must reject internal symlink")
	}
	if f, _, err := openNoFollowInRoot(root, "sub/escape-link"); err == nil {
		f.Close()
		t.Fatal("openNoFollowInRoot must reject escape symlink")
	}

	// 4. safeMoveIntoRoot 使用 renameat2(RENAME_NOREPLACE) 拒绝覆盖已存在的符号链接或文件
	staged := filepath.Join(dir, "staged.txt")
	_ = os.WriteFile(staged, []byte("new"), 0o644)
	if err := safeMoveIntoRoot(staged, root, "sub/escape-link", 0, 0, false); err == nil {
		t.Fatal("safeMoveIntoRoot must refuse to replace existing symlink")
	}
	if err := safeMoveIntoRoot(staged, root, "sub/placed.txt", 0, 0, false); err != nil {
		t.Fatalf("safeMoveIntoRoot failed on clean target: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(rootDir, "sub", "placed.txt")); err != nil || string(got) != "new" {
		t.Fatalf("placed content mismatch: %q %v", got, err)
	}
}

func TestB088RealRunHookLongLineAndSIGKILLGrandchild(t *testing.T) {
	var sys realSystem

	// 1. 输出超过 1 MiB 单行不能触发管道写满死锁
	var lines []string
	err := sys.RunHook(HookExec{
		Cmd:     `head -c 1500000 /dev/zero | tr '\0' 'X'; printf '\nAFTER_LONG\n'`,
		Dir:     t.TempDir(),
		Timeout: 15 * time.Second,
	}, func(l string) {
		lines = append(lines, l)
	})
	if err != nil {
		t.Fatalf("RunHook deadlocked or failed on >1 MiB line: %v", err)
	}
	if len(lines) < 2 || lines[len(lines)-1] != "AFTER_LONG" {
		t.Fatalf("expected AFTER_LONG after huge line, got %d lines (last=%q)", len(lines), lines[len(lines)-1])
	}

	// 2. 超时时 /bin/sh 立即退出而孙进程忽略 SIGTERM：独立宽限期后必须以 SIGKILL 终止整个进程组
	oldGrace := hookKillGrace
	hookKillGrace = 250 * time.Millisecond
	defer func() { hookKillGrace = oldGrace }()

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := `(trap '' TERM; echo $$ > ` + shellQuote(pidFile) + `; sleep 30) & sleep 30`
	err = sys.RunHook(HookExec{
		Cmd:     cmd,
		Dir:     t.TempDir(),
		Timeout: 250 * time.Millisecond,
	}, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("expected timeout error, got: %v", err)
	}
	raw, rerr := os.ReadFile(pidFile)
	if rerr != nil {
		t.Fatalf("grandchild did not write pid file: %v", rerr)
	}
	gpid, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if perr != nil || gpid <= 0 {
		t.Fatalf("invalid grandchild pid %q: %v", string(raw), perr)
	}
	// 等待内核收割退出进程（最多 1s）
	dead := false
	for range 20 {
		if kerr := syscall.Kill(gpid, 0); kerr == syscall.ESRCH {
			dead = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !dead {
		_ = syscall.Kill(gpid, syscall.SIGKILL)
		t.Fatalf("grandchild pid %d survived RunHook timeout SIGKILL!", gpid)
	}
}
