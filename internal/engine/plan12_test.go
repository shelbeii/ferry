package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/dbx"
)

func TestApplyFilePatch(t *testing.T) {
	orig := "worker_processes 1;\nworker_connections 1024;\nworker_connections 1024;\n"

	next, n, err := ApplyFilePatch(orig, "worker_processes 1;", "worker_processes auto;", false)
	if err != nil || n != 1 || !strings.Contains(next, "worker_processes auto;") {
		t.Fatalf("唯一匹配替换失败: n=%d err=%v next=%q", n, err, next)
	}
	if _, n, err := ApplyFilePatch(orig, "worker_connections 1024;", "worker_connections 4096;", false); err == nil || n != 2 {
		t.Fatalf("多处匹配应被拦截: n=%d err=%v", n, err)
	}
	next, n, err = ApplyFilePatch(orig, "worker_connections 1024;", "worker_connections 4096;", true)
	if err != nil || n != 2 || strings.Contains(next, "1024") || strings.Count(next, "4096") != 2 {
		t.Fatalf("replaceAll 失败: n=%d err=%v next=%q", n, err, next)
	}
	if _, _, err := ApplyFilePatch(orig, "nonexistent", "x", false); err == nil {
		t.Fatal("未找到匹配应报错")
	}
	if _, _, err := ApplyFilePatch(orig, "", "x", false); err == nil {
		t.Fatal("空 old_text 应报错")
	}
	if _, _, err := ApplyFilePatch(orig, "worker_processes 1;", "worker_processes 1;", false); err == nil {
		t.Fatal("无变化应报错")
	}
}

func TestAIPlainToolsAndLogsSchema(t *testing.T) {
	e := &Engine{}
	roPlain := map[string]bool{}
	for _, tool := range e.aiTools(nil, &config.Target{Name: "box", Plain: true, User: "root"}, AIReadOnly, "c1") {
		roPlain[tool.Name] = true
	}
	for _, want := range []string{"run_command", "server_info", "server_ports", "server_software", "software_logs", "software_config_get", "files_list", "files_preview", "audit_log", "ssh_sessions", "server_check", "port_check"} {
		if !roPlain[want] {
			t.Errorf("独立连接只读模式缺少 %s", want)
		}
	}
	for _, forbid := range []string{"write_file", "patch_file", "software_config_edit", "software_install", "app_status", "app_logs", "deploy", "rollback", "config_get", "backup_status"} {
		if roPlain[forbid] {
			t.Errorf("独立连接只读模式不应包含 %s", forbid)
		}
	}

	var logsSchema map[string]any
	for _, tool := range e.aiTools(nil, &config.Target{Name: "prod", User: "root"}, AIReadOnly, "c2") {
		if tool.Name == "app_logs" {
			logsSchema = tool.Schema
		}
	}
	if logsSchema == nil {
		t.Fatal("未找到 app_logs 工具")
	}
	props, _ := logsSchema["properties"].(map[string]any)
	if props["service"] == nil || props["case_sensitive"] == nil {
		t.Fatalf("app_logs 应包含 service 与 case_sensitive 参数: %+v", props)
	}
	if !aiDetailedTool("software_config_get") {
		t.Error("software_config_get 应受 shareData 明细共享控制")
	}
}

func TestAIDBOnTargetWithDirect(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "ferry.yaml")
	f := &config.File{Path: cfgPath}

	viaConn := &dbx.Conn{
		ID: "via-mysql", Name: "内网 MySQL", Kind: dbx.MySQL, Host: "127.0.0.1", Port: 3306,
		Via: &dbx.Via{Config: cfgPath, Target: "prod"}, AI: true,
	}
	directConn := &dbx.Conn{
		ID: "rds-mysql", Name: "云 RDS", Kind: dbx.MySQL, Host: "rds.example.com", Port: 3306, AI: true,
	}
	otherVia := &dbx.Conn{
		ID: "other-mysql", Name: "别的服务器 MySQL", Kind: dbx.MySQL, Host: "127.0.0.1", Port: 3306,
		Via: &dbx.Via{Config: cfgPath, Target: "staging"}, AI: true,
	}

	if !AIDBOnTargetWithDirect(viaConn, f, "prod", false) {
		t.Fatal("当前服务器经隧道连接应匹配")
	}
	if AIDBOnTargetWithDirect(directConn, f, "prod", false) {
		t.Fatal("includeDirect=false 时不应匹配直连远程数据库")
	}
	if !AIDBOnTargetWithDirect(directConn, f, "prod", true) {
		t.Fatal("includeDirect=true 时应匹配直连远程数据库")
	}
	if AIDBOnTargetWithDirect(otherVia, f, "prod", true) {
		t.Fatal("其他服务器的隧道库不应匹配")
	}
}
