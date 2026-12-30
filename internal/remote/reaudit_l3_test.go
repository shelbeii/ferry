package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// slowCloseReaderAt 在 ReadAt 与 Close 上引入超过 transferCancelGrace 的延迟，
// 模拟弱网下兄弟下载协程排空在途读请求或等待远端 SSH_FXP_CLOSE ACK 的场景。
type slowCloseReaderAt struct {
	data  []byte
	delay time.Duration
}

func (r *slowCloseReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	if off+int64(n) >= int64(len(r.data)) {
		return n, io.EOF
	}
	return n, nil
}

func (r *slowCloseReaderAt) Close() error {
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	return nil
}

type failingAndSlowFileGet struct {
	base      sftp.FileReader
	failPath  string
	slowDelay time.Duration
}

func (f failingAndSlowFileGet) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	if r.Filepath == f.failPath {
		return nil, os.ErrPermission
	}
	ra, err := f.base.Fileread(r)
	if err != nil {
		return nil, err
	}
	// 读取内存内容以包装成慢速 ReaderAt+Closer，稳定复现 > transferCancelGrace 的排空窗口
	var buf bytes.Buffer
	chunk := make([]byte, 32<<10)
	var off int64
	for {
		n, rerr := ra.ReadAt(chunk, off)
		if n > 0 {
			buf.Write(chunk[:n])
			off += int64(n)
		}
		if rerr != nil {
			break
		}
	}
	return &slowCloseReaderAt{data: buf.Bytes(), delay: f.slowDelay}, nil
}

// R23 (B069): DownloadTree 中单文件遇到普通业务错误（如权限不足）触发 tr.cancel() 后，
// 兄弟协程通过 workCtx 协作早退，不得触发绑定在外层 abortCtx 的 newSFTPWatch 强拆健康共享 SFTP 会话。
func TestR23DownloadTreeBusinessErrorDoesNotKillSharedSFTP(t *testing.T) {
	oldGrace := transferCancelGrace
	transferCancelGrace = 60 * time.Millisecond
	t.Cleanup(func() { transferCancelGrace = oldGrace })

	handlers := sftp.InMemHandler()
	handlers.FileGet = failingAndSlowFileGet{
		base:      handlers.FileGet,
		failPath:  "/src/bad.txt",
		slowDelay: 120 * time.Millisecond,
	}
	c := editMemoryClient(t, handlers)
	if err := c.sftp.MkdirAll("/src"); err != nil {
		t.Fatal(err)
	}
	writeEditFixture(t, c, "/keep.txt", "still-alive")
	writeEditFixture(t, c, "/src/bad.txt", "forbidden")
	big := strings.Repeat("D", 128<<10)
	for _, name := range []string{"slow1.bin", "slow2.bin", "slow3.bin"} {
		writeEditFixture(t, c, "/src/"+name, big)
	}

	fc := c.Files()
	var interrupts atomic.Int32
	origInterrupt := fc.interrupt
	fc.interrupt = func(s *sftp.Client) {
		interrupts.Add(1)
		origInterrupt(s)
	}

	dstDir := t.TempDir()
	err := fc.DownloadTree(context.Background(), []string{
		"/src/bad.txt", "/src/slow1.bin", "/src/slow2.bin", "/src/slow3.bin",
	}, dstDir, nil)
	if err == nil {
		t.Fatal("DownloadTree 遇到 bad.txt 无权限业务错误应返回非 nil 错误")
	}
	if errors.Is(err, ErrCanceled) {
		t.Fatalf("外层 ctx 未取消时不应返回 ErrCanceled：%v", err)
	}
	if n := interrupts.Load(); n != 0 {
		t.Fatalf("单文件业务错误不应触发 newSFTPWatch 强拆健康共享 SFTP 会话（被中断 %d 次）", n)
	}
	if _, serr := c.sftp.Stat("/keep.txt"); serr != nil {
		t.Fatalf("共享 SFTP 会话应保持完全健康：%v", serr)
	}
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasSuffix(ent.Name(), ".part") {
			t.Fatalf("DownloadTree 失败后不应残留本地临时 .part 文件：%s", ent.Name())
		}
	}
}

