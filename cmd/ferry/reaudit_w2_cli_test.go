package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/dbx"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/nginxrt"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/secret"
	"github.com/captain/ferry/internal/settings"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/zalando/go-keyring"
	"golang.org/x/crypto/ssh"
)

// ============================================================================
// R15 [HIGH, B171]: cmd/ferry/db_audit.go 委托到 internal/dbx 导出实现，消除重复漂移
// ============================================================================

func TestR15_DBAuditDelegatesToDBX(t *testing.T) {
	for _, kind := range []string{dbx.Redis, dbx.MongoDB, dbx.Postgres, dbx.MySQL, dbx.SQLite} {
		got := sanitizeAuditDBError(kind)
		want := dbx.SanitizeAuditDBError(kind)
		if got.Error() != want.Error() {
			t.Fatalf("sanitizeAuditDBError(%q) = %q, want %q", kind, got.Error(), want.Error())
		}
	}

	redisCmds := []string{
		`SET session:token "TOP_SECRET_VAL" EX 120`,
		`CONFIG SET requirepass "REDIS_SUPER_PASS"`,
		`ACL SETUSER ops on >ACL_PASS_999 ~* +@all`,
		`AUTH default AUTH_PASS_888`,
		`HELLO 3 AUTH default HELLO_PASS_777`,
		`RENAME old:key new:key`,
		`DEL single:key`,
		`DEL k1 k2 k3`,
		`MSET a secret1 b secret2`,
		`SET "unterminated secret`,
	}
	for _, line := range redisCmds {
		if got, want := redisCommandAuditSummary(line), dbx.RedisCommandAuditSummary(line); got != want {
			t.Fatalf("redisCommandAuditSummary(%q) = %q, want %q", line, got, want)
		}
	}
	if got, want := redisBatchAuditSummary(redisCmds), dbx.RedisBatchAuditSummary(redisCmds); got != want {
		t.Fatalf("redisBatchAuditSummary mismatch:\ngot:  %q\nwant: %q", got, want)
	}

	edits := []dbx.RedisEdit{
		{Op: "hset", Key: dbx.RStr{T: "user:1"}, Field: dbx.RStr{T: "pwd"}, Orig: &dbx.RStr{T: "old"}, Value: "secret"},
		{Op: "del", Keys: []dbx.RStr{{B64: base64.StdEncoding.EncodeToString([]byte{0x00, 0x01, 0xff})}}},
		{Op: "xadd", Key: dbx.RStr{T: "stream:1"}, Pairs: []string{"token", "SECRET_PAIR"}},
	}
	for _, ed := range edits {
		if got, want := redisEditAuditSummary(ed), dbx.RedisEditAuditSummary(ed); got != want {
			t.Fatalf("redisEditAuditSummary(%+v) = %q, want %q", ed, got, want)
		}
	}

	mongoReq := dbx.MongoWriteReq{
		Op:       "update",
		Filter:   `{"token":"SECRET_FILTER"}`,
		Update:   `{"$set":{"password":"SECRET_PW","role":"admin"}}`,
		Document: `{"email":"a@b.com","secret":"SECRET_DOC"}`,
	}
	mongoRes := &dbx.MongoWriteResult{Op: "update", Matched: 1, Modified: 1, InsertedID: "SECRET_ID"}
	if got, want := mongoWriteAuditSummary("users", mongoReq, mongoRes), dbx.MongoWriteAuditSummary("users", mongoReq, mongoRes); got != want {
		t.Fatalf("mongoWriteAuditSummary = %q, want %q", got, want)
	}

	mongoBatch := []string{
		`{"operation":"insertOne","collection":"users","document":{"secret":"SECRET_MONGO_1","name":"alice"}}`,
		`{"operation":"updateMany","collection":"users","filter":{"k":"v"},"changes":{"p":"SECRET_MONGO_2"}}`,
		`{invalid`,
	}
	if got, want := mongoBatchAuditSummary(mongoBatch), dbx.MongoBatchAuditSummary(mongoBatch); got != want {
		t.Fatalf("mongoBatchAuditSummary mismatch:\ngot:  %q\nwant: %q", got, want)
	}
}

// ============================================================================
// R27 [MEDIUM, B170]: CLI ferry runtime import/download --nginx 并发走 nginxrt 锁与原子落盘
// ============================================================================

func TestR27_CLIRuntimeNginxImportAndDownloadConcurrent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	elfPayload := append([]byte("\x7fELF\x02\x01\x01\x00"), bytes.Repeat([]byte("NGINX-R27-BIN"), 256)...)
	sum := sha256.Sum256(elfPayload)
	sumHex := hex.EncodeToString(sum[:])

	// 1. 准备本地待导入 ELF 文件与模拟下载源 HTTP 服务
	srcFile := filepath.Join(t.TempDir(), "nginx-1.30.5-x86_64-linux")
	if err := os.WriteFile(srcFile, elfPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"contents": []nginxrt.Entry{{
					Name:     "nginx",
					Version:  "1.30.5",
					Arch:     "x86_64",
					OS:       "linux",
					Filename: "nginx-1.30.5-x86_64-linux",
					Size:     int64(len(elfPayload)),
					Checksum: "sha256:" + sumHex,
				}},
			})
		case "/nginx-1.30.5-x86_64-linux":
			_, _ = w.Write(elfPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := settings.Settings{Runtime: settings.Runtime{NginxSource: srv.URL}}
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	// 2. 并发执行 ferry runtime import --nginx 与 ferry runtime download --nginx
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var args []string
			if idx%2 == 0 {
				args = []string{"runtime", "import", "--nginx", srcFile, "--json"}
			} else {
				args = []string{"runtime", "download", "--nginx", "1.30", "--arch", "x86_64", "--json"}
			}
			var stdout, stderr bytes.Buffer
			code := run(args, &cliIO{
				ctx:    t.Context(),
				stdout: &stdout,
				stderr: &stderr,
				getenv: os.Getenv,
			})
			if code != 0 {
				errs <- fmt.Errorf("worker %d (%v) failed code=%d stdout=%s stderr=%s", idx, args, code, stdout.String(), stderr.String())
				return
			}
			ev, err := parseLastJSONEvent(stdout.String())
			if err != nil || !ev.OK {
				errs <- fmt.Errorf("worker %d bad json: err=%v ev=%+v stdout=%s", idx, err, ev, stdout.String())
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// 3. 验证 nginx 缓存目录元数据完整且无残留临时文件
	ndir := st.NginxDir()
	list := nginxrt.List(ndir)
	if len(list) != 1 || list[0].ID != "nginx-1.30.5-x86_64" || !strings.EqualFold(list[0].SHA256, sumHex) {
		t.Fatalf("unexpected nginx cache list: %+v", list)
	}
	ents, err := os.ReadDir(ndir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, ".import-") || strings.HasPrefix(name, ".download-") || strings.Contains(name, ".json.tmp-") {
			t.Fatalf("leftover temp file in nginx cache: %s", name)
		}
	}
}

