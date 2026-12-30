package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/captain/ferry/internal/proto"
)

// trackingMemS3 包装 memS3，记录是否调用了 DELETE（验证 appendOnly）。
type trackingMemS3 struct {
	*memS3
	deletes int
}

func (m *trackingMemS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		m.mu.Lock()
		m.deletes++
		m.mu.Unlock()
	}
	m.memS3.ServeHTTP(w, r)
}

func TestPlan16AsymmetricBackupAppendOnlyAndRetryQueue(t *testing.T) {
	f := newFake(t)
	f.now = time.Date(2026, 11, 20, 3, 0, 0, 0, time.Local)
	s3 := &trackingMemS3{memS3: &memS3{objs: map[string][]byte{}}}
	srv := httptest.NewServer(s3)
	defer srv.Close()

	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}

	data := t.TempDir()
	os.WriteFile(filepath.Join(data, "doc.txt"), []byte("anti-ransomware-payload"), 0o644)

	// 注意：服务器 envFile 中不包含任何 FERRY_BACKUP_PASSWORD！
	env := filepath.Join(t.TempDir(), "s3.env")
	os.WriteFile(env, []byte("S3_ACCESS_KEY_ID=AKID\nS3_SECRET_ACCESS_KEY=secret\n"), 0o600)

	it := proto.BackupItem{
		Name:     "docs",
		Kind:     "paths",
		Paths:    []string{data},
		EnvFiles: []string{env},
		Keep:     5,
		Upload: &proto.BackupUpload{
			Endpoint:   srv.URL,
			Bucket:     "bkt",
			Prefix:     "ferry/shop/prod/",
			Encrypt:    true,
			Recipients: []string{id.Recipient().String()},
			AppendOnly: true,
			Keep:       1,
		},
	}
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}

	// 1. 连续备份 3 次：每次都用 X25519 公钥加密上传，且因 appendOnly=true 不触发任何远端 DELETE
	var last proto.BackupRun
	for i := 0; i < 3; i++ {
		f.now = f.now.Add(time.Second)
		last = a.runBackup(f.root, it, "手动", "", "")
		if !last.OK || last.UploadError != "" || last.EncryptedMode != "x25519" || last.SHA256 == "" {
			t.Fatalf("公钥加密备份异常：%+v", last)
		}
	}
	if s3.deletes != 0 || len(s3.objs) != 3 {
		t.Fatalf("appendOnly 不应删除远端旧备份：deletes=%d objs=%d", s3.deletes, len(s3.objs))
	}

	// 2. 禁止远端直接解密，只有收到完整的客户端回传流才能发布。
	localPath := filepath.Join(backupItemDir(f.root, "docs"), last.File)
	origBytes, _ := os.ReadFile(localPath)
	os.Remove(localPath)
	os.Remove(backupMetaFile(localPath))

	if _, err := a.fetchBackup(f.root, it, last.File+".age"); err == nil || !strings.Contains(err.Error(), "公钥加密") {
		t.Fatalf("直接取回应提示本机解密：%v", err)
	}
	var reply bytes.Buffer
	cw := httputil.NewChunkedWriter(&reply)
	if _, err := cw.Write(origBytes); err != nil {
		t.Fatal(err)
	}
	a.backupInput = bytes.NewReader(reply.Bytes())
	if _, err := a.fetchBackup(f.root, it, last.File+".age"); err == nil || exists(localPath) {
		t.Fatal("缺少结束块时不应发布，即使已收到完整 gzip")
	}
	if err := cw.Close(); err != nil {
		t.Fatal(err)
	}
	a.backupInput = &reply
	if _, err := a.fetchBackup(f.root, it, last.File+".age"); err != nil {
		t.Fatalf("本机解密后应取回成功：%v", err)
	}
	gotBytes, _ := os.ReadFile(localPath)
	if !bytes.Equal(gotBytes, origBytes) {
		t.Fatal("非对称解密还原后的备份内容与原文不一致")
	}

	// 3. 上传失败进入 pending-uploads.json 队列，凭证修复后 retry-upload 补传并清空队列
	os.WriteFile(env, []byte("S3_ACCESS_KEY_ID=BAD\nS3_SECRET_ACCESS_KEY=secret\n"), 0o600)
	f.now = f.now.Add(time.Second)
	failRun := a.runBackup(f.root, it, "定时", "", "")
	if !failRun.OK || failRun.UploadError == "" {
		t.Fatalf("预期上传失败但本地备份成功：%+v", failRun)
	}
	if pending, err := loadPendingUploads(f.root); err != nil || len(pending) != 1 || pending[0].File != failRun.File {
		t.Fatalf("失败上传应进入待补传队列：%+v", pending)
	}

	// 修复 S3 凭证并执行 retry-upload
	os.WriteFile(env, []byte("S3_ACCESS_KEY_ID=AKID\nS3_SECRET_ACCESS_KEY=secret\n"), 0o600)
	var out bytes.Buffer
	a.Out = &out
	a.req = &proto.Request{
		Proto: proto.Version,
		Root:  f.root,
		Backup: &proto.BackupSpec{
			Action:  "retry-upload",
			Project: "shop",
			Target:  "prod",
			Items:   []proto.BackupItem{it},
		},
	}
	if rc := a.backup(); rc != 0 {
		t.Fatalf("retry-upload 应成功：%s", out.String())
	}
	if pending, err := loadPendingUploads(f.root); err != nil || len(pending) != 0 {
		t.Fatalf("补传成功后队列应清空：%+v", pending)
	}
	if _, ok := s3.objs["ferry/shop/prod/docs/"+failRun.File+".age"]; !ok {
		t.Fatalf("补传文件应出现在 S3 中：%v", keysOf(s3.objs))
	}
}

