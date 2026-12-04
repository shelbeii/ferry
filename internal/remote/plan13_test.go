package remote

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// startMockSSH 启动支持 exec 与 direct-tcpip 端口转发的本地测试 SSH 服务器。
func startMockSSH(t *testing.T, authCfg *ssh.ServerConfig, execOut string) (host string, port int, hostKey ssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	authCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, authCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					switch ch.ChannelType() {
					case "direct-tcpip":
						var payload struct {
							DestAddr string
							DestPort uint32
							OrigAddr string
							OrigPort uint32
						}
						if err := ssh.Unmarshal(ch.ExtraData(), &payload); err != nil {
							_ = ch.Reject(ssh.ConnectionFailed, err.Error())
							continue
						}
						targetConn, derr := net.DialTimeout("tcp", net.JoinHostPort(payload.DestAddr, strconv.Itoa(int(payload.DestPort))), 3*time.Second)
						if derr != nil {
							_ = ch.Reject(ssh.ConnectionFailed, derr.Error())
							continue
						}
						channel, creqs, aerr := ch.Accept()
						if aerr != nil {
							_ = targetConn.Close()
							continue
						}
						go ssh.DiscardRequests(creqs)
						go func() {
							defer channel.Close()
							defer targetConn.Close()
							go io.Copy(targetConn, channel)
							io.Copy(channel, targetConn)
						}()
					case "session":
						channel, creqs, aerr := ch.Accept()
						if aerr != nil {
							continue
						}
						go func() {
							defer channel.Close()
							for req := range creqs {
								if req.Type == "exec" {
									_ = req.Reply(true, nil)
									_, _ = io.WriteString(channel, execOut+"\n")
									var status [4]byte
									_, _ = channel.SendRequest("exit-status", false, status[:])
									return
								}
								_ = req.Reply(false, nil)
							}
						}()
					default:
						_ = ch.Reject(ssh.UnknownChannelType, "unsupported")
					}
				}
			}(nc)
		}
	}()

	ta := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", ta.Port, signer.PublicKey()
}

func TestProxyJumpSingleAndDoubleHop(t *testing.T) {
	makeCfg := func() *ssh.ServerConfig {
		return &ssh.ServerConfig{
			PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
				if c.User() == "ops" && string(pass) == "pass123" {
					return nil, nil
				}
				return nil, errors.New("bad password")
			},
		}
	}
	b1Host, b1Port, b1Key := startMockSSH(t, makeCfg(), "bastion1")
	b2Host, b2Port, b2Key := startMockSSH(t, makeCfg(), "bastion2")
	tHost, tPort, tKey := startMockSSH(t, makeCfg(), "target-ok")

	pw := func() (string, error) { return "pass123", nil }
	hop1 := &Options{
		Host: b1Host, Port: b1Port, User: "ops", Auth: "password", Password: pw,
		HostKey: ssh.FingerprintSHA256(b1Key), JumpLabel: "bastion1",
	}
	hop2 := &Options{
		Host: b2Host, Port: b2Port, User: "ops", Auth: "password", Password: pw,
		HostKey: ssh.FingerprintSHA256(b2Key), JumpLabel: "bastion2", Jump: hop1,
	}

	// 双跳 ProxyJump：local → bastion1 → bastion2 → target
	cl, err := DialContext(context.Background(), Options{
		Host: tHost, Port: tPort, User: "ops", Auth: "password", Password: pw,
		HostKey: ssh.FingerprintSHA256(tKey), Jump: hop2,
	})
	if err != nil {
		t.Fatalf("双跳 ProxyJump 建连失败: %v", err)
	}
	out, res, err := cl.Output("echo hi")
	if err != nil || res.Code != 0 || strings.TrimSpace(out) != "target-ok" {
		t.Fatalf("经双跳板机执行命令失败: out=%q res=%+v err=%v", out, res, err)
	}
	// 级联关闭跳板机连接
	if err := cl.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	if cl.Alive() || cl.jump.Alive() || cl.jump.jump.Alive() {
		t.Fatal("Close 应级联释放全部跳板机连接")
	}

	// 跳板机未知主机公钥时，UnknownHostError 应带 JumpLabel
	t.Setenv("FERRY_HOME", t.TempDir())
	_, err = DialContext(context.Background(), Options{
		Host: tHost, Port: tPort, User: "ops", Auth: "password", Password: pw,
		HostKey: ssh.FingerprintSHA256(tKey),
		Jump: &Options{
			Host: b1Host, Port: b1Port, User: "ops", Auth: "password", Password: pw,
			JumpLabel: "corp-bastion",
		},
	})
	var uh *UnknownHostError
	if !errors.As(err, &uh) || uh.JumpLabel != "corp-bastion" {
		t.Fatalf("应返回带 JumpLabel 的 UnknownHostError: %v", err)
	}
}

