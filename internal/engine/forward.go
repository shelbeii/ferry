package engine

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/safe"
)

// 经 SSH 转发打开服务器上的网页（「软件」页「更多 → 打开网页」）：这台电脑上开一个只监听 127.0.0.1 的端口，
// 连进来的连接经到服务器的 SSH 连接转到服务器那边的地址，服务器不用在防火墙上放行这个端口。
// 转发开在 ferry serve 里（桌面版开着就一直在），空闲 forwardIdle 后自动关掉；同一个地址再打开时用同一个本机端口，
// 浏览器里的登录状态还在。

// ForwardSpec 转到哪里。
type ForwardSpec struct {
	Target string `json:"target"`
	// Kind 转发类型："" / "local"（本地转发 -L）| "reverse"（反向转发 -R）| "socks"（动态 SOCKS5 -D）
	Kind string `json:"kind,omitempty"`
	Host string `json:"host,omitempty"` // 从服务器上看的地址；空 = 127.0.0.1（reverse 时为服务器绑定地址）
	Port int    `json:"port"`
	// LocalPort 显式指定的本机端口（local / socks 可选；0 = 自动选择）
	LocalPort int `json:"localPort,omitempty"`
	// LocalAddr reverse 反向转发时要转发到的本机目标地址（如 127.0.0.1:3000）
	LocalAddr string `json:"localAddr,omitempty"`
	// Container 端口只在容器里、没有映射到主机：连接时查容器的 IP
	Container string `json:"container,omitempty"`
	// VHost 网站的域名（nginx 一个端口上有几个网站）：本机端口改成一个小的 HTTP 代理，请求里的 Host 换成它，
	// 跳转地址、Cookie 的域名换回本机的；TLS：服务器那边是 https（本机这边还是 http）
	VHost string `json:"vhost,omitempty"`
	TLS   bool   `json:"tls,omitempty"`
	// PresetID 若从本机已保存的隧道规则启动，记录规则 ID 便于界面准确匹配运行状态
	PresetID string `json:"presetId,omitempty"`
	// Persistent 持久隧道（用户主动在隧道管理中建立或从已保存规则开启）：不因 30 分钟空闲自动回收
	Persistent bool `json:"persistent,omitempty"`
}

// ForwardInfo 一个开着的转发。
type ForwardInfo struct {
	ID                 string    `json:"id,omitempty"`         // 唯一标识（用于按 ID 关闭本地/反向/SOCKS 任意隧道）
	Kind               string    `json:"kind,omitempty"`       // local | reverse | socks
	Local              int       `json:"local"`                // 本机端口（127.0.0.1；reverse 时为 0）
	RequestedLocalPort int       `json:"requestedLocalPort"`   // 原始绑定方式，0 表示自动分配
	RemotePort         int       `json:"remotePort,omitempty"` // 反向转发在服务器上绑定的端口
	Host               string    `json:"host,omitempty"`       // local：远端目标主机；reverse：服务器绑定地址
	Port               int       `json:"port,omitempty"`       // local：远端端口；reverse：服务器监听端口
	LocalAddr          string    `json:"localAddr,omitempty"`  // reverse：本机目标地址
	Container          string    `json:"container,omitempty"`  // local：目标容器名
	VHost              string    `json:"vhost,omitempty"`      // 网站域名转发
	PresetID           string    `json:"presetId,omitempty"`   // 关联的已保存规则 ID
	Persistent         bool      `json:"persistent,omitempty"` // 是否禁用空闲自动回收
	Target             string    `json:"target"`
	To                 string    `json:"to"` // 服务器那边的地址（容器时是「容器 名字:端口」；reverse 时是本机目标地址）
	Server             string    `json:"server"`
	Config             string    `json:"config"`
	Since              time.Time `json:"since"`
	Active             int       `json:"active"` // 正在转发的连接
	Draining           bool      `json:"draining,omitempty"`
	Failure            string    `json:"failure,omitempty"`
	failedAt           time.Time
	owner              *forward
}

const forwardIdle = 30 * time.Minute

var forwards = struct {
	sync.Mutex
	m        map[string]*forward
	failures []ForwardInfo
}{m: map[string]*forward{}}

type forward struct {
	id          string
	key, config string
	spec        ForwardSpec
	ln          net.Listener
	local       int
	remotePort  int
	since       time.Time
	lifeCtx     context.Context
	lifeCancel  context.CancelFunc
	// open 重新连服务器（到服务器的连接断了时）：用的是受隧道生命周期约束的 Engine
	open func() (*Tunnel, error)

	reopen     sync.Mutex
	mu         sync.Mutex
	tn         *Tunnel
	addr       string // 解析好的服务器那边的地址
	active     int
	last       time.Time
	closed     bool
	draining   bool
	done       chan struct{}
	failure    string
	httpServer *http.Server
	streams    map[*forwardStream]struct{}
}

