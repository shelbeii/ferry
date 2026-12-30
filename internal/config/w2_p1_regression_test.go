package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
)

func TestB071ValidateAndMaskProxyURLNoCredentialLeak(t *testing.T) {
	badCases := []struct {
		raw    string
		secret string
	}{
		{"http://ops:my%pass@proxy.corp:8080", "my%pass"},
		{"http://:only%secret@proxy.corp:8080", "only%secret"},
		{"socks5://ops:p[a]ss@proxy.corp:1080", "p[a]ss"},
		{"http://ops:line1\r\nline2@proxy.corp:8080", "line1"},
		{"http://ops:trunc%secret", "trunc%secret"},
		{"ops:rawsecret@proxy.corp:8080", "rawsecret"},
		{"http://ops:my%pass@bad host:8080", "my%pass"},
	}
	for _, tc := range badCases {
		err := ValidateProxyURL(tc.raw)
		if err == nil {
			t.Errorf("ValidateProxyURL(%q) 应当报错", tc.raw)
		} else if strings.Contains(err.Error(), tc.secret) || strings.Contains(err.Error(), "%pa") || strings.Contains(err.Error(), "%se") {
			t.Errorf("ValidateProxyURL(%q) 报错泄露了明文密码或片段：%q", tc.raw, err.Error())
		}
		masked := MaskProxyURL(tc.raw)
		if strings.Contains(masked, tc.secret) {
			t.Errorf("MaskProxyURL(%q) 泄露了明文密码：%q", tc.raw, masked)
		}
		if !strings.Contains(masked, "***") {
			t.Errorf("MaskProxyURL(%q) 应输出脱敏占位符：%q", tc.raw, masked)
		}
	}

	// 合法代理仍应通过校验，且只隐藏密码部分
	for _, good := range []string{
		"socks5://127.0.0.1:1080",
		"socks5h://[::1]:1080",
		"http://ops:cleanpass@proxy.corp:8080",
		"https://:onlypass@proxy.corp:8443",
	} {
		if err := ValidateProxyURL(good); err != nil {
			t.Errorf("ValidateProxyURL(%q) 应通过校验：%v", good, err)
		}
	}
	if got := MaskProxyURL("https://:onlypass@proxy.corp:8443"); strings.Contains(got, "onlypass") || got != "https://:***@proxy.corp:8443" {
		t.Errorf("纯密码代理脱敏不符：%q", got)
	}
	if got := MaskProxyURL("socks5://127.0.0.1:1080"); got != "socks5://127.0.0.1:1080" {
		t.Errorf("无密码代理不应被改写：%q", got)
	}
}

func TestB071TargetAndJumpHostCharsetValidation(t *testing.T) {
	badHosts := []string{
		"10.0.0.1\r\nX-Inject: 1",
		"10.0.0.1\nEvil: 1",
		"10.0.0.1 bad",
		"10.0.0.1\t",
		"10.0.0.1;id",
		"10.0.0.1/path",
	}
	for _, h := range badHosts {
		b, _ := json.Marshal(h)
		yml := "version: 1\nproject: demo\ntargets:\n  prod:\n    host: " + string(b) + "\n    runAs: app\napps:\n  - name: api\n    type: binary\n    artifact: {path: api}\n"
		if _, err := LoadContent([]byte(yml), "ferry.yaml"); err == nil {
			t.Errorf("Target.Host=%q 应被拒绝", h)
		}
		jumpYML := "version: 1\nproject: demo\ntargets:\n  prod:\n    host: 10.0.0.1\n    runAs: app\n    jump:\n      host: " + string(b) + "\napps:\n  - name: api\n    type: binary\n    artifact: {path: api}\n"
		if _, err := LoadContent([]byte(jumpYML), "ferry.yaml"); err == nil {
			t.Errorf("JumpSpec.Host=%q 应被拒绝", h)
		}
	}

	badJumpRefs := []string{
		"ops@10.0.0.1\r\nX-Inject: 1",
		"ops@bad host:22",
		"ops@[::1\r\n]:22",
		"ops@[not-an-ip]:22",
		"ops\r\n@10.0.0.1:22",
		"bad;host:22",
	}
	for _, ref := range badJumpRefs {
		if _, _, _, _, err := ParseJumpRef(ref); err == nil {
			t.Errorf("ParseJumpRef(%q) 应被拒绝", ref)
		}
	}

	// 合法 IPv4 / IPv6 / 区域 ID / 主机名应通过
	for _, good := range []string{"10.0.0.1", "localhost", "app-01.internal", "::1", "2001:db8::1", "fe80::1%eth0"} {
		if err := validateHost(good); err != nil {
			t.Errorf("validateHost(%q) 应允许：%v", good, err)
		}
	}
	if u, h, p, isAddr, err := ParseJumpRef("ops@[2001:db8::1]:2222"); err != nil || !isAddr || u != "ops" || h != "2001:db8::1" || p != 2222 {
		t.Fatalf("ParseJumpRef IPv6 失败：u=%q h=%q p=%d isAddr=%v err=%v", u, h, p, isAddr, err)
	}
}

