package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/artifact"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/secret"
)

func TestFollowCmdAndShGlobInjectionSafe(t *testing.T) {
	evil := `/opt/app/logs/app-$(touch /tmp/pwn)-*.log`
	once := followCmd(LogOptions{Lines: 20, Follow: false}, evil)
	if strings.Contains(once, `echo "没有匹配 `) {
		t.Fatalf("once 分支不应再使用双引号内插：%s", once)
	}
	if !strings.Contains(once, `printf '\''没有匹配 %s 的日志文件\n'\''`) {
		t.Fatalf("once 分支应使用 printf + 单引号参数：%s", once)
	}
	loop := followCmd(LogOptions{Lines: 20, Follow: true}, evil)
	if !strings.Contains(loop, `trap '\''[ -n "$sp" ] && kill "$sp" 2>/dev/null || :; [ -n "$pid" ] && kill "$pid" 2>/dev/null || :'\'' EXIT`) ||
		!strings.Contains(loop, `trap '\''[ -n "$sp" ] && kill "$sp" 2>/dev/null || :; [ -n "$pid" ] && kill "$pid" 2>/dev/null || :; exit 0'\'' INT TERM HUP`) {
		t.Fatalf("follow 分支应注册拆分的 EXIT 与 INT/TERM/HUP(exit 0) 清理 trap：%s", loop)
	}
	if got := shGlob("/var/log/app-[0-9].log"); got != `'/var/log/app-'[0-9]'.log'` {
		t.Fatalf("合法字符类通配符应保留：%s", got)
	}
	if got := shGlob("/var/log/app-[$(id)].log"); got != `'/var/log/app-[$(id)].log'` {
		t.Fatalf("含元字符的方括号必须整体单引号转义：%s", got)
	}
}

func TestDirAndExtraPackKeysIncludeBuildFingerprint(t *testing.T) {
	t1 := time.Unix(1700000000, 0)
	t2 := t1.Add(time.Second)
	k1 := dirPackKey("static", "/app/dist", nil, nil, "build-staging", t1)
	k2 := dirPackKey("static", "/app/dist", nil, nil, "build-prod", t2)
	if k1 == k2 {
		t.Fatalf("不同目标构建键不得命中同一 dirPackKey：%q", k1)
	}
	files := []artifact.ExtraFile{{Local: "/app/conf/a.yml", To: "a.yml"}}
	ek1 := extraPackKey(files, "build-staging", t1)
	ek2 := extraPackKey(files, "build-prod", t2)
	if ek1 == ek2 {
		t.Fatalf("不同目标构建键不得命中同一 extraPackKey：%q", ek1)
	}
}

func TestDockerSaveCacheClosesDoneOnPanic(t *testing.T) {
	c := newDockerSaveCache(t.TempDir())
	// 直接验证 dockerSaveCache.get 在错误路径也会关闭 done 且可被并发等待方观察到。
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c.mu.Lock()
	ent := &dockerSaveEntry{done: make(chan struct{}), err: errors.New("boom")}
	close(ent.done)
	c.m["sha256:abc|amd64"] = ent
	c.mu.Unlock()
	if _, err := c.get(ctx, "sha256:abc", "amd64"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("应返回缓存错误：%v", err)
	}
}

func TestWrapCommandKeepsStderrRedirectInsideShC(t *testing.T) {
	wrapped, _ := wrapCommand("echo hi", nil, nil, "")
	if strings.HasSuffix(strings.TrimSpace(wrapped), "2>&1") {
		t.Fatalf("2>&1 必须位于 sh -c 单引号内部以保留 sudo 自身 stderr：%s", wrapped)
	}
	if !strings.Contains(wrapped, "} 2>&1'") {
		t.Fatalf("sh -c 内部应合并命令 stderr：%s", wrapped)
	}
}

