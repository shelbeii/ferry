package dbx

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

type sqlTokKind int

const (
	tokSpace sqlTokKind = iota
	tokLineComment
	tokBlockComment
	tokSingleQuote
	tokDollarQuote
	tokIdentQuote
	tokWord
	tokOther
)

type sqlToken struct {
	Kind         sqlTokKind
	Start, End   int
	Text         string
	Executable   bool // MySQL / MariaDB / TiDB 可执行注释：/*! ... */、/*M! ... */、/*T! ... */
	Hint         bool // MySQL / TiDB 优化器提示注释：/*+ ... */
	QQuote       bool // KingbaseES / Dameng Oracle 兼容模式 Q-quote：q'...' / Q'...' / nq'...' / NQ'...'
	Unterminated bool
}

func nestedBlockComment(kind string) bool {
	return postgresProtocol(kind) || kind == SQLServer || kind == ClickHouse
}

func isExecutableBlockComment(kind, s string) bool {
	if kind != MySQL || len(s) < 3 || s[0] != '/' || s[1] != '*' {
		return false
	}
	if s[2] == '!' {
		return true
	}
	if len(s) >= 4 && s[3] == '!' && (s[2] == 'm' || s[2] == 'M' || s[2] == 't' || s[2] == 'T') {
		return true
	}
	return false
}

func isMySQLOptimizerHint(kind, s string) bool {
	return kind == MySQL && len(s) >= 3 && s[0] == '/' && s[1] == '*' && s[2] == '+'
}

func supportsOracleQQuote(kind string) bool {
	return kind == Kingbase || kind == Dameng
}

func oracleQQuotePos(kind, src string, i int) (int, bool) {
	if !supportsOracleQQuote(kind) || isPrevWordChar(kind, src, i) {
		return 0, false
	}
	n := len(src)
	if i+1 < n && (src[i] == 'q' || src[i] == 'Q') && src[i+1] == '\'' {
		return i + 1, true
	}
	if i+2 < n && (src[i] == 'n' || src[i] == 'N') && (src[i+1] == 'q' || src[i+1] == 'Q') && src[i+2] == '\'' {
		return i + 2, true
	}
	return 0, false
}

func oracleQQuoteClose(open rune) rune {
	switch open {
	case '[':
		return ']'
	case '(':
		return ')'
	case '{':
		return '}'
	case '<':
		return '>'
	default:
		return open
	}
}

func scanOracleQQuote(src string, quotePos int) (end int, unterminated bool) {
	n := len(src)
	delimPos := quotePos + 1
	if delimPos >= n {
		return n, true
	}
	openRune, delimSize := utf8.DecodeRuneInString(src[delimPos:])
	bodyStart := delimPos + delimSize
	closer := string(oracleQQuoteClose(openRune)) + "'"
	idx := strings.Index(src[bodyStart:], closer)
	if idx < 0 {
		return n, true
	}
	return bodyStart + idx + len(closer), false
}

func unquoteOracleQQuote(t string) string {
	quotePos := strings.IndexByte(t, '\'')
	if quotePos < 0 || quotePos+1 >= len(t) {
		return ""
	}
	openRune, delimSize := utf8.DecodeRuneInString(t[quotePos+1:])
	bodyStart := quotePos + 1 + delimSize
	if bodyStart > len(t) {
		return ""
	}
	closer := string(oracleQQuoteClose(openRune)) + "'"
	body := t[bodyStart:]
	if strings.HasSuffix(body, closer) {
		return body[:len(body)-len(closer)]
	}
	return body
}

func isMySQLLineComment(src string, i int) bool {
	if i+1 >= len(src) || src[i] != '-' || src[i+1] != '-' {
		return false
	}
	if i+2 >= len(src) {
		return true
	}
	c := src[i+2]
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' || c < 0x20 || c == 0x7f
}

