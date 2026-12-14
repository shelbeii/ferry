package config

import (
	"fmt"
	"strings"
	"time"
)

// Rollout 一次部署到多台服务器时（ferry deploy a,b,c，或桌面版多选）怎么切换。不写 = 一台一台切换，一台失败就停。
type Rollout struct {
	// Batch 一次切换几台（同一批同时切换，批与批之间一批做完再做下一批），默认 1
	Batch int `yaml:"batch"`
	// Canary 先切换几台，成功后暂停，确认了再部署其余的；0 = 不暂停（默认）
	Canary int `yaml:"canary"`
	// Observe 先切换的那几台上线后观察多久（这期间健康检查一直要通过才继续），默认不观察
	Observe *Duration `yaml:"observe"`
	// OnFailure 有一台失败时：stop 停下，后面的不部署（默认）；rollback 再把这次已经切换的回滚到部署前的版本；continue 忽略失败，继续部署其余服务器
	OnFailure string `yaml:"onFailure"`
	// Drain 切换单台目标前后的摘流量/恢复流量钩子（适用于无双槽位的多节点滚动发布）
	Drain *RolloutDrain `yaml:"drain"`
}

// RolloutDrain 切换目标前后的摘流量/恢复流量配置。
type RolloutDrain struct {
	// Host 可选：targets 里的目标名（负载均衡宿主机）；留空则在当前切换的目标机执行
	Host string `yaml:"host"`
	// Before 切换前执行的摘流命令（支持 ${target.name}、${target.host}、${project}）
	Before string `yaml:"before"`
	// After 切换后执行的恢复流量命令（支持 ${target.name}、${target.host}、${project}）
	After string `yaml:"after"`
	// Wait 摘流完成后等待连接排空的时长，默认 0，最多 10m
	Wait *Duration `yaml:"wait"`
	// Timeout 单条 drain 命令最长执行时长，默认 1m，最多 30m
	Timeout *Duration `yaml:"timeout"`
}

// WaitOr 摘流后等待排空的时长（默认 0）。
func (d *RolloutDrain) WaitOr() time.Duration {
	if d == nil || d.Wait == nil || d.Wait.Std() <= 0 {
		return 0
	}
	return d.Wait.Std()
}

// TimeoutOr 单条摘流/恢复命令超时（默认 1 分钟）。
func (d *RolloutDrain) TimeoutOr() time.Duration {
	if d == nil || d.Timeout == nil || d.Timeout.Std() <= 0 {
		return time.Minute
	}
	return d.Timeout.Std()
}

// Summary 计划和审阅页共用，只展示执行条件，不输出命令中的凭据。
func (d *RolloutDrain) Summary(target string) string {
	if d == nil {
		return ""
	}
	if d.Host != "" {
		target = d.Host
	}
	steps := []string{fmt.Sprintf("在 %s 执行，单条命令超时 %g 秒", target, d.TimeoutOr().Seconds())}
	if strings.TrimSpace(d.Before) != "" {
		steps = append(steps, fmt.Sprintf("切换前摘流并等待 %g 秒", d.WaitOr().Seconds()))
	}
	if strings.TrimSpace(d.After) != "" {
		steps = append(steps, "核实版本、运行状态及健康检查后恢复流量")
	} else {
		steps = append(steps, "未配置自动恢复流量")
	}
	return strings.Join(steps, "，")
}

// 失败时的做法
const (
	OnFailureStop     = "stop"
	OnFailureRollback = "rollback"
	OnFailureContinue = "continue"
)

// RolloutMaxBatch 一批最多几台。
const RolloutMaxBatch = 50

// RolloutMaxObserve 最长观察多久。
const RolloutMaxObserve = time.Hour

// RolloutMaxDrainWait / RolloutMaxDrainTimeout 摘流排空与命令超时上限。
const (
	RolloutMaxDrainWait    = 10 * time.Minute
	RolloutMaxDrainTimeout = 30 * time.Minute
)

func checkRollout(f *File, r *Rollout, bad func(string, ...any)) {
	if r == nil {
		return
	}
	if r.Batch < 0 || r.Batch > RolloutMaxBatch {
		bad("rollout.batch：一次切换几台，写 1～%d（当前 %d）", RolloutMaxBatch, r.Batch)
	}
	if r.Canary < 0 || r.Canary > RolloutMaxBatch {
		bad("rollout.canary：先切换几台，写 0～%d（当前 %d）", RolloutMaxBatch, r.Canary)
	}
	if r.Observe != nil && (r.Observe.Std() < 0 || r.Observe.Std() > RolloutMaxObserve) {
		bad("rollout.observe：写 0～1h，如 2m（当前 %s）", r.Observe.Std())
	}
	if r.Observe != nil && r.Observe.Std() > 0 && r.Canary == 0 {
		bad("rollout.observe：观察的是先切换的那几台，要同时写 canary（如 canary: 1）")
	}
	switch r.OnFailure {
	case "", OnFailureStop, OnFailureRollback, OnFailureContinue:
	default:
		bad("rollout.onFailure：写 stop（停下，默认）、rollback（把这次已经切换的回滚）或 continue（忽略失败，继续部署其余服务器）（当前 %q）", r.OnFailure)
	}
	if d := r.Drain; d != nil {
		if strings.TrimSpace(d.Before) == "" && strings.TrimSpace(d.After) == "" {
			bad("rollout.drain：before 和 after 至少写一个")
		}
		if d.Host != "" {
			if f == nil || f.Targets[d.Host] == nil {
				bad("rollout.drain.host：没有目标 %q", d.Host)
			}
		}
		if d.Wait != nil && (d.Wait.Std() < 0 || d.Wait.Std() > RolloutMaxDrainWait) {
			bad("rollout.drain.wait：写 0～10m，如 10s（当前 %s）", d.Wait.Std())
		}
		if d.Timeout != nil && (d.Timeout.Std() < time.Second || d.Timeout.Std() > RolloutMaxDrainTimeout) {
			bad("rollout.drain.timeout：写 1s～30m，如 1m（当前 %s）", d.Timeout.Std())
		}
	}
}
