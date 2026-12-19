package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

type timerCleanupFailure struct {
	*fakeSys
	blocked bool
}

func (s *timerCleanupFailure) Systemctl(args ...string) error {
	if strings.HasPrefix(strings.Join(args, " "), "disable --now demo-report-schedule.timer") {
		s.blocked = true
		return errors.New("synthetic timer cleanup failure")
	}
	return s.fakeSys.Systemctl(args...)
}

func deployReport(t *testing.T, f *fakeSys, app proto.AppSpec, id string) run {
	t.Helper()
	return exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{app}, id, map[string][]byte{"Report": []byte(id)}))
}

func TestManualRollbackRestoresJob(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		paused, runNow, inactive, brokenRestore bool
	}{
		{"active", false, false, false, false},
		{"paused", true, false, false, false},
		{"paused-run-on-deploy", true, true, false, false},
		{"enabled-inactive", false, false, true, false},
		{"failed-compensation", false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			svc, j := javaApp("Report"), jobApp("daily")
			if r := deployReport(t, f, svc, id1); r.code != 0 {
				t.Fatal(r.dump())
			}
			if r := deployReport(t, f, j, id2); r.code != 0 {
				t.Fatal(r.dump())
			}
			if tc.paused {
				if r := exec1(t, f, "control", &proto.Request{Apps: []proto.AppSpec{j}, Action: "stop"}); r.code != 0 {
					t.Fatal(r.dump())
				}
			} else if tc.inactive {
				if err := f.Systemctl("stop", j.Job.Timer); err != nil {
					t.Fatal(err)
				}
			}
			a := &Agent{Sys: f, req: &proto.Request{Root: f.root}}
			j.Job.TimeoutSec = 1
			j.Job.RunOnDeploy = tc.runNow
			f.calls = nil
			f.bad[id1] = true
			f.unitBad[j.Job.Timer] = tc.brokenRestore
			r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{j}, To: id1})
			if r.code == 0 || f.current(j.Name) != id2 || !sameFile(a.unitPath(j.Unit), []byte(j.UnitText)) ||
				!sameFile(a.unitPath(j.Job.Timer), []byte(j.Job.TimerText)) {
				t.Fatal(r.dump())
			}
			if tc.brokenRestore {
				if !strings.Contains(r.result.Msg, j.Job.Timer) || strings.Contains(r.result.Msg, "已切回") {
					t.Fatal(r.dump())
				}
				return
			}
			timer := f.unit(j.Job.Timer)
			if a.isStopped(j.Name) != tc.paused || timer.enabled == tc.paused ||
				isRunning(f.UnitProps(j.Job.Timer)) != (!tc.paused && !tc.inactive) ||
				strings.Contains(calls(f), "start --no-block "+j.Unit) || isRunning(f.UnitProps(j.Unit)) {
				t.Fatalf("手动回滚补偿错误，timer=%+v stopped=%v\n%s", timer, a.isStopped(j.Name), calls(f))
			}
		})
	}
}

func TestManualRollbackTimerCleanup(t *testing.T) {
	for _, to := range []string{id1, LegacyID} {
		t.Run(to, func(t *testing.T) {
			f := newFake(t)
			svc, j := javaApp("Report"), jobApp("daily")
			if to == LegacyID {
				if err := os.WriteFile(filepath.Join(f.unitDir, j.Unit), []byte("[Service]\nExecStart=/bin/true\n"), 0644); err != nil {
					t.Fatal(err)
				}
			} else if r := deployReport(t, f, svc, id1); r.code != 0 {
				t.Fatal(r.dump())
			}
			if r := deployReport(t, f, j, id2); r.code != 0 {
				t.Fatal(r.dump())
			}
			sys := &timerCleanupFailure{fakeSys: f}
			var out bytes.Buffer
			a := &Agent{Sys: sys, Out: &out}
			f.calls = nil
			rc := a.Run("rollback", &proto.Request{Proto: proto.Version, Root: f.root, FerryDir: t.TempDir(), Actor: "test", Apps: []proto.AppSpec{j}, To: to})
			if !sys.blocked || rc == 0 || !strings.Contains(out.String(), "synthetic timer cleanup failure") ||
				f.current(j.Name) != id2 || !sameFile(a.unitPath(j.Unit), []byte(j.UnitText)) || !f.unit(j.Job.Timer).enabled ||
				!isRunning(f.UnitProps(j.Job.Timer)) || strings.Contains(calls(f), "restart "+j.Unit) {
				t.Fatalf("rc=%d\n%s\n%s", rc, out.String(), calls(f))
			}
		})
	}
}

