package engine

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/gitinfo"
	"github.com/captain/ferry/internal/proto"
)

type captureWarnReporter struct {
	warns []string
	infos []string
}

func (r *captureWarnReporter) Step(string, ...any) {}
func (r *captureWarnReporter) Warn(format string, a ...any) {
	r.warns = append(r.warns, strings.TrimSpace(format))
}
func (r *captureWarnReporter) Info(format string, a ...any) {
	r.infos = append(r.infos, strings.TrimSpace(format))
}
func (r *captureWarnReporter) Error(string, ...any)          {}
func (r *captureWarnReporter) Event(string, proto.Event)     {}
func (r *captureWarnReporter) Progress(string, int64, int64) {}
func (r *captureWarnReporter) BuildOutput() io.Writer        { return io.Discard }
func (r *captureWarnReporter) Confirm(string) bool           { return true }
func (r *captureWarnReporter) Secret(string) (string, bool)  { return "", false }

func TestDeployRejectsMismatchedReviewDigest(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, config.DefaultFileName)
	if err := os.WriteFile(p, []byte(`
version: 1
project: shop
targets:
  dev: { host: 10.0.0.1, root: /opt/shop, runAs: shop }
apps:
  - { name: api, type: binary, artifact: { path: ./api } }
`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{File: f, Rep: &captureWarnReporter{}}
	_, err = e.Deploy([]string{"dev"}, nil, DeployOptions{ReviewDigest: "stale-digest"})
	if err == nil || !strings.Contains(err.Error(), "审阅后已发生变化") {
		t.Fatalf("expected stale reviewDigest rejection, got: %v", err)
	}
}

func TestDeployGitReposMergesDirtyFilesAcrossApps(t *testing.T) {
	g := DeployGit{
		"api": {Commit: "11111111", Top: "/repo", Dirty: true, Files: []string{"M a.go"}},
		"web": {Commit: "11111111", Top: "/repo", Dirty: true, Files: []string{"M a.go", "/other M b.ts"}},
	}
	repos, none := g.Repos()
	if len(none) != 0 || len(repos) != 1 || len(repos[0].Files) != 2 {
		t.Fatalf("expected merged deduplicated dirty files across apps sharing repo: repos=%+v none=%v", repos, none)
	}
}

func TestReportChangesWarnsOnFirstDeployWhenWarnTrue(t *testing.T) {
	rep := &captureWarnReporter{}
	e := &Engine{Rep: rep}
	e.ReportChanges("prod", []AppChange{{
		App:   "api",
		Note:  "来源未核实",
		Warn:  true,
		Local: gitinfo.Info{Unverified: "不在 Git 仓库中"},
	}})
	if len(rep.warns) != 1 || len(rep.infos) != 0 {
		t.Fatalf("expected Warn (not Info) when c.Online==nil && c.Warn==true: warns=%v infos=%v", rep.warns, rep.infos)
	}
}

func TestSetKeepsWithReviewRejectsStaleDigestAndReturnsUpdatedDigest(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, config.DefaultFileName)
	origYAML := `version: 1
project: shop
targets:
  dev: { host: 10.0.0.1, root: /opt/shop, runAs: shop }
apps:
  - name: api
    type: binary
    artifact:
      path: ./api
`
	if err := os.WriteFile(p, []byte(origYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	origDigest := f.ReviewDigest()
	e := &Engine{File: f, Rep: &captureWarnReporter{}}

	// 1. 审阅摘要不匹配时必须拒绝写入，且原文件保持不变
	if _, err := e.SetKeepsWithReview(map[string][]*config.KeepItem{"api": {{Path: "uploads"}}}, "wrong-digest"); err == nil || !strings.Contains(err.Error(), "审阅后已变更") {
		t.Fatalf("expected stale digest error, got: %v", err)
	}
	afterReject, _ := os.ReadFile(p)
	if string(afterReject) != origYAML {
		t.Fatal("stale digest rejection must not mutate ferry.yaml")
	}

	// 2. 审阅摘要匹配时写入成功，并返回与新文件内容一致的最新 reviewDigest
	newDigest, err := e.SetKeepsWithReview(map[string][]*config.KeepItem{"api": {{Path: "uploads"}}}, origDigest)
	if err != nil {
		t.Fatalf("expected matching digest keep write to succeed: %v", err)
	}
	reloaded, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if newDigest == origDigest || newDigest != reloaded.ReviewDigest() {
		t.Fatalf("returned reviewDigest mismatch: got=%q reloaded=%q orig=%q", newDigest, reloaded.ReviewDigest(), origDigest)
	}
}

func TestConfirmTargetVersionsDoesNotRetryOnRestarting(t *testing.T) {
	origStatus := drainStatus
	t.Cleanup(func() { drainStatus = origStatus })
	calls := 0
	unhealthy := false
	drainStatus = func(_ *targetPlan, _ []proto.AppSpec) ([]proto.AppStatus, error) {
		calls++
		return []proto.AppStatus{{
			Name:    "api",
			Type:    proto.TypeDocker,
			Current: &proto.ReleaseMeta{ID: "r1"},
			Healthy: &unhealthy,
			Problem: "容器未运行（restarting，退出码 1）",
		}}, nil
	}
	e := &Engine{Rep: &captureWarnReporter{}}
	p := &targetPlan{
		t:     &config.Target{Name: "web1"},
		items: []*item{{spec: proto.AppSpec{Name: "api", Type: proto.TypeDocker}}},
	}
	err := e.confirmTargetVersions(p, map[string]string{"api": "r1"})
	if err == nil || !strings.Contains(err.Error(), "restarting") {
		t.Fatalf("expected immediate failure on restarting container, got: %v", err)
	}
	if calls != 1 {
		t.Fatalf("restarting container must not trigger 15s starting retry loop, got %d status calls", calls)
	}
}
