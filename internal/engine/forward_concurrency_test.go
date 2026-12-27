package engine

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"golang.org/x/crypto/ssh"
)

func TestConcurrentForwardOpenSSH(t *testing.T) {
	dir := os.Getenv("FERRY_TEST_FORWARD_SSH_DIR")
	if dir == "" {
		t.Skip()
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
	defer CloseForwards(0)
	for range 3 {
		for _, kind := range []string{"local", "socks", "reverse"} {
			spec := ForwardSpec{Target: "box", Kind: kind, Port: 22222, Persistent: true, PresetID: "st-1"}
			if kind == "reverse" {
				spec.Port = 0
				spec.LocalAddr = "127.0.0.1:22222"
			}
			port := func(info *ForwardInfo) int {
				if kind == "reverse" {
					return info.RemotePort
				}
				return info.Local
			}
			const n = 4
			var wg sync.WaitGroup
			routes := make([]*ForwardInfo, n)
			start := make(chan struct{})
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					info, err := e.OpenForwardSpec(spec)
					if err != nil {
						t.Error(err)
						return
					}
					routes[i] = info
				}()
			}
			close(start)
			wg.Wait()
			if routes[0] == nil {
				t.Fatal("缺少首个监听器")
			}
			for _, info := range routes {
				if info == nil {
					continue
				}
				c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port(info))), time.Second)
				if err != nil || info.ID != routes[0].ID || port(info) != port(routes[0]) {
					t.Errorf("%s: port=%d want=%d err=%v", kind, port(info), port(routes[0]), err)
				}
				if err == nil {
					c.Close()
				}
			}
			spec.PresetID = "st-reassigned"
			rebound, err := e.OpenForwardSpec(spec)
			if err != nil || rebound.ID != routes[0].ID || rebound.PresetID != spec.PresetID {
				t.Fatalf("重新关联失败：%+v %v", rebound, err)
			}
			CloseForwards(0)
		}
	}
}

type closingForwardListener struct {
	net.Listener
	pending []net.Conn
}

func (l *closingForwardListener) Accept() (net.Conn, error) {
	if len(l.pending) == 0 {
		return nil, net.ErrClosed
	}
	conn := l.pending[0]
	l.pending = l.pending[1:]
	return conn, nil
}

func TestForwardCloseDrainsQueuedConnections(t *testing.T) {
	ln := &closingForwardListener{}
	for range 3 {
		c, peer := net.Pipe()
		t.Cleanup(func() { c.Close(); peer.Close() })
		ln.pending = append(ln.pending, c)
	}
	f := &forward{ln: ln, closed: true}
	f.accept(func(context.Context, net.Conn) { t.Error("关闭期间不应转发新连接") })
	if len(ln.pending) != 0 {
		t.Fatalf("仍有 %d 个待接收的 SSH 连接", len(ln.pending))
	}
}

func TestForwardRouteWaitCancellation(t *testing.T) {
	release, err := lockForwardRoute(t.Context(), "held")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := lockForwardRoute(ctx, "held"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	releaseOther, err := lockForwardRoute(t.Context(), "other")
	if err != nil {
		t.Fatal(err)
	}
	releaseOther()
}
