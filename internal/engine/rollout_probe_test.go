package engine

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
)

// 复用真实的摘流、切换结果解析和恢复流量决策，只替换远端操作。
// 用 JSON 回传状态，确保“明确无探针”不会在协议往返中丢失。
func TestDrainRollbackUsesInstalledProbe(t *testing.T) {
	oldSwitch, oldStatus, oldExec, oldWait := switchOne, drainStatus, drainExec, drainWait
	t.Cleanup(func() { switchOne, drainStatus, drainExec, drainWait = oldSwitch, oldStatus, oldExec, oldWait })
	for _, tc := range []struct {
		name    string
		newJob  bool
		status  string
		restore bool
	}{
		{"failed-service-before-job", true, `"active":"failed","problem":"old process failed","probeState":"none"`, false},
		{"inactive-service-before-job", true, `"active":"inactive","probeState":"none"`, false},
		{"stopped-service-before-job", true, `"active":"active","stopped":true,"probeState":"none"`, false},
		{"failed-old-probe-before-job", true, `"active":"active","healthy":false,"probeState":"required"`, false},
		{"missing-old-result", true, `"active":"active","probeState":"required"`, false},
		{"old-probe-passed", true, `"active":"active","healthy":true,"probeState":"required"`, true},
		{"old-had-no-probe", false, `"active":"active","probeState":"none"`, true},
		{"old-job-before-service", false, `"active":"inactive","job":{"timerActive":true}`, true},
		{"old-job-stopped", false, `"active":"inactive","job":{"timerActive":false},"stopped":true`, true},
		{"old-job-lost-timer", false, `"active":"inactive","job":{"timerActive":false}`, false},
		{"old-plain-site", false, `"type":"static","unit":"","probeState":"none"`, true},
		{"job-status-error", true, `"active":"inactive","job":{"timerActive":true},"problem":"broken"`, false},
		{"unknown-old-probe", true, `"active":"active","probeState":"unknown"`, false},
		{"old-agent-missing-result", false, `"active":"active"`, false},
		{"old-agent-unknown", false, `"active":"active"`, false},
		{"old-agent-confirmed", false, `"active":"active","healthy":true`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &Engine{Rep: &logRep{}, File: &config.File{Project: "shop"}}
			p := &targetPlan{t: &config.Target{Name: "a"}, s: &session{e: e}, items: drainItems(), before: map[string]string{"api": "old"}}
			if tc.newJob {
				p.items[0].spec.Job = &proto.JobSpec{}
			} else if tc.name != "old-agent-unknown" {
				p.items[0].spec.Health.HTTP = "http://127.0.0.1/new"
			}
			var steps []string
			drainExec = func(_ *Engine, _ string, _ *targetPlan, cmd string, _ time.Duration) error {
				steps = append(steps, cmd)
				return nil
			}
			drainWait = func(*Engine, time.Duration) error { return nil }
			switchOne = func(*Engine, *targetPlan, uploaded, string, DeployGit, string, DeployOptions) (*DeployReport, error) {
				steps = append(steps, "switch")
				return &DeployReport{Apps: []proto.AppOutcome{{App: "api", Result: "ROLLED_BACK"}}}, errors.New("switch failed")
			}
			drainStatus = func(*targetPlan, []proto.AppSpec) ([]proto.AppStatus, error) {
				steps = append(steps, "status")
				var st proto.AppStatus
				st.Unit = "api.service"
				if err := json.Unmarshal([]byte(`{"name":"api","current":{"id":"old"},`+tc.status+`}`), &st); err != nil {
					t.Fatal(err)
				}
				return []proto.AppStatus{st}, nil
			}
			report, err := e.switchTargetWithDrain(p, uploaded{}, "new", DeployGit{}, t.TempDir(), DeployOptions{}, &config.RolloutDrain{Before: "off", After: "on"})
			want := []string{"off", "switch", "status"}
			traffic := "drained"
			if tc.restore {
				want = append(want, "on")
				traffic = "restored"
			}
			if err == nil || report == nil || report.Traffic != traffic || !reflect.DeepEqual(want, steps) {
				t.Fatalf("steps=%v report=%+v err=%v", steps, report, err)
			}
		})
	}
}

