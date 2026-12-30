package ai

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// 改动服务器的命令（第二步）：用户逐条确认后才执行。这里判断一条命令属于哪「类」改动（「本次对话同类不再询问」按它记），
// 以及它危不危险（危险的不管怎么设置都要确认，并标红）。

// shortOptTakesNextArg 按 POSIX getopt 规则判断短选项（含合并短选项如 -nu / -uroot）是否消耗下一个独立词作为参数：
// 仅当第一个带参短选项落在 token 末尾（如 -u / -nu）时返回 true；若后接内联值（如 -uroot）则返回 false。
func shortOptTakesNextArg(flag, argOpts string) bool {
	if len(flag) < 2 || flag[0] != '-' || flag[1] == '-' {
		return false
	}
	for i := 1; i < len(flag); i++ {
		if strings.IndexByte(argOpts, flag[i]) >= 0 {
			return i == len(flag)-1
		}
	}
	return false
}

// stripPrefix 去掉 sudo、timeout、env、nice、nohup、command、exec 等前缀（支持绝对路径如 /usr/bin/sudo）与环境变量赋值，
// 返回真正的命令与参数，以及是否用了 sudo。
func stripPrefix(w []string) ([]string, bool) {
	rest, sudo, _ := stripPrefixDetail(w)
	return rest, sudo
}

func isShortFlagWithChar(flag, argOpts string, target byte) bool {
	if len(flag) < 2 || flag[0] != '-' || flag[1] == '-' {
		return false
	}
	for i := 1; i < len(flag); i++ {
		if flag[i] == target {
			return true
		}
		if strings.IndexByte(argOpts, flag[i]) >= 0 {
			return false // 后续字符是前一个带参短选项的内联值，不再是独立开关
		}
	}
	return false
}

func stripPrefixDetail(w []string) ([]string, bool, bool) {
	sudo := false
	sudoShell := false
	for len(w) > 0 {
		base := path.Base(w[0])
		switch {
		case base == "sudo":
			sudo = true
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if w[0] == "--" {
					w = w[1:]
					break
				}
				if w[0] == "-s" || w[0] == "-i" || w[0] == "--shell" || w[0] == "--login" ||
					isShortFlagWithChar(w[0], "ughprtCUDTR", 's') || isShortFlagWithChar(w[0], "ughprtCUDTR", 'i') {
					sudoShell = true
				}
				needsArg := shortOptTakesNextArg(w[0], "ughprtCUDTR") ||
					w[0] == "--user" || w[0] == "--group" || w[0] == "--host" || w[0] == "--prompt" ||
					w[0] == "--role" || w[0] == "--type" || w[0] == "--close-from" || w[0] == "--other-user" ||
					w[0] == "--chdir" || w[0] == "--chroot" || w[0] == "--command-timeout"
				if needsArg && len(w) > 1 {
					w = w[1:]
				}
				w = w[1:]
			}
			continue
		case base == "timeout":
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if w[0] == "--" {
					w = w[1:]
					break
				}
				if (shortOptTakesNextArg(w[0], "ks") || w[0] == "--kill-after" || w[0] == "--signal") && len(w) > 1 {
					w = w[1:]
				}
				w = w[1:]
			}
			if len(w) > 0 {
				w = w[1:] // duration
			}
			continue
		case base == "env":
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
					w = w[1:]
				}
				w = w[1:]
			}
			continue
		case base == "nice":
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if w[0] == "--" {
					w = w[1:]
					break
				}
				if (shortOptTakesNextArg(w[0], "n") || w[0] == "--adjustment") && len(w) > 1 {
					w = w[1:]
				}
				w = w[1:]
			}
			continue
		case base == "ionice" || base == "stdbuf":
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if w[0] == "--" {
					w = w[1:]
					break
				}
				needsArg := shortOptTakesNextArg(w[0], "cnpioe") ||
					w[0] == "--class" || w[0] == "--classdata" || w[0] == "--pid" || w[0] == "--pgid" || w[0] == "--uid" ||
					w[0] == "--input" || w[0] == "--output" || w[0] == "--error"
				if needsArg && len(w) > 1 {
					w = w[1:]
				}
				w = w[1:]
			}
			continue
		case base == "exec":
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if w[0] == "--" {
					w = w[1:]
					break
				}
				if shortOptTakesNextArg(w[0], "a") && len(w) > 1 {
					w = w[1:]
				}
				w = w[1:]
			}
			continue
		case base == "doas":
			sudo = true
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if w[0] == "--" {
					w = w[1:]
					break
				}
				if w[0] == "-s" || isShortFlagWithChar(w[0], "Cu", 's') {
					sudoShell = true
				}
				if shortOptTakesNextArg(w[0], "Cu") && len(w) > 1 {
					w = w[1:]
				}
				w = w[1:]
			}
			continue
		case base == "command" || base == "builtin":
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if w[0] == "--" {
					w = w[1:]
					break
				}
				w = w[1:]
			}
			continue
		case base == "nohup":
			w = w[1:]
			if len(w) > 0 && w[0] == "--" {
				w = w[1:]
			}
			continue
		case base == "time":
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if w[0] == "--" {
					w = w[1:]
					break
				}
				if (shortOptTakesNextArg(w[0], "fo") || w[0] == "--format" || w[0] == "--output") && len(w) > 1 {
					w = w[1:]
				}
				w = w[1:]
			}
			continue
		case strings.Contains(w[0], "=") && !strings.HasPrefix(w[0], "-") && !strings.HasPrefix(w[0], "/"):
			w = w[1:]
			continue
		}
		break
	}
	return w, sudo, sudoShell
}

// stripCommandLead 循环剥离 shell 引导关键字（if/then/do/{/! 等）与命令前缀（sudo/env/timeout/环境变量赋值等）直至不动点。
func stripCommandLead(w []string) ([]string, bool, bool) {
	sudo := false
	sudoShell := false
	for len(w) > 0 {
		before := len(w)
		var s1, ss1 bool
		w, s1, ss1 = stripPrefixDetail(w)
		sudo = sudo || s1
		sudoShell = sudoShell || ss1
		for len(w) > 0 && shellLead[w[0]] {
			w = w[1:]
		}
		if len(w) == before {
			break
		}
	}
	return w, sudo, sudoShell
}

