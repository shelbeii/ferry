package agent

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

type selinuxTestPaths struct {
	dir     string
	enforce string
	config  string
	lsm     string
	mount   string
	audit   string
	osRel   string
}

// stubSELinuxPaths 将所有 SELinux 系统文件路径隔离到测试临时目录，确保在 Linux/Windows CI 上结果完全确定。
func stubSELinuxPaths(t *testing.T) selinuxTestPaths {
	t.Helper()
	dir := t.TempDir()
	p := selinuxTestPaths{
		dir:     dir,
		enforce: filepath.Join(dir, "enforce"),
		config:  filepath.Join(dir, "config"),
		lsm:     filepath.Join(dir, "lsm"),
		mount:   filepath.Join(dir, "selinuxfs"),
		audit:   filepath.Join(dir, "audit.log"),
		osRel:   filepath.Join(dir, "os-release"),
	}
	origEnforce, origConfig, origLSM, origMount, origAudit, origOS :=
		selinuxEnforcePath, selinuxConfigPath, selinuxLSMPath, selinuxMountPath, selinuxAuditLog, selinuxOSRelease
	selinuxEnforcePath, selinuxConfigPath, selinuxLSMPath, selinuxMountPath, selinuxAuditLog, selinuxOSRelease =
		p.enforce, p.config, p.lsm, p.mount, p.audit, p.osRel
	t.Cleanup(func() {
		selinuxEnforcePath, selinuxConfigPath, selinuxLSMPath, selinuxMountPath, selinuxAuditLog, selinuxOSRelease =
			origEnforce, origConfig, origLSM, origMount, origAudit, origOS
	})
	return p
}

func TestParsePkgChanges(t *testing.T) {
	dnf := `Last metadata expiration check: 0:01:02 ago.
Dependencies resolved.
================================================================================
 Package             Arch     Version              Repository   Size
================================================================================
Installing:
 redis               x86_64   6.2.18-1.el9         appstream    1.3 M
Upgrading:
 openssl-libs        x86_64   1:3.2.2-6.el9        baseos       2.1 M
 python3-very-long-package-name
                     noarch   1.0-1.el9            baseos       10 k
Removing dependent packages:
 old-thing           x86_64   1.0-1                @System      1 M
Installing dependencies:
 jemalloc            x86_64   5.2.1-2.el9          epel         236 k

Transaction Summary
================================================================================
Install  2 Packages
Upgrade  2 Packages

Operation aborted.
`
	got := strings.Join(parsePkgChanges(dnf), "、")
	if got != "openssl-libs（升级）、python3-very-long-package-name（升级）、old-thing（删除）" {
		t.Errorf("dnf：%s", got)
	}
	apt := "NOTE: This is only a simulation!\nInst libssl3 [3.0.2-0ubuntu1.10] (3.0.2-0ubuntu1.15 Ubuntu:22.04/jammy-updates [amd64])\n" +
		"Inst redis-server (5:6.0.16-1ubuntu1 Ubuntu:22.04/jammy [amd64])\nRemv old-redis [1.0]\nConf redis-server (5:6.0.16-1ubuntu1)\n"
	if got := strings.Join(parsePkgChanges(apt), "、"); got != "libssl3（升级）、old-redis（删除）" {
		t.Errorf("apt：%s", got)
	}
	if got := parsePkgChanges("Dependencies resolved.\nInstalling:\n redis x86_64 6.2 appstream 1 M\n\nTransaction Summary\n"); len(got) != 0 {
		t.Errorf("只新装时不算改动：%v", got)
	}
	for out, want := range map[string]string{
		"No match for argument: redis\nError: Unable to find a match: redis": "redis",
		"E: Unable to locate package redis":                                  "redis",
		"No package redis available.":                                        "redis",
		"Installing:\n redis":                                                "",
	} {
		if got := strings.Join(missingPkgs(out, []string{"redis"}), " "); got != want {
			t.Errorf("%q：%q", out, got)
		}
	}
}

