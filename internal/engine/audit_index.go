package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// 仅在进程内短暂保留筛选字段和偏移量。按内容复用完整块，追加、轮转或原位改写
// 都不会拿到旧行。正文从本次固定的文件边界中读取，仅向加密快照写入匹配行。
type auditFilterRow struct {
	At                                                  time.Time `json:"time"`
	Kind, Project, Target, Actor, Object, Detail, Error string
	Begin, End                                          int `json:"-"`
}
type auditBlock struct {
	rows []auditFilterRow
	cost int
}
type auditDigest = [sha256.Size]byte

var auditIndex = struct {
	sync.Mutex
	blocks map[auditDigest]auditBlock
	order  []auditDigest
	cost   int
	expiry *time.Timer
	last   time.Time
}{blocks: make(map[auditDigest]auditBlock)}

const auditIndexLimit = 80 << 20
const auditIndexIdle = 2 * time.Minute

func expireAuditIndex() {
	auditIndex.Lock()
	defer auditIndex.Unlock()
	if time.Since(auditIndex.last) < auditIndexIdle {
		return
	}
	clear(auditIndex.blocks)
	auditIndex.order = nil
	auditIndex.cost = 0
}
func lookupAuditBlock(key auditDigest) (auditBlock, bool) {
	auditIndex.Lock()
	defer auditIndex.Unlock()
	auditIndex.last = time.Now()
	if auditIndex.expiry == nil {
		auditIndex.expiry = time.AfterFunc(auditIndexIdle, expireAuditIndex)
	} else {
		auditIndex.expiry.Reset(auditIndexIdle)
	}
	block, ok := auditIndex.blocks[key]
	return block, ok
}
func cacheAuditBlock(key auditDigest, b auditBlock) {
	auditIndex.Lock()
	defer auditIndex.Unlock()
	if _, ok := auditIndex.blocks[key]; ok || b.cost > auditIndexLimit {
		return
	}
	for auditIndex.cost+b.cost > auditIndexLimit {
		old := auditIndex.order[0]
		auditIndex.order = auditIndex.order[1:]
		auditIndex.cost -= auditIndex.blocks[old].cost
		delete(auditIndex.blocks, old)
	}
	auditIndex.blocks[key] = b
	auditIndex.order = append(auditIndex.order, key)
	auditIndex.cost += b.cost
}
func parseAuditBlock(ctx context.Context, data []byte, offset int64) (auditBlock, error) {
	key := sha256.Sum256(data)
	if b, ok := lookupAuditBlock(key); ok {
		return b, nil
	}
	n := bytes.Count(data, []byte{'\n'}) + 1
	b := auditBlock{rows: make([]auditFilterRow, 0, n), cost: n*160 + len(data)}
	for start := 0; start < len(data); {
		if ctx.Err() != nil {
			return auditBlock{}, ctx.Err()
		}
		end := bytes.IndexByte(data[start:], '\n')
		if end < 0 {
			end = len(data)
		} else {
			end += start
		}
		line := data[start:end]
		if len(bytes.TrimSpace(line)) > 0 {
			var row auditFilterRow
			if json.Unmarshal(line, &row) != nil {
				return auditBlock{}, fmt.Errorf("审计记录损坏，文件偏移 %d", offset+int64(start))
			}
			row.Begin, row.End = start, end
			b.rows = append(b.rows, row)
		}
		start = end + 1
	}
	cacheAuditBlock(key, b)
	return b, nil
}
func (part auditPart) scanIndexed(ctx context.Context, emit func(proto.AuditEntry, []byte) error) error {
	const maxLine = 1 << 20
	buf := make([]byte, min(part.size, maxLine))
	for offset := int64(0); offset < part.size; {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		want := int(min(int64(len(buf)), part.size-offset))
		n, err := part.f.ReadAt(buf[:want], offset)
		if err != nil {
			return err
		}
		if n != want {
			return io.ErrUnexpectedEOF
		}
		if offset+int64(n) < part.size {
			n = bytes.LastIndexByte(buf[:n], '\n') + 1
			if n == 0 {
				return fmt.Errorf("审计记录超过 %d 字节", maxLine)
			}
		}
		block, err := parseAuditBlock(ctx, buf[:n], offset)
		if err != nil {
			return err
		}
		for _, r := range block.rows {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e := proto.AuditEntry{Time: r.At, Kind: r.Kind, Actor: r.Actor, Project: r.Project, Target: r.Target, Object: r.Object, Detail: r.Detail, Error: r.Error}
			if err := emit(e, buf[r.Begin:r.End]); err != nil {
				return err
			}
		}
		offset += int64(n)
	}
	return nil
}