// UsesSudo 命令里有没有用 sudo / doas（含命令替换内部）。
func UsesSudo(cmd string) bool {
	return usesSudoDepth(cmd, 0)
}

func usesSudoDepth(cmd string, depth int) bool {
	if depth > 6 {
		return false
	}
	subs, _ := extractCommandSubstitutions(cmd)
	for _, sub := range subs {
		if usesSudoDepth(sub, depth+1) {
			return true
		}
	}
	for _, seg := range splitCommands(cmd) {
		if _, sudo, _ := stripCommandLead(words(strings.TrimSpace(seg))); sudo {
			return true
		}
	}
	return false
}

// 这些命令按「命令 + 子命令」分类（yum install 和 yum remove 是两类）
var withSub = map[string]bool{"systemctl": true, "yum": true, "dnf": true, "apt": true, "apt-get": true, "docker": true,
	"podman": true, "firewall-cmd": true, "git": true, "npm": true, "pip": true, "pip3": true, "snap": true, "service": true,
	"ufw": true, "nmcli": true, "hostnamectl": true, "timedatectl": true, "crontab": true, "kubectl": true, "helm": true}

var (
	shellLead = map[string]bool{"do": true, "then": true, "else": true, "elif": true, "if": true, "while": true, "until": true, "!": true, "{": true}
	shellSkip = map[string]bool{"for": true, "case": true, "done": true, "fi": true, "esac": true, "}": true, "true": true, "false": true, ":": true, "[": true, "[[": true, "test": true}
)

// CommandKind 一条要改动服务器的命令属于哪类，如「yum install」「systemctl restart」「mkdir」；多条命令时把各条的类合起来。
func CommandKind(cmd string) string {
	set := map[string]bool{}
	collectCommandKinds(strings.TrimSpace(cmd), set, 0)
	var ks []string
	for k := range set {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	if len(ks) == 0 {
		return "其他命令"
	}
	return strings.Join(ks, " + ")
}

func collectCommandKinds(cmd string, set map[string]bool, depth int) {
	if depth > 6 || cmd == "" {
		return
	}
	subs, _ := extractCommandSubstitutions(cmd)
	for _, sub := range subs {
		collectCommandKinds(strings.TrimSpace(sub), set, depth+1)
	}
	for _, seg := range splitCommands(cmd) {
		if strings.TrimSpace(seg) == "" || checkOne(seg) == nil {
			continue // 只读的部分不算
		}
		w, _, _ := stripCommandLead(words(strings.TrimSpace(seg)))
		if len(w) == 0 || shellSkip[w[0]] {
			continue
		}
		k := path.Base(w[0])
		switch {
		case k == "service": // service nginx restart：动作在最后
			if len(w) > 2 {
				k += " " + w[len(w)-1]
			}
		case k == "tee": // 写到哪个目录也算进类别：放行写 A 目录不等于放行写 B 目录
			for _, a := range w[1:] {
				if !strings.HasPrefix(a, "-") {
					k += " " + WriteScope(a)
				}
			}
		case withSub[k]:
			if sub, _ := extractSubcommand(k, w[1:]); sub != "" {
				k += " " + sub
			}
		}
		set[k] = true
	}
	for _, f := range redirectTargets(cmd) {
		set["写 "+WriteScope(f)] = true
	}
}

// isFDTarget 判断 >& 后紧跟的目标是否为文件描述符（如 1、2、-、1-）而非文件路径。
func isFDTarget(tok string) bool {
	if tok == "" {
		return false
	}
	if tok == "-" {
		return true
	}
	s := strings.TrimSuffix(tok, "-")
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// scanRedirectWord 从 j 位置读取单个 shell 目标词（支持单/双引号与反斜杠转义），返回去引号后的路径与结束偏移。
func scanRedirectWord(cmd string, j int) (string, int) {
	k := j
	quote := byte(0)
	for k < len(cmd) {
		c := cmd[k]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
			k++
		case quote == '"':
			if c == '\\' && k+1 < len(cmd) {
				k += 2
			} else {
				if c == '"' {
					quote = 0
				}
				k++
			}
		case c == '\\' && k+1 < len(cmd):
			k += 2
		case c == '\'' || c == '"':
			quote = c
			k++
		case c == ' ' || c == '\t' || c == ';' || c == '|' || c == '&' || c == '<' || c == '>' || c == '\n' || c == '\r' || c == '(' || c == ')':
			goto done
		default:
			k++
		}
	}
done:
	raw := cmd[j:k]
	if ws := words(raw); len(ws) > 0 {
		return ws[0], k
	}
	return strings.Trim(raw, `"'`), k
}

// redirectTargets 命令里用 >、>>、>|、>& file、&>、<> 写入的文件（引号里的不算；2>&1、>&2、>&-、/dev/null 不算）。
func redirectTargets(cmd string) []string {
	var out []string
	quote := byte(0)
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"':
			if c == '\\' && i+1 < len(cmd) {
				i++
			} else if c == '"' {
				quote = 0
			}
		case c == '\\' && i+1 < len(cmd):
			i++
		case c == '\'' || c == '"':
			quote = c
		case c == '<' && i+1 < len(cmd) && cmd[i+1] == '>':
			// <> 以读写方式打开文件
			j := i + 2
			for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
				j++
			}
			f, k := scanRedirectWord(cmd, j)
			if f != "" && f != "/dev/null" {
				out = append(out, f)
			}
			i = max(k-1, i+1)
		case c == '>':
			j := i + 1
			if j < len(cmd) && cmd[j] == '(' {
				// >(...) 进程替换，不是重定向到文件
				continue
			}
			isAmp := false
			if j < len(cmd) && (cmd[j] == '>' || cmd[j] == '|') {
				j++
			} else if j < len(cmd) && cmd[j] == '&' {
				isAmp = true
				j++
			}
			for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
				j++
			}
			f, k := scanRedirectWord(cmd, j)
			if isAmp && isFDTarget(f) {
				i = max(k-1, j-1)
				continue
			}
			if f != "" && f != "/dev/null" {
				out = append(out, f)
			}
			i = max(k-1, j-1)
		}
	}
	return out
}