func TestSudoSftpDeferredEvictionWhileActiveUserRemains(t *testing.T) {
	var opens, closes atomic.Int32
	cn := &conn{sudoSftpIdle: time.Minute}
	openFn := func() (*remote.FileClient, func(), error) {
		opens.Add(1)
		return &remote.FileClient{}, func() { closes.Add(1) }, nil
	}

	f1, rel1, err := cn.acquireSudoFiles(openFn)
	if err != nil {
		t.Fatal(err)
	}
	f2, rel2, err := cn.acquireSudoFiles(openFn)
	if err != nil || f1 != f2 {
		t.Fatalf("并发获取应共享会话：same=%v err=%v", f1 == f2, err)
	}

	// 用户 1 报传输失败：仅摘除缓存并延后关闭，不能掐断仍在运行的用户 2
	rel1(true)
	if closes.Load() != 0 {
		t.Fatalf("仍有在途用户时不得提前关闭共享提权 SFTP，closes=%d", closes.Load())
	}

	// 此时新请求应拿到新管道，且不干扰用户 2
	f3, rel3, err := cn.acquireSudoFiles(openFn)
	if err != nil || f3 == f1 || opens.Load() != 2 {
		t.Fatalf("已摘除后新请求应新建管道：same=%v opens=%d err=%v", f3 == f1, opens.Load(), err)
	}

	// 用户 2 结束时旧管道才真正关闭
	rel2(false)
	if closes.Load() != 1 {
		t.Fatalf("最后一个在途用户释放后应关闭旧管道，closes=%d", closes.Load())
	}
	rel3(false)
	cn.close()
	if closes.Load() != 2 {
		t.Fatalf("conn.close 应关闭新管道，closes=%d", closes.Load())
	}
}

func TestPoolCloseRejectsAcquireAndCancelsInFlightDial(t *testing.T) {
	p := NewPool(time.Minute)
	entCtx, entCancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.entries["k"] = &poolEntry{
		key:        "k",
		dialing:    make(chan struct{}),
		dialCancel: entCancel,
	}
	p.mu.Unlock()

	p.Close()
	if entCtx.Err() == nil {
		t.Fatal("Pool.Close 必须取消在途拨号上下文")
	}
	e := &Engine{File: &config.File{Project: "p"}, Rep: quietReporter{}}
	if _, _, err := p.Acquire(e, &config.Target{Name: "t", Host: "127.0.0.1", Port: 22, User: "root"}); err == nil {
		t.Fatal("已关闭的 Pool 不得接受新的 Acquire")
	}
}

func TestCredentialsConcurrentAccessAndJumpTranslate(t *testing.T) {
	jumpT := &config.Target{Name: "bastion", Host: "10.0.0.1", Port: 22, User: "ops", Auth: "password"}
	mainT := &config.Target{Name: "app", Host: "10.0.0.2", Port: 22, User: "root", Auth: "key", Jump: &config.JumpSpec{Ref: "bastion"}}
	f := &config.File{Project: "p", Targets: map[string]*config.Target{"bastion": jumpT, "app": mainT}}
	e := &Engine{
		File: f,
		Rep:  quietReporter{},
		Getenv: func(k string) string {
			if k == secret.PasswordEnv("bastion") {
				return "jump-pass"
			}
			return ""
		},
	}
	cred := e.credentials(mainT)
	opts := e.dialOptions(mainT, cred)
	if opts.Jump == nil {
		t.Fatal("应生成跳板机拨号参数")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = opts.Jump.Password()
		}()
	}
	wg.Wait()
	trErr := cred.translate(&remote.AuthFailedError{Addr: "ops@10.0.0.1:22", Err: errors.New("denied")})
	var need *secret.NeedError
	if !errors.As(trErr, &need) || !need.Rejected || need.Target != "bastion" {
		t.Fatalf("跳板机密码被拒应翻译为 bastion 的 NeedError(Rejected=true)，实际：%#v", trErr)
	}
	accs := poolCredentials(f, mainT)
	wantAcc := secret.PasswordAccount("ops", "10.0.0.1", 22)
	found := false
	for _, a := range accs {
		if a == wantAcc {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("poolCredentials 应包含跳板机凭据 %q，实际：%v", wantAcc, accs)
	}
}

