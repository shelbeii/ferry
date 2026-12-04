package engine

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/captain/ferry/internal/agent"
	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
)

func isolateFerryHome(t *testing.T) {
	t.Helper()
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)
}

// blackholeConn 模拟 NAT 超时 / VPN 闪断后的半开黑洞连接：开启 blackhole 后吞掉双向所有数据但不发 FIN/RST。
type blackholeConn struct {
	net.Conn
	blackhole atomic.Bool
	closed    chan struct{}
	once      sync.Once
}

func newBlackholeConn(c net.Conn) *blackholeConn {
	return &blackholeConn{Conn: c, closed: make(chan struct{})}
}

func (b *blackholeConn) Read(p []byte) (int, error) {
	for {
		if b.blackhole.Load() {
			<-b.closed
			return 0, io.EOF
		}
		_ = b.Conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		n, err := b.Conn.Read(p)
		if n > 0 {
			if b.blackhole.Load() {
				<-b.closed
				return 0, io.EOF
			}
			return n, nil
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			continue
		}
		return 0, err
	}
}

func (b *blackholeConn) Write(p []byte) (int, error) {
	if b.blackhole.Load() {
		// 模拟本机内核发送缓冲吃下小包但对端永远收不到
		return len(p), nil
	}
	return b.Conn.Write(p)
}

func (b *blackholeConn) Close() error {
	b.once.Do(func() { close(b.closed) })
	return b.Conn.Close()
}

type blackholeServeSSHD struct {
	port           int
	fp             string
	sftpDir        string
	stallFirstSYN  atomic.Bool
	delayHandshake atomic.Int64 // 纳秒：握手前休眠时长，用于测试并发共享拨号取消与 Reporter 隔离
	stallExec      atomic.Bool  // true 时接受 exec 通道但不回复，模拟启动常驻 agent 时卡住
	mu             sync.Mutex
	conns          []*blackholeConn
}

func newBlackholeServeSSHD(t *testing.T) *blackholeServeSSHD {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return nil, nil },
		PasswordCallback:  func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	d := &blackholeServeSSHD{
		port: ln.Addr().(*net.TCPAddr).Port,
		fp:   ssh.FingerprintSHA256(signer.PublicKey()),
	}
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			if d.stallFirstSYN.CompareAndSwap(true, false) {
				// 第 1 次连接接受 TCP 后静默卡死在 SSH 握手阶段（模拟路由切换期黑洞）
				t.Cleanup(func() { raw.Close() })
				continue
			}
			bc := newBlackholeConn(raw)
			d.mu.Lock()
			d.conns = append(d.conns, bc)
			d.mu.Unlock()
			go func(nc *blackholeConn) {
				defer nc.Close()
				if delay := time.Duration(d.delayHandshake.Load()); delay > 0 {
					time.Sleep(delay)
				}
				sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go func() {
					for r := range reqs {
						if r.WantReply && !nc.blackhole.Load() {
							_ = r.Reply(true, nil)
						}
					}
				}()
				for nch := range chans {
					if nc.blackhole.Load() {
						continue
					}
					ch, creqs, err := nch.Accept()
					if err != nil {
						continue
					}
					go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
						for r := range creqs {
							if r.Type == "subsystem" && len(r.Payload) >= 4 && string(r.Payload[4:]) == "sftp" {
								_ = r.Reply(true, nil)
								go func() {
									defer ch.Close()
									var opts []sftp.ServerOption
									if d.sftpDir != "" {
										opts = append(opts, sftp.WithServerWorkingDirectory(d.sftpDir))
									}
									if srv, err := sftp.NewServer(ch, opts...); err == nil {
										_ = srv.Serve()
									}
								}()
								return
							}
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							if d.stallExec.Load() {
								// 接受了 channel，但对 exec 请求静默不回复（模拟启动常驻 agent 时卡住等待取消）
								<-nc.closed
								return
							}
							var p struct{ Cmd string }
							_ = ssh.Unmarshal(r.Payload, &p)
							_ = r.Reply(true, nil)
							go func(cmd string) {
								code := uint32(0)
								switch {
								case strings.HasSuffix(cmd, " serve"):
									code = uint32(agent.Serve(agent.NewSystem(), ch, ch))
								case strings.Contains(cmd, "echo @@agent"):
									_, _ = io.WriteString(ch, "x86_64\nhas-gzip\n@@agent\ntrusted\n")
								default:
									code = 0
								}
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
								_ = ch.Close()
							}(p.Cmd)
						}
					}(ch, creqs)
				}
			}(bc)
		}
	}()
	return d
}

