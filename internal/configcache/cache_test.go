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

func TestB172ConcurrentWriteDoesNotPoisonSettingsCache(t *testing.T) {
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
	past1 := time.Now().Add(-20 * time.Second)
	_ = os.Chtimes(p, past1, past1)

	// 1. 模拟 settings.Load() 刚读完旧版内容后，并发写入新版（甚至带旧 mtime 让 freshMatch 易命中）
	past2 := time.Now().Add(-10 * time.Second)
	testAfterSettingsRead = func() {
		testAfterSettingsRead = nil
		_ = os.WriteFile(p, []byte(`{"build":{"verbose":false}}`), 0o644)
		_ = os.Chtimes(p, past2, past2)
	}
	t.Cleanup(func() { testAfterSettingsRead = nil })

	st1, err := LoadSettings()
	if err != nil || !st1.Build.Verbose {
		t.Fatalf("并发写前的本次读取应返回旧值：%+v %v", st1, err)
	}
	// 下一次读取不得命中被投毒的旧缓存，必须读到新值 verbose=false
	st2, err := LoadSettings()
	if err != nil || st2.Build.Verbose {
		t.Fatalf("并发写入后缓存被投毒，仍返回旧值：%+v %v", st2, err)
	}

	// 2. 模拟同字节同 mtime 覆盖并调用 Invalidate()，在途旧读结束后不得写回脏缓存
	Invalidate()
	if err := os.WriteFile(p, []byte(`{"build":{"verbose":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(p, past2, past2)
	testAfterSettingsRead = func() {
		testAfterSettingsRead = nil
		_ = os.WriteFile(p, []byte(`{"build":{"verbose":false}}`), 0o644)
		_ = os.Chtimes(p, past2, past2)
		Invalidate()
	}
	_, err = LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	st3, err := LoadSettings()
	if err != nil || st3.Build.Verbose {
		t.Fatalf("Invalidate 后在途旧读覆盖了缓存：%+v %v", st3, err)
	}
}

func TestB172ConcurrentWriteDoesNotPoisonConfigAndLocalCache(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	Invalidate()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ferry.yaml")
	mkYAML := func(host string) string {
		return "version: 1\nproject: demo\ntargets:\n  prod:\n    host: " + host + "\n    user: root\n    runAs: demo\n    root: /srv/demo\napps:\n  - name: api\n    type: binary\n    artifact:\n      path: ./api\n"
	}
	if err := os.WriteFile(cfgPath, []byte(mkYAML("10.0.0.1")), 0o644); err != nil {
		t.Fatal(err)
	}
	past1 := time.Now().Add(-20 * time.Second)
	past2 := time.Now().Add(-10 * time.Second)
	_ = os.Chtimes(cfgPath, past1, past1)

	// 1. 并发修改 ferry.yaml
	testAfterConfigRead = func() {
		testAfterConfigRead = nil
		_ = os.WriteFile(cfgPath, []byte(mkYAML("10.0.0.99")), 0o644)
		_ = os.Chtimes(cfgPath, past2, past2)
	}
	t.Cleanup(func() { testAfterConfigRead = nil; testAfterLocalRead = nil })

	f1, err := LoadConfig(cfgPath)
	if err != nil || f1.Targets["prod"].Host != "10.0.0.1" {
		t.Fatalf("首次读取应看到旧 host：%+v %v", f1, err)
	}
	f2, err := LoadConfig(cfgPath)
	if err != nil || f2.Targets["prod"].Host != "10.0.0.99" {
		t.Fatalf("ferry.yaml 并发写入后缓存被投毒：host=%q err=%v", f2.Targets["prod"].Host, err)
	}

	// 2. 并发修改 local.json
	lp := config.LocalFile(f2.Project, f2.Path)
	if err := os.MkdirAll(filepath.Dir(lp), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lp, []byte(`{"targets":{"prod":{"auth":"key"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(lp, past1, past1)
	Invalidate()

	testAfterLocalRead = func() {
		testAfterLocalRead = nil
		_ = os.WriteFile(lp, []byte(`{"targets":{"prod":{"auth":"password"}}}`), 0o600)
		_ = os.Chtimes(lp, past2, past2)
	}
	f3, err := LoadConfig(cfgPath)
	if err != nil || f3.Targets["prod"].Auth != "key" {
		t.Fatalf("首次读取应看到旧 local auth：auth=%q err=%v", f3.Targets["prod"].Auth, err)
	}
	f4, err := LoadConfig(cfgPath)
	if err != nil || f4.Targets["prod"].Auth != "password" {
		t.Fatalf("local.json 并发写入后缓存被投毒：auth=%q err=%v", f4.Targets["prod"].Auth, err)
	}
}
