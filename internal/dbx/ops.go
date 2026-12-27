package dbx

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

var reSQLIdentWord = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func validPGParamList(params string) bool {
	if strings.ContainsAny(params, ";\r\n\x00") || strings.Contains(params, "--") || strings.Contains(params, "/*") || strings.Contains(params, "*/") {
		return false
	}
	depth := 0
	for _, tok := range lexSQL(Postgres, params) {
		if tok.Unterminated || tok.Kind == tokLineComment || tok.Kind == tokBlockComment {
			return false
		}
		if tok.Kind == tokOther {
			switch tok.Text {
			case ";":
				return false
			case "(":
				depth++
			case ")":
				depth--
				if depth < 0 {
					return false
				}
			}
		}
	}
	return depth == 0
}

// OpSQL 右键菜单里的操作 → 要执行的语句（先给用户看，确认后用 Exec 执行）。
//
//	create-db <名称> [charset]   drop-db <名称>
//	drop-table <表>  truncate <表>  drop-view <视图>  create-schema <名称>  rename <原名> <新名> [view]
func OpSQL(kind, db, schema, op string, args []string) ([]string, error) {
	need := func(n int) error {
		if len(args) < n || strings.TrimSpace(args[0]) == "" {
			return errors.New("缺少名称")
		}
		return nil
	}
	switch op {
	case "create-db":
		if err := need(1); err != nil {
			return nil, err
		}
		s := "CREATE DATABASE " + Quote(kind, args[0])
		if kind == MySQL {
			cs := "utf8mb4"
			if len(args) > 1 && args[1] != "" {
				cs = args[1]
			}
			if !reSQLIdentWord.MatchString(cs) {
				return nil, errors.New("字符集不合法")
			}
			s += " DEFAULT CHARACTER SET " + cs
		} else if len(args) > 1 && args[1] != "" {
			s += " ENCODING " + Literal(kind, args[1])
		}
		return []string{s}, nil
	case "drop-db":
		if err := need(1); err != nil {
			return nil, err
		}
		return []string{"DROP DATABASE " + Quote(kind, args[0])}, nil
	case "create-schema":
		if !postgresProtocol(kind) {
			return nil, errors.New("MySQL 没有模式（schema），请新建库")
		}
		if err := need(1); err != nil {
			return nil, err
		}
		return []string{"CREATE SCHEMA " + Quote(kind, args[0])}, nil
	case "drop-table":
		if err := need(1); err != nil {
			return nil, err
		}
		return []string{"DROP TABLE " + TableName(kind, db, schema, args[0])}, nil
	case "drop-view":
		if err := need(1); err != nil {
			return nil, err
		}
		return []string{"DROP VIEW " + TableName(kind, db, schema, args[0])}, nil
	case "rename": // rename <原名> <新名> [view]
		if len(args) < 2 || strings.TrimSpace(args[0]) == "" || strings.TrimSpace(args[1]) == "" {
			return nil, errors.New("缺少原名或新名")
		}
		from, to := args[0], strings.TrimSpace(args[1])
		if from == to {
			return nil, errors.New("新名和原名一样")
		}
		view := len(args) > 2 && args[2] == "view"
		if kind == MySQL {
			return []string{"RENAME TABLE " + TableName(kind, db, schema, from) + " TO " + TableName(kind, db, schema, to)}, nil
		}
		word := "TABLE"
		if view {
			word = "VIEW"
		}
		return []string{"ALTER " + word + " " + TableName(kind, db, schema, from) + " RENAME TO " + Quote(kind, to)}, nil
	case "truncate":
		if err := need(1); err != nil {
			return nil, err
		}
		return []string{"TRUNCATE TABLE " + TableName(kind, db, schema, args[0])}, nil
	case "drop-function", "drop-procedure": // <名称> [参数（PostgreSQL 区分重载）]
		if err := need(1); err != nil {
			return nil, err
		}
		word := "FUNCTION"
		if op == "drop-procedure" {
			word = "PROCEDURE"
		}
		if kind == MySQL {
			return []string{"DROP " + word + " " + TableName(kind, db, "", args[0])}, nil
		}
		params := ""
		if len(args) > 1 {
			params = args[1]
		}
		if !validPGParamList(params) {
			return nil, errors.New("参数不合法")
		}
		return []string{"DROP " + word + " " + TableName(kind, db, schema, args[0]) + "(" + params + ")"}, nil
	case "drop-trigger": // MySQL / SQLite：<名称>；PostgreSQL：<名称> <所属表名>
		if err := need(1); err != nil {
			return nil, err
		}
		if kind == MySQL {
			return []string{"DROP TRIGGER " + TableName(kind, db, "", args[0])}, nil
		}
		if kind == SQLite {
			return []string{"DROP TRIGGER " + Quote(kind, args[0])}, nil
		}
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			return nil, errors.New("缺少触发器所属表名")
		}
		return []string{"DROP TRIGGER " + Quote(kind, args[0]) + " ON " + TableName(kind, db, schema, args[1])}, nil
	case "enable-trigger", "disable-trigger": // PostgreSQL：<名称> <所属表名>
		if !postgresProtocol(kind) {
			return nil, errors.New("当前数据库不支持单独启用或禁用触发器")
		}
		if err := need(1); err != nil {
			return nil, err
		}
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			return nil, errors.New("缺少触发器所属表名")
		}
		action := "ENABLE"
		if op == "disable-trigger" {
			action = "DISABLE"
		}
		return []string{"ALTER TABLE " + TableName(kind, db, schema, args[1]) + " " + action + " TRIGGER " + Quote(kind, args[0])}, nil
	}
	return nil, fmt.Errorf("不认识的操作 %q", op)
}

