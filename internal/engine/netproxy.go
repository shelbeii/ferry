package engine

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
)

// 经这台电脑下载：服务器连不上软件源时，在服务器上开一个只监听 127.0.0.1 的端口（SSH 反向转发），
// 连进来的请求由这台电脑上的代理代为访问外网。服务器上的 dnf / yum / apt、模板里的 curl 照常工作
// （依赖由它们自己算），只是下载走这台电脑的网络。用一次性的账号密码，安装结束就关掉。

var errNetProxyBlocked = errors.New("禁止经本机下载代理访问本机回环、未指定或链路本地地址")

// netProxy 一次安装期间的代理。
type netProxy struct {
	ln    net.Listener
	URL   string // 给服务器用的代理地址（带账号密码）：http://ferry:<密码>@127.0.0.1:<端口>
	auth  string // Proxy-Authorization 的值
	bytes atomic.Int64
	reqs  atomic.Int64

	mu            sync.Mutex
	failed        map[string]string // 这台电脑也连不上的地址 → 原因
	conns         map[net.Conn]bool
	ctx           context.Context
	cancel        context.CancelFunc
	tr            *http.Transport // 直连目标（强制 Control 校验目标 IP）
	proxyTr       *http.Transport // 经本机上游代理转发（允许连本机上游代理端口，请求前先校验目标主机与解析 IP）
	proxyFunc     func(*http.Request) (*url.URL, error)
	lookupIP      func(ctx context.Context, host string) ([]net.IPAddr, error)
	allowLoopback bool // 仅单元测试允许访问 127.0.0.1 / ::1（httptest 本地服务端）
}

// listener 能在服务器上监听的连接（*remote.Client）。
type listener interface {
	ListenRemote(addr string) (net.Listener, error)
}

// startNetProxy 在服务器上开代理端口。服务器的 sshd 不允许端口转发时报错。
func startNetProxy(c listener) (*netProxy, error) {
	ln, err := c.ListenRemote("127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("服务器的 sshd 不允许端口转发（sshd_config 里 AllowTcpForwarding no？），没法经这台电脑下载：%w", err)
	}
	return serveNetProxy(ln), nil
}

// serveNetProxy 在 ln 上提供代理服务（ln 的端口就是服务器上的端口）。
func serveNetProxy(ln net.Listener) *netProxy {
	b := make([]byte, 12)
	rand.Read(b)
	pass := hex.EncodeToString(b)
	port := 0
	if a, ok := ln.Addr().(*net.TCPAddr); ok {
		port = a.Port
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &netProxy{
		ln:        ln,
		URL:       fmt.Sprintf("http://ferry:%s@127.0.0.1:%d", pass, port),
		auth:      "Basic " + base64.StdEncoding.EncodeToString([]byte("ferry:"+pass)),
		failed:    map[string]string{},
		conns:     map[net.Conn]bool{},
		ctx:       ctx,
		cancel:    cancel,
		proxyFunc: http.ProxyFromEnvironment,
		lookupIP:  net.DefaultResolver.LookupIPAddr,
	}
	safeDialer := p.safeDialer()
	plainDialer := &net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}
	p.tr = &http.Transport{
		DialContext:           safeDialer.DialContext,
		ResponseHeaderTimeout: 2 * time.Minute,
		DisableCompression:    true, // 原样转发
		MaxIdleConnsPerHost:   8,
	}
	p.proxyTr = &http.Transport{
		Proxy:                 p.resolveProxy, // 这台电脑自己要走上游代理（如本地 127.0.0.1:7890）时照样走
		DialContext:           plainDialer.DialContext,
		ResponseHeaderTimeout: 2 * time.Minute,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   8,
	}
	// 代理跑在桌面版的后台进程里：出错只断这一条连接，不能让整个进程退出
	go func() {
		defer safe.Recover("下载代理", nil)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.track(c, true)
			go func() {
				defer safe.Recover("下载代理的连接", nil)
				defer p.track(c, false)
				defer c.Close()
				p.serve(c)
			}()
		}
	}()
	return p
}

func (p *netProxy) track(c net.Conn, on bool) {
	p.mu.Lock()
	if on {
		if p.ctx.Err() != nil {
			p.mu.Unlock()
			c.Close()
			return
		}
		p.conns[c] = true
	} else {
		delete(p.conns, c)
	}
	p.mu.Unlock()
}

