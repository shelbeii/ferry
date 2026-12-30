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
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/captain/ferry/internal/ai"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/jdk"
	"github.com/captain/ferry/internal/nginxrt"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/secret"
	"github.com/captain/ferry/internal/settings"
	"github.com/captain/ferry/internal/swtpl"
)

// =============================================================================
// B002: patch_file / write_file 敏感路径硬阻断、ShareData 明细门控与防 root 盲读预言机
// =============================================================================

func TestB002PatchAndWriteFileSecurityAndDetailGate(t *testing.T) {
	// 1. patch_file 与 software_config_edit 必须纳入 ShareData=false 门控
	for _, name := range []string{"patch_file", "software_config_edit"} {
		if !aiDetailedTool(name) {
			t.Errorf("%s 必须纳入 aiDetailedTool 门控（关闭明细共享时不得暴露）", name)
		}
	}

	// 2. 敏感路径在任何 SSH 读取之前即被拦截（0 次远端命令执行）
	var execCount atomic.Int32
	d := newServeSSHDWithExec(t, func(cmd string, ch ssh.Channel) uint32 {
		execCount.Add(1)
		return 0
	})
	tgRoot := &config.Target{
		Name: "dev", Host: "127.0.0.1", Port: d.port, User: "root",
		Auth: "password", HostKey: ssh.FingerprintSHA256(d.key), Plain: true,
	}
	eng := &Engine{
		File: &config.File{Project: "demo", Targets: map[string]*config.Target{"dev": tgRoot}},
		Rep:  &recRep{},
		Getenv: func(k string) string {
			if k == secret.PasswordEnv(tgRoot.Name) {
				return "p"
			}
			return ""
		},
	}
	sess, err := eng.connectSSH(tgRoot)
	if err != nil {
		t.Fatalf("连接测试 SSH 失败：%v", err)
	}
	defer sess.close()
	execCount.Store(0)

	patchTool := eng.aiPatchFile(sess, tgRoot, "conv-b002")
	writeTool := eng.aiWriteFile(sess, tgRoot, "conv-b002")

	sensitivePaths := []string{
		"/etc/shadow",
		"/etc/gshadow",
		"/etc/sudoers",
		"/etc/sudoers.d/wheel",
		"/opt/ferry-software/mysql/ferry-backup.env",
		"/opt/ferry-software/mysql/ferry.env",
		"/opt/shop/apps/api/running/.ferry-secrets.env",
		"/opt/shop/apps/stack/running/.ferry-compose-runtime.env",
		"/proc/1/environ",
		"/root/.ssh/id_rsa",
		"/home/dev/.ssh/authorized_keys",
		"/opt/tls/server.key",
		"/opt/tls/priv.pem",
		"/root/.my.cnf",
	}
	for _, p := range sensitivePaths {
		patchIn, _ := json.Marshal(map[string]any{
			"path": p, "old_text": "root", "new_text": "probe", "replace_all": true,
		})
		if ap := patchTool.Approve(context.Background(), patchIn); ap != nil {
			t.Errorf("patch_file.Approve(%s) 不应放行敏感路径：%+v", p, ap)
		}
		if _, err := patchTool.Run(ai.WithApprovedState(context.Background(), "fake"), patchIn); err == nil {
			t.Errorf("patch_file.Run(%s) 必须拒绝敏感路径", p)
		}
		if _, err := eng.AIApproval("dev", "mcp-1", "patch_file", patchIn); err == nil {
			t.Errorf("AIApproval(patch_file, %s) 必须直接返回安全拦截错误", p)
		}

		writeIn, _ := json.Marshal(map[string]any{
			"path": p, "content": "overwritten",
		})
		if ap := writeTool.Approve(context.Background(), writeIn); ap != nil {
			t.Errorf("write_file.Approve(%s) 不应放行敏感路径：%+v", p, ap)
		}
		if _, err := writeTool.Run(ai.WithApprovedState(context.Background(), "fake"), writeIn); err == nil {
			t.Errorf("write_file.Run(%s) 必须拒绝敏感路径", p)
		}
		if _, err := eng.AIApproval("dev", "mcp-1", "write_file", writeIn); err == nil {
			t.Errorf("AIApproval(write_file, %s) 必须直接返回安全拦截错误", p)
		}
	}
	if got := execCount.Load(); got != 0 {
		t.Fatalf("敏感路径拦截前绝不能向远端执行任何读取命令，实际执行了 %d 次", got)
	}

	// 3. 业务 .env 文件在 Approve 阶段禁止预读原文（零远端读 + 强制高危 Danger/Once + 不泄露原文差异）
	for _, envPath := range []string{"/opt/app/.env", "/opt/app/.env.production", "/opt/app/prod.env"} {
		patchIn, _ := json.Marshal(map[string]any{
			"path": envPath, "old_text": "DB_PASS=guess", "new_text": "DB_PASS=new", "replace_all": true,
		})
		ap := patchTool.Approve(context.Background(), patchIn)
		if ap == nil || ap.Danger == "" || ap.Once == "" || !strings.HasPrefix(ap.State, "deferred-patch:") {
			t.Fatalf("业务 .env(%s) patch_file.Approve 应返回高危延迟校验确认，实际：%+v", envPath, ap)
		}
		if strings.Contains(ap.Detail, "文件内容差异") {
			t.Fatalf("业务 .env(%s) 确认前不得包含服务端原文 diff：%s", envPath, ap.Detail)
		}

		writeIn, _ := json.Marshal(map[string]any{
			"path": envPath, "content": "FOO=bar\n",
		})
		apW := writeTool.Approve(context.Background(), writeIn)
		if apW == nil || apW.Danger == "" || apW.Once == "" || !strings.HasPrefix(apW.State, "deferred-write:") {
			t.Fatalf("业务 .env(%s) write_file.Approve 应返回高危延迟校验确认，实际：%+v", envPath, apW)
		}
	}
	if got := execCount.Load(); got != 0 {
		t.Fatalf("业务 .env 文件在 Approve 阶段不得触发远端读取，实际执行了 %d 次", got)
	}

	// 4. 非 root 登录用户调用 patch_file/write_file 操作仅 root 可读文件：
	//    Approve 阶段绝不能静默提权 sudo 读取，且遇到 EACCES 时返回高危延迟确认（不返回 nil，杜绝静默布尔盲读）
	var nonRootMu sync.Mutex
	var nonRootCmds []string
	d2 := newServeSSHDWithExec(t, func(cmd string, ch ssh.Channel) uint32 {
		nonRootMu.Lock()
		nonRootCmds = append(nonRootCmds, cmd)
		nonRootMu.Unlock()
		if strings.Contains(cmd, "FERRY_EACCES") {
			_, _ = io.WriteString(ch.Stderr(), "FERRY_EACCES\n")
			return 13
		}
		return 0
	})
	tgDeploy := &config.Target{
		Name: "staging", Host: "127.0.0.1", Port: d2.port, User: "deploy", Sudo: true,
		Auth: "password", HostKey: ssh.FingerprintSHA256(d2.key), Plain: true,
	}
	eng2 := &Engine{
		File: &config.File{Project: "demo", Targets: map[string]*config.Target{"staging": tgDeploy}},
		Rep:  &recRep{},
		Getenv: func(k string) string {
			if k == secret.PasswordEnv(tgDeploy.Name) {
				return "p"
			}
			return ""
		},
	}
	sess2, err := eng2.connectSSH(tgDeploy)
	if err != nil {
		t.Fatalf("连接 deploy 测试 SSH 失败：%v", err)
	}
	defer sess2.close()
	nonRootMu.Lock()
	nonRootCmds = nil
	nonRootMu.Unlock()

	pTool2 := eng2.aiPatchFile(sess2, tgDeploy, "conv-b002-nonroot")
	wTool2 := eng2.aiWriteFile(sess2, tgDeploy, "conv-b002-nonroot")

	apPatch := pTool2.Approve(context.Background(), json.RawMessage(`{"path":"/etc/myapp/rootonly.conf","old_text":"guess","new_text":"next","replace_all":true}`))
	if apPatch == nil || !apPatch.AsRoot || apPatch.Danger == "" || apPatch.Once == "" || !strings.HasPrefix(apPatch.State, "deferred-patch:") {
		t.Fatalf("非 root 遇 EACCES 应返回高危延迟确认而非静默 nil：%+v", apPatch)
	}
	apWrite := wTool2.Approve(context.Background(), json.RawMessage(`{"path":"/etc/myapp/rootonly.conf","content":"a=1\n"}`))
	if apWrite == nil || !apWrite.AsRoot || apWrite.Danger == "" || apWrite.Once == "" || !strings.HasPrefix(apWrite.State, "deferred-write:") {
		t.Fatalf("write_file 非 root 遇 EACCES 应返回高危延迟确认：%+v", apWrite)
	}
	nonRootMu.Lock()
	gotCmds := append([]string(nil), nonRootCmds...)
	nonRootMu.Unlock()
	if len(gotCmds) != 2 {
		t.Fatalf("预期仅执行 2 次非提权探测命令，实际 %d 次：%v", len(gotCmds), gotCmds)
	}
	for _, c := range gotCmds {
		if strings.Contains(c, "sudo") {
			t.Fatalf("Approve 阶段绝不能使用 sudo 以 root 读取文件：%s", c)
		}
	}
}

