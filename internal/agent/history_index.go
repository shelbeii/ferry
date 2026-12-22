package agent

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// 计数只存摘要，不保存查询文字。目录内最多 32 个槽，碰撞或缓存损坏只会重新统计。
type historyCount struct {
	Key    string
	Total  int
	Valid  bool
	Blocks map[string][]int
}

func historyCache(path string, f *os.File, size int64, rotated, apps []string, q proto.HistoryQuery) (string, historyCount) {
	q.Offset, q.Limit, q.Facets, q.Snapshot = 0, 0, false, nil
	h := sha256.New()
	enc := json.NewEncoder(h)
	enc.Encode(q)
	enc.Encode(apps)
	enc.Encode(size)
	if size > 0 {
		buf := make([]byte, min(4096, size))
		if _, err := f.ReadAt(buf, size-int64(len(buf))); err != nil {
			return "", historyCount{}
		}
		h.Write(buf)
	}
	for _, p := range rotated {
		fi, err := os.Stat(p)
		if err != nil {
			return "", historyCount{}
		}
		enc.Encode(p)
		enc.Encode(fi.Size())
		enc.Encode(fi.ModTime().UnixNano())
	}
	sum := h.Sum(nil)
	key := fmt.Sprintf("%x", sum)
	file := fmt.Sprintf("%s.count-%02d", path, sum[0]%32)
	var cached historyCount
	if b, err := os.ReadFile(file); err == nil && json.Unmarshal(b, &cached) == nil && cached.Key == key && cached.Valid && cached.Total >= 0 {
		return file, cached
	}
	return file, historyCount{Key: key, Blocks: map[string][]int{}}
}

type historyBlock struct {
	Start, Size int64
	Count       int
	Min, Max    time.Time
}
type historyIndex struct {
	Size, Stamp int64
	Count       int
	Min, Max    time.Time
	Blocks      []historyBlock
}

func (b *historyBlock) include(t time.Time) {
	if b.Count == 0 || t.Before(b.Min) {
		b.Min = t
	}
	if b.Count == 0 || t.After(b.Max) {
		b.Max = t
	}
	b.Count++
}

// 新分卷为多个相连的标准 gzip member，旧版仍可顺序解压。新版本只展开命中页的块。
func compressHistory(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), ".history-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	var idx historyIndex
	var all historyBlock
	reader := bufio.NewReader(in)
	for {
		var raw bytes.Buffer
		block := historyBlock{Start: idx.Size}
		for raw.Len() < 256<<10 {
			line, err := reader.ReadBytes('\n')
			if err != nil && err != io.EOF {
				return err
			}
			if len(line) > 0 {
				raw.Write(line)
				var entry struct{ Time time.Time }
				if json.Unmarshal(line, &entry) == nil {
					block.include(entry.Time)
					all.include(entry.Time)
				}
			}
			if err == io.EOF {
				break
			}
		}
		if raw.Len() == 0 {
			break
		}
		gz := gzip.NewWriter(out)
		if _, err := gz.Write(raw.Bytes()); err != nil {
			return err
		}
		if err := gz.Close(); err != nil {
			return err
		}
		end, err := out.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		block.Size = end - block.Start
		idx.Blocks = append(idx.Blocks, block)
		idx.Size = end
	}
	if err := out.Close(); err != nil {
		return err
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		return fmt.Errorf("历史分卷已存在")
	}
	if err := os.Rename(out.Name(), dst); err != nil {
		return err
	}
	if st, err := os.Stat(dst); err == nil {
		idx.Stamp, idx.Count, idx.Min, idx.Max = st.ModTime().UnixNano(), all.Count, all.Min, all.Max
		b, _ := json.Marshal(idx)
		_ = writeFileAtomic(dst+".idx", b, 0600)
	}
	return nil
}

func (idx *historyIndex) valid(st os.FileInfo) bool {
	if idx.Size != st.Size() || idx.Stamp != st.ModTime().UnixNano() || len(idx.Blocks) == 0 {
		return false
	}
	var pos int64
	for _, b := range idx.Blocks {
		if b.Start != pos || b.Size <= 0 || b.Size > idx.Size-pos {
			return false
		}
		pos += b.Size
	}
	return pos == idx.Size
}

// 每次完整统计记住每个块匹配的条数。快照再次翻页时，跳过整块而不解压。
func (counts *historyCount) eachBlock(path string, q proto.HistoryQuery, matched *int, canceled func() bool, fn func([]byte) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	var idx historyIndex
	if b, err := os.ReadFile(path + ".idx"); err != nil || json.Unmarshal(b, &idx) != nil || !idx.valid(st) {
		// 兼容单流旧卷、索引缺失或过期。完整解码校验 CRC 后才交付该卷的数据。
		idx.Blocks = []historyBlock{{Size: st.Size()}}
	}
	key := filepath.Base(path)
	if counts.Blocks != nil && !counts.Valid {
		counts.Blocks[key] = make([]int, len(idx.Blocks))
	}
	hits := counts.Blocks[key]
	stopped := false
	for i := len(idx.Blocks) - 1; i >= 0 && !stopped; i-- {
		if canceled != nil && canceled() {
			return context.Canceled
		}
		block := idx.Blocks[i]
		if counts.Valid && !q.Facets && len(hits) == len(idx.Blocks) && hits[i] >= 0 && hits[i] <= q.Offset-*matched {
			*matched += hits[i]
			continue
		}
		before := *matched
		if !q.Facets && block.Count > 0 && (!q.Since.IsZero() && block.Max.Before(q.Since) || !q.Until.IsZero() && block.Min.After(q.Until)) {
			continue
		}
		gz, err := gzip.NewReader(io.NewSectionReader(f, block.Start, block.Size))
		if err != nil {
			return err
		}
		const maxRaw = 32 << 20
		raw, err := io.ReadAll(io.LimitReader(gz, maxRaw+1))
		gz.Close()
		if err != nil {
			return err
		}
		if len(raw) > maxRaw {
			return fmt.Errorf("历史分卷过大")
		}
		if err := eachLineBackCancel(bytes.NewReader(raw), int64(len(raw)), canceled, func(line []byte) bool {
			stopped = !fn(line)
			return !stopped
		}); err != nil {
			return err
		}
		if !counts.Valid && len(hits) > 0 {
			hits[i] = *matched - before
		}
	}
	return nil
}
