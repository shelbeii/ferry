// Package remote：SSH 连接、主机公钥校验、远程执行与 SFTP 上传。不依赖本机的 ssh/scp。
package remote

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/safe"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Options 连接参数。
type Options struct {
	keepaliveInterval, keepaliveTimeout    time.Duration
	runReadProbeAfter, runReadProbeTimeout time.Duration
	Host                                   string
	Port                                   int
	User                                   string
	IdentityFile                           string // 空 = ~/.ssh 下的默认私钥
	HostKey                                string // 固定指纹 SHA256:...；设置后不看 known_hosts
	AcceptNew                              bool   // 未知主机：记录公钥并继续（等同 OpenSSH 的 accept-new）
	Timeout                                time.Duration
	OnNewHostKey                           func(fingerprint string)

	Auth         string                               // "password" 用密码登录；其他 = 私钥（及 ssh-agent）
	Password     func() (string, error)               // Auth=password 时取密码
	Passphrase   func(keyPath string) (string, error) // 私钥有密码时取密码
	OnlyIdentity bool                                 // 只用 IdentityFile，不用默认私钥和 ssh-agent（验证新密钥时）
	// KeyData 私钥的内容（CI 里从环境变量来）：设置后只用它，不用 IdentityFile、默认私钥和 ssh-agent；KeyName 是它的来源（说明、取密码用）
	KeyData []byte
	KeyName string

	// Jump 可选跳板机（支持最多 3 跳链式跳转，每跳独立校验主机公钥与凭据）
	Jump *Options
	// JumpLabel 若本 Options 本身是跳板机，标明跳板机名称/标识以便错误提示区分目标机与跳板机
	JumpLabel string
	// ProxyURL 可选 SOCKS5 / HTTP(S) CONNECT 代理地址（用于直连目标或第一跳跳板机）
	ProxyURL string
	// Challenge 交互式 MFA / TOTP 键盘交互验证回调（不落盘）
	Challenge func(name, instruction string, questions []string, echos []bool) ([]string, error)
}

// ErrNoKey 用私钥登录，但这台电脑上一个私钥也没有（没有指定私钥、~/.ssh 下没有默认私钥、没有 ssh-agent）。
var ErrNoKey = errors.New("没有可用的私钥：在目标里设置 identityFile，启动 ssh-agent，或用 ferry keygen 生成并安装密钥")

// UnknownHostError 第一次连接，需要先信任主机公钥。
type UnknownHostError struct {
	Addr        string
	Fingerprint string
	KeyType     string
	JumpLabel   string // 非空表示这是跳板机的未知主机公钥
	Config      string // 可选：来源配置文件路径，跨项目/跳板机场景用于精确路由 TrustDialog
	Target      string // 可选：来源目标名，跨项目/跳板机场景用于精确路由 TrustDialog
}

// JSONDetail --json 输出的附加信息。
func (e *UnknownHostError) JSONDetail() map[string]any {
	d := map[string]any{"kind": "unknown-host", "addr": e.Addr, "fingerprint": e.Fingerprint}
	if e.JumpLabel != "" {
		d["jump"] = e.JumpLabel
	}
	if e.Config != "" {
		d["config"] = e.Config
	}
	if e.Target != "" {
		d["target"] = e.Target
	}
	return d
}

func (e *UnknownHostError) Error() string {
	if e.JumpLabel != "" {
		return fmt.Sprintf("跳板机 %s（%s）的主机公钥未知（%s %s）：先核对并信任该跳板机的主机公钥", e.JumpLabel, e.Addr, e.KeyType, e.Fingerprint)
	}
	return fmt.Sprintf("未知主机 %s（%s %s）：先执行 ferry trust <目标> 核对并记录主机公钥", e.Addr, e.KeyType, e.Fingerprint)
}

// Client 一条 SSH 连接（以及按需创建的 SFTP 会话）。
type Client struct {
	rawConn         net.Conn
	ssh             *ssh.Client
	jump            *Client // 通过跳板机建连时持有上级跳板连接，Close 时级联释放
	sftp            *sftp.Client
	sftpDead        *atomic.Bool
	sftpAbort       func()
	Addr            string
	HostFingerprint string // SHA-256 of the verified SSH host key

	sftpMu    sync.Mutex
	sftpGen   uint64
	sftpOpen  *sftpOpenAttempt
	dead      atomic.Bool   // 保活失败或已关闭
	aborted   atomic.Bool   // 已调用 Abort() 强拆
	closeOnce sync.Once     // 保证底层传输只关闭一次
	waitDone  chan struct{} // c.ssh.Wait() 返回后关闭，供优雅关闭等待对端 FIN
	rtt       atomic.Int64  // 最近一次量的往返时间（纳秒），见 Latency
	rttAt     atomic.Int64  // 量的时间（UnixNano）；0 = 还没量过
	okAt      atomic.Int64  // 最近一次确认连接通的时间（UnixNano）：保活、量延迟、远程命令正常结束
	rxAt      atomic.Int64  // 最近一次底层传输读到对端字节的时间（UnixNano）：含 SFTP ACK、终端、转发等

	probeMu   sync.Mutex   // 保护 probe 与 ping
	probe     *rttProbe    // 正在进行的测延迟（见 Latency）
	ping      *rttProbe    // 正在进行的连通性探活（见 PingContext）
	probeSend func() error // 测试用钩子：替代真实 SSH keepalive 发送

	opts       Options         // 建这条连接用的参数：会话数到了服务器的上限时，用它再建连接
	lifeCtx    context.Context // 客户端生命周期上下文，Close() 时取消在途溢出拨号
	lifeCancel context.CancelFunc
	extraMu    sync.Mutex // 保护 extra
	extra      []*Client  // 会话数到了上限后另建的连接（见 overflow.go，级联释放各自的 jump）
}

// activityConn 包装底层 net.Conn，在真实读到服务器字节时记录最近入站时间戳，
// 供探活区分“慢速链路拥塞排队”与“半开黑洞完全无回包”，并在优雅半关闭后屏蔽迟到写包及提前 Close fd 防止内核触发 RST。
type activityConn struct {
	net.Conn
	rxAt        *atomic.Int64
	writeClosed atomic.Bool
	deferClose  atomic.Bool
	closed      atomic.Bool
}

func (a *activityConn) Read(p []byte) (int, error) {
	n, err := a.Conn.Read(p)
	if n > 0 && a.rxAt != nil {
		a.rxAt.Store(time.Now().UnixNano())
	}
	return n, err
}

func (a *activityConn) Write(p []byte) (int, error) {
	if a.writeClosed.Load() {
		return len(p), nil
	}
	n, err := a.Conn.Write(p)
	if err != nil && a.writeClosed.Load() {
		return len(p), nil
	}
	return n, err
}

func (a *activityConn) Close() error {
	if a.deferClose.Load() && !a.closed.Load() {
		return nil
	}
	a.closed.Store(true)
	return a.Conn.Close()
}

func (a *activityConn) enableDeferClose() {
	if !a.closed.Load() {
		a.deferClose.Store(true)
	}
}

func (a *activityConn) forceClose() error {
	a.closed.Store(true)
	a.deferClose.Store(false)
	return a.Conn.Close()
}

func (a *activityConn) CloseWrite() error {
	cw, ok := a.Conn.(interface{ CloseWrite() error })
	if !ok {
		return errors.New("close-write not supported")
	}
	if !a.writeClosed.CompareAndSwap(false, true) {
		return nil
	}
	if err := cw.CloseWrite(); err != nil {
		a.writeClosed.Store(false)
		return err
	}
	return nil
}

func (a *activityConn) tcpConn() *net.TCPConn {
	if a == nil {
		return nil
	}
	tc, _ := a.Conn.(*net.TCPConn)
	return tc
}

// drainAndCloseTCP 在已发送 TCP FIN（CloseWrite）的前提下，异步排空对端尚未读完的入站字节直至 EOF 再真正关闭 fd，
// 避免内核因接收缓冲残留未读数据或在已关闭套接字上收到延迟回包而向服务端回复 TCP RST。
func drainAndCloseTCP(transport *activityConn, waitDone <-chan struct{}, maxWait time.Duration) {
	if transport == nil {
		return
	}
	tc := transport.tcpConn()
	if tc == nil {
		_ = transport.forceClose()
		return
	}
	transport.enableDeferClose()
	_ = transport.CloseWrite()
	safe.Go("优雅排空关闭 TCP 连接", func() {
		deadline := time.Now().Add(maxWait)
		timedOut := false
		if waitDone != nil {
			_ = tc.SetReadDeadline(deadline)
			timer := time.NewTimer(maxWait)
			select {
			case <-waitDone:
				timer.Stop()
			case <-timer.C:
				timedOut = true
			}
		}
		if !timedOut {
			_ = tc.SetReadDeadline(deadline)
			_, _ = io.Copy(io.Discard, tc)
		}
		_ = transport.forceClose()
	})
}

// markOK 刚和服务器一来一回过：连接是通的。
func (c *Client) markOK() { c.okAt.Store(time.Now().UnixNano()) }

// MarkOK 记录刚刚收到来自服务器的有效响应（供常驻管道等上层读取循环更新连通时间）。
func (c *Client) MarkOK() {
	if c != nil {
		c.markOK()
	}
}

// RxWithin 最近 d 以内底层传输收到过来自服务器的任意字节（含 SFTP ACK、终端回显、端口转发数据等）。
func (c *Client) RxWithin(d time.Duration) bool {
	if c == nil || d <= 0 {
		return false
	}
	at := c.rxAt.Load()
	return at != 0 && time.Since(time.Unix(0, at)) < d
}

// OKWithin 最近 d 以内确认过连接是通的（保活、测延迟、命令正常结束，或底层传输刚收到服务器字节）。
func (c *Client) OKWithin(d time.Duration) bool {
	if c == nil || d <= 0 {
		return false
	}
	now := time.Now()
	if at := c.okAt.Load(); at != 0 && now.Sub(time.Unix(0, at)) < d {
		return true
	}
	if at := c.rxAt.Load(); at != 0 && now.Sub(time.Unix(0, at)) < d {
		return true
	}
	return false
}

// KnownHostsFile ferry 自己记录主机公钥的文件（同时也读 ~/.ssh/known_hosts）。
func KnownHostsFile() string { return appdir.KnownHosts() }

// Dial 建立连接。
func Dial(o Options) (*Client, error) {
	return DialContext(context.Background(), o)
}

