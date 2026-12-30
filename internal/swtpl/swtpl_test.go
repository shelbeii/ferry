package swtpl

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuiltinTemplates(t *testing.T) {
	list := Builtin()
	ids := map[string]bool{}
	for _, tp := range list {
		ids[tp.ID] = true
	}
	for _, id := range []string{"nacos", "sentinel", "mysql", "redis", "mariadb", "postgresql", "minio", "nginx", "zlmediakit"} {
		if !ids[id] {
			t.Errorf("缺少内置模板 %s", id)
		}
	}
}

func TestValidateProtoSets(t *testing.T) {
	base := "id: x\nname: X\nparams:\n  - {key: port, type: port, default: \"1\"%s}\n  - {key: password, type: password}\n" +
		"variants:\n  - user: x\n    system: {dnf: [x]}\n    steps:\n      - {run: \"true\"%s}\n    service: {exec: /x, ready: {port: \"${port}\"}}\n"
	cases := map[string][2]string{
		"udp 端口":       {", proto: udp", ""},
		"tcp 和 udp":    {", proto: both", ""},
		"sets 写参数名":    {"", ", sets: password"},
		"proto 不认识":    {", proto: sctp", ""},
		"sets 写了没有的参数": {"", ", sets: secret"},
	}
	for what, c := range cases {
		_, err := Parse([]byte(fmt.Sprintf(base, c[0], c[1])))
		bad := strings.Contains(what, "不认识") || strings.Contains(what, "没有")
		if (err != nil) != bad {
			t.Errorf("%s：%v", what, err)
		}
	}
	p := Param{Proto: "both"}
	if !p.TCP() || !p.UDP() || (&Param{}).UDP() || (&Param{Proto: "udp"}).TCP() {
		t.Error("TCP / UDP")
	}
}

func TestExpand(t *testing.T) {
	vs := Vars{"port": "8848", "public": "true", "private": "false", "password": "pw", "dir": "/opt/x"}
	cases := map[string]string{
		"${dir}/a:${port}":                    "/opt/x/a:8848",
		"${port+1000}":                        "9848",
		"${public?0.0.0.0|127.0.0.1}":         "0.0.0.0",
		"${private?0.0.0.0|127.0.0.1}":        "127.0.0.1",
		"${public?BY '${password}';|}":        "BY 'pw';",
		"${private?BY '${password}';|}":       "",
		"-Dx=$${SENTINEL_PASSWORD} ${port}":   "-Dx=${SENTINEL_PASSWORD} 8848",
		"for d in $d $(ls); do echo $p; done": "for d in $d $(ls); do echo $p; done",
	}
	for in, want := range cases {
		got, err := vs.Expand(in)
		if err != nil || got != want {
			t.Errorf("%q → %q（%v），期望 %q", in, got, err, want)
		}
	}
	if _, err := vs.Expand("${nope}"); err == nil {
		t.Error("没有的变量应当报错")
	}
	if r, _ := vs.Expand("${random:12}"); len(r) != 12 {
		t.Errorf("random：%q", r)
	}
	if !vs.Cond("public") || vs.Cond("!public") || !vs.Cond("") || vs.Cond("private") {
		t.Error("Cond 不对")
	}
}

func TestPick(t *testing.T) {
	var redis *Template
	for _, tp := range Builtin() {
		if tp.ID == "redis" {
			redis = tp
		}
	}
	rocky := OS{ID: "rocky", Like: []string{"rhel", "centos", "fedora"}, Pretty: "Rocky Linux 9"}
	ubuntu := OS{ID: "ubuntu", Like: []string{"debian"}, Pretty: "Ubuntu 24.04"}
	alpine := OS{ID: "alpine", Pretty: "Alpine Linux"}
	if i, err := redis.Pick(rocky, "amd64", -1); err != nil || !strings.HasPrefix(redis.Variants[i].System.DNF[0], "redis|") {
		t.Errorf("rocky：%d %v", i, err)
	}
	if i, err := redis.Pick(ubuntu, "arm64", -1); err != nil || redis.Variants[i].System.APT[0] != "redis-server" {
		t.Errorf("ubuntu：%d %v", i, err)
	}
	if _, err := redis.Pick(alpine, "amd64", -1); err == nil || !strings.Contains(err.Error(), "Alpine") {
		t.Errorf("alpine 应当没有装法：%v", err)
	}
	mysql, _ := Find(t.TempDir(), "mysql")
	if _, err := mysql.Pick(rocky, "arm64", -1); err == nil {
		t.Error("MySQL 不支持 arm64")
	}
}

