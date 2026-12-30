package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/ai"
	"github.com/captain/ferry/internal/config"
)

// 工具的参数定义里不能有 null（DeepSeek 等接口会拒绝：null is not of type "array"）
func TestAIToolSchemasHaveNoNull(t *testing.T) {
	e := &Engine{}
	for _, mode := range []string{AIReadOnly, AIConfirm} {
		for _, tg := range []*config.Target{{Name: "a", User: "root"}, {Name: "b", Plain: true, User: "root"}} {
			for _, tool := range e.aiTools(nil, tg, mode, "c") {
				b, err := json.Marshal(tool.Schema)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(b), "null") {
					t.Errorf("%s 的参数定义里有 null：%s", tool.Name, b)
				}
				if tool.Schema["type"] != "object" {
					t.Errorf("%s 的参数定义应是 object：%s", tool.Name, b)
				}
			}
		}
	}
}

// 只读模式没有改动的工具；确认模式里改动的工具都要确认，只读的命令不用
func TestAIToolsByMode(t *testing.T) {
	e := &Engine{}
	tg := &config.Target{Name: "a", User: "root"}
	names := func(mode string) map[string]bool {
		m := map[string]bool{}
		for _, tool := range e.aiTools(nil, tg, mode, "c") {
			m[tool.Name] = true
		}
		return m
	}
	ro, cf := names(AIReadOnly), names(AIConfirm)
	for _, n := range []string{"write_file", "app_control", "rollback", "software_install", "software_control", "save_software_template", "files_upload"} {
		if ro[n] {
			t.Errorf("只读模式不应有 %s", n)
		}
		if !cf[n] {
			t.Errorf("确认模式应有 %s", n)
		}
	}
	for _, n := range []string{"files_list", "files_preview", "files_size", "files_access", "files_download", "server_info", "app_info", "app_log_runs", "keep_scan"} {
		if !ro[n] || !cf[n] {
			t.Errorf("查看工具 %s 应当在两种模式里都有", n)
		}
	}
	plain := map[string]bool{}
	for _, tool := range e.aiTools(nil, &config.Target{Name: "p", Plain: true, User: "root"}, AIConfirm, "c") {
		plain[tool.Name] = true
	}
	for _, want := range []string{"write_file", "patch_file", "server_info", "server_ports", "server_software", "software_install", "software_config_get", "software_config_edit", "files_list"} {
		if !plain[want] {
			t.Errorf("独立连接应开放服务器级工具 %s：%v", want, plain)
		}
	}
	for _, forbid := range []string{"app_control", "app_status", "app_logs", "deploy", "rollback", "config_get", "keep_scan"} {
		if plain[forbid] {
			t.Errorf("独立连接不应暴露项目级工具 %s：%v", forbid, plain)
		}
	}

	for _, tool := range e.aiTools(nil, tg, AIConfirm, "c") {
		switch tool.Name {
		case "run_command":
			if tool.Approve(context.Background(), json.RawMessage(`{"command":"df -h"}`)) != nil {
				t.Error("只读命令不用确认")
			}
			ap := tool.Approve(context.Background(), json.RawMessage(`{"command":"yum install -y redis"}`))
			if ap == nil || ap.Kind != "命令：yum install" || !ap.AsRoot || ap.Danger != "" {
				t.Errorf("yum install 要确认：%+v", ap)
			}
			if ap := tool.Approve(context.Background(), json.RawMessage(`{"command":"rm -rf /opt/x"}`)); ap == nil || ap.Danger == "" {
				t.Errorf("rm 是危险命令：%+v", ap)
			}
		case "app_control":
			if ap := tool.Approve(context.Background(), json.RawMessage(`{"apps":["System"],"action":"stop"}`)); ap == nil || ap.Danger == "" {
				t.Errorf("停止应用要确认并标危险：%+v", ap)
			}
		case "save_software_template":
			if tool.Approve(context.Background(), json.RawMessage(`{"yaml":"id: X"}`)) != nil {
				t.Error("格式不对的模板不用打扰用户，执行时把错误交回模型")
			}
		}
	}
	for _, tool := range e.aiTools(nil, tg, AIReadOnly, "c") {
		if tool.Name == "run_command" && tool.Approve(context.Background(), json.RawMessage(`{"command":"yum install -y redis"}`)) != nil {
			t.Error("只读模式下不会请求确认（直接拒绝）")
		}
	}
}

// 长输出保留开头和结尾（出错信息一般在最后）
func TestHeadTail(t *testing.T) {
	h := &headTail{headMax: 20, tailMax: 20}
	for i := 0; i < 100; i++ {
		h.add(fmt.Sprintf("line %d", i))
	}
	h.add("ERROR: 安装失败")
	out := h.String()
	if !strings.HasPrefix(out, "line 0\n") || !strings.Contains(out, "中间省略") || !strings.HasSuffix(out, "ERROR: 安装失败\n") {
		t.Fatalf("输出：%s", out)
	}
}