// ============================================================================
// R31 + R32 [MEDIUM, B199/B223]: Go 端 via 上下文透传到 UnknownHostError / NeedError
// ============================================================================

func TestR31R32_AnnotateViaErr(t *testing.T) {
	via := &dbx.Via{Config: "D:/projB/ferry.yaml", Target: "prod"}

	t.Run("nil safety and unrelated error", func(t *testing.T) {
		if got := annotateViaErr(via, nil); got != nil {
			t.Fatalf("expected nil, got %v", got)
		}
		plain := errors.New("plain error")
		if got := annotateViaErr(nil, plain); got != plain {
			t.Fatalf("expected untouched error when via=nil, got %v", got)
		}
		if got := annotateViaErr(via, plain); got != plain {
			t.Fatalf("expected untouched non-SSH error, got %v", got)
		}
	})

	t.Run("UnknownHostError direct and jump host and wrapped", func(t *testing.T) {
		uh := &remote.UnknownHostError{
			Addr:        "10.0.9.9:22",
			Fingerprint: "SHA256:jumpfp",
			KeyType:     "ssh-ed25519",
			JumpLabel:   "bastion",
		}
		wrapped := fmt.Errorf("dial tunnel failed: %w", uh)
		got := annotateViaErr(via, wrapped)
		var out *remote.UnknownHostError
		if !errors.As(got, &out) {
			t.Fatalf("lost UnknownHostError wrapping: %v", got)
		}
		d := out.JSONDetail()
		if d["config"] != via.Config || d["target"] != via.Target || d["jump"] != "bastion" {
			t.Fatalf("UnknownHostError.JSONDetail() = %#v, want config=%q target=%q jump=bastion", d, via.Config, via.Target)
		}
	})

	t.Run("NeedError passphrase and empty target", func(t *testing.T) {
		ne := &secret.NeedError{
			Kind:    secret.KindPassphrase,
			Key:     "/home/ops/.ssh/id_proj_b",
			Account: secret.PassphraseAccount("/home/ops/.ssh/id_proj_b"),
			Env:     secret.PassphraseEnv("/home/ops/.ssh/id_proj_b"),
		}
		wrapped := fmt.Errorf("auth failed: %w", ne)
		got := annotateViaErr(via, wrapped)
		var out *secret.NeedError
		if !errors.As(got, &out) {
			t.Fatalf("lost NeedError wrapping: %v", got)
		}
		d := out.JSONDetail()
		if d["kind"] != "passphrase-required" || d["config"] != via.Config || d["target"] != via.Target {
			t.Fatalf("NeedError.JSONDetail() = %#v, want config=%q target=%q", d, via.Config, via.Target)
		}
	})

	t.Run("never clobbers already-set Config or Target", func(t *testing.T) {
		otherVia := &dbx.Via{Config: "D:/projA/ferry.yaml", Target: "worker"}

		uh := &remote.UnknownHostError{
			Addr:        "10.0.2.2:22",
			Fingerprint: "SHA256:orig",
			Config:      "D:/projB/ferry.yaml",
			Target:      "db-src",
		}
		annotateViaErr(otherVia, uh)
		if uh.Config != "D:/projB/ferry.yaml" || uh.Target != "db-src" {
			t.Fatalf("clobbered UnknownHostError fields: %+v", uh)
		}

		// 跳板机密码错误已自带 bastion 目标名时，仅补 Config 不覆盖 Target
		neJump := &secret.NeedError{
			Kind:    secret.KindPassword,
			Target:  "bastion",
			Account: secret.PasswordAccount("ops", "10.0.9.9", 22),
		}
		annotateViaErr(via, neJump)
		if neJump.Config != via.Config || neJump.Target != "bastion" {
			t.Fatalf("unexpected NeedError jump annotation: %+v", neJump)
		}
		// 再次调用不得覆盖已设置的 Config
		annotateViaErr(otherVia, neJump)
		if neJump.Config != via.Config || neJump.Target != "bastion" {
			t.Fatalf("clobbered already-set NeedError.Config: %+v", neJump)
		}
	})
}

