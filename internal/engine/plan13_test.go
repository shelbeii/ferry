package engine

import (
	"bufio"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/secret"
)

type discardRep struct{}

func (discardRep) Step(string, ...any)           {}
func (discardRep) Info(string, ...any)           {}
func (discardRep) Warn(string, ...any)           {}
func (discardRep) Error(string, ...any)          {}
func (discardRep) Event(string, proto.Event)     {}
func (discardRep) Progress(string, int64, int64) {}
func (discardRep) BuildOutput() io.Writer        { return io.Discard }
func (discardRep) Confirm(string) bool           { return false }
func (discardRep) Secret(string) (string, bool)  { return "", false }

func TestPoolKeyChangesWithProxyAndJump(t *testing.T) {
	f := &config.File{
		Targets: map[string]*config.Target{
			"bastion": {Name: "bastion", Host: "1.1.1.1", Port: 22, User: "ops"},
			"prod":    {Name: "prod", Host: "10.0.0.1", Port: 22, User: "root"},
		},
	}
	k0 := poolKey(f, f.Targets["prod"])

	f.Targets["prod"].Proxy = "socks5://127.0.0.1:1080"
	k1 := poolKey(f, f.Targets["prod"])
	if k1 == k0 {
		t.Fatal("修改 proxy 后 poolKey 必须变化")
	}

	f.Targets["prod"].Jump = &config.JumpSpec{Ref: "bastion"}
	k2 := poolKey(f, f.Targets["prod"])
	if k2 == k1 {
		t.Fatal("修改 jump 后 poolKey 必须变化")
	}

	f.Targets["bastion"].Port = 2222
	k3 := poolKey(f, f.Targets["prod"])
	if k3 == k2 {
		t.Fatal("修改跳板机目标端口后，依赖它的目标 poolKey 必须变化")
	}
}

func TestCredentialsMFAChallenge(t *testing.T) {
	tg := &config.Target{Name: "prod", Host: "10.0.0.5", Port: 22, User: "ops"}

	// 无环境变量、非交互式 Reporter 时返回 NeedError(KindMFA)
	e := &Engine{Rep: discardRep{}, Getenv: func(string) string { return "" }}
	cred := e.credentials(tg)
	_, err := cred.Challenge("MFA", "", []string{"Verification code:"}, []bool{false})
	var need *secret.NeedError
	if !errors.As(err, &need) || need.Kind != secret.KindMFA || need.Env == "" {
		t.Fatalf("非交互下应返回 KindMFA NeedError: %v", err)
	}

	// 通过一次性环境变量传入验证码后直接通过
	e2 := &Engine{Rep: discardRep{}, Getenv: func(k string) string {
		if k == need.Env {
			return "112233"
		}
		return ""
	}}
	ans, err := e2.credentials(tg).Challenge("MFA", "", []string{"Verification code:"}, []bool{false})
	if err != nil || len(ans) != 1 || ans[0] != "112233" {
		t.Fatalf("一次性环境变量应返回验证码: ans=%v err=%v", ans, err)
	}
}

func TestNetProxyTunnelHonorsUpstreamHTTPSProxy(t *testing.T) {
	// 目标回显服务
	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer targetLn.Close()
	go func() {
		for {
			c, err := targetLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// 上游企业代理（验证 CONNECT 确实经过它）
	var upstreamHits atomic.Int32
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upLn.Close()
	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				upstreamHits.Add(1)
				dst, err := net.Dial("tcp", req.Host)
				if err != nil {
					_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer dst.Close()
				_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go io.Copy(dst, br)
				io.Copy(conn, dst)
			}(c)
		}
	}()

	// 启动 netProxy，并通过 proxyFunc 注入上游代理（绕开标准库 ProxyFromEnvironment 对 127.0.0.1 的环回豁免与进程级 sync.Once 缓存）
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	np := serveNetProxy(proxyLn)
	np.allowLoopback = true // 本用例验证上游代理转发至本机回显目标，SSRF 拦截由 TestNetProxyBlocksSSRFTargets 覆盖
	upURL, _ := url.Parse("http://" + upLn.Addr().String())
	np.proxyFunc = http.ProxyURL(upURL)
	defer np.Close()

	// 连接 netProxy 并发送 CONNECT（带上认证头）
	c, err := net.Dial("tcp", proxyLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 从 np.URL 提取 user:pass
	rawAuth := strings.TrimPrefix(np.URL, "http://")
	userPass, _, _ := strings.Cut(rawAuth, "@")
	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(userPass))

	_, _ = io.WriteString(c, "CONNECT "+targetLn.Addr().String()+" HTTP/1.1\r\nHost: "+targetLn.Addr().String()+"\r\nProxy-Authorization: "+authHeader+"\r\n\r\n")
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "200") {
		t.Fatalf("netProxy CONNECT 失败: %q %v", line, err)
	}
	for {
		h, _ := br.ReadString('\n')
		if h == "\r\n" || h == "" {
			break
		}
	}
	_, _ = io.WriteString(c, "ping-via-upstream")
	buf := make([]byte, 17)
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping-via-upstream" {
		t.Fatalf("隧道回显失败: %q %v", buf, err)
	}
	if upstreamHits.Load() == 0 {
		t.Fatal("netProxy HTTPS CONNECT 未走 HTTPS_PROXY 上游代理")
	}
}
