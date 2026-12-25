package dbx

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStripMySQLDefinerHeaderOnly(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "view with literal DEFINER in SELECT body",
			in:   "CREATE ALGORITHM=UNDEFINED DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW `v` AS select 'DEFINER=`x`@`%` keep' AS `s`",
			want: "CREATE ALGORITHM=UNDEFINED SQL SECURITY DEFINER VIEW `v` AS select 'DEFINER=`x`@`%` keep' AS `s`",
		},
		{
			name: "trigger preserving DEFINER literal in body",
			in:   "CREATE DEFINER=`admin`@`%` TRIGGER `trg_a` BEFORE INSERT ON `t` FOR EACH ROW BEGIN SET NEW.note = 'DEFINER=`bob`@`127.0.0.1` literal'; END",
			want: "CREATE TRIGGER `trg_a` BEFORE INSERT ON `t` FOR EACH ROW BEGIN SET NEW.note = 'DEFINER=`bob`@`127.0.0.1` literal'; END",
		},
		{
			name: "procedure preserving DEFINER in comment and string",
			in:   "CREATE DEFINER=`root`@`%` PROCEDURE `p`()\nBEGIN\n  /* DEFINER=`c`@`%` comment */\n  SELECT 'DEFINER=`d`@`%` val';\nEND",
			want: "CREATE PROCEDURE `p`()\nBEGIN\n  /* DEFINER=`c`@`%` comment */\n  SELECT 'DEFINER=`d`@`%` val';\nEND",
		},
		{
			name: "function without header DEFINER leaves body untouched",
			in:   "CREATE FUNCTION `f`() RETURNS TEXT DETERMINISTIC RETURN 'DEFINER=`keep`@`%` yes'",
			want: "CREATE FUNCTION `f`() RETURNS TEXT DETERMINISTIC RETURN 'DEFINER=`keep`@`%` yes'",
		},
		{
			name: "CURRENT_USER definer",
			in:   "CREATE DEFINER = CURRENT_USER() PROCEDURE `p2`() SELECT 'DEFINER=`keep`@`%` '",
			want: "CREATE PROCEDURE `p2`() SELECT 'DEFINER=`keep`@`%` '",
		},
		{
			name: "versioned executable comment DEFINER with SQL SECURITY",
			in:   "CREATE ALGORITHM=UNDEFINED /*!50013 DEFINER=`root`@`localhost` SQL SECURITY DEFINER */ VIEW `v` AS select 1",
			want: "CREATE ALGORITHM=UNDEFINED /*!50013 SQL SECURITY DEFINER */ VIEW `v` AS select 1",
		},
		{
			name: "versioned executable comment containing only DEFINER",
			in:   "CREATE /*!50017 DEFINER=`root`@`localhost`*/ TRIGGER `trg` BEFORE INSERT ON `t` FOR EACH ROW SET NEW.x = 1",
			want: "CREATE TRIGGER `trg` BEFORE INSERT ON `t` FOR EACH ROW SET NEW.x = 1",
		},
		{
			name: "unquoted IP and hyphenated host/user",
			in:   "CREATE DEFINER=app-user@127.0.0.1 TRIGGER `t` BEFORE INSERT ON `x` FOR EACH ROW SET NEW.a = 1",
			want: "CREATE TRIGGER `t` BEFORE INSERT ON `x` FOR EACH ROW SET NEW.a = 1",
		},
		{
			name: "unquoted dotted hostname",
			in:   "CREATE DEFINER=root@my-host.local PROCEDURE `p`() SELECT 1",
			want: "CREATE PROCEDURE `p`() SELECT 1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stripMySQLDefiner(tc.in)
			if got != tc.want {
				t.Fatalf("stripMySQLDefiner mismatch:\n got: %s\nwant: %s", got, tc.want)
			}
		})
	}
}

