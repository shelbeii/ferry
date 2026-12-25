package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/dbx"
	"github.com/go-sql-driver/mysql"
)

func TestMigrationE2ESidecar(t *testing.T) {
	if os.Getenv("FERRY_MIGRATION_SIDECAR") == "1" {
		os.Exit(serve(os.Stdin, os.Stdout))
	}
}

// Set FERRY_MIGRATION_E2E to postgres=host:port,mysql=host:port[,mariadb=host:port].
// Servers must be test instances. The suite creates and removes its own databases.
// FERRY_MIGRATION_MYSQL_FALLBACK can name a MySQL target with local_infile=OFF.
func TestDatabaseMigrationE2E(t *testing.T) {
	spec := os.Getenv("FERRY_MIGRATION_E2E")
	if spec == "" {
		t.Skip("没有设置 FERRY_MIGRATION_E2E")
	}
	for _, entry := range strings.Split(spec, ",") {
		kind, source, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("非法测试服务 %q", entry)
		}
		t.Run(kind, func(t *testing.T) { testDatabaseMigration(t, kind, source) })
	}
}

type migrationWireResult struct {
	Kind        string          `json:"kind"`
	Msg         string          `json:"msg"`
	OK          bool            `json:"ok"`
	Data        json.RawMessage `json:"data"`
	Error       string          `json:"error"`
	ErrorDetail json.RawMessage `json:"errorDetail"`
	Logs        []string        `json:"-"`
}

type migrationSidecar struct {
	t    *testing.T
	in   *json.Encoder
	out  *json.Decoder
	seq  int
	pass string
}

func startMigrationSidecar(t *testing.T, ctx context.Context, password string) *migrationSidecar {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMigrationE2ESidecar$")
	cmd.Env = append(os.Environ(), "FERRY_MIGRATION_SIDECAR=1", "FERRY_HOME="+t.TempDir())
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		if err := cmd.Wait(); err != nil {
			t.Logf("sidecar: %v %s", err, stderr.String())
		}
	})
	s := &migrationSidecar{t: t, in: json.NewEncoder(in), out: json.NewDecoder(out), pass: password}
	var ready struct{ Ready bool }
	if err := s.out.Decode(&ready); err != nil || !ready.Ready {
		t.Fatalf("sidecar 没有就绪：%+v %v", ready, err)
	}
	return s
}

func (s *migrationSidecar) do(args []string, env map[string]string, cancelAt string) migrationWireResult {
	s.t.Helper()
	s.seq++
	id := strconv.Itoa(s.seq)
	if err := s.in.Encode(map[string]any{"id": id, "op": "run", "args": append([]string{"--json"}, args...), "env": env}); err != nil {
		s.t.Fatal(err)
	}
	var result migrationWireResult
	var lines []string
	for {
		var wire struct {
			ID   string
			Outs []string
			Err  string
			Exit *int
		}
		if err := s.out.Decode(&wire); err != nil {
			s.t.Fatalf("%v：%v %v", args, err, lines)
		}
		if wire.ID != id {
			s.t.Fatalf("请求 ID = %s，需要 %s", wire.ID, id)
		}
		if wire.Err != "" {
			lines = append(lines, wire.Err)
		}
		for _, raw := range wire.Outs {
			lines = append(lines, raw)
			var message migrationWireResult
			if err := json.Unmarshal([]byte(raw), &message); err != nil {
				s.t.Fatal(err)
			}
			if message.Kind == "result" {
				result = message
			}
			cancelOnProgress := cancelAt == "progress" && message.Kind == "progress"
			cancelOnStep := cancelAt != "" && message.Kind == "step" && message.Msg == cancelAt
			if cancelOnProgress || cancelOnStep {
				cancelAt = ""
				if err := s.in.Encode(map[string]any{"id": id, "op": "cancel"}); err != nil {
					s.t.Fatal(err)
				}
			}
		}
		if wire.Exit != nil {
			if result.Kind == "" || result.OK != (*wire.Exit == 0) || cancelAt != "" {
				s.t.Fatalf("%v：exit %d，cancelAt %q，输出 %v", args, *wire.Exit, cancelAt, lines)
			}
			result.Logs = lines
			return result
		}
	}
}

func (s *migrationSidecar) save(kind, addr, name, user string, readOnly bool) dbx.Conn {
	s.t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		s.t.Fatal(err)
	}
	p, _ := strconv.Atoi(port)
	c := dbx.Conn{Kind: kind, Name: name, Host: host, Port: p, User: user, ReadOnly: readOnly}
	r := s.do([]string{"db", "save"}, map[string]string{"FERRY_DB_CONN": migrationJSON(c)}, "")
	if !r.OK || json.Unmarshal(r.Data, &c) != nil || c.ID == "" {
		s.t.Fatalf("保存连接：%+v", r)
	}
	return c
}

func (s *migrationSidecar) migrate(sub string, source, dest dbx.Conn, db string, options dbx.MigrationOptions, cancelAt string) migrationWireResult {
	s.t.Helper()
	return s.do([]string{"db", sub, source.ID, db}, map[string]string{
		dbx.PasswordEnv(source.ID): s.pass,
		dbx.PasswordEnv(dest.ID):   s.pass,
		"FERRY_DB_REQ": migrationJSON(map[string]any{"migration": struct {
			TargetConn string `json:"targetConn"`
			dbx.MigrationOptions
		}{dest.ID, options}}),
	}, cancelAt)
}

func migrationJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func testDatabaseMigration(t *testing.T, name, addr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	password := os.Getenv("FERRY_MIGRATION_PASSWORD")
	kind, user, defaultDB := dbx.MySQL, "root", ""
	if name == "postgres" {
		kind, user, defaultDB = dbx.Postgres, "postgres", "postgres"
	}
	admin := migrationTestDB(t, ctx, kind, addr, user, password, defaultDB)
	defer admin.Close()
	otherAddr := os.Getenv("FERRY_MIGRATION_TARGET_" + strings.ToUpper(name))
	if otherAddr == "" {
		otherAddr = addr
	}
	otherAdmin := migrationTestDB(t, ctx, kind, otherAddr, user, password, defaultDB)
	defer otherAdmin.Close()
	s := startMigrationSidecar(t, ctx, password)
	source := s.save(kind, addr, "源连接", user, true)
	dest := s.save(kind, otherAddr, "目标连接", user, false)
	readOnly := s.save(kind, otherAddr, "只读目标", user, true)
	stamp := "fm_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	mkDB := func(suffix, endpoint string, root *sql.DB) (string, *sql.DB) {
		db := stamp + "_" + suffix
		migrationExec(t, root, "CREATE DATABASE "+db)
		conn := migrationTestDB(t, ctx, kind, endpoint, user, password, db)
		// The sidecar also keeps connections. Close them before PostgreSQL drops the database.
		t.Cleanup(func() {
			_ = conn.Close()
			cleanup := migrationTestDB(t, context.Background(), kind, endpoint, user, password, defaultDB)
			defer cleanup.Close()
			q := "DROP DATABASE IF EXISTS " + db
			if kind == dbx.Postgres {
				q += " WITH (FORCE)"
			}
			if _, err := cleanup.Exec(q); err != nil {
				t.Errorf("清理 %s：%v", db, err)
			}
		})
		return db, conn
	}
	srcDB, src := mkDB("src", addr, admin)
	wholeDB, whole := mkDB("whole", otherAddr, otherAdmin)
	partDB, part := mkDB("part", otherAddr, otherAdmin)
	dataDB, data := mkDB("data", otherAddr, otherAdmin)
	failedDB, failed := mkDB("fail", otherAddr, otherAdmin)
	lockedDB, locked := mkDB("lock", otherAddr, otherAdmin)
	seedMigrationSource(t, kind, srcDB, src)

	wantOK := func(r migrationWireResult) {
		t.Helper()
		if !r.OK {
			t.Fatalf("迁移失败：%s %s", r.Error, r.ErrorDetail)
		}
	}
	// 在同一个桌面服务进程中确认编辑和删除都会淘汰已打开的连接。
	probe := s.save(kind, addr, "连接池检查", user, true)
	checkPool := func(open, present bool) {
		t.Helper()
		r := s.do([]string{"db", "list"}, nil, "")
		wantOK(r)
		var list struct {
			Opened      []string
			Connections []dbx.Conn
		}
		if err := json.Unmarshal(r.Data, &list); err != nil {
			t.Fatal(err)
		}
		var hasPool, hasRow bool
		for _, id := range list.Opened {
			hasPool = hasPool || id == probe.ID
		}
		for _, row := range list.Connections {
			hasRow = hasRow || row.ID == probe.ID
		}
		if hasPool != open || hasRow != present {
			t.Fatalf("连接池=%v，连接记录=%v", hasPool, hasRow)
		}
	}
	for _, op := range []string{"save", "remove"} {
		wantOK(s.do([]string{"db", "databases", probe.ID}, map[string]string{dbx.PasswordEnv(probe.ID): password}, ""))
		checkPool(true, true)
		if op == "save" {
			probe.Name = "修改连接池检查"
			wantOK(s.do([]string{"db", "save"}, map[string]string{"FERRY_DB_CONN": migrationJSON(probe)}, ""))
		} else {
			wantOK(s.do([]string{"db", "remove", probe.ID}, nil, ""))
		}
		checkPool(false, op == "save")
	}
	wantError := func(r migrationWireResult, want string) {
		t.Helper()
		if r.OK || !strings.Contains(r.Error, want) {
			t.Fatalf("需要错误 %q，得到 %+v", want, r)
		}
	}
	run := func(sub string, o dbx.MigrationOptions) migrationWireResult {
		return s.migrate(sub, source, dest, srcDB, o, "")
	}
	const planSub, runSub = "migrate-plan", "migrate-run"
	full := dbx.MigrationOptions{TargetDB: wholeDB, Whole: true}
	preview := run(planSub, full)
	wantOK(preview)
	var plan dbx.MigrationPlan
	wantMethod := "LOAD DATA LOCAL INFILE"
	if kind == dbx.Postgres {
		wantMethod = "COPY"
	}
	if err := json.Unmarshal(preview.Data, &plan); err != nil || len(plan.Tables) != 5 || plan.Method != wantMethod {
		t.Fatalf("全库预检：%s %v", preview.Data, err)
	}
	wholeRun := run(runSub, full)
	wantOK(wholeRun)
	var result dbx.MigrationResult
	if err := json.Unmarshal(wholeRun.Data, &result); err != nil || len(result.Completed) != 5 || result.Rows != 1006 {
		t.Fatalf("全库结果：%s %v", wholeRun.Data, err)
	}
	checkMigrationFixture(t, kind, whole)
	wantError(run(runSub, full), "目标是空库")
	wantError(s.migrate(planSub, source, readOnly, srcDB, full, ""), "只读")
	wantError(s.migrate(planSub, source, source, srcDB, dbx.MigrationOptions{TargetDB: srcDB, Whole: true}, ""), "相同")

	parent, child, simple := dbx.MigrationTable{Name: "parent"}, dbx.MigrationTable{Name: "a_child"}, dbx.MigrationTable{Name: "simple"}
	selected := dbx.MigrationOptions{TargetDB: partDB, Tables: []dbx.MigrationTable{child}}
	wantError(run(planSub, selected), "补选依赖表")
	selected.Tables = append(selected.Tables, parent)
	wantOK(run(runSub, selected))
	checkMigrationValue(t, part, "SELECT count(*) FROM a_child", "2")
	checkMigrationValue(t, part, "SELECT count(*) FROM parent", "2")
	if _, err := part.Exec("SELECT * FROM simple"); err == nil {
		t.Fatal("迁移了未选中的表")
	}
	if _, err := part.Exec("INSERT INTO a_child(id,parent_id,note) VALUES (99,999,'invalid')"); err == nil {
		t.Fatal("指定表外键没有恢复")
	}

	dataOnly := dbx.MigrationOptions{TargetDB: dataDB, DataOnly: true, Tables: []dbx.MigrationTable{simple}}
	wantError(run(planSub, dataOnly), "预先建表")
	migrationExec(t, data, "CREATE TABLE simple (id int PRIMARY KEY, n bigint NOT NULL)")
	wantError(run(planSub, dataOnly), "不兼容")
	migrationExec(t, data, "DROP TABLE simple", "CREATE TABLE simple (id int PRIMARY KEY, n int NOT NULL)")
	wantOK(run(planSub, dataOnly))
	migrationExec(t, data, "INSERT INTO simple VALUES (9, 99)")
	wantError(run(runSub, dataOnly), "已有数据")
	checkMigrationValue(t, data, "SELECT n FROM simple WHERE id=9", "99")
	migrationExec(t, data, "DELETE FROM simple")
	wantOK(run(runSub, dataOnly))
	checkMigrationValue(t, data, "SELECT sum(n) FROM simple", "17")

	migrationExec(t, failed, "CREATE TABLE simple (id int PRIMARY KEY, n int NOT NULL CHECK (n<8))")
	dataOnly.TargetDB = failedDB
	wantOK(run(planSub, dataOnly))
	wantError(run(runSub, dataOnly), "复制数据")
	checkMigrationValue(t, failed, "SELECT count(*) FROM simple", "0")
	// 一张非空表已经跳过，另一张因约束失败。事务回滚不应抹去跳过项，也不能把回滚的行记为提交。
	migrationExec(t, failed, "CREATE TABLE stream (id int PRIMARY KEY, payload text NOT NULL)", "INSERT INTO stream VALUES (1,'kept')")
	skipFailure := dataOnly
	skipFailure.IfExists = "skip"
	skipFailure.Tables = []dbx.MigrationTable{simple, {Name: "stream"}}
	failure := run(runSub, skipFailure)
	wantError(failure, "复制数据")
	var failedDetail struct{ Migration dbx.MigrationResult }
	if err := json.Unmarshal(failure.ErrorDetail, &failedDetail); err != nil {
		t.Fatal(err)
	}
	failedResult := failedDetail.Migration
	if len(failedResult.Skipped) != 1 || failedResult.Skipped[0].Name != "stream" || len(failedResult.Completed) != 0 || failedResult.Rows != 0 {
		t.Fatalf("失败后跳过项或已提交数错误：%s", failure.ErrorDetail)
	}
	const failedCounts = "已提交 0 张表、0 行，跳过 1 张非空表"
	failedAudit := s.do([]string{"audit", "--local", "--kind", "db-migrate", "--limit", "1"}, nil, "")
	wantOK(failedAudit)
	if !strings.Contains(strings.Join(failure.Logs, " "), failedCounts) || !strings.Contains(string(failedAudit.Data), failedCounts) {
		t.Fatalf("失败后审计或警告计数错误 %s %v", failedAudit.Data, failure.Logs)
	}
	checkMigrationValue(t, failed, "SELECT count(*) FROM simple", "0")
	checkMigrationValue(t, failed, "SELECT payload FROM stream WHERE id=1", "kept")

	migrationExec(t, locked, "CREATE TABLE simple (id int PRIMARY KEY, n int NOT NULL)")
	dataOnly.TargetDB = lockedDB
	lock, unlock, step := lockMigrationFixture(t, ctx, locked, kind)
	canceled := s.migrate(runSub, source, dest, srcDB, dataOnly, step)
	_, _ = lock.ExecContext(ctx, unlock)
	_ = lock.Close()
	if canceled.OK {
		t.Fatalf("取消后迁移仍成功：%s", canceled.Data)
	}
	checkMigrationValue(t, locked, "SELECT count(*) FROM simple", "0")
	wantOK(run(runSub, dataOnly))
	checkMigrationValue(t, locked, "SELECT sum(n) FROM simple", "17")

	// Slow the real target network until a progress message arrives during COPY/LOAD DATA.
	// This exercises cancellation with a live input stream, in addition to waiting for a table lock.
	streamDB, stream := mkDB("cancel_stream", otherAddr, otherAdmin)
	migrationExec(t, stream, "CREATE TABLE stream (id int PRIMARY KEY, payload text NOT NULL)")
	throughRelay := s.save(kind, throttleMigrationTarget(t, ctx, otherAddr), "限速目标", user, false)
	streamOnly := dbx.MigrationOptions{TargetDB: streamDB, DataOnly: true, Tables: []dbx.MigrationTable{{Name: "stream"}}}
	if r := s.migrate(runSub, source, throughRelay, srcDB, streamOnly, "progress"); r.OK {
		t.Fatalf("传输已开始后取消仍成功：%s", r.Data)
	}
	checkMigrationValue(t, stream, "SELECT count(*) FROM stream", "0")

	if fallbackAddr := os.Getenv("FERRY_MIGRATION_MYSQL_FALLBACK"); fallbackAddr != "" && name == "mysql" {
		fallbackAdmin := migrationTestDB(t, ctx, kind, fallbackAddr, user, password, "")
		defer fallbackAdmin.Close()
		fallback := s.save(kind, fallbackAddr, "INSERT 回退目标", user, false)
		fallbackDB, fallbackSQL := mkDB("insert", fallbackAddr, fallbackAdmin)
		o := dbx.MigrationOptions{TargetDB: fallbackDB, Tables: []dbx.MigrationTable{parent}}
		r := s.migrate(planSub, source, fallback, srcDB, o, "")
		wantOK(r)
		if err := json.Unmarshal(r.Data, &plan); err != nil || plan.Method != "INSERT" {
			t.Fatalf("没有选择 INSERT：%s %v", r.Data, err)
		}
		wantOK(s.migrate(runSub, source, fallback, srcDB, o, ""))
		checkMigrationValue(t, fallbackSQL, "SELECT HEX(raw) FROM parent WHERE id=1", "00FF5C0A")
		checkMigrationValue(t, fallbackSQL, "SELECT CAST(flags AS UNSIGNED) FROM parent WHERE id=1", "255")
	}

	// P0 + P1 端到端验证：自动创建目标库 + 多表并行迁移 + 跳过非空表(skip) + 覆盖(replace)
	autoDB := stamp + "_auto_parallel"
	t.Cleanup(func() {
		cleanup := migrationTestDB(t, context.Background(), kind, otherAddr, user, password, defaultDB)
		defer cleanup.Close()
		q := "DROP DATABASE IF EXISTS " + autoDB
		if kind == dbx.Postgres {
			q += " WITH (FORCE)"
		}
		_, _ = cleanup.Exec(q)
	})
	autoOpts := dbx.MigrationOptions{TargetDB: autoDB, Whole: true, CreateTargetDB: true, Concurrency: 2}
	wantOK(run(planSub, autoOpts))
	wantOK(run(runSub, autoOpts))
	autoConn := migrationTestDB(t, ctx, kind, otherAddr, user, password, autoDB)
	defer autoConn.Close()
	checkMigrationFixture(t, kind, autoConn)

	// 跳过非空表（skip）：在应跳过的表写入仅存在于目标库的哨兵值，再清空 simple 重跑 whole + skip，
	// 验证：1) Skipped 明确包含非空表；2) 已迁表的目标哨兵值未被覆盖；3) 空表 simple 按主键精确补齐。
	migrationExec(t, autoConn, "UPDATE a_child SET note = 'target-kept-sentinel' WHERE id = 1", "DELETE FROM simple")
	skipOpts := dbx.MigrationOptions{TargetDB: autoDB, Whole: true, IfExists: "skip", Concurrency: 2}
	wantOK(run(planSub, skipOpts))
	skipRun := run(runSub, skipOpts)
	wantOK(skipRun)
	var skipRes dbx.MigrationResult
	hasSkippedChild := func(list []dbx.MigrationTable) bool {
		return slices.ContainsFunc(list, func(mt dbx.MigrationTable) bool {
			return mt.Name == "a_child"
		})
	}
	if err := json.Unmarshal(skipRun.Data, &skipRes); err != nil || !hasSkippedChild(skipRes.Skipped) || hasSkippedChild(skipRes.Completed) {
		t.Fatalf("skip 模式应明确跳过 a_child 等已有数据表：%s %v", skipRun.Data, err)
	}
	checkSkipped := func(w migrationWireResult, r dbx.MigrationResult) {
		t.Helper()
		summary := fmt.Sprintf("已提交 %d 张表、%d 行，跳过 %d 张非空表", len(r.Completed), r.Rows, len(r.Skipped))
		audit := s.do([]string{"audit", "--local", "--kind", "db-migrate", "--limit", "1"}, nil, "")
		wantOK(audit)
		if !strings.Contains(strings.Join(w.Logs, " "), "迁移完成，"+summary) || !strings.Contains(string(audit.Data), summary) {
			t.Fatalf("跳过数与实际结果不一致：%s，审计 %s，日志 %v", summary, audit.Data, w.Logs)
		}
	}
	checkSkipped(skipRun, skipRes)
	checkMigrationValue(t, autoConn, "SELECT note FROM a_child WHERE id=1", "target-kept-sentinel")
	checkMigrationValue(t, autoConn, "SELECT n FROM simple WHERE id=1", "7")
	checkMigrationValue(t, autoConn, "SELECT n FROM simple WHERE id=2", "10")
	// 仅保留一行也属于非空表，不能推断为已完整迁移。
	migrationExec(t, autoConn, "DELETE FROM simple WHERE id=2")
	partial := run(runSub, dbx.MigrationOptions{TargetDB: autoDB, Tables: []dbx.MigrationTable{simple}, IfExists: "skip"})
	wantOK(partial)
	var partialResult dbx.MigrationResult
	if json.Unmarshal(partial.Data, &partialResult) != nil || len(partialResult.Skipped) != 1 || len(partialResult.Completed) != 0 {
		t.Fatalf("半表应为未核验的跳过项 %s", partial.Data)
	}
	checkSkipped(partial, partialResult)
	checkMigrationValue(t, autoConn, "SELECT count(*) FROM simple", "1")

	// 覆盖模式（replace）：改坏 simple 数据，重跑 replace，应覆盖恢复为源数据
	migrationExec(t, autoConn, "UPDATE simple SET n = 999")
	replaceOpts := dbx.MigrationOptions{TargetDB: autoDB, Tables: []dbx.MigrationTable{simple}, IfExists: "replace"}
	wantOK(run(planSub, replaceOpts))
	wantOK(run(runSub, replaceOpts))
	checkMigrationValue(t, autoConn, "SELECT sum(n) FROM simple", "17")

	// P0 + P1 导入导出验证：.sql.gz 转储还原 + CSV 高速导入与冲突跳过/覆盖 + PG COPY FROM stdin
	dumpDir := t.TempDir()
	gzFile := dumpDir + "/dump.sql.gz"
	dumpEnv := map[string]string{
		dbx.PasswordEnv(source.ID): s.pass,
		"FERRY_DB_REQ":             migrationJSON(map[string]any{"out": gzFile, "data": true, "tables": []string{"simple"}}),
	}
	wantOK(s.do([]string{"db", "dump", source.ID, srcDB}, dumpEnv, ""))
	restoreDB, restoreConn := mkDB("gz_restore", otherAddr, otherAdmin)
	importEnv := map[string]string{
		dbx.PasswordEnv(dest.ID): s.pass,
		"FERRY_DB_REQ":           migrationJSON(map[string]any{"file": gzFile}),
	}
	wantOK(s.do([]string{"db", "import-sql", dest.ID, restoreDB}, importEnv, ""))
	checkMigrationValue(t, restoreConn, "SELECT sum(n) FROM simple", "17")

	// CSV 高速导入 + 冲突跳过/覆盖
	csvFile := dumpDir + "/rows.csv"
	if err := os.WriteFile(csvFile, []byte("id,n\n1,100\n3,30\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	csvReq := func(conflict string) map[string]string {
		return map[string]string{
			dbx.PasswordEnv(dest.ID): s.pass,
			"FERRY_DB_REQ": migrationJSON(map[string]any{"csv": map[string]any{
				"file": csvFile, "header": true, "table": "simple", "columns": []string{"id", "n"}, "emptyNull": true, "conflict": conflict,
			}}),
		}
	}
	skipped := s.do([]string{"db", "import-csv", dest.ID, restoreDB}, csvReq("skip"), "")
	wantOK(skipped)
	var counts dbx.ImportResult
	if json.Unmarshal(skipped.Data, &counts) != nil || counts.ReadRows != 2 || counts.Rows != 1 || counts.Skipped != 1 {
		t.Fatalf("CSV 计数错误 %s", skipped.Data)
	}
	checkMigrationValue(t, restoreConn, "SELECT n FROM simple WHERE id=1", "7")
	checkMigrationValue(t, restoreConn, "SELECT n FROM simple WHERE id=3", "30")
	replaced := s.do([]string{"db", "import-csv", dest.ID, restoreDB}, csvReq("replace"), "")
	wantOK(replaced)
	var mixed dbx.ImportResult
	if json.Unmarshal(replaced.Data, &mixed) != nil || !mixed.Mixed || mixed.ReadRows != 2 {
		t.Fatalf("覆盖计数错误 %s", replaced.Data)
	}
	checkMigrationValue(t, restoreConn, "SELECT n FROM simple WHERE id=1", "100")
	// 真实驱动的 COPY / LOAD DATA / INSERT IGNORE 回退路径错误通过桌面协议保存后，正文和缓存列表都不能回显单元格；
	// 且在 conflict=skip/replace（含 local_infile=OFF 回退与 batchCommit 跨批次）下也必须严格报错，绝不静默写成 0。
	const marker = "private_csv_review_marker"
	if err := os.WriteFile(csvFile, []byte("id,n\n22,"+marker+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, conflict := range []string{"fail", "skip", "replace"} {
		failedCSV := s.do([]string{"db", "import-csv", dest.ID, restoreDB}, csvReq(conflict), "")
		if failedCSV.OK || !bytes.Contains(failedCSV.ErrorDetail, []byte("csv-write")) || bytes.Contains(failedCSV.ErrorDetail, []byte(marker)) {
			t.Fatalf("CSV conflict=%s 驱动失败未返回安全分类：%s (err=%s)", conflict, failedCSV.ErrorDetail, failedCSV.Error)
		}
		checkMigrationValue(t, restoreConn, "SELECT count(*) FROM simple WHERE id=22", "0")
		recID := "csv-e2e-" + conflict
		record := migrationJSON(map[string]any{"id": recID, "operation": "db import-csv", "status": "failed", "title": "导入 CSV 到 demo", "error": failedCSV.Error, "detail": failedCSV.ErrorDetail, "lines": failedCSV.Logs})
		wantOK(s.do([]string{"task-history", "save"}, map[string]string{"FERRY_TASK_VALUE": record}, ""))
		for _, args := range [][]string{{"task-history", "list"}, {"task-history", "show", recID}} {
			history := s.do(args, nil, "")
			wantOK(history)
			if bytes.Contains(history.Data, []byte(marker)) || !bytes.Contains(history.Data, []byte("CSV 写入失败")) {
				t.Fatalf("CSV conflict=%s 任务历史异常 %s", conflict, history.Data)
			}
		}
	}
	// 混合文件（1 条新有效行 + 1 条重复主键 1062 + 1 条非法整型 1366）在 conflict=skip 下必须整事务回滚，新有效行不得残留。
	mixedCSVFile := dumpDir + "/mixed_skip.csv"
	if err := os.WriteFile(mixedCSVFile, []byte("id,n\n21,210\n1,999\n22,"+marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mixedSkipEnv := map[string]string{
		dbx.PasswordEnv(dest.ID): s.pass,
		"FERRY_DB_REQ": migrationJSON(map[string]any{"csv": map[string]any{
			"file": mixedCSVFile, "header": true, "table": "simple", "columns": []string{"id", "n"}, "emptyNull": true, "conflict": "skip",
		}}),
	}
	mixedFailed := s.do([]string{"db", "import-csv", dest.ID, restoreDB}, mixedSkipEnv, "")
	if mixedFailed.OK || !bytes.Contains(mixedFailed.ErrorDetail, []byte("csv-write")) || bytes.Contains(mixedFailed.ErrorDetail, []byte(marker)) {
		t.Fatalf("混合 valid+duplicate+invalid CSV skip 未按严格模式失败：%s (err=%s)", mixedFailed.ErrorDetail, mixedFailed.Error)
	}
	checkMigrationValue(t, restoreConn, "SELECT count(*) FROM simple WHERE id IN (21, 22)", "0")
	// 跨批次（batchCommit=true）：超过 5000 条合法行后在第 2 批次出现非法整型值，验证 fail/skip/replace 均返回 csv-write 且 committedRows=5000，无静默 0 行写入，且任务历史脱敏。
	migrationExec(t, restoreConn, "CREATE TABLE csv_batch_strict(id int primary key, n int not null)")
	var batchBuf bytes.Buffer
	batchBuf.WriteString("id,n\n")
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&batchBuf, "%d,%d\n", i, i*2)
	}
	fmt.Fprintf(&batchBuf, "999999,%s\n", marker)
	batchCSVFile := dumpDir + "/batch_strict.csv"
	if err := os.WriteFile(batchCSVFile, batchBuf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	for _, conflict := range []string{"fail", "skip", "replace"} {
		migrationExec(t, restoreConn, "DELETE FROM csv_batch_strict")
		batchEnv := map[string]string{
			dbx.PasswordEnv(dest.ID): s.pass,
			"FERRY_DB_REQ": migrationJSON(map[string]any{"csv": map[string]any{
				"file": batchCSVFile, "header": true, "table": "csv_batch_strict", "columns": []string{"id", "n"},
				"emptyNull": true, "conflict": conflict, "batchCommit": true,
			}}),
		}
		batchFailed := s.do([]string{"db", "import-csv", dest.ID, restoreDB}, batchEnv, "")
		if batchFailed.OK || !bytes.Contains(batchFailed.ErrorDetail, []byte("csv-write")) || bytes.Contains(batchFailed.ErrorDetail, []byte(marker)) {
			t.Fatalf("CSV batchCommit conflict=%s 失败明细异常：%s (err=%s)", conflict, batchFailed.ErrorDetail, batchFailed.Error)
		}
		var bDetail struct {
			Kind          string `json:"kind"`
			CommittedRows int64  `json:"committedRows"`
		}
		if err := json.Unmarshal(batchFailed.ErrorDetail, &bDetail); err != nil || bDetail.Kind != "csv-write" || bDetail.CommittedRows != 5000 {
			t.Fatalf("CSV batchCommit conflict=%s committedRows 应为 5000：%+v (%v)", conflict, bDetail, err)
		}
		checkMigrationValue(t, restoreConn, "SELECT count(*) FROM csv_batch_strict WHERE id=999999", "0")
		checkMigrationValue(t, restoreConn, "SELECT count(*) FROM csv_batch_strict", "5000")
		recID := "csv-e2e-batch-" + conflict
		rec := migrationJSON(map[string]any{"id": recID, "operation": "db import-csv", "status": "failed", "title": "导入 CSV 到 csv_batch_strict", "error": batchFailed.Error, "detail": batchFailed.ErrorDetail, "lines": batchFailed.Logs})
		wantOK(s.do([]string{"task-history", "save"}, map[string]string{"FERRY_TASK_VALUE": rec}, ""))
		hist := s.do([]string{"task-history", "show", recID}, nil, "")
		wantOK(hist)
		if bytes.Contains(hist.Data, []byte(marker)) || !bytes.Contains(hist.Data, []byte(`"committedRows":5000`)) {
			t.Fatalf("CSV batchCommit 任务历史未脱敏或丢 committedRows：%s", hist.Data)
		}
	}
	// local_infile=OFF（fallback）连接下的 skip/replace 严格失败验证（由 test/e2e/database-migration.sh 注入 FERRY_MIGRATION_MYSQL_FALLBACK）。
	if fbAddr := os.Getenv("FERRY_MIGRATION_MYSQL_FALLBACK"); kind == dbx.MySQL && fbAddr != "" {
		fbAdmin := migrationTestDB(t, ctx, kind, fbAddr, "root", s.pass, "")
		t.Cleanup(func() { _ = fbAdmin.Close() })
		fbDB, fbConn := mkDB("csv_fb", fbAddr, fbAdmin)
		fbDest := s.save(kind, fbAddr, "fb-dest", "root", false)
		migrationExec(t, fbConn, "CREATE TABLE simple (id int PRIMARY KEY, n int NOT NULL)", "INSERT INTO simple VALUES (1, 7)")
		for _, conflict := range []string{"skip", "replace"} {
			fbEnv := map[string]string{
				dbx.PasswordEnv(fbDest.ID): s.pass,
				"FERRY_DB_REQ": migrationJSON(map[string]any{"csv": map[string]any{
					"file": csvFile, "header": true, "table": "simple", "columns": []string{"id", "n"}, "emptyNull": true, "conflict": conflict,
				}}),
			}
			fbFailed := s.do([]string{"db", "import-csv", fbDest.ID, fbDB}, fbEnv, "")
			if fbFailed.OK || !bytes.Contains(fbFailed.ErrorDetail, []byte("csv-write")) || bytes.Contains(fbFailed.ErrorDetail, []byte(marker)) {
				t.Fatalf("MySQL fallback conflict=%s 失败明细异常：%s (err=%s)", conflict, fbFailed.ErrorDetail, fbFailed.Error)
			}
			checkMigrationValue(t, fbConn, "SELECT count(*) FROM simple WHERE id=22", "0")
		}
		// 多块（>500 行）在 local_infile=OFF 回退路径下，第 2 块出现脏值时整事务必须回滚
		var fbMultiBuf bytes.Buffer
		fbMultiBuf.WriteString("id,n\n")
		for i := 100; i < 610; i++ {
			fmt.Fprintf(&fbMultiBuf, "%d,%d\n", i, i)
		}
		fmt.Fprintf(&fbMultiBuf, "1,999\n700,%s\n", marker)
		fbMultiFile := dumpDir + "/fb_multi.csv"
		if err := os.WriteFile(fbMultiFile, fbMultiBuf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		fbMultiEnv := map[string]string{
			dbx.PasswordEnv(fbDest.ID): s.pass,
			"FERRY_DB_REQ": migrationJSON(map[string]any{"csv": map[string]any{
				"file": fbMultiFile, "header": true, "table": "simple", "columns": []string{"id", "n"}, "emptyNull": true, "conflict": "skip",
			}}),
		}
		fbMultiFailed := s.do([]string{"db", "import-csv", fbDest.ID, fbDB}, fbMultiEnv, "")
		if fbMultiFailed.OK || !bytes.Contains(fbMultiFailed.ErrorDetail, []byte("csv-write")) || bytes.Contains(fbMultiFailed.ErrorDetail, []byte(marker)) {
			t.Fatalf("MySQL fallback 多块 skip 失败明细异常：%s (err=%s)", fbMultiFailed.ErrorDetail, fbMultiFailed.Error)
		}
		checkMigrationValue(t, fbConn, "SELECT count(*) FROM simple", "1")
	}
	migrationExec(t, restoreConn, "CREATE TABLE review_cells(id int primary key, label text)")
	if err := os.WriteFile(csvFile, []byte("id,label\n1,\n2,\\N\n3,\\\\N\n"), 0600); err != nil {
		t.Fatal(err)
	}
	nullEnv := map[string]string{dbx.PasswordEnv(dest.ID): s.pass, "FERRY_DB_REQ": migrationJSON(map[string]any{"csv": map[string]any{
		"file": csvFile, "header": true, "table": "review_cells", "columns": []string{"id", "label"}, "nullMarker": true,
	}})}
	wantOK(s.do([]string{"db", "import-csv", dest.ID, restoreDB}, nullEnv, ""))
	checkMigrationValue(t, restoreConn, "SELECT count(*) FROM review_cells WHERE id=1 AND label=''", "1")
	checkMigrationValue(t, restoreConn, "SELECT count(*) FROM review_cells WHERE id=2 AND label IS NULL", "1")
	checkMigrationValue(t, restoreConn, "SELECT label FROM review_cells WHERE id=3", `\N`)
	partialSQL := dumpDir + "/partial.sql"
	if err := os.WriteFile(partialSQL, []byte("INSERT INTO review_cells VALUES(4,'ok');\nSELECT * FROM private_review_marker;\nINSERT INTO review_cells VALUES(5,'ok');\n"), 0600); err != nil {
		t.Fatal(err)
	}
	importEnv["FERRY_DB_REQ"] = migrationJSON(map[string]any{"file": partialSQL, "continue": true})
	partialWire := s.do([]string{"db", "import-sql", dest.ID, restoreDB}, importEnv, "")
	wantError(partialWire, "部分失败")
	if strings.Contains(strings.Join(partialWire.Logs, " "), "private_review_marker") || !strings.Contains(string(partialWire.ErrorDetail), "sql-import-partial") {
		t.Fatal("SQL 错误泄露正文或缺少结构化失败状态")
	}
	checkMigrationValue(t, restoreConn, "SELECT count(*) FROM review_cells", "5")

	if kind == dbx.Postgres {
		// PG COPY ... FROM stdin 导入
		copyFile := dumpDir + "/pg_copy.sql"
		copySQL := "CREATE TABLE copy_e2e (id int PRIMARY KEY, label text);\nCOPY copy_e2e (id, label) FROM stdin;\n1\tO'Brien\n2\t中文\n\\.\n"
		if err := os.WriteFile(copyFile, []byte(copySQL), 0o644); err != nil {
			t.Fatal(err)
		}
		wantOK(s.do([]string{"db", "import-sql", dest.ID, restoreDB}, map[string]string{
			dbx.PasswordEnv(dest.ID): s.pass,
			"FERRY_DB_REQ":           migrationJSON(map[string]any{"file": copyFile}),
		}, ""))
		checkMigrationValue(t, restoreConn, "SELECT label FROM copy_e2e WHERE id=1", "O'Brien")
		checkMigrationValue(t, restoreConn, "SELECT label FROM copy_e2e WHERE id=2", "中文")
		for _, keepGoing := range []bool{false, true} {
			if err := os.WriteFile(copyFile, []byte("INSERT INTO copy_e2e VALUES (99, 'must_not_run');\nCOPY copy_e2e FROM stdin;\n3\tprivate_copy_marker\n"), 0600); err != nil {
				t.Fatal(err)
			}
			importEnv["FERRY_DB_REQ"] = migrationJSON(map[string]any{"file": copyFile, "continue": keepGoing})
			failed := s.do([]string{"db", "import-sql", dest.ID, restoreDB}, importEnv, "")
			wantError(failed, `COPY 数据缺少结束标记 \.`)
			var detail struct {
				Kind, Phase, StopReason                    string
				LastSuccessfulStatement, Attempted, Failed int
			}
			leaked := strings.Join(failed.Logs, " ") + failed.Error + string(failed.ErrorDetail)
			if json.Unmarshal(failed.ErrorDetail, &detail) != nil || detail.Kind != "sql-import-stopped" || detail.Phase != "SQL 预检" || detail.StopReason != "copy-end" || detail.LastSuccessfulStatement != 0 || detail.Attempted != 0 || detail.Failed != 0 || strings.Contains(leaked, "private_copy_marker") || strings.Contains(leaked, "must_not_run") {
				t.Fatalf("COPY 预检中止状态错误或泄露数据：err=%s detail=%s", failed.Error, failed.ErrorDetail)
			}
			checkMigrationValue(t, restoreConn, "SELECT count(*) FROM copy_e2e", "2")
		}

		// #16 真实 PG 序列推进 E2E：覆盖 serial、GENERATED BY DEFAULT AS IDENTITY、独立/共享 sequence、
		// 跳过表+新表混合、并发复制（Concurrency: 2）及失败回滚，每次迁移后直接 INSERT ... RETURNING id 不出现 23505。
		seqSrcDB, seqSrcConn := mkDB("seq_src", addr, admin)
		migrationExec(t, seqSrcConn,
			"CREATE TABLE seq_serial (id serial PRIMARY KEY, name text NOT NULL)",
			"INSERT INTO seq_serial(name) VALUES ('a'), ('b'), ('c')",
			"CREATE TABLE seq_ident (id int GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, name text NOT NULL)",
			"INSERT INTO seq_ident(name) VALUES ('x'), ('y'), ('z')",
			"CREATE SEQUENCE shared_seq START 10",
			"CREATE TABLE seq_shared (id int DEFAULT nextval('shared_seq') PRIMARY KEY, name text NOT NULL)",
			"INSERT INTO seq_shared(name) VALUES ('s1'), ('s2'), ('s3')",
			"CREATE TABLE seq_existing (id serial PRIMARY KEY, name text NOT NULL)",
			"INSERT INTO seq_existing(name) VALUES ('e1'), ('e2'), ('e3')",
		)
		runSeq := func(o dbx.MigrationOptions) migrationWireResult {
			return s.migrate(runSub, source, dest, seqSrcDB, o, "")
		}
		// 1) 指定单表 serial
		seqT1DB, seqT1Conn := mkDB("seq_t1", otherAddr, otherAdmin)
		wantOK(runSeq(dbx.MigrationOptions{TargetDB: seqT1DB, Tables: []dbx.MigrationTable{{Schema: "public", Name: "seq_serial"}}}))
		checkMigrationValue(t, seqT1Conn, "INSERT INTO seq_serial(name) VALUES ('next') RETURNING id", "4")
		// 2) 指定单表 GENERATED BY DEFAULT AS IDENTITY
		seqT2DB, seqT2Conn := mkDB("seq_t2", otherAddr, otherAdmin)
		wantOK(runSeq(dbx.MigrationOptions{TargetDB: seqT2DB, Tables: []dbx.MigrationTable{{Schema: "public", Name: "seq_ident"}}}))
		checkMigrationValue(t, seqT2Conn, "INSERT INTO seq_ident(name) VALUES ('next') RETURNING id", "4")
		// 3) 整库 skip + 混合已有非空表 + 并发复制（Concurrency: 2）+ 独立/共享序列
		seqMixDB, seqMixConn := mkDB("seq_mix", otherAddr, otherAdmin)
		migrationExec(t, seqMixConn,
			"CREATE TABLE seq_existing (id serial PRIMARY KEY, name text NOT NULL)",
			"INSERT INTO seq_existing(name) VALUES ('target-only')",
		)
		mixRes := runSeq(dbx.MigrationOptions{TargetDB: seqMixDB, Whole: true, IfExists: "skip", Concurrency: 2})
		wantOK(mixRes)
		var mixOut dbx.MigrationResult
		if err := json.Unmarshal(mixRes.Data, &mixOut); err != nil || len(mixOut.Skipped) != 1 || mixOut.Skipped[0].Name != "seq_existing" {
			t.Fatalf("混合跳过结果异常：%s (%v)", mixRes.Data, err)
		}
		checkMigrationValue(t, seqMixConn, "INSERT INTO seq_serial(name) VALUES ('next') RETURNING id", "4")
		checkMigrationValue(t, seqMixConn, "INSERT INTO seq_ident(name) VALUES ('next') RETURNING id", "4")
		checkMigrationValue(t, seqMixConn, "INSERT INTO seq_shared(name) VALUES ('next') RETURNING id", "13")
		checkMigrationValue(t, seqMixConn, "SELECT count(*) FROM seq_existing", "1")
		// 被跳过表的序列不得被误推进（目标表原有 1 行，下一 id 必须仍为 2）
		checkMigrationValue(t, seqMixConn, "INSERT INTO seq_existing(name) VALUES ('target-next') RETURNING id", "2")
		// 4) 再次整库 skip（表均已存在），不得重置已推进的序列
		wantOK(runSeq(dbx.MigrationOptions{TargetDB: seqMixDB, Whole: true, IfExists: "skip"}))
		checkMigrationValue(t, seqMixConn, "INSERT INTO seq_serial(name) VALUES ('next2') RETURNING id", "5")
		checkMigrationValue(t, seqMixConn, "INSERT INTO seq_ident(name) VALUES ('next2') RETURNING id", "5")
		checkMigrationValue(t, seqMixConn, "INSERT INTO seq_shared(name) VALUES ('next2') RETURNING id", "14")
		// 4b) 已有表 DataOnly 与 IfExists=replace（覆盖清空重导）后序列必须同步推进（覆盖 RESTART WITH / setval 路径）
		seqPreDB, seqPreConn := mkDB("seq_pre", otherAddr, otherAdmin)
		migrationExec(t, seqPreConn,
			"CREATE TABLE seq_serial (id serial PRIMARY KEY, name text NOT NULL)",
			"CREATE TABLE seq_ident (id int GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, name text NOT NULL)",
		)
		wantOK(runSeq(dbx.MigrationOptions{TargetDB: seqPreDB, DataOnly: true, Tables: []dbx.MigrationTable{{Schema: "public", Name: "seq_serial"}, {Schema: "public", Name: "seq_ident"}}}))
		checkMigrationValue(t, seqPreConn, "INSERT INTO seq_serial(name) VALUES ('after-dataonly') RETURNING id", "4")
		checkMigrationValue(t, seqPreConn, "INSERT INTO seq_ident(name) VALUES ('after-dataonly') RETURNING id", "4")
		wantOK(runSeq(dbx.MigrationOptions{TargetDB: seqPreDB, IfExists: "replace", Tables: []dbx.MigrationTable{{Schema: "public", Name: "seq_serial"}, {Schema: "public", Name: "seq_ident"}}}))
		checkMigrationValue(t, seqPreConn, "INSERT INTO seq_serial(name) VALUES ('after-replace') RETURNING id", "4")
		checkMigrationValue(t, seqPreConn, "INSERT INTO seq_ident(name) VALUES ('after-replace') RETURNING id", "4")
		// 5) 事务中途失败回滚：预建空表 seq_serial（序列在 1）与带 CHECK 约束的 seq_ident，COPY 第 1 张表成功后第 2 张表因约束失败回滚，
		// 必须验证：第 1 张表数据为 0，且其序列未被提前推进（首次 INSERT RETURNING id 仍为 1）。
		seqFailDB, seqFailConn := mkDB("seq_fail", otherAddr, otherAdmin)
		migrationExec(t, seqFailConn,
			"CREATE TABLE seq_serial (id serial PRIMARY KEY, name text NOT NULL)",
			"CREATE TABLE seq_ident (id int GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, name text NOT NULL CHECK (name <> 'z'))",
		)
		failSeqRes := runSeq(dbx.MigrationOptions{TargetDB: seqFailDB, DataOnly: true, Tables: []dbx.MigrationTable{{Schema: "public", Name: "seq_serial"}, {Schema: "public", Name: "seq_ident"}}})
		if failSeqRes.OK {
			t.Fatal("CHECK 约束冲突时事务必须失败回滚")
		}
		checkMigrationValue(t, seqFailConn, "SELECT count(*) FROM seq_serial", "0")
		checkMigrationValue(t, seqFailConn, "INSERT INTO seq_serial(name) VALUES ('after-rollback') RETURNING id", "1")
	}
}

func throttleMigrationTarget(t *testing.T, ctx context.Context, destination string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(ctx)
	t.Cleanup(func() { stop(); _ = l.Close() })
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer client.Close()
				server, err := (&net.Dialer{}).DialContext(ctx, "tcp", destination)
				if err != nil {
					return
				}
				defer server.Close()
				stopRelay := context.AfterFunc(ctx, func() { _ = client.Close(); _ = server.Close() })
				defer stopRelay()
				go func() {
					_, _ = io.Copy(client, server)
					_ = client.Close()
				}()
				_, _ = io.Copy(migrationThrottle{server}, struct{ io.Reader }{client})
			}()
		}
	}()
	return l.Addr().String()
}

type migrationThrottle struct{ io.Writer }

func (w migrationThrottle) Write(p []byte) (int, error) {
	time.Sleep(time.Duration(len(p)) * time.Second / (1 << 20))
	return w.Writer.Write(p)
}

func migrationTestDB(t *testing.T, ctx context.Context, kind, addr, user, password, name string) *sql.DB {
	t.Helper()
	var driver, dsn string
	if kind == dbx.Postgres {
		driver = "pgx"
		dsn = (&url.URL{Scheme: "postgres", Host: addr, User: url.UserPassword(user, password), Path: name, RawQuery: "sslmode=disable"}).String()
	} else {
		driver = "mysql"
		c := mysql.NewConfig()
		c.Net, c.Addr, c.User, c.Passwd, c.DBName = "tcp", addr, user, password, name
		dsn = c.FormatDSN()
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	return db
}

func migrationExec(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, q := range statements {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s：%v", q, err)
		}
	}
}

func checkMigrationValue(t *testing.T, db *sql.DB, q, value string) {
	t.Helper()
	var got string
	if err := db.QueryRow(q).Scan(&got); err != nil || got != value {
		t.Fatalf("%s = %q，应为 %q：%v", q, got, value, err)
	}
}

func lockMigrationFixture(t *testing.T, ctx context.Context, db *sql.DB, kind string) (*sql.Conn, string, string) {
	t.Helper()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	lock, unlock, step := "LOCK TABLES simple READ", "UNLOCK TABLES", "复制 simple"
	if kind == dbx.Postgres {
		if _, err := c.ExecContext(ctx, "BEGIN"); err != nil {
			t.Fatal(err)
		}
		lock, unlock, step = "LOCK TABLE simple IN SHARE MODE", "ROLLBACK", "复制 public.simple"
	}
	if _, err := c.ExecContext(ctx, lock); err != nil {
		t.Fatal(err)
	}
	return c, unlock, step
}

func seedMigrationSource(t *testing.T, kind, dbName string, db *sql.DB) {
	t.Helper()
	migrationExec(t, db, "CREATE TABLE simple (id int PRIMARY KEY, n int NOT NULL)", "INSERT INTO simple VALUES (1, 7),(2,10)",
		"CREATE TABLE event_log (id int NOT NULL)", "CREATE TABLE stream (id int PRIMARY KEY, payload text NOT NULL)")
	if kind == dbx.Postgres {
		migrationExec(t, db, "CREATE SCHEMA rare", "CREATE TYPE rare.status AS ENUM ('待处理','结束')",
			"CREATE TABLE parent (id int GENERATED ALWAYS AS IDENTITY (START WITH 10 INCREMENT BY 2) PRIMARY KEY, name text UNIQUE, raw bytea, state rare.status, calc int GENERATED ALWAYS AS (id*2) STORED)",
			"CREATE TABLE a_child (id int PRIMARY KEY, parent_id int REFERENCES parent(id), note text)",
			"CREATE INDEX child_note ON a_child ((lower(note)))",
			"INSERT INTO parent(name,raw,state) VALUES (E'中文\\t\\n\\\\N', decode('00ff5c0a','hex'), '待处理'), ('', NULL, '结束')",
			"INSERT INTO a_child VALUES (1,10,NULL),(2,12,'')",
			"INSERT INTO stream SELECT i, repeat('a', 8000) FROM generate_series(1,1000) i",
			"CREATE FUNCTION twice(n int) RETURNS int LANGUAGE SQL AS $$ SELECT n*2 $$",
			"CREATE PROCEDURE log_value(n int) LANGUAGE SQL AS $$ INSERT INTO event_log VALUES(n) $$",
			"CREATE FUNCTION on_child() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO event_log VALUES(NEW.id); RETURN NEW; END $$",
			"CREATE TRIGGER child_log AFTER INSERT ON a_child FOR EACH ROW EXECUTE FUNCTION on_child()",
			"CREATE VIEW rare.child_view AS SELECT id, note FROM public.a_child")
		return
	}
	migrationExec(t, db, "CREATE TABLE parent (id int AUTO_INCREMENT PRIMARY KEY, name varchar(80) UNIQUE, raw blob, flags bit(8), state enum('待处理','结束'), amount decimal(35,10), calc int GENERATED ALWAYS AS (length(name)) STORED)",
		"CREATE TABLE a_child (id int PRIMARY KEY, parent_id int, note varchar(80), CONSTRAINT parent_fk FOREIGN KEY (parent_id) REFERENCES parent(id))",
		"CREATE INDEX child_note ON a_child(note)",
		"INSERT INTO parent(name,raw,flags,state,amount) VALUES (CONCAT('中文', CHAR(9,10,92), 'N'), 0x00ff5c0a, b'11111111', '待处理', 123456789012345678901.0123456789), ('', NULL, NULL, '结束', NULL)",
		"ALTER TABLE parent AUTO_INCREMENT=20",
		"INSERT INTO a_child VALUES (1,1,NULL),(2,2,'')",
		"INSERT INTO stream SELECT a.n+10*b.n+100*c.n, REPEAT('a', 8000) FROM (SELECT 0 n UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9) a CROSS JOIN (SELECT 0 n UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9) b CROSS JOIN (SELECT 0 n UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9) c",
		"CREATE FUNCTION twice(n int) RETURNS int DETERMINISTIC NO SQL RETURN n*2",
		"CREATE PROCEDURE log_value(n int) INSERT INTO "+dbName+".event_log VALUES(n)",
		"CREATE TRIGGER child_log AFTER INSERT ON a_child FOR EACH ROW INSERT INTO event_log VALUES(NEW.id)",
		"CREATE VIEW child_view AS SELECT id, note FROM "+dbName+".a_child",
		"CREATE VIEW alias_view AS SELECT "+dbName+".id FROM a_child AS "+dbName)
}

func checkMigrationFixture(t *testing.T, kind string, db *sql.DB) {
	t.Helper()
	checkMigrationValue(t, db, "SELECT count(*) FROM stream", "1000")
	checkMigrationValue(t, db, "SELECT sum(length(payload)) FROM stream", "8000000")
	checkMigrationValue(t, db, "SELECT twice(21)", "42")
	checkMigrationValue(t, db, "SELECT count(*) FROM event_log", "0")
	view, raw, newID := "child_view", "SELECT HEX(raw) FROM parent WHERE id=1", "20"
	parentID := 1
	generated := "10"
	if kind == dbx.Postgres {
		view, raw, newID = "rare.child_view", "SELECT upper(encode(raw,'hex')) FROM parent WHERE id=10", "14"
		parentID = 10
		generated = "20"
	} else {
		checkMigrationValue(t, db, "SELECT CAST(flags AS UNSIGNED) FROM parent WHERE id=1", "255")
		checkMigrationValue(t, db, "SELECT amount FROM parent WHERE id=1", "123456789012345678901.0123456789")
		checkMigrationValue(t, db, "SELECT sum(id) FROM alias_view", "3")
	}
	checkMigrationValue(t, db, raw, "00FF5C0A")
	checkMigrationValue(t, db, fmt.Sprintf("SELECT name FROM parent WHERE id=%d", parentID), "中文\t\n\\N")
	checkMigrationValue(t, db, fmt.Sprintf("SELECT calc FROM parent WHERE id=%d", parentID), generated)
	checkMigrationValue(t, db, "SELECT count(*) FROM "+view+" WHERE note IS NULL", "1")
	checkMigrationValue(t, db, "SELECT count(*) FROM "+view+" WHERE note=''", "1")
	if kind == dbx.Postgres {
		checkMigrationValue(t, db, "SELECT count(*) FROM pg_indexes WHERE indexname='child_note'", "1")
	} else {
		checkMigrationValue(t, db, "SELECT count(*) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA=database() AND INDEX_NAME='child_note'", "1")
	}
	migrationExec(t, db, "INSERT INTO parent (name) VALUES ('new')", fmt.Sprintf("INSERT INTO a_child VALUES (9,%d,'new')", parentID), "CALL log_value(42)")
	checkMigrationValue(t, db, "SELECT id FROM parent WHERE name='new'", newID)
	checkMigrationValue(t, db, "SELECT sum(id) FROM event_log", "51")
	if _, err := db.Exec("INSERT INTO a_child VALUES (8,900,'invalid')"); err == nil || err == io.EOF {
		t.Fatalf("外键没有恢复：%v", err)
	}
}
