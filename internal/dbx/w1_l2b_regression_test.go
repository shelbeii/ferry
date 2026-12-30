package dbx

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// w1MockDB 是一个轻量、确定性的单测 SQL 驱动，支持 Exec、Query、BeginTx 以及 PG 事务状态钩子（PgTxStatus）。
type w1MockHandler struct {
	query func(ctx context.Context, query string, args []driver.NamedValue, txActive bool) ([]string, [][]driver.Value, error)
	exec  func(ctx context.Context, query string, args []driver.NamedValue, txActive bool) error
	// onPgStatus 可选：自定义连接级 PG 事务状态（'I'/'T'/'E'）。
	onPgStatus func() byte
}

type w1MockDriver struct {
	mu       sync.RWMutex
	handlers map[string]*w1MockHandler
	seq      int
}

var (
	w1MockOnce sync.Once
	w1MockDrv  = &w1MockDriver{handlers: map[string]*w1MockHandler{}}
)

func openW1MockDB(t *testing.T, h *w1MockHandler) *sql.DB {
	t.Helper()
	w1MockOnce.Do(func() {
		sql.Register("ferry_w1_l2b_mock", w1MockDrv)
	})
	w1MockDrv.mu.Lock()
	w1MockDrv.seq++
	dsn := fmt.Sprintf("mock_%d", w1MockDrv.seq)
	w1MockDrv.handlers[dsn] = h
	w1MockDrv.mu.Unlock()
	db, err := sql.Open("ferry_w1_l2b_mock", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(4)
	t.Cleanup(func() {
		_ = db.Close()
		w1MockDrv.mu.Lock()
		delete(w1MockDrv.handlers, dsn)
		w1MockDrv.mu.Unlock()
	})
	return db
}

func (d *w1MockDriver) Open(dsn string) (driver.Conn, error) {
	d.mu.RLock()
	h := d.handlers[dsn]
	d.mu.RUnlock()
	if h == nil {
		return nil, errors.New("mock handler not found: " + dsn)
	}
	return &w1MockConn{h: h}, nil
}

type w1MockConn struct {
	h        *w1MockHandler
	inTx     bool
	txOpts   driver.TxOptions
	pgStatus byte
}

func (c *w1MockConn) PgTxStatus() byte {
	if c.h.onPgStatus != nil {
		return c.h.onPgStatus()
	}
	if c.pgStatus != 0 {
		return c.pgStatus
	}
	return 'I'
}

func (c *w1MockConn) CheckNamedValue(*driver.NamedValue) error { return nil }
func (c *w1MockConn) Prepare(string) (driver.Stmt, error)      { return nil, errors.New("unused") }
func (c *w1MockConn) Close() error                             { return nil }
func (c *w1MockConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *w1MockConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.inTx = true
	c.txOpts = opts
	return &w1MockTx{c: c}, nil
}

func (c *w1MockConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.h.query == nil {
		return nil, errors.New("unexpected query: " + query)
	}
	cols, rows, err := c.h.query(ctx, query, args, c.inTx)
	if err != nil {
		return nil, err
	}
	return &w1MockRows{cols: cols, rows: rows}, nil
}

func (c *w1MockConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.h.exec == nil {
		return driver.RowsAffected(0), nil
	}
	if err := c.h.exec(ctx, query, args, c.inTx); err != nil {
		return nil, err
	}
	return driver.RowsAffected(1), nil
}

type w1MockTx struct{ c *w1MockConn }

func (tx *w1MockTx) Commit() error {
	tx.c.inTx = false
	return nil
}

func (tx *w1MockTx) Rollback() error {
	tx.c.inTx = false
	return nil
}

type w1MockRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *w1MockRows) Columns() []string { return r.cols }
func (r *w1MockRows) Close() error      { return nil }
func (r *w1MockRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func newW1MockClient(kind, dbName string, db *sql.DB) *Client {
	dbs := map[string]*sql.DB{
		dbName: db,
		dbName + "\x00" + strconv.Itoa(int(roleImport)): db,
	}
	if dbName != "" {
		dbs[""] = db
	}
	return &Client{
		Conn: Conn{ID: "mock-" + kind + "-" + dbName, Name: "mock", Kind: kind, Database: dbName},
		dbs:  dbs,
	}
}

// ============================================================================
// B029: MySQL 还原预检可执行注释、SET/ALTER/标识符与大小写变体
// ============================================================================

func TestB029_MySQLRestoreCheck_ExecutableCommentsAndVariants(t *testing.T) {
	t.Run("standard mysqldump full backup is not falsely blocked", func(t *testing.T) {
		dumpSQL := strings.Join([]string{
			"/*!40014 SET @OLD_UNIQUE_CHECKS=@@UNIQUE_CHECKS, UNIQUE_CHECKS=0 */;",
			"/*!40014 SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0 */;",
			"DROP TABLE IF EXISTS `customer`;",
			"CREATE TABLE `customer` (`id` int PRIMARY KEY);",
			"DROP TABLE IF EXISTS `orders`;",
			"CREATE TABLE `orders` (`id` int PRIMARY KEY, `cid` int, CONSTRAINT `fk_c` FOREIGN KEY (`cid`) REFERENCES `customer` (`id`));",
			"/*!40014 SET FOREIGN_KEY_CHECKS=@OLD_FOREIGN_KEY_CHECKS */;",
			"DROP TABLE IF EXISTS `after_restore`;",
		}, "\n")
		targets, _, err := scanRestoreDropTargets(t.Context(), MySQL, strings.NewReader(dumpSQL))
		if err != nil {
			t.Fatalf("标准 mysqldump 应通过扫描，实际报错：%v", err)
		}
		if len(targets) != 3 || !targets[0].fkChecksDisabled || !targets[1].fkChecksDisabled || targets[2].fkChecksDisabled {
			t.Fatalf("fkChecksDisabled 状态异常：%+v", targets)
		}

		// 验证经 CheckRestoreSQL 检查库内存在 orders -> customer 外键时不会触发 res.Blocked
		p := writeRestoreScript(t, dumpSQL)
		db := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "@@lower_case_table_names"):
					return []string{"lctn"}, [][]driver.Value{{int64(0)}}, nil
				case strings.Contains(q, "KEY_COLUMN_USAGE"):
					return []string{"s", "t", "c", "r"}, [][]driver.Value{{"shop", "orders", "fk_c", "customer"}}, nil
				case strings.Contains(q, "VIEW_TABLE_USAGE"):
					return []string{"vs", "vn", "tn"}, nil, nil
				default:
					return nil, nil, errors.New("unexpected query: " + q)
				}
			},
		})
		cl := newW1MockClient(MySQL, "shop", db)
		res, err := cl.CheckRestoreSQL(t.Context(), "shop", p)
		if err != nil {
			t.Fatalf("标准 mysqldump 整库还原不应失败：%v", err)
		}
		if res.Blocked != "" {
			t.Fatalf("标准 mysqldump 整库还原不应被 Blocked 误拦：%s", res.Blocked)
		}
	})

	t.Run("external child table referencing mysqldump parent is still blocked", func(t *testing.T) {
		dumpSQL := "/*!40014 SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0 */;\n" +
			"DROP TABLE IF EXISTS `customer`;\nCREATE TABLE `customer` (`id` int PRIMARY KEY);\n"
		p := writeRestoreScript(t, dumpSQL)
		db := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "@@lower_case_table_names"):
					return []string{"lctn"}, [][]driver.Value{{int64(0)}}, nil
				case strings.Contains(q, "KEY_COLUMN_USAGE"):
					return []string{"s", "t", "c", "r"}, [][]driver.Value{{"shop", "external_invoices", "fk_inv", "customer"}}, nil
				case strings.Contains(q, "VIEW_TABLE_USAGE"):
					return []string{"vs", "vn", "tn"}, nil, nil
				default:
					return nil, nil, errors.New("unexpected query: " + q)
				}
			},
		})
		cl := newW1MockClient(MySQL, "shop", db)
		res, err := cl.CheckRestoreSQL(t.Context(), "shop", p)
		if err != nil {
			t.Fatalf("CheckRestoreSQL unexpected err: %v", err)
		}
		if res.Blocked == "" || len(res.ExternalDeps) != 1 {
			t.Fatalf("存在外部子表引用时必须继续阻断：res=%+v", res)
		}
	})

	t.Run("blocks single-table mysqldump, SET variants, and ALTER TABLE without DROP TABLE", func(t *testing.T) {
		blockedScripts := []struct {
			name string
			sql  string
		}{
			{
				name: "single-table mysqldump child only",
				sql:  "/*!40014 SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0 */;\nDROP TABLE IF EXISTS `orders`;\nCREATE TABLE `orders` (`id` int, `cid` int, FOREIGN KEY (`cid`) REFERENCES `customer` (`id`));\n",
			},
			{
				name: "mariadb executable comment",
				sql:  "/*M!100100 SET FOREIGN_KEY_CHECKS=0 */;\nDROP TABLE orders;\nCREATE TABLE orders(cid int, FOREIGN KEY(cid) REFERENCES customer(id));\n",
			},
			{
				name: "SET FOREIGN_KEY_CHECKS=OFF with ALTER TABLE and no DROP TABLE",
				sql:  "SET FOREIGN_KEY_CHECKS = OFF;\nALTER TABLE child ADD CONSTRAINT fk_p FOREIGN KEY (pid) REFERENCES missing_parent (id);\nINSERT INTO child VALUES (1, 999);\n",
			},
			{
				name: "SET @@FOREIGN_KEY_CHECKS=0 multi-assign with ALTER TABLE and no DROP",
				sql:  "SET @a = 1, @@FOREIGN_KEY_CHECKS = 0, UNIQUE_CHECKS = 0;\nALTER TABLE child ADD FOREIGN KEY (pid) REFERENCES missing_parent(id);\n",
			},
			{
				name: "SET @@SESSION.FOREIGN_KEY_CHECKS=FALSE with CREATE TABLE and no DROP",
				sql:  "SET @@SESSION.FOREIGN_KEY_CHECKS = FALSE;\nCREATE TABLE child(pid int, FOREIGN KEY(pid) REFERENCES missing_parent(id));\n",
			},
			{
				name: "indirect user variable SET @f=0",
				sql:  "SET @f = 0; SET FOREIGN_KEY_CHECKS = @f;\nALTER TABLE child ADD FOREIGN KEY (pid) REFERENCES missing_parent(id);\n",
			},
		}
		for _, tc := range blockedScripts {
			t.Run(tc.name, func(t *testing.T) {
				if _, _, err := scanRestoreDropTargets(t.Context(), MySQL, strings.NewReader(tc.sql)); err == nil || !strings.Contains(err.Error(), "未包含父表") {
					t.Fatalf("应拦截缺父表脚本，实际 err=%v", err)
				}
				p := writeRestoreScript(t, tc.sql)
				db := openW1MockDB(t, &w1MockHandler{
					query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
						if strings.Contains(q, "@@lower_case_table_names") {
							return []string{"lctn"}, [][]driver.Value{{int64(0)}}, nil
						}
						return nil, nil, errors.New("unexpected query: " + q)
					},
				})
				cl := newW1MockClient(MySQL, "shop", db)
				if _, err := cl.CheckRestoreSQL(t.Context(), "shop", p); err == nil || !strings.Contains(err.Error(), "未包含父表") {
					t.Fatalf("CheckRestoreSQL 应拦截缺父表脚本，实际 err=%v", err)
				}
			})
		}
	})

	t.Run("SET GLOBAL does not disable session FOREIGN_KEY_CHECKS", func(t *testing.T) {
		sqlText := "SET GLOBAL FOREIGN_KEY_CHECKS = 0; SET @@GLOBAL.FOREIGN_KEY_CHECKS = 0; DROP TABLE a;"
		targets, _, err := scanRestoreDropTargets(t.Context(), MySQL, strings.NewReader(sqlText))
		if err != nil || len(targets) != 1 || targets[0].fkChecksDisabled {
			t.Fatalf("SET GLOBAL 不应影响当前会话 fkChecksDisabled：%+v err=%v", targets, err)
		}
	})

	t.Run("qualified/unqualified mix without USE and lower_case_table_names normalization", func(t *testing.T) {
		mixedQual := "SET FOREIGN_KEY_CHECKS=0;\n" +
			"DROP TABLE shop.parents;\nCREATE TABLE shop.parents(id int primary key);\n" +
			"DROP TABLE shop.children;\nCREATE TABLE shop.children(id int, pid int, FOREIGN KEY(pid) REFERENCES parents(id));\n"
		mixedUnqualChild := "SET FOREIGN_KEY_CHECKS=0;\n" +
			"DROP TABLE shop.parents;\nCREATE TABLE shop.parents(id int primary key);\n" +
			"DROP TABLE children;\nCREATE TABLE children(id int, pid int, FOREIGN KEY(pid) REFERENCES parents(id));\n"
		mixedCase := "SET FOREIGN_KEY_CHECKS=0;\n" +
			"DROP TABLE Customers;\nCREATE TABLE Customers(id int primary key);\n" +
			"DROP TABLE Orders;\nCREATE TABLE Orders(id int, cid int, FOREIGN KEY(cid) REFERENCES customers(id));\n"

		runCheck := func(script string, lctn int64) error {
			p := writeRestoreScript(t, script)
			db := openW1MockDB(t, &w1MockHandler{
				query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
					switch {
					case strings.Contains(q, "@@lower_case_table_names"):
						return []string{"lctn"}, [][]driver.Value{{lctn}}, nil
					case strings.Contains(q, "KEY_COLUMN_USAGE"):
						return []string{"s", "t", "c", "r"}, nil, nil
					case strings.Contains(q, "VIEW_TABLE_USAGE"):
						return []string{"vs", "vn", "tn"}, nil, nil
					default:
						return nil, nil, errors.New("unexpected query: " + q)
					}
				},
			})
			cl := newW1MockClient(MySQL, "shop", db)
			_, err := cl.CheckRestoreSQL(t.Context(), "shop", p)
			return err
		}

		if err := runCheck(mixedQual, 0); err != nil {
			t.Fatalf("无 USE 混用 shop.parents 与 REFERENCES parents 应放行，实际：%v", err)
		}
		if err := runCheck(mixedUnqualChild, 0); err != nil {
			t.Fatalf("按默认库名补齐 shop.parents 与非限定 REFERENCES parents 应放行，实际：%v", err)
		}
		if err := runCheck(mixedCase, 1); err != nil {
			t.Fatalf("lower_case_table_names=1 下 Customers 与 customers 应归一化匹配，实际：%v", err)
		}
		if err := runCheck(mixedCase, 0); err == nil || !strings.Contains(err.Error(), "未包含父表") {
			t.Fatalf("lower_case_table_names=0 下 Customers 与 customers 大小写不同应报错，实际：%v", err)
		}
	})
}

