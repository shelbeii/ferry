package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestServeQuitExitsWhileStdinOpen(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	var out bytes.Buffer

	done := make(chan int, 1)
	go func() {
		done <- serve(pr, &out)
	}()

	// 不关闭 stdin，仅发送 op=quit：serve 应立即回执并优雅退出（更新前释放 ferry.exe 文件锁）
	if _, err := io.WriteString(pw, `{"id":"stop-1","op":"quit"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve 退出码 = %d，应为 0", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("发送 op=quit 后 serve 未在 3 秒内退出")
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("输出行数不足：%q", out.String())
	}
	var ack struct {
		ID   string `json:"id"`
		Exit *int   `json:"exit"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &ack); err != nil {
		t.Fatalf("解析回执失败：%v（输出 %q）", err, out.String())
	}
	if ack.ID != "stop-1" || ack.Exit == nil || *ack.Exit != 0 {
		t.Fatalf("回执不对：%+v", ack)
	}
}

func TestFrameBoundaries(t *testing.T) {
	r := bufio.NewReaderSize(strings.NewReader("中文\r\n"+strings.Repeat("x", 100)+"\nok\nbad"), 16)
	for i, want := range []string{"中文", "", "ok", ""} {
		b, problem, err := readFrame(r, 6)
		if err != nil || (problem == "") != (want != "") || want != "" && string(b) != want {
			t.Fatalf("%d %q %s %v", i, b, problem, err)
		}
	}
	if _, _, err := readFrame(r, 6); err != io.EOF {
		t.Fatal(err)
	}
	if frameID([]byte(`{"x":{"id":"fake"}}`)) != "" {
		t.Fatal("nested id")
	}
}

func TestServeFrameIsolation(t *testing.T) {
	if os.Getenv("FERRY_FRAME_TEST") == "child" {
		os.Exit(serve(os.Stdin, os.Stdout))
	}
	t.Setenv("FERRY_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServeFrameIsolation$")
	cmd.Env = append(os.Environ(), "FERRY_FRAME_TEST=child")
	var input, stderr bytes.Buffer
	input.WriteString(`{"id":"a","op":"run","args":["version"]}` + "\n")
	input.WriteString(`{"id":"big","op":"run","args":["private`)
	input.WriteString(strings.Repeat("x", maxRequestBytes))
	input.WriteString("\"]}\n" + `{"id":"bad","op":private}` + "\n")
	input.WriteString(`{"id":"b","op":"run","args":["version"]}` + "\n")
	cmd.Stdin = &input
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || bytes.Contains(out, []byte("private")) || strings.Contains(stderr.String(), "private") {
		t.Fatalf("serve: %v", err)
	}
	exits := map[string]int{}
	for _, b := range bytes.Split(out, []byte("\n")) {
		var r struct {
			ID   string
			Exit *int
		}
		if json.Unmarshal(b, &r) == nil && r.Exit != nil {
			exits[r.ID] = *r.Exit
		}
	}
	if len(exits) != 4 || exits["big"] != 2 || exits["bad"] != 2 || exits["a"] != 0 || exits["b"] != 0 {
		t.Fatalf("unexpected exits %v", exits)
	}
}