func TestMatchFile(t *testing.T) {
	p := &Package{File: "mysql-${version}-linux-glibc2.17-x86_64-minimal.tar.xz"}
	if v, ok := p.MatchFile("mysql-8.4.10-linux-glibc2.17-x86_64-minimal.tar.xz"); !ok || v != "8.4.10" {
		t.Errorf("%q %v", v, ok)
	}
	if _, ok := p.MatchFile("mysql-8.4.10-linux-glibc2.28-aarch64.tar.xz"); ok {
		t.Error("arm 包不应匹配")
	}
	if FormatOf("", "a.TGZ") != "tar.gz" || FormatOf("", "minio") != "binary" || FormatOf("zip", "x") != "zip" ||
		FormatOf("", "a.tar.bz2") != "tar.bz2" || FormatOf("", "a.tar.zst") != "tar.zst" || FormatOf("", "a.tar") != "tar" ||
		FormatOf("", "foo.rpm") != "rpm" || FormatOf("", "foo.deb") != "deb" {
		t.Error("FormatOf 不对")
	}
	zlm := &Package{File: "zlmediakit-centos7-x86_64-${version}.tar.gz"}
	for _, version := range []string{"fcb2889", "master+fcb2889", "1.0.0"} {
		if got, ok := zlm.MatchFile("zlmediakit-centos7-x86_64-" + version + ".tar.gz"); !ok || got != version {
			t.Errorf("源码版本 %q 未被识别：%q %v", version, got, ok)
		}
	}
	for _, name := range []string{"zlmediakit-centos7-x86_64-.tar.gz", "zlmediakit-centos7-x86_64-../../other.tar.gz"} {
		if _, ok := zlm.MatchFile(name); ok {
			t.Errorf("不应匹配无效安装包名 %q", name)
		}
	}
}

func TestUserTemplates(t *testing.T) {
	dir := t.TempDir()
	src := []byte(`id: myapp
name: 我的服务
category: 自定义
params:
  - {key: port, label: 端口, type: port, default: "9000"}
variants:
  - label: 导入的程序
    user: myapp
    package: {format: binary, into: myapp}
    service:
      exec: ${dir}/myapp --port ${port}
      ready: {port: "${port}"}
`)
	if _, err := Save(dir, src); err != nil {
		t.Fatal(err)
	}
	// 覆盖内置的 redis
	b, _ := BuiltinSource("redis")
	os.WriteFile(filepath.Join(dir, "redis.yaml"), b, 0o644)
	// 坏的模板：变量没定义
	os.WriteFile(filepath.Join(dir, "bad.yaml"), []byte("id: bad\nname: x\nvariants:\n  - label: x\n    user: u\n    package: {format: binary}\n    service: {exec: \"${nope}\", ready: {port: \"1\"}}\n"), 0o644)
	list, errs := All(dir)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "nope") {
		t.Errorf("errs：%v", errs)
	}
	found := map[string]*Template{}
	for _, tp := range list {
		found[tp.ID] = tp
	}
	if found["myapp"] == nil || found["myapp"].Builtin || !found["redis"].Overrides || found["nacos"] == nil || !found["nacos"].Builtin {
		t.Errorf("列表不对：%v", found)
	}
	if err := Delete(dir, "nacos"); err == nil {
		t.Error("内置模板不能删")
	}
	if err := Delete(dir, "myapp"); err != nil {
		t.Error(err)
	}
	// 未知字段
	if _, err := Parse([]byte("id: x\nname: x\nfoo: 1\n")); err == nil {
		t.Error("未知字段应当报错")
	}
}