// DialContext 建立连接；ctx 取消时立即中止 TCP 连接或 SSH 握手。
func DialContext(ctx context.Context, o Options) (*Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, ErrCanceled
	}
	if o.Port == 0 {
		o.Port = 22
	}
	if o.Timeout == 0 {
		o.Timeout = 15 * time.Second
	}
	addr := net.JoinHostPort(o.Host, strconv.Itoa(o.Port))
	// 握手（含登录）限时；等用户输入密码时不计时
	hd := &handshakeDeadline{d: effectiveHandshakeTimeout(o.Timeout)}
	ao := o
	if o.Password != nil {
		ao.Password = func() (string, error) {
			hd.pause()
			defer hd.resume()
			return o.Password()
		}
	}
	if o.Challenge != nil {
		ao.Challenge = func(name, instruction string, questions []string, echos []bool) ([]string, error) {
			hd.pause()
			defer hd.resume()
			return o.Challenge(name, instruction, questions, echos)
		}
	}
	auth, closeAgent, err := authMethods(ao)
	if err != nil {
		return nil, err
	}
	defer closeAgent()
	hk, algos, err := hostKeyCallback(o)
	if err != nil {
		return nil, err
	}
	var fingerprint string
	verified := func(host string, addr net.Addr, key ssh.PublicKey) error {
		if err := hk(host, addr, key); err != nil {
			var uh *UnknownHostError
			if errors.As(err, &uh) && o.JumpLabel != "" && uh.JumpLabel == "" {
				uh.JumpLabel = o.JumpLabel
			}
			return err
		}
		fingerprint = ssh.FingerprintSHA256(key)
		return nil
	}
	cfg := &ssh.ClientConfig{User: o.User, Auth: auth, HostKeyCallback: verified, HostKeyAlgorithms: algos, Timeout: o.Timeout}

	var jumpClient *Client
	if o.Jump != nil {
		jumpClient, err = DialContext(ctx, *o.Jump)
		if err != nil {
			return nil, err
		}
	}

	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	cl := &Client{jump: jumpClient, Addr: addr, opts: o, lifeCtx: lifeCtx, lifeCancel: lifeCancel}
	nc, c, err := dialSSHTransport(ctx, addr, cfg, hd, jumpClient, o.ProxyURL, &cl.rxAt)
	if err != nil {
		lifeCancel()
		if jumpClient != nil {
			_ = jumpClient.Close()
		}
		if ctx.Err() != nil {
			return nil, ErrCanceled
		}
		var uh *UnknownHostError
		if errors.As(err, &uh) {
			return nil, uh
		}
		// 回调里返回的错误（需要密码、私钥密码不对、MFA 验证）原样往上传
		var need interface{ JSONDetail() map[string]any }
		if errors.As(err, &need) {
			return nil, err
		}
		if strings.Contains(err.Error(), "unable to authenticate") {
			return nil, &AuthFailedError{Addr: o.User + "@" + addr, Err: err}
		}
		return nil, dialError("连接 "+o.User+"@"+addr+" 失败", err)
	}
	cl.rawConn = nc
	cl.ssh = c
	cl.waitDone = make(chan struct{})
	cl.HostFingerprint = fingerprint
	cl.opts.OnNewHostKey = nil // 再建连接（会话数到了上限）时：主机公钥这次已经核对过
	cl.markOK()
	// 保活：长时间等待服务启动时不被中间设备断开；带超时探活，半开黑洞连接超时后立即判死并关闭底层传输。
	keepaliveInterval, keepaliveTimeout := o.keepaliveInterval, o.keepaliveTimeout
	if keepaliveInterval <= 0 {
		keepaliveInterval = 15 * time.Second
	}
	if keepaliveTimeout <= 0 {
		keepaliveTimeout = 8 * time.Second
	}
	safe.Go("保活", func() {
		t := time.NewTicker(keepaliveInterval)
		defer t.Stop()
		lastWall := time.Now().Round(0)
		var lifeDone <-chan struct{}
		if cl.lifeCtx != nil {
			lifeDone = cl.lifeCtx.Done()
		}
		for {
			select {
			case <-lifeDone:
				return
			case <-cl.waitDone:
				return
			case <-t.C:
			}
			if cl.dead.Load() {
				return
			}
			wallNow := time.Now().Round(0)
			slept := wallNow.Sub(lastWall) > keepaliveInterval+5*time.Second
			lastWall = wallNow
			// 笔记本休眠唤醒时单调时钟曾暂停，跳过近期 OKWithin 缓存直接探活。
			if !slept && cl.OKWithin(keepaliveInterval/2) {
				continue
			}
			if err := cl.Ping(keepaliveTimeout); err != nil {
				if errors.Is(err, ErrSlow) {
					continue
				}
				return
			}
		}
	})
	safe.Go("连接监视", func() {
		c.Wait() // 连接断开（对端关闭、网络中断）时返回
		cl.dead.Store(true)
		close(cl.waitDone)
	})
	return cl, nil
}

// handshakeTimeout TCP 连上以后，SSH 握手和登录最多等多久。ssh.ClientConfig.Timeout 只管 TCP 连接：
// 服务器接受了 TCP 却不回 SSH 的问候、握手到一半不动了（sshd 卡住、中间设备丢包）时，没有它会一直等下去，
// 连接池里等这台服务器的请求也都跟着等。
const defaultHandshakeTimeout = 30 * time.Second

var handshakeTimeout = defaultHandshakeTimeout

// effectiveHandshakeTimeout 对齐用户配置的连接超时：
// 测试显式缩短 handshakeTimeout 时按较小值生效；正常情况下直接跟随拨号超时（默认 15s，用户调短或调长均生效）。
func effectiveHandshakeTimeout(dialTimeout time.Duration) time.Duration {
	if handshakeTimeout != defaultHandshakeTimeout {
		if dialTimeout > 0 && dialTimeout < handshakeTimeout {
			return dialTimeout
		}
		return handshakeTimeout
	}
	if dialTimeout > 0 {
		return dialTimeout
	}
	return handshakeTimeout
}

// handshakeDeadline 握手期间给传输连接设的期限；等用户输入密码时暂停。
// 对不支持 SetDeadline 的连接（如经跳板机返回的 *ssh.chanConn），使用可暂停/恢复的定时器兜底强关连接。
type handshakeDeadline struct {
	mu       sync.Mutex
	nc       net.Conn
	onExpire func()
	d        time.Duration
	timer    *time.Timer
	timedOut atomic.Bool
	canceled bool
}

func (h *handshakeDeadline) armLocked() {
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
	if h.nc == nil || h.d <= 0 {
		return
	}
	err := h.nc.SetDeadline(time.Now().Add(h.d))
	if _, isTCP := h.nc.(*net.TCPConn); err == nil && isTCP {
		return
	}
	// *ssh.chanConn 的 SetDeadline 返回 unsupported 错误（或非原生 TCP 连接）：
	// 启动可暂停定时器兜底，到期时立即关闭底层连接以唤醒阻塞在 ssh.NewClientConn 的握手。
	var timer *time.Timer
	timer = time.AfterFunc(h.d, func() {
		h.mu.Lock()
		if h.timer != timer || h.canceled || h.nc == nil {
			h.mu.Unlock()
			return
		}
		h.timer = nil
		nc := h.nc
		onExpire := h.onExpire
		h.timedOut.Store(true)
		h.mu.Unlock()
		if onExpire != nil {
			onExpire()
		} else {
			_ = nc.Close()
		}
	})
	h.timer = timer
}

func (h *handshakeDeadline) start(nc net.Conn, onExpire func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.canceled {
		return
	}
	h.nc = nc
	h.onExpire = onExpire
	h.armLocked()
}

func (h *handshakeDeadline) pause() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
	if h.canceled || h.nc == nil {
		return
	}
	_ = h.nc.SetDeadline(time.Time{})
}

func (h *handshakeDeadline) resume() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.canceled || h.timedOut.Load() || h.nc == nil {
		return
	}
	h.armLocked()
}

func (h *handshakeDeadline) cancel() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.canceled = true
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
	h.nc = nil
	h.onExpire = nil
}

// done 握手完成：之后的读写不限时（长时间运行的命令、终端）。
func (h *handshakeDeadline) done() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
	if h.nc != nil {
		_ = h.nc.SetDeadline(time.Time{})
	}
	h.nc = nil
	h.onExpire = nil
}

func (h *handshakeDeadline) expired() bool {
	return h != nil && h.timedOut.Load()
}

// dialSSH 同 ssh.Dial，但握手和登录限时（见 handshakeTimeout）。
func dialSSH(addr string, cfg *ssh.ClientConfig, hd *handshakeDeadline) (*ssh.Client, error) {
	_, c, err := dialSSHTransport(context.Background(), addr, cfg, hd, nil, "", nil)
	return c, err
}

func dialSSHContext(ctx context.Context, addr string, cfg *ssh.ClientConfig, hd *handshakeDeadline) (*ssh.Client, error) {
	_, c, err := dialSSHTransport(ctx, addr, cfg, hd, nil, "", nil)
	return c, err
}

func dialSSHTransport(ctx context.Context, addr string, cfg *ssh.ClientConfig, hd *handshakeDeadline, jump *Client, proxyURL string, rxAt *atomic.Int64) (net.Conn, *ssh.Client, error) {
	var nc net.Conn
	var err error
	switch {
	case jump != nil:
		dialCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		nc, err = jump.DialTCP(dialCtx, addr)
		cancel()
	case strings.TrimSpace(proxyURL) != "":
		nc, err = DialViaProxy(ctx, proxyURL, addr, cfg.Timeout)
	default:
		d := net.Dialer{Timeout: cfg.Timeout}
		nc, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, nil, err
	}
	tc, isTCP := nc.(*net.TCPConn)
	transport := &activityConn{Conn: nc, rxAt: rxAt}
	var (
		cancelMu       sync.Mutex
		handshakeEnded bool
		cancelClosed   bool
		cancelDone     = make(chan struct{})
	)
	stop := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		cancelMu.Lock()
		if handshakeEnded {
			cancelMu.Unlock()
			return
		}
		cancelClosed = true
		if hd != nil {
			hd.cancel()
		}
		cancelMu.Unlock()
		// 仅对支持可靠 CloseWrite + SetDeadline 的原生 TCP 连接执行半关闭 FIN：
		// 先 enableDeferClose 屏蔽 ssh.NewClientConn 失败返回前内部触发的 c.Close()，再 CloseWrite 发 FIN 并设截止时间唤醒握手；
		// 跳板机 *ssh.chanConn 的 SetDeadline 为 no-op，必须直接 Close 才能立即唤醒阻塞握手。
		if isTCP {
			transport.enableDeferClose()
			if transport.CloseWrite() == nil && tc.SetDeadline(time.Now()) == nil {
				return
			}
			transport.deferClose.Store(false)
		}
		_ = transport.forceClose()
	})
	if hd != nil {
		hd.start(nc, func() { _ = transport.forceClose() })
	}
	sc, chans, reqs, err := ssh.NewClientConn(transport, addr, cfg)

	cancelMu.Lock()
	handshakeEnded = true
	wasCanceled := cancelClosed
	cancelMu.Unlock()
	if !stop() {
		<-cancelDone
	}

	if err != nil {
		if (wasCanceled || ctx.Err() != nil) && isTCP {
			if hd != nil {
				hd.cancel()
			}
			drainAndCloseTCP(transport, nil, gracefulCloseWait)
			return nil, nil, err
		}
		if hd != nil {
			hd.done()
		}
		_ = transport.forceClose()
		if hd.expired() && ctx.Err() == nil && !wasCanceled {
			return nil, nil, fmt.Errorf("SSH 握手超时（%s）：%w", hd.d, context.DeadlineExceeded)
		}
		return nil, nil, err
	}
	if wasCanceled || ctx.Err() != nil {
		// AfterFunc 在握手完成边界已关闭或半关闭了连接，绝不能把残损连接交回调用方。
		if hd != nil {
			hd.cancel()
		}
		if isTCP {
			transport.enableDeferClose()
			_ = transport.CloseWrite()
			sshClient := ssh.NewClient(sc, chans, reqs)
			waitDone := make(chan struct{})
			safe.Go("等待已取消的新建 SSH 连接退出", func() {
				_ = sshClient.Wait()
				close(waitDone)
			})
			drainAndCloseTCP(transport, waitDone, gracefulCloseWait)
			return nil, nil, ErrCanceled
		}
		_ = sc.Close()
		_ = transport.forceClose()
		return nil, nil, ErrCanceled
	}
	if hd != nil {
		hd.done()
	}
	if hd.expired() {
		_ = sc.Close()
		_ = transport.forceClose()
		return nil, nil, fmt.Errorf("SSH 握手超时（%s）：%w", hd.d, context.DeadlineExceeded)
	}
	return transport, ssh.NewClient(sc, chans, reqs), nil
}