// lineCommentStop 返回当前方言下 -- / // 行注释的终止位置：
// MySQL / ClickHouse / SQLite（tokenize.c）仅遇 \n 结束行注释；
// PostgreSQL / Kingbase / SQL Server / Dameng 遇 \r 或 \n 均结束注释。
func lineCommentStop(kind, s string) int {
	if kind == MySQL || kind == ClickHouse || kind == SQLite {
		return strings.IndexByte(s, '\n')
	}
	return strings.IndexAny(s, "\r\n")
}

func isSQLWordStartByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isSQLWordContByte(kind string, c byte) bool {
	if isSQLWordStartByte(c) || c >= '0' && c <= '9' {
		return true
	}
	if c == '$' && (postgresProtocol(kind) || kind == MySQL) {
		return true
	}
	return false
}

func isPrevWordChar(kind, src string, i int) bool {
	if i <= 0 {
		return false
	}
	prev := src[i-1]
	if prev < utf8.RuneSelf {
		return isSQLWordContByte(kind, prev)
	}
	r, _ := utf8.DecodeLastRuneInString(src[:i])
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '_'
}

// lexSQL 按方言把 SQL 拆成精确词法 token 流。
func lexSQL(kind, src string) []sqlToken {
	n := len(src)
	if n == 0 {
		return nil
	}
	out := make([]sqlToken, 0, min(n/6+4, 8192))
	for i := 0; i < n; {
		c := src[i]

		// 1. 空白
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v' {
			j := i + 1
			for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n' || src[j] == '\f' || src[j] == '\v') {
				j++
			}
			out = append(out, sqlToken{Kind: tokSpace, Start: i, End: j, Text: src[i:j]})
			i = j
			continue
		}

		// 2. 行注释：-- 与 MySQL/ClickHouse 的 #
		if c == '-' && i+1 < n && src[i+1] == '-' && (kind != MySQL || isMySQLLineComment(src, i)) {
			j := lineCommentStop(kind, src[i+2:])
			if j < 0 {
				j = n
			} else {
				j = i + 2 + j
			}
			out = append(out, sqlToken{Kind: tokLineComment, Start: i, End: j, Text: src[i:j]})
			i = j
			continue
		}
		if c == '#' && (kind == MySQL || kind == ClickHouse) {
			j := strings.IndexByte(src[i+1:], '\n')
			if j < 0 {
				j = n
			} else {
				j = i + 1 + j
			}
			out = append(out, sqlToken{Kind: tokLineComment, Start: i, End: j, Text: src[i:j]})
			i = j
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '/' && (kind == ClickHouse || kind == Dameng) {
			j := lineCommentStop(kind, src[i+2:])
			if j < 0 {
				j = n
			} else {
				j = i + 2 + j
			}
			out = append(out, sqlToken{Kind: tokLineComment, Start: i, End: j, Text: src[i:j]})
			i = j
			continue
		}

		// 3. 块注释 /* ... */（PG / Kingbase / SQLServer / ClickHouse 支持嵌套计数）
		if c == '/' && i+1 < n && src[i+1] == '*' {
			exec := isExecutableBlockComment(kind, src[i:])
			hint := isMySQLOptimizerHint(kind, src[i:])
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
				out = append(out, sqlToken{
					Kind:         tokBlockComment,
					Start:        i,
					End:          j,
					Text:         src[i:j],
					Executable:   exec,
					Hint:         hint,
					Unterminated: depth != 0,
				})
				i = j
				continue
			}
			j := strings.Index(src[i+2:], "*/")
			unterm := false
			if j < 0 {
				j = n
				unterm = true
			} else {
				j = i + 2 + j + 2
			}
			out = append(out, sqlToken{
				Kind:         tokBlockComment,
				Start:        i,
				End:          j,
				Text:         src[i:j],
				Executable:   exec,
				Hint:         hint,
				Unterminated: unterm,
			})
			i = j
			continue
		}

		// 4. KingbaseES / Dameng Oracle 兼容模式 Q-quote 字符串 q'...' / Q'...' / nq'...' / NQ'...'
		if quotePos, ok := oracleQQuotePos(kind, src, i); ok {
			j, unterm := scanOracleQQuote(src, quotePos)
			out = append(out, sqlToken{Kind: tokSingleQuote, Start: i, End: j, Text: src[i:j], QQuote: true, Unterminated: unterm})
			i = j
			continue
		}

		// 5. PostgreSQL / Kingbase C 风格转义字符串 E'...' / e'...'（含跨行续串 <xe>{quotecontinue}）
		if postgresProtocol(kind) && (c == 'E' || c == 'e') && i+1 < n && src[i+1] == '\'' && !isPrevWordChar(kind, src, i) {
			j, unterm := scanPGQuotedString(src, i+1, true)
			out = append(out, sqlToken{Kind: tokSingleQuote, Start: i, End: j, Text: src[i:j], Unterminated: unterm})
			i = j
			continue
		}

		// 5. 单引号字符串 '...'（PG / Kingbase 支持跨行续串 <xq>{quotecontinue}）
		if c == '\'' {
			var j int
			var unterm bool
			if postgresProtocol(kind) {
				j, unterm = scanPGQuotedString(src, i, false)
			} else {
				bs := kind == MySQL || kind == ClickHouse
				j, unterm = scanQuotedString(src, i, '\'', bs)
			}
			out = append(out, sqlToken{Kind: tokSingleQuote, Start: i, End: j, Text: src[i:j], Unterminated: unterm})
			i = j
			continue
		}

		// 6. 标识符引号："..."、`...`、[...]
		if c == '"' {
			bs := kind == MySQL || kind == ClickHouse
			j, unterm := scanQuotedString(src, i, '"', bs)
			out = append(out, sqlToken{Kind: tokIdentQuote, Start: i, End: j, Text: src[i:j], Unterminated: unterm})
			i = j
			continue
		}
		if c == '`' && (kind == MySQL || kind == SQLite || kind == ClickHouse) {
			bs := kind == ClickHouse
			j, unterm := scanQuotedString(src, i, '`', bs)
			out = append(out, sqlToken{Kind: tokIdentQuote, Start: i, End: j, Text: src[i:j], Unterminated: unterm})
			i = j
			continue
		}
		if c == '[' && (kind == SQLite || kind == SQLServer) {
			j, unterm := scanBracketIdent(src, i, kind == SQLServer)
			out = append(out, sqlToken{Kind: tokIdentQuote, Start: i, End: j, Text: src[i:j], Unterminated: unterm})
			i = j
			continue
		}

		// 7. 美元引号 $tag$...$tag$（PG / Kingbase / ClickHouse，仅在非标识符边界生效）
		if c == '$' && (postgresProtocol(kind) || kind == ClickHouse) && !isPrevWordChar(kind, src, i) {
			if tag, ok := dollarTag(src[i:]); ok {
				end := strings.Index(src[i+len(tag):], tag)
				if end >= 0 {
					j := i + len(tag) + end + len(tag)
					out = append(out, sqlToken{Kind: tokDollarQuote, Start: i, End: j, Text: src[i:j]})
					i = j
					continue
				}
				if postgresProtocol(kind) {
					out = append(out, sqlToken{Kind: tokDollarQuote, Start: i, End: n, Text: src[i:n], Unterminated: true})
					i = n
					continue
				}
			}
		}

		// 8. 关键字 / 标识符词
		if isSQLWordStartByte(c) {
			j := i + 1
			for j < n {
				if src[j] < utf8.RuneSelf {
					if !isSQLWordContByte(kind, src[j]) {
						break
					}
					j++
				} else {
					r, sz := utf8.DecodeRuneInString(src[j:])
					if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && r != '_' {
						break
					}
					j += sz
				}
			}
			out = append(out, sqlToken{Kind: tokWord, Start: i, End: j, Text: src[i:j]})
			i = j
			continue
		}
		if c >= utf8.RuneSelf {
			r, sz := utf8.DecodeRuneInString(src[i:])
			if unicode.IsSpace(r) {
				out = append(out, sqlToken{Kind: tokSpace, Start: i, End: i + sz, Text: src[i : i+sz]})
				i += sz
				continue
			}
			if unicode.IsLetter(r) || unicode.IsMark(r) {
				j := i + sz
				for j < n {
					if src[j] < utf8.RuneSelf {
						if !isSQLWordContByte(kind, src[j]) {
							break
						}
						j++
					} else {
						r2, sz2 := utf8.DecodeRuneInString(src[j:])
						if !unicode.IsLetter(r2) && !unicode.IsDigit(r2) && !unicode.IsMark(r2) && r2 != '_' {
							break
						}
						j += sz2
					}
				}
				out = append(out, sqlToken{Kind: tokWord, Start: i, End: j, Text: src[i:j]})
				i = j
				continue
			}
			out = append(out, sqlToken{Kind: tokOther, Start: i, End: i + sz, Text: src[i : i+sz]})
			i += sz
			continue
		}

		// 9. 其他单字节标点/数字
		out = append(out, sqlToken{Kind: tokOther, Start: i, End: i + 1, Text: src[i : i+1]})
		i++
	}
	return out
}

