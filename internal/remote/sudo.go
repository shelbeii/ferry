package remote

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/captain/ferry/internal/safe"
	"golang.org/x/crypto/ssh"
)

var ErrSudoRejected = errors.New("sudo 密码被服务器拒绝")

type SudoError struct {
	Kind    string
	Message string
}

func (e *SudoError) Error() string { return e.Message }
func (e *SudoError) JSONDetail() map[string]any {
	return map[string]any{"kind": e.Kind}
}

// isCredentialOrConnErr 判断错误是否为缺失/错误的认证凭据（需弹窗交互）或底层连接断开；
// 最小 sudoers 仅授权 sftp-server 而未授权某条 shell 子命令（sudo-denied / sudo-auth-mode）返回 false，允许按只读预览或 SFTP 回退。
func isCredentialOrConnErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrSudoRejected) || ConnLost(err) {
		return true
	}
	var need interface{ JSONDetail() map[string]any }
	if errors.As(err, &need) {
		switch k, _ := need.JSONDetail()["kind"].(string); k {
		case "sudo-required", "sudo-rejected", "password-required", "password-rejected", "passphrase-required", "passphrase-rejected", "unknown-host":
			return true
		}
	}
	return false
}

func ExplainSudoError(output string) error {
	msg := strings.TrimSpace(output)
	switch lower := strings.ToLower(msg); {
	case strings.Contains(lower, "a password is required") || strings.Contains(lower, "a terminal is required to read the password"):
		return &SudoError{"sudo-auth-mode", "服务器要求 sudo 密码，请把此目标的 sudo 认证设为使用密码"}
	case strings.Contains(lower, "must have a tty") || strings.Contains(lower, "no tty present"):
		return &SudoError{"sudo-terminal-required", "服务器 sudo 策略要求交互终端，请在终端执行或请管理员检查该操作的 sudo 策略"}
	case strings.Contains(lower, "not in the sudoers file") || strings.Contains(lower, "not allowed to execute") || strings.Contains(lower, "may not run sudo"):
		return &SudoError{"sudo-policy-denied", "服务器 sudoers 未授权此操作：" + msg}
	case strings.Contains(lower, "sudo: command not found") || strings.Contains(lower, "/usr/bin/sudo: not found"):
		return &SudoError{"sudo-unavailable", "服务器找不到 sudo，请检查管理员提供的提权方式"}
	}
	return nil
}

// sudoAuthTimeout 等待服务器 sudo 提示或认证确认的超时上限（交互式等待用户输入密码期间暂停计时；测试可缩短）。
var sudoAuthTimeout = 30 * time.Second

// sudoAuthAfterTimeoutUnlock 仅用于测试：在超时回调释放 authMu 后、关闭 pipe 前触发，用于确定性验证竞态窗口。
var sudoAuthAfterTimeoutUnlock func()

