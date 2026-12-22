package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/proto"
)

// 在同一块的多行之间触发取消，不依赖磁盘速度或定时器精度。
type auditCancelAfter struct {
	context.Context
	remaining int
	cancel    context.CancelFunc
}

func (c *auditCancelAfter) Err() error {
	c.remaining--
	if c.remaining == 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestLocalAuditCancelDuringPreview(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	for range 64 {
		saveLocalAudit(proto.AuditEntry{Actor: "reader", Kind: "deploy", Project: "demo", Target: "one"})
	}
	q := proto.AuditQuery{Limit: 64}
	for _, paging := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		stop := &auditCancelAfter{ctx, 16, cancel}
		if paging {
			page, err := LocalAuditPageContext(stop, q, "demo", "one", func(rows []proto.AuditEntry) { t.Fatalf("发送了已取消的预览 %d", len(rows)) })
			if !errors.Is(err, context.Canceled) || len(page.Items) != 0 || page.Start != "" {
				t.Fatal(page, err)
			}
			files, _ := os.ReadDir(filepath.Join(home, "audit-pages"))
			if len(files) > 0 {
				t.Fatal(files)
			}
		} else {
			rows, err := LocalAuditLogContext(stop, q, "demo", "one")
			if !errors.Is(err, context.Canceled) || rows != nil {
				t.Fatal(rows, err)
			}
		}
		cancel()
	}
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := LocalAuditLogContext(expired, q, "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err := LocalAuditPageContext(expired, q, "", "", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	rows, err := LocalAuditLogContext(nil, q, "demo", "one")
	if err != nil || len(rows) != 64 {
		t.Fatal(len(rows), err)
	}
}