func TestR31R32_CLIDBPropagatesViaConfigAndTargetInErrorDetail(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(func() {
		dbx.Default.InvalidateAll()
		appdir.Reset()
	})
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)

	// 启动本地真实 SSH 测试端口（随机 Ed25519 主机密钥）
	sshAddrA, fpA := startMinimalSSHServer(t)
	sshAddrB, fpB := startMinimalSSHServer(t)
	hostA, portA, _ := net.SplitHostPort(sshAddrA)
	hostB, portB, _ := net.SplitHostPort(sshAddrB)

	// 生成带口令保护的 OpenSSH 私钥（触发真实 KindPassphrase NeedError）
	encKeyPath := filepath.Join(t.TempDir(), "id_ed25519_enc")
	writeEncryptedEd25519Key(t, encKeyPath, "test-passphrase-123")

	// 创建两个跨项目配置，刻意使用同名 target: prod
	dirA := t.TempDir()
	dirB := t.TempDir()
	cfgA := filepath.Join(dirA, "ferry.yaml")
	cfgB := filepath.Join(dirB, "ferry.yaml")
	cfgBPass := filepath.Join(dirB, "ferry-pass.yaml")
	cfgBJump := filepath.Join(dirB, "ferry-jump.yaml")

	writeProjectConfig(t, cfgA, fmt.Sprintf(`version: 1
project: proj-a
targets:
  prod:
    host: %s
    port: %s
    user: root
    root: /opt/proj-a
    runAs: app
    auth: password
apps:
  - name: web
    type: static
    artifact: {path: dist}
`, hostA, portA))

	writeProjectConfig(t, cfgB, fmt.Sprintf(`version: 1
project: proj-b
targets:
  prod:
    host: %s
    port: %s
    user: root
    root: /opt/proj-b
    runAs: app
    auth: password
apps:
  - name: web
    type: static
    artifact: {path: dist}
`, hostB, portB))

	// 带已信任 hostKey + 加密私钥：触发 KindPassphrase NeedError
	writeProjectConfig(t, cfgBPass, fmt.Sprintf(`version: 1
project: proj-b-pass
targets:
  prod:
    host: %s
    port: %s
    user: root
    root: /opt/proj-b
    runAs: app
    hostKey: %q
    auth: key
    identityFile: %q
apps:
  - name: web
    type: static
    artifact: {path: dist}
`, hostB, portB, fpB, filepath.ToSlash(encKeyPath)))

	// 带跳板机（bastion 使用未信任的 sshAddrB）的目标：触发跳板机 UnknownHostError
	writeProjectConfig(t, cfgBJump, fmt.Sprintf(`version: 1
project: proj-b-jump
targets:
  bastion:
    host: %s
    port: %s
    user: jumpuser
    root: /opt/jump
    runAs: jumpuser
    auth: password
  prod:
    host: 127.0.0.1
    port: 1
    user: root
    root: /opt/proj-b
    runAs: app
    hostKey: %q
    auth: password
    jump: bastion
apps:
  - name: web
    type: static
    artifact: {path: dist}
`, hostB, portB, fpA))

	runDBJSON := func(args []string, env map[string]string) (int, cliJSONEvent) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run(append(args, "--json"), &cliIO{
			ctx:    t.Context(),
			stdout: &stdout,
			stderr: &stderr,
			served: true,
			getenv: func(k string) string {
				if v, ok := env[k]; ok {
					return v
				}
				return os.Getenv(k)
			},
		})
		ev, err := parseLastJSONEvent(stdout.String())
		if err != nil {
			t.Fatalf("parse json failed: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
		}
		return code, ev
	}

	// 1) db creds：未信任主机 -> errorDetail 必须携带 config + target
	t.Run("creds unknown-host carries via config and target", func(t *testing.T) {
		reqJSON, _ := json.Marshal(map[string]any{
			"via":  dbx.Via{Config: cfgB, Target: "prod"},
			"cred": engine.DBCredQuery{Kind: "postgres"},
		})
		code, ev := runDBJSON([]string{"db", "creds"}, map[string]string{"FERRY_DB_REQ": string(reqJSON)})
		if code == 0 || ev.OK {
			t.Fatalf("expected failure, got code=%d ev=%+v", code, ev)
		}
		if ev.ErrorDetail["kind"] != "unknown-host" || ev.ErrorDetail["config"] != cfgB || ev.ErrorDetail["target"] != "prod" {
			t.Fatalf("creds errorDetail = %#v, want kind=unknown-host config=%q target=prod", ev.ErrorDetail, cfgB)
		}
	})

	// 2) db creds 跳板机未信任公钥：必须同时带 jump + config + target
	t.Run("jump host unknown-host carries jump and via config and target", func(t *testing.T) {
		reqJSON, _ := json.Marshal(map[string]any{
			"via":  dbx.Via{Config: cfgBJump, Target: "prod"},
			"cred": engine.DBCredQuery{Kind: "postgres"},
		})
		code, ev := runDBJSON([]string{"db", "creds"}, map[string]string{"FERRY_DB_REQ": string(reqJSON)})
		if code == 0 || ev.OK {
			t.Fatalf("expected jump unknown-host failure, got code=%d ev=%+v", code, ev)
		}
		if ev.ErrorDetail["kind"] != "unknown-host" || ev.ErrorDetail["jump"] == "" || ev.ErrorDetail["config"] != cfgBJump || ev.ErrorDetail["target"] != "prod" {
			t.Fatalf("jump errorDetail = %#v, want kind=unknown-host non-empty jump config=%q target=prod", ev.ErrorDetail, cfgBJump)
		}
	})

	// 3) db test：带加密私钥触发 KindPassphrase NeedError，必须携带 config + target
	t.Run("test passphrase-required carries via config and target", func(t *testing.T) {
		connJSON, _ := json.Marshal(dbx.Conn{
			Name: "PG Encrypted Key",
			Kind: dbx.Postgres,
			Host: "127.0.0.1",
			Port: 5432,
			User: "postgres",
			Via:  &dbx.Via{Config: cfgBPass, Target: "prod"},
		})
		code, ev := runDBJSON([]string{"db", "test"}, map[string]string{"FERRY_DB_CONN": string(connJSON)})
		if code == 0 || ev.OK {
			t.Fatalf("expected passphrase-required failure, got code=%d ev=%+v", code, ev)
		}
		if ev.ErrorDetail["kind"] != "passphrase-required" || ev.ErrorDetail["config"] != cfgBPass || ev.ErrorDetail["target"] != "prod" {
			t.Fatalf("passphrase errorDetail = %#v, want kind=passphrase-required config=%q target=prod", ev.ErrorDetail, cfgBPass)
		}
	})

	// 4) db native-plan 跨项目多隧道（worker=projA:prod，src=projB:prod，启用 relay）：
	//    src 隧道先打开并触发 UnknownHostError，必须精准返回 projB 的 config 而非 worker 的 projA！
	t.Run("native-plan src tunnel error carries src via config not worker config", func(t *testing.T) {
		srcConn, err := dbx.Save(dbx.Conn{
			Name: "PG Src B",
			Kind: dbx.Postgres,
			Host: "127.0.0.1",
			Port: 5432,
			User: "postgres",
			Via:  &dbx.Via{Config: cfgB, Target: "prod"},
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		reqJSON, _ := json.Marshal(map[string]any{
			"nativeMigration": map[string]any{
				"worker": dbx.Via{Config: cfgA, Target: "prod"},
				"relay":  true,
				"scope":  "database",
			},
		})
		code, ev := runDBJSON([]string{"db", "native-plan", srcConn.ID, "app", "-c", cfgA}, map[string]string{"FERRY_DB_REQ": string(reqJSON)})
		if code == 0 || ev.OK {
			t.Fatalf("expected src tunnel unknown-host failure, got code=%d ev=%+v", code, ev)
		}
		if ev.ErrorDetail["kind"] != "unknown-host" || ev.ErrorDetail["config"] != cfgB || ev.ErrorDetail["target"] != "prod" {
			t.Fatalf("native-plan src errorDetail = %#v, want config=%q target=prod (not worker %q)", ev.ErrorDetail, cfgB, cfgA)
		}
	})

	// 5) db native-plan 当 src 无需隧道（同主机/直连），worker.DBTransfer 触发 UnknownHostError，必须返回 worker 的 cfgA！
	t.Run("native-plan worker error carries worker via config", func(t *testing.T) {
		srcDirect, err := dbx.Save(dbx.Conn{
			Name: "PG Direct",
			Kind: dbx.Postgres,
			Host: "10.9.9.9",
			Port: 5432,
			User: "postgres",
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		reqJSON, _ := json.Marshal(map[string]any{
			"nativeMigration": map[string]any{
				"worker": dbx.Via{Config: cfgA, Target: "prod"},
				"relay":  false,
				"scope":  "database",
			},
		})
		code, ev := runDBJSON([]string{"db", "native-plan", srcDirect.ID, "app", "-c", cfgA}, map[string]string{"FERRY_DB_REQ": string(reqJSON)})
		if code == 0 || ev.OK {
			t.Fatalf("expected worker unknown-host failure, got code=%d ev=%+v", code, ev)
		}
		if ev.ErrorDetail["kind"] != "unknown-host" || ev.ErrorDetail["config"] != cfgA || ev.ErrorDetail["target"] != "prod" {
			t.Fatalf("native-plan worker errorDetail = %#v, want config=%q target=prod", ev.ErrorDetail, cfgA)
		}
	})

	// 6) db migrate-plan 跨项目同名目标，源库使用加密私钥触发 KindPassphrase NeedError，必须携带 cfgBPass + prod
	t.Run("migrate-plan passphrase error carries failing side via config", func(t *testing.T) {
		srcEnc, err := dbx.Save(dbx.Conn{
			Name: "PG Mig Src",
			Kind: dbx.Postgres,
			Host: "127.0.0.1",
			Port: 5432,
			User: "postgres",
			Via:  &dbx.Via{Config: cfgBPass, Target: "prod"},
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		dstConn, err := dbx.Save(dbx.Conn{
			Name: "PG Mig Dst",
			Kind: dbx.Postgres,
			Host: "127.0.0.1",
			Port: 5432,
			User: "postgres",
			Via:  &dbx.Via{Config: cfgA, Target: "prod"},
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		reqJSON, _ := json.Marshal(map[string]any{
			"migration": map[string]any{
				"targetConn": dstConn.ID,
				"targetDb":   "app_dst",
			},
		})
		code, ev := runDBJSON([]string{"db", "migrate-plan", srcEnc.ID, "app_src"}, map[string]string{"FERRY_DB_REQ": string(reqJSON)})
		if code == 0 || ev.OK {
			t.Fatalf("expected migrate-plan passphrase failure, got code=%d ev=%+v", code, ev)
		}
		if ev.ErrorDetail["kind"] != "passphrase-required" || ev.ErrorDetail["config"] != cfgBPass || ev.ErrorDetail["target"] != "prod" {
			t.Fatalf("migrate-plan errorDetail = %#v, want kind=passphrase-required config=%q target=prod", ev.ErrorDetail, cfgBPass)
		}
	})

	// 7) db estimate 经 OpenAIDB 路径连接未信任 SSH 主机：同样必须携带 via config + target
	t.Run("estimate via OpenAIDB carries via config and target", func(t *testing.T) {
		aiConn, err := dbx.Save(dbx.Conn{
			Name: "PG AI Via",
			Kind: dbx.Postgres,
			Host: "127.0.0.1",
			Port: 5432,
			User: "postgres",
			AI:   true,
			Via:  &dbx.Via{Config: cfgB, Target: "prod"},
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		reqJSON, _ := json.Marshal(map[string]any{
			"stmts": []string{"DELETE FROM users WHERE id = 1"},
		})
		code, ev := runDBJSON([]string{"db", "estimate", aiConn.ID, "app"}, map[string]string{"FERRY_DB_REQ": string(reqJSON)})
		if code == 0 || ev.OK {
			t.Fatalf("expected estimate unknown-host failure, got code=%d ev=%+v", code, ev)
		}
		if ev.ErrorDetail["kind"] != "unknown-host" || ev.ErrorDetail["config"] != cfgB || ev.ErrorDetail["target"] != "prod" {
			t.Fatalf("estimate errorDetail = %#v, want kind=unknown-host config=%q target=prod", ev.ErrorDetail, cfgB)
		}
	})
}

// ============================================================================
// R33 [MEDIUM, B210]: dbReq.Transactional 与 PostgreSQL case "exec" 事务路由及审计回滚
// ============================================================================

func TestR33_DBReqUnmarshalTransactional(t *testing.T) {
	var r1 dbReq
	if err := json.Unmarshal([]byte(`{"stmts":["ALTER TABLE t ADD COLUMN a int"],"transactional":true}`), &r1); err != nil {
		t.Fatal(err)
	}
	if !r1.Transactional || len(r1.Stmts) != 1 {
		t.Fatalf("unexpected dbReq: %+v", r1)
	}
	var r2 dbReq
	if err := json.Unmarshal([]byte(`{"stmts":["ALTER TABLE t ADD COLUMN a int"]}`), &r2); err != nil {
		t.Fatal(err)
	}
	if r2.Transactional {
		t.Fatal("expected Transactional default false")
	}
}

func TestR33_CLIDBExecPostgresTransactional(t *testing.T) {
	runExec := func(t *testing.T, cnID, dbName string, req map[string]any) (int, cliJSONEvent) {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := run([]string{"db", "exec", cnID, dbName, "--json"}, &cliIO{
			ctx:    t.Context(),
			stdout: &stdout,
			stderr: &stderr,
			served: true,
			getenv: func(k string) string {
				if k == "FERRY_DB_REQ" {
					return string(raw)
				}
				return os.Getenv(k)
			},
		})
		ev, err := parseLastJSONEvent(stdout.String())
		if err != nil {
			t.Fatalf("parse json failed: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
		}
		return code, ev
	}

	t.Run("postgres transactional commit succeeds", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("FERRY_HOME", home)
		appdir.Reset()
		t.Cleanup(func() {
			dbx.Default.InvalidateAll()
			appdir.Reset()
		})
		keyring.MockInit()
		t.Cleanup(keyring.MockInit)

		pg := startFakePostgresServer(t, nil)
		cn, err := dbx.Save(dbx.Conn{
			Name: "PG Tx Commit",
			Kind: dbx.Postgres,
			Host: pg.host,
			Port: pg.port,
			User: "postgres",
			TLS:  dbx.TLSOff,
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer dbx.Default.Close(cn.ID)

		stmts := []string{
			`ALTER TABLE "public"."users" ADD COLUMN "bio" text`,
			`CREATE INDEX "idx_users_bio" ON "public"."users" ("bio")`,
		}
		code, ev := runExec(t, cn.ID, "app", map[string]any{
			"stmts":         stmts,
			"transactional": true,
		})
		if code != 0 || !ev.OK {
			t.Fatalf("expected ok, got code=%d ev=%+v", code, ev)
		}
		var data struct {
			Results    []dbx.Result `json:"results"`
			RolledBack *bool        `json:"rolledBack"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.RolledBack == nil || *data.RolledBack {
			t.Fatalf("expected rolledBack=false, got %v", data.RolledBack)
		}
		if len(data.Results) != 2 || data.Results[0].Transaction != "committed" || data.Results[1].Transaction != "committed" {
			t.Fatalf("unexpected results: %+v", data.Results)
		}
		wantSeq := []string{"BEGIN", stmts[0], stmts[1], "COMMIT"}
		if gotSeq := pg.ddlQueries(); strings.Join(gotSeq, "|") != strings.Join(wantSeq, "|") {
			t.Fatalf("unexpected wire SQL sequence:\ngot:  %v\nwant: %v", gotSeq, wantSeq)
		}
		entries, err := engine.LocalAuditLog(proto.AuditQuery{Kind: "db-exec"}, "", "")
		if err != nil || len(entries) != 1 || entries[0].Result != "ok" || !strings.Contains(entries[0].Detail, "tx=committed") {
			t.Fatalf("unexpected commit audit entries: err=%v entries=%+v", err, entries)
		}
	})

	t.Run("postgres transactional mid-batch failure rolls back and audits rollback", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("FERRY_HOME", home)
		appdir.Reset()
		t.Cleanup(func() {
			dbx.Default.InvalidateAll()
			appdir.Reset()
		})
		keyring.MockInit()
		t.Cleanup(keyring.MockInit)

		pg := startFakePostgresServer(t, func(sql string) *pgproto3.ErrorResponse {
			if strings.Contains(sql, "SET NOT NULL") {
				return &pgproto3.ErrorResponse{
					Severity: "ERROR",
					Code:     "23502",
					Message:  `column "email" of relation "users" contains null values (RAW_SECRET_ROW_42)`,
				}
			}
			return nil
		})
		cn, err := dbx.Save(dbx.Conn{
			Name: "PG Tx Rollback",
			Kind: dbx.Postgres,
			Host: pg.host,
			Port: pg.port,
			User: "postgres",
			TLS:  dbx.TLSOff,
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer dbx.Default.Close(cn.ID)

		stmts := []string{
			`ALTER TABLE "public"."users" RENAME COLUMN "old_name" TO "new_name"`,
			`ALTER TABLE "public"."users" ALTER COLUMN "email" SET NOT NULL`,
			`CREATE INDEX "idx_users_email" ON "public"."users" ("email")`,
		}
		code, ev := runExec(t, cn.ID, "app", map[string]any{
			"stmts":         stmts,
			"transactional": true,
		})
		if code != 0 || !ev.OK {
			t.Fatalf("statement-level failure should return results payload with ok=true, got code=%d ev=%+v", code, ev)
		}
		var data struct {
			Results    []dbx.Result `json:"results"`
			RolledBack *bool        `json:"rolledBack"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.RolledBack == nil || !*data.RolledBack {
			t.Fatalf("expected rolledBack=true, got %v (raw=%s)", data.RolledBack, string(ev.Data))
		}
		if len(data.Results) != 2 || data.Results[0].Error != "" || data.Results[1].Error == "" {
			t.Fatalf("unexpected results: %+v", data.Results)
		}
		if data.Results[0].Transaction != "rolled_back" || data.Results[1].Transaction != "rolled_back" {
			t.Fatalf("expected rolled_back tx state on both results: %+v", data.Results)
		}
		wantSeq := []string{"BEGIN", stmts[0], stmts[1], "ROLLBACK"}
		if gotSeq := pg.ddlQueries(); strings.Join(gotSeq, "|") != strings.Join(wantSeq, "|") {
			t.Fatalf("expected BEGIN -> stmt0 -> stmt1 -> ROLLBACK:\ngot:  %v\nwant: %v", gotSeq, wantSeq)
		}

		entries, err := engine.LocalAuditLog(proto.AuditQuery{Kind: "db-exec"}, "", "")
		if err != nil || len(entries) != 1 {
			t.Fatalf("expected 1 audit entry, err=%v entries=%+v", err, entries)
		}
		ae := entries[0]
		if ae.Result != "failed" || ae.Error == "" {
			t.Fatalf("rolled-back exec must be audited as failed: %+v", ae)
		}
		if !strings.HasPrefix(ae.Detail, "事务已回滚；") || !strings.Contains(ae.Detail, "tx=rolled_back") || !strings.Contains(ae.Detail, "#3 skipped") {
			t.Fatalf("audit detail must clearly reflect rollback and skipped stmt: %q", ae.Detail)
		}
		if strings.Contains(ae.Detail, "已提交") || strings.Contains(ae.Detail, "tx=committed") {
			t.Fatalf("audit detail must not claim commit: %q", ae.Detail)
		}
		if strings.Contains(ae.Error, "RAW_SECRET_ROW_42") || strings.Contains(ae.Detail, "RAW_SECRET_ROW_42") {
			t.Fatalf("audit log leaked raw DB error: %+v", ae)
		}
	})

	t.Run("postgres transactional COMMIT failure returns rolledBack with error", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("FERRY_HOME", home)
		appdir.Reset()
		t.Cleanup(func() {
			dbx.Default.InvalidateAll()
			appdir.Reset()
		})
		keyring.MockInit()
		t.Cleanup(keyring.MockInit)

		pg := startFakePostgresServer(t, func(sql string) *pgproto3.ErrorResponse {
			if strings.EqualFold(strings.TrimSpace(sql), "COMMIT") {
				return &pgproto3.ErrorResponse{
					Severity: "ERROR",
					Code:     "23503",
					Message:  "deferred foreign key constraint violated",
				}
			}
			return nil
		})
		cn, err := dbx.Save(dbx.Conn{
			Name: "PG Tx Commit Fail",
			Kind: dbx.Postgres,
			Host: pg.host,
			Port: pg.port,
			User: "postgres",
			TLS:  dbx.TLSOff,
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer dbx.Default.Close(cn.ID)

		stmts := []string{`ALTER TABLE "public"."orders" ADD COLUMN "ref_id" int`}
		code, ev := runExec(t, cn.ID, "app", map[string]any{
			"stmts":         stmts,
			"transactional": true,
		})
		if code == 0 || ev.OK || ev.Error == "" {
			t.Fatalf("expected failure on COMMIT error, got code=%d ev=%+v", code, ev)
		}
		var data struct {
			Results    []dbx.Result `json:"results"`
			RolledBack *bool        `json:"rolledBack"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("expected structured results+rolledBack data on COMMIT error: err=%v raw=%s", err, string(ev.Data))
		}
		if data.RolledBack == nil || !*data.RolledBack || len(data.Results) != 1 || data.Results[0].Transaction != "rolled_back" {
			t.Fatalf("unexpected COMMIT-fail data: %+v", data)
		}
		entries, err := engine.LocalAuditLog(proto.AuditQuery{Kind: "db-exec"}, "", "")
		if err != nil || len(entries) != 1 || entries[0].Result != "failed" || !strings.HasPrefix(entries[0].Detail, "事务已回滚；") {
			t.Fatalf("unexpected COMMIT-fail audit entry: err=%v entries=%+v", err, entries)
		}
	})

	t.Run("postgres transactional ROLLBACK failure reports rolledBack=false and tx=unknown", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("FERRY_HOME", home)
		appdir.Reset()
		t.Cleanup(func() {
			dbx.Default.InvalidateAll()
			appdir.Reset()
		})
		keyring.MockInit()
		t.Cleanup(keyring.MockInit)

		pg := startFakePostgresServer(t, func(sql string) *pgproto3.ErrorResponse {
			if strings.Contains(sql, "SET NOT NULL") {
				return &pgproto3.ErrorResponse{Severity: "ERROR", Code: "23502", Message: "null value violates not-null"}
			}
			if strings.EqualFold(strings.TrimSpace(sql), "ROLLBACK") {
				return &pgproto3.ErrorResponse{Severity: "FATAL", Code: "57P01", Message: "terminating connection"}
			}
			return nil
		})
		cn, err := dbx.Save(dbx.Conn{
			Name: "PG Tx Rollback Fail",
			Kind: dbx.Postgres,
			Host: pg.host,
			Port: pg.port,
			User: "postgres",
			TLS:  dbx.TLSOff,
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer dbx.Default.Close(cn.ID)

		stmts := []string{
			`ALTER TABLE "public"."users" ADD COLUMN "c" text`,
			`ALTER TABLE "public"."users" ALTER COLUMN "email" SET NOT NULL`,
		}
		code, ev := runExec(t, cn.ID, "app", map[string]any{
			"stmts":         stmts,
			"transactional": true,
		})
		if code != 0 || !ev.OK {
			t.Fatalf("expected results payload with ok=true, got code=%d ev=%+v", code, ev)
		}
		var data struct {
			Results    []dbx.Result `json:"results"`
			RolledBack *bool        `json:"rolledBack"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.RolledBack == nil || *data.RolledBack {
			t.Fatalf("when ROLLBACK fails, rolledBack must be false, got %v", data.RolledBack)
		}
		if len(data.Results) != 2 || data.Results[0].Transaction != "unknown" || data.Results[1].Transaction != "unknown" {
			t.Fatalf("expected tx=unknown when ROLLBACK fails: %+v", data.Results)
		}
		entries, err := engine.LocalAuditLog(proto.AuditQuery{Kind: "db-exec"}, "", "")
		if err != nil || len(entries) != 1 || entries[0].Result != "failed" || strings.Contains(entries[0].Detail, "事务已回滚") || !strings.Contains(entries[0].Detail, "tx=unknown") {
			t.Fatalf("ROLLBACK-fail audit must NOT falsely claim rollback and must record tx=unknown: err=%v entries=%+v", err, entries)
		}
	})

	t.Run("postgres non-transactional preserves cl.Exec without BEGIN/COMMIT or rolledBack", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("FERRY_HOME", home)
		appdir.Reset()
		t.Cleanup(func() {
			dbx.Default.InvalidateAll()
			appdir.Reset()
		})
		keyring.MockInit()
		t.Cleanup(keyring.MockInit)

		pg := startFakePostgresServer(t, nil)
		cn, err := dbx.Save(dbx.Conn{
			Name: "PG NonTx",
			Kind: dbx.Postgres,
			Host: pg.host,
			Port: pg.port,
			User: "postgres",
			TLS:  dbx.TLSOff,
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer dbx.Default.Close(cn.ID)

		stmts := []string{`ALTER TABLE "public"."users" ADD COLUMN "note" text`}
		code, ev := runExec(t, cn.ID, "app", map[string]any{"stmts": stmts})
		if code != 0 || !ev.OK {
			t.Fatalf("expected ok, got code=%d ev=%+v", code, ev)
		}
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(ev.Data, &rawMap); err != nil {
			t.Fatal(err)
		}
		if _, hasRB := rawMap["rolledBack"]; hasRB {
			t.Fatalf("non-transactional exec must not add rolledBack field: %s", string(ev.Data))
		}
		if gotSeq := pg.ddlQueries(); strings.Join(gotSeq, "|") != stmts[0] {
			t.Fatalf("non-transactional exec must not wrap BEGIN/COMMIT, got %v", gotSeq)
		}
	})

	t.Run("non-postgres mysql ignores transactional flag and preserves cl.Exec", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("FERRY_HOME", home)
		appdir.Reset()
		t.Cleanup(func() {
			dbx.Default.InvalidateAll()
			appdir.Reset()
		})
		keyring.MockInit()
		t.Cleanup(keyring.MockInit)

		my := startFakeMySQLServer(t)
		cn, err := dbx.Save(dbx.Conn{
			Name: "MySQL NonTx",
			Kind: dbx.MySQL,
			Host: my.host,
			Port: my.port,
			User: "root",
			TLS:  dbx.TLSOff,
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer dbx.Default.Close(cn.ID)

		stmt := "ALTER TABLE `users` ADD COLUMN `tag` VARCHAR(32)"
		code, ev := runExec(t, cn.ID, "app", map[string]any{
			"stmts":         []string{stmt},
			"transactional": true,
		})
		if code != 0 || !ev.OK {
			t.Fatalf("expected ok, got code=%d ev=%+v", code, ev)
		}
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(ev.Data, &rawMap); err != nil {
			t.Fatal(err)
		}
		if _, hasRB := rawMap["rolledBack"]; hasRB {
			t.Fatalf("non-postgres exec must preserve cl.Exec response without rolledBack: %s", string(ev.Data))
		}
		for _, q := range my.ddlQueries() {
			u := strings.ToUpper(strings.TrimSpace(q))
			if u == "BEGIN" || u == "COMMIT" || u == "ROLLBACK" {
				t.Fatalf("MySQL exec must not use ExecTx BEGIN/COMMIT, got queries=%v", my.ddlQueries())
			}
		}
	})
}

// ----------------------------------------------------------------------------
// 测试辅助：JSON 事件解析、本地最小 SSH 服务、本地最小 PostgreSQL v3 协议服务
// ----------------------------------------------------------------------------

type cliJSONEvent struct {
	OK          bool            `json:"ok"`
	Error       string          `json:"error"`
	ErrorDetail map[string]any  `json:"errorDetail"`
	Data        json.RawMessage `json:"data"`
}

func parseLastJSONEvent(stdout string) (cliJSONEvent, error) {
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var ev cliJSONEvent
		if err := json.Unmarshal([]byte(line), &ev); err == nil {
			return ev, nil
		}
	}
	return cliJSONEvent{}, fmt.Errorf("no valid json event in %q", stdout)
}

func writeProjectConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeEncryptedEd25519Key(t *testing.T, path, passphrase string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
}

func startMinimalSSHServer(t *testing.T) (addr, fingerprint string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
			return nil, errors.New("denied")
		},
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, _, _, err := ssh.NewServerConn(c, cfg)
				if err == nil {
					_ = sc.Close()
				}
			}(nc)
		}
	}()
	return ln.Addr().String(), ssh.FingerprintSHA256(signer.PublicKey())
}

type fakePostgresServer struct {
	host string
	port int

	mu      sync.Mutex
	queries []string
}

func (s *fakePostgresServer) record(q string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, strings.TrimSpace(q))
}

func (s *fakePostgresServer) ddlQueries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, q := range s.queries {
		upper := strings.ToUpper(strings.TrimSpace(q))
		if strings.Contains(upper, "VERSION()") || strings.Contains(upper, "PG_BACKEND_PID") {
			continue
		}
		out = append(out, q)
	}
	return out
}

func startFakePostgresServer(t *testing.T, onSQL func(sql string) *pgproto3.ErrorResponse) *fakePostgresServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = fmt.Sscan(portStr, &port)
	srv := &fakePostgresServer{host: host, port: port}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.handleConn(conn, onSQL)
		}
	}()
	return srv
}

func (s *fakePostgresServer) handleConn(conn net.Conn, onSQL func(sql string) *pgproto3.ErrorResponse) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)

	for {
		msg, err := backend.ReceiveStartupMessage()
		if err != nil {
			return
		}
		switch msg.(type) {
		case *pgproto3.SSLRequest:
			if _, err := conn.Write([]byte{'N'}); err != nil {
				return
			}
		case *pgproto3.StartupMessage:
			goto ready
		default:
			return
		}
	}

ready:
	sendAll := func(msgs ...pgproto3.BackendMessage) bool {
		for _, m := range msgs {
			backend.Send(m)
		}
		return backend.Flush() == nil
	}
	if !sendAll(
		&pgproto3.AuthenticationOk{},
		&pgproto3.ParameterStatus{Name: "server_version", Value: "16.4"},
		&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"},
		&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"},
		&pgproto3.BackendKeyData{ProcessID: 4242, SecretKey: []byte{0, 0, 0, 1}},
		&pgproto3.ReadyForQuery{TxStatus: 'I'},
	) {
		return
	}

	txStatus := byte('I')
	var parsedSQL string

	execSQL := func(sql string, simple bool) []pgproto3.BackendMessage {
		s.record(sql)
		q := strings.TrimSpace(sql)
		upper := strings.ToUpper(q)

		if onSQL != nil {
			if errResp := onSQL(q); errResp != nil {
				if txStatus == 'T' {
					txStatus = 'E'
				}
				msgs := []pgproto3.BackendMessage{errResp}
				if simple {
					msgs = append(msgs, &pgproto3.ReadyForQuery{TxStatus: txStatus})
				}
				return msgs
			}
		}

		switch {
		case upper == "BEGIN":
			txStatus = 'T'
			msgs := []pgproto3.BackendMessage{&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")}}
			if simple {
				msgs = append(msgs, &pgproto3.ReadyForQuery{TxStatus: txStatus})
			}
			return msgs
		case upper == "COMMIT":
			txStatus = 'I'
			msgs := []pgproto3.BackendMessage{&pgproto3.CommandComplete{CommandTag: []byte("COMMIT")}}
			if simple {
				msgs = append(msgs, &pgproto3.ReadyForQuery{TxStatus: txStatus})
			}
			return msgs
		case upper == "ROLLBACK":
			txStatus = 'I'
			msgs := []pgproto3.BackendMessage{&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")}}
			if simple {
				msgs = append(msgs, &pgproto3.ReadyForQuery{TxStatus: txStatus})
			}
			return msgs
		case strings.Contains(upper, "VERSION()"):
			msgs := []pgproto3.BackendMessage{
				&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("version"), DataTypeOID: 25, DataTypeSize: -1, Format: 0}}},
				&pgproto3.DataRow{Values: [][]byte{[]byte("PostgreSQL 16.4")}},
				&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")},
			}
			if simple {
				msgs = append(msgs, &pgproto3.ReadyForQuery{TxStatus: txStatus})
			}
			return msgs
		case strings.Contains(upper, "PG_BACKEND_PID"):
			msgs := []pgproto3.BackendMessage{
				&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("pg_backend_pid"), DataTypeOID: 23, DataTypeSize: 4, Format: 0}}},
				&pgproto3.DataRow{Values: [][]byte{[]byte("4242")}},
				&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")},
			}
			if simple {
				msgs = append(msgs, &pgproto3.ReadyForQuery{TxStatus: txStatus})
			}
			return msgs
		default:
			msgs := []pgproto3.BackendMessage{&pgproto3.CommandComplete{CommandTag: []byte("ALTER TABLE")}}
			if simple {
				msgs = append(msgs, &pgproto3.ReadyForQuery{TxStatus: txStatus})
			}
			return msgs
		}
	}

	for {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.Query:
			if !sendAll(execSQL(m.String, true)...) {
				return
			}
		case *pgproto3.Parse:
			parsedSQL = m.Query
			backend.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Bind:
			backend.Send(&pgproto3.BindComplete{})
		case *pgproto3.Describe:
			upper := strings.ToUpper(strings.TrimSpace(parsedSQL))
			if strings.Contains(upper, "VERSION()") {
				backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("version"), DataTypeOID: 25, DataTypeSize: -1, Format: 0}}})
			} else if strings.Contains(upper, "PG_BACKEND_PID") {
				backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("pg_backend_pid"), DataTypeOID: 23, DataTypeSize: 4, Format: 0}}})
			} else {
				backend.Send(&pgproto3.NoData{})
			}
		case *pgproto3.Execute:
			for _, bm := range execSQL(parsedSQL, false) {
				// 扩展协议下 RowDescription 已在 Describe 阶段发过
				if _, isRD := bm.(*pgproto3.RowDescription); isRD {
					continue
				}
				backend.Send(bm)
			}
		case *pgproto3.Sync:
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			if err := backend.Flush(); err != nil {
				return
			}
		case *pgproto3.Terminate:
			return
		}
	}
}

