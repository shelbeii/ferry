package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// =============================================================================
// Review P2 #5: AddBackup 对 1-based 零缩进块序列（seq.Column == 1 且条目内容带额外空格/折行缩进）
//               必须生成 0 空格缩进，不得回退到 seq.Content[0].Column - 3 导致 YAML 解析失败。
// =============================================================================

func TestP2AddBackupZeroIndentedSequenceWithExtraSpacing(t *testing.T) {
	head := "version: 1\nproject: p\ntargets:\n  a:\n    host: 1.2.3.4\n    runAs: demo\n"
	apps := "apps:\n  - {name: Sys, type: java, artifact: {path: sys.jar}}\n"
	b := SoftwareBackup{
		Name: "mysql", Kind: "mysql", Database: "*", User: "root", Port: 3306,
		Bin: "/opt/ferry-software/mysql/mysql/bin", EnvFile: "/opt/ferry-software/mysql/ferry-backup.env",
		Target: "a", Comment: "Ferry 装的 MySQL",
	}

	cases := []struct {
		name           string
		backupsSection string
		wantPrefix     string
	}{
		{
			name:           "零缩进破折号后多个空格(-   name)",
			backupsSection: "backups:\n-   name: db1\n    paths: [/opt/p/data]\n",
			wantPrefix:     "- name: mysql",
		},
		{
			name:           "零缩进破折号换行深缩进(-\\n    name)",
			backupsSection: "backups:\n-\n    name: db1\n    paths: [/opt/p/data]\n",
			wantPrefix:     "- name: mysql",
		},
		{
			name:           "零缩进破折号后五个空格(-     name)",
			backupsSection: "backups:\n-     name: db1\n      paths: [/opt/p/data]\n",
			wantPrefix:     "- name: mysql",
		},
		{
			name:           "零缩进标准单空格(- name)",
			backupsSection: "backups:\n- name: db1\n  paths: [/opt/p/data]\n",
			wantPrefix:     "- name: mysql",
		},
		{
			name:           "两空格缩进破折号后额外空格(  -   name)",
			backupsSection: "backups:\n  -   name: db1\n      paths: [/opt/p/data]\n",
			wantPrefix:     "  - name: mysql",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "ferry.yaml")
			if err := os.WriteFile(p, []byte(head+tc.backupsSection+apps), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := AddBackup(p, b); err != nil {
				t.Fatalf("AddBackup 失败：%v", err)
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			f, err := Load(p)
			if err != nil {
				t.Fatalf("Load 校验失败：%v\n%s", err, raw)
			}
			if len(f.Backups) != 2 {
				t.Fatalf("期望 2 个备份项，实际 %d：\n%s", len(f.Backups), raw)
			}
			found := false
			for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
				if strings.HasPrefix(line, tc.wantPrefix) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("新增备份项缩进不符，期望前缀 %q：\n%s", tc.wantPrefix, raw)
			}
		})
	}
}
