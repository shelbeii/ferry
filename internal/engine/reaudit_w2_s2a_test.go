package engine

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	sshagent "golang.org/x/crypto/ssh/agent"

	"github.com/captain/ferry/internal/agent"
	"github.com/captain/ferry/internal/ai"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/jdk"
	"github.com/captain/ferry/internal/nginxrt"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/secret"
	"github.com/captain/ferry/internal/swtpl"
)

// =============================================================================
// R09 (B061): FetchSQLiteSnapshot 以 root 读非 root WAL 库时优先降权，无法降权时先拷贝入 $dir
// =============================================================================

func TestR09SQLiteSnapshotPrivilegeDropAndSafeWALFallback(t *testing.T) {
	script := buildSQLiteSnapshotScript("/var/lib/myapp/app.db", "/tmp/ferry-sqlite-r09", "/tmp/ferry-sqlite-r09/snapshot.db", "deploy")

	// (a) 静态结构核验：检测 root + 非 root 属主、使用隔离 $drop_dir 降权流式写回 root 独占 $dir（绝不将 $dir 交予非 root 或使用通配符 chmod）、无降权时先拷贝进 $dir
	for _, must := range []string{
		`id -u`,
		`stat -c '%u:%g'`,
		`getent passwd`,
		`setpriv --reuid="$src_uid" --regid="$src_gid" --clear-groups`,
		`runuser -u "$src_user"`,
		`su -s /bin/sh "$src_user" -c`,
		`drop_dir=$(mktemp -d /tmp/ferry-sqlite-drop.XXXXXXXX)`,
		`chown -- "$src_uid:$src_gid" "$drop_dir"`,
		`exec cat -- "$b_dst"`,
		`chown -- "$sudo_owner" "$dir"`,
		`chown -- "$sudo_owner" "$f"`,
		`cp -f -- "$src" "$stage_src"`,
		`sh -c "$backup_sh" _ "$stage_src" "$stage_uri" "$dst"`,
	} {
		if !strings.Contains(script, must) {
			t.Errorf("SQLite 快照脚本缺少关键逻辑 %q：\n%s", must, script)
		}
	}
	for _, forbid := range []string{
		"umask 077",
		`|| sqlite3 "$src"`,
		`id -nu`,
		`chown -- "$src_uid:$src_gid" "$dir"`,
		`chown "$src_uid:$src_gid" -- "$dir"`,
		`chmod -- 600 "$dir"/*`,
		`chmod 600 -- "$dir"/*`,
		`chown -R -- 0:0 "$dir"`,
		`chown -R 0:0 -- "$dir"`,
	} {
		if strings.Contains(script, forbid) {
			t.Errorf("SQLite 快照脚本不得包含 %q：\n%s", forbid, script)
		}
	}

	// (b) 在 POSIX sh 环境模拟真实分支执行（Linux / macOS）
	if runtime.GOOS == "windows" {
		return
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("缺少 sh")
	}

	writeStub := func(binDir, name, body string) {
		t.Helper()
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 子测试 1：root 访问非 root DB 且 setpriv 可用 -> 必须降权运行且先后切换并恢复 $dir 属主，绝不在原库目录建文件
	t.Run("root-drops-privs-via-setpriv-and-restores-dir-owner", func(t *testing.T) {
		tmp := t.TempDir()
		appDir := filepath.Join(tmp, "app")
		outDir := filepath.Join(tmp, "out")
		binDir := filepath.Join(tmp, "bin")
		logFile := filepath.Join(tmp, "trace.log")
		if err := os.MkdirAll(appDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		srcDB := filepath.Join(appDir, "app.db")
		// 写入最小 SQLite WAL 头（偏移 18-19 字节均为 0x02），且不创建 -shm
		hdr := make([]byte, 100)
		copy(hdr, "SQLite format 3\x00")
		hdr[18], hdr[19] = 2, 2
		if err := os.WriteFile(srcDB, hdr, 0o644); err != nil {
			t.Fatal(err)
		}

		writeStub(binDir, "id", `echo 0`)
		writeStub(binDir, "stat", `echo 1000:1000`)
		writeStub(binDir, "getent", `echo "appuser:x:1000:1000::/home/appuser:/sbin/nologin"`)
		writeStub(binDir, "chown", fmt.Sprintf(`printf 'chown %%s\n' "$*" >> %s`, shQuote(logFile)))
		writeStub(binDir, "setpriv", fmt.Sprintf(`printf 'setpriv %%s\n' "$*" >> %s
while [ $# -gt 0 ]; do
  if [ "$1" = "--" ]; then shift; break; fi
  shift
done
exec "$@"`, shQuote(logFile)))
		writeStub(binDir, "sqlite3", fmt.Sprintf(`printf 'sqlite3 %%s\n' "$*" >> %s
# 模拟 .backup 生成目标文件
for arg in "$@"; do
  case "$arg" in
    .backup\ \'*\')
      dst=${arg#.backup \'}
      dst=${dst%%\'}
      printf 'SNAP_OK' > "$dst"
      exit 0
      ;;
  esac
done
exit 1`, shQuote(logFile)))

		snap := filepath.Join(outDir, "snapshot.db")
		sc := buildSQLiteSnapshotScript(srcDB, outDir, snap, "deploy")
		cmd := exec.Command(sh, "-c", sc)
		cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("降权快照脚本失败：%v\n%s", err, out)
		}
		traceB, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		trace := string(traceB)
		if strings.Contains(trace, "chown -- 1000:1000 "+outDir) {
			t.Fatalf("不得将最终快照目录 $dir 属主交予非 root 用户：\n%s", trace)
		}
		if !strings.Contains(trace, "chown -- 1000:1000 /tmp/ferry-sqlite-drop.") {
			t.Fatalf("降权前未将隔离 $drop_dir 授权给原库属主：\n%s", trace)
		}
		if !strings.Contains(trace, "setpriv --reuid=1000 --regid=1000 --clear-groups -- sh -c") {
			t.Fatalf("未使用 setpriv 降权执行备份：\n%s", trace)
		}
		if !strings.Contains(trace, "chown -- deploy "+outDir) || !strings.Contains(trace, "chown -- deploy "+snap) {
			t.Fatalf("最终未显式设置 $dir 与 $dst 属主：\n%s", trace)
		}
		gotSnap, err := os.ReadFile(snap)
		if err != nil || string(gotSnap) != "SNAP_OK" {
			t.Fatalf("降权流式写回 $dst 失败：got=%q err=%v", gotSnap, err)
		}
		ents, _ := os.ReadDir(appDir)
		if len(ents) != 1 || ents[0].Name() != "app.db" {
			t.Fatalf("原库目录不得遗留任何新文件：%v", ents)
		}
	})

	// 子测试 2：root 访问非 root WAL 库（无 -shm）且所有降权工具均不可用 -> 绝不能以 root 直接用 sqlite3 打开 $src，必须先拷入 $dir/stage.db
	t.Run("root-without-priv-drop-copies-wal-db-into-dir-before-opening", func(t *testing.T) {
		tmp := t.TempDir()
		appDir := filepath.Join(tmp, "app")
		outDir := filepath.Join(tmp, "out")
		binDir := filepath.Join(tmp, "bin")
		logFile := filepath.Join(tmp, "trace.log")
		if err := os.MkdirAll(appDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		srcDB := filepath.Join(appDir, "app.db")
		hdr := make([]byte, 100)
		copy(hdr, "SQLite format 3\x00")
		hdr[18], hdr[19] = 2, 2
		if err := os.WriteFile(srcDB, hdr, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srcDB+"-wal", []byte("WAL_DATA"), 0o644); err != nil {
			t.Fatal(err)
		}

		writeStub(binDir, "id", `echo 0`)
		writeStub(binDir, "stat", `echo 1000:1000`)
		writeStub(binDir, "getent", `exit 1`)
		writeStub(binDir, "setpriv", `exit 1`)
		writeStub(binDir, "runuser", `exit 1`)
		writeStub(binDir, "su", `exit 1`)
		writeStub(binDir, "chown", `exit 0`)
		writeStub(binDir, "sqlite3", fmt.Sprintf(`printf 'sqlite3 %%s\n' "$*" >> %s
for arg in "$@"; do
  case "$arg" in
    .backup\ \'*\')
      dst=${arg#.backup \'}
      dst=${dst%%\'}
      printf 'LOCAL_SNAP_OK' > "$dst"
      exit 0
      ;;
  esac
done
exit 1`, shQuote(logFile)))

		snap := filepath.Join(outDir, "snapshot.db")
		sc := buildSQLiteSnapshotScript(srcDB, outDir, snap, "deploy")
		cmd := exec.Command(sh, "-c", sc)
		cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("无降权回退快照脚本失败：%v\n%s", err, out)
		}
		traceB, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		trace := string(traceB)
		if strings.Contains(trace, srcDB) {
			t.Fatalf("无法降权时绝不能以 root 直接用 sqlite3 打开原库 %s：\n%s", srcDB, trace)
		}
		wantStage := filepath.Join(outDir, "stage.db")
		if !strings.Contains(trace, wantStage) {
			t.Fatalf("应在 $dir 内拷贝后的 %s 上执行本地快照：\n%s", wantStage, trace)
		}
		// 确认 stage.db 及伴生文件已清理且原库目录无 -shm
		if _, err := os.Stat(srcDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("原库目录不应产生 -shm 文件")
		}
		if _, err := os.Stat(wantStage); !os.IsNotExist(err) {
			t.Fatalf("本地暂存文件 stage.db 应在快照完成后清理")
		}
	})
}

// =============================================================================
// R10 + R18 (B180 / B077): FollowOffset 安全断点追踪、信号 trap exit 0 与 BusyBox readlink -f
// =============================================================================

func TestR10AndR18LogsSafeFollowOffsetTrapsAndBusyBoxCanonPath(t *testing.T) {
	// 1. followCmdWithBaseAndOffset 带 FollowOffset > 0：初次 tail -c +<offset> -f，轮转后 tail -n +1 -f，无裸 tail -F
	cmdOffset := followCmdWithBaseAndOffset(LogOptions{Lines: 50, Follow: true}, "/opt/app/running/logs/app.log", "/opt/app/running", 1234)
	for _, must := range []string{
		"canon_path()",
		`[ -e "$1" ] || return 1`,
		`readlink -f -- "$1"`,
		"safe_log",
		`tail -c +1234 -f -- "$target"`,
		`tail -n +1 -f -- "$target"`,
		"sleep 5 & sp=$!",
		`wait "$sp" || exit 0`,
		`exit 0'\'' INT TERM HUP`,
		`*/backup-env/*|*/software/env/*`,
	} {
		if !strings.Contains(cmdOffset, must) {
			t.Errorf("followCmdWithBaseAndOffset(offset=1234) 缺少 %q：\n%s", must, cmdOffset)
		}
	}
	if strings.Contains(cmdOffset, " -F ") {
		t.Fatalf("不得生成裸 tail -F：\n%s", cmdOffset)
	}
	if strings.Contains(cmdOffset, "while sleep 5") {
		t.Fatalf("不得使用会延迟响应 SIGTERM/SIGHUP 的 while sleep 5：\n%s", cmdOffset)
	}

	// 2. 通配符追踪同样具备拆分 EXIT / INT TERM HUP(exit 0) trap 与可中断 sleep 5
	cmdGlob := followCmdWithBase(LogOptions{Lines: 30, Follow: true}, "/opt/app/running/logs/*.log", "/opt/app/running")
	for _, must := range []string{
		"canon_path()",
		`readlink -f -- "$1"`,
		"sleep 5 & sp=$!",
		`wait "$sp" || exit 0`,
		`exit 0'\'' INT TERM HUP`,
	} {
		if !strings.Contains(cmdGlob, must) {
			t.Errorf("通配符 followCmd 缺少 %q：\n%s", must, cmdGlob)
		}
	}

	// 3. resolveSafeFollowCmd 防御旧版 agent：放行 journalctl/docker compose，自动升级旧版 tail -c +N -F，拒绝任意命令
	if got, err := resolveSafeFollowCmd(proto.LogTail{Follow: "journalctl -u demo.service -f"}, LogOptions{Follow: true}); err != nil || got != "journalctl -u demo.service -f" {
		t.Fatalf("应放行 journalctl：got=%q err=%v", got, err)
	}
	if got, err := resolveSafeFollowCmd(proto.LogTail{Follow: "docker compose -p 'shop' logs -f -- 'api'"}, LogOptions{Follow: true}); err != nil || !strings.HasPrefix(got, "docker compose ") {
		t.Fatalf("应放行 docker compose：got=%q err=%v", got, err)
	}
	upgraded, err := resolveSafeFollowCmd(proto.LogTail{
		Run:    proto.LogRun{Current: true, Dir: "/opt/app/running"},
		Follow: "tail -c +456 -F -- '/opt/app/running/logs/app.log'",
	}, LogOptions{Lines: 20, Follow: true})
	if err != nil {
		t.Fatalf("应自动将旧版 agent 的 tail -c +456 -F 升级为安全脚本：%v", err)
	}
	if !strings.Contains(upgraded, "safe_log") || !strings.Contains(upgraded, `tail -c +456 -f -- "$target"`) || strings.Contains(upgraded, " -F ") {
		t.Fatalf("旧版 tail -F 升级结果不符：\n%s", upgraded)
	}
	for _, bad := range []string{"tail -F /etc/shadow", "cat /etc/shadow", "sh -c 'id'", "tail -c +1 -F -- '/opt/a'bc'", "tail -c +1 -F -- '/opt/a''"} {
		if _, err := resolveSafeFollowCmd(proto.LogTail{Follow: bad}, LogOptions{Follow: true}); err == nil {
			t.Errorf("应拒绝不受信任的 Follow 命令 %q", bad)
		}
	}
	if upQ, err := resolveSafeFollowCmd(proto.LogTail{
		Run:    proto.LogRun{Current: true, Dir: "/opt/it's"},
		Follow: `tail -c +99 -F -- '/opt/it'\''s/app.log'`,
	}, LogOptions{Lines: 10, Follow: true}); err != nil || !strings.Contains(upQ, `tail -c +99 -f -- "$target"`) {
		t.Fatalf("应正确反转义含单引号的旧版路径：err=%v cmd=%s", err, upQ)
	}

	// 4. Engine.Logs 端到端测试：Stream=true + FollowOffset=1234 + 预读 Text.Lines 时，先输出初始行、回调 Loaded，再以安全脚本追踪
	isolateFerryHome(t)
	var mu sync.Mutex
	var capturedCmds []string
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	sshCfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	sshCfg.AddHostKey(signer)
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
				sc, chans, reqs, err := ssh.NewServerConn(nc, sshCfg)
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
							if r.Type == "pty-req" {
								_ = r.Reply(true, nil)
								continue
							}
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							var p struct{ Cmd string }
							_ = ssh.Unmarshal(r.Payload, &p)
							_ = r.Reply(true, nil)
							mu.Lock()
							capturedCmds = append(capturedCmds, p.Cmd)
							mu.Unlock()
							go func(cmd string) {
								defer ch.Close()
								if strings.Contains(cmd, " logtail") {
									_, _ = io.Copy(io.Discard, ch)
									lt := proto.LogTail{
										Run:          proto.LogRun{Current: true, Dir: "/opt/shop/apps/api/running"},
										Text:         proto.LogText{File: "logs/app.log", Lines: []string{"initial-line-1", "initial-line-2"}},
										Stream:       true,
										Path:         "/opt/shop/apps/api/running/logs/app.log",
										FollowOffset: 1234,
									}
									b, _ := json.Marshal(lt)
									res := proto.Result{T: "result", RC: proto.CodeOK, Data: b}
									rb, _ := json.Marshal(res)
									_, _ = ch.Write(append(rb, '\n'))
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
									return
								}
								_, _ = io.WriteString(ch, "streamed-line-3\n")
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							}(p.Cmd)
						}
					}(ch, creqs)
				}
			}()
		}
	}()
	tg := &config.Target{Name: "prod", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "root", Auth: "password", HostKey: ssh.FingerprintSHA256(signer.PublicKey()), Root: "/opt/shop"}
	f := &config.File{
		Project: "shop",
		Targets: map[string]*config.Target{"prod": tg},
		Apps:    []*config.App{{Name: "api", Type: "binary", Artifact: config.Artifact{Path: "bin/api"}, Service: config.Service{Unit: "shop-api.service"}}},
	}
	pool := NewPool(time.Minute)
	defer pool.Close()
	e := &Engine{File: f, Pool: pool, Rep: &recRep{}, Getenv: func(k string) string {
		if k == secret.PasswordEnv(tg.Name) {
			return "p"
		}
		return ""
	}}
	s0, err := e.connectSSH(tg)
	if err != nil {
		t.Fatalf("connectSSH 失败：%v", err)
	}
	s0.conn.agent = "/opt/ferry/ferry-agent-x"
	// 标记常驻 agent 已失败冷却，令 logtail 走一次性 exec 以便假 sshd 截获返回自定义 LogTail
	s0.conn.srvFailedAt = time.Now()
	s0.close()

	var out bytes.Buffer
	var loadedSawInitial bool
	err = e.Logs("prod", "api", LogOptions{
		File:   true,
		Path:   "logs/app.log",
		Lines:  50,
		Follow: true,
		Loaded: func() {
			loadedSawInitial = strings.Contains(out.String(), "initial-line-1") && strings.Contains(out.String(), "initial-line-2")
		},
	}, &out, nil)
	if err != nil {
		t.Fatalf("Engine.Logs 失败：%v", err)
	}
	if !loadedSawInitial {
		t.Fatalf("Loaded 回调触发前应先输出预读的 Text.Lines，实际输出：%q", out.String())
	}
	if !strings.Contains(out.String(), "streamed-line-3") {
		t.Fatalf("应收到流式追踪输出，实际：%q", out.String())
	}
	mu.Lock()
	cmds := append([]string(nil), capturedCmds...)
	mu.Unlock()
	foundSafeFollow := false
	for _, cmd := range cmds {
		if strings.Contains(cmd, `tail -c +1234 -f -- "$target"`) && strings.Contains(cmd, "safe_log") && !strings.Contains(cmd, " -F ") {
			foundSafeFollow = true
		}
	}
	if !foundSafeFollow {
		t.Fatalf("未看到带 safe_log 与 tail -c +1234 -f 的安全追踪命令：%v", cmds)
	}

	// 5. POSIX sh 实测 R18：收到 SIGTERM 时立即中断 sleep 5 并以退出码 0 退出（不拖满 5s，不泄漏）
	if runtime.GOOS != "windows" {
		if sh, err := exec.LookPath("sh"); err == nil {
			dir := t.TempDir()
			logFile := filepath.Join(dir, "app.log")
			if err := os.WriteFile(logFile, []byte("hello-r18\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			followShell := followCmdWithBaseAndOffset(LogOptions{Lines: 10, Follow: true}, filepath.ToSlash(logFile), filepath.ToSlash(dir), 1)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			// 使用 exec 直连 followShell 内的 sh 进程（避免外层 sh 套娃拦截信号）
			cmd := exec.CommandContext(ctx, sh, "-c", "exec "+followShell)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 32)
			n, _ := stdout.Read(buf)
			if !strings.Contains(string(buf[:n]), "hello-r18") {
				t.Fatalf("未读到初始日志：%q", string(buf[:n]))
			}
			// 稍等让脚本进入 sleep 5 & sp=$!; wait "$sp"
			time.Sleep(100 * time.Millisecond)
			stopAt := time.Now()
			_ = cmd.Process.Signal(syscall.SIGTERM)
			waitErr := cmd.Wait()
			elapsed := time.Since(stopAt)
			if waitErr != nil {
				t.Fatalf("followCmd 收到信号后应以退出码 0 退出，实际：%v", waitErr)
			}
			if elapsed > 1500*time.Millisecond {
				t.Fatalf("followCmd 响应中断耗时过长（%v），疑似被 sleep 5 阻塞", elapsed)
			}
		}
	}
}