// Alive 连接是否还可用（已知断开或上级跳板机断开时为 false）。
func (c *Client) Alive() bool {
	if c == nil || c.dead.Load() {
		return false
	}
	if c.jump != nil && !c.jump.Alive() {
		c.dead.Store(true)
		return false
	}
	return true
}

// LocalPort 本机侧主 SSH TCP 连接的源端口；不可用时返回 0。
func (c *Client) LocalPort() int {
	if c == nil || c.ssh == nil {
		return 0
	}
	return tcpAddrPort(c.ssh.LocalAddr())
}

// RemoteAddr 本机侧主 SSH TCP 连接实际连到的服务器 IP 与端口（域名已解析为 IP）。
func (c *Client) RemoteAddr() (string, int) {
	if c == nil || c.ssh == nil {
		return "", 0
	}
	return tcpAddrHostPort(c.ssh.RemoteAddr())
}

// ExtraLocalPorts 会话数达到上限后另建的扩展 SSH 连接的本机源端口列表。
func (c *Client) ExtraLocalPorts() []int {
	if c == nil {
		return nil
	}
	c.extraMu.Lock()
	defer c.extraMu.Unlock()
	if len(c.extra) == 0 {
		return nil
	}
	out := make([]int, 0, len(c.extra))
	for _, e := range c.extra {
		if e == nil || e.ssh == nil {
			continue
		}
		if p := tcpAddrPort(e.ssh.LocalAddr()); p > 0 {
			out = append(out, p)
		}
	}
	return out
}

func tcpAddrPort(a net.Addr) int {
	_, port := tcpAddrHostPort(a)
	return port
}

func tcpAddrHostPort(a net.Addr) (string, int) {
	if a == nil {
		return "", 0
	}
	if ta, ok := a.(*net.TCPAddr); ok && ta != nil {
		ip := ""
		if ta.IP != nil {
			if ip4 := ta.IP.To4(); ip4 != nil {
				ip = ip4.String()
			} else {
				ip = ta.IP.String()
			}
		}
		return ip, ta.Port
	}
	host, portStr, err := net.SplitHostPort(a.String())
	if err != nil {
		return "", 0
	}
	p, _ := strconv.Atoi(portStr)
	return strings.TrimPrefix(host, "::ffff:"), p
}

// ListenRemote 在服务器上监听 addr（如 127.0.0.1:0，端口由服务器分配），连进来的连接经这条 SSH 转给本机。
// 服务器的 sshd 不允许端口转发（AllowTcpForwarding no）时报错。
func (c *Client) ListenRemote(addr string) (net.Listener, error) {
	return c.ssh.Listen("tcp", addr)
}

// DialTCP 经这条 SSH 连接从服务器那边连 addr（本地端口转发，数据库客户端用）。
// 服务器的 sshd 不允许端口转发（AllowTcpForwarding no）时报错。
func (c *Client) DialTCP(ctx context.Context, addr string) (net.Conn, error) {
	return c.ssh.DialContext(ctx, "tcp", addr)
}

// ResetSFTP 丢掉缓存的 SFTP 会话（它断了而 SSH 连接还在时），下次用时重新打开。
func (c *Client) ResetSFTP() {
	c.sftpMu.Lock()
	c.sftpGen++
	abort := c.sftpAbort
	s := c.sftp
	open := c.sftpOpen
	c.sftp = nil
	c.sftpDead = nil
	c.sftpAbort = nil
	c.sftpOpen = nil
	c.sftpMu.Unlock()
	if open != nil {
		open.abortOpen()
	}
	if abort != nil {
		abort()
	}
	if s != nil {
		_ = s.Close()
	}
}

// AbortSFTP 立即在本机侧切断当前 SFTP 会话的读写管道（无需等待慢速链路排空 SSH_MSG_CHANNEL_CLOSE 往返），
// 让阻塞在 WriteAt / Close / OpenFile 或建连握手上的协程毫秒级退出，同时保留底层共享 SSH 连接供后续重新打开 SFTP。
func (c *Client) AbortSFTP() {
	if c == nil {
		return
	}
	c.sftpMu.Lock()
	c.sftpGen++
	abort := c.sftpAbort
	s := c.sftp
	open := c.sftpOpen
	c.sftpOpen = nil
	if c.ssh != nil {
		c.sftp = nil
		c.sftpDead = nil
		c.sftpAbort = nil
	}
	c.sftpMu.Unlock()
	if open != nil {
		open.abortOpen()
	}
	if abort != nil {
		abort()
	} else if s != nil && c.ssh != nil {
		safe.Go("关闭已取消的 SFTP 会话", func() { _ = s.Close() })
	}
}

// Abort 强制中断已确认断死/黑洞的连接（设置 SO_LINGER=0 立即释放本地套接字并丢弃未发缓冲）。
// 注意：SO_LINGER=0 仅发不可靠的单次 TCP RST，在 VPN/防火墙或 Linux RFC 5961 下容易导致远端 sshd 残留半开僵尸会话；
// 对仍可达的连接（如测速结束、并行上传取消或回收）必须调用 Close() 发送可靠重传的 TCP FIN。
func (c *Client) Abort() {
	if c == nil {
		return
	}
	c.dead.Store(true)
	c.aborted.Store(true)
	if c.rawConn != nil {
		if ac, ok := c.rawConn.(*activityConn); ok {
			if tc := ac.tcpConn(); tc != nil {
				_ = tc.SetLinger(0)
			}
			_ = ac.forceClose()
		} else {
			if tc, ok := c.rawConn.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_ = c.rawConn.Close()
		}
	}
	c.Close()
}

// Ping 发一次保活请求确认连接可用（VPN 重连后旧连接常常已失效，但要发包才知道）。
func (c *Client) Ping(timeout time.Duration) error {
	return c.PingContext(context.Background(), timeout)
}

// PingContext 同 Ping，但支持外层 ctx 取消：调用方主动取消时返回 ErrCanceled 且不误判连接断开；
// 若等待窗口内底层传输持续收到服务器字节（如慢速大文件上传期间的 SFTP ACK / 终端回显），返回 ErrSlow 而不误杀共享连接；
// 仅在探活窗口内完全无回包或发送出错时才立即标记连接已死并异步中断底层半开套接字，唤醒所有挂起的读取协程。
func (c *Client) PingContext(ctx context.Context, timeout time.Duration) error {
	if c == nil || c.dead.Load() {
		return errors.New("连接已断开")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ErrCanceled
	}
	rxBefore := c.rxAt.Load()
	okBefore := c.okAt.Load()

	c.probeMu.Lock()
	p := c.ping
	if p == nil {
		p = &rttProbe{done: make(chan struct{})}
		c.ping = p
		safe.Go("确认连接", func() {
			defer func() {
				c.probeMu.Lock()
				c.ping = nil
				c.probeMu.Unlock()
				close(p.done)
			}()
			send := c.probeSend
			if send == nil {
				if c.ssh == nil {
					p.err = errors.New("连接未初始化")
					return
				}
				send = func() error {
					_, _, err := c.ssh.SendRequest("keepalive@openssh.com", true, nil)
					return err
				}
			}
			t0 := time.Now()
			if err := send(); err != nil {
				p.err = err
				c.dead.Store(true)
				safe.Go("关闭失联连接", func() { c.Abort() })
				return
			}
			p.d = time.Since(t0)
			c.rtt.Store(int64(p.d))
			c.rttAt.Store(time.Now().UnixNano())
			c.markOK()
		})
	}
	c.probeMu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.done:
		return p.err
	case <-ctx.Done():
		return ErrCanceled
	case <-timer.C:
		select {
		case <-p.done:
			return p.err
		default:
		}
		// 探活期间底层确实收到了服务器字节（例如大文件慢速上传排队导致保活响应滞后）：连接仍活着，仅链路拥塞。
		if c.rxAt.Load() > rxBefore || c.okAt.Load() > okBefore {
			return ErrSlow
		}
		c.dead.Store(true)
		safe.Go("关闭超时半开连接", func() { c.Abort() })
		return errors.New("连接无响应")
	}
}

// Latency 到服务器的往返时间：发一个 SSH 保活请求，量一来一回（和打字回显经过同一条连接、同样的路）。
// 超过 timeout 时返回 ErrSlow；网络慢不等于断了，不把连接标成断开。最近一次的结果记下来，maxAge 内不重新量。
// 同一时间只量一次：正在量的时候再调用就等这一次的结果（网络卡住时不会每调用一次就多一个一直等着的请求）。
func (c *Client) Latency(timeout, maxAge time.Duration) (time.Duration, error) {
	if c.dead.Load() {
		return 0, errors.New("连接已断开")
	}
	if at := c.rttAt.Load(); maxAge > 0 && at != 0 && time.Since(time.Unix(0, at)) < maxAge {
		return time.Duration(c.rtt.Load()), nil
	}
	c.probeMu.Lock()
	p := c.probe
	if p == nil {
		p = &rttProbe{done: make(chan struct{}), started: time.Now(), rxBefore: c.rxAt.Load()}
		c.probe = p
		safe.Go("测延迟", func() { c.runProbe(p) })
	}
	c.probeMu.Unlock()
	// 若同一探针已挂起超过 8 秒且期间零入站字节，触发一次带保护的 Ping(3s) 核验是否真黑洞（活跃慢链路仍返回 ErrSlow 不误杀）。
	if time.Since(p.started) >= 8*time.Second && c.rxAt.Load() == p.rxBefore && !c.dead.Load() && p.escalated.CompareAndSwap(false, true) {
		safe.Go("延迟探针半开核验", func() { _ = c.Ping(3 * time.Second) })
	}
	select {
	case <-p.done:
		return p.d, p.err
	case <-time.After(timeout):
		return 0, ErrSlow
	}
}

// rttProbe 一次进行中的测延迟。done 关闭后 d、err 才有效。
type rttProbe struct {
	done      chan struct{}
	started   time.Time
	rxBefore  int64
	escalated atomic.Bool
	d         time.Duration
	err       error
}

func (c *Client) runProbe(p *rttProbe) {
	defer func() {
		c.probeMu.Lock()
		c.probe = nil
		c.probeMu.Unlock()
		close(p.done)
	}()
	// 30 秒内刚刚通信过的活跃连接（TCP 已热且近期已确认可达）只发 1 次保活探针，避免双倍 RTT 开销；
	// 较久未通信或冷连接仍连测 2 次取最小值以消除首包攒包抖动。
	probes := 2
	if c.OKWithin(30 * time.Second) {
		probes = 1
	}
	send := c.probeSend
	if send == nil {
		send = func() error {
			_, _, err := c.ssh.SendRequest("keepalive@openssh.com", true, nil)
			return err
		}
	}
	for range probes {
		start := time.Now()
		if err := send(); err != nil {
			c.dead.Store(true)
			p.d, p.err = 0, err
			return
		}
		if d := time.Since(start); p.d == 0 || d < p.d {
			p.d = d
		}
	}
	c.rtt.Store(int64(p.d))
	c.rttAt.Store(time.Now().UnixNano())
	c.markOK()
}

