package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// 连接断了、卡住了可以重新连接后接着传；没权限、磁盘满不行
func TestConnLost(t *testing.T) {
	for _, err := range []error{sftp.ErrSSHFxConnectionLost, io.EOF, fmt.Errorf("上传 x：%w", ErrStalled), errors.New("write tcp: connection reset by peer"), errors.New("broken pipe")} {
		if !ConnLost(err) {
			t.Errorf("%v 应算连接断了", err)
		}
	}
	for _, err := range []error{nil, os.ErrPermission, errors.New("no space left on device")} {
		if ConnLost(err) {
			t.Errorf("%v 不应算连接断了", err)
		}
	}
}

// 记下写完的片：同一片只算一次；远程文件没了时这个文件从头传
func TestUploadState(t *testing.T) {
	st := &UploadState{}
	st.init()
	st.mark(0, 0, chunkSize)
	st.mark(0, 0, chunkSize)
	st.mark(1, chunkSize, 100)
	if st.Done() != chunkSize+100 || !st.finished(0, 0) || st.finished(0, chunkSize) {
		t.Fatalf("done=%d", st.Done())
	}
	st.reset(0)
	if st.Done() != 100 || st.finished(0, 0) || !st.finished(1, chunkSize) {
		t.Fatalf("reset 后 done=%d", st.Done())
	}
}

func TestChunkSizeFor(t *testing.T) {
	if got := chunkSizeFor(6 << 20); got != smallChunkSize {
		t.Fatalf("6MB 文件应使用 1MB 切片，实际 %d", got)
	}
	if got := chunkSizeFor(16 << 20); got != smallChunkSize {
		t.Fatalf("16MB 文件应使用 1MB 切片，实际 %d", got)
	}
	if got := chunkSizeFor(32 << 20); got != chunkSize {
		t.Fatalf("32MB 文件应使用 4MB 切片，实际 %d", got)
	}
}

func TestSliceTasksProgressiveTail(t *testing.T) {
	size := int64(121 << 20)
	tasks := sliceTasks([]UploadItem{{Size: size}}, nil)
	if len(tasks) == 0 {
		t.Fatal("切片不应为空")
	}
	// 前段应为 4 MB，尾段应缩小为 512 KB 减少慢连接拖尾
	if tasks[0].length != chunkSize {
		t.Fatalf("首片应为 4MB，实际 %d", tasks[0].length)
	}
	if tasks[len(tasks)-1].length != tailChunkSize {
		t.Fatalf("尾片应缩小为 512KB，实际 %d", tasks[len(tasks)-1].length)
	}
	var cursor int64
	for _, tk := range tasks {
		if tk.offset != cursor || tk.length <= 0 {
			t.Fatalf("切片不连续：offset=%d want=%d len=%d", tk.offset, cursor, tk.length)
		}
		cursor += tk.length
	}
	if cursor != size {
		t.Fatalf("总覆盖长度 %d != %d", cursor, size)
	}
	// 断点续传：跳过已完成切片，其余切片 offset/length 完全一致
	st := &UploadState{}
	st.init()
	st.mark(0, tasks[0].offset, tasks[0].length)
	st.mark(0, tasks[len(tasks)-1].offset, tasks[len(tasks)-1].length)
	rest := sliceTasks([]UploadItem{{Size: size}}, st)
	if len(rest) != len(tasks)-2 {
		t.Fatalf("应跳过 2 片，实际剩余 %d / %d", len(rest), len(tasks))
	}
}

func TestConnInFlightSlots(t *testing.T) {
	if s := connInFlightSlots(1, 0); s != writeAhead {
		t.Fatalf("单连接应使用完整 writeAhead=%d，实际 %d", writeAhead, s)
	}
	if s := connInFlightSlots(12, 0); s < minConnInFlight || s*12*writeSize > 5<<20 {
		t.Fatalf("12 路总在途预算应受控，单路槽位=%d（总计 %d B）", s, s*12*writeSize)
	}
	old := writeAhead
	writeAhead = 1
	defer func() { writeAhead = old }()
	if s := connInFlightSlots(4, 0); s != 1 {
		t.Fatalf("writeAhead=1 时槽位应为 1，实际 %d", s)
	}
}

