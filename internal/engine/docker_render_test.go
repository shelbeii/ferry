package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
)

func loadTestConfig(t *testing.T, yml string) *config.File {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "ferry.yaml")
	if err := os.WriteFile(p, []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(p)
	if err != nil {
		t.Fatalf("Load 失败：%v", err)
	}
	return f
}

func TestDockerUnitRenderBasicAndSecrets(t *testing.T) {
	f := loadTestConfig(t, `
version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
    user: root
    root: /opt/shop
apps:
  - name: api
    type: docker
    docker:
      image: nginx:1.27-alpine
      ports: ["8080:80", "0.0.0.0:9090:9090"]
      volumes: ["${data}/uploads:/app/uploads:rw"]
      extraHosts: ["host.docker.internal:host-gateway"]
      user: "1000:1000"
      entrypoint: ["/bin/sh", "-c"]
      command: ["exec app"]
      stopTimeout: 45s
      logMaxSize: 50m
      run: ["--memory=512m"]
    service:
      envFile: ["/etc/shop/api.env"]
      env:
        APP_ENV: prod
        PUBLIC_URL: "https://example.com"
      secrets:
        - name: DB_PASS
        - name: JWT_KEY
          optional: true
      health:
        http: http://127.0.0.1:8080/health
`)
	tgt, _ := f.Target("prod")
	app := f.App("api")
	spec, err := Spec(f, tgt, app)
	if err != nil {
		t.Fatalf("Spec 失败：%v", err)
	}
	if spec.Type != proto.TypeDocker || spec.Docker == nil {
		t.Fatalf("DockerSpec 未生成：%+v", spec)
	}
	if spec.Docker.Container != "shop-api" || !spec.Docker.ExposeWarn {
		t.Fatalf("DockerSpec 字段错误：%+v", spec.Docker)
	}
	if spec.User != "" {
		t.Fatalf("未设置 runAs 时容器应用 User 应为空，实际 %q", spec.User)
	}
	u := spec.UnitText
	mustHave := []string{
		"After=network-online.target docker.service",
		"Requires=docker.service",
		"EnvironmentFile=/opt/shop/apps/api/running/.ferry-image.env",
		"EnvironmentFile=/opt/shop/apps/api/running/.ferry-secrets.env",
		`Environment="APP_ENV=prod"`,
		"ExecStartPre=-/usr/bin/env docker rm -f shop-api",
		"--label dev.ferry.managed=true",
		"--label dev.ferry.project=shop",
		"--label dev.ferry.app=api",
		"--label dev.ferry.target=prod",
		"--label dev.ferry.unit=shop-api.service",
		"--log-driver json-file --log-opt max-size=50m --log-opt max-file=3",
		"-p 127.0.0.1:8080:80",
		"-p 0.0.0.0:9090:9090",
		"-v /opt/shop/apps/api/data/uploads:/app/uploads:rw",
		"--add-host host.docker.internal:host-gateway",
		"--user 1000:1000",
		"--entrypoint /bin/sh",
		"--env-file /etc/shop/api.env",
		"-e APP_ENV",
		"-e DB_PASS",
		"-e JWT_KEY",
		"-e PUBLIC_URL",
		"--memory=512m ${FERRY_IMAGE} -c \"exec app\"",
		"ExecStop=-/usr/bin/env docker stop -t 45 shop-api",
		"ExecStopPost=-/usr/bin/env docker rm -f shop-api",
		"TimeoutStopSec=60",
	}
	for _, sub := range mustHave {
		if !strings.Contains(u, sub) {
			t.Errorf("UnitText 缺少 %q\n---\n%s", sub, u)
		}
	}
	// 不得包含 User=、不得把 env 值或 secret 值写进 docker run 命令行、不得用 journald 驱动
	for _, forbid := range []string{"\nUser=", "-e APP_ENV=", "-e DB_PASS=", "--log-driver journald", "--log-driver=journald"} {
		if strings.Contains(u, forbid) {
			t.Errorf("UnitText 不应包含 %q\n---\n%s", forbid, u)
		}
	}
	// 确认 --env-file 位于 -e 之前（保证 envFile < env < secrets 优先级）
	if strings.Index(u, "--env-file /etc/shop/api.env") > strings.Index(u, "-e APP_ENV") {
		t.Errorf("--env-file 应在 -e 之前：\n%s", u)
	}
}

