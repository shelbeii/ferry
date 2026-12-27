package dbx

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"

	"github.com/captain/ferry/internal/proto"
)

var selectInto = regexp.MustCompile(`(?i)\binto\b`)

// queryWrite 也覆盖可返回结果集的改动。不能仅按是否有列决定能否重放。
func queryWrite(kind, stmt string) bool {
	word := FirstWord(kind, stmt)
	switch word {
	case "WITH", "EXPLAIN":
		return reModify.MatchString(stmtFlat(kind, stmt))
	case "SELECT":
		return selectInto.MatchString(stmt) && selectInto.MatchString(stmtFlat(kind, stmt))
	}
	return !readOnlyWords[word]
}

type batchCounts struct {
	success, failed, skipped int
}

func (c batchCounts) String() string {
	return fmt.Sprintf("成功 %d，失败 %d，跳过 %d", c.success, c.failed, c.skipped)
}

func countBatch(rs []Result) (c batchCounts) {
	for _, r := range rs {
		switch r.State {
		case "skipped":
			c.skipped++
		case "failed":
			c.failed++
		case "success":
			c.success++
		}
	}
	return c
}

// finishQuery 保留每条输入的位置。语句执行成功和事务最终提交分别记录。
// 只跟踪本批显式的事务边界，不推断保存点、隐式提交或上一批的事务范围。
func finishQuery(kind string, stmts []string, rs []Result) ([]Result, error) {
	start := -1
	endTx := func(i int, outcome string) {
		if start >= 0 {
			for j := start; j <= i; j++ {
				rs[j].Transaction = outcome
			}
			start = -1
		} else {
			rs[i].Transaction = outcome
		}
	}
	for i := range rs {
		r := &rs[i]
		word := FirstWord(kind, r.SQL)
		switch word {
		case "BEGIN", "START", "COMMIT", "END", "ROLLBACK", "ABORT", "SAVEPOINT", "RELEASE":
			// SQLite 等驱动可能沿用上一条 DML 的影响行数。
			r.Affected, r.LastID = nil, nil
		case "CREATE", "DROP", "ALTER", "TRUNCATE", "RENAME", "LOCK", "UNLOCK", "SET":
			// MySQL 部分 DDL 在实际执行前就会提交，即使该语句随后报错。
			if kind == MySQL && start >= 0 {
				endTx(i, "unknown")
			}
		}
		if r.Error != "" {
			r.State = "failed"
			if word == "COMMIT" || word == "END" || word == "ROLLBACK" || r.Transaction == "unknown" {
				endTx(i, "unknown")
			}
			continue
		}
		r.State = "success"
		r.CanExport = len(r.Columns) > 0 && stoppable(kind, r.SQL) && !queryWrite(kind, r.SQL)
		switch word {
		case "BEGIN", "START":
			if word == "START" && !strings.HasPrefix(stmtFlat(kind, r.SQL), "START TRANSACTION") {
				continue
			}
			if start >= 0 {
				endTx(i-1, "unknown")
			}
			start = i
		case "COMMIT", "END":
			if r.Transaction == "rolled_back" {
				endTx(i, "rolled_back")
			} else {
				endTx(i, "committed")
			}
		case "ROLLBACK", "ABORT":
			if strings.Contains(" "+stmtFlat(kind, r.SQL)+" ", " TO ") {
				endTx(i, "unknown")
			} else {
				endTx(i, "rolled_back")
			}
		}
	}
	if start >= 0 {
		endTx(len(rs)-1, "pending")
	}
	for _, stmt := range stmts[len(rs):] {
		rs = append(rs, Result{SQL: stmt, State: "skipped"})
	}
	c := countBatch(rs)
	if c.failed+c.skipped > 0 || hasExplicitTransaction(rs) {
		for i := range rs {
			rs[i].CanExport = false
		}
	} else {
		// 批次内若后续语句修改了会话状态（USE / SET / RESET / DISCARD / 建删临时表等），
		// 在其之前执行的结果已无法在同一会话中安全重放导出，仅允许后续未再被改写的结果导出。
		lastMut := -1
		for i, r := range rs {
			if r.State == "success" && mutatesSessionState(kind, r.SQL) {
				lastMut = i
				rs[i].CanExport = false
			}
		}
		for i := 0; i < lastMut && i < len(rs); i++ {
			rs[i].CanExport = false
		}
	}
	if c.failed+c.skipped != 0 {
		return rs, fmt.Errorf("SQL 批次未全部成功（%s）", c)
	}
	return rs, nil
}

