package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestRunDBTransferConcurrentNDJSON(t *testing.T) {
	inR, inW := io.Pipe()
	defer inW.Close()

	req := proto.DBTransfer{
		Engine:  "mysql",
		Scope:   "database",
		Threads: 4,
		Source:  proto.DBEndpoint{Host: "10.0.0.1", Port: 3306, User: "root", Password: "secret", Database: "src"},
		Target:  proto.DBEndpoint{Host: "10.0.0.2", Port: 3306, User: "root", Password: "secret2", Database: "dst"},
	}
	go func() {
		_ = json.NewEncoder(inW).Encode(req)
	}()

	var out bytes.Buffer
	const workers = 16
	const perWorker = 40
	longPayload := strings.Repeat("x", 8192) // > 4KiB Linux PIPE_BUF

	code := runDBTransfer(context.Background(), inR, &out, func(ctx context.Context, spec proto.DBTransfer, emit func(proto.DBTransferEvent)) (proto.DBTransferResult, error) {
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func(id int) {
				defer wg.Done()
				for i := 0; i < perWorker; i++ {
					if i%2 == 0 {
						emit(proto.DBTransferEvent{Kind: "info", Text: longPayload})
					} else {
						emit(proto.DBTransferEvent{
							Kind:     "progress",
							Progress: &proto.DBTransferProgress{Label: "流式传输", Done: int64(id*perWorker + i), Total: 0},
						})
					}
				}
			}(w)
		}
		wg.Wait()
		return proto.DBTransferResult{Method: "mysqldump / mysql（流式）", Tables: 3}, nil
	})
	_ = inW.Close()

	if code != proto.CodeOK {
		t.Fatalf("code = %d, want %d", code, proto.CodeOK)
	}

	sc := bufio.NewScanner(&out)
	sc.Buffer(make([]byte, 32<<10), 1<<20)
	var count int
	var last proto.DBTransferEvent
	for sc.Scan() {
		var ev proto.DBTransferEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("NDJSON 第 %d 行解析失败：%v", count+1, err)
		}
		last = ev
		count++
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("扫描输出失败：%v", err)
	}
	wantCount := workers*perWorker + 1
	if count != wantCount {
		t.Fatalf("事件总数 = %d, want %d", count, wantCount)
	}
	if last.Kind != "result" || last.Result == nil || last.Result.Tables != 3 {
		t.Fatalf("最终事件不符合预期：%+v", last)
	}
}

func TestRunDBTransferErrorScrubAndStdinCancel(t *testing.T) {
	inR, inW := io.Pipe()
	req := proto.DBTransfer{
		Engine:  "mysql",
		Scope:   "database",
		Threads: 4,
		Source:  proto.DBEndpoint{Host: "10.0.0.1", Port: 3306, User: "root", Password: "abc", Database: "src"},
		Target:  proto.DBEndpoint{Host: "10.0.0.2", Port: 3306, User: "root", Password: "abcdef!@#", Database: "dst"},
	}

	started := make(chan struct{})
	go func() {
		_ = json.NewEncoder(inW).Encode(req)
		<-started
		_ = inW.Close()
	}()

	var out bytes.Buffer
	code := runDBTransfer(context.Background(), inR, &out, func(ctx context.Context, spec proto.DBTransfer, emit func(proto.DBTransferEvent)) (proto.DBTransferResult, error) {
		close(started)
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
			return proto.DBTransferResult{}, errors.New("stdin 关闭未触发取消")
		}
		return proto.DBTransferResult{}, &proto.DBTransferProblem{
			Code:    "target-unreachable",
			Message: "failed with abcdef!@# and abc",
		}
	})

	if code != proto.CodeFailed {
		t.Fatalf("code = %d, want %d", code, proto.CodeFailed)
	}
	var ev proto.DBTransferEvent
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &ev); err != nil {
		t.Fatalf("错误事件 JSON 解析失败：%v (%q)", err, out.String())
	}
	if ev.Kind != "error" || ev.Problem == nil {
		t.Fatalf("错误事件结构异常：%+v", ev)
	}
	if strings.Contains(ev.Text, "abc") || strings.Contains(ev.Problem.Message, "abc") {
		t.Fatalf("错误输出未脱敏密码：text=%q problem=%q", ev.Text, ev.Problem.Message)
	}
}