func scanQuotedString(src string, start int, quote byte, backslash bool) (end int, unterminated bool) {
	n := len(src)
	for j := start + 1; j < n; {
		c := src[j]
		if backslash && c == '\\' {
			if j+1 >= n {
				return n, true
			}
			j += 2
			continue
		}
		if c == quote {
			if j+1 < n && src[j+1] == quote {
				j += 2
				continue
			}
			return j + 1, false
		}
		j++
	}
	return n, true
}

func scanBracketIdent(src string, start int, doubledEscape bool) (end int, unterminated bool) {
	n := len(src)
	for j := start + 1; j < n; j++ {
		if src[j] != ']' {
			continue
		}
		if doubledEscape && j+1 < n && src[j+1] == ']' {
			j++
			continue
		}
		return j + 1, false
	}
	return n, true
}

// sqlLexInfo 单遍顶层词法扫描汇总结果，供 AI 查询/写校验复用同一份 []sqlToken，避免在大 SQL 上重复多次 lexSQL。
type sqlLexInfo struct {
	tokens       []sqlToken
	unterminated bool
	hasDirective bool
	hasOptHint   bool
	hasTopQQuote bool
}

func inspectTopLevelSQL(kind, src string) sqlLexInfo {
	tokens := lexSQL(kind, src)
	info := sqlLexInfo{tokens: tokens}
	for _, tok := range tokens {
		if tok.Unterminated {
			info.unterminated = true
		}
		if tok.Kind == tokBlockComment {
			if tok.Executable {
				info.hasDirective = true
			}
			if tok.Hint {
				info.hasOptHint = true
			}
		}
		if tok.QQuote {
			info.hasTopQQuote = true
		}
	}
	return info
}