// =============================================================================
// R12 (B125): 静态站点 ACME HTTP-01 webroot 统一迁至 root 独占 .ferry/apps/<app>/acme-web
// =============================================================================

func TestR12StaticSiteACMEWebrootRootOwnedNotInSharedDirs(t *testing.T) {
	f, err := loadYAML(t, `
version: 1
project: shop
targets:
  prod: {host: 10.0.0.1, root: /data/shop, runAs: web}
apps:
  - name: standalone
    type: static
    artifact: {path: dist}
    static:
      port: 80
      https: {domains: [a.example.com], email: ops@example.com}
  - name: hosted
    type: static
    artifact: {path: dist2}
    static:
      port: 80
      nginxInstance: edge
      https: {domains: [b.example.com], email: ops@example.com}
`)
	if err != nil {
		t.Fatal(err)
	}
	tg, _ := f.Target("prod")
	for _, tc := range []struct {
		app  string
		want string
	}{
		{"standalone", "/data/shop/.ferry/apps/standalone/acme-web"},
		{"hosted", "/data/shop/.ferry/apps/hosted/acme-web"},
	} {
		s, err := Spec(f, tg, f.App(tc.app))
		if err != nil {
			t.Fatalf("%s Spec 失败：%v", tc.app, err)
		}
		if s.TLS == nil || s.TLS.Webroot != tc.want {
			t.Errorf("%s TLS.Webroot 期望 %q，实际 %+v", tc.app, tc.want, s.TLS)
		}
		if slices.Contains(s.SharedDirs, "acme-web") {
			t.Errorf("%s 不应再将 acme-web 加入非 root SharedDirs：%v", tc.app, s.SharedDirs)
		}
		wantLoc := "location ^~ /.well-known/acme-challenge/ { root " + tc.want + "; default_type text/plain; }"
		if !strings.Contains(s.NginxConf, wantLoc) {
			t.Errorf("%s nginx.conf 缺少 %q：\n%s", tc.app, wantLoc, s.NginxConf)
		}
		if strings.Contains(s.NginxConf, "/data/acme-web") {
			t.Errorf("%s nginx.conf 不应再引用非 root data/acme-web：\n%s", tc.app, s.NginxConf)
		}
	}
}

