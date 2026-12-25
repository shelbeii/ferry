package dbx

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestPGDiffMigrationObjectsAndMySQLMissingFKs(t *testing.T) {
	t.Run("pgDiffMigrationObjects detects missing constraints on bare retry table", func(t *testing.T) {
		src := []pgMigrationObj{
			{phase: 0, contype: "p", name: "parents_pkey", def: "PRIMARY KEY (id)", cmd: `ALTER TABLE "public"."parents" ADD CONSTRAINT "parents_pkey" PRIMARY KEY (id)`},
			{phase: 0, contype: "u", name: "parents_code_key", def: "UNIQUE (code)", cmd: `ALTER TABLE "public"."parents" ADD CONSTRAINT "parents_code_key" UNIQUE (code)`},
			{phase: 0, contype: "c", name: "parents_id_check", def: "CHECK ((id > 0))", cmd: `ALTER TABLE "public"."parents" ADD CONSTRAINT "parents_id_check" CHECK ((id > 0))`},
			{phase: 0, contype: "f", name: "children_parent_id_fkey", def: "FOREIGN KEY (parent_id) REFERENCES parents(id)", cmd: `ALTER TABLE "public"."children" ADD CONSTRAINT "children_parent_id_fkey" FOREIGN KEY (parent_id) REFERENCES parents(id)`},
			{phase: 1, name: "idx_parents_code", def: "CREATE INDEX idx_parents_code ON public.parents USING btree (code)", cmd: "CREATE INDEX idx_parents_code ON public.parents USING btree (code)"},
		}
		// 裸表无任何约束/索引 -> 全部 5 项均应补齐且无冲突
		missing, conflicts := pgDiffMigrationObjects(src, nil)
		if len(conflicts) != 0 || len(missing) != len(src) {
			t.Fatalf("裸表应补齐全部 %d 项约束/索引且无冲突，实际 missing=%d conflicts=%v", len(src), len(missing), conflicts)
		}
		// 目标已有同名 PK（即使名字不同）和相同定义索引 -> 只补剩余 3 项且无冲突
		dst := []pgMigrationObj{
			{phase: 0, contype: "p", name: "custom_pk", def: "PRIMARY KEY (id)"},
			{phase: 1, name: "idx_parents_code", def: "CREATE INDEX idx_parents_code ON public.parents USING btree (code)"},
		}
		missing2, conflicts2 := pgDiffMigrationObjects(src, dst)
		if len(conflicts2) != 0 || len(missing2) != 3 {
			t.Fatalf("部分已有约束时应仅补齐 3 项且无冲突，实际 missing=%d conflicts=%v", len(missing2), conflicts2)
		}
		// 目标存在不同主键定义或用户自建额外索引 -> 必须检出冲突并中止
		userDst := []pgMigrationObj{
			{phase: 0, contype: "p", name: "parents_pkey", def: "PRIMARY KEY (code)"},
			{phase: 1, name: "idx_user_extra", def: "CREATE INDEX idx_user_extra ON public.parents USING btree (id)"},
		}
		_, conflicts3 := pgDiffMigrationObjects(src, userDst)
		if len(conflicts3) < 2 {
			t.Fatalf("目标表主键不一致且含额外索引时应检出至少 2 项冲突，实际：%v", conflicts3)
		}
	})

	t.Run("mySQLCompareExistingTable restores stripped FKs and aborts on user conflicts", func(t *testing.T) {
		src := &TableInfo{
			Name: "children",
			DDL: "CREATE TABLE `children` (\n" +
				"  `id` int NOT NULL,\n" +
				"  `parent_id` int NOT NULL,\n" +
				"  PRIMARY KEY (`id`),\n" +
				"  KEY `fk_parent` (`parent_id`),\n" +
				"  CONSTRAINT `fk_parent` FOREIGN KEY (`parent_id`) REFERENCES `srcdb`.`parents` (`id`)\n" +
				") ENGINE=InnoDB",
		}
		bareDst := &TableInfo{
			Name: "children",
			DDL: "CREATE TABLE `children` (\n" +
				"  `id` int NOT NULL,\n" +
				"  `parent_id` int NOT NULL,\n" +
				"  PRIMARY KEY (`id`)\n" +
				") ENGINE=InnoDB",
		}
		missing, conflicts := mySQLCompareExistingTable(src, bareDst, "srcdb", "dstdb")
		if len(conflicts) != 0 || len(missing) != 1 || !strings.Contains(missing[0], "FOREIGN KEY") {
			t.Fatalf("裸目标表应补齐外键且无冲突，实际 missing=%v conflicts=%v", missing, conflicts)
		}
		completeDst := &TableInfo{
			Name: "children",
			DDL: "CREATE TABLE `children` (\n" +
				"  `id` int NOT NULL,\n" +
				"  `parent_id` int NOT NULL,\n" +
				"  PRIMARY KEY (`id`),\n" +
				"  KEY `fk_parent` (`parent_id`),\n" +
				"  CONSTRAINT `fk_parent` FOREIGN KEY (`parent_id`) REFERENCES `dstdb`.`parents` (`id`)\n" +
				") ENGINE=InnoDB",
		}
		if got, confs := mySQLCompareExistingTable(src, completeDst, "srcdb", "dstdb"); len(got) != 0 || len(confs) != 0 {
			t.Fatalf("已有相同外键不应重复添加或冲突，实际 got=%v confs=%v", got, confs)
		}
		userExtraDst := &TableInfo{
			Name: "children",
			DDL: "CREATE TABLE `children` (\n" +
				"  `id` int NOT NULL,\n" +
				"  `parent_id` int NOT NULL,\n" +
				"  PRIMARY KEY (`id`),\n" +
				"  KEY `idx_user_custom` (`parent_id`)\n" +
				") ENGINE=InnoDB",
		}
		if _, confs := mySQLCompareExistingTable(src, userExtraDst, "srcdb", "dstdb"); len(confs) == 0 {
			t.Fatal("目标表存在源表没有的用户自建索引时必须检出冲突")
		}
	})

	t.Run("mysqlTableDropOrder places child before parent and detects cycles", func(t *testing.T) {
		parent := &TableInfo{Name: "parents"}
		child := &TableInfo{Name: "children", Foreign: []ForeignKey{{Name: "fk_p", Def: "FOREIGN KEY (`parent_id`) REFERENCES `parents` (`id`)"}}}
		ordered, cycle := mysqlTableDropOrder([]*TableInfo{parent, child})
		if cycle || len(ordered) != 2 || ordered[0].Name != "children" || ordered[1].Name != "parents" {
			t.Fatalf("无环外键应按子表先于父表删除：cycle=%v ordered=%+v", cycle, ordered)
		}
		a := &TableInfo{Name: "a", Foreign: []ForeignKey{{Name: "fk_b", Def: "FOREIGN KEY (`b_id`) REFERENCES `b` (`id`)"}}}
		b := &TableInfo{Name: "b", Foreign: []ForeignKey{{Name: "fk_a", Def: "FOREIGN KEY (`a_id`) REFERENCES `a` (`id`)"}}}
		if _, cycle2 := mysqlTableDropOrder([]*TableInfo{a, b}); !cycle2 {
			t.Fatal("循环外键应识别 hasCycle=true")
		}
	})
}