// ErrSlow 量往返时间时超时（网络很慢或卡住了）。
var ErrSlow = errors.New("超时")

// gracefulCloseWait 优雅关闭发出 TCP FIN 后，后台等待对端回 FIN 的最长宽限时间（不阻塞 Close() 调用方）。
// 慢速 VPN 下多路上传/测速的内核发送缓冲可能需要数秒才能排空并把 FIN 送达对端，留足 15 秒避免提前 close(fd) 退化为 RST。
const gracefulCloseWait = 15 * time.Second

// Close 关闭连接（如经跳板机连接，同时级联关闭跳板机连接）。
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.dead.Store(true)
	if c.lifeCancel != nil {
		c.lifeCancel()
	}
	c.sftpMu.Lock()
	c.sftpGen++
	abort := c.sftpAbort
	s := c.sftp
	open := c.sftpOpen
	c.sftp = nil
	c.sftpDead = nil
	c.sftpAbort = nil
	c.sftpOpen = nil
	c.sftpMu.Unlock()
	// 优雅关闭时先调用 CloseWrite() 发送可靠可重传的 TCP FIN / CHANNEL_EOF，并置位 writeClosed 屏蔽后续
	// SSH_MSG_CHANNEL_CLOSE 写操作，同时用 deferClose 防止 mux.loop() 在未读到 TCP EOF 前提前 close(fd) 触发 TCP RST。
	halfClosed := false
	ac, _ := c.rawConn.(*activityConn)
	if !c.aborted.Load() && c.ssh != nil && c.waitDone != nil {
		if ac != nil && ac.tcpConn() != nil {
			ac.enableDeferClose()
			if ac.CloseWrite() == nil {
				halfClosed = true
			} else {
				ac.deferClose.Store(false)
			}
		} else if cw, ok := c.rawConn.(interface{ CloseWrite() error }); ok && cw.CloseWrite() == nil {
			halfClosed = true
		}
	}
	// 先在本地切断在途 SFTP 建连与桥接管道，避免半开连接上同步 s.Close() 阻塞等待远端 SSH_MSG_CHANNEL_CLOSE。
	if open != nil {
		open.abortOpen()
	}
	if abort != nil {
		abort()
	}
	c.closeExtra()
	if s != nil {
		if abort != nil || c.ssh != nil {
			safe.Go("关闭 SFTP 会话", func() { _ = s.Close() })
		} else {
			_ = s.Close()
		}
	}

	var closeErr error
	c.closeOnce.Do(func() {
		if halfClosed && !c.aborted.Load() && c.ssh != nil && c.waitDone != nil {
			waitDone := c.waitDone
			sshClient := c.ssh
			if ac != nil && ac.tcpConn() != nil {
				safe.Go("优雅关闭 SSH 连接", func() {
					deadline := time.Now().Add(gracefulCloseWait)
					timer := time.NewTimer(gracefulCloseWait)
					timedOut := false
					select {
					case <-waitDone:
						timer.Stop()
					case <-timer.C:
						timedOut = true
					}
					if !timedOut && !c.aborted.Load() {
						if tc := ac.tcpConn(); tc != nil {
							_ = tc.SetReadDeadline(deadline)
							_, _ = io.Copy(io.Discard, tc)
						}
					}
					_ = ac.forceClose()
					_ = sshClient.Close()
				})
			} else {
				safe.Go("优雅关闭 SSH 连接", func() {
					timer := time.NewTimer(gracefulCloseWait)
					defer timer.Stop()
					select {
					case <-waitDone:
					case <-timer.C:
					}
					_ = sshClient.Close()
				})
			}
			if c.jump != nil {
				_ = c.jump.Close()
			}
			return
		}
		if ac != nil {
			_ = ac.forceClose()
		}
		if c.ssh != nil {
			closeErr = c.ssh.Close()
		}
		if c.jump != nil {
			_ = c.jump.Close()
		}
	})
	return closeErr
}

// isMFAPrompt 判断 keyboard-interactive 提问是否属于一次性 MFA / OTP 验证码挑战。
func isMFAPrompt(q string) bool {
	s := strings.ToLower(strings.TrimSpace(q))
	for _, kw := range []string{"verification", "otp", "totp", "authenticator", "passcode", "token", "duo", "2fa", "mfa", "one-time", "code", "验证码", "动态码", "令牌", "二次验证"} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

func authMethods(o Options) ([]ssh.AuthMethod, func(), error) {
	noop := func() {}
	if o.Auth == "password" {
		if o.Password == nil {
			return nil, noop, errors.New("没有提供密码")
		}
		// 密码只取一次：password 与 keyboard-interactive 共用
		var cached *string
		get := func() (string, error) {
			if cached != nil {
				return *cached, nil
			}
			p, err := o.Password()
			if err != nil {
				return "", err
			}
			cached = &p
			return p, nil
		}
		return []ssh.AuthMethod{
			ssh.PasswordCallback(get),
			// 不少服务器开启 keyboard-interactive（PAM 或密码+MFA 二次验证）：
			// 普通非回显密码提问回填登录密码；遇到 OTP/验证码/回显挑战时交给 Challenge 回调处理。
			ssh.KeyboardInteractive(func(name, instruction string, questions []string, echos []bool) ([]string, error) {
				if len(questions) == 0 {
					return nil, nil
				}
				needsChallenge := false
				for i, q := range questions {
					if echos[i] || isMFAPrompt(q) {
						needsChallenge = true
						break
					}
				}
				if needsChallenge {
					if o.Challenge == nil {
						return nil, errors.New("服务器要求二次验证（MFA / OTP），当前模式无法交互提供验证码")
					}
					return o.Challenge(name, instruction, questions, echos)
				}
				answers := make([]string, len(questions))
				for i := range questions {
					if echos[i] {
						continue
					}
					p, err := get()
					if err != nil {
						return nil, err
					}
					answers[i] = p
				}
				return answers, nil
			}),
		}, noop, nil
	}
	if len(o.KeyData) > 0 {
		s, err := parseKey(o.KeyData, o.KeyName, o.Passphrase)
		if err != nil {
			return nil, noop, err
		}
		methods := []ssh.AuthMethod{ssh.PublicKeys(s)}
		if o.Challenge != nil {
			methods = append(methods, ssh.KeyboardInteractive(o.Challenge))
		}
		return methods, noop, nil
	}
	var signers []ssh.Signer
	var files []string
	if o.IdentityFile != "" {
		files = []string{o.IdentityFile}
	} else if home, err := os.UserHomeDir(); err == nil && !o.OnlyIdentity {
		for _, n := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
			p := filepath.Join(home, ".ssh", n)
			if _, err := os.Stat(p); err == nil {
				files = append(files, p)
			}
		}
	}
	for _, f := range files {
		s, err := LoadKey(f, o.Passphrase)
		if err != nil {
			if o.IdentityFile != "" {
				return nil, noop, err
			}
			continue
		}
		signers = append(signers, s)
	}
	var methods []ssh.AuthMethod
	if len(signers) > 0 {
		methods = append(methods, ssh.PublicKeys(signers...))
	}
	closeAgent := noop
	if !o.OnlyIdentity {
		if ag, closer := sshAgent(); ag != nil {
			if closer != nil {
				closeAgent = sync.OnceFunc(func() { _ = closer.Close() })
			}
			methods = append(methods, ssh.PublicKeysCallback(ag.Signers))
		}
	}
	if len(methods) == 0 {
		closeAgent()
		return nil, noop, ErrNoKey
	}
	// OpenSSH 开启 publickey,keyboard-interactive 双因素认证时需要同时提供 keyboard-interactive 回调
	if o.Challenge != nil {
		methods = append(methods, ssh.KeyboardInteractive(o.Challenge))
	}
	return methods, closeAgent, nil
}

// LoadKey 读取私钥；有密码时调用 passphrase 取密码（nil 则报错）。
func LoadKey(p string, passphrase func(keyPath string) (string, error)) (ssh.Signer, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("读取私钥 %s：%w", p, err)
	}
	return parseKey(data, p, passphrase)
}

// KeyEncrypted 私钥文件是否存在且需要密码才能解密。
func KeyEncrypted(p string) bool {
	data, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	_, err = ssh.ParsePrivateKey(data)
	var missing *ssh.PassphraseMissingError
	return errors.As(err, &missing)
}

// parseKey 解析私钥；有密码时调用 passphrase(name) 取密码。
func parseKey(data []byte, p string, passphrase func(keyPath string) (string, error)) (ssh.Signer, error) {
	s, err := ssh.ParsePrivateKey(data)
	var missing *ssh.PassphraseMissingError
	if errors.As(err, &missing) {
		if passphrase == nil {
			return nil, fmt.Errorf("私钥 %s 有密码", p)
		}
		pass, perr := passphrase(p)
		if perr != nil {
			return nil, perr
		}
		s, err = ssh.ParsePrivateKeyWithPassphrase(data, []byte(pass))
		if errors.Is(err, x509.IncorrectPasswordError) {
			return nil, &PassphraseRejectedError{Key: p}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("解析私钥 %s：%w", p, err)
	}
	return s, nil
}

// PassphraseRejectedError 私钥密码不正确。
type PassphraseRejectedError struct{ Key string }

func (e *PassphraseRejectedError) Error() string { return "私钥 " + e.Key + " 的密码不正确" }

// AuthFailedError 服务器拒绝了登录（密码或私钥不对）。
type AuthFailedError struct {
	Addr string
	Err  error
}

func (e *AuthFailedError) Error() string { return "登录 " + e.Addr + " 被拒绝：" + e.Err.Error() }
func (e *AuthFailedError) Unwrap() error { return e.Err }

var (
	dialSSHAgent            = defaultDialSSHAgent
	dialSSHAgentEnv         = defaultDialSSHAgentEnv
	openWindowsSSHAgentPipe = func() (io.ReadWriteCloser, error) {
		return os.OpenFile(`\\.\pipe\openssh-ssh-agent`, os.O_RDWR, 0)
	}
)

func defaultDialSSHAgent() (io.ReadWriteCloser, error) {
	return defaultDialSSHAgentEnv(os.Getenv)
}

func defaultDialSSHAgentEnv(getenv func(string) string) (io.ReadWriteCloser, error) {
	return dialSSHAgentForOS(runtime.GOOS, getenv)
}

func dialSSHAgentForOS(goos string, getenv func(string) string) (io.ReadWriteCloser, error) {
	if goos == "windows" {
		return openWindowsSSHAgentPipe()
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if sock := strings.TrimSpace(getenv("SSH_AUTH_SOCK")); sock != "" {
		return net.DialTimeout("unix", sock, 2*time.Second)
	}
	return nil, nil
}

// HasSSHAgentKeys 探测当前平台可用的 ssh-agent 是否至少持有 1 把公钥。
// 与 defaultDialSSHAgent 遵循一致的平台规则：Windows 仅连接 \\.\pipe\openssh-ssh-agent 且绝不读取 SSH_AUTH_SOCK；
// 非 Windows 平台通过 getenv("SSH_AUTH_SOCK") 连接 Unix 套接字。任何失败或空代理均安全返回 false，并在返回前立即关闭句柄。
func HasSSHAgentKeys(getenv func(string) string) bool {
	conn, err := dialSSHAgentEnv(getenv)
	if err != nil || conn == nil {
		return false
	}
	defer conn.Close()
	if nc, ok := conn.(net.Conn); ok {
		_ = nc.SetDeadline(time.Now().Add(2 * time.Second))
	}
	keys, err := agent.NewClient(conn).List()
	if err != nil {
		return false
	}
	return len(keys) > 0
}

// sshAgent Unix 用 SSH_AUTH_SOCK，Windows 用 OpenSSH 的命名管道；调用方须在握手结束后关闭返回的 io.Closer。
func sshAgent() (agent.ExtendedAgent, io.Closer) {
	conn, err := dialSSHAgent()
	if err != nil || conn == nil {
		return nil, nil
	}
	return agent.NewClient(conn), conn
}

// knownHostsDB ferry 自己的 known_hosts 加上 ~/.ssh/known_hosts。
func knownHostsDB() (ssh.HostKeyCallback, string, error) {
	own := KnownHostsFile()
	if err := os.MkdirAll(filepath.Dir(own), 0o700); err != nil {
		return nil, own, err
	}
	if f, err := os.OpenFile(own, os.O_CREATE|os.O_RDONLY, 0o600); err == nil {
		f.Close()
	}
	files := []string{own}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".ssh", "known_hosts")
		if _, err := os.Stat(p); err == nil {
			files = append(files, p)
		}
	}
	cb, err := knownhosts.New(files...)
	if err != nil {
		return nil, own, fmt.Errorf("读取 known_hosts：%w", err)
	}
	return cb, own, nil
}

