package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/approve"
	"github.com/captain/ferry/internal/settings"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func appCardToken(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil {
		t.Fatal("CallToolResult 为空")
	}
	if sc, ok := res.StructuredContent.(map[string]any); ok {
		if _, leaked := sc["appToken"]; leaked {
			t.Fatalf("appToken 绝不能出现在模型可见的 StructuredContent 中：%#v", sc)
		}
	}
	tok, _ := res.Meta["appToken"].(string)
	if tok == "" {
		t.Fatalf("CallToolResult.Meta 缺少 appToken：%#v", res.Meta)
	}
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcp.TextContent); ok && strings.Contains(tc.Text, tok) {
			t.Fatal("appToken 绝不能泄露到模型可读的 Content 文本中")
		}
	}
	if b, err := json.Marshal(res.StructuredContent); err == nil && strings.Contains(string(b), tok) {
		t.Fatalf("appToken 绝不能泄露到 StructuredContent 任何位置：%s", b)
	}
	return tok
}

func disableAppMinAnswer(t *testing.T) {
	t.Helper()
	old := minAppAnswer
	minAppAnswer = 0
	t.Cleanup(func() { minAppAnswer = old })
}

func isAppOnlyTool(tl *mcp.Tool) bool {
	if tl == nil || tl.Meta == nil {
		return false
	}
	ui, ok := tl.Meta["ui"].(map[string]any)
	if !ok {
		return false
	}
	vis, ok := ui["visibility"].([]any)
	if !ok || len(vis) != 1 {
		return false
	}
	s, _ := vis[0].(string)
	return s == "app"
}

func setupConfirmEnv(t *testing.T) (shopPath string, approverPath string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	file := filepath.Join(t.TempDir(), "approver.json")
	oldFile := approverFile
	approverFile = func() string { return file }
	t.Cleanup(func() { approverFile = oldFile })

	shop := writeProject(t, filepath.Join(t.TempDir(), "shop"), shopYAML)
	st := settings.Defaults()
	st.Desktop.Projects = []settings.Project{{Path: shop, Name: "商城"}}
	st.MCP.AllowChanges = true
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	return shop, file
}

func connectMCPApp(t *testing.T, dir string) *mcp.ClientSession {
	t.Helper()
	srv, closeSrv := New(Options{Version: "test", Dir: dir})
	t.Cleanup(closeSrv)
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	caps := &mcp.ClientCapabilities{}
	caps.AddExtension(mcpAppExtension, map[string]any{"mimeTypes": []string{confirmAppMIME}})
	c := mcp.NewClient(&mcp.Implementation{Name: "app-ide", Version: "2.0"}, &mcp.ClientOptions{
		Capabilities: caps,
	})
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func connectElicitOpts(t *testing.T, dir string, handler func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)) *mcp.ClientSession {
	t.Helper()
	srv, closeSrv := New(Options{Version: "test", Dir: dir})
	t.Cleanup(closeSrv)
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "elicit-ide", Version: "1.5"}, &mcp.ClientOptions{
		ElicitationHandler: handler,
	})
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestConfirmPolicyMatrix(t *testing.T) {
	setupConfirmEnv(t)

	// 默认仅桌面端
	if ok, _, _ := PrepareClientApproval(&approve.Request{Action: "deploy"}); ok {
		t.Fatal("默认不应允许客户端确认")
	}

	// 开启客户端确认，默认范围 standard（L2）
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	settings.Save(st)

	for _, act := range []string{"deploy", "start", "stop", "restart", "rollback", "sw-restart", "run-job", "backup-run", "backup-fetch"} {
		if ok, reason, _ := PrepareClientApproval(&approve.Request{Action: act}); !ok {
			t.Errorf("常规运维 %s 应允许客户端确认：%s", act, reason)
		}
	}
	for _, act := range []string{"exec", "write-file", "config-edit", "db-exec", "create", "secret", "fw-enable", "port-open", "ssh-kick", "upload-file"} {
		if ok, _, _ := PrepareClientApproval(&approve.Request{Action: act}); ok {
			t.Errorf("standard 模式下 %s 不应在客户端确认", act)
		}
	}

	// 切到 all：除 secret 和高危外均允许
	st.MCP.ClientConfirmScope = "all"
	settings.Save(st)
	if ok, _, _ := PrepareClientApproval(&approve.Request{Action: "secret"}); ok {
		t.Fatal("secret 绝不能在客户端确认")
	}
	for _, act := range []string{"exec", "write-file", "config-edit", "db-exec", "create", "upload-file"} {
		if ok, reason, _ := PrepareClientApproval(&approve.Request{Action: act}); !ok {
			t.Errorf("all 模式下无高危的 %s 应允许客户端确认：%s", act, reason)
		}
	}
	// 默认高危强制回退桌面端
	if ok, reason, _ := PrepareClientApproval(&approve.Request{Action: "exec", Danger: "包含 rm -rf"}); ok || !strings.Contains(reason, "高危") {
		t.Fatalf("命中 Danger 默认应强制桌面端：%v %s", ok, reason)
	}
	// 关闭高危兜底后允许
	off := false
	st.MCP.ForceDesktopOnDanger = &off
	settings.Save(st)
	if ok, reason, _ := PrepareClientApproval(&approve.Request{Action: "exec", Danger: "包含 rm -rf"}); !ok {
		t.Fatalf("关闭高危兜底后应允许：%s", reason)
	}
}

