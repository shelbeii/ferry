package config

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

// Scope 变量作用域。查找顺序：内置变量 → 应用 vars → 目标 vars → 项目 vars。
//
//	${name}      变量；变量的值里还可以再引用变量
//	${env:NAME}  本机环境变量（未设置时报错）
//	${each:name} 只在构建命令里：同一条构建的各应用的 name 变量，逗号连接
//	$${          字面的 ${
//
// 内置变量（部署时）：project target app root appDir releases current shared release user host
// artifact（current 下的程序文件）java（java 可执行文件）。
type Scope struct {
	Builtins map[string]string
	Dynamic  func(name string) (string, bool)
	Layers   []map[string]string
	Each     func(name string) (string, error)
}

// UndefinedVarError 是变量在当前作用域中没有定义。
type UndefinedVarError struct{ Name string }

func (e *UndefinedVarError) Error() string { return fmt.Sprintf("未定义的变量 ${%s}", e.Name) }

// UnsetEnvVarError 引用的本机环境变量 ${env:NAME} 当前未设置。
type UnsetEnvVarError struct{ Name string }

func (e *UnsetEnvVarError) Error() string {
	return fmt.Sprintf("本机环境变量 %s 未设置", e.Name)
}

func (e *UndefinedVarError) CanDefine() bool {
	return reVar.MatchString(e.Name) && !slices.Contains(BuiltinNames, e.Name)
}

// Expand 展开字符串里的变量。
func (sc *Scope) Expand(s string) (string, error) { return sc.expand(s, 0) }

// ExpandAll 展开列表中的每一项。
func (sc *Scope) ExpandAll(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, s := range in {
		v, err := sc.Expand(s)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// ExpandMap 展开 map 的值。
func (sc *Scope) ExpandMap(in map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(in))
	for k, s := range in {
		v, err := sc.Expand(s)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		out[k] = v
	}
	return out, nil
}

// maxExpanded 一个值展开变量后最长多少。
const maxExpanded = 1 << 20

func clipText(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func (sc *Scope) expand(s string, depth int) (string, error) {
	if depth > 8 {
		return "", fmt.Errorf("变量引用层数过多（循环引用？）：%q", s)
	}
	if !strings.Contains(s, "${") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "$${") {
			b.WriteString("${")
			i += 3
			continue
		}
		if strings.HasPrefix(s[i:], "${") {
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				return "", fmt.Errorf("变量没有闭合：%q", s)
			}
			name := strings.TrimSpace(s[i+2 : i+2+end])
			v, err := sc.resolve(name, depth)
			if err != nil {
				return "", err
			}
			b.WriteString(v)
			if b.Len() > maxExpanded { // 变量里层层重复引用别的变量时，展开后会成倍变长
				return "", fmt.Errorf("变量展开后太长（超过 %d KB，是不是层层重复引用了变量？）：%q", maxExpanded>>10, clipText(s, 80))
			}
			i += 3 + end
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), nil
}

func (sc *Scope) resolve(name string, depth int) (string, error) {
	switch {
	case name == "":
		return "", fmt.Errorf("空变量 ${}")
	case strings.HasPrefix(name, "env:"):
		key := strings.TrimPrefix(name, "env:")
		v, ok := os.LookupEnv(key)
		if !ok {
			return "", &UnsetEnvVarError{Name: key}
		}
		return v, nil
	case strings.HasPrefix(name, "each:"):
		if sc.Each == nil {
			return "", fmt.Errorf("${%s} 只能用在构建命令里", name)
		}
		return sc.Each(strings.TrimPrefix(name, "each:"))
	}
	if v, ok := sc.Builtins[name]; ok {
		return v, nil
	}
	if sc.Dynamic != nil {
		if v, ok := sc.Dynamic(name); ok {
			return v, nil
		}
	}
	for _, layer := range sc.Layers {
		if v, ok := layer[name]; ok {
			return sc.expand(v, depth+1)
		}
	}
	return "", &UndefinedVarError{Name: name}
}

// BuiltinNames 内置变量名（不能在 vars 中重新定义）。
var BuiltinNames = []string{
	"project", "target", "app", "root", "appDir", "versions", "releases", "running", "current", "logs", "data", "shared",
	"release", "user", "host", "artifact", "java", "configDir",
	"git.commit", "git.short", "git.branch", "git.tag",
}