// Close 关掉服务器上的端口和还开着的连接。
func (p *netProxy) Close() {
	p.cancel()
	p.ln.Close()
	p.mu.Lock()
	for c := range p.conns {
		c.Close()
	}
	p.mu.Unlock()
	p.tr.CloseIdleConnections()
	if p.proxyTr != nil {
		p.proxyTr.CloseIdleConnections()
	}
}

func (p *netProxy) resolveProxy(req *http.Request) (*url.URL, error) {
	pf := p.proxyFunc
	if pf == nil {
		pf = http.ProxyFromEnvironment
	}
	return pf(req)
}

func (p *netProxy) safeDialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   20 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			if p.allowLoopback {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return errNetProxyBlocked
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return errNetProxyBlocked
			}
			return checkNetProxyAddr(addr)
		},
	}
}

// checkNetProxyAddr 拦截回环（127.0.0.0/8、::1）、未指定（0.0.0.0/8、::）与链路本地（169.254.0.0/16、fe80::/10、链路本地组播）地址，
// 保留公网与企业内网 RFC1918 软件源地址。
func checkNetProxyAddr(addr netip.Addr) error {
	if !addr.IsValid() {
		return errNetProxyBlocked
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return errNetProxyBlocked
	}
	// RFC 1122 0.0.0.0/8（Linux 上连 0.x.x.x 会路由至本机回环）
	if addr.Is4() && addr.As4()[0] == 0 {
		return errNetProxyBlocked
	}
	return nil
}

func parseLegacyIPv4Addr(host string) (netip.Addr, bool) {
	// 拦截十进制/十六进制/八进制单整数 IPv4（如 2130706433、0x7f000001、017700000001）
	if v, err := strconv.ParseUint(host, 0, 32); err == nil {
		b := [4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
		return netip.AddrFrom4(b), true
	}
	// 拦截带前导 0 / 0x 的点分十进制变体（如 0177.0.0.1、0x7f.0.0.1）
	parts := strings.Split(host, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return netip.Addr{}, false
	}
	vals := make([]uint64, len(parts))
	for i, part := range parts {
		if part == "" {
			return netip.Addr{}, false
		}
		v, err := strconv.ParseUint(part, 0, 32)
		if err != nil {
			return netip.Addr{}, false
		}
		vals[i] = v
	}
	var ip uint32
	switch len(vals) {
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1])
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1]<<16 | vals[2])
	case 4:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xff || vals[3] > 0xff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1]<<16 | vals[2]<<8 | vals[3])
	}
	return netip.AddrFrom4([4]byte{byte(ip >> 24), byte(ip >> 16), byte(ip >> 8), byte(ip)}), true
}

func extractNetProxyHostname(hostport string) string {
	h := strings.TrimSpace(hostport)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	return strings.TrimSuffix(strings.TrimSpace(h), ".")
}

func (p *netProxy) checkTargetHost(ctx context.Context, hostport string, resolveDNS bool) error {
	if p.allowLoopback {
		return nil
	}
	host := extractNetProxyHostname(hostport)
	if host == "" {
		return errNetProxyBlocked
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return errNetProxyBlocked
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return checkNetProxyAddr(addr)
	}
	if addr, ok := parseLegacyIPv4Addr(host); ok {
		return checkNetProxyAddr(addr)
	}
	if !resolveDNS {
		return nil
	}
	lookup := p.lookupIP
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	ips, err := lookup(ctx, host)
	if err != nil {
		return nil
	}
	for _, ipa := range ips {
		addr, ok := netip.AddrFromSlice(ipa.IP)
		if !ok {
			return errNetProxyBlocked
		}
		if err := checkNetProxyAddr(addr); err != nil {
			return err
		}
	}
	return nil
}

// Summary 经这台电脑下载了多少；这台电脑也连不上的地址。
func (p *netProxy) Summary() (bytes, reqs int64, failed []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for host, why := range p.failed {
		failed = append(failed, host+"（"+why+"）")
	}
	sort.Strings(failed)
	return p.bytes.Load(), p.reqs.Load(), failed
}

func (p *netProxy) fail(host string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.failed) < 20 {
		p.failed[host] = shortNetErr(err)
	}
}

// serve 一条连接上的请求：CONNECT（https）建隧道；其余（http）代为请求，连接可以复用。
func (p *netProxy) serve(c net.Conn) {
	br := bufio.NewReader(c)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if req.Header.Get("Proxy-Authorization") != p.auth {
			io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"ferry\"\r\nContent-Length: 0\r\n\r\n")
			if req.Body != nil {
				io.Copy(io.Discard, req.Body)
			}
			continue
		}
		p.reqs.Add(1)
		if req.Method == http.MethodConnect {
			p.tunnel(c, br, req.Host)
			return
		}
		if !p.forward(c, req) {
			return
		}
	}
}

