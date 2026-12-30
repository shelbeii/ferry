package dbx

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Quote 标识符加引号：MySQL 用反引号，PostgreSQL 用双引号。
func Quote(kind, id string) string {
	if kind == MySQL {
		return "`" + strings.ReplaceAll(id, "`", "``") + "`"
	}
	if kind == SQLServer {
		return "[" + strings.ReplaceAll(id, "]", "]]") + "]"
	}
	if kind == ClickHouse {
		return "`" + strings.NewReplacer("\\", "\\\\", "`", "\\`").Replace(id) + "`"
	}
	return `"` + strings.ReplaceAll(id, `"`, `""`) + `"`
}

// Literal 字符串常量（只用于预览、DDL 里的注释和默认值；查询的值用参数）。
func Literal(kind, s string) string {
	s = strings.ReplaceAll(s, "'", "''")
	if kind == MySQL || kind == ClickHouse {
		s = strings.ReplaceAll(s, `\`, `\\`)
	}
	return "'" + s + "'"
}

// TableName 带库（MySQL）或模式（PostgreSQL）的表名。
func TableName(kind, db, schema, table string) string {
	if kind == MySQL || kind == ClickHouse {
		if db == "" {
			return Quote(kind, table)
		}
		return Quote(kind, db) + "." + Quote(kind, table)
	}
	if schema == "" {
		schema = "public"
		switch kind {
		case SQLServer:
			schema = "dbo"
		case SQLite:
			schema = "main"
		case Dameng:
			return Quote(kind, table)
		}
	}
	return Quote(kind, schema) + "." + Quote(kind, table)
}

// Database 一个库。
type Database struct {
	Name   string `json:"name"`
	System bool   `json:"system,omitempty"` // 系统库（mysql、information_schema……）
	Keys   int64  `json:"keys,omitempty"`   // Redis：键的个数
}

var mysqlSystem = map[string]bool{"mysql": true, "information_schema": true, "performance_schema": true, "sys": true}

// Databases 列出库。
func (cl *Client) Databases(ctx context.Context) ([]Database, error) {
	switch cl.Conn.Kind {
	case Redis:
		return cl.redisDatabases(ctx)
	case MongoDB:
		return cl.mongoDatabases(ctx)
	case SQLite:
		return []Database{{Name: "main"}}, nil
	case Dameng:
		return []Database{{Name: dmDatabase}}, nil
	}
	db, err := cl.DB(ctx, "")
	if err != nil {
		return nil, err
	}
	if cl.Conn.Kind == SQLServer {
		dbs, err := sqlServerDatabases(ctx, db)
		return dbs, cl.explain(err)
	}
	q := "SHOW DATABASES"
	if postgresProtocol(cl.Conn.Kind) {
		q = "SELECT datname FROM pg_database WHERE NOT datistemplate AND datallowconn ORDER BY 1"
	}
	names, err := strings1(ctx, db, q)
	if err != nil {
		return nil, cl.explain(err)
	}
	out := []Database{}
	for _, n := range names {
		system := false
		switch cl.Conn.Kind {
		case MySQL:
			system = mysqlSystem[strings.ToLower(n)]
		case ClickHouse:
			system = n == "system" || strings.EqualFold(n, "information_schema")
		}
		out = append(out, Database{Name: n, System: system})
	}
	return out, nil
}

func strings1(ctx context.Context, db *sql.DB, q string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s.String)
	}
	return out, rows.Err()
}

// Table 列表里的一张表或视图。
type Table struct {
	Schema  string `json:"schema,omitempty"` // PostgreSQL 的模式
	Name    string `json:"name"`
	Type    string `json:"type"` // table | view
	Rows    *int64 `json:"rows,omitempty"`
	Size    *int64 `json:"size,omitempty"` // 字节
	Comment string `json:"comment,omitempty"`
	Engine  string `json:"engine,omitempty"`

	// 下面这些只在「对象」列表里读（TablesDetail），AI 看的表列表里没有
	AutoInc   *int64 `json:"autoInc,omitempty"`   // MySQL 下一个自增值
	DataLen   *int64 `json:"dataLen,omitempty"`   // 数据占的字节
	IndexLen  *int64 `json:"indexLen,omitempty"`  // 索引占的字节
	Created   string `json:"created,omitempty"`   // 建表时间（MySQL）
	Updated   string `json:"updated,omitempty"`   // 最后改数据的时间（MySQL，InnoDB 重启后会清空）
	Collation string `json:"collation,omitempty"` // MySQL 排序规则
	Owner     string `json:"owner,omitempty"`     // PostgreSQL 所有者
	relkind   string // PostgreSQL pg_class.relkind（r/p/v/m/f），不序列化到前端
}

// Tables 列出库里的表和视图（PostgreSQL 是全部用户模式里的）。
func (cl *Client) Tables(ctx context.Context, dbName string) ([]Table, error) {
	return cl.tables(ctx, dbName, false)
}

// TablesDetail 和 Tables 一样，多读自增值、建表和修改时间、数据和索引大小等（「对象」列表用）。
func (cl *Client) TablesDetail(ctx context.Context, dbName string) ([]Table, error) {
	return cl.tables(ctx, dbName, true)
}

func (cl *Client) tables(ctx context.Context, dbName string, detail bool) ([]Table, error) {
	if cl.Conn.Kind == MongoDB {
		return cl.mongoCollections(ctx, dbName)
	}
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return nil, err
	}
	switch cl.Conn.Kind {
	case SQLServer:
		tables, err := sqlServerTables(ctx, db)
		return tables, cl.explain(err)
	case SQLite:
		tables, err := sqliteTables(ctx, db)
		return tables, cl.explain(err)
	case ClickHouse:
		tables, err := clickHouseTables(ctx, db, cl.databaseName(dbName))
		return tables, cl.explain(err)
	case Dameng:
		tables, err := damengTables(ctx, db)
		return tables, cl.explain(err)
	}
	extra := ", NULL, NULL, NULL, '', '', '', ''"
	var rows *sql.Rows
	if cl.Conn.Kind == MySQL {
		dbName = cl.databaseName(dbName)
		if detail {
			extra = `, AUTO_INCREMENT, DATA_LENGTH, INDEX_LENGTH, IFNULL(DATE_FORMAT(CREATE_TIME, '%Y-%m-%d %H:%i:%s'), ''),
				IFNULL(DATE_FORMAT(UPDATE_TIME, '%Y-%m-%d %H:%i:%s'), ''), IFNULL(TABLE_COLLATION, ''), ''`
		}
		rows, err = db.QueryContext(ctx, `SELECT '', TABLE_NAME, TABLE_TYPE, TABLE_ROWS, DATA_LENGTH + INDEX_LENGTH, IFNULL(TABLE_COMMENT, ''), IFNULL(ENGINE, '')`+extra+`
			FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME`, dbName)
	} else {
		rows, err = db.QueryContext(ctx, pgTablesSQL(detail), cl.Conn.Kind == Kingbase)
	}
	if err != nil {
		return nil, cl.explain(err)
	}
	defer rows.Close()
	out := []Table{}
	for rows.Next() {
		var t Table
		var typ string
		var n, size, auto, dataLen, indexLen sql.NullInt64
		// KingbaseES Oracle 兼容模式会把元数据中的空字符串返回为 NULL。
		var comment, engine, created, updated, collation, owner sql.NullString
		if err := rows.Scan(&t.Schema, &t.Name, &typ, &n, &size, &comment, &engine,
			&auto, &dataLen, &indexLen, &created, &updated, &collation, &owner); err != nil {
			return nil, err
		}
		t.Comment, t.Engine, t.Created, t.Updated, t.Collation, t.Owner =
			comment.String, engine.String, created.String, updated.String, collation.String, owner.String
		t.Type = "table"
		if cl.Conn.Kind != MySQL {
			t.relkind = typ
		}
		switch typ {
		case "VIEW", "SYSTEM VIEW", "v", "m":
			t.Type = "view"
		}
		ptr := func(v sql.NullInt64) *int64 {
			if !v.Valid {
				return nil
			}
			x := v.Int64
			return &x
		}
		t.Rows, t.Size = ptr(n), ptr(size)
		t.AutoInc, t.DataLen, t.IndexLen = ptr(auto), ptr(dataLen), ptr(indexLen)
		// PG detail 查询省略 pg_total_relation_size，改为 Go 侧汇总 pg_table_size + pg_indexes_size，省去 1/3 内核 stat 开销。
		if detail && cl.Conn.Kind != MySQL && t.Size == nil && (t.DataLen != nil || t.IndexLen != nil) {
			sum := dataLen.Int64 + indexLen.Int64
			t.Size = &sum
		}
		if t.Type == "view" && cl.Conn.Kind == MySQL {
			t.Comment = "" // MySQL 视图的注释固定是 VIEW
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// pgTablesSQL 构造 PostgreSQL / Kingbase 表列表查询语句；detail 模式省略冗余的 pg_total_relation_size。
func pgTablesSQL(detail bool) string {
	sizeExpr := "CASE WHEN c.relkind IN ('r','p','m') THEN pg_total_relation_size(c.oid) END"
	extra := ", NULL, NULL, NULL, '', '', '', ''"
	if detail {
		sizeExpr = "NULL"
		extra = `, NULL,
				CASE WHEN c.relkind IN ('r','p','m') THEN pg_table_size(c.oid) END,
				CASE WHEN c.relkind IN ('r','p','m') THEN pg_indexes_size(c.oid) END,
				'', '', '', pg_get_userbyid(c.relowner)`
	}
	return `SELECT n.nspname, c.relname, c.relkind::text,
				CASE WHEN c.relkind IN ('r','p','m') THEN GREATEST(c.reltuples, 0)::bigint END,
				` + sizeExpr + `,
				COALESCE(obj_description(c.oid, 'pg_class'), ''), ''` + extra + `
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r','p','v','m','f') AND n.nspname NOT IN ('pg_catalog', 'information_schema')
				AND (NOT $1 OR n.nspname NOT IN ('sys_catalog', 'sys'))
				AND n.nspname NOT LIKE 'pg\_toast%' AND n.nspname NOT LIKE 'pg\_temp%' AND NOT c.relispartition
			ORDER BY n.nspname <> 'public', n.nspname, c.relname`
}

// ColumnInfo 表结构里的一列。
type ColumnInfo struct {
	Name     string  `json:"name"`
	Type     string  `json:"type"` // 完整类型：varchar(255)、int unsigned、numeric(10,2)
	Nullable bool    `json:"nullable"`
	Default  *string `json:"default"`         // SQL 表达式：'abc'、0、CURRENT_TIMESTAMP；nil = 没有默认值
	Auto     bool    `json:"auto,omitempty"`  // 自增（MySQL AUTO_INCREMENT、PostgreSQL identity / serial）
	Extra    string  `json:"extra,omitempty"` // MySQL：on update CURRENT_TIMESTAMP 等
	// Generated 计算列：不能改值，结构设计里不改它
	Generated bool   `json:"generated,omitempty"`
	Collation string `json:"collation,omitempty"`
	Comment   string `json:"comment,omitempty"`
	Key       bool   `json:"key,omitempty"` // 主键的一部分
}

// IndexInfo 一个索引。
type IndexInfo struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Unique  bool     `json:"unique,omitempty"`
	Primary bool     `json:"primary,omitempty"`
	Method  string   `json:"method,omitempty"` // BTREE、HASH、FULLTEXT、gin……
	// Def 不是普通列的索引（表达式、部分索引）的完整定义：结构设计里只能整个删掉或留着
	Def string `json:"def,omitempty"`
	// rawDef PostgreSQL pg_get_indexdef 的完整定义（保留 DESC / NULLS FIRST / opclass 等供 pgDDL 与导出使用）
	rawDef string
}

// ForeignKey 外键。
type ForeignKey struct {
	Name string `json:"name"`
	Def  string `json:"def"` // FOREIGN KEY (a) REFERENCES t(b) ON DELETE …
}

// TableInfo 表结构。
type TableInfo struct {
	Schema     string       `json:"schema,omitempty"`
	Name       string       `json:"name"`
	Type       string       `json:"type"` // table | view
	Columns    []ColumnInfo `json:"columns"`
	Indexes    []IndexInfo  `json:"indexes"`
	Foreign    []ForeignKey `json:"foreign"`
	PrimaryKey []string     `json:"primaryKey"`
	// Key 改数据时用来定位一行的列（主键，没有时用不可为空的唯一索引）；为空时只能看不能改
	Key       []string  `json:"key"`
	Comment   string    `json:"comment,omitempty"`
	Engine    string    `json:"engine,omitempty"`
	Collation string    `json:"collation,omitempty"`
	Charset   string    `json:"charset,omitempty"`
	PKName    string    `json:"pkName,omitempty"` // PostgreSQL 主键约束名
	DDL       string    `json:"ddl"`
	Triggers  []Trigger `json:"triggers,omitempty"` // 表（或视图）上的触发器
	// pkDef PostgreSQL pg_get_constraintdef 完整主键定义（保留 INCLUDE / DEFERRABLE）
	pkDef       string
	unlogged    bool
	unpopulated bool
	// pgNonOrdinary PostgreSQL 非普通表（relkind != 'r'、启用 RLS、分区表或继承表），供 Dump 免额外 RTT 校验
	pgNonOrdinary bool
	// checks PostgreSQL 的检查约束（导出时不带外键重新拼建表语句用）
	checks []string
}

// TableInfo 读表结构（总是从数据库实时读取，并刷新连接上的短时缓存供保存改动等后续操作复用）。
func (cl *Client) TableInfo(ctx context.Context, dbName, schema, table string) (*TableInfo, error) {
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return nil, err
	}
	var ti *TableInfo
	switch cl.Conn.Kind {
	case SQLServer:
		ti, err = sqlServerTable(ctx, db, schema, table)
	case SQLite:
		ti, err = sqliteTable(ctx, db, table)
	case ClickHouse:
		ti, err = clickHouseTable(ctx, db, cl.databaseName(dbName), table)
	case Dameng:
		ti, err = damengTable(ctx, db, schema, table)
	case MySQL:
		dbName = cl.databaseName(dbName)
		ti, err = mysqlTable(ctx, db, dbName, table, cl.isMariaDB())
	default:
		ti, err = pgTable(ctx, db, schema, table)
	}
	if err != nil {
		return nil, cl.explain(err)
	}
	if cl.Conn.Kind == MySQL || postgresProtocol(cl.Conn.Kind) {
		ti.Key = rowKey(ti)
	}
	// 附带表上的触发器元数据（权限受限时静默忽略，不影响列和索引查看）
	if cl.Conn.Kind == MySQL || postgresProtocol(cl.Conn.Kind) || cl.Conn.Kind == SQLite {
		if trgs, terr := cl.triggersOnDB(ctx, db, dbName, schema, table); terr == nil && len(trgs) > 0 {
			ti.Triggers = trgs
		}
	}
	cl.cacheTableInfo(dbName, schema, table, ti)
	return ti, nil
}

// TableInfoCached 优先复用连接上在 ttl 内刚读过的表结构（如表格编辑「预览 → 保存」连续两次 apply），过期或失效时回源读取。
func (cl *Client) TableInfoCached(ctx context.Context, dbName, schema, table string, ttl time.Duration) (*TableInfo, error) {
	if ti, ok := cl.cachedTableInfo(dbName, schema, table, ttl); ok {
		return ti, nil
	}
	return cl.TableInfo(ctx, dbName, schema, table)
}

func (cl *Client) isMariaDB() bool { return strings.Contains(strings.ToLower(cl.Version), "mariadb") }

// rowKey 定位一行用的列。
func rowKey(ti *TableInfo) []string {
	if ti.Type != "table" {
		return []string{}
	}
	ok := func(cols []string) bool {
		for _, c := range cols {
			found := false
			for _, ci := range ti.Columns {
				if ci.Name == c {
					found = true
					if ci.Nullable || IsBinaryType(baseType(ci.Type)) {
						return false
					}
				}
			}
			if !found {
				return false
			}
		}
		return len(cols) > 0
	}
	if ok(ti.PrimaryKey) {
		return ti.PrimaryKey
	}
	for _, ix := range ti.Indexes {
		if ix.Unique && ix.Def == "" && ok(ix.Columns) {
			return ix.Columns
		}
	}
	return []string{}
}

func baseType(t string) string {
	t = strings.ToUpper(strings.TrimSpace(t))
	if i := strings.IndexAny(t, "( "); i > 0 {
		t = t[:i]
	}
	return t
}

func mysqlShowCreate(ctx context.Context, db querier, q string) (string, error) {
	rows, err := db.QueryContext(ctx, q)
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
		return "", sql.ErrNoRows
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return "", err
	}
	if len(vals) < 2 {
		return "", fmt.Errorf("SHOW CREATE 返回列数不足：%d", len(vals))
	}
	return vals[1].String, rows.Err()
}

func mysqlTable(ctx context.Context, db *sql.DB, dbName, table string, maria bool) (*TableInfo, error) {
	ti := &TableInfo{Name: table, Type: "table", Columns: []ColumnInfo{}, Indexes: []IndexInfo{}, Foreign: []ForeignKey{}, PrimaryKey: []string{}}
	// 表信息、列、索引、建表语句全部一次并发发出，避免先查 TABLES 再查其余三项产生两轮串行 RTT。
	var (
		typ        string
		comment    string
		engine     string
		collation  string
		cols       []ColumnInfo
		indexes    []IndexInfo
		primaryKey []string
		ddl        string
		foreign    []ForeignKey
		errMeta    error
		errCols    error
		errIdx     error
		errDDL     error
		wg         sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		errMeta = db.QueryRowContext(ctx, `SELECT TABLE_TYPE, IFNULL(TABLE_COMMENT, ''), IFNULL(ENGINE, ''), IFNULL(TABLE_COLLATION, '')
			FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`, dbName, table).Scan(&typ, &comment, &engine, &collation)
	}()
	go func() {
		defer wg.Done()
		rows, err := db.QueryContext(ctx, `SELECT COLUMN_NAME, COLUMN_TYPE, DATA_TYPE, IS_NULLABLE, COLUMN_DEFAULT, IFNULL(EXTRA, ''), IFNULL(COLUMN_KEY, ''),
				IFNULL(COLUMN_COMMENT, ''), IFNULL(COLLATION_NAME, '')
			FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION`, dbName, table)
		if err != nil {
			errCols = err
			return
		}
		defer rows.Close()
		for rows.Next() {
			var c ColumnInfo
			var dataType, nullable, key string
			var def sql.NullString
			if err := rows.Scan(&c.Name, &c.Type, &dataType, &nullable, &def, &c.Extra, &key, &c.Comment, &c.Collation); err != nil {
				errCols = err
				return
			}
			c.Nullable = nullable == "YES"
			extra := strings.ToLower(c.Extra)
			if strings.Contains(extra, "auto_increment") {
				c.Auto = true
			}
			if strings.Contains(extra, "generated") && !strings.Contains(extra, "default_generated") {
				c.Generated = true
			}
			c.Default = mysqlDefault(def, dataType, extra, maria)
			ex := []string{}
			for _, p := range []string{"on update current_timestamp"} {
				if i := strings.Index(extra, p); i >= 0 {
					rest := c.Extra[i:]
					if j := strings.Index(strings.ToLower(rest[len(p):]), " "); j >= 0 {
						rest = rest[:len(p)+j]
					}
					ex = append(ex, rest)
				}
			}
			c.Extra = strings.Join(ex, " ")
			c.Key = key == "PRI"
			cols = append(cols, c)
		}
		errCols = rows.Err()
	}()
	go func() {
		defer wg.Done()
		irows, err := db.QueryContext(ctx, `SELECT INDEX_NAME, NON_UNIQUE, IFNULL(COLUMN_NAME, ''), IFNULL(SUB_PART, 0), IFNULL(INDEX_TYPE, '')
			FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY INDEX_NAME = 'PRIMARY' DESC, INDEX_NAME, SEQ_IN_INDEX`, dbName, table)
		if err != nil {
			errIdx = err
			return
		}
		defer irows.Close()
		byName := map[string]*IndexInfo{}
		order := []string{}
		for irows.Next() {
			var name, col, method string
			var nonUnique, sub int
			if err := irows.Scan(&name, &nonUnique, &col, &sub, &method); err != nil {
				errIdx = err
				return
			}
			ix := byName[name]
			if ix == nil {
				ix = &IndexInfo{Name: name, Unique: nonUnique == 0, Primary: name == "PRIMARY", Method: method, Columns: []string{}}
				byName[name] = ix
				order = append(order, name)
			}
			if col == "" {
				ix.Def = "（表达式）"
			} else if sub > 0 {
				ix.Columns = append(ix.Columns, fmt.Sprintf("%s(%d)", col, sub))
			} else {
				ix.Columns = append(ix.Columns, col)
			}
			if ix.Primary && col != "" {
				primaryKey = append(primaryKey, col)
			}
		}
		if err := irows.Err(); err != nil {
			errIdx = err
			return
		}
		for _, n := range order {
			indexes = append(indexes, *byName[n])
		}
	}()
	go func() {
		defer wg.Done()
		// SHOW CREATE TABLE 在 MySQL / MariaDB 上对表（2 列）和视图（4 列）都能直接返回，一次往返即可。
		ddl, errDDL = mysqlShowCreate(ctx, db, "SHOW CREATE TABLE "+TableName(MySQL, dbName, "", table))
	}()
	wg.Wait()
	if errMeta == sql.ErrNoRows {
		return nil, fmt.Errorf("库 %s 里没有表 %s", dbName, table)
	}
	if errMeta != nil {
		return nil, errMeta
	}
	ti.Comment, ti.Engine, ti.Collation = comment, engine, collation
	if strings.Contains(typ, "VIEW") {
		ti.Type = "view"
		ti.Comment = ""
	}
	if i := strings.Index(ti.Collation, "_"); i > 0 {
		ti.Charset = ti.Collation[:i]
	}
	if ti.Type == "view" && errDDL != nil {
		if viewDDL, err2 := mysqlShowCreate(ctx, db, "SHOW CREATE VIEW "+TableName(MySQL, dbName, "", table)); err2 == nil {
			ddl, errDDL = viewDDL, nil
		}
	}
	for _, e := range []error{errCols, errIdx, errDDL} {
		if e != nil {
			return nil, e
		}
	}
	for i := range cols {
		if cols[i].Collation == ti.Collation {
			cols[i].Collation = ""
		}
	}
	if ti.Type == "table" {
		for _, line := range strings.Split(ddl, "\n") {
			line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ","))
			if strings.HasPrefix(line, "CONSTRAINT ") && strings.Contains(line, "FOREIGN KEY") {
				rest := strings.TrimPrefix(line, "CONSTRAINT ")
				if i := strings.Index(rest, " FOREIGN KEY"); i > 0 {
					foreign = append(foreign, ForeignKey{Name: strings.Trim(rest[:i], "`"), Def: strings.TrimSpace(rest[i:])})
				}
			}
		}
	}
	if cols != nil {
		ti.Columns = cols
	}
	if indexes != nil {
		ti.Indexes = indexes
	}
	if primaryKey != nil {
		ti.PrimaryKey = primaryKey
	}
	if foreign != nil {
		ti.Foreign = foreign
	}
	ti.DDL = ddl
	return ti, nil
}