// ============================================================================
// B030: MySQL checkMySQLReplaceForeignKeys 回归与就地外键保留/补建
// ============================================================================

func TestB030_MySQLMigrate_SkipParentAndUnselectedParentEagerFK(t *testing.T) {
	t.Run("mySQLMigrationTableDDLFor keeps eager FK and defers covered FK", func(t *testing.T) {
		child := &TableInfo{
			Name: "orders",
			DDL: "CREATE TABLE `orders` (\n" +
				"  `id` int NOT NULL,\n" +
				"  `cid` int DEFAULT NULL,\n" +
				"  `iid` int DEFAULT NULL,\n" +
				"  PRIMARY KEY (`id`),\n" +
				"  KEY `fk_customer` (`cid`),\n" +
				"  KEY `fk_item` (`iid`),\n" +
				"  CONSTRAINT `fk_customer` FOREIGN KEY (`cid`) REFERENCES `customer` (`id`),\n" +
				"  CONSTRAINT `fk_item` FOREIGN KEY (`iid`) REFERENCES `items` (`id`)\n" +
				") ENGINE=InnoDB",
		}
		checks := []migrationTableCheck{
			{MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Name: "customer"}, Skip: true}},
			{MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Name: "items"}, Create: true}},
			{MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Name: "orders"}, Create: true}},
		}
		ddl, deferred := mySQLMigrationTableDDLFor(child, func(ref string) bool {
			return ref != "" && !mySQLFKTargetCovered(ref, checks)
		})
		if !strings.Contains(ddl, "CONSTRAINT `fk_customer` FOREIGN KEY (`cid`) REFERENCES `customer` (`id`)") {
			t.Fatalf("指向跳过父表的外键应保留在 CREATE TABLE 中：\n%s", ddl)
		}
		if strings.Contains(ddl, "fk_item` FOREIGN KEY") {
			t.Fatalf("指向本次待复制父表的外键应推迟到数据复制后：\n%s", ddl)
		}
		if strings.Contains(ddl, ",\n) ENGINE=InnoDB") {
			t.Fatalf("剥离末尾外键后不应残留多余逗号：\n%s", ddl)
		}
		if len(deferred) != 1 || !strings.Contains(deferred[0], "fk_item") {
			t.Fatalf("deferred 外键异常：%v", deferred)
		}
	})

	t.Run("checkMySQLReplaceForeignKeys allows skip parent and unselected parent but still blocks unsafe replace cascade", func(t *testing.T) {
		db := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				if strings.Contains(q, "KEY_COLUMN_USAGE") {
					return []string{"s", "c", "p"}, [][]driver.Value{{"dstdb", "orders", "customer"}}, nil
				}
				return nil, nil, errors.New("unexpected query: " + q)
			},
		})
		// 1. 中断后 skip 续迁：customer 已跳过，orders 为空且尚无外键 -> 不应误拦
		skipResumePlan := &MigrationPlan{
			checks: []migrationTableCheck{
				{MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Name: "customer"}, Skip: true}},
				{
					MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Name: "orders"}, Create: false},
					depends:            []MigrationTable{{Name: "customer"}},
					existingDepends:    nil,
				},
			},
		}
		if err := skipResumePlan.checkMySQLReplaceForeignKeys(t.Context(), db, "dstdb"); err != nil {
			t.Fatalf("中断后 skip 续迁不应被 checkMySQLReplaceForeignKeys 拒绝：%v", err)
		}

		// 2. 目标已有 customer，仅迁移新建 orders -> 不应误拦
		newChildPlan := &MigrationPlan{
			checks: []migrationTableCheck{
				{
					MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Name: "orders"}, Create: true},
					depends:            []MigrationTable{{Name: "customer"}},
				},
			},
		}
		if err := newChildPlan.checkMySQLReplaceForeignKeys(t.Context(), db, "dstdb"); err != nil {
			t.Fatalf("迁移新建子表（父表已存在）不应被拒绝：%v", err)
		}

		// 3. 覆盖清空父表 customer，但子表 orders 未纳入覆盖 -> 必须继续阻断
		unsafeReplacePlan := &MigrationPlan{
			checks: []migrationTableCheck{
				{MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Name: "customer"}, Replace: true}},
			},
		}
		if err := unsafeReplacePlan.checkMySQLReplaceForeignKeys(t.Context(), db, "dstdb"); err == nil || !strings.Contains(err.Error(), "未纳入覆盖的外键引用表") {
			t.Fatalf("覆盖父表但未覆盖子表时仍须阻断，实际 err=%v", err)
		}
	})

	t.Run("migrateMySQL adds eager FK before copying bare existing child on skip resume", func(t *testing.T) {
		var dstOps []string
		srcDB := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "CONNECTION_ID"):
					return []string{"id"}, [][]driver.Value{{int64(1)}}, nil
				case strings.Contains(q, "FROM `orders`"):
					return []string{"id", "cid"}, [][]driver.Value{{int64(10), int64(1)}}, nil
				default:
					return nil, nil, errors.New("unexpected src query: " + q)
				}
			},
		})
		ordersWithFK := "CREATE TABLE `orders` (\n  `id` int NOT NULL,\n  `cid` int DEFAULT NULL,\n  PRIMARY KEY (`id`),\n  KEY `fk_customer` (`cid`),\n  CONSTRAINT `fk_customer` FOREIGN KEY (`cid`) REFERENCES `customer` (`id`)\n) ENGINE=InnoDB"
		ordersBare := "CREATE TABLE `orders` (\n  `id` int NOT NULL,\n  `cid` int DEFAULT NULL,\n  PRIMARY KEY (`id`),\n  KEY `fk_customer` (`cid`)\n) ENGINE=InnoDB"
		dstDB := openW1MockDB(t, &w1MockHandler{
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				dstOps = append(dstOps, q)
				return nil
			},
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "CONNECTION_ID"):
					return []string{"id"}, [][]driver.Value{{int64(2)}}, nil
				case strings.Contains(q, "REFERENTIAL_CONSTRAINTS"):
					return []string{"cn", "tn"}, nil, nil
				case strings.Contains(q, "information_schema.TRIGGERS"):
					return []string{"ex"}, [][]driver.Value{{false}}, nil
				case strings.Contains(q, "SELECT 1 FROM `orders` LIMIT 1"):
					return []string{"one"}, nil, nil
				case strings.Contains(q, "@@max_allowed_packet"):
					return []string{"p"}, [][]driver.Value{{int64(4 << 20)}}, nil
				case strings.Contains(q, "SHOW COUNT(*) WARNINGS"):
					return []string{"c"}, [][]driver.Value{{int64(0)}}, nil
				case strings.Contains(q, "SHOW CREATE TABLE `orders`"):
					return []string{"Table", "Create Table"}, [][]driver.Value{{"orders", ordersWithFK}}, nil
				default:
					return nil, nil, errors.New("unexpected dst query: " + q)
				}
			},
		})
		srcCl := newW1MockClient(MySQL, "srcdb", srcDB)
		dstCl := newW1MockClient(MySQL, "dstdb", dstDB)
		sc, err := srcDB.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer sc.Close()
		dc, err := dstDB.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer dc.Close()

		srcOrders := &TableInfo{
			Name:       "orders",
			DDL:        ordersWithFK,
			Columns:    []ColumnInfo{{Name: "id", Type: "int"}, {Name: "cid", Type: "int"}},
			PrimaryKey: []string{"id"},
		}
		dstOrders := &TableInfo{Name: "orders", DDL: ordersBare}
		plan := &MigrationPlan{
			Method: "INSERT",
			checks: []migrationTableCheck{
				{MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Name: "customer"}, Skip: true}, source: &TableInfo{Name: "customer"}, target: &TableInfo{Name: "customer"}},
				{MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Name: "orders"}, Create: false}, source: srcOrders, target: dstOrders, depends: []MigrationTable{{Name: "customer"}}},
			},
		}
		res, err := migrateMySQL(t.Context(), sc, dc, srcCl, "srcdb", dstCl, MigrationOptions{TargetDB: "dstdb", IfExists: "skip"}, plan, &migrationProgress{})
		if err != nil {
			t.Fatalf("skip 续迁应成功，实际失败：%v", err)
		}
		if len(res.Skipped) != 1 || len(res.Completed) != 1 {
			t.Fatalf("迁移结果异常：%+v", res)
		}
		alterIdx, insertIdx := -1, -1
		for i, op := range dstOps {
			if strings.Contains(op, "ALTER TABLE `orders` ADD CONSTRAINT `fk_customer`") {
				alterIdx = i
			}
			if strings.HasPrefix(op, "INSERT INTO `orders`") {
				insertIdx = i
			}
		}
		if alterIdx < 0 || insertIdx < 0 || alterIdx >= insertIdx {
			t.Fatalf("应在复制数据前先补齐指向跳过父表的外键，实际执行顺序 alterIdx=%d insertIdx=%d ops=%v", alterIdx, insertIdx, dstOps)
		}
	})
}

// ============================================================================
// B031: ImportCSV 覆盖模式不再无条件过滤自引用级联外键
// ============================================================================

