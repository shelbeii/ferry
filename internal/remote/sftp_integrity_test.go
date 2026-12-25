package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// startHangingSFTPSubsystemServer 启动一个接受 SSH 登录但在收到 sftp 子系统请求后故意挂起不回包的服务端，
// 用于回归 F21：sftpClient() 不得持锁阻塞 Close() / AbortSFTP() / ctx 取消。
func startHangingSFTPSubsystemServer(t *testing.T) (addr *net.TCPAddr, hostKey string, sftpReqSeen <-chan struct{}, release func()) {
	t.Helper()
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

	reqCh := make(chan struct{}, 8)
	unblock := make(chan struct{})
	var (
		once   sync.Once
		connMu sync.Mutex
		conns  []net.Conn
		wg     sync.WaitGroup
	)
	rel := func() {
		once.Do(func() {
			close(unblock)
			_ = ln.Close()
			connMu.Lock()
			list := append([]net.Conn(nil), conns...)
			connMu.Unlock()
			for _, c := range list {
				_ = c.Close()
			}
		})
	}
	t.Cleanup(func() {
		rel()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			connMu.Lock()
			conns = append(conns, nc)
			connMu.Unlock()
			wg.Add(1)
			go func(raw net.Conn) {
				defer wg.Done()
				defer raw.Close()
				sc, chans, reqs, err := ssh.NewServerConn(raw, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						continue
					}
					wg.Add(1)
					go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
						defer wg.Done()
						defer ch.Close()
						for req := range creqs {
							if req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp" {
								select {
								case reqCh <- struct{}{}:
								default:
								}
								// 故意不回复 req.Reply，模拟对端黑洞/死锁
								<-unblock
								return
							}
							_ = req.Reply(false, nil)
						}
					}(ch, chReqs)
				}
			}(nc)
		}
	}()

	return ln.Addr().(*net.TCPAddr), ssh.FingerprintSHA256(signer.PublicKey()), reqCh, rel
}