// hostKeyCallback 主机公钥校验，以及协商用的主机公钥算法（已记录过就只用记录的类型）。
func hostKeyCallback(o Options) (ssh.HostKeyCallback, []string, error) {
	if o.HostKey != "" {
		return func(host string, _ net.Addr, key ssh.PublicKey) error {
			if fp := ssh.FingerprintSHA256(key); fp != o.HostKey {
				return fmt.Errorf("主机 %s 的公钥指纹是 %s，与配置的 hostKey %s 不一致：可能遭到中间人攻击，已中止", host, fp, o.HostKey)
			}
			return nil
		}, DefaultHostKeyAlgorithms, nil
	}
	cb, own, err := knownHostsDB()
	if err != nil {
		return nil, nil, err
	}
	algos := knownAlgorithms(cb, o.Host, o.Port)
	if len(algos) == 0 {
		algos = DefaultHostKeyAlgorithms
	}
	return func(host string, remote net.Addr, key ssh.PublicKey) error {
		err := cb(host, remote, key)
		var ke *knownhosts.KeyError
		if errors.As(err, &ke) && len(ke.Want) == 0 {
			fp := ssh.FingerprintSHA256(key)
			if !o.AcceptNew {
				return &UnknownHostError{Addr: host, Fingerprint: fp, KeyType: key.Type()}
			}
			line := knownhosts.Line([]string{knownhosts.Normalize(host)}, key)
			f, ferr := os.OpenFile(own, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
			if ferr != nil {
				return ferr
			}
			defer f.Close()
			if _, ferr := f.WriteString(line + "\n"); ferr != nil {
				return ferr
			}
			if o.OnNewHostKey != nil {
				o.OnNewHostKey(fp)
			}
			return nil
		}
		if errors.As(err, &ke) {
			return fmt.Errorf("主机 %s 的公钥与已记录的不一致（%s）：可能遭到中间人攻击，已中止。确认服务器确实重装过后，从 %s 删除旧记录",
				host, ssh.FingerprintSHA256(key), ke.Want[0].Filename)
		}
		return err
	}, algos, nil
}

// ScanHostKey 只握手取主机公钥（用于 ferry trust）。
func ScanHostKey(host string, port int) (ssh.PublicKey, error) {
	return ScanHostKeyWithOptions(context.Background(), Options{Host: host, Port: port})
}

// ScanHostKeyWithOptions 支持经跳板机或代理扫描目标主机公钥。
func ScanHostKeyWithOptions(ctx context.Context, o Options) (ssh.PublicKey, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if o.Port == 0 {
		o.Port = 22
	}
	if o.Timeout == 0 {
		o.Timeout = 15 * time.Second
	}
	addr := net.JoinHostPort(o.Host, strconv.Itoa(o.Port))
	var got ssh.PublicKey
	// 与实际连接用同一算法顺序：已记录过就取记录的类型，否则 ED25519 优先
	db, _, _ := knownHostsDB()
	algos := knownAlgorithms(db, o.Host, o.Port)
	if len(algos) == 0 {
		algos = DefaultHostKeyAlgorithms
	}
	cfg := &ssh.ClientConfig{
		User: "ferry-scan", Timeout: o.Timeout, HostKeyAlgorithms: algos,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got = key
			return errors.New("scan")
		},
	}
	var jumpClient *Client
	if o.Jump != nil {
		var err error
		jumpClient, err = DialContext(ctx, *o.Jump)
		if err != nil {
			return nil, err
		}
		defer jumpClient.Close()
	}
	_, _, err := dialSSHTransport(ctx, addr, cfg, &handshakeDeadline{d: effectiveHandshakeTimeout(o.Timeout)}, jumpClient, o.ProxyURL, nil)
	if got != nil {
		return got, nil
	}
	return nil, dialError("连接 "+addr, err)
}

// dialError 连不上服务器的错误：认得出原因时先用直白的话说明，原始错误放在括号里。
func dialError(what string, err error) error {
	if h := dialHint(err); h != "" {
		return fmt.Errorf("%s：%s（%w）", what, h, err)
	}
	return fmt.Errorf("%s：%w", what, err)
}

// dialHint 连不上服务器的原因（直白的说法）；认不出来时返回空。
func dialHint(err error) string {
	var dns *net.DNSError
	var ne net.Error
	msg := strings.ToLower(err.Error())
	switch {
	case errors.As(err, &dns):
		return "找不到这个地址，确认地址有没有写错。"
	case strings.Contains(msg, "refused"):
		return "服务器拒绝连接，这个端口上没有 SSH 服务。确认 SSH 端口对不对（不一定是 22），以及防火墙有没有放行。"
	case errors.As(err, &ne) && ne.Timeout(), strings.Contains(msg, "timed out"), strings.Contains(msg, "timeout"):
		return "连接超时，确认地址、端口对不对，以及防火墙、安全组有没有放行这个端口。"
	case strings.Contains(msg, "no route") || strings.Contains(msg, "unreachable"):
		return "网络不通，确认地址对不对、本机能不能访问这个网络（是否要连 VPN）。"
	}
	return ""
}

