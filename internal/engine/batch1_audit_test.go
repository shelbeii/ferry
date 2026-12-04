package engine

import (
	"strings"
	"testing"
)

func TestDockerPlatformExpansionInSpec(t *testing.T) {
	f := loadTestConfig(t, `
version: 1
project: shop
vars:
  arch: arm64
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
      platform: linux/${arch}
`)
	tgt, _ := f.Target("prod")
	spec, err := Spec(f, tgt, f.App("api"))
	if err != nil {
		t.Fatalf("Spec 失败：%v", err)
	}
	if spec.Docker == nil || spec.Docker.Platform != "linux/arm64" {
		t.Fatalf("docker.platform 变量未展开：%+v", spec.Docker)
	}
	if got := dockerPlatformArch(spec.Docker.Platform, "amd64"); got != "arm64" {
		t.Fatalf("dockerPlatformArch 应返回 arm64，实际 %q", got)
	}

	badF := loadTestConfig(t, `
version: 1
project: shop
vars:
  plat: windows/amd64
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
      platform: ${plat}
`)
	badT, _ := badF.Target("prod")
	if _, err := Spec(badF, badT, badF.App("api")); err == nil || !strings.Contains(err.Error(), "docker.platform") {
		t.Fatalf("展开后非法的 docker.platform 应报错，实际：%v", err)
	}
}

func TestDialOptionsPropagatesProxyToLeafJumpAndDotTarget(t *testing.T) {
	f := loadTestConfig(t, `
version: 1
project: shop
targets:
  bastion.prod:
    host: 10.0.0.10
    port: 2222
    user: ops
    sudo: true
    runAs: svc
    root: /opt/shop
  mid:
    host: 10.0.0.20
    port: 2223
    user: miduser
    sudo: true
    runAs: svc
    root: /opt/shop
    jump: bastion.prod
  prod:
    host: 10.0.0.30
    user: root
    runAs: svc
    root: /opt/shop
    jump: mid
    proxy: socks5://127.0.0.1:1080
apps:
  - name: api
    type: binary
    artifact: { path: ./app }
    service: { exec: ["./app"] }
`)
	e := &Engine{File: f}
	prod, _ := f.Target("prod")
	opts := e.dialOptions(prod, e.credentials(prod))
	if opts.ProxyURL != "" {
		t.Fatalf("有跳板机时目标自身 ProxyURL 应清空并透传至首跳，实际：%q", opts.ProxyURL)
	}
	if opts.Jump == nil || opts.Jump.Host != "10.0.0.20" || opts.Jump.Port != 2223 || opts.Jump.ProxyURL != "" {
		t.Fatalf("中间跳配置异常：%+v", opts.Jump)
	}
	leaf := opts.Jump.Jump
	if leaf == nil || leaf.Host != "10.0.0.10" || leaf.Port != 2222 || leaf.User != "ops" {
		t.Fatalf("含点号目标名 bastion.prod 未按目标配置解析：%+v", leaf)
	}
	if leaf.ProxyURL != "socks5://127.0.0.1:1080" {
		t.Fatalf("首跳应继承目标 proxy，实际：%q", leaf.ProxyURL)
	}
	if desc := targetConnDesc(prod); !strings.Contains(desc, "代理 socks5://127.0.0.1:1080 → 跳板机 mid") {
		t.Fatalf("连接描述未体现代理到跳板机顺序：%q", desc)
	}
}
