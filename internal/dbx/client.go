package dbx

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/secret"
)

// Tunnel 经服务器转发（engine.Tunnel）。
type Tunnel interface {
	Dial(ctx context.Context, addr string) (net.Conn, error)
	Alive() bool
	Close()
	ContainerAddr(ctx context.Context, container string, port int) (string, error)
}

// OpenTunnel 连上 Via 指定的服务器。
type OpenTunnel func(v *Via) (Tunnel, error)

// IdleClose 连接空闲这么久后关闭（桌面版里；命令行每次用完就关）。
const IdleClose = 10 * time.Minute

const dialTimeout = 15 * time.Second

// Client 一个数据库连接打开着的状态：各个库的连接池、查询窗口的会话、经服务器时的通道。
type Client struct {
	Conn     Conn
	key      string
	connKey  string // 不含密码的连接配置摘要（用于已打开连接的快速复用校验）
	password string
	tn       Tunnel
	addr     string // 实际连的地址（容器时是查到的容器 IP）
	dmRoute  string // 达梦驱动拨号时使用的地址键

	mu              sync.Mutex
	dbs             map[string]*sql.DB
	sessions        map[string]*session
	expiredSessions map[string]bool // 意外断开后保留失效标记，直到窗口显式关闭
	tiCache         map[string]cachedTableInfo
	users           int
	lastUsed        time.Time
	closed          bool
	// stale 已经换成新的了（改了连接、通道断了）：没人用了就关掉
	stale   bool
	Version string
	// Encrypted 连接加密了（TLS；经 SSH 的不算）
	Encrypted bool

	// Redis：各个库的连接池、命令行窗口的连接、命令是否只读（COMMAND INFO 查过的）
	rdbs              map[int]*redis.Client
	rcluster          *redis.ClusterClient
	rsess             map[string]*rsession
	rcmdRO            map[string]bool
	redisCluster      bool
	mongo             *mongo.Client
	mongoTransactions bool
	// 远程 SQLite 经 SSH 拉取的本机只读临时快照路径（关闭连接时自动清理）
	sqliteTemp string
	// Oracle MySQL 不支持 MariaDB 的 @@in_transaction 变量，首次探测到 Error 1193 后缓存，改走 SET TRANSACTION 探测。
	noInTxVar atomic.Bool
}

type cachedTableInfo struct {
	info *TableInfo
	at   time.Time
}

// tunnelProber 可选的通道探活能力（engine.Tunnel 实现），用于休眠/断网后在几秒内发现半开死隧道。
type tunnelProber interface {
	EnsureAlive(ctx context.Context) bool
}

func tunnelEnsureAlive(ctx context.Context, tn Tunnel) bool {
	if tn == nil {
		return true
	}
	if !tn.Alive() {
		return false
	}
	if p, ok := tn.(tunnelProber); ok {
		return p.EnsureAlive(ctx)
	}
	return true
}

// TunnelAlive 返回底层 SSH 隧道当前是否存活（无隧道时返回 true）。
func (cl *Client) TunnelAlive() bool {
	return cl.tn == nil || cl.tn.Alive()
}

// EnsureTunnelAlive 复核底层 SSH 隧道是否可用（支持休眠唤醒快速探活）。
func (cl *Client) EnsureTunnelAlive(ctx context.Context) bool {
	return tunnelEnsureAlive(ctx, cl.tn)
}

// sessionPingInterval 查询窗口会话刚使用过不久时跳过前置 Ping（省 1 次 RTT），超时后再先 Ping 探活。
var sessionPingInterval = 30 * time.Second

type session struct {
	// 会话内已建立事务或变更选库、变量等上下文，断线后不能透明重放。
	stateful bool
	sem      chan struct{} // 容量 1 的可取消会话互斥信号量，防止慢查询阻塞后续请求无法取消
	db       string
	conn     *sql.Conn
	id       string // 这条连接在数据库里的编号（停止语句时用，见 connID）
	rev      uint64 // 会话状态版本：每次执行改会话状态/事务的语句递增
	lastUsed time.Time
}

func newSession(db string, conn *sql.Conn, id string) *session {
	return &session{sem: make(chan struct{}, 1), db: db, conn: conn, id: id, rev: nextSessionRev(), lastUsed: time.Now()}
}

func (s *session) lock(ctx context.Context) error {
	if ctx == nil {
		s.sem <- struct{}{}
		return nil
	}
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *session) tryLock() bool {
	select {
	case s.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *session) unlock() {
	<-s.sem
}

// Manager 打开着的连接。桌面版（ferry serve）里请求之间复用；命令行下用完就关。
type Manager struct {
	mu      sync.Mutex
	clients map[string]*Client // 连接 ID → 状态
	// opening 正在打开的连接：同一个连接同时来的请求等它打开完再复用（不然后一个会把前一个正在用的关掉）
	opening         map[string]chan struct{}
	expiredSessions map[string]map[string]bool // 客户端整体回收后按连接 ID 转交新实例
	gen             uint64                     // 全量失效代次：防止 InvalidateAll/Close("") 期间并发 connect 完的连接再被回填缓存
	keep            bool
	once            sync.Once
}

// Default ferry serve 和命令行共用；serve 启动时调 Default.Keep()。
var Default = &Manager{clients: map[string]*Client{}}

// Keep 请求之间留着连接，空闲 IdleClose 后关闭。
func (m *Manager) Keep() {
	m.mu.Lock()
	m.keep = true
	m.mu.Unlock()
	m.once.Do(func() { safe.Go("关闭空闲的数据库连接", m.reap) })
}

func (m *Manager) reap() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for range t.C {
		m.reapIdle()
	}
}

