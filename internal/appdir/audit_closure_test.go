package appdir

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAuditMoveSymlinkToSelfPreservesData(t *testing.T) {
	if runtime.GOOS == "windows" {
		probe := t.TempDir()
		if err := os.Symlink(probe, filepath.Join(t.TempDir(), "probe")); err != nil {
			t.Skipf("Windows 无符号链接权限，跳过：%v", err)
		}
	}
	base := t.TempDir()
	from := filepath.Join(base, "real-data")
	if err := os.MkdirAll(from, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(from, "settings.json")
	if err := os.WriteFile(marker, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "link-data")
	if err := os.Symlink(from, alias); err != nil {
		t.Fatal(err)
	}
	if err := Move(from, alias); err != nil {
		t.Fatalf("Move(from, symlinkToFrom) 应作为安全空操作返回 nil：%v", err)
	}
	got, err := os.ReadFile(marker)
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("同目录符号链接迁移后原数据必须完好无损：err=%v got=%q", err, string(got))
	}
}