// testSFTPServer 本机真实 SSH + SFTP 测试服务器，可选模拟单向网络延迟与共享上行带宽上限。
type testSFTPServer struct {
	addr *net.TCPAddr
	key  ssh.PublicKey
	dir  string
}

// tokenBucket 简单的共享带宽限速器，模拟多条 TCP 连接共享 VPN 出口带宽。
type tokenBucket struct {
	mu     sync.Mutex
	rate   float64 // bytes/sec
	tokens float64
	burst  float64
	last   time.Time
}

func newTokenBucket(bytesPerSec float64) *tokenBucket {
	burst := max(bytesPerSec*0.15, float64(64<<10))
	return &tokenBucket{rate: bytesPerSec, tokens: burst, burst: burst, last: time.Now()}
}

func (tb *tokenBucket) take(n int) {
	for {
		tb.mu.Lock()
		now := time.Now()
		tb.tokens = min(tb.burst, tb.tokens+now.Sub(tb.last).Seconds()*tb.rate)
		tb.last = now
		if tb.tokens >= float64(n) {
			tb.tokens -= float64(n)
			tb.mu.Unlock()
			return
		}
		need := (float64(n) - tb.tokens) / tb.rate
		tb.mu.Unlock()
		time.Sleep(max(time.Millisecond, time.Duration(need*float64(time.Second))))
	}
}

func startTestSFTPServer(t *testing.T, oneWayDelay time.Duration, sharedBW float64) *testSFTPServer {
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

	var tb *tokenBucket
	if sharedBW > 0 {
		tb = newTokenBucket(sharedBW)
	}

	serveConn := func(raw net.Conn) {
		defer activeWG.Done()
		defer untrackConn(raw)
		defer raw.Close()
		var nc net.Conn = raw
		if oneWayDelay > 0 || tb != nil {
			a, b := net.Pipe()
			if !trackConn(a) {
				a.Close()
				b.Close()
				return
			}
			defer untrackConn(a)
			go relayPipe(b, raw, oneWayDelay, tb)
			go relayPipe(raw, b, oneWayDelay, nil)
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
			if !trackConn(nc) {
				nc.Close()
				continue
			}
			activeWG.Add(1)
			go serveConn(nc)
		}
	}()

	return &testSFTPServer{addr: ln.Addr().(*net.TCPAddr), key: signer.PublicKey(), dir: dir}
}

func relayPipe(dst, src net.Conn, delay time.Duration, tb *tokenBucket) {
	if delay <= 0 && tb == nil {
		defer dst.Close()
		_, _ = io.Copy(dst, src)
		return
	}
	type pkt struct {
		at time.Time
		b  []byte
	}
	q := make(chan pkt, 4096)
	go func() {
		defer dst.Close()
		for p := range q {
			if d := time.Until(p.at); d > 0 {
				time.Sleep(d)
			}
			if _, err := dst.Write(p.b); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if tb != nil {
				tb.take(n)
			}
			q <- pkt{at: time.Now().Add(delay), b: append([]byte(nil), buf[:n]...)}
		}
		if err != nil {
			close(q)
			return
		}
	}
}

func (s *testSFTPServer) dial(ctx context.Context) (*Client, error) {
	return DialContext(ctx, Options{
		Host:     "127.0.0.1",
		Port:     s.addr.Port,
		User:     "root",
		Auth:     "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  ssh.FingerprintSHA256(s.key),
		Timeout:  5 * time.Second,
	})
}

func writeRandomFile(t *testing.T, dir, name string, size int64) (string, string) {
	t.Helper()
	p := filepath.Join(dir, name)
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return p, hex.EncodeToString(sum[:])
}