// VarLayers 返回从高到低排列的变量查找层：本次临时变量（--var / FERRY_VAR_*）→ 调用方传入层（如 app、target）→ 项目 vars。
func (f *File) VarLayers(extra ...map[string]string) []map[string]string {
	out := make([]map[string]string, 0, len(extra)+2)
	if len(f.RuntimeVars) > 0 {
		out = append(out, f.RuntimeVars)
	}
	for _, m := range extra {
		if len(m) > 0 {
			out = append(out, m)
		}
	}
	if len(f.Vars) > 0 {
		out = append(out, f.Vars)
	}
	return out
}

// ApplyBuiltins 把 File 上预注入的运行时内置变量（如 release、git.*）补进 b（不覆盖已有键）。
func (f *File) ApplyBuiltins(b map[string]string) {
	if f == nil || b == nil {
		return
	}
	for k, v := range f.RuntimeBuiltins {
		if _, ok := b[k]; !ok {
			b[k] = v
		}
	}
}

// WithRuntimeBuiltins 返回浅拷贝，附带运行时内置变量（不改动缓存的 *File）。
func (f *File) WithRuntimeBuiltins(extra map[string]string) *File {
	if f == nil || len(extra) == 0 {
		return f
	}
	cp := *f
	merged := make(map[string]string, len(f.RuntimeBuiltins)+len(extra))
	for k, v := range f.RuntimeBuiltins {
		merged[k] = v
	}
	for k, v := range extra {
		merged[k] = v
	}
	cp.RuntimeBuiltins = merged
	return &cp
}

// ParseVarFlags 解析按行拼接的 --var k=v 参数。
func ParseVarFlags(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	out := map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("--var 要写成 变量名=值（当前 %q）", line)
		}
		if !reVar.MatchString(k) {
			return nil, fmt.Errorf("--var 变量名无效：%q", k)
		}
		if slices.Contains(BuiltinNames, k) {
			return nil, fmt.Errorf("--var 不能覆盖内置变量 %q", k)
		}
		out[k] = v
	}
	return out, nil
}

// EnvRuntimeVars 从环境变量列表（如 os.Environ()）提取 FERRY_VAR_<NAME>=VALUE。
func EnvRuntimeVars(environ []string) map[string]string {
	var out map[string]string
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, "FERRY_VAR_") {
			continue
		}
		name := strings.TrimPrefix(k, "FERRY_VAR_")
		if name == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = v
	}
	return out
}

// WithRuntimeVars 返回浅拷贝并合并环境变量 FERRY_VAR_* 与命令行 --var（cliVars 优先于 envVars）。
// envVars 的键按不区分大小写匹配配置中已有的 vars 键名（含忽略下划线与驼峰差异的精确小写回退）。
func (f *File) WithRuntimeVars(envVars, cliVars map[string]string) (*File, error) {
	if f == nil || (len(envVars) == 0 && len(cliVars) == 0) {
		return f, nil
	}
	knownLower := map[string]string{}
	knownCompact := map[string]string{}
	record := func(m map[string]string) {
		for k := range m {
			lk := strings.ToLower(k)
			if _, ok := knownLower[lk]; !ok {
				knownLower[lk] = k
			}
			ck := strings.ReplaceAll(lk, "_", "")
			if _, ok := knownCompact[ck]; !ok {
				knownCompact[ck] = k
			}
		}
	}
	record(f.Vars)
	for _, t := range f.Targets {
		if t != nil {
			record(t.Vars)
		}
	}
	for _, a := range f.Apps {
		if a != nil {
			record(a.Vars)
		}
	}

	merged := make(map[string]string, len(f.RuntimeVars)+len(envVars)+len(cliVars))
	for k, v := range f.RuntimeVars {
		merged[k] = v
	}
	for rawKey, v := range envVars {
		lk := strings.ToLower(rawKey)
		targetKey := lk
		if exact, ok := knownLower[lk]; ok {
			targetKey = exact
		} else if compact, ok := knownCompact[strings.ReplaceAll(lk, "_", "")]; ok {
			targetKey = compact
		}
		if !reVar.MatchString(targetKey) || slices.Contains(BuiltinNames, targetKey) {
			continue
		}
		merged[targetKey] = v
	}
	for k, v := range cliVars {
		if !reVar.MatchString(k) {
			return nil, fmt.Errorf("--var 变量名无效：%q", k)
		}
		if slices.Contains(BuiltinNames, k) {
			return nil, fmt.Errorf("--var 不能覆盖内置变量 %q", k)
		}
		merged[k] = v
	}
	if len(merged) == 0 {
		return f, nil
	}
	cp := *f
	cp.RuntimeVars = merged
	return &cp, nil
}
