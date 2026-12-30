package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/secret"
)

// 常驻的 agent（协议见 proto/serve.go）：每条连接上开一个 ferry-agent serve，只读的查看都交给它。
// 单独运行一次 agent 要新开会话、等服务器答应执行，才把请求发过去，网络往返 3～4 次（经 sudo 时还要再走一次 sudo）；
// 交给常驻的只要发一行、收结果，1 次往返。启动不了或中途退出时，照原来的办法单独运行，结果一样。

// serveRetryAfter 常驻的 agent 启动失败后，这么久以内不再试（一直单独运行）。
const serveRetryAfter = 5 * time.Minute

// agentServer 一条连接上常驻的 agent。
type agentServer struct {
	client    *remote.Client
	pipe      *remote.Pipe
	wmu       sync.Mutex // 写请求
	seq       atomic.Int64
	served    atomic.Int64 // 做完的请求数（启动后一个没做完就退出了，当作启动失败）
	remotePID atomic.Int64 // 常驻 agent 在服务器上的 PID（通过 0 !hello <pid> 收到）

	mu    sync.Mutex
	calls map[string]*serveCall
	err   error         // 已经退出的原因
	done  chan struct{} // 退出后关闭
}

// serveCall 一个进行中的请求。
type serveCall struct {
	mu     sync.Mutex
	gone   bool // 调用方已经不等了（取消）：之后的输出丢掉
	onLine func(string)
	end    chan int
}

// errServeDown 常驻的 agent 用不了（没启动起来、已经退出）：改为单独运行。
var errServeDown = errors.New("常驻的 agent 用不了")

// errServeConnDead 常驻 agent 所在的底层 SSH 连接已半开断死：调用方应重连后重试只读请求。
var errServeConnDead = errors.New("常驻 agent 所在的连接已断开")

// serveStartTimeout 开常驻 agent 的会话最多等多久：启动过程不持 srvMu，并发调用方可按各自 ctx 独立取消（测试可缩短）。
var serveStartTimeout = 15 * time.Second

// serveProbeAfter / serveProbeTimeout 常驻请求迟迟无任何输出时发起底层 SSH 探活的等待阈值与超时（测试可缩短）。
var (
	serveProbeAfter   = 3 * time.Second
	serveProbeTimeout = 3 * time.Second
)

func startAgentServer(c *remote.Client, cmd string) (*agentServer, error) {
	return startAgentServerContext(context.Background(), c, cmd)
}

func startAgentServerContext(parent context.Context, c *remote.Client, cmd string) (*agentServer, error) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, serveStartTimeout)
	defer cancel()
	p, err := c.StartPipeContext(ctx, cmd)
	if err != nil {
		// remote.StartPipeContext 会将 context.DeadlineExceeded 包装为 ErrCanceled；
		// 仅在父上下文未主动取消且内部超时到期时还原为 DeadlineExceeded，以便区分真实超时与用户取消。
		if errors.Is(err, remote.ErrCanceled) && errors.Is(ctx.Err(), context.DeadlineExceeded) && !errors.Is(parent.Err(), context.Canceled) {
			return nil, context.DeadlineExceeded
		}
		return nil, err
	}
	return newAgentServer(c, p), nil
}

func newAgentServer(c *remote.Client, p *remote.Pipe) *agentServer {
	a := &agentServer{client: c, pipe: p, calls: map[string]*serveCall{}, done: make(chan struct{})}
	safe.Go("常驻 agent 的输出", a.read)
	return a
}

// maxServeLine 本机读一行的上限（服务器端 8 MB，这里留了余量）。超过就丢掉这一行接着读：
// 不能因为一行读不下就把整个常驻 agent 判成退出——那样之后每次查看都要单独起进程，每次多几个往返。
const maxServeLine = 16 << 20