// R43 (B076): startPipe 与 newSessionCtx 仅将 context.Canceled 转为 ErrCanceled，
// 对 context.DeadlineExceeded（包括预先到期与 s.Start 挂起期间到期）必须原样保留。
func TestR43StartPipeAndNewSessionCtxPreserveDeadlineExceeded(t *testing.T) {
	// 构造接受 session 通道但在 exec 请求处故意不回复的 SSH 服务端，精准覆盖 startPipe 中 s.Start 超时/取消路径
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
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })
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
						for range creqs {
							// 故意不回复 exec，使 s.Start(cmd) 阻塞直至客户端上下文结束关闭通道
							<-unblock
							return
						}
					}(ch, creqs)
				}
			}(nc)
		}
	}()

	c, err := Dial(Options{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  ssh.FingerprintSHA256(signer.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. 已到期的 DeadlineExceeded ctx：newSessionCtx 与 StartPipeContext 均应保留 DeadlineExceeded
	expiredCtx, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expiredCancel()
	if _, err := c.newSessionCtx(expiredCtx); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCanceled) {
		t.Fatalf("已到期 ctx 调用 newSessionCtx 应返回 DeadlineExceeded，实际：%v", err)
	}
	if _, err := c.StartPipeContext(expiredCtx, "id"); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCanceled) {
		t.Fatalf("已到期 ctx 调用 StartPipeContext 应返回 DeadlineExceeded，实际：%v", err)
	}

	// 2. 已取消的 Canceled ctx：newSessionCtx 与 StartPipeContext 均应返回 ErrCanceled
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := c.newSessionCtx(canceledCtx); !errors.Is(err, ErrCanceled) {
		t.Fatalf("已取消 ctx 调用 newSessionCtx 应返回 ErrCanceled，实际：%v", err)
	}
	if _, err := c.StartPipeContext(canceledCtx, "id"); !errors.Is(err, ErrCanceled) {
		t.Fatalf("已取消 ctx 调用 StartPipeContext 应返回 ErrCanceled，实际：%v", err)
	}

	// 3. s.Start(cmd) 挂起期间触发超时 -> 保留 context.DeadlineExceeded
	toCtx, toCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer toCancel()
	if _, err := c.StartPipeContext(toCtx, "hang"); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCanceled) {
		t.Fatalf("startPipe 内 s.Start 超时应保留 DeadlineExceeded，实际：%v", err)
	}

	// 4. s.Start(cmd) 挂起期间触发取消 -> 返回 ErrCanceled
	caCtx, caCancel := context.WithCancel(context.Background())
	time.AfterFunc(80*time.Millisecond, caCancel)
	if _, err := c.StartPipeContext(caCtx, "hang"); !errors.Is(err, ErrCanceled) {
		t.Fatalf("startPipe 内 s.Start 主动取消应返回 ErrCanceled，实际：%v", err)
	}
}