var mysqlNumeric = map[string]bool{"tinyint": true, "smallint": true, "mediumint": true, "int": true, "integer": true, "bigint": true,
	"decimal": true, "numeric": true, "float": true, "double": true, "real": true, "bit": true, "year": true}

// mysqlDefault information_schema 里的默认值 → SQL 表达式。
// MySQL：字符串不带引号，表达式默认值的 EXTRA 有 DEFAULT_GENERATED；MariaDB：已经是 SQL 写法，没有默认值时是 NULL，默认 NULL 时是字符串 'NULL'。
func mysqlDefault(def sql.NullString, dataType, extra string, maria bool) *string {
	if !def.Valid {
		return nil
	}
	v := def.String
	if maria {
		return &v
	}
	lv := strings.ToLower(v)
	switch {
	case strings.Contains(extra, "default_generated"):
		if !strings.HasPrefix(lv, "current_timestamp") && !strings.HasPrefix(lv, "now(") {
			v = "(" + v + ")"
		}
	case mysqlNumeric[strings.ToLower(dataType)]:
		if strings.HasPrefix(v, "b'") { // bit
			break
		}
	case (dataType == "timestamp" || dataType == "datetime") && strings.HasPrefix(lv, "current_timestamp"):
	default:
		v = Literal(MySQL, v)
	}
	return &v
}

