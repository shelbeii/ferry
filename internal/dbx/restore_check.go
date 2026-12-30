package dbx

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// RestoreDependency 描述库内不在本次备份中、但依赖被还原目标的外部对象。
type RestoreDependency struct {
	Kind   string `json:"kind"`   // view | materialized_view | foreign_key | function | inherited_table | sequence_default
	Object string `json:"object"` // 外部对象名（如 public.v_new 或 public.orders_new.fk_parent）
	Target string `json:"target"` // 被依赖的还原目标（如 public.parents）
	Detail string `json:"detail,omitempty"`
}

// RestoreCheckResult 还原 SQL 文件前的外部依赖预检结果。
type RestoreCheckResult struct {
	HasCascade   bool                `json:"hasCascade,omitempty"`
	Targets      int                 `json:"targets"`
	Blocked      string              `json:"blocked,omitempty"` // 不可通过确认外部依赖跳过的冲突
	ExternalDeps []RestoreDependency `json:"externalDeps,omitempty"`
}

type restoreTarget struct {
	schema           string
	name             string
	isView           bool
	isFunc           bool
	fkChecksDisabled bool
}

// CheckRestoreSQL 扫描备份 SQL 文件中的 DROP 目标并查询目标库，找出可能受影响的外部视图或外部表外键。
func (cl *Client) CheckRestoreSQL(ctx context.Context, dbName, filePath string) (*RestoreCheckResult, error) {
	return cl.CheckRestoreSQLWithProgress(ctx, dbName, filePath, nil)
}

// CheckRestoreSQLWithProgress 同 CheckRestoreSQL，并在扫描大 SQL / .sql.gz 文件时按物理已读字节回报进度。
func (cl *Client) CheckRestoreSQLWithProgress(ctx context.Context, dbName, filePath string, onProgress func(done, total int64)) (*RestoreCheckResult, error) {
	kind := cl.Conn.Kind
	if kind != Postgres && kind != MySQL {
		return &RestoreCheckResult{}, nil
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return cl.checkRestoreFileWithProgress(ctx, dbName, f, onProgress)
}

// restoreScanError 标记预检阶段读取或解析 SQL 流失败，向调用方仅暴露固定脱敏文案，并保留原始 Cause 供分类。
type restoreScanError struct {
	err error
}

func (e restoreScanError) Error() string {
	if _, label := (&ImportSQLStoppedError{Cause: e.err}).reason(); label != "" {
		return label
	}
	return "读取或解析 SQL 文件失败"
}

func (e restoreScanError) Unwrap() error { return e.err }

func (cl *Client) checkRestoreFile(ctx context.Context, dbName string, f *os.File) (*RestoreCheckResult, error) {
	return cl.checkRestoreFileWithProgress(ctx, dbName, f, nil)
}

func (cl *Client) checkRestoreFileWithProgress(ctx context.Context, dbName string, f *os.File, onProgress func(done, total int64)) (*RestoreCheckResult, error) {
	kind := cl.Conn.Kind
	res := &RestoreCheckResult{}
	var totalSize int64
	if st, err := f.Stat(); err == nil && st.Size() > 0 {
		totalSize = st.Size()
	}
	rd, err := openSQLReader(f)
	if err != nil {
		return nil, restoreScanError{err: err}
	}
	if rd.gz != nil {
		defer rd.gz.Close()
	}
	var lastReport time.Time
	report := func(force bool) {
		if onProgress == nil || totalSize <= 0 {
			return
		}
		if !force && time.Since(lastReport) < 200*time.Millisecond {
			return
		}
		lastReport = time.Now()
		done := rd.rawBytes()
		if force || done > totalSize {
			done = totalSize
		}
		onProgress(done, totalSize)
	}
	scan, err := scanRestoreFileWithProgress(ctx, kind, rd, func() { report(false) })
	if err != nil {
		return nil, err
	}
	report(true)
	res.HasCascade = scan.hasCascade
	relCount := 0
	droppedTableCount := 0
	for _, t := range scan.targets {
		if !t.isFunc {
			relCount++
			if !t.isView {
				droppedTableCount++
			}
		}
	}
	res.Targets = relCount
	if kind == MySQL && len(scan.uncheckedParents) > 0 && droppedTableCount == 0 && len(scan.createdTables) == 0 {
		// 脚本在关闭外键检查时定义了外键约束，但既未删除也未创建任何表，必不可能包含父表。
		return nil, fmt.Errorf("脚本关闭了外键检查，但未包含父表 %s，无法安全还原，请同时选择父表", scan.uncheckedParents[0].String())
	}
	if relCount == 0 && len(scan.uncheckedParents) == 0 {
		return res, nil
	}
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return nil, err
	}
	if kind == Postgres {
		deps, err := checkPGRestoreExternalDeps(ctx, db, scan.targets)
		if err != nil {
			return nil, cl.explain(err)
		}
		res.ExternalDeps = deps
		return res, nil
	}
	caseInsensitive, err := mysqlLowerCaseTableNames(ctx, db)
	if err != nil {
		return nil, cl.explain(err)
	}
	defaultDB := cl.databaseName(dbName)
	if err := validateMySQLUncheckedParents(scan.targets, scan.createdTables, scan.uncheckedParents, defaultDB, caseInsensitive); err != nil {
		return nil, err
	}
	if relCount == 0 {
		return res, nil
	}
	normDB := func(s string) string {
		if caseInsensitive {
			return strings.ToLower(s)
		}
		return s
	}
	// USE 和显式限定名都可能将 DROP 指向另一库。逐库保留脚本内的删除顺序。
	byDB := map[string][]restoreTarget{}
	dbDisplay := map[string]string{}
	var databases []string
	for _, t := range scan.targets {
		name := t.schema
		if name == "" {
			name = defaultDB
		}
		if name == "" {
			return nil, fmt.Errorf("无法确定要删除 %s 的目标库，请先选择数据库", t.name)
		}
		key := normDB(name)
		if _, ok := byDB[key]; !ok {
			databases = append(databases, key)
			dbDisplay[key] = name
		}
		byDB[key] = append(byDB[key], t)
	}
	for _, key := range databases {
		deps, err := checkMySQLRestoreExternalDepsWithCase(ctx, db, dbDisplay[key], byDB[key], caseInsensitive, res)
		if err != nil {
			return nil, cl.explain(err)
		}
		res.ExternalDeps = append(res.ExternalDeps, deps...)
	}
	return res, nil
}