// =============================================================================
// R24 (B084): passwordSudo 启动常驻 agent 时交互输入密码超过 serveStartTimeout 绝不超时误杀
// =============================================================================

type slowSecretRep struct {
	quietReporter
	delay  time.Duration
	secret string
	called atomic.Int32
}

func (r *slowSecretRep) Secret(prompt string) (string, bool) {
	r.called.Add(1)
	time.Sleep(r.delay)
	return r.secret, true
}

func TestR24AgentServePasswordSudoInteractiveExceedsStartTimeout(t *testing.T) {
	isolateFerryHome(t)
	oldStart := serveStartTimeout
	oldProbe := serveProbeTimeout
	serveStartTimeout = 100 * time.Millisecond
	serveProbeTimeout = 100 * time.Millisecond
	t.Cleanup(func() {
		serveStartTimeout = oldStart
		serveProbeTimeout = oldProbe
	})

	// 构造假 sshd：解析 StartSudoPipe 发送的 prompt/ready 标记，先输出 prompt，收到正确密码后输出 ready 并启动 agent.Serve
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	extractMarker := func(cmd, prefix string) string {
		i := strings.Index(cmd, prefix)
		if i < 0 {
			return ""
		}
		rest := cmd[i:]
		end := strings.IndexByte(rest, ':')
		if end < 0 {
			return ""
		}
		return rest[:end+1]
	}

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
								prompt := extractMarker(cmd, "FERRY_SUDO_PROMPT_")
								ready := extractMarker(cmd, "FERRY_SUDO_READY_")
								if prompt == "" || ready == "" {
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
									return
								}
								_, _ = io.WriteString(ch.Stderr(), prompt)
								buf := make([]byte, 256)
								var line strings.Builder
								for {
									n, rerr := ch.Read(buf)
									if n > 0 {
										line.Write(buf[:n])
										if strings.Contains(line.String(), "\n") {
											break
										}
									}
									if rerr != nil {
										return
									}
								}
								pw, _, _ := strings.Cut(line.String(), "\n")
								if pw != "interactive-sudo-pw" {
									_, _ = io.WriteString(ch.Stderr(), prompt)
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
									return
								}
								_, _ = io.WriteString(ch.Stderr(), ready)
								code := uint32(agent.Serve(agent.NewSystem(), ch, ch))
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
							}(p.Cmd)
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

	// 交互式输入耗时 320ms > 3 × serveStartTimeout (100ms)，独立 CLI（Pool == nil）必须成功启动常驻 agent
	rep := &slowSecretRep{delay: 320 * time.Millisecond, secret: "interactive-sudo-pw"}
	tg := &config.Target{Name: "cli", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "deploy", Sudo: true, SudoAuth: "password", Root: t.TempDir()}
	s := &session{
		conn:    &conn{c: c, sudo: "sudo -n -u root ", ferryDir: "/opt/ferry", label: "deploy@127.0.0.1"},
		agent:   "/opt/ferry/ferry-agent-x",
		e:       &Engine{Rep: rep, File: &config.File{Project: "p"}, Getenv: func(string) string { return "" }},
		t:       tg,
		release: func() {},
	}
	srv, err := s.server()
	if err != nil || srv == nil {
		t.Fatalf("交互式输入 sudo 密码耗时超过 serveStartTimeout 不应触发 sudo-timeout，实际 srv=%v err=%v", srv, err)
	}
	defer srv.close()
	if rep.called.Load() != 1 {
		t.Fatalf("期望调用交互密码提示 1 次，实际 %d", rep.called.Load())
	}
}

