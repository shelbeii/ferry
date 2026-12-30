package ai

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
)

// 用户在输入框里填的密码、账号（安全输入）：值只放在本机 Ferry 进程的内存里（按对话分开），不写进对话记录、改动记录，
// 模型只拿到代号 {{secret:名字}}。执行时在本机换成真值：
//   - 命令里用环境变量 $FERRY_SECRET_<名字大写>：值经 SSH 标准输入传过去，不出现在命令行里（服务器的 ps、日志看不到）；
//     命令里写了代号的也换成这个环境变量
//   - 写文件的内容、装软件的参数里的代号直接换成真值（它们本来就不在命令行上）
//
// 交回模型的输出里出现这些值（或它们的 base64）时遮住。

// SecretField 要用户填的一项。
type SecretField struct {
	Name    string `json:"name"`              // 代号里的名字：小写字母开头，小写字母、数字、下划线
	Label   string `json:"label"`             // 给用户看的说明，如「MySQL root 新密码」
	Kind    string `json:"kind,omitempty"`    // password（默认，输入时不显示）| text（账号等，显示）
	Confirm bool   `json:"confirm,omitempty"` // 要输两遍（设新密码时）
}

// MaxSecretFields 一次最多让用户填几项。
const MaxSecretFields = 5

var (
	reSecretName  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	reSecretToken = regexp.MustCompile(`\{\{\s*secret:([a-z][a-z0-9_]{0,39})\s*\}\}`)
	reSecretEnv   = regexp.MustCompile(`FERRY_SECRET_([A-Z][A-Z0-9_]{0,39})\b`)
)

// ValidSecretName 名字能不能用作代号。
func ValidSecretName(name string) bool { return reSecretName.MatchString(name) }

// SecretToken 代号：{{secret:名字}}。
func SecretToken(name string) string { return "{{secret:" + name + "}}" }

// SecretEnv 命令里取值用的环境变量名：FERRY_SECRET_<名字大写>。
func SecretEnv(name string) string { return "FERRY_SECRET_" + strings.ToUpper(name) }

// CheckSecretFields 检查模型要用户填的项。
func CheckSecretFields(fs []SecretField) error {
	if len(fs) == 0 {
		return fmt.Errorf("fields 至少要有一项")
	}
	if len(fs) > MaxSecretFields {
		return fmt.Errorf("一次最多填 %d 项", MaxSecretFields)
	}
	seen := map[string]bool{}
	for _, f := range fs {
		if !ValidSecretName(f.Name) {
			return fmt.Errorf("名字 %q 不对：小写字母开头，只能有小写字母、数字、下划线，最长 40 个字符", f.Name)
		}
		if seen[f.Name] {
			return fmt.Errorf("名字 %q 重复了", f.Name)
		}
		seen[f.Name] = true
		if strings.TrimSpace(f.Label) == "" {
			return fmt.Errorf("%s 要写 label（给用户看的说明）", f.Name)
		}
		if f.Kind != "" && f.Kind != "password" && f.Kind != "text" {
			return fmt.Errorf("%s 的 kind 只能是 password 或 text", f.Name)
		}
	}
	return nil
}

var secretStore = struct {
	sync.Mutex
	m map[string]map[string]string // 对话 → 名字 → 值
}{m: map[string]map[string]string{}}

// SetSecret 记下对话里用户填的一项（只在内存里）。
func SetSecret(conv, name, value string) {
	secretStore.Lock()
	defer secretStore.Unlock()
	if secretStore.m[conv] == nil {
		secretStore.m[conv] = map[string]string{}
	}
	secretStore.m[conv][name] = value
}

// Secret 对话里用户填的一项。
func Secret(conv, name string) (string, bool) {
	secretStore.Lock()
	defer secretStore.Unlock()
	v, ok := secretStore.m[conv][name]
	return v, ok
}