type fakeMySQLServer struct {
	host string
	port int

	mu      sync.Mutex
	queries []string
}

func (s *fakeMySQLServer) record(q string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, strings.TrimSpace(q))
}

func (s *fakeMySQLServer) ddlQueries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, q := range s.queries {
		upper := strings.ToUpper(strings.TrimSpace(q))
		if strings.Contains(upper, "VERSION()") || strings.Contains(upper, "CONNECTION_ID()") || strings.HasPrefix(upper, "SET ") {
			continue
		}
		out = append(out, q)
	}
	return out
}

func startFakeMySQLServer(t *testing.T) *fakeMySQLServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = fmt.Sscan(portStr, &port)
	srv := &fakeMySQLServer{host: host, port: port}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.handleConn(conn)
		}
	}()
	return srv
}

func writeMySQLPacket(w io.Writer, seq byte, payload []byte) error {
	hdr := [4]byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), seq}
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func readMySQLPacket(r io.Reader) (byte, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return hdr[3], buf, nil
}

func appendLenEncStr(b []byte, s string) []byte {
	b = append(b, byte(len(s)))
	return append(b, s...)
}

func (s *fakeMySQLServer) handleConn(conn net.Conn) {
	defer conn.Close()
	// Initial Handshake v10
	var hs []byte
	hs = append(hs, 10)                        // protocol version
	hs = append(hs, "8.0.36\x00"...)           // server version
	hs = append(hs, 1, 0, 0, 0)                // connection id
	hs = append(hs, "12345678"...)             // auth-plugin-data-part-1
	hs = append(hs, 0)                         // filler
	capLow := uint16(0x0200 | 0x8000 | 0x0008) // PROTOCOL_41 | SECURE_CONNECTION | CONNECT_WITH_DB
	hs = binary.LittleEndian.AppendUint16(hs, capLow)
	hs = append(hs, 0x21)                             // utf8_general_ci
	hs = binary.LittleEndian.AppendUint16(hs, 0x0002) // SERVER_STATUS_AUTOCOMMIT
	capHigh := uint16(0x0008)                         // CLIENT_PLUGIN_AUTH
	hs = binary.LittleEndian.AppendUint16(hs, capHigh)
	hs = append(hs, 21)                    // auth plugin data len
	hs = append(hs, make([]byte, 10)...)   // reserved
	hs = append(hs, "123456789012\x00"...) // auth-plugin-data-part-2 (13 bytes)
	hs = append(hs, "mysql_native_password\x00"...)
	if err := writeMySQLPacket(conn, 0, hs); err != nil {
		return
	}
	// HandshakeResponse41
	seq, _, err := readMySQLPacket(conn)
	if err != nil {
		return
	}
	okPkt := []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}
	if err := writeMySQLPacket(conn, seq+1, okPkt); err != nil {
		return
	}

	sendSingleVal := func(seq byte, colName, val string) error {
		if err := writeMySQLPacket(conn, seq, []byte{1}); err != nil {
			return err
		}
		var col []byte
		col = appendLenEncStr(col, "def")
		col = appendLenEncStr(col, "")
		col = appendLenEncStr(col, "")
		col = appendLenEncStr(col, "")
		col = appendLenEncStr(col, colName)
		col = appendLenEncStr(col, colName)
		col = append(col, 0x0c) // fixed-len fields length
		col = binary.LittleEndian.AppendUint16(col, 0x21)
		col = binary.LittleEndian.AppendUint32(col, 255)
		col = append(col, 0xfd) // FIELD_TYPE_VAR_STRING
		col = binary.LittleEndian.AppendUint16(col, 0)
		col = append(col, 0, 0, 0)
		if err := writeMySQLPacket(conn, seq+1, col); err != nil {
			return err
		}
		eof := []byte{0xfe, 0x00, 0x00, 0x02, 0x00}
		if err := writeMySQLPacket(conn, seq+2, eof); err != nil {
			return err
		}
		var row []byte
		row = appendLenEncStr(row, val)
		if err := writeMySQLPacket(conn, seq+3, row); err != nil {
			return err
		}
		return writeMySQLPacket(conn, seq+4, eof)
	}

	for {
		seq, payload, err := readMySQLPacket(conn)
		if err != nil || len(payload) == 0 {
			return
		}
		switch payload[0] {
		case 0x01: // COM_QUIT
			return
		case 0x0e: // COM_PING
			if err := writeMySQLPacket(conn, seq+1, okPkt); err != nil {
				return
			}
		case 0x03: // COM_QUERY
			q := string(payload[1:])
			s.record(q)
			upper := strings.ToUpper(strings.TrimSpace(q))
			switch {
			case strings.Contains(upper, "VERSION()"):
				if err := sendSingleVal(seq+1, "VERSION()", "8.0.36"); err != nil {
					return
				}
			case strings.Contains(upper, "CONNECTION_ID()"):
				if err := sendSingleVal(seq+1, "CONNECTION_ID()", "77"); err != nil {
					return
				}
			default:
				if err := writeMySQLPacket(conn, seq+1, okPkt); err != nil {
					return
				}
			}
		default:
			if err := writeMySQLPacket(conn, seq+1, okPkt); err != nil {
				return
			}
		}
	}
}
