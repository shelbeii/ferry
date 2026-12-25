package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"

	"github.com/captain/ferry/internal/safe"
)

// UploadItem 一个要上传的文件。
type UploadItem struct {
	Local  string
	Remote string
	Mode   os.FileMode
	Size   int64
}

// 切片大小与单包写入大小：
//   - writeSize 对齐 SFTP 单包上限（32,640 字节，贴合 SSH 32 KB 通道包），走 pkg/sftp 单包直发快路径，
//     避免外层并发 + pkg/sftp 内层 writeAtConcurrent 双层嵌套产生大量短命协程与乱序卡顿；
//   - 切片之间不再硬排空（无 cwg.Wait 屏障），仅在切片内全部包 ACK 后异步记录断点，消除锯齿抖动；
//   - 大文件尾段自动缩小为 512 KB 切片，消除最后几片被慢连接拖尾。
const (
	chunkSize      = 4 << 20
	smallChunkSize = 1 << 20
	smallChunkMax  = 16 << 20
	tailChunkSize  = 512 << 10
	writeSize      = sftpPacketSize
)

// chunkSizeFor 按文件大小选切片粒度：中等文件（如压缩后的 agent）用 1 MB 切片，
// 既能充分吃满多条并行连接，也能在慢速网络中断时按 1 MB 细粒度续传。
func chunkSizeFor(size int64) int64 {
	if size > 0 && size <= smallChunkMax {
		return smallChunkSize
	}
	return chunkSize
}

// writeAhead 单条连接同时在路上的最大写入包数（32 × 32,640 B ≈ 1 MB，严格低于 OpenSSH / x/crypto/ssh
// 的 2 MB 通道窗口，避免频繁顶死 remoteWin 停顿）。变量：手动测量时可改成 1 对比。
var writeAhead = 32

const (
	minConnInFlight      = 8       // 多路场景下单条连接至少保留 8 个在途包（~256 KB）
	defaultTotalInFlight = 4 << 20 // 跨所有连接共享的总在途字节预算上限（避免 12 路 × 2 MB = 24 MB 引发 VPN 队列膨胀震荡）
)

// connInFlightSlots 计算多路并发下单条连接的滑动窗口槽位数。
func connInFlightSlots(streams, totalBudget int) int {
	maxSlots := writeAhead
	if maxSlots < 1 {
		maxSlots = 1
	}
	if streams <= 1 {
		return maxSlots
	}
	if totalBudget <= 0 {
		totalBudget = defaultTotalInFlight
	}
	slots := totalBudget / (streams * writeSize)
	minSlots := min(minConnInFlight, maxSlots)
	if slots < minSlots {
		slots = minSlots
	}
	if slots > maxSlots {
		slots = maxSlots
	}
	return slots
}

// 后台异步建连与自适应扩路参数（包内变量便于单元测试缩短观察窗口）。
var (
	dialWaveSize      = 2                       // 每波并行握手条数（兼顾建连速度与 sshd MaxStartups）
	dialRampWindow    = 1500 * time.Millisecond // 测速观察窗口
	dialMinGainRatio  = 1.08                    // 扩路后总吞吐增幅不足 8% 判定链路已饱和或拥塞，停止继续扩路
	dialMinRemainTime = 3 * time.Second         // 按当前速率预计剩余耗时不足此值时不再新建连接
	dialMinRemainSize = int64(4 << 20)          // 第 1 波之后，未分发字节不足 4 MB 时不再继续扩路
)

// stallTimeout 一条连接在有在途写入时超过这么久没收到任何 ACK：判定连接卡死并关闭它。
var stallTimeout = 90 * time.Second

// 端到端测试用：传到这么多字节时断开主连接一次（FERRY_TEST_DROP_UPLOAD_AFTER），看能不能重新连接后接着传
var (
	testDropAfter, _ = strconv.ParseInt(os.Getenv("FERRY_TEST_DROP_UPLOAD_AFTER"), 10, 64)
	testDropped      atomic.Bool
)

// ErrStalled 上传卡住了。
var ErrStalled = errors.New("上传卡住了：长时间没有进展")

