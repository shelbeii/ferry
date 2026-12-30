package dbx

import (
	"strings"
	"testing"
)

func TestCheckAIWrite(t *testing.T) {
	ok := []struct{ kind, sql string }{
		{MySQL, "INSERT INTO users (name) VALUES ('张三')"},
		{MySQL, "UPDATE users SET name = 'x' WHERE id = 1; DELETE FROM users WHERE id = 2"},
		{MySQL, "CREATE TABLE t (id INT PRIMARY KEY, note TEXT) ENGINE=InnoDB"},
		{MySQL, "ALTER TABLE t ADD COLUMN age INT, ADD INDEX idx_age (age)"},
		{MySQL, "CREATE SPATIAL INDEX sp ON geo (g)"},
		{MySQL, "ALTER TABLE orders ADD CONSTRAINT fk FOREIGN KEY (uid) REFERENCES users (id)"},
		{MySQL, "DROP TABLE IF EXISTS t; TRUNCATE TABLE logs; RENAME TABLE a TO b"},
		{MySQL, "REPLACE INTO kv VALUES ('a', 1)"},
		{MySQL, "INSERT INTO a SELECT * FROM b WHERE id > 10"},
		{MySQL, "SELECT * FROM users WHERE id = 1 FOR UPDATE"},
		{MySQL, "CREATE OR REPLACE VIEW v AS SELECT 1"},
		{Postgres, "INSERT INTO users (name) VALUES ('a') RETURNING id"},
		{Postgres, "CREATE TABLE public.t (id serial PRIMARY KEY)"},
		{Postgres, "INSERT INTO t (id) VALUES (nextval('t_id_seq'))"},
		{Postgres, "COMMENT ON TABLE t IS '订单'"},
		{Postgres, "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $$ SELECT 1 $$"},
		{Postgres, "WITH d AS (DELETE FROM t WHERE id = 1 RETURNING *) SELECT count(*) FROM d"},
		{Postgres, "CREATE INDEX idx ON t (id)"},
	}
	for _, c := range ok {
		if _, err := CheckAIWrite(c.kind, "app", c.sql); err != nil {
			t.Errorf("%s 应该可以：%v", c.sql, err)
		}
	}
	bad := []struct{ kind, db, sql, want string }{
		{MySQL, "app", "", "没有"},
		{MySQL, "app", "GRANT ALL ON *.* TO 'x'@'%'", "不能执行 GRANT"},
		{MySQL, "app", "SET GLOBAL max_connections = 1", "不能执行 SET"},
		{MySQL, "app", "BEGIN; DELETE FROM t WHERE id = 1; COMMIT", "不能执行 BEGIN"},
		{MySQL, "app", "CALL p()", "不能执行 CALL"},
		{MySQL, "app", "LOAD DATA INFILE '/etc/passwd' INTO TABLE t", "不能执行 LOAD"},
		{MySQL, "app", "USE mysql", "不能执行 USE"},
		{MySQL, "app", "CREATE USER 'x'@'%' IDENTIFIED BY 'p'", "账号"},
		{MySQL, "app", "DROP USER root", "账号"},
		{MySQL, "app", "ALTER USER root IDENTIFIED BY 'x'", "账号"},
		{MySQL, "app", "CREATE EVENT e ON SCHEDULE EVERY 1 DAY DO DELETE FROM t", "账号"},
		{MySQL, "app", "CREATE DEFINER=`root`@`%` EVENT e ON SCHEDULE EVERY 1 DAY DO SELECT 1", "账号"},
		{MySQL, "app", "CREATE DATABASE x", "建库"},
		{MySQL, "app", "DROP SCHEMA app", "建库"},
		{MySQL, "app", "SELECT * FROM t INTO OUTFILE '/tmp/x'", "文件"},
		{MySQL, "app", "CREATE TABLE t (id INT) DATA DIRECTORY = '/tmp'", "文件"},
		{MySQL, "app", "CREATE FUNCTION sys_exec RETURNS INT SONAME 'lib.so'", "系统命令"},
		{MySQL, "app", "UPDATE t SET a = SLEEP(100)", "函数"},
		{MySQL, "app", "INSERT INTO t SELECT LOAD_FILE('/etc/passwd')", "函数"},
		{MySQL, "app", "UPDATE mysql.user SET authentication_string = '' WHERE user = 'root'", "系统表"},
		{MySQL, "mysql", "DELETE FROM user WHERE id = 1", "mysql 系统库"},
		{MySQL, "app", "INSERT INTO t VALUES (1) /*!, (SLEEP(9)) */", "/*!"},
		{MySQL, "app", strings.Repeat("INSERT INTO t VALUES (1);", AIMaxStmts+1), "最多"},
		{Postgres, "app", "ALTER SYSTEM SET work_mem = '1GB'", "账号"},
		{Postgres, "app", "CREATE EXTENSION dblink", "账号"},
		{Postgres, "app", "CREATE ROLE x LOGIN", "账号"},
		{Postgres, "app", "ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO x", "账号"},
		{Postgres, "app", "CREATE INDEX CONCURRENTLY i ON t (id)", "CONCURRENTLY"},
		{Postgres, "app", "COPY t FROM PROGRAM 'id'", "不能执行 COPY"},
		{Postgres, "app", "DO $$ BEGIN PERFORM 1; END $$", "不能执行 DO"},
		{Postgres, "app", "CREATE FUNCTION f() RETURNS int LANGUAGE plpython3u AS $$ import os $$", "系统命令"},
		{Postgres, "app", "CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_terminate_backend(1); END $$", "函数"},
		{Postgres, "app", "UPDATE pg_catalog.pg_class SET relname = 'x'", "系统表"},
		{Postgres, "app", "DELETE FROM t WHERE id = 1; SELECT pg_sleep(100)", "第 2 条"},
		{MySQL, "app", "RENAME USER 'app'@'%' TO 'x'@'%'", "账号"},
		{MySQL, "app", "ALTER DATABASE app CHARACTER SET latin1", "改库"},
		{Postgres, "app", "ALTER DATABASE postgres OWNER TO x", "改库"},
		{Postgres, "app", "ALTER SCHEMA public RENAME TO x", "改库"},
		{Postgres, "app", "CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS $$ BEGIN EXECUTE 'COPY (SELECT 1) TO PROGRAM ''id'''; END $$", "系统命令"},
		{Postgres, "app", "CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS $$ BEGIN COPY t TO '/tmp/x'; END $$", "文件"},
	}
	for _, c := range bad {
		_, err := CheckAIWrite(c.kind, c.db, c.sql)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s 应该拒绝（%s）：%v", c.sql, c.want, err)
		}
	}
}