func TestDockerZeroDowntimeAndUnitDiff(t *testing.T) {
	f := loadTestConfig(t, `
version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: svc
    root: /opt/shop
apps:
  - name: api
    type: docker
    docker:
      image: myapp:v1
      ports: ["127.0.0.1:${port}:8080"]
    service:
      zeroDowntime:
        ports: [18081, 18082]
        listen: "8080"
        drain: 5s
      health:
        http: http://127.0.0.1:${port}/health
`)
	tgt, _ := f.Target("prod")
	app := f.App("api")
	spec, err := Spec(f, tgt, app)
	if err != nil {
		t.Fatalf("Spec 失败：%v", err)
	}
	if spec.ZD == nil {
		t.Fatal("预期生成 ZD 规格")
	}
	aUnit, bUnit := spec.ZD.Slots[0].UnitText, spec.ZD.Slots[1].UnitText
	if !strings.Contains(aUnit, "--name shop-api-a") || !strings.Contains(aUnit, "-p 127.0.0.1:18081:8080") || !strings.Contains(aUnit, "slots/a/.ferry-image.env") {
		t.Errorf("槽位 a 单元异常：\n%s", aUnit)
	}
	if !strings.Contains(bUnit, "--name shop-api-b") || !strings.Contains(bUnit, "-p 127.0.0.1:18082:8080") || !strings.Contains(bUnit, "slots/b/.ferry-image.env") {
		t.Errorf("槽位 b 单元异常：\n%s", bUnit)
	}
	// bridge 模式不得自动注入 SERVER_PORT / PORT 干扰容器内部端口
	if strings.Contains(aUnit, `Environment="PORT=`) || strings.Contains(aUnit, `Environment="SERVER_PORT=`) {
		t.Errorf("bridge 模式下 ZD 不应自动注入 PORT/SERVER_PORT：\n%s", aUnit)
	}
	// 槽位 b 与槽位 a 对比 unitDiff 必须无差异
	if diff := unitDiff(bUnit, aUnit, spec.ZD); len(diff) > 0 {
		t.Errorf("ZD 槽位 b 与 a 归一化对比不应有差异：%v", diff)
	}
}

func TestDockerJobAndHTTPSUpstream(t *testing.T) {
	f := loadTestConfig(t, `
version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: svc
    root: /opt/shop
apps:
  - name: api
    type: docker
    docker:
      image: myapp:v1
      ports: ["8080:8080"]
    https:
      domains: [api.example.com]
      email: ops@example.com
  - name: cleanup
    type: docker
    docker:
      image: myapp:v1
      command: ["cleanup"]
    job:
      schedule: "daily"
      timeout: 15m
`)
	tgt, _ := f.Target("prod")
	apiSpec, err := Spec(f, tgt, f.App("api"))
	if err != nil {
		t.Fatalf("api Spec 失败：%v", err)
	}
	if apiSpec.HTTPS == nil || apiSpec.HTTPS.Upstream != "127.0.0.1:8080" {
		t.Fatalf("Docker HTTPS 上游应自动推断为 127.0.0.1:8080，实际 %+v", apiSpec.HTTPS)
	}
	jobSpec, err := Spec(f, tgt, f.App("cleanup"))
	if err != nil {
		t.Fatalf("job Spec 失败：%v", err)
	}
	if !strings.Contains(jobSpec.UnitText, "Type=oneshot") || !strings.Contains(jobSpec.UnitText, "TimeoutStartSec=900") ||
		!strings.Contains(jobSpec.UnitText, "ExecStopPost=-/usr/bin/env docker rm -f shop-cleanup") ||
		strings.Contains(jobSpec.UnitText, "[Install]") {
		t.Errorf("Docker Job 单元异常：\n%s", jobSpec.UnitText)
	}
}