// UploadOptions 并行上传的高级选项：支持主连接 0 等待开传、已有额外连接复用、后台异步分波加路与吞吐自适应止步。
type UploadOptions struct {
	// Extra 已经建立好的额外连接，立即投入传输。
	Extra []*Client
	// MaxStreams 期望的最大总连接数（含 primary）；大于 1+len(Extra) 且提供 DialExtra 时在后台异步补充。
	MaxStreams int
	// DialExtra 后台异步建立一条额外连接；ctx 在上传结束、失败或取消时会立即取消。
	DialExtra func(ctx context.Context) (*Client, error)
	// OnExtraDone 上传结束时处置每条额外连接（包括 Extra 与新建立的）；为空时默认直接 Close。
	OnExtraDone func(c *Client, healthy bool)
	// OnStreamAdded 每加入一条额外连接时的回调（参数为当前活跃连接总数）。
	OnStreamAdded func(totalStreams int)
	// OnDialWarn 后台额外建连失败时的提示回调。
	OnDialWarn func(err error, activeStreams int)
	// TotalInFlight 跨所有连接共享的总在途字节预算；<= 0 使用默认值（4 MB）。
	TotalInFlight int
}

// UploadState 一组文件的上传进度：哪些片已经写完。连接断了重新连上后，用同一个 UploadState 再调用 UploadParallel，
// 只传还没写完的片。
type UploadState struct {
	mu      sync.Mutex
	created map[int]bool            // 远程的 .part 已建好
	renamed map[int]bool            // 已经传完、改好名
	done    map[int]map[int64]int64 // 文件 → 写完的片：起点 → 长度
	bytes   int64
}

// Done 已经写完的字节数。
func (st *UploadState) Done() int64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.bytes
}

func (st *UploadState) init() {
	if st.created == nil {
		st.created, st.renamed, st.done = map[int]bool{}, map[int]bool{}, map[int]map[int64]int64{}
	}
}

func (st *UploadState) finished(item int, off int64) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	_, ok := st.done[item][off]
	return ok
}

func (st *UploadState) mark(item int, off, n int64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.done[item] == nil {
		st.done[item] = map[int64]int64{}
	}
	if _, ok := st.done[item][off]; !ok {
		st.done[item][off] = n
		st.bytes += n
	}
}

// reset 远程的 .part 没了（或长度不对）：这个文件从头传。
func (st *UploadState) reset(item int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, n := range st.done[item] {
		st.bytes -= n
	}
	delete(st.done, item)
	delete(st.created, item)
}

// 连接关闭会用 ErrCanceled 唤醒管道。若上传本身仍在运行，需保留断线续传语义。
func uploadConnectionError(err, ctxErr error, dead bool) error {
	if dead && ctxErr == nil && errors.Is(err, ErrCanceled) {
		return fmt.Errorf("%v：%w", err, net.ErrClosed)
	}
	return err
}

// ConnLost 错误是连接断了、卡住了（重新连接后可以接着传），而不是没权限、磁盘满这类换个连接也没用的问题。
func ConnLost(err error) bool {
	if err == nil || errors.Is(err, ErrCanceled) {
		return false
	}
	if errors.Is(err, ErrStalled) || errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"connection lost", "connection reset", "broken pipe", "closed network connection", "timed out", "timeout", "eof", "连接已断开", "连接中断"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

type uploadTask struct {
	item   int
	offset int64
	length int64
}

// sliceTasks 将所有待传文件切成确定性切片列表（大文件尾段自动缩小为 512 KB 减少慢连接拖尾），跳过已完成切片。
func sliceTasks(items []UploadItem, st *UploadState) []uploadTask {
	var tasks []uploadTask
	for i, it := range items {
		if it.Size <= 0 {
			continue
		}
		cs := chunkSizeFor(it.Size)
		tailWindow := int64(0)
		if it.Size > 4<<20 {
			tailWindow = min(it.Size/5, 16<<20)
		}
		for off := int64(0); off < it.Size; {
			step := cs
			if tailWindow > 0 && it.Size-off <= tailWindow && step > tailChunkSize {
				step = tailChunkSize
			}
			n := min(step, it.Size-off)
			if st == nil || !st.finished(i, off) {
				tasks = append(tasks, uploadTask{item: i, offset: off, length: n})
			}
			off += n
		}
	}
	return tasks
}

// chunkQueue 线程安全的动态切片队列：
// - 空闲连接在 pending 为空但仍有 inProgress 切片时等待，若某条额外连接中途断线重放切片可立即接手；
// - 所有切片完成（pending==0 && inProgress==0）或中止时关闭 finished 并广播唤醒全部等待连接退出。
type chunkQueue struct {
	mu           sync.Mutex
	cond         *sync.Cond
	pending      []uploadTask
	pendingBytes int64
	inProgress   int
	closed       bool
	finished     chan struct{}
	finishOnce   sync.Once
}

func newChunkQueue(tasks []uploadTask) *chunkQueue {
	q := &chunkQueue{
		pending:  append([]uploadTask(nil), tasks...),
		finished: make(chan struct{}),
	}
	for _, t := range tasks {
		q.pendingBytes += t.length
	}
	q.cond = sync.NewCond(&q.mu)
	if len(tasks) == 0 {
		q.finishOnce.Do(func() { close(q.finished) })
	}
	return q
}

func (q *chunkQueue) markFinished() {
	q.finishOnce.Do(func() { close(q.finished) })
}

func (q *chunkQueue) pop(stop func() bool) (uploadTask, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if q.closed || (stop != nil && stop()) {
			return uploadTask{}, false
		}
		if len(q.pending) > 0 {
			t := q.pending[0]
			q.pending = q.pending[1:]
			q.pendingBytes -= t.length
			q.inProgress++
			return t, true
		}
		if q.inProgress == 0 {
			q.markFinished()
			return uploadTask{}, false
		}
		q.cond.Wait()
	}
}

