package agent

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// selinuxCmd 处理 agent selinux 命令：查看状态、切换模式、同步重启配置、补齐精细策略。
func (a *Agent) selinuxCmd() int {
	req := a.req.SELinux
	if req == nil || req.Action == "" || req.Action == "status" {
		includeAVCs := req != nil && req.IncludeAVCs
		st := probeSELinuxWith(a.Sys.Shell, includeAVCs)
		if st == nil {
			return a.result(proto.CodeOK, "", &proto.SELinuxStatus{})
		}
		return a.result(proto.CodeOK, "", st)
	}

	switch req.Action {
	case "set-mode":
		return a.selinuxSetMode(req.Mode, req.Persist)
	case "sync-config":
		return a.selinuxSyncConfig()
	case "apply-fix":
		return a.selinuxApplyFix(req.Fix)
	default:
		return a.result(proto.CodeBadInput, "未知 SELinux 操作："+req.Action, nil)
	}
}

func (a *Agent) selinuxSetMode(mode string, persist bool) int {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "permissive" && mode != "enforcing" {
		return a.result(proto.CodeBadInput, "SELinux 模式只能设为 permissive 或 enforcing", nil)
	}
	before := a.probeSELinux()
	if before == nil {
		return a.result(proto.CodeFailed, "这台服务器未启用或未安装 SELinux", nil)
	}
	if before.Runtime == "Disabled" || !before.LSMActive {
		return a.result(proto.CodeFailed, "当前内核未激活 SELinux（运行态为 Disabled），无法在不重启的情况下热切换到 "+mode, nil)
	}

	var backupPath string
	if persist {
		bp, err := updateSELinuxConfigFile(selinuxConfigPath, mode, a.Sys.Now())
		if err != nil {
			return a.result(proto.CodeFailed, "更新 SELinux 配置文件失败："+err.Error(), nil)
		}
		backupPath = bp
		a.info(proto.EvInfo, "selinux", "已更新 %s 为 SELINUX=%s（原文件备份：%s）", selinuxConfigPath, mode, backupPath)
	}

	enforceVal := "0"
	if mode == "enforcing" {
		enforceVal = "1"
	}
	if out, err := a.Sys.Shell("setenforce "+enforceVal+" 2>&1", 15*time.Second); err != nil {
		if backupPath != "" {
			if orig, rerr := os.ReadFile(backupPath); rerr == nil {
				targetPath := selinuxConfigPath
				if realPath, rperr := filepath.EvalSymlinks(selinuxConfigPath); rperr == nil && realPath != "" {
					targetPath = realPath
				}
				perm := os.FileMode(0o644)
				if st, serr := os.Stat(targetPath); serr == nil {
					perm = st.Mode().Perm()
				}
				_ = writeFileAtomic(targetPath, orig, perm)
			}
		}
		return a.result(proto.CodeFailed, fmt.Sprintf("执行 setenforce %s 失败：%v %s", enforceVal, err, strings.TrimSpace(out)), nil)
	}
	a.info(proto.EvInfo, "selinux", "已执行 setenforce %s（当前运行态已切换为 %s）", enforceVal, mode)

	after := a.probeSELinux()
	if after == nil {
		after = &proto.SELinuxStatus{}
	}
	after.BackupPath = backupPath
	return a.result(proto.CodeOK, "", after)
}

func (a *Agent) selinuxSyncConfig() int {
	before := a.probeSELinux()
	if before == nil || before.ConfigPath == "" {
		return a.result(proto.CodeFailed, "服务器上没有可同步的 "+selinuxConfigPath, nil)
	}
	targetMode := strings.ToLower(strings.TrimSpace(before.Runtime))
	if targetMode != "enforcing" && targetMode != "permissive" && targetMode != "disabled" {
		return a.result(proto.CodeFailed, "无法识别当前 SELinux 运行态："+before.Runtime, nil)
	}
	backupPath, err := updateSELinuxConfigFile(selinuxConfigPath, targetMode, a.Sys.Now())
	if err != nil {
		return a.result(proto.CodeFailed, "更新 SELinux 配置文件失败："+err.Error(), nil)
	}
	a.info(proto.EvInfo, "selinux", "已将 %s 同步为 SELINUX=%s（原文件备份：%s）", selinuxConfigPath, targetMode, backupPath)
	after := a.probeSELinux()
	if after == nil {
		after = &proto.SELinuxStatus{}
	}
	after.BackupPath = backupPath
	return a.result(proto.CodeOK, "", after)
}

