package taskhist

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOrphanAndCorruptMainSummariesAreCleaned(t *testing.T) {
	dir := t.TempDir()
	sdir := filepath.Join(dir, "summaries")
	if err := os.MkdirAll(sdir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 1. 孤立的旧版 v1 敏感摘要（主文件已不存在）
	orphanPath := summaryFile(dir, "orphan-001")
	if err := os.WriteFile(orphanPath, []byte(`{"version":1,"id":"orphan-001","error":"LEAKED_CELL"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// 2. 主文件已损坏但旧版摘要仍在
	corruptMain := filepath.Join(dir, "broken-001.json")
	corruptSum := summaryFile(dir, "broken-001")
	if err := os.WriteFile(corruptMain, []byte("{{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptSum, []byte(`{"version":1,"id":"broken-001","error":"LEAKED_CORRUPT"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// List(dir, true) 必须清理孤立摘要与损坏主文件对应的旧摘要，但不删除损坏的主文件本身
	if _, err := List(dir, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("orphan v1 summary was not deleted: %v", err)
	}
	if _, err := os.Stat(corruptSum); !os.IsNotExist(err) {
		t.Fatalf("stale summary for corrupt main file was not deleted: %v", err)
	}
	if _, err := os.Stat(corruptMain); err != nil {
		t.Fatalf("corrupt main file should not be silently deleted: %v", err)
	}

	// 3. Delete 在主文件已不存在时也应删除残留摘要
	orphan2 := summaryFile(dir, "orphan-002")
	if err := os.WriteFile(orphan2, []byte(`{"version":1,"id":"orphan-002","error":"LEAK2"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Delete(dir, "orphan-002"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan2); !os.IsNotExist(err) {
		t.Fatalf("Delete must remove orphan summary when main file is already absent: %v", err)
	}

	// 4. CleanWithUsage 统计损坏文件计数且不得谎称存在运行中任务
	res := CleanWithUsage(dir, 0, 1, 0, "")
	if !res.OverLimit || res.RunningCount != 0 || res.CorruptCount != 1 {
		t.Fatalf("expected 0 running and 1 corrupt, got %+v", res)
	}
}

func TestLoadRefreshesStaleSQLSummaryAndScrubsMigrateNative(t *testing.T) {
	dir := t.TempDir()
	// 1. SQL 导入已有脱敏正文但残留 v1 脏摘要：Load 必须重写摘要清除脏内容
	sqlRec := &Record{
		ID:        "sql-imp-01",
		Title:     "执行 SQL 文件",
		Operation: "db import-sql",
		Status:    Failed,
		StartedAt: 1,
		SQLFile:   true,
	}
	if err := Save(dir, sqlRec); err != nil {
		t.Fatal(err)
	}
	sumPath := summaryFile(dir, sqlRec.ID)
	if err := os.WriteFile(sumPath, []byte(`{"version":1,"id":"sql-imp-01","error":"SECRET_SQL_ROW"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, sqlRec.ID); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(sumPath); err != nil || bytes.Contains(raw, []byte("SECRET_SQL_ROW")) {
		t.Fatalf("Load failed to purge stale SQL summary: %v %s", err, raw)
	}

	// 2. db migrate-run 与 db native-run 原始数据库错误和日志行必须脱敏
	for _, op := range []string{"db migrate-run", "db native-run"} {
		r := &Record{
			ID:        "task-" + strings.ReplaceAll(op, " ", "-"),
			Title:     op,
			Operation: op,
			Status:    Failed,
			StartedAt: 2,
			Error:     "ERROR 1062 Duplicate entry 'PRIVATE_USER_TOKEN'",
			Lines:     json.RawMessage(`[{"msg":"pg_restore: PRIVATE_USER_TOKEN"}]`),
			Data:      json.RawMessage(`{"phase":"复制数据","rows":10,"rawSql":"PRIVATE_USER_TOKEN"}`),
		}
		if err := Save(dir, r); err != nil {
			t.Fatal(err)
		}
		p, _ := path(dir, r.ID)
		for _, f := range []string{p, summaryFile(dir, r.ID)} {
			b, err := os.ReadFile(f)
			if err != nil || bytes.Contains(b, []byte("PRIVATE_USER_TOKEN")) {
				t.Fatalf("%s leaked raw error into %s: %v %s", op, f, err, b)
			}
		}
	}

	// 3. 旧版 SQL 导入任务（Operation 为空、仅靠 SQLFile/Title 识别）必须规范化 Operation 并覆盖旧敏感摘要
	legacySQL := &Record{
		ID:        "legacy-sql-1",
		Title:     "执行 SQL 文件 import.sql",
		Status:    Failed,
		StartedAt: 3,
		SQLFile:   true,
		Error:     "LEAKED_LEGACY_SQL",
	}
	if err := Save(dir, legacySQL); err != nil {
		t.Fatal(err)
	}
	loadedLegacy, err := Load(dir, legacySQL.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loadedLegacy.Operation != "db import-sql" || strings.Contains(loadedLegacy.Error, "LEAKED_LEGACY_SQL") {
		t.Fatalf("legacy SQL record must normalize Operation and scrub error: %+v", loadedLegacy)
	}

	// 4. db migrate-run / db native-run 处于 Running 时也必须清空原始 Error
	runningMig := &Record{
		ID:        "running-mig-1",
		Title:     "迁移数据库",
		Operation: "db migrate-run",
		Status:    Running,
		StartedAt: 4,
		Error:     "RAW_RUNNING_SECRET",
	}
	if err := Save(dir, runningMig); err != nil {
		t.Fatal(err)
	}
	loadedRun, err := Load(dir, runningMig.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loadedRun.Error != "" {
		t.Fatalf("running migrate-run record must not retain raw error: %+v", loadedRun)
	}
}
