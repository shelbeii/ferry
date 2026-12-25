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

	"golang.org/x/crypto/ssh"
)

func TestRemoveAllContextDoesNotFollowRootSymlink(t *testing.T) {
	srv := startTestSFTPServer(t, 0, 0)
	c, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. 验证实目录递归删除（含深层嵌套子目录与多文件并发删除）
	nested := filepath.Join(srv.dir, "tree", "a", "b")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		if err := os.WriteFile(filepath.Join(nested, "f"+string(rune('a'+i))+".txt"), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Files().RemoveAllContext(context.Background(), "tree"); err != nil {
		t.Fatalf("RemoveAllContext 删除实目录失败：%v", err)
	}
	if _, err := os.Stat(filepath.Join(srv.dir, "tree")); !os.IsNotExist(err) {
		t.Fatalf("tree 应已删除，stat=%v", err)
	}

	// 2. 验证根目录软链绝不跟随误删目标目录内容
	victimDir := filepath.Join(srv.dir, "victim")
	if err := os.MkdirAll(victimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	victimFile := filepath.Join(victimDir, "keep.txt")
	if err := os.WriteFile(victimFile, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(srv.dir, "dirlink")
	if err := os.Symlink(victimDir, linkPath); err != nil {
		t.Skipf("当前环境无法创建符号链接（%v），跳过根软链断言", err)
	}
	if err := c.Files().RemoveAllContext(context.Background(), "dirlink"); err != nil {
		t.Fatalf("RemoveAllContext 删除根软链失败：%v", err)
	}
	if _, err := os.Lstat(linkPath); !os.IsNotExist(err) {
		t.Fatalf("软链本身应已删除，lstat=%v", err)
	}
	data, err := os.ReadFile(victimFile)
	if err != nil || string(data) != "precious" {
		t.Fatalf("根软链指向的目标目录内容绝不能被误删：err=%v data=%q", err, string(data))
	}
}

func TestRunContextCancelUnblocksImmediatelyWithoutHangingWait(t *testing.T) {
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
	defer ln.Close()

	releaseRemote := make(chan struct{})
	defer close(releaseRemote)

	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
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
							if req.Type == "exec" {
								req.Reply(true, nil)
								_, _ = ch.Write([]byte("line-1\n"))
								// 模拟不响应 EOF 的远端进程（例如忽略 SIGHUP 的后台任务）：5 秒后才发 exit-status
								select {
								case <-releaseRemote:
								case <-time.After(5 * time.Second):
								}
								_, _ = ch.Write([]byte("late-line\n"))
								_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
								return
							}
							req.Reply(false, nil)
						}
					}(ch, chReqs)
				}
			}(raw)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	c, err := DialContext(context.Background(), Options{
		Host:     "127.0.0.1",
		Port:     addr.Port,
		User:     "test",
		Auth:     "password",
		Password: func() (string, error) { return "pw", nil },
		HostKey:  ssh.FingerprintSHA256(signer.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx, cancel := context.WithCancel(context.Background())
	var gotFirst atomic.Bool
	var lateLines atomic.Int32
	var cancelAt time.Time
	_, err = c.RunContext(ctx, "slow-cmd", nil, func(line string) {
		if line == "line-1" && gotFirst.CompareAndSwap(false, true) {
			cancelAt = time.Now()
			cancel()
		} else if gotFirst.Load() {
			lateLines.Add(1)
		}
	})
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("取消 RunContext 应返回 ErrCanceled，实际：%v", err)
	}
	if d := time.Since(cancelAt); d > 1200*time.Millisecond {
		t.Fatalf("RunContext 取消后不应死等 s.Wait()（耗时 %v）", d)
	}
	if lateLines.Load() != 0 {
		t.Fatalf("取消后不应继续触发 onLine 回调（收到 %d 条）", lateLines.Load())
	}
	if !c.Alive() {
		t.Fatal("取消单条命令不应误杀健康 SSH 主连接")
	}
}

func TestMeasureSSHLatencyBlackholeAbortsAndWrapsClosed(t *testing.T) {
	oldTimeout := speedRTTProbeTimeout
	speedRTTProbeTimeout = 120 * time.Millisecond
	t.Cleanup(func() { speedRTTProbeTimeout = oldTimeout })

	unblock := make(chan struct{})
	defer close(unblock)
	c := &Client{
		probeSend: func() error {
			<-unblock
			return nil
		},
	}
	_, _, _, _, err := measureSSHLatency(context.Background(), c, 2)
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("黑洞半开探测超时应包装 net.ErrClosed 以触发上层无感重连，实际：%v", err)
	}
	if !c.dead.Load() {
		t.Fatal("黑洞半开探测超时后应标记连接失效（Abort）")
	}
}
