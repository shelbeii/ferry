package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// startPerConnThrottledSFTPServer 模拟 VPN 单条 TCP 连接独立限速：每条新连接各自拥有独立的带宽桶。
func startPerConnThrottledSFTPServer(t *testing.T, oneWayDelay time.Duration, perConnBW float64) *testSFTPServer {
	t.Helper()
	srv, _, _, _ := startTrackingSFTPServer(t, oneWayDelay, perConnBW)
	return srv
}

func TestRunSpeedTestDetectsPerConnThrottle(t *testing.T) {
	// 每条连接限速 512 KB/s + 10ms 单向延迟（20ms RTT）：4 路并行应显著高于单路
	srv := startPerConnThrottledSFTPServer(t, 10*time.Millisecond, 512<<10)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	// Windows 测试目录下准备可覆写 sink 与随机下载源
	if err := os.WriteFile(filepath.Join(srv.dir, "sink.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	writeRandomFile(t, srv.dir, "src.bin", 64<<10)

	var phases []int
	m, err := RunSpeedTest(context.Background(), primary, SpeedTestOptions{
		Streams:            4,
		PhaseDuration:      500 * time.Millisecond,
		RTTProbes:          4,
		Dial:               srv.dial,
		UploadSinkPath:     "sink.bin",
		DownloadSourcePath: "src.bin",
		OnPhase: func(_ string, step, _ int) {
			phases = append(phases, step)
		},
	})
	if err != nil {
		t.Fatalf("RunSpeedTest 失败：%v", err)
	}
	if m.RTTMin <= 0 || m.RTTAvg < m.RTTMin || m.RTTMax < m.RTTAvg {
		t.Fatalf("RTT 统计异常：min=%v avg=%v max=%v jitter=%v", m.RTTMin, m.RTTAvg, m.RTTMax, m.Jitter)
	}
	if m.UploadSingleBps <= 0 || m.UploadMultiBps <= 0 || m.DownloadBps <= 0 {
		t.Fatalf("吞吐结果不应为 0：single=%d multi=%d down=%d", m.UploadSingleBps, m.UploadMultiBps, m.DownloadBps)
	}
	if m.Streams != 4 {
		t.Fatalf("实际多路连接数应为 4，实际 %d", m.Streams)
	}
	gain := float64(m.UploadMultiBps) / float64(m.UploadSingleBps)
	if gain < 2.0 {
		t.Fatalf("单连接限速下 4 路并行应显著提速（>=2.0x），实际 %.2fx（single=%d B/s, multi=%d B/s）",
			gain, m.UploadSingleBps, m.UploadMultiBps)
	}
	if len(phases) != 5 || phases[0] != 0 || phases[len(phases)-1] != 4 {
		t.Fatalf("阶段回调顺序异常：%v", phases)
	}
	if !primary.Alive() {
		t.Fatal("测速结束后共享主连接应保持存活")
	}
}

func TestRunSpeedTestCancelUnblocksImmediately(t *testing.T) {
	srv := startTestSFTPServer(t, 25*time.Millisecond, 128<<10)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	if err := os.WriteFile(filepath.Join(srv.dir, "sink.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	writeRandomFile(t, srv.dir, "src.bin", 64<<10)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		canceled atomic.Bool
		cancelAt time.Time
	)
	_, err = RunSpeedTest(ctx, primary, SpeedTestOptions{
		Streams:            6,
		PhaseDuration:      4 * time.Second,
		Dial:               srv.dial,
		UploadSinkPath:     "sink.bin",
		DownloadSourcePath: "src.bin",
		OnPhase: func(_ string, step, _ int) {
			if step == 2 && canceled.CompareAndSwap(false, true) {
				go func() {
					time.Sleep(80 * time.Millisecond)
					cancelAt = time.Now()
					cancel()
				}()
			}
		},
	})
	if !canceled.Load() {
		t.Fatalf("未触发中途取消（err=%v）", err)
	}
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("取消测速应返回 ErrCanceled，实际：%v", err)
	}
	if d := time.Since(cancelAt); d > 1500*time.Millisecond {
		t.Fatalf("慢速链路上取消测速耗时过长：%v", d)
	}
	if !primary.Alive() {
		t.Fatal("取消测速不应断开底层共享主连接")
	}
}

type rstCountingConn struct {
	net.Conn
	rsts *atomic.Int32
}

func isTCPResetErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset by peer") || strings.Contains(msg, "forcibly closed by the remote host")
}

func (c *rstCountingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if isTCPResetErr(err) {
		c.rsts.Add(1)
	}
	return n, err
}

func (c *rstCountingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if isTCPResetErr(err) {
		c.rsts.Add(1)
	}
	return n, err
}

// startTrackingSFTPServer 启动可观测服务端连接/SFTP 生命周期与 TCP RST 的回环测试服务。
func startTrackingSFTPServer(t *testing.T, oneWayDelay time.Duration, perConnBW float64) (srv *testSFTPServer, activeConns, activeSFTP, rstCount *atomic.Int32) {
	t.Helper()
	dir := t.TempDir()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var (
		connMu   sync.Mutex
		conns    = map[net.Conn]struct{}{}
		closed   bool
		activeWG sync.WaitGroup
	)
	trackConn := func(c net.Conn) bool {
		connMu.Lock()
		defer connMu.Unlock()
		if closed {
			return false
		}
		conns[c] = struct{}{}
		return true
	}
	untrackConn := func(c net.Conn) {
		connMu.Lock()
		delete(conns, c)
		connMu.Unlock()
	}
	t.Cleanup(func() {
		ln.Close()
		connMu.Lock()
		closed = true
		list := make([]net.Conn, 0, len(conns))
		for c := range conns {
			list = append(list, c)
		}
		connMu.Unlock()
		for _, c := range list {
			_ = c.Close()
		}
		activeWG.Wait()
	})

	activeConns = &atomic.Int32{}
	activeSFTP = &atomic.Int32{}
	rstCount = &atomic.Int32{}

	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			if !trackConn(raw) {
				raw.Close()
				continue
			}
			activeWG.Add(1)
			activeConns.Add(1)
			go func(raw net.Conn) {
				defer activeWG.Done()
				defer activeConns.Add(-1)
				defer untrackConn(raw)
				defer raw.Close()
				var nc net.Conn = &rstCountingConn{Conn: raw, rsts: rstCount}
				if oneWayDelay > 0 || perConnBW > 0 {
					var tb *tokenBucket
					if perConnBW > 0 {
						tb = newTokenBucket(perConnBW)
					}
					a, b := net.Pipe()
					if !trackConn(a) {
						a.Close()
						b.Close()
						return
					}
					defer untrackConn(a)
					go relayPipe(b, nc, oneWayDelay, tb)
					go relayPipe(nc, b, oneWayDelay, tb)
					nc = a
					defer a.Close()
				}
				sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				var chWG sync.WaitGroup
				defer chWG.Wait()
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						newCh.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						continue
					}
					chWG.Add(1)
					go func(ch ssh.Channel, reqs <-chan *ssh.Request) {
						defer chWG.Done()
						defer ch.Close()
						for req := range reqs {
							if req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp" {
								req.Reply(true, nil)
								activeSFTP.Add(1)
								sftpSrv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(dir))
								if err == nil {
									_ = sftpSrv.Serve()
									_ = sftpSrv.Close()
								}
								activeSFTP.Add(-1)
								return
							}
							req.Reply(false, nil)
						}
					}(ch, chReqs)
				}
			}(raw)
		}
	}()

	return &testSFTPServer{addr: ln.Addr().(*net.TCPAddr), key: signer.PublicKey(), dir: dir}, activeConns, activeSFTP, rstCount
}