func (q *chunkQueue) complete() {
	q.mu.Lock()
	q.inProgress--
	if q.inProgress <= 0 && len(q.pending) == 0 {
		q.markFinished()
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

func (q *chunkQueue) requeue(tasks []uploadTask) {
	if len(tasks) == 0 {
		return
	}
	q.mu.Lock()
	q.inProgress -= len(tasks)
	if q.inProgress < 0 {
		q.inProgress = 0
	}
	if !q.closed {
		// 插到队首：优先补完已经开始过的片，降低尾部延迟
		q.pending = append(append([]uploadTask(nil), tasks...), q.pending...)
		for _, t := range tasks {
			q.pendingBytes += t.length
		}
	}
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *chunkQueue) stats() (chunks int, bytes int64, active bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending), q.pendingBytes, !q.closed && (len(q.pending) > 0 || q.inProgress > 0)
}

func (q *chunkQueue) broadcast() {
	q.mu.Lock()
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *chunkQueue) abort() {
	q.mu.Lock()
	q.closed = true
	q.markFinished()
	q.cond.Broadcast()
	q.mu.Unlock()
}

// chunkTracker 跟踪单个切片的异步落盘进度：全部子包 ACK 后标记 UploadState 并释放队列计数。
type chunkTracker struct {
	task      uploadTask
	rem       atomic.Int32
	wrote     atomic.Int64
	failed    atomic.Bool
	completed atomic.Bool
}

// UploadParallel 把文件切片后用多条连接并行写入同一个远程文件的不同位置。
// 有的网络（如 VPN）对单条 TCP 连接限速，多条连接能成倍提速。
// primary 负责创建临时文件与最后改名；extra 是额外的连接（可以为空）。progress 报告累计上传的字节数。
// 写入目标是 <Remote>.part，全部完成后改名；完整性由服务器端的 sha256 校验保证。
// st 不为空时记下写完的片：连接断了（ConnLost）时 .part 留着，重新连接后用同一个 st 再调用，只传剩下的。
func UploadParallel(ctx context.Context, primary *Client, extra []*Client, items []UploadItem, st *UploadState, progress func(done int64, label string)) error {
	return UploadParallelWithOptions(ctx, primary, UploadOptions{
		Extra:      extra,
		MaxStreams: 1 + len(extra),
		OnExtraDone: func(*Client, bool) {
			// UploadParallel 旧语义：由调用方自己管理传入 extra 的生命周期（不替调用方 Close）。
		},
	}, items, st, progress)
}

// UploadParallelWithOptions 使用连续滑动窗口流水线与可选的后台动态加路执行并行上传。
func UploadParallelWithOptions(ctx context.Context, primary *Client, opts UploadOptions, items []UploadItem, st *UploadState, progress func(done int64, label string)) error {
	// 跟踪本次上传涉及的额外连接及其健康状态，全部退出后统一交回 OnExtraDone（或关闭）
	type trackedExtra struct {
		c         *Client
		unhealthy atomic.Bool
	}
	var (
		extraMu       sync.Mutex
		extras        []*trackedExtra
		abortedExtras bool
	)
	registerExtra := func(c *Client) *trackedExtra {
		extraMu.Lock()
		if abortedExtras {
			extraMu.Unlock()
			if opts.OnExtraDone != nil {
				opts.OnExtraDone(c, false)
			} else {
				c.Close()
			}
			return nil
		}
		te := &trackedExtra{c: c}
		extras = append(extras, te)
		extraMu.Unlock()
		return te
	}
	closeAllExtras := func() {
		extraMu.Lock()
		abortedExtras = true
		list := append([]*trackedExtra(nil), extras...)
		extraMu.Unlock()
		for _, te := range list {
			te.unhealthy.Store(true)
			// 使用 Close 先本地切断 SFTP 桥接管道立即唤醒阻塞协程，再发可靠 TCP FIN 通知远端 sshd 干净退出，
			// 避免 SetLinger(0) 发送不可靠 RST 在 VPN/防火墙下残留远端僵尸 SFTP 会话。
			_ = te.c.Close()
		}
	}
	finishExtras := func() {
		extraMu.Lock()
		list := append([]*trackedExtra(nil), extras...)
		extraMu.Unlock()
		for _, te := range list {
			ok := !te.unhealthy.Load() && te.c.Alive()
			if opts.OnExtraDone != nil {
				opts.OnExtraDone(te.c, ok)
			} else {
				te.c.Close()
			}
		}
	}

	// 借入即接管，返回时取消钩子和工作协程都已退出。预检失败、无切片也要归还。
	seen := map[*Client]bool{}
	for _, c := range opts.Extra {
		if c == nil || c == primary || seen[c] {
			continue
		}
		seen[c] = true
		registerExtra(c)
	}
	borrowed := extras
	defer finishExtras()

	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ErrCanceled
	}
	if st == nil {
		st = &UploadState{}
	}
	st.mu.Lock()
	st.init()
	st.mu.Unlock()
	// 外层取消时先标记失败并关闭额外连接，再关闭主连接当前 SFTP 会话（保留底层共享 SSH 连接供后续重开 SFTP），
	// 让主连接上已阻塞的建连、预分配、在途 WriteAt 或收尾改名都能立即解阻塞退出。
	var (
		cancelMu     sync.Mutex
		onCancelFail func()
	)
	abortPrimarySFTP := func() {
		primary.AbortSFTP()
	}
	cancelDone := make(chan struct{})
	stopPrimary := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		cancelMu.Lock()
		fn := onCancelFail
		cancelMu.Unlock()
		if fn != nil {
			fn()
		}
		abortPrimarySFTP()
	})
	defer func() {
		if !stopPrimary() {
			<-cancelDone
		}
	}()
	ps, err := primary.sftpClientContext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		return err
	}

	// 1. 建好临时文件并预设长度；接着传时确认上次的还在（主连接顺手保留已打开的句柄，省去 Close + 再 Open 的 2 次 RTT）
	preopened := map[int]*sftp.File{}
	closePreopened := func() {
		for k, h := range preopened {
			h.Close()
			delete(preopened, k)
		}
	}
	defer closePreopened()
	for i, it := range items {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		st.mu.Lock()
		created, renamed := st.created[i], st.renamed[i]
		st.mu.Unlock()
		if renamed {
			continue
		}
		if created {
			if fi, err := ps.Lstat(it.Remote + ".part"); err == nil && fi.Size() == it.Size {
				continue
			} else if ctx.Err() != nil {
				return ErrCanceled
			} else if err != nil && ConnLost(err) {
				return err
			}
			st.reset(i)
		}
		f, err := ps.OpenFile(it.Remote+".part", os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			if ctx.Err() != nil {
				return ErrCanceled
			}
			return fmt.Errorf("创建远程文件 %s：%w", it.Remote, err)
		}
		if it.Size > 0 {
			if err := f.Truncate(it.Size); err != nil {
				f.Close()
				if ctx.Err() != nil {
					return ErrCanceled
				}
				return fmt.Errorf("预分配 %s：%w", it.Remote, err)
			}
		}
		if len(preopened) < 8 && it.Size > 0 {
			preopened[i] = f
		} else {
			f.Close()
		}
		st.mu.Lock()
		st.created[i] = true
		st.mu.Unlock()
	}
	// 出了换个连接也没用的错：删掉临时文件（连接断了的留着，接着传）
	cleanup := func(err error) {
		if ConnLost(err) || errors.Is(err, ErrCanceled) {
			return
		}
		for i, it := range items {
			ps.Remove(it.Remote + ".part")
			st.reset(i)
		}
	}

	// 2. 切片（已经写完的跳过）
	tasks := sliceTasks(items, st)
	locals := make([]*os.File, len(items))
	localInfos := make([]os.FileInfo, len(items))
	for i, it := range items {
		f, err := os.Open(it.Local)
		if err != nil {
			cleanup(err)
			return err
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			cleanup(err)
			return err
		}
		if !fi.Mode().IsRegular() {
			err := fmt.Errorf("本地路径 %s 不是普通文件，已中止上传", it.Local)
			cleanup(err)
			return err
		}
		if fi.Size() != it.Size {
			err := fmt.Errorf("本地文件 %s 在上传前大小发生变化（预期 %d 字节，当前 %d 字节），已中止上传", it.Local, it.Size, fi.Size())
			cleanup(err)
			return err
		}
		locals[i] = f
		localInfos[i] = fi
	}

	maxStreams := max(opts.MaxStreams, 1+len(borrowed))
	if len(tasks) > 0 && maxStreams > len(tasks) {
		maxStreams = len(tasks)
	}
	if maxStreams < 1 {
		maxStreams = 1
	}

	if len(tasks) > 0 {
		q := newChunkQueue(tasks)
		uploadCtx, cancelUpload := context.WithCancel(ctx)
		defer cancelUpload()

		var (
			done            atomic.Int64
			progressMu      sync.Mutex
			maxReported     int64
			failed          atomic.Bool
			uploadCompleted atomic.Bool
			stopRamp        atomic.Bool
			activeWorkers   atomic.Int32
			errOnce         sync.Once
			first           error
			wg              sync.WaitGroup
			dialWG          sync.WaitGroup
		)
		done.Store(st.Done())
		maxReported = st.Done()
		fail := func(err error) {
			if uploadCompleted.Load() && ctx.Err() == nil && errors.Is(err, ErrCanceled) {
				return
			}
			errOnce.Do(func() {
				first = err
				failed.Store(true)
				stopRamp.Store(true)
				q.abort()
				cancelUpload()
				closeAllExtras()
			})
		}
		reportProgress := func(cur int64, remotePath string) {
			if progress == nil {
				return
			}
			// 在锁内单调更新并串行触发回调，防止多路并发通过 CAS 后乱序调用 progress 导致进度回退与回调并发重入。
			progressMu.Lock()
			defer progressMu.Unlock()
			if failed.Load() || uploadCtx.Err() != nil || ctx.Err() != nil {
				return
			}
			if cur <= maxReported {
				return
			}
			maxReported = cur
			progress(cur, remotePath)
		}

		// 绑定取消钩子：确保 ctx 取消时先置位 ErrCanceled 与 failed，再由外层 stopPrimary 关闭主连接 SFTP。
		cancelMu.Lock()
		onCancelFail = func() { fail(ErrCanceled) }
		alreadyCanceled := ctx.Err() != nil
		cancelMu.Unlock()
		if alreadyCanceled {
			fail(ErrCanceled)
			abortPrimarySFTP()
		}

		// 单条连接的工作协程：固定槽位连续流水线，切片之间无缝衔接不排空。
		startWorker := func(c *Client, isPrimary bool, te *trackedExtra, initHandles map[int]*sftp.File) {
			curStreams := int(activeWorkers.Add(1))
			slotsPerConn := connInFlightSlots(max(curStreams, 4), opts.TotalInFlight)
			if isPrimary {
				slotsPerConn = connInFlightSlots(min(maxStreams, 6), opts.TotalInFlight)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer activeWorkers.Add(-1)
				handles := initHandles
				if handles == nil {
					handles = map[int]*sftp.File{}
				}
				defer func() {
					for _, h := range handles {
						h.Close()
					}
				}()
				var perr error
				defer func() {
					if perr != nil {
						if te != nil {
							te.unhealthy.Store(true)
						}
						fail(perr)
					}
				}()
				defer safe.Recover("并行上传", &perr)

				if failed.Load() || uploadCtx.Err() != nil {
					return
				}
				var (
					s   *sftp.Client
					err error
				)
				if isPrimary {
					s = ps
				} else {
					s, err = c.sftpClientContext(uploadCtx)
				}
				if err != nil {
					if uploadCompleted.Load() || (ctx.Err() == nil && uploadCtx.Err() != nil && !failed.Load()) {
						return
					}
					if te != nil {
						te.unhealthy.Store(true)
					}
					if isPrimary || !ConnLost(err) || uploadCtx.Err() != nil || activeWorkers.Load() <= 1 {
						fail(err)
					} else {
						stopRamp.Store(true)
						c.Close()
					}
					return
				}

				type pktJob struct {
					ct  *chunkTracker
					h   *sftp.File
					buf []byte
					off int64
					n   int64
				}

				freeBufs := make(chan []byte, slotsPerConn)
				for range slotsPerConn {
					freeBufs <- make([]byte, writeSize)
				}
				pktCh := make(chan pktJob, slotsPerConn)

				var (
					connFailed atomic.Bool
					connErrMu  sync.Mutex
					connErr    error
					stallMu    sync.Mutex
					inFlight   int32
					lastAck    = time.Now()
					stalled    atomic.Bool
					swg        sync.WaitGroup
					connStopCh = make(chan struct{})
					connStop   sync.Once
				)
				setConnErr := func(err error) {
					connErrMu.Lock()
					if connErr == nil {
						connErr = err
					}
					connErrMu.Unlock()
					connFailed.Store(true)
					connStop.Do(func() { close(connStopCh) })
					q.broadcast()
				}

				// 连接级轻量看门狗：避免给每个 32 KB 包创建/销毁 Timer。
				watchDone := make(chan struct{})
				watchTick := min(time.Second, max(10*time.Millisecond, stallTimeout/4))
				go func() {
					tk := time.NewTicker(watchTick)
					defer tk.Stop()
					for {
						select {
						case <-watchDone:
							return
						case <-tk.C:
							stallMu.Lock()
							isStalled := inFlight > 0 && time.Since(lastAck) > stallTimeout
							stallMu.Unlock()
							if isStalled {
								stalled.Store(true)
								c.Close()
								return
							}
						}
					}
				}()

				// 固定槽位发送协程池：每个 WriteAt <= sftpPacketSize，走 pkg/sftp 单包快路径。
				for range slotsPerConn {
					swg.Add(1)
					go func() {
						defer swg.Done()
						var werr error
						defer func() {
							if werr != nil {
								setConnErr(werr)
							}
						}()
						defer safe.Recover("并行上传", &werr)
						for job := range pktCh {
							if connFailed.Load() || failed.Load() {
								freeBufs <- job.buf
								continue
							}
							stallMu.Lock()
							if inFlight == 0 {
								lastAck = time.Now()
							}
							inFlight++
							stallMu.Unlock()
							_, err := job.h.WriteAt(job.buf[:job.n], job.off)
							stallMu.Lock()
							inFlight--
							lastAck = time.Now()
							stallMu.Unlock()
							freeBufs <- job.buf
							if err != nil {
								job.ct.failed.Store(true)
								if stalled.Load() {
									err = fmt.Errorf("%w（%s 内 %s 没写完）", ErrStalled, stallTimeout, items[job.ct.task.item].Remote)
								}
								setConnErr(fmt.Errorf("上传 %s：%w", items[job.ct.task.item].Remote, err))
								continue
							}
							job.ct.wrote.Add(job.n)
							total := done.Add(job.n)
							reportProgress(total, items[job.ct.task.item].Remote)
							if testDropAfter > 0 && total >= testDropAfter && testDropped.CompareAndSwap(false, true) {
								primary.Close()
							}
							if job.ct.rem.Add(-1) == 0 && !job.ct.failed.Load() {
								job.ct.completed.Store(true)
								st.mark(job.ct.task.item, job.ct.task.offset, job.ct.task.length)
								q.complete()
							}
						}
					}()
				}

				// 连续投喂循环：当前片全部包入队后立即取下一片，不再 cwg.Wait() 排空！
				var owned []*chunkTracker
				for {
					t, ok := q.pop(func() bool { return connFailed.Load() || failed.Load() || uploadCtx.Err() != nil })
					if !ok {
						break
					}
					h := handles[t.item]
					if h == nil {
						var oerr error
						if h, oerr = s.OpenFile(items[t.item].Remote+".part", os.O_WRONLY); oerr != nil {
							q.requeue([]uploadTask{t})
							setConnErr(fmt.Errorf("打开远程文件 %s：%w", items[t.item].Remote, oerr))
							break
						}
						handles[t.item] = h
					}
					numPkts := int32((t.length + int64(writeSize) - 1) / int64(writeSize))
					ct := &chunkTracker{task: t}
					ct.rem.Store(numPkts)
					owned = append(owned, ct)

					abortedFeed := false
					for off := t.offset; off < t.offset+t.length; {
						if connFailed.Load() || failed.Load() {
							abortedFeed = true
							break
						}
						if uploadCtx.Err() != nil {
							setConnErr(ErrCanceled)
							abortedFeed = true
							break
						}
						var buf []byte
						select {
						case buf = <-freeBufs:
						case <-connStopCh:
							abortedFeed = true
						case <-uploadCtx.Done():
							setConnErr(ErrCanceled)
							abortedFeed = true
						}
						if abortedFeed {
							break
						}
						n := min(int64(writeSize), t.offset+t.length-off)
						rn, rerr := locals[t.item].ReadAt(buf[:n], off)
						if (rerr != nil && !errors.Is(rerr, io.EOF)) || int64(rn) != n {
							freeBufs <- buf
							if rerr == nil || errors.Is(rerr, io.EOF) {
								rerr = fmt.Errorf("本地文件 %s 在上传过程中被截断或修改（期望 %d 字节，实际 %d 字节）", items[t.item].Local, n, rn)
							}
							setConnErr(rerr)
							abortedFeed = true
							break
						}
						select {
						case pktCh <- pktJob{ct: ct, h: h, buf: buf, off: off, n: n}:
						case <-connStopCh:
							freeBufs <- buf
							abortedFeed = true
						case <-uploadCtx.Done():
							freeBufs <- buf
							setConnErr(ErrCanceled)
							abortedFeed = true
						}
						if abortedFeed {
							break
						}
						off += n
					}
					if abortedFeed {
						break
					}
				}

				close(pktCh)
				swg.Wait()
				close(watchDone)

				// 回收本连接未完成的切片（已完成的已在 ACK 时调用 q.complete()）
				var unfinished []uploadTask
				var rollbackBytes int64
				for _, ct := range owned {
					if !ct.completed.Load() {
						unfinished = append(unfinished, ct.task)
						rollbackBytes += ct.wrote.Load()
					}
				}
				if rollbackBytes > 0 {
					remDone := done.Add(-rollbackBytes)
					reportProgress(max(remDone, st.Done()), items[unfinished[0].item].Remote)
				}

				connErrMu.Lock()
				cerr := connErr
				connErrMu.Unlock()
				if cerr != nil {
					if te != nil {
						te.unhealthy.Store(true)
					}
					if (uploadCompleted.Load() || (ctx.Err() == nil && uploadCtx.Err() != nil && !failed.Load())) && errors.Is(cerr, ErrCanceled) {
						return
					}
					cerr = uploadConnectionError(cerr, uploadCtx.Err(), c.dead.Load())
					// 仅当额外连接发生网络断线且仍有其他健康连接在跑时，无缝重放切片继续完成；
					// 主连接断开、主动取消或非网络错误直接失败，保留原有重连与降路策略。
					if !isPrimary && ConnLost(cerr) && uploadCtx.Err() == nil && !failed.Load() && activeWorkers.Load() > 1 {
						stopRamp.Store(true)
						c.Close()
						q.requeue(unfinished)
						return
					}
					q.requeue(unfinished)
					fail(cerr)
				} else if len(unfinished) > 0 {
					q.requeue(unfinished)
				}
			}()
		}

		// 3. 主连接与已复用连接 0 等待立刻开传
		primaryHandles := preopened
		preopened = nil
		startWorker(primary, true, nil, primaryHandles)
		for _, te := range borrowed {
			startWorker(te.c, false, te, nil)
		}

		// 4. 后台异步分波建立额外连接，建好即加入；监测总吞吐不再增长时自动止步，避免高延迟 VPN 上过度并发震荡。
		if opts.DialExtra != nil && maxStreams > int(activeWorkers.Load()) {
			dialWG.Add(1)
			go func() {
				defer dialWG.Done()
				defer safe.Recover("后台建立上传连接", nil)

				dialWave := func(count int) int {
					if count <= 0 || uploadCtx.Err() != nil || failed.Load() || stopRamp.Load() {
						return 0
					}
					var (
						wwg    sync.WaitGroup
						wmu    sync.Mutex
						joined int
						derr   error
					)
					for range count {
						wwg.Add(1)
						go func() {
							defer wwg.Done()
							c, err := opts.DialExtra(uploadCtx)
							if err != nil {
								wmu.Lock()
								if derr == nil {
									derr = err
								}
								wmu.Unlock()
								return
							}
							// 建连完成时若上传已经结束/取消/失败，立即归还或关闭
							_, _, stillActive := q.stats()
							if uploadCtx.Err() != nil || failed.Load() || !stillActive {
								if opts.OnExtraDone != nil {
									opts.OnExtraDone(c, c.Alive())
								} else {
									c.Close()
								}
								return
							}
							te := registerExtra(c)
							if te == nil {
								return
							}
							startWorker(c, false, te, nil)
							cur := int(activeWorkers.Load())
							if opts.OnStreamAdded != nil {
								opts.OnStreamAdded(cur)
							}
							wmu.Lock()
							joined++
							wmu.Unlock()
						}()
					}
					wwg.Wait()
					if derr != nil && uploadCtx.Err() == nil && !failed.Load() {
						if opts.OnDialWarn != nil {
							opts.OnDialWarn(derr, int(activeWorkers.Load()))
						}
						stopRamp.Store(true)
					}
					return joined
				}

				sampleRate := func(window time.Duration) (float64, bool) {
					t0 := time.Now()
					b0 := done.Load()
					timer := time.NewTimer(window)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-uploadCtx.Done():
						return 0, false
					}
					dt := time.Since(t0).Seconds()
					if dt <= 0 {
						return 0, false
					}
					return float64(done.Load()-b0) / dt, true
				}

				// 第 1 波：0 等待立即并行握手（最多 dialWaveSize 条）
				need := maxStreams - int(activeWorkers.Load())
				if need > 0 {
					if dialWave(min(need, dialWaveSize)) == 0 {
						return
					}
				}

				// 后续波次：先量当前速度，确认剩余时间足够且扩路确有净收益再继续加路
				prevRate := 0.0
				for !stopRamp.Load() && !failed.Load() && uploadCtx.Err() == nil {
					cur := int(activeWorkers.Load())
					if cur >= maxStreams {
						return
					}
					remChunks, remBytes, stillActive := q.stats()
					if !stillActive || remChunks <= cur || remBytes < dialMinRemainSize {
						return
					}
					rate, ok := sampleRate(dialRampWindow)
					if !ok {
						return
					}
					remChunks, remBytes, stillActive = q.stats()
					if !stillActive || remChunks <= cur || remBytes < dialMinRemainSize {
						return
					}
					if rate > 0 && float64(remBytes)/rate <= dialMinRemainTime.Seconds() {
						return
					}
					if prevRate > 0 && cur >= 4 && rate < prevRate*dialMinGainRatio {
						return
					}
					prevRate = rate
					if dialWave(min(maxStreams-cur, dialWaveSize)) == 0 {
						return
					}
				}
			}()
		}

		// 等待全部切片完成或中止，先停止后台建连协程（杜绝 wg.Add 与 wg.Wait 竞态），再等所有工作协程安全退出。
		<-q.finished
		if !failed.Load() && ctx.Err() == nil {
			uploadCompleted.Store(true)
		}
		cancelUpload()
		dialWG.Wait()
		wg.Wait()
		cancelMu.Lock()
		onCancelFail = nil
		cancelMu.Unlock()
		if ctx.Err() != nil {
			fail(ErrCanceled)
		}

		if first != nil || ctx.Err() != nil {
			if ctx.Err() != nil {
				first = ErrCanceled
			}
			cleanup(first)
			return first
		}
	} else {
		closePreopened()
	}

	// 5. 全部写完：二次校验本地源文件未增长/改写，再设权限、改名
	for i, it := range items {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		st.mu.Lock()
		renamed := st.renamed[i]
		st.mu.Unlock()
		if renamed {
			continue
		}
		if fi2, err := locals[i].Stat(); err != nil {
			err = fmt.Errorf("校验本地文件 %s 状态失败：%w", it.Local, err)
			cleanup(err)
			return err
		} else if fi2.Size() != it.Size || !fi2.ModTime().Equal(localInfos[i].ModTime()) {
			err := fmt.Errorf("本地文件 %s 在上传过程中被修改（预期 %d 字节，完成后 %d 字节），已中止发布", it.Local, it.Size, fi2.Size())
			cleanup(err)
			return err
		}
		if err := ps.Chmod(it.Remote+".part", it.Mode); err != nil {
			if ctx.Err() != nil {
				return ErrCanceled
			}
			cleanup(err)
			return err
		}
		if err := ps.PosixRename(it.Remote+".part", it.Remote); err != nil {
			if ctx.Err() != nil {
				return ErrCanceled
			}
			cleanup(err)
			return err
		}
		st.mu.Lock()
		st.renamed[i] = true
		st.mu.Unlock()
	}
	return nil
}
