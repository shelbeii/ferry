package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/captain/ferry/internal/build"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/gitinfo"
)

// DeployGit 这次部署的各应用的代码提交（应用名 → 提交信息）。应用的代码在哪个仓库，看它的构建目录、再看产物所在的目录；
// 都不在 git 仓库里的应用没有提交信息（Commit 为空）。配置文件所在的仓库不算：配置文件放在后端仓库里、
// 前端不在 git 里时，前端不能记成后端的提交。
type DeployGit map[string]gitinfo.Info

// appGits 读出要部署的各应用的提交信息（同一个目录只读一次）。
func appGits(f *config.File, plans []*targetPlan) DeployGit {
	cache := map[string]gitinfo.Info{}
	read := func(dir string) gitinfo.Info {
		if g, ok := cache[dir]; ok {
			return g
		}
		g := gitinfo.Read(dir)
		cache[dir] = g
		return g
	}
	out := DeployGit{}
	for _, p := range plans {
		for _, it := range p.items {
			a := it.app
			g := out[a.Name]
			sawCheck := false
			allNotRepo := true
			unknown := func(reason string) {
				if g.Unverified == "" {
					g.Unverified = reason
				}
			}
			check := func(label, dir string) {
				sawCheck = true
				if dir == "" {
					allNotRepo = false
					unknown(label + "找不到可核实的目录")
					return
				}
				x := read(dir)
				if !x.NotRepo {
					allNotRepo = false
				}
				if x.Unverified != "" {
					unknown(label + " " + dir + " " + x.Unverified)
				}
				if g.Commit == "" && x.Commit != "" {
					prior := g.Unverified
					g = x
					g.Unverified = prior
					g.Files = append([]string(nil), x.Files...)
				} else if x.Dirty && g.Top != x.Top {
					g.Dirty = true
					for _, name := range x.Files {
						entry := x.Top + " " + name
						if len(g.Files) < 20 && !slices.Contains(g.Files, entry) {
							g.Files = append(g.Files, entry)
						}
					}
				}
			}
			steps, err := build.Plan(f, p.t, []*config.App{a})
			if err != nil {
				unknown("无法解析构建步骤")
			}
			for _, s := range steps {
				check("构建目录", s.Workdir)
			}
			checkPath := func(label, raw string) {
				name, err := localScope(f, p.t, a).Expand(raw)
				if err != nil || strings.TrimSpace(name) == "" {
					unknown("无法解析" + label)
					return
				}
				check(label, existingDir(f.LocalPath(name)))
			}
			if a.Docker != nil {
				if strings.TrimSpace(a.Docker.Build) != "" {
					checkPath("Docker 构建目录", a.Docker.Build)
				} else if len(steps) == 0 {
					unknown("使用现成镜像，没有可核实的本地 Git 构建目录")
				}
			}
			if a.Compose != nil {
				for _, file := range a.Compose.File {
					checkPath("Compose 文件", file)
				}
			}
			if it.local != "" {
				check("产物", existingDir(it.local))
			}
			for _, file := range it.files {
				check("附带文件", existingDir(file.Local))
			}
			if g.Commit == "" {
				if sawCheck && allNotRepo {
					g.NotRepo = true
				}
				unknown("找不到可核实的 Git 构建目录")
			}
			out[a.Name] = g
		}
	}
	return out
}

func (e *Engine) verifyDeployGit(git DeployGit) error {
	apps := make([]string, 0, len(git))
	for app := range git {
		apps = append(apps, app)
	}
	sort.Strings(apps)
	for _, app := range apps {
		src := git[app]
		if src.Unverified != "" {
			if e.File.Git.RequireClean {
				return fmt.Errorf("%s 的构建来源无法核实（git.requireClean）：%s", app, src.Unverified)
			}
			e.Rep.Warn("%s 的构建来源无法核实：%s", app, src.Unverified)
		}
	}
	repos, _ := git.Repos()
	for _, r := range repos {
		if !r.Dirty {
			continue
		}
		where := ""
		if len(repos) > 1 {
			where = "（" + strings.Join(r.Apps, "、") + " 的仓库 " + r.Top + "）"
		}
		if e.File.Git.RequireClean {
			return fmt.Errorf("工作区有未提交的修改%s（git.requireClean）：%s", where, strings.Join(r.Files, ", "))
		}
		e.Rep.Warn("工作区有未提交的修改%s，会记入部署记录（%s）", where, strings.Join(r.Files, ", "))
	}
	return nil
}

// repoGit 一个仓库和这次部署里用它的应用。
type repoGit struct {
	gitinfo.Info
	Apps []string
}

// Repos 用到的仓库（按仓库目录、提交分开，按应用名排序）；没在仓库里的应用在 none 里。
func (g DeployGit) Repos() (repos []repoGit, none []string) {
	names := make([]string, 0, len(g))
	for n := range g {
		names = append(names, n)
	}
	sort.Strings(names)
	at := map[string]int{}
	for _, n := range names {
		x := g[n]
		if x.Commit == "" {
			none = append(none, n)
			continue
		}
		k := x.Top + "|" + x.Commit
		if i, ok := at[k]; ok {
			if x.Dirty {
				repos[i].Dirty = true
				seen := make(map[string]bool, len(repos[i].Files))
				for _, f := range repos[i].Files {
					seen[f] = true
				}
				for _, f := range x.Files {
					if len(repos[i].Files) >= 20 {
						break
					}
					if !seen[f] {
						seen[f] = true
						repos[i].Files = append(repos[i].Files, f)
					}
				}
			}
			if repos[i].Unverified == "" {
				repos[i].Unverified = x.Unverified
			}
			repos[i].Apps = append(repos[i].Apps, n)
			continue
		}
		at[k] = len(repos)
		x.Files = append([]string(nil), x.Files...)
		repos = append(repos, repoGit{Info: x, Apps: []string{n}})
	}
	return
}