func (m *Manager) reapIdle() {
	var (
		expiredConns   []*sql.Conn
		expiredRSess   []*rsession
		expiredClients []*Client
	)
	m.mu.Lock()
	for id, c := range m.clients {
		c.mu.Lock()
		idle := c.users == 0 && time.Since(c.lastUsed) > IdleClose
		dead := c.users == 0 && c.tn != nil && !c.tn.Alive()
		// 查询窗口的会话单独按空闲时间关（正在执行查询或导出的活跃会话不回收），
		// 且严禁在持锁期间调用 s.conn.Close()，避免与 stopStmt -> cl.pool -> cl.mu 发生锁顺序死锁。
		for sid, s := range c.sessions {
			if (idle || dead || time.Since(s.lastUsed) > IdleClose) && s.tryLock() {
				if s.stateful {
					c.expireSessionLocked(sid)
				}
				delete(c.sessions, sid)
				expiredConns = append(expiredConns, s.conn)
				s.unlock()
			}
		}
		for sid, s := range c.rsess {
			if (idle || dead || time.Since(s.lastUsed) > IdleClose) && s.tryLock() {
				delete(c.rsess, sid)
				expiredRSess = append(expiredRSess, s)
				s.unlock()
			}
		}
		if idle || dead {
			m.preserveSessionsLocked(id, c)
		}
		c.mu.Unlock()
		if idle || dead {
			delete(m.clients, id)
			expiredClients = append(expiredClients, c)
		}
	}
	m.mu.Unlock()
	for _, conn := range expiredConns {
		_ = conn.Close()
	}
	for _, rs := range expiredRSess {
		rs.close()
	}
	for _, c := range expiredClients {
		c.close()
	}
}

func clientKey(c *Conn, password string) string {
	b, _ := json.Marshal(c)
	h := sha256.Sum256(append(b, []byte("\x00"+password)...))
	return hex.EncodeToString(h[:])
}

// ApprovalKey 绑定确认框所展示的连接配置和实际执行，避免确认期间连接被改到另一台库。
func (c *Conn) ApprovalKey() string { return clientKey(c, "") }

func (cl *Client) expireSessionLocked(sid string) {
	if cl.expiredSessions == nil {
		cl.expiredSessions = make(map[string]bool)
	}
	cl.expiredSessions[sid] = true
}

// 调用方依次持有 m.mu、cl.mu。不能在这里等待会话锁。正在运行的语句
// 可能已经开始事务，连接更换后必须让窗口重新确认，不能透明地切到自动提交。
func (m *Manager) preserveSessionsLocked(id string, cl *Client) {
	cl.stale = true
	for sid, s := range cl.sessions {
		if !s.tryLock() {
			cl.expireSessionLocked(sid)
			continue
		}
		if s.stateful {
			cl.expireSessionLocked(sid)
		}
		s.unlock()
	}
	if len(cl.expiredSessions) == 0 {
		return
	}
	if m.expiredSessions == nil {
		m.expiredSessions = make(map[string]map[string]bool)
	}
	if existing := m.expiredSessions[id]; existing != nil {
		maps.Copy(existing, cl.expiredSessions)
	} else {
		m.expiredSessions[id] = cl.expiredSessions
	}
	cl.expiredSessions = nil
}

// cloneExpiredSessionsLocked 在持有 m.mu 期间深拷贝该连接的失效会话墓碑（合并待认领与当前缓存实例已认领的墓碑，不删除原记录）。
func (m *Manager) cloneExpiredSessionsLocked(id string) map[string]bool {
	var out map[string]bool
	if exp := m.expiredSessions[id]; len(exp) > 0 {
		out = maps.Clone(exp)
	}
	if cur := m.clients[id]; cur != nil {
		cur.mu.Lock()
		if len(cur.expiredSessions) > 0 {
			if out == nil {
				out = maps.Clone(cur.expiredSessions)
			} else {
				maps.Copy(out, cur.expiredSessions)
			}
		}
		cur.mu.Unlock()
	}
	return out
}

func (m *Manager) removeClientLocked(id string, c *Client) {
	c.mu.Lock()
	m.preserveSessionsLocked(id, c)
	delete(m.clients, id)
	c.mu.Unlock()
}

// Retire 将仍挂载在缓存中的指定连接实例淘汰（避免误删并发新建的新连接），待无引用时关闭。
func (m *Manager) Retire(id string, target *Client) {
	if id == "" || target == nil {
		return
	}
	m.mu.Lock()
	matched := m.clients[id] == target
	if matched {
		m.removeClientLocked(id, target)
	}
	m.mu.Unlock()
	if matched {
		target.retire()
	}
}

// OpenCached 若连接已打开且配置未变（且没有通过环境变量传入不同的新密码），直接复用，避免每次请求重复查系统凭据库或读配置。
func (m *Manager) OpenCached(c *Conn, envPassword string) (*Client, func(), bool) {
	return m.OpenCachedContext(context.Background(), c, envPassword)
}

// OpenCachedContext 同 OpenCached，并在锁外用 ctx 复核底层 SSH 隧道探活，避免休眠/VPN 断线后复用到半开死隧道。
func (m *Manager) OpenCachedContext(ctx context.Context, c *Conn, envPassword string) (*Client, func(), bool) {
	if c == nil || c.ID == "" {
		return nil, nil, false
	}
	ck := c.ApprovalKey()
	m.mu.Lock()
	if !m.keep {
		m.mu.Unlock()
		return nil, nil, false
	}
	cl := m.clients[c.ID]
	if cl == nil || cl.connKey != ck || (cl.tn != nil && !cl.tn.Alive()) ||
		(envPassword != "" && cl.password != envPassword) ||
		(envPassword == "" && !c.SavePassword && c.Software == "" && cl.password != "") {
		m.mu.Unlock()
		return nil, nil, false
	}
	cl.mu.Lock()
	cl.users++
	cl.mu.Unlock()
	m.mu.Unlock()
	rel := m.releaser(cl)
	if cl.tn != nil && !tunnelEnsureAlive(ctx, cl.tn) {
		m.Retire(c.ID, cl)
		rel()
		return nil, nil, false
	}
	return cl, rel, true
}

