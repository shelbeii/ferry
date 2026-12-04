package config

import (
	"strings"
	"testing"
)

func TestRuntimeVarsPrecedenceAndCaseMatch(t *testing.T) {
	yamlText := `
version: 1
project: demo
vars:
  image_tag: latest
  apiDomain: dev.example.com
targets:
  prod:
    host: 10.0.0.1
    runAs: app
    vars:
      image_tag: stable
apps:
  - name: api
    type: binary
    artifact: { path: bin/api }
    vars:
      image_tag: app-default
`
	f, err := LoadContent([]byte(yamlText), "ferry.yaml")
	if err != nil {
		t.Fatal(err)
	}
	envVars := EnvRuntimeVars([]string{
		"FERRY_VAR_IMAGE_TAG=v1.2.0",
		"FERRY_VAR_API_DOMAIN=prod.example.com",
		"FERRY_VAR_EXTRA_OPT=hello",
		"OTHER_VAR=ignored",
	})
	cliVars, err := ParseVarFlags("image_tag=v1.3.0\ncustom=abc=def")
	if err != nil {
		t.Fatal(err)
	}
	f2, err := f.WithRuntimeVars(envVars, cliVars)
	if err != nil {
		t.Fatal(err)
	}
	// 原 File 不应被修改（保护 configcache 共享对象）
	if len(f.RuntimeVars) != 0 {
		t.Fatalf("原 File 被意外修改：%v", f.RuntimeVars)
	}
	sc := &Scope{Layers: f2.VarLayers(f2.Apps[0].Vars, f2.Targets["prod"].Vars)}
	gotTag, err := sc.Expand("${image_tag}")
	if err != nil || gotTag != "v1.3.0" {
		t.Fatalf("CLI --var 应高于 FERRY_VAR_* 与应用/目标 vars，得到 %q err=%v", gotTag, err)
	}
	gotDom, err := sc.Expand("${apiDomain}")
	if err != nil || gotDom != "prod.example.com" {
		t.Fatalf("FERRY_VAR_API_DOMAIN 应匹配 apiDomain，得到 %q err=%v", gotDom, err)
	}
	gotCustom, err := sc.Expand("${custom}")
	if err != nil || gotCustom != "abc=def" {
		t.Fatalf("--var 值含等号解析失败：%q err=%v", gotCustom, err)
	}
	gotExtra, err := sc.Expand("${extra_opt}")
	if err != nil || gotExtra != "hello" {
		t.Fatalf("未声明 FERRY_VAR_* 应以小写写入：%q err=%v", gotExtra, err)
	}
}

func TestParseVarFlagsValidation(t *testing.T) {
	if _, err := ParseVarFlags("badformat"); err == nil {
		t.Fatal("缺少 = 应报错")
	}
	if _, err := ParseVarFlags("release=123"); err == nil {
		t.Fatal("覆盖内置变量 release 应报错")
	}
	if _, err := ParseVarFlags("git.short=abc"); err == nil {
		t.Fatal("覆盖内置变量 git.short 应报错")
	}
}

func TestHTTPSDomainAndInstanceVarsAllowedAtLoad(t *testing.T) {
	yamlText := `
version: 1
project: demo
vars:
  api_domain: api.example.com
  web_domain: web.example.com
  ngx: shared
targets:
  prod:
    host: 10.0.0.1
    runAs: app
apps:
  - name: api
    type: binary
    artifact: { path: bin/api }
    service:
      health: { http: "http://127.0.0.1:8080/health" }
    https:
      domains: ["${api_domain}"]
      nginxInstance: "${ngx}"
      cert: "${cert_path}"
      key: "${key_path}"
  - name: web
    type: static
    artifact: { path: dist }
    static:
      port: "80"
      nginxInstance: "${ngx}"
      domains: ["${web_domain}"]
      https:
        domains: ["${web_domain}"]
`
	f, err := LoadContent([]byte(yamlText), "ferry.yaml")
	if err != nil {
		t.Fatalf("HTTPS 变量占位应通过加载期校验：%v", err)
	}
	// 确认变量名大小写未被提前 ToLower 破坏
	if got := f.Apps[0].HTTPS.Domains[0]; got != "${api_domain}" {
		t.Fatalf("域名变量被篡改：%q", got)
	}
	// 非变量非法域名仍须在加载期报错
	bad := strings.ReplaceAll(yamlText, `"${api_domain}"`, `"not a domain"`)
	if _, err := LoadContent([]byte(bad), "ferry.yaml"); err == nil {
		t.Fatal("字面非法域名应在加载期被拒绝")
	}
}
