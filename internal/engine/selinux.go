package engine

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/captain/ferry/internal/proto"
)

// SELinuxBlockedError 操作因 SELinux 策略拦截失败时的结构化错误，桌面端据此自动弹出快捷处理窗口并支持一键重试。
type SELinuxBlockedError struct {
	Target string
	Block  proto.SELinuxBlock
	Msg    string
}

func (e *SELinuxBlockedError) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	if e.Block.Summary != "" {
		return e.Block.Summary
	}
	return "操作被 SELinux 拦截"
}

// JSONDetail --json 输出的附加信息。
func (e *SELinuxBlockedError) JSONDetail() map[string]any {
	return map[string]any{
		"kind":    "selinux-blocked",
		"target":  e.Target,
		"selinux": e.Block,
	}
}

// extractSELinuxError 从 agent 失败响应的 Data 中提取结构化的 SELinux 阻塞详情。
func extractSELinuxError(target string, data json.RawMessage, fallback string) error {
	if len(data) == 0 {
		return nil
	}
	var fd proto.FailDetail
	if err := json.Unmarshal(data, &fd); err != nil || fd.SELinux == nil {
		return nil
	}
	msg := fallback
	if msg == "" {
		msg = fd.SELinux.Summary
	}
	return &SELinuxBlockedError{
		Target: target,
		Block:  *fd.SELinux,
		Msg:    msg,
	}
}

// withSELinuxTarget 连接目标以执行 SELinux 查询或管理；对「新建连接」（Plain）按副本启用 agent 与已配置的 sudo，
// 既支持在独立连接页管理 SELinux，又避免原地改写缓存的配置对象。
func (e *Engine) withSELinuxTarget(target string, fn func(*session) error) error {
	t0, err := e.File.Target(target)
	if err != nil {
		return err
	}
	t := t0
	if t0.Plain {
		cp := *t0
		cp.Plain = false
		cp.Sudo = cp.User != "root" && cp.SudoAuth != "disabled"
		if cp.Root == "" {
			cp.Root = "/opt/ferry"
		}
		if cp.FerryDir == "" {
			cp.FerryDir = AgentDir
		}
		t = &cp
	}
	s, err := e.connect(t)
	if err != nil {
		return err
	}
	defer s.close()
	return fn(s)
}

// SELinuxStatus 查看目标服务器的 SELinux 运行态、持久化配置与可选近期 AVC 拒绝日志。
func (e *Engine) SELinuxStatus(target string, includeAVCs bool) (*proto.SELinuxStatus, error) {
	var out proto.SELinuxStatus
	err := e.withSELinuxTarget(target, func(s *session) error {
		return s.callData("selinux", &proto.Request{
			SELinux: &proto.SELinuxReq{Action: "status", IncludeAVCs: includeAVCs},
		}, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SELinuxSetMode 切换目标服务器的 SELinux 模式（permissive 或 enforcing），persist=true 时同步备份并更新 /etc/selinux/config。
func (e *Engine) SELinuxSetMode(target, mode string, persist bool) (*proto.SELinuxStatus, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "permissive" && mode != "enforcing" {
		return nil, fmt.Errorf("SELinux 模式只能设为 permissive 或 enforcing：%q", mode)
	}
	var out proto.SELinuxStatus
	err := e.withSELinuxTarget(target, func(s *session) error {
		if err := e.checkDeployer(s.t, "调整 SELinux"); err != nil {
			return err
		}
		if s.t.Production && !e.Yes {
			scope := "仅临时生效"
			if persist {
				scope = "并持久化写入 /etc/selinux/config"
			}
			if !e.confirmProduction(fmt.Sprintf("将生产服务器 %s 的 SELinux 切换为 %s（%s）？", s.t.Name, mode, scope), []string{s.t.Name}) {
				return ErrCanceled
			}
		}
		return s.callData("selinux", &proto.Request{
			SELinux: &proto.SELinuxReq{Action: "set-mode", Mode: mode, Persist: persist},
		}, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SELinuxSyncConfig 将目标服务器的 /etc/selinux/config 同步为与当前运行态一致（不改变当前运行态，消除重启错配隐患）。
func (e *Engine) SELinuxSyncConfig(target string) (*proto.SELinuxStatus, error) {
	var out proto.SELinuxStatus
	err := e.withSELinuxTarget(target, func(s *session) error {
		if err := e.checkDeployer(s.t, "同步 SELinux 配置"); err != nil {
			return err
		}
		if s.t.Production && !e.Yes {
			if !e.confirmProduction(fmt.Sprintf("将生产服务器 %s 的 /etc/selinux/config 同步为与当前运行态一致？", s.t.Name), []string{s.t.Name}) {
				return ErrCanceled
			}
		}
		return s.callData("selinux", &proto.Request{
			SELinux: &proto.SELinuxReq{Action: "sync-config"},
		}, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SELinuxApplyFix 在保持 Enforcing 模式下补齐指定程序/环境文件/目录/端口/布尔值的 SELinux 策略。
func (e *Engine) SELinuxApplyFix(target string, fix proto.SELinuxFixSpec) (*proto.SELinuxStatus, error) {
	if fix.Empty() {
		return nil, fmt.Errorf("没有需要应用的 SELinux 策略项")
	}
	var out proto.SELinuxStatus
	err := e.withSELinuxTarget(target, func(s *session) error {
		if err := e.checkDeployer(s.t, "调整 SELinux 策略"); err != nil {
			return err
		}
		if s.t.Production && !e.Yes {
			if !e.confirmProduction(fmt.Sprintf("在生产服务器 %s 上应用 SELinux 策略规则？", s.t.Name), []string{s.t.Name}) {
				return ErrCanceled
			}
		}
		r, err := s.call("selinux", &proto.Request{
			SELinux: &proto.SELinuxReq{Action: "apply-fix", Fix: &fix},
		})
		if err != nil {
			return err
		}
		switch r.RC {
		case proto.CodeOK:
			if len(r.Data) > 0 {
				return json.Unmarshal(r.Data, &out)
			}
			return nil
		case proto.CodeConfirm:
			var c proto.SwChanges
			_ = json.Unmarshal(r.Data, &c)
			return &PkgChangesError{Target: s.t.Name, Packages: c.Packages, Changes: c.Changes, Msg: r.Msg}
		default:
			return &AgentError{Cmd: "selinux", RC: r.RC, Msg: r.Msg}
		}
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
