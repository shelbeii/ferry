package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/scaffold"
)

func TestCreateSpecLocalKeyAndRenderValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	projDir := t.TempDir()
	cfgPath := filepath.Join(projDir, "ferry.yaml")
	keyFile := filepath.Join(home, "keys", "prod.pem")
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("dummy-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. 非 root 且未开 sudo 应在 dry-run 就被渲染校验拦下
	badSpec := scaffold.Spec{
		ProjectDir: projDir,
		Project:    "demo",
		Targets: []scaffold.TargetSpec{{
			Name: "prod", Host: "10.0.0.1", User: "ubuntu", Sudo: false, Root: "/opt/demo", RunAs: "demo",
		}},
		Apps: []scaffold.AppSpec{{
			Name: "api", Type: "java", Artifact: "target/app.jar", RuntimeJava: 17,
		}},
	}
	badPath := filepath.Join(projDir, "bad-spec.json")
	b, _ := json.Marshal(badSpec)
	if err := os.WriteFile(badPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := runCLI(t, nil, "create", "-c", cfgPath, "--spec", badPath, "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("dry-run failed: code=%d out=%s", code, out)
	}
	var dryRes struct {
		OK   bool `json:"ok"`
		Data struct {
			Problems []string `json:"problems"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &dryRes); err != nil {
		t.Fatalf("unmarshal dry-run: %v\n%s", err, out)
	}
	if !dryRes.OK || len(dryRes.Data.Problems) == 0 || !strings.Contains(strings.Join(dryRes.Data.Problems, "\n"), "sudo") {
		t.Fatalf("expected sudo problem in dry-run, got: %+v", dryRes)
	}

	// 2. 合法 spec 带 localIdentityFile：ferry.yaml 不含 identityFile，本机 local.json 自动写入该私钥
	goodSpec := scaffold.Spec{
		ProjectDir: projDir,
		Project:    "demo",
		Targets: []scaffold.TargetSpec{{
			Name: "prod", Host: "10.0.0.1", User: "ubuntu", Sudo: true, SudoAuth: "password",
			Auth: "key", LocalIdentityFile: keyFile, Root: "/opt/demo", RunAs: "demo",
		}},
		Apps: []scaffold.AppSpec{{
			Name: "web", Type: "static", Artifact: "dist", Port: 8081,
		}},
	}
	goodPath := filepath.Join(projDir, "good-spec.json")
	gb, _ := json.Marshal(goodSpec)
	if err := os.WriteFile(goodPath, gb, 0o600); err != nil {
		t.Fatal(err)
	}
	out, code = runCLI(t, nil, "create", "-c", cfgPath, "--spec", goodPath, "--json")
	if code != 0 {
		t.Fatalf("create failed: code=%d out=%s", code, out)
	}
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCfg), "identityFile:") {
		t.Fatalf("shared ferry.yaml should not contain identityFile:\n%s", rawCfg)
	}
	loaded, err := config.LoadWithLocal(cfgPath)
	if err != nil {
		t.Fatalf("LoadWithLocal: %v", err)
	}
	gotKey := filepath.ToSlash(loaded.Targets["prod"].IdentityFile)
	wantKey := filepath.ToSlash(keyFile)
	if gotKey != wantKey {
		t.Fatalf("local identityFile = %q, want %q", gotKey, wantKey)
	}
}

func TestProbePrepareSessionIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	envA := map[string]string{
		"FERRY_PROBE_VALUE": `{"session":"tgt-a","targets":[{"name":"prod","host":"10.0.0.1","port":22,"user":"root","auth":"key"}]}`,
	}
	envB := map[string]string{
		"FERRY_PROBE_VALUE": `{"session":"tgt-b","targets":[{"name":"staging","host":"10.0.0.2","port":22,"user":"root","auth":"key"}]}`,
	}
	outA, codeA := runCLI(t, envA, "probe", "prepare", "--json")
	outB, codeB := runCLI(t, envB, "probe", "prepare", "--json")
	if codeA != 0 || codeB != 0 {
		t.Fatalf("probe prepare failed: A=(%d,%s) B=(%d,%s)", codeA, outA, codeB, outB)
	}
	var resA, resB struct {
		Data struct {
			Path string `json:"path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(outA), &resA)
	_ = json.Unmarshal([]byte(outB), &resB)
	if resA.Data.Path == "" || resB.Data.Path == "" || resA.Data.Path == resB.Data.Path {
		t.Fatalf("expected distinct session probe paths, got A=%q B=%q", resA.Data.Path, resB.Data.Path)
	}
	if !strings.Contains(filepath.ToSlash(resA.Data.Path), "/temp/probe-tgt-a.yaml") {
		t.Fatalf("expected temp session path, got %q", resA.Data.Path)
	}
}

func TestInitAutoDetectAndTemplate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	// 1. 自动识别 Go 项目生成可加载的 ferry.yaml
	projDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projDir, "go.mod"), []byte("module example.com/hello\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	origWD, _ := os.Getwd()
	if err := os.Chdir(projDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	if out, code := runCLI(t, nil, "init"); code != 0 {
		t.Fatalf("ferry init failed: code=%d out=%s", code, out)
	}
	cfgPath := filepath.Join(projDir, "ferry.yaml")
	f, err := config.Load(cfgPath)
	if err != nil {
		raw, _ := os.ReadFile(cfgPath)
		t.Fatalf("generated ferry.yaml invalid: %v\n%s", err, raw)
	}
	if len(f.Apps) == 0 || f.Apps[0].Type != "binary" {
		t.Fatalf("expected detected binary app, got %+v", f.Apps)
	}

	// 2. 已存在时不能覆盖
	if _, code := runCLI(t, nil, "init"); code == 0 {
		t.Fatal("expected second ferry init to fail without overwriting existing ferry.yaml")
	}

	// 3. --template 写入现代模板
	tplDir := t.TempDir()
	if err := os.Chdir(tplDir); err != nil {
		t.Fatal(err)
	}
	if out, code := runCLI(t, nil, "init", "--template"); code != 0 {
		t.Fatalf("ferry init --template failed: code=%d out=%s", code, out)
	}
	rawTpl, err := os.ReadFile(filepath.Join(tplDir, "ferry.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawTpl), "runtime: {java: 17}") {
		t.Fatalf("expected modernized template with runtime: {java: 17}, got:\n%s", rawTpl)
	}
}