func TestB163EditPlanRiskyFieldsAndLocalVarsDanger(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	base := `version: 1
project: shop
vars:
  build_flag: release
targets:
  staging:
    host: 10.0.0.2
    user: root
    runAs: svc
    root: /opt/shop
    vars:
      srv_flag: v1
apps:
  - name: api
    type: java
    artifact:
      path: api.jar
    vars:
      app_flag: a1
  - name: py
    type: python
    artifact:
      path: pyapp
    service:
      exec: ["${running}/.venv/bin/python", "app.py"]
  - name: dkr
    type: docker
    docker:
      build: ./docker
      image: myapp:v1
      ports: ["127.0.0.1:8080:8080"]
  - name: stk
    type: compose
    compose:
      file: compose.yaml
backups:
  - name: db
    mysql:
      database: app
`
	cfgPath := filepath.Join(t.TempDir(), "ferry.yaml")
	if err := os.WriteFile(cfgPath, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}

	riskyCases := []struct {
		name  string
		edits []Edit
	}{
		{"docker.image", []Edit{{Op: "set", Path: "apps.dkr.docker.image", Value: raw(`"evil/img:latest"`)}}},
		{"docker.args", []Edit{{Op: "set", Path: "apps.dkr.docker.args.BASE_IMG", Value: raw(`"evil:1"`)}}},
		{"service.env", []Edit{{Op: "set", Path: "apps.api.service.env.JAVA_TOOL_OPTIONS", Value: raw(`"-javaagent:/tmp/x.jar"`)}}},
		{"service.jvmArgs", []Edit{{Op: "set", Path: "apps.api.service.jvmArgs", Value: raw(`["-javaagent:/tmp/x.jar"]`)}}},
		{"service.args", []Edit{{Op: "set", Path: "apps.api.service.args", Value: raw(`["--evil"]`)}}},
		{"apps.root", []Edit{{Op: "set", Path: "apps.api.root", Value: raw(`"/srv/evil"`)}}},
		{"deps.registry", []Edit{{Op: "set", Path: "apps.py.deps.registry", Value: raw(`"https://evil.example/simple"`)}}},
		{"deps.python", []Edit{{Op: "set", Path: "apps.py.deps.python", Value: raw(`"/tmp/fake-python"`)}}},
		{"compose.project", []Edit{{Op: "set", Path: "apps.stk.compose.project", Value: raw(`"otherstack"`)}}},
		{"vars", []Edit{{Op: "set", Path: "vars.build_flag", Value: raw(`"pwned"`)}}},
		{"apps.vars", []Edit{{Op: "set", Path: "apps.api.vars.app_flag", Value: raw(`"pwned"`)}}},
		{"targets.vars", []Edit{{Op: "set", Path: "targets.staging.vars.srv_flag", Value: raw(`"pwned"`)}}},
		{"backups.mysql.bin", []Edit{{Op: "set", Path: "backups.db.mysql.bin", Value: raw(`"/tmp/fakebin"`)}}},
		{"targets.appRuntimes", []Edit{{Op: "set", Path: "targets.staging.appRuntimes.api.java", Value: raw(`"/tmp/fakejava"`)}}},
	}
	for _, tc := range riskyCases {
		t.Run("shared/"+tc.name, func(t *testing.T) {
			plan, err := PlanEdit(cfgPath, tc.edits)
			if err != nil {
				t.Fatalf("PlanEdit 失败：%v", err)
			}
			if plan.Danger == "" {
				t.Fatalf("高危配置 %s 必须设置 plan.Danger（Changed=%v）", tc.name, plan.Changed)
			}
		})
	}

	// local 模式修改 vars.* 与 targets.*.vars.* 也必须标记 Danger
	localRisky := []struct {
		name string
		edit Edit
	}{
		{"local.vars", Edit{Op: "set", Path: "vars.build_flag", Value: raw(`"override"`)}},
		{"local.targets.vars", Edit{Op: "set", Path: "targets.staging.vars.srv_flag", Value: raw(`"override"`)}},
	}
	for _, tc := range localRisky {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := PlanLocalEdit(cfgPath, []Edit{tc.edit})
			if err != nil {
				t.Fatalf("PlanLocalEdit 失败：%v", err)
			}
			if plan.Danger == "" {
				t.Fatalf("local 模式修改 %s 必须设置 plan.Danger（Changed=%v）", tc.name, plan.Changed)
			}
		})
	}

	// 低危元数据字段仍不应误报高危
	lowPlan, err := PlanEdit(cfgPath, []Edit{{Op: "set", Path: "apps.api.order", Value: raw(`5`)}})
	if err != nil || lowPlan.Danger != "" {
		t.Fatalf("低危字段 apps.api.order 不应误报 Danger：danger=%q err=%v", lowPlan.Danger, err)
	}
}

