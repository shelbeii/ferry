package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/secret"
)

// Pool 到服务器的常驻连接（ferry serve 里用）：同一台服务器、同样的登录方式只建一条连接，
// 部署、查看状态、历史、日志等操作都复用它；空闲超过 Idle 自动断开，下次用到时再连。
type Pool struct {
	mu      sync.Mutex
	entries map[string]*poolEntry
	idle    time.Duration
	quit    chan struct{}
	once    sync.Once
	closed  bool
	auditWG sync.WaitGroup
}

type poolEntry struct {
	key         string
	cn          *conn
	users       int // 正在使用它的请求数
	created     time.Time
	lastUsed    time.Time
	refs        map[poolRef]bool // 用过它的「配置文件 + 目标」
	refMeta     map[poolRef]poolRefMeta
	credentials []string
	dialing     chan struct{} // 正在建立时不为空，建好或失败后关闭
	dialErr     error         // 建立失败的原因（dialing 关闭后读）：等它的请求直接报这个错，不再一个接一个重新连
	stale       bool          // 已失效（配置、凭据变了或手动断开）：没人用时关闭，不再分给新请求
}

type poolRef struct{ config, target string }

type poolRefMeta struct {
	Project string
	Kind    string
	Target  string
	Title   string
}

type poolConnSnap struct {
	Conn            *conn
	Label           string
	HostFingerprint string
	RemoteIP        string
	RemotePort      int
	PrimaryPort     int
	ExtraPorts      []int
	RemoteAgentPID  int
	Refs            []poolRefMeta
	InUse           int
	Created         time.Time
}

// reuseCheckAfter 空闲超过这么久、最近 recentOK 以内也没确认过的连接，复用前先确认还通（keepalive 30 秒一次，期间断了未必知道）。
// 桌面版开着项目页时每 10 秒量一次延迟，那次就确认过了，点操作时通常不用再多等一个来回。
const reuseCheckAfter = 10 * time.Second

// recentOK 这么久以内确认过连接通的，复用前不再确认（桌面版每 10 秒量一次延迟，留点余量）。
const recentOK = 15 * time.Second

// NewPool 创建连接池；idle 为 0 表示不因空闲断开。
func NewPool(idle time.Duration) *Pool {
	p := &Pool{entries: map[string]*poolEntry{}, idle: idle, quit: make(chan struct{})}
	safe.Go("清理空闲连接", p.reap)
	return p
}

// SetIdle 修改空闲断开时间（设置改了之后）。
func (p *Pool) SetIdle(idle time.Duration) {
	p.mu.Lock()
	p.idle = idle
	p.mu.Unlock()
}

// poolKey 决定两次连接能不能共用：服务器、用户、登录方式、私钥（含文件的修改时间，重新生成后不再复用旧连接）、
// 主机公钥、sudo 认证方式与组件目录一致时共用同一条 SSH 传输（「连接」与「项目」也能复用，免重复握手）；
// 提权隔离仍由每次请求的 target（Plain / Sudo / SudoAuth）严格控制，Plain 请求绝不会拿到已准备好的特权 agent。
func poolKey(f *config.File, t *config.Target) string {
	id := identity(f, t)
	if id != "" {
		if abs, err := filepath.Abs(id); err == nil {
			id = abs
		}
		if fi, err := os.Stat(id); err == nil {
			id = fmt.Sprintf("%s@%d/%d", id, fi.ModTime().UnixNano(), fi.Size())
		}
	}
	sudoAuth := t.SudoAuth
	if t.User == "root" {
		sudoAuth = ""
	} else if sudoAuth == "" {
		sudoAuth = "nopasswd"
	}
	ferryDir := strings.TrimRight(t.FerryDir, "/")
	if ferryDir == "" {
		ferryDir = AgentDir
	}
	return strings.Join([]string{t.User, t.Host, fmt.Sprint(t.Port), t.Auth, id, t.HostKey, sudoAuth, ferryDir}, "|")
}

func refOf(f *config.File, t *config.Target) poolRef {
	path := f.Path
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return poolRef{path, t.Name}
}

