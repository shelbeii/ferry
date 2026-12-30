package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// MaxJumpHops 跳板机链最大跳数（防止环或过深链式转发）。
const MaxJumpHops = 3

// JumpSpec 目标服务器的跳板机配置：既可写字符串（同配置另一个目标名、"user@host:port" 或逗号分隔多跳），
// 也可写内联对象（host / port / user / auth / identityFile / hostKey / proxy）。
type JumpSpec struct {
	Ref          string `yaml:"-" json:"ref,omitempty"`
	Host         string `yaml:"host,omitempty" json:"host,omitempty"`
	Port         int    `yaml:"port,omitempty" json:"port,omitempty"`
	User         string `yaml:"user,omitempty" json:"user,omitempty"`
	Auth         string `yaml:"auth,omitempty" json:"auth,omitempty"`
	IdentityFile string `yaml:"identityFile,omitempty" json:"identityFile,omitempty"`
	HostKey      string `yaml:"hostKey,omitempty" json:"hostKey,omitempty"`
	Proxy        string `yaml:"proxy,omitempty" json:"proxy,omitempty"`
}

type jumpSpecAlias JumpSpec

// StringLabel 返回 Target 的 user@host:port 标签（用于跳板机错误提示）。
func (t *Target) StringLabel() string {
	if t == nil {
		return ""
	}
	u := t.User
	if u == "" {
		u = "root"
	}
	p := t.Port
	if p == 0 {
		p = 22
	}
	return fmt.Sprintf("%s@%s:%d", u, t.Host, p)
}

// Empty 是否未配置跳板机。
func (j *JumpSpec) Empty() bool {
	return j == nil || (strings.TrimSpace(j.Ref) == "" && strings.TrimSpace(j.Host) == "")
}

// String 返回便于展示的跳板机摘要（脱敏代理密码）。
func (j *JumpSpec) String() string {
	if j == nil {
		return ""
	}
	if strings.TrimSpace(j.Ref) != "" && strings.TrimSpace(j.Host) == "" {
		return strings.TrimSpace(j.Ref)
	}
	if j.Host == "" {
		return ""
	}
	u := j.User
	if u == "" {
		u = "root"
	}
	p := j.Port
	if p == 0 {
		p = 22
	}
	return fmt.Sprintf("%s@%s:%d", u, j.Host, p)
}

// UnmarshalYAML 支持字符串和内联对象两种写法。
func (j *JumpSpec) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		j.Ref = strings.TrimSpace(n.Value)
		return nil
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("第 %d 行：jump 应为字符串（目标名或 user@host:port）或对象", n.Line)
	}
	if err := checkKeys(n, "host", "port", "user", "auth", "identityFile", "hostKey", "proxy"); err != nil {
		return err
	}
	var a jumpSpecAlias
	if err := n.Decode(&a); err != nil {
		return err
	}
	*j = JumpSpec(a)
	return nil
}

// MarshalYAML 纯字符串引用时输出标量，否则输出对象。
func (j JumpSpec) MarshalYAML() (any, error) {
	if strings.TrimSpace(j.Ref) != "" && strings.TrimSpace(j.Host) == "" {
		return strings.TrimSpace(j.Ref), nil
	}
	return jumpSpecAlias(j), nil
}

// UnmarshalJSON 同时支持字符串和对象（供 local.json / 桌面端表单使用）。
func (j *JumpSpec) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		j.Ref = strings.TrimSpace(s)
		return nil
	}
	var a jumpSpecAlias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*j = JumpSpec(a)
	return nil
}

