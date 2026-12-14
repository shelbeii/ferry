package mcpserver

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"os"
	"strings"

	"github.com/captain/ferry/internal/appdir"
)

// 每个 JSONL 分卷只存筛选字段与位置，正文（含参数、错误）仍以原日志为准。
type callRef struct {
	Start   int64
	Length  int
	Channel string `json:",omitempty"`
	Entry   callEntry
}
type callIndex struct {
	Size, Stamp int64
	Tail        uint32
	Rows        []callRef
}

func tailCRC(f *os.File, size int64) uint32 {
	buf := make([]byte, min(size, 4096))
	if _, err := f.ReadAt(buf, size-int64(len(buf))); err != nil {
		return 0
	}
	return crc32.ChecksumIEEE(buf)
}

// 持有 calls.lock。只追加时从旧末尾续建，清理/合并会主动废弃索引。
func indexCalls(f *os.File, fi os.FileInfo) ([]callRef, error) {
	path := f.Name() + ".idx"
	var idx callIndex
	if b, err := os.ReadFile(path); err == nil && len(b) > 4 && binary.LittleEndian.Uint32(b) == crc32.ChecksumIEEE(b[4:]) && json.Unmarshal(b[4:], &idx) == nil &&
		idx.Size > 0 && idx.Size <= fi.Size() && tailCRC(f, idx.Size) == idx.Tail {
		if idx.Size == fi.Size() && idx.Stamp == fi.ModTime().UnixNano() {
			return idx.Rows, nil
		}
		var last [1]byte
		if _, err := f.ReadAt(last[:], idx.Size-1); idx.Size == fi.Size() || err != nil || last[0] != '\n' {
			idx = callIndex{}
		}
	} else {
		idx = callIndex{}
	}
	r := bufio.NewReader(io.NewSectionReader(f, idx.Size, fi.Size()-idx.Size))
	for {
		raw, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		line := bytes.TrimSpace(raw)
		var e callEntry
		if len(line) > 0 && json.Unmarshal(line, &e) == nil {
			ch := entryChannel(&e)
			e.Args, e.Error, e.Decision, e.RecordID = nil, "", "", ""
			idx.Rows = append(idx.Rows, callRef{Start: idx.Size + int64(bytes.Index(raw, line)), Length: len(line), Channel: ch, Entry: e})
		}
		idx.Size += int64(len(raw))
		if err == io.EOF {
			break
		}
	}
	idx.Stamp, idx.Tail = fi.ModTime().UnixNano(), tailCRC(f, fi.Size())
	if b, err := json.Marshal(idx); err == nil {
		hdr := binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(b))
		_ = appdir.WriteFileAtomic(path, append(hdr, b...), 0600)
	}
	return idx.Rows, nil
}

func (page *CallPage) readSegment(path string, filter CallFilter, offset, limit int, clients, tools map[string]bool) error {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil {
		return err
	}
	page.Bytes += fi.Size()
	refs, err := indexCalls(file, fi)
	if err != nil {
		return err
	}
	page.Count += len(refs)
	basic := filter
	basic.Channel, basic.Keyword = "", ""
	for i := len(refs) - 1; i >= 0; i-- {
		r := &refs[i]
		e := &r.Entry
		if e.Client != "" && !clients[e.Client] {
			clients[e.Client] = true
			page.Clients = append(page.Clients, e.Client)
		}
		if k := toolKey(e.Tool); !tools[k] {
			tools[k] = true
			page.Tools = append(page.Tools, k)
		}
		if filter.Channel != "" && filter.Channel != r.Channel || !basic.match(e) {
			continue
		}
		take := page.Total >= offset && len(page.Items) < limit
		search := strings.TrimSpace(filter.Keyword) != ""
		if take || search {
			b := make([]byte, r.Length)
			if _, err := file.ReadAt(b, r.Start); err != nil {
				return err
			}
			if search {
				var full callEntry
				if err := json.Unmarshal(b, &full); err != nil {
					return err
				}
				if !filter.match(&full) {
					continue
				}
			}
			if take {
				page.Items = append(page.Items, json.RawMessage(b))
			}
		}
		page.Total++
	}
	return nil
}