func TestRollbackDelayedBootTimer(t *testing.T) {
	for _, tc := range []struct {
		name, sub      string
		paused, manual bool
	}{
		{"paused-elapsed", "elapsed", true, false},
		{"paused-waiting", "waiting", true, false},
		{"running-elapsed", "elapsed", false, false},
		{"waiting", "waiting", false, false},
		{"manual-paused", "elapsed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			svc, j := javaApp("Report"), jobApp("daily")
			svc.BootDelaySec = 5
			if tc.manual {
				if r := deployReport(t, f, j, id1); r.code != 0 {
					t.Fatal(r.dump())
				}
			}
			if r := deployReport(t, f, svc, id2); r.code != 0 {
				t.Fatal(r.dump())
			}
			timer := bootTimer(svc.Unit)
			f.unit(timer).active = "active"
			f.unit(timer).sub = tc.sub
			if tc.paused {
				if r := exec1(t, f, "control", &proto.Request{Apps: []proto.AppSpec{svc}, Action: "stop"}); r.code != 0 {
					t.Fatal(r.dump())
				}
				if f.unit(timer).enabled || isRunning(f.UnitProps(timer)) {
					t.Errorf("停止没有关停延迟定时器\n%s", calls(f))
				}
				// 旧版 Ferry 停止后可能仍留有 active (elapsed) 或 active (waiting)。
				f.unit(timer).active = "active"
				f.unit(timer).sub = tc.sub
			} else if tc.sub == "waiting" {
				f.unit(svc.Unit).active = "inactive"
			}
			f.calls = nil
			var r run
			if tc.manual {
				f.unitBad[j.Job.Timer] = true
				r = exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{svc}, To: id1})
			} else {
				j.Hooks = &proto.Hooks{AfterSwitch: []proto.Hook{{Run: "warmup.sh", User: "svc"}}}
				f.hookFail = map[string]bool{"warmup.sh": true}
				r = deployReport(t, f, j, id3)
			}
			a := &Agent{Sys: f, req: &proto.Request{Root: f.root}}
			waiting := !tc.paused && tc.sub == "waiting"
			if r.code == 0 || (!tc.manual && !strings.Contains(string(r.result.Data), "ROLLED_BACK")) ||
				f.current(svc.Name) != id2 || a.isStopped(svc.Name) != tc.paused || !a.hasBootTimer(svc.Unit) ||
				f.unit(timer).enabled == tc.paused || isRunning(f.UnitProps(timer)) != waiting ||
				strings.Contains(calls(f), "start "+timer) != waiting ||
				isRunning(f.UnitProps(svc.Unit)) != (!tc.paused && !waiting) || exists(a.unitPath(j.Job.Timer)) {
				t.Fatalf("定时器恢复错误\n%s\n%s", r.dump(), calls(f))
			}
		})
	}
}

func TestManualRollbackRunOnDeployOnlyOnce(t *testing.T) {
	for _, result := range []string{"success", "exit-code", "missing-timer"} {
		t.Run(result, func(t *testing.T) {
			f := newFake(t)
			j, next := jobApp("daily"), jobApp("hourly")
			for i, app := range []proto.AppSpec{j, next} {
				if r := deployReport(t, f, app, []string{id1, id2}[i]); r.code != 0 {
					t.Fatal(r.dump())
				}
			}
			if r := exec1(t, f, "control", &proto.Request{Apps: []proto.AppSpec{next}, Action: "stop"}); r.code != 0 {
				t.Fatal(r.dump())
			}
			a := &Agent{Sys: f, req: &proto.Request{Root: f.root}}
			if result == "missing-timer" {
				if err := os.Remove(a.verFile(j.Name, id1, jobTimerFile)); err != nil {
					t.Fatal(err)
				}
			}
			next.Job.RunOnDeploy = true
			next.Job.TimeoutSec = 1
			f.shellOut = map[string]string{
				jobShowCmd(j.Job.Timer, j.Unit): "ActiveState=inactive\n---\nActiveState=inactive\nResult=" + result + "\nExecMainStatus=0\n" +
					"ExecMainStartTimestamp=Thu 2026-11-12 10:00:00 CST\nExecMainExitTimestamp=Thu 2026-11-12 10:00:12 CST\n",
			}
			f.calls = nil
			r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{next}, To: id1})
			wantRuns := 1
			if result == "missing-timer" {
				wantRuns = 0
			}
			if got := strings.Count(calls(f), "start --no-block "+j.Unit); got != wantRuns {
				t.Fatalf("执行 %d 次，期望 %d\n%s", got, wantRuns, calls(f))
			}
			ok := result == "success"
			if (r.code == 0) != ok || a.isStopped(j.Name) == ok || isRunning(f.UnitProps(j.Job.Timer)) != ok ||
				f.unit(j.Job.Timer).enabled != ok {
				t.Fatalf("回滚状态与运行结果不一致\n%s\n%s", r.dump(), calls(f))
			}
			wantID, wantText := id2, next.Job.TimerText
			if ok {
				wantID, wantText = id1, j.Job.TimerText
			}
			if f.current(j.Name) != wantID || !sameFile(a.unitPath(j.Job.Timer), []byte(wantText)) {
				t.Fatal(r.dump())
			}
		})
	}
}