// 随机串太长：模板通不过检查，展开时也报错（不会一下子用掉大量内存）
func TestRandomLimit(t *testing.T) {
	tpl := "id: x\nname: X\nvariants:\n  - user: x\n    system: {dnf: [x]}\n    files: [{path: '${dir}/a', content: '%s'}]\n    service: {exec: /x, ready: {port: '1'}}\n"
	if _, err := Parse([]byte(fmt.Sprintf(tpl, "${random:24}"))); err != nil {
		t.Errorf("正常长度：%v", err)
	}
	for _, bad := range []string{"${random:99999999999}", "${base64random:0}", "${random:x}"} {
		if _, err := Parse([]byte(fmt.Sprintf(tpl, bad))); err == nil || !strings.Contains(err.Error(), "长度") {
			t.Errorf("%s 应当拒绝：%v", bad, err)
		}
		if _, err := (Vars{}).Expand(bad); err == nil {
			t.Errorf("%s 展开时应当报错", bad)
		}
	}
}

// 展开总长度超过 4MB 时报错防耗尽内存；含 ${...} 或 |/} 的密码不会触发二次展开或损坏。
func TestExpandBomb(t *testing.T) {
	vs := Vars{"a": strings.Repeat("x", 100*1024)}
	if _, err := vs.Expand(strings.Repeat("${a}", 50)); err == nil || !strings.Contains(err.Error(), "太长") {
		t.Errorf("超长模板展开应报错：%v", err)
	}
	// 含 ${...}、|、} 的合法密码值不得二次展开或破坏外层三元表达式
	pw := "P@ss${123}|}${password}"
	got, err := (Vars{"public": "true", "password": pw}).Expand("${public?BY '${password}';|}")
	if err != nil || got != "BY '"+pw+"';" {
		t.Fatalf("含特殊字符密码不应被二次展开破坏：got=%q err=%v", got, err)
	}
}

func TestValidateCustomModesAndRoot(t *testing.T) {
	// 无端口 process 模式应通过
	processTpl := `id: worker
name: Worker
variants:
  - label: 导入
    user: worker
    package: {format: binary, into: worker}
    service:
      exec: ${dir}/worker
      ready: {mode: process, stable: 5}
`
	if _, err := Parse([]byte(processTpl)); err != nil {
		t.Fatalf("process 模式应通过：%v", err)
	}
	// 默认禁止 root，显式 allowRoot 才允许
	rootDenied := `id: sysagent
name: SysAgent
variants:
  - label: 导入
    user: root
    package: {format: binary}
    service:
      exec: ${dir}/sysagent
      ready: {mode: process}
`
	if _, err := Parse([]byte(rootDenied)); err == nil {
		t.Fatalf("未声明 allowRoot 时应拒绝 root 用户")
	}
	rootAllowed := strings.Replace(rootDenied, "exec: ${dir}/sysagent", "exec: ${dir}/sysagent\n      allowRoot: true\n      type: forking\n      keepOnFail: true", 1)
	if _, err := Parse([]byte(rootAllowed)); err != nil {
		t.Fatalf("声明 allowRoot 后应允许 root：%v", err)
	}
}

