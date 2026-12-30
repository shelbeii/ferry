package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/dbx"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/secret"
	"github.com/captain/ferry/internal/settings"
)

// setupIsolatedDataDir 配置无 FERRY_HOME 的独立数据目录（允许测试 datadir set/reset --move）。
func setupIsolatedDataDir(t *testing.T) (home, defDir string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("FERRY_HOME", "")

	inst := filepath.Join(home, "ferry-install")
	if err := os.MkdirAll(inst, 0o755); err != nil {
		t.Fatal(err)
	}
	oldExeDir := appdir.ExeDir
	appdir.ExeDir = func() string { return inst }
	appdir.Reset()
	t.Cleanup(func() {
		appdir.ExeDir = oldExeDir
		appdir.Reset()
	})
	cur := appdir.Current()
	if cur.Mode == appdir.ModeEnv {
		t.Fatalf("测试数据目录不应处于 ModeEnv：%+v", cur)
	}
	return home, cur.DefaultDir
}

// B162: datadir set/reset --move 必须先复制（遇冲突中止）-> SetLocation -> 再清理源目录；
// SetLocation 失败时源目录数据必须 100% 完整保留。
func TestB162DatadirMoveOrderAndCommitFailurePreservesSource(t *testing.T) {
	home, defDir := setupIsolatedDataDir(t)
	if err := os.MkdirAll(filepath.Join(defDir, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defDir, "settings.json"), []byte(`{"ui":{"onboardingDone":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defDir, "keys", "app_ed25519"), []byte("SSH-KEY-DATA"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. 目标存在同名旧文件时，--move 必须中止且保留全部源数据
	conflictDst := filepath.Join(home, "conflict-dst")
	if err := os.MkdirAll(conflictDst, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conflictDst, "settings.json"), []byte(`{"old":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := runCLI(t, nil, "datadir", "set", conflictDst, "--move", "--json"); code == 0 || !strings.Contains(out, "settings.json") {
		t.Fatalf("目标冲突时 datadir set --move 应报错：%d %s", code, out)
	}
	if b, err := os.ReadFile(filepath.Join(defDir, "keys", "app_ed25519")); err != nil || string(b) != "SSH-KEY-DATA" {
		t.Fatalf("目标冲突中止后源私钥必须完好：%v %q", err, string(b))
	}

	// 2. SetLocation 失败（把 location.json 占成非空目录，在 Windows 与 Linux root 下均确定失败）时，
	// 源目录所有数据必须完好保留，且目标新建副本已回滚。
	blocker := filepath.Join(defDir, "location.json", "keep")
	if err := os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(home, "new-data")
	if out, code := runCLI(t, nil, "datadir", "set", dst, "--move", "--json"); code == 0 {
		t.Fatalf("location.json 不可写时 datadir set --move 应失败：%s", out)
	}
	if b, err := os.ReadFile(filepath.Join(defDir, "settings.json")); err != nil || !strings.Contains(string(b), "onboardingDone") {
		t.Fatalf("SetLocation 失败后源 settings.json 必须完好：%v %q", err, string(b))
	}
	if b, err := os.ReadFile(filepath.Join(defDir, "keys", "app_ed25519")); err != nil || string(b) != "SSH-KEY-DATA" {
		t.Fatalf("SetLocation 失败后源私钥必须完好：%v %q", err, string(b))
	}
	if _, err := os.Stat(filepath.Join(dst, "settings.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SetLocation 失败后目标副本应已回滚：%v", err)
	}

	// 3. 解除阻塞后 datadir set --move 与 datadir reset --move 均应顺利完成并切换目录
	if err := os.RemoveAll(filepath.Join(defDir, "location.json")); err != nil {
		t.Fatal(err)
	}
	if out, code := runCLI(t, nil, "datadir", "set", dst, "--move", "--json"); code != 0 {
		t.Fatalf("datadir set --move 应成功：%d %s", code, out)
	}
	if !sameDirPath(appdir.Current().Dir, dst) {
		t.Fatalf("切换后数据目录应为 %s，实际 %s", dst, appdir.Current().Dir)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "keys", "app_ed25519")); err != nil || string(b) != "SSH-KEY-DATA" {
		t.Fatalf("搬迁后目标私钥应存在：%v %q", err, string(b))
	}
	if _, err := os.Stat(filepath.Join(defDir, "keys", "app_ed25519")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("搬迁提交后旧位置私钥应已清理：%v", err)
	}

	if out, code := runCLI(t, nil, "datadir", "reset", "--move", "--json"); code != 0 {
		t.Fatalf("datadir reset --move 应成功：%d %s", code, out)
	}
	if !sameDirPath(appdir.Current().Dir, defDir) {
		t.Fatalf("reset 后数据目录应恢复为 %s，实际 %s", defDir, appdir.Current().Dir)
	}
	if b, err := os.ReadFile(filepath.Join(defDir, "keys", "app_ed25519")); err != nil || string(b) != "SSH-KEY-DATA" {
		t.Fatalf("reset --move 后私钥应迁回默认目录：%v %q", err, string(b))
	}
}

// B177: fixMovedKeys 同步重写 ferry.yaml（含 jump.identityFile）、项目 local.json（桌面项目与纯 CLI 项目）
// 及 connections.yaml 中指向旧 keys/ 目录的私钥路径，且 datadir set/reset --move 自动调用 fixMovedKeys。
func TestB177FixMovedKeysUpdatesLocalJSONJumpAndConnectionsOnDatadirMove(t *testing.T) {
	home, defDir := setupIsolatedDataDir(t)
	oldKeys := filepath.Join(defDir, "keys")
	if err := os.MkdirAll(oldKeys, 0o700); err != nil {
		t.Fatal(err)
	}
	externalKey := filepath.Join(home, "outside", "keep_ed25519")
	if err := os.MkdirAll(filepath.Dir(externalKey), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(oldKeys, "proj-prod_ed25519"),
		filepath.Join(oldKeys, "proj-jump_ed25519"),
		filepath.Join(oldKeys, "local-prod_ed25519"),
		filepath.Join(oldKeys, "local-jump_ed25519"),
		filepath.Join(oldKeys, "cli-api_ed25519"),
		filepath.Join(oldKeys, "cli-jump_ed25519"),
		filepath.Join(oldKeys, "conn-main_ed25519"),
		filepath.Join(oldKeys, "conn-jump_ed25519"),
		externalKey,
	} {
		if err := os.WriteFile(p, []byte("DUMMY-KEY"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 桌面项目 ferry.yaml（含主私钥、跳板机私钥与保留注释）+ local.json
	projDir := filepath.Join(home, "workspace", "demo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(projDir, "ferry.yaml")
	yamlText := fmt.Sprintf(`# keep-comment
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.10
    user: deploy
    root: /opt/demo
    runAs: demo
    identityFile: '%s'
    jump:
      host: 10.0.0.1
      user: bastion
      identityFile: '%s'
  other:
    host: 10.0.0.11
    user: deploy
    root: /opt/demo
    runAs: demo
    identityFile: '%s'
apps:
  - name: web
    type: static
    artifact:
      path: dist
`,
		filepath.ToSlash(filepath.Join(oldKeys, "proj-prod_ed25519")),
		filepath.ToSlash(filepath.Join(oldKeys, "proj-jump_ed25519")),
		filepath.ToSlash(externalKey),
	)
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgFile, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("加载测试配置失败：%v", err)
	}
	if err := config.WriteLocal(cfgFile, &config.Local{
		Targets: map[string]*config.LocalTarget{
			"prod": {
				Auth:         "key",
				IdentityFile: filepath.Join(oldKeys, "local-prod_ed25519"),
				Jump: &config.JumpSpec{
					Host:         "10.0.0.2",
					User:         "ops",
					IdentityFile: filepath.Join(oldKeys, "local-jump_ed25519"),
				},
			},
			"other": {
				Auth:         "key",
				IdentityFile: externalKey,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 注册桌面项目到 settings.json
	st, err := settings.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Desktop.Projects = []settings.Project{{Name: "demo", Path: cfgPath}}
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	// 2. 未注册在桌面项目列表里的纯 CLI 项目 local.json
	cliLocalPath := filepath.Join(defDir, "projects", "clionly-deadbeef", "local.json")
	if err := os.MkdirAll(filepath.Dir(cliLocalPath), 0o700); err != nil {
		t.Fatal(err)
	}
	cliLocalRaw, _ := json.MarshalIndent(&config.Local{
		Targets: map[string]*config.LocalTarget{
			"api": {
				Auth:         "key",
				IdentityFile: filepath.Join(oldKeys, "cli-api_ed25519"),
				Jump: &config.JumpSpec{
					Host:         "10.0.0.3",
					IdentityFile: filepath.Join(oldKeys, "cli-jump_ed25519"),
				},
			},
		},
	}, "", "  ")
	if err := os.WriteFile(cliLocalPath, append(cliLocalRaw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. connections.yaml（含主私钥与跳板机私钥）
	cf := &connFile{
		Version: 1,
		Kind:    config.KindConnections,
		Targets: map[string]*connTarget{
			"box1": {
				Title:        "Box 1",
				Host:         "10.0.0.20",
				Port:         22,
				User:         "root",
				Auth:         "key",
				IdentityFile: filepath.ToSlash(filepath.Join(oldKeys, "conn-main_ed25519")),
				Jump: &config.JumpSpec{
					Host:         "10.0.0.21",
					User:         "jump",
					IdentityFile: filepath.ToSlash(filepath.Join(oldKeys, "conn-jump_ed25519")),
				},
			},
			"box2": {
				Title:        "Box 2",
				Host:         "10.0.0.22",
				Port:         22,
				User:         "root",
				Auth:         "key",
				IdentityFile: filepath.ToSlash(externalKey),
			},
		},
	}
	if err := writeConnections(cf); err != nil {
		t.Fatal(err)
	}

	// 执行 datadir set <dst> --move
	dst := filepath.Join(home, "moved-data")
	if out, code := runCLI(t, nil, "datadir", "set", dst, "--move", "--json"); code != 0 {
		t.Fatalf("datadir set --move 失败：%d %s", code, out)
	}
	newKeys := filepath.Join(dst, "keys")
	wantSlash := func(name string) string { return filepath.ToSlash(filepath.Join(newKeys, name)) }

	// 验证 ferry.yaml 主私钥、jump 私钥均已重写且注释保留、外部私钥不动
	rawYAML, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawYAML), "# keep-comment") {
		t.Fatalf("ferry.yaml 注释不应丢失：%s", rawYAML)
	}
	reloaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("重写后 ferry.yaml 校验失败：%v", err)
	}
	if reloaded.Targets["prod"].IdentityFile != wantSlash("proj-prod_ed25519") {
		t.Fatalf("ferry.yaml prod.identityFile=%q，期望 %q", reloaded.Targets["prod"].IdentityFile, wantSlash("proj-prod_ed25519"))
	}
	if reloaded.Targets["prod"].Jump == nil || reloaded.Targets["prod"].Jump.IdentityFile != wantSlash("proj-jump_ed25519") {
		t.Fatalf("ferry.yaml prod.jump.identityFile=%+v，期望 %q", reloaded.Targets["prod"].Jump, wantSlash("proj-jump_ed25519"))
	}
	if reloaded.Targets["other"].IdentityFile != filepath.ToSlash(externalKey) {
		t.Fatalf("外部私钥路径不应被改写：%q", reloaded.Targets["other"].IdentityFile)
	}

	// 验证桌面项目 local.json（含 jump.identityFile）已重写且外部私钥不动
	gotLocal, err := config.ReadLocal(reloaded.Project, reloaded.Path)
	if err != nil {
		t.Fatal(err)
	}
	if gotLocal.Targets["prod"].IdentityFile != wantSlash("local-prod_ed25519") {
		t.Fatalf("local.json prod.identityFile=%q，期望 %q", gotLocal.Targets["prod"].IdentityFile, wantSlash("local-prod_ed25519"))
	}
	if gotLocal.Targets["prod"].Jump == nil || gotLocal.Targets["prod"].Jump.IdentityFile != wantSlash("local-jump_ed25519") {
		t.Fatalf("local.json prod.jump.identityFile=%+v，期望 %q", gotLocal.Targets["prod"].Jump, wantSlash("local-jump_ed25519"))
	}
	if gotLocal.Targets["other"].IdentityFile != externalKey {
		t.Fatalf("local.json 外部私钥路径不应被改写：%q", gotLocal.Targets["other"].IdentityFile)
	}

	// 验证纯 CLI 项目 local.json 也已同步重写
	movedCLILocal := filepath.Join(dst, "projects", "clionly-deadbeef", "local.json")
	cliBytes, err := os.ReadFile(movedCLILocal)
	if err != nil {
		t.Fatalf("读取迁后的纯 CLI local.json 失败：%v", err)
	}
	var gotCLI config.Local
	if err := json.Unmarshal(cliBytes, &gotCLI); err != nil {
		t.Fatal(err)
	}
	if gotCLI.Targets["api"].IdentityFile != wantSlash("cli-api_ed25519") {
		t.Fatalf("纯 CLI local.json api.identityFile=%q，期望 %q", gotCLI.Targets["api"].IdentityFile, wantSlash("cli-api_ed25519"))
	}
	if gotCLI.Targets["api"].Jump == nil || gotCLI.Targets["api"].Jump.IdentityFile != wantSlash("cli-jump_ed25519") {
		t.Fatalf("纯 CLI local.json api.jump.identityFile=%+v，期望 %q", gotCLI.Targets["api"].Jump, wantSlash("cli-jump_ed25519"))
	}

	// 验证 connections.yaml 也已同步重写且外部私钥不动
	gotConns, err := readConnections()
	if err != nil {
		t.Fatal(err)
	}
	if gotConns.Targets["box1"].IdentityFile != wantSlash("conn-main_ed25519") {
		t.Fatalf("connections.yaml box1.identityFile=%q，期望 %q", gotConns.Targets["box1"].IdentityFile, wantSlash("conn-main_ed25519"))
	}
	if gotConns.Targets["box1"].Jump == nil || gotConns.Targets["box1"].Jump.IdentityFile != wantSlash("conn-jump_ed25519") {
		t.Fatalf("connections.yaml box1.jump.identityFile=%+v，期望 %q", gotConns.Targets["box1"].Jump, wantSlash("conn-jump_ed25519"))
	}
	if gotConns.Targets["box2"].IdentityFile != filepath.ToSlash(externalKey) {
		t.Fatalf("connections.yaml 外部私钥不应改写：%q", gotConns.Targets["box2"].IdentityFile)
	}

	// 再执行 datadir reset --move 迁回默认目录，确认所有路径再次正确跟回
	if out, code := runCLI(t, nil, "datadir", "reset", "--move", "--json"); code != 0 {
		t.Fatalf("datadir reset --move 失败：%d %s", code, out)
	}
	backLocal, err := config.ReadLocal(reloaded.Project, reloaded.Path)
	if err != nil {
		t.Fatal(err)
	}
	wantBack := filepath.ToSlash(filepath.Join(defDir, "keys", "local-prod_ed25519"))
	if backLocal.Targets["prod"].IdentityFile != wantBack {
		t.Fatalf("reset --move 后 local.json 未迁回默认 keys：%q，期望 %q", backLocal.Targets["prod"].IdentityFile, wantBack)
	}
}

// B171: Redis 与 MongoDB 写操作脱敏审计摘要及错误脱敏（单元测试 + 端到端伪 Redis CLI 测试）。
func TestB171RedisAndMongoAuditRedaction(t *testing.T) {
	secrets := []string{
		"SUPER_SECRET_TOKEN_99",
		"S3CR3T_REDIS_PASS",
		"ACL_SECRET_PW",
		"AUTH_SECRET_PW",
		"HASH_PASS_VALUE",
		"alice@secret.example",
		"MSET_SECRET_1",
		"MSET_SECRET_2",
		"LUA_SECRET_BODY",
		"EDIT_SECRET_VAL",
		"EDIT_ORIG_VAL",
		"STREAM_SECRET_VAL",
		"DOC_SECRET_SSN",
		"FILTER_SECRET_TOK",
		"UPDATE_SECRET_PWD",
		"INSERTED_SECRET_ID",
		"AI_MONGO_SECRET",
	}

	summaries := []string{
		redisCommandAuditSummary(`SET session:token "SUPER_SECRET_TOKEN_99" EX 60`),
		redisCommandAuditSummary(`CONFIG SET requirepass "S3CR3T_REDIS_PASS"`),
		redisCommandAuditSummary(`ACL SETUSER ops on >ACL_SECRET_PW ~* +@all`),
		redisCommandAuditSummary(`AUTH "AUTH_SECRET_PW"`),
		redisCommandAuditSummary(`HSET user:1 password HASH_PASS_VALUE email alice@secret.example`),
		redisCommandAuditSummary(`MSET k1 MSET_SECRET_1 k2 MSET_SECRET_2`),
		redisCommandAuditSummary(`EVAL "return redis.call('SET','k','LUA_SECRET_BODY')" 0`),
		redisCommandAuditSummary(`SET bad "unclosed SUPER_SECRET_TOKEN_99`),
		redisBatchAuditSummary([]string{
			`SET session:token SUPER_SECRET_TOKEN_99`,
			`HSET user:1 password HASH_PASS_VALUE`,
		}),
		redisEditAuditSummary(dbx.RedisEdit{
			Op:    "hset",
			Key:   dbx.RStr{T: "user:1"},
			Field: dbx.RStr{T: "password"},
			Orig:  &dbx.RStr{T: "EDIT_ORIG_VAL"},
			Value: "EDIT_SECRET_VAL",
		}),
		redisEditAuditSummary(dbx.RedisEdit{
			Op:    "xadd",
			Key:   dbx.RStr{T: "events"},
			Pairs: []string{"token", "STREAM_SECRET_VAL", "email", "alice@secret.example"},
		}),
		mongoWriteAuditSummary("users", dbx.MongoWriteReq{
			Op:       "insert",
			Document: `{"email":"alice@secret.example","ssn":"DOC_SECRET_SSN"}`,
		}, &dbx.MongoWriteResult{Op: "insert", InsertedID: "INSERTED_SECRET_ID"}),
		mongoWriteAuditSummary("users", dbx.MongoWriteReq{
			Op:     "update",
			Filter: `{"token":"FILTER_SECRET_TOK"}`,
			Update: `{"$set":{"password":"UPDATE_SECRET_PWD","role":"admin"}}`,
		}, &dbx.MongoWriteResult{Op: "update", Matched: 1, Modified: 1}),
		mongoBatchAuditSummary([]string{
			`{"operation":"insertOne","collection":"users","document":{"secret":"AI_MONGO_SECRET","name":"a"}}`,
			`{"operation":"updateMany","collection":"users","filter":{"token":"FILTER_SECRET_TOK"},"changes":{"password":"UPDATE_SECRET_PWD"}}`,
			`{"broken": "AI_MONGO_SECRET"`,
		}),
	}

	joined := strings.Join(summaries, "\n---\n")
	for _, s := range secrets {
		if strings.Contains(joined, s) {
			t.Fatalf("脱敏审计摘要泄漏了敏感内容 %q：\n%s", s, joined)
		}
	}
	// 确认结构化关键元信息（命令名、键名、集合名、字段数）仍清晰可读
	if !strings.Contains(summaries[0], "SET key=session:token args=4") {
		t.Fatalf("SET 摘要不符：%q", summaries[0])
	}
	if summaries[1] != "CONFIG SET args=2" {
		t.Fatalf("CONFIG SET 摘要不应带参数或哈希：%q", summaries[1])
	}
	if summaries[2] != "ACL SETUSER args=5" {
		t.Fatalf("ACL SETUSER 摘要不应带参数或哈希：%q", summaries[2])
	}
	if summaries[3] != "AUTH args=1" {
		t.Fatalf("AUTH 摘要不应带参数或哈希：%q", summaries[3])
	}
	if !strings.Contains(summaries[9], "redis hset key=user:1 fields=1") {
		t.Fatalf("redis-edit 摘要不符：%q", summaries[9])
	}
	if !strings.Contains(summaries[11], "mongo insert collection=users docFields=2 inserted=1") {
		t.Fatalf("mongo insert 摘要不符：%q", summaries[11])
	}
	if !strings.Contains(summaries[12], "mongo update collection=users filterFields=1 updateFields=2 matched=1 modified=1") {
		t.Fatalf("mongo update 摘要不符：%q", summaries[12])
	}
	if !strings.Contains(summaries[13], "#1 insertOne collection=users docFields=2") {
		t.Fatalf("mongo ai-exec 摘要不符：%q", summaries[13])
	}

	// 错误脱敏覆盖 SQL / Redis / MongoDB
	if got := sanitizeAuditDBError(dbx.Redis).Error(); !strings.Contains(got, "Redis 操作失败") {
		t.Fatalf("Redis 错误脱敏不符：%q", got)
	}
	if got := sanitizeAuditDBError(dbx.MongoDB).Error(); !strings.Contains(got, "MongoDB 操作失败") {
		t.Fatalf("MongoDB 错误脱敏不符：%q", got)
	}
	if got := sanitizeAuditDBError(dbx.MySQL).Error(); !strings.Contains(got, "SQL 操作失败") {
		t.Fatalf("SQL 错误脱敏不符：%q", got)
	}
}

// startFakeRedisServer 启动本地最小 RESP2 服务端，验证 cmd/ferry/db.go 的 Redis 写操作与报错审计脱敏。
func startFakeRedisServer(t *testing.T) (host string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleFakeRedisConn(conn)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func handleFakeRedisConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	inTx := false
	txCount := 0
	for {
		args, err := readRESPArray(r)
		if err != nil || len(args) == 0 {
			return
		}
		cmd := strings.ToUpper(args[0])
		if inTx && cmd != "EXEC" && cmd != "DISCARD" {
			txCount++
			_, _ = conn.Write([]byte("+QUEUED\r\n"))
			continue
		}
		switch cmd {
		case "HELLO":
			_, _ = conn.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
		case "INFO":
			body := "# Server\r\nredis_version:7.2.0\r\n"
			_, _ = fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(body), body)
		case "PING":
			_, _ = conn.Write([]byte("+PONG\r\n"))
		case "SELECT":
			_, _ = conn.Write([]byte("+OK\r\n"))
		case "COMMAND":
			// COMMAND INFO <cmd>: 返回非 readonly 标记（标记为 write 命令）
			_, _ = conn.Write([]byte("*1\r\n*3\r\n$3\r\nset\r\n:-3\r\n*1\r\n+write\r\n"))
		case "MULTI":
			inTx = true
			txCount = 0
			_, _ = conn.Write([]byte("+OK\r\n"))
		case "EXEC":
			inTx = false
			_, _ = fmt.Fprintf(conn, "*%d\r\n", txCount)
			for i := 0; i < txCount; i++ {
				_, _ = conn.Write([]byte("+OK\r\n"))
			}
		case "DISCARD":
			inTx = false
			txCount = 0
			_, _ = conn.Write([]byte("+OK\r\n"))
		case "CONFIG":
			// 模拟服务端把敏感口令原样回显在错误文本中
			_, _ = conn.Write([]byte("-ERR invalid config value TOPSECRET_CONFIG_PW for requirepass\r\n"))
		case "TYPE":
			_, _ = conn.Write([]byte("+string\r\n"))
		case "PTTL", "TTL":
			_, _ = conn.Write([]byte(":-1\r\n"))
		case "SET":
			_, _ = conn.Write([]byte("+OK\r\n"))
		default:
			_, _ = conn.Write([]byte("+OK\r\n"))
		}
	}
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, errors.New("bad resp array")
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		if !strings.HasPrefix(hdr, "$") {
			return nil, errors.New("bad resp bulk")
		}
		sz, err := strconv.Atoi(hdr[1:])
		if err != nil || sz < 0 {
			return nil, errors.New("bad resp bulk len")
		}
		buf := make([]byte, sz+2)
		if _, err := r.Read(buf[:0]); err != nil {
			return nil, err
		}
		read := 0
		for read < len(buf) {
			k, rerr := r.Read(buf[read:])
			if rerr != nil {
				return nil, rerr
			}
			read += k
		}
		out = append(out, string(buf[:sz]))
	}
	return out, nil
}

func TestB171RedisCLIEndToEndAuditRedaction(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(func() {
		dbx.Default.InvalidateAll()
		appdir.Reset()
	})
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)

	host, port := startFakeRedisServer(t)
	cn, err := dbx.Save(dbx.Conn{
		Name:    "Redis Audit",
		Kind:    dbx.Redis,
		Host:    host,
		Port:    port,
		AI:      true,
		AIWrite: true,
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	runServedDB := func(reqJSON string, args ...string) (string, int) {
		t.Helper()
		var out, errb bytes.Buffer
		getenv := func(k string) string {
			if k == "FERRY_DB_REQ" {
				return reqJSON
			}
			return os.Getenv(k)
		}
		code := run(args, &cliIO{ctx: context.Background(), stdout: &out, stderr: &errb, getenv: getenv, served: true})
		return out.String() + errb.String(), code
	}

	// 1. redis-cmd 写入敏感令牌
	out, code := runServedDB(`{"line":"SET session:token TOPSECRET_CMD_VAL"}`, "db", "redis-cmd", cn.ID, "0", "--json")
	if code != 0 {
		t.Fatalf("redis-cmd SET 失败：%d %s", code, out)
	}

	// 2. redis-cmd CONFIG SET 触发含敏感值回显的 Redis 错误
	out, code = runServedDB(`{"line":"CONFIG SET requirepass TOPSECRET_CONFIG_PW","confirm":true}`, "db", "redis-cmd", cn.ID, "0", "--json")
	if code != 0 {
		t.Fatalf("redis-cmd CONFIG SET 返回意外退出码：%d %s", code, out)
	}
	// 调用方本身仍应看到服务器原始错误回复，方便排障
	if !strings.Contains(out, "TOPSECRET_CONFIG_PW") {
		t.Fatalf("调用方返回中应保留原始执行结果，实际：%s", out)
	}

	// 3. redis-edit 写入敏感值
	out, code = runServedDB(`{"edit":{"op":"set","key":{"t":"api:secret"},"value":"TOPSECRET_EDIT_VAL"}}`, "db", "redis-edit", cn.ID, "0", "--json")
	if code != 0 {
		t.Fatalf("redis-edit 失败：%d %s", code, out)
	}

	// 4. ai-exec 批量写入敏感值
	aiPayload, _ := json.Marshal(dbReq{DBCheck: cn.ApprovalKey(), Stmts: []string{"SET tok:1 TOPSECRET_AI_VAL"}})
	out, code = runServedDB(string(aiPayload), "db", "ai-exec", cn.ID, "0", "--json")
	if code != 0 {
		t.Fatalf("ai-exec 失败：%d %s", code, out)
	}

	// 检查落盘的 audit.jsonl：必须存在 4 条 redis-exec 审计，且绝不包含任何明文敏感值或原始报错回显
	rawAudit, err := os.ReadFile(filepath.Join(home, "audit.jsonl"))
	if err != nil {
		t.Fatalf("读取 audit.jsonl 失败：%v", err)
	}
	auditText := string(rawAudit)
	for _, secretVal := range []string{"TOPSECRET_CMD_VAL", "TOPSECRET_CONFIG_PW", "requirepass", "TOPSECRET_EDIT_VAL", "TOPSECRET_AI_VAL"} {
		if strings.Contains(auditText, secretVal) {
			t.Fatalf("audit.jsonl 泄漏了敏感内容 %q：\n%s", secretVal, auditText)
		}
	}
	entries, err := engine.LocalAuditLog(proto.AuditQuery{Kind: "redis-exec"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("期望 4 条 redis-exec 审计记录，实际 %d：%+v", len(entries), entries)
	}
	foundConfigErr := false
	for _, e := range entries {
		if strings.Contains(e.Detail, "CONFIG SET args=2") {
			foundConfigErr = true
			if e.Result != "failed" || e.Error != "Redis 操作失败，详见本次执行结果" {
				t.Fatalf("CONFIG SET 失败审计应使用脱敏错误：%#v", e)
			}
		}
	}
	if !foundConfigErr {
		t.Fatalf("未找到脱敏后的 CONFIG SET 审计记录：%+v", entries)
	}
}

// B175: ferry notify save 支持为 email 渠道保存 smtp:// 与 smtps:// 地址，并与 settings/transaction.go 校验一致。
func TestB175NotifySaveAllowsSMTPForEmailChannels(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	t.Setenv("FERRY_KEYRING_SERVICE", "ferry-b175-notify-test")
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)

	st, err := settings.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Notify.Channels = []settings.NotifyChannel{
		{ID: "mail1", Kind: "email", Name: "运维邮件"},
		{ID: "ding1", Kind: "dingtalk", Name: "钉钉群"},
	}
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	// email 渠道允许 smtps:// 与 smtp://
	for _, url := range []string{
		"smtps://user:pass@smtp.example.com:465?to=ops@example.com",
		"smtp://user:pass@smtp.example.com:587?to=ops@example.com",
	} {
		out, code := runCLI(t, map[string]string{"FERRY_SECRET_VALUE": url}, "notify", "save", "mail1", "--json")
		if code != 0 {
			t.Fatalf("email 渠道保存 %q 应成功：%d %s", url, code, out)
		}
		got, ok, err := secret.Get(secret.NotifyURLAccount("mail1"))
		if err != nil || !ok || got != url {
			t.Fatalf("读取已保存的邮件通知地址失败：ok=%v err=%v got=%q", ok, err, got)
		}
	}

	// email 渠道应拒绝 https://
	if out, code := runCLI(t, map[string]string{"FERRY_SECRET_VALUE": "https://hooks.example.com/abc"}, "notify", "save", "mail1", "--json"); code == 0 || !strings.Contains(out, "smtp://") {
		t.Fatalf("email 渠道应拒绝 https://：%d %s", code, out)
	}

	// Webhook 渠道（如 dingtalk）应拒绝 smtp://、接受 https://
	if out, code := runCLI(t, map[string]string{"FERRY_SECRET_VALUE": "smtps://user:pass@smtp.example.com:465"}, "notify", "save", "ding1", "--json"); code == 0 || !strings.Contains(out, "https://") {
		t.Fatalf("dingtalk 渠道应拒绝 smtps://：%d %s", code, out)
	}
	if out, code := runCLI(t, map[string]string{"FERRY_SECRET_VALUE": "https://oapi.dingtalk.com/robot/send?access_token=demo"}, "notify", "save", "ding1", "--json"); code != 0 {
		t.Fatalf("dingtalk 渠道保存 https:// 应成功：%d %s", code, out)
	}

	// 未知 ID（尚未写进 settings.json）同时允许 http(s):// 与 smtp(s)://，但拒绝非法协议
	if out, code := runCLI(t, map[string]string{"FERRY_SECRET_VALUE": "smtps://u:p@mail.example.com:465"}, "notify", "save", "unlisted", "--json"); code != 0 {
		t.Fatalf("未知渠道保存 smtps:// 应成功：%d %s", code, out)
	}
	if out, code := runCLI(t, map[string]string{"FERRY_SECRET_VALUE": "ftp://example.com"}, "notify", "save", "unlisted", "--json"); code == 0 {
		t.Fatalf("未知渠道保存 ftp:// 应拒绝：%s", out)
	}

	// --sign 保存加签密钥不受协议前缀限制
	if out, code := runCLI(t, map[string]string{"FERRY_SECRET_VALUE": "SEC-raw-sign-key"}, "notify", "save", "ding1", "--sign", "--json"); code != 0 {
		t.Fatalf("--sign 保存加签密钥应成功：%d %s", code, out)
	}
}

// B176: connection save 归一化默认端口（22）与默认用户（root），编辑保存旧记录绝不静默丢弃已固定 hostKey。
func TestB176ConnectionSavePreservesHostKeyAcrossDefaultPortAndUser(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	// 构造省略默认 port(0) 与默认 user("") 且已固定 hostKey 的旧连接记录
	const pinnedKey = "SHA256:pinnedLegacyHostKeyFingerprint123456"
	cf := &connFile{
		Version: 1,
		Kind:    config.KindConnections,
		Targets: map[string]*connTarget{
			"legacy": {
				Title:   "旧服务器",
				Host:    "10.0.0.88",
				Port:    0,
				User:    "",
				Auth:    "key",
				HostKey: pinnedKey,
			},
		},
	}
	if err := writeConnections(cf); err != nil {
		t.Fatal(err)
	}

	// 1. 桌面端编辑仅修改标题并回传归一化后的 port:22、user:"root"（不含 hostKey）
	out, code := runCLI(t, map[string]string{
		"FERRY_CONNECTION_VALUE": `{"name":"legacy","title":"改个标题","host":"10.0.0.88","port":22,"user":"root","auth":"key"}`,
	}, "connection", "save", "--json")
	if code != 0 {
		t.Fatalf("保存编辑后的连接失败：%d %s", code, out)
	}
	after, err := readConnections()
	if err != nil {
		t.Fatal(err)
	}
	if after.Targets["legacy"].HostKey != pinnedKey {
		t.Fatalf("编辑旧连接（0->22, \"\"->root）后已固定的 hostKey 被意外清空：%q", after.Targets["legacy"].HostKey)
	}

	// 2. 反向：已存 port:22、user:"root" 的记录通过 CLI 省略 port/user 保存时也必须保留 hostKey
	out, code = runCLI(t, map[string]string{
		"FERRY_CONNECTION_VALUE": `{"name":"legacy","title":"CLI编辑","host":"10.0.0.88","auth":"key"}`,
	}, "connection", "save", "--json")
	if code != 0 {
		t.Fatalf("CLI 保存连接失败：%d %s", code, out)
	}
	after, err = readConnections()
	if err != nil {
		t.Fatal(err)
	}
	if after.Targets["legacy"].HostKey != pinnedKey {
		t.Fatalf("反向编辑（22->0, root->\"\"）后 hostKey 不应被清空：%q", after.Targets["legacy"].HostKey)
	}

	// 3. 当真正修改端口、用户或主机时，hostKey 必须清空重新核验
	for _, payload := range []string{
		`{"name":"legacy","title":"换端口","host":"10.0.0.88","port":2222,"user":"root","auth":"key"}`,
		`{"name":"legacy","title":"换用户","host":"10.0.0.88","port":22,"user":"deploy","auth":"key"}`,
		`{"name":"legacy","title":"换主机","host":"10.0.0.99","port":22,"user":"root","auth":"key"}`,
	} {
		// 先恢复 pinnedKey
		cf.Targets["legacy"].HostKey = pinnedKey
		if err := writeConnections(cf); err != nil {
			t.Fatal(err)
		}
		out, code := runCLI(t, map[string]string{"FERRY_CONNECTION_VALUE": payload}, "connection", "save", "--json")
		if code != 0 {
			t.Fatalf("保存变更端点失败：%d %s", code, out)
		}
		got, err := readConnections()
		if err != nil {
			t.Fatal(err)
		}
		if got.Targets["legacy"].HostKey != "" {
			t.Fatalf("修改连接端点（%s）后旧 hostKey 应清空，实际保留了 %q", payload, got.Targets["legacy"].HostKey)
		}
	}
}

// B181: runMultiTargets 并发子 goroutine 捕获 panic 并转为目标错误，不击穿进程也不泄漏信号量。
func TestB181RunMultiTargetsRecoversPanic(t *testing.T) {
	// limit=1 配合多个 panic 与正常目标，若信号量未释放会直接死锁
	targets := []string{"boom-1", "ok-1", "boom-2", "ok-2"}
	results := runMultiTargets(targets, 1, func(target string) (string, error) {
		if strings.HasPrefix(target, "boom-") {
			panic("simulated crash on " + target)
		}
		return "done:" + target, nil
	})
	if len(results) != len(targets) {
		t.Fatalf("结果数量不符：%d", len(results))
	}
	for i, target := range targets {
		r := results[i]
		if r.Target != target {
			t.Fatalf("results[%d].Target=%q，期望 %q", i, r.Target, target)
		}
		if strings.HasPrefix(target, "boom-") {
			if r.OK || !strings.Contains(r.Error, "出现内部错误") || !strings.Contains(r.Error, "simulated crash on "+target) {
				t.Fatalf("panic 目标 %s 应返回内部错误结果：%+v", target, r)
			}
		} else {
			if !r.OK || r.Data != "done:"+target || r.Error != "" {
				t.Fatalf("正常目标 %s 应不受相邻目标 panic 影响：%+v", target, r)
			}
		}
	}
}

// B182: streamAuditCSV 对可能触发电子表格公式注入的单元格做安全中和，并保留正常时间戳与纯负数格式。
func TestB182StreamAuditCSVNeutralizesFormulaInjection(t *testing.T) {
	at := time.Date(2026, 12, 28, 20, 30, 45, 0, time.Local)
	entries := []proto.AuditEntry{
		{
			Time:     at,
			Actor:    `=HYPERLINK("http://evil.example","click")`,
			Project:  `+cmd|' /C calc'!A0`,
			Target:   `-2+3+cmd|' /C calc'!A0`,
			Kind:     "file-save",
			Object:   `@SUM(1+1)*cmd|' /C calc'!A0`,
			Detail:   "\t=1+1",
			Result:   "failed",
			Error:    "\r=1+1",
			Session:  "   =1+1",
			RecordID: "\n+1+1",
			Source:   "-bash",
		},
		{
			Time:     at,
			Actor:    "Alice",
			Project:  "demo",
			Target:   "prod",
			Kind:     "deploy",
			Object:   "/opt/app/release.jar",
			Detail:   "-42",
			Result:   "ok",
			Error:    "",
			Session:  "-3.14",
			RecordID: "rec-1",
			Source:   "agent",
		},
	}

	outPath := filepath.Join(t.TempDir(), "audit-safe.csv")
	if err := writeAuditCSV(context.Background(), outPath, entries); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, []byte("\ufeff")) {
		t.Fatalf("导出 CSV 应保留 UTF-8 BOM")
	}
	rows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\ufeff")))).ReadAll()
	if err != nil || len(rows) != 3 {
		t.Fatalf("解析 CSV 失败：len=%d err=%v", len(rows), err)
	}

	wantRow1 := []string{
		at.Format("2006-01-02 15:04:05"),
		`'=HYPERLINK("http://evil.example","click")`,
		`'+cmd|' /C calc'!A0`,
		`'-2+3+cmd|' /C calc'!A0`,
		"保存文件",
		`'@SUM(1+1)*cmd|' /C calc'!A0`,
		"'\t=1+1",
		"失败",
		"'\r=1+1",
		"'   =1+1",
		"'\n+1+1",
		"'-bash",
	}
	for i, want := range wantRow1 {
		if rows[1][i] != want {
			t.Errorf("row1[%d] = %q，期望 %q", i, rows[1][i], want)
		}
	}

	wantRow2 := []string{
		at.Format("2006-01-02 15:04:05"),
		"Alice",
		"demo",
		"prod",
		"部署",
		"/opt/app/release.jar",
		"-42",
		"成功",
		"",
		"-3.14",
		"rec-1",
		"agent",
	}
	for i, want := range wantRow2 {
		if rows[2][i] != want {
			t.Errorf("row2[%d] = %q，期望 %q", i, rows[2][i], want)
		}
	}

	// 同步验证 auditExportEnvCmd 路径也应用了公式中和
	envOut := filepath.Join(t.TempDir(), "audit-env.csv")
	payload, _ := json.Marshal(entries[:1])
	out, code := runCLI(t, map[string]string{"FERRY_AUDIT_CSV": string(payload)}, "audit", "--from-env", "--out", envOut, "--json")
	if code != 0 {
		t.Fatalf("audit --from-env 失败：%d %s", code, out)
	}
	envRaw, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	envRows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(envRaw, []byte("\ufeff")))).ReadAll()
	if err != nil || len(envRows) != 2 || envRows[1][1] != wantRow1[1] {
		t.Fatalf("audit --from-env 导出未中和公式注入：err=%v rows=%#v", err, envRows)
	}
}

// 验证 B177 路径匹配在 Windows 大小写差异及软链路径下保持一致。
func TestB177RelUnderDirCaseAndSymlink(t *testing.T) {
	base := t.TempDir()
	oldKeys := filepath.Join(base, "OldData", "keys")
	newKeys := filepath.Join(base, "NewData", "keys")
	if err := os.MkdirAll(oldKeys, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(oldKeys, "prod_ed25519")
	if err := os.WriteFile(keyPath, []byte("K"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		upper := strings.ToUpper(keyPath)
		got, ok := rewriteMovedKeyPath(upper, "", oldKeys, newKeys)
		if !ok || !strings.HasSuffix(strings.ToLower(got), "/keys/prod_ed25519") {
			t.Fatalf("Windows 大小写不同时应匹配并重写：ok=%v got=%q", ok, got)
		}
	}
	// 兄弟前缀目录 keys-extra 不得误判为 keys 子路径
	sibling := filepath.Join(base, "OldData", "keys-extra", "prod_ed25519")
	if got, ok := rewriteMovedKeyPath(sibling, "", oldKeys, newKeys); ok {
		t.Fatalf("兄弟前缀目录不应误匹配：got=%q", got)
	}
	// 软链别名场景
	if runtime.GOOS != "windows" {
		alias := filepath.Join(base, "link-old")
		if err := os.Symlink(filepath.Join(base, "OldData"), alias); err != nil {
			t.Fatal(err)
		}
		got, ok := rewriteMovedKeyPath(filepath.Join(alias, "keys", "prod_ed25519"), "", oldKeys, newKeys)
		if !ok || got != filepath.ToSlash(filepath.Join(newKeys, "prod_ed25519")) {
			t.Fatalf("软链路径下应匹配并重写：ok=%v got=%q", ok, got)
		}
	}
}