func TestPlan16BackupVerifyAndTamperDetection(t *testing.T) {
	f, a := backupAgent(t)
	it := proto.BackupItem{Name: "cmd", Kind: "command", Command: "echo payload", Keep: 5}
	f.pipeOut = map[string]string{"echo payload": "important-data-12345\n"}

	r := a.runBackup(f.root, it, "手动", "", "")
	if !r.OK || r.SHA256 == "" {
		t.Fatalf("备份失败或未生成 SHA256：%+v", r)
	}

	runVerify := func() (int, proto.BackupStatus) {
		var out bytes.Buffer
		a.Out = &out
		a.req = &proto.Request{
			Proto: proto.Version,
			Root:  f.root,
			Backup: &proto.BackupSpec{
				Action:  "verify",
				Project: "shop",
				Target:  "prod",
				Items:   []proto.BackupItem{it},
				Name:    "cmd",
				File:    r.File,
			},
		}
		rc := a.backup()
		var res proto.Result
		var st proto.BackupStatus
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		_ = json.Unmarshal([]byte(lines[len(lines)-1]), &res)
		_ = json.Unmarshal(res.Data, &st)
		return rc, st
	}

	rc, st := runVerify()
	if rc != 0 || len(st.Verified) != 1 || !st.Verified[0].OK || !st.Verified[0].GzipOK || st.Verified[0].ActualSHA != r.SHA256 {
		t.Fatalf("完好备份应校验通过：rc=%d st=%+v", rc, st)
	}

	// 篡改备份文件字节：应检出 SHA-256 不匹配
	p := filepath.Join(backupItemDir(f.root, "cmd"), r.File)
	raw, _ := os.ReadFile(p)
	raw[len(raw)-1] ^= 0xff
	os.WriteFile(p, raw, 0o600)

	rc, st = runVerify()
	if rc == 0 || len(st.Verified) != 1 || st.Verified[0].OK || !strings.Contains(st.Verified[0].Error, "SHA-256 校验和不匹配") {
		t.Fatalf("篡改备份应校验失败：rc=%d st=%+v", rc, st)
	}
}

