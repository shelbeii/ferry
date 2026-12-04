package dbx

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	sqlite "github.com/ncruces/go-sqlite3/driver"
)

func TestDecodePGTriggerType(t *testing.T) {
	cases := []struct {
		name            string
		tgtype          int
		wantTiming      string
		wantEvent       string
		wantOrientation string
	}{
		{"before insert row", (1 << 0) | (1 << 1) | (1 << 2), "BEFORE", "INSERT", "ROW"},
		{"after update or delete row", (1 << 0) | (1 << 4) | (1 << 3), "AFTER", "UPDATE OR DELETE", "ROW"},
		{"instead of insert or update or delete row", (1 << 0) | (1 << 6) | (1 << 2) | (1 << 4) | (1 << 3), "INSTEAD OF", "INSERT OR UPDATE OR DELETE", "ROW"},
		{"after truncate statement", 1 << 5, "AFTER", "TRUNCATE", "STATEMENT"},
		{"before all events statement", (1 << 1) | (1 << 2) | (1 << 3) | (1 << 4) | (1 << 5), "BEFORE", "INSERT OR UPDATE OR DELETE OR TRUNCATE", "STATEMENT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			timing, event, orientation := decodePGTriggerType(tc.tgtype)
			if timing != tc.wantTiming || event != tc.wantEvent || orientation != tc.wantOrientation {
				t.Fatalf("decodePGTriggerType(%d) = (%q, %q, %q), want (%q, %q, %q)",
					tc.tgtype, timing, event, orientation, tc.wantTiming, tc.wantEvent, tc.wantOrientation)
			}
		})
	}
}