// 这些命令用来执行别的命令或代码：放行一次不能代表放行以后的（每次内容都不一样）
var runsCode = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true, "fish": true, "csh": true,
	"tcsh": true, "eval": true, "exec": true, "source": true, ".": true, "xargs": true, "env": true, "su": true, "setsid": true,
	"nohup": true, "expect": true, "at": true, "batch": true, "parallel": true, "busybox": true, "systemd-run": true, "watch": true}

// WriteScope 写文件的「同类」范围：同一个目录下的文件。
func WriteScope(file string) string {
	d := path.Dir(strings.TrimSpace(file))
	if d == "." {
		return "当前目录下的文件"
	}
	return strings.TrimSuffix(d, "/") + "/ 下的文件"
}

// SensitiveWrite 写这个文件要每次确认的原因：隐藏的配置文件（如 .bashrc）、SSH 登录、定时任务、系统服务等；没有时返回空。
func SensitiveWrite(file string) string {
	raw := strings.TrimSpace(file)
	if raw == "" {
		return ""
	}
	f := path.Clean(strings.ReplaceAll(raw, "\\", "/"))
	base := path.Base(f)
	switch {
	case strings.Contains(f, "/.ssh/") || strings.HasPrefix(f, ".ssh/") || strings.HasSuffix(f, "/.ssh") || f == ".ssh" || base == "authorized_keys":
		return "改 SSH 登录相关的文件"
	case strings.Contains(f, "cron") || f == "/var/spool" || strings.HasPrefix(f, "/var/spool/"):
		return "改定时任务"
	case strings.Contains(f, "/systemd/") || strings.HasSuffix(f, "/systemd") || strings.HasSuffix(f, ".service") || strings.HasSuffix(f, ".timer"):
		return "改系统服务"
	case f == "/etc" || strings.HasPrefix(f, "/etc/") || f == "/boot" || strings.HasPrefix(f, "/boot/") ||
		f == "/usr" || strings.HasPrefix(f, "/usr/") || strings.HasPrefix(f, "/lib"):
		return "改系统文件"
	case strings.HasPrefix(base, ".") && base != "." && base != "..":
		return "改隐藏的配置文件（如 .bashrc）"
	}
	return ""
}

// writeCommandTargets 提取写文件类命令的真实目标路径（涵盖 cp/mv/install/ln 的 -t/--target-directory 与尾随选项、
// tee、dd of=、sed -i、curl -o/-D/-c、wget -O、sort -o）。
func writeCommandTargets(name string, args []string) []string {
	var targets []string
	switch name {
	case "tee":
		afterSep := false
		for _, a := range args {
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if strings.HasPrefix(a, "-") && a != "-" {
					continue
				}
			}
			if a != "" && a != "-" && a != "/dev/null" {
				targets = append(targets, a)
			}
		}
	case "dd":
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "of="); ok && v != "" && v != "/dev/null" {
				targets = append(targets, v)
			}
		}
	case "cp", "mv", "install", "ln":
		var valShort string
		var valLong map[string]bool
		switch name {
		case "install":
			valShort = "gmoSZ"
			valLong = map[string]bool{"--group": true, "--mode": true, "--owner": true, "--suffix": true, "--context": true, "--backup": true}
		case "cp":
			valShort = "S"
			valLong = map[string]bool{"--suffix": true, "--context": true, "--preserve": true, "--no-preserve": true, "--sparse": true, "--reflink": true}
		default:
			valShort = "S"
			valLong = map[string]bool{"--suffix": true, "--context": true}
		}
		var pos []string
		hasTargetDir := false
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if a == "--target-directory" {
					hasTargetDir = true
					if i+1 < len(args) {
						targets = append(targets, args[i+1])
						i++
					}
					continue
				}
				if v, ok := strings.CutPrefix(a, "--target-directory="); ok {
					hasTargetDir = true
					if v != "" {
						targets = append(targets, v)
					}
					continue
				}
				if valLong[a] {
					i++
					continue
				}
				if strings.HasPrefix(a, "--") {
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					// 检查短选项中是否含 -t（支持 -t dir、-tdir、-rt dir、-rtdir）
					handled := false
					for k := 1; k < len(a); k++ {
						ch := a[k]
						if ch == 't' {
							hasTargetDir = true
							handled = true
							if k+1 < len(a) {
								targets = append(targets, a[k+1:])
							} else if i+1 < len(args) {
								targets = append(targets, args[i+1])
								i++
							}
							break
						}
						if strings.IndexByte(valShort, ch) >= 0 {
							handled = true
							if k == len(a)-1 && i+1 < len(args) {
								i++
							}
							break
						}
					}
					if handled {
						continue
					}
					continue
				}
			}
			pos = append(pos, a)
		}
		if !hasTargetDir && len(pos) > 0 {
			targets = append(targets, pos[len(pos)-1])
		}
	case "sed":
		inPlace := false
		hasScriptFlag := false
		var pos []string
		afterSep := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if !afterSep {
				if a == "--" {
					afterSep = true
					continue
				}
				if a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
					inPlace = true
					continue
				}
				if a == "-e" || a == "--expression" || a == "-f" || a == "--file" {
					hasScriptFlag = true
					i++
					continue
				}
				if strings.HasPrefix(a, "--expression=") || strings.HasPrefix(a, "--file=") {
					hasScriptFlag = true
					continue
				}
				if strings.HasPrefix(a, "--") {
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					for k := 1; k < len(a); k++ {
						ch := a[k]
						if ch == 'i' {
							inPlace = true
							break // -i.bak 后面紧跟扩展名
						}
						if ch == 'e' || ch == 'f' {
							hasScriptFlag = true
							if k == len(a)-1 && i+1 < len(args) {
								i++
							}
							break
						}
					}
					continue
				}
			}
			pos = append(pos, a)
		}
		if inPlace {
			start := 0
			if !hasScriptFlag && len(pos) > 0 {
				start = 1 // 第一个位置参数是 sed 脚本，后面才是被原地改写的文件
			}
			targets = append(targets, pos[start:]...)
		}
	case "curl":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				break
			}
			switch {
			case a == "-o" || a == "--output" || a == "-D" || a == "--dump-header" || a == "-c" || a == "--cookie-jar":
				if i+1 < len(args) && args[i+1] != "/dev/null" {
					targets = append(targets, args[i+1])
				}
				i++
			case strings.HasPrefix(a, "--output=") || strings.HasPrefix(a, "--dump-header=") || strings.HasPrefix(a, "--cookie-jar="):
				if _, v, ok := strings.Cut(a, "="); ok && v != "" && v != "/dev/null" {
					targets = append(targets, v)
				}
			case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1:
				for k := 1; k < len(a); k++ {
					ch := a[k]
					if ch == 'o' || ch == 'D' || ch == 'c' {
						if k+1 < len(a) {
							if v := a[k+1:]; v != "/dev/null" {
								targets = append(targets, v)
							}
						} else if i+1 < len(args) {
							if v := args[i+1]; v != "/dev/null" {
								targets = append(targets, v)
							}
							i++
						}
						break
					}
					if strings.IndexByte("AbCdEFHKmQrtTuUwXxyYz", ch) >= 0 {
						if k == len(a)-1 && i+1 < len(args) {
							i++
						}
						break
					}
				}
			}
		}
	case "wget":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				break
			}
			switch {
			case a == "-O" || a == "--output-document" || a == "-o" || a == "--output-file" || a == "-a" || a == "--append-output":
				if i+1 < len(args) && args[i+1] != "-" && args[i+1] != "/dev/null" {
					targets = append(targets, args[i+1])
				}
				i++
			case strings.HasPrefix(a, "--output-document=") || strings.HasPrefix(a, "--output-file=") || strings.HasPrefix(a, "--append-output="):
				if _, v, ok := strings.Cut(a, "="); ok && v != "" && v != "-" && v != "/dev/null" {
					targets = append(targets, v)
				}
			case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1:
				for k := 1; k < len(a); k++ {
					ch := a[k]
					if ch == 'O' || ch == 'o' || ch == 'a' {
						if k+1 < len(a) {
							if v := a[k+1:]; v != "-" && v != "/dev/null" {
								targets = append(targets, v)
							}
						} else if i+1 < len(args) {
							if v := args[i+1]; v != "-" && v != "/dev/null" {
								targets = append(targets, v)
							}
							i++
						}
						break
					}
					if strings.IndexByte("eiBtTwQPUlARDXI", ch) >= 0 {
						if k == len(a)-1 && i+1 < len(args) {
							i++
						}
						break
					}
				}
			}
		}
	case "sort":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				break
			}
			if a == "-o" || a == "--output" {
				if i+1 < len(args) && args[i+1] != "/dev/null" {
					targets = append(targets, args[i+1])
				}
				i++
				continue
			}
			if v, ok := strings.CutPrefix(a, "--output="); ok && v != "" && v != "/dev/null" {
				targets = append(targets, v)
				continue
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
				for k := 1; k < len(a); k++ {
					ch := a[k]
					if ch == 'o' {
						if k+1 < len(a) {
							if v := a[k+1:]; v != "/dev/null" {
								targets = append(targets, v)
							}
						} else if i+1 < len(args) {
							if v := args[i+1]; v != "/dev/null" {
								targets = append(targets, v)
							}
							i++
						}
						break
					}
					if strings.IndexByte("kStT", ch) >= 0 {
						if k == len(a)-1 && i+1 < len(args) {
							i++
						}
						break
					}
				}
			}
		}
	}
	return targets
}

