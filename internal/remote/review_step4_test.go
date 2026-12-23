package remote

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/pkg/sftp"
)

func TestExistsRemoteHonorsContextCancel(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Files().ExistsRemote(ctx, []string{"/a", "/b"}); err != ErrCanceled {
		t.Fatalf("expected ErrCanceled on canceled ExistsRemote, got: %v", err)
	}
}

func TestDownloadKeepPathsOverlapAndAncestorRename(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	for _, d := range []string{"/srv/a", "/srv/App", "/srv/app"} {
		if err := c.sftp.MkdirAll(d); err != nil {
			t.Fatal(err)
		}
	}
	writeEditFixture(t, c, "/srv/a/b.txt", "inside-a")
	writeEditFixture(t, c, "/srv/App/one.txt", "upper")
	writeEditFixture(t, c, "/srv/app/two.txt", "lower")

	// 1. KeepPaths 下同时选中子文件与父目录（子文件在前、父目录在后），不得冲突或重名覆写
	dir := t.TempDir()
	maps, err := c.Files().DownloadTreeWithOptions(t.Context(), []string{"/srv/a/b.txt", "/srv/a"}, dir, DownloadOptions{KeepPaths: true}, nil)
	if err != nil {
		t.Fatalf("overlapping KeepPaths failed: %v", err)
	}
	if len(maps) != 1 || maps[0].Remote != "/srv/a" {
		t.Fatalf("expected single parent dir mapping covering child, got %+v", maps)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "srv", "a", "b.txt")); err != nil || string(got) != "inside-a" {
		t.Fatalf("expected child file downloaded once: got=%q err=%v", got, err)
	}

	// 2. KeepPaths 下父目录大小写冲突改名时，子文件映射必须标记 Renamed=true
	dir2 := t.TempDir()
	maps2, err := c.Files().DownloadTreeWithOptions(t.Context(), []string{"/srv/App/one.txt", "/srv/app/two.txt"}, dir2, DownloadOptions{KeepPaths: true}, nil)
	if err != nil {
		t.Fatalf("ancestor case-collision download failed: %v", err)
	}
	if len(maps2) != 2 || maps2[0].Renamed || !maps2[1].Renamed {
		t.Fatalf("expected second mapping to report Renamed=true due to ancestor rename: %+v", maps2)
	}
}