var reSSHHost = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// validateHost 校验 SSH 目标、跳板机或代理主机地址：拒绝空白、换行、控制字符与非法字符，
// 仅允许合法 IPv4 / IPv6（含可选区域 ID）或由字母、数字、点、下划线、横线组成的主机名。
func validateHost(host string) error {
	if host == "" {
		return errors.New("host 不能为空")
	}
	for _, r := range host {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r < 0x20 || r == 0x7f {
			return errors.New("host 不能包含空白或控制字符")
		}
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if ipStr, zone, ok := strings.Cut(host, "%"); ok && zone != "" {
		if ip := net.ParseIP(ipStr); ip != nil && ip.To4() == nil && reSSHHost.MatchString(zone) {
			return nil
		}
		return fmt.Errorf("host %q 格式无效", host)
	}
	if !reSSHHost.MatchString(host) {
		return fmt.Errorf("host %q 格式无效（只能包含字母、数字、点、下划线、横线或合法 IP 地址）", host)
	}
	return nil
}

func validateBracketIPv6(host string) error {
	if err := validateHost(host); err != nil {
		return err
	}
	ipPart := host
	if ip, _, ok := strings.Cut(host, "%"); ok {
		ipPart = ip
	}
	if ip := net.ParseIP(ipPart); ip == nil || ip.To4() != nil {
		return fmt.Errorf("IPv6 地址 %q 格式无效", host)
	}
	return nil
}

func safeProxyParseError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		var esc url.EscapeError
		if errors.As(ue.Err, &esc) {
			return errors.New("proxy 格式无效：包含未正确转义的 % 字符（若密码含特殊字符请先做 URL 编码）")
		}
		msg := ue.Err.Error()
		switch {
		case strings.Contains(msg, "control character"):
			return errors.New("proxy 格式无效：包含非法控制字符")
		case strings.Contains(msg, "missing protocol scheme"):
			return errors.New("proxy 格式无效：缺少协议前缀（仅支持 socks5://、socks5h://、http://、https://）")
		case strings.Contains(msg, "invalid port"):
			return errors.New("proxy 格式无效：端口格式无效（若密码含特殊字符请先做 URL 编码）")
		}
	}
	return errors.New("proxy 格式无效，请检查代理 URL 格式（若密码含特殊字符请先做 URL 编码）")
}

func isSafeMaskUser(u string) bool {
	for _, r := range u {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '@' || r == ':' || r == '/' || r == '?' || r == '#' {
			return false
		}
	}
	return true
}

func sanitizeMaskPart(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) || r == '\r' || r == '\n' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func maskRawProxyURL(raw string) string {
	if sep := strings.Index(raw, "://"); sep >= 0 {
		prefix := sanitizeMaskPart(raw[:sep+3])
		rest := raw[sep+3:]
		if at := strings.LastIndexByte(rest, '@'); at >= 0 {
			userinfo := rest[:at]
			hostPart := sanitizeMaskPart(rest[at+1:])
			if user, _, hasColon := strings.Cut(userinfo, ":"); hasColon && isSafeMaskUser(user) {
				return prefix + user + ":***@" + hostPart
			}
			return prefix + "***@" + hostPart
		}
		return prefix + "***"
	}
	if at := strings.LastIndexByte(raw, '@'); at >= 0 {
		userinfo := raw[:at]
		hostPart := sanitizeMaskPart(raw[at+1:])
		if user, _, hasColon := strings.Cut(userinfo, ":"); hasColon && isSafeMaskUser(user) {
			return user + ":***@" + hostPart
		}
		return "***@" + hostPart
	}
	return "***"
}

// ValidateProxyURL 校验 SSH 代理地址（仅允许 socks5 / socks5h / http / https）。
func ValidateProxyURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	if strings.ContainsAny(raw, "\r\n\x00") {
		return errors.New("proxy 格式无效：包含非法控制字符")
	}
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		return errors.New("proxy 格式无效：缺少协议前缀（仅支持 socks5://、socks5h://、http://、https://）")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return safeProxyParseError(err)
	}
	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h", "http", "https":
	default:
		return fmt.Errorf("proxy 协议不支持 %q（仅支持 socks5://、socks5h://、http://、https://）", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("proxy 缺少主机地址")
	}
	if err := validateHost(u.Hostname()); err != nil {
		return errors.New("proxy 主机地址无效（不能包含空白、控制字符或非法符号）")
	}
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != portStr {
			return errors.New("proxy 端口无效（须为 1～65535）")
		}
	}
	return nil
}

// MaskProxyURL 隐藏代理地址中的密码，用于日志、连接池标签与错误提示。
// 即使代理 URL 因特殊字符无法通过 url.Parse 解析，也会按兜底规则脱敏，绝不回显明文凭据。
func MaskProxyURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return maskRawProxyURL(raw)
	}
	if u.Opaque != "" && strings.Contains(u.Opaque, "@") {
		return maskRawProxyURL(raw)
	}
	if u.User == nil {
		return raw
	}
	if _, hasPass := u.User.Password(); !hasPass {
		return raw
	}
	cp := *u
	cp.User = url.UserPassword(u.User.Username(), "***")
	return strings.ReplaceAll(cp.String(), "%2A%2A%2A", "***")
}

