package remote

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// SSHConfigHost 从 ~/.ssh/config 解析出的一条具体主机配置（只读，不执行 ProxyCommand）。
type SSHConfigHost struct {
	Alias               string `json:"alias"`
	HostName            string `json:"hostName"`
	Port                int    `json:"port"`
	User                string `json:"user,omitempty"`
	IdentityFile        string `json:"identityFile,omitempty"`
	ProxyJump           string `json:"proxyJump,omitempty"`
	IgnoredProxyCommand bool   `json:"ignoredProxyCommand,omitempty"`
}

// DefaultSSHConfigPath 返回当前用户默认的 ~/.ssh/config 路径。
func DefaultSSHConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".ssh", "config")
}

type sshBlock struct {
	parentFilters       [][]string // 来自外层 Host 块（经 Include 传递）的匹配条件，全部满足才生效
	ownPatterns         []string   // 本块自身 Host 模式；为空表示文件顶部无头全局/继承块
	hostName            string
	port                int
	user                string
	identityFile        string
	proxyJump           string
	proxyCommandSet     bool
	ignoredProxyCommand bool
}

func (b *sshBlock) matches(alias string) bool {
	if !matchAllFilters(alias, b.parentFilters) {
		return false
	}
	if len(b.ownPatterns) == 0 {
		return true
	}
	return matchHostPatterns(alias, b.ownPatterns)
}

func matchAllFilters(alias string, filters [][]string) bool {
	for _, pats := range filters {
		if !matchHostPatterns(alias, pats) {
			return false
		}
	}
	return true
}

func cloneFilters(in [][]string) [][]string {
	if len(in) == 0 {
		return nil
	}
	out := make([][]string, len(in))
	for i, f := range in {
		out[i] = append([]string(nil), f...)
	}
	return out
}

// ParseSSHConfig 只读解析 OpenSSH config（支持顶层全局指令、Include 条件继承、Host 继承与 ProxyCommand none 语义）。
func ParseSSHConfig(configPath string) ([]SSHConfigHost, error) {
	if strings.TrimSpace(configPath) == "" {
		configPath = DefaultSSHConfigPath()
	}
	if configPath == "" {
		return nil, nil
	}
	var blocks []*sshBlock
	inStack := map[string]bool{}
	if err := parseSSHConfigFile(configPath, filepath.Dir(configPath), 0, inStack, nil, &blocks); err != nil {
		return nil, err
	}

	// 收集全部非通配符的具体 Host 别名（保持出现顺序去重，且必须满足外层 Include 的父 Host 条件）
	var aliases []string
	aliasSeen := map[string]bool{}
	for _, b := range blocks {
		for _, pat := range b.ownPatterns {
			if strings.HasPrefix(pat, "!") || strings.ContainsAny(pat, "*?") {
				continue
			}
			if !matchAllFilters(pat, b.parentFilters) {
				continue
			}
			key := strings.ToLower(pat)
			if !aliasSeen[key] {
				aliasSeen[key] = true
				aliases = append(aliases, pat)
			}
		}
	}

	out := make([]SSHConfigHost, 0, len(aliases))
	for _, alias := range aliases {
		h := SSHConfigHost{Alias: alias}
		proxyCommandSet := false
		// OpenSSH 语义：先匹配到的指令优先生效（first match wins）
		for _, b := range blocks {
			if !b.matches(alias) {
				continue
			}
			if h.HostName == "" && b.hostName != "" {
				h.HostName = b.hostName
			}
			if h.Port == 0 && b.port > 0 {
				h.Port = b.port
			}
			if h.User == "" && b.user != "" {
				h.User = b.user
			}
			if h.IdentityFile == "" && b.identityFile != "" {
				h.IdentityFile = b.identityFile
			}
			if h.ProxyJump == "" && b.proxyJump != "" {
				h.ProxyJump = b.proxyJump
			}
			if !proxyCommandSet && b.proxyCommandSet {
				proxyCommandSet = true
				h.IgnoredProxyCommand = b.ignoredProxyCommand
			}
		}
		if h.Port == 0 {
			h.Port = 22
		}
		if h.HostName == "" {
			h.HostName = alias
		} else {
			h.HostName = expandSSHTokens(h.HostName, alias, "", h.Port, h.User)
		}
		if h.IdentityFile != "" {
			h.IdentityFile = expandSSHTokens(h.IdentityFile, alias, h.HostName, h.Port, h.User)
		}
		if strings.EqualFold(h.ProxyJump, "none") {
			h.ProxyJump = ""
		}
		out = append(out, h)
	}
	return out, nil
}

