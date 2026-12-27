package dbx

import (
	"fmt"
	"slices"
	"strings"
)

// 导出和还原时用同一表达式比较定义，防止已有的同名域悄悄放宽约束。
const pgDomainDefinition = `format_type(t.typbasetype,t.typtypmod)
 || CASE WHEN t.typcollation <> b.typcollation THEN ' COLLATE ' || t.typcollation::regcollation::text ELSE '' END
 || coalesce(' DEFAULT ' || pg_get_expr(t.typdefaultbin,0), '')
 || CASE WHEN t.typnotnull THEN ' NOT NULL' ELSE '' END
 || coalesce((SELECT string_agg(' CONSTRAINT ' || quote_ident(c.conname) || ' ' || pg_get_constraintdef(c.oid), '' ORDER BY c.conname)
              FROM pg_constraint c WHERE c.contypid=t.oid AND c.contype='c'), '')`

func (d *dumper) pgDomains(schemas []string, tables, views []*TableInfo) error {
	// 包含所选列直接使用的域和域数组的元素类型。整库还需保留未被表引用的域。
	var filters, refs []string
	if d.whole && len(schemas) > 0 {
		var names []string
		for _, name := range schemas {
			names = append(names, Literal(Postgres, name))
		}
		filters = append(filters, "n.nspname IN ("+strings.Join(names, ",")+")")
	}
	for _, group := range [][]*TableInfo{tables, views} {
		for _, ti := range group {
			refs = append(refs, Literal(Postgres, migrationTableID(ti).sqlName(Postgres))+"::regclass")
		}
	}
	if len(refs) > 0 {
		filters = append(filters, `EXISTS (SELECT 1 FROM pg_attribute a JOIN pg_type col ON col.oid=a.atttypid
 WHERE a.attnum>0 AND NOT a.attisdropped AND a.attrelid IN (`+strings.Join(refs, ",")+`) AND t.oid IN (col.oid,col.typelem))`)
	}
	if len(filters) == 0 {
		return nil
	}
	// 内置类型和函数在 pg_depend 中不产生普通依赖。自定义函数、嵌套域、
	// 序列默认值等需要额外排序，无法独立还原时中止，避免生成残缺的备份。
	rows, err := d.tx.QueryContext(d.ctx, `SELECT n.nspname,t.typname,`+pgDomainDefinition+`,
 b.typnamespace='pg_catalog'::regnamespace AND b.typtype='b'
 AND NOT EXISTS (SELECT 1 FROM pg_constraint c WHERE c.contypid=t.oid AND NOT c.convalidated)
 AND NOT EXISTS (SELECT 1 FROM pg_depend dep
 WHERE ((dep.classid='pg_type'::regclass AND dep.objid=t.oid)
 OR (dep.classid='pg_constraint'::regclass AND dep.objid IN (SELECT oid FROM pg_constraint WHERE contypid=t.oid)))
 AND NOT (dep.refclassid='pg_type'::regclass AND dep.refobjid=t.oid)
 AND NOT (dep.refclassid='pg_namespace'::regclass AND dep.refobjid=n.oid))
 FROM pg_type t JOIN pg_type b ON t.typbasetype=b.oid JOIN pg_namespace n ON n.oid=t.typnamespace
 WHERE t.typtype='d' AND (`+strings.Join(filters, " OR ")+`) ORDER BY 1,2`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var schema, name, def string
		var supported bool
		if err := rows.Scan(&schema, &name, &def, &supported); err != nil {
			return err
		}
		reg := TableName(Postgres, "", schema, name)
		if !supported {
			return fmt.Errorf("域类型 %s 有外部依赖或未验证的约束，请使用 pg_dump 保留完整定义", reg)
		}
		if !slices.Contains(schemas, schema) {
			d.printf("CREATE SCHEMA IF NOT EXISTS %s;\n", Quote(Postgres, schema))
			schemas = append(slices.Clone(schemas), schema)
		}
		lit := Literal(Postgres, reg)
		body := fmt.Sprintf(` BEGIN
 IF to_regtype(%[1]s) IS NULL THEN
   CREATE DOMAIN %[2]s AS %[3]s;
 ELSIF NOT EXISTS (SELECT 1 FROM pg_type t JOIN pg_type b ON t.typbasetype=b.oid
   WHERE t.oid=to_regtype(%[1]s) AND t.typtype='d' AND (%[4]s)=%[5]s) THEN
   RAISE EXCEPTION 'Ferry: 域类型 %% 与备份定义不一致', %[1]s;
 END IF;
 END `, lit, reg, def, pgDomainDefinition, Literal(Postgres, def))
		tag := pgDollarTag(body, "_ferry_domain_")
		d.printf("DO %s%s%s;\n", tag, body, tag)
	}
	return rows.Err()
}
