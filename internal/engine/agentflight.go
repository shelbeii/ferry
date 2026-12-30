package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
)

// agentFlight 同一条连接上正在进行的 agent 检查/上传/安装任务：
//  1. 多个并发请求共用同一次准备，不再堵在锁上黑屏等待，也不重复上传；
//  2. 在常驻连接池（桌面版）下与单个前端读取的取消解耦：切服务器或切到「连接」页时后台继续上传，
//     切回来后立即接上实时进度；用户主动点击「断开」或连接关闭时立即中止；
//  3. 配备无进展看门狗（stall timeout）：只要持续有字节上传就不会误杀，彻底卡死才会中止并保留断点。
type agentFlight struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	err    error

	mu           sync.Mutex
	nextID       int
	subs         map[int]agentSub
	lastStep     string
	lastInfo     string
	lastProgress *agentProgress
	warns        []string

	stallMu    sync.Mutex
	stallTimer *time.Timer
	stalled    atomic.Bool
}

type agentSub struct {
	rep    Reporter
	getenv func(string) string
}

type agentProgress struct {
	label string
	done  int64
	total int64
}

var (
	agentFlightStallTimeout = 90 * time.Second
	agentFlightMaxTimeout   = 10 * time.Minute
	// testEnsureAgentHook 供单元测试替代真实远端 ensureAgent。
	testEnsureAgentHook func(e *Engine, s *session) error
)

func newAgentFlight(parent context.Context) *agentFlight {
	var ctx context.Context
	var cancel context.CancelFunc
	if agentFlightMaxTimeout > 0 {
		ctx, cancel = context.WithTimeout(parent, agentFlightMaxTimeout)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	fl := &agentFlight{
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
		subs:   map[int]agentSub{},
	}
	fl.touch()
	return fl
}

func (f *agentFlight) touch() {
	if agentFlightStallTimeout <= 0 {
		return
	}
	f.stallMu.Lock()
	defer f.stallMu.Unlock()
	if f.ctx.Err() != nil {
		return
	}
	if f.stallTimer != nil {
		f.stallTimer.Reset(agentFlightStallTimeout)
		return
	}
	f.stallTimer = time.AfterFunc(agentFlightStallTimeout, func() {
		f.stalled.Store(true)
		f.cancel()
	})
}

func (f *agentFlight) stopWatchdog() {
	f.stallMu.Lock()
	if f.stallTimer != nil {
		f.stallTimer.Stop()
		f.stallTimer = nil
	}
	f.stallMu.Unlock()
}

func (f *agentFlight) subscribe(rep Reporter, getenv func(string) string) int {
	f.mu.Lock()
	f.nextID++
	id := f.nextID
	f.subs[id] = agentSub{rep: rep, getenv: getenv}
	step, info := f.lastStep, f.lastInfo
	var prog *agentProgress
	if f.lastProgress != nil {
		cp := *f.lastProgress
		prog = &cp
	}
	warns := append([]string(nil), f.warns...)
	f.mu.Unlock()

	if rep != nil {
		if step != "" {
			rep.Step("%s", step)
		}
		if info != "" {
			rep.Info("%s", info)
		}
		if prog != nil {
			rep.Progress(prog.label, prog.done, prog.total)
		}
		for _, w := range warns {
			rep.Warn("%s", w)
		}
	}
	return id
}

func (f *agentFlight) unsubscribe(id int) {
	f.mu.Lock()
	delete(f.subs, id)
	f.mu.Unlock()
}

func (f *agentFlight) lookupEnv(fallback func(string) string, key string) string {
	f.mu.Lock()
	// 优先使用最新加入的调用方环境（例如用户在会话里刚输入的 sudo 密码）。
	maxID := 0
	for id := range f.subs {
		if id > maxID {
			maxID = id
		}
	}
	var getters []func(string) string
	if maxID > 0 && f.subs[maxID].getenv != nil {
		getters = append(getters, f.subs[maxID].getenv)
	}
	for id, sub := range f.subs {
		if id != maxID && sub.getenv != nil {
			getters = append(getters, sub.getenv)
		}
	}
	f.mu.Unlock()
	for _, g := range getters {
		if v := g(key); v != "" {
			return v
		}
	}
	if fallback != nil {
		return fallback(key)
	}
	return os.Getenv(key)
}

func (f *agentFlight) reporters() []Reporter {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Reporter, 0, len(f.subs))
	for _, sub := range f.subs {
		if sub.rep != nil {
			out = append(out, sub.rep)
		}
	}
	return out
}

