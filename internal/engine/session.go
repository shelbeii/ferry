package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"

	"github.com/captain/ferry/internal/agentbin"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/secret"
)

// AgentDir 服务器上存放 agent 的默认目录（root 所有的系统目录，避免被普通用户替换后以 root 执行）；目标可以用 ferryDir 改。
const AgentDir = config.DefaultFerryDir

// conn 到一台服务器的连接及其上已确认的 agent。ferry serve 里会被多个请求复用。
type conn struct {
	c            *remote.Client
	sudo         string
	agent        string
	arch         string
	agentMu      sync.Mutex     // 保护已经校验过的 agent 路径、架构与进行中的 agentFlight
	agentFlight  *agentFlight   // 正在准备 agent 的共享任务（常驻池下与单次读取解耦）
	opts         remote.Options // 多路上传时用同样的参数（含已取得的密码）再建连接
	label        string         // user@host:port
	sudoMu       sync.Mutex
	sudoPrompted string // 仅单次 CLI 运行的交互式输入
	// ferryDir 服务器上 ferry 组件的目录（agent、运行环境）
	ferryDir string
	// broken 上一次在它上面的操作因连接问题失败：下次复用前先确认还能用
	broken     atomic.Bool
	sftpServer atomic.Pointer[string] // OpenSSH helper discovered on this connection

	// 常驻的 agent（见 agentserve.go）
	srvMu       sync.Mutex
	srv         *agentServer
	srvStarting *srvStartFlight
	srvFailedAt time.Time

	// 「服务器信息」上次读到的 CPU 计数：下次和它比，不用在服务器上等一秒再读
	cpuMu   sync.Mutex
	cpuPrev []string
	cpuAt   time.Time

	// 缓存的 /etc/os-release 摘要：同一条 SSH 连接内复用，避免每轮 AI 对话重复 SSH 或偶发失败击穿 Prompt 缓存
	osMu     sync.Mutex
	osLoaded bool
	osInfo   string

	// 本次建连实际解密过的加密私钥路径（供卸载防火墙认证识别是否经由加密磁盘私钥而非 ssh-agent 登录）
	unlockedKeys []string

	// 提权 SFTP 会话缓存：仅在显式 FileSudo 且非 readOnly 时复用，与普通登录 SFTP 物理隔离，空闲自动关闭
	sudoSftpMu   sync.Mutex
	sudoSftp     *sudoSftpEntry
	sudoSftpIdle time.Duration

	// 按文件操作身份缓存主目录（登录用户 / sudo:root 各自独立），减少每次 ListDir 的 SFTP REALPATH(".")
	homeMu    sync.Mutex
	homeCache map[string]string

	// 缓存 /etc/passwd 与 /etc/group 的 UID/GID -> 名称映射，同一连接只读一次
	idMapMu     sync.Mutex
	idMapLoaded bool
	uidNames    map[uint32]string
	gidNames    map[uint32]string

	// 额外上传连接短时复用池：常驻连接池（桌面版）下连续部署免重复 SSH 握手，空闲 60 秒自动关闭
	uploadPoolMu    sync.Mutex
	uploadPool      []*remote.Client
	uploadPoolTimer *time.Timer
	uploadPoolIdle  time.Duration
	uploadActive    map[*remote.Client]struct{}
	speedActive     map[*remote.Client]struct{}
}

const (
	defaultSudoSftpIdle   = 2 * time.Minute
	defaultUploadPoolIdle = 60 * time.Second
	maxCachedUploadExtras = 6
)

// close 关闭连接及其上缓存的提权 SFTP、进行中的 agent 准备、额外上传连接和常驻 agent。
func (c *conn) close() {
	if c == nil {
		return
	}
	c.cancelAgentFlight()
	c.closeUploadPool()
	c.closeSudoFiles()
	c.srvMu.Lock()
	srv := c.srv
	c.srv = nil
	starting := c.srvStarting
	c.srvStarting = nil
	c.srvMu.Unlock()
	if starting != nil {
		starting.cancelStart()
	}
	if srv != nil {
		srv.close()
	}
	if c.c != nil {
		c.c.Close()
	}
}

func (c *conn) uploadPoolIdleDuration() time.Duration {
	if c.uploadPoolIdle > 0 {
		return c.uploadPoolIdle
	}
	return defaultUploadPoolIdle
}

// takeUploadExtras 从短时缓存取出最多 n 条仍存活的额外上传连接，立刻投入传输（0 握手等待）。
func (c *conn) takeUploadExtras(n int) []*remote.Client {
	if c == nil || n <= 0 {
		return nil
	}
	c.uploadPoolMu.Lock()
	defer c.uploadPoolMu.Unlock()
	if c.uploadPoolTimer != nil {
		c.uploadPoolTimer.Stop()
		c.uploadPoolTimer = nil
	}
	var out []*remote.Client
	var remain []*remote.Client
	for _, cl := range c.uploadPool {
		if cl == nil || !cl.Alive() {
			if cl != nil {
				go cl.Close()
			}
			continue
		}
		if len(out) < n {
			out = append(out, cl)
		} else {
			remain = append(remain, cl)
		}
	}
	c.uploadPool = remain
	if len(out) > 0 {
		if c.uploadActive == nil {
			c.uploadActive = map[*remote.Client]struct{}{}
		}
		for _, cl := range out {
			c.uploadActive[cl] = struct{}{}
		}
	}
	if len(c.uploadPool) > 0 {
		c.armUploadPoolTimerLocked()
	}
	return out
}

// trackUploadExtra 登记后台新建立的活跃上传连接（供 ferry who 识别为 ferry-pool）。
func (c *conn) trackUploadExtra(cl *remote.Client) {
	if c == nil || cl == nil {
		return
	}
	c.uploadPoolMu.Lock()
	if c.uploadActive == nil {
		c.uploadActive = map[*remote.Client]struct{}{}
	}
	c.uploadActive[cl] = struct{}{}
	c.uploadPoolMu.Unlock()
}

// releaseUploadExtra 上传结束后归还额外连接：keep 为 true 且健康时短时保活，否则立即关闭。
func (c *conn) releaseUploadExtra(cl *remote.Client, keep bool) {
	if cl == nil {
		return
	}
	if c == nil {
		cl.Close()
		return
	}
	c.uploadPoolMu.Lock()
	delete(c.uploadActive, cl)
	if !keep || !cl.Alive() || (c.c != nil && !c.c.Alive()) || len(c.uploadPool) >= maxCachedUploadExtras {
		c.uploadPoolMu.Unlock()
		cl.Close()
		return
	}
	c.uploadPool = append(c.uploadPool, cl)
	c.armUploadPoolTimerLocked()
	c.uploadPoolMu.Unlock()
}

func (c *conn) armUploadPoolTimerLocked() {
	if c.uploadPoolTimer != nil {
		c.uploadPoolTimer.Stop()
	}
	d := c.uploadPoolIdleDuration()
	c.uploadPoolTimer = time.AfterFunc(d, func() {
		c.closeUploadPool()
	})
}