func (s ForwardSpec) kind() string {
	switch s.Kind {
	case "reverse", "socks":
		return s.Kind
	default:
		return "local"
	}
}

func (s ForwardSpec) to() string {
	switch s.kind() {
	case "reverse":
		h := s.Host
		if h == "" {
			h = "127.0.0.1"
		}
		return fmt.Sprintf("远端 %s:%d → 本机 %s", h, s.Port, s.LocalAddr)
	case "socks":
		return "SOCKS5 代理（经 " + s.Target + "）"
	}
	if s.Container != "" {
		return fmt.Sprintf("容器 %s:%d", s.Container, s.Port)
	}
	h := s.Host
	if h == "" {
		h = "127.0.0.1"
	}
	to := net.JoinHostPort(h, strconv.Itoa(s.Port))
	if s.VHost != "" {
		scheme := "http"
		if s.TLS {
			scheme = "https"
		}
		to = scheme + "://" + s.VHost + "（" + to + "）"
	}
	return to
}

func forwardID(key string) string {
	h := fnv.New64a()
	io.WriteString(h, key)
	return fmt.Sprintf("tun-%016x", h.Sum64())
}

// 同一路由的检查、建连和登记串行执行，避免并发调用发布即将被替换的端口。
// 不同路由不互相等待。负责建连的请求失败或取消后，下一位可以重新尝试。
var openingForwards = map[string]chan struct{}{}

func lockForwardRoute(ctx context.Context, key string) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		forwards.Lock()
		done := openingForwards[key]
		if done == nil {
			done = make(chan struct{})
			openingForwards[key] = done
			forwards.Unlock()
			return func() {
				forwards.Lock()
				delete(openingForwards, key)
				close(done)
				forwards.Unlock()
			}, nil
		}
		forwards.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
	}
}

// OpenForward 开转发（已经开着的直接返回）：先试着从服务器那边连一次，连不上时报错，不开本机端口。
func (e *Engine) OpenForward(spec ForwardSpec) (*ForwardInfo, error) {
	if spec.Port <= 0 || spec.Port > 65535 {
		return nil, errors.New("端口不对")
	}
	if spec.LocalPort < 0 || spec.LocalPort > 65535 {
		return nil, errors.New("本机端口不对（1～65535）")
	}
	if _, err := e.File.Target(spec.Target); err != nil {
		return nil, err
	}
	spec.Kind = "local"
	key := e.File.Path + "\nlocal\n" + spec.Target + "\n" + spec.to()
	if spec.LocalPort > 0 {
		key += fmt.Sprintf("\nlocalPort=%d", spec.LocalPort)
	}
	unlock, err := lockForwardRoute(e.ctx(), key)
	if err != nil {
		return nil, err
	}
	defer unlock()
	forwards.Lock()
	f := forwards.m[key]
	forwards.Unlock()
	if f != nil {
		f.mu.Lock()
		if f.draining && !f.closed {
			f.mu.Unlock()
			return nil, errors.New("隧道正在等待现有连接结束，请先断开或稍后重试")
		}
		ok := !f.closed
		f.last = time.Now()
		if ok {
			if spec.Persistent {
				f.spec.Persistent = true
			}
			if spec.PresetID != "" {
				f.spec.PresetID = spec.PresetID
			}
		}
		f.mu.Unlock()
		if ok {
			c, err := f.dial(e.ctx())
			if err != nil {
				return nil, err
			}
			c.Close()
			return f.info(), nil
		}
	}

	// 之后重连用：受隧道生命周期控制（关闭隧道时立即取消重连），不随单次请求取消，不往这次请求输出
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	bg := *e
	bg.Ctx, bg.Rep = lifeCtx, silent{}
	f = &forward{id: forwardID(key), key: key, config: e.File.Path, spec: spec, since: time.Now(), last: time.Now(),
		lifeCtx: lifeCtx, lifeCancel: lifeCancel,
		open: func() (*Tunnel, error) { return bg.OpenTunnel(spec.Target) }}
	tn, err := e.OpenTunnel(spec.Target) // 第一次用这次请求的 Engine：要密码、核对主机公钥时能问用户
	if err != nil {
		lifeCancel()
		return nil, err
	}
	f.tn = tn
	c, err := f.dial(e.ctx())
	if err != nil {
		lifeCancel()
		tn.Close()
		return nil, err
	}
	c.Close()

	var ln net.Listener
	if spec.LocalPort > 0 {
		ln, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(spec.LocalPort)))
		if err != nil {
			lifeCancel()
			tn.Close()
			return nil, fmt.Errorf("本机端口 127.0.0.1:%d 监听失败：%w", spec.LocalPort, err)
		}
	} else {
		ln, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(preferredPort(key))))
		if err != nil {
			ln, err = net.Listen("tcp", "127.0.0.1:0")
		}
		if err != nil {
			lifeCancel()
			tn.Close()
			return nil, fmt.Errorf("这台电脑上开不了端口：%w", err)
		}
	}
	f.ln, f.local = ln, ln.Addr().(*net.TCPAddr).Port
	f.register()
	if spec.VHost != "" {
		safe.Go("网站转发", f.serveHTTP)
	} else {
		safe.Go("端口转发", f.serve)
	}
	if !spec.Persistent {
		safe.Go("端口转发空闲关闭", f.reap)
	}
	return f.info(), nil
}

