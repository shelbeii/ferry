package dbx

import (
	"strings"
	"testing"
)

func TestKingbaseFinalAuditProtocolParity(t *testing.T) {
	// 1. WhereSQL 对 Kingbase 使用 CAST(... AS TEXT) 与单反斜杠 ESCAPE
	sqlText, args, err := WhereSQL(Kingbase, "", []Filter{{Col: "age", Op: "contains", Value: "18"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sqlText, `CAST("age" AS TEXT) LIKE $1 ESCAPE '\'`) || len(args) != 1 || args[0] != "%18%" {
		t.Fatalf("unexpected Kingbase WhereSQL: %q args=%v", sqlText, args)
	}

	// 2. Stmt.Preview 对 Kingbase 代入 $1 / $2 占位符
	preview := (Stmt{SQL: `UPDATE "t" SET "name" = $1 WHERE "id" = $2`, Args: []any{"alice", 7}}).Preview(Kingbase)
	if preview != `UPDATE "t" SET "name" = 'alice' WHERE "id" = '7'` {
		t.Fatalf("unexpected Kingbase Stmt.Preview: %q", preview)
	}

	// 3. EstimateCandidates 支持 Kingbase
	cands := EstimateCandidates(Kingbase, []string{"SELECT 1", "UPDATE t SET a = 1", "DELETE FROM t"})
	if len(cands) != 2 || cands[0] != 1 || cands[1] != 2 {
		t.Fatalf("unexpected Kingbase EstimateCandidates: %v", cands)
	}

	// 4. batchSQLInserts 对 Kingbase 按双引号标识符模式合并 INSERT
	merged, n := batchSQLInserts(Kingbase, []string{
		`INSERT INTO "users" ("id", "name") VALUES (1, 'a')`,
		`INSERT INTO "users" ("id", "name") VALUES (2, 'b')`,
	}, 4096)
	if n != 2 || !strings.Contains(merged, "(1, 'a'),\n(2, 'b')") {
		t.Fatalf("Kingbase batchSQLInserts failed: n=%d sql=%q", n, merged)
	}

	// 5. OpSQL 支持 Kingbase create-schema
	stmts, err := OpSQL(Kingbase, "appdb", "", "create-schema", []string{"analytics"})
	if err != nil || len(stmts) != 1 || stmts[0] != `CREATE SCHEMA "analytics"` {
		t.Fatalf("Kingbase create-schema failed: stmts=%v err=%v", stmts, err)
	}
}