func (c *conn) closeUploadPool() {
	if c == nil {
		return
	}
	c.uploadPoolMu.Lock()
	if c.uploadPoolTimer != nil {
		c.uploadPoolTimer.Stop()
		c.uploadPoolTimer = nil
	}
	cached := c.uploadPool
	c.uploadPool = nil
	c.uploadPoolMu.Unlock()
	for _, cl := range cached {
		if cl != nil {
			cl.Close()
		}
	}
}

// uploadExtraLocalPorts 返回正在参与或短时保活的额外上传连接的本机源端口（供 ferry who 归类）。
func (c *conn) uploadExtraLocalPorts() []int {
	if c == nil {
		return nil
	}
	c.uploadPoolMu.Lock()
	defer c.uploadPoolMu.Unlock()
	if len(c.uploadPool) == 0 && len(c.uploadActive) == 0 {
		return nil
	}
	ports := make([]int, 0, len(c.uploadPool)+len(c.uploadActive))
	for _, cl := range c.uploadPool {
		if cl != nil && cl.Alive() {
			if p := cl.LocalPort(); p > 0 {
				ports = append(ports, p)
			}
		}
	}
	for cl := range c.uploadActive {
		if cl != nil && cl.Alive() {
			if p := cl.LocalPort(); p > 0 {
				ports = append(ports, p)
			}
		}
	}
	return ports
}

// trackSpeedExtra 登记正在执行网络测速的临时连接（供 ferry who 识别为 ferry-pool）。
func (c *conn) trackSpeedExtra(cl *remote.Client) {
	if c == nil || cl == nil {
		return
	}
	c.uploadPoolMu.Lock()
	if c.speedActive == nil {
		c.speedActive = map[*remote.Client]struct{}{}
	}
	c.speedActive[cl] = struct{}{}
	c.uploadPoolMu.Unlock()
}

// untrackSpeedExtras 测速结束后移除临时连接登记。
func (c *conn) untrackSpeedExtras(list []*remote.Client) {
	if c == nil || len(list) == 0 {
		return
	}
	c.uploadPoolMu.Lock()
	for _, cl := range list {
		delete(c.speedActive, cl)
	}
	c.uploadPoolMu.Unlock()
}

// speedExtraLocalPorts 返回正在测速的临时连接的本机源端口（供 ferry who 归类）。
func (c *conn) speedExtraLocalPorts() []int {
	if c == nil {
		return nil
	}
	c.uploadPoolMu.Lock()
	defer c.uploadPoolMu.Unlock()
	if len(c.speedActive) == 0 {
		return nil
	}
	ports := make([]int, 0, len(c.speedActive))
	for cl := range c.speedActive {
		if cl != nil && cl.Alive() {
			if p := cl.LocalPort(); p > 0 {
				ports = append(ports, p)
			}
		}
	}
	return ports
}

type sudoSftpEntry struct {
	fc      *remote.FileClient
	closeFn func()
	users   int
	failed  bool
	timer   *time.Timer
}

func (c *conn) closeSudoFiles() {
	c.sudoSftpMu.Lock()
	ent := c.sudoSftp
	c.sudoSftp = nil
	var cl func()
	if ent != nil {
		if ent.timer != nil {
			ent.timer.Stop()
			ent.timer = nil
		}
		ent.failed = true
		cl = ent.closeFn
		ent.closeFn = nil
	}
	c.sudoSftpMu.Unlock()
	if cl != nil {
		cl()
	}
}

func (c *conn) acquireSudoFiles(open func() (*remote.FileClient, func(), error)) (*remote.FileClient, func(failed bool), error) {
	var staleClose func()
	c.sudoSftpMu.Lock()
	if ent := c.sudoSftp; ent != nil {
		if !ent.failed && ent.fc.Alive() && (c.c == nil || c.c.Alive()) {
			if ent.timer != nil {
				ent.timer.Stop()
				ent.timer = nil
			}
			ent.users++
			c.sudoSftpMu.Unlock()
			return ent.fc, c.releaseSudoFiles(ent), nil
		}
		// 缓存的提权 SFTP 管道已失效或待驱逐：从缓存摘除，无在途用户时立刻关闭，否则由最后一位用户释放时关闭
		if ent.timer != nil {
			ent.timer.Stop()
			ent.timer = nil
		}
		ent.failed = true
		c.sudoSftp = nil
		if ent.users == 0 {
			staleClose = ent.closeFn
			ent.closeFn = nil
		}
	}
	c.sudoSftpMu.Unlock()
	if staleClose != nil {
		staleClose()
	}

	f, closeFn, err := open()
	if err != nil {
		return nil, nil, err
	}
	var oldClose func()
	c.sudoSftpMu.Lock()
	if existing := c.sudoSftp; existing != nil && !existing.failed && existing.fc.Alive() && (c.c == nil || c.c.Alive()) {
		// 并发下已有另一协程建好，复用已有会话并关闭刚建的多余副本
		if existing.timer != nil {
			existing.timer.Stop()
			existing.timer = nil
		}
		existing.users++
		c.sudoSftpMu.Unlock()
		if closeFn != nil {
			closeFn()
		}
		return existing.fc, c.releaseSudoFiles(existing), nil
	}
	if old := c.sudoSftp; old != nil {
		if old.timer != nil {
			old.timer.Stop()
			old.timer = nil
		}
		old.failed = true
		if old.users == 0 {
			oldClose = old.closeFn
			old.closeFn = nil
		}
	}
	ent := &sudoSftpEntry{fc: f, closeFn: closeFn, users: 1}
	c.sudoSftp = ent
	c.sudoSftpMu.Unlock()
	if oldClose != nil {
		oldClose()
	}
	return f, c.releaseSudoFiles(ent), nil
}

func (c *conn) releaseSudoFiles(ent *sudoSftpEntry) func(failed bool) {
	var once sync.Once
	return func(failed bool) {
		once.Do(func() {
			var toClose func()
			c.sudoSftpMu.Lock()
			if ent.users > 0 {
				ent.users--
			}
			bad := failed || !ent.fc.Alive() || (c.c != nil && !c.c.Alive())
			if bad {
				ent.failed = true
				if c.sudoSftp == ent {
					if ent.timer != nil {
						ent.timer.Stop()
						ent.timer = nil
					}
					c.sudoSftp = nil
				}
			}
			if ent.users == 0 {
				if ent.failed || c.sudoSftp != ent {
					if ent.timer != nil {
						ent.timer.Stop()
						ent.timer = nil
					}
					toClose = ent.closeFn
					ent.closeFn = nil
				} else {
					idle := c.sudoSftpIdle
					if idle <= 0 {
						idle = defaultSudoSftpIdle
					}
					if ent.timer != nil {
						ent.timer.Stop()
					}
					ent.timer = time.AfterFunc(idle, func() {
						var cl func()
						c.sudoSftpMu.Lock()
						if c.sudoSftp == ent && ent.users == 0 {
							c.sudoSftp = nil
							ent.timer = nil
							cl = ent.closeFn
							ent.closeFn = nil
						}
						c.sudoSftpMu.Unlock()
						if cl != nil {
							cl()
						}
					})
				}
			}
			c.sudoSftpMu.Unlock()
			if toClose != nil {
				toClose()
			}
		})
	}
}

