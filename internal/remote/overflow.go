package remote

import (
	"context"
	"errors"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/captain/ferry/internal/safe"
)

// 服务器的 sshd 限制每条连接同时开的会话数（OpenSSH 的 MaxSessions，默认 10）。终端、文件、实时日志、
// 各种查看都在同一条连接上开会话，开多了服务器会拒绝（OpenSSH 回 open failed）。
// 这时再建一条连接（参数和原来的一样），新的会话开在那里；最多另建 maxExtra 条，随主连接一起关闭。

// maxExtra 会话开满后最多另建几条连接。
const maxExtra = 3

// isSessionLimit 是不是服务器因会话数到了上限拒绝开会话。OpenSSH 这时回的是 connect failed（open failed），
// 有的服务器回 administratively prohibited：都算。只用在开会话（session 通道）时，不会和端口转发连不上混淆。
func isSessionLimit(err error) bool {
	var oe *ssh.OpenChannelError
	return errors.As(err, &oe) && (oe.Reason == ssh.ConnectionFailed || oe.Reason == ssh.Prohibited)
}

// newSession 开一个会话：主连接开满了就开在另建的连接上。
func (c *Client) newSession() (*ssh.Session, error) {
	var s *ssh.Session
	err := c.onSessionConn(func(conn *ssh.Client) (err error) {
		var cur *ssh.Session
		cur, err = conn.NewSession()
		if err == nil {
			s = cur
		}
		return err
	})
	if err != nil && s != nil {
		_ = s.Close()
		s = nil
	}
	return s, err
}

// sessionOpenProbeAfter / sessionOpenProbeTimeout 打开新 SSH 会话迟迟未收到确认时发起连接探活的等待阈值与超时（测试可缩短）。
var (
	sessionOpenProbeAfter   = 3 * time.Second
	sessionOpenProbeTimeout = 3 * time.Second
)

// ctxCancelOrDeadlineErr 仅将 context.Canceled 转为业务取消错误 ErrCanceled，
// 保留 context.DeadlineExceeded 等非取消错误，避免超时被误报为「已取消」。
func ctxCancelOrDeadlineErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	err := ctx.Err()
	if errors.Is(err, context.Canceled) {
		return ErrCanceled
	}
	return err
}

// newSessionCtx 同 newSession，ctx 取消或超时时不再等：服务器不回应开会话的请求（卡住了）时，取消/超时也能马上返回；
// 若超过 sessionOpenProbeAfter 仍未打开会话，自动对底层连接做一次快速探活，半开黑洞时立即关闭连接快速失败供上层重连。
func (c *Client) newSessionCtx(ctx context.Context) (*ssh.Session, error) {
	if ctx.Done() == nil {
		return c.newSession()
	}
	if err := ctxCancelOrDeadlineErr(ctx); err != nil {
		return nil, err
	}
	type opened struct {
		s   *ssh.Session
		err error
	}
	ch := make(chan opened, 1)
	safe.Go("开会话", func() {
		s, err := c.newSession()
		ch <- opened{s, err}
	})

	var probeC <-chan time.Time
	var probeTimer *time.Timer
	if sessionOpenProbeAfter > 0 && c.ssh != nil {
		probeTimer = time.NewTimer(sessionOpenProbeAfter)
		defer probeTimer.Stop()
		probeC = probeTimer.C
	}
	var pingCh <-chan error

	for {
		select {
		case o := <-ch:
			if o.err != nil {
				if cerr := ctxCancelOrDeadlineErr(ctx); cerr != nil {
					return nil, cerr
				}
			}
			return o.s, o.err
		case <-probeC:
			probeC = nil
			pCh := make(chan error, 1)
			pingCh = pCh
			safe.Go("开会话探活", func() {
				pCh <- c.PingContext(ctx, sessionOpenProbeTimeout)
			})
		case perr := <-pingCh:
			pingCh = nil
			// 链路拥塞慢速（ErrSlow）或探活正常（nil）时继续等待并下一周期复检；真断死时 PingContext 已触发 Abort，ch 会立即返回错误
			if (perr == nil || errors.Is(perr, ErrSlow)) && probeTimer != nil {
				probeTimer.Reset(sessionOpenProbeAfter)
				probeC = probeTimer.C
			}
		case <-ctx.Done():
			safe.Go("关掉取消后才开好的会话", func() {
				if o := <-ch; o.s != nil {
					o.s.Close()
				}
			})
			return nil, ctxCancelOrDeadlineErr(ctx)
		}
	}
}

