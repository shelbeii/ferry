package ai

import (
	"fmt"
	"path"
	"strings"

	"github.com/captain/ferry/internal/proto"
)

// FixedDiagnostic maps an exact, normalized diagnostic request to a Ferry-owned
// command. No argument or path supplied by the caller reaches the remote shell.
func FixedDiagnostic(request string) (string, error) {
	switch strings.Join(strings.Fields(request), " ") {
	case "df -h":
		return "/usr/bin/df -h", nil
	case "free -h":
		return "/usr/bin/free -h", nil
	case "uptime":
		return "/usr/bin/uptime", nil
	case "uname -r":
		return "/usr/bin/uname -r", nil
	case "uname -m":
		return "/usr/bin/uname -m", nil
	case "docker system df":
		return "docker system df", nil
	case "docker stats --no-stream":
		return "docker stats --no-stream", nil
	default:
		return "", fmt.Errorf("自动诊断只支持 df -h、free -h、uptime、uname -r、uname -m、docker system df、docker stats --no-stream；请优先使用 Ferry 的状态、日志和端口工具")
	}
}

// FixedDiagnosticHelp is shared by the model and MCP tool descriptions.
const FixedDiagnosticHelp = "自动诊断支持 df -h、free -h、uptime、uname -r、uname -m、docker system df、docker stats --no-stream。"

// ReadOnly preserves the legacy command classifier for regression tests.
// Automated execution uses FixedDiagnostic, which never executes a caller-supplied command.
//
// 规则偏严：只认识的命令、只认识的用法才放行；拿不准的一律拒绝，由用户自己在终端里执行。
//   - 可以用 | && || ; 连接多条命令，每一条都要通过；
//   - 不能有输出重定向（2>/dev/null、2>&1 除外）、命令替换 $( ) ` `、后台 &、换行；
//   - 可以在前面加 sudo（只读命令以 root 执行，看得到更多日志）；
//   - 不能读私钥、/etc/shadow 等敏感文件（内容会发给模型服务商）。
func ReadOnly(cmd string) error {
	s := strings.TrimSpace(cmd)
	if s == "" {
		return fmt.Errorf("命令是空的")
	}
	s = stripSafeReadOnlyRedirects(s)
	for _, bad := range []string{"\n", "\r", "`", "$(", ">", "<(", "<<"} {
		if strings.Contains(s, bad) {
			return fmt.Errorf("不能用 %q（只允许只读命令，不能重定向输出、嵌套命令）", strings.TrimSpace(bad))
		}
	}
	if lower := strings.ToLower(s); containsAny(lower, sensitive) || hasSensitivePathToken(s) || patternHitsSensitive(s) {
		return fmt.Errorf("不能读取私钥、密码文件等敏感内容（内容会发给模型服务商）")
	}
	for _, seg := range splitCommands(s) {
		if err := checkOne(seg); err != nil {
			return err
		}
	}
	if h := ExternalHost(s); h != "" {
		return fmt.Errorf("要访问 %s：自动执行的查看命令只能访问本机和内网地址，访问其他地址要用户确认", h)
	}
	return nil
}

// stripSafeReadOnlyRedirects 仅在引号外且位于词边界时移除 2>/dev/null、2> /dev/null、2>&1、>/dev/null 2>&1，
// 防止 2>/dev/null_evil 或 12>/dev/null 借无边界替换绕过重定向检测。
func stripSafeReadOnlyRedirects(s string) string {
	safeRedirects := []string{">/dev/null 2>&1", "2>/dev/null", "2> /dev/null", "2>&1"}
	isLeftBoundary := func(i int) bool {
		if i == 0 {
			return true
		}
		switch s[i-1] {
		case ' ', '\t', ';', '|', '&', '(':
			return true
		}
		return false
	}
	isRightBoundary := func(end int) bool {
		if end >= len(s) {
			return true
		}
		switch s[end] {
		case ' ', '\t', ';', '|', '&', ')':
			return true
		}
		return false
	}
	var out strings.Builder
	out.Grow(len(s))
	quote := byte(0)
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
			out.WriteByte(c)
			i++
		case quote == '"':
			if c == '\\' && i+1 < len(s) {
				out.WriteByte(c)
				out.WriteByte(s[i+1])
				i += 2
			} else {
				if c == '"' {
					quote = 0
				}
				out.WriteByte(c)
				i++
			}
		case c == '\\' && i+1 < len(s):
			out.WriteByte(c)
			out.WriteByte(s[i+1])
			i += 2
		case c == '\'' || c == '"':
			quote = c
			out.WriteByte(c)
			i++
		default:
			matched := false
			if isLeftBoundary(i) {
				for _, tok := range safeRedirects {
					if strings.HasPrefix(s[i:], tok) && isRightBoundary(i+len(tok)) {
						out.WriteByte(' ')
						i += len(tok)
						matched = true
						break
					}
				}
			}
			if !matched {
				out.WriteByte(c)
				i++
			}
		}
	}
	return out.String()
}

// hasSensitivePathToken 对去引号、去反斜杠后的每个词做路径规范化（path.Clean）再做敏感路径检测，
// 阻断 /etc//shadow、/etc/'sha'dow、/etc/\shadow、/tmp/../etc/shadow 等混淆读取。
func hasSensitivePathToken(cmd string) bool {
	checkToken := func(tok string) bool {
		if tok == "" {
			return false
		}
		cands := []string{tok}
		if strings.HasPrefix(tok, "~/") {
			cands = append(cands, "/root"+tok[1:], "/home/u"+tok[1:])
		}
		for _, c := range cands {
			if SensitiveRemotePath(c) != "" {
				return true
			}
			clean := strings.ToLower(path.Clean(strings.ReplaceAll(c, "\\", "/")))
			if containsAny(clean, sensitive) {
				return true
			}
		}
		return false
	}
	for _, seg := range splitCommands(cmd) {
		for _, w := range words(seg) {
			if checkToken(w) {
				return true
			}
			if _, val, ok := strings.Cut(w, "="); ok && checkToken(val) {
				return true
			}
		}
	}
	return false
}