type restoreScanResult struct {
	targets          []restoreTarget
	createdTables    []MigrationTable
	hasCascade       bool
	uncheckedParents []MigrationTable
}

func scanRestoreDropTargets(ctx context.Context, kind string, rd io.Reader) ([]restoreTarget, bool, error) {
	return scanRestoreDropTargetsWithProgress(ctx, kind, rd, nil)
}

func scanRestoreDropTargetsWithProgress(ctx context.Context, kind string, rd io.Reader, tick func()) ([]restoreTarget, bool, error) {
	scan, err := scanRestoreFileWithProgress(ctx, kind, rd, tick)
	if err != nil {
		return nil, scan.hasCascade, err
	}
	if kind == MySQL {
		if err := validateMySQLUncheckedParents(scan.targets, scan.createdTables, scan.uncheckedParents, "", false); err != nil {
			return nil, scan.hasCascade, err
		}
	}
	return scan.targets, scan.hasCascade, nil
}

func scanRestoreFileWithProgress(ctx context.Context, kind string, rd io.Reader, tick func()) (restoreScanResult, error) {
	seen := map[string]bool{}
	var res restoreScanResult
	fkOff := false
	savedFKEnabled := map[string]bool{}
	var activeDB string
	// 旧版单表转储会在关闭外键检查后重建子表。重新打开检查不会追溯验证数据。
	var semanticErr error
	var ioErr error
	defaultSchema := "public"
	var read int64
	var copyBuf []byte
	err := eachStatementWithCopy(ctx, kind, rd, 1<<20, &read, func(stmts []string, _ []int64) bool {
		if tick != nil {
			tick()
		}
		for _, stmt := range stmts {
			if ctx.Err() != nil {
				return false
			}
			if kind == MySQL {
				fw := mysqlFirstWord(stmt)
				switch fw {
				case "USE", "SET", "CREATE", "ALTER", "DROP":
				default:
					continue
				}
				toks := mysqlScanTokens(stmt)
				if len(toks) == 0 || toks[0].Kind != tokWord {
					continue
				}
				switch fw {
				case "USE":
					activeDB = ""
					if len(toks) >= 2 {
						activeDB, _ = unquoteRestoreIdent(MySQL, toks[1])
					}
					if activeDB == "" {
						semanticErr = fmt.Errorf("无法确定 USE 语句的目标库")
						return false
					}
					continue
				case "SET":
					fkOff = applyMySQLForeignKeyChecksSet(toks, fkOff, savedFKEnabled)
					continue
				case "CREATE":
					if created, ok := mysqlRestoreCreatedTableFromTokens(toks, activeDB); ok {
						key := "c\x00" + created.Schema + "\x00" + created.Name
						if !seen[key] {
							seen[key] = true
							res.createdTables = append(res.createdTables, created)
						}
					}
					if fkOff {
						res.uncheckedParents = append(res.uncheckedParents, mysqlRestoreParentsFromTokens(toks, activeDB)...)
					}
					continue
				case "ALTER":
					if fkOff {
						res.uncheckedParents = append(res.uncheckedParents, mysqlRestoreParentsFromTokens(toks, activeDB)...)
					}
					continue
				case "DROP":
					parsed, _ := parseDropTokens(MySQL, toks, defaultSchema)
					for _, t := range parsed {
						t.fkChecksDisabled = fkOff
						if t.schema == "" {
							t.schema = activeDB
						}
						key := "r\x00" + t.schema + "\x00" + t.name
						if !seen[key] {
							seen[key] = true
							res.targets = append(res.targets, t)
						}
					}
					continue
				}
				continue
			}
			fw := FirstWord(kind, stmt)
			if kind == Postgres && fw == "SET" {
				if s := parsePGSearchPathFirst(stmt); s != "" {
					defaultSchema = s
				}
				continue
			}
			if kind == Postgres && fw == "CREATE" {
				for _, fn := range parseCreateFuncTargets(stmt, defaultSchema) {
					key := "f\x00" + fn.schema + "\x00" + fn.name
					if !seen[key] {
						seen[key] = true
						res.targets = append(res.targets, fn)
					}
				}
				continue
			}
			if fw != "DROP" {
				continue
			}
			parsed, cascade := parseDropStatementTargets(kind, stmt, defaultSchema)
			if cascade && kind == Postgres {
				res.hasCascade = true
			}
			for _, t := range parsed {
				prefix := "r\x00"
				if t.isFunc {
					prefix = "f\x00"
				}
				key := prefix + t.schema + "\x00" + t.name
				if !seen[key] {
					seen[key] = true
					res.targets = append(res.targets, t)
				}
			}
		}
		return true
	}, func(_ string, data io.Reader, _ func() int64) bool {
		if copyBuf == nil {
			copyBuf = make([]byte, 256<<10)
		}
		for {
			if ctx.Err() != nil {
				return false
			}
			_, rerr := data.Read(copyBuf)
			if tick != nil {
				tick()
			}
			if rerr == io.EOF {
				return ctx.Err() == nil
			}
			if rerr != nil {
				ioErr = rerr
				return false
			}
		}
	})
	if semanticErr != nil {
		return res, semanticErr
	}
	if err != nil {
		return res, restoreScanError{err: err}
	}
	if ioErr != nil {
		return res, restoreScanError{err: ioErr}
	}
	if ctx.Err() != nil {
		return res, restoreScanError{err: ctx.Err()}
	}
	return res, nil
}

func validateMySQLUncheckedParents(targets []restoreTarget, createdTables, uncheckedParents []MigrationTable, defaultDB string, caseInsensitive bool) error {
	if len(uncheckedParents) == 0 {
		return nil
	}
	norm := func(s string) string {
		if caseInsensitive {
			return strings.ToLower(s)
		}
		return s
	}
	covered := make(map[string]bool, len(targets)+len(createdTables))
	for _, t := range targets {
		if t.isView || t.isFunc {
			continue
		}
		schema := t.schema
		if schema == "" {
			schema = defaultDB
		}
		covered[norm(schema)+"\x00"+norm(t.name)] = true
	}
	for _, t := range createdTables {
		schema := t.Schema
		if schema == "" {
			schema = defaultDB
		}
		covered[norm(schema)+"\x00"+norm(t.Name)] = true
	}
	for _, parent := range uncheckedParents {
		schema := parent.Schema
		if schema == "" {
			schema = defaultDB
		}
		if !covered[norm(schema)+"\x00"+norm(parent.Name)] {
			return fmt.Errorf("脚本关闭了外键检查，但未包含父表 %s，无法安全还原，请同时选择父表", parent.String())
		}
	}
	return nil
}