func (c *conn) cachedHome(identity string, get func() (string, error)) (string, error) {
	c.homeMu.Lock()
	if h := c.homeCache[identity]; h != "" {
		c.homeMu.Unlock()
		return h, nil
	}
	c.homeMu.Unlock()
	h, err := get()
	if err != nil {
		return "", err
	}
	if h != "" {
		c.homeMu.Lock()
		if c.homeCache == nil {
			c.homeCache = map[string]string{}
		}
		c.homeCache[identity] = h
		c.homeMu.Unlock()
	}
	return h, nil
}

func (c *conn) cachedUserGroups(ctx context.Context, load func(context.Context) (map[uint32]string, map[uint32]string)) (map[uint32]string, map[uint32]string) {
	if c == nil {
		return load(ctx)
	}
	c.idMapMu.Lock()
	if c.idMapLoaded {
		u, g := c.uidNames, c.gidNames
		c.idMapMu.Unlock()
		return u, g
	}
	c.idMapMu.Unlock()
	u, g := load(ctx)
	if ctx.Err() != nil {
		return u, g
	}
	c.idMapMu.Lock()
	if !c.idMapLoaded {
		c.uidNames, c.gidNames = u, g
		c.idMapLoaded = true
	}
	u, g = c.uidNames, c.gidNames
	c.idMapMu.Unlock()
	return u, g
}

func (c *conn) osRelease() string {
	if c == nil || c.c == nil {
		return ""
	}
	c.osMu.Lock()
	if c.osLoaded {
		v := c.osInfo
		c.osMu.Unlock()
		return v
	}
	c.osMu.Unlock()
	out, _, err := c.c.Output("cat /etc/os-release 2>/dev/null | grep -E '^(PRETTY_NAME|ID|VERSION_ID)='")
	if err != nil {
		return ""
	}
	info := strings.Join(strings.Fields(strings.ReplaceAll(out, "\n", " ")), " ")
	c.osMu.Lock()
	c.osInfo = info
	c.osLoaded = true
	c.osMu.Unlock()
	return info
}

func (c *conn) cpuSample() ([]string, time.Time) {
	c.cpuMu.Lock()
	defer c.cpuMu.Unlock()
	return c.cpuPrev, c.cpuAt
}

func (c *conn) setCPUSample(lines []string) {
	c.cpuMu.Lock()
	defer c.cpuMu.Unlock()
	if len(lines) > 0 {
		c.cpuPrev, c.cpuAt = lines, time.Now()
	}
}

// remoteAgentPID 返回该连接上常驻 agent 在服务器上的 PID（未启动或未收到握手时为 0）。
func (c *conn) remoteAgentPID() int {
	if c == nil {
		return 0
	}
	c.srvMu.Lock()
	srv := c.srv
	c.srvMu.Unlock()
	if srv == nil || !srv.alive() {
		return 0
	}
	return int(srv.remotePID.Load())
}

// session 一次操作对一个目标的使用：连接（可能是复用的）+ 本次请求的引擎（输出、配置）。
type session struct {
	*conn
	e            *Engine
	t            *config.Target
	release      func()
	agent        string
	arch         string
	fileIdentity string
	reconMu      sync.Mutex
	closed       bool
}

// connect 取得到目标的连接：有连接池时复用，否则新建（用完关闭）。
// 若复用的连接刚进入半开黑洞导致准备 agent 失败，在常驻连接池下自动丢弃旧连接并透明重连一次。
func (e *Engine) connect(t *config.Target) (*session, error) {
	if !t.Plain && t.User != "root" && (!t.Sudo || t.SudoAuth == "disabled") {
		return nil, fmt.Errorf("目标 %s 用 %s 登录：agent 需要 root，请设置 sudo: true，并选择服务器支持的 sudo 认证方式", t.Name, t.User)
	}
	for attempt := range 2 {
		s, err := e.connectSSH(t)
		if err != nil || t.Plain {
			return s, err
		}
		err = s.prepareAgent()
		if err == nil {
			return s, nil
		}
		if attempt == 0 && s.canAutoReconnect() && (!s.c.Alive() || remote.ConnLost(err)) {
			label := s.label
			s.broken.Store(true)
			s.c.Abort()
			s.close()
			e.Rep.Info("到 %s 的连接已断开，正在重新连接…", label)
			continue
		}
		if errors.Is(err, remote.ErrCanceled) && !s.c.OKWithin(reuseCheckAfter) {
			s.broken.Store(true)
		} else if !s.c.Alive() || remote.ConnLost(err) {
			s.broken.Store(true)
		}
		s.close()
		return nil, err
	}
	return nil, errors.New("连接已断开")
}

// connectSSH only authenticates the transport. It also reuses connections that
// already have a verified agent, without requiring the agent to open SSH.
func (e *Engine) connectSSH(t *config.Target) (*session, error) {
	var cn *conn
	var release func()
	var err error
	if e.Pool != nil {
		cn, release, err = e.Pool.Acquire(e, t)
	} else {
		e.Rep.Step("连接 %s（%s）", t.Name, targetConnDesc(t))
		cn, err = e.dial(t)
		if err == nil {
			release = func() { cn.close() }
		}
	}
	if err != nil {
		return nil, err
	}
	s := &session{conn: cn, e: e, t: t, release: release}
	if !t.Plain {
		s.readAgent()
	}
	return s, nil
}

func (s *session) readAgent() {
	s.agentMu.Lock()
	s.agent, s.arch = s.conn.agent, s.conn.arch
	s.agentMu.Unlock()
}

func (s *session) prepareAgent() error {
	return s.prepareAgentWithFlight()
}

// dial 新建 SSH 连接。
func (e *Engine) dial(t *config.Target) (*conn, error) {
	return e.dialCtx(e.ctx(), t)
}

func (e *Engine) dialCtx(ctx context.Context, t *config.Target) (*conn, error) {
	if _, err := poolKeyStrict(e.File, t); err != nil {
		return nil, err
	}
	sudo := ""
	if t.User != "root" {
		sudo = "sudo -n -u root "
	}
	cred := e.credentials(t)
	opts := e.dialOptions(t, cred)
	c, err := remote.DialContext(ctx, opts)
	if err != nil {
		return nil, cred.translate(err)
	}
	cred.offerRemember()
	if cred.missingKey != "" {
		e.Rep.Warn("这台电脑上没有私钥 %s，用默认私钥或 ssh-agent 登录了；可以在本机设置里改成这台电脑上的私钥", cred.missingKey)
	}
	cn := &conn{c: c, sudo: sudo, opts: opts, label: fmt.Sprintf("%s@%s:%d", t.User, t.Host, t.Port), ferryDir: t.FerryDir, unlockedKeys: cred.usedEncryptedKeys()}
	if cn.ferryDir == "" {
		cn.ferryDir = AgentDir
	}
	return cn, nil
}

func identity(f *config.File, t *config.Target) string {
	if f == nil || t == nil || t.IdentityFile == "" {
		return ""
	}
	return f.ExpandTargetIdentity(t)
}

