// Package flock 本机跨进程文件锁（构建锁）。进程退出时操作系统自动释放。
package flock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ErrTimeout 等锁超时。
var ErrTimeout = errors.New("等待锁超时")

// Lock 加排他锁。拿不到时先调用一次 onWait，再每 500ms 重试，最多等 wait。
func Lock(path string, wait time.Duration, onWait func()) (func(), error) {
	return LockContext(context.Background(), path, wait, onWait)
}

// LockContext 同 Lock，等锁期间支持 ctx 取消。
func LockContext(ctx context.Context, path string, wait time.Duration, onWait func()) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	notified := false
	backoff := 20 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, err
		}
		ok, err := tryLock(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		if ok {
			return func() { unlock(f); f.Close() }, nil
		}
		if !time.Now().Before(deadline) {
			f.Close()
			return nil, ErrTimeout
		}
		if !notified && onWait != nil {
			onWait()
			notified = true
		}
		remain := time.Until(deadline)
		if remain > 0 {
			timer := time.NewTimer(min(backoff, remain))
			select {
			case <-ctx.Done():
				timer.Stop()
				f.Close()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		if backoff < 500*time.Millisecond {
			backoff = min(backoff*2, 500*time.Millisecond)
		}
	}
}
