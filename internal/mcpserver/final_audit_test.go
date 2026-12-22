package mcpserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
)

func TestPendingMultilineCompactionAndCorruptCleanup(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	// 1. 多行格式化 JSON 暂存记录在合并到 calls.jsonl 时必须压缩为单行
	pdir := pendingLogDir()
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		t.Fatal(err)
	}
	pretty := "{\n  \"recordId\": \"rec-multiline-1\",\n  \"time\": \"2026-12-22T00:00:00Z\",\n  \"tool\": \"app_status\",\n  \"ok\": true\n}\n"
	if err := os.WriteFile(filepath.Join(pdir, "01.json"), []byte(pretty), 0o600); err != nil {
		t.Fatal(err)
	}
	// 2. 同时放一个损坏的暂存文件进入 pending/corrupt/
	if err := os.WriteFile(filepath.Join(pdir, "02-corrupt.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	page := Calls(CallFilter{}, 0, 50)
	if page.Count != 1 || page.Corrupt != 1 {
		t.Fatalf("expected 1 merged + 1 quarantined corrupt, got count=%d corrupt=%d", page.Count, page.Corrupt)
	}
	rawLog, err := os.ReadFile(LogFile())
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) != 1 {
		t.Fatalf("calls.jsonl must stay single-line per entry after merging pretty JSON, got %d lines: %q", len(lines), string(rawLog))
	}
	var parsed callEntry
	if err := json.Unmarshal([]byte(lines[0]), &parsed); err != nil || parsed.RecordID != "rec-multiline-1" {
		t.Fatalf("compacted calls.jsonl entry invalid: %v (%+v)", err, parsed)
	}

	// 3. 按天数清理应删掉超过 7 天的隔离文件
	ents, _ := os.ReadDir(pendingCorruptDir())
	if len(ents) != 1 {
		t.Fatalf("expected 1 file in pending/corrupt, got %d", len(ents))
	}
	oldPath := filepath.Join(pendingCorruptDir(), ents[0].Name())
	oldTime := time.Now().AddDate(0, 0, -10)
	_ = os.Chtimes(oldPath, oldTime, oldTime)
	if _, err := TryCleanLog(7, 0, false); err != nil {
		t.Fatal(err)
	}
	if n := corruptPendingCount(); n != 0 {
		t.Fatalf("aged corrupt quarantine file should be pruned by TryCleanLog(7, 0, false), remaining=%d", n)
	}

	// 4. mcp-log clean --all 必须清空隔离目录并清除粘性告警
	_ = os.MkdirAll(pendingCorruptDir(), 0o700)
	_ = os.WriteFile(filepath.Join(pendingCorruptDir(), "fresh.json"), []byte("{bad"), 0o600)
	if corruptPendingCount() != 1 {
		t.Fatal("expected 1 fresh corrupt file")
	}
	if _, err := TryCleanLog(0, 0, true); err != nil {
		t.Fatal(err)
	}
	if n := corruptPendingCount(); n != 0 {
		t.Fatalf("TryCleanLog(..., all=true) must clear pending/corrupt, remaining=%d", n)
	}
}
