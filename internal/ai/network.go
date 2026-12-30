package ai

import (
	"net"
	"net/netip"
	"net/url"
	"path"
	"strings"
)

// 网络访问：只读查看只放行访问本机和内网（内网 IP、localhost、不带点的主机名）；
// 访问其他地址的命令要用户确认，而且每次都要确认（不能「同类不再询问」）。

// ExternalHost 命令要访问的第一个「本机、内网以外」的地址；没有时返回空。
func ExternalHost(cmd string) string {
	return externalHostDepth(strings.TrimSpace(cmd), 0)
}

func externalHostDepth(cmd string, depth int) string {
	if cmd == "" || depth > 6 {
		return ""
	}
	subs, _ := extractCommandSubstitutions(cmd)
	for _, sub := range subs {
		if h := externalHostDepth(strings.TrimSpace(sub), depth+1); h != "" {
			return h
		}
	}
	for _, seg := range splitCommands(cmd) {
		raw := words(strings.TrimSpace(seg))
		if len(raw) == 0 {
			continue
		}
		for _, h := range envProxyTargets(raw) {
			if !localHost(h) {
				return h
			}
		}
		w, _, _ := stripCommandLead(raw)
		if len(w) == 0 {
			continue
		}
		for _, h := range netTargets(path.Base(w[0]), w[1:]) {
			if !localHost(h) {
				return h
			}
		}
	}
	return ""
}

// proxyEnvVars 会引导 curl/wget/git 等工具把流量转发到外部代理的环境变量名（大小写不敏感）。
var proxyEnvVars = map[string]bool{
	"http_proxy":  true,
	"https_proxy": true,
	"all_proxy":   true,
	"ftp_proxy":   true,
	"socks_proxy": true,
}

// envProxyTargets 从命令行环境变量赋值（如 http_proxy=... curl、env HTTP_PROXY=... curl、export ALL_PROXY=...）提取代理地址。
func envProxyTargets(raw []string) []string {
	var hosts []string
	checkAssign := func(tok string) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok || v == "" {
			return
		}
		if proxyEnvVars[strings.ToLower(strings.TrimSpace(k))] {
			hosts = append(hosts, v)
		}
	}
	w := raw
	for len(w) > 0 {
		for len(w) > 0 && shellLead[w[0]] {
			w = w[1:]
		}
		if len(w) == 0 {
			break
		}
		base := path.Base(w[0])
		if base == "export" {
			for _, a := range w[1:] {
				if strings.HasPrefix(a, "-") {
					continue
				}
				checkAssign(a)
			}
			break
		}
		if base == "env" {
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if w[0] == "--" {
					w = w[1:]
					break
				}
				if val, ok := strings.CutPrefix(w[0], "--split-string="); ok {
					w = append(words(val), w[1:]...)
					break
				}
				if (w[0] == "-S" || w[0] == "--split-string") && len(w) > 1 {
					w = append(words(w[1]), w[2:]...)
					break
				}
				if len(w[0]) > 2 && w[0][0] == '-' && w[0][1] != '-' {
					if idx := strings.IndexByte(w[0][1:], 'S'); idx >= 0 {
						rest := w[0][2+idx:]
						if rest != "" {
							w = append(words(rest), w[1:]...)
						} else if len(w) > 1 {
							w = append(words(w[1]), w[2:]...)
						} else {
							w = w[1:]
						}
						break
					}
				}
				if (shortOptTakesNextArg(w[0], "uCa") || w[0] == "--unset" || w[0] == "--chdir" || w[0] == "--argv0") && len(w) > 1 {
					w = w[2:]
					continue
				}
				w = w[1:]
			}
			continue
		}
		if strings.Contains(w[0], "=") && !strings.HasPrefix(w[0], "-") && !strings.HasPrefix(w[0], "/") {
			checkAssign(w[0])
			w = w[1:]
			continue
		}
		next, _, _ := stripPrefixDetail(w)
		if len(next) == len(w) {
			break
		}
		w = next
	}
	return hosts
}

