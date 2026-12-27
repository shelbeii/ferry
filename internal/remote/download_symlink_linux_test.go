package remote

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDownloadSelectedNestedDirectorySymlink(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "p")
	link := filepath.Join(parent, "alias")
	other := t.TempDir()
	os.Mkdir(parent, 0755)
	os.WriteFile(filepath.Join(other, "data"), []byte("picked"), 0600)
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	p, _ := testPipeSFTP(t, root)
	fc, closeFn, err := FilesOverPipePooled(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	for _, r := range [][]string{{link}, {link, parent}, {parent, link}, {filepath.Join(link, "data"), parent}} {
		dir := t.TempDir()
		m, e := fc.DownloadTreeWithOptions(t.Context(), r, dir, DownloadOptions{KeepPaths: true}, nil)
		b, er := os.ReadFile(filepath.Join(dir, link, "data"))
		t.Log(r, m, e, string(b), er)
		if e != nil || er != nil || string(b) != "picked" {
			t.Error("成功结果漏掉显式选中的数据")
		}
	}
}
