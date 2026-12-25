package remote

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

func TestDownloadReviewNameCollisions(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	for _, p := range []string{"/one/tree", "/two/tree"} {
		if err := c.sftp.MkdirAll(p); err != nil {
			t.Fatal(err)
		}
	}
	for name, v := range map[string]string{"/one/a.txt": "one", "/two/a.txt": "two", "/two/A.txt": "three", "/one/tree/x": "X", "/two/tree/x": "Y"} {
		writeEditFixture(t, c, name, v)
	}
	dir := t.TempDir()
	inputs := []string{"/one/a.txt", "/two/a.txt", "/two/A.txt", "/one/tree", "/two/tree"}
	check := func() {
		for name, want := range map[string]string{"a.txt": "one", "a (2).txt": "two", "A (3).txt": "three", "tree/x": "X", "tree (2)/x": "Y"} {
			b, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || string(b) != want {
				t.Fatalf("%s=%q,%v", name, b, err)
			}
		}
	}
	if err := c.Files().DownloadTree(t.Context(), inputs, dir, nil); err != nil {
		t.Fatal(err)
	}
	check()
	if err := c.Files().DownloadTree(t.Context(), inputs, dir, nil); err == nil {
		t.Fatal("unexpected replacement")
	}
	if err := c.Files().DownloadTreeWithOverwrite(t.Context(), inputs, dir, true, nil); err != nil {
		t.Fatal(err)
	}
	check()
}
func TestDownloadReviewLateCreation(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	writeEditFixture(t, c, "/a", "incoming")
	dst := filepath.Join(t.TempDir(), "a")
	_, err := c.Files().downloadFile(context.Background(), "/a", dst, false, func(int64) {
		if err := os.WriteFile(dst, []byte("late"), 0600); err != nil {
			t.Fatal(err)
		}
	})
	b, e := os.ReadFile(dst)
	if err == nil || e != nil || string(b) != "late" {
		t.Fatalf("lost concurrent file %q: %v / %v", b, err, e)
	}
}

func TestReviewTreeStopDuringScan(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	if err := c.sftp.MkdirAll("/src/sub"); err != nil {
		t.Fatal(err)
	}
	writeEditFixture(t, c, "/src/sub/a", "data")
	for _, upload := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		local := t.TempDir()
		var labels []string
		progress := func(label string, done, total int64) {
			labels = append(labels, label)
			if len(labels) == 2 {
				cancel()
			}
		}
		var err error
		if upload {
			err = c.Files().UploadTree(ctx, []string{local}, "/new", false, progress)
		} else {
			err = c.Files().DownloadTree(ctx, []string{"/src"}, local, progress)
		}
		cancel()
		if err != ErrCanceled || len(labels) != 2 {
			t.Fatalf("%v %v", labels, err)
		}
		if _, err := c.sftp.Stat("/new"); err == nil {
			t.Fatal("remote directory created")
		}
		if list, err := os.ReadDir(local); err != nil || len(list) != 0 {
			t.Fatalf("local changes %v %v", list, err)
		}
	}
}

func TestReviewCancelBlockedRemoteTree(t *testing.T) {
	handlers := sftp.InMemHandler()
	waiting, release := make(chan struct{}), make(chan struct{})
	handlers.FileList = sizeListHandler{FileLister: handlers.FileList, onList: func() { close(waiting); <-release }}
	c := editMemoryClient(t, handlers)
	if err := c.sftp.Mkdir("/tree"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	defer close(release)
	dst := t.TempDir()
	done := make(chan error, 1)
	go func() { done <- c.Files().DownloadTree(ctx, []string{"/tree"}, dst, nil) }()
	select {
	case <-waiting:
	case <-time.After(2 * time.Second):
		t.Fatal("no list request")
	}
	cancel()
	select {
	case err := <-done:
		if err != ErrCanceled {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting on blocked directory")
	}
	if list, err := os.ReadDir(dst); err != nil || len(list) != 0 {
		t.Fatal("created after cancellation")
	}
}

type fakeFileInfo struct {
	name string
	size int64
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return f.size }
func (f fakeFileInfo) Mode() fs.FileMode  { return 0o644 }
func (f fakeFileInfo) ModTime() time.Time { return time.Unix(1700000000, 0) }
func (f fakeFileInfo) IsDir() bool        { return false }
func (f fakeFileInfo) Sys() any           { return nil }

type staticListerAt []os.FileInfo

func (l staticListerAt) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(dst, l[offset:])
	if int(offset)+n >= len(l) {
		return n, io.EOF
	}
	return n, nil
}

type virtualStatHandler struct {
	base sftp.FileLister
	path string
	size int64
}

func (h virtualStatHandler) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	if (r.Method == "Stat" || r.Method == "Lstat") && r.Filepath == h.path {
		return staticListerAt{fakeFileInfo{name: filepath.Base(h.path), size: h.size}}, nil
	}
	return h.base.Filelist(r)
}

type funcReaderAt func(p []byte, off int64) (int, error)

func (f funcReaderAt) ReadAt(p []byte, off int64) (int, error) { return f(p, off) }

type customFileGet struct {
	base   sftp.FileReader
	path   string
	reader func() io.ReaderAt
}

func (g customFileGet) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	if r.Filepath == g.path {
		return g.reader(), nil
	}
	return g.base.Fileread(r)
}

type funcWriterAt func(p []byte, off int64) (int, error)

func (f funcWriterAt) WriteAt(p []byte, off int64) (int, error) { return f(p, off) }

type customFilePut struct {
	base   sftp.FileWriter
	writer func(io.WriterAt) io.WriterAt
}

