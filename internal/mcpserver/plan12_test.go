package mcpserver

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/settings"
)

func TestPlan12ToolsAndValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	withTestKey(t)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	shop := writeProject(t, filepath.Join(t.TempDir(), "shop"), shopYAML)
	st := settings.Defaults()
	st.Desktop.Projects = []settings.Project{{Path: shop, Name: "商城"}}
	st.MCP.AllowChanges = true
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	toolMap := map[string]ToolInfo{}
	for _, info := range Tools("") {
		toolMap[info.Name] = info
	}
	for _, want := range []struct {
		name   string
		change bool
		group  string
	}{
		{"patch_file", true, "files"},
		{"software_config_get", false, "software"},
		{"software_config_edit", true, "software"},
	} {
		info, ok := toolMap[want.name]
		if !ok {
			t.Fatalf("Tools() 缺少 %s", want.name)
		}
		if info.Change != want.change || info.Group != want.group {
			t.Errorf("%s 属性不符: %+v", want.name, info)
		}
	}
	if actionNames["patch-file"] == "" || actionNames["sw-config-edit"] == "" {
		t.Fatalf("actionNames 缺少 patch-file 或 sw-config-edit")
	}

	cs := connect(t, filepath.Dir(shop))

	if text, isErr := callText(t, cs, "patch_file", map[string]any{
		"target": "test", "path": "relative.conf", "old_text": "a", "new_text": "b", "reason": "test",
	}); !isErr || !strings.Contains(text, "绝对路径") {
		t.Fatalf("相对路径应被拦截: %v %s", isErr, text)
	}
	if text, isErr := callText(t, cs, "patch_file", map[string]any{
		"target": "test", "path": "/opt/shop/apps/api/.ferry-secrets.env", "old_text": "a", "new_text": "b", "reason": "test",
	}); !isErr || !strings.Contains(text, "密钥") {
		t.Fatalf("密钥文件应被拦截: %v %s", isErr, text)
	}
	if text, isErr := callText(t, cs, "patch_file", map[string]any{
		"target": "test", "path": "/etc/nginx/nginx.conf", "old_text": "", "new_text": "b", "reason": "test",
	}); !isErr || !strings.Contains(text, "old_text") {
		t.Fatalf("空 old_text 应被拦截: %v %s", isErr, text)
	}
	if text, isErr := callText(t, cs, "software_config_edit", map[string]any{
		"target": "test", "id": "", "old_text": "a", "new_text": "b", "reason": "test",
	}); !isErr || !strings.Contains(text, "id") {
		t.Fatalf("空 id 应被拦截: %v %s", isErr, text)
	}
}