func refMetaOf(f *config.File, t *config.Target) poolRefMeta {
	return poolRefMeta{
		Project: f.Project,
		Kind:    f.Kind,
		Target:  t.Name,
		Title:   t.Title,
	}
}

// Acquire 取得到目标的连接（复用或新建）；用完调用返回的 release。
func (p *Pool) Acquire(e *Engine, t *config.Target) (*conn, func(), error) {
	key := poolKey(e.File, t)
	ref := refOf(e.File, t)
	meta := refMetaOf(e.File, t)
	for {
		p.mu.Lock()
		ent := p.entries[key]
		if ent != nil && ent.dialing != nil { // 另一个请求正在连同一台服务器：等它的结果
			ch := ent.dialing
			p.mu.Unlock()
			select {
			case <-ch:
				if err := ent.dialErr; sharedDialErr(err) {
					return nil, nil, err
				}
				continue
			case <-e.ctx().Done():
				return nil, nil, ErrCanceled
			}
		}
		if ent != nil && ent.stale {
			ent = nil
		}
		if e.Background && (ent == nil || ent.dialing != nil) {
			p.mu.Unlock()
			return nil, nil, ErrNotConnected
		}
		if ent != nil {
			ent.users++
			idleFor := time.Since(ent.lastUsed)
			p.mu.Unlock()
			ok := ent.cn.c.Alive()
			// 空闲久了先确认还通；最近 15 秒内保活、量延迟或执行命令时已经确认过的不用再确认（省一个来回）
			if ok && (ent.cn.broken.Load() || idleFor > reuseCheckAfter && !ent.cn.c.OKWithin(recentOK)) {
				ok = ent.cn.c.Ping(5*time.Second) == nil
			}
			if !ok {
				p.drop(ent)
				if e.Background {
					return nil, nil, ErrNotConnected
				}
				e.Rep.Info("到 %s 的连接已断开，重新连接", ent.cn.label)
				continue
			}
			ent.cn.broken.Store(false)
			p.mu.Lock()
			p.retarget(ent, ref, meta)
			p.mu.Unlock()
			e.Rep.Step("连接 %s（%s，复用已有连接）", t.Name, ent.cn.label)
			return ent.cn, p.releaser(ent, !e.Background), nil
		}
		// 新建
		ent = &poolEntry{key: key, dialing: make(chan struct{}), refs: map[poolRef]bool{}, refMeta: map[poolRef]poolRefMeta{}, credentials: poolCredentials(e.File, t)}
		p.entries[key] = ent
		p.mu.Unlock()

		e.Rep.Step("连接 %s（%s@%s:%d）", t.Name, t.User, t.Host, t.Port)
		cn, err := e.dial(t)

		p.mu.Lock()
		ent.dialErr = err
		close(ent.dialing)
		ent.dialing = nil
		if err != nil {
			if p.entries[key] == ent {
				delete(p.entries, key)
			}
			p.mu.Unlock()
			return nil, nil, err
		}
		ent.cn, ent.users, ent.created, ent.lastUsed = cn, 1, time.Now(), time.Now()
		if !ent.stale {
			p.retarget(ent, ref, meta)
		}
		p.mu.Unlock()
		return cn, p.releaser(ent, true), nil
	}
}

// sharedDialErr 同时在等的请求能不能直接用这次建立连接失败的结果：连不上、超时这类网络原因可以
// （服务器连不上时，几个同时打开的页面不用一个接一个各等一次超时）；
// 和发起的那个请求自己有关的（取消了、要输入密码、主机公钥没核对、登录被拒）不行，等的请求自己再连一次。
func sharedDialErr(err error) bool {
	if err == nil || errors.Is(err, ErrCanceled) || errors.Is(err, remote.ErrCanceled) || errors.Is(err, context.Canceled) {
		return false
	}
	var uh *remote.UnknownHostError
	var af *remote.AuthFailedError
	var pr *remote.PassphraseRejectedError
	var detail interface{ JSONDetail() map[string]any }
	return !errors.As(err, &uh) && !errors.As(err, &af) && !errors.As(err, &pr) && !errors.As(err, &detail)
}

