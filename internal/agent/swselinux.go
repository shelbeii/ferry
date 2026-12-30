package agent

import (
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

// SELinux（RHEL / openEuler 系默认是 Enforcing）：从软件源装的程序（redis-server、mariadbd、postgres、nginx）带着自己的 SELinux 标签，
// 由 systemd 启动后进入受限制的运行域，只能读写打了对应标签的目录、监听对应标签的端口。安装目录在 /opt 或 /home 下时
// 它写不进去，不是默认端口时也监听不了：按模板声明的类型给安装目录、端口加上标签（semanage），卸载、撤销时去掉。
// 官方安装包/自定义程序在 /home 下也会继承 user_home_t，导致 systemd 无法执行程序（203/EXEC）或无法读取 EnvironmentFile（Permission denied）。

var (
	reSELinuxType    = regexp.MustCompile(`^[a-z][a-z0-9_]*_t$`)
	reSELinuxBoolean = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

	// 测试可替换的系统路径
	selinuxEnforcePath = "/sys/fs/selinux/enforce"
	selinuxConfigPath  = "/etc/selinux/config"
	selinuxLSMPath     = "/sys/kernel/security/lsm"
	selinuxMountPath   = "/sys/fs/selinux"
	selinuxAuditLog    = "/var/log/audit/audit.log"
	selinuxOSRelease   = "/etc/os-release"
)

// selinuxEnforcing SELinux 开着并且在拦截（Enforcing）。
func (a *Agent) selinuxEnforcing() bool {
	return a.selinuxRuntime() == "Enforcing"
}

// selinuxRuntime 读取当前运行态 SELinux 模式：Enforcing | Permissive | Disabled | ""。
// 优先读 /sys/fs/selinux/enforce（零子进程开销），文件不存在时回退 getenforce。
func (a *Agent) selinuxRuntime() string {
	return readSELinuxRuntime(func(cmd string, timeout time.Duration) (string, error) {
		if a == nil || a.Sys == nil {
			return "", errors.New("no sys")
		}
		return a.Sys.Shell(cmd, timeout)
	})
}

func readSELinuxRuntime(run func(string, time.Duration) (string, error)) string {
	if b, err := os.ReadFile(selinuxEnforcePath); err == nil {
		switch strings.TrimSpace(string(b)) {
		case "1":
			return "Enforcing"
		case "0":
			return "Permissive"
		}
	}
	if run != nil {
		if out, err := run("getenforce 2>/dev/null", 10*time.Second); err == nil {
			switch strings.ToLower(strings.TrimSpace(out)) {
			case "enforcing":
				return "Enforcing"
			case "permissive":
				return "Permissive"
			case "disabled":
				return "Disabled"
			}
		}
	}
	return ""
}

// parseSELinuxConfig 解析 /etc/selinux/config 中生效的 SELINUX= 配置值（忽略注释行，最后一行生效）。
func parseSELinuxConfig(text string) string {
	mode := ""
	for _, raw := range splitLines(text) {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "SELINUX" {
			continue
		}
		v = strings.ToLower(strings.Trim(strings.TrimSpace(v), `"'`))
		switch v {
		case "enforcing", "permissive", "disabled":
			mode = v
		}
	}
	return mode
}

// computeSELinuxMismatch 判定运行态与持久化配置是否存在重启错配风险。
func computeSELinuxMismatch(runtime, cfg string, lsmActive bool) (bool, string) {
	rt := strings.ToLower(strings.TrimSpace(runtime))
	c := strings.ToLower(strings.TrimSpace(cfg))
	if rt == "" || c == "" || rt == c {
		return false, ""
	}
	switch c {
	case "enforcing":
		if lsmActive {
			return true, "reboot-enforcing"
		}
		return true, "lsm-inactive-enforcing"
	case "permissive":
		if rt == "enforcing" {
			return true, "reboot-permissive"
		}
	case "disabled":
		return true, "reboot-disabled"
	}
	return false, ""
}

// probeSELinux 采集服务器完整的 SELinux 状态（运行态、持久化配置、LSM、semanage、openEuler 严格域标记）。
// 不含 SELinux 的系统（如默认 Ubuntu/Debian）返回 nil。
func (a *Agent) probeSELinux() *proto.SELinuxStatus {
	var run func(string, time.Duration) (string, error)
	if a != nil && a.Sys != nil {
		run = a.Sys.Shell
	}
	return probeSELinuxWith(run, false)
}

func probeSELinuxWith(run func(string, time.Duration) (string, error), includeAVCs bool) *proto.SELinuxStatus {
	rt := readSELinuxRuntime(run)
	cfg := ""
	cfgPath := ""
	if b, err := os.ReadFile(selinuxConfigPath); err == nil {
		cfg = parseSELinuxConfig(string(b))
		cfgPath = selinuxConfigPath
	}
	lsmActive := false
	if _, err := os.Stat(selinuxEnforcePath); err == nil {
		lsmActive = true
	} else if b, err := os.ReadFile(selinuxLSMPath); err == nil {
		for _, tok := range strings.Split(strings.TrimSpace(string(b)), ",") {
			if strings.TrimSpace(tok) == "selinux" {
				lsmActive = true
				break
			}
		}
	} else if rt == "Enforcing" || rt == "Permissive" {
		lsmActive = true
	} else if fi, err := os.Stat(selinuxMountPath); err == nil && fi.IsDir() {
		if ents, err := os.ReadDir(selinuxMountPath); err == nil && len(ents) > 0 {
			lsmActive = true
		}
	}
	if rt == "" && cfg == "" && !lsmActive {
		return nil
	}
	if rt == "" && cfg != "" {
		rt = "Disabled"
	}
	st := &proto.SELinuxStatus{
		Runtime:    rt,
		Config:     cfg,
		ConfigPath: cfgPath,
		LSMActive:  lsmActive,
	}
	st.Mismatch, st.MismatchKind = computeSELinuxMismatch(st.Runtime, st.Config, st.LSMActive)
	if run != nil {
		if _, err := run("command -v semanage >/dev/null 2>&1", 5*time.Second); err == nil {
			st.HasSemanage = true
		}
	}
	if osInfo := readOSInfoFile(selinuxOSRelease); osInfo != nil {
		st.OS = osInfo.Pretty
		if st.OS == "" {
			st.OS = osInfo.ID
		}
		if strings.EqualFold(osInfo.ID, "openEuler") {
			st.StrictInit = true
		}
	}
	if includeAVCs {
		if lines, err := tailFile(selinuxAuditLog, 1000); err == nil {
			st.RecentAVCs = recentAVCDenials(lines, 10)
		}
	}
	return st
}

func readOSInfoFile(path string) *proto.OSInfo {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	info := &proto.OSInfo{}
	for _, raw := range splitLines(string(b)) {
		k, v, ok := strings.Cut(strings.TrimSpace(raw), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			info.ID = v
		case "VERSION_ID":
			info.Version = v
		case "PRETTY_NAME":
			info.Pretty = v
		case "ID_LIKE":
			info.Like = strings.Fields(v)
		}
	}
	if info.ID == "" && info.Pretty == "" {
		return nil
	}
	return info
}

func recentAVCDenials(lines []string, limit int) []string {
	var out []string
	for _, line := range lines {
		if strings.HasPrefix(line, "type=AVC ") && strings.Contains(line, "denied") {
			out = append(out, clipLine(line))
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// needSEManage 工具函数：判断安装计划在当前 Enforcing 环境下是否需要 semanage。
func (a *Agent) needSEManage(pl *proto.SoftwarePlan) bool {
	if pl == nil || !a.selinuxEnforcing() {
		return false
	}
	if se := pl.SELinux; se != nil && (se.Files != "" || se.Port != "" || se.Exec != "") {
		return true
	}
	if strings.HasPrefix(pl.Dir, "/home/") && (len(pl.Env) > 0 || pl.Exec != "") {
		return true
	}
	if len(pl.Env) > 0 && strings.HasPrefix(filepath.ToSlash(a.swEnvPath(pl.Name)), "/home/") {
		return true
	}
	return false
}

// ensureSEManage 确保 semanage 可用；若安装 policycoreutils-python-utils 会顺带升级已有系统包，
// 返回 *pkgChangesError 让上层走 CodeConfirm 弹窗，不再吞掉导致后续隐蔽失败。
func (a *Agent) ensureSEManage(name string, sys *proto.PlanSystem, allowChanges bool, proxyEnv string, targetDesc string) (bool, error) {
	if _, err := a.Sys.Shell("command -v semanage", 10*time.Second); err == nil {
		return true, nil
	}
	if sys != nil && sys.Bundle != "" {
		a.warn(proto.EvWarn, name, "离线安装缺少 semanage，请将 SELinux 标签工具加入离线软件包")
		return false, nil
	}
	a.info(proto.EvSoftware, name, "SELinux 开着：安装设置标签用的 semanage")
	allow := allowChanges || (sys != nil && sys.AllowChanges)
	tools := &proto.PlanSystem{
		DNF:          []string{"policycoreutils-python-utils|policycoreutils-python"},
		APT:          []string{"policycoreutils-python-utils"},
		AllowChanges: allow,
	}
	if _, err := a.systemInstall(name, tools, proxyEnv, true); err != nil {
		var pc *pkgChangesError
		if errors.As(err, &pc) {
			return false, err
		}
		a.warn(proto.EvWarn, name, "装不上 semanage（%v）：没有给 %s 设置 SELinux 标签，服务可能起不来", err, targetDesc)
		return false, nil
	}
	if _, err := a.Sys.Shell("command -v semanage", 10*time.Second); err != nil {
		a.warn(proto.EvWarn, name, "服务器上没有 semanage：没有给 %s 设置 SELinux 标签，服务可能起不来", targetDesc)
		return false, nil
	}
	return true, nil
}

// swSELinux 给安装目录、启动程序、环境文件、端口加上 SELinux 标签；返回加上了的（写进安装记录，卸载时去掉）。
// 仅当安装 semanage 会触发系统包升级（*pkgChangesError）时返回 error 以便上层弹出确认框；其余做不到时只提示。
func (a *Agent) swSELinux(pl *proto.SoftwarePlan) (*proto.SwSELinux, error) {
	if !a.selinuxEnforcing() {
		return nil, nil
	}
	se := pl.SELinux
	hasTemplateRules := se != nil && (se.Files != "" || se.Port != "" || se.Exec != "")

	// 探测安装目录内是否隐式需要为 /home 等受限目录下的启动程序或 ferry.env 打标签
	autoExec := ""
	if (se == nil || se.Exec == "") && pl.Exec != "" {
		executable := commandExecutable(sdSplit(pl.Exec))
		targetExec := executable
		if resolved, err := filepath.EvalSymlinks(executable); err == nil && resolved != "" {
			targetExec = resolved
		}
		if inDir(pl.Dir, targetExec) && a.hasSELinuxType(targetExec, "user_home_t") {
			autoExec = targetExec
		}
	}
	autoEnv := ""
	if len(pl.Env) > 0 {
		envPath := filepath.ToSlash(a.swEnvPath(pl.Name))
		if a.hasSELinuxType(envPath, "user_home_t") {
			autoEnv = envPath
		}
	}
	if !hasTemplateRules && autoExec == "" && autoEnv == "" {
		return nil, nil
	}

	ok, err := a.ensureSEManage(pl.Name, pl.System, pl.AllowChanges, proxyEnvPrefix(pl), pl.Dir)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}

	done := &proto.SwSELinux{}
	if se != nil && se.Exec != "" {
		executable := commandExecutable(sdSplit(pl.Exec))
		if resolved, err := filepath.EvalSymlinks(executable); err == nil && inDir(pl.Dir, resolved) && !a.hasSELinuxType(resolved, se.Exec) {
			if added, _ := a.applySELinuxFileRule(pl.Name, resolved, se.Exec, false, "启动程序"); added {
				done.ExecPath = resolved
			}
		}
	} else if autoExec != "" {
		if added, err := a.applySELinuxFileRule(pl.Name, autoExec, "bin_t", false, "启动程序"); added {
			done.ExecPath = autoExec
			if err == nil {
				a.info(proto.EvSoftware, pl.Name, "SELinux 开着：给 %s 加上标签 bin_t（避免 systemd 报 203/EXEC）", autoExec)
			}
		}
	}

	if autoEnv != "" {
		if added, err := a.applySELinuxFileRule(pl.Name, autoEnv, "etc_t", false, "环境变量文件"); added {
			done.EnvPath = autoEnv
			if err == nil {
				a.info(proto.EvSoftware, pl.Name, "SELinux 开着：给 %s 加上标签 etc_t（systemd 才能读取环境文件）", autoEnv)
			}
		}
	}

	if se != nil && se.Files != "" {
		spec := shellQuote(regexp.QuoteMeta(pl.Dir) + "(/.*)?")
		cmd := fmt.Sprintf("semanage fcontext -a -t %s %s 2>&1 || semanage fcontext -m -t %s %s 2>&1", se.Files, spec, se.Files, spec)
		if out, err := a.Sys.Shell(cmd, 2*time.Minute); err != nil {
			a.warn(proto.EvWarn, pl.Name, "给 %s 设置 SELinux 标签 %s 失败：%v %s", pl.Dir, se.Files, err, strings.TrimSpace(out))
		} else {
			a.Sys.Shell("restorecon -R "+shellQuote(pl.Dir)+" 2>&1", 5*time.Minute)
			done.Files = pl.Dir
			a.info(proto.EvSoftware, pl.Name, "SELinux 开着：给 %s 加上标签 %s（程序才能读写）", pl.Dir, se.Files)
		}
	}
	if se != nil && se.Port != "" {
		list, _ := a.Sys.Shell("semanage port -l 2>/dev/null", 2*time.Minute)
		for _, p := range pl.Ports {
			types, exact := portTypes(list, "tcp", p)
			if contains(types, se.Port) {
				continue // 本来就是（如 6379 是 redis_port_t）
			}
			op := "-a" // 落在范围里（如 unreserved_port_t 1024-32767）时单独加上
			if exact {
				op = "-m" // 这个端口单独定义成了别的类型：改成这个软件的
			}
			cmd := fmt.Sprintf("semanage port %s -t %s -p tcp %d 2>&1", op, se.Port, p)
			if out, err := a.Sys.Shell(cmd, 2*time.Minute); err != nil {
				a.warn(proto.EvWarn, pl.Name, "给端口 %d 设置 SELinux 标签 %s 失败：%v %s", p, se.Port, err, strings.TrimSpace(out))
				continue
			}
			done.Ports = append(done.Ports, p)
			a.info(proto.EvSoftware, pl.Name, "SELinux 开着：给端口 %d 加上标签 %s（程序才能监听）", p, se.Port)
		}
	}
	if done.Files == "" && done.ExecPath == "" && done.EnvPath == "" && len(done.Ports) == 0 {
		return nil, nil
	}
	return done, nil
}

// applySELinuxFileRule 登记 semanage fcontext 并立即执行 restorecon 应用磁盘上下文。
// 返回值 fcontextAdded 表示是否已登记 fcontext（便于卸载/回滚清理），err 在任一步骤（含 restorecon）失败时均非空。
func (a *Agent) applySELinuxFileRule(name, path, selType string, recursive bool, label string) (fcontextAdded bool, err error) {
	pattern := regexp.QuoteMeta(path)
	if recursive {
		pattern += "(/.*)?"
	}
	spec := shellQuote(pattern)
	cmd := fmt.Sprintf("semanage fcontext -a -t %s %s 2>&1 || semanage fcontext -m -t %s %s 2>&1", selType, spec, selType, spec)
	if out, serr := a.Sys.Shell(cmd, 2*time.Minute); serr != nil {
		msg := strings.TrimSpace(out)
		a.warn(proto.EvWarn, name, "无法为%s %s 添加 SELinux 标签 %s：%v %s", label, path, selType, serr, msg)
		if msg != "" {
			return false, fmt.Errorf("%w (%s)", serr, msg)
		}
		return false, serr
	}
	rcmd := "restorecon "
	if recursive {
		rcmd = "restorecon -R "
	}
	if out, rerr := a.Sys.Shell(rcmd+shellQuote(path)+" 2>&1", 2*time.Minute); rerr != nil {
		msg := strings.TrimSpace(out)
		a.warn(proto.EvWarn, name, "应用%s SELinux 标签失败（restorecon 失败）：%v %s", label, rerr, msg)
		if msg != "" {
			return true, fmt.Errorf("restorecon 失败：%w (%s)", rerr, msg)
		}
		return true, fmt.Errorf("restorecon 失败：%w", rerr)
	}
	return true, nil
}

// restoreSELinuxLabels 升级替换程序后重新应用已登记的 SELinux 上下文，避免新解压文件丢失标签。
func (a *Agent) restoreSELinuxLabels(in *proto.SoftwareInstance) {
	if in == nil || in.SELinux == nil || !a.selinuxEnforcing() {
		return
	}
	se := in.SELinux
	if se.Files != "" {
		if _, err := a.Sys.Shell("restorecon -R "+shellQuote(se.Files)+" 2>&1", 5*time.Minute); err != nil {
			a.warn(proto.EvWarn, in.Name, "升级后恢复 %s 的 SELinux 标签失败：%v", se.Files, err)
		}
	}
	if se.ExecPath != "" {
		if _, err := a.Sys.Shell("restorecon "+shellQuote(se.ExecPath)+" 2>&1", time.Minute); err != nil {
			a.warn(proto.EvWarn, in.Name, "升级后恢复启动程序 %s 的 SELinux 标签失败：%v", se.ExecPath, err)
		}
	}
	if se.EnvPath != "" {
		if _, err := a.Sys.Shell("restorecon "+shellQuote(se.EnvPath)+" 2>&1", time.Minute); err != nil {
			a.warn(proto.EvWarn, in.Name, "升级后恢复环境文件 %s 的 SELinux 标签失败：%v", se.EnvPath, err)
		}
	}
}

// undoSELinux 去掉安装时加上的标签（卸载、撤销安装时）。
func (a *Agent) undoSELinux(name string, se *proto.SwSELinux) {
	if se == nil {
		return
	}
	if se.ExecPath != "" {
		if _, err := a.Sys.Shell("semanage fcontext -d "+shellQuote(regexp.QuoteMeta(se.ExecPath))+" 2>&1", 2*time.Minute); err != nil {
			a.warn(proto.EvWarn, name, "移除启动程序 SELinux 标签规则失败：%v", err)
		}
	}
	if se.EnvPath != "" {
		if _, err := a.Sys.Shell("semanage fcontext -d "+shellQuote(regexp.QuoteMeta(se.EnvPath))+" 2>&1", 2*time.Minute); err != nil {
			a.warn(proto.EvWarn, name, "移除环境文件 SELinux 标签规则失败：%v", err)
		}
	}
	if se.Files != "" {
		if out, err := a.Sys.Shell("semanage fcontext -d "+shellQuote(regexp.QuoteMeta(se.Files)+"(/.*)?")+" 2>&1", 2*time.Minute); err != nil {
			a.warn(proto.EvWarn, name, "去掉 %s 的 SELinux 标签失败：%v %s", se.Files, err, strings.TrimSpace(out))
		}
	}
	for _, p := range se.Ports {
		if out, err := a.Sys.Shell(fmt.Sprintf("semanage port -d -p tcp %d 2>&1", p), 2*time.Minute); err != nil {
			a.warn(proto.EvWarn, name, "去掉端口 %d 的 SELinux 标签失败：%v %s", p, err, strings.TrimSpace(out))
		}
	}
}

// portTypes semanage port -l 里包含这个端口的类型（单个端口或范围）；exact：有类型单独定义了这个端口。
func portTypes(list, proto string, port int) (out []string, exact bool) {
	for _, l := range splitLines(list) {
		f := strings.Fields(l)
		if len(f) < 3 || f[1] != proto {
			continue
		}
		for _, item := range strings.Split(strings.Join(f[2:], ""), ",") {
			lo, hi, isRange := strings.Cut(item, "-")
			a, err1 := strconv.Atoi(lo)
			b, err2 := strconv.Atoi(hi)
			if !isRange {
				b, err2 = a, err1
			}
			if err1 == nil && err2 == nil && a <= port && port <= b {
				out = append(out, f[0])
				exact = exact || !isRange
				break
			}
		}
	}
	return out, exact
}

// selinuxHint 服务起不来、SELinux 又开着时的提示。
func (a *Agent) selinuxHint(name string) {
	if a.selinuxEnforcing() {
		a.warn(proto.EvWarn, name, "这台服务器的 SELinux 开着（Enforcing），服务可能被它拦截了：用 ausearch -m avc -ts recent 查看被拦截的操作")
	}
}

func (a *Agent) hasSELinuxType(path, expected string) bool {
	out, err := a.Sys.Shell("ls -Zd -- "+shellQuote(path)+" 2>/dev/null", 10*time.Second)
	fields := strings.Fields(out)
	return err == nil && len(fields) > 0 && strings.Contains(fields[0], ":"+expected+":")
}

var (
	auditStamp = regexp.MustCompile(`audit\(([0-9]+)\.`)
	reAVCDest  = regexp.MustCompile(`\bdest=(\d+)\b`)
	reBindPort = regexp.MustCompile(`:(\d+)\s+failed\s+\(13:\s*Permission denied\)`)
	reExecHome = regexp.MustCompile(`^/home/`)
)

func softwareAVC(lines []string, executable string, since time.Time) []string {
	return matchAVCDenials(lines, executable, nil, "", since)
}

func commMatchesBase(line, base string) bool {
	if base == "" {
		return false
	}
	// Linux 内核 TASK_COMM_LEN 为 16 字节（含 NUL），comm 最多 15 字节；systemd exec 前会用括号包裹 "(<name>)" 并截断到 15 字节
	cands := []string{base, "(" + base + ")"}
	if len(base) > 15 {
		cands = append(cands, base[:15])
	}
	if len(base)+2 > 15 {
		cands = append(cands, ("(" + base + ")")[:15])
	}
	for _, c := range cands {
		if strings.Contains(line, `comm="`+c+`"`) {
			return true
		}
	}
	return false
}

func matchAVCDenials(lines []string, executable string, envFiles []string, dir string, since time.Time) []string {
	var out []string
	base := ""
	if executable != "" {
		base = filepath.Base(executable)
	}
	var envBases []string
	for _, ef := range envFiles {
		if ef != "" {
			envBases = append(envBases, filepath.Base(ef))
		}
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "type=AVC ") || !strings.Contains(line, "denied") || !strings.Contains(line, "permissive=0") {
			continue
		}
		stamp := auditStamp.FindStringSubmatch(line)
		if stamp == nil {
			continue
		}
		seconds, _ := strconv.ParseInt(stamp[1], 10, 64)
		if seconds < since.Unix() {
			continue
		}
		matched := false
		if base != "" && (commMatchesBase(line, base) || strings.Contains(line, `name="`+base+`"`)) {
			matched = true
		}
		// systemd 自身读取 EnvironmentFile 或 exec 失败时，comm 通常是 systemd / (systemd)
		if !matched && (strings.Contains(line, `comm="systemd"`) || strings.Contains(line, `comm="(systemd)"`)) {
			for _, eb := range envBases {
				if strings.Contains(line, `name="`+eb+`"`) {
					matched = true
					break
				}
			}
			if !matched && base != "" && strings.Contains(line, `name="`+base+`"`) {
				matched = true
			} else if !matched && dir != "" && strings.Contains(line, `tcontext=`) && strings.Contains(line, `:user_home_t:`) && strings.HasPrefix(dir, "/home/") {
				matched = true
			}
		}
		if !matched && dir != "" && strings.Contains(line, dir) {
			matched = true
		}
		if matched {
			out = append(out, line)
		}
	}
	return out
}

type selinuxDiagInput struct {
	Operation  string
	Subject    string
	Unit       string
	Dir        string
	Exec       string
	EnvFile    string
	EnvFiles   []string
	Ports      []int
	PlanTypes  *proto.PlanSELinux
	Journal    []string
	Since      time.Time
	ForceCause string // 非空时直接构造（如 checkSoftwareExec 缺标签）
	ForceMsg   string
}

func collectEnvFiles(single string, list []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(strings.TrimPrefix(p, "-"))
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(single)
	for _, p := range list {
		add(p)
	}
	return out
}

func allUnitValues(text, key string) []string {
	var out []string
	for _, raw := range splitLines(text) {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) == key {
			if val := strings.TrimSpace(v); val != "" {
				out = append(out, val)
			}
		}
	}
	return out
}

// detectSELinuxBlock 结合运行态、journald 信号和 audit.log AVC 拒绝日志判断失败是否由 SELinux 引起。
// 仅在 SELinux=Enforcing 且命中明确证据时返回非 nil，避免把数据库连接失败等业务错误误判成 SELinux 阻碍。
func (a *Agent) detectSELinuxBlock(in selinuxDiagInput) *proto.SELinuxBlock {
	st := a.probeSELinux()
	if st == nil || st.Runtime != "Enforcing" {
		return nil
	}
	executable := commandExecutable(sdSplit(in.Exec))
	if resolved, err := filepath.EvalSymlinks(executable); err == nil && resolved != "" {
		executable = resolved
	}
	since := in.Since
	if since.IsZero() {
		if t, ok := a.waitStart[in.Unit]; ok {
			since = t.Add(-3 * time.Second)
		} else {
			since = a.Sys.Now().Add(-time.Minute)
		}
	}
	journal := in.Journal
	if len(journal) == 0 && in.Unit != "" {
		journal = a.Sys.Journal(in.Unit, 80, since)
	}
	envFiles := collectEnvFiles(in.EnvFile, in.EnvFiles)
	var denials []string
	if lines, err := tailFile(selinuxAuditLog, 2000); err == nil {
		denials = matchAVCDenials(lines, executable, envFiles, in.Dir, since)
	}

	hasJ := func(substr string) bool {
		for _, l := range journal {
			if strings.Contains(l, substr) {
				return true
			}
		}
		return false
	}
	hasJCI := func(substr string) bool {
		low := strings.ToLower(substr)
		for _, l := range journal {
			if strings.Contains(strings.ToLower(l), low) {
				return true
			}
		}
		return false
	}

	cause := in.ForceCause
	summary := in.ForceMsg
	props := UnitProps{}
	if in.Unit != "" {
		props = a.Sys.UnitProps(in.Unit)
	}

	envPermDenied := hasJ("Failed to load environment files") && hasJCI("permission denied")
	spawnPermDenied := hasJ("Failed to spawn 'start' task") && hasJCI("permission denied")
	execDenied := props.ExecMainStatus == 203 || hasJ("203/EXEC")
	bindDenied := false
	var deniedPorts []int
	for _, l := range journal {
		if m := reBindPort.FindStringSubmatch(l); m != nil {
			bindDenied = true
			if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
				deniedPorts = append(deniedPorts, p)
			}
		}
	}
	avcNameBind := false
	avcNameConnect := false
	avcExecMem := false
	avcUserHome := false
	for _, d := range denials {
		if strings.Contains(d, "name_bind") {
			avcNameBind = true
			if m := reAVCDest.FindStringSubmatch(d); m != nil {
				if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
					deniedPorts = append(deniedPorts, p)
				}
			}
		}
		if strings.Contains(d, "name_connect") {
			avcNameConnect = true
		}
		if strings.Contains(d, "execmem") {
			avcExecMem = true
		}
		if strings.Contains(d, ":user_home_t:") {
			avcUserHome = true
		}
	}

	if cause == "" {
		switch {
		case envPermDenied:
			cause = "env-file-denied"
			if len(envFiles) > 0 {
				summary = fmt.Sprintf("SELinux 拦截了 systemd 读取环境变量文件 %s（Permission denied）", strings.Join(envFiles, "、"))
			} else {
				summary = "SELinux 拦截了 systemd 读取服务的环境变量文件（Permission denied）"
			}
		case execDenied:
			cause = "exec-denied"
			if executable != "" {
				summary = fmt.Sprintf("SELinux 拦截了 systemd 执行启动程序 %s（203/EXEC）", executable)
			} else {
				summary = "SELinux 拦截了服务启动程序执行（203/EXEC）"
			}
		case bindDenied || avcNameBind:
			cause = "port-denied"
			summary = "SELinux 拦截了服务监听端口（Permission denied）"
		case spawnPermDenied:
			cause = "dir-denied"
			summary = "SELinux 拦截了 systemd 启动该服务（Permission denied）"
		case len(denials) > 0:
			cause = "runtime-avc"
			summary = "SELinux 拦截了服务运行时的文件或网络访问（见 AVC 审计记录）"
		default:
			return nil
		}
	}

	fix := &proto.SELinuxFixSpec{}
	if (cause == "exec-denied" || cause == "missing-label") && executable != "" && (in.Dir == "" || inDir(in.Dir, executable)) {
		fix.ExecPaths = append(fix.ExecPaths, executable)
	}
	if cause == "env-file-denied" && len(envFiles) > 0 {
		fix.EnvPaths = append(fix.EnvPaths, envFiles...)
	}
	if in.PlanTypes != nil {
		if in.PlanTypes.Files != "" && in.Dir != "" {
			fix.FileDirs = append(fix.FileDirs, proto.SELinuxDirRule{Path: in.Dir, Type: in.PlanTypes.Files})
		}
		if in.PlanTypes.Port != "" {
			ports := deniedPorts
			if len(ports) == 0 {
				ports = in.Ports
			}
			seen := map[int]bool{}
			for _, p := range ports {
				if p > 0 && !seen[p] {
					seen[p] = true
					fix.Ports = append(fix.Ports, proto.SELinuxPortRule{Port: p, Proto: "tcp", Type: in.PlanTypes.Port})
				}
			}
		}
	}
	if avcNameConnect {
		for _, d := range denials {
			if strings.Contains(d, ":httpd_t:") {
				fix.Booleans = append(fix.Booleans, "httpd_can_network_connect")
				break
			}
		}
	}
	if fix.Empty() {
		fix = nil
	}

	recommend := "permissive"
	inHome := reExecHome.MatchString(in.Dir) || reExecHome.MatchString(executable)
	for _, ef := range envFiles {
		if reExecHome.MatchString(ef) {
			inHome = true
			break
		}
	}
	if !st.StrictInit && fix != nil && !avcExecMem && !(avcNameConnect && !contains(fix.Booleans, "httpd_can_network_connect")) {
		recommend = "apply-fix"
	}
	if st.StrictInit && (inHome || avcUserHome || avcExecMem || avcNameConnect) {
		recommend = "permissive"
	}

	samples := denials
	if len(samples) > 5 {
		samples = samples[len(samples)-5:]
	}
	for i := range samples {
		samples[i] = clipLine(samples[i])
	}

	block := &proto.SELinuxBlock{
		Operation:  in.Operation,
		Subject:    in.Subject,
		Unit:       in.Unit,
		Dir:        in.Dir,
		Cause:      cause,
		Summary:    summary,
		AVCSamples: samples,
		Status:     *st,
		Fix:        fix,
		Recommend:  recommend,
	}
	a.lastSELinux = block
	for _, line := range samples {
		a.fail(proto.EvDiag, in.Subject, "SELinux 拒绝记录：%s", line)
	}
	if summary != "" {
		a.warn(proto.EvWarn, in.Subject, "%s", summary)
	}
	return block
}