// =============================================================================
// R25 (B081): hasSSHAgent 复用 remote.HasSSHAgentKeys，cn.unlockedKeys 优先于 hasSSHAgent
// =============================================================================

func TestR25SSHAgentKeysAndUnlockedKeysPriority(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	_, privEnc, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(privEnc, "", []byte("secret-pass"))
	if err != nil {
		t.Fatal(err)
	}
	edPath := filepath.Join(sshDir, "id_ed25519")
	if err := os.WriteFile(edPath, pem.EncodeToMemory(encBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	tg := &config.Target{Name: "prod", Host: "10.0.0.1", Port: 22, User: "root", Auth: "key"}
	f := &config.File{Targets: map[string]*config.Target{"prod": tg}}

	// 1. Windows 绝不读取 SSH_AUTH_SOCK；Git Bash 导出 SSH_AUTH_SOCK 时与空环境变量结果完全一致
	if runtime.GOOS == "windows" {
		var queriedSock atomic.Bool
		eSock := &Engine{File: f, Getenv: func(k string) string {
			if k == "SSH_AUTH_SOCK" {
				queriedSock.Store(true)
				return "/tmp/fake-gitbash-agent.sock"
			}
			return ""
		}}
		eEmpty := &Engine{File: f, Getenv: func(string) string { return "" }}
		gotSock := eSock.hasSSHAgent()
		gotEmpty := eEmpty.hasSSHAgent()
		if queriedSock.Load() {
			t.Fatal("Windows 下 hasSSHAgent 不应读取 SSH_AUTH_SOCK")
		}
		if gotSock != gotEmpty {
			t.Fatalf("Windows 下 SSH_AUTH_SOCK 不应影响 hasSSHAgent：withSock=%v empty=%v", gotSock, gotEmpty)
		}
	}

	// 2. Unix 上真实 ssh-agent 套接字：0 把密钥返回 false，加入 1 把密钥返回 true
	if runtime.GOOS != "windows" {
		// macOS sockaddr_un.sun_path 仅限 104 字节，t.TempDir() 在 /var/folders/... 下叠加长测试名会触发 EINVAL，改用 /tmp 短目录
		sockDir, err := os.MkdirTemp("/tmp", "fag-*")
		if err != nil {
			sockDir = t.TempDir()
		} else {
			t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		}
		sockPath := filepath.Join(sockDir, "a.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		ring := sshagent.NewKeyring()
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_ = sshagent.ServeAgent(ring, c)
				}(conn)
			}
		}()
		eReal := &Engine{File: f, Getenv: func(k string) string {
			if k == "SSH_AUTH_SOCK" {
				return sockPath
			}
			return ""
		}}
		if eReal.hasSSHAgent() {
			t.Fatal("空 ssh-agent（0 把密钥）必须返回 false")
		}
		if ks := eReal.resolveEncryptedFirewallKey(tg, nil); ks == nil || ks.path != edPath {
			t.Fatalf("空 ssh-agent 时应返回唯一加密默认私钥，实际：%+v", ks)
		}
		if err := ring.Add(sshagent.AddedKey{PrivateKey: privEnc}); err != nil {
			t.Fatal(err)
		}
		if !eReal.hasSSHAgent() {
			t.Fatal("持有 1 把密钥的 ssh-agent 应返回 true")
		}
		if ks := eReal.resolveEncryptedFirewallKey(tg, nil); ks != nil {
			t.Fatalf("无活跃连接且 agent 持有密钥时应走 ssh-key-challenge，实际：%+v", ks)
		}
		if ks := eReal.resolveEncryptedFirewallKey(tg, &conn{unlockedKeys: []string{edPath}}); ks == nil || ks.path != edPath {
			t.Fatalf("活跃连接已证实由该加密私钥解锁登录时，必须优先返回 ks 而非被 ssh-agent 覆盖：%+v", ks)
		}
	}

	// 3. 跨平台验证：即便 hasSSHAgent 返回 true，只要 cn.unlockedKeys 包含该加密默认私钥，仍优先要求 key-passphrase
	origAgentHasKeys := sshAgentHasKeys
	sshAgentHasKeys = func(func(string) string) bool { return true }
	t.Cleanup(func() { sshAgentHasKeys = origAgentHasKeys })
	eMock := &Engine{File: f, Getenv: func(string) string { return "" }}
	if auth := eMock.firewallUninstallAuthForConn(tg, &conn{unlockedKeys: []string{edPath}}); auth.Method != "key-passphrase" {
		t.Fatalf("活跃连接 cn.unlockedKeys 命中加密默认私钥时必须优先要求 key-passphrase，实际：%+v", auth)
	}
	if auth := eMock.firewallUninstallAuthForConn(tg, &conn{unlockedKeys: nil}); auth.Method != "ssh-key-challenge" {
		t.Fatalf("活跃连接未解锁加密默认私钥时应走 ssh-key-challenge，实际：%+v", auth)
	}
}

