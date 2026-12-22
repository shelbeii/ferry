package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// 常驻的 agent：几个请求同时做，输出按请求号分开，每个都有结果和结束标记；改动服务器的命令不接。
func TestServe(t *testing.T) {
	f := newFake(t)
	pr, pw := io.Pipe()
	out := &lockedBuf{}
	done := make(chan int, 1)
	go func() { done <- Serve(f, pr, out) }()

	req := func(id, cmd string, r *proto.Request) {
		b, _ := json.Marshal(proto.ServeRequest{ID: id, Cmd: cmd, Req: r})
		pw.Write(append(b, '\n'))
	}
	for i := 1; i <= 5; i++ {
		req(fmt.Sprint(i), "history", &proto.Request{Proto: proto.Version, Root: f.root})
	}
	req("old", "history", &proto.Request{Proto: proto.Version - 1, Root: f.root})
	req("dep", "deploy", &proto.Request{Proto: proto.Version, Root: f.root})
	// 混合命令：audit 查询放行、audit 写入拒绝
	req("aud-q", "audit", &proto.Request{Proto: proto.Version, Root: f.root, FerryDir: f.root, AuditQuery: &proto.AuditQuery{Limit: 10}})
	req("aud-w", "audit", &proto.Request{Proto: proto.Version, Root: f.root, FerryDir: f.root, Audit: &proto.AuditEntry{Kind: "file-save"}})
	pw.Write([]byte("不是 JSON\n"))
	req("last", "history", &proto.Request{Proto: proto.Version, Root: f.root})

	wantIDs := []string{"1", "2", "3", "4", "5", "old", "dep", "aud-q", "aud-w", "last"}
	deadline := time.Now().Add(5 * time.Second)
	for _, id := range wantIDs {
		for !out.ended(id) {
			if time.Now().After(deadline) {
				t.Fatalf("等待请求 %s 结束超时：\n%s", id, out.b.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	pw.Close()
	if code := <-done; code != 0 {
		t.Fatalf("退出码 %d", code)
	}
	results := map[string]proto.Result{}
	ends := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out.b.String()), "\n") {
		id, rest, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("没有请求号：%q", line)
		}
		if id == "0" {
			continue
		}
		if code, end := strings.CutPrefix(rest, proto.ServeEnd); end {
			ends[id] = code
			continue
		}
		var r proto.Result
		if json.Unmarshal([]byte(rest), &r) == nil && r.T == "result" {
			results[id] = r
		}
	}
	for _, id := range []string{"1", "2", "3", "4", "5", "aud-q", "last"} {
		if results[id].RC != proto.CodeOK || ends[id] != "0" {
			t.Errorf("请求 %s：%+v 结束 %q", id, results[id], ends[id])
		}
	}
	if results["old"].RC != proto.CodeBadInput || ends["old"] != fmt.Sprint(proto.CodeBadInput) {
		t.Errorf("协议版本不对：%+v %q", results["old"], ends["old"])
	}
	if r := results["dep"]; r.RC != proto.CodeBadInput || !strings.Contains(r.Msg, "不处理 deploy") {
		t.Errorf("改动服务器的命令不该交给常驻的 agent：%+v", r)
	}
	if r := results["aud-w"]; r.RC != proto.CodeBadInput || !strings.Contains(r.Msg, "不处理 audit") {
		t.Errorf("audit 写入不该交给常驻的 agent：%+v", r)
	}
	if len(ends) != len(wantIDs) {
		t.Errorf("结束标记：%v", ends)
	}
}

// 连接断开（输入 EOF）时：正在阻塞的重扫描必须立即收到取消信号并退出，不能残留孤儿命令。
func TestServeEOFCancelsInFlight(t *testing.T) {
	f := newFake(t)
	sys := blockSys{fakeSys: f, started: make(chan string, 16)}
	pr, pw := io.Pipe()
	out := &lockedBuf{}
	done := make(chan int, 1)
	go func() { done <- Serve(sys, pr, out) }()

	b, _ := json.Marshal(proto.ServeRequest{ID: "p1", Cmd: "ports", Req: &proto.Request{Proto: proto.Version, Root: f.root}})
	pw.Write(append(b, '\n'))
	<-sys.started // 已进入阻塞命令

	// 模拟 SSH 断连：关闭 stdin 而不发 cancel
	pw.Close()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("退出码 %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stdin EOF 后未取消在途阻塞请求，Serve 卡死")
	}
}