func writeTestKey(t *testing.T, dir string) string {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return keyPath
}

// 场景 1 & 2：刚在免检窗口内发生半开黑洞断连（OKWithin 仍为 true），紧接着点刷新发起只读请求时，
// 常驻 agent 探活看门狗应在几百毫秒内识破僵尸连接并透明重连成功，零超时报错；后续请求直接复用新连接。
func TestPoolHalfOpenImmediateRefreshAutoReconnects(t *testing.T) {
	isolateFerryHome(t)
	oldProbeAfter, oldProbeTimeout := serveProbeAfter, serveProbeTimeout
	oldReuseAfter, oldReusePing := reuseCheckAfter, reusePingTimeout
	serveProbeAfter = 60 * time.Millisecond
	serveProbeTimeout = 60 * time.Millisecond
	reuseCheckAfter = 10 * time.Second // 保持真实 10s 免检窗口，验证即使在窗口内也能自愈！
	reusePingTimeout = 60 * time.Millisecond
	t.Cleanup(func() {
		serveProbeAfter, serveProbeTimeout = oldProbeAfter, oldProbeTimeout
		reuseCheckAfter, reusePingTimeout = oldReuseAfter, oldReusePing
	})

	sshd := newBlackholeServeSSHD(t)
	dir := t.TempDir()
	keyPath := writeTestKey(t, dir)
	pool := NewPool(time.Minute)
	defer pool.Close()

	f := &config.File{
		Path:    filepath.Join(dir, "ferry.yaml"),
		Project: "demo",
		Targets: map[string]*config.Target{
			"prod": {
				Name: "prod", Host: "127.0.0.1", Port: sshd.port, User: "root",
				Auth: "key", IdentityFile: keyPath, HostKey: sshd.fp, Root: dir,
			},
		},
	}

	callHistory := func(ctx context.Context) error {
		e := &Engine{File: f, Pool: pool, Rep: &recRep{}, Ctx: ctx}
		s, err := e.connect(f.Targets["prod"])
		if err != nil {
			return err
		}
		defer s.close()
		var page proto.HistoryPage
		return s.callData("history", &proto.Request{HistoryQuery: &proto.HistoryQuery{Limit: 5}}, &page)
	}

	// 第 1 次请求：建立连接并启动常驻 agentServer
	if err := callHistory(context.Background()); err != nil {
		t.Fatalf("首次查询失败：%v", err)
	}
	sshd.mu.Lock()
	if len(sshd.conns) != 1 {
		t.Fatalf("应建立 1 条连接，实际 %d", len(sshd.conns))
	}
	firstConn := sshd.conns[0]
	sshd.mu.Unlock()

	// 模拟 VPN 闪断：第 1 条连接瞬间进入半开黑洞（不发 FIN/RST，且距离上次成功不足 10ms，仍在 10s 免检窗口内）
	firstConn.blackhole.Store(true)

	// 用户立刻点「刷新」：第 1 次刷新即应通过看门狗识破死连接并透明重连返回成功，无需超时重试！
	t0 := time.Now()
	if err := callHistory(context.Background()); err != nil {
		t.Fatalf("半开黑洞后首次刷新应自动透明重连成功，实际报错：%v", err)
	}
	if d := time.Since(t0); d > 1500*time.Millisecond {
		t.Fatalf("透明重连耗时过长：%v", d)
	}
	sshd.mu.Lock()
	totalConns := len(sshd.conns)
	sshd.mu.Unlock()
	if totalConns != 2 {
		t.Fatalf("应自动丢弃僵尸连接并新建第 2 条连接，实际总连接数 %d", totalConns)
	}
}

