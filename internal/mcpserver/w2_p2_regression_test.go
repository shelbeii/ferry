package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/approve"
	"github.com/captain/ferry/internal/dbx"
	"github.com/captain/ferry/internal/flock"
	"github.com/captain/ferry/internal/settings"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	sqlite "github.com/ncruces/go-sqlite3/driver"
)

// TestB004MCPAppStatusExpirationFinishesOpAndCancelsPrepareToken 验证 mcpAppStatus 抢先于 card.timer
// 命中过期分支时，同样执行 o.cardRejectMsg、approve.Cancel、card-states 持久化与 finishOp，
// 绝不把 op 永久僵尸挂起在 waiting。
func TestB004MCPAppStatusExpirationFinishesOpAndCancelsPrepareToken(t *testing.T) {
	shop, file := setupConfirmEnv(t)
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	hub := approve.NewHub(file)
	AttachApprovalHandlers(hub)
	unsub, err := hub.Subscribe(func(string, any) {})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	s, _ := newServer(Options{Version: "test", Dir: filepath.Dir(shop)})
	defer s.pool.Close()

	// 先在桌面端 Hub 预检拿到真实 prepareToken
	prep, err := approve.Prepare(context.Background(), file, approve.Request{
		ID:      "op-b004-exp",
		Session: s.session,
		Client:  "ide 1.0",
		Action:  "restart",
		Project: "shop",
		Config:  shop,
		Target:  "test",
		Apps:    []string{"api"},
		Reason:  "验证过期路径收尾",
	})
	if err != nil || !prep.Eligible || prep.Token == "" {
		t.Fatalf("Prepare 失败：prep=%+v err=%v", prep, err)
	}

	res, err := s.startMCPAppConfirm(prep.Request, prep.Token, true)
	if err != nil {
		t.Fatalf("startMCPAppConfirm 失败：%v", err)
	}
	sc := res.StructuredContent.(map[string]any)
	approvalID := sc["approvalId"].(string)
	appToken := appCardToken(t, res)

	// 制造「已过 expiresAt 但 5 分钟 timer 尚未触发」窗口，同时有等待中的 task_status
	s.mu.Lock()
	card := s.appCards[approvalID]
	card.expiresAt = time.Now().Add(-time.Second)
	o := card.op
	s.mu.Unlock()

	waitDone := make(chan error, 1)
	go func() {
		_, werr := o.wait(context.Background(), nil, 5*time.Second)
		waitDone <- werr
	}()

	// mcpAppStatus 命中过期分支
	snapAny, err := s.mcpAppStatus(appStatusIn{ApprovalID: approvalID, AppToken: appToken})
	if err != nil {
		t.Fatalf("mcpAppStatus 过期查询不应报错：%v", err)
	}
	snap := snapAny.(map[string]any)
	if snap["state"] != "expired" {
		t.Fatalf("期望 state=expired，实际 %#v", snap)
	}

	// 1. op 必须已进入 done 且唤醒 task_status
	select {
	case werr := <-waitDone:
		if werr == nil || !strings.Contains(werr.Error(), "自动取消") {
			t.Fatalf("等待中的 task_status 应立即被唤醒并返回超时取消错误：%v", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("mcpAppStatus 过期路径未调用 finishOp，导致 task_status 永久阻塞")
	}

	o.mu.Lock()
	state := o.state
	rejectMsg := o.cardRejectMsg
	o.mu.Unlock()
	if state != "done" || rejectMsg == "" {
		t.Fatalf("op 应为 done 且写入 cardRejectMsg：state=%q rejectMsg=%q", state, rejectMsg)
	}

	// 2. 桌面端 prepareToken 已被 approve.Cancel 释放，无法再被 Commit
	if d, _, cerr := approve.Commit(context.Background(), file, prep.Token, s.session, approve.ConfirmEvidence{
		Channel: "mcp-app", Action: "accept", TookMs: 2000,
	}, nil, nil); cerr == nil && d.Approve {
		t.Fatalf("过期卡片的 prepareToken 未被 approve.Cancel 销毁：d=%+v", d)
	}

	// 3. 持久化状态保留为 expired（不被 finishOp 的 rejected 覆盖）
	if saved, found := loadPersistedCardState(o.cardStateKey); !found || saved.State != "expired" {
		t.Fatalf("持久化状态应保持 expired：found=%v saved=%+v", found, saved)
	}

	// 4. sweepOpsLocked 在 opRetainTTL 之后可回收该 op，无内存泄漏
	s.mu.Lock()
	s.sweepOpsLocked(time.Now().Add(opRetainTTL + time.Second))
	_, leaked := s.ops[prep.Request.ID]
	s.mu.Unlock()
	if leaked {
		t.Fatal("过期卡片对应的 op 未被 sweepOpsLocked 回收，存在泄漏")
	}
}

// TestB004MCPAppStatusConcurrentDecideAndCancelNoRace 并发调用 mcpAppStatus 与 mcpAppDecide(reject)/cancelOp，
// 验证 card.rejected / card.rejectMsg 不再在锁外读写，无数据竞争且状态收敛一致。
func TestB004MCPAppStatusConcurrentDecideAndCancelNoRace(t *testing.T) {
	setupConfirmEnv(t)
	s, _ := newServer(Options{Version: "test", Dir: t.TempDir()})
	defer s.pool.Close()

	for i := 0; i < 20; i++ {
		req := approve.Request{
			ID:      fmt.Sprintf("op-race-%d", i),
			Action:  "restart",
			Project: "shop",
			Target:  "test",
			Apps:    []string{"api"},
		}
		res, err := s.startMCPAppConfirm(req, "", false)
		if err != nil {
			t.Fatal(err)
		}
		sc := res.StructuredContent.(map[string]any)
		aid := sc["approvalId"].(string)
		tok := appCardToken(t, res)

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_, _ = s.mcpAppStatus(appStatusIn{ApprovalID: aid, AppToken: tok})
			}
		}()
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				_, _ = s.mcpAppDecide(context.Background(), nil, appDecideIn{
					ApprovalID: aid, AppToken: tok, Decision: "reject", Reason: "并发拒绝测试",
				})
			} else {
				_, _ = s.cancelOp(context.Background(), req.ID)
			}
		}()
		go func() {
			defer wg.Done()
			_, _ = s.mcpAppStatus(appStatusIn{ApprovalID: aid, AppToken: tok})
		}()
		wg.Wait()

		// 最终状态必须收敛为 rejected
		finalSnap, err := s.mcpAppStatus(appStatusIn{ApprovalID: aid, AppToken: tok})
		if err != nil {
			t.Fatalf("第 %d 轮终态查询失败：%v", i, err)
		}
		if finalSnap.(map[string]any)["state"] != "rejected" {
			t.Fatalf("第 %d 轮期望终态 rejected，实际 %#v", i, finalSnap)
		}
	}
}

