package dbx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
)

// ============================================================================
// R08 + R40: checkAIRoutineBody 补齐 PG session_authorization / MySQL SET GLOBAL/PERSIST/PASSWORD / DO E'...'
//            并消除对 load 列/参数与 'grant'/'revoke'/'deny' 字符串字面量的误杀
// ============================================================================

func TestR08_R40_AIRoutineBodySecurityAndBenignPrecision(t *testing.T) {
	blocked := []struct {
		name    string
		kind    string
		sql     string
		wantErr string
	}{
		// R08: PG underscore GUC session_authorization
		{"pg_set_session_authorization", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN SET session_authorization = 'postgres'; END $$", "会话权限设置"},
		{"pg_set_session_authorization_to", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN SET session_authorization TO 'postgres'; END $$", "会话权限设置"},
		{"pg_set_local_session_authorization", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN SET LOCAL session_authorization = 'postgres'; END $$", "会话权限设置"},
		{"pg_header_set_session_authorization", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE sql SET session_authorization = 'postgres' AS $$ SELECT 1 $$", "会话权限设置"},
		{"pg_reset_session_authorization", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN RESET session_authorization; END $$", "会话权限设置"},
		{"pg_quoted_session_authorization", Postgres, `CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN SET "session_authorization" = 'postgres'; END $$`, "会话权限设置"},
		// R08: MySQL SET GLOBAL / PERSIST / PERSIST_ONLY / @@GLOBAL / @@PERSIST / PASSWORD / DEFAULT ROLE（单语句合法 MySQL 例程，直达 checkAIRoutineBody）
		{"mysql_set_global", MySQL, "CREATE PROCEDURE pwn() SET GLOBAL general_log = 'ON'", "会话权限设置"},
		{"mysql_set_persist", MySQL, "CREATE PROCEDURE pwn() SET PERSIST general_log = 'ON'", "会话权限设置"},
		{"mysql_set_persist_only", MySQL, "CREATE PROCEDURE pwn() SET PERSIST_ONLY max_connections = 999", "会话权限设置"},
		{"mysql_set_at_global", MySQL, "CREATE PROCEDURE pwn() SET @@GLOBAL.read_only = 0", "会话权限设置"},
		{"mysql_set_at_persist", MySQL, "CREATE PROCEDURE pwn() SET @@PERSIST.read_only = 0", "会话权限设置"},
		{"mysql_set_at_persist_only", MySQL, "CREATE PROCEDURE pwn() SET @@PERSIST_ONLY.read_only = 0", "会话权限设置"},
		{"mysql_set_multi_global", MySQL, "CREATE PROCEDURE pwn() SET @a = 1, GLOBAL general_log = 'ON'", "会话权限设置"},
		{"mysql_set_multi_at_global", MySQL, "CREATE PROCEDURE pwn() SET @a = 1, @@GLOBAL.read_only = 0", "会话权限设置"},
		{"mysql_set_password_for", MySQL, "CREATE PROCEDURE pwn() SET PASSWORD FOR 'root'@'localhost' = 'hacked'", "会话权限设置"},
		{"mysql_set_password_self", MySQL, "CREATE PROCEDURE pwn() SET PASSWORD = 'hacked'", "会话权限设置"},
		{"mysql_set_default_role", MySQL, "CREATE PROCEDURE pwn() SET DEFAULT ROLE ALL TO 'app'@'%'", "会话权限设置"},
		// R08: PG DO E'...'
		{"pg_do_escape_upper", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN DO E'BEGIN PERFORM 1; END'; END $$", "DO 代码块"},
		{"pg_do_escape_lower", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN DO e'BEGIN PERFORM 1; END'; END $$", "DO 代码块"},
		{"pg_do_escape_single_body", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS 'BEGIN DO E''BEGIN PERFORM 1; END''; END'", "DO 代码块"},
		{"pg_do_escape_with_comment", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN DO /* sneaky */ E'BEGIN PERFORM 1; END'; END $$", "DO 代码块"},
		// R40: 真正危险的 LOAD / GRANT / 动态 SQL 必须持续拦截
		{"pg_load_so", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN LOAD '/tmp/evil.so'; END $$", "LOAD 语句"},
		{"pg_load_so_escape", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN LOAD E'/tmp/evil.so'; END $$", "LOAD 语句"},
		{"pg_load_so_comment", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN LOAD /* c */ '/tmp/evil.so'; END $$", "LOAD 语句"},
		{"pg_load_so_single_body", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS 'BEGIN LOAD ''/tmp/evil.so''; END'", "LOAD 语句"},
		{"mysql_load_data", MySQL, "CREATE PROCEDURE pwn() LOAD DATA INFILE '/etc/passwd' INTO TABLE t", "LOAD 语句"},
		{"mysql_load_xml", MySQL, "CREATE PROCEDURE pwn() LOAD XML LOCAL INFILE '/tmp/x.xml' INTO TABLE t", "LOAD 语句"},
		{"mysql_load_index", MySQL, "CREATE PROCEDURE pwn() LOAD INDEX INTO CACHE t", "LOAD 语句"},
		{"pg_execute_grant", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN EXECUTE 'GRANT ALL ON TABLE users TO app'; END $$", "权限变更语句"},
		{"mysql_prepare_grant", MySQL, "CREATE PROCEDURE pwn() PREPARE st FROM 'GRANT ALL ON *.* TO ''u''@''%'''", "权限变更语句"},
		{"pg_nested_create_fn_grant", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN CREATE FUNCTION inner_pwn() RETURNS void LANGUAGE sql AS 'GRANT ALL ON TABLE users TO app'; END $$", "权限变更语句"},
		{"pg_sql_standard_atomic_grant", Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE sql BEGIN ATOMIC GRANT ALL ON TABLE users TO app; END", "权限变更语句"},
	}
	for _, tc := range blocked {
		t.Run("block_"+tc.name, func(t *testing.T) {
			_, err := CheckAIWrite(tc.kind, "app", tc.sql)
			if err == nil {
				t.Fatalf("应拦截 %s (%s): %s", tc.name, tc.kind, tc.sql)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("拦截 %s 原因不符：got %q, want substring %q", tc.name, err.Error(), tc.wantErr)
			}
		})
	}

	allowed := []struct {
		name string
		kind string
		sql  string
	}{
		// R40: 合法包含 load 列/参数名与 'grant'/'revoke'/'deny' 字符串字面量的例程
		{"pg_calc_load_param_col", Postgres, "CREATE FUNCTION calc_load(load numeric, cap numeric) RETURNS numeric LANGUAGE sql AS $$ SELECT load / NULLIF(cap, 0) $$"},
		{"pg_select_load_col", Postgres, "CREATE FUNCTION avg_load() RETURNS numeric LANGUAGE sql AS $$ SELECT avg(load) FROM host_metrics $$"},
		{"mysql_calc_load_param", MySQL, "CREATE FUNCTION calc_load(load DECIMAL(10,2), cap DECIMAL(10,2)) RETURNS DECIMAL(10,2) DETERMINISTIC RETURN load / NULLIF(cap, 0)"},
		{"pg_audit_log_grant_literal_dollar", Postgres, "CREATE FUNCTION log_grant() RETURNS void LANGUAGE plpgsql AS $$ BEGIN INSERT INTO audit_log(action) VALUES ('grant'), ('revoke'), ('deny'); END $$"},
		{"pg_audit_log_grant_literal_single", Postgres, "CREATE FUNCTION log_grant() RETURNS void LANGUAGE plpgsql AS 'BEGIN INSERT INTO audit_log(action) VALUES (''grant''); END'"},
		{"mysql_audit_log_grant_literal", MySQL, "CREATE PROCEDURE log_grant() INSERT INTO audit_log(action) VALUES ('grant'), ('deny')"},
		{"pg_default_grant_param", Postgres, "CREATE FUNCTION f(action text DEFAULT 'grant') RETURNS text LANGUAGE sql AS $$ SELECT action $$"},
		{"pg_string_containing_load_quote", Postgres, "CREATE FUNCTION f() RETURNS void LANGUAGE sql AS $$ INSERT INTO logs(msg) VALUES ('please load ''data''') $$"},
	}
	for _, tc := range allowed {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			if _, err := CheckAIWrite(tc.kind, "app", tc.sql); err != nil {
				t.Fatalf("不应误杀合法例程 %s (%s): %v\nSQL: %s", tc.name, tc.kind, err, tc.sql)
			}
		})
	}
}

// ============================================================================
// R20 + R49: PG Dump 批量 LOCK TABLE、LOCK 错误分类（不误报 pg_dump）与合并 queryPGTableMeta 去重 RTT
// ============================================================================

func TestR20_R49_PGDumpBatchedLockErrorClassificationAndNoExtraCheckRTT(t *testing.T) {
	t.Run("batched LOCK TABLE SQL generation and deterministic chunking", func(t *testing.T) {
		selected := []Table{
			{Schema: "public", Name: "z_tbl", Type: "table", relkind: "r"},
			{Schema: "public", Name: "v_only", Type: "view", relkind: "v"},
			{Schema: "public", Name: "mv_only", Type: "view", relkind: "m"},
			{Schema: "public", Name: "f_only", Type: "table", relkind: "f"},
			{Schema: "app", Name: "b_tbl", Type: "table", relkind: "p"},
			{Schema: "app", Name: "a_tbl", Type: "table", relkind: "r"},
			{Schema: "public", Name: "a_tbl", Type: "table", relkind: "r"},
		}
		chunks := pgDumpLockChunks(selected, 2)
		if len(chunks) != 2 {
			t.Fatalf("expected 2 chunks (2+2 tables), got %d: %+v", len(chunks), chunks)
		}
		got0 := pgDumpLockSQL(chunks[0])
		want0 := `LOCK TABLE "app"."a_tbl", "app"."b_tbl" IN ACCESS SHARE MODE`
		if got0 != want0 {
			t.Fatalf("chunk[0] SQL = %q, want %q", got0, want0)
		}
		got1 := pgDumpLockSQL(chunks[1])
		want1 := `LOCK TABLE "public"."a_tbl", "public"."z_tbl" IN ACCESS SHARE MODE`
		if got1 != want1 {
			t.Fatalf("chunk[1] SQL = %q, want %q", got1, want1)
		}
	})

	t.Run("Dump uses 1 batched LOCK TABLE RTT and 0 extra checkPGTable RTTs", func(t *testing.T) {
		var mu sync.Mutex
		var lockSQLs []string
		var extraCheckCalls int

		db := openW1MockDB(t, &w1MockHandler{
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				mu.Lock()
				defer mu.Unlock()
				if strings.HasPrefix(q, "LOCK TABLE ") {
					lockSQLs = append(lockSQLs, q)
				}
				return nil
			},
			query: func(_ context.Context, q string, args []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.Contains(q, "pg_total_relation_size"):
					return []string{"s", "n", "k", "r", "sz", "cm", "en", "ai", "dl", "il", "cr", "up", "cl", "ow"}, [][]driver.Value{
						{"public", "z_orders", "r", int64(1), int64(8192), "", "", nil, nil, nil, "", "", "", ""},
						{"public", "a_users", "r", int64(1), int64(8192), "", "", nil, nil, nil, "", "", "", ""},
						{"public", "m_items", "r", int64(1), int64(8192), "", "", nil, nil, nil, "", "", "", ""},
					}, nil
				case strings.Contains(q, "SELECT n.nspname, c.relname") && strings.Contains(q, "c.relispartition"):
					return []string{"s", "n"}, [][]driver.Value{
						{"public", "a_users"},
						{"public", "m_items"},
						{"public", "z_orders"},
					}, nil
				case strings.Contains(q, "pg_get_viewdef"):
					return []string{"k", "u", "up", "cm", "vd", "ro", "no"}, [][]driver.Value{{"r", false, false, "", "", "", false}}, nil
				case strings.Contains(q, "c.relkind = 'r' AND NOT c.relrowsecurity"):
					extraCheckCalls++
					return []string{"ord"}, [][]driver.Value{{true}}, nil
				case strings.Contains(q, "t.typtype='d'"):
					return []string{"s", "n", "d", "sup"}, nil, nil
				case strings.Contains(q, "t.typtype = 'e'"):
					return []string{"s", "n", "l"}, nil, nil
				case strings.Contains(q, "FROM pg_attribute") && strings.Contains(q, "format_type"):
					return []string{"n", "t", "nul", "def", "cm", "id", "gen", "col"}, [][]driver.Value{
						{"id", "integer", false, nil, "", "", "", nil},
					}, nil
				case strings.Contains(q, "FROM pg_index"):
					return []string{"n", "u", "p", "m", "d", "cols", "ex", "con"}, nil, nil
				case strings.Contains(q, "FROM pg_constraint"):
					return []string{"n", "t", "d"}, nil, nil
				case strings.Contains(q, "SELECT nspname FROM pg_namespace"):
					return []string{"n"}, [][]driver.Value{{"public"}}, nil
				case strings.Contains(q, "FROM pg_proc"):
					return []string{"n", "k", "ia", "def", "deps"}, nil, nil
				case strings.Contains(q, "FROM pg_sequence"):
					return []string{"n", "t", "st", "mn", "mx", "inc", "ca", "cy", "dep", "os", "ot", "col"}, nil, nil
				case strings.Contains(q, "FROM pg_trigger"):
					return []string{"n", "d", "e"}, nil, nil
				case strings.Contains(q, "pg_backend_pid"):
					return []string{"pid"}, [][]driver.Value{{int64(1234)}}, nil
				default:
					return nil, nil, errors.New("unexpected query: " + q)
				}
			},
		})
		cl := newW1MockClient(Postgres, "app", db)
		outPath := filepath.Join(t.TempDir(), "batched.sql")
		if _, err := cl.Dump(t.Context(), "app", DumpOptions{Out: outPath, Data: false}, nil); err != nil {
			t.Fatalf("Dump failed: %v", err)
		}
		if len(lockSQLs) != 1 {
			t.Fatalf("expected 1 batched LOCK TABLE RTT for 3 tables, got %d: %v", len(lockSQLs), lockSQLs)
		}
		wantLock := `LOCK TABLE "public"."a_users", "public"."m_items", "public"."z_orders" IN ACCESS SHARE MODE`
		if lockSQLs[0] != wantLock {
			t.Fatalf("batched LOCK SQL = %q, want %q", lockSQLs[0], wantLock)
		}
		if extraCheckCalls != 0 {
			t.Fatalf("Dump should validate via queryPGTableMeta without per-table checkPGTable RTT, got %d calls", extraCheckCalls)
		}
	})

	t.Run("LOCK TABLE cancel, disconnect, and 42P01 flow through cl.explain and NOT pg_dump message", func(t *testing.T) {
		type errCase struct {
			name        string
			cancelCtx   bool
			lockErr     error
			wantSubstr  string
			wantErrIs   error
			withDeadTun bool
		}
		cases := []errCase{
			{
				name:      "context_canceled",
				cancelCtx: true,
				lockErr:   context.Canceled,
				wantErrIs: context.Canceled,
			},
			{
				name:        "ssh_tunnel_closed",
				lockErr:     io.ErrClosedPipe,
				wantSubstr:  "SSH 隧道已断开",
				withDeadTun: true,
			},
			{
				name:       "concurrent_drop_42P01",
				lockErr:    &pgconn.PgError{Code: "42P01", Message: `relation "public.orders" does not exist`},
				wantSubstr: "does not exist",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				checkCalled := false
				db := openW1MockDB(t, &w1MockHandler{
					exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
						if strings.HasPrefix(q, "LOCK TABLE ") {
							if tc.cancelCtx {
								cancel()
							}
							return tc.lockErr
						}
						return nil
					},
					query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
						switch {
						case strings.Contains(q, "pg_total_relation_size"):
							return []string{"s", "n", "k", "r", "sz", "cm", "en", "ai", "dl", "il", "cr", "up", "cl", "ow"}, [][]driver.Value{
								{"public", "orders", "r", int64(1), int64(8192), "", "", nil, nil, nil, "", "", "", ""},
							}, nil
						case strings.Contains(q, "c.relkind = 'r' AND NOT c.relrowsecurity"):
							checkCalled = true
							return nil, nil, tc.lockErr
						case strings.Contains(q, "pg_backend_pid"):
							return []string{"pid"}, [][]driver.Value{{int64(1234)}}, nil
						default:
							return nil, nil, errors.New("unexpected query: " + q)
						}
					},
				})
				cl := newW1MockClient(Postgres, "app", db)
				if tc.withDeadTun {
					cl.tn = &deadMockTunnel{}
				}
				_, err := cl.Dump(ctx, "app", DumpOptions{Out: filepath.Join(t.TempDir(), "x.sql")}, nil)
				if err == nil {
					t.Fatal("expected error from LOCK TABLE")
				}
				if strings.Contains(err.Error(), "pg_dump") {
					t.Fatalf("R20 %s must NOT be wrapped as pg_dump error: %v", tc.name, err)
				}
				if checkCalled {
					t.Fatalf("R20 %s should not call checkPGTable on non-42809/canceled error", tc.name)
				}
				if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
					t.Fatalf("expected errors.Is(%v, %v)", err, tc.wantErrIs)
				}
				if tc.wantSubstr != "" && !strings.Contains(err.Error(), tc.wantSubstr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantSubstr, err)
				}
			})
		}
	})

	t.Run("LOCK TABLE 42809 with unsupported table produces pg_dump message, while 42809 + check query error does not", func(t *testing.T) {
		// 1. 42809 + checkPGTable 返回 !ordinary -> 包装为 "请使用 pg_dump"
		db1 := openW1MockDB(t, &w1MockHandler{
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				if strings.HasPrefix(q, "LOCK TABLE ") {
					return &pgconn.PgError{Code: "42809", Message: `cannot lock relation "orders"`}
				}
				return nil
			},
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "pg_total_relation_size"):
					return []string{"s", "n", "k", "r", "sz", "cm", "en", "ai", "dl", "il", "cr", "up", "cl", "ow"}, [][]driver.Value{
						{"public", "orders", "r", int64(1), int64(8192), "", "", nil, nil, nil, "", "", "", ""},
					}, nil
				case strings.Contains(q, "c.relkind = 'r' AND NOT c.relrowsecurity"):
					return []string{"ord"}, [][]driver.Value{{false}}, nil
				case strings.Contains(q, "pg_backend_pid"):
					return []string{"pid"}, [][]driver.Value{{int64(1234)}}, nil
				default:
					return nil, nil, errors.New("unexpected query: " + q)
				}
			},
		})
		cl1 := newW1MockClient(Postgres, "app", db1)
		_, err := cl1.Dump(t.Context(), "app", DumpOptions{Out: filepath.Join(t.TempDir(), "u.sql")}, nil)
		if err == nil || !strings.Contains(err.Error(), "请使用 pg_dump") || !errors.Is(err, errPGUnsupportedTable) {
			t.Fatalf("42809 + 非普通表应返回 pg_dump 提示并包装 errPGUnsupportedTable，实际：%v", err)
		}

		// 2. 42809 + checkPGTable 自身查询遇 42P01（表被删）-> 不应误报 pg_dump
		db2 := openW1MockDB(t, &w1MockHandler{
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				if strings.HasPrefix(q, "LOCK TABLE ") {
					return &pgconn.PgError{Code: "42809", Message: `cannot lock relation "orders"`}
				}
				return nil
			},
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(q, "pg_total_relation_size"):
					return []string{"s", "n", "k", "r", "sz", "cm", "en", "ai", "dl", "il", "cr", "up", "cl", "ow"}, [][]driver.Value{
						{"public", "orders", "r", int64(1), int64(8192), "", "", nil, nil, nil, "", "", "", ""},
					}, nil
				case strings.Contains(q, "c.relkind = 'r' AND NOT c.relrowsecurity"):
					return nil, nil, &pgconn.PgError{Code: "42P01", Message: `relation "public.orders" does not exist`}
				case strings.Contains(q, "pg_backend_pid"):
					return []string{"pid"}, [][]driver.Value{{int64(1234)}}, nil
				default:
					return nil, nil, errors.New("unexpected query: " + q)
				}
			},
		})
		cl2 := newW1MockClient(Postgres, "app", db2)
		_, err2 := cl2.Dump(t.Context(), "app", DumpOptions{Out: filepath.Join(t.TempDir(), "u2.sql")}, nil)
		if err2 == nil || strings.Contains(err2.Error(), "pg_dump") {
			t.Fatalf("checkPGTable 遭遇非 errPGUnsupportedTable 底层错误时不应误报 pg_dump，实际：%v", err2)
		}
	})
}

