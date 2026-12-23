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
	patterns            []string
	hostName            string
	port                int
	user                string
	identityFile        string
	proxyJump           string
	ignoredProxyCommand bool
}

// ParseSSHConfig 只读解析 OpenSSH config（支持 Include 与 Host 继承，忽略 ProxyCommand）。
func ParseSSHConfig(configPath string) ([]SSHConfigHost, error) {
	if strings.TrimSpace(configPath) == "" {
		configPath = DefaultSSHConfigPath()
	}
	if configPath == "" {
		return nil, nil
	}
	var blocks []*sshBlock
	seen := map[string]bool{}
	if err := parseSSHConfigFile(configPath, filepath.Dir(configPath), 0, seen, &blocks); err != nil {
		return nil, err
	}

	// 收集全部非通配符的具体 Host 别名（保持出现顺序去重）
	var aliases []string
	aliasSeen := map[string]bool{}
	for _, b := range blocks {
		for _, pat := range b.patterns {
			if strings.HasPrefix(pat, "!") || strings.ContainsAny(pat, "*?") {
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
		// OpenSSH 语义：先匹配到的指令优先生效（first match wins）
		for _, b := range blocks {
			if !matchHostPatterns(alias, b.patterns) {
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
			if b.ignoredProxyCommand {
				h.IgnoredProxyCommand = true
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

func parseSSHConfigFile(filePath, baseDir string, depth int, seen map[string]bool, blocks *[]*sshBlock) error {
	if depth > 4 {
		return nil
	}
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return err
	}
	if seen[abs] {
		return nil
	}
	seen[abs] = true

	f, err := os.Open(abs)
	if err != nil {
		if os.IsNotExist(err) && depth > 0 {
			return nil
		}
		return err
	}
	defer f.Close()

	var cur *sshBlock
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
			for _, pat := range splitSSHFields(val) {
				pat = expandTildePath(pat)
				if !filepath.IsAbs(pat) {
					pat = filepath.Join(baseDir, pat)
				}
				matches, _ := filepath.Glob(pat)
				for _, m := range matches {
					_ = parseSSHConfigFile(m, baseDir, depth+1, seen, blocks)
				}
			}
		case "host":
			pats := splitSSHFields(val)
			if len(pats) > 0 {
				cur = &sshBlock{patterns: pats}
				*blocks = append(*blocks, cur)
			}
		case "match":
			// Match 块不作为静态 Host 导入，避免误把条件块套用到前面的 Host 上
			cur = nil
		case "hostname":
			if cur != nil && cur.hostName == "" {
				cur.hostName = unquoteSSH(val)
			}
		case "port":
			if cur != nil && cur.port == 0 {
				if p, err := strconv.Atoi(unquoteSSH(val)); err == nil && p >= 1 && p <= 65535 {
					cur.port = p
				}
			}
		case "user":
			if cur != nil && cur.user == "" {
				cur.user = unquoteSSH(val)
			}
		case "identityfile":
			if cur != nil && cur.identityFile == "" {
				cur.identityFile = unquoteSSH(val)
			}
		case "proxyjump":
			if cur != nil && cur.proxyJump == "" {
				cur.proxyJump = unquoteSSH(val)
			}
		case "proxycommand":
			if cur != nil && !strings.EqualFold(unquoteSSH(val), "none") {
				cur.ignoredProxyCommand = true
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