// =============================================================================
// B003: files_upload 密钥文件保护、敏感目录高危告警与递归本地子文件凭据扫描
// =============================================================================

func TestB003AIFilesUploadProtectionAndRecursiveScan(t *testing.T) {
	e := &Engine{File: &config.File{Project: "demo", Apps: []*config.App{{Name: "api", Type: "binary"}}}}
	dev := &config.Target{Name: "dev", User: "deploy"}

	var upload ai.Tool
	for _, tool := range e.aiFileTools(dev, true) {
		if tool.Name == "files_upload" {
			upload = tool
			break
		}
	}
	if upload.Name == "" {
		t.Fatal("未找到 files_upload 工具")
	}

	baseDir := t.TempDir()
	// 1. 禁止上传覆写 .ferry-secrets.env / .ferry-compose-runtime.env / ferry-backup.env / ferry.env（含嵌套目录）
	for _, forbiddenName := range []string{proto.AppSecretsFile, proto.ComposeRuntimeEnvFile, "ferry-backup.env", "ferry.env"} {
		f := filepath.Join(baseDir, forbiddenName)
		if err := os.WriteFile(f, []byte("SECRET=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		in, _ := json.Marshal(map[string]any{"locals": []string{f}, "dir": "/opt/app/running", "overwrite": true})
		if ap := upload.Approve(context.Background(), in); ap != nil {
			t.Errorf("files_upload.Approve(%s) 必须硬阻断：%+v", forbiddenName, ap)
		}
		if _, err := upload.Run(context.Background(), in); err == nil {
			t.Errorf("files_upload.Run(%s) 必须返回错误", forbiddenName)
		}
		if err := precheckAIToolInput("files_upload", in); err == nil {
			t.Errorf("precheckAIToolInput(files_upload, %s) 必须硬阻断", forbiddenName)
		}
		if proto.IsAppSecretsPath("/opt/app/running/" + forbiddenName) {
			if err := e.Upload("unused", []string{f}, "/opt/app/running", true); err == nil {
				t.Errorf("Engine.Upload(%s) 必须硬阻断应用密钥文件覆盖", forbiddenName)
			}
		}
	}

	// 嵌套子目录内含 .ferry-secrets.env 也必须被 files_upload 和 Engine.Upload 硬阻断
	nestedSecretDir := filepath.Join(baseDir, "nested-app")
	if err := os.MkdirAll(filepath.Join(nestedSecretDir, "running"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedSecretDir, "running", proto.AppSecretsFile), []byte("K=V\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nestedIn, _ := json.Marshal(map[string]any{"locals": []string{nestedSecretDir}, "dir": "/opt/app", "overwrite": true})
	if ap := upload.Approve(context.Background(), nestedIn); ap != nil {
		t.Fatalf("包含嵌套 .ferry-secrets.env 的目录必须硬阻断：%+v", ap)
	}
	if _, err := upload.Run(context.Background(), nestedIn); err == nil {
		t.Fatal("Run 必须硬阻断嵌套 .ferry-secrets.env")
	}
	if err := e.Upload("unused", []string{nestedSecretDir}, "/opt/app", true); err == nil {
		t.Fatal("Engine.Upload 必须硬阻断嵌套 .ferry-secrets.env")
	}

	// 2. 向高危系统目录上传新文件（overwrite=false）必须同时填充 Danger 与 Once
	cleanFile := filepath.Join(baseDir, "hello.txt")
	if err := os.WriteFile(cleanFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, sensDir := range []string{"/etc/cron.d", "/etc/sudoers.d", "/etc/systemd/system", "/root/.ssh", "/"} {
		in, _ := json.Marshal(map[string]any{"locals": []string{cleanFile}, "dir": sensDir, "overwrite": false})
		ap := upload.Approve(context.Background(), in)
		if ap == nil || ap.Danger == "" || ap.Once == "" {
			t.Errorf("向敏感目录 %s 上传（overwrite=false）必须标注 Danger 和 Once：%+v", sensDir, ap)
		}
	}

	// 3. 普通文件上传到普通目录（overwrite=false）不应误报高危
	normalIn, _ := json.Marshal(map[string]any{"locals": []string{cleanFile}, "dir": "/opt/app", "overwrite": false})
	if ap := upload.Approve(context.Background(), normalIn); ap == nil || ap.Danger != "" {
		t.Fatalf("普通上传不应误报高危：%+v", ap)
	}

	// 4. 递归扫描本地子目录中的 .env / 私钥文件（即使顶层目录名完全普通）
	parentDir := filepath.Join(baseDir, "bundle")
	if err := os.MkdirAll(filepath.Join(parentDir, "cfg", ".ssh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "readme.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "cfg", ".env.production"), []byte("API_KEY=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "cfg", ".ssh", "id_rsa"), []byte("PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "cfg", "server.pem"), []byte("PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	bundleIn, _ := json.Marshal(map[string]any{"locals": []string{parentDir}, "dir": "/opt/app", "overwrite": false})
	apBundle := upload.Approve(context.Background(), bundleIn)
	if apBundle == nil || apBundle.Danger == "" || apBundle.Once == "" {
		t.Fatalf("包含子文件凭据的目录上传必须标注 Danger 和 Once：%+v", apBundle)
	}
	if !strings.Contains(apBundle.Danger, "环境变量") || !strings.Contains(apBundle.Danger, "敏感凭据") {
		t.Fatalf("子文件凭据告警信息不完整：%s", apBundle.Danger)
	}

	// 5. 拒绝非规范 dir 或相对 locals 路径
	for _, bad := range []map[string]any{
		{"locals": []string{cleanFile}, "dir": "relative/dir"},
		{"locals": []string{cleanFile}, "dir": "/opt/../etc/cron.d"},
		{"locals": []string{cleanFile}, "dir": "/opt/app/"},
		{"locals": []string{"relative.txt"}, "dir": "/opt/app"},
	} {
		raw, _ := json.Marshal(bad)
		if ap := upload.Approve(context.Background(), raw); ap != nil {
			t.Errorf("非法上传路径参数应被拒绝 %v：%+v", bad, ap)
		}
		if _, err := upload.Run(context.Background(), raw); err == nil {
			t.Errorf("Run 应拒绝非法上传路径参数 %v", bad)
		}
	}
}

// =============================================================================
// B019: markAITemplate 使用 yaml.v3 AST 保持合法 YAML 结构，批准与保存一致
// =============================================================================

func TestB019MarkAITemplateYAMLStructurePreserved(t *testing.T) {
	baseBody := `id: demo-svc
name: Demo Service
category: 其他
desc: 测试软件模板
variants:
  - label: 二进制
    user: demosvc
    package:
      url: https://example.com/demo-${version}.tar.gz
      file: demo-${version}.tar.gz
      format: tar.gz
    service:
      exec: "${dir}/demo"
      ready:
        mode: process
`
	cases := []struct {
		name string
		yml  string
	}{
		{"doc_marker", "---\n" + baseBody},
		{"comment_and_doc_marker", "# AI generated template\n---\n" + baseBody},
		{"indented_root", "  " + strings.ReplaceAll(strings.TrimSuffix(baseBody, "\n"), "\n", "\n  ") + "\n"},
		{"quoted_origin", "\"origin\": \"user\"\n" + baseBody},
		{"spaced_origin", "origin : custom\n" + baseBody},
		{"single_quoted_origin", "'origin': ''\n" + baseBody},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateFerryHome(t)
			e := &Engine{Settings: settings.Settings{}}
			tplDir := e.Settings.TemplateDir()
			tool := e.aiSaveTemplate()

			marked, err := markAITemplate(tc.yml)
			if err != nil {
				t.Fatalf("markAITemplate(%s) 失败：%v", tc.name, err)
			}
			parsed, err := swtpl.Parse([]byte(marked))
			if err != nil {
				t.Fatalf("markAITemplate 输出无法通过 swtpl.Parse：%v\n---\n%s", err, marked)
			}
			if parsed.Origin != "ai" || parsed.ID != "demo-svc" {
				t.Fatalf("解析结果异常：origin=%q id=%q", parsed.Origin, parsed.ID)
			}

			in, _ := json.Marshal(map[string]string{"yaml": tc.yml})
			ap := tool.Approve(context.Background(), in)
			if ap == nil {
				t.Fatalf("Approve 应通过（%s）", tc.name)
			}
			if _, err := swtpl.Parse([]byte(ap.Detail)); err != nil {
				t.Fatalf("Approve.Detail 应为可解析的转换后 YAML：%v", err)
			}
			out, err := tool.Run(context.Background(), in)
			if err != nil || !strings.Contains(out, "demo-svc") {
				t.Fatalf("批准后 Run 保存失败：out=%q err=%v", out, err)
			}
			saved, err := swtpl.Find(tplDir, "demo-svc")
			if err != nil || saved.Origin != "ai" {
				t.Fatalf("保存后无法找回模板或 origin 不对：saved=%+v err=%v", saved, err)
			}
		})
	}

	// 非法 YAML 与非映射顶层节点均在 Approve 阶段拦截并返回 Run 错误
	e := &Engine{}
	tool := e.aiSaveTemplate()
	for _, bad := range []string{"", "- a\n- b\n", ":\n  - ["} {
		in, _ := json.Marshal(map[string]string{"yaml": bad})
		if ap := tool.Approve(context.Background(), in); ap != nil {
			t.Errorf("非法模板 %q 不应通过 Approve：%+v", bad, ap)
		}
		if _, err := tool.Run(context.Background(), in); err == nil {
			t.Errorf("非法模板 %q 在 Run 阶段应返回错误", bad)
		}
	}
}

// =============================================================================
// B146: SoftwareInstall 与 SoftwareUpgrade 透传 AllowRoot 到 proto.SwCheckSpec
// =============================================================================

func seedMockAgentPool(t *testing.T, eng *Engine, tg *config.Target, d *serveSSHD) {
	t.Helper()
	c := d.dial(t)
	p := NewPool(time.Minute)
	t.Cleanup(func() { p.Close() })
	key := poolKey(eng.File, tg)
	p.entries[key] = &poolEntry{
		key: key,
		cn: &conn{
			c:           c,
			arch:        "amd64",
			ferryDir:    "/usr/local/lib/ferry",
			agent:       "/usr/local/lib/ferry/ferry-agent-test",
			label:       tg.Name,
			srvFailedAt: time.Now(),
		},
		created:  time.Now(),
		lastUsed: time.Now(),
		refs:     map[poolRef]bool{},
		refMeta:  map[poolRef]poolRefMeta{},
	}
	eng.Pool = p
}

func TestB146AllowRootPropagatedToSwCheckInstallAndUpgrade(t *testing.T) {
	isolateFerryHome(t)
	var mu sync.Mutex
	var gotChecks []*proto.SwCheckSpec

	writeRes := func(ch ssh.Channel, rc int, msg string, data any) uint32 {
		var raw json.RawMessage
		if data != nil {
			raw, _ = json.Marshal(data)
		}
		line, _ := json.Marshal(proto.Result{T: "result", RC: rc, Msg: msg, Data: raw})
		_, _ = ch.Write(append(line, '\n'))
		return 0
	}

	d := newServeSSHDWithExec(t, func(cmd string, ch ssh.Channel) uint32 {
		switch {
		case strings.Contains(cmd, " software"):
			_, _ = io.Copy(io.Discard, ch)
			return writeRes(ch, proto.CodeOK, "", proto.SoftwareReport{
				OS:         &proto.OSInfo{ID: "ubuntu", Pretty: "Ubuntu 24.04"},
				Arch:       "amd64",
				MemAvailMB: 4096,
			})
		case strings.Contains(cmd, " swinfo"):
			_, _ = io.Copy(io.Discard, ch)
			return writeRes(ch, proto.CodeOK, "", proto.SoftwareInstance{
				Name: "rootagent", Kind: "rootagent", Custom: true,
				Dir: "/opt/ferry-software/rootagent", User: "root",
				Version: "1.0.0", PackageFormat: "binary",
			})
		case strings.Contains(cmd, " swcheck"):
			raw, _ := io.ReadAll(ch)
			var req proto.Request
			_ = json.Unmarshal(bytes.TrimSpace(raw), &req)
			mu.Lock()
			if req.SwCheck != nil {
				cp := *req.SwCheck
				gotChecks = append(gotChecks, &cp)
			}
			mu.Unlock()
			if req.SwCheck != nil && req.SwCheck.User == "root" && !req.SwCheck.AllowRoot {
				return writeRes(ch, proto.CodeBadInput, `运行用户无效（不能是 root）："root"`, nil)
			}
			return writeRes(ch, proto.CodeOK, "", proto.SwCheck{
				FreeMB: 10240, Inodes: 100000, StageFreeMB: 10240,
			})
		default:
			return 0
		}
	})

	rootTpl := `id: rootagent
name: Root Agent
category: 其他
desc: 需要 root 权限运行的系统级服务
variants:
  - label: 静态程序
    user: root
    package:
      url: https://example.com/rootagent-${version}
      file: rootagent-${version}
      format: binary
    service:
      exec: "${dir}/rootagent"
      allowRoot: true
      ready:
        mode: process
`
	tg := &config.Target{
		Name: "box", Host: "127.0.0.1", Port: d.port, User: "root",
		Auth: "password", HostKey: ssh.FingerprintSHA256(d.key), Plain: true,
	}
	eng := &Engine{
		File:     &config.File{Project: "demo", Targets: map[string]*config.Target{"box": tg}},
		Rep:      &recRep{},
		Settings: settings.Settings{},
	}
	eng.Settings.Runtime.CacheDir = t.TempDir()
	seedMockAgentPool(t, eng, tg, d)

	// 1. SoftwareInstall 预检必须透传 AllowRoot: true
	res, err := eng.SoftwareInstall("box", SoftwareOptions{
		TemplateYAML: []byte(rootTpl),
		Version:      "1.0.0",
		Preview:      true,
	})
	if err != nil {
		t.Fatalf("allowRoot: true 模板 SoftwareInstall 预检不应失败：%v", err)
	}
	if res == nil || res.Plan == nil || res.Plan.User != "root" {
		t.Fatalf("安装预览结果异常：%+v", res)
	}

	// 2. SoftwareUpgrade 预检也必须对 in.User == "root" 透传 AllowRoot: true
	swDir := eng.Settings.SoftwareDir()
	pkgFile := "rootagent-2.0.0"
	pkgPath := filepath.Join(swDir, pkgFile)
	if err := os.WriteFile(pkgPath, []byte("dummy-binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(swDir, ".meta"), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("dummy-binary"))
	meta, _ := json.Marshal(map[string]any{
		"id": pkgFile, "file": pkgFile, "version": "2.0.0", "sha256": hex.EncodeToString(sum[:]), "size": 12,
	})
	if err := os.WriteFile(filepath.Join(swDir, ".meta", pkgFile+".json"), meta, 0o644); err != nil {
		t.Fatal(err)
	}
	_, upErr := eng.SoftwareUpgrade("box", "rootagent", UpgradeOptions{PackageFile: pkgFile})
	if upErr != nil && strings.Contains(upErr.Error(), "运行用户无效") {
		t.Fatalf("SoftwareUpgrade 预检拒绝了 root 用户（未透传 AllowRoot）：%v", upErr)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotChecks) < 2 {
		t.Fatalf("预期捕获至少 2 次 swcheck（install + upgrade），实际 %d 次（upErr=%v）", len(gotChecks), upErr)
	}
	if gotChecks[0].User != "root" || !gotChecks[0].AllowRoot {
		t.Fatalf("SoftwareInstall swcheck 未透传 AllowRoot=true：%+v", gotChecks[0])
	}
	if gotChecks[1].User != "root" || !gotChecks[1].AllowRoot {
		t.Fatalf("SoftwareUpgrade swcheck 未透传 AllowRoot=true：%+v", gotChecks[1])
	}
}

// =============================================================================
// B160: 本地构建与 Docker/Compose 构建剥离全部 Ferry 敏感环境变量
// =============================================================================

func TestB160BuildOmitEnvStripsAllSensitiveFerryVars(t *testing.T) {
	e := &Engine{File: &config.File{
		Project: "demo",
		Apps: []*config.App{{
			Name: "api", Type: "binary",
			Service: config.Service{Secrets: []config.SecretRef{{Name: "DB_TOKEN"}}},
		}},
	}}
	omit, prefixes := e.buildOmitEnv()
	dOmit, dPrefixes := e.dockerBuildOmitEnv()
	if !slices.Equal(omit, dOmit) || !slices.Equal(prefixes, dPrefixes) {
		t.Fatalf("runBuilds 与 dockerBuildOmitEnv 必须共用同一份凭据过滤清单")
	}

	isOmitted := func(name string) bool {
		upper := strings.ToUpper(name)
		if slices.Contains(omit, upper) {
			return true
		}
		return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(upper, p) })
	}

	mustStrip := []string{
		"FERRY_AGE_IDENTITY",
		"FERRY_BACKUP_AGE_IDENTITY",
		"FERRY_BACKUP_AGE_IDENTITY_PROD",
		"FERRY_BACKUP_PASSWORD",
		"FERRY_DB_PASSWORD_MYDB",
		"FERRY_MFA_CODE",
		"FERRY_MFA_SESSION_ABCDEF012345",
		"FERRY_AI_KEY",
		"FERRY_AI_KEY_PRIMARY",
		"FERRY_AI_SECRETS",
		"FERRY_SETTINGS_SECRETS",
		"FERRY_SSH_KEY",
		"FERRY_SSH_KEY_PROD",
		"FERRY_SSH_KEY_PROD_PASSPHRASE",
		"FERRY_PASSWORD_PROD",
		"FERRY_PASSPHRASE_123456",
		"FERRY_SUDO_PROD",
		"FERRY_DNS_ALIYUN_ID",
		"FERRY_SECRET_VALUE",
		"FERRY_SECRET_API_DB_TOKEN",
		"FERRY_NOTIFY",
		"FERRY_NOTIFY_SECRET",
		"FERRY_FW_AUTH_SECRET",
		"FERRY_FW_UNINSTALL_TOKEN",
		"FERRY_SOFTWARE_PASSWORD",
		"FERRY_WEB_PASSWORD",
	}
	for _, k := range mustStrip {
		if !isOmitted(k) {
			t.Errorf("敏感环境变量 %s 未被 buildOmitEnv 剥离", k)
		}
	}
	mustKeep := []string{"FERRY_VAR_TAG", "APP_ENV", "PATH", "GOPATH"}
	for _, k := range mustKeep {
		if isOmitted(k) {
			t.Errorf("非敏感环境变量 %s 不应被误剥离", k)
		}
	}

	// 端到端验证 e.runBuilds 实际子进程环境中不包含上述敏感变量，但保留非敏感变量
	isolateFerryHome(t)
	dir := t.TempDir()
	outFile := filepath.Join(dir, "env_check.txt")
	t.Setenv("FERRY_BACKUP_AGE_IDENTITY", "AGE-SECRET-KEY-TEST")
	t.Setenv("FERRY_DB_PASSWORD_PROD", "db-secret-pass")
	t.Setenv("FERRY_MFA_CODE", "123456")
	t.Setenv("FERRY_MFA_SESSION_AABBCC", "654321")
	t.Setenv("FERRY_AI_KEY", "sk-secret-ai-key")
	t.Setenv("FERRY_AI_SECRETS", `[{"name":"x","value":"y"}]`)
	t.Setenv("FERRY_VAR_KEEP_ME", "visible-value")

	var cmdStr string
	if runtime.GOOS == "windows" {
		cmdStr = fmt.Sprintf(
			`cmd /c "echo B=%%FERRY_BACKUP_AGE_IDENTITY%% D=%%FERRY_DB_PASSWORD_PROD%% M=%%FERRY_MFA_CODE%% MS=%%FERRY_MFA_SESSION_AABBCC%% A=%%FERRY_AI_KEY%% AS=%%FERRY_AI_SECRETS%% K=%%FERRY_VAR_KEEP_ME%% > %s"`,
			outFile,
		)
	} else {
		cmdStr = fmt.Sprintf(
			`printf 'B=%%s D=%%s M=%%s MS=%%s A=%%s AS=%%s K=%%s\n' "$FERRY_BACKUP_AGE_IDENTITY" "$FERRY_DB_PASSWORD_PROD" "$FERRY_MFA_CODE" "$FERRY_MFA_SESSION_AABBCC" "$FERRY_AI_KEY" "$FERRY_AI_SECRETS" "$FERRY_VAR_KEEP_ME" > %s`,
			shQuote(outFile),
		)
	}
	yml := fmt.Sprintf(`version: 1
project: envtest
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
apps:
  - name: api
    type: binary
    build:
      workdir: .
      command: %q
    artifact:
      path: env_check.txt
    service:
      exec: ["${running}/env_check.txt"]
`, cmdStr)
	cfgPath := filepath.Join(dir, "ferry.yaml")
	if err := os.WriteFile(cfgPath, []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	tg, _ := f.Target("prod")
	app := f.App("api")
	runEng := &Engine{File: f, Rep: &recRep{}}
	if err := runEng.runBuilds(tg, []*config.App{app}, nil, map[string]builtStep{}); err != nil {
		t.Fatalf("runBuilds 执行失败：%v", err)
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("未生成产物文件：%v", err)
	}
	text := string(got)
	for _, leaked := range []string{"AGE-SECRET-KEY-TEST", "db-secret-pass", "123456", "654321", "sk-secret-ai-key"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("构建子进程泄露了敏感变量值 %q：%s", leaked, text)
		}
	}
	if !strings.Contains(text, "visible-value") {
		t.Fatalf("非敏感变量 FERRY_VAR_KEEP_ME 应保留在子进程环境中：%s", text)
	}
}

// =============================================================================
// B166 / R26: SoftwareBackup 将备份密码文件写入 root 独占 <ferryDir>/backup-env/<name>.env
// =============================================================================

func TestB166SoftwareBackupEnvWriteSafety(t *testing.T) {
	// 1. 拒绝非法 ferryDir 与非法软件实例名
	for _, bad := range []string{"", "/", "relative/dir", "/opt/../etc", "/opt/a\nb", "/opt/a\x00b"} {
		if _, _, err := softwareBackupEnvWriteCmd(bad, "mysql-8"); err == nil {
			t.Errorf("softwareBackupEnvWriteCmd(%q, mysql-8) 应拒绝非法 ferryDir", bad)
		}
	}
	for _, badName := range []string{"", ".", "..", "../evil", "a/b", "-mysql", "a\nb"} {
		if _, _, err := softwareBackupEnvWriteCmd("/usr/local/lib/ferry", badName); err == nil {
			t.Errorf("softwareBackupEnvWriteCmd(ferryDir, %q) 应拒绝非法实例名", badName)
		}
	}

	envFile, cmd, err := softwareBackupEnvWriteCmd("/usr/local/lib/ferry", "mysql-8")
	if err != nil {
		t.Fatalf("合法参数不应失败：%v", err)
	}
	if envFile != "/usr/local/lib/ferry/backup-env/mysql-8.env" {
		t.Fatalf("envFile 不符：%s", envFile)
	}
	// 验证脚本包含全部安全防线，且不依赖 realpath -e、不在非 root 安装目录建临时目录
	for _, must := range []string{
		"umask 077",
		`[ -d "$fdir" ] && [ ! -L "$fdir" ]`,
		`[ -L "$envdir" ]`,
		"mkdir -p -- \"$envdir\"",
		"chmod -- 700 \"$envdir\"",
		"chown -- 0:0 \"$envdir\"",
		`[ -L "$envfile" ]`,
		`[ -e "$envfile" ] && [ ! -f "$envfile" ]`,
		`mktemp "$envdir/.tmp.XXXXXX"`,
		"chmod -- 0600 \"$tmp\"",
		"chown -- 0:0 \"$tmp\"",
		`mv -f -- "$tmp" "$envfile"`,
	} {
		if !strings.Contains(cmd, must) {
			t.Errorf("写 backup-env 的脚本缺少安全约束 %q：\n%s", must, cmd)
		}
	}
	if strings.Contains(cmd, "realpath -e") {
		t.Fatalf("脚本不应依赖 GNU realpath -e（兼容 BusyBox 与软链数据盘）：\n%s", cmd)
	}
	if strings.Contains(cmd, `cat > "$envfile"`) || strings.Contains(cmd, "cat > '/usr/local/lib/ferry/backup-env/mysql-8.env'") {
		t.Fatalf("不得直接非原子重定向写入目标路径：%s", cmd)
	}

	// 2. 在 POSIX sh 环境下验证真实脚本行为（去 chown 以兼容非 root 测试进程）：
	//    a) 创建 0700 backup-env 并把已有 0644 文件原子收紧为 0600；b) 目标或 backup-env 为符号链接时直接拒绝且不触碰指向文件
	if runtime.GOOS != "windows" {
		if sh, err := exec.LookPath("sh"); err == nil {
			fdir := t.TempDir()
			if realDir, rerr := filepath.EvalSymlinks(fdir); rerr == nil {
				fdir = realDir
			}
			envFilePath, rawCmd, err := softwareBackupEnvWriteCmd(fdir, "mysql-8")
			if err != nil {
				t.Fatal(err)
			}
			// 非 root 单测进程无法执行 chown 0:0，替换为 true 仅验证其余安全原子逻辑
			testCmd := strings.ReplaceAll(rawCmd, "chown -- 0:0", "true")
			envDir := filepath.Join(fdir, "backup-env")
			if err := os.MkdirAll(envDir, 0o755); err != nil {
				t.Fatal(err)
			}

			// a) 宽松权限 0644 原文件被原子替换为 0600，backup-env 收紧为 0700
			target := filepath.FromSlash(envFilePath)
			if err := os.WriteFile(target, []byte("OLD=1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(target, 0o644)
			runSh := func(stdin string) ([]byte, error) {
				c := exec.Command(sh, "-c", testCmd)
				c.Stdin = strings.NewReader(stdin)
				return c.CombinedOutput()
			}
			if out, err := runSh("MYSQL_PWD=new-pass\n"); err != nil {
				t.Fatalf("覆盖已有 0644 文件失败：%v\n%s", err, out)
			}
			dirSt, err := os.Stat(envDir)
			if err != nil {
				t.Fatal(err)
			}
			if dirSt.Mode().Perm() != 0o700 {
				t.Fatalf("backup-env 目录权限必须为 0700，实际 %04o", dirSt.Mode().Perm())
			}
			st, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Fatalf("mysql-8.env 权限必须为 0600，实际 %04o", st.Mode().Perm())
			}
			body, _ := os.ReadFile(target)
			if string(body) != "MYSQL_PWD=new-pass\n" {
				t.Fatalf("内容不符：%q", body)
			}

			// b) 预置指向敏感文件的符号链接必须被拒绝且目标文件内容未被篡改
			victim := filepath.Join(t.TempDir(), "victim.txt")
			if err := os.WriteFile(victim, []byte("UNTOUCHED\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(target)
			if err := os.Symlink(victim, target); err != nil {
				t.Fatal(err)
			}
			if out, err := runSh("MYSQL_PWD=evil\n"); err == nil {
				t.Fatalf("预置符号链接必须被拒绝，但脚本成功退出：%s", out)
			}
			vb, _ := os.ReadFile(victim)
			if string(vb) != "UNTOUCHED\n" {
				t.Fatalf("符号链接指向的目标文件被篡改：%q", vb)
			}
		}
	}
}

// =============================================================================
// B167: Compose 与 Docker 字段在变量展开后严格复验，阻断 systemd 单元头换行注入
// =============================================================================

func TestB167ComposeAndDockerPostExpansionValidation(t *testing.T) {
	// 1. Compose 字段展开后复验 + 阻止 compose.project 换行注入 systemd 单元头
	composeCases := []struct {
		name    string
		project string
		profile string
		wantErr bool
	}{
		{"valid_expanded", "shop_api-1", "worker", false},
		{"newline_systemd_injection", "shop\n[Service]\nExecStartPre=/bin/pwn", "worker", true},
		{"cr_injection", "shop\revil", "worker", true},
		{"uppercase_project", "ShopApi", "worker", true},
		{"leading_dash_project", "-shop", "worker", true},
		{"space_project", "shop api", "worker", true},
		{"leading_dash_profile", "shop", "--privileged", true},
		{"space_profile", "shop", "a b", true},
		{"newline_profile", "shop", "a\nb", true},
		{"empty_profile", "shop", "   ", true},
	}
	for _, tc := range composeCases {
		t.Run("compose_"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  api:\n    image: alpine:3.20\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg := `version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
    user: root
    vars:
      proj: "placeholder"
      prof: "worker"
apps:
  - name: stack
    type: compose
    compose:
      file: compose.yaml
      project: "${proj}"
      profiles: ["${prof}"]
    service:
      health: {tcp: "127.0.0.1:8080"}
`
			f, err := config.LoadContent([]byte(cfg), filepath.Join(dir, "ferry.yaml"))
			if err != nil {
				t.Fatalf("加载基础配置失败：%v", err)
			}
			tg, _ := f.Target("prod")
			tg.Vars["proj"] = tc.project
			tg.Vars["prof"] = tc.profile
			spec, err := Spec(f, tg, f.App("stack"))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("应拦截非法展开值（project=%q profile=%q），却生成了单元：\n%s", tc.project, tc.profile, spec.UnitText)
				}
				return
			}
			if err != nil {
				t.Fatalf("合法展开值不应报错：%v", err)
			}
			if !strings.Contains(spec.UnitText, "composeProject="+tc.project) {
				t.Fatalf("单元头缺少 composeProject：%s", spec.UnitText)
			}
		})
	}

	// 直接调用 composeUnitText 传入含换行的 ComposeSpec 也必须拒绝
	fComp := loadTestConfig(t, `version: 1
project: shop
targets:
  prod: {host: 10.0.0.1, user: root}
apps:
  - name: stack
    type: compose
    compose: {file: compose.yaml}
    service: {health: {tcp: "127.0.0.1:8080"}}
`)
	tgComp, _ := fComp.Target("prod")
	appComp := fComp.App("stack")
	scComp := remoteScope(fComp, tgComp, appComp)
	if _, err := composeUnitText(fComp, tgComp, appComp, scComp, &proto.ComposeSpec{
		Project: "ok\nExecStartPre=/bin/evil",
		Files:   []string{"compose.yaml"},
	}); err == nil {
		t.Fatal("composeUnitText 必须拒绝含换行的 cs.Project")
	}

	// 2. Docker 字段展开后复验（network、host+ports 互斥、user、extraHosts、envFile）
	dockerCases := []struct {
		name    string
		vars    map[string]string
		wantErr bool
	}{
		{
			"valid_all",
			map[string]string{"net": "app_net", "usr": "1000:1000", "ehHost": "db.local", "ehTarget": "10.0.0.2", "ef": "/etc/app.env"},
			false,
		},
		{
			"network_host_with_ports_conflict",
			map[string]string{"net": "host", "usr": "1000:1000", "ehHost": "db.local", "ehTarget": "host-gateway", "ef": "/etc/app.env"},
			true,
		},
		{
			"network_HOST_uppercase_with_ports_conflict",
			map[string]string{"net": "HOST", "usr": "1000:1000", "ehHost": "db.local", "ehTarget": "10.0.0.2", "ef": "/etc/app.env"},
			true,
		},
		{
			"network_leading_dash",
			map[string]string{"net": "-badnet", "usr": "1000:1000", "ehHost": "db.local", "ehTarget": "10.0.0.2", "ef": "/etc/app.env"},
			true,
		},
		{
			"network_newline",
			map[string]string{"net": "bridge\nevil", "usr": "1000:1000", "ehHost": "db.local", "ehTarget": "10.0.0.2", "ef": "/etc/app.env"},
			true,
		},
		{
			"user_whitespace",
			map[string]string{"net": "bridge", "usr": "root --privileged", "ehHost": "db.local", "ehTarget": "10.0.0.2", "ef": "/etc/app.env"},
			true,
		},
		{
			"user_leading_dash",
			map[string]string{"net": "bridge", "usr": "-root", "ehHost": "db.local", "ehTarget": "10.0.0.2", "ef": "/etc/app.env"},
			true,
		},
		{
			"extra_host_invalid_ip",
			map[string]string{"net": "bridge", "usr": "1000:1000", "ehHost": "db.local", "ehTarget": "not-an-ip", "ef": "/etc/app.env"},
			true,
		},
		{
			"extra_host_leading_dash",
			map[string]string{"net": "bridge", "usr": "1000:1000", "ehHost": "-evil", "ehTarget": "127.0.0.1", "ef": "/etc/app.env"},
			true,
		},
		{
			"extra_host_newline",
			map[string]string{"net": "bridge", "usr": "1000:1000", "ehHost": "db.local", "ehTarget": "127.0.0.1\nevil", "ef": "/etc/app.env"},
			true,
		},
		{
			"envfile_leading_dash",
			map[string]string{"net": "bridge", "usr": "1000:1000", "ehHost": "db.local", "ehTarget": "10.0.0.2", "ef": "-/etc/app.env"},
			true,
		},
		{
			"envfile_newline",
			map[string]string{"net": "bridge", "usr": "1000:1000", "ehHost": "db.local", "ehTarget": "10.0.0.2", "ef": "/etc/a.env\n/etc/b.env"},
			true,
		},
	}
	for _, tc := range dockerCases {
		t.Run("docker_"+tc.name, func(t *testing.T) {
			f := loadTestConfig(t, `version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
    user: root
    vars:
      net: bridge
      usr: "1000:1000"
      ehHost: "db.local"
      ehTarget: "10.0.0.2"
      ef: "/etc/app.env"
apps:
  - name: api
    type: docker
    docker:
      image: nginx:1.27-alpine
      ports: ["127.0.0.1:8080:80"]
      network: "${net}"
      user: "${usr}"
      extraHosts: ["${ehHost}:${ehTarget}"]
    service:
      envFile: ["${ef}"]
      health: {tcp: "127.0.0.1:8080"}
`)
			tg, _ := f.Target("prod")
			for k, v := range tc.vars {
				tg.Vars[k] = v
			}
			_, err := Spec(f, tg, f.App("api"))
			if tc.wantErr && err == nil {
				t.Fatalf("应拦截非法展开值 %v", tc.vars)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("合法展开值不应报错：%v", err)
			}
		})
	}
}

// =============================================================================
// B168: KeyGen 验证新私钥登录时清除环境变量 KeyData/Passphrase 并校验 .pub 一致性
// =============================================================================

func TestB168KeyGenVerifyIgnoresEnvKeyDataAndChecksPubMatch(t *testing.T) {
	isolateFerryHome(t)

	// 生成两把独立 ed25519 私钥：envKey（环境变量中的旧密钥）与 diskKey（目标 keyPath 新密钥）
	genKeyPair := func() (ssh.Signer, []byte) {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		block, err := ssh.MarshalPrivateKey(priv, "test")
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		return signer, pem.EncodeToMemory(block)
	}
	envSigner, envPEM := genKeyPair()
	otherSigner, _ := genKeyPair()

	// 1. 单元测试 keyGenVerifyOptions：存在 FERRY_SSH_KEY 时必须清除 KeyData/KeyName 并恢复 cred.Passphrase
	tg := &config.Target{Name: "prod", Host: "127.0.0.1", Port: 22, User: "root", Auth: "key"}
	e := &Engine{
		File: &config.File{Project: "demo", Targets: map[string]*config.Target{"prod": tg}},
		Rep:  &recRep{},
		Getenv: func(k string) string {
			if k == "FERRY_SSH_KEY" {
				return string(envPEM)
			}
			return ""
		},
	}
	cred := e.credentials(tg)
	rawOpts := e.dialOptions(tg, cred)
	if len(rawOpts.KeyData) == 0 || rawOpts.KeyName == "" {
		t.Fatal("前置条件：普通 dialOptions 应加载 FERRY_SSH_KEY")
	}
	vopts := e.keyGenVerifyOptions(tg, cred, "/tmp/new_ed25519")
	if vopts.Auth != "key" || vopts.IdentityFile != "/tmp/new_ed25519" || !vopts.OnlyIdentity || len(vopts.KeyData) != 0 || vopts.KeyName != "" {
		t.Fatalf("keyGenVerifyOptions 未清空环境变量私钥覆盖：%+v", vopts)
	}

	// 2. 单元测试 authorizedKeyForSigner：匹配时保留注释，不匹配或多行时回退到 signer 公钥
	pubDir := t.TempDir()
	goodPub := filepath.Join(pubDir, "good.pub")
	wantLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(envSigner.PublicKey()))) + " my-comment"
	_ = os.WriteFile(goodPub, []byte(wantLine+"\n"), 0o644)
	if got := authorizedKeyForSigner(envSigner, goodPub); got != wantLine {
		t.Fatalf("匹配的 .pub 应保留注释，实际 %q", got)
	}
	mismatchPub := filepath.Join(pubDir, "mismatch.pub")
	_ = os.WriteFile(mismatchPub, ssh.MarshalAuthorizedKey(otherSigner.PublicKey()), 0o644)
	if got := authorizedKeyForSigner(envSigner, mismatchPub); !strings.HasPrefix(got, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(envSigner.PublicKey())))) {
		t.Fatalf("不匹配的 .pub 不得被采用，实际 %q", got)
	}
	multiLinePub := filepath.Join(pubDir, "multi.pub")
	_ = os.WriteFile(multiLinePub, []byte(wantLine+"\nsecond-line\n"), 0o644)
	if got := authorizedKeyForSigner(envSigner, multiLinePub); strings.Contains(got, "second-line") {
		t.Fatalf("多行 .pub 不得被采用，实际 %q", got)
	}

	// 3. 端到端 SSH 测试：
	//    服务器接受密码登录，在公钥登录时只接受 envSigner 而拒绝新生成的 keyPath，
	//    KeyGen 第 3 步必须真实测试新 keyPath 并报错，绝不能被 FERRY_SSH_KEY 误报通过！
	startKeySSHD := func(acceptPub func(ssh.PublicKey) bool) (int, ssh.PublicKey) {
		hostSigner, _ := genKeyPair()
		cfg := &ssh.ServerConfig{
			PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
			PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
				if acceptPub(k) {
					return nil, nil
				}
				return nil, errors.New("key rejected")
			},
		}
		cfg.AddHostKey(hostSigner)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				nc, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
					if err != nil {
						return
					}
					go ssh.DiscardRequests(reqs)
					for nch := range chans {
						ch, creqs, err := nch.Accept()
						if err != nil {
							continue
						}
						go func() {
							for r := range creqs {
								if r.Type == "exec" {
									var p struct{ Cmd string }
									ssh.Unmarshal(r.Payload, &p)
									r.Reply(true, nil)
									if strings.Contains(p.Cmd, "authorized_keys") {
										_, _ = io.WriteString(ch, "ADDED\n")
									}
									ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
									ch.Close()
								} else {
									r.Reply(false, nil)
								}
							}
						}()
					}
				}()
			}
		}()
		return ln.Addr().(*net.TCPAddr).Port, hostSigner.PublicKey()
	}

	// Case A: 服务端仅认环境变量旧私钥 -> KeyGen 必须失败（证明没有用 FERRY_SSH_KEY 绕过验证）
	portOnlyEnv, hostPubA := startKeySSHD(func(k ssh.PublicKey) bool {
		return bytes.Equal(k.Marshal(), envSigner.PublicKey().Marshal())
	})
	tgA := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: portOnlyEnv, User: "root", Auth: "key",
		HostKey: ssh.FingerprintSHA256(hostPubA),
	}
	engA := &Engine{
		File: &config.File{Project: "demo", Targets: map[string]*config.Target{"prod": tgA}},
		Rep:  &recRep{},
		Getenv: func(k string) string {
			switch k {
			case "FERRY_SSH_KEY":
				return string(envPEM)
			case secret.PasswordEnv(tgA.Name):
				return "p"
			}
			return ""
		},
	}
	keyPathA := filepath.Join(t.TempDir(), "new_a_ed25519")
	if _, err := engA.KeyGen("prod", keyPathA, KeyToNone); err == nil {
		t.Fatal("服务端拒绝新密钥时，KeyGen 绝不能借 FERRY_SSH_KEY 误报验证成功")
	}

	// Case B: 服务端拒绝环境变量旧私钥、接受新私钥 -> KeyGen 必须成功！
	portOnlyNew, hostPubB := startKeySSHD(func(k ssh.PublicKey) bool {
		return !bytes.Equal(k.Marshal(), envSigner.PublicKey().Marshal())
	})
	tgB := &config.Target{
		Name: "prod", Host: "127.0.0.1", Port: portOnlyNew, User: "root", Auth: "key",
		HostKey: ssh.FingerprintSHA256(hostPubB),
	}
	engB := &Engine{
		File: &config.File{Project: "demo", Targets: map[string]*config.Target{"prod": tgB}},
		Rep:  &recRep{},
		Getenv: func(k string) string {
			switch k {
			case "FERRY_SSH_KEY":
				return string(envPEM)
			case secret.PasswordEnv(tgB.Name):
				return "p"
			}
			return ""
		},
	}
	keyPathB := filepath.Join(t.TempDir(), "new_b_ed25519")
	resB, err := engB.KeyGen("prod", keyPathB, KeyToNone)
	if err != nil || !resB.Generated || !resB.Installed {
		t.Fatalf("存在无关 FERRY_SSH_KEY 时，新密钥验证仍应成功：res=%+v err=%v", resB, err)
	}
}

