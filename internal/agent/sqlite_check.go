package agent

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"

	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

const sqliteMagic = "SQLite format 3\x00"

type sqliteHeaderInfo struct {
	pageSize       int64
	usableSize     int64
	actualPages    uint32
	firstFreelist  uint32
	freelistCount  uint32
	largestRootPg  uint32
	lockBytePageNo uint32
}

// validateSQLiteFile 对独立快照执行页结构与 SQLite 引擎双重校验：
// 1. 校验 100 字节文件头（魔数、页大小、版本、负载占比、§1.3.4 变更计数/页数一致性）；
// 2. 解析第 1 页 sqlite_schema B-tree 提取所有表与索引的 rootpage；
// 3. 遍历全库所有可达 B-tree 页（表页、索引页）、溢出页链与空闲页链，验证页类型、单元指针边界、自由块链与无环性。
func validateSQLiteFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := validateSQLiteReaderAt(f, fi.Size()); err != nil {
		return err
	}
	// 仅用于已写完的独立临时快照。immutable 避免创建 WAL / SHM，绝不直接读取运行中的源库。
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	u := url.URL{Path: filepath.ToSlash(abs)}
	db, err := sqlitedriver.Open("file:" + u.EscapedPath() + "?mode=ro&immutable=1")
	if err != nil {
		return fmt.Errorf("SQLite 只读打开失败：%w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA trusted_schema=OFF"); err != nil {
		return err
	}
	var result string
	if err = db.QueryRow("PRAGMA quick_check(1)").Scan(&result); err != nil {
		return fmt.Errorf("SQLite 数据库结构损坏或无法验证：%w", err)
	}
	if result != "ok" {
		return fmt.Errorf("SQLite 完整性校验未通过：%s", result)
	}
	return nil
}

// 校验归档与直接恢复使用同一套检查，不能只验证压缩流和第一页。
func validateSQLiteStream(r io.Reader) (int64, error) {
	tmp, err := os.CreateTemp("", "ferry-sqlite-check-*.db")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	n, copyErr := io.Copy(tmp, r)
	if err = errors.Join(copyErr, tmp.Close()); err != nil {
		return n, err
	}
	return n, validateSQLiteFile(tmp.Name())
}

