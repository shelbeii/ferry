package engine

import (
	"fmt"
	"io"
	"time"

	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
)

// TermIO 交互式终端的输入输出。
type TermIO struct {
	Cols, Rows int
	Stdin      io.Reader
	Stdout     io.Writer
	Resize     <-chan [2]int // 列、行
	// OnOpen shell 已启动：label 为 user@host:port
	OnOpen func(label string)
	// OnLatency 到服务器的往返时间（毫秒）：打开后马上量一次，之后每 LatencyEvery 量一次；slow 为超过 LatencyTimeout 还没回来
	OnLatency func(ms float64, slow bool)
}

// LatencyEvery 终端开着时多久量一次往返时间。
const LatencyEvery = 5 * time.Second

// Terminal 在目标上打开交互式终端：用配置里的登录方式（复用连接池里的连接），以登录用户启动 shell，
// 伪终端类型 xterm-256color。直到 shell 退出、连接断开或请求取消；返回 shell 的退出码。
func (e *Engine) Terminal(target string, tio TermIO) (int, error) {
	t, err := e.File.Target(target)
	if err != nil {
		return -1, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		s, err := e.connectSSH(t)
		if err != nil {
			return -1, err
		}
		// 审计：开、关各记一条（同一个会话号，关的时候带上用了多久）；不记录里面敲的命令
		open := s.auditEntry("terminal-open", s.label, "", nil)
		open.Session = fmt.Sprintf("%s-t%d", processSession, termSeq.Add(1))
		s.audit(open)
		opened := time.Now()
		stop := make(chan struct{})
		started := false
		code, err := s.c.Shell(e.ctx(), remote.ShellOptions{
			Term: "xterm-256color", Cols: tio.Cols, Rows: tio.Rows,
			Stdin: tio.Stdin, Stdout: tio.Stdout, Resize: tio.Resize,
			OnStart: func() {
				started = true
				if tio.OnOpen != nil {
					tio.OnOpen(s.label)
				}
				if tio.OnLatency != nil {
					safe.Go("终端测延迟", func() { measureLatency(s.c, tio.OnLatency, stop) })
				}
			},
		})
		close(stop)
		if err != nil && err != remote.ErrCanceled {
			s.broken.Store(true)
		} else if err == remote.ErrCanceled && !s.c.OKWithin(2*time.Second) {
			// 用户因连接卡死而点「重新连接」或取消时，强制下次连接先做探活，避免复用同一条半开死连接。
			s.broken.Store(true)
		}
		// 尚未打开交互 shell 即遇到复用死连接时，自动重建连接重试一次。
		if attempt == 0 && !started && err != nil && err != remote.ErrCanceled && e.ctx().Err() == nil && (!s.c.Alive() || remote.ConnLost(err)) {
			s.close()
			continue
		}
		closed := s.auditEntry("terminal-close", s.label, "用了 "+humanDuration(time.Since(opened).Round(time.Second)), nil)
		closed.Session = open.Session
		if err != nil && err != remote.ErrCanceled {
			closed.Result, closed.Error = "failed", err.Error()
		}
		s.audit(closed)
		s.close()
		return code, err
	}
	return -1, remote.ErrCanceled
}

// measureLatency 终端开着时定时量到服务器的往返时间，直到 stop 关闭。
func measureLatency(c *remote.Client, report func(ms float64, slow bool), stop <-chan struct{}) {
	t := time.NewTicker(LatencyEvery)
	defer t.Stop()
	for {
		d, err := c.Latency(LatencyTimeout, 0)
		select {
		case <-stop:
			return
		default:
		}
		switch {
		case err == remote.ErrSlow:
			report(0, true)
		case err == nil:
			report(latencyMs(d), false)
		}
		select {
		case <-stop:
			return
		case <-t.C:
		}
	}
}