// 演练出会升级已装的包时停下来（返回 CodeConfirm 和要改动的包），同意后再装
func TestSystemInstallChanges(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{}}
	f.shellFail["rpm -q --quiet 'redis'"] = true
	const simulation = "LC_ALL=C dnf install --assumeno redis 2>&1"
	f.shellOut = map[string]string{simulation: "Upgrading:\n openssl-libs x86_64 3.2 baseos 2 M\n\nTransaction Summary\n\nOperation aborted.\n"}
	_, err := a.systemInstall("redis", &proto.PlanSystem{DNF: []string{"redis"}}, "", false)
	pc, ok := err.(*pkgChangesError)
	if !ok || strings.Join(pc.changes, " ") != "openssl-libs（升级）" {
		t.Fatalf("应当停下来问：%v", err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "sh dnf install -y") {
			t.Fatal("没同意时不能装")
		}
	}
	if got, err := a.systemInstall("redis", &proto.PlanSystem{DNF: []string{"redis"}, AllowChanges: true}, "", false); err != nil || len(got) != 1 {
		t.Fatalf("同意后：%v %v", got, err)
	}
	// 软件源里没有：说清楚
	f.shellOut[simulation] = "No match for argument: redis\n"
	if _, err := a.systemInstall("redis", &proto.PlanSystem{DNF: []string{"redis"}}, "", false); err == nil || !strings.Contains(err.Error(), "软件源里没有 redis") {
		t.Errorf("没有包：%v", err)
	}
	a.Sys = &offlineRepoSystem{fakeSys: f}
	if _, err := a.systemInstall("redis", &proto.PlanSystem{DNF: []string{"redis"}}, "", false); err == nil || !strings.Contains(err.Error(), "解析软件源和依赖失败") {
		t.Fatalf("仓库失败不能进入安装：%v", err)
	}
}

type offlineRepoSystem struct{ *fakeSys }

func (f *offlineRepoSystem) Shell(cmd string, timeout time.Duration) (string, error) {
	if strings.Contains(cmd, "--assumeno") {
		return "Failed to download metadata for repo: curl (6) Could not resolve host", errors.New("exit status 1")
	}
	return f.fakeSys.Shell(cmd, timeout)
}

func TestSoftwareAVCMatchesOnlyCurrentExecutable(t *testing.T) {
	lines := []string{
		`type=AVC msg=audit(100.010:1): avc: denied { execute } for comm="(mysqld)" permissive=0`,
		`type=AVC msg=audit(199.010:1): avc: denied { execute } for comm="(mysqld)" permissive=0`,
		`type=AVC msg=audit(200.010:1): avc: denied { execute } for comm="redis" permissive=0`,
		`type=AVC msg=audit(201.010:1): avc: denied { execute } for comm="mysqld" permissive=1`,
	}
	got := softwareAVC(lines, "/home/test/mysqld", time.Unix(190, 0))
	if len(got) != 1 || got[0] != lines[1] {
		t.Fatalf("相关拒绝记录：%v", got)
	}
}

func TestAddOSFamily(t *testing.T) {
	cases := []struct {
		id, mgr string
		like    []string
		want    string
	}{
		{"openEuler", "dnf", nil, "rhel"},
		{"kylin", "apt-get", nil, "debian"},
		{"kylin", "", nil, "rhel"},
		{"rocky", "dnf", []string{"rhel", "centos", "fedora"}, "rhel centos fedora"},
		{"alpine", "", nil, ""},
	}
	for _, c := range cases {
		o := &proto.OSInfo{ID: c.id, Like: c.like}
		addOSFamily(o, c.mgr)
		if got := strings.Join(o.Like, " "); got != c.want {
			t.Errorf("%s/%s：%q，期望 %q", c.id, c.mgr, got, c.want)
		}
	}
}

func TestMemInfo(t *testing.T) {
	p := filepath.Join(t.TempDir(), "meminfo")
	os.WriteFile(p, []byte("MemTotal:        3880000 kB\nMemFree:          200000 kB\nMemAvailable:    2048000 kB\n"), 0o644)
	if total, avail := memInfo(p); total != 3789 || avail != 2000 {
		t.Errorf("%d %d", total, avail)
	}
}