// 场景 3：即使前一次请求因用户提前取消退出（返回 ErrCanceled），连接归还后也不会刷新 okAt 跳过探活，
// 下一次点击刷新立刻 Ping 识破死连接并重连成功，绝不会连续多次复用同一死连接。
func TestPoolCanceledRequestDoesNotSuppressDeadConnDetection(t *testing.T) {
	isolateFerryHome(t)
	oldReuseAfter, oldReusePing := reuseCheckAfter, reusePingTimeout
	oldProbeAfter := serveProbeAfter
	reuseCheckAfter = 40 * time.Millisecond
	reusePingTimeout = 50 * time.Millisecond
	serveProbeAfter = 5 * time.Second // 关闭 serve 内部快速探活，专门验证 Pool.Acquire 自身的探活闭环
	t.Cleanup(func() {
		reuseCheckAfter, reusePingTimeout = oldReuseAfter, oldReusePing
		serveProbeAfter = oldProbeAfter
	})

	sshd := newBlackholeServeSSHD(t)
	dir := t.TempDir()
	keyPath := writeTestKey(t, dir)
	pool := NewPool(time.Minute)
	defer pool.Close()

	tg := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: sshd.port, User: "root",
		Auth: "key", IdentityFile: keyPath, HostKey: sshd.fp, Root: dir,
	}
	f := &config.File{Path: filepath.Join(dir, "ferry.yaml"), Project: "demo", Targets: map[string]*config.Target{"prod": tg}}

	// 建立初始连接
	e1 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
	s1, err := e1.connect(tg)
	if err != nil {
		t.Fatal(err)
	}
	var page proto.HistoryPage
	if err := s1.callData("history", &proto.Request{HistoryQuery: &proto.HistoryQuery{Limit: 5}}, &page); err != nil {
		t.Fatal(err)
	}
	s1.close()

	// 连接进入黑洞，且等待超过 reuseCheckAfter (40ms)
	sshd.mu.Lock()
	sshd.conns[0].blackhole.Store(true)
	sshd.mu.Unlock()
	time.Sleep(60 * time.Millisecond)

	// 模拟一次被快速取消的请求（仅 15ms 后取消，此时 Ping 尚未跑完就取消返回 ErrCanceled）
	ctxCancel, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	eCanceled := &Engine{File: f, Pool: pool, Rep: &recRep{}, Ctx: ctxCancel}
	if _, err := eCanceled.connect(tg); !errors.Is(err, ErrCanceled) && !errors.Is(err, remote.ErrCanceled) {
		t.Fatalf("短超时请求应返回取消，实际：%v", err)
	}

	// 紧接着立即点第 2 次刷新（距离刚才归还不到 1ms！旧代码因 lastUsed 刚更新会跳过 Ping 继续卡死）：
	// 新代码认 okAt，立刻 Ping 50ms 判死旧连接并重连新连接成功！
	t0 := time.Now()
	e2 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
	s2, err := e2.connect(tg)
	if err != nil {
		t.Fatalf("紧随取消之后的刷新应立即探活并重连成功：%v", err)
	}
	defer s2.close()
	var raw json.RawMessage
	if err := s2.callData("history", &proto.Request{HistoryQuery: &proto.HistoryQuery{Limit: 5}}, &raw); err != nil {
		t.Fatalf("重连后查询失败：%v", err)
	}
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("重连耗时过长：%v", d)
	}
}

// 场景 4：路由切换瞬间第 1 次拨号卡死在半开握手时，若等待方取消，连接池立即中止旧握手，下一次点击立即建立新连接。
func TestPoolAllWaitersCanceledAbortsStuckDial(t *testing.T) {
	isolateFerryHome(t)
	sshd := newBlackholeServeSSHD(t)
	sshd.stallFirstSYN.Store(true)

	dir := t.TempDir()
	keyPath := writeTestKey(t, dir)
	pool := NewPool(time.Minute)
	defer pool.Close()

	tg := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: sshd.port, User: "root",
		Auth: "key", IdentityFile: keyPath, HostKey: sshd.fp, Plain: true,
	}
	f := &config.File{Path: filepath.Join(dir, "ferry.yaml"), Project: "demo", Targets: map[string]*config.Target{"prod": tg}}

	// 第 1 次拨号遇到黑洞握手，60ms 后用户取消重刷
	ctx1, cancel1 := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel1()
	_, _, err := pool.Acquire(&Engine{File: f, Pool: pool, Rep: &recRep{}, Ctx: ctx1}, tg)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("第 1 次拨号取消应返回 ErrCanceled，实际：%v", err)
	}

	// 第 2 次拨号不再被第 1 次卡死的握手阻塞，立即发起新 TCP 连接并成功
	t0 := time.Now()
	_, release, err := pool.Acquire(&Engine{File: f, Pool: pool, Rep: &recRep{}}, tg)
	if err != nil {
		t.Fatalf("第 2 次拨号应立即成功：%v", err)
	}
	defer release()
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("第 2 次拨号不应被旧握手拖慢：%v", d)
	}
}

