package flock

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestLockContextCancelsWhileWaiting(t *testing.T) {
	p := filepath.Join(t.TempDir(), "build.lock")
	unlock, err := Lock(p, time.Second, nil)
	if err != nil {
		t.Fatalf("首次加锁失败：%v", err)
	}
	defer unlock()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(120 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err = LockContext(ctx, p, 10*time.Second, nil)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消等待锁应返回 context.Canceled，实际：%v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("LockContext 取消响应过慢：%v", elapsed)
	}
}
