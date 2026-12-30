package remote

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

type lstatRecorder struct {
	base    sftp.FileLister
	onLstat func(string)
}

func (l lstatRecorder) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	if (r.Method == "Lstat" || r.Method == "Stat") && l.onLstat != nil {
		l.onLstat(r.Filepath)
	}
	return l.base.Filelist(r)
}

func (l lstatRecorder) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	if l.onLstat != nil {
		l.onLstat(r.Filepath)
	}
	if lf, ok := l.base.(sftp.LstatFileLister); ok {
		return lf.Lstat(r)
	}
	return l.base.Filelist(r)
}

func findPythonBin(t *testing.T) string {
	t.Helper()
	for _, cand := range []string{"/usr/bin/python3", "python3", "python"} {
		if p, err := exec.LookPath(cand); err == nil {
			out, err := exec.Command(p, "-c", "import sys; print(sys.version_info[0])").CombinedOutput()
			if err == nil && strings.TrimSpace(string(out)) == "3" {
				return p
			}
		}
	}
	t.Skip("当前环境未安装 python3")
	return ""
}

// B057: RemoveAllContext 必须先拒绝 ".." 路径段并以 path.Clean 剥离尾斜杠后再 Lstat/删除，
// 绝不跟随尾斜杠目录软链误清空目标目录，也不允许软链+.. 绕过根目录防护。
func TestB057RemoveAllContextTrailingSlashSymlinkAndDotDot(t *testing.T) {
	srv := startTestSFTPServer(t, 0, 0)
	c, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fc := c.Files()

	// 1. 含 .. 路径段必须直接拒绝
	keepDir := filepath.Join(srv.dir, "keepdir")
	if err := os.MkdirAll(keepDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keepFile := filepath.Join(keepDir, "important.txt")
	if err := os.WriteFile(keepFile, []byte("stay"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"keepdir/..", "/srv/link/..", "a/../b", "..", "/", "///"} {
		if err := fc.RemoveAllContext(context.Background(), bad); err == nil {
			t.Fatalf("RemoveAllContext(%q) 必须报错拒绝", bad)
		}
	}
	if data, err := os.ReadFile(keepFile); err != nil || string(data) != "stay" {
		t.Fatalf("拒绝非法路径后文件不应受影响：err=%v data=%q", err, string(data))
	}

	// 2. removeAllSFTP 自身入口也防御性拒绝尾斜杠与 ..
	s, err := c.sftpClient()
	if err != nil {
		t.Fatal(err)
	}
	if err := removeAllSFTP(context.Background(), s, "keepdir/"); err == nil {
		t.Fatal("removeAllSFTP 必须直接拒绝尾斜杠路径")
	}
	if err := removeAllSFTP(context.Background(), s, "keepdir/.."); err == nil {
		t.Fatal("removeAllSFTP 必须直接拒绝含 .. 路径")
	}

	// 2.5 验证 RemoveAllContext 发送给 SFTP 层的 Lstat 路径已剥离尾斜杠（跨平台确定性验证）
	t.Run("strips-trailing-slash-before-lstat", func(t *testing.T) {
		handlers := sftp.InMemHandler()
		var seenLstat []string
		var mu sync.Mutex
		baseList := handlers.FileList
		handlers.FileList = lstatRecorder{base: baseList, onLstat: func(p string) {
			mu.Lock()
			seenLstat = append(seenLstat, p)
			mu.Unlock()
		}}
		mc := editMemoryClient(t, handlers)
		if err := mc.sftp.MkdirAll("/srv/real"); err != nil {
			t.Fatal(err)
		}
		writeEditFixture(t, mc, "/srv/real/data.txt", "keep")
		writeEditFixture(t, mc, "/srv/cur", "leaf")
		if err := mc.Files().RemoveAllContext(context.Background(), "/srv/cur///"); err != nil {
			t.Fatalf("RemoveAllContext(\"/srv/cur///\") 失败：%v", err)
		}
		mu.Lock()
		got := append([]string(nil), seenLstat...)
		mu.Unlock()
		if len(got) == 0 {
			t.Fatal("未记录到 SFTP Lstat 调用")
		}
		for _, p := range got {
			if strings.HasSuffix(p, "/") {
				t.Fatalf("发送给 SFTP Lstat 的路径绝不能带尾斜杠：%q (all=%v)", p, got)
			}
		}
		if _, err := mc.sftp.Lstat("/srv/real/data.txt"); err != nil {
			t.Fatalf("无关目录内容应完好无损：%v", err)
		}
	})

	// 3. 带尾斜杠的目录软链绝不跟随删除目标目录内容（独立子测试，避免 Windows 无软链权限跳过前面断言）
	t.Run("trailing-slash-symlink", func(t *testing.T) {
		requireSymlinkSupport(t)
		victimDir := filepath.Join(srv.dir, "victim-b057")
		if err := os.MkdirAll(victimDir, 0o755); err != nil {
			t.Fatal(err)
		}
		victimFile := filepath.Join(victimDir, "prod.db")
		if err := os.WriteFile(victimFile, []byte("precious-prod"), 0o644); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(srv.dir, "current")
		if err := os.Symlink(victimDir, linkPath); err != nil {
			t.Fatal(err)
		}
		if err := fc.RemoveAllContext(context.Background(), "current/"); err != nil {
			t.Fatalf("删除带尾斜杠目录软链失败：%v", err)
		}
		if _, err := os.Lstat(linkPath); !os.IsNotExist(err) {
			t.Fatalf("软链本身应被移除：lstat=%v", err)
		}
		if got, err := os.ReadFile(victimFile); err != nil || string(got) != "precious-prod" {
			t.Fatalf("带尾斜杠目录软链指向的目标目录内容绝不能被删除：err=%v got=%q", err, string(got))
		}
	})
}

// B058: 真实 SSH 通道上远端 sudo/sftp-server 挂死且不回 CHANNEL_CLOSE 时，
// filesOverPipe 必须通过本地 io.Pipe() 桥接实现即时取消/超时/interrupt/关闭，不阻塞在 p.Out.Read 或 p.Wait()。
func TestB058FilesOverPipeRealSSHChannelAbortAndBoundedWait(t *testing.T) {
	oldHandshake := pipeHandshakeTimeout
	oldGrace := runCancelGrace
	pipeHandshakeTimeout = 150 * time.Millisecond
	runCancelGrace = 80 * time.Millisecond
	t.Cleanup(func() {
		pipeHandshakeTimeout = oldHandshake
		runCancelGrace = oldGrace
	})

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
	t.Cleanup(func() { _ = ln.Close() })

	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })
	var mode atomic.Int32 // 0 = 握手永久挂起不回包；1 = 完成 SFTP VERSION 后下个请求永久挂起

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
							if req.Type != "exec" {
								_ = req.Reply(false, nil)
								continue
							}
							_ = req.Reply(true, nil)
							if mode.Load() == 1 {
								// 读取客户端 SSH_FXP_INIT 包并回复 SSH_FXP_VERSION(3)，随后永久挂起且不关闭通道
								var hdr [4]byte
								if _, err := io.ReadFull(ch, hdr[:]); err == nil {
									n := binary.BigEndian.Uint32(hdr[:])
									if n <= 4096 {
										_, _ = io.ReadFull(ch, make([]byte, n))
										// len=5, type=2 (SSH_FXP_VERSION), version=3
										_, _ = ch.Write([]byte{0, 0, 0, 5, 2, 0, 0, 0, 3})
									}
								}
							}
							// 故意不响应客户端发来的 CHANNEL_CLOSE，直至测试结束
							<-unblock
							return
						}
					}(ch, creqs)
				}
			}(nc)
		}
	}()

	c, err := DialContext(context.Background(), Options{
		Host:     "127.0.0.1",
		Port:     ln.Addr().(*net.TCPAddr).Port,
		User:     "root",
		Auth:     "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  ssh.FingerprintSHA256(signer.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. 握手挂起时 openCtx 取消必须立即返回 ErrCanceled，不死等 p.Out.Read / p.Wait()
	mode.Store(0)
	p1, err := c.StartPipeContext(context.Background(), "sudo sftp-server")
	if err != nil {
		t.Fatal(err)
	}
	openCtx, cancelOpen := context.WithCancel(context.Background())
	time.AfterFunc(40*time.Millisecond, cancelOpen)
	t0 := time.Now()
	_, _, err = FilesOverPipePooled(openCtx, p1)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("握手取消期望 ErrCanceled，实际：%v", err)
	}
	if d := time.Since(t0); d > 1500*time.Millisecond {
		t.Fatalf("握手取消耗时过长（疑似阻塞）：%v", d)
	}

	// 2. 握手挂起时超时必须有界返回
	p2, err := c.StartPipeContext(context.Background(), "sudo sftp-server")
	if err != nil {
		t.Fatal(err)
	}
	t0 = time.Now()
	_, _, err = FilesOverPipePooled(context.Background(), p2)
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("握手挂起期望超时错误，实际：%v", err)
	}
	if d := time.Since(t0); d > 1500*time.Millisecond {
		t.Fatalf("握手超时耗时过长：%v", d)
	}

	// 3. 建连成功后远端卡死在业务请求：取消触发 interrupt 与 closeFn() 均必须快速返回
	mode.Store(1)
	p3, err := c.StartPipeContext(context.Background(), "sudo sftp-server")
	if err != nil {
		t.Fatal(err)
	}
	fc, closeFn, err := FilesOverPipePooled(context.Background(), p3)
	if err != nil {
		t.Fatalf("建连期望成功：%v", err)
	}
	reqCtx, cancelReq := context.WithCancel(context.Background())
	time.AfterFunc(40*time.Millisecond, cancelReq)
	t0 = time.Now()
	_, _, err = fc.ListDirContext(reqCtx, ".")
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("远端卡死请求取消期望 ErrCanceled，实际：%v", err)
	}
	if d := time.Since(t0); d > 1500*time.Millisecond {
		t.Fatalf("interrupt 未能及时唤醒真实 SSH 通道阻塞读：%v", d)
	}
	t0 = time.Now()
	closeFn()
	if d := time.Since(t0); d > 1500*time.Millisecond {
		t.Fatalf("closeFn() 在远端不回 CHANNEL_CLOSE 时不应永久阻塞：%v", d)
	}
}