// SensitiveRemotePath reports why a remote file path must not be read or downloaded
// by AI/MCP tools. It cleans the path before matching; callers should also pass
// the symlink-resolved canonical path when available.
func SensitiveRemotePath(p string) string {
	clean := path.Clean(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")))
	if clean == "" || clean == "." {
		return ""
	}
	if proto.IsAppSecretsPath(clean) {
		return "此文件是 Ferry 管理的应用密钥文件，不能通过 AI 读取"
	}
	low := strings.ToLower(clean)
	base := path.Base(low)
	if base == "ferry-backup.env" || strings.HasPrefix(base, "ferry-backup.env.") {
		return "此文件是 Ferry 管理的数据库备份密钥文件，不能通过 AI 读取"
	}
	if low == "/etc/shadow" || low == "/etc/gshadow" || low == "/etc/sudoers" || strings.HasPrefix(low, "/etc/sudoers.d/") {
		return "不能读取系统密码或 sudoers 敏感文件"
	}
	if strings.HasPrefix(low, "/proc/") && (base == "environ" || strings.HasSuffix(low, "/environ")) {
		return "不能读取进程环境变量文件（可能包含密钥）"
	}
	if !strings.HasSuffix(base, ".pub") {
		if strings.Contains(low, "/.ssh/") || strings.HasPrefix(low, ".ssh/") ||
			base == "authorized_keys" || base == "known_hosts" ||
			strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") ||
			strings.HasPrefix(base, "id_ecdsa") || strings.HasPrefix(base, "id_dsa") ||
			(strings.HasPrefix(low, "/etc/ssh/ssh_host_") && strings.HasSuffix(base, "_key")) {
			return "不能读取 SSH 私钥或登录认证敏感文件"
		}
		switch path.Ext(base) {
		case ".pem", ".key", ".p12", ".pfx", ".keystore", ".jks", ".ppk", ".kdbx":
			return "不能读取私钥或证书密钥库文件"
		}
	}
	switch base {
	case ".bash_history", ".zsh_history", ".mysql_history", ".psql_history", ".rediscli_history",
		".netrc", ".git-credentials", ".pgpass", ".my.cnf":
		return "不能读取历史命令或明文凭据文件"
	}
	return ""
}

var sensitive = []string{"/etc/shadow", "/etc/gshadow", "/etc/sudoers", "id_rsa", "id_ed25519", "id_ecdsa", "id_dsa",
	"/.ssh/", ".pem", ".key", ".p12", ".pfx", ".keystore", ".jks", "authorized_keys", "known_hosts", ".bash_history", ".mysql_history", proto.AppSecretsFile, proto.ComposeRuntimeEnvFile, "/environ"}

// 敏感文件的样例路径：用来判断通配符、{a,b} 写法会不会展开成它们
var sensitivePaths = []string{"/etc/shadow", "/etc/gshadow", "/etc/sudoers", "/etc/ssh/ssh_host_rsa_key", "/etc/ssh/ssh_host_ecdsa_key",
	"/etc/ssh/ssh_host_ed25519_key", "/root/.ssh/id_rsa", "/root/.ssh/id_ed25519", "/root/.ssh/id_ecdsa", "/root/.ssh/authorized_keys",
	"/home/u/.ssh/id_rsa", "/home/u/.ssh/id_ed25519", "/root/.bash_history", "/home/u/.bash_history", "/root/.mysql_history",
	"/opt/project/apps/api/running/" + proto.AppSecretsFile, "/opt/project/apps/api/running/" + proto.ComposeRuntimeEnvFile, "/proc/1/environ"}

// patternHitsSensitive 命令里带通配符（* ? [ ]）或 {a,b} 的参数，展开后可能是敏感文件。
func patternHitsSensitive(cmd string) bool {
	for _, w := range words(cmd) {
		if !strings.ContainsAny(w, "*?[{") {
			continue
		}
		for _, alt := range expandBraces(w, 0) {
			cleanAlt := path.Clean(strings.ReplaceAll(alt, "\\", "/"))
			if SensitiveRemotePath(cleanAlt) != "" || containsAny(strings.ToLower(cleanAlt), sensitive) {
				return true
			}
			pats := []string{cleanAlt}
			if strings.HasPrefix(alt, "~") {
				pats = []string{
					path.Clean("/root" + strings.ReplaceAll(alt[1:], "\\", "/")),
					path.Clean("/home/u" + strings.ReplaceAll(alt[1:], "\\", "/")),
				}
			}
			for _, p := range pats {
				if SensitiveRemotePath(p) != "" || containsAny(strings.ToLower(p), sensitive) {
					return true
				}
				for _, c := range sensitivePaths {
					segs := strings.Split(c, "/")
					tail2 := strings.Join(segs[max(len(segs)-2, 0):], "/")
					for _, cand := range []string{c, path.Base(c), tail2} {
						if ok, _ := path.Match(p, cand); ok {
							return true
						}
					}
				}
				dir := path.Dir(p)
				switch {
				case strings.Contains(dir, "/apps/") && (strings.Contains(dir, "/running") || strings.Contains(dir, "/versions/") || strings.Contains(dir, "/slots/")):
					if ok, _ := path.Match(path.Base(p), proto.AppSecretsFile); ok {
						return true
					}
					if ok, _ := path.Match(path.Base(p), proto.ComposeRuntimeEnvFile); ok {
						return true
					}
				case strings.HasPrefix(dir, "/proc/"):
					if ok, _ := path.Match(path.Base(p), "environ"); ok {
						return true
					}
				}
			}
		}
	}
	return false
}

// maxBraceWords {a,b} 最多展开成多少个词。
const maxBraceWords = 256

// expandBraces 展开 {a,b}（像 bash 那样），最多展开几层。
func expandBraces(w string, depth int) []string {
	i := strings.Index(w, "{")
	j := strings.Index(w, "}")
	if depth > 3 || i < 0 || j < i || !strings.Contains(w[i:j], ",") {
		return []string{w}
	}
	// 先算会展开成多少个：每层几百项、连写几层时会有上亿个，不展开，按原样检查
	if depth == 0 {
		n, rest := 1, w
		for k := 0; k < 4 && n <= maxBraceWords; k++ {
			a, b := strings.Index(rest, "{"), strings.Index(rest, "}")
			if a < 0 || b < a {
				break
			}
			n *= strings.Count(rest[a:b], ",") + 1
			rest = rest[b+1:]
		}
		if n > maxBraceWords {
			return []string{w}
		}
	}
	var out []string
	for _, part := range strings.Split(w[i+1:j], ",") {
		out = append(out, expandBraces(w[:i]+part+w[j+1:], depth+1)...)
	}
	return out
}

func containsAny(s string, list []string) bool {
	for _, x := range list {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

type cmdSeg struct {
	text      string
	afterPipe bool
}

// splitCommands 按 | && || ; 换行与子 shell 括号拆成单条命令（引号里的不拆）；单独的 & 当成一条以 & 结尾的命令（后面会被拒绝）。
func splitCommands(s string) []string {
	segs := splitCommandsWithPipes(s)
	out := make([]string, len(segs))
	for i, seg := range segs {
		out[i] = seg.text
	}
	return out
}

// scanBacktick 从 start（指向开反引号 '`'）扫描 POSIX 反引号命令替换，返回反转义后的内部命令、闭合反引号位置及是否完整闭合。
func scanBacktick(s string, start int, inDoubleQuote bool) (string, int, bool) {
	var inner strings.Builder
	for j := start + 1; j < len(s); j++ {
		if s[j] == '\\' {
			if j+1 < len(s) {
				next := s[j+1]
				if next == '$' || next == '`' || next == '\\' || (inDoubleQuote && next == '"') {
					inner.WriteByte(next)
				} else {
					inner.WriteByte('\\')
					inner.WriteByte(next)
				}
				j++
				continue
			}
			inner.WriteByte('\\')
			continue
		}
		if s[j] == '`' {
			return inner.String(), j, true
		}
		inner.WriteByte(s[j])
	}
	return inner.String(), len(s) - 1, false
}

// scanDollarParen 从 start（指向 '$' 且 s[start+1]=='('）扫描 $(...) 或 $((...))，
// 正确处理嵌套引号、嵌套 $(...)、反引号、括号与 case/esac，保持 O(N) 单遍线性扫描。
func scanDollarParen(s string, start int, nestDepth int) (inner string, endIdx int, isArith bool, ok bool) {
	if nestDepth > 16 || start+1 >= len(s) || s[start] != '$' || s[start+1] != '(' {
		return "", len(s) - 1, false, false
	}
	mayBeArith := start+2 < len(s) && s[start+2] == '('
	minDepthAfterArith := 2
	depth := 1
	quote := byte(0)
	caseDepth := 0
	cmdPos := true
	wordStart := -1
	flushWord := func(end int) {
		if wordStart < 0 {
			return
		}
		tok := s[wordStart:end]
		wordStart = -1
		if cmdPos {
			switch tok {
			case "case":
				caseDepth++
				cmdPos = false
			case "esac":
				if caseDepth > 0 {
					caseDepth--
				}
				cmdPos = true
			case "then", "do", "else", "elif", "if", "while", "until", "!", "{":
				cmdPos = true
			default:
				cmdPos = false
			}
		} else if tok == "esac" && caseDepth > 0 {
			caseDepth--
		}
	}
	for j := start + 2; j < len(s); j++ {
		c := s[j]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"':
			if c == '\\' && j+1 < len(s) {
				j++
			} else if c == '"' {
				quote = 0
			} else if c == '$' && j+1 < len(s) && s[j+1] == '(' {
				_, subEnd, _, subOK := scanDollarParen(s, j, nestDepth+1)
				if !subOK {
					return s[start+2:], len(s) - 1, false, false
				}
				j = subEnd
			} else if c == '`' {
				_, subEnd, subOK := scanBacktick(s, j, true)
				if !subOK {
					return s[start+2:], len(s) - 1, false, false
				}
				j = subEnd
			}
		default:
			if c == '\\' && j+1 < len(s) {
				if wordStart < 0 {
					wordStart = j
				}
				j++
				continue
			}
			if c == '\'' || c == '"' {
				quote = c
				if wordStart < 0 {
					cmdPos = false
				}
				continue
			}
			if c == '`' {
				flushWord(j)
				_, subEnd, subOK := scanBacktick(s, j, false)
				if !subOK {
					return s[start+2:], len(s) - 1, false, false
				}
				j = subEnd
				continue
			}
			if c == '$' && j+1 < len(s) && s[j+1] == '(' {
				flushWord(j)
				_, subEnd, _, subOK := scanDollarParen(s, j, nestDepth+1)
				if !subOK {
					return s[start+2:], len(s) - 1, false, false
				}
				j = subEnd
				continue
			}
			if c == '(' {
				flushWord(j)
				depth++
				cmdPos = true
				continue
			}
			if c == ')' {
				flushWord(j)
				if depth == 1 && caseDepth > 0 {
					cmdPos = true
					continue
				}
				depth--
				if depth == 0 {
					arith := mayBeArith && minDepthAfterArith >= 2 && j > start+3 && s[j-1] == ')'
					if arith {
						return s[start+3 : j-1], j, true, true
					}
					return s[start+2 : j], j, false, true
				}
				if mayBeArith && depth == 1 && !(j+1 < len(s) && s[j+1] == ')') {
					minDepthAfterArith = 1
				}
				continue
			}
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ';' || c == '|' || c == '&' {
				flushWord(j)
				if c == ';' || c == '|' || c == '&' || c == '\n' || c == '\r' {
					cmdPos = true
				}
				continue
			}
			if wordStart < 0 {
				wordStart = j
			}
		}
	}
	return s[start+2:], len(s) - 1, false, false
}

// extractCommandSubstitutions 提取非单引号内的 $(...) 与 `...` 命令替换（含双引号内与算术展开内的嵌套替换）；
// 遇到未闭合、嵌套过深或无法安全拆解的语法时返回 suspicious=true 供上层 fail-closed。
func extractCommandSubstitutions(s string) (subs []string, suspicious bool) {
	return extractCommandSubstitutionsDepth(s, 0)
}

func extractCommandSubstitutionsDepth(s string, depth int) (subs []string, suspicious bool) {
	if depth > 6 {
		return nil, strings.Contains(s, "$(") || strings.Contains(s, "`")
	}
	quote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"':
			if c == '\\' && i+1 < len(s) {
				i++
			} else if c == '"' {
				quote = 0
			} else if c == '$' && i+1 < len(s) && s[i+1] == '(' {
				inner, endIdx, isArith, ok := scanDollarParen(s, i, 0)
				if !ok {
					suspicious = true
					if strings.TrimSpace(inner) != "" {
						subs = append(subs, inner)
					}
					return subs, suspicious
				}
				if isArith {
					nested, ns := extractCommandSubstitutionsDepth(inner, depth+1)
					subs = append(subs, nested...)
					suspicious = suspicious || ns
				} else if strings.TrimSpace(inner) != "" {
					subs = append(subs, inner)
				}
				i = endIdx
			} else if c == '`' {
				inner, endIdx, ok := scanBacktick(s, i, true)
				if !ok {
					suspicious = true
					if strings.TrimSpace(inner) != "" {
						subs = append(subs, inner)
					}
					return subs, suspicious
				}
				if strings.TrimSpace(inner) != "" {
					subs = append(subs, inner)
				}
				i = endIdx
			}
		default:
			if c == '\\' && i+1 < len(s) {
				i++
			} else if c == '\'' || c == '"' {
				quote = c
			} else if c == '$' && i+1 < len(s) && s[i+1] == '(' {
				inner, endIdx, isArith, ok := scanDollarParen(s, i, 0)
				if !ok {
					suspicious = true
					if strings.TrimSpace(inner) != "" {
						subs = append(subs, inner)
					}
					return subs, suspicious
				}
				if isArith {
					nested, ns := extractCommandSubstitutionsDepth(inner, depth+1)
					subs = append(subs, nested...)
					suspicious = suspicious || ns
				} else if strings.TrimSpace(inner) != "" {
					subs = append(subs, inner)
				}
				i = endIdx
			} else if c == '`' {
				inner, endIdx, ok := scanBacktick(s, i, false)
				if !ok {
					suspicious = true
					if strings.TrimSpace(inner) != "" {
						subs = append(subs, inner)
					}
					return subs, suspicious
				}
				if strings.TrimSpace(inner) != "" {
					subs = append(subs, inner)
				}
				i = endIdx
			}
		}
	}
	return subs, suspicious
}