func TestTriggerSQL(t *testing.T) {
	valid := []struct {
		name string
		in   string
		want string
	}{
		{
			"mysql simple trailing semicolon",
			"CREATE TRIGGER `trg_u` BEFORE INSERT ON `users` FOR EACH ROW SET NEW.a = 1; ; ",
			"CREATE TRIGGER `trg_u` BEFORE INSERT ON `users` FOR EACH ROW SET NEW.a = 1",
		},
		{
			"mysql definer and begin end",
			"-- comment\n/* block */\nCREATE DEFINER=`root`@`%` TRIGGER trg_u AFTER UPDATE ON users FOR EACH ROW BEGIN SET @x = 1; END;",
			"-- comment\n/* block */\nCREATE DEFINER=`root`@`%` TRIGGER trg_u AFTER UPDATE ON users FOR EACH ROW BEGIN SET @x = 1; END",
		},
		{
			"postgres create or replace",
			"CREATE OR REPLACE TRIGGER trg_u BEFORE INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.fn();",
			"CREATE OR REPLACE TRIGGER trg_u BEFORE INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.fn()",
		},
		{
			"postgres constraint trigger",
			"CREATE CONSTRAINT TRIGGER trg_c AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION public.chk()",
			"CREATE CONSTRAINT TRIGGER trg_c AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION public.chk()",
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := TriggerSQL(tc.in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	invalid := []struct {
		name    string
		in      string
		wantErr string
	}{
		{"empty", "  ;  ", "空的"},
		{"delimiter", "DELIMITER $$\nCREATE TRIGGER t BEFORE INSERT ON u FOR EACH ROW BEGIN END$$", "DELIMITER"},
		{"select", "SELECT 1", "CREATE TRIGGER"},
		{"create table", "CREATE TABLE t (id INT)", "CREATE TRIGGER"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := TriggerSQL(tc.in); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("TriggerSQL(%q) err = %v, want substring %q", tc.in, err, tc.wantErr)
			}
		})
	}
}

func TestTriggerOpSQL(t *testing.T) {
	// MySQL drop-trigger
	sqls, err := OpSQL(MySQL, "shop", "", "drop-trigger", []string{"trg_orders"})
	if err != nil || len(sqls) != 1 || sqls[0] != "DROP TRIGGER `shop`.`trg_orders`" {
		t.Fatalf("mysql drop-trigger: %v %v", sqls, err)
	}
	// MySQL enable/disable unsupported
	if _, err := OpSQL(MySQL, "shop", "", "enable-trigger", []string{"trg_orders", "orders"}); err == nil {
		t.Fatal("mysql enable-trigger should fail")
	}
	if _, err := OpSQL(MySQL, "shop", "", "disable-trigger", []string{"trg_orders", "orders"}); err == nil {
		t.Fatal("mysql disable-trigger should fail")
	}

	// SQLite drop-trigger
	sqls, err = OpSQL(SQLite, "main", "", "drop-trigger", []string{"trg_items"})
	if err != nil || len(sqls) != 1 || sqls[0] != `DROP TRIGGER "trg_items"` {
		t.Fatalf("sqlite drop-trigger: %v %v", sqls, err)
	}
	if _, err := OpSQL(SQLite, "main", "", "disable-trigger", []string{"trg_items", "items"}); err == nil {
		t.Fatal("sqlite disable-trigger should fail")
	}

	// PostgreSQL drop/enable/disable
	sqls, err = OpSQL(Postgres, "app", "audit", "drop-trigger", []string{"trg_orders", "orders"})
	if err != nil || len(sqls) != 1 || sqls[0] != `DROP TRIGGER "trg_orders" ON "audit"."orders"` {
		t.Fatalf("pg drop-trigger: %v %v", sqls, err)
	}
	sqls, err = OpSQL(Postgres, "app", "public", "enable-trigger", []string{"trg_orders", "orders"})
	if err != nil || len(sqls) != 1 || sqls[0] != `ALTER TABLE "public"."orders" ENABLE TRIGGER "trg_orders"` {
		t.Fatalf("pg enable-trigger: %v %v", sqls, err)
	}
	sqls, err = OpSQL(Postgres, "app", "audit", "disable-trigger", []string{"trg_orders", "orders"})
	if err != nil || len(sqls) != 1 || sqls[0] != `ALTER TABLE "audit"."orders" DISABLE TRIGGER "trg_orders"` {
		t.Fatalf("pg disable-trigger: %v %v", sqls, err)
	}
	if _, err := OpSQL(Postgres, "app", "public", "drop-trigger", []string{"trg_orders"}); err == nil {
		t.Fatal("pg drop-trigger without table should fail")
	}
	if _, err := OpSQL(Postgres, "app", "public", "enable-trigger", []string{"trg_orders"}); err == nil {
		t.Fatal("pg enable-trigger without table should fail")
	}
}

func TestSQLiteTriggersLifecycle(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "trg.sqlite")
	rawDB, err := sqlite.Open(filepath.ToSlash(file))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
		CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT, updated INTEGER DEFAULT 0);
		CREATE TABLE logs (msg TEXT);
		CREATE TRIGGER trg_items_ins AFTER INSERT ON items BEGIN
			INSERT INTO logs(msg) VALUES ('ins:' || NEW.name);
		END;
	`); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	m := &Manager{}
	cl, release, err := m.Open(ctx, &Conn{ID: "t1", Kind: SQLite, Name: "test", File: file}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		release()
		m.Close("t1")
	}()

	// 1. 库级和表级列出触发器
	all, err := cl.Triggers(ctx, "main", "", "")
	if err != nil || len(all) != 1 {
		t.Fatalf("Triggers(all) = %+v, err = %v", all, err)
	}
	if all[0].Name != "trg_items_ins" || all[0].Table != "items" || !strings.Contains(all[0].Def, "AFTER INSERT ON items") {
		t.Fatalf("unexpected trigger: %+v", all[0])
	}
	byTable, err := cl.Triggers(ctx, "main", "", "items")
	if err != nil || len(byTable) != 1 {
		t.Fatalf("Triggers(items) = %+v, err = %v", byTable, err)
	}
	empty, err := cl.Triggers(ctx, "main", "", "logs")
	if err != nil || len(empty) != 0 {
		t.Fatalf("Triggers(logs) = %+v, err = %v", empty, err)
	}

	// 2. TableInfo 带上触发器
	ti, err := cl.TableInfo(ctx, "main", "", "items")
	if err != nil {
		t.Fatal(err)
	}
	if len(ti.Triggers) != 1 || ti.Triggers[0].Name != "trg_items_ins" {
		t.Fatalf("TableInfo.Triggers = %+v", ti.Triggers)
	}

	// 3. TriggerDef 查看定义
	def, err := cl.TriggerDef(ctx, "main", TriggerRef{Table: "items", Name: "trg_items_ins"})
	if err != nil || !strings.Contains(def, "trg_items_ins") {
		t.Fatalf("TriggerDef = %q, err = %v", def, err)
	}

	// 4. SaveTrigger 新建 + 修改 + 失败回滚（不丢原触发器）
	if err := cl.SaveTrigger(ctx, "main", nil, `CREATE TRIGGER trg_items_upd AFTER UPDATE ON items BEGIN INSERT INTO logs(msg) VALUES ('upd'); END;`); err != nil {
		t.Fatalf("SaveTrigger(create): %v", err)
	}
	if err := cl.SaveTrigger(ctx, "main", &TriggerRef{Table: "items", Name: "trg_items_upd"}, `CREATE TRIGGER trg_items_upd AFTER UPDATE ON nonexistent_table BEGIN SELECT 1; END`); err == nil {
		t.Fatal("SaveTrigger with invalid table should fail")
	}
	// 原触发器应仍存在（事务已回滚）
	if def2, err := cl.TriggerDef(ctx, "main", TriggerRef{Table: "items", Name: "trg_items_upd"}); err != nil || !strings.Contains(def2, "trg_items_upd") {
		t.Fatalf("trigger should survive failed replace: def=%q err=%v", def2, err)
	}
	// 正常修改替换
	if err := cl.SaveTrigger(ctx, "main", &TriggerRef{Table: "items", Name: "trg_items_upd"}, `CREATE TRIGGER trg_items_upd AFTER UPDATE ON items BEGIN INSERT INTO logs(msg) VALUES ('upd_v2'); END;`); err != nil {
		t.Fatalf("SaveTrigger(replace): %v", err)
	}
	if def3, err := cl.TriggerDef(ctx, "main", TriggerRef{Table: "items", Name: "trg_items_upd"}); err != nil || !strings.Contains(def3, "upd_v2") {
		t.Fatalf("updated trigger def mismatch: def=%q err=%v", def3, err)
	}

	// 5. ReadOnly 拦截 SaveTrigger
	roCl, roRelease, err := m.Open(ctx, &Conn{ID: "t2", Kind: SQLite, Name: "ro", File: file, ReadOnly: true}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		roRelease()
		m.Close("t2")
	}()
	if err := roCl.SaveTrigger(ctx, "main", nil, `CREATE TRIGGER trg_ro AFTER DELETE ON items BEGIN SELECT 1; END`); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly, got %v", err)
	}
}
