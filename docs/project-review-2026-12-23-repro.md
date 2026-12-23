# Ferry 缺陷复现实验 · 2026-12-23

配套[审查报告](project-review-2026-12-23-deep-audit.md)。下面保留的是本轮隔离实验代码。为便于复跑，合并了数据库用例、统一了临时端口和目录分配。**这些实验用于观察行为**，会打印当前值。测试标记 `PASS` 表示执行完成，判断问题是否已修复需要对照报告中的验收条件。

## 运行方式

使用与报告对应的工作区和已安装的项目依赖，在仓库根目录启动一个新的 PowerShell 7 会话。下列两段 PowerShell 在同一会话依次运行。其余代码块作为输入由第一段自动读取。环境为 Windows x64、Go、Node、可运行 Linux 容器的 Docker。使用镜像 `golang:1.27.5`、`postgres:17`、`mysql:8.4`。测试辅助函数来自当前工作区，后续重构时可能需同步改名。

第一段用 Go 的 `-overlay` 加入单个临时测试文件，Linux 测试在无网络容器中使用真实临时目录。桌面实验临时写入 `desktop/` 下随机命名的测试文件，完成后删除。Go 文件和二进制在打印的系统临时目录里，便于检查。全程不需要用户的 Ferry 服务器或数据库配置。

```powershell
# 从 Ferry 仓库根目录运行。PowerShell 7，Windows x64
$ErrorActionPreference = 'Stop'
$root = (Get-Location).Path
$note = Get-Content -LiteralPath 'docs/project-review-2026-12-23-repro.md' -Raw -Encoding utf8
$blocks = [regex]::Matches($note, '(?ms)^```go\r?\n(package (\w+)\r?\n.*?)^```\r?$')
if ($blocks.Count -ne 7) { throw 'Go 实验数量不符' }
$tag = 'review23-' + [guid]::NewGuid().ToString('N')
$work = Join-Path ([IO.Path]::GetTempPath()) $tag
[void](New-Item -ItemType Directory -Path $work)
Write-Output "临时实验目录 $work"
function Invoke-FerryObservation([string]$name, [string]$pkg, [string]$code, [bool]$linux) {
    $src = Join-Path $work "$name.go"
    $ov = Join-Path $work "$name.json"
    $virtual = Join-Path $root "internal/$pkg/zz_review23_test.go"
    if (Test-Path -LiteralPath $virtual) { throw "测试文件重名 $virtual" }
    [IO.File]::WriteAllText($src, $code)
    $mapping = @{ Replace = @{ $virtual = $src } } | ConvertTo-Json
    [IO.File]::WriteAllText($ov, $mapping)
    gofmt -w $src
    if ($LASTEXITCODE) { throw "格式错误 $name" }
    if (!$linux) {
        go test "-overlay=$ov" -count=1 -v -run '^TestReview23' "./internal/$pkg"
    } else {
        $binary = Join-Path $work "$name.test"
        $oldOS, $oldArch, $oldCgo = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED
        try {
            $env:GOOS = 'linux'
            $env:GOARCH = 'amd64'
            $env:CGO_ENABLED = '0'
            go test "-overlay=$ov" -c -o $binary "./internal/$pkg"
            if ($LASTEXITCODE) { throw "交叉编译失败 $name" }
        } finally {
            $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $oldOS, $oldArch, $oldCgo
        }
        docker run --rm --network none -v "${work}:/checks:ro" golang:1.27.5 "/checks/$name.test" '-test.v' '-test.run' '^TestReview23'
    }
    if ($LASTEXITCODE) { throw "实验未完成 $name" }
}

foreach ($b in $blocks) {
    $pkg = $b.Groups[2].Value
    $body = $b.Groups[1].Value
    if ($pkg -eq 'dbx') { $dbBody = $body; continue }
    if ($body.Contains('TestReview23Site')) {
        Invoke-FerryObservation 'site' $pkg $body $true
    } else {
        Invoke-FerryObservation $pkg $pkg $body $false
        if ($pkg -eq 'appdir') { Invoke-FerryObservation 'appdir-linux' $pkg $body $true }
    }
}

$ts = [regex]::Match($note, '(?ms)^```ts\r?\n(.*?)^```\r?$').Groups[1].Value
if (!$ts) { throw '找不到桌面实验' }
Push-Location -LiteralPath (Join-Path $root 'desktop')
try {
    $testPath = Join-Path (Get-Location).Path "$tag.test.ts"
    if (Test-Path -LiteralPath $testPath) { throw '测试文件重名' }
    [IO.File]::WriteAllText($testPath, $ts)
    try {
        npx vitest run "$tag.test.ts" --reporter=verbose --silent=false
        if ($LASTEXITCODE) { throw '桌面实验失败' }
    } finally {
        Remove-Item -LiteralPath $testPath
    }
} finally {
    Pop-Location
}
```