func TestSwSELinux(t *testing.T) {
	stubSELinuxPaths(t)
	list := "SELinux Port Type              Proto    Port Number\n\n" +
		"redis_port_t                   tcp      6379, 16379, 26379\n" +
		"unreserved_port_t              tcp      61000-65535, 1024-32767\n" +
		"http_cache_port_t              tcp      8080, 8118, 8123, 10001-10010\n"
	if ty, exact := portTypes(list, "tcp", 6380); strings.Join(ty, " ") != "unreserved_port_t" || exact {
		t.Errorf("6380：%v %v", ty, exact)
	}
	if ty, exact := portTypes(list, "tcp", 8080); strings.Join(ty, " ") != "unreserved_port_t http_cache_port_t" || !exact {
		t.Errorf("8080：%v %v", ty, exact)
	}

	pl := &proto.SoftwarePlan{Name: "redis", Dir: "/opt/ferry-software/redis", Ports: []int{6379, 6380, 8080},
		SELinux: &proto.PlanSELinux{Files: "redis_var_lib_t", Port: "redis_port_t"}}
	// 没开 SELinux：什么都不做
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{}}
	if se, err := a.swSELinux(pl); err != nil || se != nil {
		t.Errorf("没开时不用设置：%+v %v", se, err)
	}
	// 开着：目录加标签；6379 本来就是，6380 加上，8080 改过来
	f = newFake(t)
	a = &Agent{Sys: f, Out: io.Discard, req: &proto.Request{}}
	f.shellOut = map[string]string{"getenforce 2>/dev/null": "Enforcing\n", "semanage port -l 2>/dev/null": list}
	se, err := a.swSELinux(pl)
	if err != nil {
		t.Fatalf("swSELinux 错误：%v", err)
	}
	if se == nil || se.Files != pl.Dir || len(se.Ports) != 2 || se.Ports[0] != 6380 || se.Ports[1] != 8080 {
		t.Fatalf("%+v", se)
	}
	var cmds []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "sh semanage ") || strings.HasPrefix(c, "sh restorecon") {
			cmds = append(cmds, strings.TrimPrefix(c, "sh "))
		}
	}
	want := []string{
		"semanage fcontext -a -t redis_var_lib_t '/opt/ferry-software/redis(/.*)?' 2>&1 || semanage fcontext -m -t redis_var_lib_t '/opt/ferry-software/redis(/.*)?' 2>&1",
		"restorecon -R '/opt/ferry-software/redis' 2>&1",
		"semanage port -l 2>/dev/null",
		"semanage port -a -t redis_port_t -p tcp 6380 2>&1",
		"semanage port -m -t redis_port_t -p tcp 8080 2>&1",
	}
	if strings.Join(cmds, "\n") != strings.Join(want, "\n") {
		t.Errorf("命令：\n%s", strings.Join(cmds, "\n"))
	}
	// 卸载时去掉
	f.calls = nil
	a.undoSELinux("redis", se)
	if got := strings.Join(f.calls, "\n"); !strings.Contains(got, "semanage fcontext -d '/opt/ferry-software/redis(/.*)?'") || !strings.Contains(got, "semanage port -d -p tcp 8080") {
		t.Errorf("卸载：%s", got)
	}
}

func TestProbeSELinuxMatrix(t *testing.T) {
	cases := []struct {
		name         string
		enforceFile  string
		configFile   string
		lsmFile      string
		osRelFile    string
		shellOut     map[string]string
		shellFail    map[string]bool
		wantNil      bool
		wantRuntime  string
		wantConfig   string
		wantLSM      bool
		wantMismatch bool
		wantKind     string
		wantStrict   bool
		wantSemanage bool
	}{
		{
			name:         "openEuler Enforcing 一致且严格域",
			enforceFile:  "1\n",
			configFile:   "# comment\nSELINUX=enforcing\nSELINUXTYPE=targeted\n",
			lsmFile:      "lockdown,capability,selinux,yama\n",
			osRelFile:    "ID=\"openEuler\"\nPRETTY_NAME=\"openEuler 24.03 (LTS-SP4)\"\n",
			wantRuntime:  "Enforcing",
			wantConfig:   "enforcing",
			wantLSM:      true,
			wantMismatch: false,
			wantStrict:   true,
			wantSemanage: true,
		},
		{
			name:         "重启回弹 Enforcing（运行态 Permissive + LSM 激活 + config=enforcing）",
			enforceFile:  "0\n",
			configFile:   "SELINUX=enforcing\n",
			lsmFile:      "capability,selinux\n",
			osRelFile:    "ID=openEuler\nPRETTY_NAME=\"openEuler 24.03\"\n",
			shellFail:    map[string]bool{"command -v semanage >/dev/null 2>&1": true},
			wantRuntime:  "Permissive",
			wantConfig:   "enforcing",
			wantLSM:      true,
			wantMismatch: true,
			wantKind:     "reboot-enforcing",
			wantStrict:   true,
			wantSemanage: false,
		},
		{
			name:         "内核未激活 LSM 但 config=enforcing（如 172.22.18.28）",
			configFile:   "SELINUX=enforcing\n",
			lsmFile:      "lockdown,capability,yama\n",
			osRelFile:    "ID=openEuler\n",
			shellOut:     map[string]string{"getenforce 2>/dev/null": "Disabled\n"},
			wantRuntime:  "Disabled",
			wantConfig:   "enforcing",
			wantLSM:      false,
			wantMismatch: true,
			wantKind:     "lsm-inactive-enforcing",
			wantStrict:   true,
			wantSemanage: true,
		},
		{
			name:         "Permissive 且持久化一致",
			enforceFile:  "0\n",
			configFile:   "# SELINUX=enforcing\nSELINUX=permissive # inline comment\n",
			lsmFile:      "capability,selinux\n",
			osRelFile:    "ID=rocky\nPRETTY_NAME=\"Rocky Linux 9.5\"\n",
			wantRuntime:  "Permissive",
			wantConfig:   "permissive",
			wantLSM:      true,
			wantMismatch: false,
			wantStrict:   false,
			wantSemanage: true,
		},
		{
			name:         "Enforcing 但 config=disabled（重启后关闭）",
			enforceFile:  "1\n",
			configFile:   "SELINUX=disabled\n",
			lsmFile:      "capability,selinux\n",
			wantRuntime:  "Enforcing",
			wantConfig:   "disabled",
			wantLSM:      true,
			wantMismatch: true,
			wantKind:     "reboot-disabled",
			wantSemanage: true,
		},
		{
			name:         "Disabled 且 config=disabled",
			configFile:   "SELINUX=disabled\n",
			lsmFile:      "capability,yama\n",
			shellOut:     map[string]string{"getenforce 2>/dev/null": "Disabled\n"},
			wantRuntime:  "Disabled",
			wantConfig:   "disabled",
			wantLSM:      false,
			wantMismatch: false,
			wantSemanage: true,
		},
		{
			name:      "Ubuntu 无 SELinux",
			lsmFile:   "lockdown,capability,apparmor\n",
			osRelFile: "ID=ubuntu\nPRETTY_NAME=\"Ubuntu 24.04\"\n",
			shellFail: map[string]bool{"getenforce 2>/dev/null": true},
			wantNil:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := stubSELinuxPaths(t)
			if tc.enforceFile != "" {
				os.WriteFile(p.enforce, []byte(tc.enforceFile), 0o644)
			}
			if tc.configFile != "" {
				os.WriteFile(p.config, []byte(tc.configFile), 0o644)
			}
			if tc.lsmFile != "" {
				os.WriteFile(p.lsm, []byte(tc.lsmFile), 0o644)
			}
			if tc.osRelFile != "" {
				os.WriteFile(p.osRel, []byte(tc.osRelFile), 0o644)
			}
			f := newFake(t)
			f.shellOut = tc.shellOut
			if tc.shellFail != nil {
				f.shellFail = tc.shellFail
			}
			a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{}}
			got := a.probeSELinux()
			if tc.wantNil {
				if got != nil {
					t.Fatalf("期望 nil，实际 %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("期望非 nil SELinuxStatus")
			}
			if got.Runtime != tc.wantRuntime || got.Config != tc.wantConfig || got.LSMActive != tc.wantLSM ||
				got.Mismatch != tc.wantMismatch || got.MismatchKind != tc.wantKind ||
				got.StrictInit != tc.wantStrict || got.HasSemanage != tc.wantSemanage {
				t.Fatalf("状态不符：\ngot:  %+v\nwant: runtime=%s cfg=%s lsm=%v mismatch=%v(%s) strict=%v semanage=%v",
					got, tc.wantRuntime, tc.wantConfig, tc.wantLSM, tc.wantMismatch, tc.wantKind, tc.wantStrict, tc.wantSemanage)
			}
		})
	}
}

