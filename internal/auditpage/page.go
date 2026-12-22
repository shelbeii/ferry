// Package auditpage 为本机与服务器审计提供相同的固定快照和游标。
package auditpage

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

const ttl = 30 * time.Minute

var expired = errors.New("审计快照已过期或无效，请刷新后重试")

type Emit func(proto.AuditEntry) error
type Source func(Emit) error

// IndexedSource 提供已经校验的原始 JSON 行和筛选字段，避免重复编码本地审计记录。
type IndexedSource func(func(proto.AuditEntry, []byte) error) error

var errCanceled = errors.New("已取消读取审计记录")

func stopped(canceled func() bool) bool { return canceled != nil && canceled() }

// Scan 在遍历文件时过滤，既不把全部记录装入内存，也不在压缩文件中按时间提前截断。
func Scan(path string, emit Emit) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return ScanReader(f, strings.HasSuffix(path, ".gz"), emit)
}

func ScanReader(r io.Reader, compressed bool, emit Emit) error {
	if compressed {
		z, err := gzip.NewReader(r)
		if err != nil {
			return err
		}
		defer z.Close()
		r = z
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var row proto.AuditEntry
		if json.Unmarshal(sc.Bytes(), &row) != nil {
			return fmt.Errorf("审计文件第 %d 行不完整，无法建立完整快照", line)
		}
		if err := emit(row); err != nil {
			return err
		}
	}
	return sc.Err()
}

func Match(e proto.AuditEntry, q proto.AuditQuery) bool {
	if !q.Since.IsZero() && e.Time.Before(q.Since) || !q.Until.IsZero() && e.Time.After(q.Until) {
		return false
	}
	if len(q.Kinds) > 0 && !slices.Contains(q.Kinds, e.Kind) {
		return false
	}
	if q.Kind != "" && q.Kind != e.Kind && !(strings.HasSuffix(q.Kind, "-") && strings.HasPrefix(e.Kind, q.Kind)) {
		return false
	}
	if q.ExactActor && q.Actor != "" && e.Actor != q.Actor {
		return false
	}
	if q.Actor != "" && !strings.Contains(strings.ToLower(e.Actor), strings.ToLower(q.Actor)) {
		return false
	}
	kw := strings.ToLower(strings.TrimSpace(q.Query))
	return kw == "" || strings.Contains(strings.ToLower(e.Actor), kw) || strings.Contains(strings.ToLower(e.Object), kw) || strings.Contains(strings.ToLower(e.Detail), kw) || strings.Contains(strings.ToLower(e.Error), kw)
}

type location struct {
	at   time.Time
	pos  int64
	size uint32
}

const indexSize = 12

// 只写匹配项。索引按时间和快照内的唯一序号倒排，后续翻页不再扫描归档或系统日志。
func create(dir, name string, box cipher.AEAD, q proto.AuditQuery, source IndexedSource, canceled func() bool) error {
	f, err := os.CreateTemp(dir, "building-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	w := bufio.NewWriterSize(f, 64<<10)
	var idx []location
	var pos int64
	var seq uint64
	var encrypted []byte
	err = source(func(e proto.AuditEntry, raw []byte) error {
		if canceled != nil && canceled() {
			return errCanceled
		}
		seq++
		if !Match(e, q) {
			return nil
		}
		if len(raw) == 0 {
			if e.RecordID == "" {
				e.RecordID = fmt.Sprintf("%016x", seq)
			}
			b, err := json.Marshal(e)
			if err != nil {
				return err
			}
			raw = b
		}
		encrypted = box.Seal(encrypted[:0], nil, raw, nil)
		idx = append(idx, location{e.Time, pos, uint32(len(encrypted))})
		if _, err := w.Write(encrypted); err != nil {
			return err
		}
		pos += int64(len(encrypted))
		return nil
	})
	if err != nil {
		return err
	}
	if err := sortLocations(idx, canceled); err != nil {
		return err
	}
	var buf [indexSize]byte
	for _, r := range idx {
		if stopped(canceled) {
			return errCanceled
		}
		binary.LittleEndian.PutUint64(buf[:], uint64(r.pos))
		binary.LittleEndian.PutUint32(buf[8:], r.size)
		if _, err = w.Write(buf[:]); err != nil {
			return err
		}
	}
	binary.LittleEndian.PutUint64(buf[:], uint64(pos))
	if _, err = w.Write(buf[:8]); err != nil {
		return err
	}
	if err = w.Flush(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if stopped(canceled) {
		return errCanceled
	}
	return os.Rename(f.Name(), name)
}

// 快照目录仅当前用户可读。创建新快照时回收过期文件并限制并存数量。
func prune(dir string) {
	files, _ := os.ReadDir(dir)
	var keep []os.FileInfo
	for _, d := range files {
		if !d.Type().IsRegular() || !(strings.HasSuffix(d.Name(), ".page") || strings.HasPrefix(d.Name(), "building-")) {
			continue
		}
		info, err := d.Info()
		if err != nil {
			continue
		}
		if time.Since(info.ModTime()) > ttl {
			_ = os.Remove(filepath.Join(dir, d.Name()))
		} else if strings.HasSuffix(d.Name(), ".page") {
			keep = append(keep, info)
		}
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].ModTime().After(keep[j].ModTime()) })
	for i := 7; i < len(keep); i++ {
		_ = os.Remove(filepath.Join(dir, keep[i].Name()))
	}
}

