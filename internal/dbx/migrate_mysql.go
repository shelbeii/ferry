package dbx

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/go-sql-driver/mysql"
)

func migrateMySQL(ctx context.Context, sc, dc *sql.Conn, src *Client, srcDB string, dst *Client, o MigrationOptions, p *MigrationPlan, progress *migrationProgress) (*MigrationResult, error) {
	result := &MigrationResult{Phase: "准备"}
	fail := func(err error) (*MigrationResult, error) { return result, &migrationError{*result, err} }
	for _, c := range []*sql.Conn{sc, dc} {
		if _, err := c.ExecContext(ctx, "SET SESSION time_zone = '+00:00'"); err != nil {
			return fail(err)
		}
	}
	_, err := dc.ExecContext(ctx, `SET SESSION sql_mode = CONCAT_WS(',', NULLIF(@@session.sql_mode, ''), 'NO_AUTO_VALUE_ON_ZERO', 'STRICT_ALL_TABLES')`)
	if err != nil {
		return fail(err)
	}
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
	if o.Whole && (o.IfExists == "" || o.IfExists == "fail") {
		if err := checkMigrationEmpty(ctx, dc, MySQL, o.TargetDB); err != nil {
			return fail(err)
		}
	}
	objects, err := mySQLMigrationObjects(ctx, source, dc, srcDB, o, p)
	if err != nil {
		return fail(err)
	}
	var toCopy []migrationTableCheck
	for _, t := range p.checks {
		if t.Skip {
			// 跳过的表从未写入，即使后续建表失败也要保留在结果里。
			result.Skipped = append(result.Skipped, t.MigrationTable)
			continue
		}
		toCopy = append(toCopy, t)
	}
	if !o.DataOnly {
		if err := checkMySQLForeignOwners(ctx, dc, srcDB, o.TargetDB, p.checks); err != nil {
			return fail(err)
		}
	}
	var foreign []string
	result.Phase = "建表"
	progress.step("准备目标表")
	keepEagerFK := func(ref string) bool {
		return ref != "" && !mySQLFKTargetCovered(ref, p.checks)
	}
	for _, t := range p.checks {
		if t.Create {
			result.Table = &t.MigrationTable
			ddl, constraints := mySQLMigrationTableDDLFor(t.source, keepEagerFK)
			if _, err := dc.ExecContext(ctx, mysqlMigrationSchemaName(ddl, srcDB, o.TargetDB)); err != nil {
				return fail(fmt.Errorf("%s：%w", t.String(), err))
			}
			result.Created = append(result.Created, t.MigrationTable)
			foreign = append(foreign, constraints...)
			continue
		}
		if o.DataOnly {
			continue
		}
		// 目标表已存在（例如上次串行/并行迁移中途失败遗留的无外键表，含跳过表）：先比对结构差异，再补齐缺失外键。
		missingFKs, conflicts := mySQLCompareExistingTable(t.source, t.target, srcDB, o.TargetDB)
		if len(conflicts) > 0 {
			return fail(fmt.Errorf("目标表 %s 的约束或索引与源表存在不明确差异，已中止以免改写已有结构：%s", t.String(), strings.Join(conflicts, "；")))
		}
		if t.Skip {
			foreign = append(foreign, missingFKs...)
			continue
		}
		// 指向“目标库已存在且本次不修改（父表 Skip 或未选中）”的外键必须在复制数据前补齐，
		// 使 InnoDB 在数据写入事务内实时校验外键，避免写入孤儿行。
		result.Table = &t.MigrationTable
		for _, stmt := range missingFKs {
			if keepEagerFK(parseMySQLFKRefTable(stmt)) {
				if _, err := dc.ExecContext(ctx, mysqlMigrationSchemaName(stmt, srcDB, o.TargetDB)); err != nil {
					return fail(fmt.Errorf("补齐表 %s 外键失败：%w", t.String(), err))
				}
				continue
			}
			foreign = append(foreign, stmt)
		}
	}
	count := progress.counter()
	dependent := hasExistingTableDeps(toCopy)
	if dependent && slices.ContainsFunc(toCopy, func(t migrationTableCheck) bool { return t.Replace }) {
		if err := mySQLReplaceGroup(ctx, source, dc, toCopy, o.TargetDB, p.Method, progress, count, result); err != nil {
			return fail(err)
		}
	} else if o.Concurrency > 1 && len(toCopy) > 1 && !dependent {
		if err := mySQLMigrationParallel(ctx, src, srcDB, dst, o, p.Method, toCopy, result, progress, count); err != nil {
			return fail(err)
		}
	} else {
		for _, t := range toCopy {
			result.Phase, result.Table = "复制数据", &t.MigrationTable
			progress.step("复制 " + t.String())
			n, err := mySQLMigrationTable(ctx, source, dc, t.source, o.TargetDB, p.Method, t.Replace, count)
			if err != nil {
				return fail(fmt.Errorf("%s：%w", t.String(), err))
			}
			result.Completed = append(result.Completed, t.MigrationTable)
			result.Rows += n
		}
	}
	count.flush()
	result.Phase, result.Table = "恢复外键和其他对象", nil
	progress.step("恢复外键和其他对象")
	for _, stmt := range foreign {
		if _, err := dc.ExecContext(ctx, mysqlMigrationSchemaName(stmt, srcDB, o.TargetDB)); err != nil {
			return fail(fmt.Errorf("恢复外键失败：%w", err))
		}
	}
	if !o.DataOnly {
		for _, t := range p.checks {
			_, want := mySQLTableKeyLines(t.source)
			if len(want) == 0 {
				continue
			}
			ddl, err := mysqlShowCreate(ctx, dc, "SHOW CREATE TABLE "+Quote(MySQL, t.Name))
			if err != nil {
				return fail(err)
			}
			missing, conflicts := mySQLCompareExistingTable(t.source, &TableInfo{Name: t.Name, DDL: ddl}, srcDB, o.TargetDB)
			if len(missing) > 0 || len(conflicts) > 0 {
				return fail(fmt.Errorf("目标表 %s 外键复核失败，缺少 %d 项，冲突 %v", t.Name, len(missing), conflicts))
			}
		}
	}
	for _, stmt := range objects {
		if _, err := dc.ExecContext(ctx, mysqlMigrationSchemaName(stmt, srcDB, o.TargetDB)); err != nil {
			return fail(err)
		}
	}
	result.Phase = "完成"
	return result, nil
}

