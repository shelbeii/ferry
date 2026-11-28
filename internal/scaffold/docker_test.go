package scaffold

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/config"
)

func TestDetectDockerAndCompose(t *testing.T) {
	t.Run("standalone Dockerfile", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "my-worker")
		write(t, dir, "Dockerfile", "FROM alpine:3.20\nEXPOSE 8080/tcp 9090/udp\nCMD [\"/bin/sh\"]\n")
		d, err := Detect(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Apps) != 1 {
			t.Fatalf("应识别 1 个应用：%+v", d.Apps)
		}
		a := d.Apps[0]
		if a.Type != "docker" || a.DockerBuild != "." || a.Port != 8080 || len(a.DockerPorts) != 1 || a.DockerPorts[0] != "127.0.0.1:8080:8080" {
			t.Fatalf("docker 识别异常：%+v", a)
		}
		if !strings.Contains(strings.Join(a.Notes, "\n"), ".dockerignore") {
			t.Errorf("缺少 .dockerignore 提示：%+v", a.Notes)
		}
	})

	t.Run("native project with Dockerfile keeps native primary", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "go.mod", "module example.com/svc\n")
		write(t, dir, "main.go", "package main\nfunc main(){}\n")
		write(t, dir, "Dockerfile", "FROM golang:1.24\nEXPOSE 8080\n")
		write(t, dir, "docker-compose.yml", "services:\n  db:\n    image: postgres:16\n")
		d, err := Detect(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Apps) != 1 {
			t.Fatalf("不应被根 compose 干扰：%+v", d.Apps)
		}
		a := d.Apps[0]
		if a.Type != "binary" || !a.HasDockerfile {
			t.Fatalf("应保持原生 binary 并标记 HasDockerfile：%+v", a)
		}
		if !strings.Contains(strings.Join(a.Notes, "\n"), "Dockerfile") {
			t.Errorf("应附带可切到 docker 的提示：%+v", a.Notes)
		}
	})

	t.Run("compose stack with build subdir", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "my-stack")
		write(t, dir, "compose.yaml", "services:\n  api:\n    build: ./api\n")
		write(t, dir, "api/Dockerfile", "FROM alpine:3.20\nEXPOSE 8000\n")
		d, err := Detect(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Apps) != 1 {
			t.Fatalf("应识别为单个 compose 栈：%+v", d.Apps)
		}
		a := d.Apps[0]
		if a.Type != "compose" || len(a.ComposeFiles) != 1 || a.ComposeFiles[0] != "compose.yaml" {
			t.Fatalf("compose 识别异常：%+v", a)
		}
	})
}

func TestGenerateDockerAndComposeValid(t *testing.T) {
	dir := t.TempDir()
	spec := Spec{
		ProjectDir: dir,
		Project:    "demo",
		Targets:    []TargetSpec{{Name: "prod", Host: "10.0.0.5", User: "root", Root: "/opt/demo"}},
		Apps: []AppSpec{
			{
				Name:           "api",
				Type:           "docker",
				DockerBuild:    ".",
				DockerTransfer: "save",
				DockerPorts:    []string{"127.0.0.1:8080:8080"},
				DockerVolumes:  []string{"${data}:/data"},
				ServiceEnv:     map[string]string{"APP_ENV": "prod"},
				Port:           8080,
				Health:         "tcp",
				Files:          []FileSpec{{From: "config.yaml", To: "config.yaml"}},
			},
			{
				Name:         "stack",
				Type:         "compose",
				ComposeFiles: []string{"compose.yaml"},
				Port:         9000,
				Health:       "http",
				HealthURL:    "http://127.0.0.1:9000/health",
			},
		},
	}
	cfgPath := filepath.Join(dir, "ferry.yaml")
	text, err := Generate(spec, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	f, err := config.LoadContent([]byte(text), cfgPath)
	if err != nil {
		t.Fatalf("生成的容器配置校验失败：%v\n%s", err, text)
	}
	api := f.App("api")
	if api == nil || api.Docker == nil || api.Docker.Build != "." || len(api.Docker.Ports) != 1 || api.Docker.Ports[0] != "127.0.0.1:8080:8080" ||
		api.Service.Env["APP_ENV"] != "prod" || api.Service.Health.TCP != "127.0.0.1:8080" || len(api.Artifact.Files) != 1 {
		t.Fatalf("docker 应用解析异常：%+v\n%s", api, text)
	}
	stack := f.App("stack")
	if stack == nil || stack.Compose == nil || len(stack.Compose.File) != 1 || stack.Compose.File[0] != "compose.yaml" ||
		stack.Service.Health.HTTP != "http://127.0.0.1:9000/health" {
		t.Fatalf("compose 应用解析异常：%+v\n%s", stack, text)
	}
}

func TestCheckAIAppsDockerAndCompose(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "Dockerfile", "FROM alpine\n")
	write(t, dir, "compose.yaml", "services: {}\n")
	probs := checkAIApps(dir, []aiApp{
		{Name: "api", Type: "docker", Workdir: ".", DockerBuild: ".", Reason: "Dockerfile"},
		{Name: "redis", Type: "docker", Workdir: ".", DockerImage: "redis:7-alpine", Reason: "image"},
		{Name: "stack", Type: "compose", Workdir: ".", ComposeFiles: []string{"compose.yaml"}, Reason: "compose"},
	})
	if len(probs) != 0 {
		t.Fatalf("合法的 docker/compose AI 识别结果不应报错：%v", probs)
	}
	bad := checkAIApps(dir, []aiApp{
		{Name: "empty-docker", Type: "docker", Workdir: "."},
		{Name: "missing-compose", Type: "compose", Workdir: ".", ComposeFiles: []string{"no-such.yaml"}},
	})
	if len(bad) != 2 {
		t.Fatalf("应报 2 个错误：%v", bad)
	}
}