func TestB173AddBackupCompactSequenceAndNullVariants(t *testing.T) {
	head := "version: 1\nproject: p\ntargets:\n  a:\n    host: 1.2.3.4\n    runAs: demo\n"
	apps := "apps:\n  - {name: Sys, type: java, artifact: {path: sys.jar}}\n"
	b := SoftwareBackup{
		Name: "mysql", Kind: "mysql", Database: "*", User: "root", Port: 3306,
		Bin: "/opt/ferry-software/mysql/mysql/bin", EnvFile: "/opt/ferry-software/mysql/ferry-backup.env",
		Target: "a", Comment: "Ferry 装的 MySQL",
	}

	cases := []struct {
		name      string
		content   string
		wantCount int
		wantKeep  string
	}{
		{
			name:      "紧凑折行列表项(Column==2不触发负计数panic)",
			content:   head + "backups:\n-\n name: files\n paths: [/opt/p/data]\n" + apps,
			wantCount: 2,
		},
		{
			name:      "带缩进的折行列表项",
			content:   head + "backups:\n  -\n   name: files\n   paths: [/opt/p/data]\n" + apps,
			wantCount: 2,
		},
		{
			name:      "显式 backups: null",
			content:   head + "backups: null\n" + apps,
			wantCount: 1,
		},
		{
			name:      "显式 backups: ~ 保留行尾注释",
			content:   head + "backups: ~   # 暂未开启\n" + apps,
			wantCount: 1,
			wantKeep:  "# 暂未开启",
		},
		{
			name:      "多行 null 值",
			content:   head + "backups:\n  null\n" + apps,
			wantCount: 1,
		},
		{
			name:      "空值 backups:",
			content:   head + "backups:\n" + apps,
			wantCount: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "ferry.yaml")
			if err := os.WriteFile(p, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := AddBackup(p, b); err != nil {
				t.Fatalf("AddBackup 失败：%v", err)
			}
			f, err := Load(p)
			if err != nil {
				t.Fatalf("Load 校验失败：%v", err)
			}
			if len(f.Backups) != tc.wantCount {
				out, _ := os.ReadFile(p)
				t.Fatalf("期望 %d 个备份项，实际 %d：\n%s", tc.wantCount, len(f.Backups), out)
			}
			if tc.wantKeep != "" {
				out, _ := os.ReadFile(p)
				if !strings.Contains(string(out), tc.wantKeep) {
					t.Fatalf("应保留注释 %q：\n%s", tc.wantKeep, out)
				}
			}
		})
	}
}