// flightReporter 将 agentFlight 里的步骤、进度和警告实时广播给所有等待中的调用方。
type flightReporter struct {
	fl          *agentFlight
	interactive Reporter // 仅单次 CLI 模式用于交互询问密码/确认；常驻连接池下为 nil
}

func (r *flightReporter) Step(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.fl.touch()
	r.fl.mu.Lock()
	r.fl.lastStep = msg
	r.fl.mu.Unlock()
	for _, rep := range r.fl.reporters() {
		rep.Step("%s", msg)
	}
}

func (r *flightReporter) Info(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.fl.touch()
	r.fl.mu.Lock()
	r.fl.lastInfo = msg
	r.fl.mu.Unlock()
	for _, rep := range r.fl.reporters() {
		rep.Info("%s", msg)
	}
}

func (r *flightReporter) Warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.fl.touch()
	r.fl.mu.Lock()
	if len(r.fl.warns) < 8 {
		r.fl.warns = append(r.fl.warns, msg)
	}
	r.fl.mu.Unlock()
	for _, rep := range r.fl.reporters() {
		rep.Warn("%s", msg)
	}
}

func (r *flightReporter) Error(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.fl.touch()
	for _, rep := range r.fl.reporters() {
		rep.Error("%s", msg)
	}
}

func (r *flightReporter) Event(target string, ev proto.Event) {
	r.fl.touch()
	for _, rep := range r.fl.reporters() {
		rep.Event(target, ev)
	}
}

func (r *flightReporter) Progress(label string, done, total int64) {
	r.fl.touch()
	r.fl.mu.Lock()
	r.fl.lastProgress = &agentProgress{label: label, done: done, total: total}
	r.fl.mu.Unlock()
	for _, rep := range r.fl.reporters() {
		rep.Progress(label, done, total)
	}
}

func (r *flightReporter) BuildOutput() io.Writer { return io.Discard }

func (r *flightReporter) Confirm(prompt string) bool {
	if r.interactive != nil {
		return r.interactive.Confirm(prompt)
	}
	return false
}

func (r *flightReporter) Secret(prompt string) (string, bool) {
	if r.interactive != nil {
		return r.interactive.Secret(prompt)
	}
	return "", false
}

func (c *conn) hasAgent() bool {
	if c == nil {
		return false
	}
	c.agentMu.Lock()
	ok := c.agent != ""
	c.agentMu.Unlock()
	return ok
}

func (c *conn) agentPreparing() bool {
	if c == nil {
		return false
	}
	c.agentMu.Lock()
	busy := c.agentFlight != nil
	c.agentMu.Unlock()
	return busy
}

func (c *conn) cancelAgentFlight() {
	if c == nil {
		return
	}
	c.agentMu.Lock()
	fl := c.agentFlight
	c.agentMu.Unlock()
	if fl != nil && fl.cancel != nil {
		fl.cancel()
	}
}

