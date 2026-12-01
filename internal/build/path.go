package build

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/safe"
)

const (
	pathStartMarker = "__FERRY_PATH_START__"
	pathEndMarker   = "__FERRY_PATH_END__"
)

var (
	hydrateOnce sync.Once
	hydrateDone chan struct{}
)

// StartHydrateEnv 在 macOS 桌面版（ferry serve）启动时后台补全 PATH。
// 从 Finder / Dock 启动的 .app 仅继承 /usr/bin:/bin:/usr/sbin:/sbin，
// 不会加载 Homebrew、nvm、sdkman、Go、Docker Desktop / OrbStack 等工具目录。
// 非 macOS 上为空操作。
func StartHydrateEnv() {
	if runtime.GOOS != "darwin" {
		return
	}
	hydrateOnce.Do(func() {
		done := make(chan struct{})
		hydrateDone = done
		safe.Go("补全 macOS 登录环境 PATH", func() {
			defer close(done)
			hydrateDarwinPATH()
		})
	})
}

// WaitHydrateEnv 等待 macOS 启动期的 PATH 补全结束（最多等待 2 秒，不阻塞构建太久）。
func WaitHydrateEnv() {
	done := hydrateDone
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

func hydrateDarwinPATH() {
	var loginPath string
	if os.Getenv("FERRY_NO_LOGIN_PATH") == "" {
		loginPath = probeLoginShellPath(1500 * time.Millisecond)
	}
	home, _ := os.UserHomeDir()
	fallbacks := ExistingDirs(DarwinFallbackDirs(home))
	sep := string(os.PathListSeparator)
	cur := os.Getenv("PATH")
	merged := MergePathList(sep, loginPath, cur, strings.Join(fallbacks, sep))
	if merged != "" && merged != cur {
		_ = os.Setenv("PATH", merged)
	}
}

// DarwinFallbackDirs 返回 macOS 上常见的开发与容器工具目录（仅作兜底补充）。
func DarwinFallbackDirs(home string) []string {
	dirs := []string{
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/local/sbin",
		"/Applications/Docker.app/Contents/Resources/bin",
	}
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".orbstack", "bin"),
			filepath.Join(home, ".rd", "bin"),
			filepath.Join(home, ".docker", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, ".cargo", "bin"),
		)
	}
	return dirs
}

// ExistingDirs 过滤出本机真实存在的目录。
func ExistingDirs(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

// MergePathList 按先后顺序合并多段 PATH 并去重。
func MergePathList(sep string, lists ...string) string {
	return mergePathList(sep, runtime.GOOS == "windows", lists...)
}

func mergePathList(sep string, caseInsensitive bool, lists ...string) string {
	if sep == "" {
		sep = string(os.PathListSeparator)
	}
	seen := map[string]bool{}
	var out []string
	for _, list := range lists {
		if list == "" {
			continue
		}
		for _, item := range strings.Split(list, sep) {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			key := item
			if caseInsensitive {
				key = strings.ToLower(strings.TrimRight(key, `\/`))
			} else if len(key) > 1 {
				key = strings.TrimRight(key, "/")
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, item)
		}
	}
	return strings.Join(out, sep)
}

func probeLoginShellPath(timeout time.Duration) string {
	shell := selectDarwinShell(os.Getenv("SHELL"))
	if shell == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-l", "-c", `printf '`+pathStartMarker+`%s`+pathEndMarker+`' "$PATH"`)
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return extractMarkedPATH(string(out))
}

func selectDarwinShell(envShell string) string {
	candidates := []string{strings.TrimSpace(envShell), "/bin/zsh", "/bin/bash", "/bin/sh"}
	for _, s := range candidates {
		if s == "" || !filepath.IsAbs(s) {
			continue
		}
		if fi, err := os.Stat(s); err == nil && !fi.IsDir() {
			return s
		}
	}
	return ""
}

func extractMarkedPATH(raw string) string {
	_, rest, ok := strings.Cut(raw, pathStartMarker)
	if !ok {
		return ""
	}
	val, _, ok := strings.Cut(rest, pathEndMarker)
	if !ok {
		return ""
	}
	val = strings.TrimSpace(val)
	if strings.ContainsAny(val, "\x00\r\n") {
		return ""
	}
	return val
}