func TestValidateRejectsPrivilegedExecPrefix(t *testing.T) {
	tplFor := func(exec string, allowRoot bool) []byte {
		ar := ""
		if allowRoot {
			ar = "\n      allowRoot: true"
		}
		return []byte(fmt.Sprintf(`id: myapp
name: MyApp
variants:
  - label: 导入
    user: myapp
    package: {format: binary, into: myapp}
    service:
      exec: %s%s
      ready: {mode: process}
`, exec, ar))
	}
	denied := []string{
		`"+${dir}/myapp"`,
		`"!${dir}/myapp"`,
		`"!!${dir}/myapp"`,
		`"-+${dir}/myapp"`,
		`"@:+${dir}/myapp"`,
		`":!${dir}/myapp"`,
		`"-@!!${dir}/myapp"`,
		`"+ ${dir}/myapp"`,
		`'+"${dir}/myapp"'`,
		`'"+${dir}/myapp"'`,
		`'"!${dir}/myapp"'`,
		`"'!!/usr/bin/myapp'"`,
		`"  +${dir}/myapp"`,
	}
	for _, ex := range denied {
		if _, err := Parse(tplFor(ex, false)); err == nil || !strings.Contains(err.Error(), "特权前缀") {
			t.Errorf("未声明 allowRoot 时必须拒绝 %s：%v", ex, err)
		}
	}
	allowedNonRoot := []string{
		`"${dir}/myapp"`,
		`"/opt/my+app/bin/server --flag !value +opt"`,
		`"-${dir}/myapp"`,
		`"@${dir}/myapp"`,
		`":${dir}/myapp"`,
	}
	for _, ex := range allowedNonRoot {
		if _, err := Parse(tplFor(ex, false)); err != nil {
			t.Errorf("合法非特权启动命令 %s 不应被拒绝：%v", ex, err)
		}
	}
	for _, ex := range []string{`"+${dir}/myapp"`, `"!${dir}/myapp"`, `"!!${dir}/myapp"`} {
		if _, err := Parse(tplFor(ex, true)); err != nil {
			t.Errorf("显式声明 allowRoot: true 时应允许 %s：%v", ex, err)
		}
	}
}

func TestValidatePackageStripBounds(t *testing.T) {
	tplFor := func(strip int) []byte {
		return []byte(fmt.Sprintf(`id: pkgapp
name: PkgApp
variants:
  - label: 包
    user: pkgapp
    package: {format: tar.gz, strip: %d}
    service:
      exec: ${dir}/pkgapp
      ready: {mode: process}
`, strip))
	}
	for _, bad := range []int{-1, -10, maxPackageStrip + 1, 100} {
		if _, err := Parse(tplFor(bad)); err == nil || !strings.Contains(err.Error(), "package.strip") {
			t.Errorf("strip=%d 应当被拒绝：%v", bad, err)
		}
	}
	for _, ok := range []int{0, 1, 2, maxPackageStrip} {
		if _, err := Parse(tplFor(ok)); err != nil {
			t.Errorf("strip=%d 应当通过：%v", ok, err)
		}
	}
}