// prepareAgentWithFlight 共享准备连接上的 agent：
// - 多个并发请求共用同一次准备并实时收到进度；
// - 常驻连接池（桌面版）下与单个前端读取的取消解耦，避免切服务器或 60s 读超时打断正在上传的 agent；
// - 一次性 CLI（Pool == nil）仍随调用方 ctx 立即取消。
func (s *session) prepareAgentWithFlight() error {
	if s.agent != "" {
		return s.checkTargetArch()
	}
	if s.e.Background {
		return ErrNotConnected
	}
	if s.e.DisableAgentInstall {
		// AI/MCP 禁装模式：若用户侧已有正在进行的准备任务则等待它完成，否则仅做只读检查。
		s.agentMu.Lock()
		if s.conn.agent != "" {
			s.agent, s.arch = s.conn.agent, s.conn.arch
			s.agentMu.Unlock()
			return s.checkTargetArch()
		}
		fl := s.conn.agentFlight
		s.agentMu.Unlock()
		if fl != nil {
			return s.waitAgentFlight(fl)
		}
		if err := s.runEnsureAgent(s.e, s); err != nil {
			return err
		}
		s.agentMu.Lock()
		s.conn.agent, s.conn.arch = s.agent, s.arch
		s.agentMu.Unlock()
		return s.checkTargetArch()
	}

	s.agentMu.Lock()
	if s.conn.agent != "" {
		s.agent, s.arch = s.conn.agent, s.conn.arch
		s.agentMu.Unlock()
		return s.checkTargetArch()
	}
	fl := s.conn.agentFlight
	if fl == nil {
		parent := context.Background()
		if s.e.Pool == nil {
			parent = s.e.ctx()
		}
		fl = newAgentFlight(parent)
		s.conn.agentFlight = fl
		holdRelease := s.e.Pool.holdConn(s.conn)

		flightEngine := *s.e
		flightEngine.Ctx = fl.ctx
		flightEngine.Background = false
		var interactive Reporter
		if s.e.Pool == nil {
			interactive = s.e.Rep
		}
		flightEngine.Rep = &flightReporter{fl: fl, interactive: interactive}
		baseGetenv := s.e.Getenv
		flightEngine.Getenv = func(k string) string { return fl.lookupEnv(baseGetenv, k) }

		var targetCopy *config.Target
		if s.t != nil {
			cp := *s.t
			targetCopy = &cp
		}
		flightSession := &session{conn: s.conn, e: &flightEngine, t: targetCopy, release: func() {}}

		safe.Go("准备服务器组件", func() {
			defer fl.stopWatchdog()
			defer fl.cancel()
			defer holdRelease()
			err := s.runEnsureAgent(&flightEngine, flightSession)
			if err != nil && fl.stalled.Load() {
				err = fmt.Errorf("准备服务器组件长时间无进展（%s），请检查网络后重试（已保留上传进度，重试可继续）", agentFlightStallTimeout.Round(time.Second))
			}
			s.agentMu.Lock()
			if err == nil {
				s.conn.agent, s.conn.arch = flightSession.agent, flightSession.arch
			}
			fl.err = err
			if s.conn.agentFlight == fl {
				s.conn.agentFlight = nil
			}
			s.agentMu.Unlock()
			close(fl.done)
		})
	}
	s.agentMu.Unlock()
	return s.waitAgentFlight(fl)
}

func (s *session) runEnsureAgent(e *Engine, fs *session) error {
	if hook := testEnsureAgentHook; hook != nil {
		return hook(e, fs)
	}
	return e.ensureAgent(fs)
}

func (s *session) waitAgentFlight(fl *agentFlight) error {
	subID := fl.subscribe(s.e.Rep, s.e.Getenv)
	defer fl.unsubscribe(subID)
	select {
	case <-fl.done:
		if fl.err != nil {
			return fl.err
		}
		s.readAgent()
		return s.checkTargetArch()
	case <-s.e.ctx().Done():
		return ErrCanceled
	}
}

func (s *session) checkTargetArch() error {
	if s.t != nil && s.t.Arch != "" && s.t.Arch != s.arch {
		return fmt.Errorf("目标 %s 配置的 arch 是 %s，服务器实际是 %s", s.t.Name, s.t.Arch, s.arch)
	}
	return nil
}

// ---------------------------------------------------------------- 可续传的 agent 多路上传

// agentStage 不可变暂存描述：发布进 agentStages 后不得原地改写字段，避免跨连接并发数据竞争。
type agentStage struct {
	stageDir   string
	remotePath string
	state      *remote.UploadState
}

type agentStageEntry struct {
	stage     *agentStage
	updatedAt time.Time
}

const (
	agentStageTTL   = 30 * time.Minute
	agentStageLimit = 64
	agentMaxStreams = 4
)

var (
	agentStageMu sync.Mutex
	agentStages  = map[string]agentStageEntry{}
)

func agentStageKey(s *session, sha, ext string) string {
	short := sha[:min(12, len(sha))]
	fp := ""
	if s.c != nil {
		fp = s.c.HostFingerprint
	}
	if s.t != nil {
		var f *config.File
		if s.e != nil {
			f = s.e.File
		}
		return fmt.Sprintf("%s|%s|%s|%s", poolKey(f, s.t), fp, short, ext)
	}
	return fmt.Sprintf("%s|%s|%s|%s|%s", s.label, fp, strings.TrimSpace(s.opts.ProxyURL), short, ext)
}