func TestB031_CSVIntegrity_SelfRefCascadingFKInReplaceMode(t *testing.T) {
	t.Run("MySQL replace includes self-referencing CASCADE and SET NULL", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			truncate     bool
			conflict     string
			rule         string
			wantErr      bool
			wantNoFilter bool
		}{
			{"replace without truncate CASCADE blocked", false, "replace", "CASCADE", true, true},
			{"replace without truncate SET NULL blocked", false, "replace", "SET NULL", true, true},
			{"replace without truncate SET DEFAULT blocked", false, "replace", "SET DEFAULT", true, true},
			{"replace without truncate RESTRICT allowed", false, "replace", "RESTRICT", false, true},
			{"replace with truncate CASCADE blocked", true, "replace", "CASCADE", true, true},
			{"truncate only excludes self-ref in SQL", true, "", "CASCADE", false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var capturedSQL string
				db := openW1MockDB(t, &w1MockHandler{
					query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
						capturedSQL = q
						if strings.Contains(q, "TABLE_NAME AS BINARY)<>CAST(REFERENCED_TABLE_NAME") {
							// 排除自引用后模拟无外部引用返回空集
							return []string{"s", "c", "r"}, nil, nil
						}
						// 未排除自引用时返回自引用记录
						return []string{"s", "c", "r"}, [][]driver.Value{{"shop", "categories", tc.rule}}, nil
					},
				})
				tx, err := db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				err = prepareCSVTable(t.Context(), tx, MySQL, "shop", CSVImport{
					Table:    "categories",
					Truncate: tc.truncate,
					Conflict: tc.conflict,
				}, "`categories`")
				hasSelfExclusion := strings.Contains(capturedSQL, "TABLE_NAME AS BINARY)<>CAST(REFERENCED_TABLE_NAME")
				if tc.wantNoFilter && hasSelfExclusion {
					t.Fatalf("MySQL replace 模式不应过滤自引用外键：%s", capturedSQL)
				}
				if !tc.wantNoFilter && !hasSelfExclusion {
					t.Fatalf("仅 Truncate 模式应保留自引用过滤：%s", capturedSQL)
				}
				if tc.wantErr && (err == nil || !strings.Contains(err.Error(), "级联")) {
					t.Fatalf("应拦截自引用级联外键，实际 err=%v", err)
				}
				if !tc.wantErr && err != nil {
					t.Fatalf("不应误拦，实际 err=%v", err)
				}
			})
		}
	})

	t.Run("PostgreSQL replace checks self-referencing ON UPDATE cascade", func(t *testing.T) {
		var capturedSQL string
		db := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				capturedSQL = q
				return []string{"child"}, [][]driver.Value{{"categories"}}, nil
			},
		})
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		err = prepareCSVTable(t.Context(), tx, Postgres, "app", CSVImport{
			Table:    "categories",
			Columns:  []string{"id", "code", "parent_code"},
			Truncate: false,
			Conflict: "replace",
		}, `"public"."categories"`)
		if err == nil || !strings.Contains(err.Error(), "级联") {
			t.Fatalf("PG replace 模式应拦截自引用 ON UPDATE 级联外键，实际 err=%v", err)
		}
		if strings.Contains(capturedSQL, "IN (SELECT oid FROM targets) AND fk.conrelid<>fk.confrelid") {
			t.Fatalf("PG 查询不应在顶层无条件写死 fk.conrelid<>fk.confrelid：%s", capturedSQL)
		}
		if !strings.Contains(capturedSQL, "($2 AND fk.conrelid<>fk.confrelid AND fk.confdeltype") {
			t.Fatalf("PG 查询应仅在 $2（Truncate）分支排除自引用：%s", capturedSQL)
		}
	})
}

// ============================================================================
// B033: PostgreSQL 整库 replace/skip 冲突预检覆盖 ENUM 与触发器，且不吞 42710
// ============================================================================

func TestB033_PGWholeMigration_EnumAndTriggerConflicts(t *testing.T) {
	t.Run("isPGAlreadyExists no longer swallows 42710 duplicate_object", func(t *testing.T) {
		if isPGAlreadyExists(&pgconn.PgError{Code: "42710"}) {
			t.Fatal("42710 duplicate_object 不应被 isPGAlreadyExists 静默吞掉")
		}
		for _, code := range []string{"42P07", "42723", "42P06"} {
			if !isPGAlreadyExists(&pgconn.PgError{Code: code}) {
				t.Fatalf("%s 仍应受支持", code)
			}
		}
	})

	t.Run("checkPGProgramConflicts catches mismatched enum labels/order and non-enum type collision", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			dstType   string
			dstLabels string
			wantErr   bool
			wantMatch bool
		}{
			{"different enum order rejected", "e", "'happy', 'ok', 'sad'", true, false},
			{"missing enum label rejected", "e", "'sad', 'ok'", true, false},
			{"extra enum label rejected", "e", "'sad', 'ok', 'happy', 'angry'", true, false},
			{"non-enum collision rejected", "d", "", true, false},
			{"exact match allowed and skipped", "e", "'sad', 'ok', 'happy'", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srcDB := openW1MockDB(t, &w1MockHandler{
					query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
						if strings.Contains(q, "FROM pg_type") {
							return []string{"name", "labels"}, [][]driver.Value{{"mood", "'sad', 'ok', 'happy'"}}, nil
						}
						return []string{"k", "n", "a", "d"}, nil, nil
					},
				})
				dstDB := openW1MockDB(t, &w1MockHandler{
					query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
						if strings.Contains(q, "FROM pg_type") {
							return []string{"name", "typtype", "labels"}, [][]driver.Value{{"mood", tc.dstType, tc.dstLabels}}, nil
						}
						return []string{"k", "n", "a", "d"}, nil, nil
					},
				})
				srcTx, _ := srcDB.BeginTx(t.Context(), nil)
				dstTx, _ := dstDB.BeginTx(t.Context(), nil)
				defer srcTx.Rollback()
				defer dstTx.Rollback()

				matching, err := checkPGProgramConflicts(t.Context(), srcTx, dstTx, "public")
				if tc.wantErr {
					if err == nil || !strings.Contains(err.Error(), "枚举不兼容") {
						t.Fatalf("应拒绝不兼容枚举，实际 err=%v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("完全一致枚举不应报错：%v", err)
				}
				if tc.wantMatch && !matching["mood"] {
					t.Fatalf("一致枚举应返回在 matching 集合中以跳过重复 CREATE TYPE：%v", matching)
				}
			})
		}
	})

	t.Run("diffPGTriggersForRelation detects view and skipped-table trigger conflicts and restores only missing", func(t *testing.T) {
		viewInfo := &TableInfo{Schema: "public", Name: "v_orders", Type: "view"}
		tableInfo := &TableInfo{Schema: "public", Name: "orders", Type: "table"}

		// 1. 视图 INSTEAD OF 触发器同名异义 -> 报错
		srcDB1 := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				return []string{"n", "d", "e"}, [][]driver.Value{
					{"trg_ins", "CREATE TRIGGER trg_ins INSTEAD OF INSERT ON public.v_orders FOR EACH ROW EXECUTE FUNCTION fn_new()", "O"},
				}, nil
			},
		})
		dstDB1 := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				if strings.Contains(q, "to_regclass") {
					return []string{"ex"}, [][]driver.Value{{true}}, nil
				}
				return []string{"n", "d", "e"}, [][]driver.Value{
					{"trg_ins", "CREATE TRIGGER trg_ins INSTEAD OF INSERT ON public.v_orders FOR EACH ROW EXECUTE FUNCTION fn_old()", "O"},
				}, nil
			},
		})
		if _, err := diffPGTriggersForRelation(t.Context(), srcDB1, dstDB1, viewInfo); err == nil || !strings.Contains(err.Error(), "触发器 trg_ins") {
			t.Fatalf("视图触发器定义不一致必须报错，实际 err=%v", err)
		}

		// 2. 跳过表触发器 tgenabled 不同 -> 报错
		dstDB2 := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				if strings.Contains(q, "to_regclass") {
					return []string{"ex"}, [][]driver.Value{{true}}, nil
				}
				return []string{"n", "d", "e"}, [][]driver.Value{
					{"trg_ins", "CREATE TRIGGER trg_ins INSTEAD OF INSERT ON public.v_orders FOR EACH ROW EXECUTE FUNCTION fn_new()", "D"},
				}, nil
			},
		})
		if _, err := diffPGTriggersForRelation(t.Context(), srcDB1, dstDB2, tableInfo); err == nil || !strings.Contains(err.Error(), "不一致") {
			t.Fatalf("触发器启用状态不一致必须报错，实际 err=%v", err)
		}

		// 3. 目标存在额外触发器 -> 报错
		dstDB3 := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				if strings.Contains(q, "to_regclass") {
					return []string{"ex"}, [][]driver.Value{{true}}, nil
				}
				return []string{"n", "d", "e"}, [][]driver.Value{
					{"trg_ins", "CREATE TRIGGER trg_ins INSTEAD OF INSERT ON public.v_orders FOR EACH ROW EXECUTE FUNCTION fn_new()", "O"},
					{"trg_extra", "CREATE TRIGGER trg_extra AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION fn_extra()", "O"},
				}, nil
			},
		})
		if _, err := diffPGTriggersForRelation(t.Context(), srcDB1, dstDB3, tableInfo); err == nil || !strings.Contains(err.Error(), "源库没有的触发器 trg_extra") {
			t.Fatalf("目标存在额外触发器必须报错，实际 err=%v", err)
		}

		// 4. 跳过表已有 1 个一致触发器 + 缺失 1 个触发器 -> 跳过已有，仅补建缺失
		srcDB4 := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				return []string{"n", "d", "e"}, [][]driver.Value{
					{"trg_a", "CREATE TRIGGER trg_a AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION fa()", "O"},
					{"trg_b", "CREATE TRIGGER trg_b AFTER UPDATE ON public.orders FOR EACH ROW EXECUTE FUNCTION fb()", "D"},
				}, nil
			},
		})
		dstDB4 := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				if strings.Contains(q, "to_regclass") {
					return []string{"ex"}, [][]driver.Value{{true}}, nil
				}
				return []string{"n", "d", "e"}, [][]driver.Value{
					{"trg_a", "CREATE TRIGGER trg_a AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION fa()", "O"},
				}, nil
			},
		})
		missing, err := diffPGTriggersForRelation(t.Context(), srcDB4, dstDB4, tableInfo)
		if err != nil {
			t.Fatalf("应仅返回缺失触发器，实际报错：%v", err)
		}
		if len(missing) != 1 || missing[0].name != "trg_b" || missing[0].enabled != "D" {
			t.Fatalf("缺失触发器集合异常：%+v", missing)
		}
	})

	t.Run("pgMigrationSchema skips matching enum and matching trigger while emitting only missing trigger", func(t *testing.T) {
		srcDB := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "SELECT nspname FROM pg_namespace"):
					return []string{"n"}, [][]driver.Value{{"public"}}, nil
				case strings.Contains(q, "FROM pg_proc") && strings.Contains(q, "oidvectortypes"):
					return []string{"k", "n", "a", "d"}, nil, nil
				case strings.Contains(q, "FROM pg_type"):
					return []string{"name", "labels"}, [][]driver.Value{
						{"mood", "'sad', 'ok', 'happy'"},
						{"fresh_enum", "'a', 'b'"},
					}, nil
				case strings.Contains(q, "FROM pg_sequence"):
					return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, nil, nil
				case strings.Contains(q, "FROM pg_proc"):
					return []string{"n", "k", "ia", "def", "deps"}, nil, nil
				case strings.Contains(q, "FROM pg_constraint"):
					return []string{"p", "ct", "n", "d", "c"}, nil, nil
				case strings.Contains(q, "FROM pg_trigger"):
					return []string{"n", "d", "e"}, [][]driver.Value{
						{"trg_same", "CREATE TRIGGER trg_same AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION fa()", "O"},
						{"trg_missing", "CREATE TRIGGER trg_missing AFTER UPDATE ON public.orders FOR EACH ROW EXECUTE FUNCTION fb()", "D"},
					}, nil
				default:
					return nil, nil, errors.New("unexpected src query: " + q)
				}
			},
		})
		dstDB := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "c.relkind = 'S'"):
					return []string{"s", "r"}, nil, nil
				case strings.Contains(q, "SELECT EXISTS (SELECT 1 FROM pg_namespace"):
					return []string{"ex"}, [][]driver.Value{{true}}, nil
				case strings.Contains(q, "FROM pg_proc") && strings.Contains(q, "oidvectortypes"):
					return []string{"k", "n", "a", "d"}, nil, nil
				case strings.Contains(q, "FROM pg_type"):
					// 目标库已有完全一致的 mood，没有 fresh_enum
					return []string{"name", "typtype", "labels"}, [][]driver.Value{
						{"mood", "e", "'sad', 'ok', 'happy'"},
					}, nil
				case strings.Contains(q, "FROM pg_constraint"):
					return []string{"p", "ct", "n", "d", "c"}, nil, nil
				case strings.Contains(q, "to_regclass"):
					return []string{"ex"}, [][]driver.Value{{true}}, nil
				case strings.Contains(q, "FROM pg_trigger"):
					return []string{"n", "d", "e"}, [][]driver.Value{
						{"trg_same", "CREATE TRIGGER trg_same AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION fa()", "O"},
					}, nil
				default:
					return nil, nil, errors.New("unexpected dst query: " + q)
				}
			},
		})
		srcTx, _ := srcDB.BeginTx(t.Context(), nil)
		dstTx, _ := dstDB.BeginTx(t.Context(), nil)
		defer srcTx.Rollback()
		defer dstTx.Rollback()
		plan := &MigrationPlan{
			checks: []migrationTableCheck{
				{
					MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Schema: "public", Name: "orders"}, Create: false, Skip: true},
					source:             &TableInfo{Schema: "public", Name: "orders", Type: "table"},
					target:             &TableInfo{Schema: "public", Name: "orders", Type: "table"},
				},
			},
		}
		def, err := pgMigrationSchema(t.Context(), srcTx, dstTx, "src", MigrationOptions{TargetDB: "dst", Whole: true, IfExists: "skip"}, plan)
		if err != nil {
			t.Fatalf("pgMigrationSchema failed: %v", err)
		}
		if strings.Contains(def.before, `CREATE TYPE "public"."mood"`) {
			t.Fatalf("已存在且完全一致的 ENUM mood 应跳过重建：\n%s", def.before)
		}
		if !strings.Contains(def.before, `CREATE TYPE "public"."fresh_enum" AS ENUM ('a', 'b');`) {
			t.Fatalf("缺失的 ENUM fresh_enum 应正常创建：\n%s", def.before)
		}
		if strings.Contains(def.after, "trg_same") {
			t.Fatalf("已存在且一致的触发器 trg_same 应跳过重建：\n%s", def.after)
		}
		if !strings.Contains(def.after, "trg_missing") || !strings.Contains(def.after, `DISABLE TRIGGER "trg_missing"`) {
			t.Fatalf("缺失的触发器 trg_missing 及其 DISABLE 状态应补建：\n%s", def.after)
		}
	})
}