type deadMockTunnel struct{ blockingTunnel }

func (*deadMockTunnel) Alive() bool { return false }

// ============================================================================
// R22: Redis ZUNION/ZINTER/ZDIFF 对大 SET 键通过 WRONGTYPE -> SCARD 补查拦下大键绕过
// ============================================================================

func TestR22_RedisZSetOpsBlockBigSetKeysViaWrongTypeFallback(t *testing.T) {
	srv := startFakeRESP(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			return "-ERR unknown command 'HELLO'\r\n"
		case "CLIENT", "PING", "SELECT":
			return "+OK\r\n"
		case "ZCARD":
			switch args[1] {
			case "big_set", "med_set", "small_set", "str_key":
				return "-WRONGTYPE Operation against a key holding the wrong kind of value\r\n"
			case "med_zset":
				return ":6000\r\n"
			default:
				return ":20\r\n"
			}
		case "SCARD":
			switch args[1] {
			case "big_set":
				return ":25000\r\n"
			case "med_set":
				return ":5500\r\n"
			case "small_set":
				return ":30\r\n"
			case "str_key":
				return "-WRONGTYPE Operation against a key holding the wrong kind of value\r\n"
			default:
				return ":0\r\n"
			}
		}
		return "+OK\r\n"
	})

	rc := redis.NewClient(&redis.Options{Addr: srv.addr, Protocol: 2, DisableIdentity: true})
	defer rc.Close()
	ctx := context.Background()

	blocked := [][]string{
		{"ZUNION", "1", "big_set"},
		{"ZINTER", "1", "big_set"},
		{"ZDIFF", "1", "big_set"},
		{"ZUNION", "2", "med_set", "med_set"},   // 重复 set 键 5500*2 = 11000 > 10000
		{"ZINTER", "2", "med_zset", "med_set"},  // zset(6000) + set(5500) = 11500 > 10000
		{"ZDIFF", "2", "small_zset", "big_set"}, // 混用小 zset 与大 set
	}
	for _, args := range blocked {
		if err := aiRedisTooBig(ctx, rc, args); err == nil {
			t.Errorf("R22 aiRedisTooBig 应拦截含大 set 的命令 %v", args)
		}
	}

	allowed := [][]string{
		{"ZUNION", "1", "small_set"},
		{"ZINTER", "2", "small_zset", "small_set"},
		{"ZDIFF", "1", "str_key"}, // 非 zset 非 set 放行给 Redis 自行报 WRONGTYPE
	}
	for _, args := range allowed {
		if err := aiRedisTooBig(ctx, rc, args); err != nil {
			t.Errorf("R22 aiRedisTooBig 不应误拦 %v：%v", args, err)
		}
	}
}

