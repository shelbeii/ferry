package engine

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func TestServeReverseListenerRoundTrip(t *testing.T) {
	// Start a local echo backend simulating a dev server (e.g. 127.0.0.1:3000)
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backendLn.Close()
	go func() {
		for {
			c, err := backendLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()

	// Simulate the remote SSH listener accepting incoming connections
	remoteLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer remoteLn.Close()

	f := &forward{ln: remoteLn, spec: ForwardSpec{Kind: "reverse", LocalAddr: backendLn.Addr().String()}}
	defer f.close()
	go f.serveReverse()

	conn, err := net.DialTimeout("tcp", remoteLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	msg := "hello-reverse-tunnel"
	if _, err := conn.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != msg {
		t.Fatalf("got %q, want %q", string(buf), msg)
	}
	if f.info().Active != 1 {
		t.Fatal("转发连接计数错误")
	}
	f.close()
	if _, err := conn.Write([]byte(msg)); err == nil {
		if _, err = io.ReadFull(conn, buf); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("关闭后仍有连接: %v", err)
		}
	}
}

func TestServeSocks5ConnIPv4DomainAndReject(t *testing.T) {
	// Target echo server reachable via custom dialer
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
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	echoPort := echoLn.Addr().(*net.TCPAddr).Port

	// 1) IPv4 CONNECT
	t.Run("ipv4", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		var dialed string
		go serveSocks5Conn(server, func(ctx context.Context, addr string) (net.Conn, error) {
			dialed = addr
			return net.DialTimeout("tcp", addr, 2*time.Second)
		})
		_ = client.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = client.Write([]byte{0x05, 0x01, 0x00})
		var methodResp [2]byte
		if _, err := io.ReadFull(client, methodResp[:]); err != nil || methodResp != [2]byte{0x05, 0x00} {
			t.Fatalf("bad greeting response: %v %x", err, methodResp)
		}
		_, _ = client.Write([]byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, byte(echoPort >> 8), byte(echoPort & 0xff)})
		var connResp [10]byte
		if _, err := io.ReadFull(client, connResp[:]); err != nil || connResp[1] != 0x00 {
			t.Fatalf("bad connect response: %v %x", err, connResp)
		}
		_, _ = client.Write([]byte("ping-v4"))
		got := make([]byte, 7)
		if _, err := io.ReadFull(client, got); err != nil || string(got) != "ping-v4" {
			t.Fatalf("echo mismatch: %q err=%v", string(got), err)
		}
		if !strings.HasPrefix(dialed, "127.0.0.1:") {
			t.Fatalf("unexpected dialed addr: %q", dialed)
		}
	})

	// 2) Domain CONNECT
	t.Run("domain", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		var dialed string
		go serveSocks5Conn(server, func(ctx context.Context, addr string) (net.Conn, error) {
			dialed = addr
			return net.DialTimeout("tcp", echoLn.Addr().String(), 2*time.Second)
		})
		_ = client.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = client.Write([]byte{0x05, 0x01, 0x00})
		var methodResp [2]byte
		_, _ = io.ReadFull(client, methodResp[:])
		dom := "internal.svc.local"
		req := append([]byte{0x05, 0x01, 0x00, 0x03, byte(len(dom))}, []byte(dom)...)
		req = append(req, byte(8080>>8), byte(8080&0xff))
		_, _ = client.Write(req)
		var connResp [10]byte
		if _, err := io.ReadFull(client, connResp[:]); err != nil || connResp[1] != 0x00 {
			t.Fatalf("bad domain connect response: %v %x", err, connResp)
		}
		if dialed != "internal.svc.local:8080" {
			t.Fatalf("dialed = %q, want internal.svc.local:8080", dialed)
		}
	})

	// 3) Unsupported command (BIND 0x02) -> reply 0x07
	t.Run("reject_bind", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		go serveSocks5Conn(server, func(ctx context.Context, addr string) (net.Conn, error) {
			t.Fatal("should not dial for BIND")
			return nil, nil
		})
		_ = client.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := client.Write([]byte{0x05, 0x01, 0x00}); err != nil {
			t.Fatalf("write greeting failed: %v", err)
		}
		var methodResp [2]byte
		if _, err := io.ReadFull(client, methodResp[:]); err != nil || methodResp != [2]byte{0x05, 0x00} {
			t.Fatalf("bad greeting response: %v %x", err, methodResp)
		}
		if _, err := client.Write([]byte{0x05, 0x02, 0x00, 0x01, 127, 0, 0, 1, 0, 80}); err != nil {
			t.Fatalf("write BIND request failed: %v", err)
		}
		var connResp [10]byte
		if _, err := io.ReadFull(client, connResp[:]); err != nil || connResp[1] != 0x07 {
			t.Fatalf("expected 0x07 command not supported, got %v %x", err, connResp)
		}
	})
}

