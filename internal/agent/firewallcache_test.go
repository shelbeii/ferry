package agent

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// 跨进程修改防火墙后通过 .fw-gen 标记让常驻 fwCache 立即失效，不再返回旧结果。
func TestFirewallCacheCrossProcessInvalidation(t *testing.T) {
	ferryDir := t.TempDir()
	cache := &fwCache{}

	// 模拟常驻 agent 读一次 full 扫描
	var scans atomic.Int32
	newAgent := func(fw *fwCache, zone string) *Agent {
		f := newFake(t)
		f.shellOut = map[string]string{
			"firewall-cmd --state": "running\n",
		}
		a := &Agent{
			Sys: f,
			Out: io.Discard,
			fw:  fw,
			req: &proto.Request{Root: f.root, FerryDir: ferryDir},
		}
		_ = zone
		return a
	}

	gen0 := readFirewallGen(ferryDir)
	st1 := &fwState{Firewall: proto.Firewall{Kind: "firewalld", Active: true, Zone: "public"}}
	cache.store(false, gen0, st1)

	// 1. 同版本号下 full 和 runtime 都命中缓存（full 顺带填充 runtime）
	if got, _, ok := cache.lookup(false, gen0); !ok || got != st1 {
		t.Fatalf("full 应当命中缓存：ok=%v got=%v", ok, got)
	}
	if got, _, ok := cache.lookup(true, gen0); !ok || got != st1 {
		t.Fatalf("full 写入后 runtime 也应命中缓存：ok=%v got=%v", ok, got)
	}

	// 2. 模拟独立一次性进程执行 portset / fwenable 写入 .fw-gen
	writer := newAgent(nil, "public")
	writer.bumpFirewallGen()
	gen1 := readFirewallGen(ferryDir)
	if gen1 == "" || gen1 == gen0 {
		t.Fatalf("bumpFirewallGen 未更新标记：%q -> %q", gen0, gen1)
	}

	// 3. 常驻缓存看到新版本号后，full 和 runtime 均立即失效
	if _, _, ok := cache.lookup(false, gen1); ok {
		t.Fatal("跨进程更新 .fw-gen 后 full 缓存必须失效")
	}
	if _, _, ok := cache.lookup(true, gen1); ok {
		t.Fatal("跨进程更新 .fw-gen 后 runtime 缓存必须失效")
	}

	// 4. 并发未命中时 singleflight 合并为单次扫描
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var entered atomic.Int32
	var wg sync.WaitGroup
	results := make([]*fwState, 5)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entered.Add(1)
			results[i] = cache.scanShared(context.Background(), false, gen1, func() *fwState {
				scans.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
				return &fwState{Firewall: proto.Firewall{Kind: "ufw", Active: true}}
			})
		}()
	}
	<-started
	for deadline := time.Now().Add(time.Second); entered.Load() < 5 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	close(release)
	wg.Wait()
	if scans.Load() != 1 {
		t.Fatalf("5 个并发未命中应合并为 1 次扫描，实际 %d 次", scans.Load())
	}
	for i, r := range results {
		if r == nil || r.Kind != "ufw" {
			t.Fatalf("第 %d 个并发调用返回异常：%+v", i, r)
		}
	}
	// 5. 扫描期间版本号被改写：旧扫描结果不能污染新版本号的缓存
	gen2 := gen1 + "-newer"
	cache.invalidate(gen2)
	cache.store(false, gen1, st1)
	if _, _, ok := cache.lookup(false, gen2); ok {
		t.Fatal("过期版本的扫描结果不应写入新版本缓存")
	}
}

// 等到请求确实进入共享扫描的等待分支，再释放发起者。
type fwWaitingContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *fwWaitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestFirewallCacheCancelledLeader(t *testing.T) {
	for _, runtimeOnly := range []bool{true, false} {
		cache := &fwCache{}
		started := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		leader := make(chan *fwState, 1)
		go func() {
			leader <- cache.scanShared(ctx, runtimeOnly, "", func() *fwState {
				close(started)
				<-ctx.Done()
				// 被取消的命令也可能拼出一个非空的、不完整的状态。
				return &fwState{Firewall: proto.Firewall{Kind: "incomplete"}}
			})
		}()
		<-started
		f := newFake(t)
		wait := &fwWaitingContext{Context: t.Context(), waiting: make(chan struct{})}
		a := &Agent{Sys: ctxSys{System: f, ctx: wait}, fw: cache, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: f.root}}
		next := make(chan *fwState, 1)
		go func() { next <- a.firewallState(runtimeOnly) }()
		select {
		case <-wait.waiting:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("未合并扫描")
		}
		cancel()
		if st := <-leader; st != nil {
			t.Error("发起者收到了取消后的扫描结果")
		}
		select {
		case st := <-next:
			got, _, ok := cache.lookup(runtimeOnly, "")
			if st == nil || st.Kind == "incomplete" || !ok || got != st {
				t.Errorf("仍在等待的请求未获得新扫描结果，缓存命中=%v", ok)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("等待者未结束")
		}
	}
}

func TestStatusFWMarkRespectsTimeoutAndCancel(t *testing.T) {
	oldWait := statusFWWait
	statusFWWait = 60 * time.Millisecond
	t.Cleanup(func() { statusFWWait = oldWait })

	unblock := make(chan struct{})
	defer close(unblock)

	fw := &statusFW{scan: func() *fwState {
		<-unblock
		return &fwState{Firewall: proto.Firewall{Kind: "firewalld", Active: true}, deflt: "blocked"}
	}}
	fw.start()

	apps := []proto.AppStatus{{
		Name:  "api",
		Extra: []proto.ExtraPort{{Addr: "*:8719", Risky: true}},
	}}

	// 1. 防火墙扫描卡死时，mark 在 statusFWWait 软上限处返回，不阻塞应用状态。
	start := time.Now()
	has := fw.mark(context.Background(), apps)
	elapsed := time.Since(start)
	if !has {
		t.Fatal("应识别出存在对外暴露的风险端口")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("statusFW.mark 超出软等待上限：耗时 %v", elapsed)
	}

	// 2. 请求取消时，mark 立即退出，不等满软等待上限。
	statusFWWait = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	fw.mark(ctx, apps)
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("请求已取消时 mark 应立即返回，实际耗时 %v", d)
	}
}

type stubCtxSystem struct {
	*fakeSys
	shellCtxGot context.Context
	nginxCtxGot context.Context
}

func (s *stubCtxSystem) ShellContext(ctx context.Context, cmd string, timeout time.Duration) (string, error) {
	s.shellCtxGot = ctx
	return s.fakeSys.Shell(cmd, timeout)
}

func (s *stubCtxSystem) NginxDumpContext(ctx context.Context) (string, error) {
	s.nginxCtxGot = ctx
	return s.fakeSys.NginxDump()
}

func TestSnapSysPropagatesContext(t *testing.T) {
	base := &stubCtxSystem{fakeSys: newFake(t)}
	base.nginx = "server { listen 80; }"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sys := ctxSys{System: snapSys{System: base, t: &procTable{proc: "/proc"}}, ctx: ctx}
	_, _ = sys.Shell("echo hi", time.Second)
	if base.shellCtxGot != ctx {
		t.Fatal("snapSys 未将请求 context 透传至 ShellContext")
	}
	_, _ = sys.NginxDump()
	if base.nginxCtxGot != ctx {
		t.Fatal("snapSys 未将请求 context 透传至 NginxDumpContext")
	}
}
