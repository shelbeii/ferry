package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/s3c"
)

// makeMinimalValidSQLiteDB 构造一个符合 SQLite 3 格式规范的最小 4096 字节单页数据库，用于无外部依赖的测试。
func makeMinimalValidSQLiteDB(tag string) []byte {
	const pageSize = 4096
	buf := make([]byte, pageSize)
	copy(buf[0:16], sqliteMagic)
	binary.BigEndian.PutUint16(buf[16:18], pageSize)
	buf[18] = 1 // write version
	buf[19] = 1 // read version
	buf[21] = 64
	buf[22] = 32
	buf[23] = 32
	binary.BigEndian.PutUint32(buf[28:32], 1) // 1 page
	binary.BigEndian.PutUint32(buf[44:48], 4) // schema format 4
	binary.BigEndian.PutUint32(buf[56:60], 1) // UTF-8
	// Page 1 B-tree leaf table header at offset 100
	buf[100] = 0x0d
	// 空页 cell content area 起点设为 pageSize (0 表示 65536，这里设为 4096)
	binary.BigEndian.PutUint16(buf[105:107], pageSize)
	if len(tag) > 0 && 200+len(tag) < pageSize {
		copy(buf[200:], tag)
	}
	return buf
}

// F20: 跨时区部署与交错构建下，listReleases / previousGood / pruneReleases 必须以 DeployedAt 排序，不因客户端本地时钟 ID 前缀倒挂。
func TestCrossTimezoneAndStaggeredReleaseOrderingRollbackAndPrune(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: t.TempDir()}}
	app := "api"

	writeRelease := func(id string, deployedAt time.Time) {
		vdir := filepath.Join(a.versionsDir(app), id)
		mdir := a.verMetaDir(app, id)
		if err := os.MkdirAll(vdir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(mdir, 0o755); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(proto.ReleaseMeta{ID: id, App: app, DeployedAt: deployedAt})
		if err := os.WriteFile(filepath.Join(mdir, "release.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// v1: UTC+8 开发机先部署（ID 看起来更大：20261224-180000，但实际 UTC 为 10:00:00Z）
	// v2: UTC CI 后部署（ID 看起来更小：20261224-100500，但实际 UTC 为 10:05:00Z）
	// v3: UTC CI 最新部署（ID 看起来仍小于 v1：20261224-101000，实际 UTC 为 10:10:00Z）
	v1 := "20261224-180000-001aaaa"
	v2 := "20261224-100500-001bbbb"
	v3 := "20261224-101000-001cccc"
	t1 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 24, 10, 10, 0, 0, time.UTC)

	writeRelease(v1, t1)
	writeRelease(v2, t2)
	writeRelease(v3, t3)
	if err := a.writeRunning(app, v3); err != nil {
		t.Fatal(err)
	}

	got := a.listReleases(app)
	want := []string{v3, v2, v1}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("跨时区版本排序错误：got=%v want=%v", got, want)
	}
	if prev := a.previousGood(app, v3); prev != v2 {
		t.Fatalf("默认回滚目标应为真实上一个版本 %s，实际 %s", v2, prev)
	}

	// KeepReleases=2 时应保留最新两版 (v3, v2)，清理最旧的 v1（而非误删 v2）
	a.pruneReleases(&proto.AppSpec{Name: app, KeepReleases: 2}, v2)
	after := a.listReleases(app)
	if len(after) != 2 || after[0] != v3 || after[1] != v2 {
		t.Fatalf("pruneReleases 应清理最旧版本 %s 并保留 [%s %s]，实际：%v", v1, v3, v2, after)
	}
}

// F10: writePathsTar 遇到文件在读取期间被截断或增长时必须报错，绝不得静默 NUL 填充。
func TestWritePathsTarFailsOnConcurrentTruncateOrGrow(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "live.dat")
	if err := os.WriteFile(p, bytes.Repeat([]byte("X"), 512<<10), 0o644); err != nil {
		t.Fatal(err)
	}

	// 自定义 Writer：在写入 tar 数据块中途把源文件截断
	truncated := false
	w := &hookWriter{
		onWrite: func(total int) {
			if !truncated && total >= 64<<10 {
				truncated = true
				_ = os.Truncate(p, 16<<10)
			}
		},
	}
	err := writePathsTar(w, []string{dir})
	if !truncated {
		t.Fatal("测试钩子未触发截断")
	}
	if err == nil || !strings.Contains(err.Error(), "截断") {
		t.Fatalf("源文件截断时 writePathsTar 必须报错而非 NUL 填充，实际：%v", err)
	}

	// 增长场景
	if err := os.WriteFile(p, bytes.Repeat([]byte("Y"), 512<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	grown := false
	w2 := &hookWriter{
		onWrite: func(total int) {
			if !grown && total >= 64<<10 {
				grown = true
				if f, oerr := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o644); oerr == nil {
					_, _ = f.Write(bytes.Repeat([]byte("Z"), 64<<10))
					_ = f.Close()
				}
			}
		},
	}
	err2 := writePathsTar(w2, []string{dir})
	if !grown {
		t.Fatal("测试钩子未触发增长")
	}
	if err2 == nil || !strings.Contains(err2.Error(), "增长") {
		t.Fatalf("源文件增长时 writePathsTar 必须报错，实际：%v", err2)
	}
}

type hookWriter struct {
	total   int
	onWrite func(total int)
}

func (h *hookWriter) Write(p []byte) (int, error) {
	h.total += len(p)
	if h.onWrite != nil {
		h.onWrite(h.total)
	}
	return len(p), nil
}

// F11: SQLite 备份与恢复必须拒绝截断/损坏文件以及无 sqlite3 时的非空 WAL。
func TestSQLiteBackupAndRestoreValidation(t *testing.T) {
	t.Run("backup rejects 17-byte truncated sqlite file", func(t *testing.T) {
		f, a := backupAgent(t)
		dbPath := filepath.Join(t.TempDir(), "broken.db")
		if err := os.WriteFile(dbPath, []byte("SQLite format 3\x00X"), 0o644); err != nil {
			t.Fatal(err)
		}
		it := proto.BackupItem{Name: "appdb", Kind: "sqlite", SQLitePath: dbPath, Keep: 3}
		r := a.runBackup(f.root, it, "手动", "", "")
		if r.OK {
			t.Fatalf("17 字节残损 SQLite 文件不应备份成功：%+v", r)
		}
	})

	t.Run("backup rejects non-empty WAL without sqlite3 CLI", func(t *testing.T) {
		f, a := backupAgent(t)
		dbPath := filepath.Join(t.TempDir(), "wal.db")
		if err := os.WriteFile(dbPath, makeMinimalValidSQLiteDB("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dbPath+"-wal", []byte("uncheckpointed-wal-frames"), 0o644); err != nil {
			t.Fatal(err)
		}
		it := proto.BackupItem{Name: "appdb", Kind: "sqlite", SQLitePath: dbPath, Keep: 3}
		r := a.runBackup(f.root, it, "手动", "", "")
		if r.OK || !strings.Contains(r.Error, "WAL") {
			t.Fatalf("无 sqlite3 且存在非空 -wal 时应报错拒绝裸拷：%+v", r)
		}
	})

	t.Run("checkRestoreSource rejects 17-byte or corrupt-page1 sqlite archive", func(t *testing.T) {
		f, a := backupAgent(t)
		dbPath := filepath.Join(t.TempDir(), "prod.db")
		good := makeMinimalValidSQLiteDB("good")
		if err := os.WriteFile(dbPath, good, 0o644); err != nil {
			t.Fatal(err)
		}
		it := proto.BackupItem{Name: "appdb", Kind: "sqlite", SQLitePath: dbPath, Keep: 3}

		cases := []struct {
			name string
			data []byte
		}{
			{"17-byte stub", []byte("SQLite format 3\x00X")},
			{"non-multiple page size", append(makeMinimalValidSQLiteDB("x"), 0x01, 0x02)},
			{"corrupt page1 btree type", func() []byte {
				b := makeMinimalValidSQLiteDB("bad-root")
				b[100] = 0xff
				return b
			}()},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gzBuf bytes.Buffer
				gz := gzip.NewWriter(&gzBuf)
				_, _ = gz.Write(tc.data)
				_ = gz.Close()

				dir := backupItemDir(f.root, it.Name)
				_ = os.MkdirAll(dir, 0o700)
				fileName := "appdb-20261224-120000.db.gz"
				full := filepath.Join(dir, fileName)
				if err := os.WriteFile(full, gzBuf.Bytes(), 0o600); err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256(gzBuf.Bytes())
				_ = writeBackupMeta(full, backupFileMeta{
					Item: it.Name, File: fileName, Kind: "sqlite",
					SHA256: hex.EncodeToString(sum[:]), Size: int64(gzBuf.Len()),
				})
				fp, err := os.Open(full)
				if err != nil {
					t.Fatal(err)
				}
				defer fp.Close()
				var digest string
				if err := a.checkRestoreSource(fp, it, &digest); err == nil {
					t.Fatalf("受损 SQLite 归档 %s 不应通过 checkRestoreSource", tc.name)
				}
			})
		}
	})
}