func fileSHA256(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestUploadBorrowedExtrasReleasedOnce(t *testing.T) {
	srv := startTestSFTPServer(t, 0, 0)
	for _, mode := range []string{"canceled", "missing", "preallocate", "empty", "zero", "renamed", "normal", "default-close"} {
		t.Run(mode, func(t *testing.T) {
			dial := func() *Client {
				c, err := srv.dial(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				return c
			}
			main, a, b := dial(), dial(), dial()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			st := &UploadState{}
			size := int64(1024)
			if mode == "zero" {
				size = 0
			}
			local, _ := writeRandomFile(t, t.TempDir(), "test", size)
			items := []UploadItem{{Local: local, Remote: mode, Mode: 0600, Size: size}}
			wantErr := true
			switch mode {
			case "canceled", "default-close":
				cancel()
			case "missing":
				items[0].Local += ".missing"
			case "preallocate":
				items[0].Remote = "does-not-exist/file"
			default:
				wantErr = false
				if mode == "empty" {
					items = nil
				}
				if mode == "renamed" {
					st.init()
					st.mark(0, 0, size)
					st.renamed[0] = true
				}
			}
			counts := map[*Client]int{}
			opts := UploadOptions{Extra: []*Client{a, nil, b, a, main}, OnExtraDone: func(c *Client, healthy bool) {
				counts[c]++
				if !healthy {
					t.Errorf("unused/healthy connection discarded: %v", mode)
				}
			}}
			if mode == "default-close" {
				opts.OnExtraDone = nil
			}
			err := UploadParallelWithOptions(ctx, main, opts, items, st, nil)
			if (err != nil) != wantErr {
				t.Fatalf("unexpected result: %v", err)
			}
			if mode == "default-close" {
				if a.Alive() || b.Alive() || !main.Alive() {
					t.Fatal("只应关闭额外连接")
				}
			} else if len(counts) != 2 || counts[a] != 1 || counts[b] != 1 {
				t.Fatalf("extra callbacks: %v", counts)
			}
		})
	}
}

func TestUploadParallelWithOptionsZeroWaitAndIntegrity(t *testing.T) {
	srv := startTestSFTPServer(t, 0, 0)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	local, wantSHA := writeRandomFile(t, t.TempDir(), "app.jar", 6<<20+12345)

	var (
		progBeforeExtra atomic.Bool
		extraJoined     atomic.Bool
		extraHealthy    atomic.Int32
		dialCalls       atomic.Int32
	)
	err = UploadParallelWithOptions(context.Background(), primary, UploadOptions{
		MaxStreams: 3,
		DialExtra: func(ctx context.Context) (*Client, error) {
			dialCalls.Add(1)
			select {
			case <-time.After(60 * time.Millisecond):
			case <-ctx.Done():
				return nil, ErrCanceled
			}
			return srv.dial(ctx)
		},
		OnStreamAdded: func(int) { extraJoined.Store(true) },
		OnExtraDone: func(c *Client, healthy bool) {
			if healthy {
				extraHealthy.Add(1)
			}
			c.Close()
		},
	}, []UploadItem{{Local: local, Remote: "app.jar", Mode: 0o640, Size: 6<<20 + 12345}}, nil, func(done int64, _ string) {
		if done > 0 && !extraJoined.Load() {
			progBeforeExtra.Store(true)
		}
	})
	if err != nil {
		t.Fatalf("UploadParallelWithOptions 失败：%v", err)
	}
	if !progBeforeExtra.Load() {
		t.Fatal("主连接应在额外连接握手完成前 0 等待就开始上传")
	}
	if gotSHA := fileSHA256(t, filepath.Join(srv.dir, "app.jar")); gotSHA != wantSHA {
		t.Fatalf("SHA256 不一致：got=%s want=%s", gotSHA, wantSHA)
	}
	if dialCalls.Load() > 0 && extraJoined.Load() && extraHealthy.Load() == 0 {
		t.Fatal("已加入的额外连接结束后应标为健康")
	}
}

func TestUploadParallelExtraConnDropRequeues(t *testing.T) {
	srv := startTestSFTPServer(t, 5*time.Millisecond, 0)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	extra, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	const size = 6 << 20
	local, wantSHA := writeRandomFile(t, t.TempDir(), "requeue.bin", size)

	var (
		dropped        atomic.Bool
		reportedHealth atomic.Bool
	)
	reportedHealth.Store(true)
	err = UploadParallelWithOptions(context.Background(), primary, UploadOptions{
		Extra:      []*Client{extra},
		MaxStreams: 2,
		OnExtraDone: func(c *Client, healthy bool) {
			reportedHealth.Store(healthy)
			c.Close()
		},
	}, []UploadItem{{Local: local, Remote: "requeue.bin", Mode: 0o644, Size: size}}, nil, func(done int64, _ string) {
		if done >= 1<<20 && dropped.CompareAndSwap(false, true) {
			extra.Close()
		}
	})
	if err != nil {
		t.Fatalf("额外连接中途断开不应导致整次上传失败，应无缝重放切片完成：%v", err)
	}
	if !dropped.Load() {
		t.Fatal("未触发额外连接断开")
	}
	if reportedHealth.Load() {
		t.Fatal("已断开的额外连接不应报告为 healthy=true")
	}
	if gotSHA := fileSHA256(t, filepath.Join(srv.dir, "requeue.bin")); gotSHA != wantSHA {
		t.Fatalf("SHA256 不一致：got=%s want=%s", gotSHA, wantSHA)
	}
}

func TestUploadParallelPrimaryDropResumes(t *testing.T) {
	srv := startTestSFTPServer(t, 5*time.Millisecond, 0)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	const size = 5 << 20
	local, wantSHA := writeRandomFile(t, t.TempDir(), "resume.bin", size)
	st := &UploadState{}

	var dropped atomic.Bool
	err = UploadParallelWithOptions(context.Background(), primary, UploadOptions{MaxStreams: 1},
		[]UploadItem{{Local: local, Remote: "resume.bin", Mode: 0o644, Size: size}}, st, func(done int64, _ string) {
			if done >= 2<<20 && dropped.CompareAndSwap(false, true) {
				primary.Close()
			}
		})
	if err == nil || !ConnLost(err) {
		t.Fatalf("主连接断开应返回 ConnLost，实际：%v", err)
	}
	if st.Done() == 0 || st.Done() >= size {
		t.Fatalf("应已保留部分完成切片的断点，实际 done=%d / %d", st.Done(), size)
	}

	// 重连后用同一个 UploadState 续传剩余切片
	primary2, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary2.Close()
	if err := UploadParallelWithOptions(context.Background(), primary2, UploadOptions{MaxStreams: 1},
		[]UploadItem{{Local: local, Remote: "resume.bin", Mode: 0o644, Size: size}}, st, nil); err != nil {
		t.Fatalf("续传失败：%v", err)
	}
	if gotSHA := fileSHA256(t, filepath.Join(srv.dir, "resume.bin")); gotSHA != wantSHA {
		t.Fatalf("续传后 SHA256 不一致：got=%s want=%s", gotSHA, wantSHA)
	}
}

func TestDialContextCancelAbortsHandshake(t *testing.T) {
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
			defer nc.Close() // 接受连接后保持静默
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = DialContext(ctx, Options{
		Host:     "127.0.0.1",
		Port:     ln.Addr().(*net.TCPAddr).Port,
		User:     "root",
		Auth:     "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  "SHA256:x",
		Timeout:  5 * time.Second,
	})
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("ctx 取消应返回 ErrCanceled，实际：%v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("DialContext 取消响应太慢：%v", d)
	}
}

func TestUploadParallelAdaptiveRampStopsOnSaturatedLink(t *testing.T) {
	// 模拟 90 ms RTT（单向 45 ms）+ 共享上行 4 MB/s 的 VPN 链路
	oldRamp, oldRemain, oldSize := dialRampWindow, dialMinRemainTime, dialMinRemainSize
	dialRampWindow = 300 * time.Millisecond
	dialMinRemainTime = 500 * time.Millisecond
	dialMinRemainSize = 1 << 20
	t.Cleanup(func() {
		dialRampWindow, dialMinRemainTime, dialMinRemainSize = oldRamp, oldRemain, oldSize
	})

	srv := startTestSFTPServer(t, 45*time.Millisecond, 4<<20)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	const size = 10 << 20
	local, wantSHA := writeRandomFile(t, t.TempDir(), "vpn.jar", size)

	var (
		dialed   atomic.Int32
		maxAct   atomic.Int32
		prevDone atomic.Int64
	)
	start := time.Now()
	err = UploadParallelWithOptions(context.Background(), primary, UploadOptions{
		MaxStreams: 12,
		DialExtra: func(ctx context.Context) (*Client, error) {
			dialed.Add(1)
			return srv.dial(ctx)
		},
		OnStreamAdded: func(cur int) {
			for {
				old := maxAct.Load()
				if int32(cur) <= old || maxAct.CompareAndSwap(old, int32(cur)) {
					break
				}
			}
		},
		OnExtraDone: func(c *Client, _ bool) { c.Close() },
	}, []UploadItem{{Local: local, Remote: "vpn.jar", Mode: 0o644, Size: size}}, nil, func(done int64, _ string) {
		if done < prevDone.Load() {
			t.Errorf("正常上传时进度不应回退：%d < %d", done, prevDone.Load())
		}
		prevDone.Store(done)
	})
	dur := time.Since(start)
	if err != nil {
		t.Fatalf("高延迟限速上传失败：%v", err)
	}
	if gotSHA := fileSHA256(t, filepath.Join(srv.dir, "vpn.jar")); gotSHA != wantSHA {
		t.Fatalf("SHA256 不一致")
	}
	// 在共享 4 MB/s 限速链路上，自适应扩路不应无脑建满全部 11 条额外连接
	if dialed.Load() >= 11 {
		t.Fatalf("共享带宽饱和时应提前止步，不应盲目建满 11 条额外连接（实际 dialed=%d, maxActive=%d）", dialed.Load(), maxAct.Load())
	}
	mbps := float64(size) / (1 << 20) / dur.Seconds()
	t.Logf("90ms RTT + 4 MB/s 共享限速：10 MB 耗时 %v（均速 %.2f MB/s，额外建连 %d 条，最高 %d 路）",
		dur.Round(time.Millisecond), mbps, dialed.Load(), maxAct.Load())
}

func TestUploadParallelCancelOnSlowLinkUnblocksAndNeverJumpsProgress(t *testing.T) {
	// 慢速高延迟链路：128 KB/s 共享上限 + 50 ms RTT。
	// 若取消时不主动关闭主连接 SFTP 会话，仅主连接 21 个在途 32 KB 包排空就需要 5 秒以上；
	// 同时 18 MB 文件按 4 MB 切片，传到几百 KB 时已完成整片 st.Done()==0，验证不会回退归零后再从 0 涨起。
	srv := startTestSFTPServer(t, 25*time.Millisecond, 128<<10)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	var extras []*Client
	for range 5 {
		c, err := srv.dial(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		extras = append(extras, c)
	}

	const size = 18 << 20
	local, _ := writeRandomFile(t, t.TempDir(), "big.bin", size)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu             sync.Mutex
		prevDone       int64
		canceled       atomic.Bool
		cancelAt       time.Time
		afterCancelCnt atomic.Int32
	)

	err = UploadParallelWithOptions(ctx, primary, UploadOptions{
		Extra:      extras,
		MaxStreams: 12,
		DialExtra:  srv.dial,
		OnExtraDone: func(c *Client, _ bool) {
			c.Close()
		},
	}, []UploadItem{{Local: local, Remote: "big.bin", Mode: 0o644, Size: size}}, nil, func(done int64, _ string) {
		mu.Lock()
		if done < prevDone {
			t.Errorf("取消前后进度严禁回退：%d < %d", done, prevDone)
		}
		prevDone = done
		mu.Unlock()

		if canceled.Load() {
			afterCancelCnt.Add(1)
		}
		if done >= 256<<10 && canceled.CompareAndSwap(false, true) {
			cancelAt = time.Now()
			cancel()
		}
	})
	if !canceled.Load() {
		t.Fatalf("未触发中途取消（err=%v）", err)
	}
	cancelElapsed := time.Since(cancelAt)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("取消上传应返回 ErrCanceled，实际：%v", err)
	}
	if cancelElapsed > 2*time.Second {
		t.Fatalf("慢速链路上取消并行上传耗时过长（%v），主连接在途 SFTP 未及时中断", cancelElapsed)
	}
	if n := afterCancelCnt.Load(); n > 1 {
		t.Fatalf("取消后不应继续推进进度，实际收到 %d 次回调", n)
	}
	if !primary.Alive() {
		t.Fatal("取消上传不应断开底层共享主 SSH 连接")
	}

	// 验证共享主连接在取消后能自动重建新 SFTP 会话正常执行后续文件操作
	smallLocal, wantSHA := writeRandomFile(t, t.TempDir(), "after.bin", 8<<10)
	if err := primary.UploadStageContext(context.Background(), smallLocal, "after.bin", 0o640, nil); err != nil {
		t.Fatalf("取消后复用主连接重开 SFTP 上传失败：%v", err)
	}
	if gotSHA := fileSHA256(t, filepath.Join(srv.dir, "after.bin")); gotSHA != wantSHA {
		t.Fatalf("取消后复用主连接上传文件 SHA256 不一致：got=%s want=%s", gotSHA, wantSHA)
	}
}

func TestUploadStageContextCancelOnSlowLinkUnblocksImmediately(t *testing.T) {
	srv := startTestSFTPServer(t, 25*time.Millisecond, 128<<10)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	const size = 4 << 20
	local, _ := writeRandomFile(t, t.TempDir(), "stage.bin", size)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		canceled atomic.Bool
		cancelAt time.Time
	)
	err = primary.UploadStageContext(ctx, local, "stage.bin", 0o640, func(done, _ int64) {
		if done >= 128<<10 && canceled.CompareAndSwap(false, true) {
			cancelAt = time.Now()
			cancel()
		}
	})
	if !canceled.Load() {
		t.Fatalf("未触发单文件上传取消（err=%v）", err)
	}
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("单文件上传取消应返回 ErrCanceled，实际：%v", err)
	}
	if d := time.Since(cancelAt); d > 2*time.Second {
		t.Fatalf("慢速链路上取消单文件上传耗时过长：%v", d)
	}
	if !primary.Alive() {
		t.Fatal("取消单文件上传不应断开底层共享 SSH 连接")
	}
}

