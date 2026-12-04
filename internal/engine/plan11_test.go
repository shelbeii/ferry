package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/secret"
)

func TestPlan11ReleaseAndMultiEnvHTTPSExpansion(t *testing.T) {
	yamlText := `
version: 1
project: shop
vars:
  domain: staging.example.com
  ngx: shared
targets:
  staging:
    host: 10.0.0.10
    runAs: app
  prod:
    host: 10.0.0.20
    runAs: app
    vars:
      domain: api.example.com
      ngx: edge
apps:
  - name: api
    type: docker
    docker:
      image: registry.example.com/shop/api:${release}
      ports: ["127.0.0.1:8080:8080"]
    service:
      health: { http: "http://127.0.0.1:8080/health" }
      env:
        RELEASE_ID: "${release}"
    https:
      domains: ["${domain}"]
      nginxInstance: "${ngx}"
  - name: web
    type: static
    artifact: { path: dist }
    static:
      port: "80"
      nginxInstance: "${ngx}"
      domains: ["web.${domain}"]
      https:
        domains: ["web.${domain}"]
`
	f, err := config.LoadContent([]byte(yamlText), "ferry.yaml")
	if err != nil {
		t.Fatal(err)
	}
	fRel := f.WithRuntimeBuiltins(map[string]string{"release": "20261201-230000-abcd"})

	stSpec, err := Spec(fRel, fRel.Targets["staging"], fRel.Apps[0])
	if err != nil {
		t.Fatal(err)
	}
	if stSpec.Docker.Image != "registry.example.com/shop/api:20261201-230000-abcd" {
		t.Fatalf("docker.image 未展开 ${release}：%q", stSpec.Docker.Image)
	}
	if stSpec.HTTPS == nil || !slices.Equal(stSpec.HTTPS.TLS.Domains, []string{"staging.example.com"}) || stSpec.HTTPS.Instance != "shared" {
		t.Fatalf("staging HTTPS 展开错误：%+v", stSpec.HTTPS)
	}
	if !strings.Contains(stSpec.HTTPS.Config, "server_name staging.example.com;") {
		t.Fatalf("staging nginx 配置未写入展开域名：%s", stSpec.HTTPS.Config)
	}

	prodSpec, err := Spec(fRel, fRel.Targets["prod"], fRel.Apps[0])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(prodSpec.HTTPS.TLS.Domains, []string{"api.example.com"}) || prodSpec.HTTPS.Instance != "edge" {
		t.Fatalf("prod HTTPS 展开错误：%+v", prodSpec.HTTPS)
	}

	webSpec, err := Spec(fRel, fRel.Targets["prod"], fRel.Apps[1])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(webSpec.SiteNames, []string{"web.api.example.com"}) || webSpec.TLS == nil || !slices.Equal(webSpec.TLS.Domains, []string{"web.api.example.com"}) {
		t.Fatalf("静态站点域名变量展开错误：sites=%v tls=%+v", webSpec.SiteNames, webSpec.TLS)
	}
	if !strings.Contains(webSpec.NginxConf, "server_name web.api.example.com;") {
		t.Fatalf("静态站点 nginxConf 未展开域名：%s", webSpec.NginxConf)
	}

	// 展开后若为非法域名必须拦截
	fBad, err := fRel.WithRuntimeVars(nil, map[string]string{"domain": "bad host!"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Spec(fBad, fBad.Targets["staging"], fBad.Apps[0]); err == nil {
		t.Fatal("展开出非法域名时应拒绝渲染")
	}
}

func TestPlan11TargetScopedCISecrets(t *testing.T) {
	yamlText := `
version: 1
project: shop
targets:
  staging: { host: 10.0.0.1, runAs: app }
  prod: { host: 10.0.0.2, runAs: app }
apps:
  - name: shop-api
    type: binary
    artifact: { path: api }
    service:
      secrets: [DB_PASSWORD]
`
	f, err := config.LoadContent([]byte(yamlText), "ferry.yaml")
	if err != nil {
		t.Fatal(err)
	}
	envs := map[string]string{
		secret.AppEnv("shop-api", "DB_PASSWORD"):               "shared-pass",
		secret.TargetAppEnv("prod", "shop-api", "DB_PASSWORD"): "prod-only-pass",
	}
	e := &Engine{File: f, Getenv: func(k string) string { return envs[k] }}
	stVal, stSrc, err := e.appSecretLookup(f.Targets["staging"])("shop-api", "DB_PASSWORD")
	if err != nil || stVal != "shared-pass" || stSrc != "env" {
		t.Fatalf("staging 应回退到通用变量：%q %q %v", stVal, stSrc, err)
	}
	prVal, prSrc, err := e.appSecretLookup(f.Targets["prod"])("shop-api", "DB_PASSWORD")
	if err != nil || prVal != "prod-only-pass" || prSrc != "env" {
		t.Fatalf("prod 应优先使用目标级变量：%q %q %v", prVal, prSrc, err)
	}
}

func TestPlan11BuildScrubPrefixes(t *testing.T) {
	f := &config.File{Project: "demo"}
	e := &Engine{File: f}
	omit, prefixes := e.dockerBuildOmitEnv()
	for _, want := range []string{"FERRY_NOTIFY", "FERRY_NOTIFY_SECRET"} {
		if !slices.Contains(omit, want) {
			t.Fatalf("dockerBuildOmitEnv 缺少 %s：%v", want, omit)
		}
	}
	for _, pref := range []string{"FERRY_DNS_", "FERRY_SECRET_"} {
		if !slices.Contains(prefixes, pref) {
			t.Fatalf("dockerBuildOmitEnv 前缀缺少 %s：%v", pref, prefixes)
		}
	}
}

func TestPlan11LocalAuditReadsRotatedFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	t1 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	writeEntry := func(path string, e proto.AuditEntry) {
		b, _ := json.Marshal(e)
		if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeEntry(filepath.Join(home, "audit-20261101-100000.jsonl"), proto.AuditEntry{Time: t1, Actor: "a", Kind: "deploy", Object: "old", Result: "ok"})
	writeEntry(filepath.Join(home, "audit.jsonl"), proto.AuditEntry{Time: t2, Actor: "b", Kind: "deploy", Object: "new", Result: "ok"})

	got, err := LocalAuditLog(proto.AuditQuery{Limit: 10}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Object != "new" || got[1].Object != "old" {
		t.Fatalf("LocalAuditLog 应合并轮转文件并按最新在前排序：%+v", got)
	}
}
