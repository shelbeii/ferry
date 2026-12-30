package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/secret"
	"golang.org/x/crypto/ssh"
)

// =============================================================================
// Review P2 #1: wrapSudoFollowCmd + streamSudoFollow 命令自行退出时绝不死锁
// =============================================================================

func TestP2SudoFollowSelfExitNoDeadlock(t *testing.T) {
	// 1. 静态检查：watcher 在 read <&3 阻塞期间不得安装吞掉退出的 TERM trap；
	//    安装 trap 后 EXIT 与 TERM 必须拆分，且 TERM trap 显式 exit 0，避免落入 kill -KILL。
	wrapped := wrapSudoFollowCmd("docker logs -f app")
	readIdx := strings.Index(wrapped, "IFS= read -r _ <&3")
	exitTrap := `trap '[ -n "$sp" ] && kill "$sp" 2>/dev/null || :' EXIT`
	termTrap := `trap '[ -n "$sp" ] && kill "$sp" 2>/dev/null || :; exit 0' TERM`
	exitIdx := strings.Index(wrapped, exitTrap)
	termIdx := strings.Index(wrapped, termTrap)
	if readIdx < 0 || exitIdx < 0 || termIdx < 0 {
		t.Fatalf("wrapSudoFollowCmd 缺少预期的拆分 trap 或 read：\n%s", wrapped)
	}
	if exitIdx < readIdx || termIdx < readIdx {
		t.Fatalf("trap 必须延后到 read <&3 之后安装，确保 child 自行退出时 SIGTERM 立即终止 watcher：\n%s", wrapped)
	}
	if strings.Contains(wrapped, "EXIT TERM") {
		t.Fatalf("不应再将 EXIT 与 TERM 合并为不退出的单一 trap：\n%s", wrapped)
	}

	// 2. 端到端验证 streamSudoFollow：远端命令自行写完 stdout 并关闭输出（copyErr == nil）后，
	//    即使远端仍在等待 stdin EOF 才返回 exit-status，客户端也必须无条件关闭 p.In 并顺利返回。
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var wantExitCode atomic.Uint32
	var stdinSawEOF atomic.Bool
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func(raw net.Conn) {
				defer raw.Close()
				sc, chans, reqs, err := ssh.NewServerConn(raw, cfg)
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
								prompt, ready := extractSudoMarkers(cmd)
								_, _ = io.WriteString(ch.Stderr(), prompt)
								br := bufio.NewReader(ch)
								pass, _ := br.ReadString('\n')
								if strings.TrimSpace(pass) != "sudo-pass" {
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
									return
								}
								_, _ = io.WriteString(ch.Stderr(), ready)
								code := wantExitCode.Load()
								if code != 0 {
									_, _ = io.WriteString(ch.Stderr(), "container exited unexpectedly\n")
								}
								_, _ = io.WriteString(ch, "final log line\n")
								// 远端关闭 stdout（客户端 io.Copy 将以 copyErr == nil 返回），
								// 随后刻意阻塞等待客户端关闭 p.In 才发送 exit-status。
								_ = ch.CloseWrite()
								buf := make([]byte, 16)
								if _, rerr := br.Read(buf); errors.Is(rerr, io.EOF) {
									stdinSawEOF.Store(true)
								}
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
							}(p.Cmd)
						}
					}(ch, creqs)
				}
			}(nc)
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

	t.Run("self-exit-zero-unblocks-without-cancel", func(t *testing.T) {
		wantExitCode.Store(0)
		stdinSawEOF.Store(false)
		var out bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.streamSudoFollow(ctx, "docker logs -f app", &out); err != nil {
			t.Fatalf("命令自行正常退出时不应超时或报错：%v", err)
		}
		if out.String() != "final log line\n" {
			t.Fatalf("输出不符：%q", out.String())
		}
		if !stdinSawEOF.Load() {
			t.Fatal("io.Copy 返回 nil 后应立即关闭 p.In 发送 EOF")
		}
	})

	t.Run("self-exit-nonzero-returns-exit-error", func(t *testing.T) {
		wantExitCode.Store(7)
		stdinSawEOF.Store(false)
		var out bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err := s.streamSudoFollow(ctx, "docker logs -f app", &out)
		if err == nil || !strings.Contains(err.Error(), "退出码 7") || !strings.Contains(err.Error(), "container exited unexpectedly") {
			t.Fatalf("期望返回退出码 7 及 stderr，实际：%v", err)
		}
		if !stdinSawEOF.Load() {
			t.Fatal("非零退出场景下 io.Copy 返回 nil 后也应立即关闭 p.In")
		}
	})

	// 3. 在真实 Unix/Linux shell（sh 与 bash）中直接验证：
	//    stdin 保持打开时，被跟随命令自行退出绝不死锁，且保留原始退出码；
	//    客户端关闭 stdin 触发优雅退出时，TERM trap 立即清理 sleep 1 并退出，不拖满 1s。
	if runtime.GOOS != "windows" {
		shells := []string{"/bin/sh"}
		if bashPath, err := exec.LookPath("bash"); err == nil {
			shells = append(shells, bashPath)
		}
		for _, shBin := range shells {
			t.Run("real-shell-"+filepath.Base(shBin), func(t *testing.T) {
				// (a) 子命令自行以退出码 7 退出，但 stdin 管道保持打开（模拟修复前死锁）
				// 使用 cmd.StdinPipe() 而非 io.Pipe()，避免 os/exec 的内部 stdin 拷贝协程在进程退出后继续阻塞 Wait。
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, shBin, "-c", wrapSudoFollowCmd("echo done; exit 7"))
				stdinW, err := cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				defer stdinW.Close()
				var stdout bytes.Buffer
				cmd.Stdout = &stdout
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				err = cmd.Wait()
				var ee *exec.ExitError
				if !errors.As(err, &ee) || ee.ExitCode() != 7 {
					t.Fatalf("%s 执行自退出包装脚本异常：err=%v stdout=%q", shBin, err, stdout.String())
				}
				if strings.TrimSpace(stdout.String()) != "done" {
					t.Fatalf("%s 输出不符：%q", shBin, stdout.String())
				}

				// (b) 子命令捕获 SIGTERM 后 0.15s 优雅退出：关闭 stdin 后 watcher 的 TERM trap 必须清理 sleep 1 并立即退出
				// 使用可被信号即时打断的 `sleep 5 & sp=$!; wait "$sp"`（与真实 followCmd 一致），避免 dash 在 fork->exec 窗口把 SIGTERM 吞进子进程。
				ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel2()
				cmd2 := exec.CommandContext(ctx2, shBin, "-c", wrapSudoFollowCmd(`trap '[ -n "$sp" ] && kill "$sp" 2>/dev/null || :; sleep 0.15; exit 0' TERM; echo ready; while :; do sleep 5 & sp=$!; wait "$sp"; done`))
				stdinW2, err := cmd2.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				defer stdinW2.Close()
				outPipe, err := cmd2.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := cmd2.Start(); err != nil {
					t.Fatal(err)
				}
				line, err := bufio.NewReader(outPipe).ReadString('\n')
				if err != nil || strings.TrimSpace(line) != "ready" {
					_ = stdinW2.Close()
					_ = cmd2.Wait()
					t.Fatalf("%s 未收到 ready：%q %v", shBin, line, err)
				}
				stopAt := time.Now()
				_ = stdinW2.Close()
				if err := cmd2.Wait(); err != nil {
					t.Fatalf("%s 优雅停止返回错误：%v", shBin, err)
				}
				if elapsed := time.Since(stopAt); elapsed > 850*time.Millisecond {
					t.Fatalf("%s 优雅停止耗时过长（%v），疑似 watcher 未在 TERM trap 中终止 sleep 1", shBin, elapsed)
				}
			})
		}
	}
}