func (s *session) close() {
	s.reconMu.Lock()
	s.closed = true
	rel := s.release
	s.release = func() {}
	s.reconMu.Unlock()
	if rel != nil {
		rel()
	}
}

// snapshot 在 reconMu 保护下拷贝当前会话的连接与 agent 视图，
// 确保单次请求执行期间即使并发发生 reconnectFrom 也不会无锁读写 s.conn / s.agent / s.arch 或跨连接解错 srvMu。
func (s *session) snapshot() *session {
	s.reconMu.Lock()
	defer s.reconMu.Unlock()
	return &session{
		conn:         s.conn,
		e:            s.e,
		t:            s.t,
		release:      func() {},
		agent:        s.agent,
		arch:         s.arch,
		fileIdentity: s.fileIdentity,
	}
}

// currentConn 在互斥锁保护下读取当前底层连接，避免并发 reconnect 时无锁竞态。
func (s *session) currentConn() *conn {
	s.reconMu.Lock()
	defer s.reconMu.Unlock()
	return s.conn
}

// reconnect 连接断了：换一条新连接（连接池里的旧连接作废），本次操作接着用 s。
// 使用互斥锁与连接代次 singleflight，且仅在新连接建立成功后才替换并释放旧连接，避免并发竞态与引用泄漏。
func (s *session) reconnect() error {
	return s.reconnectFrom(s.currentConn())
}

func (s *session) reconnectFrom(failedConn *conn) error {
	s.reconMu.Lock()
	defer s.reconMu.Unlock()
	if s.closed {
		return errors.New("会话已关闭")
	}
	if failedConn != nil && s.conn != failedConn && s.conn != nil && s.conn.c != nil && s.conn.c.Alive() {
		return nil
	}
	oldConn := s.conn
	oldRelease := s.release
	if oldConn != nil {
		oldConn.broken.Store(true)
		if oldConn.c != nil {
			oldConn.c.Abort()
		}
	}
	ns, err := s.e.connect(s.t)
	if err != nil {
		return err
	}
	if s.closed {
		if ns.release != nil {
			ns.release()
		}
		return errors.New("会话已关闭")
	}
	s.conn, s.release, s.agent, s.arch = ns.conn, ns.release, ns.agent, ns.arch
	if oldRelease != nil {
		oldRelease()
	}
	return nil
}

func (s *session) canAutoReconnect() bool {
	return s.e != nil && s.e.Pool != nil && !s.e.Background && s.e.ctx().Err() == nil
}

// defaultCompressedAgentTTL 压缩后的 agent 在最后一次使用后保留的时间（约 6–8 MB）：
// 多目标并发部署或短时重试零重复压缩，空闲超时后自动释放回 GC，避免常驻进程长期白占内存。
const defaultCompressedAgentTTL = 10 * time.Minute

type compressedAgentEntry struct {
	data  []byte
	timer *time.Timer
}

type compressedAgentCall struct {
	done chan struct{}
	data []byte
}

type compressedAgentCache struct {
	mu       sync.Mutex
	ttl      time.Duration // 0 时使用 defaultCompressedAgentTTL；<0 禁用缓存
	entries  map[string]*compressedAgentEntry
	inflight map[string]*compressedAgentCall
}

func (c *compressedAgentCache) effectiveTTLLocked() time.Duration {
	if c.ttl == 0 {
		return defaultCompressedAgentTTL
	}
	return c.ttl
}

func (c *compressedAgentCache) evict(key string, target *compressedAgentEntry) {
	c.mu.Lock()
	if c.entries[key] == target {
		delete(c.entries, key)
	}
	c.mu.Unlock()
}

func (c *compressedAgentCache) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	data := e.data
	if ttl := c.effectiveTTLLocked(); ttl > 0 {
		if e.timer != nil {
			e.timer.Stop()
		}
		// 替换新指针，避免恰好已触发且正等锁的旧 timer 回调误删刚续期的缓存项。
		ne := &compressedAgentEntry{data: data}
		ne.timer = time.AfterFunc(ttl, func() { c.evict(key, ne) })
		c.entries[key] = ne
	}
	return data, true
}

func (c *compressedAgentCache) getOrCompute(key string, compute func() []byte) []byte {
	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		data := e.data
		if ttl := c.effectiveTTLLocked(); ttl > 0 {
			if e.timer != nil {
				e.timer.Stop()
			}
			ne := &compressedAgentEntry{data: data}
			ne.timer = time.AfterFunc(ttl, func() { c.evict(key, ne) })
			c.entries[key] = ne
		}
		c.mu.Unlock()
		return data
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.data
	}
	if c.inflight == nil {
		c.inflight = map[string]*compressedAgentCall{}
	}
	call := &compressedAgentCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	var data []byte
	defer func() {
		call.data = data
		c.mu.Lock()
		delete(c.inflight, key)
		if len(data) > 0 {
			if ttl := c.effectiveTTLLocked(); ttl > 0 {
				if c.entries == nil {
					c.entries = map[string]*compressedAgentEntry{}
				}
				if old, ok := c.entries[key]; ok && old.timer != nil {
					old.timer.Stop()
				}
				ne := &compressedAgentEntry{data: data}
				ne.timer = time.AfterFunc(ttl, func() { c.evict(key, ne) })
				c.entries[key] = ne
			}
		}
		c.mu.Unlock()
		close(call.done)
	}()
	data = compute()
	return data
}

// compressedAgent 各架构 agent 压缩后的短期缓存（按 arch|sha|alg 去重，并发单飞，空闲 10 分钟后自动释放）。
var compressedAgent compressedAgentCache

func compressAlgMeta(alg string) (ext, label string, ok bool) {
	switch alg {
	case "zstd":
		return ".zst", "，已压缩（zstd）", true
	case "gzip":
		return ".gz", "，已压缩", true
	default:
		return "", "", false
	}
}

func compressStream(alg string, r io.Reader, rawSize int64) []byte {
	switch alg {
	case "zstd":
		var buf bytes.Buffer
		if rawSize > 0 {
			buf.Grow(int(min(rawSize/3, 16<<20)))
		}
		// 单并发编码器流式压缩：避免默认按核数分配多份大窗口哈希表导致瞬时内存暴涨。
		enc, err := zstd.NewWriter(&buf, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithEncoderConcurrency(1))
		if err != nil {
			return nil
		}
		_, copyErr := io.Copy(enc, r)
		closeErr := enc.Close()
		if copyErr == nil && closeErr == nil && buf.Len() > 0 && (rawSize <= 0 || int64(buf.Len()) < rawSize) {
			return buf.Bytes()
		}
		return nil
	case "gzip":
		var buf bytes.Buffer
		if rawSize > 0 {
			buf.Grow(int(min(rawSize/2, 16<<20)))
		}
		zw, err := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
		if err != nil {
			return nil
		}
		_, copyErr := io.Copy(zw, r)
		closeErr := zw.Close()
		if copyErr == nil && closeErr == nil && buf.Len() > 0 && (rawSize <= 0 || int64(buf.Len()) < rawSize) {
			return buf.Bytes()
		}
		return nil
	default:
		return nil
	}
}