func TestExitHintsEnvFilePermissionDenied(t *testing.T) {
	unitText := "[Service]\nEnvironmentFile=/home/ferry-software/sentinel/ferry.env\n"
	// 回归测试：Sentinel/MinIO 在 /home 下因 SELinux 拦截读取 ferry.env 时，绝不能误报「环境变量文件不存在」
	permHints := exitHints(
		[]string{
			"ferry-sentinel.service: Failed to load environment files: Permission denied",
			"ferry-sentinel.service: Failed to run 'start' task: Permission denied",
			"ferry-sentinel.service: Failed with result 'resources'.",
		},
		unitText,
	)
	joined := strings.Join(permHints, "\n")
	if strings.Contains(joined, "环境变量文件不存在") {
		t.Fatalf("Permission denied 不应误报为文件不存在：%s", joined)
	}
	if !strings.Contains(joined, "Permission denied") || !strings.Contains(joined, "SELinux") {
		t.Fatalf("应提示无权读取且可能被 SELinux 拦截：%s", joined)
	}

	// 真正缺失环境变量文件时仍保留原提示
	missingHints := exitHints(
		[]string{"ferry-app.service: Failed to load environment files: No such file or directory"},
		unitText,
	)
	if !strings.Contains(strings.Join(missingHints, "\n"), "环境变量文件不存在") {
		t.Fatalf("No such file 应提示环境变量文件不存在：%v", missingHints)
	}
}

type diagFakeSys struct {
	*fakeSys
	unitProps map[string]UnitProps
	journals  map[string][]string
}

func (d *diagFakeSys) UnitProps(unit string) UnitProps {
	if p, ok := d.unitProps[unit]; ok {
		return p
	}
	return d.fakeSys.UnitProps(unit)
}

func (d *diagFakeSys) Journal(unit string, _ int, _ time.Time) []string {
	if j, ok := d.journals[unit]; ok {
		return j
	}
	return nil
}