// OpenForwardSpec 按 ForwardSpec 统一开启 local / reverse / socks 隧道。
func (e *Engine) OpenForwardSpec(spec ForwardSpec) (*ForwardInfo, error) {
	switch spec.kind() {
	case "reverse":
		return e.openReverseForwardSpec(spec)
	case "socks":
		return e.openSocksForwardSpec(spec)
	default:
		return e.OpenForward(spec)
	}
}

// OpenReverseForward 开启 SSH 反向端口转发（-R）：在服务器上监听 remoteHost:remotePort，连入的连接转发到本机 localAddr。
func (e *Engine) OpenReverseForward(target, remoteHost string, remotePort int, localAddr string) (*ForwardInfo, error) {
	return e.openReverseForwardSpec(ForwardSpec{
		Target:    target,
		Kind:      "reverse",
		Host:      remoteHost,
		Port:      remotePort,
		LocalAddr: localAddr,
	})
}

func (e *Engine) openReverseForwardSpec(spec ForwardSpec) (*ForwardInfo, error) {
	target, remoteHost, remotePort, localAddr := spec.Target, spec.Host, spec.Port, spec.LocalAddr
	if remotePort < 0 || remotePort > 65535 {
		return nil, errors.New("远端端口不对（0～65535）")
	}
	if _, _, err := net.SplitHostPort(localAddr); err != nil {
		return nil, fmt.Errorf("本机目标地址格式不对（应为 host:port，如 127.0.0.1:3000）：%w", err)
	}
	if _, err := e.File.Target(target); err != nil {
		return nil, err
	}
	if remoteHost == "" {
		remoteHost = "127.0.0.1"
	}
	spec = ForwardSpec{
		Target:     target,
		Kind:       "reverse",
		Host:       remoteHost,
		Port:       remotePort,
		LocalAddr:  localAddr,
		PresetID:   spec.PresetID,
		Persistent: spec.Persistent,
	}
	key := e.File.Path + "\nreverse\n" + target + "\n" + remoteHost + ":" + strconv.Itoa(remotePort) + "->" + localAddr
	unlock, err := lockForwardRoute(e.ctx(), key)
	if err != nil {
		return nil, err
	}
	defer unlock()
	forwards.Lock()
	existing := forwards.m[key]
	forwards.Unlock()
	if existing != nil {
		existing.mu.Lock()
		if existing.draining && !existing.closed {
			existing.mu.Unlock()
			return nil, errors.New("隧道正在等待现有连接结束，请先断开或稍后重试")
		}
		ok := !existing.closed
		existing.last = time.Now()
		if ok {
			if spec.Persistent {
				existing.spec.Persistent = true
			}
			if spec.PresetID != "" {
				existing.spec.PresetID = spec.PresetID
			}
		}
		existing.mu.Unlock()
		if ok {
			return existing.info(), nil
		}
	}

	tn, err := e.OpenTunnel(target)
	if err != nil {
		return nil, err
	}
	ln, err := tn.ListenRemote(net.JoinHostPort(remoteHost, strconv.Itoa(remotePort)))
	if err != nil {
		tn.Close()
		return nil, err
	}
	boundPort := remotePort
	if ta, ok := ln.Addr().(*net.TCPAddr); ok && ta.Port > 0 {
		boundPort = ta.Port
	}
	spec.Port = boundPort
	f := &forward{
		id:         forwardID(key),
		key:        key,
		config:     e.File.Path,
		spec:       spec,
		ln:         ln,
		remotePort: boundPort,
		tn:         tn,
		since:      time.Now(),
		last:       time.Now(),
	}
	f.register()
	safe.Go("反向端口转发", f.serveReverse)
	if !spec.Persistent {
		safe.Go("端口转发空闲关闭", f.reap)
	}
	return f.info(), nil
}