// stmtFlatFromTokens 基于已词法化的 token 切片生成去掉注释、字符串与美元引号内容后的大写文本。
func stmtFlatFromTokens(tokens []sqlToken) string {
	var b strings.Builder
	for _, tok := range tokens {
		switch tok.Kind {
		case tokLineComment:
			b.WriteByte(' ')
		case tokBlockComment:
			if tok.Executable {
				b.WriteString(tok.Text)
			} else {
				b.WriteByte(' ')
			}
		case tokSingleQuote, tokDollarQuote:
			b.WriteString(" '' ")
		case tokIdentQuote:
			b.WriteString(` "" `)
		case tokSpace:
			b.WriteByte(' ')
		default:
			b.WriteString(tok.Text)
		}
	}
	return strings.Join(strings.Fields(strings.ToUpper(b.String())), " ")
}

// hasSQLDirective 判断语句是否包含 MySQL/MariaDB/TiDB 可执行注释指令（/*!、/*M!、/*T!）。
func hasSQLDirective(kind, src string) bool {
	if kind != MySQL {
		return false
	}
	for _, tok := range lexSQL(kind, src) {
		if tok.Kind == tokBlockComment && tok.Executable {
			return true
		}
	}
	return false
}

// hasMySQLOptimizerHint 判断语句是否包含 MySQL/TiDB 优化器提示注释（/*+ ... */）。
func hasMySQLOptimizerHint(src string) bool {
	for _, tok := range lexSQL(MySQL, src) {
		if tok.Kind == tokBlockComment && tok.Hint {
			return true
		}
	}
	return false
}