// F12: 夏令时回拨下本地与远端备份轮换必须保留真正最新的备份，绝不删除刚上传的对象。
func TestBackupPruneLocalAndRemoteDSTFallbackPreservesNewest(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("无 Europe/Berlin 时区数据：%v", err)
	}
	// 2026-10-25 02:30 +02:00 (较早 UTC) 与 2026-10-25 02:10 +01:00 (晚 40 分钟，但本地时钟字符串更小！)
	tOlder := time.Date(2026, 10, 25, 2, 30, 0, 0, loc)                // 注意 Go time.Date 可能取第二次，直接从 UTC 构造两次精确时刻
	utcOlder := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC).In(loc) // 02:30:00 +02:00
	utcNewer := time.Date(2026, 10, 25, 1, 10, 0, 0, time.UTC).In(loc) // 02:10:00 +01:00（本地钟面更小，但绝对时间晚 40 分钟）
	_ = tOlder
	if !(utcOlder.Format("20060102-150405") > utcNewer.Format("20060102-150405")) {
		t.Fatalf("前置条件：本地钟面应发生回拨：%s vs %s", utcOlder.Format("20060102-150405"), utcNewer.Format("20060102-150405"))
	}

	// 1. 本地轮换
	f, a := backupAgent(t)
	it := proto.BackupItem{Name: "db", Kind: "command", Command: "dump", Keep: 1}
	f.pipeOut = map[string]string{"dump": "v1"}
	f.now = utcOlder
	r1 := a.runBackup(f.root, it, "定时", "", "")
	if !r1.OK {
		t.Fatal(r1.Error)
	}
	f.pipeOut = map[string]string{"dump": "v2"}
	f.now = utcNewer
	r2 := a.runBackup(f.root, it, "定时", "", "")
	if !r2.OK {
		t.Fatal(r2.Error)
	}
	files := listBackupFiles(f.root, it.Name)
	if len(files) != 1 || files[0].Name != r2.File {
		t.Fatalf("本地夏令时回拨轮换应保留更新的 %s，实际保留：%+v", r2.File, files)
	}

	// 2. 远端轮换（S3 mock）
	objs := map[string][]byte{
		"demo/db/" + r1.File: []byte("older"),
		"demo/db/" + r2.File: []byte("newer"),
	}
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult>`)
			for k, v := range objs {
				b.WriteString(`<Contents><Key>` + k + `</Key><Size>` + string(rune('0'+len(v))) + `</Size><LastModified>2026-10-25T01:10:00Z</LastModified></Contents>`)
			}
			b.WriteString(`</ListBucketResult>`)
			w.Write([]byte(b.String()))
		case http.MethodDelete:
			key := strings.TrimPrefix(r.URL.Path, "/bkt/")
			delete(objs, key)
			deleted = append(deleted, key)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	client, err := s3c.New(srv.URL, "bkt", "us-east-1", "ak", "sk", true)
	if err != nil {
		t.Fatal(err)
	}
	upIt := proto.BackupItem{
		Name:   "db",
		Kind:   "command",
		Upload: &proto.BackupUpload{Prefix: "demo/", Keep: 1},
	}
	if err := pruneRemote(context.Background(), client, upIt, "demo/db/"+r2.File); err != nil {
		t.Fatal(err)
	}
	if _, ok := objs["demo/db/"+r2.File]; !ok {
		t.Fatalf("远端夏令时回拨轮换误删了最新备份 %s（deleted=%v）", r2.File, deleted)
	}
	if _, ok := objs["demo/db/"+r1.File]; ok {
		t.Fatalf("远端轮换应删除较旧备份 %s", r1.File)
	}
}

// F22: 备份目录不可读或非目录时，backupVerify 必须返回 CodeFailed，不能静默返回 CodeOK。
func TestBackupVerifyFailsWhenBackupDirInvalidOrUnreadable(t *testing.T) {
	t.Run("item backup path is a regular file not directory", func(t *testing.T) {
		f, a := backupAgent(t)
		if err := os.MkdirAll(backupDir(f.root), 0o700); err != nil {
			t.Fatal(err)
		}
		// 用普通文件冒充条目备份目录
		if err := os.WriteFile(backupItemDir(f.root, "db"), []byte("not-a-dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		a.req.Backup = &proto.BackupSpec{Action: "verify", Project: "test", Target: "test", Name: "db"}
		if rc := a.backup(); rc != proto.CodeFailed {
			t.Fatalf("备份目录异常时 backupVerify 必须返回 CodeFailed，实际 rc=%d msg=%q", rc, a.lastMsg)
		}
	})

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		t.Run("unreadable backup directory fails on unix", func(t *testing.T) {
			f, a := backupAgent(t)
			dir := backupItemDir(f.root, "db")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			a.req.Backup = &proto.BackupSpec{Action: "verify", Project: "test", Target: "test", Name: "db"}
			if rc := a.backup(); rc != proto.CodeFailed {
				t.Fatalf("无权限读取备份目录时 backupVerify 必须返回 CodeFailed，实际 rc=%d", rc)
			}
		})
	}
}

// F27: Europe/Berlin 正偏移夏令时回拨重叠小时（02:30 出现两次）必须命中最早的第一次出现，而非跳过直接落到第二次。
func TestExpectedBackupDSTFallbackEuropeBerlin(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("无 Europe/Berlin 时区数据：%v", err)
	}
	// 2026-10-25 02:00:00 +02:00 (00:00 UTC) -> 下一次 02:30 应是 02:30 +02:00 (00:30 UTC)，而不是 02:30 +01:00 (01:30 UTC)
	base := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC).In(loc)
	wantFirst := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC).In(loc)
	gotFirst, err := expectedBackupIn(nil, base, "*-*-* 02:30:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	if !gotFirst.Equal(wantFirst) {
		t.Fatalf("Europe/Berlin 回拨首次 02:30 算错：got=%s want=%s", gotFirst, wantFirst)
	}

	// 2026-10-25 02:35:00 +02:00 (00:35 UTC) -> 下一次 02:30 应是 55 分钟后的第二次 02:30 +01:00 (01:30 UTC)
	baseAfterFirst := time.Date(2026, 10, 25, 0, 35, 0, 0, time.UTC).In(loc)
	wantSecond := time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC).In(loc)
	gotSecond, err := expectedBackupIn(nil, baseAfterFirst, "*-*-* 02:30:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	if !gotSecond.Equal(wantSecond) {
		t.Fatalf("Europe/Berlin 回拨第二次 02:30 算错：got=%s want=%s", gotSecond, wantSecond)
	}
}

// F11 Round-2: 使用真实 SQLite 3 引擎生成的多页/溢出/空闲页库验证 validateSQLiteFile，
// 既保证复杂合法库零误报（含 §1.3.4 变更计数不一致），又精准拦截第 2 页损坏、单元指针损坏与非法 journal。
func TestValidateSQLiteFileAgainstRealSQLiteDBs(t *testing.T) {
	newRealDB := func(t *testing.T, stmts ...string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "real.db")
		db, err := sql.Open("sqlite3", p)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range stmts {
			if _, err := db.Exec(s); err != nil {
				db.Close()
				t.Fatalf("exec %q: %v", s, err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("valid multi-page DB with indexes, BLOB overflow chain, and freelist passes", func(t *testing.T) {
		blob := strings.Repeat("X", 12000) // 必然触发溢出页链
		p := newRealDB(t,
			`PRAGMA page_size = 4096;`,
			`CREATE TABLE docs (id INTEGER PRIMARY KEY, title TEXT, body TEXT);`,
			`CREATE INDEX idx_docs_title ON docs(title);`,
			`INSERT INTO docs(title, body) VALUES ('a', '`+blob+`'), ('b', '`+blob+`'), ('c', '`+blob+`'), ('d', '`+blob+`');`,
			`DELETE FROM docs WHERE title IN ('b', 'c');`, // 产生 freelist 页
		)
		if err := validateSQLiteFile(p); err != nil {
			t.Fatalf("合法多页/溢出/freelist SQLite 库不应被误判失败：%v", err)
		}
	})

	t.Run("SQLite 1.3.4 stale declaredPages ignored when change counter differs from version-valid-for", func(t *testing.T) {
		p := newRealDB(t, `CREATE TABLE t (id INT); INSERT INTO t VALUES (1);`)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		// 模拟旧版 SQLite 更新：file change counter (24..27) != version-valid-for (92..95)，hdr[28..31] 过时
		binary.BigEndian.PutUint32(raw[24:28], 99)
		binary.BigEndian.PutUint32(raw[92:96], 50)
		binary.BigEndian.PutUint32(raw[28:32], 1) // 过时页数
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := validateSQLiteFile(p); err != nil {
			t.Fatalf("符合 SQLite §1.3.4 规范的合法库不应误拒：%v", err)
		}
	})

	t.Run("corrupted Page 2 table B-tree is caught without sqlite3 CLI", func(t *testing.T) {
		p := newRealDB(t, `PRAGMA page_size = 4096;`, `CREATE TABLE items (id INTEGER PRIMARY KEY, v TEXT);`, `INSERT INTO items VALUES (1, 'ok');`)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) < 8192 {
			t.Fatalf("预期至少 2 页，实际 %d 字节", len(raw))
		}
		// 破坏第 2 页 B-tree 页头（0x00 不是合法 B-tree 页类型）
		copy(raw[4096:4112], []byte("CORRUPTED_PAGE_2"))
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := validateSQLiteFile(p); err == nil {
			t.Fatal("第 2 页 B-tree 损坏必须被 validateSQLiteFile 拦截")
		}
	})

	t.Run("corrupted Page 1 cell pointer array is caught", func(t *testing.T) {
		p := newRealDB(t, `PRAGMA page_size = 4096;`, `CREATE TABLE items (id INTEGER PRIMARY KEY);`)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		// Page 1 B-tree header 位于偏移 100，cell pointer array 起始于 108；篡改第 1 个 cell pointer 指向非法偏移 10
		binary.BigEndian.PutUint16(raw[108:110], 10)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := validateSQLiteFile(p); err == nil {
			t.Fatal("Page 1 cell pointer 越界损坏必须被拦截")
		}
	})

	t.Run("backupSQLite rejects non-empty rollback journal without sqlite3 CLI", func(t *testing.T) {
		f, a := backupAgent(t)
		dbPath := newRealDB(t, `CREATE TABLE t(x INT);`)
		if err := os.WriteFile(dbPath+"-journal", []byte("active-journal"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		it := proto.BackupItem{Name: "appdb", Kind: "sqlite", SQLitePath: dbPath}
		if err := a.backupSQLite(t.TempDir(), it, &out); err == nil || !strings.Contains(err.Error(), "回滚日志") {
			t.Fatalf("存在非空 -journal 且无 sqlite3 时应拒绝直拷，实际：%v", err)
		}
		_ = f
	})
}

// F22 Round-2: 校验全部（name == ""）时，某备份项路径被普通文件顶替也必须返回 CodeFailed，
// 且不能丢弃其余健康备份项的校验结果。
func TestBackupVerifyAllReportsNonDirItemAndKeepsHealthyResults(t *testing.T) {
	f, a := backupAgent(t)
	it := proto.BackupItem{Name: "good", Kind: "command", Command: "dump", Keep: 5}
	f.pipeOut = map[string]string{"dump": "hello-good"}
	r := a.runBackup(f.root, it, "手动", "", "")
	if !r.OK {
		t.Fatal(r.Error)
	}
	// 用普通文件顶替另一项 bad 的目录
	if err := os.WriteFile(backupItemDir(f.root, "bad"), []byte("corrupt-entry"), 0o600); err != nil {
		t.Fatal(err)
	}
	var outBuf bytes.Buffer
	a.Out = &outBuf
	a.req.Backup = &proto.BackupSpec{Action: "verify", Project: "test", Target: "test", Name: ""}
	if rc := a.backup(); rc != proto.CodeFailed {
		t.Fatalf("校验全部遇到非目录项时必须返回 CodeFailed，实际 rc=%d msg=%q", rc, a.lastMsg)
	}
	// 确认结果里同时包含健康项 good 的 matched 与坏项 bad 的 failed
	if !strings.Contains(outBuf.String(), `"matched"`) || !strings.Contains(outBuf.String(), `"bad"`) {
		t.Fatalf("校验全部输出应同时保留健康项结果与失败项诊断：%s", outBuf.String())
	}
}

// F20 Round-2: v1 -> v2 -> v3 -> rollback v1 -> deploy v4 后，默认回滚必须回到实际前驱 v1，而不是被拒绝的 v3，
// 即使在部署 v4 前服务器时钟被 NTP 往回拨。
func TestPreviousGoodFollowsSwitchHistoryNotRejectedRelease(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, req: &proto.Request{Root: f.root}}
	app := "api"
	mkRel := func(id string, at time.Time) {
		t.Helper()
		dir := filepath.Join(a.versionsDir(app), id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		metaDir := a.verMetaDir(app, id)
		if err := os.MkdirAll(metaDir, 0o755); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(proto.ReleaseMeta{ID: id, App: app, DeployedAt: at})
		if err := os.WriteFile(filepath.Join(metaDir, "release.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	v1 := "20261224-100000-111aaaa"
	v2 := "20261224-100100-222bbbb"
	v3 := "20261224-100200-333cccc"
	v4 := "20261224-095900-444dddd" // 模拟 NTP 时钟回拨，DeployedAt 比 v3 更早
	mkRel(v1, t0)
	mkRel(v2, t0.Add(time.Minute))
	mkRel(v3, t0.Add(2*time.Minute))
	mkRel(v4, t0.Add(-time.Minute))

	for _, id := range []string{v1, v2, v3, v1, v4} {
		if err := a.writeRunning(app, id); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	a.Out = &out
	a.req.Apps = []proto.AppSpec{{Name: app}}
	if rc := a.releases(); rc != proto.CodeOK {
		t.Fatal(rc)
	}
	var result proto.Result
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	var reports []proto.AppReleases
	if err := json.Unmarshal(result.Data, &reports); err != nil || len(reports) != 1 || reports[0].Previous == nil || *reports[0].Previous != v1 {
		t.Fatalf("版本列表没有携带真实前驱 %s: %s %v", v1, result.Data, err)
	}
	if got := a.previousGood(app, v4); got != v1 {
		t.Fatalf("v1->v2->v3->rollback v1->deploy v4 后，默认回滚目标应为真实前驱 %s，实际却选了 %s", v1, got)
	}
}

// F12 Round-2: 拉取旧格式历史备份（ModTime=now）时，backupFileSortKey 仍应解析文件名中的旧时间戳，
// 不应因 ModTime 较新而在轮换时排在真正更新的备份之前。
func TestBackupFileSortKeyParsesLegacyTimestampBeforeFallback(t *testing.T) {
	oldFetched := "db-20250101-000000.sql.gz"
	newer := "db-20260601-120000.sql.gz"
	kOld := backupFileSortKey(oldFetched, time.Now())
	kNew := backupFileSortKey(newer, time.Date(2026, 6, 1, 12, 0, 0, 0, time.Local))
	if kOld >= kNew {
		t.Fatalf("旧格式历史备份不应因 ModTime=now 排在更新备份前面：kOld=%d kNew=%d", kOld, kNew)
	}
}

func TestSQLiteMalformedSchemaPreservesHealthyDatabase(t *testing.T) {
	f, a := backupAgent(t)
	path := filepath.Join(t.TempDir(), "db #1.sqlite")
	it := proto.BackupItem{Name: "demo", Kind: "sqlite", SQLitePath: path, Keep: 3}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE items(id integer); INSERT INTO items VALUES(42)"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateSQLiteFile(path); err != nil {
		t.Fatal(err)
	}
	broken := bytes.Replace(good, []byte("CREATE TABLE items"), []byte("CREATE TABLX items"), 1)
	if bytes.Equal(good, broken) {
		t.Fatal("样本未改变")
	}
	if err := os.WriteFile(path, broken, 0600); err != nil {
		t.Fatal(err)
	}
	if result := a.runBackup(f.root, it, "手动", "", ""); result.OK {
		t.Fatal("损坏 schema 不应备份成功")
	}
	if err := os.WriteFile(path, good, 0600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err = gz.Write(broken); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	dir := backupItemDir(f.root, it.Name)
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := "demo-20261224-120000.db.gz"
	full := filepath.Join(dir, name)
	if err = os.WriteFile(full, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	if err = writeBackupMeta(full, backupFileMeta{Item: it.Name, File: name, Kind: "sqlite", SHA256: hex.EncodeToString(sum[:]), Size: int64(buf.Len())}); err != nil {
		t.Fatal(err)
	}
	rc := a.backupRestore(f.root, backupConfig{Items: []proto.BackupItem{it}}, &proto.BackupSpec{Name: it.Name, File: name})
	if rc == 0 || !strings.Contains(a.lastMsg, "SQLite") {
		t.Fatalf("损坏文件未正确被拒绝 rc=%d msg=%s", rc, a.lastMsg)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(good, after) {
		t.Fatalf("原库被改写 %v", err)
	}
}
