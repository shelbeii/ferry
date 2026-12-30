package dbx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
)

// Split 把一段 SQL 按分号拆成语句：跳过引号、注释里的分号，PostgreSQL 的 $$ 函数体；
// MySQL 支持 DELIMITER（写存储过程时用）。去掉空语句和只有注释的语句。
func Split(kind, src string) []string {
	out, _, _ := splitScan(kind, src, ";", true, false, nil)
	return out
}

// splitScan 拆语句的核心。final 为 false 时（文件读到一半）只返回已经结束的语句（后面跟着分隔符的）：
// used 是用掉了多少字节（剩下的接上后面读到的再拆），delim 是读到这里时的分隔符（MySQL 的 DELIMITER 改过的）。
func splitScan(kind, src, delim string, final, importFile bool, onStatement func(int)) (out []string, used int, endDelim string) {
	start, hasSQL := 0, false
	flush := func(end, next int) {
		if hasSQL {
			out = append(out, strings.TrimSpace(src[start:end]))
			if onStatement != nil {
				onStatement(next)
			}
		}
		start, hasSQL = next, false
	}
	n := len(src)
	atLineStart := true
	for i := 0; i < n; {
		c := src[i]
		// MySQL：行首的 DELIMITER xx
		if kind == MySQL && atLineStart {
			j := i
			for j < n && (src[j] == ' ' || src[j] == '\t') {
				j++
			}
			if j+10 <= n && strings.EqualFold(src[j:j+9], "DELIMITER") && (src[j+9] == ' ' || src[j+9] == '\t') {
				end := strings.IndexByte(src[j:], '\n')
				line := src[j:]
				if end >= 0 {
					line = src[j : j+end]
				}
				if end < 0 && !final {
					break // DELIMITER 这一行还没读完
				}
				if d := strings.TrimSpace(line[9:]); d != "" {
					flush(i, i)
					delim = d
					if end < 0 {
						i = n
					} else {
						i = j + end + 1
					}
					start, used = i, i
					continue
				}
			}
		}
		atLineStart = false
		switch {
		case c == '\n':
			atLineStart = true
			i++
		case isSQLQuote(kind, c):
			hasSQL = true
			i = skipQuoted(kind, src, i)
		case supportsOracleQQuote(kind) && (c == 'q' || c == 'Q' || c == 'n' || c == 'N'):
			if quotePos, ok := oracleQQuotePos(kind, src, i); ok {
				hasSQL = true
				j, _ := scanOracleQQuote(src, quotePos)
				i = j
				continue
			}
			hasSQL = true
			i++
		case postgresProtocol(kind) && (c == 'E' || c == 'e') && i+1 < n && src[i+1] == '\'' && !isPrevWordChar(kind, src, i):
			hasSQL = true
			j, _ := scanPGEscapeString(src, i+1)
			i = j
		case c == '-' && i+1 < n && src[i+1] == '-' && (kind != MySQL || isMySQLLineComment(src, i)):
			j := lineCommentStop(kind, src[i+2:])
			if j < 0 {
				i = n
			} else {
				i += 2 + j
			}
		case c == '#' && (kind == MySQL || kind == ClickHouse):
			j := strings.IndexByte(src[i:], '\n')
			if j < 0 {
				j = n - i
			}
			i += j
		case c == '/' && i+1 < n && src[i+1] == '/' && (kind == ClickHouse || kind == Dameng):
			j := lineCommentStop(kind, src[i+2:])
			if j < 0 {
				i = n
			} else {
				i += 2 + j
			}
		case c == '/' && i+1 < n && src[i+1] == '*':
			if importFile && isExecutableBlockComment(kind, src[i:]) {
				hasSQL = true // mysqldump / mariadb-dump 的会话设置可以单独写在可执行注释里
			}
			if nestedBlockComment(kind) {
				depth := 1
				j := i + 2
				for j < n && depth > 0 {
					if src[j] == '/' && j+1 < n && src[j+1] == '*' {
						depth++
						j += 2
						continue
					}
					if src[j] == '*' && j+1 < n && src[j+1] == '/' {
						depth--
						j += 2
						continue
					}
					j++
				}
				i = j
			} else {
				j := strings.Index(src[i+2:], "*/")
				if j < 0 {
					j = n
				} else {
					j = i + 2 + j + 2
				}
				i = j
			}
		case c == '$' && (postgresProtocol(kind) || kind == ClickHouse) && !isPrevWordChar(kind, src, i):
			hasSQL = true
			if tag, ok := dollarTag(src[i:]); ok {
				end := strings.Index(src[i+len(tag):], tag)
				if end >= 0 {
					i += len(tag) + end + len(tag)
					continue
				}
				if postgresProtocol(kind) {
					i = n
					continue
				}
			}
			i++
		case strings.HasPrefix(src[i:], delim):
			end := i
			i += len(delim)
			flush(end, i)
			used = i
			if importFile && postgresProtocol(kind) && len(out) > 0 && isPGCopyFromStdin(out[len(out)-1]) {
				return out, used, delim
			}
		case c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v':
			i++
		case !hasSQL && c >= utf8.RuneSelf:
			r, size := utf8.DecodeRuneInString(src[i:])
			hasSQL = !unicode.IsSpace(r)
			i += size
		default:
			hasSQL = true
			i++
		}
	}
	if final {
		flush(n, n)
		used = n
	}
	return out, used, delim
}