// TestB006KeyAwareJSONRedactionInLogOutputAndCardTree 验证 redactLogArgs、redactJSON 与 redactTree
// 保留 JSON 键名上下文，不带固定前缀的明文密码/密钥均被脱敏，同时不误伤白名单与代号。
func TestB006KeyAwareJSONRedactionInLogOutputAndCardTree(t *testing.T) {
	// 1. calls.jsonl 入参脱敏：software_install params/extra、create_project serviceEnv、config_edit path+value
	logRaw := string(redactLogArgs(map[string]any{
		"params": map[string]any{
			"root_password":    "MyDbPass123",
			"safe_placeholder": "{{secret:mysql_root}}",
			"env_ref":          "${MYSQL_ROOT_PASSWORD}",
			"password_bool":    "false",
			"port":             "3306",
		},
		"extra": map[string]any{
			"requirepass": "RedisPass123",
			"masterauth":  "MasterAuth789",
		},
		"serviceEnv": map[string]any{
			"DB_PASSWORD": "EnvPassword999",
			"API_KEY":     "CustomKeyNoPrefix456",
			"APP_NAME":    "shop-api",
		},
		"edits": []map[string]any{
			{"op": "set", "path": "apps.api.service.env.DB_PASSWORD", "value": "CfgEditPlainPass!"},
			{"op": "set", "path": "apps.api.service.env[spring.datasource.password]", "value": "SpringPass 2026"},
			{"op": "set", "path": "apps.api.service.env.LOG_LEVEL", "value": "info"},
		},
		"keyword":                "ERROR",
		"hostKey":                "SHA256:abcdef123456",
		"auth":                   "password",
		"composeSecretsServices": []string{"api", "worker"},
	}))
	for _, leaked := range []string{
		"MyDbPass123", "RedisPass123", "MasterAuth789",
		"EnvPassword999", "CustomKeyNoPrefix456",
		"CfgEditPlainPass!", "SpringPass 2026",
	} {
		if strings.Contains(logRaw, leaked) {
			t.Fatalf("redactLogArgs 泄露明文凭据 %q：\n%s", leaked, logRaw)
		}
	}
	for _, kept := range []string{
		"{{secret:mysql_root}}", "${MYSQL_ROOT_PASSWORD}", `"password_bool":"false"`,
		`"port":"3306"`, `"APP_NAME":"shop-api"`, `"value":"info"`,
		`"keyword":"ERROR"`, `"hostKey":"SHA256:abcdef123456"`, `"auth":"password"`,
		`"composeSecretsServices":["api","worker"]`,
	} {
		if !strings.Contains(logRaw, kept) {
			t.Fatalf("redactLogArgs 不应误伤合法字段 %s：\n%s", kept, logRaw)
		}
	}

	// 2. redactJSON：db_query 返回的文档对象、传统 string 列与真实 *dbx.AIResult 对象列、MongoDB Extended JSON 单元格、config_get 结构化对象
	outJSON := redactJSON(map[string]any{
		"docs": []map[string]any{
			{"user": "alice", "password": "DocPlainPassword!", "api_secret": "DocSecretNoPrefix", "passphrase": "KeyPhrase!"},
		},
		"table": map[string]any{
			"columns": []string{"id", "username", "password", "access_key", "status"},
			"rows": [][]any{
				{"1", "bob", "RowPassPlain!", "RowAccessKeyPlain!", "active"},
			},
		},
		"sqlAIResult": &dbx.AIResult{
			Columns: []dbx.Column{
				{Name: "id", Type: "INT"},
				{Name: "username", Type: "VARCHAR"},
				{Name: "password", Type: "VARCHAR"},
				{Name: "api_secret", Type: "TEXT"},
				{Name: "meta", Type: "JSON"},
			},
			Rows: [][]any{
				{"1", "charlie", "RealSqlPassPlain!", "RealSqlApiSecret999", `{"role":"admin","passphrase":"sql-nested-passphrase","signing_key":"sk-sql-plain-123","authorization":"RawSqlAuthHeader","note":"a < b & c > d"}`},
				{"2", "dave", nil, "{{secret:sql_api_sec}}", `{"role":"viewer","bigId":9007199254740993}`},
			},
			Ms: 9,
		},
		"mongoAIResult": &dbx.AIResult{
			Columns: []dbx.Column{{Name: "document", Type: "JSON"}},
			Rows: [][]any{
				{`{"_id":{"$oid":"65f100000000000000000001"},"user":"alice","passphrase":"my-secret-pass","signing_key":"sk-plain-123","nested":{"master_key":"mk-plain-456","encryption_key":"ek-plain-789"}}`},
				{`[{"user":"carol","client_key":"ck-plain-000","items":[{"key":"DB_PASSWORD","value":"NestedKVPass!"}]}]`},
				{`{"user":"eve","passphrase":"trunc-passphrase","signing_key":"sk-trunc-999"...（已截断）`},
				{`[INFO] plain non-json cell {not-json}`},
			},
			Ms: 4,
		},
		"config": map[string]any{
			"env": map[string]any{
				"JWT_SECRET":  "JwtPlainSecretValue",
				"OAUTH_TOKEN": "OAuthPlainTokenValue",
				"SECRET_REF":  "{{secret:jwt_sec}}",
			},
		},
	})
	for _, leaked := range []string{
		"DocPlainPassword!", "DocSecretNoPrefix", "KeyPhrase!",
		"RowPassPlain!", "RowAccessKeyPlain!",
		"RealSqlPassPlain!", "RealSqlApiSecret999", "sql-nested-passphrase", "sk-sql-plain-123", "RawSqlAuthHeader",
		"my-secret-pass", "sk-plain-123", "mk-plain-456", "ek-plain-789",
		"ck-plain-000", "NestedKVPass!", "trunc-passphrase", "sk-trunc-999",
		"JwtPlainSecretValue", "OAuthPlainTokenValue",
	} {
		if strings.Contains(outJSON, leaked) {
			t.Fatalf("redactJSON 泄露明文凭据 %q：\n%s", leaked, outJSON)
		}
	}
	for _, kept := range []string{
		"alice", "bob", "charlie", "dave", "carol", "eve", "active",
		"{{secret:jwt_sec}}", "{{secret:sql_api_sec}}",
		"65f100000000000000000001", "a < b & c > d", "9007199254740993",
		"[INFO] plain non-json cell {not-json}",
	} {
		if !strings.Contains(outJSON, kept) {
			t.Fatalf("redactJSON 不应误伤非敏感值 %q：\n%s", kept, outJSON)
		}
	}

	// 验证 redactJSON 产物仍是合法 JSON，且真实 *dbx.AIResult 单元格被精确脱敏
	var parsedOut map[string]any
	if err := json.Unmarshal([]byte(outJSON), &parsedOut); err != nil {
		t.Fatalf("redactJSON 产物不是合法 JSON：%v\n%s", err, outJSON)
	}
	sqlRows := parsedOut["sqlAIResult"].(map[string]any)["rows"].([]any)
	sqlRow0 := sqlRows[0].([]any)
	if sqlRow0[2] != "******" || sqlRow0[3] != "******" {
		t.Fatalf("真实 *dbx.AIResult 敏感列应脱敏为 ******：%#v", sqlRow0)
	}
	var metaObj map[string]any
	if err := json.Unmarshal([]byte(sqlRow0[4].(string)), &metaObj); err != nil {
		t.Fatalf("SQL JSON 单元格脱敏后应仍是合法 JSON：%v (%q)", err, sqlRow0[4])
	}
	if metaObj["role"] != "admin" || metaObj["passphrase"] != "******" || metaObj["signing_key"] != "******" || metaObj["authorization"] != "******" {
		t.Fatalf("SQL JSON 单元格脱敏结果不对：%#v", metaObj)
	}
	mongoRows := parsedOut["mongoAIResult"].(map[string]any)["rows"].([]any)
	var mongoDoc0 map[string]any
	if err := json.Unmarshal([]byte(mongoRows[0].([]any)[0].(string)), &mongoDoc0); err != nil {
		t.Fatalf("MongoDB Extended JSON 单元格脱敏后应仍是合法 JSON：%v", err)
	}
	if mongoDoc0["user"] != "alice" || mongoDoc0["passphrase"] != "******" || mongoDoc0["signing_key"] != "******" {
		t.Fatalf("MongoDB Extended JSON 单元格脱敏结果不对：%#v", mongoDoc0)
	}

	// 3. redactTree：MCP App 卡片与结果结构化树（含真实 *dbx.AIResult 与 MongoDB Extended JSON）
	tree := redactTree(map[string]any{
		"result": map[string]any{
			"db_password": "TreePlainPassword!",
			"token":       "TreePlainToken!",
			"safe":        "ok",
		},
		"aiResult": &dbx.AIResult{
			Columns: []dbx.Column{{Name: "id", Type: "INT"}, {Name: "password", Type: "VARCHAR"}, {Name: "api_secret", Type: "TEXT"}},
			Rows:    [][]any{{"1", "TreeColPass!", "TreeColSecret!"}},
		},
		"mongoResult": &dbx.AIResult{
			Columns: []dbx.Column{{Name: "document", Type: "JSON"}},
			Rows:    [][]any{{`{"user":"alice","passphrase":"tree-passphrase","signing_key":"tree-signing-key"}`}},
		},
	})
	treeBytes, _ := json.Marshal(tree)
	for _, leaked := range []string{"TreePlainPassword!", "TreePlainToken!", "TreeColPass!", "TreeColSecret!", "tree-passphrase", "tree-signing-key"} {
		if strings.Contains(string(treeBytes), leaked) {
			t.Fatalf("redactTree 泄露明文凭据 %q：%s", leaked, treeBytes)
		}
	}
	if !strings.Contains(string(treeBytes), `"safe":"ok"`) {
		t.Fatalf("redactTree 不应破坏非敏感字段：%s", treeBytes)
	}
}