// MySQL 外键名在库级唯一，必须在建表和覆盖已有数据之前检查归属。
func checkMySQLForeignOwners(ctx context.Context, dc *sql.Conn, srcDB, db string, checks []migrationTableCheck) error {
	wanted := map[string]string{}
	for _, t := range checks {
		_, keys := mySQLTableKeyLines(t.source)
		if !t.Create {
			keys, _ = mySQLCompareExistingTable(t.source, t.target, srcDB, db)
		}
		for _, key := range keys {
			name, _ := mySQLFKSignature(key)
			if name != "" {
				wanted[strings.ToLower(name)] = t.Name
			}
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	rows, err := dc.QueryContext(ctx, `SELECT CONSTRAINT_NAME,TABLE_NAME FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA=?`, db)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, owner string
		if err := rows.Scan(&name, &owner); err != nil {
			return err
		}
		if table, ok := wanted[strings.ToLower(name)]; ok {
			return fmt.Errorf("目标库外键名 %s 已被表 %s 占用，无法为 %s 恢复外键", name, owner, table)
		}
	}
	return rows.Err()
}

func hasExistingTableDeps(checks []migrationTableCheck) bool {
	in := make(map[MigrationTable]bool, len(checks))
	for _, t := range checks {
		in[t.MigrationTable] = true
	}
	for _, t := range checks {
		if t.Create {
			continue
		}
		for _, dep := range t.existingDepends {
			if in[dep] {
				return true
			}
		}
	}
	return false
}

// 仅复用同类且定义相同的对象。触发器的 SHOW CREATE 同时包含所属表。
func reuseMySQLObject(ctx context.Context, dst migrationQueryer, srcDB, dstDB, kind, name, definition string) (bool, error) {
	col := map[string]string{"VIEW": "Create View", "TRIGGER": "SQL Original Statement", "FUNCTION": "Create Function", "PROCEDURE": "Create Procedure"}[kind]
	actual, err := mysqlObjectDefinition(ctx, dst, "SHOW CREATE "+kind+" "+TableName(MySQL, dstDB, "", name), col)
	if err != nil {
		var me *mysql.MySQLError
		if errors.As(err, &me) && (me.Number == 1146 || me.Number == 1360 || me.Number == 1305) {
			return false, nil
		}
		return false, err
	}
	want := mysqlMigrationSchemaName(stripMySQLDefiner(definition), srcDB, dstDB)
	if actual == "" || strings.TrimSpace(stripMySQLDefiner(actual)) != strings.TrimSpace(want) {
		return false, fmt.Errorf("目标库已有同名 %s %s，定义或所属表与源库不同", kind, name)
	}
	return true, nil
}

func (p *MigrationPlan) checkMySQLReplaceForeignKeys(ctx context.Context, dst *sql.DB, targetDB string) error {
	replacing := map[string]bool{}
	covered := map[string]bool{}
	for _, c := range p.checks {
		if c.Replace {
			replacing[c.Name] = true
		}
		if !c.Skip {
			covered[c.Name] = true
		}
	}
	if len(replacing) == 0 || targetDB == "" {
		return nil
	}
	rows, err := dst.QueryContext(ctx, `SELECT DISTINCT TABLE_SCHEMA, TABLE_NAME, REFERENCED_TABLE_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE REFERENCED_TABLE_SCHEMA = ? AND REFERENCED_TABLE_NAME IS NOT NULL`, targetDB)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var childSchema, childTable, parentTable string
		if err := rows.Scan(&childSchema, &childTable, &parentTable); err != nil {
			return err
		}
		if replacing[parentTable] && !(childSchema == targetDB && covered[childTable]) {
			ref := childTable
			if childSchema != targetDB {
				ref = childSchema + "." + childTable
			}
			return fmt.Errorf("目标表 %s 存在未纳入覆盖的外键引用表 %s，覆盖清空会破坏外键一致性并产生孤儿行，请一并覆盖或改用跳过模式", parentTable, ref)
		}
	}
	return rows.Err()
}