func TestManualRollbackLegacyStartFails(t *testing.T) {
	f := newFake(t)
	j := jobApp("daily")
	if err := os.WriteFile(filepath.Join(f.unitDir, j.Unit), []byte("[Service]\nExecStart=/bin/true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if r := deployReport(t, f, j, id1); r.code != 0 {
		t.Fatal(r.dump())
	}
	f.unitBad[j.Unit] = true
	r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{j}, To: LegacyID})
	if r.code == 0 || f.current(j.Name) != id1 || !sameFile(filepath.Join(f.unitDir, j.Unit), []byte(j.UnitText)) ||
		!isRunning(f.UnitProps(j.Job.Timer)) || !f.unit(j.Job.Timer).enabled || isRunning(f.UnitProps(j.Unit)) {
		t.Fatalf("%s\n%s", r.dump(), calls(f))
	}
}

type ignoreTimerCommand struct {
	*fakeSys
	command string
}

func (s ignoreTimerCommand) Systemctl(args ...string) error {
	if strings.Join(args, " ") == s.command {
		return nil
	}
	return s.fakeSys.Systemctl(args...)
}

func TestManualRollbackChecksTimerCommands(t *testing.T) {
	for _, op := range []string{"stop", "disable --now"} {
		t.Run(op, func(t *testing.T) {
			f := newFake(t)
			j := jobApp("daily")
			if r := deployReport(t, f, javaApp("Report"), id1); r.code != 0 {
				t.Fatal(r.dump())
			}
			if r := deployReport(t, f, j, id2); r.code != 0 {
				t.Fatal(r.dump())
			}
			a := &Agent{Sys: ignoreTimerCommand{f, op + " " + j.Job.Timer}, Out: &bytes.Buffer{}, req: &proto.Request{Root: f.root}}
			f.calls = nil
			err := a.rollbackService(&j, id1, id2)
			if err == nil || !strings.Contains(err.Error(), j.Job.Timer) || f.current(j.Name) != id2 ||
				!isRunning(f.UnitProps(j.Job.Timer)) || !f.unit(j.Job.Timer).enabled ||
				strings.Contains(calls(f), "restart "+j.Unit) {
				t.Fatalf("未检测到定时器操作未生效 %v\n%s", err, calls(f))
			}
		})
	}
}

func TestManualRollbackInvalidPauseMarker(t *testing.T) {
	f := newFake(t)
	j := jobApp("daily")
	if r := deployReport(t, f, javaApp("Report"), id1); r.code != 0 {
		t.Fatal(r.dump())
	}
	if r := deployReport(t, f, j, id2); r.code != 0 {
		t.Fatal(r.dump())
	}
	a := &Agent{Sys: f, req: &proto.Request{Root: f.root}}
	if err := os.Mkdir(stoppedFile(a.meta(), j.Name), 0700); err != nil {
		t.Fatal(err)
	}
	r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{j}, To: id1})
	if r.code == 0 || f.current(j.Name) != id2 || !isRunning(f.UnitProps(j.Job.Timer)) || !strings.Contains(r.result.Msg, "停止标记") {
		t.Fatal(r.dump())
	}
}

func TestManualRollbackControlsInstalledType(t *testing.T) {
	svc, j := javaApp("Report"), jobApp("daily")
	for _, tc := range []struct {
		name            string
		target, current proto.AppSpec
	}{
		{"to-job", j, svc},
		{"to-service", svc, j},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			if r := deployReport(t, f, tc.target, id1); r.code != 0 {
				t.Fatal(r.dump())
			}
			if r := deployReport(t, f, tc.current, id2); r.code != 0 {
				t.Fatal(r.dump())
			}
			if r := exec1(t, f, "rollback", &proto.Request{Apps: []proto.AppSpec{tc.current}, To: id1}); r.code != 0 {
				t.Fatal(r.dump())
			}
			isTask := tc.target.Job != nil
			st := appState(t, f, tc.current)
			if (st.Job != nil) != isTask || (isTask && strings.Join(st.Job.Schedule, ",") != "daily") {
				t.Fatalf("未展示实际时间表 %+v", st)
			}
			for _, action := range []string{"stop", "start"} {
				f.calls = nil
				if r := exec1(t, f, "control", &proto.Request{Apps: []proto.AppSpec{tc.current}, Action: action}); r.code != 0 {
					t.Fatal(r.dump())
				}
				running := action == "start"
				if isRunning(f.UnitProps(j.Job.Timer)) != (running && isTask) ||
					isRunning(f.UnitProps(j.Unit)) != (running && !isTask) ||
					(isTask && strings.Contains(calls(f), "start "+j.Unit)) {
					t.Fatalf("跨类型回滚后的 %s 操作了错误的单元\n%s", action, calls(f))
				}
			}
		})
	}
}