// 场景 5：仅打开过 SSH（agent 尚未准备）的复用连接刚进入半开状态时，e.connect() 在 prepareAgent 阶段应自动丢弃死连接并透明重连成功。
func TestConnectPrepareAgentHalfOpenAutoReconnects(t *testing.T) {
	isolateFerryHome(t)
	sshd := newBlackholeServeSSHD(t)
	dir := t.TempDir()
	keyPath := writeTestKey(t, dir)
	pool := NewPool(time.Minute)
	defer pool.Close()

	tg := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: sshd.port, User: "root",
		Auth: "key", IdentityFile: keyPath, HostKey: sshd.fp, Root: dir,
	}
	f := &config.File{Path: filepath.Join(dir, "ferry.yaml"), Project: "demo", Targets: map[string]*config.Target{"prod": tg}}

	// 先通过 connectSSH 建好连接但不准备 agent（模拟终端或文件面板先打开了连接）
	e0 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
	s0, err := e0.connectSSH(tg)
	if err != nil {
		t.Fatalf("首次 connectSSH 失败：%v", err)
	}
	s0.close()

	oldHook := testEnsureAgentHook
	var calls atomic.Int32
	testEnsureAgentHook = func(_ *Engine, fs *session) error {
		if calls.Add(1) == 1 {
			// 模拟复用连接在准备 agent 时触发半开断连
			fs.c.Abort()
			return io.EOF
		}
		fs.agent = "/usr/local/lib/ferry/ferry-agent-test"
		fs.arch = "amd64"
		return nil
	}
	t.Cleanup(func() { testEnsureAgentHook = oldHook })

	e1 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
	s1, err := e1.connect(tg)
	if err != nil {
		t.Fatalf("prepareAgent 遇断连时 e.connect 应自动重连成功，实际：%v", err)
	}
	defer s1.close()

	if calls.Load() != 2 {
		t.Fatalf("应重试 prepareAgent 一次（共 2 次），实际 %d", calls.Load())
	}
	sshd.mu.Lock()
	total := len(sshd.conns)
	sshd.mu.Unlock()
	if total != 2 {
		t.Fatalf("应丢弃旧连接并新建第 2 条连接，实际 %d", total)
	}
}

// 场景 6：启动常驻 agent 时调用方主动取消，startAgentServerContext 应立即响应取消返回 ErrCanceled，
// 且不能把 srvFailedAt 置为失败冷却 5 分钟。
func TestStartAgentServerCancelDoesNotPoisonRetry(t *testing.T) {
	isolateFerryHome(t)
	sshd := newBlackholeServeSSHD(t)
	sshd.stallExec.Store(true)

	dir := t.TempDir()
	keyPath := writeTestKey(t, dir)
	pool := NewPool(time.Minute)
	defer pool.Close()

	tg := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: sshd.port, User: "root",
		Auth: "key", IdentityFile: keyPath, HostKey: sshd.fp, Root: dir,
	}
	f := &config.File{Path: filepath.Join(dir, "ferry.yaml"), Project: "demo", Targets: map[string]*config.Target{"prod": tg}}

	ctxCancel, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	e1 := &Engine{File: f, Pool: pool, Rep: &recRep{}, Ctx: ctxCancel}
	s1, err := e1.connectSSH(tg)
	if err != nil {
		t.Fatal(err)
	}
	s1.agent = "/usr/local/lib/ferry/ferry-agent-test"

	t0 := time.Now()
	_, err = s1.server()
	if !errors.Is(err, remote.ErrCanceled) {
		t.Fatalf("启动常驻 agent 时取消应返回 ErrCanceled，实际：%v", err)
	}
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("取消响应过慢：%v", d)
	}
	s1.srvMu.Lock()
	failedAt := s1.srvFailedAt
	s1.srvMu.Unlock()
	if !failedAt.IsZero() {
		t.Fatalf("调用方主动取消不应污染 srvFailedAt，实际：%v", failedAt)
	}
	s1.close()

	// 恢复正常后，同一连接立即可以启动常驻 agent（不被 5 分钟冷却卡住）
	sshd.stallExec.Store(false)
	e2 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
	s2, err := e2.connectSSH(tg)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.close()
	s2.agent = "/usr/local/lib/ferry/ferry-agent-test"
	srv, err := s2.server()
	if err != nil || srv == nil {
		t.Fatalf("恢复后应立即成功启动常驻 agent，实际 srv=%v err=%v", srv, err)
	}
}

type guardReporter struct {
	quietReporter
	closed           atomic.Bool
	writesAfterClose atomic.Int32
	mu               sync.Mutex
	infos            []string
	warns            []string
}

