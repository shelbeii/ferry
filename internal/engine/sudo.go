package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/secret"
	"golang.org/x/crypto/ssh"
)

func (s *session) allowsSudo() bool {
	return s.sudo != "" && s.t != nil && s.t.SudoAuth != "disabled" && (s.t.Sudo || s.t.Plain)
}

func (s *session) passwordSudo() bool {
	return s.allowsSudo() && s.t.SudoAuth == "password"
}

func sudoNeedForTarget(t *config.Target, rejected bool) *secret.NeedError {
	return &secret.NeedError{
		Kind: secret.KindSudo, Target: t.Name, Rejected: rejected,
		Env: secret.SudoEnv(t.User, t.Host, t.Port), Account: secret.SudoAccount(t.User, t.Host, t.Port),
		Prompt: fmt.Sprintf("%s@%s:%d 的 sudo 密码", t.User, t.Host, t.Port),
	}
}

func (s *session) sudoNeed(rejected bool) *secret.NeedError {
	return sudoNeedForTarget(s.t, rejected)
}

func (s *session) sudoPassword() (string, error) {
	need := s.sudoNeed(false)
	v, source, err := secret.Lookup(func(key string) string {
		if v := s.e.getenv(key); v != "" {
			return v
		}
		return s.e.getenv(secret.SudoTargetEnv(s.t.Name))
	}, need.Env, need.Account)
	if err != nil {
		s.e.Rep.Warn("%v", err)
	}
	if source != secret.FromNone {
		return v, nil
	}
	// A standalone CLI command may open several SSH channels after one prompt.
	if s.e.Pool == nil {
		s.sudoMu.Lock()
		defer s.sudoMu.Unlock()
		if s.sudoPrompted != "" {
			return s.sudoPrompted, nil
		}
		if v, ok := s.e.Rep.Secret(need.Prompt + "："); ok && v != "" {
			s.sudoPrompted = v
			return v, nil
		}
	}
	return "", need
}

func sudoErrorForTarget(cn *conn, t *config.Target, err error) error {
	if errors.Is(err, remote.ErrSudoRejected) {
		if cn != nil {
			cn.sudoMu.Lock()
			cn.sudoPrompted = ""
			cn.sudoMu.Unlock()
		}
		return sudoNeedForTarget(t, true)
	}
	return err
}

func (s *session) sudoError(err error) error {
	return sudoErrorForTarget(s.conn, s.t, err)
}

func isPrivilegeError(err error) bool {
	var sudo *remote.SudoError
	var need *secret.NeedError
	return errors.As(err, &sudo) || (errors.As(err, &need) && need.Kind == secret.KindSudo)
}

func (s *session) runPriv(ctx context.Context, cmd string, stdin []byte, onLine func(string)) (remote.RunResult, error) {
	if s.sudo != "" && !s.allowsSudo() {
		return remote.RunResult{}, &remote.SudoError{Kind: "sudo-disabled", Message: "此目标未启用 sudo，无法执行需要提权的操作"}
	}
	if !s.passwordSudo() {
		res, err := s.c.RunContext(ctx, s.sudo+cmd, stdin, onLine)
		if s.sudo != "" && err == nil && res.Code != 0 {
			err = remote.ExplainSudoError(res.Stderr)
		}
		return res, err
	}
	res, err := s.c.RunSudo(ctx, cmd, stdin, s.sudoPassword, onLine)
	return res, s.sudoError(err)
}

func (s *session) outputPriv(ctx context.Context, cmd string) (string, remote.RunResult, error) {
	var out strings.Builder
	res, err := s.runPriv(ctx, cmd, nil, func(line string) { out.WriteString(line); out.WriteByte('\n') })
	return out.String(), res, err
}

var sudoFollowStopGrace = 2 * time.Second

// wrapSudoFollowCmd 在 sudoAuth: password（无 PTY）下为长驻跟随命令（tail -F / journalctl -f / docker logs -f）
// 提供可靠的生命周期绑定：保留父 stdin 为 fd 3，监听客户端关闭 stdin EOF 后向独立进程组（或子进程树）发送 SIGTERM/SIGKILL，
// 防止关闭实时日志后远端 root 进程、OpenSSH MaxSessions 槽位与客户端等待协程持续泄漏。
func wrapSudoFollowCmd(cmd string) string {
	return fmt.Sprintf(`exec 3<&0
use_pg=0
if command -v setsid >/dev/null 2>&1; then
  use_pg=1
  setsid sh -c %s </dev/null 3<&- &
else
  sh -c %s </dev/null 3<&- &
fi
child=$!
(
  sp=
  IFS= read -r _ <&3 2>/dev/null || :
  exec 3<&-
  if [ "$use_pg" = 1 ]; then
    kill -TERM -"$child" 2>/dev/null || kill -TERM "$child" 2>/dev/null || :
  else
    command -v pkill >/dev/null 2>&1 && pkill -TERM -P "$child" 2>/dev/null || :
    kill -TERM "$child" 2>/dev/null || :
  fi
  kill -0 -"$child" 2>/dev/null || kill -0 "$child" 2>/dev/null || exit 0
  trap '[ -n "$sp" ] && kill "$sp" 2>/dev/null || :' EXIT
  trap '[ -n "$sp" ] && kill "$sp" 2>/dev/null || :; exit 0' TERM
  sleep 1 & sp=$!
  wait "$sp" 2>/dev/null || :
  sp=
  if [ "$use_pg" = 1 ]; then
    kill -KILL -"$child" 2>/dev/null || kill -KILL "$child" 2>/dev/null || :
  else
    command -v pkill >/dev/null 2>&1 && pkill -KILL -P "$child" 2>/dev/null || :
    kill -KILL "$child" 2>/dev/null || :
  fi
) >/dev/null 2>&1 &
watcher=$!
exec 3<&-
wait "$child"
rc=$?
kill "$watcher" 2>/dev/null || :
wait "$watcher" 2>/dev/null || :
exit "$rc"`, shQuote(cmd), shQuote(cmd))
}