// ============================================================================
// B045: PostgreSQL Migrate 递减 / MINVALUE > 1 IDENTITY 序列参数与合并 ALTER SEQUENCE
// ============================================================================

func TestB045_PGMigrate_IdentityDescendingAndMinValueGT1(t *testing.T) {
	srcDB := openW1MockDB(t, &w1MockHandler{
		query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
			switch {
			case strings.Contains(q, "FROM pg_attrdef"):
				return []string{"o", "t", "s", "n", "owned"}, nil, nil
			case strings.Contains(q, "FROM pg_sequence"):
				return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, [][]driver.Value{
					{"dec_ids_id_seq", "integer", "-10", "-2147483648", "-1", "-1", "1", false, "i", "public", "dec_ids", "id"},
					{"min_ids_id_seq", "integer", "5", "2", "9", "3", "1", true, "i", "public", "min_ids", "id"},
				}, nil
			case strings.Contains(q, "FROM pg_constraint"):
				return []string{"p", "ct", "n", "d", "c"}, nil, nil
			case strings.Contains(q, "last_value::text"):
				if strings.Contains(q, "dec_ids") {
					return []string{"last", "called"}, [][]driver.Value{{"-10", true}}, nil
				}
				return []string{"last", "called"}, [][]driver.Value{{"5", true}}, nil
			default:
				return nil, nil, errors.New("unexpected src query: " + q)
			}
		},
	})
	var dstExecs []string
	dstDB := openW1MockDB(t, &w1MockHandler{
		exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
			dstExecs = append(dstExecs, q)
			return nil
		},
		query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
			switch {
			case strings.Contains(q, "pg_get_serial_sequence"):
				return []string{"reg"}, [][]driver.Value{{"public.dec_ids_id_seq"}}, nil
			case strings.Contains(q, "c.relkind = 'S'"):
				return []string{"s", "r"}, nil, nil
			case strings.Contains(q, "pg_namespace"):
				return []string{"ex"}, [][]driver.Value{{true}}, nil
			default:
				return nil, nil, errors.New("unexpected dst query: " + q)
			}
		},
	})
	srcTx, _ := srcDB.BeginTx(t.Context(), nil)
	dstTx, _ := dstDB.BeginTx(t.Context(), nil)
	defer srcTx.Rollback()
	defer dstTx.Rollback()

	plan := &MigrationPlan{
		checks: []migrationTableCheck{
			{
				MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Schema: "public", Name: "dec_ids"}, Create: true},
				source: &TableInfo{
					Schema:  "public",
					Name:    "dec_ids",
					Columns: []ColumnInfo{{Name: "id", Type: "integer", Auto: true}},
				},
			},
			{
				MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Schema: "public", Name: "min_ids"}, Create: true},
				source: &TableInfo{
					Schema:  "public",
					Name:    "min_ids",
					Columns: []ColumnInfo{{Name: "id", Type: "integer", Auto: true, Extra: "GENERATED ALWAYS AS IDENTITY"}},
				},
			},
		},
	}
	def, err := pgMigrationSchema(t.Context(), srcTx, dstTx, "srcdb", MigrationOptions{TargetDB: "dstdb", Whole: false}, plan)
	if err != nil {
		t.Fatalf("pgMigrationSchema failed: %v", err)
	}
	if !strings.Contains(def.before, "GENERATED BY DEFAULT AS IDENTITY (INCREMENT BY -1 MINVALUE -2147483648 MAXVALUE -1 START WITH -10 CACHE 1 NO CYCLE)") {
		t.Fatalf("递减 IDENTITY 建表 DDL 缺少序列参数：\n%s", def.before)
	}
	if !strings.Contains(def.before, "GENERATED ALWAYS AS IDENTITY (INCREMENT BY 3 MINVALUE 2 MAXVALUE 9 START WITH 5 CACHE 1 CYCLE)") {
		t.Fatalf("MINVALUE>1 IDENTITY 建表 DDL 缺少序列参数：\n%s", def.before)
	}

	// 验证 created=true 与 created=false 下都将 options() 与 RESTART / RESTART WITH 合并为单条 ALTER SEQUENCE
	if err := restorePGMigrationSequences(t.Context(), srcTx, dstTx, def.sequences[:1], def.existingSeqs, plan, MigrationOptions{}); err != nil {
		t.Fatalf("restorePGMigrationSequences(created=true) failed: %v", err)
	}
	wantCreated := `ALTER SEQUENCE public.dec_ids_id_seq INCREMENT BY -1 MINVALUE -2147483648 MAXVALUE -1 START WITH -10 CACHE 1 NO CYCLE RESTART`
	if len(dstExecs) < 1 || dstExecs[0] != wantCreated {
		t.Fatalf("created=true 应合并为单条 ALTER SEQUENCE ... RESTART，实际：%v", dstExecs)
	}

	dstExecs = nil
	plan.checks[0].Create = false
	if err := restorePGMigrationSequences(t.Context(), srcTx, dstTx, def.sequences[:1], def.existingSeqs, plan, MigrationOptions{}); err != nil {
		t.Fatalf("restorePGMigrationSequences(created=false) failed: %v", err)
	}
	wantRetry := `ALTER SEQUENCE public.dec_ids_id_seq INCREMENT BY -1 MINVALUE -2147483648 MAXVALUE -1 START WITH -10 CACHE 1 NO CYCLE RESTART WITH -11`
	if len(dstExecs) != 1 || dstExecs[0] != wantRetry {
		t.Fatalf("created=false 应合并为单条 ALTER SEQUENCE ... RESTART WITH -11，实际：%v", dstExecs)
	}
}

// ============================================================================
// B046: PG 指定表迁移独立序列与跨模式序列 + 部分 Dump 跨模式 OWNED BY 序列建模式
// ============================================================================

func TestB046_PGSelectiveMigrateAndDump_StandaloneAndCrossSchemaSeqs(t *testing.T) {
	t.Run("selective pgMigrationSchema creates missing standalone and cross-schema sequences and schemas", func(t *testing.T) {
		srcDB := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, args []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "FROM pg_attrdef"):
					return []string{"o", "t", "s", "n", "owned"}, [][]driver.Value{
						{"public", "labels", "public", "shared_seq", false},
						{"public", "labels", "public", "existing_seq", false},
						{"public", "labels", "counters", "cross_seq", false},
						{"public", "labels", "counters", "owned_seq", true},
					}, nil
				case strings.Contains(q, "FROM pg_sequence"):
					schema := args[0].Value.(string)
					if schema == "public" {
						return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, [][]driver.Value{
							{"shared_seq", "bigint", "100", "1", "9223372036854775807", "1", "1", false, "", "", "", ""},
							{"existing_seq", "bigint", "1", "1", "9223372036854775807", "1", "1", false, "", "", "", ""},
						}, nil
					}
					return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, [][]driver.Value{
						{"cross_seq", "bigint", "50", "1", "9223372036854775807", "1", "1", false, "", "", "", ""},
						{"owned_seq", "bigint", "1", "1", "9223372036854775807", "1", "1", false, "a", "public", "labels", "ord_id"},
					}, nil
				case strings.Contains(q, "FROM pg_constraint"):
					return []string{"p", "ct", "n", "d", "c"}, nil, nil
				case strings.Contains(q, "last_value::text"):
					return []string{"last", "called"}, [][]driver.Value{{"105", true}}, nil
				default:
					return nil, nil, errors.New("unexpected src query: " + q)
				}
			},
		})
		var dstExecs []string
		dstDB := openW1MockDB(t, &w1MockHandler{
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				dstExecs = append(dstExecs, q)
				return nil
			},
			query: func(_ context.Context, q string, args []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "c.relkind = 'S'"):
					if args[0].Value.(string) == "public" {
						return []string{"s", "r"}, [][]driver.Value{{"public", "existing_seq"}}, nil
					}
					return []string{"s", "r"}, nil, nil
				case strings.Contains(q, "pg_namespace"):
					return []string{"ex"}, [][]driver.Value{{args[0].Value.(string) == "public"}}, nil
				default:
					return nil, nil, errors.New("unexpected dst query: " + q)
				}
			},
		})
		srcTx, _ := srcDB.BeginTx(t.Context(), nil)
		dstTx, _ := dstDB.BeginTx(t.Context(), nil)
		defer srcTx.Rollback()
		defer dstTx.Rollback()

		plan := &MigrationPlan{
			checks: []migrationTableCheck{
				{
					MigrationTablePlan: MigrationTablePlan{MigrationTable: MigrationTable{Schema: "public", Name: "labels"}, Create: true},
					source: &TableInfo{
						Schema:  "public",
						Name:    "labels",
						Columns: []ColumnInfo{{Name: "id", Type: "integer"}, {Name: "ord_id", Type: "integer"}},
					},
				},
			},
		}
		def, err := pgMigrationSchema(t.Context(), srcTx, dstTx, "srcdb", MigrationOptions{TargetDB: "dstdb", Whole: false}, plan)
		if err != nil {
			t.Fatalf("pgMigrationSchema failed: %v", err)
		}
		for _, want := range []string{
			`CREATE SCHEMA IF NOT EXISTS "counters";`,
			`CREATE SEQUENCE "public"."shared_seq"`,
			`CREATE SEQUENCE "counters"."cross_seq"`,
			`CREATE SEQUENCE "counters"."owned_seq"`,
		} {
			if !strings.Contains(def.before, want) {
				t.Fatalf("指定表迁移建表脚本缺少 %q：\n%s", want, def.before)
			}
		}
		if strings.Contains(def.before, `"existing_seq"`) {
			t.Fatalf("目标已有的独立序列不应重复创建：\n%s", def.before)
		}
		schemaPos := strings.Index(def.before, `CREATE SCHEMA IF NOT EXISTS "counters";`)
		seqPos := strings.Index(def.before, `CREATE SEQUENCE "counters"."cross_seq"`)
		if schemaPos < 0 || seqPos < 0 || schemaPos >= seqPos {
			t.Fatalf("CREATE SCHEMA 必须先于跨模式序列创建：\n%s", def.before)
		}

		// restorePGMigrationSequences 在 Whole=false 下应初始化新建独立序列，但不动已有独立序列
		var standalone []pgSeq
		for _, s := range def.sequences {
			if s.dep == "" {
				standalone = append(standalone, s)
			}
		}
		if err := restorePGMigrationSequences(t.Context(), srcTx, dstTx, standalone, def.existingSeqs, plan, MigrationOptions{Whole: false}); err != nil {
			t.Fatalf("restorePGMigrationSequences failed: %v", err)
		}
		joined := strings.Join(dstExecs, "\n")
		if !strings.Contains(joined, `"public"."shared_seq"`) || !strings.Contains(joined, `"counters"."cross_seq"`) {
			t.Fatalf("应初始化新建独立序列：%v", dstExecs)
		}
		if strings.Contains(joined, `"public"."existing_seq"`) {
			t.Fatalf("不应回拨已有独立序列：%v", dstExecs)
		}
	})

	t.Run("partial dump emits CREATE SCHEMA before cross-schema OWNED BY sequence", func(t *testing.T) {
		db := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, args []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "t.typtype = 'e'"):
					return []string{"s", "n", "l"}, nil, nil
				case strings.Contains(q, "t.typtype='d'"):
					return []string{"s", "n", "d", "sup"}, nil, nil
				case strings.Contains(q, "FROM pg_attrdef"):
					return []string{"o", "t", "s", "n", "owned"}, [][]driver.Value{
						{"public", "orders", "counters", "ord_seq", true},
					}, nil
				case strings.Contains(q, "FROM pg_sequence"):
					if args[0].Value.(string) == "counters" {
						return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, [][]driver.Value{
							{"ord_seq", "bigint", "1", "1", "9223372036854775807", "1", "1", false, "a", "public", "orders", "id"},
						}, nil
					}
					return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, nil, nil
				case strings.Contains(q, "last_value::text"):
					return []string{"last", "called"}, [][]driver.Value{{"7", true}}, nil
				case strings.Contains(q, "FROM pg_trigger"):
					return []string{"n", "d", "e"}, nil, nil
				default:
					return nil, nil, errors.New("unexpected dump query: " + q)
				}
			},
		})
		tx, _ := db.BeginTx(t.Context(), nil)
		defer tx.Rollback()
		var buf bytes.Buffer
		d := &dumper{ctx: t.Context(), tx: tx, w: &buf, kind: Postgres, db: "app", whole: false}
		tables := []*TableInfo{{Schema: "public", Name: "orders", Type: "table", Columns: []ColumnInfo{{Name: "id", Type: "integer"}}}}
		if err := d.pg(tables, nil, false, ""); err != nil {
			t.Fatalf("partial dump failed: %v", err)
		}
		out := buf.String()
		schemaPos := strings.Index(out, `CREATE SCHEMA IF NOT EXISTS "counters";`)
		seqPos := strings.Index(out, `CREATE SEQUENCE IF NOT EXISTS "counters"."ord_seq"`)
		if schemaPos < 0 || seqPos < 0 || schemaPos >= seqPos {
			t.Fatalf("跨模式 OWNED BY 序列前缺少 CREATE SCHEMA：\n%s", out)
		}
	})
}