// 生产服务器：每个改动都要确认，不能「同类不再询问」
func TestAIProductionAlwaysAsks(t *testing.T) {
	e := &Engine{}
	for _, tool := range e.aiTools(nil, &config.Target{Name: "p", User: "root", Production: true}, AIConfirm, "c") {
		if tool.Name == "run_command" {
			ap := tool.Approve(context.Background(), json.RawMessage(`{"command":"yum install -y redis"}`))
			if ap == nil || ap.Once == "" {
				t.Fatalf("生产服务器应每次确认：%+v", ap)
			}
			if tool.Approve(context.Background(), json.RawMessage(`{"command":"df -h"}`)) != nil {
				t.Fatal("只读命令不用确认")
			}
		}
	}
	no := false
	if (&config.Target{AIChanges: &no}).AllowAIChanges() || !(&config.Target{}).AllowAIChanges() {
		t.Fatal("aiChanges")
	}
}

// AI 保存的模板标上 origin: ai
func TestMarkAITemplate(t *testing.T) {
	y, err := markAITemplate("id: demo\norigin: mine\nname: 演示\n")
	if err != nil {
		t.Fatalf("markAITemplate 失败：%v", err)
	}
	if !strings.HasPrefix(y, "origin: ai") || strings.Count(y, "origin:") != 1 || !strings.Contains(y, "name: 演示") {
		t.Fatalf("%s", y)
	}
}

// 用户填的值经标准输入设成环境变量：不出现在命令行上，命令本身仍接原来的输入（没有时是 /dev/null）。
func TestWrapCommandSecrets(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("没有 sh")
	}
	env := map[string]string{"FERRY_SECRET_PW": `p@ss 'w"0rd' $x`}
	for _, c := range []struct {
		stdin []byte
		want  string
	}{
		{nil, "[p@ss 'w\"0rd' $x]()"},
		{[]byte("文件内容\n"), "[p@ss 'w\"0rd' $x](文件内容)"},
	} {
		line, in := wrapCommand(`printf '[%s](%s)' "$FERRY_SECRET_PW" "$(cat)"`, c.stdin, env, "")
		if strings.Contains(line, "p@ss") {
			t.Fatalf("命令行里不应该有值：%s", line)
		}
		cmd := exec.Command(sh, "-c", line)
		cmd.Stdin = bytes.NewReader(in)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v：%s", err, out)
		}
		got := strings.SplitN(string(out), "\n", 2)
		if len(got) != 2 || !strings.HasPrefix(got[0], pidMark) || got[1] != c.want {
			t.Fatalf("输出 = %q，想要 %q", out, c.want)
		}
	}
}

// ask_secret 只在允许改动时有；用到代号的只读命令也要确认，没填过的不打扰用户
func TestAISecretTools(t *testing.T) {
	e := &Engine{}
	tg := &config.Target{Name: "a", User: "root", Plain: true}
	has := func(mode string) bool {
		for _, tool := range e.aiTools(nil, tg, mode, "c-tools") {
			if tool.Name == "ask_secret" {
				return true
			}
		}
		return false
	}
	if has(AIReadOnly) || !has(AIConfirm) {
		t.Fatal("ask_secret 只在允许改动时有")
	}
	defer ai.ForgetSecrets("c-tools")
	ai.SetSecret("c-tools", "pw", "secret-value")
	var run ai.Tool
	for _, tool := range e.aiTools(nil, tg, AIConfirm, "c-tools") {
		if tool.Name == "run_command" {
			run = tool
		}
	}
	ap := run.Approve(context.Background(), json.RawMessage(`{"command":"echo \"$FERRY_SECRET_PW\""}`))
	if ap == nil || ap.Once == "" {
		t.Fatalf("用到代号的只读命令也要每次确认：%+v", ap)
	}
	if ap := run.Approve(context.Background(), json.RawMessage(`{"command":"echo \"$FERRY_SECRET_NOPE\""}`)); ap != nil {
		t.Fatal("没填过的不用问用户，执行时告诉模型")
	}
	if ap := run.Approve(context.Background(), json.RawMessage(`{"command":"df -h"}`)); ap != nil {
		t.Fatal("内置诊断命令不用确认")
	}
}