// =============================================================================
// R26 (B166): SoftwareBackup 写入 <ferryDir>/backup-env/<name>.env 及 AI 读写上传全拦截
// =============================================================================

func TestR26SoftwareBackupEnvPathAndAIProtection(t *testing.T) {
	// 1. 生成的密码文件路径位于 root 独占的 <ferryDir>/backup-env/<name>.env，与非 root 安装目录彻底解耦
	envFile, cmd, err := softwareBackupEnvWriteCmd("/opt/custom-ferry", "pg-main")
	if err != nil {
		t.Fatalf("softwareBackupEnvWriteCmd 失败：%v", err)
	}
	if envFile != "/opt/custom-ferry/backup-env/pg-main.env" {
		t.Fatalf("envFile 路径不符：%s", envFile)
	}
	if strings.Contains(cmd, "realpath -e") || strings.Contains(cmd, ".ferry-backup-stage") {
		t.Fatalf("不应依赖 realpath -e 或在非 root 安装目录建临时目录：\n%s", cmd)
	}

	// 2. software_backup 工具确认文案反映新的 <ferryDir>/backup-env/<name>.env 路径
	e := &Engine{File: &config.File{Path: "/proj/ferry.yaml", Project: "shop"}}
	tg := &config.Target{Name: "prod", User: "root", FerryDir: "/opt/custom-ferry"}
	var backupTool ai.Tool
	for _, tool := range e.aiSoftwareLife(tg) {
		if tool.Name == "software_backup" {
			backupTool = tool
			break
		}
	}
	ap := backupTool.Approve(context.Background(), json.RawMessage(`{"name":"mysql","database":"orders"}`))
	if ap == nil || !strings.Contains(ap.Detail, "/opt/custom-ferry/backup-env/mysql.env") {
		t.Fatalf("software_backup 确认说明应显示新路径，实际：%+v", ap)
	}

	// 3. AI 读 / 写 / 局部改 / 上传必须全部拦截 backup-env/、software/env/ 以及旧版 ferry-backup.env / ferry.env
	blockedPaths := []string{
		"/usr/local/lib/ferry/backup-env/mysql.env",
		"/opt/custom-ferry/backup-env/pg-main.env",
		"/usr/local/lib/ferry/software/env/minio.env",
		"/opt/custom-ferry/software/env/sentinel.env",
		"/opt/ferry-software/mysql/ferry-backup.env",
		"/opt/ferry-software/minio/ferry.env",
	}
	for _, p := range blockedPaths {
		if err := validateAIFileWritePath(p); err == nil {
			t.Errorf("validateAIFileWritePath(%s) 应拦截 Ferry 凭据环境变量文件", p)
		}
		if err := e.CheckAIReadPath("prod", p); err == nil {
			t.Errorf("CheckAIReadPath(%s) 应拦截 Ferry 凭据环境变量文件", p)
		}
		if err := validateAIUploadRemoteDst(p); err == nil {
			t.Errorf("validateAIUploadRemoteDst(%s) 应拦截 Ferry 凭据环境变量文件", p)
		}
	}

	// 4. files_upload 向 backup-env 或 software/env 目录上传任意普通文件也必须硬阻断
	localFile := filepath.Join(t.TempDir(), "plain.txt")
	if err := os.WriteFile(localFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"/usr/local/lib/ferry/backup-env", "/usr/local/lib/ferry/software/env"} {
		if _, err := inspectAIUpload(aiUploadArgs{Locals: []string{localFile}, Dir: dir, Overwrite: true}); err == nil {
			t.Errorf("inspectAIUpload(dir=%s) 应硬阻断上传至 Ferry 凭据目录", dir)
		}
	}
}