// ============================================================================
// B047: orderTables 排除 Skip 表的自引用与循环外键
// ============================================================================

func TestB047_OrderTables_SkipsSelfRefAndCyclicSkippedTables(t *testing.T) {
	emp := MigrationTable{Schema: "public", Name: "employees"}
	ord := MigrationTable{Schema: "public", Name: "orders"}
	a := MigrationTable{Schema: "public", Name: "a"}
	b := MigrationTable{Schema: "public", Name: "b"}
	c := MigrationTable{Schema: "public", Name: "c"}

	existing := map[MigrationTable]Table{
		emp: {Schema: "public", Name: "employees", Type: "table"},
		a:   {Schema: "public", Name: "a", Type: "table"},
		b:   {Schema: "public", Name: "b", Type: "table"},
		c:   {Schema: "public", Name: "c", Type: "table"},
	}

	// 1. 跳过自引用非空表 + 迁新表 -> 应通过
	p1 := &MigrationPlan{
		checks: []migrationTableCheck{
			{
				MigrationTablePlan: MigrationTablePlan{MigrationTable: emp, Create: false, Skip: true},
				depends:            []MigrationTable{emp},
				existingDepends:    []MigrationTable{emp},
			},
			{
				MigrationTablePlan: MigrationTablePlan{MigrationTable: ord, Create: true},
				depends:            []MigrationTable{emp},
			},
		},
	}
	if err := p1.orderTables(existing); err != nil {
		t.Fatalf("已跳过自引用非空表不应阻断续迁：%v", err)
	}

	// 2. 跳过互引用循环非空表 a <-> b + 迁依赖 a 的空表 c -> 应通过
	p2 := &MigrationPlan{
		checks: []migrationTableCheck{
			{
				MigrationTablePlan: MigrationTablePlan{MigrationTable: a, Create: false, Skip: true},
				depends:            []MigrationTable{b},
				existingDepends:    []MigrationTable{b},
			},
			{
				MigrationTablePlan: MigrationTablePlan{MigrationTable: b, Create: false, Skip: true},
				depends:            []MigrationTable{a},
				existingDepends:    []MigrationTable{a},
			},
			{
				MigrationTablePlan: MigrationTablePlan{MigrationTable: c, Create: false, Skip: false},
				depends:            []MigrationTable{a},
				existingDepends:    []MigrationTable{a},
			},
		},
	}
	if err := p2.orderTables(existing); err != nil {
		t.Fatalf("已跳过循环外键非空表不应阻断依赖其的空表迁移：%v", err)
	}

	// 3. 未跳过的已有自引用空表 -> 仍须报错
	p3 := &MigrationPlan{
		checks: []migrationTableCheck{
			{
				MigrationTablePlan: MigrationTablePlan{MigrationTable: emp, Create: false, Skip: false},
				depends:            []MigrationTable{emp},
				existingDepends:    []MigrationTable{emp},
			},
		},
	}
	if err := p3.orderTables(existing); err == nil || !strings.Contains(err.Error(), "循环外键") {
		t.Fatalf("未跳过的自引用空表仍须报错，实际 err=%v", err)
	}
}

// ============================================================================
// B048: PostgreSQL Dump 在快照事务内先加 ACCESS SHARE 锁再读元数据与漂移校验
// ============================================================================

func TestB048_PGDump_LocksAndReadsMetadataInsideSnapshotTx(t *testing.T) {
	t.Run("locks before reading pgTable metadata inside REPEATABLE READ tx", func(t *testing.T) {
		var mu sync.Mutex
		locked := false
		metaOutsideTx := false
		metaBeforeLock := false
		var events []string

		db := openW1MockDB(t, &w1MockHandler{
			exec: func(_ context.Context, q string, _ []driver.NamedValue, txActive bool) error {
				mu.Lock()
				defer mu.Unlock()
				if strings.HasPrefix(q, "LOCK TABLE ") && strings.Contains(q, "IN ACCESS SHARE MODE") {
					if !txActive {
						t.Errorf("LOCK TABLE 必须在快照事务内执行：%s", q)
					}
					locked = true
					events = append(events, q)
				}
				return nil
			},
			query: func(_ context.Context, q string, _ []driver.NamedValue, txActive bool) ([]string, [][]driver.Value, error) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.Contains(q, "pg_total_relation_size"):
					// 外层 cl.Tables
					return []string{"s", "n", "k", "r", "sz", "cm", "en", "ai", "dl", "il", "cr", "up", "cl", "ow"}, [][]driver.Value{
						{"public", "orders", "r", int64(2), int64(8192), "", "", nil, nil, nil, "", "", "", ""},
					}, nil
				case strings.Contains(q, "SELECT n.nspname, c.relname") && strings.Contains(q, "c.relispartition"):
					// 快照内表清单漂移检查
					if !txActive || !locked {
						t.Errorf("表清单漂移检查必须在事务加锁后执行")
					}
					events = append(events, "drift_check")
					return []string{"s", "n"}, [][]driver.Value{{"public", "orders"}}, nil
				case strings.Contains(q, "pg_get_viewdef"):
					if !txActive {
						metaOutsideTx = true
					}
					if !locked {
						metaBeforeLock = true
					}
					events = append(events, "pgTableTx.meta")
					return []string{"k", "u", "up", "cm", "vd", "ro", "no"}, [][]driver.Value{{"r", false, false, "", "", "", false}}, nil
				case strings.Contains(q, "t.typtype='d'"):
					return []string{"s", "n", "d", "sup"}, nil, nil
				case strings.Contains(q, "t.typtype = 'e'"):
					return []string{"s", "n", "l"}, nil, nil
				case strings.Contains(q, "FROM pg_attribute") && strings.Contains(q, "format_type"):
					if !txActive {
						metaOutsideTx = true
					}
					if !locked {
						metaBeforeLock = true
					}
					// 模拟在 LOCK TABLE 前已提交的并发 ALTER TABLE ADD COLUMN note text
					return []string{"n", "t", "nul", "def", "cm", "id", "gen", "col"}, [][]driver.Value{
						{"id", "integer", false, nil, "", "", "", nil},
						{"note", "text", true, nil, "", "", "", nil},
					}, nil
				case strings.Contains(q, "FROM pg_index"):
					return []string{"n", "u", "p", "m", "d", "cols", "ex", "con"}, [][]driver.Value{
						{"orders_pkey", true, true, "btree", "", "id", false, "orders_pkey"},
					}, nil
				case strings.Contains(q, "FROM pg_constraint"):
					return []string{"n", "t", "d"}, [][]driver.Value{{"orders_pkey", "p", "PRIMARY KEY (id)"}}, nil
				case strings.Contains(q, "c.relkind = 'r' AND NOT c.relrowsecurity"):
					return []string{"ord"}, [][]driver.Value{{true}}, nil
				case strings.Contains(q, "SELECT nspname FROM pg_namespace"):
					return []string{"n"}, [][]driver.Value{{"public"}}, nil
				case strings.Contains(q, "FROM pg_proc"):
					return []string{"n", "k", "ia", "def", "deps"}, nil, nil
				case strings.Contains(q, "FROM pg_sequence"):
					return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, nil, nil
				case strings.Contains(q, `SELECT "id", "note" FROM "public"."orders"`):
					return []string{"id", "note"}, [][]driver.Value{{int64(2), "important"}}, nil
				case strings.Contains(q, "FROM pg_trigger"):
					return []string{"n", "d", "e"}, nil, nil
				case strings.Contains(q, "pg_backend_pid"):
					return []string{"pid"}, [][]driver.Value{{int64(1234)}}, nil
				default:
					return nil, nil, errors.New("unexpected query: " + q)
				}
			},
		})
		cl := newW1MockClient(Postgres, "app", db)
		outPath := filepath.Join(t.TempDir(), "dump.sql")
		if _, err := cl.Dump(t.Context(), "app", DumpOptions{Out: outPath, Data: true, Backup: true}, nil); err != nil {
			t.Fatalf("PG Dump failed: %v", err)
		}
		if metaOutsideTx || metaBeforeLock {
			t.Fatalf("pgTable 元数据必须在快照事务内且在 LOCK TABLE 后读取：outsideTx=%v beforeLock=%v events=%v", metaOutsideTx, metaBeforeLock, events)
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		content := string(raw)
		if !strings.Contains(content, `"note" text`) || !strings.Contains(content, `INSERT INTO "public"."orders" ("id", "note")`) || !strings.Contains(content, `'important'`) {
			t.Fatalf("同一快照内的新列定义与数据必须一致导出：\n%s", content)
		}
	})

	t.Run("detects concurrent table creation drift during whole dump and leaves no file", func(t *testing.T) {
		db := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "pg_total_relation_size"):
					return []string{"s", "n", "k", "r", "sz", "cm", "en", "ai", "dl", "il", "cr", "up", "cl", "ow"}, [][]driver.Value{
						{"public", "orders", "r", int64(1), int64(8192), "", "", nil, nil, nil, "", "", "", ""},
					}, nil
				case strings.Contains(q, "SELECT n.nspname, c.relname") && strings.Contains(q, "c.relispartition"):
					// 模拟并发新建了表 audit_log
					return []string{"s", "n"}, [][]driver.Value{
						{"public", "audit_log"},
						{"public", "orders"},
					}, nil
				case strings.Contains(q, "pg_backend_pid"):
					return []string{"pid"}, [][]driver.Value{{int64(1234)}}, nil
				default:
					return nil, nil, errors.New("unexpected query: " + q)
				}
			},
		})
		cl := newW1MockClient(Postgres, "app", db)
		outPath := filepath.Join(t.TempDir(), "drift.sql")
		_, err := cl.Dump(t.Context(), "app", DumpOptions{Out: outPath, Data: true, Backup: true}, nil)
		if err == nil || !strings.Contains(err.Error(), "发生变化") {
			t.Fatalf("并发建表漂移必须报错中止，实际 err=%v", err)
		}
		if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
			t.Fatalf("漂移中止时不应生成残缺文件：%v", statErr)
		}
	})
}

// ============================================================================
// B049: ImportSQL PG Continue 模式不将失败事务中的 COMMIT 误计为成功提交
// ============================================================================