// ForgetSecret 忘掉对话里用户填的一项（在「设置 → 凭据」里删掉记住的值时）。
func ForgetSecret(conv, name string) {
	secretStore.Lock()
	defer secretStore.Unlock()
	delete(secretStore.m[conv], name)
}

// ForgetSecrets 忘掉对话里用户填的（删除对话时）。
func ForgetSecrets(conv string) {
	secretStore.Lock()
	defer secretStore.Unlock()
	delete(secretStore.m, conv)
}

// SecretNames 文本里用到了哪些代号（{{secret:名字}} 和 FERRY_SECRET_名字），按出现顺序、不重复。
func SecretNames(s string) []string {
	var names []string
	seen := map[string]bool{}
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	for _, m := range reSecretToken.FindAllStringSubmatch(s, -1) {
		add(m[1])
	}
	for _, m := range reSecretEnv.FindAllStringSubmatch(s, -1) {
		add(strings.ToLower(m[1]))
	}
	return names
}

// UsesSecrets 文本里有没有用到代号。
func UsesSecrets(s string) bool { return len(SecretNames(s)) > 0 }

func missingSecret(name string) error {
	return fmt.Errorf("没有 %s 的值：用户没填过，或者 Ferry 重启过（没让记住的值只在内存里）。用 ask_secret 让用户重新填", SecretToken(name))
}

// FillSecrets 把文本里的代号 {{secret:名字}} 换成用户填的值（写文件、装软件参数用）。
func FillSecrets(conv, s string) (string, error) {
	var err error
	out := reSecretToken.ReplaceAllStringFunc(s, func(m string) string {
		name := reSecretToken.FindStringSubmatch(m)[1]
		v, ok := Secret(conv, name)
		if !ok {
			if err == nil {
				err = missingSecret(name)
			}
			return m
		}
		return v
	})
	return out, err
}

// CommandSecrets 命令里用到的代号：{{secret:名字}} 换成 ${FERRY_SECRET_名字}，返回改好的命令和要传过去的环境变量。
func CommandSecrets(conv, cmd string) (string, map[string]string, error) {
	names := SecretNames(cmd)
	if len(names) == 0 {
		return cmd, nil, nil
	}
	env := map[string]string{}
	for _, n := range names {
		v, ok := Secret(conv, n)
		if !ok {
			return "", nil, missingSecret(n)
		}
		env[SecretEnv(n)] = v
	}
	cmd = reSecretToken.ReplaceAllStringFunc(cmd, func(m string) string {
		return "${" + SecretEnv(reSecretToken.FindStringSubmatch(m)[1]) + "}"
	})
	return cmd, env, nil
}

// SecretEnvLine 经标准输入传给服务器的一行：base64 编码的 export 语句（服务器上 read 一行、解码后 eval）。
func SecretEnvLine(env map[string]string) []byte {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString("export " + k + "=" + ShellQuote(env[k]) + "\n")
	}
	return []byte(base64.StdEncoding.EncodeToString([]byte(b.String())) + "\n")
}

// minMaskLen 太短的值不遮（会把输出里不相干的地方也遮掉）。
const minMaskLen = 4

// MaskSecrets 遮住文本里对话中用户填过的值（原样的和 base64 的）。
func MaskSecrets(conv, s string) string {
	return maskSecretsWithOpts(conv, s, false)
}

// MaskSecretsJSON 额外遮住 JSON 字符串字面量转义形式（含 RFC 8259 \uXXXX、\/、\b、\f、\"、\\、\n 等、
// 截断的未闭合字符串、Clip 省略片段及引号奇偶错位文本），用于遮罩损坏/截断的工具调用 ParseError、模型正文或思考文本中的秘密片段。
func MaskSecretsJSON(conv, s string) string {
	if s == "" || conv == "" {
		return s
	}
	baseVals, allVals := secretMaskCandidates(conv, true)
	if len(baseVals) == 0 {
		return s
	}
	if strings.ContainsRune(s, '\\') {
		s = maskEscapedJSON(s, baseVals)
	}
	for _, v := range allVals {
		s = strings.ReplaceAll(s, v, mask)
	}
	return s
}