// retarget 记下这个目标现在用的连接；它以前用的另一条连接（配置改了）失效。调用时持有锁。
func (p *Pool) retarget(ent *poolEntry, ref poolRef, meta poolRefMeta) {
	for _, other := range p.entries {
		if other != ent && other.refs[ref] {
			delete(other.refs, ref)
			delete(other.refMeta, ref)
			if len(other.refs) == 0 {
				p.invalidate(other)
			}
		}
	}
	ent.refs[ref] = true
	if ent.refMeta == nil {
		ent.refMeta = map[poolRef]poolRefMeta{}
	}
	ent.refMeta[ref] = meta
}

// releaser 用完连接时调用；used 为 false（后台自动刷新）时不算一次使用，不推迟空闲断开。
func (p *Pool) releaser(ent *poolEntry, used bool) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			ent.users--
			if used {
				ent.lastUsed = time.Now()
			}
			if ent.users == 0 && (ent.stale || ent.cn == nil || ent.cn.c == nil || !ent.cn.c.Alive()) {
				p.remove(ent)
			}
		})
	}
}

// drop 复用前发现连接已断：不再使用它。
func (p *Pool) drop(ent *poolEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ent.users--
	ent.stale = true
	if ent.users == 0 {
		p.remove(ent)
	}
}

// remove 关闭并移出连接池。调用时持有锁。
func (p *Pool) remove(ent *poolEntry) {
	if p.entries[ent.key] == ent {
		delete(p.entries, ent.key)
	}
	if ent.cn != nil {
		go ent.cn.close()
	}
}

// invalidate 让连接失效：没人用就立即关闭，否则用完后关闭。调用时持有锁。
func (p *Pool) invalidate(ent *poolEntry) {
	ent.stale = true
	if ent.cn != nil {
		ent.cn.cancelAgentFlight()
	}
	if ent.dialing != nil {
		return
	}
	if ent.users == 0 {
		p.remove(ent)
	}
}

// holdConn 为连接上的后台准备任务（如 agent 上传）保持引用，避免所有前端视图暂时切走时被空闲回收。
func (p *Pool) holdConn(cn *conn) func() {
	if p == nil || cn == nil {
		return func() {}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return func() {}
	}
	for _, ent := range p.entries {
		if ent.cn == cn {
			ent.users++
			return p.releaser(ent, true)
		}
	}
	return func() {}
}

// InvalidateAll 全部连接失效（凭据、主机公钥、数据目录等变了）：下次用到时重新建立。
func (p *Pool) InvalidateAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ent := range p.entries {
		p.invalidate(ent)
	}
}

func poolCredentials(f *config.File, t *config.Target) []string {
	accounts := []string{secret.SudoAccount(t.User, t.Host, t.Port)}
	if t.Auth == "password" {
		return append(accounts, secret.PasswordAccount(t.User, t.Host, t.Port))
	}
	if key := identity(f, t); key != "" {
		return append(accounts, secret.PassphraseAccount(key))
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, key := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
			accounts = append(accounts, secret.PassphraseAccount(filepath.Join(home, ".ssh", key)))
		}
	}
	return accounts
}

// InvalidateCredential retires transports using only the changed credential.
func (p *Pool) InvalidateCredential(account string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ent := range p.entries {
		if slices.Contains(ent.credentials, account) {
			p.invalidate(ent)
		}
	}
}

// Disconnect 断开目标当前的连接；返回是否有连接被断开。
func (p *Pool) Disconnect(f *config.File, t *config.Target) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	ent := p.entries[poolKey(f, t)]
	if ent == nil || ent.dialing != nil || ent.stale {
		return false
	}
	p.invalidate(ent)
	return true
}

