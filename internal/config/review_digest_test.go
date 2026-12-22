package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReviewDigestDetectsSensitiveConfigChanges(t *testing.T) {
	dir := t.TempDir()
	baseYAML := `
version: 1
project: shop
git:
  requireClean: false
builds:
  api:
    workdir: .
    command: go build ./cmd/api
rollout:
  batch: 1
  drain:
    before: "echo drain-out"
    after: "echo drain-in"
targets:
  prod:
    host: 10.0.0.1
    root: /opt/shop
    runAs: shop
apps:
  - name: api
    type: binary
    build: api
    artifact: { path: ./api }
    service:
      exec: ["./api", "--port", "8080"]
    hooks:
      afterSwitch:
        - run: "echo ok"
`
	load := func(yamlText string) *File {
		t.Helper()
		p := filepath.Join(dir, DefaultFileName)
		if err := os.WriteFile(p, []byte(yamlText), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	f0 := load(baseYAML)
	d0 := f0.ReviewDigest()
	if d0 == "" || d0 != f0.ReviewDigest() {
		t.Fatalf("ReviewDigest must be non-empty and deterministic: %q", d0)
	}

	variants := map[string]string{
		"build.command":    replaceOnce(t, baseYAML, "go build ./cmd/api", "go build -tags evil ./cmd/api"),
		"git.requireClean": replaceOnce(t, baseYAML, "requireClean: false", "requireClean: true"),
		"hooks":            replaceOnce(t, baseYAML, "echo ok", "echo modified"),
		"rollout.drain":    replaceOnce(t, baseYAML, "echo drain-out", "echo drain-other"),
		"service.exec":     replaceOnce(t, baseYAML, `"8080"`, `"9090"`),
	}
	for name, yamlText := range variants {
		d := load(yamlText).ReviewDigest()
		if d == d0 {
			t.Fatalf("ReviewDigest did not change for %s", name)
		}
	}

	// 验证本机覆盖（local.json / ApplyLocal）改动也会立即改变 ReviewDigest
	fLocal := load(baseYAML)
	fLocal.ApplyLocal(&Local{
		Targets: map[string]*LocalTarget{
			"prod": {Proxy: "socks5://127.0.0.1:1080"},
		},
	})
	if fLocal.ReviewDigest() == d0 {
		t.Fatal("ReviewDigest did not change after ApplyLocal target override")
	}
}

func TestSetAppsKeepWithReviewRuntimeVarsAndBadLocal(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, DefaultFileName)
	yamlText := `
version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
    root: /opt/shop
    runAs: shop
apps:
  - name: api
    type: binary
    artifact: { path: ./api }
    service:
      exec: ["./api", "--env", "${BUILD_ENV}"]
`
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := LoadWithLocal(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// 大写 CLI 运行时变量（未在 vars 声明）必须保持原大小写参与摘要比对。
	rtVars := map[string]string{"BUILD_ENV": "prod"}
	fWithVars, err := f.WithRuntimeVars(nil, rtVars)
	if err != nil {
		t.Fatal(err)
	}
	digest := fWithVars.ReviewDigest()
	newDigest, err := SetAppsKeepWithReview(cfgPath, map[string][]*KeepItem{
		"api": {{Path: "config.yaml"}},
	}, digest, rtVars)
	if err != nil {
		t.Fatalf("大写 runtimeVars 应与审阅摘要一致：%v", err)
	}
	if newDigest == "" || newDigest == digest {
		t.Fatalf("写入 keep 后应返回新摘要：old=%s new=%s", digest, newDigest)
	}

	// 损坏的 local.json 不得被静默吞错。
	lp := LocalFile("shop", cfgPath)
	if err := os.MkdirAll(filepath.Dir(lp), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lp, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SetAppsKeepWithReview(cfgPath, map[string][]*KeepItem{
		"api": {{Path: "config.yaml"}},
	}, newDigest, rtVars); err == nil {
		t.Fatal("损坏的 local.json 必须返回错误，不能静默忽略")
	}
}

func replaceOnce(t *testing.T, s, old, new string) string {
	t.Helper()
	out := s
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	t.Fatalf("substring %q not found", old)
	return out
}
