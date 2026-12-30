package dbx

// 导出成 SQL 文件（像 mysqldump / pg_dump 的简化版），用 Ferry 的「执行 SQL 文件」、mysql、psql 都能导回去：
//   - 数据在同一个快照里读（一个可重复读的只读事务）：导出时有人在写，表之间也对得上；
//   - 多行一条 INSERT（导入快）；计算列不导出（导回去时数据库自己算）；
//   - MySQL：表、数据、视图（按依赖顺序）、存储过程和函数、触发器（数据之后，导入时不触发）；先关外键检查；
//   - PostgreSQL：枚举类型、域类型、序列、函数、表、数据、序列的当前值、外键（数据之后加，表的先后不要紧）、视图、触发器。

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"
)

// DumpOptions 导出成 SQL 文件：表结构，或表结构和数据（像 Navicat 的「转储 SQL 文件」）。
type DumpOptions struct {
	Out           string
	Schema        string   // PostgreSQL：只导出这个模式里的（Tables 为空时）
	LiteralTables bool     // 对象树已经分开传模式和表名，不解析点号或引号
	Tables        []string // 为空时导出库（模式）里全部的表和视图，还有函数、存储过程、类型
	Data          bool     // 也导出数据（INSERT）
	Backup        bool     // 自动命名的本地备份要求完整且禁止覆盖
}

// stripMySQLDefiner 仅剥离 MySQL CREATE [OR REPLACE] [ALGORITHM=...] DEFINER=... 语句头部的 DEFINER 子句
// （含版本可执行注释 /*!50013 DEFINER=... */ 以及未加引号的 IP / 连字符 / 点分主机名与用户名），
// 绝不改写视图、触发器、存储过程或函数正文中的字符串字面量与注释。
func stripMySQLDefiner(def string) string {
	toks := lexSQL(MySQL, def)
	var sig []int
	for idx, tok := range toks {
		switch tok.Kind {
		case tokSpace, tokLineComment:
			continue
		case tokBlockComment:
			if tok.Executable {
				sig = append(sig, idx)
			}
			continue
		default:
			sig = append(sig, idx)
		}
	}
	if len(sig) < 2 || toks[sig[0]].Kind != tokWord || !strings.EqualFold(toks[sig[0]].Text, "CREATE") {
		return def
	}
	for k := 1; k < len(sig); k++ {
		tok := toks[sig[k]]
		if tok.Kind == tokBlockComment && tok.Executable {
			if stripped, changed := stripMySQLDefinerInExecComment(tok.Text); changed {
				if stripped == "" {
					cutEnd := tok.End
					for cutEnd < len(def) && (def[cutEnd] == ' ' || def[cutEnd] == '\t') {
						cutEnd++
					}
					return def[:tok.Start] + def[cutEnd:]
				}
				return def[:tok.Start] + stripped + def[tok.End:]
			}
			continue
		}
		if tok.Kind != tokWord {
			continue
		}
		up := strings.ToUpper(tok.Text)
		// 到达对象类型关键字后即为正文或对象名，停止查找
		if up == "VIEW" || up == "TRIGGER" || up == "PROCEDURE" || up == "FUNCTION" || up == "EVENT" {
			return def
		}
		if up != "DEFINER" {
			continue
		}
		if start, end, ok := matchMySQLDefinerRange(def, toks, sig, k); ok {
			for end < len(def) && (def[end] == ' ' || def[end] == '\t') {
				end++
			}
			return def[:start] + def[end:]
		}
	}
	return def
}

func stripMySQLDefinerInExecComment(comment string) (string, bool) {
	if !strings.HasPrefix(comment, "/*!") || !strings.HasSuffix(comment, "*/") {
		return comment, false
	}
	// 提取 /*!NNNNN 前缀与主体
	i := 3
	for i < len(comment)-2 && comment[i] >= '0' && comment[i] <= '9' {
		i++
	}
	prefix := comment[:i]
	body := comment[i : len(comment)-2]
	toks := lexSQL(MySQL, body)
	var sig []int
	for idx, tok := range toks {
		switch tok.Kind {
		case tokSpace, tokLineComment, tokBlockComment:
			continue
		default:
			sig = append(sig, idx)
		}
	}
	for k := 0; k < len(sig); k++ {
		tok := toks[sig[k]]
		if tok.Kind != tokWord {
			continue
		}
		up := strings.ToUpper(tok.Text)
		if up == "VIEW" || up == "TRIGGER" || up == "PROCEDURE" || up == "FUNCTION" || up == "EVENT" {
			return comment, false
		}
		if up != "DEFINER" {
			continue
		}
		if start, end, ok := matchMySQLDefinerRange(body, toks, sig, k); ok {
			for end < len(body) && (body[end] == ' ' || body[end] == '\t') {
				end++
			}
			rest := strings.TrimSpace(body[:start] + body[end:])
			if rest == "" {
				return "", true
			}
			return prefix + " " + rest + " */", true
		}
	}
	return comment, false
}

// matchMySQLDefinerRange 识别 DEFINER = CURRENT_USER[()] 或 DEFINER = user[@host]，
// 完整吞并由多 token 组成的未加引号主机/用户名（如 127.0.0.1、my-host.local、app-user、::1、%）。
func matchMySQLDefinerRange(src string, toks []sqlToken, sig []int, k int) (int, int, bool) {
	if k+2 >= len(sig) || toks[sig[k+1]].Text != "=" {
		return 0, 0, false
	}
	start := toks[sig[k]].Start
	endIdx := k + 2
	userTok := toks[sig[endIdx]]
	if userTok.Kind == tokWord && strings.EqualFold(userTok.Text, "CURRENT_USER") {
		if endIdx+2 < len(sig) && toks[sig[endIdx+1]].Text == "(" && toks[sig[endIdx+2]].Text == ")" {
			endIdx += 2
		}
		return start, toks[sig[endIdx]].End, true
	}
	// 吞并 user：带引号占 1 个 token；未加引号则吞并连续无空白 token 直到 '@' 或空白/注释
	if userTok.Kind != tokSingleQuote && userTok.Kind != tokIdentQuote {
		for endIdx+1 < len(sig) {
			cur := toks[sig[endIdx]]
			nxt := toks[sig[endIdx+1]]
			if nxt.Start != cur.End || nxt.Text == "@" || nxt.Text == ";" {
				break
			}
			endIdx++
		}
	}
	// 若后面紧跟（或隔空白跟）'@'，再吞并 host
	if endIdx+2 < len(sig) && toks[sig[endIdx+1]].Text == "@" {
		endIdx += 2
		hostTok := toks[sig[endIdx]]
		if hostTok.Kind != tokSingleQuote && hostTok.Kind != tokIdentQuote {
			for endIdx+1 < len(sig) {
				cur := toks[sig[endIdx]]
				nxt := toks[sig[endIdx+1]]
				if nxt.Start != cur.End || nxt.Text == ";" {
					break
				}
				endIdx++
			}
		}
	}
	return start, toks[sig[endIdx]].End, true
}

// 多行一条 INSERT：最多这么多行、这么长
const (
	insertRows  = 2000
	insertBytes = 1 << 20
)

type dumper struct {
	cl    *Client
	ctx   context.Context
	tx    *sql.Tx
	w     io.Writer
	kind  string
	db    string
	whole bool // 导出整个库（模式）：也导出函数、存储过程、类型
	// 直迁时在建表和写入之前判断目标对象能否原样复用。
	reuseMySQLObject func(kind, name, definition string) (bool, error)
	createOnly       bool // 库间迁移只新建对象，禁止替换目标对象。
	rows             int64
	progress         func(string)
	notes            []string // 导不了的（权限不够之类），写在文件末尾
}

func (d *dumper) printf(format string, a ...any) { fmt.Fprintf(d.w, format, a...) }

func (d *dumper) section(what, name string) {
	d.printf("-- ----------------------------\n-- %s %s\n-- ----------------------------\n", what, name)
}

const pgDumpLockBatchSize = 100

