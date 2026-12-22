package ai

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRelinkUpdatesSummaryAndListPrunesOrphanSummaries(t *testing.T) {
	dir := t.TempDir()
	oldCfg := filepath.Join(dir, "old", "ferry.yaml")
	newCfg := filepath.Join(dir, "new", "ferry.yaml")

	conv := &Conversation{
		ID:       "conv-relink-1",
		Config:   oldCfg,
		Target:   "prod",
		Created:  time.Now().Add(-time.Minute),
		Updated:  time.Now(),
		Messages: []Message{{Role: "user", Text: "检查一下日志"}},
	}
	if err := conv.Save(dir); err != nil {
		t.Fatal(err)
	}
	// 先触发生成摘要缓存
	items, err := List(dir)
	if err != nil || len(items) != 1 || items[0].Config != oldCfg {
		t.Fatalf("初始列表异常：%+v %v", items, err)
	}
	// 放一个孤立的 .summary 文件
	orphan := summaryPath(dir, "conv-orphan-999")
	if err := os.WriteFile(orphan, []byte(`{"Summary":{"id":"conv-orphan-999"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// RelinkConfig 后立即刷新摘要缓存，List 必须直接看到新路径且顺带清理孤立摘要。
	if n := RelinkConfig(dir, oldCfg, newCfg); n != 1 {
		t.Fatalf("RelinkConfig=%d want=1", n)
	}
	items, err = List(dir)
	if err != nil || len(items) != 1 || items[0].Config != newCfg {
		t.Fatalf("重链接后 List 应返回新配置路径：%+v %v", items, err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("孤立 .summary 文件应被清理：%v", err)
	}
}