type pgTableMetaRow struct {
	kind        string
	unlogged    bool
	unpopulated bool
	nonOrdinary bool
	comment     sql.NullString
	viewDef     sql.NullString
	relOpts     sql.NullString
}

type pgTableConstraintsRow struct {
	pkDef   string
	foreign []ForeignKey
	checks  []string
}

type pgTableIndexesRow struct {
	indexes    []IndexInfo
	primaryKey []string
	pkName     string
}

func queryPGTableMeta(ctx context.Context, q migrationQueryer, schema, table string) (pgTableMetaRow, error) {
	var m pgTableMetaRow
	err := q.QueryRowContext(ctx, `SELECT c.relkind::text, c.relpersistence='u', NOT c.relispopulated, obj_description(c.oid, 'pg_class'),
			CASE WHEN c.relkind IN ('v', 'm') THEN pg_get_viewdef(c.oid, true) ELSE '' END,
			COALESCE(array_to_string(c.reloptions, chr(31)), ''),
			c.relkind <> 'r' OR c.relrowsecurity OR c.relispartition
				OR EXISTS (SELECT 1 FROM pg_inherits WHERE inhrelid = c.oid OR inhparent = c.oid)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`, schema, table).
		Scan(&m.kind, &m.unlogged, &m.unpopulated, &m.comment, &m.viewDef, &m.relOpts, &m.nonOrdinary)
	return m, err
}