func compressAgent(arch, sha, alg string, data []byte) (out []byte, ext, label string) {
	ext, label, ok := compressAlgMeta(alg)
	if !ok {
		return data, "", ""
	}
	key := arch + "|" + sha + "|" + alg
	b := compressedAgent.getOrCompute(key, func() []byte {
		return compressStream(alg, bytes.NewReader(data), int64(len(data)))
	})
	if len(b) > 0 && len(b) < len(data) {
		return b, ext, label
	}
	return data, "", ""
}

// prepareAgentUploadPayload 按需准备待上传的 agent 载荷：
// 优先命中压缩缓存或直接流式读取 agentbin.Open 压缩，全程无需先将 20+ MB 原始二进制整包拷进堆里。
func prepareAgentUploadPayload(arch string, meta *agentbin.Meta, alg string) (data []byte, ext, label string, actual *agentbin.Meta, err error) {
	actual = meta
	if cExt, cLabel, ok := compressAlgMeta(alg); ok {
		key := arch + "|" + meta.SHA256 + "|" + alg
		if cached, hit := compressedAgent.get(key); hit {
			return cached, cExt, cLabel, meta, nil
		}
		rc, openMeta, openErr := agentbin.Open(arch)
		if openErr != nil {
			return nil, "", "", nil, openErr
		}
		actual = openMeta
		realKey := arch + "|" + openMeta.SHA256 + "|" + alg
		var closed bool
		closeRC := func() {
			if !closed {
				closed = true
				rc.Close()
			}
		}
		defer closeRC()
		b := compressedAgent.getOrCompute(realKey, func() []byte {
			defer closeRC()
			return compressStream(alg, rc, openMeta.Size)
		})
		if len(b) > 0 && (openMeta.Size <= 0 || int64(len(b)) < openMeta.Size) {
			return b, cExt, cLabel, openMeta, nil
		}
	}
	// 无压缩工具或压缩后未变小：仅在本次上传期间按需读取原始字节，不放入常驻缓存。
	rc, openMeta, openErr := agentbin.Open(arch)
	if openErr != nil {
		return nil, "", "", nil, openErr
	}
	defer rc.Close()
	raw, readErr := io.ReadAll(rc)
	if readErr != nil {
		return nil, "", "", nil, readErr
	}
	return raw, "", "", openMeta, nil
}

// ensureAgent 确认服务器上有这个版本的 agent，没有就上传。agent 内容不随应用版本变化（只在 agent 代码改了时才重新上传），
// 优先使用 zstd 压缩（无 zstd 时退回 gzip，压缩后约为原来的 28%～36%），支持 0 等待多路并行与断点续传，在服务器上解压并校验。
func (e *Engine) ensureAgent(s *session) error {
	// 一次往返：架构、有没有 zstd/gzip、ferry 组件目录及其上级是否归 root 且他人不可写（agent 以 root 运行，不能放在别人能替换的地方），
	// 以及这个版本的 agent 在不在、能不能运行（在的话不用再单独问一次）
	e.Rep.Step("检查服务器组件 %s", s.label)
	paths := map[string]string{}
	sums := map[string]string{}
	sizes := map[string]int64{}
	for _, arch := range []string{"amd64", "arm64"} {
		if m, err := agentbin.Stat(arch); err == nil {
			paths[arch] = s.ferryDir + "/ferry-agent-" + m.SHA256[:12]
			sums[arch] = m.SHA256
			sizes[arch] = m.Size
		}
	}
	// 以前完整核对过这个 agent（同一台服务器、同一组件目录、同一个 sha 和大小）：
	// 这次只核对属主、权限和大小，不再读十几 MB 算 sha256。
	var trustPath string
	var trust agentTrust
	if s.t != nil {
		trustPath = agentTrustPath(s.t, s.ferryDir)
		trust = readAgentTrust(trustPath)
	}
	trustFlag := 0
	if trust.SHA != "" {
		trustFlag = 1
	}
	prefix := s.sudo
	if s.passwordSudo() {
		prefix = ""
	}
	check := buildEnsureAgentCheckScript(s.ferryDir, paths, sums, sizes, trustFlag, trust, prefix)
	var out string
	var res remote.RunResult
	var err error
	checkStart := time.Now()
	if s.passwordSudo() {
		out, res, err = s.outputPriv(e.ctx(), "sh -c "+shQuote(check))
	} else {
		var metadata strings.Builder
		res, err = s.c.RunContext(e.ctx(), check, nil, func(line string) { metadata.WriteString(line); metadata.WriteByte('\n') })
		out = metadata.String()
	}
	if err != nil && s.passwordSudo() {
		return err
	}
	if err != nil || res.Code != 0 {
		return fmt.Errorf("读取服务器架构失败：%v %s", err, res.Stderr)
	}
	if s.passwordSudo() && time.Since(checkStart) >= slowSudo+time.Second {
		e.warnSlowSudoDuration(s.conn, time.Since(checkStart))
	}
	head, version, _ := strings.Cut(out, "@@agent\n")
	for _, l := range strings.Split(head, "\n") {
		if f := strings.Fields(l); len(f) == 4 && f[0] == "unsafe" {
			return fmt.Errorf("服务器上存放 ferry 组件的目录不安全：%s 的属主 uid 是 %s、权限 %s。agent 以 root 运行，ferryDir（%s）及其上级必须归 root 且其他用户不可写\n"+
				"修复：在服务器上执行 chown root:root %s && chmod go-w %s（并清理目录内非 root 属主或符号链接的 ferry-agent-* 文件），或在配置里给这台服务器换一个 ferryDir", f[1], f[2], f[3], s.ferryDir, f[1], f[1])
		}
	}
	lines := strings.Fields(head)
	if len(lines) == 0 {
		return errors.New("读取服务器架构失败：没有输出")
	}
	switch m := lines[0]; m {
	case "x86_64", "amd64":
		s.arch = "amd64"
	case "aarch64", "arm64":
		s.arch = "arm64"
	default:
		return fmt.Errorf("不支持的服务器架构 %s", m)
	}
	alg := ""
	if len(lines) > 1 {
		switch lines[1] {
		case "has-zstd":
			alg = "zstd"
		case "has-gzip":
			alg = "gzip"
		}
	}
	meta, err := agentbin.Stat(s.arch)
	if err != nil {
		return err
	}
	s.agent = s.ferryDir + "/ferry-agent-" + meta.SHA256[:12]
	if strings.HasPrefix(strings.TrimSpace(version), "trusted") {
		// 上次完整核对过这个 agent：这次只核对了属主、权限和大小，不再读十几 MB 算 sha256
		return nil
	}
	if version != "" {
		version, took, _ := strings.Cut(version, "@@took ")
		e.warnSlowSudo(s.conn, took)
		if agentVersionOK(version, meta.SHA256) {
			if trustPath != "" {
				saveAgentTrust(trustPath, agentTrust{SHA: meta.SHA256, Arch: s.arch, Size: meta.Size})
			}
			return nil
		}
	}
	if e.DisableAgentInstall {
		return errors.New("服务器组件需要由用户在 Ferry 中安装或更新，AI 工具不会自动安装")
	}
	data, ext, compLabel, uploadMeta, err := prepareAgentUploadPayload(s.arch, meta, alg)
	if err != nil {
		return err
	}
	if uploadMeta.SHA256 != meta.SHA256 {
		meta = uploadMeta
		s.agent = s.ferryDir + "/ferry-agent-" + meta.SHA256[:12]
	}
	e.Rep.Info("首次连接这个版本：上传 ferry 的服务器端组件 agent（linux/%s，%s%s），之后不再重复上传", s.arch, humanBytes(int64(len(data))), compLabel)
	stageDir, remotePath, stageKey, err := e.uploadAgent(s, meta.SHA256, data, ext)
	if err != nil {
		if stageDir == "" && remotePath != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s.c.RunContext(ctx, "rm -f -- "+shQuote(remotePath), nil, nil)
		}
		return err
	}
	e.Rep.Step("正在校验并安装服务器端组件 agent…")
	unpack := "cat -- " + shQuote(remotePath)
	switch ext {
	case ".zst":
		unpack = "zstd -dc -- " + shQuote(remotePath)
	case ".gz":
		unpack = "gzip -dc -- " + shQuote(remotePath)
	}
	cleanCmd := "rm -f -- " + shQuote(remotePath)
	if stageDir != "" {
		cleanCmd = "rm -rf -- " + shQuote(stageDir)
	}
	// 安装、清理暂存与运行 version 校验合并在同一次提权会话里，省去 2 次额外 SSH/sudo 往返。
	script := fmt.Sprintf("set -e; install -d -m 755 -o root -g root %[1]s; "+
		"tmp=$(mktemp %[1]s/.agent.XXXXXXXX); trap 'rm -f -- \"$tmp\"' EXIT; "+
		"%[3]s > \"$tmp\"; actual=$(sha256sum < \"$tmp\"); "+
		"if [ \"${actual%%%% *}\" != %[4]s ]; then echo 'agent SHA-256 mismatch' >&2; exit 1; fi; "+
		"chmod 755 \"$tmp\"; mv -fT -- \"$tmp\" %[2]s; "+
		"%[6]s || true; "+
		"cd %[1]s; ls -t ferry-agent-???????????? 2>/dev/null | tail -n +4 | while IFS= read -r old; do "+
		"if [ \"$old\" != %[5]s ]; then rm -f -- \"$old\"; fi; done || true; "+
		"echo @@version; t0=$(date +%%s%%N); %[2]s version; t1=$(date +%%s%%N); echo; echo \"@@took $t0 $t1\"",
		shQuote(s.ferryDir), shQuote(s.agent), unpack, shQuote(meta.SHA256), shQuote(filepath.Base(s.agent)), cleanCmd)
	installOut, res, err := s.outputPriv(e.ctx(), "sh -c "+shQuote(script))
	if err != nil || res.Code != 0 {
		if shouldClearAgentStageOnInstallErr(e.ctx(), s.c, err) {
			if stageKey != "" {
				clearAgentStageIf(stageKey, stageDir)
			}
			if s.c != nil && s.c.Alive() && (stageDir != "" || remotePath != "") {
				cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, _ = s.c.RunContext(cctx, cleanCmd, nil, nil)
				cancel()
			}
		}
		var policyErr *remote.SudoError
		if err != nil && (s.passwordSudo() || errors.As(err, &policyErr)) {
			return err
		}
		return fmt.Errorf("安装 agent 失败：%v %s", err, strings.TrimSpace(res.Stderr))
	}
	if stageKey != "" {
		clearAgentStageIf(stageKey, stageDir)
	}
	ver, took, ok := parseInstalledAgentOutput(installOut)
	if ok {
		e.warnSlowSudo(s.conn, took)
	}
	if !ok || !agentVersionOK(ver, meta.SHA256) {
		if err := s.agentOK(meta.SHA256); err != nil {
			return err
		}
	}
	if trustPath != "" {
		saveAgentTrust(trustPath, agentTrust{SHA: meta.SHA256, Arch: s.arch, Size: meta.Size})
	}
	return nil
}