// exportText 导出时一个值的写法；sqlLit 为 true 时写成 SQL 常量。
func exportText(v any, typ string, sqlLit bool, kind string) string {
	if v == nil {
		if sqlLit {
			return "NULL"
		}
		return ""
	}
	if b, ok := v.([]byte); ok && (IsBinaryType(typ) || !utf8.Valid(b) || sqlLit && bytes.IndexByte(b, 0) >= 0) {
		if !sqlLit {
			return fmt.Sprintf("%x", b)
		}
		if kind == MySQL {
			if len(b) == 0 {
				return "''"
			}
			return fmt.Sprintf("0x%x", b)
		}
		return fmt.Sprintf("'\\x%x'::bytea", b)
	}
	// PostgreSQL 用 1 BC 表示天文纪年的第 0 年。保留原月日，避免转换年份时改变闰日。
	if t, ok := v.(time.Time); ok && postgresProtocol(kind) && t.Year() <= 0 {
		layout := "-01-02"
		switch strings.ToUpper(typ) {
		case "DATE":
		case "TIMESTAMP":
			layout += " 15:04:05.999999"
		case "TIMESTAMPTZ":
			layout += " 15:04:05.999999-07:00"
		default:
			layout = ""
		}
		if layout != "" {
			value := fmt.Sprintf("%04d%s BC", 1-t.Year(), t.Format(layout))
			if sqlLit {
				return Literal(kind, value)
			}
			return value
		}
	}
	var s string
	switch x := cell(v, typ).(type) {
	case string:
		s = x
	case Cut:
		// cell 截断了长文本：导出要完整的
		if b, ok := v.([]byte); ok {
			s = string(b)
		} else {
			s = fmt.Sprint(v)
		}
	case Binary:
		if b, ok := v.([]byte); ok {
			if !sqlLit {
				return fmt.Sprintf("%x", b)
			}
			if kind == MySQL {
				if len(b) == 0 {
					return "''"
				}
				return fmt.Sprintf("0x%x", b)
			}
			return fmt.Sprintf("'\\x%x'::bytea", b)
		}
	default:
		s = fmt.Sprint(x)
	}
	if !sqlLit {
		return s
	}
	switch x := v.(type) {
	case int64:
		return s
	case float64:
		if math.IsNaN(x) {
			return Literal(kind, "NaN")
		}
		if math.IsInf(x, 1) {
			return Literal(kind, "Infinity")
		}
		if math.IsInf(x, -1) {
			return Literal(kind, "-Infinity")
		}
		return s
	case float32:
		f := float64(x)
		if math.IsNaN(f) {
			return Literal(kind, "NaN")
		}
		if math.IsInf(f, 1) {
			return Literal(kind, "Infinity")
		}
		if math.IsInf(f, -1) {
			return Literal(kind, "-Infinity")
		}
		return s
	case bool:
		if kind == MySQL {
			if x {
				return "1"
			}
			return "0"
		}
		return s
	}
	return Literal(kind, s)
}