// =============================================================================
// B169: SearchLogs 指定版本 journal 日志未命中 run 时返回明确错误，绝不退化全历史检索
// =============================================================================

func TestB169SearchLogsRejectsMissingHistoricalJournalRun(t *testing.T) {
	ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	curRun := proto.LogRun{Release: "20261201-cur", Current: true, Start: ts}
	oldRun := proto.LogRun{Release: "20261130-old", ID: "run-1", Current: false, Start: ts.Add(-2 * time.Hour), End: ts.Add(-time.Hour)}

	// 1. 单元测试 selectJournalSearchRun
	if r, err := selectJournalSearchRun([]proto.LogRun{curRun}, "", ""); err != nil || r == nil || !r.Current {
		t.Fatalf("当前运行应匹配：r=%+v err=%v", r, err)
	}
	if r, err := selectJournalSearchRun([]proto.LogRun{oldRun}, "20261130-old", ""); err != nil || r == nil || r.ID != "run-1" {
		t.Fatalf("历史版本应匹配：r=%+v err=%v", r, err)
	}
	if r, err := selectJournalSearchRun([]proto.LogRun{}, "20261101-gone", ""); err == nil || r != nil || !strings.Contains(err.Error(), "20261101-gone") {
		t.Fatalf("不存在的历史版本必须返回明确错误，实际 r=%+v err=%v", r, err)
	}
	if r, err := selectJournalSearchRun([]proto.LogRun{}, "20261101-gone", "run-missing"); err == nil || r != nil || !strings.Contains(err.Error(), "run-missing") {
		t.Fatalf("不存在的 run ID 必须返回明确错误，实际 r=%+v err=%v", r, err)
	}
	if r, err := selectJournalSearchRun([]proto.LogRun{curRun}, "20261201-cur", ""); err == nil || r != nil {
		t.Fatalf("指定当前版本 release 且无历史归档时不得退化为 nil：r=%+v err=%v", r, err)
	}
	if r, err := selectJournalSearchRun([]proto.LogRun{oldRun}, "", "run-1"); err == nil || r != nil {
		t.Fatalf("仅传 run 未传 release 应返回明确错误：r=%+v err=%v", r, err)
	}

	// 2. 端到端 SSH 测试：agent logruns 返回 CodeOK + 空切片时，SearchLogs 报错且绝不执行 journalctl
	isolateFerryHome(t)
	var journalCalled atomic.Int32
	d := newServeSSHDWithExec(t, func(cmd string, ch ssh.Channel) uint32 {
		switch {
		case strings.Contains(cmd, " logruns"):
			_, _ = io.Copy(io.Discard, ch)
			resp, _ := json.Marshal(proto.Result{T: "result", RC: proto.CodeOK, Data: json.RawMessage(`[]`)})
			_, _ = ch.Write(append(resp, '\n'))
			return 0
		case strings.Contains(cmd, "journalctl"):
			journalCalled.Add(1)
			_, _ = io.WriteString(ch, "1:OTHER_VERSION_ERROR\n")
			return 0
		default:
			return 0
		}
	})
	f := loadTestConfig(t, fmt.Sprintf(`version: 1
project: shop
targets:
  prod:
    host: 127.0.0.1
    port: %d
    user: root
    runAs: app
    auth: password
    hostKey: %q
apps:
  - name: api
    type: binary
    artifact: {path: api}
    service: {exec: ["${running}/api"]}
`, d.port, ssh.FingerprintSHA256(d.key)))
	tg, _ := f.Target("prod")
	eng := &Engine{
		File: f,
		Rep:  &recRep{},
	}
	seedMockAgentPool(t, eng, tg, d)
	_, err := eng.SearchLogs("prod", "api", SearchOptions{
		Journal: true,
		Release: "20261101-pruned",
		Keyword: "ERROR",
	})
	if err == nil || !strings.Contains(err.Error(), "20261101-pruned") {
		t.Fatalf("未命中历史 run 时 SearchLogs 必须返回明确错误，实际：%v", err)
	}
	if journalCalled.Load() != 0 {
		t.Fatalf("未命中历史 run 时绝不能退化调用 journalctl，实际调用 %d 次", journalCalled.Load())
	}
}

