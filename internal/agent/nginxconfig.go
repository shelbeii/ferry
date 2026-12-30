package agent

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

var reNumericUID = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)

// nginxDropPrivCommand 将 nginx -T/-t 包装为非 root 降权执行命令：
//  1. 兼容用户名与数字 UID：优先通过 getent passwd 与 /etc/passwd 解析 _n/_u/_g（GNU/BusyBox 的 id 仅查用户名，绝不对数字 UID 调用 id -nu）；
//  2. 优先经 setpriv 降权到目标用户的 UID/GID 与附加组并仅保留 CAP_NET_BIND_SERVICE（对齐 systemd AmbientCapabilities，
//     保证监听 80/443 的非 root nginx 配置探测与校验不报 EACCES）；
//  3. 若缺少 setpriv/--ambient-caps，按顺序回退 runuser、su -s /bin/sh；全部缺失时给出安装 util-linux 的明确提示，
//     绝不以 root 权限执行非 root 实例的配置解析。
func nginxDropPrivCommand(userSpec, innerCmd string) (string, error) {
	u := strings.TrimSpace(userSpec)
	if u == "" || u == "root" || u == "0" {
		return innerCmd, nil
	}
	if !reUserName.MatchString(u) && !reNumericUID.MatchString(u) {
		return "", fmt.Errorf("nginx 运行用户 %q 非法，已拒绝降权执行", u)
	}
	qu := shellQuote(u)
	var resolveUser string
	if reNumericUID.MatchString(u) {
		resolveUser = fmt.Sprintf(
			`_pw=$({ getent passwd %[1]s 2>/dev/null || awk -F: -v k=%[1]s '$3 == k { print; exit }' /etc/passwd 2>/dev/null; } | awk -F: 'NF>=4 && $1!="" && $3~/^[0-9]+$/ && $4~/^[0-9]+$/ { print $1 ":" $3 ":" $4; exit }'); `+
				`if [ -n "$_pw" ]; then _n=${_pw%%%%:*}; _r=${_pw#*:}; _u=${_r%%%%:*}; _g=${_r#*:}; `+
				`else echo "无法解析 nginx 运行用户" >&2; exit 1; fi; `,
			qu,
		)
	} else {
		resolveUser = fmt.Sprintf(
			`_pw=$({ getent passwd %[1]s 2>/dev/null || awk -F: -v k=%[1]s '$1 == k { print; exit }' /etc/passwd 2>/dev/null; } | awk -F: 'NF>=4 && $1!="" && $3~/^[0-9]+$/ && $4~/^[0-9]+$/ { print $1 ":" $3 ":" $4; exit }'); `+
				`if [ -n "$_pw" ]; then _n=${_pw%%%%:*}; _r=${_pw#*:}; _u=${_r%%%%:*}; _g=${_r#*:}; `+
				`elif _n=$(id -nu %[1]s 2>/dev/null) && _u=$(id -u %[1]s 2>/dev/null) && _g=$(id -g %[1]s 2>/dev/null); then :; `+
				`else echo "无法解析 nginx 运行用户" >&2; exit 1; fi; `,
			qu,
		)
	}
	return fmt.Sprintf(
		`{ %s`+
			`if command -v setpriv >/dev/null 2>&1 && setpriv --reuid="$_u" --regid="$_g" --init-groups --inh-caps=-all,+net_bind_service --ambient-caps=+net_bind_service -- true 2>/dev/null; then `+
			`setpriv --reuid="$_u" --regid="$_g" --init-groups --inh-caps=-all,+net_bind_service --ambient-caps=+net_bind_service -- %s; `+
			`elif command -v runuser >/dev/null 2>&1; then runuser -u "$_n" -- %s; `+
			`elif command -v su >/dev/null 2>&1; then su -s /bin/sh "$_n" -c %s; `+
			`else echo "缺少降权工具 setpriv/runuser/su，请安装 util-linux（含 setpriv/runuser）后重试" >&2; exit 1; fi; }`,
		resolveUser, innerCmd, innerCmd, shellQuote(innerCmd),
	), nil
}