func getAgentStage(key string) *agentStage {
	now := time.Now()
	agentStageMu.Lock()
	defer agentStageMu.Unlock()
	ent, ok := agentStages[key]
	if !ok {
		return nil
	}
	if now.Sub(ent.updatedAt) > agentStageTTL {
		delete(agentStages, key)
		return nil
	}
	ent.updatedAt = now
	agentStages[key] = ent
	return ent.stage
}

func putAgentStage(key string, st *agentStage) {
	now := time.Now()
	agentStageMu.Lock()
	defer agentStageMu.Unlock()
	if len(agentStages) >= agentStageLimit {
		for k, v := range agentStages {
			if now.Sub(v.updatedAt) > agentStageTTL {
				delete(agentStages, k)
			}
		}
		if len(agentStages) >= agentStageLimit {
			clear(agentStages)
		}
	}
	agentStages[key] = agentStageEntry{stage: st, updatedAt: now}
}

func clearAgentStage(key string) {
	agentStageMu.Lock()
	delete(agentStages, key)
	agentStageMu.Unlock()
}

func clearAgentStageIf(key, stageDir string) {
	agentStageMu.Lock()
	if ent, ok := agentStages[key]; ok && (stageDir == "" || ent.stage.stageDir == stageDir) {
		delete(agentStages, key)
	}
	agentStageMu.Unlock()
}

func agentUploadStreams(configured int, size int64) int {
	if size < 1<<20 {
		return 1
	}
	if configured == 1 {
		return 1
	}
	if configured <= 0 {
		return agentMaxStreams
	}
	return min(configured, agentMaxStreams)
}

