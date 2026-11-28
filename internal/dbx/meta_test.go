package dbx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestPGTablesDetailOmitsRedundantTotalSize(t *testing.T) {
	detailSQL := pgTablesSQL(true)
	if strings.Contains(detailSQL, "pg_total_relation_size") {
		t.Fatalf("PG detail 查询不应调用冗余的 pg_total_relation_size：%s", detailSQL)
	}
	if !strings.Contains(detailSQL, "pg_table_size") || !strings.Contains(detailSQL, "pg_indexes_size") {
		t.Fatalf("PG detail 查询应保留 pg_table_size 和 pg_indexes_size：%s", detailSQL)
	}
	basicSQL := pgTablesSQL(false)
	if !strings.Contains(basicSQL, "pg_total_relation_size") {
		t.Fatalf("PG 非 detail 查询应保留 pg_total_relation_size：%s", basicSQL)
	}
}

type metaMockHandler func(query string) (cols []string, rows [][]driver.Value, err error)

type metaMockDriver struct {
	mu      sync.RWMutex
	handler metaMockHandler
}

var (
	metaMockOnce sync.Once
	metaMockDrv  = &metaMockDriver{}
)

func openMetaMockDB(t *testing.T, h metaMockHandler) *sql.DB {
	t.Helper()
	metaMockOnce.Do(func() {
		sql.Register("ferry_meta_mock", metaMockDrv)
	})
	metaMockDrv.mu.Lock()
	metaMockDrv.handler = h
	metaMockDrv.mu.Unlock()
	db, err := sql.Open("ferry_meta_mock", "")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { db.Close() })
	return db
}

func (d *metaMockDriver) Open(string) (driver.Conn, error) {
	return &metaMockConn{d: d}, nil
}

type metaMockConn struct{ d *metaMockDriver }