// 每条转发只持有自己的流。关闭时不影响同一 SSH 连接上的其他用途。
type forwardStream struct {
	net.Conn
	owner  *forward
	cancel context.CancelFunc
	once   sync.Once
}

func (s *forwardStream) CloseWrite() error {
	if cw, ok := s.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}
func (s *forwardStream) Close() (err error) {
	s.once.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		err = s.Conn.Close()
		f := s.owner
		f.mu.Lock()
		delete(f.streams, s)
		if s.cancel != nil {
			f.active--
			f.last = time.Now()
		}
		finish := f.draining && f.active == 0 && !f.closed
		f.mu.Unlock()
		if finish {
			f.close()
		}
	})
	return err
}
func (f *forward) track(c net.Conn, cancel context.CancelFunc) (net.Conn, error) {
	f.mu.Lock()
	if f.closed || (f.draining && cancel != nil) {
		f.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		c.Close()
		return nil, net.ErrClosed
	}
	if f.streams == nil {
		f.streams = make(map[*forwardStream]struct{})
	}
	s := &forwardStream{Conn: c, owner: f, cancel: cancel}
	f.streams[s] = struct{}{}
	if cancel != nil {
		f.active++
		f.last = time.Now()
	}
	f.mu.Unlock()
	return s, nil
}

// register 在启动监听前创建独立的结束信号。重开同一地址不能继承上次失败。
func (f *forward) register() {
	f.done = make(chan struct{})
	forwards.Lock()
	old := forwards.m[f.key]
	forwards.m[f.key] = f
	forgetFailureLocked(f.id)
	forwards.Unlock()
	if old != nil && old != f {
		go old.close()
	}
}

func forgetFailureLocked(id string) {
	for i, info := range forwards.failures {
		if info.ID == id {
			forwards.failures = append(forwards.failures[:i], forwards.failures[i+1:]...)
			return
		}
	}
}

// Wait 等待本次打开的隧道结束。前台命令取消只关闭原实例，不误关后来重开的同名隧道。
func (info *ForwardInfo) Wait(ctx context.Context) error {
	f := info.owner
	if f == nil || f.done == nil {
		return errors.New("没有可等待的隧道")
	}
	select {
	case <-ctx.Done():
		f.close()
		<-f.done
	case <-f.done:
	}
	if f.failure != "" {
		return errors.New(f.failure)
	}
	return nil
}

func (f *forward) listenerDone(err error) {
	f.mu.Lock()
	if !f.closed && !f.draining {
		f.failure = "隧道监听异常结束"
		if err != nil {
			f.failure += "：" + err.Error()
		}
	}
	wait := f.draining && f.active > 0
	f.mu.Unlock()
	if !wait {
		f.close()
	}
}
func (f *forward) accept(handle func(context.Context, net.Conn)) {
	var listenerErr error
	defer func() { f.listenerDone(listenerErr) }()
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			listenerErr = err
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		c, err := f.track(conn, cancel)
		if err != nil {
			// 关闭或排空时仍须接收并丢弃在途连接，直到监听器本身退出。
			// SSH 反向转发持锁投递，提前退出会使 Listener.Close 永远拿不到锁。
			continue
		}
		safe.Go("隧道连接", func() { defer c.Close(); handle(ctx, c) })
	}
}
func (f *forward) bridge(c net.Conn, other net.Conn, err error) {
	if err != nil {
		return
	}
	r, err := f.track(other, nil)
	if err != nil {
		return
	}
	defer r.Close()
	copyTCP(c, r)
}
func (f *forward) serveReverse() {
	f.accept(func(ctx context.Context, c net.Conn) {
		d := net.Dialer{Timeout: 10 * time.Second}
		lc, err := d.DialContext(ctx, "tcp", f.spec.LocalAddr)
		f.bridge(c, lc, err)
	})
}

// OpenSocksForward 开启动态 SOCKS5 代理（-D）：本机监听 127.0.0.1:<localPort>，所有目标连接经 SSH 隧道从服务器发出。
func (e *Engine) OpenSocksForward(target string, localPort int) (*ForwardInfo, error) {
	return e.openSocksForwardSpec(ForwardSpec{Target: target, Kind: "socks", LocalPort: localPort})
}