// pgDumpLockChunks 按 (Schema, Name) 确定性顺序筛出需要加 ACCESS SHARE 锁的表并分批，将 N 次 LOCK RTT 压缩为 ceil(N/batchSize) 次。
func pgDumpLockChunks(selected []Table, batchSize int) [][]Table {
	if batchSize <= 0 {
		batchSize = pgDumpLockBatchSize
	}
	lockOrder := make([]Table, 0, len(selected))
	for _, t := range selected {
		if t.Type != "table" || (t.relkind != "" && t.relkind != "r" && t.relkind != "p") {
			continue
		}
		lockOrder = append(lockOrder, t)
	}
	if len(lockOrder) == 0 {
		return nil
	}
	sort.Slice(lockOrder, func(i, j int) bool {
		if lockOrder[i].Schema != lockOrder[j].Schema {
			return lockOrder[i].Schema < lockOrder[j].Schema
		}
		return lockOrder[i].Name < lockOrder[j].Name
	})
	chunks := make([][]Table, 0, (len(lockOrder)+batchSize-1)/batchSize)
	for i := 0; i < len(lockOrder); i += batchSize {
		end := min(i+batchSize, len(lockOrder))
		chunks = append(chunks, lockOrder[i:end])
	}
	return chunks
}

func pgDumpLockSQL(chunk []Table) string {
	regs := make([]string, len(chunk))
	for i, t := range chunk {
		regs[i] = TableName(Postgres, "", t.Schema, t.Name)
	}
	return "LOCK TABLE " + strings.Join(regs, ", ") + " IN ACCESS SHARE MODE"
}

// Dump 导出结构（和数据）。
func (cl *Client) Dump(ctx context.Context, dbName string, o DumpOptions, progress func(msg string)) (*ExportResult, error) {
	kind := cl.Conn.Kind
	start := time.Now()
	all, err := cl.Tables(ctx, dbName)
	if err != nil {
		return nil, err
	}
	selected, err := resolveDumpNames(kind, o.Schema, o.Tables, all, o.LiteralTables, cl.databaseName(dbName))
	if err != nil {
		return nil, err
	}
	var tables, views []*TableInfo
	if kind != Postgres {
		for _, t := range selected {
			ti, err := cl.TableInfo(ctx, dbName, t.Schema, t.Name)
			if err != nil {
				return nil, err
			}
			if t.Type == "view" {
				views = append(views, ti)
			} else {
				tables = append(tables, ti)
			}
		}
		if len(tables)+len(views) == 0 {
			return nil, errors.New("没有要导出的表")
		}
	} else if len(selected) == 0 && len(o.Tables) > 0 {
		return nil, errors.New("没有要导出的表")
	}
	db, err := cl.pool(dbName, roleImport)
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
	if kind == MySQL {
		if _, err := conn.ExecContext(ctx, "SET SESSION time_zone = '+00:00'"); err != nil {
			return nil, cl.explain(err)
		}
	}
	// 同一个快照：可重复读的只读事务，第一次读之后看到的都是那一刻的数据
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, cl.explain(err)
	}
	defer tx.Rollback()
	if kind == Postgres {
		// 先在 REPEATABLE READ 事务冻结快照前按固定顺序批量对所有待导出表（relkind IN ('r','p')）加 ACCESS SHARE 锁，
		// 再在同一事务快照内读取表结构与检查表清单漂移，防止并发 DDL 导致结构与数据/触发器分裂。
		// 与 pg_dump 及 migrate_postgres.go 保持一致：不对物化视图（'m'）、外部表（'f'）或普通视图（'v'）执行 LOCK TABLE，
		// 避免 PostgreSQL 抛出 SQLSTATE 42809 导致备份事务中止。
		for _, chunk := range pgDumpLockChunks(selected, pgDumpLockBatchSize) {
			if _, err := tx.ExecContext(ctx, pgDumpLockSQL(chunk)); err != nil {
				// 仅在未取消且底层为 PostgreSQL SQLSTATE 42809（wrong_object_type，例如表被并发替换为视图/外部表）时，
				// 才进一步检查具体哪个对象不受支持；取消、断连、42P01 等错误统一经 cl.explain 透传。
				if ctx.Err() == nil && ErrorCode(err) == "42809" {
					if plainDB, dbErr := cl.DB(ctx, dbName); dbErr == nil {
						for _, t := range chunk {
							cerr := checkPGTable(ctx, plainDB, &TableInfo{Schema: t.Schema, Name: t.Name})
							if errors.Is(cerr, errPGUnsupportedTable) {
								return nil, fmt.Errorf("无法完整导出 %s，请使用 pg_dump 备份：%w", t.Name, cerr)
							}
							if ctx.Err() != nil || isConnError(cerr) {
								break
							}
						}
					}
				}
				return nil, cl.explain(err)
			}
		}
		if len(o.Tables) == 0 {
			if err := checkPGDumpTableListDrift(ctx, tx, cl.Conn.Kind == Kingbase, o.Schema, selected); err != nil {
				return nil, cl.explain(err)
			}
		}
		for _, t := range selected {
			ti, err := pgTableTx(ctx, tx, t.Schema, t.Name)
			if err != nil {
				return nil, cl.explain(err)
			}
			ti.Key = rowKey(ti)
			if ti.Type == "view" {
				views = append(views, ti)
			} else {
				if ti.pgNonOrdinary {
					return nil, fmt.Errorf("无法完整导出 %s，请使用 pg_dump 备份：%w", ti.Name, pgUnsupportedTableErr{schema: ti.Schema, name: ti.Name})
				}
				tables = append(tables, ti)
			}
		}
	}
	of, err := createOut(o.Out)
	if err != nil {
		return nil, err
	}
	of.exclusive = o.Backup
	dbName = cl.databaseName(dbName)
	d := &dumper{cl: cl, ctx: ctx, tx: tx, w: of.w, kind: kind, db: dbName, whole: len(o.Tables) == 0, progress: progress}
	what := "结构"
	if o.Data {
		what = "结构和数据"
	}
	d.printf("-- Ferry 导出的%s\n-- 连接：%s（%s）\n-- 库：%s\n-- 时间：%s\n-- 导入：Ferry「数据库」里右键库 →「执行 SQL 文件」，或者 mysql / psql\n\n",
		what, cl.Conn.Name, cl.Version, dbName, time.Now().Format("2006-01-02 15:04:05"))
	if kind == MySQL {
		err = d.mysql(tables, views, o.Data)
	} else {
		err = d.pg(tables, views, o.Data, o.Schema)
	}
	if err != nil {
		of.abort()
		return nil, cl.explain(err)
	}
	if err := checkDumpComplete(ctx, o, d.notes); err != nil {
		of.abort()
		return nil, err
	}
	if len(d.notes) > 0 {
		d.printf("\n-- 没导出的：\n")
		for _, n := range d.notes {
			// 对象名和数据库错误可能跨行，避免后续文字被当成 SQL 执行。
			d.printf("--   %s\n", strings.NewReplacer("\r", " ", "\n", "\n--   ").Replace(n))
		}
	}
	size, err := of.finish()
	if err != nil {
		return nil, err
	}
	return &ExportResult{Rows: d.rows, Tables: len(tables) + len(views), Bytes: size, Ms: time.Since(start).Milliseconds(), Out: o.Out, Omissions: d.notes}, nil
}

// ---------------------------------------------------------------- MySQL

func (d *dumper) mysql(tables, views []*TableInfo, data bool) error {
	// 剥离 NO_BACKSLASH_ESCAPES，确保导出文件里的反斜杠转义字面量在还原时不被重复转义。
	d.printf("SET NAMES utf8mb4;\nSET SESSION time_zone = '+00:00';\nSET SESSION sql_mode = CONCAT_WS(',', NULLIF(TRIM(BOTH ',' FROM REPLACE(CONCAT(',', @@session.sql_mode, ','), ',NO_BACKSLASH_ESCAPES,', ',')), ''), 'NO_AUTO_VALUE_ON_ZERO');\n")
	dropOrdered, hasCycle := mysqlTableDropOrder(tables)
	if !hasCycle && len(dropOrdered) > 0 {
		// 先在 FOREIGN_KEY_CHECKS 开启状态下按子表→父表逆依赖删表：
		// 若库中存在备份外新增的子表外键引用被还原父表，MySQL 会在改写前立即报错，避免产生孤儿行。
		d.printf("SET FOREIGN_KEY_CHECKS = 1;\n")
		for _, ti := range dropOrdered {
			d.printf("DROP TABLE IF EXISTS %s;\n", Quote(MySQL, ti.Name))
		}
		d.printf("SET FOREIGN_KEY_CHECKS = 0;\n\n")
	} else {
		d.printf("SET FOREIGN_KEY_CHECKS = 0;\n\n")
	}
	for _, ti := range tables {
		name := Quote(MySQL, ti.Name)
		d.section("表", ti.Name)
		if hasCycle {
			d.printf("DROP TABLE IF EXISTS %s;\n%s;\n\n", name, strings.TrimRight(strings.TrimSpace(ti.DDL), ";"))
		} else {
			d.printf("%s;\n\n", strings.TrimRight(strings.TrimSpace(ti.DDL), ";"))
		}
		if data {
			if err := d.data(ti, name, ""); err != nil {
				return err
			}
		}
	}
	if d.whole {
		if err := d.mysqlRoutines(); err != nil {
			return err
		}
	}
	for _, ti := range viewOrder(MySQL, views) {
		d.section("视图", ti.Name)
		ddl := stripMySQLDefiner(strings.TrimRight(strings.TrimSpace(ti.DDL), ";"))
		d.printf("DROP VIEW IF EXISTS %s;\n%s;\n\n", Quote(MySQL, ti.Name), ddl)
	}
	if err := d.mysqlTriggers(tables); err != nil {
		return err
	}
	d.printf("SET FOREIGN_KEY_CHECKS = 1;\n")
	return nil
}