// 覆盖 Docker/Compose/旧 Agent 在摘流复核时的完整容器状态矩阵（含 starting 短暂等待转 healthy 与超时保持摘流）。
func TestDrainContainerMatrix(t *testing.T) {
	oldSwitch, oldStatus, oldExec, oldWait := switchOne, drainStatus, drainExec, drainWait
	oldStartWait, oldStartTick := confirmStartingWait, confirmStartingTick
	t.Cleanup(func() {
		switchOne, drainStatus, drainExec, drainWait = oldSwitch, oldStatus, oldExec, oldWait
		confirmStartingWait, confirmStartingTick = oldStartWait, oldStartTick
	})
	confirmStartingWait = 80 * time.Millisecond
	confirmStartingTick = 10 * time.Millisecond

	for _, tc := range []struct {
		name     string
		specType string
		statuses []string
		wantRest bool
		minPolls int
	}{
		{
			name:     "docker-running-healthy",
			specType: proto.TypeDocker,
			statuses: []string{`"type":"docker","active":"active","healthy":true,"probeState":"required"`},
			wantRest: true,
		},
		{
			name:     "docker-starting-then-healthy",
			specType: proto.TypeDocker,
			statuses: []string{
				`"type":"docker","active":"active","healthy":false,"problem":"容器健康检查未通过（starting）","probeState":"required"`,
				`"type":"docker","active":"active","healthy":false,"problem":"容器健康检查未通过（starting）","probeState":"required"`,
				`"type":"docker","active":"active","healthy":true,"probeState":"required"`,
			},
			wantRest: true,
			minPolls: 3,
		},
		{
			name:     "docker-starting-timeout-stays-drained",
			specType: proto.TypeDocker,
			statuses: []string{
				`"type":"docker","active":"active","healthy":false,"problem":"容器健康检查未通过（starting）","probeState":"required"`,
			},
			wantRest: false,
			minPolls: 2,
		},
		{
			name:     "docker-unhealthy",
			specType: proto.TypeDocker,
			statuses: []string{`"type":"docker","active":"active","healthy":false,"problem":"容器健康检查未通过（unhealthy）","probeState":"required"`},
			wantRest: false,
		},
		{
			name:     "docker-exited",
			specType: proto.TypeDocker,
			statuses: []string{`"type":"docker","active":"failed","problem":"容器未运行（exited）","probeState":"required"`},
			wantRest: false,
		},
		{
			name:     "docker-restarting",
			specType: proto.TypeDocker,
			statuses: []string{`"type":"docker","active":"activating","problem":"容器正在重启（restarting）","probeState":"required"`},
			wantRest: false,
		},
		{
			name:     "docker-paused",
			specType: proto.TypeDocker,
			statuses: []string{`"type":"docker","active":"inactive","problem":"容器已暂停（paused）","probeState":"required"`},
			wantRest: false,
		},
		{
			name:     "docker-inspect-error",
			specType: proto.TypeDocker,
			statuses: []string{`"type":"docker","active":"active","problem":"检查容器状态失败：permission denied","probeState":"required"`},
			wantRest: false,
		},
		{
			name:     "docker-running-no-healthcheck",
			specType: proto.TypeDocker,
			statuses: []string{`"type":"docker","active":"active","healthy":true,"probeState":"required"`},
			wantRest: true,
		},
		{
			name:     "docker-with-extra-http-probe-failed",
			specType: proto.TypeDocker,
			statuses: []string{`"type":"docker","active":"active","healthy":false,"problem":"HTTP 503","probeState":"required"`},
			wantRest: false,
		},
		{
			name:     "compose-starting-then-healthy",
			specType: proto.TypeCompose,
			statuses: []string{
				`"type":"compose","active":"active","healthy":false,"problem":"服务 web 健康检查中（starting）","probeState":"required"`,
				`"type":"compose","active":"active","healthy":true,"probeState":"required"`,
			},
			wantRest: true,
			minPolls: 2,
		},
		{
			name:     "rollback-noncontainer-to-starting-docker",
			specType: proto.TypeBinary,
			statuses: []string{
				`"type":"docker","active":"active","healthy":false,"problem":"容器健康检查未通过（starting）","probeState":"required"`,
				`"type":"docker","active":"active","healthy":true,"probeState":"required"`,
			},
			wantRest: true,
			minPolls: 2,
		},
		{
			name:     "old-agent-docker-missing-healthy",
			specType: proto.TypeDocker,
			statuses: []string{`"type":"docker","active":"active"`},
			wantRest: false,
		},
		{
			name:     "old-agent-docker-confirmed-healthy",
			specType: proto.TypeDocker,
			statuses: []string{`"type":"docker","active":"active","healthy":true`},
			wantRest: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &Engine{Rep: &logRep{}, File: &config.File{Project: "shop"}}
			items := drainItems()
			items[0].spec.Type = tc.specType
			p := &targetPlan{t: &config.Target{Name: "a"}, s: &session{e: e}, items: items, before: map[string]string{"api": "old"}}
			var steps []string
			polls := 0
			drainExec = func(_ *Engine, _ string, _ *targetPlan, cmd string, _ time.Duration) error {
				steps = append(steps, cmd)
				return nil
			}
			drainWait = func(*Engine, time.Duration) error { return nil }
			switchOne = func(*Engine, *targetPlan, uploaded, string, DeployGit, string, DeployOptions) (*DeployReport, error) {
				steps = append(steps, "switch")
				return &DeployReport{Apps: []proto.AppOutcome{{App: "api", Result: "ROLLED_BACK"}}}, errors.New("switch failed")
			}
			drainStatus = func(*targetPlan, []proto.AppSpec) ([]proto.AppStatus, error) {
				idx := polls
				if idx >= len(tc.statuses) {
					idx = len(tc.statuses) - 1
				}
				polls++
				var st proto.AppStatus
				st.Unit = "api.service"
				if err := json.Unmarshal([]byte(`{"name":"api","current":{"id":"old"},`+tc.statuses[idx]+`}`), &st); err != nil {
					t.Fatal(err)
				}
				return []proto.AppStatus{st}, nil
			}
			report, err := e.switchTargetWithDrain(p, uploaded{}, "new", DeployGit{}, t.TempDir(), DeployOptions{}, &config.RolloutDrain{Before: "off", After: "on"})
			wantTraffic := "drained"
			wantSteps := []string{"off", "switch"}
			if tc.wantRest {
				wantTraffic = "restored"
				wantSteps = append(wantSteps, "on")
			}
			if err == nil || report == nil || report.Traffic != wantTraffic || !reflect.DeepEqual(steps, wantSteps) {
				t.Fatalf("polls=%d steps=%v want=%v report=%+v err=%v", polls, steps, wantSteps, report, err)
			}
			if tc.minPolls > 0 && polls < tc.minPolls {
				t.Fatalf("polls=%d want>=%d", polls, tc.minPolls)
			}
		})
	}
}