func splitCommandsWithPipes(s string) []cmdSeg {
	var out []cmdSeg
	var cur strings.Builder
	quote := byte(0)
	nextPipe := false
	flush := func(pipe bool) {
		out = append(out, cmdSeg{text: cur.String(), afterPipe: nextPipe})
		cur.Reset()
		nextPipe = pipe
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
			cur.WriteByte(c)
		case quote == '"':
			if c == '\\' && i+1 < len(s) {
				cur.WriteByte(c)
				cur.WriteByte(s[i+1])
				i++
			} else if c == '$' && i+1 < len(s) && s[i+1] == '(' {
				if _, endIdx, _, ok := scanDollarParen(s, i, 0); ok {
					cur.WriteString(s[i : endIdx+1])
					i = endIdx
				} else {
					cur.WriteByte(c)
				}
			} else if c == '`' {
				if _, endIdx, ok := scanBacktick(s, i, true); ok {
					cur.WriteString(s[i : endIdx+1])
					i = endIdx
				} else {
					cur.WriteByte(c)
				}
			} else {
				if c == '"' {
					quote = 0
				}
				cur.WriteByte(c)
			}
		case c == '\\' && i+1 < len(s):
			cur.WriteByte(c)
			cur.WriteByte(s[i+1])
			i++
		case c == '\'' || c == '"':
			quote = c
			cur.WriteByte(c)
		case c == '$' && i+1 < len(s) && s[i+1] == '(':
			if _, endIdx, _, ok := scanDollarParen(s, i, 0); ok {
				cur.WriteString(s[i : endIdx+1])
				i = endIdx
			} else {
				cur.WriteByte(c)
			}
		case c == '`':
			if _, endIdx, ok := scanBacktick(s, i, false); ok {
				cur.WriteString(s[i : endIdx+1])
				i = endIdx
			} else {
				cur.WriteByte(c)
			}
		case c == '|' && i > 0 && s[i-1] == '>':
			cur.WriteByte(c) // >| 是 noclobber 重定向，不是管道
		case c == '|':
			if i+1 < len(s) && s[i+1] == '|' {
				flush(false)
				i++
			} else {
				flush(true)
				if i+1 < len(s) && s[i+1] == '&' {
					i++
				}
			}
		case c == ';' || c == '\n' || c == '\r':
			flush(false)
		case c == '(' || c == ')':
			// 子 shell (...) 与进程替换里的命令边界：拆出独立命令供危险检测审查（不误伤引号内括号）
			flush(nextPipe && cur.Len() == 0)
		case c == '&' && (i > 0 && s[i-1] == '>' || i+1 < len(s) && s[i+1] == '>'):
			cur.WriteByte(c) // 2>&1、&> 是重定向，不是放到后台
		case c == '&':
			if i+1 < len(s) && s[i+1] == '&' {
				flush(false)
				i++
			} else {
				cur.WriteString(" &")
				flush(false)
			}
		default:
			cur.WriteByte(c)
		}
	}
	return append(out, cmdSeg{text: cur.String(), afterPipe: nextPipe})
}