func TestSFTPClientCloseAndCancelDoNotDeadlockWhenSubsystemHangs(t *testing.T) {
	t.Run("Close unblocks hung sftpClient", func(t *testing.T) {
		addr, fp, reqSeen, release := startHangingSFTPSubsystemServer(t)
		defer release()

		c, err := DialContext(context.Background(), Options{
			Host:     "127.0.0.1",
			Port:     addr.Port,
			User:     "root",
			Auth:     "password",
			Password: func() (string, error) { return "p", nil },
			HostKey:  fp,
			Timeout:  5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		sftpErr := make(chan error, 1)
		go func() {
			_, err := c.sftpClient()
			sftpErr <- err
		}()

		select {
		case <-reqSeen:
		case <-time.After(3 * time.Second):
			t.Fatal("服务端未收到 sftp 子系统请求")
		}

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- c.Close()
		}()

		select {
		case <-closeDone:
		case <-time.After(1 * time.Second):
			t.Fatal("Client.Close() 在 SFTP 子系统挂起时发生死锁")
		}

		select {
		case err := <-sftpErr:
			if err == nil {
				t.Fatal("Close() 后挂起的 sftpClient 应返回错误")
			}
		case <-time.After(1 * time.Second):
			t.Fatal("Client.Close() 后挂起的 sftpClient() 未解除阻塞")
		}
	})

	t.Run("UploadContext cancel unblocks during hung SFTP handshake", func(t *testing.T) {
		addr, fp, reqSeen, release := startHangingSFTPSubsystemServer(t)
		defer release()

		c, err := DialContext(context.Background(), Options{
			Host:     "127.0.0.1",
			Port:     addr.Port,
			User:     "root",
			Auth:     "password",
			Password: func() (string, error) { return "p", nil },
			HostKey:  fp,
			Timeout:  5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		local := filepath.Join(t.TempDir(), "payload.bin")
		if err := os.WriteFile(local, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		upErr := make(chan error, 1)
		go func() {
			upErr <- c.UploadContext(ctx, local, "payload.bin", 0o644, nil)
		}()

		select {
		case <-reqSeen:
		case <-time.After(3 * time.Second):
			t.Fatal("服务端未收到 sftp 子系统请求")
		}

		cancel()
		select {
		case err := <-upErr:
			if !errors.Is(err, ErrCanceled) {
				t.Fatalf("期望返回 ErrCanceled，实际：%v", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("UploadContext 在 SFTP 子系统挂起时取消未立即退出")
		}
	})
}

func assertNoPartFiles(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".part") {
			t.Fatalf("上传中止后不应残留临时分片文件：%s", e.Name())
		}
	}
}

func TestUploadFileRejectsTruncatedOrMutatedSource(t *testing.T) {
	// 使用带限速的服务端，确保大文件读取过程中触发 progress 回调并可确定性制造中途截断/增长
	srv := startTestSFTPServer(t, 5*time.Millisecond, 512<<10)
	c, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	origRemote := []byte("ORIGINAL_REMOTE_CONTENT_MUST_SURVIVE")
	remoteFile := filepath.Join(srv.dir, "target.bin")
	if err := os.WriteFile(remoteFile, origRemote, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("mid-read truncate aborts without overwriting remote", func(t *testing.T) {
		local := filepath.Join(t.TempDir(), "shrink.bin")
		data := bytes.Repeat([]byte("A"), 2<<20)
		if err := os.WriteFile(local, data, 0o644); err != nil {
			t.Fatal(err)
		}

		var once sync.Once
		err := c.Upload(local, "target.bin", 0o644, func(done, _ int64) {
			if done > 0 {
				once.Do(func() {
					_ = os.Truncate(local, 64<<10)
				})
			}
		})
		if err == nil {
			t.Fatal("上传中途截断源文件时应返回错误，不应静默成功")
		}
		got, rerr := os.ReadFile(remoteFile)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if !bytes.Equal(got, origRemote) {
			t.Fatalf("远端原有文件被受损上传覆写：got=%d bytes", len(got))
		}
		assertNoPartFiles(t, srv.dir)
	})

	t.Run("mid-read grow aborts without overwriting remote", func(t *testing.T) {
		local := filepath.Join(t.TempDir(), "grow.bin")
		data := bytes.Repeat([]byte("B"), 2<<20)
		if err := os.WriteFile(local, data, 0o644); err != nil {
			t.Fatal(err)
		}

		var once sync.Once
		err := c.Upload(local, "target.bin", 0o644, func(done, _ int64) {
			if done > 0 {
				once.Do(func() {
					f, oerr := os.OpenFile(local, os.O_WRONLY|os.O_APPEND, 0o644)
					if oerr == nil {
						_, _ = f.Write(bytes.Repeat([]byte("C"), 128<<10))
						_ = f.Close()
					}
				})
			}
		})
		if err == nil {
			t.Fatal("上传中途增长源文件时应返回错误，不应静默成功")
		}
		got, rerr := os.ReadFile(remoteFile)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if !bytes.Equal(got, origRemote) {
			t.Fatalf("远端原有文件被异常增长上传覆写：got=%d bytes", len(got))
		}
		assertNoPartFiles(t, srv.dir)
	})

	t.Run("UploadTree rejects size drift between scan and upload", func(t *testing.T) {
		localDir := t.TempDir()
		local := filepath.Join(localDir, "target.bin")
		if err := os.WriteFile(local, bytes.Repeat([]byte("D"), 512<<10), 0o644); err != nil {
			t.Fatal(err)
		}

		fc := c.Files()
		var truncated bool
		err := fc.UploadTree(context.Background(), []string{local}, ".", true, func(file string, _, _ int64) {
			if strings.HasPrefix(file, "扫描完成") && !truncated {
				truncated = true
				_ = os.Truncate(local, 1024)
			}
		})
		if !truncated {
			t.Fatal("未触发扫描完成回调，未能模拟扫描后截断")
		}
		if err == nil {
			t.Fatal("UploadTree 在扫描后文件截断时应报错而非伪造 100% 覆写远端")
		}
		got, rerr := os.ReadFile(remoteFile)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if !bytes.Equal(got, origRemote) {
			t.Fatalf("UploadTree 截断后远端原文件被覆写：got=%d bytes", len(got))
		}
		assertNoPartFiles(t, srv.dir)
	})
}

// startHangingSFTPInitServer 接受 "sftp" 子系统请求但在收到 SSH_FXP_INIT 后永久不回包，
// 用于回归 openAbortableSFTP 取消时同时切断管道避免 4 协程泄漏。
func startHangingSFTPInitServer(t *testing.T) (addr *net.TCPAddr, hostKey string, initSeen <-chan struct{}, release func()) {
	t.Helper()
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
	seenCh := make(chan struct{}, 8)
	unblock := make(chan struct{})
	var (
		once   sync.Once
		connMu sync.Mutex
		conns  []net.Conn
		wg     sync.WaitGroup
	)
	rel := func() {
		once.Do(func() {
			close(unblock)
			_ = ln.Close()
			connMu.Lock()
			list := append([]net.Conn(nil), conns...)
			connMu.Unlock()
			for _, c := range list {
				_ = c.Close()
			}
		})
	}
	t.Cleanup(func() {
		rel()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			connMu.Lock()
			conns = append(conns, nc)
			connMu.Unlock()
			wg.Add(1)
			go func(raw net.Conn) {
				defer wg.Done()
				defer raw.Close()
				sc, chans, reqs, err := ssh.NewServerConn(raw, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						continue
					}
					wg.Add(1)
					go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
						defer wg.Done()
						defer ch.Close()
						for req := range creqs {
							if req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp" {
								_ = req.Reply(true, nil)
								select {
								case seenCh <- struct{}{}:
								default:
								}
								<-unblock
								return
							}
							_ = req.Reply(false, nil)
						}
					}(ch, chReqs)
				}
			}(nc)
		}
	}()
	return ln.Addr().(*net.TCPAddr), ssh.FingerprintSHA256(signer.PublicKey()), seenCh, rel
}

func TestSFTPClientContextCancelClearsAttemptAndTimesOut(t *testing.T) {
	t.Run("last waiter cancel clears c.sftpOpen instead of poisoning client", func(t *testing.T) {
		addr, fp, initSeen, release := startHangingSFTPInitServer(t)
		defer release()

		c, err := DialContext(context.Background(), Options{
			Host:     "127.0.0.1",
			Port:     addr.Port,
			User:     "root",
			Auth:     "password",
			Password: func() (string, error) { return "p", nil },
			HostKey:  fp,
			Timeout:  5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		ctx1, cancel1 := context.WithCancel(context.Background())
		err1 := make(chan error, 1)
		go func() {
			_, e := c.sftpClientContext(ctx1)
			err1 <- e
		}()

		select {
		case <-initSeen:
		case <-time.After(3 * time.Second):
			t.Fatal("服务端未收到第 1 次 sftp 子系统请求")
		}
		cancel1()
		select {
		case e := <-err1:
			if !errors.Is(e, ErrCanceled) {
				t.Fatalf("第 1 次取消期望 ErrCanceled，实际：%v", e)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("SSH_FXP_INIT 挂起时取消未立即解除阻塞")
		}

		// 若 c.sftpOpen 未清理，第 2 次调用会直接复用旧僵尸 attempt 而不会发起新请求。
		ctx2, cancel2 := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel2()
		err2 := make(chan error, 1)
		go func() {
			_, e := c.sftpClientContext(ctx2)
			err2 <- e
		}()
		select {
		case <-initSeen:
		case <-time.After(1 * time.Second):
			t.Fatal("第 1 次取消后 c.sftpOpen 被残留污染，第 2 次调用未重新发起 SFTP 建连")
		}
		<-err2
	})

	t.Run("bounded handshake timeout returns error without infinite hang", func(t *testing.T) {
		oldTimeout := sftpHandshakeTimeout
		sftpHandshakeTimeout = 200 * time.Millisecond
		defer func() { sftpHandshakeTimeout = oldTimeout }()

		addr, fp, _, release := startHangingSFTPInitServer(t)
		defer release()

		c, err := DialContext(context.Background(), Options{
			Host:     "127.0.0.1",
			Port:     addr.Port,
			User:     "root",
			Auth:     "password",
			Password: func() (string, error) { return "p", nil },
			HostKey:  fp,
			Timeout:  5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		done := make(chan error, 1)
		go func() {
			_, e := c.sftpClient()
			done <- e
		}()
		select {
		case e := <-done:
			if e == nil || !strings.Contains(e.Error(), "超时") {
				t.Fatalf("期望打开 SFTP 超时错误，实际：%v", e)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("sftpClient 未按有界超时退出")
		}
	})
}

func TestUploadParallelLateDialWorkerDoesNotFailCompletedUpload(t *testing.T) {
	srv := startTestSFTPServer(t, 0, 0)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	hangAddr, hangFP, _, releaseHang := startHangingSFTPInitServer(t)
	defer releaseHang()

	local := filepath.Join(t.TempDir(), "fast.bin")
	payload := bytes.Repeat([]byte("Z"), 64<<10)
	if err := os.WriteFile(local, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	err = UploadParallelWithOptions(context.Background(), primary, UploadOptions{
		MaxStreams: 2,
		DialExtra: func(ctx context.Context) (*Client, error) {
			return DialContext(ctx, Options{
				Host:     "127.0.0.1",
				Port:     hangAddr.Port,
				User:     "root",
				Auth:     "password",
				Password: func() (string, error) { return "p", nil },
				HostKey:  hangFP,
				Timeout:  5 * time.Second,
			})
		},
	}, []UploadItem{{
		Local:  local,
		Remote: "fast.bin",
		Mode:   0o644,
		Size:   int64(len(payload)),
	}}, nil, nil)
	if err != nil {
		t.Fatalf("主连接已完成上传时，迟到的额外连接 sftpClientContext 取消不应导致整次上传失败：%v", err)
	}
	got, err := os.ReadFile(filepath.Join(srv.dir, "fast.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("远端文件内容校验失败：err=%v len=%d", err, len(got))
	}
}

func TestUploadParallelRejectsSourceGrowthBeforeRename(t *testing.T) {
	srv := startTestSFTPServer(t, 2*time.Millisecond, 512<<10)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	origRemote := []byte("PARALLEL_REMOTE_ORIGINAL")
	if err := os.WriteFile(filepath.Join(srv.dir, "grown.bin"), origRemote, 0o644); err != nil {
		t.Fatal(err)
	}

	local := filepath.Join(t.TempDir(), "grown.bin")
	payload := bytes.Repeat([]byte("P"), 1<<20)
	if err := os.WriteFile(local, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	var grew sync.Once
	err = UploadParallelWithOptions(context.Background(), primary, UploadOptions{MaxStreams: 1}, []UploadItem{{
		Local:  local,
		Remote: "grown.bin",
		Mode:   0o644,
		Size:   int64(len(payload)),
	}}, nil, func(done int64, _ string) {
		if done > 0 {
			grew.Do(func() {
				f, oerr := os.OpenFile(local, os.O_WRONLY|os.O_APPEND, 0o644)
				if oerr == nil {
					_, _ = f.Write([]byte("EXTRA_BYTES_APPENDED"))
					_ = f.Close()
				}
			})
		}
	})
	if err == nil {
		t.Fatal("并行上传过程中源文件增长时应中止发布而非静默改名覆盖")
	}
	got, rerr := os.ReadFile(filepath.Join(srv.dir, "grown.bin"))
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !bytes.Equal(got, origRemote) {
		t.Fatalf("并行上传检测增长失败后不应覆写远端原文件：got=%d bytes", len(got))
	}
}