func TestUploadParallelProgressStrictlyMonotonicAndSerialized(t *testing.T) {
	srv := startTestSFTPServer(t, 2*time.Millisecond, 0)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	var extras []*Client
	for range 5 {
		c, err := srv.dial(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		extras = append(extras, c)
	}

	const size = 8 << 20
	local, wantSHA := writeRandomFile(t, t.TempDir(), "monotonic.bin", size)

	// 故意使用非原子变量配合回调内主动让出：若 progress 发生并发重入会在 -race 下直接暴露，若乱序则立即触发回退断言。
	var (
		prevDone int64
		inCB     bool
	)
	err = UploadParallelWithOptions(context.Background(), primary, UploadOptions{
		Extra:       extras,
		MaxStreams:  6,
		OnExtraDone: func(c *Client, _ bool) { c.Close() },
	}, []UploadItem{{Local: local, Remote: "monotonic.bin", Mode: 0o644, Size: size}}, nil, func(done int64, _ string) {
		if inCB {
			t.Error("progress 回调不应被并发重入")
		}
		inCB = true
		if done <= prevDone {
			t.Errorf("progress 必须严格单调递增：%d <= %d", done, prevDone)
		}
		prevDone = done
		runtime.Gosched()
		inCB = false
	})
	if err != nil {
		t.Fatalf("并行上传失败：%v", err)
	}
	if prevDone != size {
		t.Fatalf("最终进度应等于文件大小：got=%d want=%d", prevDone, size)
	}
	if gotSHA := fileSHA256(t, filepath.Join(srv.dir, "monotonic.bin")); gotSHA != wantSHA {
		t.Fatalf("SHA256 不一致：got=%s want=%s", gotSHA, wantSHA)
	}
}

// TestUploadParallelCancelClosesExtrasGracefullyWithoutRST 验证慢速链路上中途取消多路并行上传时，
// 全部额外连接均通过可靠 TCP FIN 优雅关闭（零 SetLinger(0) RST），服务端不残留僵尸 SSH/SFTP 会话且取消响应迅速。
func TestUploadParallelCancelClosesExtrasGracefullyWithoutRST(t *testing.T) {
	srv, activeConns, activeSFTP, rstCount := startTrackingSFTPServer(t, 15*time.Millisecond, 256<<10)
	primary, err := srv.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	var extras []*Client
	for range 5 {
		c, err := srv.dial(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		extras = append(extras, c)
	}

	const size = 18 << 20
	local, _ := writeRandomFile(t, t.TempDir(), "cancel-clean.bin", size)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		canceled atomic.Bool
		cancelAt time.Time
	)
	err = UploadParallelWithOptions(ctx, primary, UploadOptions{
		Extra:      extras,
		MaxStreams: 8,
		DialExtra:  srv.dial,
		OnExtraDone: func(c *Client, _ bool) {
			_ = c.Close()
		},
	}, []UploadItem{{Local: local, Remote: "cancel-clean.bin", Mode: 0o644, Size: size}}, nil, func(done int64, _ string) {
		if done >= 256<<10 && canceled.CompareAndSwap(false, true) {
			cancelAt = time.Now()
			cancel()
		}
	})
	if !canceled.Load() {
		t.Fatalf("未触发中途取消（err=%v）", err)
	}
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("取消上传应返回 ErrCanceled，实际：%v", err)
	}
	if d := time.Since(cancelAt); d > 2*time.Second {
		t.Fatalf("取消并行上传耗时过长：%v", d)
	}
	if !primary.Alive() {
		t.Fatal("取消上传不应断开底层共享主 SSH 连接")
	}
	waitZeroOrTarget(t, "取消上传后服务端连接数（仅剩 primary）", activeConns, 1, 10*time.Second)
	waitZeroOrTarget(t, "取消上传后服务端 SFTP 数", activeSFTP, 0, 10*time.Second)
	if got := rstCount.Load(); got != 0 {
		t.Fatalf("取消并行上传关闭额外连接时不应发送 SetLinger(0) RST（实际检测到 %d 次 RST）", got)
	}
}