// =============================================================================
// Review P2 #4: Windows OpenSSH ssh-agent 管道检测与卸载防火墙认证一致性
// =============================================================================

func TestP2FirewallUninstallAuthWindowsSSHAgentAgreement(t *testing.T) {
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
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(privEnc, "", []byte("win-pass"))
	if err != nil {
		t.Fatal(err)
	}
	edPath := filepath.Join(sshDir, "id_ed25519")
	if err := os.WriteFile(edPath, pem.EncodeToMemory(encBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	tg := &config.Target{Name: "prod", Host: "10.0.0.1", Port: 22, User: "root", Auth: "key"}
	f := &config.File{Targets: map[string]*config.Target{"prod": tg}}
	e := &Engine{File: f, Getenv: func(string) string { return "" }}

	origAgentHasKeys := sshAgentHasKeys
	t.Cleanup(func() { sshAgentHasKeys = origAgentHasKeys })

	// 1. Windows OpenSSH agent 管道可用且持有密钥，SSH_AUTH_SOCK 为空：
	//    无活跃连接（FirewallUninstallAuthInfo）与活跃连接（经 agent 登录，unlockedKeys 为空）必须一致返回 ssh-key-challenge。
	sshAgentHasKeys = func(func(string) string) bool { return true }
	info, err := e.FirewallUninstallAuthInfo("prod")
	if err != nil || info.Method != "ssh-key-challenge" {
		t.Fatalf("Windows OpenSSH agent 可用时 AuthInfo(cn==nil) 应返回 ssh-key-challenge，实际：%+v err=%v", info, err)
	}
	liveAuth := e.firewallUninstallAuthForConn(tg, &conn{unlockedKeys: nil})
	if liveAuth.Method != info.Method {
		t.Fatalf("AuthInfo 与活跃连接认证方式不一致：info=%q live=%q", info.Method, liveAuth.Method)
	}
	// 显式指定加密 IdentityFile 时，即便 Windows agent 可用也必须要求 key-passphrase
	tgExplicit := &config.Target{Name: "exp", Host: "10.0.0.1", Port: 22, User: "root", Auth: "key", IdentityFile: edPath}
	if auth := e.firewallUninstallAuthForConn(tgExplicit, nil); auth.Method != "key-passphrase" {
		t.Fatalf("显式加密 IdentityFile 不应受 Windows ssh-agent 绕过，实际：%+v", auth)
	}

	// 2. 当 required 为 ssh-key-challenge 但调用方按本地唯一加密默认私钥提交 key-passphrase 时，
	//    允许按更严格的 key-passphrase 实时校验，避免 AuthInfo 与 Auth 时序变化导致误拒。
	method, ks, err := e.resolveFirewallAuthMethodForTarget(tg, liveAuth, "key-passphrase")
	if err != nil || method != "key-passphrase" || ks == nil || ks.path != edPath {
		t.Fatalf("存在唯一加密默认私钥时应允许 key-passphrase 认证：method=%q ks=%+v err=%v", method, ks, err)
	}
	// 但禁止从 sudo-password / ssh-password / key-passphrase 降级
	sudoReq := firewallUninstallAuthForTarget(&config.Target{User: "deploy", Host: "10.0.0.1", Sudo: true, SudoAuth: "password"}, "")
	if _, _, err := e.resolveFirewallAuthMethodForTarget(tg, sudoReq, "key-passphrase"); err == nil {
		t.Fatal("sudo-password 绝不允许切换为 key-passphrase")
	}
	pwReq := firewallUninstallAuthForTarget(&config.Target{User: "root", Host: "10.0.0.1", Auth: "password"}, "")
	if _, _, err := e.resolveFirewallAuthMethodForTarget(tg, pwReq, "key-passphrase"); err == nil {
		t.Fatal("ssh-password 绝不允许切换为 key-passphrase")
	}

	// 3. ssh-agent 不可用或无密钥：仍按唯一加密默认私钥要求 key-passphrase
	sshAgentHasKeys = func(func(string) string) bool { return false }
	infoNoAgent, err := e.FirewallUninstallAuthInfo("prod")
	if err != nil || infoNoAgent.Method != "key-passphrase" {
		t.Fatalf("无 ssh-agent 时唯一加密私钥应返回 key-passphrase，实际：%+v err=%v", infoNoAgent, err)
	}

	// 4. 若无任何加密私钥（如改用明文私钥），ssh-key-challenge 下不得接受 key-passphrase
	_, privPlain, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	plainBlock, err := ssh.MarshalPrivateKey(privPlain, "")
	if err != nil {
		t.Fatal(err)
	}
	plainPath := filepath.Join(t.TempDir(), "plain_ed25519")
	if err := os.WriteFile(plainPath, pem.EncodeToMemory(plainBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	tgPlain := &config.Target{Name: "plain", Host: "10.0.0.2", Port: 22, User: "root", Auth: "key", IdentityFile: plainPath}
	plainReq := e.firewallUninstallAuthForConn(tgPlain, nil)
	if _, _, err := e.resolveFirewallAuthMethodForTarget(tgPlain, plainReq, "key-passphrase"); err == nil {
		t.Fatal("明文私钥目标不应允许切换为 key-passphrase")
	}
}