func TestValidateNestedTernaryAndConfigsHostingIf(t *testing.T) {
	// 1. 嵌套三元外层条件拼写错误（带内层 ${...}）
	badNestedOuter := `id: dbapp
name: DBApp
params:
  - {key: port, type: port, default: "3306"}
  - {key: public, type: bool}
  - {key: account, type: account, default: "root"}
  - {key: password, type: password}
variants:
  - user: dbapp
    package: {format: binary}
    files:
      - path: ${dir}/init.sql
        content: "${pubilc?CREATE USER '${account}'@'%' IDENTIFIED BY '${password}';|}"
    service: {exec: "${dir}/dbapp", ready: {port: "${port}"}}
`
	if _, err := Parse([]byte(badNestedOuter)); err == nil || !strings.Contains(err.Error(), "pubilc") {
		t.Fatalf("嵌套三元外层拼写错误变量必须被拒绝：%v", err)
	}
	// 修正拼写后应通过
	goodNested := strings.ReplaceAll(badNestedOuter, "pubilc", "public")
	if _, err := Parse([]byte(goodNested)); err != nil {
		t.Fatalf("正确嵌套三元应当通过：%v", err)
	}

	// 2. 多层嵌套三元内层条件 / 分支变量 / 转义 $${...}
	for name, expr := range map[string]string{
		"内层条件拼写错":  "${public?${innerTypo?${account}|}|}",
		"假分支拼写错":   "${public?${account}|${branchTypo}}",
		"含转义外层拼写错": "${pubilc?prefix $${NOT_A_VAR}|fallback}",
	} {
		yml := strings.ReplaceAll(goodNested, "${public?CREATE USER '${account}'@'%' IDENTIFIED BY '${password}';|}", expr)
		if _, err := Parse([]byte(yml)); err == nil {
			t.Errorf("%s (%s) 应当报错", name, expr)
		}
	}
	escapedOK := strings.ReplaceAll(goodNested, "${public?CREATE USER '${account}'@'%' IDENTIFIED BY '${password}';|}", "${public?prefix $${NOT_A_VAR} ${account}|fallback}")
	if _, err := Parse([]byte(escapedOK)); err != nil {
		t.Fatalf("含转义 $${...} 的合法嵌套三元应当通过：%v", err)
	}

	// 3. Configs[i].Path 引用未定义变量
	badConfig := `id: cfgapp
name: CfgApp
variants:
  - user: cfgapp
    package: {format: binary}
    configs:
      - {label: 主配置, path: "${typoDir}/app.conf"}
    service: {exec: "${dir}/cfgapp", ready: {mode: process}}
`
	if _, err := Parse([]byte(badConfig)); err == nil || !strings.Contains(err.Error(), "typoDir") {
		t.Fatalf("configs.path 未定义变量应被拒绝：%v", err)
	}

	// 4. Hosting 各字段引用未定义变量
	for _, field := range []string{"binary", "config", "prefix", "sites"} {
		h := map[string]string{
			"binary": "/usr/sbin/nginx",
			"config": "${dir}/nginx.conf",
			"prefix": "${dir}",
			"sites":  "${dir}/sites",
		}
		h[field] = "${bad_" + field + "}/x"
		badHosting := fmt.Sprintf(`id: nginx
name: Nginx
variants:
  - user: nginx
    package: {format: binary}
    hosting:
      binary: "%s"
      config: "%s"
      prefix: "%s"
      sites: "%s"
    service: {exec: "/usr/sbin/nginx", ready: {mode: process}}
`, h["binary"], h["config"], h["prefix"], h["sites"])
		if _, err := Parse([]byte(badHosting)); err == nil || !strings.Contains(err.Error(), "bad_"+field) {
			t.Errorf("hosting.%s 未定义变量应被拒绝：%v", field, err)
		}
	}

	// 5. File.If / Step.If 引用未定义变量或非法条件
	for _, badIf := range []string{"pubilc", "!pubilc", "!", "${public}"} {
		badFileIf := fmt.Sprintf(`id: iffile
name: IfFile
params:
  - {key: public, type: bool}
variants:
  - user: iffile
    package: {format: binary}
    files:
      - {path: "${dir}/a.conf", content: "ok", if: %q}
    service: {exec: "${dir}/iffile", ready: {mode: process}}
`, badIf)
		if _, err := Parse([]byte(badFileIf)); err == nil {
			t.Errorf("file.if=%q 应当被拒绝", badIf)
		}
		badStepIf := fmt.Sprintf(`id: ifstep
name: IfStep
params:
  - {key: public, type: bool}
variants:
  - user: ifstep
    package: {format: binary}
    steps:
      - {run: "true", if: %q}
    service: {exec: "${dir}/ifstep", ready: {mode: process}}
`, badIf)
		if _, err := Parse([]byte(badStepIf)); err == nil {
			t.Errorf("step.if=%q 应当被拒绝", badIf)
		}
	}
	goodIf := `id: goodif
name: GoodIf
params:
  - {key: public, type: bool}
variants:
  - user: goodif
    package: {format: binary}
    files:
      - {path: "${dir}/a.conf", content: "ok", if: "!public"}
    steps:
      - {run: "true", if: "public"}
    service: {exec: "${dir}/goodif", ready: {mode: process}}
`
	if _, err := Parse([]byte(goodIf)); err != nil {
		t.Fatalf("合法 file.if / step.if 应当通过：%v", err)
	}

	// 6. Expand 对未定义三元条件与加法操作数应报错
	vs := Vars{"account": "root"}
	if _, err := vs.Expand("${pubilc?${account}|none}"); err == nil || !strings.Contains(err.Error(), "没有变量") {
		t.Fatalf("Expand 遇到未定义三元条件变量应报错：%v", err)
	}
	if _, err := vs.Expand("${typoPort+1000}"); err == nil || !strings.Contains(err.Error(), "没有变量") {
		t.Fatalf("Expand 遇到未定义加法变量应报错：%v", err)
	}
}