func TestElicitationApproveRejectFallbackAndSafeDefault(t *testing.T) {
	_, file := setupConfirmEnv(t)
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	settings.Save(st)

	hub := approve.NewHub(file)
	AttachApprovalHandlers(hub)
	reqs := make(chan approve.Request, 8)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	oldMin := minAnswer
	minAnswer = 40 * time.Millisecond
	t.Cleanup(func() { minAnswer = oldMin })

	var mode string
	var sawSchema map[string]any
	cs := connectElicitOpts(t, t.TempDir(), func(ctx context.Context, r *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		sawSchema, _ = r.Params.RequestedSchema.(map[string]any)
		switch mode {
		case "approve":
			time.Sleep(60 * time.Millisecond)
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
		case "unchecked":
			time.Sleep(60 * time.Millisecond)
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"approve": false}}, nil
		case "empty":
			time.Sleep(60 * time.Millisecond)
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{}}, nil
		case "fast-accept":
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
		case "err":
			return nil, errors.New("elicitation ui crashed")
		default:
			time.Sleep(60 * time.Millisecond)
			return &mcp.ElicitResult{Action: "decline"}, nil
		}
	})

	restart := map[string]any{"target": "test", "action": "restart", "apps": []string{"api"}, "reason": "验证表单"}

	// 1. 正常同意：桌面端收到 ClientConfirmed=true 且 ConfirmChannel="elicitation"
	mode = "approve"
	go func() {
		r := <-reqs
		if !r.ClientConfirmed || r.ConfirmChannel != "elicitation" {
			t.Errorf("应标记客户端表单确认：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Approve: true, Note: r.ConfirmNote})
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"ok":true}`)})
	}()
	if text, isErr := callText(t, cs, "app_control", restart); isErr || !strings.Contains(text, `"state": "完成"`) {
		t.Fatalf("表单同意应执行成功：%v %s", isErr, text)
	}
	// 验证安全默认值（绝不是 default: true）
	props, _ := sawSchema["properties"].(map[string]any)
	ap, _ := props["approve"].(map[string]any)
	if ap["default"] != false {
		t.Fatalf("approve 默认值必须为 false：%v", ap)
	}

	// 2. 取消勾选或空内容提交：按拒绝处理，不弹桌面端
	for _, m := range []string{"unchecked", "empty", "decline"} {
		mode = m
		if text, isErr := callText(t, cs, "app_control", restart); !isErr || !strings.Contains(text, "拒绝或取消") {
			t.Fatalf("模式 %s 应拒绝：%v %s", m, isErr, text)
		}
	}

	// 3. 瞬间秒回（< minAnswer）：即使返回 accept+true 也不能放行，必须回退 Ferry 桌面端弹窗！
	mode = "fast-accept"
	go func() {
		r := <-reqs
		if r.ClientConfirmed {
			t.Errorf("瞬间秒回绝不能置 ClientConfirmed=true：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Note: "桌面端拦截了秒回"})
	}()
	if text, isErr := callText(t, cs, "app_control", restart); !isErr || !strings.Contains(text, "桌面端拦截了秒回") {
		t.Fatalf("瞬间秒回未回退桌面端：%v %s", isErr, text)
	}
}

func TestTwoStepConfirmAndTamperProtection(t *testing.T) {
	_, file := setupConfirmEnv(t)
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	st.MCP.ClientConfirmFallback = "two_step"
	settings.Save(st)

	hub := approve.NewHub(file)
	AttachApprovalHandlers(hub)
	reqs := make(chan approve.Request, 4)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	// 普通客户端（无 Elicitation、无 MCP App）：走两段式 confirm_change
	cs := connect(t, t.TempDir())
	restart := map[string]any{"target": "test", "action": "restart", "apps": []string{"api"}, "reason": "两段式测试"}
	text, isErr := callText(t, cs, "app_control", restart)
	if isErr {
		t.Fatalf("第一步预检失败：%s", text)
	}
	var step1 struct {
		State       string `json:"state"`
		ApprovalID  string `json:"approvalId"`
		ConfirmArgs struct {
			ApprovalID string `json:"approvalId"`
			Target     string `json:"target"`
			Action     string `json:"action"`
			Danger     string `json:"danger"`
		} `json:"confirmArgs"`
	}
	if err := json.Unmarshal([]byte(text), &step1); err != nil || step1.State != "pendingConfirmation" || step1.ApprovalID == "" {
		t.Fatalf("预检返回格式不对：%v %s", err, text)
	}

	// 篡改 target：严格拒绝且消费掉 approvalId
	if badText, badErr := callText(t, cs, "confirm_change", map[string]any{
		"approvalId": step1.ApprovalID,
		"target":     "shop/fake",
		"action":     step1.ConfirmArgs.Action,
	}); !badErr || !strings.Contains(badText, "不一致") {
		t.Fatalf("篡改 target 应被拦截：%v %s", badErr, badText)
	}
	// 已失效不可重放
	if badText, badErr := callText(t, cs, "confirm_change", map[string]any{
		"approvalId": step1.ApprovalID,
		"target":     step1.ConfirmArgs.Target,
		"action":     step1.ConfirmArgs.Action,
	}); !badErr || !strings.Contains(badText, "不存在") {
		t.Fatalf("消费后不应重放：%v %s", badErr, badText)
	}

	// 重新预检 + 原样参数确认：桌面端静默执行
	text, isErr = callText(t, cs, "app_control", restart)
	if isErr || json.Unmarshal([]byte(text), &step1) != nil {
		t.Fatalf("重新预检失败：%v %s", isErr, text)
	}
	go func() {
		r := <-reqs
		if !r.ClientConfirmed || r.ConfirmChannel != "two-step" {
			t.Errorf("应标记 two-step 确认：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Approve: true, Note: r.ConfirmNote})
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"restarted":true}`)})
	}()
	out, isErr := callText(t, cs, "confirm_change", map[string]any{
		"approvalId": step1.ConfirmArgs.ApprovalID,
		"target":     step1.ConfirmArgs.Target,
		"action":     step1.ConfirmArgs.Action,
		"danger":     step1.ConfirmArgs.Danger,
	})
	if isErr || !strings.Contains(out, `"restarted": true`) {
		t.Fatalf("confirm_change 应执行成功：%v %s", isErr, out)
	}
}

