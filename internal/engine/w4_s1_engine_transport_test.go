package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/captain/ferry/internal/agent"
	"github.com/captain/ferry/internal/agentbin"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/secret"
)

// =============================================================================
// B057: Engine.RemoveFiles 路径清洗（去尾斜杠、拒绝 .. / 根目录 / 空路径）
// =============================================================================

func TestB057RemoveFilesSanitizesPathsAndBlocksTraversal(t *testing.T) {
	e := &Engine{}
	for _, bad := range []string{"", "/", "///", ".", "..", "/srv/link/..", "/srv/a/../b", "../escape", "/srv/a\x00b"} {
		if err := e.RemoveFiles("t", []string{bad}); err == nil {
			t.Errorf("RemoveFiles(%q) 应当拒绝非法路径", bad)
		}
	}

	cleaned, err := sanitizeRemovePaths([]string{"/srv/app/current/", "/var/log//old//"})
	if err != nil {
		t.Fatalf("合法路径清洗失败：%v", err)
	}
	if len(cleaned) != 2 || cleaned[0] != "/srv/app/current" || cleaned[1] != "/var/log/old" {
		t.Fatalf("应剥离尾斜杠与多余斜杠，实际：%v", cleaned)
	}

	// 端到端验证：普通 rm -rf 与 FileSudo 脚本均收到剥离尾斜杠后的干净路径，不跟随目录软链
	isolateFerryHome(t)
	var mu sync.Mutex
	var cmds []string
	d := newServeSSHDWithExec(t, func(cmd string, ch ssh.Channel) uint32 {
		mu.Lock()
		cmds = append(cmds, cmd)
		mu.Unlock()
		switch {
		case strings.Contains(cmd, "FERRY_RM_OK"):
			_, _ = io.WriteString(ch, "FERRY_RM_OK 0\n")
			return 0
		case strings.HasPrefix(cmd, "rm -rf -- "):
			return 0
		case strings.HasPrefix(cmd, "logger "):
			return 0
		default:
			return 0
		}
	})
	tg := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: d.port, User: "root",
		Auth: "password", HostKey: ssh.FingerprintSHA256(d.key), Plain: true,
	}
	env := func(key string) string {
		if key == secret.PasswordEnv(tg.Name) {
			return "p"
		}
		return ""
	}
	eng := &Engine{
		File:   &config.File{Project: "demo", Targets: map[string]*config.Target{"prod": tg}},
		Rep:    &recRep{},
		Getenv: env,
	}
	if err := eng.RemoveFiles("prod", []string{"/srv/app/current/"}); err != nil {
		t.Fatalf("普通 RemoveFiles 失败：%v", err)
	}

	engSudo := &Engine{
		File:     &config.File{Project: "demo", Targets: map[string]*config.Target{"prod": tg}},
		Rep:      &recRep{},
		Getenv:   env,
		FileSudo: true,
	}
	if err := engSudo.RemoveFiles("prod", []string{"/srv/app/current//"}); err != nil {
		t.Fatalf("FileSudo RemoveFiles 失败：%v", err)
	}

	mu.Lock()
	gotCmds := append([]string(nil), cmds...)
	mu.Unlock()
	foundPlain, foundSudo := false, false
	for _, c := range gotCmds {
		if strings.HasPrefix(c, "rm -rf -- ") {
			foundPlain = true
			if strings.Contains(c, "/srv/app/current/") {
				t.Fatalf("普通删除命令不应保留尾斜杠：%s", c)
			}
			if !strings.Contains(c, "'/srv/app/current'") {
				t.Fatalf("普通删除命令缺少清洗后的路径：%s", c)
			}
		}
		if strings.Contains(c, "FERRY_RM_OK") {
			foundSudo = true
			if strings.Contains(c, "/srv/app/current/") {
				t.Fatalf("提权删除脚本不应保留尾斜杠：%s", c)
			}
			if !strings.Contains(c, "/srv/app/current") {
				t.Fatalf("提权删除脚本缺少清洗后的路径：%s", c)
			}
		}
	}
	if !foundPlain || !foundSudo {
		t.Fatalf("未观察到全部删除命令：plain=%v sudo=%v cmds=%v", foundPlain, foundSudo, gotCmds)
	}
}

// =============================================================================
// B060: poolKey / jumpPoolKey 防止 2 跳及以上循环引用栈溢出并明确报错
// =============================================================================

func TestB060PoolKeyCyclicJumpNoStackOverflowAndAcquireReturnsError(t *testing.T) {
	// 1. 2 跳循环：a -> b -> a
	f2 := &config.File{
		Path: "ferry.yaml",
		Targets: map[string]*config.Target{
			"a": {Name: "a", Host: "10.0.0.1", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "b"}},
			"b": {Name: "b", Host: "10.0.0.2", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "a"}},
		},
	}
	if _, err := poolKeyStrict(f2, f2.Targets["a"]); err == nil || !strings.Contains(err.Error(), "循环") {
		t.Fatalf("2 跳循环应返回明确循环错误，实际：%v", err)
	}
	// poolKey / StatusTargets / Disconnect 绝不栈溢出崩溃
	_ = poolKey(f2, f2.Targets["a"])
	p := NewPool(0)
	defer p.Close()
	if st := p.StatusTargets(f2, "none"); len(st) != 2 {
		t.Fatalf("StatusTargets 应正常返回而不崩溃：%+v", st)
	}
	if p.Disconnect(f2, f2.Targets["a"]) {
		t.Fatal("未连接目标 Disconnect 应返回 false")
	}
	e := &Engine{File: f2, Pool: p, Rep: &recRep{}}
	if _, _, err := p.Acquire(e, f2.Targets["a"]); err == nil || !strings.Contains(err.Error(), "循环") {
		t.Fatalf("Pool.Acquire 对 2 跳循环应直接返回错误，实际：%v", err)
	}
	if _, err := e.dialCtx(context.Background(), f2.Targets["a"]); err == nil || !strings.Contains(err.Error(), "循环") {
		t.Fatalf("dialCtx 对 2 跳循环应直接返回错误，实际：%v", err)
	}

	// 2. 3 跳局部环：a -> b -> c -> b
	f3 := &config.File{
		Path: "ferry.yaml",
		Targets: map[string]*config.Target{
			"a": {Name: "a", Host: "10.0.0.1", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "b"}},
			"b": {Name: "b", Host: "10.0.0.2", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "c"}},
			"c": {Name: "c", Host: "10.0.0.3", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "b"}},
		},
	}
	if _, err := poolKeyStrict(f3, f3.Targets["a"]); err == nil || !strings.Contains(err.Error(), "循环") {
		t.Fatalf("3 跳局部环应返回明确循环错误，实际：%v", err)
	}

	// 3. 超过 MaxJumpHops（4 跳）报错；合法 3 跳正常且反映末跳变更
	fDeep := &config.File{
		Path: "ferry.yaml",
		Targets: map[string]*config.Target{
			"a": {Name: "a", Host: "10.0.0.1", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "b"}},
			"b": {Name: "b", Host: "10.0.0.2", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "c"}},
			"c": {Name: "c", Host: "10.0.0.3", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "d"}},
			"d": {Name: "d", Host: "10.0.0.4", Port: 22, User: "root"},
		},
	}
	k1, err := poolKeyStrict(fDeep, fDeep.Targets["a"])
	if err != nil {
		t.Fatalf("合法 3 跳不应报错：%v", err)
	}
	fDeep.Targets["d"].Port = 2222
	k2, err := poolKeyStrict(fDeep, fDeep.Targets["a"])
	if err != nil || k1 == k2 {
		t.Fatalf("末跳端口变化后 poolKey 应变化：k1=%q k2=%q err=%v", k1, k2, err)
	}
	fDeep.Targets["d"].Jump = &config.JumpSpec{Ref: "e"}
	fDeep.Targets["e"] = &config.Target{Name: "e", Host: "10.0.0.5", Port: 22, User: "root"}
	if _, err := poolKeyStrict(fDeep, fDeep.Targets["a"]); err == nil || !strings.Contains(err.Error(), "超过上限") {
		t.Fatalf("超过 MaxJumpHops 应报错，实际：%v", err)
	}
}

// =============================================================================
// B061: FetchSQLiteSnapshot 严禁 root+umask 077 读写 sqlite3，回退拷贝含 -wal/-shm 且本地 0600
// =============================================================================

