package agent

import (
	"bytes"
	"encoding/base64"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestPlan15SecretRedactor(t *testing.T) {
	pw := "My$ecret/Pass+123="
	red := newSecretRedactor(map[string]string{
		"DB_PASS": pw,
		"SHORT":   "abc", // 长度 < 4 忽略，避免误脱敏常见短词
	})
	if !red.Active() {
		t.Fatal("预期脱敏器启用")
	}
	raw := "connecting with " + pw + " b64=" + base64.StdEncoding.EncodeToString([]byte(pw)) +
		" raw=" + base64.RawStdEncoding.EncodeToString([]byte(pw)) +
		" q=" + url.QueryEscape(pw) + " keep=abc"
	got := red.Redact(raw)
	for _, leak := range []string{
		pw,
		base64.StdEncoding.EncodeToString([]byte(pw)),
		base64.RawStdEncoding.EncodeToString([]byte(pw)),
		url.QueryEscape(pw),
	} {
		if strings.Contains(got, leak) {
			t.Fatalf("脱敏后仍泄露 %q：%s", leak, got)
		}
	}
	if !strings.Contains(got, "keep=abc") || strings.Count(got, "******") < 4 {
		t.Fatalf("脱敏结果不符合预期：%s", got)
	}
}

type secretDiagSys struct {
	*fakeSys
	journalLines []string
	hookLines    []string
}

func (s *secretDiagSys) Journal(string, int, time.Time) []string { return s.journalLines }

func (s *secretDiagSys) RunHook(h HookExec, line func(string)) error {
	s.hooks = append(s.hooks, h)
	for _, l := range s.hookLines {
		line(l)
	}
	if s.hookFail[h.Cmd] {
		return os.ErrPermission
	}
	return nil
}

func TestPlan15DiagWithSecretsOutputsRedactedLogs(t *testing.T) {
	f := newFake(t)
	secretVal := "SuperSecretDB#9988"
	sys := &secretDiagSys{
		fakeSys: f,
		journalLines: []string{
			"Booting service...",
			"Caused by: Access denied using password " + secretVal + " (b64=" + base64.StdEncoding.EncodeToString([]byte(secretVal)) + ")",
		},
	}
	api := javaApp("System")
	api.Secrets = &proto.AppSecretValues{"DB_PASSWORD": secretVal}
	var out bytes.Buffer
	a := &Agent{Sys: sys, Out: &out, req: &proto.Request{Root: f.root}}
	a.diag(&api, api.Unit)
	text := out.String()
	if !strings.Contains(text, "诊断日志已自动脱敏") {
		t.Fatalf("应提示诊断日志已自动脱敏：\n%s", text)
	}
	if !strings.Contains(text, "Access denied using password ******") {
		t.Fatalf("应正常输出脱敏后的报错根因：\n%s", text)
	}
	if strings.Contains(text, secretVal) || strings.Contains(text, base64.StdEncoding.EncodeToString([]byte(secretVal))) {
		t.Fatalf("诊断输出不应泄露明文或 base64 密钥：\n%s", text)
	}
}

func TestPlan15HookSecretsInjectionAndRedaction(t *testing.T) {
	f := newFake(t)
	dbPass := "DbP@ssw0rd!42"
	jwtSec := "JwtTok3n$ecret99"
	sys := &secretDiagSys{
		fakeSys:   f,
		hookLines: []string{"migrating with " + dbPass, "token=" + jwtSec},
	}
	api := javaApp("System")
	api.Secrets = &proto.AppSecretValues{"DB_PASSWORD": dbPass, "JWT_SECRET": jwtSec}
	api.Hooks = &proto.Hooks{
		BeforeSwitch: []proto.Hook{
			{Run: "migrate-db.sh", User: "svc", SecretNames: []string{"DB_PASSWORD"}},
			{Run: "migrate-all.sh", User: "svc", SecretsAll: true},
			{Run: "migrate-none.sh", User: "svc"},
		},
	}
	req := f.stage(t, []proto.AppSpec{api}, id1, map[string][]byte{"System": []byte("v1")})
	req.Proto = proto.Version
	req.Root = f.root
	var out bytes.Buffer
	a := &Agent{Sys: sys, Out: &out}
	if code := a.Run("deploy", req); code != 0 {
		t.Fatalf("部署失败（code=%d）：\n%s", code, out.String())
	}
	if len(f.hooks) != 3 {
		t.Fatalf("预期执行 3 条钩子，实际 %d", len(f.hooks))
	}
	hasEnv := func(env []string, kv string) bool { return slices.Contains(env, kv) }
	// 第 1 条：仅注入 DB_PASSWORD，不注入 JWT_SECRET
	if !hasEnv(f.hooks[0].Env, "DB_PASSWORD="+dbPass) || hasEnv(f.hooks[0].Env, "JWT_SECRET="+jwtSec) {
		t.Fatalf("白名单密钥注入不准确：%v", f.hooks[0].Env)
	}
	// 第 2 条：SecretsAll 全部注入
	if !hasEnv(f.hooks[1].Env, "DB_PASSWORD="+dbPass) || !hasEnv(f.hooks[1].Env, "JWT_SECRET="+jwtSec) {
		t.Fatalf("全量密钥注入缺失：%v", f.hooks[1].Env)
	}
	// 第 3 条：默认不注入任何密钥
	if hasEnv(f.hooks[2].Env, "DB_PASSWORD="+dbPass) || hasEnv(f.hooks[2].Env, "JWT_SECRET="+jwtSec) {
		t.Fatalf("默认不应注入应用密钥：%v", f.hooks[2].Env)
	}
	// 钩子输出必须经过脱敏，绝不泄露明文密钥
	if strings.Contains(out.String(), dbPass) || strings.Contains(out.String(), jwtSec) {
		t.Fatalf("钩子输出泄露了应用密钥：\n%s", out.String())
	}
	if !strings.Contains(out.String(), "migrating with ******") {
		t.Fatalf("应输出脱敏后的钩子日志：\n%s", out.String())
	}
}

func TestPlan15RollbackHooks(t *testing.T) {
	f := newFake(t)
	api := javaApp("System")
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{api}, id1, map[string][]byte{"System": []byte("v1")})); r.code != 0 {
		t.Fatalf("deploy v1: %s", r.dump())
	}
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{api}, id2, map[string][]byte{"System": []byte("v2")})); r.code != 0 {
		t.Fatalf("deploy v2: %s", r.dump())
	}

	// beforeRollback 失败时中止回滚，保持在 id2
	rbApp := api
	rbApp.Hooks = &proto.Hooks{
		BeforeRollback: []proto.Hook{{Run: "pre-rb.sh", User: "svc"}},
		AfterRollback:  []proto.Hook{{Run: "post-rb.sh", User: "svc"}},
	}
	f.hookFail = map[string]bool{"pre-rb.sh": true}
	r := exec1(t, f, "rollback", &proto.Request{Proto: proto.Version, Root: f.root, Actor: "t", Apps: []proto.AppSpec{rbApp}, To: id1})
	if r.code == 0 || f.current("System") != id2 {
		t.Fatalf("beforeRollback 失败不应切换版本（cur=%s）：\n%s", f.current("System"), r.dump())
	}

	// beforeRollback & afterRollback 均成功
	f.hookFail = nil
	f.hooks = nil
	r = exec1(t, f, "rollback", &proto.Request{Proto: proto.Version, Root: f.root, Actor: "t", Apps: []proto.AppSpec{rbApp}, To: id1})
	if r.code != 0 || f.current("System") != id1 {
		t.Fatalf("rollback 应成功切回 %s（cur=%s）：\n%s", id1, f.current("System"), r.dump())
	}
	if len(f.hooks) != 2 || f.hooks[0].Cmd != "pre-rb.sh" || f.hooks[1].Cmd != "post-rb.sh" {
		t.Fatalf("应依次执行 beforeRollback 和 afterRollback：%+v", f.hooks)
	}
	if !slices.Contains(f.hooks[0].Env, "FERRY_PHASE=beforeRollback") || !slices.Contains(f.hooks[1].Env, "FERRY_PHASE=afterRollback") {
		t.Fatalf("FERRY_PHASE 环境变量不对：%+v %+v", f.hooks[0].Env, f.hooks[1].Env)
	}
}

