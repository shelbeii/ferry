package dbx

// 触发器：列表（按库或按表）、看定义、新建/修改保存。删除和 PostgreSQL 启停走 OpSQL（drop-trigger、enable-trigger、disable-trigger）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

// Trigger 表（或视图）上的一个触发器。
type Trigger struct {
	Schema      string `json:"schema,omitempty"`      // PostgreSQL：所属表的模式
	Table       string `json:"table"`                 // 所属表名（或视图名）
	Name        string `json:"name"`                  // 触发器名
	Timing      string `json:"timing,omitempty"`      // BEFORE | AFTER | INSTEAD OF
	Event       string `json:"event,omitempty"`       // INSERT | UPDATE | DELETE（PG 可为多事件拼接，如 INSERT OR UPDATE）
	Orientation string `json:"orientation,omitempty"` // ROW | STATEMENT
	Enabled     *bool  `json:"enabled,omitempty"`     // PostgreSQL：true 启用 / false 禁用（MySQL 为 nil）
	Created     string `json:"created,omitempty"`     // MySQL 创建时间
	Statement   string `json:"statement,omitempty"`   // MySQL 触发动作体（用于列表预览与 AI 摘要）
	Def         string `json:"def,omitempty"`         // PostgreSQL / SQLite 完整 CREATE TRIGGER 语句
}

// TriggerRef 指定一个触发器（看定义、编辑保存）。
type TriggerRef struct {
	Schema string `json:"schema,omitempty"`
	Table  string `json:"table,omitempty"` // PostgreSQL 必需（同库不同表可重名）
	Name   string `json:"name"`
}

// Triggers 列出库（或指定 schema / 表）里的触发器。
func (cl *Client) Triggers(ctx context.Context, dbName, schema, table string) ([]Trigger, error) {
	switch cl.Conn.Kind {
	case MySQL, Postgres, Kingbase, SQLite:
	default:
		return []Trigger{}, nil
	}
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return nil, err
	}
	return cl.triggersOnDB(ctx, db, dbName, schema, table)
}

func (cl *Client) triggersOnDB(ctx context.Context, db *sql.DB, dbName, schema, table string) ([]Trigger, error) {
	out := []Trigger{}
	switch cl.Conn.Kind {
	case MySQL:
		dbName = cl.databaseName(dbName)
		q := `SELECT TRIGGER_NAME, EVENT_OBJECT_TABLE, IFNULL(ACTION_TIMING, ''), IFNULL(EVENT_MANIPULATION, ''),
				IFNULL(ACTION_ORIENTATION, ''), IFNULL(DATE_FORMAT(CREATED, '%Y-%m-%d %H:%i:%s'), ''), IFNULL(ACTION_STATEMENT, '')
			FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = ?`
		args := []any{dbName}
		if table != "" {
			q += ` AND EVENT_OBJECT_TABLE = ?`
			args = append(args, table)
		}
		q += ` ORDER BY EVENT_OBJECT_TABLE, ACTION_ORDER, TRIGGER_NAME`
		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, cl.explain(err)
		}
		defer rows.Close()
		for rows.Next() {
			var t Trigger
			if err := rows.Scan(&t.Name, &t.Table, &t.Timing, &t.Event, &t.Orientation, &t.Created, &t.Statement); err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, rows.Err()

	case SQLite:
		q := `SELECT name, tbl_name, COALESCE(sql, '') FROM sqlite_master WHERE type = 'trigger'`
		var args []any
		if table != "" {
			q += ` AND tbl_name = ?`
			args = append(args, table)
		}
		q += ` ORDER BY tbl_name, name`
		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, cl.explain(err)
		}
		defer rows.Close()
		for rows.Next() {
			var t Trigger
			if err := rows.Scan(&t.Name, &t.Table, &t.Def); err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, rows.Err()

	default: // PostgreSQL / Kingbase
		q := `SELECT n.nspname, c.relname, t.tgname, t.tgtype::int, t.tgenabled::text, pg_get_triggerdef(t.oid, true)
			FROM pg_trigger t
			JOIN pg_class c ON c.oid = t.tgrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE NOT t.tgisinternal
				AND n.nspname NOT IN ('pg_catalog', 'information_schema')
				AND n.nspname NOT LIKE 'pg\_toast%' AND n.nspname NOT LIKE 'pg\_temp%'`
		var args []any
		if table != "" {
			if schema == "" {
				schema = "public"
			}
			q += ` AND n.nspname = $1 AND c.relname = $2`
			args = append(args, schema, table)
		} else if schema != "" {
			q += ` AND n.nspname = $1`
			args = append(args, schema)
		}
		q += ` ORDER BY n.nspname <> 'public', n.nspname, c.relname, t.tgname`
		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, cl.explain(err)
		}
		defer rows.Close()
		for rows.Next() {
			var t Trigger
			var tgtype int
			var enabledCode string
			var def sql.NullString
			if err := rows.Scan(&t.Schema, &t.Table, &t.Name, &tgtype, &enabledCode, &def); err != nil {
				return nil, err
			}
			t.Timing, t.Event, t.Orientation = decodePGTriggerType(tgtype)
			enabled := enabledCode != "D"
			t.Enabled = &enabled
			t.Def = strings.TrimSpace(def.String)
			out = append(out, t)
		}
		return out, rows.Err()
	}
}

