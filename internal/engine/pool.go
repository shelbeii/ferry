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
	dialCancel  context.CancelFunc
	dialWaiters int
	dialRep     *dialReporter // 隔离共享拨号协程对发起方 Reporter 的访问，发起方取消后安全断开并缓存警告
	dialErr     error         // 建立失败的原因（dialing 关闭后读）：等它的请求直接报这个错，不再一个接一个重新连
	stale       bool          // 已失效（配置、凭据变了或手动断开）：没人用时关闭，不再分给新请求
}

// dialReporter 保护连接池共享拨号协程对发起方 Reporter 的调用：
// 当发起方取消并退出 Acquire、但仍有其他请求继续等待本次拨号时，detach 立即切断对原发起方 Reporter 的写入，
// 并将后续警告缓冲到连接条目上，交由真正拿到连接的请求输出。
type dialReporter struct {
	quietReporter
	mu    sync.Mutex
	rep   Reporter
	warns []string
}

func (d *dialReporter) detach() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.rep = nil
	d.mu.Unlock()
}

func (d *dialReporter) flushWarns(dst Reporter) {
	if d == nil || dst == nil {
		return
	}
	d.mu.Lock()
	ws := d.warns
	d.warns = nil
	d.mu.Unlock()
	for _, w := range ws {
		dst.Warn("%s", w)
	}
}

func (d *dialReporter) Step(format string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rep != nil {
		d.rep.Step(format, args...)
	}
}

func (d *dialReporter) Info(format string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rep != nil {
		d.rep.Info(format, args...)
	}
}

func (d *dialReporter) Warn(format string, args ...any) {
	d.mu.Lock()
	if d.rep == nil {
		d.warns = append(d.warns, fmt.Sprintf(format, args...))
		d.mu.Unlock()
		return
	}
	defer d.mu.Unlock()
	d.rep.Warn(format, args...)
}

func (d *dialReporter) Error(format string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rep != nil {
		d.rep.Error(format, args...)
	}
}

func (d *dialReporter) Confirm(prompt string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rep != nil {
		return d.rep.Confirm(prompt)
	}
	return false
}

