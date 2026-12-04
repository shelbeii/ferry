package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/config"
)

func loadEngineConfig(t *testing.T, yml string) *config.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ferry.yaml")
	if err := os.WriteFile(p, []byte(yml), 0644); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(p)
	if err != nil {
		t.Fatalf("config.Load failed unexpectedly: %v", err)
	}
	return f
}

func TestValidateSpecsDetailed(t *testing.T) {
	t.Run("undefined var is hard error", func(t *testing.T) {
		f := loadEngineConfig(t, `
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
      exec: ["${artifact}"]
      env:
        FOO: "${typo_var}"
`)
		errs, warns := ValidateSpecsDetailed(f)
		if len(errs) == 0 || !strings.Contains(errs[0].Error(), "typo_var") {
			t.Fatalf("expected hard error for undefined typo_var, got errs=%v warns=%v", errs, warns)
		}
	})

	t.Run("non-root without sudo is hard error", func(t *testing.T) {
		f := loadEngineConfig(t, `
version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    user: deploy
    runAs: app
    root: /opt/demo
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service:
      exec: ["${artifact}"]
`)
		errs, warns := ValidateSpecsDetailed(f)
		if len(errs) == 0 || !strings.Contains(errs[0].Error(), "sudo") {
			t.Fatalf("expected hard error for non-root without sudo, got errs=%v warns=%v", errs, warns)
		}
	})

	t.Run("unset env var degrades to warning", func(t *testing.T) {
		f := loadEngineConfig(t, `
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
      exec: ["${artifact}"]
      env:
        TOKEN: "${env:FERRY_TEST_UNSET_ENV_XYZ_999}"
`)
		errs, warns := ValidateSpecsDetailed(f)
		if len(errs) != 0 {
			t.Fatalf("expected no hard errors for unset env var, got: %v", errs)
		}
		if len(warns) == 0 || !strings.Contains(warns[0].String(), "FERRY_TEST_UNSET_ENV_XYZ_999") {
			t.Fatalf("expected warning for unset env var, got warns=%v", warns)
		}
	})

	t.Run("empty declared placeholder var degrades to warning when it causes render error", func(t *testing.T) {
		f := loadEngineConfig(t, `
version: 1
project: demo
vars:
  db_host: ""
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
      exec: ["${artifact}"]
      preflight:
        dependencies:
          - name: mysql
            protocol: tcp
            address: "${db_host}:3306"
`)
		errs, warns := ValidateSpecsDetailed(f)
		if len(errs) != 0 {
			t.Fatalf("expected no hard errors for empty declared placeholder var, got: %v", errs)
		}
		if len(warns) == 0 || !strings.Contains(warns[0].String(), "值为空的变量") {
			t.Fatalf("expected warning for empty declared placeholder var, got warns=%v", warns)
		}
	})

	t.Run("empty placeholder var does not hide unrelated deterministic error", func(t *testing.T) {
		f := loadEngineConfig(t, `
version: 1
project: demo
vars:
  unrelated_token: ""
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
`)
		errs, warns := ValidateSpecsDetailed(f)
		if len(errs) == 0 || !strings.Contains(errs[0].Error(), "绝对路径") {
			t.Fatalf("expected deterministic exec error not to be masked by unrelated empty var, got errs=%v warns=%v", errs, warns)
		}
	})
}
