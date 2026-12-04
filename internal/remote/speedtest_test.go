package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// startPerConnThrottledSFTPServer 模拟 VPN 单条 TCP 连接独立限速：每条新连接各自拥有独立的带宽桶。
func startPerConnThrottledSFTPServer(t *testing.T, oneWayDelay time.Duration, perConnBW float64) *testSFTPServer {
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
	t.Cleanup(func() { ln.Close() })

	serveConn := func(raw net.Conn) {
		defer raw.Close()
		var nc net.Conn = raw
		if oneWayDelay > 0 || perConnBW > 0 {
			var tb *tokenBucket
			if perConnBW > 0 {
				tb = newTokenBucket(perConnBW)
			}
			a, b := net.Pipe()
			go relayPipe(b, raw, oneWayDelay, tb)
			go relayPipe(raw, b, oneWayDelay, tb)
			nc = a
			defer a.Close()
		}
		sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
		if err != nil {
			return
		}
		defer sc.Close()
		go ssh.DiscardRequests(reqs)
		for newCh := range chans {
			if newCh.ChannelType() != "session" {
				newCh.Reject(ssh.UnknownChannelType, "")
				continue
			}
			ch, chReqs, err := newCh.Accept()
			if err != nil {
				continue
			}
			go func(ch ssh.Channel, reqs <-chan *ssh.Request) {
				defer ch.Close()
				for req := range reqs {
					if req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp" {
						req.Reply(true, nil)
						srv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(dir))
						if err != nil {
							return
						}
						_ = srv.Serve()
						srv.Close()
						return
					}
					req.Reply(false, nil)
				}
			}(ch, chReqs)
		}
	}

	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go serveConn(nc)
		}
	}()

	return &testSFTPServer{addr: ln.Addr().(*net.TCPAddr), key: signer.PublicKey(), dir: dir}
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