func Read(root, scope string, q proto.AuditQuery, source Source, canceled func() bool) (proto.AuditPage, error) {
	return ReadIndexed(root, scope, q, func(emit func(proto.AuditEntry, []byte) error) error {
		return source(func(row proto.AuditEntry) error { return emit(row, nil) })
	}, canceled)
}

func ReadIndexed(root, scope string, q proto.AuditQuery, source IndexedSource, canceled func() bool) (proto.AuditPage, error) {
	page := proto.AuditPage{Items: []proto.AuditEntry{}}
	dir := filepath.Join(root, "audit-pages")
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	limit = min(limit, 2000)
	cursor, off := q.Cursor, max(q.Offset, 0)
	q.Limit, q.Offset, q.Cursor = 0, 0, ""
	identity := q
	if identity.TimeFilter != "" {
		identity.Since, identity.Until = time.Time{}, time.Time{}
	}
	query, _ := json.Marshal(identity)
	token := rand.Text()
	if cursor != "" {
		id, n, ok := strings.Cut(cursor, ".")
		v, err := strconv.Atoi(n)
		if !ok || err != nil || v < 0 || len(id) != len(token) || strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
			return page, expired
		}
		token, off = id, v
	}
	// 日志中可能有升级前的 SQL 原文。只把密文和索引留在缓存目录，
	// 随机令牌只随游标返回，不进入文件名。不同来源和筛选不能混用游标。
	fingerprint := sha256.Sum256(append([]byte(token+"\x00"+scope+"\x00"), query...))
	file := filepath.Join(dir, fmt.Sprintf("%x.page", fingerprint[:16]))
	key := sha256.Sum256([]byte("audit-page-key\x00" + token))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return page, err
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return page, err
	}
	if cursor == "" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return page, err
		}
		prune(dir)
		if err := create(dir, file, box, q, source, canceled); err != nil {
			return page, err
		}
	}
	if stopped(canceled) {
		return page, errCanceled
	}
	f, err := os.Open(file)
	if err != nil {
		return page, expired
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || time.Since(st.ModTime()) > ttl || st.Size() < 8 {
		return page, expired
	}
	var buf [indexSize]byte
	if _, err = f.ReadAt(buf[:8], st.Size()-8); err != nil {
		return page, err
	}
	index := int64(binary.LittleEndian.Uint64(buf[:]))
	if index < 0 || index > st.Size()-8 || (st.Size()-8-index)%indexSize != 0 {
		return page, expired
	}
	page.Total = int((st.Size() - 8 - index) / indexSize)
	page.Start = token + ".0"
	for i := off; i < page.Total && len(page.Items) < limit; i++ {
		if stopped(canceled) {
			return page, errCanceled
		}
		if _, err = f.ReadAt(buf[:], index+int64(i)*indexSize); err != nil {
			return page, err
		}
		pos, n := int64(binary.LittleEndian.Uint64(buf[:])), binary.LittleEndian.Uint32(buf[8:])
		if n > 8<<20 || pos < 0 || pos > index-int64(n) {
			return page, expired
		}
		b := make([]byte, n)
		if _, err = f.ReadAt(b, pos); err != nil {
			return page, err
		}
		b, err = box.Open(b[:0], nil, b, nil)
		if err != nil {
			return page, expired
		}
		var row proto.AuditEntry
		if json.Unmarshal(b, &row) != nil {
			return page, expired
		}
		if row.RecordID == "" {
			row.RecordID = fmt.Sprintf("%016x", pos)
		}
		page.Items = append(page.Items, row)
	}
	if stopped(canceled) {
		return page, errCanceled
	}
	if off < page.Total-len(page.Items) {
		page.Next = token + "." + strconv.Itoa(off+len(page.Items))
	}
	return page, nil
}

// 审计文件通常已经按时间正序追加。倒置后大多无需排序。
func sortLocations(idx []location, canceled func() bool) error {
	if stopped(canceled) {
		return errCanceled
	}
	slices.Reverse(idx)
	before := func(a, b location) bool { return a.at.After(b.at) || a.at.Equal(b.at) && a.pos > b.pos }
	ordered := true
	for i := 1; i < len(idx); i++ {
		if i%4096 == 0 && stopped(canceled) {
			return errCanceled
		}
		if before(idx[i], idx[i-1]) {
			ordered = false
			break
		}
	}
	if ordered {
		return nil
	}
	// 分段排序后归并，避免整卷乱序时一直等到排序结束才处理取消。
	const chunk = 4096
	for start := 0; start < len(idx); start += chunk {
		if stopped(canceled) {
			return errCanceled
		}
		part := idx[start:min(start+chunk, len(idx))]
		sort.Slice(part, func(i, j int) bool { return before(part[i], part[j]) })
	}
	if len(idx) <= chunk {
		return nil
	}
	tmp := make([]location, len(idx))
	src, dst := idx, tmp
	for width := chunk; width < len(idx); width *= 2 {
		for start := 0; start < len(idx); start += 2 * width {
			mid, end := min(start+width, len(idx)), min(start+2*width, len(idx))
			i, j := start, mid
			for k := start; k < end; k++ {
				if k%chunk == 0 && stopped(canceled) {
					return errCanceled
				}
				if i < mid && (j == end || before(src[i], src[j])) {
					dst[k] = src[i]
					i++
				} else {
					dst[k] = src[j]
					j++
				}
			}
		}
		src, dst = dst, src
	}
	if &src[0] != &idx[0] {
		copy(idx, src)
	}
	return nil
}