func mutatesSessionState(kind, stmt string) bool {
	switch FirstWord(kind, stmt) {
	case "USE", "SET", "RESET", "DISCARD", "CREATE", "DROP", "ALTER", "TRUNCATE", "RENAME",
		"INSERT", "UPDATE", "DELETE", "MERGE", "REPLACE", "COPY",
		"DO", "CALL", "EXECUTE", "EXEC", "ATTACH", "DETACH", "PRAGMA":
		return true
	}
	if postgresProtocol(kind) {
		// 识别带模式名、引号或隔着注释/空白的 set_config 调用，不匹配字符串。
		candidate := false
		for _, tok := range lexSQL(kind, stmt) {
			switch tok.Kind {
			case tokSpace, tokBlockComment, tokLineComment:
				continue
			}
			if candidate && tok.Text == "(" {
				return true
			}
			id, ok := unquoteRestoreIdent(kind, tok)
			candidate = ok && id == "set_config"
		}
	}
	if kind == MySQL {
		if strings.Contains(stmtFlat(kind, stmt), ":=") {
			return true
		}
		into := false
		for _, tok := range lexSQL(kind, stmt) {
			switch tok.Kind {
			case tokSpace, tokLineComment, tokBlockComment:
				continue
			}
			if into && strings.HasPrefix(tok.Text, "@") {
				return true
			}
			into = tok.Kind == tokWord && strings.EqualFold(tok.Text, "INTO")
		}
	}
	return false
}

func hasExplicitTransaction(rs []Result) bool {
	for _, r := range rs {
		if r.Transaction != "" {
			return true
		}
	}
	return false
}

// 不把任意首词、字面量、注释或驱动错误带进审计。对象仅提取常见语法中的普通表名。
var auditTable = regexp.MustCompile(`(?i)^\s*(?:(?:insert|replace)\s+into|update|delete\s+from|(?:alter|create|drop|truncate)\s+table(?:\s+if(?:\s+not)?\s+exists)?)\s+([a-z_][a-z_0-9]{0,63}(?:\.[a-z_][a-z_0-9]{0,63})?)(?:[\s(;]|$)`)

func statementSummary(kind, s string) string {
	op := FirstWord(kind, s)
	switch op {
	case "SELECT", "WITH", "EXPLAIN", "INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE", "CREATE", "ALTER", "DROP", "TRUNCATE", "RENAME", "GRANT", "REVOKE", "SET", "CALL", "COPY", "BEGIN", "START", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE", "ABORT":
	default:
		op = "SQL"
	}
	if m := auditTable.FindStringSubmatch(s); m != nil {
		op += " " + m[1]
	}
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%s sha256=%x", op, sum[:12])
}

// SQLSummary 用于结构设计、事务保存等只有整体结果的操作。
func SQLSummary(kind string, stmts []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "请求 %d 条", len(stmts))
	for i, s := range stmts {
		if b.Len() >= proto.AuditMaxDetail {
			break
		}
		fmt.Fprintf(&b, "\n#%d %s", i+1, statementSummary(kind, s))
	}
	return b.String()
}

// QueryAudit 和查询窗口使用同一组结果。跳过的语句仅记位置，不记作已执行的操作。
func QueryAudit(kind string, rs []Result) string {
	var hasWrite bool
	var b strings.Builder
	for _, r := range rs {
		if r.State != "skipped" && queryWrite(kind, r.SQL) {
			hasWrite = true
			break
		}
	}
	if !hasWrite {
		return ""
	}
	for i, r := range rs {
		if b.Len() >= proto.AuditMaxDetail {
			break
		}
		fmt.Fprintf(&b, "\n#%d %s", i+1, r.State)
		if r.State == "skipped" {
			continue
		}
		fmt.Fprintf(&b, " %s", statementSummary(kind, r.SQL))
		if r.Affected != nil {
			fmt.Fprintf(&b, " rows=%d", *r.Affected)
		}
		if r.Transaction != "" {
			fmt.Fprintf(&b, " tx=%s", r.Transaction)
		}
	}
	return countBatch(rs).String() + b.String()
}

// ExecAudit 保持结构设计界面原有的已执行结果数，同时为审计补上跳过的语句。
func ExecAudit(kind string, stmts []string, rs []Result, err error) (string, error) {
	if err != nil {
		return SQLSummary(kind, stmts), err
	}
	all, batchErr := finishQuery(kind, stmts, rs)
	return QueryAudit(kind, all), batchErr
}