// curl 这些长/独立选项后面跟的是值，不是地址
var curlValueFlags = map[string]bool{
	"-H": true, "--header": true, "-A": true, "--user-agent": true, "-u": true, "--user": true,
	"-U": true, "--proxy-user": true, "-m": true, "--max-time": true, "--connect-timeout": true,
	"-w": true, "--write-out": true, "-b": true, "--cookie": true, "-c": true, "--cookie-jar": true,
	"-e": true, "--referer": true, "-r": true, "--range": true, "--retry": true, "--retry-delay": true,
	"-y": true, "--speed-time": true, "-Y": true, "--speed-limit": true, "--limit-rate": true,
	"--cacert": true, "--cert": true, "--key": true, "-E": true, "--interface": true,
	"-o": true, "--output": true, "-D": true, "--dump-header": true, "--max-filesize": true,
	"-z": true, "--time-cond": true, "--noproxy": true, "-X": true, "--request": true,
	"-d": true, "--data": true, "--data-binary": true, "--data-raw": true, "--data-urlencode": true,
	"--json": true, "-F": true, "--form": true, "-T": true, "--upload-file": true,
	"-K": true, "--config": true, "--trace": true, "--trace-ascii": true, "--stderr": true,
	"-Q": true, "--quote": true, "-t": true, "--telnet-option": true, "-C": true, "--continue-at": true,
}

// wget 这些长选项后面跟的是值，不是地址
var wgetValueFlags = map[string]bool{
	"--output-file": true, "--append-output": true, "--input-file": true, "--base": true,
	"--tries": true, "--output-document": true, "--timeout": true, "--dns-timeout": true,
	"--connect-timeout": true, "--read-timeout": true, "--wait": true, "--waitretry": true,
	"--limit-rate": true, "--quota": true, "--directory-prefix": true, "--user-agent": true,
	"--header": true, "--user": true, "--password": true, "--http-user": true, "--http-password": true,
	"--proxy-user": true, "--proxy-password": true, "--post-data": true, "--post-file": true,
	"--method": true, "--body-data": true, "--body-file": true, "--certificate": true,
	"--private-key": true, "--ca-certificate": true, "--ca-directory": true, "--load-cookies": true,
	"--save-cookies": true, "--referer": true, "--max-redirect": true, "--bind-address": true,
	"--no-proxy": true, "--level": true, "--accept": true, "--reject": true, "--domains": true,
	"--exclude-domains": true, "--include-directories": true, "--exclude-directories": true,
}

func parseWgetExecuteProxy(expr string) string {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return ""
	}
	var key, val string
	if k, v, ok := strings.Cut(expr, "="); ok {
		key, val = k, v
	} else {
		fields := strings.Fields(expr)
		if len(fields) < 2 {
			return ""
		}
		key, val = fields[0], strings.Join(fields[1:], " ")
	}
	key = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "-", "_")
	if !proxyEnvVars[key] {
		return ""
	}
	return strings.Trim(strings.TrimSpace(val), `"'`)
}

// extractRemoteHostSpec 从 scp/sftp/rsync 的远程目标参数（如 user@host:/path、[ipv6]:/path、host::mod）提取主机部分。
func extractRemoteHostSpec(arg string, requireColon bool) string {
	if strings.Contains(arg, "://") {
		return arg
	}
	if strings.HasPrefix(arg, "/") || strings.HasPrefix(arg, "./") || strings.HasPrefix(arg, "../") {
		return ""
	}
	// 处理 [ipv6]:path 或 user@[ipv6]:path
	if lb := strings.IndexByte(arg, '['); lb >= 0 {
		if rb := strings.IndexByte(arg[lb:], ']'); rb > 0 {
			after := lb + rb + 1
			if after < len(arg) && arg[after] == ':' {
				return arg[:after]
			}
		}
	}
	idx := strings.IndexByte(arg, ':')
	if idx < 0 {
		if requireColon {
			return ""
		}
		return arg
	}
	before := arg[:idx]
	// 排除本机含冒号的路径片段（冒号前已有 '/' 说明是本地路径而非 host:path）
	if strings.Contains(before, "/") {
		return ""
	}
	return before
}

var dnsRecordTokens = map[string]bool{
	"a": true, "aaaa": true, "cname": true, "mx": true, "ns": true, "ptr": true,
	"soa": true, "srv": true, "txt": true, "caa": true, "any": true, "axfr": true,
	"in": true, "ch": true, "hs": true,
}

