package proto

import (
	"os"
	"strings"
	"testing"
)

// 桌面版的类型名（desktop/src/ferry.ts 的 AUDIT_GROUPS）和这里的一样，每种都有
func TestAuditKindsMatchDesktop(t *testing.T) {
	b, err := os.ReadFile("../../desktop/src/ferry.ts")
	if err != nil {
		t.Skip(err)
	}
	src := string(b)
	i := strings.Index(src, "AUDIT_GROUPS")
	if i < 0 {
		t.Fatal("ferry.ts 里没有 AUDIT_GROUPS")
	}
	src = src[i:]
	for k, v := range AuditKinds {
		key := k
		if strings.Contains(k, "-") {
			key = "'" + k + "'"
		}
		if !strings.Contains(src, key+": '"+v+"'") {
			t.Errorf("ferry.ts 的 AUDIT_GROUPS 里没有 %s: '%s'", key, v)
		}
	}
}

func TestKeepLocalAudit(t *testing.T) {
	b := &BackupSpec{Action: "keep-local", Name: "db", File: "db-20261220-010101.gz", ConfirmLocal: "file-approval"}
	kind, obj, detail, ok := AuditOf("backup", &Request{Backup: b})
	if !ok || kind != "backup-keep-local" || obj != b.Name || !strings.Contains(detail, b.File) || strings.Contains(detail, b.ConfirmLocal) {
		t.Fatalf("应只记录放弃补传的操作和文件，不记录令牌：%s %s %s", kind, obj, detail)
	}
}

func TestAuditOfSELinux(t *testing.T) {
	if k, _, _, ok := AuditOf("selinux", &Request{SELinux: &SELinuxReq{Action: "status"}}); ok || k != "" {
		t.Fatalf("只读 status 不应记录审计：ok=%v kind=%q", ok, k)
	}
	k, obj, detail, ok := AuditOf("selinux", &Request{SELinux: &SELinuxReq{Action: "set-mode", Mode: "permissive", Persist: true}})
	if !ok || k != "selinux" || !strings.Contains(obj+detail, "permissive") {
		t.Fatalf("set-mode 审计不符：ok=%v kind=%q obj=%q detail=%q", ok, k, obj, detail)
	}
	k, obj, detail, ok = AuditOf("selinux", &Request{SELinux: &SELinuxReq{Action: "sync-config"}})
	if !ok || k != "selinux" || !strings.Contains(obj+detail, "同步") {
		t.Fatalf("sync-config 审计不符：ok=%v kind=%q obj=%q detail=%q", ok, k, obj, detail)
	}
	k, obj, detail, ok = AuditOf("selinux", &Request{SELinux: &SELinuxReq{Action: "apply-fix"}})
	if !ok || k != "selinux" || obj+detail == "" {
		t.Fatalf("apply-fix 审计不符：ok=%v kind=%q obj=%q detail=%q", ok, k, obj, detail)
	}
}

func TestServeEligibleSELinux(t *testing.T) {
	if !ServeEligible("selinux", &Request{SELinux: &SELinuxReq{Action: "status"}}) {
		t.Fatal("只读 selinux status 应走常驻 agent")
	}
	if !ServeEligible("selinux", &Request{}) {
		t.Fatal("空动作默认只读 status 应走常驻 agent")
	}
	for _, act := range []string{"set-mode", "sync-config", "apply-fix"} {
		if ServeEligible("selinux", &Request{SELinux: &SELinuxReq{Action: act}}) {
			t.Fatalf("变更类 selinux %s 不应走常驻 agent", act)
		}
	}
}

func TestB179AuditKindsIncludesDBMigrationKinds(t *testing.T) {
	want := map[string]string{
		"db-migrate":          "数据库迁移",
		"db-native-migration": "服务器端数据库迁移",
		"db-tools-install":    "安装迁移工具",
	}
	for k, label := range want {
		if got := AuditKinds[k]; got != label {
			t.Errorf("AuditKinds[%q] = %q, want %q", k, got, label)
		}
		if got := AuditKindText(k); got != label {
			t.Errorf("AuditKindText(%q) = %q, want %q", k, got, label)
		}
	}
	kind, obj, _, ok := AuditOf("db-tools-install", &Request{DBTools: "mysql"})
	if !ok || kind != "db-tools-install" || obj != "mysql" {
		t.Fatalf("AuditOf(db-tools-install) = (%q, %q, %v)", kind, obj, ok)
	}
	if _, known := AuditKinds[kind]; !known {
		t.Fatalf("AuditOf 返回的 %q 未登记到 AuditKinds", kind)
	}
}