// tunnel CONNECT：连上目标后原样双向转发（https 的内容这台电脑看不到）。
// 若本机配置了 HTTPS_PROXY / HTTP_PROXY（遵守 NO_PROXY），自动经上游代理建立隧道。
func (p *netProxy) tunnel(c net.Conn, br *bufio.Reader, host string) {
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "443")
	}
	var (
		up  net.Conn
		err error
	)
	proxyURL, perr := p.resolveProxy(&http.Request{URL: &url.URL{Scheme: "https", Host: host}})
	useUpstream := perr == nil && proxyURL != nil
	if err = p.checkTargetHost(p.ctx, host, useUpstream); err != nil {
		p.fail(host, err)
		io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
		return
	}
	if useUpstream {
		up, err = remote.DialViaProxy(p.ctx, proxyURL.String(), host, 20*time.Second)
	} else {
		up, err = p.safeDialer().DialContext(p.ctx, "tcp", host)
	}
	if err != nil {
		p.fail(host, err)
		if errors.Is(err, errNetProxyBlocked) {
			io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
		} else {
			fmt.Fprintf(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		}
		return
	}
	p.track(up, true)
	defer p.track(up, false)
	defer up.Close()
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	closeWrite := func(conn net.Conn) {
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		defer safe.Recover("下载代理转发", nil)
		io.Copy(up, br) // 客户端在 CONNECT 后马上发的数据可能已经读进 br 里了
		closeWrite(up)
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		defer safe.Recover("下载代理转发", nil)
		n, _ := io.Copy(c, up)
		p.bytes.Add(n)
		closeWrite(c)
	}()
	<-done
	// SSH 反向通道可能忽略 SetDeadline，给另一方向短暂排空后强制双端关闭防协程与上游套接字泄漏。
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_ = up.SetDeadline(time.Now().Add(5 * time.Second))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = up.Close()
		_ = c.Close()
		<-done
	}
}

// forward 普通 http 请求：代为请求、原样写回。返回能不能接着在这条连接上读下一个请求。
func (p *netProxy) forward(c net.Conn, req *http.Request) bool {
	if req.URL == nil || req.URL.Host == "" {
		io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
		return false
	}
	out := req.Clone(p.ctx)
	out.RequestURI = ""
	for _, h := range []string{"Proxy-Authorization", "Proxy-Connection", "Connection", "Keep-Alive", "Te", "Trailer", "Upgrade"} {
		out.Header.Del(h)
	}
	proxyURL, perr := p.resolveProxy(out)
	useUpstream := perr == nil && proxyURL != nil
	if err := p.checkTargetHost(p.ctx, req.URL.Host, useUpstream); err != nil {
		p.fail(req.URL.Host, err)
		msg := err.Error()
		fmt.Fprintf(c, "HTTP/1.1 403 Forbidden\r\nConnection: close\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\n\r\n%s", len(msg), msg)
		return false
	}
	tr := p.tr
	if useUpstream && p.proxyTr != nil {
		tr = p.proxyTr
	}
	resp, err := tr.RoundTrip(out)
	if err != nil {
		p.fail(req.URL.Host, err)
		if errors.Is(err, errNetProxyBlocked) {
			msg := errNetProxyBlocked.Error()
			fmt.Fprintf(c, "HTTP/1.1 403 Forbidden\r\nConnection: close\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\n\r\n%s", len(msg), msg)
			return false
		}
		msg := "这台电脑也连不上 " + req.URL.Host + "：" + shortNetErr(err)
		fmt.Fprintf(c, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\n\r\n%s", len(msg), msg)
		return false
	}
	defer resp.Body.Close()
	canKeepAlive := !req.Close && !resp.Close &&
		(resp.ContentLength >= 0 || len(resp.TransferEncoding) > 0 ||
			resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified ||
			req.Method == http.MethodHead)
	resp.Close = !canKeepAlive
	cw := &countWriter{w: c}
	err = resp.Write(cw)
	p.bytes.Add(cw.n)
	return err == nil && canKeepAlive
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

// shortNetErr 网络错误的简短说法。
func shortNetErr(err error) string {
	var dns *net.DNSError
	switch {
	case errors.As(err, &dns):
		return "域名解析失败"
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timeout"):
		return "超时"
	case strings.Contains(err.Error(), "refused"):
		return "连接被拒绝"
	}
	s := err.Error()
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}
