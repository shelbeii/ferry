package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/ui"
)

func TestWaitForwardStandaloneJSONNoPanic(t *testing.T) {
	oldWait := waitForwardInfo
	t.Cleanup(func() { waitForwardInfo = oldWait })

	for _, tc := range []struct {
		name     string
		info     *engine.ForwardInfo
		readyMsg string
		waitErr  error
		wantCode int
	}{
		{
			name:     "local-clean-exit",
			info:     &engine.ForwardInfo{ID: "fwd-local", Kind: "local", Local: 18080, Target: "prod", To: "127.0.0.1:8080", Server: "prod"},
			readyMsg: "已转发：127.0.0.1:18080 → 127.0.0.1:8080（经 prod），按 Ctrl+C 停止",
			wantCode: 0,
		},
		{
			name:     "reverse-clean-exit",
			info:     &engine.ForwardInfo{ID: "fwd-rev", Kind: "reverse", RemotePort: 9000, Target: "prod", To: "远端 127.0.0.1:9000 → 本机 127.0.0.1:3000", Server: "prod"},
			readyMsg: "已开启反向转发：远端 127.0.0.1:9000 → 本机 127.0.0.1:3000（经 prod），按 Ctrl+C 停止",
			wantCode: 0,
		},
		{
			name:     "socks-wait-error",
			info:     &engine.ForwardInfo{ID: "fwd-socks", Kind: "socks", Local: 1080, Target: "prod", To: "SOCKS5 代理（经 prod）", Server: "prod"},
			readyMsg: "已开启 SOCKS5 代理：socks5://127.0.0.1:1080（经 prod），按 Ctrl+C 停止",
			waitErr:  errors.New("隧道监听异常结束"),
			wantCode: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waitForwardInfo = func(_ *engine.ForwardInfo, _ context.Context) error { return tc.waitErr }
			var buf bytes.Buffer
			js := ui.NewJSON(&buf)
			cio := &cliIO{ctx: context.Background(), served: false}
			fail := func(err error) int {
				js.Result(false, nil, err)
				return 1
			}
			ok := func(data any) int { return ok0(js, data) }

			// 模拟非 serve + --json 模式：con 显式为 nil，不得触发空指针崩溃。
			code := waitForward(cio, js, nil, fail, ok, tc.info, tc.readyMsg)
			if code != tc.wantCode {
				t.Fatalf("code=%d want=%d out=%s", code, tc.wantCode, buf.String())
			}
			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			if len(lines) < 2 {
				t.Fatalf("期望输出 info 与 result 两行 JSON，实际：%q", buf.String())
			}
			var infoEvt, resEvt map[string]any
			if err := json.Unmarshal([]byte(lines[0]), &infoEvt); err != nil || infoEvt["kind"] != "info" {
				t.Fatalf("首行应为 info 事件：%s (%v)", lines[0], err)
			}
			if err := json.Unmarshal([]byte(lines[len(lines)-1]), &resEvt); err != nil || resEvt["kind"] != "result" {
				t.Fatalf("末行应为 result 事件：%s (%v)", lines[len(lines)-1], err)
			}
			wantOK := tc.waitErr == nil
			if resEvt["ok"] != wantOK {
				t.Fatalf("result.ok=%v want=%v raw=%s", resEvt["ok"], wantOK, lines[len(lines)-1])
			}
			if wantOK {
				data, _ := resEvt["data"].(map[string]any)
				if data["id"] != tc.info.ID {
					t.Fatalf("result.data.id=%v want=%s", data["id"], tc.info.ID)
				}
			}
		})
	}
}
