package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func TestSelinuxCmdStatusAndAVC(t *testing.T) {
	p := stubSELinuxPaths(t)
	os.WriteFile(p.enforce, []byte("1\n"), 0o644)
	os.WriteFile(p.config, []byte("SELINUX=enforcing\nSELINUXTYPE=targeted\n"), 0o644)
	os.WriteFile(p.lsm, []byte("capability,selinux\n"), 0o644)
	os.WriteFile(p.osRel, []byte("ID=openEuler\nPRETTY_NAME=\"openEuler 24.03\"\n"), 0o644)
	os.WriteFile(p.audit, []byte(
		`type=SYSCALL msg=audit(1776300001.000:1): arch=c000003e`+"\n"+
			`type=AVC msg=audit(1776300002.000:2): avc:  denied  { read } for  comm="systemd" name="ferry.env" permissive=0`+"\n",
	), 0o644)

	f := newFake(t)
	r := exec1(t, f, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{Action: "status", IncludeAVCs: true},
	})
	if r.code != 0 {
		t.Fatalf("status 失败：\n%s", r.dump())
	}
	var st proto.SELinuxStatus
	if err := json.Unmarshal(r.result.Data, &st); err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if st.Runtime != "Enforcing" || st.Config != "enforcing" || !st.StrictInit || len(st.RecentAVCs) != 1 {
		t.Fatalf("status 不符：%+v", st)
	}
}

func TestSelinuxCmdSetModePermissivePersistAndBackup(t *testing.T) {
	p := stubSELinuxPaths(t)
	os.WriteFile(p.enforce, []byte("1\n"), 0o644)
	origCfg := "# This file controls the state of SELinux on the system.\n# SELINUX=enforcing\nSELINUX=enforcing\nSELINUXTYPE=targeted\n"
	os.WriteFile(p.config, []byte(origCfg), 0o644)
	os.WriteFile(p.lsm, []byte("capability,selinux\n"), 0o644)

	f := newFake(t)
	// setenforce 0 后模拟内核状态文件变为 0
	r := exec1(t, f, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{Action: "set-mode", Mode: "permissive", Persist: true},
	})
	if r.code != 0 {
		t.Fatalf("set-mode permissive 失败：\n%s", r.dump())
	}
	var st proto.SELinuxStatus
	if err := json.Unmarshal(r.result.Data, &st); err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if st.BackupPath == "" {
		t.Fatalf("持久化修改应返回 BackupPath：%+v", st)
	}
	bak, err := os.ReadFile(st.BackupPath)
	if err != nil || string(bak) != origCfg {
		t.Fatalf("备份内容与原文不一致：err=%v got=%q", err, string(bak))
	}
	updated, err := os.ReadFile(p.config)
	if err != nil {
		t.Fatalf("读取更新后的 config 失败：%v", err)
	}
	text := string(updated)
	if !strings.Contains(text, "# SELINUX=enforcing\n") || !strings.Contains(text, "\nSELINUX=permissive\n") || !strings.Contains(text, "SELINUXTYPE=targeted\n") {
		t.Fatalf("配置文件更新后未正确保留注释或 SELINUXTYPE：\n%s", text)
	}
	if !strings.Contains(strings.Join(f.calls, "\n"), "sh setenforce 0 2>&1") {
		t.Fatalf("未调用 setenforce 0：%v", f.calls)
	}
}

func TestSelinuxCmdRefusesHotSwitchWhenDisabled(t *testing.T) {
	p := stubSELinuxPaths(t)
	os.WriteFile(p.config, []byte("SELINUX=enforcing\n"), 0o644)
	os.WriteFile(p.lsm, []byte("capability,yama\n"), 0o644)

	f := newFake(t)
	f.shellOut = map[string]string{"getenforce 2>/dev/null": "Disabled\n"}
	r := exec1(t, f, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{Action: "set-mode", Mode: "enforcing", Persist: true},
	})
	if r.code == 0 || !strings.Contains(r.result.Msg, "Disabled") {
		t.Fatalf("运行态 Disabled 时必须拒绝热切 Enforcing：\n%s", r.dump())
	}
	if strings.Contains(strings.Join(f.calls, "\n"), "setenforce") {
		t.Fatalf("Disabled 时不应调用 setenforce：%v", f.calls)
	}
}

func TestSelinuxCmdSyncConfigDoesNotCallSetenforce(t *testing.T) {
	p := stubSELinuxPaths(t)
	os.WriteFile(p.enforce, []byte("0\n"), 0o644)
	os.WriteFile(p.config, []byte("SELINUX=enforcing\nSELINUXTYPE=targeted\n"), 0o644)
	os.WriteFile(p.lsm, []byte("capability,selinux\n"), 0o644)

	f := newFake(t)
	r := exec1(t, f, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{Action: "sync-config"},
	})
	if r.code != 0 {
		t.Fatalf("sync-config 失败：\n%s", r.dump())
	}
	var st proto.SELinuxStatus
	json.Unmarshal(r.result.Data, &st)
	if st.Config != "permissive" || st.Mismatch || st.BackupPath == "" {
		t.Fatalf("sync-config 后状态应一致且无错配：%+v", st)
	}
	if strings.Contains(strings.Join(f.calls, "\n"), "setenforce") {
		t.Fatalf("sync-config 不得调用 setenforce：%v", f.calls)
	}
}

