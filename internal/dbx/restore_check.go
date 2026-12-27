package dbx

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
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
	targets, hasCascade, err := scanRestoreDropTargetsWithProgress(ctx, kind, rd, func() { report(false) })
	if err != nil {
		return nil, err
	}
	report(true)
	res.HasCascade = hasCascade
	relCount := 0
	for _, t := range targets {
		if !t.isFunc {
			relCount++
		}
	}
	res.Targets = relCount
	if relCount == 0 {
		return res, nil
	}
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return nil, err
	}
	if kind == Postgres {
		deps, err := checkPGRestoreExternalDeps(ctx, db, targets)
		if err != nil {
			return nil, cl.explain(err)
		}
		res.ExternalDeps = deps
		return res, nil
	}
	// USE 和显式限定名都可能将 DROP 指向另一库。逐库保留脚本内的删除顺序。
	byDB := map[string][]restoreTarget{}
	var databases []string
	for _, t := range targets {
		name := t.schema
		if name == "" {
			name = cl.databaseName(dbName)
		}
		if name == "" {
			return nil, fmt.Errorf("无法确定要删除 %s 的目标库，请先选择数据库", t.name)
		}
		if _, ok := byDB[name]; !ok {
			databases = append(databases, name)
		}
		byDB[name] = append(byDB[name], t)
	}
	for _, name := range databases {
		deps, err := checkMySQLRestoreExternalDeps(ctx, db, name, byDB[name], res)
		if err != nil {
			return nil, cl.explain(err)
		}
		res.ExternalDeps = append(res.ExternalDeps, deps...)
	}
	return res, nil
}

func scanRestoreDropTargets(ctx context.Context, kind string, rd io.Reader) ([]restoreTarget, bool, error) {
	return scanRestoreDropTargetsWithProgress(ctx, kind, rd, nil)
}

func scanRestoreDropTargetsWithProgress(ctx context.Context, kind string, rd io.Reader, tick func()) ([]restoreTarget, bool, error) {
	seen := map[string]bool{}
	var targets []restoreTarget
	hasCascade := false
	fkOff := false
	var activeDB string
	// 旧版单表转储会在关闭外键检查后重建子表。重新打开检查不会追溯验证数据。
	var uncheckedParents []MigrationTable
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
			fw := FirstWord(kind, stmt)
			if kind == MySQL && fw == "USE" {
				activeDB = ""
				for _, tok := range lexSQL(kind, stmt) {
					if tok.Kind == tokSpace || tok.Kind == tokLineComment || tok.Kind == tokBlockComment || strings.EqualFold(tok.Text, "USE") {
						continue
					}
					activeDB, _ = unquoteRestoreIdent(kind, tok)
					break
				}
				if activeDB == "" {
					semanticErr = fmt.Errorf("无法确定 USE 语句的目标库")
					return false
				}
				continue
			}
			if kind == MySQL && fw == "SET" {
				// 仅信任明确关闭检查的独立语句，兼容有循环依赖的整库快照。
				flat := strings.Join(strings.Fields(stmtFlat(kind, stmt)), "")
				if strings.Contains(flat, "FOREIGN_KEY_CHECKS") {
					fkOff = flat == "SETFOREIGN_KEY_CHECKS=0" || flat == "SETSESSIONFOREIGN_KEY_CHECKS=0" || flat == "SET@@SESSION.FOREIGN_KEY_CHECKS=0"
				}
			}
			if kind == MySQL && fkOff && fw == "CREATE" {
				uncheckedParents = append(uncheckedParents, mysqlRestoreParents(stmt, activeDB)...)
			}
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
						targets = append(targets, fn)
					}
				}
				continue
			}
			if fw != "DROP" {
				continue
			}
			parsed, cascade := parseDropStatementTargets(kind, stmt, defaultSchema)
			if cascade && kind == Postgres {
				hasCascade = true
			}
			for _, t := range parsed {
				t.fkChecksDisabled = fkOff
				if kind == MySQL && t.schema == "" {
					t.schema = activeDB
				}
				prefix := "r\x00"
				if t.isFunc {
					prefix = "f\x00"
				}
				key := prefix + t.schema + "\x00" + t.name
				if !seen[key] {
					seen[key] = true
					targets = append(targets, t)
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
		return nil, hasCascade, semanticErr
	}
	if err != nil {
		return nil, hasCascade, restoreScanError{err: err}
	}
	if ioErr != nil {
		return nil, hasCascade, restoreScanError{err: ioErr}
	}
	if ctx.Err() != nil {
		return nil, hasCascade, restoreScanError{err: ctx.Err()}
	}
	if len(targets) > 0 {
		for _, parent := range uncheckedParents {
			if !seen["r\x00"+parent.Schema+"\x00"+parent.Name] {
				return nil, hasCascade, fmt.Errorf("脚本关闭了外键检查，但未包含父表 %s，无法安全还原，请同时选择父表", parent.String())
			}
		}
	}
	return targets, hasCascade, nil
}

func mysqlRestoreParents(stmt, db string) []MigrationTable {
	var tokens []sqlToken
	for _, tok := range lexSQL(MySQL, stmt) {
		switch tok.Kind {
		case tokSpace, tokLineComment, tokBlockComment:
			continue
		}
		tokens = append(tokens, tok)
	}
	if len(tokens) < 3 || !strings.EqualFold(tokens[1].Text, "TABLE") {
		return nil
	}
	var refs []MigrationTable
	for i, tok := range tokens {
		if tok.Kind != tokWord || !strings.EqualFold(tok.Text, "REFERENCES") || i+1 >= len(tokens) {
			continue
		}
		name, ok := unquoteRestoreIdent(MySQL, tokens[i+1])
		if !ok {
			continue
		}
		ref := MigrationTable{Schema: db, Name: name}
		if i+3 < len(tokens) && tokens[i+2].Text == "." {
			ref.Schema = name
			ref.Name, _ = unquoteRestoreIdent(MySQL, tokens[i+3])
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
	for _, tok := range lexSQL(kind, stmt) {
		switch tok.Kind {
		case tokSpace, tokLineComment, tokBlockComment:
			continue
		default:
			toks = append(toks, tok)
		}
	}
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

func checkMySQLRestoreExternalDeps(ctx context.Context, db *sql.DB, dbName string, targets []restoreTarget, res *RestoreCheckResult) ([]RestoreDependency, error) {
	caseInsensitive := false
	var lctn int
	if err := db.QueryRowContext(ctx, "SELECT @@lower_case_table_names").Scan(&lctn); err != nil {
		return nil, err
	} else if lctn != 0 {
		caseInsensitive = true
	}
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
