//go:build !windows

package agent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/captain/ferry/internal/safe"
)

// hookKillGrace 超时发送 SIGTERM 后等待整个进程组退出的宽限期（测试可调）。
var hookKillGrace = 5 * time.Second

func (realSystem) RunHook(h HookExec, line func(string)) error {
	cmd := exec.Command("/bin/sh", "-c", h.Cmd)
	cmd.Dir = h.Dir
	cmd.Env = h.Env
	attr := &syscall.SysProcAttr{Setpgid: true} // 自己一组：超时时连同它启动的子进程一起结束
	if h.UID != 0 || h.GID != 0 {
		groups := make([]uint32, 0, len(h.Groups))
		for _, g := range h.Groups {
			groups = append(groups, uint32(g))
		}
		attr.Credential = &syscall.Credential{Uid: uint32(h.UID), Gid: uint32(h.GID), Groups: groups}
	}
	cmd.SysProcAttr = attr
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return fmt.Errorf("启动失败：%v", err)
	}
	pw.Close()
	pgid := cmd.Process.Pid

	read := make(chan struct{})
	go func() {
		defer close(read)
		defer safe.Recover("读钩子输出", nil)
		scanLinesLossy(pr, 1<<20, line)
	}()

	var timedOut atomic.Bool
	var killMu sync.Mutex
	var killTimer *time.Timer
	var done, pgidDone bool
	var termAt time.Time
	grace := hookKillGrace
	if grace <= 0 {
		grace = 5 * time.Second
	}
	timeout := h.Timeout
	if timeout <= 0 {
		timeout = hookDefaultTimeout
	}
	timer := time.AfterFunc(timeout, func() {
		killMu.Lock()
		if done {
			killMu.Unlock()
			return
		}
		timedOut.Store(true)
		termAt = time.Now()
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		// 独立宽限期定时器：即使 /bin/sh 捕获或忽略 SIGTERM 阻塞 cmd.Wait，到期仍强制 SIGKILL 整组。
		killTimer = time.AfterFunc(grace, func() {
			killMu.Lock()
			defer killMu.Unlock()
			if !pgidDone {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		})
		killMu.Unlock()
	})
	err = cmd.Wait()
	killMu.Lock()
	done = true
	timer.Stop()
	wasTimedOut := timedOut.Load()
	deadline := termAt.Add(grace)
	if killTimer != nil {
		killTimer.Stop()
	}
	// 由主协程接管超时后的进程组宽限等待与 SIGKILL，避免 /bin/sh 提前退出取消对孤儿孙进程的 SIGKILL。
	pgidDone = true
	killMu.Unlock()
	if wasTimedOut {
		for {
			if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
				break
			}
			if !time.Now().Before(deadline) {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	// 放到后台还开着输出的子进程会一直占着管道：命令结束后最多再读 2 秒
	select {
	case <-read:
	case <-time.After(2 * time.Second):
	}
	pr.Close()
	<-read
	if wasTimedOut {
		return fmt.Errorf("超时（%s），已结束", humanDur(timeout))
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if st, ok := ee.Sys().(syscall.WaitStatus); ok && st.Signaled() {
			return fmt.Errorf("被信号 %v 结束", st.Signal())
		}
		return fmt.Errorf("退出码 %d", ee.ExitCode())
	}
	return err
}

// setPgid 命令自己一组；超时（ctx 结束）时结束整组。
func setPgid(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
}
