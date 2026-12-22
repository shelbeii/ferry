package main

import (
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func TestKeepLocalRequiresFileConfirmation(t *testing.T) {
	for _, args := range [][]string{
		{"backup", "prod", "keep-local", "db", "db-20261220-010101.gz", "--yes"},
		{"backup", "prod", "keep-local", "db", "db-20261220-010101.gz", "--retry-policy", "token"},
		{"backup", "prod", "keep-local", "db", "--confirm-local", "token"},
	} {
		c, err := parseArgs(args[1:]) // backupCmd 收到的参数已去掉命令名
		if err != nil {
			t.Fatal(err)
		}
		if rc := backupCmd(c, nil, nil, nil, func(err error) int {
			if err.Error() != backupUsage {
				t.Fatalf("意外错误：%v", err)
			}
			return 1
		}); rc == 0 {
			t.Fatalf("确认信息不完整时应在连接服务器前拒绝：%v", args)
		}
	}
}

func TestRequireUploadScope(t *testing.T) {
	if !strings.Contains(usage, "run [名字] [--require-upload]") || !strings.Contains(backupUsage, "--require-upload") {
		t.Fatal("备份帮助缺少严格模式")
	}
	st := proto.BackupStatus{PendingUploads: 9, QueueError: "old", ManualRuns: map[string]proto.BackupRun{
		"docs": {OK: true, Uploaded: "s3://bucket/docs"}, "old": {OK: true, Uploaded: "s3://bucket/old", UploadError: "送达记录未保存"},
	}}
	if err := requireUploaded(st, "docs"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "missing", "old"} {
		if requireUploaded(st, name) == nil {
			t.Fatalf("错误确认 %q", name)
		}
	}
	delete(st.ManualRuns, "old")
	st.Items = []proto.BackupItemStatus{{BackupItem: proto.BackupItem{Name: "missing"}}}
	if requireUploaded(st, "") == nil {
		t.Fatal("未核实全部结果")
	}
	st.Items[0].Removed = true
	if err := requireUploaded(st, ""); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"status", "download", "restore"} {
		c, err := parseArgs([]string{"prod", op, "docs", "file", "--require-upload"})
		if err != nil {
			t.Fatal(err)
		}
		rc := backupCmd(c, nil, nil, nil, func(e error) int {
			if !strings.Contains(e.Error(), "仅用于 backup run") {
				t.Fatal(e)
			}
			return 1
		})
		if rc == 0 {
			t.Fatal(op)
		}
	}
}

func TestReviewStrictBackup(t *testing.T) {
	st := proto.BackupStatus{ManualRuns: map[string]proto.BackupRun{}}
	if requireUploaded(st, "") == nil {
		t.Fatal("unknown outcome")
	}
	for _, r := range []proto.BackupRun{{OK: true}, {OK: true, UploadError: "pending"}, {OK: false}, {OK: true, Uploaded: "s3://test"}} {
		st.ManualRuns["a"] = r
		if (requireUploaded(st, "") == nil) != (r.Uploaded != "") {
			t.Fatalf("%+v", r)
		}
	}
}

func TestReviewDesktopCommandFlags(t *testing.T) {
	for _, args := range [][]string{
		{"backup", "prod", "run", "db", "--require-upload"},
		{"backup", "prod", "status", "--with-files", "-c", "ferry.yaml"},
		{"backup", "prod", "retry-upload", "--retry-policy", "token"},
		{"backup", "prod", "keep-local", "db", "db-20261220-010101.gz", "--confirm-local", "token", "--yes"},
		{"audit", "prod", "--page", "--local", "--limit", "500", "--audit-preview"},
		{"forward", "drain", "abc123"},
	} {
		if _, err := parseArgs(args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
}