// secretMaskCandidates 一次性持锁收集某对话需要遮罩的候选值（按长度降序排列）。
func secretMaskCandidates(conv string, includeJSON bool) (baseVals, allVals []string) {
	if conv == "" {
		return nil, nil
	}
	secretStore.Lock()
	rawVals := make([]string, 0, len(secretStore.m[conv]))
	for _, v := range secretStore.m[conv] {
		if len(v) >= minMaskLen {
			rawVals = append(rawVals, v)
		}
	}
	secretStore.Unlock()
	if len(rawVals) == 0 {
		return nil, nil
	}
	seenBase := make(map[string]bool, len(rawVals)*5)
	addBase := func(cand string) {
		if len(cand) >= minMaskLen && !seenBase[cand] {
			seenBase[cand] = true
			baseVals = append(baseVals, cand)
		}
	}
	for _, v := range rawVals {
		addBase(v)
		addBase(base64.StdEncoding.EncodeToString([]byte(v)))
		addBase(base64.RawStdEncoding.EncodeToString([]byte(v)))
		addBase(base64.URLEncoding.EncodeToString([]byte(v)))
		addBase(base64.RawURLEncoding.EncodeToString([]byte(v)))
	}
	sort.Slice(baseVals, func(i, j int) bool { return len(baseVals[i]) > len(baseVals[j]) })
	if !includeJSON {
		return baseVals, baseVals
	}
	seenAll := make(map[string]bool, len(baseVals)+len(rawVals)*2)
	allVals = make([]string, 0, len(baseVals)+len(rawVals)*2)
	for _, c := range baseVals {
		seenAll[c] = true
		allVals = append(allVals, c)
	}
	addAll := func(cand string) {
		if len(cand) >= minMaskLen && !seenAll[cand] {
			seenAll[cand] = true
			allVals = append(allVals, cand)
		}
	}
	for _, v := range rawVals {
		// 默认关闭 HTML 转义（与大模型输出的普通 JSON 一致，避免含 &/< / > 的密码被转为 \u0026 而漏遮）；
		// 同时保留 json.Marshal 默认形式（含 \u0026）作为补充，覆盖 Go 序列化输出。
		addAll(encodeJSONStringInner(v))
		if jb, err := json.Marshal(v); err == nil && len(jb) >= 2 {
			addAll(string(jb[1 : len(jb)-1]))
		}
	}
	sort.Slice(allVals, func(i, j int) bool { return len(allVals[i]) > len(allVals[j]) })
	return baseVals, allVals
}

// maskEscapedJSON 无引号依赖地对 s 中的 RFC 8259 转义序列（含 \uXXXX、UTF-16 代理对、\/、\b、\f 及双重转义）
// 做带字节偏移映射的解码匹配，并仅把命中的原始转义区间替换为 mask，保留非敏感内容原样，
// 彻底免疫 Clip 截断与未配对引号造成的引号奇偶反转。
func maskEscapedJSON(s string, vals []string) string {
	type span struct{ start, end int }
	dec1, st1, en1 := unescapeJSONMapped(s)
	var spans []span
	for _, v := range vals {
		offset := 0
		for {
			idx := strings.Index(dec1[offset:], v)
			if idx < 0 {
				break
			}
			pos := offset + idx
			endPos := pos + len(v) - 1
			spans = append(spans, span{start: st1[pos], end: en1[endPos]})
			offset = pos + len(v)
		}
	}
	// 兼容 JSON 字符串嵌套 JSON 字符串被截断后的双重转义（如 \\u6d4b、\\\"）
	if strings.ContainsRune(dec1, '\\') {
		dec2, st2, en2 := unescapeJSONMapped(dec1)
		for _, v := range vals {
			offset := 0
			for {
				idx := strings.Index(dec2[offset:], v)
				if idx < 0 {
					break
				}
				pos := offset + idx
				endPos := pos + len(v) - 1
				spans = append(spans, span{start: st1[st2[pos]], end: en1[en2[endPos]-1]})
				offset = pos + len(v)
			}
		}
	}
	if len(spans) == 0 {
		return s
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})
	var out strings.Builder
	out.Grow(len(s))
	curStart, curEnd := spans[0].start, spans[0].end
	last := 0
	for _, sp := range spans[1:] {
		if sp.start <= curEnd {
			if sp.end > curEnd {
				curEnd = sp.end
			}
			continue
		}
		out.WriteString(s[last:curStart])
		out.WriteString(mask)
		last = curEnd
		curStart, curEnd = sp.start, sp.end
	}
	out.WriteString(s[last:curStart])
	out.WriteString(mask)
	out.WriteString(s[curEnd:])
	return out.String()
}

