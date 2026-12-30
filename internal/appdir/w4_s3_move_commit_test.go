package appdir

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestB162MoveWithCommitPreservesSourceWhenCommitFails(t *testing.T) {
	home := sandbox(t)
	from := filepath.Join(home, "from")
	to := filepath.Join(home, "to")
	if err := os.MkdirAll(filepath.Join(from, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(from, "projects", "demo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(to, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "settings.json"), []byte(`{"active":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "keys", "id_ed25519"), []byte("PRIVATE-KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "projects", "demo", "local.json"), []byte(`{"vars":{"x":"1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "known_hosts"), []byte("h2 ssh-ed25519 BBBB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 目标目录原有 known_hosts：失败回滚时绝不能误删目标原有文件
	if err := os.WriteFile(filepath.Join(to, "known_hosts"), []byte("h1 ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	commitErr := errors.New("simulated SetLocation failure")
	err := MoveWithCommit(from, to, func() error {
		// commit 触发时源数据必须仍完整存在（尚未删除）
		if b, rerr := os.ReadFile(filepath.Join(from, "settings.json")); rerr != nil || string(b) != `{"active":true}` {
			t.Errorf("commit 执行前源文件不应被删除：err=%v got=%q", rerr, string(b))
		}
		return commitErr
	})
	if err == nil || !errors.Is(err, commitErr) {
		t.Fatalf("应返回包装后的 commit 错误，实际：%v", err)
	}

	// commit 失败后，源目录全部文件必须完好无损
	for rel, want := range map[string]string{
		"settings.json":            `{"active":true}`,
		"keys/id_ed25519":          "PRIVATE-KEY",
		"projects/demo/local.json": `{"vars":{"x":"1"}}`,
		"known_hosts":              "h2 ssh-ed25519 BBBB\n",
	} {
		got, rerr := os.ReadFile(filepath.Join(from, filepath.FromSlash(rel)))
		if rerr != nil || string(got) != want {
			t.Fatalf("commit 失败后源文件 %s 不得丢失：err=%v got=%q", rel, rerr, string(got))
		}
	}
	// 本次新建到目标的副本应已回滚，避免二次重试被自身残余触发冲突
	for _, rel := range []string{"settings.json", "keys/id_ed25519", "projects/demo/local.json"} {
		if _, statErr := os.Stat(filepath.Join(to, filepath.FromSlash(rel))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("commit 失败后目标新建副本 %s 应已回滚，statErr=%v", rel, statErr)
		}
	}
	// 目标原有 known_hosts 必须保留
	if got, rerr := os.ReadFile(filepath.Join(to, "known_hosts")); rerr != nil || !strings.Contains(string(got), "h1 ssh-ed25519 AAAA") {
		t.Fatalf("目标原有 known_hosts 不应被回滚删除：err=%v got=%q", rerr, string(got))
	}

	// 修复 commit 条件后立即重试必须顺利成功并清理源目录
	if err := MoveWithCommit(from, to, func() error { return nil }); err != nil {
		t.Fatalf("commit 恢复后重试迁移应成功：%v", err)
	}
	if got, rerr := os.ReadFile(filepath.Join(to, "keys", "id_ed25519")); rerr != nil || string(got) != "PRIVATE-KEY" {
		t.Fatalf("重试迁移后目标私钥不符：err=%v got=%q", rerr, string(got))
	}
	if _, statErr := os.Stat(filepath.Join(from, "settings.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("迁移提交成功后源文件应被清理：%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(from, "keys")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("迁移提交成功后已清空的源子目录应被移除：%v", statErr)
	}
}

func TestB162MoveWithCommitDoesNotDeleteUncopiedConcurrentFile(t *testing.T) {
	home := sandbox(t)
	from := filepath.Join(home, "from")
	to := filepath.Join(home, "to")
	if err := os.MkdirAll(from, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "settings.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	concurrent := filepath.Join(from, "concurrent-new.json")
	err := MoveWithCommit(from, to, func() error {
		// 模拟复制结束后、清理源目录前并发新写入的文件：未确认复制，绝不能删除
		return os.WriteFile(concurrent, []byte(`{"fresh":true}`), 0o600)
	})
	if err != nil {
		t.Fatalf("MoveWithCommit 失败：%v", err)
	}
	if got, rerr := os.ReadFile(concurrent); rerr != nil || string(got) != `{"fresh":true}` {
		t.Fatalf("未确认复制的并发新文件不得被删除：err=%v got=%q", rerr, string(got))
	}
	if got, rerr := os.ReadFile(filepath.Join(to, "settings.json")); rerr != nil || string(got) != `{"ok":true}` {
		t.Fatalf("已复制文件应存在于目标：%v %q", rerr, string(got))
	}
}

func TestB162MoveWithCommitSamePathAndSymlinkPreservesSource(t *testing.T) {
	home := sandbox(t)
	from := filepath.Join(home, "real")
	if err := os.MkdirAll(from, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(from, "settings.json")
	if err := os.WriteFile(marker, []byte(`{"keep":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	committed := false
	if err := MoveWithCommit(from, from, func() error { committed = true; return nil }); err != nil {
		t.Fatalf("同目录 MoveWithCommit 失败：%v", err)
	}
	if !committed {
		t.Fatal("同目录 MoveWithCommit 仍应执行 commit")
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != `{"keep":1}` {
		t.Fatalf("同目录 MoveWithCommit 不得删源：err=%v got=%q", err, string(b))
	}

	if runtime.GOOS == "windows" {
		probe := t.TempDir()
		if err := os.Symlink(probe, filepath.Join(t.TempDir(), "probe")); err != nil {
			return
		}
	}
	alias := filepath.Join(home, "alias")
	if err := os.Symlink(from, alias); err != nil {
		t.Fatal(err)
	}
	committed = false
	if err := MoveWithCommit(from, alias, func() error { committed = true; return nil }); err != nil {
		t.Fatalf("软链同目录 MoveWithCommit 失败：%v", err)
	}
	if !committed {
		t.Fatal("软链同目录 MoveWithCommit 仍应执行 commit")
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != `{"keep":1}` {
		t.Fatalf("软链同目录 MoveWithCommit 不得删源：err=%v got=%q", err, string(b))
	}
}
