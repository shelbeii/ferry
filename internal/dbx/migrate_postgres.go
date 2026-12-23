package dbx

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

const pgMigrationSessionSettings = `SET LOCAL DateStyle = 'ISO, YMD'; SET LOCAL IntervalStyle = postgres;
	SET LOCAL TIME ZONE 'UTC'; SET LOCAL extra_float_digits = 3;
	SET LOCAL standard_conforming_strings = on; SET LOCAL row_security = off; SET LOCAL search_path = public, pg_catalog;`

func migratePostgres(ctx context.Context, sc, dc *sql.Conn, src *Client, srcDB string, dst *Client, o MigrationOptions, p *MigrationPlan, progress *migrationProgress) (*MigrationResult, error) {
	result := &MigrationResult{Phase: "准备"}
	fail := func(err error) (*MigrationResult, error) { return result, &migrationError{*result, err} }
	source, err := sc.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return fail(err)
	}
	defer source.Rollback()
	target, err := dc.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return fail(err)
	}
	defer target.Rollback()
	for _, tx := range []*sql.Tx{source, target} {
		if err := migrationDDL(ctx, tx, Postgres, pgMigrationSessionSettings); err != nil {
			return fail(err)
		}
	}
	ignoreExists := o.IfExists == "skip" || o.IfExists == "replace"
	if o.Whole && !ignoreExists {
		if err := checkMigrationEmpty(ctx, target, Postgres, o.TargetDB); err != nil {
			return fail(err)
		}
	}
	for _, t := range p.checks {
		if t.Skip {
			continue
		}
		if _, err := source.ExecContext(ctx, "LOCK TABLE "+t.sqlName(Postgres)+" IN ACCESS SHARE MODE"); err != nil {
			return fail(err)
		}
	}
	schema, err := pgMigrationSchema(ctx, source, target, srcDB, o, p)
	if err != nil {
		return fail(err)
	}
	var created, completed []MigrationTable
	var toCopy []migrationTableCheck
	for _, t := range p.checks {
		if t.Create {
			created = append(created, t.MigrationTable)
		}
		if t.Skip {
			// 跳过的表从未写入，即使后续建表或事务失败回滚也要保留在结果里。
			result.Skipped = append(result.Skipped, t.MigrationTable)
			continue
		}
		toCopy = append(toCopy, t)
	}
	result.Phase = "建表"
	progress.step("准备目标表")
	if err := pgMigrationExecDDL(ctx, target, schema.before, ignoreExists); err != nil {
		return fail(err)
	}
	var rows int64
	count := progress.counter()
	canParallel := o.Concurrency > 1 && len(toCopy) > 1 && !hasExistingTableDeps(toCopy)
	if canParallel {
		var snapshotID string
		if err := source.QueryRowContext(ctx, "SELECT pg_export_snapshot()").Scan(&snapshotID); err != nil {
			return fail(err)
		}
		// 并行 COPY 需先提交目标建表事务，让各并行写入连接能看到新表。
		if err := target.Commit(); err != nil {
			return fail(err)
		}
		result.Created = created
		if err := pgMigrationParallel(ctx, src, srcDB, dst, o, snapshotID, toCopy, result, progress, count); err != nil {
			return fail(err)
		}
		count.flush()
		postTx, err := dc.BeginTx(ctx, &sql.TxOptions{})
		if err != nil {
			return fail(err)
		}
		defer postTx.Rollback()
		if err := migrationDDL(ctx, postTx, Postgres, pgMigrationSessionSettings); err != nil {
			return fail(err)
		}
		result.Phase, result.Table = "恢复索引、约束和其他对象", nil
		progress.step("恢复索引、约束和其他对象")
		if err := pgMigrationExecDDL(ctx, postTx, schema.after, ignoreExists); err != nil {
			return fail(err)
		}
		if err := restorePGMigrationSequences(ctx, source, postTx, schema.sequences, schema.existingSeqs, p, o); err != nil {
			return fail(err)
		}
		result.Phase = "提交"
		if err := postTx.Commit(); err != nil {
			return fail(fmt.Errorf("确认目标库状态后再重试：%w", err))
		}
		result.Phase = "完成"
		return result, nil
	}

	hasReplace := false
	for _, t := range toCopy {
		if !t.Create && t.Replace {
			hasReplace = true
			break
		}
	}
	prepTarget := func(t migrationTableCheck) error {
		if _, err := target.ExecContext(ctx, "LOCK TABLE "+t.sqlName(Postgres)+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return err
		}
		if err := migrationExistingTriggers(ctx, target, Postgres, o.TargetDB, t.MigrationTable); err != nil {
			return err
		}
		if t.Replace {
			if _, err := target.ExecContext(ctx, "DELETE FROM "+t.sqlName(Postgres)); err != nil {
				return err
			}
		} else {
			if err := migrationTableEmpty(ctx, target, t.MigrationTable, Postgres, false); err != nil {
				return err
			}
		}
		return nil
	}
	preCleared := hasReplace && len(toCopy) > 1
	if preCleared {
		// 多表且包含覆盖模式时，先按逆拓扑顺序（子表先于父表）加锁并校验/清空已有目标表，避免 DELETE 违反外键约束或级联删除失败。
		for i := len(toCopy) - 1; i >= 0; i-- {
			t := toCopy[i]
			if t.Create {
				continue
			}
			result.Phase, result.Table = "准备目标表数据", &t.MigrationTable
			progress.step("准备目标表 " + t.String())
			if err := prepTarget(t); err != nil {
				return fail(err)
			}
		}
	}
	for _, t := range toCopy {
		result.Phase, result.Table = "复制数据", &t.MigrationTable
		progress.step("复制 " + t.String())
		if !t.Create && !preCleared {
			if err := prepTarget(t); err != nil {
				return fail(err)
			}
		}
		n, err := pgMigrationCopy(ctx, sc, dc, t.source, count)
		if err != nil {
			return fail(fmt.Errorf("%s：%w", t.String(), err))
		}
		rows += n
		completed = append(completed, t.MigrationTable)
	}
	count.flush()
	result.Phase, result.Table = "恢复索引、约束和其他对象", nil
	progress.step("恢复索引、约束和其他对象")
	if err := pgMigrationExecDDL(ctx, target, schema.after, ignoreExists); err != nil {
		return fail(err)
	}
	if err := restorePGMigrationSequences(ctx, source, target, schema.sequences, schema.existingSeqs, p, o); err != nil {
		return fail(err)
	}
	result.Phase = "提交"
	if err := target.Commit(); err != nil {
		return fail(fmt.Errorf("确认目标库状态后再重试：%w", err))
	}
	result.Phase, result.Created, result.Completed, result.Rows = "完成", created, completed, rows
	return result, nil
}

