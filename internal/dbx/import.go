package dbx

// 导入：执行 SQL 文件、把 CSV 导进一张表。

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/stdlib"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

// ---------------------------------------------------------------- SQL 文件

// ImportSQLOptions 执行 SQL 文件。
type ImportSQLOptions struct {
	File string
	// Continue 有语句出错时接着执行后面的（默认停下）
	Continue bool
	// BatchInserts 合并连续写入同一张表的单行 INSERT。仅在遇错停止时启用。
	BatchInserts bool
	StartOffset  int64 // 兼容旧请求，非零偏移在执行前拒绝
	// AllowExternalDeps 显式确认忽略备份/脚本外的新增视图、外键或其他外部依赖后继续执行。
	AllowExternalDeps bool
	// OnPreflight 预检大 SQL 文件时的可选物理字节进度回调。
	OnPreflight func(done, total int64)
}

// ImportError 执行出错的一条。
type ImportError struct {
	N     int64  `json:"n"`             // 第几条语句
	End   int64  `json:"end,omitempty"` // 合并执行时的最后一条语句
	SQL   string `json:"sql"`
	Error string `json:"error"`
}

func (e ImportError) StatementLabel() string {
	if e.End > e.N {
		return fmt.Sprintf("第 %d–%d 条语句（合并执行）", e.N, e.End)
	}
	return fmt.Sprintf("第 %d 条语句", e.N)
}

// ImportResult 导入的结果。
type ImportResult struct {
	Stmts    int64         `json:"stmts,omitempty"` // 执行了多少条语句（SQL 文件）
	Rows     int64         `json:"rows,omitempty"`
	ReadRows int64         `json:"readRows,omitempty"`
	Skipped  int64         `json:"skipped,omitempty"`
	Mixed    bool          `json:"mixed,omitempty"` // 数据库未区分新增和替换
	Unknown  bool          `json:"unknown,omitempty"`
	Failed   int64         `json:"failed,omitempty"`
	Errors   []ImportError `json:"errors,omitempty"` // 前 20 个错误
	Bytes    int64         `json:"bytes"`
	Ms       int64         `json:"ms"`
	// Stopped 出错后停下了（没执行完）
	Stopped                 bool  `json:"stopped,omitempty"`
	UncommittedTx           bool  `json:"uncommittedTx,omitempty"`
	LastSuccessfulStatement int64 `json:"lastSuccessfulStatement,omitempty"`
	LastSuccessfulOffset    int64 `json:"lastSuccessfulOffset,omitempty"`
}

type ImportSQLStoppedError struct {
	Result    ImportResult
	Cause     error
	Preflight bool
}

var (
	errMissingCopyEnd = errors.New(`COPY 数据缺少结束标记 \.`)
	errTxStatus       = errors.New("无法确认事务最终状态，请先核对已写入的数据，避免重复执行")
	errUncommittedTx  = errors.New("SQL 文件结束时仍有未提交的事务，已自动回滚，请检查文件是否缺少 COMMIT")
)

// 只返回固定分类和文案。驱动错误、文件路径及 SQL 数据不能进入任务摘要。
func (e *ImportSQLStoppedError) reason() (string, string) {
	switch {
	case e.Cause == nil:
		return "", ""
	case errors.Is(e.Cause, errTxStatus):
		return "transaction-status", errTxStatus.Error()
	case errors.Is(e.Cause, errUncommittedTx):
		return "uncommitted-tx", errUncommittedTx.Error()
	case errors.Is(e.Cause, errMissingCopyEnd):
		return "copy-end", errMissingCopyEnd.Error()
	case errors.Is(e.Cause, context.Canceled):
		return "canceled", "已取消"
	case errors.Is(e.Cause, context.DeadlineExceeded):
		return "timeout", "执行超时"
	case errors.Is(e.Cause, gzip.ErrChecksum), errors.Is(e.Cause, gzip.ErrHeader):
		return "gzip", "gzip 文件头或校验失败"
	case errors.Is(e.Cause, io.ErrUnexpectedEOF):
		return "truncated", "文件意外截断"
	default:
		return "read", "读取或解析 SQL 文件失败"
	}
}

func (e *ImportSQLStoppedError) Error() string {
	if e.Preflight {
		if _, reason := e.reason(); reason != "" {
			return fmt.Sprintf("SQL 预检失败，尚未执行任何语句（%s）", reason)
		}
		return "SQL 预检失败，尚未执行任何语句"
	}
	state := "执行中止"
	if !e.Result.Stopped {
		state = "已读完，部分失败"
	}
	if _, reason := e.reason(); reason != "" {
		state += "（" + reason + "）"
	}
	return fmt.Sprintf("SQL 文件%s，尝试 %d 条，成功返回 %d 条，失败 %d 条。提交状态请在数据库核对", state, e.Result.Stmts, e.Result.Stmts-e.Result.Failed, e.Result.Failed)
}

func (e *ImportSQLStoppedError) Unwrap() error { return e.Cause }

func (e *ImportSQLStoppedError) JSONDetail() map[string]any {
	kind := "sql-import-stopped"
	if !e.Result.Stopped {
		kind = "sql-import-partial"
	}
	phase := "执行 SQL 文件"
	if e.Preflight {
		phase = "SQL 预检"
	}
	detail := map[string]any{"kind": kind, "phase": phase, "attempted": e.Result.Stmts, "failed": e.Result.Failed, "lastSuccessfulStatement": e.Result.LastSuccessfulStatement}
	if code, _ := e.reason(); code != "" {
		detail["stopReason"] = code
	}
	return detail
}

// ErrImportReadOnly 只读连接不能导入。
var ErrImportReadOnly = errors.New("这个连接设成了只读，不能导入")

