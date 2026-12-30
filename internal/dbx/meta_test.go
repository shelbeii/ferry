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
	"time"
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
			return []string{"k", "unlogged", "unpopulated", "c", "vd", "ro", "no"}, [][]driver.Value{{"r", false, false, "订单表", "", "", false}}, nil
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

func TestMySQLTableSingleWaveAllFourQueriesAndView(t *testing.T) {
	// 4 路并发栅栏：只有 4 条元数据查询同时发出（而不是先串行 TABLES 再并发 3 条），栅栏才会放行。
	var arrived atomic.Int32
	allArrived := make(chan struct{})
	waitBarrier := func() error {
		if arrived.Add(1) == 4 {
			close(allArrived)
		}
		select {
		case <-allArrived:
			return nil
		case <-time.After(2 * time.Second):
			return errors.New("mysqlTable 未在单轮内 4 路并发")
		}
	}

	var queries atomic.Int32
	db := openMetaMockDB(t, func(q string) ([]string, [][]driver.Value, error) {
		queries.Add(1)
		if err := waitBarrier(); err != nil {
			return nil, nil, err
		}
		switch {
		case strings.Contains(q, "information_schema.TABLES"):
			return []string{"t", "c", "e", "col"}, [][]driver.Value{{"VIEW", "VIEW", "", "utf8mb4_general_ci"}}, nil
		case strings.Contains(q, "information_schema.COLUMNS"):
			return []string{"n", "ct", "dt", "nul", "def", "ex", "k", "cm", "col"}, [][]driver.Value{
				{"id", "bigint", "bigint", "NO", nil, "", "", "", "utf8mb4_general_ci"},
			}, nil
		case strings.Contains(q, "information_schema.STATISTICS"):
			return []string{"in", "nu", "cn", "sp", "it"}, nil, nil
		case strings.Contains(q, "SHOW CREATE TABLE"):
			// MySQL 视图在 SHOW CREATE TABLE 时直接返回 4 列，无需再发 SHOW CREATE VIEW
			return []string{"View", "Create View", "character_set_client", "collation_connection"}, [][]driver.Value{
				{"v_users", "CREATE VIEW `v_users` AS select 1", "utf8mb4", "utf8mb4_general_ci"},
			}, nil
		default:
			return nil, nil, errors.New("unexpected query: " + q)
		}
	})

	ti, err := mysqlTable(context.Background(), db, "app", "v_users", false)
	if err != nil {
		t.Fatal(err)
	}
	if queries.Load() != 4 || ti.Type != "view" || !strings.Contains(ti.DDL, "CREATE VIEW") || ti.Comment != "" {
		t.Fatalf("MySQL 视图单轮查询结果异常：queries=%d ti=%+v", queries.Load(), ti)
	}
	if ti.Columns[0].Collation != "" {
		t.Fatalf("与表默认排序规则相同的列应清空 Collation：%q", ti.Columns[0].Collation)
	}

	// 表不存在时返回友好的中文错误
	dbMissing := openMetaMockDB(t, func(q string) ([]string, [][]driver.Value, error) {
		if strings.Contains(q, "information_schema.TABLES") {
			return []string{"t", "c", "e", "col"}, nil, nil
		}
		return nil, nil, errors.New("Table 'app.missing' doesn't exist")
	})
	if _, err := mysqlTable(context.Background(), dbMissing, "app", "missing", false); err == nil || !strings.Contains(err.Error(), "库 app 里没有表 missing") {
		t.Fatalf("表不存在错误不符合预期：%v", err)
	}
}

func TestPGTableSingleWaveViewAndMissing(t *testing.T) {
	var arrived atomic.Int32
	allArrived := make(chan struct{})
	waitBarrier := func() error {
		if arrived.Add(1) == 4 {
			close(allArrived)
		}
		select {
		case <-allArrived:
			return nil
		case <-time.After(2 * time.Second):
			return errors.New("pgTable 未在单轮内 4 路并发")
		}
	}

	var queries atomic.Int32
	db := openMetaMockDB(t, func(q string) ([]string, [][]driver.Value, error) {
		queries.Add(1)
		if err := waitBarrier(); err != nil {
			return nil, nil, err
		}
		switch {
		case strings.Contains(q, "FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1"):
			return []string{"k", "unlogged", "unpopulated", "c", "vd", "ro", "no"}, [][]driver.Value{{"v", false, false, "视图说明", "SELECT 1 AS id;", "", true}}, nil
		case strings.Contains(q, "FROM pg_attribute"):
			return []string{"n", "t", "nul", "def", "cm", "id", "gen", "col"}, [][]driver.Value{
				{"id", "integer", true, nil, "", "", "", nil},
			}, nil
		case strings.Contains(q, "FROM pg_index"):
			return []string{"n", "u", "p", "m", "d", "cols", "ex", "con"}, nil, nil
		case strings.Contains(q, "FROM pg_constraint"):
			return []string{"n", "t", "d"}, nil, nil
		default:
			return nil, nil, errors.New("unexpected pg query: " + q)
		}
	})

	ti, err := pgTable(context.Background(), db, "public", "v_orders")
	if err != nil {
		t.Fatal(err)
	}
	if queries.Load() != 4 || ti.Type != "view" || !strings.Contains(ti.DDL, "CREATE VIEW") || !strings.Contains(ti.DDL, "SELECT 1 AS id;") {
		t.Fatalf("PG 视图单轮查询结果异常：queries=%d ti=%+v", queries.Load(), ti)
	}

	dbMissing := openMetaMockDB(t, func(q string) ([]string, [][]driver.Value, error) {
		if strings.Contains(q, "FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1") {
			return []string{"k", "unlogged", "unpopulated", "c", "vd", "ro", "no"}, nil, nil
		}
		return nil, nil, errors.New(`relation "public.missing" does not exist`)
	})
	if _, err := pgTable(context.Background(), dbMissing, "public", "missing"); err == nil || !strings.Contains(err.Error(), "模式 public 里没有表 missing") {
		t.Fatalf("PG 表不存在错误不符合预期：%v", err)
	}
}
