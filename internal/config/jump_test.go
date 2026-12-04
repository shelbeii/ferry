package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestJumpAndProxyConfigValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ferry.yaml")

	// 1. 合法：目标引用跳板机 + 内联对象跳板机 + 代理
	validYAML := `version: 1
project: demo
targets:
  bastion:
    host: 203.0.113.10
    user: ops
    runAs: app
    proxy: socks5://user:s3cr3t@127.0.0.1:1080
  prod:
    host: 10.0.1.20
    user: deployer
    sudo: true
    runAs: app
    jump: bastion
  stage:
    host: 10.0.2.30
    user: deployer
    sudo: true
    runAs: app
    jump:
      host: 203.0.113.11
      port: 2222
      user: ops
      hostKey: SHA256:abcdef123456
apps:
  - name: api
    type: binary
    artifact:
      path: api
`
	f, err := LoadContent([]byte(validYAML), cfgPath)
	if err != nil {
		t.Fatalf("合法 jump/proxy 配置应通过校验: %v", err)
	}
	if f.Targets["prod"].Jump == nil || f.Targets["prod"].Jump.Ref != "bastion" {
		t.Fatalf("prod jump 应为 Ref=bastion: %+v", f.Targets["prod"].Jump)
	}
	if f.Targets["stage"].Jump == nil || f.Targets["stage"].Jump.Host != "203.0.113.11" || f.Targets["stage"].Jump.Port != 2222 {
		t.Fatalf("stage inline jump 解析错误: %+v", f.Targets["stage"].Jump)
	}
	if masked := MaskProxyURL(f.Targets["bastion"].Proxy); strings.Contains(masked, "s3cr3t") || !strings.Contains(masked, "***") {
		t.Fatalf("MaskProxyURL 未正确隐藏密码: %q", masked)
	}

	// 2. 循环引用检测
	cycleYAML := `version: 1
project: demo
targets:
  a:
    host: 10.0.0.1
    runAs: app
    jump: b
  b:
    host: 10.0.0.2
    runAs: app
    jump: a
apps:
  - name: api
    type: binary
    artifact:
      path: api
`
	if _, err := LoadContent([]byte(cycleYAML), cfgPath); err == nil || !strings.Contains(err.Error(), "循环引用") {
		t.Fatalf("跳板机循环引用应被拦截: %v", err)
	}

	// 3. 超过 3 跳上限检测
	tooDeepYAML := `version: 1
project: demo
targets:
  prod:
    host: 10.0.0.9
    runAs: app
    jump: ops@h1:22,ops@h2:22,ops@h3:22,ops@h4:22
apps:
  - name: api
    type: binary
    artifact:
      path: api
`
	if _, err := LoadContent([]byte(tooDeepYAML), cfgPath); err == nil || !strings.Contains(err.Error(), "最多支持 3 跳") {
		t.Fatalf("超过 3 跳应被拦截: %v", err)
	}

	// 4. 非法代理协议
	if err := ValidateProxyURL("ftp://127.0.0.1:21"); err == nil {
		t.Fatal("ftp 代理协议应被拦截")
	}

	// 5. LocalTarget 覆盖 proxy 与 jump
	f.ApplyLocal(&Local{
		Targets: map[string]*LocalTarget{
			"prod": {
				Proxy: "http://127.0.0.1:7890",
				Jump:  &JumpSpec{Ref: "ops@198.51.100.1:2222"},
			},
		},
	})
	if f.Targets["prod"].Proxy != "http://127.0.0.1:7890" || f.Targets["prod"].Jump.Ref != "ops@198.51.100.1:2222" {
		t.Fatalf("ApplyLocal 未覆盖 proxy/jump: proxy=%q jump=%+v", f.Targets["prod"].Proxy, f.Targets["prod"].Jump)
	}
}
