package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/captain/ferry/internal/safe"
)

// 防火墙结果能用多久：端口页要让刚关掉的端口马上消失，应用状态卡片上的提示旧一点没关系。
const (
	fwFullFresh   = 5 * time.Second
	fwStatusFresh = 90 * time.Second
)

const fwGenFileName = ".fw-gen"

var fwGenSeq atomic.Int64

func isFirewallMutateCmd(cmd string) bool {
	switch cmd {
	case "portset", "fwenable", "fwdisable", "fwconfirm", "fwinstall", "fwuninstall":
		return true
	}
	return false
}

// fwCache 常驻 agent 里跨请求共用的防火墙结果：应用状态每分钟刷新时不再每次都起 firewall-cmd
// （firewall-cmd 一次约 0.65 秒）。
// 改动防火墙的一次性进程会更新 <ferryDir>/.fw-gen 标记文件，常驻缓存每次命中前核对标记，确保跨进程立即可见；
// 未命中时按槽位合并并发扫描（singleflight），避免同时多次启动 firewall-cmd。
type fwCache struct {
	mu       sync.Mutex
	gen      string
	full     fwCacheEntry // 端口页：运行时和永久配置都读
	runtime  fwCacheEntry // 应用状态：只读运行时
	inflight [2]*fwFlight // 0 = full, 1 = runtimeOnly
}

type fwCacheEntry struct {
	st   *fwState
	at   time.Time
	busy bool // 正在后台刷新
}

type fwFlight struct {
	gen  string
	done chan struct{}
	st   *fwState
}

func fwSlot(runtimeOnly bool) int {
	if runtimeOnly {
		return 1
	}
	return 0
}

func (c *fwCache) entry(runtimeOnly bool) *fwCacheEntry {
	if runtimeOnly {
		return &c.runtime
	}
	return &c.full
}

// syncGenLocked 在持有锁时核对跨进程版本号，变化则立即清空两级缓存。
func (c *fwCache) syncGenLocked(gen string) {
	if gen != c.gen {
		c.gen = gen
		c.full.st, c.full.at = nil, time.Time{}
		c.runtime.st, c.runtime.at = nil, time.Time{}
	}
}

func (c *fwCache) invalidate(gen string) {
	c.mu.Lock()
	c.gen = gen
	c.full.st, c.full.at = nil, time.Time{}
	c.runtime.st, c.runtime.at = nil, time.Time{}
	c.mu.Unlock()
}

func (c *fwCache) lookup(runtimeOnly bool, gen string) (*fwState, time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncGenLocked(gen)
	e := c.entry(runtimeOnly)
	if e.st == nil {
		return nil, time.Time{}, false
	}
	return e.st, e.at, true
}

func (c *fwCache) store(runtimeOnly bool, gen string, st *fwState) {
	if st == nil {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		// 扫描期间防火墙被修改，丢弃过期结果，避免覆盖新状态。
		return
	}
	e := c.entry(runtimeOnly)
	e.st, e.at = st, now
	// full 扫描包含运行时与永久配置，顺带刷新 runtime 槽位，避免应用状态重复扫。
	if !runtimeOnly {
		c.runtime.st, c.runtime.at = st, now
	}
}

func (c *fwCache) begin(runtimeOnly bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entry(runtimeOnly)
	if e.busy {
		return false
	}
	e.busy = true
	return true
}

func (c *fwCache) end(runtimeOnly bool) {
	c.mu.Lock()
	c.entry(runtimeOnly).busy = false
	c.mu.Unlock()
}

// scanShared 合并同一槽位、同一版本号的并发未命中扫描。
func (c *fwCache) scanShared(ctx context.Context, runtimeOnly bool, gen string, scan func() *fwState) *fwState {
	idx := fwSlot(runtimeOnly)
	c.mu.Lock()
	c.syncGenLocked(gen)
	if fl := c.inflight[idx]; fl != nil && fl.gen == gen {
		c.mu.Unlock()
		if ctx != nil {
			select {
			case <-fl.done:
				return fl.st
			case <-ctx.Done():
				return nil
			}
		}
		<-fl.done
		return fl.st
	}
	fl := &fwFlight{gen: gen, done: make(chan struct{})}
	c.inflight[idx] = fl
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.inflight[idx] == fl {
			c.inflight[idx] = nil
		}
		c.mu.Unlock()
		close(fl.done)
	}()

	st := scan()
	// 命令被取消也可能返回拼装出的空规则，不能把这种结果当成一次成功扫描。
	if ctx != nil && ctx.Err() != nil {
		st = nil
	}
	fl.st = st
	c.store(runtimeOnly, gen, st)
	return st
}

func readFirewallGen(dir string) string {
	if dir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(dir, fwGenFileName))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// bumpFirewallGen 改动防火墙规则/状态后更新 <ferryDir>/.fw-gen，通知常驻 agent 立即失效缓存。
func (a *Agent) bumpFirewallGen() {
	dir := a.ferryDir()
	token := fmt.Sprintf("%d-%d", time.Now().UnixNano(), fwGenSeq.Add(1))
	if dir != "" {
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, fwGenFileName), []byte(token), 0o644)
	}
	if a.fw != nil {
		a.fw.invalidate(token)
	}
}

func (a *Agent) reqCtx() context.Context {
	if cs, ok := a.Sys.(ctxSys); ok {
		return cs.ctx
	}
	return nil
}

// firewallState 查防火墙（带缓存）：应用状态先用旧结果、后台刷新；端口页要新结果，过期就现查。
func (a *Agent) firewallState(runtimeOnly bool) *fwState {
	return a.firewallStateWith(a.Sys, a.reqCtx(), runtimeOnly)
}

func (a *Agent) firewallStateWith(sys System, ctx context.Context, runtimeOnly bool) *fwState {
	sc := a.fwScannerWith(sys)
	sc.runtimeOnly = runtimeOnly
	if a.fw == nil {
		return sc.firewall()
	}
	fresh := fwFullFresh
	if runtimeOnly {
		fresh = fwStatusFresh
	}
	for ctx == nil || ctx.Err() == nil {
		gen := readFirewallGen(a.ferryDir())
		if st, at, ok := a.fw.lookup(runtimeOnly, gen); ok {
			if time.Since(at) <= fresh {
				return st
			}
			if runtimeOnly {
				a.refreshFirewall(gen)
				return st
			}
		}
		if st := a.fw.scanShared(ctx, runtimeOnly, gen, sc.firewall); st != nil {
			return st
		}
		// 共享扫描的发起者已取消。仍有效的等待者重新核对版本并合并下一次扫描。
	}
	return nil
}

// refreshFirewall 后台重读应用状态要的防火墙（只读运行时）；同一时间只跑一个。
func (a *Agent) refreshFirewall(gen string) {
	if a.fw == nil || a.bgSys == nil || !a.fw.begin(true) {
		return
	}
	sys := a.bgSys
	dir := a.ferryDir()
	safe.Go("刷新防火墙", func() {
		defer a.fw.end(true)
		sc := &fwScan{proc: "/proc", root: "/", unitDir: sys.UnitDir(), run: sys.Shell, runtimeOnly: true, ifaces: hostIfaces}
		st := sc.firewall()
		if readFirewallGen(dir) == gen {
			a.fw.store(true, gen, st)
		}
	})
}