// mysqlTableDropOrder 返回备份表内部的子表优先删除顺序；若备份表之间存在循环外键则返回 hasCycle=true。
func mysqlTableDropOrder(tables []*TableInfo) ([]*TableInfo, bool) {
	if len(tables) <= 1 {
		return append([]*TableInfo(nil), tables...), false
	}
	byName := make(map[string]*TableInfo, len(tables))
	byLower := make(map[string]*TableInfo, len(tables))
	for _, t := range tables {
		byName[t.Name] = t
		byLower[strings.ToLower(t.Name)] = t
	}
	// parent -> children（删表时 child 必须先于 parent）
	children := make(map[*TableInfo][]*TableInfo, len(tables))
	for _, child := range tables {
		for _, fk := range child.Foreign {
			ref := parseMySQLFKRefTable(fk.Def)
			if ref == "" {
				continue
			}
			parent := byName[ref]
			if parent == nil {
				parent = byLower[strings.ToLower(ref)]
			}
			if parent != nil && parent != child {
				children[parent] = append(children[parent], child)
			}
		}
	}
	var out []*TableInfo
	state := make(map[*TableInfo]int, len(tables)) // 0=unvisited, 1=visiting, 2=done
	hasCycle := false
	var visit func(*TableInfo)
	visit = func(t *TableInfo) {
		if state[t] == 2 {
			return
		}
		if state[t] == 1 {
			hasCycle = true
			return
		}
		state[t] = 1
		for _, ch := range children[t] {
			visit(ch)
		}
		state[t] = 2
		out = append(out, t)
	}
	for _, t := range tables {
		visit(t)
	}
	if hasCycle {
		return nil, true
	}
	return out, false
}

func parseMySQLFKRefTable(def string) string {
	toks := lexSQL(MySQL, def)
	var sig []sqlToken
	for _, tok := range toks {
		if tok.Kind == tokSpace || tok.Kind == tokLineComment || tok.Kind == tokBlockComment {
			continue
		}
		sig = append(sig, tok)
	}
	for i := 0; i+1 < len(sig); i++ {
		if sig[i].Kind == tokWord && strings.EqualFold(sig[i].Text, "REFERENCES") {
			name, ok := unquoteRestoreIdent(MySQL, sig[i+1])
			if !ok {
				return ""
			}
			if i+3 < len(sig) && sig[i+2].Text == "." {
				if tbl, ok2 := unquoteRestoreIdent(MySQL, sig[i+3]); ok2 {
					return tbl
				}
			}
			return name
		}
	}
	return ""
}