func encodeJSONStringInner(v string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return v
	}
	raw := strings.TrimSuffix(buf.String(), "\n")
	if len(raw) >= 2 {
		return raw[1 : len(raw)-1]
	}
	return raw
}

// unescapeJSONMapped 宽容解码文本中的标准 RFC 8259 转义序列（含 UTF-16 代理对），
// 并为每个解码字节记录其在原串中对应的 [start, end) 字节区间，O(N) 单遍完成。
func unescapeJSONMapped(s string) (string, []int, []int) {
	n := len(s)
	buf := make([]byte, 0, n)
	starts := make([]int, 0, n)
	ends := make([]int, 0, n)
	appendByte := func(b byte, st, en int) {
		buf = append(buf, b)
		starts = append(starts, st)
		ends = append(ends, en)
	}
	var rbuf [utf8.UTFMax]byte
	for i := 0; i < n; {
		if s[i] != '\\' || i+1 >= n {
			appendByte(s[i], i, i+1)
			i++
			continue
		}
		switch s[i+1] {
		case '"', '\\', '/':
			appendByte(s[i+1], i, i+2)
			i += 2
		case 'b':
			appendByte('\b', i, i+2)
			i += 2
		case 'f':
			appendByte('\f', i, i+2)
			i += 2
		case 'n':
			appendByte('\n', i, i+2)
			i += 2
		case 'r':
			appendByte('\r', i, i+2)
			i += 2
		case 't':
			appendByte('\t', i, i+2)
			i += 2
		case 'u':
			if i+6 <= n {
				if u1, err := strconv.ParseUint(s[i+2:i+6], 16, 16); err == nil {
					r1 := rune(u1)
					if utf16.IsSurrogate(r1) && i+12 <= n && s[i+6] == '\\' && s[i+7] == 'u' {
						if u2, err2 := strconv.ParseUint(s[i+8:i+12], 16, 16); err2 == nil {
							r := utf16.DecodeRune(r1, rune(u2))
							if r != utf8.RuneError {
								k := utf8.EncodeRune(rbuf[:], r)
								for j := 0; j < k; j++ {
									appendByte(rbuf[j], i, i+12)
								}
								i += 12
								continue
							}
						}
					}
					if utf8.ValidRune(r1) {
						k := utf8.EncodeRune(rbuf[:], r1)
						for j := 0; j < k; j++ {
							appendByte(rbuf[j], i, i+6)
						}
						i += 6
						continue
					}
				}
			}
			appendByte(s[i], i, i+1)
			i++
		default:
			appendByte(s[i], i, i+1)
			i++
		}
	}
	return string(buf), starts, ends
}

func maskSecretsWithOpts(conv, s string, includeJSON bool) string {
	if s == "" || conv == "" {
		return s
	}
	_, vals := secretMaskCandidates(conv, includeJSON)
	if len(vals) == 0 {
		return s
	}
	for _, v := range vals {
		s = strings.ReplaceAll(s, v, mask)
	}
	return s
}