// decodePGTriggerType 解析 pg_trigger.tgtype 位掩码（PostgreSQL / Kingbase 通用）。
// 位定义见 PostgreSQL src/include/catalog/pg_trigger.h：
//   - bit 0 (1):  ROW（未置位则为 STATEMENT）
//   - bit 1 (2):  BEFORE
//   - bit 2 (4):  INSERT
//   - bit 3 (8):  DELETE
//   - bit 4 (16): UPDATE
//   - bit 5 (32): TRUNCATE
//   - bit 6 (64): INSTEAD OF
func decodePGTriggerType(tgtype int) (timing, event, orientation string) {
	orientation = "STATEMENT"
	if tgtype&(1<<0) != 0 {
		orientation = "ROW"
	}
	switch {
	case tgtype&(1<<6) != 0:
		timing = "INSTEAD OF"
	case tgtype&(1<<1) != 0:
		timing = "BEFORE"
	default:
		timing = "AFTER"
	}
	var events []string
	if tgtype&(1<<2) != 0 {
		events = append(events, "INSERT")
	}
	if tgtype&(1<<4) != 0 {
		events = append(events, "UPDATE")
	}
	if tgtype&(1<<3) != 0 {
		events = append(events, "DELETE")
	}
	if tgtype&(1<<5) != 0 {
		events = append(events, "TRUNCATE")
	}
	event = strings.Join(events, " OR ")
	return timing, event, orientation
}

// TriggerDef 读取单个触发器的完整 CREATE TRIGGER 定义（MySQL 已剥离 DEFINER）。
func (cl *Client) TriggerDef(ctx context.Context, dbName string, ref TriggerRef) (string, error) {
	if strings.TrimSpace(ref.Name) == "" {
		return "", errors.New("没有指定触发器名称")
	}
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return "", err
	}
	if cl.Conn.Kind == MySQL {
		def, err := mysqlTriggerDef(ctx, db, dbName, ref.Name)
		if err != nil {
			return "", cl.explain(err)
		}
		return stripMySQLDefiner(def), nil
	}
	if cl.Conn.Kind == SQLite {
		var def sql.NullString
		err = db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, ref.Name).Scan(&def)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !def.Valid) {
			return "", fmt.Errorf("没有找到触发器 %s（可能已经删了，刷新一下）", ref.Name)
		}
		if err != nil {
			return "", cl.explain(err)
		}
		return strings.TrimSpace(def.String), nil
	}
	if strings.TrimSpace(ref.Table) == "" {
		return "", errors.New("PostgreSQL 查看触发器需要指定所属表名")
	}
	schema := ref.Schema
	if schema == "" {
		schema = "public"
	}
	var def sql.NullString
	err = db.QueryRowContext(ctx, `SELECT pg_get_triggerdef(t.oid, true)
		FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT t.tgisinternal AND n.nspname = $1 AND c.relname = $2 AND t.tgname = $3`,
		schema, ref.Table, ref.Name).Scan(&def)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !def.Valid) {
		return "", fmt.Errorf("没有找到触发器 %s（可能已经删了，刷新一下）", ref.Name)
	}
	if err != nil {
		return "", cl.explain(err)
	}
	return strings.TrimSpace(def.String), nil
}