type sudoStopWriter struct {
	mu      sync.Mutex
	w       io.Writer
	stopped bool
}

func (w *sudoStopWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.w == nil {
		return len(p), nil
	}
	return w.w.Write(p)
}

func (w *sudoStopWriter) stop() {
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
}

func (s *session) streamSudoFollow(ctx context.Context, cmd string, out io.Writer) error {
	p, err := s.c.StartSudoPipe(ctx, wrapSudoFollowCmd(cmd), s.sudoPassword)
	if err != nil {
		return err
	}
	sw := &sudoStopWriter{w: out}
	var closeInOnce sync.Once
	closeIn := func() {
		closeInOnce.Do(func() {
			if p.In != nil {
				_ = p.In.Close()
			}
		})
	}
	done := make(chan error, 1)
	safe.Go("执行 sudo 跟随流式命令", func() {
		defer p.Close()
		_, copyErr := io.Copy(sw, p.Out)
		// 被跟随命令使用 </dev/null 运行，p.In 仅作为 watcher 的 EOF 停止信号；
		// stdout 结束后无论 copyErr 是否为 nil 都立即关闭 p.In，防止远端在退出收尾阶段等待 stdin 死锁。
		closeIn()
		if copyErr != nil {
			_ = p.Close()
		}
		werr := p.Wait()
		if ctx.Err() != nil {
			done <- remote.ErrCanceled
			return
		}
		var exit *ssh.ExitError
		if errors.As(werr, &exit) {
			werr = fmt.Errorf("退出码 %d：%s", exit.ExitStatus(), strings.TrimSpace(p.Stderr()))
		} else if werr == nil && s.c != nil {
			s.c.MarkOK()
		}
		done <- errors.Join(copyErr, werr)
	})
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		sw.stop()
		closeIn()
		timer := time.NewTimer(sudoFollowStopGrace)
		select {
		case <-done:
			timer.Stop()
			return remote.ErrCanceled
		case <-timer.C:
		}
		_ = p.Close()
		select {
		case <-done:
		case <-time.After(300 * time.Millisecond):
			safe.Go("回收已取消的 sudo 跟随会话", func() {
				select {
				case <-done:
					return
				case <-time.After(2 * time.Second):
				}
				if s.c != nil && s.c.Alive() && !s.c.OKWithin(2*time.Second) {
					_ = s.c.Ping(3 * time.Second)
				}
				<-done
			})
		}
		return remote.ErrCanceled
	}
}

func (s *session) streamPriv(cmd string, out io.Writer, pty bool, stop <-chan struct{}) error {
	if s.sudo != "" && !s.allowsSudo() {
		return &remote.SudoError{Kind: "sudo-disabled", Message: "此目标未启用 sudo，无法执行需要提权的操作"}
	}
	if !s.passwordSudo() {
		return s.c.Stream(s.sudo+cmd, out, pty, stop)
	}
	ctx, cancel := context.WithCancel(s.e.ctx())
	defer cancel()
	if stop != nil {
		safe.Go("监听 sudo 流式取消", func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		})
	}
	var err error
	if pty {
		err = s.streamSudoFollow(ctx, cmd, out)
	} else {
		err = s.c.StreamSudo(ctx, cmd, out, s.sudoPassword)
	}
	if errors.Is(err, remote.ErrCanceled) && stop != nil {
		select {
		case <-stop:
			return nil
		default:
		}
	}
	return s.sudoError(err)
}

func (s *session) runPrivilegeProbe(ctx context.Context, script string, onLine func(string)) (remote.RunResult, error) {
	if s.sudo != "" && (s.passwordSudo() || s.t.SudoAuth == "nopasswd") && (s.t.Sudo || s.t.Plain) {
		return s.runPriv(ctx, "sh -c "+shQuote("printf 'priv sudo\\n'; exec sh -s"), []byte(script), onLine)
	}
	if s.t.User != "root" && (s.t.SudoAuth == "disabled" || (!s.t.Plain && !s.t.Sudo)) {
		return s.c.RunContext(ctx, "printf 'priv none\\n'; exec sh -s", []byte(script), onLine)
	}
	return s.c.RunContext(ctx, privWrap, []byte(script), onLine)
}

// VerifySudoPassword verifies a new credential before it replaces the saved one.
// A server that already allows NOPASSWD may start the command without checking it.
func (e *Engine) VerifySudoPassword(target, password string) (bool, error) {
	t, err := e.File.Target(target)
	if err != nil {
		return false, err
	}
	if t.User == "root" || t.SudoAuth != "password" || (!t.Plain && !t.Sudo) {
		return false, errors.New("此目标没有启用 sudo 密码认证")
	}
	s, err := e.connectSSH(t)
	if err != nil {
		return false, err
	}
	defer s.close()
	used := false
	res, err := s.c.RunSudo(e.ctx(), "true", nil, func() (string, error) {
		used = true
		return password, nil
	}, nil)
	if err != nil {
		return false, s.sudoError(err)
	}
	if res.Code != 0 {
		return false, fmt.Errorf("验证 sudo 密码失败：%s", strings.TrimSpace(res.Stderr))
	}
	return used, nil
}
