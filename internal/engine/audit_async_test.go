package engine

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestPoolGoAuditAsyncAndDrainsOnClose(t *testing.T) {
	p := NewPool(time.Minute)
	cn := &conn{label: "test@host:22"}
	ent := &poolEntry{key: "k1", cn: cn, users: 1}
	p.mu.Lock()
	p.entries["k1"] = ent
	p.mu.Unlock()

	started := make(chan struct{})
	releaseWork := make(chan struct{})
	var finished atomic.Bool

	ok := p.goAudit(cn, func() {
		close(started)
		<-releaseWork
		finished.Store(true)
	})
	if !ok {
		t.Fatal("goAudit 应对池内活跃连接返回 true")
	}
	<-started

	// 模拟请求结束，释放原始 users（仅剩异步审计持有引用）
	p.mu.Lock()
	ent.users--
	u := ent.users
	p.mu.Unlock()
	if u != 1 {
		t.Fatalf("异步审计进行期间应保持引用计数=1，实际 %d", u)
	}

	// Pool.Close 应等待异步审计结束后再返回
	closed := make(chan struct{})
	go func() {
		p.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("异步审计未完成前 Pool.Close 不应提前返回")
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseWork)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("释放异步审计后 Pool.Close 应尽快完成")
	}
	if !finished.Load() {
		t.Fatal("异步审计未执行完成")
	}
}

func TestLocalAuditLogFiltersQueryUntilOffset(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	base := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		saveLocalAudit(proto.AuditEntry{
			Time:    base.Add(time.Duration(i) * time.Minute),
			Actor:   "dev@pc",
			Project: "demo",
			Target:  "prod",
			Kind:    "file-save",
			Object:  "/etc/app/cfg.yaml",
			Detail:  "step-" + string(rune('a'+i)),
			Result:  "ok",
		})
	}
	got, err := LocalAuditLog(proto.AuditQuery{
		Query:  "step-",
		Since:  base.Add(time.Minute),
		Until:  base.Add(3 * time.Minute),
		Offset: 1,
		Limit:  2,
	}, "demo", "prod")
	if err != nil {
		t.Fatal(err)
	}
	// 时间在 [1m, 3m] 的记录为 d(3m), c(2m), b(1m)；offset=1 → c, b
	if len(got) != 2 || got[0].Detail != "step-c" || got[1].Detail != "step-b" {
		t.Fatalf("LocalAuditLog 筛选结果不对：%+v", got)
	}
}

func TestReleaseIDStrictlyMonotonicAndAgentCompatible(t *testing.T) {
	prev := ""
	for i := range 200 {
		id := releaseID()
		if len(id) != 23 {
			t.Fatalf("第 %d 个 releaseID 长度应为 23（YYYYMMDD-HHMMSS-mmmxxxx），实际 %q", i, id)
		}
		if prev != "" && id <= prev {
			t.Fatalf("releaseID 必须严格单调递增：#%d %q <= #%d %q", i, id, i-1, prev)
		}
		prev = id
	}
}