// words 按 POSIX 词法拆参数（去掉引号并处理非单引号反斜杠转义，保持 $(...) / `...` 作为同一词段）。
func words(s string) []string {
	var out []string
	var cur strings.Builder
	quote := byte(0)
	has := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case quote == '"':
			if c == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\' || s[i+1] == '$' || s[i+1] == '`') {
				cur.WriteByte(s[i+1])
				i++
			} else if c == '$' && i+1 < len(s) && s[i+1] == '(' {
				if _, endIdx, _, ok := scanDollarParen(s, i, 0); ok {
					cur.WriteString(s[i : endIdx+1])
					i = endIdx
				} else {
					cur.WriteByte(c)
				}
			} else if c == '`' {
				if _, endIdx, ok := scanBacktick(s, i, true); ok {
					cur.WriteString(s[i : endIdx+1])
					i = endIdx
				} else {
					cur.WriteByte(c)
				}
			} else if c == '"' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case c == '\\':
			if i+1 < len(s) {
				if s[i+1] == '\n' {
					i++
					continue
				}
				if s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n' {
					i += 2
					continue
				}
				cur.WriteByte(s[i+1])
				has = true
				i++
			} else {
				cur.WriteByte(c)
				has = true
			}
		case c == '\'' || c == '"':
			quote, has = c, true
		case c == '$' && i+1 < len(s) && s[i+1] == '(':
			if _, endIdx, _, ok := scanDollarParen(s, i, 0); ok {
				cur.WriteString(s[i : endIdx+1])
				has = true
				i = endIdx
			} else {
				cur.WriteByte(c)
			}
		case c == '`':
			if _, endIdx, ok := scanBacktick(s, i, false); ok {
				cur.WriteString(s[i : endIdx+1])
				has = true
				i = endIdx
			} else {
				cur.WriteByte(c)
			}
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if cur.Len() > 0 || has {
				out = append(out, cur.String())
				cur.Reset()
				has = false
			}
		default:
			cur.WriteByte(c)
		}
	}
	if cur.Len() > 0 || has {
		out = append(out, cur.String())
	}
	return out
}

