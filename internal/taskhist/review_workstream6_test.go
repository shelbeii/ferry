package taskhist

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMCPDBExecAndMigrateNativeScrubbing(t *testing.T) {
	dir := t.TempDir()

	// 1. MCP db-exec 批量写入：原始 SQL、连接名、行数据与驱动错误绝不能落盘，仅保留安全计数。
	batchRec := &Record{
		ID:        "mcp-db-batch-1",
		Title:     "批量改数据库（Cursor 请求 · 离线执行）",
		Operation: "mcp db-exec",
		Status:    Failed,
		StartedAt: 1000,
		EndedAt:   2000,
		Error:     `pq: duplicate key value violates unique constraint (secret_email=alice@corp.internal)`,
		Data: json.RawMessage(`[
			{"ok":true,"sql":"UPDATE users SET secret='s1'","affected":1},
			{"ok":false,"sql":"DELETE FROM secrets WHERE token='tok_secret_99'","error":"constraint secret_fk"},
			{"skipped":true,"sql":"INSERT INTO audit VALUES('leak_me')"}
		]`),
		Lines: json.RawMessage(`[{"kind":"error","msg":"UPDATE users SET secret='s1' failed"}]`),
	}
	if err := Save(dir, batchRec); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, batchRec.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"alice@corp.internal", "tok_secret_99", "leak_me", "UPDATE users", "constraint secret_fk"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("落盘正文泄露敏感内容 %q：%s", secret, string(raw))
		}
	}
	loaded, err := Load(dir, batchRec.ID)
	if err != nil {
		t.Fatal(err)
	}
	var counts struct {
		Total     int `json:"total"`
		Succeeded int `json:"succeeded"`
		Failed    int `json:"failed"`
		Skipped   int `json:"skipped"`
	}
	if err := json.Unmarshal(loaded.Data, &counts); err != nil || counts.Total != 3 || counts.Succeeded != 1 || counts.Failed != 1 || counts.Skipped != 1 {
		t.Fatalf("批量计数异常：%s (%v)", loaded.Data, err)
	}
	if loaded.Error != "数据库写操作失败，详因仅在当前会话展示，请核对目标库状态" {
		t.Fatalf("错误文案未固定脱敏：%q", loaded.Error)
	}

	// 2. 历史空 Operation 的 db migrate-run 与 db native-run 标题兜底及真实 schema 校验。
	migRec := &Record{
		ID:        "mig-legacy-1",
		Title:     "迁移数据库 · prod → staging",
		Status:    Failed,
		StartedAt: 3000,
		EndedAt:   4000,
		Error:     "copy row (secret_phone=13800138000) failed",
		Detail: json.RawMessage(`{
			"rawError": "secret_phone=13800138000",
			"migration": {
				"phase": "复制数据",
				"rows": 42,
				"created": [{"schema":"public","name":"orders","leak":"drop_me"}],
				"skipped": [{"schema":"public","name":"users"}]
			}
		}`),
	}
	if err := Save(dir, migRec); err != nil {
		t.Fatal(err)
	}
	migLoaded, err := Load(dir, migRec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if migLoaded.Operation != dbMigrateOp {
		t.Fatalf("Operation=%q want=%q", migLoaded.Operation, dbMigrateOp)
	}
	if strings.Contains(string(migLoaded.Detail), "secret_phone") || strings.Contains(string(migLoaded.Detail), "drop_me") {
		t.Fatalf("migrate detail 泄露非法字段：%s", migLoaded.Detail)
	}
	if !strings.Contains(string(migLoaded.Detail), `"rows":42`) || !strings.Contains(string(migLoaded.Detail), `"name":"users"`) {
		t.Fatalf("migrate detail 未保留安全迁移进度与 skipped 表：%s", migLoaded.Detail)
	}

	natRec := &Record{
		ID:        "native-legacy-1",
		Title:     "服务器端迁移数据库 · prod",
		Status:    OK,
		StartedAt: 5000,
		EndedAt:   6000,
		Data:      json.RawMessage(`{"method":"pg_dump","tables":12,"elapsedMs":3450,"warnings":["secret_warning_value"]}`),
	}
	if err := Save(dir, natRec); err != nil {
		t.Fatal(err)
	}
	natLoaded, err := Load(dir, natRec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if natLoaded.Operation != dbNativeOp || strings.Contains(string(natLoaded.Data), "secret_warning_value") {
		t.Fatalf("native-run 未正确脱敏：%s", natLoaded.Data)
	}
	if !strings.Contains(string(natLoaded.Data), `"method":"pg_dump"`) || !strings.Contains(string(natLoaded.Data), `"tables":12`) || !strings.Contains(string(natLoaded.Data), `"elapsedMs":3450`) {
		t.Fatalf("native-run 未保留真实 DBTransferResult 安全字段：%s", natLoaded.Data)
	}

	// 3. v3 旧摘要缓存（含未脱敏的 MCP 改数据库错误）在 List 时必须因 summaryVersion=4 失效并重建。
	legacyPath := filepath.Join(dir, "legacy-mcp-v3.json")
	legacyBody := `{"id":"legacy-mcp-v3","title":"MCP 改数据库","status":"failed","startedAt":7000,"endedAt":7100,"error":"SQL leak: secret_token_v3"}`
	if err := os.WriteFile(legacyPath, []byte(legacyBody), 0o600); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(legacyPath)
	v3Cache, _ := json.Marshal(cachedTask{
		Version:  3,
		Modified: fi.ModTime().UnixNano(),
		Summary:  Summary{ID: "legacy-mcp-v3", Title: "MCP 改数据库", Status: Failed, StartedAt: 7000, Error: "SQL leak: secret_token_v3", Bytes: fi.Size()},
	})
	_ = os.MkdirAll(filepath.Join(dir, "summaries"), 0o700)
	if err := os.WriteFile(summaryFile(dir, "legacy-mcp-v3"), v3Cache, 0o600); err != nil {
		t.Fatal(err)
	}
	items, err := List(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, it := range items {
		if it.ID == "legacy-mcp-v3" {
			found = true
			if strings.Contains(it.Error, "secret_token_v3") {
				t.Fatalf("v3 旧摘要未被刷新脱敏：%+v", it)
			}
		}
	}
	if !found {
		t.Fatal("未列出 legacy-mcp-v3")
	}
}

func TestClassifyRecordReadOnlyAndEvictSummaries(t *testing.T) {
	dir := t.TempDir()
	// 1. 直接写任务正文但不写 summary，调用 UsageDetails 不得产生写盘副作用。
	recPath := filepath.Join(dir, "readonly-1.json")
	if err := os.WriteFile(recPath, []byte(`{"id":"readonly-1","title":"deploy","status":"ok","startedAt":100}`), 0o600); err != nil {
		t.Fatal(err)
	}
	u := UsageDetails(dir)
	if u.Count != 1 {
		t.Fatalf("UsageDetails count=%d want 1", u.Count)
	}
	if _, err := os.Stat(summaryFile(dir, "readonly-1")); !os.IsNotExist(err) {
		t.Fatalf("classifyRecord 必须严格只读，不得写入 summary 缓存：%v", err)
	}

	// 2. CleanWithUsage 在超限时优先驱逐可重建 summaries/*.json，并上报不可删目录阻断告警。
	running := &Record{ID: "run-keep-1", Title: "running", Status: Running, StartedAt: 200}
	if err := Save(dir, running); err != nil {
		t.Fatal(err)
	}
	// 放一个大号摘要和一个非法子目录到 summaries/
	bigSummary := filepath.Join(dir, "summaries", "run-keep-1.json")
	fi, _ := os.Stat(filepath.Join(dir, "run-keep-1.json"))
	pad := strings.Repeat("x", 4096)
	rawSum, _ := json.Marshal(cachedTask{Version: summaryVersion, Modified: fi.ModTime().UnixNano(), Summary: Summary{ID: "run-keep-1", Title: pad, Status: Running, Bytes: fi.Size()}})
	if err := os.WriteFile(bigSummary, rawSum, 0o600); err != nil {
		t.Fatal(err)
	}
	blockerDir := filepath.Join(dir, "summaries", "rogue-dir")
	if err := os.MkdirAll(blockerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 新建的 summary-* 临时文件（未超龄）不应被 pruneSummaries 误删
	freshTmp := filepath.Join(dir, "summaries", "summary-in-flight")
	if err := os.WriteFile(freshTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleTmp := filepath.Join(dir, "summaries", "summary-stale")
	if err := os.WriteFile(staleTmp, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(staleTmp, oldTime, oldTime)

	// 配额设为大于 running 主正文但小于 running+bigSummary：驱逐摘要后应落回配额内！
	res := CleanWithUsage(dir, 0, fi.Size()+512, 0, "")
	if res.OverLimit || res.SummaryBytes != 0 {
		t.Fatalf("超限时应先驱逐可重建摘要：%+v", res)
	}
	if len(res.SummaryWarnings) == 0 || !strings.Contains(strings.Join(res.SummaryWarnings, ","), "rogue-dir") {
		t.Fatalf("应上报不可删子目录阻断告警：%v", res.SummaryWarnings)
	}
	if _, err := os.Stat(freshTmp); err != nil {
		t.Fatalf("未超龄的并发 summary-* 临时文件不应被误删：%v", err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("超龄的 summary-* 临时文件应被清理：%v", err)
	}

	// 3. CleanAllIDs 仅返回实际删除的已结束任务 ID（保留损坏文件与运行中任务）。
	if err := os.WriteFile(filepath.Join(dir, "corrupt-1.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(dir, &Record{ID: "finish-001", Title: "done", Status: OK, StartedAt: 300}); err != nil {
		t.Fatal(err)
	}
	ids, _ := CleanAllIDs(dir)
	if len(ids) != 1 || ids[0] != "finish-001" {
		t.Fatalf("CleanAllIDs=%v want=[finish-001]", ids)
	}
	if _, err := os.Stat(filepath.Join(dir, "corrupt-1.json")); err != nil {
		t.Fatalf("损坏文件应保留供用户检查：%v", err)
	}
}
