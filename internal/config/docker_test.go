package config

import (
	"strings"
	"testing"
)

func loadDockerYAML(t *testing.T, yml string) (*File, error) {
	t.Helper()
	return LoadContent([]byte(yml), "/tmp/ferry.yaml")
}

func TestDockerConfigDefaultsAndNormalization(t *testing.T) {
	yml := `
version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
apps:
  - name: OrderApi
    type: docker
    docker:
      build: .
      ports:
        - "8080:8080"
        - "0.0.0.0:9090:9090/udp"
        - "[::1]:8081:8081"
      volumes:
        - "${data}/uploads:/app/uploads"
        - "${running}/config/app.yaml:/app/app.yaml:ro"
        - "pgdata:/var/lib/postgresql/data:z"
      extraHosts:
        - "host.docker.internal:host-gateway"
      run: ["--memory=1g", "--cpus=1"]
    artifact:
      files:
        - from: deploy/app.yaml
          to: config/app.yaml
    service:
      env:
        APP_ENV: prod
      secrets:
        - DB_PASSWORD
      health:
        http: http://127.0.0.1:8080/health
`
	f, err := loadDockerYAML(t, yml)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	a := f.App("OrderApi")
	if a == nil || a.Docker == nil {
		t.Fatalf("app not loaded")
	}
	if a.Service.Unit != "shop-orderapi.service" {
		t.Fatalf("unit = %q", a.Service.Unit)
	}
	if a.ContainerName() != "shop-orderapi" {
		t.Fatalf("container = %q", a.ContainerName())
	}
	if a.Docker.TransferOr() != "save" {
		t.Fatalf("transfer = %q, want save", a.Docker.TransferOr())
	}
	if a.Docker.Ports[0] != "127.0.0.1:8080:8080" {
		t.Fatalf("ports[0] = %q, want 127.0.0.1:8080:8080", a.Docker.Ports[0])
	}
	if a.Docker.Ports[1] != "0.0.0.0:9090:9090/udp" {
		t.Fatalf("ports[1] = %q", a.Docker.Ports[1])
	}
	if a.Docker.Ports[2] != "[::1]:8081:8081" {
		t.Fatalf("ports[2] = %q", a.Docker.Ports[2])
	}
	if a.RequiresTargetRunAs() {
		t.Fatalf("plain docker app should not require target runAs")
	}
}

func TestDockerConfigImageOnlyDefaultsToRegistry(t *testing.T) {
	yml := `
version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
apps:
  - name: web
    type: docker
    docker:
      image: nginx:1.27-alpine
      ports: ["8080:80"]
    https:
      domains: [app.example.com]
      nginxInstance: shared
`
	f, err := loadDockerYAML(t, yml)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	a := f.App("web")
	if a.Docker.TransferOr() != "registry" {
		t.Fatalf("transfer = %q, want registry", a.Docker.TransferOr())
	}
	if a.Docker.NeedsLocalDocker() {
		t.Fatalf("image-only registry app should not need local docker")
	}
	if got := DockerHTTPSUpstream(a); got != "127.0.0.1:8080" {
		t.Fatalf("upstream = %q, want 127.0.0.1:8080", got)
	}
}

func TestDockerConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		yml  string
		want string
	}{
		{
			name: "missing build and image",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker: {}
`,
			want: "docker.build 和 docker.image 至少填写一个",
		},
		{
			name: "build with registry requires image",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      build: .
      transfer: registry
`,
			want: "必须填写 docker.image",
		},
		{
			name: "conflicting run flags",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      image: alpine:3.20
      run: ["--restart=always"]
`,
			want: "不能写 --restart",
		},
		{
			name: "detach short combined flag",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      image: alpine:3.20
      run: ["-dt"]
`,
			want: "不能包含 -d/-i/-t",
		},
		{
			name: "reserved label in run",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      image: alpine:3.20
      run: ["--label", "dev.ferry.managed=false"]
`,
			want: "不能覆盖保留标签",
		},
		{
			name: "volume secrets forbidden",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      image: alpine:3.20
      volumes: ["${running}/.ferry-secrets.env:/app/s:ro"]
`,
			want: "不能直接挂载 Ferry 应用密钥文件",
		},
		{
			name: "envFile optional dash rejected",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      image: alpine:3.20
    service:
      envFile: -/etc/api/api.env
`,
			want: "不支持 - 前缀",
		},
		{
			name: "reserved FERRY_IMAGE env",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      image: alpine:3.20
    service:
      env: { FERRY_IMAGE: foo }
`,
			want: "FERRY_IMAGE 是 Ferry 保留变量名",
		},
		{
			name: "zeroDowntime requires slot port",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      image: alpine:3.20
      ports: ["127.0.0.1:8080:8080"]
    service:
      zeroDowntime:
        ports: [9201, 19201]
`,
			want: "不能绑定固定宿主机端口",
		},
		{
			name: "standalone https requires runAs",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      image: alpine:3.20
      ports: ["127.0.0.1:8080:8080"]
    https:
      domains: [api.example.com]
`,
			want: "没有运行用户",
		},
		{
			name: "host network with ports rejected",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      image: alpine:3.20
      network: host
      ports: ["8080:8080"]
`,
			want: "docker.network: host 时不能同时设置 docker.ports",
		},
		{
			name: "container extra file reserved name",
			yml: `
version: 1
project: shop
targets: { prod: { host: 10.0.0.1 } }
apps:
  - name: api
    type: docker
    docker:
      image: alpine:3.20
    artifact:
      files:
        - from: foo.env
          to: .ferry-image.env
`,
			want: ".ferry-image.env 是 Ferry 自己用的名字",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadDockerYAML(t, tc.yml)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestDockerZeroDowntimeAndComposeValid(t *testing.T) {
	yml := `
version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
    runAs: demo
apps:
  - name: api
    type: docker
    docker:
      build: .
      ports: ["${port}:8080"]
    service:
      zeroDowntime:
        ports: [9201, 19201]
        listen: 127.0.0.1:8080
      health:
        http: "http://127.0.0.1:${port}/health"
  - name: stack
    type: compose
    compose:
      file: [compose.yaml, compose.prod.yaml]
      oneShotServices: [migrate]
      secretsServices: [web, worker]
    service:
      secrets: [DB_PASSWORD]
      health:
        tcp: 127.0.0.1:3000
`
	f, err := loadDockerYAML(t, yml)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := f.App("api").Docker.Ports[0]; got != "127.0.0.1:${port}:8080" {
		t.Fatalf("zd port = %q", got)
	}
	if got := f.App("stack").ComposeProjectName(); got != "shop-stack" {
		t.Fatalf("compose project = %q", got)
	}
}