// 任何用法都只读的命令
var plain = map[string]bool{
	"ls": true, "cat": true, "head": true, "wc": true, "grep": true, "egrep": true, "fgrep": true, "zgrep": true, "zcat": true,
	"df": true, "du": true, "free": true, "uptime": true, "uname": true, "hostname": true, "whoami": true, "id": true, "date": true,
	"ps": true, "pgrep": true, "pidof": true, "ss": true, "netstat": true, "lsof": true, "which": true, "whereis": true, "type": true,
	"file": true, "stat": true, "sort": true, "uniq": true, "cut": true, "tr": true, "column": true, "nl": true, "jq": true,
	"echo": true, "printf": true, "basename": true, "dirname": true, "readlink": true, "realpath": true, "md5sum": true,
	"sha256sum": true, "sha1sum": true, "vmstat": true, "iostat": true, "mpstat": true, "lscpu": true, "lsblk": true, "blkid": true,
	"findmnt": true, "getent": true, "nproc": true, "w": true, "who": true, "last": true, "lastlog": true, "getenforce": true,
	"sestatus": true, "lsb_release": true, "true": true, "test": true, "[": true, "env": false, "printenv": false,
	"arch": true, "tree": true, "diff": true, "cmp": true, "strings": true, "od": true, "hexdump": true, "xxd": true,
	"pstree": true, "lsmod": true, "lspci": true, "lsusb": true, "dmidecode": true, "ulimit": true, "locale": true,
	"rpm": false, "timedatectl": false, "hostnamectl": false,
}

// subcommands 只读的子命令（第一个非选项参数）
var subcommands = map[string][]string{
	"systemctl":   {"status", "is-active", "is-enabled", "is-failed", "list-units", "list-unit-files", "list-timers", "list-sockets", "list-dependencies", "show", "cat", "get-default"},
	"docker":      {"ps", "images", "logs", "inspect", "stats", "version", "info", "top", "port", "diff", "history", "network", "volume", "image", "container", "compose", "system"},
	"podman":      {"ps", "images", "logs", "inspect", "stats", "version", "info", "top", "port"},
	"yum":         {"list", "info", "search", "repolist", "provides", "whatprovides", "deplist", "history", "check-update"},
	"dnf":         {"list", "info", "search", "repolist", "provides", "repoquery", "history", "check-update"},
	"apt":         {"list", "show", "search", "policy"},
	"apt-cache":   {"show", "search", "policy", "depends", "rdepends", "showpkg", "madison"},
	"ip":          {"a", "addr", "address", "r", "route", "link", "l", "neigh", "n", "rule"},
	"timedatectl": {"status", "show", "list-timezones"},
	"hostnamectl": {"status"},
	"firewall-cmd": {"--state", "--list-all", "--list-ports", "--list-services", "--get-active-zones", "--get-default-zone",
		"--list-all-zones", "--get-zones", "--query-port", "--query-service"},
	"crontab":   {"-l"},
	"nginx":     {"-t", "-T", "-v", "-V"},
	"java":      {"-version", "--version"},
	"mysql":     {"--version", "-V"},
	"redis-cli": {"--version", "-v"},
	"openssl":   {"version", "x509", "s_client"},
}

// 这些选项会改东西
var badFlags = map[string][]string{
	"journalctl": {"--vacuum", "--rotate", "--flush", "--sync", "--relinquish", "--smart-relinquish", "--setup-keys", "-f", "--follow", "--update-catalog"},
	"tail":       {"-f", "-F", "--follow", "--retry"},
	"dmesg":      {"-c", "-C", "--clear", "--read-clear", "-n", "--console", "-w", "--follow", "-D", "-E"},
	"find":       {"-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprint0", "-fprintf", "-fls"},
	"sort":       {"-o", "--output", "--compress-program"},
	"xxd":        {"-r", "-revert", "--revert"},
	"tree":       {"-o"},
	"lastlog":    {"-C", "--clear", "-S", "--set"},
	"file":       {"-C", "--compile"},
	"blkid":      {"-g", "--garbage-collect"},
	"curl": {"-X", "--request", "-d", "--data", "--data-binary", "--data-raw", "--data-urlencode", "--json", "-F", "--form", "-T",
		"--upload-file", "-o", "--output", "-O", "--remote-name", "--remote-name-all", "-J", "--remote-header-name",
		"-D", "--dump-header", "-c", "--cookie-jar", "--trace", "--trace-ascii", "--stderr",
		"--create-dirs", "--output-dir", "--etag-save", "--hsts", "--alt-svc", "-K", "--config"},
	"nginx":        {"-s", "-e", "-g"},
	"crontab":      {"-r", "-e", "-i"},
	"firewall-cmd": {"--add", "--remove", "--reload", "--complete-reload", "--permanent", "--set", "--change", "--new", "--delete", "--runtime-to-permanent", "--panic", "--lockdown"},
	"top":          {},
	"sysctl":       {"-w", "--write", "-p", "--load", "--system"},
	"iptables":     {"-A", "-D", "-I", "-R", "-F", "-X", "-P", "-N", "-E", "-Z", "--append", "--delete", "--insert", "--replace", "--flush", "--policy", "--new-chain", "--delete-chain", "--zero"},
	"ip6tables":    {"-A", "-D", "-I", "-R", "-F", "-X", "-P", "-N", "-E", "-Z"},
	"openssl":      {"-out", "-sess_out", "-keylogfile", "-engine", "-keyout", "-writerand", "-provider", "-provider-path", "genrsa", "genpkey", "req"},
	"nc":           {"-e", "-c", "--exec", "--sh-exec", "--lua-exec", "-o", "--output", "-l", "--listen"},
	"unzip":        {"-d", "-o", "-n", "-u", "-f"},
	"rpm":          {"-i", "-U", "-F", "-e", "--install", "--upgrade", "--freshen", "--erase", "--import", "--rebuilddb", "--initdb", "--setperms", "--setugids", "--restore"},
	"dpkg":         {"-i", "-r", "-P", "--install", "--remove", "--purge", "--configure", "--unpack", "--set-selections", "--clear-selections"},
}

// 这些命令只有在用了指定选项时才只读
var needFlag = map[string][]string{
	"top":       {"-b", "-bn1", "-bn 1", "-n"},
	"ping":      {"-c"},
	"nc":        {"-z"},
	"sysctl":    {"-a", "-n", "--all"},
	"tar":       {"-t", "-tf", "-tzf", "-tvf", "-tvzf", "tf", "tzf", "tvf", "--list"},
	"unzip":     {"-l", "-Z"},
	"dpkg":      {"-l", "-L", "-s", "-S", "--list", "--listfiles", "--status", "--search", "-p", "--print-avail", "--get-selections"},
	"rpm":       {"-q", "--query", "-V", "--verify"},
	"iptables":  {"-L", "-S", "--list", "--list-rules", "-nL", "-nvL", "-vnL"},
	"ip6tables": {"-L", "-S", "--list", "-nL"},
	"mount":     {},
}