func TestB061FetchSQLiteSnapshotReadOnlyAndWALSidecars(t *testing.T) {
	// 1. 静态检查脚本：禁止全局 umask 077 和无只读标志的 sqlite3 "$src" 回退；回退拷贝必须携带 -wal/-shm
	script := buildSQLiteSnapshotScript("/var/lib/myapp/app.db", "/tmp/ferry-sqlite-test", "/tmp/ferry-sqlite-test/snapshot.db", "deploy")
	if strings.Contains(script, "umask 077") {
		t.Fatalf("脚本不应使用全局 umask 077 污染业务目录：%s", script)
	}
	if strings.Contains(script, `|| sqlite3 "$src"`) {
		t.Fatalf("脚本严禁回退读写模式 sqlite3 \"$src\"：%s", script)
	}
	for _, must := range []string{"sqlite3 -readonly", "mode=ro", "python3", "-wal", "-shm", "FERRY_SQLITE_SIDECAR"} {
		if !strings.Contains(script, must) {
			t.Fatalf("快照脚本缺少关键保护/回退逻辑 %q：\n%s", must, script)
		}
	}

	// 2. 端到端测试：通过假 SSHD + SFTP 模拟无 sqlite3 的 WAL 回退，下载主库 + -wal + -shm 并设置 0600
	remoteRoot := t.TempDir()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer nc.Close()
				sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, creqs, err := nch.Accept()
					if err != nil {
						continue
					}
					go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
						for r := range creqs {
							if r.Type == "subsystem" && len(r.Payload) >= 4 && string(r.Payload[4:]) == "sftp" {
								_ = r.Reply(true, nil)
								go func() {
									defer ch.Close()
									if srv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(remoteRoot)); err == nil {
										_ = srv.Serve()
									}
								}()
								return
							}
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							var p struct{ Cmd string }
							_ = ssh.Unmarshal(r.Payload, &p)
							_ = r.Reply(true, nil)
							go func(cmd string) {
								defer ch.Close()
								if strings.Contains(cmd, "FERRY_SQLITE_SIDECAR") {
									// 从脚本参数中提取 remoteDir（/tmp/ferry-sqlite-...）并在本地映射路径写入测试文件
									idx := strings.Index(cmd, "/tmp/ferry-sqlite-")
									end := idx + len("/tmp/ferry-sqlite-") + 16
									relDir := strings.TrimPrefix(cmd[idx:end], "/")
									fullDir := filepath.Join(remoteRoot, filepath.FromSlash(relDir))
									_ = os.MkdirAll(fullDir, 0o700)
									_ = os.WriteFile(filepath.Join(fullDir, "snapshot.db"), []byte("MAIN_DB_BYTES"), 0o644)
									_ = os.WriteFile(filepath.Join(fullDir, "snapshot.db-wal"), []byte("WAL_BYTES"), 0o644)
									_ = os.WriteFile(filepath.Join(fullDir, "snapshot.db-shm"), []byte("SHM_BYTES"), 0o644)
									_, _ = io.WriteString(ch, "FERRY_SQLITE_SIDECAR -wal\nFERRY_SQLITE_SIDECAR -shm\n")
								}
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							}(p.Cmd)
						}
					}(ch, creqs)
				}
			}()
		}
	}()

	// SFTP 服务使用相对路径或真实路径：在非 Windows 或任意平台测试 moveFilePrivate 与端到端
	c, err := remote.Dial(remote.Options{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "root",
		Auth: "password", Password: func() (string, error) { return "p", nil },
		HostKey: ssh.FingerprintSHA256(signer.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 验证 moveFilePrivate 流式拷贝回退与 0600 权限
	srcFile := filepath.Join(t.TempDir(), "src.db")
	dstFile := filepath.Join(t.TempDir(), "dst.db")
	if err := os.WriteFile(srcFile, []byte("SQLITE_STREAM_CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := moveFilePrivate(srcFile, dstFile); err != nil {
		t.Fatalf("moveFilePrivate 失败：%v", err)
	}
	got, err := os.ReadFile(dstFile)
	if err != nil || string(got) != "SQLITE_STREAM_CONTENT" {
		t.Fatalf("moveFilePrivate 内容异常：%q %v", got, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(dstFile)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("本地快照权限应为 0600，实际：%o %v", fi.Mode().Perm(), err)
		}
	}

	// 在类 Unix 平台上（/tmp 可直接被本地 sftp.NewServer 访问）完整验证端到端 FetchSQLiteSnapshot
	if runtime.GOOS != "windows" {
		// 使用真实 /tmp 映射让 sftp.NewServer 可直接读取 /tmp/ferry-sqlite-*
		ln2, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln2.Close()
		go func() {
			for {
				nc, err := ln2.Accept()
				if err != nil {
					return
				}
				go func() {
					defer nc.Close()
					sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
					if err != nil {
						return
					}
					defer sc.Close()
					go ssh.DiscardRequests(reqs)
					for nch := range chans {
						ch, creqs, err := nch.Accept()
						if err != nil {
							continue
						}
						go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
							for r := range creqs {
								if r.Type == "subsystem" && len(r.Payload) >= 4 && string(r.Payload[4:]) == "sftp" {
									_ = r.Reply(true, nil)
									go func() {
										defer ch.Close()
										if srv, err := sftp.NewServer(ch); err == nil {
											_ = srv.Serve()
										}
									}()
									return
								}
								if r.Type != "exec" {
									_ = r.Reply(false, nil)
									continue
								}
								var p struct{ Cmd string }
								_ = ssh.Unmarshal(r.Payload, &p)
								_ = r.Reply(true, nil)
								go func(cmd string) {
									defer ch.Close()
									var rc uint32
									if strings.Contains(cmd, "FERRY_SQLITE_SIDECAR") {
										idx := strings.Index(cmd, "/tmp/ferry-sqlite-")
										end := idx + len("/tmp/ferry-sqlite-") + 16
										rdir := cmd[idx:end]
										_ = os.MkdirAll(rdir, 0o700)
										_ = os.WriteFile(filepath.Join(rdir, "snapshot.db"), []byte("MAIN_DB"), 0o600)
										_ = os.WriteFile(filepath.Join(rdir, "snapshot.db-wal"), []byte("WAL_DATA"), 0o600)
										_ = os.WriteFile(filepath.Join(rdir, "snapshot.db-shm"), []byte("SHM_DATA"), 0o600)
										_, _ = io.WriteString(ch, "FERRY_SQLITE_SIDECAR -wal\nFERRY_SQLITE_SIDECAR -shm\n")
									} else if strings.HasPrefix(cmd, "rm -rf -- ") {
										if idx := strings.Index(cmd, "/tmp/ferry-sqlite-"); idx >= 0 {
											rdir := strings.Trim(cmd[idx:], "' ")
											_ = os.RemoveAll(rdir)
										}
									}
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{rc}))
								}(p.Cmd)
							}
						}(ch, creqs)
					}
				}()
			}
		}()
		c2, err := remote.Dial(remote.Options{
			Host: "127.0.0.1", Port: ln2.Addr().(*net.TCPAddr).Port, User: "root",
			Auth: "password", Password: func() (string, error) { return "p", nil },
			HostKey: ssh.FingerprintSHA256(signer.PublicKey()),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c2.Close()
		tn := &Tunnel{s: &session{conn: &conn{c: c2}, t: &config.Target{Name: "t", User: "root"}}}
		destDir := t.TempDir()
		localDest := filepath.Join(destDir, "snap.db")
		// 预先写一个残余 -journal，验证刷新时会被清理
		_ = os.WriteFile(localDest+"-journal", []byte("STALE"), 0o600)
		if err := tn.FetchSQLiteSnapshot(context.Background(), "/var/lib/app/app.db", localDest); err != nil {
			t.Fatalf("FetchSQLiteSnapshot 失败：%v", err)
		}
		for suf, want := range map[string]string{"": "MAIN_DB", "-wal": "WAL_DATA", "-shm": "SHM_DATA"} {
			b, err := os.ReadFile(localDest + suf)
			if err != nil || string(b) != want {
				t.Fatalf("文件 %s 内容不符：%q %v", localDest+suf, b, err)
			}
			fi, err := os.Stat(localDest + suf)
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("文件 %s 权限应为 0600，实际：%o", localDest+suf, fi.Mode().Perm())
			}
		}
		if _, err := os.Stat(localDest + "-journal"); !os.IsNotExist(err) {
			t.Fatal("旧残余 -journal 应被清理")
		}
	}
}

// =============================================================================
// B062: ensureAgent 的 SHA-256 回退分支必须同样校验 ! -L / root 属主 / 不可被他人写
// =============================================================================

func TestB062EnsureAgentCheckScriptEnforcesFileSafetyBeforeSHA256(t *testing.T) {
	paths := map[string]string{
		"amd64": "/opt/ferry/ferry-agent-0123456789ab",
		"arm64": "/opt/ferry/ferry-agent-fedcba987654",
	}
	sums := map[string]string{
		"amd64": strings.Repeat("a", 64),
		"arm64": strings.Repeat("b", 64),
	}
	sizes := map[string]int64{"amd64": 1000, "arm64": 1000}

	for _, trustFlag := range []int{0, 1} {
		script := buildEnsureAgentCheckScript("/opt/ferry", paths, sums, sizes, trustFlag, agentTrust{
			SHA: sums["amd64"], Arch: "amd64", Size: 1000,
		}, "sudo -n -u root ")

		idxOuter := strings.Index(script, `if [ "$unsafe" = 0 ] && [ -n "$arch" ] && [ -f "$a" ] && [ -x "$a" ] && [ ! -L "$a" ]`)
		idxOwner := strings.Index(script, `&& au=$(stat -c %u "$a" 2>/dev/null) && am=$(stat -c %a "$a" 2>/dev/null)`)
		idxPerm := strings.Index(script, `&& [ "$au" = 0 ] && [ $((0$am & 022)) -eq 0 ]; then`)
		idxElse := strings.Index(script, `else actual=$(sha256sum < "$a"`)
		if idxOuter < 0 || idxOwner < 0 || idxPerm < 0 || idxElse < 0 {
			t.Fatalf("trustFlag=%d 脚本缺少前置文件安全校验：%s", trustFlag, script)
		}
		if !(idxOuter < idxOwner && idxOwner < idxPerm && idxPerm < idxElse) {
			t.Fatalf("trustFlag=%d 文件软链/属主/写权限校验必须位于 trusted 与 sha256sum else 分支之前：%s", trustFlag, script)
		}
	}
}

// =============================================================================
// B063: probeScript 不得在 root 下无校验执行 /opt/*/bin/java 与 /usr/local/*/bin/java
// =============================================================================

func TestB063ProbeScriptVerifiesJavaOwnershipAndPermissions(t *testing.T) {
	script := probeScript(ProbeRequest{Root: "/opt/app", FerryDir: "/usr/local/lib/ferry"})
	for _, must := range []string{
		"safe_root_path()",
		"safe_root_ancestors()",
		`r=$(readlink -f "$j" 2>/dev/null) || continue`,
		`[ -f "$r" ] && [ -x "$r" ] && [ ! -L "$r" ] || continue`,
		`if [ "$(id -u)" = 0 ]; then`,
		`safe_root_path "$r" || continue`,
		`safe_root_ancestors "$(dirname "$j")" || continue`,
		`"$("$r" -version 2>&1 | head -n 1)"`,
	} {
		if !strings.Contains(script, must) {
			t.Fatalf("probeScript 缺少 Java 路径安全校验 %q：\n%s", must, script)
		}
	}
	if strings.Contains(script, `"$("$j" -version`) {
		t.Fatalf("probeScript 不应直接执行未规范化路径 \"$j\" -version：\n%s", script)
	}
}

// =============================================================================
// B076: agentserve 启动超时不误转 ErrCanceled（支持回退/冷却/重连）且 passwordSudo 单飞解耦
// =============================================================================

func TestB076AgentServeStartTimeoutNotCanceledAndPasswordSudoDecoupled(t *testing.T) {
	// 子测试 1：非 passwordSudo 下启动常驻 serve 超时（SSH 连接健康但 exec 挂起）→ 记录冷却并优雅回退一次性执行，不报 ErrCanceled
	t.Run("timeout-falls-back-and-sets-cooldown", func(t *testing.T) {
		isolateFerryHome(t)
		oldStart := serveStartTimeout
		oldProbe := serveProbeTimeout
		serveStartTimeout = 120 * time.Millisecond
		serveProbeTimeout = 120 * time.Millisecond
		t.Cleanup(func() {
			serveStartTimeout = oldStart
			serveProbeTimeout = oldProbe
		})

		root := t.TempDir()
		var oneshotHits atomic.Int32
		// 构造假 sshd：对 serve 命令挂起不回复 exec（SSH 传输仍响应 ping），对一次性 history 读取 stdin 后正常返回
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		signer, _ := ssh.NewSignerFromKey(priv)
		cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
		cfg.AddHostKey(signer)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				nc, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer nc.Close()
					sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
					if err != nil {
						return
					}
					defer sc.Close()
					go func() {
						for r := range reqs {
							if r.WantReply {
								_ = r.Reply(true, nil)
							}
						}
					}()
					for nch := range chans {
						ch, creqs, err := nch.Accept()
						if err != nil {
							continue
						}
						go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
							for r := range creqs {
								if r.Type != "exec" {
									_ = r.Reply(false, nil)
									continue
								}
								var p struct{ Cmd string }
								_ = ssh.Unmarshal(r.Payload, &p)
								if strings.HasSuffix(p.Cmd, " serve") {
									// 模拟远端启动 serve 挂起不回复 exec（SSH 传输仍响应 ping）
									return
								}
								_ = r.Reply(true, nil)
								go func(cmd string) {
									defer ch.Close()
									_, _ = io.Copy(io.Discard, ch)
									if strings.HasSuffix(cmd, " history") {
										oneshotHits.Add(1)
										res := proto.Result{T: "result", RC: proto.CodeOK, Data: json.RawMessage(`{"total":0,"items":[]}`)}
										b, _ := json.Marshal(res)
										_, _ = ch.Write(append(b, '\n'))
									}
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								}(p.Cmd)
							}
						}(ch, creqs)
					}
				}()
			}
		}()

		c, err := remote.Dial(remote.Options{
			Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "root",
			Auth: "password", Password: func() (string, error) { return "p", nil },
			HostKey: ssh.FingerprintSHA256(signer.PublicKey()),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		s := &session{
			conn:    &conn{c: c, ferryDir: root, label: "root@127.0.0.1"},
			agent:   "/opt/ferry/ferry-agent-x",
			e:       &Engine{Rep: &recRep{}, File: &config.File{Project: "p"}},
			t:       &config.Target{Name: "t", Root: root, User: "root"},
			release: func() {},
		}
		r, err := s.call("history", &proto.Request{})
		if err != nil || r == nil || r.RC != proto.CodeOK {
			t.Fatalf("启动常驻 agent 超时后应优雅回退一次性执行而非报 ErrCanceled，实际 r=%+v err=%v", r, err)
		}
		if oneshotHits.Load() != 1 {
			t.Fatalf("应回退到一次性执行 1 次，实际 %d", oneshotHits.Load())
		}
		s.srvMu.Lock()
		failedAt := s.srvFailedAt
		s.srvMu.Unlock()
		if failedAt.IsZero() {
			t.Fatal("启动超时回退后应记录 srvFailedAt 开启冷却期")
		}
	})

	// 子测试 1b：非 passwordSudo 下启动常驻 serve 遇到半开黑洞连接超时 → 探活识破死连接并返回 errServeConnDead 触发自动重连
	t.Run("timeout-on-blackhole-reconnects", func(t *testing.T) {
		isolateFerryHome(t)
		oldStart := serveStartTimeout
		oldProbe := serveProbeTimeout
		oldReuse := reuseCheckAfter
		serveStartTimeout = 100 * time.Millisecond
		serveProbeTimeout = 80 * time.Millisecond
		reuseCheckAfter = 10 * time.Second
		t.Cleanup(func() {
			serveStartTimeout = oldStart
			serveProbeTimeout = oldProbe
			reuseCheckAfter = oldReuse
		})

		sshd := newBlackholeServeSSHD(t)
		dir := t.TempDir()
		keyPath := writeTestKey(t, dir)
		pool := NewPool(time.Minute)
		defer pool.Close()

		tg := &config.Target{
			Name: "prod", Host: "127.0.0.1", Port: sshd.port, User: "root",
			Auth: "key", IdentityFile: keyPath, HostKey: sshd.fp, Root: dir,
		}
		f := &config.File{Path: filepath.Join(dir, "ferry.yaml"), Project: "demo", Targets: map[string]*config.Target{"prod": tg}}

		// 先只建立 SSH 连接（不启动 serve），然后拉黑该连接模拟首次启动 serve 时发生半开黑洞
		e0 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
		s0, err := e0.connectSSH(tg)
		if err != nil {
			t.Fatal(err)
		}
		s0.conn.agent = "/opt/ferry/ferry-agent-x"
		s0.close()

		sshd.mu.Lock()
		sshd.conns[0].blackhole.Store(true)
		sshd.mu.Unlock()

		e1 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
		s1, err := e1.connect(tg)
		if err != nil {
			t.Fatal(err)
		}
		defer s1.close()
		var page proto.HistoryPage
		if err := s1.callData("history", &proto.Request{HistoryQuery: &proto.HistoryQuery{Limit: 5}}, &page); err != nil {
			t.Fatalf("启动 serve 时遇半开黑洞超时应自动重连成功，实际：%v", err)
		}
		sshd.mu.Lock()
		total := len(sshd.conns)
		sshd.mu.Unlock()
		if total < 2 {
			t.Fatalf("应重连新建第 2 条连接，实际 %d", total)
		}
	})

	// 子测试 2：passwordSudo 启动超时保留 SudoError("sudo-timeout")，不改写为 ErrCanceled
	t.Run("password-sudo-timeout-preserves-sudo-error", func(t *testing.T) {
		isolateFerryHome(t)
		oldStart := serveStartTimeout
		oldProbe := serveProbeTimeout
		serveStartTimeout = 120 * time.Millisecond
		serveProbeTimeout = 120 * time.Millisecond
		t.Cleanup(func() {
			serveStartTimeout = oldStart
			serveProbeTimeout = oldProbe
		})

		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		signer, _ := ssh.NewSignerFromKey(priv)
		cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
		cfg.AddHostKey(signer)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				nc, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer nc.Close()
					sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
					if err != nil {
						return
					}
					defer sc.Close()
					go func() {
						for r := range reqs {
							if r.WantReply {
								_ = r.Reply(true, nil)
							}
						}
					}()
					for nch := range chans {
						ch, creqs, err := nch.Accept()
						if err != nil {
							continue
						}
						go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
							for r := range creqs {
								if r.Type != "exec" {
									_ = r.Reply(false, nil)
									continue
								}
								_ = r.Reply(true, nil)
								// 模拟远端 sudo 卡住：既不输出提示也不输出 READY
								go func() {
									_, _ = io.Copy(io.Discard, ch)
									ch.Close()
								}()
							}
						}(ch, creqs)
					}
				}()
			}
		}()

		c, err := remote.Dial(remote.Options{
			Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "deploy",
			Auth: "password", Password: func() (string, error) { return "p", nil },
			HostKey: ssh.FingerprintSHA256(signer.PublicKey()),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		tg := &config.Target{Name: "t", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "deploy", Sudo: true, SudoAuth: "password"}
		s := &session{
			conn:    &conn{c: c, sudo: "sudo -n -u root ", ferryDir: "/opt/ferry", label: "deploy@127.0.0.1"},
			agent:   "/opt/ferry/ferry-agent-x",
			e:       &Engine{Rep: &recRep{}, File: &config.File{Project: "p"}, Getenv: func(string) string { return "" }},
			t:       tg,
			release: func() {},
		}
		_, err = s.server()
		if errors.Is(err, remote.ErrCanceled) {
			t.Fatalf("passwordSudo 启动超时不得转为 ErrCanceled，实际：%v", err)
		}
		var se *remote.SudoError
		if !errors.As(err, &se) || se.Kind != "sudo-timeout" {
			t.Fatalf("期望保留 SudoError(sudo-timeout)，实际：%v", err)
		}
	})

	// 子测试 3：passwordSudo 并发单飞启动期间首方 A 取消退出，后台启动改读存活等待方 B 的 Getenv 且绝不写入已关闭的 repA
	t.Run("password-sudo-singleflight-decouples-canceled-caller", func(t *testing.T) {
		isolateFerryHome(t)
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		signer, _ := ssh.NewSignerFromKey(priv)
		cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
		cfg.AddHostKey(signer)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		promptGate := make(chan struct{})
		execStarted := make(chan struct{})
		var startOnce sync.Once

		go func() {
			for {
				nc, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer nc.Close()
					sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
					if err != nil {
						return
					}
					defer sc.Close()
					go ssh.DiscardRequests(reqs)
					for nch := range chans {
						ch, creqs, err := nch.Accept()
						if err != nil {
							continue
						}
						go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
							for r := range creqs {
								if r.Type != "exec" {
									_ = r.Reply(false, nil)
									continue
								}
								var p struct{ Cmd string }
								_ = ssh.Unmarshal(r.Payload, &p)
								_ = r.Reply(true, nil)
								go func(cmd string) {
									defer ch.Close()
									startOnce.Do(func() { close(execStarted) })
									<-promptGate
									prompt, ready := extractSudoMarkers(cmd)
									_, _ = io.WriteString(ch.Stderr(), prompt)
									br := bufio.NewReader(ch)
									pass, _ := br.ReadString('\n')
									if strings.TrimSpace(pass) != "b-fresh-pass" {
										_, _ = io.WriteString(ch.Stderr(), "Sorry, try again.\n")
										_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
										return
									}
									_, _ = io.WriteString(ch.Stderr(), ready)
									code := uint32(agent.Serve(agent.NewSystem(), br, ch))
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
								}(p.Cmd)
							}
						}(ch, creqs)
					}
				}()
			}
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		c, err := remote.Dial(remote.Options{
			Host: "127.0.0.1", Port: port, User: "deploy",
			Auth: "password", Password: func() (string, error) { return "p", nil },
			HostKey: ssh.FingerprintSHA256(signer.PublicKey()),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		tg := &config.Target{Name: "t", Host: "127.0.0.1", Port: port, User: "deploy", Sudo: true, SudoAuth: "password"}
		cn := &conn{c: c, sudo: "sudo -n -u root ", ferryDir: "/opt/ferry", label: "deploy@127.0.0.1"}

		repA := &guardReporter{}
		ctxA, cancelA := context.WithCancel(context.Background())
		sA := &session{
			conn:    cn,
			agent:   "/opt/ferry/ferry-agent-x",
			e:       &Engine{Rep: repA, File: &config.File{Project: "p"}, Ctx: ctxA, Getenv: func(string) string { return "" }},
			t:       tg,
			release: func() {},
		}
		errA := make(chan error, 1)
		go func() {
			_, err := sA.server()
			repA.closed.Store(true)
			errA <- err
		}()

		<-execStarted

		// B 加入单飞等待并携带刚提交的 sudo 密码
		repB := &guardReporter{}
		sB := &session{
			conn:  cn,
			agent: "/opt/ferry/ferry-agent-x",
			e: &Engine{
				Rep: repB, File: &config.File{Project: "p"},
				Getenv: func(key string) string {
					if key == secret.SudoEnv(tg.User, tg.Host, tg.Port) {
						return "b-fresh-pass"
					}
					return ""
				},
			},
			t:       tg,
			release: func() {},
		}
		resB := make(chan struct {
			srv *agentServer
			err error
		}, 1)
		go func() {
			srv, err := sB.server()
			resB <- struct {
				srv *agentServer
				err error
			}{srv, err}
		}()

		// 等 B 登记进 fl.subs 后取消 A
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			cn.srvMu.Lock()
			n := 0
			if cn.srvStarting != nil {
				n = len(cn.srvStarting.subs)
			}
			cn.srvMu.Unlock()
			if n >= 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancelA()
		if err := <-errA; !errors.Is(err, remote.ErrCanceled) {
			t.Fatalf("A 取消后应返回 ErrCanceled，实际：%v", err)
		}

		// 放行远端 sudo 提示：此时应读取 B 的密码并成功返回常驻 agent，且绝不写 repA
		close(promptGate)
		gotB := <-resB
		if gotB.err != nil || gotB.srv == nil {
			t.Fatalf("B 应通过自身 Getenv 完成单飞启动，实际 srv=%v err=%v", gotB.srv, gotB.err)
		}
		gotB.srv.close()
		if n := repA.writesAfterClose.Load(); n != 0 {
			t.Fatalf("A 退出后不应再写入 repA，实际写入 %d 次", n)
		}
	})
}

