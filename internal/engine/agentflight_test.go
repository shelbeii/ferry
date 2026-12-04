package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/remote"
)

func TestAgentFlightDecoupledCancelAndBroadcast(t *testing.T) {
	oldHook := testEnsureAgentHook
	t.Cleanup(func() { testEnsureAgentHook = oldHook })

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	testEnsureAgentHook = func(e *Engine, s *session) error {
		calls.Add(1)
		e.Rep.Info("首次连接这个版本：上传 agent（5.7 MB）")
		e.Rep.Progress("agent", 2<<20, 6<<20)
		close(started)
		<-release
		e.Rep.Progress("agent", 6<<20, 6<<20)
		s.agent = "/usr/local/lib/ferry/ferry-agent-test"
		s.arch = "amd64"
		return nil
	}

	p := NewPool(0)
	defer p.Close()
	tg := &config.Target{Name: "srv", Host: "10.0.0.1", Port: 22, User: "root"}
	f := &config.File{Path: "ferry.yaml", Targets: map[string]*config.Target{"srv": tg}}
	cn := &conn{c: &remote.Client{}, label: "root@10.0.0.1:22", ferryDir: AgentDir}
	p.mu.Lock()
	p.entries[poolKey(f, tg)] = &poolEntry{key: poolKey(f, tg), cn: cn}
	p.mu.Unlock()

	// 调用方 1 启动 agent 准备后立即取消（模拟切去「连接」页或切服务器）：
	// 调用方 1 应马上返回 ErrCanceled，后台上传不中断。
	ctx1, cancel1 := context.WithCancel(context.Background())
	rep1 := &recRep{}
	s1 := &session{conn: cn, e: &Engine{File: f, Pool: p, Ctx: ctx1, Rep: rep1}, t: tg, release: func() {}}
	err1Ch := make(chan error, 1)
	go func() { err1Ch <- s1.prepareAgent() }()

	<-started
	if !cn.agentPreparing() {
		t.Fatal("上传期间 agentPreparing 应为 true")
	}
	cancel1()
	if err := <-err1Ch; !errors.Is(err, ErrCanceled) {
		t.Fatalf("调用方 1 取消后应立即返回 ErrCanceled，实际 %v", err)
	}

	// 调用方 2 重新进入页面：附着到同一进行中的上传任务，立即收到已播报的进度并顺利完成，且不重复调用 ensureAgent。
	var mu sync.Mutex
	var gotProg [][2]int64
	rep2 := &progRep{onProg: func(done, total int64) {
		mu.Lock()
		gotProg = append(gotProg, [2]int64{done, total})
		mu.Unlock()
	}}
	s2 := &session{conn: cn, e: &Engine{File: f, Pool: p, Ctx: context.Background(), Rep: rep2}, t: tg, release: func() {}}
	err2Ch := make(chan error, 1)
	go func() { err2Ch <- s2.prepareAgent() }()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(gotProg)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	if err := <-err2Ch; err != nil {
		t.Fatalf("调用方 2 应成功复用后台准备结果：%v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("ensureAgent 应只执行 1 次，实际 %d 次", calls.Load())
	}
	if s2.agent != "/usr/local/lib/ferry/ferry-agent-test" || !cn.hasAgent() || cn.agentPreparing() {
		t.Fatalf("完成后连接状态异常：agent=%q has=%v busy=%v", s2.agent, cn.hasAgent(), cn.agentPreparing())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotProg) < 2 || gotProg[0][0] != 2<<20 || gotProg[len(gotProg)-1][0] != 6<<20 {
		t.Fatalf("调用方 2 应先收到重放的 2MB 进度再收到完成进度，实际 %+v", gotProg)
	}
}

func TestAgentFlightStallWatchdogAndActivityReset(t *testing.T) {
	oldStall := agentFlightStallTimeout
	oldHook := testEnsureAgentHook
	agentFlightStallTimeout = 80 * time.Millisecond
	t.Cleanup(func() {
		agentFlightStallTimeout = oldStall
		testEnsureAgentHook = oldHook
	})

	// 1. 持续上报进度时，超过 stallTimeout 也不应被误杀（留足 Windows 调度抖动余量）。
	agentFlightStallTimeout = 250 * time.Millisecond
	testEnsureAgentHook = func(e *Engine, s *session) error {
		for i := int64(1); i <= 4; i++ {
			select {
			case <-e.ctx().Done():
				return ErrCanceled
			case <-time.After(35 * time.Millisecond):
				e.Rep.Progress("agent", i<<20, 4<<20)
			}
		}
		s.agent = "/usr/local/lib/ferry/ferry-agent-ok"
		s.arch = "amd64"
		return nil
	}
	p := NewPool(0)
	defer p.Close()
	tg := &config.Target{Name: "srv", Host: "10.0.0.1", Port: 22, User: "root"}
	f := &config.File{Path: "ferry.yaml", Targets: map[string]*config.Target{"srv": tg}}
	cn := &conn{c: &remote.Client{}, label: "root@10.0.0.1:22", ferryDir: AgentDir}
	s := &session{conn: cn, e: &Engine{File: f, Pool: p, Ctx: context.Background(), Rep: &recRep{}}, t: tg, release: func() {}}
	if err := s.prepareAgent(); err != nil {
		t.Fatalf("持续有进度不应被看门狗中止：%v", err)
	}

	// 2. 长时间没有任何进度时，看门狗中止并返回可重试提示。
	agentFlightStallTimeout = 80 * time.Millisecond
	testEnsureAgentHook = func(e *Engine, _ *session) error {
		<-e.ctx().Done()
		return ErrCanceled
	}
	cn2 := &conn{c: &remote.Client{}, label: "root@10.0.0.2:22", ferryDir: AgentDir}
	s2 := &session{conn: cn2, e: &Engine{File: f, Pool: p, Ctx: context.Background(), Rep: &recRep{}}, t: tg, release: func() {}}
	err := s2.prepareAgent()
	if err == nil || !strings.Contains(err.Error(), "无进展") {
		t.Fatalf("卡死无进展时应触发看门狗超时，实际：%v", err)
	}
}

func TestAgentFlightCanceledOnConnClose(t *testing.T) {
	oldHook := testEnsureAgentHook
	t.Cleanup(func() { testEnsureAgentHook = oldHook })

	started := make(chan struct{})
	testEnsureAgentHook = func(e *Engine, _ *session) error {
		close(started)
		<-e.ctx().Done()
		return ErrCanceled
	}
	p := NewPool(0)
	defer p.Close()
	tg := &config.Target{Name: "srv", Host: "10.0.0.1", Port: 22, User: "root"}
	f := &config.File{Path: "ferry.yaml", Targets: map[string]*config.Target{"srv": tg}}
	cn := &conn{c: &remote.Client{}, label: "root@10.0.0.1:22", ferryDir: AgentDir}
	s := &session{conn: cn, e: &Engine{File: f, Pool: p, Ctx: context.Background(), Rep: &recRep{}}, t: tg, release: func() {}}
	errCh := make(chan error, 1)
	go func() { errCh <- s.prepareAgent() }()
	<-started
	cn.close()
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrCanceled) {
			t.Fatalf("conn.close 应中止 agentFlight，实际 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("conn.close 未能及时唤醒等待中的 prepareAgent")
	}
}

func TestParseInstalledAgentOutput(t *testing.T) {
	ver, took, ok := parseInstalledAgentOutput("noise\n@@version\n{\"sha256\":\"abc\",\"proto\":19}\n@@took 10 20\n")
	if !ok || ver != `{"sha256":"abc","proto":19}` || took != "10 20" {
		t.Fatalf("解析异常：ok=%v ver=%q took=%q", ok, ver, took)
	}
	if _, _, ok := parseInstalledAgentOutput("no marker"); ok {
		t.Fatal("缺少 @@version 标记不应判定成功")
	}
}

func TestPoolKeySharesCompatibleConnectionAndStatusReportsAgentState(t *testing.T) {
	projFile := &config.File{Path: "ferry.yaml"}
	connFile := &config.File{Path: "connections.yaml", Kind: config.KindConnections}

	projRoot := &config.Target{Name: "p1", Host: "41.68.17.218", Port: 22, User: "root", Auth: "key"}
	connRoot := &config.Target{Name: "c1", Host: "41.68.17.218", Port: 22, User: "root", Auth: "key", Plain: true, SudoAuth: "nopasswd"}
	if poolKey(projFile, projRoot) != poolKey(connFile, connRoot) {
		t.Fatalf("同参数 root 连接与项目应共享底层 SSH 传输：%q vs %q", poolKey(projFile, projRoot), poolKey(connFile, connRoot))
	}

	projSudo := &config.Target{Name: "p2", Host: "41.68.171.201", Port: 22, User: "suidao1", Sudo: true, SudoAuth: "password"}
	connSudo := &config.Target{Name: "c2", Host: "41.68.171.201", Port: 22, User: "suidao1", Plain: true, SudoAuth: "password"}
	if poolKey(projFile, projSudo) != poolKey(connFile, connSudo) {
		t.Fatalf("同 sudoAuth 的非 root 连接与项目应共享底层 SSH 传输")
	}

	connDisabled := &config.Target{Name: "c3", Host: "41.68.171.201", Port: 22, User: "suidao1", Plain: true, SudoAuth: "disabled"}
	if poolKey(projFile, projSudo) == poolKey(connFile, connDisabled) {
		t.Fatalf("不同 sudoAuth 不应共享同一池条目")
	}

	// 验证 StatusTargets 准确区分 AgentReady / AgentBusy。
	p := NewPool(0)
	defer p.Close()
	t1 := &config.Target{Name: "ready", Host: "10.0.0.1", Port: 22, User: "root"}
	t2 := &config.Target{Name: "busy", Host: "10.0.0.2", Port: 22, User: "root"}
	f := &config.File{Path: "ferry.yaml", Targets: map[string]*config.Target{"ready": t1, "busy": t2}}
	p.mu.Lock()
	p.entries[poolKey(f, t1)] = &poolEntry{key: poolKey(f, t1), cn: &conn{c: &remote.Client{}, label: "root@10.0.0.1:22", agent: "/usr/local/lib/ferry/ferry-agent-x"}}
	p.entries[poolKey(f, t2)] = &poolEntry{key: poolKey(f, t2), cn: &conn{c: &remote.Client{}, label: "root@10.0.0.2:22", agentFlight: &agentFlight{}}}
	p.mu.Unlock()

	list := p.StatusTargets(f, "none")
	byName := map[string]ConnStatus{}
	for _, st := range list {
		byName[st.Target] = st
	}
	if !byName["ready"].Connected || !byName["ready"].AgentReady || byName["ready"].AgentBusy {
		t.Fatalf("ready 状态不对：%+v", byName["ready"])
	}
	if !byName["busy"].Connected || byName["busy"].AgentReady || !byName["busy"].AgentBusy {
		t.Fatalf("busy 状态不对：%+v", byName["busy"])
	}
}

type progRep struct {
	recRep
	onProg func(done, total int64)
}

func (p *progRep) Progress(_ string, done, total int64) {
	if p.onProg != nil {
		p.onProg(done, total)
	}
}
