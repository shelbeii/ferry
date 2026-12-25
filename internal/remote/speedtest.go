package remote

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"

	"github.com/captain/ferry/internal/safe"
)

// SpeedTestOptions 网络测速参数。
type SpeedTestOptions struct {
	// Streams 多路并行上传测试的目标路数（<= 1 时默认使用 6 路对比单路）。
	Streams int
	// PhaseDuration 单项吞吐测试的采样时长（<= 0 时默认 1.6s）。
	PhaseDuration time.Duration
	// RTTProbes SSH 往返延迟采样次数（<= 0 时默认 5 次）。
	RTTProbes int
	// Dial 建立临时测试连接（测完立即 Close 发送可靠 TCP FIN 干净退出远端 sshd，不污染共享主连接）；为空时回退复用 primary。
	Dial func(ctx context.Context) (*Client, error)
	// UploadSinkPath 远端无落盘写入目标，默认 "/dev/null"（测试可替换为临时文件）。
	UploadSinkPath string
	// DownloadSourcePath 远端无落盘读取源，默认 "/dev/urandom"（测试可替换为临时文件）。
	DownloadSourcePath string
	// OnPhase 阶段推进回调：(说明文字, 已完成阶段数, 总阶段数)。
	OnPhase func(stage string, step, total int)
}

// SpeedTestMetrics 底层测速原始指标。
type SpeedTestMetrics struct {
	RTTMin          time.Duration
	RTTAvg          time.Duration
	RTTMax          time.Duration
	Jitter          time.Duration
	UploadSingleBps int64
	UploadMultiBps  int64
	Streams         int
	DownloadBps     int64
	Duration        time.Duration
}

const (
	defaultSpeedStreams   = 6
	maxSpeedStreams       = 32
	defaultPhaseDuration  = 1600 * time.Millisecond
	defaultRTTProbes      = 5
	initialSpeedPktSize   = 16 << 10
	speedDialStraggleWait = 3 * time.Second
)

var speedRTTProbeTimeout = 5 * time.Second