// blockSys 运行命令时一直等到取消（模拟很慢的扫描）。
type blockSys struct {
	*fakeSys
	started chan string
}

func (b blockSys) ShellContext(ctx context.Context, cmd string, _ time.Duration) (string, error) {
	select {
	case b.started <- cmd:
	case <-ctx.Done():
		return "", errCanceled
	}
	<-ctx.Done()
	return "", errCanceled
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) ended(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Contains(l.b.String(), "\n"+id+" "+proto.ServeEnd) || strings.HasPrefix(l.b.String(), id+" "+proto.ServeEnd)
}

// 慢的扫描占满了也不耽误很快的查看；取消时还在排队的不做了，正在做的停下正在运行的命令。
func TestServeCancelAndQueues(t *testing.T) {
	f := newFake(t)
	sys := blockSys{fakeSys: f, started: make(chan string, 16)}
	pr, pw := io.Pipe()
	out := &lockedBuf{}
	done := make(chan int, 1)
	go func() { done <- Serve(sys, pr, out) }()
	send := func(sr proto.ServeRequest) {
		b, _ := json.Marshal(sr)
		pw.Write(append(b, '\n'))
	}
	req := func(id, cmd string) {
		send(proto.ServeRequest{ID: id, Cmd: cmd, Req: &proto.Request{Proto: proto.Version, Root: f.root}})
	}
	waitEnd := func(id string) {
		t.Helper()
		for start := time.Now(); !out.ended(id); time.Sleep(5 * time.Millisecond) {
			if time.Since(start) > 3*time.Second {
				t.Fatalf("请求 %s 没有结束：\n%s", id, out.b.String())
			}
		}
	}
	for i := 1; i <= serveHeavy; i++ {
		req(fmt.Sprint("p", i), "ports")
		<-sys.started // 都在运行命令（卡着）
	}
	// ports 里读防火墙和 docker ps 同时跑：一个请求可能卡着两条命令，都收掉
	for drained := false; !drained; {
		select {
		case <-sys.started:
		case <-time.After(100 * time.Millisecond):
			drained = true
		}
	}
	req("queued", "ports") // 慢的满了：排队
	req("h", "history")    // 很快的照常做完
	waitEnd("h")
	if out.ended("queued") {
		t.Fatal("排队的不该已经做了")
	}
	send(proto.ServeRequest{ID: "queued", Cancel: true})
	waitEnd("queued")
	select {
	case cmd := <-sys.started:
		t.Fatalf("取消了的请求不该再运行命令：%s", cmd)
	default:
	}
	// 先取消等候者，再取消发起扫描的请求。两种情况都必须收到明确的取消结果。
	for i := serveHeavy; i >= 1; i-- {
		send(proto.ServeRequest{ID: fmt.Sprint("p", i), Cancel: true})
		waitEnd(fmt.Sprint("p", i))
	}
	pw.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("输入结束后应该退出")
	}
	cancelled := map[string]bool{}
	for _, line := range strings.Split(out.b.String(), "\n") {
		id, body, _ := strings.Cut(line, " ")
		if !strings.HasPrefix(id, "p") && id != "queued" {
			continue
		}
		var r proto.Result
		if json.Unmarshal([]byte(body), &r) == nil && r.T == "result" {
			if r.RC != proto.CodeFailed || r.Msg != "已取消" || cancelled[id] {
				t.Errorf("请求 %s 取消结果错误 rc=%d msg=%q", id, r.RC, r.Msg)
			}
			cancelled[id] = true
		}
	}
	if len(cancelled) != serveHeavy+1 {
		t.Fatalf("取消结果不完整 %v", cancelled)
	}
}