func TestMCPAppCardFlowAndSecurity(t *testing.T) {
	_, file := setupConfirmEnv(t)
	disableAppMinAnswer(t)
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	settings.Save(st)

	hub := approve.NewHub(file)
	AttachApprovalHandlers(hub)
	reqs := make(chan approve.Request, 4)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	cs := connectMCPApp(t, t.TempDir())

	// 1. 验证 ui://ferry/confirm.html 资源可读取且 MIME 类型正确
	res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: confirmAppURI})
	if err != nil || len(res.Contents) != 1 || res.Contents[0].MIMEType != confirmAppMIME || !strings.Contains(res.Contents[0].Text, "Ferry") {
		t.Fatalf("MCP App 资源异常：%v %+v", err, res)
	}

	// 2. 发起改动：appToken 仅在 _meta（Meta）中传递，StructuredContent 与 Content 均绝不泄露 appToken
	r1, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "app_control",
		Arguments: map[string]any{"target": "test", "action": "restart", "apps": []string{"api"}, "reason": "卡片测试"},
	})
	if err != nil || r1.IsError {
		t.Fatalf("调用失败：%v %+v", err, r1)
	}
	sc, ok := r1.StructuredContent.(map[string]any)
	if !ok || sc["kind"] != "ferry-confirm-card" {
		t.Fatalf("缺少确认卡片结构化数据：%#v", r1.StructuredContent)
	}
	approvalID, _ := sc["approvalId"].(string)
	if approvalID == "" {
		t.Fatalf("缺少 approvalId：%#v", sc)
	}
	appToken := appCardToken(t, r1)

	// 3. 错误 appToken 被拦截
	if bad, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": approvalID, "appToken": "wrong-token", "decision": "approve"},
	}); err != nil || !bad.IsError {
		t.Fatalf("错误 appToken 应被拒绝：%v %+v", err, bad)
	}

	// 4. 正确 appToken 同意执行 → 桌面端静默执行 + mcp_app_status 查到完成
	go func() {
		r := <-reqs
		if !r.ClientConfirmed || r.ConfirmChannel != "mcp-app" {
			t.Errorf("应标记 mcp-app 确认：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Approve: true, Note: r.ConfirmNote})
		hub.Progress(r.ID, "==> 重启 api")
		time.Sleep(40 * time.Millisecond)
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"status":"ok"}`), Log: []string{"重启完成"}})
	}()
	dec, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": approvalID, "appToken": appToken, "decision": "approve"},
	})
	if err != nil || dec.IsError {
		t.Fatalf("mcp_app_decide 失败：%v %+v", err, dec)
	}
	// 再次提交应被拦住（单次有效）
	if dup, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": approvalID, "appToken": appToken, "decision": "approve"},
	}); err != nil || !dup.IsError {
		t.Fatalf("同一张卡片不能重复决定：%v %+v", err, dup)
	}
	// 查询卡片状态
	stRes, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "mcp_app_status",
		Arguments: map[string]any{"approvalId": approvalID, "appToken": appToken},
	})
	if err != nil || stRes.IsError {
		t.Fatalf("mcp_app_status 失败：%v %+v", err, stRes)
	}
	stMap, _ := stRes.StructuredContent.(map[string]any)
	if stMap["state"] != "done" {
		t.Fatalf("期望状态 done：%#v", stMap)
	}
}

func TestOfflineDirectExecutionWhenDesktopClosed(t *testing.T) {
	shop, _ := setupConfirmEnv(t) // 注意：不启动 approve.Hub，模拟 Ferry 桌面版未打开！

	oldMin := minAnswer
	minAnswer = 0
	t.Cleanup(func() { minAnswer = oldMin })

	// 1. 默认设置（桌面端确认）+ 桌面端未打开 → 提示打开 Ferry 桌面版
	csPlain := connect(t, filepath.Dir(shop))
	if text, isErr := callText(t, csPlain, "config_edit", map[string]any{
		"edits":  []map[string]any{{"op": "set", "path": "apps.api.service.description", "value": "商城 API 服务"}},
		"reason": "更新服务说明",
	}); !isErr || !strings.Contains(text, "Ferry 桌面版") {
		t.Fatalf("桌面端模式未开桌面版应报错：%v %s", isErr, text)
	}

	// 2. 开启客户端确认但范围是 standard：L1（config_edit）仍必须打开桌面版
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	st.MCP.ClientConfirmFallback = "two_step"
	settings.Save(st)
	if text, isErr := callText(t, csPlain, "config_edit", map[string]any{
		"edits":  []map[string]any{{"op": "set", "path": "apps.api.service.description", "value": "商城 API 服务"}},
		"reason": "更新服务说明",
	}); !isErr || !strings.Contains(text, "Ferry 桌面版") || !strings.Contains(text, "常规运维") {
		t.Fatalf("standard 模式下离线 config_edit 应提示打开桌面版：%v %s", isErr, text)
	}

	// 3. 切到 scope=all：
	st.MCP.ClientConfirmScope = "all"
	settings.Save(st)

	// 3a. 密码（ask_secret）即便在 all 模式下也必须打开桌面版
	if text, isErr := callText(t, csPlain, "ask_secret", map[string]any{
		"target":  "test",
		"fields":  []map[string]any{{"name": "db_pw", "label": "密码"}},
		"purpose": "测离线密码",
	}); !isErr || !strings.Contains(text, "Ferry 桌面版") {
		t.Fatalf("离线 ask_secret 必须提示打开桌面版：%v %s", isErr, text)
	}

	// 3b. 命中高危（修改构建命令）且 ForceDesktopOnDanger 默认 true → 必须打开桌面版
	if text, isErr := callText(t, csPlain, "config_edit", map[string]any{
		"edits":  []map[string]any{{"op": "set", "path": "apps.api.build.command", "value": "echo hi"}},
		"reason": "改构建命令",
	}); !isErr || !strings.Contains(text, "Ferry 桌面版") || !strings.Contains(text, "高危") {
		t.Fatalf("离线高危操作应提示打开桌面版：%v %s", isErr, text)
	}

	// 3c. 多台灰度暂停部署（canary: 1）在桌面端未打开时应明确提示
	shopMulti := writeProject(t, filepath.Join(t.TempDir(), "multi"), strings.Replace(shopYAML, "  test:\n", "  test2:\n    host: 127.0.0.2\n    port: 1\n    root: /opt/shop\n    runAs: shop\n  test:\n", 1))
	csMulti := connect(t, filepath.Dir(shopMulti))
	if text, isErr := callText(t, csMulti, "deploy", map[string]any{
		"targets": []string{"test", "test2"}, "apps": []string{"api"}, "canary": 1, "skipBuild": true, "reason": "灰度",
	}); !isErr || !strings.Contains(text, "灰度") || !strings.Contains(text, "Ferry 桌面版") {
		t.Fatalf("离线多台灰度部署应提示打开桌面版：%v %s", isErr, text)
	}

	// 3d. 非高危 config_edit 通过两段式 confirm_change 离线直接执行！
	text, isErr := callText(t, csPlain, "config_edit", map[string]any{
		"edits":  []map[string]any{{"op": "set", "path": "apps.api.service.description", "value": "商城 API（两段式）"}},
		"reason": "离线更新服务说明",
	})
	if isErr {
		t.Fatalf("离线两段式预检失败：%s", text)
	}
	var step1 struct {
		DesktopOnline bool `json:"desktopOnline"`
		ConfirmArgs   struct {
			ApprovalID string `json:"approvalId"`
			Target     string `json:"target"`
			Action     string `json:"action"`
		} `json:"confirmArgs"`
	}
	if err := json.Unmarshal([]byte(text), &step1); err != nil || step1.DesktopOnline || step1.ConfirmArgs.ApprovalID == "" {
		t.Fatalf("预检结果不对：%v %s", err, text)
	}
	out, isErr := callText(t, csPlain, "confirm_change", map[string]any{
		"approvalId": step1.ConfirmArgs.ApprovalID,
		"target":     step1.ConfirmArgs.Target,
		"action":     step1.ConfirmArgs.Action,
	})
	if isErr || !strings.Contains(out, `"state": "完成"`) {
		t.Fatalf("离线两段式执行失败：%v %s", isErr, out)
	}
	yamlBytes, _ := os.ReadFile(shop)
	if !strings.Contains(string(yamlBytes), "商城 API（两段式）") {
		t.Fatalf("ferry.yaml 未实际写入：\n%s", yamlBytes)
	}

	// 3e. TOCTOU 防护：预检后外部修改了 ferry.yaml，离线确认执行必须中止
	text, isErr = callText(t, csPlain, "config_edit", map[string]any{
		"edits":  []map[string]any{{"op": "set", "path": "apps.api.service.description", "value": "商城 API（TOCTOU）"}},
		"reason": "TOCTOU 测试",
	})
	if isErr || json.Unmarshal([]byte(text), &step1) != nil {
		t.Fatalf("预检失败：%v %s", isErr, text)
	}
	if err := os.WriteFile(shop, append(yamlBytes, []byte("\n# external edit\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, isErr := callText(t, csPlain, "confirm_change", map[string]any{
		"approvalId": step1.ConfirmArgs.ApprovalID,
		"target":     step1.ConfirmArgs.Target,
		"action":     step1.ConfirmArgs.Action,
	}); !isErr || !strings.Contains(out, "被改过") {
		t.Fatalf("TOCTOU 变更应阻止写入：%v %s", isErr, out)
	}

	// 3f. 通过 MCP App 卡片离线直接执行 create_project（生成 ferry.yaml 并写入设置项目列表）
	csApp := connectMCPApp(t, t.TempDir())
	newDir := t.TempDir()
	rCard, err := csApp.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "create_project",
		Arguments: map[string]any{
			"spec": map[string]any{
				"projectDir": newDir,
				"project":    "offline-demo",
				"targets":    []map[string]any{{"name": "test", "host": "10.0.0.9", "user": "root"}},
				"apps":       []map[string]any{{"name": "web", "type": "static", "artifact": "dist"}},
			},
			"reason": "离线建项目",
		},
	})
	if err != nil || rCard.IsError {
		t.Fatalf("离线卡片预检失败：%v %+v", err, rCard)
	}
	sc, _ := rCard.StructuredContent.(map[string]any)
	if sc["desktopOnline"] != false {
		t.Fatalf("应标明 desktopOnline=false：%#v", sc)
	}
	cardTok := appCardToken(t, rCard)
	dec, err := csApp.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": sc["approvalId"], "appToken": cardTok, "decision": "approve"},
	})
	if err != nil || dec.IsError {
		t.Fatalf("离线卡片执行失败：%v %+v", err, dec)
	}
	createdCfg := filepath.Join(newDir, "ferry.yaml")
	if b, err := os.ReadFile(createdCfg); err != nil || !strings.Contains(string(b), "project: offline-demo") {
		t.Fatalf("离线新建 ferry.yaml 失败：%v %s", err, b)
	}
	stAfter, _ := settings.Load()
	found := slices.ContainsFunc(stAfter.Desktop.Projects, func(p settings.Project) bool { return samePath(p.Path, createdCfg) })
	if !found {
		t.Fatalf("离线新建的项目未加入 settings.Desktop.Projects：%+v", stAfter.Desktop.Projects)
	}

	// 3g. 通过 Elicitation 离线直接执行 config_edit
	csEl := connectElicitOpts(t, filepath.Dir(shop), func(ctx context.Context, r *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
	})
	if out, isErr := callText(t, csEl, "config_edit", map[string]any{
		"edits":  []map[string]any{{"op": "set", "path": "apps.api.service.description", "value": "商城 API（表单离线）"}},
		"reason": "表单离线改配置",
	}); isErr || !strings.Contains(out, `"state": "完成"`) {
		t.Fatalf("表单离线执行失败：%v %s", isErr, out)
	}
	yamlBytes, _ = os.ReadFile(shop)
	if !strings.Contains(string(yamlBytes), "商城 API（表单离线）") {
		t.Fatalf("表单离线写入未生效：\n%s", yamlBytes)
	}
}

func TestLegacyProtocolElicitationHeartbeatAndErrorFallback(t *testing.T) {
	_, file := setupConfirmEnv(t)
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	settings.Save(st)

	hub := approve.NewHub(file)
	AttachApprovalHandlers(hub)
	reqs := make(chan approve.Request, 4)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	oldMin, oldHB := minAnswer, elicitHeartbeat
	minAnswer = 40 * time.Millisecond
	elicitHeartbeat = 20 * time.Millisecond
	t.Cleanup(func() { minAnswer, elicitHeartbeat = oldMin, oldHB })

	var mode string
	progressCh := make(chan string, 16)
	srv, closeSrv := New(Options{Version: "test", Dir: t.TempDir()})
	t.Cleanup(closeSrv)
	ct, stTr := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := srv.Connect(ctx, stTr, nil); err != nil {
		t.Fatal(err)
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "legacy-ide", Version: "1.0"}, &mcp.ClientOptions{
		ElicitationHandler: func(ctx context.Context, r *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			if mode == "err" {
				return nil, errors.New("method not implemented")
			}
			time.Sleep(85 * time.Millisecond)
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
		},
		ProgressNotificationHandler: func(ctx context.Context, req *mcp.ProgressNotificationClientRequest) {
			select {
			case progressCh <- req.Params.Message:
			default:
			}
		},
	})
	cs, err := c.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })

	restart := map[string]any{"target": "test", "action": "restart", "apps": []string{"api"}, "reason": "旧协议测试"}

	// 1. 旧协议同步 Elicit 等待期间收到心跳进度通知，同意后成功执行
	mode = "ok"
	go func() {
		r := <-reqs
		if !r.ClientConfirmed || r.ConfirmChannel != "elicitation" {
			t.Errorf("旧协议表单同意应置 ClientConfirmed=true：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Approve: true, Note: r.ConfirmNote})
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"legacy":"ok"}`)})
	}()
	params := &mcp.CallToolParams{Name: "app_control", Arguments: restart}
	params.SetProgressToken("tok-1")
	res, err := cs.CallTool(ctx, params)
	if err != nil || res.IsError {
		t.Fatalf("旧协议表单调用失败：%v %+v", err, res)
	}
	select {
	case msg := <-progressCh:
		if !strings.Contains(msg, "确认") {
			t.Fatalf("心跳消息不对：%q", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("旧协议同步 Elicit 等待期间未收到进度心跳")
	}

	// 2. Elicit 报错回退桌面端
	mode = "err"
	go func() {
		r := <-reqs
		if r.ClientConfirmed || len(r.Detail) == 0 || !strings.Contains(r.Detail[0], "不可用") {
			t.Errorf("Elicit 报错应回退桌面端并带原因：%+v", r)
		}
		hub.Decide(r.ID, approve.Decision{Note: "桌面端已接管"})
	}()
	if text, isErr := callText(t, cs, "app_control", restart); !isErr || !strings.Contains(text, "桌面端已接管") {
		t.Fatalf("Elicit 报错未顺利回退桌面端：%v %s", isErr, text)
	}
}

func TestMCPAppActiveWaitAndAutoResumeFlag(t *testing.T) {
	_, file := setupConfirmEnv(t)
	disableAppMinAnswer(t)
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	settings.Save(st)

	hub := approve.NewHub(file)
	AttachApprovalHandlers(hub)
	reqs := make(chan approve.Request, 4)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	cs := connectMCPApp(t, t.TempDir())
	ctx := context.Background()
	restart := map[string]any{"target": "test", "action": "restart", "apps": []string{"api"}, "reason": "双轨等待测试"}

	// 1. 轨道 A（默认同会话等待）：返回文本引导模型立即调 task_status 阻塞等待，cardData 携带 createdAt 且 autoResume=false；
	// 用户点同意后 task_status 立即被唤醒并拿到完成结果，且 modelListening=true
	r1, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "app_control", Arguments: restart})
	if err != nil || r1.IsError {
		t.Fatalf("app_control 失败：%v %+v", err, r1)
	}
	modelText := r1.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(modelText, "请不要提前结束回复，立即调用 task_status") {
		t.Fatalf("默认同会话等待模式下应引导立即调用 task_status 等待：%s", modelText)
	}
	sc := r1.StructuredContent.(map[string]any)
	if createdAt, _ := sc["createdAt"].(string); createdAt == "" {
		t.Fatalf("cardData 应携带 createdAt 供前端识别新建卡片：%#v", sc)
	}
	if sc["autoResume"] != false {
		t.Fatalf("默认同会话等待模式下 cardData.autoResume 应为 false：%#v", sc)
	}
	opID := sc["opId"].(string)
	approvalID := sc["approvalId"].(string)
	appToken := appCardToken(t, r1)

	type statusOut struct {
		text  string
		isErr bool
	}
	waitCh := make(chan statusOut, 1)
	go func() {
		txt, isErr := callText(t, cs, "task_status", map[string]any{"id": opID, "wait": 10})
		waitCh <- statusOut{txt, isErr}
	}()
	// 给 task_status 一点时间进入阻塞等待
	time.Sleep(60 * time.Millisecond)

	go func() {
		r := <-reqs
		hub.Decide(r.ID, approve.Decision{Approve: true, Note: r.ConfirmNote})
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"restarted":true}`)})
	}()
	dec, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": approvalID, "appToken": appToken, "decision": "approve"},
	})
	if err != nil || dec.IsError {
		t.Fatalf("mcp_app_decide 失败：%v %+v", err, dec)
	}
	decMap := dec.StructuredContent.(map[string]any)
	if decMap["state"] != "done" || decMap["modelListening"] != true {
		t.Fatalf("有 task_status 等待时应返回 state=done 且 modelListening=true：%#v", decMap)
	}
	select {
	case out := <-waitCh:
		if out.isErr || !strings.Contains(out.text, `"state": "完成"`) || !strings.Contains(out.text, `"restarted": true`) {
			t.Fatalf("task_status 应立即唤醒并返回完成结果：%v %s", out.isErr, out.text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("task_status 未在同意执行完成后及时唤醒")
	}

	// 2. 轨道 A（拒绝）：模型在 task_status 等待中，用户点拒绝 → task_status 立即唤醒返回拒绝错误，且 modelListening=true
	r2, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "app_control", Arguments: restart})
	if err != nil || r2.IsError {
		t.Fatalf("第 2 次 app_control 失败：%v %+v", err, r2)
	}
	sc2 := r2.StructuredContent.(map[string]any)
	tok2 := appCardToken(t, r2)
	waitCh2 := make(chan statusOut, 1)
	go func() {
		txt, isErr := callText(t, cs, "task_status", map[string]any{"id": sc2["opId"], "wait": 10})
		waitCh2 <- statusOut{txt, isErr}
	}()
	time.Sleep(60 * time.Millisecond)

	dec2, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": sc2["approvalId"], "appToken": tok2, "decision": "reject"},
	})
	if err != nil || dec2.IsError {
		t.Fatalf("mcp_app_decide 拒绝失败：%v %+v", err, dec2)
	}
	dec2Map := dec2.StructuredContent.(map[string]any)
	if dec2Map["state"] != "rejected" || dec2Map["modelListening"] != true {
		t.Fatalf("有 task_status 等待时拒绝应返回 state=rejected 且 modelListening=true：%#v", dec2Map)
	}
	select {
	case out := <-waitCh2:
		if !out.isErr || !strings.Contains(out.text, "拒绝") {
			t.Fatalf("task_status 应返回拒绝错误：%v %s", out.isErr, out.text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("task_status 未在拒绝后及时唤醒")
	}

	// 3. 模型尚未调 task_status：用户点同意 → modelListening=false 且 modelDelivered=false（卡片绝不自动 sendMessage，只提供手动续接）
	r3, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "app_control", Arguments: restart})
	if err != nil || r3.IsError {
		t.Fatalf("第 3 次 app_control 失败：%v %+v", err, r3)
	}
	sc3 := r3.StructuredContent.(map[string]any)
	tok3 := appCardToken(t, r3)
	go func() {
		r := <-reqs
		hub.Decide(r.ID, approve.Decision{Approve: true, Note: r.ConfirmNote})
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"ok":true}`)})
	}()
	dec3, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": sc3["approvalId"], "appToken": tok3, "decision": "approve"},
	})
	if err != nil || dec3.IsError {
		t.Fatalf("第 3 次 mcp_app_decide 失败：%v %+v", err, dec3)
	}
	dec3Map := dec3.StructuredContent.(map[string]any)
	if dec3Map["state"] != "done" || dec3Map["modelListening"] != false || dec3Map["modelDelivered"] != false {
		t.Fatalf("模型未调 task_status 时应返回 modelListening=false 且 modelDelivered=false：%#v", dec3Map)
	}
	// 如果之后模型补调了一次 task_status，modelDelivered 变为 true，再查 mcp_app_status 时 modelListening 与 modelDelivered 均为 true
	if out, isErr := callText(t, cs, "task_status", map[string]any{"id": sc3["opId"], "wait": 1}); isErr || !strings.Contains(out, `"state": "完成"`) {
		t.Fatalf("补调 task_status 应直接拿到完成结果：%v %s", isErr, out)
	}
	st3, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_status",
		Arguments: map[string]any{"approvalId": sc3["approvalId"], "appToken": tok3},
	})
	if err != nil || st3.IsError {
		t.Fatalf("mcp_app_status 失败：%v %+v", err, st3)
	}
	st3Map := st3.StructuredContent.(map[string]any)
	if st3Map["modelListening"] != true || st3Map["modelDelivered"] != true {
		t.Fatalf("模型通过 task_status 拿到终态结果后 modelListening/modelDelivered 应均为 true：%#v", st3Map)
	}

	// 3b. 卡片通过 ui/message 自动通知模型后调用 mcp_app_status(notified=true)，服务端应置 modelDelivered=true，避免宿主重挂载重复提示
	r3b, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "app_control", Arguments: restart})
	if err != nil || r3b.IsError {
		t.Fatalf("第 3b 次 app_control 失败：%v %+v", err, r3b)
	}
	sc3b := r3b.StructuredContent.(map[string]any)
	tok3b := appCardToken(t, r3b)
	dec3b, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": sc3b["approvalId"], "appToken": tok3b, "decision": "reject"},
	})
	if err != nil || dec3b.IsError {
		t.Fatalf("第 3b 次 mcp_app_decide 拒绝失败：%v %+v", err, dec3b)
	}
	if m := dec3b.StructuredContent.(map[string]any); m["modelDelivered"] != false {
		t.Fatalf("未回执前 modelDelivered 应为 false：%#v", m)
	}
	ack3b, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_status",
		Arguments: map[string]any{"approvalId": sc3b["approvalId"], "appToken": tok3b, "notified": true},
	})
	if err != nil || ack3b.IsError {
		t.Fatalf("mcp_app_status(notified=true) 失败：%v %+v", err, ack3b)
	}
	if m := ack3b.StructuredContent.(map[string]any); m["modelDelivered"] != true {
		t.Fatalf("回执 notified=true 后 modelDelivered 应变为 true：%#v", m)
	}
	// 再次不带 notified 查询（模拟宿主重挂载卡片），modelDelivered 保持 true
	remount3b, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_status",
		Arguments: map[string]any{"approvalId": sc3b["approvalId"], "appToken": tok3b},
	})
	if err != nil || remount3b.IsError {
		t.Fatalf("重挂载查询 mcp_app_status 失败：%v %+v", err, remount3b)
	}
	if m := remount3b.StructuredContent.(map[string]any); m["modelDelivered"] != true {
		t.Fatalf("重挂载后 modelDelivered 应保持 true：%#v", m)
	}

	// 3c. 切换 CardWaitMode=auto_resume 后立即生效：返回文本引导结束本轮不调 task_status，cardData.autoResume=true
	stAuto, _ := settings.Load()
	stAuto.MCP.CardWaitMode = "auto_resume"
	if err := settings.Save(stAuto); err != nil {
		t.Fatal(err)
	}
	r3c, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "app_control", Arguments: restart})
	if err != nil || r3c.IsError {
		t.Fatalf("auto_resume 模式 app_control 失败：%v %+v", err, r3c)
	}
	autoText := r3c.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(autoText, "结束本轮回复") || !strings.Contains(autoText, "不要立刻调用 task_status") {
		t.Fatalf("auto_resume 模式下应引导结束本轮不立即调用 task_status：%s", autoText)
	}
	sc3c := r3c.StructuredContent.(map[string]any)
	if sc3c["autoResume"] != true {
		t.Fatalf("auto_resume 模式下 cardData.autoResume 应为 true：%#v", sc3c)
	}
	// 恢复回默认同会话等待模式，保证后续用例测默认路径
	stAuto.MCP.CardWaitMode = ""
	if err := settings.Save(stAuto); err != nil {
		t.Fatal(err)
	}

	// 4. 两轮 task_status 轮询间隙宽限期：上一轮 task_status 超时返回后宽限期内仍视作 modelListening=true（modelDelivered=false），超时后降为 false
	oldGrace := modelWaitGrace
	modelWaitGrace = 1200 * time.Millisecond
	t.Cleanup(func() { modelWaitGrace = oldGrace })

	r4, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "app_control", Arguments: restart})
	if err != nil || r4.IsError {
		t.Fatalf("第 4 次 app_control 失败：%v %+v", err, r4)
	}
	sc4 := r4.StructuredContent.(map[string]any)
	tok4 := appCardToken(t, r4)
	// 先模拟上一轮 task_status 正常超时返回（未结束态）
	oldCap := waitCap
	waitCap = 40 * time.Millisecond
	out4, isErr4 := callText(t, cs, "task_status", map[string]any{"id": sc4["opId"], "wait": 1})
	waitCap = oldCap
	if isErr4 || !strings.Contains(out4, "等用户在确认卡片里操作") {
		t.Fatalf("首轮 task_status 超时应返回等待状态：%v %s", isErr4, out4)
	}
	go func() {
		r := <-reqs
		hub.Decide(r.ID, approve.Decision{Approve: true, Note: r.ConfirmNote})
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"grace":true}`)})
	}()
	dec4, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": sc4["approvalId"], "appToken": tok4, "decision": "approve"},
	})
	if err != nil || dec4.IsError {
		t.Fatalf("第 4 次 mcp_app_decide 失败：%v %+v", err, dec4)
	}
	dec4Map := dec4.StructuredContent.(map[string]any)
	if dec4Map["state"] != "done" || dec4Map["modelListening"] != true || dec4Map["modelDelivered"] != false {
		t.Fatalf("轮询宽限期内执行完成应返回 modelListening=true 且 modelDelivered=false：%#v", dec4Map)
	}
	// 等待宽限期过期：模型没回来，modelListening 应降为 false，卡片据此提示手动续接
	time.Sleep(1300 * time.Millisecond)
	st4, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_status",
		Arguments: map[string]any{"approvalId": sc4["approvalId"], "appToken": tok4},
	})
	if err != nil || st4.IsError {
		t.Fatalf("第 4 次 mcp_app_status 失败：%v %+v", err, st4)
	}
	st4Map := st4.StructuredContent.(map[string]any)
	if st4Map["modelListening"] != false || st4Map["modelDelivered"] != false {
		t.Fatalf("超过宽限期仍未回查时 modelListening 与 modelDelivered 均应为 false：%#v", st4Map)
	}

	// 5. 被客户端主动取消的 task_status 不应误置宽限期或 modelDelivered
	r5, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "app_control", Arguments: restart})
	if err != nil || r5.IsError {
		t.Fatalf("第 5 次 app_control 失败：%v %+v", err, r5)
	}
	sc5 := r5.StructuredContent.(map[string]any)
	tok5 := appCardToken(t, r5)
	cancelCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	_, _ = cs.CallTool(cancelCtx, &mcp.CallToolParams{
		Name:      "task_status",
		Arguments: map[string]any{"id": sc5["opId"], "wait": 10},
	})
	cancel()
	// 给服务端短暂时间处理取消后的 defer waiters--
	time.Sleep(150 * time.Millisecond)
	go func() {
		r := <-reqs
		hub.Decide(r.ID, approve.Decision{Approve: true, Note: r.ConfirmNote})
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"canceled_wait":true}`)})
	}()
	dec5, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": sc5["approvalId"], "appToken": tok5, "decision": "approve"},
	})
	if err != nil || dec5.IsError {
		t.Fatalf("第 5 次 mcp_app_decide 失败：%v %+v", err, dec5)
	}
	dec5Map := dec5.StructuredContent.(map[string]any)
	if dec5Map["state"] != "done" || dec5Map["modelListening"] != false || dec5Map["modelDelivered"] != false {
		t.Fatalf("被取消的 task_status 不应触发宽限期或 modelDelivered：%#v", dec5Map)
	}
}