// RunSpeedTest 依次测量本机到服务器的 SSH 往返延迟/抖动、单路上传、多路并行上传与下载吞吐（全程无磁盘落盘）。
func RunSpeedTest(ctx context.Context, primary *Client, opts SpeedTestOptions) (*SpeedTestMetrics, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if primary == nil {
		return nil, errors.New("未提供可用的服务器连接")
	}
	if ctx.Err() != nil {
		return nil, ErrCanceled
	}

	streams := opts.Streams
	if streams <= 1 {
		streams = defaultSpeedStreams
	}
	if streams > maxSpeedStreams {
		streams = maxSpeedStreams
	}
	phaseDur := opts.PhaseDuration
	if phaseDur <= 0 {
		phaseDur = defaultPhaseDuration
	}
	probes := opts.RTTProbes
	if probes <= 0 {
		probes = defaultRTTProbes
	}
	sinkPath := opts.UploadSinkPath
	if sinkPath == "" {
		sinkPath = "/dev/null"
	}
	srcPath := opts.DownloadSourcePath
	if srcPath == "" {
		srcPath = "/dev/urandom"
	}
	notify := func(stage string, step int) {
		if opts.OnPhase != nil && ctx.Err() == nil {
			opts.OnPhase(stage, step, 4)
		}
	}

	started := time.Now()
	out := &SpeedTestMetrics{Streams: streams}

	// 准备一段不可压缩的高熵随机块，避免企业 SSL-VPN 对全零字节压缩导致虚高。
	payload := make([]byte, sftpPacketSize)
	_, _ = rand.Read(payload)

	// 1. 测量 SSH 往返延迟与抖动
	notify("测量 SSH 往返延迟与抖动…", 0)
	rMin, rAvg, rMax, jitter, err := measureSSHLatency(ctx, primary, probes)
	if err != nil {
		return nil, err
	}
	out.RTTMin, out.RTTAvg, out.RTTMax, out.Jitter = rMin, rAvg, rMax, jitter

	// 提供 Dial 时预建 1 条可复用测速连接，跨「单路上传 → 多路上传首流 → 下载」三阶段复用，
	// 减少 2 次冗余 SSH 握手，同时结束时统一经可靠 TCP FIN 关闭（零 RST、不污染共享主连接）。
	var baseConn *Client
	var closeBaseOnce sync.Once
	closeBase := func() {
		closeBaseOnce.Do(func() {
			if baseConn != nil {
				_ = baseConn.Close()
			}
		})
	}
	if opts.Dial != nil {
		c, derr := opts.Dial(ctx)
		if derr != nil {
			if ctx.Err() != nil {
				return nil, ErrCanceled
			}
			return nil, derr
		}
		baseConn = c
		defer closeBase()
		stopBase := context.AfterFunc(ctx, closeBase)
		defer stopBase()
	}

	// 2. 测量单路上传吞吐
	notify("测试单路上传速度…", 1)
	var singleBps int64
	if baseConn != nil {
		singleBps, _, err = measureUploadBandwidthWith(ctx, primary, nil, []*Client{baseConn}, true, 1, sinkPath, payload, phaseDur)
	} else {
		singleBps, _, err = measureUploadBandwidth(ctx, primary, opts.Dial, 1, sinkPath, payload, phaseDur)
	}
	if err != nil {
		return nil, err
	}
	out.UploadSingleBps = singleBps

	// 3. 测量多路并行上传吞吐
	notify(fmt.Sprintf("测试 %d 路并行上传速度…", streams), 2)
	if opts.Dial == nil {
		// 未提供 Dial 时无法建立多条独立 TCP 连接，沿用单路实测值并标记实际路数为 1
		out.UploadMultiBps = singleBps
		out.Streams = 1
	} else {
		var existing []*Client
		if baseConn != nil && baseConn.Alive() {
			existing = []*Client{baseConn}
		}
		multiBps, usedStreams, err := measureUploadBandwidthWith(ctx, primary, opts.Dial, existing, len(existing) > 0, streams, sinkPath, payload, phaseDur)
		if err != nil {
			return nil, err
		}
		out.UploadMultiBps = multiBps
		out.Streams = usedStreams
	}

	// 4. 测量下载吞吐
	notify("测试下载速度…", 3)
	var downBps int64
	if baseConn != nil && baseConn.Alive() {
		downBps, err = measureDownloadBandwidthWith(ctx, baseConn, true, srcPath, phaseDur)
	} else {
		downBps, err = measureDownloadBandwidth(ctx, primary, opts.Dial, srcPath, phaseDur)
	}
	if err != nil {
		return nil, err
	}
	out.DownloadBps = downBps
	out.Duration = time.Since(started)
	notify("测速完成", 4)
	return out, nil
}