func (p *MigrationPlan) checkPGReplaceForeignKeys(ctx context.Context, dst *sql.DB) error {
	replacing := map[MigrationTable]bool{}
	covered := map[MigrationTable]bool{}
	for _, c := range p.checks {
		if !c.Skip {
			covered[c.MigrationTable] = true
		}
		if c.Replace {
			replacing[c.MigrationTable] = true
		}
	}
	if len(replacing) == 0 {
		return nil
	}
	rows, err := dst.QueryContext(ctx, `SELECT DISTINCT ns.nspname, c.relname, np.nspname, p.relname
		FROM pg_constraint fk
		JOIN pg_class c ON c.oid = fk.conrelid
		JOIN pg_class p ON p.oid = fk.confrelid
		JOIN pg_namespace ns ON ns.oid = c.relnamespace
		JOIN pg_namespace np ON np.oid = p.relnamespace
		WHERE fk.contype = 'f' AND fk.conrelid <> fk.confrelid`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var child, parent MigrationTable
		if err := rows.Scan(&child.Schema, &child.Name, &parent.Schema, &parent.Name); err != nil {
			return err
		}
		if replacing[parent] && !covered[child] {
			return fmt.Errorf("目标表 %s 存在未纳入覆盖的外键引用表 %s，覆盖清空可能失败或级联清空未选表的数据，请一并覆盖或改用跳过模式", parent.String(), child.String())
		}
	}
	return rows.Err()
}

