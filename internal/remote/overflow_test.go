package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// fakeSSHD 本机上的一个 sshd：每条连接最多开 maxSessions 个会话（像 OpenSSH 的 MaxSessions），exec 一律输出 ok。
type fakeSSHD struct {
	addr  *net.TCPAddr
	key   ssh.PublicKey
	conns atomic.Int32 // 建立过的连接数
	out   string       // exec 的输出；空 = "ok\n"
}

func newFakeSSHD(t *testing.T, maxSessions int) *fakeSSHD {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	d := &fakeSSHD{addr: ln.Addr().(*net.TCPAddr), key: signer.PublicKey()}
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			d.conns.Add(1)
			go d.serve(nc, cfg, maxSessions)
		}
	}()
	return d
}

func (d *fakeSSHD) serve(nc net.Conn, cfg *ssh.ServerConfig, maxSessions int) {
	_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	var mu sync.Mutex
	open := 0
	for nch := range chans {
		mu.Lock()
		full := open >= maxSessions
		if !full {
			open++
		}
		mu.Unlock()
		if full {
			nch.Reject(ssh.ConnectionFailed, "open failed") // OpenSSH 会话数到了 MaxSessions 时就这样回
			continue
		}
		ch, creqs, err := nch.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer func() {
				mu.Lock()
				open--
				mu.Unlock()
			}()
			for r := range creqs {
				if r.Type != "exec" {
					r.Reply(false, nil)
					continue
				}
				r.Reply(true, nil)
				out := d.out
				if out == "" {
					out = "ok\n"
				}
				ch.Write([]byte(out))
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				ch.Close()
			}
		}()
	}
}

