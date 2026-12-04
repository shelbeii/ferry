package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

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

// ValidateProxyURL 校验 SSH 代理地址（仅允许 socks5 / socks5h / http / https）。
func ValidateProxyURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("proxy 格式无效：%w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h", "http", "https":
	default:
		return fmt.Errorf("proxy 协议不支持 %q（仅支持 socks5://、socks5h://、http://、https://）", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("proxy 缺少主机地址")
	}
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("proxy 端口无效：%q", portStr)
		}
	}
	return nil
}

// MaskProxyURL 隐藏代理地址中的密码，用于日志、连接池标签与错误提示。
func MaskProxyURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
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
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", 0, false, errors.New("跳板机不能为空")
	}
	if !strings.ContainsAny(ref, "@:.[") && reTarget.MatchString(ref) {
		return "", "", 0, false, nil
	}
	rest := ref
	if u, h, ok := strings.Cut(rest, "@"); ok {
		user = strings.TrimSpace(u)
		rest = strings.TrimSpace(h)
	}
	if rest == "" {
		return "", "", 0, true, fmt.Errorf("跳板机 %q 缺少主机地址", ref)
	}
	if strings.HasPrefix(rest, "[") {
		if h, pStr, splitErr := net.SplitHostPort(rest); splitErr == nil {
			p, perr := strconv.Atoi(pStr)
			if perr != nil || p < 1 || p > 65535 {
				return "", "", 0, true, fmt.Errorf("跳板机 %q 端口无效", ref)
			}
			return user, h, p, true, nil
		}
		if strings.HasSuffix(rest, "]") {
			return user, strings.TrimSuffix(strings.TrimPrefix(rest, "["), "]"), 22, true, nil
		}
		return "", "", 0, true, fmt.Errorf("跳板机 %q IPv6 地址格式无效", ref)
	}
	if strings.Count(rest, ":") == 1 {
		h, pStr, splitErr := net.SplitHostPort(rest)
		if splitErr != nil || h == "" {
			return "", "", 0, true, fmt.Errorf("跳板机 %q 格式无效", ref)
		}
		p, perr := strconv.Atoi(pStr)
		if perr != nil || p < 1 || p > 65535 {
			return "", "", 0, true, fmt.Errorf("跳板机 %q 端口无效", ref)
		}
		return user, h, p, true, nil
	}
	if strings.Count(rest, ":") > 1 {
		return "", "", 0, true, fmt.Errorf("跳板机 %q 的 IPv6 地址需要用中括号包裹，如 [::1]:22", ref)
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
	}
	if j.Port == 0 {
		j.Port = 22
	}
	if j.Port < 1 || j.Port > 65535 {
		bad("%s.jump：port 无效", where)
	}
	if j.User == "" {
		j.User = "root"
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
				if !ok {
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