func extractSudoMarkers(cmd string) (prompt, ready string) {
	if i := strings.Index(cmd, "FERRY_SUDO_PROMPT_"); i >= 0 {
		rest := cmd[i:]
		if j := strings.IndexByte(rest, ':'); j >= 0 {
			prompt = rest[:j+1]
		}
	}
	if i := strings.Index(cmd, "FERRY_SUDO_READY_"); i >= 0 {
		rest := cmd[i:]
		if j := strings.IndexByte(rest, ':'); j >= 0 {
			ready = rest[:j+1]
		}
	}
	return prompt, ready
}

// =============================================================================
// B077: sudoAuth: password 下 streamPriv 遵循 pty 参数，关闭实时日志干净终止远端进程与会话
// =============================================================================

func TestB077StreamPrivPasswordSudoFollowHonorsPtyAndTerminatesOnStop(t *testing.T) {
	// 1. 包装脚本静态检查
	wrapped := wrapSudoFollowCmd("tail -n 100 -F -- '/var/log/app.log'")
	for _, must := range []string{"exec 3<&0", "setsid", "read -r _ <&3", `kill -TERM -"$child"`, `kill -KILL -"$child"`, `wait "$child"`} {
		if !strings.Contains(wrapped, must) {
			t.Fatalf("wrapSudoFollowCmd 缺少关键结构 %q：\n%s", must, wrapped)
		}
	}

	// 2. 端到端测试：通过假 SSHD 模拟 sudo 密码握手，验证 pty=true 时 stdin 保持打开，
	//    关闭 stop 后客户端先发 stdin EOF 让远端干净退出并释放会话，而非泄漏进程与协程。
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var stdinSawEOF atomic.Bool
	var gotWrappedCmd atomic.Bool
	var remoteExited atomic.Bool
	gotFirstLine := make(chan struct{})

	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer nc.Close()
				sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, creqs, err := nch.Accept()
					if err != nil {
						continue
					}
					go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							var p struct{ Cmd string }
							_ = ssh.Unmarshal(r.Payload, &p)
							_ = r.Reply(true, nil)
							go func(cmd string) {
								defer ch.Close()
								if strings.Contains(cmd, "exec 3<&0") && strings.Contains(cmd, "tail -n 100 -F") {
									gotWrappedCmd.Store(true)
								}
								prompt, ready := extractSudoMarkers(cmd)
								_, _ = io.WriteString(ch.Stderr(), prompt)
								br := bufio.NewReader(ch)
								pass, _ := br.ReadString('\n')
								if strings.TrimSpace(pass) != "sudo-pass" {
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
									return
								}
								_, _ = io.WriteString(ch.Stderr(), ready)
								// 输出一条实时日志，然后持续等待 stdin EOF（模拟包装脚本 watcher 监听 fd 3）
								_, _ = io.WriteString(ch, "live log line 1\n")
								buf := make([]byte, 16)
								_, readErr := br.Read(buf)
								if errors.Is(readErr, io.EOF) {
									stdinSawEOF.Store(true)
								}
								remoteExited.Store(true)
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							}(p.Cmd)
						}
					}(ch, creqs)
				}
			}()
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	c, err := remote.Dial(remote.Options{
		Host: "127.0.0.1", Port: port, User: "deploy",
		Auth: "password", Password: func() (string, error) { return "p", nil },
		HostKey: ssh.FingerprintSHA256(signer.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	tg := &config.Target{Name: "t", Host: "127.0.0.1", Port: port, User: "deploy", Sudo: true, SudoAuth: "password"}
	s := &session{
		conn: &conn{c: c, sudo: "sudo -n -u root ", label: "deploy@127.0.0.1"},
		e: &Engine{
			Rep: &recRep{},
			Getenv: func(key string) string {
				if key == secret.SudoEnv(tg.User, tg.Host, tg.Port) {
					return "sudo-pass"
				}
				return ""
			},
		},
		t: tg,
	}

	var outMu sync.Mutex
	var outBuf bytes.Buffer
	var lineOnce sync.Once
	w := writerFunc(func(p []byte) (int, error) {
		outMu.Lock()
		n, err := outBuf.Write(p)
		has := strings.Contains(outBuf.String(), "live log line 1")
		outMu.Unlock()
		if has {
			lineOnce.Do(func() { close(gotFirstLine) })
		}
		return n, err
	})

	stop := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.streamPriv("tail -n 100 -F -- '/var/log/app.log'", w, true, stop)
	}()

	select {
	case <-gotFirstLine:
	case <-time.After(3 * time.Second):
		t.Fatal("未收到实时日志首行")
	}
	// 收到首行时，stdin 绝不应提前关闭（否则会立刻杀死 tail -F）
	if stdinSawEOF.Load() {
		t.Fatal("流式跟随运行期间不应提前关闭 stdin")
	}
	close(stop)
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("关闭实时日志应正常返回 nil，实际：%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("关闭实时日志后 streamPriv 未及时退出")
	}
	if !gotWrappedCmd.Load() {
		t.Fatal("pty=true 下应使用 wrapSudoFollowCmd 包装命令")
	}
	if !stdinSawEOF.Load() || !remoteExited.Load() {
		t.Fatalf("关闭实时日志应经 stdin EOF 干净终止远端进程：eof=%v exited=%v", stdinSawEOF.Load(), remoteExited.Load())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// =============================================================================
// B078: agent 安装解压/校验失败清理暂存缓存，且修复 agentStage 键冲突与数据竞争
// =============================================================================

func TestB078AgentStageKeyIsolationCleanupAndNoDataRace(t *testing.T) {
	// 1. 经不同跳板机或不同 HostFingerprint 访问相同 user@10.0.0.1:22，绝不发生键冲突
	f := &config.File{
		Path: "ferry.yaml",
		Targets: map[string]*config.Target{
			"jumpA": {Name: "jumpA", Host: "203.0.113.1", Port: 22, User: "ops"},
			"jumpB": {Name: "jumpB", Host: "203.0.113.2", Port: 22, User: "ops"},
			"t1":    {Name: "t1", Host: "10.0.0.1", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "jumpA"}},
			"t2":    {Name: "t2", Host: "10.0.0.1", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "jumpB"}},
			"t3":    {Name: "t3", Host: "10.0.0.1", Port: 22, User: "root", Jump: &config.JumpSpec{Ref: "jumpA"}, FerryDir: "/opt/ferry-custom"},
		},
	}
	e := &Engine{File: f}
	sha := strings.Repeat("a", 64)
	s1 := &session{conn: &conn{c: &remote.Client{HostFingerprint: "SHA256:host-1"}}, e: e, t: f.Targets["t1"]}
	s2 := &session{conn: &conn{c: &remote.Client{HostFingerprint: "SHA256:host-2"}}, e: e, t: f.Targets["t2"]}
	s3 := &session{conn: &conn{c: &remote.Client{HostFingerprint: "SHA256:host-1"}}, e: e, t: f.Targets["t3"]}
	s1Reconnect := &session{conn: &conn{c: &remote.Client{HostFingerprint: "SHA256:host-1"}}, e: e, t: f.Targets["t1"]}

	k1 := agentStageKey(s1, sha, ".zst")
	k2 := agentStageKey(s2, sha, ".zst")
	k3 := agentStageKey(s3, sha, ".zst")
	k1Again := agentStageKey(s1Reconnect, sha, ".zst")
	if k1 == k2 {
		t.Fatalf("不同跳板机/主机指纹不应共享 agentStageKey：%q", k1)
	}
	if k1 == k3 {
		t.Fatalf("不同 poolKey(ferryDir) 不应共享 agentStageKey：%q", k1)
	}
	if k1 != k1Again {
		t.Fatalf("同一目标重连后应命中相同 agentStageKey 以保留断点续传：%q vs %q", k1, k1Again)
	}

	// 2. 安装失败分类：解压/校验错误必须清理，凭据/取消/断连必须保留续传缓存
	liveClient := &remote.Client{}
	if !shouldClearAgentStageOnInstallErr(context.Background(), liveClient, nil) {
		t.Fatal("安装脚本返回非零退出码（解压失败/SHA 不匹配）时应清理暂存缓存")
	}
	if shouldClearAgentStageOnInstallErr(context.Background(), liveClient, &secret.NeedError{Kind: secret.KindSudo}) {
		t.Fatal("缺少 sudo 密码时应保留续传缓存")
	}
	if shouldClearAgentStageOnInstallErr(context.Background(), liveClient, &remote.SudoError{Kind: "sudo-auth-mode"}) {
		t.Fatal("SudoError 时应保留续传缓存")
	}
	if shouldClearAgentStageOnInstallErr(context.Background(), liveClient, remote.ErrCanceled) {
		t.Fatal("用户取消时应保留续传缓存")
	}
	if shouldClearAgentStageOnInstallErr(context.Background(), liveClient, io.EOF) {
		t.Fatal("连接断开时应保留续传缓存")
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if shouldClearAgentStageOnInstallErr(canceledCtx, liveClient, nil) {
		t.Fatal("ctx 已取消时应保留续传缓存")
	}

	// 3. 并发操作 agentStages 与 clearAgentStageIf 无数据竞争，且不误清较新替换项
	var wg sync.WaitGroup
	testKey := "b078-concurrent-test-key"
	t.Cleanup(func() { clearAgentStage(testKey) })
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 20 {
				dir := fmt.Sprintf("/tmp/stage-%d-%d", id, j)
				st := &agentStage{stageDir: dir, remotePath: dir + "/agent.gz", state: &remote.UploadState{}}
				putAgentStage(testKey, st)
				if cur := getAgentStage(testKey); cur != nil {
					_ = cur.state.Done()
				}
				clearAgentStageIf(testKey, dir)
			}
		}(i)
	}
	wg.Wait()

	// 验证 clearAgentStageIf 不会误删已被替换的新 stageDir
	putAgentStage(testKey, &agentStage{stageDir: "/tmp/stage-new", remotePath: "/tmp/stage-new/agent", state: &remote.UploadState{}})
	clearAgentStageIf(testKey, "/tmp/stage-old")
	if got := getAgentStage(testKey); got == nil || got.stageDir != "/tmp/stage-new" {
		t.Fatalf("clearAgentStageIf 不应误清不匹配的较新暂存项：%+v", got)
	}
	clearAgentStageIf(testKey, "/tmp/stage-new")
	if got := getAgentStage(testKey); got != nil {
		t.Fatalf("匹配 stageDir 后应已清理：%+v", got)
	}

	// 4. 若内嵌了 amd64 agentbin，端到端验证 SHA-256 校验失败后清理缓存与远端暂存，下次重试不再死循环
	if bin, err := agentbin.Get("amd64"); err == nil && len(bin.Data) > 0 {
		isolateFerryHome(t)
		var installAttempt atomic.Int32
		var cleanedStage atomic.Bool
		var sftpOpens atomic.Int32

		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		signer, _ := ssh.NewSignerFromKey(priv)
		cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
		cfg.AddHostKey(signer)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		sftpHandlers := sftp.InMemHandler()
		_ = sftpHandlers.FileCmd.Filecmd(&sftp.Request{Method: "Mkdir", Filepath: "/tmp"})

		go func() {
			for {
				nc, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer nc.Close()
					sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
					if err != nil {
						return
					}
					defer sc.Close()
					go ssh.DiscardRequests(reqs)
					for nch := range chans {
						ch, creqs, err := nch.Accept()
						if err != nil {
							continue
						}
						go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
							for r := range creqs {
								if r.Type == "subsystem" && len(r.Payload) >= 4 && string(r.Payload[4:]) == "sftp" {
									sftpOpens.Add(1)
									_ = r.Reply(true, nil)
									go func() {
										defer ch.Close()
										srv := sftp.NewRequestServer(ch, sftpHandlers)
										_ = srv.Serve()
										_ = srv.Close()
									}()
									return
								}
								if r.Type != "exec" {
									_ = r.Reply(false, nil)
									continue
								}
								var p struct{ Cmd string }
								_ = ssh.Unmarshal(r.Payload, &p)
								_ = r.Reply(true, nil)
								go func(cmd string) {
									defer ch.Close()
									var code uint32
									switch {
									case strings.Contains(cmd, "echo @@agent"):
										_, _ = io.WriteString(ch, "x86_64\nhas-gzip\n")
									case strings.Contains(cmd, "agent SHA-256 mismatch"):
										if installAttempt.Add(1) == 1 {
											_, _ = io.WriteString(ch.Stderr(), "agent SHA-256 mismatch\n")
											code = 1
										} else {
											_, _ = fmt.Fprintf(ch, "@@version\n{\"sha256\":%q,\"proto\":%d}\n@@took 1 2\n", bin.SHA256, proto.Version)
										}
									case strings.HasPrefix(cmd, "rm -rf -- ") || strings.HasPrefix(cmd, "rm -f -- "):
										cleanedStage.Store(true)
									}
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
								}(p.Cmd)
							}
						}(ch, creqs)
					}
				}()
			}
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		c, err := remote.Dial(remote.Options{
			Host: "127.0.0.1", Port: port, User: "root",
			Auth: "password", Password: func() (string, error) { return "p", nil },
			HostKey: ssh.FingerprintSHA256(signer.PublicKey()),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		tg := &config.Target{Name: "t", Host: "127.0.0.1", Port: port, User: "root", FerryDir: "/opt/ferry"}
		eng := &Engine{File: &config.File{Targets: map[string]*config.Target{"t": tg}}, Rep: &recRep{}}
		sess := &session{conn: &conn{c: c, ferryDir: "/opt/ferry", label: "root@127.0.0.1"}, e: eng, t: tg}
		// 预置一个缓存项模拟上次上传完成的损坏暂存包（路径在 Windows/Linux 下均生效：MakePrivateDir 失败时走单文件上传）
		stageKey := agentStageKey(sess, bin.SHA256, ".gz")
		t.Cleanup(func() { clearAgentStage(stageKey) })
		if err := eng.ensureAgent(sess); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("首次安装应因 SHA-256 mismatch 失败，实际：%v", err)
		}
		if got := getAgentStage(stageKey); got != nil {
			t.Fatalf("SHA-256 mismatch 后必须清空 agentStages 缓存，实际仍存在：%+v", got)
		}
		if !cleanedStage.Load() {
			t.Fatal("SHA-256 mismatch 后应清理远端损坏的暂存文件/目录")
		}
		// 第 2 次重试应能重新上传并安装成功
		if err := eng.ensureAgent(sess); err != nil {
			t.Fatalf("第 2 次重试应安装成功，实际：%v", err)
		}
	}
}