func waitZeroOrTarget(t *testing.T, label string, counter *atomic.Int32, want int32, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if counter.Load() == want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("等待 %s 降为 %d 超时，当前仍为 %d", label, want, counter.Load())
}

// TestRunSpeedTestGracefulCloseLeavesNoServerSessionsAndNoRST 验证：
// 1) 多批（8 路 = 6+2）上传测速结束后，全部临时连接均经可靠 TCP FIN 关闭（零 RST，不会在 VPN/Linux 残留僵尸 sshd）；
// 2) 完整 RunSpeedTest 正常完成及中途取消后，服务端连接数均回落至仅剩 primary（1 条）且无残留 SFTP 子系统。
func TestRunSpeedTestGracefulCloseLeavesNoServerSessionsAndNoRST(t *testing.T) {
	srv, activeConns, activeSFTP, rstCount := startTrackingSFTPServer(t, 10*time.Millisecond, 512<<10)
	if err := os.WriteFile(filepath.Join(srv.dir, "sink.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	writeRandomFile(t, srv.dir, "src.bin", 64<<10)

	// 1. 直接测 8 路上传测速（跨 2 批：6+2），验证零 SetLinger(0) RST 且服务端连接全部干净退出
	payload := make([]byte, sftpPacketSize)
	_, _ = rand.Read(payload)
	bps, used, err := measureUploadBandwidth(context.Background(), nil, srv.dial, 8, "sink.bin", payload, 350*time.Millisecond)
	if err != nil || used != 8 || bps <= 0 {
		t.Fatalf("8 路上传测速异常：bps=%d used=%d err=%v", bps, used, err)
	}
	waitZeroOrTarget(t, "上传测速临时服务端连接", activeConns, 0, 2*time.Second)
	waitZeroOrTarget(t, "上传测速临时 SFTP 会话", activeSFTP, 0, 2*time.Second)
	if got := rstCount.Load(); got != 0 {
		t.Fatalf("上传测速临时连接应通过可靠 TCP FIN 优雅关闭，不应发送 SetLinger(0) RST（实际检测到 %d 次 RST）", got)
	}

	// 2. 完整 RunSpeedTest 结束后仅剩共享主连接（1 条），无残留临时 SFTP
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	if _, err := RunSpeedTest(context.Background(), primary, SpeedTestOptions{
		Streams:            8,
		PhaseDuration:      250 * time.Millisecond,
		RTTProbes:          2,
		Dial:               srv.dial,
		UploadSinkPath:     "sink.bin",
		DownloadSourcePath: "src.bin",
	}); err != nil {
		t.Fatalf("RunSpeedTest 失败：%v", err)
	}
	waitZeroOrTarget(t, "RunSpeedTest 结束后服务端连接", activeConns, 1, 3*time.Second)
	waitZeroOrTarget(t, "RunSpeedTest 结束后服务端 SFTP", activeSFTP, 0, 3*time.Second)
	if got := rstCount.Load(); got != 0 {
		t.Fatalf("完整 RunSpeedTest（含单路/多路上传与下载）结束后不应发送 TCP RST（实际检测到 %d 次 RST）", got)
	}
	if !primary.Alive() {
		t.Fatal("共享主连接应保持存活")
	}
}
