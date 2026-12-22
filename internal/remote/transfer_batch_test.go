package remote

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/sftp"
)

func TestBatchDownloadPlan(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	for _, name := range []string{"/one", "/two", "/three", "/one/pkg.log", "/two/pkg.log"} {
		if err := c.sftp.MkdirAll(name); err != nil {
			t.Fatal(err)
		}
	}
	sources := []string{"/one/a.txt", "/two/a.txt", "/three/a (2).txt", "/one/pkg.log", "/two/pkg.log"}
	for k, v := range map[string]string{sources[0]: "a", sources[1]: "b", sources[2]: "c", "/one/pkg.log/x": "1", "/two/pkg.log/x": "2", "/two/pkg.log/X": "3"} {
		writeEditFixture(t, c, k, v)
	}
	dir := t.TempDir()
	for _, name := range []string{"a (2).txt", "pkg.log (2)"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	download := func(opts DownloadOptions) ([]DownloadMapping, error) {
		return c.Files().DownloadTreeWithOptions(t.Context(), sources, dir, opts, nil)
	}
	var conflict *DownloadConflict
	if out, err := download(DownloadOptions{}); !errors.As(err, &conflict) || strings.Join(conflict.Names, "|") != "a (2).txt|pkg.log (2)" || out != nil {
		t.Fatalf("%+v %v", out, err)
	}
	if files, _ := os.ReadDir(dir); len(files) != 2 {
		t.Fatal("冲突时不应写入", files)
	}
	if _, err := download(DownloadOptions{Overwrite: true, SkipExisting: true}); err == nil {
		t.Fatal("互斥选项")
	}
	out, err := download(DownloadOptions{SkipExisting: true})
	if err != nil || len(out) != 5 || !out[1].Skipped || !out[1].Renamed || !out[4].Skipped || filepath.Base(out[2].Local) != "a (2) (2).txt" {
		t.Fatalf("%+v %v", out, err)
	}
	for k, v := range map[string]string{"a.txt": "a", "a (2).txt": "old", "a (2) (2).txt": "c", "pkg.log/x": "1", "pkg.log (2)": "old"} {
		if b, err := os.ReadFile(filepath.Join(dir, k)); err != nil || string(b) != v {
			t.Fatal(k, string(b), err)
		}
	}
	if _, err := download(DownloadOptions{Overwrite: true}); err == nil {
		t.Fatal("不能把同名文件覆盖成目录")
	}
	dir = t.TempDir()
	out, err = download(DownloadOptions{KeepPaths: true})
	if err != nil || len(out) != 6 {
		t.Fatalf("%+v %v", out, err)
	}
	for i, src := range sources {
		if out[i].Remote != src || out[i].Renamed || out[i].Local != filepath.Join(dir, filepath.FromSlash(src)) {
			t.Fatal(out)
		}
	}
	if !out[5].Renamed || !strings.Contains(out[5].Local, " (2)") {
		t.Fatal("嵌套大小写改名未报告", out)
	}
	if out, err = download(DownloadOptions{KeepPaths: true, SkipExisting: true}); err != nil || len(out) != 5 {
		t.Fatal(out, err)
	}
	for _, m := range out {
		if !m.Skipped {
			t.Fatal(m)
		}
	}
}

func TestNewDownloadCommitsOnce(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "target")
	incoming := []string{"one", "two"}
	start := make(chan struct{})
	result := make(chan error, len(incoming))
	for _, name := range incoming {
		tmp := filepath.Join(dir, name)
		if err := os.WriteFile(tmp, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			result <- commitNewDownload(tmp, dest)
		}()
	}
	close(start)
	success, conflict := 0, 0
	for range incoming {
		if err := <-result; err == nil {
			success++
		} else if errors.Is(err, os.ErrExist) {
			conflict++
		} else {
			t.Error(err)
		}
	}
	data, err := os.ReadFile(dest)
	if err != nil || success != 1 || conflict != 1 || (string(data) != "one" && string(data) != "two") {
		t.Fatalf("%d 成功，%d 冲突，实际内容 %q %v", success, conflict, data, err)
	}
}

func TestBatchUploadOverlappingRoots(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("same", []byte("input"), 0600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "same")
	if err := os.WriteFile(other, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.Files().UploadTree(t.Context(), []string{".", other}, "/dest", true, nil); err == nil || !strings.Contains(err.Error(), "同名") {
		t.Fatal(err)
	}
	if _, err := c.sftp.Stat("/dest"); err == nil {
		t.Fatal("冲突后创建了远程目录")
	}
}

func TestBatchUploadNameConflictBeforeWriting(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	for _, directory := range []bool{true, false} {
		var locals []string
		for range 2 {
			p := filepath.Join(t.TempDir(), "same")
			var err error
			if directory {
				err = os.Mkdir(p, 0700)
			} else {
				err = os.WriteFile(p, []byte("input"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			locals = append(locals, p)
		}
		for _, overwrite := range []bool{false, true} {
			if err := c.Files().UploadTree(t.Context(), locals, "/dest", overwrite, nil); err == nil || !strings.Contains(err.Error(), "同名") {
				t.Fatal(err)
			}
			if _, err := c.sftp.Stat("/dest"); err == nil {
				t.Fatal("冲突后创建了远程目录")
			}
		}
	}
}

func TestDownloadScanCompletionCancel(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	writeEditFixture(t, c, "/file", "data")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	var labels []string
	err := c.Files().DownloadTree(ctx, []string{"/file"}, dir, func(label string, done, total int64) {
		labels = append(labels, label)
		if label == "扫描完成，共 1 项" && done == 0 && total == 4 {
			cancel()
		}
	})
	if !errors.Is(err, ErrCanceled) || len(labels) != 3 {
		t.Fatal(err, labels)
	}
	if entries, _ := os.ReadDir(dir); len(entries) > 0 {
		t.Fatal(entries)
	}
}

func TestKeepDownloadPathsRefusesLinkParent(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	if err := c.sftp.MkdirAll("/sub"); err != nil {
		t.Fatal(err)
	}
	writeEditFixture(t, c, "/sub/file", "data")
	dir, other := t.TempDir(), t.TempDir()
	if err := os.Symlink(other, filepath.Join(dir, "sub")); err != nil {
		t.Skip(err)
	}
	if _, err := c.Files().DownloadTreeWithOptions(t.Context(), []string{"/sub/file"}, dir, DownloadOptions{KeepPaths: true, Overwrite: true}, nil); err == nil {
		t.Fatal("使用链接目录")
	}
	if files, _ := os.ReadDir(other); len(files) > 0 {
		t.Fatal(files)
	}
}