// =============================================================================
// B079: forward_saved 软链/规范路径下 Relink 不自冲突，保存去重与清理路径一致
// =============================================================================

func TestB079ForwardSavedCanonicalPathRelinkDedupAndCleanup(t *testing.T) {
	home := setupSavedTunnelHome(t)
	realDir := filepath.Join(home, "real-proj")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	realCfg := filepath.Join(realDir, "ferry.yaml")
	if err := os.WriteFile(realCfg, []byte("version: 1\nproject: demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. 相对路径去重与清理（跨所有平台，不依赖符号链接权限）
	t.Chdir(realDir)
	saved, err := SaveTunnelPreset(SavedTunnel{Name: "pg", Config: realCfg, Target: "prod", Kind: "local", Port: 5432, LocalPort: 15432})
	if err != nil {
		t.Fatalf("保存规则失败：%v", err)
	}
	if _, err := SaveTunnelPreset(SavedTunnel{Name: "pg-rel-dup", Config: "ferry.yaml", Target: "prod", Kind: "local", Port: 5432, LocalPort: 15432}); err == nil {
		t.Fatal("相对路径指向同一配置时应命中保存去重")
	}
	removed, err := RemoveSavedTunnelsForTarget("ferry.yaml", "prod")
	if err != nil || removed != 1 {
		t.Fatalf("RemoveSavedTunnelsForTarget 传入相对路径应删除 1 条，实际 removed=%d err=%v", removed, err)
	}
	if _, err := GetSavedTunnel(saved.ID); err == nil {
		t.Fatal("相对路径清理后规则不应再存在")
	}

	// 2. 符号链接 / Windows 目录联接（Junction）别名场景
	linkParent := t.TempDir()
	linkDir := filepath.Join(linkParent, "link-proj")
	if err := os.Symlink(realDir, linkDir); err != nil {
		if runtime.GOOS == "windows" {
			// Windows 无管理员权限时可用目录联接（mklink /J）构造真实路径别名，确保回归用例在 Windows 同样实跑
			if out, jerr := exec.Command("cmd", "/c", "mklink", "/J", linkDir, realDir).CombinedOutput(); jerr != nil {
				t.Skipf("当前环境无法创建符号链接或目录联接：%v / %v (%s)", err, jerr, strings.TrimSpace(string(out)))
			}
			t.Cleanup(func() { _ = os.Remove(linkDir) })
		} else {
			t.Skipf("当前环境无法创建符号链接，跳过软链子用例：%v", err)
		}
	}
	linkCfg := filepath.Join(linkDir, "ferry.yaml")

	rule, err := SaveTunnelPreset(SavedTunnel{Name: "mysql", Config: linkCfg, Target: "prod", Kind: "local", Port: 3306, LocalPort: 13306})
	if err != nil {
		t.Fatalf("经软链路径保存规则失败：%v", err)
	}
	// 通过真实路径再次保存同一路由必须被去重拦截
	if _, err := SaveTunnelPreset(SavedTunnel{Name: "mysql-dup", Config: realCfg, Target: "prod", Kind: "local", Port: 3306, LocalPort: 13306}); err == nil {
		t.Fatal("软链别名与真实路径指向同一文件，SaveTunnelPreset 必须去重")
	}
	// CheckSavedTunnelRelink / RelinkSavedTunnels 在软链与真实路径间不得触发自身冲突（st-xxx 与 st-xxx）
	if err := CheckSavedTunnelRelink(linkCfg, realCfg); err != nil {
		t.Fatalf("同源软链别名 CheckSavedTunnelRelink 不得触发自冲突：%v", err)
	}
	// MoveWithSavedTunnels 对同源软链别名必须拒绝执行 move 回调
	if n, err := MoveWithSavedTunnels(linkCfg, realCfg, func() error {
		t.Fatal("同源软链路径不应执行 move 回调")
		return nil
	}); n != 0 || err == nil || strings.Contains(err.Error(), rule.ID) {
		t.Fatalf("同源 MoveWithSavedTunnels 应报路径相同错误而非自冲突，实际 n=%d err=%v", n, err)
	}
	// RelinkSavedTunnels 将软链路径规范重写为真实路径应成功且不自冲突
	moved, err := RelinkSavedTunnels(linkCfg, realCfg)
	if err != nil || moved != 1 {
		t.Fatalf("RelinkSavedTunnels(link -> real) 应成功迁移 1 条，实际 moved=%d err=%v", moved, err)
	}
	// 经软链别名调用 RemoveSavedTunnelsForTarget 也应成功删掉已存为真实路径的规则
	removed, err = RemoveSavedTunnelsForTarget(linkCfg, "prod")
	if err != nil || removed != 1 {
		t.Fatalf("经软链别名 RemoveSavedTunnelsForTarget 应删除 1 条，实际 removed=%d err=%v", removed, err)
	}
	// 空规则下 MoveWithSavedTunnels 对同源软链别名也必须拦截，不得误调 move()
	if n, err := MoveWithSavedTunnels(linkCfg, realCfg, func() error {
		t.Fatal("无规则时同源 MoveWithSavedTunnels 也不应执行 move 回调")
		return nil
	}); n != 0 || err == nil {
		t.Fatalf("无规则时同源 MoveWithSavedTunnels 应报错，实际 n=%d err=%v", n, err)
	}
}

// =============================================================================
// B080: netProxy 拦截回环、未指定与链路本地 SSRF 目标，同时保留公网与企业内网源
// =============================================================================

func TestB080NetProxyBlocksSSRFTargets(t *testing.T) {
	// 1. 精确 IP 分类验证
	blockedIPs := []string{
		"127.0.0.1", "127.255.255.254", "::1", "::ffff:127.0.0.1",
		"0.0.0.0", "0.1.2.3", "::", "::ffff:0.0.0.1",
		"169.254.169.254", "169.254.0.1", "fe80::1", "::ffff:169.254.169.254",
		"224.0.0.1", "ff02::1",
	}
	for _, s := range blockedIPs {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			t.Fatalf("ParseAddr(%q): %v", s, err)
		}
		if err := checkNetProxyAddr(addr); !errors.Is(err, errNetProxyBlocked) {
			t.Errorf("地址 %s 应当被拦截，实际：%v", s, err)
		}
	}
	allowedIPs := []string{
		"1.1.1.1", "8.8.8.8", "93.184.216.34",
		"2606:2800:220:1:248:1893:25c8:1946",
		"10.0.0.5", "172.16.0.10", "192.168.1.50",
	}
	for _, s := range allowedIPs {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			t.Fatalf("ParseAddr(%q): %v", s, err)
		}
		if err := checkNetProxyAddr(addr); err != nil {
			t.Errorf("公网/RFC1918 内网软件源地址 %s 不应被拦截，实际：%v", s, err)
		}
	}

	// 2. 启动默认生产配置（allowLoopback=false）的 netProxy 与本机诱饵服务
	var backendHits atomic.Int32
	bait := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendHits.Add(1)
		_, _ = io.WriteString(w, "SENSITIVE_LOCAL_SERVICE")
	}))
	defer bait.Close()
	baitURL, _ := url.Parse(bait.URL)
	_, baitPort, _ := net.SplitHostPort(baitURL.Host)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := serveNetProxy(ln)
	defer p.Close()

	pu, _ := url.Parse(p.URL)
	rawAuth := strings.TrimPrefix(p.URL, "http://")
	userPass, _, _ := strings.Cut(rawAuth, "@")
	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(userPass))

	// HTTP GET 直连拦截：127.0.0.1 / localhost / 十进制 IP / 十六进制 IP / 169.254.169.254
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	for _, targetURL := range []string{
		bait.URL + "/secret",
		"http://localhost:" + baitPort + "/secret",
		"http://sub.localhost:" + baitPort + "/secret",
		"http://2130706433:" + baitPort + "/secret",
		"http://0x7f000001:" + baitPort + "/secret",
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0:" + baitPort + "/secret",
	} {
		resp, err := client.Get(targetURL)
		if err != nil {
			t.Fatalf("HTTP GET %s 意外传输错误：%v", targetURL, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("HTTP GET %s 期望 403 Forbidden，实际 %d", targetURL, resp.StatusCode)
		}
	}

	// CONNECT 隧道拦截：127.0.0.1 / [::1] / [::ffff:127.0.0.1] / 0.0.0.0 / 0.1.2.3 / 169.254.169.254 / [fe80::1] / localhost
	sendConnect := func(host string) string {
		t.Helper()
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, "CONNECT "+host+" HTTP/1.1\r\nHost: "+host+"\r\nProxy-Authorization: "+authHeader+"\r\n\r\n")
		line, err := bufio.NewReader(c).ReadString('\n')
		if err != nil {
			t.Fatalf("读取 CONNECT %s 响应失败：%v", host, err)
		}
		return line
	}
	for _, host := range []string{
		baitURL.Host,
		"[::1]:" + baitPort,
		"[::ffff:127.0.0.1]:" + baitPort,
		"localhost:" + baitPort,
		"0.0.0.0:" + baitPort,
		"0.1.2.3:80",
		"[::]:80",
		"169.254.169.254:80",
		"[fe80::1]:80",
	} {
		if line := sendConnect(host); !strings.Contains(line, "403") {
			t.Errorf("CONNECT %s 期望 403 Forbidden，实际 %q", host, line)
		}
	}

	// 3. 即使本机配置了上游代理，DNS 解析为回环/元数据地址的域名仍必须在转发前拦截
	var upstreamHits atomic.Int32
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		_, _ = io.WriteString(w, "SHOULD_NOT_REACH_UPSTREAM")
	}))
	defer upSrv.Close()
	upURL, _ := url.Parse(upSrv.URL)
	p.proxyFunc = http.ProxyURL(upURL)
	p.lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "evil-loop.example":
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		case "evil-meta.example":
			return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
		default:
			return nil, errors.New("nxdomain")
		}
	}
	for _, host := range []string{"evil-loop.example:443", "evil-meta.example:80"} {
		if line := sendConnect(host); !strings.Contains(line, "403") {
			t.Errorf("经上游代理 CONNECT %s 期望 403 Forbidden，实际 %q", host, line)
		}
	}
	resp, err := client.Get("http://evil-loop.example:" + baitPort + "/x")
	if err != nil {
		t.Fatalf("HTTP GET evil-loop.example: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("经上游代理 HTTP GET 解析到 127.0.0.1 应返回 403，实际 %d", resp.StatusCode)
	}
	if backendHits.Load() != 0 || upstreamHits.Load() != 0 {
		t.Fatalf("被拦截的 SSRF 请求不得触达本机服务或上游代理：backend=%d upstream=%d", backendHits.Load(), upstreamHits.Load())
	}
}