func TestDialViaSOCKS5AndHTTPConnect(t *testing.T) {
	// 启动回显目标服务
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// 1. Mock SOCKS5（要求用户名密码认证）
	s5Ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s5Ln.Close()
	go func() {
		for {
			c, err := s5Ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var head [2]byte
				if _, err := io.ReadFull(conn, head[:]); err != nil {
					return
				}
				methods := make([]byte, head[1])
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x02}) // 选用户名密码认证
				var authHead [2]byte
				if _, err := io.ReadFull(conn, authHead[:]); err != nil {
					return
				}
				u := make([]byte, authHead[1])
				_, _ = io.ReadFull(conn, u)
				var pLen [1]byte
				_, _ = io.ReadFull(conn, pLen[:])
				p := make([]byte, pLen[0])
				_, _ = io.ReadFull(conn, p)
				if string(u) != "alice" || string(p) != "s3cr3t" {
					_, _ = conn.Write([]byte{0x01, 0x01})
					return
				}
				_, _ = conn.Write([]byte{0x01, 0x00})
				var req [4]byte
				if _, err := io.ReadFull(conn, req[:]); err != nil {
					return
				}
				var host string
				switch req[3] {
				case 0x01:
					var ip [4]byte
					_, _ = io.ReadFull(conn, ip[:])
					host = net.IP(ip[:]).String()
				case 0x03:
					var l [1]byte
					_, _ = io.ReadFull(conn, l[:])
					buf := make([]byte, l[0])
					_, _ = io.ReadFull(conn, buf)
					host = string(buf)
				}
				var portBuf [2]byte
				_, _ = io.ReadFull(conn, portBuf[:])
				port := binary.BigEndian.Uint16(portBuf[:])
				up, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
				if err != nil {
					_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer up.Close()
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				go io.Copy(up, conn)
				io.Copy(conn, up)
			}(c)
		}
	}()

	conn, err := DialViaProxy(context.Background(), "socks5://alice:s3cr3t@"+s5Ln.Addr().String(), echoLn.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("SOCKS5 拨号失败: %v", err)
	}
	_, _ = io.WriteString(conn, "hello-socks5")
	buf := make([]byte, 12)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "hello-socks5" {
		t.Fatalf("SOCKS5 数据回显不符: %q %v", buf, err)
	}
	_ = conn.Close()

	// 错误密码时，错误信息不能泄漏明文密码
	if _, err := DialViaProxy(context.Background(), "socks5://alice:wrongpass@"+s5Ln.Addr().String(), echoLn.Addr().String(), 5*time.Second); err == nil || strings.Contains(err.Error(), "wrongpass") {
		t.Fatalf("SOCKS5 认证失败应报错且隐藏密码: %v", err)
	}

	// 2. Mock HTTP CONNECT 代理
	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer httpLn.Close()
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("bob:pw"))
	go func() {
		for {
			c, err := httpLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect || req.Header.Get("Proxy-Authorization") != wantAuth {
					_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Auth Required\r\n\r\n")
					return
				}
				up, err := net.Dial("tcp", req.Host)
				if err != nil {
					_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer up.Close()
				_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go io.Copy(up, br)
				io.Copy(conn, up)
			}(c)
		}
	}()

	conn2, err := DialViaProxy(context.Background(), "http://bob:pw@"+httpLn.Addr().String(), echoLn.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("HTTP CONNECT 拨号失败: %v", err)
	}
	_, _ = io.WriteString(conn2, "hello-http")
	buf2 := make([]byte, 10)
	if _, err := io.ReadFull(conn2, buf2); err != nil || string(buf2) != "hello-http" {
		t.Fatalf("HTTP CONNECT 数据回显不符: %q %v", buf2, err)
	}
	_ = conn2.Close()
}