// B059: 经跳板机建连（*ssh.chanConn.SetDeadline 不支持）时，handshakeDeadline 必须通过可暂停定时器兜底生效，
// 既能在目标握手卡死时限时返回超时错误，也能在用户输入密码期间暂停计时。
func TestB059JumpHostHandshakeDeadlineEnforced(t *testing.T) {
	setHandshakeTimeout(t, 180*time.Millisecond)

	jumpCfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	jHost, jPort, jKey := startMockSSH(t, jumpCfg, "jump-ok")
	pw := func() (string, error) { return "p", nil }
	jumpOpt := &Options{
		Host: jHost, Port: jPort, User: "ops", Auth: "password", Password: pw,
		HostKey: ssh.FingerprintSHA256(jKey), JumpLabel: "bastion",
	}

	// 启动接受 TCP 但永不发 SSH banner 的 tarpit 监听
	tarpit, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tarpit.Close() })
	go func() {
		for {
			nc, err := tarpit.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = nc.Close() })
		}
	}()
	tarpitPort := tarpit.Addr().(*net.TCPAddr).Port

	// 1. DialContext 经跳板机连 tarpit（无超时 ctx）：必须在 handshakeTimeout 内返回明确超时错误
	t0 := time.Now()
	_, err = DialContext(context.Background(), Options{
		Host: "127.0.0.1", Port: tarpitPort, User: "ops", Auth: "password", Password: pw,
		HostKey: "SHA256:fake", Jump: jumpOpt,
	})
	if err == nil {
		t.Fatal("跳板机连向无响应目标必须超时失败")
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("跳板机握手超时未生效，耗时 %v：%v", d, err)
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Fatalf("跳板机握手超时错误应给出明确超时提示：%v", err)
	}

	// 2. ScanHostKeyWithOptions 经跳板机连 tarpit：同样必须超时返回
	t0 = time.Now()
	_, err = ScanHostKeyWithOptions(context.Background(), Options{
		Host: "127.0.0.1", Port: tarpitPort, Jump: jumpOpt,
	})
	if err == nil {
		t.Fatal("经跳板机扫描无响应目标公钥必须超时失败")
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("跳板机 ScanHostKeyWithOptions 超时未生效，耗时 %v：%v", d, err)
	}

	// 3. 经跳板机输入密码耗时超过 handshakeTimeout 时，定时器必须暂停而不误杀连接
	targetCfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	tHost, tPort, tKey := startMockSSH(t, targetCfg, "jump-slow-pw-ok")
	cl, err := DialContext(context.Background(), Options{
		Host: tHost, Port: tPort, User: "ops", Auth: "password",
		Password: func() (string, error) {
			time.Sleep(420 * time.Millisecond)
			return "p", nil
		},
		HostKey: ssh.FingerprintSHA256(tKey), Jump: jumpOpt,
	})
	if err != nil {
		t.Fatalf("跳板机密码输入暂停握手超时后应建连成功：%v", err)
	}
	defer cl.Close()
	if out, _, err := cl.Output("id"); err != nil || strings.TrimSpace(out) != "jump-slow-pw-ok" {
		t.Fatalf("经跳板机执行命令异常：out=%q err=%v", out, err)
	}
}