func pgMigrationExecDDL(ctx context.Context, tx *sql.Tx, script string, ignoreExists bool) error {
	for _, stmt := range Split(Postgres, script) {
		if !ignoreExists {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, "SAVEPOINT ferry_mig_ddl"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, stmt)
		if err != nil {
			if isPGAlreadyExists(err) {
				if _, rerr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT ferry_mig_ddl"); rerr != nil {
					return rerr
				}
				_, _ = tx.ExecContext(ctx, "RELEASE SAVEPOINT ferry_mig_ddl")
				continue
			}
			return err
		}
		_, _ = tx.ExecContext(ctx, "RELEASE SAVEPOINT ferry_mig_ddl")
	}
	return nil
}

func isPGAlreadyExists(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case "42710", "42P07", "42723", "42P06": // duplicate_object, duplicate_table, duplicate_function, duplicate_schema
		return true
	}
	return false
}

func pgMigrationParallel(ctx context.Context, src *Client, srcDB string, dst *Client, o MigrationOptions, snapshotID string, toCopy []migrationTableCheck, result *MigrationResult, progress *migrationProgress, count *migrationCounter) error {
	workers := min(o.Concurrency, len(toCopy))
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan migrationTableCheck, len(toCopy))
	for _, t := range toCopy {
		jobs <- t
	}
	close(jobs)

	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wSrc, err := migrationConn(runCtx, src, srcDB)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
				return
			}
			defer wSrc.Close()
			wDst, err := migrationConn(runCtx, dst, o.TargetDB)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
				return
			}
			defer wDst.Close()

			srcTx, err := wSrc.BeginTx(runCtx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
				return
			}
			defer srcTx.Rollback()
			if _, err := srcTx.ExecContext(runCtx, "SET TRANSACTION SNAPSHOT "+Literal(Postgres, snapshotID)); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
				return
			}
			if err := migrationDDL(runCtx, srcTx, Postgres, pgMigrationSessionSettings); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
				return
			}

			for t := range jobs {
				if runCtx.Err() != nil {
					return
				}
				progress.step("并行复制 " + t.String())
				dstTx, err := wDst.BeginTx(runCtx, &sql.TxOptions{})
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						result.Phase, result.Table = "复制数据", &t.MigrationTable
						firstErr = fmt.Errorf("%s：%w", t.String(), err)
						cancel()
					}
					mu.Unlock()
					return
				}
				err = func() error {
					defer dstTx.Rollback()
					if err := migrationDDL(runCtx, dstTx, Postgres, pgMigrationSessionSettings); err != nil {
						return err
					}
					if !t.Create {
						if _, err := dstTx.ExecContext(runCtx, "LOCK TABLE "+t.sqlName(Postgres)+" IN ACCESS EXCLUSIVE MODE"); err != nil {
							return err
						}
						if err := migrationExistingTriggers(runCtx, dstTx, Postgres, o.TargetDB, t.MigrationTable); err != nil {
							return err
						}
						if t.Replace {
							if _, err := dstTx.ExecContext(runCtx, "DELETE FROM "+t.sqlName(Postgres)); err != nil {
								return err
							}
						} else if err := migrationTableEmpty(runCtx, dstTx, t.MigrationTable, Postgres, false); err != nil {
							return err
						}
					}
					n, err := pgMigrationCopy(runCtx, wSrc, wDst, t.source, count)
					if err != nil {
						return err
					}
					if err := dstTx.Commit(); err != nil {
						return err
					}
					mu.Lock()
					result.Completed = append(result.Completed, t.MigrationTable)
					result.Rows += n
					mu.Unlock()
					return nil
				}()
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						result.Phase, result.Table = "复制数据", &t.MigrationTable
						firstErr = fmt.Errorf("%s：%w", t.String(), err)
						cancel()
					}
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