func measureSSHLatency(ctx context.Context, c *Client, count int) (minD, avgD, maxD, jitterD time.Duration, err error) {
	send := c.probeSend
	if send == nil {
		if c.ssh == nil {
			return 0, 0, 0, 0, errors.New("SSH 连接未就绪")
		}
		send = func() error {
			_, _, err := c.ssh.SendRequest("keepalive@openssh.com", true, nil)
			return err
		}
	}

	samples := make([]time.Duration, 0, count)
	for range count {
		if ctx.Err() != nil {
			return 0, 0, 0, 0, ErrCanceled
		}
		rxBefore := c.rxAt.Load()
		pctx, cancel := context.WithTimeout(ctx, speedRTTProbeTimeout)
		done := make(chan error, 1)
		t0 := time.Now()
		safe.Go("SSH 延迟采样", func() {
			done <- send()
		})
		var perr error
		select {
		case perr = <-done:
		case <-pctx.Done():
			cancel()
			if ctx.Err() != nil {
				return 0, 0, 0, 0, ErrCanceled
			}
			// 探测窗内零入站字节说明底层 SSH 链路已黑洞半开：主动释放死连接并触发上层无感重连。
			if c.rxAt.Load() == rxBefore {
				c.Abort()
				return 0, 0, 0, 0, fmt.Errorf("测量 SSH 延迟超时（连接无响应）：%w", net.ErrClosed)
			}
			return 0, 0, 0, 0, errors.New("测量 SSH 延迟超时")
		}
		cancel()
		if perr != nil {
			if ctx.Err() != nil {
				return 0, 0, 0, 0, ErrCanceled
			}
			return 0, 0, 0, 0, fmt.Errorf("测量 SSH 延迟失败：%w", perr)
		}
		d := time.Since(t0)
		samples = append(samples, d)
	}
	c.markOK()

	var sum time.Duration
	minD = samples[0]
	maxD = samples[0]
	var jitterSum time.Duration
	for i, d := range samples {
		sum += d
		if d < minD {
			minD = d
		}
		if d > maxD {
			maxD = d
		}
		if i > 0 {
			diff := d - samples[i-1]
			if diff < 0 {
				diff = -diff
			}
			jitterSum += diff
		}
	}
	avgD = sum / time.Duration(len(samples))
	if len(samples) > 1 {
		jitterD = jitterSum / time.Duration(len(samples)-1)
	}
	c.rtt.Store(int64(minD))
	c.rttAt.Store(time.Now().UnixNano())
	return minD, avgD, maxD, jitterD, nil
}

// dialSpeedClients 并行建立最多 want 条临时测速连接；至少成功 1 条即可开始测试（兼容服务器 MaxStartups 限制）。
// 当已有可用连接（含复用连接）后，对同波次中个别掉包慢连施加短尾截止（3s），避免单个 SYN 丢包拖慢整场测速 15s。
func dialSpeedClients(ctx context.Context, primary *Client, dial func(context.Context) (*Client, error), want int) (clients []*Client, cleanup func(), err error) {
	return dialSpeedClientsWith(ctx, primary, dial, nil, false, want)
}

func dialSpeedClientsWith(ctx context.Context, primary *Client, dial func(context.Context) (*Client, error), existing []*Client, keepExisting bool, want int) (clients []*Client, cleanup func(), err error) {
	if dial == nil && len(existing) == 0 {
		return []*Client{primary}, func() { primary.AbortSFTP() }, nil
	}
	clients = append(clients, existing...)
	need := want - len(clients)
	var extra []*Client
	if need > 0 && dial != nil {
		var (
			mu      sync.Mutex
			firstEr error
		)
		// 分小波并发握手，避免瞬间打满 sshd MaxStartups
		for start := 0; start < need; start += 6 {
			if ctx.Err() != nil {
				for _, c := range extra {
					_ = c.Close()
				}
				return nil, nil, ErrCanceled
			}
			waveCtx, waveCancel := context.WithCancel(ctx)
			var straggleOnce sync.Once
			var straggleTimer *time.Timer
			armStraggle := func() {
				straggleOnce.Do(func() {
					straggleTimer = time.AfterFunc(speedDialStraggleWait, waveCancel)
				})
			}
			if len(clients)+len(extra) > 0 {
				armStraggle()
			}
			batch := min(6, need-start)
			var wg sync.WaitGroup
			for range batch {
				wg.Add(1)
				safe.Go("建立测速连接", func() {
					defer wg.Done()
					c, derr := dial(waveCtx)
					if derr != nil {
						mu.Lock()
						if firstEr == nil {
							firstEr = derr
						}
						mu.Unlock()
						return
					}
					if ctx.Err() != nil {
						_ = c.Close()
						return
					}
					mu.Lock()
					extra = append(extra, c)
					mu.Unlock()
					armStraggle()
				})
			}
			wg.Wait()
			if straggleTimer != nil {
				straggleTimer.Stop()
			}
			waveCancel()
			if len(clients)+len(extra) == 0 && firstEr != nil {
				break
			}
		}
		if ctx.Err() != nil {
			for _, c := range extra {
				_ = c.Close()
			}
			return nil, nil, ErrCanceled
		}
		clients = append(clients, extra...)
		if len(clients) == 0 {
			if firstEr != nil {
				return nil, nil, firstEr
			}
			return nil, nil, errors.New("无法建立测速连接")
		}
	}
	var once sync.Once
	closeAll := func() {
		once.Do(func() {
			// 复用的连接只中止其 SFTP 子通道（保留底层 SSH 供下一阶段复用），
			// 新增临时连接使用优雅 Close（先本地切断 SFTP 管道立即解除阻塞，再经 TCP FIN 可靠通知远端退出），
			// 避免 SetLinger(0) 发送不可靠 RST 在 VPN/防火墙或 Linux RFC 5961 下残留远端 sshd/sftp-server 僵尸会话。
			if keepExisting {
				for _, c := range existing {
					c.AbortSFTP()
				}
				for _, c := range extra {
					_ = c.Close()
				}
				return
			}
			for _, c := range clients {
				_ = c.Close()
			}
		})
	}
	return clients, closeAll, nil
}