// =============================================================================
// R27 (B170): nginxPackage 直接将缓存目录传给 nginxrt.Download，不绕过跨进程锁也不覆写已有原子元数据
// =============================================================================

func TestR27NginxPackageDelegatesDirWithoutBypassingLock(t *testing.T) {
	origDownload := nginxDownloadFunc
	t.Cleanup(func() { nginxDownloadFunc = origDownload })

	runtimeRoot := t.TempDir()
	eng := &Engine{Rep: &recRep{}}
	eng.Settings.Runtime.CacheDir = runtimeRoot
	wantDir := eng.Settings.NginxDir()

	var gotDir string
	sentinelMeta := []byte("{\n  \"id\": \"nginx-1.28.1-x86_64\",\n  \"version\": \"1.28.1\",\n  \"series\": \"1.28\",\n  \"arch\": \"x86_64\",\n  \"file\": \"nginx-1.28.1-x86_64-linux\",\n  \"source\": \"https://example.test\"\n}\n")
	nginxDownloadFunc = func(ctx context.Context, source, series, arch, dir string, progress jdk.Progress) (*nginxrt.Meta, error) {
		gotDir = dir
		content := []byte("fake-nginx-payload")
		sum := sha256.Sum256(content)
		m := &nginxrt.Meta{
			ID:      "nginx-1.28.1-" + arch,
			Version: "1.28.1",
			Series:  "1.28",
			Arch:    arch,
			SHA256:  hex.EncodeToString(sum[:]),
			Size:    int64(len(content)),
			File:    "nginx-1.28.1-" + arch + "-linux",
			Source:  source,
			AddedAt: time.Now(),
		}
		if err := os.WriteFile(filepath.Join(dir, m.File), content, 0o644); err != nil {
			return nil, err
		}
		// 模拟真实 nginxrt.Download 已在跨进程锁内原子落盘元数据
		if err := os.WriteFile(filepath.Join(dir, m.ID+".json"), sentinelMeta, 0o644); err != nil {
			return nil, err
		}
		return m, nil
	}

	m, err := eng.nginxPackage("1.28", "x86_64")
	if err != nil {
		t.Fatalf("nginxPackage 失败：%v", err)
	}
	if filepath.Clean(gotDir) != filepath.Clean(wantDir) {
		t.Fatalf("nginxPackage 应直接传入最终缓存目录 %q（复用 nginxrt.Download 跨进程锁），实际传入 %q", wantDir, gotDir)
	}
	gotMeta, err := os.ReadFile(filepath.Join(wantDir, m.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotMeta, sentinelMeta) {
		t.Fatalf("nginxrt.Download 已原子写入元数据后，nginxPackage 不应重复无锁覆写")
	}
}

// =============================================================================
// R29 (B151): SoftwarePlan.EnvRaw=true，service.env 与 format:env 附加配置均原样传递不预转义
// =============================================================================

func TestR29SoftwarePlanEnvRawNoPreQuoting(t *testing.T) {
	var minioTpl *swtpl.Template
	for _, x := range swtpl.Builtin() {
		if x.ID == "minio" {
			minioTpl = x
			break
		}
	}
	if minioTpl == nil {
		t.Fatal("未找到内置 minio 模板")
	}
	v := &minioTpl.Variants[0]
	vars := swtpl.Vars{"name": "minio", "dir": "/opt/sw/minio", "user": v.User, "host": "10.0.0.1", "version": "2026", "package": "/x/pkg"}
	for _, p := range minioTpl.Params {
		vars[p.Key] = p.Default
		if p.Type == "bool" {
			vars[p.Key] = "false"
		}
	}
	quotedPassword := `"Pass123!"`
	vars["password"] = quotedPassword

	sets, err := minioTpl.ResolveExtras(v, map[string]map[string]string{
		"": {
			"MINIO_QUOTED_OPT": `"KeepQuotes"`,
			"MINIO_BACKSLASH":  `dir\sub\end\`,
			"MINIO_SINGLE_QT":  `it's a "value"`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pl, err := renderPlan(minioTpl, v, vars, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !pl.EnvRaw {
		t.Fatal("renderPlan 必须置 pl.EnvRaw = true")
	}
	if err := applyExtras(pl, sets, vars); err != nil {
		t.Fatal(err)
	}
	if !pl.EnvRaw {
		t.Fatal("applyExtras 后 pl.EnvRaw 必须为 true")
	}
	if pl.Env["MINIO_ROOT_PASSWORD"] != quotedPassword {
		t.Fatalf("service.env 首尾带引号的原始密码被篡改：got=%q want=%q", pl.Env["MINIO_ROOT_PASSWORD"], quotedPassword)
	}
	for k, want := range map[string]string{
		"MINIO_QUOTED_OPT": `"KeepQuotes"`,
		"MINIO_BACKSLASH":  `dir\sub\end\`,
		"MINIO_SINGLE_QT":  `it's a "value"`,
	} {
		if got := pl.Env[k]; got != want {
			t.Errorf("format: env 附加配置 %s 应原样传入 pl.Env（不调用 swtpl.EnvValue 预转义）：got=%q want=%q", k, got, want)
		}
	}

	// 直接调用 applyExtras 传入带首尾空白的原始值也必须原样写入并置 EnvRaw=true
	rawPlan := &proto.SoftwarePlan{}
	if err := applyExtras(rawPlan, []swtpl.ExtraSet{{
		Extra: &swtpl.Extra{ID: "env", Label: "环境变量", Format: "env"},
		Items: []swtpl.ExtraItem{{Key: "RAW_SPACED", Value: `  "Pass123!"  `}},
	}}, swtpl.Vars{}); err != nil {
		t.Fatal(err)
	}
	if !rawPlan.EnvRaw || rawPlan.Env["RAW_SPACED"] != `  "Pass123!"  ` {
		t.Fatalf("applyExtras 应置 EnvRaw=true 并保留原始值，实际：EnvRaw=%v Env=%+v", rawPlan.EnvRaw, rawPlan.Env)
	}
}

// =============================================================================
// R35 (B003 PERF): inspectAIUpload / localPathStats 遍历大目录时零逐文件 EvalSymlinks
// =============================================================================

func TestR35AIFilesUploadZeroPerFileEvalSymlinks(t *testing.T) {
	ferryHome := t.TempDir()
	t.Setenv("FERRY_HOME", ferryHome)

	// 构造含 60 个普通文件及嵌套 .ssh/id_rsa、cfg/.env.production 的待上传目录
	root := t.TempDir()
	for i := 0; i < 60; i++ {
		sub := filepath.Join(root, fmt.Sprintf("sub-%02d", i%6))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f-%02d.txt", i)), []byte("payload"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "nested", ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", ".ssh", "id_rsa"), []byte("KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cfg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cfg", ".env.production"), []byte("DB=1"), 0o600); err != nil {
		t.Fatal(err)
	}

	origEval := evalSymlinksFn
	var evalCalls atomic.Int32
	evalSymlinksFn = func(p string) (string, error) {
		evalCalls.Add(1)
		return origEval(p)
	}
	t.Cleanup(func() { evalSymlinksFn = origEval })

	sum, err := inspectAIUpload(aiUploadArgs{Locals: []string{root}, Dir: "/opt/app"})
	if err != nil {
		t.Fatalf("inspectAIUpload 失败：%v", err)
	}
	if sum.TotalFiles != 62 {
		t.Fatalf("期望统计 62 个文件，实际 %d", sum.TotalFiles)
	}
	if got := evalCalls.Load(); got > 2 {
		t.Fatalf("WalkDir 内不得逐文件执行 EvalSymlinks：期望 <= 2 次（ferryDir + 顶层目录），实际 %d 次", got)
	}
	joined := strings.Join(sum.Dangers, " | ")
	if !strings.Contains(joined, ".ssh") || !strings.Contains(joined, "环境变量文件") {
		t.Fatalf("必须准确检出嵌套的 .ssh/id_rsa 与 .env.production，实际 dangers=%v", sum.Dangers)
	}

	// 验证上传位于 FERRY_HOME 内的目录仍被准确识别为本机 Ferry 数据目录
	inFerry := filepath.Join(ferryHome, "nested-data")
	if err := os.MkdirAll(inFerry, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inFerry, "state.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	evalCalls.Store(0)
	sumFerry, err := inspectAIUpload(aiUploadArgs{Locals: []string{inFerry}, Dir: "/opt/app"})
	if err != nil {
		t.Fatalf("inspectAIUpload(FERRY_HOME) 失败：%v", err)
	}
	if !strings.Contains(strings.Join(sumFerry.Dangers, " | "), "Ferry 本地数据目录") {
		t.Fatalf("应检出 Ferry 本地数据目录，实际 dangers=%v", sumFerry.Dangers)
	}
	if got := evalCalls.Load(); got > 2 {
		t.Fatalf("单目录检查 EvalSymlinks 次数不应超过 2，实际 %d", got)
	}
}

// =============================================================================
// R43 (B076): SyncServerTime 遇 StartPipeContext 超时返回清晰超时提示而非 ErrCanceled
// =============================================================================

func TestR43ServerClockSetTimeoutDiagnostic(t *testing.T) {
	isolateFerryHome(t)
	oldTimeout := serverClockSetTimeout
	serverClockSetTimeout = 100 * time.Millisecond
	t.Cleanup(func() { serverClockSetTimeout = oldTimeout })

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
						defer ch.Close()
						for r := range creqs {
							if r.Type == "exec" {
								// 模拟远端不回复 exec 请求导致 StartPipeContext 超时
								time.Sleep(2 * time.Second)
								return
							}
							_ = r.Reply(false, nil)
						}
					}(ch, creqs)
				}
			}()
		}
	}()

	target := &config.Target{Name: "prod", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "root", Auth: "password", HostKey: ssh.FingerprintSHA256(signer.PublicKey()), Plain: true}
	e := &Engine{
		File: &config.File{Targets: map[string]*config.Target{"prod": target}},
		Rep:  &recRep{},
		Getenv: func(key string) string {
			if key == secret.PasswordEnv(target.Name) {
				return "p"
			}
			return ""
		},
	}
	err = e.SyncServerTime("prod")
	if err == nil {
		t.Fatal("远端挂起时 SyncServerTime 应返回超时错误")
	}
	if errors.Is(err, remote.ErrCanceled) {
		t.Fatalf("未取消时 StartPipeContext 超时不得返回 ErrCanceled，实际：%v", err)
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Fatalf("应返回清晰的同步服务器时间超时提示，实际：%v", err)
	}

	// 外层主动取消时仍返回 ErrCanceled
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	eCancel := &Engine{
		Ctx:  ctx,
		File: &config.File{Targets: map[string]*config.Target{"prod": target}},
		Rep:  &recRep{},
		Getenv: func(key string) string {
			if key == secret.PasswordEnv(target.Name) {
				return "p"
			}
			return ""
		},
	}
	if err := eCancel.SyncServerTime("prod"); !errors.Is(err, remote.ErrCanceled) {
		t.Fatalf("外层取消时应返回 ErrCanceled，实际：%v", err)
	}
}