func validateSQLiteReaderAt(ra io.ReaderAt, total int64) error {
	var hdr [100]byte
	if total < 100 {
		buf := make([]byte, total)
		_, _ = ra.ReadAt(buf, 0)
		if len(buf) < len(sqliteMagic) || string(buf[:len(sqliteMagic)]) != sqliteMagic {
			return errors.New("不是有效的 SQLite 3 数据库文件（文件头不匹配）")
		}
		return fmt.Errorf("SQLite 数据库文件不完整（仅 %d 字节，缺少完整 100 字节文件头）", total)
	}
	if _, err := ra.ReadAt(hdr[:], 0); err != nil {
		return err
	}
	hi, err := parseSQLiteHeader(hdr[:])
	if err != nil {
		return err
	}
	if err := checkSQLiteTotalSize(hdr[:], hi.pageSize, total); err != nil {
		return err
	}
	hi.actualPages = uint32(total / hi.pageSize)
	hi.lockBytePageNo = uint32((1<<30)/hi.pageSize + 1)

	readPage := func(pgno uint32, buf []byte) error {
		if pgno == 0 || pgno > hi.actualPages {
			return fmt.Errorf("SQLite 页号越界（pgno=%d，总页数=%d）", pgno, hi.actualPages)
		}
		off := int64(pgno-1) * hi.pageSize
		if _, err := ra.ReadAt(buf, off); err != nil {
			return fmt.Errorf("读取 SQLite 第 %d 页失败：%w", pgno, err)
		}
		return nil
	}

	pageBuf := make([]byte, hi.pageSize)
	overflowBuf := make([]byte, hi.pageSize)

	// 记录已访问页的角色：1=btree，2=overflow，3=freelist
	visited := make(map[uint32]byte)

	// 1. 先遍历 sqlite_schema（根页 = Page 1），校验其 B-tree 并提取全部业务表/索引的 rootpage
	var schemaRoots []uint32
	var walkSchema func(pgno uint32) error
	walkSchema = func(pgno uint32) error {
		if visited[pgno] != 0 {
			return fmt.Errorf("SQLite sqlite_schema B-tree 存在重复或循环页引用（pgno=%d）", pgno)
		}
		visited[pgno] = 1
		if err := readPage(pgno, pageBuf); err != nil {
			return err
		}
		info, err := validateSQLiteBtreePage(pageBuf, pgno, hi.usableSize, hi.actualPages, pgno == 1)
		if err != nil {
			return err
		}
		if info.pageType != 0x0d && info.pageType != 0x05 {
			return fmt.Errorf("SQLite sqlite_schema 第 %d 页类型非法（0x%02x）", pgno, info.pageType)
		}
		if info.pageType == 0x05 {
			children := append([]uint32(nil), info.children...)
			for _, ch := range children {
				if err := walkSchema(ch); err != nil {
					return err
				}
			}
			return nil
		}
		// Leaf table page：校验溢出链并解析 sqlite_schema 记录第 4 列（rootpage）
		for _, cellOff := range info.cellOffsets {
			rootPg, ovf, err := inspectTableLeafCell(pageBuf, cellOff, hi.usableSize, hi.actualPages, true)
			if err != nil {
				return fmt.Errorf("SQLite sqlite_schema 第 %d 页单元损坏：%w", pgno, err)
			}
			if ovf != 0 {
				if err := walkOverflowChain(ovf, hi.actualPages, readPage, overflowBuf, visited); err != nil {
					return err
				}
			}
			if rootPg > 0 {
				schemaRoots = append(schemaRoots, rootPg)
			}
		}
		return nil
	}
	if err := walkSchema(1); err != nil {
		return err
	}

	// 2. 遍历所有表与索引的 B-tree 页及其溢出页链（覆盖 Page 2..N 全部结构页）
	queue := append([]uint32(nil), schemaRoots...)
	for len(queue) > 0 {
		pgno := queue[0]
		queue = queue[1:]
		if pgno == 1 {
			continue
		}
		if visited[pgno] != 0 {
			return fmt.Errorf("SQLite B-tree 存在重复或循环页引用（pgno=%d）", pgno)
		}
		visited[pgno] = 1
		if err := readPage(pgno, pageBuf); err != nil {
			return err
		}
		info, err := validateSQLiteBtreePage(pageBuf, pgno, hi.usableSize, hi.actualPages, false)
		if err != nil {
			return err
		}
		if info.pageType == 0x05 || info.pageType == 0x02 {
			queue = append(queue, info.children...)
		}
		for _, ovf := range info.overflows {
			if err := walkOverflowChain(ovf, hi.actualPages, readPage, overflowBuf, visited); err != nil {
				return err
			}
		}
	}

	// 3. 若启用了 auto-vacuum / incremental-vacuum（largestRootPg > 0），校验所有 pointer-map 页
	if hi.largestRootPg > 0 && hi.actualPages >= 2 {
		entriesPerMap := uint32(hi.usableSize / 5)
		if entriesPerMap == 0 {
			return errors.New("SQLite pointer-map 页容量非法")
		}
		for pm := uint32(2); pm <= hi.actualPages; pm += entriesPerMap + 1 {
			if pm == hi.lockBytePageNo {
				pm++
				if pm > hi.actualPages {
					break
				}
			}
			if visited[pm] != 0 {
				return fmt.Errorf("SQLite pointer-map 页（pgno=%d）与数据页冲突", pm)
			}
			if err := readPage(pm, pageBuf); err != nil {
				return err
			}
			for off := int64(0); off+5 <= hi.usableSize; off += 5 {
				pt := pageBuf[off]
				if pt > 5 {
					return fmt.Errorf("SQLite pointer-map 第 %d 页条目类型非法（%d）", pm, pt)
				}
			}
		}
	}

	// 4. 遍历 freelist trunk/leaf 链，确保所有空闲页号合法且不与活跃 B-tree 页重叠
	if hi.firstFreelist != 0 {
		var seenFree uint32
		trunk := hi.firstFreelist
		for trunk != 0 {
			if trunk > hi.actualPages {
				return fmt.Errorf("SQLite freelist trunk 页号越界（pgno=%d，总页数=%d）", trunk, hi.actualPages)
			}
			if visited[trunk] != 0 {
				return fmt.Errorf("SQLite freelist trunk 页（pgno=%d）与活跃页冲突或成环", trunk)
			}
			visited[trunk] = 3
			seenFree++
			if err := readPage(trunk, pageBuf); err != nil {
				return err
			}
			nextTrunk := binary.BigEndian.Uint32(pageBuf[0:4])
			leafCount := binary.BigEndian.Uint32(pageBuf[4:8])
			maxLeaves := uint32((hi.usableSize - 8) / 4)
			if leafCount > maxLeaves {
				return fmt.Errorf("SQLite freelist 第 %d 页叶计数越界（%d > %d）", trunk, leafCount, maxLeaves)
			}
			for i := uint32(0); i < leafCount; i++ {
				leaf := binary.BigEndian.Uint32(pageBuf[8+i*4 : 12+i*4])
				if leaf == 0 || leaf > hi.actualPages {
					return fmt.Errorf("SQLite freelist 叶页号越界（pgno=%d，总页数=%d）", leaf, hi.actualPages)
				}
				if visited[leaf] != 0 {
					return fmt.Errorf("SQLite freelist 叶页（pgno=%d）与活跃页冲突或重复", leaf)
				}
				visited[leaf] = 3
				seenFree++
			}
			trunk = nextTrunk
		}
		if hi.freelistCount != 0 && seenFree != hi.freelistCount {
			return fmt.Errorf("SQLite freelist 页数不一致（头部声明 %d，实际遍历 %d）", hi.freelistCount, seenFree)
		}
	}

	return nil
}