// mysqlFirstWord 流式检查 MySQL 语句的首个关键字（大写），零整句词法分配：
// 跳过空白、普通行/块注释，并展开 /*! / /*M! / /*T! 可执行注释头部（含可选版本号数字）。
func mysqlFirstWord(stmt string) string {
	w, _ := mysqlFirstWordIn(stmt, false)
	return w
}

func mysqlFirstWordIn(s string, inExec bool) (word string, sawToken bool) {
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		// 1. ASCII 空白
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v' {
			i++
			continue
		}
		// 2. 行注释：-- 与 #
		if c == '-' && i+1 < n && s[i+1] == '-' && isMySQLLineComment(s, i) {
			j := strings.IndexByte(s[i+2:], '\n')
			if j < 0 {
				return "", false
			}
			i = i + 2 + j + 1
			continue
		}
		if c == '#' {
			j := strings.IndexByte(s[i+1:], '\n')
			if j < 0 {
				return "", false
			}
			i = i + 1 + j + 1
			continue
		}
		// 3. 块注释 /* ... */（非嵌套）；顶层遇到 /*! / /*M! / /*T! 时展开首词
		if c == '/' && i+1 < n && s[i+1] == '*' {
			endRel := strings.Index(s[i+2:], "*/")
			blockEnd := n
			hasClose := false
			if endRel >= 0 {
				blockEnd = i + 2 + endRel + 2
				hasClose = true
			}
			if !inExec && isExecutableBlockComment(MySQL, s[i:blockEnd]) {
				k := i + 2
				if k < blockEnd && (s[k] == 'm' || s[k] == 'M' || s[k] == 't' || s[k] == 'T') {
					k++
				}
				if k < blockEnd && s[k] == '!' {
					k++
				}
				for k < blockEnd && s[k] >= '0' && s[k] <= '9' {
					k++
				}
				innerEnd := blockEnd
				if hasClose {
					innerEnd -= 2
				}
				if k < innerEnd {
					if w, hit := mysqlFirstWordIn(s[k:innerEnd], true); hit {
						return w, true
					}
				}
			}
			if !hasClose {
				return "", false
			}
			i = blockEnd
			continue
		}
		// 4. ASCII 关键字
		if isSQLWordStartByte(c) {
			j := i + 1
			for j < n {
				if s[j] < utf8.RuneSelf {
					if !isSQLWordContByte(MySQL, s[j]) {
						break
					}
					j++
				} else {
					r, sz := utf8.DecodeRuneInString(s[j:])
					if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && r != '_' {
						break
					}
					j += sz
				}
			}
			return upperMySQLKeyword(s[i:j]), true
		}
		// 5. 非 ASCII 空白或 Unicode 词首
		if c >= utf8.RuneSelf {
			r, sz := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) {
				i += sz
				continue
			}
			if unicode.IsLetter(r) || unicode.IsMark(r) {
				j := i + sz
				for j < n {
					if s[j] < utf8.RuneSelf {
						if !isSQLWordContByte(MySQL, s[j]) {
							break
						}
						j++
					} else {
						r2, sz2 := utf8.DecodeRuneInString(s[j:])
						if !unicode.IsLetter(r2) && !unicode.IsDigit(r2) && !unicode.IsMark(r2) && r2 != '_' {
							break
						}
						j += sz2
					}
				}
				return strings.ToUpper(s[i:j]), true
			}
			return "", true
		}
		// 6. 首 token 非关键字词（与 toks[0].Kind != tokWord 保持一致）
		return "", true
	}
	return "", false
}

func upperMySQLKeyword(w string) string {
	switch len(w) {
	case 3:
		if strings.EqualFold(w, "USE") {
			return "USE"
		}
		if strings.EqualFold(w, "SET") {
			return "SET"
		}
	case 4:
		if strings.EqualFold(w, "DROP") {
			return "DROP"
		}
		if strings.EqualFold(w, "LOCK") {
			return "LOCK"
		}
	case 5:
		if strings.EqualFold(w, "ALTER") {
			return "ALTER"
		}
	case 6:
		if strings.EqualFold(w, "CREATE") {
			return "CREATE"
		}
		if strings.EqualFold(w, "INSERT") {
			return "INSERT"
		}
		if strings.EqualFold(w, "UNLOCK") {
			return "UNLOCK"
		}
		if strings.EqualFold(w, "SELECT") {
			return "SELECT"
		}
		if strings.EqualFold(w, "DELETE") {
			return "DELETE"
		}
		if strings.EqualFold(w, "UPDATE") {
			return "UPDATE"
		}
	case 7:
		if strings.EqualFold(w, "REPLACE") {
			return "REPLACE"
		}
	}
	return strings.ToUpper(w)
}

func mysqlRestoreCreatedTableFromTokens(tokens []sqlToken, activeDB string) (MigrationTable, bool) {
	if len(tokens) < 3 || !strings.EqualFold(tokens[0].Text, "CREATE") {
		return MigrationTable{}, false
	}
	idx := 1
	if strings.EqualFold(tokens[idx].Text, "TEMPORARY") {
		return MigrationTable{}, false
	}
	if !strings.EqualFold(tokens[idx].Text, "TABLE") {
		return MigrationTable{}, false
	}
	idx++
	if idx+2 < len(tokens) && strings.EqualFold(tokens[idx].Text, "IF") &&
		strings.EqualFold(tokens[idx+1].Text, "NOT") && strings.EqualFold(tokens[idx+2].Text, "EXISTS") {
		idx += 3
	}
	if idx >= len(tokens) {
		return MigrationTable{}, false
	}
	p1, ok := unquoteRestoreIdent(MySQL, tokens[idx])
	if !ok || p1 == "" {
		return MigrationTable{}, false
	}
	schema, name := activeDB, p1
	if idx+2 < len(tokens) && tokens[idx+1].Text == "." {
		if p2, ok2 := unquoteRestoreIdent(MySQL, tokens[idx+2]); ok2 && p2 != "" {
			schema, name = p1, p2
		}
	}
	return MigrationTable{Schema: schema, Name: name}, true
}