// Open 取得打开着的连接（复用或新建）；用完调用 release。
func (m *Manager) Open(ctx context.Context, c *Conn, password string, open OpenTunnel) (*Client, func(), error) {
	key := clientKey(c, password)
	m.mu.Lock()
	entryGen := m.gen
	m.mu.Unlock()
	for {
		m.mu.Lock()
		if m.gen != entryGen {
			// 等待或进入前已发生全量/凭据失效：本次请求独立建连完成当前操作，不读取也不污染新缓存，
			// 但必须深拷贝该连接的 expiredSessions 墓碑，防止断线事务窗口静默落回自动提交。
			expired := m.cloneExpiredSessionsLocked(c.ID)
			m.mu.Unlock()
			cl, err := connect(ctx, c, key, password, open)
			if err != nil {
				return nil, nil, err
			}
			m.mu.Lock()
			if cur := m.cloneExpiredSessionsLocked(c.ID); len(cur) > 0 {
				if expired == nil {
					expired = cur
				} else {
					maps.Copy(expired, cur)
				}
			}
			m.mu.Unlock()
			if len(expired) > 0 {
				cl.mu.Lock()
				cl.expiredSessions = expired
				cl.mu.Unlock()
			}
			return cl, func() { cl.close() }, nil
		}
		if ch := m.opening[c.ID]; ch != nil {
			m.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		cl := m.clients[c.ID]
		if cl != nil && (cl.key != key || (cl.tn != nil && !cl.tn.Alive())) {
			m.removeClientLocked(c.ID, cl)
			cl.retire()
			cl = nil
		}
		if cl != nil {
			cl.mu.Lock()
			cl.users++
			cl.mu.Unlock()
			m.mu.Unlock()
			rel := m.releaser(cl)
			if cl.tn != nil && !tunnelEnsureAlive(ctx, cl.tn) {
				m.Retire(c.ID, cl)
				rel()
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				continue
			}
			return cl, rel, nil
		}
		if !m.keep {
			m.mu.Unlock()
			cl, err := connect(ctx, c, key, password, open)
			if err != nil {
				return nil, nil, err
			}
			return cl, func() { cl.close() }, nil
		}
		ch := make(chan struct{})
		if m.opening == nil {
			m.opening = map[string]chan struct{}{}
		}
		m.opening[c.ID] = ch
		m.mu.Unlock()

		cl, err := connect(ctx, c, key, password, open)
		m.mu.Lock()
		delete(m.opening, c.ID)
		close(ch)
		invalidated := false
		if err == nil {
			if m.gen != entryGen {
				invalidated = true
				if expired := m.cloneExpiredSessionsLocked(c.ID); len(expired) > 0 {
					cl.expiredSessions = expired
				}
			} else {
				if old := m.clients[c.ID]; old != nil {
					m.removeClientLocked(c.ID, old)
					old.retire()
				}
				cl.expiredSessions = m.expiredSessions[c.ID]
				delete(m.expiredSessions, c.ID)
				m.clients[c.ID] = cl
			}
		}
		m.mu.Unlock()
		if err != nil {
			return nil, nil, err
		}
		if invalidated {
			return cl, func() { cl.close() }, nil
		}
		return cl, m.releaser(cl), nil
	}
}

// connect 新建连接：经服务器时先打开通道，再连一次数据库（密码不对、连不上时现在就报错）。
func connect(ctx context.Context, c *Conn, key, password string, open OpenTunnel) (*Client, error) {
	cl := &Client{Conn: *c, key: key, connKey: c.ApprovalKey(), password: password, dbs: map[string]*sql.DB{}, sessions: map[string]*session{}, users: 1, lastUsed: time.Now()}
	if c.Kind != SQLite {
		cl.addr = c.Addr()
	}
	if c.Via != nil {
		if open == nil {
			return nil, errors.New("经服务器连时需要提供 SSH 通道工厂")
		}
		tn, err := open(c.Via)
		if err != nil {
			return nil, err
		}
		cl.tn = tn
		if c.Kind == SQLite {
			cl.Conn.ReadOnly = true
			if err := cl.fetchRemoteSQLiteLocked(ctx); err != nil {
				cl.close()
				return nil, err
			}
		} else if c.Container != "" {
			addr, err := tn.ContainerAddr(ctx, c.Container, c.Port)
			if err != nil {
				tn.Close()
				return nil, err
			}
			cl.addr = addr
		}
	}
	var err error
	switch c.Kind {
	case Redis:
		err = cl.redisPing(ctx)
	case MongoDB:
		err = cl.openMongo(ctx)
	default:
		var db *sql.DB
		if db, err = cl.DB(ctx, ""); err == nil {
			err = pingVersion(ctx, cl, db)
		}
	}
	if err != nil {
		cl.close()
		return nil, err
	}
	return cl, nil
}

func pingVersion(ctx context.Context, cl *Client, db *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout+5*time.Second)
	defer cancel()
	var v string
	query := "SELECT VERSION()"
	switch cl.Conn.Kind {
	case SQLServer:
		query = "SELECT CONVERT(nvarchar(128), SERVERPROPERTY('ProductVersion'))"
	case SQLite:
		query = "SELECT sqlite_version() WHERE (SELECT count(*) FROM main.sqlite_schema) >= 0"
	case Dameng:
		query = "SELECT BANNER FROM V$VERSION WHERE ROWNUM = 1"
	}
	if err := db.QueryRowContext(ctx, query).Scan(&v); err != nil {
		return cl.explain(err)
	}
	switch cl.Conn.Kind {
	case SQLServer:
		v = "SQL Server " + v
	case SQLite:
		v = "SQLite " + v
	case ClickHouse:
		v = "ClickHouse " + v
	}
	cl.Version = v
	cl.checkEncrypted(ctx, db)
	return nil
}

func (m *Manager) releaser(cl *Client) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			cl.mu.Lock()
			cl.users--
			cl.lastUsed = time.Now()
			gone := cl.stale && cl.users == 0
			cl.mu.Unlock()
			if gone {
				cl.close()
			}
		})
	}
}

// Close 关闭这个连接打开着的一切（改了、删了连接，或用户点了断开），包括 AI 用单独账号打开的（ID#ai）。id 为空时全部关闭。
func (m *Manager) Close(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	for k := range m.expiredSessions {
		if id == "" || k == id || strings.HasPrefix(k, id+"#") {
			delete(m.expiredSessions, k)
		}
	}
	for k, c := range m.clients {
		if id == "" || k == id || strings.HasPrefix(k, id+"#") {
			delete(m.clients, k)
			c.close()
		}
	}
}

// InvalidateAll 清空已缓存连接使后续请求重新验证凭据，但对正在执行的查询仅做 retire（待当前操作结束后自动关闭），
// 不中断进行中的操作，同时推进 gen 防止并发建立中的连接回填缓存。
func (m *Manager) InvalidateAll() {
	m.mu.Lock()
	m.gen++
	toRetire := make([]*Client, 0, len(m.clients))
	for k, c := range m.clients {
		m.removeClientLocked(k, c)
		toRetire = append(toRetire, c)
	}
	m.mu.Unlock()
	for _, c := range toRetire {
		c.retire()
	}
}

