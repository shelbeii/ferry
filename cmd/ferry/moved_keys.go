package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/settings"
	"github.com/captain/ferry/internal/ui"
)

// fixMovedKeys 数据目录搬走后，把项目 ferry.yaml、项目 local.json 与 connections.yaml 中
// 指向旧位置 keys 下私钥的 identityFile 与 jump.identityFile 一并改到新位置。
func fixMovedKeys(rep engine.Reporter, st settings.Settings, from string) {
	if strings.TrimSpace(from) == "" {
		return
	}
	oldKeys := filepath.Join(from, "keys")
	newKeys := filepath.Join(appdir.Dir(), "keys")
	if sameDirPath(oldKeys, newKeys) {
		return
	}
	if rep == nil {
		rep = ui.NewConsoleTo(io.Discard, false)
	}

	seenLocal := map[string]bool{}
	for _, p := range st.Desktop.Projects {
		f, err := config.Load(p.Path)
		if err != nil {
			continue
		}
		for _, name := range f.TargetNames() {
			t := f.Targets[name]
			if t == nil {
				continue
			}
			if np, ok := rewriteMovedKeyPath(t.IdentityFile, f.Dir, oldKeys, newKeys); ok {
				if err := config.SetTargetIdentity(f.Path, name, np); err != nil {
					rep.Warn("私钥已搬到 %s，但没能更新 %s 里 %s 的 identityFile：%v", np, f.Path, name, err)
				} else {
					rep.Info("已更新 %s：targets.%s.identityFile = %s（私钥随数据目录迁移）", f.Path, name, np)
				}
			}
			if t.Jump != nil && t.Jump.IdentityFile != "" {
				if np, ok := rewriteMovedKeyPath(t.Jump.IdentityFile, f.Dir, oldKeys, newKeys); ok {
					if err := setTargetJumpIdentity(f.Path, name, np); err != nil {
						rep.Warn("私钥已搬到 %s，但没能更新 %s 里 %s 的 jump.identityFile：%v", np, f.Path, name, err)
					} else {
						rep.Info("已更新 %s：targets.%s.jump.identityFile = %s（私钥随数据目录迁移）", f.Path, name, np)
					}
				}
			}
		}

		// 同步更新项目本机设置 local.json 里的 identityFile 与 jump.identityFile。
		lp := config.LocalFile(f.Project, f.Path)
		seenLocal[canonicalPathKey(lp)] = true
		l, err := config.ReadLocal(f.Project, f.Path)
		if err != nil {
			rep.Warn("读取本机设置 %s 失败，未更新迁移私钥路径：%v", lp, err)
			continue
		}
		if updates := rewriteLocalKeys(l, f.Dir, oldKeys, newKeys); len(updates) > 0 {
			if err := config.WriteLocal(f, l); err != nil {
				rep.Warn("私钥已迁移，但没能更新本机设置 %s：%v", lp, err)
			} else {
				for _, u := range updates {
					rep.Info("已更新 %s：%s（私钥随数据目录迁移）", lp, u)
				}
			}
		}
	}

	// 兜底扫描数据目录 projects/*/local.json，覆盖未加入桌面端项目列表的纯 CLI 项目。
	projectsDir := filepath.Join(appdir.Dir(), "projects")
	if entries, err := os.ReadDir(projectsDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			lp := filepath.Join(projectsDir, e.Name(), "local.json")
			if seenLocal[canonicalPathKey(lp)] {
				continue
			}
			data, err := os.ReadFile(lp)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					rep.Warn("读取本机设置 %s 失败，未更新迁移私钥路径：%v", lp, err)
				}
				continue
			}
			var l config.Local
			if err := json.Unmarshal(data, &l); err != nil {
				rep.Warn("解析本机设置 %s 失败，未更新迁移私钥路径：%v", lp, err)
				continue
			}
			if updates := rewriteLocalKeys(&l, "", oldKeys, newKeys); len(updates) > 0 {
				out, merr := json.MarshalIndent(&l, "", "  ")
				if merr != nil {
					rep.Warn("序列化本机设置 %s 失败：%v", lp, merr)
					continue
				}
				if werr := appdir.WriteFileAtomic(lp, append(out, '\n'), 0o600); werr != nil {
					rep.Warn("私钥已迁移，但没能更新本机设置 %s：%v", lp, werr)
				} else {
					for _, u := range updates {
						rep.Info("已更新 %s：%s（私钥随数据目录迁移）", lp, u)
					}
				}
			}
		}
	}

	// 同步更新 connections.yaml 中的 identityFile 与 jump.identityFile。
	cp := connectionsPath()
	if _, err := os.Stat(cp); err == nil {
		cf, err := readConnections()
		if err != nil {
			rep.Warn("读取连接列表 %s 失败，未更新迁移私钥路径：%v", cp, err)
			return
		}
		var names []string
		for name := range cf.Targets {
			names = append(names, name)
		}
		sort.Strings(names)
		var updates []string
		for _, name := range names {
			t := cf.Targets[name]
			if t == nil {
				continue
			}
			if np, ok := rewriteMovedKeyPath(t.IdentityFile, "", oldKeys, newKeys); ok {
				t.IdentityFile = np
				updates = append(updates, fmt.Sprintf("targets.%s.identityFile = %s", name, np))
			}
			if t.Jump != nil && t.Jump.IdentityFile != "" {
				if np, ok := rewriteMovedKeyPath(t.Jump.IdentityFile, "", oldKeys, newKeys); ok {
					t.Jump.IdentityFile = np
					updates = append(updates, fmt.Sprintf("targets.%s.jump.identityFile = %s", name, np))
				}
			}
		}
		if len(updates) > 0 {
			if err := writeConnections(cf); err != nil {
				rep.Warn("私钥已迁移，但没能更新 %s：%v", cp, err)
			} else {
				for _, u := range updates {
					rep.Info("已更新 %s：%s（私钥随数据目录迁移）", cp, u)
				}
			}
		}
	}
}

