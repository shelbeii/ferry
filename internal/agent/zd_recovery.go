package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// 在同一部署锁下更新。Finishing 之前入口可能已经变化，不能只根据 slot 猜测当前服务。
type zdPending struct {
	ID, Prev, Unit, OldUnit, Proxy string
	Slot, Port, OldPort            int
	Started                        time.Time
	Finishing                      bool
	OldActiveZD                    bool
	Rollback                       bool `json:"Rollback,omitempty"`
}

func (a *Agent) zdPendingFile(app string) string {
	return filepath.Join(a.appMetaDir(app), "slot-pending")
}

func (a *Agent) checkZDProxy(s *proto.AppSpec, port int) error {
	zd := s.ZD
	if zd.ProxyUnit != "" {
		conf := strings.ReplaceAll(zd.ProxyConf, proto.ProxyPort, strconv.Itoa(port))
		if h := s.HTTPS; h != nil && h.Instance == "" && a.readBackendHTTPS(s.Name).Unit != "" {
			upstream := strings.ReplaceAll(h.Upstream, proto.ProxyPort, strconv.Itoa(port))
			conf = strings.ReplaceAll(h.Config, proto.BackendHTTPSUpstream, upstream)
		}
		if !sameFile(filepath.Join(a.appMetaDir(s.Name), "proxy.conf"), []byte(conf)) {
			return fmt.Errorf("入口配置未指向预期槽位端口 %d", port)
		}
		if a.Sys.UnitProps(zd.ProxyUnit).Active != "active" {
			return fmt.Errorf("入口 %s 未正常运行", zd.ProxyUnit)
		}
		if zd.ProxyTCP != "" {
			if err := a.Sys.Probe(proto.Health{TCP: zd.ProxyTCP}); err != nil {
				return fmt.Errorf("入口探测失败：%w", err)
			}
		}
	}
	if s.HTTPS != nil && s.HTTPS.Instance != "" {
		st := a.readBackendHTTPS(s.Name)
		if st.Instance != s.HTTPS.Instance || st.Unit == "" || a.Sys.UnitProps(st.Unit).Active != "active" {
			return errors.New("托管 HTTPS 入口未确认运行")
		}
		in, err := a.loadHostingInstance(s.HTTPS.Instance)
		if err != nil || in == nil || in.Hosting == nil {
			return fmt.Errorf("托管 HTTPS 实例 %s 配置不可用", s.HTTPS.Instance)
		}
		if in.Unit != st.Unit {
			return errors.New("托管 HTTPS 入口单元不匹配")
		}
		siteConf := a.nginxSitePath(s, in)
		upstream := strings.ReplaceAll(s.HTTPS.Upstream, proto.ProxyPort, strconv.Itoa(port))
		wantConf := strings.ReplaceAll(s.HTTPS.Config, proto.BackendHTTPSUpstream, upstream)
		if !sameFile(siteConf, []byte(wantConf)) {
			return fmt.Errorf("托管 HTTPS 站点配置未指向预期槽位端口 %d", port)
		}
	}
	return nil
}

func (a *Agent) checkZDServing(s *proto.AppSpec, p zdPending) error {
	sl := s.ZD.Slots[p.Slot]
	link, err := a.Sys.ReadLink(a.slotDir(s.Name, sl.Name))
	if err != nil || link != filepath.Join("..", dirVersions, p.ID) {
		return fmt.Errorf("槽位 %s 未指向 %s", sl.Name, p.ID)
	}
	if a.Sys.UnitProps(sl.Unit).Active != "active" {
		return fmt.Errorf("新单元 %s 未正常运行", sl.Unit)
	}
	if err := a.Sys.Probe(sl.Health); err != nil {
		return err
	}
	return a.checkZDProxy(s, sl.Port)
}

// 切回失败时不能停掉可能仍在承接请求的新实例。
func (a *Agent) restoreZDRoute(s *proto.AppSpec, p zdPending) error {
	old := s.ZD.Slots[1-p.Slot]
	if old.Unit != p.OldUnit || old.Port != p.OldPort || a.Sys.UnitProps(old.Unit).Active != "active" {
		return errors.New("旧单元未确认在运行")
	}
	oldHealth := proto.Health{}
	if p.OldActiveZD || (p.Prev != "" && a.activeSlot(s) >= 0) {
		oldHealth = old.Health
	}
	oldSpec := *s
	oldSpec.Unit = old.Unit
	if cur, err := a.currentProbe(&oldSpec, p.Prev); err != nil {
		return fmt.Errorf("无法核实旧槽位健康检查配置：%w", err)
	} else if !cur.Unknown {
		oldHealth = cur.Health
	}
	if oldHealth.TCP != "" || oldHealth.HTTP != "" {
		if err := a.Sys.Probe(oldHealth); err != nil {
			return err
		}
	}
	if s.ZD.ProxyUnit != "" {
		if err := a.switchZDProxy(s, old.Port); err != nil {
			return err
		}
	}
	if s.HTTPS != nil && s.HTTPS.Instance != "" {
		if err := a.applyBackendHTTPS(s, old.Port); err != nil {
			return err
		}
	}
	return a.checkZDProxy(s, old.Port)
}