func parseSQLiteHeader(hdr []byte) (sqliteHeaderInfo, error) {
	if len(hdr) < 100 || string(hdr[:len(sqliteMagic)]) != sqliteMagic {
		return sqliteHeaderInfo{}, errors.New("不是有效的 SQLite 3 数据库文件（文件头不匹配）")
	}
	rawPageSize := binary.BigEndian.Uint16(hdr[16:18])
	var pageSize int64
	if rawPageSize == 1 {
		pageSize = 65536
	} else {
		pageSize = int64(rawPageSize)
		if pageSize < 512 || pageSize > 32768 || (pageSize&(pageSize-1)) != 0 {
			return sqliteHeaderInfo{}, fmt.Errorf("SQLite 页大小字段非法（%d）", rawPageSize)
		}
	}
	writeVer, readVer := hdr[18], hdr[19]
	if (writeVer != 1 && writeVer != 2) || (readVer != 1 && readVer != 2) {
		return sqliteHeaderInfo{}, fmt.Errorf("SQLite 格式版本号非法（write=%d read=%d）", writeVer, readVer)
	}
	reserved := int64(hdr[20])
	usableSize := pageSize - reserved
	if usableSize < 480 {
		return sqliteHeaderInfo{}, fmt.Errorf("SQLite 可用页空间非法（pageSize=%d reserved=%d）", pageSize, reserved)
	}
	// SQLite 文件格式规范固定值：max/min/leaf payload fractions = 64, 32, 32
	if hdr[21] != 64 || hdr[22] != 32 || hdr[23] != 32 {
		return sqliteHeaderInfo{}, errors.New("SQLite 文件头负载占比字段损坏")
	}
	schemaFmt := binary.BigEndian.Uint32(hdr[44:48])
	if schemaFmt > 4 {
		return sqliteHeaderInfo{}, fmt.Errorf("SQLite schema 格式号非法（%d）", schemaFmt)
	}
	textEnc := binary.BigEndian.Uint32(hdr[56:60])
	if textEnc > 3 {
		return sqliteHeaderInfo{}, fmt.Errorf("SQLite 文本编码字段非法（%d）", textEnc)
	}
	return sqliteHeaderInfo{
		pageSize:      pageSize,
		usableSize:    usableSize,
		firstFreelist: binary.BigEndian.Uint32(hdr[32:36]),
		freelistCount: binary.BigEndian.Uint32(hdr[36:40]),
		largestRootPg: binary.BigEndian.Uint32(hdr[52:56]),
	}, nil
}

