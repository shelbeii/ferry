package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckRootBlocksFerryDirEscapeAndShellMetachars(t *testing.T) {
	bad := []string{
		"/usr/local/../etc",
		"/usr/local/ferry;id",
		"/opt/my app",
		"/opt/app\nid",
		"/opt/app\u00a0x",
		"/opt/app\u009bx",
		"/opt/app$(id)",
		"/opt/app'x",
		"/usr/local",
	}
	for _, p := range bad {
		if err := checkRoot(p); err == nil {
			t.Errorf("checkRoot(%q) 应当拒绝", p)
		}
	}
	good := []string{
		"/opt/ferry",
		"/usr/local/ferry",
		"/usr/share/ferry-agent",
		"/srv/my-app_01",
	}
	for _, p := range good {
		if err := checkRoot(p); err != nil {
			t.Errorf("checkRoot(%q) 应当允许：%v", p, err)
		}
	}
}

func TestTrailingSlashRootStillBlocksOverlappingFerryDir(t *testing.T) {
	for _, ferryDir := range []string{"/opt/shop", "/opt/shop/apps", "/opt/shop/apps/api"} {
		dir := t.TempDir()
		p := filepath.Join(dir, "ferry.yaml")
		src := "version: 1\nproject: shop\ntargets:\n  prod:\n    host: 10.0.0.1\n    runAs: app\n    root: /opt/shop/\n    ferryDir: " + ferryDir + "\napps:\n  - name: api\n    type: java\n    artifact: {path: a.jar}\n"
		if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "ferryDir") {
			t.Fatalf("root=/opt/shop/ 与 ferryDir=%s 重叠应被拒绝，实际：%v", ferryDir, err)
		}
	}
}

func TestAuditR4PlanLocalEditRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(target, []byte("top-secret-line-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "ferry.yaml")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("当前平台无创建符号链接权限：%v", err)
	}
	_, err := PlanLocalEdit(link, []Edit{{Op: "set", Path: "targets.prod.host", Value: json.RawMessage(`"10.0.0.1"`)}})
	if err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("PlanLocalEdit 必须拒绝符号链接配置文件，实际：%v", err)
	}
}

func TestAuditR5WriteAtomicIgnoresSiblingTmpSymlink(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ferry.yaml")
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(cfgPath, []byte("version: 1\nproject: shop\ntargets:\n  prod:\n    host: 10.0.0.1\n    runAs: app\napps:\n  - name: api\n    type: java\n    artifact: {path: a.jar}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmpLink := cfgPath + ".tmp"
	if err := os.Symlink(victim, tmpLink); err != nil {
		t.Skipf("当前平台无创建符号链接权限：%v", err)
	}
	plan, err := PlanEdit(cfgPath, []Edit{{Op: "set", Path: "targets.prod.host", Value: json.RawMessage(`"10.0.0.2"`)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Write(); err != nil {
		t.Fatalf("EditPlan.Write 不应失败：%v", err)
	}
	gotVictim, _ := os.ReadFile(victim)
	if string(gotVictim) != "untouched" {
		t.Fatalf("writeAtomic 不得跟随同目录 ferry.yaml.tmp 符号链接覆写外部文件：%q", string(gotVictim))
	}
	fi, err := os.Lstat(cfgPath)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("写入后 ferry.yaml 必须仍是普通文件：%v %v", fi, err)
	}
}