// prefixWriteTargets 检查命令前缀（如 GNU time -o /etc/cron.d/job）里隐藏的写文件目标。
func prefixWriteTargets(raw []string) []string {
	var out []string
	w := raw
	for len(w) > 0 {
		for len(w) > 0 && shellLead[w[0]] {
			w = w[1:]
		}
		if len(w) == 0 {
			break
		}
		base := path.Base(w[0])
		if base == "time" {
			w = w[1:]
			for len(w) > 0 && strings.HasPrefix(w[0], "-") {
				if w[0] == "--" {
					w = w[1:]
					break
				}
				if (w[0] == "-o" || w[0] == "--output" || shortOptTakesNextArg(w[0], "o")) && len(w) > 1 {
					out = append(out, w[1])
					w = w[2:]
					continue
				}
				if v, ok := strings.CutPrefix(w[0], "--output="); ok && v != "" {
					out = append(out, v)
					w = w[1:]
					continue
				}
				if strings.HasPrefix(w[0], "-") && !strings.HasPrefix(w[0], "--") {
					if idx := strings.IndexByte(w[0][1:], 'o'); idx >= 0 && 2+idx < len(w[0]) {
						out = append(out, w[0][2+idx:])
					}
				}
				if (shortOptTakesNextArg(w[0], "f") || w[0] == "--format") && len(w) > 1 {
					w = w[2:]
					continue
				}
				w = w[1:]
			}
			continue
		}
		next, _, _ := stripPrefixDetail(w)
		if len(next) == len(w) {
			break
		}
		w = next
	}
	return out
}

func isAwkName(name string) bool {
	return name == "awk" || name == "gawk" || name == "mawk" || name == "nawk"
}

// awkDanger 检查 awk 程序里是否含 system()/管道命令执行或向敏感路径写文件。
func awkDanger(args []string) string {
	joined := strings.Join(args, " ")
	low := strings.ToLower(joined)
	if strings.Contains(low, "system(") || strings.Contains(low, "system (") ||
		(strings.Contains(low, "getline") && strings.Contains(low, "|")) {
		return "用代码删除文件或执行命令"
	}
	for _, arg := range args {
		// 逐参数扫描 awk 中的 | "cmd" / | 'cmd' / |& 管道命令执行与 > "path" / >> "path" 写文件，
		// 跟踪双引号字符串字面量状态（处理 \" 与 \\ 转义），避免误杀 OFS="|"、print $1 "|" $2 等格式化脚本，
		// 也避免 -F '"' 等单引号分隔符参数污染后续脚本参数的引号配对。
		inStr := false
		for i := 0; i < len(arg); i++ {
			if inStr {
				if arg[i] == '\\' && i+1 < len(arg) {
					i++
					continue
				}
				if arg[i] == '"' {
					inStr = false
				}
				continue
			}
			if arg[i] == '"' {
				inStr = true
				continue
			}
			if arg[i] == '|' {
				if i+1 < len(arg) && arg[i+1] == '|' {
					i++
					continue
				}
				j := i + 1
				if j < len(arg) && arg[j] == '&' {
					return "用代码删除文件或执行命令"
				}
				for j < len(arg) && (arg[j] == ' ' || arg[j] == '\t') {
					j++
				}
				if j < len(arg) && (arg[j] == '"' || arg[j] == '\'') {
					return "用代码删除文件或执行命令"
				}
				continue
			}
			if arg[i] == '>' {
				j := i + 1
				if j < len(arg) && arg[j] == '>' {
					j++
				}
				for j < len(arg) && (arg[j] == ' ' || arg[j] == '\t') {
					j++
				}
				if j < len(arg) && (arg[j] == '"' || arg[j] == '\'') {
					q := arg[j]
					k := j + 1
					for k < len(arg) && arg[k] != q {
						if arg[k] == '\\' && k+1 < len(arg) {
							k += 2
							continue
						}
						k++
					}
					if k > j+1 {
						target := arg[j+1 : k]
						if r := SensitiveWrite(target); r != "" {
							return r
						}
					}
					if q == '"' {
						i = k
					}
				}
			}
		}
	}
	return ""
}

