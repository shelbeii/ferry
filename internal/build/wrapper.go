package build

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// normalizeWrapperCommand 让同一份 ferry.yaml 里的 mvnw / gradlew（含 ./mvnw、.\mvnw、mvnw.cmd、gradlew.bat）
// 在 Windows、macOS、Linux 上都能按工作目录里实际存在的 wrapper 脚本透明执行。
func normalizeWrapperCommand(command, workdir, shell, goos string) string {
	if strings.TrimSpace(command) == "" || workdir == "" {
		return command
	}
	dialect := shellDialect(shell, goos)
	var b strings.Builder
	b.Grow(len(command) + 16)

	i := 0
	n := len(command)
	atCmdStart := true
	inSingle, inDouble := false, false

	for i < n {
		c := command[i]
		if inSingle {
			b.WriteByte(c)
			if c == '\'' {
				inSingle = false
			}
			i++
			continue
		}
		if inDouble {
			b.WriteByte(c)
			if c == '\\' && i+1 < n && dialect != "cmd" {
				i++
				b.WriteByte(command[i])
			} else if c == '"' {
				inDouble = false
			}
			i++
			continue
		}
		if c == '\'' {
			inSingle = true
			atCmdStart = false
			b.WriteByte(c)
			i++
			continue
		}
		if c == '"' {
			inDouble = true
			atCmdStart = false
			b.WriteByte(c)
			i++
			continue
		}
		// 命令分隔符：&&、||、;、|
		if (c == '&' && i+1 < n && command[i+1] == '&') || (c == '|' && i+1 < n && command[i+1] == '|') {
			b.WriteString(command[i : i+2])
			i += 2
			atCmdStart = true
			continue
		}
		if c == ';' || c == '|' || c == '\n' {
			b.WriteByte(c)
			i++
			atCmdStart = true
			continue
		}
		if !atCmdStart {
			b.WriteByte(c)
			i++
			continue
		}
		// 跳过命令前的空白
		if c == ' ' || c == '\t' || c == '\r' {
			b.WriteByte(c)
			i++
			continue
		}
		// 读取命令首 token（到空白或分隔符）
		start := i
		for i < n {
			ch := command[i]
			if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == ';' || ch == '|' || ch == '&' || ch == '\'' || ch == '"' {
				break
			}
			i++
		}
		tok := command[start:i]
		// POSIX 下支持前置环境变量赋值（如 JAVA_HOME=/jdk mvnw package）
		if dialect == "posix" && isPosixEnvAssign(tok) {
			b.WriteString(tok)
			continue
		}
		if repl, ok := resolveWrapperToken(tok, workdir, dialect, goos); ok {
			b.WriteString(repl)
		} else {
			b.WriteString(tok)
		}
		atCmdStart = false
	}
	return b.String()
}

func shellDialect(shell, goos string) string {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "cmd":
		return "cmd"
	case "powershell", "pwsh":
		return "pwsh"
	case "":
		if goos == "windows" {
			return "cmd"
		}
		return "posix"
	default:
		return "posix"
	}
}

func isPosixEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	name := tok[:eq]
	for idx, r := range name {
		if idx == 0 && !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_') {
			return false
		}
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}

func resolveWrapperToken(tok, workdir, dialect, goos string) (string, bool) {
	base, winExt, ok := matchWrapper(tok)
	if !ok {
		return "", false
	}
	winFile := base + winExt
	hasPosix := isRegularFile(filepath.Join(workdir, base))
	hasWin := isRegularFile(filepath.Join(workdir, winFile))

	switch dialect {
	case "posix":
		if !hasPosix {
			return "", false
		}
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(filepath.Join(workdir, base)); err == nil && fi.Mode()&0o111 == 0 {
				return "sh ./" + base, true
			}
		}
		return "./" + base, true
	case "cmd":
		if hasWin {
			return winFile, true
		}
		return "", false
	case "pwsh":
		if goos == "windows" && hasWin {
			return `.\` + winFile, true
		}
		if hasPosix {
			return "./" + base, true
		}
		return "", false
	default:
		return "", false
	}
}

func matchWrapper(tok string) (base, winExt string, ok bool) {
	norm := strings.ToLower(strings.ReplaceAll(tok, `\`, "/"))
	norm = strings.TrimPrefix(norm, "./")
	switch norm {
	case "mvnw", "mvnw.cmd":
		return "mvnw", ".cmd", true
	case "gradlew", "gradlew.bat":
		return "gradlew", ".bat", true
	default:
		return "", "", false
	}
}

func isRegularFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}