// docker / podman 的管理命令组，以及组里只读的操作
var (
	dockerGroups = []string{"container", "image", "network", "volume", "system", "compose", "builder", "plugin", "context"}
	dockerViews  = []string{"ls", "list", "ps", "inspect", "logs", "top", "port", "diff", "history", "df", "info", "images", "config", "version", "stats"}
)

// strictArgs 有些查看命令换个参数就会改东西：只放行查看的用法。
func strictArgs(name string, args []string) error {
	switch name {
	case "date": // 只能显示（+格式、-d 指定时间、-u、-I、-R……），不能设置时间
		for i := 0; i < len(args); i++ {
			a := args[i]
			switch {
			case strings.HasPrefix(a, "+"):
			case a == "-d" || a == "--date" || a == "-r" || a == "--reference" || a == "-f" || a == "--file" ||
				shortOptTakesNextArg(a, "drf"):
				if isShortFlagWithChar(a, "drfI", 's') {
					return fmt.Errorf("date 只能查看时间，不能设置")
				}
				i++ // 后面是值
			case strings.HasPrefix(a, "--set") || isShortFlagWithChar(a, "drfI", 's'):
				return fmt.Errorf("date 只能查看时间，不能设置")
			case strings.HasPrefix(a, "-"):
			default:
				return fmt.Errorf("date 只能查看时间，不能设置")
			}
		}
	case "hostname": // 只能查看
		ok := []string{"-f", "-s", "-i", "-I", "-d", "-A", "-a", "-y", "-v", "--fqdn", "--long", "--short", "--ip-address",
			"--all-ip-addresses", "--all-fqdns", "--domain", "--alias", "--yp", "--nis"}
		for _, a := range args {
			if !contains(ok, a) {
				return fmt.Errorf("hostname 只能查看主机名，不能修改")
			}
		}
	case "sysctl": // 带 = 的参数是改值
		for _, a := range args {
			if strings.Contains(a, "=") {
				return fmt.Errorf("sysctl 只能查看，不能设置（%s）", a)
			}
		}
	case "uniq": // 第二个文件名是输出文件（"-" 代表 stdin，也算输入文件）
		n := 0
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if a == "-f" || a == "-s" || a == "-w" || a == "--skip-fields" || a == "--skip-chars" || a == "--check-chars" ||
					shortOptTakesNextArg(a, "fsw") {
					i++
					continue
				}
				if strings.HasPrefix(a, "-") && a != "-" {
					continue
				}
			}
			n++
		}
		if n > 1 {
			return fmt.Errorf("uniq 只能读一个文件（第二个文件名会被写入）")
		}
	case "xxd": // 第二个位置参数是输出文件
		n := 0
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if a == "-c" || a == "-cols" || a == "--cols" || a == "-g" || a == "-groupsize" || a == "--groupsize" ||
					a == "-l" || a == "-len" || a == "--len" || a == "-o" || a == "-s" || a == "-seek" || a == "--seek" ||
					a == "-n" || a == "-name" || a == "--name" || shortOptTakesNextArg(a, "cglosn") {
					i++
					continue
				}
				if strings.HasPrefix(a, "-") && a != "-" {
					continue
				}
			}
			n++
		}
		if n > 1 {
			return fmt.Errorf("xxd 只能读一个文件（第二个文件名会被写入）")
		}
	case "tar": // 只能列出内容：只认 -t v z j J f 这几个选项和 --list
		for i, a := range args {
			switch {
			case a == "--list" || a == "--verbose" || a == "--gzip" || a == "--bzip2" || a == "--xz" || strings.HasPrefix(a, "--file="):
			case strings.HasPrefix(a, "--"):
				return fmt.Errorf("tar 列出内容时不能用 %s", a)
			case strings.HasPrefix(a, "-") || i == 0 && !strings.Contains(a, "/") && !strings.Contains(a, "."):
				if strings.Trim(strings.TrimPrefix(a, "-"), "tvzjJf") != "" {
					return fmt.Errorf("tar 只能用 -t 列出内容（%s 不行）", a)
				}
			}
		}
	}
	return nil
}

type globalFlagSpec struct {
	shortValued string
	longValued  map[string]bool
	singleWord  bool // true 表示类似 ip 的单横线多字符选项（不按 POSIX 短选项合写拆解）
}

