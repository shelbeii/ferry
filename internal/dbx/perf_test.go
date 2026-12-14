package dbx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type perfMockState struct {
	mu           sync.Mutex
	beginCount   int
	beginROCount int
	queryCount   int
	execCount    int
	pingCount    int
	failNext     error
	connsOpened  int
}

type perfMockDriver struct {
	mu    sync.RWMutex
	state *perfMockState
}

var (
	perfMockOnce sync.Once
	perfMockDrv  = &perfMockDriver{}
)

func openPerfMockDB(t *testing.T, st *perfMockState) *sql.DB {
	t.Helper()
	perfMockOnce.Do(func() { sql.Register("ferry_perf_mock", perfMockDrv) })
	perfMockDrv.mu.Lock()
	perfMockDrv.state = st
	perfMockDrv.mu.Unlock()
	db, err := sql.Open("ferry_perf_mock", "")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(5)
	t.Cleanup(func() { db.Close() })
	return db
}

func (d *perfMockDriver) Open(string) (driver.Conn, error) {
	d.mu.RLock()
	st := d.state
	d.mu.RUnlock()
	st.mu.Lock()
	st.connsOpened++
	st.mu.Unlock()
	return &perfMockConn{st: st}, nil
}

type perfMockConn struct{ st *perfMockState }

func (c *perfMockConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *perfMockConn) Close() error                        { return nil }
func (c *perfMockConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *perfMockConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.st.mu.Lock()
	c.st.beginCount++
	if opts.ReadOnly {
		c.st.beginROCount++
	}
	c.st.mu.Unlock()
	return &perfMockTx{}, nil
}
func (c *perfMockConn) Ping(context.Context) error {
	c.st.mu.Lock()
	c.st.pingCount++
	c.st.mu.Unlock()
	return nil
}
func (c *perfMockConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.st.mu.Lock()
	fail := c.st.failNext
	if fail != nil {
		c.st.failNext = nil
	}
	c.st.queryCount++
	c.st.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	if strings.Contains(query, "COUNT(*)") {
		return &metaMockRows{cols: []string{"cnt"}, rows: [][]driver.Value{{int64(42)}}}, nil
	}
	if strings.Contains(query, "CONNECTION_ID()") {
		return &metaMockRows{cols: []string{"id"}, rows: [][]driver.Value{{int64(7)}}}, nil
	}
	return &metaMockRows{cols: []string{"id", "name"}, rows: [][]driver.Value{{int64(1), "alice"}}}, nil
}
func (c *perfMockConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	c.st.mu.Lock()
	fail := c.st.failNext
	if fail != nil {
		c.st.failNext = nil
	}
	c.st.execCount++
	c.st.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	return driver.RowsAffected(1), nil
}

type perfMockTx struct{}

func (t *perfMockTx) Commit() error   { return nil }
func (t *perfMockTx) Rollback() error { return nil }