// CloseByCredential 系统凭据被删除或变更时，关闭受影响的缓存数据库连接。
func (m *Manager) CloseByCredential(account string) {
	if rest, ok := strings.CutPrefix(account, secret.KindDB+":"); ok {
		id, _, _ := strings.Cut(rest, ":")
		if id != "" {
			m.Close(id)
		}
		return
	}
	if !strings.HasPrefix(account, secret.KindSoftware+":") {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	for k, c := range m.clients {
		if c.Conn.Software != "" {
			delete(m.clients, k)
			c.close()
		}
	}
}

// Opened 打开着的连接 ID。
func (m *Manager) Opened() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []string{}
	for k := range m.clients {
		out = append(out, k)
	}
	return out
}

// CloseSession 关闭查询窗口的会话。
func (m *Manager) CloseSession(id, sid string) {
	m.mu.Lock()
	if expired := m.expiredSessions[id]; expired != nil {
		delete(expired, sid)
		if len(expired) == 0 {
			delete(m.expiredSessions, id)
		}
	}
	cl := m.clients[id]
	if cl == nil {
		m.mu.Unlock()
		return
	}
	cl.mu.Lock()
	m.mu.Unlock()
	delete(cl.expiredSessions, sid)
	s := cl.sessions[sid]
	if s != nil {
		delete(cl.sessions, sid)
	}
	rs := cl.rsess[sid]
	if rs != nil {
		delete(cl.rsess, sid)
	}
	cl.mu.Unlock()
	if s != nil {
		_ = s.conn.Close()
	}
	if rs != nil {
		rs.close()
	}
}

// retire 已经换成新的了：没人在用就现在关，有人在用就等用完再关。
func (cl *Client) retire() {
	cl.mu.Lock()
	cl.stale = true
	idle := cl.users == 0
	cl.mu.Unlock()
	if idle {
		cl.close()
	}
}

func (cl *Client) close() {
	cl.mu.Lock()
	if cl.closed {
		cl.mu.Unlock()
		return
	}
	cl.closed = true
	sessions := cl.sessions
	cl.sessions = nil
	dbs := cl.dbs
	cl.dbs = nil
	dmRoute := cl.dmRoute
	cl.dmRoute = ""
	rsess := cl.rsess
	cl.rsess = nil
	rdbs := cl.rdbs
	cl.rdbs = nil
	rcluster := cl.rcluster
	cl.rcluster = nil
	mongoCl := cl.mongo
	cl.mongo = nil
	tn := cl.tn
	cl.tn = nil
	sqliteTemp := cl.sqliteTemp
	cl.sqliteTemp = ""
	cl.mu.Unlock()

	for _, s := range sessions {
		_ = s.conn.Close()
	}
	for _, db := range dbs {
		_ = db.Close()
	}
	if dmRoute != "" {
		dmRoutes.Delete(dmRoute)
	}
	for _, s := range rsess {
		s.close()
	}
	for _, r := range rdbs {
		_ = r.Close()
	}
	if rcluster != nil {
		_ = rcluster.Close()
	}
	if mongoCl != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = mongoCl.Disconnect(ctx)
	}
	if tn != nil {
		tn.Close()
	}
	if sqliteTemp != "" {
		removeSQLiteTemp(sqliteTemp)
	}
}

func (cl *Client) dial(ctx context.Context) (net.Conn, error) {
	return cl.dialAddr(ctx, cl.addr)
}

func (cl *Client) dialAddr(ctx context.Context, addr string) (net.Conn, error) {
	if cl.tn != nil {
		c, err := cl.tn.Dial(ctx, addr)
		if err != nil {
			return nil, err
		}
		return withDeadlines(c), nil
	}
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(ctx, "tcp", addr)
}

// withDeadlines 经 SSH 转发的连接不支持读写超时（SetDeadline 报 ssh: tcpChan: deadline not supported），
// go-redis 设超时失败就不用这个连接。中间接一个 net.Pipe（支持超时）、两头对拷：超时照常生效，
// 超时后客户端关掉连接，对拷的两头也跟着关。
func withDeadlines(c net.Conn) net.Conn {
	if c.SetDeadline(time.Time{}) == nil {
		return c
	}
	a, b := net.Pipe()
	safe.Go("数据库连接对拷", func() {
		io.Copy(c, b)
		c.Close()
		b.Close()
	})
	safe.Go("数据库连接对拷", func() {
		io.Copy(b, c)
		b.Close()
		c.Close()
	})
	return &pipeConn{Conn: a, local: c.LocalAddr(), remote: c.RemoteAddr()}
}

// pipeConn 地址用原来连接的（net.Pipe 的地址是 pipe）。
type pipeConn struct {
	net.Conn
	local, remote net.Addr
}

func (p *pipeConn) LocalAddr() net.Addr  { return p.local }
func (p *pipeConn) RemoteAddr() net.Addr { return p.remote }

// 每个库按用途分开连接池：
//   - 普通的（浏览表、读结构、AI 查询……）：用完就还，最多 4 条；
//   - 查询窗口的会话：一个窗口一直占一条（USE、SET、事务都留在上面），关掉窗口时这条连接也关掉，
//     不还给别人用（不然别的请求会拿到切过库、改过会话变量的连接）；
//   - 停止语句（KILL QUERY、pg_cancel_backend）：查询窗口、普通的池都占满时也要能马上停。
//   - 导入 SQL 文件：脚本可以修改会话状态，执行完关闭连接。
type poolRole int

const (
	rolePlain poolRole = iota
	roleSession
	roleControl
	roleRead
	roleImport
)

// maxSessionsPerDB 一个库最多同时开着几个查询窗口的会话。
const maxSessionsPerDB = 8

// DB 某个库的连接池；name 为空时用连接的默认库。
func (cl *Client) DB(ctx context.Context, name string) (*sql.DB, error) {
	return cl.pool(name, rolePlain)
}