func rewriteLocalKeys(l *config.Local, baseDir, oldKeys, newKeys string) []string {
	if l == nil || len(l.Targets) == 0 {
		return nil
	}
	var names []string
	for name := range l.Targets {
		names = append(names, name)
	}
	sort.Strings(names)
	var updates []string
	for _, name := range names {
		lt := l.Targets[name]
		if lt == nil {
			continue
		}
		if np, ok := rewriteMovedKeyPath(lt.IdentityFile, baseDir, oldKeys, newKeys); ok {
			lt.IdentityFile = np
			updates = append(updates, fmt.Sprintf("targets.%s.identityFile = %s", name, np))
		}
		if lt.Jump != nil && lt.Jump.IdentityFile != "" {
			if np, ok := rewriteMovedKeyPath(lt.Jump.IdentityFile, baseDir, oldKeys, newKeys); ok {
				lt.Jump.IdentityFile = np
				updates = append(updates, fmt.Sprintf("targets.%s.jump.identityFile = %s", name, np))
			}
		}
	}
	return updates
}

func rewriteMovedKeyPath(raw, baseDir, oldKeys, newKeys string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	resolved := raw
	if strings.HasPrefix(resolved, "~/") || strings.HasPrefix(resolved, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", false
		}
		resolved = filepath.Join(home, resolved[2:])
	} else if !filepath.IsAbs(resolved) {
		if baseDir == "" {
			return "", false
		}
		resolved = filepath.Join(baseDir, resolved)
	}
	rel, ok := relUnderDir(oldKeys, resolved)
	if !ok {
		return "", false
	}
	return filepath.ToSlash(filepath.Join(newKeys, rel)), true
}