func queryPGTableCols(ctx context.Context, q migrationQueryer, reg string) ([]ColumnInfo, error) {
	rows, err := q.QueryContext(ctx, `SELECT a.attname, format_type(a.atttypid, a.atttypmod), NOT a.attnotnull,
			pg_get_expr(d.adbin, d.adrelid), col_description(a.attrelid, a.attnum),
			a.attidentity::text, a.attgenerated::text, co.collname
		FROM pg_attribute a
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		LEFT JOIN pg_collation co ON co.oid = a.attcollation AND a.attcollation <> (SELECT typcollation FROM pg_type WHERE oid = a.atttypid)
		WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`, reg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []ColumnInfo
	for rows.Next() {
		var c ColumnInfo
		var def, comment, ident, gen, collation sql.NullString
		if err := rows.Scan(&c.Name, &c.Type, &c.Nullable, &def, &comment, &ident, &gen, &collation); err != nil {
			return nil, err
		}
		c.Comment, c.Collation = comment.String, collation.String
		if gen.String != "" {
			c.Generated = true
			if def.Valid {
				c.Extra = "GENERATED ALWAYS AS (" + def.String + ") STORED"
			}
		}
		if ident.String != "" {
			c.Auto = true
			if ident.String == "a" {
				c.Extra = "GENERATED ALWAYS AS IDENTITY"
			}
		}
		if def.Valid && !c.Generated {
			v := def.String
			if strings.HasPrefix(v, "nextval(") {
				c.Auto = true
			}
			c.Default = &v
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

func queryPGTableIndexes(ctx context.Context, q migrationQueryer, reg string) (pgTableIndexesRow, error) {
	irows, err := q.QueryContext(ctx, `SELECT i.relname, ix.indisunique, ix.indisprimary, am.amname, pg_get_indexdef(ix.indexrelid),
			array_to_string(ARRAY(SELECT pg_get_indexdef(ix.indexrelid, k, true) FROM generate_series(1, ix.indnkeyatts) k ORDER BY k), chr(31)),
			ix.indexprs IS NOT NULL OR ix.indpred IS NOT NULL OR ix.indnatts > ix.indnkeyatts,
			(SELECT conname FROM pg_constraint WHERE conindid = ix.indexrelid AND conrelid = ix.indrelid AND contype IN ('p','u','x') LIMIT 1)
		FROM pg_index ix JOIN pg_class i ON i.oid = ix.indexrelid JOIN pg_am am ON am.oid = i.relam
		WHERE ix.indrelid = $1::regclass AND ix.indisvalid ORDER BY ix.indisprimary DESC, i.relname`, reg)
	if err != nil {
		return pgTableIndexesRow{}, err
	}
	defer irows.Close()
	var res pgTableIndexesRow
	for irows.Next() {
		var ix IndexInfo
		var def string
		var colsStr, con sql.NullString
		var expr bool
		if err := irows.Scan(&ix.Name, &ix.Unique, &ix.Primary, &ix.Method, &def, &colsStr, &expr, &con); err != nil {
			return pgTableIndexesRow{}, err
		}
		ix.Columns = []string{}
		for _, c := range strings.Split(colsStr.String, "\x1f") {
			if c != "" {
				ix.Columns = append(ix.Columns, unquotePGIdent(c))
			}
		}
		ix.rawDef = def
		if expr {
			ix.Def = def
		}
		if ix.Primary {
			res.primaryKey = ix.Columns
			res.pkName = con.String
		} else if con.String != "" {
			ix.Method += "（约束 " + con.String + "）"
		}
		res.indexes = append(res.indexes, ix)
	}
	return res, irows.Err()
}

func queryPGTableConstraints(ctx context.Context, q migrationQueryer, reg string) (pgTableConstraintsRow, error) {
	crows, err := q.QueryContext(ctx, `SELECT conname, contype::text, pg_get_constraintdef(oid, true) FROM pg_constraint
		WHERE conrelid = $1::regclass ORDER BY contype, conname`, reg)
	if err != nil {
		return pgTableConstraintsRow{}, err
	}
	defer crows.Close()
	var res pgTableConstraintsRow
	for crows.Next() {
		var name, typ, def string
		if err := crows.Scan(&name, &typ, &def); err != nil {
			return pgTableConstraintsRow{}, err
		}
		switch typ {
		case "p":
			res.pkDef = def
		case "f":
			res.foreign = append(res.foreign, ForeignKey{Name: name, Def: def})
		case "u", "c", "x":
			res.checks = append(res.checks, "CONSTRAINT "+Quote(Postgres, name)+" "+def)
		}
	}
	return res, crows.Err()
}

func assemblePGTableInfo(schema, table, reg string, meta pgTableMetaRow, cols []ColumnInfo, idx pgTableIndexesRow, con pgTableConstraintsRow) *TableInfo {
	ti := &TableInfo{
		Schema:        schema,
		Name:          table,
		Type:          "table",
		Columns:       []ColumnInfo{},
		Indexes:       []IndexInfo{},
		Foreign:       []ForeignKey{},
		PrimaryKey:    []string{},
		unlogged:      meta.unlogged,
		unpopulated:   meta.unpopulated,
		pgNonOrdinary: meta.nonOrdinary,
		Comment:       meta.comment.String,
	}
	if meta.kind == "v" || meta.kind == "m" {
		ti.Type = "view"
	}
	if cols != nil {
		ti.Columns = cols
	}
	if idx.indexes != nil {
		ti.Indexes = idx.indexes
	}
	if idx.primaryKey != nil {
		ti.PrimaryKey = idx.primaryKey
		ti.PKName = idx.pkName
	}
	ti.pkDef = con.pkDef
	if con.foreign != nil {
		ti.Foreign = con.foreign
	}
	for i := range ti.Columns {
		for _, k := range ti.PrimaryKey {
			if ti.Columns[i].Name == k {
				ti.Columns[i].Key = true
			}
		}
	}
	if ti.Type == "view" {
		def := meta.viewDef.String
		if meta.kind == "m" && ti.unpopulated {
			def = strings.TrimRight(strings.TrimSpace(def), ";") + "\nWITH NO DATA"
		}
		ti.DDL = buildPGViewDDL(meta.kind, reg, def, meta.relOpts.String, ti.Indexes)
		return ti
	}
	ti.checks = con.checks
	ti.DDL = pgDDL(ti, con.checks)
	return ti
}

func pgTable(ctx context.Context, db *sql.DB, schema, table string) (*TableInfo, error) {
	if schema == "" {
		schema = "public"
	}
	reg := TableName(Postgres, "", schema, table)
	// 表信息（含视图定义）、列、索引、约束全部一次并发查询，避免两轮串行 RTT。
	var (
		meta    pgTableMetaRow
		cols    []ColumnInfo
		idx     pgTableIndexesRow
		con     pgTableConstraintsRow
		errMeta error
		errCols error
		errIdx  error
		errCon  error
		wg      sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		meta, errMeta = queryPGTableMeta(ctx, db, schema, table)
	}()
	go func() {
		defer wg.Done()
		cols, errCols = queryPGTableCols(ctx, db, reg)
	}()
	go func() {
		defer wg.Done()
		idx, errIdx = queryPGTableIndexes(ctx, db, reg)
	}()
	go func() {
		defer wg.Done()
		con, errCon = queryPGTableConstraints(ctx, db, reg)
	}()
	wg.Wait()
	if errMeta == sql.ErrNoRows {
		return nil, fmt.Errorf("模式 %s 里没有表 %s", schema, table)
	}
	if errMeta != nil {
		return nil, errMeta
	}
	for _, e := range []error{errCols, errIdx, errCon} {
		if e != nil {
			return nil, e
		}
	}
	return assemblePGTableInfo(schema, table, reg, meta, cols, idx, con), nil
}

// pgTableTx 在单个事务快照内顺序读取表/视图元数据，用于 Dump 在持有 ACCESS SHARE 锁后保持与快照严格一致。
func pgTableTx(ctx context.Context, q migrationQueryer, schema, table string) (*TableInfo, error) {
	if schema == "" {
		schema = "public"
	}
	reg := TableName(Postgres, "", schema, table)
	meta, err := queryPGTableMeta(ctx, q, schema, table)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("模式 %s 里没有表 %s", schema, table)
	}
	if err != nil {
		return nil, err
	}
	cols, err := queryPGTableCols(ctx, q, reg)
	if err != nil {
		return nil, err
	}
	idx, err := queryPGTableIndexes(ctx, q, reg)
	if err != nil {
		return nil, err
	}
	con, err := queryPGTableConstraints(ctx, q, reg)
	if err != nil {
		return nil, err
	}
	return assemblePGTableInfo(schema, table, reg, meta, cols, idx, con), nil
}

// buildPGViewDDL 重构 PostgreSQL 视图/物化视图定义，保留 reloptions（CHECK OPTION、security_invoker、
// security_barrier 等）及物化视图上的索引定义。
func buildPGViewDDL(kind, reg, viewDef, relOptsStr string, indexes []IndexInfo) string {
	word := "VIEW"
	if kind == "m" {
		word = "MATERIALIZED VIEW"
	}
	var withOpts []string
	var checkOpt string
	if relOptsStr != "" {
		for _, raw := range strings.Split(relOptsStr, "\x1f") {
			opt := strings.TrimSpace(raw)
			if opt == "" {
				continue
			}
			low := strings.ToLower(opt)
			if kind == "v" && strings.HasPrefix(low, "check_option=") {
				val := strings.TrimSpace(low[len("check_option="):])
				switch val {
				case "local":
					checkOpt = "WITH LOCAL CHECK OPTION"
					continue
				case "cascaded":
					checkOpt = "WITH CASCADED CHECK OPTION"
					continue
				}
			}
			withOpts = append(withOpts, formatPGRelOption(opt))
		}
	}
	var b strings.Builder
	b.WriteString("CREATE " + word + " " + reg)
	if len(withOpts) > 0 {
		b.WriteString(" WITH (" + strings.Join(withOpts, ", ") + ")")
	}
	trimmedDef := strings.TrimSpace(viewDef)
	if checkOpt != "" || (kind == "m" && len(indexes) > 0) {
		trimmedDef = strings.TrimRight(trimmedDef, ";")
	}
	b.WriteString(" AS\n" + trimmedDef)
	if checkOpt != "" {
		b.WriteString("\n" + checkOpt)
	}
	if kind == "m" && len(indexes) > 0 {
		idx := append([]IndexInfo(nil), indexes...)
		sort.SliceStable(idx, func(i, j int) bool { return idx[i].Name < idx[j].Name })
		for _, ix := range idx {
			def := strings.TrimRight(strings.TrimSpace(ix.Def), ";")
			if def == "" {
				def = strings.TrimRight(strings.TrimSpace(ix.rawDef), ";")
			}
			if def != "" {
				b.WriteString(";\n" + def)
			}
		}
	}
	return b.String()
}

// formatPGRelOption 规范化 pg_class.reloptions 单项，确保含空格/标点/引号的字符串值安全加单引号。
func formatPGRelOption(opt string) string {
	k, v, hasEq := strings.Cut(opt, "=")
	k = strings.TrimSpace(k)
	if !hasEq {
		return k
	}
	v = strings.TrimSpace(v)
	if isSimplePGRelOptVal(v) {
		return k + "=" + v
	}
	return k + "=" + Literal(Postgres, v)
}

func isSimplePGRelOptVal(v string) bool {
	if v == "" || len(v) > 63 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// pgDDL 按读到的结构拼出建表语句（PostgreSQL 没有 SHOW CREATE TABLE）。
func pgDDL(ti *TableInfo, checks []string) string {
	return pgDDLWithIdentity(ti, checks, nil)
}

func pgDDLWithIdentity(ti *TableInfo, checks []string, identity map[string]string) string {
	reg := TableName(Postgres, "", ti.Schema, ti.Name)
	var lines []string
	for _, c := range ti.Columns {
		lines = append(lines, "  "+pgColumnDefWithIdentity(c, identity[c.Name]))
	}
	if ti.pkDef != "" {
		pk := "  "
		if ti.PKName != "" {
			pk += "CONSTRAINT " + Quote(Postgres, ti.PKName) + " "
		}
		lines = append(lines, pk+ti.pkDef)
	} else if len(ti.PrimaryKey) > 0 {
		pk := "  "
		if ti.PKName != "" {
			pk += "CONSTRAINT " + Quote(Postgres, ti.PKName) + " "
		}
		lines = append(lines, pk+"PRIMARY KEY ("+quoteList(Postgres, ti.PrimaryKey)+")")
	}
	for _, f := range ti.Foreign {
		lines = append(lines, "  CONSTRAINT "+Quote(Postgres, f.Name)+" "+f.Def)
	}
	for _, c := range checks {
		lines = append(lines, "  "+c)
	}
	var b strings.Builder
	if ti.unlogged {
		b.WriteString("CREATE UNLOGGED ")
	} else {
		b.WriteString("CREATE ")
	}
	b.WriteString("TABLE " + reg + " (\n" + strings.Join(lines, ",\n") + "\n);\n")
	idx := append([]IndexInfo(nil), ti.Indexes...)
	sort.SliceStable(idx, func(i, j int) bool { return idx[i].Name < idx[j].Name })
	for _, ix := range idx {
		if ix.Primary || strings.Contains(ix.Method, "约束") {
			continue
		}
		if ix.Def != "" {
			b.WriteString(ix.Def + ";\n")
			continue
		}
		if ix.rawDef != "" {
			b.WriteString(ix.rawDef + ";\n")
			continue
		}
		b.WriteString(pgIndexSQL(ti.Schema, ti.Name, IndexDef{Name: ix.Name, Columns: ix.Columns, Unique: ix.Unique, Method: ix.Method}) + ";\n")
	}
	if ti.Comment != "" {
		b.WriteString("COMMENT ON TABLE " + reg + " IS " + Literal(Postgres, ti.Comment) + ";\n")
	}
	for _, c := range ti.Columns {
		if c.Comment != "" {
			b.WriteString("COMMENT ON COLUMN " + reg + "." + Quote(Postgres, c.Name) + " IS " + Literal(Postgres, c.Comment) + ";\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func unquotePGIdent(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return s
}

func quoteList(kind string, cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = quoteIndexCol(kind, c)
	}
	return strings.Join(q, ", ")
}

// quoteIndexCol 索引列：MySQL 的前缀索引写作 name(10)。
func quoteIndexCol(kind, c string) string {
	if kind == MySQL {
		if i := strings.LastIndex(c, "("); i > 0 && strings.HasSuffix(c, ")") {
			n := c[i+1 : len(c)-1]
			if n != "" && strings.Trim(n, "0123456789") == "" {
				return Quote(kind, c[:i]) + "(" + n + ")"
			}
		}
	}
	return Quote(kind, c)
}

// SchemaColumns 单次往返批量读取库中全部表/视图的列名（用于 SQL 编辑器自动补全，取代逐表 N+1 查询）。
// 多模式方言（PostgreSQL / Kingbase / SQL Server）同时以 "schema.table" 与无冲突的 "table" 作为键。
func (cl *Client) SchemaColumns(ctx context.Context, dbName string) (map[string][]string, error) {
	out := map[string][]string{}
	if cl.Conn.Kind == Redis || cl.Conn.Kind == MongoDB {
		return out, nil
	}
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return nil, err
	}
	const maxCols = 50000
	count := 0
	addCol := func(schema, table, col string) {
		if table == "" || col == "" || count >= maxCols {
			return
		}
		count++
		if schema != "" {
			full := schema + "." + table
			out[full] = append(out[full], col)
		}
		out[table] = append(out[table], col)
	}
	switch cl.Conn.Kind {
	case SQLite:
		ts, err := sqliteTables(ctx, db)
		if err != nil {
			return nil, cl.explain(err)
		}
		for _, t := range ts {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			rows, err := db.QueryContext(ctx, "PRAGMA table_info("+Quote(SQLite, t.Name)+")")
			if err != nil {
				continue
			}
			for rows.Next() {
				var cid int
				var name, typ string
				var notNull, pk int
				var def sql.NullString
				if rows.Scan(&cid, &name, &typ, &notNull, &def, &pk) == nil {
					addCol("", t.Name, name)
				}
			}
			rows.Close()
		}
		return out, nil
	case MySQL:
		rows, err := db.QueryContext(ctx, `SELECT TABLE_NAME, COLUMN_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME, ORDINAL_POSITION LIMIT 50000`, cl.databaseName(dbName))
		if err != nil {
			return nil, cl.explain(err)
		}
		defer rows.Close()
		for rows.Next() {
			var tbl, col sql.NullString
			if err := rows.Scan(&tbl, &col); err != nil {
				return nil, err
			}
			addCol("", tbl.String, col.String)
		}
		return out, rows.Err()
	case Postgres, Kingbase:
		rows, err := db.QueryContext(ctx, `SELECT n.nspname, c.relname, a.attname
			FROM pg_attribute a
			JOIN pg_class c ON c.oid = a.attrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE a.attnum > 0 AND NOT a.attisdropped
			  AND c.relkind IN ('r','p','v','m','f')
			  AND n.nspname NOT IN ('pg_catalog','information_schema')
			  AND n.nspname NOT LIKE 'pg_toast%'
			  AND n.nspname NOT LIKE 'pg_temp_%'
			ORDER BY n.nspname, c.relname, a.attnum
			LIMIT 50000`)
		if err != nil {
			return nil, cl.explain(err)
		}
		defer rows.Close()
		for rows.Next() {
			var sch, tbl, col sql.NullString
			if err := rows.Scan(&sch, &tbl, &col); err != nil {
				return nil, err
			}
			addCol(sch.String, tbl.String, col.String)
		}
		return out, rows.Err()
	case SQLServer:
		rows, err := db.QueryContext(ctx, `SELECT TOP 50000 TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS ORDER BY TABLE_SCHEMA, TABLE_NAME, ORDINAL_POSITION`)
		if err != nil {
			return nil, cl.explain(err)
		}
		defer rows.Close()
		for rows.Next() {
			var sch, tbl, col sql.NullString
			if err := rows.Scan(&sch, &tbl, &col); err != nil {
				return nil, err
			}
			addCol(sch.String, tbl.String, col.String)
		}
		return out, rows.Err()
	case ClickHouse:
		rows, err := db.QueryContext(ctx, `SELECT table, name FROM system.columns WHERE database = ? ORDER BY table, position LIMIT 50000`, cl.databaseName(dbName))
		if err != nil {
			return nil, cl.explain(err)
		}
		defer rows.Close()
		for rows.Next() {
			var tbl, col sql.NullString
			if err := rows.Scan(&tbl, &col); err != nil {
				return nil, err
			}
			addCol("", tbl.String, col.String)
		}
		return out, rows.Err()
	case Dameng:
		rows, err := db.QueryContext(ctx, `SELECT TABLE_NAME, COLUMN_NAME FROM USER_TAB_COLUMNS ORDER BY TABLE_NAME, COLUMN_ID`)
		if err != nil {
			return nil, cl.explain(err)
		}
		defer rows.Close()
		for rows.Next() {
			var tbl, col sql.NullString
			if err := rows.Scan(&tbl, &col); err != nil {
				return nil, err
			}
			addCol("", tbl.String, col.String)
		}
		return out, rows.Err()
	}
	return out, nil
}
