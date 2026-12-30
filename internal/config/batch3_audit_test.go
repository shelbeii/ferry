package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
)

func TestBackupAllowsVarsInDBAndRegionFields(t *testing.T) {
	yml := `
version: 1
project: demo
vars:
  db_name: app_prod
  db_host: 10.0.0.5
  db_user: backup_u
  db_ctr: mysql-1
  db_bin: /usr/local/mysql/bin
  auth_db: admin
  s3_region: cn-hangzhou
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
    service: { exec: ["${artifact}"] }
backups:
  - name: main-db
    mysql:
      database: "${db_name}"
      host: "${db_host}"
      user: "${db_user}"
      container: "${db_ctr}"
      bin: "${db_bin}"
    envFile: /etc/ferry/backup.env
    upload:
      s3:
        endpoint: "https://oss-${s3_region}.aliyuncs.com"
        bucket: "demo-backups"
        region: "${s3_region}"
  - name: mongo-db
    mongodb:
      database: "${db_name}"
      authSource: "${auth_db}"
      container: "${db_ctr}"
`
	if _, err := loadTempYAML(t, yml); err != nil {
		t.Fatalf("expected backup fields with ${vars} to load cleanly, got: %v", err)
	}

	if err := CheckBackupDBFields("backups.main-db", "mysql", "bad db!", "127.0.0.1", "root", "", "", ""); err == nil {
		t.Fatal("expected CheckBackupDBFields to reject invalid expanded database name")
	}
	if err := CheckBackupDBFields("backups.main-db", "mysql", "app", "127.0.0.1", "root", "", "", "relative/bin"); err == nil {
		t.Fatal("expected CheckBackupDBFields to reject non-absolute expanded bin")
	}
	if err := CheckBackupUploadFields("backups.main-db", "not-a-url", "demo-backups", "cn-hangzhou", nil); err == nil {
		t.Fatal("expected CheckBackupUploadFields to reject invalid expanded endpoint")
	}
	if err := CheckBackupUploadFields("backups.main-db", "https://oss.example.com", "demo-backups", "BAD_REGION!", nil); err == nil {
		t.Fatal("expected CheckBackupUploadFields to reject invalid expanded region")
	}
}