// ParseJumpRef 解析单跳字符串：[user@]host[:port]。
// 若只写了合法目标名（不含 @、:、.）则返回 isAddr=false（按目标名引用）。
func ParseJumpRef(ref string) (user, host string, port int, isAddr bool, err error) {
	if strings.ContainsAny(ref, "\r\n\x00") {
		return "", "", 0, true, errors.New("跳板机地址不能包含换行或控制字符")
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", 0, false, errors.New("跳板机不能为空")
	}
	for _, r := range ref {
		if unicode.IsControl(r) {
			return "", "", 0, true, errors.New("跳板机地址不能包含控制字符")
		}
	}
	if !strings.ContainsAny(ref, "@:.[") && reTarget.MatchString(ref) {
		return "", "", 0, false, nil
	}
	rest := ref
	if u, h, ok := strings.Cut(rest, "@"); ok {
		user = strings.TrimSpace(u)
		rest = strings.TrimSpace(h)
		for _, r := range user {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				return "", "", 0, true, fmt.Errorf("跳板机 %q 的用户名无效", ref)
			}
		}
	}
	if rest == "" {
		return "", "", 0, true, fmt.Errorf("跳板机 %q 缺少主机地址", ref)
	}
	if strings.HasPrefix(rest, "[") {
		if h, pStr, splitErr := net.SplitHostPort(rest); splitErr == nil {
			if err := validateBracketIPv6(h); err != nil {
				return "", "", 0, true, fmt.Errorf("跳板机 %q 主机无效：%v", ref, err)
			}
			p, perr := strconv.Atoi(pStr)
			if perr != nil || p < 1 || p > 65535 || strconv.Itoa(p) != pStr {
				return "", "", 0, true, fmt.Errorf("跳板机 %q 端口无效", ref)
			}
			return user, h, p, true, nil
		}
		if strings.HasSuffix(rest, "]") {
			h := strings.TrimSuffix(strings.TrimPrefix(rest, "["), "]")
			if err := validateBracketIPv6(h); err != nil {
				return "", "", 0, true, fmt.Errorf("跳板机 %q 主机无效：%v", ref, err)
			}
			return user, h, 22, true, nil
		}
		return "", "", 0, true, fmt.Errorf("跳板机 %q IPv6 地址格式无效", ref)
	}
	if strings.Count(rest, ":") == 1 {
		h, pStr, splitErr := net.SplitHostPort(rest)
		if splitErr != nil || h == "" {
			return "", "", 0, true, fmt.Errorf("跳板机 %q 格式无效", ref)
		}
		if err := validateHost(h); err != nil {
			return "", "", 0, true, fmt.Errorf("跳板机 %q 主机无效：%v", ref, err)
		}
		p, perr := strconv.Atoi(pStr)
		if perr != nil || p < 1 || p > 65535 || strconv.Itoa(p) != pStr {
			return "", "", 0, true, fmt.Errorf("跳板机 %q 端口无效", ref)
		}
		return user, h, p, true, nil
	}
	if strings.Count(rest, ":") > 1 {
		return "", "", 0, true, fmt.Errorf("跳板机 %q 的 IPv6 地址需要用中括号包裹，如 [::1]:22", ref)
	}
	if err := validateHost(rest); err != nil {
		return "", "", 0, true, fmt.Errorf("跳板机 %q 主机无效：%v", ref, err)
	}
	return user, rest, 22, true, nil
}