func TestRestoreDropTargetsScannerAndNoCascade(t *testing.T) {
	t.Run("detects legacy CASCADE and parses PG targets", func(t *testing.T) {
		legacySQL := `
DROP VIEW IF EXISTS "public"."v_old" CASCADE;
DROP MATERIALIZED VIEW IF EXISTS "app"."mv_stats" CASCADE;
DROP TABLE IF EXISTS "public"."parents" CASCADE;
CREATE TABLE "public"."parents" (id int);
`
		targets, hasCascade, err := scanRestoreDropTargets(context.Background(), Postgres, strings.NewReader(legacySQL))
		if err != nil {
			t.Fatal(err)
		}
		if !hasCascade {
			t.Fatal("旧版含 CASCADE 的 PG 备份应标记 hasCascade=true")
		}
		if len(targets) != 3 {
			t.Fatalf("应识别 3 个 DROP 目标，实际 %d：%+v", len(targets), targets)
		}
	})

	t.Run("safe non-cascade PG dump and MySQL dump", func(t *testing.T) {
		safePG := `
DROP VIEW IF EXISTS "public"."v2";
DROP VIEW IF EXISTS "public"."v1";
DO $$ DECLARE r record; BEGIN NULL; END $$;
DROP TABLE IF EXISTS "public"."parents";
`
		targets, hasCascade, err := scanRestoreDropTargets(context.Background(), Postgres, strings.NewReader(safePG))
		if err != nil {
			t.Fatal(err)
		}
		if hasCascade {
			t.Fatal("新版无 CASCADE 备份不应标记 hasCascade")
		}
		if len(targets) != 3 {
			t.Fatalf("应识别 3 个目标，实际 %d", len(targets))
		}

		mysqlSQL := "SET FOREIGN_KEY_CHECKS = 0;\nDROP TABLE IF EXISTS `parents`;\nDROP VIEW IF EXISTS `v1`;\n"
		mTargets, mCascade, err := scanRestoreDropTargets(context.Background(), MySQL, strings.NewReader(mysqlSQL))
		if err != nil {
			t.Fatal(err)
		}
		if mCascade || len(mTargets) != 2 {
			t.Fatalf("MySQL DROP 目标解析异常：cascade=%v targets=%+v", mCascade, mTargets)
		}
	})
}