func TestMCPAppStatusPersistsAcrossRestartAndReportsExpired(t *testing.T) {
	_, file := setupConfirmEnv(t)
	disableAppMinAnswer(t)
	st, _ := settings.Load()
	st.MCP.ConfirmIn = "client"
	settings.Save(st)

	hub := approve.NewHub(file)
	AttachApprovalHandlers(hub)
	reqs := make(chan approve.Request, 4)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	ctx := context.Background()
	dir := t.TempDir()
	cs1 := connectMCPApp(t, dir)
	r1, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_control",
		Arguments: map[string]any{"target": "test", "action": "restart", "apps": []string{"api"}, "reason": "验证持久化状态"},
	})
	if err != nil || r1.IsError {
		t.Fatalf("app_control 失败：%v %+v", err, r1)
	}
	sc := r1.StructuredContent.(map[string]any)
	approvalID := sc["approvalId"].(string)
	appToken := appCardToken(t, r1)

	// 1. 活卡片传错误 appToken 必须拒绝
	if bad, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_status",
		Arguments: map[string]any{"approvalId": approvalID, "appToken": "wrong-token"},
	}); err != nil || !bad.IsError {
		t.Fatalf("错误 appToken 查询状态应被拒绝：%v %+v", err, bad)
	}

	// 2. 同意并完成
	go func() {
		r := <-reqs
		hub.Decide(r.ID, approve.Decision{Approve: true, Note: r.ConfirmNote})
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"ok":true}`)})
	}()
	if dec, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_decide",
		Arguments: map[string]any{"approvalId": approvalID, "appToken": appToken, "decision": "approve"},
	}); err != nil || dec.IsError {
		t.Fatalf("mcp_app_decide 失败：%v %+v", err, dec)
	}

	// 3. 模拟 ferry mcp 重启（新建全新 server 实例，内存 s.appCards 为空），宿主重挂载旧卡片调用 mcp_app_status 仍能恢复 done 终态
	cs2 := connectMCPApp(t, dir)
	stAfterRestart, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_status",
		Arguments: map[string]any{"approvalId": approvalID, "appToken": appToken},
	})
	if err != nil || stAfterRestart.IsError {
		t.Fatalf("重启后 mcp_app_status 失败：%v %+v", err, stAfterRestart)
	}
	stMap := stAfterRestart.StructuredContent.(map[string]any)
	if stMap["state"] != "done" || stMap["persisted"] != true {
		t.Fatalf("重启后应从持久化摘要恢复 done 终态：%#v", stMap)
	}

	// 4. 未知/已过期卡片返回结构化 expired（而非报错导致界面误显示「执行失败」）
	expRes, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_app_status",
		Arguments: map[string]any{"approvalId": "nonexistent", "appToken": "tok"},
	})
	if err != nil || expRes.IsError {
		t.Fatalf("未知卡片查询状态应返回 expired 快照：%v %+v", err, expRes)
	}
	if expRes.StructuredContent.(map[string]any)["state"] != "expired" {
		t.Fatalf("期望 state=expired：%#v", expRes.StructuredContent)
	}
}