func TestDetectSELinuxBlock(t *testing.T) {
	now := time.Unix(1776300000, 0)
	since := now.Add(-10 * time.Second)

	t.Run("203/EXEC 拦截启动程序（openEuler /home 推荐 permissive）", func(t *testing.T) {
		p := stubSELinuxPaths(t)
		os.WriteFile(p.enforce, []byte("1\n"), 0o644)
		os.WriteFile(p.config, []byte("SELINUX=enforcing\n"), 0o644)
		os.WriteFile(p.osRel, []byte("ID=openEuler\nPRETTY_NAME=\"openEuler 24.03\"\n"), 0o644)
		os.WriteFile(p.audit, []byte(
			`type=AVC msg=audit(1776299995.100:10): avc:  denied  { execute } for  pid=1234 comm="(redis-server)" name="redis-server" scontext=system_u:system_r:init_t:s0 tcontext=unconfined_u:object_r:user_home_t:s0 tclass=file permissive=0`+"\n",
		), 0o644)
		df := &diagFakeSys{
			fakeSys:   newFake(t),
			unitProps: map[string]UnitProps{"ferry-redis.service": {ExecMainStatus: 203}},
			journals:  map[string][]string{"ferry-redis.service": {"ferry-redis.service: Main process exited, code=exited, status=203/EXEC"}},
		}
		a := &Agent{Sys: df, Out: io.Discard, req: &proto.Request{}}
		blk := a.detectSELinuxBlock(selinuxDiagInput{
			Operation: "swinstall",
			Subject:   "redis",
			Unit:      "ferry-redis.service",
			Dir:       "/home/ferry-software/redis",
			Exec:      "/home/ferry-software/redis/bin/redis-server /home/ferry-software/redis/redis.conf",
			Since:     since,
		})
		if blk == nil || blk.Cause != "exec-denied" || blk.Recommend != "permissive" {
			t.Fatalf("203/EXEC 诊断错误：%+v", blk)
		}
		if blk.Fix == nil || len(blk.Fix.ExecPaths) != 1 || blk.Fix.ExecPaths[0] != "/home/ferry-software/redis/bin/redis-server" {
			t.Fatalf("应生成 ExecPaths 修复项：%+v", blk.Fix)
		}
		if len(blk.AVCSamples) != 1 {
			t.Fatalf("应匹配 1 条 AVC：%v", blk.AVCSamples)
		}
		if a.lastSELinux != blk {
			t.Fatalf("应记录到 a.lastSELinux")
		}
	})

	t.Run("EnvironmentFile Permission denied（ExecMainStatus=0 回归测试）", func(t *testing.T) {
		p := stubSELinuxPaths(t)
		os.WriteFile(p.enforce, []byte("1\n"), 0o644)
		os.WriteFile(p.config, []byte("SELINUX=enforcing\n"), 0o644)
		os.WriteFile(p.osRel, []byte("ID=rocky\nPRETTY_NAME=\"Rocky Linux 9.5\"\n"), 0o644)
		os.WriteFile(p.audit, []byte(
			`type=AVC msg=audit(1776299992.000:11): avc:  denied  { read } for  pid=1 comm="systemd" name="ferry.env" scontext=system_u:system_r:init_t:s0 tcontext=unconfined_u:object_r:user_home_t:s0 tclass=file permissive=0`+"\n"+
				`type=AVC msg=audit(1776299993.000:12): avc:  denied  { read } for  pid=1 comm="systemd" name="ferry.env" scontext=system_u:system_r:init_t:s0 tcontext=unconfined_u:object_r:user_home_t:s0 tclass=file permissive=1`+"\n"+
				`type=AVC msg=audit(1776200000.000:13): avc:  denied  { read } for  pid=1 comm="systemd" name="ferry.env" permissive=0`+"\n",
		), 0o644)
		df := &diagFakeSys{
			fakeSys:   newFake(t),
			unitProps: map[string]UnitProps{"ferry-minio.service": {ExecMainStatus: 0, Result: "resources"}},
			journals: map[string][]string{"ferry-minio.service": {
				"ferry-minio.service: Failed to load environment files: Permission denied",
				"ferry-minio.service: Failed with result 'resources'.",
			}},
		}
		a := &Agent{Sys: df, Out: io.Discard, req: &proto.Request{}}
		blk := a.detectSELinuxBlock(selinuxDiagInput{
			Operation: "swinstall",
			Subject:   "minio",
			Unit:      "ferry-minio.service",
			Dir:       "/home/ferry-software/minio",
			Exec:      "/home/ferry-software/minio/minio server /home/ferry-software/minio/data",
			EnvFile:   "/home/ferry-software/minio/ferry.env",
			Since:     since,
		})
		if blk == nil || blk.Cause != "env-file-denied" {
			t.Fatalf("env-file-denied 诊断失败：%+v", blk)
		}
		if blk.Recommend != "apply-fix" {
			t.Fatalf("非 StrictInit 的 Rocky 应推荐 apply-fix，实际 %q", blk.Recommend)
		}
		if blk.Fix == nil || len(blk.Fix.EnvPaths) != 1 || blk.Fix.EnvPaths[0] != "/home/ferry-software/minio/ferry.env" {
			t.Fatalf("应生成 EnvPaths 修复项：%+v", blk.Fix)
		}
		// permissive=1 和旧时间戳都应被过滤掉，仅保留第 1 条
		if len(blk.AVCSamples) != 1 || !strings.Contains(blk.AVCSamples[0], "1776299992.000:11") {
			t.Fatalf("AVC 过滤不正确：%v", blk.AVCSamples)
		}
	})

	t.Run("端口监听被拦截（name_bind）", func(t *testing.T) {
		p := stubSELinuxPaths(t)
		os.WriteFile(p.enforce, []byte("1\n"), 0o644)
		os.WriteFile(p.config, []byte("SELINUX=enforcing\n"), 0o644)
		os.WriteFile(p.osRel, []byte("ID=rocky\n"), 0o644)
		os.WriteFile(p.audit, []byte(
			`type=AVC msg=audit(1776299998.000:21): avc:  denied  { name_bind } for  pid=500 comm="nginx" src=8088 dest=8088 scontext=system_u:system_r:httpd_t:s0 tcontext=system_u:object_r:unreserved_port_t:s0 tclass=tcp_socket permissive=0`+"\n",
		), 0o644)
		df := &diagFakeSys{
			fakeSys:  newFake(t),
			journals: map[string][]string{"ferry-nginx.service": {"nginx: [emerg] bind() to 0.0.0.0:8088 failed (13: Permission denied)"}},
		}
		a := &Agent{Sys: df, Out: io.Discard, req: &proto.Request{}}
		blk := a.detectSELinuxBlock(selinuxDiagInput{
			Operation: "swinstall",
			Subject:   "nginx",
			Unit:      "ferry-nginx.service",
			Dir:       "/opt/ferry-software/nginx",
			Exec:      "/usr/sbin/nginx -c /opt/ferry-software/nginx/nginx.conf",
			Ports:     []int{8088},
			PlanTypes: &proto.PlanSELinux{Port: "http_port_t"},
			Since:     since,
		})
		if blk == nil || blk.Cause != "port-denied" {
			t.Fatalf("port-denied 诊断失败：%+v", blk)
		}
		if blk.Fix == nil || len(blk.Fix.Ports) != 1 || blk.Fix.Ports[0].Port != 8088 || blk.Fix.Ports[0].Type != "http_port_t" {
			t.Fatalf("应生成 Ports 修复项：%+v", blk.Fix)
		}
	})

	t.Run("非 SELinux 业务错误（Connection refused）绝不误判", func(t *testing.T) {
		p := stubSELinuxPaths(t)
		os.WriteFile(p.enforce, []byte("1\n"), 0o644)
		os.WriteFile(p.config, []byte("SELINUX=enforcing\n"), 0o644)
		os.WriteFile(p.osRel, []byte("ID=openEuler\n"), 0o644)
		df := &diagFakeSys{
			fakeSys: newFake(t),
			journals: map[string][]string{"demo-system.service": {
				"java.net.ConnectException: Connection refused (Connection refused)",
				"Communications link failure to mysql 127.0.0.1:3306",
			}},
		}
		a := &Agent{Sys: df, Out: io.Discard, req: &proto.Request{}}
		blk := a.detectSELinuxBlock(selinuxDiagInput{
			Operation: "deploy",
			Subject:   "system",
			Unit:      "demo-system.service",
			Dir:       "/opt/demo/apps/system",
			Exec:      "/usr/bin/java -jar /opt/demo/apps/system/current/system.jar",
			Since:     since,
		})
		if blk != nil {
			t.Fatalf("非 SELinux 业务连接失败不应误判为 SELinux 阻塞：%+v", blk)
		}
	})
}