func mySQLMigrationParallel(ctx context.Context, src *Client, srcDB string, dst *Client, o MigrationOptions, method string, toCopy []migrationTableCheck, result *MigrationResult, progress *migrationProgress, count *migrationCounter) error {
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
			for _, c := range []*sql.Conn{wSrc, wDst} {
				if _, err := c.ExecContext(runCtx, "SET SESSION time_zone = '+00:00'"); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					mu.Unlock()
					return
				}
			}
			if _, err := wDst.ExecContext(runCtx, `SET SESSION sql_mode = CONCAT_WS(',', NULLIF(@@session.sql_mode, ''), 'NO_AUTO_VALUE_ON_ZERO', 'STRICT_ALL_TABLES')`); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
				return
			}
			sID, dID := src.connID(runCtx, wSrc), dst.connID(runCtx, wDst)
			stop := context.AfterFunc(runCtx, func() {
				dst.stopStmt(o.TargetDB, dID)
				src.stopStmt(srcDB, sID)
			})
			defer stop()

			for t := range jobs {
				if runCtx.Err() != nil {
					return
				}
				progress.step("并行复制 " + t.String())
				tx, err := wSrc.BeginTx(runCtx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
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
				n, err := mySQLMigrationTable(runCtx, tx, wDst, t.source, o.TargetDB, method, t.Replace, count)
				_ = tx.Rollback()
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
				mu.Lock()
				result.Completed = append(result.Completed, t.MigrationTable)
				result.Rows += n
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// mySQLFKTargetCovered 判断外键引用的父表是否在本次迁移数据复制范围内（选中且非 Skip）。
// 未在复制范围内的父表（已被 Skip 或未选中但已存在于目标库）应在复制子表前就地保留或补建外键。
func mySQLFKTargetCovered(ref string, checks []migrationTableCheck) bool {
	if ref == "" {
		return false
	}
	for _, c := range checks {
		if c.Name == ref {
			return !c.Skip
		}
	}
	for _, c := range checks {
		if strings.EqualFold(c.Name, ref) {
			return !c.Skip
		}
	}
	return false
}

func mySQLMigrationTableDDL(t *TableInfo) (string, []string) {
	return mySQLMigrationTableDDLFor(t, nil)
}

func mySQLMigrationTableDDLFor(t *TableInfo, keepFK func(ref string) bool) (string, []string) {
	lines := strings.Split(t.DDL, "\n")
	kept := make([]string, 0, len(lines))
	var foreign []string
	for _, line := range lines {
		d := strings.TrimSuffix(strings.TrimSpace(line), ",")
		if strings.HasPrefix(d, "CONSTRAINT ") && strings.Contains(d, " FOREIGN KEY (") {
			if keepFK == nil || !keepFK(parseMySQLFKRefTable(d)) {
				foreign = append(foreign, "ALTER TABLE "+Quote(MySQL, t.Name)+" ADD "+d)
				continue
			}
		}
		if strings.HasPrefix(line, ")") && len(kept) > 0 {
			kept[len(kept)-1] = strings.TrimSuffix(kept[len(kept)-1], ",")
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n"), foreign
}

func mySQLFKSignature(alterStmt string) (name, body string) {
	idx := strings.Index(alterStmt, " ADD CONSTRAINT ")
	if idx < 0 {
		return "", strings.TrimSpace(alterStmt)
	}
	rest := alterStmt[idx+len(" ADD CONSTRAINT "):]
	fkIdx := strings.Index(rest, " FOREIGN KEY (")
	if fkIdx < 0 {
		return "", strings.TrimSpace(rest)
	}
	name = strings.Trim(strings.TrimSpace(rest[:fkIdx]), "`")
	body = strings.Join(strings.Fields(rest[fkIdx:]), " ")
	return name, body
}

func mySQLTableKeyLines(t *TableInfo) (nonFK []string, fks []string) {
	if t == nil {
		return nil, nil
	}
	for _, line := range strings.Split(t.DDL, "\n") {
		d := strings.TrimSuffix(strings.TrimSpace(line), ",")
		switch {
		case strings.HasPrefix(d, "CONSTRAINT ") && strings.Contains(d, " FOREIGN KEY ("):
			fks = append(fks, "ALTER TABLE "+Quote(MySQL, t.Name)+" ADD "+d)
		case strings.HasPrefix(d, "PRIMARY KEY "),
			strings.HasPrefix(d, "UNIQUE KEY "),
			strings.HasPrefix(d, "KEY "),
			strings.HasPrefix(d, "FULLTEXT KEY "),
			strings.HasPrefix(d, "SPATIAL KEY "),
			strings.HasPrefix(d, "CONSTRAINT "):
			nonFK = append(nonFK, strings.Join(strings.Fields(d), " "))
		}
	}
	return nonFK, fks
}

// mySQLFKCols 提取 FOREIGN KEY (`c1`, `c2`) 中的括号列清单（归一化小写）。
func mySQLFKCols(alterStmt string) string {
	idx := strings.Index(alterStmt, " FOREIGN KEY (")
	if idx < 0 {
		return ""
	}
	rest := alterStmt[idx+len(" FOREIGN KEY "):]
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return ""
	}
	return strings.ToLower(strings.Join(strings.Fields(rest[:end+1]), " "))
}

// mySQLCompareExistingTable 比较已有目标表与源表的约束与索引：
// 非外键约束/索引差异、外键同名异义或目标表额外外键视为不明确冲突；仅缺失源表外键（含 InnoDB 随外键自动生成的同名支撑 KEY）允许自动补齐。
func mySQLCompareExistingTable(src, dst *TableInfo, srcDB, targetDB string) (missingFKs []string, conflicts []string) {
	if src == nil {
		return nil, nil
	}
	srcNonFK, srcFKs := mySQLTableKeyLines(src)
	dstNonFK, dstFKs := mySQLTableKeyLines(dst)

	dstByName := make(map[string]string, len(dstFKs))
	dstByBody := make(map[string]string, len(dstFKs))
	matchedDstFK := make(map[string]bool, len(dstFKs))
	for _, fk := range dstFKs {
		name, body := mySQLFKSignature(fk)
		lowName, lowBody := strings.ToLower(name), strings.ToLower(body)
		if lowName != "" {
			dstByName[lowName] = lowBody
		}
		if lowBody != "" {
			dstByBody[lowBody] = lowName
		}
	}
	// 记录本次将自动补齐的外键对应的隐式支撑索引签名：KEY `<fkName>` (<fkCols>)
	autoFKKeys := map[string]bool{}
	for _, fk := range srcFKs {
		rewritten := mysqlMigrationSchemaName(fk, srcDB, targetDB)
		name, body := mySQLFKSignature(rewritten)
		lowName, lowBody := strings.ToLower(name), strings.ToLower(body)
		if dBody, ok := dstByName[lowName]; ok && lowName != "" {
			matchedDstFK[lowName] = true
			if dBody != lowBody {
				conflicts = append(conflicts, fmt.Sprintf("外键 %s 定义不一致", name))
			}
			continue
		}
		if dName, ok := dstByBody[lowBody]; ok && lowBody != "" {
			matchedDstFK[dName] = true
			continue
		}
		missingFKs = append(missingFKs, fk)
		if lowName != "" {
			if cols := mySQLFKCols(rewritten); cols != "" {
				autoFKKeys["key `"+lowName+"` "+cols] = true
			}
		}
	}
	for _, fk := range dstFKs {
		name, _ := mySQLFKSignature(fk)
		lowName := strings.ToLower(name)
		if !matchedDstFK[lowName] {
			conflicts = append(conflicts, fmt.Sprintf("目标表存在源表没有的外键 %s", name))
		}
	}

	srcNonFKSet := make(map[string]bool, len(srcNonFK))
	for _, k := range srcNonFK {
		srcNonFKSet[strings.ToLower(mysqlMigrationSchemaName(k, srcDB, targetDB))] = true
	}
	dstNonFKSet := make(map[string]bool, len(dstNonFK))
	for _, k := range dstNonFK {
		dstNonFKSet[strings.ToLower(k)] = true
	}
	for _, k := range srcNonFK {
		norm := strings.ToLower(mysqlMigrationSchemaName(k, srcDB, targetDB))
		if !dstNonFKSet[norm] && !autoFKKeys[norm] {
			conflicts = append(conflicts, "目标表缺少或不一致的索引/约束："+k)
		}
	}
	for _, k := range dstNonFK {
		if !srcNonFKSet[strings.ToLower(k)] {
			conflicts = append(conflicts, "目标表存在源表没有的索引/约束："+k)
		}
	}
	return missingFKs, conflicts
}

func mySQLMigrationMissingFKs(src, dst *TableInfo, srcDB, targetDB string) []string {
	missing, _ := mySQLCompareExistingTable(src, dst, srcDB, targetDB)
	return missing
}

func mySQLMigrationObjects(ctx context.Context, source *sql.Tx, dst migrationQueryer, db string, o MigrationOptions, p *MigrationPlan) ([]string, error) {
	if !o.Whole {
		return nil, nil
	}
	d, script := migrationDump(ctx, source, db, MySQL, true)
	d.createOnly = true
	if dst != nil {
		d.reuseMySQLObject = func(kind, name, definition string) (bool, error) {
			return reuseMySQLObject(ctx, dst, db, o.TargetDB, kind, name, definition)
		}
	}
	if err := d.mysqlRoutines(); err != nil {
		return nil, err
	}
	for _, view := range viewOrder(MySQL, p.views) {
		if d.reuseMySQLObject != nil {
			skip, err := d.reuseMySQLObject("VIEW", view.Name, view.DDL)
			if err != nil {
				return nil, err
			}
			if skip {
				continue
			}
		}
		d.printf("%s;\n", d.mysqlDefinition(strings.TrimRight(strings.TrimSpace(view.DDL), ";")))
	}
	triggerTables := migrationActiveTables(p)
	if !o.DataOnly {
		for _, t := range p.checks {
			if t.Skip {
				triggerTables = append(triggerTables, t.source)
			}
		}
	}
	if err := d.mysqlTriggers(triggerTables); err != nil {
		return nil, err
	}
	return Split(MySQL, script.String()), migrationNotes(d)
}

// SHOW CREATE may qualify references with the old database. Rewrite identifier
// tokens only, leaving quoted values and comments in program bodies alone.
func mysqlMigrationSchemaName(stmt, from, to string) string {
	if from == to {
		return stmt
	}
	var b strings.Builder
	var previous, clause string
	trigger := false
	for i := 0; i < len(stmt); {
		start := i
		var identifier, token string
		switch {
		case stmt[i] == '`':
			i = skipQuoted(MySQL, stmt, i)
			if i > start+1 {
				identifier = strings.ReplaceAll(stmt[start+1:i-1], "``", "`")
			}
			token = "identifier"
		case stmt[i] == '\'' || stmt[i] == '"':
			i = skipQuoted(MySQL, stmt, i)
			token = "literal"
		case stmt[i] == '#' || strings.HasPrefix(stmt[i:], "-- "):
			i += strings.IndexByte(stmt[i:]+"\n", '\n')
		case strings.HasPrefix(stmt[i:], "/*"):
			end := strings.Index(stmt[i+2:]+"*/", "*/")
			i = min(len(stmt), i+end+4)
		case mysqlMigrationIdent(stmt[i]):
			for i < len(stmt) && mysqlMigrationIdent(stmt[i]) {
				i++
			}
			identifier = stmt[start:i]
			token = strings.ToUpper(identifier)
		default:
			i++
			if !strings.ContainsRune(" \t\r\n", rune(stmt[start])) {
				token = stmt[start:i]
			}
		}
		if identifier == from && mysqlMigrationQualifier(stmt[i:], previous, clause, trigger) {
			b.WriteString(Quote(MySQL, to))
		} else {
			b.WriteString(stmt[start:i])
		}
		switch token {
		case "FROM", "JOIN", "UPDATE", "WHERE", "ON", "GROUP", "ORDER", "SET", "SELECT", ";":
			clause = token
		case "TRIGGER":
			trigger = previous == "CREATE"
		}
		if token != "" {
			previous = token
		}
	}
	return b.String()
}

func mysqlMigrationQualifier(rest, previous, clause string, trigger bool) bool {
	rest = strings.TrimLeft(rest, " \t\r\n")
	if !strings.HasPrefix(rest, ".") {
		return false
	}
	switch previous {
	case "FROM", "JOIN", "INTO", "UPDATE", "TABLE", "REFERENCES", "CALL", "VIEW", "PROCEDURE", "FUNCTION", "TRIGGER":
		return true
	case "ON":
		return trigger
	case ",", "(":
		if clause == "FROM" || clause == "JOIN" || clause == "UPDATE" {
			return true
		}
	}
	rest = strings.TrimLeft(rest[1:], " \t\r\n")
	i := 0
	if strings.HasPrefix(rest, "`") {
		i = skipQuoted(MySQL, rest, 0)
	} else {
		for i < len(rest) && mysqlMigrationIdent(rest[i]) {
			i++
		}
	}
	rest = strings.TrimLeft(rest[i:], " \t\r\n")
	return strings.HasPrefix(rest, ".") || strings.HasPrefix(rest, "(")
}

func mysqlMigrationIdent(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$' || c >= 128
}

func mysqlMigrationType(columnType string) string {
	before, _, _ := strings.Cut(columnType, "(")
	before, _, _ = strings.Cut(before, " ")
	return strings.ToLower(before)
}

type mysqlMigrationColumn struct {
	name, read, insert string
	load, assign       string
}

func mySQLMigrationColumns(t *TableInfo) []mysqlMigrationColumn {
	cols := make([]mysqlMigrationColumn, 0, len(t.Columns))
	for _, c := range t.Columns {
		if c.Generated {
			continue
		}
		name := Quote(MySQL, c.Name)
		col := mysqlMigrationColumn{name: name, read: name, insert: "?", load: name}
		variable := fmt.Sprintf("@ferry_col_%d", len(cols))
		switch mysqlMigrationType(c.Type) {
		case "binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob":
			col.read, col.insert = "HEX("+name+")", "UNHEX(?)"
			col.load, col.assign = variable, name+"=UNHEX("+variable+")"
		case "bit", "enum", "set":
			// Use numeric representations to preserve BIT and even the empty invalid ENUM value.
			col.read, col.insert = "CAST("+name+" AS UNSIGNED)", "CAST(? AS UNSIGNED)"
			col.load, col.assign = variable, name+"=CAST("+variable+" AS UNSIGNED)"
		}
		cols = append(cols, col)
	}
	return cols
}

// 计划已按已有外键的父表优先排序。先逆序清空，再顺序写入，
// 全程保留数据库的外键检查，提交后才更新完成列表。
func mySQLReplaceGroup(ctx context.Context, src *sql.Tx, dc *sql.Conn, tables []migrationTableCheck, db, method string, progress *migrationProgress, count *migrationCounter, result *MigrationResult) error {
	tx, err := dc.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result.Phase = "复制数据"
	covered := make(map[string]bool, len(tables))
	for _, t := range tables {
		covered[t.Name] = true
	}
	for i := len(tables) - 1; i >= 0; i-- {
		t := tables[i]
		result.Table = &t.MigrationTable
		if err := prepareMySQLCopy(ctx, tx, db, t.MigrationTable, t.Replace, covered); err != nil {
			return err
		}
	}
	var rows int64
	for _, t := range tables {
		result.Table = &t.MigrationTable
		progress.step("复制 " + t.String())
		n, err := copyMySQLRows(ctx, src, tx, t.source, method, count)
		if err != nil {
			return fmt.Errorf("%s：%w", t.String(), err)
		}
		rows += n
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交失败，请确认目标库状态：%w", err)
	}
	result.Rows += rows
	for _, t := range tables {
		result.Completed = append(result.Completed, t.MigrationTable)
	}
	return nil
}

// 调用方先锁定父表，防止检查与实际 DELETE / REPLACE 使用不同的元数据。
// 迁移还要拒绝 RESTRICT 引用，CSV 只需保护会被隐式改写的关联表。
// includeSelf 为 true 时不排除自引用外键（用于 MySQL REPLACE 逐行覆盖，避免级联删除子树）。
func checkMySQLDeleteReferences(ctx context.Context, tx *sql.Tx, db, table string, covered map[string]bool, cascadeOnly, includeSelf bool) error {
	query := `SELECT CONSTRAINT_SCHEMA,TABLE_NAME,DELETE_RULE
 FROM information_schema.REFERENTIAL_CONSTRAINTS
 WHERE UNIQUE_CONSTRAINT_SCHEMA=? AND REFERENCED_TABLE_NAME=?
 AND (@@lower_case_table_names<>0 OR (CAST(UNIQUE_CONSTRAINT_SCHEMA AS BINARY)=? AND CAST(REFERENCED_TABLE_NAME AS BINARY)=?))`
	if !includeSelf {
		query += `
 AND (CAST(CONSTRAINT_SCHEMA AS BINARY)<>CAST(UNIQUE_CONSTRAINT_SCHEMA AS BINARY) OR CAST(TABLE_NAME AS BINARY)<>CAST(REFERENCED_TABLE_NAME AS BINARY))`
	}
	rows, err := tx.QueryContext(ctx, query, db, table, db, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var schema, child, rule string
		if err := rows.Scan(&schema, &child, &rule); err != nil {
			return err
		}
		if schema == db && covered[child] {
			continue
		}
		if cascadeOnly {
			if rule == "CASCADE" || rule == "SET NULL" || rule == "SET DEFAULT" {
				return fmt.Errorf("清空或覆盖 %s 会级联删除或改写关联表 %s.%s，请先导入中间表再合并", table, schema, child)
			}
			continue
		}
		return fmt.Errorf("目标表 %s 存在未纳入本次覆盖事务的外键引用表 %s.%s，请重新检查迁移计划", table, schema, child)
	}
	return rows.Err()
}

func prepareMySQLCopy(ctx context.Context, tx *sql.Tx, db string, key MigrationTable, replace bool, covered map[string]bool) error {
	// 在检查引擎和触发器前持有目标表的元数据锁，直至整个复制事务结束。
	if _, err := tx.ExecContext(ctx, "SELECT 1 FROM "+key.sqlName(MySQL)+" LIMIT 0"); err != nil {
		return err
	}
	if err := migrationExistingTriggers(ctx, tx, MySQL, db, key); err != nil {
		return err
	}
	if replace || covered != nil {
		var engine string
		if err := tx.QueryRowContext(ctx, "SELECT ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME=?", db, key.Name).Scan(&engine); err != nil {
			return err
		}
		if !IsTransactionalEngine(MySQL, engine) {
			return fmt.Errorf("目标表 %s 使用 %s 引擎，无法事务覆盖", key.String(), engine)
		}
	}
	if !replace {
		return migrationTableEmpty(ctx, tx, key, MySQL, true)
	}
	// 计划检查后可能出现新外键。只有同一事务内的子表才能安全地一起覆盖。
	if err := checkMySQLDeleteReferences(ctx, tx, db, key.Name, covered, false, false); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM "+key.sqlName(MySQL))
	return err
}

func mySQLMigrationTable(ctx context.Context, src *sql.Tx, dc *sql.Conn, table *TableInfo, targetDB, method string, replace bool, count *migrationCounter) (int64, error) {
	target, err := dc.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return 0, err
	}
	defer target.Rollback()
	if err := prepareMySQLCopy(ctx, target, targetDB, migrationTableID(table), replace, nil); err != nil {
		return 0, err
	}
	n, err := copyMySQLRows(ctx, src, target, table, method, count)
	if err != nil {
		return 0, err
	}
	if err := target.Commit(); err != nil {
		return 0, fmt.Errorf("提交失败，请确认目标表状态后再重试：%w", err)
	}
	return n, nil
}

func copyMySQLRows(ctx context.Context, src, target *sql.Tx, table *TableInfo, method string, count *migrationCounter) (int64, error) {
	key := migrationTableID(table)
	cols := mySQLMigrationColumns(table)
	if len(cols) == 0 {
		// 纯生成列表（无普通写入列）：按行数用 INSERT INTO ... () VALUES (), ... 迁移以保留行数。
		var rowCount int64
		if err := src.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+key.sqlName(MySQL)).Scan(&rowCount); err != nil {
			return 0, err
		}
		for rem := rowCount; rem > 0; {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			batch := min(rem, int64(insertRows))
			var b strings.Builder
			b.WriteString("INSERT INTO ")
			b.WriteString(key.sqlName(MySQL))
			b.WriteString(" () VALUES ")
			for i := int64(0); i < batch; i++ {
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteString("()")
			}
			if _, err := target.ExecContext(ctx, b.String()); err != nil {
				return 0, err
			}
			rem -= batch
			if count != nil {
				count.add(int(batch))
			}
		}
		return rowCount, nil
	}
	read := make([]string, len(cols))
	for i, c := range cols {
		read[i] = c.read
	}
	query := "SELECT " + strings.Join(read, ", ") + " FROM " + key.sqlName(MySQL)
	if len(table.PrimaryKey) > 0 {
		query += " ORDER BY " + quoteList(MySQL, table.PrimaryKey)
	}
	readCtx, stopRead := context.WithCancel(ctx)
	defer stopRead()
	rows, err := src.QueryContext(readCtx, query)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var n int64
	if method == "INSERT" {
		n, err = mySQLMigrationInsert(ctx, target, key, cols, rows, count)
	} else {
		n, err = mySQLMigrationLoad(ctx, target, key, cols, rows, stopRead, count)
	}
	if err != nil {
		return 0, err
	}
	return n, nil
}

func mySQLMigrationLoad(ctx context.Context, target *sql.Tx, table MigrationTable, cols []mysqlMigrationColumn, rows *sql.Rows, stopRead context.CancelFunc, count *migrationCounter) (int64, error) {
	var load, assign []string
	for _, c := range cols {
		load = append(load, c.load)
		if c.assign != "" {
			assign = append(assign, c.assign)
		}
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return 0, err
	}
	reader, writer := io.Pipe()
	stopPipe := context.AfterFunc(ctx, func() { _ = reader.CloseWithError(ctx.Err()) })
	defer stopPipe()
	name := fmt.Sprintf("ferry_migrate_%x", nonce)
	mysql.RegisterReaderHandler(name, func() io.Reader { return reader })
	defer mysql.DeregisterReaderHandler(name)
	source := make(chan mysqlMigrationRead, 1)
	go func() {
		n, err := writeMySQLMigrationRows(rows, writer, len(cols), count)
		_ = writer.CloseWithError(err)
		source <- mysqlMigrationRead{n, err}
	}()
	query := "LOAD DATA LOCAL INFILE 'Reader::" + name + "' INTO TABLE " + table.sqlName(MySQL) +
		" CHARACTER SET utf8mb4 FIELDS TERMINATED BY 0x09 ESCAPED BY 0x5c LINES TERMINATED BY 0x0a (" + strings.Join(load, ", ") + ")"
	if len(assign) > 0 {
		query += " SET " + strings.Join(assign, ", ")
	}
	result, err := target.ExecContext(ctx, query)
	_ = reader.Close()
	if err != nil {
		stopRead()
	}
	read := <-source
	if err != nil {
		return 0, err
	}
	if read.err != nil {
		return 0, read.err
	}
	return read.rows, mySQLMigrationCheckLoad(ctx, target, result, read.rows)
}

type mysqlMigrationRead struct {
	rows int64
	err  error
}

func writeMySQLMigrationRows(rows *sql.Rows, w io.Writer, columns int, count *migrationCounter) (int64, error) {
	buf := bufio.NewWriterSize(migrationCopyWriter{w, count}, 128<<10)
	values, ptrs := migrationScan(columns)
	var n int64
	var line []byte
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return n, err
		}
		for i, value := range values {
			if i != 0 {
				line = append(line, '\t')
			}
			if value == nil {
				line = append(line, '\\', 'N')
				continue
			}
			line = mysqlMigrationEscape(line, mysqlMigrationValue(value))
		}
		line = append(line, '\n')
		if _, err := buf.Write(line); err != nil {
			return n, err
		}
		line = line[:0]
		n++
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	return n, buf.Flush()
}

