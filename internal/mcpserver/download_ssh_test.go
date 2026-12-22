package mcpserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/settings"
)

func TestOpenSSHDownloadMappings(t *testing.T) {
	dir := os.Getenv("FERRY_TEST_FORWARD_SSH_DIR")
	if dir == "" {
		t.Skip("需要 test/e2e/forward-ssh.sh 的隔离容器")
	}
	t.Setenv("FERRY_HOME", t.TempDir())
	t.Setenv("FERRY_SSH_KEY", "")
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	st := settings.Defaults()
	st.Desktop.Projects = []settings.Project{{Path: filepath.Join(dir, "ferry.yaml"), Name: "transfer"}}
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, dir)
	paths := []string{filepath.Join(dir, "one/a.txt"), filepath.Join(dir, "two/a.txt")}
	for _, keep := range []bool{false, true} {
		out, failed := callText(t, cs, "files_download", map[string]any{"target": "box", "paths": paths, "keepPaths": keep})
		var result struct {
			Dir      string
			Paths    []string
			Mappings []struct{ Remote, Local string }
		}
		if failed || json.Unmarshal([]byte(out), &result) != nil || len(result.Paths) != 2 || len(result.Mappings) != 2 {
			t.Fatal(out)
		}
		want := filepath.Join(result.Dir, "a (2).txt")
		if keep {
			want = filepath.Join(result.Dir, paths[1])
		}
		if result.Mappings[1].Remote != paths[1] || result.Mappings[1].Local != want {
			t.Fatal(out)
		}
		if data, err := os.ReadFile(want); err != nil || string(data) != "second\n" {
			t.Fatal(err, string(data))
		}
	}
	// 1. 指向目录的软链：MCP 明确按目录拒绝（仅桌面版/CLI 下载目录）
	aliasPath := filepath.Join(dir, "alias")
	if _, err := os.Lstat(aliasPath); err == nil {
		if out, failed := callText(t, cs, "files_download", map[string]any{"target": "box", "paths": []string{aliasPath}}); !failed || !strings.Contains(out, "是目录") {
			t.Fatalf("MCP 软链目录应明确按目录拒绝：failed=%v out=%s", failed, out)
		}
	}
	// 2. 指向普通文件的软链：MCP 正常下载内容
	aliasFile := filepath.Join(dir, "alias_file")
	if _, err := os.Lstat(aliasFile); err == nil {
		out, failed := callText(t, cs, "files_download", map[string]any{"target": "box", "paths": []string{aliasFile}})
		var result struct {
			Dir   string
			Paths []string
		}
		if failed || json.Unmarshal([]byte(out), &result) != nil || len(result.Paths) != 1 {
			t.Fatalf("MCP 软链文件下载失败：%s", out)
		}
		if data, err := os.ReadFile(filepath.Join(result.Dir, "alias_file")); err != nil || string(data) != "first\n" {
			t.Fatalf("MCP 软链文件内容异常：%v %q", err, string(data))
		}
	}
	// 3. 失效软链：明确失败
	brokenPath := filepath.Join(dir, "broken")
	if _, err := os.Lstat(brokenPath); err == nil {
		if out, failed := callText(t, cs, "files_download", map[string]any{"target": "box", "paths": []string{brokenPath}}); !failed {
			t.Fatalf("MCP 失效软链下载应失败：%s", out)
		}
	}
}
