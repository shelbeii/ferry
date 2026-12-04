package remote

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DialViaProxy 通过 SOCKS5（socks5:// / socks5h://）或 HTTP/HTTPS CONNECT 代理建立到 targetAddr 的 TCP 隧道。
func DialViaProxy(ctx context.Context, proxyRaw, targetAddr string, timeout time.Duration) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, ErrCanceled
	}
	u, err := url.Parse(strings.TrimSpace(proxyRaw))
	if err != nil {
		return nil, fmt.Errorf("代理地址格式无效：%w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("代理地址缺少主机名")
	}
	port := u.Port()
	if port == "" {
		switch scheme {
		case "socks5", "socks5h":
			port = "1080"
		case "https":
			port = "443"
		default:
			port = "8080"
		}
	}
	proxyAddr := net.JoinHostPort(host, port)
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	d := &net.Dialer{Timeout: timeout}
	nc, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("连接代理 %s 失败：%w", maskProxyAddr(u), err)
	}
	stop := context.AfterFunc(ctx, func() { _ = nc.Close() })
	defer stop()
	_ = nc.SetDeadline(time.Now().Add(timeout))

	var conn net.Conn
	switch scheme {
	case "socks5", "socks5h":
		conn, err = handshakeSOCKS5(nc, u, targetAddr)
	case "http":
		conn, err = handshakeHTTPConnect(nc, u, targetAddr)
	case "https":
		tlsConn := tls.Client(nc, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if err = tlsConn.HandshakeContext(ctx); err != nil {
			_ = nc.Close()
			return nil, fmt.Errorf("与 HTTPS 代理 %s TLS 握手失败：%w", maskProxyAddr(u), err)
		}
		conn, err = handshakeHTTPConnect(tlsConn, u, targetAddr)
	default:
		_ = nc.Close()
		return nil, fmt.Errorf("不支持的代理协议：%q", scheme)
	}
	if err != nil {
		_ = nc.Close()
		if ctx.Err() != nil {
			return nil, ErrCanceled
		}
		return nil, fmt.Errorf("经代理 %s 连接 %s 失败：%w", maskProxyAddr(u), targetAddr, err)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func maskProxyAddr(u *url.URL) string {
	if u == nil {
		return ""
	}
	cp := *u
	if cp.User != nil {
		if _, has := cp.User.Password(); has {
			cp.User = url.UserPassword(cp.User.Username(), "***")
		}
	}
	return strings.ReplaceAll(cp.String(), "%2A%2A%2A", "***")
}

func handshakeSOCKS5(nc net.Conn, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	var user, pass string
	hasAuth := false
	if proxyURL.User != nil {
		user = proxyURL.User.Username()
		pass, _ = proxyURL.User.Password()
		hasAuth = user != "" || pass != ""
	}
	methods := []byte{0x00}
	if hasAuth {
		methods = []byte{0x00, 0x02}
	}
	greet := append([]byte{0x05, byte(len(methods))}, methods...)
	if _, err := nc.Write(greet); err != nil {
		return nil, err
	}
	var resp [2]byte
	if _, err := io.ReadFull(nc, resp[:]); err != nil {
		return nil, err
	}
	if resp[0] != 0x05 {
		return nil, fmt.Errorf("SOCKS5 版本异常：0x%02x", resp[0])
	}
	switch resp[1] {
	case 0x00:
		// 无认证
	case 0x02:
		if !hasAuth {
			return nil, errors.New("SOCKS5 代理要求用户名密码认证")
		}
		if len(user) > 255 || len(pass) > 255 {
			return nil, errors.New("SOCKS5 用户名或密码超过 255 字节")
		}
		authReq := make([]byte, 0, 3+len(user)+len(pass))
		authReq = append(authReq, 0x01, byte(len(user)))
		authReq = append(authReq, user...)
		authReq = append(authReq, byte(len(pass)))
		authReq = append(authReq, pass...)
		if _, err := nc.Write(authReq); err != nil {
			return nil, err
		}
		var authResp [2]byte
		if _, err := io.ReadFull(nc, authResp[:]); err != nil {
			return nil, err
		}
		if authResp[1] != 0x00 {
			return nil, errors.New("SOCKS5 用户名或密码认证失败")
		}
	case 0xff:
		return nil, errors.New("SOCKS5 代理没有可接受的认证方式")
	default:
		return nil, fmt.Errorf("SOCKS5 代理返回不支持的认证方式：0x%02x", resp[1])
	}

	tHost, tPortStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, err
	}
	tPort, err := strconv.Atoi(tPortStr)
	if err != nil || tPort < 1 || tPort > 65535 {
		return nil, fmt.Errorf("目标端口无效：%q", tPortStr)
	}
	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(tHost); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(tHost) > 255 {
			return nil, errors.New("目标域名超过 255 字节")
		}
		req = append(req, 0x03, byte(len(tHost)))
		req = append(req, tHost...)
	}
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], uint16(tPort))
	req = append(req, portBuf[:]...)
	if _, err := nc.Write(req); err != nil {
		return nil, err
	}

	var head [4]byte
	if _, err := io.ReadFull(nc, head[:]); err != nil {
		return nil, err
	}
	if head[0] != 0x05 {
		return nil, fmt.Errorf("SOCKS5 响应版本异常：0x%02x", head[0])
	}
	if head[1] != 0x00 {
		return nil, fmt.Errorf("SOCKS5 转发失败（状态码 0x%02x：%s）", head[1], socks5ReplyText(head[1]))
	}
	// 读取并丢弃代理返回的 BND.ADDR + BND.PORT
	switch head[3] {
	case 0x01:
		var skip [4 + 2]byte
		if _, err := io.ReadFull(nc, skip[:]); err != nil {
			return nil, err
		}
	case 0x04:
		var skip [16 + 2]byte
		if _, err := io.ReadFull(nc, skip[:]); err != nil {
			return nil, err
		}
	case 0x03:
		var ln [1]byte
		if _, err := io.ReadFull(nc, ln[:]); err != nil {
			return nil, err
		}
		skip := make([]byte, int(ln[0])+2)
		if _, err := io.ReadFull(nc, skip); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("SOCKS5 返回未知地址类型：0x%02x", head[3])
	}
	return nc, nil
}

func socks5ReplyText(code byte) string {
	switch code {
	case 0x01:
		return "代理服务器内部错误"
	case 0x02:
		return "代理规则拒绝连接"
	case 0x03:
		return "网络不可达"
	case 0x04:
		return "目标主机不可达"
	case 0x05:
		return "目标拒绝连接"
	case 0x06:
		return "TTL 超时"
	case 0x07:
		return "不支持的命令"
	case 0x08:
		return "不支持的地址类型"
	default:
		return "未知错误"
	}
}

func handshakeHTTPConnect(nc net.Conn, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Connection: Keep-Alive\r\n", targetAddr, targetAddr)
	if proxyURL.User != nil {
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		if user != "" || pass != "" {
			token := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
			fmt.Fprintf(&b, "Proxy-Authorization: Basic %s\r\n", token)
		}
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(nc, b.String()); err != nil {
		return nil, err
	}
	br := bufio.NewReader(nc)
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: targetAddr}}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, err
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP 代理返回 %s", resp.Status)
	}
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: nc, br: br}, nil
	}
	return nc, nil
}

type bufferedConn struct {
	net.Conn
	br *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.br.Read(p)
}