func TestPGDDLPreservesPKIncludeDeferrableAndViewOptionsAndMatviewIndexes(t *testing.T) {
	t.Run("PK INCLUDE and DEFERRABLE", func(t *testing.T) {
		ti := &TableInfo{
			Schema:     "public",
			Name:       "orders",
			Type:       "table",
			PKName:     "orders_pkey",
			PrimaryKey: []string{"id"},
			pkDef:      "PRIMARY KEY (id) INCLUDE (payload) DEFERRABLE INITIALLY DEFERRED",
			Columns: []ColumnInfo{
				{Name: "id", Type: "integer", Nullable: false, Key: true},
				{Name: "payload", Type: "text", Nullable: true},
			},
		}
		ddl := pgDDL(ti, nil)
		if !strings.Contains(ddl, `CONSTRAINT "orders_pkey" PRIMARY KEY (id) INCLUDE (payload) DEFERRABLE INITIALLY DEFERRED`) {
			t.Fatalf("pgDDL 应保留完整 PK INCLUDE 与 DEFERRABLE，实际：\n%s", ddl)
		}
	})

	t.Run("view reloptions CHECK OPTION and security_invoker", func(t *testing.T) {
		ddl := buildPGViewDDL("v", `"public"."v_sec"`, "SELECT id FROM items WHERE active;", "security_invoker=true\x1fsecurity_barrier=true\x1fcheck_option=local", nil)
		if !strings.Contains(ddl, `CREATE VIEW "public"."v_sec" WITH (security_invoker=true, security_barrier=true) AS`) {
			t.Fatalf("视图 DDL 缺少 WITH security options：\n%s", ddl)
		}
		if !strings.HasSuffix(ddl, "WITH LOCAL CHECK OPTION") {
			t.Fatalf("视图 DDL 缺少 WITH LOCAL CHECK OPTION：\n%s", ddl)
		}
	})

	t.Run("materialized view retains indexes", func(t *testing.T) {
		ddl := buildPGViewDDL("m", `"public"."mv_sales"`, "SELECT id, total FROM sales;", "fillfactor=80", []IndexInfo{
			{Name: "mv_sales_id_uidx", Unique: true, rawDef: `CREATE UNIQUE INDEX mv_sales_id_uidx ON public.mv_sales USING btree (id)`},
		})
		if !strings.Contains(ddl, `CREATE MATERIALIZED VIEW "public"."mv_sales" WITH (fillfactor=80) AS`) {
			t.Fatalf("物化视图 DDL 缺少存储参数：\n%s", ddl)
		}
		if !strings.Contains(ddl, `CREATE UNIQUE INDEX mv_sales_id_uidx ON public.mv_sales USING btree (id)`) {
			t.Fatalf("物化视图 DDL 缺少索引定义：\n%s", ddl)
		}
		if stmts := Split(Postgres, ddl); len(stmts) != 2 {
			t.Fatalf("物化视图含 1 个索引应可拆为 2 条 SQL，实际 %d 条：%v", len(stmts), stmts)
		}
	})
}

func TestIsTransactionalEngine(t *testing.T) {
	if !IsTransactionalEngine(MySQL, "InnoDB") || !IsTransactionalEngine(MySQL, "innodb") || !IsTransactionalEngine(MySQL, "") {
		t.Fatal("InnoDB 或空引擎应视为事务引擎")
	}
	for _, eng := range []string{"MyISAM", "MEMORY", "CSV", "ARCHIVE", "Aria"} {
		if IsTransactionalEngine(MySQL, eng) {
			t.Fatalf("MySQL %s 不应视为事务引擎", eng)
		}
	}
	if !IsTransactionalEngine(Postgres, "heap") {
		t.Fatal("PostgreSQL 应始终视为事务引擎")
	}
}