// =============================================================================
// B170: 多目标安装 Nginx 阶段 1 失败复用 + 并发下载同步与原子元数据写入
// =============================================================================

func TestB170MultiTargetNginxDownloadSyncAndAtomicMeta(t *testing.T) {
	origDownload := nginxDownloadFunc
	t.Cleanup(func() { nginxDownloadFunc = origDownload })

	// 1. 并发调用 e.nginxPackage 必须串行化为单次下载，元数据原子落盘且无残留暂存文件
	runtimeRoot := t.TempDir()
	var calls atomic.Int32
	nginxDownloadFunc = func(ctx context.Context, source, series, arch, dir string, progress jdk.Progress) (*nginxrt.Meta, error) {
		calls.Add(1)
		time.Sleep(25 * time.Millisecond)
		content := []byte("fake-nginx-binary-payload-v1.28.0")
		sum := sha256.Sum256(content)
		m := &nginxrt.Meta{
			ID:      "nginx-1.28.0-" + arch,
			Version: "1.28.0",
			Series:  "1.28",
			Arch:    arch,
			SHA256:  hex.EncodeToString(sum[:]),
			Size:    int64(len(content)),
			File:    "nginx-1.28.0-" + arch + "-linux",
			Source:  source,
			AddedAt: time.Now(),
		}
		if err := os.WriteFile(filepath.Join(dir, m.File), content, 0o755); err != nil {
			return nil, err
		}
		return m, nil
	}

	const workers = 12
	var wg sync.WaitGroup
	metas := make([]*nginxrt.Meta, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			eng := &Engine{Rep: &recRep{}}
			eng.Settings.Runtime.CacheDir = runtimeRoot
			metas[idx], errs[idx] = eng.nginxPackage("1.28", "x86_64")
		}(i)
	}
	close(start)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("12 路并发 nginxPackage 必须同步为仅下载 1 次，实际下载了 %d 次", got)
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil || metas[i] == nil || metas[i].Version != "1.28.0" {
			t.Fatalf("worker %d 结果异常：meta=%+v err=%v", i, metas[i], errs[i])
		}
	}
	var stRef settings.Settings
	stRef.Runtime.CacheDir = runtimeRoot
	cacheDir := stRef.NginxDir()
	ents, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range ents {
		if strings.HasPrefix(ent.Name(), ".nginx-stage-") || strings.HasPrefix(ent.Name(), ".nginx-meta-") {
			t.Errorf("缓存目录存在未清理的临时文件：%s", ent.Name())
		}
	}
	if found := nginxrt.Find(cacheDir, "1.28", "x86_64"); found == nil || found.Version != "1.28.0" {
		t.Fatalf("原子落盘后的缓存元数据无法被 nginxrt.Find 读取：%+v", found)
	}

	// 2. installRuntimesAll 阶段 1 下载 nginx 失败后，阶段 2 绝不再并发重复下载
	failRuntimeRoot := t.TempDir()
	var failCalls atomic.Int32
	nginxDownloadFunc = func(ctx context.Context, source, series, arch, dir string, progress jdk.Progress) (*nginxrt.Meta, error) {
		failCalls.Add(1)
		return nil, errors.New("simulated network timeout")
	}

	makePlan := func(name string, required bool) *targetPlan {
		sp := proto.AppSpec{Name: "web", RuntimeNginx: "nginx-1.28"}
		if !required {
			sp.HTTPS = &proto.BackendHTTPS{}
		}
		return &targetPlan{
			t:         &config.Target{Name: name},
			s:         &session{arch: "amd64"},
			needNginx: []string{"nginx-1.28"},
			items:     []*item{{app: &config.App{Name: "web"}, spec: sp}},
		}
	}

	// 2a. 可选 HTTPS nginx：阶段 1 失败一次，阶段 2 全部 3 台直接复用失败记录并告警降级，总下载次数仍为 1
	repOpt := &syncRecRep{}
	engOpt := &Engine{Rep: repOpt}
	engOpt.Settings.Runtime.CacheDir = failRuntimeRoot
	optPlans := []*targetPlan{makePlan("t1", false), makePlan("t2", false), makePlan("t3", false)}
	if err := engOpt.installRuntimesAll(optPlans, true); err != nil {
		t.Fatalf("可选 HTTPS nginx 失败应降级继续而非中止部署：%v", err)
	}
	if got := failCalls.Load(); got != 1 {
		t.Fatalf("阶段 1 失败后阶段 2 不应并发重下 nginx，期望 1 次，实际 %d 次", got)
	}
	if ws := repOpt.warnList(); len(ws) < 3 {
		t.Fatalf("各目标应输出 HTTPS nginx 降级告警，实际：%v", ws)
	}

	// 2b. 必需静态/ZD nginx：阶段 1 失败一次即标记失败，绝不进入阶段 2 重下
	failCalls.Store(0)
	engReq := &Engine{Rep: &syncRecRep{}}
	engReq.Settings.Runtime.CacheDir = failRuntimeRoot
	reqPlans := []*targetPlan{makePlan("s1", true), makePlan("s2", true)}
	if err := engReq.installRuntimesAll(reqPlans, false); err == nil {
		t.Fatal("必需 nginx 下载失败且 cont=false 时应直接返回错误")
	}
	if got := failCalls.Load(); got != 1 {
		t.Fatalf("必需 nginx 阶段 1 失败后不应重试下载，期望 1 次，实际 %d 次", got)
	}
}

