package dbx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"

	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

func readOnlySQLStatements(kind, src string) ([]string, error) {
	if kind == SQLServer {
		return sqlServerStatements(src)
	}
	stmts := Split(kind, src)
	if len(stmts) == 0 {
		return nil, errors.New("没有要执行的查询")
	}
	for _, stmt := range stmts {
		switch FirstWord(kind, stmt) {
		case "SELECT", "WITH", "EXPLAIN":
			continue
		case "PRAGMA", "VALUES":
			if kind == SQLite {
				continue
			}
		case "SHOW", "DESCRIBE", "DESC", "EXISTS":
			if kind == ClickHouse || kind == MySQL {
				continue
			}
		}
		return nil, fmt.Errorf("这个连接只接受查询：%s", firstLine(stmt))
	}
	return stmts, nil
}

func (cl *Client) readOnlySQLRows(ctx context.Context, db, schema, table string, o BrowseOptions) (*Result, error) {
	if o.Where != "" || len(o.Filters) > 0 || len(o.Sorts) > 0 {
		return nil, errors.New("请在查询窗口里指定筛选和排序")
	}
	if o.Limit <= 0 || o.Limit > 1000 {
		o.Limit = 200
	}
	kind := cl.Conn.Kind
	ti, err := cl.TableInfo(ctx, db, schema, table)
	if err != nil {
		return nil, err
	}
	base := "SELECT * FROM " + TableName(kind, cl.databaseName(db), schema, table)
	order := quoteList(kind, ti.PrimaryKey)
	if kind == SQLServer && order == "" {
		order = "(SELECT NULL)"
	}
	if order != "" {
		base += " ORDER BY " + order
	}
	page := func(limit int) string {
		offset := max(0, o.Offset)
		if kind == SQLServer || kind == Dameng {
			return fmt.Sprintf("%s OFFSET %d ROWS FETCH NEXT %d ROWS ONLY", base, offset, limit)
		}
		return fmt.Sprintf("%s LIMIT %d OFFSET %d", base, limit, offset)
	}
	r := cl.readOnlySQL(ctx, db, page(o.Limit+1), o.Limit)
	r.SQL = page(o.Limit)
	return &r, nil
}

func (cl *Client) readOnlySQL(ctx context.Context, database, query string, limit int) Result {
	start := time.Now()
	r := Result{SQL: query}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	err := func() error {
		q, release, err := cl.readSession(ctx, database)
		if err != nil {
			return err
		}
		defer release()
		rows, err := q.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		r.Columns, r.Rows, r.More, err = readRows(rows, limit)
		if r.More {
			cancel()
		}
		return err
	}()
	r.Ms = time.Since(start).Milliseconds()
	if err != nil {
		r.Error, r.Code = cl.explain(err).Error(), ErrorCode(err)
	}
	return r
}

func (cl *Client) readOnlySQLQuery(ctx context.Context, db, src string, o QueryOptions) ([]Result, error) {
	stmts, err := readOnlySQLStatements(cl.Conn.Kind, src)
	if err != nil {
		return nil, err
	}
	if cl.isTiDB() {
		for _, stmt := range stmts {
			if err := checkTiDBRead(cl.databaseName(db), stmt); err != nil {
				return nil, err
			}
		}
	}
	if o.Max <= 0 || o.Max > 1000 {
		o.Max = 1000
	}
	out := make([]Result, 0, len(stmts))
	for _, stmt := range stmts {
		r := cl.readOnlySQL(ctx, db, stmt, o.Max)
		out = append(out, r)
		if ctx.Err() != nil || (r.Error != "" && o.Stop) {
			break
		}
	}
	return finishQuery(cl.Conn.Kind, stmts, out)
}

