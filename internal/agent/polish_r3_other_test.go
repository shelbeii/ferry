//go:build !linux

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Item 1 (!linux): safeMoveIntoRoot 回退路径通过随机兄弟临时名复制再落位，遇到目标已存在（含并发竞态）绝不删除目标数据。
func TestR3OtherSafeMoveIntoRootFallbackPreservesExisting(t *testing.T) {
	origRename := safeMoveRename
	t.Cleanup(func() { safeMoveRename = origRename })

	assertNoMoveTemps := func(t *testing.T, dir string) {
		t.Helper()
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".ferry-move-") {
				t.Fatalf("leftover temp entry %s in %s", e.Name(), dir)
			}
		}
	}

	t.Run("preexisting_target_survives", func(t *testing.T) {
		rootDir := filepath.Join(t.TempDir(), "root")
		if err := os.MkdirAll(filepath.Join(rootDir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		existing := filepath.Join(rootDir, "sub", "data.txt")
		if err := os.WriteFile(existing, []byte("precious-existing"), 0o644); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(t.TempDir(), "src.txt")
		if err := os.WriteFile(src, []byte("new-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := safeOpenRoot(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		err = safeMoveIntoRoot(src, root, "sub/data.txt", 0, 0, false)
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected os.ErrExist, got: %v", err)
		}
		if got, rerr := os.ReadFile(existing); rerr != nil || string(got) != "precious-existing" {
			t.Fatalf("pre-existing target must remain untouched: got=%q err=%v", got, rerr)
		}
		assertNoMoveTemps(t, filepath.Join(rootDir, "sub"))
	})

	t.Run("fallback_concurrent_race_preserves_clean", func(t *testing.T) {
		rootDir := filepath.Join(t.TempDir(), "root")
		if err := os.MkdirAll(filepath.Join(rootDir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		srcDir := filepath.Join(t.TempDir(), "src-tree")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("from-src"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := safeOpenRoot(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		targetDir := filepath.Join(rootDir, "sub", "target")
		safeMoveRename = func(oldpath, newpath string) error {
			// 模拟跨分区 rename 失败，同时目标路径并发出现已有数据
			_ = os.MkdirAll(targetDir, 0o755)
			_ = os.WriteFile(filepath.Join(targetDir, "keep.txt"), []byte("raced-precious"), 0o644)
			return errors.New("simulated EXDEV")
		}

		err = safeMoveIntoRoot(srcDir, root, "sub/target", 0, 0, false)
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected os.ErrExist on concurrent creation during fallback, got: %v", err)
		}
		if got, rerr := os.ReadFile(filepath.Join(targetDir, "keep.txt")); rerr != nil || string(got) != "raced-precious" {
			t.Fatalf("raced pre-existing data at clean must survive: got=%q err=%v", got, rerr)
		}
		if got, rerr := os.ReadFile(filepath.Join(srcDir, "a.txt")); rerr != nil || string(got) != "from-src" {
			t.Fatalf("srcDir must remain intact on EEXIST: got=%q err=%v", got, rerr)
		}
		assertNoMoveTemps(t, filepath.Join(rootDir, "sub"))
	})

	t.Run("fallback_clean_success", func(t *testing.T) {
		rootDir := filepath.Join(t.TempDir(), "root")
		if err := os.MkdirAll(filepath.Join(rootDir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		srcDir := filepath.Join(t.TempDir(), "src-tree")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("moved-ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := safeOpenRoot(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		safeMoveRename = func(oldpath, newpath string) error {
			return errors.New("simulated EXDEV")
		}

		if err := safeMoveIntoRoot(srcDir, root, "sub/placed", 0, 0, false); err != nil {
			t.Fatalf("expected clean fallback move to succeed, got: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(rootDir, "sub", "placed", "a.txt")); err != nil || string(got) != "moved-ok" {
			t.Fatalf("unexpected moved file content: got=%q err=%v", got, err)
		}
		if _, err := os.Stat(srcDir); !os.IsNotExist(err) {
			t.Fatalf("srcDir must be removed after successful move")
		}
		assertNoMoveTemps(t, filepath.Join(rootDir, "sub"))
	})
}