// splitColonRespectBrackets 按冒号切分，但保留 [...] 内的 IPv6 冒号。
func splitColonRespectBrackets(s string) []string {
	var parts []string
	start := 0
	inBracket := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			inBracket = true
		case ']':
			inBracket = false
		case ':':
			if !inBracket {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// netTargets 命令要连接的主机（不认识的命令返回空）。
func netTargets(name string, args []string) []string {
	var hosts []string
	appendResolveHosts := func(val string) {
		// --resolve host:port:addr[,addr...] / --connect-to host1:port1:host2:port2
		segs := splitColonRespectBrackets(strings.TrimSpace(val))
		for idx, seg := range segs {
			if idx == 1 || idx == 3 {
				// port / port2 字段
				if seg == "" || isNumber(strings.TrimSpace(seg)) {
					continue
				}
			}
			for _, item := range strings.Split(seg, ",") {
				item = strings.TrimSpace(strings.Trim(item, "[]"))
				if item == "" {
					continue
				}
				hosts = append(hosts, item)
			}
		}
	}
	switch name {
	case "curl":
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				// 改连接目标/代理的选项（独立参数、--flag=value、合并短选项如 -sxhttp://... 或 -sx http://...）
				switch {
				case a == "-x" || a == "--proxy" || a == "--preproxy" || a == "--url" || a == "--doh-url" ||
					a == "--socks4" || a == "--socks4a" || a == "--socks5" || a == "--socks5-hostname":
					if i+1 < len(args) {
						hosts = append(hosts, args[i+1])
					}
					i++
					continue
				case a == "--resolve" || a == "--connect-to":
					if i+1 < len(args) {
						appendResolveHosts(args[i+1])
					}
					i++
					continue
				case strings.HasPrefix(a, "--proxy=") || strings.HasPrefix(a, "--preproxy=") ||
					strings.HasPrefix(a, "--url=") || strings.HasPrefix(a, "--doh-url=") ||
					strings.HasPrefix(a, "--socks4=") || strings.HasPrefix(a, "--socks4a=") ||
					strings.HasPrefix(a, "--socks5=") || strings.HasPrefix(a, "--socks5-hostname="):
					if _, v, ok := strings.Cut(a, "="); ok && v != "" {
						hosts = append(hosts, v)
					}
					continue
				case strings.HasPrefix(a, "--resolve=") || strings.HasPrefix(a, "--connect-to="):
					if _, v, ok := strings.Cut(a, "="); ok && v != "" {
						appendResolveHosts(v)
					}
					continue
				}
				if curlValueFlags[a] {
					i++
					continue
				}
				if strings.HasPrefix(a, "--") {
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					// 按 curl 短选项规则扫描合并短选项（如 -sxhttp://evil:8080、-sIx http://evil:8080、-sH "X: 1"）
					for k := 1; k < len(a); k++ {
						ch := a[k]
						if ch == 'x' {
							if k+1 < len(a) {
								hosts = append(hosts, a[k+1:])
							} else if i+1 < len(args) {
								hosts = append(hosts, args[i+1])
								i++
							}
							break
						}
						if strings.IndexByte("AbcCdDeEFHKmoQrtTuUwXyYz", ch) >= 0 {
							if k == len(a)-1 && i+1 < len(args) {
								i++
							}
							break
						}
					}
					continue
				}
			}
			hosts = append(hosts, a)
		}
	case "wget":
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if a == "-e" || a == "--execute" {
					if i+1 < len(args) {
						if p := parseWgetExecuteProxy(args[i+1]); p != "" {
							hosts = append(hosts, p)
						}
					}
					i++
					continue
				}
				if v, ok := strings.CutPrefix(a, "--execute="); ok {
					if p := parseWgetExecuteProxy(v); p != "" {
						hosts = append(hosts, p)
					}
					continue
				}
				if wgetValueFlags[a] {
					i++
					continue
				}
				if strings.HasPrefix(a, "--") {
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					for k := 1; k < len(a); k++ {
						ch := a[k]
						if ch == 'e' {
							var expr string
							if k+1 < len(a) {
								expr = a[k+1:]
							} else if i+1 < len(args) {
								expr = args[i+1]
								i++
							}
							if p := parseWgetExecuteProxy(expr); p != "" {
								hosts = append(hosts, p)
							}
							break
						}
						if strings.IndexByte("oaiBtOTwQPUlARDXI", ch) >= 0 {
							if k == len(a)-1 && i+1 < len(args) {
								i++
							}
							break
						}
					}
					continue
				}
			}
			hosts = append(hosts, a)
		}
	case "ping", "ping6":
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if strings.HasPrefix(a, "-") && a != "-" {
					if shortOptTakesNextArg(a, "FIMQSTWcilmpstw") {
						i++
					}
					continue
				}
			}
			hosts = append(hosts, a)
		}
	case "nc", "ncat", "telnet":
		var valShort string
		var valLong map[string]bool
		if name == "telnet" {
			valShort = "bceln"
		} else {
			valShort = "GIOPTVWXYcegiopqsxw"
			valLong = map[string]bool{
				"--proxy-type": true, "--proxy-auth": true, "--proxy-dns": true,
				"--source": true, "--source-port": true, "--wait": true, "--idle-timeout": true,
				"--delay": true, "--max-conns": true, "--exec": true, "--sh-exec": true, "--lua-exec": true,
				"--output": true, "--append-output": true, "--ssl-cert": true, "--ssl-key": true,
				"--ssl-trustfile": true, "--ssl-ciphers": true, "--ssl-servername": true, "--ssl-alpn": true,
			}
		}
		var pos []string
		listen := false
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if name != "telnet" {
					if a == "--proxy" {
						if i+1 < len(args) {
							hosts = append(hosts, args[i+1])
						}
						i++
						continue
					}
					if v, ok := strings.CutPrefix(a, "--proxy="); ok && v != "" {
						hosts = append(hosts, v)
						continue
					}
					if a == "-l" || a == "--listen" || isShortFlagWithChar(a, valShort, 'l') {
						listen = true
					}
				}
				if valLong[a] {
					i++
					continue
				}
				if strings.HasPrefix(a, "--") {
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					if name != "telnet" {
						handledProxy := false
						for k := 1; k < len(a); k++ {
							ch := a[k]
							if ch == 'x' {
								handledProxy = true
								if k+1 < len(a) {
									hosts = append(hosts, a[k+1:])
								} else if i+1 < len(args) {
									hosts = append(hosts, args[i+1])
									i++
								}
								break
							}
							if strings.IndexByte(valShort, ch) >= 0 {
								handledProxy = true
								if k == len(a)-1 && i+1 < len(args) {
									i++
								}
								break
							}
						}
						if handledProxy {
							continue
						}
					} else if shortOptTakesNextArg(a, valShort) {
						i++
					}
					continue
				}
			}
			pos = append(pos, a)
		}
		// nc/telnet 的第一个位置参数是主机（含十进制整数 IP 如 2852039166），后续位置参数是端口
		if len(pos) > 0 && !(listen && len(pos) == 1) {
			hosts = append(hosts, pos[0])
		}
	case "ssh":
		const sshValShort = "BbcDEeFIiJLlmOopQRSWw"
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					if !strings.HasPrefix(a, "--") {
						for k := 1; k < len(a); k++ {
							ch := a[k]
							if ch == 'J' {
								if k+1 < len(a) {
									hosts = append(hosts, a[k+1:])
								} else if i+1 < len(args) {
									hosts = append(hosts, args[i+1])
									i++
								}
								break
							}
							if ch == 'o' {
								var opt string
								if k+1 < len(a) {
									opt = a[k+1:]
								} else if i+1 < len(args) {
									opt = args[i+1]
									i++
								}
								if k2, v2, ok := strings.Cut(opt, "="); ok && strings.EqualFold(strings.TrimSpace(k2), "ProxyJump") && strings.TrimSpace(v2) != "" {
									for _, jump := range strings.Split(v2, ",") {
										if j := strings.TrimSpace(jump); j != "" && !strings.EqualFold(j, "none") {
											hosts = append(hosts, j)
										}
									}
								}
								break
							}
							if strings.IndexByte(sshValShort, ch) >= 0 {
								if k == len(a)-1 && i+1 < len(args) {
									i++
								}
								break
							}
						}
					}
					continue
				}
			}
			// ssh 第一个位置参数即目标主机（之后是远端命令）
			hosts = append(hosts, a)
			break
		}
	case "scp", "sftp":
		valShort := "cFijlLoPS"
		if name == "sftp" {
			valShort = "BbcDFiJloPRS"
		}
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					if !strings.HasPrefix(a, "--") {
						for k := 1; k < len(a); k++ {
							ch := a[k]
							if ch == 'J' {
								if k+1 < len(a) {
									hosts = append(hosts, a[k+1:])
								} else if i+1 < len(args) {
									hosts = append(hosts, args[i+1])
									i++
								}
								break
							}
							if strings.IndexByte(valShort, ch) >= 0 {
								if k == len(a)-1 && i+1 < len(args) {
									i++
								}
								break
							}
						}
					}
					continue
				}
			}
			if h := extractRemoteHostSpec(a, name == "scp"); h != "" {
				hosts = append(hosts, h)
				if name == "sftp" {
					break
				}
			}
		}
	case "rsync":
		rsyncValLong := map[string]bool{
			"--rsh": true, "--port": true, "--timeout": true, "--bwlimit": true,
			"--exclude": true, "--include": true, "--exclude-from": true, "--include-from": true,
			"--files-from": true, "--filter": true, "--chmod": true, "--chown": true,
			"--log-file": true, "--password-file": true, "--temp-dir": true, "--compare-dest": true,
			"--copy-dest": true, "--link-dest": true, "--address": true, "--sockopts": true,
			"--out-format": true, "--backup-dir": true, "--suffix": true,
		}
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if rsyncValLong[a] {
					i++
					continue
				}
				if strings.HasPrefix(a, "--") {
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					if shortOptTakesNextArg(a, "eT") {
						i++
					}
					continue
				}
			}
			if h := extractRemoteHostSpec(a, true); h != "" {
				hosts = append(hosts, h)
			}
		}
	case "traceroute", "tracepath":
		valShort := "fgilmNpqsSttwz"
		if name == "tracepath" {
			valShort = "lmps"
		}
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if strings.HasPrefix(a, "-") && a != "-" {
					if shortOptTakesNextArg(a, valShort) {
						i++
					}
					continue
				}
			}
			hosts = append(hosts, a)
			break
		}
	case "dig":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if strings.HasPrefix(a, "+") {
				continue
			}
			if strings.HasPrefix(a, "-") {
				if shortOptTakesNextArg(a, "bcfkpqty") {
					i++
				}
				continue
			}
			if strings.HasPrefix(a, "@") && len(a) > 1 {
				hosts = append(hosts, a[1:])
				continue
			}
			if dnsRecordTokens[strings.ToLower(a)] {
				continue
			}
			hosts = append(hosts, a)
		}
	case "nslookup":
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			hosts = append(hosts, a)
		}
	case "host":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if strings.HasPrefix(a, "-") {
				if shortOptTakesNextArg(a, "cRtWm") {
					i++
				}
				continue
			}
			hosts = append(hosts, a)
		}
	case "openssl":
		for i, a := range args {
			if (a == "-connect" || a == "-proxy") && i+1 < len(args) {
				hosts = append(hosts, args[i+1])
			}
		}
	case "getent":
		if len(args) > 1 && strings.HasPrefix(args[0], "ahosts") || len(args) > 1 && (args[0] == "hosts" || args[0] == "networks") {
			hosts = append(hosts, args[1:]...)
		}
	}
	return hosts
}