func checkSQLiteTotalSize(hdr []byte, pageSize, total int64) error {
	if total < pageSize || total%pageSize != 0 {
		return fmt.Errorf("SQLite 文件长度（%d 字节）不是页大小（%d 字节）的整数倍，文件已截断或损坏", total, pageSize)
	}
	// SQLite 格式规范 §1.3.4：hdr[28:32] 仅在 hdr[24:28]（File change counter）== hdr[92:96]（version-valid-for）时有效。
	declaredPages := binary.BigEndian.Uint32(hdr[28:32])
	actualPages := uint64(total / pageSize)
	if declaredPages != 0 && bytes.Equal(hdr[24:28], hdr[92:96]) && uint64(declaredPages) != actualPages {
		return fmt.Errorf("SQLite 文件头声明 %d 页，实际文件包含 %d 页，文件可能已截断或损坏", declaredPages, actualPages)
	}
	return nil
}

type btreePageInfo struct {
	pageType    byte
	cellOffsets []int64
	children    []uint32
	overflows   []uint32
}

func validateSQLiteBtreePage(page []byte, pgno uint32, usableSize int64, maxPages uint32, isPage1 bool) (btreePageInfo, error) {
	hdrOff := int64(0)
	if isPage1 {
		hdrOff = 100
	}
	if int64(len(page)) < usableSize || hdrOff+8 > usableSize {
		return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页长度不足", pgno)
	}
	pt := page[hdrOff]
	var hdrLen int64
	switch pt {
	case 0x0d, 0x0a: // leaf table / leaf index
		hdrLen = 8
	case 0x05, 0x02: // interior table / interior index
		hdrLen = 12
	default:
		return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页 B-tree 页类型损坏（0x%02x）", pgno, pt)
	}
	if isPage1 && pt != 0x0d && pt != 0x05 {
		return btreePageInfo{}, fmt.Errorf("SQLite 根页（Page 1）B-tree 类型损坏（0x%02x）", pt)
	}
	firstFree := int64(binary.BigEndian.Uint16(page[hdrOff+1 : hdrOff+3]))
	cellCount := int64(binary.BigEndian.Uint16(page[hdrOff+3 : hdrOff+5]))
	cellContent := int64(binary.BigEndian.Uint16(page[hdrOff+5 : hdrOff+7]))
	if cellContent == 0 {
		cellContent = 65536
	}
	fragBytes := page[hdrOff+7]
	if fragBytes > 60 {
		return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页碎片字节数非法（%d > 60）", pgno, fragBytes)
	}

	ptrArrayStart := hdrOff + hdrLen
	ptrArrayEnd := ptrArrayStart + cellCount*2
	if ptrArrayEnd > usableSize {
		return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页单元指针数组越界（cellCount=%d）", pgno, cellCount)
	}
	if cellContent > usableSize || (cellCount > 0 && cellContent < ptrArrayEnd) {
		return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页单元内容区起始偏移非法（%d）", pgno, cellContent)
	}

	// 校验页内自由块链表（必须严格递增且不越界）
	fb := firstFree
	for fb != 0 {
		if fb < cellContent || fb+4 > usableSize {
			return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页自由块偏移越界（%d）", pgno, fb)
		}
		nextFB := int64(binary.BigEndian.Uint16(page[fb : fb+2]))
		fbSize := int64(binary.BigEndian.Uint16(page[fb+2 : fb+4]))
		if fbSize < 4 || fb+fbSize > usableSize {
			return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页自由块长度非法（off=%d size=%d）", pgno, fb, fbSize)
		}
		if nextFB != 0 && nextFB <= fb+fbSize-1 {
			return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页自由块链表顺序异常或成环", pgno)
		}
		fb = nextFB
	}

	info := btreePageInfo{
		pageType:    pt,
		cellOffsets: make([]int64, 0, cellCount),
	}
	for i := int64(0); i < cellCount; i++ {
		off := int64(binary.BigEndian.Uint16(page[ptrArrayStart+i*2 : ptrArrayStart+i*2+2]))
		if off < cellContent || off >= usableSize {
			return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页第 %d 个单元指针越界（%d）", pgno, i, off)
		}
		info.cellOffsets = append(info.cellOffsets, off)
	}

	if pt == 0x05 || pt == 0x02 {
		for _, off := range info.cellOffsets {
			if off+4 > usableSize {
				return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页内部单元截断", pgno)
			}
			leftChild := binary.BigEndian.Uint32(page[off : off+4])
			if maxPages > 0 && (leftChild == 0 || leftChild > maxPages) {
				return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页子页号越界（%d > %d）", pgno, leftChild, maxPages)
			}
			info.children = append(info.children, leftChild)
			if pt == 0x02 && maxPages > 0 {
				if ovf, err := inspectIndexCellOverflow(page, off+4, usableSize, maxPages); err != nil {
					return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页索引单元损坏：%w", pgno, err)
				} else if ovf != 0 {
					info.overflows = append(info.overflows, ovf)
				}
			}
		}
		rightChild := binary.BigEndian.Uint32(page[hdrOff+8 : hdrOff+12])
		if maxPages > 0 && (rightChild == 0 || rightChild > maxPages) {
			return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页右子页号越界（%d > %d）", pgno, rightChild, maxPages)
		}
		info.children = append(info.children, rightChild)
	} else if maxPages > 0 && !isPage1 {
		for _, off := range info.cellOffsets {
			if pt == 0x0d {
				_, ovf, err := inspectTableLeafCell(page, off, usableSize, maxPages, false)
				if err != nil {
					return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页表单元损坏：%w", pgno, err)
				}
				if ovf != 0 {
					info.overflows = append(info.overflows, ovf)
				}
			} else if pt == 0x0a {
				ovf, err := inspectIndexCellOverflow(page, off, usableSize, maxPages)
				if err != nil {
					return btreePageInfo{}, fmt.Errorf("SQLite 第 %d 页索引单元损坏：%w", pgno, err)
				}
				if ovf != 0 {
					info.overflows = append(info.overflows, ovf)
				}
			}
		}
	}
	return info, nil
}