func TestSwSELinuxEnvExecAndPkgChanges(t *testing.T) {
	p := stubSELinuxPaths(t)
	os.WriteFile(p.enforce, []byte("1\n"), 0o644)
	os.WriteFile(p.config, []byte("SELINUX=enforcing\n"), 0o644)

	// 1. 回归测试（MySQL 14:42）：缺 semanage 且安装会升级系统包时，必须向上返回 *pkgChangesError（不能静默吞掉）
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{}}
	f.shellFail["command -v semanage"] = true
	f.shellFail["rpm -q --quiet 'policycoreutils-python-utils'"] = true
	f.shellFail["rpm -q --quiet 'policycoreutils-python'"] = true
	f.shellOut = map[string]string{
		"LC_ALL=C dnf install --assumeno policycoreutils-python-utils 2>&1": "Upgrading:\n policycoreutils x86_64 3.5-8.oe2403 baseos 500 k\n\nTransaction Summary\n\nOperation aborted.\n",
	}
	pl := &proto.SoftwarePlan{
		Name:    "mysql",
		Dir:     "/opt/ferry-software/mysql",
		SELinux: &proto.PlanSELinux{Files: "mysqld_db_t", Exec: "bin_t"},
	}
	_, err := a.swSELinux(pl)
	var pc *pkgChangesError
	if !errors.As(err, &pc) {
		t.Fatalf("期望返回 *pkgChangesError 让上层走 CodeConfirm，实际：%v", err)
	}
	if !strings.Contains(strings.Join(pc.changes, ","), "policycoreutils（升级）") {
		t.Fatalf("变更包列表不符：%v", pc.changes)
	}
	// 回归测试：无 System 块的纯安装包/自定义安装，同意 --allow-changes（pl.AllowChanges=true）后不能死循环 CodeConfirm
	fAllow := newFake(t)
	aAllow := &Agent{Sys: fAllow, Out: io.Discard, req: &proto.Request{}}
	fAllow.shellFail["command -v semanage"] = true
	fAllow.shellFail["rpm -q --quiet 'policycoreutils-python-utils'"] = true
	fAllow.shellFail["rpm -q --quiet 'policycoreutils-python'"] = true
	fAllow.shellOut = map[string]string{
		"LC_ALL=C dnf install --assumeno policycoreutils-python-utils 2>&1": "Upgrading:\n policycoreutils x86_64 3.5-8.oe2403 baseos 500 k\n\nTransaction Summary\n\nOperation aborted.\n",
	}
	plAllow := &proto.SoftwarePlan{
		Name:         "minio",
		Dir:          "/home/ferry-software/minio",
		AllowChanges: true,
		SELinux:      &proto.PlanSELinux{Files: "var_lib_t"},
	}
	if _, err := aAllow.swSELinux(plAllow); err != nil {
		t.Fatalf("pl.AllowChanges=true 且 pl.System==nil 时不应再次返回 CodeConfirm：%v", err)
	}
	if !strings.Contains(strings.Join(fAllow.calls, "\n"), "sh dnf install -y policycoreutils-python-utils") {
		t.Fatalf("允许变更后应实际安装 policycoreutils-python-utils：%v", fAllow.calls)
	}

	// 2. 自动为 user_home_t 的启动程序和受管 env 文件打标，且 undoSELinux 会一并清理 EnvPath
	installDir := "/home/ferry-software/minio"
	binFile := installDir + "/minio"

	f2 := newFake(t)
	a2 := &Agent{Sys: f2, Out: io.Discard, req: &proto.Request{FerryDir: "/home/ferry"}}
	envFile := filepath.ToSlash(a2.swEnvPath("minio"))
	f2.shellOut = map[string]string{
		"ls -Zd -- " + shellQuote(binFile) + " 2>/dev/null": "unconfined_u:object_r:user_home_t:s0 " + binFile + "\n",
		"ls -Zd -- " + shellQuote(envFile) + " 2>/dev/null": "unconfined_u:object_r:user_home_t:s0 " + envFile + "\n",
	}
	pl2 := &proto.SoftwarePlan{
		Name: "minio",
		Dir:  installDir,
		Exec: binFile + " server " + installDir + "/data",
		Env:  map[string]string{"MINIO_ROOT_USER": "admin"},
	}
	se, err := a2.swSELinux(pl2)
	if err != nil {
		t.Fatalf("swSELinux 错误：%v", err)
	}
	if se == nil || se.ExecPath != binFile || se.EnvPath != envFile {
		t.Fatalf("期望自动标记 ExecPath 与 EnvPath：%+v", se)
	}
	allCalls := strings.Join(f2.calls, "\n")
	if !strings.Contains(allCalls, "semanage fcontext -a -t bin_t") || !strings.Contains(allCalls, "semanage fcontext -a -t etc_t") {
		t.Fatalf("缺少 bin_t / etc_t 规则调用：\n%s", allCalls)
	}

	f2.calls = nil
	a2.undoSELinux("minio", se)
	undoCalls := strings.Join(f2.calls, "\n")
	if !strings.Contains(undoCalls, "semanage fcontext -d "+shellQuote(regexp.QuoteMeta(binFile))) ||
		!strings.Contains(undoCalls, "semanage fcontext -d "+shellQuote(regexp.QuoteMeta(envFile))) {
		t.Fatalf("undoSELinux 未同时移除 ExecPath 与 EnvPath：\n%s", undoCalls)
	}
}

