package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/captain/ferry/internal/ai"
	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/dbx"
	sqlite "github.com/ncruces/go-sqlite3/driver"
)

// Ferry 的 AI 助手只拿到经当前服务器连、允许 AI 查询的连接；没有时不给数据库工具，也不在提示里说。
func TestAIDBToolsOnTarget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	defer appdir.Reset()
	cfg := filepath.Join(home, "shop", "ferry.yaml")
	other := filepath.Join(home, "blog", "ferry.yaml")
	conns := `{"connections":[
 {"id":"a","name":"商城库","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","database":"shop","ai":true,"aiWrite":true,"via":{"config":"` + filepath.ToSlash(cfg) + `","target":"prod"}},
 {"id":"b","name":"没允许","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","via":{"config":"` + filepath.ToSlash(cfg) + `","target":"prod"}},
 {"id":"c","name":"别的服务器","kind":"mysql","host":"127.0.0.1","port":3306,"user":"root","ai":true,"via":{"config":"` + filepath.ToSlash(cfg) + `","target":"test"}},
 {"id":"d","name":"别的项目","kind":"postgres","host":"127.0.0.1","port":5432,"user":"postgres","ai":true,"via":{"config":"` + filepath.ToSlash(other) + `","target":"prod"}},
 {"id":"e","name":"直接连","kind":"mysql","host":"10.0.0.5","port":3306,"user":"root","ai":true}
]}`
	os.MkdirAll(filepath.Join(home, "db"), 0o700)
	if err := os.WriteFile(filepath.Join(home, "db", "connections.json"), []byte(conns), 0o600); err != nil {
		t.Fatal(err)
	}
	e := &Engine{File: &config.File{Path: cfg, Project: "shop"}}
	prod := &config.Target{Name: "prod", User: "root"}
	tools := e.aiDBTools(prod, false)
	if len(tools) != 3 {
		t.Fatalf("应该有 3 个数据库工具：%d", len(tools))
	}
	out, err := tools[0].Run(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "商城库") || strings.Contains(out, "没允许") || strings.Contains(out, "别的服务器") || strings.Contains(out, "别的项目") || strings.Contains(out, "直接连") {
		t.Fatalf("连接不对：%s", out)
	}
	if _, err := tools[2].Run(t.Context(), []byte(`{"connection":"别的项目","sql":"SELECT 1"}`)); err == nil || !strings.Contains(err.Error(), "商城库") {
		t.Fatalf("别的服务器上的连接不能用：%v", err)
	}
	if _, err := tools[2].Run(t.Context(), []byte(`{"sql":"DELETE FROM x"}`)); err == nil || !strings.Contains(err.Error(), "只能执行查询") {
		t.Fatalf("应该先拒绝改动的语句（不用连数据库）：%v", err)
	}
	if !e.hasAIDB(prod) { // 提示里据此说能查数据库
		t.Fatal("提示里应该说能查数据库")
	}
	if e.aiDBTools(&config.Target{Name: "dev", User: "root"}, true) != nil {
		t.Fatal("没有连接的服务器不该有数据库工具")
	}
	if e.hasAIDB(&config.Target{Name: "dev", User: "root"}) {
		t.Fatal("没有连接时提示里不该说")
	}

	// 允许改动时多一个 db_execute：每次都要确认，危险的标出来；不合规的不打扰用户，执行时报错
	ct := e.aiDBTools(prod, true)
	if len(ct) != 4 || ct[3].Name != "db_execute" || ct[3].Approve == nil {
		t.Fatalf("改动的工具：%d", len(ct))
	}
	ap := ct[3].Approve(t.Context(), []byte(`{"sql":"UPDATE users SET vip = 1"}`))
	if ap == nil || ap.Once == "" || !strings.Contains(ap.Danger, "没写 WHERE") || !strings.Contains(ap.Detail, "UPDATE users SET vip = 1;") ||
		!strings.Contains(ap.Detail, "库：shop") || !strings.Contains(ap.Title, "1 条语句") {
		t.Fatalf("确认：%+v", ap)
	}
	if ct[3].Approve(t.Context(), []byte(`{"sql":"GRANT ALL ON *.* TO x"}`)) != nil {
		t.Fatal("不合规的不用问用户")
	}
	if _, err := ct[3].Run(t.Context(), []byte(`{"sql":"GRANT ALL ON *.* TO x"}`)); err == nil || !strings.Contains(err.Error(), "GRANT") {
		t.Fatalf("不合规的执行时报错：%v", err)
	}

	// 编程软件（MCP）看到全部允许的，按 ID 或名称找
	list, hidden, err := AIDBConns()
	if err != nil || len(list) != 4 || hidden != 1 {
		t.Fatalf("允许的连接：%v %d %d", err, len(list), hidden)
	}
	if _, err := AIDBFind("没允许"); err == nil || !strings.Contains(err.Error(), "允许 AI 查询") {
		t.Fatalf("没允许的：%v", err)
	}
	if c, err := AIDBFind("e"); err != nil || c.Name != "直接连" {
		t.Fatalf("按 ID 找：%v", err)
	}
}