func TestSavedCaseDistinctDatabasesAndLegacyMigration(t *testing.T) {
	home := savedHome(t)

	// 1. Sales 与 sales 必须映射到不同目录，查询和备份完全隔离
	if QueriesDir("c1", "Sales") == QueriesDir("c1", "sales") {
		t.Fatalf("Sales 与 sales 目录不应相同：%s", QueriesDir("c1", "Sales"))
	}
	if _, err := SaveQuery("c1", "Sales", "daily", "", "SELECT 'upper';", false); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveQuery("c1", "sales", "daily", "", "SELECT 'lower';", false); err != nil {
		t.Fatal(err)
	}
	gotUpper, err := ReadQuery("c1", "Sales", "daily")
	if err != nil || gotUpper != "SELECT 'upper';" {
		t.Fatalf("Sales 查询被串库：got=%q err=%v", gotUpper, err)
	}
	gotLower, err := ReadQuery("c1", "sales", "daily")
	if err != nil || gotLower != "SELECT 'lower';" {
		t.Fatalf("sales 查询被串库：got=%q err=%v", gotLower, err)
	}

	// 备份隔离
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	bp1, err := NewBackupPath("c1", "Sales", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bp1, []byte("-- Sales backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if list, err := ListBackups("c1", "sales"); err != nil || len(list) != 0 {
		t.Fatalf("sales 不应看到 Sales 的备份：%+v %v", list, err)
	}
	if list, err := ListBackups("c1", "Sales"); err != nil || len(list) != 1 {
		t.Fatalf("Sales 应看到自己的 1 份备份：%+v %v", list, err)
	}

	// 2. 老用户升级前遗留的大写目录（LegacyDB）在先访问小写 legacydb 时不丢失且不串库
	legacyDir := filepath.Join(home, "db", "queries", "c2", "LegacyDB")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "q1.sql"), []byte("SELECT 'legacy-upper';"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 先访问小写 legacydb：不得误读 LegacyDB 的 q1.sql
	if items, err := ListQueries("c2", "legacydb"); err != nil || len(items) != 0 {
		t.Fatalf("小写库不应误读旧版大写目录数据：%+v %v", items, err)
	}
	// 再访问 LegacyDB：自动迁移并完整保留 q1.sql
	if got, err := ReadQuery("c2", "LegacyDB", "q1"); err != nil || got != "SELECT 'legacy-upper';" {
		t.Fatalf("旧版大写目录迁移后应完整保留数据：got=%q err=%v", got, err)
	}
}

func TestRenameQueryCaseCollisionOnCaseSensitiveFS(t *testing.T) {
	savedHome(t)
	if _, err := SaveQuery("c1", "shop", "report", "", "SELECT 'lower';", false); err != nil {
		t.Fatal(err)
	}
	// 探测当前测试目录所在文件系统是否大小写敏感
	probePath := filepath.Join(QueriesDir("c1", "shop"), "Report.sql")
	_, statErr := os.Stat(probePath)
	caseSensitive := os.IsNotExist(statErr)
	if !caseSensitive {
		// Windows/macOS 大小写不敏感文件系统：仅改大小写应成功且保留原内容
		if n, err := RenameQuery("c1", "shop", "report", "Report"); err != nil || n != "Report" {
			t.Fatalf("大小写不敏感系统上改大小写应成功：%s %v", n, err)
		}
		return
	}
	// Linux 大小写敏感文件系统：若已存在独立的 Report.sql，绝不允许静默覆写
	if _, err := SaveQuery("c1", "shop", "Report", "", "SELECT 'UPPER_IMPORTANT';", false); err != nil {
		t.Fatal(err)
	}
	if _, err := RenameQuery("c1", "shop", "report", "Report"); err == nil {
		t.Fatal("大小写敏感文件系统上存在独立 Report.sql 时，重命名 report -> Report 必须报错而非静默覆写")
	}
	got, err := ReadQuery("c1", "shop", "Report")
	if err != nil || got != "SELECT 'UPPER_IMPORTANT';" {
		t.Fatalf("原有 Report.sql 内容遭到破坏：got=%q err=%v", got, err)
	}
}

func TestResolveDumpTablesAmbiguityAndQualifiedNames(t *testing.T) {
	all := []Table{
		{Schema: "public", Name: "foo", Type: "table"},
		{Schema: "other", Name: "foo", Type: "table"},
		{Schema: "shop", Name: "orders", Type: "table"},
	}
	// 无 schemaFilter 时裸表名 foo 在多模式下必须报歧义错，不得静默导出两张表
	if _, err := resolveDumpTables(Postgres, "", []string{"foo"}, all); err == nil || !strings.Contains(err.Error(), "歧义") {
		t.Fatalf("同名不同模式应报歧义错误，实际：%v", err)
	}
	// 使用模式限定名 shop.orders / other.foo 必须精确匹配
	got, err := resolveDumpTables(Postgres, "", []string{"other.foo", "shop.orders"}, all)
	if err != nil || len(got) != 2 || got[0].Schema != "other" || got[1].Name != "orders" {
		t.Fatalf("模式限定名应精确匹配：got=%+v err=%v", got, err)
	}
	// 空表名必须拒绝
	if _, err := resolveDumpTables(Postgres, "", []string{""}, all); err == nil {
		t.Fatal("空表名必须报错")
	}
}

func TestSavedReservedNamesAndLegacyMigrationConflict(t *testing.T) {
	home := savedHome(t)
	if _, err := CheckFileName("CON"); err == nil {
		t.Fatal("CheckFileName 应拒绝 Windows 保留名 CON")
	}
	if _, err := CheckFileName("nul.txt"); err == nil {
		t.Fatal("CheckFileName 应拒绝 Windows 保留名 nul.txt")
	}
	// 制造旧版大小写目录冲突：同时存在 LegacyMix 与其迁移目标目录，访问小写 legacymix 时必须报错阻断防串库
	base := filepath.Join(home, "db", "queries", "c9")
	legacyDir := filepath.Join(base, "LegacyMix")
	targetMigrated := filepath.Join(base, dirPart("LegacyMix"))
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(targetMigrated, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ListQueries("c9", "legacymix"); err == nil || !strings.Contains(err.Error(), "冲突") {
		t.Fatalf("存在历史大小写目录冲突时应报错阻断防串库，实际：%v", err)
	}
}

func TestSQLiteImportUncommittedTxAndSessionExport(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.sqlite")
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cl := &Client{
		Conn:     Conn{ID: "sq1", Kind: SQLite, File: dbPath},
		dbs:      map[string]*sql.DB{},
		sessions: map[string]*session{},
	}
	defer cl.close()
	db, err := cl.DB(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		t.Fatal(err)
	}

	// F24: SQLite 脚本内前一条已提交，后一条未提交事务在 EOF 自动回滚，且 LastSuccessfulStatement 退回 1
	sqlFile := filepath.Join(t.TempDir(), "uncommitted.sql")
	if err := os.WriteFile(sqlFile, []byte("INSERT INTO items VALUES (1, 'committed');\nBEGIN;\nINSERT INTO items VALUES (2, 'uncommitted');\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := cl.ImportSQL(t.Context(), "main", ImportSQLOptions{File: sqlFile}, nil)
	if err == nil || res == nil || !res.UncommittedTx {
		t.Fatalf("SQLite 缺 COMMIT 应报错并回滚：res=%+v err=%v", res, err)
	}
	if res.LastSuccessfulStatement != 1 {
		t.Fatalf("回滚未提交事务后 LastSuccessfulStatement 应回退到已提交语句 1，实际 %d", res.LastSuccessfulStatement)
	}
	var cnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("未提交事务应已回滚，表内应仅保留 1 行，实际 %d", cnt)
	}

	// F08: 可写 SQLite 同会话临时表导出必须复用该查询会话，并且跨批次会话变更后拒绝旧 sessionRev 导出
	rs, err := cl.Query(t.Context(), "main", "CREATE TEMP TABLE tmp_e(v TEXT); INSERT INTO tmp_e VALUES ('from-temp'); SELECT v FROM tmp_e;", QueryOptions{Session: "sq-tab"})
	if err != nil {
		t.Fatalf("SQLite 临时表查询失败：%v", err)
	}
	lastRes := rs[len(rs)-1]
	if !lastRes.CanExport || lastRes.SessionRev == 0 {
		t.Fatalf("预期最后一条查询可导出且携带 SessionRev：%+v", lastRes)
	}
	outCSV := filepath.Join(t.TempDir(), "temp.csv")
	if _, err := cl.Export(t.Context(), "main", ExportOptions{Format: "csv", Out: outCSV, Query: "SELECT v FROM tmp_e", Session: "sq-tab", SessionRev: lastRes.SessionRev}, nil); err != nil {
		t.Fatalf("SQLite 同会话临时表导出失败：%v", err)
	}
	raw, _ := os.ReadFile(outCSV)
	if !strings.Contains(string(raw), "from-temp") {
		t.Fatalf("导出内容缺少临时表数据：%q", string(raw))
	}
	// 再次改会话状态后，用旧 SessionRev 导出必须报错拦截
	if _, err := cl.Query(t.Context(), "main", "DROP TABLE tmp_e;", QueryOptions{Session: "sq-tab"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Export(t.Context(), "main", ExportOptions{Format: "csv", Out: filepath.Join(t.TempDir(), "stale.csv"), Query: "SELECT 1", Session: "sq-tab", SessionRev: lastRes.SessionRev}, nil); err == nil {
		t.Fatal("会话状态变更后，携带旧 SessionRev 的导出必须被拒绝")
	}
}
