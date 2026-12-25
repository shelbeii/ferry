package dbx

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func livePGClient(t *testing.T, dbName string) *Client {
	t.Helper()
	portStr := os.Getenv("FERRY_TEST_PG_PORT")
	if portStr == "" {
		t.Skip("设置 FERRY_TEST_PG_PORT 后运行真实 PostgreSQL 回归测试")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("无效 FERRY_TEST_PG_PORT=%q：%v", portStr, err)
	}
	host := os.Getenv("FERRY_TEST_PG_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	user := os.Getenv("FERRY_TEST_PG_USER")
	if user == "" {
		user = "postgres"
	}
	pass := os.Getenv("FERRY_TEST_PG_PASS")
	if pass == "" {
		pass = "postgres"
	}
	cn := &Conn{ID: "live-pg-" + t.Name(), Name: "live-pg", Kind: Postgres, Host: host, Port: port, User: user, Database: dbName, TLS: "off"}
	cl, err := connect(context.Background(), cn, "live-pg", pass, nil)
	if err != nil {
		t.Fatalf("连接测试 PG 失败：%v", err)
	}
	t.Cleanup(cl.close)
	return cl
}

func liveMySQLClient(t *testing.T, dbName string) *Client {
	t.Helper()
	portStr := os.Getenv("FERRY_TEST_MYSQL_PORT")
	if portStr == "" {
		t.Skip("设置 FERRY_TEST_MYSQL_PORT 后运行真实 MySQL 回归测试")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("无效 FERRY_TEST_MYSQL_PORT=%q：%v", portStr, err)
	}
	host := os.Getenv("FERRY_TEST_MYSQL_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	user := os.Getenv("FERRY_TEST_MYSQL_USER")
	if user == "" {
		user = "root"
	}
	pass := os.Getenv("FERRY_TEST_MYSQL_PASS")
	if pass == "" {
		pass = "root"
	}
	cn := &Conn{ID: "live-mysql-" + t.Name(), Name: "live-mysql", Kind: MySQL, Host: host, Port: port, User: user, Database: dbName, TLS: "off"}
	cl, err := connect(context.Background(), cn, "live-mysql", pass, nil)
	if err != nil {
		t.Fatalf("连接测试 MySQL 失败：%v", err)
	}
	t.Cleanup(cl.close)
	return cl
}

func TestLivePostgresRegressions(t *testing.T) {
	ctx := context.Background()
	admin := livePGClient(t, "postgres")
	adb, err := admin.DB(ctx, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	recreateDB := func(name string) {
		_, _ = adb.ExecContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
		_, _ = adb.ExecContext(ctx, `DROP DATABASE IF EXISTS `+Quote(Postgres, name))
		if _, err := adb.ExecContext(ctx, `CREATE DATABASE `+Quote(Postgres, name)); err != nil {
			t.Fatalf("建库 %s 失败：%v", name, err)
		}
		t.Cleanup(func() {
			_, _ = adb.ExecContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
			_, _ = adb.ExecContext(ctx, `DROP DATABASE IF EXISTS `+Quote(Postgres, name))
		})
	}

	t.Run("F01_PG_MigrationRetryRestoresPKAndFK", func(t *testing.T) {
		recreateDB("ferry_f01_src")
		recreateDB("ferry_f01_dst")
		src := livePGClient(t, "ferry_f01_src")
		dst := livePGClient(t, "ferry_f01_dst")
		sdb, _ := src.DB(ctx, "ferry_f01_src")
		ddb, _ := dst.DB(ctx, "ferry_f01_dst")
		for _, q := range []string{
			`CREATE TABLE parents (id int PRIMARY KEY, code text UNIQUE)`,
			`CREATE TABLE children (id int PRIMARY KEY, parent_id int REFERENCES parents(id))`,
			`INSERT INTO parents VALUES (1, 'p1')`,
			`INSERT INTO children VALUES (10, 1)`,
		} {
			if _, err := sdb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		// 模拟上次并行迁移在目标库提交了裸表后中断（无 PK/UK/FK，且 parents 已有数据）
		for _, q := range []string{
			`CREATE TABLE parents (id int NOT NULL, code text)`,
			`CREATE TABLE children (id int NOT NULL, parent_id int)`,
			`INSERT INTO parents VALUES (1, 'p1')`,
		} {
			if _, err := ddb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		// 使用 skip 重试：parents 跳过复制，children 复制，且两表缺失的 PK/UK/FK 均必须自动补齐
		_, err := src.Migrate(ctx, "ferry_f01_src", dst, MigrationOptions{
			TargetDB: "ferry_f01_dst", Whole: true, IfExists: "skip", Concurrency: 2,
		}, nil, nil)
		if err != nil {
			t.Fatalf("PG 迁移重试失败：%v", err)
		}
		if _, err := ddb.ExecContext(ctx, `INSERT INTO children VALUES (20, 999)`); err == nil {
			t.Fatal("重试后外键约束应生效并拒绝孤儿行 (20, 999)")
		}
		// 验证创建全新带 PK+INCLUDE+DEFERRABLE 表（t.Create == true）不会触发 42P16 双主键错误
		recreateDB("ferry_f01_fresh_dst")
		freshDst := livePGClient(t, "ferry_f01_fresh_dst")
		if _, err := src.Migrate(ctx, "ferry_f01_src", freshDst, MigrationOptions{
			TargetDB: "ferry_f01_fresh_dst", Whole: true, Concurrency: 2,
		}, nil, nil); err != nil {
			t.Fatalf("PG 全新空库迁移建表（t.Create==true）失败：%v", err)
		}

		// 验证 F01 冲突中止：目标表存在用户自建额外索引时，PlanMigration 必须列出差异并中止
		recreateDB("ferry_f01_conflict_dst")
		confDst := livePGClient(t, "ferry_f01_conflict_dst")
		cdb, _ := confDst.DB(ctx, "ferry_f01_conflict_dst")
		for _, q := range []string{
			`CREATE TABLE parents (id int PRIMARY KEY, code text UNIQUE)`,
			`CREATE INDEX idx_user_extra ON parents (code)`,
		} {
			if _, err := cdb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := src.PlanMigration(ctx, "ferry_f01_src", confDst, MigrationOptions{
			TargetDB: "ferry_f01_conflict_dst", IfExists: "skip", Tables: []MigrationTable{{Schema: "public", Name: "parents"}},
		}); err == nil || !strings.Contains(err.Error(), "idx_user_extra") {
			t.Fatalf("目标表存在用户自建额外索引时 PlanMigration 应中止并列出 idx_user_extra，实际：%v", err)
		}

		// 验证 F01 SERIAL OWNED BY 修复：即使目标端残留未 OWNED BY 的序列，replace 重试也能自动修复并同步序列值
		recreateDB("ferry_f01_serial_src")
		recreateDB("ferry_f01_serial_dst")
		serSrc := livePGClient(t, "ferry_f01_serial_src")
		serDst := livePGClient(t, "ferry_f01_serial_dst")
		ssdb, _ := serSrc.DB(ctx, "ferry_f01_serial_src")
		sddb, _ := serDst.DB(ctx, "ferry_f01_serial_dst")
		for _, q := range []string{
			`CREATE TABLE seq_items (id serial PRIMARY KEY, name text)`,
			`INSERT INTO seq_items (name) VALUES ('a'), ('b'), ('c')`,
		} {
			if _, err := ssdb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		// 模拟旧版并行中断残留：序列已创建但尚未 OWNED BY，表为裸表
		for _, q := range []string{
			`CREATE SEQUENCE public.seq_items_id_seq`,
			`CREATE TABLE public.seq_items (id integer NOT NULL DEFAULT nextval('public.seq_items_id_seq'::regclass), name text)`,
			`INSERT INTO public.seq_items VALUES (1, 'a')`,
		} {
			if _, err := sddb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := serSrc.Migrate(ctx, "ferry_f01_serial_src", serDst, MigrationOptions{
			TargetDB: "ferry_f01_serial_dst", Whole: true, IfExists: "replace", Concurrency: 1,
		}, nil, nil); err != nil {
			t.Fatalf("PG SERIAL 序列 OWNED BY 重试修复失败：%v", err)
		}
		var newID int
		if err := sddb.QueryRowContext(ctx, `INSERT INTO seq_items (name) VALUES ('d') RETURNING id`).Scan(&newID); err != nil {
			t.Fatalf("同步序列后插入新行失败：%v", err)
		}
		if newID <= 3 {
			t.Fatalf("同步序列后新插入 ID 应 > 3，实际 %d", newID)
		}
	})

	t.Run("F02_F03_F04_F05_F06_F23_F24_F26_PG_DumpRestoreAndSessionExport", func(t *testing.T) {
		recreateDB("ferry_pg_full_src")
		recreateDB("ferry_pg_full_dst")
		src := livePGClient(t, "ferry_pg_full_src")
		dst := livePGClient(t, "ferry_pg_full_dst")
		sdb, _ := src.DB(ctx, "ferry_pg_full_src")
		ddb, _ := dst.DB(ctx, "ferry_pg_full_dst")

		setup := []string{
			`CREATE TABLE pk_inc (id int, label text, CONSTRAINT pk_inc_pkey PRIMARY KEY (id) INCLUDE (label) DEFERRABLE INITIALLY DEFERRED)`,
			`INSERT INTO pk_inc VALUES (1, 'a')`,
			`CREATE TABLE trg_tbl (id int PRIMARY KEY)`,
			`CREATE FUNCTION add_hundred() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.id := NEW.id + 100; RETURN NEW; END $$`,
			`CREATE TRIGGER addnum BEFORE INSERT ON trg_tbl FOR EACH ROW EXECUTE FUNCTION add_hundred()`,
			`ALTER TABLE trg_tbl DISABLE TRIGGER addnum`,
			`INSERT INTO trg_tbl VALUES (1)`,
			`CREATE TABLE items (id int PRIMARY KEY)`,
			`CREATE VIEW v_pos WITH (security_barrier = true) AS SELECT * FROM items WHERE id > 0 WITH LOCAL CHECK OPTION`,
			`CREATE TABLE gen_only (f int GENERATED ALWAYS AS (42) STORED)`,
			`INSERT INTO gen_only DEFAULT VALUES`,
			`INSERT INTO gen_only DEFAULT VALUES`,
			`CREATE MATERIALIZED VIEW mv_items AS SELECT id FROM items`,
			`CREATE UNIQUE INDEX mv_items_id_uidx ON mv_items (id)`,
			`INSERT INTO items VALUES (10)`,
			`REFRESH MATERIALIZED VIEW mv_items`,
			`CREATE FUNCTION get_all_items() RETURNS SETOF items LANGUAGE sql AS $$ SELECT * FROM items $$`,
		}
		for _, q := range setup {
			if _, err := sdb.ExecContext(ctx, q); err != nil {
				t.Fatalf("setup %q 失败：%v", q, err)
			}
		}

		// F23: 指定不存在的表名必须报错
		if _, err := src.Dump(ctx, "ferry_pg_full_src", DumpOptions{
			Out: filepath.Join(t.TempDir(), "bad.sql"), Tables: []string{"items", "nonexistent_tbl"}, Data: true,
		}, nil); err == nil {
			t.Fatal("F23: 指定缺失表名应报错")
		}

		// 整库 Dump -> 导入新库验证 F03, F04, F05, F06, F26
		dumpFile := filepath.Join(t.TempDir(), "full.sql")
		if _, err := src.Dump(ctx, "ferry_pg_full_src", DumpOptions{Out: dumpFile, Data: true, Backup: true}, nil); err != nil {
			t.Fatalf("Dump 失败：%v", err)
		}
		if _, err := dst.ImportSQL(ctx, "ferry_pg_full_dst", ImportSQLOptions{File: dumpFile}, nil); err != nil {
			t.Fatalf("ImportSQL 失败：%v", err)
		}

		// F03: INCLUDE 列不得当成主键列，重复 id=1 必须被拒绝
		if _, err := ddb.ExecContext(ctx, `INSERT INTO pk_inc VALUES (1, 'b')`); err == nil {
			t.Fatal("F03: 还原后重复主键 id=1 必须被拒绝")
		}
		var pkDef string
		if err := ddb.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'public.pk_inc'::regclass AND contype = 'p'`).Scan(&pkDef); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pkDef, "INCLUDE (label)") || !strings.Contains(pkDef, "DEFERRABLE INITIALLY DEFERRED") {
			t.Fatalf("F03: 主键定义未保真：%s", pkDef)
		}

		// F04: 禁用触发器还原后依然保持禁用（插入 2 仍是 2，而不是 102）
		if _, err := ddb.ExecContext(ctx, `INSERT INTO trg_tbl VALUES (2)`); err != nil {
			t.Fatal(err)
		}
		var maxID int
		_ = ddb.QueryRowContext(ctx, `SELECT MAX(id) FROM trg_tbl`).Scan(&maxID)
		if maxID != 2 {
			t.Fatalf("F04: 禁用触发器被误启用，MAX(id)=%d want 2", maxID)
		}

		// F05: WITH LOCAL CHECK OPTION + security_barrier 保真，写 -1 必须被拒绝
		if _, err := ddb.ExecContext(ctx, `INSERT INTO v_pos VALUES (-1)`); err == nil {
			t.Fatal("F05: 视图 CHECK OPTION 丢失，违规写入 -1 应被拒绝")
		}

		// F06: 纯生成列表 2 行完整保留
		var genCnt int
		_ = ddb.QueryRowContext(ctx, `SELECT COUNT(*) FROM gen_only`).Scan(&genCnt)
		if genCnt != 2 {
			t.Fatalf("F06: 纯生成列表行数丢失，got=%d want 2", genCnt)
		}

		// F26: 物化视图唯一索引完整保留，支持 REFRESH CONCURRENTLY
		if _, err := ddb.ExecContext(ctx, `REFRESH MATERIALIZED VIEW CONCURRENTLY mv_items`); err != nil {
			t.Fatalf("F26: 还原后物化视图并发刷新失败：%v", err)
		}

		// 自包含原地二次还原（含返回 SETOF items 行类型的函数）：无外部依赖、无 CASCADE 也必须成功
		if _, err := dst.ImportSQL(ctx, "ferry_pg_full_dst", ImportSQLOptions{File: dumpFile}, nil); err != nil {
			t.Fatalf("F02: 含行类型函数的自包含全库备份原地二次还原失败：%v", err)
		}

		// F02: 库内新增外部子表外键、直接外部视图和传递外部视图（v2 -> ext_report -> items），均须检出且安全回滚
		for _, q := range []string{
			`CREATE TABLE ext_child (id int PRIMARY KEY, item_id int REFERENCES items(id))`,
			`CREATE VIEW ext_report AS SELECT id FROM items`,
			`CREATE VIEW ext_report_top AS SELECT id FROM ext_report`,
		} {
			if _, err := ddb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		chk, err := dst.CheckRestoreSQL(ctx, "ferry_pg_full_dst", dumpFile)
		if err != nil {
			t.Fatal(err)
		}
		if chk.HasCascade || len(chk.ExternalDeps) < 3 {
			t.Fatalf("F02: CheckRestoreSQL 应无 CASCADE 且识别至少 3 项外部依赖（含传递视图）：%+v", chk)
		}
		if _, err := dst.ImportSQL(ctx, "ferry_pg_full_dst", ImportSQLOptions{File: dumpFile}, nil); err == nil {
			t.Fatal("F02: 存在外部依赖时默认 ImportSQL 必须提前拦截")
		}
		// 即使显式跳过预检，PG 事务块 + 非 CASCADE DROP 也必须整体回滚，确保 mv_items/v_pos/gen_only/ext_report 均完好
		res, _ := dst.ImportSQL(ctx, "ferry_pg_full_dst", ImportSQLOptions{File: dumpFile, AllowExternalDeps: true}, nil)
		if res == nil || res.Failed == 0 {
			t.Fatal("F02: 存在外部依赖时 PG 非 CASCADE DROP 应报错并回滚")
		}
		for _, tbl := range []string{"ext_report", "mv_items", "v_pos", "gen_only"} {
			var c int
			if err := ddb.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+tbl).Scan(&c); err != nil {
				t.Fatalf("F02: 还原失败回滚后对象 %s 不应被破坏：%v", tbl, err)
			}
		}

		// F24: 缺少 COMMIT 的脚本必须报错
		txSQL := filepath.Join(t.TempDir(), "uncommitted.sql")
		_ = os.WriteFile(txSQL, []byte("BEGIN;\nINSERT INTO items VALUES (999);\n"), 0o600)
		txRes, txErr := dst.ImportSQL(ctx, "ferry_pg_full_dst", ImportSQLOptions{File: txSQL}, nil)
		if txErr == nil || txRes == nil || !txRes.UncommittedTx {
			t.Fatalf("F24: 缺少 COMMIT 时 ImportSQL 必须报错并标记 UncommittedTx：res=%+v err=%v", txRes, txErr)
		}

		// F08: 同会话 SET search_path 导出必须读取 shop.s_items 而非 public.s_items
		for _, q := range []string{
			`CREATE SCHEMA shop`,
			`CREATE TABLE public.s_items (v text)`,
			`CREATE TABLE shop.s_items (v text)`,
			`INSERT INTO public.s_items VALUES ('public')`,
			`INSERT INTO shop.s_items VALUES ('shop')`,
		} {
			if _, err := ddb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		sessionRows, err := dst.Query(ctx, "ferry_pg_full_dst", "SET search_path TO shop; SELECT v FROM s_items;", QueryOptions{Session: "tab-f08"})
		if err != nil || len(sessionRows) != 2 || sessionRows[1].SessionRev == 0 {
			t.Fatalf("查询未返回有效会话版本：%+v %v", sessionRows, err)
		}
		csvOut := filepath.Join(t.TempDir(), "session.csv")
		if _, err := dst.Export(ctx, "ferry_pg_full_dst", ExportOptions{Format: "csv", Out: csvOut, Query: "SELECT v FROM s_items", Session: "tab-f08", SessionRev: sessionRows[1].SessionRev}, nil); err != nil {
			t.Fatalf("F08: 同会话导出失败：%v", err)
		}
		b, _ := os.ReadFile(csvOut)
		if !strings.Contains(string(b), "shop") || strings.Contains(string(b), "public") {
			t.Fatalf("F08: 导出 CSV 来源错误：%q", string(b))
		}
	})
}

func TestLiveMySQLRegressions(t *testing.T) {
	ctx := context.Background()
	admin := liveMySQLClient(t, "")
	adb, err := admin.DB(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	recreateDB := func(name string) {
		_, _ = adb.ExecContext(ctx, `DROP DATABASE IF EXISTS `+Quote(MySQL, name))
		if _, err := adb.ExecContext(ctx, `CREATE DATABASE `+Quote(MySQL, name)); err != nil {
			t.Fatalf("建库 %s 失败：%v", name, err)
		}
		t.Cleanup(func() {
			_, _ = adb.ExecContext(ctx, `DROP DATABASE IF EXISTS `+Quote(MySQL, name))
		})
	}

	t.Run("F01_F06_F07_F08_F24_F25_MySQL", func(t *testing.T) {
		recreateDB("ferry_m_src")
		recreateDB("ferry_m_dst")
		recreateDB("ferry_m_other")
		src := liveMySQLClient(t, "ferry_m_src")
		dst := liveMySQLClient(t, "ferry_m_dst")
		sdb, _ := src.DB(ctx, "ferry_m_src")
		ddb, _ := dst.DB(ctx, "ferry_m_dst")
		odb, _ := admin.DB(ctx, "ferry_m_other")

		// F01: 源库父子表 + 目标库已有剥离外键的裸表，迁移重试应补齐外键
		for _, q := range []string{
			`CREATE TABLE parents (id INT PRIMARY KEY)`,
			`CREATE TABLE children (id INT PRIMARY KEY, parent_id INT NOT NULL, CONSTRAINT fk_p FOREIGN KEY (parent_id) REFERENCES parents(id))`,
			`INSERT INTO parents VALUES (1)`,
			`INSERT INTO children VALUES (10, 1)`,
		} {
			if _, err := sdb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		for _, q := range []string{
			`CREATE TABLE parents (id INT PRIMARY KEY)`,
			`CREATE TABLE children (id INT PRIMARY KEY, parent_id INT NOT NULL)`,
			`INSERT INTO parents VALUES (1)`,
		} {
			if _, err := ddb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := src.Migrate(ctx, "ferry_m_src", dst, MigrationOptions{
			TargetDB: "ferry_m_dst", Whole: true, IfExists: "replace", Concurrency: 1,
		}, nil, nil); err != nil {
			t.Fatalf("F01 MySQL 重试失败：%v", err)
		}
		if _, err := ddb.ExecContext(ctx, `INSERT INTO children VALUES (20, 999)`); err == nil {
			t.Fatal("F01 MySQL: 重试后外键应拒绝孤儿行")
		}

		// F06 + F25: 纯生成列表 + 触发器正文含 DEFINER 字面量
		for _, q := range []string{
			`CREATE TABLE gen_only (f INT GENERATED ALWAYS AS (42) STORED)`,
			`INSERT INTO gen_only () VALUES (), ()`,
			`CREATE TABLE notes (id INT PRIMARY KEY, msg TEXT)`,
			`CREATE TRIGGER trg_note BEFORE INSERT ON notes FOR EACH ROW SET NEW.msg = 'prefix DEFINER=` + "`x`@`%`" + ` suffix'`,
		} {
			if _, err := sdb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		dumpFile := filepath.Join(t.TempDir(), "mysql.sql")
		if _, err := src.Dump(ctx, "ferry_m_src", DumpOptions{Out: dumpFile, Data: true, Backup: true}, nil); err != nil {
			t.Fatalf("MySQL Dump 失败：%v", err)
		}
		recreateDB("ferry_m_restore")
		rst := liveMySQLClient(t, "ferry_m_restore")
		rdb, _ := rst.DB(ctx, "ferry_m_restore")
		if _, err := rst.ImportSQL(ctx, "ferry_m_restore", ImportSQLOptions{File: dumpFile}, nil); err != nil {
			t.Fatalf("MySQL ImportSQL 失败：%v", err)
		}
		var genCnt int
		_ = rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM gen_only`).Scan(&genCnt)
		if genCnt != 2 {
			t.Fatalf("F06 MySQL: 纯生成列表行数 got=%d want 2", genCnt)
		}
		if _, err := rdb.ExecContext(ctx, `INSERT INTO notes (id, msg) VALUES (1, '')`); err != nil {
			t.Fatal(err)
		}
		var msg string
		_ = rdb.QueryRowContext(ctx, `SELECT msg FROM notes WHERE id = 1`).Scan(&msg)
		if want := "prefix DEFINER=`x`@`%` suffix"; msg != want {
			t.Fatalf("F25 MySQL: 触发器字面量被改写：got=%q want=%q", msg, want)
		}

		// F07: 直接调用 Apply（无需传 ti）同样必须识别 MyISAM 非事务引擎并拒绝谎称「已全部撤销」
		if _, err := rdb.ExecContext(ctx, `CREATE TABLE myisam_t (id INT PRIMARY KEY) ENGINE=MyISAM`); err != nil {
			t.Fatal(err)
		}
		if _, err := rdb.ExecContext(ctx, `INSERT INTO myisam_t VALUES (1)`); err != nil {
			t.Fatal(err)
		}
		ti, err := rst.TableInfo(ctx, "ferry_m_restore", "", "myisam_t")
		if err != nil {
			t.Fatal(err)
		}
		stmts, err := ChangeSQL(MySQL, "ferry_m_restore", ti, []Change{
			{Op: "insert", Values: map[string]*string{"id": ptrStr("2")}},
			{Op: "insert", Values: map[string]*string{"id": ptrStr("1")}},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, aerr := rst.Apply(ctx, "ferry_m_restore", stmts)
		if aerr == nil || strings.Contains(aerr.Error(), "已全部撤销") || !strings.Contains(aerr.Error(), "不支持事务回滚") {
			t.Fatalf("F07 MyISAM 直接 Apply 错误提示不准确：%v", aerr)
		}

		// F02 MySQL: 旧备份还原前库内新增外部子表外键与外部视图，必须提前检出并阻止产生孤儿行
		for _, q := range []string{
			`INSERT INTO parents VALUES (3)`,
			`CREATE TABLE ext_child (id INT PRIMARY KEY, parent_id INT NOT NULL, CONSTRAINT fk_ext_p FOREIGN KEY (parent_id) REFERENCES parents(id))`,
			`INSERT INTO ext_child VALUES (1, 3)`,
			`CREATE VIEW ext_v_parents AS SELECT id FROM parents`,
		} {
			if _, err := rdb.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		chk, err := rst.CheckRestoreSQL(ctx, "ferry_m_restore", dumpFile)
		if err != nil {
			t.Fatalf("F02 MySQL CheckRestoreSQL 失败：%v", err)
		}
		if len(chk.ExternalDeps) < 2 {
			t.Fatalf("F02 MySQL CheckRestoreSQL 应同时检出外部外键与外部视图，实际：%+v", chk.ExternalDeps)
		}
		if _, err := rst.ImportSQL(ctx, "ferry_m_restore", ImportSQLOptions{File: dumpFile}, nil); err == nil {
			t.Fatal("F02 MySQL: 存在外部外键与视图时默认 ImportSQL 必须中止防孤儿行")
		}
		if res, err := rst.ImportSQL(ctx, "ferry_m_restore", ImportSQLOptions{File: dumpFile, AllowExternalDeps: true}, nil); err == nil || res != nil || chk.Blocked == "" {
			t.Fatalf("已确认也须在第一条 SQL 前阻止外部外键冲突，res=%+v err=%v", res, err)
		}
		var orphanCnt int
		_ = rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM ext_child ec LEFT JOIN parents p ON p.id = ec.parent_id WHERE p.id IS NULL`).Scan(&orphanCnt)
		if orphanCnt != 0 {
			t.Fatalf("F02 MySQL: 还原拦截后绝不能产生孤儿行，实际 orphan=%d", orphanCnt)
		}

		// F08: MySQL 同会话 USE ferry_m_other 导出必须读取另一个库
		_, _ = rdb.ExecContext(ctx, `CREATE TABLE shared_tbl (v VARCHAR(20))`)
		_, _ = rdb.ExecContext(ctx, `INSERT INTO shared_tbl VALUES ('restore_db')`)
		_, _ = odb.ExecContext(ctx, `CREATE TABLE shared_tbl (v VARCHAR(20))`)
		_, _ = odb.ExecContext(ctx, `INSERT INTO shared_tbl VALUES ('other_db')`)
		sessionRows, err := rst.Query(ctx, "ferry_m_restore", "USE ferry_m_other; SELECT v FROM shared_tbl;", QueryOptions{Session: "tab-m-f08"})
		if err != nil || len(sessionRows) != 2 || sessionRows[1].SessionRev == 0 {
			t.Fatalf("查询未返回有效会话版本：%+v %v", sessionRows, err)
		}
		csvOut := filepath.Join(t.TempDir(), "mysql_session.csv")
		if _, err := rst.Export(ctx, "ferry_m_restore", ExportOptions{Format: "csv", Out: csvOut, Query: "SELECT v FROM shared_tbl", Session: "tab-m-f08", SessionRev: sessionRows[1].SessionRev}, nil); err != nil {
			t.Fatalf("F08 MySQL 导出失败：%v", err)
		}
		b, _ := os.ReadFile(csvOut)
		if !strings.Contains(string(b), "other_db") || strings.Contains(string(b), "restore_db") {
			t.Fatalf("F08 MySQL 导出 CSV 来源错误：%q", string(b))
		}

		// F06: MySQL 直接迁移纯生成列表（不只是 Dump）也必须完整保留行数
		recreateDB("ferry_m_gen_dst")
		genDst := liveMySQLClient(t, "ferry_m_gen_dst")
		if _, err := src.Migrate(ctx, "ferry_m_src", genDst, MigrationOptions{
			TargetDB: "ferry_m_gen_dst", Tables: []MigrationTable{{Name: "gen_only"}},
		}, nil, nil); err != nil {
			t.Fatalf("F06 MySQL 直接迁移纯生成列表失败：%v", err)
		}
		gdb, _ := genDst.DB(ctx, "ferry_m_gen_dst")
		var migGenCnt int
		_ = gdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM gen_only`).Scan(&migGenCnt)
		if migGenCnt != 2 {
			t.Fatalf("F06 MySQL 直接迁移纯生成列表行数 got=%d want 2", migGenCnt)
		}

		// F01: MySQL 覆盖模式仅选父表而目标存在外部引用子表时，PlanMigration 必须中止防孤儿行
		if _, err := src.PlanMigration(ctx, "ferry_m_src", rst, MigrationOptions{
			TargetDB: "ferry_m_restore", IfExists: "replace", Tables: []MigrationTable{{Name: "parents"}},
		}); err == nil || !strings.Contains(err.Error(), "外键引用表") {
			t.Fatalf("F01 MySQL 覆盖模式存在未选外键子表时应中止，实际：%v", err)
		}

		// F24: MySQL 未提交事务必须报错
		txSQL := filepath.Join(t.TempDir(), "mysql_uncommitted.sql")
		_ = os.WriteFile(txSQL, []byte("START TRANSACTION;\nINSERT INTO parents VALUES (99);\n"), 0o600)
		txRes, txErr := rst.ImportSQL(ctx, "ferry_m_restore", ImportSQLOptions{File: txSQL}, nil)
		if txErr == nil || txRes == nil || !txRes.UncommittedTx {
			t.Fatalf("F24 MySQL: 缺少 COMMIT 时 ImportSQL 必须报错：res=%+v err=%v", txRes, txErr)
		}
	})
}

func ptrStr(s string) *string { return &s }