func measureUploadBandwidth(ctx context.Context, primary *Client, dial func(context.Context) (*Client, error), streams int, sinkPath string, payload []byte, dur time.Duration) (bps int64, used int, err error) {
	return measureUploadBandwidthWith(ctx, primary, dial, nil, false, streams, sinkPath, payload, dur)
}

func measureUploadBandwidthWith(ctx context.Context, primary *Client, dial func(context.Context) (*Client, error), existing []*Client, keepExisting bool, streams int, sinkPath string, payload []byte, dur time.Duration) (bps int64, used int, err error) {
	clients, abortAll, err := dialSpeedClientsWith(ctx, primary, dial, existing, keepExisting, streams)
	if err != nil {
		return 0, 0, err
	}
	defer abortAll()
	stopWatch := context.AfterFunc(ctx, abortAll)
	defer stopWatch()

	// 先在所有连接上打开远端句柄，将 SSH/SFTP 建连与 OpenFile 往返排除在吞吐计时之外。
	handles := make([]*sftp.File, 0, len(clients))
	activeClients := make([]*Client, 0, len(clients))
	var openMu sync.Mutex
	var openWG sync.WaitGroup
	var openErr error
	for _, cl := range clients {
		openWG.Add(1)
		go func(c *Client) {
			defer openWG.Done()
			s, serr := c.sftpClientContext(ctx)
			if serr != nil {
				openMu.Lock()
				if openErr == nil {
					openErr = serr
				}
				openMu.Unlock()
				return
			}
			f, ferr := s.OpenFile(sinkPath, os.O_WRONLY)
			if ferr != nil {
				openMu.Lock()
				if openErr == nil {
					openErr = ferr
				}
				openMu.Unlock()
				return
			}
			openMu.Lock()
			handles = append(handles, f)
			activeClients = append(activeClients, c)
			openMu.Unlock()
		}(cl)
	}
	openWG.Wait()
	if ctx.Err() != nil {
		return 0, 0, ErrCanceled
	}
	if len(handles) == 0 {
		return 0, 0, fmt.Errorf("打开远端测速通道失败：%w", openErr)
	}

	used = len(handles)
	maxSlots := 16
	if used > 1 {
		maxSlots = connInFlightSlots(used, defaultTotalInFlight)
	}

	var (
		totalAcked atomic.Int64
		stopSend   atomic.Bool
		sendErrMu  sync.Mutex
		sendErr    error
		wg         sync.WaitGroup
	)
	startAt := time.Now()

	for idx, fh := range handles {
		h := fh
		_ = activeClients[idx]
		var connAcked atomic.Int64
		var spawned atomic.Int32

		var launchSlot func(slotIdx int32)
		launchSlot = func(slotIdx int32) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				pktCount := 0
				for !stopSend.Load() && ctx.Err() == nil {
					sz := len(payload)
					if slotIdx <= 2 && pktCount < 2 && sz > initialSpeedPktSize {
						sz = initialSpeedPktSize
					}
					pktCount++
					n, werr := h.WriteAt(payload[:sz], 0)
					if stopSend.Load() || ctx.Err() != nil {
						return
					}
					if werr != nil {
						sendErrMu.Lock()
						if sendErr == nil {
							sendErr = werr
						}
						sendErrMu.Unlock()
						return
					}
					acked := connAcked.Add(int64(n))
					totalAcked.Add(int64(n))

					// 按已确认吞吐渐进扩充窗口槽位，兼顾极慢链路（几十 KB/s）与高速链路（数百 MB/s）
					cur := spawned.Load()
					if int(cur) < maxSlots && acked >= int64(cur)*int64(initialSpeedPktSize) {
						if spawned.CompareAndSwap(cur, cur+1) {
							launchSlot(cur + 1)
						}
					}
				}
			}()
		}

		initSlots := min(2, maxSlots)
		spawned.Store(int32(initSlots))
		for s := 1; s <= initSlots; s++ {
			launchSlot(int32(s))
		}
	}

	waitPhaseWindow(ctx, dur, &totalAcked)
	elapsed := time.Since(startAt)
	acked := totalAcked.Load()
	stopSend.Store(true)
	abortAll()
	wg.Wait()

	if ctx.Err() != nil {
		return 0, 0, ErrCanceled
	}
	if acked == 0 {
		sendErrMu.Lock()
		err = sendErr
		sendErrMu.Unlock()
		if err != nil {
			return 0, 0, fmt.Errorf("上传测速失败：%w", err)
		}
		return 0, used, nil
	}
	if elapsed <= 0 {
		elapsed = time.Millisecond
	}
	return int64(float64(acked) / elapsed.Seconds()), used, nil
}