func (g *guardReporter) noteWrite() {
	if g.closed.Load() {
		g.writesAfterClose.Add(1)
	}
}

func (g *guardReporter) Step(string, ...any)  { g.noteWrite() }
func (g *guardReporter) Error(string, ...any) { g.noteWrite() }
func (g *guardReporter) Info(format string, args ...any) {
	g.noteWrite()
	g.mu.Lock()
	g.infos = append(g.infos, fmt.Sprintf(format, args...))
	g.mu.Unlock()
}
func (g *guardReporter) Warn(format string, args ...any) {
	g.noteWrite()
	g.mu.Lock()
	g.warns = append(g.warns, fmt.Sprintf(format, args...))
	g.mu.Unlock()
}

// 场景 7：并发共享拨号时，发起方 A 取消并退出，等待方 B 继续等待并成功拿到连接：
// 1）拨号协程绝不向已退出的 A 的 Reporter 写入；2）拨号期间的警告安全转交给真正拿到连接的 B；3）dialWaiters 精确归零。
func TestPoolDialCreatorCanceledWaiterSucceedsSafely(t *testing.T) {
	isolateFerryHome(t)
	sshd := newBlackholeServeSSHD(t)
	sshd.delayHandshake.Store(int64(140 * time.Millisecond))

	dir := t.TempDir()
	keyPath := writeTestKey(t, dir)
	pool := NewPool(time.Minute)
	defer pool.Close()

	// HostKey 留空 + AcceptNewHostKey=true：握手完成后会触发 OnNewHostKey -> Rep.Warn(...)
	tg := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: sshd.port, User: "root",
		Auth: "key", IdentityFile: keyPath, Plain: true,
	}
	f := &config.File{Path: filepath.Join(dir, "ferry.yaml"), Project: "demo", Targets: map[string]*config.Target{"prod": tg}}

	repA := &guardReporter{}
	repB := &guardReporter{}

	ctxA, cancelA := context.WithTimeout(context.Background(), 45*time.Millisecond)
	defer cancelA()

	errA := make(chan error, 1)
	go func() {
		_, _, err := pool.Acquire(&Engine{File: f, Pool: pool, Rep: repA, AcceptNewHostKey: true, Ctx: ctxA}, tg)
		repA.closed.Store(true)
		errA <- err
	}()

	// 等 A 已经建好 dialing 条目后，B 加入共享等待
	time.Sleep(15 * time.Millisecond)
	cnB, relB, errB := pool.Acquire(&Engine{File: f, Pool: pool, Rep: repB, AcceptNewHostKey: true}, tg)
	if errB != nil {
		t.Fatalf("等待方 B 应成功拿到共享拨号的连接：%v", errB)
	}
	defer relB()
	if cnB == nil || !cnB.c.Alive() {
		t.Fatal("B 拿到的连接应有效且存活")
	}

	if err := <-errA; !errors.Is(err, ErrCanceled) {
		t.Fatalf("发起方 A 应返回 ErrCanceled，实际：%v", err)
	}
	if n := repA.writesAfterClose.Load(); n != 0 {
		t.Fatalf("发起方 A 退出后拨号协程不应再写入其 Reporter，实际写入 %d 次", n)
	}
	repB.mu.Lock()
	bWarns := append([]string(nil), repB.warns...)
	repB.mu.Unlock()
	if len(bWarns) == 0 || !strings.Contains(bWarns[0], "主机公钥") {
		t.Fatalf("发起方 A 退出后产生的拨号警告应转交给 B，实际 B 收到：%v", bWarns)
	}

	// 验证只建立了 1 条底层 TCP 连接，且 dialWaiters 已精确归零
	sshd.mu.Lock()
	totalConns := len(sshd.conns)
	sshd.mu.Unlock()
	if totalConns != 1 {
		t.Fatalf("A 与 B 应共享同一次拨号（1 条连接），实际 %d", totalConns)
	}
	pool.mu.Lock()
	ent := pool.entries[poolKey(f, tg)]
	waiters := -1
	if ent != nil {
		waiters = ent.dialWaiters
	}
	pool.mu.Unlock()
	if waiters != 0 {
		t.Fatalf("共享拨号完成后 dialWaiters 应归零，实际 %d", waiters)
	}
}

