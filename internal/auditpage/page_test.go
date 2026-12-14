package auditpage

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestAuditPageLifecycle(t *testing.T) {
	root := t.TempDir()
	q := proto.AuditQuery{Page: true, Limit: 1}
	now := time.Now()
	const marker = "test-only-sensitive-audit"
	rows := func(emit Emit) error {
		for _, delta := range []int{0, 3, 1, 2} {
			if err := emit(proto.AuditEntry{Actor: marker, Time: now.Add(time.Duration(delta) * time.Second)}); err != nil {
				return err
			}
		}
		return nil
	}
	first, err := Read(root, "source", q, rows, nil)
	if err != nil || first.Total != 4 || first.Next == "" || !first.Items[0].Time.Equal(now.Add(3*time.Second)) {
		t.Fatalf("first: %+v %v", first, err)
	}
	dir := filepath.Join(root, "audit-pages")
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	p := filepath.Join(dir, files[0].Name())
	data, err := os.ReadFile(p)
	if err != nil || bytes.Contains(data, []byte(marker)) || strings.Contains(p, strings.Split(first.Start, ".")[0]) {
		t.Fatal("快照落盘错误", err)
	}
	q.Cursor = first.Next
	if _, err := Read(root, "other", q, nil, nil); err == nil {
		t.Fatal("跨来源复用游标")
	}
	next, err := Read(root, "source", q, nil, nil)
	if err != nil || !next.Items[0].Time.Equal(now.Add(2*time.Second)) {
		t.Fatal(err, next)
	}
	data[0] ^= 1
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
	q.Cursor = first.Start
	q.Limit = 10
	if _, err := Read(root, "source", q, nil, nil); err == nil {
		t.Fatal("损坏的快照不应返回成功")
	}
	old := now.Add(-ttl - time.Minute)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(root, "source", q, nil, nil); err != expired {
		t.Fatal(err)
	}
	q.Cursor = ""
	if _, err := Read(root, "source", q, rows, func() bool { return true }); err == nil {
		t.Fatal("取消未生效")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}
