package nginxrt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/flock"
)

func writeFakeNginxELF(t *testing.T, dir, name string, payload []byte) (string, string) {
	t.Helper()
	elf := append([]byte("\x7fELF"), payload...)
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, elf, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(elf)
	return p, hex.EncodeToString(sum[:])
}

// R27 (B170): saveMeta 原子落盘 + Download/Import/Remove 目录级进程内互斥与跨进程 flock 并发回归测试。
func TestR27ConcurrentImportSaveMetaAndDownload(t *testing.T) {
	t.Run("concurrent-import-and-saveMeta", func(t *testing.T) {
		srcDir := t.TempDir()
		cacheDir := t.TempDir()

		bin1, sha1Expected := writeFakeNginxELF(t, srcDir, "nginx-1.30.5-x86_64-linux", []byte("nginx-1.30.5-binary-payload"))
		bin2, sha2Expected := writeFakeNginxELF(t, srcDir, "nginx-1.28.2-x86_64-linux", []byte("nginx-1.28.2-binary-payload"))

		const workers = 12
		var wg sync.WaitGroup
		errCh := make(chan error, workers*2)
		start := make(chan struct{})

		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				src := bin1
				if idx%3 == 0 {
					src = bin2
				}
				m, err := Import(src, cacheDir, "", "")
				if err != nil {
					errCh <- fmt.Errorf("worker %d Import: %w", idx, err)
					return
				}
				// 同时验证并发直接 saveMeta 原子写不损坏 JSON
				if err := saveMeta(cacheDir, m); err != nil {
					errCh <- fmt.Errorf("worker %d saveMeta: %w", idx, err)
				}
			}(i)
		}

		// 并发读取 List / Find，确保绝不读到半写入的元数据
		stopRead := make(chan struct{})
		var readerWG sync.WaitGroup
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopRead:
					return
				default:
					for _, m := range List(cacheDir) {
						if m.ID == "" || m.SHA256 == "" || m.Version == "" {
							errCh <- fmt.Errorf("observed partial meta: %+v", m)
							return
						}
					}
					_ = Find(cacheDir, "1.30", "x86_64")
				}
			}
		}()

		close(start)
		wg.Wait()
		close(stopRead)
		readerWG.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatal(err)
		}

		list := List(cacheDir)
		if len(list) != 2 {
			t.Fatalf("期望缓存 2 个版本，实际 %d：%+v", len(list), list)
		}
		if list[0].Version != "1.30.5" || list[0].SHA256 != sha1Expected {
			t.Fatalf("1.30.5 元数据异常：%+v", list[0])
		}
		if list[1].Version != "1.28.2" || list[1].SHA256 != sha2Expected {
			t.Fatalf("1.28.2 元数据异常：%+v", list[1])
		}

		// 确认元数据 JSON 可完整解析，且无残留临时文件
		ents, err := os.ReadDir(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range ents {
			name := ent.Name()
			if strings.HasPrefix(name, ".import-") || strings.Contains(name, ".tmp") {
				t.Fatalf("不应残留临时文件：%s", name)
			}
			if strings.HasSuffix(name, ".json") {
				b, rerr := os.ReadFile(filepath.Join(cacheDir, name))
				if rerr != nil {
					t.Fatal(rerr)
				}
				var m Meta
				if uerr := json.Unmarshal(b, &m); uerr != nil {
					t.Fatalf("元数据 %s JSON 损坏：%v", name, uerr)
				}
			}
		}
	})

	t.Run("concurrent-download-same-dir", func(t *testing.T) {
		elf := append([]byte("\x7fELF"), []byte("concurrent-download-nginx-binary")...)
		sum := sha256.Sum256(elf)
		shaHex := hex.EncodeToString(sum[:])

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/index.json" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"contents": []Entry{{
						Name: "nginx", Version: "1.30.5", Arch: "x86_64", OS: "linux",
						Filename: "nginx-1.30.5-x86_64-linux", Size: int64(len(elf)), Checksum: "sha256:" + shaHex,
					}},
				})
				return
			}
			_, _ = w.Write(elf)
		}))
		defer srv.Close()

		cacheDir := t.TempDir()
		const workers = 8
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		start := make(chan struct{})
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				m, err := Download(context.Background(), srv.URL, "1.30", "x86_64", cacheDir, nil)
				if err != nil {
					errCh <- fmt.Errorf("download worker %d: %w", idx, err)
					return
				}
				if m.SHA256 != shaHex {
					errCh <- fmt.Errorf("download worker %d sha mismatch: %s", idx, m.SHA256)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		got := Find(cacheDir, "1.30", "x86_64")
		if got == nil || got.SHA256 != shaHex {
			t.Fatalf("Find 结果异常：%+v", got)
		}
		ents, err := os.ReadDir(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range ents {
			if strings.HasPrefix(ent.Name(), ".download-") || strings.Contains(ent.Name(), ".tmp") {
				t.Fatalf("并发下载后不应残留临时文件：%s", ent.Name())
			}
		}
	})

	t.Run("cross-process-flock-serializes-import", func(t *testing.T) {
		srcDir := t.TempDir()
		cacheDir := t.TempDir()
		bin, _ := writeFakeNginxELF(t, srcDir, "nginx-1.30.5-x86_64-linux", []byte("flock-test"))

		// 模拟外部进程持有 .nginxrt.lock：Import 必须等待外部锁释放后才能完成提交
		unlockExt, err := flock.Lock(filepath.Join(cacheDir, ".nginxrt.lock"), time.Second, nil)
		if err != nil {
			t.Fatal(err)
		}
		var done atomic.Bool
		errCh := make(chan error, 1)
		go func() {
			_, ierr := Import(bin, cacheDir, "", "")
			done.Store(true)
			errCh <- ierr
		}()

		time.Sleep(120 * time.Millisecond)
		if done.Load() {
			unlockExt()
			t.Fatal("外部进程持有 .nginxrt.lock 时 Import 不应提前完成写入")
		}
		unlockExt()

		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("释放外部锁后 Import 应成功：%v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("释放外部锁后 Import 等待超时")
		}
	})

	t.Run("remove-nonexistent-dir-does-not-create-dir-and-removes-cleanly", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		if err := Remove(missing, "nginx-1.30.5-x86_64"); err == nil {
			t.Fatal("不存在的目录 Remove 应报错")
		}
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatalf("Remove 不应为不存在的缓存目录建目录：err=%v", err)
		}

		srcDir := t.TempDir()
		cacheDir := t.TempDir()
		bin, _ := writeFakeNginxELF(t, srcDir, "nginx-1.30.5-x86_64-linux", []byte("remove-test"))
		m, err := Import(bin, cacheDir, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := Remove(cacheDir, m.ID); err != nil {
			t.Fatalf("Remove 失败：%v", err)
		}
		if len(List(cacheDir)) != 0 {
			t.Fatal("Remove 后 List 应为空")
		}
		if _, err := os.Stat(filepath.Join(cacheDir, m.File)); !os.IsNotExist(err) {
			t.Fatalf("Remove 后二进制文件应已删除：err=%v", err)
		}
	})
}