func (d *fakeSSHD) dial(t *testing.T) *Client {
	t.Helper()
	c, err := Dial(Options{Host: "127.0.0.1", Port: d.addr.Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil }, HostKey: ssh.FingerprintSHA256(d.key)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// 会话数到了服务器的上限：另建一条连接接着开，不报错；主连接关闭时一起关。
func TestSessionLimitOverflow(t *testing.T) {
	d := newFakeSSHD(t, 2)
	c := d.dial(t)
	var held []*ssh.Session
	for i := 0; i < 5; i++ {
		s, err := c.newSession()
		if err != nil {
			t.Fatalf("第 %d 个会话：%v", i+1, err)
		}
		held = append(held, s)
	}
	if n := d.conns.Load(); n != 3 {
		t.Fatalf("5 个会话、每条最多 2 个：应共 3 条连接，实际 %d", n)
	}
	out, res, err := c.Output("x")
	if err != nil || res.Code != 0 || out != "ok\n" {
		t.Fatalf("开满后执行命令：%q %v %v", out, res, err)
	}
	for _, s := range held {
		s.Close()
	}
	c.Close()
	c.extraMu.Lock()
	defer c.extraMu.Unlock()
	if len(c.extra) != 0 {
		t.Fatalf("主连接关闭后另建的连接应一起关闭")
	}
}

// 另建的连接也有上限：最多 maxExtra 条，再满就报服务器的原错误。
func TestSessionLimitMaxExtra(t *testing.T) {
	d := newFakeSSHD(t, 1)
	c := d.dial(t)
	for i := 0; i < 1+maxExtra; i++ {
		if _, err := c.newSession(); err != nil {
			t.Fatalf("第 %d 个会话：%v", i+1, err)
		}
	}
	if _, err := c.newSession(); err == nil || !isSessionLimit(err) {
		t.Fatalf("超过上限应报会话数上限：%v", err)
	}
	if n := d.conns.Load(); n != int32(1+maxExtra) {
		t.Fatalf("连接数：%d", n)
	}
}

// R02(a): 溢出连接存在活跃会话时，取消 open / SFTP 尝试不得关闭或摘除健康的 c.extra，
// 也不得继续遍历或新拨多余的 SSH 连接（覆盖已有连接 tryExisting 与新建后 post-dial 两条路径）。
func TestR02OverflowCancelKeepsHealthyExtraAndDoesNotDialNew(t *testing.T) {
	t.Run("existing-extra-intact-and-no-redial", func(t *testing.T) {
		d := newFakeSSHD(t, 2)
		c := d.dial(t)

		// 主连接开满 2 个，e1 开满 2 个，e2 开 1 个 -> c.extra = [e1, e2]，共 3 条连接
		var held []*ssh.Session
		for i := range 5 {
			s, err := c.newSession()
			if err != nil {
				t.Fatalf("预填第 %d 个会话失败：%v", i+1, err)
			}
			held = append(held, s)
		}
		t.Cleanup(func() {
			for _, s := range held {
				_ = s.Close()
			}
		})

		c.extraMu.Lock()
		if len(c.extra) != 2 {
			c.extraMu.Unlock()
			t.Fatalf("期望 2 条溢出连接，实际 %d", len(c.extra))
		}
		e1, e2 := c.extra[0], c.extra[1]
		c.extraMu.Unlock()
		connsBefore := d.conns.Load()

		var extraCalls atomic.Int32
		err := c.onSessionConn(func(conn *ssh.Client) error {
			if conn == c.ssh {
				// 主连接已满，返回真实 MaxSessions 拒绝错误
				_, serr := conn.NewSession()
				return serr
			}
			extraCalls.Add(1)
			return ErrCanceled
		})
		if !errors.Is(err, ErrCanceled) {
			t.Fatalf("期望返回 ErrCanceled，实际：%v", err)
		}
		if got := extraCalls.Load(); got != 1 {
			t.Fatalf("首个溢出连接返回 ErrCanceled 后应立即中止遍历，实际尝试了 %d 条", got)
		}
		if got := d.conns.Load(); got != connsBefore {
			t.Fatalf("ErrCanceled 后不得拨号新溢出连接：before=%d after=%d", connsBefore, got)
		}
		c.extraMu.Lock()
		gotExtra := append([]*Client(nil), c.extra...)
		c.extraMu.Unlock()
		if len(gotExtra) != 2 || gotExtra[0] != e1 || gotExtra[1] != e2 {
			t.Fatalf("ErrCanceled 不得摘除健康溢出连接：%v", gotExtra)
		}
		if !e1.Alive() || !e2.Alive() {
			t.Fatalf("健康溢出连接被误杀：e1.Alive=%v e2.Alive=%v", e1.Alive(), e2.Alive())
		}
		// e2 仍有空余槽位，应能继续正常执行命令
		if out, _, oerr := e2.Output("ok"); oerr != nil || out != "ok\n" {
			t.Fatalf("溢出连接 e2 应保持可用：out=%q err=%v", out, oerr)
		}
	})

	t.Run("post-dial-cancel-keeps-shared-new-extra-alive", func(t *testing.T) {
		d := newFakeSSHD(t, 2)
		c := d.dial(t)

		// 占满主连接（2 个会话），c.extra 为空
		var held []*ssh.Session
		for range 2 {
			s, err := c.newSession()
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, s)
		}
		t.Cleanup(func() {
			for _, s := range held {
				_ = s.Close()
			}
		})

		var dialedClient atomic.Pointer[Client]
		origDial := dialExtraContext
		t.Cleanup(func() { dialExtraContext = origDial })
		dialExtraContext = func(ctx context.Context, o Options) (*Client, error) {
			cl, err := origDial(ctx, o)
			if err == nil {
				dialedClient.Store(cl)
			}
			return cl, err
		}

		// 模拟 SFTP 拨号完成并纳管进 c.extra 后，并发终端已复用该连接，紧接着 SFTP open 返回 ErrCanceled
		var concurrentSess *ssh.Session
		var concurrentErr error
		err := c.onSessionConn(func(conn *ssh.Client) error {
			if conn == c.ssh {
				_, serr := conn.NewSession()
				return serr
			}
			// 此时 e 已入 c.extra：模拟并发协程立刻在 e 上打开活跃会话
			concurrentSess, concurrentErr = c.newSession()
			return ErrCanceled
		})
		if !errors.Is(err, ErrCanceled) {
			t.Fatalf("期望返回 ErrCanceled，实际：%v", err)
		}
		if concurrentErr != nil || concurrentSess == nil {
			t.Fatalf("并发协程应成功复用新建溢出连接：sess=%v err=%v", concurrentSess, concurrentErr)
		}
		defer concurrentSess.Close()

		e := dialedClient.Load()
		if e == nil || !e.Alive() {
			t.Fatalf("新建溢出连接在 ErrCanceled 后必须保持存活：%v", e)
		}
		c.extraMu.Lock()
		inPool := len(c.extra) == 1 && c.extra[0] == e
		c.extraMu.Unlock()
		if !inPool {
			t.Fatalf("新建溢出连接在 ErrCanceled 后不得从 c.extra 摘除")
		}
		// 并发会话应仍能在 e 上正常执行命令
		out, oerr := concurrentSess.Output("echo hi")
		if oerr != nil || string(out) != "ok\n" {
			t.Fatalf("并发会话不应被 ErrCanceled 误杀：out=%q err=%v", string(out), oerr)
		}
	})
}

// R02(b): 溢出连接存活且遇到非断连错误（如目标 sshd 禁用 SFTP 子系统）时，
// 不得误杀共享溢出连接，也不得白白拨号新连接，直接返回错误给调用方。
func TestR02OverflowSubsystemErrorKeepsHealthyExtra(t *testing.T) {
	t.Run("existing-extra-sftp-disabled", func(t *testing.T) {
		// fakeSSHD 仅接受 exec 请求，拒绝 subsystem("sftp") -> 真实返回 "ssh: subsystem request failed"
		d := newFakeSSHD(t, 2)
		c := d.dial(t)

		// 主连接 2 个满 + e1 开 1 个活跃会话（留 1 个槽位给 SFTP 尝试）
		var held []*ssh.Session
		for range 3 {
			s, err := c.newSession()
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, s)
		}
		t.Cleanup(func() {
			for _, s := range held {
				_ = s.Close()
			}
		})

		c.extraMu.Lock()
		if len(c.extra) != 1 {
			c.extraMu.Unlock()
			t.Fatalf("期望 1 条溢出连接，实际 %d", len(c.extra))
		}
		e1 := c.extra[0]
		c.extraMu.Unlock()
		connsBefore := d.conns.Load()

		_, err := c.sftpClientContext(context.Background())
		if err == nil || !strings.Contains(err.Error(), "subsystem") {
			t.Fatalf("期望返回 SFTP 子系统失败错误，实际：%v", err)
		}
		if got := d.conns.Load(); got != connsBefore {
			t.Fatalf("子系统错误不得拨号新溢出连接：before=%d after=%d", connsBefore, got)
		}
		c.extraMu.Lock()
		stillPresent := len(c.extra) == 1 && c.extra[0] == e1
		c.extraMu.Unlock()
		if !stillPresent || !e1.Alive() {
			t.Fatalf("SFTP 子系统错误不得关闭或摘除健康溢出连接：present=%v alive=%v", stillPresent, e1.Alive())
		}
		// e1 上的活跃会话与后续命令应完全正常
		if out, _, oerr := e1.Output("check"); oerr != nil || out != "ok\n" {
			t.Fatalf("健康溢出连接应可继续使用：out=%q err=%v", out, oerr)
		}
	})

	t.Run("post-dial-subsystem-error-keeps-new-extra", func(t *testing.T) {
		d := newFakeSSHD(t, 2)
		c := d.dial(t)

		// 占满主连接（2 个），c.extra 为空；首次 SFTP 触发新拨 e1 并命中 subsystem 拒绝
		var held []*ssh.Session
		for range 2 {
			s, err := c.newSession()
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, s)
		}
		t.Cleanup(func() {
			for _, s := range held {
				_ = s.Close()
			}
		})

		_, err := c.sftpClientContext(context.Background())
		if err == nil || !strings.Contains(err.Error(), "subsystem") {
			t.Fatalf("期望返回 SFTP 子系统失败错误，实际：%v", err)
		}
		c.extraMu.Lock()
		if len(c.extra) != 1 || !c.extra[0].Alive() {
			c.extraMu.Unlock()
			t.Fatalf("新建的健康溢出连接遇到子系统错误不应被销毁：len=%d", len(c.extra))
		}
		e1 := c.extra[0]
		c.extraMu.Unlock()
		if out, _, oerr := e1.Output("check"); oerr != nil || out != "ok\n" {
			t.Fatalf("新建溢出连接应仍可执行命令：out=%q err=%v", out, oerr)
		}
	})
}