// TestDialContextCancelDuringHandshakeGracefullyWithoutRST 验证在 SSH 握手各阶段及完成临界点取消建连时，
// 均通过 CloseWrite + 排空对端回包后优雅关闭，不会因 ssh.NewClientConn 提前 close(fd) 导致内核向服务端发 TCP RST。
func TestDialContextCancelDuringHandshakeGracefullyWithoutRST(t *testing.T) {
	srv, activeConns, _, rstCount := startTrackingSFTPServer(t, 25*time.Millisecond, 256<<10)
	delays := []time.Duration{
		5 * time.Millisecond,
		15 * time.Millisecond,
		30 * time.Millisecond,
		45 * time.Millisecond,
		60 * time.Millisecond,
		80 * time.Millisecond,
		100 * time.Millisecond,
		120 * time.Millisecond,
		150 * time.Millisecond,
		180 * time.Millisecond,
		210 * time.Millisecond,
		250 * time.Millisecond,
	}
	var wg sync.WaitGroup
	for range 4 {
		for _, d := range delays {
			wg.Add(1)
			go func(d time.Duration) {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), d)
				defer cancel()
				c, err := srv.dial(ctx)
				if err == nil && c != nil {
					_ = c.Close()
				}
			}(d)
		}
	}
	wg.Wait()
	waitZeroOrTarget(t, "握手取消后服务端连接数", activeConns, 0, 10*time.Second)
	if got := rstCount.Load(); got != 0 {
		t.Fatalf("SSH 握手期间取消建连应通过可靠 TCP FIN + 排空关闭，不应触发 TCP RST（实际检测到 %d 次 RST）", got)
	}

	// 确定性复现：客户端在握手等待期间取消（10ms），服务端 40ms 后向客户端写入延迟回包再关闭。
	// 若 ssh.NewClientConn 失败返回前直接关闭了底层 fd（未经过 CloseWrite + 排空），内核必在收到延迟回包后回发 TCP RST。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srvErrCh := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			srvErrCh <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		// 先读客户端发来的 SSH 版本串
		buf := make([]byte, 256)
		if _, err := conn.Read(buf); err != nil {
			srvErrCh <- fmt.Errorf("读取客户端 banner 失败：%w", err)
			return
		}
		// 等客户端因 ctx 取消而中断握手后，模拟高延迟链路上服务端仍在途的响应数据
		time.Sleep(50 * time.Millisecond)
		payload := append([]byte("SSH-2.0-DelayedTest\r\n"), make([]byte, 8<<10)...)
		for range 4 {
			if _, err := conn.Write(payload); err != nil {
				srvErrCh <- fmt.Errorf("服务端写入延迟握手回包收到错误（疑似客户端提前关 fd 触发 RST）：%w", err)
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		// 验证对端发来的是干净 TCP FIN（EOF）而非 RST
		rest, err := io.ReadAll(conn)
		if err != nil {
			srvErrCh <- fmt.Errorf("服务端等待客户端 FIN 时收到错误（疑似 RST）：%w（extra=%dB）", err, len(rest))
			return
		}
		srvErrCh <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	addr := ln.Addr().(*net.TCPAddr)
	_, err = DialContext(ctx, Options{
		Host:     "127.0.0.1",
		Port:     addr.Port,
		User:     "root",
		Auth:     "password",
		Password: func() (string, error) { return "p", nil },
		HostKey:  ssh.FingerprintSHA256(srv.key),
		Timeout:  5 * time.Second,
	})
	if err == nil {
		t.Fatal("延迟握手取消应返回错误")
	}
	if serr := <-srvErrCh; serr != nil {
		t.Fatal(serr)
	}
}

func TestUploadConnectionErrorDistinguishesPipeAbort(t *testing.T) {
	err := fmt.Errorf("failed to send packet: %w", ErrCanceled)
	if got := uploadConnectionError(err, nil, true); !ConnLost(got) || errors.Is(got, ErrCanceled) {
		t.Fatalf("关闭传输应为断线 %v", got)
	}
	for _, got := range []error{uploadConnectionError(err, context.Canceled, true), uploadConnectionError(err, nil, false)} {
		if !errors.Is(got, ErrCanceled) || ConnLost(got) {
			t.Fatalf("用户取消不应触发重连 %v", got)
		}
	}
	if got := uploadConnectionError(os.ErrPermission, nil, true); !errors.Is(got, os.ErrPermission) || ConnLost(got) {
		t.Fatal(got)
	}
}