func TestPlan15DirAppDepsRunsAsNonRoot(t *testing.T) {
	canSymlink(t)
	f := newFake(t)
	f.denied = map[string]bool{} // 启用 chown 调用记录

	// Python 依赖应以非 root (svc, UID=1000, GID=1000) 执行，且不传 PIP_ROOT_USER_ACTION
	pyApp := proto.AppSpec{
		Name: "pyapi", Type: proto.TypePython, Unit: "shop-pyapi.service", User: "svc",
		UnitText:     ManagedMarker + "\n[Service]\nExecStart=/opt/shop/apps/pyapi/running/.venv/bin/uvicorn main:app\n",
		Health:       proto.Health{TCP: "127.0.0.1:pyapi", TimeoutSec: 20},
		KeepReleases: 2, Deps: &proto.Deps{Kind: proto.TypePython},
	}
	pkg := tgz(t, map[string]string{"main.py": "app = 1\n", "requirements.txt": "fastapi==0.110\n"})
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{pyApp}, id1, map[string][]byte{"pyapi": pkg})); r.code != 0 {
		t.Fatalf("python deploy 失败：\n%s", r.dump())
	}
	if len(f.hooks) != 1 {
		t.Fatalf("预期 1 次 deps RunHook，实际 %d", len(f.hooks))
	}
	h := f.hooks[0]
	if h.UID != 1000 || h.GID != 1000 {
		t.Fatalf("Python 依赖安装必须降权为 runAs 用户（UID=1000 GID=1000），实际 UID=%d GID=%d", h.UID, h.GID)
	}
	for _, kv := range h.Env {
		if kv == "HOME=/root" {
			t.Fatalf("非 root 依赖安装不应使用 HOME=/root：%v", h.Env)
		}
		if strings.HasPrefix(kv, "PIP_ROOT_USER_ACTION=") {
			t.Fatalf("非 root 依赖安装不需要 PIP_ROOT_USER_ACTION：%v", h.Env)
		}
	}
	// 安装完成后应把依赖目录属主改回 0:1000
	if !strings.Contains(calls(f), "chown 0:1000 ") {
		t.Fatalf("安装完成后应改回 root:<gid> 只读布局：%s", calls(f))
	}

	// Node 依赖同样以非 root 执行
	f.hooks = nil
	nodeApp := proto.AppSpec{
		Name: "nodeapi", Type: proto.TypeNode, Unit: "shop-nodeapi.service", User: "svc",
		UnitText:     ManagedMarker + "\n[Service]\nExecStart=node /opt/shop/apps/nodeapi/running/index.js\n",
		Health:       proto.Health{TCP: "127.0.0.1:nodeapi", TimeoutSec: 20},
		KeepReleases: 2, Deps: &proto.Deps{Kind: proto.TypeNode},
	}
	// 假 RunHook 创建 node_modules 目录以匹配 rename
	nodeSys := &nodeDepsFakeSys{fakeSys: f}
	var out bytes.Buffer
	a := &Agent{Sys: nodeSys, Out: &out}
	nodePkg := tgz(t, map[string]string{
		"index.js":          "console.log(1)\n",
		"package.json":      `{"name":"nodeapi","dependencies":{"express":"^4.18.0"}}`,
		"package-lock.json": `{"lockfileVersion":3}`,
	})
	req := f.stage(t, []proto.AppSpec{nodeApp}, id2, map[string][]byte{"nodeapi": nodePkg})
	req.Proto = proto.Version
	req.Root = f.root
	if code := a.Run("deploy", req); code != 0 {
		t.Fatalf("node deploy 失败（code=%d）：\n%s", code, out.String())
	}
	if len(f.hooks) != 1 || f.hooks[0].UID != 1000 || f.hooks[0].GID != 1000 {
		t.Fatalf("Node 依赖安装必须降权为 runAs 用户（UID=1000 GID=1000），实际：%+v", f.hooks)
	}
}

type nodeDepsFakeSys struct{ *fakeSys }

func (n *nodeDepsFakeSys) RunHook(h HookExec, line func(string)) error {
	n.hooks = append(n.hooks, h)
	_ = os.MkdirAll(filepath.Join(h.Dir, "node_modules", "express"), 0o755)
	line("added 1 package")
	return nil
}