// buildEnsureAgentCheckScript 构造一次往返检查服务器架构、目录安全与既有 agent 文件的 POSIX sh 脚本。
// 在进入 trusted 快速路径和 SHA-256 回退路径前，均强制校验目标文件为非符号链接的常规可执行文件、归 root 且组/他人不可写。
func buildEnsureAgentCheckScript(ferryDir string, paths, sums map[string]string, sizes map[string]int64, trustFlag int, trust agentTrust, prefix string) string {
	return fmt.Sprintf(`uname -m; command -v zstd >/dev/null 2>&1 && echo has-zstd || { command -v gzip >/dev/null 2>&1 && echo has-gzip || echo no-compress; }; `+
		`unsafe=0; d=%[1]s; while [ -n "$d" ] && [ "$d" != / ]; do if [ -L "$d" ]; then echo "unsafe $d symlink symlink"; unsafe=1; elif [ -e "$d" ]; then `+
		`u=$(stat -c %%u "$d" 2>/dev/null) || u=; m=$(stat -c %%a "$d" 2>/dev/null) || m=; `+
		`if [ -z "$u" ] || [ -z "$m" ] || [ "$u" != 0 ] || [ $((0$m & 022)) -ne 0 ]; then echo "unsafe $d ${u:-?} ${m:-?}"; unsafe=1; fi; fi; d=$(dirname "$d"); done; `+
		`case "$(uname -m)" in x86_64|amd64) arch=amd64; a=%[2]s; want=%[3]s; size=%[4]d;; aarch64|arm64) arch=arm64; a=%[5]s; want=%[6]s; size=%[7]d;; *) arch=;; esac; `+
		`if [ "$unsafe" = 0 ] && [ -n "$arch" ] && [ -f "$a" ] && [ -x "$a" ] && [ ! -L "$a" ] `+
		`&& au=$(stat -c %%u "$a" 2>/dev/null) && am=$(stat -c %%a "$a" 2>/dev/null) `+
		`&& [ -n "$au" ] && [ -n "$am" ] && [ "$au" = 0 ] && [ $((0$am & 022)) -eq 0 ]; then `+
		`if [ %[8]d = 1 ] && [ %[9]s = "$want" ] && [ %[10]s = "$arch" ] && [ %[11]d = "$size" ] `+
		`&& asz=$(stat -c %%s "$a" 2>/dev/null) && [ "$asz" = "$size" ]; then `+
		`echo @@agent; echo trusted; `+
		`else actual=$(sha256sum < "$a" 2>/dev/null) && [ "${actual%%%% *}" = "$want" ] || exit 0; echo @@agent; `+
		`t0=$(date +%%s%%N); %[12]s"$a" version 2>/dev/null; t1=$(date +%%s%%N); echo; echo "@@took $t0 $t1"; fi; fi`,
		shQuote(ferryDir), shQuote(paths["amd64"]), shQuote(sums["amd64"]), sizes["amd64"],
		shQuote(paths["arm64"]), shQuote(sums["arm64"]), sizes["arm64"],
		trustFlag, shQuote(trust.SHA), shQuote(trust.Arch), trust.Size, prefix)
}

