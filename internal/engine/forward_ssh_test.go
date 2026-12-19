package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"golang.org/x/crypto/ssh"
)

// 仅在隔离容器内启用。sshd 监听回环 22222，临时目录中预置 client 和 host.pub。
func TestReviewForwardOpenSSH(t *testing.T) {
	dir := os.Getenv("FERRY_TEST_FORWARD_SSH_DIR")
	if dir == "" {
		t.Skip("需要容器内的临时 OpenSSH 服务")
	}
	isolateFerryHome(t)
	pub, err := os.ReadFile(filepath.Join(dir, "host.pub"))
	if err != nil {
		t.Fatal(err)
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	target := &config.Target{Name: "box", Host: "127.0.0.1", Port: 22222, User: "root", Auth: "key", IdentityFile: filepath.Join(dir, "client"), HostKey: ssh.FingerprintSHA256(key), Plain: true}
	pool := NewPool(time.Minute)
	defer pool.Close()
	f := &config.File{Path: filepath.Join(t.TempDir(), "forward.yaml"), Project: "test", Targets: map[string]*config.Target{"box": target}}
	e := &Engine{File: f, Pool: pool, Rep: silent{}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	shared, err := e.OpenTunnel("box")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	other, err := shared.Dial(t.Context(), listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	echo := func(c net.Conn) {
		if _, err := c.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 4)
		if _, err := io.ReadFull(c, b); err != nil || string(b) != "ping" {
			t.Fatal(string(b), err)
		}
	}
	echo(other)
	for _, kind := range []string{"local", "reverse", "socks"} {
		for round := range 2 {
			var info *ForwardInfo
			switch kind {
			case "local":
				info, err = e.OpenForward(ForwardSpec{Target: "box", Port: port})
			case "reverse":
				info, err = e.OpenReverseForward("box", "127.0.0.1", 0, listener.Addr().String())
			case "socks":
				info, err = e.OpenSocksForward("box", 0)
			}
			if err != nil {
				t.Fatal(kind, err)
			}
			defer CloseForwardByID(info.ID)
			forwards.Lock()
			var session *session
			for _, entry := range forwards.m {
				if entry.id == info.ID {
					entry.mu.Lock()
					session = entry.tn.s
					entry.mu.Unlock()
				}
			}
			forwards.Unlock()
			if session == nil || session.c != shared.s.c {
				t.Fatalf("%s 未复用 SSH", kind)
			}
			dst := info.Local
			if kind == "reverse" {
				dst = info.RemotePort
			}
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", dst), 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(4 * time.Second))
			if kind == "socks" {
				if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
					t.Fatal(err)
				}
				reply := make([]byte, 10)
				if _, err := io.ReadFull(conn, reply[:2]); err != nil || reply[1] != 0 {
					t.Fatal(reply, err)
				}
				if _, err := conn.Write([]byte{5, 1, 0, 1, 127, 0, 0, 1, byte(port >> 8), byte(port)}); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(conn, reply); err != nil || reply[1] != 0 {
					t.Fatal(reply, err)
				}
			}
			echo(conn)
			if round == 1 {
				if err := DrainForward(info.ID); err != nil {
					t.Fatal(err)
				}
				echo(conn)
			}
			if CloseForwardByID(info.ID) != 1 {
				t.Fatal(kind, "关闭失败")
			}
			if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal(kind, "存量流仍活跃", err)
			}
			echo(other)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			res, err := shared.s.c.RunContext(ctx, "true", nil, nil)
			cancel()
			if err != nil || res.Code != 0 {
				t.Fatal(kind, "共享命令通道不可用", err)
			}
		}
	}
}
