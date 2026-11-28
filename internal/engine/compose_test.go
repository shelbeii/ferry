package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/config"
)

func TestComposeSpecAndUnitRender(t *testing.T) {
	dir := t.TempDir()
	composeYAML := `
services:
  api:
    build: ./api
    ports:
      - "127.0.0.1:8080:8080"
      - "9090:9090"
  redis:
    image: redis:7-alpine
`
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := `
version: 1
project: shop
targets:
  prod:
    host: 10.0.0.5
    user: root
apps:
  - name: stack
    type: compose
    compose:
      file: compose.yaml
      profiles: [worker]
      secretsServices: [api]
      oneShotServices: [migrate]
      stopTimeout: 45s
    service:
      env:
        TAG: v1
        ESCAPED: "p$ss"
      secrets: [DB_PASSWORD]
      health: {http: "http://127.0.0.1:8080/health"}
`
	f, err := config.LoadContent([]byte(cfg), filepath.Join(dir, "ferry.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	target, _ := f.Target("prod")
	app := f.App("stack")
	spec, err := Spec(f, target, app)
	if err != nil {
		t.Fatalf("Spec 失败：%v", err)
	}
	if spec.Compose == nil {
		t.Fatalf("spec.Compose 为空")
	}
	if spec.Compose.Project != "shop-stack" || len(spec.Compose.Files) != 1 || spec.Compose.Files[0] != "compose.yaml" {
		t.Fatalf("Compose 基本字段异常：%+v", spec.Compose)
	}
	if len(spec.Compose.AllServices) != 2 || len(spec.Compose.BuildServices) != 1 || spec.Compose.BuildServices[0] != "api" {
		t.Fatalf("Compose 服务解析异常：%+v", spec.Compose)
	}
	if len(spec.Compose.ExposedPorts) != 1 || spec.Compose.ExposedPorts[0] != "0.0.0.0:9090:9090" {
		t.Fatalf("ExposedPorts 异常：%+v", spec.Compose.ExposedPorts)
	}
	if spec.Compose.Env["TAG"] != "v1" || spec.Compose.Env["ESCAPED"] != "p$ss" {
		t.Fatalf("Compose.Env 异常：%+v", spec.Compose.Env)
	}

	u := spec.UnitText
	for _, want := range []string{
		"type=compose composeProject=shop-stack oneShot=migrate",
		"Requires=docker.service",
		"After=network-online.target docker.service",
		"--env-file /opt/shop/apps/stack/running/.ferry-compose.env",
		"-f /opt/shop/apps/stack/running/compose.yaml",
		"-f /opt/shop/apps/stack/running/.ferry-compose.yaml",
		"--profile worker",
		"up --no-build --remove-orphans --no-color",
		"down --remove-orphans --timeout 45",
		"TimeoutStopSec=60",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("单元文件缺少 %q：\n%s", want, u)
		}
	}
	if strings.Contains(u, "DB_PASSWORD") {
		t.Errorf("Compose 单元文件不应包含密钥名或值：\n%s", u)
	}
}