func unwrapMySQLExecComment(comment string) string {
	if !strings.HasPrefix(comment, "/*") {
		return ""
	}
	i := 2
	if i < len(comment) && (comment[i] == 'm' || comment[i] == 'M' || comment[i] == 't' || comment[i] == 'T') {
		i++
	}
	if i >= len(comment) || comment[i] != '!' {
		return ""
	}
	i++
	for i < len(comment) && comment[i] >= '0' && comment[i] <= '9' {
		i++
	}
	end := len(comment)
	if strings.HasSuffix(comment, "*/") {
		end -= 2
	}
	if i >= end {
		return ""
	}
	return comment[i:end]
}

// mysqlScanTokens 提取 MySQL 语句的有效词法单元，跳过普通注释并展开 /*! / /*M! / /*T! 可执行注释。
func mysqlScanTokens(stmt string) []sqlToken {
	var out []sqlToken
	for _, tok := range lexSQL(MySQL, stmt) {
		switch tok.Kind {
		case tokSpace, tokLineComment:
			continue
		case tokBlockComment:
			if tok.Executable {
				for _, itok := range lexSQL(MySQL, unwrapMySQLExecComment(tok.Text)) {
					if itok.Kind == tokSpace || itok.Kind == tokLineComment || itok.Kind == tokBlockComment {
						continue
					}
					out = append(out, itok)
				}
			}
		default:
			out = append(out, tok)
		}
	}
	return out
}

// applyMySQLForeignKeyChecksSet 按逗号解析 MySQL SET 赋值列表（含 mysqldump 可执行注释及多变量 SET），
// 跟踪 SESSION/LOCAL/默认作用域的 FOREIGN_KEY_CHECKS 与用户变量保存值（如 @OLD_FOREIGN_KEY_CHECKS）。
func applyMySQLForeignKeyChecksSet(tokens []sqlToken, fkOff bool, savedEnabled map[string]bool) bool {
	if len(tokens) < 2 || tokens[0].Kind != tokWord || !strings.EqualFold(tokens[0].Text, "SET") {
		return fkOff
	}
	rest := tokens[1:]
	if len(rest) > 0 && rest[len(rest)-1].Text == ";" {
		rest = rest[:len(rest)-1]
	}
	// 按顶层逗号拆分赋值项
	depth := 0
	start := 0
	process := func(item []sqlToken) {
		if len(item) == 0 {
			return
		}
		eq := -1
		rhsStart := -1
		d := 0
		for i := 0; i < len(item); i++ {
			switch item[i].Text {
			case "(":
				d++
			case ")":
				if d > 0 {
					d--
				}
			case ":":
				if d == 0 && i+1 < len(item) && item[i+1].Text == "=" {
					eq = i
					rhsStart = i + 2
				}
			case "=":
				if d == 0 {
					eq = i
					rhsStart = i + 1
				}
			}
			if eq >= 0 {
				break
			}
		}
		if eq <= 0 || rhsStart >= len(item) {
			return
		}
		lhs := item[:eq]
		rhs := item[rhsStart:]
		if userVar, ok := mysqlUserVarName(lhs); ok {
			if enabled, known := mysqlFKChecksRHS(rhs, fkOff, savedEnabled); known {
				savedEnabled[userVar] = enabled
			} else {
				delete(savedEnabled, userVar)
			}
			return
		}
		if isMySQLSessionFKChecksLHS(lhs) {
			if enabled, known := mysqlFKChecksRHS(rhs, fkOff, savedEnabled); known {
				fkOff = !enabled
			} else {
				fkOff = false
			}
		}
	}
	for i := 0; i < len(rest); i++ {
		switch rest[i].Text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		case ",":
			if depth == 0 {
				process(rest[start:i])
				start = i + 1
			}
		}
	}
	process(rest[start:])
	return fkOff
}

func mysqlUserVarName(toks []sqlToken) (string, bool) {
	if len(toks) != 2 || toks[0].Text != "@" {
		return "", false
	}
	switch toks[1].Kind {
	case tokWord, tokIdentQuote, tokSingleQuote:
		return strings.ToLower(unquoteSQLToken(MySQL, toks[1])), true
	}
	return "", false
}

func isMySQLSessionFKChecksLHS(toks []sqlToken) bool {
	if len(toks) == 0 {
		return false
	}
	identEQ := func(tok sqlToken, want string) bool {
		name, ok := unquoteRestoreIdent(MySQL, tok)
		return ok && strings.EqualFold(name, want)
	}
	// FOREIGN_KEY_CHECKS
	if len(toks) == 1 {
		return identEQ(toks[0], "FOREIGN_KEY_CHECKS")
	}
	// SESSION FOREIGN_KEY_CHECKS / LOCAL FOREIGN_KEY_CHECKS
	if len(toks) == 2 && toks[0].Kind == tokWord &&
		(strings.EqualFold(toks[0].Text, "SESSION") || strings.EqualFold(toks[0].Text, "LOCAL")) {
		return identEQ(toks[1], "FOREIGN_KEY_CHECKS")
	}
	// @@FOREIGN_KEY_CHECKS
	if len(toks) == 3 && toks[0].Text == "@" && toks[1].Text == "@" {
		return identEQ(toks[2], "FOREIGN_KEY_CHECKS")
	}
	// @@SESSION.FOREIGN_KEY_CHECKS / @@LOCAL.FOREIGN_KEY_CHECKS
	if len(toks) == 5 && toks[0].Text == "@" && toks[1].Text == "@" &&
		toks[2].Kind == tokWord && (strings.EqualFold(toks[2].Text, "SESSION") || strings.EqualFold(toks[2].Text, "LOCAL")) &&
		toks[3].Text == "." {
		return identEQ(toks[4], "FOREIGN_KEY_CHECKS")
	}
	return false
}