// pool 某个库某种用途的连接池（见 poolRole）。
func (cl *Client) pool(name string, role poolRole) (*sql.DB, error) {
	name = cl.databaseName(name)
	key := name
	if role != rolePlain {
		key = name + "\x00" + strconv.Itoa(int(role))
	}
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if cl.closed {
		return nil, errors.New("连接已关闭，请重试")
	}
	if db := cl.dbs[key]; db != nil {
		return db, nil
	}
	if cl.Conn.Kind == Redis || cl.Conn.Kind == MongoDB {
		return nil, errors.New("这个连接不支持 SQL")
	}
	var db *sql.DB
	switch cl.Conn.Kind {
	case MySQL:
		cfg := mysql.NewConfig()
		cfg.User = cl.Conn.User
		cfg.Passwd = cl.password
		cfg.Net = "tcp"
		cfg.Addr = cl.addr
		cfg.DBName = name
		cfg.Timeout = dialTimeout
		cfg.InterpolateParams = true
		cfg.ClientFoundRows = true // UPDATE 的影响行数按匹配到的行算（值没变也算 1 行）
		cfg.AllowNativePasswords = true
		switch cl.tlsMode() {
		case tlsPrefer:
			cfg.TLS, cfg.AllowFallbackToPlaintext = cl.tlsConfig(), true
		case TLSRequire, TLSVerify:
			cfg.TLS = cl.tlsConfig()
		}
		// 明文密码只在 SSH 通道里、一定加密时允许
		cfg.AllowCleartextPasswords = cl.tn != nil || cl.tlsMode() == TLSRequire || cl.tlsMode() == TLSVerify
		// go-sql-driver/mysql 默认在握手包里协商 utf8mb4_general_ci（defaultCollationID = 45），
		// 不必再调用 mysql.Charset 额外发一次 SET NAMES utf8mb4 往返。
		cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return cl.dial(ctx) }
		cn, err := mysql.NewConnector(cfg)
		if err != nil {
			return nil, err
		}
		db = sql.OpenDB(cn)
	case Postgres, Kingbase:
		if name == "" {
			name = "postgres"
		}
		host, port, _ := net.SplitHostPort(cl.addr)
		cfg, err := pgx.ParseConfig("")
		if err != nil {
			return nil, err
		}
		cfg.Host = host
		fmt.Sscan(port, &cfg.Port)
		cfg.User = cl.Conn.User
		cfg.Password = cl.password
		cfg.Database = name
		cfg.ConnectTimeout = dialTimeout
		cfg.TLSConfig = nil
		cfg.Fallbacks = nil
		switch cl.tlsMode() {
		case tlsPrefer: // 先试加密，数据库不支持时不加密再连
			cfg.TLSConfig = cl.tlsConfig()
			cfg.Fallbacks = []*pgconn.FallbackConfig{{Host: cfg.Host, Port: cfg.Port}}
		case TLSRequire, TLSVerify:
			cfg.TLSConfig = cl.tlsConfig()
		}
		cfg.RuntimeParams = map[string]string{"application_name": "Ferry"}
		cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
		cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return cl.dial(ctx) }
		cfg.LookupFunc = func(ctx context.Context, host string) ([]string, error) { return []string{host}, nil }
		db = stdlib.OpenDB(*cfg)
	case SQLServer, SQLite, ClickHouse, Dameng:
		var err error
		readOnly := cl.Conn.ReadOnly || role == roleRead
		switch cl.Conn.Kind {
		case SQLServer:
			db, err = cl.sqlServerPool(name)
		case SQLite:
			file := cl.Conn.File
			if cl.sqliteTemp != "" {
				file = cl.sqliteTemp
				readOnly = true
			}
			db, err = openSQLite(file, name, readOnly)
		case ClickHouse:
			db = cl.clickHousePool(name, readOnly)
		case Dameng:
			db, err = cl.damengPool(name)
		}
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("不支持的数据库种类 %q", cl.Conn.Kind)
	}
	switch role {
	case roleSession:
		db.SetMaxOpenConns(maxSessionsPerDB)
		db.SetMaxIdleConns(0) // 会话关了连接就关
	case roleImport:
		db.SetMaxOpenConns(16)
		db.SetMaxIdleConns(0)
	case roleControl:
		db.SetMaxOpenConns(2)
		db.SetMaxIdleConns(1)
		db.SetConnMaxIdleTime(time.Minute)
	default:
		// 打开表时 rows（1 条）+ TableInfo（最多 4 条并发查询）瞬时需要 5 条连接；
		// 空闲上限与最大连接数对齐，避免每次并发查完元数据后立刻销毁连接、下次刷新重新握手建连。
		db.SetMaxOpenConns(5)
		if cl.Conn.Kind == Dameng && role == roleRead {
			// dm 驱动在回滚后可能未重置客户端侧 ReadOnly 缓存，只读池不复用空闲连接。
			db.SetMaxIdleConns(0)
		} else {
			db.SetMaxIdleConns(5)
			db.SetConnMaxIdleTime(5 * time.Minute)
		}
	}
	cl.dbs[key] = db
	return db, nil
}

func (cl *Client) databaseName(name string) string {
	if name == "" {
		name = cl.Conn.Database
	}
	if name != "" {
		return name
	}
	switch cl.Conn.Kind {
	case SQLServer:
		return "master"
	case SQLite:
		return "main"
	case ClickHouse:
		return "default"
	case Dameng:
		return dmDatabase
	case Kingbase:
		return "test"
	}
	return ""
}

func (cl *Client) tableInfoKey(dbName, schema, table string) string {
	dbName = cl.databaseName(dbName)
	if cl.Conn.Kind != MySQL && cl.Conn.Kind != ClickHouse && schema == "" {
		switch cl.Conn.Kind {
		case SQLServer:
			schema = "dbo"
		case SQLite:
			schema = "main"
		case Dameng:
			schema = ""
		default:
			schema = "public"
		}
	}
	return dbName + "\x00" + schema + "\x00" + table
}

func (cl *Client) cachedTableInfo(dbName, schema, table string, ttl time.Duration) (*TableInfo, bool) {
	if ttl <= 0 {
		return nil, false
	}
	key := cl.tableInfoKey(dbName, schema, table)
	cl.mu.Lock()
	defer cl.mu.Unlock()
	entry, ok := cl.tiCache[key]
	if !ok || time.Since(entry.at) > ttl {
		return nil, false
	}
	return entry.info, true
}