func relUnderDir(dir, target string) (string, bool) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		absDir = filepath.Clean(dir)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		absTarget = filepath.Clean(target)
	}
	if rel, ok := relMatch(absDir, absTarget); ok {
		return rel, true
	}
	return relMatch(evalNearestSymlink(absDir), evalNearestSymlink(absTarget))
}

func relMatch(base, target string) (string, bool) {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	if runtime.GOOS == "windows" {
		b := strings.TrimRight(base, `\/`)
		if len(target) <= len(b) || !strings.EqualFold(target[:len(b)], b) {
			return "", false
		}
		sep := target[len(b)]
		if sep != '\\' && sep != '/' {
			return "", false
		}
		rel := target[len(b)+1:]
		if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, `..\`) || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
			return "", false
		}
		return rel, true
	}
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

func evalNearestSymlink(p string) string {
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	var tail []string
	cur := p
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, real)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
	}
}

func sameDirPath(a, b string) bool {
	aa, _ := filepath.Abs(a)
	bb, _ := filepath.Abs(b)
	if aa == "" {
		aa = filepath.Clean(a)
	}
	if bb == "" {
		bb = filepath.Clean(b)
	}
	eq := func(x, y string) bool {
		x, y = filepath.Clean(x), filepath.Clean(y)
		if runtime.GOOS == "windows" {
			return strings.EqualFold(x, y)
		}
		return x == y
	}
	return eq(aa, bb) || eq(evalNearestSymlink(aa), evalNearestSymlink(bb))
}

func canonicalPathKey(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	p = evalNearestSymlink(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

// setTargetJumpIdentity 按行安全更新 ferry.yaml 中 targets.<target>.jump.identityFile，
// 保留原有注释与换行格式；改完重新用 config.Load 校验，不通过则原子恢复原文件。
func setTargetJumpIdentity(path, target, identity string) error {
	orig, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var root yaml.Node
	if err := yaml.Unmarshal(orig, &root); err != nil {
		return err
	}
	if len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s 不是 YAML 对象", path)
	}
	targets := yamlMapValue(root.Content[0], "targets")
	if targets == nil || targets.Kind != yaml.MappingNode {
		return fmt.Errorf("%s 里没有 targets", path)
	}
	t := yamlMapValue(targets, target)
	if t == nil || t.Kind != yaml.MappingNode {
		return fmt.Errorf("没有目标 %s", target)
	}
	jump := yamlMapValue(t, "jump")
	if jump == nil || jump.Kind != yaml.MappingNode || jump.Style&yaml.FlowStyle != 0 || len(jump.Content) == 0 {
		return fmt.Errorf("目标 %s 的 jump 不是块格式对象，无法自动修改：请手工更新 jump.identityFile 为 %s", target, identity)
	}
	crlf := bytes.Contains(orig, []byte("\r\n"))
	text := strings.ReplaceAll(string(orig), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	replaced := false
	for i := 0; i+1 < len(jump.Content); i += 2 {
		k, v := jump.Content[i], jump.Content[i+1]
		if k.Value != "identityFile" {
			continue
		}
		if v.Line != k.Line {
			return fmt.Errorf("目标 %s 的 jump.identityFile 不在同一行，无法自动修改", target)
		}
		indent := strings.Repeat(" ", k.Column-1)
		lines[k.Line-1] = indent + "identityFile: '" + strings.ReplaceAll(identity, "'", "''") + "'"
		replaced = true
		break
	}
	if !replaced {
		return fmt.Errorf("目标 %s 的 jump 里没有 identityFile 字段", target)
	}
	out := strings.Join(lines, "\n")
	if crlf {
		out = strings.ReplaceAll(out, "\n", "\r\n")
	}
	if err := appdir.WriteFileAtomic(path, []byte(out), 0o644); err != nil {
		return err
	}
	if _, err := config.Load(path); err != nil {
		_ = appdir.WriteFileAtomic(path, orig, 0o644)
		return fmt.Errorf("修改后的配置校验未通过，已恢复原文件：%w", err)
	}
	return nil
}

func yamlMapValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}