func isSQLQuote(kind string, c byte) bool {
	return c == '\'' || c == '"' || (c == '`' && (kind == MySQL || kind == SQLite || kind == ClickHouse)) ||
		(c == '[' && (kind == SQLite || kind == SQLServer))
}

func skipQuoted(kind, s string, i int) int {
	q := s[i]
	if q == '[' {
		end, _ := scanBracketIdent(s, i, kind == SQLServer)
		return end
	}
	if q == '\'' && postgresProtocol(kind) {
		end, _ := scanPGQuotedString(s, i, false)
		return end
	}
	bs := kind == ClickHouse || (kind == MySQL && q != '`')
	end, _ := scanQuotedString(s, i, q, bs)
	return end
}

// dollarTag $$ 或 $tag$。
func dollarTag(s string) (string, bool) {
	for j := 1; j < len(s); j++ {
		c := s[j]
		if c == '$' {
			return s[:j+1], true
		}
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || (j > 1 && c >= '0' && c <= '9') || c >= 0x80) {
			return "", false
		}
	}
	return "", false
}

// isPGCopyFromStdin 判断语句是否为 PostgreSQL 的 COPY ... FROM STDIN（如 pg_dump 默认格式）。
func isPGCopyFromStdin(stmt string) bool {
	s := stripComments(Postgres, stmt)
	var prev string
	first := ""
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\'' || c == '"' {
			i = skipQuoted(Postgres, s, i)
			prev = ""
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '(' || c == ')' || c == ',' {
			i++
			continue
		}
		start := i
		for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' && s[i] != '(' && s[i] != ')' && s[i] != ',' && s[i] != '\'' && s[i] != '"' {
			i++
		}
		tok := strings.ToUpper(s[start:i])
		if first == "" {
			if tok != "COPY" {
				return false
			}
			first = tok
		} else if prev == "FROM" && tok == "STDIN" {
			return true
		}
		prev = tok
	}
	return false
}