// StartSudoPipe only sends the credential if sudo prompts for it. Command input
// is sent separately, after the privileged shell acknowledges that it has started.
func (c *Client) StartSudoPipe(ctx context.Context, cmd string, password func() (string, error)) (*Pipe, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	parent := ctx
	if parent.Err() != nil {
		if errors.Is(parent.Err(), context.DeadlineExceeded) {
			return nil, &SudoError{"sudo-timeout", "等待服务器 sudo 认证超时，请检查连接或服务器的 sudo 策略后重试"}
		}
		return nil, ErrCanceled
	}
	var timedOut atomic.Bool
	stopped := func(err error) error {
		if errors.Is(parent.Err(), context.Canceled) {
			return ErrCanceled
		}
		if timedOut.Load() || errors.Is(parent.Err(), context.DeadlineExceeded) {
			return &SudoError{"sudo-timeout", "等待服务器 sudo 认证超时，请检查连接或服务器的 sudo 策略后重试"}
		}
		return err
	}
	token := rand.Text()
	prompt, ready := "FERRY_SUDO_PROMPT_"+token+":", "FERRY_SUDO_READY_"+token+":"
	signals := &sudoSignals{prompt: []byte(prompt), ready: []byte(ready), events: make(chan bool, 3)}
	script := "printf %s " + sudoQuote(ready) + " >&2; exec /bin/sh -c " + sudoQuote(cmd)
	openCtx, openCancel := context.WithTimeout(parent, sudoAuthTimeout)
	p, err := c.startPipe(openCtx, "LC_ALL=C /usr/bin/sudo -k -S -u root -p "+sudoQuote(prompt)+" -- /bin/sh -c "+sudoQuote(script), signals)
	openErr := openCtx.Err()
	openCancel()
	if err != nil {
		if errors.Is(openErr, context.DeadlineExceeded) && parent.Err() == nil {
			timedOut.Store(true)
		}
		return nil, stopped(err)
	}
	p.markers = []string{prompt, ready}
	p.done = make(chan struct{})
	go func() {
		p.err = p.s.Wait()
		close(p.done)
	}()

	var (
		cancelMu       sync.Mutex
		handshakeEnded bool
		parentCanceled bool
		parentStopDone = make(chan struct{})
		finishOnce     sync.Once
	)
	stopParent := context.AfterFunc(parent, func() {
		defer close(parentStopDone)
		cancelMu.Lock()
		if handshakeEnded {
			cancelMu.Unlock()
			return
		}
		parentCanceled = true
		cancelMu.Unlock()
		p.Close()
	})
	finishParentWatch := func() bool {
		finishOnce.Do(func() {
			cancelMu.Lock()
			handshakeEnded = true
			cancelMu.Unlock()
			if !stopParent() {
				<-parentStopDone
			}
		})
		cancelMu.Lock()
		wasCanceled := parentCanceled
		cancelMu.Unlock()
		return wasCanceled
	}
	defer func() {
		_ = finishParentWatch()
	}()

	var (
		authMu      sync.Mutex
		authDone    bool
		authTimer   *time.Timer
		timeoutCh   = make(chan struct{})
		afterUnlock = sudoAuthAfterTimeoutUnlock
	)
	armTimeout := func() {
		authMu.Lock()
		defer authMu.Unlock()
		if authDone {
			return
		}
		if authTimer != nil {
			authTimer.Stop()
		}
		var t *time.Timer
		t = time.AfterFunc(sudoAuthTimeout, func() {
			authMu.Lock()
			if authTimer != t || authDone {
				authMu.Unlock()
				return
			}
			authTimer = nil
			authDone = true
			timedOut.Store(true)
			authMu.Unlock()
			if afterUnlock != nil {
				afterUnlock()
			}
			close(timeoutCh)
			p.Close()
		})
		authTimer = t
	}
	pauseTimeout := func() {
		authMu.Lock()
		if authTimer != nil {
			authTimer.Stop()
			authTimer = nil
		}
		authMu.Unlock()
	}
	stopTimeout := func() {
		authMu.Lock()
		authDone = true
		if authTimer != nil {
			authTimer.Stop()
			authTimer = nil
		}
		authMu.Unlock()
	}
	defer stopTimeout()
	armTimeout()

	keep := false
	defer func() {
		if !keep {
			p.Close()
		}
	}()
	sent := false
	for {
		select {
		case isReady := <-signals.events:
			if isReady {
				stopTimeout()
				wasCanceled := finishParentWatch()
				if wasCanceled || timedOut.Load() || parent.Err() != nil {
					return nil, stopped(ErrCanceled)
				}
				keep = true
				return p, nil
			}
			if sent {
				return nil, ErrSudoRejected
			}
			// 交互式等待用户输入 sudo 密码期间暂停超时计时，避免翻找密码管理器超时误杀会话。
			pauseTimeout()
			if timedOut.Load() {
				return nil, stopped(ErrCanceled)
			}
			if password == nil {
				return nil, &SudoError{"sudo-auth-mode", "服务器要求 sudo 密码，请把此目标的 sudo 认证设为使用密码"}
			}
			v, err := password()
			if err != nil {
				return nil, stopped(err)
			}
			if v == "" || strings.ContainsAny(v, "\r\n\x00") {
				return nil, errors.New("sudo 密码不能为空，也不能包含换行或 NUL")
			}
			if parent.Err() != nil {
				return nil, stopped(ErrCanceled)
			}
			armTimeout()
			if _, err := io.WriteString(p.In, v+"\n"); err != nil {
				return nil, stopped(err)
			}
			sent = true
		case <-p.done:
			// The command may finish before the waiting goroutine sees the marker.
			if signals.started {
				stopTimeout()
				wasCanceled := finishParentWatch()
				if wasCanceled || timedOut.Load() || parent.Err() != nil {
					return nil, stopped(ErrCanceled)
				}
				keep = true
				return p, nil
			}
			msg := p.Stderr()
			if sent && (strings.Contains(msg, "try again") || strings.Contains(msg, "incorrect password")) {
				return nil, ErrSudoRejected
			}
			if err := ExplainSudoError(msg); err != nil {
				return nil, stopped(err)
			}
			msg = strings.TrimSpace(msg)
			if msg == "" {
				msg = "服务器未确认 sudo 命令已启动"
			}
			return nil, stopped(fmt.Errorf("sudo 执行失败：%s", msg))
		case <-timeoutCh:
			return nil, stopped(ErrCanceled)
		case <-parent.Done():
			return nil, stopped(ErrCanceled)
		}
	}
}

func sudoQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

// sudoSignals scans only the authentication prefix; it handles markers split
// across multiple SSH packets and never consumes the command's stdout.
type sudoSignals struct {
	prompt, ready []byte
	tail          []byte
	events        chan bool
	started       bool
}

func (s *sudoSignals) Write(p []byte) (int, error) {
	if s.started {
		return len(p), nil
	}
	s.tail = append(s.tail, p...)
	for {
		i, j := bytes.Index(s.tail, s.prompt), bytes.Index(s.tail, s.ready)
		if j >= 0 && (i < 0 || j < i) {
			s.started = true
			s.tail = nil
			s.events <- true
			break
		}
		if i < 0 {
			n := max(len(s.prompt), len(s.ready)) - 1
			if len(s.tail) > n {
				s.tail = append(s.tail[:0], s.tail[len(s.tail)-n:]...)
			}
			break
		}
		s.tail = s.tail[i+len(s.prompt):]
		select {
		case s.events <- false:
		default:
		}
	}
	return len(p), nil
}

func (c *Client) RunSudo(ctx context.Context, cmd string, input []byte, password func() (string, error), onLine func(string)) (RunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p, err := c.StartSudoPipe(ctx, cmd, password)
	if err != nil {
		return RunResult{}, err
	}
	safe.Go("写入 sudo 命令输入", func() {
		if len(input) > 0 {
			p.In.Write(input)
		}
		p.In.Close()
	})
	var readActivity atomic.Int64
	readActivity.Store(time.Now().UnixNano())
	watchDone := make(chan struct{})
	runReadProbeAfter, runReadProbeTimeout := c.opts.runReadProbeAfter, c.opts.runReadProbeTimeout
	if runReadProbeAfter == 0 {
		runReadProbeAfter = 5 * time.Second
	}
	if runReadProbeTimeout <= 0 {
		runReadProbeTimeout = 3 * time.Second
	}
	if runReadProbeAfter > 0 && c.ssh != nil {
		safe.Go("sudo 命令探活", func() {
			t := time.NewTicker(runReadProbeAfter)
			defer t.Stop()
			slack := min(100*time.Millisecond, runReadProbeAfter/5)
			for {
				select {
				case <-watchDone:
					return
				case <-ctx.Done():
					return
				case <-t.C:
					if c.dead.Load() {
						return
					}
					if time.Since(time.Unix(0, readActivity.Load())) < runReadProbeAfter-slack || c.OKWithin(runReadProbeAfter-slack) {
						continue
					}
					perr := c.PingContext(ctx, runReadProbeTimeout)
					if perr != nil && !errors.Is(perr, ErrSlow) && !errors.Is(perr, ErrCanceled) {
						_ = p.Close()
						return
					}
				}
			}
		})
	}

	var lineMu sync.Mutex
	lineStopped := false
	emitLine := func(line string) {
		if onLine == nil {
			return
		}
		lineMu.Lock()
		stopped := lineStopped
		lineMu.Unlock()
		if !stopped {
			onLine(line)
		}
	}
	stopLine := func() {
		lineMu.Lock()
		lineStopped = true
		lineMu.Unlock()
	}

	type sudoOutcome struct {
		res RunResult
		err error
	}
	done := make(chan sudoOutcome, 1)
	safe.Go("执行 sudo 命令", func() {
		defer close(watchDone)
		defer p.Close()
		sc := bufio.NewScanner(p.Out)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			readActivity.Store(time.Now().UnixNano())
			emitLine(sc.Text())
		}
		scanErr := sc.Err()
		if scanErr != nil {
			p.Close()
		}
		res, werr := sudoResult(p)
		if ctx.Err() != nil {
			done <- sudoOutcome{res: res, err: ErrCanceled}
			return
		}
		if werr == nil {
			c.markOK()
			werr = scanErr
		}
		done <- sudoOutcome{res: res, err: werr}
	})

	select {
	case o := <-done:
		return o.res, o.err
	case <-ctx.Done():
		stopLine()
		_ = p.Close()
		select {
		case o := <-done:
			return o.res, ErrCanceled
		case <-time.After(runCancelGrace):
		}
		safe.Go("回收已取消的 sudo 命令会话", func() {
			select {
			case <-done:
				return
			case <-time.After(2 * time.Second):
			}
			if !c.dead.Load() && c.ssh != nil && !c.OKWithin(2*time.Second) {
				_ = c.Ping(3 * time.Second)
			}
			<-done
		})
		return RunResult{}, ErrCanceled
	}
}