// mysqlFKChecksRHS 解析 FOREIGN_KEY_CHECKS 赋值右值：返回 (是否开启外键检查, 是否可确定)。
func mysqlFKChecksRHS(toks []sqlToken, fkOff bool, savedEnabled map[string]bool) (bool, bool) {
	for len(toks) >= 2 && toks[0].Text == "(" && toks[len(toks)-1].Text == ")" {
		toks = toks[1 : len(toks)-1]
	}
	if len(toks) == 0 {
		return false, false
	}
	if isMySQLSessionFKChecksLHS(toks) {
		return !fkOff, true
	}
	if userVar, ok := mysqlUserVarName(toks); ok {
		if enabled, exists := savedEnabled[userVar]; exists {
			return enabled, true
		}
		return false, false
	}
	if len(toks) == 1 {
		raw := toks[0].Text
		if toks[0].Kind == tokSingleQuote || (toks[0].Kind == tokIdentQuote && strings.HasPrefix(raw, `"`)) {
			raw = unquoteSQLToken(MySQL, toks[0])
		}
		switch strings.ToUpper(strings.TrimSpace(raw)) {
		case "0", "OFF", "FALSE":
			return false, true
		case "1", "ON", "TRUE", "DEFAULT":
			return true, true
		}
	}
	return false, false
}

func mysqlRestoreParents(stmt, db string) []MigrationTable {
	return mysqlRestoreParentsFromTokens(mysqlScanTokens(stmt), db)
}

func mysqlRestoreParentsFromTokens(tokens []sqlToken, db string) []MigrationTable {
	if len(tokens) < 3 {
		return nil
	}
	idx := 1
	switch strings.ToUpper(tokens[0].Text) {
	case "CREATE":
		if strings.EqualFold(tokens[idx].Text, "TEMPORARY") {
			return nil
		}
		if !strings.EqualFold(tokens[idx].Text, "TABLE") {
			return nil
		}
		idx++
		if idx+2 < len(tokens) && strings.EqualFold(tokens[idx].Text, "IF") &&
			strings.EqualFold(tokens[idx+1].Text, "NOT") && strings.EqualFold(tokens[idx+2].Text, "EXISTS") {
			idx += 3
		}
	case "ALTER":
		if strings.EqualFold(tokens[idx].Text, "IGNORE") {
			idx++
		}
		if idx >= len(tokens) || !strings.EqualFold(tokens[idx].Text, "TABLE") {
			return nil
		}
		idx++
	default:
		return nil
	}
	// MySQL 中 CREATE/ALTER TABLE 指定了目标库名时，未限定的 REFERENCES 默认解析到该表所在库。
	refDefaultDB := db
	if idx+2 < len(tokens) && tokens[idx+1].Text == "." {
		if tblSchema, ok := unquoteRestoreIdent(MySQL, tokens[idx]); ok && tblSchema != "" {
			refDefaultDB = tblSchema
		}
	}
	var refs []MigrationTable
	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind != tokWord || !strings.EqualFold(tok.Text, "REFERENCES") || i+1 >= len(tokens) {
			continue
		}
		name, ok := unquoteRestoreIdent(MySQL, tokens[i+1])
		if !ok {
			continue
		}
		ref := MigrationTable{Schema: refDefaultDB, Name: name}
		if i+3 < len(tokens) && tokens[i+2].Text == "." {
			if tbl, ok2 := unquoteRestoreIdent(MySQL, tokens[i+3]); ok2 {
				ref.Schema = name
				ref.Name = tbl
			}
		}
		refs = append(refs, ref)
	}
	return refs
}

func parsePGSearchPathFirst(stmt string) string {
	var toks []sqlToken
	for _, tok := range lexSQL(Postgres, stmt) {
		switch tok.Kind {
		case tokSpace, tokLineComment, tokBlockComment:
			continue
		default:
			toks = append(toks, tok)
		}
	}
	i := 1
	if i < len(toks) && toks[i].Kind == tokWord && (strings.EqualFold(toks[i].Text, "LOCAL") || strings.EqualFold(toks[i].Text, "SESSION")) {
		i++
	}
	if i >= len(toks) || toks[i].Kind != tokWord || !strings.EqualFold(toks[i].Text, "search_path") {
		return ""
	}
	i++
	if i < len(toks) && (toks[i].Text == "=" || (toks[i].Kind == tokWord && strings.EqualFold(toks[i].Text, "TO"))) {
		i++
	}
	for i < len(toks) {
		if toks[i].Text == "," || toks[i].Text == ";" {
			i++
			continue
		}
		if toks[i].Kind == tokSingleQuote {
			s := strings.Trim(toks[i].Text, "'")
			if s != "" && !strings.HasPrefix(s, "$") {
				return s
			}
			i++
			continue
		}
		if name, ok := unquoteRestoreIdent(Postgres, toks[i]); ok && name != "" && !strings.EqualFold(name, "DEFAULT") && !strings.HasPrefix(name, "$") {
			return name
		}
		i++
	}
	return ""
}

func parseDropStatementTargets(kind, stmt, defaultSchema string) ([]restoreTarget, bool) {
	var toks []sqlToken
	if kind == MySQL {
		toks = mysqlScanTokens(stmt)
	} else {
		for _, tok := range lexSQL(kind, stmt) {
			switch tok.Kind {
			case tokSpace, tokLineComment, tokBlockComment:
				continue
			default:
				toks = append(toks, tok)
			}
		}
	}
	return parseDropTokens(kind, toks, defaultSchema)
}