func (cl *Client) cacheTableInfo(dbName, schema, table string, ti *TableInfo) {
	if ti == nil {
		return
	}
	key := cl.tableInfoKey(dbName, schema, table)
	cl.mu.Lock()
	if cl.tiCache == nil {
		cl.tiCache = map[string]cachedTableInfo{}
	}
	cl.tiCache[key] = cachedTableInfo{info: ti, at: time.Now()}
	cl.mu.Unlock()
}

func (cl *Client) invalidateTableInfo(dbName string) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if len(cl.tiCache) == 0 {
		return
	}
	if dbName == "" {
		clear(cl.tiCache)
		return
	}
	prefix := cl.databaseName(dbName) + "\x00"
	for k := range cl.tiCache {
		if strings.HasPrefix(k, prefix) {
			delete(cl.tiCache, k)
		}
	}
}

// Session 查询窗口的会话（同一个窗口里的语句用同一条连接：USE、SET、事务都保留）。sid 为空时临时取一条。
func (cl *Client) Session(ctx context.Context, sid, dbName string) (*sql.Conn, func(), error) {
	conn, release, _, err := cl.acquireSession(ctx, sid, dbName)
	return conn, release, err
}

func (cl *Client) acquireSession(ctx context.Context, sid, dbName string) (*sql.Conn, func(), bool, error) {
	conn, _, release, skippedPing, err := cl.acquireSessionRef(ctx, sid, dbName)
	return conn, release, skippedPing, err
}

var errSessionExpired = errors.New("查询会话已断开，未提交的事务和会话状态可能已丢失。请核实数据后关闭此查询窗口并新建窗口")

func (cl *Client) acquireSessionRef(ctx context.Context, sid, dbName string) (*sql.Conn, *session, func(), bool, error) {
	if sid == "" {
		db, err := cl.DB(ctx, dbName)
		if err != nil {
			return nil, nil, nil, false, err
		}
		c, err := db.Conn(ctx)
		if err != nil {
			return nil, nil, nil, false, cl.explain(err)
		}
		return c, nil, func() { _ = c.Close() }, false, nil
	}
	dbKey := cl.databaseName(dbName)
	cl.mu.Lock()
	if cl.closed {
		cl.mu.Unlock()
		return nil, nil, nil, false, errors.New("连接已关闭")
	}
	if cl.stale || cl.expiredSessions[sid] {
		cl.mu.Unlock()
		return nil, nil, nil, false, errSessionExpired
	}
	s := cl.sessions[sid]
	if s != nil && s.db != dbKey {
		delete(cl.sessions, sid)
		cl.mu.Unlock()
		old := s
		safe.Go("关闭切库旧查询会话", func() {
			_ = old.lock(context.Background())
			_ = old.conn.Close()
			old.unlock()
		})
		s = nil
		cl.mu.Lock()
		if cl.closed {
			cl.mu.Unlock()
			return nil, nil, nil, false, errors.New("连接已关闭")
		}
	}
	if s != nil {
		cl.mu.Unlock()
		if err := s.lock(ctx); err != nil {
			return nil, nil, nil, false, err
		}
		// 拿到会话互斥锁后复核会话未被并发 Drop/替换或关闭
		cl.mu.Lock()
		still := !cl.closed && !cl.stale && cl.sessions[sid] == s && s.db == dbKey
		recent := still && sessionPingInterval > 0 && time.Since(s.lastUsed) < sessionPingInterval
		if recent {
			s.lastUsed = time.Now()
		}
		cl.mu.Unlock()
		if recent {
			return s.conn, s, func() { s.unlock() }, true, nil
		}
		if still {
			if err := s.conn.PingContext(ctx); err == nil {
				cl.mu.Lock()
				s.lastUsed = time.Now()
				cl.mu.Unlock()
				return s.conn, s, func() { s.unlock() }, false, nil
			}
			if detached := cl.detachSessionIf(sid, s); detached != nil {
				_ = detached.Close()
			}
			if s.stateful {
				s.unlock()
				return nil, nil, nil, false, errSessionExpired
			}
		}
		s.unlock()
		if ctx.Err() != nil {
			return nil, nil, nil, false, ctx.Err()
		}
		cl.mu.Lock()
		if cl.closed {
			cl.mu.Unlock()
			return nil, nil, nil, false, errors.New("连接已关闭")
		}
	}
	// 等待会话锁的时候，回收器可能已摘除旧会话并标记失效。
	if cl.stale || cl.expiredSessions[sid] {
		cl.mu.Unlock()
		return nil, nil, nil, false, errSessionExpired
	}
	open := 0
	for _, cur := range cl.sessions {
		if cur.db == dbKey {
			open++
		}
	}
	cl.mu.Unlock()
	if open >= maxSessionsPerDB {
		return nil, nil, nil, false, fmt.Errorf("这个库已经有 %d 个查询窗口连着，关掉不用的查询窗口再试", open)
	}
	db, err := cl.pool(dbName, roleSession)
	if err != nil {
		return nil, nil, nil, false, err
	}
	// 等连接时可以取消（连接建好以后就和这次请求无关了，一直留给这个窗口）
	c, err := db.Conn(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, false, ctx.Err()
		}
		return nil, nil, nil, false, cl.explain(err)
	}
	id := cl.connID(ctx, c)
	ns := newSession(dbKey, c, id)
	_ = ns.lock(context.Background())
	cl.mu.Lock()
	if cl.closed || cl.stale || cl.expiredSessions[sid] {
		err := errors.New("连接已关闭")
		if cl.stale || cl.expiredSessions[sid] {
			err = errSessionExpired
		}
		cl.mu.Unlock()
		ns.unlock()
		_ = c.Close()
		return nil, nil, nil, false, err
	}
	if cl.sessions == nil {
		cl.sessions = map[string]*session{}
	}
	if old := cl.sessions[sid]; old != nil && old.db == dbKey { // 同一个窗口同时来了两个请求：留先建好的
		cl.mu.Unlock()
		ns.unlock()
		_ = c.Close()
		if err := old.lock(ctx); err != nil {
			return nil, nil, nil, false, err
		}
		cl.mu.Lock()
		if !cl.closed && !cl.stale && cl.sessions[sid] == old {
			old.lastUsed = time.Now()
			cl.mu.Unlock()
			return old.conn, old, func() { old.unlock() }, false, nil
		}
		cl.mu.Unlock()
		old.unlock()
		return cl.acquireSessionRef(ctx, sid, dbName)
	} else if old != nil {
		// 严禁在持有 ns.sem 时再去锁 old.sem（会导致跨会话 AB-BA 死锁），交由后台协程释放旧会话。
		cl.sessions[sid] = ns
		cl.mu.Unlock()
		safe.Go("关闭被替换的旧查询会话", func() {
			_ = old.lock(context.Background())
			_ = old.conn.Close()
			old.unlock()
		})
		return c, ns, func() { ns.unlock() }, false, nil
	}
	cl.sessions[sid] = ns
	cl.mu.Unlock()
	return c, ns, func() { ns.unlock() }, false, nil
}