// mysqlRoutines 存储过程和函数。
func (d *dumper) mysqlRoutines() error {
	rows, err := d.tx.QueryContext(d.ctx, `SELECT ROUTINE_NAME, ROUTINE_TYPE FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ? ORDER BY ROUTINE_TYPE, ROUTINE_NAME`, d.db)
	if err != nil {
		return err
	}
	type routine struct{ name, typ string }
	var rs []routine
	for rows.Next() {
		var r routine
		if err := rows.Scan(&r.name, &r.typ); err != nil {
			rows.Close()
			return err
		}
		rs = append(rs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range rs {
		if d.ctx.Err() != nil {
			return d.ctx.Err()
		}
		col := "Create Procedure"
		if r.typ == "FUNCTION" {
			col = "Create Function"
		}
		def, err := d.showCreate("SHOW CREATE "+r.typ+" "+Quote(MySQL, r.name), col)
		if d.ctx.Err() != nil {
			return d.ctx.Err()
		}
		if err != nil || def == "" {
			d.notes = append(d.notes, fmt.Sprintf("%s %s（看不到定义：要有这个库的权限）", r.typ, r.name))
			continue
		}
		if d.reuseMySQLObject != nil {
			skip, err := d.reuseMySQLObject(r.typ, r.name, def)
			if err != nil {
				return err
			}
			if skip {
				continue
			}
		}
		d.section(map[string]string{"PROCEDURE": "存储过程", "FUNCTION": "函数"}[r.typ], r.name)
		if !d.createOnly {
			d.printf("DROP %s IF EXISTS %s;\n", r.typ, Quote(MySQL, r.name))
		}
		d.printf("DELIMITER ;;\n%s;;\nDELIMITER ;\n\n", d.mysqlDefinition(def))
	}
	return nil
}

// mysqlTriggers 导出的表上的触发器（放在数据之后：导入数据时不触发）。
func (d *dumper) mysqlTriggers(tables []*TableInfo) error {
	in := map[string]bool{}
	for _, ti := range tables {
		in[ti.Name] = true
	}
	rows, err := d.tx.QueryContext(d.ctx, `SELECT TRIGGER_NAME, EVENT_OBJECT_TABLE FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = ? ORDER BY EVENT_OBJECT_TABLE, ACTION_ORDER`, d.db)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var name, table string
		if err := rows.Scan(&name, &table); err != nil {
			rows.Close()
			return err
		}
		if in[table] {
			names = append(names, name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		if d.ctx.Err() != nil {
			return d.ctx.Err()
		}
		def, err := d.showCreate("SHOW CREATE TRIGGER "+Quote(MySQL, name), "SQL Original Statement")
		if d.ctx.Err() != nil {
			return d.ctx.Err()
		}
		if err != nil || def == "" {
			d.notes = append(d.notes, fmt.Sprintf("触发器 %s（看不到定义）", name))
			continue
		}
		if d.reuseMySQLObject != nil {
			skip, err := d.reuseMySQLObject("TRIGGER", name, def)
			if err != nil {
				return err
			}
			if skip {
				continue
			}
		}
		d.section("触发器", name)
		if !d.createOnly {
			d.printf("DROP TRIGGER IF EXISTS %s;\n", Quote(MySQL, name))
		}
		d.printf("DELIMITER ;;\n%s;;\nDELIMITER ;\n\n", d.mysqlDefinition(def))
	}
	return nil
}

func (d *dumper) mysqlDefinition(def string) string {
	return stripMySQLDefiner(def)
}

// showCreate SHOW CREATE … 的结果里叫 col 的那一列。
func (d *dumper) showCreate(q, col string) (string, error) {
	return mysqlObjectDefinition(d.ctx, d.tx, q, col)
}

func mysqlObjectDefinition(ctx context.Context, db querier, q, col string) (string, error) {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, data, _, err := readRows(rows, 1)
	if err != nil || len(data) == 0 {
		return "", err
	}
	for i, c := range cols {
		if strings.EqualFold(c.Name, col) {
			if s, ok := data[0][i].(string); ok {
				return s, nil
			}
			if c, ok := data[0][i].(Cut); ok {
				return "", fmt.Errorf("定义太长（%d 字节）", c.Size)
			}
		}
	}
	return "", nil
}

// ---------------------------------------------------------------- PostgreSQL

type pgSeq struct {
	schema, name, typ             string
	start, min, max, inc, cache   string
	cycle                         bool
	dep, ownSchema, ownTable, col string // dep：a = serial / OWNED BY，i = 自增列（identity），空 = 单独的序列
}

func (s pgSeq) options() string {
	cycle := "NO CYCLE"
	if s.cycle {
		cycle = "CYCLE"
	}
	return fmt.Sprintf("INCREMENT BY %s MINVALUE %s MAXVALUE %s START WITH %s CACHE %s %s", s.inc, s.min, s.max, s.start, s.cache, cycle)
}

func (s pgSeq) reg() string { return TableName(Postgres, "", s.schema, s.name) }

func (d *dumper) pg(tables, views []*TableInfo, data bool, schemaFilter string) error {
	d.printf("SET client_encoding = 'UTF8';\nSET standard_conforming_strings = on;\nSET check_function_bodies = false;\nSET client_min_messages = warning;\nBEGIN;\n\n")
	schemas := []string{}
	seen := map[string]bool{}
	for _, ti := range append(append([]*TableInfo{}, tables...), views...) {
		if !seen[ti.Schema] {
			seen[ti.Schema] = true
			schemas = append(schemas, ti.Schema)
		}
	}
	if d.whole {
		rows, err := d.tx.QueryContext(d.ctx, `SELECT nspname FROM pg_namespace WHERE nspname NOT LIKE 'pg\_%' AND nspname <> 'information_schema' AND ($1 = '' OR nspname = $1) ORDER BY 1`, schemaFilter)
		if err != nil {
			return err
		}
		schemas, err = readMigrationStrings(rows)
		if err != nil {
			return err
		}
		if len(schemas) == 0 {
			return errors.New("没有要导出的模式")
		}
	}
	sort.Strings(schemas)
	for _, s := range schemas {
		seen[s] = true
		if s != "public" {
			d.printf("CREATE SCHEMA IF NOT EXISTS %s;\n", Quote(Postgres, s))
		}
	}
	// 全库备份中依赖被还原表/视图行类型的函数需先删除，避免非 CASCADE DROP TABLE/VIEW 误阻断自包含还原。
	var preFuncs, postFuncs []pgFuncEntry
	if d.whole {
		tableSet := make(map[string]bool, len(tables)+len(views))
		for _, ti := range append(append([]*TableInfo{}, tables...), views...) {
			tableSet[ti.Schema+"\x00"+ti.Name] = true
		}
		for _, s := range schemas {
			pre, post, err := d.collectPGFunctions(s, tableSet)
			if err != nil {
				return err
			}
			preFuncs = append(preFuncs, pre...)
			postFuncs = append(postFuncs, post...)
		}
	}
	// 按视图逆依赖顺序删视图、仅清理本次备份表自身的外键后再删表（不使用 CASCADE，防止静默删掉备份外新建的视图或外键）
	d.printf("\n")
	// 函数放到其引用的最后一个行类型之后，依赖该函数的视图之前。删除时严格反序。
	orderedViews, err := pgViewOrder(d.ctx, d.tx, views)
	if err != nil {
		return err
	}
	funcsAt := pgRowFunctionsByView(postFuncs, orderedViews)
	for i := len(orderedViews); i >= 0; i-- {
		for _, fn := range funcsAt[i] {
			kindWord := "FUNCTION"
			if fn.kind == "p" {
				kindWord = "PROCEDURE"
			}
			d.printf("DROP %s IF EXISTS %s(%s);\n", kindWord, TableName(Postgres, "", fn.schema, fn.name), fn.identityArgs)
		}
		if i > 0 {
			ti := orderedViews[i-1]
			d.printf("DROP %s IF EXISTS %s;\n", pgViewWord(ti), TableName(Postgres, "", ti.Schema, ti.Name))
		}
	}
	if len(tables) > 0 {
		var regLiterals []string
		for _, ti := range tables {
			regLiterals = append(regLiterals, fmt.Sprintf("(%s, %s)", Literal(Postgres, ti.Schema), Literal(Postgres, ti.Name)))
		}
		body := fmt.Sprintf(" DECLARE r record; BEGIN FOR r IN SELECT n.nspname, c.relname, con.conname FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE con.contype = 'f' AND (n.nspname, c.relname) IN (%s) LOOP EXECUTE format('ALTER TABLE %%I.%%I DROP CONSTRAINT IF EXISTS %%I', r.nspname, r.relname, r.conname); END LOOP; END ",
			strings.Join(regLiterals, ", "))
		tag := pgDollarTag(body, "_ferry_fk_")
		d.printf("DO %s%s%s;\n", tag, body, tag)
		for _, ti := range tables {
			d.printf("DROP TABLE IF EXISTS %s;\n", TableName(Postgres, "", ti.Schema, ti.Name))
		}
	}
	d.printf("\n")

	if err := d.pgDumpEnums(schemas, seen, tables, views); err != nil {
		return err
	}
	if err := d.pgDomains(schemas, tables, views); err != nil {
		return err
	}
	seqs, err := d.pgSequences(schemas, tables)
	if err != nil {
		return err
	}
	identity := make(map[string]map[string]string)
	for _, s := range seqs {
		if s.dep == "i" {
			key := s.ownSchema + "\x00" + s.ownTable
			if identity[key] == nil {
				identity[key] = make(map[string]string)
			}
			identity[key][s.col] = s.options()
			continue
		}
		if s.schema != "public" && !seen[s.schema] {
			d.printf("CREATE SCHEMA IF NOT EXISTS %s;\n", Quote(Postgres, s.schema))
			seen[s.schema] = true
		}
		if !d.whole && s.dep == "" {
			// 选表时保留已有共享序列的进度，只初始化新建的序列。
			var last string
			var called bool
			if err := d.tx.QueryRowContext(d.ctx, "SELECT last_value::text, is_called FROM "+s.reg()).Scan(&last, &called); err != nil {
				return err
			}
			name := Literal(Postgres, s.reg())
			body := fmt.Sprintf("BEGIN IF pg_catalog.to_regclass(%s) IS NULL THEN CREATE SEQUENCE %s AS %s %s; PERFORM pg_catalog.setval(%s, %s, %v); END IF; END", name, s.reg(), s.typ, s.options(), name, last, called)
			tag := pgDollarTag(body, "ferry_seq")
			d.printf("DO %s%s%s;\n", tag, body, tag)
			continue
		}
		d.printf("CREATE SEQUENCE IF NOT EXISTS %s AS %s %s;\n", s.reg(), s.typ, s.options())
	}
	if len(seqs) > 0 {
		d.printf("\n")
	}
	for _, fn := range preFuncs {
		d.section("函数", fn.schema+"."+fn.name)
		d.printf("%s;\n\n", strings.TrimRight(strings.TrimSpace(fn.def), ";"))
	}

	for _, ti := range tables {
		reg := TableName(Postgres, "", ti.Schema, ti.Name)
		d.section("表", ti.Schema+"."+ti.Name)
		noFK := *ti
		noFK.Foreign = nil // 外键在全部数据导完后再加
		d.printf("%s;\n\n", strings.TrimRight(strings.TrimSpace(pgDDLWithIdentity(&noFK, ti.checks, identity[ti.Schema+"\x00"+ti.Name])), ";"))
		if data {
			extra := ""
			for _, c := range ti.Columns {
				if strings.Contains(strings.ToUpper(c.Extra), "ALWAYS AS IDENTITY") {
					extra = "OVERRIDING SYSTEM VALUE "
				}
			}
			if err := d.data(ti, reg, extra); err != nil {
				return err
			}
		}
	}
	// 序列：归属哪一列，现在的值（导入后新插入的行接着编号，不和导入的撞）
	for _, s := range seqs {
		if !d.whole && s.dep == "" {
			continue
		}
		if s.dep == "a" {
			d.printf("ALTER SEQUENCE %s OWNED BY %s.%s;\n", s.reg(), TableName(Postgres, "", s.ownSchema, s.ownTable), Quote(Postgres, s.col))
		}
		var last string
		var called bool
		ok, err := d.pgOptional("序列 "+s.reg()+" 的当前值", func() error {
			return d.tx.QueryRowContext(d.ctx, "SELECT last_value::text, is_called FROM "+s.reg()).Scan(&last, &called)
		})
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		target := Literal(Postgres, s.reg())
		if s.dep == "i" {
			// 自增列的序列由建表语句新建，名字不一定和原来的一样（表改过名）：按表和列找
			target = fmt.Sprintf("pg_get_serial_sequence(%s, %s)", Literal(Postgres, TableName(Postgres, "", s.ownSchema, s.ownTable)), Literal(Postgres, s.col))
		}
		// 独立序列可能是目标库已有的。事务化 RESTART 先切换序列存储，
		// 使后续 setval 随事务回滚，同时精确保留 is_called 及耗尽状态。
		if s.dep == "" {
			d.printf("ALTER SEQUENCE %s RESTART;\n", s.reg())
		}
		d.printf("SELECT pg_catalog.setval(%s, %s, %v);\n", target, last, called)
	}
	if len(seqs) > 0 {
		d.printf("\n")
	}
	for _, ti := range tables {
		for _, f := range ti.Foreign {
			d.printf("ALTER TABLE %s ADD CONSTRAINT %s %s;\n", TableName(Postgres, "", ti.Schema, ti.Name), Quote(Postgres, f.Name), f.Def)
		}
	}
	d.printf("\n")
	for i, batch := range funcsAt {
		for _, fn := range batch {
			d.section("函数", fn.schema+"."+fn.name)
			d.printf("%s;\n\n", strings.TrimRight(strings.TrimSpace(fn.def), ";"))
		}
		if i < len(orderedViews) {
			ti := orderedViews[i]
			d.section("视图", ti.Schema+"."+ti.Name)
			d.printf("%s;\n\n", strings.TrimRight(strings.TrimSpace(ti.DDL), ";"))
		}
	}
	if err := d.pgTriggers(append(append([]*TableInfo{}, tables...), views...)); err != nil {
		return err
	}
	d.printf("COMMIT;\n")
	return nil
}

func pgRowFunctionsByView(funcs []pgFuncEntry, views []*TableInfo) [][]pgFuncEntry {
	after := make(map[string]int, len(views))
	for i, v := range views {
		after[v.Schema+"\x00"+v.Name] = i + 1
	}
	out := make([][]pgFuncEntry, len(views)+1)
	for _, fn := range funcs {
		i := 0
		for _, dep := range fn.rowTypes {
			i = max(i, after[dep])
		}
		out[i] = append(out[i], fn)
	}
	return out
}

type pgFuncEntry struct {
	rowTypes     []string
	schema       string
	name         string
	kind         string
	identityArgs string
	def          string
}

func pgDollarTag(body, base string) string {
	tag := "$" + base + "$"
	for i := 1; strings.Contains(body, tag); i++ {
		tag = fmt.Sprintf("$%s%d$", base, i)
	}
	return tag
}

func (d *dumper) collectPGFunctions(schema string, tableSet map[string]bool) (pre, post []pgFuncEntry, err error) {
	_, err = d.pgOptional("模式 "+schema+" 的函数", func() error {
		q := `SELECT p.proname, p.prokind::text, pg_get_function_identity_arguments(p.oid), pg_get_functiondef(p.oid),
			COALESCE((
				SELECT string_agg(DISTINCT tn.nspname || chr(31) || tc.relname, chr(30))
				FROM pg_depend dep
				JOIN pg_type ty ON ty.oid = dep.refobjid AND dep.refclassid = 'pg_type'::regclass
				LEFT JOIN pg_type elem ON elem.oid=ty.typelem AND elem.typarray=ty.oid
				JOIN pg_class tc ON tc.oid = COALESCE(elem.typrelid,ty.typrelid)
				JOIN pg_namespace tn ON tn.oid = tc.relnamespace
				WHERE dep.objid = p.oid AND dep.classid = 'pg_proc'::regclass
			), '')
			FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = $1 AND p.prokind IN ('f', 'p')
			AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.objid = p.oid AND e.deptype = 'e')
			ORDER BY p.proname, p.oid`
		rows, qerr := d.tx.QueryContext(d.ctx, q, schema)
		if qerr != nil {
			return qerr
		}
		defer rows.Close()
		for rows.Next() {
			var fn pgFuncEntry
			var depTables string
			fn.schema = schema
			if serr := rows.Scan(&fn.name, &fn.kind, &fn.identityArgs, &fn.def, &depTables); serr != nil {
				return serr
			}
			if d.createOnly && strings.HasPrefix(fn.def, "CREATE OR REPLACE ") {
				fn.def = "CREATE " + strings.TrimPrefix(fn.def, "CREATE OR REPLACE ")
			}
			dependsOnBackedUp := false
			if depTables != "" {
				for _, entry := range strings.Split(depTables, "\x1e") {
					s, t, ok := strings.Cut(entry, "\x1f")
					if ok && tableSet[s+"\x00"+t] {
						dependsOnBackedUp = true
						fn.rowTypes = append(fn.rowTypes, s+"\x00"+t)
					}
				}
			}
			if dependsOnBackedUp {
				post = append(post, fn)
			} else {
				pre = append(pre, fn)
			}
		}
		return rows.Err()
	})
	return pre, post, err
}

func pgViewWord(ti *TableInfo) string {
	if strings.HasPrefix(ti.DDL, "CREATE MATERIALIZED VIEW") {
		return "MATERIALIZED VIEW"
	}
	return "VIEW"
}

// pgEnums 枚举类型（已经有了就不建）。
func (d *dumper) pgEnums(schema string) error {
	return d.pgEnumsExcluding(schema, nil)
}

func (d *dumper) pgEnumsExcluding(schema string, skip map[string]bool) error {
	rows, err := d.tx.QueryContext(d.ctx, `SELECT t.typname, COALESCE(string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder), '')
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace LEFT JOIN pg_enum e ON e.enumtypid = t.oid
		WHERE n.nspname = $1 AND t.typtype = 'e' GROUP BY t.oid, t.typname ORDER BY t.typname`, schema)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, labels string
		if err := rows.Scan(&name, &labels); err != nil {
			return err
		}
		if skip[name] {
			continue
		}
		d.writePGEnum(schema, name, labels)
	}
	return rows.Err()
}

func (d *dumper) writePGEnum(schema, name, labels string) {
	reg := TableName(Postgres, "", schema, name)
	if d.createOnly {
		d.printf("CREATE TYPE %s AS ENUM (%s);\n", reg, labels)
		return
	}
	body := fmt.Sprintf(" BEGIN CREATE TYPE %s AS ENUM (%s); EXCEPTION WHEN duplicate_object THEN NULL; END ", reg, labels)
	tag := pgDollarTag(body, "_ferry_enum_")
	d.printf("DO %s%s%s;\n", tag, body, tag)
}

// pgDumpEnums 导出整库模式枚举以及所选表/视图列（含数组元素 typelem）依赖的枚举类型。
func (d *dumper) pgDumpEnums(schemas []string, seen map[string]bool, tables, views []*TableInfo) error {
	var filters, refs []string
	if d.whole && len(schemas) > 0 {
		var names []string
		for _, name := range schemas {
			names = append(names, Literal(Postgres, name))
		}
		filters = append(filters, "n.nspname IN ("+strings.Join(names, ",")+")")
	}
	for _, group := range [][]*TableInfo{tables, views} {
		for _, ti := range group {
			refs = append(refs, Literal(Postgres, migrationTableID(ti).sqlName(Postgres))+"::regclass")
		}
	}
	if len(refs) > 0 {
		filters = append(filters, `EXISTS (SELECT 1 FROM pg_attribute a JOIN pg_type col ON col.oid=a.atttypid
 WHERE a.attnum>0 AND NOT a.attisdropped AND a.attrelid IN (`+strings.Join(refs, ",")+`) AND t.oid IN (col.oid,col.typelem))`)
	}
	if len(filters) == 0 {
		return nil
	}
	rows, err := d.tx.QueryContext(d.ctx, `SELECT n.nspname, t.typname, COALESCE(string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder), '')
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace LEFT JOIN pg_enum e ON e.enumtypid = t.oid
		WHERE t.typtype = 'e' AND (`+strings.Join(filters, " OR ")+`)
		GROUP BY t.oid, n.nspname, t.typname ORDER BY 1, 2`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var schema, name, labels string
		if err := rows.Scan(&schema, &name, &labels); err != nil {
			return err
		}
		if schema != "public" && !seen[schema] {
			d.printf("CREATE SCHEMA IF NOT EXISTS %s;\n", Quote(Postgres, schema))
			seen[schema] = true
		}
		d.writePGEnum(schema, name, labels)
	}
	return rows.Err()
}

// pgSequences 要导出的序列：单独的（导出整个模式时，或者导出的表的默认值用到的）、导出的表的 serial 列和自增列的。
func (d *dumper) pgSequences(schemas []string, tables []*TableInfo) ([]pgSeq, error) {
	in := map[string]bool{}
	for _, ti := range tables {
		in[ti.Schema+"\x00"+ti.Name] = true
	}
	// pg_attrdef 的依赖指向确切的序列 OID（含跨模式独立序列），同时纳入跨模式 OWNED BY/IDENTITY 序列所在模式。
	referenced := map[string]bool{}
	if !d.whole {
		rows, err := d.tx.QueryContext(d.ctx, `SELECT tn.nspname,t.relname,sn.nspname,seq.relname,false
			FROM pg_attrdef ad JOIN pg_depend dep ON dep.classid='pg_attrdef'::regclass AND dep.objid=ad.oid
			AND dep.refclassid='pg_class'::regclass
			JOIN pg_class seq ON seq.oid=dep.refobjid AND seq.relkind='S'
			JOIN pg_namespace sn ON sn.oid=seq.relnamespace
			JOIN pg_class t ON t.oid=ad.adrelid JOIN pg_namespace tn ON tn.oid=t.relnamespace
			UNION
			SELECT tn.nspname,t.relname,sn.nspname,seq.relname,true
			FROM pg_depend dep
			JOIN pg_class seq ON seq.oid=dep.objid AND seq.relkind='S'
			JOIN pg_namespace sn ON sn.oid=seq.relnamespace
			JOIN pg_class t ON t.oid=dep.refobjid JOIN pg_namespace tn ON tn.oid=t.relnamespace
			WHERE dep.classid='pg_class'::regclass AND dep.refclassid='pg_class'::regclass AND dep.deptype IN ('a','i')
			ORDER BY 3,4`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var owner, table, schema, name string
			var owned bool
			if err := rows.Scan(&owner, &table, &schema, &name, &owned); err != nil {
				rows.Close()
				return nil, err
			}
			if in[owner+"\x00"+table] {
				if !slices.Contains(schemas, schema) {
					schemas = append(schemas, schema)
				}
				if !owned {
					referenced[schema+"\x00"+name] = true
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	var out []pgSeq
	for _, schema := range schemas {
		rows, err := d.tx.QueryContext(d.ctx, `SELECT c.relname, format_type(s.seqtypid, NULL), s.seqstart::text, s.seqmin::text, s.seqmax::text,
				s.seqincrement::text, s.seqcache::text, s.seqcycle, COALESCE(dep.deptype::text, ''), COALESCE(tn.nspname, ''), COALESCE(t.relname, ''), COALESCE(a.attname, '')
			FROM pg_sequence s JOIN pg_class c ON c.oid = s.seqrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			LEFT JOIN pg_depend dep ON dep.objid = c.oid AND dep.classid = 'pg_class'::regclass AND dep.refclassid = 'pg_class'::regclass AND dep.deptype IN ('a', 'i')
			LEFT JOIN pg_class t ON t.oid = dep.refobjid LEFT JOIN pg_namespace tn ON tn.oid = t.relnamespace
			LEFT JOIN pg_attribute a ON a.attrelid = dep.refobjid AND a.attnum = dep.refobjsubid
			WHERE n.nspname = $1 ORDER BY c.relname`, schema)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			s := pgSeq{schema: schema}
			if err := rows.Scan(&s.name, &s.typ, &s.start, &s.min, &s.max, &s.inc, &s.cache, &s.cycle, &s.dep, &s.ownSchema, &s.ownTable, &s.col); err != nil {
				rows.Close()
				return nil, err
			}
			switch {
			case s.dep != "":
				if !in[s.ownSchema+"\x00"+s.ownTable] {
					continue
				}
			case !d.whole && !referenced[s.schema+"\x00"+s.name]:
				continue
			}
			out = append(out, s)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// pgOptional 只隔离允许遗漏的元数据。语句失败后先恢复同一快照，恢复失败或取消必须中止。
func (d *dumper) pgOptional(label string, read func() error) (bool, error) {
	if _, err := d.tx.ExecContext(d.ctx, "SAVEPOINT ferry_metadata"); err != nil {
		return false, err
	}
	err := read()
	if d.ctx.Err() != nil {
		return false, d.ctx.Err()
	}
	if err != nil {
		if _, rollbackErr := d.tx.ExecContext(d.ctx, "ROLLBACK TO SAVEPOINT ferry_metadata"); rollbackErr != nil {
			return false, errors.Join(err, rollbackErr)
		}
	}
	if _, releaseErr := d.tx.ExecContext(d.ctx, "RELEASE SAVEPOINT ferry_metadata"); releaseErr != nil {
		return false, errors.Join(err, releaseErr)
	}
	if err != nil {
		d.notes = append(d.notes, fmt.Sprintf("%s（%v）", label, err))
	}
	return err == nil, nil
}

// pgTriggers 表和视图上的触发器（数据之后：导入时不触发），完整保留 tgenabled 状态（禁用/ALWAYS/REPLICA）。
func (d *dumper) pgTriggers(objs []*TableInfo) error {
	for _, ti := range objs {
		reg := TableName(Postgres, "", ti.Schema, ti.Name)
		trgs, err := readPGTriggers(d.ctx, d.tx, reg)
		if err != nil {
			return err
		}
		for _, trg := range trgs {
			d.writePGTrigger(ti, trg)
		}
	}
	return nil
}

func (d *dumper) writePGTrigger(ti *TableInfo, trg pgTriggerInfo) {
	reg := TableName(Postgres, "", ti.Schema, ti.Name)
	d.printf("%s;\n", trg.def)
	if ti.Type == "view" {
		if trg.enabled != "O" && trg.enabled != "" {
			d.notes = append(d.notes, fmt.Sprintf("视图 %s.%s 的触发器 %s 状态为 %s，无法通过 ALTER TABLE 恢复", ti.Schema, ti.Name, trg.name, trg.enabled))
		}
		return
	}
	switch trg.enabled {
	case "D":
		d.printf("ALTER TABLE %s DISABLE TRIGGER %s;\n", reg, Quote(Postgres, trg.name))
	case "A":
		d.printf("ALTER TABLE %s ENABLE ALWAYS TRIGGER %s;\n", reg, Quote(Postgres, trg.name))
	case "R":
		d.printf("ALTER TABLE %s ENABLE REPLICA TRIGGER %s;\n", reg, Quote(Postgres, trg.name))
	}
}

func checkPGDumpTableListDrift(ctx context.Context, tx *sql.Tx, isKingbase bool, schemaFilter string, selected []Table) error {
	rows, err := tx.QueryContext(ctx, `SELECT n.nspname, c.relname
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r','p','v','m','f') AND n.nspname NOT IN ('pg_catalog', 'information_schema')
			AND (NOT $1 OR n.nspname NOT IN ('sys_catalog', 'sys'))
			AND n.nspname NOT LIKE 'pg\_toast%' AND n.nspname NOT LIKE 'pg\_temp%' AND NOT c.relispartition
			AND ($2 = '' OR n.nspname = $2)
		ORDER BY n.nspname, c.relname`, isKingbase, schemaFilter)
	if err != nil {
		return err
	}
	defer rows.Close()
	want := make(map[string]bool, len(selected))
	for _, t := range selected {
		want[t.Schema+"\x00"+t.Name] = true
	}
	gotCount := 0
	for rows.Next() {
		var s, n string
		if err := rows.Scan(&s, &n); err != nil {
			return err
		}
		if !want[s+"\x00"+n] {
			return fmt.Errorf("备份期间库中的表或视图发生变化（新增 %s.%s），请在变更完成后重试", s, n)
		}
		gotCount++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if gotCount != len(want) {
		return errors.New("备份期间库中的表或视图发生变化，请在变更完成后重试")
	}
	return nil
}

// ---------------------------------------------------------------- 共用

// SHOW CREATE 随插入改变表选项 AUTO_INCREMENT 的下一值。只忽略这个数字，
// 保留列上的 AUTO_INCREMENT 属性以及注释和字符串常量。
func mysqlSnapshotDDL(ddl string) string {
	for _, tok := range lexSQL(MySQL, ddl) {
		if tok.Kind != tokWord || tok.Text != "AUTO_INCREMENT" || !strings.HasPrefix(ddl[tok.End:], "=") {
			continue
		}
		i := tok.End + 1
		for i < len(ddl) && ddl[i] >= '0' && ddl[i] <= '9' {
			i++
		}
		if i > tok.End+1 {
			return strings.TrimSuffix(ddl[:tok.Start], " ") + ddl[i:]
		}
	}
	return ddl
}

// SELECT 在事务内取得表的元数据锁，再检查先前并发获取的结构和投影列。
func (d *dumper) checkMySQLSnapshot(ti *TableInfo) error {
	table := TableName(MySQL, d.db, "", ti.Name)
	rows, err := d.tx.QueryContext(d.ctx, "SELECT 1 FROM "+table+" LIMIT 0")
	if err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	ddl, err := mysqlShowCreate(d.ctx, d.tx, "SHOW CREATE TABLE "+table)
	if err != nil {
		return err
	}
	changed := fmt.Errorf("备份期间 %s 的结构发生变化，请在变更完成后重试", ti.Name)
	if ddl != ti.DDL && mysqlSnapshotDDL(ddl) != mysqlSnapshotDDL(ti.DDL) {
		return changed
	}
	cols, err := d.tx.QueryContext(d.ctx, "SELECT COLUMN_NAME, EXTRA FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? ORDER BY ORDINAL_POSITION", d.db, ti.Name)
	if err != nil {
		return err
	}
	defer cols.Close()
	i := 0
	for cols.Next() {
		var name, extra string
		if err := cols.Scan(&name, &extra); err != nil {
			return err
		}
		extra = strings.ToLower(extra)
		generated := strings.Contains(extra, "generated") && !strings.Contains(extra, "default_generated")
		if i >= len(ti.Columns) || ti.Columns[i].Name != name || ti.Columns[i].Generated != generated {
			return changed
		}
		i++
	}
	if err := cols.Err(); err != nil {
		return err
	}
	if i != len(ti.Columns) {
		return changed
	}
	return nil
}

// data 一张表的数据，按主键排序，计算列不导出。
func (d *dumper) data(ti *TableInfo, name, extra string) error {
	if d.progress != nil {
		d.progress("正在导出 " + ti.Name + " 的数据")
	}
	if d.kind == MySQL {
		if err := d.checkMySQLSnapshot(ti); err != nil {
			return err
		}
	}
	var cols []string
	for _, c := range ti.Columns {
		if !c.Generated {
			cols = append(cols, Quote(d.kind, c.Name))
		}
	}
	if len(cols) == 0 {
		// 纯生成列表（及 PostgreSQL 合法的 0 列表）：仍需保留行数（PG 使用 DEFAULT VALUES，MySQL 使用 () VALUES ()）
		if len(ti.Columns) == 0 && d.kind == MySQL {
			return nil
		}
		var count int64
		if err := d.tx.QueryRowContext(d.ctx, "SELECT COUNT(*) FROM "+TableName(d.kind, d.db, ti.Schema, ti.Name)).Scan(&count); err != nil {
			return fmt.Errorf("导出 %s 的数据：%w", ti.Name, err)
		}
		if count <= 0 {
			return nil
		}
		if d.kind == MySQL {
			var emitted int64
			for rem := count; rem > 0; {
				if err := d.ctx.Err(); err != nil {
					return err
				}
				batch := min(rem, int64(insertRows))
				d.printf("INSERT INTO %s () VALUES ", name)
				for i := int64(0); i < batch; i++ {
					if i > 0 {
						d.printf(", ")
					}
					d.printf("()")
				}
				d.printf(";\n")
				rem -= batch
				emitted += batch
				if d.progress != nil && emitted%100000 == 0 {
					d.progress(fmt.Sprintf("正在导出 %s 的数据：%d 行", ti.Name, emitted))
				}
			}
		} else {
			for i := int64(0); i < count; i++ {
				if i&1023 == 0 {
					if err := d.ctx.Err(); err != nil {
						return err
					}
				}
				d.printf("INSERT INTO %s DEFAULT VALUES;\n", name)
				if d.progress != nil && (i+1)%100000 == 0 {
					d.progress(fmt.Sprintf("正在导出 %s 的数据：%d 行", ti.Name, i+1))
				}
			}
		}
		d.printf("\n")
		d.rows += count
		return nil
	}
	q := "SELECT " + strings.Join(cols, ", ") + " FROM " + TableName(d.kind, d.db, ti.Schema, ti.Name)
	if len(ti.PrimaryKey) > 0 {
		var ks []Sort
		for _, k := range ti.PrimaryKey {
			ks = append(ks, Sort{Col: k})
		}
		q += " ORDER BY " + OrderSQL(d.kind, ks)
	}
	n, err := d.cl.writeInserts(d.ctx, d.tx, d.w, q, nil, name, extra, func(n int64) {
		if d.progress != nil && n%100000 == 0 {
			d.progress(fmt.Sprintf("正在导出 %s 的数据：%d 行", ti.Name, n))
		}
	})
	if err != nil {
		return fmt.Errorf("导出 %s 的数据：%w", ti.Name, err)
	}
	if n > 0 {
		d.printf("\n")
	}
	d.rows += n
	return nil
}

// writeInserts 把查询结果写成多行一条的 INSERT；table 是已经加好引号的表名，extra 加在 VALUES 前（OVERRIDING SYSTEM VALUE）。
func (cl *Client) writeInserts(ctx context.Context, q querier, w io.Writer, query string, args []any, table, extra string, progress func(int64)) (int64, error) {
	kind := cl.Conn.Kind
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	names, types, vals, ptrs, err := scanAll(rows)
	if err != nil {
		return 0, err
	}
	cols := make([]string, len(names))
	for i, c := range names {
		cols[i] = Quote(kind, c)
	}
	head := "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") " + extra + "VALUES\n"
	var row, batch bytes.Buffer
	count := 0
	flush := func() error {
		if count == 0 {
			return nil
		}
		batch.WriteString(";\n")
		_, err := w.Write(batch.Bytes())
		batch.Reset()
		if batch.Cap() > 2*insertBytes {
			batch = bytes.Buffer{}
		}
		count = 0
		return err
	}
	var n int64
	for rows.Next() {
		if n&255 == 0 {
			if err := ctx.Err(); err != nil {
				return n, err
			}
		}
		if err := rows.Scan(ptrs...); err != nil {
			return n, err
		}
		row.WriteByte('(')
		for i, v := range vals {
			if i > 0 {
				row.WriteString(", ")
			}
			row.WriteString(exportText(v, types[i], true, kind))
		}
		row.WriteByte(')')
		if count > 0 && (count >= insertRows || batch.Len()+row.Len()+4 > insertBytes) {
			if err := flush(); err != nil {
				return n, err
			}
		}
		if count == 0 {
			batch.WriteString(head)
		} else {
			batch.WriteString(",\n")
		}
		batch.Write(row.Bytes())
		row.Reset()
		if row.Cap() > 2*insertBytes {
			row = bytes.Buffer{}
		}
		count++
		n++
		if progress != nil && n%10000 == 0 {
			progress(n)
		}
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	return n, flush()
}

// mentions 定义里有没有这个名字（整个词：前后不是字母、数字、下划线）。
func mentions(body, name string) bool {
	for i := 0; ; {
		j := strings.Index(body[i:], name)
		if j < 0 {
			return false
		}
		j += i
		end := j + len(name)
		if (j == 0 || !isWordByte(body[j-1])) && (end == len(body) || !isWordByte(body[end])) {
			return true
		}
		i = j + 1
	}
}

// pgViewOrder 基于 PostgreSQL 系统目录 pg_depend 对视图和物化视图做真实拓扑排序：
// 覆盖视图直接依赖另一视图（pg_rewrite -> pg_class）以及经函数间接依赖另一视图行类型或关系
// （pg_rewrite -> pg_proc+ -> pg_type/pg_class）的全部传递边。
func pgViewOrder(ctx context.Context, q migrationQueryer, views []*TableInfo) ([]*TableInfo, error) {
	if len(views) <= 1 {
		return append([]*TableInfo(nil), views...), nil
	}
	schemas := make([]string, len(views))
	names := make([]string, len(views))
	for i, v := range views {
		schemas[i] = v.Schema
		names[i] = v.Name
	}
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE selected AS (
		SELECT c.oid, n.nspname, c.relname
		FROM unnest($1::text[], $2::text[]) AS t(s, n)
		JOIN pg_namespace n ON n.nspname = t.s
		JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = t.n
	),
	view_procs(view_oid, proc_oid, path) AS (
		SELECT s.oid, d.refobjid, ARRAY[d.refobjid]
		FROM selected s
		JOIN pg_rewrite rw ON rw.ev_class = s.oid
		JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = rw.oid AND d.refclassid = 'pg_proc'::regclass
		UNION
		SELECT vp.view_oid, d.refobjid, vp.path || d.refobjid
		FROM view_procs vp
		JOIN pg_depend d ON d.classid = 'pg_proc'::regclass AND d.objid = vp.proc_oid AND d.refclassid = 'pg_proc'::regclass
		WHERE NOT (d.refobjid = ANY(vp.path))
	),
	edges(view_oid, dep_oid) AS (
		SELECT s.oid, d.refobjid
		FROM selected s
		JOIN pg_rewrite rw ON rw.ev_class = s.oid
		JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = rw.oid AND d.refclassid = 'pg_class'::regclass
		WHERE d.refobjid <> s.oid
		UNION
		SELECT vp.view_oid, COALESCE(NULLIF(elem.typrelid, 0), ty.typrelid)
		FROM view_procs vp
		JOIN pg_depend d ON d.classid = 'pg_proc'::regclass AND d.objid = vp.proc_oid AND d.refclassid = 'pg_type'::regclass
		JOIN pg_type ty ON ty.oid = d.refobjid
		LEFT JOIN pg_type elem ON elem.oid = ty.typelem AND elem.typarray = ty.oid
		WHERE COALESCE(NULLIF(elem.typrelid, 0), ty.typrelid) <> 0
			AND COALESCE(NULLIF(elem.typrelid, 0), ty.typrelid) <> vp.view_oid
		UNION
		SELECT vp.view_oid, d.refobjid
		FROM view_procs vp
		JOIN pg_depend d ON d.classid = 'pg_proc'::regclass AND d.objid = vp.proc_oid AND d.refclassid = 'pg_class'::regclass
		WHERE d.refobjid <> vp.view_oid
	)
	SELECT DISTINCT sv.nspname, sv.relname, sd.nspname, sd.relname
	FROM edges e
	JOIN selected sv ON sv.oid = e.view_oid
	JOIN selected sd ON sd.oid = e.dep_oid
	ORDER BY 1, 2, 3, 4`, schemas, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	deps := make(map[string][]string, len(views))
	for rows.Next() {
		var vs, vn, ds, dn string
		if err := rows.Scan(&vs, &vn, &ds, &dn); err != nil {
			return nil, err
		}
		k := vs + "\x00" + vn
		deps[k] = append(deps[k], ds+"\x00"+dn)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return orderViewsByDeps(views, deps), nil
}

func orderViewsByDeps(views []*TableInfo, deps map[string][]string) []*TableInfo {
	byKey := make(map[string]*TableInfo, len(views))
	for _, v := range views {
		byKey[v.Schema+"\x00"+v.Name] = v
	}
	var out []*TableInfo
	done := make(map[*TableInfo]bool, len(views))
	visiting := make(map[*TableInfo]bool, len(views))
	var visit func(v *TableInfo)
	visit = func(v *TableInfo) {
		if done[v] || visiting[v] {
			return
		}
		visiting[v] = true
		for _, depKey := range deps[v.Schema+"\x00"+v.Name] {
			if dep := byKey[depKey]; dep != nil && dep != v {
				visit(dep)
			}
		}
		visiting[v] = false
		done[v] = true
		out = append(out, v)
	}
	for _, v := range views {
		visit(v)
	}
	return out
}

// viewOrder 视图按依赖排：用到别的视图的放在后面（仅扫描视图定义正文，排除物化视图末尾附加的索引语句）。
func viewOrder(kind string, views []*TableInfo) []*TableInfo {
	var out []*TableInfo
	done := map[*TableInfo]bool{}
	visiting := map[*TableInfo]bool{}
	var visit func(v *TableInfo)
	visit = func(v *TableInfo) {
		if done[v] || visiting[v] {
			return
		}
		visiting[v] = true
		body := v.DDL
		if stmts := Split(kind, body); len(stmts) > 0 {
			body = stmts[0]
		}
		if i := strings.Index(strings.ToUpper(body), " AS"); i >= 0 {
			body = body[i:]
		}
		for _, o := range views {
			if o != v && mentions(body, o.Name) {
				visit(o)
			}
		}
		visiting[v] = false
		done[v] = true
		out = append(out, v)
	}
	for _, v := range views {
		visit(v)
	}
	return out
}

// resolveDumpTables 按模式与名称精确解析 DumpOptions.Tables：
// 支持模式限定名（schema.table），缺失项或跨模式同名歧义时在查询元数据前立即报错停止。
func resolveDumpTables(kind, schemaFilter string, requested []string, all []Table) ([]Table, error) {
	return resolveDumpNames(kind, schemaFilter, requested, all, false, "")
}

func resolveDumpNames(kind, schemaFilter string, requested []string, all []Table, literal bool, db string) ([]Table, error) {
	candidates := make([]Table, 0, len(all))
	for _, t := range all {
		if postgresProtocol(kind) && schemaFilter != "" && t.Schema != schemaFilter {
			continue
		}
		candidates = append(candidates, t)
	}
	if len(requested) == 0 {
		return candidates, nil
	}
	var (
		selected    []Table
		selectedKey = map[string]bool{}
		missing     []string
		seenMissing = map[string]bool{}
		ambiguous   []string
	)
	byName := make(map[string][]Table, len(candidates))
	for _, t := range candidates {
		byName[t.Name] = append(byName[t.Name], t)
	}
	for _, req := range requested {
		if req == "" {
			return nil, errors.New("要导出的表名不能为空")
		}
		// 对象树只使用完整原名。兼容旧 API 时先找原名，未命中再解析手输限定名。
		matches := byName[req]
		if !literal && len(matches) == 0 {
			schema, name, qualified := splitDumpTableRef(kind, strings.TrimSpace(req))
			for _, t := range byName[name] {
				if !qualified || (postgresProtocol(kind) && t.Schema == schema) || (kind == MySQL && db == schema) {
					matches = append(matches, t)
				}
			}
		}
		switch len(matches) {
		case 0:
			if !seenMissing[req] {
				seenMissing[req] = true
				missing = append(missing, req)
			}
		case 1:
			m := matches[0]
			key := m.Schema + "\x00" + m.Name
			if !selectedKey[key] {
				selectedKey[key] = true
				selected = append(selected, m)
			}
		default:
			var names []string
			for _, m := range matches {
				if m.Schema != "" {
					names = append(names, m.Schema+"."+m.Name)
				} else {
					names = append(names, m.Name)
				}
			}
			sort.Strings(names)
			ambiguous = append(ambiguous, fmt.Sprintf("%s（匹配 %s）", req, strings.Join(names, "、")))
		}
	}
	if len(ambiguous) > 0 {
		return nil, fmt.Errorf("表名在多个模式中存在歧义，请指定模式或使用 模式.表名：%s", strings.Join(ambiguous, "；"))
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("找不到要导出的表：%s", strings.Join(missing, "、"))
	}
	return selected, nil
}

func splitDumpTableRef(kind, ref string) (schema, name string, qualified bool) {
	var toks []sqlToken
	for _, tok := range lexSQL(kind, ref) {
		if tok.Kind == tokSpace || tok.Kind == tokLineComment || tok.Kind == tokBlockComment {
			continue
		}
		toks = append(toks, tok)
	}
	if len(toks) == 3 && toks[1].Text == "." {
		s, ok1 := unquoteDumpRefIdent(toks[0])
		n, ok2 := unquoteDumpRefIdent(toks[2])
		if ok1 && ok2 && s != "" && n != "" {
			return s, n, true
		}
	}
	if len(toks) == 1 && toks[0].Kind == tokIdentQuote {
		if n, ok := unquoteDumpRefIdent(toks[0]); ok && n != "" {
			return "", n, false
		}
	}
	return "", ref, false
}

func unquoteDumpRefIdent(tok sqlToken) (string, bool) {
	switch tok.Kind {
	case tokWord:
		return tok.Text, true
	case tokIdentQuote:
		t := tok.Text
		if len(t) < 2 {
			return "", false
		}
		if t[0] == '"' {
			return strings.ReplaceAll(t[1:len(t)-1], `""`, `"`), true
		}
		if t[0] == '`' {
			return strings.ReplaceAll(t[1:len(t)-1], "``", "`"), true
		}
	}
	return "", false
}

func checkDumpComplete(ctx context.Context, o DumpOptions, notes []string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if o.Backup && len(notes) > 0 {
		return fmt.Errorf("备份不完整，已中止，未导出 %d 项（%s）", len(notes), strings.Join(notes, "、"))
	}
	return nil
}