func (c *metaMockConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *metaMockConn) Close() error                        { return nil }
func (c *metaMockConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func (c *metaMockConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.d.mu.RLock()
	h := c.d.handler
	c.d.mu.RUnlock()
	cols, rows, err := h(query)
	if err != nil {
		return nil, err
	}
	return &metaMockRows{cols: cols, rows: rows}, nil
}

type metaMockRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *metaMockRows) Columns() []string { return r.cols }
func (r *metaMockRows) Close() error      { return nil }
func (r *metaMockRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func TestMySQLTableParallelMetadata(t *testing.T) {
	var queries atomic.Int32
	db := openMetaMockDB(t, func(q string) ([]string, [][]driver.Value, error) {
		queries.Add(1)
		switch {
		case strings.Contains(q, "information_schema.TABLES"):
			return []string{"t", "c", "e", "col"}, [][]driver.Value{{"BASE TABLE", "用户表", "InnoDB", "utf8mb4_general_ci"}}, nil
		case strings.Contains(q, "information_schema.COLUMNS"):
			return []string{"n", "ct", "dt", "nul", "def", "ex", "k", "cm", "col"}, [][]driver.Value{
				{"id", "bigint", "bigint", "NO", nil, "auto_increment", "PRI", "主键", "utf8mb4_general_ci"},
				{"name", "varchar(64)", "varchar", "YES", "guest", "", "", "姓名", "utf8mb4_general_ci"},
			}, nil
		case strings.Contains(q, "information_schema.STATISTICS"):
			return []string{"in", "nu", "cn", "sp", "it"}, [][]driver.Value{
				{"PRIMARY", int64(0), "id", int64(0), "BTREE"},
				{"idx_name", int64(1), "name", int64(0), "BTREE"},
			}, nil
		case strings.Contains(q, "SHOW CREATE TABLE"):
			return []string{"Table", "Create Table"}, [][]driver.Value{{
				"users",
				"CREATE TABLE `users` (\n  `id` bigint NOT NULL AUTO_INCREMENT,\n  CONSTRAINT `fk_org` FOREIGN KEY (`org_id`) REFERENCES `orgs` (`id`),\n  PRIMARY KEY (`id`)\n)",
			}}, nil
		default:
			return nil, nil, errors.New("unexpected query: " + q)
		}
	})

	ti, err := mysqlTable(context.Background(), db, "app", "users", false)
	if err != nil {
		t.Fatal(err)
	}
	if queries.Load() != 4 {
		t.Fatalf("应执行 4 条元数据查询，实际 %d", queries.Load())
	}
	if len(ti.Columns) != 2 || !ti.Columns[0].Auto || !ti.Columns[0].Key {
		t.Fatalf("列解析异常：%+v", ti.Columns)
	}
	if len(ti.Indexes) != 2 || len(ti.PrimaryKey) != 1 || ti.PrimaryKey[0] != "id" {
		t.Fatalf("索引/主键解析异常：%+v %+v", ti.Indexes, ti.PrimaryKey)
	}
	if len(ti.Foreign) != 1 || ti.Foreign[0].Name != "fk_org" {
		t.Fatalf("外键解析异常：%+v", ti.Foreign)
	}
}

func TestPGTableParallelMetadataAndTablesDetailSum(t *testing.T) {
	db := openMetaMockDB(t, func(q string) ([]string, [][]driver.Value, error) {
		switch {
		case strings.Contains(q, "pg_table_size"):
			return []string{"s", "n", "k", "r", "sz", "cm", "en", "ai", "dl", "il", "cr", "up", "cl", "ow"}, [][]driver.Value{
				{"public", "orders", "r", int64(12000), nil, "订单", "", nil, int64(40960), int64(16384), "", "", "", "postgres"},
			}, nil
		case strings.Contains(q, "FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1"):
			return []string{"k", "c"}, [][]driver.Value{{"r", "订单表"}}, nil
		case strings.Contains(q, "FROM pg_attribute"):
			return []string{"n", "t", "nul", "def", "cm", "id", "gen", "col"}, [][]driver.Value{
				{"id", "bigint", false, "nextval('orders_id_seq'::regclass)", "主键", "", "", nil},
				{"amount", "numeric(10,2)", false, "0", "金额", "", "", nil},
			}, nil
		case strings.Contains(q, "FROM pg_index"):
			return []string{"n", "u", "p", "m", "d", "cols", "ex", "con"}, [][]driver.Value{
				{"orders_pkey", true, true, "btree", "", "id", false, "orders_pkey"},
			}, nil
		case strings.Contains(q, "FROM pg_constraint"):
			return []string{"n", "t", "d"}, [][]driver.Value{
				{"chk_amt", "c", "CHECK (amount >= 0)"},
			}, nil
		default:
			return nil, nil, errors.New("unexpected pg query: " + q)
		}
	})

	// 1. 验证 PG TablesDetail 自动计算 Size = DataLen + IndexLen
	cl := &Client{Conn: Conn{Kind: Postgres}, dbs: map[string]*sql.DB{"shop": db}}
	tables, err := cl.TablesDetail(context.Background(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) != 1 || tables[0].Size == nil || *tables[0].Size != 40960+16384 {
		t.Fatalf("Size 应为 DataLen+IndexLen=57344：%+v", tables)
	}

	// 2. 验证 PG pgTable 并发查询结果完整
	ti, err := pgTable(context.Background(), db, "public", "orders")
	if err != nil {
		t.Fatal(err)
	}
	if len(ti.Columns) != 2 || !ti.Columns[0].Key || !ti.Columns[0].Auto {
		t.Fatalf("PG 列解析异常：%+v", ti.Columns)
	}
	if len(ti.PrimaryKey) != 1 || ti.PrimaryKey[0] != "id" || !strings.Contains(ti.DDL, "CHECK (amount >= 0)") {
		t.Fatalf("PG DDL/主键异常：pk=%v ddl=%s", ti.PrimaryKey, ti.DDL)
	}
}