// isNumber 判断是不是普通数值参数（整数或带一个小数点的浮点数，绝不把 IPv4 地址当数字跳过）。
func isNumber(s string) bool {
	if s == "" || net.ParseIP(s) != nil {
		return false
	}
	if strings.HasPrefix(s, "-") {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	dots := 0
	digits := 0
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '.':
			dots++
			if dots > 1 {
				return false
			}
		default:
			return false
		}
	}
	return digits > 0
}

// isNumericHost 识别十进制整数 IP（如 2852039166 / 3627734785）、八进制整数 IP（如 025177524776）或十六进制 IP（如 0x08080808 / 0xa9fea9fe），
// 防止绕过内网短主机名判断。
func isNumericHost(h string) bool {
	if h == "" {
		return false
	}
	if strings.HasPrefix(h, "0x") && len(h) > 2 {
		for _, c := range h[2:] {
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	for _, c := range h {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// localHost 地址是不是本机或内网：localhost、内网 / 回环 IP、不带点的内网服务名。
// 链路本地地址（含 169.254.169.254 / ::ffff:169.254.169.254 / fe80::1%eth0）以及十进制/八进制/十六进制数字 IP 一律不自动放行。
func localHost(target string) bool {
	h := strings.TrimSpace(target)
	if h == "" {
		return true
	}
	if strings.Contains(h, "://") {
		u, err := url.Parse(h)
		if err != nil {
			return false
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return false // file://、ftp://、socks5:// 等一律确认
		}
		h = u.Hostname()
	} else {
		// host:port/path、[ipv6]:port、[ipv6%zone]:port、user@host
		if i := strings.LastIndex(h, "@"); i >= 0 {
			h = h[i+1:]
		}
		if i := strings.IndexAny(h, "/?#"); i >= 0 {
			h = h[:i]
		}
		if hh, _, err := net.SplitHostPort(h); err == nil {
			h = hh
		} else if strings.Count(h, ":") == 1 {
			h = h[:strings.Index(h, ":")]
		}
		h = strings.Trim(h, "[]")
	}
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap().WithZone("")
		if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
			return false
		}
		return addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified()
	}
	if isNumericHost(h) {
		return false
	}
	// 含冒号但未能解析为合法 IP 的目标（如非法/混淆 IPv6）一律保守视为外部地址
	if strings.Contains(h, ":") {
		return false
	}
	return !strings.Contains(h, ".")
}