func TestSelinuxCmdApplyFixValidationAndExecution(t *testing.T) {
	p := stubSELinuxPaths(t)
	os.WriteFile(p.enforce, []byte("1\n"), 0o644)
	os.WriteFile(p.config, []byte("SELINUX=enforcing\n"), 0o644)
	os.WriteFile(p.lsm, []byte("capability,selinux\n"), 0o644)

	// 1. 拒绝非法路径/类型/布尔名
	badSpecs := []*proto.SELinuxFixSpec{
		{ExecPaths: []string{"relative/bin"}},
		{ExecPaths: []string{"/"}},
		{FileDirs: []proto.SELinuxDirRule{{Path: "/opt/app", Type: "bad;rm -rf /"}}},
		{Ports: []proto.SELinuxPortRule{{Port: 70000, Type: "http_port_t"}}},
		{Booleans: []string{"httpd_can_network_connect;id"}},
	}
	for _, spec := range badSpecs {
		f := newFake(t)
		r := exec1(t, f, "selinux", &proto.Request{
			SELinux: &proto.SELinuxReq{Action: "apply-fix", Fix: spec},
		})
		if r.result.RC != proto.CodeBadInput {
			t.Fatalf("非法规则 %+v 应返回 CodeBadInput，实际：\n%s", spec, r.dump())
		}
	}

	// 2. 缺 semanage 且安装触发包升级时返回 CodeConfirm
	fConfirm := newFake(t)
	fConfirm.shellFail["command -v semanage"] = true
	fConfirm.shellFail["rpm -q --quiet 'policycoreutils-python-utils'"] = true
	fConfirm.shellFail["rpm -q --quiet 'policycoreutils-python'"] = true
	fConfirm.shellOut = map[string]string{
		"LC_ALL=C dnf install --assumeno policycoreutils-python-utils 2>&1": "Upgrading:\n policycoreutils x86_64 3.5 baseos 500 k\n\nTransaction Summary\n\nOperation aborted.\n",
	}
	rConfirm := exec1(t, fConfirm, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{
			Action: "apply-fix",
			Fix:    &proto.SELinuxFixSpec{EnvPaths: []string{"/home/ferry-software/minio/ferry.env"}},
		},
	})
	if rConfirm.result.RC != proto.CodeConfirm {
		t.Fatalf("应返回 CodeConfirm，实际：\n%s", rConfirm.dump())
	}

	// 3. semanage 就绪时完整应用 ExecPaths / EnvPaths / FileDirs / Ports / Booleans
	f := newFake(t)
	f.shellOut = map[string]string{
		"semanage port -l 2>/dev/null": "SELinux Port Type Proto Port Number\nhttp_port_t tcp 80, 443\nunreserved_port_t tcp 1024-32767\n",
	}
	r := exec1(t, f, "selinux", &proto.Request{
		SELinux: &proto.SELinuxReq{
			Action: "apply-fix",
			Fix: &proto.SELinuxFixSpec{
				ExecPaths: []string{"/home/ferry-software/redis/bin/redis-server"},
				EnvPaths:  []string{"/home/ferry-software/redis/ferry.env"},
				FileDirs:  []proto.SELinuxDirRule{{Path: "/home/ferry-software/redis", Type: "redis_var_lib_t"}},
				Ports:     []proto.SELinuxPortRule{{Port: 8088, Proto: "tcp", Type: "http_port_t"}},
				Booleans:  []string{"httpd_can_network_connect"},
			},
		},
	})
	if r.code != 0 {
		t.Fatalf("apply-fix 失败：\n%s", r.dump())
	}
	calls := strings.Join(f.calls, "\n")
	for _, want := range []string{
		"semanage fcontext -a -t bin_t '/home/ferry-software/redis/bin/redis-server'",
		"restorecon '/home/ferry-software/redis/bin/redis-server'",
		`semanage fcontext -a -t etc_t '/home/ferry-software/redis/ferry\.env'`,
		"restorecon '/home/ferry-software/redis/ferry.env'",
		"semanage fcontext -a -t redis_var_lib_t '/home/ferry-software/redis(/.*)?'",
		"restorecon -R '/home/ferry-software/redis'",
		"semanage port -a -t http_port_t -p tcp 8088",
		"setsebool -P httpd_can_network_connect 1",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("apply-fix 缺少命令 %q：\n%s", want, calls)
		}
	}
}

func TestUpdateSELinuxConfigPreservesCRLFAndAddsMissingLine(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	os.WriteFile(cfg, []byte("# only comment\r\nSELINUXTYPE=targeted\r\n"), 0o644)
	bak, err := updateSELinuxConfigFile(cfg, "permissive", newFake(t).now)
	if err != nil {
		t.Fatalf("updateSELinuxConfigFile 失败：%v", err)
	}
	if _, err := os.Stat(bak); err != nil {
		t.Fatalf("备份文件不存在：%v", err)
	}
	b, _ := os.ReadFile(cfg)
	if !strings.Contains(string(b), "SELINUX=permissive") || !strings.Contains(string(b), "\r\n") {
		t.Fatalf("缺少追加行或 CRLF 被破坏：%q", string(b))
	}
}