// hasOracleQQuote 递归检查 KingbaseES / Dameng 语句（含引号/美元引号内部动态 SQL，仅用于例程体深检）是否包含 Q-quote 字面量写法。
func hasOracleQQuote(kind, src string) bool {
	if !supportsOracleQQuote(kind) {
		return false
	}
	return hasOracleQQuoteDepth(kind, lexSQL(kind, src), 0)
}

func hasOracleQQuoteDepth(kind string, tokens []sqlToken, depth int) bool {
	for _, tok := range tokens {
		if tok.QQuote {
			return true
		}
	}
	if depth >= 16 {
		return false
	}
	for _, tok := range tokens {
		if tok.Kind == tokSingleQuote || tok.Kind == tokDollarQuote {
			inner := unquoteSQLToken(kind, tok)
			if inner != "" && hasOracleQQuoteDepth(kind, lexSQL(kind, inner), depth+1) {
				return true
			}
		}
	}
	return false
}

// hasUnterminatedSQL 判断语句是否存在未闭合的字符串、标识符或注释。
func hasUnterminatedSQL(kind, src string) bool {
	for _, tok := range lexSQL(kind, src) {
		if tok.Unterminated {
			return true
		}
	}
	return false
}

func unquoteSQLToken(kind string, tok sqlToken) string {
	t := tok.Text
	if len(t) < 2 {
		return t
	}
	switch tok.Kind {
	case tokIdentQuote:
		q := t[0]
		if q == '[' {
			inner := strings.TrimSuffix(t[1:], "]")
			if kind == SQLServer {
				return strings.ReplaceAll(inner, "]]", "]")
			}
			return inner
		}
		inner := t[1:]
		if len(inner) > 0 && inner[len(inner)-1] == q {
			inner = inner[:len(inner)-1]
		}
		if kind == ClickHouse {
			return decodeBackslashEscapesQuoted(inner, q)
		}
		if kind == MySQL && q == '"' {
			return decodeMySQLString(inner, '"')
		}
		qq := string([]byte{q, q})
		return strings.ReplaceAll(inner, qq, string(q))
	case tokSingleQuote:
		if tok.QQuote {
			return unquoteOracleQQuote(t)
		}
		if (t[0] == 'E' || t[0] == 'e') && len(t) >= 2 && t[1] == '\'' {
			return unquotePGQuotedString(t, 1, true)
		}
		if postgresProtocol(kind) {
			return unquotePGQuotedString(t, 0, false)
		}
		inner := t[1:]
		if len(inner) > 0 && inner[len(inner)-1] == '\'' {
			inner = inner[:len(inner)-1]
		}
		if kind == MySQL {
			return decodeMySQLString(inner, '\'')
		}
		if kind == ClickHouse {
			return decodeBackslashEscapesQuoted(inner, '\'')
		}
		return strings.ReplaceAll(inner, "''", "'")
	case tokDollarQuote:
		if tag, ok := dollarTag(t); ok {
			inner := strings.TrimPrefix(t, tag)
			inner = strings.TrimSuffix(inner, tag)
			return inner
		}
	}
	return t
}

