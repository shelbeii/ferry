package engine

import (
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func TestRollbackPreviewFollowsAgentHistory(t *testing.T) {
	prev := "v1"
	report := proto.AppReleases{Previous: &prev, Releases: []proto.ReleaseInfo{
		{ReleaseMeta: proto.ReleaseMeta{ID: "v4"}, Current: true},
		{ReleaseMeta: proto.ReleaseMeta{ID: "v3"}},
		{ReleaseMeta: proto.ReleaseMeta{ID: "v1"}},
	}}
	check := func(to, want string) {
		t.Helper()
		cur, got, err := resolveRollbackPreview(report, to)
		if err != nil || cur != "v4" || got != want {
			t.Fatalf("current=%q to=%q got=%q want=%q err=%v", cur, to, got, want, err)
		}
	}
	check("", "v1")
	check("v3", "v3")
	report.Releases[2].Failed = true
	if _, _, err := resolveRollbackPreview(report, ""); err == nil {
		t.Fatal("失败版本不得作为前驱")
	}
	prev = ""
	if _, _, err := resolveRollbackPreview(report, ""); err == nil {
		t.Fatal("明确无前驱时不能自行选 v3")
	}
	report.Legacy = true
	check("", "legacy")
	report.Previous = nil
	check("", "v3")
}