// TestR06RealDBQueryRedactsAIResultColumnsMongoJSONAndCallLog 端到端通过真实 SQLite + MCP db_query
// 验证真实 *dbx.AIResult（[]dbx.Column 对象列）、MongoDB Extended JSON 单元格与 calls.jsonl 入参均彻底脱敏。
func TestR06RealDBQueryRedactsAIResultColumnsMongoJSONAndCallLog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(func() {
		dbx.Default.InvalidateAll()
		appdir.Reset()
	})

	dbFile := filepath.Join(home, "r06.sqlite")
	db, err := sqlite.Open(filepath.ToSlash(dbFile))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE accounts(id INT, username TEXT, password TEXT, api_secret TEXT, document TEXT);
		INSERT INTO accounts VALUES (1, 'alice', 'PlainSqlPassR06!', 'PlainApiSecretR06!', '{"user":"alice","passphrase":"my-secret-pass","signing_key":"sk-plain-123"}');
		INSERT INTO accounts VALUES (2, 'bob', '{{secret:bob_pw}}', '', '{"user":"bob","note":"ordinary"}');
	`); err != nil {
		t.Fatal(err)
	}
	cn, err := dbx.Save(dbx.Conn{Kind: dbx.SQLite, Name: "R06测试库", File: dbFile, AI: true, AIWrite: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	cs := connect(t, home)
	out, isErr := callText(t, cs, "db_query", map[string]any{
		"connection": cn.ID,
		"sql":        "SELECT id, username, password, api_secret, document FROM accounts ORDER BY id",
	})
	if isErr {
		t.Fatalf("db_query 失败：%s", out)
	}
	for _, leaked := range []string{"PlainSqlPassR06!", "PlainApiSecretR06!", "my-secret-pass", "sk-plain-123"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("db_query 输出泄露明文敏感值 %q：\n%s", leaked, out)
		}
	}
	var got dbx.AIResult
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("db_query 输出不是合法 AIResult JSON：%v\n%s", err, out)
	}
	if len(got.Columns) != 5 || len(got.Rows) != 2 {
		t.Fatalf("db_query 返回行列数异常：%+v", got)
	}
	if got.Rows[0][1] != "alice" || got.Rows[0][2] != "******" || got.Rows[0][3] != "******" {
		t.Fatalf("SQL 敏感列未按真实 dbx.Column 脱敏：%#v", got.Rows[0])
	}
	var doc0 map[string]any
	if err := json.Unmarshal([]byte(got.Rows[0][4].(string)), &doc0); err != nil {
		t.Fatalf("document 列 JSON 单元格解析失败：%v (%#v)", err, got.Rows[0][4])
	}
	if doc0["user"] != "alice" || doc0["passphrase"] != "******" || doc0["signing_key"] != "******" {
		t.Fatalf("document 列 JSON 单元格未脱敏：%#v", doc0)
	}
	if got.Rows[1][2] != "{{secret:bob_pw}}" {
		t.Fatalf("敏感列中的 {{secret:...}} 代号不应被破坏：%#v", got.Rows[1])
	}

	// 验证 calls.jsonl 入参同样对内嵌 JSON（如 MongoDB db_execute / db_query sql）完成键名脱敏
	_, _ = callText(t, cs, "db_execute", map[string]any{
		"connection": cn.ID,
		"sql":        `{"operation":"insertOne","collection":"users","document":{"user":"alice","passphrase":"calllog-secret-pass","signing_key":"sk-calllog-123","authorization":"CallLogAuthPlain"}}`,
		"reason":     "验证 calls.jsonl 内嵌 JSON 脱敏",
	})
	rawCalls, err := os.ReadFile(LogFile())
	if err != nil {
		t.Fatalf("读取 calls.jsonl 失败：%v", err)
	}
	callsText := string(rawCalls)
	for _, leaked := range []string{
		"PlainSqlPassR06!", "PlainApiSecretR06!", "my-secret-pass", "sk-plain-123",
		"calllog-secret-pass", "sk-calllog-123", "CallLogAuthPlain",
	} {
		if strings.Contains(callsText, leaked) {
			t.Fatalf("calls.jsonl 泄露明文凭据 %q：\n%s", leaked, callsText)
		}
	}
	if !strings.Contains(callsText, `"tool":"db_execute"`) || !strings.Contains(callsText, "******") {
		t.Fatalf("calls.jsonl 应记录脱敏后的 db_execute 调用：\n%s", callsText)
	}
}

// TestB008AppTokenOnlyInMetaAndMinAppAnswerGuard 验证 appToken 仅通过 _meta 传递（绝不出现在
// StructuredContent 与 Content 中），且 VerifyClientCommit 对 mcp-app 渠道强制校验 accept 与最短人工交互耗时。
func TestB008AppTokenOnlyInMetaAndMinAppAnswerGuard(t *testing.T) {
	setupConfirmEnv(t)
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	req := &approve.Request{Action: "restart", Project: "shop", Target: "test", Apps: []string{"api"}}

	// 1. VerifyClientCommit mcp-app 纵深校验
	if err := VerifyClientCommit(req, approve.ConfirmEvidence{Channel: "mcp-app", Action: "decline", TookMs: 3000}); err == nil {
		t.Fatal("mcp-app 非 accept 动作必须被 VerifyClientCommit 拒绝")
	}
	if err := VerifyClientCommit(req, approve.ConfirmEvidence{Channel: "mcp-app", Action: "accept", TookMs: 10}); err == nil || !strings.Contains(err.Error(), "过快") {
		t.Fatalf("mcp-app 毫秒级自批必须被最短耗时校验拒绝：%v", err)
	}
	if err := VerifyClientCommit(req, approve.ConfirmEvidence{Channel: "mcp-app", Action: "accept", TookMs: 600}); err != nil {
		t.Fatalf("正常人工交互耗时的 mcp-app 确认应通过校验：%v", err)
	}

	// 2. 端到端 MCP 调用：StructuredContent 与 Content 绝不泄露 appToken，且毫秒级直接调 mcp_app_decide 被拦截
	oldAppMin := minAppAnswer
	minAppAnswer = 200 * time.Millisecond
	t.Cleanup(func() { minAppAnswer = oldAppMin })

	cs := connectMCPApp(t, t.TempDir())
	r1, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "app_control",
		Arguments: map[string]any{"target": "test", "action": "restart", "apps": []string{"api"}, "reason": "B008安全校验"},
	})
	if err != nil || r1.IsError {
		t.Fatalf("app_control 失败：%v %+v", err, r1)
	}
	tok := appCardToken(t, r1)
	sc := r1.StructuredContent.(map[string]any)
	// 毫秒级立即提交同意应被 VerifyClientCommit 拦截
	dec, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": sc["approvalId"], "appToken": tok, "decision": "approve"},
	})
	if err != nil || !dec.IsError {
		t.Fatalf("毫秒级调用 mcp_app_decide 应被拦截：err=%v res=%+v", err, dec)
	}
	if tc, ok := dec.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, "过快") {
		t.Fatalf("错误提示应说明操作过快：%#v", dec.Content)
	}
}

// TestB011OfflineCreateProjectUsesSettingsJsonLockAtomically 验证离线 create_project 与 settings.Save
// 共用 settings.json.lock（绝不生成错误的 settings.lock），并发改设置时不丢数据且不发生同进程自死锁。
func TestB011OfflineCreateProjectUsesSettingsJsonLockAtomically(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	st0 := settings.Defaults()
	st0.MCP.AllowChanges = true
	if err := settings.Save(st0); err != nil {
		t.Fatal(err)
	}

	// 模拟桌面端/CLI 正在持有 settings.json.lock 修改设置
	lockPath := appdir.SettingsFile() + ".lock"
	unlock, err := flock.Lock(lockPath, time.Second, nil)
	if err != nil {
		t.Fatalf("无法获取 settings.json.lock：%v", err)
	}

	newDir := t.TempDir()
	cfgPath := filepath.Join(newDir, "ferry.yaml")
	specRaw, _ := json.Marshal(map[string]any{
		"projectDir": newDir,
		"project":    "locked-demo",
		"targets":    []map[string]any{{"name": "test", "host": "10.0.0.8", "user": "root"}},
		"apps":       []map[string]any{{"name": "web", "type": "static", "artifact": "dist"}},
	})

	done := make(chan struct{})
	var createRes any
	var createErr error
	go func() {
		defer close(done)
		createRes, createErr = executeCreate(approve.Request{
			Action:  "create",
			Project: "locked-demo",
			Config:  cfgPath,
			Spec:    specRaw,
		}, true)
	}()

	// 持锁期间 executeCreate 必须阻塞等待 settings.json.lock，不得抢先覆盖
	select {
	case <-done:
		unlock()
		t.Fatal("持有 settings.json.lock 期间 executeCreate 不应提前完成（说明锁文件不一致）")
	case <-time.After(120 * time.Millisecond):
	}

	// 桌面端在锁内把 AllowChanges 改为 false 并写盘，再释放锁
	st1 := st0
	st1.MCP.AllowChanges = false
	b1, _ := json.MarshalIndent(st1, "", "  ")
	if err := appdir.WriteFileAtomic(appdir.SettingsFile(), append(b1, '\n'), 0o600); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("释放 settings.json.lock 后 executeCreate 超时未完成（疑似同进程自死锁）")
	}
	if createErr != nil {
		t.Fatalf("executeCreate 失败：%v", createErr)
	}
	if m, ok := createRes.(map[string]any); !ok || !strings.Contains(fmt.Sprint(m["note"]), "已生成配置文件并加进 Ferry 的项目列表") {
		t.Fatalf("executeCreate 返回异常：%#v", createRes)
	}

	// 不应再产生旧的错误锁文件 settings.lock
	if _, err := os.Stat(filepath.Join(appdir.Dir(), "settings.lock")); !os.IsNotExist(err) {
		t.Fatalf("不应再创建错误的 settings.lock 文件：err=%v", err)
	}

	// 桌面端的改动（AllowChanges=false）与新建项目都必须完整保留
	stFinal, err := settings.Load()
	if err != nil {
		t.Fatal(err)
	}
	if stFinal.MCP.AllowChanges {
		t.Fatal("桌面端并发修改的 AllowChanges=false 被覆盖丢失")
	}
	if !slices.ContainsFunc(stFinal.Desktop.Projects, func(p settings.Project) bool { return samePath(p.Path, cfgPath) }) {
		t.Fatalf("新建项目未写入 settings.json：%+v", stFinal.Desktop.Projects)
	}
}

// TestB012TaskCancelWaitingDesktopAndPropagatesCancelRunError 验证：
// 1) task_cancel 取消等待桌面确认（waiting）的任务时主动断开审批连接、关闭桌面确认框并结束 op；
// 2) task_cancel 停止 running 任务时若 approve.CancelRun 失败，绝不吞错谎报「已发送停止请求」。
func TestB012TaskCancelWaitingDesktopAndPropagatesCancelRunError(t *testing.T) {
	shop, file := setupConfirmEnv(t)

	hub := approve.NewHub(file)
	AttachApprovalHandlers(hub)
	reqs := make(chan approve.Request, 4)
	gones := make(chan string, 4)
	cancels := make(chan string, 4)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		switch kind {
		case "request":
			reqs <- v.(approve.Request)
		case "gone":
			if m, ok := v.(map[string]any); ok {
				gones <- fmt.Sprint(m["id"])
			}
		case "cancel":
			if m, ok := v.(map[string]any); ok {
				cancels <- fmt.Sprint(m["id"])
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	oldCap := waitCap
	waitCap = 50 * time.Millisecond
	t.Cleanup(func() { waitCap = oldCap })

	cs := connect(t, filepath.Dir(shop))

	// 场景 1：桌面确认模式（ConfirmIn 默认 desktop），发起改动超时返回 waiting 的 id
	txt, isErr := callText(t, cs, "app_control", map[string]any{
		"target": "test", "action": "restart", "apps": []string{"api"}, "reason": "测取消等待中的桌面确认",
	})
	if isErr {
		t.Fatalf("app_control 失败：%s", txt)
	}
	var pending struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(txt), &pending); err != nil || pending.ID == "" {
		t.Fatalf("解析待确认响应失败：%v %s", err, txt)
	}
	r := <-reqs
	if r.ID != pending.ID {
		t.Fatalf("Hub 收到的请求 ID 不一致：got %q want %q", r.ID, pending.ID)
	}

	// 调用 task_cancel 取消 waiting 任务：应返回「已取消」、触发桌面端 mcp-gone，且不能再被批准
	canTxt, canErr := callText(t, cs, "task_cancel", map[string]any{"id": pending.ID})
	if canErr || !strings.Contains(canTxt, "已取消") {
		t.Fatalf("task_cancel 取消等待桌面确认任务失败：isErr=%v text=%s", canErr, canTxt)
	}
	select {
	case gid := <-gones:
		if gid != pending.ID {
			t.Fatalf("mcp-gone ID 不匹配：%q != %q", gid, pending.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消 waiting 桌面审批任务后，桌面端未收到 mcp-gone 关闭确认框")
	}
	if err := hub.Decide(pending.ID, approve.Decision{Approve: true}); err == nil {
		t.Fatal("已取消的桌面审批请求不应还能被同意执行")
	}
	if stTxt, stErr := callText(t, cs, "task_status", map[string]any{"id": pending.ID, "wait": 2}); !stErr || !strings.Contains(stTxt, "已取消") {
		t.Fatalf("取消后 task_status 应立即返回已取消错误：isErr=%v text=%s", stErr, stTxt)
	}

	// 场景 2：running 状态但 approve.CancelRun 失败（例如桌面端已关闭 / 不在 running 中）必须透传错误，绝不谎报成功
	s, _ := newServer(Options{Version: "test", Dir: filepath.Dir(shop)})
	defer s.pool.Close()
	oRun := &op{
		req:     approve.Request{ID: "op-b012-missing", Session: s.session, Action: "restart", Target: "test", Apps: []string{"api"}},
		started: time.Now(),
		state:   "running",
		cancelFn: func(cctx context.Context) error {
			return approve.CancelRun(cctx, file, "op-b012-missing", s.session)
		},
		done: make(chan struct{}),
	}
	s.mu.Lock()
	s.ops[oRun.req.ID] = oRun
	s.mu.Unlock()
	if res, err := s.cancelOp(context.Background(), oRun.req.ID); err == nil {
		t.Fatalf("CancelRun 失败时 task_cancel 绝不能谎报成功：res=%#v", res)
	}

	// 场景 3：桌面端真实运行中的任务，task_cancel 应成功下发 cancel 信号
	waitCap = 50 * time.Millisecond
	txt2, isErr2 := callText(t, cs, "app_control", map[string]any{
		"target": "test", "action": "restart", "apps": []string{"api"}, "reason": "测取消运行中任务",
	})
	if isErr2 {
		t.Fatalf("第 2 次 app_control 失败：%s", txt2)
	}
	var p2 struct{ ID string }
	_ = json.Unmarshal([]byte(txt2), &p2)
	r2 := <-reqs
	if err := hub.Decide(r2.ID, approve.Decision{Approve: true}); err != nil {
		t.Fatal(err)
	}
	// 等 op 切到 running
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st2, _ := callText(t, cs, "task_status", map[string]any{"id": p2.ID, "wait": 1})
		if strings.Contains(st2, "正在执行") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if can2, can2Err := callText(t, cs, "task_cancel", map[string]any{"id": p2.ID}); can2Err || !strings.Contains(can2, "已发送停止请求") {
		t.Fatalf("取消运行中任务失败：isErr=%v text=%s", can2Err, can2)
	}
	select {
	case cid := <-cancels:
		if cid != p2.ID {
			t.Fatalf("cancel ID 不匹配：%q", cid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("桌面端未收到运行中任务的 cancel 信号")
	}
	hub.Done(p2.ID, approve.Outcome{OK: false, Error: "已停止"})
}

// TestB017CardStatesFlockSerializesConcurrentWrites 验证 card-states.json 使用跨进程 flock + 原子重命名，
// 多实例并发写入不同卡片终态时互不覆盖丢失。
func TestB017CardStatesFlockSerializesConcurrentWrites(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	// 1. 模拟另一个 ferry mcp 实例持有 card-states.json.lock 做读-改-写
	unlock, err := flock.Lock(cardStatesLockFile(), time.Second, nil)
	if err != nil {
		t.Fatalf("无法获取 card-states.json.lock：%v", err)
	}

	keyA := cardStateKey("app-a", "tok-a")
	keyB := cardStateKey("app-b", "tok-b")
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		savePersistedCardState(keyB, persistedCardState{State: "done", ID: "op-b", Title: "卡片B"})
	}()

	// 持锁期间 savePersistedCardState 必须等待锁
	select {
	case <-writeDone:
		unlock()
		t.Fatal("持有 card-states.json.lock 期间 savePersistedCardState 不应提前写入")
	case <-time.After(120 * time.Millisecond):
	}

	// 另一个实例写入 keyA 并释放锁
	rawA, _ := json.Marshal(map[string]persistedCardState{
		keyA: {State: "done", ID: "op-a", Title: "卡片A", UpdatedAt: time.Now()},
	})
	_ = os.MkdirAll(filepath.Dir(cardStatesFile()), 0o700)
	if err := appdir.WriteFileAtomic(cardStatesFile(), rawA, 0o600); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()

	select {
	case <-writeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("释放锁后 savePersistedCardState 超时未完成")
	}

	// 两个实例写入的终态必须都保留
	if stA, ok := loadPersistedCardState(keyA); !ok || stA.State != "done" || stA.ID != "op-a" {
		t.Fatalf("卡片A终态丢失：ok=%v st=%+v", ok, stA)
	}
	if stB, ok := loadPersistedCardState(keyB); !ok || stB.State != "done" || stB.ID != "op-b" {
		t.Fatalf("卡片B终态丢失：ok=%v st=%+v", ok, stB)
	}

	// 2. 16 路并发持久化不同卡片终态，全部保留不丢失
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			k := cardStateKey(fmt.Sprintf("conc-%d", idx), fmt.Sprintf("tok-%d", idx))
			savePersistedCardState(k, persistedCardState{
				State: "done",
				ID:    fmt.Sprintf("op-conc-%d", idx),
				Title: fmt.Sprintf("并发卡片%d", idx),
			})
		}(i)
	}
	wg.Wait()
	for i := 0; i < 16; i++ {
		k := cardStateKey(fmt.Sprintf("conc-%d", i), fmt.Sprintf("tok-%d", i))
		if st, ok := loadPersistedCardState(k); !ok || st.State != "done" {
			t.Fatalf("并发写入的卡片 %d 丢失：ok=%v st=%+v", i, ok, st)
		}
	}
}

// TestB018PersistedRunningCardReconciledOnRestartAndStatus 验证：
// 1) 服务启动时把已退出旧进程遗留的 running 卡片状态收敛为终态 error；
// 2) 重启后新实例内存无该卡片时，mcp_app_status 绝不返回 state=running（避免前端 1.5s 无限轮询），而是收敛为终态提示。
func TestB018PersistedRunningCardReconciledOnRestartAndStatus(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	oldAlive := mcpProcessAlive
	mcpProcessAlive = func(pid int) bool { return pid == os.Getpid() }
	t.Cleanup(func() { mcpProcessAlive = oldAlive })

	// 1. 写入两条持久化 running 记录：一条属于已退出进程 PID=999999，一条属于模拟同进程上一次实例（旧 session）
	deadKey := cardStateKey("dead-app", "dead-tok")
	savePersistedCardState(deadKey, persistedCardState{
		State:     "running",
		ID:        "op-dead",
		Title:     "重启前部署",
		PID:       999999,
		Instance:  "old-instance-1",
		UpdatedAt: time.Now(),
	})
	restartKey := cardStateKey("restart-app", "restart-tok")
	savePersistedCardState(restartKey, persistedCardState{
		State:     "running",
		ID:        "op-restart",
		Title:     "同进程重启前部署",
		PID:       os.Getpid(),
		Instance:  "old-instance-2",
		UpdatedAt: time.Now(),
	})

	// 启动新 server：应自动把 dead PID 的 running 收敛为 error
	s, _ := newServer(Options{Version: "test", Dir: t.TempDir()})
	defer s.pool.Close()

	if deadAfter, ok := loadPersistedCardState(deadKey); !ok || deadAfter.State != "error" || !strings.Contains(deadAfter.Error, "已重启") {
		t.Fatalf("启动对账应把死进程遗留的 running 收敛为终态 error：ok=%v st=%+v", ok, deadAfter)
	}

	// 新实例内存里没有 restart-app，调用 mcpAppStatus 时也必须收敛为终态 error 而非 running
	snapAny, err := s.mcpAppStatus(appStatusIn{ApprovalID: "restart-app", AppToken: "restart-tok"})
	if err != nil {
		t.Fatalf("mcpAppStatus 不应报错：%v", err)
	}
	snap := snapAny.(map[string]any)
	if snap["state"] != "error" || snap["persisted"] != true {
		t.Fatalf("重启后持久化 running 卡片必须收敛为终态 error，避免无限轮询：%#v", snap)
	}
	if !strings.Contains(fmt.Sprint(snap["error"]), "已重启") {
		t.Fatalf("应包含清晰重启指引提示：%#v", snap)
	}
	// 磁盘文件也已同步更新为终态 error
	if persistedAfter, ok := loadPersistedCardState(restartKey); !ok || persistedAfter.State != "error" {
		t.Fatalf("磁盘状态应已收敛为 error：ok=%v st=%+v", ok, persistedAfter)
	}
}

// TestMCPAppLongRunningOpSurvivesCardEvictionTimer 验证运行时间超过 appCardRetainTTL（线上 30 分钟）的
// MCP App 任务：card.timer 触发与 sweepPendingLocked 均不会提前淘汰运行中的卡片，mcp_app_status
// 持续返回实时 running 进度且绝不把 card-states.json 误改写为「MCP 服务已重启」；任务结束后满保留期正常释放无泄漏。
func TestMCPAppLongRunningOpSurvivesCardEvictionTimer(t *testing.T) {
	shop, file := setupConfirmEnv(t)
	disableAppMinAnswer(t)
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	oldRetain := appCardRetainTTL
	oldDecideWait := appDecideWait
	appCardRetainTTL = 30 * time.Millisecond
	appDecideWait = 10 * time.Millisecond
	t.Cleanup(func() {
		appCardRetainTTL = oldRetain
		appDecideWait = oldDecideWait
	})

	hub := approve.NewHub(file)
	AttachApprovalHandlers(hub)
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

	s, _ := newServer(Options{Version: "test", Dir: filepath.Dir(shop)})
	t.Cleanup(func() {
		s.mu.Lock()
		s.closed = true
		for _, c := range s.appCards {
			if c.timer != nil {
				c.timer.Stop()
			}
		}
		s.mu.Unlock()
		s.pool.Close()
	})

	prep, err := approve.Prepare(context.Background(), file, approve.Request{
		ID:      "op-long-running-card",
		Session: s.session,
		Client:  "ide 1.0",
		Action:  "restart",
		Project: "shop",
		Config:  shop,
		Target:  "test",
		Apps:    []string{"api"},
		Reason:  "模拟超过 30 分钟的长任务卡片轮询",
	})
	if err != nil || !prep.Eligible || prep.Token == "" {
		t.Fatalf("Prepare 失败：prep=%+v err=%v", prep, err)
	}

	res, err := s.startMCPAppConfirm(prep.Request, prep.Token, true)
	if err != nil {
		t.Fatalf("startMCPAppConfirm 失败：%v", err)
	}
	sc := res.StructuredContent.(map[string]any)
	approvalID := sc["approvalId"].(string)
	appToken := appCardToken(t, res)

	// 桌面端接受并上报进度，但暂不结束，模拟长任务持续运行
	hubReady := make(chan approve.Request, 1)
	go func() {
		r := <-reqs
		_ = hub.Decide(r.ID, approve.Decision{Approve: true, Note: r.ConfirmNote})
		hub.Progress(r.ID, "==> 灰度观察中（第 35 分钟）")
		hubReady <- r
	}()

	decAny, err := s.mcpAppDecide(context.Background(), nil, appDecideIn{
		ApprovalID: approvalID,
		AppToken:   appToken,
		Decision:   "approve",
	})
	if err != nil {
		t.Fatalf("mcpAppDecide 失败：%v", err)
	}
	if decMap := decAny.(map[string]any); decMap["state"] != "running" {
		t.Fatalf("长任务同步等待超时后应返回 running：%#v", decMap)
	}
	r := <-hubReady

	s.mu.Lock()
	card := s.appCards[approvalID]
	if card == nil {
		s.mu.Unlock()
		t.Fatal("刚同意的卡片不应被淘汰")
	}
	firstExp := card.expiresAt
	o := card.op
	s.mu.Unlock()

	// 确定性等待 card.timer 至少触发并续期一次（expiresAt 明显向后推进）
	rearmed := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		cur := s.appCards[approvalID]
		if cur == nil {
			s.mu.Unlock()
			t.Fatal("运行中任务的卡片在淘汰定时器触发后被错误删除")
		}
		if cur.expiresAt.After(firstExp) {
			rearmed = true
			s.mu.Unlock()
			break
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	if !rearmed {
		t.Fatal("card.timer 在等待窗口内未触发并续期")
	}

	// 即便其他请求触发 sweepPendingLocked（传入遥远未来时间），运行中的卡片也绝不能被淘汰
	s.mu.Lock()
	s.sweepPendingLocked(time.Now().Add(2 * time.Hour))
	_, stillPresent := s.appCards[approvalID]
	s.mu.Unlock()
	if !stillPresent {
		t.Fatal("sweepPendingLocked 不应淘汰仍在运行中的卡片")
	}

	// 等待进度写入 op 后查询 mcpAppStatus：必须返回实时 running，绝不能被覆盖为「MCP 服务已重启」
	progDeadline := time.Now().Add(2 * time.Second)
	var liveSnap map[string]any
	for time.Now().Before(progDeadline) {
		snapAny, err := s.mcpAppStatus(appStatusIn{ApprovalID: approvalID, AppToken: appToken})
		if err != nil {
			t.Fatalf("mcpAppStatus 失败：%v", err)
		}
		liveSnap = snapAny.(map[string]any)
		if liveSnap["state"] != "running" {
			t.Fatalf("长任务仍在执行时 mcpAppStatus 绝不能返回非 running 状态：%#v", liveSnap)
		}
		if prog, ok := liveSnap["progress"].([]string); ok && slices.Contains(prog, "==> 灰度观察中（第 35 分钟）") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if prog, ok := liveSnap["progress"].([]string); !ok || !slices.Contains(prog, "==> 灰度观察中（第 35 分钟）") {
		t.Fatalf("未观察到实时进度：%#v", liveSnap)
	}
	if saved, found := loadPersistedCardState(o.cardStateKey); !found || saved.State != "running" {
		t.Fatalf("持久化状态应保持 running，绝不能被误写为重启错误：found=%v saved=%+v", found, saved)
	}

	// 任务完成：mcpAppStatus 应立即返回 done
	hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"deployed":true}`)})
	select {
	case <-o.done:
	case <-time.After(2 * time.Second):
		t.Fatal("等待长任务结束超时")
	}
	doneAny, err := s.mcpAppStatus(appStatusIn{ApprovalID: approvalID, AppToken: appToken})
	if err != nil {
		t.Fatalf("任务完成后 mcpAppStatus 失败：%v", err)
	}
	if doneMap := doneAny.(map[string]any); doneMap["state"] != "done" {
		t.Fatalf("任务完成后应返回 done：%#v", doneMap)
	}

	// 任务完成后满 appCardRetainTTL，卡片必须被自动淘汰防内存泄漏，之后查询仍可从持久化摘要读到 done
	evicted := false
	evictDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(evictDeadline) {
		s.mu.Lock()
		_, ok := s.appCards[approvalID]
		s.mu.Unlock()
		if !ok {
			evicted = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !evicted {
		t.Fatal("任务完成后超过保留期，卡片应被定时器正常淘汰以防内存泄漏")
	}
	persistedAny, err := s.mcpAppStatus(appStatusIn{ApprovalID: approvalID, AppToken: appToken})
	if err != nil {
		t.Fatalf("淘汰后从持久化回查失败：%v", err)
	}
	if pm := persistedAny.(map[string]any); pm["state"] != "done" || pm["persisted"] != true {
		t.Fatalf("淘汰后应从持久化摘要返回 done（persisted=true）：%#v", pm)
	}
}

// TestMCPAppStatusFallbackUsesLiveOpInSameProcess 验证即使 s.appCards 中已无某卡片，
// 只要 card-states.json 里 running 记录属于当前实例/进程（Instance == s.session 或 PID == os.Getpid()）
// 且对应 op 仍在 s.ops 中存活，mcpAppStatus 就直接返回 opSnapshot(o) 而不误覆盖为「MCP 服务已重启」。
func TestMCPAppStatusFallbackUsesLiveOpInSameProcess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	s, _ := newServer(Options{Version: "test", Dir: t.TempDir()})
	defer s.pool.Close()

	// 1. 按 Instance == s.session 命中活跃 running op
	aid1, tok1 := "app-live-inst", "tok-live-inst"
	key1 := cardStateKey(aid1, tok1)
	op1 := &op{
		req:          approve.Request{ID: "op-live-inst", Action: "deploy", Target: "test", Apps: []string{"api"}},
		started:      time.Now().Add(-35 * time.Minute),
		state:        "running",
		progress:     []string{"==> 上传中 60%"},
		cardStateKey: key1,
		done:         make(chan struct{}),
	}
	s.mu.Lock()
	s.ops[op1.req.ID] = op1
	s.mu.Unlock()
	savePersistedCardState(key1, persistedCardState{
		State:     "running",
		ID:        op1.req.ID,
		Title:     opTitle(op1.req),
		PID:       os.Getpid(),
		Instance:  s.session,
		UpdatedAt: time.Now().Add(-35 * time.Minute),
	})

	snapAny1, err := s.mcpAppStatus(appStatusIn{ApprovalID: aid1, AppToken: tok1})
	if err != nil {
		t.Fatalf("mcpAppStatus 失败：%v", err)
	}
	snap1 := snapAny1.(map[string]any)
	if snap1["state"] != "running" || snap1["persisted"] != nil {
		t.Fatalf("同实例活跃 op 应返回实时 running 快照而非持久化错误：%#v", snap1)
	}
	if prog, ok := snap1["progress"].([]string); !ok || !slices.Contains(prog, "==> 上传中 60%") {
		t.Fatalf("应包含实时进度：%#v", snap1)
	}
	if saved, ok := loadPersistedCardState(key1); !ok || saved.State != "running" {
		t.Fatalf("活跃 op 的持久化记录绝不能被改写为重启错误：ok=%v st=%+v", ok, saved)
	}

	// 错误令牌绝不能通过回退路径读取到 s.ops
	wrongAny, err := s.mcpAppStatus(appStatusIn{ApprovalID: aid1, AppToken: "wrong-token"})
	if err != nil {
		t.Fatalf("错误令牌查不到卡片应返回 expired：%v", err)
	}
	if wrongAny.(map[string]any)["state"] != "expired" {
		t.Fatalf("错误令牌不应暴露活跃 op：%#v", wrongAny)
	}

	// 2. 兼容仅带 PID == os.Getpid()（无 Instance）的记录，且支持 op 刚完成但磁盘仍暂为 running 的竞态窗口
	aid2, tok2 := "app-live-pid", "tok-live-pid"
	key2 := cardStateKey(aid2, tok2)
	op2 := &op{
		req:          approve.Request{ID: "op-live-pid", Action: "restart", Target: "test", Apps: []string{"api"}},
		started:      time.Now().Add(-40 * time.Minute),
		state:        "done",
		finishedAt:   time.Now(),
		decision:     &approve.Decision{Approve: true, Note: "已确认"},
		outcome:      &approve.Outcome{OK: true, Data: json.RawMessage(`{"ok":true}`)},
		cardStateKey: key2,
		done:         make(chan struct{}),
	}
	s.mu.Lock()
	s.ops[op2.req.ID] = op2
	s.mu.Unlock()
	savePersistedCardState(key2, persistedCardState{
		State:     "running",
		ID:        op2.req.ID,
		Title:     opTitle(op2.req),
		PID:       os.Getpid(),
		UpdatedAt: time.Now().Add(-40 * time.Minute),
	})

	snapAny2, err := s.mcpAppStatus(appStatusIn{ApprovalID: aid2, AppToken: tok2})
	if err != nil {
		t.Fatalf("按 PID 回查活跃 op 失败：%v", err)
	}
	snap2 := snapAny2.(map[string]any)
	if snap2["state"] != "done" || snap2["persisted"] != nil {
		t.Fatalf("刚结束的同进程 op 应返回真实 done 快照，绝不能覆盖为重启错误：%#v", snap2)
	}
	if saved, ok := loadPersistedCardState(key2); !ok || saved.State != "running" {
		t.Fatalf("不应把磁盘暂存 running 覆盖为重启 error：ok=%v st=%+v", ok, saved)
	}
}