func (d *dialReporter) Secret(prompt string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rep != nil {
		return d.rep.Secret(prompt)
	}
	return "", false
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

// reuseCheckAfter / reusePingTimeout 距离上次真实收到服务器响应超过 reuseCheckAfter 的连接，
// 复用前先做一次限时 PingContext（测试可缩短）；不再依赖本地归还时间 lastUsed，防止超时取消刷掉探活。
var (
	reuseCheckAfter  = 10 * time.Second
	reusePingTimeout = 3 * time.Second
)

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

// targetBasePoolKey 返回不含跳板机链的目标基础连接池键，供 poolKey 与 jumpPoolKey 复用，避免递归重置 visited/hops。
func targetBasePoolKey(f *config.File, t *config.Target) string {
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
	return strings.Join([]string{t.User, t.Host, fmt.Sprint(t.Port), t.Auth, id, t.HostKey, sudoAuth, ferryDir, strings.TrimSpace(t.Proxy)}, "|")
}

// poolKey 决定两次连接能不能共用：服务器、用户、登录方式、私钥（含文件的修改时间，重新生成后不再复用旧连接）、
// 主机公钥、sudo 认证方式与组件目录一致时共用同一条 SSH 传输（「连接」与「项目」也能复用，免重复握手）；
// 提权隔离仍由每次请求的 target（Plain / Sudo / SudoAuth）严格控制，Plain 请求绝不会拿到已准备好的特权 agent。
func poolKey(f *config.File, t *config.Target) string {
	key, err := poolKeyStrict(f, t)
	if err != nil {
		return targetBasePoolKey(f, t) + "|jump-err=" + err.Error()
	}
	return key
}

// poolKeyStrict 同 poolKey，但检测到跳板机循环引用或超过最大跳数时返回明确错误。
func poolKeyStrict(f *config.File, t *config.Target) (string, error) {
	base := targetBasePoolKey(f, t)
	visited := map[string]bool{}
	if t != nil && t.Name != "" {
		visited[t.Name] = true
	}
	hops := 0
	var jump *config.JumpSpec
	if t != nil {
		jump = t.Jump
	}
	jumpSig, err := jumpPoolKey(f, jump, visited, &hops)
	if err != nil {
		return "", err
	}
	return base + "|" + jumpSig, nil
}

func jumpPoolKey(f *config.File, j *config.JumpSpec, visited map[string]bool, hops *int) (string, error) {
	if j == nil || j.Empty() {
		return "", nil
	}
	if j.Ref == "" {
		if *hops >= config.MaxJumpHops {
			return "", fmt.Errorf("跳板机链超过上限 %d 跳", config.MaxJumpHops)
		}
		*hops++
		id := j.IdentityFile
		if f != nil && id != "" {
			id = f.LocalPath(id)
		}
		return strings.Join([]string{j.User, j.Host, fmt.Sprint(j.Port), j.Auth, id, j.HostKey, strings.TrimSpace(j.Proxy)}, ":"), nil
	}
	var segs []string
	for _, part := range config.SplitJumpRefs(j.Ref) {
		if f != nil {
			if ref, ok := f.Targets[part]; ok && ref != nil {
				if visited[part] {
					return "", fmt.Errorf("检测到跳板机循环引用（%s）", part)
				}
				if *hops >= config.MaxJumpHops {
					return "", fmt.Errorf("跳板机链超过上限 %d 跳", config.MaxJumpHops)
				}
				*hops++
				nextVisited := make(map[string]bool, len(visited)+1)
				for k, v := range visited {
					nextVisited[k] = v
				}
				nextVisited[part] = true
				sub, err := jumpPoolKey(f, ref.Jump, nextVisited, hops)
				if err != nil {
					return "", err
				}
				segs = append(segs, "ref="+part+"{"+targetBasePoolKey(f, ref)+","+sub+"}")
				continue
			}
		}
		if *hops >= config.MaxJumpHops {
			return "", fmt.Errorf("跳板机链超过上限 %d 跳", config.MaxJumpHops)
		}
		*hops++
		segs = append(segs, "raw="+part)
	}
	return strings.Join(segs, ";"), nil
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
	key, err := poolKeyStrict(e.File, t)
	if err != nil {
		return nil, nil, err
	}
	ref := refOf(e.File, t)
	meta := refMetaOf(e.File, t)
	var justDialedEnt *poolEntry
	var waitedEnt *poolEntry
	defer func() {
		if waitedEnt != nil {
			p.releaseDialWaiter(waitedEnt)
		}
	}()
	for {
		p.mu.Lock()
		if waitedEnt != nil {
			if waitedEnt.dialWaiters > 0 {
				waitedEnt.dialWaiters--
			}
			waitedEnt = nil
		}
		if p.closed {
			p.mu.Unlock()
			return nil, nil, errors.New("连接池已关闭")
		}
		ent := p.entries[key]
		if ent != nil && ent.dialing != nil { // 另一个请求正在连同一台服务器：等它的结果
			if e.Background {
				p.mu.Unlock()
				return nil, nil, ErrNotConnected
			}
			ch := ent.dialing
			ent.dialWaiters++
			waitedEnt = ent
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
		if e.Background && ent == nil {
			p.mu.Unlock()
			return nil, nil, ErrNotConnected
		}
		if ent != nil {
			ent.users++
			dialRep := ent.dialRep
			p.mu.Unlock()
			ok := ent.cn.c.Alive()
			pingSlow := false
			// 只认底层真实收到服务器回包的时间（OKWithin）：上一次因半开黑洞超时取消的请求不会推迟 okAt，必然触发快速探活；
			// 若探活期间底层仍在收包（慢速上传/下载拥塞），PingContext 返回 ErrSlow，保持连接存活不误杀。
			if ok && (ent.cn.broken.Load() || !ent.cn.c.OKWithin(reuseCheckAfter)) {
				if err := ent.cn.c.PingContext(e.ctx(), reusePingTimeout); err != nil {
					if errors.Is(err, remote.ErrCanceled) || e.ctx().Err() != nil {
						p.releaser(ent, false)()
						return nil, nil, ErrCanceled
					}
					if errors.Is(err, remote.ErrSlow) {
						pingSlow = true
					} else {
						ok = false
					}
				}
			}
			if !ok {
				p.drop(ent)
				if e.Background {
					return nil, nil, ErrNotConnected
				}
				e.Rep.Info("到 %s 的连接已断开，重新连接", ent.cn.label)
				continue
			}
			if !pingSlow {
				ent.cn.broken.Store(false)
			}
			dialRep.flushWarns(e.Rep)
			p.mu.Lock()
			p.retarget(ent, ref, meta)
			p.mu.Unlock()
			if ent != justDialedEnt {
				e.Rep.Step("连接 %s（%s，复用已有连接）", t.Name, ent.cn.label)
			}
			return ent.cn, p.releaser(ent, !e.Background), nil
		}
		// 新建：在独立拨号协程中执行，引用计数归零（所有等待方均取消或主动断开）时立即中止底层 TCP/SSH 握手。
		dialCtx, dialCancel := context.WithCancel(context.Background())
		ch := make(chan struct{})
		dialRep := &dialReporter{rep: e.Rep}
		ent = &poolEntry{
			key: key, dialing: ch, dialCancel: dialCancel, dialWaiters: 1, dialRep: dialRep,
			refs: map[poolRef]bool{}, refMeta: map[poolRef]poolRefMeta{}, credentials: poolCredentials(e.File, t),
		}
		p.entries[key] = ent
		waitedEnt = ent
		p.mu.Unlock()

		e.Rep.Step("连接 %s（%s）", t.Name, targetConnDesc(t))
		dialEng := *e
		dialEng.Ctx = dialCtx
		dialEng.Rep = dialRep
		safe.Go("连接池拨号", func() {
			defer dialCancel()
			cn, err := dialEng.dialCtx(dialCtx, t)
			p.mu.Lock()
			ent.dialErr = err
			ent.dialCancel = nil
			ent.dialing = nil
			if err != nil || ent.stale || p.closed || ent.dialWaiters <= 0 {
				if p.entries[key] == ent {
					delete(p.entries, key)
				}
				p.mu.Unlock()
				close(ch)
				if cn != nil {
					cn.close()
				}
				return
			}
			ent.cn, ent.created, ent.lastUsed = cn, time.Now(), time.Now()
			p.mu.Unlock()
			close(ch)
		})

		select {
		case <-ch:
			dialRep.detach()
			if ent.dialErr != nil {
				if e.ctx().Err() != nil {
					return nil, nil, ErrCanceled
				}
				return nil, nil, ent.dialErr
			}
			justDialedEnt = ent
			continue
		case <-e.ctx().Done():
			dialRep.detach()
			return nil, nil, ErrCanceled
		}
	}
}

func (p *Pool) releaseDialWaiter(ent *poolEntry) {
	p.mu.Lock()
	var cancel context.CancelFunc
	if ent.dialWaiters > 0 {
		ent.dialWaiters--
		if ent.dialing != nil && ent.dialWaiters == 0 {
			ent.stale = true
			if p.entries[ent.key] == ent {
				delete(p.entries, ent.key)
			}
			cancel = ent.dialCancel
		}
	}
	p.mu.Unlock()
	if cancel != nil {
		cancel()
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
			dead := ent.cn == nil || ent.cn.c == nil || !ent.cn.c.Alive()
			healthy := !dead && !ent.cn.broken.Load()
			if used && healthy {
				ent.lastUsed = time.Now()
			}
			// 连接已断死时立即从池索引中摘除，避免并发请求或本请求紧接着 reconnect() 再次命中死条目并重复打印断连提示。
			if dead {
				ent.stale = true
				if p.entries[ent.key] == ent {
					delete(p.entries, ent.key)
				}
			}
			if ent.users == 0 && (ent.stale || dead) {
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
	if p.entries[ent.key] == ent {
		delete(p.entries, ent.key)
	}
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
		if ent.dialCancel != nil {
			go ent.dialCancel()
		}
		if p.entries[ent.key] == ent {
			delete(p.entries, ent.key)
		}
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

func targetConnDesc(t *config.Target) string {
	s := fmt.Sprintf("%s@%s:%d", t.User, t.Host, t.Port)
	p := config.MaskProxyURL(t.Proxy)
	hasJump := !t.Jump.Empty()
	switch {
	case p != "" && hasJump:
		return s + "，经 代理 " + p + " → 跳板机 " + t.Jump.String()
	case hasJump:
		return s + "，经 跳板机 " + t.Jump.String()
	case p != "":
		return s + "，经 代理 " + p
	}
	return s
}

func poolCredentials(f *config.File, t *config.Target) []string {
	var accounts []string
	seen := map[string]bool{}
	add := func(acc string) {
		if acc != "" && !seen[acc] {
			seen[acc] = true
			accounts = append(accounts, acc)
		}
	}
	var walk func(cur *config.Target, visited map[string]bool, depth int)
	walk = func(cur *config.Target, visited map[string]bool, depth int) {
		if cur == nil || depth > config.MaxJumpHops {
			return
		}
		port := cur.Port
		if port == 0 {
			port = 22
		}
		user := cur.User
		if user == "" {
			user = "root"
		}
		add(secret.SudoAccount(user, cur.Host, port))
		if cur.Auth == "password" {
			add(secret.PasswordAccount(user, cur.Host, port))
		} else if key := identity(f, cur); key != "" {
			add(secret.PassphraseAccount(key))
		} else if home, err := os.UserHomeDir(); err == nil {
			for _, key := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
				add(secret.PassphraseAccount(filepath.Join(home, ".ssh", key)))
			}
		}
		j := cur.Jump
		if j == nil || j.Empty() || depth >= config.MaxJumpHops {
			return
		}
		if j.Ref == "" {
			jt := &config.Target{
				Name: "jump-" + j.Host, Host: j.Host, Port: j.Port, User: j.User,
				Auth: j.Auth, IdentityFile: j.IdentityFile,
			}
			if jt.Port == 0 {
				jt.Port = 22
			}
			if jt.User == "" {
				jt.User = "root"
			}
			if jt.Auth == "" {
				jt.Auth = "key"
			}
			walk(jt, visited, depth+1)
			return
		}
		for _, part := range config.SplitJumpRefs(j.Ref) {
			if f != nil {
				if ref, ok := f.Targets[part]; ok && ref != nil && !visited[part] {
					nextVisited := make(map[string]bool, len(visited)+1)
					for k, v := range visited {
						nextVisited[k] = v
					}
					nextVisited[part] = true
					walk(ref, nextVisited, depth+1)
					continue
				}
			}
			u, h, pt, _, err := config.ParseJumpRef(part)
			if err != nil {
				continue
			}
			if h == "" {
				h = part
			}
			if u == "" {
				u = "root"
			}
			if pt == 0 {
				pt = 22
			}
			walk(&config.Target{Name: "jump-" + h, Host: h, Port: pt, User: u, Auth: "key"}, visited, depth+1)
		}
	}
	walk(t, map[string]bool{t.Name: true}, 0)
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

// liveConn 返回池中当前已建立且存活的对应连接（只读查看，不拨号、不增加引用计数）。
func (p *Pool) liveConn(f *config.File, t *config.Target) *conn {
	if p == nil || t == nil {
		return nil
	}
	key, err := poolKeyStrict(f, t)
	if err != nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ent := p.entries[key]
	if ent == nil || ent.dialing != nil || ent.stale || ent.cn == nil || ent.cn.c == nil || !ent.cn.c.Alive() {
		return nil
	}
	return ent.cn
}

// Disconnect 断开目标当前的连接；返回是否有连接被断开。
func (p *Pool) Disconnect(f *config.File, t *config.Target) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	ent := p.entries[poolKey(f, t)]
	if ent == nil || ent.stale {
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

// Close 关闭全部连接并停止后台检查（ferry serve 退出时）；先取消在途拨号并短暂等待在途异步审计写完。
func (p *Pool) Close() {
	p.mu.Lock()
	p.closed = true
	var cancels []context.CancelFunc
	for _, ent := range p.entries {
		ent.stale = true
		if ent.dialCancel != nil {
			cancels = append(cancels, ent.dialCancel)
			ent.dialCancel = nil
		}
	}
	p.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	p.once.Do(func() { close(p.quit) })
	done := make(chan struct{})
	go func() { p.auditWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	p.mu.Lock()
	var conns []*conn
	for _, ent := range p.entries {
		ent.stale = true
		if ent.dialCancel != nil {
			go ent.dialCancel()
			ent.dialCancel = nil
		}
		if ent.cn != nil {
			conns = append(conns, ent.cn)
		}
	}
	p.entries = map[string]*poolEntry{}
	p.mu.Unlock()
	for _, cn := range conns {
		cn.close()
	}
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
			if ent.dialing != nil || ent.dialWaiters > 0 || ent.users > 0 {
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
		if sp := ent.cn.speedExtraLocalPorts(); len(sp) > 0 {
			extraPorts = append(append([]int(nil), extraPorts...), sp...)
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
