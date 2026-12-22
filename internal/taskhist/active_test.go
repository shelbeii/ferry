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

func TestCleanProtectedUsage(t *testing.T) {
	dir := t.TempDir()
	for _, r := range []*Record{rec("active-001", Running, 1), rec("finish-001", OK, 2)} {
		if err := Save(dir, r); err != nil {
			t.Fatal(err)
		}
	}
	_, used := Usage(dir)
	for _, limit := range []int64{0, used} {
		res := CleanWithUsage(dir, 0, limit, 0, "")
		if len(res.Removed) != 0 || res.Bytes != used || res.OverLimit {
			t.Fatalf("limit=%d used=%d result=%+v", limit, used, res)
		}
	}
	held := CleanWithUsage(dir, 0, 1, 0, "finish-001")
	if len(held.Removed) != 0 || !held.OverLimit {
		t.Fatal(held)
	}
	// 当总占用（运行中 + 已结束）略超上限时，必须优先清理已结束任务以回到配额以内。
	res := CleanWithUsage(dir, 0, used-1, 0, "")
	n, left := Usage(dir)
	if n != 1 || res.Bytes != left || res.OverLimit || len(res.Removed) != 1 || res.Removed[0] != "finish-001" {
		t.Fatalf("expected finish-001 pruned to get back under quota: n=%d left=%d res=%+v", n, left, res)
	}
	// 当上限小于受保护的运行中任务本身时，仍保持受保护并报告 OverLimit。
	resOver := CleanWithUsage(dir, 0, 1, 0, "")
	if !resOver.OverLimit || resOver.RunningCount != 1 || len(resOver.Removed) != 0 {
		t.Fatalf("expected protected running task to keep OverLimit: %+v", resOver)
	}
	if _, err := List(dir, true); err != nil {
		t.Fatal(err)
	}
	if res := CleanWithUsage(dir, 0, 1, 0, ""); res.OverLimit || res.Bytes != 0 {
		t.Fatal(res)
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
