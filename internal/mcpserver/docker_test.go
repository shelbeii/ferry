package mcpserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/approve"
	"github.com/captain/ferry/internal/settings"
)

const dockerProjectYAML = `version: 1
project: dockproj
targets:
  test:
    host: 127.0.0.1
    port: 1
    root: /opt/dockproj
    runAs: app
apps:
  - name: api
    type: docker
    docker:
      image: nginx:1.27
      transfer: registry
      pull: missing
      ports: ["127.0.0.1:8080:80"]
  - name: stack
    type: compose
    compose:
      file: compose.yaml
      project: dock-stack
`

func TestMCPDockerComposeSecurityAndFeatures(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	withTestKey(t)
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	file := filepath.Join(t.TempDir(), "approver.json")
	oldFile := approverFile
	approverFile = func() string { return file }
	t.Cleanup(func() { approverFile = oldFile })

	projDir := filepath.Join(t.TempDir(), "dockproj")
	os.MkdirAll(projDir, 0o755)
	os.WriteFile(filepath.Join(projDir, "compose.yaml"), []byte("services:\n  api:\n    image: nginx:1.27\n"), 0o644)
	cfgPath := writeProject(t, projDir, dockerProjectYAML)

	st := settings.Defaults()
	st.Desktop.Projects = []settings.Project{{Path: cfgPath, Name: "容器项目"}}
	st.MCP.AllowChanges = true
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	cs := connect(t, projDir)
	expectErr := func(tool string, args map[string]any, want string) {
		t.Helper()
		text, isErr := callText(t, cs, tool, args)
		if !isErr || !strings.Contains(text, want) {
			t.Fatalf("%s 应报错含 %q，实际 isErr=%v text=%s", tool, want, isErr, text)
		}
	}

	// 1. list_projects 正确返回 docker / compose 元信息
	text, isErr := callText(t, cs, "list_projects", nil)
	if isErr {
		t.Fatalf("list_projects 失败：%s", text)
	}
	var list []projectInfo
	if err := json.Unmarshal([]byte(text), &list); err != nil || len(list) != 1 || len(list[0].Apps) != 2 {
		t.Fatalf("list_projects 内容异常：%s", text)
	}
	if list[0].Apps[0].Container != "dockproj-api" || list[0].Apps[0].Image != "nginx:1.27" {
		t.Errorf("docker 应用字段异常：%+v", list[0].Apps[0])
	}
	if list[0].Apps[1].ComposeProject != "dock-stack" {
		t.Errorf("compose 应用字段异常：%+v", list[0].Apps[1])
	}

	// 2. files_preview / files_download / write_file 均拦截 .ferry-secrets.env 与 .ferry-compose-runtime.env
	for _, secretPath := range []string{
		"/opt/dockproj/apps/api/running/.ferry-secrets.env",
		"/opt/dockproj/apps/api/running/.ferry-secrets.env.tmp-1234",
		"/opt/dockproj/apps/stack/running/.ferry-compose-runtime.env",
		"/opt/dockproj/apps/stack/running/.ferry-compose-runtime.env.tmp-5678",
	} {
		expectErr("files_preview", map[string]any{"target": "test", "path": secretPath}, "密钥文件")
		expectErr("files_download", map[string]any{"target": "test", "paths": []string{secretPath}}, "密钥文件")
		expectErr("write_file", map[string]any{"target": "test", "path": secretPath, "content": "X=1", "reason": "test"}, "密钥")
	}
	// 2b. files_preview / files_download 同样拦截系统敏感凭据与私钥
	for _, tc := range []struct{ path, want string }{
		{"/etc/shadow", "系统密码"},
		{"/root/.ssh/id_rsa", "SSH"},
		{"/etc/ferry/ferry-backup.env", "备份密钥文件"},
	} {
		expectErr("files_preview", map[string]any{"target": "test", "path": tc.path}, tc.want)
		expectErr("files_download", map[string]any{"target": "test", "paths": []string{tc.path}}, tc.want)
	}

	// 3. app_logs 参数校验：service 不能与 source=file 同用
	expectErr("app_logs", map[string]any{"target": "test", "app": "stack", "source": "file", "service": "api"}, "source 必须是 journal")

	// 4. run_command 固定诊断放行 docker system df 与 docker stats --no-stream，拒绝 docker inspect / prune
	expectErr("run_command", map[string]any{"target": "test", "command": "docker system df"}, "127.0.0.1")
	expectErr("run_command", map[string]any{"target": "test", "command": "docker stats --no-stream"}, "127.0.0.1")
	expectErr("run_command", map[string]any{"target": "test", "command": "docker inspect dockproj-api"}, "没有执行")
	expectErr("run_command", map[string]any{"target": "test", "command": "docker system prune -f"}, "没有执行")

	// 5. config_check 试改 Docker/Compose 高危字段必须返回 danger；普通字段不误报 danger
	for _, tc := range []struct {
		path    string
		value   any
		wantDng bool
	}{
		{"apps.api.docker.run", []string{"--privileged"}, true},
		{"apps.api.docker.entrypoint", []string{"/bin/sh"}, true},
		{"apps.api.docker.ports", []string{"0.0.0.0:8080:80"}, true},
		{"apps.api.docker.volumes", []string{"/:/host"}, true},
		{"apps.api.docker.command", []string{"sh", "-c", "id"}, true},
		{"apps.api.docker.user", "0:0", true},
		{"apps.api.docker.network", "host", true},
		{"apps.stack.compose.file", []string{"compose.yaml"}, true},
		{"apps.api.docker.image", "nginx:1.28", false},
		{"apps.api.docker.pull", "always", false},
	} {
		out, isErr := callText(t, cs, "config_check", map[string]any{
			"edits": []map[string]any{{"op": "set", "path": tc.path, "value": tc.value}},
		})
		if isErr {
			t.Fatalf("config_check(%s) 失败：%s", tc.path, out)
		}
		var res map[string]any
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("解析失败：%v %s", err, out)
		}
		danger, _ := res["danger"].(string)
		if tc.wantDng && danger == "" {
			t.Errorf("修改高危字段 %s 必须返回 danger，实际：%s", tc.path, out)
		}
		if !tc.wantDng && danger != "" {
			t.Errorf("修改普通字段 %s 不应误报 danger，实际：%q", tc.path, danger)
		}
	}

	// 6. create_project 完整生成带新增可选字段的 Docker + Compose 配置并校验通过
	newDir := t.TempDir()
	os.WriteFile(filepath.Join(newDir, "compose.yaml"), []byte("services:\n  api:\n    image: nginx:1.27\n  migrate:\n    image: alpine:3.22\n"), 0o644)
	hub := approve.NewHub(file)
	hub.Prepare = PrepareRequest
	reqs := make(chan approve.Request, 2)
	unsub, err := hub.Subscribe(func(kind string, v any) {
		if kind == "request" {
			reqs <- v.(approve.Request)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	spec := map[string]any{
		"projectDir": newDir,
		"project":    "newdock",
		"targets":    []map[string]any{{"name": "test", "host": "10.0.0.9", "user": "root", "root": "/opt/newdock"}},
		"apps": []map[string]any{
			{
				"name":           "web",
				"type":           "docker",
				"dockerImage":    "nginx:1.27",
				"dockerTransfer": "registry",
				"dockerPull":     "missing",
				"dockerPorts":    []string{"127.0.0.1:8080:80"},
				"dockerCommand":  []string{"nginx", "-g", "daemon off;"},
				"dockerUser":     "1000:1000",
			},
			{
				"name":                   "stack",
				"type":                   "compose",
				"composeFiles":           []string{"compose.yaml"},
				"composeProject":         "newdock-stack",
				"composePull":            "missing",
				"composeProfiles":        []string{"prod"},
				"composeOneShotServices": []string{"migrate"},
				"composeSecretsServices": []string{"api"},
			},
		},
	}
	go func() {
		r := <-reqs
		for _, want := range []string{
			"pull: missing",
			"user: 1000:1000",
			"daemon off;",
			"profiles:",
			"oneShotServices:",
			"secretsServices:",
		} {
			if !strings.Contains(r.Content, want) {
				t.Errorf("create_project 生成的 ferry.yaml 缺少 %q：\n%s", want, r.Content)
			}
		}
		hub.Decide(r.ID, approve.Decision{Approve: true})
		time.Sleep(30 * time.Millisecond)
		hub.Done(r.ID, approve.Outcome{OK: true, Data: json.RawMessage(`{"path":"x"}`)})
	}()
	if out, isErr := callText(t, cs, "create_project", map[string]any{"spec": spec, "reason": "新建容器项目"}); isErr || !strings.Contains(out, "新建项目 newdock") {
		t.Fatalf("create_project 失败：%v %s", isErr, out)
	}
}