func readSQLiteVarint(b []byte, off int64, limit int64) (uint64, int64, error) {
	var v uint64
	for i := 0; i < 9; i++ {
		if off >= limit {
			return 0, off, errors.New("varint 截断")
		}
		c := b[off]
		off++
		if i == 8 {
			v = (v << 8) | uint64(c)
			return v, off, nil
		}
		v = (v << 7) | uint64(c&0x7f)
		if c&0x80 == 0 {
			return v, off, nil
		}
	}
	return v, off, nil
}

func sqliteLocalPayloadSize(payloadSize uint64, usableSize int64, isTableLeaf bool) int64 {
	u := uint64(usableSize)
	var x uint64
	if isTableLeaf {
		x = u - 35
	} else {
		x = ((u - 12) * 64 / 255) - 23
	}
	if payloadSize <= x {
		return int64(payloadSize)
	}
	m := ((u - 12) * 32 / 255) - 23
	k := m + ((payloadSize - m) % (u - 4))
	if k <= x {
		return int64(k)
	}
	return int64(m)
}

func inspectTableLeafCell(page []byte, off, usableSize int64, maxPages uint32, extractRootPage bool) (rootPage uint32, firstOverflow uint32, err error) {
	pSize, pos, err := readSQLiteVarint(page, off, usableSize)
	if err != nil {
		return 0, 0, err
	}
	_, pos, err = readSQLiteVarint(page, pos, usableSize) // rowid
	if err != nil {
		return 0, 0, err
	}
	localLen := sqliteLocalPayloadSize(pSize, usableSize, true)
	if pos+localLen > usableSize {
		return 0, 0, errors.New("表单元载荷越界")
	}
	if uint64(localLen) < pSize {
		if pos+localLen+4 > usableSize {
			return 0, 0, errors.New("表单元溢出页指针越界")
		}
		firstOverflow = binary.BigEndian.Uint32(page[pos+localLen : pos+localLen+4])
		if firstOverflow == 0 || firstOverflow > maxPages {
			return 0, 0, fmt.Errorf("表单元溢出页号越界（%d > %d）", firstOverflow, maxPages)
		}
	}
	if extractRootPage {
		rp, ok := parseSQLiteSchemaRootPage(page[pos : pos+localLen])
		if ok && rp > 0 {
			rootPage = rp
		}
	}
	return rootPage, firstOverflow, nil
}

