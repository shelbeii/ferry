package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadTempYAML(t *testing.T, yml string) (*File, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ferry.yaml")
	if err := os.WriteFile(p, []byte(yml), 0644); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestRestartRejectsUnknownKeys(t *testing.T) {
	yml := `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: api
    type: binary
    artifact:
      path: dist/api
    service:
      exec: ["./api"]
      restart:
        when: on-failure
        retries: 3
`
	_, err := loadTempYAML(t, yml)
	if err == nil || !strings.Contains(err.Error(), "retries") {
		t.Fatalf("expected unknown key 'retries' error in service.restart, got: %v", err)
	}
}

func TestKindConnectionsRejectsBackupsAndRollout(t *testing.T) {
	base := `
version: 1
project: conns
kind: connections
targets:
  box:
    host: 10.0.0.1
    user: root
`
	for name, extra := range map[string]string{
		"backups": `
backups:
  - name: db
    targets: [box]
    mysql:
      database: app
`,
		"rollout": `
rollout:
  canary: 1
`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadTempYAML(t, base+extra)
			if err == nil || !strings.Contains(err.Error(), "connections") {
				t.Fatalf("expected kind: connections error for %s, got: %v", name, err)
			}
		})
	}
}

func TestRejectsRootRunAsAndServiceUser(t *testing.T) {
	cases := []struct {
		name string
		yml  string
		want string
	}{
		{
			name: "target runAs root",
			yml: `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    root: /opt/demo
    runAs: root
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service: { exec: ["./api"] }
`,
			want: "runAs",
		},
		{
			name: "binary service.user root",
			yml: `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service:
      exec: ["./api"]
      user: root
`,
			want: "service.user",
		},
		{
			name: "docker service.user root",
			yml: `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: api
    type: docker
    docker:
      image: nginx:1.25
    service:
      user: root
`,
			want: "service.user",
		},
		{
			name: "compose service.user root",
			yml: `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: stack
    type: compose
    compose:
      files: ["compose.yml"]
    service:
      user: root
`,
			want: "service.user",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadTempYAML(t, tc.yml)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "root") {
				t.Fatalf("expected root user rejection containing %q, got: %v", tc.want, err)
			}
		})
	}
}

func TestBuildLockValidation(t *testing.T) {
	badTop := `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
builds:
  shared:
    command: echo hi
    lock: "../escape"
apps:
  - name: api
    type: binary
    build: shared
    artifact: { path: dist/api }
    service: { exec: ["./api"] }
`
	if _, err := loadTempYAML(t, badTop); err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("expected invalid builds.shared.lock error, got: %v", err)
	}

	badInline := `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: api
    type: binary
    build:
      command: echo hi
      lock: "bad lock!"
    artifact: { path: dist/api }
    service: { exec: ["./api"] }
`
	if _, err := loadTempYAML(t, badInline); err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("expected invalid inline build.lock error, got: %v", err)
	}

	good := `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
builds:
  shared:
    command: echo hi
    lock: "maven_repo-1.lock"
apps:
  - name: api
    type: binary
    build: shared
    artifact: { path: dist/api }
    service: { exec: ["./api"] }
`
	if _, err := loadTempYAML(t, good); err != nil {
		t.Fatalf("expected valid build.lock to pass, got: %v", err)
	}
}

func TestPreflightDependenciesStaticValidation(t *testing.T) {
	mk := func(proto, addr string) string {
		return `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service:
      exec: ["./api"]
      preflight:
        dependencies:
          - name: dep
            protocol: ` + proto + `
            address: "` + addr + `"
`
	}
	badCases := []struct {
		proto string
		addr  string
	}{
		{"tcp", "127.0.0.1"},
		{"mysql", "db.internal:99999"},
		{"redis", ":6379"},
		{"http", "127.0.0.1:8080/health"},
		{"http", "http://user:pass@127.0.0.1:8080/health"},
		{"nacos", "http://127.0.0.1:8848/nacos?foo=bar"},
	}
	for _, tc := range badCases {
		if _, err := loadTempYAML(t, mk(tc.proto, tc.addr)); err == nil || !strings.Contains(err.Error(), "dependencies") {
			t.Fatalf("expected dependency error for protocol=%s address=%q, got: %v", tc.proto, tc.addr, err)
		}
	}

	goodCases := []struct {
		proto string
		addr  string
	}{
		{"tcp", "127.0.0.1:3306"},
		{"mysql", "${db_host}:3306"},
		{"http", "https://api.internal:8443/health"},
		{"nacos", "${nacos_url}/nacos/v1/console/health/readiness"},
	}
	for _, tc := range goodCases {
		if _, err := loadTempYAML(t, mk(tc.proto, tc.addr)); err != nil {
			t.Fatalf("expected valid dependency protocol=%s address=%q, got: %v", tc.proto, tc.addr, err)
		}
	}
}

func TestSubSecondDurationRejected(t *testing.T) {
	cases := []struct {
		name string
		yml  string
		want string
	}{
		{
			name: "hook timeout 500ms",
			yml: `
version: 1
project: demo
targets:
  prod: { host: 10.0.0.1, user: root, runAs: app, root: /opt/demo }
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service: { exec: ["./api"] }
    hooks:
      afterSwitch:
        - run: echo ok
          timeout: 500ms
`,
			want: "timeout",
		},
		{
			name: "service health timeout 500ms",
			yml: `
version: 1
project: demo
targets:
  prod: { host: 10.0.0.1, user: root, runAs: app, root: /opt/demo }
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service:
      exec: ["./api"]
      health:
        tcp: "8080"
        timeout: 500ms
`,
			want: "health.timeout",
		},
		{
			name: "service health stable 500ms",
			yml: `
version: 1
project: demo
targets:
  prod: { host: 10.0.0.1, user: root, runAs: app, root: /opt/demo }
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service:
      exec: ["./api"]
      health:
        tcp: "8080"
        stable: 500ms
`,
			want: "health.stable",
		},
		{
			name: "static health timeout 500ms",
			yml: `
version: 1
project: demo
targets:
  prod: { host: 10.0.0.1, user: root, runAs: app, root: /opt/demo }
apps:
  - name: web
    type: static
    artifact: { path: dist }
    static:
      port: 8080
      health:
        http: "http://127.0.0.1:8080/"
        timeout: 500ms
`,
			want: "static.health.timeout",
		},
		{
			name: "static health stable 500ms",
			yml: `
version: 1
project: demo
targets:
  prod: { host: 10.0.0.1, user: root, runAs: app, root: /opt/demo }
apps:
  - name: web
    type: static
    artifact: { path: dist }
    static:
      port: 8080
      health:
        http: "http://127.0.0.1:8080/"
        stable: 500ms
`,
			want: "static.health.stable",
		},
		{
			name: "zeroDowntime drain 500ms",
			yml: `
version: 1
project: demo
targets:
  prod: { host: 10.0.0.1, user: root, runAs: app, root: /opt/demo }
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service:
      exec: ["./api", "--port=${port}"]
      health: { tcp: "${port}" }
      zeroDowntime:
        ports: [9001, 9002]
        drain: 500ms
`,
			want: "drain",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadTempYAML(t, tc.yml)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "毫秒") {
				t.Fatalf("expected sub-second rejection for %s, got: %v", tc.name, err)
			}
		})
	}
}