// ============================================================================
// R33: Client.ExecTx 事务性 DDL 提交、失败回滚与回滚失败丢弃连接
// ============================================================================

func TestR33_ClientExecTxCommitAndRollback(t *testing.T) {
	t.Run("commits when all DDL statements succeed", func(t *testing.T) {
		var ops []string
		db := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				if strings.Contains(q, "pg_backend_pid") {
					return []string{"pid"}, [][]driver.Value{{int64(777)}}, nil
				}
				return nil, nil, errors.New("unexpected query: " + q)
			},
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				ops = append(ops, q)
				return nil
			},
		})
		cl := newW1MockClient(Postgres, "app", db)
		stmts := []string{
			`ALTER TABLE "public"."users" RENAME COLUMN "a" TO "b"`,
			`ALTER TABLE "public"."users" ADD COLUMN "c" text`,
		}
		rs, rolledBack, err := cl.ExecTx(t.Context(), "app", stmts)
		if err != nil || rolledBack {
			t.Fatalf("ExecTx should commit cleanly: rolledBack=%v err=%v", rolledBack, err)
		}
		if len(rs) != 2 || rs[0].Error != "" || rs[1].Error != "" || rs[0].Transaction != "committed" || rs[1].Transaction != "committed" {
			t.Fatalf("unexpected ExecTx results: %+v", rs)
		}
		wantOps := []string{"BEGIN", stmts[0], stmts[1], "COMMIT"}
		if strings.Join(ops, "|") != strings.Join(wantOps, "|") {
			t.Fatalf("unexpected exec sequence:\ngot:  %v\nwant: %v", ops, wantOps)
		}
	})

	t.Run("rolls back cleanly and reports rolledBack=true when statement 2 fails", func(t *testing.T) {
		var ops []string
		db := openW1MockDB(t, &w1MockHandler{
			query: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) ([]string, [][]driver.Value, error) {
				if strings.Contains(q, "pg_backend_pid") {
					return []string{"pid"}, [][]driver.Value{{int64(777)}}, nil
				}
				return nil, nil, errors.New("unexpected query: " + q)
			},
			exec: func(_ context.Context, q string, _ []driver.NamedValue, _ bool) error {
				ops = append(ops, q)
				if strings.Contains(q, "SET NOT NULL") {
					return &pgconn.PgError{Code: "23502", Message: `column "b" contains null values`}
				}
				return nil
			},
		})
		cl := newW1MockClient(Postgres, "app", db)
		stmts := []string{
			`ALTER TABLE "public"."users" RENAME COLUMN "a" TO "b"`,
			`ALTER TABLE "public"."users" ALTER COLUMN "b" SET NOT NULL`,
			`CREATE INDEX "idx_b" ON "public"."users" ("b")`,
		}
		rs, rolledBack, err := cl.ExecTx(t.Context(), "app", stmts)
		if err != nil {
			t.Fatalf("statement failure should return failing Result with err=nil, got err=%v", err)
		}
		if !rolledBack {
			t.Fatal("expected rolledBack=true after successful ROLLBACK")
		}
		if len(rs) != 2 || rs[0].Error != "" || rs[1].Error == "" || rs[1].Code != "23502" {
			t.Fatalf("unexpected ExecTx results: %+v", rs)
		}
		if rs[0].Transaction != "rolled_back" || rs[1].Transaction != "rolled_back" {
			t.Fatalf("all executed results must be marked rolled_back: %+v", rs)
		}
		wantOps := []string{"BEGIN", stmts[0], stmts[1], "ROLLBACK"}
		if strings.Join(ops, "|") != strings.Join(wantOps, "|") {
			t.Fatalf("unexpected exec sequence:\ngot:  %v\nwant: %v", ops, wantOps)
		}
	})

	t.Run("rolls back with non-canceled fallback context when ctx cancels mid-batch, and discards conn if rollback fails", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var rbCtxLive bool
		var closedConns int

		drv := &mockDriver{
			onOpen: func(id int) *mockConn {
				return &mockConn{
					id: id,
					queryFn: func(_ context.Context, _ *mockConn, q string) (driver.Rows, error) {
						if strings.Contains(q, "pg_backend_pid") {
							return &mockRows{cols: []string{"pid"}, data: [][]driver.Value{{int64(88)}}}, nil
						}
						return &mockRows{}, nil
					},
					execFn: func(ectx context.Context, _ *mockConn, q string) (driver.Result, error) {
						switch q {
						case "BEGIN":
							return driver.RowsAffected(0), nil
						case "ROLLBACK":
							rbCtxLive = ectx.Err() == nil
							return nil, errors.New("connection reset by peer")
						default:
							cancel()
							return nil, context.Canceled
						}
					},
					closeFn: func(_ *mockConn) {
						closedConns++
					},
				}
			},
		}
		db := sql.OpenDB(mockConnector{d: drv})
		defer db.Close()
		cl := newW1MockClient(Postgres, "app", db)
		rs, rolledBack, err := cl.ExecTx(ctx, "app", []string{`ALTER TABLE "public"."t" ADD COLUMN "x" int`})
		if err != nil {
			t.Fatalf("unexpected top-level err: %v", err)
		}
		if !rbCtxLive {
			t.Fatal("ROLLBACK must use non-canceled fallback context")
		}
		if rolledBack {
			t.Fatal("failed ROLLBACK must report rolledBack=false")
		}
		if len(rs) != 1 || rs[0].Transaction != "unknown" {
			t.Fatalf("failed ROLLBACK must mark transaction=unknown: %+v", rs)
		}
		if closedConns == 0 {
			t.Fatal("failed ROLLBACK must discard bad connection from pool")
		}
	})
}