func TestBuildAndParseFileSearch(t *testing.T) {
	// Reject relative dir, empty query, newline injection, invalid mode
	if _, err := buildFileSearchScript("rel/path", "foo", "name", 4, 50); err == nil {
		t.Fatal("expected error for relative dir")
	}
	if _, err := buildFileSearchScript("/var/log", "  ", "name", 4, 50); err == nil {
		t.Fatal("expected error for blank query")
	}
	if _, err := buildFileSearchScript("/var/log", "foo\nrm -rf /", "content", 4, 50); err == nil {
		t.Fatal("expected error for newline in query")
	}
	if _, err := buildFileSearchScript("/var/log", "foo", "regex", 4, 50); err == nil {
		t.Fatal("expected error for invalid mode")
	}

	// Hyphen-leading query in content mode must be quoted after -e and --
	script, err := buildFileSearchScript("/etc/nginx", "-rf /; whoami", "content", 99, 500)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(script, "grep -rnIF") || !strings.Contains(script, "-e '-rf /; whoami' -- '/etc/nginx'") {
		t.Fatalf("unexpected content search script: %s", script)
	}
	if !strings.Contains(script, "head -n 201") {
		t.Fatalf("expected maxResults clamped to 200 (head -n 201), got: %s", script)
	}

	// Name mode wraps plain keyword with wildcards and clamps depth to 12
	nameScript, err := buildFileSearchScript("/opt/app", "config", "name", 25, 10)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(nameScript, "q='*config*'") || !strings.Contains(nameScript, "-maxdepth 12") || !strings.Contains(nameScript, "head -n 11") {
		t.Fatalf("unexpected name search script: %s", nameScript)
	}

	// Parse name output with truncation and root dir filtering
	matches, truncated := parseFileSearchOutput("/opt/app", "name", []string{
		"d\t/opt/app",
		"d\t/opt/app/conf",
		"f\t/opt/app/conf/app.yaml",
		"f\t/opt/app/extra.yaml",
	}, 3)
	if !truncated {
		t.Fatal("expected truncated=true when len(lines) > maxResults")
	}
	if len(matches) != 2 || !matches[0].Dir || matches[0].Path != "/opt/app/conf" || matches[1].Dir || matches[1].Path != "/opt/app/conf/app.yaml" {
		t.Fatalf("unexpected name matches: %+v", matches)
	}

	// Parse content grep output
	cMatches, cTrunc := parseFileSearchOutput("/opt/app", "content", []string{
		"/opt/app/main.go:42:   listenAddr := \":8080\"  ",
		"malformed-line",
	}, 10)
	if cTrunc || len(cMatches) != 1 || cMatches[0].Path != "/opt/app/main.go" || cMatches[0].Line != 42 || cMatches[0].Preview != `listenAddr := ":8080"` {
		t.Fatalf("unexpected content matches: trunc=%v %+v", cTrunc, cMatches)
	}
}

func TestForwardDrainAndListenerFailure(t *testing.T) {
	for _, drain := range []bool{true, false} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		f := &forward{key: t.Name(), id: t.Name(), ln: ln}
		forwards.Lock()
		forwards.m[f.key] = f
		forwards.Unlock()
		defer f.close()
		done := make(chan struct{})
		go func() { defer close(done); f.accept(func(_ context.Context, c net.Conn) { io.Copy(c, c) }) }()
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		echo := func() {
			if _, err := conn.Write([]byte("z")); err != nil {
				t.Fatal(err)
			}
			var b [1]byte
			if _, err := io.ReadFull(conn, b[:]); err != nil || b[0] != 'z' {
				t.Fatalf("echo: %v", err)
			}
		}
		echo()
		if drain {
			if err := DrainForward(f.id); err != nil {
				t.Fatal(err)
			}
			if !f.info().Draining || f.info().Active != 1 {
				t.Fatal("expected draining")
			}
			echo()
			conn.Close()
		} else {
			ln.Close()
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("listener stuck")
		}
		for deadline := time.Now().Add(time.Second); ; {
			forwards.Lock()
			stale := forwards.m[f.key] != nil
			forwards.Unlock()
			if !stale {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("stale entry")
			}
			time.Sleep(time.Millisecond)
		}
	}
}