func stripCommentsFromTokens(tokens []sqlToken, stripExecutable bool) string {
	var b strings.Builder
	for _, tok := range tokens {
		switch tok.Kind {
		case tokLineComment:
			b.WriteByte(' ')
		case tokBlockComment:
			if tok.Executable && !stripExecutable {
				b.WriteString(tok.Text)
			} else {
				b.WriteByte(' ')
			}
		default:
			b.WriteString(tok.Text)
		}
	}
	return b.String()
}

func stripComments(kind, s string) string {
	return stripCommentsFromTokens(lexSQL(kind, s), false)
}

func stripAllComments(kind, s string) string {
	return stripCommentsFromTokens(lexSQL(kind, s), true)
}

// aiSQLText 供 AI 只读/写安全规则匹配的规范化大写文本：
// - 彻底剥离非可执行行/块注释（阻断 /*x*/ 插入函数名与括号或关键词之间）；
// - 剥离标识符引号并反转义（阻断 "pg_sleep"(1) / `mysql`.`user`）；
// - 保留并递归剥离单引号/美元引号内部文本中的注释与引号（确保 EXECUTE 'COPY ...' 与 $$ BEGIN COPY ... END $$ 被可靠拦下）。
func aiSQLText(kind, stmt string) string {
	return aiSQLTextFromTokens(kind, lexSQL(kind, stmt), 0)
}

func aiSQLTextFromTokens(kind string, tokens []sqlToken, depth int) string {
	var b strings.Builder
	for _, tok := range tokens {
		switch tok.Kind {
		case tokLineComment:
			b.WriteByte(' ')
		case tokBlockComment:
			if tok.Executable {
				inner := strings.TrimSuffix(tok.Text, "*/")
				if i := strings.IndexByte(inner, '!'); i >= 0 {
					inner = inner[i+1:]
				}
				b.WriteByte(' ')
				b.WriteString(inner)
				b.WriteByte(' ')
			} else if depth > 0 && tok.Unterminated {
				// 字符串/美元引号递归扫描时禁止静默吞掉未闭合 /* 后的文本，保留内部内容继续受安全规则审查
				b.WriteByte(' ')
				b.WriteString(strings.TrimPrefix(tok.Text, "/*"))
				b.WriteByte(' ')
			} else {
				b.WriteByte(' ')
			}
		case tokSpace:
			b.WriteByte(' ')
		case tokIdentQuote:
			b.WriteByte(' ')
			b.WriteString(unquoteSQLToken(kind, tok))
			b.WriteByte(' ')
		case tokSingleQuote:
			inner := unquoteSQLToken(kind, tok)
			b.WriteByte(' ')
			if inner != "" {
				if depth < 16 {
					b.WriteString(aiSQLTextFromTokens(kind, lexSQL(kind, inner), depth+1))
				} else {
					b.WriteString(stripAllComments(kind, inner))
				}
			}
			b.WriteByte(' ')
		case tokDollarQuote:
			inner := unquoteSQLToken(kind, tok)
			b.WriteByte(' ')
			if inner != "" {
				if depth < 16 {
					b.WriteString(aiSQLTextFromTokens(kind, lexSQL(kind, inner), depth+1))
				} else {
					b.WriteString(stripAllComments(kind, inner))
				}
			}
			b.WriteByte(' ')
		default:
			b.WriteString(tok.Text)
		}
	}
	text := strings.Join(strings.Fields(strings.ToUpper(b.String())), " ")
	if kind == Kingbase {
		return aiKingbasePrefix.ReplaceAllString(text, "PG_")
	}
	return text
}

// scanPGEscapeString 扫描 PostgreSQL / Kingbase 的 E'...' 及其后的跨行续串（<xe>{quotecontinue}）。
func scanPGEscapeString(src string, quotePos int) (int, bool) {
	return scanPGQuotedString(src, quotePos, true)
}