// SplitJumpRefs 按逗号切分多跳 ProxyJump 字符串。
func SplitJumpRefs(ref string) []string {
	var out []string
	for _, part := range strings.Split(ref, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func validateJumpSpec(j *JumpSpec, where string, bad func(string, ...any)) {
	if j == nil || j.Empty() {
		return
	}
	if j.Ref != "" {
		if strings.ContainsAny(j.Ref, "\r\n\x00") {
			bad("%s.jump：跳板机地址不能包含换行或控制字符", where)
			return
		}
		hops := SplitJumpRefs(j.Ref)
		if len(hops) > MaxJumpHops {
			bad("%s.jump：最多支持 %d 跳跳板机（当前 %d 跳）", where, MaxJumpHops, len(hops))
		}
		for _, hop := range hops {
			if _, _, _, _, err := ParseJumpRef(hop); err != nil {
				bad("%s.jump：%v", where, err)
			}
		}
		return
	}
	if strings.TrimSpace(j.Host) == "" {
		bad("%s.jump：host 不能为空", where)
	} else if err := validateHost(j.Host); err != nil {
		bad("%s.jump：%v", where, err)
	}
	if j.Port == 0 {
		j.Port = 22
	}
	if j.Port < 1 || j.Port > 65535 {
		bad("%s.jump：port 无效", where)
	}
	if j.User == "" {
		j.User = "root"
	} else {
		for _, r := range j.User {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				bad("%s.jump：user 无效", where)
				break
			}
		}
	}
	switch j.Auth {
	case "", "key":
		if j.Auth == "" {
			j.Auth = "key"
		}
	case "password":
		if j.IdentityFile != "" {
			bad("%s.jump：auth: password 时不要同时设置 identityFile", where)
		}
	default:
		bad("%s.jump：auth 只能是 key 或 password", where)
	}
	if j.HostKey != "" && !strings.HasPrefix(j.HostKey, "SHA256:") {
		bad("%s.jump：hostKey 应为 SHA256:... 格式的指纹", where)
	}
	if err := ValidateProxyURL(j.Proxy); err != nil {
		bad("%s.jump：%v", where, err)
	}
}

func validateTargetJumps(f *File, bad func(string, ...any)) {
	for _, name := range f.TargetNames() {
		t := f.Targets[name]
		if t == nil || t.Jump == nil || t.Jump.Empty() {
			continue
		}
		where := "targets." + name
		visited := map[string]bool{name: true}
		hops := 0
		var walk func(cur *JumpSpec, depth int)
		walk = func(cur *JumpSpec, depth int) {
			if cur == nil || cur.Empty() {
				return
			}
			if cur.Ref == "" {
				hops++
				if hops > MaxJumpHops {
					bad("%s.jump：跳板机链超过上限 %d 跳", where, MaxJumpHops)
				}
				return
			}
			parts := SplitJumpRefs(cur.Ref)
			for _, part := range parts {
				if hops >= MaxJumpHops {
					bad("%s.jump：跳板机链超过上限 %d 跳", where, MaxJumpHops)
					return
				}
				_, _, _, isAddr, err := ParseJumpRef(part)
				if err != nil {
					return
				}
				next, ok := f.Targets[part]
				if !ok || next == nil {
					if isAddr {
						hops++
						continue
					}
					// 如果既不是同文件里的目标，也不是 host[:port] 地址，则报找不到目标
					bad("%s.jump：找不到引用的跳板目标 %q（如要写主机名或地址请用 user@host[:port] 或对象形式）", where, part)
					return
				}
				if visited[part] {
					bad("%s.jump：检测到跳板机循环引用（%s）", where, part)
					return
				}
				hops++
				visited[part] = true
				walk(next.Jump, depth+1)
				delete(visited, part)
			}
		}
		walk(t.Jump, 0)
		if strings.TrimSpace(t.Proxy) != "" {
			if hopProxy, hopLabel := firstJumpHopProxy(f, t.Jump, map[string]bool{name: true}, 0); hopProxy != "" {
				bad("%s：同时配置了 proxy 和跳板机 %s 的 proxy（两者不会串联；请只保留一处 proxy）", where, hopLabel)
			}
		}
	}
}

// firstJumpHopProxy 查找跳板机链最外层第一跳（本机直连的那一跳）自身是否已配置 proxy。
func firstJumpHopProxy(f *File, j *JumpSpec, visited map[string]bool, depth int) (proxy, hopLabel string) {
	if j == nil || j.Empty() || depth >= MaxJumpHops {
		return "", ""
	}
	if j.Ref == "" {
		return strings.TrimSpace(j.Proxy), j.String()
	}
	parts := SplitJumpRefs(j.Ref)
	if len(parts) == 0 {
		return "", ""
	}
	first := parts[0]
	if f != nil && !visited[first] {
		if ref, ok := f.Targets[first]; ok && ref != nil {
			if !ref.Jump.Empty() {
				nextVisited := make(map[string]bool, len(visited)+1)
				for k, v := range visited {
					nextVisited[k] = v
				}
				nextVisited[first] = true
				if p, lbl := firstJumpHopProxy(f, ref.Jump, nextVisited, depth+1); p != "" {
					return p, lbl
				}
			}
			if p := strings.TrimSpace(ref.Proxy); p != "" {
				return p, first
			}
		}
	}
	return "", ""
}