// Common 所有应用都是同一个仓库的同一个提交时就是它（有应用不在仓库里时不算）。
func (g DeployGit) Common() (gitinfo.Info, bool) {
	repos, none := g.Repos()
	if len(repos) == 1 && len(none) == 0 {
		return repos[0].Info, true
	}
	return gitinfo.Info{}, false
}

// Short 提交摘要。无法核实的来源须保留标记，即使同一应用有其他可读的提交。
func (g DeployGit) Short() string {
	if c, ok := g.Common(); ok {
		return c.Short()
	}
	repos, none := g.Repos()
	if len(repos) == 0 && !g.hasUnverified() {
		return "-"
	}
	var parts []string
	for _, r := range repos {
		parts = append(parts, strings.Join(r.Apps, "、")+" "+r.Short())
	}
	for _, name := range none {
		label := "不在 git 里"
		if g[name].Unverified != "" {
			label = "来源未核实"
		}
		parts = append(parts, name+" "+label)
	}
	return strings.Join(parts, "，")
}

func (g DeployGit) hasUnverified() bool {
	for _, info := range g {
		if info.Unverified != "" {
			return true
		}
	}
	return false
}

// Describe 确认框里给人看的几行：代码在哪个分支、哪个提交，有没有没提交的修改。
func (g DeployGit) Describe() []string {
	repos, none := g.Repos()
	one := len(repos) == 0 || (len(repos) == 1 && len(none) == 0) // 不用按应用分开写
	var out []string
	for _, r := range repos {
		line := "代码"
		if !one {
			line += "（" + strings.Join(r.Apps, "、") + "）"
		}
		branch := r.Branch
		if branch == "" {
			branch = "-"
		}
		line += fmt.Sprintf("：%s 分支，提交 %s", branch, r.Short())
		if r.Dirty {
			line += fmt.Sprintf("，有 %d 个文件改了没提交", len(r.Files))
		}
		out = append(out, line)
	}
	for _, name := range none {
		label := "代码"
		if !one || len(none) > 1 {
			label += "（" + name + "）"
		}
		if reason := g[name].Unverified; reason != "" {
			out = append(out, label+"：来源未核实，"+reason)
		} else {
			out = append(out, label+"：不在 git 仓库里，看不到提交")
		}
	}
	for _, r := range repos {
		for _, name := range r.Apps {
			if reason := g[name].Unverified; reason != "" {
				out = append(out, "来源未核实（"+name+"）："+reason)
			}
		}
	}
	return out
}

// existingDir 路径本身（是目录时）或离它最近的已存在的上级目录（产物可能还没构建出来）。
func existingDir(p string) string {
	for p != "" {
		if st, err := os.Stat(p); err == nil {
			if st.IsDir() {
				return p
			}
			return filepath.Dir(p)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return ""
		}
		p = parent
	}
	return ""
}

// DeployPreview 部署前给人看的信息：代码的提交、要执行的构建命令（按顺序，相同的只算一次）。不连服务器、不构建。
func (e *Engine) DeployPreview(target string, names []string) (DeployGit, []*build.Step, error) {
	t, err := e.File.Target(target)
	if err != nil {
		return nil, nil, err
	}
	apps, err := e.File.Select(t, names)
	if err != nil {
		return nil, nil, err
	}
	p := &targetPlan{t: t, apps: apps}
	for _, a := range apps {
		local, err := LocalArtifact(e.File, t, a)
		if err != nil {
			return nil, nil, err
		}
		files, err := LocalFiles(e.File, t, a)
		if err != nil {
			return nil, nil, err
		}
		p.items = append(p.items, &item{app: a, local: local, files: files})
	}
	steps, err := build.Plan(e.File, t, apps)
	return appGits(e.File, []*targetPlan{p}), steps, err
}

// BuildLogFile 一次构建的日志（本机）。
type BuildLogFile struct {
	Name string    `json:"name"`
	Path string    `json:"path"`
	Time time.Time `json:"time"`
	Size int64     `json:"size"`
}

// BuildLogs 本项目最近的构建日志，新的在前，最多 n 个。
func (e *Engine) BuildLogs(n int) []BuildLogFile {
	dir := filepath.Join(e.ProjectDir(), "logs")
	ents, _ := os.ReadDir(dir)
	var out []BuildLogFile
	for _, ent := range ents {
		name := ent.Name()
		if ent.IsDir() || !strings.HasPrefix(name, "build-") || !strings.HasSuffix(name, ".log") {
			continue
		}
		if fi, err := ent.Info(); err == nil {
			out = append(out, BuildLogFile{Name: name, Path: filepath.Join(dir, name), Time: fi.ModTime(), Size: fi.Size()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name }) // 文件名里有时间
	if len(out) > n {
		out = out[:n]
	}
	return out
}