func parseDropTokens(kind string, toks []sqlToken, defaultSchema string) ([]restoreTarget, bool) {
	if len(toks) < 3 || !strings.EqualFold(toks[0].Text, "DROP") {
		return nil, false
	}
	i := 1
	isView := false
	isFunc := false
	switch {
	case strings.EqualFold(toks[i].Text, "TABLE"):
		i++
	case strings.EqualFold(toks[i].Text, "VIEW"):
		isView = true
		i++
	case i+1 < len(toks) && strings.EqualFold(toks[i].Text, "MATERIALIZED") && strings.EqualFold(toks[i+1].Text, "VIEW"):
		isView = true
		i += 2
	case kind == Postgres && (strings.EqualFold(toks[i].Text, "FUNCTION") || strings.EqualFold(toks[i].Text, "PROCEDURE")):
		isFunc = true
		i++
	case i+1 < len(toks) && strings.EqualFold(toks[i].Text, "TEMPORARY") && strings.EqualFold(toks[i+1].Text, "TABLE"):
		return nil, false
	default:
		return nil, false
	}
	if i+1 < len(toks) && strings.EqualFold(toks[i].Text, "IF") && strings.EqualFold(toks[i+1].Text, "EXISTS") {
		i += 2
	}
	cascade := false
	var out []restoreTarget
	for i < len(toks) {
		if toks[i].Kind == tokWord {
			up := strings.ToUpper(toks[i].Text)
			if up == "CASCADE" {
				if kind == Postgres {
					cascade = true
				}
				break
			}
			if up == "RESTRICT" {
				break
			}
		}
		if toks[i].Text == "(" && isFunc {
			depth := 1
			i++
			for i < len(toks) && depth > 0 {
				if toks[i].Text == "(" {
					depth++
				} else if toks[i].Text == ")" {
					depth--
				}
				i++
			}
			continue
		}
		if toks[i].Text == "," || toks[i].Text == ";" {
			i++
			continue
		}
		p1, ok := unquoteRestoreIdent(kind, toks[i])
		if !ok {
			i++
			continue
		}
		i++
		schema, name := "", p1
		if i+1 < len(toks) && toks[i].Text == "." {
			if p2, ok2 := unquoteRestoreIdent(kind, toks[i+1]); ok2 {
				schema, name = p1, p2
				i += 2
			}
		}
		if kind == Postgres && schema == "" {
			if defaultSchema != "" {
				schema = defaultSchema
			} else {
				schema = "public"
			}
		}
		if name != "" {
			out = append(out, restoreTarget{schema: schema, name: name, isView: isView, isFunc: isFunc})
		}
	}
	return out, cascade
}

func parseCreateFuncTargets(stmt, defaultSchema string) []restoreTarget {
	var toks []sqlToken
	for _, tok := range lexSQL(Postgres, stmt) {
		switch tok.Kind {
		case tokSpace, tokLineComment, tokBlockComment:
			continue
		default:
			toks = append(toks, tok)
		}
	}
	if len(toks) < 3 || !strings.EqualFold(toks[0].Text, "CREATE") {
		return nil
	}
	i := 1
	if i+1 < len(toks) && strings.EqualFold(toks[i].Text, "OR") && strings.EqualFold(toks[i+1].Text, "REPLACE") {
		i += 2
	}
	if i >= len(toks) || !(strings.EqualFold(toks[i].Text, "FUNCTION") || strings.EqualFold(toks[i].Text, "PROCEDURE")) {
		return nil
	}
	i++
	if i >= len(toks) {
		return nil
	}
	p1, ok := unquoteRestoreIdent(Postgres, toks[i])
	if !ok {
		return nil
	}
	schema, name := "", p1
	if i+2 < len(toks) && toks[i+1].Text == "." {
		if p2, ok2 := unquoteRestoreIdent(Postgres, toks[i+2]); ok2 {
			schema, name = p1, p2
		}
	}
	if schema == "" {
		if defaultSchema != "" {
			schema = defaultSchema
		} else {
			schema = "public"
		}
	}
	if name == "" {
		return nil
	}
	return []restoreTarget{{schema: schema, name: name, isFunc: true}}
}

func unquoteRestoreIdent(kind string, tok sqlToken) (string, bool) {
	switch tok.Kind {
	case tokWord:
		if kind == Postgres {
			return strings.ToLower(tok.Text), true
		}
		return tok.Text, true
	case tokIdentQuote:
		t := tok.Text
		if len(t) < 2 {
			return "", false
		}
		q := t[0]
		if q == '"' {
			return strings.ReplaceAll(t[1:len(t)-1], `""`, `"`), true
		}
		if q == '`' {
			return strings.ReplaceAll(t[1:len(t)-1], "``", "`"), true
		}
		return "", false
	default:
		return "", false
	}
}