// =============================================================================
// B081: 卸载防火墙认证遵循 FERRY_SSH_KEY / 显式 identityFile，避免盲选 ~/.ssh 首个加密私钥
// =============================================================================

func TestB081FirewallUninstallAuthHonorsEnvKeyAndAvoidsBlindSSHScan(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// 生成一把加密私钥和一把无口令私钥
	_, privEnc, _ := ed25519.GenerateKey(rand.Reader)
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(privEnc, "", []byte("top-secret"))
	if err != nil {
		t.Fatal(err)
	}
	encPEM := pem.EncodeToMemory(encBlock)

	_, privPlain, _ := ed25519.GenerateKey(rand.Reader)
	plainBlock, err := ssh.MarshalPrivateKey(privPlain, "")
	if err != nil {
		t.Fatal(err)
	}
	plainPEM := pem.EncodeToMemory(plainBlock)

	// ~/.ssh/id_ed25519 放加密私钥（如 GitHub 私钥）
	edPath := filepath.Join(sshDir, "id_ed25519")
	if err := os.WriteFile(edPath, encPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	tg := &config.Target{Name: "prod", Host: "10.0.0.1", Port: 22, User: "root", Auth: "key"}
	f := &config.File{Targets: map[string]*config.Target{"prod": tg}}

	// 1. 使用无口令 FERRY_SSH_KEY 时，即使 ~/.ssh/id_ed25519 已加密也不应锁死为 key-passphrase
	eEnvPlain := &Engine{
		File: f,
		Getenv: func(k string) string {
			if k == "FERRY_SSH_KEY" {
				return string(plainPEM)
			}
			return ""
		},
	}
	auth, err := eEnvPlain.FirewallUninstallAuthInfo("prod")
	if err != nil || auth.Method != "ssh-key-challenge" {
		t.Fatalf("无口令 FERRY_SSH_KEY 应为 ssh-key-challenge，实际：%+v err=%v", auth, err)
	}

	// 2. 使用加密的 FERRY_SSH_KEY_PROD 时（即便 ~/.ssh 无加密私钥），必须要求 key-passphrase 且禁止降级
	eEnvEnc := &Engine{
		File: f,
		Getenv: func(k string) string {
			switch k {
			case "FERRY_SSH_KEY_PROD":
				return string(encPEM)
			case "FERRY_SSH_KEY_PROD_PASSPHRASE":
				return "top-secret"
			}
			return ""
		},
	}
	authEnc, err := eEnvEnc.FirewallUninstallAuthInfo("prod")
	if err != nil || authEnc.Method != "key-passphrase" || authEnc.CanPasswordFallback {
		t.Fatalf("加密 FERRY_SSH_KEY_PROD 应要求 key-passphrase 且不可降级，实际：%+v err=%v", authEnc, err)
	}
	if !strings.Contains(authEnc.Prompt, "FERRY_SSH_KEY_PROD") {
		t.Fatalf("提示文案应指明环境变量私钥来源：%q", authEnc.Prompt)
	}
	if err := eEnvEnc.verifySSHKeyLive(tg, ""); err == nil {
		t.Fatal("verifySSHKeyLive 不应允许绕过加密 FERRY_SSH_KEY 的实时口令校验")
	}

	// 2b. 端到端验证 verifyKeyPassphrase 支持加密 FERRY_SSH_KEY 且只认实时输入的口令
	pubEnc, _ := ssh.NewPublicKey(privEnc.Public())
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := ssh.NewSignerFromKey(hostPriv)
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), pubEnc.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("key rejected")
		},
	}
	srvCfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer nc.Close()
				sc, chans, reqs, err := ssh.NewServerConn(nc, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					_ = nch.Reject(ssh.Prohibited, "no channels")
				}
			}()
		}
	}()
	liveTarget := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "root",
		Auth: "key", HostKey: ssh.FingerprintSHA256(hostSigner.PublicKey()),
	}
	ks := eEnvEnc.resolveEncryptedFirewallKey(liveTarget, nil)
	if ks == nil || ks.envName != "FERRY_SSH_KEY_PROD" {
		t.Fatalf("未解析出环境变量加密私钥：%+v", ks)
	}
	if err := eEnvEnc.verifyKeyPassphrase(liveTarget, ssh.FingerprintSHA256(hostSigner.PublicKey()), ks, "wrong-pass"); err == nil {
		t.Fatal("错误口令不应通过 verifyKeyPassphrase")
	}
	if err := eEnvEnc.verifyKeyPassphrase(liveTarget, ssh.FingerprintSHA256(hostSigner.PublicKey()), ks, "top-secret"); err != nil {
		t.Fatalf("正确实时口令应通过 verifyKeyPassphrase：%v", err)
	}

	// 3. 显式配置无口令 IdentityFile 时，不因 ~/.ssh/id_ed25519 加密而被锁死
	customPlain := filepath.Join(t.TempDir(), "server_key")
	if err := os.WriteFile(customPlain, plainPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	tgCustom := &config.Target{Name: "custom", Host: "10.0.0.2", Port: 22, User: "root", Auth: "key", IdentityFile: customPlain}
	eCustom := &Engine{File: &config.File{Targets: map[string]*config.Target{"custom": tgCustom}}, Getenv: func(string) string { return "" }}
	if auth, err := eCustom.FirewallUninstallAuthInfo("custom"); err != nil || auth.Method != "ssh-key-challenge" {
		t.Fatalf("显式无口令私钥应为 ssh-key-challenge，实际：%+v err=%v", auth, err)
	}

	// 4. 未填 IdentityFile 且 ~/.ssh 仅有唯一加密私钥：存在持有密钥的 ssh-agent 或 live conn 未解锁该私钥时走 ssh-key-challenge，否则走 key-passphrase
	origAgentHasKeys := sshAgentHasKeys
	sshAgentHasKeys = func(func(string) string) bool { return false }
	t.Cleanup(func() { sshAgentHasKeys = origAgentHasKeys })
	eNoAgent := &Engine{File: f, Getenv: func(string) string { return "" }}
	if auth := eNoAgent.firewallUninstallAuthForConn(tg, nil); auth.Method != "key-passphrase" {
		t.Fatalf("唯一默认加密私钥且无 ssh-agent 时应为 key-passphrase，实际：%+v", auth)
	}
	if auth := eNoAgent.firewallUninstallAuthForConn(tg, &conn{unlockedKeys: nil}); auth.Method != "ssh-key-challenge" {
		t.Fatalf("活跃连接未解锁该加密私钥（由 ssh-agent 登录）时应为 ssh-key-challenge，实际：%+v", auth)
	}
	sshAgentHasKeys = func(getenv func(string) string) bool {
		return getenv != nil && getenv("SSH_AUTH_SOCK") == "/tmp/agent.sock"
	}
	eWithAgent := &Engine{File: f, Getenv: func(k string) string {
		if k == "SSH_AUTH_SOCK" {
			return "/tmp/agent.sock"
		}
		return ""
	}}
	if auth := eWithAgent.firewallUninstallAuthForConn(tg, nil); auth.Method != "ssh-key-challenge" {
		t.Fatalf("存在持有密钥的 ssh-agent 时不应盲选未配置的 ~/.ssh 加密私钥，实际：%+v", auth)
	}
	sshAgentHasKeys = func(func(string) string) bool { return false }

	// 5. ~/.ssh 同时存在加密 id_ed25519 与无口令 id_rsa，且未填 IdentityFile → 不应盲选 id_ed25519 锁死卸载
	rsaPath := filepath.Join(sshDir, "id_rsa")
	if err := os.WriteFile(rsaPath, plainPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if auth := eNoAgent.firewallUninstallAuthForConn(tg, nil); auth.Method != "ssh-key-challenge" {
		t.Fatalf("~/.ssh 存在多个默认私钥时不得盲选首个加密私钥，实际：%+v", auth)
	}
}

// =============================================================================
// B082: Terminal 退出后 measureLatency 绝不回调 OnLatency，且重试路径不遗留孤儿 terminal-open
// =============================================================================

func TestB082TerminalLatencyGuardAndNoOrphanAuditOnRetry(t *testing.T) {
	// 1. 精确复现竞态窗口：probe 刚返回时主协程关闭 stop 并 detach，OnLatency 绝不再被调用
	probeEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	done := make(chan struct{})
	stop := make(chan struct{})
	var detached atomic.Bool
	var callsAfterDetach atomic.Int32

	guard := &latencyGuard{
		report: func(float64, bool) {
			if detached.Load() {
				callsAfterDetach.Add(1)
			}
		},
	}
	go func() {
		defer close(done)
		runMeasureLatency(func(time.Duration, time.Duration) (time.Duration, error) {
			select {
			case <-probeEntered:
			default:
				close(probeEntered)
			}
			<-releaseProbe
			return 12 * time.Millisecond, nil
		}, guard.emit, 10*time.Millisecond, stop)
	}()

	<-probeEntered
	close(stop)
	guard.detach()
	detached.Store(true)
	close(releaseProbe)
	<-done
	if n := callsAfterDetach.Load(); n != 0 {
		t.Fatalf("detach 后 OnLatency 绝不应被调用，实际调用 %d 次", n)
	}

	// 2. 验证正在执行中的 OnLatency 必须在 detach() 返回前结束
	inCallback := make(chan struct{})
	releaseCallback := make(chan struct{})
	var callbackFinished atomic.Bool
	g2 := &latencyGuard{
		report: func(float64, bool) {
			close(inCallback)
			<-releaseCallback
			callbackFinished.Store(true)
		},
	}
	go g2.emit(5, false)
	<-inCallback
	detachDone := make(chan struct{})
	go func() {
		g2.detach()
		close(detachDone)
	}()
	select {
	case <-detachDone:
		t.Fatal("OnLatency 尚未执行完时 detach() 不应提前返回")
	case <-time.After(30 * time.Millisecond):
	}
	close(releaseCallback)
	<-detachDone
	if !callbackFinished.Load() {
		t.Fatal("detach() 返回时进行中的 OnLatency 必须已完成")
	}

	// 3. 端到端验证：复用已断开的连接打开 Terminal 触发自动重连重试时，审计日志仅有 1 对配对的 terminal-open/close（零孤儿）
	isolateFerryHome(t)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return nil, nil },
		PasswordCallback:  func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var connNum atomic.Int32
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			n := connNum.Add(1)
			go func(nc net.Conn, idx int32) {
				defer nc.Close()
				sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go func() {
					for r := range reqs {
						if r.WantReply {
							_ = r.Reply(true, nil)
						}
					}
				}()
				for nch := range chans {
					ch, creqs, err := nch.Accept()
					if err != nil {
						continue
					}
					go func(ch ssh.Channel, creqs <-chan *ssh.Request) {
						for r := range creqs {
							switch r.Type {
							case "pty-req":
								_ = r.Reply(true, nil)
							case "shell":
								if idx == 1 {
									// 第 1 条连接在启动 shell 前底层断连（返回 io.EOF，未触发 OnStart），触发 attempt 0 -> attempt 1 自动重连
									_ = sc.Close()
									return
								}
								_ = r.Reply(true, nil)
								go func() {
									_, _ = io.WriteString(ch, "welcome\r\n")
									time.Sleep(20 * time.Millisecond)
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
									_ = ch.Close()
								}()
							case "exec":
								_ = r.Reply(true, nil)
								go func() {
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
									_ = ch.Close()
								}()
							default:
								_ = r.Reply(false, nil)
							}
						}
					}(ch, creqs)
				}
			}(nc, n)
		}
	}()

	dir := t.TempDir()
	keyPath := writeTestKey(t, dir)
	pool := NewPool(time.Minute)
	defer pool.Close()

	tg := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "root",
		Auth: "key", IdentityFile: keyPath, HostKey: ssh.FingerprintSHA256(signer.PublicKey()), Plain: true,
	}
	f := &config.File{Path: filepath.Join(dir, "ferry.yaml"), Project: "demo", Targets: map[string]*config.Target{"prod": tg}}

	// 先建立第 1 条连接放进连接池
	e0 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
	s0, err := e0.connectSSH(tg)
	if err != nil {
		t.Fatal(err)
	}
	s0.close()

	var termReturned atomic.Bool
	var latencyAfterReturn atomic.Int32
	var out bytes.Buffer
	e1 := &Engine{File: f, Pool: pool, Rep: &recRep{}}
	code, err := e1.Terminal("prod", TermIO{
		Cols: 80, Rows: 24,
		Stdin:  bytes.NewReader(nil),
		Stdout: &out,
		OnLatency: func(float64, bool) {
			if termReturned.Load() {
				latencyAfterReturn.Add(1)
			}
		},
	})
	termReturned.Store(true)
	if err != nil || code != 0 {
		t.Fatalf("重连重试后 Terminal 应成功退出，实际 code=%d err=%v", code, err)
	}
	if gotConns := connNum.Load(); gotConns < 2 {
		t.Fatalf("应触发断连重试建立第 2 条连接，实际连接数 %d", gotConns)
	}
	time.Sleep(40 * time.Millisecond)
	if n := latencyAfterReturn.Load(); n != 0 {
		t.Fatalf("Terminal 返回后不应再触发 OnLatency，实际 %d 次", n)
	}

	opens, err := LocalAuditLog(proto.AuditQuery{Kind: "terminal-open"}, "demo", "prod")
	if err != nil {
		t.Fatal(err)
	}
	closes, err := LocalAuditLog(proto.AuditQuery{Kind: "terminal-close"}, "demo", "prod")
	if err != nil {
		t.Fatal(err)
	}
	if len(opens) != 1 || len(closes) != 1 {
		t.Fatalf("重试路径不得产生孤儿审计：opens=%d closes=%d", len(opens), len(closes))
	}
	if opens[0].Session == "" || opens[0].Session != closes[0].Session {
		t.Fatalf("terminal-open 与 terminal-close 会话号必须一致：%q vs %q", opens[0].Session, closes[0].Session)
	}
}