// AlwaysAsk 每次都要用户确认的原因（不能「同类不再询问」）；没有时返回空。
// 执行脚本、代码或别的命令的，以及访问本机和内网以外地址的。
func AlwaysAsk(cmd string) string {
	return alwaysAsk(cmd, 0)
}

func alwaysAsk(cmd string, depth int) string {
	if depth > 6 {
		return "命令嵌套层数过深"
	}
	if h := ExternalHost(cmd); h != "" {
		return "访问外部地址 " + h
	}
	subs, susp := extractCommandSubstitutions(cmd)
	for _, sub := range subs {
		if r := alwaysAsk(sub, depth+1); r != "" {
			return r
		}
	}
	if susp {
		return "命令替换语法不完整，无法安全检查"
	}
	for _, f := range redirectTargets(cmd) {
		if r := SensitiveWrite(f); r != "" {
			return r
		}
	}
	for _, seg := range splitCommands(strings.TrimSpace(cmd)) {
		trimmed := strings.TrimSpace(seg)
		if trimmed == "" {
			continue
		}
		raw := words(trimmed)
		for _, f := range prefixWriteTargets(raw) {
			if r := SensitiveWrite(f); r != "" {
				return r
			}
		}
		w, _, sudoShell := stripCommandLead(raw)
		if sudoShell {
			return "打开 root 的 shell"
		}
		if len(w) == 0 {
			continue
		}
		if (len(subs) > 0 || susp) && (strings.Contains(w[0], "$(") || strings.Contains(w[0], "`")) {
			return "用命令替换动态执行命令"
		}
		name := path.Base(w[0])
		switch {
		case runsCode[name]:
			return "用 " + name + " 执行别的命令或脚本"
		case strings.HasPrefix(name, "python") || strings.HasPrefix(name, "perl") || strings.HasPrefix(name, "ruby") ||
			strings.HasPrefix(name, "php") || strings.HasPrefix(name, "node") || strings.HasPrefix(name, "lua"):
			return "用 " + name + " 执行代码"
		case isAwkName(name):
			if r := awkDanger(w[1:]); r != "" {
				return r
			}
		case name == "find":
			for _, a := range w[1:] {
				if a == "-exec" || a == "-execdir" || a == "-ok" || a == "-okdir" || a == "-delete" {
					return "对找到的文件执行操作"
				}
			}
		case name == "docker" || name == "podman" || name == "kubectl" || name == "crictl" || name == "nerdctl":
			for _, a := range w[1:] {
				if a == "exec" || a == "run" {
					return "在容器里执行命令"
				}
			}
		case name == "crontab" || name == "at":
			return "安排以后自动执行的任务"
		case name == "tee" || name == "cp" || name == "mv" || name == "install" || name == "ln" ||
			name == "sed" || name == "curl" || name == "wget" || name == "sort":
			for _, a := range writeCommandTargets(name, w[1:]) {
				if r := SensitiveWrite(a); r != "" {
					return r
				}
			}
		case strings.HasSuffix(name, ".sh") || strings.HasPrefix(w[0], "./") || strings.HasPrefix(w[0], "/tmp/"):
			return "执行脚本 " + w[0]
		}
	}
	return ""
}

// 停掉会影响业务、断开连接的服务
var keyServices = []string{"sshd", "ssh", "mysql", "mysqld", "mariadb", "postgres", "redis", "mongod", "nacos", "nginx", "docker",
	"network", "NetworkManager", "firewalld", "kafka", "zookeeper", "rabbitmq", "elasticsearch", "minio"}

// 把输出交给 shell 或解释器执行（… | sh、… | /bin/bash、… | env python3）
var rePipeShell = regexp.MustCompile(`\|\s*(sudo\s+(-\S+\s+)*)?(env\s+(-\S+\s+)*)?([^\s|;&]*/)?(sh|bash|zsh|dash|ksh|ash|csh|tcsh|fish|python[0-9.]*|perl[0-9.]*|ruby[0-9.]*|nodejs|node[0-9.]*|php[0-9.]*|lua[0-9.]*)(\s|$)`)

// 用代码删文件、执行命令的迹象（python -c、node -e、php -r、perl -e、lua -e 等）
var codeDanger = []string{"rmtree", "os.remove", "os.unlink", "unlink(", "unlink ", "rmdir", "shutil", "os.system", "os.popen", "os.execute", "io.popen", "subprocess", "exec(", "system(", "system ",
	"child_process", "execsync", "spawnsync", "rmsync", "unlinksync", "fs.rm", "shell_exec", "passthru", "proc_open", "fileutils.rm",
	"pathlib", ".unlink(", "rm -", "drop table", "truncate"}

func isShellCommandFlag(shellName, a string) bool {
	if a == "-c" || a == "--command" {
		return true
	}
	if shellName == "fish" && (a == "-C" || a == "--init-command") {
		return true
	}
	if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
		if strings.ContainsRune(a[1:], 'c') {
			return true
		}
		if shellName == "fish" && strings.ContainsRune(a[1:], 'C') {
			return true
		}
	}
	return false
}

