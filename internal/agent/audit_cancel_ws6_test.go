package agent

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestAuditTrailingAndMidGzCancelChecks(t *testing.T) {
	dir := t.TempDir()
	gzPath := filepath.Join(dir, "audit-20261222.jsonl.gz")
	f, err := os.Create(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	now := time.Now().UTC()
	for i := range 20 {
		line, _ := json.Marshal(proto.AuditEntry{Time: now.Add(time.Duration(i) * time.Second), Kind: "deploy", Actor: "alice"})
		_, _ = zw.Write(append(line, '\n'))
	}
	_ = zw.Close()
	_ = f.Close()

	// 1. .gz 扫描中途取消必须立刻返回 context.Canceled
	calls := 0
	_, _, err = readAuditFileBack(gzPath, proto.AuditQuery{}, newAuditPrefilter(proto.AuditQuery{}), 100, func() bool {
		calls++
		return calls >= 5
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf(".gz 中途取消应返回 context.Canceled，实际：%v", err)
	}

	// 2. .gz 扫描尾段取消（恰好在最后一行之后才置位）仍须返回 context.Canceled
	calls = 0
	_, _, err = readAuditFileBack(gzPath, proto.AuditQuery{}, newAuditPrefilter(proto.AuditQuery{}), 100, func() bool {
		calls++
		return calls > 20
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf(".gz 尾段取消应返回 context.Canceled，实际：%v", err)
	}

	// 3. readAuditWindow 返回前已取消必须返回 context.Canceled
	plain := filepath.Join(dir, auditFile)
	line, _ := json.Marshal(proto.AuditEntry{Time: now, Kind: "deploy", Actor: "alice"})
	if err := os.WriteFile(plain, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	winCalls := 0
	_, err = readAuditWindow(dir, proto.AuditQuery{Limit: 10}, func() bool {
		winCalls++
		return winCalls >= 2
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("readAuditWindow 尾段取消应返回 context.Canceled，实际：%v", err)
	}

	// 4. scanAuditFiles 与 scanLoginAudit 入口取消立即返回 context.Canceled
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fake := newFake(t)
	a := &Agent{Sys: ctxSys{System: fake, ctx: ctx}, Out: io.Discard, req: &proto.Request{Root: fake.root}}
	if err := a.scanAuditFiles(dir, func(proto.AuditEntry) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("scanAuditFiles 入口取消应返回 context.Canceled：%v", err)
	}
	if err := a.scanLoginAudit(proto.AuditQuery{}, func(proto.AuditEntry) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("scanLoginAudit 入口取消应返回 context.Canceled：%v", err)
	}
	if rc := a.auditCmd(); rc == 0 {
		t.Fatal("已取消的 auditCmd() 不应返回成功")
	}
}