func TestB049_ImportSQL_PGContinueMode_RolledBackCommitCountsAsFailure(t *testing.T) {
	runPGImport := func(script string) (*ImportResult, error) {
		var mu sync.Mutex
		txState := byte('I')
		db := openW1MockDB(t, &w1MockHandler{
			onPgStatus: func() byte {
				mu.Lock()
				defer mu.Unlock()
				return txState
			},
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				mu.Lock()
				defer mu.Unlock()
				if strings.Contains(q, "pg_backend_pid") {
					return []string{"pid"}, [][]driver.Value{{int64(99)}}, nil
				}
				if strings.Contains(q, "1/0") {
					if txState == 'T' {
						txState = 'E'
					}
					return nil, nil, errors.New("ERROR: division by zero (SQLSTATE 22012)")
				}
				return []string{"v"}, [][]driver.Value{{int64(1)}}, nil
			},
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				mu.Lock()
				defer mu.Unlock()
				fw := FirstWord(Postgres, q)
				switch fw {
				case "BEGIN":
					txState = 'T'
				case "COMMIT", "END", "ROLLBACK":
					txState = 'I'
				default:
					if txState == 'E' {
						return errors.New("current transaction is aborted")
					}
				}
				return nil
			},
		})
		cl := newW1MockClient(Postgres, "app", db)
		p := writeRestoreScript(t, script)
		return cl.ImportSQL(t.Context(), "app", ImportSQLOptions{File: p, Continue: true}, nil)
	}

	// 场景 1：仅含失败事务 BEGIN; INSERT; SELECT 1/0; COMMIT;
	res1, err1 := runPGImport("BEGIN; INSERT INTO items VALUES (1); SELECT 1/0; COMMIT;")
	if err1 != nil {
		t.Fatalf("Continue 模式不应返回致命流错误：%v", err1)
	}
	if res1.Stmts != 4 || res1.Failed != 2 || len(res1.Errors) != 2 {
		t.Fatalf("失败事务内的 COMMIT 必须计为失败：%+v", res1)
	}
	if res1.LastSuccessfulStatement != 0 || res1.LastSuccessfulOffset != 0 {
		t.Fatalf("事务已回滚，LastSuccessfulStatement/Offset 应为 0，实际：%d / %d", res1.LastSuccessfulStatement, res1.LastSuccessfulOffset)
	}
	if !strings.Contains(res1.Errors[1].Error, "回滚") {
		t.Fatalf("COMMIT 失败文案应明确提示已回滚：%+v", res1.Errors[1])
	}

	// 场景 2：前置已提交语句 + 失败事务 -> LastSuccessfulStatement 必须回退至前置已提交语句 #1
	firstStmt := "INSERT INTO items VALUES (0);"
	res2, err2 := runPGImport(firstStmt + " BEGIN; INSERT INTO items VALUES (1); SELECT 1/0; COMMIT;")
	if err2 != nil {
		t.Fatalf("unexpected err: %v", err2)
	}
	if res2.Stmts != 5 || res2.Failed != 2 || res2.LastSuccessfulStatement != 1 || res2.LastSuccessfulOffset != int64(len(firstStmt)) {
		t.Fatalf("LastSuccessfulStatement/Offset 应回退到已提交语句 #1：%+v", res2)
	}

	// 场景 3：失败事务回滚后紧跟新自动提交语句 -> 后续语句正常成功并推进位置
	res3, err3 := runPGImport("BEGIN; INSERT INTO items VALUES (1); SELECT 1/0; COMMIT; INSERT INTO items VALUES (2);")
	if err3 != nil {
		t.Fatalf("unexpected err: %v", err3)
	}
	if res3.Stmts != 5 || res3.Failed != 2 || res3.LastSuccessfulStatement != 5 {
		t.Fatalf("后续自动提交语句应正常计为成功：%+v", res3)
	}
}

// ============================================================================
// B054: PostgreSQL 指定表 Dump 包含所选表使用的 ENUM（含数组及跨模式）
// ============================================================================

func TestB054_PGSelectiveDump_IncludesUsedEnumsAndCrossSchema(t *testing.T) {
	var enumQuery string
	db := openW1MockDB(t, &w1MockHandler{
		query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
			switch {
			case strings.Contains(q, "t.typtype = 'e'"):
				enumQuery = q
				return []string{"s", "n", "l"}, [][]driver.Value{
					{"public", "mood", "'sad', 'ok', 'happy'"},
					{"types", "status", "'open', 'closed'"},
				}, nil
			case strings.Contains(q, "t.typtype='d'"):
				return []string{"s", "n", "d", "sup"}, nil, nil
			case strings.Contains(q, "FROM pg_attrdef"):
				return []string{"o", "t", "s", "n", "owned"}, nil, nil
			case strings.Contains(q, "FROM pg_sequence"):
				return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, nil, nil
			case strings.Contains(q, "FROM pg_trigger"):
				return []string{"n", "d", "e"}, nil, nil
			default:
				return nil, nil, errors.New("unexpected query: " + q)
			}
		},
	})
	tx, _ := db.BeginTx(t.Context(), nil)
	defer tx.Rollback()
	var buf bytes.Buffer
	d := &dumper{ctx: t.Context(), tx: tx, w: &buf, kind: Postgres, db: "app", whole: false}
	tables := []*TableInfo{{
		Schema:  "public",
		Name:    "t",
		Type:    "table",
		Columns: []ColumnInfo{{Name: "id", Type: "integer"}, {Name: "m", Type: "mood"}, {Name: "st", Type: "types.status[]"}},
	}}
	if err := d.pg(tables, nil, false, ""); err != nil {
		t.Fatalf("selective dump failed: %v", err)
	}
	if !strings.Contains(enumQuery, "col.typelem") || !strings.Contains(enumQuery, `'"public"."t"'::regclass`) {
		t.Fatalf("指定表枚举查询应包含所选表列及数组元素 col.typelem：%s", enumQuery)
	}
	out := buf.String()
	schemaPos := strings.Index(out, `CREATE SCHEMA IF NOT EXISTS "types";`)
	enum1Pos := strings.Index(out, `CREATE TYPE "public"."mood" AS ENUM ('sad', 'ok', 'happy')`)
	enum2Pos := strings.Index(out, `CREATE TYPE "types"."status" AS ENUM ('open', 'closed')`)
	tablePos := strings.Index(out, `CREATE TABLE "public"."t"`)
	if schemaPos < 0 || enum1Pos < 0 || enum2Pos < 0 || tablePos < 0 {
		t.Fatalf("指定表 Dump 缺少跨模式建模式或枚举定义：\n%s", out)
	}
	if schemaPos >= enum2Pos || enum1Pos >= tablePos || enum2Pos >= tablePos {
		t.Fatalf("枚举及其模式必须在建表前输出：\n%s", out)
	}
}

// ============================================================================
// B055: dbx.Migrate 推迟创建目标库至 PlanMigration 预检通过之后
// ============================================================================

func TestB055_Migrate_DefersCreateTargetDBUntilPlanSucceeds(t *testing.T) {
	t.Run("does not create target DB when DataOnly fails preflight", func(t *testing.T) {
		createdDB := false
		srcDB := openW1MockDB(t, &w1MockHandler{})
		dstDB := openW1MockDB(t, &w1MockHandler{
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				if strings.Contains(strings.ToUpper(q), "CREATE DATABASE") {
					createdDB = true
				}
				return nil
			},
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				if strings.Contains(q, "pg_database") {
					return []string{"datname"}, [][]driver.Value{{"postgres"}}, nil
				}
				return nil, nil, errors.New("unexpected dst query: " + q)
			},
		})
		srcCl := newW1MockClient(Postgres, "srcdb", srcDB)
		dstCl := newW1MockClient(Postgres, "", dstDB)
		_, err := srcCl.Migrate(t.Context(), "srcdb", dstCl, MigrationOptions{
			TargetDB:       "new_db",
			CreateTargetDB: true,
			DataOnly:       true,
			Tables:         []MigrationTable{{Schema: "public", Name: "orders"}},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "仅迁数据需要预先建库和建表") {
			t.Fatalf("应返回预检失败错误，实际 err=%v", err)
		}
		if createdDB {
			t.Fatal("PlanMigration 预检失败时不得执行 CREATE DATABASE 残留空库")
		}
	})

	t.Run("does not create target DB when source table fails checkMigrationTable", func(t *testing.T) {
		createdDB := false
		srcDB := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "information_schema.TABLES") && strings.Contains(q, "TABLE_ROWS"):
					return []string{"s", "n", "t", "r", "sz", "cm", "en", "ai", "dl", "il", "cr", "up", "cl", "ow"}, [][]driver.Value{
						{"", "geo", "BASE TABLE", int64(1), int64(1024), "", "InnoDB", nil, nil, nil, "", "", "", ""},
					}, nil
				case strings.Contains(q, "information_schema.TABLES"):
					return []string{"t", "c", "e", "col"}, [][]driver.Value{{"BASE TABLE", "", "InnoDB", "utf8mb4_general_ci"}}, nil
				case strings.Contains(q, "information_schema.COLUMNS"):
					return []string{"n", "ct", "dt", "nul", "def", "ex", "k", "cm", "col"}, [][]driver.Value{
						{"loc", "geometry", "geometry", "NO", nil, "", "", "", ""},
					}, nil
				case strings.Contains(q, "information_schema.STATISTICS"):
					return []string{"in", "nu", "cn", "sp", "it"}, nil, nil
				case strings.Contains(q, "SHOW CREATE TABLE"):
					return []string{"Table", "Create Table"}, [][]driver.Value{{"geo", "CREATE TABLE `geo` (`loc` geometry NOT NULL) ENGINE=InnoDB"}}, nil
				case strings.Contains(q, "information_schema.TRIGGERS"):
					return []string{"n", "e", "t", "s"}, nil, nil
				default:
					return nil, nil, errors.New("unexpected src query: " + q)
				}
			},
		})
		dstDB := openW1MockDB(t, &w1MockHandler{
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				if strings.Contains(strings.ToUpper(q), "CREATE DATABASE") {
					createdDB = true
				}
				return nil
			},
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case q == "SHOW DATABASES":
					return []string{"Database"}, [][]driver.Value{{"existing_db"}}, nil
				case strings.Contains(q, "@@global.local_infile"):
					return []string{"l", "ro"}, [][]driver.Value{{true, false}}, nil
				default:
					return nil, nil, errors.New("unexpected dst query: " + q)
				}
			},
		})
		srcCl := newW1MockClient(MySQL, "srcdb", srcDB)
		dstCl := newW1MockClient(MySQL, "", dstDB)
		_, err := srcCl.Migrate(t.Context(), "srcdb", dstCl, MigrationOptions{
			TargetDB:       "new_mysql_db",
			CreateTargetDB: true,
			Whole:          true,
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "不支持的迁移类型") {
			t.Fatalf("不支持的列类型应使预检失败，实际 err=%v", err)
		}
		if createdDB {
			t.Fatal("源表校验失败时不得创建目标空库")
		}
	})
}

// ============================================================================
// B056: PostgreSQL viewOrder 识别视图经函数间接依赖另一视图的拓扑顺序
// ============================================================================