func isShellName(name string) bool {
	switch name {
	case "sh", "bash", "zsh", "dash", "ksh", "ash", "csh", "tcsh", "fish":
		return true
	}
	return false
}

func isInterpreterName(name string) bool {
	return strings.HasPrefix(name, "python") || strings.HasPrefix(name, "perl") || strings.HasPrefix(name, "ruby") ||
		strings.HasPrefix(name, "nodejs") || strings.HasPrefix(name, "node") || strings.HasPrefix(name, "php") || strings.HasPrefix(name, "lua")
}

// extractHereString 从单条命令里提取未加引号的 <<< 后紧跟的 here-string 载荷（已去外层引号）。
func extractHereString(seg string) string {
	quote := byte(0)
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"':
			if c == '\\' && i+1 < len(seg) {
				i++
			} else if c == '"' {
				quote = 0
			}
		case c == '\\' && i+1 < len(seg):
			i++
		case c == '\'' || c == '"':
			quote = c
		case c == '<' && i+2 < len(seg) && seg[i+1] == '<' && seg[i+2] == '<':
			ws := words(strings.TrimSpace(seg[i+3:]))
			if len(ws) > 0 {
				return ws[0]
			}
			return ""
		}
	}
	return ""
}

func hasHereDoc(seg string) bool {
	quote := byte(0)
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"':
			if c == '\\' && i+1 < len(seg) {
				i++
			} else if c == '"' {
				quote = 0
			}
		case c == '\\' && i+1 < len(seg):
			i++
		case c == '\'' || c == '"':
			quote = c
		case c == '<' && i+1 < len(seg) && seg[i+1] == '<':
			if i+2 < len(seg) && seg[i+2] == '<' {
				i += 2
				continue
			}
			return true
		}
	}
	return false
}

// Danger 危险命令的原因（删除、格式化、关机重启、改防火墙、停关键服务、卸载、删数据、改登录或系统文件……）；不危险时返回空。
// 也看包在 bash -c、xargs、find -exec、eval、sudo -s、su -c、systemd-run、here-string/here-doc 里的命令。
func Danger(cmd string) string { return danger(cmd, 0) }

