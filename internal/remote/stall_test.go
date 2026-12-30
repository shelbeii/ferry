package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// stuckSSHD 握手、登录都正常，之后什么都不回：不答应开会话，也不回保活（服务器卡住、网络只进不出时就是这样）。
func stuckSSHD(t *testing.T) (*net.TCPAddr, ssh.PublicKey) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { nc.Close() })
			go ssh.NewServerConn(nc, cfg) // 握手完以后不读 chans、reqs
		}
	}()
	return ln.Addr().(*net.TCPAddr), signer.PublicKey()
}

func setHandshakeTimeout(t *testing.T, d time.Duration) {
	old := handshakeTimeout
	handshakeTimeout = d
	t.Cleanup(func() { handshakeTimeout = old })
}

// TCP 连上了，服务器却不回 SSH 的问候：握手限时，不会一直等。
func TestDialHandshakeTimeout(t *testing.T) {
	setHandshakeTimeout(t, 200*time.Millisecond)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			defer nc.Close() // 接受了 TCP，什么都不发
		}
	}()
	start := time.Now()
	_, err = Dial(Options{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil }, HostKey: "SHA256:x"})
	if err == nil {
		t.Fatal("应该失败")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("握手卡住时等了 %v", d)
	}
}

// 等用户输入密码的时间不算在握手限时里。
func TestDialPasswordPromptNotTimed(t *testing.T) {
	setHandshakeTimeout(t, 200*time.Millisecond)
	d := newFakeSSHD(t, 10)
	c, err := Dial(Options{Host: "127.0.0.1", Port: d.addr.Port, User: "u", Auth: "password",
		Password: func() (string, error) { time.Sleep(600 * time.Millisecond); return "p", nil }, HostKey: ssh.FingerprintSHA256(d.key)})
	if err != nil {
		t.Fatalf("输入密码慢了不该算超时：%v", err)
	}
	defer c.Close()
	// 握手完成后不再限时：过了期限照样能用
	time.Sleep(300 * time.Millisecond)
	if out, _, err := c.Output("echo"); err != nil || out != "ok\n" {
		t.Fatalf("握手后的连接：%q %v", out, err)
	}
}