// B064: RunContext 单行输出超过 runLineLimit 且总输出超过 2 MiB SSH 通道接收窗口时，
// 必须先关闭 SSH 会话再限时等待退出，绝不发生双向流控死锁。
func TestB064RunContextOversizedLineNoSSHWindowDeadlock(t *testing.T) {
	oldLimit := runLineLimit
	runLineLimit = 64 << 10
	t.Cleanup(func() { runLineLimit = oldLimit })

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
	t.Cleanup(func() { _ = ln.Close() })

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
							if req.Type != "exec" {
								_ = req.Reply(false, nil)
								continue
							}
							_ = req.Reply(true, nil)
							// 写入 4 MiB 无换行数据，必然打满 2 MiB SSH 通道接收窗口；若客户端不先 Close 就会死锁
							chunk := bytes.Repeat([]byte("A"), 32<<10)
							for range 128 {
								if _, err := ch.Write(chunk); err != nil {
									return
								}
							}
							_, _ = ch.Write([]byte("\n"))
							_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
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

	done := make(chan error, 1)
	go func() {
		_, err := c.Run("huge-single-line", nil, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "没有读完") {
			t.Fatalf("期望单行超限错误，实际：%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunContext 在单行输出超过 2 MiB SSH 窗口时发生死锁")
	}
	if !c.Alive() {
		t.Fatal("单条命令单行超限不应误杀主 SSH 连接")
	}
}

// B065: sftpClientContext 取消/超时边界必须递增 sftpGen 并检查 canceled/timedOut，
// 且 openAbortableSFTP 返回前须等待取消监视协程退出，避免污染 c.sftp 或异步误杀后续健康请求。
func TestB065SFTPClientContextCancelRaceDoesNotPoisonCache(t *testing.T) {
	// 1. openAbortableSFTP：已关闭的 cancelCh 或边界并发取消绝不返回将被后台强杀的会话
	srv := startTestSFTPServer(t, 0, 0)
	c, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	closedCh := make(chan struct{})
	close(closedCh)
	if sc, _, _, err := openAbortableSFTP(c.ssh, closedCh); !errors.Is(err, ErrCanceled) || sc != nil {
		t.Fatalf("已取消 cancelCh 应立即返回 ErrCanceled：sc=%v err=%v", sc, err)
	}

	for range 12 {
		ch := make(chan struct{})
		go func() {
			time.Sleep(time.Millisecond)
			close(ch)
		}()
		sc, dead, abort, err := openAbortableSFTP(c.ssh, ch)
		if err != nil {
			continue
		}
		// 若 openAbortableSFTP 返回了成功，监视协程必已退出且绝不能在后台异步触发 abort()
		time.Sleep(15 * time.Millisecond)
		if dead.Load() {
			t.Fatal("openAbortableSFTP 成功返回的会话被残留取消监视协程异步杀掉")
		}
		if _, gerr := sc.Getwd(); gerr != nil {
			t.Fatalf("openAbortableSFTP 成功返回的会话不可用：%v", gerr)
		}
		abort()
		_ = sc.Close()
	}

	// 2. sftpClientContext：首次尝试在最后等待者取消后迟到完成，不得写入 c.sftp 污染后续健康请求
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
	t.Cleanup(func() { _ = ln.Close() })

	firstSeen := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	var reqCount atomic.Int32
	rootDir := t.TempDir()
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
							if req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp" {
								_ = req.Reply(true, nil)
								if reqCount.Add(1) == 1 {
									select {
									case firstSeen <- struct{}{}:
									default:
									}
									<-releaseFirst
								}
								sftpSrv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(rootDir))
								if err == nil {
									_ = sftpSrv.Serve()
								}
								return
							}
							_ = req.Reply(false, nil)
						}
					}(ch, creqs)
				}
			}(nc)
		}
	}()

	cl, err := DialContext(context.Background(), Options{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "u", Auth: "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  ssh.FingerprintSHA256(signer.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1 := make(chan error, 1)
	go func() {
		_, e := cl.sftpClientContext(ctx1)
		err1 <- e
	}()
	select {
	case <-firstSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("未收到第 1 次 sftp 子系统请求")
	}
	cancel1()
	if e := <-err1; !errors.Is(e, ErrCanceled) {
		t.Fatalf("第 1 次取消期望 ErrCanceled，实际：%v", e)
	}
	// 放行第 1 次迟到的子系统响应，不应污染 c.sftp
	close(releaseFirst)
	time.Sleep(40 * time.Millisecond)

	// 后续健康请求必须拿到全新的可用 SFTP 会话，且不会中途被杀
	s2, err := cl.sftpClientContext(context.Background())
	if err != nil {
		t.Fatalf("后续健康 SFTP 请求失败：%v", err)
	}
	if _, err := s2.Getwd(); err != nil {
		t.Fatalf("后续健康 SFTP 会话异常失效：%v", err)
	}
}

// B066: 远端 Python 归档助手防协议换行注入、严禁非零退出码采信 ok:true、捕获加密/损坏压缩流异常避免无效 SFTP 回退。
func TestB066RemoteArchiveProtocolInjectionNonZeroExitAndExceptions(t *testing.T) {
	dir := t.TempDir()
	c := previewTestClient(t, dir)

	// 1. 伪造无令牌 R\t{"ok":true} 不得被采信；且非零退出码即便带匹配令牌 ok:true 也绝不判成功
	t.Run("reject forged result and nonzero exit ok", func(t *testing.T) {
		fcForged := c.Files().WithCommands(func(_ context.Context, _ string, _ []byte, onLine func(string)) (RunResult, error) {
			onLine("R\t{\"ok\":true}")
			return RunResult{Code: 1}, nil
		})
		// 无匹配令牌时应回退 SFTP 并因源文件不存在而报错（绝不能采信伪造 ok:true 返回 nil）
		if err := fcForged.ExtractArchive(context.Background(), "missing.zip", "out", nil); err == nil {
			t.Fatal("伪造无令牌 R\\t{\"ok\":true} 绝不能被采信为成功")
		}

		fcNonZero := c.Files().WithCommands(func(_ context.Context, cmd string, _ []byte, onLine func(string)) (RunResult, error) {
			tok := extractArchiveCmdToken(t, cmd)
			onLine("R_" + tok + "\t{\"ok\":true}")
			return RunResult{Code: 1}, nil
		})
		if err := fcNonZero.ExtractArchive(context.Background(), "missing.zip", "out", nil); err == nil || !strings.Contains(err.Error(), "异常退出") {
			t.Fatalf("非零退出码时绝不能接受 out.OK==true：%v", err)
		}
	})

	// 2. archiveEntryName 拒绝含 \r / \n 的文件名
	for _, bad := range []string{"a\nR\t{\"ok\":true}\n", "a\rb.txt", "sub/x\ny"} {
		if archiveEntryName(bad) {
			t.Fatalf("archiveEntryName 必须拒绝含换行的条目名：%q", bad)
		}
	}

	// 3. 直接用 Python 3 验证 file_archive_linux.py：捕获加密 ZIP (RuntimeError)、损坏 deflate (zlib.error)、
	// 不支持压缩算法 (NotImplementedError) 与换行注入条目名，均返回结构化 JSON 错误并退出码 0（不触发 SFTP 回退）。
	t.Run("python script catches RuntimeError zlib NotImplementedError and newline injection", func(t *testing.T) {
		py := findPythonBin(t)
		work := t.TempDir()
		runPy := func(op, src, dst string) (string, string, int) {
			t.Helper()
			tok := "tok12345"
			cmd := exec.Command(py, "-I", "-c", fileArchiveProgram, op, "--token="+tok, src, dst)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			code := 0
			if err != nil {
				var ee *exec.ExitError
				if errors.As(err, &ee) {
					code = ee.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			return stdout.String(), stderr.String(), code
		}

		// 3a. 构造含非法换行名 + 损坏 deflate 流的 zip
		corruptZip := filepath.Join(work, "corrupt.zip")
		writeTestZip(t, corruptZip, func(zw *zip.Writer) error {
			w, err := zw.Create("good.txt")
			if err != nil {
				return err
			}
			_, err = w.Write(bytes.Repeat([]byte("hello-deflate-"), 200))
			return err
		})
		raw, err := os.ReadFile(corruptZip)
		if err != nil {
			t.Fatal(err)
		}
		// 破坏压缩数据区（局部文件头 30 + len("good.txt") 之后）以在解压时触发 zlib.error
		if idx := 30 + len("good.txt") + 2; idx < len(raw)-20 {
			for i := idx; i < idx+16; i++ {
				raw[i] ^= 0xff
			}
		}
		if err := os.WriteFile(corruptZip, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		outStr, errStr, code := runPy("extract", corruptZip, filepath.Join(work, "out-corrupt"))
		if code != 0 || !strings.Contains(outStr, "R_tok12345\t") || strings.Contains(outStr, `"ok": true`) {
			t.Fatalf("损坏 deflate 流应被捕获并返回结构化失败：code=%d stdout=%q stderr=%q", code, outStr, errStr)
		}

		// 3b. 构造加密标志位（general purpose bit 0 = 1）的 zip -> Python zipfile 抛 RuntimeError
		encZip := filepath.Join(work, "encrypted.zip")
		writeTestZip(t, encZip, func(zw *zip.Writer) error {
			w, err := zw.Create("secret.txt")
			if err != nil {
				return err
			}
			_, err = w.Write([]byte("cipher"))
			return err
		})
		rawEnc, _ := os.ReadFile(encZip)
		// 同时置位本地文件头（偏移 6）和中央目录头中的加密标志位（bit 0）
		if len(rawEnc) > 8 {
			rawEnc[6] |= 0x01
		}
		if cd := bytes.Index(rawEnc, []byte{0x50, 0x4b, 0x01, 0x02}); cd >= 0 && cd+9 < len(rawEnc) {
			rawEnc[cd+8] |= 0x01
		}
		_ = os.WriteFile(encZip, rawEnc, 0o600)
		outStr, errStr, code = runPy("extract", encZip, filepath.Join(work, "out-enc"))
		if code != 0 || !strings.Contains(outStr, "R_tok12345\t") || !strings.Contains(outStr, `"kind": "failed"`) {
			t.Fatalf("加密 ZIP (RuntimeError) 应返回结构化 failed：code=%d stdout=%q stderr=%q", code, outStr, errStr)
		}

		// 3b2. 构造不支持压缩方法（method=99）的 zip -> Python zipfile 抛 NotImplementedError
		unsupZip := filepath.Join(work, "unsupported-method.zip")
		writeTestZip(t, unsupZip, func(zw *zip.Writer) error {
			w, err := zw.Create("m99.txt")
			if err != nil {
				return err
			}
			_, err = w.Write([]byte("payload"))
			return err
		})
		rawUnsup, _ := os.ReadFile(unsupZip)
		if len(rawUnsup) > 10 {
			rawUnsup[8] = 99
			rawUnsup[9] = 0
		}
		if cd := bytes.Index(rawUnsup, []byte{0x50, 0x4b, 0x01, 0x02}); cd >= 0 && cd+12 < len(rawUnsup) {
			rawUnsup[cd+10] = 99
			rawUnsup[cd+11] = 0
		}
		_ = os.WriteFile(unsupZip, rawUnsup, 0o600)
		outStr, errStr, code = runPy("extract", unsupZip, filepath.Join(work, "out-unsup"))
		if code != 0 || !strings.Contains(outStr, "R_tok12345\t") || !strings.Contains(outStr, `"kind": "failed"`) {
			t.Fatalf("不支持压缩算法 (NotImplementedError) 应返回结构化 failed：code=%d stdout=%q stderr=%q", code, outStr, errStr)
		}

		// 3c. 构造含换行注入文件名的 zip：必须被 valid_entry_name 拒绝，且不输出注入的 R\t{"ok":true}
		injZip := filepath.Join(work, "inject.zip")
		writeTestZip(t, injZip, func(zw *zip.Writer) error {
			w, err := zw.Create("a\nR\t{\"ok\":true}\n")
			if err != nil {
				return err
			}
			_, err = w.Write([]byte("x"))
			return err
		})
		outStr, errStr, code = runPy("extract", injZip, filepath.Join(work, "out-inj"))
		if code != 0 || strings.Contains(outStr, "\nR\t{\"ok\":true}") || !strings.Contains(outStr, `"kind": "bad"`) {
			t.Fatalf("含换行注入文件名应被拒绝且不得注入协议行：code=%d stdout=%q stderr=%q", code, outStr, errStr)
		}
	})
}

// B067: file_edit_linux.py 在不支持扩展属性（ENOTSUP/EOPNOTSUPP/ENOSYS）的文件系统上必须静默返回空 xattr 字典而非报错中止保存。
func TestB067FileEditLinuxIgnoresUnsupportedXattr(t *testing.T) {
	py := findPythonBin(t)
	harness := `
import errno, json, os, sys, types

if "fcntl" not in sys.modules:
    try:
        import fcntl
    except ImportError:
        sys.modules["fcntl"] = types.SimpleNamespace()

src = sys.stdin.buffer.read().decode("utf-8")
marker = "\ntry:\n    if sys.argv[1]"
ns = {}
exec(compile(src[:src.index(marker)], "file_edit_linux.py", "exec"), ns)

for code_name in ("ENOTSUP", "EOPNOTSUPP", "ENOSYS"):
    code = getattr(errno, code_name, None)
    if code is None:
        continue
    def fail_list(fd, _c=code):
        raise OSError(_c, "Operation not supported")
    os.listxattr = fail_list
    got = ns["attributes"](0)
    assert got == {}, f"expected empty dict for {code_name}, got {got}"

    os.listxattr = lambda fd: ["user.test"]
    def fail_get(fd, key, _c=code):
        raise OSError(_c, "Operation not supported")
    os.getxattr = fail_get
    got = ns["attributes"](0)
    assert got == {}, f"expected empty dict on getxattr {code_name}, got {got}"

def fail_perm(fd):
    raise OSError(errno.EACCES, "Permission denied")
os.listxattr = fail_perm
raised = False
try:
    ns["attributes"](0)
except OSError as exc:
    raised = (exc.errno == errno.EACCES)
assert raised, "EACCES must not be swallowed"
print("OK")
`
	cmd := exec.Command(py, "-I", "-c", harness)
	cmd.Stdin = strings.NewReader(fileEditProgram)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("file_edit_linux.py xattr 兼容性测试失败：err=%v out=%q", err, string(out))
	}

	// Linux 环境下再做一次完整 replace() 端到端验证（monkeypatch os.listxattr 抛 EOPNOTSUPP）
	if runtime.GOOS == "linux" {
		dir := t.TempDir()
		filePath := filepath.Join(dir, "app.conf")
		if err := os.WriteFile(filePath, []byte("old=1\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		realPath, err := filepath.EvalSymlinks(filePath)
		if err != nil {
			t.Fatal(err)
		}
		e2e := `
import errno, io, json, os, sys

src = sys.argv[1]
target = sys.argv[2]
marker = "\ntry:\n    if sys.argv[1]"
ns = {}
exec(compile(src[:src.index(marker)], "file_edit_linux.py", "exec"), ns)
def no_xattr(fd):
    raise OSError(errno.EOPNOTSUPP, "Operation not supported")
os.listxattr = no_xattr
st = os.stat(target, follow_symlinks=False)
expected = ns["stamp"](st)
sys.stdin = io.TextIOWrapper(io.BytesIO(b"new=2\n"))
res = ns["replace"](target, target, expected)
print(json.dumps(res))
`
		cmd := exec.Command(py, "-I", "-c", e2e, fileEditProgram, realPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Linux 端到端无 xattr 保存失败：%v out=%q", err, string(out))
		}
		var res map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil || res["stamp"] == nil {
			t.Fatalf("期望返回 stamp 成功结果，实际：%q (%v)", string(out), err)
		}
		got, err := os.ReadFile(filePath)
		if err != nil || string(got) != "new=2\n" {
			t.Fatalf("保存后内容不符：%q (%v)", string(got), err)
		}
	}
}

type rootOwnedFileInfo struct {
	os.FileInfo
	uid uint32
}

func (r rootOwnedFileInfo) Mode() os.FileMode {
	if r.FileInfo.IsDir() {
		return os.ModeDir | 0o755
	}
	return r.FileInfo.Mode()
}

func (r rootOwnedFileInfo) Sys() any {
	return &sftp.FileStat{UID: r.uid, GID: 0}
}

type rootOwnedListHandler struct {
	base sftp.FileLister
}

func (h rootOwnedListHandler) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	l, err := h.base.Filelist(r)
	if err != nil {
		return nil, err
	}
	return rootOwnedListerAt{l}, nil
}

type rootOwnedListerAt struct{ sftp.ListerAt }

func (l rootOwnedListerAt) ListAt(dst []os.FileInfo, off int64) (int, error) {
	n, err := l.ListerAt.ListAt(dst, off)
	for i := range n {
		dst[i] = rootOwnedFileInfo{FileInfo: dst[i], uid: 0}
	}
	return n, err
}

type allowSetstatCmdHandler struct {
	sftp.FileCmder
}

func (h allowSetstatCmdHandler) Filecmd(r *sftp.Request) error {
	if r.Method == "Setstat" {
		return nil
	}
	return h.FileCmder.Filecmd(r)
}

// B068: MkdirOwned 必须先拒绝 ".." 路径段并将 path.Clean 结果回写到 p，
// 避免 "/srv/app/" 在 /srv/app 已存在时静默创建并 chown 子目录 /srv/app/app。
func TestB068MkdirOwnedCleansTrailingSlashAndRejectsDotDot(t *testing.T) {
	handlers := sftp.InMemHandler()
	handlers.FileList = rootOwnedListHandler{base: handlers.FileList}
	handlers.FileCmd = allowSetstatCmdHandler{FileCmder: handlers.FileCmd}
	c := editMemoryClient(t, handlers)
	if err := c.sftp.MkdirAll("/srv"); err != nil {
		t.Fatal(err)
	}

	// 1. 含 .. 或根目录必须拒绝
	for _, bad := range []string{"/", "///", "/srv/foo/../bar", "relative/dir"} {
		if err := c.Files().MkdirOwned(bad, 1000, 1000); err == nil {
			t.Fatalf("MkdirOwned(%q) 必须报错拒绝", bad)
		}
	}

	// 2. 带尾斜杠路径 "/srv/app/" 应创建 "/srv/app"（而非报上级目录不存在）
	if err := c.Files().MkdirOwned("/srv/app/", 1000, 1000); err != nil {
		t.Fatalf("MkdirOwned(\"/srv/app/\") 应成功创建 /srv/app：%v", err)
	}
	if st, err := c.sftp.Lstat("/srv/app"); err != nil || !st.IsDir() {
		t.Fatalf("/srv/app 应已创建：st=%v err=%v", st, err)
	}
	if _, err := c.sftp.Lstat("/srv/app/app"); err == nil {
		t.Fatal("不应创建错误的子目录 /srv/app/app")
	}

	// 3. 当 /srv/app 已存在时，再次调用 MkdirOwned("/srv/app/") 必须失败，绝不能静默创建 /srv/app/app
	if err := c.Files().MkdirOwned("/srv/app/", 1000, 1000); err == nil {
		t.Fatal("已存在的 /srv/app 再次 MkdirOwned(\"/srv/app/\") 必须失败")
	}
	if _, err := c.sftp.Lstat("/srv/app/app"); err == nil {
		t.Fatal("绝不能在已存在目录下静默创建并授权 /srv/app/app")
	}
}

type failingFilePut struct {
	base       sftp.FileWriter
	slowDelay  time.Duration
	failTarget string
}

func (p failingFilePut) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	w, err := p.base.Filewrite(r)
	if err != nil {
		return nil, err
	}
	return funcWriterAt(func(b []byte, off int64) (int, error) {
		if p.slowDelay > 0 {
			time.Sleep(p.slowDelay)
		}
		return w.WriteAt(b, off)
	}), nil
}

type rejectSpecificRename struct {
	sftp.FileCmder
	rejectPath string
}

func (r rejectSpecificRename) Filecmd(req *sftp.Request) error {
	if (req.Method == "Rename" || req.Method == "PosixRename") && req.Target == r.rejectPath {
		return os.ErrPermission
	}
	return r.FileCmder.Filecmd(req)
}

// B069: UploadTree 中单个文件遇到常规业务错误（如目标无权限/已存在）时，
// 不得触发 800ms 强拆误杀健康共享 SFTP 会话，并应让兄弟上传协程正常清理远端 .part 文件。
func TestB069UploadTreeBusinessErrorDoesNotKillSFTPAndCleansPartFiles(t *testing.T) {
	oldGrace := transferCancelGrace
	transferCancelGrace = 60 * time.Millisecond
	t.Cleanup(func() { transferCancelGrace = oldGrace })

	handlers := sftp.InMemHandler()
	handlers.FilePut = failingFilePut{base: handlers.FilePut, slowDelay: 120 * time.Millisecond}
	handlers.FileCmd = rejectSpecificRename{FileCmder: handlers.FileCmd, rejectPath: "/dest/bad.txt"}
	c := editMemoryClient(t, handlers)
	if err := c.sftp.MkdirAll("/dest"); err != nil {
		t.Fatal(err)
	}
	writeEditFixture(t, c, "/keep.txt", "alive")

	fc := c.Files()
	var interrupts atomic.Int32
	origInterrupt := fc.interrupt
	fc.interrupt = func(s *sftp.Client) {
		interrupts.Add(1)
		origInterrupt(s)
	}

	srcDir := t.TempDir()
	// 1 个业务失败小文件 + 3 个慢速大文件（写入耗时 > transferCancelGrace=60ms）
	if err := os.WriteFile(filepath.Join(srcDir, "bad.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var locals []string
	locals = append(locals, filepath.Join(srcDir, "bad.txt"))
	for i := 1; i <= 3; i++ {
		p := filepath.Join(srcDir, fmt.Sprintf("slow%d.bin", i))
		if err := os.WriteFile(p, bytes.Repeat([]byte("S"), 128<<10), 0o600); err != nil {
			t.Fatal(err)
		}
		locals = append(locals, p)
	}

	err := fc.UploadTree(context.Background(), locals, "/dest", false, nil)
	if err == nil {
		t.Fatal("UploadTree 遇到 bad.txt 无权限错误应返回非 nil 错误")
	}
	if n := interrupts.Load(); n != 0 {
		t.Fatalf("单文件业务错误不应强拆健康共享 SFTP 会话（被中断 %d 次）", n)
	}
	if _, serr := c.sftp.Stat("/keep.txt"); serr != nil {
		t.Fatalf("共享 SFTP 会话应保持完全健康：%v", serr)
	}
	entries, err := c.sftp.ReadDir("/dest")
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasSuffix(ent.Name(), ".part") {
			t.Fatalf("UploadTree 失败后不应残留远端临时文件：%s", ent.Name())
		}
	}
}

type modeFileInfo struct {
	name string
	mode fs.FileMode
}

func (m modeFileInfo) Name() string       { return m.name }
func (m modeFileInfo) Size() int64        { return 0 }
func (m modeFileInfo) Mode() fs.FileMode  { return m.mode }
func (m modeFileInfo) ModTime() time.Time { return time.Time{} }
func (m modeFileInfo) IsDir() bool        { return m.mode.IsDir() }
func (m modeFileInfo) Sys() any           { return nil }

// B070: downloadCheckedFile 与 downloadTree 必须保留远端受限文件/目录权限（0600/0700），
// 避免敏感文件与 /tmp SQLite 快照在多用户系统中落盘为 0644 全局可读。
func TestB070DownloadPreservesRestrictiveMode(t *testing.T) {
	// 1. 权限判定单元测试（全平台）
	for _, m := range []fs.FileMode{0o600, 0o400, 0o640, 0o700, 0o750, 0o000} {
		if !isRestrictiveRemoteMode(modeFileInfo{mode: m}) {
			t.Fatalf("权限 %04o 应判定为受限权限", m)
		}
	}
	for _, m := range []fs.FileMode{0o644, 0o755, 0o664, 0o666} {
		if isRestrictiveRemoteMode(modeFileInfo{mode: m}) {
			t.Fatalf("权限 %04o 不应判定为受限权限", m)
		}
	}

	// 2. 端到端 DownloadTree 权限验证
	remoteDir := t.TempDir()
	privDir := filepath.Join(remoteDir, "private")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privDir, "secret.env"), []byte("TOKEN=abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteDir, "snapshot.db"), []byte("sqlite-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteDir, "public.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(privDir, 0o700)
		_ = os.Chmod(filepath.Join(privDir, "secret.env"), 0o600)
		_ = os.Chmod(filepath.Join(remoteDir, "snapshot.db"), 0o600)
		_ = os.Chmod(filepath.Join(remoteDir, "public.txt"), 0o644)
	}

	p, _ := testPipeSFTP(t, remoteDir)
	fc, closeFn, err := FilesOverPipePooled(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	outDir := t.TempDir()
	if err := fc.DownloadTree(context.Background(), []string{"private", "snapshot.db", "public.txt"}, outDir, nil); err != nil {
		t.Fatalf("DownloadTree 失败：%v", err)
	}
	if b, err := os.ReadFile(filepath.Join(outDir, "snapshot.db")); err != nil || string(b) != "sqlite-bytes" {
		t.Fatalf("下载内容不符：%q %v", string(b), err)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(filepath.Join(outDir, "snapshot.db")); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("0600 远端文件下载后必须保持 0600，实际：%04o err=%v", st.Mode().Perm(), err)
		}
		if st, err := os.Stat(filepath.Join(outDir, "private")); err != nil || st.Mode().Perm() != 0o700 {
			t.Fatalf("0700 远端目录下载后必须保持 0700，实际：%04o err=%v", st.Mode().Perm(), err)
		}
		if st, err := os.Stat(filepath.Join(outDir, "private", "secret.env")); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("受限目录内 0600 文件下载后必须保持 0600，实际：%04o err=%v", st.Mode().Perm(), err)
		}
	}
}

// B071: proxy.go URL 解析报错必须脱敏密码，HTTP CONNECT 必须校验 targetAddr 阻止请求头注入，
// 且 ctx 取消边界绝不返回已被并发关闭的连接。
func TestB071ProxyParseErrorRedactionHTTPConnectValidationAndCancelRace(t *testing.T) {
	// 1. URL 解析错误绝不能回显明文密码或密码片段
	badURLs := []struct {
		raw     string
		secrets []string
	}{
		{"http://ops:Sup3r%Secret@proxy.corp:8080", []string{"Sup3r", "%Se", "Secret", "ops:"}},
		{"http://ops:TopSecretPwd\x7f@proxy.corp:8080", []string{"TopSecretPwd", "ops:"}},
		{"http://ops:MySecret:8080", []string{"MySecret", "ops:"}},
	}
	for _, tc := range badURLs {
		_, err := DialViaProxy(context.Background(), tc.raw, "127.0.0.1:22", time.Second)
		if err == nil {
			t.Fatalf("非法代理 URL %q 必须报错", tc.raw)
		}
		for _, sec := range tc.secrets {
			if strings.Contains(err.Error(), sec) {
				t.Fatalf("代理 URL 解析错误泄露敏感片段 %q：%v", sec, err)
			}
		}
	}

	// 2. HTTP CONNECT targetAddr 注入拦截
	var received atomic.Int32
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxyLn.Close() })
	go func() {
		for {
			nc, err := proxyLn.Accept()
			if err != nil {
				return
			}
			received.Add(1)
			_ = nc.Close()
		}
	}()
	badTargets := []string{
		"target:22 HTTP/1.1\r\nX-Injected: evil\r\n\r\n",
		"target:22\nHost: evil",
		"target :22",
		"target:0",
		"target:65536",
		":22",
		"target:+22",
	}
	for _, bad := range badTargets {
		if _, err := DialViaProxy(context.Background(), "http://"+proxyLn.Addr().String(), bad, time.Second); err == nil {
			t.Fatalf("DialViaProxy 必须拒绝恶意 targetAddr %q", bad)
		}
		c1, c2 := net.Pipe()
		if _, err := handshakeHTTPConnect(c1, nil, bad); err == nil {
			t.Fatalf("handshakeHTTPConnect 必须拒绝恶意 targetAddr %q", bad)
		}
		_ = c1.Close()
		_ = c2.Close()
	}
	if received.Load() != 0 {
		t.Fatalf("非法 targetAddr 应在拨号代理前即被拦截，实际发起了 %d 次代理连接", received.Load())
	}
	if h, p, err := validateProxyTargetAddr("[::1]:22"); err != nil || h != "::1" || p != 22 {
		t.Fatalf("合法 IPv6 目标应通过校验：h=%q p=%d err=%v", h, p, err)
	}

	// 3. 取消边界竞态：若 DialViaProxy 返回 err == nil，返回的连接绝不能已被并发取消关闭
	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = httpLn.Close() })
	go func() {
		for {
			nc, err := httpLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				if _, err := http.ReadRequest(br); err != nil {
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				_, _ = io.WriteString(conn, "OK")
			}(nc)
		}
	}()
	for range 20 {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(time.Millisecond)
			cancel()
		}()
		conn, err := DialViaProxy(ctx, "http://"+httpLn.Addr().String(), "127.0.0.1:22", 2*time.Second)
		cancel()
		if err != nil {
			continue
		}
		var buf [2]byte
		if _, rerr := io.ReadFull(conn, buf[:]); rerr != nil || string(buf[:]) != "OK" {
			_ = conn.Close()
			t.Fatalf("DialViaProxy 返回 nil 错误但连接已被取消竞态关闭：%q %v", string(buf[:]), rerr)
		}
		_ = conn.Close()
	}
}