func danger(cmd string, depth int) string {
	if depth > 6 {
		return "命令嵌套层数过深，无法安全检查"
	}
	low := strings.ToLower(cmd)
	if rePipeShell.MatchString(low) {
		if strings.Contains(low, "curl") || strings.Contains(low, "wget") {
			return "直接执行网上下载的脚本"
		}
		return "把别的命令的输出当成命令执行"
	}
	subs, susp := extractCommandSubstitutions(cmd)
	for _, sub := range subs {
		if r := danger(sub, depth+1); r != "" {
			return r
		}
	}
	if susp {
		return "命令替换语法不完整或嵌套过深，可能执行隐藏命令"
	}
	for _, f := range redirectTargets(cmd) {
		for _, dev := range []string{"/dev/sd", "/dev/nvme", "/dev/vd", "/dev/xvd", "/dev/mapper/"} {
			if strings.HasPrefix(f, dev) {
				return "直接写磁盘"
			}
		}
		if r := SensitiveWrite(f); r != "" {
			return r
		}
	}
	segs := splitCommandsWithPipes(strings.TrimSpace(cmd))
	hasPipe := strings.Contains(cmd, "|")
	for _, seg := range segs {
		trimmed := strings.TrimSpace(seg.text)
		if trimmed == "" {
			continue
		}
		raw := words(trimmed)
		for _, f := range prefixWriteTargets(raw) {
			if r := SensitiveWrite(f); r != "" {
				return r
			}
		}
		w, _, sudoShell := stripCommandLead(raw)
		if len(w) == 0 {
			continue
		}
		if (len(subs) > 0 || susp) && (strings.Contains(w[0], "$(") || strings.Contains(w[0], "`")) {
			return "用命令替换动态执行命令"
		}
		// sudo -s / -i / doas -s 后面若带单字符串脚本（如 sudo -s 'rm -rf /'），递归检查整段命令文本。
		if sudoShell {
			if r := danger(strings.Join(w, " "), depth+1); r != "" {
				return r
			}
		}
		name, args := path.Base(w[0]), w[1:]
		// 结构化管道解释器检查：覆盖 | sh; ...、| sudo -u root sh、| env FOO=1 sh、| timeout 60 sh、| /usr/bin/sudo sh 等全部变体。
		if seg.afterPipe && (isShellName(name) || isInterpreterName(name)) {
			if strings.Contains(low, "curl") || strings.Contains(low, "wget") {
				return "直接执行网上下载的脚本"
			}
			return "把别的命令的输出当成命令执行"
		}
		hereStr := extractHereString(trimmed)
		hereDoc := hasHereDoc(trimmed)
		switch {
		case isShellName(name):
			if hereStr != "" {
				if r := danger(hereStr, depth+1); r != "" {
					return r
				}
			}
			// 只要出现 -c / --command / fish -C / --init-command 或合并短选项，递归审查其后全部非选项参数，
			// 彻底免疫 -coo / -coO / -coerrexit / -c -oo 等任意选项计数绕过。
			for i, a := range args {
				if val, ok := strings.CutPrefix(a, "--command="); ok {
					if r := danger(val, depth+1); r != "" {
						return r
					}
					continue
				}
				if name == "fish" {
					if val, ok := strings.CutPrefix(a, "--init-command="); ok {
						if r := danger(val, depth+1); r != "" {
							return r
						}
						continue
					}
				}
				if isShellCommandFlag(name, a) {
					afterSep := false
					for j := i + 1; j < len(args); j++ {
						arg := args[j]
						if !afterSep && (arg == "--" || arg == "-") {
							afterSep = true
							continue
						}
						if !afterSep && (strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "+")) && len(arg) > 1 {
							continue
						}
						if r := danger(arg, depth+1); r != "" {
							return r
						}
					}
					break
				}
			}
		case name == "su":
			for i, a := range args {
				if val, ok := strings.CutPrefix(a, "--command="); ok {
					if r := danger(val, depth+1); r != "" {
						return r
					}
					continue
				}
				if val, ok := strings.CutPrefix(a, "--session-command="); ok {
					if r := danger(val, depth+1); r != "" {
						return r
					}
					continue
				}
				// 支持 util-linux su 的内联参数写法（如 su -c'rm -rf /' 或 su -lc'rm -rf /'）
				if len(a) > 2 && a[0] == '-' && a[1] != '-' {
					if idx := strings.IndexByte(a[1:], 'c'); idx >= 0 && 2+idx < len(a) {
						if r := danger(a[2+idx:], depth+1); r != "" {
							return r
						}
					}
				}
				if a == "-c" || a == "--command" || a == "--session-command" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'c')) {
					afterSep := false
					for j := i + 1; j < len(args); j++ {
						arg := args[j]
						if !afterSep && arg == "--" {
							afterSep = true
							continue
						}
						if !afterSep && strings.HasPrefix(arg, "-") && len(arg) > 1 {
							continue
						}
						if r := danger(arg, depth+1); r != "" {
							return r
						}
					}
					break
				}
			}
		case name == "systemd-run":
			if r := danger(strings.Join(afterFlags(args, "pudEMH", "--property", "--unit", "--description", "--setenv", "--uid", "--gid", "--working-directory", "--machine", "--host", "--slice", "--on-active", "--on-boot", "--on-startup", "--on-unit-active", "--on-unit-inactive", "--on-calendar", "--timer-property"), " "), depth+1); r != "" {
				return r
			}
		case name == "busybox":
			if r := danger(strings.Join(args, " "), depth+1); r != "" {
				return r
			}
		case name == "eval":
			rest := args
			if len(rest) > 0 && rest[0] == "--" {
				rest = rest[1:]
			}
			if r := danger(strings.Join(rest, " "), depth+1); r != "" {
				return r
			}
		case name == "setsid":
			if r := danger(strings.Join(afterFlags(args, ""), " "), depth+1); r != "" {
				return r
			}
		case name == "watch":
			if r := danger(strings.Join(afterFlags(args, "n", "--interval", "--equexit", "--differences"), " "), depth+1); r != "" {
				return r
			}
		case name == "xargs":
			if r := danger(strings.Join(afterFlags(args, "nIPdLsEa", "--max-args", "--max-procs", "--delimiter", "--replace", "--max-lines", "--max-chars", "--eof", "--arg-file"), " "), depth+1); r != "" {
				return r
			}
		case name == "find":
			for i, a := range args {
				if a == "-delete" {
					return "删除找到的文件"
				}
				if a == "-exec" || a == "-execdir" || a == "-ok" || a == "-okdir" {
					var sub []string
					for _, b := range args[i+1:] {
						if b == ";" || b == `\;` || b == "+" {
							break
						}
						sub = append(sub, b)
					}
					if r := danger(strings.Join(sub, " "), depth+1); r != "" {
						return r
					}
				}
			}
		case isInterpreterName(name):
			code := strings.ToLower(strings.Join(args, " "))
			if hereStr != "" {
				code += " " + strings.ToLower(hereStr)
			}
			if hereDoc {
				code += " " + low
			}
			for _, k := range codeDanger {
				if strings.Contains(code, k) {
					return "用代码删除文件或执行命令"
				}
			}
		case isAwkName(name):
			if r := awkDanger(args); r != "" {
				return r
			}
		case name == "tee" || name == "cp" || name == "mv" || name == "install" || name == "ln" || name == "dd" ||
			name == "sed" || name == "curl" || name == "wget" || name == "sort":
			for _, a := range writeCommandTargets(name, args) {
				for _, dev := range []string{"/dev/sd", "/dev/nvme", "/dev/vd", "/dev/xvd", "/dev/mapper/"} {
					if strings.HasPrefix(a, dev) {
						return "直接写磁盘"
					}
				}
				if r := SensitiveWrite(a); r != "" {
					return r
				}
			}
		case (hasPipe || hereStr != "" || hereDoc) && (name == "mysql" || name == "mariadb" || name == "psql" || name == "redis-cli" || name == "mongo" || name == "mongosh"):
			up := strings.ToUpper(cmd)
			for _, k := range []string{"DROP ", "TRUNCATE", "DELETE ", "FLUSHALL", "FLUSHDB", "ALTER ", "UPDATE "} {
				if strings.Contains(up, k) {
					return "改动或删除数据库里的数据"
				}
			}
		}
		if r := dangerOne(name, args); r != "" {
			return r
		}
	}
	return ""
}

// afterFlags 去掉开头的选项（支持合并短选项 shortValued 与长选项 longValued 消耗参数），返回剩下的命令。
func afterFlags(args []string, shortValued string, longValued ...string) []string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return args[i+1:]
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			return args[i:]
		}
		if shortValued != "" && shortOptTakesNextArg(a, shortValued) {
			i++
			continue
		}
		for _, v := range longValued {
			if a == v {
				i++
				break
			}
		}
	}
	return nil
}

