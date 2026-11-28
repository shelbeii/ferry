package configcache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
)

func TestLoadSettingsCacheHitAndInvalidateOnChange(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	Invalidate()

	p := appdir.SettingsFile()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(`{"build":{"verbose":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-10 * time.Second)
	_ = os.Chtimes(p, past, past)

	st1, err := LoadSettings()
	if err != nil || !st1.Build.Verbose {
		t.Fatalf("首次读取设置失败：%+v %v", st1, err)
	}
	st2, err := LoadSettings()
	if err != nil || !st2.Build.Verbose {
		t.Fatalf("缓存命中读取失败：%+v %v", st2, err)
	}

	// 修改文件（即便在 racyStatAge 内）必须读到新内容
	if err := os.WriteFile(p, []byte(`{"build":{"verbose":false}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	st3, err := LoadSettings()
	if err != nil || st3.Build.Verbose {
		t.Fatalf("修改后应立即读到最新设置：%+v %v", st3, err)
	}
}

func TestLoadConfigCacheHitAndLocalInvalidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	Invalidate()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ferry.yaml")
	yaml1 := `version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: demo
    root: /srv/demo
apps:
  - name: api
    type: binary
    artifact:
      path: ./api
`
	if err := os.WriteFile(cfgPath, []byte(yaml1), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-10 * time.Second)
	_ = os.Chtimes(cfgPath, past, past)

	f1, err := LoadConfig(cfgPath)
	if err != nil || f1.Project != "demo" {
		t.Fatalf("首次加载配置失败：%v %v", f1, err)
	}
	// 第二次应直接命中缓存返回同一个指针
	f2, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if f1 != f2 {
		t.Fatalf("未变更的 ferry.yaml 应命中缓存复用已解析对象")
	}

	// 写入 local 本机设置文件后，缓存必须立即失效并重新加载
	lp := config.LocalFile(f1.Project, f1.Path)
	if err := os.MkdirAll(filepath.Dir(lp), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lp, []byte(`{"targets":{"prod":{"auth":"password"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	f3, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if f3 == f1 || f3.Targets["prod"].Auth != "password" {
		t.Fatalf("本机设置变更后应失效缓存并重新合并：samePtr=%v auth=%q", f3 == f1, f3.Targets["prod"].Auth)
	}
}