// R25 (B081): HasSSHAgentKeys 与 defaultDialSSHAgent 保持一致的跨平台语义：
// Windows 绝不读取 SSH_AUTH_SOCK、仅检查 \\.\pipe\openssh-ssh-agent；
// 空 agent 返回 false，非空 agent 返回 true，且句柄立即关闭。
func TestR25HasSSHAgentKeys(t *testing.T) {
	serveKeyring := func(kr agent.Agent) (io.ReadWriteCloser, *trackingCloserConn) {
		c1, c2 := net.Pipe()
		go func() {
			_ = agent.ServeAgent(kr, c2)
			_ = c2.Close()
		}()
		tc := &trackingCloserConn{ReadWriteCloser: c1}
		return tc, tc
	}

	t.Run("windows-ignores-SSH_AUTH_SOCK", func(t *testing.T) {
		origPipe := openWindowsSSHAgentPipe
		origEnvDial := dialSSHAgentEnv
		t.Cleanup(func() {
			openWindowsSSHAgentPipe = origPipe
			dialSSHAgentEnv = origEnvDial
		})

		var pipeTried atomic.Int32
		openWindowsSSHAgentPipe = func() (io.ReadWriteCloser, error) {
			pipeTried.Add(1)
			return nil, os.ErrNotExist
		}
		var getenvCalled atomic.Bool
		getenv := func(k string) string {
			getenvCalled.Store(true)
			if k == "SSH_AUTH_SOCK" {
				return "/tmp/fake-git-bash-agent.sock"
			}
			return ""
		}

		// 直接校验 Windows 分支（无论在什么宿主机上跑）
		conn, err := dialSSHAgentForOS("windows", getenv)
		if conn != nil || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Windows 管道不存在时应返回 ErrNotExist：conn=%v err=%v", conn, err)
		}
		if getenvCalled.Load() {
			t.Fatal("Windows 平台绝不能读取 SSH_AUTH_SOCK")
		}
		if pipeTried.Load() != 1 {
			t.Fatalf("Windows 平台应尝试打开 openssh-ssh-agent 命名管道 1 次，实际 %d 次", pipeTried.Load())
		}

		// 在 Windows 上端到端走 HasSSHAgentKeys(getenv) 也必须返回 false 且不读 SSH_AUTH_SOCK
		if runtime.GOOS == "windows" {
			getenvCalled.Store(false)
			if HasSSHAgentKeys(getenv) {
				t.Fatal("Windows 无命名管道时即使设置了 SSH_AUTH_SOCK 也必须返回 false")
			}
			if getenvCalled.Load() {
				t.Fatal("Windows 下 HasSSHAgentKeys 绝不能调用 getenv 读取 SSH_AUTH_SOCK")
			}
		}
	})

	t.Run("empty-and-nonempty-agent-and-immediate-close", func(t *testing.T) {
		origEnvDial := dialSSHAgentEnv
		t.Cleanup(func() { dialSSHAgentEnv = origEnvDial })

		// 1. 空 agent -> false 且立即关闭连接
		emptyKR := agent.NewKeyring()
		var emptyHandle *trackingCloserConn
		dialSSHAgentEnv = func(getenv func(string) string) (io.ReadWriteCloser, error) {
			var conn io.ReadWriteCloser
			conn, emptyHandle = serveKeyring(emptyKR)
			return conn, nil
		}
		if HasSSHAgentKeys(nil) {
			t.Fatal("空 ssh-agent 必须返回 false")
		}
		if emptyHandle == nil || emptyHandle.closed.Load() == 0 {
			t.Fatal("空 ssh-agent 探测结束后必须立即关闭句柄")
		}

		// 2. 持有至少 1 把密钥的 agent -> true 且立即关闭连接
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		fullKR := agent.NewKeyring()
		if err := fullKR.Add(agent.AddedKey{PrivateKey: priv}); err != nil {
			t.Fatal(err)
		}
		var fullHandle *trackingCloserConn
		dialSSHAgentEnv = func(getenv func(string) string) (io.ReadWriteCloser, error) {
			var conn io.ReadWriteCloser
			conn, fullHandle = serveKeyring(fullKR)
			return conn, nil
		}
		if !HasSSHAgentKeys(nil) {
			t.Fatal("非空 ssh-agent 必须返回 true")
		}
		if fullHandle == nil || fullHandle.closed.Load() == 0 {
			t.Fatal("非空 ssh-agent 探测结束后必须立即关闭句柄")
		}

		// 3. 拨号失败或 nil -> fail-safe false
		dialSSHAgentEnv = func(func(string) string) (io.ReadWriteCloser, error) {
			return nil, errors.New("agent unavailable")
		}
		if HasSSHAgentKeys(nil) {
			t.Fatal("连接 agent 失败必须安全返回 false")
		}
	})

	t.Run("unix-branch-uses-getenv-SSH_AUTH_SOCK", func(t *testing.T) {
		conn, err := dialSSHAgentForOS("linux", func(string) string { return "" })
		if conn != nil || err != nil {
			t.Fatalf("非 Windows 空 SSH_AUTH_SOCK 应返回 (nil, nil)：conn=%v err=%v", conn, err)
		}
		conn, err = dialSSHAgentForOS("linux", func(k string) string {
			if k == "SSH_AUTH_SOCK" {
				return filepath.Join(t.TempDir(), "nonexistent.sock")
			}
			return ""
		})
		if conn != nil || err == nil {
			t.Fatalf("非 Windows 指向不存在套接字时应返回错误：conn=%v err=%v", conn, err)
		}
	})
}

// R32 (B223): UnknownHostError.JSONDetail() 在 Config / Target 为空时省略对应字段保持 100% 向后兼容，
// 非空时输出 "config" 与 "target" 供跨项目/跳板机场景精确路由。
func TestR32UnknownHostErrorJSONDetailOptionalConfigAndTarget(t *testing.T) {
	base := &UnknownHostError{
		Addr:        "10.0.0.1:22",
		Fingerprint: "SHA256:abc",
		KeyType:     "ssh-ed25519",
	}
	gotBase := base.JSONDetail()
	wantBase := map[string]any{
		"kind":        "unknown-host",
		"addr":        "10.0.0.1:22",
		"fingerprint": "SHA256:abc",
	}
	if !reflect.DeepEqual(gotBase, wantBase) {
		t.Fatalf("空 Config/Target 时 JSONDetail 不应包含多余字段：got=%v want=%v", gotBase, wantBase)
	}

	full := &UnknownHostError{
		Addr:        "10.0.0.2:22",
		Fingerprint: "SHA256:def",
		KeyType:     "ssh-ed25519",
		JumpLabel:   "bastion",
		Config:      "/work/projB/ferry.yaml",
		Target:      "prod",
	}
	gotFull := full.JSONDetail()
	wantFull := map[string]any{
		"kind":        "unknown-host",
		"addr":        "10.0.0.2:22",
		"fingerprint": "SHA256:def",
		"jump":        "bastion",
		"config":      "/work/projB/ferry.yaml",
		"target":      "prod",
	}
	if !reflect.DeepEqual(gotFull, wantFull) {
		t.Fatalf("设置 Config/Target 时 JSONDetail 不符：got=%v want=%v", gotFull, wantFull)
	}
}
