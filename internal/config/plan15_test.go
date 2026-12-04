package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPlan15RolloutDrainAndHooksConfig(t *testing.T) {
	cfg := `
version: 1
project: demo
targets:
  lb:
    host: 10.0.0.1
    runAs: svc
  web1:
    host: 10.0.0.2
    runAs: svc
  web2:
    host: 10.0.0.3
    runAs: svc
rollout:
  batch: 1
  onFailure: rollback
  drain:
    host: lb
    before: "/opt/lb/drain.sh off ${target.host}"
    after: "/opt/lb/drain.sh on ${target.host}"
    wait: 10s
    timeout: 2m
apps:
  - name: api
    type: java
    artifact:
      path: api.jar
    service:
      secrets: [DB_PASSWORD, JWT_SECRET]
    hooks:
      beforeSwitch:
        - run: "./migrate.sh"
          once: true
          secrets: [DB_PASSWORD]
      afterSwitch:
        - run: "./warm.sh"
          secrets: true
      beforeRollback:
        - run: "./pre-rollback.sh"
          secrets: [DB_PASSWORD]
      afterRollback:
        - run: "./post-rollback.sh"
          optional: true
`
	f, err := LoadContent([]byte(cfg), filepath.Join(t.TempDir(), "ferry.yaml"))
	if err != nil {
		t.Fatalf("合法 Plan 15 配置应解析通过：%v", err)
	}
	if f.Rollout == nil || f.Rollout.Drain == nil {
		t.Fatalf("应解析 rollout.drain")
	}
	d := f.Rollout.Drain
	if d.Host != "lb" || d.WaitOr() != 10*time.Second || d.TimeoutOr() != 2*time.Minute {
		t.Fatalf("drain 解析结果不对：%+v", d)
	}
	h := f.Apps[0].Hooks
	if !h.Any() || len(h.BeforeSwitch) != 1 || !h.BeforeSwitch[0].Once || len(h.BeforeSwitch[0].Secrets.Names) != 1 || h.BeforeSwitch[0].Secrets.Names[0] != "DB_PASSWORD" {
		t.Fatalf("beforeSwitch 钩子解析异常：%+v", h.BeforeSwitch)
	}
	if len(h.AfterSwitch) != 1 || !h.AfterSwitch[0].Secrets.All {
		t.Fatalf("afterSwitch secrets: true 解析异常：%+v", h.AfterSwitch)
	}
	if len(h.BeforeRollback) != 1 || len(h.AfterRollback) != 1 || !h.AfterRollback[0].Optional {
		t.Fatalf("rollback hooks 解析异常：%+v %+v", h.BeforeRollback, h.AfterRollback)
	}
}

func TestPlan15ConfigValidationErrors(t *testing.T) {
	base := func(extra string) error {
		y := "version: 1\nproject: demo\ntargets:\n  web1:\n    host: 10.0.0.2\n    runAs: svc\n" + extra
		_, err := LoadContent([]byte(y), filepath.Join(t.TempDir(), "ferry.yaml"))
		return err
	}
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "drain empty before and after",
			yaml: "rollout:\n  drain:\n    wait: 5s\napps:\n  - name: api\n    type: binary\n    artifact: {path: api}\n",
			want: "before 和 after 至少写一个",
		},
		{
			name: "drain unknown host",
			yaml: "rollout:\n  drain:\n    host: nonexistent\n    before: echo off\napps:\n  - name: api\n    type: binary\n    artifact: {path: api}\n",
			want: "rollout.drain.host：没有目标",
		},
		{
			name: "drain wait too long",
			yaml: "rollout:\n  drain:\n    before: echo off\n    wait: 15m\napps:\n  - name: api\n    type: binary\n    artifact: {path: api}\n",
			want: "rollout.drain.wait",
		},
		{
			name: "drain timeout too small",
			yaml: "rollout:\n  drain:\n    before: echo off\n    timeout: 500ms\napps:\n  - name: api\n    type: binary\n    artifact: {path: api}\n",
			want: "rollout.drain.timeout",
		},
		{
			name: "hook secret undeclared",
			yaml: "apps:\n  - name: api\n    type: binary\n    artifact: {path: api}\n    service:\n      secrets: [DB_PASSWORD]\n    hooks:\n      beforeSwitch:\n        - run: ./m.sh\n          secrets: [OTHER_SECRET]\n",
			want: "未在 service.secrets 中声明",
		},
		{
			name: "static hook secrets forbidden",
			yaml: "apps:\n  - name: web\n    type: static\n    artifact: {path: dist}\n    hooks:\n      beforeRollback:\n        - run: ./x.sh\n          secrets: true\n",
			want: "静态站点不支持 hooks.secrets",
		},
	}
	for _, tc := range cases {
		err := base(tc.yaml)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("[%s] 期望错误包含 %q，实际：%v", tc.name, tc.want, err)
		}
	}

	// 静态站点仅设了 beforeRollback 且未写 user / target.runAs 时应要求 runAs
	y := `
version: 1
project: demo
targets:
  web1:
    host: 10.0.0.2
apps:
  - name: web
    type: static
    artifact: {path: dist}
    hooks:
      beforeRollback:
        - run: echo rb
`
	if _, err := LoadContent([]byte(y), filepath.Join(t.TempDir(), "ferry.yaml")); err == nil || !strings.Contains(err.Error(), "runAs") {
		t.Fatalf("静态站点 rollback hook 未写 user 且无 runAs 应报错：%v", err)
	}
}
