package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/gitinfo"
	"github.com/captain/ferry/internal/proto"
)

// 同一个仓库、同一对提交的应用只查一次 git（一次预览里十几个应用不用各跑一遍）。
func TestChangesFromCachesGitRanges(t *testing.T) {
	calls := 0
	saved := betweenCommits
	betweenCommits = func(dir, from, to string, max int) gitinfo.Range {
		calls++
		return gitinfo.Range{Known: true, Ahead: 1}
	}
	defer func() { betweenCommits = saved }()
	git := gitinfo.Info{Top: "/repo", Commit: "local"}
	rels := []proto.AppReleases{
		{App: "a", Releases: []proto.ReleaseInfo{{ReleaseMeta: proto.ReleaseMeta{Commit: "online"}, Current: true}}},
		{App: "b", Releases: []proto.ReleaseInfo{{ReleaseMeta: proto.ReleaseMeta{Commit: "online"}, Current: true}}},
		{App: "c", Releases: []proto.ReleaseInfo{{ReleaseMeta: proto.ReleaseMeta{Commit: "older"}, Current: true}}},
	}
	changesFrom(DeployGit{"a": git, "b": git, "c": git}, rels, nil)
	if calls != 2 {
		t.Fatalf("git 查询了 %d 次，应只查 2 次（同一起点只查一次）", calls)
	}
}

func TestChangesFrom(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("没有 git")
	}
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=张三", "GIT_AUTHOR_EMAIL=a@b", "GIT_COMMITTER_NAME=张三", "GIT_COMMITTER_EMAIL=a@b")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v：%v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	var hashes []string
	for _, m := range []string{"第一版", "修好登录", "加上导出"} {
		os.WriteFile(filepath.Join(dir, "f.txt"), []byte(m), 0o644)
		run("add", ".")
		run("commit", "-q", "-m", m)
		hashes = append(hashes, run("rev-parse", "HEAD"))
	}
	git := gitinfo.Read(dir)
	rel := func(app, commit string) proto.AppReleases {
		return proto.AppReleases{App: app, Releases: []proto.ReleaseInfo{{ReleaseMeta: proto.ReleaseMeta{ID: "20261025-100000-aaaa", Commit: commit}, Current: true}}}
	}
	all := DeployGit{"api": git, "web": git, "job": git, "new": git, "plain": {}}
	cs := changesFrom(all, []proto.AppReleases{
		rel("api", hashes[0]),
		rel("web", hashes[2]),
		rel("job", strings.Repeat("ab", 20)),
		{App: "new"},
	}, nil)
	api := cs[0]
	if !api.Known || api.Ahead != 2 || len(api.Commits) != 2 || api.Commits[0].Subject != "加上导出" || api.Commits[0].Author != "张三" || api.Warn {
		t.Fatalf("api：%+v", api)
	}
	if cs[1].Note != "和线上是同一个提交" || cs[1].Ahead != 0 {
		t.Fatalf("web：%+v", cs[1])
	}
	if !cs[2].Warn || !strings.Contains(cs[2].Note, "不在本地仓库里") {
		t.Fatalf("job：%+v", cs[2])
	}
	if cs[3].Note != "第一次部署" {
		t.Fatalf("new：%+v", cs[3])
	}
	// 不在 git 仓库里的应用（如没有用 git 管理的前端）：不拿别的应用的仓库比
	if p := changesFrom(all, []proto.AppReleases{rel("plain", hashes[0])}, nil)[0]; p.Note != "本地不是 git 仓库，看不到提交" || p.Local.Commit != "" {
		t.Fatalf("plain：%+v", p)
	}

	// 本地退回到第二个提交：线上（第三个）有本地没有的提交，部署会把它去掉
	run("checkout", "-q", hashes[1])
	cs = changesFrom(DeployGit{"api": gitinfo.Read(dir)}, []proto.AppReleases{rel("api", hashes[2])}, nil)
	if c := cs[0]; !c.Warn || c.Behind != 1 || !strings.Contains(c.Note, "会把它们去掉") {
		t.Fatalf("%+v", c)
	}
}

func TestDeploymentReviewRollbackPoints(t *testing.T) {
	rel := proto.AppReleases{App: "api", Legacy: true, Releases: []proto.ReleaseInfo{
		{ReleaseMeta: proto.ReleaseMeta{ID: "failed"}, Failed: true},
		{ReleaseMeta: proto.ReleaseMeta{ID: "v2"}, Current: true},
		{ReleaseMeta: proto.ReleaseMeta{ID: "v1"}},
	}}
	if got := strings.Join(changesFrom(nil, []proto.AppReleases{rel}, nil)[0].RollbackPoints, ","); got != "v2,v1,接管前" {
		t.Fatal(got)
	}
	plans := []*targetPlan{
		{t: &config.Target{Name: "prod", User: "alice", Host: "example.org", Port: 2222, Sudo: true}, apps: []*config.App{{Name: "api"}}, before: map[string]string{"api": "v2"}},
		{t: &config.Target{Name: "other", Production: true}, apps: []*config.App{{Name: "api"}}},
	}
	text := deploymentPreview(plans, rolloutPlan{batch: 1, onFailure: "stop"}, false)
	for _, part := range []string{"prod（非生产）", "other（生产）", "alice@example.org:2222", "构建前", "每批最多 1 台", "stop", "api=v2", "未能确认"} {
		if !strings.Contains(text, part) {
			t.Fatal(text)
		}
	}
}