// =============================================================================
// B085: SyncServerTime 兼容 BusyBox/Alpine 的整数 Unix 秒回退
// =============================================================================

func TestB085SyncServerTimeBusyBoxIntegerSecondsFallback(t *testing.T) {
	if !strings.Contains(serverClockSet, `date -u -s "@$stamp"`) || !strings.Contains(serverClockSet, `date -u -s "@${stamp%%.*}"`) {
		t.Fatalf("serverClockSet 必须支持纳秒优先与整数秒回退：%s", serverClockSet)
	}

	// 1. 若系统有 POSIX sh，使用假 BusyBox date（拒绝小数秒、接受整数秒）真实执行 serverClockSet
	if shPath, err := exec.LookPath("sh"); err == nil && runtime.GOOS != "windows" {
		binDir := t.TempDir()
		recFile := filepath.Join(binDir, "date.log")
		fakeDate := filepath.Join(binDir, "date")
		script := fmt.Sprintf("#!/bin/sh\nfor arg in \"$@\"; do\n  case \"$arg\" in\n    @*.*)\n      echo \"date: invalid date '$arg'\" >&2\n      exit 1\n      ;;\n    @*)\n      printf '%%s\\n' \"$arg\" > %s\n      exit 0\n      ;;\n  esac\ndone\nexit 1\n", shQuote(recFile))
		if err := os.WriteFile(fakeDate, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(shPath, "-c", serverClockSet)
		cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		cmd.Stdin = strings.NewReader("1735300000.123456789\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("BusyBox date 模拟执行失败：%v (%s)", err, string(out))
		}
		got, err := os.ReadFile(recFile)
		if err != nil || strings.TrimSpace(string(got)) != "@1735300000" {
			t.Fatalf("BusyBox 回退应传入整数秒 @1735300000，实际：%q %v", string(got), err)
		}
	}

	// 2. 跨平台 SSH 端到端测试：服务端模拟 BusyBox（只解析去小数后的整数秒）验证 SyncServerTime 完整链路
	isolateFerryHome(t)
	var syncedSec atomic.Int64
	d := newServeSSHDWithExec(t, func(cmd string, ch ssh.Channel) uint32 {
		switch {
		case cmd == serverClockSet:
			raw, err := io.ReadAll(ch)
			if err != nil {
				return 1
			}
			stamp := strings.TrimSpace(string(raw))
			// 模拟 BusyBox：含小数点时按脚本逻辑截取 ${stamp%%.*}
			secStr, _, _ := strings.Cut(stamp, ".")
			sec, err := strconv.ParseInt(secStr, 10, 64)
			if err != nil || sec <= 0 {
				return 1
			}
			syncedSec.Store(sec)
			return 0
		case strings.HasPrefix(cmd, "logger "):
			return 0
		default:
			return 127
		}
	})
	tg := &config.Target{
		Name: "alpine", Host: "127.0.0.1", Port: d.port, User: "root",
		Auth: "password", HostKey: ssh.FingerprintSHA256(d.key), Plain: true,
	}
	e := &Engine{
		File: &config.File{Targets: map[string]*config.Target{"alpine": tg}},
		Rep:  &recRep{},
		Getenv: func(key string) string {
			if key == secret.PasswordEnv(tg.Name) {
				return "p"
			}
			return ""
		},
	}
	before := time.Now().Unix()
	if err := e.SyncServerTime("alpine"); err != nil {
		t.Fatalf("SyncServerTime(BusyBox) 失败：%v", err)
	}
	after := time.Now().Unix()
	if got := syncedSec.Load(); got < before || got > after {
		t.Fatalf("BusyBox 同步后的整数秒不在预期范围 [%d, %d]：实际 %d", before, after, got)
	}
}