func TestDownloadRootSymlinkDirViaRealSFTP(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Windows 创建目录符号链接通常需要管理员或开发者模式；尝试创建，若权限受限则跳过。
		probe := t.TempDir()
		if err := os.Symlink(probe, filepath.Join(t.TempDir(), "link")); err != nil {
			t.Skipf("当前环境无法创建符号链接：%v", err)
		}
	}
	remoteDir := t.TempDir()
	realSub := filepath.Join(remoteDir, "real-sub")
	if err := os.MkdirAll(realSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realSub, "data.txt"), []byte("from-symlink-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 嵌套目录软链成环：内层必须跳过不死循环
	if err := os.Symlink(realSub, filepath.Join(realSub, "loop")); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(remoteDir, "link-dir")
	if err := os.Symlink(realSub, linkDir); err != nil {
		t.Fatal(err)
	}
	p, _ := testPipeSFTP(t, remoteDir)
	fc, closeFn, err := FilesOverPipePooled(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	localDir := t.TempDir()
	maps, err := fc.DownloadTreeWithOptions(t.Context(), []string{"link-dir"}, localDir, DownloadOptions{}, nil)
	if err != nil {
		t.Fatalf("root symlink dir download failed: %v", err)
	}
	if len(maps) != 1 || maps[0].Local != filepath.Join(localDir, "link-dir") {
		t.Fatalf("unexpected mappings: %+v", maps)
	}
	if got, err := os.ReadFile(filepath.Join(localDir, "link-dir", "data.txt")); err != nil || string(got) != "from-symlink-dir" {
		t.Fatalf("expected file inside root symlink dir to be downloaded: got=%q err=%v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(localDir, "link-dir", "loop")); !os.IsNotExist(err) {
		t.Fatalf("inner symlink directory loop must be skipped: %v", err)
	}

	// 1. 失效根软链必须明确失败
	brokenLink := filepath.Join(remoteDir, "broken-link")
	if err := os.Symlink(filepath.Join(remoteDir, "does-not-exist"), brokenLink); err != nil {
		t.Fatal(err)
	}
	if _, err := fc.DownloadTreeWithOptions(t.Context(), []string{"broken-link"}, t.TempDir(), DownloadOptions{}, nil); err == nil {
		t.Fatal("broken root symlink must fail")
	}

	// 2. 指向普通文件的根软链必须按普通文件下载内容
	fileLink := filepath.Join(remoteDir, "file-link.txt")
	if err := os.Symlink(filepath.Join(realSub, "data.txt"), fileLink); err != nil {
		t.Fatal(err)
	}
	fileOut := t.TempDir()
	fmaps, err := fc.DownloadTreeWithOptions(t.Context(), []string{"file-link.txt"}, fileOut, DownloadOptions{}, nil)
	if err != nil || len(fmaps) != 1 || fmaps[0].Local != filepath.Join(fileOut, "file-link.txt") {
		t.Fatalf("root symlink to regular file failed: maps=%+v err=%v", fmaps, err)
	}
	if got, err := os.ReadFile(filepath.Join(fileOut, "file-link.txt")); err != nil || string(got) != "from-symlink-dir" {
		t.Fatalf("unexpected file-link content: got=%q err=%v", got, err)
	}

	// 3. KeepPaths: true 配合根软链目录保留软链路径而非解引用后的真实目录名（KeepPaths 要求 POSIX 绝对路径）
	absLink := filepath.ToSlash(filepath.Join(remoteDir, "link-dir"))
	if path.IsAbs(absLink) {
		keepOut := t.TempDir()
		kmaps, err := fc.DownloadTreeWithOptions(t.Context(), []string{absLink}, keepOut, DownloadOptions{KeepPaths: true}, nil)
		if err != nil || len(kmaps) != 1 || kmaps[0].Remote != absLink {
			t.Fatalf("KeepPaths root symlink dir failed: maps=%+v err=%v", kmaps, err)
		}
		if got, err := os.ReadFile(filepath.Join(keepOut, filepath.FromSlash(absLink), "data.txt")); err != nil || string(got) != "from-symlink-dir" {
			t.Fatalf("KeepPaths symlink content missing: got=%q err=%v", got, err)
		}
	}

	// 4. 软链目录下大小写冲突文件：DownloadMapping.Remote 必须保留软链前缀（而非 realSub）
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(realSub, "Dup.txt"), []byte("U"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realSub, "dup.txt"), []byte("L"), 0o600); err != nil {
			t.Fatal(err)
		}
		caseOut := t.TempDir()
		cmaps, err := fc.DownloadTreeWithOptions(t.Context(), []string{"link-dir"}, caseOut, DownloadOptions{}, nil)
		if err != nil {
			t.Fatalf("case-collision under symlink dir failed: %v", err)
		}
		for _, m := range cmaps {
			if m.Renamed && filepath.ToSlash(m.Remote) != "link-dir/dup.txt" && filepath.ToSlash(m.Remote) != "link-dir/Dup.txt" {
				t.Fatalf("case-collision mapping under symlink dir leaked real path: %+v", m)
			}
		}

		// 5. 多跳目录软链（chain -> rel-link -> real-sub）、目录内文件软链、空软链目录与自循环根软链
		if err := os.Symlink("data.txt", filepath.Join(realSub, "inner-file-link.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real-sub", filepath.Join(remoteDir, "rel-link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("rel-link", filepath.Join(remoteDir, "chain-link")); err != nil {
			t.Fatal(err)
		}
		chainOut := t.TempDir()
		if _, err := fc.DownloadTreeWithOptions(t.Context(), []string{"chain-link"}, chainOut, DownloadOptions{}, nil); err != nil {
			t.Fatalf("multi-hop symlink dir download failed: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(chainOut, "chain-link", "inner-file-link.txt")); err != nil || string(got) != "from-symlink-dir" {
			t.Fatalf("nested file symlink inside multi-hop symlink dir missing: got=%q err=%v", got, err)
		}
		if _, err := os.Lstat(filepath.Join(chainOut, "chain-link", "loop")); !os.IsNotExist(err) {
			t.Fatalf("loop inside multi-hop symlink dir must be skipped: %v", err)
		}

		emptyReal := filepath.Join(remoteDir, "empty-real")
		if err := os.MkdirAll(emptyReal, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(emptyReal, filepath.Join(remoteDir, "empty-link")); err != nil {
			t.Fatal(err)
		}
		emptyOut := t.TempDir()
		if _, err := fc.DownloadTreeWithOptions(t.Context(), []string{"empty-link"}, emptyOut, DownloadOptions{}, nil); err != nil {
			t.Fatalf("empty symlink dir download failed: %v", err)
		}
		if st, err := os.Lstat(filepath.Join(emptyOut, "empty-link")); err != nil || !st.IsDir() {
			t.Fatalf("empty symlink dir must be created locally as directory: st=%v err=%v", st, err)
		}

		if err := os.Symlink("self-loop", filepath.Join(remoteDir, "self-loop")); err != nil {
			t.Fatal(err)
		}
		if _, err := fc.DownloadTreeWithOptions(t.Context(), []string{"self-loop"}, t.TempDir(), DownloadOptions{}, nil); err == nil {
			t.Fatal("self-referencing root symlink loop must fail")
		}
	}
}

func TestDownloadKeepPathsPreservesSelectionOrder(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	if err := c.sftp.MkdirAll("/srv/deep/sub"); err != nil {
		t.Fatal(err)
	}
	writeEditFixture(t, c, "/srv/deep/sub/z.txt", "deep")
	writeEditFixture(t, c, "/srv/a.txt", "shallow")

	dir := t.TempDir()
	maps, err := c.Files().DownloadTreeWithOptions(t.Context(), []string{"/srv/deep/sub/z.txt", "/srv/a.txt"}, dir, DownloadOptions{KeepPaths: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(maps) != 2 || maps[0].Remote != "/srv/deep/sub/z.txt" || maps[1].Remote != "/srv/a.txt" {
		t.Fatalf("KeepPaths 不得重排无祖先关系的路径顺序：%#v", maps)
	}
}

func TestDownloadKeepPathsSkipExistingOverlapNoSpuriousRename(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	if err := c.sftp.MkdirAll("/srv/a"); err != nil {
		t.Fatal(err)
	}
	writeEditFixture(t, c, "/srv/a/b.txt", "remote-b")

	dir := t.TempDir()
	// 本机已存在 dir/srv/a
	if err := os.MkdirAll(filepath.Join(dir, "srv", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	maps, err := c.Files().DownloadTreeWithOptions(t.Context(), []string{"/srv/a/b.txt", "/srv/a"}, dir, DownloadOptions{KeepPaths: true, SkipExisting: true}, nil)
	if err != nil {
		t.Fatalf("KeepPaths + SkipExisting overlap failed: %v", err)
	}
	if len(maps) != 1 || maps[0].Remote != "/srv/a" || !maps[0].Skipped {
		t.Fatalf("expected only /srv/a skipped, got %+v", maps)
	}
	if _, err := os.Lstat(filepath.Join(dir, "srv", "a (2)")); !os.IsNotExist(err) {
		t.Fatalf("spurious sibling dir a (2) must not be created: %v", err)
	}
}

func TestCheckUploadNamesRejectsParentAndRootPaths(t *testing.T) {
	for _, bad := range []string{"", "   ", "..", "../", "../..", "/"} {
		if err := CheckUploadNames([]string{bad}); err == nil {
			t.Fatalf("expected CheckUploadNames to reject %q", bad)
		}
	}
	if runtime.GOOS == "windows" {
		if err := CheckUploadNames([]string{`C:\`}); err == nil {
			t.Fatal(`expected CheckUploadNames to reject C:\ on Windows`)
		}
	}
}