// B072: ListDirOrdered 在多软链目录（>=6）走批量 find 路径时必须保留 LinkTarget 并标记循环断链（'L'），
// 回退 SFTP Stat 路径也要将 ELOOP / SSH_FX_FAILURE 标记为 BrokenLink。
func TestB072ListDirOrderedBatchPreservesLinkTargetAndCircularBroken(t *testing.T) {
	// 1. 验证 isBrokenSymlinkStatErr 判定
	if !isBrokenSymlinkStatErr(fs.ErrNotExist) {
		t.Fatal("ErrNotExist 应判为断链")
	}
	if !isBrokenSymlinkStatErr(errors.New("too many levels of symbolic links")) {
		t.Fatal("ELOOP 文案应判为断链")
	}
	if !isBrokenSymlinkStatErr(&sftp.StatusError{Code: uint32(sftp.ErrSSHFxFailure)}) {
		t.Fatal("SSH_FX_FAILURE 应判为断链")
	}
	if isBrokenSymlinkStatErr(fs.ErrPermission) {
		t.Fatal("权限不足不应误判为断链")
	}

	// 2. 验证 linkTargetsContext 填充 LinkTarget、标记循环软链 'L'，并对缺少目标的条目退回 rest
	out := []FileEntry{
		{Name: "l1", Link: true},
		{Name: "l2", Link: true},
		{Name: "loop", Link: true},
		{Name: "partial", Link: true},
		{Name: "missing", Link: true},
		{Name: "tab\tname", Link: true},
	}
	fc := &FileClient{run: func(_ context.Context, cmd string, _ []byte, onLine func(string)) (RunResult, error) {
		if !strings.Contains(cmd, "find -L ") || !strings.Contains(cmd, "find -H ") {
			t.Fatalf("命令应同时包含 find -L 与 find -H：%s", cmd)
		}
		for _, line := range []string{
			"d\t4096\tl1",
			"f\t128\tl2",
			"L\t4\tloop",
			"f\t10\tpartial",
			"f\t55\ttab\tname",
			"T\tl1\x00/etc/nginx/sites-available/a",
			"T\tl2\x00../real.conf",
			"T\tloop\x00loop",
			"T\ttab\tname\x00../tab\ttarget",
		} {
			onLine(line)
		}
		return RunResult{Code: 1}, nil
	}}
	rest := fc.linkTargetsContext(context.Background(), "/etc/nginx/sites-enabled", out, []int{0, 1, 2, 3, 4, 5})
	if out[0].LinkTarget != "/etc/nginx/sites-available/a" || !out[0].Dir || out[0].BrokenLink {
		t.Fatalf("l1 解析错误：%+v", out[0])
	}
	if out[1].LinkTarget != "../real.conf" || out[1].Dir || out[1].Size != 128 {
		t.Fatalf("l2 解析错误：%+v", out[1])
	}
	if out[2].LinkTarget != "loop" || !out[2].BrokenLink {
		t.Fatalf("循环软链必须标 BrokenLink=true 且保留 LinkTarget：%+v", out[2])
	}
	if out[5].LinkTarget != "../tab\ttarget" || out[5].Size != 55 {
		t.Fatalf("含制表符软链解析错误：%+v", out[5])
	}
	// partial 缺 T\t，missing 全部缺失，二者都应进入 rest 由 SFTP ReadLink/Stat 补全
	if len(rest) != 2 || rest[0] != 3 || rest[1] != 4 {
		t.Fatalf("缺少 stat 或 target 的条目应退回 rest：[3 4]，实际：%v", rest)
	}

	// 3. Linux 环境直接运行真实 GNU find 验证 linkTargetsCommand 端到端解析
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("find"); err == nil {
			dir := t.TempDir()
			realDir := filepath.Join(dir, "realdir")
			if err := os.Mkdir(realDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "real.txt"), []byte("abcdef"), 0o644); err != nil {
				t.Fatal(err)
			}
			_ = os.Symlink(realDir, filepath.Join(dir, "sym-dir"))
			_ = os.Symlink("real.txt", filepath.Join(dir, "sym-file"))
			_ = os.Symlink("does-not-exist", filepath.Join(dir, "sym-broken"))
			_ = os.Symlink("sym-loop2", filepath.Join(dir, "sym-loop1"))
			_ = os.Symlink("sym-loop1", filepath.Join(dir, "sym-loop2"))
			_ = os.Symlink("real.txt", filepath.Join(dir, "sym\ttab"))

			rawOut, _ := exec.Command("/bin/sh", "-c", linkTargetsCommand(dir)).Output()
			var lines []string
			sc := bufio.NewScanner(bytes.NewReader(rawOut))
			for sc.Scan() {
				lines = append(lines, sc.Text())
			}
			got := parseLinkTargets(lines)
			if v := got["sym-dir"]; !v.hasStat || !v.hasTarget || !v.dir || v.target != realDir || v.broken {
				t.Fatalf("真实 GNU find 解析 sym-dir 失败：%+v (lines=%q)", v, lines)
			}
			if v := got["sym-file"]; !v.hasStat || !v.hasTarget || v.dir || v.size != 6 || v.target != "real.txt" || v.broken {
				t.Fatalf("真实 GNU find 解析 sym-file 失败：%+v", v)
			}
			if v := got["sym-broken"]; !v.hasStat || !v.hasTarget || !v.broken || v.target != "does-not-exist" {
				t.Fatalf("真实 GNU find 解析 sym-broken 失败：%+v", v)
			}
			if v := got["sym-loop1"]; !v.hasStat || !v.hasTarget || !v.broken || v.target != "sym-loop2" {
				t.Fatalf("真实 GNU find 解析循环软链 sym-loop1 失败：%+v", v)
			}
			if v := got["sym\ttab"]; !v.hasStat || !v.hasTarget || v.target != "real.txt" {
				t.Fatalf("真实 GNU find 解析含制表符软链失败：%+v", v)
			}
		}
	}
}