type syncRecRep struct {
	quietReporter
	mu    sync.Mutex
	warns []string
}

func (r *syncRecRep) Warn(f string, a ...any) {
	r.mu.Lock()
	r.warns = append(r.warns, fmt.Sprintf(f, a...))
	r.mu.Unlock()
}

func (r *syncRecRep) warnList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.warns...)
}

// =============================================================================
// B180: followCmd 防符号链接 TOCTOU 越权读与 ls -1td 目录过滤
// =============================================================================

func TestB180FollowCmdHardeningAndDirectoryFilter(t *testing.T) {
	// 1. 静态命令结构断言
	globFollow := followCmdWithBase(LogOptions{Lines: 20, Follow: true}, "/opt/app/versions/v1/logs/*", "/opt/app/versions/v1")
	for _, must := range []string{
		"ls -1td -- ",
		"safe_log",
		`[ ! -L "$p" ] && [ -f "$p" ]`,
		"realpath -e --",
		"is_secret_path",
		"tail -n 20 -f --",
	} {
		if !strings.Contains(globFollow, must) {
			t.Errorf("followCmd(glob+follow) 缺少安全要素 %q：\n%s", must, globFollow)
		}
	}
	if strings.Contains(globFollow, " -F ") {
		t.Fatalf("followCmd 不应使用按路径重开且会跟随软链的 tail -F：\n%s", globFollow)
	}

	// 2. 真实 POSIX sh 执行测试（Linux / macOS / 带 sh+realpath 的环境）
	if runtime.GOOS == "windows" {
		return
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("缺少 sh")
	}
	if _, err := exec.LookPath("realpath"); err != nil {
		t.Skip("缺少 realpath")
	}

	rootDir := t.TempDir()
	logsDir := filepath.Join(rootDir, "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 创建密钥文件与普通日志
	secretFile := filepath.Join(rootDir, proto.AppSecretsFile)
	if err := os.WriteFile(secretFile, []byte("TOP_SECRET_VALUE=DO_NOT_LEAK\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	safeLog := filepath.Join(logsDir, "app-1.log")
	if err := os.WriteFile(safeLog, []byte("safe-log-line-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(safeLog, oldTime, oldTime)

	// 创建更新时间戳的匹配子目录（旧 ls -1t 无 -d 会误展开它）
	subDir := filepath.Join(logsDir, "app-2-subdir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "inside.log"), []byte("subdir-content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	midTime := time.Now().Add(-1 * time.Minute)
	_ = os.Chtimes(subDir, midTime, midTime)

	// 创建最新时间戳的符号链接，指向 .ferry-secrets.env（旧 followCmd 会跟随读取密钥！）
	evilLink := filepath.Join(logsDir, "app-3-evil.log")
	if err := os.Symlink(secretFile, evilLink); err != nil {
		t.Fatal(err)
	}

	// 2a. 通配符非跟随：必须跳过最新符号链接和次新子目录，准确选中普通文件 app-1.log
	cmdGlob := followCmdWithBase(LogOptions{Lines: 10, Follow: false}, filepath.ToSlash(logsDir)+"/app-*", filepath.ToSlash(rootDir))
	out, err := exec.Command(sh, "-c", cmdGlob).CombinedOutput()
	if err != nil {
		t.Fatalf("通配符日志读取应跳过目录和软链并成功读取普通日志：%v\n%s", err, out)
	}
	if !strings.Contains(string(out), "safe-log-line-1") {
		t.Fatalf("未读取到安全普通日志内容：%s", out)
	}
	if strings.Contains(string(out), "TOP_SECRET_VALUE") || strings.Contains(string(out), "subdir-content") {
		t.Fatalf("泄露了软链目标或误展开了子目录：%s", out)
	}

	// 2b. 单文件直接指向符号链接：必须报错退出且绝不泄露密钥内容
	cmdSym := followCmdWithBase(LogOptions{Lines: 10, Follow: false}, filepath.ToSlash(evilLink), filepath.ToSlash(rootDir))
	outSym, errSym := exec.Command(sh, "-c", cmdSym).CombinedOutput()
	if errSym == nil {
		t.Fatalf("指向密钥的符号链接必须被拒绝，实际成功输出：%s", outSym)
	}
	if strings.Contains(string(outSym), "TOP_SECRET_VALUE") {
		t.Fatalf("单文件软链拒绝失败并泄露密钥：%s", outSym)
	}

	// 2c. 中间目录符号链接逃逸（logs/escape -> rootDir，匹配 logs/*/.* 或 logs/*/*.env）
	escDirLink := filepath.Join(logsDir, "escape")
	if err := os.Symlink(rootDir, escDirLink); err != nil {
		t.Fatal(err)
	}
	cmdEsc := followCmdWithBase(LogOptions{Lines: 10, Follow: false}, filepath.ToSlash(filepath.Join(escDirLink, proto.AppSecretsFile)), filepath.ToSlash(rootDir))
	outEsc, errEsc := exec.Command(sh, "-c", cmdEsc).CombinedOutput()
	if errEsc == nil || strings.Contains(string(outEsc), "TOP_SECRET_VALUE") {
		t.Fatalf("中间目录软链逃逸必须被拒绝：err=%v out=%s", errEsc, outEsc)
	}
}