var cmdGlobalFlags = map[string]globalFlagSpec{
	"docker": {
		shortValued: "Hlc",
		longValued: map[string]bool{
			"--config": true, "--context": true, "--host": true, "--log-level": true,
			"--tlscacert": true, "--tlscert": true, "--tlskey": true,
		},
	},
	"podman": {
		shortValued: "c",
		longValued: map[string]bool{
			"--cgroup-manager": true, "--cni-config-dir": true, "--conmon": true, "--connection": true,
			"--events-backend": true, "--hooks-dir": true, "--identity": true, "--log-level": true,
			"--module": true, "--namespace": true, "--network-cmd-path": true, "--network-config-dir": true,
			"--out": true, "--root": true, "--runroot": true, "--runtime": true, "--runtime-flag": true,
			"--storage-driver": true, "--storage-opt": true, "--tmpdir": true, "--url": true, "--volumepath": true,
			"--config": true, "--context": true, "--host": true,
		},
	},
	"systemctl": {
		shortValued: "tpHMnos",
		longValued: map[string]bool{
			"--type": true, "--state": true, "--property": true, "--host": true, "--machine": true,
			"--root": true, "--image": true, "--lines": true, "--output": true, "--signal": true,
			"--kill-who": true, "--kill-whom": true, "--preset-mode": true, "--timestamp": true,
			"--marked": true, "--drop-in": true, "--check-inhibitors": true, "--what": true,
			"--job-mode": true, "--reboot-argument": true, "--when": true,
		},
	},
	"yum": {
		shortValued: "cRdex",
		longValued: map[string]bool{
			"--config": true, "--installroot": true, "--releasever": true, "--enablerepo": true,
			"--disablerepo": true, "--repoid": true, "--repo": true, "--setopt": true, "--exclude": true,
			"--excludepkgs": true, "--color": true, "--rpmverbosity": true, "--comment": true,
			"--downloaddir": true, "--destdir": true, "--arch": true, "--forcearch": true,
			"--advisory": true, "--bz": true, "--cve": true, "--sec-severity": true,
			"--disableplugin": true, "--enableplugin": true, "--debuglevel": true, "--errorlevel": true,
		},
	},
	"dnf": {
		shortValued: "cRdex",
		longValued: map[string]bool{
			"--config": true, "--installroot": true, "--releasever": true, "--enablerepo": true,
			"--disablerepo": true, "--repoid": true, "--repo": true, "--setopt": true, "--exclude": true,
			"--excludepkgs": true, "--color": true, "--rpmverbosity": true, "--comment": true,
			"--downloaddir": true, "--destdir": true, "--arch": true, "--forcearch": true,
			"--advisory": true, "--bz": true, "--cve": true, "--sec-severity": true,
			"--disableplugin": true, "--enableplugin": true, "--debuglevel": true, "--errorlevel": true,
		},
	},
	"zypper": {
		shortValued: "cCRD",
		longValued: map[string]bool{
			"--root": true, "--installroot": true, "--config": true, "--userdata": true,
			"--reposd-dir": true, "--cache-dir": true, "--raw-cache-dir": true, "--solv-cache-dir": true,
			"--pkg-cache-dir": true, "--plus-repo": true, "--plus-content": true,
		},
	},
	"apt": {
		shortValued: "octa",
		longValued: map[string]bool{
			"--option": true, "--config-file": true, "--target-release": true,
			"--default-release": true, "--host-architecture": true,
		},
	},
	"apt-get": {
		shortValued: "octa",
		longValued: map[string]bool{
			"--option": true, "--config-file": true, "--target-release": true,
			"--default-release": true, "--host-architecture": true,
		},
	},
	"apt-cache": {
		shortValued: "octa",
		longValued: map[string]bool{
			"--option": true, "--config-file": true, "--target-release": true,
			"--default-release": true, "--host-architecture": true,
		},
	},
	"aptitude": {
		shortValued: "octa",
		longValued: map[string]bool{
			"--option": true, "--config-file": true, "--target-release": true,
			"--default-release": true, "--host-architecture": true,
		},
	},
	"ip": {
		singleWord: true,
		longValued: map[string]bool{
			"-f": true, "-family": true, "--family": true,
			"-n": true, "-netns": true, "--netns": true,
			"-b": true, "-batch": true, "--batch": true,
			"-l": true, "-loops": true, "--loops": true,
			"-rcvbuf": true, "--rcvbuf": true,
		},
	},
	"git": {
		shortValued: "Cc",
		longValued: map[string]bool{
			"--git-dir": true, "--work-tree": true, "--namespace": true, "--config-env": true,
		},
	},
	"kubectl": {
		shortValued: "ns",
		longValued: map[string]bool{
			"--namespace": true, "--context": true, "--kubeconfig": true, "--server": true,
			"--cluster": true, "--user": true, "--token": true,
		},
	},
}

var composeGlobalFlags = globalFlagSpec{
	shortValued: "fp",
	longValued: map[string]bool{
		"--file": true, "--project-name": true, "--env-file": true, "--profile": true,
		"--project-directory": true, "--ansi": true, "--progress": true, "--parallel": true,
	},
}

// extractSubcommand 跳过带参全局选项，返回真实子命令和其后的参数列表。
func extractSubcommand(name string, args []string) (string, []string) {
	spec, hasSpec := cmdGlobalFlags[name]
	return extractFirstPositional(args, spec, hasSpec)
}

func extractFirstPositional(args []string, spec globalFlagSpec, hasSpec bool) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				return args[i+1], args[i+2:]
			}
			return "", nil
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			return a, args[i+1:]
		}
		if hasSpec {
			if spec.longValued[a] {
				i++
				continue
			}
			if !spec.singleWord && spec.shortValued != "" && shortOptTakesNextArg(a, spec.shortValued) {
				i++
				continue
			}
		}
	}
	return "", nil
}

// extractDockerAction 返回 docker/podman 的一级子命令、组命令（如 container/volume/compose）的二级动作以及其后的参数。
func extractDockerAction(name string, args []string) (sub, action string, rest, actionRest []string) {
	sub, rest = extractSubcommand(name, args)
	if sub == "" {
		return "", "", nil, nil
	}
	if sub == "compose" {
		action, actionRest = extractFirstPositional(rest, composeGlobalFlags, true)
		return sub, action, rest, actionRest
	}
	if contains(dockerGroups, sub) {
		action, actionRest = extractFirstPositional(rest, globalFlagSpec{}, false)
	}
	return sub, action, rest, actionRest
}