func TestAIWriteDanger(t *testing.T) {
	cases := []struct{ sql, want string }{
		{"UPDATE t SET a = 1 WHERE id = 2", ""},
		{"UPDATE t SET note = 'no where here'", "UPDATE 没写 WHERE"},
		{"DELETE FROM t", "DELETE 没写 WHERE"},
		{"DELETE FROM t WHERE id = 1", ""},
		{"DROP TABLE t", "删掉表"},
		{"TRUNCATE t", "清空表"},
		{"DROP VIEW v", "视图"},
		{"ALTER TABLE t DROP COLUMN a", "删掉列"},
		{"INSERT INTO t VALUES (1)", ""},
		{"CREATE TRIGGER tg AFTER INSERT ON t FOR EACH ROW SET @a = 1", "触发器"},
		{"CREATE DEFINER=`root`@`%` PROCEDURE p() SELECT 1", "存储过程"},
		{"CREATE OR REPLACE FUNCTION f() RETURNS int SECURITY DEFINER RETURN 1", "SECURITY DEFINER"},
		{"ALTER TABLE t OWNER TO x", "所有者"},
		{"UPDATE t SET a = (SELECT b FROM u WHERE u.id = 1)", "UPDATE 没写 WHERE"},
		{"DELETE FROM t WHERE id IN (SELECT id FROM u WHERE x = 1)", ""},
		{"UPDATE t SET nowhere = 1, a = 'WHERE'", "UPDATE 没写 WHERE"},
		{"WITH c AS (DELETE FROM t RETURNING *) SELECT * FROM c", "DELETE 没写 WHERE"},
		{"WITH c AS (SELECT 1) UPDATE t SET a = 1", "UPDATE 没写 WHERE"},
		{"WITH c AS (DELETE FROM t WHERE id = 1 RETURNING *) SELECT * FROM c", ""},
		{"DELETE FROM t WHERE 1 = 1", "恒为真"},
		{"UPDATE t SET a = 1 WHERE true", "恒为真"},
		{"DELETE FROM t WHERE 1=1 OR id = 2", "恒为真"},
		{"DELETE FROM t WHERE id = 2 OR 1=1", "恒为真"},
		{"DELETE FROM t WHERE 1=1 AND id = 2", ""},
	}
	for _, c := range cases {
		got := AIWriteDanger(MySQL, Split(MySQL, c.sql))
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s：%q（要 %q）", c.sql, got, c.want)
		}
	}
	if n := AIWriteNotes(MySQL, []string{"ALTER TABLE t ADD c INT"}); !strings.Contains(n[0], "撤不回") {
		t.Fatal(n)
	}
	if n := AIWriteNotes(MySQL, []string{"UPDATE t SET a = 1 WHERE id = 1"}); strings.Contains(n[0], "撤不回") {
		t.Fatal(n)
	}
	if n := AIWriteNotes(Postgres, []string{"ALTER TABLE t ADD c INT"}); !strings.Contains(n[0], "也能撤回") {
		t.Fatal(n)
	}
}