func (e *Engine) openSocksForwardSpec(spec ForwardSpec) (*ForwardInfo, error) {
	target, localPort := spec.Target, spec.LocalPort
	if localPort < 0 || localPort > 65535 {
		return nil, errors.New("本机端口不对（0～65535）")
	}
	if _, err := e.File.Target(target); err != nil {
		return nil, err
	}
	spec = ForwardSpec{
		Target:     target,
		Kind:       "socks",
		LocalPort:  localPort,
		PresetID:   spec.PresetID,
		Persistent: spec.Persistent,
	}
	key := e.File.Path + "\nsocks\n" + target
	if localPort > 0 {
		key += fmt.Sprintf("\nlocalPort=%d", localPort)
	}
	unlock, err := lockForwardRoute(e.ctx(), key)
	if err != nil {
		return nil, err
	}
	defer unlock()
	forwards.Lock()
	existing := forwards.m[key]
	forwards.Unlock()
	if existing != nil {
		existing.mu.Lock()
		if existing.draining && !existing.closed {
			existing.mu.Unlock()
			return nil, errors.New("隧道正在等待现有连接结束，请先断开或稍后重试")
		}
		ok := !existing.closed
		existing.last = time.Now()
		if ok {
			if spec.Persistent {
				existing.spec.Persistent = true
			}
			if spec.PresetID != "" {
				existing.spec.PresetID = spec.PresetID
			}
		}
		existing.mu.Unlock()
		if ok {
			return existing.info(), nil
		}
	}

	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	bg := *e
	bg.Ctx, bg.Rep = lifeCtx, silent{}
	f := &forward{
		id:         forwardID(key),
		key:        key,
		config:     e.File.Path,
		spec:       spec,
		since:      time.Now(),
		last:       time.Now(),
		lifeCtx:    lifeCtx,
		lifeCancel: lifeCancel,
		open:       func() (*Tunnel, error) { return bg.OpenTunnel(target) },
	}
	tn, err := e.OpenTunnel(target)
	if err != nil {
		lifeCancel()
		return nil, err
	}
	f.tn = tn
	listenAddr := "127.0.0.1:0"
	if localPort > 0 {
		listenAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort))
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		lifeCancel()
		tn.Close()
		return nil, fmt.Errorf("本机 SOCKS5 端口 %s 监听失败：%w", listenAddr, err)
	}
	f.ln = ln
	f.local = ln.Addr().(*net.TCPAddr).Port
	f.register()
	safe.Go("SOCKS5 动态转发", f.serveSocks)
	if !spec.Persistent {
		safe.Go("端口转发空闲关闭", f.reap)
	}
	return f.info(), nil
}

func (f *forward) dialRemoteAddr(ctx context.Context, addr string) (net.Conn, error) {
	f.reopen.Lock()
	f.mu.Lock()
	tn, closed := f.tn, f.closed
	f.mu.Unlock()
	if closed {
		f.reopen.Unlock()
		return nil, errors.New("转发已关闭")
	}
	if tn == nil || !tn.EnsureAlive(ctx) {
		if ctx.Err() != nil {
			f.reopen.Unlock()
			return nil, ctx.Err()
		}
		if tn != nil {
			tn.Close()
		}
		var err error
		if tn, err = f.open(); err != nil {
			f.reopen.Unlock()
			return nil, err
		}
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			f.reopen.Unlock()
			tn.Close()
			return nil, errors.New("转发已关闭")
		}
		f.tn = tn
		f.mu.Unlock()
	}
	f.reopen.Unlock()
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return tn.Dial(cctx, addr)
}

func (f *forward) serveSocks() {
	f.accept(func(ctx context.Context, c net.Conn) {
		serveSocks5Conn(c, func(_ context.Context, addr string) (net.Conn, error) {
			r, err := f.dialRemoteAddr(ctx, addr)
			if err != nil {
				return nil, err
			}
			return f.track(r, nil)
		})
	})
}

