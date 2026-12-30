package approve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type result struct {
	d   Decision
	o   *Outcome
	err error
	log []string
}

func ask(ctx context.Context, file string, req Request) chan result {
	ch := make(chan result, 1)
	go func() {
		var r result
		r.d, r.o, r.err = Ask(ctx, file, req, nil, func(s string) { r.log = append(r.log, s) })
		ch <- r
	}()
	return ch
}

func TestAskDecide(t *testing.T) {
	file := filepath.Join(t.TempDir(), "mcp", "approver.json")
	ctx := context.Background()
	if _, _, err := Ask(ctx, file, Request{Action: "deploy"}, nil, nil); !errors.Is(err, ErrNoDesktop) {
		t.Fatalf("桌面版没打开：%v", err)
	}

	h := NewHub(file)
	h.Prepare = func(r *Request) error {
		if r.Target == "prod" {
			return errors.New("生产服务器不行")
		}
		return nil
	}
	got := make(chan Request, 4)
	gone := make(chan string, 4)
	unsub, err := h.Subscribe(func(kind string, v any) {
		switch kind {
		case "request":
			got <- v.(Request)
		case "gone":
			gone <- v.(map[string]any)["id"].(string)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("没写端口文件")
	}

	// 桌面版这边再检查一遍：不交给用户
	if r := <-ask(ctx, file, Request{Action: "restart", Target: "prod"}); r.err != nil || r.d.Approve || r.d.Note != "生产服务器不行" {
		t.Fatalf("%+v", r)
	}

	// 同意 → 执行中的进展 → 结果
	res := ask(ctx, file, Request{ID: "r1", Action: "deploy", Target: "test", Apps: []string{"api"}})
	r := <-got
	if r.ID != "r1" || r.Action != "deploy" || r.Time.IsZero() {
		t.Fatalf("%+v", r)
	}
	if err := h.Decide(r.ID, Decision{Approve: true}); err != nil {
		t.Fatal(err)
	}
	if h.Decide(r.ID, Decision{Approve: true}) == nil {
		t.Fatal("已经决定过的不能再决定")
	}
	time.Sleep(50 * time.Millisecond)
	h.Progress(r.ID, "==> 构建")
	time.Sleep(50 * time.Millisecond)
	h.Done(r.ID, Outcome{OK: true, Data: json.RawMessage(`{"release":"x"}`), Log: []string{"完成"}})
	out := <-res
	if out.err != nil || !out.d.Approve || out.o == nil || !out.o.OK || string(out.o.Data) != `{"release":"x"}` || len(out.log) != 1 {
		t.Fatalf("%+v %+v", out, out.o)
	}
	h.Progress(r.ID, "结束以后的进展不出错")

	// 拒绝
	res = ask(ctx, file, Request{Action: "stop", Target: "test"})
	r = <-got
	h.Decide(r.ID, Decision{Note: "你在 Ferry 里拒绝了"})
	if out := <-res; out.err != nil || out.d.Approve || out.o != nil || out.d.Note == "" {
		t.Fatalf("%+v", out)
	}
	<-gone

	// 编程软件取消：桌面版收到 gone
	cctx, cancel := context.WithCancel(ctx)
	res = ask(cctx, file, Request{Action: "restart", Target: "test"})
	r = <-got
	cancel()
	if id := <-gone; id != r.ID {
		t.Fatalf("gone %s", id)
	}
	<-res

	// 令牌不对：不交给桌面版
	b, _ := os.ReadFile(file)
	os.WriteFile(file, []byte(`{"port":`+portOf(t, b)+`,"token":"x"}`), 0o600)
	if out := <-ask(ctx, file, Request{Action: "stop"}); out.err != nil || out.d.Approve || out.d.Note != "令牌不对" {
		t.Fatalf("%+v", out)
	}
	os.WriteFile(file, b, 0o600)

	// 桌面版关闭：还在等的算拒绝，端口文件删掉
	res = ask(ctx, file, Request{Action: "stop", Target: "test"})
	<-got
	unsub()
	select {
	case out := <-res:
		if out.d.Approve || out.d.Note == "" {
			t.Fatalf("%+v", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("桌面版关了还在等")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("端口文件应该删掉")
	}
}

func portOf(t *testing.T, b []byte) string {
	var s struct{ Port int }
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return strconv.Itoa(s.Port)
}

func TestTwoPhasePrepareCommitAndSecurity(t *testing.T) {
	file := filepath.Join(t.TempDir(), "mcp", "approver.json")
	ctx := context.Background()
	if _, err := Prepare(ctx, file, Request{Action: "deploy"}); !errors.Is(err, ErrNoDesktop) {
		t.Fatalf("桌面版没打开时 Prepare 应报 ErrNoDesktop：%v", err)
	}

	h := NewHub(file)
	h.Prepare = func(r *Request) error {
		if r.Target == "prod" {
			return errors.New("生产服务器不行")
		}
		r.Detail = []string{"权威预览：" + r.Target}
		return nil
	}
	h.PrepareClient = func(r *Request) (bool, string, error) {
		if r.Action == "secret" {
			return false, "密码只能在桌面端填", nil
		}
		return true, "", nil
	}
	h.VerifyCommit = func(r *Request, ev ConfirmEvidence) error {
		if ev.Channel == "bad" {
			return errors.New("渠道无效")
		}
		return nil
	}
	got := make(chan Request, 8)
	unsub, err := h.Subscribe(func(kind string, v any) {
		if kind == "request" {
			got <- v.(Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	// 1. 直接 Ask 绝不允许伪造 ClientConfirmed
	res := ask(ctx, file, Request{ID: "spoof", Session: "s1", Action: "restart", Target: "test", ClientConfirmed: true, ConfirmChannel: "elicitation"})
	r := <-got
	if r.ClientConfirmed || r.ConfirmChannel != "" {
		t.Fatalf("Ask 通道不能信任外部 ClientConfirmed：%+v", r)
	}
	h.Decide(r.ID, Decision{Note: "拒绝"})
	<-res

	// 2. Prepare → Commit（客户端已确认）：下发给桌面端时由 Hub 置位 ClientConfirmed，且一次性消费防重放
	prep, err := Prepare(ctx, file, Request{ID: "p1", Session: "s1", Action: "restart", Target: "test", Apps: []string{"api"}})
	if err != nil || !prep.Eligible || prep.Token == "" || len(prep.Request.Detail) != 1 {
		t.Fatalf("Prepare：%v %+v", err, prep)
	}
	// 跨会话 Commit 被拦住
	if d, _, err := Commit(ctx, file, prep.Token, "other-session", ConfirmEvidence{Channel: "elicitation"}, nil, nil); err != nil || d.Approve {
		t.Fatalf("跨会话应该被拒绝：%v %+v", err, d)
	}
	// 上面已经消费过一次令牌，重放应失效
	if d, _, err := Commit(ctx, file, prep.Token, "s1", ConfirmEvidence{Channel: "elicitation"}, nil, nil); err != nil || d.Approve {
		t.Fatalf("令牌不可重放：%v %+v", err, d)
	}

	// 正常 Prepare → Commit（验证渠道失败拦截 → 重新 Prepare → 成功）
	prep, err = Prepare(ctx, file, Request{ID: "p2", Session: "s1", Action: "restart", Target: "test", Apps: []string{"api"}})
	if err != nil {
		t.Fatal(err)
	}
	if d, _, err := Commit(ctx, file, prep.Token, "s1", ConfirmEvidence{Channel: "bad"}, nil, nil); err != nil || d.Approve || d.Note != "渠道无效" {
		t.Fatalf("VerifyCommit 应拒绝：%v %+v", err, d)
	}

	prep, err = Prepare(ctx, file, Request{ID: "p3", Session: "s1", Action: "restart", Target: "test", Apps: []string{"api"}})
	if err != nil {
		t.Fatal(err)
	}
	doneCh := make(chan result, 1)
	go func() {
		var out result
		out.d, out.o, out.err = Commit(ctx, file, prep.Token, "s1", ConfirmEvidence{Channel: "elicitation", Action: "accept", TookMs: 3000, Note: "已在 Cursor 确认"}, nil, nil)
		doneCh <- out
	}()
	r = <-got
	if !r.ClientConfirmed || r.ConfirmChannel != "elicitation" || r.ConfirmNote != "已在 Cursor 确认" {
		t.Fatalf("桌面端应收到 Hub 置位的 ClientConfirmed：%+v", r)
	}
	h.Decide(r.ID, Decision{Approve: true, Note: r.ConfirmNote})
	h.Done(r.ID, Outcome{OK: true, Data: json.RawMessage(`{"ok":true}`)})
	out := <-doneCh
	if out.err != nil || !out.d.Approve || out.o == nil || !out.o.OK {
		t.Fatalf("Commit 执行失败：%+v %+v", out, out.o)
	}

	// 3. Prepare → FallbackToDesktop：保留冻结 Request 但 ClientConfirmed=false，附加回退原因
	prep, err = Prepare(ctx, file, Request{ID: "p4", Session: "s1", Action: "secret", Target: "test"})
	if err != nil || prep.Eligible || prep.ForceDesktopReason == "" {
		t.Fatalf("secret 应标记不可在客户端确认：%v %+v", err, prep)
	}
	fallbackDone := make(chan result, 1)
	go func() {
		var out result
		out.d, out.o, out.err = Commit(ctx, file, prep.Token, "s1", ConfirmEvidence{FallbackToDesktop: true, FallbackReason: "强制回退桌面端"}, nil, nil)
		fallbackDone <- out
	}()
	r = <-got
	if r.ClientConfirmed || len(r.Detail) == 0 || r.Detail[0] != "强制回退桌面端" {
		t.Fatalf("回退桌面端应为非 ClientConfirmed 且带原因：%+v", r)
	}
	h.Decide(r.ID, Decision{Note: "拒绝"})
	if out := <-fallbackDone; out.err != nil || out.d.Approve {
		t.Fatalf("回退桌面端拒绝结果不对：%+v", out)
	}

	// 4. Prepare → Cancel 销毁令牌
	prep, err = Prepare(ctx, file, Request{ID: "p5", Session: "s1", Action: "restart", Target: "test"})
	if err != nil {
		t.Fatal(err)
	}
	Cancel(ctx, file, prep.Token, "s1")
	if d, _, err := Commit(ctx, file, prep.Token, "s1", ConfirmEvidence{Channel: "elicitation"}, nil, nil); err != nil || d.Approve {
		t.Fatalf("Cancel 后令牌应失效：%v %+v", err, d)
	}

	// 5. DecideWithBlock 拉黑会话后，后续 Prepare 与 Ask 直接拒绝
	res = ask(ctx, file, Request{ID: "b1", Session: "bad-sess", Action: "restart", Target: "test"})
	r = <-got
	if err := h.DecideWithBlock(r.ID, Decision{Note: "拉黑"}, true); err != nil {
		t.Fatal(err)
	}
	<-res
	if _, err := Prepare(ctx, file, Request{ID: "b2", Session: "bad-sess", Action: "restart", Target: "test"}); err == nil {
		t.Fatal("已拉黑的会话应被 Prepare 拒绝")
	}
	if out := <-ask(ctx, file, Request{ID: "b3", Session: "bad-sess", Action: "restart", Target: "test"}); out.d.Approve || out.d.Note == "" {
		t.Fatalf("已拉黑的会话应被 Ask 拒绝：%+v", out)
	}
}

func TestHubSessionsUnblockCancelAndBye(t *testing.T) {
	file := filepath.Join(t.TempDir(), "approver.json")
	h := NewHub(file)
	closed := make(chan string, 2)
	h.OnSessionClose = func(sess string) { closed <- sess }

	cancels := make(chan string, 2)
	unblocks := make(chan string, 2)
	reqs := make(chan Request, 4)
	unsub, err := h.Subscribe(func(kind string, v any) {
		switch kind {
		case "request":
			reqs <- v.(Request)
		case "cancel":
			cancels <- v.(map[string]any)["id"].(string)
		case "unblock":
			unblocks <- v.(map[string]any)["session"].(string)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	ctx := context.Background()
	Hello(ctx, file, "s-diag", os.Getpid(), "/work/shop", "Cursor 1.0", "2026-07-28", "mcp-app", []string{"mcp-app", "roots"})
	sessions := h.Sessions()
	if len(sessions) != 1 || sessions[0].Session != "s-diag" || sessions[0].Channel != "mcp-app" || sessions[0].ProtocolVersion != "2026-07-28" || sessions[0].PID != os.Getpid() || sessions[0].Dir != "/work/shop" {
		t.Fatalf("Hello 上报的会话诊断信息不对：%+v", sessions)
	}

	// 已退出/被强杀的进程（未发 Bye）在查询 Sessions 时自动剔除，并触发 OnSessionClose 清理内存密码
	oldAlive := processAlive
	processAlive = func(pid int) bool { return pid != 999999 }
	t.Cleanup(func() { processAlive = oldAlive })
	Hello(ctx, file, "s-dead", 999999, "/work/old", "Codex 1.0", "2026-07-28", "mcp-app", []string{"mcp-app"})
	sessions = h.Sessions()
	if len(sessions) != 1 || sessions[0].Session != "s-diag" {
		t.Fatalf("已退出的进程会话应被自动清理：%+v", sessions)
	}
	select {
	case s := <-closed:
		if s != "s-dead" {
			t.Fatalf("清理失效进程应触发 OnSessionClose(s-dead)，实际 %q", s)
		}
	case <-time.After(time.Second):
		t.Fatal("清理失效进程未触发 OnSessionClose")
	}

	// 拉黑 → UnblockSession 解除拉黑并通知订阅方
	h.BlockSession("s-diag")
	if !h.IsSessionBlocked("s-diag") {
		t.Fatal("应已拉黑")
	}
	if !h.UnblockSession("s-diag") || h.IsSessionBlocked("s-diag") {
		t.Fatal("UnblockSession 应解除拉黑")
	}
	select {
	case s := <-unblocks:
		if s != "s-diag" {
			t.Fatalf("unblock 事件会话不对：%q", s)
		}
	case <-time.After(time.Second):
		t.Fatal("未收到 unblock 事件")
	}

	// CancelRun 只允许所属会话取消正在执行的任务
	res := ask(ctx, file, Request{ID: "run-1", Session: "s-diag", Action: "deploy", Target: "test"})
	r := <-reqs
	if err := h.Decide(r.ID, Decision{Approve: true}); err != nil {
		t.Fatal(err)
	}
	if err := CancelRun(ctx, file, "run-1", "other-sess"); err == nil {
		t.Fatal("其他会话不能取消不属于它的任务")
	}
	if err := CancelRun(ctx, file, "run-1", "s-diag"); err != nil {
		t.Fatalf("所属会话 CancelRun 失败：%v", err)
	}
	select {
	case cid := <-cancels:
		if cid != "run-1" {
			t.Fatalf("cancel 事件 ID 不对：%q", cid)
		}
	case <-time.After(time.Second):
		t.Fatal("未收到 cancel 事件")
	}
	h.Done("run-1", Outcome{OK: false, Error: "已停止"})
	<-res

	// Bye 清理预检令牌并触发 OnSessionClose 清理内存密码
	prep, err := Prepare(ctx, file, Request{ID: "p-bye", Session: "s-diag", Action: "restart", Target: "test"})
	if err != nil {
		t.Fatal(err)
	}
	Bye(file, "s-diag")
	select {
	case s := <-closed:
		if s != "s-diag" {
			t.Fatalf("OnSessionClose 会话不对：%q", s)
		}
	case <-time.After(time.Second):
		t.Fatal("Bye 未触发 OnSessionClose")
	}
	if d, _, err := Commit(ctx, file, prep.Token, "s-diag", ConfirmEvidence{Channel: "mcp-app"}, nil, nil); err != nil || d.Approve {
		t.Fatalf("Bye 后该会话的预检令牌应已失效：%v %+v", err, d)
	}
}

func TestExtendPendingAndLegacyCompatibility(t *testing.T) {
	oldTimeout, oldMax := waitTimeoutNs.Swap(int64(220*time.Millisecond)), maxWaitTimeoutNs.Swap(int64(560*time.Millisecond))
	t.Cleanup(func() {
		waitTimeoutNs.Store(oldTimeout)
		maxWaitTimeoutNs.Store(oldMax)
	})

	file := filepath.Join(t.TempDir(), "mcp", "approver.json")
	h := NewHub(file)
	reqs := make(chan Request, 4)
	extended := make(chan map[string]any, 4)
	gone := make(chan map[string]any, 4)
	unsub, err := h.Subscribe(func(kind string, v any) {
		switch kind {
		case "request":
			reqs <- v.(Request)
		case "extended":
			extended <- v.(map[string]any)
		case "gone":
			gone <- v.(map[string]any)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	// 1. 新客户端支持续期：延长后越过原始超时仍可正常同意，并且客户端收到核查进展通知
	ctx := context.Background()
	res := ask(ctx, file, Request{ID: "ext-1", Session: "s1", Action: "db-exec", Target: "test"})
	r := <-reqs
	if !r.CanExtend || r.ExpiresAt.IsZero() {
		t.Fatalf("新客户端应标记 CanExtend 且返回 ExpiresAt：%+v", r)
	}
	time.Sleep(110 * time.Millisecond)
	next1, canMore1, err := h.Extend("ext-1", 200*time.Millisecond)
	if err != nil || !canMore1 || !next1.After(r.ExpiresAt) {
		t.Fatalf("第一次续期失败：next=%v canMore=%v err=%v", next1, canMore1, err)
	}
	select {
	case ev := <-extended:
		if ev["id"] != "ext-1" || ev["canExtend"] != true {
			t.Fatalf("extended 事件不对：%+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("未收到 extended 事件")
	}

	// 超过原始 220ms 后依然未被超时拒绝
	time.Sleep(160 * time.Millisecond)

	// 第二次续期会被 maxWaitTimeout 夹紧，canMore 变为 false
	next2, canMore2, err := h.Extend("ext-1", 500*time.Millisecond)
	if err != nil || canMore2 || next2.Before(next1) {
		t.Fatalf("第二次续期应触顶：next=%v canMore=%v err=%v", next2, canMore2, err)
	}
	// 触顶后再续期应返回明确错误
	if _, _, err := h.Extend("ext-1", 100*time.Millisecond); err == nil {
		t.Fatal("触顶后再次续期应报错")
	}

	if err := h.Decide("ext-1", Decision{Approve: true}); err != nil {
		t.Fatalf("续期后同意失败：%v", err)
	}
	h.Done("ext-1", Outcome{OK: true, Data: json.RawMessage(`{"ok":true}`)})
	out := <-res
	if out.err != nil || !out.d.Approve || out.o == nil || !out.o.OK {
		t.Fatalf("续期后执行结果不对：%+v %+v", out, out.o)
	}
	if len(out.log) == 0 {
		t.Fatalf("续期应向编程软件上报核查进展，实际 log 为空")
	}

	// 2. 兼容旧客户端（未声明 SupportsExtend）：CanExtend=false，调用 Extend 拒绝且绝不向旧连接写入 ExtendedUntil 帧
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var meta info
	if err := json.Unmarshal(b, &meta); err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", meta.Port), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(wireRequest{
		Token:   meta.Token,
		Request: Request{ID: "legacy-1", Session: "s-old", Action: "restart", Target: "test"},
	}); err != nil {
		t.Fatal(err)
	}
	lr := <-reqs
	if lr.CanExtend {
		t.Fatalf("旧客户端不应标记 CanExtend=true：%+v", lr)
	}
	if _, _, err := h.Extend("legacy-1", 100*time.Millisecond); err == nil {
		t.Fatal("旧客户端不应允许 Extend")
	}
	if err := h.Decide("legacy-1", Decision{Approve: false, Note: "拒绝"}); err != nil {
		t.Fatal(err)
	}
	var lm message
	if err := json.NewDecoder(conn).Decode(&lm); err != nil || lm.Decision == nil || lm.ExtendedUntil != nil {
		t.Fatalf("旧客户端应直接收到 Decision 而不应收到 ExtendedUntil：err=%v msg=%+v", err, lm)
	}
	<-gone
}

func TestRunPendingRaceTimeoutVsDecide(t *testing.T) {
	t.Run("DecideApproveWinsAtTimeoutBoundary", func(t *testing.T) {
		oldTimeout, oldMax := waitTimeoutNs.Swap(int64(40*time.Millisecond)), maxWaitTimeoutNs.Swap(int64(400*time.Millisecond))
		t.Cleanup(func() {
			waitTimeoutNs.Store(oldTimeout)
			maxWaitTimeoutNs.Store(oldMax)
		})

		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		timeoutHit := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		h.testBeforeWaitCommit = func(event, id string) {
			if event == "timeout" && id == "race-approve" {
				once.Do(func() {
					close(timeoutHit)
					<-release
				})
			}
		}

		reqs := make(chan Request, 4)
		gone := make(chan map[string]any, 4)
		cancels := make(chan string, 4)
		unsub, err := h.Subscribe(func(kind string, v any) {
			switch kind {
			case "request":
				reqs <- v.(Request)
			case "gone":
				gone <- v.(map[string]any)
			case "cancel":
				cancels <- v.(map[string]any)["id"].(string)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		res := ask(context.Background(), file, Request{ID: "race-approve", Session: "s-race", Action: "deploy", Target: "test"})
		<-reqs
		select {
		case <-timeoutHit:
		case <-time.After(2 * time.Second):
			t.Fatal("未进入 timeout 竞态窗口")
		}

		// 在 timer.C 已触发但 runPending 尚未加锁的窗口内，DecideWithBlock 抢先批准
		if err := h.DecideWithBlock("race-approve", Decision{Approve: true, Note: "桌面同意"}, false); err != nil {
			t.Fatalf("DecideWithBlock 应胜出返回 nil：%v", err)
		}
		close(release)

		// 释放 runPending 后，Progress / CancelRunning / Done 必须继续完整生效，不能被超时分支误删 h.running
		h.Progress("race-approve", "step-1")
		if !h.CancelRunning("race-approve", "s-race") {
			t.Fatal("h.running 不应被超时分支误删，CancelRunning 应返回 true")
		}
		select {
		case cid := <-cancels:
			if cid != "race-approve" {
				t.Fatalf("cancel 事件 ID 不对：%q", cid)
			}
		case <-time.After(time.Second):
			t.Fatal("未收到 cancel 事件")
		}
		h.Done("race-approve", Outcome{OK: true, Data: json.RawMessage(`{"ok":true}`)})

		select {
		case out := <-res:
			if out.err != nil || !out.d.Approve || out.d.Note != "桌面同意" || out.o == nil || !out.o.OK {
				t.Fatalf("客户端应收到胜出的同意决策与执行结果：%+v %+v", out, out.o)
			}
			if len(out.log) != 1 || out.log[0] != "step-1" {
				t.Fatalf("Progress 进展丢失：%v", out.log)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("等待 Ask 返回超时")
		}

		select {
		case ev := <-gone:
			t.Fatalf("已批准的请求不应收到 gone 事件：%+v", ev)
		default:
		}
	})

	t.Run("DecideRejectWinsAtTimeoutBoundary", func(t *testing.T) {
		oldTimeout, oldMax := waitTimeoutNs.Swap(int64(40*time.Millisecond)), maxWaitTimeoutNs.Swap(int64(400*time.Millisecond))
		t.Cleanup(func() {
			waitTimeoutNs.Store(oldTimeout)
			maxWaitTimeoutNs.Store(oldMax)
		})

		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		timeoutHit := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		h.testBeforeWaitCommit = func(event, id string) {
			if event == "timeout" && id == "race-reject" {
				once.Do(func() {
					close(timeoutHit)
					<-release
				})
			}
		}

		reqs := make(chan Request, 4)
		gone := make(chan map[string]any, 4)
		unsub, err := h.Subscribe(func(kind string, v any) {
			switch kind {
			case "request":
				reqs <- v.(Request)
			case "gone":
				gone <- v.(map[string]any)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		res := ask(context.Background(), file, Request{ID: "race-reject", Session: "s-race", Action: "stop", Target: "test"})
		<-reqs
		select {
		case <-timeoutHit:
		case <-time.After(2 * time.Second):
			t.Fatal("未进入 timeout 竞态窗口")
		}

		if err := h.DecideWithBlock("race-reject", Decision{Approve: false, Note: "用户手动拒绝"}, false); err != nil {
			t.Fatalf("DecideWithBlock 拒绝应成功：%v", err)
		}
		close(release)

		out := <-res
		if out.err != nil || out.d.Approve || out.d.Note != "用户手动拒绝" {
			t.Fatalf("客户端应收到用户权威拒绝理由而非超时理由：%+v", out)
		}
		select {
		case ev := <-gone:
			if ev["id"] != "race-reject" || ev["note"] != "用户手动拒绝" {
				t.Fatalf("gone 事件应携带用户拒绝理由：%+v", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("未收到 gone 事件")
		}
	})

	t.Run("TimeoutWinsBlocksLateDecide", func(t *testing.T) {
		oldTimeout, oldMax := waitTimeoutNs.Swap(int64(30*time.Millisecond)), maxWaitTimeoutNs.Swap(int64(200*time.Millisecond))
		t.Cleanup(func() {
			waitTimeoutNs.Store(oldTimeout)
			maxWaitTimeoutNs.Store(oldMax)
		})

		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		reqs := make(chan Request, 4)
		gone := make(chan map[string]any, 4)
		unsub, err := h.Subscribe(func(kind string, v any) {
			switch kind {
			case "request":
				reqs <- v.(Request)
			case "gone":
				gone <- v.(map[string]any)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		res := ask(context.Background(), file, Request{ID: "race-timeout", Session: "s-race", Action: "deploy", Target: "test"})
		<-reqs
		select {
		case ev := <-gone:
			if ev["id"] != "race-timeout" {
				t.Fatalf("gone ID 不对：%+v", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("请求未按预期超时")
		}

		if err := h.DecideWithBlock("race-timeout", Decision{Approve: true}, false); err == nil {
			t.Fatal("已超时的请求不能再被 DecideWithBlock 同意")
		}
		out := <-res
		if out.err != nil || out.d.Approve {
			t.Fatalf("超时后客户端应收到拒绝：%+v", out)
		}
	})
}

func TestRunPendingRaceGoneVsDecide(t *testing.T) {
	t.Run("DecideApproveWinsAtGoneBoundary", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		goneHit := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		h.testBeforeWaitCommit = func(event, id string) {
			if event == "gone" && id == "race-gone" {
				once.Do(func() {
					close(goneHit)
					<-release
				})
			}
		}

		reqs := make(chan Request, 4)
		gone := make(chan map[string]any, 4)
		unsub, err := h.Subscribe(func(kind string, v any) {
			switch kind {
			case "request":
				reqs <- v.(Request)
			case "gone":
				gone <- v.(map[string]any)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		cctx, cancel := context.WithCancel(context.Background())
		res := ask(cctx, file, Request{ID: "race-gone", Session: "s-gone", Action: "restart", Target: "test"})
		<-reqs
		cancel()
		select {
		case <-goneHit:
		case <-time.After(2 * time.Second):
			t.Fatal("未进入 gone 竞态窗口")
		}

		if err := h.DecideWithBlock("race-gone", Decision{Approve: true}, false); err != nil {
			t.Fatalf("DecideWithBlock 应胜出返回 nil：%v", err)
		}
		close(release)
		<-res

		// 即使客户端随后断开，桌面端已获准执行，不能收到伪造的 gone 事件
		select {
		case ev := <-gone:
			t.Fatalf("已胜出批准的请求不应广播 gone：%+v", ev)
		default:
		}
		h.Done("race-gone", Outcome{OK: true})
	})

	t.Run("GoneWinsBlocksLateDecide", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		reqs := make(chan Request, 4)
		gone := make(chan map[string]any, 4)
		unsub, err := h.Subscribe(func(kind string, v any) {
			switch kind {
			case "request":
				reqs <- v.(Request)
			case "gone":
				gone <- v.(map[string]any)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		cctx, cancel := context.WithCancel(context.Background())
		res := ask(cctx, file, Request{ID: "gone-first", Session: "s-gone", Action: "restart", Target: "test"})
		<-reqs
		cancel()
		select {
		case ev := <-gone:
			if ev["id"] != "gone-first" {
				t.Fatalf("gone ID 不对：%+v", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("客户端取消后未收到 gone")
		}
		if err := h.DecideWithBlock("gone-first", Decision{Approve: true}, false); err == nil {
			t.Fatal("已取消的请求不能再被同意")
		}
		<-res
	})
}

func TestRunPendingRaceTimeoutVsExtend(t *testing.T) {
	t.Run("ExtendWinsAtTimeoutBoundary", func(t *testing.T) {
		oldTimeout, oldMax := waitTimeoutNs.Swap(int64(40*time.Millisecond)), maxWaitTimeoutNs.Swap(int64(800*time.Millisecond))
		t.Cleanup(func() {
			waitTimeoutNs.Store(oldTimeout)
			maxWaitTimeoutNs.Store(oldMax)
		})

		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		timeoutHit := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		h.testBeforeWaitCommit = func(event, id string) {
			if event == "timeout" && id == "race-ext" {
				once.Do(func() {
					close(timeoutHit)
					<-release
				})
			}
		}

		reqs := make(chan Request, 4)
		extended := make(chan map[string]any, 4)
		gone := make(chan map[string]any, 4)
		unsub, err := h.Subscribe(func(kind string, v any) {
			switch kind {
			case "request":
				reqs <- v.(Request)
			case "extended":
				extended <- v.(map[string]any)
			case "gone":
				gone <- v.(map[string]any)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		extNotified := make(chan struct{}, 2)
		res := make(chan result, 1)
		go func() {
			var out result
			out.d, out.o, out.err = Ask(context.Background(), file, Request{ID: "race-ext", Session: "s-ext", Action: "db-exec", Target: "test"}, nil, func(s string) {
				out.log = append(out.log, s)
				select {
				case extNotified <- struct{}{}:
				default:
				}
			})
			res <- out
		}()

		<-reqs
		select {
		case <-timeoutHit:
		case <-time.After(2 * time.Second):
			t.Fatal("未进入 timeout 竞态窗口")
		}

		// 在 timer.C 已触发但 runPending 尚未加锁的窗口内，用户点击续期并成功返回
		next, canMore, err := h.Extend("race-ext", 350*time.Millisecond)
		if err != nil || !canMore || next.IsZero() {
			t.Fatalf("Extend 应成功：next=%v canMore=%v err=%v", next, canMore, err)
		}
		select {
		case ev := <-extended:
			if ev["id"] != "race-ext" {
				t.Fatalf("extended 事件不对：%+v", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("未收到 extended 事件")
		}

		// 释放 runPending：必须采纳新截止时间并通知客户端，不得按超时销毁
		close(release)
		select {
		case <-extNotified:
		case ev := <-gone:
			t.Fatalf("续期成功后不应按超时广播 gone：%+v", ev)
		case <-time.After(2 * time.Second):
			t.Fatal("客户端未收到 ExtendedUntil 续期通知")
		}
		select {
		case ev := <-gone:
			t.Fatalf("续期生效期内不应收到 gone：%+v", ev)
		default:
		}

		if err := h.Decide("race-ext", Decision{Approve: true}); err != nil {
			t.Fatalf("续期后同意失败：%v", err)
		}
		h.Done("race-ext", Outcome{OK: true, Data: json.RawMessage(`{"extended":true}`)})
		out := <-res
		if out.err != nil || !out.d.Approve || out.o == nil || !out.o.OK {
			t.Fatalf("续期后执行结果不对：%+v %+v", out, out.o)
		}
	})

	t.Run("TimeoutWinsBlocksLateExtend", func(t *testing.T) {
		oldTimeout, oldMax := waitTimeoutNs.Swap(int64(30*time.Millisecond)), maxWaitTimeoutNs.Swap(int64(300*time.Millisecond))
		t.Cleanup(func() {
			waitTimeoutNs.Store(oldTimeout)
			maxWaitTimeoutNs.Store(oldMax)
		})

		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		reqs := make(chan Request, 4)
		extended := make(chan map[string]any, 4)
		gone := make(chan map[string]any, 4)
		unsub, err := h.Subscribe(func(kind string, v any) {
			switch kind {
			case "request":
				reqs <- v.(Request)
			case "extended":
				extended <- v.(map[string]any)
			case "gone":
				gone <- v.(map[string]any)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		res := ask(context.Background(), file, Request{ID: "ext-late", Session: "s-ext", Action: "deploy", Target: "test"})
		<-reqs
		select {
		case <-gone:
		case <-time.After(2 * time.Second):
			t.Fatal("未超时")
		}
		if _, _, err := h.Extend("ext-late", 200*time.Millisecond); err == nil {
			t.Fatal("超时后 Extend 必须失败")
		}
		select {
		case ev := <-extended:
			t.Fatalf("超时后不应广播 extended：%+v", ev)
		default:
		}
		out := <-res
		if out.err != nil || out.d.Approve {
			t.Fatalf("超时后客户端应收到拒绝：%+v", out)
		}
	})

	t.Run("ExtendRejectedAfterMaxDeadlinePassed", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		past := time.Now().Add(-time.Second)
		h.pending["past-max"] = &pendingEntry{
			ch:             make(chan Decision, 1),
			extendCh:       make(chan time.Time, 1),
			deadline:       past.Add(-time.Second),
			maxDeadline:    past,
			supportsExtend: true,
		}
		if _, _, err := h.Extend("past-max", time.Minute); err == nil {
			t.Fatal("当前时间已超过 maxDeadline 时 Extend 不应返回成功")
		}
	})
}

func TestRunPendingConcurrentStressNoSplitBrain(t *testing.T) {
	oldTimeout, oldMax := waitTimeoutNs.Swap(int64(25*time.Millisecond)), maxWaitTimeoutNs.Swap(int64(250*time.Millisecond))
	t.Cleanup(func() {
		waitTimeoutNs.Store(oldTimeout)
		maxWaitTimeoutNs.Store(oldMax)
	})

	file := filepath.Join(t.TempDir(), "mcp", "approver.json")
	h := NewHub(file)
	reqs := make(chan Request, 64)
	unsub, err := h.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	const total = 24
	var wg sync.WaitGroup
	var splitBrain atomic.Int32
	for i := range total {
		id := fmt.Sprintf("stress-%d", i)
		res := ask(context.Background(), file, Request{ID: id, Session: "s-stress", Action: "restart", Target: "test"})
		wg.Add(1)
		go func(id string, i int, res chan result) {
			defer wg.Done()
			// 在超时边界附近并发触发 Extend 与 Decide(Approve: true)
			delay := time.Duration(18+(i%14)) * time.Millisecond
			time.Sleep(delay)
			if i%2 == 0 {
				go func() { _, _, _ = h.Extend(id, 60*time.Millisecond) }()
			}
			err := h.DecideWithBlock(id, Decision{Approve: true}, false)
			if err == nil {
				h.Progress(id, "running")
				h.Done(id, Outcome{OK: true})
			}
			out := <-res
			if err == nil {
				if out.err != nil || !out.d.Approve || out.o == nil || !out.o.OK {
					splitBrain.Add(1)
					t.Errorf("脑裂[%s]：Decide 返回成功，但客户端收到 err=%v d=%+v o=%+v", id, out.err, out.d, out.o)
				}
			} else {
				if out.d.Approve {
					splitBrain.Add(1)
					t.Errorf("脑裂[%s]：Decide 返回失败(%v)，但客户端收到同意 %+v", id, err, out.d)
				}
			}
		}(id, i, res)
	}
	for range total {
		select {
		case <-reqs:
		case <-time.After(3 * time.Second):
			t.Fatal("并发压力测试未收齐全部请求")
		}
	}
	wg.Wait()
	if splitBrain.Load() != 0 {
		t.Fatalf("检测到 %d 次审批脑裂", splitBrain.Load())
	}
}

func TestBlockSessionRejectsQueuedAndBlocksApproval(t *testing.T) {
	t.Run("DecideWithBlockRejectsQueuedSiblingsAndIsolatesOtherSession", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		h.PrepareClient = func(*Request) (bool, string, error) { return true, "", nil }

		reqs := make(chan Request, 8)
		gone := make(chan map[string]any, 8)
		unsub, err := h.Subscribe(func(kind string, v any) {
			switch kind {
			case "request":
				reqs <- v.(Request)
			case "gone":
				gone <- v.(map[string]any)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		ctx := context.Background()
		badPrep, err := Prepare(ctx, file, Request{ID: "p-bad", Session: "s-bad", Action: "restart", Target: "test"})
		if err != nil {
			t.Fatal(err)
		}
		goodPrep, err := Prepare(ctx, file, Request{ID: "p-good", Session: "s-good", Action: "restart", Target: "test"})
		if err != nil {
			t.Fatal(err)
		}

		// 同一会话并发排队 3 个待审请求（含 secret 填密）+ 另一会话 1 个待审请求
		res1 := ask(ctx, file, Request{ID: "q1", Session: "s-bad", Action: "deploy", Target: "test"})
		res2 := ask(ctx, file, Request{ID: "q2", Session: "s-bad", Action: "restart", Target: "test"})
		res3 := ask(ctx, file, Request{ID: "q3", Session: "s-bad", Action: "secret", Target: "test"})
		resGood := ask(ctx, file, Request{ID: "q-good", Session: "s-good", Action: "deploy", Target: "test"})

		seen := map[string]bool{}
		for len(seen) < 4 {
			select {
			case r := <-reqs:
				seen[r.ID] = true
			case <-time.After(2 * time.Second):
				t.Fatalf("未收齐 4 个排队请求，当前仅收到：%v", seen)
			}
		}

		// 拉黑 s-bad：q1 拒绝并拉黑，同会话排队的 q2、q3 必须立即被移除并拒绝
		if err := h.DecideWithBlock("q1", Decision{Approve: false, Note: "拒绝并拉黑"}, true); err != nil {
			t.Fatalf("DecideWithBlock 失败：%v", err)
		}

		// 同会话的其余排队请求（含 secret 填密）不能再被同意或续期
		if err := h.Decide("q2", Decision{Approve: true}); err == nil {
			t.Fatal("已拉黑会话的排队改动 q2 不能再被同意")
		}
		if err := h.Decide("q3", Decision{Approve: true}); err == nil {
			t.Fatal("已拉黑会话的排队填密 q3 不能再被同意")
		}
		if _, _, err := h.Extend("q2", time.Minute); err == nil {
			t.Fatal("已拉黑会话的排队请求不能再续期")
		}

		// 三个同会话请求全部收到拒绝决策
		o1, o2, o3 := <-res1, <-res2, <-res3
		if o1.err != nil || o1.d.Approve || o1.d.Note != "拒绝并拉黑" {
			t.Fatalf("q1 应收到原拒绝原因：%+v", o1)
		}
		if o2.err != nil || o2.d.Approve || o2.d.Note != blockedSessionNote {
			t.Fatalf("q2 应因会话拉黑被自动拒绝：%+v", o2)
		}
		if o3.err != nil || o3.d.Approve || o3.d.Note != blockedSessionNote {
			t.Fatalf("q3 (secret) 应因会话拉黑被自动拒绝：%+v", o3)
		}

		// 桌面端应收到 q1、q2、q3 全部 3 条 gone 事件
		goneIDs := map[string]string{}
		for len(goneIDs) < 3 {
			select {
			case ev := <-gone:
				goneIDs[ev["id"].(string)] = ev["note"].(string)
			case <-time.After(2 * time.Second):
				t.Fatalf("未收齐 3 条 gone 事件，当前：%v", goneIDs)
			}
		}
		if goneIDs["q2"] != blockedSessionNote || goneIDs["q3"] != blockedSessionNote {
			t.Fatalf("同会话排队请求的 gone 原因不对：%v", goneIDs)
		}

		// s-bad 的预检令牌已失效，s-good 的排队请求和预检令牌均不受影响
		if d, _, err := Commit(ctx, file, badPrep.Token, "s-bad", ConfirmEvidence{Channel: "mcp-app"}, nil, nil); err != nil || d.Approve {
			t.Fatalf("已拉黑会话的预检令牌应已清理：err=%v d=%+v", err, d)
		}
		if err := h.Decide("q-good", Decision{Approve: true}); err != nil {
			t.Fatalf("其他会话的排队请求不应受影响：%v", err)
		}
		h.Done("q-good", Outcome{OK: true})
		og := <-resGood
		if og.err != nil || !og.d.Approve || og.o == nil || !og.o.OK {
			t.Fatalf("其他会话执行失败：%+v %+v", og, og.o)
		}

		commitRes := make(chan result, 1)
		go func() {
			var out result
			out.d, out.o, out.err = Commit(ctx, file, goodPrep.Token, "s-good", ConfirmEvidence{Channel: "mcp-app"}, nil, nil)
			commitRes <- out
		}()
		gr := <-reqs
		if err := h.Decide(gr.ID, Decision{Approve: true}); err != nil {
			t.Fatalf("其他会话的预检提交应仍有效：%v", err)
		}
		h.Done(gr.ID, Outcome{OK: true})
		if out := <-commitRes; out.err != nil || !out.d.Approve || out.o == nil || !out.o.OK {
			t.Fatalf("其他会话 Commit 执行失败：%+v %+v", out, out.o)
		}
	})

	t.Run("BlockSessionDirectlyRejectsQueuedPending", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		reqs := make(chan Request, 4)
		gone := make(chan string, 4)
		unsub, err := h.Subscribe(func(kind string, v any) {
			switch kind {
			case "request":
				reqs <- v.(Request)
			case "gone":
				gone <- v.(map[string]any)["id"].(string)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		ctx := context.Background()
		r1 := ask(ctx, file, Request{ID: "bs-1", Session: "s-dir", Action: "deploy", Target: "test"})
		r2 := ask(ctx, file, Request{ID: "bs-2", Session: "s-dir", Action: "secret", Target: "test"})
		<-reqs
		<-reqs

		h.BlockSession("s-dir")
		if o1 := <-r1; o1.err != nil || o1.d.Approve || o1.d.Note != blockedSessionNote {
			t.Fatalf("bs-1 应被 BlockSession 拒绝：%+v", o1)
		}
		if o2 := <-r2; o2.err != nil || o2.d.Approve || o2.d.Note != blockedSessionNote {
			t.Fatalf("bs-2 应被 BlockSession 拒绝：%+v", o2)
		}
		gotGone := map[string]bool{}
		for len(gotGone) < 2 {
			select {
			case id := <-gone:
				gotGone[id] = true
			case <-time.After(2 * time.Second):
				t.Fatalf("未收齐 BlockSession 触发的 gone：%v", gotGone)
			}
		}
	})

	t.Run("InFlightPrepareBlockedBeforePendingAndPrepared", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		inPrep := make(chan struct{})
		releasePrep := make(chan struct{})
		inTwoPhase := make(chan struct{})
		releaseTwoPhase := make(chan struct{})
		h.Prepare = func(r *Request) error {
			switch r.ID {
			case "inflight-ask":
				close(inPrep)
				<-releasePrep
			case "inflight-prep":
				close(inTwoPhase)
				<-releaseTwoPhase
			}
			return nil
		}

		reqs := make(chan Request, 4)
		unsub, err := h.Subscribe(func(kind string, v any) {
			if kind == "request" {
				reqs <- v.(Request)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		ctx := context.Background()
		askRes := ask(ctx, file, Request{ID: "inflight-ask", Session: "s-toctou", Action: "deploy", Target: "test"})
		prepErrCh := make(chan error, 1)
		go func() {
			_, err := Prepare(ctx, file, Request{ID: "inflight-prep", Session: "s-toctou", Action: "deploy", Target: "test"})
			prepErrCh <- err
		}()
		<-inPrep
		<-inTwoPhase

		// 在两个请求仍在执行 Prepare 期间拉黑会话
		h.BlockSession("s-toctou")
		close(releasePrep)
		close(releaseTwoPhase)

		if out := <-askRes; out.err != nil || out.d.Approve || out.d.Note != blockedSessionNote {
			t.Fatalf("拉黑期间完成 Prepare 的 Ask 必须被 runPending 直接拒绝：%+v", out)
		}
		if err := <-prepErrCh; err == nil {
			t.Fatal("拉黑期间完成 Prepare 的预检请求必须失败且不写入 prepared")
		}
		select {
		case r := <-reqs:
			t.Fatalf("已拉黑会话的在途请求不应推送给桌面端：%+v", r)
		default:
		}
	})

	t.Run("DecideAndExtendRejectAlreadyBlockedPendingEntry", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "mcp", "approver.json")
		h := NewHub(file)
		reqs := make(chan Request, 4)
		gone := make(chan string, 4)
		unsub, err := h.Subscribe(func(kind string, v any) {
			switch kind {
			case "request":
				reqs <- v.(Request)
			case "gone":
				gone <- v.(map[string]any)["id"].(string)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()

		ctx := context.Background()
		resSecret := ask(ctx, file, Request{ID: "def-secret", Session: "s-def", Action: "secret", Target: "test"})
		resExt := ask(ctx, file, Request{ID: "def-ext", Session: "s-def", Action: "deploy", Target: "test"})
		<-reqs
		<-reqs

		// 模拟防御纵深场景：pending 中尚存在某会话条目，但该会话已被标记 blocked
		h.mu.Lock()
		h.blocked["s-def"] = true
		h.mu.Unlock()

		if err := h.DecideWithBlock("def-secret", Decision{Approve: true}, false); err == nil {
			t.Fatal("已拉黑会话的 secret 填密批准必须返回错误")
		}
		if h.CancelRunning("def-secret", "s-def") {
			t.Fatal("被拒绝批准的条目绝不能进入 h.running")
		}
		if out := <-resSecret; out.err != nil || out.d.Approve || out.d.Note != blockedSessionNote {
			t.Fatalf("被拦截的 secret 填密应收到拒绝：%+v", out)
		}

		if _, _, err := h.Extend("def-ext", time.Minute); err == nil {
			t.Fatal("已拉黑会话的条目不允许 Extend")
		}
		if out := <-resExt; out.err != nil || out.d.Approve || out.d.Note != blockedSessionNote {
			t.Fatalf("被 Extend 拦截的条目应收到拒绝：%+v", out)
		}

		gotGone := map[string]bool{}
		for len(gotGone) < 2 {
			select {
			case id := <-gone:
				gotGone[id] = true
			case <-time.After(2 * time.Second):
				t.Fatalf("未收齐防御拦截触发的 gone：%v", gotGone)
			}
		}
	})
}

func TestDBTargetJSONContract(t *testing.T) {
	req := Request{
		ID:            "batch-1",
		Action:        "db-exec",
		DBKind:        "mysql",
		DBEstimate:    "库A：约 12 行；库B：约 2500 行",
		DBEstimateMax: 2500,
		DBTargets: []DBTarget{
			{
				DB:          "conn-a",
				DBName:      "库A",
				DBKind:      "mysql",
				Database:    "app_a",
				Estimate:    "约 12 行",
				EstimateMax: 12,
			},
			{
				DB:          "conn-b",
				DBName:      "库B",
				DBKind:      "mysql",
				Database:    "app_b",
				Estimate:    "约 2500 行",
				EstimateMax: 2500,
			},
			{
				DB:       "conn-c",
				DBName:   "库C",
				DBKind:   "mysql",
				Database: "app_c",
			},
		},
	}

	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	targets, ok := m["dbTargets"].([]any)
	if !ok || len(targets) != 3 {
		t.Fatalf("dbTargets 序列化结构不对：%#v", m["dbTargets"])
	}

	t0 := targets[0].(map[string]any)
	if t0["dbEstimate"] != "约 12 行" || t0["dbEstimateMax"] != float64(12) {
		t.Fatalf("DBTarget[0] 应序列化为 dbEstimate / dbEstimateMax：%#v", t0)
	}
	if _, hasOld := t0["estimate"]; hasOld {
		t.Fatalf("DBTarget[0] 不应包含旧键 estimate：%#v", t0)
	}
	if _, hasOld := t0["estimateMax"]; hasOld {
		t.Fatalf("DBTarget[0] 不应包含旧键 estimateMax：%#v", t0)
	}

	t1 := targets[1].(map[string]any)
	if t1["dbEstimate"] != "约 2500 行" || t1["dbEstimateMax"] != float64(2500) {
		t.Fatalf("DBTarget[1] 高危估算字段不对：%#v", t1)
	}

	t2 := targets[2].(map[string]any)
	if _, ok := t2["dbEstimate"]; ok {
		t.Fatalf("空估算应遵循 omitempty：%#v", t2)
	}
	if _, ok := t2["dbEstimateMax"]; ok {
		t.Fatalf("零估算最大值应遵循 omitempty：%#v", t2)
	}

	// 反序列化往返一致性
	var roundTrip Request
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if len(roundTrip.DBTargets) != 3 ||
		roundTrip.DBTargets[0].Estimate != "约 12 行" || roundTrip.DBTargets[0].EstimateMax != 12 ||
		roundTrip.DBTargets[1].Estimate != "约 2500 行" || roundTrip.DBTargets[1].EstimateMax != 2500 ||
		roundTrip.DBTargets[2].Estimate != "" || roundTrip.DBTargets[2].EstimateMax != 0 {
		t.Fatalf("DBTarget JSON 往返丢失估算字段：%+v", roundTrip.DBTargets)
	}

	// 端到端通过 Hub.Prepare 跨 TCP 序列化验证
	file := filepath.Join(t.TempDir(), "mcp", "approver.json")
	h := NewHub(file)
	h.Prepare = func(r *Request) error {
		r.DBTargets = append([]DBTarget(nil), req.DBTargets...)
		r.DBEstimate = req.DBEstimate
		r.DBEstimateMax = req.DBEstimateMax
		return nil
	}
	h.PrepareClient = func(*Request) (bool, string, error) { return true, "", nil }
	unsub, err := h.Subscribe(func(string, any) {})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	prep, err := Prepare(context.Background(), file, Request{ID: "batch-wire", Session: "s-db", Action: "db-exec"})
	if err != nil {
		t.Fatal(err)
	}
	if len(prep.Request.DBTargets) != 3 || prep.Request.DBTargets[1].Estimate != "约 2500 行" || prep.Request.DBTargets[1].EstimateMax != 2500 {
		t.Fatalf("Prepare 跨连接返回的 DBTargets 估算字段不对：%+v", prep.Request.DBTargets)
	}
}
