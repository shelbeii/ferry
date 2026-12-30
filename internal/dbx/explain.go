package dbx

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// ExplainStep 执行计划中的一个节点或步骤。
type ExplainStep struct {
	ID       string `json:"id,omitempty"`
	Node     string `json:"node"`
	Relation string `json:"relation,omitempty"`
	Access   string `json:"access,omitempty"`
	Index    string `json:"index,omitempty"`
	Rows     *int64 `json:"rows,omitempty"`
	Cost     string `json:"cost,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Warning  string `json:"warning,omitempty"`
}

// ExplainResult SQL 执行计划结果（支持 MySQL/MariaDB、PostgreSQL/Kingbase、SQLite 及通用回退）。
type ExplainResult struct {
	SQL      string        `json:"sql"`
	Dialect  string        `json:"dialect"`
	Format   string        `json:"format"` // json | table
	Steps    []ExplainStep `json:"steps"`
	Warnings []string      `json:"warnings,omitempty"`
	Raw      string        `json:"raw,omitempty"`
	Columns  []Column      `json:"columns,omitempty"`
	Rows     [][]any       `json:"rows,omitempty"`
	Ms       int64         `json:"ms"`
}

// Explain 对单条 SQL 查询执行只读 EXPLAIN（不会实际执行 DML 写入），返回结构化步骤、警告与原始表格/JSON。
func (cl *Client) Explain(ctx context.Context, dbName, src string) (*ExplainResult, error) {
	kind := cl.Conn.Kind
	if kind == Redis || kind == MongoDB {
		return nil, errors.New("此连接不支持 SQL 执行计划")
	}
	if kind == SQLServer {
		return nil, errors.New("SQL Server 暂不支持自动执行计划分析")
	}
	stmts := Split(kind, src)
	if len(stmts) == 0 {
		return nil, errors.New("请先输入或选中要分析的 SQL 语句")
	}
	if len(stmts) > 1 {
		return nil, errors.New("执行计划一次只能分析一条 SQL 语句，请选中其中一条再点执行计划")
	}
	stmt := strings.TrimSpace(stmts[0])
	if hasUnterminatedSQL(kind, stmt) {
		return nil, errors.New("SQL 里有未闭合的引号或注释")
	}
	if kind == MySQL && mySQLDirective(stmt) {
		return nil, errors.New("执行计划不支持包含 /*! / /*M! / /*T! 可执行指令注释的语句")
	}
	// 防止对写语句或用户误写的 EXPLAIN ANALYZE 触发实际写入
	first := FirstWord(kind, stmt)
	if first == "EXPLAIN" {
		return nil, errors.New("请直接输入 SELECT / WITH 等查询语句，无需手写 EXPLAIN 前缀")
	}
	switch first {
	case "SELECT", "WITH", "TABLE", "VALUES":
	default:
		return nil, fmt.Errorf("执行计划仅支持分析 SELECT / WITH 查询语句（当前为 %s）", first)
	}
	if reModify.MatchString(stmtFlat(kind, stmt)) {
		return nil, errors.New("执行计划仅支持只读查询，不能包含数据修改语句")
	}
	cleanStmt := strings.TrimSpace(stripAllComments(kind, stmt))
	if cleanStmt == "" {
		return nil, errors.New("请先输入或选中要分析的 SQL 语句")
	}

	start := time.Now()
	res := &ExplainResult{SQL: stmt, Dialect: kind, Steps: []ExplainStep{}}

	switch kind {
	case MySQL:
		if err := cl.explainMySQL(ctx, dbName, cleanStmt, res); err != nil {
			return nil, cl.explain(err)
		}
	case Postgres, Kingbase:
		if err := cl.explainPostgres(ctx, dbName, cleanStmt, res); err != nil {
			return nil, cl.explain(err)
		}
	case SQLite:
		if err := cl.explainSQLite(ctx, dbName, cleanStmt, res); err != nil {
			return nil, cl.explain(err)
		}
	default:
		if err := cl.explainGeneric(ctx, dbName, "EXPLAIN "+cleanStmt, res); err != nil {
			return nil, cl.explain(err)
		}
	}
	res.Ms = time.Since(start).Milliseconds()
	// 汇总步骤警告（去重保序）
	seen := map[string]bool{}
	for _, s := range res.Steps {
		if s.Warning != "" && !seen[s.Warning] {
			seen[s.Warning] = true
			res.Warnings = append(res.Warnings, s.Warning)
		}
	}
	return res, nil
}

func (cl *Client) explainMySQL(ctx context.Context, dbName, stmt string, out *ExplainResult) error {
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := cl.withCancelStop(ctx, dbName, conn)
	defer stop()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var raw string
	if err := tx.QueryRowContext(ctx, "EXPLAIN FORMAT=JSON "+stmt).Scan(&raw); err == nil && strings.HasPrefix(strings.TrimSpace(raw), "{") {
		out.Format = "json"
		out.Raw = raw
		out.Steps = parseMySQLExplainJSON(raw)
		return nil
	}
	rows, err := tx.QueryContext(ctx, "EXPLAIN "+stmt)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, data, _, err := readRows(rows, 200)
	if err != nil {
		return err
	}
	out.Format = "table"
	out.Columns = cols
	out.Rows = data
	out.Steps = parseMySQLExplainTable(cols, data)
	return nil
}

func (cl *Client) explainPostgres(ctx context.Context, dbName, stmt string, out *ExplainResult) error {
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := cl.withCancelStop(ctx, dbName, conn)
	defer stop()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, spErr := tx.ExecContext(ctx, "SAVEPOINT ferry_explain")

	var raw string
	jsonErr := tx.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+stmt).Scan(&raw)
	if jsonErr == nil && strings.HasPrefix(strings.TrimSpace(raw), "[") {
		out.Format = "json"
		out.Raw = raw
		out.Steps = parsePostgresExplainJSON(raw)
		return nil
	}
	if jsonErr != nil {
		if ctx.Err() != nil || isConnError(jsonErr) || !shouldFallbackExplainJSON(jsonErr) {
			return jsonErr
		}
		if spErr != nil {
			return jsonErr
		}
		if _, rbErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT ferry_explain"); rbErr != nil {
			return jsonErr
		}
	}
	rows, err := tx.QueryContext(ctx, "EXPLAIN "+stmt)
	if err != nil {
		if jsonErr != nil && ErrorCode(err) == "25P02" {
			return jsonErr
		}
		return err
	}
	defer rows.Close()
	cols, data, _, err := readRows(rows, 200)
	if err != nil {
		return err
	}
	out.Format = "table"
	out.Columns = cols
	out.Rows = data
	for i, row := range data {
		if len(row) > 0 {
			line := fmt.Sprint(row[0])
			step := ExplainStep{ID: strconv.Itoa(i + 1), Node: strings.TrimSpace(line)}
			if strings.Contains(line, "Seq Scan") {
				step.Access = "Seq Scan"
				step.Warning = "存在全表顺序扫描（Seq Scan）"
			}
			out.Steps = append(out.Steps, step)
		}
	}
	return nil
}

// shouldFallbackExplainJSON 判断 EXPLAIN (FORMAT JSON) 报错是否可能源于服务端不支持 FORMAT JSON 语法：
// 对表不存在（42P01）、列不存在（42703）、权限不足（42501）等明确查询错误直接返回原始错误，不浪费往返也不触发 25P02。
func shouldFallbackExplainJSON(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code == "0A000" || pe.Code == "42601"
	}
	s := strings.ToLower(err.Error())
	for _, kw := range []string{"format", "json", "not supported", "unsupported", "unrecognized", "syntax"} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

func (cl *Client) explainSQLite(ctx context.Context, dbName, stmt string, out *ExplainResult) error {
	q, release, err := cl.readSession(ctx, dbName)
	if err != nil {
		return err
	}
	defer release()
	rows, err := q.QueryContext(ctx, "EXPLAIN QUERY PLAN "+stmt)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, data, _, err := readRows(rows, 200)
	if err != nil {
		return err
	}
	out.Format = "table"
	out.Columns = cols
	out.Rows = data
	out.Steps = parseSQLiteExplainRows(data)
	return nil
}

func (cl *Client) explainGeneric(ctx context.Context, dbName, query string, out *ExplainResult) error {
	r := cl.readOnlySQL(ctx, dbName, query, 200)
	if r.Error != "" {
		return errors.New(r.Error)
	}
	out.Format = "table"
	out.Columns = r.Columns
	out.Rows = r.Rows
	for i, row := range r.Rows {
		parts := make([]string, 0, len(row))
		for _, cell := range row {
			if cell != nil {
				parts = append(parts, fmt.Sprint(cell))
			}
		}
		out.Steps = append(out.Steps, ExplainStep{ID: strconv.Itoa(i + 1), Node: strings.Join(parts, " | ")})
	}
	return nil
}

// parseMySQLExplainJSON 递归提取 MySQL EXPLAIN FORMAT=JSON 中的 table / ordering / grouping 节点。
func parseMySQLExplainJSON(raw string) []ExplainStep {
	var root any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return nil
	}
	var steps []ExplainStep
	var walk func(v any, parent string)
	walk = func(v any, parent string) {
		switch x := v.(type) {
		case map[string]any:
			if tbl, ok := x["table"].(map[string]any); ok {
				name := asStr(tbl["table_name"])
				access := asStr(tbl["access_type"])
				key := asStr(tbl["key"])
				var rowsPtr *int64
				if r, ok := asInt64(tbl["rows_examined_per_scan"]); ok {
					rowsPtr = &r
				} else if r, ok := asInt64(tbl["rows_produced_per_join"]); ok {
					rowsPtr = &r
				}
				cost := ""
				if ci, ok := tbl["cost_info"].(map[string]any); ok {
					cost = asStr(ci["read_cost"])
				}
				var detail []string
				if cond := asStr(tbl["attached_condition"]); cond != "" {
					detail = append(detail, cond)
				}
				if used, ok := tbl["using_index"].(bool); ok && used {
					detail = append(detail, "Using index")
				}
				warn := ""
				if strings.EqualFold(access, "ALL") {
					warn = fmt.Sprintf("表 %s 全表扫描（type=ALL）", name)
				} else if strings.EqualFold(access, "index") {
					warn = fmt.Sprintf("表 %s 全索引扫描（type=index）", name)
				}
				steps = append(steps, ExplainStep{
					ID:       strconv.Itoa(len(steps) + 1),
					Node:     parent,
					Relation: name,
					Access:   access,
					Index:    key,
					Rows:     rowsPtr,
					Cost:     cost,
					Detail:   strings.Join(detail, "; "),
					Warning:  warn,
				})
			}
			for k, val := range x {
				if k == "table" {
					continue
				}
				if k == "ordering_operation" {
					if m, ok := val.(map[string]any); ok && m["using_filesort"] == true {
						steps = append(steps, ExplainStep{
							ID:      strconv.Itoa(len(steps) + 1),
							Node:    "Sort",
							Detail:  "Using filesort",
							Warning: "触发外部/内存排序（Using filesort）",
						})
					}
				}
				if k == "grouping_operation" {
					if m, ok := val.(map[string]any); ok && m["using_temporary_table"] == true {
						steps = append(steps, ExplainStep{
							ID:      strconv.Itoa(len(steps) + 1),
							Node:    "Group",
							Detail:  "Using temporary",
							Warning: "触发临时表（Using temporary）",
						})
					}
				}
				walk(val, k)
			}
		case []any:
			for _, item := range x {
				walk(item, parent)
			}
		}
	}
	walk(root, "query_block")
	return steps
}

func parseMySQLExplainTable(cols []Column, rows [][]any) []ExplainStep {
	idx := map[string]int{}
	for i, c := range cols {
		idx[strings.ToLower(c.Name)] = i
	}
	get := func(r []any, k string) string {
		if i, ok := idx[k]; ok && i < len(r) && r[i] != nil {
			return fmt.Sprint(r[i])
		}
		return ""
	}
	out := make([]ExplainStep, 0, len(rows))
	for i, r := range rows {
		tbl := get(r, "table")
		typ := get(r, "type")
		key := get(r, "key")
		extra := get(r, "extra")
		var rowsPtr *int64
		if n, err := strconv.ParseInt(get(r, "rows"), 10, 64); err == nil {
			rowsPtr = &n
		}
		var warns []string
		if strings.EqualFold(typ, "ALL") {
			warns = append(warns, fmt.Sprintf("表 %s 全表扫描（type=ALL）", tbl))
		}
		if strings.Contains(extra, "Using filesort") {
			warns = append(warns, "触发排序（Using filesort）")
		}
		if strings.Contains(extra, "Using temporary") {
			warns = append(warns, "触发临时表（Using temporary）")
		}
		out = append(out, ExplainStep{
			ID:       strconv.Itoa(i + 1),
			Node:     get(r, "select_type"),
			Relation: tbl,
			Access:   typ,
			Index:    key,
			Rows:     rowsPtr,
			Detail:   extra,
			Warning:  strings.Join(warns, "；"),
		})
	}
	return out
}

// parsePostgresExplainJSON 递归解析 PostgreSQL / KingbaseES 的 EXPLAIN (FORMAT JSON) 输出。
func parsePostgresExplainJSON(raw string) []ExplainStep {
	var arr []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &arr); err != nil || len(arr) == 0 {
		return nil
	}
	var steps []ExplainStep
	var walk func(node map[string]any, depth int)
	walk = func(node map[string]any, depth int) {
		if node == nil {
			return
		}
		nodeType := asStr(node["Node Type"])
		rel := asStr(node["Relation Name"])
		indexName := asStr(node["Index Name"])
		var rowsPtr *int64
		if r, ok := asInt64(node["Plan Rows"]); ok {
			rowsPtr = &r
		}
		cost := ""
		if tc, ok := node["Total Cost"]; ok {
			cost = fmt.Sprintf("%.2f", asFloat(tc))
		}
		var details []string
		if cond := asStr(node["Filter"]); cond != "" {
			details = append(details, "Filter: "+cond)
		}
		if cond := asStr(node["Index Cond"]); cond != "" {
			details = append(details, "Index Cond: "+cond)
		}
		if cond := asStr(node["Hash Cond"]); cond != "" {
			details = append(details, "Hash Cond: "+cond)
		}
		warn := ""
		if nodeType == "Seq Scan" {
			if rel != "" {
				warn = fmt.Sprintf("表 %s 全表顺序扫描（Seq Scan）", rel)
			} else {
				warn = "存在全表顺序扫描（Seq Scan）"
			}
		}
		prefix := ""
		if depth > 0 {
			prefix = strings.Repeat("  ", depth) + "↳ "
		}
		steps = append(steps, ExplainStep{
			ID:       strconv.Itoa(len(steps) + 1),
			Node:     prefix + nodeType,
			Relation: rel,
			Access:   nodeType,
			Index:    indexName,
			Rows:     rowsPtr,
			Cost:     cost,
			Detail:   strings.Join(details, "; "),
			Warning:  warn,
		})
		if children, ok := node["Plans"].([]any); ok {
			for _, ch := range children {
				if m, ok := ch.(map[string]any); ok {
					walk(m, depth+1)
				}
			}
		}
	}
	walk(arr[0].Plan, 0)
	return steps
}

// parseSQLiteExplainRows 解析 SQLite EXPLAIN QUERY PLAN 的 (id, parent, notused, detail) 行。
func parseSQLiteExplainRows(rows [][]any) []ExplainStep {
	out := make([]ExplainStep, 0, len(rows))
	for i, r := range rows {
		detail := ""
		id := strconv.Itoa(i + 1)
		if len(r) >= 4 {
			id = fmt.Sprint(r[0])
			detail = fmt.Sprint(r[3])
		} else if len(r) > 0 {
			detail = fmt.Sprint(r[len(r)-1])
		}
		upper := strings.ToUpper(detail)
		access := "PLAN"
		warn := ""
		switch {
		case strings.Contains(upper, "SEARCH "):
			access = "SEARCH"
		case strings.Contains(upper, "SCAN "):
			access = "SCAN"
			if !strings.Contains(upper, "USING INDEX") && !strings.Contains(upper, "USING COVERING INDEX") && !strings.Contains(upper, "SUBQUERY") {
				warn = "全表扫描（" + detail + "）"
			}
		}
		out = append(out, ExplainStep{
			ID:      id,
			Node:    detail,
			Access:  access,
			Detail:  detail,
			Warning: warn,
		})
	}
	return out
}

func asStr(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		return n, err == nil
	}
	return 0, false
}
