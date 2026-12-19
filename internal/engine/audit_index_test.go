package engine

import (
	"bufio"
	"context"
	"fmt"
	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/proto"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReviewAuditCancelPreviewAndRotation(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	for _, actor := range []string{"alice", "bob", "carol"} {
		saveLocalAudit(proto.AuditEntry{Actor: actor, Project: "p", Target: "t", Kind: "file-read", Detail: "中文"})
	}
	q := proto.AuditQuery{Limit: 1, Query: "中文", Kinds: []string{"file-read"}}
	ctx, cancel := context.WithCancel(t.Context())
	_, err := LocalAuditPageContext(ctx, q, "p", "t", func(rows []proto.AuditEntry) {
		if len(rows) != 1 || rows[0].Actor != "carol" {
			t.Fatal(rows)
		}
		cancel()
	})
	if err == nil {
		t.Fatal("cancel ignored")
	}
	files, _ := os.ReadDir(filepath.Join(appdir.Dir(), "audit-pages"))
	if len(files) != 0 {
		t.Fatalf("temporary files %v", files)
	}
	page, err := LocalAuditPage(q, "p", "t")
	if err != nil || page.Total != 3 || page.Items[0].Actor != "carol" {
		t.Fatal(page, err)
	}
	if err := os.Rename(localAuditPath(), filepath.Join(appdir.Dir(), "audit-test.jsonl")); err != nil {
		t.Fatal(err)
	}
	saveLocalAudit(proto.AuditEntry{Actor: "new", Project: "p", Target: "t", Kind: "file-read", Detail: "中文"})
	q.Cursor = page.Next
	next, err := LocalAuditPage(q, "p", "t")
	if err != nil || next.Items[0].Actor != "bob" || next.Total != 3 {
		t.Fatal(next, err)
	}
	q.Cursor = ""
	newPage, err := LocalAuditPage(q, "p", "t")
	if err != nil || newPage.Total != 4 || newPage.Items[0].Actor != "new" {
		t.Fatal(newPage, err)
	}
	q.Actor = "alice"
	q.ExactActor = true
	matches, err := LocalAuditPage(q, "p", "t")
	if err != nil || matches.Total != 1 || matches.Items[0].Actor != "alice" {
		t.Fatal(matches, err)
	}
}

func BenchmarkReviewAuditFilter(b *testing.B) {
	b.Setenv("FERRY_HOME", b.TempDir())
	appdir.Reset()
	b.Cleanup(appdir.Reset)
	f, err := os.Create(localAuditPath())
	if err != nil {
		b.Fatal(err)
	}
	w := bufio.NewWriter(f)
	for i := range 400000 {
		if i%10 == 0 {
			fmt.Fprintln(w, `{"kind":"file-read"}`)
		} else {
			fmt.Fprintln(w, `{"kind":"tty"}`)
		}
	}
	if err := w.Flush(); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	var first time.Duration
	var total time.Duration
	b.ReportAllocs()
	for b.Loop() {
		start := time.Now()
		page, err := LocalAuditPageContext(b.Context(), proto.AuditQuery{Kind: "file-", Limit: 500}, "", "", func(rows []proto.AuditEntry) { first += time.Since(start) })
		total += time.Since(start)
		if err != nil || page.Total != 40000 || len(page.Items) != 500 {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(first.Microseconds())/float64(b.N), "preview-us")
	b.ReportMetric(float64(total.Microseconds())/float64(b.N), "ready-us")
}