func (a *Agent) selinuxApplyFix(fix *proto.SELinuxFixSpec) int {
	if fix == nil || fix.Empty() {
		return a.result(proto.CodeBadInput, "没有需要应用的 SELinux 策略项", nil)
	}
	if err := validateSELinuxFix(fix); err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	before := a.probeSELinux()
	if before == nil || before.Runtime != "Enforcing" {
		return a.result(proto.CodeOK, "SELinux 未处于 Enforcing，无需补齐策略", before)
	}

	needSemanage := len(fix.ExecPaths) > 0 || len(fix.EnvPaths) > 0 || len(fix.FileDirs) > 0 || len(fix.Ports) > 0
	if needSemanage {
		sys := &proto.PlanSystem{AllowChanges: fix.AllowPkgChanges}
		ok, err := a.ensureSEManage("selinux", sys, fix.AllowPkgChanges, "", "SELinux 策略")
		if err != nil {
			var pc *pkgChangesError
			if errors.As(err, &pc) {
				a.warn(proto.EvWarn, "selinux", "%v", err)
				return a.result(proto.CodeConfirm, err.Error(), proto.SwChanges{Packages: pc.pkgs, Changes: pc.changes})
			}
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		if !ok {
			return a.result(proto.CodeFailed, "服务器上缺少 semanage 且未能自动安装，无法添加 SELinux 策略规则", nil)
		}
	}

	for _, p := range fix.ExecPaths {
		target := p
		if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != "" {
			target = resolved
		}
		if !a.applySELinuxFileRule("selinux", target, "bin_t", false, "启动程序") {
			return a.result(proto.CodeFailed, "为启动程序设置 bin_t 失败："+target, nil)
		}
		a.info(proto.EvInfo, "selinux", "已为 %s 设置 bin_t 标签", target)
	}
	for _, p := range fix.EnvPaths {
		if !a.applySELinuxFileRule("selinux", p, "etc_t", false, "环境变量文件") {
			return a.result(proto.CodeFailed, "为环境变量文件设置 etc_t 失败："+p, nil)
		}
		a.info(proto.EvInfo, "selinux", "已为 %s 设置 etc_t 标签", p)
	}
	for _, d := range fix.FileDirs {
		if !a.applySELinuxFileRule("selinux", d.Path, d.Type, true, "目录") {
			return a.result(proto.CodeFailed, fmt.Sprintf("为目录 %s 设置 %s 失败", d.Path, d.Type), nil)
		}
		a.info(proto.EvInfo, "selinux", "已为目录 %s 设置 %s 标签", d.Path, d.Type)
	}
	if len(fix.Ports) > 0 {
		list, _ := a.Sys.Shell("semanage port -l 2>/dev/null", 2*time.Minute)
		for _, pr := range fix.Ports {
			protoName := pr.Proto
			if protoName == "" {
				protoName = "tcp"
			}
			types, exact := portTypes(list, protoName, pr.Port)
			if contains(types, pr.Type) {
				continue
			}
			op := "-a"
			if exact {
				op = "-m"
			}
			cmd := fmt.Sprintf("semanage port %s -t %s -p %s %d 2>&1", op, pr.Type, protoName, pr.Port)
			if out, err := a.Sys.Shell(cmd, 2*time.Minute); err != nil {
				return a.result(proto.CodeFailed, fmt.Sprintf("给端口 %d/%s 设置 %s 失败：%v %s", pr.Port, protoName, pr.Type, err, strings.TrimSpace(out)), nil)
			}
			a.info(proto.EvInfo, "selinux", "已为端口 %d/%s 设置 %s 标签", pr.Port, protoName, pr.Type)
		}
	}
	for _, b := range fix.Booleans {
		cmd := fmt.Sprintf("setsebool -P %s 1 2>&1", b)
		if out, err := a.Sys.Shell(cmd, 2*time.Minute); err != nil {
			return a.result(proto.CodeFailed, fmt.Sprintf("开启 SELinux 布尔项 %s 失败：%v %s", b, err, strings.TrimSpace(out)), nil)
		}
		a.info(proto.EvInfo, "selinux", "已持久化开启布尔项 %s", b)
	}

	after := a.probeSELinux()
	if after == nil {
		after = &proto.SELinuxStatus{}
	}
	return a.result(proto.CodeOK, "", after)
}

func validateSELinuxFix(fix *proto.SELinuxFixSpec) error {
	checkAbs := func(p, label string) error {
		if p == "" || !path.IsAbs(p) || path.Clean(p) != p || strings.ContainsAny(p, "\n\r\\") {
			return fmt.Errorf("%s路径无效：%q", label, p)
		}
		if p == "/" {
			return fmt.Errorf("%s路径不能是根目录", label)
		}
		return nil
	}
	for _, p := range fix.ExecPaths {
		if err := checkAbs(p, "启动程序"); err != nil {
			return err
		}
	}
	for _, p := range fix.EnvPaths {
		if err := checkAbs(p, "环境变量文件"); err != nil {
			return err
		}
	}
	for _, d := range fix.FileDirs {
		if err := checkAbs(d.Path, "目录"); err != nil {
			return err
		}
		if !reSELinuxType.MatchString(d.Type) {
			return fmt.Errorf("SELinux 类型无效：%q", d.Type)
		}
	}
	for _, pr := range fix.Ports {
		if pr.Port < 1 || pr.Port > 65535 {
			return fmt.Errorf("端口无效：%d", pr.Port)
		}
		if pr.Proto != "" && pr.Proto != "tcp" && pr.Proto != "udp" {
			return fmt.Errorf("端口协议无效：%q", pr.Proto)
		}
		if !reSELinuxType.MatchString(pr.Type) {
			return fmt.Errorf("SELinux 端口类型无效：%q", pr.Type)
		}
	}
	for _, b := range fix.Booleans {
		if !reSELinuxBoolean.MatchString(b) {
			return fmt.Errorf("SELinux 布尔项无效：%q", b)
		}
	}
	return nil
}

var reSELinuxConfigLine = regexp.MustCompile(`^(\s*)SELINUX\s*=\s*([^\s#]+)(.*)$`)

// updateSELinuxConfigFile 备份并原子更新 /etc/selinux/config 的 SELINUX= 行（解析符号链接以保留 /etc/sysconfig/selinux 软链）。
func updateSELinuxConfigFile(cfgPath, mode string, now time.Time) (string, error) {
	realPath := cfgPath
	if resolved, err := filepath.EvalSymlinks(cfgPath); err == nil && resolved != "" {
		realPath = resolved
	}
	orig, err := os.ReadFile(realPath)
	if err != nil {
		return "", fmt.Errorf("读取 %s 失败：%w", realPath, err)
	}
	perm := os.FileMode(0o644)
	if fi, err := os.Stat(realPath); err == nil {
		perm = fi.Mode().Perm()
	}

	backupPath := fmt.Sprintf("%s.ferry-bak-%s", realPath, now.Format("20060102-150405"))
	if _, err := os.Stat(backupPath); err == nil {
		backupPath = fmt.Sprintf("%s.ferry-bak-%s-%d", realPath, now.Format("20060102-150405"), now.Nanosecond()%100000)
	}
	if err := writeFileAtomic(backupPath, orig, perm); err != nil {
		return "", fmt.Errorf("写入备份 %s 失败：%w", backupPath, err)
	}

	lineEnding := "\n"
	if strings.Contains(string(orig), "\r\n") {
		lineEnding = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(string(orig), "\r\n", "\n"), "\n")
	replaced := false
	for i, l := range lines {
		if m := reSELinuxConfigLine.FindStringSubmatch(l); m != nil {
			lines[i] = m[1] + "SELINUX=" + mode + m[3]
			replaced = true
		}
	}
	if !replaced {
		lines = append(lines, "SELINUX="+mode)
	}
	updated := strings.Join(lines, lineEnding)
	if err := writeFileAtomic(realPath, []byte(updated), perm); err != nil {
		return "", fmt.Errorf("写入 %s 失败：%w", realPath, err)
	}
	return backupPath, nil
}
