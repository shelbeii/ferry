package dbx

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Change 表格里改的一行。
type Change struct {
	Op string `json:"op"` // update | insert | delete
	// Key 定位这一行的列（TableInfo.Key）原来的值；nil 值为 NULL
	Key map[string]*string `json:"key,omitempty"`
	// Values 改后的值（update 只含改了的列，insert 只含填了的列，没填的用默认值）；nil 值为 NULL
	Values map[string]*string `json:"values,omitempty"`
}

// Stmt 一条带参数的语句。
type Stmt struct {
	SQL    string
	Args   []any
	One    bool   // 必须正好影响一行
	Engine string // 来源表存储引擎（由 ChangeSQL 填充，确保直接调用 Apply 也能识别非事务引擎）
}

// Preview 把参数代入后的语句（给用户看；执行时仍用参数），跳过引号与注释内的占位符字符。
func (s Stmt) Preview(kind string) string {
	if len(s.Args) == 0 {
		return s.SQL
	}
	tokens := lexSQL(kind, s.SQL)
	var b strings.Builder
	n := 0
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind != tokOther {
			b.WriteString(tok.Text)
			continue
		}
		if usesQuestionPlaceholder(kind) && tok.Text == "?" && n < len(s.Args) {
			b.WriteString(literalArg(kind, s.Args[n]))
			n++
			continue
		}
		if kind == SQLServer && tok.Text == "@" && (i == 0 || tokens[i-1].Text != "@") && i+1 < len(tokens) && tokens[i+1].Kind == tokWord {
			w := tokens[i+1].Text
			if len(w) >= 2 && (w[0] == 'p' || w[0] == 'P') {
				allDigits := true
				for j := 1; j < len(w); j++ {
					if w[j] < '0' || w[j] > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					var k int
					fmt.Sscan(w[1:], &k)
					if k >= 1 && k <= len(s.Args) {
						b.WriteString(literalArg(kind, s.Args[k-1]))
						i++
						continue
					}
				}
			}
		}
		if postgresProtocol(kind) && tok.Text == "$" && i+1 < len(tokens) && tokens[i+1].Kind == tokOther &&
			len(tokens[i+1].Text) == 1 && tokens[i+1].Text[0] >= '1' && tokens[i+1].Text[0] <= '9' {
			j := i + 1
			var num strings.Builder
			for j < len(tokens) && tokens[j].Kind == tokOther && len(tokens[j].Text) == 1 && tokens[j].Text[0] >= '0' && tokens[j].Text[0] <= '9' {
				num.WriteString(tokens[j].Text)
				j++
			}
			var k int
			fmt.Sscan(num.String(), &k)
			if k >= 1 && k <= len(s.Args) {
				b.WriteString(literalArg(kind, s.Args[k-1]))
				i = j - 1
				continue
			}
		}
		b.WriteString(tok.Text)
	}
	return b.String()
}

func literalArg(kind string, a any) string {
	if a == nil {
		return "NULL"
	}
	return Literal(kind, fmt.Sprint(a))
}

