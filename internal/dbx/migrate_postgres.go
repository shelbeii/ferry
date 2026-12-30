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
	sourceID, targetID := src.connID(ctx, sc), dst.connID(ctx, dc)
	stop := context.AfterFunc(ctx, func() {
		go dst.stopStmt(o.TargetDB, targetID)
		go src.stopStmt(srcDB, sourceID)
	})
	defer stop()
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
	// 现有独立序列的覆盖必须与数据一同提交。否则取消后无法区分用户保留的
	// 序列进度和上次失败遗留的进度，跳过重试也不能安全地重置它。
	if canParallel && o.Whole && o.IfExists != "skip" && slices.ContainsFunc(schema.sequences, func(s pgSeq) bool { return s.dep == "" && schema.existingSeqs[s.reg()] }) {
		canParallel = false
	}
	if canParallel {
		var snapshotID string
		if err := source.QueryRowContext(ctx, "SELECT pg_export_snapshot()").Scan(&snapshotID); err != nil {
			return fail(err)
		}
		// 新建共享序列必须随建表事务一起初始化，否则并行复制完成后中断，
		// 跳过重试会保留尚未初始化的序列。
		owned := make(map[MigrationTable][]pgSeq)
		var shared []pgSeq
		for _, seq := range schema.sequences {
			if seq.dep == "" {
				shared = append(shared, seq)
				continue
			}
			table := MigrationTable{Schema: seq.ownSchema, Name: seq.ownTable}
			owned[table] = append(owned[table], seq)
		}
		if err := restorePGMigrationSequences(ctx, source, target, shared, schema.existingSeqs, p, o); err != nil {
			return fail(err)
		}
		if err := target.Commit(); err != nil {
			return fail(err)
		}
		result.Created = created
		if err := pgMigrationParallel(ctx, src, srcDB, dst, o, snapshotID, toCopy, result, progress, count, owned, schema.existingSeqs, p); err != nil {
			if len(created) > 0 {
				return fail(fmt.Errorf("%w（目标端已创建 %d 张未加索引/约束的表，重试时选择跳过或覆盖非空表可自动补齐索引与约束）", err, len(created)))
			}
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
		if err := schema.finish(ctx, postTx, ignoreExists); err != nil {
			return fail(err)
		}
		result.Phase = "提交"
		if err := postTx.Commit(); err != nil {
			return fail(fmt.Errorf("确认目标库状态后再重试：%w", err))
		}
		result.Phase = "完成"
		return result, nil
	}

	covered := make(map[MigrationTable]bool, len(toCopy))
	hasReplace := false
	for _, t := range toCopy {
		covered[t.MigrationTable] = true
		hasReplace = hasReplace || (!t.Create && t.Replace)
	}
	prepTarget := func(t migrationTableCheck) error { return preparePGCopy(ctx, target, o.TargetDB, t, covered) }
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
	if err := schema.finish(ctx, target, ignoreExists); err != nil {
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

// 覆盖前在同一事务锁内核对实际依赖。只有本事务一起复制的子表可以被覆盖。
func preparePGCopy(ctx context.Context, tx *sql.Tx, db string, t migrationTableCheck, covered map[MigrationTable]bool) error {
	name := t.sqlName(Postgres)
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+name+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return err
	}
	if err := migrationExistingTriggers(ctx, tx, Postgres, db, t.MigrationTable); err != nil {
		return err
	}
	if !t.Replace {
		return migrationTableEmpty(ctx, tx, t.MigrationTable, Postgres, false)
	}
	rows, err := tx.QueryContext(ctx, `SELECT n.nspname,c.relname FROM pg_constraint fk
 JOIN pg_class c ON c.oid=fk.conrelid JOIN pg_namespace n ON n.oid=c.relnamespace
 WHERE fk.contype='f' AND fk.conrelid<>fk.confrelid AND fk.confrelid=$1::regclass`, name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var child MigrationTable
		if err := rows.Scan(&child.Schema, &child.Name); err != nil {
			return err
		}
		if !covered[child] {
			return fmt.Errorf("目标表 %s 存在未纳入本次覆盖事务的外键引用表 %s，请重新检查迁移计划", t.String(), child.String())
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM "+name)
	return err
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
	case "42P07", "42723", "42P06": // duplicate_table, duplicate_function, duplicate_schema（ENUM 与触发器已精准比对并跳过，不再静默吞掉 42710 duplicate_object）
		return true
	}
	return false
}

func pgMigrationParallel(ctx context.Context, src *Client, srcDB string, dst *Client, o MigrationOptions, snapshotID string, toCopy []migrationTableCheck, result *MigrationResult, progress *migrationProgress, count *migrationCounter, owned map[MigrationTable][]pgSeq, existingSeqs map[string]bool, p *MigrationPlan) error {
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
			wSrcStop := src.withCancelStop(runCtx, srcDB, wSrc)
			defer wSrcStop()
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
			wDstStop := dst.withCancelStop(runCtx, o.TargetDB, wDst)
			defer wDstStop()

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
						if err := preparePGCopy(runCtx, dstTx, o.TargetDB, t, nil); err != nil {
							return err
						}
					}
					n, err := pgMigrationCopy(runCtx, wSrc, wDst, t.source, count)
					if err != nil {
						return err
					}
					if err := restorePGMigrationSequences(runCtx, srcTx, dstTx, owned[t.MigrationTable], existingSeqs, p, o); err != nil {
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

// 必须补齐的索引和约束已逐表比对过，不能再按“同名对象已存在”跳过。
func (d pgMigrationDefinition) finish(ctx context.Context, tx *sql.Tx, ignoreExists bool) error {
	for _, stmt := range d.keys {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("恢复索引或约束失败：%w", err)
		}
	}
	if err := pgMigrationExecDDL(ctx, tx, d.after, ignoreExists); err != nil {
		return err
	}
	for _, check := range d.verify {
		got, err := pgMigrationObjects(ctx, tx, check.table)
		if err != nil {
			return err
		}
		missing, conflicts := pgDiffMigrationObjects(check.want, got)
		if len(missing) > 0 || len(conflicts) > 0 {
			return fmt.Errorf("目标表 %s 约束或索引复核失败，缺少 %d 项，冲突 %v", check.table.String(), len(missing), conflicts)
		}
	}
	return nil
}

type pgKeyCheck struct {
	table MigrationTable
	want  []pgMigrationObj
}
type pgMigrationDefinition struct {
	keys          []string
	verify        []pgKeyCheck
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

type pgTriggerInfo struct {
	name    string
	def     string
	enabled string
}

func readPGTriggers(ctx context.Context, q migrationQueryer, reg string) ([]pgTriggerInfo, error) {
	rows, err := q.QueryContext(ctx, `SELECT tgname, pg_get_triggerdef(oid, true), tgenabled::text FROM pg_trigger WHERE tgrelid = $1::regclass AND NOT tgisinternal ORDER BY tgname`, reg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pgTriggerInfo
	for rows.Next() {
		var trg pgTriggerInfo
		if err := rows.Scan(&trg.name, &trg.def, &trg.enabled); err != nil {
			return nil, err
		}
		out = append(out, trg)
	}
	return out, rows.Err()
}

// diffPGTriggersForRelation 比对源端与目标端同一表/视图上的非内部触发器：
// 同名异义、tgenabled 不一致或目标端存在多余触发器时立即报错；完全一致则跳过，仅返回需补建的缺失触发器。
func diffPGTriggersForRelation(ctx context.Context, src, dst migrationQueryer, ti *TableInfo) ([]pgTriggerInfo, error) {
	reg := TableName(Postgres, "", ti.Schema, ti.Name)
	srcTrgs, err := readPGTriggers(ctx, src, reg)
	if err != nil {
		return nil, err
	}
	var dstExists bool
	if err := dst.QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL", reg).Scan(&dstExists); err != nil {
		return nil, err
	}
	if !dstExists {
		return srcTrgs, nil
	}
	dstTrgs, err := readPGTriggers(ctx, dst, reg)
	if err != nil {
		return nil, err
	}
	if len(dstTrgs) == 0 {
		return srcTrgs, nil
	}
	dstByName := make(map[string]pgTriggerInfo, len(dstTrgs))
	for _, dt := range dstTrgs {
		dstByName[dt.name] = dt
	}
	srcByName := make(map[string]bool, len(srcTrgs))
	var missing []pgTriggerInfo
	for _, st := range srcTrgs {
		srcByName[st.name] = true
		if dt, ok := dstByName[st.name]; ok {
			if dt.def != st.def || dt.enabled != st.enabled {
				return nil, fmt.Errorf("目标对象 %s.%s 的触发器 %s 定义或状态与源库不一致，请核对后再迁移", ti.Schema, ti.Name, st.name)
			}
			continue
		}
		missing = append(missing, st)
	}
	for _, dt := range dstTrgs {
		if !srcByName[dt.name] {
			return nil, fmt.Errorf("目标对象 %s.%s 存在源库没有的触发器 %s，请核对后再迁移", ti.Schema, ti.Name, dt.name)
		}
	}
	return missing, nil
}

// 仅对类型和定义相同的目标对象允许幂等重试，避免在复制后静默沿用旧逻辑。
// 返回目标端已存在且定义完全一致的 ENUM 名称集合，供建表阶段跳过重建而非吞掉 42710。
func checkPGProgramConflicts(ctx context.Context, src, dst migrationQueryer, schema string) (map[string]bool, error) {
	const objects = `SELECT 'routine', p.proname, oidvectortypes(p.proargtypes), pg_get_functiondef(p.oid)
 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
 WHERE n.nspname=$1 AND p.prokind IN ('f','p')
 AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid='pg_proc'::regclass AND d.objid=p.oid AND d.deptype='e')
 UNION ALL
 SELECT 'relation', c.relname, '', CASE WHEN c.relkind IN ('v','m') THEN
 c.relkind::text || c.relispopulated::text || COALESCE(c.reloptions::text,'') || pg_get_viewdef(c.oid,false) ELSE '' END
 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1`
	type objectKey struct{ kind, name, args string }
	existing := map[objectKey]string{}
	for _, q := range []migrationQueryer{dst, src} {
		rows, err := q.QueryContext(ctx, objects, schema)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k objectKey
			var def string
			if err := rows.Scan(&k.kind, &k.name, &k.args, &def); err != nil {
				rows.Close()
				return nil, err
			}
			if q == dst {
				existing[k] = def
				continue
			}
			if prev, ok := existing[k]; ok && def != "" && def != prev {
				rows.Close()
				return nil, fmt.Errorf("目标库同名视图或函数 %s.%s (%s) 定义冲突，请核对后再迁移", schema, k.name, k.args)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()
	}
	// 比对 ENUM 类型：检查目标同模式同名类型是否为 ENUM 且标签及顺序完全一致。
	srcEnums := map[string]string{}
	var enumNames []string
	erows, err := src.QueryContext(ctx, `SELECT t.typname, COALESCE(string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder), '')
		FROM pg_type t
		JOIN pg_namespace n ON n.oid = t.typnamespace
		LEFT JOIN pg_enum e ON e.enumtypid = t.oid
		WHERE n.nspname = $1 AND t.typtype = 'e'
		GROUP BY t.oid, t.typname
		ORDER BY t.typname`, schema)
	if err != nil {
		return nil, err
	}
	for erows.Next() {
		var name, labels string
		if err := erows.Scan(&name, &labels); err != nil {
			erows.Close()
			return nil, err
		}
		srcEnums[name] = labels
		enumNames = append(enumNames, name)
	}
	if err := erows.Err(); err != nil {
		erows.Close()
		return nil, err
	}
	erows.Close()
	matchingEnums := map[string]bool{}
	if len(enumNames) > 0 {
		drows, err := dst.QueryContext(ctx, `SELECT t.typname, t.typtype::text, COALESCE(string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder), '')
			FROM pg_type t
			JOIN pg_namespace n ON n.oid = t.typnamespace
			LEFT JOIN pg_enum e ON e.enumtypid = t.oid
			WHERE n.nspname = $1 AND t.typname = ANY($2::text[])
			GROUP BY t.oid, t.typname, t.typtype`, schema, enumNames)
		if err != nil {
			return nil, err
		}
		for drows.Next() {
			var name, typType, labels string
			if err := drows.Scan(&name, &typType, &labels); err != nil {
				drows.Close()
				return nil, err
			}
			if typType != "e" || labels != srcEnums[name] {
				drows.Close()
				return nil, fmt.Errorf("目标类型 %s.%s 与源枚举不兼容", schema, name)
			}
			matchingEnums[name] = true
		}
		if err := drows.Err(); err != nil {
			drows.Close()
			return nil, err
		}
		drows.Close()
	}
	return matchingEnums, nil
}

// checkPGWholeConflicts 在整库 replace/skip 预检阶段提前核验函数、视图、ENUM 与触发器冲突。
func (p *MigrationPlan) checkPGWholeConflicts(ctx context.Context, sdb, ddb *sql.DB) error {
	srcTx, err := sdb.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer srcTx.Rollback()
	dstTx, err := ddb.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer dstTx.Rollback()
	for _, tx := range []*sql.Tx{srcTx, dstTx} {
		if _, err := tx.ExecContext(ctx, "SET LOCAL search_path = public, pg_catalog"); err != nil {
			return err
		}
	}
	rows, err := srcTx.QueryContext(ctx, `SELECT nspname FROM pg_namespace WHERE nspname NOT LIKE 'pg\_%' AND nspname <> 'information_schema' ORDER BY 1`)
	if err != nil {
		return err
	}
	schemas, err := readMigrationStrings(rows)
	if err != nil {
		return err
	}
	for _, s := range schemas {
		var exists bool
		if err := dstTx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)", s).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		if _, err := checkPGProgramConflicts(ctx, srcTx, dstTx, s); err != nil {
			return err
		}
	}
	for _, t := range p.checks {
		if t.Create {
			continue
		}
		if _, err := diffPGTriggersForRelation(ctx, srcTx, dstTx, t.source); err != nil {
			return err
		}
	}
	for _, v := range p.views {
		if _, err := diffPGTriggersForRelation(ctx, srcTx, dstTx, v); err != nil {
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
			var matchingEnums map[string]bool
			if exists && (o.IfExists == "replace" || o.IfExists == "skip") {
				var err error
				matchingEnums, err = checkPGProgramConflicts(ctx, src, dst, s)
				if err != nil {
					return pgMigrationDefinition{}, err
				}
			}
			if err := d.pgEnumsExcluding(s, matchingEnums); err != nil {
				return pgMigrationDefinition{}, err
			}
		}
	}
	for _, e := range p.pgEnums {
		d.printf("CREATE TYPE %s AS ENUM (%s);\n", TableName(Postgres, "", e.schema, e.name), e.labels)
	}
	allTables := make([]*TableInfo, 0, len(p.checks))
	for _, t := range p.checks {
		allTables = append(allTables, t.source)
	}
	seqs, err := d.pgSequences(schemas, allTables)
	if err != nil {
		return pgMigrationDefinition{}, err
	}
	// 指定表迁移可能引用其他模式下的独立序列或 OWNED BY 序列，必须补齐其模式并纳入已有序列检测。
	for _, s := range seqs {
		if !slices.Contains(schemas, s.schema) {
			schemas = append(schemas, s.schema)
			var exists bool
			if err := dst.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)", s.schema).Scan(&exists); err != nil {
				return pgMigrationDefinition{}, err
			}
			if !exists {
				d.printf("CREATE SCHEMA IF NOT EXISTS %s;\n", Quote(Postgres, s.schema))
			}
		}
	}
	existingSeqs, err := pgExistingSequences(ctx, dst, schemas)
	if err != nil {
		return pgMigrationDefinition{}, err
	}
	identity := make(map[string]map[string]string)
	for _, s := range seqs {
		if s.dep == "i" {
			key := s.ownSchema + "\x00" + s.ownTable
			if identity[key] == nil {
				identity[key] = make(map[string]string)
			}
			identity[key][s.col] = s.options()
			continue
		}
		if migrationSkipsPGSequence(p, s) {
			continue
		}
		if s.dep == "" {
			if o.DataOnly || existingSeqs[s.reg()] {
				continue
			}
		} else if !migrationCreatesPGSequence(p, s) {
			continue
		}
		d.printf("CREATE SEQUENCE %s AS %s %s;\n", s.reg(), s.typ, s.options())
	}
	var postFuncs []pgFuncEntry
	if o.Whole {
		rowTypes := map[string]bool{}
		for _, t := range append(allTables, p.views...) {
			rowTypes[t.Schema+"\x00"+t.Name] = true
		}
		// SQL functions may depend on tables created later in this transaction.
		d.printf("SET LOCAL check_function_bodies = off;\n")
		for _, s := range schemas {
			pre, delayed, err := d.collectPGFunctions(s, rowTypes)
			if err != nil {
				return pgMigrationDefinition{}, err
			}
			for _, fn := range pre {
				d.printf("%s;\n", strings.TrimRight(strings.TrimSpace(fn.def), ";"))
			}
			postFuncs = append(postFuncs, delayed...)
		}
		if err := migrationNotes(d); err != nil {
			return pgMigrationDefinition{}, err
		}
	}
	var keys, foreign []string
	var verify []pgKeyCheck
	var reserved []string
	var seqOwned []string
	for _, t := range p.checks {
		if t.Create {
			create := *t.source
			create.Indexes, create.PrimaryKey, create.Foreign = nil, nil, nil
			create.pkDef, create.PKName, create.checks = "", "", nil
			d.printf("%s\n", pgDDLWithIdentity(&create, nil, identity[t.Schema+"\x00"+t.Name]))
			for _, s := range seqs {
				if s.dep == "a" && s.ownSchema == t.Schema && s.ownTable == t.Name {
					seqOwned = append(seqOwned, fmt.Sprintf("ALTER SEQUENCE %s OWNED BY %s.%s;",
						s.reg(), TableName(Postgres, "", s.ownSchema, s.ownTable), Quote(Postgres, s.col)))
				}
			}
		} else if o.DataOnly {
			continue
		}
		srcObjs, err := pgMigrationObjects(ctx, src, t.MigrationTable)
		if err != nil {
			return pgMigrationDefinition{}, err
		}
		missing := srcObjs
		if !t.Create {
			dstObjs, err := pgMigrationObjects(ctx, dst, t.MigrationTable)
			if err != nil {
				return pgMigrationDefinition{}, err
			}
			var conflicts []string
			missing, conflicts = pgDiffMigrationObjects(srcObjs, dstObjs)
			if len(conflicts) > 0 {
				return pgMigrationDefinition{}, fmt.Errorf("目标表 %s 的约束或索引与源表存在不明确差异，已中止以免改写已有结构：%s", t.String(), strings.Join(conflicts, "；"))
			}
		}
		verify = append(verify, pgKeyCheck{t.MigrationTable, srcObjs})
		for _, obj := range missing {
			if obj.contype == "f" {
				foreign = append(foreign, obj.cmd)
			} else {
				if obj.phase == 1 || obj.contype == "p" || obj.contype == "u" || obj.contype == "x" {
					reserved = append(reserved, TableName(Postgres, "", t.Schema, obj.name))
				}
				keys = append(keys, obj.cmd)
			}
		}
	}
	for _, stmt := range seqOwned {
		d.printf("%s\n", stmt)
	}
	if len(reserved) > 0 {
		var inUse string
		err := dst.QueryRowContext(ctx, `SELECT n FROM unnest($1::text[]) AS t(n) WHERE to_regclass(n) IS NOT NULL LIMIT 1`, reserved).Scan(&inUse)
		if err == nil {
			return pgMigrationDefinition{}, fmt.Errorf("目标库的索引或关系名 %s 已被其他对象占用，无法恢复约束", inUse)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return pgMigrationDefinition{}, err
		}
	}
	if o.Whole {
		views, err := pgViewOrder(ctx, src, p.views)
		if err != nil {
			return pgMigrationDefinition{}, err
		}
		for i, batch := range pgRowFunctionsByView(postFuncs, views) {
			for _, fn := range batch {
				post.printf("%s;\n", strings.TrimRight(strings.TrimSpace(fn.def), ";"))
			}
			if i == len(views) {
				break
			}
			view := views[i]
			post.printf("%s;\n", strings.TrimRight(strings.TrimSpace(view.DDL), ";"))
			if o.IfExists == "replace" && !view.unpopulated && pgViewWord(view) == "MATERIALIZED VIEW" {
				post.printf("REFRESH MATERIALIZED VIEW %s;\n", TableName(Postgres, "", view.Schema, view.Name))
			}
		}
		triggerObjs := append(append([]*TableInfo(nil), allTables...), p.views...)
		if o.IfExists == "replace" || o.IfExists == "skip" {
			for _, ti := range triggerObjs {
				missingTrgs, err := diffPGTriggersForRelation(ctx, src, dst, ti)
				if err != nil {
					return pgMigrationDefinition{}, err
				}
				for _, trg := range missingTrgs {
					post.writePGTrigger(ti, trg)
				}
			}
		} else {
			if err := post.pgTriggers(triggerObjs); err != nil {
				return pgMigrationDefinition{}, err
			}
		}
		if err := migrationNotes(post); err != nil {
			return pgMigrationDefinition{}, err
		}
	}
	return pgMigrationDefinition{before: before.String(), after: after.String(), sequences: seqs, existingSeqs: existingSeqs, keys: append(keys, foreign...), verify: verify}, nil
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

type pgMigrationObj struct {
	phase   int
	contype string
	name    string
	def     string
	cmd     string
}

func pgMigrationObjects(ctx context.Context, q migrationQueryer, t MigrationTable) ([]pgMigrationObj, error) {
	reg := t.sqlName(Postgres)
	rows, err := q.QueryContext(ctx, `SELECT phase, contype, name, def, command FROM (
		SELECT 0 AS phase, contype::text AS contype, conname AS name, pg_get_constraintdef(oid) AS def,
			'ALTER TABLE ' || $2 || ' ADD CONSTRAINT ' || quote_ident(conname) || ' ' || pg_get_constraintdef(oid) AS command
		FROM pg_constraint WHERE conrelid = $1::regclass AND contype IN ('p','u','c','x','f')
		UNION ALL SELECT 1, '', c.relname, pg_get_indexdef(i.indexrelid), pg_get_indexdef(i.indexrelid)
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE i.indrelid = $1::regclass AND i.indisvalid AND NOT EXISTS (
			SELECT 1 FROM pg_constraint con WHERE con.conrelid = i.indrelid AND con.conindid = i.indexrelid AND con.contype IN ('p','u','x'))
	) d ORDER BY phase, name`, reg, reg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pgMigrationObj
	for rows.Next() {
		var obj pgMigrationObj
		if err := rows.Scan(&obj.phase, &obj.contype, &obj.name, &obj.def, &obj.cmd); err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	return out, rows.Err()
}

// 只忽略索引名和词法单元之间的空白。引号里的空格参与判等。
func pgNormalizeIndexDef(def string) string {
	var parts []string
	for _, tok := range lexSQL(Postgres, def) {
		if tok.Kind != tokSpace {
			parts = append(parts, tok.Text)
		}
	}
	idx := 1
	if len(parts) > 1 && parts[1] == "UNIQUE" {
		idx++
	}
	if len(parts) > idx+2 && parts[0] == "CREATE" && parts[idx] == "INDEX" && parts[idx+2] == "ON" {
		parts = append(parts[:idx+1], parts[idx+2:]...)
	}
	return strings.Join(parts, " ")
}

func pgDiffMigrationObjects(srcObjs, dstObjs []pgMigrationObj) (missing []pgMigrationObj, conflicts []string) {
	var dstPK *pgMigrationObj
	dstConByName := make(map[string]pgMigrationObj, len(dstObjs))
	dstConByDef := make(map[string]pgMigrationObj, len(dstObjs))
	dstIdxByName := make(map[string]pgMigrationObj, len(dstObjs))
	dstIdxByDef := make(map[string]pgMigrationObj, len(dstObjs))
	matchedDst := make(map[int]bool, len(dstObjs))
	dstIndexOf := make(map[string]int, len(dstObjs))

	for i, d := range dstObjs {
		if d.phase == 0 {
			if d.contype == "p" {
				cp := d
				dstPK = &cp
			}
			dstConByName[d.name] = d
			dstConByDef[d.contype+"\x00"+d.def] = d
			dstIndexOf["c\x00"+d.name] = i
			dstIndexOf["cd\x00"+d.contype+"\x00"+d.def] = i
		} else {
			norm := pgNormalizeIndexDef(d.def)
			dstIdxByName[d.name] = d
			dstIdxByDef[norm] = d
			dstIndexOf["i\x00"+d.name] = i
			dstIndexOf["id\x00"+norm] = i
		}
	}

	for _, s := range srcObjs {
		if s.phase == 0 {
			if s.contype == "p" && dstPK != nil {
				if idx, ok := dstIndexOf["c\x00"+dstPK.name]; ok {
					matchedDst[idx] = true
				}
				if dstPK.def != s.def {
					conflicts = append(conflicts, fmt.Sprintf("主键定义不一致（源：%s；目标：%s）", s.def, dstPK.def))
				}
				continue
			}
			if d, ok := dstConByName[s.name]; ok {
				if idx, ok2 := dstIndexOf["c\x00"+d.name]; ok2 {
					matchedDst[idx] = true
				}
				if d.contype != s.contype || d.def != s.def {
					conflicts = append(conflicts, fmt.Sprintf("约束 %s 定义不一致（源：%s；目标：%s）", s.name, s.def, d.def))
				}
				continue
			}
			if d, ok := dstConByDef[s.contype+"\x00"+s.def]; ok {
				if idx, ok2 := dstIndexOf["c\x00"+d.name]; ok2 {
					matchedDst[idx] = true
				}
				continue
			}
			missing = append(missing, s)
			continue
		}
		norm := pgNormalizeIndexDef(s.def)
		if d, ok := dstIdxByName[s.name]; ok {
			if idx, ok2 := dstIndexOf["i\x00"+d.name]; ok2 {
				matchedDst[idx] = true
			}
			if pgNormalizeIndexDef(d.def) != norm {
				conflicts = append(conflicts, fmt.Sprintf("索引 %s 定义不一致（源：%s；目标：%s）", s.name, s.def, d.def))
			}
			continue
		}
		if d, ok := dstIdxByDef[norm]; ok {
			if idx, ok2 := dstIndexOf["i\x00"+d.name]; ok2 {
				matchedDst[idx] = true
			}
			continue
		}
		missing = append(missing, s)
	}

	for i, d := range dstObjs {
		if matchedDst[i] {
			continue
		}
		if d.phase == 0 {
			conflicts = append(conflicts, fmt.Sprintf("目标表存在源表没有的约束 %s（%s）", d.name, d.def))
		} else {
			conflicts = append(conflicts, fmt.Sprintf("目标表存在源表没有的索引 %s", d.name))
		}
	}
	return missing, conflicts
}

func pgMigrationConstraints(ctx context.Context, src *sql.Tx, t MigrationTable) ([]string, error) {
	objs, err := pgMigrationObjects(ctx, src, t)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(objs))
	for _, obj := range objs {
		out = append(out, obj.cmd)
	}
	return out, nil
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
		skipped := migrationSkipsPGSequence(p, s)
		// RESTART WITH 同样会令 is_called=false，不能用它推断迁移中断。
		if skipped {
			continue
		}
		created := migrationCreatesPGSequence(p, s)
		if s.dep == "" {
			created = !existingSeqs[s.reg()]
			if !o.Whole && !created {
				// 指定表迁移仅初始化新建的独立序列，不回拨目标库已有独立序列。
				continue
			}
			if !created && o.IfExists == "skip" {
				continue
			}
		}
		var last string
		var called bool
		if err := src.QueryRowContext(ctx, "SELECT last_value::text, is_called FROM "+s.reg()).Scan(&last, &called); err != nil {
			return err
		}
		reg := s.reg()
		if s.dep != "" {
			table := TableName(Postgres, "", s.ownSchema, s.ownTable)
			var err error
			reg, err = pgMigrationSequenceName(ctx, dest, table, s.col)
			if err != nil && s.dep == "a" && existingSeqs[s.reg()] {
				// 兼容旧版或并行中断后遗留的未绑定 SERIAL 序列：先补齐 OWNED BY 再重查。
				if _, aerr := dest.ExecContext(ctx, "ALTER SEQUENCE "+s.reg()+" OWNED BY "+table+"."+Quote(Postgres, s.col)); aerr != nil {
					return aerr
				}
				reg, err = pgMigrationSequenceName(ctx, dest, table, s.col)
			}
			if err != nil {
				return err
			}
		}
		// 对 identity 序列，将参数选项与 RESTART / RESTART WITH 合并为单条 ALTER SEQUENCE，
		// 避免递减（MAXVALUE < 1）或 MINVALUE > 1 序列在中间态触发边界校验报错。
		if created {
			// 并行迁移的建表阶段已提交，序列可能在事务之前就存在。
			alter := "ALTER SEQUENCE " + reg + " RESTART"
			if s.dep == "i" {
				alter = "ALTER SEQUENCE " + reg + " " + s.options() + " RESTART"
			}
			if _, err := dest.ExecContext(ctx, alter); err != nil {
				return err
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
		alter := "ALTER SEQUENCE " + reg + " RESTART WITH " + next
		if s.dep == "i" {
			alter = "ALTER SEQUENCE " + reg + " " + s.options() + " RESTART WITH " + next
		}
		if _, err := dest.ExecContext(ctx, alter); err != nil {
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