func TestAIDetailedToolsAndUploadHardening(t *testing.T) {
	// 1. 文件与详细应用工具均受 ShareData 门控
	for _, name := range []string{"files_list", "files_preview", "files_size", "files_access", "files_download", "app_info", "app_log_runs", "keep_scan"} {
		if !aiDetailedTool(name) {
			t.Errorf("%s 必须纳入 aiDetailedTool 门控", name)
		}
	}

	// 2. 生产服务器与 aiChanges=false 不得注册 files_upload，生产服务器也不注册 deploy
	e := &Engine{File: &config.File{Project: "demo", Apps: []*config.App{{Name: "api", Type: "binary"}}}}
	hasTool := func(tg *config.Target, want string) bool {
		for _, tool := range e.aiTools(nil, tg, AIConfirm, "c") {
			if tool.Name == want {
				return true
			}
		}
		return false
	}
	prod := &config.Target{Name: "prod", User: "root", Production: true}
	if hasTool(prod, "files_upload") || hasTool(prod, "deploy") {
		t.Fatal("生产服务器不得注册 files_upload 或 deploy")
	}
	no := false
	roTarget := &config.Target{Name: "ro", User: "root", AIChanges: &no}
	if hasTool(roTarget, "files_upload") {
		t.Fatal("aiChanges=false 服务器不得注册 files_upload")
	}
	// 无 backups 与无 job 时动态裁剪不相关工具
	dev := &config.Target{Name: "dev", User: "deploy"}
	for _, pruned := range []string{"backup_status", "backup_run", "backup_fetch", "run_job"} {
		if hasTool(dev, pruned) {
			t.Errorf("未配置备份和定时任务时应裁剪 %s", pruned)
		}
	}

	// 3. files_upload 目录递归大小、敏感本地文件高危标注、非 root 无 FileSudo 时 AsRoot=false
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("12345"), 0o644)
	os.WriteFile(filepath.Join(dir, "sub", "b.txt"), []byte("1234567890"), 0o644)
	envFile := filepath.Join(dir, ".env")
	os.WriteFile(envFile, []byte("SECRET=1"), 0o600)

	var upload ai.Tool
	for _, tool := range e.aiTools(nil, dev, AIConfirm, "c") {
		if tool.Name == "files_upload" {
			upload = tool
			break
		}
	}
	if upload.Name == "" {
		t.Fatal("非生产服务器确认模式应有 files_upload")
	}
	inDir, _ := json.Marshal(map[string]any{"locals": []string{dir}, "dir": "/opt/app"})
	apDir := upload.Approve(context.Background(), inDir)
	if apDir == nil || apDir.AsRoot || !strings.Contains(apDir.Detail, "3 个文件") || !strings.Contains(apDir.Detail, "23 B") || apDir.Danger == "" || apDir.Once == "" {
		t.Fatalf("目录上传确认信息或子文件敏感告警不准确：%+v", apDir)
	}
	inEnv, _ := json.Marshal(map[string]any{"locals": []string{envFile}, "dir": "/opt/app"})
	apEnv := upload.Approve(context.Background(), inEnv)
	if apEnv == nil || apEnv.Danger == "" {
		t.Fatalf("上传本机 .env 文件应标注高危：%+v", apEnv)
	}
	e.FileSudo = true
	apSudo := upload.Approve(context.Background(), inDir)
	if apSudo == nil || !apSudo.AsRoot {
		t.Fatalf("启用 FileSudo 时上传应标注 AsRoot：%+v", apSudo)
	}
}

func TestAISystemPromptStructureAndConsistency(t *testing.T) {
	e := &Engine{File: &config.File{Project: "shop", Apps: []*config.App{
		{Name: "api", Type: "binary", Service: config.Service{Unit: "shop-api.service"}},
	}}}
	tg := &config.Target{Name: "dev", User: "root", Root: "/opt/shop", RunAs: "shop"}

	ro := e.aiSystemPrompt(nil, tg, AIReadOnly, false)
	if strings.Contains(ro, "tail -n 200") {
		t.Fatalf("只读模式提示词不应诱导模型执行 tail -n 200：\n%s", ro)
	}
	secIdx := strings.Index(ro, "<security_boundary>")
	modeIdx := strings.Index(ro, "<operating_mode>")
	envIdx := strings.Index(ro, "<environment>")
	if secIdx < 0 || modeIdx <= secIdx || envIdx <= modeIdx {
		t.Fatalf("提示词结构顺序应为静态优先、环境放最后：sec=%d mode=%d env=%d", secIdx, modeIdx, envIdx)
	}
	if !strings.Contains(ro, "明细共享状态：已关闭") {
		t.Fatal("shareData=false 时应明确告知明细共享已关闭")
	}

	cf := e.aiSystemPrompt(nil, tg, AIConfirm, true)
	if !strings.Contains(cf, "明细共享状态：已开启") || !strings.Contains(cf, "只读排查可并行") {
		t.Fatal("confirm + shareData=true 提示词缺少预期引导")
	}
}
