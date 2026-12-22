package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewDownloadDirConcurrent(t *testing.T) {
	base := filepath.Join(t.TempDir(), "downloads")
	type result struct {
		dir string
		err error
	}
	done := make(chan result, 12)
	for range cap(done) {
		go func() {
			dir, err := NewDownloadDir(base)
			done <- result{dir, err}
		}()
	}
	seen := make(map[string]bool)
	for range cap(done) {
		r := <-done
		st, err := os.Stat(r.dir)
		if r.err != nil || seen[r.dir] || filepath.Dir(r.dir) != base || err != nil || !st.IsDir() {
			t.Errorf("下载目录未独立创建 %q %v %v", r.dir, r.err, err)
		}
		seen[r.dir] = true
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewDownloadDir(file); err == nil {
		t.Fatal("错误地接受了普通文件")
	}
}

func TestUploadConflictBeforeConnect(t *testing.T) {
	for _, overwrite := range []bool{true, false} {
		err := (&Engine{}).Upload("unused", []string{"a/file", "b/file"}, "/dest", overwrite)
		if err == nil || !strings.Contains(err.Error(), "同名") {
			t.Fatal(err)
		}
	}
}