// read 把输出按请求号分给各个请求，直到常驻的 agent 退出（连接断了、会话关了）。
func (a *agentServer) read() {
	defer close(a.done)
	r := bufio.NewReaderSize(a.pipe.Out, 64<<10)
	var readErr error
	for {
		line, tooLong, err := readServeLine(r, maxServeLine)
		switch {
		case tooLong:
			fmt.Fprintln(os.Stderr, "ferry：常驻 agent 的一行输出过大，已丢掉这一行")
		default:
			if text := strings.TrimRight(line, "\r\n"); text != "" {
				if a.client != nil {
					a.client.MarkOK()
				}
				a.dispatch(text)
			}
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
	}
	a.pipe.Close()
	werr := a.pipe.Wait()
	msg := strings.TrimSpace(a.pipe.Stderr())
	if msg == "" && werr != nil {
		msg = werr.Error()
	}
	if msg == "" && readErr != nil {
		msg = readErr.Error()
	}
	a.mu.Lock()
	a.err = fmt.Errorf("常驻的 agent 已退出：%s", msg)
	a.calls = map[string]*serveCall{}
	a.mu.Unlock()
}

// dispatch 一行输出：按请求号交给对应的请求，「!end」表示这个请求做完了。
func (a *agentServer) dispatch(text string) {
	id, rest, ok := strings.Cut(text, " ")
	if !ok {
		return
	}
	if id == "0" {
		if pidStr, hello := strings.CutPrefix(rest, proto.ServeHello); hello {
			if pid, err := strconv.Atoi(strings.TrimSpace(pidStr)); err == nil && pid > 0 {
				a.remotePID.Store(int64(pid))
			}
		}
		return
	}
	a.mu.Lock()
	c := a.calls[id]
	code, end := strings.CutPrefix(rest, proto.ServeEnd)
	if end {
		delete(a.calls, id)
	}
	a.mu.Unlock()
	if c == nil {
		return
	}
	if end {
		n, err := strconv.Atoi(code)
		if err != nil {
			n = proto.CodeFailed
		}
		a.served.Add(1)
		c.end <- n
		return
	}
	c.mu.Lock()
	if !c.gone {
		c.onLine(rest)
	}
	c.mu.Unlock()
}

// readServeLine 读一行（带换行）。超过 limit 就把这一行剩下的部分丢掉、返回 tooLong，后面的行照常读；
// 读到结尾返回 io.EOF（最后一段没有换行也照样返回内容）。
func readServeLine(r *bufio.Reader, limit int) (line string, tooLong bool, err error) {
	var buf []byte
	for {
		chunk, rerr := r.ReadSlice('\n')
		switch {
		case tooLong: // 这一行已经在丢了
		case len(buf)+len(chunk) > limit:
			tooLong = true
			buf = nil
		default:
			buf = append(buf, chunk...)
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		return string(buf), tooLong, rerr
	}
}

func (a *agentServer) alive() bool {
	select {
	case <-a.done:
		return false
	default:
		return true
	}
}

func (a *agentServer) close() { a.pipe.Close() }

// call 发一个请求，等它做完；onLine 收到这个请求的每一行输出（和单独运行时一样）。
// 返回 errServeDown 时请求可能没做、也可能做了一半，调用方改为单独运行（只读的查看，重做没有影响）。
func (a *agentServer) call(ctx context.Context, cmd string, req *proto.Request, onLine func(string)) (int, error) {
	if ctx.Err() != nil {
		return 0, remote.ErrCanceled
	}
	id := strconv.FormatInt(a.seq.Add(1), 10)
	var gotLine atomic.Bool
	c := &serveCall{
		onLine: func(s string) {
			gotLine.Store(true)
			if onLine != nil {
				onLine(s)
			}
		},
		end: make(chan int, 1),
	}
	b, err := json.Marshal(proto.ServeRequest{ID: id, Cmd: cmd, Req: req})
	if err != nil {
		return 0, err
	}
	a.mu.Lock()
	if !a.alive() {
		a.mu.Unlock()
		return 0, errServeDown
	}
	a.calls[id] = c
	a.mu.Unlock()
	forget := func() {
		a.mu.Lock()
		delete(a.calls, id)
		a.mu.Unlock()
		c.mu.Lock()
		c.gone = true
		c.mu.Unlock()
	}
	a.wmu.Lock()
	_, err = a.pipe.In.Write(append(b, '\n'))
	a.wmu.Unlock()
	if err != nil {
		forget()
		if a.client != nil && !a.client.Alive() {
			return 0, errServeConnDead
		}
		return 0, errServeDown
	}

	// 请求结束后探活可能仍未退出，协程只使用本次请求的超时快照。
	probeAfter, probeTimeout := serveProbeAfter, serveProbeTimeout
	var probeC <-chan time.Time
	var probeTimer *time.Timer
	if a.client != nil && probeAfter > 0 {
		probeTimer = time.NewTimer(probeAfter)
		defer probeTimer.Stop()
		probeC = probeTimer.C
	}
	var pingCh <-chan error

	for {
		select {
		case code := <-c.end:
			if a.client != nil {
				a.client.MarkOK()
			}
			return code, nil
		case <-a.done:
			select { // 退出前刚好做完的
			case code := <-c.end:
				return code, nil
			default:
			}
			forget()
			if a.client != nil && !a.client.Alive() {
				return 0, errServeConnDead
			}
			return 0, errServeDown
		case <-probeC:
			if a.client == nil {
				probeC = nil
				continue
			}
			if gotLine.Swap(false) || a.client.OKWithin(probeAfter) {
				probeTimer.Reset(probeAfter)
				continue
			}
			ch := make(chan error, 1)
			pingCh = ch
			safe.Go("探活常驻 agent 连接", func() {
				ch <- a.client.PingContext(ctx, probeTimeout)
			})
		case perr := <-pingCh:
			pingCh = nil
			if perr == nil || errors.Is(perr, remote.ErrSlow) {
				if probeTimer != nil {
					probeTimer.Reset(probeAfter)
				}
				continue
			}
			if ctx.Err() != nil {
				forget()
				a.cancel(id)
				return 0, remote.ErrCanceled
			}
			forget()
			a.pipe.Close()
			return 0, errServeConnDead
		case <-ctx.Done():
			forget() // 输出丢掉；让服务器上也停下（还在排队的不做了，正在运行的命令杀掉）
			a.cancel(id)
			return 0, remote.ErrCanceled
		}
	}
}

// cancel 告诉常驻的 agent 不用做请求 id 了。不等它写完（连接卡住时写也会卡住）。
func (a *agentServer) cancel(id string) {
	b, _ := json.Marshal(proto.ServeRequest{ID: id, Cancel: true})
	safe.Go("取消常驻 agent 的请求", func() {
		a.wmu.Lock()
		defer a.wmu.Unlock()
		a.pipe.In.Write(append(b, '\n'))
	})
}

type srvStartSub struct {
	rep    Reporter
	getenv func(string) string
	pooled bool
}

type srvStartFlight struct {
	done       chan struct{}
	cancel     context.CancelFunc
	cancelCh   chan struct{}
	cancelOnce sync.Once
	canceled   atomic.Bool
	waiters    int
	nextID     int
	subs       map[int]srvStartSub // 由 conn.srvMu 保护
	srv        *agentServer
	err        error
}

func newSrvStartFlight(cancel context.CancelFunc) *srvStartFlight {
	return &srvStartFlight{
		done:     make(chan struct{}),
		cancel:   cancel,
		cancelCh: make(chan struct{}),
		subs:     map[int]srvStartSub{},
	}
}

func (fl *srvStartFlight) cancelStart() {
	fl.cancelOnce.Do(func() {
		fl.canceled.Store(true)
		close(fl.cancelCh)
		if fl.cancel != nil {
			fl.cancel()
		}
	})
}

func (fl *srvStartFlight) snapshotSubs(cn *conn) []srvStartSub {
	cn.srvMu.Lock()
	defer cn.srvMu.Unlock()
	if len(fl.subs) == 0 {
		return nil
	}
	maxID := 0
	for id := range fl.subs {
		if id > maxID {
			maxID = id
		}
	}
	out := make([]srvStartSub, 0, len(fl.subs))
	if maxID > 0 {
		if sub, ok := fl.subs[maxID]; ok {
			out = append(out, sub)
		}
	}
	for id, sub := range fl.subs {
		if id != maxID {
			out = append(out, sub)
		}
	}
	return out
}

func (fl *srvStartFlight) sudoPassword(cn *conn, t *config.Target) (string, error) {
	need := sudoNeedForTarget(t, false)
	lookup := func(key string) string {
		subs := fl.snapshotSubs(cn)
		for _, sub := range subs {
			if sub.getenv == nil {
				continue
			}
			if v := sub.getenv(key); v != "" {
				return v
			}
		}
		return ""
	}
	v, source, err := secret.Lookup(func(key string) string {
		if v := lookup(key); v != "" {
			return v
		}
		return lookup(secret.SudoTargetEnv(t.Name))
	}, need.Env, need.Account)
	if err != nil {
		for _, sub := range fl.snapshotSubs(cn) {
			if sub.rep != nil {
				sub.rep.Warn("%v", err)
			}
		}
	}
	if source != secret.FromNone {
		return v, nil
	}
	// 仅在存活的独立 CLI 等待方下允许交互询问密码，绝不向已取消的发起方 Reporter 写入。
	var cliRep Reporter
	for _, sub := range fl.snapshotSubs(cn) {
		if !sub.pooled && sub.rep != nil {
			cliRep = sub.rep
			break
		}
	}
	if cliRep != nil {
		cn.sudoMu.Lock()
		defer cn.sudoMu.Unlock()
		if cn.sudoPrompted != "" {
			return cn.sudoPrompted, nil
		}
		if v, ok := cliRep.Secret(need.Prompt + "："); ok && v != "" {
			cn.sudoPrompted = v
			return v, nil
		}
	}
	return "", need
}

// server 这条连接上常驻的 agent：还没有、已经退出的启动一个；最近启动失败过的返回 nil（单独运行）。
// 启动过程不持 srvMu，等待中的并发调用方可按各自 ctx 独立取消，不再发生 15 秒队头阻塞。
func (s *session) server() (*agentServer, error) {
	ctx := s.e.ctx()
	if ctx.Err() != nil {
		return nil, remote.ErrCanceled
	}
	s.srvMu.Lock()
	if s.srv != nil && s.srv.alive() {
		srv := s.srv
		s.srvMu.Unlock()
		return srv, nil
	}
	if s.srv != nil && s.srv.served.Load() == 0 { // 上一个一个请求都没做完就退出了（sudo 要密码等）：一段时间内不再试
		s.srv, s.srvFailedAt = nil, time.Now()
	}
	if !s.srvFailedAt.IsZero() && time.Since(s.srvFailedAt) < serveRetryAfter {
		s.srvMu.Unlock()
		return nil, nil
	}
	fl := s.srvStarting
	created := false
	if fl == nil {
		passwordSudo := s.passwordSudo()
		var (
			startCtx context.Context
			cancel   context.CancelFunc
		)
		if passwordSudo {
			// passwordSudo 使用不带固定 deadline 的可取消上下文 + 交互输入密码期间自动暂停的计时器：
			// 既避免独立 CLI 交互输入 sudo 密码超过 15s 被固定 deadline 掐断，又在远端 sudo 真正挂起时按 serveStartTimeout 及时超时。
			startCtx, cancel = context.WithCancel(context.Background())
		} else {
			startCtx, cancel = context.WithTimeout(context.Background(), serveStartTimeout)
		}
		fl = newSrvStartFlight(cancel)
		s.srvStarting = fl
		created = true
		agentCmd := s.agentCommand("serve")
		sudoPrefix := s.sudo
		cn := s.conn
		target := s.t
		c := s.c
		// 先登记当前发起方订阅，再启动后台协程，保证后台回调立即可见有效等待方。
		fl.nextID++
		subID := fl.nextID
		fl.subs[subID] = srvStartSub{rep: s.e.Rep, getenv: s.e.getenv, pooled: s.e.Pool != nil}
		fl.waiters++
		s.srvMu.Unlock()

		safe.Go("启动常驻 agent", func() {
			defer cancel()
			var (
				srv           *agentServer
				err           error
				startTimedOut atomic.Bool
			)
			if passwordSudo {
				var (
					timerMu    sync.Mutex
					startTimer *time.Timer
					startDone  bool
				)
				armStartTimer := func() {
					timerMu.Lock()
					defer timerMu.Unlock()
					if startDone || serveStartTimeout <= 0 {
						return
					}
					if startTimer != nil {
						startTimer.Stop()
					}
					var tm *time.Timer
					tm = time.AfterFunc(serveStartTimeout, func() {
						timerMu.Lock()
						if startTimer != tm || startDone {
							timerMu.Unlock()
							return
						}
						startTimer = nil
						if !fl.canceled.Load() {
							startTimedOut.Store(true)
						}
						timerMu.Unlock()
						cancel()
					})
					startTimer = tm
				}
				pauseStartTimer := func() {
					timerMu.Lock()
					if startTimer != nil {
						startTimer.Stop()
						startTimer = nil
					}
					timerMu.Unlock()
				}
				stopStartTimer := func() {
					timerMu.Lock()
					startDone = true
					if startTimer != nil {
						startTimer.Stop()
						startTimer = nil
					}
					timerMu.Unlock()
				}
				armStartTimer()
				var p *remote.Pipe
				p, err = c.StartSudoPipe(startCtx, agentCmd, func() (string, error) {
					pauseStartTimer()
					if startTimedOut.Load() {
						return "", remote.ErrCanceled
					}
					defer armStartTimer()
					return fl.sudoPassword(cn, target)
				})
				stopStartTimer()
				if err != nil {
					if startTimedOut.Load() && !fl.canceled.Load() && errors.Is(err, remote.ErrCanceled) {
						err = &remote.SudoError{Kind: "sudo-timeout", Message: "等待服务器 sudo 认证超时，请检查连接或服务器的 sudo 策略后重试"}
					}
					err = sudoErrorForTarget(cn, target, err)
				} else {
					srv = newAgentServer(c, p)
				}
			} else {
				srv, err = startAgentServerContext(startCtx, c, sudoPrefix+agentCmd)
			}
			var se *remote.SudoError
			sudoTimedOut := errors.As(err, &se) && se.Kind == "sudo-timeout"
			timedOut := !fl.canceled.Load() && (startTimedOut.Load() || errors.Is(startCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || sudoTimedOut)
			// context.DeadlineExceeded 实现了 net.Error，会被 remote.ConnLost 误判为断连；
			// 超时场景交给下方快速 PingContext 精确区分「半开黑洞」与「健康连接上远端 exec/sudo 挂起」。
			connDead := err != nil && (!c.Alive() || (!timedOut && remote.ConnLost(err)))
			if err != nil && timedOut && !connDead && c.Alive() {
				// 内部启动超时且底层连接尚未标记死亡：锁外做一次快速探活区分「半开黑洞连接」与「远端挂起」。
				pingTimeout := serveProbeTimeout
				if serveStartTimeout > 0 && serveStartTimeout < pingTimeout {
					pingTimeout = serveStartTimeout
				}
				if pingTimeout < 50*time.Millisecond {
					pingTimeout = 50 * time.Millisecond
				}
				pingCtx, pingCancel := context.WithCancel(context.Background())
				stopPing := make(chan struct{})
				safe.Go("监听常驻 agent 超时探活取消", func() {
					select {
					case <-fl.cancelCh:
						pingCancel()
					case <-stopPing:
					}
				})
				perr := c.PingContext(pingCtx, pingTimeout)
				close(stopPing)
				pingCancel()
				if !fl.canceled.Load() && (!c.Alive() || (perr != nil && !errors.Is(perr, remote.ErrSlow) && !errors.Is(perr, remote.ErrCanceled))) {
					connDead = true
				}
			}
			var discard *agentServer
			cn.srvMu.Lock()
			if cn.srvStarting == fl {
				cn.srvStarting = nil
			}
			callerCanceled := fl.canceled.Load() || (!startTimedOut.Load() && errors.Is(startCtx.Err(), context.Canceled)) || fl.waiters <= 0
			if err != nil {
				switch {
				case callerCanceled:
					fl.err = remote.ErrCanceled
				case connDead:
					fl.err = errServeConnDead
				case passwordSudo:
					if timedOut {
						cn.srvFailedAt = time.Now()
					}
					fl.err = err
				case errors.Is(err, remote.ErrCanceled) && !timedOut:
					fl.err = remote.ErrCanceled
				default:
					cn.srvFailedAt = time.Now()
				}
			} else if !c.Alive() || (cn.srv != nil && cn.srv.alive()) || fl.waiters <= 0 {
				discard = srv
				if !c.Alive() {
					fl.err = errServeConnDead
				} else if cn.srv != nil && cn.srv.alive() {
					fl.srv = cn.srv
				} else {
					fl.err = remote.ErrCanceled
				}
			} else {
				cn.srv, cn.srvFailedAt = srv, time.Time{}
				fl.srv = srv
			}
			cn.srvMu.Unlock()
			if discard != nil {
				discard.close()
			}
			close(fl.done)
		})
		return s.waitSrvStart(ctx, fl, subID)
	}
	var subID int
	if !created {
		fl.nextID++
		subID = fl.nextID
		fl.subs[subID] = srvStartSub{rep: s.e.Rep, getenv: s.e.getenv, pooled: s.e.Pool != nil}
		fl.waiters++
		s.srvMu.Unlock()
	}
	return s.waitSrvStart(ctx, fl, subID)
}

func (s *session) waitSrvStart(ctx context.Context, fl *srvStartFlight, subID int) (*agentServer, error) {
	release := func(cancelIfLast bool) {
		var doCancel bool
		s.srvMu.Lock()
		delete(fl.subs, subID)
		fl.waiters--
		if cancelIfLast && fl.waiters <= 0 && s.srvStarting == fl {
			s.srvStarting = nil
			doCancel = true
		}
		s.srvMu.Unlock()
		if doCancel {
			fl.cancelStart()
		}
	}

	select {
	case <-fl.done:
		release(false)
		if fl.err != nil {
			if ctx.Err() != nil {
				return nil, remote.ErrCanceled
			}
			return nil, fl.err
		}
		return fl.srv, nil
	case <-ctx.Done():
		release(true)
		return nil, remote.ErrCanceled
	}
}

// callServe 交给常驻的 agent 做；常驻的用不了时 ok 为 false（调用方改为单独运行）。
func (s *session) callServe(cmd string, req *proto.Request, onLine func(string)) (code int, ok bool, err error) {
	srv, err := s.server()
	if err != nil {
		return 0, true, err
	}
	if srv == nil {
		return 0, false, nil
	}
	code, err = srv.call(s.e.ctx(), cmd, req, onLine)
	if errors.Is(err, errServeDown) {
		return 0, false, nil
	}
	return code, true, err
}