// scanPGQuotedString 扫描 PostgreSQL / Kingbase 的单引号或 E'...' 字符串及其后的跨行续串（<xq>/<xe>{quotecontinue}）：
// 只要中间空白/注释包含换行（\r 或 \n）并紧接下一段 '...'，PostgreSQL 词法器会将其拼为同一字面量。
func scanPGQuotedString(src string, quotePos int, backslash bool) (int, bool) {
	j, unterm := scanQuotedString(src, quotePos, '\'', backslash)
	if unterm {
		return j, true
	}
	n := len(src)
	for {
		k := j
		hasNL := false
		for k < n {
			c := src[k]
			if c == '\n' || c == '\r' {
				hasNL = true
				k++
				continue
			}
			if c == ' ' || c == '\t' || c == '\f' || c == '\v' {
				k++
				continue
			}
			if c == '-' && k+1 < n && src[k+1] == '-' {
				nl := strings.IndexAny(src[k:], "\r\n")
				if nl < 0 {
					k = n
				} else {
					hasNL = true
					k += nl + 1
				}
				continue
			}
			break
		}
		if !hasNL || k >= n || src[k] != '\'' {
			return j, false
		}
		j, unterm = scanQuotedString(src, k, '\'', backslash)
		if unterm {
			return j, true
		}
	}
}