func measureDownloadBandwidth(ctx context.Context, primary *Client, dial func(context.Context) (*Client, error), srcPath string, dur time.Duration) (int64, error) {
	clients, abortAll, err := dialSpeedClients(ctx, primary, dial, 1)
	if err != nil {
		return 0, err
	}
	defer abortAll()
	stopWatch := context.AfterFunc(ctx, abortAll)
	defer stopWatch()

	return measureDownloadOnClient(ctx, clients[0], abortAll, srcPath, dur)
}

func measureDownloadBandwidthWith(ctx context.Context, c *Client, keepConn bool, srcPath string, dur time.Duration) (int64, error) {
	var once sync.Once
	abortAll := func() {
		once.Do(func() {
			if keepConn {
				c.AbortSFTP()
			} else {
				_ = c.Close()
			}
		})
	}
	defer abortAll()
	stopWatch := context.AfterFunc(ctx, abortAll)
	defer stopWatch()
	return measureDownloadOnClient(ctx, c, abortAll, srcPath, dur)
}

func measureDownloadOnClient(ctx context.Context, c *Client, abortAll func(), srcPath string, dur time.Duration) (int64, error) {
	s, err := c.sftpClientContext(ctx)
	if err == nil {
		if f, ferr := s.OpenFile(srcPath, os.O_RDONLY); ferr == nil {
			return measureSFTPRead(ctx, f, abortAll, dur)
		}
	}
	if ctx.Err() != nil {
		return 0, ErrCanceled
	}
	// 兜底：极少数受限容器无法经 SFTP 打开 /dev/urandom 时，回退到 SSH 标准输出流读取
	return measurePipeRead(ctx, c, abortAll, dur)
}