func arg(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

// ChangeSQL 改动 → 语句。
func ChangeSQL(kind, db string, ti *TableInfo, changes []Change) ([]Stmt, error) {
	cols := map[string]ColumnInfo{}
	for _, c := range ti.Columns {
		cols[c.Name] = c
	}
	table := TableName(kind, db, ti.Schema, ti.Name)
	ph := func(n int) string {
		if kind == MySQL {
			return "?"
		}
		return fmt.Sprintf("$%d", n)
	}
	where := func(c Change, args []any) (string, []any, error) {
		if len(ti.Key) == 0 {
			return "", nil, fmt.Errorf("表 %s 没有主键，不能直接改数据（可以在查询里写 UPDATE）", ti.Name)
		}
		var conds []string
		for _, k := range ti.Key {
			v, ok := c.Key[k]
			if !ok {
				return "", nil, fmt.Errorf("缺少主键列 %s 的值", k)
			}
			if v == nil {
				conds = append(conds, Quote(kind, k)+" IS NULL")
				continue
			}
			args = append(args, *v)
			conds = append(conds, Quote(kind, k)+" = "+ph(len(args)))
		}
		return strings.Join(conds, " AND "), args, nil
	}
	sortedKeys := func(m map[string]*string) ([]string, error) {
		ks := make([]string, 0, len(m))
		for k := range m {
			if _, ok := cols[k]; !ok {
				return nil, fmt.Errorf("表 %s 没有列 %s", ti.Name, k)
			}
			if cols[k].Generated {
				return nil, fmt.Errorf("列 %s 是计算列，不能改", k)
			}
			ks = append(ks, k)
		}
		// 按表里的列顺序
		pos := map[string]int{}
		for i, c := range ti.Columns {
			pos[c.Name] = i
		}
		sort.Slice(ks, func(i, j int) bool { return pos[ks[i]] < pos[ks[j]] })
		return ks, nil
	}
	var out []Stmt
	for _, c := range changes {
		switch c.Op {
		case "update":
			ks, err := sortedKeys(c.Values)
			if err != nil {
				return nil, err
			}
			if len(ks) == 0 {
				continue
			}
			var sets []string
			var args []any
			for _, k := range ks {
				args = append(args, arg(c.Values[k]))
				sets = append(sets, Quote(kind, k)+" = "+ph(len(args)))
			}
			w, args, err := where(c, args)
			if err != nil {
				return nil, err
			}
			out = append(out, Stmt{SQL: "UPDATE " + table + " SET " + strings.Join(sets, ", ") + " WHERE " + w, Args: args, One: true, Engine: ti.Engine})
		case "insert":
			ks, err := sortedKeys(c.Values)
			if err != nil {
				return nil, err
			}
			if len(ks) == 0 {
				if kind == MySQL {
					out = append(out, Stmt{SQL: "INSERT INTO " + table + " () VALUES ()", One: true, Engine: ti.Engine})
				} else {
					out = append(out, Stmt{SQL: "INSERT INTO " + table + " DEFAULT VALUES", One: true, Engine: ti.Engine})
				}
				continue
			}
			var names, vals []string
			var args []any
			for _, k := range ks {
				args = append(args, arg(c.Values[k]))
				names = append(names, Quote(kind, k))
				vals = append(vals, ph(len(args)))
			}
			out = append(out, Stmt{SQL: "INSERT INTO " + table + " (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(vals, ", ") + ")", Args: args, One: true, Engine: ti.Engine})
		case "delete":
			w, args, err := where(c, nil)
			if err != nil {
				return nil, err
			}
			out = append(out, Stmt{SQL: "DELETE FROM " + table + " WHERE " + w, Args: args, One: true, Engine: ti.Engine})
		default:
			return nil, fmt.Errorf("不认识的改动 %q", c.Op)
		}
	}
	return out, nil
}

// 非事务引擎失败后，只允许重试明确未执行的改动。completed 是此前成功的语句数。
type nonTxApplyError struct {
	cause     error
	completed int
	outcome   string
}

func (e *nonTxApplyError) Error() string { return e.cause.Error() }
func (e *nonTxApplyError) Unwrap() error { return e.cause }
func (e *nonTxApplyError) JSONDetail() map[string]any {
	return map[string]any{"kind": "non-transactional-apply", "completed": e.completed, "outcome": e.outcome}
}

// ApplyResult 保存改动的结果。
type ApplyResult struct {
	SQL      []string `json:"sql"`
	Affected int64    `json:"affected"`
	Ms       int64    `json:"ms"`
}

// IsTransactionalEngine 判断目标表存储引擎是否支持事务回滚（MySQL MyISAM/MEMORY/CSV/ARCHIVE 等不支持）。
func IsTransactionalEngine(kind, engine string) bool {
	if kind != MySQL {
		return true
	}
	e := strings.TrimSpace(engine)
	if e == "" {
		return true
	}
	switch strings.ToUpper(e) {
	case "INNODB", "TOKUDB", "ROCKSDB", "MYROCKS", "NDB", "NDBCLUSTER":
		return true
	default:
		return false
	}
}

// Apply 在一个事务里执行改动；有一条没正好改到一行就全部撤销。
func (cl *Client) Apply(ctx context.Context, dbName string, stmts []Stmt) (*ApplyResult, error) {
	return cl.ApplyTable(ctx, dbName, nil, stmts)
}

// ApplyTable 在一个事务里执行表改动；对非事务存储引擎（如 MySQL MyISAM）在失败时如实提示无法回滚已执行语句。
func (cl *Client) ApplyTable(ctx context.Context, dbName string, ti *TableInfo, stmts []Stmt) (*ApplyResult, error) {
	if cl.Conn.ReadOnly {
		return nil, ErrReadOnly
	}
	db, err := cl.DB(ctx, dbName)
	if err != nil {
		return nil, err
	}
	engine := ""
	if ti != nil {
		engine = ti.Engine
	}
	if engine == "" {
		for _, s := range stmts {
			if s.Engine != "" {
				engine = s.Engine
				break
			}
		}
	}
	nonTx := engine != "" && !IsTransactionalEngine(cl.Conn.Kind, engine)
	rollbackNote := func(i int, curMutated int64) string {
		if !nonTx {
			return "已全部撤销"
		}
		if curMutated > 0 {
			if i == 0 {
				return fmt.Sprintf("%s 引擎不支持事务回滚，本条已永久修改 %d 行，请核对表数据", engine, curMutated)
			}
			return fmt.Sprintf("%s 引擎不支持事务回滚，前 %d 条改动及本条涉及的 %d 行可能已生效，请核对表数据", engine, i, curMutated)
		}
		if i == 0 {
			return "尚未生效"
		}
		return fmt.Sprintf("%s 引擎不支持事务回滚，前 %d 条改动可能已生效，请核对表数据", engine, i)
	}
	failure := func(i int, outcome string, err error) error {
		if nonTx {
			return &nonTxApplyError{err, i, outcome}
		}
		return err
	}
	start := time.Now()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, cl.explain(err)
	}
	defer tx.Rollback()
	res := &ApplyResult{SQL: []string{}}
	for i, s := range stmts {
		r, err := tx.ExecContext(ctx, s.SQL, s.Args...)
		if err != nil {
			outcome, note := "not-applied", rollbackNote(i, 0)
			var me *mysql.MySQLError
			if nonTx && (!errors.As(err, &me) || me.Number != 1062 || !s.One) {
				outcome = "unknown"
				note = fmt.Sprintf("%s 不支持事务回滚，本条结果不确定，请核对前 %d 条和当前行", engine, i)
			}
			return nil, failure(i, outcome, fmt.Errorf("第 %d 条没执行成功（%s）：%w\n%s", i+1, note, cl.explain(err), s.Preview(cl.Conn.Kind)))
		}
		n, nerr := r.RowsAffected()
		if nerr != nil {
			return nil, failure(i, "unknown", cl.explain(nerr))
		}
		if s.One && n != 1 {
			outcome := "applied"
			if n == 0 {
				outcome = "not-applied"
			}
			return nil, failure(i, outcome, fmt.Errorf("第 %d 条改到了 %d 行，应该正好 1 行：这一行可能已经被别人改了或删了（%s）\n%s", i+1, n, rollbackNote(i, n), s.Preview(cl.Conn.Kind)))
		}
		res.Affected += n
		res.SQL = append(res.SQL, s.Preview(cl.Conn.Kind))
	}
	if err := tx.Commit(); err != nil {
		return nil, failure(len(stmts), "unknown", cl.explain(err))
	}
	res.Ms = time.Since(start).Milliseconds()
	return res, nil
}

// ErrReadOnly 只读连接。
var ErrReadOnly = errors.New("这个连接设成了只读，不能改数据（可以在连接设置里关掉只读）")