// serveSocks5Conn 纯 Go RFC 1928 SOCKS5 服务端（仅监听本机回环，无认证，支持 IPv4 / 域名 / IPv6 CONNECT）。
func serveSocks5Conn(c net.Conn, dial func(context.Context, string) (net.Conn, error)) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	noAuth := false
	for _, m := range methods {
		if m == 0x00 {
			noAuth = true
			break
		}
	}
	if !noAuth {
		_, _ = c.Write([]byte{0x05, 0xff})
		return
	}
	if _, err := c.Write([]byte{0x05, 0x00}); err != nil {
		return
	}
	var req [4]byte
	if _, err := io.ReadFull(c, req[:]); err != nil || req[0] != 0x05 {
		return
	}
	var host string
	switch req[3] {
	case 0x01: // IPv4
		var ip [4]byte
		if _, err := io.ReadFull(c, ip[:]); err != nil {
			return
		}
		host = net.IP(ip[:]).String()
	case 0x03: // 域名
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		dom := make([]byte, int(l[0]))
		if _, err := io.ReadFull(c, dom); err != nil {
			return
		}
		host = string(dom)
	case 0x04: // IPv6
		var ip [16]byte
		if _, err := io.ReadFull(c, ip[:]); err != nil {
			return
		}
		host = net.IP(ip[:]).String()
	default:
		_, _ = c.Write([]byte{0x05, 0x08, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	var portBuf [2]byte
	if _, err := io.ReadFull(c, portBuf[:]); err != nil {
		return
	}
	if req[1] != 0x01 { // 仅支持 CONNECT（读完完整请求再回复，避免对端未读完触发 TCP RST 或管道死锁）
		_, _ = c.Write([]byte{0x05, 0x07, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	port := int(portBuf[0])<<8 | int(portBuf[1])
	dst := net.JoinHostPort(host, strconv.Itoa(port))
	_ = c.SetDeadline(time.Time{})
	rc, err := dial(context.Background(), dst)
	if err != nil {
		_, _ = c.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer rc.Close()
	if _, err := c.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	copyTCP(c, rc)
}

// ReachResult 这台电脑连一个域名的端口。
type ReachResult struct {
	IPs []string `json:"ips"`
	OK  bool     `json:"ok"`
	Why string   `json:"why,omitempty"` // resolve（解析不了）| refused | timeout | error
	Msg string   `json:"msg,omitempty"`
}

// Reach 解析域名、连一下端口（用域名直接打开网站前看看行不行）。
func Reach(host string, port int, timeout time.Duration) ReachResult {
	var r ReachResult
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil || len(ips) == 0 {
		r.Why, r.Msg = "resolve", fmt.Sprint(err)
		return r
	}
	r.IPs = ips
	p := probePort(host, port, timeout)
	r.OK, r.Why, r.Msg = p.OK, p.Why, p.Msg
	return r
}

// preferredPort 同一个地址尽量用同一个本机端口（20000～39999）：浏览器按地址记登录状态，换了端口要重新登录。
func preferredPort(key string) int {
	h := fnv.New32a()
	io.WriteString(h, key)
	return 20000 + int(h.Sum32()%20000)
}

// dial 从服务器那边连目标地址；到服务器的连接断了就重连。
func (f *forward) dial(ctx context.Context) (net.Conn, error) {
	f.reopen.Lock() // 断线时同时进来的几个连接只重连一次
	f.mu.Lock()
	tn, addr, closed := f.tn, f.addr, f.closed
	f.mu.Unlock()
	if closed {
		f.reopen.Unlock()
		return nil, errors.New("转发已关闭")
	}
	if tn == nil || !tn.EnsureAlive(ctx) {
		if ctx.Err() != nil {
			f.reopen.Unlock()
			return nil, ctx.Err()
		}
		if tn != nil {
			tn.Close()
		}
		var err error
		if tn, err = f.open(); err != nil {
			f.reopen.Unlock()
			return nil, err
		}
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			f.reopen.Unlock()
			tn.Close()
			return nil, errors.New("转发已关闭")
		}
		f.tn, f.addr, addr = tn, "", ""
		f.mu.Unlock()
	}
	f.reopen.Unlock()
	if addr == "" {
		host := f.spec.Host
		if host == "" {
			host = "127.0.0.1"
		}
		addr = net.JoinHostPort(host, strconv.Itoa(f.spec.Port))
		if f.spec.Container != "" {
			var err error
			if addr, err = tn.ContainerAddr(ctx, f.spec.Container, f.spec.Port); err != nil {
				return nil, err
			}
		}
		f.mu.Lock()
		f.addr = addr
		f.mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c, err := tn.Dial(ctx, addr)
	if err != nil {
		f.mu.Lock()
		f.addr = "" // 容器重启后 IP 会变：下次重新查
		f.mu.Unlock()
		if f.spec.Container != "" {
			return nil, fmt.Errorf("容器 %s：%w", f.spec.Container, err)
		}
		return nil, err // Tunnel.Dial 的错误已经说了哪台服务器、哪个地址
	}
	return c, nil
}

func (f *forward) serve() {
	f.accept(func(ctx context.Context, c net.Conn) {
		r, err := f.dial(ctx)
		f.bridge(c, r, err)
	})
}

func copyTCP(a, b net.Conn) {
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}
	go pipe(a, b)
	go pipe(b, a)
	<-done
	// 首方向结束后给反向短暂排空窗口；SSH 通道可能忽略 SetDeadline，超时后强制关双端避免泄漏。
	deadline := time.Now().Add(5 * time.Second)
	_ = a.SetReadDeadline(deadline)
	_ = b.SetReadDeadline(deadline)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = a.Close()
		_ = b.Close()
		<-done
	}
}

// serveHTTP 按域名转发网站：nginx 按请求里的 Host 选网站，原样转 TCP 的话 Host 是本机的地址，只能看到默认站点。
// 这里收 HTTP 请求，Host 换成网站的域名再经 SSH 发过去（WebSocket 也能用）；
// 网站跳转到自己域名的地址、Cookie 写了域名的，换回本机的地址，不然浏览器会跳走、存不下 Cookie。
type trackedListener struct {
	net.Listener
	f *forward
}

func (l trackedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return l.f.track(c, func() {})
}

func (f *forward) serveHTTP() {
	var listenerErr error
	defer func() { f.listenerDone(listenerErr) }()
	vhost := f.spec.VHost
	scheme := "http"
	if f.spec.TLS {
		scheme = "https"
	}
	hostPort := vhost
	if (scheme == "http" && f.spec.Port != 80) || (scheme == "https" && f.spec.Port != 443) {
		hostPort = net.JoinHostPort(vhost, strconv.Itoa(f.spec.Port))
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			c, err := f.dial(ctx)
			if err != nil {
				return nil, err
			}
			return f.track(c, nil)
		},
		TLSClientConfig:     &tls.Config{ServerName: vhost, InsecureSkipVerify: true}, // 经 SSH 连服务器本机，证书多半是给域名签的或自签名的
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	}
	rp := &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = scheme, hostPort, hostPort
			if pr.In.Header.Get("Origin") != "" { // 有的网站校验 Origin 和自己的地址一致
				pr.Out.Header.Set("Origin", scheme+"://"+hostPort)
			}
			if r := pr.In.Header.Get("Referer"); r != "" {
				pr.Out.Header.Set("Referer", localToSite(r, pr.In.Host, scheme+"://"+hostPort))
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			lh, _ := resp.Request.Context().Value(localHostKey{}).(string)
			local := "http://" + lh
			if loc := resp.Header.Get("Location"); loc != "" {
				resp.Header.Set("Location", siteToLocal(loc, vhost, local))
			}
			if cs := resp.Header.Values("Set-Cookie"); len(cs) > 0 {
				resp.Header.Del("Set-Cookie")
				for _, c := range cs {
					resp.Header.Add("Set-Cookie", reCookieDomain.ReplaceAllString(c, ""))
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "Ferry：经服务器连不上 "+f.spec.to()+"："+err.Error(), http.StatusBadGateway)
		},
	}
	// 浏览器用的本机地址（如 nginx-38717.localhost:38717）：ModifyResponse 里换回地址时用
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), localHostKey{}, r.Host)))
	})
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	f.mu.Lock()
	f.httpServer = srv
	f.mu.Unlock()
	listenerErr = srv.Serve(trackedListener{f.ln, f})
	tr.CloseIdleConnections()
}