func (a *Agent) commitZD(s *proto.AppSpec, p zdPending) error {
	sl := s.ZD.Slots[p.Slot]
	if err := a.zdFinish(s, p.ID, p.Prev, sl.Name, p.Started); err != nil {
		return err
	}
	link, err := a.Sys.ReadLink(a.runningDir(s.Name))
	if err != nil || link != filepath.Join(dirVersions, p.ID) || a.current(s.Name) != p.ID || a.activeSlot(s) != p.Slot {
		return errors.New("running、版本或槽位复核失败")
	}
	var mark runMark
	if !readJSON(a.runFilePath(s.Name), &mark) || mark.Release != p.ID || !mark.Start.Equal(p.Started.Add(-time.Second)) {
		return errors.New("运行时间记录复核失败")
	}
	if err := a.checkZDServing(s, p); err != nil {
		return err
	}
	if err := a.saveAppHealth(s.Name, sl.Unit, sl.Health); err != nil {
		return fmt.Errorf("保存活动槽位的健康检查失败：%w", err)
	}
	return os.Remove(a.zdPendingFile(s.Name))
}

// 新进程在部署、回滚或启停前处理未完成的切换，绝不先清理推测为空的槽位。
func (a *Agent) reconcileZD(s *proto.AppSpec) error {
	path := a.zdPendingFile(s.Name)
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		a.applySlot(s)
		return nil
	}
	if err != nil {
		return err
	}
	var p zdPending
	manual := fmt.Errorf("%s 双槽路由待核实，请检查 %s、运行单元和入口后重试", s.Name, path)
	if json.Unmarshal(b, &p) != nil || s.ZD == nil || p.Slot < 0 || p.Slot > 1 || !reID.MatchString(p.ID) || p.Started.IsZero() ||
		(p.Prev != "" && !reID.MatchString(p.Prev)) {
		return manual
	}
	sl := s.ZD.Slots[p.Slot]
	cur := a.current(s.Name)
	if p.Unit != sl.Unit || p.Port != sl.Port || p.Proxy != s.ZD.ProxyUnit || (cur != p.Prev && cur != p.ID) ||
		(p.OldUnit != "" && p.OldUnit != s.ZD.Slots[1-p.Slot].Unit) {
		return manual
	}
	if p.Finishing && (p.OldUnit == "" || !isRunning(a.Sys.UnitProps(p.OldUnit))) {
		if err := a.checkZDServing(s, p); err != nil {
			return fmt.Errorf("%w：%v", manual, err)
		}
		// 崩溃可能发生在停旧槽位之后、清理延迟定时器/禁用旧槽位/启用新槽位自启之前：幂等补齐并严格校验每步错误
		if p.OldUnit != "" {
			if err := a.removeManagedTimer(bootTimer(p.OldUnit)); err != nil {
				return fmt.Errorf("清理旧槽位延迟定时器失败：%w", err)
			}
			if err := a.Sys.Systemctl("disable", p.OldUnit); err != nil {
				return fmt.Errorf("停用旧槽位自启失败：%w", err)
			}
		}
		if err := a.autostart(s, sl.Unit); err != nil {
			return fmt.Errorf("新槽位自启设置失败：%w", err)
		}
		if err := a.markStopped(s.Name, false); err != nil {
			return fmt.Errorf("更新应用运行标记失败：%w", err)
		}
		if err := a.commitZD(s, p); err != nil {
			return fmt.Errorf("版本已切换，记录待修复：%w", err)
		}
		a.info(proto.EvSwitch, s.Name, "已补全槽位 %s 的运行记录 %s", sl.Name, p.ID)
	} else {
		if p.OldUnit == "" || cur != p.Prev || a.activeSlot(s) != 1-p.Slot {
			return manual
		}
		old := s.ZD.Slots[1-p.Slot]
		link, err := a.Sys.ReadLink(a.slotDir(s.Name, old.Name))
		if err != nil || link != filepath.Join("..", dirVersions, p.Prev) {
			return manual
		}
		if err := a.restoreZDRoute(s, p); err != nil {
			return fmt.Errorf("%w：%v", manual, err)
		}
		if err := a.Sys.Systemctl("stop", p.Unit); err != nil || isRunning(a.Sys.UnitProps(p.Unit)) {
			return manual
		}
		if !p.Rollback {
			a.markFailed(s.Name, p.ID)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		a.info(proto.EvRollback, s.Name, "已复核并恢复旧槽位入口 %s", p.Prev)
	}
	a.applySlot(s)
	return nil
}