// =============================================================================
// R44 (B109) + R45 (B115): 展开后 Compose env 与备份 S3 prefix 提前本地校验与规范化
// =============================================================================

func TestR44ComposeExpandedEnvValidatedLocally(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  api:\n    image: alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	makeFile := func(vars map[string]string, env map[string]string) (*config.File, *config.Target, *config.App) {
		tg := &config.Target{Name: "prod", Host: "10.0.0.1", User: "root", Root: "/opt/shop", Vars: vars}
		app := &config.App{
			Name:    "stack",
			Type:    "compose",
			Compose: &config.Compose{File: config.StringList{"compose.yaml"}},
			Service: config.Service{Unit: "shop-stack.service", Env: env},
		}
		f := &config.File{Dir: dir, Project: "shop", Targets: map[string]*config.Target{"prod": tg}, Apps: []*config.App{app}}
		return f, tg, app
	}

	// 1. 变量展开产生换行符 -> 本地 composeSpecFromApp 立即拒绝
	f, tg, app := makeFile(map[string]string{"bad": "line1\nINJECT=1"}, map[string]string{"APP_VAL": "${bad}"})
	if _, err := Spec(f, tg, app); err == nil || !strings.Contains(err.Error(), "换行") {
		t.Fatalf("展开后含换行符的 Compose env 应在本地拒绝，实际：%v", err)
	}

	// 2. 保留变量名 FERRY_* 与 running -> 本地立即拒绝
	for _, reserved := range []string{"FERRY_CUSTOM", "running", "data", "shared"} {
		f, tg, app := makeFile(nil, map[string]string{reserved: "override"})
		if _, err := Spec(f, tg, app); err == nil || !strings.Contains(err.Error(), "内置保留变量") {
			t.Fatalf("保留 Compose env 键 %q 应在本地拒绝，实际：%v", reserved, err)
		}
	}

	// 3. 合法展开值正常通过
	f, tg, app = makeFile(map[string]string{"ver": "1.2.3"}, map[string]string{"APP_VER": "${ver}"})
	spec, err := Spec(f, tg, app)
	if err != nil || spec.Compose == nil || spec.Compose.Env["APP_VER"] != "1.2.3" {
		t.Fatalf("合法展开后的 Compose env 应正常通过：spec=%+v err=%v", spec, err)
	}
}