type pgMigrationDefinition struct {
	before, after string
	sequences     []pgSeq
	existingSeqs  map[string]bool
}

type migrationEnum struct {
	schema, name, labels string
}

func (p *MigrationPlan) planPostgresEnums(ctx context.Context, src, dst *sql.DB) error {
	return p.planPostgresEnumsWithTarget(ctx, src, dst)
}

func (p *MigrationPlan) planPostgresEnumsMissingTarget(ctx context.Context, src *sql.DB) error {
	return p.planPostgresEnumsWithTarget(ctx, src, nil)
}

func (p *MigrationPlan) planPostgresEnumsWithTarget(ctx context.Context, src, dst *sql.DB) error {
	seen := map[MigrationTable]bool{}
	for _, table := range p.checks {
		if !table.Create {
			continue
		}
		rows, err := src.QueryContext(ctx, `SELECT ns.nspname, typ.typname, string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder)
			FROM pg_type typ JOIN pg_namespace ns ON ns.oid = typ.typnamespace JOIN pg_enum e ON e.enumtypid = typ.oid
			WHERE typ.oid IN (SELECT COALESCE(NULLIF(t.typelem, 0), t.oid) FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid
				WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped)
			GROUP BY ns.nspname, typ.typname ORDER BY 1, 2`, table.sqlName(Postgres))
		if err != nil {
			return err
		}
		err = func() error {
			defer rows.Close()
			for rows.Next() {
				var e migrationEnum
				if err := rows.Scan(&e.schema, &e.name, &e.labels); err != nil {
					return err
				}
				key := MigrationTable{e.schema, e.name}
				if seen[key] {
					continue
				}
				seen[key] = true
				if dst == nil {
					p.pgEnums = append(p.pgEnums, e)
					continue
				}
				var labels sql.NullString
				err := dst.QueryRowContext(ctx, `SELECT string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder)
					FROM pg_type typ JOIN pg_namespace ns ON ns.oid = typ.typnamespace LEFT JOIN pg_enum e ON e.enumtypid = typ.oid
					WHERE ns.nspname = $1 AND typ.typname = $2 GROUP BY typ.oid`, e.schema, e.name).Scan(&labels)
				switch {
				case err == sql.ErrNoRows:
					p.pgEnums = append(p.pgEnums, e)
				case err != nil:
					return err
				case !labels.Valid || labels.String != e.labels:
					return fmt.Errorf("目标类型 %s 与源枚举不兼容", key.String())
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func pgMigrationSchema(ctx context.Context, src, dst *sql.Tx, db string, o MigrationOptions, p *MigrationPlan) (pgMigrationDefinition, error) {
	d, before := migrationDump(ctx, src, db, Postgres, o.Whole)
	d.createOnly = true
	post, after := migrationDump(ctx, src, db, Postgres, o.Whole)
	var schemas []string
	for _, t := range p.checks {
		if !slices.Contains(schemas, t.Schema) {
			schemas = append(schemas, t.Schema)
		}
	}
	for _, e := range p.pgEnums {
		if !slices.Contains(schemas, e.schema) {
			schemas = append(schemas, e.schema)
		}
	}
	if o.Whole {
		rows, err := src.QueryContext(ctx, `SELECT nspname FROM pg_namespace WHERE nspname NOT LIKE 'pg\_%' AND nspname <> 'information_schema' ORDER BY 1`)
		if err != nil {
			return pgMigrationDefinition{}, err
		}
		schemas, err = readMigrationStrings(rows)
		if err != nil {
			return pgMigrationDefinition{}, err
		}
	}
	for _, s := range schemas {
		var exists bool
		if err := dst.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)", s).Scan(&exists); err != nil {
			return pgMigrationDefinition{}, err
		}
		if !exists {
			d.printf("CREATE SCHEMA IF NOT EXISTS %s;\n", Quote(Postgres, s))
		}
		if o.Whole {
			if err := d.pgEnums(s); err != nil {
				return pgMigrationDefinition{}, err
			}
		}
	}
	for _, e := range p.pgEnums {
		d.printf("CREATE TYPE %s AS ENUM (%s);\n", TableName(Postgres, "", e.schema, e.name), e.labels)
	}
	activeTables := migrationActiveTables(p)
	seqs, err := d.pgSequences(schemas, activeTables)
	if err != nil {
		return pgMigrationDefinition{}, err
	}
	existingSeqs, err := pgExistingSequences(ctx, dst, schemas)
	if err != nil {
		return pgMigrationDefinition{}, err
	}
	for _, s := range seqs {
		if s.dep == "i" || migrationSkipsPGSequence(p, s) {
			continue
		}
		if s.dep == "" {
			if !o.Whole || existingSeqs[s.reg()] {
				continue
			}
		} else if !migrationCreatesPGSequence(p, s) {
			continue
		}
		cycle := "NO CYCLE"
		if s.cycle {
			cycle = "CYCLE"
		}
		d.printf("CREATE SEQUENCE %s AS %s INCREMENT BY %s MINVALUE %s MAXVALUE %s START WITH %s CACHE %s %s;\n",
			s.reg(), s.typ, s.inc, s.min, s.max, s.start, s.cache, cycle)
	}
	if o.Whole {
		// SQL functions may depend on tables created later in this transaction.
		d.printf("SET LOCAL check_function_bodies = off;\n")
		for _, s := range schemas {
			if err := d.pgFunctions(s); err != nil {
				return pgMigrationDefinition{}, err
			}
		}
		if err := migrationNotes(d); err != nil {
			return pgMigrationDefinition{}, err
		}
	}
	var foreign []string
	for _, t := range p.checks {
		if !t.Create {
			continue
		}
		create := *t.source
		create.Indexes, create.PrimaryKey, create.Foreign = nil, nil, nil
		d.printf("%s\n", pgDDL(&create, nil))
		constraints, err := pgMigrationConstraints(ctx, src, t.MigrationTable)
		if err != nil {
			return pgMigrationDefinition{}, err
		}
		for _, c := range constraints {
			if strings.Contains(c, " FOREIGN KEY (") {
				foreign = append(foreign, c)
			} else {
				post.printf("%s;\n", c)
			}
		}
	}
	for _, stmt := range foreign {
		post.printf("%s;\n", stmt)
	}
	if o.Whole {
		for _, view := range viewOrder(Postgres, p.views) {
			post.printf("%s;\n", strings.TrimRight(strings.TrimSpace(view.DDL), ";"))
		}
		if err := post.pgTriggers(append(activeTables, p.views...)); err != nil {
			return pgMigrationDefinition{}, err
		}
	}
	return pgMigrationDefinition{before.String(), after.String(), seqs, existingSeqs}, nil
}

func readMigrationStrings(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func pgMigrationConstraints(ctx context.Context, src *sql.Tx, t MigrationTable) ([]string, error) {
	reg := t.sqlName(Postgres)
	rows, err := src.QueryContext(ctx, `SELECT command FROM (
		SELECT 0 AS phase, conname AS name, 'ALTER TABLE ' || $2 || ' ADD CONSTRAINT ' || quote_ident(conname) || ' ' || pg_get_constraintdef(oid) AS command
		FROM pg_constraint WHERE conrelid = $1::regclass AND contype IN ('p','u','c','x','f')
		UNION ALL SELECT 1, i.indexrelid::regclass::text, pg_get_indexdef(i.indexrelid)
		FROM pg_index i WHERE i.indrelid = $1::regclass AND i.indisvalid AND NOT EXISTS (
			SELECT 1 FROM pg_constraint c WHERE c.conrelid = i.indrelid AND c.conindid = i.indexrelid AND c.contype IN ('p','u','x'))
	) d ORDER BY phase, name`, reg, reg)
	if err != nil {
		return nil, err
	}
	return readMigrationStrings(rows)
}

func migrationCreatesPGSequence(p *MigrationPlan, s pgSeq) bool {
	return slices.ContainsFunc(p.checks, func(t migrationTableCheck) bool {
		return t.Create && t.Schema == s.ownSchema && t.Name == s.ownTable
	})
}

func migrationSkipsPGSequence(p *MigrationPlan, s pgSeq) bool {
	if s.dep == "" {
		return false
	}
	return slices.ContainsFunc(p.checks, func(t migrationTableCheck) bool {
		return t.Skip && t.Schema == s.ownSchema && t.Name == s.ownTable
	})
}

func pgExistingSequences(ctx context.Context, dest *sql.Tx, schemas []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, schema := range schemas {
		rows, err := dest.QueryContext(ctx, `SELECT n.nspname, c.relname
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind = 'S' AND n.nspname = $1`, schema)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var nsp, rel string
			if err := rows.Scan(&nsp, &rel); err != nil {
				rows.Close()
				return nil, err
			}
			out[TableName(Postgres, "", nsp, rel)] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func restorePGMigrationSequences(ctx context.Context, src, dest *sql.Tx, sequences []pgSeq, existingSeqs map[string]bool, p *MigrationPlan, o MigrationOptions) error {
	for _, s := range sequences {
		if migrationSkipsPGSequence(p, s) {
			continue
		}
		created := migrationCreatesPGSequence(p, s)
		if s.dep == "" {
			if !o.Whole {
				continue
			}
			// 已有独立/共享序列在跳过非空表模式下不能回退，避免共享序列被倒拨导致主键冲突。
			if existingSeqs[s.reg()] && o.IfExists == "skip" {
				continue
			}
			created = !existingSeqs[s.reg()]
		}
		var last string
		var called bool
		if err := src.QueryRowContext(ctx, "SELECT last_value::text, is_called FROM "+s.reg()).Scan(&last, &called); err != nil {
			return err
		}
		reg := s.reg()
		if s.dep != "" {
			table := TableName(Postgres, "", s.ownSchema, s.ownTable)
			if s.dep == "a" && created {
				if _, err := dest.ExecContext(ctx, "ALTER SEQUENCE "+reg+" OWNED BY "+table+"."+Quote(Postgres, s.col)); err != nil {
					return err
				}
			}
			var err error
			reg, err = pgMigrationSequenceName(ctx, dest, table, s.col)
			if err != nil {
				return err
			}
		}
		if created {
			if s.dep == "i" {
				cycle := "NO CYCLE"
				if s.cycle {
					cycle = "CYCLE"
				}
				q := fmt.Sprintf("ALTER SEQUENCE %s INCREMENT BY %s MINVALUE %s MAXVALUE %s START WITH %s CACHE %s %s", reg, s.inc, s.min, s.max, s.start, s.cache, cycle)
				if _, err := dest.ExecContext(ctx, q); err != nil {
					return err
				}
			}
			if _, err := dest.ExecContext(ctx, "SELECT pg_catalog.setval($1::regclass, $2::bigint, $3)", reg, last, called); err != nil {
				return err
			}
			continue
		}
		// RESTART is transactional. setval on a pre-existing sequence would survive rollback.
		next, err := pgMigrationNext(s, last, called)
		if err != nil {
			return err
		}
		if _, err := dest.ExecContext(ctx, "ALTER SEQUENCE "+reg+" RESTART WITH "+next); err != nil {
			return err
		}
	}
	return nil
}

func pgMigrationSequenceName(ctx context.Context, dest *sql.Tx, table, column string) (string, error) {
	var reg sql.NullString
	err := dest.QueryRowContext(ctx, `SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid = pg_get_serial_sequence($1, $2)::regclass`, table, column).Scan(&reg)
	if err == sql.ErrNoRows || err == nil && !reg.Valid {
		return "", fmt.Errorf("目标列 %s.%s 没有所属序列", table, column)
	}
	return reg.String, err
}

func pgMigrationNext(s pgSeq, last string, called bool) (string, error) {
	if !called {
		return last, nil
	}
	var value, increment, lower, upper big.Int
	value.SetString(last, 10)
	increment.SetString(s.inc, 10)
	lower.SetString(s.min, 10)
	upper.SetString(s.max, 10)
	value.Add(&value, &increment)
	if value.Cmp(&upper) > 0 || value.Cmp(&lower) < 0 {
		if !s.cycle {
			return "", fmt.Errorf("序列 %s 已用尽，请迁移到新表", s.reg())
		}
		if increment.Sign() > 0 {
			return lower.String(), nil
		}
		return upper.String(), nil
	}
	return value.String(), nil
}

func pgMigrationCopy(ctx context.Context, sc, dc *sql.Conn, t *TableInfo, count *migrationCounter) (int64, error) {
	var cols []string
	for _, c := range t.Columns {
		if !c.Generated {
			cols = append(cols, Quote(Postgres, c.Name))
		}
	}
	table := migrationTableID(t).sqlName(Postgres)
	if len(cols) > 0 {
		table += " (" + strings.Join(cols, ", ") + ")"
	}
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	stopPipe := context.AfterFunc(ctx, func() {
		_ = reader.CloseWithError(ctx.Err())
		_ = writer.CloseWithError(ctx.Err())
	})
	defer stopPipe()
	type outcome struct {
		rows int64
		err  error
	}
	source := make(chan outcome, 1)
	go func() {
		n, err := pgMigrationRaw(sc, func(c *pgconn.PgConn) (pgconn.CommandTag, error) {
			return c.CopyTo(ctx, migrationCopyWriter{writer, count}, "COPY "+table+" TO STDOUT WITH (ENCODING 'UTF8')")
		})
		_ = writer.CloseWithError(err)
		source <- outcome{n, err}
	}()
	targetRows, err := pgMigrationRaw(dc, func(c *pgconn.PgConn) (pgconn.CommandTag, error) {
		return c.CopyFrom(ctx, reader, "COPY "+table+" FROM STDIN WITH (ENCODING 'UTF8')")
	})
	_ = reader.CloseWithError(err)
	if err != nil {
		cancel()
	}
	src := <-source
	if err != nil {
		if src.err != nil && !errors.Is(src.err, context.Canceled) && !errors.Is(src.err, io.ErrClosedPipe) && parent.Err() == nil {
			return 0, errors.Join(err, src.err)
		}
		return 0, err
	}
	if src.err != nil {
		return 0, src.err
	}
	if src.rows != targetRows {
		return 0, fmt.Errorf("源端读取 %d 行，目标导入 %d 行", src.rows, targetRows)
	}
	return targetRows, nil
}

func pgMigrationRaw(c *sql.Conn, copy func(*pgconn.PgConn) (pgconn.CommandTag, error)) (int64, error) {
	var rows int64
	err := c.Raw(func(driver any) error {
		conn, ok := driver.(*stdlib.Conn)
		if !ok {
			return errors.New("数据库连接不支持 COPY")
		}
		result, err := copy(conn.Conn().PgConn())
		rows = result.RowsAffected()
		return err
	})
	return rows, err
}

type migrationCopyWriter struct {
	io.Writer
	count *migrationCounter
}

func (w migrationCopyWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.count.add(n)
	return n, err
}