func measureSFTPRead(ctx context.Context, f *sftp.File, abortAll func(), dur time.Duration) (int64, error) {
	const maxSlots = 16
	var (
		totalRead atomic.Int64
		stopRead  atomic.Bool
		readErrMu sync.Mutex
		readErr   error
		spawned   atomic.Int32
		wg        sync.WaitGroup
	)
	startAt := time.Now()

	var launchSlot func(slotIdx int32)
	launchSlot = func(slotIdx int32) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, sftpPacketSize)
			pktCount := 0
			for !stopRead.Load() && ctx.Err() == nil {
				sz := len(buf)
				if slotIdx <= 2 && pktCount < 2 && sz > initialSpeedPktSize {
					sz = initialSpeedPktSize
				}
				pktCount++
				n, rerr := f.ReadAt(buf[:sz], 0)
				if n > 0 {
					rcvd := totalRead.Add(int64(n))
					cur := spawned.Load()
					if int(cur) < maxSlots && rcvd >= int64(cur)*int64(initialSpeedPktSize) {
						if spawned.CompareAndSwap(cur, cur+1) {
							launchSlot(cur + 1)
						}
					}
				}
				if stopRead.Load() || ctx.Err() != nil {
					return
				}
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					readErrMu.Lock()
					if readErr == nil {
						readErr = rerr
					}
					readErrMu.Unlock()
					return
				}
			}
		}()
	}

	spawned.Store(2)
	launchSlot(1)
	launchSlot(2)

	waitPhaseWindow(ctx, dur, &totalRead)
	elapsed := time.Since(startAt)
	rcvd := totalRead.Load()
	stopRead.Store(true)
	abortAll()
	wg.Wait()

	if ctx.Err() != nil {
		return 0, ErrCanceled
	}
	if rcvd == 0 {
		readErrMu.Lock()
		err := readErr
		readErrMu.Unlock()
		if err != nil {
			return 0, fmt.Errorf("下载测速失败：%w", err)
		}
		return 0, nil
	}
	if elapsed <= 0 {
		elapsed = time.Millisecond
	}
	return int64(float64(rcvd) / elapsed.Seconds()), nil
}

func measurePipeRead(ctx context.Context, c *Client, abortAll func(), dur time.Duration) (int64, error) {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p, err := c.StartPipeContext(pctx, "dd if=/dev/urandom bs=32768 2>/dev/null || dd if=/dev/zero bs=32768 2>/dev/null")
	if err != nil {
		if ctx.Err() != nil {
			return 0, ErrCanceled
		}
		return 0, fmt.Errorf("启动下载测速流失败：%w", err)
	}
	var totalRead atomic.Int64
	startAt := time.Now()
	done := make(chan error, 1)
	safe.Go("读取下载测速流", func() {
		buf := make([]byte, 32<<10)
		for {
			n, rerr := p.Out.Read(buf)
			if n > 0 {
				totalRead.Add(int64(n))
			}
			if rerr != nil {
				done <- rerr
				return
			}
		}
	})

	waitPhaseWindow(ctx, dur, &totalRead)
	elapsed := time.Since(startAt)
	rcvd := totalRead.Load()
	cancel()
	_ = p.Close()
	abortAll()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
	}
	if ctx.Err() != nil {
		return 0, ErrCanceled
	}
	if elapsed <= 0 {
		elapsed = time.Millisecond
	}
	return int64(float64(rcvd) / elapsed.Seconds()), nil
}

// waitPhaseWindow 等待采样时长结束；若极慢链路上首个包尚未确认，最多顺延一倍时长（上限 3 秒）等待首包到达。
func waitPhaseWindow(ctx context.Context, dur time.Duration, counter *atomic.Int64) {
	timer := time.NewTimer(dur)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	if counter.Load() > 0 {
		return
	}
	extra := min(dur, 1500*time.Millisecond)
	deadline := time.Now().Add(extra)
	tk := time.NewTicker(25 * time.Millisecond)
	defer tk.Stop()
	for time.Now().Before(deadline) {
		if counter.Load() > 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
	}
}