// ImportSQL 执行 SQL 文件：边读边按语句拆开执行（文件可以很大），用同一条连接（文件里的 SET、USE、关外键检查对后面的语句有效）。
// progress 按解析器使用的字节计数，解压或转码时读完前总量未知（total=0）。
// 语句级执行失败会记录到 res.Failed/res.Errors（遇错停止时同时置 res.Stopped=true）；
// 预检失败时尚未执行 SQL。开始后发生流式中止、未提交或无法确认事务状态时返回 *ImportSQLStoppedError。
func (cl *Client) ImportSQL(ctx context.Context, dbName string, o ImportSQLOptions, progress func(done, total, stmts int64)) (*ImportResult, error) {
	if cl.Conn.ReadOnly {
		return nil, ErrImportReadOnly
	}
	if o.StartOffset != 0 {
		return nil, errors.New("不能按手工字节位置续传 SQL，核对事务提交结果后请选择剩余脚本")
	}
	f, err := os.Open(o.File)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if cl.Conn.Kind == Postgres || cl.Conn.Kind == MySQL {
		// 确认后也要复核目标库，避免重新按路径打开不同的文件。
		chk, err := cl.checkRestoreFileWithProgress(ctx, dbName, f, o.OnPreflight)
		if err != nil {
			var scanErr restoreScanError
			if errors.As(err, &scanErr) {
				return nil, &ImportSQLStoppedError{Result: ImportResult{Stopped: true}, Cause: scanErr.err, Preflight: true}
			}
			return nil, fmt.Errorf("SQL 预检失败，尚未执行任何语句：%w", err)
		}
		if chk.Blocked != "" {
			return nil, errors.New(chk.Blocked)
		}
		current, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if current.Size() != st.Size() || !current.ModTime().Equal(st.ModTime()) {
			return nil, errors.New("预检期间 SQL 文件已变化，尚未执行任何语句，请重新选择")
		}
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		if !o.AllowExternalDeps && len(chk.ExternalDeps) > 0 {
			var names []string
			for i, dep := range chk.ExternalDeps {
				if i >= 5 {
					names = append(names, fmt.Sprintf("等共 %d 项", len(chk.ExternalDeps)))
					break
				}
				names = append(names, dep.Object+" -> "+dep.Target)
			}
			return nil, fmt.Errorf("目标库存在未包含在本次 SQL 中的外部依赖对象（%s），继续执行可能导致外部视图失效、被删除或产生孤儿行；请先核对影响后再确认继续", strings.Join(names, "、"))
		}
	}
	total := st.Size()
	// 脚本可以 USE、SET 或打开事务，结束后关掉这条连接。
	db, err := cl.pool(dbName, roleImport)
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, cl.explain(err)
	}
	defer conn.Close()
	defer cl.invalidateTableInfo(dbName)
	id := cl.connID(ctx, conn)
	start := time.Now()
	res := &ImportResult{}
	kind := cl.Conn.Kind
	rd, err := openSQLReader(f)
	if err != nil {
		res.Stopped = true
		return res, &ImportSQLStoppedError{Result: *res, Cause: err}
	}
	if rd.gz != nil {
		defer rd.gz.Close()
	}
	read := rd.bom
	last := time.Now()
	report := func(final bool) {
		if progress == nil || (!final && time.Since(last) < 300*time.Millisecond) {
			return
		}
		last = time.Now()
		done, size := rd.progress(res.LastSuccessfulOffset, total, read, final && !res.Stopped)
		progress(done, size, res.Stmts)
	}
	batchInserts := o.BatchInserts && !o.Continue && (kind == MySQL || postgresProtocol(kind))
	batchBytes := maxImportBatchBytes
	if batchInserts && kind == MySQL {
		var packet int64
		if err := conn.QueryRowContext(ctx, "SELECT @@max_allowed_packet").Scan(&packet); err != nil {
			batchInserts = false
		} else {
			batchBytes = int(min(int64(batchBytes), packet-1)) // COM_QUERY 还要占一个字节
		}
	}
	var (
		lastCommittedStmt   int64
		lastCommittedOffset int64
		inUserTx            bool
	)
	// MySQL COMMIT 不一定恢复自动提交，AND CHAIN 甚至立即开启下一笔事务。
	// 会话设置只在初始化和 SET 时读取，批量 INSERT 不增加逐行往返。
	var manualCommit, chainDefault, endedTx bool
	readModes := func() error {
		var auto int
		var completion string
		if err := conn.QueryRowContext(ctx, "SELECT @@session.autocommit, @@session.completion_type").Scan(&auto, &completion); err != nil {
			return err
		}
		manualCommit = auto == 0
		chainDefault = strings.EqualFold(completion, "CHAIN") || completion == "1"
		return nil
	}
	if kind == MySQL {
		if err := readModes(); err != nil {
			return nil, fmt.Errorf("无法读取事务模式，尚未执行 SQL：%w", err)
		}
	}
	updateTxBoundary := func(stmt string, succeeded bool) {
		if kind != MySQL {
			if active, e := cl.connInTransaction(ctx, conn); e == nil {
				inUserTx = active
			}
			return
		}
		endedTx = false
		if !succeeded {
			return
		}
		word := FirstWord(kind, stmt)
		switch word {
		case "BEGIN":
			inUserTx = true
		case "START":
			if strings.HasPrefix(stmtFlat(kind, stmt), "START TRANSACTION") {
				inUserTx = true
			}
		case "SET", "": // 包含 MySQL dump 中的可执行版本注释
			flat := stmtFlat(kind, stmt)
			if strings.Contains(flat, "AUTOCOMMIT") || strings.Contains(flat, "COMPLETION_TYPE") {
				wasManual := manualCommit
				if err := readModes(); err != nil {
					inUserTx = true
					manualCommit = true
					return
				}
				if wasManual && !manualCommit {
					inUserTx = false
				}
			}
		case "COMMIT", "ROLLBACK":
			flat := " " + stmtFlat(kind, stmt) + " "
			if word == "ROLLBACK" && strings.Contains(flat, " TO ") {
				return
			}
			// 这条事务边界本身是已完成的，即使下一笔事务现在已开启。
			endedTx = true
			inUserTx = strings.Contains(flat, " AND CHAIN ") || (chainDefault && !strings.Contains(flat, " AND NO CHAIN "))
		case "CREATE", "ALTER", "DROP", "RENAME", "TRUNCATE":
			if !strings.Contains(" "+stmtFlat(kind, stmt)+" ", " TEMPORARY ") {
				inUserTx = false
			}
		default:
			if manualCommit {
				inUserTx = true
			}
		}
	}
	run := func(stmts []string, offsets []int64) bool {
		for i := 0; i < len(stmts); {
			if ctx.Err() != nil {
				return false
			}
			s, n := stmts[i], 1
			if batchInserts {
				s, n = batchSQLInserts(kind, stmts[i:], batchBytes)
			}
			res.Stmts += int64(n)
			r, _ := cl.runOneOpts(ctx, conn, dbName, id, s, 0, false)
			rolledBackCommit := r.Error == "" && r.Transaction == "rolled_back"
			if r.Error != "" || rolledBackCommit {
				updateTxBoundary(stmts[i], false)
				res.Failed += int64(n)
				if rolledBackCommit {
					res.LastSuccessfulStatement = lastCommittedStmt
					res.LastSuccessfulOffset = lastCommittedOffset
				}
				if len(res.Errors) < 20 {
					errMsg := r.Error
					if rolledBackCommit {
						errMsg = "事务因前置语句出错已自动回滚，未提交"
					}
					e := ImportError{N: res.Stmts - int64(n) + 1, SQL: firstLine(stmts[i]), Error: errMsg}
					if n > 1 {
						e.End = res.Stmts
					}
					res.Errors = append(res.Errors, e)
				}
				if !o.Continue || ctx.Err() != nil {
					res.Stopped = true
					return false
				}
			} else {
				updateTxBoundary(stmts[i+n-1], true)
				res.LastSuccessfulStatement = res.Stmts
				res.LastSuccessfulOffset = offsets[i+n-1]
				if !inUserTx || endedTx {
					lastCommittedStmt = res.LastSuccessfulStatement
					lastCommittedOffset = res.LastSuccessfulOffset
				}
			}
			i += n
			report(false)
		}
		return true
	}
	runCopy := func(stmt string, data io.Reader, endOffset func() int64) bool {
		if ctx.Err() != nil {
			return false
		}
		res.Stmts++
		_, err := runPGCopyFrom(ctx, conn, stmt, data)
		if err != nil {
			updateTxBoundary(stmt, false)
			res.Failed++
			if len(res.Errors) < 20 {
				res.Errors = append(res.Errors, ImportError{N: res.Stmts, SQL: firstLine(stmt), Error: cl.explain(err).Error()})
			}
			if !o.Continue || ctx.Err() != nil {
				res.Stopped = true
				return false
			}
			return true
		}
		updateTxBoundary(stmt, true)
		res.LastSuccessfulStatement = res.Stmts
		res.LastSuccessfulOffset = endOffset()
		if !inUserTx {
			lastCommittedStmt = res.LastSuccessfulStatement
			lastCommittedOffset = res.LastSuccessfulOffset
		}
		report(false)
		return true
	}
	err = eachStatementWithCopy(ctx, kind, rd, 1<<20, &read, run, runCopy)
	res.Bytes = read
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if ctx.Err() == nil {
		inTx, txErr := cl.connInTransaction(ctx, conn)
		if txErr != nil {
			if err == nil && !res.Stopped {
				err = fmt.Errorf("%w：%w", errTxStatus, txErr)
			}
		} else if inTx {
			if _, rollbackErr := conn.ExecContext(ctx, "ROLLBACK"); rollbackErr != nil && err == nil {
				err = fmt.Errorf("%w：%w", errTxStatus, rollbackErr)
			}
			res.UncommittedTx = true
			// 存储过程等可能隐式开启事务，无法确认边界时不要把已回滚的文件末尾标为成功。
			if kind == MySQL && !inUserTx && !endedTx {
				lastCommittedStmt, lastCommittedOffset = 0, 0
			}
			// 回滚未提交事务后，LastSuccessfulStatement/Offset 必须回退到最后一条已安全提交的语句。
			res.LastSuccessfulStatement = lastCommittedStmt
			res.LastSuccessfulOffset = lastCommittedOffset
			if err == nil && !res.Stopped {
				err = errUncommittedTx
			}
		}
	}
	res.Stopped = res.Stopped || err != nil
	report(true)
	// 压缩或转码后的字节位置仅用于内部进度，不是源文件断点。
	if rd.transformed {
		res.LastSuccessfulOffset = 0
	}
	res.Ms = time.Since(start).Milliseconds()
	if err != nil {
		return res, &ImportSQLStoppedError{Result: *res, Cause: err}
	}
	return res, nil
}