func dangerOne(name string, args []string) string {
	sub, subRest := extractSubcommand(name, args)
	joined := " " + strings.Join(args, " ") + " "
	hasArg := func(list ...string) bool {
		for _, a := range args {
			for _, x := range list {
				if a == x {
					return true
				}
			}
		}
		return false
	}
	hasRecursive := func() bool {
		for _, a := range args {
			if a == "--recursive" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a, "rR")) {
				return true
			}
		}
		return false
	}
	touchesKey := func(list []string) string {
		for _, a := range list {
			s := strings.TrimSuffix(a, ".service")
			for _, k := range keyServices {
				if strings.EqualFold(s, k) || strings.HasPrefix(strings.ToLower(s), strings.ToLower(k)+"@") {
					return s
				}
			}
		}
		return ""
	}
	if strings.HasPrefix(name, "mkfs") || strings.HasPrefix(name, "mke2fs") {
		return "格式化磁盘，数据会全部丢失"
	}
	switch name {
	case "rm", "rmdir", "unlink", "shred":
		return "删除文件，删了不能恢复"
	case "truncate":
		return "清空文件内容"
	case "dd", "fdisk", "sfdisk", "parted", "gdisk", "wipefs", "lvremove", "vgremove", "pvremove", "mkswap", "swapoff":
		return "改动磁盘、分区"
	case "shutdown", "reboot", "halt", "poweroff":
		return "关机或重启服务器"
	case "init", "telinit":
		return "切换运行级别（可能关机、重启）"
	case "iptables", "ip6tables", "nft", "ufw", "iptables-restore":
		return "改防火墙规则，可能断开连接"
	case "firewall-cmd":
		if strings.Contains(joined, "--add") || strings.Contains(joined, "--remove") || strings.Contains(joined, "--set") ||
			strings.Contains(joined, "--reload") || strings.Contains(joined, "--panic") || strings.Contains(joined, "--change") {
			return "改防火墙规则，可能断开连接"
		}
	case "systemctl":
		switch sub {
		case "reboot", "poweroff", "halt", "kexec", "rescue", "emergency", "isolate":
			return "关机、重启或切换系统状态"
		case "stop", "disable", "mask", "kill", "restart":
			if s := touchesKey(subRest); s != "" {
				if sub == "restart" {
					if s == "sshd" || s == "ssh" || s == "network" || s == "NetworkManager" || s == "firewalld" {
						return "重启 " + s + "，可能断开连接"
					}
					return ""
				}
				return fmt.Sprintf("停止 %s，依赖它的服务会受影响", s)
			}
		}
	case "service":
		if hasArg("stop") {
			if s := touchesKey(args); s != "" {
				return fmt.Sprintf("停止 %s，依赖它的服务会受影响", s)
			}
		}
	case "kill", "pkill", "killall":
		return "结束进程"
	case "userdel", "groupdel", "passwd", "chpasswd", "usermod", "chage":
		return "改动系统账号或密码"
	case "chmod", "chown", "chgrp", "setfacl":
		if hasRecursive() {
			return "递归修改权限或属主"
		}
	case "yum", "dnf", "zypper":
		if sub == "remove" || sub == "erase" || sub == "autoremove" || sub == "downgrade" || sub == "history" {
			return "卸载或回退软件包"
		}
	case "apt", "apt-get", "aptitude":
		if sub == "remove" || sub == "purge" || sub == "autoremove" {
			return "卸载软件包"
		}
	case "rpm":
		if hasArg("-e", "--erase") {
			return "卸载软件包"
		}
	case "dpkg":
		if hasArg("-r", "-P", "--remove", "--purge") {
			return "卸载软件包"
		}
	case "docker", "podman":
		dSub, dAction, _, dActionRest := extractDockerAction(name, args)
		if dSub == "rm" || dSub == "rmi" || dSub == "prune" || dAction == "prune" || strings.Contains(joined, " prune") ||
			((dSub == "volume" || dSub == "container" || dSub == "image" || dSub == "network") && (dAction == "rm" || dAction == "remove")) ||
			(dSub == "compose" && dAction == "down" && (contains(dActionRest, "-v") || contains(dActionRest, "--volumes"))) {
			return "删除容器、镜像或数据卷"
		}
	case "mysql", "mariadb", "psql", "redis-cli", "mongo", "mongosh":
		up := strings.ToUpper(joined)
		for _, k := range []string{"DROP ", "TRUNCATE", "DELETE ", "FLUSHALL", "FLUSHDB", "ALTER ", "UPDATE "} {
			if strings.Contains(up, k) {
				return "改动或删除数据库里的数据"
			}
		}
	case "crontab":
		if hasArg("-r") {
			return "删除全部定时任务"
		}
	case "mv":
		for _, a := range args {
			if a == "/" || a == "/etc" || a == "/usr" || a == "/boot" || a == "/var" || a == "/home" {
				return "移动系统目录"
			}
		}
	}
	return ""
}

// ShellQuote 把一个参数用单引号包起来，交给 sh。
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// LineDiff 两段文本按行比较，返回统一格式的差异（- 删掉的行、+ 加上的行，前后各留 3 行上下文）。
// 太大的文件不比较，返回空。
func LineDiff(old, new string) string {
	a, b := strings.Split(old, "\n"), strings.Split(new, "\n")
	if len(a)*len(b) > 4_000_000 {
		return ""
	}
	// 最长公共子序列
	n, m := len(a), len(b)
	lcs := make([][]int32, n+1)
	for i := range lcs {
		lcs[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	type line struct {
		op   byte // ' ' '-' '+'
		text string
	}
	var ops []line
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i] == b[j]:
			ops = append(ops, line{' ', a[i]})
			i++
			j++
		case i < n && (j == m || lcs[i+1][j] >= lcs[i][j+1]): // 先列删掉的行，再列加上的
			ops = append(ops, line{'-', a[i]})
			i++
		default:
			ops = append(ops, line{'+', b[j]})
			j++
		}
	}
	// 只留改动处前后 3 行
	keep := make([]bool, len(ops))
	for k, o := range ops {
		if o.op != ' ' {
			for x := max(0, k-3); x <= min(len(ops)-1, k+3); x++ {
				keep[x] = true
			}
		}
	}
	var out strings.Builder
	gap := false
	for k, o := range ops {
		if !keep[k] {
			gap = true
			continue
		}
		if gap && out.Len() > 0 {
			out.WriteString("…\n")
		}
		gap = false
		out.WriteByte(o.op)
		out.WriteByte(' ')
		out.WriteString(o.text)
		out.WriteByte('\n')
	}
	return out.String()
}

// 输出写到了文件（> 文件、>> 文件、&> 文件；2>&1 这种只是合并不算）
var reStdoutRedirect = regexp.MustCompile(`(^|[^0-9&>])(>>?|&>)\s*[^\s&>]`)

// BackgroundProblem 放到后台（&）的命令没有把输出重定向到文件：它会一直占着这次执行的输出，让执行等到超时。
// 有这个问题时返回给模型的说明；没有时返回空。
func BackgroundProblem(cmd string) string {
	for _, seg := range splitCommands(strings.TrimSpace(cmd)) {
		s := strings.TrimSpace(seg)
		if !strings.HasSuffix(s, " &") && s != "&" {
			continue
		}
		if !reStdoutRedirect.MatchString(strings.TrimSuffix(s, "&")) {
			return "放到后台运行（&）的命令要把输出重定向到文件，否则这次执行会一直等它、直到超时。" +
				"长期运行的程序请做成 systemd 服务；只是临时在后台跑，就写成：命令 > /tmp/xxx.log 2>&1 &"
		}
	}
	return ""
}
