package remote

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// 与传输无关的本机目录枚举成本。夹具生成和删除不计入测量。
func BenchmarkReviewTreeScan(b *testing.B) {
	for _, size := range []int{10000, 100000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			root := b.TempDir()
			for i := range size {
				if err := os.WriteFile(filepath.Join(root, strconv.Itoa(i)), nil, 0600); err != nil {
					b.Fatal(err)
				}
			}
			var first, stop time.Duration
			b.ReportAllocs()
			for b.Loop() {
				ctx, cancel := context.WithCancel(b.Context())
				start := time.Now()
				scan := scanProgress(ctx, func(label string, done, total int64) {
					if done == 0 && total == 0 && label == "扫描中，已发现 0 项" {
						first += time.Since(start)
					}
				})
				if err := scan(0); err != nil {
					b.Fatal(err)
				}
				var cancelled time.Time
				count := 0
				err := walkUpload(ctx, root, func(_ string, de fs.DirEntry, err error) error {
					if err != nil {
						return err
					}
					if de.IsDir() {
						return nil
					}
					if err := scan(count + 1); err != nil {
						return err
					}
					if _, err := de.Info(); err != nil {
						return err
					}
					count++
					if count == size-1 {
						cancelled = time.Now()
						cancel()
					}
					return nil
				})
				stop += time.Since(cancelled)
				cancel()
				if !errors.Is(err, ErrCanceled) || count != size-1 {
					b.Fatalf("visited %d %v", count, err)
				}
			}
			b.ReportMetric(float64(first.Nanoseconds())/float64(b.N), "feedback-ns")
			b.ReportMetric(float64(stop.Nanoseconds())/float64(b.N), "stop-ns")
		})
	}
}