func TestB056_PGViewOrder_IndirectDependencyViaFunction(t *testing.T) {
	aView := &TableInfo{Schema: "public", Name: "a_view", Type: "view", DDL: `CREATE VIEW "public"."a_view" AS SELECT * FROM public.get_z()`}
	zView := &TableInfo{Schema: "public", Name: "z_view", Type: "view", DDL: `CREATE VIEW "public"."z_view" AS SELECT id FROM public.items`}

	t.Run("pgViewOrder orders z_view before a_view via pg_depend edges", func(t *testing.T) {
		var depSQL string
		db := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				depSQL = q
				return []string{"vs", "vn", "ds", "dn"}, [][]driver.Value{
					{"public", "a_view", "public", "z_view"},
				}, nil
			},
		})
		ordered, err := pgViewOrder(t.Context(), db, []*TableInfo{aView, zView})
		if err != nil {
			t.Fatalf("pgViewOrder failed: %v", err)
		}
		if !strings.Contains(depSQL, "pg_rewrite") || !strings.Contains(depSQL, "pg_proc") || !strings.Contains(depSQL, "typrelid") {
			t.Fatalf("pgViewOrder 应通过 pg_depend 追踪 pg_rewrite -> pg_proc -> pg_type -> pg_class：%s", depSQL)
		}
		if len(ordered) != 2 || ordered[0].Name != "z_view" || ordered[1].Name != "a_view" {
			t.Fatalf("z_view 必须排在 a_view 之前，实际：%v, %v", ordered[0].Name, ordered[1].Name)
		}
	})

	t.Run("PG dump and migration emit z_view -> get_z -> a_view on create and exact reverse on drop", func(t *testing.T) {
		getZDef := `CREATE OR REPLACE FUNCTION public.get_z() RETURNS SETOF public.z_view LANGUAGE sql AS 'SELECT * FROM public.z_view'`
		mockDB := func() *sql.DB {
			return openW1MockDB(t, &w1MockHandler{
				query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
					switch {
					case strings.Contains(q, "SELECT nspname FROM pg_namespace"):
						return []string{"n"}, [][]driver.Value{{"public"}}, nil
					case strings.Contains(q, "FROM pg_proc"):
						return []string{"n", "k", "ia", "def", "deps"}, [][]driver.Value{
							{"get_z", "f", "", getZDef, "public\x1fz_view"},
						}, nil
					case strings.Contains(q, "view_procs"):
						return []string{"vs", "vn", "ds", "dn"}, [][]driver.Value{
							{"public", "a_view", "public", "z_view"},
						}, nil
					case strings.Contains(q, "t.typtype = 'e'"):
						return []string{"s", "n", "l"}, nil, nil
					case strings.Contains(q, "t.typtype='d'"):
						return []string{"s", "n", "d", "sup"}, nil, nil
					case strings.Contains(q, "FROM pg_sequence"):
						return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, nil, nil
					case strings.Contains(q, "FROM pg_trigger"):
						return []string{"n", "d", "e"}, nil, nil
					case strings.Contains(q, "pg_namespace WHERE nspname"):
						return []string{"ex"}, [][]driver.Value{{true}}, nil
					case strings.Contains(q, "c.relkind = 'S'"):
						return []string{"s", "r"}, nil, nil
					default:
						return nil, nil, errors.New("unexpected query: " + q)
					}
				},
			})
		}

		// 1. 验证 Dump 的 DROP 顺序与 CREATE 顺序
		db := mockDB()
		tx, _ := db.BeginTx(t.Context(), nil)
		defer tx.Rollback()
		var buf bytes.Buffer
		d := &dumper{ctx: t.Context(), tx: tx, w: &buf, kind: Postgres, db: "app", whole: true}
		if err := d.pg(nil, []*TableInfo{aView, zView}, false, ""); err != nil {
			t.Fatalf("d.pg failed: %v", err)
		}
		dumpOut := buf.String()
		dropA := strings.Index(dumpOut, `DROP VIEW IF EXISTS "public"."a_view";`)
		dropFn := strings.Index(dumpOut, `DROP FUNCTION IF EXISTS "public"."get_z"();`)
		dropZ := strings.Index(dumpOut, `DROP VIEW IF EXISTS "public"."z_view";`)
		if !(dropA >= 0 && dropFn > dropA && dropZ > dropFn) {
			t.Fatalf("Dump 删除顺序必须为 a_view -> get_z -> z_view，实际 dropA=%d dropFn=%d dropZ=%d\n%s", dropA, dropFn, dropZ, dumpOut)
		}
		createZ := strings.Index(dumpOut, `CREATE VIEW "public"."z_view"`)
		createFn := strings.Index(dumpOut, `CREATE OR REPLACE FUNCTION public.get_z()`)
		createA := strings.Index(dumpOut, `CREATE VIEW "public"."a_view"`)
		if !(createZ >= 0 && createFn > createZ && createA > createFn) {
			t.Fatalf("Dump 创建顺序必须为 z_view -> get_z -> a_view，实际 createZ=%d createFn=%d createA=%d\n%s", createZ, createFn, createA, dumpOut)
		}

		// 2. 验证 Migrate（pgMigrationSchema）的 CREATE 顺序
		srcDB, dstDB := mockDB(), mockDB()
		srcTx, _ := srcDB.BeginTx(t.Context(), nil)
		dstTx, _ := dstDB.BeginTx(t.Context(), nil)
		defer srcTx.Rollback()
		defer dstTx.Rollback()
		plan := &MigrationPlan{views: []*TableInfo{aView, zView}}
		migDef, err := pgMigrationSchema(t.Context(), srcTx, dstTx, "app", MigrationOptions{TargetDB: "dst", Whole: true}, plan)
		if err != nil {
			t.Fatalf("pgMigrationSchema failed: %v", err)
		}
		mZ := strings.Index(migDef.after, `CREATE VIEW "public"."z_view"`)
		mFn := strings.Index(migDef.after, `CREATE FUNCTION public.get_z()`)
		mA := strings.Index(migDef.after, `CREATE VIEW "public"."a_view"`)
		if !(mZ >= 0 && mFn > mZ && mA > mFn) {
			t.Fatalf("Migrate 创建顺序必须为 z_view -> get_z -> a_view，实际 mZ=%d mFn=%d mA=%d\n%s", mZ, mFn, mA, migDef.after)
		}
	})
}

// ============================================================================
// P1_dbx_ai 回归测试：PG 物化视图/外部表 Dump 锁、MySQL 首词零分配与 CREATE TABLE 覆盖父表
// ============================================================================

func TestP1_PGDump_SkipsLockTableOnMatViewViewAndForeignTable(t *testing.T) {
	t.Run("does not LOCK TABLE on materialized views or regular views", func(t *testing.T) {
		var mu sync.Mutex
		var locked []string

		db := openW1MockDB(t, &w1MockHandler{
			exec: func(_ context.Context, q string, _ []driver.NamedValue, txActive bool) error {
				mu.Lock()
				defer mu.Unlock()
				if strings.HasPrefix(q, "LOCK TABLE ") {
					if !txActive {
						t.Errorf("LOCK TABLE 必须在事务内执行：%s", q)
					}
					if strings.Contains(q, `"mv_order_summary"`) || strings.Contains(q, `"v_orders"`) {
						return &pgconn.PgError{Code: "42809", Message: "cannot lock relation"}
					}
					locked = append(locked, q)
				}
				return nil
			},
			query: func(_ context.Context, q string, args []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.Contains(q, "pg_total_relation_size"):
					return []string{"s", "n", "k", "r", "sz", "cm", "en", "ai", "dl", "il", "cr", "up", "cl", "ow"}, [][]driver.Value{
						{"public", "orders", "r", int64(1), int64(8192), "", "", nil, nil, nil, "", "", "", ""},
						{"public", "mv_order_summary", "m", int64(1), int64(8192), "", "", nil, nil, nil, "", "", "", ""},
						{"public", "v_orders", "v", nil, nil, "", "", nil, nil, nil, "", "", "", ""},
					}, nil
				case strings.Contains(q, "SELECT n.nspname, c.relname") && strings.Contains(q, "c.relispartition"):
					return []string{"s", "n"}, [][]driver.Value{
						{"public", "mv_order_summary"},
						{"public", "orders"},
						{"public", "v_orders"},
					}, nil
				case strings.Contains(q, "pg_get_viewdef"):
					tbl := fmt.Sprint(args[1].Value)
					switch tbl {
					case "orders":
						return []string{"k", "u", "up", "cm", "vd", "ro", "no"}, [][]driver.Value{{"r", false, false, "", "", "", false}}, nil
					case "mv_order_summary":
						return []string{"k", "u", "up", "cm", "vd", "ro", "no"}, [][]driver.Value{{"m", false, false, "", "SELECT count(*) AS cnt FROM public.orders;", "", true}}, nil
					case "v_orders":
						return []string{"k", "u", "up", "cm", "vd", "ro", "no"}, [][]driver.Value{{"v", false, false, "", "SELECT id FROM public.orders;", "", true}}, nil
					}
					return nil, nil, errors.New("unexpected pgTableMeta table: " + tbl)
				case strings.Contains(q, "t.typtype='d'"):
					return []string{"s", "n", "d", "sup"}, nil, nil
				case strings.Contains(q, "t.typtype = 'e'"):
					return []string{"s", "n", "l"}, nil, nil
				case strings.Contains(q, "FROM pg_attribute") && strings.Contains(q, "format_type"):
					return []string{"n", "t", "nul", "def", "cm", "id", "gen", "col"}, [][]driver.Value{
						{"id", "integer", false, nil, "", "", "", nil},
					}, nil
				case strings.Contains(q, "FROM pg_index"):
					if len(args) > 0 && strings.Contains(fmt.Sprint(args[0].Value), "orders") && !strings.Contains(fmt.Sprint(args[0].Value), "v_orders") {
						return []string{"n", "u", "p", "m", "d", "cols", "ex", "con"}, [][]driver.Value{
							{"orders_pkey", true, true, "btree", "", "id", false, "orders_pkey"},
						}, nil
					}
					return []string{"n", "u", "p", "m", "d", "cols", "ex", "con"}, nil, nil
				case strings.Contains(q, "FROM pg_constraint"):
					if len(args) > 0 && strings.Contains(fmt.Sprint(args[0].Value), `"orders"`) {
						return []string{"n", "t", "d"}, [][]driver.Value{{"orders_pkey", "p", "PRIMARY KEY (id)"}}, nil
					}
					return []string{"n", "t", "d"}, nil, nil
				case strings.Contains(q, "c.relkind = 'r' AND NOT c.relrowsecurity"):
					return []string{"ord"}, [][]driver.Value{{true}}, nil
				case strings.Contains(q, "SELECT nspname FROM pg_namespace"):
					return []string{"n"}, [][]driver.Value{{"public"}}, nil
				case strings.Contains(q, "FROM pg_proc"):
					return []string{"n", "k", "ia", "def", "deps"}, nil, nil
				case strings.Contains(q, "view_procs"):
					return []string{"vs", "vn", "ds", "dn"}, nil, nil
				case strings.Contains(q, "FROM pg_sequence"):
					return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, nil, nil
				case strings.Contains(q, `SELECT "id" FROM "public"."orders"`):
					return []string{"id"}, [][]driver.Value{{int64(1)}}, nil
				case strings.Contains(q, "FROM pg_trigger"):
					return []string{"n", "d", "e"}, nil, nil
				case strings.Contains(q, "pg_backend_pid"):
					return []string{"pid"}, [][]driver.Value{{int64(1234)}}, nil
				default:
					return nil, nil, errors.New("unexpected query: " + q)
				}
			},
		})
		cl := newW1MockClient(Postgres, "app", db)
		outPath := filepath.Join(t.TempDir(), "matview_dump.sql")
		if _, err := cl.Dump(t.Context(), "app", DumpOptions{Out: outPath, Data: true, Backup: true}, nil); err != nil {
			t.Fatalf("包含物化视图与普通视图的 PG Dump 不应失败：%v", err)
		}
		if len(locked) != 1 || locked[0] != `LOCK TABLE "public"."orders" IN ACCESS SHARE MODE` {
			t.Fatalf("应仅对普通表执行 LOCK TABLE，实际：%v", locked)
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		content := string(raw)
		if !strings.Contains(content, `CREATE MATERIALIZED VIEW "public"."mv_order_summary"`) || !strings.Contains(content, `CREATE VIEW "public"."v_orders"`) {
			t.Fatalf("导出内容应包含物化视图与普通视图定义：\n%s", content)
		}
	})

	t.Run("does not LOCK TABLE on foreign tables and reports checkPGTable error cleanly", func(t *testing.T) {
		var lockAttempted bool
		db := openW1MockDB(t, &w1MockHandler{
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				if strings.HasPrefix(q, "LOCK TABLE ") && strings.Contains(q, `"ft_ext"`) {
					lockAttempted = true
					return &pgconn.PgError{Code: "42809", Message: "cannot lock relation \"ft_ext\""}
				}
				return nil
			},
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "pg_total_relation_size"):
					return []string{"s", "n", "k", "r", "sz", "cm", "en", "ai", "dl", "il", "cr", "up", "cl", "ow"}, [][]driver.Value{
						{"public", "ft_ext", "f", nil, nil, "", "", nil, nil, nil, "", "", "", ""},
					}, nil
				case strings.Contains(q, "SELECT n.nspname, c.relname") && strings.Contains(q, "c.relispartition"):
					return []string{"s", "n"}, [][]driver.Value{{"public", "ft_ext"}}, nil
				case strings.Contains(q, "pg_get_viewdef"):
					return []string{"k", "u", "up", "cm", "vd", "ro", "no"}, [][]driver.Value{{"f", false, false, "", "", "", true}}, nil
				case strings.Contains(q, "FROM pg_attribute") && strings.Contains(q, "format_type"):
					return []string{"n", "t", "nul", "def", "cm", "id", "gen", "col"}, [][]driver.Value{
						{"id", "integer", false, nil, "", "", "", nil},
					}, nil
				case strings.Contains(q, "FROM pg_index"):
					return []string{"n", "u", "p", "m", "d", "cols", "ex", "con"}, nil, nil
				case strings.Contains(q, "FROM pg_constraint"):
					return []string{"n", "t", "d"}, nil, nil
				case strings.Contains(q, "c.relkind = 'r' AND NOT c.relrowsecurity"):
					return []string{"ord"}, [][]driver.Value{{false}}, nil
				case strings.Contains(q, "pg_backend_pid"):
					return []string{"pid"}, [][]driver.Value{{int64(1234)}}, nil
				default:
					return nil, nil, errors.New("unexpected query: " + q)
				}
			},
		})
		cl := newW1MockClient(Postgres, "app", db)
		outPath := filepath.Join(t.TempDir(), "foreign_dump.sql")
		_, err := cl.Dump(t.Context(), "app", DumpOptions{Out: outPath, Data: true}, nil)
		if lockAttempted {
			t.Fatal("不应对外部表（relkind='f'）执行 LOCK TABLE")
		}
		if err == nil || !strings.Contains(err.Error(), "无法完整导出 ft_ext") {
			t.Fatalf("外部表应由 checkPGTable 返回明确提示，实际 err=%v", err)
		}
	})
}