// mysqlTriggerDef SHOW CREATE TRIGGER 里的原始定义（保留 DEFINER，供修改失败回滚使用）。
func mysqlTriggerDef(ctx context.Context, db *sql.DB, dbName, name string) (string, error) {
	rows, err := db.QueryContext(ctx, "SHOW CREATE TRIGGER "+TableName(MySQL, dbName, "", name))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", err
		}
		return "", fmt.Errorf("没有找到触发器 %s（可能已经删了，刷新一下）", name)
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return "", err
	}
	for i, c := range cols {
		if strings.EqualFold(c, "SQL Original Statement") {
			if !vals[i].Valid || vals[i].String == "" {
				return "", errors.New("看不到触发器定义：需要这个库的 TRIGGER 权限")
			}
			return vals[i].String, nil
		}
	}
	return "", errors.New("看不到触发器定义")
}

// triggerHead 保存的语句只能是 CREATE TRIGGER（前面可以有注释）。
var triggerHead = regexp.MustCompile(`(?is)^\s*(?:(?:--[^\n]*(?:\n|$)|/\*.*?\*/)\s*)*CREATE\s+(?:OR\s+REPLACE\s+)?(?:DEFINER\s*=\s*\S+\s+)?(?:CONSTRAINT\s+)?TRIGGER\s`)

// TriggerSQL 整理要保存的触发器定义：去掉末尾分号（MySQL 单语句执行），不允许 DELIMITER。
func TriggerSQL(text string) (string, error) {
	s := strings.TrimSpace(text)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	if s == "" {
		return "", errors.New("触发器定义是空的")
	}
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "DELIMITER") {
			return "", errors.New("这里不用写 DELIMITER：整段作为一条语句发给数据库")
		}
	}
	if !triggerHead.MatchString(s) {
		return "", errors.New("这里只能写 CREATE TRIGGER（建触发器的语句）")
	}
	return s, nil
}

// sqliteExecSingle 通过底层 sqlite3.Conn.Prepare 校验并只执行单条语句，允许 BEGIN ...; END 内部分号，
// 但严格拒绝尾部附带的任何额外 SQL 语句。
func sqliteExecSingle(ctx context.Context, conn *sql.Conn, s string) error {
	if hasUnterminatedSQL(SQLite, s) {
		return errors.New("触发器定义里有未闭合的引号或注释")
	}
	used := false
	err := conn.Raw(func(drv any) error {
		c, ok := drv.(sqlitedriver.Conn)
		if !ok {
			return nil
		}
		used = true
		raw := c.Raw()
		stmt, tail, err := raw.Prepare(s)
		if err != nil {
			return err
		}
		if stmt == nil {
			return errors.New("触发器定义是空的")
		}
		defer stmt.Close()
		rem := strings.TrimSpace(stripAllComments(SQLite, tail))
		rem = strings.TrimSpace(strings.Trim(rem, ";"))
		if rem != "" {
			return errors.New("这里只能写一条 CREATE TRIGGER 语句，不能附带其他 SQL")
		}
		oldCtx := raw.SetInterrupt(ctx)
		defer raw.SetInterrupt(oldCtx)
		return stmt.Exec()
	})
	if used {
		return err
	}
	_, err = conn.ExecContext(ctx, s)
	return err
}

