package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/approve"
	"github.com/captain/ferry/internal/dbx"
	"github.com/captain/ferry/internal/settings"
)

func TestBatch4MCPFindRejectsArbitraryFilesAndURIEncodedPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	secretFile := filepath.Join(t.TempDir(), "approver.json")
	if err := os.WriteFile(secretFile, []byte(`{"token":"super-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ := newServer(Options{Version: "test", Dir: t.TempDir()})
	defer s.pool.Close()

	// P0-13: s.find / s.configProject 不得通过 os.Stat 兜底读取任意未登记本地文件
	if _, err := s.configProject(secretFile); err == nil {
		t.Fatalf("未登记的任意本地文件 %s 必须被 configProject 拒绝", secretFile)
	}
	// URL 编码斜杠、反斜杠与 .. 穿越必须被 parseProjectConfigURI 拒绝
	for _, bad := range []string{
		"ferry://projects/%2Fetc%2Fpasswd/config",
		"ferry://projects/..%5Capprover.json/config",
		"ferry://projects/foo..bar/config",
		"ferry://projects/./config",
	} {
		if _, ok := parseProjectConfigURI(bad); ok {
			t.Errorf("parseProjectConfigURI 应拒绝 %q", bad)
		}
	}
}

func TestBatch4ExecuteRequestChecksDBCheckAndToolGroupsAndLineWriter(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	st := settings.Defaults()
	st.MCP.AllowChanges = true
	st.MCP.DisabledToolGroups = []string{"config"}
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}

	// P2-37: 关闭 config 工具组后，ExecuteRequest 与 VerifyClientCommit 必须拒绝 config-edit
	if _, err := ExecuteRequest(context.Background(), approve.Request{Action: "config-edit", Config: filepath.Join(home, "ferry.yaml")}, ExecOptions{DesktopOnline: true}); err == nil || !strings.Contains(err.Error(), "关闭") {
		t.Fatalf("禁用 config 组后 ExecuteRequest 应拒绝 config-edit：%v", err)
	}
	if err := VerifyClientCommit(&approve.Request{Action: "config-edit"}, approve.ConfirmEvidence{Channel: "mcp-app"}); err == nil {
		t.Fatal("禁用 config 组后 VerifyClientCommit 应拒绝")
	}

	// P0-14: db-exec 缺少 DBCheck 必须拒绝
	cn, err := dbx.Save(dbx.Conn{Kind: dbx.SQLite, Name: "s1", File: filepath.Join(home, "s1.db"), AI: true, AIWrite: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ExecuteRequest(context.Background(), approve.Request{
		Action: "db-exec", DB: cn.ID, DBKind: dbx.SQLite, Stmts: []string{"SELECT 1"},
	}, ExecOptions{DesktopOnline: true}); err == nil {
		t.Fatal("缺少 DBCheck 的 db-exec 必须被 ExecuteRequest 拒绝")
	}

	// P2-42: lineWriter 遇到 >64KiB 超长单行不得停摆，后续正常行仍要输出
	var got []string
	lw := &lineWriter{onLine: func(l string) { got = append(got, l) }}
	_, _ = lw.Write([]byte(strings.Repeat("A", 80<<10) + "\nnext-line\n"))
	if len(got) < 2 || got[len(got)-1] != "next-line" {
		t.Fatalf("lineWriter 遇超长行后丢失后续输出：%v", got)
	}

	// P3-18: changeTools 覆盖 patch_file 与 software_config_edit
	if !changeTools["patch_file"] || !changeTools["software_config_edit"] {
		t.Fatal("changeTools 缺少 patch_file 或 software_config_edit")
	}
}