// R45 (B115): ValidateS3Prefix / NormalizeS3Prefix 与 CheckBackupUploadFields 展开后 prefix 校验。
func TestR45ValidateAndNormalizeS3Prefix(t *testing.T) {
	// 1. ValidateS3Prefix 放行合法前缀（含非穿越段 foo..bar / ..hidden 与待折叠的 //）
	for _, ok := range []string{
		"",
		"ferry/prod/",
		"ferry//prod/./",
		"/leading/slash/",
		"foo..bar/baz",
		"..hidden/2026",
		"backups/中文目录",
	} {
		if err := ValidateS3Prefix(ok); err != nil {
			t.Fatalf("ValidateS3Prefix(%q) unexpected error: %v", ok, err)
		}
	}

	// 2. ValidateS3Prefix 拒绝 .. 路径穿越段与全部 ASCII 控制字符 [\x00-\x1f\x7f]
	for _, bad := range []string{
		"..",
		"../escape",
		"ferry/../escape",
		"ferry/..",
		`ferry\..\escape`,
		" /../ ",
		"ferry\nprod",
		"ferry\rprod",
		"ferry\x00prod",
		"ferry\tprod",
		"ferry\x1fprod",
		"ferry\x7fprod",
	} {
		if err := ValidateS3Prefix(bad); err == nil {
			t.Fatalf("ValidateS3Prefix(%q) expected error, got nil", bad)
		}
	}

	// 3. NormalizeS3Prefix 与 agent/backupupload.go 语义完全一致
	normCases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"/", ""},
		{"///", ""},
		{"./.", ""},
		{"ferry/prod", "ferry/prod/"},
		{"/ferry//prod/./", "ferry/prod/"},
		{`  ferry\prod//app/ `, "ferry/prod/app/"},
		{"ferry//prod/", "ferry/prod/"},
	}
	for _, tc := range normCases {
		if got := NormalizeS3Prefix(tc.in); got != tc.want {
			t.Fatalf("NormalizeS3Prefix(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// 4. CheckBackupUploadFields 向后兼容 5 参，同时支持传入展开后 prefix 校验
	if err := CheckBackupUploadFields("backups.main-db", "https://oss.example.com", "demo-backups", "cn-hangzhou", nil); err != nil {
		t.Fatalf("5-arg valid call failed: %v", err)
	}
	if err := CheckBackupUploadFields("backups.main-db", "https://oss.example.com", "demo-backups", "cn-hangzhou", nil, "ferry/prod/"); err != nil {
		t.Fatalf("6-arg valid prefix call failed: %v", err)
	}
	if err := CheckBackupUploadFields("backups.main-db", "https://oss.example.com", "demo-backups", "cn-hangzhou", nil, "ferry/../escape"); err == nil {
		t.Fatal("expected CheckBackupUploadFields to reject .. prefix")
	}
	if err := CheckBackupUploadFields("backups.main-db", "https://oss.example.com", "demo-backups", "cn-hangzhou", nil, "ferry\x1fprod"); err == nil {
		t.Fatal("expected CheckBackupUploadFields to reject control char prefix")
	}
}

func TestExpandTargetIdentityExpandsVars(t *testing.T) {
	dir := t.TempDir()
	keyDir := filepath.Join(dir, "keys")
	if err := os.MkdirAll(keyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(keyDir, "prod_key")
	if err := os.WriteFile(keyPath, []byte("dummy"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "ferry.yaml")
	yml := `
version: 1
project: demo
vars:
  key_dir: keys
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
    identityFile: "${key_dir}/${target}_key"
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service: { exec: ["${artifact}"] }
`
	if err := os.WriteFile(p, []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	tg := f.Targets["prod"]
	got := f.ExpandTargetIdentity(tg)
	if got != keyPath {
		t.Fatalf("ExpandTargetIdentity = %q, want %q", got, keyPath)
	}
	if missing := f.KeyMissing(tg); missing != "" {
		t.Fatalf("expected existing expanded key not to be reported missing, got %q", missing)
	}
}

func TestPlanLocalEditAllowsProxyAndJump(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	defer appdir.Reset()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ferry.yaml")
	yml := `
version: 1
project: demo
targets:
  bastion:
    host: 10.0.0.2
    user: root
    runAs: app
    root: /opt/demo
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service: { exec: ["${artifact}"] }
`
	if err := os.WriteFile(cfgPath, []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}

	plan, err := PlanLocalEdit(cfgPath, []Edit{
		{Op: "set", Path: "targets.prod.proxy", Value: json.RawMessage(`"socks5://127.0.0.1:1080"`)},
		{Op: "set", Path: "targets.prod.jump", Value: json.RawMessage(`"bastion"`)},
	})
	if err != nil {
		t.Fatalf("PlanLocalEdit proxy+jump failed: %v", err)
	}
	if len(plan.Problems) != 0 {
		t.Fatalf("expected valid local proxy+jump to have no problems, got: %v", plan.Problems)
	}
	if !strings.Contains(plan.Danger, "跳板机或代理") {
		t.Fatalf("expected Danger to warn about jump/proxy, got %q", plan.Danger)
	}
	if err := plan.Write(); err != nil {
		t.Fatalf("Write local edit failed: %v", err)
	}

	// Object-form jump in PlanLocalEdit should also be accepted
	planObj, err := PlanLocalEdit(cfgPath, []Edit{
		{Op: "set", Path: "targets.prod.jump", Value: json.RawMessage(`{"host":"10.0.0.9","user":"ops","port":2222}`)},
	})
	if err != nil {
		t.Fatalf("PlanLocalEdit object jump failed: %v", err)
	}
	if len(planObj.Problems) != 0 {
		t.Fatalf("expected valid object jump to have no problems, got: %v", planObj.Problems)
	}
}