func TestAIDBExecuteBatchAndSafety(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	mkSQLite := func(name string, withTable bool) (*dbx.Conn, string) {
		f := filepath.Join(home, name+".sqlite")
		db, err := sqlite.Open(filepath.ToSlash(f))
		if err != nil {
			t.Fatal(err)
		}
		if withTable {
			if _, err := db.Exec("CREATE TABLE items(id INT, value INT); INSERT INTO items VALUES (1, 1)"); err != nil {
				t.Fatal(err)
			}
		}
		db.Close()
		cn, err := dbx.Save(dbx.Conn{Kind: dbx.SQLite, Name: name, File: f, AI: true, AIWrite: true}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return cn, f
	}
	readVal := func(file string) int {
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

	cn1, f1 := mkSQLite("库一", true)
	cn2, f2 := mkSQLite("库二", true)
	cnBad, _ := mkSQLite("缺表库", false)

	e := &Engine{
		File: &config.File{Path: filepath.Join(home, "ferry.yaml"), Project: "demo"},
		Ctx:  t.Context(),
	}
	dev := &config.Target{Name: "dev", User: "root"}
	prod := &config.Target{Name: "prod", User: "root", Production: true}

	findExec := func(tools []ai.Tool) ai.Tool {
		for _, tl := range tools {
			if tl.Name == "db_execute" {
				return tl
			}
		}
		t.Fatal("未找到 db_execute 工具")
		return ai.Tool{}
	}

	// 1. 非生产环境批量执行 2 个 SQLite 库：一次审批更新全部
	execTool := findExec(e.aiDBTools(dev, true))
	batchIn := json.RawMessage(`{"connections":["库一","库二"],"sql":"UPDATE items SET value = 42 WHERE id = 1"}`)
	ap := execTool.Approve(t.Context(), batchIn)
	if ap == nil {
		t.Fatal("应生成批量确认预览")
	}
	if !strings.Contains(ap.Title, "2 个数据库") || !strings.Contains(ap.Detail, "库一") || !strings.Contains(ap.Detail, "库二") {
		t.Fatalf("批量预览不完整：%+v", ap)
	}
	if ap.Danger != "" || ap.ExactKey == "" || ap.BatchKey == "" {
		t.Fatalf("非高危非生产应支持 ExactKey/BatchKey：%+v", ap)
	}
	out, err := execTool.Run(ai.WithApprovedState(t.Context(), ap.State), batchIn)
	if err != nil {
		t.Fatalf("批量执行失败：%v", err)
	}
	if !strings.Contains(out, `"succeeded":2`) || readVal(f1) != 42 || readVal(f2) != 42 {
		t.Fatalf("批量执行结果不对：out=%s v1=%d v2=%d", out, readVal(f1), readVal(f2))
	}

	// 2. 失败策略：stop（默认）遇错即停不改后续库；continue 继续执行后续库
	stopIn := json.RawMessage(`{"connections":["库一","缺表库","库二"],"sql":"UPDATE items SET value = 77 WHERE id = 1"}`)
	apStop := execTool.Approve(t.Context(), stopIn)
	if apStop == nil {
		t.Fatal("stop 预览为空")
	}
	outStop, errStop := execTool.Run(ai.WithApprovedState(t.Context(), apStop.State), stopIn)
	if errStop == nil || !strings.Contains(outStop, `"skipped":true`) || !strings.Contains(outStop, `"skipped":1`) {
		t.Fatalf("stop 模式应报错并跳过后续库：err=%v out=%s", errStop, outStop)
	}
	if readVal(f1) != 77 || readVal(f2) != 42 {
		t.Fatalf("stop 模式不应修改缺表库之后的库二：v1=%d v2=%d", readVal(f1), readVal(f2))
	}

	contIn := json.RawMessage(`{"connections":["库一","缺表库","库二"],"onFailure":"continue","sql":"UPDATE items SET value = 88 WHERE id = 1"}`)
	apCont := execTool.Approve(t.Context(), contIn)
	if apCont == nil {
		t.Fatal("continue 预览为空")
	}
	outCont, errCont := execTool.Run(ai.WithApprovedState(t.Context(), apCont.State), contIn)
	if errCont == nil || !strings.Contains(outCont, `"succeeded":2`) || !strings.Contains(outCont, `"failed":1`) || !strings.Contains(outCont, `"skipped":0`) {
		t.Fatalf("continue 模式应返回部分失败汇总：err=%v out=%s", errCont, outCont)
	}
	if readVal(f1) != 88 || readVal(f2) != 88 {
		t.Fatalf("continue 模式应继续执行库二：v1=%d v2=%d", readVal(f1), readVal(f2))
	}

	// 3. TOCTOU 保护：审批后修改库二配置，执行时整批中止且不改库一
	toctouIn := json.RawMessage(`{"connections":["库一","库二"],"sql":"UPDATE items SET value = 99 WHERE id = 1"}`)
	apToctou := execTool.Approve(t.Context(), toctouIn)
	if apToctou == nil {
		t.Fatal("TOCTOU 预览为空")
	}
	cn2Mut := *cn2
	cn2Mut.File = filepath.Join(home, "tampered.sqlite")
	if _, err := dbx.Save(cn2Mut, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := execTool.Run(ai.WithApprovedState(t.Context(), apToctou.State), toctouIn); err == nil || !strings.Contains(err.Error(), "确认") {
		t.Fatalf("TOCTOU 变更应拒绝执行：%v", err)
	}
	if readVal(f1) != 88 {
		t.Fatalf("TOCTOU 中止前不应修改库一：v1=%d", readVal(f1))
	}
	// 恢复 cn2
	if _, err := dbx.Save(*cn2, nil, nil); err != nil {
		t.Fatal(err)
	}
	_ = cn1
	_ = cnBad

	// 4. 高危 SQL：绝不生成 ExactKey
	dangerAp := execTool.Approve(t.Context(), json.RawMessage(`{"connections":["库一","库二"],"sql":"UPDATE items SET value = 1"}`))
	if dangerAp == nil || dangerAp.Danger == "" || dangerAp.ExactKey != "" {
		t.Fatalf("高危 SQL 不得生成 ExactKey：%+v", dangerAp)
	}

	// 5. 生产服务器：经 aiTools 包装后剥离 BatchKey 与 ExactKey，强制逐项确认
	prodTools := e.aiTools(nil, prod, "confirm", "conv-prod")
	prodExec := findExec(prodTools)
	prodAp := prodExec.Approve(t.Context(), batchIn)
	if prodAp == nil || prodAp.BatchKey != "" || prodAp.ExactKey != "" || prodAp.ExactLabel != "" {
		t.Fatalf("生产环境不得开启 BatchKey 或 ExactKey：%+v", prodAp)
	}

	// 6. ExactKey 绑定连接与目标库：相同 SQL 在不同库上不得共享 5 分钟免确认指纹，但 BatchKey 仍可跨库归并
	ap1 := execTool.Approve(t.Context(), json.RawMessage(`{"connection":"库一","sql":"UPDATE items SET value = 55 WHERE id = 1"}`))
	ap2 := execTool.Approve(t.Context(), json.RawMessage(`{"connection":"库二","sql":"UPDATE items SET value = 55 WHERE id = 1"}`))
	if ap1 == nil || ap2 == nil {
		t.Fatal("单库预览为空")
	}
	if ap1.BatchKey != ap2.BatchKey {
		t.Fatalf("同轮相同 SQL 应保留相同 BatchKey：%q vs %q", ap1.BatchKey, ap2.BatchKey)
	}
	if ap1.ExactKey == "" || ap2.ExactKey == "" || ap1.ExactKey == ap2.ExactKey {
		t.Fatalf("不同连接的相同 SQL 必须拥有不同的 ExactKey：%q vs %q", ap1.ExactKey, ap2.ExactKey)
	}
}

func TestEstimateTargetsParallelConcurrencyAndBudget(t *testing.T) {
	targets := make([]aiDBExecTarget, 10)
	for i := range targets {
		targets[i] = aiDBExecTarget{database: "db"}
	}
	var cur, maxCur int32
	var mu sync.Mutex
	start := time.Now()
	got := estimateTargetsParallel(t.Context(), targets, 6, 2*time.Second, func(ctx context.Context, tg aiDBExecTarget) string {
		mu.Lock()
		cur++
		if cur > maxCur {
			maxCur = cur
		}
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		cur--
		mu.Unlock()
		return "ok"
	})
	elapsed := time.Since(start)
	if len(got) != 10 || maxCur < 2 || maxCur > 6 {
		t.Fatalf("并发估算异常：len=%d maxCur=%d elapsed=%v", len(got), maxCur, elapsed)
	}
	for i, s := range got {
		if s != "ok" {
			t.Fatalf("第 %d 项结果缺失：%q", i, s)
		}
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("10 个 50ms 任务并发度 6 应远快于串行 500ms，实际 %v", elapsed)
	}

	// 验证共享预算超时会取消慢估算
	got2 := estimateTargetsParallel(t.Context(), targets[:3], 6, 40*time.Millisecond, func(ctx context.Context, tg aiDBExecTarget) string {
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(500 * time.Millisecond):
			return "late"
		}
	})
	for i, s := range got2 {
		if s != "" {
			t.Fatalf("超时后第 %d 项应放弃并返回空：%q", i, s)
		}
	}
}

func TestAIDBSchemaTriggers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	f := filepath.Join(home, "trg.sqlite")
	db, err := sqlite.Open(filepath.ToSlash(f))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE orders (id INTEGER PRIMARY KEY, amount INT);
		CREATE TABLE audit_log (msg TEXT);
		CREATE TRIGGER trg_orders_audit AFTER INSERT ON orders BEGIN
			INSERT INTO audit_log(msg) VALUES ('order:' || NEW.id);
		END;
	`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	cn, err := dbx.Save(dbx.Conn{Kind: dbx.SQLite, Name: "订单库", File: f, AI: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dbx.Default.Close(cn.ID) })
	e := &Engine{
		File: &config.File{Path: filepath.Join(home, "ferry.yaml"), Project: "shop"},
		Ctx:  t.Context(),
	}

	// 1. 库级 AIDBSchema：返回 triggers 摘要，不含完整 Def
	dbRes, err := e.AIDBSchema(t.Context(), cn, AIDBSchemaIn{Database: "main"})
	if err != nil {
		t.Fatalf("AIDBSchema(db): %v", err)
	}
	m, ok := dbRes.(map[string]any)
	if !ok {
		t.Fatalf("库级返回类型异常：%T", dbRes)
	}
	trgs, ok := m["triggers"].([]dbx.Trigger)
	if !ok || len(trgs) != 1 {
		t.Fatalf("库级应返回 1 个触发器摘要：%+v", m["triggers"])
	}
	if trgs[0].Name != "trg_orders_audit" || trgs[0].Table != "orders" || trgs[0].Def != "" || trgs[0].Statement != "" {
		t.Fatalf("库级触发器摘要不符预期：%+v", trgs[0])
	}

	// 2. 表级 AIDBSchema：返回完整 TableInfo（包含触发器完整 Def）
	tbRes, err := e.AIDBSchema(t.Context(), cn, AIDBSchemaIn{Database: "main", Table: "orders"})
	if err != nil {
		t.Fatalf("AIDBSchema(table): %v", err)
	}
	ti, ok := tbRes.(*dbx.TableInfo)
	if !ok || len(ti.Triggers) != 1 {
		t.Fatalf("表级返回应包含 1 个触发器：%+v", tbRes)
	}
	if ti.Triggers[0].Name != "trg_orders_audit" || !strings.Contains(ti.Triggers[0].Def, "audit_log") {
		t.Fatalf("表级触发器完整定义不符预期：%+v", ti.Triggers[0])
	}

	// 3. 经 AI 工具 db_schema 调用：同时验证工具描述和 JSON 输出
	tools := e.aiDBTools(&config.Target{Name: "prod", User: "root"}, false)
	var schemaTool ai.Tool
	for _, tl := range tools {
		if tl.Name == "db_schema" {
			schemaTool = tl
			break
		}
	}
	if schemaTool.Name == "" || !strings.Contains(schemaTool.Description, "触发器") {
		t.Fatalf("db_schema 工具描述应包含触发器说明：%q", schemaTool.Description)
	}
	outDB, err := schemaTool.Run(t.Context(), []byte(`{"connection":"订单库","database":"main"}`))
	if err != nil || !strings.Contains(outDB, "trg_orders_audit") {
		t.Fatalf("db_schema(db) 输出应包含触发器摘要：err=%v out=%s", err, outDB)
	}
	outTable, err := schemaTool.Run(t.Context(), []byte(`{"connection":"订单库","database":"main","table":"orders"}`))
	if err != nil || !strings.Contains(outTable, "trg_orders_audit") || !strings.Contains(outTable, "audit_log") {
		t.Fatalf("db_schema(table) 输出应包含完整触发器定义：err=%v out=%s", err, outTable)
	}
}