func (p customFilePut) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	w, err := p.base.Filewrite(r)
	if err != nil {
		return nil, err
	}
	return p.writer(w), nil
}

func TestDownloadCancelStopsImmediatelyWithoutDrainingWholeFile(t *testing.T) {
	const fileSize int64 = 32 << 20
	handlers := sftp.InMemHandler()
	var maxOffset atomic.Int64
	handlers.FileList = virtualStatHandler{base: handlers.FileList, path: "/big.bin", size: fileSize}
	handlers.FileGet = customFileGet{
		base: handlers.FileGet,
		path: "/big.bin",
		reader: func() io.ReaderAt {
			return funcReaderAt(func(p []byte, off int64) (int, error) {
				if off >= fileSize {
					return 0, io.EOF
				}
				// 模拟 8 MB 之后远端极慢：若取消时仍在下载整个文件，必触发超时。
				if off >= 8<<20 {
					time.Sleep(100 * time.Millisecond)
				}
				rem := fileSize - off
				n := len(p)
				if int64(n) > rem {
					n = int(rem)
				}
				for i := 0; i < n; i++ {
					p[i] = 'a'
				}
				end := off + int64(n)
				for {
					cur := maxOffset.Load()
					if end <= cur || maxOffset.CompareAndSwap(cur, end) {
						break
					}
				}
				if end >= fileSize {
					return n, io.EOF
				}
				return n, nil
			})
		},
	}
	c := editMemoryClient(t, handlers)
	writeEditFixture(t, c, "/other.txt", "ok")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dstDir := t.TempDir()
	dst := filepath.Join(dstDir, "big.bin")

	var cancelOnce sync.Once
	start := time.Now()
	_, err := c.Files().downloadFile(ctx, "/big.bin", dst, false, func(done int64) {
		if done > 0 {
			cancelOnce.Do(cancel)
		}
	})
	elapsed := time.Since(start)
	if err != ErrCanceled {
		t.Fatalf("期望返回 ErrCanceled，实际：%v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("取消下载耗时过长（%v），疑似未立即中止 WriteTo", elapsed)
	}
	if got := maxOffset.Load(); got >= 8<<20 {
		t.Fatalf("取消后仍继续读取到 %d 字节（期望远小于 8 MiB）", got)
	}
	if list, err := os.ReadDir(dstDir); err != nil || len(list) != 0 {
		t.Fatalf("取消后不应残留目标文件或 .part 临时文件：%v, %v", list, err)
	}
	// 快速优雅退出不应误拆共用 SFTP 会话
	if _, err := c.sftp.Stat("/other.txt"); err != nil {
		t.Fatalf("正常速率取消下载后共用 SFTP 会话应保持可用：%v", err)
	}
}

func TestDownloadCancelInterruptsStalledRemoteWithinGrace(t *testing.T) {
	oldGrace := transferCancelGrace
	transferCancelGrace = 120 * time.Millisecond
	t.Cleanup(func() { transferCancelGrace = oldGrace })

	const fileSize int64 = 16 << 20
	handlers := sftp.InMemHandler()
	stalled, release := make(chan struct{}), make(chan struct{})
	var stallOnce sync.Once
	handlers.FileList = virtualStatHandler{base: handlers.FileList, path: "/stall.bin", size: fileSize}
	handlers.FileGet = customFileGet{
		base: handlers.FileGet,
		path: "/stall.bin",
		reader: func() io.ReaderAt {
			return funcReaderAt(func(p []byte, off int64) (int, error) {
				if off == 0 {
					for i := range p {
						p[i] = 'x'
					}
					return len(p), nil
				}
				stallOnce.Do(func() { close(stalled) })
				<-release
				return 0, io.EOF
			})
		},
	}
	c := editMemoryClient(t, handlers)
	defer close(release)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dstDir := t.TempDir()
	dst := filepath.Join(dstDir, "stall.bin")

	done := make(chan error, 1)
	go func() {
		_, err := c.Files().downloadFile(ctx, "/stall.bin", dst, false, nil)
		done <- err
	}()
	select {
	case <-stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("未进入阻塞读阶段")
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != ErrCanceled {
			t.Fatalf("期望返回 ErrCanceled，实际：%v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("阻塞链路取消耗时过长：%v", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("远端阻塞时取消下载未在宽限期内退出")
	}
	if list, err := os.ReadDir(dstDir); err != nil || len(list) != 0 {
		t.Fatalf("阻塞取消后不应残留文件：%v, %v", list, err)
	}
}

func TestUploadTreeCancelInterruptsStalledRemoteWithinGrace(t *testing.T) {
	oldGrace := transferCancelGrace
	transferCancelGrace = 120 * time.Millisecond
	t.Cleanup(func() { transferCancelGrace = oldGrace })

	handlers := sftp.InMemHandler()
	stalled, release := make(chan struct{}), make(chan struct{})
	var stallOnce sync.Once
	handlers.FilePut = customFilePut{
		base: handlers.FilePut,
		writer: func(base io.WriterAt) io.WriterAt {
			return funcWriterAt(func(p []byte, off int64) (int, error) {
				stallOnce.Do(func() { close(stalled) })
				<-release
				return base.WriteAt(p, off)
			})
		},
	}
	c := editMemoryClient(t, handlers)
	defer close(release)

	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "payload.bin")
	if err := os.WriteFile(srcFile, make([]byte, 256<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- c.Files().UploadTree(ctx, []string{srcFile}, "/", true, nil)
	}()
	select {
	case <-stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("未进入阻塞写阶段")
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != ErrCanceled {
			t.Fatalf("期望返回 ErrCanceled，实际：%v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("上传阻塞链路取消耗时过长：%v", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("远端阻塞时取消上传未在宽限期内退出")
	}
}
