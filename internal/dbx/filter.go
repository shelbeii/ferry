package dbx

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Filter 表数据的一个筛选条件（像 Navicat 的筛选：列、运算、值）。
type Filter struct {
	Col    string `json:"col"`
	Op     string `json:"op"` // 见 filterOps
	Value  string `json:"value,omitempty"`
	Value2 string `json:"value2,omitempty"` // 介于：上限
	// Or 和前一个条件是「或」（默认「且」；第一个条件不看它）
	Or bool `json:"or,omitempty"`
	// Off 暂时不用这个条件（界面上取消勾选）
	Off bool `json:"off,omitempty"`
}

// Sort 按一列排序。
type Sort struct {
	Col  string `json:"col"`
	Desc bool   `json:"desc,omitempty"`
}

// 支持的运算。值都作为参数传给数据库（不拼进 SQL）。
var filterOps = map[string]bool{
	"=": true, "<>": true, "<": true, "<=": true, ">": true, ">=": true,
	"contains": true, "not-contains": true, "starts": true, "ends": true,
	"null": true, "not-null": true, "empty": true, "not-empty": true,
	"in": true, "not-in": true, "between": true, "not-between": true,
}

// BrowseOptions 翻页、排序、筛选。
type BrowseOptions struct {
	Where   string   // 用户直接写的条件（不含 WHERE）；和 Filters 同时有时用 AND 连起来
	Filters []Filter // 筛选
	Sorts   []Sort   // 排序（先按第一列）
	Offset  int
	Limit   int
}

// placeholders 按方言生成参数占位符：Postgres/Kingbase 是 $1、$2……，SQL Server 是 @p1、@p2……，其余为 ?。
type placeholders struct {
	kind string
	args []any
}

func (p *placeholders) add(v any) string {
	p.args = append(p.args, v)
	switch {
	case postgresProtocol(p.kind):
		return fmt.Sprintf("$%d", len(p.args))
	case p.kind == SQLServer:
		return fmt.Sprintf("@p%d", len(p.args))
	default:
		return "?"
	}
}

// likeEscape 「包含」等运算里，值里的 % _ 和转义符按原样匹配。
func likeEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// WhereSQL 筛选条件 → WHERE 后面的部分和参数。没有条件时返回空串。
func WhereSQL(kind, raw string, filters []Filter) (string, []any, error) {
	p := &placeholders{kind: kind}
	var b strings.Builder
	n := 0
	for _, f := range filters {
		if f.Off {
			continue
		}
		if strings.TrimSpace(f.Col) == "" {
			return "", nil, errors.New("筛选条件没有选列")
		}
		if !filterOps[f.Op] {
			return "", nil, fmt.Errorf("不认识的筛选运算 %q", f.Op)
		}
		col := Quote(kind, f.Col)
		// PostgreSQL / Kingbase 的 LIKE 只能用在文本上：其他类型的列先转成文本
		text := col
		if postgresProtocol(kind) {
			text = "CAST(" + col + " AS TEXT)"
		}
		esc := ` ESCAPE '\'`
		switch kind {
		case MySQL:
			esc = ` ESCAPE '\\'`
		case ClickHouse:
			esc = ""
		}
		var cond string
		switch f.Op {
		case "=", "<>", "<", "<=", ">", ">=":
			cond = col + " " + f.Op + " " + p.add(f.Value)
		case "contains":
			cond = text + " LIKE " + p.add("%"+likeEscape(f.Value)+"%") + esc
		case "not-contains":
			cond = text + " NOT LIKE " + p.add("%"+likeEscape(f.Value)+"%") + esc
		case "starts":
			cond = text + " LIKE " + p.add(likeEscape(f.Value)+"%") + esc
		case "ends":
			cond = text + " LIKE " + p.add("%"+likeEscape(f.Value)) + esc
		case "null":
			cond = col + " IS NULL"
		case "not-null":
			cond = col + " IS NOT NULL"
		case "empty":
			cond = "(" + col + " IS NULL OR " + text + " = '')"
		case "not-empty":
			cond = "(" + col + " IS NOT NULL AND " + text + " <> '')"
		case "in", "not-in":
			var items []string
			for _, v := range strings.Split(f.Value, ",") {
				if v = strings.TrimSpace(v); v != "" {
					items = append(items, p.add(v))
				}
			}
			if len(items) == 0 {
				return "", nil, fmt.Errorf("列 %s 的「在列表中」没有填值（多个值用逗号隔开）", f.Col)
			}
			word := " IN ("
			if f.Op == "not-in" {
				word = " NOT IN ("
			}
			cond = col + word + strings.Join(items, ", ") + ")"
		case "between", "not-between":
			word := " BETWEEN "
			if f.Op == "not-between" {
				word = " NOT BETWEEN "
			}
			cond = col + word + p.add(f.Value) + " AND " + p.add(f.Value2)
		}
		if n > 0 {
			if f.Or {
				b.WriteString(" OR ")
			} else {
				b.WriteString(" AND ")
			}
		}
		b.WriteString(cond)
		n++
	}
	built := b.String()
	raw = strings.TrimSpace(raw)
	if raw != "" {
		if hasUnterminatedSQL(kind, raw) {
			return "", nil, errors.New("筛选条件里有未闭合的引号或注释")
		}
		if len(Split(kind, raw)) > 1 {
			return "", nil, errors.New("筛选条件里不能有分号")
		}
		if kind == SQLServer {
			if err := checkSQLServerWhere(raw); err != nil {
				return "", nil, err
			}
		}
		if built != "" && rawHasPlaceholder(kind, raw) {
			return "", nil, errors.New("自定义筛选条件与结构化筛选混用时，不能包含未加引号的参数占位符")
		}
	}
	switch {
	case raw != "" && built != "":
		if usesQuestionPlaceholder(kind) {
			// 位置占位符 ? 方言把参数化条件放在前面，避免原始 WHERE 中复杂表达式影响占位符计数。
			return "(" + built + ") AND (" + raw + ")", p.args, nil
		}
		return "(" + raw + ") AND (" + built + ")", p.args, nil
	case raw != "":
		return raw, nil, nil
	}
	return built, p.args, nil
}