func (c *Client) StreamSudo(ctx context.Context, cmd string, dst io.Writer, password func() (string, error)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p, err := c.StartSudoPipe(ctx, cmd, password)
	if err != nil {
		return err
	}
	p.In.Close()
	sw := &lockedStopWriter{w: dst}
	done := make(chan error, 1)
	safe.Go("执行 sudo 流式命令", func() {
		defer p.Close()
		_, copyErr := io.Copy(sw, p.Out)
		if copyErr != nil {
			p.Close()
		}
		res, werr := sudoResult(p)
		if ctx.Err() != nil {
			done <- ErrCanceled
			return
		}
		if werr == nil && res.Code != 0 {
			werr = fmt.Errorf("退出码 %d：%s", res.Code, strings.TrimSpace(res.Stderr))
		}
		done <- errors.Join(copyErr, werr)
	})
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		sw.stop()
		_ = p.Close()
		select {
		case <-done:
		case <-time.After(runCancelGrace):
		}
		safe.Go("回收已取消的 sudo 流式会话", func() {
			select {
			case <-done:
				return
			case <-time.After(2 * time.Second):
			}
			if !c.dead.Load() && c.ssh != nil && !c.OKWithin(2*time.Second) {
				_ = c.Ping(3 * time.Second)
			}
			<-done
		})
		return ErrCanceled
	}
}

func sudoResult(p *Pipe) (RunResult, error) {
	err := p.Wait()
	res := RunResult{Stderr: p.Stderr()}
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		return RunResult{Code: exit.ExitStatus(), Stderr: res.Stderr}, nil
	}
	return res, err
}