// parsePasswdNameForUID 从 getent passwd 或 /etc/passwd 输出中解析指定数字 UID 对应的用户名。
func parsePasswdNameForUID(raw, wantUID string) string {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) >= 4 && fields[2] == wantUID && fields[0] != "" {
			return fields[0]
		}
	}
	return ""
}

// nginxBindPermissionHint 当非 root nginx 降权校验回退至无 ambient caps 路径并因低端口 bind() 返回 13: Permission denied 时，
// 返回明确的可执行排查建议（升级 util-linux >= 2.31 或授予二进制 cap_net_bind_service）。
func nginxBindPermissionHint(userSpec, bin, out string) string {
	u := strings.TrimSpace(userSpec)
	if u == "" || u == "root" || u == "0" {
		return ""
	}
	if !strings.Contains(out, "bind()") || !strings.Contains(out, "(13: Permission denied)") {
		return ""
	}
	target := strings.TrimSpace(bin)
	if target == "" {
		target = "<nginx>"
	}
	return fmt.Sprintf("（提示：若当前系统 util-linux < 2.31 导致降权校验回退后丢失 CAP_NET_BIND_SERVICE，可升级 util-linux >= 2.31，或执行 setcap cap_net_bind_service=+ep %s 后重试）", target)
}

// readSingleProcCmdline 仅读取指定单个 PID 的 /proc/<pid>/cmdline，绝不遍历子进程树，
// 防止非 root worker/子进程通过改写自身 argv[0] 冒充 master 注入 -c/-g 提权。
func readSingleProcCmdline(pid int) []string {
	if pid <= 0 {
		return nil
	}
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil || len(b) == 0 {
		return nil
	}
	parts := bytes.Split(bytes.TrimRight(b, "\x00"), []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, string(p))
	}
	return out
}

type nginxInvocation struct {
	binary    string
	flags     []string
	user      string
	userKnown bool
}

func (n nginxInvocation) command(action string) string {
	cmd := shellQuote(n.binary) + " " + action
	for i := 0; i+1 < len(n.flags); i += 2 {
		cmd += " " + n.flags[i] + " " + shellQuote(n.flags[i+1])
	}
	return cmd
}

func (n nginxInvocation) privilegedCommand(action string) (string, error) {
	return nginxDropPrivCommand(n.user, n.command(action))
}

func (n nginxInvocation) flag(key string) string {
	for i := 0; i+1 < len(n.flags); i += 2 {
		if n.flags[i] == key {
			return n.flags[i+1]
		}
	}
	return ""
}

// nginx 修改进程标题后，整个 master 命令会变成单个 argv，worker 标题不含启动配置。
func nginxProcessArgs(argv []string, binary string) []string {
	if len(argv) == 0 {
		return nil
	}
	if text, ok := strings.CutPrefix(argv[0], "nginx: master process "); ok {
		return nginxTokens(text)
	}
	if strings.HasPrefix(argv[0], "nginx:") {
		return nil
	}
	if argv[0] == binary || filepath.Base(argv[0]) == "nginx" || filepath.Base(argv[0]) == "openresty" {
		return argv // 原始 argv 的参数边界（包含空格的路径等）需要保留。
	}
	return nil
}

func nginxConfigFlags(argv []string) []string {
	var flags []string
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "-g" {
			// master 标题和 systemctl 输出可能不保留 -g 的引号，恢复整段全局指令。
			end := i + 1
			for end < len(argv) {
				next := argv[end]
				if len(next) > 1 && next[0] == '-' && (next[1] >= 'a' && next[1] <= 'z' || next[1] >= 'A' && next[1] <= 'Z') {
					break
				}
				end++
			}
			if end > i+1 {
				flags = append(flags, arg, strings.Join(argv[i+1:end], " "))
			}
			i = end - 1
		} else if arg == "-c" || arg == "-p" || arg == "-e" {
			if i+1 < len(argv) {
				flags = append(flags, arg, argv[i+1])
				i++
			}
		} else if len(arg) > 2 && strings.Contains("cpeg", arg[1:2]) && arg[0] == '-' {
			flags = append(flags, arg[:2], arg[2:])
		}
	}
	return flags
}