func usesQuestionPlaceholder(kind string) bool {
	return !postgresProtocol(kind) && kind != SQLServer
}

func checkSQLServerWhere(raw string) error {
	stmts, err := sqlServerStatements("SELECT 1 WHERE " + raw)
	if err != nil {
		return err
	}
	if len(stmts) != 1 {
		return errors.New("筛选条件只能是单个条件表达式")
	}
	stmts2, err := sqlServerStatements("SELECT 1 WHERE (" + raw + ")")
	if err != nil {
		return err
	}
	if len(stmts2) != 1 {
		return errors.New("筛选条件只能是单个条件表达式")
	}
	return nil
}

func rawHasPlaceholder(kind, raw string) bool {
	tokens := lexSQL(kind, raw)
	for i, tok := range tokens {
		if tok.Kind != tokOther {
			continue
		}
		if usesQuestionPlaceholder(kind) && tok.Text == "?" {
			return true
		}
		if postgresProtocol(kind) && tok.Text == "$" && i+1 < len(tokens) && tokens[i+1].Kind == tokOther &&
			len(tokens[i+1].Text) == 1 && tokens[i+1].Text[0] >= '1' && tokens[i+1].Text[0] <= '9' {
			return true
		}
		if kind == SQLServer && tok.Text == "@" && (i == 0 || tokens[i-1].Text != "@") &&
			i+1 < len(tokens) && tokens[i+1].Kind == tokWord {
			return true
		}
	}
	return false
}