// FirstWord 语句的第一个关键字（大写，跳过注释和左括号）。
// 直接按方言流式扫描首词，零整句词法分配，保持与 lexSQL 100% 一致的方言语义（含 MySQL 可执行注释返回空串）。
func FirstWord(kind, stmt string) string {
	n := len(stmt)
	for i := 0; i < n; {
		c := stmt[i]
		// 1. ASCII 空白
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v' {
			i++
			continue
		}
		// 2. 行注释：--、#（MySQL/ClickHouse）、//（ClickHouse/Dameng）
		if c == '-' && i+1 < n && stmt[i+1] == '-' && (kind != MySQL || isMySQLLineComment(stmt, i)) {
			j := lineCommentStop(kind, stmt[i+2:])
			if j < 0 {
				return ""
			}
			i = i + 2 + j
			continue
		}
		if c == '#' && (kind == MySQL || kind == ClickHouse) {
			j := strings.IndexByte(stmt[i+1:], '\n')
			if j < 0 {
				return ""
			}
			i = i + 1 + j
			continue
		}
		if c == '/' && i+1 < n && stmt[i+1] == '/' && (kind == ClickHouse || kind == Dameng) {
			j := lineCommentStop(kind, stmt[i+2:])
			if j < 0 {
				return ""
			}
			i = i + 2 + j
			continue
		}
		// 3. 块注释 /* ... */（MySQL 可执行注释 /*! / /*M! / /*T! 与 lexSQL 一致直接返回空串）
		if c == '/' && i+1 < n && stmt[i+1] == '*' {
			if isExecutableBlockComment(kind, stmt[i:]) {
				return ""
			}
			if nestedBlockComment(kind) {
				depth := 1
				j := i + 2
				for j < n && depth > 0 {
					if stmt[j] == '/' && j+1 < n && stmt[j+1] == '*' {
						depth++
						j += 2
						continue
					}
					if stmt[j] == '*' && j+1 < n && stmt[j+1] == '/' {
						depth--
						j += 2
						continue
					}
					j++
				}
				i = j
				continue
			}
			j := strings.Index(stmt[i+2:], "*/")
			if j < 0 {
				return ""
			}
			i = i + 2 + j + 2
			continue
		}
		// 4. 左括号继续向内查找首关键字
		if c == '(' {
			i++
			continue
		}
		// 5. PostgreSQL / Kingbase C 风格转义字符串 E'...' / e'...' 与 Kingbase / Dameng Q-quote 不是关键字
		if postgresProtocol(kind) && (c == 'E' || c == 'e') && i+1 < n && stmt[i+1] == '\'' {
			return ""
		}
		if _, ok := oracleQQuotePos(kind, stmt, i); ok {
			return ""
		}
		// 6. ASCII 关键字 / 标识符词
		if isSQLWordStartByte(c) {
			j := i + 1
			for j < n {
				if stmt[j] < utf8.RuneSelf {
					if !isSQLWordContByte(kind, stmt[j]) {
						break
					}
					j++
				} else {
					r, sz := utf8.DecodeRuneInString(stmt[j:])
					if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && r != '_' {
						break
					}
					j += sz
				}
			}
			return strings.ToUpper(stmt[i:j])
		}
		// 7. 非 ASCII 空白或 Unicode 词首
		if c >= utf8.RuneSelf {
			r, sz := utf8.DecodeRuneInString(stmt[i:])
			if unicode.IsSpace(r) {
				i += sz
				continue
			}
			if unicode.IsLetter(r) || unicode.IsMark(r) {
				j := i + sz
				for j < n {
					if stmt[j] < utf8.RuneSelf {
						if !isSQLWordContByte(kind, stmt[j]) {
							break
						}
						j++
					} else {
						r2, sz2 := utf8.DecodeRuneInString(stmt[j:])
						if !unicode.IsLetter(r2) && !unicode.IsDigit(r2) && !unicode.IsMark(r2) && r2 != '_' {
							break
						}
						j += sz2
					}
				}
				return strings.ToUpper(stmt[i:j])
			}
		}
		return ""
	}
	return ""
}

var readOnlyWords = map[string]bool{"SELECT": true, "SHOW": true, "DESC": true, "DESCRIBE": true, "EXPLAIN": true,
	"WITH": true, "VALUES": true, "TABLE": true, "USE": true, "HELP": true}