func parseSystemctlNginxShow(out string) (execArgs []string, user string, userKnown bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "User="); ok {
			user = strings.TrimSpace(v)
			userKnown = true
			continue
		}
		if strings.HasPrefix(line, "ExecStart=") {
			if _, tail, ok := strings.Cut(line, "argv[]="); ok {
				// systemctl 的结构化属性以「 ; 」分隔字段。这里只取 ExecStart 的 argv。
				command, _, _ := strings.Cut(tail, " ; ")
				execArgs = nginxTokens(command)
			}
		}
	}
	return execArgs, user, userKnown
}

func (a *Agent) nginxConfigInvocation(it proto.Software, in *proto.SoftwareInstance) (nginxInvocation, error) {
	inv := nginxInvocation{binary: it.Path}
	// 1. Ferry 托管实例已有可信 Hosting 记录时，直接使用记录中的 binary/prefix/config，
	// 绝不回退读取 /proc/<pid>/cmdline 中可能被非 root 进程篡改的 -g/-c 参数。
	if in != nil && in.Hosting != nil && in.Hosting.Binary != "" && in.Hosting.Config != "" {
		h := in.Hosting
		inv.binary = h.Binary
		inv.flags = []string{"-p", strings.TrimSuffix(h.Prefix, "/") + "/", "-c", h.Config}
		if !h.System {
			inv.user = strings.TrimSpace(in.User)
			inv.userKnown = inv.user != ""
		} else {
			unit := it.Unit
			if unit == "" {
				unit = in.Unit
			}
			if unit != "" {
				if out, err := a.Sys.Shell("systemctl show -p ExecStart -p User --no-pager "+shellQuote(unit), 5*time.Second); err == nil {
					_, unitUser, known := parseSystemctlNginxShow(out)
					if known {
						inv.user = unitUser
						inv.userKnown = true
					}
				}
			}
		}
		return inv, nil
	}
	if in != nil && strings.TrimSpace(in.User) != "" && strings.TrimSpace(in.User) != "root" && strings.TrimSpace(in.User) != "0" {
		inv.user = strings.TrimSpace(in.User)
		inv.userKnown = true
	}
	var processArgs []string
	// 2. 存在 systemd 单元时优先信任 root 所有的 unit ExecStart 与 User=（即使进程正在运行），
	// 既避免被子进程/非 root 进程伪造 /proc/<pid>/cmdline，也让运行中的非 root systemd nginx 正确获取降权用户。
	if it.Unit != "" {
		if out, err := a.Sys.Shell("systemctl show -p ExecStart -p User --no-pager "+shellQuote(it.Unit), 5*time.Second); err == nil {
			unitArgs, unitUser, known := parseSystemctlNginxShow(out)
			if known && !inv.userKnown {
				inv.user = unitUser
				inv.userKnown = true
			}
			if len(unitArgs) > 0 {
				processArgs = unitArgs
				inv.flags = nginxConfigFlags(processArgs)
				if inv.binary == "" {
					inv.binary = processArgs[0]
				}
			}
		}
	}
	// 3. 无 systemd ExecStart 时才回退读取 /proc：真机模式下仅读 it.PID 自身的 /proc/<pid>/cmdline（严禁扫子进程树）。
	if len(processArgs) == 0 && it.PID > 0 {
		if isRealSystem(a.Sys) {
			if argv := readSingleProcCmdline(it.PID); len(argv) > 0 {
				processArgs = nginxProcessArgs(argv, it.Path)
			}
		} else {
			for _, argv := range a.Sys.ProcArgs(it.PID) {
				args := nginxProcessArgs(argv, it.Path)
				if len(args) == 0 {
					continue
				}
				processArgs = args
				if strings.HasPrefix(argv[0], "nginx: master process ") {
					break
				}
			}
		}
		if len(processArgs) > 0 {
			inv.flags = nginxConfigFlags(processArgs)
			// 不把 /proc/<pid>/cmdline 中可伪造的 processArgs[0] 当作可执行文件，仅信任 it.Path、systemd ExecStart 或 Ferry 托管记录。
		}
	}
	if inv.binary == "" || len(processArgs) == 0 {
		return inv, errors.New("无法确认此 nginx 的启动参数，未使用系统默认配置作为替代")
	}
	return inv, nil
}