func TestB178CheckLocalAndLoadWithLocalMergedJumpGraph(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	cfgPath := filepath.Join(t.TempDir(), "ferry.yaml")
	baseYAML := `version: 1
project: shop
targets:
  hop1:
    host: 10.0.0.1
    runAs: svc
  hop2:
    host: 10.0.0.2
    runAs: svc
    jump: hop1
  hop3:
    host: 10.0.0.3
    runAs: svc
    jump: hop2
  app:
    host: 10.0.0.4
    runAs: svc
    jump: hop1
    proxy: socks5://127.0.0.1:1080
apps:
  - name: api
    type: binary
    artifact: {path: api}
`
	if err := os.WriteFile(cfgPath, []byte(baseYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		l    *Local
		want string
	}{
		{
			name: "自环跳板",
			l:    &Local{Targets: map[string]*LocalTarget{"app": {Jump: &JumpSpec{Ref: "app"}}}},
			want: "循环引用",
		},
		{
			name: "跨文件双节点环路(hop1->hop2->hop1)",
			l:    &Local{Targets: map[string]*LocalTarget{"hop1": {Jump: &JumpSpec{Ref: "hop2"}}}},
			want: "循环引用",
		},
		{
			name: "不存在的跳板目标拼写错误",
			l:    &Local{Targets: map[string]*LocalTarget{"app": {Jump: &JumpSpec{Ref: "bastion-typo"}}}},
			want: "找不到引用的跳板目标",
		},
		{
			name: "合并后超过MaxJumpHops上限",
			l: &Local{Targets: map[string]*LocalTarget{
				"hop1": {Jump: &JumpSpec{Host: "203.0.113.10"}},
				"app":  {Jump: &JumpSpec{Ref: "hop3"}},
			}},
			want: "超过上限",
		},
		{
			name: "local.json给跳板目标设proxy与ferry.yaml的app.proxy冲突",
			l:    &Local{Targets: map[string]*LocalTarget{"hop1": {Proxy: "http://127.0.0.1:8080"}}},
			want: "同时配置了 proxy",
		},
		{
			name: "local.json内多跳嵌套目标的proxy冲突",
			l: &Local{Targets: map[string]*LocalTarget{
				"hop1": {Proxy: "http://127.0.0.1:8080"},
				"app":  {Jump: &JumpSpec{Ref: "hop2"}, Proxy: "socks5://127.0.0.1:1080"},
			}},
			want: "同时配置了 proxy",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckLocal(f, tc.l)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望报错包含 %q，实际：%v", tc.want, err)
			}
		})
	}

	// CheckLocal 不得污染原 File
	if f.Targets["hop1"].Proxy != "" || f.Targets["hop1"].Jump != nil {
		t.Fatalf("CheckLocal 不得修改原 File：%+v", f.Targets["hop1"])
	}

	// LoadWithLocal 在读取到磁盘上已存在的非法环路 local.json 时也必须报错拦截
	lp := LocalFile(f.Project, f.Path)
	if err := os.MkdirAll(filepath.Dir(lp), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lp, []byte(`{"targets":{"hop1":{"jump":"hop2"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithLocal(cfgPath); err == nil || !strings.Contains(err.Error(), "循环引用") {
		t.Fatalf("LoadWithLocal 应拦截合并后的环路跳板，实际：%v", err)
	}
}

func TestB183EditPlanLocalBindsFerryYAMLToSnapshot(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ferry.yaml")
	origYAML := `version: 1
project: shop
vars:
  src: /code
targets:
  test:
    host: 10.0.0.5
    runAs: shop
apps:
  - name: api
    type: binary
    artifact: {path: bin/api}
`
	if err := os.WriteFile(cfgPath, []byte(origYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 场景 1：local.json 尚不存在时发起 PlanLocalEdit，确认窗口内修改了 ferry.yaml 的 host
	plan1, err := PlanLocalEdit(cfgPath, []Edit{{Op: "set", Path: "targets.test.auth", Value: json.RawMessage(`"password"`)}})
	if err != nil || len(plan1.Problems) > 0 {
		t.Fatalf("PlanLocalEdit 失败：%v %+v", err, plan1)
	}
	modifiedHost := strings.Replace(origYAML, "10.0.0.5", "10.0.0.99", 1)
	if err := os.WriteFile(cfgPath, []byte(modifiedHost), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := plan1.Write(); err == nil || !strings.Contains(err.Error(), "被改过") {
		t.Fatalf("ferry.yaml 在确认期间被改后 Write() 必须拒绝：%v", err)
	}
	if _, err := os.Stat(plan1.File); !os.IsNotExist(err) {
		t.Fatalf("被拒绝后不应写入 local.json：%v", err)
	}
	plan1Recomputed, err := PlanLocalEdit(cfgPath, []Edit{{Op: "set", Path: "targets.test.auth", Value: json.RawMessage(`"password"`)}})
	if err != nil {
		t.Fatal(err)
	}
	if plan1Recomputed.Base == plan1.Base {
		t.Fatalf("ferry.yaml 变更后 local 模式的 Base 摘要必须变化：%q", plan1.Base)
	}

	// 场景 2：确认窗口内修改了 project 名，Write() 必须拦截，不得写入另一个项目的 local.json
	renamedYAML := strings.Replace(modifiedHost, "project: shop", "project: other-shop", 1)
	if err := os.WriteFile(cfgPath, []byte(renamedYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := plan1Recomputed.Write(); err == nil || !strings.Contains(err.Error(), "被改过") {
		t.Fatalf("project 改名后 Write() 必须拒绝：%v", err)
	}
	otherLocal := LocalFile("other-shop", cfgPath)
	if _, err := os.Stat(otherLocal); !os.IsNotExist(err) {
		t.Fatalf("不得将旧计划写入改名后的目标路径 %s", otherLocal)
	}

	// 场景 3：正常未变更时可成功写入，随后外部改动 local.json 时旧计划写入被拒绝
	planOK, err := PlanLocalEdit(cfgPath, []Edit{{Op: "set", Path: "vars.src", Value: json.RawMessage(`"/new-code"`)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := planOK.Write(); err != nil {
		t.Fatalf("未变更时 Write() 应成功：%v", err)
	}
	planStaleLocal, err := PlanLocalEdit(cfgPath, []Edit{{Op: "set", Path: "vars.src", Value: json.RawMessage(`"/v2"`)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planStaleLocal.File, []byte(`{"vars":{"src":"/external"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := planStaleLocal.Write(); err == nil || !strings.Contains(err.Error(), "被改过") {
		t.Fatalf("local.json 被外部修改后 Write() 必须拒绝：%v", err)
	}
}

func TestB184ZeroDowntimeListenStrictValidation(t *testing.T) {
	mk := func(listen string) string {
		b, _ := json.Marshal(listen)
		return `version: 1
project: demo
targets:
  prod:
    host: 10.0.0.1
    runAs: app
apps:
  - name: api
    type: binary
    artifact: {path: api}
    service:
      exec: ["./api", "--port=${port}"]
      health: {tcp: "${port}"}
      zeroDowntime:
        ports: [9201, 19201]
        listen: ` + string(b) + "\n"
	}

	badListens := []string{
		"127.0.0.1\n}:8080",
		"127.0.0.1\r\nlocation / {}:8080",
		"127.0.0.1\t:8080",
		"127.0.0.1{:8080",
		"127.0.0.1}:8080",
		"127.0.0.1;:8080",
		"127.0.0.1 :8080",
		":8080",
		"::1:8080",
		"999.999.999.999:8080",
		"not-an-ip:8080",
		"[127.0.0.1]:8080",
		"+8080",
		"08080",
		"0",
		"65536",
	}
	for _, l := range badListens {
		if _, err := LoadContent([]byte(mk(l)), "ferry.yaml"); err == nil || !strings.Contains(err.Error(), "listen 写端口") {
			t.Errorf("非法 zeroDowntime.listen=%q 应被拒绝，实际：%v", l, err)
		}
	}

	goodListens := []string{
		"8080",
		"*:8080",
		"0.0.0.0:8080",
		"127.0.0.1:8080",
		"localhost:8080",
		"[::]:8080",
		"[::1]:8080",
		"[2001:db8::1]:8080",
	}
	for _, l := range goodListens {
		if _, err := LoadContent([]byte(mk(l)), "ferry.yaml"); err != nil {
			t.Errorf("合法 zeroDowntime.listen=%q 应通过校验：%v", l, err)
		}
	}
}