func fromHexByte(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// hasPGUnicodeEscape 递归检查原文本、去注释文本以及 E'...' / '...' / $tag$...$tag$ 解码内容中是否包含 PG U&'...' / U&"..." 转义写法。
// 非 PostgreSQL 协议方言（MySQL/SQLite/SQLServer/ClickHouse/Dameng）不支持 U& 语法，直接跳过避免冗余扫描。
func hasPGUnicodeEscape(kind, src string) bool {
	if !postgresProtocol(kind) {
		return false
	}
	return hasPGUnicodeEscapeDepth(kind, src, lexSQL(kind, src), 0)
}

func hasPGUnicodeEscapeFromTokens(kind, src string, tokens []sqlToken) bool {
	if !postgresProtocol(kind) {
		return false
	}
	return hasPGUnicodeEscapeDepth(kind, src, tokens, 0)
}

func hasPGUnicodeEscapeDepth(kind, src string, tokens []sqlToken, depth int) bool {
	if reUnicodeEscape.MatchString(src) {
		return true
	}
	if reUnicodeEscape.MatchString(stripCommentsFromTokens(tokens, false)) {
		return true
	}
	if depth >= 16 {
		return false
	}
	for _, tok := range tokens {
		if tok.Kind == tokSingleQuote || tok.Kind == tokDollarQuote {
			inner := unquoteSQLToken(kind, tok)
			if inner != "" && hasPGUnicodeEscapeDepth(kind, inner, lexSQL(kind, inner), depth+1) {
				return true
			}
		}
	}
	return false
}

// decodeMySQLString 单遍解析 MySQL 字符串字面量中的反斜杠转义与双写引号。
func decodeMySQLString(inner string, quote byte) string {
	var b strings.Builder
	b.Grow(len(inner))
	n := len(inner)
	for i := 0; i < n; {
		c := inner[i]
		if c == '\\' && i+1 < n {
			switch inner[i+1] {
			case '0':
				b.WriteByte(0)
			case 'b':
				b.WriteByte('\b')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'Z':
				b.WriteByte(0x1a)
			case '%', '_':
				b.WriteByte('\\')
				b.WriteByte(inner[i+1])
			default:
				b.WriteByte(inner[i+1])
			}
			i += 2
			continue
		}
		if c == quote && i+1 < n && inner[i+1] == quote {
			b.WriteByte(quote)
			i += 2
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// decodeBackslashEscapes 完整反转义 PostgreSQL E'...' 与 ClickHouse 引号标识中的反斜杠转义（\n/\r/\t/\b/\f/\xHH/\uHHHH/\UHHHHHHHH/八进制），
// 防止把 \n/\t/\x50 误解为字面字母 n/t/x50 导致安全扫描关键字边界失效。
func decodeBackslashEscapes(s string) string {
	return decodeBackslashEscapesQuoted(s, 0)
}

func decodeBackslashEscapesQuoted(s string, quote byte) string {
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	for i := 0; i < n; {
		if quote != 0 && s[i] == quote && i+1 < n && s[i+1] == quote {
			b.WriteByte(quote)
			i += 2
			continue
		}
		if s[i] != '\\' || i+1 >= n {
			b.WriteByte(s[i])
			i++
			continue
		}
		next := s[i+1]
		switch next {
		case 'b':
			b.WriteByte('\b')
			i += 2
		case 'f':
			b.WriteByte('\f')
			i += 2
		case 'n':
			b.WriteByte('\n')
			i += 2
		case 'r':
			b.WriteByte('\r')
			i += 2
		case 't':
			b.WriteByte('\t')
			i += 2
		case 'x':
			if i+2 < n {
				if h1, ok := fromHexByte(s[i+2]); ok {
					val := h1
					adv := 3
					if i+3 < n {
						if h2, ok2 := fromHexByte(s[i+3]); ok2 {
							val = (val << 4) | h2
							adv = 4
						}
					}
					b.WriteByte(val)
					i += adv
					continue
				}
			}
			b.WriteByte(next)
			i += 2
		case 'u', 'U':
			want := 4
			if next == 'U' {
				want = 8
			}
			if i+2+want <= n {
				var r rune
				ok := true
				for k := 0; k < want; k++ {
					h, hok := fromHexByte(s[i+2+k])
					if !hok {
						ok = false
						break
					}
					r = (r << 4) | rune(h)
				}
				if ok && utf8.ValidRune(r) {
					b.WriteRune(r)
					i += 2 + want
					continue
				}
			}
			b.WriteByte(next)
			i += 2
		default:
			if next >= '0' && next <= '7' {
				var val uint16
				adv := 1
				for adv <= 3 && i+adv < n && s[i+adv] >= '0' && s[i+adv] <= '7' {
					val = (val << 3) | uint16(s[i+adv]-'0')
					adv++
				}
				b.WriteByte(byte(val))
				i += adv
			} else {
				b.WriteByte(next)
				i += 2
			}
		}
	}
	return b.String()
}

// unquotePGEscapeString 逐段反转义并拼接 PostgreSQL E'...' 跨行续串的所有字面量片段（避免跨段拼接产生非法 \x 合并）。
func unquotePGEscapeString(t string) string {
	return unquotePGQuotedString(t, 1, true)
}

func unquotePGQuotedString(t string, start int, backslash bool) string {
	var out strings.Builder
	i := start
	n := len(t)
	for i < n {
		if t[i] != '\'' {
			i++
			continue
		}
		i++ // 跳过开引号
		var chunk strings.Builder
		for i < n {
			if backslash && t[i] == '\\' && i+1 < n {
				chunk.WriteByte('\\')
				chunk.WriteByte(t[i+1])
				i += 2
				continue
			}
			if t[i] == '\'' {
				if i+1 < n && t[i+1] == '\'' {
					chunk.WriteByte('\'')
					i += 2
					continue
				}
				i++
				break
			}
			chunk.WriteByte(t[i])
			i++
		}
		if backslash {
			out.WriteString(decodeBackslashEscapes(chunk.String()))
		} else {
			out.WriteString(chunk.String())
		}
		// 跳过续串之间的空白与 -- 行注释直到下一段开引号（PG scan.l quotecontinue 不允许 /* */ 块注释）
		for i < n && t[i] != '\'' {
			if t[i] == '-' && i+1 < n && t[i+1] == '-' {
				nl := strings.IndexAny(t[i:], "\r\n")
				if nl < 0 {
					i = n
				} else {
					i += nl + 1
				}
				continue
			}
			i++
		}
	}
	return out.String()
}