func migrationScan(n int) ([]any, []any) {
	values, ptrs := make([]any, n), make([]any, n)
	for i := range values {
		ptrs[i] = &values[i]
	}
	return values, ptrs
}

func mysqlMigrationValue(v any) []byte {
	switch value := v.(type) {
	case []byte:
		return value
	case string:
		return []byte(value)
	case int64:
		return strconv.AppendInt(nil, value, 10)
	case uint64:
		return strconv.AppendUint(nil, value, 10)
	case float32:
		return strconv.AppendFloat(nil, float64(value), 'g', -1, 32)
	case float64:
		return strconv.AppendFloat(nil, value, 'g', -1, 64)
	default:
		return []byte(fmt.Sprint(value))
	}
}

func mysqlMigrationEscape(dst, value []byte) []byte {
	for _, b := range value {
		switch b {
		case 0:
			dst = append(dst, '\\', '0')
		case '\t':
			dst = append(dst, '\\', 't')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case 26:
			dst = append(dst, '\\', 'Z')
		case '\\':
			dst = append(dst, '\\', '\\')
		default:
			dst = append(dst, b)
		}
	}
	return dst
}

func mySQLMigrationInsert(ctx context.Context, target *sql.Tx, table MigrationTable, cols []mysqlMigrationColumn, rows *sql.Rows, count *migrationCounter) (int64, error) {
	var names, slots []string
	for _, c := range cols {
		names, slots = append(names, c.name), append(slots, c.insert)
	}
	var packet int
	if err := target.QueryRowContext(ctx, "SELECT @@max_allowed_packet").Scan(&packet); err != nil {
		return 0, err
	}
	limit := min(packet/2, 1<<20)
	head := "INSERT INTO " + table.sqlName(MySQL) + " (" + strings.Join(names, ", ") + ") VALUES "
	tuple := "(" + strings.Join(slots, ", ") + "),"
	var n int64
	var args []any
	batchBytes := 0
	flush := func() error {
		batchRows := len(args) / len(cols)
		if batchRows == 0 {
			return nil
		}
		r, err := target.ExecContext(ctx, head+strings.TrimSuffix(strings.Repeat(tuple, batchRows), ","), args...)
		if err != nil {
			return err
		}
		written, err := r.RowsAffected()
		if err != nil {
			return err
		}
		if written != int64(batchRows) {
			return fmt.Errorf("源端读取 %d 行，目标导入 %d 行", batchRows, written)
		}
		if err := mySQLMigrationCheckWarnings(ctx, target); err != nil {
			return err
		}
		n += int64(batchRows)
		count.add(batchBytes)
		clear(args)
		args, batchBytes = args[:0], 0
		return nil
	}
	values, ptrs := migrationScan(len(cols))
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return n, err
		}
		rowBytes := len(tuple)
		for _, value := range values {
			rowBytes += 2*len(mysqlMigrationValue(value)) + 12
		}
		if len(args)/len(cols) >= 500 || batchBytes+rowBytes > limit {
			if err := flush(); err != nil {
				return n, err
			}
		}
		args = append(args, values...)
		batchBytes += rowBytes
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	if err := flush(); err != nil {
		return n, err
	}
	return n, nil
}

func mySQLMigrationCheckWarnings(ctx context.Context, target *sql.Tx) error {
	var warnings int64
	if err := target.QueryRowContext(ctx, "SHOW COUNT(*) WARNINGS").Scan(&warnings); err != nil {
		return err
	}
	if warnings > 0 {
		var level, message string
		var code int
		if err := target.QueryRowContext(ctx, "SHOW WARNINGS LIMIT 1").Scan(&level, &code, &message); err != nil {
			return fmt.Errorf("目标产生 %d 条警告：%w", warnings, err)
		}
		return fmt.Errorf("目标产生 %d 条警告（%s %d）：%s", warnings, level, code, message)
	}
	return nil
}

func mySQLMigrationCheckLoad(ctx context.Context, target *sql.Tx, result sql.Result, read int64) error {
	if err := mySQLMigrationCheckWarnings(ctx, target); err != nil {
		return err
	}
	written, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if written != read {
		return fmt.Errorf("源端读取 %d 行，目标导入 %d 行", read, written)
	}
	return nil
}
