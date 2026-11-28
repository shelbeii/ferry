package artifact

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAnalyzeComposeAndBindMountRules(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("compose.yaml", `
services:
  api:
    build:
      context: ./api
      dockerfile: Dockerfile.prod
      target: runtime
      args:
        - VERSION=1.0
    ports:
      - "127.0.0.1:8080:8080"
      - "9090:9090"
    volumes:
      - "${data}/uploads:/uploads"
      - "./conf/app.yaml:/app/app.yaml:ro"
  db:
    image: postgres:16-alpine
    volumes:
      - pgdata:/var/lib/postgresql/data
      - /var/log/pg:/var/log/pg
    ports:
      - target: 5432
        published: "5432"
        host_ip: 127.0.0.1
volumes:
  pgdata:
`)
	write("compose.prod.yaml", `
services:
  api:
    image: registry.example.com/demo/api:v1
`)
	write("conf/app.yaml", "debug: false\n")

	// 未将 ./conf/app.yaml 纳入 artifact.files 时必须拒绝
	if _, err := AnalyzeCompose(dir, []string{"compose.yaml"}, nil); err == nil || !strings.Contains(err.Error(), "artifact.files") {
		t.Fatalf("未纳入 artifact.files 的相对路径挂载应报错，got: %v", err)
	}

	// 将 ./conf/app.yaml 纳入 artifact.files 后通过
	res, err := AnalyzeCompose(dir, []string{"compose.yaml", "compose.prod.yaml"}, []ExtraFile{
		{Local: filepath.Join(dir, "conf/app.yaml"), To: "conf/app.yaml"},
	})
	if err != nil {
		t.Fatalf("合法 compose 解析失败：%v", err)
	}
	if len(res.AllServices) != 2 || res.AllServices[0] != "api" || res.AllServices[1] != "db" {
		t.Fatalf("AllServices 异常：%v", res.AllServices)
	}
	if len(res.BuildServices) != 1 {
		t.Fatalf("BuildServices 应有 1 个：%+v", res.BuildServices)
	}
	bs := res.BuildServices[0]
	if bs.Name != "api" || bs.Target != "runtime" || bs.Args["VERSION"] != "1.0" || bs.Image != "registry.example.com/demo/api:v1" {
		t.Fatalf("BuildService 合并异常：%+v", bs)
	}
	if !strings.HasSuffix(filepath.ToSlash(bs.ContextDir), "/api") || !strings.HasSuffix(filepath.ToSlash(bs.Dockerfile), "/api/Dockerfile.prod") {
		t.Fatalf("路径解析异常：%+v", bs)
	}
	if len(res.ExposedPorts) != 1 || res.ExposedPorts[0] != "0.0.0.0:9090:9090" {
		t.Fatalf("ExposedPorts 应只包含非回环 9090：%v", res.ExposedPorts)
	}

	// 逃逸项目目录的 ../ 挂载必须拒绝
	write("escape.yaml", `
services:
  bad:
    image: alpine
    volumes:
      - "../outside:/data"
`)
	if _, err := AnalyzeCompose(dir, []string{"escape.yaml"}, nil); err == nil || !strings.Contains(err.Error(), "超出了项目目录") {
		t.Fatalf("逃逸项目目录的挂载应被拒绝，got: %v", err)
	}

	// 打包 compose bundle 并核验内容
	bundle := filepath.Join(t.TempDir(), "stack.compose.tar.gz")
	n, size, err := PackComposeBundle(res.Files, bundle)
	if err != nil || n != 2 || size <= 0 {
		t.Fatalf("PackComposeBundle 失败：n=%d size=%d err=%v", n, size, err)
	}
	f, err := os.Open(bundle)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	var names []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if len(names) != 2 || names[0] != "compose.yaml" || names[1] != "compose.prod.yaml" {
		t.Fatalf("bundle 内容异常：%v", names)
	}
}