// acquireExistingSession 严格复用查询窗口已有的活跃会话（供导出结果保留 search_path、USE、会话变量与临时表）。
// 若会话已关闭、重建、切库或会话状态版本发生漂移则报错，绝不静默降级为错误上下文的新连接。
func (cl *Client) acquireExistingSession(ctx context.Context, sid, dbName string) (*sql.Conn, string, func(), error) {
	conn, _, id, release, err := cl.acquireExistingSessionRef(ctx, sid, dbName, 0)
	return conn, id, release, err
}

func (cl *Client) acquireExistingSessionRef(ctx context.Context, sid, dbName string, expectedRev uint64) (*sql.Conn, *session, string, func(), error) {
	dbKey := cl.databaseName(dbName)
	cl.mu.Lock()
	closed := cl.closed
	s := cl.sessions[sid]
	cl.mu.Unlock()
	if closed || s == nil || s.db != dbKey {
		return nil, nil, "", nil, errors.New("当前查询会话已关闭或已切换库，请重新执行查询后再导出")
	}
	if err := s.lock(ctx); err != nil {
		return nil, nil, "", nil, err
	}
	cl.mu.Lock()
	valid := !cl.closed && cl.sessions[sid] == s && s.db == dbKey
	curRev := s.rev
	cl.mu.Unlock()
	if !valid {
		s.unlock()
		return nil, nil, "", nil, errors.New("当前查询会话已重置，请重新执行查询后再导出")
	}
	if expectedRev > 0 && curRev != expectedRev {
		s.unlock()
		return nil, nil, "", nil, errors.New("查询窗口的会话状态已变化，请重新执行查询后再导出")
	}
	if err := s.conn.PingContext(ctx); err != nil {
		if detached := cl.detachSessionIf(sid, s); detached != nil {
			_ = detached.Close()
		}
		s.unlock()
		return nil, nil, "", nil, errors.New("当前查询会话已断开，请重新执行查询后再导出")
	}
	cl.mu.Lock()
	s.lastUsed = time.Now()
	cl.mu.Unlock()
	return s.conn, s, s.id, func() {
		cl.mu.Lock()
		s.lastUsed = time.Now()
		cl.mu.Unlock()
		s.unlock()
	}, nil
}

// 以进程级序号标记会话及其变更，同一个 sid 重连后不能复用旧结果的版本号。
// 使用微秒作为起点，保持在 JavaScript 安全整数范围内。
var sessionRevision atomic.Uint64

func nextSessionRev() uint64 {
	if sessionRevision.Load() == 0 {
		sessionRevision.CompareAndSwap(0, uint64(time.Now().UnixMicro()))
	}
	return sessionRevision.Add(1)
}

func (cl *Client) bumpSessionRev(s *session, delta uint64) uint64 {
	if s == nil {
		return 0
	}
	cl.mu.Lock()
	if delta != 0 {
		s.rev = nextSessionRev()
	}
	rev := s.rev
	cl.mu.Unlock()
	return rev
}

func (cl *Client) touchSession(sid string) {
	cl.mu.Lock()
	if s := cl.sessions[sid]; s != nil {
		s.lastUsed = time.Now()
	}
	cl.mu.Unlock()
}

// sessionID 查询窗口会话的连接编号。
func (cl *Client) sessionID(sid string) string {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if s := cl.sessions[sid]; s != nil {
		return s.id
	}
	return ""
}

// connID 这条连接在数据库里的编号：MySQL 的 CONNECTION_ID()、PostgreSQL 的进程号。拿不到时为空。
func (cl *Client) connID(ctx context.Context, conn *sql.Conn) string {
	switch cl.Conn.Kind {
	case Postgres, Kingbase:
		var pid uint32
		conn.Raw(func(dc any) error {
			if c, ok := dc.(*stdlib.Conn); ok {
				pid = c.Conn().PgConn().PID()
			}
			return nil
		})
		if pid != 0 {
			return strconv.FormatUint(uint64(pid), 10)
		}
	case MySQL:
		var id uint64
		if err := conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&id); err == nil {
			return strconv.FormatUint(id, 10)
		}
	}
	return ""
}

// stopStmt 让数据库停下编号为 id 的连接正在执行的语句（用另一条连接：MySQL KILL QUERY，PostgreSQL pg_cancel_backend）。
// 只断开连接时 MySQL 会把语句执行完（UPDATE 照样生效），所以点停止、读够行数时都要这样停。
func (cl *Client) stopStmt(dbName, id string) {
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := cl.pool(dbName, roleControl)
	if err != nil {
		return
	}
	q := "KILL QUERY " + id
	if postgresProtocol(cl.Conn.Kind) {
		q = "SELECT pg_cancel_backend(" + id + ")"
	}
	db.ExecContext(ctx, q)
}

// pgInTx PostgreSQL 的这条连接在用户自己开的事务里（停语句会让整个事务作废，要先设保存点）。
func pgInTx(conn *sql.Conn) bool {
	return pgTxStatus(conn) == 'T'
}

func pgTxStatus(conn *sql.Conn) byte {
	var status byte
	conn.Raw(func(dc any) error {
		if c, ok := dc.(*stdlib.Conn); ok {
			status = c.Conn().PgConn().TxStatus()
		} else if p, ok := dc.(interface{ PgTxStatus() byte }); ok {
			status = p.PgTxStatus()
		}
		return nil
	})
	return status
}

