package ai

import (
	"net"
	"net/url"
	"path"
	"strings"
)

// 网络访问：只读查看只放行访问本机和内网（内网 IP、localhost、不带点的主机名）；
// 访问其他地址的命令要用户确认，而且每次都要确认（不能「同类不再询问」）。

// ExternalHost 命令要访问的第一个「本机、内网以外」的地址；没有时返回空。
func ExternalHost(cmd string) string {
	for _, seg := range splitCommands(strings.TrimSpace(cmd)) {
		w, _ := stripPrefix(words(strings.TrimSpace(seg)))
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

// curl 这些选项后面跟的是值，不是地址
var curlValueFlags = map[string]bool{"-H": true, "--header": true, "-A": true, "--user-agent": true, "-u": true, "--user": true,
	"-m": true, "--max-time": true, "--connect-timeout": true, "-w": true, "--write-out": true, "-b": true, "--cookie": true,
	"-e": true, "--referer": true, "-r": true, "--range": true, "--retry": true, "--retry-delay": true, "-y": true, "-Y": true,
	"--limit-rate": true, "--cacert": true, "--cert": true, "--key": true, "-E": true, "--interface": true, "-o": true, "--output": true,
	"--max-filesize": true, "-z": true, "--time-cond": true}

// netTargets 命令要连接的主机（不认识的命令返回空）。
func netTargets(name string, args []string) []string {
	var hosts []string
	appendResolveHosts := func(val string) {
		// --resolve host:port:addr[,addr...] / --connect-to host1:port1:host2:port2
		for _, part := range strings.Split(val, ",") {
			segs := strings.Split(strings.TrimSpace(part), ":")
			for _, seg := range segs {
				seg = strings.TrimSpace(strings.Trim(seg, "[]"))
				if seg == "" || isNumber(seg) {
					continue
				}
				hosts = append(hosts, seg)
			}
		}
	}
	switch name {
	case "curl", "wget":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if curlValueFlags[a] {
				i++
				continue
			}
			// 改连接目标的选项（独立参数、--flag=value、-xvalue 粘连写法）
			switch {
			case a == "-x" || a == "--proxy" || a == "--preproxy" || a == "--url" || a == "--doh-url":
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
			case strings.HasPrefix(a, "--proxy=") || strings.HasPrefix(a, "--preproxy=") || strings.HasPrefix(a, "--url=") || strings.HasPrefix(a, "--doh-url="):
				if _, v, ok := strings.Cut(a, "="); ok && v != "" {
					hosts = append(hosts, v)
				}
				continue
			case strings.HasPrefix(a, "--resolve=") || strings.HasPrefix(a, "--connect-to="):
				if _, v, ok := strings.Cut(a, "="); ok && v != "" {
					appendResolveHosts(v)
				}
				continue
			case strings.HasPrefix(a, "-x") && len(a) > 2:
				hosts = append(hosts, a[2:])
				continue
			}
			if !strings.HasPrefix(a, "-") {
				hosts = append(hosts, a)
			}
		}
	case "ping", "ping6", "nc", "ncat", "telnet", "traceroute", "tracepath", "nslookup", "dig", "host", "ssh", "scp", "sftp", "rsync":
		for _, a := range args {
			if strings.HasPrefix(a, "-") || isNumber(a) {
				continue
			}
			// dig @8.8.8.8 example.com：@ 后是 DNS 服务器地址
			if name == "dig" && strings.HasPrefix(a, "@") && len(a) > 1 {
				hosts = append(hosts, a[1:])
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

// isNumericHost 识别十进制整数 IP（如 3627734785）或十六进制 IP（如 0x08080808），防止绕过内网短主机名判断。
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
// 链路本地地址（含 169.254.169.254 云元数据服务）以及十进制/十六进制数字 IP 一律不自动放行。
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
			return false // file://、ftp:// 等一律确认
		}
		h = u.Hostname()
	} else {
		// host:port/path、[ipv6]:port、user@host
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
	if ip := net.ParseIP(h); ip != nil {
		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return false
		}
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified()
	}
	if isNumericHost(h) {
		return false
	}
	return !strings.Contains(h, ".")
}