var reCookieDomain = regexp.MustCompile(`(?i);\s*domain=[^;]*`)

// siteToLocal 跳转地址指向网站自己的域名时换成本机的地址（其他网站的不动）。
func siteToLocal(loc, vhost, local string) string {
	u, err := url.Parse(loc)
	if err != nil || !u.IsAbs() || !strings.EqualFold(u.Hostname(), vhost) {
		return loc
	}
	l, err := url.Parse(local)
	if err != nil {
		return loc
	}
	u.Scheme, u.Host = l.Scheme, l.Host
	return u.String()
}

// localToSite 本机地址换成网站的地址（Referer）。
func localToSite(ref, localHost, site string) string {
	u, err := url.Parse(ref)
	if err != nil || !strings.EqualFold(u.Host, localHost) {
		return ref
	}
	s, err := url.Parse(site)
	if err != nil {
		return ref
	}
	u.Scheme, u.Host = s.Scheme, s.Host
	return u.String()
}

type localHostKey struct{}

func (f *forward) idle() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.spec.Persistent {
		return false
	}
	return f.active == 0 && time.Since(f.last) > forwardIdle
}

func (f *forward) reap() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-f.done:
			return
		case <-t.C:
		}
		if f.idle() {
			f.close()
			return
		}
	}
}

func (f *forward) close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	streams := make([]*forwardStream, 0, len(f.streams))
	for c := range f.streams {
		streams = append(streams, c)
	}
	var failed *ForwardInfo
	if f.failure != "" {
		failed = f.infoLocked()
		failed.Active = 0
		failed.owner = nil
		failed.failedAt = time.Now()
	}
	tn := f.tn
	f.tn = nil
	lifeCancel := f.lifeCancel
	f.mu.Unlock()
	if lifeCancel != nil {
		lifeCancel()
	}
	for _, c := range streams {
		c.Close()
	}
	if f.ln != nil {
		f.ln.Close()
	}
	if tn != nil {
		tn.Close()
	}
	forwards.Lock()
	if forwards.m[f.key] == f {
		delete(forwards.m, f.key)
		if failed != nil {
			forwards.failures = append(forwards.failures, *failed)
			if len(forwards.failures) > 32 {
				forwards.failures = forwards.failures[1:]
			}
		}
	}
	forwards.Unlock()
	if f.done != nil {
		close(f.done)
	}
}