func TestInteractiveMFAChallenge(t *testing.T) {
	cfg := &ssh.ServerConfig{
		KeyboardInteractiveCallback: func(c ssh.ConnMetadata, client ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			ans, err := client("MFA", "Authenticator", []string{"Verification code:"}, []bool{false})
			if err != nil || len(ans) != 1 || ans[0] != "654321" {
				return nil, errors.New("invalid otp")
			}
			return nil, nil
		},
	}
	host, port, key := startMockSSH(t, cfg, "mfa-ok")

	called := false
	cl, err := DialContext(context.Background(), Options{
		Host: host, Port: port, User: "ops", Auth: "password",
		HostKey:  ssh.FingerprintSHA256(key),
		Password: func() (string, error) { return "regular-pass", nil },
		Challenge: func(name, instruction string, questions []string, echos []bool) ([]string, error) {
			called = true
			return []string{"654321"}, nil
		},
	})
	if err != nil {
		t.Fatalf("MFA 交互认证失败: %v", err)
	}
	defer cl.Close()
	if !called {
		t.Fatal("预期调用 MFA Challenge 回调，但未被调用")
	}
	out, _, err := cl.Output("whoami")
	if err != nil || strings.TrimSpace(out) != "mfa-ok" {
		t.Fatalf("MFA 后执行命令失败: %q %v", out, err)
	}
}

func TestParseSSHConfig(t *testing.T) {
	dir := t.TempDir()
	inc := filepath.Join(dir, "extra.conf")
	if err := os.WriteFile(inc, []byte(`
Host prod-db
  HostName 10.0.5.10
  ProxyJump bastion
`), 0o600); err != nil {
		t.Fatal(err)
	}
	mainCfg := filepath.Join(dir, "config")
	if err := os.WriteFile(mainCfg, []byte(`
Include extra.conf

Host bastion
  HostName 203.0.113.5
  User ops
  Port 2222
  IdentityFile ~/.ssh/id_bastion

Host unsafe-box
  HostName 10.0.9.9
  ProxyCommand ssh -W %h:%p evil

Host * !bastion
  User deployer
  Port 2200
  IdentityFile ~/.ssh/%r_%h.key
`), 0o600); err != nil {
		t.Fatal(err)
	}

	hosts, err := ParseSSHConfig(mainCfg)
	if err != nil {
		t.Fatalf("ParseSSHConfig 失败: %v", err)
	}
	byAlias := map[string]SSHConfigHost{}
	for _, h := range hosts {
		byAlias[h.Alias] = h
	}
	if len(byAlias) != 3 {
		t.Fatalf("预期 3 个具体 Host（跳过通配符），实际 %+v", hosts)
	}
	if b := byAlias["bastion"]; b.HostName != "203.0.113.5" || b.User != "ops" || b.Port != 2222 {
		t.Fatalf("bastion 解析错误: %+v", b)
	}
	if p := byAlias["prod-db"]; p.User != "deployer" || p.Port != 2200 || p.ProxyJump != "bastion" || p.IdentityFile != "~/.ssh/deployer_10.0.5.10.key" {
		t.Fatalf("prod-db 继承或 token 展开错误: %+v", p)
	}
	if u := byAlias["unsafe-box"]; !u.IgnoredProxyCommand {
		t.Fatalf("unsafe-box 应标记 IgnoredProxyCommand: %+v", u)
	}
}
