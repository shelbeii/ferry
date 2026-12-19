package agent

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"github.com/captain/ferry/internal/proto"
)

// 时间表、是否开机启用和本次是否正在计时是三个独立状态。切换成另一种
// 服务时还会改动延迟自启定时器，因此在停止旧版本之前一起保存。
type serviceBeforeSwitch struct {
	unit    []byte
	probe   appHealth
	props   UnitProps
	job     bool
	stopped bool
	timers  []timerBeforeSwitch
}

type timerBeforeSwitch struct {
	name    string
	text    []byte
	enabled string
	active  bool // 切换前需要暂停
	resume  bool // 回退时才判断是否可以重新启动
}

func (a *Agent) serviceBefore(s *proto.AppSpec) (serviceBeforeSwitch, error) {
	var old serviceBeforeSwitch
	current := a.current(s.Name)
	probe, err := a.releaseProbe(s, current)
	if err != nil {
		return old, err
	}
	old.probe = probe
	unit, err := os.ReadFile(a.unitPath(s.Unit))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return old, err
	}
	old.unit, old.props, old.job = unit, a.Sys.UnitProps(s.Unit), jobUnitText(unit)
	if !old.job {
		if err := a.preserveProbe(s, current, probe); err != nil {
			return old, fmt.Errorf("保留旧版本探针失败：%w", err)
		}
	}
	flag, err := os.Lstat(stoppedFile(a.meta(), s.Name))
	if err != nil && !os.IsNotExist(err) {
		return old, err
	}
	if flag != nil && !flag.Mode().IsRegular() {
		return old, fmt.Errorf("%s 的手动停止标记异常，请检查", s.Name)
	}
	old.stopped = flag != nil
	if unit != nil && (old.props.Active == "" || old.props.Enabled == "") {
		return old, fmt.Errorf("无法确认服务 %s 的状态", s.Unit)
	}
	for _, name := range []string{jobTimer(s.Unit), bootTimer(s.Unit)} {
		t := timerBeforeSwitch{name: name}
		text, err := os.ReadFile(a.unitPath(name))
		switch {
		case errors.Is(err, os.ErrNotExist):
			// 记录原先不存在，回退时只清理本次新建的定时器。
		case err != nil:
			return old, err
		case !bytes.HasPrefix(text, []byte(ManagedMarker)):
			if name == jobTimer(s.Unit) && (old.job || isJob(s)) {
				return old, fmt.Errorf("%s 已由其他程序管理，无法安全切换", name)
			}
			continue
		default:
			p := a.Sys.UnitProps(name)
			if p.Active == "" || p.Enabled == "" {
				return old, fmt.Errorf("无法确认定时器 %s 的状态", name)
			}
			t.text, t.enabled, t.active = text, p.Enabled, isRunning(p)
			// 旧版停止服务只 disable，开机定时器可能仍为 active (elapsed)。
			// 重新 start 已到期的 OnBootSec 会立即触发服务，只恢复尚在等待的计时。
			t.resume = t.active && !old.stopped
			if name == bootTimer(s.Unit) {
				t.resume = t.resume && p.Sub == "waiting" && !isRunning(old.props)
			}
			if old.stopped {
				t.enabled = "disabled"
			}
		}
		old.timers = append(old.timers, t)
	}
	return old, nil
}

// 停止调度后才可以更换服务文件，避免旧定时器在切换中触发另一个版本。
func (a *Agent) pauseSchedule(old serviceBeforeSwitch) error {
	for i, t := range old.timers {
		if !t.active {
			continue
		}
		err := a.Sys.Systemctl("stop", t.name)
		if err == nil && a.Sys.UnitProps(t.name).Active != "inactive" {
			err = fmt.Errorf("未确认定时器 %s 已停止", t.name)
		}
		if err != nil {
			// 后一个定时器停不下来时，前面已暂停的调度也要恢复。
			for _, prev := range old.timers[:i] {
				if prev.resume {
					err = errors.Join(err, a.Sys.Systemctl("start", prev.name))
				}
			}
			return err
		}
	}
	return nil
}

// systemctl disable 默认只清除持久链接。仅在 /run 启用的单元需要 --runtime。
// 两类链接可能同时存在，移除持久链接后重新读取，避免掩盖临时链接。
func (a *Agent) disableUnit(unit string, now bool) error {
	args := []string{"disable"}
	if now {
		args = append(args, "--now")
	}
	if a.Sys.UnitProps(unit).Enabled != "enabled-runtime" {
		if err := a.Sys.Systemctl(append(args, unit)...); err != nil {
			return err
		}
		switch got := a.Sys.UnitProps(unit).Enabled; got {
		case "", "enabled":
			return fmt.Errorf("无法确认 %s 的持久启用链接已清除（%s）", unit, got)
		case "enabled-runtime":
			// 持久链接清除后露出了临时链接。
		default:
			return nil
		}
	}
	if err := a.Sys.Systemctl(append(args, "--runtime", unit)...); err != nil {
		return err
	}
	if got := a.Sys.UnitProps(unit).Enabled; got == "enabled-runtime" || got == "enabled" || got == "" {
		return fmt.Errorf("无法确认 %s 的临时启用链接已清除（%s）", unit, got)
	}
	return nil
}

func (a *Agent) restoreEnabled(unit, state string) error {
	current := a.Sys.UnitProps(unit).Enabled
	if current == "" {
		return fmt.Errorf("无法确认 %s 的启用状态", unit)
	}
	if current == state || (current == "static" && state == "disabled") {
		return nil
	}
	// 服务和定时器重新安装后可能有不同的自启链接，先移除本次部署的链接。
	if current == "enabled" || current == "enabled-runtime" {
		if err := a.disableUnit(unit, false); err != nil {
			return err
		}
	}
	var err error
	switch state {
	case "enabled":
		err = a.Sys.Systemctl("enable", unit)
	case "enabled-runtime":
		err = a.Sys.Systemctl("enable", "--runtime", unit)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	if got := a.Sys.UnitProps(unit).Enabled; got != state {
		return fmt.Errorf("%s 的启用状态未恢复（期望 %s，实际 %s）", unit, state, got)
	}
	return nil
}

func (a *Agent) restoreTimer(app string, t timerBeforeSwitch) error {
	p := a.unitPath(t.name)
	if t.text == nil {
		if err := a.removeManagedTimer(t.name); err != nil {
			return err
		}
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("无法确认定时器 %s 已移除", t.name)
		}
		return nil
	}
	if err := a.installUnit(app, t.name, t.text); err != nil {
		return err
	}
	if err := a.restoreEnabled(t.name, t.enabled); err != nil {
		return err
	}
	action := "stop"
	if t.resume {
		action = "start"
	}
	if err := a.Sys.Systemctl(action, t.name); err != nil {
		return err
	}
	got := a.Sys.UnitProps(t.name)
	if got.Enabled != t.enabled || (t.resume && got.Active != "active") ||
		(!t.resume && got.Active != "inactive") || !sameFile(p, t.text) {
		return fmt.Errorf("定时器 %s 未恢复到切换前的状态", t.name)
	}
	return nil
}
