package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRiskyFieldsCoverDockerRunAndDrainAndJump(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	base := `version: 1
project: shop
targets:
  staging:
    host: 10.0.0.2
    user: root
    runAs: svc
    root: /opt/shop
apps:
  - name: api
    type: docker
    docker:
      image: myapp:v1
      ports: ["127.0.0.1:8080:8080"]
  - name: web
    type: static
    artifact:
      path: dist
    static:
      port: "8081"
backups:
  - name: db
    paths: ["/data"]
`
	cases := []struct {
		name  string
		edits []Edit
	}{
		{"docker.run", []Edit{{Op: "set", Path: "apps.api.docker.run", Value: raw(`["--privileged"]`)}}},
		{"docker.entrypoint", []Edit{{Op: "set", Path: "apps.api.docker.entrypoint", Value: raw(`["/bin/sh"]`)}}},
		{"docker.ports", []Edit{{Op: "set", Path: "apps.api.docker.ports", Value: raw(`["0.0.0.0:8080:8080"]`)}}},
		{"service.envFile", []Edit{{Op: "set", Path: "apps.api.service.envFile", Value: raw(`["/etc/app.env"]`)}}},
		{"service.secrets", []Edit{{Op: "set", Path: "apps.api.service.secrets", Value: raw(`["DB_PASS"]`)}}},
		{"static.siteDir", []Edit{{Op: "delete", Path: "apps.web.static.port"}, {Op: "set", Path: "apps.web.static.siteDir", Value: raw(`"/var/www/site"`)}}},
		{"backups.envFile", []Edit{{Op: "set", Path: "backups.db.envFile", Value: raw(`"/etc/backup.env"`)}}},
		{"rollout.drain.before", []Edit{{Op: "set", Path: "rollout.drain.before", Value: raw(`"echo drain"`)}}},
		{"targets.proxy", []Edit{{Op: "set", Path: "targets.staging.proxy", Value: raw(`"socks5://127.0.0.1:1080"`)}}},
		{"targets.jump", []Edit{{Op: "set", Path: "targets.staging.jump", Value: raw(`"ops@10.0.0.9:22"`)}}},
		{"targets.secretsFrom", []Edit{{Op: "set", Path: "targets.staging.secretsFrom", Value: raw(`"file:secrets/staging.age"`)}}},
	}
	cfgPath := filepath.Join(t.TempDir(), "ferry.yaml")
	if err := os.WriteFile(cfgPath, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := PlanEdit(cfgPath, tc.edits)
			if err != nil {
				t.Fatalf("PlanEdit 失败：%v", err)
			}
			if plan.Danger == "" {
				t.Fatalf("修改高危字段 %s 必须触发 Danger 提示，实际为空（Changed=%v）", tc.name, plan.Changed)
			}
		})
	}
}

func TestRollbackHookRejectsOnce(t *testing.T) {
	for _, phase := range []string{"beforeRollback", "afterRollback"} {
		src := `version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: svc
    root: /opt/shop
apps:
  - name: api
    type: binary
    artifact: { path: ./app }
    service: { exec: ["./app"] }
    hooks:
      ` + phase + `:
        - run: ./rollback.sh
          once: true
`
		_, err := LoadContent([]byte(src), "ferry.yaml")
		if err == nil || !strings.Contains(err.Error(), "回滚钩子不支持 once") {
			t.Fatalf("%s 设置 once 应被明确拒绝，实际 err=%v", phase, err)
		}
	}

	okSrc := `version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: svc
    root: /opt/shop
apps:
  - name: api
    type: binary
    artifact: { path: ./app }
    service: { exec: ["./app"] }
    hooks:
      beforeSwitch:
        - run: ./migrate.sh
          once: true
      beforeRollback:
        - run: ./rollback.sh
`
	if _, err := LoadContent([]byte(okSrc), "ferry.yaml"); err != nil {
		t.Fatalf("合法的 beforeSwitch.once + beforeRollback 不应报错：%v", err)
	}
}

func TestTargetProxyAndJumpCoexistenceAndDotTargetRef(t *testing.T) {
	// 1. 目标配 proxy + 跳板机（含点号目标名）未配 proxy：允许（透传给首跳）
	okYAML := `version: 1
project: shop
targets:
  bastion.prod:
    host: 10.0.0.10
    port: 2222
    user: ops
    sudo: true
    runAs: svc
    root: /opt/shop
  prod:
    host: 10.0.0.11
    user: root
    runAs: svc
    root: /opt/shop
    jump: bastion.prod
    proxy: socks5://127.0.0.1:1080
apps:
  - name: api
    type: binary
    artifact: { path: ./app }
    service: { exec: ["./app"] }
`
	f, err := LoadContent([]byte(okYAML), "ferry.yaml")
	if err != nil {
		t.Fatalf("合法的 proxy + jump（首跳无 proxy）和含点号目标名不应报错：%v", err)
	}

	// 2. 目标配 proxy 且跳板目标也配 proxy：冲突报错
	conflictRefYAML := strings.Replace(okYAML, "    sudo: true\n", "    sudo: true\n    proxy: http://127.0.0.1:8080\n", 1)
	if _, err := LoadContent([]byte(conflictRefYAML), "ferry.yaml"); err == nil || !strings.Contains(err.Error(), "同时配置了 proxy") {
		t.Fatalf("目标与跳板目标同时配置 proxy 应报错冲突，实际：%v", err)
	}

	// 3. 目标配 proxy 且内联 jump.proxy 也配了 proxy：冲突报错
	conflictInlineYAML := `version: 1
project: shop
targets:
  prod:
    host: 10.0.0.11
    user: root
    runAs: svc
    root: /opt/shop
    proxy: socks5://127.0.0.1:1080
    jump:
      host: 10.0.0.10
      proxy: http://127.0.0.1:8080
apps:
  - name: api
    type: binary
    artifact: { path: ./app }
    service: { exec: ["./app"] }
`
	if _, err := LoadContent([]byte(conflictInlineYAML), "ferry.yaml"); err == nil || !strings.Contains(err.Error(), "同时配置了 proxy") {
		t.Fatalf("目标与内联 jump 同时配置 proxy 应报错冲突，实际：%v", err)
	}

	// 4. 本机设置 CheckLocal 检查：local.proxy 与内联 jump.proxy 冲突
	localConflict := &Local{
		Targets: map[string]*LocalTarget{
			"prod": {
				Proxy: "socks5://127.0.0.1:1080",
				Jump:  &JumpSpec{Host: "10.0.0.10", Proxy: "http://127.0.0.1:8080"},
			},
		},
	}
	if err := CheckLocal(f, localConflict); err == nil || !strings.Contains(err.Error(), "同时配置了 proxy") {
		t.Fatalf("CheckLocal 应拦截本机设置中的 proxy 冲突，实际：%v", err)
	}
}