// 场景 8：文件面板只读操作（ListDir）遇到复用连接在免检窗口内半开黑洞：
// withReadClient 看门狗快速识破死连接并透明重连，第 1 次打开目录即成功返回文件列表。
func TestListDirHalfOpenAutoReconnects(t *testing.T) {
	isolateFerryHome(t)
	oldFileAfter, oldFileTimeout := fileOpProbeAfter, fileOpProbeTimeout
	oldReuseAfter := reuseCheckAfter
	fileOpProbeAfter = 50 * time.Millisecond
	fileOpProbeTimeout = 50 * time.Millisecond
	reuseCheckAfter = 10 * time.Second
	t.Cleanup(func() {
		fileOpProbeAfter, fileOpProbeTimeout = oldFileAfter, oldFileTimeout
		reuseCheckAfter = oldReuseAfter
	})

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	sshd := newBlackholeServeSSHD(t)
	sshd.sftpDir = dir
	keyPath := writeTestKey(t, dir)
	pool := NewPool(time.Minute)
	defer pool.Close()

	tg := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: sshd.port, User: "root",
		Auth: "key", IdentityFile: keyPath, HostKey: sshd.fp, Plain: true,
	}
	f := &config.File{Path: filepath.Join(dir, "ferry.yaml"), Project: "demo", Targets: map[string]*config.Target{"prod": tg}}

	e1 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
	l1, err := e1.ListDir("prod", ".")
	if err != nil {
		t.Fatalf("首次 ListDir 失败：%v", err)
	}
	if len(l1.Entries) == 0 {
		t.Fatal("首次 ListDir 应看到测试文件")
	}

	// 立即将第 1 条连接置为半开黑洞（仍在 10s 免检窗口内）
	sshd.mu.Lock()
	sshd.conns[0].blackhole.Store(true)
	sshd.mu.Unlock()

	t0 := time.Now()
	e2 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
	l2, err := e2.ListDir("prod", ".")
	if err != nil {
		t.Fatalf("半开黑洞后首次 ListDir 应自动透明重连成功，实际：%v", err)
	}
	if len(l2.Entries) == 0 {
		t.Fatal("重连后 ListDir 应返回目录项")
	}
	if d := time.Since(t0); d > 1500*time.Millisecond {
		t.Fatalf("ListDir 透明重连耗时过长：%v", d)
	}
	sshd.mu.Lock()
	total := len(sshd.conns)
	sshd.mu.Unlock()
	if total != 2 {
		t.Fatalf("应自动建立第 2 条连接，实际 %d", total)
	}
}

// 场景 9：两个并发请求共用连接时，其中一个发现连接已断并调用 Abort + release，
// 连接池应立即从索引摘除死条目，紧随其后的 Acquire 直接重拨新连接，不再命中死条目并重复打印断连日志。
func TestPoolReleaserEvictsDeadEntryWithoutDuplicateLog(t *testing.T) {
	isolateFerryHome(t)
	sshd := newBlackholeServeSSHD(t)
	dir := t.TempDir()
	keyPath := writeTestKey(t, dir)
	pool := NewPool(time.Minute)
	defer pool.Close()

	tg := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: sshd.port, User: "root",
		Auth: "key", IdentityFile: keyPath, HostKey: sshd.fp, Plain: true,
	}
	f := &config.File{Path: filepath.Join(dir, "ferry.yaml"), Project: "demo", Targets: map[string]*config.Target{"prod": tg}}

	cn1, rel1, err := pool.Acquire(&Engine{File: f, Pool: pool, Rep: &recRep{}}, tg)
	if err != nil {
		t.Fatal(err)
	}
	_, rel2, err := pool.Acquire(&Engine{File: f, Pool: pool, Rep: &recRep{}}, tg)
	if err != nil {
		t.Fatal(err)
	}
	defer rel2()

	// 请求 1 发现连接已死并释放（此时请求 2 仍持有引用，users=1）
	cn1.c.Abort()
	rel1()

	// 请求 1 立刻重连：Pool.Acquire 应直接新建连接，不应再次命中死条目打印「连接已断开，重新连接」
	rep := &guardReporter{}
	cnNew, relNew, err := pool.Acquire(&Engine{File: f, Pool: pool, Rep: rep}, tg)
	if err != nil {
		t.Fatalf("重连应成功：%v", err)
	}
	defer relNew()
	if cnNew == cn1 {
		t.Fatal("不应再复用已判死的旧连接")
	}
	rep.mu.Lock()
	infos := append([]string(nil), rep.infos...)
	rep.mu.Unlock()
	for _, info := range infos {
		if strings.Contains(info, "连接已断开") {
			t.Fatalf("已通过 releaser 摘除死连接后，Pool.Acquire 不应重复打印断连日志：%q", info)
		}
	}
}
