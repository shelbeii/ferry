package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/remote"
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
	t.Run("AI 文件下载映射和冲突预检", func(t *testing.T) {
		src := []string{filepath.Join(dir, "one/a.txt"), filepath.Join(dir, "two/a.txt")}
		dest := t.TempDir()
		if err := os.WriteFile(filepath.Join(dest, "a (2).txt"), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		var conflict *ExistsError
		if err := e.Download("box", src, dest, false); !errors.As(err, &conflict) || len(conflict.Names) != 1 || conflict.Names[0] != "a (2).txt" {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dest, "a.txt")); !os.IsNotExist(err) {
			t.Fatal("冲突前写入了其他文件")
		}
		for _, tool := range e.aiFileTools(target, false) {
			if tool.Name != "files_download" {
				continue
			}
			in, _ := json.Marshal(map[string]any{"paths": src})
			out, err := tool.Run(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Mappings []struct{ Remote, Local string }
			}
			if json.Unmarshal([]byte(out), &got) != nil || len(got.Mappings) != 2 || got.Mappings[1].Remote != src[1] || filepath.Base(got.Mappings[1].Local) != "a (2).txt" {
				t.Fatal(out)
			}
			if data, err := os.ReadFile(got.Mappings[1].Local); err != nil || string(data) != "second\n" {
				t.Fatal(err, string(data))
			}
			// 软链目录（含内层成环软链）与失效软链实机 OpenSSH 下载验证
			aliasDir := filepath.Join(dir, "alias")
			if _, serr := os.Lstat(aliasDir); serr == nil {
				symOut := t.TempDir()
				maps, derr := e.DownloadWithOptions("box", []string{aliasDir}, symOut, remote.DownloadOptions{})
				if derr != nil || len(maps) != 1 {
					t.Fatalf("OpenSSH 软链目录下载失败：maps=%+v err=%v", maps, derr)
				}
				if data, rerr := os.ReadFile(filepath.Join(symOut, "alias", "a.txt")); rerr != nil || string(data) != "first\n" {
					t.Fatalf("OpenSSH 软链目录内容缺失：%v %q", rerr, string(data))
				}
				if _, lerr := os.Lstat(filepath.Join(symOut, "alias", "loop")); !os.IsNotExist(lerr) {
					t.Fatalf("OpenSSH 软链目录内层环未被跳过：%v", lerr)
				}
			}
			broken := filepath.Join(dir, "broken")
			if _, serr := os.Lstat(broken); serr == nil {
				if _, derr := e.DownloadWithOptions("box", []string{broken}, t.TempDir(), remote.DownloadOptions{}); derr == nil {
					t.Fatal("OpenSSH 失效软链下载应失败")
				}
			}
			return
		}
		t.Fatal("未注册下载工具")
	})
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
	t.Run("网站排空", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				close(started)
				<-release
			}
			io.WriteString(w, "OK")
		}))
		defer web.Close()
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		info, err := e.OpenForward(ForwardSpec{Target: "box", Port: web.Listener.Addr().(*net.TCPAddr).Port, VHost: "example.test"})
		if err != nil {
			t.Fatal(err)
		}
		defer CloseForwardByID(info.ID)
		client := http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
		defer client.CloseIdleConnections()
		get := func(path string) error {
			res, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/%s", info.Local, path))
			if err != nil {
				return err
			}
			defer res.Body.Close()
			data, err := io.ReadAll(res.Body)
			if err != nil || string(data) != "OK" {
				return fmt.Errorf("%q %v", data, err)
			}
			return nil
		}
		finished := make(chan error, 1)
		go func() { finished <- get("slow") }()
		select {
		case <-started:
		case err := <-finished:
			t.Fatal(err)
		case <-time.After(5 * time.Second):
			t.Fatal("请求未到达")
		}
		if err := get("fast"); err != nil {
			t.Fatal(err)
		}
		if info.owner.info().Active != 2 {
			t.Fatal("缺少入站空闲连接")
		}
		if err := DrainForward(info.ID); err != nil {
			t.Fatal(err)
		}
		// 客户端读到响应末尾时，服务端可能还没从 active 切回 idle。
		deadline := time.Now().Add(2 * time.Second)
		for info.owner.info().Active > 1 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if active := info.owner.info().Active; active != 1 {
			t.Fatalf("空闲连接未清理 %d", active)
		}
		close(release)
		if err := <-finished; err != nil {
			t.Fatal("在途响应中断", err)
		}
		select {
		case <-info.owner.done:
		case <-time.After(3 * time.Second):
			t.Fatal("HTTP 排空后未释放")
		}
		echo(other)
	})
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
				address := fmt.Sprintf("127.0.0.1:%d", dst)
				if extra, err := net.DialTimeout("tcp", address, time.Second); err == nil {
					extra.Close()
					t.Fatalf("%s 排空期间仍接入新连接", kind)
				}
				conn.Close()
				select {
				case <-info.owner.done:
				case <-time.After(4 * time.Second):
					t.Fatalf("%s 最后一条连接退出后未关闭", kind)
				}
				if err := info.Wait(t.Context()); err != nil || CloseForwardByID(info.ID) != 0 {
					t.Fatalf("%s 排空异常 %v", kind, err)
				}
			} else {
				if CloseForwardByID(info.ID) != 1 {
					t.Fatal(kind, "关闭失败")
				}
				if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatal(kind, "存量流仍活跃", err)
				}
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
