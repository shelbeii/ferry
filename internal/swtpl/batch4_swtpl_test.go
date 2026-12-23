package swtpl

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBatch4DeleteAndBuiltinSourceRejectTraversal(t *testing.T) {
	base := t.TempDir()
	userDir := filepath.Join(base, "templates")
	_ = os.MkdirAll(userDir, 0o755)
	victim := filepath.Join(base, "connections.yaml")
	_ = os.WriteFile(victim, []byte("keep"), 0o600)

	if err := Delete(userDir, "../connections"); err == nil {
		t.Fatal("Delete 必须拒绝路径穿越 ID")
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatal("宿主机文件被 Delete 误删")
	}
	if _, err := BuiltinSource("../secret"); err == nil {
		t.Fatal("BuiltinSource 必须拒绝非法 ID")
	}
}