// uploadAgent 将压缩后的 agent 上传到远端 0700 私有暂存目录。
// 支持多路并行与按片断点续传：网络抖动、超时或切页中断时不删 .part，下次接着传剩下的切片。
func (e *Engine) uploadAgent(s *session, sha string, data []byte, ext string) (stageDir, remotePath, stageKey string, err error) {
	tmpLocal, err := os.CreateTemp(appdir.TempDir(), "agent-*")
	if err != nil {
		return "", "", "", err
	}
	defer os.Remove(tmpLocal.Name())
	if _, err := tmpLocal.Write(data); err != nil {
		tmpLocal.Close()
		return "", "", "", err
	}
	if err := tmpLocal.Close(); err != nil {
		return "", "", "", err
	}

	total := int64(len(data))
	stageKey = agentStageKey(s, sha, ext)
	st := getAgentStage(stageKey)
	if st != nil {
		if !s.c.HasPrivateDir(st.stageDir) {
			clearAgentStageIf(stageKey, st.stageDir)
			st = nil
		} else if st.state.Done() == total {
			if s.c.HasRemoteFile(st.remotePath, total) {
				e.Rep.Progress("agent", total, total)
				return st.stageDir, st.remotePath, stageKey, nil
			}
			// 远端完整文件已被清理：构造新的不可变 agentStage 重置断点，避免并发写共享 st.state 产生数据竞争
			st = &agentStage{
				stageDir:   st.stageDir,
				remotePath: st.remotePath,
				state:      &remote.UploadState{},
			}
			putAgentStage(stageKey, st)
		}
	}
	if st == nil {
		dir := "/tmp/ferry-agent-stage-" + strings.ToLower(rand.Text()[:12])
		if mkErr := s.c.MakePrivateDir(dir); mkErr != nil {
			// 远端不支持 SFTP Mkdir/Chmod 0700 时退回原单文件上传（仍走临时文件）
			fallback := fmt.Sprintf("/tmp/ferry-agent-%s-%s%s", sha[:min(12, len(sha))], filepath.Base(tmpLocal.Name()), ext)
			err = s.c.UploadContext(e.ctx(), tmpLocal.Name(), fallback, 0o700, func(done, _ int64) {
				e.Rep.Progress("agent", done, total)
			})
			return "", fallback, "", err
		}
		st = &agentStage{
			stageDir:   dir,
			remotePath: path.Join(dir, "ferry-agent-"+sha[:min(12, len(sha))]+ext),
			state:      &remote.UploadState{},
		}
		putAgentStage(stageKey, st)
	}

	uploadStreams := e.Settings.Connect.UploadStreams
	if s.t != nil && s.t.UploadStreams > 0 {
		uploadStreams = s.t.UploadStreams
	}
	streams := agentUploadStreams(uploadStreams, total)
	if e.uploadStreamLimit > 0 {
		streams = min(streams, e.uploadStreamLimit)
	}
	if s.opts.Host == "" {
		streams = 1
	}

	const maxAttempts = 2
	for attempt := 0; attempt <= maxAttempts; attempt++ {
		if e.ctx().Err() != nil {
			return st.stageDir, st.remotePath, stageKey, ErrCanceled
		}
		if prev := st.state.Done(); prev > 0 && prev < total {
			e.Rep.Info("继续上传服务器端组件 agent（已传 %s / %s）", humanBytes(prev), humanBytes(total))
			e.Rep.Progress("agent", prev, total)
		}

		useStreams := streams
		if attempt > 0 {
			useStreams = 1
		}
		send := func() error {
			var cached []*remote.Client
			if useStreams > 1 && s.conn != nil {
				cached = s.conn.takeUploadExtras(useStreams - 1)
			}
			opts := s.opts
			opts.OnNewHostKey = nil
			if opts.Timeout == 0 || opts.Timeout > 8*time.Second {
				opts.Timeout = 8 * time.Second
			}
			uopts := remote.UploadOptions{
				Extra:      cached,
				MaxStreams: useStreams,
				OnExtraDone: func(c *remote.Client, healthy bool) {
					if s.conn != nil {
						s.conn.releaseUploadExtra(c, healthy && e.Pool != nil && e.uploadStreamLimit == 0)
					} else if c != nil {
						c.Close()
					}
				},
			}
			if useStreams > 1 && opts.Host != "" {
				uopts.DialExtra = func(dctx context.Context) (*remote.Client, error) {
					ec, derr := remote.DialContext(dctx, opts)
					if derr != nil {
						return nil, derr
					}
					if s.conn != nil {
						s.conn.trackUploadExtra(ec)
					}
					return ec, nil
				}
			}

			var progMu sync.Mutex
			var lastEmit time.Time
			return remote.UploadParallelWithOptions(e.ctx(), s.c, uopts, []remote.UploadItem{{
				Local:  tmpLocal.Name(),
				Remote: st.remotePath,
				Mode:   0o700,
				Size:   total,
			}}, st.state, func(done int64, _ string) {
				progMu.Lock()
				defer progMu.Unlock()
				if time.Since(lastEmit) < 150*time.Millisecond && done < total {
					return
				}
				lastEmit = time.Now()
				e.Rep.Progress("agent", done, total)
			})
		}
		var uerr error
		if e.uploadStreamLimit > 0 {
			uerr = sharedUploads.run(e.ctx(), useStreams, false, send)
		} else {
			uerr = send()
		}
		if uerr == nil {
			e.Rep.Progress("agent", total, total)
			return st.stageDir, st.remotePath, stageKey, nil
		}
		if errors.Is(uerr, remote.ErrCanceled) || e.ctx().Err() != nil {
			return st.stageDir, st.remotePath, stageKey, ErrCanceled
		}
		if !remote.ConnLost(uerr) || attempt == maxAttempts || !s.c.Alive() {
			if !remote.ConnLost(uerr) {
				clearAgentStageIf(stageKey, st.stageDir)
			}
			return st.stageDir, st.remotePath, stageKey, uerr
		}
		// 连接抖动：保留 .part 与已完成切片，降回单路重试续传
		streams = 1
		s.c.ResetSFTP()
		select {
		case <-time.After(time.Second):
		case <-e.ctx().Done():
			return st.stageDir, st.remotePath, stageKey, ErrCanceled
		}
	}
	return st.stageDir, st.remotePath, stageKey, errors.New("上传 agent 失败")
}

// parseInstalledAgentOutput 从合并后的安装脚本输出中解析 agent version 与执行耗时。
func parseInstalledAgentOutput(out string) (version, took string, ok bool) {
	_, rest, found := strings.Cut(out, "@@version\n")
	if !found {
		return "", "", false
	}
	version, took, _ = strings.Cut(rest, "@@took ")
	return strings.TrimSpace(version), strings.TrimSpace(took), true
}
