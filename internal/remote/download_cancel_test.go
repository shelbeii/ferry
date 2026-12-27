package remote

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pkg/sftp"
)

// 用虚拟时钟把本地回调停在取消点。此时另一请求仍能在原 SFTP 会话上完成。
func TestDownloadCancelSlowLocalProgress(t *testing.T) {
	for _, phase := range []string{"scan", "write"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := editMemoryClient(t, sftp.InMemHandler())
				writeEditFixture(t, c, "/file", "contents")
				writeEditFixture(t, c, "/other", "ok")
				s := c.sftp
				fc := c.Files()
				var interrupts atomic.Int32
				interrupt := fc.interrupt
				fc.interrupt = func(client *sftp.Client) {
					interrupts.Add(1)
					interrupt(client)
				}
				dir := t.TempDir()
				dst := filepath.Join(dir, "file")
				if err := os.WriteFile(dst, []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var triggered bool
				err := fc.DownloadTreeWithOverwrite(ctx, []string{"/file"}, dir, true, func(label string, done, total int64) {
					atScan := phase == "scan" && strings.Contains(label, "已发现 1 项")
					atWrite := phase == "write" && done > 0
					if triggered || (!atScan && !atWrite) {
						return
					}
					triggered = true
					cancel()
					time.Sleep(2 * transferCancelGrace)
					if _, err := s.Stat("/other"); err != nil {
						t.Errorf("本地回调期间会话 %p 被中断 %d 次，Stat 失败 %v", s, interrupts.Load(), err)
					}
				})
				if !triggered || !errors.Is(err, ErrCanceled) {
					t.Fatalf("未在 %s 取消 %v", phase, err)
				}
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
					t.Fatal(entries, err)
				}
				if data, err := os.ReadFile(dst); err != nil || string(data) != "original" {
					t.Fatal(string(data), err)
				}
				time.Sleep(2 * transferCancelGrace)
				if _, err := s.Stat("/other"); err != nil || interrupts.Load() != 0 {
					t.Fatalf("取消收尾后会话 %p 被中断 %d 次，Stat 结果 %v", s, interrupts.Load(), err)
				}
			})
		})
	}
}

// 取消发生在本地写盘中。Write 返回后，仍需给在途请求完整的排空时间。
type slowDownloadDisk struct{ cancel context.CancelFunc }

func (d slowDownloadDisk) Write(p []byte) (int, error) {
	d.cancel()
	time.Sleep(2 * transferCancelGrace)
	return len(p), nil
}

func TestDownloadCancelSlowDiskAndDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var aborted atomic.Bool
		fc := &FileClient{interrupt: func(*sftp.Client) { aborted.Store(true) }}
		watch := fc.newSFTPWatch(ctx, nil, transferCancelGrace)
		defer watch.stop()
		watch.begin()
		w := progressWriter{ctx: ctx, watch: watch, w: slowDownloadDisk{cancel}}
		if n, err := w.Write([]byte("ok")); n != 2 || !errors.Is(err, ErrCanceled) {
			t.Fatal(n, err)
		}
		time.Sleep(transferCancelGrace / 2)
		watch.end()
		// 旧等待的超时不能影响下一个等待阶段。
		watch.begin()
		time.Sleep(3 * transferCancelGrace / 4)
		watch.end()
		time.Sleep(2 * transferCancelGrace)
		if aborted.Load() {
			t.Fatal("本地写盘或已完成的等待触发了中断")
		}
	})
}

type stalledDownloadClose struct {
	io.ReaderAt
	release <-chan struct{}
	closing chan struct{}
}

func (r *stalledDownloadClose) Close() error {
	close(r.closing)
	<-r.release
	return nil
}

// WriteTo 的本地回调结束后，关闭远端句柄也可能一直收不到响应。
func TestDownloadCancelStalledClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handlers := sftp.InMemHandler()
		release, closing := make(chan struct{}), make(chan struct{})
		defer close(release)
		handlers.FileList = virtualStatHandler{base: handlers.FileList, path: "/file", size: 2}
		handlers.FileGet = customFileGet{base: handlers.FileGet, path: "/file", reader: func() io.ReaderAt {
			return &stalledDownloadClose{strings.NewReader("ok"), release, closing}
		}}
		c := editMemoryClient(t, handlers)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		dir := t.TempDir()
		var resumed time.Time
		_, err := c.Files().downloadFile(ctx, "/file", filepath.Join(dir, "file"), false, func(int64) {
			cancel()
			time.Sleep(2 * transferCancelGrace)
			resumed = time.Now()
		})
		if !errors.Is(err, ErrCanceled) {
			t.Fatalf("取消返回 %v", err)
		}
		select {
		case <-closing:
		default:
			t.Fatal("未进入远端关闭阶段")
		}
		if elapsed := time.Since(resumed); elapsed != transferCancelGrace {
			t.Fatalf("本地回调返回后等待远端关闭用了 %v，预期 %v", elapsed, transferCancelGrace)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatal(entries, err)
		}
	})
}

// 同一个提权管道上，第一项下载停在进度回调时，独立请求仍能完成。
func TestDownloadCancelPooledSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		remoteDir := t.TempDir()
		for _, name := range []string{"first", "other"} {
			if err := os.WriteFile(filepath.Join(remoteDir, name), []byte(name), 0600); err != nil {
				t.Fatal(err)
			}
		}
		p, _ := testPipeSFTP(t, remoteDir)
		fc, closePipe, err := FilesOverPipePooled(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		defer closePipe()
		dir, other := t.TempDir(), t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err = fc.DownloadTree(ctx, []string{"first"}, dir, func(_ string, done, total int64) {
			if done == 0 || ctx.Err() != nil {
				return
			}
			cancel()
			time.Sleep(2 * transferCancelGrace)
			if err := fc.DownloadTree(t.Context(), []string{"other"}, other, nil); err != nil {
				t.Error(err)
			}
		})
		if !errors.Is(err, ErrCanceled) || !fc.Alive() {
			t.Fatalf("取消结果 %v，管道存活 %t", err, fc.Alive())
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatal(entries, err)
		}
		if got, err := os.ReadFile(filepath.Join(other, "other")); err != nil || string(got) != "other" {
			t.Fatal(string(got), err)
		}
	})
}

func TestDownloadCancelReuseOverSSH(t *testing.T) {
	srv := startTestSFTPServer(t, 0, 0)
	_, sum := writeRandomFile(t, srv.dir, "payload", 3<<20)
	writeRandomFile(t, srv.dir, "parallel", 256<<10)
	c, err := srv.dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := c.sftpClientContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fc := c.Files()
	err = fc.DownloadTree(ctx, []string{"payload", "parallel"}, dir, func(_ string, done, total int64) {
		if done > 0 && done < total {
			cancel()
		}
	})
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("取消返回 %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if _, err := s.Stat("payload"); err != nil {
		t.Fatalf("原会话无法继续使用 %v", err)
	}
	if err := fc.DownloadTree(t.Context(), []string{"payload"}, dir, nil); err != nil {
		t.Fatal(err)
	}
	if next, err := c.sftpClientContext(t.Context()); err != nil || next != s {
		t.Fatalf("会话被替换 %p -> %p %v", s, next, err)
	}
	if got := fileSHA256(t, filepath.Join(dir, "payload")); got != sum {
		t.Fatalf("重试后文件摘要不一致 %s", got)
	}
}