func checkPGRestoreExternalDeps(ctx context.Context, db *sql.DB, targets []restoreTarget) ([]RestoreDependency, error) {
	targetSet := make(map[string]bool, len(targets))
	funcSet := make(map[string]bool)
	schemas := make([]string, 0, len(targets))
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		s := t.schema
		if s == "" {
			s = "public"
		}
		if t.isFunc {
			funcSet[s+"\x00"+t.name] = true
			continue
		}
		targetSet[s+"\x00"+t.name] = true
		schemas = append(schemas, s)
		names = append(names, t.name)
	}
	if len(schemas) == 0 {
		return []RestoreDependency{}, nil
	}
	seen := map[string]bool{}
	var deps []RestoreDependency
	add := func(d RestoreDependency) {
		k := d.Kind + "\x00" + d.Object + "\x00" + d.Target
		if !seen[k] {
			seen[k] = true
			deps = append(deps, d)
		}
	}

	// 1. 外部视图与物化视图（含传递依赖 v2 -> v1 -> target）
	vrows, err := db.QueryContext(ctx, `WITH RECURSIVE targets AS (
		SELECT c.oid, n.nspname AS ts, c.relname AS tn
		FROM unnest($1::text[], $2::text[]) AS t(s, n)
		JOIN pg_namespace n ON n.nspname = t.s
		JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = t.n
	),
	view_deps(oid, nsp, rel, relkind, ts, tn, path) AS (
		SELECT dep_c.oid, dep_n.nspname, dep_c.relname, dep_c.relkind::text, targets.ts, targets.tn, ARRAY[targets.oid, dep_c.oid]
		FROM targets
		JOIN pg_depend d ON d.refobjid = targets.oid AND d.refclassid = 'pg_class'::regclass AND d.deptype = 'n'
		JOIN pg_rewrite rw ON rw.oid = d.objid AND d.classid = 'pg_rewrite'::regclass
		JOIN pg_class dep_c ON dep_c.oid = rw.ev_class AND dep_c.relkind IN ('v', 'm')
		JOIN pg_namespace dep_n ON dep_n.oid = dep_c.relnamespace
		WHERE dep_c.oid <> targets.oid
		UNION
		SELECT dep_c.oid, dep_n.nspname, dep_c.relname, dep_c.relkind::text, vd.ts, vd.tn, vd.path || dep_c.oid
		FROM view_deps vd
		JOIN pg_depend d ON d.refobjid = vd.oid AND d.refclassid = 'pg_class'::regclass AND d.deptype = 'n'
		JOIN pg_rewrite rw ON rw.oid = d.objid AND d.classid = 'pg_rewrite'::regclass
		JOIN pg_class dep_c ON dep_c.oid = rw.ev_class AND dep_c.relkind IN ('v', 'm')
		JOIN pg_namespace dep_n ON dep_n.oid = dep_c.relnamespace
		WHERE NOT (dep_c.oid = ANY(vd.path))
	)
	SELECT DISTINCT nsp, rel, relkind, ts, tn FROM view_deps ORDER BY 1, 2, 4, 5`, schemas, names)
	if err != nil {
		return nil, err
	}
	for vrows.Next() {
		var nsp, rel, relkind, ts, tn string
		if err := vrows.Scan(&nsp, &rel, &relkind, &ts, &tn); err != nil {
			vrows.Close()
			return nil, err
		}
		if targetSet[nsp+"\x00"+rel] {
			continue
		}
		kind := "view"
		if relkind == "m" {
			kind = "materialized_view"
		}
		add(RestoreDependency{Kind: kind, Object: nsp + "." + rel, Target: ts + "." + tn})
	}
	if err := vrows.Err(); err != nil {
		vrows.Close()
		return nil, err
	}
	vrows.Close()

	// 2. 外部表指向目标表的外键约束
	frows, err := db.QueryContext(ctx, `WITH targets AS (
		SELECT c.oid, n.nspname AS ts, c.relname AS tn
		FROM unnest($1::text[], $2::text[]) AS t(s, n)
		JOIN pg_namespace n ON n.nspname = t.s
		JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = t.n
	)
	SELECT DISTINCT cn.nspname, cc.relname, con.conname, targets.ts, targets.tn
	FROM targets
	JOIN pg_constraint con ON con.confrelid = targets.oid AND con.contype = 'f'
	JOIN pg_class cc ON cc.oid = con.conrelid
	JOIN pg_namespace cn ON cn.oid = cc.relnamespace
	ORDER BY 1, 2, 3, 4, 5`, schemas, names)
	if err != nil {
		return nil, err
	}
	for frows.Next() {
		var cn, cc, conname, ts, tn string
		if err := frows.Scan(&cn, &cc, &conname, &ts, &tn); err != nil {
			frows.Close()
			return nil, err
		}
		if targetSet[cn+"\x00"+cc] {
			continue
		}
		add(RestoreDependency{
			Kind:   "foreign_key",
			Object: fmt.Sprintf("%s.%s（外键 %s）", cn, cc, conname),
			Target: ts + "." + tn,
		})
	}
	if err := frows.Err(); err != nil {
		frows.Close()
		return nil, err
	}
	frows.Close()

	// 3. 外部继承/分区子表（pg_inherits）
	irows, err := db.QueryContext(ctx, `WITH targets AS (
		SELECT c.oid, n.nspname AS ts, c.relname AS tn
		FROM unnest($1::text[], $2::text[]) AS t(s, n)
		JOIN pg_namespace n ON n.nspname = t.s
		JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = t.n
	)
	SELECT DISTINCT cn.nspname, cc.relname, targets.ts, targets.tn
	FROM targets
	JOIN pg_inherits inh ON inh.inhparent = targets.oid
	JOIN pg_class cc ON cc.oid = inh.inhrelid
	JOIN pg_namespace cn ON cn.oid = cc.relnamespace
	ORDER BY 1, 2, 3, 4`, schemas, names)
	if err != nil {
		return nil, err
	}
	for irows.Next() {
		var cn, cc, ts, tn string
		if err := irows.Scan(&cn, &cc, &ts, &tn); err != nil {
			irows.Close()
			return nil, err
		}
		if targetSet[cn+"\x00"+cc] {
			continue
		}
		add(RestoreDependency{Kind: "inherited_table", Object: cn + "." + cc, Target: ts + "." + tn})
	}
	if err := irows.Err(); err != nil {
		irows.Close()
		return nil, err
	}
	irows.Close()

	// 4. 外部函数/存储过程（参数或返回值引用目标表/视图行类型）
	prows, err := db.QueryContext(ctx, `WITH targets AS (
		SELECT c.oid, n.nspname AS ts, c.relname AS tn
		FROM unnest($1::text[], $2::text[]) AS t(s, n)
		JOIN pg_namespace n ON n.nspname = t.s
		JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = t.n
	)
	SELECT DISTINCT pn.nspname, p.proname, targets.ts, targets.tn
	FROM targets
	JOIN pg_type ty ON ty.typrelid = targets.oid
	JOIN pg_depend dep ON dep.refobjid = ty.oid AND dep.refclassid = 'pg_type'::regclass AND dep.classid = 'pg_proc'::regclass
	JOIN pg_proc p ON p.oid = dep.objid
	JOIN pg_namespace pn ON pn.oid = p.pronamespace
	ORDER BY 1, 2, 3, 4`, schemas, names)
	if err != nil {
		return nil, err
	}
	for prows.Next() {
		var pn, proc, ts, tn string
		if err := prows.Scan(&pn, &proc, &ts, &tn); err != nil {
			prows.Close()
			return nil, err
		}
		if funcSet[pn+"\x00"+proc] {
			continue
		}
		add(RestoreDependency{Kind: "function", Object: pn + "." + proc, Target: ts + "." + tn})
	}
	if err := prows.Err(); err != nil {
		prows.Close()
		return nil, err
	}
	prows.Close()

	// 5. 外部表列默认值依赖目标表所属序列
	srows, err := db.QueryContext(ctx, `WITH targets AS (
		SELECT c.oid, n.nspname AS ts, c.relname AS tn
		FROM unnest($1::text[], $2::text[]) AS t(s, n)
		JOIN pg_namespace n ON n.nspname = t.s
		JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = t.n
	)
	SELECT DISTINCT cn.nspname, cc.relname, targets.ts, targets.tn
	FROM targets
	JOIN pg_depend sdep ON sdep.refobjid = targets.oid AND sdep.refclassid = 'pg_class'::regclass
		AND sdep.classid = 'pg_class'::regclass AND sdep.deptype IN ('a', 'i')
	JOIN pg_depend ddep ON ddep.refobjid = sdep.objid AND ddep.refclassid = 'pg_class'::regclass
		AND ddep.classid = 'pg_attrdef'::regclass
	JOIN pg_attrdef ad ON ad.oid = ddep.objid
	JOIN pg_class cc ON cc.oid = ad.adrelid
	JOIN pg_namespace cn ON cn.oid = cc.relnamespace
	ORDER BY 1, 2, 3, 4`, schemas, names)
	if err != nil {
		return nil, err
	}
	for srows.Next() {
		var cn, cc, ts, tn string
		if err := srows.Scan(&cn, &cc, &ts, &tn); err != nil {
			srows.Close()
			return nil, err
		}
		if targetSet[cn+"\x00"+cc] {
			continue
		}
		add(RestoreDependency{Kind: "sequence_default", Object: cn + "." + cc, Target: ts + "." + tn})
	}
	err = srows.Err()
	srows.Close()
	return deps, err
}