// TrustHostKey 记录主机公钥到数据目录下的 known_hosts。
func TrustHostKey(host string, port int, key ssh.PublicKey) error {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	f, err := os.OpenFile(KnownHostsFile(), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(knownhosts.Line([]string{knownhosts.Normalize(addr)}, key) + "\n")
	return err
}

// ---------------------------------------------------------------- 执行

// RunResult 远程命令结果。
type RunResult struct {
	Code   int
	Stderr string
}

// runLineLimit 读命令输出时一行的上限（测试里改小，用来验证读不完时会报错而不是悄悄少半截）。
var runLineLimit = 16 << 20

// Run 执行命令；stdout 逐行回调，stderr 收集。退出码非 0 不算 error（看 Code）。
func (c *Client) Run(cmd string, stdin []byte, onLine func(string)) (RunResult, error) {
	return c.RunContext(context.Background(), cmd, stdin, onLine)
}

// runCancelGrace 取消远程命令后，等待远端会话自然退出的短宽限（测试可缩短）：
// 超出后立即返回 ErrCanceled 解阻塞前端，同时后台静默排空输出（不向远端发 SIGTERM，绝不打断 ferry-agent 原子切换）。
var runCancelGrace = 250 * time.Millisecond

// RunContext 同 Run；ctx 取消时关闭这个通道（不影响同一连接上的其他操作）。
func (c *Client) RunContext(ctx context.Context, cmd string, stdin []byte, onLine func(string)) (RunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s, err := c.newSessionCtx(ctx)
	if err != nil {
		return RunResult{}, err
	}
	if stdin != nil {
		s.Stdin = bytes.NewReader(stdin)
	}
	stderrBuf := &limitedBuffer{buf: &bytes.Buffer{}, max: 64 << 10}
	s.Stderr = stderrBuf
	out, err := s.StdoutPipe()
	if err != nil {
		_ = s.Close()
		return RunResult{}, err
	}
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
		safe.Go("命令执行探活", func() {
			t := time.NewTicker(runReadProbeAfter)
			defer t.Stop()
			// 减去 100ms 消除墙钟与 Ticker 抖动，避免 5s 探活被跳过推迟到 10s。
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
						_ = s.Close()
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

	type runOutcome struct {
		res RunResult
		err error
	}
	done := make(chan runOutcome, 1)
	safe.Go("执行远程命令", func() {
		defer close(watchDone)
		defer s.Close()
		if err := s.Start(cmd); err != nil {
			if ctx.Err() != nil {
				done <- runOutcome{err: ErrCanceled}
				return
			}
			done <- runOutcome{err: err}
			return
		}
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, min(64<<10, runLineLimit)), runLineLimit)
		for sc.Scan() {
			readActivity.Store(time.Now().UnixNano())
			emitLine(sc.Text())
		}
		scanErr := sc.Err() // 单行超过上限、读出错：输出少了半截，不能当作读完了
		if scanErr != nil {
			// 先关闭 SSH 会话再等待退出：避免远端持续写满 2 MiB SSH 接收窗口后双方永久死锁。
			_ = s.Close()
			waitDone := make(chan struct{})
			safe.Go("回收输出超限的远程命令会话", func() {
				_ = s.Wait()
				close(waitDone)
			})
			timer := time.NewTimer(runCancelGrace)
			select {
			case <-waitDone:
				timer.Stop()
			case <-timer.C:
			}
			res := RunResult{Stderr: stderrBuf.String()}
			if ctx.Err() != nil {
				done <- runOutcome{res: res, err: ErrCanceled}
				return
			}
			done <- runOutcome{res: res, err: fmt.Errorf("命令输出没有读完：%v", scanErr)}
			return
		}
		werr := s.Wait()
		res := RunResult{Stderr: stderrBuf.String()}
		if ctx.Err() != nil {
			done <- runOutcome{res: res, err: ErrCanceled}
			return
		}
		var ee *ssh.ExitError
		switch {
		case werr == nil:
			c.markOK()
		case errors.As(werr, &ee):
			c.markOK()
			res.Code = ee.ExitStatus()
		default:
			var missing *ssh.ExitMissingError
			if errors.As(werr, &missing) {
				done <- runOutcome{res: res, err: errors.New("连接中断，远程命令的结果未知：用 ferry status 查看服务器状态")}
				return
			}
			done <- runOutcome{res: res, err: werr}
			return
		}
		done <- runOutcome{res: res}
	})

	select {
	case o := <-done:
		return o.res, o.err
	case <-ctx.Done():
		stopLine()
		_ = s.Close()
		select {
		case o := <-done:
			return o.res, ErrCanceled
		case <-time.After(runCancelGrace):
		}
		safe.Go("回收已取消的远程命令会话", func() {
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

// Output 执行命令并返回 stdout 全文。
func (c *Client) Output(cmd string) (string, RunResult, error) {
	var b strings.Builder
	res, err := c.Run(cmd, nil, func(l string) { b.WriteString(l); b.WriteByte('\n') })
	return b.String(), res, err
}

// Pipe 一直开着的远程命令：随时往 In 写、从 Out 读（常驻的 agent 用）。
type Pipe struct {
	s         *ssh.Session
	In        io.WriteCloser
	Out       io.Reader
	stderr    bytes.Buffer
	stderrBuf *limitedBuffer
	markers   []string
	done      chan struct{}
	err       error
	closeFn   func() error
}

// StartPipe 启动 cmd，不等它结束。用完 Close。
func (c *Client) StartPipe(cmd string) (*Pipe, error) {
	return c.StartPipeContext(context.Background(), cmd)
}

// StartPipeContext 同 StartPipe；ctx 结束时不再等会话打开。
func (c *Client) StartPipeContext(ctx context.Context, cmd string) (*Pipe, error) {
	return c.startPipe(ctx, cmd, nil)
}

func (c *Client) startPipe(ctx context.Context, cmd string, stderr io.Writer) (*Pipe, error) {
	s, err := c.newSessionCtx(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { s.Close() })
	defer stop()
	p := &Pipe{s: s}
	p.stderrBuf = &limitedBuffer{buf: &p.stderr, max: 64 << 10}
	s.Stderr = p.stderrBuf
	if stderr != nil {
		s.Stderr = io.MultiWriter(s.Stderr, stderr)
	}
	if p.In, err = s.StdinPipe(); err == nil {
		p.Out, err = s.StdoutPipe()
	}
	if err == nil {
		err = s.Start(cmd)
	}
	if err != nil {
		s.Close()
		if cerr := ctxCancelOrDeadlineErr(ctx); cerr != nil {
			return nil, cerr
		}
		return nil, err
	}
	return p, nil
}

// Wait 等命令结束；返回后 Stderr 才完整。
func (p *Pipe) Wait() error {
	if p.done != nil {
		<-p.done
		return p.err
	}
	if p.s == nil {
		return nil
	}
	return p.s.Wait()
}

// Stderr 命令的错误输出（Wait 返回后读；底层已加锁，限时等待后读也无数据竞争）。
func (p *Pipe) Stderr() string {
	var out string
	if p.stderrBuf != nil {
		out = p.stderrBuf.String()
	} else {
		out = p.stderr.String()
	}
	for _, marker := range p.markers {
		out = strings.ReplaceAll(out, marker, "")
	}
	return out
}

// Close 关掉会话（远程命令的输入随之结束）。
func (p *Pipe) Close() error {
	if p.closeFn != nil {
		return p.closeFn()
	}
	if p.s == nil {
		if p.In != nil {
			return p.In.Close()
		}
		return nil
	}
	return p.s.Close()
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// ---------------------------------------------------------------- SFTP

// sftpPacketSize SFTP 单包数据上限：32,768 - 128 = 32,640 字节。
// 留出 SFTP WRITE 头部开销，确保每个 SFTP 包完整装进单条 32 KB SSH 通道包（channelMaxPacket），
// 消除 pkg/sftp 默认 32,768 字节每次触发多发一个 ~25 字节残包的双倍加密/分包开销。
const sftpPacketSize = 32*1024 - 128

func (c *Client) Files() *FileClient {
	f := &FileClient{
		sftpClient:    c.sftpClient,
		sftpClientCtx: c.sftpClientContext,
	}
	f.interrupt = func(s *sftp.Client) {
		c.sftpMu.Lock()
		abort := c.sftpAbort
		active := s == c.sftp
		c.sftpMu.Unlock()
		if active && abort != nil {
			abort()
		} else if active {
			safe.Go("中断目录查询", func() { _ = s.Close() })
		}
	}
	if c.ssh != nil {
		f.run = c.RunContext
	}
	return f
}

// FilesOverPipe starts the SFTP protocol after the remote command is ready.
// 一次性会话（非连接池复用）使用：ctx 取消后宽限 3 秒关闭管道。
func FilesOverPipe(ctx context.Context, p *Pipe) (*FileClient, func(), error) {
	return filesOverPipe(ctx, ctx, p)
}

// FilesOverPipePooled 为跨请求复用的提权 SFTP 会话建立协议：
// openCtx 仅控制建连握手取消与超时，握手成功后生命周期由调用方的 close/空闲 TTL 管理，
// 避免首个请求结束时 cancel(reqCtx) 在 3 秒后静默杀掉连接池里缓存的提权 SFTP 管道。
func FilesOverPipePooled(openCtx context.Context, p *Pipe) (*FileClient, func(), error) {
	return filesOverPipe(openCtx, nil, p)
}

// pipeCancelGrace 一次性管道在 ctx 取消后允许清理暂存文件的宽限期（测试可缩短）。
var pipeCancelGrace = 3 * time.Second

// pipeHandshakeTimeout 提权 SFTP 管道完成 SSH_FXP_INIT 握手的限时（测试可缩短）。
var pipeHandshakeTimeout = 15 * time.Second

func waitPipeBounded(p *Pipe, grace time.Duration) {
	if p == nil {
		return
	}
	waitDone := make(chan struct{})
	safe.Go("等待提权 SFTP 管道退出", func() {
		_ = p.Wait()
		close(waitDone)
	})
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-waitDone:
	case <-timer.C:
	}
}

func filesOverPipe(openCtx, lifeCtx context.Context, p *Pipe) (*FileClient, func(), error) {
	if openCtx == nil {
		openCtx = context.Background()
	}
	// 参照 openAbortableSFTP 用本地 io.Pipe() 桥接真实 SSH 通道：
	// x/crypto/ssh 的 (*ssh.Session).Close() 仅发 CHANNEL_CLOSE 而不会向本地读端注入 EOF，
	// 本地强拆管道可在取消/超时/interrupt/关闭时 0ms 唤醒阻塞读写，避免永久挂死。
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var dead atomic.Bool
	var pipeCloseOnce sync.Once
	closePipe := func() { pipeCloseOnce.Do(func() { _ = p.Close() }) }
	var abortOnce sync.Once
	abort := func() {
		abortOnce.Do(func() {
			dead.Store(true)
			_ = inR.CloseWithError(ErrCanceled)
			_ = inW.CloseWithError(ErrCanceled)
			_ = outR.CloseWithError(ErrCanceled)
			_ = outW.CloseWithError(ErrCanceled)
			safe.Go("关闭已中止的提权 SFTP 通道", closePipe)
		})
	}

	if openCtx.Err() != nil {
		abort()
		waitPipeBounded(p, runCancelGrace)
		return nil, nil, ErrCanceled
	}

	safe.Go("提权 SFTP 读取转发", func() {
		_, err := io.Copy(inW, p.Out)
		if err == nil {
			err = io.EOF
		}
		_ = inW.CloseWithError(err)
	})
	safe.Go("提权 SFTP 写入转发", func() {
		_, err := io.Copy(p.In, outR)
		if err == nil {
			err = io.EOF
		}
		_ = outR.CloseWithError(err)
		if p.In != nil {
			_ = p.In.Close()
		}
		closePipe()
	})

	hCtx, cancel := context.WithTimeout(openCtx, pipeHandshakeTimeout)
	var (
		openMu       sync.Mutex
		openFinished bool
		openAborted  bool
		openStopDone = make(chan struct{})
	)
	stopOpen := context.AfterFunc(hCtx, func() {
		defer close(openStopDone)
		openMu.Lock()
		if openFinished {
			openMu.Unlock()
			return
		}
		openAborted = true
		openMu.Unlock()
		abort()
	})
	s, err := sftp.NewClientPipe(inR, outW, sftp.UseConcurrentWrites(true), sftp.MaxConcurrentRequestsPerFile(64), sftp.MaxPacket(sftpPacketSize))
	openMu.Lock()
	openFinished = true
	wasAborted := openAborted
	openMu.Unlock()
	if !stopOpen() {
		<-openStopDone
	}
	openErr := hCtx.Err()
	cancel()
	if err == nil && (wasAborted || openErr != nil) {
		abort()
		_ = s.Close()
		if openErr != nil {
			err = openErr
		} else {
			err = ErrCanceled
		}
	}
	if err != nil {
		abort()
		if s != nil {
			_ = s.Close()
		}
		waitPipeBounded(p, runCancelGrace)
		if openCtx.Err() != nil {
			return nil, nil, ErrCanceled
		}
		if errors.Is(openErr, context.DeadlineExceeded) {
			return nil, nil, errors.New("打开提权文件会话超时")
		}
		if msg := strings.TrimSpace(p.Stderr()); msg != "" {
			if serr := ExplainSudoError(msg); serr != nil {
				return nil, nil, serr
			}
			return nil, nil, fmt.Errorf("打开提权文件会话：%s", msg)
		}
		return nil, nil, fmt.Errorf("打开提权文件会话：%w", err)
	}
	go func() {
		_ = s.Wait()
		dead.Store(true)
	}()
	closed := make(chan struct{})
	stop := func() bool { return true }
	if lifeCtx != nil {
		stop = context.AfterFunc(lifeCtx, func() {
			// Allow a canceled operation to remove its staging files first.
			timer := time.NewTimer(pipeCancelGrace)
			defer timer.Stop()
			select {
			case <-closed:
			case <-timer.C:
				abort()
			}
		})
	}
	var closeOnce sync.Once
	return &FileClient{
			sftpClient: func() (*sftp.Client, error) { return s, nil },
			alive:      func() bool { return !dead.Load() },
			interrupt:  func(*sftp.Client) { abort() },
		}, func() {
			closeOnce.Do(func() {
				dead.Store(true)
				stop()
				close(closed)
				abort()
				_ = s.Close()
				waitPipeBounded(p, runCancelGrace)
			})
		}, nil
}

// sftpHandshakeTimeout 打开 SFTP 子系统并完成 SSH_FXP_INIT 握手的最长限时（与 defaultHandshakeTimeout 对齐为 30s，
// 避免低带宽 VPN 取消多路上传后 Linux 内核发送缓冲排空期间误判超时；测试可缩短）。
const defaultSFTPHandshakeTimeout = 30 * time.Second

var sftpHandshakeTimeout = defaultSFTPHandshakeTimeout

func (c *Client) effectiveSFTPHandshakeTimeout() time.Duration {
	if sftpHandshakeTimeout != defaultSFTPHandshakeTimeout {
		if sftpHandshakeTimeout <= 0 {
			return defaultSFTPHandshakeTimeout
		}
		return sftpHandshakeTimeout
	}
	d := defaultSFTPHandshakeTimeout
	if c != nil && c.opts.Timeout > d {
		d = c.opts.Timeout
	}
	return d
}

type sftpOpenAttempt struct {
	gen        uint64
	done       chan struct{}
	cancel     chan struct{}
	cancelOnce sync.Once
	canceled   atomic.Bool
	timedOut   atomic.Bool
	waiters    int // 由 Client.sftpMu 保护
	s          *sftp.Client
	err        error
}

func (a *sftpOpenAttempt) abortOpen() {
	a.canceled.Store(true)
	a.cancelOnce.Do(func() { close(a.cancel) })
}

func (a *sftpOpenAttempt) isCanceled() bool {
	return a.canceled.Load()
}

func (a *sftpOpenAttempt) abortTimeout() {
	a.timedOut.Store(true)
	a.abortOpen()
}

func (c *Client) sftpClient() (*sftp.Client, error) {
	return c.sftpClientContext(context.Background())
}

// sftpClientContext 获取或建立 SFTP 会话：绝不跨阻塞网络 I/O 持有 sftpMu，
// 确保对端 SFTP 子系统挂起时 Close() / AbortSFTP() / ctx 取消 / 握手超时均可毫秒级解阻塞且不污染后续调用。
func (c *Client) sftpClientContext(ctx context.Context) (*sftp.Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, ErrCanceled
	}
	if c.dead.Load() {
		return nil, errors.New("连接已断开")
	}

	var (
		oldAbort func()
		oldS     *sftp.Client
		attempt  *sftpOpenAttempt
	)

	c.sftpMu.Lock()
	if ctx.Err() != nil {
		c.sftpMu.Unlock()
		return nil, ErrCanceled
	}
	if c.dead.Load() {
		c.sftpMu.Unlock()
		return nil, errors.New("连接已断开")
	}
	if c.sftp != nil {
		if c.sftpDead == nil || !c.sftpDead.Load() {
			s := c.sftp
			c.sftpMu.Unlock()
			return s, nil
		}
		oldAbort = c.sftpAbort
		oldS = c.sftp
		c.sftp = nil
		c.sftpDead = nil
		c.sftpAbort = nil
	}
	attempt = c.sftpOpen
	if attempt == nil {
		c.sftpGen++
		attempt = &sftpOpenAttempt{
			gen:    c.sftpGen,
			done:   make(chan struct{}),
			cancel: make(chan struct{}),
		}
		c.sftpOpen = attempt
		timeout := c.effectiveSFTPHandshakeTimeout()
		safe.Go("打开 SFTP 会话", func() {
			timer := time.AfterFunc(timeout, func() {
				attempt.abortTimeout()
				c.sftpMu.Lock()
				if c.sftpOpen == attempt {
					c.sftpGen++
					c.sftpOpen = nil
				}
				c.sftpMu.Unlock()
			})
			defer timer.Stop()

			var (
				s     *sftp.Client
				dead  *atomic.Bool
				abort func()
			)
			err := c.onSessionConn(func(conn *ssh.Client) (err error) {
				var (
					curS     *sftp.Client
					curDead  *atomic.Bool
					curAbort func()
				)
				curS, curDead, curAbort, err = openAbortableSFTP(conn, attempt.cancel)
				if err == nil {
					s, dead, abort = curS, curDead, curAbort
				}
				return err
			})
			var discardAbort func()
			var discardS *sftp.Client

			c.sftpMu.Lock()
			if c.sftpOpen == attempt {
				c.sftpOpen = nil
			}
			if err != nil {
				discardAbort, discardS = abort, s
				if attempt.timedOut.Load() {
					attempt.err = errors.New("打开 SFTP 超时")
				} else {
					attempt.err = fmt.Errorf("打开 SFTP：%w", err)
				}
			} else if c.dead.Load() || c.sftpGen != attempt.gen || c.sftp != nil || attempt.timedOut.Load() || attempt.isCanceled() {
				discardAbort, discardS = abort, s
				if c.dead.Load() {
					attempt.err = errors.New("连接已断开")
				} else if attempt.timedOut.Load() {
					attempt.err = errors.New("打开 SFTP 超时")
				} else {
					attempt.err = ErrCanceled
				}
			} else {
				c.sftp = s
				c.sftpDead = dead
				c.sftpAbort = abort
				attempt.s = s
			}
			c.sftpMu.Unlock()

			if discardAbort != nil {
				discardAbort()
			}
			if discardS != nil {
				safe.Go("关闭弃用的 SFTP 会话", func() { _ = discardS.Close() })
			}
			close(attempt.done)
		})
	}
	attempt.waiters++
	c.sftpMu.Unlock()

	if oldAbort != nil {
		oldAbort()
	}
	if oldS != nil {
		safe.Go("关闭失效的 SFTP 会话", func() { _ = oldS.Close() })
	}

	releaseWaiter := func(abortIfLast bool) {
		var shouldAbort bool
		c.sftpMu.Lock()
		attempt.waiters--
		if abortIfLast && attempt.waiters <= 0 && c.sftpOpen == attempt {
			c.sftpGen++
			c.sftpOpen = nil
			shouldAbort = true
		}
		c.sftpMu.Unlock()
		if shouldAbort {
			attempt.abortOpen()
		}
	}

	var lifeDone <-chan struct{}
	if c.lifeCtx != nil {
		lifeDone = c.lifeCtx.Done()
	}
	select {
	case <-attempt.done:
		releaseWaiter(false)
		if attempt.err != nil {
			if ctx.Err() != nil {
				return nil, ErrCanceled
			}
			return nil, attempt.err
		}
		return attempt.s, nil
	case <-attempt.cancel:
		releaseWaiter(false)
		if c.dead.Load() {
			return nil, errors.New("连接已断开")
		}
		if attempt.timedOut.Load() {
			return nil, errors.New("打开 SFTP 超时")
		}
		return nil, ErrCanceled
	case <-ctx.Done():
		releaseWaiter(true)
		return nil, ErrCanceled
	case <-lifeDone:
		releaseWaiter(true)
		return nil, errors.New("连接已断开")
	}
}

// openAbortableSFTP 通过内存管道桥接 SFTP 子系统通道：正常传输保持完整并发吞吐；
// 调用 abort 时立即在本地关闭读写管道唤醒所有阻塞中的 SFTP 请求，并将远端通道关闭放到后台，不阻塞调用方等待网络排空。
func openAbortableSFTP(conn *ssh.Client, cancelCh <-chan struct{}) (*sftp.Client, *atomic.Bool, func(), error) {
	if cancelCh != nil {
		select {
		case <-cancelCh:
			return nil, nil, nil, ErrCanceled
		default:
		}
	}
	sess, err := conn.NewSession()
	if err != nil {
		return nil, nil, nil, err
	}
	var (
		sessionOnce sync.Once
		abortMu     sync.Mutex
		abortFn     func()
		canceled    bool
	)
	closeSession := func() { sessionOnce.Do(func() { _ = sess.Close() }) }
	initDone := make(chan struct{})
	var watchDone chan struct{}
	stopWatch := sync.OnceFunc(func() {
		close(initDone)
		if watchDone != nil {
			<-watchDone
		}
	})
	defer stopWatch()
	if cancelCh != nil {
		watchDone = make(chan struct{})
		safe.Go("监视 SFTP 建连取消", func() {
			defer close(watchDone)
			select {
			case <-cancelCh:
				abortMu.Lock()
				canceled = true
				fn := abortFn
				abortMu.Unlock()
				if fn != nil {
					fn()
				}
				safe.Go("关闭已取消的 SFTP 建连会话", closeSession)
			case <-initDone:
			}
		})
	}
	sshIn, err := sess.StdinPipe()
	if err != nil {
		closeSession()
		return nil, nil, nil, err
	}
	sshOut, err := sess.StdoutPipe()
	if err != nil {
		closeSession()
		return nil, nil, nil, err
	}
	if err := sess.RequestSubsystem("sftp"); err != nil {
		closeSession()
		return nil, nil, nil, err
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	dead := &atomic.Bool{}
	var abortOnce sync.Once
	abort := func() {
		abortOnce.Do(func() {
			dead.Store(true)
			_ = inR.CloseWithError(ErrCanceled)
			_ = inW.CloseWithError(ErrCanceled)
			_ = outR.CloseWithError(ErrCanceled)
			_ = outW.CloseWithError(ErrCanceled)
			// 只关会话以唤醒写入；stdin 由唯一的写协程关闭。
			safe.Go("关闭已中止的 SFTP 通道", closeSession)
		})
	}
	abortMu.Lock()
	abortFn = abort
	alreadyCanceled := canceled
	abortMu.Unlock()
	if alreadyCanceled {
		abort()
		return nil, nil, nil, ErrCanceled
	}
	safe.Go("SFTP 读取转发", func() {
		_, err := io.Copy(inW, sshOut)
		if err == nil {
			err = io.EOF
		}
		_ = inW.CloseWithError(err)
	})
	safe.Go("SFTP 写入转发", func() {
		_, err := io.Copy(sshIn, outR)
		if err == nil {
			err = io.EOF
		}
		_ = outR.CloseWithError(err)
		_ = sshIn.Close()
		closeSession()
	})
	sc, err := sftp.NewClientPipe(inR, outW, sftp.UseConcurrentWrites(true), sftp.MaxConcurrentRequestsPerFile(64), sftp.MaxPacket(sftpPacketSize))
	if err != nil {
		abort()
		return nil, nil, nil, err
	}
	// 返回前同步等待取消监视协程彻底退出并复核取消状态，绝不返回即将被后台 abort() 的会话。
	stopWatch()
	abortMu.Lock()
	wasCanceled := canceled
	abortMu.Unlock()
	if wasCanceled {
		abort()
		safe.Go("关闭已取消的 SFTP 会话", func() { _ = sc.Close() })
		return nil, nil, nil, ErrCanceled
	}
	safe.Go("SFTP 会话监视", func() {
		_ = sc.Wait()
		dead.Store(true)
	})
	return sc, dead, abort, nil
}

// Progress 上传进度回调：本文件已传字节、本文件总字节。
type Progress func(done, total int64)

// Upload 上传文件到 remotePath（先写 .part 再改名）。
func (c *Client) Upload(local, remotePath string, mode os.FileMode, progress Progress) error {
	return c.UploadContext(context.Background(), local, remotePath, mode, progress)
}

// UploadContext 同 Upload，ctx 取消时中止。
func (c *Client) UploadContext(ctx context.Context, local, remotePath string, mode os.FileMode, progress Progress) error {
	return c.uploadWithCancel(ctx, local, remotePath, mode, false, progress)
}

// UploadStageContext 上传到已具备 0700 权限的私有暂存目录：省去写入前冗余的 Chmod(0600) 往返。
func (c *Client) UploadStageContext(ctx context.Context, local, remotePath string, mode os.FileMode, progress Progress) error {
	return c.uploadWithCancel(ctx, local, remotePath, mode, true, progress)
}

func (c *Client) uploadWithCancel(ctx context.Context, local, remotePath string, mode os.FileMode, privateDir bool, progress Progress) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ErrCanceled
	}
	stopCancel := context.AfterFunc(ctx, func() {
		c.AbortSFTP()
	})
	defer stopCancel()
	s, err := c.sftpClientContext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		return err
	}
	err = uploadFile(ctx, s, local, remotePath, mode, true, privateDir, nil, progress)
	if ctx.Err() != nil {
		return ErrCanceled
	}
	return err
}

func uploadFile(ctx context.Context, s *sftp.Client, local, remotePath string, mode os.FileMode, overwrite, privateDir bool, expectedInfo os.FileInfo, progress Progress) error {
	if ctx != nil && ctx.Err() != nil {
		return ErrCanceled
	}
	src, err := os.Open(local)
	if err != nil {
		return err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("本地路径 %s 不是普通文件，已中止上传", filepath.Base(local))
	}
	targetSize := st.Size()
	if expectedInfo != nil {
		if !os.SameFile(expectedInfo, st) {
			return fmt.Errorf("本地文件 %s 在上传前已被替换，已中止上传", filepath.Base(local))
		}
		if targetSize != expectedInfo.Size() || !st.ModTime().Equal(expectedInfo.ModTime()) {
			return fmt.Errorf("本地文件 %s 在上传前发生变化（预期 %d 字节，当前 %d 字节），已中止上传", filepath.Base(local), expectedInfo.Size(), targetSize)
		}
		targetSize = expectedInfo.Size()
	}
	if ctx != nil && ctx.Err() != nil {
		return ErrCanceled
	}
	tmp := path.Join(path.Dir(remotePath), ".ferry-upload-"+rand.Text()+".part")
	dst, err := s.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return fmt.Errorf("创建远程文件 %s：%w", tmp, err)
	}
	published := false
	defer func() {
		if !published {
			_ = s.Remove(tmp)
		}
	}()
	defer dst.Close()
	if !privateDir {
		if err := dst.Chmod(0o600); err != nil {
			return err
		}
	}
	// 使用 targetSize+1 的上限读取：一旦源文件在传输过程中增长，立刻在多出 1 字节处截停并报错，避免无界流式上传。
	r := &countingReader{ctx: ctx, r: io.LimitReader(src, targetSize+1), size: targetSize, progress: progress}
	written, err := dst.ReadFrom(r)
	if err != nil {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		return fmt.Errorf("上传 %s：%w", filepath.Base(local), err)
	}
	if written != targetSize {
		return fmt.Errorf("本地文件 %s 在上传过程中大小发生变化（预期 %d 字节，实际读取 %d 字节），已中止上传", filepath.Base(local), targetSize, written)
	}
	if st2, err := src.Stat(); err != nil {
		return fmt.Errorf("校验本地文件 %s 状态失败：%w", filepath.Base(local), err)
	} else if st2.Size() != targetSize || !st2.ModTime().Equal(st.ModTime()) {
		return fmt.Errorf("本地文件 %s 在上传过程中被修改（预期 %d 字节，完成后 %d 字节），已中止上传", filepath.Base(local), targetSize, st2.Size())
	}
	if privateDir || mode.Perm() != 0o600 {
		if err := dst.Chmod(mode); err != nil {
			return err
		}
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ErrCanceled
	}
	publish := s.Rename
	if overwrite {
		publish = s.PosixRename
	}
	if err := publish(tmp, remotePath); err != nil {
		return fmt.Errorf("改名 %s：%w", remotePath, err)
	}
	published = true
	return nil
}

// MkdirAll 远程创建目录。
func (c *Client) MkdirAll(dir string) error {
	s, err := c.sftpClient()
	if err != nil {
		return err
	}
	return s.MkdirAll(dir)
}

// MakePrivateDir 在远端独占新建一个 0700 私有目录（已存在或是符号链接时报错，避免 /tmp 符号链接劫持）。
func (c *Client) MakePrivateDir(dir string) error {
	s, err := c.sftpClient()
	if err != nil {
		return err
	}
	if err := s.Mkdir(dir); err != nil {
		return err
	}
	if err := s.Chmod(dir, 0o700); err != nil {
		_ = s.RemoveDirectory(dir)
		return err
	}
	return nil
}

// HasPrivateDir 检查远端路径是否为非符号链接且仅属主可访问（无组/他人权限）的目录。
func (c *Client) HasPrivateDir(dir string) bool {
	s, err := c.sftpClient()
	if err != nil {
		return false
	}
	fi, err := s.Lstat(dir)
	if err != nil {
		return false
	}
	return fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 && fi.Mode().Perm()&0o077 == 0
}

// HasRemoteFile 检查远端普通文件是否存在且长度与预期一致（用于断点续传已改名后的校验）。
func (c *Client) HasRemoteFile(p string, size int64) bool {
	s, err := c.sftpClient()
	if err != nil {
		return false
	}
	fi, err := s.Lstat(p)
	if err != nil {
		return false
	}
	return fi.Mode().IsRegular() && fi.Size() == size
}

// Join 远程路径拼接。
func Join(elem ...string) string { return path.Join(elem...) }

type countingReader struct {
	ctx      context.Context
	r        io.Reader
	size     int64
	done     atomic.Int64
	progress Progress
	last     time.Time
}

func (c *countingReader) Size() int64 { return c.size }

func (c *countingReader) Read(p []byte) (int, error) {
	if c.ctx != nil && c.ctx.Err() != nil {
		return 0, ErrCanceled
	}
	n, err := c.r.Read(p)
	if c.ctx != nil && c.ctx.Err() != nil {
		return 0, ErrCanceled
	}
	if n > 0 {
		d := c.done.Add(int64(n))
		if d > c.size {
			d = c.size
		}
		if c.progress != nil && (time.Since(c.last) > 200*time.Millisecond || d == c.size) {
			c.last = time.Now()
			c.progress(d, c.size)
		}
	}
	return n, err
}

type lockedStopWriter struct {
	mu      sync.Mutex
	w       io.Writer
	stopped bool
}

func (l *lockedStopWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped || l.w == nil {
		return len(p), nil
	}
	return l.w.Write(p)
}

func (l *lockedStopWriter) stop() {
	l.mu.Lock()
	l.stopped = true
	l.mu.Unlock()
}

// Stream 执行命令，输出原样写到 out，直到命令结束或 stop 关闭。
// pty 为 true 时申请伪终端：断开时远端进程收到 SIGHUP 退出（用于 journalctl -f、tail -F）。
func (c *Client) Stream(cmd string, out io.Writer, pty bool, stop <-chan struct{}) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if stop != nil {
		safe.Go("监听流式取消", func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		})
	}
	s, err := c.newSessionCtx(ctx)
	if err != nil {
		if stop != nil {
			select {
			case <-stop:
				return nil
			default:
			}
		}
		return err
	}
	sw := &lockedStopWriter{w: out}
	s.Stdout = sw
	var stderr bytes.Buffer
	s.Stderr = &limitedBuffer{buf: &stderr, max: 16 << 10}

	setupErrCh := make(chan error, 1)
	safe.Go("启动流式命令", func() {
		if pty {
			if err := s.RequestPty("dumb", 40, 200, ssh.TerminalModes{ssh.ECHO: 0}); err != nil {
				setupErrCh <- err
				return
			}
		}
		setupErrCh <- s.Start(cmd)
	})
	select {
	case err = <-setupErrCh:
		if err != nil {
			_ = s.Close()
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	case <-ctx.Done():
		sw.stop()
		_ = s.Close()
		safe.Go("回收流式启动会话", func() { <-setupErrCh; _ = s.Close() })
		return nil
	}

	done := make(chan error, 1)
	safe.Go("等待流式命令结束", func() {
		err := s.Wait()
		_ = s.Close()
		done <- err
	})
	select {
	case err := <-done:
		var ee *ssh.ExitError
		var missing *ssh.ExitMissingError
		switch {
		case errors.As(err, &ee):
			return fmt.Errorf("退出码 %d：%s", ee.ExitStatus(), strings.TrimSpace(stderr.String()))
		case errors.As(err, &missing):
			return errors.New("连接已断开")
		}
		return err
	case <-ctx.Done():
		sw.stop()
		_ = s.Close()
		select {
		case <-done:
		case <-time.After(runCancelGrace):
		}
		return nil
	}
}