// ---------------------------------------------------------------- CSV

// CSVOptions 读 CSV 的方式。
type CSVOptions struct {
	File string `json:"file"`
	// PreviewID 桌面端提交预览时的文件和解析参数标识。无预览的调用方可省略。
	PreviewID string `json:"previewId,omitempty"`
	// Delimiter 分隔符：, \t ; |；为空时按第一行猜
	Delimiter string `json:"delimiter,omitempty"`
	// Encoding utf-8 | gbk；为空时自动（不是 UTF-8 时按 GBK，Excel 中文版另存的 CSV 常是 GBK）
	Encoding string `json:"encoding,omitempty"`
	// Header 第一行是列名
	Header bool `json:"header"`
}

// CSVImport 把 CSV 导进一张表。
type CSVImport struct {
	CSVOptions
	Schema string `json:"schema,omitempty"`
	Table  string `json:"table"`
	// Columns 文件里第 i 列导进表的哪一列；空串 = 不导这一列
	Columns []string `json:"columns"`
	// BinaryEncoding 映射到二进制列时显式指定 hex 或 text。
	BinaryEncoding string `json:"binaryEncoding,omitempty"`
	// EmptyNull 空的单元格写 NULL（否则写空字符串）
	EmptyNull  bool `json:"emptyNull"`
	NullMarker bool `json:"nullMarker,omitempty"`
	// Conflict 主键/唯一键冲突策略："" / "fail"（报错回滚）| "skip"（跳过冲突行）| "replace"（覆盖冲突行）
	Conflict string `json:"conflict,omitempty"`
	// Truncate 导入前先清空目标表
	Truncate bool `json:"truncate,omitempty"`
	// BatchCommit 分批提交（每 5000 行提交一次，适合超大 CSV，出错时已提交批次保留）
	BatchCommit bool `json:"batchCommit,omitempty"`
}

// CSVPreview 预览：前几行和猜出来的格式。
type CSVPreview struct {
	PreviewID string     `json:"previewId"`
	Delimiter string     `json:"delimiter"`
	Encoding  string     `json:"encoding"`
	Rows      [][]string `json:"rows"` // 前 20 行（含表头）
	Size      int64      `json:"size"`
}

// openCSV 打开 CSV：去掉 BOM，按编码解码，设好分隔符。
func openCSV(o CSVOptions) (*csv.Reader, *os.File, *countReader, *CSVPreview, error) {
	f, err := os.Open(o.File)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, nil, nil, err
	}
	head := make([]byte, 64<<10)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		f.Close()
		return nil, nil, nil, nil, err
	}
	head = head[:n]
	// 复用探测格式时已经读取的原始文件头，避免预览大文件时全量扫描。
	headSum := sha256.Sum256(head)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, nil, nil, nil, err
	}
	cr := &countReader{r: f}
	var r io.Reader = bufio.NewReaderSize(cr, 1<<20)
	bom := bytes.HasPrefix(head, []byte("\xEF\xBB\xBF"))
	if bom {
		r.(*bufio.Reader).Discard(3)
		head = head[3:]
	}
	enc := strings.ToLower(o.Encoding)
	if enc == "" {
		enc = "utf-8"
		if !bom && !validPrefix(head) {
			enc = "gbk"
		}
	}
	if enc == "gbk" || enc == "gb18030" {
		r = transform.NewReader(r, simplifiedchinese.GB18030.NewDecoder())
		if h, err := simplifiedchinese.GB18030.NewDecoder().Bytes(head); err == nil {
			head = h
		}
	}
	delim := o.Delimiter
	if delim == "" {
		delim = guessDelimiter(head)
	}
	if delim == `\t` {
		delim = "\t"
	}
	key := fmt.Sprintf("%q:%d:%d:%x:%q:%q", o.File, st.Size(), st.ModTime().UnixNano(), headSum, delim, enc)
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	if o.PreviewID != "" && o.PreviewID != id {
		f.Close()
		return nil, nil, nil, nil, errors.New("CSV 文件或解析设置已变化，请重新预览并核对列映射")
	}
	rr := csv.NewReader(transform.NewReader(r, &csvNewlines{}))
	rr.Comma, _ = utf8.DecodeRuneInString(delim)
	rr.FieldsPerRecord = 0 // 首行决定列数，后续行必须一致
	rr.ReuseRecord = false
	return rr, f, cr, &CSVPreview{PreviewID: id, Delimiter: delim, Encoding: enc, Size: st.Size()}, nil
}