func mysqlLowerCaseTableNames(ctx context.Context, db *sql.DB) (bool, error) {
	var lctn int
	if err := db.QueryRowContext(ctx, "SELECT @@lower_case_table_names").Scan(&lctn); err != nil {
		return false, err
	}
	return lctn != 0, nil
}

func checkMySQLRestoreExternalDeps(ctx context.Context, db *sql.DB, dbName string, targets []restoreTarget, res *RestoreCheckResult) ([]RestoreDependency, error) {
	caseInsensitive, err := mysqlLowerCaseTableNames(ctx, db)
	if err != nil {
		return nil, err
	}
	return checkMySQLRestoreExternalDepsWithCase(ctx, db, dbName, targets, caseInsensitive, res)
}

func checkMySQLRestoreExternalDepsWithCase(ctx context.Context, db *sql.DB, dbName string, targets []restoreTarget, caseInsensitive bool, res *RestoreCheckResult) ([]RestoreDependency, error) {
	norm := func(s string) string {
		if caseInsensitive {
			return strings.ToLower(s)
		}
		return s
	}
	sameSchema := func(a, b string) bool {
		if caseInsensitive {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	targetSet := make(map[string]bool, len(targets))
	targetNames := make([]string, 0, len(targets))
	dropIndex := make(map[string]int)
	for i, t := range targets {
		k := norm(t.name)
		if !targetSet[k] {
			dropIndex[k] = i
			targetSet[k] = true
			targetNames = append(targetNames, t.name)
		}
	}
	if len(targetSet) == 0 {
		return []RestoreDependency{}, nil
	}
	seen := map[string]bool{}
	var deps []RestoreDependency
	add := func(d RestoreDependency) {
		k := d.Kind + "\x00" + d.Object + "\x00" + d.Target
		if !seen[k] {
			seen[k] = true
			deps = append(deps, d)
		}
	}

	// 1. 外部表指向目标表的外键约束
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT TABLE_SCHEMA, TABLE_NAME, CONSTRAINT_NAME, REFERENCED_TABLE_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE REFERENCED_TABLE_SCHEMA = ? AND REFERENCED_TABLE_NAME IS NOT NULL
		ORDER BY TABLE_SCHEMA, TABLE_NAME, CONSTRAINT_NAME`, dbName)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var childSchema, childTable, conName, refTable string
		if err := rows.Scan(&childSchema, &childTable, &conName, &refTable); err != nil {
			rows.Close()
			return nil, err
		}
		if !targetSet[norm(refTable)] {
			continue
		}
		if sameSchema(childSchema, dbName) && targetSet[norm(childTable)] {
			parent, child := dropIndex[norm(refTable)], dropIndex[norm(childTable)]
			if child > parent && !targets[parent].fkChecksDisabled && res.Blocked == "" {
				res.Blocked = fmt.Sprintf("目标库外键 %s 要求先删除子表 %s，再删除父表 %s，当前脚本顺序相反。请先在新库还原", conName, childTable, refTable)
			}
			continue
		}
		// 重新开启检查不会验证未包含在备份中的子表记录。
		if res.Blocked == "" {
			res.Blocked = fmt.Sprintf("外部依赖 %s.%s 的外键 %s 引用了 %s，无法安全覆盖父表。请在新库还原或先处理外键依赖", childSchema, childTable, conName, refTable)
		}
		obj := childTable
		if !sameSchema(childSchema, dbName) {
			obj = childSchema + "." + childTable
		}
		add(RestoreDependency{
			Kind:   "foreign_key",
			Object: fmt.Sprintf("%s（外键 %s）", obj, conName),
			Target: refTable,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	// 2. 外部视图依赖目标表/视图（优先查询 VIEW_TABLE_USAGE，旧版 MySQL 回退扫描 VIEWS.VIEW_DEFINITION）
	vrows, verr := db.QueryContext(ctx, `SELECT DISTINCT VIEW_SCHEMA, VIEW_NAME, TABLE_NAME
		FROM information_schema.VIEW_TABLE_USAGE
		WHERE TABLE_SCHEMA = ?
		ORDER BY VIEW_SCHEMA, VIEW_NAME, TABLE_NAME`, dbName)
	if verr == nil {
		for vrows.Next() {
			var vSchema, vName, refTable string
			if err := vrows.Scan(&vSchema, &vName, &refTable); err != nil {
				vrows.Close()
				return nil, err
			}
			if !targetSet[norm(refTable)] {
				continue
			}
			if sameSchema(vSchema, dbName) && targetSet[norm(vName)] {
				continue
			}
			obj := vName
			if !sameSchema(vSchema, dbName) {
				obj = vSchema + "." + vName
			}
			add(RestoreDependency{Kind: "view", Object: obj, Target: refTable})
		}
		verr = vrows.Err()
		vrows.Close()
		if verr != nil {
			return nil, verr
		}
		return deps, nil
	}
	// 回退：MySQL 5.7 等无 VIEW_TABLE_USAGE 视图时解析 information_schema.VIEWS
	frows, ferr := db.QueryContext(ctx, `SELECT TABLE_SCHEMA, TABLE_NAME, VIEW_DEFINITION
		FROM information_schema.VIEWS WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME`, dbName)
	if ferr != nil {
		return nil, ferr
	}
	defer frows.Close()
	for frows.Next() {
		var vSchema, vName, vDef string
		if err := frows.Scan(&vSchema, &vName, &vDef); err != nil {
			return nil, err
		}
		if sameSchema(vSchema, dbName) && targetSet[norm(vName)] {
			continue
		}
		for _, tname := range targetNames {
			if mentions(vDef, tname) {
				add(RestoreDependency{Kind: "view", Object: vName, Target: tname})
			}
		}
	}
	return deps, frows.Err()
}