// goAudit 在常驻连接池下异步执行远端审计写入：占用该连接的一个引用直到审计落盘结束，
// 避免请求返回后连接被立即关闭，并在 Pool.Close() 退出前等待收尾。
func (p *Pool) goAudit(cn *conn, fn func()) bool {
	if p == nil || cn == nil || fn == nil {
		return false
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return false
	}
	var ent *poolEntry
	for _, e := range p.entries {
		if e.cn == cn {
			ent = e
			break
		}
	}
	if ent == nil {
		p.mu.Unlock()
		return false
	}
	ent.users++
	p.auditWG.Add(1)
	release := p.releaser(ent, false)
	p.mu.Unlock()
	safe.Go("异步审计", func() {
		defer p.auditWG.Done()
		defer release()
		fn()
	})
	return true
}

// Close 关闭全部连接并停止后台检查（ferry serve 退出时）；先短暂等待在途异步审计写完。
func (p *Pool) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.once.Do(func() { close(p.quit) })
	done := make(chan struct{})
	go func() { p.auditWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ent := range p.entries {
		if ent.cn != nil {
			ent.cn.close()
		}
	}
	p.entries = map[string]*poolEntry{}
}

// reap 定期关闭空闲太久或已经断开的连接。
func (p *Pool) reap() {
	for {
		p.mu.Lock()
		every := 15 * time.Second
		if p.idle > 0 && p.idle/4 < every {
			every = max(p.idle/4, 200*time.Millisecond)
		}
		p.mu.Unlock()
		select {
		case <-p.quit:
			return
		case <-time.After(every):
		}
		p.mu.Lock()
		for _, ent := range p.entries {
			if ent.dialing != nil || ent.users > 0 {
				continue
			}
			if !ent.cn.c.Alive() || (p.idle > 0 && time.Since(ent.lastUsed) >= p.idle) {
				p.remove(ent)
			}
		}
		p.mu.Unlock()
	}
}

// ConnStatus 一个目标的连接状态。
type ConnStatus struct {
	Target    string    `json:"target"`
	Connected bool      `json:"connected"`
	Label     string    `json:"label,omitempty"`
	Since     time.Time `json:"since,omitzero"`
	LastUsed  time.Time `json:"lastUsed,omitzero"`
	InUse     int       `json:"inUse"`
	// AgentReady 服务器端组件 agent 已核对/安装就绪；AgentBusy 正在检查或上传 agent
	AgentReady bool `json:"agentReady,omitempty"`
	AgentBusy  bool `json:"agentBusy,omitempty"`
	// RTT 到服务器的往返时间（毫秒）；Slow 量的时候超过 LatencyTimeout 还没回来
	RTT  float64 `json:"rtt,omitempty"`
	Slow bool    `json:"slow,omitempty"`
}

// 量往返时间：最多等多久；多久以内量过的直接用（桌面版几个地方同时问时不重复量）。
const (
	LatencyTimeout = 3 * time.Second
	latencyMaxAge  = 2 * time.Second
)

// Status 配置文件里各目标的连接状态，已连接的顺便量一下到服务器的往返时间（同时量，不占着连接池）。
func (p *Pool) Status(f *config.File) []ConnStatus {
	return p.StatusTargets(f)
}

// StatusTargets 返回各目标的即时连接状态；若指定了 probeTargets，则仅对这些活跃目标发起 SSH RTT 测量，
// 其余目标仍准确报告已连接/未连接状态，避免多目标项目每 10 秒轮询全量服务器延迟。
func (p *Pool) StatusTargets(f *config.File, probeTargets ...string) []ConnStatus {
	var wantProbe map[string]bool
	if len(probeTargets) > 0 {
		wantProbe = make(map[string]bool, len(probeTargets))
		for _, n := range probeTargets {
			if n = strings.TrimSpace(n); n != "" {
				wantProbe[n] = true
			}
		}
	}
	p.mu.Lock()
	out := []ConnStatus{}
	var clients []*remote.Client
	for _, name := range slices.Sorted(maps.Keys(f.Targets)) {
		t := f.Targets[name]
		st := ConnStatus{Target: name}
		var c *remote.Client
		if ent := p.entries[poolKey(f, t)]; ent != nil && ent.dialing == nil && !ent.stale && ent.cn.c.Alive() {
			st.Connected, st.Label, st.Since, st.LastUsed, st.InUse = true, ent.cn.label, ent.created, ent.lastUsed, ent.users
			st.AgentReady, st.AgentBusy = ent.cn.hasAgent(), ent.cn.agentPreparing()
			if len(wantProbe) == 0 || wantProbe[name] {
				c = ent.cn.c
			}
		}
		out = append(out, st)
		clients = append(clients, c)
	}
	p.mu.Unlock()
	var wg sync.WaitGroup
	for i, c := range clients {
		if c == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer safe.Recover("测延迟", nil)
			d, err := c.Latency(LatencyTimeout, latencyMaxAge)
			switch {
			case err == remote.ErrSlow:
				out[i].Slow = true
			case err != nil:
				out[i].Connected = false // 量的时候发现已经断了
			default:
				out[i].RTT = latencyMs(d)
			}
		}()
	}
	wg.Wait()
	return out
}