func TestPlan16MultiEngineDumpCommandsAndSQLiteRoundTrip(t *testing.T) {
	// 1. MySQL GTID 兼容
	my := proto.BackupItem{Name: "db", Kind: "mysql", Database: "shop"}
	myCmd := dumpCommand(my, nil, false)
	if !strings.Contains(myCmd, "--set-gtid-purged=OFF") {
		t.Fatalf("mysqldump 应包含 GTID 兼容选项：%s", myCmd)
	}

	// 2. Redis RDB 命令
	rd := proto.BackupItem{Name: "cache", Kind: "redis", Host: "10.0.0.5", Port: 6380, User: "backup"}
	rdCmd := dumpCommand(rd, []string{"REDISCLI_AUTH=pw"}, false)
	for _, want := range []string{"redis-cli", "-h '10.0.0.5'", "-p 6380", "--user 'backup'", "--rdb -"} {
		if !strings.Contains(rdCmd, want) {
			t.Fatalf("redis 备份命令缺少 %q：%s", want, rdCmd)
		}
	}

	// 3. MongoDB 命令（MONGO_URI 与常规参数）
	mg := proto.BackupItem{Name: "docs", Kind: "mongodb", Database: "app", Host: "127.0.0.1", Port: 27017, User: "admin", AuthSource: "admin"}
	mgDump := dumpCommand(mg, []string{"MONGO_PASSWORD=pw"}, false)
	for _, want := range []string{"mongodump", "--archive", "--username 'admin'", "--authenticationDatabase 'admin'", "--db 'app'"} {
		if !strings.Contains(mgDump, want) {
			t.Fatalf("mongodb 备份命令缺少 %q：%s", want, mgDump)
		}
	}
	mgRestore := dumpCommand(mg, []string{"MONGO_URI=mongodb://u:p@127.0.0.1:27017"}, true)
	if !strings.Contains(mgRestore, "mongorestore --archive --drop") || !strings.Contains(mgRestore, `--config "$_cfg"`) || strings.Contains(mgRestore, `--uri=`) || !strings.Contains(mgRestore, "--nsInclude='app.*'") {
		t.Fatalf("mongodb URI 恢复命令异常：%s", mgRestore)
	}

	// 4. SQLite 真实文件备份、修改与原子恢复（含 0 字节 -wal / -shm 清理）
	f, a := backupAgent(t)
	dbDir := t.TempDir()
	dbFile := filepath.Join(dbDir, "app.db")
	origDB := makeMinimalValidSQLiteDB("initial-database-content-v1")
	os.WriteFile(dbFile, origDB, 0o640)
	it := proto.BackupItem{Name: "appdb", Kind: "sqlite", SQLitePath: dbFile, Keep: 5}
	r := a.runBackup(f.root, it, "手动", "", "")
	if !r.OK || !strings.HasSuffix(r.File, ".db.gz") || r.SHA256 == "" {
		t.Fatalf("SQLite 备份失败：%+v", r)
	}
	// 写入 v2 内容并创建已 checkpoint 的空 -wal 与残留 -shm
	os.WriteFile(dbFile, makeMinimalValidSQLiteDB("modified-database-content-v2"), 0o640)
	os.WriteFile(dbFile+"-wal", nil, 0o640)
	os.WriteFile(dbFile+"-shm", []byte("stale-shm"), 0o640)

	a.req.Backup = &proto.BackupSpec{Action: "restore", Project: "p", Target: "t", Items: []proto.BackupItem{it}, Name: "appdb", File: r.File}
	if rc := a.backup(); rc != 0 {
		t.Fatalf("SQLite 恢复失败")
	}
	gotDB, _ := os.ReadFile(dbFile)
	if !bytes.Equal(gotDB, origDB) {
		t.Fatalf("SQLite 恢复内容不符：%q", gotDB)
	}
	if exists(dbFile+"-wal") || exists(dbFile+"-shm") {
		t.Fatal("SQLite 恢复后应清理旧的 -wal/-shm 文件")
	}

	// 5. Redis 本机 dump.rdb 恢复
	redisDir := t.TempDir()
	rdIt := proto.BackupItem{Name: "cache", Kind: "redis", DataDir: redisDir, Keep: 5}
	rdDump := dumpCommand(rdIt, nil, false)
	f.pipeOut = map[string]string{rdDump: "REDIS0011fake-rdb-bytes"}
	rr := a.runBackup(f.root, rdIt, "手动", "", "")
	if !rr.OK || !strings.HasSuffix(rr.File, ".rdb.gz") {
		t.Fatalf("Redis 备份失败：%+v", rr)
	}
	a.req.Backup = &proto.BackupSpec{Action: "restore", Project: "p", Target: "t", Items: []proto.BackupItem{rdIt}, Name: "cache", File: rr.File}
	if rc := a.backup(); rc != 0 {
		t.Fatalf("Redis 恢复失败")
	}
	gotRDB, _ := os.ReadFile(filepath.Join(redisDir, "dump.rdb"))
	if string(gotRDB) != "REDIS0011fake-rdb-bytes" {
		t.Fatalf("Redis 恢复 dump.rdb 内容不符：%q", gotRDB)
	}
}