// shouldClearAgentStageOnInstallErr 判断安装/解压/校验失败时是否应立即清理损坏的暂存缓存：
// 凭据待补（NeedError / SudoError）、用户取消或连接断开时保留续传缓存；其余（解压失败、SHA-256 不匹配等）必须清理避免死循环复用损坏包。
func shouldClearAgentStageOnInstallErr(ctx context.Context, c *remote.Client, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if err != nil {
		if isPrivilegeError(err) || errors.Is(err, remote.ErrCanceled) || errors.Is(err, ErrCanceled) || remote.ConnLost(err) {
			return false
		}
	}
	if c != nil && !c.Alive() {
		return false
	}
	return true
}

func (s *session) agentCommand(cmd string) string {
	return shQuote(s.agent) + " " + cmd
}

func (s *session) agentOK(sha string) error {
	out, res, err := s.outputPriv(s.e.ctx(), s.agentCommand("version"))
	if err != nil {
		return err
	}
	if res.Code != 0 || !agentVersionOK(out, sha) {
		return errors.New("agent 安装后校验失败")
	}
	return nil
}

// agentVersionOK agent version 的输出是不是这个版本（校验和、协议版本都对上）。
func agentVersionOK(out, sha string) bool {
	var v struct {
		SHA256 string `json:"sha256"`
		Proto  int    `json:"proto"`
	}
	return json.Unmarshal([]byte(strings.TrimSpace(out)), &v) == nil && v.SHA256 == sha && v.Proto == proto.Version
}

// slowSudo 用 sudo 运行 agent 超过这么久就提示：每次操作都要等这么久。
const slowSudo = time.Second

// warnSlowSudo 不是 root 登录、每次要经 sudo 时，sudo 慢（多半是服务器的主机名解析不了）就提示怎么修。
// took 是检查脚本里量的「开始 结束」纳秒数；量不到（date 不支持 %N）时不提示。
func (e *Engine) warnSlowSudo(s *conn, took string) {
	if s.sudo == "" {
		return
	}
	f := strings.Fields(took)
	if len(f) != 2 {
		return
	}
	t0, err0 := strconv.ParseInt(f[0], 10, 64)
	t1, err1 := strconv.ParseInt(f[1], 10, 64)
	if err0 != nil || err1 != nil || t1 < t0 {
		return
	}
	if d := time.Duration(t1 - t0); d >= slowSudo {
		e.warnSlowSudoDuration(s, d)
	}
}

func (e *Engine) warnSlowSudoDuration(s *conn, d time.Duration) {
	if s.sudo == "" || d < slowSudo {
		return
	}
	e.Rep.Warn("在 %s 上用 sudo 运行一次要 %.1f 秒，Ferry 的每次操作都要多等这么久。多半是服务器的主机名解析不了："+
		"在服务器上执行 hostname 看主机名，把「127.0.0.1 主机名」加进 /etc/hosts 后再试", s.label, d.Seconds())
}

func (s *session) prepareRequest(req *proto.Request) {
	req.Proto = proto.Version
	req.Root = s.t.Root
	req.FerryDir = s.ferryDir
	req.Project = s.e.File.Project
	req.Target = s.t.Name
	req.Actor = s.e.actor()
}

// call 调用 agent 命令：事件实时交给 Reporter，返回最后的结果。
func (s *session) call(cmd string, req *proto.Request) (*proto.Result, error) {
	s.snapshot().prepareRequest(req)
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var result *proto.Result
	onLine := func(line string) {
		var head struct {
			T string `json:"t"`
		}
		if json.Unmarshal([]byte(line), &head) != nil {
			s.e.Rep.Warn("agent：%s", line)
			return
		}
		switch head.T {
		case "ev":
			var ev proto.Event
			if json.Unmarshal([]byte(line), &ev) == nil {
				s.e.Rep.Event(s.t.Name, ev)
			}
		case "result":
			var r proto.Result
			if json.Unmarshal([]byte(line), &r) == nil {
				result = &r
			}
		}
	}
	// 只读的查看交给常驻的 agent：少几次网络往返；若复用的连接刚半开断死，自动重连透明重试一次。
	readOnly := proto.ServeEligible(cmd, req)
	for attempt := range 2 {
		op := s.snapshot()
		if op.conn == nil {
			return nil, errors.New("连接已断开")
		}
		result = nil
		if readOnly {
			code, ok, err := op.callServe(cmd, req, onLine)
			if ok {
				if err == nil {
					if result == nil {
						return nil, fmt.Errorf("agent %s 没有返回结果：退出码 %d", cmd, code)
					}
					return result, nil
				}
				if errors.Is(err, remote.ErrCanceled) {
					if op.c == nil || !op.c.OKWithin(reuseCheckAfter) {
						op.broken.Store(true)
					}
					return nil, err
				}
				if attempt == 0 && s.canAutoReconnect() && (errors.Is(err, errServeConnDead) || op.c == nil || !op.c.Alive() || remote.ConnLost(err)) {
					s.e.Rep.Info("到 %s 的连接已断开，正在重新连接…", op.label)
					if rerr := s.reconnectFrom(op.conn); rerr == nil {
						continue
					}
				}
				op.broken.Store(true)
				return nil, err
			}
			if attempt == 0 && (op.c == nil || !op.c.Alive()) && s.canAutoReconnect() {
				s.e.Rep.Info("到 %s 的连接已断开，正在重新连接…", op.label)
				if rerr := s.reconnectFrom(op.conn); rerr == nil {
					continue
				}
			}
			result = nil
		}
		res, err := op.runPriv(s.e.ctx(), op.agentCommand(cmd), body, onLine)
		if err != nil {
			var need *secret.NeedError
			if errors.As(err, &need) {
				return nil, err
			}
			if errors.Is(err, remote.ErrCanceled) {
				if op.c == nil || !op.c.OKWithin(reuseCheckAfter) {
					op.broken.Store(true)
				}
				return nil, err
			}
			op.broken.Store(true)
			if readOnly && attempt == 0 && s.canAutoReconnect() && (op.c == nil || !op.c.Alive() || remote.ConnLost(err)) {
				s.e.Rep.Info("到 %s 的连接已断开，正在重新连接…", op.label)
				if rerr := s.reconnectFrom(op.conn); rerr == nil {
					continue
				}
			}
			return nil, continuesNote(cmd, err)
		}
		if result == nil {
			msg := strings.TrimSpace(res.Stderr)
			if msg == "" {
				msg = fmt.Sprintf("退出码 %d", res.Code)
			}
			return nil, continuesNote(cmd, fmt.Errorf("agent %s 没有返回结果：%s", cmd, msg))
		}
		op.auditLocal(cmd, req, result)
		return result, nil
	}
	return nil, errors.New("连接已断开")
}

