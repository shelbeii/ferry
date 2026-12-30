package dbx

import (
	"context"
	"database/sql"
	"fmt"

	"golang.org/x/text/transform"
)

// encoding/csv 会把每个 CRLF 规整成 LF。只在引号内补一个 CR，
// 不改变记录分隔符。双引号转义会成对切换状态。
type csvNewlines struct{ quoted bool }

func (t *csvNewlines) Reset() { t.quoted = false }
func (t *csvNewlines) Transform(dst, src []byte, atEOF bool) (int, int, error) {
	n := 0
	for i, c := range src {
		if n == len(dst) {
			return n, i, transform.ErrShortDst
		}
		if c == '"' {
			t.quoted = !t.quoted
		}
		if t.quoted && c == '\r' {
			if i+1 == len(src) && !atEOF {
				return n, i, transform.ErrShortSrc
			}
			if i+1 < len(src) && src[i+1] == '\n' {
				if n+2 > len(dst) {
					return n, i, transform.ErrShortDst
				}
				dst[n] = '\r'
				n++
			}
		}
		dst[n] = c
		n++
	}
	return n, len(src), nil
}

// 清空、MySQL REPLACE 的隐式删除、PostgreSQL 冲突更新都可能连带修改关联表。
// 每个写事务要在锁定目标表后检查，只允许第一次执行清空。
func prepareCSVTable(ctx context.Context, tx *sql.Tx, kind, db string, o CSVImport, table string) error {
	if !o.Truncate && o.Conflict != "replace" {
		return nil
	}
	switch kind {
	case Postgres:
		if _, err := tx.ExecContext(ctx, "LOCK TABLE "+table+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		// ON CONFLICT 仅更新映射的非主键列。未涉及的外键不应阻止普通字段更新。
		// 仅整表清空（$2）可排除自引用外键；冲突更新（$3）会改写未在 CSV 中出现的自引用行，必须拦截。
		var child string
		err := tx.QueryRowContext(ctx, `WITH RECURSIVE targets(oid) AS (
 SELECT $1::regclass::oid UNION SELECT inhrelid FROM pg_inherits JOIN targets ON inhparent=targets.oid)
 SELECT fk.conrelid::regclass::text FROM pg_constraint fk
 WHERE fk.contype='f' AND fk.confrelid IN (SELECT oid FROM targets)
 AND (($2 AND fk.conrelid<>fk.confrelid AND fk.confdeltype IN ('c','n','d')) OR
 ($3 AND fk.confupdtype IN ('c','n','d') AND EXISTS (
 SELECT 1 FROM pg_attribute a WHERE a.attrelid=fk.confrelid AND a.attnum=ANY(fk.confkey)
 AND a.attname::text=ANY($4::text[]) AND NOT EXISTS (
 SELECT 1 FROM pg_constraint pk WHERE pk.conrelid=a.attrelid AND pk.contype='p' AND a.attnum=ANY(pk.conkey)))))
 LIMIT 1`, table, o.Truncate, o.Conflict == "replace", o.Columns).Scan(&child)
		if err == nil {
			return fmt.Errorf("清空或覆盖 %s 会级联删除或改写关联表 %s，请先导入中间表再合并", table, child)
		}
		if err != sql.ErrNoRows {
			return err
		}
	case MySQL:
		if _, err := tx.ExecContext(ctx, "SELECT 1 FROM "+table+" LIMIT 0"); err != nil {
			return err
		}
		// REPLACE INTO / LOAD DATA ... REPLACE 会先 DELETE 冲突行，从而触发自引用 ON DELETE CASCADE/SET NULL/SET DEFAULT。
		if err := checkMySQLDeleteReferences(ctx, tx, db, o.Table, nil, true, o.Conflict == "replace"); err != nil {
			return err
		}
	}
	if !o.Truncate {
		return nil
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM "+table)
	return err
}

// 仅调整显式写入且专属本列的序列。普通列、共享序列和未映射列保持原状。
// 每个批次在提交之前完成，RESTART 可随同数据回滚。
func commitCSV(ctx context.Context, tx *sql.Tx, table string, sequenceColumns []string) error {
	for _, col := range sequenceColumns {
		if err := advanceCSVSequence(ctx, tx, table, col); err != nil {
			return fmt.Errorf("核对 %s.%s 自增序列失败：%w", table, col, err)
		}
	}
	return tx.Commit()
}

func advanceCSVSequence(ctx context.Context, tx *sql.Tx, table, col string) error {
	var name string
	var inc, cache int64
	var shared, cycle bool
	err := tx.QueryRowContext(ctx, `SELECT s.seqrelid::regclass::text, s.seqincrement, s.seqcache, s.seqcycle,
 EXISTS (SELECT 1 FROM pg_depend d JOIN pg_attrdef f ON d.classid='pg_attrdef'::regclass AND f.oid=d.objid
 WHERE d.refclassid='pg_class'::regclass AND d.refobjid=s.seqrelid AND (f.adrelid<>a.attrelid OR f.adnum<>a.attnum))
 FROM pg_attribute a JOIN pg_sequence s ON s.seqrelid=pg_get_serial_sequence($1,$2)::regclass
 WHERE a.attrelid=$1::regclass AND a.attname=$2
 AND (a.attidentity<>'' OR EXISTS (SELECT 1 FROM pg_attrdef f
 WHERE f.adrelid=a.attrelid AND f.adnum=a.attnum
 AND pg_get_expr(f.adbin,f.adrelid)=format('nextval(%L::regclass)',s.seqrelid::regclass::text)))`, table, col).Scan(&name, &inc, &cache, &cycle, &shared)
	if err == sql.ErrNoRows {
		return fmt.Errorf("未找到与列默认值匹配的独立序列，请取消映射自增列或手动导入并核对取号进度")
	}
	if err != nil {
		return err
	}
	if shared || cycle {
		return fmt.Errorf("序列 %s 为共享或循环序列，无法自动对齐，请取消映射该列或使用 SQL 导入", name)
	}
	// 获取序列的排他写锁后再读进度，避免并发取号被回拨。
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("ALTER SEQUENCE %s CACHE %d", name, cache)); err != nil {
		return err
	}
	agg := "max"
	if inc < 0 {
		agg = "min"
	}
	// 在数据库中用 numeric 计算，避免 bigint 两端溢出，并保持原来的步长与余数。
	query := fmt.Sprintf(`WITH bounds AS (SELECT %s(%s)::numeric AS edge FROM %s),
 progress AS (SELECT last_value::numeric + CASE WHEN is_called THEN $1::numeric ELSE 0 END AS next FROM %s)
 SELECT (next + (div(edge-next,$1::numeric)+1)*$1::numeric)::bigint
 FROM bounds,progress WHERE (edge-next)*$1::numeric >= 0`, agg, Quote(Postgres, col), table, name)
	var next int64
	err = tx.QueryRowContext(ctx, query, inc).Scan(&next)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf("ALTER SEQUENCE %s RESTART WITH %d", name, next))
	return err
}