func TestRowsAndCountSkipReadOnlyTxWithoutRawWhere(t *testing.T) {
	st := &perfMockState{}
	db := openPerfMockDB(t, st)
	cl := &Client{Conn: Conn{Kind: MySQL, Database: "app"}, dbs: map[string]*sql.DB{"app": db}, sessions: map[string]*session{}}

	// 1. 纯刷新 / 结构化筛选：不应开启只读事务（省去 BEGIN + ROLLBACK 两次往返）
	res, err := cl.Rows(context.Background(), "app", "", "users", BrowseOptions{
		Filters: []Filter{{Col: "status", Op: "=", Value: "active"}},
		Sorts:   []Sort{{Col: "id"}},
		Limit:   200,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || st.beginCount != 0 || st.queryCount != 1 {
		t.Fatalf("结构化筛选 Rows 不应开事务：rows=%d begin=%d query=%d", len(res.Rows), st.beginCount, st.queryCount)
	}
	n, err := cl.Count(context.Background(), "app", "", "users", BrowseOptions{
		Filters: []Filter{{Col: "status", Op: "=", Value: "active"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 42 || st.beginCount != 0 || st.queryCount != 2 {
		t.Fatalf("结构化筛选 Count 不应开事务：n=%d begin=%d query=%d", n, st.beginCount, st.queryCount)
	}

	// 2. 带手写 WHERE 时：仍必须包只读事务
	if _, err := cl.Rows(context.Background(), "app", "", "users", BrowseOptions{Where: "id > 0", Limit: 200}); err != nil {
		t.Fatal(err)
	}
	if st.beginROCount != 1 {
		t.Fatalf("手写 WHERE 的 Rows 应开启只读事务，实际 beginRO=%d", st.beginROCount)
	}
	if _, err := cl.Count(context.Background(), "app", "", "users", BrowseOptions{Where: "id > 0"}); err != nil {
		t.Fatal(err)
	}
	if st.beginROCount != 2 {
		t.Fatalf("手写 WHERE 的 Count 应开启只读事务，实际 beginRO=%d", st.beginROCount)
	}
}

func TestTableInfoCachedAndInvalidation(t *testing.T) {
	var metaQueries atomic.Int32
	db := openMetaMockDB(t, func(q string) ([]string, [][]driver.Value, error) {
		metaQueries.Add(1)
		switch {
		case strings.Contains(q, "information_schema.TABLES"):
			return []string{"t", "c", "e", "col"}, [][]driver.Value{{"BASE TABLE", "", "InnoDB", "utf8mb4_general_ci"}}, nil
		case strings.Contains(q, "information_schema.COLUMNS"):
			return []string{"n", "ct", "dt", "nul", "def", "ex", "k", "cm", "col"}, [][]driver.Value{
				{"id", "bigint", "bigint", "NO", nil, "auto_increment", "PRI", "", "utf8mb4_general_ci"},
			}, nil
		case strings.Contains(q, "information_schema.STATISTICS"):
			return []string{"in", "nu", "cn", "sp", "it"}, [][]driver.Value{
				{"PRIMARY", int64(0), "id", int64(0), "BTREE"},
			}, nil
		case strings.Contains(q, "SHOW CREATE TABLE"):
			return []string{"Table", "Create Table"}, [][]driver.Value{{"t", "CREATE TABLE `t` (`id` bigint PRIMARY KEY)"}}, nil
		case strings.Contains(q, "information_schema.TRIGGERS"):
			return []string{"TRIGGER_NAME", "EVENT_OBJECT_TABLE", "ACTION_TIMING", "EVENT_MANIPULATION", "ACTION_ORIENTATION", "CREATED", "ACTION_STATEMENT"}, nil, nil
		default:
			return nil, nil, errors.New("unexpected query: " + q)
		}
	})
	cl := &Client{Conn: Conn{Kind: MySQL, Database: "app"}, dbs: map[string]*sql.DB{"app": db}, sessions: map[string]*session{}}

	// 首次 TableInfo 实时拉取并写入短缓存
	if _, err := cl.TableInfo(context.Background(), "app", "", "t"); err != nil {
		t.Fatal(err)
	}
	if metaQueries.Load() != 5 {
		t.Fatalf("首次 TableInfo 应发 5 条元数据查询，实际 %d", metaQueries.Load())
	}

	// TTL 内调用 TableInfoCached 命中缓存，0 次新查询
	if _, err := cl.TableInfoCached(context.Background(), "app", "", "t", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if metaQueries.Load() != 5 {
		t.Fatalf("TableInfoCached 应命中缓存，实际总查询数 %d", metaQueries.Load())
	}

	// invalidateTableInfo 后回源重查
	cl.invalidateTableInfo("app")
	if _, err := cl.TableInfoCached(context.Background(), "app", "", "t", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if metaQueries.Load() != 10 {
		t.Fatalf("失效后应重新查询，实际总查询数 %d", metaQueries.Load())
	}
}

func TestSessionSkipsPingWhenRecentAndRetriesStaleReadOnly(t *testing.T) {
	st := &perfMockState{}
	db := openPerfMockDB(t, st)
	sessDB, err := sql.Open("ferry_perf_mock", "")
	if err != nil {
		t.Fatal(err)
	}
	// 与 client.go roleSession 一致：会话关闭时连接立刻销毁，不放回空闲池。
	sessDB.SetMaxOpenConns(maxSessionsPerDB)
	sessDB.SetMaxIdleConns(0)
	t.Cleanup(func() { sessDB.Close() })
	cl := &Client{
		Conn:     Conn{Kind: Postgres, Database: "app"},
		dbs:      map[string]*sql.DB{"app": db, "app\x001": sessDB, "app\x002": db},
		sessions: map[string]*session{},
	}
	t.Cleanup(cl.close)

	oldInterval := sessionPingInterval
	sessionPingInterval = 30 * time.Second
	t.Cleanup(func() { sessionPingInterval = oldInterval })

	// 首次建立会话 + 连续执行第二次：不应触发 Ping
	if _, err := cl.Query(context.Background(), "app", "SELECT 1", QueryOptions{Session: "q1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Query(context.Background(), "app", "SELECT 1", QueryOptions{Session: "q1"}); err != nil {
		t.Fatal(err)
	}
	if st.pingCount != 0 {
		t.Fatalf("活跃会话在间隔内不应 Ping，实际 pingCount=%d", st.pingCount)
	}

	// 活跃会话底层突然断连（EOF）时，只读查询应自动重建会话并重试成功
	st.mu.Lock()
	st.failNext = io.EOF
	connsBefore := st.connsOpened
	st.mu.Unlock()
	res, err := cl.Query(context.Background(), "app", "SELECT 1", QueryOptions{Session: "q1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Error != "" {
		t.Fatalf("只读查询断连后应自动重连成功：%+v", res)
	}
	if st.connsOpened <= connsBefore {
		t.Fatalf("应重新建立连接：before=%d after=%d", connsBefore, st.connsOpened)
	}

	// 活跃会话底层遇到非 ErrBadConn 的断连时，写语句不得自动重放，且必须清理坏会话
	st.mu.Lock()
	st.failNext = io.EOF
	execBefore := st.execCount
	st.mu.Unlock()
	res, err = cl.Query(context.Background(), "app", "UPDATE users SET name = 'bob'", QueryOptions{Session: "q1"})
	if err == nil {
		t.Fatal("写语句遇 EOF 必须返回批次失败")
	}
	if len(res) != 1 || res[0].Error == "" {
		t.Fatalf("写语句遇 EOF 不应重试伪装成功：%+v", res)
	}
	if st.execCount != execBefore+1 {
		t.Fatalf("写语句遇 EOF 不应重复执行：before=%d after=%d", execBefore, st.execCount)
	}
	cl.mu.Lock()
	_, stillPresent := cl.sessions["q1"]
	cl.mu.Unlock()
	if stillPresent {
		t.Fatal("写语句断连后应销毁坏会话")
	}

	// 超过 sessionPingInterval 后再次复用会话，应先执行 Ping 探活
	if _, err := cl.Query(context.Background(), "app", "SELECT 1", QueryOptions{Session: "q2"}); err != nil {
		t.Fatal(err)
	}
	cl.mu.Lock()
	cl.sessions["q2"].lastUsed = time.Now().Add(-time.Minute)
	cl.mu.Unlock()
	if _, err := cl.Query(context.Background(), "app", "SELECT 1", QueryOptions{Session: "q2"}); err != nil {
		t.Fatal(err)
	}
	if st.pingCount != 1 {
		t.Fatalf("空闲超时后应先 Ping 探活一次，实际 pingCount=%d", st.pingCount)
	}
}

func TestManagerOpenCachedAndCloseByCredential(t *testing.T) {
	m := &Manager{clients: map[string]*Client{}, keep: true}
	cn := &Conn{ID: "c1", Name: "prod", Kind: MySQL, Host: "127.0.0.1", Port: 3306, User: "root", Software: "mysql"}
	cl := &Client{Conn: *cn, connKey: cn.ApprovalKey(), password: "pw1", dbs: map[string]*sql.DB{}, sessions: map[string]*session{}}
	m.clients[cn.ID] = cl

	got, release, ok := m.OpenCached(cn, "")
	if !ok || got != cl {
		t.Fatalf("应命中 OpenCached：ok=%v", ok)
	}
	release()

	// 环境变量传入新密码时不命中缓存
	if _, _, ok := m.OpenCached(cn, "pw2"); ok {
		t.Fatal("环境变量传入不同密码时不应命中旧缓存")
	}

	// 连接配置变化时不命中缓存
	changed := *cn
	changed.Port = 3307
	if _, _, ok := m.OpenCached(&changed, ""); ok {
		t.Fatal("连接配置变化后不应命中旧缓存")
	}

	// 删除对应 db 凭据时关闭该连接
	m.CloseByCredential("db:c1")
	if _, _, ok := m.OpenCached(cn, ""); ok {
		t.Fatal("CloseByCredential(db:c1) 后应清理缓存连接")
	}

	// 删除 software 凭据时关闭关联 software 的连接
	m.clients[cn.ID] = &Client{Conn: *cn, connKey: cn.ApprovalKey(), password: "pw1", dbs: map[string]*sql.DB{}, sessions: map[string]*session{}}
	m.CloseByCredential("software:mysql@1.2.3.4:22")
	if _, _, ok := m.OpenCached(cn, ""); ok {
		t.Fatal("CloseByCredential(software:...) 后应清理带 Software 的连接")
	}
}