func TestRestoreSELinuxLabelsOnUpgrade(t *testing.T) {
	p := stubSELinuxPaths(t)
	os.WriteFile(p.enforce, []byte("1\n"), 0o644)

	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{}}
	in := &proto.SoftwareInstance{
		Name: "redis",
		SELinux: &proto.SwSELinux{
			Files:    "/opt/ferry-software/redis",
			ExecPath: "/opt/ferry-software/redis/bin/redis-server",
			EnvPath:  "/opt/ferry-software/redis/ferry.env",
		},
	}
	a.restoreSELinuxLabels(in)
	got := strings.Join(f.calls, "\n")
	for _, want := range []string{
		"restorecon -R '/opt/ferry-software/redis'",
		"restorecon '/opt/ferry-software/redis/bin/redis-server'",
		"restorecon '/opt/ferry-software/redis/ferry.env'",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("升级后缺少 %q：\n%s", want, got)
		}
	}

	// Permissive 时不执行 restorecon
	os.WriteFile(p.enforce, []byte("0\n"), 0o644)
	f.calls = nil
	a.restoreSELinuxLabels(in)
	if len(f.calls) != 0 {
		t.Errorf("Permissive 时不应调用 restorecon：%v", f.calls)
	}
}

func TestPreflightSELinuxWarnings(t *testing.T) {
	p := stubSELinuxPaths(t)
	os.WriteFile(p.enforce, []byte("0\n"), 0o644)
	os.WriteFile(p.config, []byte("SELINUX=enforcing\n"), 0o644)
	os.WriteFile(p.lsm, []byte("capability,selinux\n"), 0o644)
	os.WriteFile(p.osRel, []byte("ID=openEuler\nPRETTY_NAME=\"openEuler 24.03\"\n"), 0o644)

	f := newFake(t)
	r := exec1(t, f, "preflight", &proto.Request{Apps: []proto.AppSpec{javaApp("api")}})
	if r.code != 0 {
		t.Fatalf("preflight 失败：\n%s", r.dump())
	}
	var pf proto.Preflight
	if err := json.Unmarshal(r.result.Data, &pf); err != nil {
		t.Fatalf("解析 Preflight 失败：%v", err)
	}
	if pf.SELinux != "Permissive" || pf.SELinuxInfo == nil || !pf.SELinuxInfo.Mismatch || pf.SELinuxInfo.MismatchKind != "reboot-enforcing" {
		t.Fatalf("Preflight.SELinuxInfo 不符：%+v", pf.SELinuxInfo)
	}
	if !strings.Contains(strings.Join(pf.Warnings, "\n"), "服务器重启后会恢复 Enforcing") {
		t.Fatalf("期望包含重启回弹警告：%v", pf.Warnings)
	}

	// 场景 2：Enforcing + 部署目录在 /home 下
	os.WriteFile(p.enforce, []byte("1\n"), 0o644)
	f2 := newFake(t)
	var buf strings.Builder
	a2 := &Agent{
		Sys: f2,
		Out: &buf,
		req: &proto.Request{
			Proto:    proto.Version,
			Root:     "/home/deploy/myapp",
			FerryDir: filepath.Join(t.TempDir(), "ferry-lib"),
			Apps:     []proto.AppSpec{javaApp("api")},
		},
	}
	code2 := a2.preflight()
	if code2 != 0 {
		t.Fatalf("preflight2 退出码 %d：%s", code2, buf.String())
	}
	if !strings.Contains(buf.String(), "部署目录位于 /home 下") {
		t.Fatalf("Enforcing + /home 应提示风险：%s", buf.String())
	}
}

