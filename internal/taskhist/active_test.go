package taskhist

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReviewProtectRunningAndRecoverTargets(t *testing.T) {
	dir := t.TempDir()
	active := rec("active-001", Running, 1)
	active.TargetStates = []byte(`[{"target":"a","phase":"ok"},{"target":"b","phase":"switching"}]`)
	active.Release = "20261215-1"
	active.Operation = "deploy"
	if err := Save(dir, active); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "active-001.json"), old, old); err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		if err := Save(dir, rec(fmt.Sprintf("record-%d", i), OK, int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if ids := Clean(dir, 1, 0, 50, ""); len(ids) != 0 {
		t.Fatalf("wrong quota %v", ids)
	}
	if n, err := Delete(dir, active.ID); err != nil || n != 0 {
		t.Fatalf("deleted running record %d %v", n, err)
	}
	if n := CleanAll(dir); n != 50 {
		t.Fatal(n)
	}
	list, err := List(dir, true)
	if err != nil || len(list) != 1 || list[0].Release != active.Release || list[0].Status != Interrupted {
		t.Fatalf("%v %v", list, err)
	}
	r, err := Load(dir, active.ID)
	if err != nil || !strings.Contains(string(r.TargetStates), "switching") {
		t.Fatalf("missing targets %v / %v", r, err)
	}
}

func TestReviewTaskSummaryRebuild(t *testing.T) {
	dir := t.TempDir()
	r := rec("cached-01", OK, 1)
	if err := Save(dir, r); err != nil {
		t.Fatal(err)
	}
	file := summaryFile(dir, r.ID)
	for _, data := range []string{"{", `{"version":999}`} {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		items, err := List(dir, false)
		if err != nil || len(items) != 1 || items[0].Title != r.Title {
			t.Fatalf("rebuild %v %v", items, err)
		}
		fi, _ := os.Stat(filepath.Join(dir, r.ID+".json"))
		if _, ok := cachedSummary(dir, r.ID, fi); !ok {
			t.Fatal("cache not regenerated")
		}
	}
	if err := os.WriteFile(filepath.Join(dir, r.ID+".json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	list, _ := List(dir, false)
	if len(list) != 1 || list[0].Status != Interrupted || list[0].Error == "" {
		t.Fatal(list)
	}
}
func BenchmarkReviewTaskList(b *testing.B) {
	dir := b.TempDir()
	for i := range 50 {
		r := rec(fmt.Sprintf("cached-%d", i), OK, 1)
		r.Lines = []byte(`[{"msg":"` + strings.Repeat("x", 1<<20) + `"}]`)
		if err := Save(dir, r); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		items, err := List(dir, true)
		if err != nil || len(items) != 50 {
			b.Fatal(err)
		}
	}
}
