package appdir

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBatch3WithinDotDotPrefixAndAtomicWrite(t *testing.T) {
	base := t.TempDir()
	child := filepath.Join(base, "..backup")
	if !within(child, base) {
		t.Fatalf("子目录 ..backup 应判定为在 %s 内部", base)
	}
	outside := filepath.Join(filepath.Dir(base), "..backup")
	if within(outside, base) {
		t.Fatalf("外部兄弟路径 %s 不得判定为在 %s 内部", outside, base)
	}

	target := filepath.Join(base, "data.json")
	// 预先放一个固定同名 .tmp 目录，使用 CreateTemp 后不得受影响
	if err := os.Mkdir(target+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(target, []byte("ok\n"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic 应使用随机临时文件而不与固定 .tmp 冲突：%v", err)
	}
	b, err := os.ReadFile(target)
	if err != nil || string(b) != "ok\n" {
		t.Fatalf("内容不符：%q err=%v", string(b), err)
	}
}