func (a *Agent) softwareSELinuxDiag(pl *proto.SoftwarePlan, unit string) *proto.SELinuxBlock {
	envFile := ""
	if len(pl.Env) > 0 {
		envFile = filepath.ToSlash(a.swEnvPath(pl.Name))
	}
	return a.detectSELinuxBlock(selinuxDiagInput{
		Operation: "swinstall",
		Subject:   pl.Name,
		Unit:      unit,
		Dir:       pl.Dir,
		Exec:      pl.Exec,
		EnvFile:   envFile,
		Ports:     pl.Ports,
		PlanTypes: pl.SELinux,
	})
}

func (a *Agent) instSELinuxDiag(op string, in *proto.SoftwareInstance) *proto.SELinuxBlock {
	if in == nil {
		return nil
	}
	unitText := ""
	if b, err := os.ReadFile(a.unitPath(in.Unit)); err == nil {
		unitText = string(b)
	}
	envFiles := allUnitValues(unitText, "EnvironmentFile")
	if len(envFiles) == 0 {
		if p := a.swEnvPath(in.Name); exists(p) {
			envFiles = []string{filepath.ToSlash(p)}
		} else if _, err := os.Stat(swEnvFile(in.Dir)); err == nil {
			envFiles = []string{swEnvFile(in.Dir)}
		}
	}
	var planTypes *proto.PlanSELinux
	if in.SELinux != nil {
		planTypes = in.SELinux.Types
	}
	return a.detectSELinuxBlock(selinuxDiagInput{
		Operation: op,
		Subject:   in.Name,
		Unit:      in.Unit,
		Dir:       in.Dir,
		Exec:      lastUnitValue(unitText, "ExecStart"),
		EnvFiles:  envFiles,
		Ports:     in.AllPorts,
		PlanTypes: planTypes,
	})
}