func TestP1_MySQLFirstWord_ZeroAllocAndExecutableComments(t *testing.T) {
	cases := []struct {
		stmt string
		want string
	}{
		{"INSERT INTO t VALUES (1, 'a'), (2, 'b')", "INSERT"},
		{"  \n\t insert into t values (1)", "INSERT"},
		{"/*!40014 SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0 */", "SET"},
		{"/*M!100100 set foreign_key_checks=0 */", "SET"},
		{"/*T!80000 CREATE TABLE t (id INT) */", "CREATE"},
		{"/*!40000 ALTER TABLE t DISABLE KEYS */", "ALTER"},
		{"/* header */\n-- line\n# hash\n/*!40014 */ DROP TABLE t", "DROP"},
		{"/*!40014 -- note\n */ USE shop", "USE"},
		{"/*!40014 ; */ DROP TABLE t", ""},
		{"/*!40014 SET*/ FOREIGN_KEY_CHECKS=0", "SET"},
		{"LOCK TABLES `orders` WRITE", "LOCK"},
		{"UNLOCK TABLES", "UNLOCK"},
		{"/*+ MAX_EXECUTION_TIME(1000) */ SELECT 1", "SELECT"},
		{"   -- only comment", ""},
		{"/* unterminated", ""},
		{"(SELECT 1)", ""},
	}
	for _, tc := range cases {
		got := mysqlFirstWord(tc.stmt)
		if got != tc.want {
			t.Errorf("mysqlFirstWord(%q) = %q, want %q", tc.stmt, got, tc.want)
		}
		// 校验与 mysqlScanTokens(stmt)[0] 完全一致
		toks := mysqlScanTokens(tc.stmt)
		wantScan := ""
		if len(toks) > 0 && toks[0].Kind == tokWord {
			wantScan = strings.ToUpper(toks[0].Text)
		}
		if got != wantScan {
			t.Errorf("mysqlFirstWord(%q) = %q 与 mysqlScanTokens 首词 %q 不一致", tc.stmt, got, wantScan)
		}
	}

	// 验证零堆分配：即使面对超大 INSERT 语句（含大小写）与 /*!40014 SET ...*/ 也不产生任何分配
	bigInsert := "INSERT INTO `orders` VALUES " + strings.Repeat("(1,'alpha','beta',12345),", 4000) + "(2,'z','w',0)"
	bigLowerInsert := "  /* bulk */ \ninsert into `orders` values " + strings.Repeat("(1,'alpha'),", 4000) + "(2,'z')"
	execSet := "/*!40014 SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0 */"
	for name, sample := range map[string]string{
		"upper_insert": bigInsert,
		"lower_insert": bigLowerInsert,
		"exec_set":     execSet,
	} {
		allocs := testing.AllocsPerRun(100, func() {
			if mysqlFirstWord(sample) == "" {
				t.Fatal("unexpected empty first word")
			}
		})
		if allocs != 0 {
			t.Errorf("mysqlFirstWord(%s) 应零分配，实际 %.1f allocs/op", name, allocs)
		}
	}

	// 验证在包含大量 INSERT 的 dump 中：/*!40014 SET ...*/ 仍正确解包，且大 INSERT 绕过全量词法分配
	dump := strings.Join([]string{
		"/*!40014 SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0 */;",
		"DROP TABLE IF EXISTS `orders`;",
		"CREATE TABLE `orders` (`id` int PRIMARY KEY);",
		bigInsert + ";",
		"/*!40014 SET FOREIGN_KEY_CHECKS=@OLD_FOREIGN_KEY_CHECKS */;",
		"DROP TABLE IF EXISTS `after_orders`;",
	}, "\n")
	targets, _, err := scanRestoreDropTargets(t.Context(), MySQL, strings.NewReader(dump))
	if err != nil {
		t.Fatalf("含大 INSERT 的标准 dump 扫描失败：%v", err)
	}
	if len(targets) != 2 || !targets[0].fkChecksDisabled || targets[1].fkChecksDisabled {
		t.Fatalf("/*!40014 SET ...*/ 状态切换异常：%+v", targets)
	}
}

func BenchmarkP1_MySQLFirstWord_LargeInsert(b *testing.B) {
	bigInsert := "INSERT INTO `orders` VALUES " + strings.Repeat("(1,'alpha','beta',12345),", 10000) + "(2,'z','w',0)"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mysqlFirstWord(bigInsert) != "INSERT" {
			b.Fatal("unexpected keyword")
		}
	}
}

func BenchmarkP1_ScanRestoreMySQL_LargeInserts(b *testing.B) {
	bigInsert := "INSERT INTO `orders` VALUES " + strings.Repeat("(1,'alpha','beta',12345),", 4000) + "(2,'z','w',0);\n"
	dump := "/*!40014 SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0 */;\n" +
		"CREATE TABLE `orders` (`id` int PRIMARY KEY);\n" +
		strings.Repeat(bigInsert, 4) +
		"/*!40014 SET FOREIGN_KEY_CHECKS=@OLD_FOREIGN_KEY_CHECKS */;\n"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := scanRestoreFileWithProgress(context.Background(), MySQL, strings.NewReader(dump), nil); err != nil {
			b.Fatal(err)
		}
	}
}

func TestP1_MySQLRestoreCheck_CreatedTablesCoverUncheckedParents(t *testing.T) {
	runCheck := func(t *testing.T, script string, lctn int64) error {
		t.Helper()
		p := writeRestoreScript(t, script)
		db := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				if strings.Contains(q, "@@lower_case_table_names") {
					return []string{"lctn"}, [][]driver.Value{{lctn}}, nil
				}
				return nil, nil, errors.New("unexpected query: " + q)
			},
		})
		cl := newW1MockClient(MySQL, "shop", db)
		_, err := cl.CheckRestoreSQL(t.Context(), "shop", p)
		return err
	}

	allowed := []struct {
		name string
		sql  string
	}{
		{
			name: "mysqldump --skip-add-drop-table full backup",
			sql: strings.Join([]string{
				"/*!40014 SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0 */;",
				"CREATE TABLE `customer` (`id` int PRIMARY KEY);",
				"CREATE TABLE `orders` (`id` int PRIMARY KEY, `cid` int, CONSTRAINT `fk_c` FOREIGN KEY (`cid`) REFERENCES `customer` (`id`));",
				"/*!40014 SET FOREIGN_KEY_CHECKS=@OLD_FOREIGN_KEY_CHECKS */;",
			}, "\n"),
		},
		{
			name: "child created before parent without DROP TABLE",
			sql: strings.Join([]string{
				"SET FOREIGN_KEY_CHECKS = 0;",
				"CREATE TABLE `orders` (`id` int PRIMARY KEY, `cid` int, FOREIGN KEY (`cid`) REFERENCES `customer` (`id`));",
				"CREATE TABLE `customer` (`id` int PRIMARY KEY);",
				"SET FOREIGN_KEY_CHECKS = 1;",
			}, "\n"),
		},
		{
			name: "MySQL Workbench forward-engineered CREATE TABLE IF NOT EXISTS",
			sql: strings.Join([]string{
				"SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0;",
				"CREATE TABLE IF NOT EXISTS `shop`.`customer` (`id` INT PRIMARY KEY);",
				"CREATE TABLE IF NOT EXISTS `shop`.`orders` (`id` INT PRIMARY KEY, `cid` INT, FOREIGN KEY (`cid`) REFERENCES `shop`.`customer` (`id`));",
				"SET FOREIGN_KEY_CHECKS=@OLD_FOREIGN_KEY_CHECKS;",
			}, "\n"),
		},
		{
			name: "single self-referencing schema-init script",
			sql: strings.Join([]string{
				"SET FOREIGN_KEY_CHECKS = 0;",
				"CREATE TABLE categories (id INT PRIMARY KEY, parent_id INT, FOREIGN KEY (parent_id) REFERENCES categories(id));",
				"SET FOREIGN_KEY_CHECKS = 1;",
			}, "\n"),
		},
		{
			name: "USE db switches active schema for CREATE TABLE and REFERENCES",
			sql: strings.Join([]string{
				"SET FOREIGN_KEY_CHECKS = 0;",
				"USE otherdb;",
				"CREATE TABLE parents (id INT PRIMARY KEY);",
				"CREATE TABLE children (id INT PRIMARY KEY, pid INT, FOREIGN KEY (pid) REFERENCES parents(id));",
			}, "\n"),
		},
	}

	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := scanRestoreDropTargets(t.Context(), MySQL, strings.NewReader(tc.sql)); err != nil {
				t.Fatalf("scanRestoreDropTargets 应放行 %s，实际报错：%v", tc.name, err)
			}
			if err := runCheck(t, tc.sql, 0); err != nil {
				t.Fatalf("CheckRestoreSQL 应放行 %s，实际报错：%v", tc.name, err)
			}
		})
	}

	t.Run("lower_case_table_names normalization applies to createdTables", func(t *testing.T) {
		caseSQL := "SET FOREIGN_KEY_CHECKS = 0;\n" +
			"CREATE TABLE Customers (id INT PRIMARY KEY);\n" +
			"CREATE TABLE Orders (id INT PRIMARY KEY, cid INT, FOREIGN KEY (cid) REFERENCES customers(id));\n"
		if err := runCheck(t, caseSQL, 1); err != nil {
			t.Fatalf("lower_case_table_names=1 下应匹配大小写差异的 CREATE TABLE 父表，实际：%v", err)
		}
		if err := runCheck(t, caseSQL, 0); err == nil || !strings.Contains(err.Error(), "未包含父表") {
			t.Fatalf("lower_case_table_names=0 下大小写不一致应报错，实际：%v", err)
		}
	})

	t.Run("genuinely missing parent and TEMPORARY TABLE parent remain rejected", func(t *testing.T) {
		blocked := []struct {
			name string
			sql  string
		}{
			{
				name: "missing parent in CREATE TABLE without DROP TABLE",
				sql:  "SET FOREIGN_KEY_CHECKS=0;\nCREATE TABLE orders (id INT PRIMARY KEY, cid INT, FOREIGN KEY (cid) REFERENCES missing_customer(id));\n",
			},
			{
				name: "TEMPORARY TABLE does not cover persistent parent",
				sql:  "SET FOREIGN_KEY_CHECKS=0;\nCREATE TEMPORARY TABLE customer (id INT PRIMARY KEY);\nCREATE TABLE orders (id INT PRIMARY KEY, cid INT, FOREIGN KEY (cid) REFERENCES customer(id));\n",
			},
			{
				name: "cross-db created parent does not cover unqualified child db reference",
				sql:  "SET FOREIGN_KEY_CHECKS=0;\nCREATE TABLE db1.parents (id INT PRIMARY KEY);\nCREATE TABLE db2.children (id INT PRIMARY KEY, pid INT, FOREIGN KEY (pid) REFERENCES parents(id));\n",
			},
		}
		for _, tc := range blocked {
			t.Run(tc.name, func(t *testing.T) {
				if _, _, err := scanRestoreDropTargets(t.Context(), MySQL, strings.NewReader(tc.sql)); err == nil || !strings.Contains(err.Error(), "未包含父表") {
					t.Fatalf("scanRestoreDropTargets 应拦截 %s，实际 err=%v", tc.name, err)
				}
				if err := runCheck(t, tc.sql, 0); err == nil || !strings.Contains(err.Error(), "未包含父表") {
					t.Fatalf("CheckRestoreSQL 应拦截 %s，实际 err=%v", tc.name, err)
				}
			})
		}
	})
}