func inspectIndexCellOverflow(page []byte, off, usableSize int64, maxPages uint32) (uint32, error) {
	pSize, pos, err := readSQLiteVarint(page, off, usableSize)
	if err != nil {
		return 0, err
	}
	localLen := sqliteLocalPayloadSize(pSize, usableSize, false)
	if pos+localLen > usableSize {
		return 0, errors.New("索引单元载荷越界")
	}
	if uint64(localLen) < pSize {
		if pos+localLen+4 > usableSize {
			return 0, errors.New("索引单元溢出页指针越界")
		}
		ovf := binary.BigEndian.Uint32(page[pos+localLen : pos+localLen+4])
		if ovf == 0 || ovf > maxPages {
			return 0, fmt.Errorf("索引单元溢出页号越界（%d > %d）", ovf, maxPages)
		}
		return ovf, nil
	}
	return 0, nil
}

func walkOverflowChain(first uint32, maxPages uint32, readPage func(uint32, []byte) error, buf []byte, visited map[uint32]byte) error {
	cur := first
	for cur != 0 {
		if cur > maxPages {
			return fmt.Errorf("SQLite 溢出页号越界（%d > %d）", cur, maxPages)
		}
		if visited[cur] != 0 {
			return fmt.Errorf("SQLite 溢出页（pgno=%d）存在重复引用或成环", cur)
		}
		visited[cur] = 2
		if err := readPage(cur, buf); err != nil {
			return err
		}
		cur = binary.BigEndian.Uint32(buf[0:4])
	}
	return nil
}

// parseSQLiteSchemaRootPage 从 sqlite_schema 记录（type, name, tbl_name, rootpage, sql）中解析第 4 列 rootpage 整数值。
func parseSQLiteSchemaRootPage(rec []byte) (uint32, bool) {
	limit := int64(len(rec))
	hdrSize, pos, err := readSQLiteVarint(rec, 0, limit)
	if err != nil || int64(hdrSize) > limit || int64(hdrSize) < pos {
		return 0, false
	}
	var types []uint64
	for pos < int64(hdrSize) && len(types) < 5 {
		st, next, err := readSQLiteVarint(rec, pos, int64(hdrSize))
		if err != nil {
			return 0, false
		}
		types = append(types, st)
		pos = next
	}
	if len(types) < 4 {
		return 0, false
	}
	dataOff := int64(hdrSize)
	for i := 0; i < 3; i++ {
		sz := sqliteSerialTypeSize(types[i])
		if sz < 0 || dataOff+sz > limit {
			return 0, false
		}
		dataOff += sz
	}
	sz := sqliteSerialTypeSize(types[3])
	if sz < 0 || dataOff+sz > limit {
		return 0, false
	}
	switch types[3] {
	case 0, 8:
		return 0, true
	case 9:
		return 1, true
	case 1, 2, 3, 4, 5, 6:
		var v int64
		for i := int64(0); i < sz; i++ {
			v = (v << 8) | int64(rec[dataOff+i])
		}
		if v <= 0 {
			return 0, true
		}
		return uint32(v), true
	default:
		return 0, false
	}
}

func sqliteSerialTypeSize(st uint64) int64 {
	switch st {
	case 0, 8, 9:
		return 0
	case 1:
		return 1
	case 2:
		return 2
	case 3:
		return 3
	case 4:
		return 4
	case 5:
		return 6
	case 6, 7:
		return 8
	case 10, 11:
		return -1
	default:
		if st >= 12 && st%2 == 0 {
			return int64((st - 12) / 2)
		}
		if st >= 13 && st%2 == 1 {
			return int64((st - 13) / 2)
		}
		return -1
	}
}