func parseSSHConfigFile(filePath, baseDir string, depth int, inStack map[string]bool, parentFilters [][]string, blocks *[]*sshBlock) error {
	if depth > 4 {
		return nil
	}
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return err
	}
	if inStack[abs] {
		return nil
	}
	inStack[abs] = true
	defer delete(inStack, abs)

	f, err := os.Open(abs)
	if err != nil {
		if os.IsNotExist(err) && depth > 0 {
			return nil
		}
		return err
	}
	defer f.Close()

	var cur *sshBlock
	var curPatterns []string
	inMatch := false
	ensureBlock := func() *sshBlock {
		if inMatch {
			return nil
		}
		if cur == nil {
			cur = &sshBlock{
				parentFilters: cloneFilters(parentFilters),
				ownPatterns:   append([]string(nil), curPatterns...),
			}
			*blocks = append(*blocks, cur)
		}
		return cur
	}

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val := splitSSHDirective(line)
		if key == "" || val == "" {
			continue
		}
		switch strings.ToLower(key) {
		case "include":
			// Match 条件块内的 Include 不能提升为全局导入
			if inMatch {
				continue
			}
			childFilters := cloneFilters(parentFilters)
			if len(curPatterns) > 0 {
				childFilters = append(childFilters, append([]string(nil), curPatterns...))
			}
			for _, pat := range splitSSHFields(val) {
				pat = expandTildePath(pat)
				if !filepath.IsAbs(pat) {
					pat = filepath.Join(baseDir, pat)
				}
				matches, _ := filepath.Glob(pat)
				for _, m := range matches {
					_ = parseSSHConfigFile(m, baseDir, depth+1, inStack, childFilters, blocks)
				}
			}
			// Include 之后的同块指令需排在被包含文件的块之后，保持 OpenSSH 精确先匹配优先顺序
			cur = nil
		case "host":
			pats := splitSSHFields(val)
			if len(pats) > 0 {
				inMatch = false
				curPatterns = pats
				cur = &sshBlock{
					parentFilters: cloneFilters(parentFilters),
					ownPatterns:   pats,
				}
				*blocks = append(*blocks, cur)
			}
		case "match":
			// Match 块不作为静态 Host 导入，同时抑制其内部的 Include 与指令
			inMatch = true
			curPatterns = nil
			cur = nil
		case "hostname":
			if b := ensureBlock(); b != nil && b.hostName == "" {
				b.hostName = unquoteSSH(val)
			}
		case "port":
			if b := ensureBlock(); b != nil && b.port == 0 {
				if p, err := strconv.Atoi(unquoteSSH(val)); err == nil && p >= 1 && p <= 65535 {
					b.port = p
				}
			}
		case "user":
			if b := ensureBlock(); b != nil && b.user == "" {
				b.user = unquoteSSH(val)
			}
		case "identityfile":
			if b := ensureBlock(); b != nil && b.identityFile == "" {
				b.identityFile = unquoteSSH(val)
			}
		case "proxyjump":
			if b := ensureBlock(); b != nil && b.proxyJump == "" {
				b.proxyJump = unquoteSSH(val)
			}
		case "proxycommand":
			if b := ensureBlock(); b != nil && !b.proxyCommandSet {
				b.proxyCommandSet = true
				if !strings.EqualFold(unquoteSSH(val), "none") {
					b.ignoredProxyCommand = true
				}
			}
		}
	}
	return sc.Err()
}

func splitSSHDirective(line string) (string, string) {
	// 去除非引号内的行尾注释
	inQuote := false
	for i := 0; i < len(line); i++ {
		if line[i] == '"' {
			inQuote = !inQuote
		} else if line[i] == '#' && !inQuote {
			line = strings.TrimSpace(line[:i])
			break
		}
	}
	// OpenSSH 允许 "Key Value" 或 "Key=Value"
	for i := 0; i < len(line); i++ {
		if line[i] == '=' || line[i] == ' ' || line[i] == '\t' {
			key := strings.TrimSpace(line[:i])
			rest := strings.TrimSpace(line[i+1:])
			rest = strings.TrimPrefix(rest, "=")
			return key, strings.TrimSpace(rest)
		}
	}
	return "", ""
}

func splitSSHFields(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '"':
			inQuote = !inQuote
		case (ch == ' ' || ch == '\t') && !inQuote:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func unquoteSSH(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

func matchHostPatterns(alias string, patterns []string) bool {
	matched := false
	for _, pat := range patterns {
		neg := strings.HasPrefix(pat, "!")
		if neg {
			pat = pat[1:]
		}
		if wildcardMatch(pat, alias) {
			if neg {
				return false
			}
			matched = true
		}
	}
	return matched
}

func wildcardMatch(pattern, s string) bool {
	p, t := strings.ToLower(pattern), strings.ToLower(s)
	pi, ti, star, match := 0, 0, -1, 0
	for ti < len(t) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]):
			pi++
			ti++
		case pi < len(p) && p[pi] == '*':
			star = pi
			match = ti
			pi++
		case star != -1:
			pi = star + 1
			match++
			ti = match
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func expandTildePath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func expandSSHTokens(raw, alias, hostName string, port int, user string) string {
	r := raw
	if hostName == "" {
		hostName = alias
	}
	r = strings.ReplaceAll(r, "%%", "\x00")
	r = strings.ReplaceAll(r, "%h", hostName)
	r = strings.ReplaceAll(r, "%n", alias)
	r = strings.ReplaceAll(r, "%p", strconv.Itoa(port))
	if user != "" {
		r = strings.ReplaceAll(r, "%r", user)
	}
	r = strings.ReplaceAll(r, "\x00", "%")
	return r
}
