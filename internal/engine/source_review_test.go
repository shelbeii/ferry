package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/gitinfo"
	"github.com/captain/ferry/internal/proto"
)

func TestRequireCleanSources(t *testing.T) {
	root := t.TempDir()
	code, extra := filepath.Join(root, "code"), filepath.Join(root, "extra")
	gitRepo(t, code)
	gitRepo(t, extra)
	if err := os.WriteFile(filepath.Join(extra, "new"), []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	app := &config.App{Name: "api", Type: "binary", Artifact: config.Artifact{Path: "code/a.txt"}}
	f := &config.File{Dir: root, Project: "test", Apps: []*config.App{app}, Targets: map[string]*config.Target{"dev": {Name: "dev", Host: "127.0.0.1"}}}
	report := &recRep{}
	e := Engine{File: f, Rep: report}
	preview := func() DeployGit {
		t.Helper()
		g, _, err := e.DeployPreview("dev", []string{"api"})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	f.Git.RequireClean = true
	if err := e.verifyDeployGit(preview()); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"附带文件", "Compose"} {
		if source == "附带文件" {
			app.Artifact.Files = []*config.ExtraFile{{From: "extra/a.txt", To: "config.txt"}}
		} else {
			app.Artifact = config.Artifact{}
			app.Type = "compose"
			app.Compose = &config.Compose{File: config.StringList{"code/a.txt", "extra/a.txt"}}
		}
		g := preview()
		if err := e.verifyDeployGit(g); err == nil || !strings.Contains(err.Error(), "new") || !g["api"].Dirty {
			t.Fatalf("%s %+v: %v", source, g, err)
		}
	}
	app.Type = "binary"
	app.Compose = nil
	app.Build = &config.BuildRef{Inline: &config.Build{Name: "build", Workdir: "code", Command: "echo done"}}
	app.Artifact.Path = "dist/app.jar"
	g := preview()
	if x := g["api"]; x.Commit == "" || !strings.Contains(x.Unverified, "产物") || !strings.Contains(g.Short(), "未核实") || !strings.Contains(strings.Join(g.Describe(), ""), "未核实") {
		t.Fatalf("%+v", g)
	}
	if err := e.verifyDeployGit(g); err == nil || !strings.Contains(err.Error(), "git.requireClean") {
		t.Fatal(err)
	}
	f.Git.RequireClean = false
	if err := e.verifyDeployGit(g); err != nil || len(report.warns) == 0 {
		t.Fatal(err, report.warns)
	}
	app.Build = nil
	app.Artifact = config.Artifact{}
	app.Type = "docker"
	app.Docker = &config.Docker{Image: "example"}
	f.Git.RequireClean = true
	g = preview()
	if err := e.verifyDeployGit(g); err == nil || !strings.Contains(err.Error(), "现成镜像") {
		t.Fatal(err)
	}
	app.Docker.Build = "code"
	if err := e.verifyDeployGit(preview()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	g = preview()
	if err := e.verifyDeployGit(g); err == nil || !strings.Contains(err.Error(), "Git 命令") {
		t.Fatal(err)
	}
	change := changesFrom(g, []proto.AppReleases{{App: "api"}}, nil)[0]
	if !change.Warn || !strings.Contains(change.Note, "Git 命令") || strings.Contains(change.Note, "不是 git") {
		t.Fatal(change.Note)
	}
}

func TestMixedGitGroupRetainsUnverified(t *testing.T) {
	clean := gitinfo.Info{Top: "repo", Commit: "123456789"}
	partial := clean
	partial.Unverified = "附带文件"
	g := DeployGit{"a": clean, "b": partial}
	if x, ok := g.Common(); !ok || x.Unverified == "" || !strings.Contains(g.Short(), "未核实") || !strings.Contains(strings.Join(g.Describe(), ""), "（b）：附带文件") {
		t.Fatal(g.Describe())
	}
	c := changesFrom(g, []proto.AppReleases{{App: "b"}}, nil)[0]
	if !c.Warn || !strings.Contains(c.Note, "附带文件") {
		t.Fatal(c)
	}
}