// connInTransaction 检测当前连接上是否仍有未结束的显式或隐式事务（用于 Export 会话安全检查与 ImportSQL EOF 检查）。
func (cl *Client) connInTransaction(ctx context.Context, conn *sql.Conn) (bool, error) {
	switch cl.Conn.Kind {
	case Postgres, Kingbase:
		st := pgTxStatus(conn)
		return st == 'T' || st == 'E', nil
	case MySQL:
		if !cl.noInTxVar.Load() {
			var inTx int
			err := conn.QueryRowContext(ctx, "SELECT @@in_transaction").Scan(&inTx)
			if err == nil {
				return inTx != 0, nil
			}
			var me *mysql.MySQLError
			if !errors.As(err, &me) || me.Number != 1193 {
				return false, err
			}
			cl.noInTxVar.Store(true)
		}
		// Oracle MySQL 5.7/8.x 无 @@in_transaction：
		// 用当前 session 只读属性重设 SET TRANSACTION 既不会隐式提交活跃事务，
		// 事务外是纯空操作，事务内必返回 Error 1568 (ER_CANT_CHANGE_TX_CHARACTERISTICS)。
		var ro int
		if err := conn.QueryRowContext(ctx, "SELECT @@session.transaction_read_only").Scan(&ro); err != nil {
			var me *mysql.MySQLError
			if !errors.As(err, &me) || me.Number != 1193 {
				return false, err
			}
			// MySQL 5.6 及早期 5.7 只提供旧名称。
			if err := conn.QueryRowContext(ctx, "SELECT @@session.tx_read_only").Scan(&ro); err != nil {
				return false, err
			}
		}
		stmt := "SET TRANSACTION READ WRITE"
		if ro != 0 {
			stmt = "SET TRANSACTION READ ONLY"
		}
		_, err := conn.ExecContext(ctx, stmt)
		if err == nil {
			return false, nil
		}
		var me *mysql.MySQLError
		if errors.As(err, &me) && me.Number == 1568 {
			return true, nil
		}
		return false, err
	case SQLite:
		inTx := false
		err := conn.Raw(func(dc any) error {
			if c, ok := dc.(sqlitedriver.Conn); ok {
				inTx = !c.Raw().GetAutocommit()
			}
			return nil
		})
		return inTx, err
	case SQLServer:
		var n int
		if err := conn.QueryRowContext(ctx, "SELECT @@TRANCOUNT").Scan(&n); err != nil {
			return false, err
		}
		return n > 0, nil
	default:
		return false, nil
	}
}

// withCancelStop 在 ctx 取消时通过控制连接向数据库发送 KILL QUERY / pg_cancel_backend，真正中止服务端慢查询。
func (cl *Client) withCancelStop(ctx context.Context, dbName string, conn *sql.Conn) func() {
	id := cl.connID(ctx, conn)
	if id == "" {
		return func() {}
	}
	stop := context.AfterFunc(ctx, func() { cl.stopStmt(dbName, id) })
	return func() { stop() }
}

// DropSession 会话出错断开了：下次重新建。
func (cl *Client) DropSession(sid string) {
	cl.dropSessionIf(sid, nil)
}

// detachSessionIf 在仍持有会话锁期间仅从 cl.sessions 摘除该实例并返回底层连接，
// 调用方释放会话锁后再关闭返回连接，彻底杜绝「刚解锁就被下一次请求复用到将要关闭的旧连接」竞态。
func (cl *Client) detachSessionIf(sid string, target *session) *sql.Conn {
	cl.mu.Lock()
	s := cl.sessions[sid]
	if s != nil && (target == nil || s == target) {
		// 非空 target 表示调用者持有该会话锁，且连接因查询、导出或探活失败而失效。
		if target != nil && s.stateful {
			cl.expireSessionLocked(sid)
		}
		delete(cl.sessions, sid)
	} else {
		s = nil
	}
	cl.mu.Unlock()
	if s != nil {
		return s.conn
	}
	return nil
}

// dropSessionIf 当 target 非空时仅移除指向该会话实例的条目，避免误杀并发新建的会话；严禁在持锁期间关闭底层连接。
func (cl *Client) dropSessionIf(sid string, target *session) {
	if conn := cl.detachSessionIf(sid, target); conn != nil {
		_ = conn.Close()
	}
}

// explain 把驱动的错误说成中文，密码不对时返回 NeedPasswordError。
func (cl *Client) explain(err error) error {
	if err == nil {
		return nil
	}
	if cl.tn != nil && (!cl.tn.Alive() || errors.Is(err, io.ErrClosedPipe)) {
		return fmt.Errorf("到服务器的 SSH 隧道已断开，请重试操作以自动重连：%w", err)
	}
	if strings.Contains(err.Error(), "的连接已断开") {
		return err
	}
	if s := err.Error(); strings.Contains(s, "without any password configured") || strings.Contains(s, "no password is set") {
		return errors.New("这个 Redis 没有设密码：在连接里把密码清空（修改连接，清掉记住的密码）")
	}
	if te := cl.tlsError(err); te != nil {
		return te
	}
	if authFailed(err) {
		return &NeedPasswordError{ID: cl.Conn.ID, Name: cl.Conn.Name, Env: PasswordEnv(cl.Conn.ID), Rejected: true, Msg: err.Error()}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fmt.Errorf("连接 %s 超时：%w", cl.addr, err)
	}
	if strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "connect: ") {
		where := "这台电脑"
		if cl.tn != nil {
			where = "服务器上"
		}
		return fmt.Errorf("连不上 %s（%s看，数据库没在运行或端口不对）：%w", cl.addr, where, err)
	}
	return err
}

func authFailed(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1045 || me.Number == 1698
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code == "28P01" || pe.Code == "28000"
	}
	var re redis.Error
	if errors.As(err, &re) {
		s := re.Error()
		return strings.HasPrefix(s, "NOAUTH") || strings.HasPrefix(s, "WRONGPASS") || strings.HasPrefix(s, "ERR invalid password") ||
			strings.HasPrefix(s, "ERR invalid username-password")
	}
	return sqlServerAuthFailed(err) || mongoAuthFailed(err) || clickHouseAuthFailed(err) || damengErrorCode(err) == "-2501"
}

// ErrorCode 数据库返回的错误码（给界面显示）。
func ErrorCode(err error) string {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return fmt.Sprint(me.Number)
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	if code := sqlServerErrorCode(err); code != "" {
		return code
	}
	if code := clickHouseErrorCode(err); code != "" {
		return code
	}
	return damengErrorCode(err)
}