// OrderSQL 排序 → ORDER BY 后面的部分。
func OrderSQL(kind string, sorts []Sort) string {
	var parts []string
	for _, s := range sorts {
		if strings.TrimSpace(s.Col) == "" {
			continue
		}
		p := Quote(kind, s.Col)
		if s.Desc {
			p += " DESC"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

// selectSQL 读表数据的查询（带条件、排序）。
func selectSQL(kind, dbName, schema, table string, o BrowseOptions) (string, []any, error) {
	q := "SELECT * FROM " + TableName(kind, dbName, schema, table)
	w, args, err := WhereSQL(kind, o.Where, o.Filters)
	if err != nil {
		return "", nil, err
	}
	if w != "" {
		q += " WHERE " + w
	}
	if ob := OrderSQL(kind, o.Sorts); ob != "" {
		q += " ORDER BY " + ob
	}
	return q, args, nil
}

// Rows 读表数据的一页。
func (cl *Client) Rows(ctx context.Context, dbName, schema, table string, o BrowseOptions) (*Result, error) {
	if adapterSQL(cl.Conn.Kind) && cl.Conn.Kind != Kingbase {
		return cl.readOnlySQLRows(ctx, dbName, schema, table, o)
	}
	q, args, err := selectSQL(cl.Conn.Kind, dbName, schema, table, o)
	if err != nil {
		return nil, err
	}
	if cl.isTiDB() && strings.TrimSpace(o.Where) != "" {
		if err := checkTiDBRead(cl.databaseName(dbName), q); err != nil {
			return nil, err
		}
	}
	if o.Limit <= 0 || o.Limit > 10000 {
		o.Limit = 200
	}
	page := fmt.Sprintf(" LIMIT %d", o.Limit+1)
	if o.Offset > 0 {
		page += fmt.Sprintf(" OFFSET %d", o.Offset)
	}
	r, err := cl.readQuery(ctx, dbName, q+page, args, o.Limit, strings.TrimSpace(o.Where) != "")
	if err != nil {
		return nil, err
	}
	// 给「在查询里打开」用：参数代入后的语句，LIMIT 是一页的行数
	r.SQL = Stmt{SQL: q, Args: args}.Preview(cl.Conn.Kind) + fmt.Sprintf(" LIMIT %d", o.Limit)
	return r, nil
}

// Count 表（按条件）的行数。
func (cl *Client) Count(ctx context.Context, dbName, schema, table string, o BrowseOptions) (int64, error) {
	kind := cl.Conn.Kind
	q := "SELECT COUNT(*) FROM " + TableName(kind, dbName, schema, table)
	w, args, err := WhereSQL(kind, o.Where, o.Filters)
	if err != nil {
		return 0, err
	}
	if w != "" {
		q += " WHERE " + w
	}
	var n int64
	if strings.TrimSpace(o.Where) != "" {
		if kind == SQLServer {
			stmts, serr := sqlServerStatements(q)
			if serr != nil {
				return 0, serr
			}
			if len(stmts) != 1 {
				return 0, errors.New("SQL Server 筛选条件只能生成单条只读查询")
			}
		}
		if cl.isTiDB() {
			if err := checkTiDBRead(cl.databaseName(dbName), q); err != nil {
				return 0, err
			}
		}
		if adapterSQL(kind) && kind != Kingbase {
			// 达梦/SQLite/SQLServer/ClickHouse 带手写 WHERE 时走统一只读会话（含达梦 SP_SET_SESSION_READONLY(1) 与只读连接池），避免表达式副作用改数据。
			rq, done, err := cl.readSession(ctx, dbName)
			if err != nil {
				return 0, cl.explain(err)
			}
			defer done()
			rows, err := rq.QueryContext(ctx, q, args...)
			if err != nil {
				return 0, cl.explain(err)
			}
			defer rows.Close()
			if rows.Next() {
				if err := rows.Scan(&n); err != nil {
					return 0, cl.explain(err)
				}
			}
			if err := rows.Err(); err != nil {
				return 0, cl.explain(err)
			}
			return n, nil
		}
		db, err := cl.DB(ctx, dbName)
		if err != nil {
			return 0, err
		}
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return 0, cl.explain(err)
		}
		defer tx.Rollback()
		if err := tx.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			return 0, cl.explain(err)
		}
		return n, nil
	}
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return 0, err
	}
	if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, cl.explain(err)
	}
	return n, nil
}

// readQuery 执行一条表数据查询。只有带手写 WHERE 时才包只读事务（防止手写条件含写副作用），
// 纯浏览/翻页/排序/结构化筛选直接执行单条 SELECT，避免每次多出 BEGIN + ROLLBACK 两次往返。
func (cl *Client) readQuery(ctx context.Context, dbName, q string, args []any, max int, useReadOnlyTx bool) (*Result, error) {
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	var rows *sql.Rows
	if useReadOnlyTx {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, cl.explain(err)
		}
		defer tx.Rollback()
		rows, err = tx.QueryContext(ctx, q, args...)
	} else {
		rows, err = db.QueryContext(ctx, q, args...)
	}
	if err != nil {
		return nil, cl.explain(err)
	}
	defer rows.Close()
	cols, data, more, err := readRows(rows, max)
	if err != nil {
		return nil, cl.explain(err)
	}
	return &Result{SQL: q, Columns: cols, Rows: data, More: more, Ms: time.Since(start).Milliseconds()}, nil
}