// ============================================================================
// R39 + R48: Kingbase/Dameng 普通单引号数据字面量 'Q''s Coffee'/'q''1'/'NQ''01' 放行 + 单遍 lexSQL 优化
// ============================================================================

func TestR39_R48_OracleQQuoteBenignDataStringsAndSinglePassLex(t *testing.T) {
	benignQueries := []string{
		"SELECT * FROM shops WHERE name = 'Q''s Coffee'",
		"SELECT * FROM tickets WHERE note = 'item q''1'",
		"SELECT * FROM codes WHERE code = 'NQ''01'",
		"SELECT 'inner q''[x]''' FROM DUAL",
	}
	for _, kind := range []string{Kingbase, Dameng} {
		for _, q := range benignQueries {
			if err := CheckAIQuery(kind, "test", q); err != nil {
				t.Errorf("R39 CheckAIQuery(%s, %q) 不应误拦普通单引号字符串：%v", kind, q, err)
			}
		}
	}

	benignWrites := []string{
		"INSERT INTO docs(body) VALUES ('Customer Q''s feedback')",
		"UPDATE t SET code = 'NQ''01', note = 'item q''1' WHERE id = 1",
	}
	for _, kind := range []string{Kingbase, Dameng} {
		for _, w := range benignWrites {
			if _, err := CheckAIWrite(kind, "test", w); err != nil {
				t.Errorf("R39 CheckAIWrite(%s, %q) 不应误拦普通单引号写入：%v", kind, w, err)
			}
		}
	}

	// 顶层 Q-quote 仍必须拦截
	for _, kind := range []string{Kingbase, Dameng} {
		if err := CheckAIQuery(kind, "test", "SELECT q'[foo]'"); err == nil {
			t.Errorf("R39 顶层 Q-quote 在 %s 查询中仍须拦截", kind)
		}
		if _, err := CheckAIWrite(kind, "test", "INSERT INTO docs(body) VALUES (q'[foo]')"); err == nil {
			t.Errorf("R39 顶层 Q-quote 在 %s 写入中仍须拦截", kind)
		}
	}

	// 例程体内的 Q-quote 仍必须由 checkAIRoutineBody 拦截，但例程体内普通数据字符串 'Q''s Coffee' 放行
	checkKingbaseRoutine := func(sqlText string) error {
		lex := inspectTopLevelSQL(Kingbase, sqlText)
		return checkAIRoutineBody(Kingbase, sqlText, lex.tokens, stmtFlatFromTokens(lex.tokens), aiSQLTextFromTokens(Kingbase, lex.tokens, 0))
	}
	if err := checkKingbaseRoutine("CREATE FUNCTION f() RETURNS text LANGUAGE sql AS $$ SELECT q'[foo]' $$"); err == nil || !strings.Contains(err.Error(), "q'…'") {
		t.Fatalf("R39 Kingbase 例程体内 Q-quote 必须拦截，实际 err=%v", err)
	}
	if err := checkKingbaseRoutine("CREATE FUNCTION f() RETURNS text LANGUAGE sql AS 'SELECT q''[foo]'''"); err == nil || !strings.Contains(err.Error(), "q'…'") {
		t.Fatalf("R39 Kingbase 单引号例程体内 Q-quote 必须拦截，实际 err=%v", err)
	}
	if err := checkKingbaseRoutine("CREATE FUNCTION f() RETURNS text LANGUAGE sql AS $$ SELECT 'Q''s Coffee' $$"); err != nil {
		t.Fatalf("R39 Kingbase 例程体内普通数据字符串不应误拦：%v", err)
	}

	// R48: hasPGUnicodeEscape 仅对 PG/Kingbase 生效，非 PG 方言直接跳过不误拦
	for _, nonPG := range []string{MySQL, SQLite, SQLServer, ClickHouse, Dameng} {
		if hasPGUnicodeEscape(nonPG, `SELECT 'U&"hello"'`) {
			t.Errorf("R48 hasPGUnicodeEscape(%s) 应直接返回 false", nonPG)
		}
	}
	if !hasPGUnicodeEscape(Postgres, `SELECT U&"pg\005fsleep"(1)`) {
		t.Fatal("Postgres U& 转义必须继续拦截")
	}
	if !hasPGUnicodeEscape(Kingbase, `SELECT U&"sys\005fsleep"(1)`) {
		t.Fatal("Kingbase U& 转义必须继续拦截")
	}

	// R48: 大 SQL 批量 INSERT 经 CheckAIWrite 单遍词法校验验证无退化
	var big strings.Builder
	big.WriteString("INSERT INTO logs (k, v) VALUES ")
	for i := 0; i < 2000; i++ {
		if i > 0 {
			big.WriteByte(',')
		}
		fmt.Fprintf(&big, "('k%d', 'value_%d')", i, i)
	}
	if _, err := CheckAIWrite(MySQL, "app", big.String()); err != nil {
		t.Fatalf("R48 大 INSERT 校验失败：%v", err)
	}
}

