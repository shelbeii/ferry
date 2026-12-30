package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// LegacyID rollback 的特殊目标：回到 ferry 接管前的服务。
const LegacyID = "legacy"

// ---------------------------------------------------------------- rollback

func (a *Agent) rollback() int {
	if len(a.req.Apps) != 1 {
		return a.result(proto.CodeBadInput, "回滚一次只能指定一个应用", nil)
	}
	s := &a.req.Apps[0]
	unlock, err := a.lock(time.Duration(a.req.LockWaitSec) * time.Second)
	if errors.Is(err, ErrLocked) {
		return a.result(proto.CodeLocked, err.Error(), nil)
	}
	if err != nil {
		return a.result(proto.CodeFailed, "加锁失败："+err.Error(), nil)
	}
	defer unlock()

	if err := a.reconcileZD(s); err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	a.applySlot(s)
	cur := a.current(s.Name)
	if a.req.ExpectCurrent != nil && cur != *a.req.ExpectCurrent {
		return a.result(proto.CodeBadInput, "当前版本在确认期间发生变化，请重新确认回滚", nil)
	}
	to := a.req.To
	if to == "" {
		to = a.previousGood(s.Name, cur)
		if to == "" && a.hasLegacy(s) {
			to = LegacyID
		}
		if to == "" {
			a.fail(proto.EvAbort, s.Name, "没有可回滚的版本")
			return a.result(proto.CodeFailed, "没有可回滚的版本", nil)
		}
	}
	if to == cur {
		return a.result(proto.CodeBadInput, to+" 就是当前版本", nil)
	}
	if to != LegacyID {
		if !reID.MatchString(to) {
			return a.result(proto.CodeBadInput, "版本 ID 无效："+to, nil)
		}
		if _, err := os.Stat(a.releaseDir(s.Name, to)); err != nil {
			return a.result(proto.CodeBadInput, "没有版本 "+to, nil)
		}
		if err := a.checkRollbackDockerImage(s, to); err != nil {
			a.fail(proto.EvAbort, s.Name, "%v", err)
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
	}
	a.info(proto.EvRollback, s.Name, "%s → %s", orNone(cur), to)
	if s.Hooks != nil && len(s.Hooks.BeforeRollback) > 0 {
		dir := a.appDir(s.Name)
		if cur != "" && exists(a.runningDir(s.Name)) {
			dir = a.runningDir(s.Name)
		} else if to != LegacyID {
			dir = a.releaseDir(s.Name, to)
		}
		ph := hookPhase{name: "beforeRollback", label: "回滚前的命令", dir: dir}
		if err := a.runHooks(s, ph, s.Hooks.BeforeRollback, to, cur); err != nil {
			meta := a.readMeta(s.Name, to)
			a.addHistory(proto.HistoryEntry{
				Action: "rollback", App: s.Name, Release: to, Result: "FAILED",
				Commit: meta.Commit, SHA256: meta.SHA256,
				Msg: "从 " + orNone(cur) + " 回滚：" + err.Error(),
			})
			a.fail(proto.EvFail, s.Name, "%v", err)
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
	}
	nginxRuntime := s.Type == proto.TypeStatic && to != LegacyID && a.loadNginxRuntime(s, to)
	standaloneTarget := s.Type == proto.TypeStatic && to != LegacyID && !nginxRuntime && a.isStandaloneStaticRelease(s.Name, to)
	if s.Type == proto.TypeStatic && to != LegacyID && !nginxRuntime && !standaloneTarget && s.NginxInstance != "" {
		if conf, err := os.ReadFile(a.verFile(s.Name, to, "nginx.conf")); err == nil {
			for _, server := range parseNginx(string(conf)) {
				if len(server.listen) > 0 {
					s.SitePort = strings.TrimPrefix(server.listen[0], "*:")
				}
				s.SiteNames = server.names
				break
			}
		}
	}

	var rerr error
	switch {
	case s.ZD != nil && to == LegacyID:
		rerr = errors.New("不停机发布的应用不能回到接管前：先在配置里去掉 zeroDowntime 部署一次")
	case s.ZD != nil:
		if res, msg := a.zdSwitch(s, to, cur, false); res != "OK" {
			rerr = errors.New(msg)
		}
		a.finishLogArchives(s)
	case to == LegacyID:
		if rerr = a.leaveZD(s); rerr == nil {
			rerr = a.toLegacy(s)
		}
	case standaloneTarget && (!servedStatic(s) || a.readSiteBinding(s.Name).Instance != ""):
		rerr = a.rollbackStaticToStandalone(s, to, cur)
		a.finishLogArchives(s)
	case s.Type == proto.TypeStatic && !servedStatic(s):
		probe, err := a.releaseProbe(s, to)
		if err != nil {
			rerr = err
			break
		}
		if !probe.Unknown || !nginxRuntime {
			s.Health = probe.Health
		}
		// switchStatic 复用发布的健康检查与切换流程。回滚钩子由本函数单独执行。
		target := *s
		target.Hooks = nil
		if res, msg := a.switchStatic(&target, to, cur); res != "OK" {
			rerr = errors.New(msg)
		}
	default:
		if rerr = a.leaveZD(s); rerr == nil {
			rerr = a.rollbackService(s, to, cur)
		}
		a.finishLogArchives(s)
	}
	meta := a.readMeta(s.Name, to)
	e := proto.HistoryEntry{Action: "rollback", App: s.Name, Release: to, Result: "OK", Commit: meta.Commit, SHA256: meta.SHA256,
		Msg: "从 " + orNone(cur) + " 回滚"}
	if rerr != nil {
		e.Result, e.Msg = "FAILED", e.Msg+"："+rerr.Error()
		a.addHistory(e)
		return a.result(proto.CodeFailed, rerr.Error(), nil)
	}
	if s.Type != proto.TypeStatic && s.ZD == nil && to != LegacyID {
		if a.jobFor(s, to) != nil {
			withoutHTTPS := *s
			withoutHTTPS.HTTPS = nil
			a.applyBackendHTTPS(&withoutHTTPS, 0)
		} else {
			a.rollbackBackendHTTPS(s, to)
		}
	}
	if s.Hooks != nil && len(s.Hooks.AfterRollback) > 0 {
		dir := a.appDir(s.Name)
		if to != LegacyID && exists(a.runningDir(s.Name)) {
			dir = a.runningDir(s.Name)
		}
		ph := hookPhase{name: "afterRollback", label: "回滚后的命令", dir: dir}
		if err := a.runHooks(s, ph, s.Hooks.AfterRollback, to, cur); err != nil {
			e.Result, e.Msg = "FAILED", e.Msg+"："+err.Error()
			a.addHistory(e)
			a.fail(proto.EvFail, s.Name, "%v", err)
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
	}
	a.addHistory(e)
	a.info(proto.EvRollback, s.Name, "已回滚到 %s", to)
	return a.result(proto.CodeOK, "", proto.AppOutcome{App: s.Name, Release: to, Result: "OK"})
}

// standaloneUnitUser 从独立 systemd 单元文本中提取合法的运行用户（User=0 归一化为 root）。
func standaloneUnitUser(unitBytes []byte) string {
	if users := unitValues(string(unitBytes), "User"); len(users) > 0 {
		u := strings.TrimSpace(users[0])
		if u == "0" {
			return "root"
		}
		if reUserName.MatchString(u) || reNumericUID.MatchString(u) {
			return u
		}
	}
	return ""
}

// rollbackStaticToStandalone 将当前运行在共享 Nginx 实例的静态站点安全回滚到历史独立 Ferry Nginx 版本。
func (a *Agent) rollbackStaticToStandalone(s *proto.AppSpec, to, cur string) error {
	unitText, err := os.ReadFile(a.verFile(s.Name, to, "unit.service"))
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(unitText), ManagedMarker) {
		return fmt.Errorf("版本 %s 的独立 nginx 服务单元缺少 ferry 标记", to)
	}
	unitName := s.Unit
	if unitName == "" {
		if p, found, perr := readProbe(a.verFile(s.Name, to, "probe.json")); perr == nil && found && p.Unit != "" {
			unitName = p.Unit
		}
	}
	if unitName == "" {
		if units := a.standaloneUnits(s); len(units) == 1 {
			unitName = units[0]
		}
	}
	if unitName == "" && a.req.Project != "" {
		cand := strings.ToLower(a.req.Project+"-"+s.Name) + ".service"
		if reSafe.MatchString(cand) {
			unitName = cand
		}
	}
	if unitName == "" || !strings.HasSuffix(unitName, ".service") || !reSafe.MatchString(unitName) {
		return fmt.Errorf("无法确认版本 %s 原有的独立 nginx 服务单元名，请改回 static.port 配置后重试", to)
	}

	target := *s
	target.Unit = unitName
	target.UnitText = string(unitText)
	target.NginxInstance = ""
	if u := standaloneUnitUser(unitText); u != "" {
		target.User = u
	}
	if conf, err := os.ReadFile(a.verFile(s.Name, to, "nginx.conf")); err == nil {
		for _, server := range parseNginx(string(conf)) {
			if len(server.listen) > 0 {
				target.SitePort = strings.TrimPrefix(server.listen[0], "*:")
			}
			target.SiteNames = server.names
			break
		}
	}
	probe, err := a.releaseProbe(&target, to)
	if err != nil {
		return err
	}
	target.Health = probe.Health

	// 快照并临时撤下共享 Nginx 实例站点绑定，释放监听端口供独立 Nginx 启动；失败时完整还原。
	binding := a.readSiteBinding(s.Name)
	instName := binding.Instance
	if instName == "" {
		instName = s.NginxInstance
	}
	var (
		sharedInst     *proto.SoftwareInstance
		sharedRoot     *os.Root
		siteBase       string
		siteBefore     []byte
		siteReadErr    error
		bindingBefore  []byte
		bindingReadErr error
		acmeBefore     []byte
		acmeReadErr    error
		disabled       bool
		healthBefore   []byte
		healthReadErr  error
	)
	healthBefore, healthReadErr = os.ReadFile(healthFile(a.meta(), s.Name))
	acmeBefore, acmeReadErr = os.ReadFile(a.acmeRecordPath(s.Name))
	if acmeReadErr != nil && !os.IsNotExist(acmeReadErr) {
		return acmeReadErr
	}
	if instName != "" {
		in, herr := a.loadHostingInstance(instName)
		if herr != nil || in == nil || in.Hosting == nil {
			return fmt.Errorf("无法读取原共享 Nginx 实例 %s：%v", instName, herr)
		}
		if in.Kind != "nginx" || (in.Hosting.System && instName != proto.SystemNginxInstance) {
			return fmt.Errorf("原共享 Nginx 实例 %s 的托管信息无效", instName)
		}
		if err := validateHostingPaths(in); err != nil {
			return err
		}
		expectedSiteFile := a.nginxSitePath(s, in)
		if binding.File != "" && binding.File != expectedSiteFile {
			return errors.New("原共享 Nginx 站点绑定的位置不匹配，拒绝回滚切换")
		}
		unlock, lerr := a.lockNginxInstances(in.Name)
		if lerr != nil {
			return lerr
		}
		defer unlock()
		sharedInst = in
		siteBase = filepath.Base(expectedSiteFile)
		var rootErr error
		sharedRoot, rootErr = openHostingSitesRoot(in, false)
		if rootErr != nil && !os.IsNotExist(rootErr) {
			return rootErr
		}
		if sharedRoot != nil {
			defer sharedRoot.Close()
			siteBefore, siteReadErr = readHostingSiteFile(sharedRoot, siteBase)
		} else {
			siteReadErr = rootErr
		}
		if siteReadErr != nil && !os.IsNotExist(siteReadErr) {
			return siteReadErr
		}
		if siteReadErr == nil && !strings.HasPrefix(string(siteBefore), ManagedMarker) {
			return errors.New("共享 Nginx 站点配置不是 Ferry 生成，拒绝回滚切换")
		}
		bindingBefore, bindingReadErr = os.ReadFile(a.siteBindingFile(s.Name))
		if bindingReadErr != nil && !os.IsNotExist(bindingReadErr) {
			return bindingReadErr
		}
		disabled = exists(filepath.Join(a.appMetaDir(s.Name), "site-disabled"))
	}

	restoreShared := func() error {
		var errs []error
		if acmeReadErr == nil {
			if err := os.MkdirAll(filepath.Dir(a.acmeRecordPath(s.Name)), 0o700); err != nil {
				errs = append(errs, err)
			} else if err := writeFileAtomic(a.acmeRecordPath(s.Name), acmeBefore, 0o600); err != nil {
				errs = append(errs, err)
			}
		} else if os.IsNotExist(acmeReadErr) {
			if err := os.Remove(a.acmeRecordPath(s.Name)); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
		}
		if sharedInst != nil {
			if siteReadErr == nil {
				if sharedRoot == nil {
					if r, rerr := openHostingSitesRoot(sharedInst, true); rerr != nil {
						errs = append(errs, rerr)
					} else {
						defer r.Close()
						if err := writeHostingSiteFile(r, siteBase, siteBefore); err != nil {
							errs = append(errs, err)
						}
					}
				} else if err := writeHostingSiteFile(sharedRoot, siteBase, siteBefore); err != nil {
					errs = append(errs, err)
				}
			}
			if bindingReadErr == nil {
				if err := writeFileAtomic(a.siteBindingFile(s.Name), bindingBefore, 0o644); err != nil {
					errs = append(errs, err)
				}
			}
			if disabled {
				if err := writeFileAtomic(filepath.Join(a.appMetaDir(s.Name), "site-disabled"), []byte("disabled\n"), 0o644); err != nil {
					errs = append(errs, err)
				}
			}
			if exists(a.tlsDir(s.Name)) {
				if err := a.chownTLSDir(s.Name, a.hostingCertUser(sharedInst)); err != nil {
					errs = append(errs, err)
				}
			}
			if err := a.reloadHosting(sharedInst); err != nil {
				errs = append(errs, err)
			}
		}
		if healthReadErr == nil {
			if err := writeFileAtomic(healthFile(a.meta(), s.Name), healthBefore, 0o600); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	unitBefore, unitBeforeErr := os.ReadFile(a.unitPath(unitName))
	if unitBeforeErr != nil && !os.IsNotExist(unitBeforeErr) {
		return unitBeforeErr
	}
	if sharedInst != nil && siteReadErr == nil {
		if err := removeHostingSiteFile(sharedRoot, siteBase); err != nil {
			return err
		}
		if err := a.reloadHosting(sharedInst); err != nil {
			_ = writeHostingSiteFile(sharedRoot, siteBase, siteBefore)
			return fmt.Errorf("撤下共享 Nginx 站点配置失败：%w", err)
		}
	}

	err = nil
	if exists(a.tlsDir(target.Name)) && target.User != "" {
		err = a.chownTLSDir(target.Name, target.User)
	}
	if err == nil {
		err = a.startRollbackTarget(&target, to, unitText)
	}
	if err == nil {
		err = a.saveCurrentProbe(target.Name, probe)
	}
	if err == nil {
		err = a.markStopped(target.Name, false)
	}
	if err == nil {
		_ = os.Remove(a.siteBindingFile(s.Name))
		_ = os.Remove(filepath.Join(a.appMetaDir(s.Name), "site-disabled"))
		if target.TLS != nil {
			a.tlsAfterStart(&target)
		} else {
			a.syncACMERecordTarget(s.Name, target.Unit, target.User)
		}
		return nil
	}

	// 启动独立 Nginx 失败：停掉并清理本次安装的独立单元，切回原版本并还原共享 Nginx 站点。
	a.warn(proto.EvRollback, s.Name, "%s 回滚到独立 Nginx 失败，恢复共享 Nginx 状态", to)
	var restoreErrs []error
	if isRunning(a.Sys.UnitProps(unitName)) {
		if serr := a.Sys.Systemctl("stop", unitName); serr != nil {
			restoreErrs = append(restoreErrs, serr)
		}
	}
	if unitBeforeErr != nil {
		if exists(a.unitPath(unitName)) {
			if derr := a.disableUnit(unitName, false); derr != nil {
				restoreErrs = append(restoreErrs, derr)
			}
			if rerr := os.Remove(a.unitPath(unitName)); rerr != nil && !os.IsNotExist(rerr) {
				restoreErrs = append(restoreErrs, rerr)
			}
			if rerr := a.Sys.Systemctl("daemon-reload"); rerr != nil {
				restoreErrs = append(restoreErrs, rerr)
			}
		}
	} else {
		if ierr := a.installUnit(s.Name, unitName, unitBefore); ierr != nil {
			restoreErrs = append(restoreErrs, ierr)
		}
	}
	if cur != "" {
		if aerr := a.activate(s, cur); aerr != nil {
			restoreErrs = append(restoreErrs, aerr)
		}
	}
	if serr := restoreShared(); serr != nil {
		restoreErrs = append(restoreErrs, serr)
	}
	if rerr := errors.Join(restoreErrs...); rerr != nil {
		return fmt.Errorf("%v；恢复回滚前共享 Nginx 状态也失败：%w", err, rerr)
	}
	return fmt.Errorf("%w（已恢复回滚前的共享 Nginx 状态，版本 %s）", err, orNone(cur))
}

// rollbackService 只在主动切换到目标版本时执行 runOnDeploy。失败时按现场快照恢复，
// 不能再走一次正常启动流程，否则会重放旧任务、打开手动暂停的调度。
func (a *Agent) rollbackService(s *proto.AppSpec, to, cur string) error {
	text, err := os.ReadFile(a.verFile(s.Name, to, "unit.service"))
	if errors.Is(err, os.ErrNotExist) {
		text = []byte(s.UnitText)
	} else if err != nil {
		return err
	}
	target, err := a.installedRuntimeSpec(s, to, text)
	if err != nil {
		return err
	}
	probe, err := a.releaseProbe(&target, to)
	if err != nil {
		return err
	}
	target.Health = probe.Health
	target.Job = a.jobFor(s, to)
	if jobUnitText(text) != isJob(&target) || (target.Job != nil && (!strings.HasPrefix(target.Job.TimerText, ManagedMarker) ||
		!strings.Contains(target.Job.TimerText, "\nOnCalendar=") || !strings.Contains(target.Job.TimerText, "\nUnit="+s.Unit+"\n"))) {
		return fmt.Errorf("版本 %s 的服务单元与定时器记录不匹配，请检查 %s", to, jobTimerFile)
	}
	return a.switchRollbackTarget(&target, to, cur, func() error {
		if err := a.startRollbackTarget(&target, to, text); err != nil {
			return err
		}
		if isJob(&target) {
			return a.clearAppHealth(target.Name)
		}
		return a.saveCurrentProbe(target.Name, probe)
	})
}

// 版本回滚和回到接管前都可能在清理定时器或启动旧服务后失败。
func (a *Agent) switchRollbackTarget(s *proto.AppSpec, to, cur string, start func() error) error {
	old, err := a.serviceBefore(s)
	if err != nil {
		return fmt.Errorf("读取回滚前的单元状态失败：%w", err)
	}
	if err := a.pauseSchedule(old); err != nil {
		return fmt.Errorf("暂停旧定时器失败：%w", err)
	}
	err = start()
	if err == nil {
		err = a.markStopped(s.Name, false)
	}
	if err == nil {
		return nil
	}
	a.warn(proto.EvRollback, s.Name, "%s 切换失败，恢复回滚前的状态", to)
	if err2 := a.restoreService(s, to, cur, old, nil); err2 != nil {
		return fmt.Errorf("%v；恢复回滚前状态也失败：%w", err, err2)
	}
	if errors.Is(err, errConflictCleanup) {
		return fmt.Errorf("%w（原服务已重新启动，但冲突服务未完全还原，请核对服务器状态）", err)
	}
	return fmt.Errorf("%w（已恢复回滚前状态，版本 %s）", err, orNone(cur))
}

func (a *Agent) startRollbackTarget(s *proto.AppSpec, id string, text []byte) error {
	text = []byte(rewriteOldPaths(a.appDir(s.Name), filepath.Join(a.appMetaDir(s.Name), "nginx.conf"), string(text), servedStatic(s)))
	a.ensureDataFor(s, string(text))
	if isRunning(a.Sys.UnitProps(s.Unit)) {
		if err := a.Sys.Systemctl("stop", s.Unit); err != nil {
			return err
		}
	}
	a.rotateLogs(s, a.current(s.Name))
	if err := a.activate(s, id); err != nil {
		return err
	}
	a.info(proto.EvSwitch, s.Name, "running → %s", id)
	a.markRun(s, id)
	if err := a.syncNginxConf(s, id); err != nil {
		return err
	}
	if err := a.tlsPrepare(s); err != nil {
		return err
	}
	if err := a.installUnit(s.Name, s.Unit, text); err != nil {
		return err
	}
	if isJob(s) {
		if err := a.installJob(s); err != nil {
			return err
		}
		if err := a.runJobOnDeploy(s); err != nil {
			return err
		}
		return a.startJob(s)
	}
	if err := a.removeJobTimer(s.Unit); err != nil {
		return fmt.Errorf("清理旧定时器失败：%w", err)
	}
	if err := a.autostart(s, s.Unit); err != nil {
		return err
	}
	a.info(proto.EvStart, s.Name, "%s", s.Unit)
	if err := a.Sys.Systemctl("restart", s.Unit); err != nil {
		return err
	}
	if err := a.waitReady(s, s.Unit); err != nil {
		a.diag(s, s.Unit)
		return err
	}
	return nil
}

func (a *Agent) hasLegacy(s *proto.AppSpec) bool {
	if s.Type == proto.TypeStatic && s.SiteDir != "" {
		_, ok := a.readSiteDirRecord(s.Name)
		return ok && a.current(s.Name) != ""
	}
	if !isService(s) {
		return false
	}
	if _, err := os.Stat(filepath.Join(a.legacyDir(s.Name), s.Unit)); err == nil {
		return true
	}
	for _, c := range s.Conflict {
		if _, err := os.Stat(a.unitPath(c)); err == nil {
			return true
		}
	}
	return false
}

// toLegacy 回到 ferry 接管前：还原原单元文件（或启用冲突的旧服务），删除 current。
func (a *Agent) toLegacy(s *proto.AppSpec) error {
	if s.Type == proto.TypeStatic && s.SiteDir != "" {
		// 接管的已有站点：网站目录换回原来的文件
		if !a.hasLegacy(s) {
			return errors.New("没有接管前的网站文件可恢复")
		}
		if err := a.restoreSiteDir(s); err != nil {
			return err
		}
		return a.deactivate(s.Name)
	}
	if !a.hasLegacy(s) {
		return errors.New("没有接管前的服务可恢复")
	}
	target := *s
	target.Job = nil
	target.Health = proto.Health{}
	return a.switchRollbackTarget(&target, LegacyID, a.current(s.Name), func() error {
		if err := a.startLegacy(&target); err != nil {
			return err
		}
		return a.clearAppHealth(target.Name)
	})
}

func (a *Agent) startLegacy(s *proto.AppSpec) error {
	// 接管前的进程不应使用本次部署的容器、Compose 或端口检查。
	legacy := proto.AppSpec{Name: s.Name, Unit: s.Unit}
	// 先清理调度，成功后才能让同名单元指向接管前的服务。
	for _, timer := range []string{jobTimer(s.Unit), bootTimer(s.Unit)} {
		if err := a.removeManagedTimer(timer); err != nil {
			return fmt.Errorf("清理旧定时器 %s 失败：%w", timer, err)
		}
	}
	if isRunning(a.Sys.UnitProps(s.Unit)) {
		if err := a.Sys.Systemctl("stop", s.Unit); err != nil {
			return err
		}
	}
	a.rotateLogs(s, a.current(s.Name))
	a.markRun(s, "")
	saved := filepath.Join(a.legacyDir(s.Name), s.Unit)
	if text, err := os.ReadFile(saved); err == nil {
		if err := a.installUnit(s.Name, s.Unit, text); err != nil {
			return err
		}
		if err := a.deactivate(s.Name); err != nil {
			return err
		}
		if err := a.Sys.Systemctl("enable", s.Unit); err != nil {
			return err
		}
		if err := a.Sys.Systemctl("restart", s.Unit); err != nil {
			return err
		}
		if err := a.waitReady(&legacy, s.Unit); err != nil {
			a.diag(&legacy, s.Unit)
			return err
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, err := os.Stat(a.unitPath(s.Unit)); err == nil {
		if err := a.disableUnit(s.Unit, false); err != nil {
			return err
		}
		if err := os.Remove(a.unitPath(s.Unit)); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := a.Sys.Systemctl("daemon-reload"); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := a.deactivate(s.Name); err != nil {
		return err
	}
	var startedConflicts []conflictBefore
	cleanupConflicts := func(cause error) error {
		var cleanupErrs []error
		for i := len(startedConflicts) - 1; i >= 0; i-- {
			c := startedConflicts[i]
			if !c.running {
				if err := a.Sys.Systemctl("stop", c.unit); err != nil {
					cleanupErrs = append(cleanupErrs, fmt.Errorf("停止冲突服务 %s 失败：%w", c.unit, err))
				}
			}
			if err := a.restoreEnabled(c.unit, c.enabled); err != nil {
				cleanupErrs = append(cleanupErrs, fmt.Errorf("恢复冲突服务 %s 自启状态失败：%w", c.unit, err))
			}
		}
		if len(cleanupErrs) > 0 {
			return errors.Join(cause, errConflictCleanup, errors.Join(cleanupErrs...))
		}
		return cause
	}
	for _, c := range s.Conflict {
		if _, err := os.Stat(a.unitPath(c)); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return cleanupConflicts(err)
		}
		prevProps := a.Sys.UnitProps(c)
		a.info(proto.EvStart, s.Name, "%s", c)
		startedConflicts = append(startedConflicts, conflictBefore{
			unit:    c,
			running: isRunning(prevProps),
			enabled: prevProps.Enabled,
		})
		if err := a.Sys.Systemctl("enable", c); err != nil {
			return cleanupConflicts(err)
		}
		if err := a.Sys.Systemctl("restart", c); err != nil {
			return cleanupConflicts(err)
		}
		legacy.Unit = c
		if err := a.waitReady(&legacy, c); err != nil {
			a.diag(&legacy, c)
			return cleanupConflicts(err)
		}
	}
	if len(startedConflicts) == 0 {
		return errors.New("未找到可恢复的原服务单元")
	}
	return nil
}

var errConflictCleanup = errors.New("冲突服务清理未完成")

// ---------------------------------------------------------------- control

func (a *Agent) control() int {
	action := a.req.Action
	if action != "start" && action != "stop" && action != "restart" {
		return a.result(proto.CodeBadInput, "action 只能是 start、stop、restart", nil)
	}
	wait := time.Duration(a.req.LockWaitSec) * time.Second
	unlock, err := a.lock(wait)
	if errors.Is(err, ErrLocked) {
		return a.result(proto.CodeLocked, err.Error(), nil)
	}
	if err != nil {
		return a.result(proto.CodeFailed, "加锁失败："+err.Error(), nil)
	}
	defer unlock()

	apps := append([]proto.AppSpec(nil), a.req.Apps...)
	for i := range apps {
		if err := a.reconcileZD(&apps[i]); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		a.applySlot(&apps[i])
		if err := a.useInstalledJob(&apps[i]); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
	}
	var out proto.DeployOutcome
	if action == "stop" {
		for i := len(apps) - 1; i >= 0; i-- {
			s := &apps[i]
			if !isService(s) {
				if s.NginxInstance != "" {
					res, msg := "OK", ""
					if err := a.controlNginxSite(s, action); err != nil {
						res, msg = "FAILED", err.Error()
					}
					out.Apps = append(out.Apps, proto.AppOutcome{App: s.Name, Result: res, Msg: msg})
				}
				continue
			}
			if a.current(s.Name) == "" {
				a.info(proto.EvInfo, s.Name, "未通过 ferry 部署，跳过")
				out.Apps = append(out.Apps, proto.AppOutcome{App: s.Name, Result: "NOT_DEPLOYED"})
				continue
			}
			a.info(proto.EvStop, s.Name, "%s", s.Unit)
			res := "OK"
			var stopErr, bootErr error
			if isJob(s) {
				stopErr = a.stopJob(s)
			} else {
				// 先停延迟定时器，防止服务刚停就又被到期的 OnBootSec 唤起。
				bootErr = a.bootOff(s.Unit)
				stopErr = a.Sys.Systemctl("stop", s.Unit)
			}
			if stopErr == nil {
				stopErr = a.markStopped(s.Name, true)
			}
			var msg string
			if err := errors.Join(bootErr, stopErr); err != nil {
				a.fail(proto.EvFail, s.Name, "%v", err)
				res, msg = "FAILED", err.Error()
			}
			a.addHistory(proto.HistoryEntry{Action: "stop", App: s.Name, Release: a.current(s.Name), Result: res, Msg: msg})
			out.Apps = append(out.Apps, proto.AppOutcome{App: s.Name, Result: res, Msg: msg})
		}
		return a.finishControl(out)
	}
	failed := ""
	for i := range apps {
		s := &apps[i]
		if failed != "" {
			out.Apps = append(out.Apps, proto.AppOutcome{App: s.Name, Result: "SKIPPED"})
			continue
		}
		if !isService(s) {
			if s.NginxInstance != "" {
				res, msg := "OK", ""
				if err := a.controlNginxSite(s, action); err != nil {
					res, msg = "FAILED", err.Error()
					failed = s.Name
				}
				out.Apps = append(out.Apps, proto.AppOutcome{App: s.Name, Result: res, Msg: msg})
			} else {
				a.info(proto.EvInfo, s.Name, "静态应用无需启停")
			}
			continue
		}
		if failed != "" {
			out.Apps = append(out.Apps, proto.AppOutcome{App: s.Name, Result: "SKIPPED"})
			continue
		}
		if a.current(s.Name) == "" {
			a.info(proto.EvInfo, s.Name, "未通过 ferry 部署，跳过")
			out.Apps = append(out.Apps, proto.AppOutcome{App: s.Name, Result: "NOT_DEPLOYED"})
			continue
		}
		res, msg := "OK", ""
		if err := a.startOne(s, action); err != nil {
			res, msg, failed = "FAILED", err.Error(), s.Name
		}
		a.addHistory(proto.HistoryEntry{Action: action, App: s.Name, Release: a.current(s.Name), Result: res, Msg: msg})
		out.Apps = append(out.Apps, proto.AppOutcome{App: s.Name, Result: res, Msg: msg})
	}
	if failed != "" {
		out.SELinux = a.lastSELinux
		var skipped []string
		for _, o := range out.Apps {
			if o.Result == "SKIPPED" {
				skipped = append(skipped, o.App)
			}
		}
		if len(skipped) > 0 {
			a.fail(proto.EvAbort, strings.Join(skipped, ","), "因 %s 启动失败未执行", failed)
		}
	}
	return a.finishControl(out)
}

func (a *Agent) finishControl(out proto.DeployOutcome) int {
	for _, o := range out.Apps {
		if o.Result != "OK" && o.Result != "SKIPPED" && o.Result != "NOT_DEPLOYED" {
			return a.result(proto.CodeFailed, o.App+" 失败", out)
		}
	}
	for _, o := range out.Apps {
		if o.Result == "SKIPPED" {
			return a.result(proto.CodeFailed, "部分应用未执行", out)
		}
	}
	// 一个都没执行（全是没通过 ferry 部署过的）：不能报成功，否则看起来像是重启了
	var notDeployed []string
	for _, o := range out.Apps {
		if o.Result == "NOT_DEPLOYED" {
			notDeployed = append(notDeployed, o.App)
		}
	}
	if len(out.Apps) > 0 && len(notDeployed) == len(out.Apps) {
		return a.result(proto.CodeFailed, strings.Join(notDeployed, "、")+" 还没有通过 ferry 部署过，ferry 不管理它们的启停（仍由原来的方式管理）", out)
	}
	return a.result(proto.CodeOK, "", out)
}

func (a *Agent) startOne(s *proto.AppSpec, action string) error {
	current := a.current(s.Name)
	if current == "" {
		err := errors.New("还没有部署过")
		a.fail(proto.EvFail, s.Name, "%v", err)
		return err
	}
	if _, err := os.Stat(a.unitPath(s.Unit)); err != nil {
		err := fmt.Errorf("单元文件 %s 不存在", s.Unit)
		a.fail(proto.EvFail, s.Name, "%v", err)
		return err
	}
	if isJob(s) {
		if err := a.startJob(s); err != nil {
			return err
		}
		return a.markStopped(s.Name, false)
	}
	if action == "start" && isRunning(a.Sys.UnitProps(s.Unit)) {
		a.info(proto.EvReady, s.Name, "已在运行")
		if err := a.autostart(s, s.Unit); err != nil {
			return err
		}
		return a.markStopped(s.Name, false)
	}
	spec, err := a.installedRuntimeSpec(s, current, nil)
	if err != nil {
		return err
	}
	probe, err := a.releaseProbe(&spec, current)
	if err != nil {
		return err
	}
	spec.Health = probe.Health
	for _, c := range s.Conflict {
		if isRunning(a.Sys.UnitProps(c)) {
			a.info(proto.EvStop, s.Name, "停止冲突的服务 %s", c)
			a.Sys.Systemctl("stop", c)
		}
	}
	a.info(proto.EvStart, s.Name, "%s", s.Unit)
	if err := a.Sys.Systemctl(action, s.Unit); err != nil {
		a.fail(proto.EvFail, s.Name, "%v", err)
		a.diag(&spec, s.Unit)
		a.appSELinuxDiag("control", &spec, s.Unit)
		return err
	}
	if err := a.autostart(s, s.Unit); err != nil {
		return err
	}
	if err := a.waitReady(&spec, s.Unit); err != nil {
		a.diag(&spec, s.Unit)
		a.appSELinuxDiag("control", &spec, s.Unit)
		return err
	}
	return a.markStopped(s.Name, false)
}

// stoppedFile 手动停止的标记（.ferry/apps/<app>/stopped）：服务器告警不报这个应用停了；启动、部署、回滚后去掉。
func stoppedFile(meta, app string) string { return filepath.Join(meta, "apps", app, "stopped") }

func (a *Agent) markStopped(app string, on bool) error {
	p := stoppedFile(a.meta(), app)
	if !on {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("清除手动停止标记失败：%w", err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(p, []byte(a.Sys.Now().Format(time.RFC3339)+"\n"), 0o644)
}

func (a *Agent) isStopped(app string) bool { return exists(stoppedFile(a.meta(), app)) }

// autostart 部署、启动后按配置设开机自启：autostart: false 时关掉（以前设过的也关掉）。
// 写了 autostartDelay 时开机自启交给定时器（开机后等一会儿再启动），服务本身不 enable。
func (a *Agent) autostart(s *proto.AppSpec, unit string) error {
	if s.NoAutostart {
		return a.bootOff(unit)
	}
	if s.BootDelaySec > 0 {
		err := a.installBootTimer(s.Name, unit, s.BootDelaySec)
		if err == nil {
			err = a.Sys.Systemctl("enable", bootTimer(unit))
		}
		if err == nil {
			return a.disableUnit(unit, false) // 开机由定时器启动
		}
		a.warn(proto.EvWarn, s.Name, "设置开机后延迟启动失败（改成开机马上启动）：%v", err)
	} else if err := a.removeManagedTimer(bootTimer(unit)); err != nil {
		return fmt.Errorf("清理延迟启动定时器失败：%w", err)
	}
	return a.Sys.Systemctl("enable", unit)
}

// bootTimer 开机后延迟启动用的定时器：shop-api.service → shop-api.timer。
func bootTimer(unit string) string { return strings.TrimSuffix(unit, ".service") + ".timer" }

// hasBootTimer 有 Ferry 生成的开机延迟启动定时器。
func (a *Agent) hasBootTimer(unit string) bool {
	b, err := os.ReadFile(a.unitPath(bootTimer(unit)))
	return err == nil && strings.HasPrefix(string(b), ManagedMarker)
}

// installBootTimer 写开机后等 sec 秒再启动 unit 的定时器（内容变化时）。
func (a *Agent) installBootTimer(app, unit string, sec int) error {
	text := fmt.Sprintf(`%s — 由 ferry 生成：开机后等 %d 秒再启动 %s（service.autostartDelay），手工修改会在下次部署时被覆盖
[Unit]
Description=开机后 %d 秒启动 %s

[Timer]
OnBootSec=%d
AccuracySec=1s
Unit=%s

[Install]
WantedBy=timers.target
`, ManagedMarker, sec, unit, sec, unit, sec, unit)
	if p := a.unitPath(bootTimer(unit)); !a.hasBootTimer(unit) {
		if _, err := os.Stat(p); err == nil {
			return fmt.Errorf("%s 已经有了，不是 Ferry 生成的，不覆盖", p)
		}
	}
	return a.installUnit(app, bootTimer(unit), []byte(text))
}

// bootOff 开机不自启：服务和开机延迟启动的定时器都关掉（定时器文件留着，「启动」、部署后再打开）。
func (a *Agent) bootOff(unit string) error {
	timer := bootTimer(unit)
	text, err := os.ReadFile(a.unitPath(timer))
	if os.IsNotExist(err) {
		err = nil
	} else if err == nil && strings.HasPrefix(string(text), ManagedMarker) {
		err = a.disableTimer(timer)
	}
	return errors.Join(err, a.disableUnit(unit, false))
}

// prefetchProps 把 status 要看的单元属性一次读出来（各应用、开机定时器、冲突单元）。
func (a *Agent) prefetchProps() {
	var units []string
	seen := map[string]bool{}
	add := func(u string) {
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		units = append(units, u)
	}
	for i := range a.req.Apps {
		s := &a.req.Apps[i]
		if !isService(s) {
			continue
		}
		add(s.Unit)
		add(bootTimer(s.Unit))
		for _, c := range s.Conflict {
			add(c)
		}
	}
	if len(units) > 0 {
		a.props = a.Sys.UnitPropsMany(units)
	}
}

// bootTimerDelay 开机延迟启动的定时器里写的秒数（OnBootSec=）；没有时 0。
func (a *Agent) bootTimerDelay(unit string) int {
	b, _ := os.ReadFile(a.unitPath(bootTimer(unit)))
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "OnBootSec="); ok {
			n, _ := strconv.Atoi(v)
			return n
		}
	}
	return 0
}

// bootEnabled 开机会不会自己起来：服务 enable 了，或者开机延迟启动的定时器 enable 了。
func (a *Agent) bootEnabled(unit, unitState string) string {
	if unitState != "enabled" && unitState != "enabled-runtime" && a.hasBootTimer(unit) {
		if t := a.unitProps(bootTimer(unit)).Enabled; t == "enabled" || t == "enabled-runtime" {
			return t
		}
	}
	return unitState
}

// ---------------------------------------------------------------- status / releases

func (a *Agent) status() int {
	busy := a.lockHolder()
	// 在 shareProcs 替换 a.Sys 之前先捕获底层 System 与请求上下文，
	// 防止后台防火墙扫描协程在 status() 返回（defer 恢复 a.Sys）后并发读取 a.Sys 触发数据竞争。
	fwSys, fwCtx := a.Sys, a.reqCtx()
	// 各应用共用一份进程表；nginx 配置只读一次，多个静态站点共用
	defer a.shareProcs()()
	// 各应用的单元属性一次读出来（含开机定时器、冲突单元），不用每个应用起一次 systemctl
	a.prefetchProps()
	defer func() { a.props = nil }()
	var ngText string
	var ngErr error
	var ngOnce sync.Once
	nginx := func() (string, error) {
		ngOnce.Do(func() { ngText, ngErr = a.Sys.NginxDump() })
		return ngText, ngErr
	}
	// 不宜对外的端口监听了所有地址时，要看防火墙拦没拦（firewall-cmd 较慢）：
	// 只在有这种端口时才查，和各应用的查看同时进行；上次有的话一开始就查（常驻 agent 里记着）
	fw := &statusFW{scan: func() *fwState {
		return a.firewallStateWith(fwSys, fwCtx, true)
	}}
	if riskyHint.Load() {
		fw.start()
	}
	// 若有多个运行中的 Docker 应用，先按实装运行态解析真实容器名再合并一次批量 docker inspect，减少重复子进程启动
	var dockerNames []string
	for i := range a.req.Apps {
		s := &a.req.Apps[i]
		if a.unitProps(s.Unit).Active != "active" {
			continue
		}
		spec := *s
		if cur := a.current(s.Name); cur != "" && s.Type != proto.TypeStatic {
			if resolved, err := a.installedRuntimeSpec(s, cur, nil); err == nil {
				spec = resolved
			}
		}
		if spec.Type == proto.TypeDocker {
			if ctr := dockerContainerName(&spec); ctr != "" {
				dockerNames = append(dockerNames, ctr)
			}
		}
	}
	if len(dockerNames) > 1 {
		a.dockerInfos = a.inspectDockerContainers(dockerNames)
		defer func() { a.dockerInfos = nil }()
	}
	// 各应用互不相干（systemctl、健康检查、读文件）：同时查，应用多时不用一个个等
	out := make([]proto.AppStatus, len(a.req.Apps))
	eachParallel(len(a.req.Apps), 6, func(i int) {
		out[i] = a.appStatus(&a.req.Apps[i], nginx)
		out[i].Busy = busy
		if exposedRisky(&out[i]) {
			fw.start()
		}
	})
	riskyHint.Store(fw.mark(a.reqCtx(), out))
	return a.result(proto.CodeOK, "", out)
}

// statusFWWait 应用状态里等待防火墙扫描的软上限（测试可调）：正常 < 1s 直接标出防火墙状态；
// 防火墙异常阻塞（如 D-Bus 卡死）时先返回应用列表，不拖死整页加载。
var statusFWWait = 3 * time.Second

// riskyHint 上次读应用状态时有没有监听所有地址的不宜对外端口。
var riskyHint atomic.Bool

// exposedRisky 有不宜对外、又不是只监听本机的附加端口。
func exposedRisky(st *proto.AppStatus) bool {
	for _, e := range st.Extra {
		if e.Risky && !loopbackAddr(e.Addr) {
			return true
		}
	}
	return false
}

// loopbackAddr 127.0.0.1:8721、[::1]:8721 这种只有本机能连的地址。
func loopbackAddr(addr string) bool {
	return strings.HasPrefix(addr, "127.") || strings.HasPrefix(addr, "[::1]")
}

// statusFW 读应用状态时顺带看的防火墙：第一次要用时在后台读，mark 时等它读完。
type statusFW struct {
	scan    func() *fwState
	once    sync.Once
	done    chan struct{}
	started atomic.Bool
	st      *fwState
}

func (f *statusFW) start() {
	f.once.Do(func() {
		f.done = make(chan struct{})
		f.started.Store(true)
		go func() {
			defer close(f.done)
			defer func() { recover() }() // 读不到防火墙不影响应用状态
			f.st = f.scan()
		}()
	})
}

// mark 给不宜对外、监听所有地址的附加端口标上防火墙的状态；返回有没有这种端口。
// 等待期间响应请求取消，并受 statusFWWait 软上限保护，防止防火墙命令卡死拖垮整页状态读取。
func (f *statusFW) mark(ctx context.Context, out []proto.AppStatus) bool {
	has := false
	for i := range out {
		if exposedRisky(&out[i]) {
			has = true
		}
	}
	if !has || !f.started.Load() { // 上次有、这次没有：不等（后台读完自己结束）
		return has
	}
	var cancelCh <-chan struct{}
	if ctx != nil {
		cancelCh = ctx.Done()
	}
	if statusFWWait > 0 {
		t := time.NewTimer(statusFWWait)
		defer t.Stop()
		select {
		case <-f.done:
		case <-cancelCh:
			return has
		case <-t.C:
			return has
		}
	} else {
		select {
		case <-f.done:
		case <-cancelCh:
			return has
		}
	}
	if f.st == nil {
		return has
	}
	for i := range out {
		for j := range out[i].Extra {
			e := &out[i].Extra[j]
			if !e.Risky || loopbackAddr(e.Addr) {
				continue
			}
			if port := portNum(e.Addr); port > 0 {
				e.Firewall, _ = f.st.decide(port, "tcp")
			}
		}
	}
	return has
}

func (a *Agent) appStatus(s *proto.AppSpec, nginx func() (string, error)) proto.AppStatus {
	actual := a.deployedStaticSpec(*s)
	s = &actual
	st := proto.AppStatus{Name: s.Name, Type: s.Type, Unit: s.Unit, Releases: len(a.listReleases(s.Name))}
	var runtimeErr error
	if cur := a.current(s.Name); cur != "" {
		if s.Type != proto.TypeStatic {
			resolved, rerr := a.installedRuntimeSpec(s, cur, nil)
			if rerr != nil {
				runtimeErr = rerr
			}
			actual = resolved
			s = &actual
			st.Type = s.Type
		}
		st.Current = a.readMeta(s.Name, cur)
		if runtimeErr != nil {
			unhealthy := false
			st.Healthy = &unhealthy
			st.Problem = runtimeErr.Error()
		}
		if err := a.useInstalledJob(s); err != nil && st.Problem == "" {
			st.Problem = err.Error()
		}
		if isJob(s) {
			s.Health = proto.Health{}
		} else {
			probe, err := a.releaseProbe(s, cur)
			if err != nil && st.Problem == "" {
				st.Problem = err.Error()
			}
			// 旧的托管站点使用同版本 nginx-runtime.json 中的探针。
			if err == nil && probe.Unknown && s.NginxInstance != "" && a.loadNginxRuntime(s, cur) {
				probe = appHealth{Health: s.Health}
			}
			s.Health = probe.Health
			if probe.Unknown {
				st.ProbeState = proto.ProbeUnknown
			}
		}
		if st.ProbeState == "" && !isJob(s) {
			st.ProbeState = proto.ProbeNone
			if s.Health.HTTP != "" || s.Health.TCP != "" {
				st.ProbeState = proto.ProbeRequired
			}
		}
	} else {
		st.Problem = "未部署"
	}
	if s.NginxInstance != "" && st.Current != nil {
		a.nginxSiteStatus(s, &st)
	} else if isService(s) {
		p := a.unitProps(s.Unit)
		st.Active, st.Sub, st.PID, st.Since = p.Active, p.Sub, p.PID, p.Since
		st.Restart, st.RestartSec, st.Restarts = p.Restart, p.RestartSec, p.Restarts
		switch boot := a.bootEnabled(s.Unit, p.Enabled); boot {
		case "enabled", "enabled-runtime":
			on := true
			st.Autostart = &on
			if boot != p.Enabled {
				st.BootDelaySec = a.bootTimerDelay(s.Unit)
			}
		case "disabled":
			off := false
			st.Autostart = &off
		}
		st.Stopped = st.Current != nil && a.isStopped(s.Name)
		if isJob(s) && st.Current != nil {
			st.Job = a.jobStatus(s)
			st.Autostart = nil // 不开机自启：到点由定时器启动
		}
		st.Port = healthPort(s.Health)
		if st.Port == "" && servedStatic(s) {
			_, port := splitSiteListen(s.SitePort)
			if port > 0 {
				st.Port = strconv.Itoa(port)
			}
		}
		if p.PID > 0 && !proto.IsContainer(s.Type) {
			st.Listen, st.Extra = a.classifyPorts(s, st.Port, a.Sys.Listening(p.PID), p.PID)
		}
		if s.Type == proto.TypeDocker {
			st.Container = dockerContainerName(s)
			if st.Current != nil && st.Current.Docker != nil {
				st.Image = st.Current.Docker.SourceImage
				if st.Image == "" {
					st.Image = shortDigest(st.Current.Docker.ImageID)
				}
			}
			if st.Port == "" {
				if ps := dockerSpecPorts(s); len(ps) == 1 {
					st.Port = strconv.Itoa(ps[0])
				}
			}
			if p.Active == "active" && st.Container != "" {
				info := a.dockerInfos[st.Container]
				var err error
				if info == nil {
					info, err = a.inspectDockerContainer(st.Container)
				}
				if err == nil && info != nil {
					if listen := info.listenAddrs(); len(listen) > 0 {
						st.Listen = listen
					}
				}
				if ok, _, prob := checkDockerContainerHealth(info, err); !ok {
					unhealthy := false
					st.Healthy = &unhealthy
					if st.Problem == "" {
						st.Problem = prob
					}
				}
			}
		}
		if s.Type == proto.TypeCompose && s.Compose != nil {
			composeSpec, composeSpecErr := a.installedComposeSpec(s, a.current(s.Name))
			if composeSpecErr != nil {
				st.Container = s.Compose.Project
				unhealthy := false
				st.Healthy = &unhealthy
				if st.Problem == "" {
					st.Problem = composeSpecErr.Error()
				}
			} else {
				st.Container = composeSpec.Project
				if p.Active == "active" {
					checkSpec := *s
					checkSpec.Compose = composeSpec
					var (
						expected  map[string]int
						configErr error
						psSvcs    []proto.ComposeServiceStatus
						psErr     error
					)
					eachParallel(2, 2, func(i int) {
						if i == 0 {
							expected, configErr = a.composeExpected(&checkSpec)
						} else {
							psSvcs, psErr = a.composePS(composeSpec.Project)
						}
					})
					svcs, ok, prob := a.checkComposeHealthWithPS(composeSpec, expected, psSvcs, psErr)
					if configErr != nil {
						ok, prob = false, configErr.Error()
					}
					st.ComposeServices = svcs
					if listen := composeListenAddrs(svcs); len(listen) > 0 {
						st.Listen = listen
					}
					if !ok {
						unhealthy := false
						st.Healthy = &unhealthy
						if st.Problem == "" {
							st.Problem = prob
						}
					}
				} else if svcs, err := a.composePS(composeSpec.Project); err == nil && len(svcs) > 0 {
					st.ComposeServices = svcs
				}
			}
		}
		if p.Load == "not-found" {
			st.Problem = "单元不存在"
		}
		if p.Active == "active" && (s.Health.TCP != "" || s.Health.HTTP != "") {
			ok := a.Sys.Probe(s.Health) == nil
			if st.Healthy == nil || *st.Healthy {
				st.Healthy = &ok
			}
		}
		if st.Current == nil {
			for _, c := range s.Conflict {
				if cp := a.unitProps(c); isRunning(cp) {
					st.Problem = "未接管，旧服务 " + c + " 在运行"
				}
			}
		}
	} else if st.Current != nil {
		if s.Health.TCP != "" || s.Health.HTTP != "" {
			ok := a.Sys.Probe(s.Health) == nil
			st.Healthy = &ok
		}
		st.Sites, st.Listen, st.Serving = a.staticServing(s, nginx)
		st.Port = healthPort(s.Health)
	}
	if s.Type != proto.TypeStatic {
		st.HTTPS = a.backendHTTPSStatus(s)
	}
	if _, err := os.Stat(a.zdPendingFile(s.Name)); !os.IsNotExist(err) {
		st.Problem = "双槽切换未完成，请核实入口、槽位及运行版本"
	} else if s.ZD != nil && st.Current != nil && st.Active == "active" {
		if slot := a.activeSlot(s); slot < 0 {
			st.Problem = "双槽运行记录缺失"
		} else if err := a.checkZDProxy(s, s.ZD.Slots[slot].Port); err != nil {
			st.Problem = err.Error()
		}
	}
	return st
}

// healthPort 健康检查里的端口（tcp 的 host:port，或 http 地址里的端口）。
func healthPort(h proto.Health) string {
	if h.TCP != "" {
		if _, p, err := net.SplitHostPort(h.TCP); err == nil {
			return p
		}
	}
	if h.HTTP != "" {
		if u, err := url.Parse(h.HTTP); err == nil {
			if p := u.Port(); p != "" {
				return p
			}
		}
	}
	return ""
}

func (a *Agent) releases() int {
	var out []proto.AppReleases
	for i := range a.req.Apps {
		s := &a.req.Apps[i]
		cur := a.current(s.Name)
		ids := a.listReleases(s.Name)
		prev := a.previousGoodFrom(s.Name, cur, ids)
		ar := proto.AppReleases{App: s.Name, Legacy: a.hasLegacy(s), Previous: &prev}
		if ar.Legacy && s.SiteDir != "" {
			ar.LegacyLabel = "接管前的网站文件"
		}
		if a.req.Detail && cur != "" {
			if b, err := os.ReadFile(a.verFile(s.Name, cur, "unit.service")); err == nil {
				ar.Unit = string(b)
			}
		}
		for _, id := range ids {
			ar.Releases = append(ar.Releases, proto.ReleaseInfo{ReleaseMeta: *a.readMeta(s.Name, id), Current: id == cur,
				Failed: a.isFailed(s.Name, id), LogRuns: a.countArchivedRuns(s.Name, id)})
		}
		out = append(out, ar)
	}
	return a.result(proto.CodeOK, "", out)
}

// ---------------------------------------------------------------- preflight

func (a *Agent) preflight() int {
	p := proto.Preflight{
		Arch: runtime.GOARCH, UID: os.Getuid(), Users: map[string]bool{}, Commands: map[string]string{},
		ExistingUnits: map[string]string{}, AgentVersion: Version, ProtoVersion: proto.Version,
	}
	p.OS = osRelease()
	if out, err := exec.Command("uname", "-r").Output(); err == nil {
		p.Kernel = strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("systemctl", "--version").Output(); err == nil {
		f := strings.Fields(string(out))
		if len(f) >= 2 {
			p.Systemd, _ = strconv.Atoi(f[1])
		}
	}
	if seInfo := a.probeSELinux(); seInfo != nil {
		p.SELinuxInfo = seInfo
		p.SELinux = seInfo.Runtime
	} else if out, err := exec.Command("getenforce").Output(); err == nil {
		p.SELinux = strings.TrimSpace(string(out))
	}
	need := map[string]bool{}
	hasService := false
	access := map[string]error{} // 各应用共用的权限测试结果
	for i := range a.req.Apps {
		s := &a.req.Apps[i]
		if s.NginxInstance != "" {
			if _, err := a.hostingInstance(s); err != nil {
				p.Problems = append(p.Problems, s.Name+"："+err.Error())
			}
			hasService = true
		}
		if isService(s) {
			hasService = true
			if a.req.FixPerms != FixApply {
				a.checkServiceRequirements(s, &p)
			}
			if !proto.IsContainer(s.Type) || s.User != "" {
				if _, ok := p.Users[s.User]; !ok {
					_, _, err := a.Sys.LookupUser(s.User)
					switch {
					case err == nil:
					case a.req.FixPerms == FixPlan: // 自动修正时一并处理：plan 只列出，apply 时创建
						p.Fixable = append(p.Fixable, "创建运行用户 "+s.User)
					case a.req.FixPerms == FixApply:
						if err = a.createRunUser(s.User); err == nil {
							p.Fixed = append(p.Fixed, "创建运行用户 "+s.User)
						} else {
							p.Problems = append(p.Problems, err.Error())
						}
					default:
						p.Problems = append(p.Problems, fmt.Sprintf("运行用户 %s 不存在（可执行：useradd -r -m -s /sbin/nologin %s）", s.User, s.User))
					}
					p.Users[s.User] = err == nil
				}
				if !proto.IsContainer(s.Type) && p.Users[s.User] && p.UID == 0 {
					a.checkServiceAccess(s, &p, access)
				}
			}
			if b, err := os.ReadFile(a.unitPath(s.Unit)); err == nil {
				if strings.HasPrefix(string(b), ManagedMarker) {
					p.ExistingUnits[s.Unit] = "managed"
				} else {
					p.ExistingUnits[s.Unit] = "foreign"
					p.Warnings = append(p.Warnings, fmt.Sprintf("%s 已存在且不是 ferry 生成的：首次部署会接管它（原文件保存在 apps/%s/legacy/，可 rollback --to legacy）", s.Unit, s.Name))
				}
			}
			for _, c := range s.Conflict {
				if _, err := os.Stat(a.unitPath(c)); err == nil {
					p.ExistingUnits[c] = "conflict"
				}
			}
		}
		if s.Type == proto.TypeStatic && !servedStatic(s) && s.NginxInstance == "" {
			a.checkStaticServing(s, &p)
		}
		if s.HTTPS != nil {
			if err := a.checkBackendHTTPS(s); err != nil {
				p.Warnings = append(p.Warnings, s.Name+" HTTPS："+err.Error())
			}
		}
		if s.Type == proto.TypeStatic && s.Reload != "" {
			if f := strings.Fields(s.Reload); len(f) > 0 {
				need[f[0]] = true
			}
			if s.Link != "" {
				if fi, err := os.Lstat(s.Link); err == nil && fi.Mode()&os.ModeSymlink == 0 {
					p.Problems = append(p.Problems, fmt.Sprintf("%s 已存在且不是符号链接：先移走（ferry 会把它变成指向 current 的链接）", s.Link))
				}
			}
		}
	}
	if hasService {
		need["systemctl"], need["journalctl"] = true, true
		if p.Systemd == 0 {
			p.Problems = append(p.Problems, "没有 systemd")
		}
	}
	for c := range need {
		path, _ := exec.LookPath(c)
		p.Commands[c] = path
		if path == "" {
			p.Problems = append(p.Problems, "缺少命令 "+c)
		}
	}
	if p.UID != 0 {
		p.Problems = append(p.Problems, "agent 需要以 root 运行（非 root 登录请在目标上设置 sudo: true）")
	}
	if p.SELinux == "Enforcing" {
		homeDeploy := strings.HasPrefix(a.req.Root, "/home/")
		for _, r := range a.appRoots {
			if strings.HasPrefix(r, "/home/") {
				homeDeploy = true
				break
			}
		}
		if homeDeploy {
			if p.SELinuxInfo != nil && p.SELinuxInfo.StrictInit {
				p.Warnings = append(p.Warnings, "SELinux 为 Enforcing 且部署目录位于 /home 下：该系统对 systemd（init_t）策略极严，/home 下的程序、环境文件读写与服务联网极易被拦截，建议改用 /opt 或将 SELinux 切换为 Permissive（并持久化）")
			} else {
				p.Warnings = append(p.Warnings, "SELinux 为 Enforcing 且部署目录位于 /home 下：/home 下文件默认是 user_home_t，systemd 执行程序或读取环境文件可能被拦截，建议改用 /opt 或调整 SELinux 策略")
			}
		} else {
			p.Warnings = append(p.Warnings, "SELinux 为 Enforcing：若服务因权限无法启动，检查部署目录的安全上下文")
		}
	}
	if p.SELinuxInfo != nil && p.SELinuxInfo.Mismatch {
		switch p.SELinuxInfo.MismatchKind {
		case "reboot-enforcing":
			p.Warnings = append(p.Warnings, fmt.Sprintf("高危：当前 SELinux 运行态为 %s，但 %s 仍为 SELINUX=enforcing——服务器重启后会恢复 Enforcing，可能导致服务与软件自启失败，请及时同步配置", p.SELinuxInfo.Runtime, p.SELinuxInfo.ConfigPath))
		case "lsm-inactive-enforcing":
			p.Warnings = append(p.Warnings, fmt.Sprintf("提示：当前内核未激活 SELinux LSM（运行态 Disabled），但 %s 仍写着 SELINUX=enforcing；升级内核或修改 GRUB 时需注意", p.SELinuxInfo.ConfigPath))
		case "reboot-permissive", "reboot-disabled":
			p.Warnings = append(p.Warnings, fmt.Sprintf("SELinux 运行态（%s）与 %s（%s）不一致，重启后模式会变化", p.SELinuxInfo.Runtime, p.SELinuxInfo.ConfigPath, p.SELinuxInfo.Config))
		}
	}

	a.checkJavas(&p)
	a.checkDirRuntimes(&p)
	a.checkDockerPreflight(&p)
	p.Runtimes = a.installedRuntimes()
	var pinLinks []string
	for _, s := range a.req.Apps {
		if s.RuntimeVersion != "" {
			pinLinks = append(pinLinks, proto.JavaPinLink(s.RuntimeVersion))
		}
	}
	p.JDKs, p.JavaPins = a.installedJDKs(pinLinks)
	p.Nginx = a.installedNginx()
	free, owner, used := a.checkRootDir(a.req.Root, &p)
	p.RootFreeMB, p.RootOwner, p.DeployRootUsed = free, owner, used
	// 应用单独设置的部署根目录：同样检查；同一个目录的应用合在一起
	var order []string
	byRoot := map[string]*proto.RootInfo{}
	for _, s := range a.req.Apps {
		r := a.appRoots[s.Name]
		if r == "" {
			continue
		}
		if ri := byRoot[r]; ri != nil {
			ri.Apps = append(ri.Apps, s.Name)
		} else {
			free, _, _ := a.checkRootDir(r, &p)
			byRoot[r] = &proto.RootInfo{Path: r, Apps: []string{s.Name}, FreeMB: free}
			order = append(order, r)
		}
		// 以前部署在目标的部署根目录下：不会搬过来
		old := filepath.Join(a.req.Root, "apps", s.Name, dirVersions)
		if !realDir(old) {
			old = filepath.Join(a.req.Root, "apps", s.Name, "releases")
		}
		if run := filepath.Join(a.req.Root, "apps", s.Name, dirRunning); realDir(run) {
			old = run
		}
		if ents, err := os.ReadDir(old); err == nil && len(ents) > 0 {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s 改到 %s 部署：%s 下原有的 %d 个版本不会搬过去，也不能回滚到它们（确认后可手动删除）", s.Name, r, old, len(ents)))
		}
	}
	for _, r := range order {
		p.AppRoots = append(p.AppRoots, *byRoot[r])
	}
	return a.result(proto.CodeOK, "", p)
}

// checkRootDir 检查部署根目录：它及其上级必须归 root 且其他用户不可写，否则 root 运行的 agent 可能被符号链接劫持。
// 问题与提示记到 p 里；返回所在分区的剩余空间、（最近一级已存在的目录的）属主、目录是否已存在。
func (a *Agent) checkRootDir(root string, p *proto.Preflight) (freeMB int64, owner string, used bool) {
	existing := root
	if _, err := os.Stat(existing); err == nil {
		used = true
	}
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		existing = parent
	}
	freeMB = diskFreeMB(existing)
	if freeMB >= 0 && freeMB < 1024 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("部署目录 %s 所在分区只剩 %d MB", root, freeMB))
	}
	for d := existing; ; d = filepath.Dir(d) {
		uid, mode, err := ownerOf(d)
		if err == nil {
			if d == existing {
				owner = strconv.Itoa(uid)
			}
			if mode&os.ModeSymlink != 0 {
				if d == root {
					p.Problems = append(p.Problems, d+" 是符号链接")
					break
				}
				if uid != 0 {
					p.Problems = append(p.Problems, fmt.Sprintf("%s 是非 root 所有的符号链接（属主 uid %d），不能作为部署根目录的上级", d, uid))
					break
				}
				if filepath.Dir(d) == d {
					break
				}
				continue
			}
			if uid != 0 || mode.Perm()&0o022 != 0 && mode&os.ModeSticky == 0 {
				if a.req.FixPerms != "" {
					if desc, ok := a.fixRootDir(root, d, a.req.FixPerms == FixApply); ok {
						if a.req.FixPerms == FixApply {
							p.Fixed = append(p.Fixed, desc)
						} else {
							p.Fixable = append(p.Fixable, desc)
						}
						if filepath.Dir(d) == d {
							break
						}
						continue
					}
				}
				p.Problems = append(p.Problems, fmt.Sprintf("%s 不安全（属主 uid %d，权限 %s）：部署根目录及其上级必须归 root 且其他用户不可写，建议用 /opt/<项目>", d, uid, mode.Perm()))
				break
			}
			if mode&os.ModeSticky != 0 {
				p.Problems = append(p.Problems, d+" 是公共可写目录，不能作为部署根目录的上级")
				break
			}
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return freeMB, owner, used
}

func osRelease() string {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return runtime.GOOS
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return runtime.GOOS
}

// 跨类型回滚后，项目配置可能仍然描述另一个版本。按已安装的单元启停、展示，
// 防止「启动」直接执行 oneshot，或「停止」留下正在计时的任务。
func (a *Agent) useInstalledJob(s *proto.AppSpec) error {
	if !isService(s) || s.ZD != nil || s.Unit == "" {
		return nil
	}
	text, err := os.ReadFile(a.unitPath(s.Unit))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(text), ManagedMarker) {
		return nil
	}
	if !jobUnitText(text) {
		s.Job = nil
		return nil
	}
	prevTimeout := 0
	prevRunOnDeploy := false
	if s.Job != nil {
		prevTimeout = s.Job.TimeoutSec
		prevRunOnDeploy = s.Job.RunOnDeploy
	}
	job := &proto.JobSpec{Timer: jobTimer(s.Unit), TimeoutSec: prevTimeout, RunOnDeploy: prevRunOnDeploy}
	if job.TimeoutSec == 0 {
		for _, v := range unitValues(string(text), "TimeoutStartSec") {
			if n, perr := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(v), "s")); perr == nil && n > 0 {
				job.TimeoutSec = n
				break
			}
		}
	}
	if timer, err := os.ReadFile(a.unitPath(job.Timer)); err == nil {
		for _, line := range strings.Split(string(timer), "\n") {
			if schedule, ok := strings.CutPrefix(strings.TrimSpace(line), "OnCalendar="); ok {
				job.Schedule = append(job.Schedule, schedule)
			}
		}
	}
	s.Job = job
	return nil
}

// jobFor 版本 id 是定时任务时它的定时器（配置里现在的 job，或那个版本保存的定时器）；不是定时任务时为 nil。
func (a *Agent) jobFor(s *proto.AppSpec, id string) *proto.JobSpec {
	text := a.jobTimerText(s, id)
	if text == nil {
		return nil
	}
	if s.Job != nil {
		j := *s.Job
		j.Timer = jobTimer(s.Unit)
		j.TimerText = string(text)
		return &j
	}
	return &proto.JobSpec{Timer: jobTimer(s.Unit), TimerText: string(text)}
}
