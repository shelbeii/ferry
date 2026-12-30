package remote

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// =============================================================================
// Review P2 #2: file_archive_linux.py 严禁使用 Python 3.7+ os.scandir(fd)，
//               必须使用 Python 3.3+ os.listdir(fd) 保留完整 O_NOFOLLOW + dir_fd 防护并兼容 Python 3.6
// =============================================================================

func TestP2FileArchiveLinuxUsesListdirFDNotScandirFD(t *testing.T) {
	if strings.Contains(fileArchiveProgram, "os.scandir") {
		t.Fatal("file_archive_linux.py 不得使用 os.scandir(fd)（Python 3.6 不支持整型 fd）")
	}
	if got := strings.Count(fileArchiveProgram, "os.listdir(fd)"); got != 2 {
		t.Fatalf("scan_size 与 add_entry 均应使用 os.listdir(fd)，实际出现 %d 次", got)
	}
	for _, must := range []string{"O_NOFOLLOW", "O_NONBLOCK", "dir_fd=parent_fd", "dir_fd=dir_fd"} {
		if !strings.Contains(fileArchiveProgram, must) {
			t.Fatalf("file_archive_linux.py 缺少必要的 TOCTOU 安全原语 %q", must)
		}
	}

	py := findPythonBin(t)
	if runtime.GOOS != "linux" {
		// 非 Linux 环境通过 Python AST 验证语法有效且不存在任何 scandir 调用
		astCheck := `
import ast, sys
src = sys.stdin.buffer.read().decode("utf-8")
tree = ast.parse(src, filename="file_archive_linux.py")
listdir_fd_calls = 0
for node in ast.walk(tree):
    if isinstance(node, ast.Attribute) and node.attr == "scandir":
        raise AssertionError("AST must not reference os.scandir")
    if (
        isinstance(node, ast.Call)
        and isinstance(node.func, ast.Attribute)
        and node.func.attr == "listdir"
        and len(node.args) == 1
        and isinstance(node.args[0], ast.Name)
        and node.args[0].id == "fd"
    ):
        listdir_fd_calls += 1
assert listdir_fd_calls == 2, f"expected 2 os.listdir(fd) calls, got {listdir_fd_calls}"
print("OK")
`
		cmd := exec.Command(py, "-I", "-c", astCheck)
		cmd.Stdin = strings.NewReader(fileArchiveProgram)
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "OK" {
			t.Fatalf("Python AST 校验失败：err=%v out=%q", err, string(out))
		}
		return
	}

	// Linux 环境动态模拟 Python 3.6（禁用 os.scandir(int)）运行 compress_zip 验证嵌套目录压缩与软链防护
	workDir := t.TempDir()
	outsideSecret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
import os, sys, zipfile

src = sys.argv[1]
work = sys.argv[2]
secret = sys.argv[3]
marker = "\ntry:\n    argv ="
ns = {}
exec(compile(src[:src.index(marker)], "file_archive_linux.py", "exec"), ns)

# 模拟 Python 3.6：给 os.scandir 传入 int fd 直接抛出 TypeError
orig_scandir = os.scandir
def py36_scandir(path="."):
    if isinstance(path, int):
        raise TypeError("scandir: path should be string, bytes, os.PathLike or None, not int")
    return orig_scandir(path)
os.scandir = py36_scandir
try:
    root = os.path.join(work, "proj")
    os.makedirs(os.path.join(root, "sub", "empty"), exist_ok=True)
    with open(os.path.join(root, "a.txt"), "wb") as f:
        f.write(b"alpha")
    with open(os.path.join(root, "sub", "b.txt"), "wb") as f:
        f.write(b"beta")
    out_zip = os.path.join(work, "proj.zip")
    res = ns["compress_zip"](out_zip, [root])
    assert res == {"ok": True}, res
    with zipfile.ZipFile(out_zip, "r") as zf:
        assert zf.read("proj/a.txt") == b"alpha"
        assert zf.read("proj/sub/b.txt") == b"beta"
        assert "proj/sub/empty/" in zf.namelist()

    # 仍必须拒绝嵌套目录中的符号链接
    bad = os.path.join(work, "bad")
    os.makedirs(os.path.join(bad, "nested"), exist_ok=True)
    os.symlink(secret, os.path.join(bad, "nested", "leak.txt"))
    try:
        ns["compress_zip"](os.path.join(work, "bad.zip"), [bad])
        raise AssertionError("nested symlink must be rejected")
    except ValueError:
        pass
finally:
    os.scandir = orig_scandir
print("OK")
`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, "-I", "-c", script, fileArchiveProgram, workDir, outsideSecret)
	out, err := cmd.CombinedOutput()
	if err != nil || (!strings.HasSuffix(strings.TrimSpace(string(out)), "\nOK") && strings.TrimSpace(string(out)) != "OK") {
		t.Fatalf("Linux Python 3.6 兼容压测失败：err=%v out=%q", err, string(out))
	}
}

// =============================================================================
// R36 (B083 PERF): scan_size 对普通文件仅调用 os.lstat(..., dir_fd=...)，
//                  不再调用 open_entry_nofollow（省去每文件 open+fstat+close 3 次多余系统调用），
//                  同时目录递归保持 O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC + os.fstat + os.listdir(fd) 与 Python 3.6 兼容。
// =============================================================================

func TestR36ScanSizeUsesLstatWithoutOpenEntryNofollowForRegularFiles(t *testing.T) {
	py := findPythonBin(t)

	// 1. 全平台 AST 结构断言：scan_size 内零 open_entry_nofollow 调用、必含 os.lstat(..., dir_fd=...) 与 stat.S_ISREG，
	//    目录打开含 O_DIRECTORY/O_NOFOLLOW/O_CLOEXEC + os.fstat + os.listdir(fd)。
	astCheck := `
import ast, sys
src = sys.stdin.buffer.read().decode("utf-8")
tree = ast.parse(src, filename="file_archive_linux.py")
scan_fn = None
for node in ast.walk(tree):
    if isinstance(node, ast.FunctionDef) and node.name == "scan_size":
        scan_fn = node
        break
assert scan_fn is not None, "scan_size not found"

has_lstat_dir_fd = False
has_isreg = False
has_fstat = False
has_listdir_fd = False
has_o_directory = False
has_o_nofollow = False
for node in ast.walk(scan_fn):
    if isinstance(node, ast.Call):
        if isinstance(node.func, ast.Name) and node.func.id == "open_entry_nofollow":
            raise AssertionError("scan_size must not call open_entry_nofollow")
        if isinstance(node.func, ast.Attribute) and node.func.attr == "lstat":
            if any(kw.arg == "dir_fd" for kw in node.keywords):
                has_lstat_dir_fd = True
        if isinstance(node.func, ast.Attribute) and node.func.attr == "S_ISREG":
            has_isreg = True
        if isinstance(node.func, ast.Attribute) and node.func.attr == "fstat":
            has_fstat = True
        if (
            isinstance(node.func, ast.Attribute)
            and node.func.attr == "listdir"
            and len(node.args) == 1
            and isinstance(node.args[0], ast.Name)
            and node.args[0].id == "fd"
        ):
            has_listdir_fd = True
    if isinstance(node, ast.Constant) and node.value == "O_DIRECTORY":
        has_o_directory = True
    if isinstance(node, ast.Constant) and node.value == "O_NOFOLLOW":
        has_o_nofollow = True

assert has_lstat_dir_fd, "scan_size must call os.lstat(..., dir_fd=...)"
assert has_isreg, "scan_size must fast-path regular files with stat.S_ISREG"
assert has_fstat, "scan_size must fstat opened directory fd"
assert has_listdir_fd, "scan_size must use os.listdir(fd)"
assert has_o_directory and has_o_nofollow, "scan_size must open directories with O_DIRECTORY and O_NOFOLLOW"
print("OK")
`
	cmd := exec.Command(py, "-I", "-c", astCheck)
	cmd.Stdin = strings.NewReader(fileArchiveProgram)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("scan_size AST 校验失败：err=%v out=%q", err, string(out))
	}

	if runtime.GOOS != "linux" {
		return
	}

	// 2. Linux 动态执行统计：验证每个普通文件在整次 compress_zip 中仅被 os.open 1 次（add_entry），scan_size 零打开普通文件
	workDir := t.TempDir()
	script := `
import os, sys, zipfile

src = sys.argv[1]
work = sys.argv[2]
marker = "\ntry:\n    argv ="
ns = {}
exec(compile(src[:src.index(marker)], "file_archive_linux.py", "exec"), ns)

root = os.path.join(work, "tree")
os.makedirs(os.path.join(root, "sub"), exist_ok=True)
files = {"a.txt": b"12345", "b.txt": b"abcdef", "sub/c.txt": b"xyz"}
for rel, data in files.items():
    with open(os.path.join(root, rel), "wb") as f:
        f.write(data)

opened_regular_names = []
orig_open = os.open
def counting_open(path, flags, *args, **kwargs):
    if isinstance(path, str) and path in ("a.txt", "b.txt", "c.txt"):
        opened_regular_names.append(path)
    return orig_open(path, flags, *args, **kwargs)

os.open = counting_open
try:
    out_zip = os.path.join(work, "tree.zip")
    res = ns["compress_zip"](out_zip, [root])
    assert res == {"ok": True}, res
finally:
    os.open = orig_open

assert sorted(opened_regular_names) == ["a.txt", "b.txt", "c.txt"], f"expected each regular file opened once (only in add_entry), got {opened_regular_names}"
with zipfile.ZipFile(out_zip, "r") as zf:
    for rel, data in files.items():
        assert zf.read("tree/" + rel) == data
print("OK")
`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runCmd := exec.CommandContext(ctx, py, "-I", "-c", script, fileArchiveProgram, workDir)
	runOut, runErr := runCmd.CombinedOutput()
	if runErr != nil || (!strings.HasSuffix(strings.TrimSpace(string(runOut)), "\nOK") && strings.TrimSpace(string(runOut)) != "OK") {
		t.Fatalf("Linux scan_size 动态 open 计数校验失败：err=%v out=%q", runErr, string(runOut))
	}
}

// =============================================================================
// Review P2 #3: StartSudoPipe 超时回调必须在 authMu 临界区内设置 timedOut，
//               确保 stopTimeout / pauseTimeout 绝不错过已提交的超时并把即将被关闭的 Pipe 返回给调用方
// =============================================================================

func TestP2StartSudoPipeTimeoutStoreInsideLockPreventsLivePipeCloseRace(t *testing.T) {
	oldTimeout := sudoAuthTimeout
	sudoAuthTimeout = 40 * time.Millisecond
	t.Cleanup(func() { sudoAuthTimeout = oldTimeout })

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	// 0 = 等 trigger 后发 ready 并保持打开；
	// 1 = 等 trigger 后发 prompt 并保持打开；
	// 2 = 等 trigger 后发 ready 并立即退出（触发 <-p.done 且 signals.started == true）
	var serverMode atomic.Int32
	var triggerCh atomic.Pointer[chan struct{}]
	var closeSrvCh atomic.Pointer[chan struct{}]

	extractMarker := func(cmd, prefix string) string {
		i := strings.Index(cmd, prefix)
		if i < 0 {
			return ""
		}
		rest := cmd[i:]
		end := strings.IndexByte(rest, ':')
		if end < 0 {
			return ""
		}
		return rest[:end+1]
	}

	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func(raw net.Conn) {
				defer raw.Close()
				sc, chans, reqs, err := ssh.NewServerConn(raw, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, creqs, err := nch.Accept()
					if err != nil {
						continue
					}
					go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
						defer ch.Close()
						for req := range creqs {
							if req.Type != "exec" || len(req.Payload) < 4 {
								_ = req.Reply(false, nil)
								continue
							}
							_ = req.Reply(true, nil)
							cmdStr := string(req.Payload[4:])
							prompt := extractMarker(cmdStr, "FERRY_SUDO_PROMPT_")
							ready := extractMarker(cmdStr, "FERRY_SUDO_READY_")
							if chPtr := triggerCh.Load(); chPtr != nil {
								<-*chPtr
							}
							switch serverMode.Load() {
							case 0:
								_, _ = io.WriteString(ch.Stderr(), ready)
								if donePtr := closeSrvCh.Load(); donePtr != nil {
									<-*donePtr
								}
							case 1:
								_, _ = io.WriteString(ch.Stderr(), prompt)
								br := bufio.NewReader(ch)
								_, _ = br.ReadString('\n')
							case 2:
								_, _ = io.WriteString(ch.Stderr(), ready)
								_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
							}
							return
						}
					}(ch, creqs)
				}
			}(nc)
		}
	}()

	c, err := DialContext(context.Background(), Options{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  ssh.FingerprintSHA256(signer.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	runCase := func(t *testing.T, mode int32, passwordFn func() (string, error)) {
		t.Helper()
		serverMode.Store(mode)
		trig := make(chan struct{})
		srvDone := make(chan struct{})
		triggerCh.Store(&trig)
		closeSrvCh.Store(&srvDone)
		defer close(srvDone)

		releaseTimer := make(chan struct{})
		timerExited := make(chan struct{})
		origHook := sudoAuthAfterTimeoutUnlock
		sudoAuthAfterTimeoutUnlock = func() {
			defer close(timerExited)
			// 超时回调刚刚释放 authMu，尚未 close(timeoutCh) / p.Close()：
			// 立即唤醒服务端发送 ready/prompt，强制击中修复前的竞态窗口。
			close(trig)
			<-releaseTimer
		}
		defer func() {
			sudoAuthAfterTimeoutUnlock = origHook
		}()

		p, err := c.StartSudoPipe(context.Background(), "id", passwordFn)
		close(releaseTimer)
		select {
		case <-timerExited:
		case <-time.After(2 * time.Second):
			t.Fatal("超时回调未按预期触发")
		}
		if p != nil {
			_ = p.Close()
			t.Fatalf("超时回调已提交后绝不能返回存活的 *Pipe（mode=%d）", mode)
		}
		var se *SudoError
		if !errors.As(err, &se) || se.Kind != "sudo-timeout" {
			t.Fatalf("mode=%d 期望返回 SudoError(sudo-timeout)，实际：%v", mode, err)
		}
	}

	t.Run("ready-after-timeout-unlock", func(t *testing.T) {
		runCase(t, 0, func() (string, error) { return "pw", nil })
	})

	t.Run("prompt-after-timeout-unlock-does-not-call-password", func(t *testing.T) {
		var pwCalled atomic.Bool
		runCase(t, 1, func() (string, error) {
			pwCalled.Store(true)
			return "pw", nil
		})
		if pwCalled.Load() {
			t.Fatal("超时已提交后 pauseTimeout 分支绝不能继续调用 password() 回调")
		}
	})

	t.Run("done-with-started-after-timeout-unlock", func(t *testing.T) {
		runCase(t, 2, func() (string, error) { return "pw", nil })
	})
}
