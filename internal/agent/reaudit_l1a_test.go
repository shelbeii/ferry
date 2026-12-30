package agent

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

// R29 [B151]: pl.EnvRaw=true 必须按原始值直接编码，原样保留首尾带引号的密码（如 "Pass123!"）；
// 同时 parseSystemdEnvValue 双引号分支不得将 \n/\r/\t 展开为控制字符，避免二次保存触发 hasControlChar。
func TestR29EnvRawPreservesQuotedPasswordAndNoControlCharExpansion(t *testing.T) {
	plRaw := &proto.SoftwarePlan{
		Name:   "minio",
		EnvRaw: true,
		Env: map[string]string{
			"MINIO_ROOT_PASSWORD": `"Pass123!"`,
			"JSON_CFG":            `{"secret":"v1"}`,
			"LITERAL_ESC":         `line1\nline2\tend\r`,
			"TRAIL_BS":            `abc\`,
		},
	}
	encoded := formatPlanSwEnv(plRaw)
	parsed := parseSwEnvContent(string(encoded))
	for k, want := range plRaw.Env {
		got := parsed[k]
		if got != want {
			t.Errorf("EnvRaw=true 键 %s 往返失真：got=%q want=%q\nencoded:\n%s", k, got, want, string(encoded))
		}
		if hasControlChar(got) {
			t.Errorf("EnvRaw=true 键 %s 解析结果不得含控制字符：%q", k, got)
		}
	}

	// 兼容旧版 engine（EnvRaw=false）：已预编码双引号值仍按 formatInstallSwEnv 解码
	plLegacy := &proto.SoftwarePlan{
		Name:   "minio",
		EnvRaw: false,
		Env: map[string]string{
			"PRE_QUOTED": `"a\"b"`,
			"RAW_BS":     `end\`,
		},
	}
	legacyParsed := parseSwEnvContent(string(formatPlanSwEnv(plLegacy)))
	if legacyParsed["PRE_QUOTED"] != `a"b` || legacyParsed["RAW_BS"] != `end\` {
		t.Fatalf("EnvRaw=false 旧版兼容解析异常：%#v", legacyParsed)
	}

	// parseSystemdEnvValue 与 systemd env-file.c 一致：双引号内 \n/\r/\t 不展开为 0x0a/0x0d/0x09，
	// 仅展开 \" -> "、\\ -> \ 与 \x -> x，绝不注入控制字符导致 swservice 二次保存失败。
	cases := []struct {
		raw  string
		want string
	}{
		{raw: `"hello\nworld\t1\r"`, want: "hellonworldt1r"},
		{raw: `"hello\\nworld\\t1"`, want: `hello\nworld\t1`},
		{raw: `"\"Pass123!\""`, want: `"Pass123!"`},
		{raw: `"a\\b\"c\$d"`, want: `a\b"c$d`},
	}
	for _, tc := range cases {
		got := parseSystemdEnvValue(tc.raw)
		if got != tc.want {
			t.Errorf("parseSystemdEnvValue(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if hasControlChar(got) {
			t.Errorf("parseSystemdEnvValue(%q) 注入了控制字符：%q", tc.raw, got)
		}
	}
}

// R14 [B143]: 受管软件环境变量文件路径与名称校验、root 独占写入/读取/删除，以及 softwareconfig 敏感路径拦截。
func TestR14ManagedSwEnvPathAndSensitiveConfigBlocking(t *testing.T) {
	f := newFake(t)
	ferryDir := filepath.Join(t.TempDir(), "ferry")
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{FerryDir: ferryDir}}

	// 1. swUnitText 必须将 EnvironmentFile 指向 <ferryDir>/software/env/<name>.env（脱离非 root 安装目录）
	pl := &proto.SoftwarePlan{
		Name: "minio", Title: "MinIO", Version: "1.0", Dir: "/opt/ferry-software/minio", User: "minio",
		Exec: "/opt/ferry-software/minio/minio server /opt/ferry-software/minio/data",
		Env:  map[string]string{"MINIO_ROOT_PASSWORD": `"Pass123!"`},
	}
	unit := a.swUnitText(pl)
	wantEnv := filepath.ToSlash(a.swEnvPath("minio"))
	if !strings.Contains(unit, "EnvironmentFile="+wantEnv+"\n") {
		t.Fatalf("swUnitText 应写入 root 独占 env 路径 %s：\n%s", wantEnv, unit)
	}
	if strings.Contains(unit, "/opt/ferry-software/minio/ferry.env") {
		t.Fatalf("swUnitText 不得再指向安装目录内 ferry.env：\n%s", unit)
	}

	// 2. 写入/读取/删除与名称穿越防护
	if err := a.writeManagedSwEnv("../escape", []byte("A=1\n")); err == nil {
		t.Fatal("非法软件名称（路径穿越）必须被拒绝")
	}
	if err := a.writeManagedSwEnv("minio", formatSwEnvContent(pl.Env)); err != nil {
		t.Fatalf("writeManagedSwEnv 失败：%v", err)
	}
	gotBytes, err := a.readManagedSwEnvBytes("minio")
	if err != nil {
		t.Fatalf("readManagedSwEnvBytes 失败：%v", err)
	}
	parsed := parseSwEnvContent(string(gotBytes))
	if parsed["MINIO_ROOT_PASSWORD"] != `"Pass123!"` {
		t.Fatalf("受管 env 内容不对：%#v", parsed)
	}
	if err := a.removeManagedSwEnv("minio"); err != nil {
		t.Fatalf("removeManagedSwEnv 失败：%v", err)
	}
	if _, err := os.Stat(a.swEnvPath("minio")); !os.IsNotExist(err) {
		t.Fatalf("删除后受管 env 文件应不存在：%v", err)
	}

	// 3. unitReferencesLegacySwEnv 与 rewriteUnitLegacySwEnv
	legacyUnit := ManagedMarker + "\n[Service]\nEnvironmentFile=/opt/ferry-software/minio/ferry.env\nExecStart=/bin/true\n"
	if !unitReferencesLegacySwEnv(legacyUnit, "/opt/ferry-software/minio") {
		t.Fatal("应识别引用旧版 ferry.env 的单元")
	}
	rewritten, changed := rewriteUnitLegacySwEnv(legacyUnit, "/opt/ferry-software/minio", a.swEnvPath("minio"))
	if !changed || unitReferencesLegacySwEnv(rewritten, "/opt/ferry-software/minio") || !strings.Contains(rewritten, "EnvironmentFile="+wantEnv+"\n") {
		t.Fatalf("rewriteUnitLegacySwEnv 结果异常：changed=%v\n%s", changed, rewritten)
	}

	// 4. softwareconfig 必须拦截 <ferryDir>/software/env、<ferryDir>/backup-env 以及旧版 ferry.env / ferry-backup.env
	for _, dir := range []string{
		a.swEnvDir(),
		filepath.Join(ferryDir, "backup-env"),
		"/usr/local/lib/ferry/software/env",
		"/usr/local/lib/ferry/backup-env",
	} {
		if !isSensitiveConfigDir(dir, "minio") {
			t.Errorf("isSensitiveConfigDir 必须拒绝敏感目录：%s", dir)
		}
	}
	for _, file := range []string{
		a.swEnvPath("minio"),
		filepath.Join(ferryDir, "backup-env", "mysql.env"),
		"/opt/ferry-software/minio/ferry.env",
		"/etc/ferry-backup.env",
		"/opt/custom/ferry-backup.env",
	} {
		if !isSensitiveConfigFile(file) {
			t.Errorf("isSensitiveConfigFile 必须拒绝敏感文件：%s", file)
		}
	}
	// 普通非敏感环境文件不应误杀
	if isSensitiveConfigFile("/etc/redis-6380.conf") || isSensitiveConfigFile("/opt/myapp/config/app.env") {
		t.Fatal("普通非敏感配置不应被误判为敏感文件")
	}

	// 5. discoverConfigs 绝不把 <ferryDir>/software/env/<name>.env 或旧版 <in.Dir>/ferry.env 暴露给通用软件配置编辑接口
	instDir := t.TempDir()
	confFile := filepath.Join(instDir, "minio.conf")
	os.WriteFile(confFile, []byte("port=9000\n"), 0o644)
	os.WriteFile(swEnvFile(instDir), []byte("MINIO_ROOT_PASSWORD=secret\n"), 0o600)
	if err := a.writeManagedSwEnv("minio", []byte("MINIO_ROOT_PASSWORD=secret\n")); err != nil {
		t.Fatal(err)
	}
	f.shellOut = map[string]string{
		"systemctl show -p ExecStart -p EnvironmentFiles --no-pager 'ferry-minio.service'": "EnvironmentFiles=" + filepath.ToSlash(a.swEnvPath("minio")) + " " + filepath.ToSlash(swEnvFile(instDir)) + "\n",
	}
	itMinio := proto.Software{Kind: "minio", Instance: "minio", Unit: "ferry-minio.service", Dir: instDir, Via: "systemd", Manager: "Ferry"}
	inMinio := &proto.SoftwareInstance{
		Name: "minio", Kind: "minio", Dir: instDir, Unit: "ferry-minio.service",
		Configs: []proto.SoftwareConfigFile{{Path: confFile, Label: "主配置"}},
	}
	rep := a.discoverConfigs(itMinio, inMinio)
	for _, cf := range rep.Files {
		if strings.HasSuffix(filepath.ToSlash(cf.Path), "/ferry.env") || strings.Contains(filepath.ToSlash(cf.Path), "/software/env/") {
			t.Fatalf("discoverConfigs 绝不能暴露敏感软件环境变量文件：%s", cf.Path)
		}
	}
}

// R53 [B152]: 可信 systemd 直接位于 /etc 下的非敏感自定义配置仅放行精确单文件根（绝不放行 /etc 整目录或 /etc/shadow、/etc/passwd）；
// 非 root 独立进程默认 umask 0002 的 UPG 0775 目录允许，共享组 0775 与世界可写 0777 仍严格拒绝。
func TestR53TrustedEtcSingleFileRootAndUPG0775(t *testing.T) {
	f, a, _ := configFixture(t)

	// 1. 真实 /etc 路径上的 configAllowedRoots 策略校验（全平台可运行）
	itSystemd := proto.Software{Kind: "redis", Unit: "redis-6380.service", PID: 55, Via: "systemd"}
	rootsCustom := a.configAllowedRoots(itSystemd, nil, proto.SoftwareConfigFile{Path: "/etc/redis-6380.conf", Source: "startup"})
	hasSingleFile := false
	for _, r := range rootsCustom {
		clean := filepath.ToSlash(filepath.Clean(r))
		if clean == "/etc" {
			t.Fatalf("绝不能将整个 /etc 目录加入允许根：%v", rootsCustom)
		}
		if clean == "/etc/redis-6380.conf" {
			hasSingleFile = true
		}
	}
	if !hasSingleFile {
		t.Fatalf("可信 systemd 直接位于 /etc 下的自定义配置应放行精确单文件根：%v", rootsCustom)
	}

	// EnvironmentFiles 中非敏感 /etc/redis-6380.env 也应放行精确单文件根
	rootsEnv := a.configAllowedRoots(itSystemd, nil, proto.SoftwareConfigFile{Path: "/etc/redis-6380.env", Source: "environment"})
	hasEnvSingle := false
	for _, r := range rootsEnv {
		clean := filepath.ToSlash(filepath.Clean(r))
		if clean == "/etc" {
			t.Fatalf("EnvironmentFiles 绝不能放行整个 /etc 目录：%v", rootsEnv)
		}
		if clean == "/etc/redis-6380.env" {
			hasEnvSingle = true
		}
	}
	if !hasEnvSingle {
		t.Fatalf("可信 systemd 的非敏感 /etc/*.env 应放行精确单文件根：%v", rootsEnv)
	}

	// /etc/shadow、/etc/passwd、/etc/ferry-backup.env 必须始终被阻断
	for _, secret := range []string{"/etc/shadow", "/etc/passwd", "/etc/sudoers", "/etc/ferry-backup.env"} {
		roots := a.configAllowedRoots(itSystemd, nil, proto.SoftwareConfigFile{Path: secret, Source: "startup"})
		for _, r := range roots {
			clean := filepath.ToSlash(filepath.Clean(r))
			if clean == secret || clean == "/etc" {
				t.Fatalf("敏感文件 %s 不得进入允许根：%v", secret, roots)
			}
		}
	}

	// 无 systemd 单元的独立进程或手工关联不得放行 /etc/redis-6380.conf
	itStandalone := proto.Software{Kind: "redis", PID: 88, Via: "process"}
	for _, tc := range []struct {
		it  proto.Software
		src string
	}{
		{itStandalone, "startup"},
		{itSystemd, "manual"},
	} {
		roots := a.configAllowedRoots(tc.it, nil, proto.SoftwareConfigFile{Path: "/etc/redis-6380.conf", Source: tc.src})
		for _, r := range roots {
			clean := filepath.ToSlash(filepath.Clean(r))
			if clean == "/etc/redis-6380.conf" || clean == "/etc" {
				t.Fatalf("非可信来源（unit=%q source=%q）不得放行 /etc/redis-6380.conf：%v", tc.it.Unit, tc.src, roots)
			}
		}
	}

	// 2. 端到端发现与读取：以临时目录模拟 /etc，验证 /etc/redis-6380.conf 可发现且仅放行单文件根，同目录 /etc/shadow、/etc/passwd、/etc/other.conf 仍被拒绝
	fakeEtc := t.TempDir()
	oldEtc := etcConfigDir
	etcConfigDir = fakeEtc
	defer func() { etcConfigDir = oldEtc }()

	customConf := filepath.Join(fakeEtc, "redis-6380.conf")
	otherConf := filepath.Join(fakeEtc, "other.conf")
	shadowFile := filepath.Join(fakeEtc, "shadow")
	passwdFile := filepath.Join(fakeEtc, "passwd")
	os.WriteFile(customConf, []byte("port 6380\n"), 0o644)
	os.WriteFile(otherConf, []byte("secret=1\n"), 0o644)
	os.WriteFile(shadowFile, []byte("root:*:0\n"), 0o600)
	os.WriteFile(passwdFile, []byte("root:x:0:0\n"), 0o644)

	rootsEndToEnd := a.configAllowedRoots(itSystemd, nil, proto.SoftwareConfigFile{Path: customConf, Source: "startup"})
	if _, _, _, err := resolveConfigWithinRoots(customConf, rootsEndToEnd); err != nil {
		t.Fatalf("自定义单文件根 %s 应通过校验：%v", customConf, err)
	}
	if _, _, _, err := resolveConfigWithinRoots(otherConf, rootsEndToEnd); err == nil {
		t.Fatal("单文件根绝不能越界访问同目录下其他文件 other.conf")
	}
	if _, _, _, err := resolveConfigWithinRoots(shadowFile, rootsEndToEnd); err == nil {
		t.Fatal("shadow 必须始终被拒绝")
	}
	if _, _, _, err := resolveConfigWithinRoots(passwdFile, rootsEndToEnd); err == nil {
		t.Fatal("passwd 必须始终被拒绝")
	}
	if runtime.GOOS != "windows" {
		f.shellOut = map[string]string{
			"systemctl show -p ExecStart -p EnvironmentFiles --no-pager 'redis-6380.service'": "ExecStart={ path=/usr/bin/redis-server ; argv[]=/usr/bin/redis-server " + customConf + " ; ignore_errors=no ; }\nEnvironmentFiles=" + shadowFile + " " + passwdFile + "\n",
		}
		rep := a.discoverConfigs(itSystemd, nil)
		foundCustom := false
		for _, cf := range rep.Files {
			if cf.Path == customConf {
				foundCustom = true
			}
			if cf.Path == shadowFile || cf.Path == passwdFile {
				t.Fatalf("敏感文件绝不能出现在配置列表中：%s", cf.Path)
			}
		}
		if !foundCustom {
			t.Fatalf("systemd ExecStart 指向的 %s 应出现在配置列表中：%+v", customConf, rep.Files)
		}
	}

	// 3. UPG 解析器单元测试：覆盖标准 UPG、自身在成员列表、共享附加成员、共享主组（users）、非主组、重复 GID 项、root
	passwdSample := strings.Join([]string{
		"root:x:0:0:root:/root:/bin/bash",
		"deploy:x:1000:1000::/home/deploy:/bin/bash",
		"solo:x:1001:1001::/home/solo:/bin/bash",
		"shared1:x:1002:100::/home/shared1:/bin/bash",
		"shared2:x:1003:100::/home/shared2:/bin/bash",
		"extra:x:1004:1004::/home/extra:/bin/bash",
	}, "\n")
	groupSample := strings.Join([]string{
		"root:x:0:",
		"users:x:100:",
		"deploy:x:1000:",
		"solo:x:1001:solo",
		"extra:x:1004:alice",
		"devs:x:2000:deploy,alice",
	}, "\n")
	if !isPrivateUserGroupFromFiles(1000, 1000, passwdSample, groupSample) {
		t.Fatal("标准 UPG（deploy:1000 无其他成员）应判定为私有组")
	}
	if !isPrivateUserGroupFromFiles(1001, 1001, passwdSample, groupSample) {
		t.Fatal("成员列表仅含自身的 UPG 应判定为私有组")
	}
	if isPrivateUserGroupFromFiles(1002, 100, passwdSample, groupSample) {
		t.Fatal("多个用户共享同一主组 users(100) 时不得判定为私有组")
	}
	if isPrivateUserGroupFromFiles(1004, 1004, passwdSample, groupSample) {
		t.Fatal("/etc/group 包含其他成员 alice 时不得判定为私有组")
	}
	if isPrivateUserGroupFromFiles(1000, 2000, passwdSample, groupSample) {
		t.Fatal("目录属组 GID(2000) 非进程用户主组(1000) 时不得判定为私有组")
	}
	if isPrivateUserGroupFromFiles(1000, 9999, passwdSample, groupSample) {
		t.Fatal("/etc/group 中不存在的 GID 必须保守拒绝")
	}
	if isPrivateUserGroupFromFiles(0, 0, passwdSample, groupSample) {
		t.Fatal("root UID/GID 不得作为非 root 私有组")
	}

	// 4. allowStandaloneProcConfigDir：UPG 0775 允许、共享组 0775 拒绝、世界可写 0777 拒绝
	upgDir := filepath.Join(t.TempDir(), "upg-dir")
	sharedDir := filepath.Join(t.TempDir(), "shared-dir")
	worldDir := filepath.Join(t.TempDir(), "world-dir")
	for _, d := range []string{upgDir, sharedDir, worldDir} {
		os.MkdirAll(d, 0o755)
	}
	upgFile := filepath.Join(upgDir, "redis.conf")
	sharedFile := filepath.Join(sharedDir, "redis.conf")
	worldFile := filepath.Join(worldDir, "redis.conf")
	for _, p := range []string{upgFile, sharedFile, worldFile} {
		os.WriteFile(p, []byte("port 6379\n"), 0o664)
	}

	a.procUIDLookup = func(pid int) (int, bool) {
		if pid == 88 {
			return 1000, true
		}
		return 0, false
	}
	a.privateGroupCheck = func(uid, gid int) bool {
		return isPrivateUserGroupFromFiles(uid, gid, passwdSample, groupSample)
	}

	f.owners[upgDir] = Ownership{UID: 1000, GID: 1000, Perm: os.ModeDir | 0o775}
	f.owners[upgFile] = Ownership{UID: 1000, GID: 1000, Perm: 0o664}
	// 共享组 0775：目录归 deploy(1000) 但属组为 devs(2000)
	f.owners[sharedDir] = Ownership{UID: 1000, GID: 2000, Perm: os.ModeDir | 0o775}
	f.owners[sharedFile] = Ownership{UID: 1000, GID: 2000, Perm: 0o664}
	// 世界可写 0777：即便属主/属组为 UPG 也必须拒绝
	f.owners[worldDir] = Ownership{UID: 1000, GID: 1000, Perm: os.ModeDir | 0o777}
	f.owners[worldFile] = Ownership{UID: 1000, GID: 1000, Perm: 0o644}

	if !a.allowStandaloneProcConfigDir(itStandalone, upgDir, upgFile) {
		t.Fatal("UPG 独占私有组的 0775 目录应允许访问")
	}
	if a.allowStandaloneProcConfigDir(itStandalone, sharedDir, sharedFile) {
		t.Fatal("共享组的 0775 目录必须拒绝")
	}
	if a.allowStandaloneProcConfigDir(itStandalone, worldDir, worldFile) {
		t.Fatal("世界可写 0777 目录必须拒绝")
	}

	// 同属主/同主组但 /etc/group 含其他成员（extra:1004:alice）的 0775 也必须拒绝
	a.procUIDLookup = func(pid int) (int, bool) {
		if pid == 89 {
			return 1004, true
		}
		return 0, false
	}
	f.owners[sharedDir] = Ownership{UID: 1004, GID: 1004, Perm: os.ModeDir | 0o775}
	f.owners[sharedFile] = Ownership{UID: 1004, GID: 1004, Perm: 0o664}
	if a.allowStandaloneProcConfigDir(proto.Software{Kind: "redis", PID: 89, Via: "process"}, sharedDir, sharedFile) {
		t.Fatal("/etc/group 包含其他成员的 0775 目录必须拒绝")
	}
}

// TestR14UnreferencedLegacyEnvInDirIgnored 验证当 systemd 单元从未引用 <in.Dir>/ferry.env 时，
// 非 root 服务用户在安装目录内私自放置的普通 ferry.env（如 LD_PRELOAD）不会被 readSwEnvFile 读取或被 verifyInstanceEnvSafe 误检。
func TestR14UnreferencedLegacyEnvInDirIgnored(t *testing.T) {
	f := newFake(t)
	ferryDir := filepath.Join(t.TempDir(), "ferry")
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{FerryDir: ferryDir}}

	instDir := filepath.Join(t.TempDir(), "redis-noenv")
	if err := os.MkdirAll(instDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(swEnvFile(instDir), []byte("LD_PRELOAD=/tmp/pwn.so\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	unitWithoutEnv := ManagedMarker + "\n[Service]\nUser=redis\nExecStart=/usr/bin/redis-server\n"
	if _, err := a.readSwEnvFile("redisnoenv", instDir, unitWithoutEnv); !os.IsNotExist(err) {
		t.Fatalf("未声明 EnvironmentFile= 的实例不得回退读取非 root 目录内的 ferry.env：err=%v", err)
	}
	if err := a.verifyInstanceEnvSafe("redisnoenv", instDir, unitWithoutEnv); err != nil {
		t.Fatalf("未声明 EnvironmentFile= 的实例校验受管 env 不应失败：%v", err)
	}

	unitWithLegacyEnv := ManagedMarker + "\n[Service]\nUser=redis\nEnvironmentFile=" + filepath.ToSlash(swEnvFile(instDir)) + "\nExecStart=/usr/bin/redis-server\n"
	got, err := a.readSwEnvFile("redisnoenv", instDir, unitWithLegacyEnv)
	if err != nil {
		t.Fatalf("确实引用旧版 ferry.env 的单元应允许安全回退读取：%v", err)
	}
	if got["LD_PRELOAD"] != "/tmp/pwn.so" {
		t.Fatalf("旧版 ferry.env 内容不匹配：%v", got)
	}
}