// auditLocal 改动服务器的 agent 命令（服务器上 agent 自己记了审计）：这台电脑上也记一份。
func (s *session) auditLocal(cmd string, req *proto.Request, r *proto.Result) {
	kind, object, detail, ok := proto.AuditOf(cmd, req)
	if !ok {
		return
	}
	var err error
	if r.RC != proto.CodeOK {
		msg := r.Msg
		if r.AuditErr != "" {
			msg = r.AuditErr
		}
		err = errors.New(msg)
	}
	entry := s.auditEntry(kind, object, detail, err)
	if cmd == "swinstall" && req.Install != nil {
		entry.TaskID = req.Install.TaskID
	}
	saveLocalAudit(entry)
}

// changingCmds 改动服务器的 agent 命令：本机取消或连接断开后，agent 在服务器上照常做完（不会停在半路）。
var changingCmds = map[string]string{
	"db-tools-install": "",
	"secretset":        "",
	"deploy":           "（失败时自动回滚）", "rollback": "（失败时切回原版本）", "control": "", "runtime": "", "runjob": "（定时任务在服务器上照常跑完）",
	"swinstall": "", "swcontrol": "", "swremove": "", "portset": "", "fwenable": "（3 分钟内没确认会自动关掉防火墙）", "fwdisable": "", "fwinstall": "", "fwuninstall": "",
	"jdkremove": "", "runtimeremove": "", "selinux": "",
}

// continuesNote 改动服务器的操作没拿到结果时说明：服务器上会继续做完，到哪里看结果。
func continuesNote(cmd string, err error) error {
	note, ok := changingCmds[cmd]
	if !ok {
		return err
	}
	if cmd == "jdkremove" || cmd == "runtimeremove" {
		return fmt.Errorf("%w。请刷新服务器的运行环境清单或查看审计记录确认卸载结果", err)
	}
	return fmt.Errorf("%w。服务器上这次操作会继续做完%s，稍后看状态和部署历史确认结果", err, note)
}

// callData 调用并把结果数据解到 out；结果码非 0 视为错误。
func (s *session) callData(cmd string, req *proto.Request, out any) error {
	r, err := s.call(cmd, req)
	if err != nil {
		return err
	}
	if r.RC != proto.CodeOK {
		ae := &AgentError{Cmd: cmd, RC: r.RC, Msg: r.Msg}
		if seErr := extractSELinuxError(s.t.Name, r.Data, ae.Error()); seErr != nil {
			return seErr
		}
		return ae
	}
	if out != nil && len(r.Data) > 0 {
		return json.Unmarshal(r.Data, out)
	}
	return nil
}

// discardStage 取消后也尝试清理本次上传和依赖；连接已断时由下次 prepare 回收残留。
func (s *session) discardStage(stage string) {
	if stage == "" || s == nil {
		return
	}
	op := s.snapshot()
	if op.conn == nil {
		return
	}
	if op.e != nil && op.e.ctx().Err() != nil && op.e.Pool != nil {
		// 常驻连接池下用户主动取消：最多同步等 500ms，若慢速链路仍在排空缓冲则转后台完成，不拖慢任务退出。
		done := make(chan struct{})
		eCopy := *op.e
		eCopy.Rep = quietReporter{}
		sCopy := &session{conn: op.conn, e: &eCopy, t: op.t, release: func() {}, agent: op.agent, arch: op.arch}
		go func() {
			defer close(done)
			ctx, cancel := context.WithTimeout(context.WithoutCancel(op.e.ctx()), 5*time.Second)
			defer cancel()
			eCopy.Ctx = ctx
			_ = sCopy.callData("discard", &proto.Request{Stage: stage}, nil)
		}()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
		}
		return
	}
	timeout := 10 * time.Second
	if op.e != nil && op.e.ctx().Err() != nil {
		timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(op.e.ctx()), timeout)
	defer cancel()
	e := *op.e
	e.Ctx = ctx
	sc := &session{conn: op.conn, e: &e, t: op.t, release: func() {}, agent: op.agent, arch: op.arch}
	if err := sc.callData("discard", &proto.Request{Stage: stage}, nil); err != nil {
		op.e.Rep.Warn("上传残留暂未清理，下次连接并准备上传时重试：%v", err)
	}
}

// AgentError agent 返回了非 0 结果码。
type AgentError struct {
	Cmd string
	RC  int
	Msg string
}

func (e *AgentError) Error() string {
	if e.RC == proto.CodeLocked {
		if e.Cmd == "swinstall" {
			return e.Msg
		}
		return "另一个部署/回滚/启停正在进行，稍后再试"
	}
	return fmt.Sprintf("%s 失败：%s", e.Cmd, e.Msg)
}

// actor 记在部署记录里的操作人。环境变量 FERRY_VIA 是经谁发起的（编程软件经 MCP 请求、桌面版代为执行时），附在后面。
func (e *Engine) actor() string {
	a := actor()
	if n := e.personName(); n != "" {
		a = n + "（" + a + "）"
	}
	via := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(e.getenv("FERRY_VIA")))
	if via == "" {
		return a
	}
	if r := []rune(via); len(r) > 60 {
		via = string(r[:60])
	}
	return a + "（经 " + via + "）"
}

// personName 操作人的名字：环境变量 FERRY_ACTOR、设置里填的名字，CI 里是 GitHub / GitLab 触发的人。
func (e *Engine) personName() string {
	clean := func(s string) string {
		s = strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return -1
			}
			return r
		}, strings.TrimSpace(s))
		if r := []rune(s); len(r) > 40 {
			s = string(r[:40])
		}
		return s
	}
	if v := clean(e.getenv("FERRY_ACTOR")); v != "" {
		return v
	}
	if v := clean(e.Settings.Team.Name); v != "" {
		return v
	}
	if v := clean(e.getenv("GITHUB_ACTOR")); v != "" {
		return "github:" + v
	}
	if v := clean(e.getenv("GITLAB_USER_LOGIN")); v != "" {
		return "gitlab:" + v
	}
	return ""
}

// checkDeployer 目标写了 deployers 时：只有名单里的人能部署、回滚、启停。
func (e *Engine) checkDeployer(t *config.Target, what string) error {
	if len(t.Deployers) == 0 {
		return nil
	}
	me := actor()
	user, _, _ := strings.Cut(me, "@")
	name := e.personName()
	for _, d := range t.Deployers {
		d = strings.TrimSpace(d)
		if d != "" && (strings.EqualFold(d, name) || strings.EqualFold(d, me) || strings.EqualFold(d, user)) {
			return nil
		}
	}
	who := me
	if name != "" {
		who = name + "（" + me + "）"
	} else {
		who += "，设置 → 部署里还没填你的名字"
	}
	return fmt.Errorf("%s 只允许 %s %s（ferry.yaml 的 deployers）；你是 %s", t.Name, strings.Join(t.Deployers, "、"), what, who)
}

func actor() string {
	name := "unknown"
	if u, err := user.Current(); err == nil {
		name = u.Username
		if i := strings.LastIndexAny(name, `\/`); i >= 0 {
			name = name[i+1:]
		}
	}
	host, _ := os.Hostname()
	return name + "@" + host
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