func TestFinishQuerySessionMutationExportGuard(t *testing.T) {
	col := []Column{{Name: "id"}}

	t.Run("SET before SELECT keeps CanExport for session-pinned export", func(t *testing.T) {
		stmts := []string{"SET search_path = app", "SELECT * FROM items"}
		rs, err := finishQuery(Postgres, stmts, []Result{
			{SQL: stmts[0]},
			{SQL: stmts[1], Columns: col},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !rs[1].CanExport {
			t.Fatal("前置 SET search_path 后紧跟 SELECT 应允许使用当前会话导出")
		}
	})

	t.Run("later SET/USE invalidates earlier SELECT CanExport", func(t *testing.T) {
		stmts := []string{"SET search_path = a", "SELECT * FROM items", "SET search_path = b", "SELECT * FROM items"}
		rs, err := finishQuery(Postgres, stmts, []Result{
			{SQL: stmts[0]},
			{SQL: stmts[1], Columns: col},
			{SQL: stmts[2]},
			{SQL: stmts[3], Columns: col},
		})
		if err != nil {
			t.Fatal(err)
		}
		if rs[1].CanExport {
			t.Fatal("后续语句再次改变 search_path 时，前面的 SELECT 结果不应允许按当前会话重放导出")
		}
		if !rs[3].CanExport {
			t.Fatal("最后一次 SET 之后的 SELECT 应允许按当前会话导出")
		}
	})

	t.Run("Export with missing session rejects instead of silently using blank connection", func(t *testing.T) {
		cl := &Client{Conn: Conn{Kind: Postgres}, sessions: map[string]*session{}}
		_, err := cl.Export(context.Background(), "app", ExportOptions{
			Format:  "csv",
			Out:     t.TempDir() + "/out.csv",
			Query:   "SELECT 1",
			Session: "missing-sid",
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "会话") {
			t.Fatalf("缺失查询会话时 Export 应明确报错，实际：%v", err)
		}
	})

	// 顺带校验 search_path 解析与 SQLite 真实会话事务/导出回归
	t.Run("PG search_path drop target resolution and MySQL non-cascade", func(t *testing.T) {
		pgSQL := "SET search_path = app, public;\nDROP TABLE IF EXISTS orders;\n"
		targets, hasCascade, err := scanRestoreDropTargets(context.Background(), Postgres, strings.NewReader(pgSQL))
		if err != nil || hasCascade || len(targets) != 1 || targets[0].schema != "app" || targets[0].name != "orders" {
			t.Fatalf("应按 SET search_path 解析未限定 DROP 目标：cascade=%v targets=%+v err=%v", hasCascade, targets, err)
		}
		mySQL := "DROP TABLE IF EXISTS `orders` CASCADE;\n"
		_, mCascade, err := scanRestoreDropTargets(context.Background(), MySQL, strings.NewReader(mySQL))
		if err != nil || mCascade {
			t.Fatalf("MySQL 的无操作 CASCADE 不应标记 hasCascade=true：cascade=%v err=%v", mCascade, err)
		}
	})

	_ = bytes.Buffer{}
}
