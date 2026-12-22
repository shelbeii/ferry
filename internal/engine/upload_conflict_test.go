package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUploadRejectsDotDuplicateBeforeConnect(t *testing.T) {
	wd := t.TempDir()
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(wd, "same.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherSame := filepath.Join(other, "same.txt")
	if err := os.WriteFile(otherSame, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(wd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// Engine 无 File/连接；必须在建连前就被同名冲突校验拦截（即使 overwrite=true）。
	e := &Engine{Rep: &logRep{}}
	for _, overwrite := range []bool{false, true} {
		err := e.Upload("prod", []string{".", otherSame}, "/srv/out", overwrite)
		if err == nil || !strings.Contains(err.Error(), "多个同名项") {
			t.Fatalf("overwrite=%v 未在建连前拦截展开同名冲突：%v", overwrite, err)
		}
	}
}

func TestUploadQueueClampsStreamsAndWindow(t *testing.T) {
	q := newUploadQueue()
	for _, streams := range []int{-5, 0, multiUploadStreamCap + 10} {
		called := false
		err := q.run(context.Background(), streams, false, func() error {
			called = true
			return nil
		})
		if err != nil || !called {
			t.Fatalf("streams=%d 未正常钳制执行：called=%v err=%v", streams, called, err)
		}
	}
}
