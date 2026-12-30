// Package logmask 为构建、摘流及其错误报告提供一致的输出过滤。
// 只处理展示副本，绝不修改执行参数。
package logmask

import (
	"encoding/base64"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

const hidden = "******"
const field = `(?:password|passwd|passphrase|pwd|secret|token|api[-_]?key|access[-_]?key|private[-_]?key|credential|requirepass|masterauth|client[-_]?key|signing[-_]?key|webhook|cookie)`

var (
	sensitive    = regexp.MustCompile(`(?i)` + field + `|(?:^|_)PASS$`)
	pair         = regexp.MustCompile(`(?i)([\w.-]*(?:` + field + `|--pass)[\w.-]*["']?[ \t]*(?:[:=][ \t]*|[ \t]+))("(?:[^"\\\r\n]|\\.)*"|'(?:[^'\\\r\n]|\\.)*'|[^\s"';,}&|]+)`)
	auth         = regexp.MustCompile(`(?i)(\b(?:authorization\s*[:=]\s*(?:(?:bearer|basic)\s+)?|bearer\s+|basic\s+))([^\s"';,]+)`)
	userinfo     = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://[^\s:/@]*:)([^@\s/]+)@`)
	privateBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z ]*PRIVATE KEY(?: BLOCK)?-----|$)`)
	pemBoundary  = regexp.MustCompile(`^-----(?:BEGIN|END) [A-Z0-9 ]+-----$`)
)

type Mask struct {
	known   *strings.Replacer
	command string
}

type maskedError struct {
	error
	message string
}

func (e maskedError) Error() string { return e.message }
func (e maskedError) Unwrap() error { return e.error }
func (m *Mask) Error(err error) error {
	if err == nil {
		return nil
	}
	if s := m.Text(err.Error()); s != err.Error() {
		return maskedError{err, s}
	}
	return err
}

var trivialMaskValues = map[string]bool{
	"0": true, "1": true, "true": true, "false": true,
	"yes": true, "no": true, "on": true, "off": true,
	"none": true, "null": true, "nil": true, hidden: true,
}

// New 捕获已知字段的真实值，防止脚本只回显值、去掉字段名后绕开过滤。
func New(cmd string, env []string, layers ...map[string]string) *Mask {
	set := map[string]bool{}
	add := func(v string) {
		v = strings.Trim(v, "\"'")
		if v == "" || v == hidden {
			return
		}
		for _, s := range strings.Split(v, "\n") {
			s = strings.TrimSuffix(s, "\r")
			trimmed := strings.TrimSpace(s)
			if len(trimmed) < 4 || trivialMaskValues[strings.ToLower(trimmed)] || pemBoundary.MatchString(trimmed) {
				continue
			}
			set[s] = true
			set[url.QueryEscape(s)] = true
			set[url.PathEscape(s)] = true
			set[base64.StdEncoding.EncodeToString([]byte(s))] = true
			set[base64.RawStdEncoding.EncodeToString([]byte(s))] = true
		}
	}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && sensitive.MatchString(k) {
			add(v)
		}
	}
	for _, layer := range layers {
		for k, v := range layer {
			if sensitive.MatchString(k) {
				add(v)
			}
		}
	}
	for _, re := range []*regexp.Regexp{pair, auth, userinfo} {
		for _, m := range re.FindAllStringSubmatch(cmd, -1) {
			add(m[2])
		}
	}
	values := make([]string, 0, len(set))
	for v := range set {
		values = append(values, v)
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	replacements := make([]string, 0, len(values)*2)
	for _, v := range values {
		replacements = append(replacements, v, hidden)
	}
	return &Mask{known: strings.NewReplacer(replacements...), command: cmd}
}

func (m *Mask) Text(s string) string {
	if s == "" {
		return s
	}
	if m.command != "" {
		s = strings.ReplaceAll(s, m.command, "[命令已隐藏]")
	}
	s = privateBlock.ReplaceAllString(s, hidden)
	s = m.known.Replace(s)
	s = auth.ReplaceAllString(s, "${1}"+hidden)
	s = userinfo.ReplaceAllString(s, "${1}"+hidden+"@")
	return pair.ReplaceAllString(s, "${1}"+hidden)
}

// Lines 处理分多行输出的私钥，按输出流单独持有状态。
func (m *Mask) Lines() func(string) string {
	inKey := false
	return func(line string) string {
		if strings.Contains(line, "-----BEGIN ") && strings.Contains(line, "PRIVATE KEY") {
			inKey = true
		}
		if inKey {
			if strings.Contains(line, "-----END ") && strings.Contains(line, "PRIVATE KEY") {
				inKey = false
			}
			return hidden
		}
		return m.Text(line)
	}
}