func TestR45BackupExpandedS3PrefixValidationAndNormalization(t *testing.T) {
	makeEngine := func(vars map[string]string, prefix string) (*Engine, *config.Target) {
		tg := &config.Target{Name: "prod", Host: "10.0.0.1", User: "root", Root: "/opt/shop", Vars: vars}
		encryptFalse := false
		b := &config.Backup{
			Name:  "db",
			Paths: config.StringList{"/var/lib/data"},
			Upload: &config.BackupUpload{
				Encrypt: &encryptFalse,
				S3: &config.S3Upload{
					Endpoint: "https://s3.example.com",
					Bucket:   "my-backups",
					Region:   "us-east-1",
					Prefix:   prefix,
				},
			},
		}
		f := &config.File{Project: "shop", Targets: map[string]*config.Target{"prod": tg}, Backups: []*config.Backup{b}}
		return &Engine{File: f}, tg
	}

	// 1. 变量展开产生 .. 路径穿越 -> 本地拒绝
	e, tg := makeEngine(map[string]string{"sub": "../escape"}, "ferry/${sub}/db")
	if _, err := e.backupItems(tg); err == nil || !strings.Contains(err.Error(), "..") {
		t.Fatalf("展开后含 .. 的 S3 prefix 应在本地拒绝，实际：%v", err)
	}

	// 2. 变量展开产生控制字符 -> 本地拒绝
	e, tg = makeEngine(map[string]string{"bad": "a\nb"}, "ferry/${bad}")
	if _, err := e.backupItems(tg); err == nil || !strings.Contains(err.Error(), "控制字符") {
		t.Fatalf("展开后含控制字符的 S3 prefix 应在本地拒绝，实际：%v", err)
	}

	// 3. 重复斜杠、前导斜杠与 . 段规范化
	e, tg = makeEngine(map[string]string{"env": ""}, "/ferry//${env}/./prod//db")
	items, err := e.backupItems(tg)
	if err != nil {
		t.Fatalf("合法可规范化的 S3 prefix 不应报错：%v", err)
	}
	if len(items) != 1 || items[0].Upload == nil || items[0].Upload.Prefix != "ferry/prod/db/" {
		t.Fatalf("S3 prefix 应规范化为 ferry/prod/db/，实际：%+v", items[0].Upload)
	}

	// 4. 空前缀或仅斜杠规范化后回退默认 ferry/<project>/<target>/
	e, tg = makeEngine(nil, "///")
	items, err = e.backupItems(tg)
	if err != nil {
		t.Fatalf("空/纯斜杠 S3 prefix 回退默认不应报错：%v", err)
	}
	if len(items) != 1 || items[0].Upload == nil || items[0].Upload.Prefix != "ferry/shop/prod/" {
		t.Fatalf("空/纯斜杠 S3 prefix 应回退默认 ferry/shop/prod/，实际：%+v", items[0].Upload)
	}
}