// prepareNginxCommand 校验 nginx 可执行文件与运行身份，生成以最小权限执行 -T/-t 的命令。
// 非 root 运行的 Ferry 实例、systemd 单元或独立进程一律经 setpriv/runuser 降权执行；无法确认属主时拒绝以 root 执行。
func (a *Agent) prepareNginxCommand(it proto.Software, in *proto.SoftwareInstance, inv *nginxInvocation, action string) (string, error) {
	if isRealSystem(a.Sys) && it.Container == "" {
		realBin, checkErr := resolveRootOwnedExec(inv.binary)
		if checkErr != nil {
			return "", fmt.Errorf("拒绝以 root 执行不可信的 nginx 程序 %s：%w", inv.binary, checkErr)
		}
		inv.binary = realBin
		u := strings.TrimSpace(inv.user)
		if u == "" || u == "root" || u == "0" {
			if it.PID > 0 && (in == nil || (in.Hosting != nil && in.Hosting.System) || !inv.userKnown) {
				st, stErr := os.ReadFile(filepath.Join("/proc", strconv.Itoa(it.PID), "status"))
				if stErr != nil {
					return "", fmt.Errorf("无法确认 nginx 进程（PID %d）属主，已拒绝以 root 执行 %s", it.PID, action)
				}
				uid, ok := procStatusUID(string(st))
				if !ok {
					return "", fmt.Errorf("无法解析 nginx 进程（PID %d）UID，已拒绝以 root 执行 %s", it.PID, action)
				}
				if uid != 0 {
					inv.user = strconv.Itoa(uid)
					inv.userKnown = true
				}
			} else if !inv.userKnown {
				return "", fmt.Errorf("无法确认 nginx 服务运行用户，已拒绝以 root 执行 %s", action)
			}
		}
	}
	return inv.privilegedCommand(action)
}

func (a *Agent) discoverNginxConfigs(it proto.Software, in *proto.SoftwareInstance, report *proto.SoftwareConfigs, add func(string, string, string, bool)) {
	inv, err := a.nginxConfigInvocation(it, in)
	if err != nil {
		report.Notes = append(report.Notes, err.Error())
		return
	}
	cmd, err := a.prepareNginxCommand(it, in, &inv, "-T")
	if err != nil {
		report.Notes = append(report.Notes, err.Error())
		return
	}
	out, err := a.Sys.Shell(cmd+" 2>&1", 10*time.Second)
	if err == nil {
		first := true
		for _, line := range strings.Split(out, "\n") {
			p, ok := strings.CutPrefix(strings.TrimSpace(line), "# configuration file ")
			if !ok || !strings.HasSuffix(p, ":") {
				continue
			}
			p = strings.TrimSuffix(p, ":")
			label, source := "", "include"
			if first {
				label, source, first = "主配置", "main", false
			}
			add(p, label, source, false)
		}
		if !first {
			return
		}
	}
	// 配置损坏时 -T 不会完整输出。只保留可确认的主配置，不猜测其他实例的目录。
	main := inv.flag("-c")
	if main == "" || !filepath.IsAbs(main) {
		version, versionErr := a.Sys.Shell(shellQuote(inv.binary)+" -V 2>&1", 5*time.Second)
		if versionErr == nil {
			prefix := inv.flag("-p")
			if prefix == "" {
				prefix = nginxBuildArg(version, "prefix", "")
			}
			if main == "" {
				main = nginxBuildArg(version, "conf-path", "")
			}
			if main != "" && !filepath.IsAbs(main) && filepath.IsAbs(prefix) {
				main = filepath.Join(prefix, main)
			}
		}
	}
	if filepath.IsAbs(main) {
		add(filepath.Clean(main), "主配置", "main", false)
	}
	message := "未能读取此 nginx 的完整 include 列表，仅显示可确认的配置文件"
	if err != nil {
		message += fmt.Sprintf("：%v", err)
	}
	report.Notes = append(report.Notes, message)
}