// B073: sshconfig.go 对齐 OpenSSH 语义（顶层全局指令、Match 内跳过 Include、Host 内 Include 继承父条件、ProxyCommand none）。
func TestB073ParseSSHConfigOpenSSHSemantics(t *testing.T) {
	dir := t.TempDir()
	// Match 块内被包含的文件：不得泄漏
	if err := os.WriteFile(filepath.Join(dir, "match_only.conf"), []byte(`
User leaked_match_user
Host leaked-host
  HostName 10.99.99.99
`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Host prod-* 内被包含的文件：无头指令与 Host * 仅对 prod-* 生效，非 prod-* 具体 Host 不导入
	if err := os.WriteFile(filepath.Join(dir, "prod_common.conf"), []byte(`
User prodops
Port 2222

Host *
  IdentityFile ~/.ssh/prod_id

Host prod-api dev-filtered
  HostName %n.internal
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config")
	if err := os.WriteFile(cfgPath, []byte(`
# 文件顶部首个 Host 之前的全局默认指令（等效 Host *，但排在最前）
IdentityFile ~/.ssh/global_first

Host bastion
  HostName 203.0.113.10
  User bastionops
  ProxyCommand none

Match host *.corp
  Include match_only.conf
  User matchuser

Host prod-*
  Include prod_common.conf

Host prod-web
  HostName 10.0.1.10

Host dev-box
  HostName 10.0.2.10

Host *
  User fallbackuser
  Port 2200
  ProxyCommand ssh -W %h:%p bastion
`), 0o600); err != nil {
		t.Fatal(err)
	}

	hosts, err := ParseSSHConfig(cfgPath)
	if err != nil {
		t.Fatalf("ParseSSHConfig 失败：%v", err)
	}
	byAlias := map[string]SSHConfigHost{}
	for _, h := range hosts {
		byAlias[h.Alias] = h
	}
	if _, leaked := byAlias["leaked-host"]; leaked {
		t.Fatalf("Match 块内的 Include 不得导入主机：%v", hosts)
	}
	if _, leaked := byAlias["dev-filtered"]; leaked {
		t.Fatalf("Host prod-* 内 Include 的非匹配别名 dev-filtered 不得导入：%v", hosts)
	}
	// 1. bastion: ProxyCommand none 先匹配生效，不被文末 Host * ProxyCommand 覆盖；顶层全局 IdentityFile 生效
	if b, ok := byAlias["bastion"]; !ok || b.IgnoredProxyCommand || b.User != "bastionops" || b.IdentityFile != "~/.ssh/global_first" {
		t.Fatalf("bastion 不符合 OpenSSH 语义：ok=%v %+v", ok, b)
	}
	// 2. prod-web & prod-api: 继承 Host prod-* 内 Include 的无头指令 User=prodops, Port=2222，且被文末 Host * 标 IgnoredProxyCommand
	if pw, ok := byAlias["prod-web"]; !ok || pw.User != "prodops" || pw.Port != 2222 || !pw.IgnoredProxyCommand || pw.IdentityFile != "~/.ssh/global_first" {
		t.Fatalf("prod-web 不符合语义：ok=%v %+v", ok, pw)
	}
	if pa, ok := byAlias["prod-api"]; !ok || pa.HostName != "prod-api.internal" || pa.User != "prodops" || pa.Port != 2222 {
		t.Fatalf("prod-api 不符合语义：ok=%v %+v", ok, pa)
	}
	// 3. dev-box: 不应受 prod_common.conf 的无头指令或 Host * 影响，应落到文末 Host *（User=fallbackuser, Port=2200）
	if db, ok := byAlias["dev-box"]; !ok || db.User != "fallbackuser" || db.Port != 2200 || !db.IgnoredProxyCommand {
		t.Fatalf("dev-box 不应受 prod-* Include 污染：ok=%v %+v", ok, db)
	}
}

// B074: overflow.go onSessionConn 并发触及 maxExtra 时先纳管再 open，复用刚入池的新连接且不丢弃已开会话；
// sftpClientContext 无论 err 是否为 nil，未入缓存的 s/abort 均立即清理。
func TestB074OverflowConcurrentMaxExtraReusesAndAbortsDiscardedSFTP(t *testing.T) {
	d := newFakeSSHD(t, 2)
	c := d.dial(t)

	// 填满主连接（2 个）及前 2 条溢出连接（共 4 个），此时 len(c.extra) == maxExtra-1 (2)
	var held []*ssh.Session
	for i := range 2 * maxExtra {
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

	// 拦截第 3 条溢出连接拨号，让 2 个并发 newSession() 同时通过 len(c.extra) < maxExtra 并同时拨号完成
	origDial := dialExtraContext
	t.Cleanup(func() { dialExtraContext = origDial })
	var dialed atomic.Int32
	bothDialed := make(chan struct{})
	dialExtraContext = func(ctx context.Context, o Options) (*Client, error) {
		cl, err := origDial(ctx, o)
		if err != nil {
			return nil, err
		}
		if dialed.Add(1) == 2 {
			close(bothDialed)
		} else {
			select {
			case <-bothDialed:
			case <-time.After(3 * time.Second):
			}
		}
		return cl, nil
	}

	type res struct {
		s   *ssh.Session
		err error
	}
	ch := make(chan res, 2)
	for range 2 {
		go func() {
			s, err := c.newSession()
			ch <- res{s, err}
		}()
	}
	for i := range 2 {
		r := <-ch
		if r.err != nil || r.s == nil {
			t.Fatalf("并发触及 maxExtra 时第 %d 个请求应复用刚加入的第 3 条连接（容量 2）成功：s=%v err=%v", i+1, r.s, r.err)
		}
		held = append(held, r.s)
	}
	c.extraMu.Lock()
	extraCount := len(c.extra)
	c.extraMu.Unlock()
	if extraCount != maxExtra {
		t.Fatalf("溢出连接数应严格不超过 maxExtra(%d)，实际 %d", maxExtra, extraCount)
	}
}

type trackingCloserConn struct {
	io.ReadWriteCloser
	closed atomic.Int32
}

func (c *trackingCloserConn) Close() error {
	c.closed.Add(1)
	return c.ReadWriteCloser.Close()
}

// B075: sshAgent() 打开的套接字/命名管道句柄必须在 DialContext 返回时（无论成功、失败或取消）确定性关闭。
func TestB075DialContextClosesSSHAgentHandle(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: priv}); err != nil {
		t.Fatal(err)
	}

	origDialAgent := dialSSHAgent
	t.Cleanup(func() { dialSSHAgent = origDialAgent })
	var mu sync.Mutex
	var handles []*trackingCloserConn
	dialSSHAgent = func() (io.ReadWriteCloser, error) {
		c1, c2 := net.Pipe()
		go func() {
			_ = agent.ServeAgent(kr, c2)
			_ = c2.Close()
		}()
		tc := &trackingCloserConn{ReadWriteCloser: c1}
		mu.Lock()
		handles = append(handles, tc)
		mu.Unlock()
		return tc, nil
	}

	// 1. 拨号成功路径（使用来自 mock ssh-agent 的密钥登录）
	authCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), pubSigner.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	host, port, hostKey := startMockSSH(t, authCfg, "agent-ok")
	cl, err := DialContext(context.Background(), Options{
		Host: host, Port: port, User: "ops",
		HostKey: ssh.FingerprintSHA256(hostKey),
		// 使用不存在的 Home 避免读本机 ~/.ssh 私钥，强制走 mock ssh-agent
		IdentityFile: "",
	})
	if err != nil {
		t.Fatalf("经 mock ssh-agent 建连失败：%v", err)
	}
	_ = cl.Close()

	// 2. 拨号失败路径（连向已关闭端口）
	deadLn, _ := net.Listen("tcp", "127.0.0.1:0")
	deadPort := deadLn.Addr().(*net.TCPAddr).Port
	_ = deadLn.Close()
	_, _ = DialContext(context.Background(), Options{
		Host: "127.0.0.1", Port: deadPort, User: "ops",
		HostKey: ssh.FingerprintSHA256(hostKey), Timeout: time.Second,
	})

	mu.Lock()
	defer mu.Unlock()
	if len(handles) < 2 {
		t.Fatalf("期望至少打开 2 次 agent 句柄，实际 %d 次", len(handles))
	}
	for i, h := range handles {
		if h.closed.Load() == 0 {
			t.Fatalf("第 %d 次 DialContext 泄漏了未关闭的 ssh-agent 句柄", i+1)
		}
	}
}

// B083: file_archive_linux.py compress_zip 必须使用 dir_fd + O_NOFOLLOW | O_NONBLOCK + fstat 校验，
// 防止符号链接与 FIFO TOCTOU 竞态泄露敏感文件或导致进程阻塞。
func TestB083CompressZipRejectsSymlinkAndFIFOWithoutHanging(t *testing.T) {
	py := findPythonBin(t)
	if runtime.GOOS != "linux" {
		// Windows 上验证 zip_info_from_stat 与 open_entry_nofollow 代码结构和拒绝非普通文件逻辑
		check := `
import os, stat, sys, types
src = sys.stdin.buffer.read().decode("utf-8")
marker = "\ntry:\n    argv ="
ns = {}
exec(compile(src[:src.index(marker)], "file_archive_linux.py", "exec"), ns)
assert "O_NOFOLLOW" in src and "O_NONBLOCK" in src and "os.fstat" in src
assert "ZipInfo.from_file" not in src
st = types.SimpleNamespace(st_mtime=1700000000, st_mode=stat.S_IFREG | 0o644, st_size=12)
zi = ns["zip_info_from_stat"](st, "a/b.txt", False)
assert zi.filename == "a/b.txt" and zi.file_size == 12
print("OK")
`
		cmd := exec.Command(py, "-I", "-c", check)
		cmd.Stdin = strings.NewReader(fileArchiveProgram)
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "OK" {
			t.Fatalf("Windows 静态/单元校验失败：%v out=%q", err, string(out))
		}
		return
	}

	// Linux 真实内核验证：真实 FIFO、真实 symlink、TOCTOU 竞态（lstat 后替换为指向外部密钥的软链或 FIFO）及正常压缩
	dir := t.TempDir()
	outsideSecret := filepath.Join(t.TempDir(), "shadow-secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("TOP-SECRET-SHADOW"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. 真实 FIFO 必须在极短时间内被拒绝（不得卡死在 open）
	fifoDir := filepath.Join(dir, "with-fifo")
	if err := os.MkdirAll(fifoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `
import json, os, sys, zipfile

src = sys.argv[1]
work = sys.argv[2]
secret = sys.argv[3]
marker = "\ntry:\n    argv ="
ns = {}
exec(compile(src[:src.index(marker)], "file_archive_linux.py", "exec"), ns)

# (a) 真实 FIFO 立即拒绝不阻塞
fifo_dir = os.path.join(work, "with-fifo")
os.mkfifo(os.path.join(fifo_dir, "pipe"))
try:
    ns["compress_zip"](os.path.join(work, "fifo.zip"), [fifo_dir])
    raise AssertionError("FIFO must be rejected")
except ValueError:
    pass

# (b) 真实 symlink 拒绝
sym_dir = os.path.join(work, "with-sym")
os.makedirs(sym_dir, exist_ok=True)
os.symlink(secret, os.path.join(sym_dir, "leak.txt"))
try:
    ns["compress_zip"](os.path.join(work, "sym.zip"), [sym_dir])
    raise AssertionError("symlink must be rejected")
except ValueError:
    pass

# (c) 模拟 TOCTOU 竞态：在 os.lstat 返回普通文件之后、os.open 之前将文件替换为指向 secret 的软链
toctou_dir = os.path.join(work, "toctou-sym")
os.makedirs(toctou_dir, exist_ok=True)
victim = os.path.join(toctou_dir, "race.txt")
with open(victim, "wb") as f:
    f.write(b"innocent")
orig_lstat = os.lstat
swapped = [False]
def racing_lstat(path, *args, **kwargs):
    res = orig_lstat(path, *args, **kwargs)
    if path == "race.txt" and not swapped[0]:
        swapped[0] = True
        os.unlink(victim)
        os.symlink(secret, victim)
    return res
os.lstat = racing_lstat
try:
    try:
        ns["compress_zip"](os.path.join(work, "toctou-sym.zip"), [toctou_dir])
        raise AssertionError("TOCTOU symlink swap must be rejected by O_NOFOLLOW")
    except ValueError:
        pass
finally:
    os.lstat = orig_lstat
assert not os.path.exists(os.path.join(work, "toctou-sym.zip"))

# (d) 模拟 TOCTOU 竞态：lstat 返回普通文件后立即替换为 FIFO -> O_NONBLOCK + fstat 立即拒绝且不卡死
toctou_fifo_dir = os.path.join(work, "toctou-fifo")
os.makedirs(toctou_fifo_dir, exist_ok=True)
victim2 = os.path.join(toctou_fifo_dir, "race2.txt")
with open(victim2, "wb") as f:
    f.write(b"innocent")
swapped2 = [False]
def racing_lstat_fifo(path, *args, **kwargs):
    res = orig_lstat(path, *args, **kwargs)
    if path == "race2.txt" and not swapped2[0]:
        swapped2[0] = True
        os.unlink(victim2)
        os.mkfifo(victim2)
    return res
os.lstat = racing_lstat_fifo
try:
    try:
        ns["compress_zip"](os.path.join(work, "toctou-fifo.zip"), [toctou_fifo_dir])
        raise AssertionError("TOCTOU FIFO swap must be rejected by O_NONBLOCK + fstat")
    except ValueError:
        pass
finally:
    os.lstat = orig_lstat

# (e) 正常目录与文件压缩往返
ok_dir = os.path.join(work, "normal")
os.makedirs(os.path.join(ok_dir, "empty"), exist_ok=True)
with open(os.path.join(ok_dir, "hello.txt"), "wb") as f:
    f.write(b"hello-world")
ok_zip = os.path.join(work, "normal.zip")
res = ns["compress_zip"](ok_zip, [ok_dir])
assert res == {"ok": True}, res
with zipfile.ZipFile(ok_zip, "r") as zf:
    assert zf.read("normal/hello.txt") == b"hello-world"
    assert "normal/empty/" in zf.namelist()
print("OK")
`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, "-I", "-c", script, fileArchiveProgram, dir, outsideSecret)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), "\nOK") && strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("Linux compress_zip TOCTOU/FIFO 安全测试失败：err=%v out=%q", err, string(out))
	}
}

// B084: StartSudoPipe 在交互式 password() 阻塞输入期间必须暂停超时计时，并对 nil password 回调安全报错。
func TestB084StartSudoPipePausesTimeoutDuringPasswordAndGuardsNil(t *testing.T) {
	oldTimeout := sudoAuthTimeout
	sudoAuthTimeout = 150 * time.Millisecond
	t.Cleanup(func() { sudoAuthTimeout = oldTimeout })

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
	t.Cleanup(func() { _ = ln.Close() })

	// 0 = 正常需要密码且密码正确；1 = 收到密码后永久卡死不回 ready
	var serverMode atomic.Int32
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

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
							_, _ = io.WriteString(ch.Stderr(), prompt)
							br := bufio.NewReader(ch)
							line, rerr := br.ReadString('\n')
							if rerr != nil {
								return
							}
							if serverMode.Load() == 1 {
								<-unblock
								return
							}
							if strings.TrimSpace(line) != "correct-pw" {
								_, _ = io.WriteString(ch.Stderr(), prompt)
								return
							}
							_, _ = io.WriteString(ch.Stderr(), ready)
							_, _ = io.WriteString(ch, "sudo-ready-ok\n")
							_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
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

	// 1. password == nil 必须安全返回 sudo-auth-mode 错误，绝不 panic
	serverMode.Store(0)
	_, err = c.StartSudoPipe(context.Background(), "id", nil)
	var se *SudoError
	if !errors.As(err, &se) || se.Kind != "sudo-auth-mode" {
		t.Fatalf("password==nil 期望返回 SudoError(sudo-auth-mode)，实际：%v", err)
	}

	// 2. 交互式输入密码耗时超过 sudoAuthTimeout(150ms)：暂停超时计时后仍应成功
	p, err := c.StartSudoPipe(context.Background(), "id", func() (string, error) {
		time.Sleep(350 * time.Millisecond)
		return "correct-pw", nil
	})
	if err != nil {
		t.Fatalf("交互式等待输入密码超过 sudoAuthTimeout 不应超时失败：%v", err)
	}
	got, _ := io.ReadAll(p.Out)
	_ = p.Wait()
	_ = p.Close()
	if strings.TrimSpace(string(got)) != "sudo-ready-ok" {
		t.Fatalf("sudo 命令输出不符：%q", string(got))
	}

	// 3. 写入密码后服务器真卡死不发 ready：恢复后的 150ms 超时必须生效返回 sudo-timeout
	serverMode.Store(1)
	t0 := time.Now()
	_, err = c.StartSudoPipe(context.Background(), "id", func() (string, error) {
		return "correct-pw", nil
	})
	if !errors.As(err, &se) || se.Kind != "sudo-timeout" {
		t.Fatalf("写入密码后远端卡死期望 SudoError(sudo-timeout)，实际：%v", err)
	}
	if d := time.Since(t0); d > 1500*time.Millisecond {
		t.Fatalf("恢复后的 sudo 超时未按时触发：%v", d)
	}

	// 4. 在交互式输入期间用户取消 parent ctx，仍应立即返回 ErrCanceled
	serverMode.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	_, err = c.StartSudoPipe(ctx, "id", func() (string, error) {
		cancel()
		return "", ctx.Err()
	})
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("交互输入期间取消 ctx 期望 ErrCanceled，实际：%v", err)
	}
}