func TestYamlAndYmlCoexistence(t *testing.T) {
	makeTpl := func(id, name string) []byte {
		return []byte(fmt.Sprintf(`id: %s
name: %s
category: 自定义
variants:
  - label: 导入
    user: app
    package: {format: binary, into: app}
    service: {exec: "${dir}/app", ready: {mode: process}}
`, id, name))
	}

	// 1. 已有 <id>.yml，调用 Save 写入 <id>.yaml 并清理旧 <id>.yml
	dir := t.TempDir()
	ymlPath := filepath.Join(dir, "myapp.yml")
	yamlPath := filepath.Join(dir, "myapp.yaml")
	if err := os.WriteFile(ymlPath, makeTpl("myapp", "旧版YML"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := Find(dir, "myapp"); err != nil || got.Name != "旧版YML" {
		t.Fatalf("初始应加载 .yml：%v %+v", err, got)
	}
	if _, err := Save(dir, makeTpl("myapp", "新版YAML")); err != nil {
		t.Fatalf("Save 失败：%v", err)
	}
	if _, err := os.Stat(ymlPath); !os.IsNotExist(err) {
		t.Fatalf("Save 后旧的 .yml 应被删除：err=%v", err)
	}
	if got, err := Find(dir, "myapp"); err != nil || got.Name != "新版YAML" || got.File != yamlPath {
		t.Fatalf("Save 后 Find 应返回新版 .yaml：err=%v got=%+v", err, got)
	}

	// 2. .yaml 与 .yml 手动并存时，All/Find 必须以 .yaml 优先，不被字典序靠后的 .yml 覆盖
	if err := os.WriteFile(ymlPath, makeTpl("myapp", "过期YML"), 0o644); err != nil {
		t.Fatal(err)
	}
	list, errs := All(dir)
	if len(errs) != 0 {
		t.Fatalf("并存时不应有解析错误：%v", errs)
	}
	var found *Template
	for _, tp := range list {
		if tp.ID == "myapp" {
			found = tp
		}
	}
	if found == nil || found.Name != "新版YAML" || found.File != yamlPath {
		t.Fatalf("All 应优先选用 .yaml：%+v", found)
	}

	// 3. 覆盖内置模板且 .yaml/.yml 并存时，Overrides 标志保持为 true 且 .yaml 优先
	redisSrc, err := BuiltinSource("redis")
	if err != nil {
		t.Fatal(err)
	}
	redisYAML := strings.Replace(string(redisSrc), "name: Redis", "name: RedisYAML", 1)
	redisYML := strings.Replace(string(redisSrc), "name: Redis", "name: RedisYML", 1)
	if err := os.WriteFile(filepath.Join(dir, "redis.yaml"), []byte(redisYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "redis.yml"), []byte(redisYML), 0o644); err != nil {
		t.Fatal(err)
	}
	gotRedis, err := Find(dir, "redis")
	if err != nil || gotRedis.Name != "RedisYAML" || !gotRedis.Overrides || gotRedis.Builtin {
		t.Fatalf("覆盖内置模板并存时应保留 Overrides 且 .yaml 优先：err=%v got=%+v", err, gotRedis)
	}

	// 4. Delete 必须一次删净并存的 .yaml 与 .yml
	if err := Delete(dir, "myapp"); err != nil {
		t.Fatalf("Delete 失败：%v", err)
	}
	for _, p := range []string{yamlPath, ymlPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("Delete 后 %s 仍残留：err=%v", filepath.Base(p), err)
		}
	}
	if _, err := Find(dir, "myapp"); err == nil {
		t.Fatal("Delete 后不应再查到 myapp")
	}

	// 5. 仅存在 .yml 时 Delete 也能正常删除
	onlyYML := filepath.Join(dir, "onlyyml.yml")
	if err := os.WriteFile(onlyYML, makeTpl("onlyyml", "仅YML"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Delete(dir, "onlyyml"); err != nil {
		t.Fatalf("删除单个 .yml 失败：%v", err)
	}
	if _, err := os.Stat(onlyYML); !os.IsNotExist(err) {
		t.Fatalf("onlyyml.yml 应已删除：err=%v", err)
	}
}
