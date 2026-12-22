package taskhist

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLegacySingleTargetMCPDBExecV5MigrationAndSummaryWarnings(t *testing.T) {
	dir := t.TempDir()
	rawRec := Record{
		ID:        "legacy-mcp-01",
		Title:     "改数据库 prod/orders",
		Status:    Failed,
		StartedAt: 1700000000000,
		Error:     `ERROR: duplicate key value violates unique constraint "orders_pkey" (secret_token_val)`,
		Lines:     json.RawMessage(`[{"kind":"error","msg":"INSERT secret_token_val"}]`),
	}
	b, _ := json.Marshal(rawRec)
	mainPath := filepath.Join(dir, rawRec.ID+".json")
	if err := os.WriteFile(mainPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(mainPath)
	// 写入旧版 v4 缓存（时间戳和大小均与正文一致，但含原始业务报错），验证 summaryVersion=5 会强制刷新并脱敏。
	sdir := filepath.Join(dir, "summaries")
	_ = os.MkdirAll(sdir, 0o700)
	stale := cachedTask{
		Version:  4,
		Modified: fi.ModTime().UnixNano(),
		Summary:  Summary{ID: rawRec.ID, Title: rawRec.Title, Status: Failed, Error: rawRec.Error, Bytes: fi.Size()},
	}
	sb, _ := json.Marshal(stale)
	_ = os.WriteFile(filepath.Join(sdir, rawRec.ID+".json"), sb, 0o600)
	// 同时放一个异常子目录，验证 ListWithWarnings 透传告警。
	_ = os.MkdirAll(filepath.Join(sdir, "bad-subdir"), 0o700)

	items, warns, err := ListWithWarnings(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 task, got %d", len(items))
	}
	if strings.Contains(items[0].Error, "secret_token_val") {
		t.Fatalf("legacy single-target MCP db-exec summary was not scrubbed on v5 migration: %q", items[0].Error)
	}
	loaded, err := Load(dir, rawRec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(loaded.Error, "secret_token_val") || len(loaded.Lines) != 0 {
		t.Fatalf("legacy single-target MCP db-exec main record was not scrubbed: %+v", loaded)
	}
	if len(warns) == 0 || !strings.Contains(strings.Join(warns, ","), "bad-subdir") {
		t.Fatalf("ListWithWarnings should report unexpected summary subdir, got: %v", warns)
	}
}

func TestCleanAllWithLimitEvictsRebuildableSummaries(t *testing.T) {
	dir := t.TempDir()
	// 一个运行中任务（约 200B）+ 一个可重建的巨大 summary 缓存（20KB），配额设为 4KB。
	rec := &Record{ID: "run-01", Title: "deploy", Status: Running, StartedAt: 1700000000000}
	if err := Save(dir, rec); err != nil {
		t.Fatal(err)
	}
	bigSum := filepath.Join(dir, "summaries", "run-01.json")
	_ = os.WriteFile(bigSum, []byte(strings.Repeat(" ", 20*1024)), 0o600)

	_, _ = CleanAllWithLimit(dir, 4*1024)
	u := UsageDetails(dir)
	if u.SummaryBytes != 0 || u.Bytes > 4*1024 {
		t.Fatalf("CleanAllWithLimit should evict rebuildable summaries to fit quota: %+v", u)
	}
}