// latencyMs 往返时间的毫秒数（保留一位小数）。
func latencyMs(d time.Duration) float64 {
	return float64(d.Round(100*time.Microsecond).Microseconds()) / 1000
}

// PoolEntry 连接池里的一条连接。
type PoolEntry struct {
	Label    string    `json:"label"`
	Targets  []string  `json:"targets"`
	Since    time.Time `json:"since"`
	LastUsed time.Time `json:"lastUsed"`
	InUse    int       `json:"inUse"`
}

// List 全部连接。
func (p *Pool) List() []PoolEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []PoolEntry{}
	for _, ent := range p.entries {
		if ent.dialing != nil || ent.stale {
			continue
		}
		pe := PoolEntry{Label: ent.cn.label, Since: ent.created, LastUsed: ent.lastUsed, InUse: ent.users, Targets: []string{}}
		for r := range ent.refs {
			pe.Targets = append(pe.Targets, r.target)
		}
		sort.Strings(pe.Targets)
		out = append(out, pe)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

// snapshotForServer 返回连接池中连向同一台服务器（按主机公钥指纹或远端 IP:端口匹配）的所有活跃连接快照。
func (p *Pool) snapshotForServer(hostFingerprint, remoteIP string, remotePort int) []poolConnSnap {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []poolConnSnap
	for _, ent := range p.entries {
		if ent.dialing != nil || ent.stale || ent.cn == nil || ent.cn.c == nil || !ent.cn.c.Alive() {
			continue
		}
		rip, rport := ent.cn.c.RemoteAddr()
		fp := ent.cn.c.HostFingerprint
		sameServer := (hostFingerprint != "" && fp != "" && fp == hostFingerprint) ||
			(remoteIP != "" && rip != "" && rip == remoteIP && (remotePort == 0 || rport == 0 || rport == remotePort))
		if !sameServer {
			continue
		}
		refs := make([]poolRefMeta, 0, len(ent.refs))
		for r := range ent.refs {
			if m, ok := ent.refMeta[r]; ok {
				refs = append(refs, m)
			} else {
				refs = append(refs, poolRefMeta{Target: r.target})
			}
		}
		sort.Slice(refs, func(i, j int) bool {
			if refs[i].Kind != refs[j].Kind {
				return refs[i].Kind < refs[j].Kind
			}
			if refs[i].Project != refs[j].Project {
				return refs[i].Project < refs[j].Project
			}
			return refs[i].Target < refs[j].Target
		})
		extraPorts := ent.cn.c.ExtraLocalPorts()
		if up := ent.cn.uploadExtraLocalPorts(); len(up) > 0 {
			extraPorts = append(append([]int(nil), extraPorts...), up...)
		}
		out = append(out, poolConnSnap{
			Conn:            ent.cn,
			Label:           ent.cn.label,
			HostFingerprint: fp,
			RemoteIP:        rip,
			RemotePort:      rport,
			PrimaryPort:     ent.cn.c.LocalPort(),
			ExtraPorts:      extraPorts,
			RemoteAgentPID:  ent.cn.remoteAgentPID(),
			Refs:            refs,
			InUse:           ent.users,
			Created:         ent.created,
		})
	}
	return out
}
