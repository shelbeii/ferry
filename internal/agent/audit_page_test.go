package agent

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestAuditDeepOffset(t *testing.T) {
	sys := newFake(t)
	dir := filepath.Join(filepath.Dir(sys.root), "ferry-lib")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for i := range 4205 {
		if err := enc.Encode(proto.AuditEntry{Time: sys.now, Kind: "deploy", Object: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, auditFile), b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int{1900, 2000, 4100} {
		rows := auditEntries(t, sys, &proto.AuditQuery{Offset: offset, Limit: 100})
		if len(rows) != 100 || rows[0].Object != fmt.Sprint(4204-offset) || rows[99].Object != fmt.Sprint(4105-offset) {
			t.Fatalf("offset=%d got=%d", offset, len(rows))
		}
	}
}

func TestAuditSnapshotMixedSources(t *testing.T) {
	sys, dir := newFake(t), t.TempDir()
	a := &Agent{Sys: sys, req: &proto.Request{Project: "p", Target: "prod", FerryDir: dir}}
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(dir, auditFile)
	var data bytes.Buffer
	add := func(kind, actor, object string) {
		if err := json.NewEncoder(&data).Encode(proto.AuditEntry{Time: now, Kind: kind, Actor: actor, Object: object}); err != nil {
			t.Fatal(err)
		}
	}
	add("deploy", "A", "archived")
	archive := filepath.Join(dir, "archive")
	if err := os.WriteFile(archive, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if err := gzipFile(archive, filepath.Join(dir, "audit-20261210-000000.jsonl.gz")); err != nil {
		t.Fatal(err)
	}
	data.Reset()
	add("deploy", "A", "same")
	add("deploy", "A", "same")
	for i := range 2105 {
		add("file-save", "A", fmt.Sprint(i))
	}
	add("deploy", "AB", "wrong actor")
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	var journal bytes.Buffer
	for i := range 2105 {
		msg, _ := json.Marshal(proto.AuditEntry{Time: now.Add(time.Second), Kind: "control", Actor: "A", Object: fmt.Sprintf("j%d", i), Project: "p", Target: "prod"})
		if err := json.NewEncoder(&journal).Encode(map[string]string{"_UID": "42", "MESSAGE": proto.AuditJournalMarker + base64.RawStdEncoding.EncodeToString(msg)}); err != nil {
			t.Fatal(err)
		}
	}
	sys.shellOut = map[string]string{"journalctl -t ferry-audit --no-pager -o json": journal.String()}
	q := proto.AuditQuery{Page: true, Limit: 100, Actor: "A", ExactActor: true, Kinds: []string{"deploy", "control"}}
	first, err := a.auditPage(q)
	if err != nil || first.Total != 2108 || len(first.Items) != 100 || first.Items[0].Object != "j2104" {
		t.Fatalf("page 1: %v total=%d", err, first.Total)
	}
	// 翻页时原日志已经轮转，当前文件只剩一个同秒新增事件，系统日志也变了。
	if err := gzipFile(path, filepath.Join(dir, "audit-20261212-000000.jsonl.gz")); err != nil {
		t.Fatal(err)
	}
	data.Reset()
	add("deploy", "A", "new")
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	sys.shellOut = nil
	rows := first.Items
	for cursor := first.Next; cursor != ""; {
		q.Cursor = cursor
		page, err := a.auditPage(q)
		if err != nil || page.Total != 2108 || page.Start != first.Start {
			t.Fatalf("next: %v %d", err, page.Total)
		}
		rows = append(rows, page.Items...)
		cursor = page.Next
	}
	ids := map[string]bool{}
	if len(rows) != 2108 {
		t.Fatal(len(rows))
	}
	for i, r := range rows {
		if ids[r.RecordID] || r.RecordID == "" {
			t.Fatalf("duplicate id %s", r.RecordID)
		}
		ids[r.RecordID] = true
		want := "same"
		if i < 2105 {
			want = fmt.Sprintf("j%d", 2104-i)
		} else if i == 2107 {
			want = "archived"
		}
		if r.Object != want {
			t.Fatalf("row %d=%s want %s", i, r.Object, want)
		}
	}
	q.Actor = "changed"
	if _, err := a.auditPage(q); err == nil {
		t.Fatal("wrong query accepted")
	}
	q.Cursor = "../bad.0"
	if _, err := a.auditPage(q); err == nil {
		t.Fatal("bad cursor accepted")
	}
}