// IsReadOnly 只读连接能执行的语句（另外还放在只读事务里执行，WITH … DELETE 这类会被数据库拒绝）。
func IsReadOnly(kind, stmt string) bool {
	w := FirstWord(kind, stmt)
	if w == "USE" && postgresProtocol(kind) {
		return false
	}
	return readOnlyWords[w]
}

// Writes src 里会改动数据库的语句（不是 SELECT、SHOW 这类只读开头的）：记审计用。
func Writes(kind, src string) []string {
	var out []string
	for _, s := range Split(kind, src) {
		if FirstWord(kind, s) != "" && queryWrite(kind, s) {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

// returnsRows 这种语句会返回结果集。
func returnsRows(kind, stmt string) bool {
	switch FirstWord(kind, stmt) {
	case "SELECT", "SHOW", "DESC", "DESCRIBE", "EXPLAIN", "WITH", "VALUES", "TABLE", "HELP", "CALL", "CHECK", "ANALYZE", "OPTIMIZE", "REPAIR", "CHECKSUM":
		return true
	}
	// PostgreSQL / Kingbase：INSERT … RETURNING
	return postgresProtocol(kind) && reReturning.MatchString(stmtFlat(kind, stmt))
}

var reReturning = regexp.MustCompile(`\bRETURNING\b`)

// reModify 会改数据的关键字（判断 WITH 里有没有 INSERT、UPDATE……用）
var reModify = regexp.MustCompile(`\b(INSERT|UPDATE|DELETE|MERGE|REPLACE)\b`)

// stoppable 读够行数后可以让数据库停下的语句：只读的查询。INSERT … RETURNING、带 DELETE 的 WITH 这类
// 停下来会少改数据，要等它执行完。
func stoppable(kind, stmt string) bool {
	switch FirstWord(kind, stmt) {
	case "SELECT", "SHOW", "TABLE", "VALUES", "DESC", "DESCRIBE":
		return true
	case "WITH":
		return !reModify.MatchString(stmtFlat(kind, stmt))
	}
	return false
}

// QueryOptions 执行查询的选项。
type QueryOptions struct {
	Session string // 查询窗口的会话 ID
	Max     int    // 每条语句最多返回的行数
	// Stop 出错后不再执行后面的语句
	Stop            bool
	ContinueOnError bool // 显式允许写入批次在语句失败后继续，Stop 优先
}

// Query 执行一段 SQL（可以有多条语句），每条一个结果。
func (cl *Client) Query(ctx context.Context, dbName, src string, o QueryOptions) ([]Result, error) {
	kind := cl.Conn.Kind
	if cl.Conn.ReadOnly && (adapterSQL(kind) || cl.isTiDB()) {
		return cl.readOnlySQLQuery(ctx, dbName, src, o)
	}
	stmts := Split(kind, src)
	if len(stmts) == 0 {
		return nil, errors.New("没有要执行的语句")
	}
	if cl.Conn.ReadOnly {
		for _, s := range stmts {
			if !IsReadOnly(kind, s) {
				return nil, fmt.Errorf("这个连接设成了只读，只能执行 SELECT、SHOW 这类查询：%s", firstLine(s))
			}
		}
	}
	if o.Max <= 0 {
		o.Max = 1000
	}
	conn, sess, release, skippedPing, err := cl.acquireSessionRef(ctx, o.Session, dbName)
	if err != nil {
		return nil, err
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			release()
		}
	}
	defer releaseOnce()
	id := ""
	if sess != nil {
		id = sess.id
	} else {
		id = cl.connID(ctx, conn)
	}
	out := make([]Result, 0, len(stmts))
	hasWrite := false
	for _, s := range stmts {
		if queryWrite(kind, s) {
			hasWrite = true
			break
		}
	}
	stop := o.Stop || (hasWrite && !o.ContinueOnError)
	var dropSess *session
	// 单条查询中的函数或视图也可能改写 search_path。比较解析前后的服务端状态。
	invalidThrough := -1
	for i, s := range stmts {
		checkScope := sess != nil && postgresProtocol(kind) && stoppable(kind, s) && pgTxStatus(conn) == 'I'
		var before string
		if checkScope {
			before = pgReplayScope(ctx, conn)
		}
		r, rawErr := cl.runOne(ctx, conn, dbName, id, s, o.Max)
		// 跳过前置 Ping 后如果首句因长连接已断开而失败：先在持锁期间摘除旧会话，再解锁并关闭底层连接，杜绝竞态与死锁。
		if i == 0 && skippedPing && o.Session != "" && rawErr != nil && ctx.Err() == nil && isConnError(rawErr) {
			retry := !hasWrite && !sess.stateful
			if sess.stateful {
				r.Error = errSessionExpired.Error() + "：" + r.Error
			}
			oldConn := cl.detachSessionIf(o.Session, sess)
			releaseOnce()
			if oldConn != nil {
				_ = oldConn.Close()
			}
			sess = nil
			if retry {
				if conn2, sess2, release2, _, err2 := cl.acquireSessionRef(ctx, o.Session, dbName); err2 == nil {
					conn, sess, release, released, skippedPing = conn2, sess2, release2, false, false
					id = sess.id
					if checkScope {
						before = pgReplayScope(ctx, conn)
					}
					r, rawErr = cl.runOne(ctx, conn, dbName, id, s, o.Max)
				}
			}
		}
		if sess != nil && rawErr == nil {
			switch FirstWord(kind, s) {
			case "BEGIN", "START", "SAVEPOINT":
				sess.stateful = true
			default:
				if mutatesSessionState(kind, s) {
					sess.stateful = true
				}
			}
		}
		if checkScope && rawErr == nil && len(r.Columns) > 0 {
			if before == "" || pgTxStatus(conn) != 'I' || before != pgReplayScope(ctx, conn) {
				invalidThrough = i
				if sess != nil {
					sess.stateful = true
				}
			}
		}
		out = append(out, r)
		if ctx.Err() != nil || isConnError(rawErr) {
			// 取消时驱动会关掉这条连接：记录待清理会话，在释放 sess.mu 后移除。
			if o.Session != "" && sess != nil {
				dropSess = sess
			}
			break
		}
		if r.Error != "" && stop {
			break
		}
	}
	if hasWrite {
		cl.invalidateTableInfo(dbName)
	}
	rs, err := finishQuery(kind, stmts, out)
	if sess != nil && dropSess == nil && ctx.Err() == nil {
		// PostgreSQL / Kingbase 的用户函数可能隐式修改搜索路径，旧批次结果不能再重放。
		mutated := postgresProtocol(kind) || hasExplicitTransaction(rs)
		if !mutated {
			for _, r := range rs {
				if r.State == "success" && mutatesSessionState(kind, r.SQL) {
					mutated = true
					break
				}
			}
		}
		var delta uint64
		if mutated {
			delta = 1
		}
		rev := cl.bumpSessionRev(sess, delta)
		for i := range rs {
			if i <= invalidThrough {
				rs[i].CanExport = false
			}
			if rs[i].CanExport {
				rs[i].SessionRev = rev
			}
		}
		cl.touchSession(o.Session)
	}
	var closeDetached *sql.Conn
	if dropSess != nil {
		// 仍在持有会话锁时从 cl.sessions 摘除，再解锁关闭底层连接，彻底杜绝取消后立刻重跑复用待关连接的竞态。
		closeDetached = cl.detachSessionIf(o.Session, dropSess)
	}
	if o.Session == "" {
		// 临时调用没有窗口可以继续这笔事务或承载会话状态变更。
		// 对全部 SQL 方言统一丢弃物理连接，禁止 MySQL/PG/Kingbase/达梦/SQLite/ClickHouse/SQL Server
		// 的选库、SET、临时表或未结束事务污染 rolePlain 共享连接池。
		for i := range rs {
			if rs[i].Transaction == "pending" || rs[i].Transaction == "unknown" {
				rs[i].Transaction = "unknown"
			}
		}
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	releaseOnce()
	if closeDetached != nil {
		_ = closeDetached.Close()
	}
	return rs, err
}

func pgReplayScope(ctx context.Context, conn *sql.Conn) string {
	var scope string
	if err := conn.QueryRowContext(ctx, `SELECT pg_catalog.json_build_array(current_user,pg_catalog.current_setting('search_path'),pg_catalog.current_schemas(true))::text`).Scan(&scope); err != nil {
		return ""
	}
	return scope
}

func isConnError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) || errors.Is(err, mysql.ErrInvalidConn) {
		return true
	}
	s := strings.ToLower(err.Error())
	for _, sub := range []string{"bad connection", "invalid connection", "broken pipe", "closed pipe", "connection reset", "closed network connection", "unexpected eof", "server has gone away", "conn closed"} {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i > 0 {
		s = s[:i] + " …"
	}
	if len(s) > 120 {
		s = s[:120] + " …"
	}
	return s
}

// runOne 执行一条语句。id 是这条连接在数据库里的编号：点了停止时让数据库停下这条语句；
// 查询读够 max 行时也让数据库停下（不然驱动会把剩下的结果全部读完再丢掉，表大时要传很久）。
func (cl *Client) runOne(ctx context.Context, conn *sql.Conn, dbName, id, stmt string, max int) (Result, error) {
	return cl.runOneOpts(ctx, conn, dbName, id, stmt, max, true)
}

func (cl *Client) runOneOpts(ctx context.Context, conn *sql.Conn, dbName, id, stmt string, max int, allowStop bool) (Result, error) {
	kind := cl.Conn.Kind
	start := time.Now()
	if id != "" {
		stop := context.AfterFunc(ctx, func() { cl.stopStmt(dbName, id) })
		defer stop()
	}
	r := Result{SQL: stmt}
	// PostgreSQL 在失败事务里执行 COMMIT 也能返回成功，实际执行的是回滚。
	if postgresProtocol(kind) && (FirstWord(kind, stmt) == "COMMIT" || FirstWord(kind, stmt) == "END") && pgTxStatus(conn) == 'E' {
		r.Transaction = "rolled_back"
	}
	fail := func(err error) (Result, error) {
		raw := err
		if isConnError(raw) || ctx.Err() != nil {
			r.Transaction = "unknown"
		}
		err = cl.explain(err)
		r.Error = err.Error()
		r.Code = ErrorCode(err)
		r.Ms = time.Since(start).Milliseconds()
		return r, raw
	}
	type querier interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}
	var q querier = conn
	var tx *sql.Tx
	if cl.Conn.ReadOnly {
		var err error
		tx, err = conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return fail(err)
		}
		defer tx.Rollback()
		q = tx
	}
	if returnsRows(kind, stmt) {
		canStop := allowStop && id != "" && stoppable(kind, stmt)
		// PostgreSQL / Kingbase：停下用户事务里的语句会让整个事务作废，先设保存点，停了以后退回到这里
		savepoint := canStop && tx == nil && postgresProtocol(kind) && pgInTx(conn)
		if savepoint {
			if _, err := conn.ExecContext(ctx, "SAVEPOINT ferry_more"); err != nil {
				savepoint, canStop = false, false
			}
		}
		rows, err := q.QueryContext(ctx, stmt)
		if err != nil {
			return fail(err)
		}
		if !allowStop && max <= 0 {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return fail(err)
			}
			r.Ms = time.Since(start).Milliseconds()
			return r, nil
		}
		cols, data, more, err := readRows(rows, max)
		stopped := more && canStop
		if stopped {
			cl.stopStmt(dbName, id)
		}
		rows.Close()
		if savepoint {
			if stopped {
				conn.ExecContext(ctx, "ROLLBACK TO SAVEPOINT ferry_more")
			}
			conn.ExecContext(ctx, "RELEASE SAVEPOINT ferry_more")
		}
		if err != nil {
			return fail(err)
		}
		r.Columns, r.Rows, r.More = cols, data, more
		if len(cols) == 0 {
			r.Rows = nil
			zero := int64(0)
			r.Affected = &zero
		}
	} else {
		res, err := q.ExecContext(ctx, stmt)
		if err != nil {
			return fail(err)
		}
		if n, err := res.RowsAffected(); err == nil {
			r.Affected = &n
		}
		if kind == MySQL {
			if id, err := res.LastInsertId(); err == nil && id > 0 {
				r.LastID = &id
			}
		}
	}
	r.Ms = time.Since(start).Milliseconds()
	return r, nil
}