func (a *Agent) appSELinuxDiag(op string, s *proto.AppSpec, unit string) *proto.SELinuxBlock {
	if s == nil {
		return nil
	}
	unitText := s.UnitText
	if unitText == "" && unit != "" {
		if b, err := os.ReadFile(a.unitPath(unit)); err == nil {
			unitText = string(b)
		}
	}
	return a.detectSELinuxBlock(selinuxDiagInput{
		Operation: op,
		Subject:   s.Name,
		Unit:      unit,
		Dir:       a.appDir(s.Name),
		Exec:      lastUnitValue(unitText, "ExecStart"),
		EnvFiles:  allUnitValues(unitText, "EnvironmentFile"),
	})
}

func (a *Agent) unitSELinuxDiag(op, unit string) *proto.SELinuxBlock {
	if unit == "" {
		return nil
	}
	unitText := ""
	if b, err := os.ReadFile(a.unitPath(unit)); err == nil {
		unitText = string(b)
	}
	execStart := lastUnitValue(unitText, "ExecStart")
	if execStart == "" {
		execStart = a.Sys.UnitProps(unit).ExecStart
	}
	return a.detectSELinuxBlock(selinuxDiagInput{
		Operation: op,
		Subject:   unit,
		Unit:      unit,
		Dir:       lastUnitValue(unitText, "WorkingDirectory"),
		Exec:      execStart,
		EnvFiles:  allUnitValues(unitText, "EnvironmentFile"),
	})
}