// validPrefix 开头一段是不是 UTF-8（最后可能截断在一个字的中间，不算错）。
func validPrefix(b []byte) bool {
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n <= 1 {
			return len(b) < utf8.UTFMax && !utf8.FullRune(b)
		}
		b = b[n:]
	}
	return true
}

// guessDelimiter 第一行里逗号、制表符、分号、竖线哪个多用哪个。
func guessDelimiter(head []byte) string {
	line := string(head)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	best, n := ",", 0
	for _, d := range []string{",", "\t", ";", "|"} {
		if c := strings.Count(line, d); c > n {
			best, n = d, c
		}
	}
	return best
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// PreviewCSV 读前 20 行给用户对列。
func PreviewCSV(o CSVOptions) (*CSVPreview, error) {
	rr, f, _, p, err := openCSV(o)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p.Rows = [][]string{}
	for len(p.Rows) < 20 {
		rec, err := rr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("第 %d 行格式不对：%w", len(p.Rows)+1, err)
		}
		p.Rows = append(p.Rows, rec)
	}
	return p, nil
}

// 报错原文仅供当前会话查看。历史和诊断只使用错误类型、输入行号与已提交批次的输入量。
type csvImportError struct {
	cause                  error
	kind                   string
	first, last, committed int64
}

func (e *csvImportError) Error() string { return e.cause.Error() }
func (e *csvImportError) Unwrap() error { return e.cause }
func (e *csvImportError) JSONDetail() map[string]any {
	return map[string]any{"kind": e.kind, "firstRow": e.first, "lastRow": e.last, "committedRows": e.committed}
}

func csvFormatError(line, committed int64, err error) error {
	msg := fmt.Sprintf("第 %d 行格式不对", line)
	if committed > 0 {
		msg += fmt.Sprintf("（已提交批次含 %d 条输入）", committed)
	}
	return &csvImportError{cause: fmt.Errorf("%s：%w", msg, err), kind: "csv-format", first: line, last: line, committed: committed}
}

var csvProgressInterval = 300 * time.Millisecond

func csvWriteError(first, last, committed int64, err error) error {
	// 认证等可交互错误继续交给原来的处理入口。
	var detail interface{ JSONDetail() map[string]any }
	if errors.As(err, &detail) {
		return err
	}
	return &csvImportError{cause: err, kind: "csv-write", first: first, last: last, committed: committed}
}