第二段仅对本次新建、仅绑定本机回环地址、使用随机端口和临时密码的空容器执行写入实验，最后停止并自动移除这两个容器。**请勿改为业务数据库**。B02 最后会故意出现两条除零错误，对照两个退出码以及第二条语句有无执行。

```powershell
$containers = @()
$prior = $env:FERRY_TEST_PG, $env:FERRY_TEST_MY, $env:FERRY_TEST_TEMP_PW
try {
    $env:FERRY_TEST_TEMP_PW = [guid]::NewGuid().ToString('N')
    $pg = docker run --rm -d -p 127.0.0.1::5432 -e "POSTGRES_PASSWORD=$env:FERRY_TEST_TEMP_PW" postgres:17
    if ($LASTEXITCODE -or $pg -notmatch '^[0-9a-f]{64}$') { throw '临时 PostgreSQL 启动失败' }
    $containers += $pg
    $my = docker run --rm -d -p 127.0.0.1::3306 -e "MYSQL_ROOT_PASSWORD=$env:FERRY_TEST_TEMP_PW" -e 'MYSQL_ROOT_HOST=%' mysql:8.4 --local-infile=ON
    if ($LASTEXITCODE -or $my -notmatch '^[0-9a-f]{64}$') { throw '临时 MySQL 启动失败' }
    $containers += $my
    $env:FERRY_TEST_PG = (docker port $pg 5432/tcp).Split(':')[-1]
    $env:FERRY_TEST_MY = (docker port $my 3306/tcp).Split(':')[-1]
    for ($attempt = 0; $attempt -lt 90; $attempt++) {
        docker exec $my mysqladmin -h 127.0.0.1 ping --silent *> $null
        $myReady = $LASTEXITCODE -eq 0
        docker exec $pg pg_isready -h 127.0.0.1 -U postgres *> $null
        if ($myReady -and $LASTEXITCODE -eq 0) { break }
        Start-Sleep -Seconds 1
    }
    if ($attempt -ge 90) { throw '临时数据库未就绪' }
    Invoke-FerryObservation 'dbx' 'dbx' $dbBody $false
    $inputSql = "SELECT 1/0;`nSELECT 'continued';"
    $inputSql | docker exec -i $pg psql -q -U postgres -d postgres
    Write-Output "B02 默认退出码 $LASTEXITCODE"
    $inputSql | docker exec -i $pg psql -q -v ON_ERROR_STOP=1 -U postgres -d postgres
    Write-Output "B02 开启错误停止后的退出码 $LASTEXITCODE"
} finally {
    $env:FERRY_TEST_PG, $env:FERRY_TEST_MY, $env:FERRY_TEST_TEMP_PW = $prior
    foreach ($containerID in $containers) { docker stop $containerID | Out-Null }
}
```

## 数据库 · M01–M04、B03–B05、C01–C04、D01–D02

观察 orphan 数、失败后旧表剩余值、页首尾 id 与 SQL、恢复后新 id 和对象类型、CSV 两端原始字节。M01 第二种方向在同一对测试库中先重建初始数据。

```go
package dbx

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestReview23(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	open := func(kind, db string) (*Client, *sql.DB) {
		m := new(Manager)
		usr, key := "postgres", "FERRY_TEST_PG"
		if kind == MySQL {
			usr, key = "root", "FERRY_TEST_MY"
		}
		port, e := strconv.Atoi(os.Getenv(key))
		pw := os.Getenv("FERRY_TEST_TEMP_PW")
		if e != nil || pw == "" || port < 1 || port > 65535 {
			t.Fatal("缺少本次实验的临时容器参数")
		}
		c, release, err := m.Open(ctx, &Conn{ID: "r" + db, Name: "review", Kind: kind, Host: "127.0.0.1", Port: port, Database: db, User: usr}, pw, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { release(); m.Close("r" + db) })
		pool, err := c.DB(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		return c, pool
	}
	exec := func(pool *sql.DB, stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			if _, err := pool.ExecContext(ctx, s); err != nil {
				t.Fatal(s, err)
			}
		}
	}
	read := func(pool *sql.DB, q string) string {
		t.Helper()
		var s string
		if err := pool.QueryRowContext(ctx, q).Scan(&s); err != nil {
			t.Fatal(q, err)
		}
		return s
	}
	for _, kind := range []string{MySQL, Postgres} {
		root := "postgres"
		if kind == MySQL {
			root = "mysql"
		}
		_, admin := open(kind, root)
		suffix := fmt.Sprint(time.Now().UnixNano())
		a, b := "s"+suffix, "t"+suffix
		exec(admin, "CREATE DATABASE "+a, "CREATE DATABASE "+b)
		src, s := open(kind, a)
		dst, d := open(kind, b)
		migrate := func(table string) {
			o := MigrationOptions{Tables: []MigrationTable{{Name: table}}, TargetDB: b, IfExists: "replace", DataOnly: true}
			p, err := src.PlanMigration(ctx, a, dst, o)
			if err != nil {
				t.Fatal(err)
			}
			res, err := src.Migrate(ctx, a, dst, o, nil, nil)
			t.Log(kind, table, p.Method, p.Warnings, res, err)
		}
		if kind == MySQL {
			exec(s, "CREATE TABLE parent(id int primary key)", "INSERT INTO parent VALUES(2)")
			exec(d, "CREATE TABLE parent(id int primary key)", "INSERT INTO parent VALUES(1)", "CREATE TABLE child(p int, foreign key(p) references parent(id))", "INSERT INTO child VALUES(1)")
			migrate("parent")
			t.Log("orphans", read(d, "select count(*) from child left join parent on p=id where id is null"))

			exec(s, "CREATE TABLE child(p int, foreign key(p) references parent(id))", "INSERT INTO child VALUES(2)")
			exec(d, "delete from child", "delete from parent", "insert into parent values(1)", "insert into child values(1)")
			migrate("child")
			t.Log("orphans replacing child", read(d, "select count(*) from child left join parent on p=id where id is null"))
			exec(d, "delete from child")
			migrate("child")
			t.Log("count child empty control", read(d, "select count(*) from child"))

			exec(s, "CREATE TABLE testengine(id int primary key)", "INSERT INTO testengine VALUES(2)")
			exec(d, "CREATE TABLE testengine(id int primary key,check(id<2)) ENGINE=MyISAM", "INSERT INTO testengine VALUES(1)")
			migrate("testengine")
			t.Log("MyISAM rows", read(d, "select count(*) from testengine"))

			for _, engine := range []string{"InnoDB", "MyISAM"} {
				exec(d, "DROP TABLE IF EXISTS t", "CREATE TABLE t(id int primary key,check(id<3)) ENGINE="+engine, "INSERT INTO t VALUES(1)")
				file := filepath.Join(t.TempDir(), "t.csv")
				if err := os.WriteFile(file, []byte("id\n2\n3\n"), 0600); err != nil {
					t.Fatal(err)
				}
				p, err := dst.ImportCSV(ctx, b, CSVImport{CSVOptions: CSVOptions{File: file, Header: true}, Table: "t", Columns: []string{"id"}, Truncate: true}, nil)
				t.Logf("%s import %+v %v rows=%s", engine, p, err, read(d, "select coalesce(group_concat(id),'EMPTY') from t"))
			}
		} else {
			exec(s, "create table big(id int primary key, v text)", "insert into big select i,repeat('x',262144) from generate_series(1,210) i")
			for _, offset := range []int{0, 200} {
				r, err := src.Rows(ctx, a, "public", "big", BrowseOptions{Limit: 200, Offset: offset, Sorts: []Sort{{Col: "id"}}})
				if err != nil {
					t.Fatal(err)
				}
				t.Log("page", offset, len(r.Rows), r.More, r.Rows[0][0], r.Rows[len(r.Rows)-1][0], r.SQL)
			}
			exec(s, "drop table big", "create table custom(id integer generated always as identity(start with 10 increment by 10) primary key)", "insert into custom default values", "create table ranged(id int) partition by range(id)", "create table ranged_a partition of ranged for values from(1) to(10)", "insert into ranged values(5)", "create schema onlyfunc", "create function onlyfunc.f() returns int language sql as 'select 1'")
			file := filepath.Join(t.TempDir(), "b.sql")
			res, err := src.Dump(ctx, a, DumpOptions{Out: file, Backup: true, Data: true}, nil)
			t.Log("backup", res, err)
			if err != nil {
				t.Fatal(err)
			}
			out, err := dst.ImportSQL(ctx, b, ImportSQLOptions{File: file}, nil)
			t.Log("restore", out, err)
			if err == nil && out.Failed == 0 {
				for _, pool := range []*sql.DB{s, d} {
					t.Log("id/parent-kind/onlyfunc-schema/child-count/ranged-id", read(pool, "insert into custom default values returning id"), read(pool, "select relkind from pg_class where relname='ranged'"), read(pool, "select count(*) from pg_namespace where nspname='onlyfunc'"), read(pool, "select count(*) from pg_class where relname='ranged_a'"), read(pool, "select id from ranged"))
				}
			}
		}

		if kind == MySQL {
			exec(s, "SET SESSION sql_mode='NO_AUTO_VALUE_ON_ZERO'", "CREATE TABLE roundtrip(id int auto_increment primary key, b blob, msg text)", "INSERT INTO roundtrip VALUES(0,0x00ff41,concat('L',char(13),char(10),'R'))")
			exec(d, "CREATE TABLE roundtrip(id int auto_increment primary key, b blob, msg text)")
		} else {
			exec(s, "CREATE TABLE roundtrip(id int primary key, b bytea, msg text)", "INSERT INTO roundtrip VALUES(0,decode('00ff41','hex'), E'L\\r\\nR')")
			exec(d, "CREATE TABLE roundtrip(id int primary key, b bytea, msg text)")
		}
		query := "select concat(id,' ',hex(b),' ',hex(msg)) from roundtrip"
		if kind == Postgres {
			query = "select concat(id,' ',encode(b,'hex'),' ',encode(convert_to(msg,'UTF8'),'hex')) from roundtrip"
		}
		t.Log(kind, "SOURCE", read(s, query))
		file := filepath.Join(t.TempDir(), "t.csv")
		res, err := src.Export(ctx, a, ExportOptions{Format: "csv", Table: "roundtrip", Out: file, NullMarker: true}, nil)
		contents, _ := os.ReadFile(file)
		t.Logf("export %+v %v %q", res, err, contents)
		out, err := dst.ImportCSV(ctx, b, CSVImport{CSVOptions: CSVOptions{File: file, Header: true}, Table: "roundtrip", Columns: []string{"id", "b", "msg"}, NullMarker: true}, nil)
		t.Logf("import %+v %v", out, err)
		if err == nil {
			t.Log(kind, "TARGET", read(d, query))
		}
		exec(s, "create table calc(i int, result int generated always as(i*2) stored)", "insert into calc(i) values(7)")
		exec(d, "create table calc(i int, result int generated always as(i*3) stored)", "insert into calc(i) values(1)")
		migrate("calc")
		t.Log(kind, "generated", read(s, "select result from calc"), read(d, "select result from calc"))
		if kind == Postgres {
			exec(s, "create table fresh(x int)", "insert into fresh values(5)")
			exec(d, "create table fresh(x int)")
			opt := MigrationOptions{Tables: []MigrationTable{{Name: "fresh"}}, TargetDB: b, IfExists: "replace", DataOnly: true}
			plan, err := src.PlanMigration(ctx, a, dst, opt)
			if err != nil {
				t.Fatal(err)
			}
			exec(d, "insert into fresh values(42)")
			result, err := src.Migrate(ctx, a, dst, opt, nil, nil)
			t.Log("stale plan", plan.Tables, result, err, read(d, "select sum(x) from fresh"))
		}
	}
}
```

## 备份 · B01、B02、B06

工具探测和外部系统使用项目测试替身。真实 SQLite 保持连接未关闭，验证的是解压后的独立文件。最后打印实际生成的 PostgreSQL 恢复命令。

```go
package agent

