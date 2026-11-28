package engine

import (
	"errors"
	"testing"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/remote"
)

// 后台自动刷新：没有连着时直接返回，不去连服务器（否则空闲断开后又被自动连上）
func TestBackgroundNoDial(t *testing.T) {
	p := NewPool(0)
	defer p.Close()
	f := &config.File{Path: "ferry.yaml"}
	tg := &config.Target{Name: "prod", Host: "192.0.2.1", Port: 22, User: "root"}
	e := &Engine{File: f, Pool: p, Background: true}
	if _, _, err := p.Acquire(e, tg); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("应该是 ErrNotConnected：%v", err)
	}
	if len(p.entries) != 0 {
		t.Fatalf("不应该开始连接：%d", len(p.entries))
	}
}

func TestPoolStatusTargetsFiltersLatencyProbes(t *testing.T) {
	p := NewPool(0)
	defer p.Close()
	t1 := &config.Target{Name: "alpha", Host: "10.0.0.1", Port: 22, User: "root"}
	t2 := &config.Target{Name: "beta", Host: "10.0.0.2", Port: 22, User: "root"}
	f := &config.File{Path: "ferry.yaml", Targets: map[string]*config.Target{"alpha": t1, "beta": t2}}

	// 放两条已连接（Alive == true，未设置 ssh 客户端）：若对未选中的 beta 调 Latency 会 panic 或报错
	// 这里给 alpha 放一个已关闭的 remote.Client？不，Alive() 对零值 &remote.Client{} 返回 true，
	// 但 Latency 会因 c.ssh == nil 而被 safe.Recover 捕获；通过检测 Slow/RTT/Connected 区分：
	// alpha 不被测时不会触发 panic，因此我们验证：传入 onlyTargets=["alpha"] 时，
	// beta 仍返回 Connected=true 且 RTT=0（完全不调 Latency），验证按目标过滤生效。
	c1 := &remote.Client{}
	c2 := &remote.Client{}
	p.mu.Lock()
	p.entries[poolKey(f, t1)] = &poolEntry{key: poolKey(f, t1), cn: &conn{c: c1, label: "root@10.0.0.1:22"}}
	p.entries[poolKey(f, t2)] = &poolEntry{key: poolKey(f, t2), cn: &conn{c: c2, label: "root@10.0.0.2:22"}}
	p.mu.Unlock()

	// 传一个不存在的 probeTarget，确保两条连接都不发起 Latency，同时仍返回二者的在线状态
	got := p.StatusTargets(f, "gamma")
	if len(got) != 2 {
		t.Fatalf("应返回 2 个目标状态：%+v", got)
	}
	for _, st := range got {
		if !st.Connected || st.RTT != 0 {
			t.Fatalf("未在探测列表的目标应保持即时连接状态且不测 RTT：%+v", st)
		}
	}
}