// Exec 依次执行几条语句（结构设计、删表等确认过的改动），出错就停。
func (cl *Client) Exec(ctx context.Context, dbName string, stmts []string) ([]Result, error) {
	if cl.Conn.ReadOnly || cl.Conn.LimitedDesktop() {
		return nil, ErrReadOnly
	}
	conn, release, err := cl.Session(ctx, "", dbName)
	if err != nil {
		return nil, err
	}
	defer release()
	defer cl.invalidateTableInfo(dbName)
	id := cl.connID(ctx, conn)
	out := []Result{}
	for _, s := range stmts {
		r, _ := cl.runOne(ctx, conn, dbName, id, s, 100)
		out = append(out, r)
		if r.Error != "" || ctx.Err() != nil {
			break
		}
	}
	return out, nil
}

// ExecTx 在单个显式事务内依次执行多条语句（供 PostgreSQL 等支持事务性 DDL 的表设计路径使用）。
// 任一条语句失败或上下文取消时立即尝试 ROLLBACK：rolledBack 为 true 表示整批已干净回滚，
// 前序语句不会半截落地；若 ROLLBACK 失败则丢弃底层连接避免污染连接池并返回 rolledBack=false。
func (cl *Client) ExecTx(ctx context.Context, dbName string, stmts []string) ([]Result, bool, error) {
	if cl.Conn.ReadOnly || cl.Conn.LimitedDesktop() {
		return nil, false, ErrReadOnly
	}
	if len(stmts) == 0 {
		return []Result{}, false, nil
	}
	conn, release, err := cl.Session(ctx, "", dbName)
	if err != nil {
		return nil, false, err
	}
	defer release()
	defer cl.invalidateTableInfo(dbName)
	id := cl.connID(ctx, conn)
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		if ctx.Err() != nil || isConnError(err) {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		return nil, false, cl.explain(err)
	}
	rollback := func() bool {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, rbErr := conn.ExecContext(rbCtx, "ROLLBACK"); rbErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			return false
		}
		return true
	}
	out := make([]Result, 0, len(stmts))
	failed := false
	for _, s := range stmts {
		r, _ := cl.runOne(ctx, conn, dbName, id, s, 100)
		out = append(out, r)
		if r.Error != "" || ctx.Err() != nil {
			failed = true
			break
		}
	}
	if failed {
		rb := rollback()
		txState := "unknown"
		if rb {
			txState = "rolled_back"
		}
		for i := range out {
			out[i].Transaction = txState
		}
		if len(out) > 0 && out[len(out)-1].Error == "" && ctx.Err() != nil {
			return out, rb, cl.explain(ctx.Err())
		}
		return out, rb, nil
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		if ctx.Err() != nil || isConnError(err) {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			for i := range out {
				out[i].Transaction = "unknown"
			}
			return out, false, cl.explain(err)
		}
		rb := rollback()
		txState := "unknown"
		if rb {
			txState = "rolled_back"
		}
		for i := range out {
			out[i].Transaction = txState
		}
		return out, rb, cl.explain(err)
	}
	for i := range out {
		out[i].Transaction = "committed"
	}
	return out, false, nil
}
