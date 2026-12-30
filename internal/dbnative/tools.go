package dbnative

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// ManagedToolsRoot Ferry 在执行服务器上托管数据库迁移工具的默认根目录。
const ManagedToolsRoot = "/opt/ferry/tools"

var (
	managedToolsRoot       = ManagedToolsRoot
	errDiskFreeUnsupported = errors.New("当前平台不支持临时目录空间检测")
)

// managedToolBinDirs 返回 Ferry 托管工具可能所在的 bin 目录（按优先级排序）。
func managedToolBinDirs() []string {
	var roots []string
	if managedToolsRoot != "" {
		roots = append(roots, managedToolsRoot)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots, filepath.Join(home, ".ferry", "tools"))
	}
	var dirs []string
	seen := map[string]bool{}
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			for _, candidate := range []string{
				filepath.Join(root, e.Name(), "bin"),
				filepath.Join(root, e.Name()),
			} {
				if seen[candidate] {
					continue
				}
				if st, err := os.Stat(candidate); err == nil && st.IsDir() {
					seen[candidate] = true
					dirs = append(dirs, candidate)
				}
			}
		}
	}
	return dirs
}

func toolCandidates(dir, name string) []string {
	if runtime.GOOS != "windows" || filepath.Ext(name) != "" {
		return []string{filepath.Join(dir, name)}
	}
	return []string{
		filepath.Join(dir, name+".exe"),
		filepath.Join(dir, name+".bat"),
		filepath.Join(dir, name+".cmd"),
	}
}

func isExecutableFile(path string, st os.FileInfo) bool {
	if st.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		ext := strings.ToLower(filepath.Ext(path))
		return ext == ".exe" || ext == ".bat" || ext == ".cmd"
	}
	return st.Mode()&0o111 != 0
}

// findTool 优先在 Ferry 托管工具目录查找可执行文件，找不到再查系统 PATH。
func findTool(name string) (string, error) {
	for _, dir := range managedToolBinDirs() {
		for _, p := range toolCandidates(dir, name) {
			if st, err := os.Stat(p); err == nil && isExecutableFile(p, st) {
				return p, nil
			}
		}
	}
	return exec.LookPath(name)
}

func hasCLIFlag(help, flag string) bool {
	isFlagChar := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_'
	}
	for offset := 0; offset < len(help); {
		idx := strings.Index(help[offset:], flag)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(flag)
		leftOK := start == 0 || !isFlagChar(help[start-1])
		rightOK := end == len(help) || !isFlagChar(help[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
	return false
}

// mysqlClientTLSArgs 根据 TLS 配置和工具 --help 输出生成兼容 MySQL / MariaDB 的 TLS 参数。
func mysqlClientTLSArgs(tlsMode, help string, mariaDefaultSkipVerify bool) ([]string, error) {
	if hasCLIFlag(help, "--ssl-mode") {
		mode := map[string]string{"off": "DISABLED", "require": "REQUIRED", "verify": "VERIFY_IDENTITY"}[tlsMode]
		if mode != "" {
			return []string{"--ssl-mode=" + mode}, nil
		}
		return nil, nil
	}
	switch tlsMode {
	case "off":
		if hasCLIFlag(help, "--skip-ssl") || hasCLIFlag(help, "--ssl") {
			return []string{"--skip-ssl"}, nil
		}
		return nil, nil
	case "require":
		if !hasCLIFlag(help, "--ssl") {
			return nil, errors.New("当前数据库客户端不支持强制 TLS 加密（缺少 --ssl-mode 或 --ssl）")
		}
		if hasCLIFlag(help, "--ssl-verify-server-cert") {
			return []string{"--ssl", "--skip-ssl-verify-server-cert"}, nil
		}
		return []string{"--ssl"}, nil
	case "verify":
		if !hasCLIFlag(help, "--ssl") || !hasCLIFlag(help, "--ssl-verify-server-cert") {
			return nil, errors.New("当前数据库客户端不支持严格校验证书与主机名（需要 --ssl-mode=VERIFY_IDENTITY 或 --ssl-verify-server-cert）")
		}
		return []string{"--ssl", "--ssl-verify-server-cert"}, nil
	case "":
		if mariaDefaultSkipVerify && hasCLIFlag(help, "--ssl-verify-server-cert") {
			return []string{"--skip-ssl-verify-server-cert"}, nil
		}
		return nil, nil
	}
	return nil, nil
}

// toolPathEnv 返回把 Ferry 托管工具目录拼接到最前面的 PATH 环境变量项。
func toolPathEnv() []string {
	dirs := managedToolBinDirs()
	if len(dirs) == 0 {
		return nil
	}
	cur := os.Getenv("PATH")
	if cur != "" {
		return []string{"PATH=" + strings.Join(dirs, string(os.PathListSeparator)) + string(os.PathListSeparator) + cur}
	}
	return []string{"PATH=" + strings.Join(dirs, string(os.PathListSeparator))}
}

func formatBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit && exp < 3; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}