// ImportCSV 把 CSV 导进表：支持高速通道（MySQL LOAD DATA / PG COPY）、冲突策略、清空表和分批提交。
func (cl *Client) ImportCSV(ctx context.Context, dbName string, o CSVImport, progress func(done, total, rows int64)) (*ImportResult, error) {
	if cl.Conn.ReadOnly {
		return nil, ErrImportReadOnly
	}
	if !slices.Contains([]string{"", "fail", "skip", "replace"}, o.Conflict) {
		return nil, fmt.Errorf("不支持的冲突策略 %q", o.Conflict)
	}
	kind := cl.Conn.Kind
	ti, err := cl.TableInfo(ctx, dbName, o.Schema, o.Table)
	if err != nil {
		return nil, err
	}
	if !IsTransactionalEngine(kind, ti.Engine) {
		return nil, fmt.Errorf("表 %s 的 %s 引擎不支持事务回滚，请先导入事务表再核对数据", ti.Name, ti.Engine)
	}
	binaryCols := map[string]bool{}
	bitCols := map[string]bool{}
	var sequenceColumns []string
	var overrideIdentity bool
	known := map[string]bool{}
	for _, c := range ti.Columns {
		if !c.Generated {
			known[c.Name] = true
			if kind == Postgres && c.Auto && slices.Contains(o.Columns, c.Name) {
				sequenceColumns = append(sequenceColumns, c.Name)
				overrideIdentity = overrideIdentity || c.Extra == "GENERATED ALWAYS AS IDENTITY"
			}
			if kind == MySQL && mysqlMigrationType(c.Type) == "bit" {
				binaryCols[c.Name] = true
				bitCols[c.Name] = true
			}
			switch mysqlMigrationType(c.Type) {
			case "blob", "tinyblob", "mediumblob", "longblob", "binary", "varbinary", "bytea":
				binaryCols[c.Name] = true
			}
		}
	}
	var pick []int // 导入的是文件里的第几列
	var rawNames []string
	var binaryMapped bool
	var names []string
	for i, c := range o.Columns {
		if c == "" {
			continue
		}
		if !known[c] {
			return nil, fmt.Errorf("表 %s 没有列 %s（或者是计算列）", o.Table, c)
		}
		pick = append(pick, i)
		rawNames = append(rawNames, c)
		binaryMapped = binaryMapped || binaryCols[c]
		names = append(names, Quote(kind, c))
	}
	if binaryMapped && o.BinaryEncoding != "hex" && o.BinaryEncoding != "text" {
		return nil, errors.New("请指定二进制列的 CSV 编码：Ferry 导出的文件选择十六进制（hex），普通文本选择 text")
	}
	if len(pick) == 0 {
		return nil, errors.New("没有选要导入的列")
	}
	if postgresProtocol(kind) && o.Conflict == "replace" && len(ti.PrimaryKey) == 0 {
		return nil, errors.New("PostgreSQL 覆盖冲突行需要目标表有主键")
	}
	rr, f, cr, source, err := openCSV(o.CSVOptions)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rr.FieldsPerRecord = len(o.Columns)
	total := source.Size
	start := time.Now()
	// 二进制列通过参数绑定写入原始字节，避免文本 COPY 和 LOAD 再次解释转义。
	if !o.BatchCommit && !binaryMapped {
		if postgresProtocol(kind) && (o.Conflict == "" || o.Conflict == "fail") {
			return cl.importCSVPostgresCopy(ctx, dbName, o, rr, cr, total, pick, names, sequenceColumns, start, progress)
		}
		if kind == MySQL {
			if ok, res, err := cl.tryImportCSVMySQLLoad(ctx, dbName, o, rr, cr, total, pick, names, start, progress); ok {
				return res, err
			}
		}
	}

	var tx *sql.Tx
	var beginTx func() (*sql.Tx, error)
	if kind == MySQL {
		// 使用独立非池化连接设置严格模式与警告缓冲，避免污染共享连接池，同时确保 skip/replace/fail 均不静默截断或改写脏值。
		conn, err := migrationConn(ctx, cl, dbName)
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		stop := cl.withCancelStop(ctx, dbName, conn)
		defer stop()
		if err := enableMySQLStrictCSVSession(ctx, conn, o.Conflict); err != nil {
			return nil, csvWriteError(0, 0, 0, fmt.Errorf("启用 MySQL 严格模式失败：%w", cl.explain(err)))
		}
		beginTx = func() (*sql.Tx, error) { return conn.BeginTx(ctx, nil) }
	} else {
		db, err := cl.DB(ctx, dbName)
		if err != nil {
			return nil, err
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			return nil, cl.explain(err)
		}
		defer conn.Close()
		stop := cl.withCancelStop(ctx, dbName, conn)
		defer stop()
		beginTx = func() (*sql.Tx, error) { return conn.BeginTx(ctx, nil) }
	}
	tx, err = beginTx()
	if err != nil {
		return nil, cl.explain(err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	tableSQL := TableName(kind, dbName, o.Schema, o.Table)
	if err := prepareCSVTable(ctx, tx, cl.Conn.Kind, cl.databaseName(dbName), o, tableSQL); err != nil {
		return nil, csvWriteError(0, 0, 0, fmt.Errorf("准备目标表失败：%w", cl.explain(err)))
	}
	// 一条最多 500 行，参数个数不超过 6 万（PostgreSQL 限制 65535 个）
	per := min(500, 60000/len(pick))
	head := "INSERT INTO " + tableSQL + " (" + strings.Join(names, ", ") + ")"
	if overrideIdentity {
		head += " OVERRIDING SYSTEM VALUE"
	}
	head += " VALUES "
	suffix := ""
	if kind == MySQL {
		switch o.Conflict {
		case "skip":
			head = "INSERT IGNORE INTO " + tableSQL + " (" + strings.Join(names, ", ") + ") VALUES "
		case "replace":
			head = "REPLACE INTO " + tableSQL + " (" + strings.Join(names, ", ") + ") VALUES "
		}
	} else if postgresProtocol(kind) {
		switch o.Conflict {
		case "skip":
			suffix = " ON CONFLICT DO NOTHING"
		case "replace":
			pkSet := map[string]bool{}
			for _, k := range ti.PrimaryKey {
				pkSet[k] = true
			}
			var updates []string
			for _, col := range rawNames {
				if !pkSet[col] {
					q := Quote(kind, col)
					updates = append(updates, q+" = EXCLUDED."+q)
				}
			}
			if len(updates) == 0 {
				suffix = " ON CONFLICT (" + quoteList(Postgres, ti.PrimaryKey) + ") DO NOTHING"
			} else {
				suffix = " ON CONFLICT (" + quoteList(Postgres, ti.PrimaryKey) + ") DO UPDATE SET " + strings.Join(updates, ", ")
			}
		}
	}
	var args []any
	var tuples []string
	p := &placeholders{kind: kind}
	res := &ImportResult{}
	line := int64(0)
	firstLine := int64(1)
	uncommitted := int64(0)
	flush := func() error {
		if len(tuples) == 0 {
			return nil
		}
		if o.BatchCommit && uncommitted == 0 && res.ReadRows > 0 && o.Conflict == "replace" {
			next := o
			next.Truncate = false
			if err := prepareCSVTable(ctx, tx, kind, cl.databaseName(dbName), next, tableSQL); err != nil {
				return csvWriteError(firstLine, line, res.ReadRows, fmt.Errorf("准备下一批次失败（已提交批次含 %d 条输入）：%w", res.ReadRows, cl.explain(err)))
			}
		}
		result, execErr := tx.ExecContext(ctx, head+strings.Join(tuples, ", ")+suffix, args...)
		if err := execErr; err != nil {
			if o.BatchCommit {
				committed := res.ReadRows - uncommitted
				return csvWriteError(firstLine, line, committed, fmt.Errorf("第 %d–%d 行导入失败（已提交批次含 %d 条输入）：%w", firstLine, line, committed, cl.explain(err)))
			}
			return csvWriteError(firstLine, line, 0, fmt.Errorf("第 %d–%d 行导入失败（全部撤回了）：%w", firstLine, line, cl.explain(err)))
		}
		if kind == MySQL {
			if err := mySQLCSVCheckWarnings(ctx, tx, o.Conflict); err != nil {
				if o.BatchCommit {
					committed := res.ReadRows - uncommitted
					return csvWriteError(firstLine, line, committed, fmt.Errorf("第 %d–%d 行导入失败（已提交批次含 %d 条输入）：%w", firstLine, line, committed, err))
				}
				return csvWriteError(firstLine, line, 0, fmt.Errorf("第 %d–%d 行导入失败（全部撤回了）：%w", firstLine, line, err))
			}
		}
		batchN := int64(len(tuples))
		res.addCSVResult(batchN, o.Conflict, result)
		uncommitted += batchN
		tuples, args = tuples[:0], args[:0]
		p = &placeholders{kind: kind}
		firstLine = line + 1
		if o.BatchCommit && uncommitted >= 5000 {
			committed := res.ReadRows - uncommitted
			if err := commitCSV(ctx, tx, tableSQL, sequenceColumns); err != nil {
				return csvWriteError(0, line, committed, fmt.Errorf("提交批次失败（此前已提交批次含 %d 条输入）：%w", committed, cl.explain(err)))
			}
			uncommitted = 0
			tx, err = beginTx()
			if err != nil {
				return csvWriteError(line+1, line+1, res.ReadRows, fmt.Errorf("开启下一批次事务失败（已提交批次含 %d 条输入）：%w", res.ReadRows, cl.explain(err)))
			}
		}
		return nil
	}
	last := time.Now()
	for {
		rec, err := rr.Read()
		if err == io.EOF {
			break
		}
		line++
		if err != nil {
			return nil, csvFormatError(line, res.ReadRows-uncommitted, err)
		}
		if line == 1 && o.Header {
			firstLine = 2
			continue
		}
		ph := make([]string, len(pick))
		for j, i := range pick {
			var v any
			if value, null := csvCell(rec[i], o.EmptyNull, o.NullMarker); !null {
				v = value
				if binaryCols[rawNames[j]] {
					if bitCols[rawNames[j]] {
						base := 10
						if o.BinaryEncoding == "hex" {
							base = 16
						}
						n, err := strconv.ParseUint(value, base, 64)
						if err != nil {
							return nil, csvFormatError(line, res.ReadRows-uncommitted, fmt.Errorf("列 %s 的 BIT 值无效：%w", rawNames[j], err))
						}
						v = n
					} else if o.BinaryEncoding == "hex" {
						decoded, err := hex.DecodeString(value)
						if err != nil {
							return nil, csvFormatError(line, res.ReadRows-uncommitted, fmt.Errorf("列 %s 的十六进制无效：%w", rawNames[j], err))
						}
						v = decoded
					} else {
						v = []byte(value)
					}
				}
			}
			ph[j] = p.add(v)
		}
		args = p.args
		tuples = append(tuples, "("+strings.Join(ph, ", ")+")")
		if len(tuples) >= per {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		if progress != nil && time.Since(last) >= csvProgressInterval {
			last = time.Now()
			progress(cr.n, total, res.ReadRows)
		}
		if cerr := ctx.Err(); cerr != nil {
			if o.BatchCommit {
				return nil, csvWriteError(0, line, res.ReadRows-uncommitted, fmt.Errorf("已停止（已提交批次含 %d 条输入）：%w", res.ReadRows-uncommitted, cerr))
			}
			return nil, fmt.Errorf("已停止，导入的都撤回了：%w", cerr)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if err := commitCSV(ctx, tx, tableSQL, sequenceColumns); err != nil {
		committed := int64(0)
		if o.BatchCommit {
			committed = res.ReadRows - uncommitted
		}
		return nil, csvWriteError(0, line, committed, cl.explain(err))
	}
	tx = nil
	if progress != nil {
		progress(total, total, res.ReadRows)
	}
	res.Bytes = total
	res.Ms = time.Since(start).Milliseconds()
	return res, nil
}

func (cl *Client) importCSVPostgresCopy(ctx context.Context, dbName string, o CSVImport, rr *csv.Reader, cr *countReader, total int64, pick []int, names, sequenceColumns []string, start time.Time, progress func(done, total, rows int64)) (*ImportResult, error) {
	conn, err := migrationConn(ctx, cl, dbName)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := cl.withCancelStop(ctx, dbName, conn)
	defer stop()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, cl.explain(err)
	}
	defer tx.Rollback()
	tableSQL := TableName(Postgres, dbName, o.Schema, o.Table)
	if err := prepareCSVTable(ctx, tx, cl.Conn.Kind, cl.databaseName(dbName), o, tableSQL); err != nil {
		return nil, csvWriteError(0, 0, 0, fmt.Errorf("准备目标表失败：%w", cl.explain(err)))
	}
	reader, writer := io.Pipe()
	stopPipe := context.AfterFunc(ctx, func() { _ = reader.CloseWithError(ctx.Err()) })
	defer stopPipe()
	type writeRes struct {
		rows int64
		err  error
	}
	doneCh := make(chan writeRes, 1)
	go func() {
		n, werr := streamCSVAsTSV(ctx, rr, cr, total, pick, o, false, writer, progress)
		_ = writer.CloseWithError(werr)
		doneCh <- writeRes{n, werr}
	}()
	copySQL := "COPY " + tableSQL + " (" + strings.Join(names, ", ") + ") FROM STDIN WITH (FORMAT text, NULL '\\N', ENCODING 'UTF8')"
	written, err := runPGCopyFrom(ctx, conn, copySQL, reader)
	_ = reader.Close()
	wr := <-doneCh
	if _, ok := wr.err.(*csvImportError); ok {
		return nil, wr.err
	}
	if err != nil {
		return nil, csvWriteError(0, 0, 0, cl.explain(err))
	}
	if wr.err != nil {
		return nil, wr.err
	}
	if err := commitCSV(ctx, tx, tableSQL, sequenceColumns); err != nil {
		return nil, csvWriteError(0, 0, 0, cl.explain(err))
	}
	if progress != nil {
		progress(total, total, wr.rows)
	}
	res := &ImportResult{ReadRows: wr.rows, Bytes: total, Ms: time.Since(start).Milliseconds()}
	if written < 0 || written > wr.rows {
		res.Unknown = true
	} else {
		res.Rows, res.Skipped = written, wr.rows-written
	}
	return res, nil
}

func (cl *Client) tryImportCSVMySQLLoad(ctx context.Context, dbName string, o CSVImport, rr *csv.Reader, cr *countReader, total int64, pick []int, names []string, start time.Time, progress func(done, total, rows int64)) (bool, *ImportResult, error) {
	conn, err := migrationConn(ctx, cl, dbName)
	if err != nil {
		return false, nil, nil
	}
	defer conn.Close()
	stop := cl.withCancelStop(ctx, dbName, conn)
	defer stop()
	var local bool
	if err := conn.QueryRowContext(ctx, "SELECT @@global.local_infile").Scan(&local); err != nil || !local {
		return false, nil, nil
	}
	if err := enableMySQLStrictCSVSession(ctx, conn, o.Conflict); err != nil {
		return false, nil, nil
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return true, nil, cl.explain(err)
	}
	defer tx.Rollback()
	tableSQL := TableName(MySQL, dbName, o.Schema, o.Table)
	if err := prepareCSVTable(ctx, tx, cl.Conn.Kind, cl.databaseName(dbName), o, tableSQL); err != nil {
		return true, nil, csvWriteError(0, 0, 0, fmt.Errorf("准备目标表失败：%w", cl.explain(err)))
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return true, nil, err
	}
	reader, writer := io.Pipe()
	stopPipe := context.AfterFunc(ctx, func() { _ = reader.CloseWithError(ctx.Err()) })
	defer stopPipe()
	handler := fmt.Sprintf("ferry_csv_%x", nonce)
	mysql.RegisterReaderHandler(handler, func() io.Reader { return reader })
	defer mysql.DeregisterReaderHandler(handler)
	type writeRes struct {
		rows int64
		err  error
	}
	doneCh := make(chan writeRes, 1)
	go func() {
		n, werr := streamCSVAsTSV(ctx, rr, cr, total, pick, o, true, writer, progress)
		_ = writer.CloseWithError(werr)
		doneCh <- writeRes{n, werr}
	}()
	modifier := ""
	if o.Conflict == "skip" {
		modifier = " IGNORE"
	} else if o.Conflict == "replace" {
		modifier = " REPLACE"
	}
	loadSQL := "LOAD DATA LOCAL INFILE 'Reader::" + handler + "'" + modifier + " INTO TABLE " + tableSQL +
		" CHARACTER SET utf8mb4 FIELDS TERMINATED BY 0x09 ESCAPED BY 0x5c LINES TERMINATED BY 0x0a (" + strings.Join(names, ", ") + ")"
	result, err := tx.ExecContext(ctx, loadSQL)
	_ = reader.Close()
	wr := <-doneCh
	if _, ok := wr.err.(*csvImportError); ok {
		return true, nil, wr.err
	}
	if err != nil {
		return true, nil, csvWriteError(0, 0, 0, cl.explain(err))
	}
	if wr.err != nil {
		return true, nil, wr.err
	}
	if err := mySQLCSVCheckWarnings(ctx, tx, o.Conflict); err != nil {
		return true, nil, csvWriteError(0, 0, 0, err)
	}
	if err := tx.Commit(); err != nil {
		return true, nil, csvWriteError(0, 0, 0, cl.explain(err))
	}
	if progress != nil {
		progress(total, total, wr.rows)
	}
	res := &ImportResult{Bytes: total, Ms: time.Since(start).Milliseconds()}
	res.addCSVResult(wr.rows, o.Conflict, result)
	return true, res, nil
}

func enableMySQLStrictCSVSession(ctx context.Context, conn *sql.Conn, conflict string) error {
	if _, err := conn.ExecContext(ctx, `SET SESSION sql_mode = CONCAT_WS(',', NULLIF(@@session.sql_mode, ''), 'STRICT_ALL_TABLES')`); err != nil {
		return err
	}
	if conflict == "skip" {
		// 尽最大可能扩大当前会话的 SHOW WARNINGS 缓冲，以便逐条核验 IGNORE 警告是否仅为重复键（1062）。
		_, _ = conn.ExecContext(ctx, `SET SESSION max_error_count = 65535`)
	}
	return nil
}

// mySQLCSVCheckWarnings 校验 MySQL CSV 写入产生的警告。
// fail/replace 模式下拒绝任何警告；skip（IGNORE）模式下仅允许重复键冲突警告（1062），
// 且必须核验 SHOW WARNINGS 返回数量覆盖全部警告总数，防止非法数据类型被静默改写为 0 或空值。
func mySQLCSVCheckWarnings(ctx context.Context, tx *sql.Tx, conflict string) error {
	if conflict != "skip" {
		return mySQLMigrationCheckWarnings(ctx, tx)
	}
	var total int64
	if err := tx.QueryRowContext(ctx, "SHOW COUNT(*) WARNINGS").Scan(&total); err != nil {
		return err
	}
	if total == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SHOW WARNINGS")
	if err != nil {
		return fmt.Errorf("核验跳过冲突警告失败：%w", err)
	}
	defer rows.Close()
	var seen int64
	for rows.Next() {
		var level, message string
		var code int
		if err := rows.Scan(&level, &code, &message); err != nil {
			return fmt.Errorf("读取跳过冲突警告失败：%w", err)
		}
		seen++
		if code != 1062 {
			return fmt.Errorf("跳过冲突模式检测到非重复键警告（%s %d）：%s", level, code, message)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("读取跳过冲突警告失败：%w", err)
	}
	if seen < total {
		return fmt.Errorf("跳过冲突产生 %d 条警告，超过 MySQL 警告缓冲上限（仅保留 %d 条），无法确认是否全部为重复键冲突；请改用分批提交或缩小单次数据量后重试", total, seen)
	}
	return nil
}

func (r *ImportResult) addCSVResult(n int64, conflict string, result sql.Result) {
	r.ReadRows += n
	if conflict == "replace" {
		// REPLACE 的受影响行数包含删除，不能据此推断新增数。
		r.Mixed = true
		r.Rows += n
		return
	}
	affected, err := result.RowsAffected()
	if err != nil || affected < 0 || affected > n {
		r.Unknown = true
		return
	}
	r.Rows += affected
	r.Skipped += n - affected
}

func (r *ImportResult) CSVSummary() string {
	if r.Unknown {
		return fmt.Sprintf("已读取 %d 行，数据库未返回可靠写入数", r.ReadRows)
	}
	if r.Mixed {
		return fmt.Sprintf("已处理 %d 行，新增与覆盖数量无法分开统计", r.ReadRows)
	}
	return fmt.Sprintf("已读取 %d 行，新增 %d 行，跳过 %d 行", r.ReadRows, r.Rows, r.Skipped)
}

func csvCell(value string, empty, marker bool) (string, bool) {
	if marker {
		if value == "\\N" {
			return "", true
		}
		if strings.HasPrefix(value, "\\\\") {
			value = value[1:]
		}
		return value, false
	}
	return value, empty && value == ""
}

func streamCSVAsTSV(ctx context.Context, rr *csv.Reader, cr *countReader, total int64, pick []int, o CSVImport, mysqlMode bool, w io.Writer, progress func(done, total, rows int64)) (int64, error) {
	bw := bufio.NewWriterSize(w, 128<<10)
	var lineBuf []byte
	var line, rows int64
	last := time.Now()
	for {
		if ctx.Err() != nil {
			return rows, errors.New("已停止，导入的都撤回了")
		}
		rec, err := rr.Read()
		if err == io.EOF {
			break
		}
		line++
		if err != nil {
			return rows, csvFormatError(line, 0, err)
		}
		if line == 1 && o.Header {
			continue
		}
		lineBuf = lineBuf[:0]
		for j, i := range pick {
			if j > 0 {
				lineBuf = append(lineBuf, '\t')
			}
			if i >= len(rec) {
				return rows, fmt.Errorf("第 %d 行缺少第 %d 列", line, i+1)
			}
			val, null := csvCell(rec[i], o.EmptyNull, o.NullMarker)
			if null {
				lineBuf = append(lineBuf, '\\', 'N')
				continue
			}
			if mysqlMode {
				lineBuf = mysqlMigrationEscape(lineBuf, []byte(val))
			} else {
				lineBuf = pgCopyTextEscape(lineBuf, val)
			}
		}
		lineBuf = append(lineBuf, '\n')
		if _, err := bw.Write(lineBuf); err != nil {
			return rows, err
		}
		rows++
		if progress != nil && time.Since(last) > 300*time.Millisecond {
			last = time.Now()
			progress(cr.n, total, rows)
		}
	}
	return rows, bw.Flush()
}

func pgCopyTextEscape(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\t':
			dst = append(dst, '\\', 't')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		default:
			dst = append(dst, s[i])
		}
	}
	return dst
}

type sqlReader struct {
	io.Reader
	gz          *gzip.Reader
	rawRead     *countReader
	bom         int64
	transformed bool
}

func (r *sqlReader) rawBytes() int64 {
	if r == nil || r.rawRead == nil {
		return 0
	}
	return r.rawRead.n
}

func (r *sqlReader) progress(offset, size, read int64, complete bool) (int64, int64) {
	if r.transformed {
		size = 0
		if complete {
			size = read
		}
	}
	if complete {
		offset = read
	}
	if size > 0 {
		offset = min(offset, size)
	}
	return offset, size
}

// openSQLReader 从文件头顺序读取，支持 gzip、UTF-8 BOM 和 GB18030。
func openSQLReader(src io.Reader) (*sqlReader, error) {
	cr := &countReader{r: src}
	br := bufio.NewReaderSize(cr, 1<<20)
	head, err := br.Peek(2)
	if err != nil && err != io.EOF {
		return nil, err
	}
	r := &sqlReader{rawRead: cr}
	if bytes.Equal(head, []byte{0x1f, 0x8b}) {
		r.gz, err = gzip.NewReader(br)
		if err != nil {
			return nil, err
		}
		r.transformed = true
		br = bufio.NewReaderSize(r.gz, 1<<20)
	}
	head, err = br.Peek(64 << 10)
	if err != nil && err != io.EOF {
		if r.gz != nil {
			_ = r.gz.Close()
		}
		return nil, err
	}
	r.Reader = br
	if bytes.HasPrefix(head, []byte("\xEF\xBB\xBF")) {
		_, _ = br.Discard(3)
		r.bom = 3
	} else if !validPrefix(head) {
		r.transformed = true
		r.Reader = bufio.NewReaderSize(transform.NewReader(br, simplifiedchinese.GB18030.NewDecoder()), 1<<20)
	}
	return r, nil
}

func runPGCopyFrom(ctx context.Context, conn *sql.Conn, stmt string, data io.Reader) (int64, error) {
	var written int64
	err := conn.Raw(func(driver any) error {
		c, ok := driver.(*stdlib.Conn)
		if !ok {
			return errors.New("当前连接不支持 PostgreSQL COPY FROM STDIN")
		}
		tag, err := c.Conn().PgConn().CopyFrom(ctx, data, stmt)
		written = tag.RowsAffected()
		return err
	})
	return written, err
}

// eachStatement 从 rd 边读边拆语句（每次读 chunk 字节），拆出来的交给 fn；fn 返回 false 时停下。read 记读了多少字节。
func eachStatement(ctx context.Context, kind string, rd io.Reader, chunk int, read *int64, fn func([]string, []int64) bool) error {
	return eachStatementWithCopy(ctx, kind, rd, chunk, read, fn, nil)
}

func eachStatementWithCopy(ctx context.Context, kind string, rd io.Reader, chunk int, read *int64, fn func([]string, []int64) bool, copyFn func(stmt string, data io.Reader, endOffset func() int64) bool) error {
	var buf strings.Builder
	delim := ";"
	b := make([]byte, chunk)
	var pending []byte // 上次读到的最后不完整的一行
	eof := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !eof {
			// io.ReadFull 会把正常短读和 gzip 截断都变成 ErrUnexpectedEOF。
			// 仅接受底层明确返回的 EOF，不能执行损坏文件末尾的半条语句。
			n := 0
			for n < len(b) {
				m, err := rd.Read(b[n:])
				n += m
				*read += int64(m)
				if err == io.EOF {
					eof = true
					break
				}
				if err != nil {
					return err
				}
				if m == 0 {
					return io.ErrNoProgress
				}
			}
			data := b[:n]
			if len(pending) > 0 {
				data = append(pending, data...)
			}
			// 只交整行给拆语句的（DELIMITER、注释要按行看）
			if !eof {
				i := bytes.LastIndexByte(b[:n], '\n')
				if i < 0 {
					if len(pending) == 0 {
						data = bytes.Clone(data) // b 会被下一次读取覆盖
					}
					pending = data
					continue
				}
				i += len(pending)
				pending = bytes.Clone(data[i+1:])
				data = data[:i+1]
			} else {
				pending = nil
			}
			buf.Write(data)
		}
		for {
			base := *read - int64(len(pending)+buf.Len())
			var offsets []int64
			stmts, used, d := splitScan(kind, buf.String(), delim, eof, true, func(end int) {
				offsets = append(offsets, base+int64(end))
			})
			delim = d
			rem := ""
			if used > 0 {
				rem = buf.String()[used:]
				buf.Reset()
				if !eof || len(rem) > 0 {
					buf.WriteString(rem)
				}
			}
			if copyFn != nil && postgresProtocol(kind) && len(stmts) > 0 && isPGCopyFromStdin(stmts[len(stmts)-1]) {
				pre := len(stmts) - 1
				if pre > 0 && !fn(stmts[:pre], offsets[:pre]) {
					return nil
				}
				copyStmt := stmts[pre]
				copyStart := offsets[pre]
				tail := buf.String() + string(pending)
				buf.Reset()
				pending = nil
				cr := newPGCopyStream(tail, rd, read)
				if err := cr.skipStatementLine(); err != nil {
					return err
				}
				ok := copyFn(copyStmt, cr, func() int64 { return copyStart + cr.consumed })
				if !ok {
					if err := cr.streamErr(); err != nil {
						return err
					}
					return nil
				}
				if !cr.done && cr.streamErr() == nil && ctx.Err() == nil {
					_, _ = io.Copy(io.Discard, cr)
				}
				if err := cr.streamErr(); err != nil {
					return err
				}
				if rest := cr.remaining(); len(rest) > 0 {
					if !eof {
						if i := strings.LastIndexByte(rest, '\n'); i >= 0 {
							buf.WriteString(rest[:i+1])
							pending = []byte(rest[i+1:])
						} else {
							pending = []byte(rest)
						}
					} else {
						buf.WriteString(rest)
					}
				}
				if buf.Len() > 0 {
					continue
				}
				break
			}
			if len(stmts) > 0 && !fn(stmts, offsets) {
				return nil
			}
			if eof && buf.Len() == 0 {
				return nil
			}
			break
		}
		if eof {
			return nil
		}
	}
}

type copyErrReader struct {
	rd  io.Reader
	err error
}

func (r *copyErrReader) Read(p []byte) (int, error) {
	n, err := r.rd.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return n, err
}

type pgCopyStream struct {
	tail     string
	tailPos  int
	raw      *copyErrReader
	read     *int64
	br       *bufio.Reader
	buf      []byte
	consumed int64
	done     bool
	err      error
}

func newPGCopyStream(tail string, rd io.Reader, read *int64) *pgCopyStream {
	return &pgCopyStream{tail: tail, raw: &copyErrReader{rd: rd}, read: read}
}

func (c *pgCopyStream) streamErr() error {
	if c.err != nil && !errors.Is(c.err, io.EOF) {
		return c.err
	}
	if c.raw != nil && c.raw.err != nil && !errors.Is(c.raw.err, io.EOF) {
		return c.raw.err
	}
	return nil
}

func (c *pgCopyStream) readLine() (string, error) {
	if c.tailPos < len(c.tail) {
		rest := c.tail[c.tailPos:]
		if i := strings.IndexByte(rest, '\n'); i >= 0 {
			line := rest[:i+1]
			c.tailPos += i + 1
			c.consumed += int64(len(line))
			return line, nil
		}
		prefix := rest
		c.tailPos = len(c.tail)
		c.consumed += int64(len(prefix))
		more, err := c.readLineFromRD()
		return prefix + more, err
	}
	return c.readLineFromRD()
}

func (c *pgCopyStream) readLineFromRD() (string, error) {
	if c.br == nil {
		c.br = bufio.NewReaderSize(c.raw, 64<<10)
	}
	line, err := c.br.ReadString('\n')
	if len(line) > 0 {
		*c.read += int64(len(line))
		c.consumed += int64(len(line))
	}
	return line, err
}

func (c *pgCopyStream) skipStatementLine() error {
	line, err := c.readLine()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	trimmed := strings.TrimSpace(line)
	if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
		if strings.TrimRight(trimmed, "\r\n") == `\.` {
			c.done = true
			return nil
		}
		// 极少数情况 COPY ... FROM stdin; 后面同一行直接跟了数据
		c.buf = append(c.buf, line...)
	}
	return nil
}

func (c *pgCopyStream) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if c.done {
			return 0, io.EOF
		}
		line, err := c.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			c.err = err
			return 0, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == `\.` {
			c.done = true
			return 0, io.EOF
		}
		if errors.Is(err, io.EOF) {
			c.err = errMissingCopyEnd
			return 0, c.err
		}
		c.buf = append(c.buf, line...)
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func (c *pgCopyStream) remaining() string {
	var b strings.Builder
	if c.tailPos < len(c.tail) {
		b.WriteString(c.tail[c.tailPos:])
	}
	if c.br != nil && c.br.Buffered() > 0 {
		if peek, err := c.br.Peek(c.br.Buffered()); err == nil && len(peek) > 0 {
			_, _ = c.br.Discard(len(peek))
			*c.read += int64(len(peek))
			b.Write(peek)
		}
	}
	return b.String()
}