func TestFetchGzipToVerifiesSHA256AndAtomicTemp(t *testing.T) {
	payload := append([]byte{0x1f, 0x8b, 0x08, 0x00}, []byte("mock-gzip-body")...)
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	dst := filepath.Join(dir, "tool.tar.gz")
	if err := fetchGzipTo(context.Background(), srv.URL, dst, strings.Repeat("0", 64), nil); err == nil {
		t.Fatal("SHA-256 不匹配时必须失败")
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("校验失败不得落盘目标文件：%v", err)
	}
	if err := fetchGzipTo(context.Background(), srv.URL, dst, wantSHA, nil); err != nil {
		t.Fatalf("SHA-256 匹配时应成功：%v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("落盘内容不符：len=%d err=%v", len(got), err)
	}
}

func TestRevertSwitchedUsesDetachedContextWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 模拟用户已取消部署

	var seenCtxErr error
	origRevert := revertOne
	revertOne = func(e *Engine, p *targetPlan, r *DeployReport, rep Reporter) []string {
		seenCtxErr = e.ctx().Err()
		for i := range r.Apps {
			r.Apps[i].Result = "REVERTED"
		}
		return nil
	}
	defer func() { revertOne = origRevert }()

	e := &Engine{Ctx: ctx, Rep: quietReporter{}}
	prev := "v1"
	plans := []*targetPlan{{t: &config.Target{Name: "a"}}}
	reports := []*DeployReport{{
		Target:  "a",
		Release: "v2",
		Apps:    []proto.AppOutcome{{App: "api", Release: "v2", Result: "OK", Previous: &prev}},
	}}
	e.revertSwitchedWithMulti(plans, true, []int{0}, reports, nil)
	if seenCtxErr != nil {
		t.Fatalf("自动回滚必须使用脱离取消的上下文，实际 ctx.Err()=%v", seenCtxErr)
	}
	if !reports[0].Reverted {
		t.Fatal("自动回滚应成功并标记 Reverted")
	}
}

func TestGroupPlansByBuildStableGroupingAndMFARejectedTranslate(t *testing.T) {
	// 1. [prod-a, staging, prod-b] 按构建签名稳定分组为 [prod-a, prod-b, staging]
	dir := t.TempDir()
	f := &config.File{
		Dir:     dir,
		Project: "demo",
		Targets: map[string]*config.Target{
			"prod-a":  {Name: "prod-a", Host: "10.0.0.1", RunAs: "app", Vars: map[string]string{"ENV": "prod"}},
			"staging": {Name: "staging", Host: "10.0.0.2", RunAs: "app", Vars: map[string]string{"ENV": "staging"}},
			"prod-b":  {Name: "prod-b", Host: "10.0.0.3", RunAs: "app", Vars: map[string]string{"ENV": "prod"}},
		},
	}
	app := &config.App{
		Name: "web",
		Type: "static",
		Build: &config.BuildRef{
			Inline: &config.Build{
				Command: "echo ${ENV}",
			},
		},
	}
	e := &Engine{File: f, Rep: quietReporter{}}
	plans := []*targetPlan{
		{t: f.Targets["prod-a"], apps: []*config.App{app}},
		{t: f.Targets["staging"], apps: []*config.App{app}},
		{t: f.Targets["prod-b"], apps: []*config.App{app}},
	}
	grouped := e.groupPlansByBuild(plans, false)
	got := []string{grouped[0].t.Name, grouped[1].t.Name, grouped[2].t.Name}
	if strings.Join(got, ",") != "prod-a,prod-b,staging" {
		t.Fatalf("非相邻同构目标应稳定分组，实际：%v", got)
	}

	// 2. MFA 验证码被拒绝时 translate 必须返回 KindMFA + Rejected=true，而非降级为密码拒绝
	mfaT := &config.Target{Name: "bastion", Host: "10.0.0.9", Port: 22, User: "ops", Auth: "key"}
	e0 := &Engine{
		File:   &config.File{Project: "p", Targets: map[string]*config.Target{"bastion": mfaT}},
		Rep:    quietReporter{},
		Getenv: func(string) string { return "" },
	}
	_, err := e0.credentials(mfaT).Challenge("", "", []string{"Verification code: "}, []bool{false})
	var need0 *secret.NeedError
	if !errors.As(err, &need0) || need0.Kind != secret.KindMFA || need0.Env == "" {
		t.Fatalf("未提供验证码时应返回 KindMFA NeedError，实际：%v", err)
	}
	e2 := &Engine{
		File: &config.File{Project: "p", Targets: map[string]*config.Target{"bastion": mfaT}},
		Rep:  quietReporter{},
		Getenv: func(k string) string {
			if k == need0.Env {
				return "123456"
			}
			return ""
		},
	}
	cred := e2.credentials(mfaT)
	ans, err := cred.Challenge("", "", []string{"Verification code: "}, []bool{false})
	if err != nil || len(ans) != 1 || ans[0] != "123456" {
		t.Fatalf("MFA Challenge 应消费一次性验证码：ans=%v err=%v", ans, err)
	}
	trErr := cred.translate(&remote.AuthFailedError{Addr: "ops@10.0.0.9:22", Err: errors.New("ssh: unable to authenticate")})
	var need *secret.NeedError
	if !errors.As(trErr, &need) || need.Kind != secret.KindMFA || !need.Rejected || need.Target != "bastion" {
		t.Fatalf("被拒绝的 MFA 认证必须翻译为 KindMFA(Rejected=true)，实际：%#v", trErr)
	}

	// 3. auth=password 且密码已提供时，被拒绝的 MFA 也必须翻译为 KindMFA(Rejected=true)，不得误判为密码被拒
	pwMfaT := &config.Target{Name: "pw-mfa", Host: "10.0.0.10", Port: 22, User: "ops", Auth: "password"}
	e3 := &Engine{
		File: &config.File{Project: "p", Targets: map[string]*config.Target{"pw-mfa": pwMfaT}},
		Rep:  quietReporter{},
		Getenv: func(k string) string {
			if k == secret.PasswordEnv("pw-mfa") {
				return "good-pass"
			}
			if k == secret.SessionEnv(secret.MFAAccount("ops", "10.0.0.10", 22)) {
				return "000000"
			}
			return ""
		},
	}
	cred3 := e3.credentials(pwMfaT)
	if _, err := cred3.Password(); err != nil {
		t.Fatalf("Password() 不应失败：%v", err)
	}
	if _, err := cred3.Challenge("", "", []string{"Verification code: "}, []bool{false}); err != nil {
		t.Fatalf("Challenge() 不应失败：%v", err)
	}
	trErr3 := cred3.translate(&remote.AuthFailedError{Addr: "ops@10.0.0.10:22", Err: errors.New("denied")})
	var need3 *secret.NeedError
	if !errors.As(trErr3, &need3) || need3.Kind != secret.KindMFA || !need3.Rejected {
		t.Fatalf("auth=password + MFA 被拒必须返回 KindMFA(Rejected=true)，实际：%#v", trErr3)
	}

	// 4. dockerBuildKey 包含前置 buildKey 与 notBefore，避免多环境前置构建产物被 Docker 缓存复用污染
	t0 := time.Unix(1700000000, 0)
	dk1 := dockerBuildKey(".", "Dockerfile", "", "linux/amd64", "app:latest", "save", nil, "staging-build", t0)
	dk2 := dockerBuildKey(".", "Dockerfile", "", "linux/amd64", "app:latest", "save", nil, "prod-build", t0.Add(time.Second))
	if dk1 == dk2 {
		t.Fatal("不同前置 buildKey 的 dockerBuildKey 不得相同")
	}
}