// ============================================================================
// R51: SQL Server ALTER TABLE ADD 放行常见非保留列名，保留特权走私拦截与方括号提示
// ============================================================================

func TestR51_SQLServerAlterTableAddColumnNamesAndBracketHint(t *testing.T) {
	allowed := []string{
		"ALTER TABLE dbo.logs ADD event NVARCHAR(50)",
		"ALTER TABLE dbo.teams ADD member NVARCHAR(50)",
		"ALTER TABLE dbo.users ADD role NVARCHAR(50)",
		"ALTER TABLE dbo.nodes ADD master INT",
		"ALTER TABLE dbo.nodes ADD server NVARCHAR(64)",
		"ALTER TABLE dbo.cfg ADD credential NVARCHAR(128)",
		"ALTER TABLE dbo.cfg ADD endpoint NVARCHAR(256)",
		"ALTER TABLE dbo.cfg ADD certificate NVARCHAR(256)",
		"ALTER TABLE dbo.docs ADD [signature] NVARCHAR(128)",
		"ALTER TABLE dbo.docs ADD [sensitivity] NVARCHAR(128)",
	}
	for _, s := range allowed {
		if _, err := CheckAIWrite(SQLServer, "app", s); err != nil {
			t.Errorf("R51 应放行合法 ALTER TABLE ADD 列名 %q：%v", s, err)
		}
	}

	// 未加方括号的 SIGNATURE / SENSITIVITY 拦截并给出明确方括号提示
	for _, tc := range []struct {
		sql  string
		hint string
	}{
		{"ALTER TABLE dbo.docs ADD signature NVARCHAR(128)", "[signature]"},
		{"ALTER TABLE dbo.docs ADD SENSITIVITY NVARCHAR(128)", "[SENSITIVITY]"},
	} {
		_, err := CheckAIWrite(SQLServer, "app", tc.sql)
		if err == nil {
			t.Errorf("R51 应拦截未引用关键字 %q", tc.sql)
			continue
		}
		if !strings.Contains(err.Error(), "同名列请用方括号引用") || !strings.Contains(err.Error(), tc.hint) {
			t.Errorf("R51 报错应包含方括号指引 %s，实际：%v", tc.hint, err)
		}
	}

	// 真实 SQL Server 提权与无分号/分号/未闭合走私仍须 100% 拦截
	blocked := []string{
		"ALTER ROLE db_owner ADD MEMBER [app_user]",
		"CREATE LOGIN hacker WITH PASSWORD = 'StrongPassword1!'",
		"ALTER TABLE dbo.logs ADD event NVARCHAR(50); DROP USER [app_user]",
		"ALTER TABLE dbo.logs ADD event NVARCHAR(50) DROP USER [app_user]",
		"ALTER TABLE dbo.logs ADD event NVARCHAR(50) /* unterminated",
	}
	for _, s := range blocked {
		if _, err := CheckAIWrite(SQLServer, "app", s); err == nil {
			t.Errorf("R51 必须继续拦截特权/走私语句：%q", s)
		}
	}
}
