package dbx

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func legacyFirstWord(kind, stmt string) string {
	for _, tok := range lexSQL(kind, stmt) {
		switch tok.Kind {
		case tokSpace, tokLineComment:
			continue
		case tokBlockComment:
			if tok.Executable {
				return ""
			}
			continue
		case tokOther:
			if tok.Text == "(" {
				continue
			}
			return ""
		case tokWord:
			return strings.ToUpper(tok.Text)
		default:
			return ""
		}
	}
	return ""
}

func TestFirstWordStreamingParityWithLexSQL(t *testing.T) {
	kinds := []string{MySQL, Postgres, Kingbase, SQLite, SQLServer, ClickHouse, Dameng}
	stmts := []string{
		"",
		"   \t\r\n  ",
		"SELECT 1",
		"  (((select * from t)))",
		"-- line comment\nINSERT INTO t VALUES (1)",
		"--nospace\nSELECT 1",
		"# mysql hash comment\nDELETE FROM t",
		"// slash comment\nUPDATE t SET a = 1",
		"/* block */ /* second */ DROP TABLE t",
		"/* outer /* nested */ still comment */ CREATE TABLE t (id int)",
		"/*!50001 SELECT 1 */",
		"/*M!100000 SELECT 1 */",
		"/*T! SELECT 1 */",
		"/* unterminated comment",
		"E'select' FROM t",
		"e'select'",
		"'string' SELECT 1",
		"`quoted` SELECT 1",
		"\"quoted\" SELECT 1",
		"123 SELECT 1",
		"\u3000\u00A0SELECT 1",
		"  中文标识符 FROM t",
		"COPY public.items (id) FROM stdin;",
		"with cte as (select 1) select * from cte",
	}
	for _, kind := range kinds {
		for _, stmt := range stmts {
			got := FirstWord(kind, stmt)
			want := legacyFirstWord(kind, stmt)
			if got != want {
				t.Errorf("FirstWord(%q, %q) = %q, want %q", kind, stmt, got, want)
			}
		}
	}
}

func TestSessionLockRespectsContextCancelAndDetachPreventsRerunRace(t *testing.T) {
	s1 := newSession("app", nil, "1")
	s2 := newSession("app", nil, "2")
	cl := &Client{sessions: map[string]*session{"tab1": s1}}

	// 1. session.lock 必须响应 ctx 取消
	if err := s1.lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := s1.lock(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("等待会话锁取消应返回 context.Canceled，实际：%v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("session.lock 取消耗时过长：%v", time.Since(start))
	}

	// 2. detachSessionIf 仅摘除目标实例，绝不误伤并发新建的 s2
	if got := cl.detachSessionIf("tab1", s2); got != nil {
		t.Fatal("target 不匹配时不应摘除当前会话")
	}
	if cl.sessions["tab1"] != s1 {
		t.Fatal("target 不匹配时应保留原会话")
	}
	cl.detachSessionIf("tab1", s1)
	if cl.sessions["tab1"] != nil {
		t.Fatal("target 匹配时应已从 sessions 摘除")
	}
	s1.unlock()
}

type repeatCopyReader struct {
	prefix string
	off    int
	left   int
}

func (r *repeatCopyReader) Read(p []byte) (int, error) {
	if r.off < len(r.prefix) {
		n := copy(p, r.prefix[r.off:])
		r.off += n
		return n, nil
	}
	if r.left <= 0 {
		return 0, io.EOF
	}
	line := "1\tpayload-data-for-copy-cancel-check\n"
	n := 0
	for r.left > 0 && n+len(line) <= len(p) {
		copy(p[n:], line)
		n += len(line)
		r.left -= len(line)
	}
	if n == 0 {
		n = copy(p, line[:min(len(p), r.left)])
		r.left -= n
	}
	return n, nil
}

func TestScanRestoreDropTargetsCancelsDuringPGCopy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &repeatCopyReader{
		prefix: "DROP TABLE public.demo;\nCOPY public.demo (id, body) FROM stdin;\n",
		left:   16 << 20, // 16 MB COPY 数据流
	}
	var ticks atomic.Int32
	_, _, err := scanRestoreDropTargetsWithProgress(ctx, Postgres, src, func() {
		if ticks.Add(1) >= 3 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("COPY 流预检取消应返回 context.Canceled，实际：%v", err)
	}
	if src.left < 8<<20 {
		t.Fatalf("取消后不应继续读完整份 16MB COPY 流（剩余 %d 字节）", src.left)
	}
}

func TestSchemaColumnsSQLite1RTT(t *testing.T) {
	dbFile := filepath.Join(t.TempDir(), "test.db")
	if err := os.WriteFile(dbFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cn := &Conn{ID: "sqlite-cols", Name: "test", Kind: SQLite, File: dbFile}
	m := &Manager{}
	cl, release, err := m.Open(context.Background(), cn, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	db, err := cl.DB(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT, created_at TEXT);
		CREATE TABLE orders (id INTEGER PRIMARY KEY, user_id INTEGER, amount REAL);`); err != nil {
		t.Fatal(err)
	}
	cols, err := cl.SchemaColumns(context.Background(), "")
	if err != nil {
		t.Fatalf("SchemaColumns 失败：%v", err)
	}
	if got := strings.Join(cols["users"], ","); got != "id,email,created_at" {
		t.Fatalf("users 列 = %q，期望 id,email,created_at", got)
	}
	if got := strings.Join(cols["orders"], ","); got != "id,user_id,amount" {
		t.Fatalf("orders 列 = %q，期望 id,user_id,amount", got)
	}
}