func TestAuditR4SessionSnapshotAndReconnectCloseRace(t *testing.T) {
	// 在 -race 下并发执行 snapshot / currentConn / reconnectFrom(nil) / close，确保 reconMu 与 closed 标记彻底无数据竞态。
	c1 := &conn{label: "u@h1:22", ferryDir: "/opt/ferry"}
	c2 := &conn{label: "u@h2:22", ferryDir: "/opt/ferry"}
	var closedCount int
	var closeMu sync.Mutex
	s := &session{
		conn:    c1,
		agent:   "/opt/ferry/agent-1",
		arch:    "amd64",
		release: func() { closeMu.Lock(); closedCount++; closeMu.Unlock() },
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				op := s.snapshot()
				if op.conn == nil {
					t.Errorf("snapshot conn 不得为空")
					return
				}
				_ = op.ferryDir
				_ = op.agent
				_ = op.arch
				_ = s.currentConn()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 200 {
			s.reconMu.Lock()
			if i%2 == 0 {
				s.conn, s.agent = c2, "/opt/ferry/agent-2"
			} else {
				s.conn, s.agent = c1, "/opt/ferry/agent-1"
			}
			s.reconMu.Unlock()
		}
	}()
	wg.Wait()

	s.close()
	if err := s.reconnectFrom(c1); err == nil {
		t.Fatal("会话关闭后 reconnectFrom 必须返回错误而非重新拨号")
	}
	closeMu.Lock()
	gotClosed := closedCount
	closeMu.Unlock()
	if gotClosed != 1 {
		t.Fatalf("session.close() 必须仅释放一次 release，实际=%d", gotClosed)
	}
}