// ShellOptions 交互式终端的参数。
type ShellOptions struct {
	Term       string // 终端类型，如 xterm-256color
	Cols, Rows int
	Stdin      io.Reader     // 键盘输入；关闭（返回 EOF）后不再读
	Stdout     io.Writer     // 终端输出（伪终端里 stderr 也在这里）
	Resize     <-chan [2]int // 窗口大小变化：列、行
	OnStart    func()        // shell 已启动
}

// Shell 打开登录用户的交互式 shell（申请伪终端），直到 shell 退出、连接断开或 ctx 取消。返回 shell 的退出码。
func (c *Client) Shell(ctx context.Context, o ShellOptions) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s, err := c.newSessionCtx(ctx)
	if err != nil {
		return -1, err
	}
	sw := &lockedStopWriter{w: o.Stdout}
	s.Stdout = sw
	s.Stderr = sw

	type shellStart struct {
		in  io.WriteCloser
		err error
	}
	startCh := make(chan shellStart, 1)
	safe.Go("启动交互式终端", func() {
		modes := ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 14400, ssh.TTY_OP_OSPEED: 14400}
		if err := s.RequestPty(o.Term, max(o.Rows, 1), max(o.Cols, 1), modes); err != nil {
			startCh <- shellStart{err: fmt.Errorf("申请终端失败：%w", err)}
			return
		}
		// 输入自己转发：交给 s.Stdin 的话，Wait 要等输入结束才返回（shell 已经退出也一样）
		in, err := s.StdinPipe()
		if err != nil {
			startCh <- shellStart{err: err}
			return
		}
		if err := s.Shell(); err != nil {
			startCh <- shellStart{err: fmt.Errorf("启动 shell 失败：%w", err)}
			return
		}
		startCh <- shellStart{in: in}
	})

	var in io.WriteCloser
	var probeC <-chan time.Time
	var probeTimer *time.Timer
	if sessionOpenProbeAfter > 0 && c.ssh != nil {
		probeTimer = time.NewTimer(sessionOpenProbeAfter)
		defer probeTimer.Stop()
		probeC = probeTimer.C
	}
	var pingCh <-chan error
	for in == nil {
		select {
		case st := <-startCh:
			if st.err != nil {
				_ = s.Close()
				if ctx.Err() != nil {
					return -1, ErrCanceled
				}
				return -1, st.err
			}
			in = st.in
		case <-probeC:
			probeC = nil
			pCh := make(chan error, 1)
			pingCh = pCh
			safe.Go("启动终端探活", func() {
				pCh <- c.PingContext(ctx, sessionOpenProbeTimeout)
			})
		case perr := <-pingCh:
			pingCh = nil
			if (perr == nil || errors.Is(perr, ErrSlow)) && probeTimer != nil {
				probeTimer.Reset(sessionOpenProbeAfter)
				probeC = probeTimer.C
			}
		case <-ctx.Done():
			sw.stop()
			_ = s.Close()
			safe.Go("回收已取消的终端会话", func() { <-startCh; _ = s.Close() })
			return -1, ErrCanceled
		}
	}
	if probeTimer != nil {
		probeTimer.Stop()
	}
	defer s.Close()
	safe.Go("终端输入", func() {
		io.Copy(in, o.Stdin)
		in.Close()
	})
	if o.OnStart != nil {
		o.OnStart()
	}
	done := make(chan error, 1)
	safe.Go("等待终端退出", func() { done <- s.Wait() })
	for {
		select {
		case err := <-done:
			var ee *ssh.ExitError
			var missing *ssh.ExitMissingError
			switch {
			case err == nil:
				return 0, nil
			case errors.As(err, &ee):
				return ee.ExitStatus(), nil
			case errors.As(err, &missing):
				return -1, errors.New("连接断开了")
			}
			return -1, err
		case sz, ok := <-o.Resize:
			if !ok {
				o.Resize = nil
				continue
			}
			s.WindowChange(max(sz[1], 1), max(sz[0], 1))
		case <-ctx.Done():
			sw.stop()
			s.Close()
			return -1, ErrCanceled
		}
	}
}

// HostKeyState 主机公钥与本机记录的关系：known（已记录且一致）、unknown（未记录）、mismatch（与记录不一致）。
func HostKeyState(host string, port int, key ssh.PublicKey) string {
	cb, _, err := knownHostsDB()
	if err != nil {
		return "unknown"
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	err = cb(addr, &net.TCPAddr{IP: net.ParseIP(host), Port: port}, key)
	var ke *knownhosts.KeyError
	switch {
	case err == nil:
		return "known"
	case errors.As(err, &ke) && len(ke.Want) > 0:
		return "mismatch"
	}
	return "unknown"
}

// ErrCanceled 操作被取消（本机这一侧）。
var ErrCanceled = errors.New("已取消")
