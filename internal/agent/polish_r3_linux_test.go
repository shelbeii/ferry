//go:build linux

package agent

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/captain/ferry/internal/proto"
)

// Item 1 (Linux): safeMoveIntoRoot 跨分区/回退路径绝不能在 EEXIST 时删除目标已有数据，且仅清理随机临时路径。
func TestR3LinuxSafeMoveIntoRootFallbackPreservesExisting(t *testing.T) {
	origRenameat2 := safeMoveRenameat2
	t.Cleanup(func() { safeMoveRenameat2 = origRenameat2 })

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

	t.Run("exdev_with_preexisting_file", func(t *testing.T) {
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

		safeMoveRenameat2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
			if olddirfd == unix.AT_FDCWD {
				return unix.EXDEV
			}
			return unix.Renameat2(olddirfd, oldpath, newdirfd, newpath, flags)
		}

		err = safeMoveIntoRoot(src, root, "sub/data.txt", 0, 0, false)
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected os.ErrExist, got: %v", err)
		}
		if got, rerr := os.ReadFile(existing); rerr != nil || string(got) != "precious-existing" {
			t.Fatalf("pre-existing file at clean was damaged or deleted: got=%q err=%v", got, rerr)
		}
		if got, rerr := os.ReadFile(src); rerr != nil || string(got) != "new-data" {
			t.Fatalf("src must remain intact on EEXIST: got=%q err=%v", got, rerr)
		}
		assertNoMoveTemps(t, filepath.Join(rootDir, "sub"))
	})

	t.Run("exdev_race_before_final_renameat2_preserves_clean_and_cleans_ro_temp", func(t *testing.T) {
		rootDir := filepath.Join(t.TempDir(), "root")
		if err := os.MkdirAll(filepath.Join(rootDir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		srcDir := filepath.Join(t.TempDir(), "src-tree")
		roSub := filepath.Join(srcDir, "ro-sub")
		if err := os.MkdirAll(roSub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(roSub, "a.txt"), []byte("from-src"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roSub, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { makeWritableRecursive(srcDir) })

		root, err := safeOpenRoot(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		targetPath := filepath.Join(rootDir, "sub", "target")
		racedCreated := false
		safeMoveRenameat2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
			if olddirfd == unix.AT_FDCWD {
				return unix.EXDEV
			}
			// 模拟复制到 .ferry-move-<rand> 完成后、原子落位前，并发创建了目标目录与数据
			if !racedCreated {
				racedCreated = true
				_ = os.MkdirAll(targetPath, 0o755)
				_ = os.WriteFile(filepath.Join(targetPath, "keep.txt"), []byte("raced-precious"), 0o644)
			}
			return unix.Renameat2(olddirfd, oldpath, newdirfd, newpath, flags)
		}

		err = safeMoveIntoRoot(srcDir, root, "sub/target", 0, 0, false)
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected os.ErrExist on concurrent EEXIST race, got: %v", err)
		}
		if !racedCreated {
			t.Fatal("expected second Renameat2 hook to execute")
		}
		if got, rerr := os.ReadFile(filepath.Join(targetPath, "keep.txt")); rerr != nil || string(got) != "raced-precious" {
			t.Fatalf("pre-existing raced data at clean must survive EEXIST: got=%q err=%v", got, rerr)
		}
		if _, err := os.Stat(filepath.Join(srcDir, "ro-sub", "a.txt")); err != nil {
			t.Fatalf("srcDir must remain intact on EEXIST: %v", err)
		}
		assertNoMoveTemps(t, filepath.Join(rootDir, "sub"))
	})

	t.Run("enosys_race_preserves_clean", func(t *testing.T) {
		rootDir := filepath.Join(t.TempDir(), "root")
		if err := os.MkdirAll(filepath.Join(rootDir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(t.TempDir(), "src.txt")
		if err := os.WriteFile(src, []byte("from-src"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := safeOpenRoot(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		targetPath := filepath.Join(rootDir, "sub", "item.txt")
		safeMoveRenameat2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
			if olddirfd != unix.AT_FDCWD {
				_ = os.WriteFile(targetPath, []byte("enosys-raced"), 0o644)
			}
			return unix.ENOSYS
		}

		err = safeMoveIntoRoot(src, root, "sub/item.txt", 0, 0, false)
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected os.ErrExist under ENOSYS race, got: %v", err)
		}
		if got, rerr := os.ReadFile(targetPath); rerr != nil || string(got) != "enosys-raced" {
			t.Fatalf("target data must survive ENOSYS race: got=%q err=%v", got, rerr)
		}
		assertNoMoveTemps(t, filepath.Join(rootDir, "sub"))
	})

	t.Run("exdev_clean_success", func(t *testing.T) {
		rootDir := filepath.Join(t.TempDir(), "root")
		if err := os.MkdirAll(filepath.Join(rootDir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(t.TempDir(), "src.txt")
		if err := os.WriteFile(src, []byte("moved-ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := safeOpenRoot(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		safeMoveRenameat2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
			if olddirfd == unix.AT_FDCWD {
				return unix.EXDEV
			}
			return unix.Renameat2(olddirfd, oldpath, newdirfd, newpath, flags)
		}

		if err := safeMoveIntoRoot(src, root, "sub/placed.txt", 0, 0, false); err != nil {
			t.Fatalf("expected clean EXDEV fallback to succeed, got: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(rootDir, "sub", "placed.txt")); err != nil || string(got) != "moved-ok" {
			t.Fatalf("unexpected moved content: got=%q err=%v", got, err)
		}
		if _, err := os.Stat(src); !os.IsNotExist(err) {
			t.Fatalf("src must be removed after successful fallback move")
		}
		assertNoMoveTemps(t, filepath.Join(rootDir, "sub"))
	})
}

// Item 3 (Linux): 真实文件系统校验 isSafeRootOwnedPathDir 与 probeRuntimeShell 的自定义 root 目录（deps.node）。
func TestR3LinuxSafeRootOwnedPathRealFS(t *testing.T) {
	if !isSafeRootOwnedPathDir("/usr/bin") {
		t.Fatal("/usr/bin should pass isSafeRootOwnedPathDir on Linux")
	}
	if isSafeRootOwnedPathDir("/tmp") {
		t.Fatal("/tmp (world-writable sticky) must fail isSafeRootOwnedPathDir")
	}
	// 世界可写目录和其中的符号链接指向 /usr/bin 也必须拒绝
	writable := filepath.Join(t.TempDir(), "world-writable")
	if err := os.MkdirAll(writable, 0o777); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(writable, 0o777)
	if isSafeRootOwnedPathDir(writable) {
		t.Fatalf("world-writable dir %s must fail isSafeRootOwnedPathDir", writable)
	}
	symToUsrBin := filepath.Join(writable, "usr-bin-link")
	if err := os.Symlink("/usr/bin", symToUsrBin); err != nil {
		t.Fatal(err)
	}
	if isSafeRootOwnedPathDir(symToUsrBin) {
		t.Fatalf("symlink inside world-writable dir must fail isSafeRootOwnedPathDir")
	}

	// 当运行在 root 且测试临时目录处于 root 独占祖先链下（如 Docker 软链 TMPDIR=/symlink_tmp -> /private_tmp 0755）时，
	// 端到端实测 realSystem 下 deps.node 自定义 root 目录中的 node 与 #!/usr/bin/env node 封装的 npm。
	base := t.TempDir()
	if os.Geteuid() == 0 && checkRootOwnedChain(base) == nil {
		customBin := filepath.Join(base, "opt-node-v20", "bin")
		if err := os.MkdirAll(customBin, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(base, 0o755)
		_ = os.Chmod(filepath.Dir(customBin), 0o755)
		_ = os.Chmod(customBin, 0o755)
		nodeBin := filepath.Join(customBin, "node")
		npmBin := filepath.Join(customBin, "npm")
		if err := os.WriteFile(nodeBin, []byte("#!/bin/sh\necho v20.custom.1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(npmBin, []byte("#!/bin/sh\necho \"npm-using:$(command -v node)\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		nodePath := customBin + ":/tmp:" + servicePath
		ag := &Agent{Sys: realSystem{}, Out: io.Discard}
		out, err := ag.probeRuntimeShell(
			&proto.AppSpec{Name: "web", User: "root"},
			nodePath,
			shellQuote(nodeBin)+" -v && 'npm' -v",
			[]string{nodeBin, "npm"},
			10*time.Second,
		)
		if err != nil {
			t.Fatalf("realSystem probeRuntimeShell failed with custom root-owned deps.node: %v (out=%q)", err, out)
		}
		if !strings.Contains(out, "v20.custom.1") || !strings.Contains(out, "npm-using:"+nodeBin) {
			t.Fatalf("probeRuntimeShell did not preserve custom node bin dir ahead of servicePath: out=%q", out)
		}
	}
}