// 服务器不答应开会话时，取消返回 ErrCanceled，超时保留 context.DeadlineExceeded，两者都马上生效。
func TestRunContextCancelWhileOpening(t *testing.T) {
	addr, key := stuckSSHD(t)
	c, err := Dial(Options{Host: "127.0.0.1", Port: addr.Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil }, HostKey: ssh.FingerprintSHA256(key)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. 超时（WithTimeout）必须保留 context.DeadlineExceeded，不得被误转为 ErrCanceled
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.RunContext(ctx, "true", nil, nil); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCanceled) {
		t.Fatalf("超时应保留 context.DeadlineExceeded：%v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("超时后等了 %v", d)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	if _, err := c.StartPipeContext(ctx2, "cat"); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCanceled) {
		t.Fatalf("StartPipeContext 超时应保留 context.DeadlineExceeded：%v", err)
	}

	// 2. 主动取消（WithCancel）必须仍返回 ErrCanceled
	cctx, ccancel := context.WithCancel(context.Background())
	time.AfterFunc(60*time.Millisecond, ccancel)
	if _, err := c.RunContext(cctx, "true", nil, nil); !errors.Is(err, ErrCanceled) {
		t.Fatalf("主动取消应返回 ErrCanceled：%v", err)
	}
	cctx2, ccancel2 := context.WithCancel(context.Background())
	time.AfterFunc(60*time.Millisecond, ccancel2)
	if _, err := c.StartPipeContext(cctx2, "cat"); !errors.Is(err, ErrCanceled) {
		t.Fatalf("StartPipeContext 主动取消应返回 ErrCanceled：%v", err)
	}
}

// 服务器不回保活时，反复量延迟只有一个请求在等，不会每量一次多一个。
func TestLatencySingleFlight(t *testing.T) {
	addr, key := stuckSSHD(t)
	c, err := Dial(Options{Host: "127.0.0.1", Port: addr.Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil }, HostKey: ssh.FingerprintSHA256(key)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Latency(20*time.Millisecond, 0); err != ErrSlow {
		t.Fatalf("应该是 ErrSlow：%v", err)
	}
	c.probeMu.Lock()
	first := c.probe
	c.probeMu.Unlock()
	if first == nil {
		t.Fatal("应该有一个正在进行的测量")
	}
	for range 8 {
		if _, err := c.Latency(10*time.Millisecond, 0); err != ErrSlow {
			t.Fatalf("应该是 ErrSlow：%v", err)
		}
	}
	c.probeMu.Lock()
	same := c.probe == first
	c.probeMu.Unlock()
	if !same {
		t.Fatal("正在量的时候不该再发新的测量")
	}
	if !c.Alive() {
		t.Fatal("慢不等于断了")
	}
}

// 半开黑洞连接（对端静默丢包、不发 FIN/RST）：后台带超时保活应在超时后自动判死并关闭连接，不再永久挂死在 SendRequest。
func TestKeepaliveEvictsHalfOpenConnection(t *testing.T) {

	addr, key := stuckSSHD(t)
	c, err := Dial(Options{
		keepaliveInterval: 40 * time.Millisecond, keepaliveTimeout: 50 * time.Millisecond,
		Host: "127.0.0.1", Port: addr.Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  ssh.FingerprintSHA256(key),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 让 okAt / rxAt 过期以触发下一次保活探针
	past := time.Now().Add(-time.Minute).UnixNano()
	c.okAt.Store(past)
	c.rxAt.Store(past)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if !c.Alive() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("半开黑洞连接应在保活探针超时后自动判死")
}

// 调用方自己的 ctx 取消时，PingContext 应立即返回 ErrCanceled，且不能把正常连接误判为已断开。
func TestPingContextCallerCancelDoesNotKillConn(t *testing.T) {
	c := &Client{
		probeSend: func() error {
			time.Sleep(120 * time.Millisecond)
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := c.PingContext(ctx, time.Second); !errors.Is(err, ErrCanceled) {
		t.Fatalf("调用方取消应返回 ErrCanceled，实际：%v", err)
	}
	if !c.Alive() {
		t.Fatal("调用方主动取消不应把连接标成 dead")
	}
}

// 慢速链路拥塞防误杀：当 keepalive 回包因排队滞后超过探活窗口、但底层持续收到对端入站字节（如 SFTP ACK）时，
// PingContext 必须返回 ErrSlow 且保持连接存活；只有真正完全无回包的黑洞才应判死。
func TestPingContextDoesNotKillCongestedConnReceivingBytes(t *testing.T) {
	// 先验证真实 SSH 连接通过 activityConn 会在收到字节时更新 rxAt
	d := newFakeSSHD(t, 5)
	realClient, err := Dial(Options{
		Host: "127.0.0.1", Port: d.addr.Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  ssh.FingerprintSHA256(d.key),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer realClient.Close()
	if !realClient.RxWithin(time.Second) {
		t.Fatal("刚完成 SSH 握手的连接应已记录底层入站活跃时间 rxAt")
	}

	release := make(chan struct{})
	defer close(release)
	c := &Client{
		probeSend: func() error {
			<-release
			return nil
		},
	}
	// 模拟慢速上传期间每 15ms 收到一个对端 SFTP ACK 字节更新 rxAt
	stopRx := make(chan struct{})
	go func() {
		tk := time.NewTicker(15 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopRx:
				return
			case <-tk.C:
				c.rxAt.Store(time.Now().UnixNano())
			}
		}
	}()

	err = c.PingContext(context.Background(), 60*time.Millisecond)
	close(stopRx)
	if !errors.Is(err, ErrSlow) {
		t.Fatalf("链路持续收到对端字节时 PingContext 应返回 ErrSlow 而不误杀，实际：%v", err)
	}
	if !c.Alive() {
		t.Fatal("链路拥塞但仍在收包时不应将连接标成 dead")
	}

	// 停止所有入站字节后再次探活：整个探活窗口零回包，应判定为半开黑洞并立即标死
	time.Sleep(25 * time.Millisecond)
	err = c.PingContext(context.Background(), 60*time.Millisecond)
	if err == nil || errors.Is(err, ErrSlow) {
		t.Fatalf("完全无回包的半开黑洞应判死报错，实际：%v", err)
	}
	if c.Alive() {
		t.Fatal("半开黑洞超时后应将连接标成 dead")
	}
}

type stallBlackholeConn struct {
	net.Conn
	blackhole atomic.Bool
	closed    chan struct{}
	once      sync.Once
}

func newStallBlackholeConn(c net.Conn) *stallBlackholeConn {
	return &stallBlackholeConn{Conn: c, closed: make(chan struct{})}
}

func (b *stallBlackholeConn) Read(p []byte) (int, error) {
	for {
		if b.blackhole.Load() {
			<-b.closed
			return 0, io.EOF
		}
		_ = b.Conn.SetReadDeadline(time.Now().Add(15 * time.Millisecond))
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

func (b *stallBlackholeConn) Write(p []byte) (int, error) {
	if b.blackhole.Load() {
		return len(p), nil
	}
	return b.Conn.Write(p)
}

func (b *stallBlackholeConn) Close() error {
	b.once.Do(func() { close(b.closed) })
	return b.Conn.Close()
}

// 命令启动成功后中途进入半开黑洞（s.Start 已返回、正在阻塞读 stdout）：
// RunContext 内置读活跃看门狗应在探活超时后快速唤醒并返回错误，不再无限期挂死。
func TestRunContextMidCommandBlackholeDetected(t *testing.T) {

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	var bcMu sync.Mutex
	var activeBC *stallBlackholeConn
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			bc := newStallBlackholeConn(raw)
			bcMu.Lock()
			activeBC = bc
			bcMu.Unlock()
			t.Cleanup(func() { bc.Close() })
			go func() {
				defer bc.Close()
				sc, chans, reqs, err := ssh.NewServerConn(bc, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go func() {
					for r := range reqs {
						if r.WantReply && !bc.blackhole.Load() {
							_ = r.Reply(true, nil)
						}
					}
				}()
				for nch := range chans {
					ch, creqs, err := nch.Accept()
					if err != nil {
						continue
					}
					go func() {
						for r := range creqs {
							if r.Type == "exec" {
								_ = r.Reply(true, nil)
								_, _ = io.WriteString(ch, "started\n")
								// 命令已输出第一行后网络瞬间变黑洞，永远不再发后续输出或 exit-status
								time.Sleep(20 * time.Millisecond)
								bc.blackhole.Store(true)
								return
							}
							_ = r.Reply(false, nil)
						}
					}()
				}
			}()
		}
	}()

	c, err := Dial(Options{
		runReadProbeAfter: 50 * time.Millisecond, runReadProbeTimeout: 50 * time.Millisecond,
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  ssh.FingerprintSHA256(signer.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var gotFirst atomic.Bool
	t0 := time.Now()
	_, err = c.RunContext(context.Background(), "watch", nil, func(line string) {
		if line == "started" {
			gotFirst.Store(true)
		}
	})
	if err == nil {
		t.Fatal("半开黑洞中断命令执行应返回错误")
	}
	if !gotFirst.Load() {
		t.Fatal("应先收到首行输出后再触发中途黑洞检测")
	}
	if d := time.Since(t0); d > 1500*time.Millisecond {
		t.Fatalf("RunContext 中途半开检测耗时过长：%v", d)
	}
	if c.Alive() {
		t.Fatal("中途半开检测后应将连接标死")
	}
	bcMu.Lock()
	_ = activeBC
	bcMu.Unlock()
}

// 半开连接上直接调用 Client.Close()：应先本地切断 SFTP 桥接管道再关 SSH，毫秒级返回不阻塞等待远端 SSH_MSG_CHANNEL_CLOSE。
func TestClientCloseDoesNotBlockOnHalfOpenSFTP(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	bcCh := make(chan *stallBlackholeConn, 1)
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			return
		}
		bc := newStallBlackholeConn(raw)
		bcCh <- bc
		t.Cleanup(func() { bc.Close() })
		sc, chans, reqs, err := ssh.NewServerConn(bc, cfg)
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
			go func() {
				for r := range creqs {
					if r.Type == "subsystem" && len(r.Payload) >= 4 && string(r.Payload[4:]) == "sftp" {
						_ = r.Reply(true, nil)
						srv, err := sftp.NewServer(ch)
						if err == nil {
							_ = srv.Serve()
						}
						return
					}
					_ = r.Reply(false, nil)
				}
			}()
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
	// 先建立缓存的 SFTP 会话
	if _, err := c.sftpClient(); err != nil {
		t.Fatalf("打开 SFTP 失败：%v", err)
	}
	bc := <-bcCh
	bc.blackhole.Store(true)

	t0 := time.Now()
	_ = c.Close()
	if d := time.Since(t0); d > 500*time.Millisecond {
		t.Fatalf("半开连接上调用 Client.Close() 不应阻塞在 SFTP 关闭，耗时 %v", d)
	}
}

// 握手超时应遵循调用方传入的 Options.Timeout，不再硬编码固定等 30 秒。
func TestHandshakeTimeoutFollowsDialTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { nc.Close() })
		}
	}()
	t0 := time.Now()
	_, err = Dial(Options{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  "SHA256:x",
		Timeout:  150 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("握手超时应该返回错误")
	}
	if d := time.Since(t0); d > 1500*time.Millisecond {
		t.Fatalf("Options.Timeout=150ms 时握手不应等 %v", d)
	}
}