import (
	"database/sql"
	"github.com/captain/ferry/internal/proto"
	sqlite "github.com/ncruces/go-sqlite3/driver"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestReview23(t *testing.T) {
	f, a := backupAgent(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "live.db")
	open := func(path string) *sql.DB {
		u := url.URL{Path: filepath.ToSlash(path)}
		db, err := sqlite.Open("file:" + u.EscapedPath() + "?mode=rwc")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	live := open(src)
	for _, q := range []string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0", "create table t(v integer)", "pragma wal_checkpoint(truncate)", "insert into t values(1)"} {
		if _, err := live.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	run := func(it proto.BackupItem) string {
		r := a.runBackup(f.root, it, "定时", "", "")
		if !r.OK {
			t.Fatal(r.Error)
		}
		path := filepath.Join(backupItemDir(f.root, it.Name), r.File)
		fh, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer fh.Close()
		var dig string
		t.Log(it.Name, "OK", r.OK, "verify", verifyArchive(path, it.Name, r.File).State, "restore check", a.checkRestoreSource(fh, it, &dig))
		return gunzipFile(t, path)
	}
	data := run(proto.BackupItem{Name: "wal", Kind: "sqlite", SQLitePath: src})
	dst := filepath.Join(dir, "restored.db")
	if err := os.WriteFile(dst, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	for _, db := range []*sql.DB{live, open(dst)} {
		var n int
		err := db.QueryRow("select count(*) from t").Scan(&n)
		t.Log("rows", n, err)
	}
	sub := filepath.Join(dir, "sub")
	os.Mkdir(sub, 0700)
	run(proto.BackupItem{Name: "overlap", Kind: "paths", Paths: []string{dir, sub}})
	t.Log("all postgres", dumpCommand(proto.BackupItem{Database: "*", Kind: "postgres", Container: "pg"}, nil, true))
}
```

## 补偿回滚 · R01

屏障控制响应顺序，让慢回滚与其他机器摘流重叠。统计的是摘流集合大小。

```go
package engine

import (
	"errors"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"sync"
	"testing"
	"time"
)

func TestReview23(t *testing.T) {
	oldSw, oldSt, oldEx, oldRollback := switchOne, drainStatus, drainExec, rollbackApp
	defer func() { switchOne, drainStatus, drainExec, rollbackApp = oldSw, oldSt, oldEx, oldRollback }()
	plans := fleet("a", "b", "c", "d")
	for _, p := range plans {
		p.items = drainItems()
	}
	e := &Engine{Rep: &logRep{}, File: &config.File{Project: "test", Rollout: &config.Rollout{Batch: 1, OnFailure: "rollback", Drain: &config.RolloutDrain{Before: "off", After: "on"}}}}
	var mu sync.Mutex
	recovering := false
	off := map[string]bool{}
	beforePeak, afterPeak := 0, 0
	barrier := make(chan struct{})
	drainExec = func(_ *Engine, _ string, p *targetPlan, cmd string, _ time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		if cmd == "off" {
			off[p.t.Name] = true
		} else {
			delete(off, p.t.Name)
		}
		if !recovering {
			beforePeak = max(beforePeak, len(off))
		} else {
			afterPeak = max(afterPeak, len(off))
			if len(off) == 4 {
				close(barrier)
			}
		}
		return nil
	}
	switchOne = func(_ *Engine, p *targetPlan, _ uploaded, id string, _ DeployGit, _ string, _ DeployOptions) (*DeployReport, error) {
		if p.t.Name == "d" {
			recovering = true
			return nil, errors.New("lost response")
		}
		v := "old"
		return &DeployReport{Target: p.t.Name, Release: id, Apps: []proto.AppOutcome{{App: "api", Result: "OK", Release: id, Previous: &v}}}, nil
	}
	drainStatus = func(p *targetPlan, _ []proto.AppSpec) ([]proto.AppStatus, error) {
		id := "new"
		if recovering {
			id = "old"
		}
		return []proto.AppStatus{{Name: "api", Active: "active", ProbeState: proto.ProbeNone, Current: &proto.ReleaseMeta{ID: id}}}, nil
	}
	rollbackApp = func(_ *session, _ string, req *proto.Request, out any) error {
		select {
		case <-barrier:
		case <-time.After(time.Second):
		}
		*out.(*proto.AppOutcome) = proto.AppOutcome{App: "api", Release: req.To, Result: "OK"}
		return nil
	}
	rs, err := e.switchAll(plans, make([]uploaded, len(plans)), "new", nil, t.TempDir(), DeployOptions{})
	t.Log("peak before", beforePeak, "peak recovery", afterPeak, "remaining", off, err)
	for _, r := range rs {
		t.Log(r.Target, r.Traffic, r.Reverted, r.Error)
	}
}
```

## Linux 静态发布 · R02、R03

分别观察缺少默认文件、上级类型冲突、已有配置正常保留。

```go
package agent

import (
	"crypto/sha256"
	"fmt"
	"github.com/captain/ferry/internal/proto"
	"os"
	"path/filepath"
	"testing"
)

func TestReview23Site(t *testing.T) {
	for _, mode := range []string{"new", "conflict", "control"} {
		f := newFake(t)
		dir := filepath.Join(t.TempDir(), "www", "sites", "test", "index")
		os.MkdirAll(filepath.Join(dir, "conf"), 0755)
		web := proto.AppSpec{Name: "web", Type: proto.TypeStatic, SiteDir: dir, KeepReleases: 3, Keep: []proto.KeepItem{{Path: "conf/*.json"}}}
		file := filepath.Join(dir, "conf", "config.json")
		files := map[string]string{"index.html": "new", "conf/config.json": "default"}
		if mode != "new" {
			os.WriteFile(file, []byte("live"), 0644)
		}
		if mode == "conflict" {
			delete(files, "conf/config.json")
			files["conf"] = "file"
		}
		req := f.stage(t, []proto.AppSpec{web}, id1, map[string][]byte{"web": []byte("new")})
		data := tgz(t, files)
		rel := &req.Releases[0]
		rel.Size = int64(len(data))
		rel.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
		if err := os.WriteFile(filepath.Join(req.Stage, rel.File), data, 0644); err != nil {
			t.Fatal(err)
		}
		r := exec1(t, f, "deploy", req)
		if r.code != 0 {
			t.Fatalf("%s %s", mode, r.dump())
		}
		actual, err := os.ReadFile(file)
		t.Log(mode, "rc", r.code, "current", f.current("web"), "site", string(actual), err)
	}
}
```

## 数据目录 · A01、A04、A06

在项目的临时沙箱里调用 Move 和 ProjectPath。源文件丢失与类型冲突导致的读错误是观察项。

```go
package appdir

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReview23(t *testing.T) {
	home := sandbox(t)
	from := Dir()
	to := filepath.Join(home, "destination")
	write := func(dir, name, content string) {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0700)
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(from, "settings.json", "active")
	write(to, "settings.json", "stale")
	write(from, "known_hosts", "server2\n")
	write(to, "known_hosts", "server1")
	write(from, "projects/demo/local.json", "active2")
	os.MkdirAll(filepath.Join(to, "projects/demo/local.json"), 0700)
	err := Move(from, to)
	t.Log("move", err)
	for _, name := range []string{"settings.json", "known_hosts", "projects/demo/local.json"} {
		for _, dir := range []string{from, to} {
			v, err := os.ReadFile(filepath.Join(dir, name))
			t.Log(dir, name, string(v), err)
		}
	}
	write(from, "known_hosts", "ok\n"+strings.Repeat("x", 70000)+"\nafter\n")
	err = Move(from, to)
	b, _ := os.ReadFile(filepath.Join(to, "known_hosts"))
	t.Log("long line", err, len(b), strings.Contains(string(b), "after"), fileExists(filepath.Join(from, "known_hosts")))
	t.Log("same project storage", ProjectPath("demo", "/srv/Foo/ferry.yaml") == ProjectPath("demo", "/srv/foo/ferry.yaml"))
}
```

## 配置 · A02、A05

本机目录指向临时路径，修改配置中的示例主机只做本地解析。

```go
package configcache

import (
	"fmt"
	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReview23(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	defer appdir.Reset()
	p := filepath.Join(t.TempDir(), "ferry.yaml")
	write := func(project, ip string) {
		payload := fmt.Sprintf("version: 1\nproject: %s\nvars: {src: /code}\ntargets:\n  test: {host: 10.0.0.%s, runAs: shop}\napps:\n  - name: api\n    type: binary\n    artifact: {path: bin/api}\n", project, ip)
		if err := os.WriteFile(p, []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
		past := time.Unix(1700000000, 0)
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	read := func() {
		f, err := LoadConfig(p)
		if err != nil {
			t.Fatal(err)
		}
		g, err := config.LoadWithLocal(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Log("cache", f.Targets["test"].Host, "disk", g.Targets["test"].Host)
	}
	write("alpha", "1")
	read()
	write("alpha", "2")
	read()
	edits := []config.Edit{{Op: "set", Path: "vars.src", Value: []byte("\"/work/a\"")}}
	plan, err := config.PlanLocalEdit(p, edits)
	if err != nil {
		t.Fatal(err)
	}
	write("bravo", "3")
	plan2, err := config.PlanLocalEdit(p, edits)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("different files", plan.File != plan2.File, "same Base", plan.Base, plan2.Base)
	if err := os.MkdirAll(filepath.Dir(plan2.File), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan2.File, []byte("{\"vars\":{\"src\":\"/work/b\"}}"), 0600); err != nil {
		t.Fatal(err)
	}
	err = plan.Write()
	l, _ := config.ReadLocal("bravo", p)
	t.Log("old plan.Write", err, l.Vars)
}
```

## 文件传输 · F01、F02

使用内存 SFTP 服务和临时本地文件。进度倒退次数取决于调度顺序。

```go
package remote

import (
	"github.com/pkg/sftp"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestReview23(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	dir := t.TempDir()
	dst := filepath.Join(dir, "a")
	os.WriteFile(dst, []byte("old complete"), 0600)
	writeEditFixture(t, c, "/a", strings.Repeat("x", 1024))
	err := c.Files().DownloadTreeWithOverwrite(t.Context(), []string{"/a"}, dir, true, func(label string, d, total int64) {
		if strings.HasPrefix(label, "扫描完成") {
			if err := c.sftp.Truncate("/a", 0); err != nil {
				t.Fatal(err)
			}
		}
		t.Log(label, d, total)
	})
	b, re := os.ReadFile(dst)
	t.Log("result", err, "len", len(b), re)
	var last int64
	var regress int
	var x, y int64
	tr := newTransfer(t.Context(), 80000, func(label string, d, total int64) {
		if d < last {
			regress++
			x = last
			y = d
		}
		last = d
	})
	defer tr.cancel()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := 0; i < 10000; i++ {
				tr.add("job", 1)
				if i%64 == 0 {
					runtime.Gosched()
				}
			}
		})
	}
	wg.Wait()
	t.Log("callback regressions", regress, x, y)
}
```

## 桌面状态 · A03、A07、A08

真实状态模块，模拟后台设置、旧存储和主题环境。记录实际提交的列表，未启动 WebView。

```ts
import { expect, it, vi } from 'vitest'
import 'element-plus'

const { call, storeGet } = vi.hoisted(() => ({ call: vi.fn(), storeGet: vi.fn() }))
vi.mock('./src/ferry', async original => ({
  ...await original<typeof import('./src/ferry')>(), call,
}))
vi.mock('./src/platform', () => ({ isTauri: false, storeGet }))
vi.mock('./src/appIcon', () => ({ syncAppIcon: vi.fn(), syncFavicon: vi.fn() }))
vi.mock('./src/glass/runtime', () => ({
  glass: {}, GLASS_TRANSPARENCY_DEFAULT: 90, themeChanged: vi.fn(),
}))
vi.mock('./src/fx/dialogParticles', () => ({ setParticles: vi.fn() }))

it('A03 / A07 / A08 · 记录当前状态及提交值', async () => {
  vi.stubGlobal('window', { matchMedia: () => ({ matches: false }) })
  vi.stubGlobal('document', { documentElement: {
    dataset: {}, classList: { contains: () => false, toggle: vi.fn() },
  } })
  vi.stubGlobal('localStorage', { getItem: () => null, setItem: vi.fn() })
  const s = await import('./src/state')
  const project = (path: string) => ({ name: path, path })
  const settings = (p: string) => ({
    ui: { theme: 'light' },
    desktop: { current: p, projects: p ? [project(p)] : [] },
  })
  let disk = settings('A')
  call.mockImplementation(async (args, env) => {
    if (args[1] === 'save') disk = JSON.parse(env.FERRY_SETTINGS_VALUE)
    return { settings: structuredClone(disk) }
  })
  const list = () => disk.desktop.projects.map(p => p.path)
  await s.loadProjects()
  disk = settings('B')
  await s.loadSettings()
  const selected = s.currentPath.value
  await s.addProject(project('C'))
  console.log('A03', selected, list())
  disk = settings('')
  storeGet.mockImplementation(async key => key === 'projects' ? [project('old')] : 'old')
  await s.loadProjects()
  await s.removeProject('old')
  const empty = list()
  await s.loadProjects()
  console.log('A07', empty, list())
  disk = settings('orig')
  await s.loadProjects()
  call.mockRejectedValueOnce(new Error('simulated failure'))
  await expect(s.addProject(project('new'))).rejects.toThrow('simulated failure')
  console.log('A08', s.currentPath.value, s.appSettings.value?.desktop.projects?.map(p => p.path))
  await s.selectProject('orig')
  console.log('A08 submitted', list())
  vi.unstubAllGlobals()
})
```