// onSessionConn 用主连接执行 open（开会话、开 SFTP）；服务器因会话数上限拒绝时，换另建的连接（没有或都满了就再建一条）。
func (c *Client) onSessionConn(open func(conn *ssh.Client) error) error {
	err := open(c.ssh)
	if err == nil || !isSessionLimit(err) {
		return err
	}
	removeExtra := func(e *Client, reason string) {
		c.extraMu.Lock()
		for i, cur := range c.extra {
			if cur == e {
				c.extra = append(c.extra[:i], c.extra[i+1:]...)
				break
			}
		}
		c.extraMu.Unlock()
		safe.Go(reason, func() { _ = e.Close() })
	}
	tryExisting := func(tried map[*Client]bool) (bool, error) {
		c.extraMu.Lock()
		existing := append([]*Client(nil), c.extra...)
		c.extraMu.Unlock()
		for _, e := range existing {
			if tried[e] {
				continue
			}
			tried[e] = true
			if c.dead.Load() {
				return true, err
			}
			err2 := open(e.ssh)
			if err2 == nil {
				return true, nil
			}
			if errors.Is(err2, ErrCanceled) {
				return true, err2
			}
			if isSessionLimit(err2) {
				continue
			}
			if !e.Alive() || ConnLost(err2) { // 这条另建的连接确实断了：去掉并关闭，试下一条
				removeExtra(e, "关闭失效溢出连接")
				continue
			}
			// 溢出连接本身仍存活且非断连错误（如 SFTP 子系统禁用或权限拒绝）：不得误杀共享溢出连接，直接返回给调用方。
			return true, err2
		}
		return false, nil
	}

	tried := make(map[*Client]bool)
	if done, rerr := tryExisting(tried); done {
		return rerr
	}
	c.extraMu.Lock()
	if len(c.extra) >= maxExtra || c.dead.Load() {
		c.extraMu.Unlock()
		return err
	}
	dialCtx := c.lifeCtx
	opts := c.opts
	c.extraMu.Unlock()
	if dialCtx == nil {
		dialCtx = context.Background()
	}
	e, derr := dialExtraContext(dialCtx, opts)
	if derr != nil {
		return err // 再建连接也失败：报原来「会话数到了上限」的错，比连接错误好懂
	}
	// 先纳管进 c.extra 再执行带副作用的 open(e.ssh)：并发触及 maxExtra 时直接关闭多余连接并复用刚加入的新连接，
	// 绝不丢弃已开好的会话或漏调 SFTP abort()。
	c.extraMu.Lock()
	if c.dead.Load() {
		c.extraMu.Unlock()
		safe.Go("关闭多余溢出连接", func() { _ = e.Close() })
		return err
	}
	if len(c.extra) >= maxExtra {
		c.extraMu.Unlock()
		safe.Go("关闭多余溢出连接", func() { _ = e.Close() })
		if done, rerr := tryExisting(tried); done {
			return rerr
		}
		return err
	}
	c.extra = append(c.extra, e)
	c.extraMu.Unlock()

	if err2 := open(e.ssh); err2 != nil {
		if errors.Is(err2, ErrCanceled) {
			return err2
		}
		if !isSessionLimit(err2) && (!e.Alive() || ConnLost(err2)) {
			removeExtra(e, "关闭失败的新建溢出连接")
		}
		return err2
	}
	return nil
}

// dialExtraContext 用同样的参数在可取消上下文下再建一条连接。保活和 Dial 里的一样，连接关闭后自己结束。
var dialExtraContext = func(ctx context.Context, o Options) (*Client, error) {
	return DialContext(ctx, o)
}

// closeExtra 关闭另建的连接（主连接关闭时）。
func (c *Client) closeExtra() {
	c.extraMu.Lock()
	extras := c.extra
	c.extra = nil
	c.extraMu.Unlock()
	for _, e := range extras {
		if e != nil {
			_ = e.Close()
		}
	}
}
