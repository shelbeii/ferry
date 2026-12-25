package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/engine"
)

func extractJSONResultData(t *testing.T, raw string, dst any) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		var evt struct {
			Kind string          `json:"kind"`
			OK   bool            `json:"ok"`
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal([]byte(lines[i]), &evt) == nil && evt.Kind == "result" {
			if !evt.OK {
				t.Fatalf("命令未成功：%s", lines[i])
			}
			if dst != nil {
				if err := json.Unmarshal(evt.Data, dst); err != nil {
					t.Fatalf("解析 data 失败：%v（%s）", err, string(evt.Data))
				}
			}
			return
		}
	}
	t.Fatalf("未找到 result JSON 行：%s", raw)
}

func TestForwardSavedCLIAndLifecycleHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	defer appdir.Reset()

	// 1. 保存一个独立连接，并为其保存隧道规则（经 FERRY_TUNNEL_REQ）
	out, code := runCLI(t, map[string]string{
		"FERRY_CONNECTION_VALUE": `{"title":"开发机","host":"10.0.0.8","port":22,"user":"dev"}`,
	}, "connection", "save", "--json")
	if code != 0 {
		t.Fatalf("保存连接失败：%d %s", code, out)
	}

	reqJSON, _ := json.Marshal(map[string]any{
		"name":      "开发库 MySQL",
		"config":    connectionsPath(),
		"target":    "dev-10.0.0.8",
		"kind":      "local",
		"host":      "127.0.0.1",
		"port":      3306,
		"localPort": 13306,
		"autoStart": true,
	})
	out, code = runCLI(t, map[string]string{"FERRY_TUNNEL_REQ": string(reqJSON)}, "forward", "saved", "save", "--json")
	if code != 0 {
		t.Fatalf("保存隧道规则失败：%d %s", code, out)
	}
	var saved engine.SavedTunnel
	extractJSONResultData(t, out, &saved)
	if saved.ID == "" || saved.Name != "开发库 MySQL" || !saved.AutoStart || saved.LocalPort != 13306 {
		t.Fatalf("返回规则不符合预期：%+v", saved)
	}

	// 2. 用命令行参数方式再保存一条项目配置规则
	projDir := filepath.Join(home, "myproj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	projCfg := filepath.Join(projDir, "ferry.yaml")
	yamlContent := "version: 1\nproject: demo\ntargets:\n  prod:\n    host: 10.0.0.9\n    user: root\napps:\n  - name: web\n    type: static\n    artifact:\n      path: " + filepath.ToSlash(filepath.Join(projDir, "dist")) + "\n    static:\n      siteDir: /var/www/demo\n"
	if err := os.WriteFile(projCfg, []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code = runCLI(t, nil, "forward", "saved", "save",
		"-c", projCfg, "--target", "prod", "--name", "线上 Redis",
		"--kind", "local", "--port", "6379", "--local-port", "16379", "--json")
	if code != 0 {
		t.Fatalf("命令行保存规则失败：%d %s", code, out)
	}
	var projSaved engine.SavedTunnel
	extractJSONResultData(t, out, &projSaved)

	// 3. 列出全部规则
	out, code = runCLI(t, nil, "forward", "saved", "list", "--json")
	if code != 0 {
		t.Fatalf("列出规则失败：%d %s", code, out)
	}
	var list []engine.SavedTunnel
	extractJSONResultData(t, out, &list)
	if len(list) != 2 {
		t.Fatalf("期望 2 条规则，实际 %d", len(list))
	}

	// 4. move-config 应自动迁移指向 projCfg 的隧道规则
	movedDir := filepath.Join(home, "moved-proj")
	if err := os.MkdirAll(movedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	movedCfg := filepath.Join(movedDir, "ferry.yaml")
	out, code = runCLI(t, nil, "move-config", movedCfg, "-c", projCfg, "--json")
	if code != 0 {
		t.Fatalf("move-config 失败：%d %s", code, out)
	}
	var moved MovedConfig
	extractJSONResultData(t, out, &moved)
	if moved.Tunnels != 1 {
		t.Fatalf("move-config 应迁移 1 条隧道规则，实际 %+v", moved)
	}
	projList, err := engine.ListSavedTunnels(movedCfg, "prod")
	if err != nil || len(projList) != 1 || projList[0].ID != projSaved.ID {
		t.Fatalf("迁移后未能按新路径查到规则：%+v %v", projList, err)
	}

	// 5. connection remove 应联动清理该独立连接的已保存隧道，不影响项目规则
	out, code = runCLI(t, nil, "connection", "remove", "dev-10.0.0.8", "--json")
	if code != 0 {
		t.Fatalf("删除连接失败：%d %s", code, out)
	}
	afterConnDel, err := engine.ListSavedTunnels("", "")
	if err != nil || len(afterConnDel) != 1 || afterConnDel[0].ID != projSaved.ID {
		t.Fatalf("删除独立连接后应仅保留项目规则：%+v %v", afterConnDel, err)
	}

	// 6. 删除规则 + 不存在的 forward up 报错清晰
	out, code = runCLI(t, nil, "forward", "saved", "remove", projSaved.ID, "--json")
	if code != 0 {
		t.Fatalf("删除隧道规则失败：%d %s", code, out)
	}
	out, code = runCLI(t, nil, "forward", "up", "not-exist-rule", "--json")
	if code == 0 || !strings.Contains(out, "没有找到已保存的隧道规则") {
		t.Fatalf("缺失规则应明确报错：%d %s", code, out)
	}
}