// R02(c): 溢出连接确实失活（!e.Alive() 或 ConnLost(err2)）时必须被摘除并关闭，并能正常恢复建连。
func TestR02OverflowDeadExtraIsRemovedAndClosed(t *testing.T) {
	t.Run("existing-dead-extra-removed-and-recovered", func(t *testing.T) {
		d := newFakeSSHD(t, 1)
		c := d.dial(t)

		// 主连接满（1 个），再开 1 个触发 e1，随后释放 e1 上的会话
		sMain, err := c.newSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sMain.Close()
		sExtra, err := c.newSession()
		if err != nil {
			t.Fatal(err)
		}
		_ = sExtra.Close()

		c.extraMu.Lock()
		if len(c.extra) != 1 {
			c.extraMu.Unlock()
			t.Fatalf("期望 1 条溢出连接，实际 %d", len(c.extra))
		}
		deadExtra := c.extra[0]
		c.extraMu.Unlock()

		// 模拟溢出连接真正断死
		_ = deadExtra.Close()
		if deadExtra.Alive() {
			t.Fatal("Close 后 deadExtra.Alive() 应为 false")
		}

		// 再次开会话：必须摘除 deadExtra 并拨号新连接成功恢复
		sNew, err := c.newSession()
		if err != nil {
			t.Fatalf("应摘除失效溢出连接并重拨恢复：%v", err)
		}
		defer sNew.Close()

		c.extraMu.Lock()
		extras := append([]*Client(nil), c.extra...)
		c.extraMu.Unlock()
		if len(extras) != 1 || extras[0] == deadExtra || !extras[0].Alive() {
			t.Fatalf("失效连接应已摘除并替换为新连接：%v", extras)
		}
	})

	t.Run("post-dial-connlost-removed-and-closed", func(t *testing.T) {
		d := newFakeSSHD(t, 1)
		c := d.dial(t)

		sMain, err := c.newSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sMain.Close()

		var dialedClient atomic.Pointer[Client]
		origDial := dialExtraContext
		t.Cleanup(func() { dialExtraContext = origDial })
		dialExtraContext = func(ctx context.Context, o Options) (*Client, error) {
			cl, err := origDial(ctx, o)
			if err == nil {
				dialedClient.Store(cl)
			}
			return cl, err
		}

		err = c.onSessionConn(func(conn *ssh.Client) error {
			if conn == c.ssh {
				_, serr := conn.NewSession()
				return serr
			}
			return io.EOF // ConnLost(io.EOF) == true
		})
		if !errors.Is(err, io.EOF) {
			t.Fatalf("期望返回 io.EOF，实际：%v", err)
		}
		c.extraMu.Lock()
		remaining := len(c.extra)
		c.extraMu.Unlock()
		if remaining != 0 {
			t.Fatalf("post-dial 命中 ConnLost 后必须从 c.extra 摘除，实际剩余 %d", remaining)
		}
		e := dialedClient.Load()
		if e == nil {
			t.Fatal("未拨号新建溢出连接")
		}
		// 异步 Close 应迅速将 e 标记为失活
		deadline := time.Now().Add(2 * time.Second)
		for e.Alive() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if e.Alive() {
			t.Fatal("post-dial 命中 ConnLost 后新建溢出连接应被关闭")
		}
	})
}