func TestLongCommTruncationAndMultipleEnvFiles(t *testing.T) {
	lines := []string{
		`type=AVC msg=audit(1776299999.000:50): avc:  denied  { execute } for  pid=900 comm="(sentinel-dashb" name="sentinel-dashboard" tcontext=unconfined_u:object_r:user_home_t:s0 tclass=file permissive=0`,
		`type=AVC msg=audit(1776299999.100:51): avc:  denied  { read } for  pid=1 comm="systemd" name="extra.env" tcontext=unconfined_u:object_r:user_home_t:s0 tclass=file permissive=0`,
	}
	got := matchAVCDenials(lines, "/home/ferry-software/sentinel/sentinel-dashboard", []string{"/home/ferry-software/sentinel/ferry.env", "/home/ferry-software/sentinel/extra.env"}, "/home/ferry-software/sentinel", time.Unix(1776299990, 0))
	if len(got) != 2 {
		t.Fatalf("长程序名截断与多 EnvironmentFile 应全部匹配，实际 %d 条：%v", len(got), got)
	}
	vals := allUnitValues("[Service]\nEnvironmentFile=/opt/a/first.env\n# EnvironmentFile=/ignored\nEnvironmentFile=-/opt/a/second.env\n", "EnvironmentFile")
	if len(vals) != 2 || vals[0] != "/opt/a/first.env" || vals[1] != "-/opt/a/second.env" {
		t.Fatalf("allUnitValues 解析异常：%v", vals)
	}
}
