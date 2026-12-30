package mcpserver

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/approve"
	"github.com/captain/ferry/internal/dbx"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/settings"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	sqlite "github.com/ncruces/go-sqlite3/driver"
	"github.com/zalando/go-keyring"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func mcpDatabaseTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	return home
}

func TestSQLiteMCPApproval(t *testing.T) {
	home := mcpDatabaseTestHome(t)
	dbFile := filepath.Join(home, "probe.sqlite")
	db, err := sqlite.Open(filepath.ToSlash(dbFile))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE items(id INT, value INT); INSERT INTO items VALUES (1, 3)"); err != nil {
		t.Fatal(err)
	}
	cn, err := dbx.Save(dbx.Conn{Kind: dbx.SQLite, Name: "本机文件", File: dbFile, AI: true, AIWrite: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	verifyMCPDatabaseApproval(t, home, cn, db, "items", dbFile)
}

// FERRY_KINGBASE_LIVE 指向专用测试实例，账号需能创建临时表和登录角色。
func TestKingbaseMCPApproval(t *testing.T) {
	addr := os.Getenv("FERRY_KINGBASE_LIVE")
	if addr == "" {
		t.Skip("没有设置 FERRY_KINGBASE_LIVE")
	}
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	home := mcpDatabaseTestHome(t)
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
	user := os.Getenv("FERRY_KINGBASE_USER")
	if user == "" {
		user = "system"
	}
	c := dbx.Conn{Kind: dbx.Kingbase, Name: "金仓测试库", Host: host, Port: port, User: user, Database: os.Getenv("FERRY_KINGBASE_DATABASE")}
	ctx := t.Context()
	client, release, err := (&dbx.Manager{}).Open(ctx, &c, os.Getenv("FERRY_KINGBASE_PASSWORD"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !strings.Contains(strings.ToLower(client.Version), "kingbase") {
		t.Fatalf("实例不是 KingbaseES：%s", client.Version)
	}
	db, err := client.DB(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("ferry_mcp_%d", time.Now().UnixNano())
	table := dbx.TableName(dbx.Kingbase, "", "public", name)
	aiUser := name + "_ai"
	role := dbx.Quote(dbx.Kingbase, aiUser)
	aiPassword := "Ferry@Mcp-18!fixture"
	if _, err := db.ExecContext(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD "+dbx.Literal(dbx.Kingbase, aiPassword)); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Error(err)
		}
		if _, err := db.ExecContext(cleanup, "REVOKE USAGE ON SCHEMA public FROM "+role); err != nil {
			t.Error(err)
		}
		if _, err := db.ExecContext(cleanup, "DROP ROLE "+role); err != nil {
			t.Error(err)
		}
	}()
	for _, stmt := range []string{
		"CREATE TABLE " + table + " (id INT PRIMARY KEY, value INT)",
		"INSERT INTO " + table + " VALUES (1, 3)",
		"GRANT USAGE ON SCHEMA public TO " + role,
		"GRANT SELECT, UPDATE ON " + table + " TO " + role,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	c.AI, c.AIWrite, c.AIUser = true, true, aiUser
	cn, err := dbx.Save(c, nil, &aiPassword)
	if err != nil {
		t.Fatal(err)
	}
	verifyMCPDatabaseApproval(t, home, cn, db, table, addr)
}

func verifyMCPDatabaseApproval(t *testing.T, home string, cn *dbx.Conn, db *sql.DB, table, location string) {
	t.Helper()
	file := filepath.Join(home, "approver.json")
	oldFile := approverFile
	approverFile = func() string { return file }
	t.Cleanup(func() { approverFile = oldFile })
	st := settings.Defaults()
	st.MCP.AllowChanges = true
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, home)
	if cn.AIUser != "" {
		text, failed := callText(t, cs, "db_query", map[string]any{
			"connection": cn.ID, "sql": "SELECT current_user, value FROM " + table + " WHERE id=1",
		})
		if failed || !strings.Contains(text, fmt.Sprintf("%q", cn.AIUser)) {
			t.Fatalf("查询未使用独立 AI 账号：%s", text)
		}
	}
	hub := approve.NewHub(file)
	hub.Prepare = PrepareRequest
	requests := make(chan approve.Request, 2)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			requests <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()
	query := "UPDATE " + table + " SET value=4 WHERE id=1"
	if cn.AIUser != "" {
		query += " AND current_user = " + dbx.Literal(cn.Kind, cn.AIUser)
	}
	review := func(accept bool) {
		var r approve.Request
		select {
		case r = <-requests:
		case <-t.Context().Done():
			return
		}
		if r.DBKind != cn.Kind || r.DBCheck != cn.ApprovalKey() || len(r.Detail) != 2 ||
			!strings.Contains(r.Detail[0], location) || (cn.AIUser != "" && !strings.Contains(r.Detail[0], cn.AIUser)) ||
			r.Detail[1] != query+";" {
			t.Errorf("确认请求缺少完整 SQL、位置或 AI 账号：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Approve: accept})
		if accept {
			e := &engine.Engine{Ctx: t.Context()}
			result, err := e.AIDBExec(t.Context(), cn, r.Database, r.Stmts)
			if err != nil || !result.OK {
				t.Errorf("同意后写入：%+v, %v", result, err)
				hub.Done(r.ID, approve.Outcome{OK: false})
				return
			}
			data, _ := json.Marshal(result)
			hub.Done(r.ID, approve.Outcome{OK: true, Data: data})
		}
	}
	for _, tc := range []struct {
		accept bool
		value  int
	}{{false, 3}, {true, 4}} {
		go review(tc.accept)
		text, failed := callText(t, cs, "db_execute", map[string]any{"connection": cn.ID, "sql": query, "reason": "验证数据库的 AI 权限"})
		if failed == tc.accept {
			t.Fatalf("确认结果：%s", text)
		}
		var n int
		if err := db.QueryRow("SELECT value FROM " + table + " WHERE id=1").Scan(&n); err != nil || n != tc.value {
			t.Fatalf("数据库写入结果：%d, %v", n, err)
		}
	}
	cn.ReadOnly = true
	if _, err := dbx.Save(*cn, nil, nil); err != nil {
		t.Fatal(err)
	}
	if text, failed := callText(t, cs, "db_execute", map[string]any{"connection": cn.ID, "sql": query, "reason": "验证只读限制"}); !failed || !strings.Contains(text, "只读") {
		t.Fatalf("只读连接未拒绝修改：%s", text)
	}
	if text, failed := callText(t, cs, "db_query", map[string]any{"connection": cn.ID, "sql": "SELECT value FROM " + table}); failed || !strings.Contains(text, "\"4\"") {
		t.Fatalf("只读查询：%s", text)
	}
}

func TestDBExecute(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	file := filepath.Join(t.TempDir(), "approver.json")
	oldFile := approverFile
	approverFile = func() string { return file }
	t.Cleanup(func() { approverFile = oldFile })

	shop := writeProject(t, filepath.Join(t.TempDir(), "shop"), shopYAML)
	cfg, _ := json.Marshal(shop)
	conns := `{"connections":[
 {"id":"local","name":"本机库","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","database":"app","ai":true,"aiWrite":true},
 {"id":"look","name":"只能查","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","ai":true},
 {"id":"prod","name":"线上库","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","ai":true,"aiWrite":true,"via":{"config":` + string(cfg) + `,"target":"prod"}},
 {"id":"test","name":"测试库","kind":"postgres","host":"127.0.0.1","port":5432,"user":"postgres","ai":true,"aiWrite":true,"via":{"config":` + string(cfg) + `,"target":"test"}}
]}`
	os.MkdirAll(filepath.Join(home, "db"), 0o700)
	if err := os.WriteFile(filepath.Join(home, "db", "connections.json"), []byte(conns), 0o600); err != nil {
		t.Fatal(err)
	}
	st := settings.Defaults()
	st.Desktop.Projects = []settings.Project{{Path: shop, Name: "商城"}}
	settings.Save(st)
	cs := connect(t, t.TempDir())
	expectErr := func(args map[string]any, want string) {
		t.Helper()
		if text, isErr := callText(t, cs, "db_execute", args); !isErr || !strings.Contains(text, want) {
			t.Fatalf("应该报「%s」：%v %s", want, isErr, text)
		}
	}
	upd := map[string]any{"connection": "本机库", "sql": "UPDATE users SET vip = 1", "reason": "给全部用户开会员"}

	// 连接列表里标出能不能改
	text, _ := callText(t, cs, "db_connections", nil)
	if !strings.Contains(text, `"write": true`) || strings.Count(text, `"write": true`) != 3 {
		t.Fatalf("连接：%s", text)
	}

	// 设置里没允许改动；连接没允许修改；生产服务器；语句不行；桌面版没开
	expectErr(upd, "允许编程软件请求")
	st.MCP.AllowChanges = true
	settings.Save(st)
	expectErr(map[string]any{"connection": "只能查", "sql": "DELETE FROM t WHERE id = 1", "reason": "x"}, "没有允许 AI 修改")
	expectErr(map[string]any{"connection": "线上库", "sql": "DELETE FROM t WHERE id = 1", "reason": "x"}, "生产服务器")
	expectErr(map[string]any{"connection": "本机库", "sql": "GRANT ALL ON *.* TO x", "reason": "x"}, "不能执行 GRANT")
	expectErr(upd, "Ferry 桌面版")

	// 桌面版打开着：模拟桌面版（它也检查一遍，确认框的内容按连接重新生成）
	hub := approve.NewHub(file)
	hub.Prepare = PrepareRequest
	reqs := make(chan approve.Request, 4)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	go func() {
		r := <-reqs
		if r.Action != "db-exec" || r.DB != "local" || r.DBName != "本机库" || r.Database != "app" || len(r.Stmts) != 1 ||
			!strings.Contains(r.Danger, "没写 WHERE") || len(r.Detail) != 2 || !strings.Contains(r.Detail[1], "UPDATE users SET vip = 1;") ||
			!strings.Contains(r.Detail[0], "直接连") || r.Target != "" || r.Reason != "给全部用户开会员" {
			t.Errorf("请求：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Approve: true})
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"ok":true,"committed":true,"results":[{"sql":"UPDATE users SET vip = 1","affected":42}]}`)})
	}()
	text, isErr := callText(t, cs, "db_execute", upd)
	if isErr || !strings.Contains(text, `"affected": 42`) || !strings.Contains(text, "完成") {
		t.Fatalf("同意后：%v %s", isErr, text)
	}

	// 经服务器连的：带上服务器；拒绝
	go func() {
		r := <-reqs
		if r.Target != "test" || r.Project != "shop" || !strings.Contains(r.Detail[0], "经服务器 test") || !strings.Contains(r.Detail[0], "也能撤回") {
			t.Errorf("请求：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Note: "你在 Ferry 里拒绝了"})
	}()
	if text, isErr := callText(t, cs, "db_execute", map[string]any{"connection": "测试库", "sql": "ALTER TABLE t ADD c int", "reason": "加列"}); !isErr || !strings.Contains(text, "没有执行改数据库 测试库") {
		t.Fatalf("拒绝：%v %s", isErr, text)
	}

	// 桌面版这边再查一遍：连接改成不允许、绕过 ferry mcp 直接发的不合规语句
	r := approve.Request{Action: "db-exec", DB: "look", Stmts: []string{"DELETE FROM t WHERE id = 1"}}
	if err := PrepareRequest(&r); err == nil || !strings.Contains(err.Error(), "没有允许 AI 修改") {
		t.Fatalf("没允许的连接：%v", err)
	}
	r = approve.Request{Action: "db-exec", DB: "local", Stmts: []string{"DROP USER root"}}
	if err := PrepareRequest(&r); err == nil || !strings.Contains(err.Error(), "账号") {
		t.Fatalf("不合规的语句：%v", err)
	}
	r = approve.Request{Action: "db-exec", DB: "prod", Stmts: []string{"DELETE FROM t WHERE id = 1"}}
	if err := PrepareRequest(&r); err == nil || !strings.Contains(err.Error(), "生产服务器") {
		t.Fatalf("生产服务器：%v", err)
	}
	r = approve.Request{Action: "db-exec", DB: "local", Stmts: []string{"DELETE FROM t WHERE id = 1; DROP TABLE x"}}
	if err := PrepareRequest(&r); err == nil {
		t.Fatal("一条里塞两条语句应该拒绝")
	}
}

func TestRedisExecute(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	file := filepath.Join(t.TempDir(), "approver.json")
	oldFile := approverFile
	approverFile = func() string { return file }
	t.Cleanup(func() { approverFile = oldFile })
	conns := `{"connections":[
 {"id":"cache","name":"缓存","kind":"redis","host":"127.0.0.1","port":6379,"database":"2","ai":true,"aiWrite":true},
 {"id":"sql","name":"本机库","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","ai":true,"aiWrite":true}
]}`
	os.MkdirAll(filepath.Join(home, "db"), 0o700)
	if err := os.WriteFile(filepath.Join(home, "db", "connections.json"), []byte(conns), 0o600); err != nil {
		t.Fatal(err)
	}
	st := settings.Defaults()
	st.MCP.AllowChanges = true
	settings.Save(st)
	cs := connect(t, t.TempDir())
	expectErr := func(tool string, args map[string]any, want string) {
		t.Helper()
		if text, isErr := callText(t, cs, tool, args); !isErr || !strings.Contains(text, want) {
			t.Fatalf("%s 应该报「%s」：%v %s", tool, want, isErr, text)
		}
	}
	// 不用连 Redis 就能拒绝的
	expectErr("redis_query", map[string]any{"connection": "缓存", "command": "KEYS *"}, "SCAN")
	expectErr("redis_query", map[string]any{"connection": "缓存", "command": "CONFIG GET requirepass"}, "不能用 CONFIG")
	expectErr("redis_query", map[string]any{"connection": "本机库", "command": "GET a"}, "不是 Redis")
	expectErr("db_query", map[string]any{"connection": "缓存", "sql": "SELECT 1"}, "redis_query")
	expectErr("db_execute", map[string]any{"connection": "缓存", "sql": "SET a 1", "reason": "x"}, "redis_execute")
	expectErr("redis_execute", map[string]any{"connection": "缓存", "commands": "FLUSHDB", "reason": "x"}, "FLUSHDB")

	// 桌面版收到的请求：命令一行一条，标出删除
	hub := approve.NewHub(file)
	hub.Prepare = PrepareRequest
	reqs := make(chan approve.Request, 2)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()
	go func() {
		r := <-reqs
		if r.DBKind != "redis" || r.Database != "2" || len(r.Stmts) != 2 || r.Detail[1] != "SET a 1\nDEL b" || !strings.Contains(r.Detail[0], "Redis") ||
			!strings.Contains(r.Detail[0], "db2") || !strings.Contains(r.Danger, "DEL") {
			t.Errorf("请求：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Note: "你在 Ferry 里拒绝了"})
	}()
	expectErr("redis_execute", map[string]any{"connection": "缓存", "commands": "SET a 1\nDEL b", "reason": "清理"}, "没有执行改数据库 缓存")
}

func makeTestSQLite(t *testing.T, dir, name string, withTable bool) (*dbx.Conn, string) {
	t.Helper()
	file := filepath.Join(dir, name+".sqlite")
	db, err := sqlite.Open(filepath.ToSlash(file))
	if err != nil {
		t.Fatal(err)
	}
	if withTable {
		if _, err := db.Exec("CREATE TABLE items(id INT, value INT); INSERT INTO items VALUES (1, 1)"); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	db.Close()
	cn, err := dbx.Save(dbx.Conn{Kind: dbx.SQLite, Name: name, File: file, AI: true, AIWrite: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cn, file
}

func readTestSQLiteVal(t *testing.T, file string) int {
	t.Helper()
	db, err := sqlite.Open(filepath.ToSlash(file))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("SELECT value FROM items WHERE id = 1").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestDBExecuteBatchSQLiteAndSubset(t *testing.T) {
	home := mcpDatabaseTestHome(t)
	file := filepath.Join(home, "approver.json")
	oldFile := approverFile
	approverFile = func() string { return file }
	t.Cleanup(func() { approverFile = oldFile })

	st := settings.Defaults()
	st.MCP.AllowChanges = true
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	c1, f1 := makeTestSQLite(t, home, "节点库A", true)
	c2, f2 := makeTestSQLite(t, home, "节点库B", true)
	c3, f3 := makeTestSQLite(t, home, "节点库C", true)

	hub := approve.NewHub(file)
	hub.Prepare = PrepareRequest
	reqs := make(chan approve.Request, 4)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	cs := connect(t, home)

	// 1. 一次审批同时更新 3 个 SQLite 库
	go func() {
		r := <-reqs
		if r.Action != "db-exec" || len(r.DBTargets) != 3 || r.OnFailure != "stop" {
			t.Errorf("批量请求结构不对：%+v", r)
		}
		if r.DBTargets[0].DB != c1.ID || r.DBTargets[1].DB != c2.ID || r.DBTargets[2].DB != c3.ID {
			t.Errorf("目标顺序不对：%+v", r.DBTargets)
		}
		for _, dt := range r.DBTargets {
			if dt.DBCheck == "" {
				t.Errorf("缺少 DBCheck 快照：%+v", dt)
			}
		}
		hub.Decide(r.ID, approve.Decision{Approve: true})
		res, execErr := ExecuteRequest(t.Context(), r, ExecOptions{DesktopOnline: true})
		if execErr != nil {
			hub.Done(r.ID, approve.Outcome{OK: false, Error: execErr.Error()})
			return
		}
		data, _ := json.Marshal(res)
		hub.Done(r.ID, approve.Outcome{OK: true, Data: data})
	}()
	text, isErr := callText(t, cs, "db_execute", map[string]any{
		"connections": []string{"节点库A", "节点库B", "节点库C"},
		"sql":         "UPDATE items SET value = 99 WHERE id = 1",
		"reason":      "统一升级节点配置",
	})
	if isErr || !strings.Contains(text, `"batch": true`) || !strings.Contains(text, `"succeeded": 3`) {
		t.Fatalf("批量执行失败：%v %s", isErr, text)
	}
	if readTestSQLiteVal(t, f1) != 99 || readTestSQLiteVal(t, f2) != 99 || readTestSQLiteVal(t, f3) != 99 {
		t.Fatalf("三个库都应更新为 99：%d %d %d", readTestSQLiteVal(t, f1), readTestSQLiteVal(t, f2), readTestSQLiteVal(t, f3))
	}

	// 2. 模拟用户在桌面端取消勾选节点库B，仅执行 A 和 C
	go func() {
		r := <-reqs
		r.DBTargets = []approve.DBTarget{r.DBTargets[0], r.DBTargets[2]}
		hub.Decide(r.ID, approve.Decision{Approve: true, Note: "用户仅勾选执行 2/3 个数据库"})
		res, execErr := ExecuteRequest(t.Context(), r, ExecOptions{DesktopOnline: true})
		if execErr != nil {
			hub.Done(r.ID, approve.Outcome{OK: false, Error: execErr.Error()})
			return
		}
		data, _ := json.Marshal(res)
		hub.Done(r.ID, approve.Outcome{OK: true, Data: data})
	}()
	text, isErr = callText(t, cs, "db_execute", map[string]any{
		"connections": []string{"节点库A", "节点库B", "节点库C"},
		"sql":         "UPDATE items SET value = 55 WHERE id = 1",
		"reason":      "仅升级部分节点",
	})
	if isErr || !strings.Contains(text, `"total": 2`) || !strings.Contains(text, `"succeeded": 2`) {
		t.Fatalf("子集执行失败：%v %s", isErr, text)
	}
	if readTestSQLiteVal(t, f1) != 55 || readTestSQLiteVal(t, f2) != 99 || readTestSQLiteVal(t, f3) != 55 {
		t.Fatalf("未勾选的节点库B不应被修改：%d %d %d", readTestSQLiteVal(t, f1), readTestSQLiteVal(t, f2), readTestSQLiteVal(t, f3))
	}
}

func TestDBExecuteBatchFailureModesAndTOCTOU(t *testing.T) {
	home := mcpDatabaseTestHome(t)
	st := settings.Defaults()
	st.MCP.AllowChanges = true
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	c1, f1 := makeTestSQLite(t, home, "好库1", true)
	cBad, _ := makeTestSQLite(t, home, "缺表库", false)
	c2, f2 := makeTestSQLite(t, home, "好库2", true)

	// 1. onFailure=stop（默认）：第 2 个库出错后立即停止，第 3 个库保持原值且标记 skipped
	rStop := approve.Request{
		Action: "db-exec",
		Stmts:  []string{"UPDATE items SET value = 10 WHERE id = 1"},
		DBTargets: []approve.DBTarget{
			{DB: c1.ID},
			{DB: cBad.ID},
			{DB: c2.ID},
		},
	}
	if err := PrepareRequest(&rStop); err != nil {
		t.Fatal(err)
	}
	resStop, errStop := ExecuteRequest(t.Context(), rStop, ExecOptions{DesktopOnline: true})
	if errStop == nil {
		t.Fatalf("stop 模式应返回错误：res=%+v", resStop)
	}
	rawStop, _ := json.Marshal(resStop)
	if !strings.Contains(string(rawStop), `"succeeded":1`) || !strings.Contains(string(rawStop), `"skipped":1`) {
		t.Fatalf("stop 汇总不对：%s", rawStop)
	}
	if readTestSQLiteVal(t, f1) != 10 || readTestSQLiteVal(t, f2) != 1 {
		t.Fatalf("stop 模式不应改好库2：%d %d", readTestSQLiteVal(t, f1), readTestSQLiteVal(t, f2))
	}

	// 2. onFailure=continue：第 2 个库出错后继续执行第 3 个库
	rCont := approve.Request{
		Action:    "db-exec",
		OnFailure: "continue",
		Stmts:     []string{"UPDATE items SET value = 20 WHERE id = 1"},
		DBTargets: []approve.DBTarget{
			{DB: c1.ID},
			{DB: cBad.ID},
			{DB: c2.ID},
		},
	}
	if err := PrepareRequest(&rCont); err != nil {
		t.Fatal(err)
	}
	resCont, errCont := ExecuteRequest(t.Context(), rCont, ExecOptions{DesktopOnline: true})
	if errCont == nil {
		t.Fatalf("continue 模式有失败库时仍应返回汇总错误：res=%+v", resCont)
	}
	rawCont, _ := json.Marshal(resCont)
	if !strings.Contains(string(rawCont), `"succeeded":2`) || !strings.Contains(string(rawCont), `"failed":1`) || !strings.Contains(string(rawCont), `"skipped":0`) {
		t.Fatalf("continue 汇总不对：%s", rawCont)
	}
	if readTestSQLiteVal(t, f1) != 20 || readTestSQLiteVal(t, f2) != 20 {
		t.Fatalf("continue 模式应更新好库2：%d %d", readTestSQLiteVal(t, f1), readTestSQLiteVal(t, f2))
	}

	// 3. TOCTOU：确认后篡改第 2 个目标连接，整批执行前直接中止，连第 1 个库也不动
	rToctou := approve.Request{
		Action: "db-exec",
		Stmts:  []string{"UPDATE items SET value = 30 WHERE id = 1"},
		DBTargets: []approve.DBTarget{
			{DB: c1.ID},
			{DB: c2.ID},
		},
	}
	if err := PrepareRequest(&rToctou); err != nil {
		t.Fatal(err)
	}
	mut := *c2
	mut.File = filepath.Join(home, "other.sqlite")
	if _, err := dbx.Save(mut, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ExecuteRequest(t.Context(), rToctou, ExecOptions{DesktopOnline: true}); err == nil || !strings.Contains(err.Error(), "被改过了") {
		t.Fatalf("TOCTOU 变更应整批中止：%v", err)
	}
	if readTestSQLiteVal(t, f1) != 20 {
		t.Fatalf("TOCTOU 中止时绝不能提前改动好库1：%d", readTestSQLiteVal(t, f1))
	}
}

func TestDBExecuteBatchValidationAndRedisBatch(t *testing.T) {
	home := mcpDatabaseTestHome(t)
	file := filepath.Join(home, "approver.json")
	oldFile := approverFile
	approverFile = func() string { return file }
	t.Cleanup(func() { approverFile = oldFile })

	shop := writeProject(t, filepath.Join(t.TempDir(), "shop"), shopYAML)
	cfg, _ := json.Marshal(shop)
	conns := `{"connections":[
 {"id":"m1","name":"业务库1","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","database":"app1","ai":true,"aiWrite":true},
 {"id":"m2","name":"业务库2","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","database":"app2","ai":true,"aiWrite":true},
 {"id":"ro","name":"只读库","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","database":"app3","ai":true,"aiWrite":true,"readOnly":true},
 {"id":"pg1","name":"PG库","kind":"postgres","host":"127.0.0.1","port":5432,"user":"postgres","database":"app","ai":true,"aiWrite":true},
 {"id":"prod","name":"生产库","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","ai":true,"aiWrite":true,"via":{"config":` + string(cfg) + `,"target":"prod"}},
 {"id":"r1","name":"缓存1","kind":"redis","host":"127.0.0.1","port":6379,"database":"0","ai":true,"aiWrite":true},
 {"id":"r2","name":"缓存2","kind":"redis","host":"127.0.0.1","port":6380,"database":"1","ai":true,"aiWrite":true}
]}`
	os.MkdirAll(filepath.Join(home, "db"), 0o700)
	if err := os.WriteFile(filepath.Join(home, "db", "connections.json"), []byte(conns), 0o600); err != nil {
		t.Fatal(err)
	}
	st := settings.Defaults()
	st.MCP.AllowChanges = true
	st.Desktop.Projects = []settings.Project{{Path: shop, Name: "商城"}}
	settings.Save(st)
	cs := connect(t, home)

	expectErr := func(tool string, args map[string]any, want string) {
		t.Helper()
		if text, isErr := callText(t, cs, tool, args); !isErr || !strings.Contains(text, want) {
			t.Fatalf("%s 应报错含「%s」，实际 isErr=%v text=%s", tool, want, isErr, text)
		}
	}

	// 混用数据库类型、重复目标、含只读库、含生产库、非法 onFailure 都在确认前拦截
	expectErr("db_execute", map[string]any{"connections": []string{"业务库1", "PG库"}, "sql": "UPDATE t SET a=1 WHERE id=1", "reason": "x"}, "同一种数据库类型")
	expectErr("db_execute", map[string]any{"connections": []string{"m1", "业务库1"}, "sql": "UPDATE t SET a=1 WHERE id=1", "reason": "x"}, "重复")
	expectErr("db_execute", map[string]any{"connections": []string{"m1/app1", "m1/APP1"}, "sql": "UPDATE t SET a=1 WHERE id=1", "reason": "x"}, "重复")
	expectErr("db_execute", map[string]any{"connections": []string{"业务库1", "只读库"}, "sql": "UPDATE t SET a=1 WHERE id=1", "reason": "x"}, "只读")
	expectErr("db_execute", map[string]any{"connections": []string{"业务库1", "生产库"}, "sql": "UPDATE t SET a=1 WHERE id=1", "reason": "x"}, "生产服务器")
	expectErr("db_execute", map[string]any{"connections": []string{"业务库1", "业务库2"}, "onFailure": "ignore", "sql": "UPDATE t SET a=1 WHERE id=1", "reason": "x"}, "onFailure")
	expectErr("redis_execute", map[string]any{"connections": []string{"缓存1", "业务库1"}, "commands": "SET k 1", "reason": "x"}, "不是 Redis")

	// 支持 "连接名/库名" 语法在同连接多库与批量 Redis 上生成完整预览
	hub := approve.NewHub(file)
	hub.Prepare = PrepareRequest
	reqs := make(chan approve.Request, 4)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	go func() {
		r := <-reqs
		if len(r.DBTargets) != 2 || r.DBTargets[0].Database != "tenant_a" || r.DBTargets[1].Database != "tenant_b" {
			t.Errorf("conn/db 解析不对：%+v", r.DBTargets)
		}
		hub.Decide(r.ID, approve.Decision{Note: "拒绝"})
	}()
	expectErr("db_execute", map[string]any{"connections": []string{"业务库1/tenant_a", "业务库1/tenant_b"}, "sql": "UPDATE cfg SET v=1 WHERE k='a'", "reason": "多租户同步"}, "没有执行批量改数据库 2 个库")

	go func() {
		r := <-reqs
		if len(r.DBTargets) != 2 || r.DBKind != dbx.Redis || r.DBTargets[0].Database != "3" || r.DBTargets[1].Database != "4" || !strings.Contains(r.Danger, "DEL") {
			t.Errorf("批量 Redis 预览不对：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Note: "拒绝"})
	}()
	expectErr("redis_execute", map[string]any{"connections": []string{"缓存1/3", "缓存2/4"}, "commands": "SET k 1\nDEL old", "reason": "清缓存"}, "没有执行批量改数据库 2 个库")
}

func TestDBExecuteBatchClientConfirmChannels(t *testing.T) {
	home := mcpDatabaseTestHome(t)
	file := filepath.Join(home, "approver.json")
	oldFile := approverFile
	approverFile = func() string { return file }
	t.Cleanup(func() { approverFile = oldFile })

	oldMin := minAnswer
	minAnswer = 0
	t.Cleanup(func() { minAnswer = oldMin })

	st := settings.Defaults()
	st.MCP.AllowChanges = true
	st.MCP.ConfirmIn = "client"
	st.MCP.ClientConfirmScope = "all"
	st.MCP.ClientConfirmFallback = "two_step"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	_, f1 := makeTestSQLite(t, home, "直连库1", true)
	_, f2 := makeTestSQLite(t, home, "直连库2", true)

	// 1. MCP App 卡片渠道（离线直接执行批量 SQLite）
	csApp := connectMCPApp(t, home)
	r1, err := csApp.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "db_execute",
		Arguments: map[string]any{
			"connections": []string{"直连库1", "直连库2"},
			"onFailure":   "continue",
			"sql":         "UPDATE items SET value = 33 WHERE id = 1",
			"reason":      "卡片批量更新",
		},
	})
	if err != nil || r1.IsError {
		t.Fatalf("MCP App 发起批量改库失败：%v %+v", err, r1)
	}
	sc, ok := r1.StructuredContent.(map[string]any)
	if !ok || sc["kind"] != "ferry-confirm-card" || sc["onFailure"] != "continue" {
		t.Fatalf("卡片结构化数据不对：%#v", r1.StructuredContent)
	}
	targets, _ := sc["dbTargets"].([]any)
	if len(targets) != 2 {
		t.Fatalf("卡片缺少 2 个 dbTargets：%#v", sc["dbTargets"])
	}
	tok := appCardToken(t, r1)
	dec, err := csApp.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "mcp_app_decide",
		Arguments: map[string]any{
			"approvalId": sc["approvalId"],
			"appToken":   tok,
			"decision":   "approve",
		},
	})
	if err != nil || dec.IsError {
		t.Fatalf("卡片确认执行失败：%v %+v", err, dec)
	}
	// 等待后台直接执行完成
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		stRes, _ := csApp.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "mcp_app_status",
			Arguments: map[string]any{"approvalId": sc["approvalId"], "appToken": tok},
		})
		if m, ok := stRes.StructuredContent.(map[string]any); ok && m["state"] == "done" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if readTestSQLiteVal(t, f1) != 33 || readTestSQLiteVal(t, f2) != 33 {
		t.Fatalf("MCP App 卡片批准后两个库都应更新为 33：%d %d", readTestSQLiteVal(t, f1), readTestSQLiteVal(t, f2))
	}

	// 2. 两段式确认渠道（confirm_change）直接执行批量 SQLite
	csTwo := connect(t, home)
	text, isErr := callText(t, csTwo, "db_execute", map[string]any{
		"connections": []string{"直连库1", "直连库2"},
		"sql":         "UPDATE items SET value = 44 WHERE id = 1",
		"reason":      "两段式批量更新",
	})
	if isErr || !strings.Contains(text, "confirmArgs") {
		t.Fatalf("两段式应返回 confirmArgs：%v %s", isErr, text)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatal(err)
	}
	confirmArgs, _ := payload["confirmArgs"].(map[string]any)
	if len(confirmArgs) == 0 {
		t.Fatalf("未解析到 confirmArgs：%s", text)
	}
	doneText, isErr := callText(t, csTwo, "confirm_change", confirmArgs)
	if isErr || !strings.Contains(doneText, `"succeeded": 2`) {
		t.Fatalf("两段式 confirm_change 执行失败：%v %s", isErr, doneText)
	}
	if readTestSQLiteVal(t, f1) != 44 || readTestSQLiteVal(t, f2) != 44 {
		t.Fatalf("两段式批准后两个库都应更新为 44：%d %d", readTestSQLiteVal(t, f1), readTestSQLiteVal(t, f2))
	}
}

// TestB009BatchDBApprovalEstimateJSONContract 端到端验证批量改库审批的 JSON 线缆格式与 MCP App 卡片
// 结构化数据均使用 dbEstimate / dbEstimateMax（与前端 McpDBTarget / ConfirmDBTarget 契约一致），
// 不再出现 estimate / estimateMax 字段漂移导致逐库估算与高危标红丢失。
func TestB009BatchDBApprovalEstimateJSONContract(t *testing.T) {
	home := mcpDatabaseTestHome(t)
	_ = home
	req := approve.Request{
		ID:            "op-b009",
		Action:        "db-exec",
		DBKind:        dbx.MySQL,
		OnFailure:     "stop",
		DBEstimate:    "订单库A：约 12 行；订单库B：约 2500 行",
		DBEstimateMax: 2500,
		Stmts:         []string{"UPDATE orders SET state = 1 WHERE tenant_id = 7"},
		DBTargets: []approve.DBTarget{
			{
				DB:          "m1",
				DBName:      "订单库A",
				DBKind:      dbx.MySQL,
				Database:    "orders_a",
				Target:      "test-1",
				Host:        "10.0.0.1",
				Estimate:    "约 12 行",
				EstimateMax: 12,
			},
			{
				DB:          "m2",
				DBName:      "订单库B",
				DBKind:      dbx.MySQL,
				Database:    "orders_b",
				Target:      "test-2",
				Host:        "10.0.0.2",
				Estimate:    "约 2500 行",
				EstimateMax: 2500,
			},
		},
	}

	// 1. 桌面审批 Hub 线缆 JSON（McpApprovals.vue 消费）
	rawWire, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(rawWire, &wire); err != nil {
		t.Fatal(err)
	}
	wireTargets, ok := wire["dbTargets"].([]any)
	if !ok || len(wireTargets) != 2 {
		t.Fatalf("线缆 JSON 缺少 2 个 dbTargets：%s", rawWire)
	}
	assertTargetEstimate := func(label string, item map[string]any, wantEst string, wantMax float64) {
		t.Helper()
		if _, legacy := item["estimate"]; legacy {
			t.Fatalf("%s 不应再使用旧字段 estimate：%#v", label, item)
		}
		if _, legacy := item["estimateMax"]; legacy {
			t.Fatalf("%s 不应再使用旧字段 estimateMax：%#v", label, item)
		}
		if item["dbEstimate"] != wantEst {
			t.Fatalf("%s dbEstimate 期望 %q，实际 %#v", label, wantEst, item["dbEstimate"])
		}
		if item["dbEstimateMax"] != wantMax {
			t.Fatalf("%s dbEstimateMax 期望 %v，实际 %#v", label, wantMax, item["dbEstimateMax"])
		}
	}
	assertTargetEstimate("wire[0]", wireTargets[0].(map[string]any), "约 12 行", 12)
	assertTargetEstimate("wire[1]", wireTargets[1].(map[string]any), "约 2500 行", 2500)

	// 2. MCP App 确认卡片 StructuredContent（confirm.ts / confirm_app.html 消费）
	s, _ := newServer(Options{Version: "test", Dir: t.TempDir()})
	defer s.pool.Close()
	cardRes, err := s.startMCPAppConfirm(req, "prep-tok", true)
	if err != nil {
		t.Fatalf("startMCPAppConfirm 失败：%v", err)
	}
	defer func() {
		s.mu.Lock()
		for _, c := range s.appCards {
			if c.timer != nil {
				c.timer.Stop()
			}
		}
		s.mu.Unlock()
	}()
	_ = appCardToken(t, cardRes)
	sc := cardRes.StructuredContent.(map[string]any)
	scTargets, ok := sc["dbTargets"].([]any)
	if !ok || len(scTargets) != 2 {
		t.Fatalf("MCP App StructuredContent 缺少 2 个 dbTargets：%#v", sc["dbTargets"])
	}
	assertTargetEstimate("card[0]", scTargets[0].(map[string]any), "约 12 行", 12)
	assertTargetEstimate("card[1]", scTargets[1].(map[string]any), "约 2500 行", 2500)
	if sc["dbEstimate"] != req.DBEstimate || sc["dbEstimateMax"] != float64(2500) {
		t.Fatalf("MCP App 顶层 dbEstimate/dbEstimateMax 丢失：%#v", sc)
	}
}

// startFakeRedisAuditServer 启动本地最小 RESP2 服务端，验证 MCP 离线 execOneDB 对 Redis 命令与报错的审计脱敏。
func startFakeRedisAuditServer(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFakeRedisAuditConn(c)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func serveFakeRedisAuditConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	inTx := false
	var txCmds [][]string
	for {
		args, err := readTestRESPArray(r)
		if err != nil || len(args) == 0 {
			return
		}
		cmd := strings.ToUpper(args[0])
		if inTx && cmd != "EXEC" && cmd != "DISCARD" {
			txCmds = append(txCmds, args)
			_, _ = io.WriteString(c, "+QUEUED\r\n")
			continue
		}
		switch cmd {
		case "HELLO":
			_, _ = io.WriteString(c, "-ERR unknown command 'HELLO'\r\n")
		case "INFO":
			body := "# Server\r\nredis_version:7.2.0\r\n"
			_, _ = fmt.Fprintf(c, "$%d\r\n%s\r\n", len(body), body)
		case "PING":
			_, _ = io.WriteString(c, "+PONG\r\n")
		case "SELECT", "CLIENT":
			_, _ = io.WriteString(c, "+OK\r\n")
		case "MULTI":
			inTx = true
			txCmds = nil
			_, _ = io.WriteString(c, "+OK\r\n")
		case "DISCARD":
			inTx = false
			txCmds = nil
			_, _ = io.WriteString(c, "+OK\r\n")
		case "EXEC":
			inTx = false
			_, _ = fmt.Fprintf(c, "*%d\r\n", len(txCmds))
			for _, tc := range txCmds {
				if len(tc) >= 2 && tc[1] == "fail:secret" {
					_, _ = io.WriteString(c, "-ERR rejected value RedisSecretErrPayload\r\n")
				} else {
					_, _ = io.WriteString(c, "+OK\r\n")
				}
			}
			txCmds = nil
		default:
			_, _ = io.WriteString(c, "+OK\r\n")
		}
	}
}

func readTestRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("bad resp array %q", line)
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		if !strings.HasPrefix(hdr, "$") {
			return nil, fmt.Errorf("bad resp bulk %q", hdr)
		}
		sz, err := strconv.Atoi(hdr[1:])
		if err != nil || sz < 0 {
			return nil, fmt.Errorf("bad resp bulk len %q", hdr)
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		out = append(out, string(buf[:sz]))
	}
	return out, nil
}

// startFakeMongoAuditServer 启动本地最小 MongoDB OP_QUERY/OP_MSG 服务端，
// 验证 MCP 离线 execOneDB 对 MongoDB 写入文档与报错的审计脱敏。
func startFakeMongoAuditServer(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFakeMongoAuditConn(c)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func serveFakeMongoAuditConn(c net.Conn) {
	defer c.Close()
	var nextID int32 = 1
	for {
		var hdr [16]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return
		}
		msgLen := int(binary.LittleEndian.Uint32(hdr[0:4]))
		reqID := int32(binary.LittleEndian.Uint32(hdr[4:8]))
		opCode := int32(binary.LittleEndian.Uint32(hdr[12:16]))
		if msgLen < 16 || msgLen > 4<<20 {
			return
		}
		body := make([]byte, msgLen-16)
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}

		var cmdDoc bson.D
		switch opCode {
		case 2004: // OP_QUERY (initial handshake)
			pos := 4 // flags
			for pos < len(body) && body[pos] != 0 {
				pos++
			}
			pos++    // NUL
			pos += 8 // numberToSkip + numberToReturn
			if pos+4 > len(body) {
				return
			}
			dlen := int(binary.LittleEndian.Uint32(body[pos : pos+4]))
			if pos+dlen > len(body) {
				return
			}
			_ = bson.Unmarshal(body[pos:pos+dlen], &cmdDoc)
		case 2013: // OP_MSG
			if len(body) < 9 || body[4] != 0 {
				return
			}
			dlen := int(binary.LittleEndian.Uint32(body[5:9]))
			if 5+dlen > len(body) {
				return
			}
			_ = bson.Unmarshal(body[5:5+dlen], &cmdDoc)
		default:
			return
		}

		cmdName := ""
		var cmdVal any
		if len(cmdDoc) > 0 {
			cmdName = strings.ToLower(cmdDoc[0].Key)
			cmdVal = cmdDoc[0].Value
		}

		var replyDoc bson.D
		switch cmdName {
		case "ismaster", "hello":
			replyDoc = bson.D{
				{Key: "ok", Value: int32(1)},
				{Key: "isWritablePrimary", Value: true},
				{Key: "ismaster", Value: true},
				{Key: "maxBsonObjectSize", Value: int32(16777216)},
				{Key: "maxMessageSizeBytes", Value: int32(48000000)},
				{Key: "maxWriteBatchSize", Value: int32(100000)},
				{Key: "minWireVersion", Value: int32(0)},
				{Key: "maxWireVersion", Value: int32(21)},
			}
		case "buildinfo":
			replyDoc = bson.D{
				{Key: "ok", Value: int32(1)},
				{Key: "version", Value: "7.0.0"},
			}
		case "insert":
			if col, _ := cmdVal.(string); col == "users_dup" {
				replyDoc = bson.D{
					{Key: "ok", Value: int32(0)},
					{Key: "code", Value: int32(11000)},
					{Key: "codeName", Value: "DuplicateKey"},
					{Key: "errmsg", Value: `E11000 duplicate key error collection: app.users_dup dup key: { password: "MongoSecretErrPayload" }`},
				}
			} else {
				replyDoc = bson.D{{Key: "ok", Value: int32(1)}, {Key: "n", Value: int32(1)}}
			}
		default:
			replyDoc = bson.D{{Key: "ok", Value: int32(1)}}
		}

		docBytes, err := bson.Marshal(replyDoc)
		if err != nil {
			return
		}
		nextID++
		var resp []byte
		if opCode == 2004 { // OP_REPLY
			total := 16 + 20 + len(docBytes)
			resp = make([]byte, total)
			binary.LittleEndian.PutUint32(resp[0:4], uint32(total))
			binary.LittleEndian.PutUint32(resp[4:8], uint32(nextID))
			binary.LittleEndian.PutUint32(resp[8:12], uint32(reqID))
			binary.LittleEndian.PutUint32(resp[12:16], 1)
			binary.LittleEndian.PutUint32(resp[32:36], 1) // numberReturned = 1
			copy(resp[36:], docBytes)
		} else { // OP_MSG
			total := 16 + 4 + 1 + len(docBytes)
			resp = make([]byte, total)
			binary.LittleEndian.PutUint32(resp[0:4], uint32(total))
			binary.LittleEndian.PutUint32(resp[4:8], uint32(nextID))
			binary.LittleEndian.PutUint32(resp[8:12], uint32(reqID))
			binary.LittleEndian.PutUint32(resp[12:16], 2013)
			resp[20] = 0 // section kind 0
			copy(resp[21:], docBytes)
		}
		if _, err := c.Write(resp); err != nil {
			return
		}
	}
}

// TestR15OfflineExecOneDBAuditRedactionRedisAndMongo 验证 MCP 离线直连执行路径 execOneDB
// 对 Redis、MongoDB 与 SQL 的写操作审计摘要及错误均做彻底脱敏，绝不将明文值、口令、文档体或原始错误落盘到 audit.jsonl。
func TestR15OfflineExecOneDBAuditRedactionRedisAndMongo(t *testing.T) {
	home := mcpDatabaseTestHome(t)
	t.Cleanup(func() { dbx.Default.InvalidateAll() })
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)

	redisHost, redisPort := startFakeRedisAuditServer(t)
	mongoHost, mongoPort := startFakeMongoAuditServer(t)

	cnRedis, err := dbx.Save(dbx.Conn{
		Kind:     dbx.Redis,
		Name:     "离线Redis",
		Host:     redisHost,
		Port:     redisPort,
		Database: "0",
		AI:       true,
		AIWrite:  true,
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cnMongo, err := dbx.Save(dbx.Conn{
		Kind:     dbx.MongoDB,
		Name:     "离线Mongo",
		Host:     mongoHost,
		Port:     mongoPort,
		Database: "app",
		Direct:   true,
		AI:       true,
		AIWrite:  true,
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cnSQLite, _ := makeTestSQLite(t, home, "离线SQLite", true)

	st := settings.Defaults()
	st.MCP.AllowChanges = true
	ctx := context.Background()

	// 1. Redis 正常写入：SET api:token SuperSecretVal
	if res, err := execOneDB(ctx, st, cnRedis, nil, nil, "0", []string{"SET api:token SuperSecretVal"}, "", quiet{}, nil, os.Getenv); err != nil || res == nil || !res.OK {
		t.Fatalf("Redis SET 执行失败：res=%+v err=%v", res, err)
	}

	// 2. Redis 敏感配置命令：CONFIG SET requirepass MyPass123（即使校验拦截失败也会记审计，绝不能落口令或 sha256）
	if _, err := execOneDB(ctx, st, cnRedis, nil, nil, "0", []string{"CONFIG SET requirepass MyPass123"}, "", quiet{}, nil, os.Getenv); err == nil {
		t.Fatal("CONFIG SET requirepass 应被 Redis AI 写规则拒绝")
	}

	// 3. Redis 服务端执行报错回显敏感值：调用方仍拿到原始错误排障，但审计必须脱敏
	if _, err := execOneDB(ctx, st, cnRedis, nil, nil, "0", []string{"SET fail:secret RedisRuntimeSecret"}, "", quiet{}, nil, os.Getenv); err == nil || !strings.Contains(err.Error(), "RedisSecretErrPayload") {
		t.Fatalf("Redis 报错应返回原始诊断错误给调用方：%v", err)
	}

	// 4. MongoDB 正常插入文档：真实 insertOne 语法
	if res, err := execOneDB(ctx, st, cnMongo, nil, nil, "app", []string{
		`{"operation":"insertOne","collection":"users","document":{"password":"MongoSecret123","email":"u@secret.test"}}`,
	}, "", quiet{}, nil, os.Getenv); err != nil || res == nil || !res.OK {
		t.Fatalf("MongoDB insertOne 执行失败：res=%+v err=%v", res, err)
	}

	// 5. MongoDB 服务端报错回显文档敏感字段：调用方拿到原始错误，审计脱敏
	if _, err := execOneDB(ctx, st, cnMongo, nil, nil, "app", []string{
		`{"operation":"insertOne","collection":"users_dup","document":{"password":"MongoSecretDup999"}}`,
	}, "", quiet{}, nil, os.Getenv); err == nil || !strings.Contains(err.Error(), "MongoSecretErrPayload") {
		t.Fatalf("MongoDB 报错应返回原始诊断错误给调用方：%v", err)
	}

	// 6. MongoDB 非法字段名 {"op":"insertOne",...}：摘要退化为 #1 MONGO，同样绝不落明文密码
	if _, err := execOneDB(ctx, st, cnMongo, nil, nil, "app", []string{
		`{"op":"insertOne","collection":"users","document":{"password":"MongoSecretLegacy123"}}`,
	}, "", quiet{}, nil, os.Getenv); err == nil {
		t.Fatal("MongoDB 未知字段 op 应返回解析错误")
	}

	// 7. SQL (SQLite) 失败：通过 dbx.SanitizeAuditDBError 脱敏，绝不落字面量或原始 SQLite 错误
	if _, err := execOneDB(ctx, st, cnSQLite, nil, nil, "", []string{
		"INSERT INTO missing_secret_tbl(password) VALUES ('SqlSecretLeak789')",
	}, "", quiet{}, nil, os.Getenv); err == nil {
		t.Fatal("SQLite 插入不存在表应失败")
	}

	// 检查落盘 audit.jsonl（LocalAuditLog 返回新在前，共 7 条）
	entries, err := engine.LocalAuditLog(proto.AuditQuery{Limit: 20}, "", "")
	if err != nil {
		t.Fatalf("读取本机审计日志失败：%v", err)
	}
	if len(entries) != 7 {
		t.Fatalf("期望写入 7 条审计记录，实际 %d 条：%+v", len(entries), entries)
	}

	// 按时间正序检查每条审计记录的 Kind / Result / Detail / Error
	// entries[6]=#1 Redis SET, [5]=#2 Redis CONFIG, [4]=#3 Redis fail, [3]=#4 Mongo ok, [2]=#5 Mongo err, [1]=#6 Mongo op, [0]=#7 SQLite err
	eRedisSet := entries[6]
	if eRedisSet.Kind != "redis-exec" || eRedisSet.Result != "ok" || !strings.Contains(eRedisSet.Detail, "#1 SET key=api:token args=2 sha256=") {
		t.Fatalf("#1 Redis SET 审计异常：%+v", eRedisSet)
	}
	eRedisCfg := entries[5]
	if eRedisCfg.Kind != "redis-exec" || eRedisCfg.Result != "failed" ||
		eRedisCfg.Detail != "请求 1 条\n#1 CONFIG SET args=2" ||
		strings.Contains(eRedisCfg.Detail, "sha256=") ||
		eRedisCfg.Error != dbx.SanitizeAuditDBError(dbx.Redis).Error() {
		t.Fatalf("#2 Redis CONFIG SET 审计异常：%+v", eRedisCfg)
	}
	eRedisFail := entries[4]
	if eRedisFail.Kind != "redis-exec" || eRedisFail.Result != "failed" ||
		!strings.Contains(eRedisFail.Detail, "#1 SET key=fail:secret args=2 sha256=") ||
		eRedisFail.Error != dbx.SanitizeAuditDBError(dbx.Redis).Error() {
		t.Fatalf("#3 Redis 运行时失败审计异常：%+v", eRedisFail)
	}
	eMongoOK := entries[3]
	if eMongoOK.Kind != "db-exec" || eMongoOK.Result != "ok" ||
		eMongoOK.Detail != "请求 1 条\n#1 insertOne collection=users docFields=2" || eMongoOK.Error != "" {
		t.Fatalf("#4 MongoDB 成功审计异常：%+v", eMongoOK)
	}
	eMongoErr := entries[2]
	if eMongoErr.Kind != "db-exec" || eMongoErr.Result != "failed" ||
		eMongoErr.Detail != "请求 1 条\n#1 insertOne collection=users_dup docFields=1" ||
		eMongoErr.Error != dbx.SanitizeAuditDBError(dbx.MongoDB).Error() {
		t.Fatalf("#5 MongoDB 失败审计异常：%+v", eMongoErr)
	}
	eMongoOp := entries[1]
	if eMongoOp.Kind != "db-exec" || eMongoOp.Result != "failed" ||
		eMongoOp.Detail != "请求 1 条\n#1 MONGO" ||
		eMongoOp.Error != dbx.SanitizeAuditDBError(dbx.MongoDB).Error() {
		t.Fatalf("#6 MongoDB 非法 op 审计异常：%+v", eMongoOp)
	}
	eSQLFail := entries[0]
	if eSQLFail.Kind != "db-exec" || eSQLFail.Result != "failed" ||
		!strings.Contains(eSQLFail.Detail, "#1 INSERT missing_secret_tbl sha256=") ||
		eSQLFail.Error != dbx.SanitizeAuditDBError(dbx.SQLite).Error() {
		t.Fatalf("#7 SQLite 失败审计异常：%+v", eSQLFail)
	}

	// 全文件扫描 audit.jsonl：绝不允许任何明文凭据或原始错误载荷落盘
	rawAudit, err := os.ReadFile(filepath.Join(home, "audit.jsonl"))
	if err != nil {
		t.Fatalf("读取 audit.jsonl 失败：%v", err)
	}
	auditText := string(rawAudit)
	for _, secret := range []string{
		"SuperSecretVal",
		"MyPass123",
		"RedisRuntimeSecret",
		"RedisSecretErrPayload",
		"MongoSecret123",
		"u@secret.test",
		"MongoSecretDup999",
		"MongoSecretErrPayload",
		"MongoSecretLegacy123",
		"SqlSecretLeak789",
		"no such table",
	} {
		if strings.Contains(auditText, secret) {
			t.Fatalf("audit.jsonl 泄露明文凭据或原始错误 %q：\n%s", secret, auditText)
		}
	}
}