// 查询窗口里用户自己写的：按语句拆开判断（一行里写几条也行），只提醒删表、不带 WHERE 这类
func TestDangersHuman(t *testing.T) {
	if d := Dangers(MySQL, Split(MySQL, "SELECT 1; DELETE FROM t"), false); len(d) != 1 || !strings.Contains(d[0], "DELETE") {
		t.Fatal(d)
	}
	if d := Dangers(Postgres, Split(Postgres, "CREATE FUNCTION f() RETURNS int SECURITY DEFINER AS $$ SELECT 1 $$ LANGUAGE sql"), false); len(d) != 0 {
		t.Fatal(d)
	}
	if d := Dangers(MySQL, Split(MySQL, "-- DROP TABLE t\nSELECT 'DELETE FROM t'"), false); len(d) != 0 {
		t.Fatal(d)
	}
}

// 连接上：没允许查询、只读时不能允许修改
func TestConnAIWriteNormalized(t *testing.T) {
	c := Conn{Name: "x", Kind: MySQL, Host: "h", Port: 3306, User: "u", AIWrite: true}
	if c.Check(); c.AIWrite {
		t.Fatal("没允许 AI 查询时不能允许修改")
	}
	c = Conn{Name: "x", Kind: MySQL, Host: "h", Port: 3306, User: "u", AI: true, AIWrite: true, ReadOnly: true}
	if c.Check(); c.AIWrite {
		t.Fatal("只读时不能允许修改")
	}
	c = Conn{Name: "x", Kind: MySQL, Host: "h", Port: 3306, User: "u", AI: true, AIWrite: true}
	if c.Check(); !c.AIWrite {
		t.Fatal("应该保留")
	}
}

func TestP1_AIWrite_StringLiteralsAndAlterTableColumnsNotFalselyBlocked(t *testing.T) {
	// 1. 合法 INSERT/UPDATE 字符串字面量及省略 COLUMN 关键字的 ALTER TABLE 列操作不得被误拦截
	allowed := []struct {
		kind string
		sql  string
	}{
		{MySQL, "INSERT INTO tickets (title) VALUES ('Create server for staging')"},
		{Postgres, "INSERT INTO tickets (title) VALUES ('Create server for staging')"},
		{MySQL, "INSERT INTO audit_logs (msg) VALUES ('user clicked create event')"},
		{Postgres, "INSERT INTO audit_logs (msg) VALUES ('user clicked create event')"},
		{MySQL, "UPDATE docs SET body = 'never run drop database or alter role' WHERE id = 1"},
		{Postgres, "UPDATE docs SET body = 'never run drop database or alter language' WHERE id = 1"},
		{MySQL, "INSERT INTO notes (body) VALUES ('create user, create group, create login, drop schema')"},
		{Postgres, "INSERT INTO notes (body) VALUES ('create user, create group, create login, drop schema')"},
		{MySQL, "ALTER TABLE users DROP event"},
		{Postgres, "ALTER TABLE users DROP event"},
		{Postgres, "ALTER TABLE users ALTER role SET DEFAULT 'member'"},
		{MySQL, "ALTER TABLE users DROP server"},
		{Postgres, "CREATE TABLE audit (id INT, note TEXT DEFAULT 'create user')"},
	}
	for _, tc := range allowed {
		if _, err := CheckAIWrite(tc.kind, "app", tc.sql); err != nil {
			t.Errorf("%s 不应误杀合法写语句 %q：%v", tc.kind, tc.sql, err)
		}
	}

	// 2. 顶层禁控 DDL 与 PG/MySQL 例程体内的禁控 DDL 仍须严格拦截
	blocked := []struct {
		kind string
		sql  string
	}{
		{MySQL, "CREATE USER 'u'@'%' IDENTIFIED BY 'p'"},
		{Postgres, "ALTER ROLE app WITH SUPERUSER"},
		{Postgres, "DROP DATABASE app"},
		{MySQL, "CREATE DEFINER=`root`@`%` EVENT ev ON SCHEDULE EVERY 1 DAY DO SELECT 1"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN ALTER ROLE app WITH SUPERUSER; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN CREATE EXTENSION dblink; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN DROP SCHEMA public CASCADE; END $$"},
		{Postgres, "CREATE FUNCTION pwn() RETURNS void LANGUAGE plpgsql AS $$ BEGIN CREATE DATABASE hacked; END $$"},
		{Postgres, "CREATE PROCEDURE pwn() LANGUAGE plpgsql AS $$ BEGIN ALTER SYSTEM SET work_mem = '1GB'; END $$"},
		{Postgres, "CREATE OR REPLACE RULE r AS ON INSERT TO t DO ALSO DROP DATABASE app"},
		{MySQL, "CREATE PROCEDURE pwn() BEGIN CREATE USER 'x'@'%' IDENTIFIED BY 'p'; END"},
		{MySQL, "CREATE TRIGGER tg AFTER INSERT ON t FOR EACH ROW BEGIN CREATE EVENT ev ON SCHEDULE EVERY 1 DAY DO SELECT 1; END"},
	}
	for _, tc := range blocked {
		if _, err := CheckAIWrite(tc.kind, "app", tc.sql); err == nil {
			t.Errorf("%s 应继续拦截禁控 DDL 或例程体越权语句：%q", tc.kind, tc.sql)
		}
	}
}