func (cl *Client) readOnlySQLExport(ctx context.Context, dbName string, o ExportOptions, progress func(int64)) (*ExportResult, error) {
	if o.Format != "" && o.Format != "csv" && o.Format != "tsv" {
		return nil, errors.New("这个连接支持导出为 CSV/TSV")
	}
	kind := cl.Conn.Kind
	if kind == SQLite {
		if err := sqliteExportDestination(cl.Conn.File, o.Out); err != nil {
			return nil, err
		}
	}
	var q string
	if strings.TrimSpace(o.Query) == "" && o.Table != "" {
		if o.Browse.Where != "" || len(o.Browse.Filters) > 0 || len(o.Browse.Sorts) > 0 {
			return nil, errors.New("请在查询窗口里指定筛选和排序，再导出结果")
		}
		q = "SELECT * FROM " + TableName(kind, cl.databaseName(dbName), o.Schema, o.Table)
	} else {
		stmts, err := readOnlySQLStatements(kind, o.Query)
		if err != nil {
			return nil, err
		}
		if len(stmts) != 1 {
			return nil, errors.New("导出只能是一条查询")
		}
		q = stmts[0]
		if hasUnterminatedSQL(kind, q) {
			return nil, errors.New("查询里有未闭合的引号或注释")
		}
		if cl.isTiDB() {
			if err := checkTiDBRead(cl.databaseName(dbName), q); err != nil {
				return nil, err
			}
		}
		if !stoppable(kind, q) || queryWrite(kind, q) {
			return nil, errors.New("导出只能是查询（SELECT）")
		}
	}
	var (
		qr          querier
		release     func()
		dropSession bool
		err         error
	)
	if o.Session != "" && !cl.Conn.ReadOnly {
		if o.SessionRev == 0 {
			return nil, fmt.Errorf("查询结果没有有效会话版本，请重新执行查询后再导出")
		}
		// 可写的 SQL Server / SQLite / ClickHouse / 达梦查询窗口同样维护了会话上下文（USE/SET SCHEMA/ATTACH/临时表），
		// 导出必须严格复用原会话连接。
		conn, sess, id, relSess, serr := cl.acquireExistingSessionRef(ctx, o.Session, dbName, o.SessionRev)
		if serr != nil {
			return nil, cl.explain(serr)
		}
		if inTx, txErr := cl.connInTransaction(ctx, conn); txErr != nil {
			var detached *sql.Conn
			if ctx.Err() != nil || isConnError(txErr) {
				detached = cl.detachSessionIf(o.Session, sess)
			}
			relSess()
			if detached != nil {
				_ = detached.Close()
			}
			return nil, cl.explain(txErr)
		} else if inTx {
			relSess()
			return nil, errors.New("当前查询会话存在未结束的事务，请先提交或回滚后再导出")
		}
		var stopCancel func() bool
		if id != "" {
			stopCancel = context.AfterFunc(ctx, func() { cl.stopStmt(dbName, id) })
		}
		qRead, rollback, txErr := cl.beginReadQueryErr(ctx, conn)
		if txErr != nil {
			if stopCancel != nil {
				stopCancel()
			}
			var detached *sql.Conn
			if ctx.Err() != nil || isConnError(txErr) {
				detached = cl.detachSessionIf(o.Session, sess)
			}
			relSess()
			if detached != nil {
				_ = detached.Close()
			}
			return nil, cl.explain(txErr)
		}
		var restoreSQLiteAuth func() error
		if kind == SQLite {
			restoreSQLiteAuth, txErr = sqliteTempReadOnly(conn)
			if txErr != nil {
				_ = rollback()
				if stopCancel != nil {
					stopCancel()
				}
				var detached *sql.Conn
				if ctx.Err() != nil || isConnError(txErr) {
					detached = cl.detachSessionIf(o.Session, sess)
				}
				relSess()
				if detached != nil {
					_ = detached.Close()
				}
				return nil, cl.explain(txErr)
			}
		}
		qr = qRead
		release = func() {
			var authErr error
			if restoreSQLiteAuth != nil {
				authErr = restoreSQLiteAuth()
			}
			rbErr := rollback()
			if stopCancel != nil {
				stopCancel()
			}
			var detached *sql.Conn
			if dropSession || rbErr != nil || authErr != nil || ctx.Err() != nil {
				detached = cl.detachSessionIf(o.Session, sess)
			}
			relSess()
			if detached != nil {
				_ = detached.Close()
			}
		}
	} else {
		qr, release, err = cl.readSession(ctx, dbName)
		if err != nil {
			return nil, err
		}
	}
	defer release()
	start := time.Now()
	f, err := createOut(o.Out)
	if err != nil {
		return nil, err
	}
	defer f.abort()
	n, err := writeCSV(ctx, qr, f.w, cl.Conn.Kind, q, nil, o.Format == "tsv", o.NullMarker, progress)
	if err != nil {
		if o.Session != "" && !cl.Conn.ReadOnly && (ctx.Err() != nil || isConnError(err)) {
			dropSession = true
		}
		return nil, cl.explain(err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size, err := f.finish()
	if err != nil {
		return nil, err
	}
	return &ExportResult{Rows: n, Bytes: size, Ms: time.Since(start).Milliseconds(), Out: o.Out}, nil
}

func (cl *Client) isTiDB() bool {
	return cl.Conn.Kind == MySQL && strings.Contains(strings.ToLower(cl.Version), "tidb-")
}

// sqliteTempReadOnly 在可写 SQLite 会话复用导出期间临时将 authorizer 切换为 sqliteReadOnly，
// 从引擎层彻底阻断任何隐式写入（同时保留对本会话临时表的只读访问），导出结束后恢复 sqliteWritable。
func sqliteTempReadOnly(conn *sql.Conn) (func() error, error) {
	switched := false
	err := conn.Raw(func(dc any) error {
		c, ok := dc.(sqlitedriver.Conn)
		if !ok {
			return nil
		}
		if err := c.Raw().SetAuthorizer(sqliteReadOnly); err != nil {
			return err
		}
		switched = true
		return nil
	})
	if err != nil || !switched {
		return nil, err
	}
	return func() error {
		rerr := conn.Raw(func(dc any) error {
			c, ok := dc.(sqlitedriver.Conn)
			if !ok {
				return nil
			}
			return c.Raw().SetAuthorizer(sqliteWritable)
		})
		if rerr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		return rerr
	}, nil
}

func (cl *Client) readSession(ctx context.Context, db string) (querier, func(), error) {
	pool, err := cl.pool(db, roleRead)
	if err != nil {
		return nil, nil, err
	}
	conn, err := pool.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	stop := cl.withCancelStop(ctx, db, conn)
	q, rollback, err := cl.beginReadQuery(ctx, conn)
	if err != nil {
		stop()
		conn.Close()
		return nil, nil, err
	}
	return q, func() {
		rollback()
		stop()
		conn.Close()
	}, nil
}

func (cl *Client) beginReadQuery(ctx context.Context, conn *sql.Conn) (querier, func(), error) {
	q, rb, err := cl.beginReadQueryErr(ctx, conn)
	if err != nil {
		return nil, nil, err
	}
	return q, func() { _ = rb() }, nil
}

func (cl *Client) beginReadQueryErr(ctx context.Context, conn *sql.Conn) (querier, func() error, error) {
	switch cl.Conn.Kind {
	case SQLServer, SQLite, ClickHouse:
		return conn, func() error { return nil }, nil
	case Dameng:
		// dm@v1.8.23 驱动在回滚后未复位本地 ReadOnly 缓存，显式通过存储过程开启会话只读。
		if _, err := conn.ExecContext(ctx, "SP_SET_SESSION_READONLY(1)"); err != nil {
			return nil, nil, err
		}
		tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
			if _, rerr := conn.ExecContext(rctx, "SP_SET_SESSION_READONLY(0)"); rerr != nil {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
			rcancel()
			return nil, nil, err
		}
		return tx, func() error {
			err1 := tx.Rollback()
			rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, err2 := conn.ExecContext(rctx, "SP_SET_SESSION_READONLY(0)")
			rcancel()
			if err2 != nil {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
			if err1 != nil && !errors.Is(err1, sql.ErrTxDone) {
				return err1
			}
			return err2
		}, nil
	}
	if cl.isTiDB() {
		return conn, func() error { return nil }, nil
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	return tx, func() error {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			return err
		}
		return nil
	}, nil
}
