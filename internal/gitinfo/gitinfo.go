// Package gitinfo 读取本地工作区的提交信息（写进部署记录）。
package gitinfo

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Info 工作区状态。不是 git 仓库时 Commit 为空。
type Info struct {
	Commit     string   `json:"commit"`
	Branch     string   `json:"branch"`
	Tag        string   `json:"tag,omitempty"`
	NotRepo    bool     `json:"notRepo,omitempty"`
	Unverified string   `json:"unverified,omitempty"`
	Dirty      bool     `json:"dirty"`
	Files      []string `json:"files,omitempty"` // 未提交的文件（最多 20 个）
	Top        string   `json:"top,omitempty"`   // 仓库根目录
}

// Read 读取 dir 所在仓库的信息。
func Read(dir string) Info {
	var in Info
	out, err := git(dir, "rev-parse", "HEAD")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			in.Unverified = "找不到 Git 命令，请检查安装和 PATH"
			return in
		}
		if inside, ierr := gitCombined(dir, "rev-parse", "--is-inside-work-tree"); ierr != nil && strings.Contains(strings.ToLower(inside), "not a git repository") {
			in.NotRepo = true
			in.Unverified = "不在 Git 仓库中"
			return in
		}
		in.Unverified = "无法读取 Git 提交，请检查仓库和 HEAD"
		return in
	}
	in.Commit = out
	in.Branch, _ = git(dir, "rev-parse", "--abbrev-ref", "HEAD")
	in.Tag, _ = git(dir, "describe", "--tags", "--exact-match")
	in.Top, _ = git(dir, "rev-parse", "--show-toplevel")
	if st, err := git(dir, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none"); err != nil || in.Top == "" {
		in.Unverified = "无法核实 Git 工作区状态"
	} else if st != "" {
		in.Dirty = true
		for _, l := range strings.Split(st, "\n") {
			if len(in.Files) == 20 {
				break
			}
			in.Files = append(in.Files, strings.TrimSpace(l))
		}
	}
	return in
}

// ShortHash 纯提交号前 8 位（不带 * 或 -，适合嵌入镜像标签和变量占位符）。
func (i Info) ShortHash() string {
	if len(i.Commit) > 8 {
		return i.Commit[:8]
	}
	return i.Commit
}

// Short 提交号前 8 位（带 * 表示有未提交修改）。
func (i Info) Short() string {
	if i.Commit == "" && i.Unverified != "" {
		return "未核实"
	}
	if i.Commit == "" {
		return "-"
	}
	s := i.Commit
	if len(s) > 8 {
		s = s[:8]
	}
	if i.Dirty {
		s += "*"
	}
	if i.Unverified != "" {
		s += "（来源未核实）"
	}
	return s
}

func gitEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "LC_ALL=") || strings.HasPrefix(kv, "LC_MESSAGES=") ||
			strings.HasPrefix(kv, "LANGUAGE=") || strings.HasPrefix(kv, "LANG=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "LC_ALL=C", "LANGUAGE=C")
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv()
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func gitCombined(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Commit 一个提交。
type Commit struct {
	Hash    string `json:"hash"` // 前 8 位
	Author  string `json:"author"`
	Date    string `json:"date"` // 2006-01-02
	Subject string `json:"subject"`
}

// Range from（线上的提交）到 to（本地的）之间：to 比 from 多的提交（新的在前，最多 max 个）、各自多几个。
// known：from 在本地仓库里（别的电脑上提交、还没拉下来的不在）。
type Range struct {
	Known   bool     `json:"known"`
	Ahead   int      `json:"ahead"`  // 这次要上线、线上还没有的提交
	Behind  int      `json:"behind"` // 线上有、本地没有的提交（线上是别的分支、或比本地新）
	Commits []Commit `json:"commits"`
}

func validGitRef(ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || strings.ContainsAny(ref, " \t\r\n\x00") {
		return false
	}
	for i := 0; i < len(ref); i++ {
		if ref[i] < 0x20 || ref[i] == 0x7f {
			return false
		}
	}
	return true
}

// Between 两个提交之间的提交。
func Between(dir, from, to string, max int) Range {
	var r Range
	if !validGitRef(from) || !validGitRef(to) {
		return r
	}
	if _, err := git(dir, "cat-file", "-e", from+"^{commit}"); err != nil {
		return r
	}
	if _, err := git(dir, "cat-file", "-e", to+"^{commit}"); err != nil {
		return r
	}
	r.Known = true
	count := func(a, b string) int {
		out, err := git(dir, "rev-list", "--count", "--end-of-options", a+".."+b)
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(out)
		return n
	}
	r.Ahead, r.Behind = count(from, to), count(to, from)
	out, err := git(dir, "log", "--no-merges", "-n", strconv.Itoa(max), "--date=short", "--format=%h%x09%an%x09%ad%x09%s", "--end-of-options", from+".."+to)
	if err != nil || out == "" {
		return r
	}
	for _, l := range strings.Split(out, "\n") {
		f := strings.SplitN(l, "\t", 4)
		if len(f) == 4 {
			h := f[0]
			if len(h) > 8 {
				h = h[:8]
			}
			r.Commits = append(r.Commits, Commit{Hash: h, Author: f[1], Date: f[2], Subject: f[3]})
		}
	}
	return r
}