func (f *forward) info() *ForwardInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.infoLocked()
}

func (f *forward) infoLocked() *ForwardInfo {
	server := ""
	if f.tn != nil {
		server = f.tn.Label()
	}
	kind := f.spec.kind()
	host := f.spec.Host
	if kind == "local" && f.spec.Container == "" && host == "" {
		host = "127.0.0.1"
	}
	if kind == "reverse" && host == "" {
		host = "127.0.0.1"
	}
	port := f.spec.Port
	if kind == "reverse" && f.remotePort > 0 {
		port = f.remotePort
	}
	return &ForwardInfo{
		ID:                 f.id,
		Kind:               kind,
		Local:              f.local,
		RequestedLocalPort: f.spec.LocalPort,
		RemotePort:         f.remotePort,
		Host:               host,
		Port:               port,
		LocalAddr:          f.spec.LocalAddr,
		Container:          f.spec.Container,
		VHost:              f.spec.VHost,
		PresetID:           f.spec.PresetID,
		Persistent:         f.spec.Persistent,
		Target:             f.spec.Target,
		To:                 f.spec.to(),
		Server:             server,
		Config:             f.config,
		Since:              f.since,
		Active:             f.active,
		Draining:           f.draining,
		Failure:            f.failure,
		owner:              f,
	}
}

// Forwards 开着的转发。
func Forwards() []ForwardInfo { return ListForwards(false) }

// ListForwards 可附带最近 10 分钟的监听故障，供界面区别异常退出与主动关闭。
func ListForwards(includeFailed bool) []ForwardInfo {
	forwards.Lock()
	list := make([]*forward, 0, len(forwards.m))
	for _, f := range forwards.m {
		list = append(list, f)
	}
	out := make([]ForwardInfo, 0, len(list))
	if includeFailed {
		for _, info := range forwards.failures {
			if time.Since(info.failedAt) < 10*time.Minute {
				out = append(out, info)
			}
		}
	}
	forwards.Unlock()
	for _, f := range list {
		f.mu.Lock()
		if !f.closed {
			info := f.infoLocked()
			info.owner = nil
			out = append(out, *info)
		}
		f.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Local != out[j].Local {
			return out[i].Local < out[j].Local
		}
		if out[i].RemotePort != out[j].RemotePort {
			return out[i].RemotePort < out[j].RemotePort
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// CloseForwards 关掉本机端口是 local 的转发；local 为 0 时全部关掉（ferry serve 退出时）。返回关了几个。
func CloseForwards(local int) int {
	forwards.Lock()
	var list []*forward
	for _, f := range forwards.m {
		if local == 0 || f.local == local {
			list = append(list, f)
		}
	}
	forwards.Unlock()
	for _, f := range list {
		f.close()
	}
	return len(list)
}

// DrainForward 停止接入并保留现有连接，最后一条退出时释放隧道。
func DrainForward(id string) error {
	forwards.Lock()
	var f *forward
	for _, entry := range forwards.m {
		if id != "" && entry.id == id {
			f = entry
			break
		}
	}
	forwards.Unlock()
	if f == nil {
		return errors.New("隧道不存在")
	}
	f.mu.Lock()
	if f.closed || f.draining {
		f.mu.Unlock()
		return nil
	}
	f.draining = true
	empty := f.active == 0
	srv := f.httpServer
	f.mu.Unlock()
	if srv != nil {
		// Shutdown 立即停止监听并关闭所有空闲 HTTP/1.1 Keep-Alive 连接，同时等待在途响应完成。
		srv.SetKeepAlivesEnabled(false)
		if empty {
			f.close()
			return nil
		}
		safe.Go("排空网站转发", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
		})
		return nil
	}
	if empty {
		f.close()
	} else {
		f.ln.Close()
	}
	return nil
}

// CloseForwardByID 按隧道唯一 ID 关掉转发（支持 local / reverse / socks）。
func CloseForwardByID(id string) int {
	id = strings.TrimSpace(id)
	if id == "" {
		return 0
	}
	forwards.Lock()
	var list []*forward
	for _, f := range forwards.m {
		if f.id == id {
			list = append(list, f)
		}
	}
	forwards.Unlock()
	for _, f := range list {
		f.close()
	}
	return len(list)
}