// SaveTrigger 保存触发器：old 为空表示新建。
//   - MySQL 不支持 CREATE OR REPLACE TRIGGER：先读取原定义，再 DROP + CREATE，建不成时自动建回原触发器。
//   - PostgreSQL 在事务内执行 DROP + CREATE（兼容 PG 14 之前版本且支持改名），新定义有误时事务整体回滚，原触发器不受影响。
func (cl *Client) SaveTrigger(ctx context.Context, dbName string, old *TriggerRef, text string) error {
	if cl.Conn.ReadOnly {
		return ErrReadOnly
	}
	s, err := TriggerSQL(text)
	if err != nil {
		return err
	}
	if postgresProtocol(cl.Conn.Kind) {
		if err := checkSinglePGDef(cl.Conn.Kind, s, "CREATE TRIGGER"); err != nil {
			return err
		}
	} else if hasUnterminatedSQL(cl.Conn.Kind, s) {
		return errors.New("触发器定义里有未闭合的引号或注释")
	}
	defer cl.invalidateTableInfo(dbName)
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return cl.explain(err)
	}
	defer conn.Close()

	if old == nil {
		switch {
		case cl.Conn.Kind == SQLite:
			if err := sqliteExecSingle(ctx, conn, s); err != nil {
				return cl.explain(err)
			}
		case postgresProtocol(cl.Conn.Kind):
			if err := pgExecSingle(ctx, conn, conn, s); err != nil {
				return cl.explain(err)
			}
		default:
			if _, err := conn.ExecContext(ctx, s); err != nil {
				return cl.explain(err)
			}
		}
		return nil
	}

	if cl.Conn.Kind == MySQL {
		prev, err := mysqlTriggerDef(ctx, db, dbName, old.Name)
		if err != nil {
			return cl.explain(err)
		}
		if _, err := conn.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+TableName(MySQL, dbName, "", old.Name)); err != nil {
			return cl.explain(err)
		}
		stop := cl.withCancelStop(ctx, dbName, conn)
		_, createErr := conn.ExecContext(ctx, s)
		stop()
		if createErr != nil {
			err := cl.explain(createErr)
			_ = conn.Close()
			if rerr := restoreMySQLObject(ctx, db, prev); rerr != nil {
				return fmt.Errorf("%w\n\n原来的触发器 %s 已经删了，也没能建回去（%v）。原来的定义：\n%s", err, old.Name, rerr, prev)
			}
			return fmt.Errorf("%w\n\n没有保存，原来的触发器 %s 还在。", err, old.Name)
		}
		return nil
	}

	if cl.Conn.Kind == SQLite {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return cl.explain(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+Quote(SQLite, old.Name)); err != nil {
			return cl.explain(err)
		}
		if err := sqliteExecSingle(ctx, conn, s); err != nil {
			return cl.explain(err)
		}
		if err := tx.Commit(); err != nil {
			return cl.explain(err)
		}
		return nil
	}

	// PostgreSQL：事务内原子替换，兼容全版本并支持重命名
	if strings.TrimSpace(old.Table) == "" {
		return errors.New("PostgreSQL 修改触发器需要指定所属表名")
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return cl.explain(err)
	}
	defer tx.Rollback()
	dropSQL := "DROP TRIGGER IF EXISTS " + Quote(cl.Conn.Kind, old.Name) + " ON " + TableName(cl.Conn.Kind, dbName, old.Schema, old.Table)
	if _, err := tx.ExecContext(ctx, dropSQL); err != nil {
		return cl.explain(err)
	}
	if err := pgExecSingle(ctx, conn, tx, s); err != nil {
		return cl.explain(err)
	}
	if err := tx.Commit(); err != nil {
		return cl.explain(err)
	}
	return nil
}
