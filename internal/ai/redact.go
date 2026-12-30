package ai

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// 发给模型服务商、写进改动记录和服务器日志之前，遮住常见的密码、密钥。
// 只是尽力而为：认不出来的格式照样会发出去（设置里有提醒）。界面上给用户自己看的输出不遮。

const mask = "******"

var (
	rePEM = regexp.MustCompile(`-----BEGIN ([A-Z ]*)PRIVATE KEY(?: BLOCK)?-----[\s\S]*?-----END ([A-Z ]*)PRIVATE KEY(?: BLOCK)?-----`)
	// key = value、key: value、"key": "value"（名字里带 password、passphrase、secret、token、apikey、*_key……）
	reKV = regexp.MustCompile(`(?i)([\w.-]*(?:password|passwd|pwd|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|secret[_-]?key|signing[_-]?key|encryption[_-]?key|master[_-]?key|client[_-]?key|credential|requirepass|masterauth)[\w.-]*["']?[ \t]*[:=][ \t]*)("(?:[^"\\\r\n]|\\.)*"|'(?:[^'\\\r\n]|\\.)*'|[^\s"',;}]+)`)
	// 配置文件里「名字 值」一行（如 redis 的 requirepass xxx）
	reLineKV = regexp.MustCompile(`(?im)^(\s*[\w.-]*(?:password|passwd|passphrase|secret|token|requirepass|masterauth)[\w.-]*[ \t]+)(\S+)[ \t]*$`)
	reURL    = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^\s:/@]+):([^\s@/]+)@`)
	reBearer = regexp.MustCompile(`(?i)(authorization:\s*(?:bearer|basic)\s+)(\S+)`)
	reSK     = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{4})[A-Za-z0-9_-]{12,}`)
	reAWSKey = regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`)
	reGHTok  = regexp.MustCompile(`\b(gh[pousr]_|github_pat_)[A-Za-z0-9_]{16,}\b`)
	reGoogle = regexp.MustCompile(`\b(AIza)[0-9A-Za-z_-]{30,}\b`)
	reSlack  = regexp.MustCompile(`\b(xox[baprs]-)[A-Za-z0-9-]{10,}\b`)
	reJWT    = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	// 命令行里的密码：mysql -p密码 / -p'密码' / -p"密码"、--password=xxx、redis-cli -a xxx / --pass xxx
	reMySQLP = regexp.MustCompile(`(\b(?:mysql|mysqldump|mysqladmin|mariadb|mariadb-dump)\b[^\n|;&]*?\s-p)('[^'\r\n]*'|"[^"\r\n]*"|[^\s'"]+)`)
	rePassEq = regexp.MustCompile(`(?i)(--(?:password|pass|passwd|token|secret)[= ])('[^'\r\n]*'|"[^"\r\n]*"|\S+)`)
	reRedisA = regexp.MustCompile(`(\bredis-cli\b[^\n|;&]*?\s(?:-a|--pass)\s+)('[^'\r\n]*'|"[^"\r\n]*"|\S+)`)
)

// 这些值不是密码（布尔、空值、占位符），不用遮
var notSecret = map[string]bool{"yes": true, "no": true, "true": true, "false": true, "on": true, "off": true, "none": true,
	"null": true, "nil": true, "required": true, "optional": true, "": true, "******": true, "<hidden>": true, "xxx": true}

// Redact 遮住文本里常见的密码、密钥、令牌。
func Redact(s string) string {
	if s == "" {
		return s
	}
	// 用户填的密码的代号 {{secret:名字}} 不是密码，模型要靠它用：用本次调用随机哨兵占位，遮完再换回来，杜绝 NUL 字节短路绕过。
	toks := reSecretToken.FindAllString(s, -1)
	if len(toks) > 0 {
		var rb [8]byte
		_, _ = rand.Read(rb[:])
		sentinel := "\x00FERRY_SECRET_TOK_" + hex.EncodeToString(rb[:]) + "_"
		i := 0
		s = reSecretToken.ReplaceAllStringFunc(s, func(string) string { i++; return fmt.Sprintf("%s%d\x00", sentinel, i-1) })
		out := redact(s, sentinel)
		for j, t := range toks {
			out = strings.Replace(out, fmt.Sprintf("%s%d\x00", sentinel, j), t, 1)
		}
		return out
	}
	return redact(s, "")
}

func hasPlaceholder(val, sentinel string) bool {
	return sentinel != "" && strings.Contains(val, sentinel)
}

func maskPreservingToken(re *regexp.Regexp, s, sentinel string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		sub := re.FindStringSubmatch(m)
		if len(sub) < 3 || hasPlaceholder(sub[2], sentinel) {
			return m
		}
		v := sub[2]
		quote := ""
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			quote, v = v[:1], v[1:len(v)-1]
		}
		if notSecret[strings.ToLower(v)] || strings.HasPrefix(v, "$") {
			return m
		}
		return sub[1] + quote + mask + quote
	})
}

func redact(s, sentinel string) string {
	s = rePEM.ReplaceAllString(s, "-----BEGIN ${1}PRIVATE KEY-----（已隐藏）-----END ${2}PRIVATE KEY-----")
	s = reKV.ReplaceAllStringFunc(s, func(m string) string {
		sub := reKV.FindStringSubmatch(m)
		value := sub[2]
		quote := ""
		if strings.HasPrefix(value, "\"") || strings.HasPrefix(value, "'") {
			quote, value = value[:1], value[1:len(value)-1]
		}
		if notSecret[strings.ToLower(value)] || strings.HasPrefix(value, "$") || hasPlaceholder(value, sentinel) {
			return m
		}
		return sub[1] + quote + mask + quote
	})
	s = reLineKV.ReplaceAllStringFunc(s, func(m string) string {
		sub := reLineKV.FindStringSubmatch(m)
		if notSecret[strings.ToLower(sub[2])] || hasPlaceholder(sub[2], sentinel) {
			return m
		}
		return sub[1] + mask
	})
	s = reURL.ReplaceAllStringFunc(s, func(m string) string {
		sub := reURL.FindStringSubmatch(m)
		if len(sub) < 3 || hasPlaceholder(sub[2], sentinel) {
			return m
		}
		return sub[1] + ":" + mask + "@"
	})
	s = maskPreservingToken(reBearer, s, sentinel)
	s = reSK.ReplaceAllString(s, "${1}"+mask)
	s = reAWSKey.ReplaceAllString(s, "${1}"+mask)
	s = reGHTok.ReplaceAllString(s, "${1}"+mask)
	s = reGoogle.ReplaceAllString(s, "${1}"+mask)
	s = reSlack.ReplaceAllString(s, "${1}"+mask)
	s = reJWT.ReplaceAllString(s, "（令牌已隐藏）")
	s = maskPreservingToken(reMySQLP, s, sentinel)
	s = maskPreservingToken(rePassEq, s, sentinel)
	s = maskPreservingToken(reRedisA, s, sentinel)
	return s
}