func checkOne(seg string) error {
	w := words(strings.TrimSpace(seg))
	if len(w) == 0 {
		return fmt.Errorf("命令不完整")
	}
	if w[len(w)-1] == "&" {
		return fmt.Errorf("不能放到后台执行（&）")
	}
	// 前缀：sudo（只读命令以 root 执行）、timeout N
	for len(w) > 0 {
		base := path.Base(w[0])
		switch {
		case base == "sudo":
			w = w[1:]
			for len(w) > 0 && (w[0] == "-n" || w[0] == "-E") {
				w = w[1:]
			}
			if len(w) > 0 && strings.HasPrefix(w[0], "-") {
				return fmt.Errorf("sudo 只能直接跟命令（不能用 %s）", w[0])
			}
			continue
		case base == "timeout" && len(w) > 2 && !strings.HasPrefix(w[1], "-"):
			w = w[2:]
			continue
		}
		break
	}
	if len(w) == 0 {
		return fmt.Errorf("命令不完整")
	}
	name := path.Base(w[0])
	args := w[1:]
	if name == "curl" { // -o /dev/null 只是丢掉响应内容
		var keep []string
		for i := 0; i < len(args); i++ {
			if (args[i] == "-o" || args[i] == "--output") && i+1 < len(args) && args[i+1] == "/dev/null" {
				i++
				continue
			}
			keep = append(keep, args[i])
		}
		args = keep
	}
	if strings.Contains(w[0], "=") {
		return fmt.Errorf("不能设置环境变量（%s）", w[0])
	}
	joined := " " + strings.Join(args, " ") + " "
	for _, f := range badFlags[name] {
		if hasBadFlag(args, joined, f) || (name == "firewall-cmd" && strings.Contains(joined, " "+f)) {
			return fmt.Errorf("%s 不能用 %s（会改动服务器、或一直不结束）", name, strings.TrimSpace(f))
		}
	}
	switch name {
	case "service": // service <名字> status
		if len(args) == 2 && args[1] == "status" || len(args) == 1 && args[0] == "--status-all" {
			return nil
		}
		return fmt.Errorf("service 只能用来看状态（service <名字> status）")
	case "ip":
		for _, a := range args {
			if a == "-b" || a == "-batch" || a == "--batch" || strings.HasPrefix(a, "-batch=") || strings.HasPrefix(a, "--batch=") ||
				a == "-force" || a == "--force" {
				return fmt.Errorf("ip 不能用 %s（会改动网络配置）", a)
			}
			if contains([]string{"add", "del", "delete", "set", "flush", "change", "chg", "replace", "append", "prepend", "save", "restore", "exec"}, a) {
				return fmt.Errorf("ip 不能用 %s（会改动网络配置）", a)
			}
		}
	}
	if err := strictArgs(name, args); err != nil {
		return err
	}
	if subs, ok := subcommands[name]; ok {
		first := ""
		if _, hasSpec := cmdGlobalFlags[name]; hasSpec {
			first, _ = extractSubcommand(name, args)
		} else {
			for _, a := range args {
				if !strings.HasPrefix(a, "-") || contains(subs, a) {
					first = a
					break
				}
			}
		}
		if (first == "" && name != "systemctl" && name != "docker") || (first != "" && !contains(subs, first)) {
			return fmt.Errorf("%s %s 不是只读的用法（只能用 %s）", name, first, strings.Join(subs, "、"))
		}
		if name == "docker" || name == "podman" {
			sub, action, rest, actionRest := extractDockerAction(name, args)
			if sub == "logs" && (contains(rest, "-f") || contains(rest, "--follow") || hasBadFlag(rest, " "+strings.Join(rest, " ")+" ", "-f")) {
				return fmt.Errorf("docker logs 不能用 -f（会一直不结束）")
			}
			if action == "logs" && (contains(actionRest, "-f") || contains(actionRest, "--follow") || hasBadFlag(actionRest, " "+strings.Join(actionRest, " ")+" ", "-f")) {
				return fmt.Errorf("docker logs 不能用 -f（会一直不结束）")
			}
			if contains(rest, "--follow") {
				return fmt.Errorf("docker 不能用 --follow（会一直不结束）")
			}
			// docker container / image / network / compose … 后面的操作也只放行查看类的
			if sub != "" && contains(dockerGroups, sub) {
				if action == "" || !contains(dockerViews, action) {
					return fmt.Errorf("%s %s %s 不是只读的用法（只能用 %s）", name, sub, action, strings.Join(dockerViews, "、"))
				}
			}
		}
		return nil
	}
	if flags, ok := needFlag[name]; ok {
		if name == "mount" {
			if len(args) == 0 {
				return nil
			}
			return fmt.Errorf("mount 只能不带参数（列出已挂载的）")
		}
		if hasRequiredFlag(name, args, flags) {
			return nil
		}
		return fmt.Errorf("%s 只有加 %s 时才放行", name, strings.Join(flags, " / "))
	}
	switch name {
	case "journalctl", "tail", "dmesg", "find", "curl", "less", "more":
		if name == "less" || name == "more" {
			return fmt.Errorf("不能用 %s（交互式），用 cat、head、tail", name)
		}
		return nil
	case "sed", "awk":
		// 它们是完整的脚本语言，能写文件、执行命令，很难逐一检查：一律先给用户确认
		return fmt.Errorf("%s 能写文件、执行命令，不作为只读命令自动执行（查看文件用 grep、head、tail、cut）", name)
	}
	if v, ok := plain[name]; ok && v {
		return nil
	}
	return fmt.Errorf("%s 不在只读命令的名单里：可能会改动服务器，先不执行（需要的话请在终端里自己执行）", name)
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// hasBadFlag 黑名单匹配（保守 fail-closed）：参数里出现危险选项（完全匹配、--x=foo、--prefix 或单字母短选项合写）即拦截。
func hasBadFlag(args []string, joined, f string) bool {
	if strings.Contains(f, " ") || !strings.HasPrefix(f, "-") {
		return strings.Contains(joined, f) || contains(args, f)
	}
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == f || strings.HasPrefix(a, f+"=") || (strings.HasPrefix(f, "--") && strings.HasPrefix(a, f)) {
			return true
		}
		// 单字母选项合写：-tf、-bn1；或直接跟值：-ofile
		if len(f) == 2 && strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a[1:], f[1:]) {
			return true
		}
	}
	return false
}

// needFlagArgOpts 各白名单必选选项命令中「带值的短选项」集合，防止把其他选项的参数值里的字母（如 unzip -d/tmp/evil 的 'l'、nc -e/tmp/z 的 'z'）误判成必选开关。
var needFlagArgOpts = map[string]string{
	"top":       "dnpuUw",
	"ping":      "FIMQSTWilmpstw",
	"nc":        "GIOPTVWXYcegiopqsxw",
	"sysctl":    "fpr",
	"tar":       "fC",
	"unzip":     "dPxOI",
	"dpkg":      "irPRAC",
	"rpm":       "rDE",
	"iptables":  "tmpsdiogjwW",
	"ip6tables": "tmpsdiogjwW",
}

// hasRequiredFlag 白名单严格匹配：只识别真正的选项开关，跳过带值选项的参数与 "--" 后的位置参数，
// 绝不把带值短选项内联参数中的字母当作必选开关命中。
func hasRequiredFlag(name string, args []string, required []string) bool {
	argOpts := needFlagArgOpts[name]
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		// tar 旧式无横线选项簇仅允许出现在 args[0]（如 tar tvf a.tar）
		if name == "tar" && i == 0 && !strings.HasPrefix(a, "-") && !strings.Contains(a, "/") && !strings.Contains(a, ".") {
			if isShortFlagWithChar("-"+a, argOpts, 't') {
				return true
			}
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		for _, f := range required {
			if strings.Contains(f, " ") {
				parts := strings.Fields(f)
				if len(parts) == 2 && a == parts[0] && i+1 < len(args) && args[i+1] == parts[1] {
					return true
				}
				continue
			}
			if !strings.HasPrefix(f, "-") {
				continue
			}
			if a == f {
				return true
			}
			if strings.HasPrefix(f, "--") && strings.HasPrefix(a, f+"=") {
				return true
			}
			if !strings.HasPrefix(f, "--") && !strings.HasPrefix(a, "--") {
				if len(f) == 2 {
					if isShortFlagWithChar(a, argOpts, f[1]) {
						return true
					}
				} else if strings.HasPrefix(a, f) {
					// 多字符合写白名单如 -bn1、-nL、-nvL、-tvf：要求短选项前缀字符均非带值选项后再匹配
					okAll := true
					for k := 1; k < len(f); k++ {
						if !isShortFlagWithChar(a, argOpts, f[k]) {
							okAll = false
							break
						}
					}
					if okAll {
						return true
					}
				}
			}
		}
		// 若当前短选项消耗下一个独立参数（如 ping -I eth0、iptables -t nat），跳过其值防止值被当开关
		if argOpts != "" && shortOptTakesNextArg(a, argOpts) {
			i++
		}
	}
	return false
}
