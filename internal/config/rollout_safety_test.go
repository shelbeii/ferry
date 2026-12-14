package config

import (
	"strings"
	"testing"
	"time"
)

func TestDrainPlanAndLimits(t *testing.T) {
	file := &File{Targets: map[string]*Target{"gateway": {}}}
	for _, tc := range []struct {
		name, host    string
		wait, timeout time.Duration
		invalid       bool
	}{
		{"current", "", 0, 0, false},
		{"gateway", "gateway", 10 * time.Minute, 30 * time.Minute, false},
		{"no-local-alias", "local", 0, 0, true},
		{"too-long-wait", "gateway", 10*time.Minute + time.Second, 0, true},
		{"too-long-timeout", "", 0, 30*time.Minute + time.Second, true},
		{"short-timeout", "", 0, time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &RolloutDrain{Host: tc.host, Before: "private command", After: "restore"}
			if tc.wait > 0 {
				v := Duration(tc.wait)
				d.Wait = &v
			}
			if tc.timeout > 0 {
				v := Duration(tc.timeout)
				d.Timeout = &v
			}
			bad := false
			checkRollout(file, &Rollout{Drain: d}, func(string, ...any) { bad = true })
			if bad != tc.invalid {
				t.Fatalf("invalid=%v", bad)
			}
			if bad {
				return
			}
			for _, target := range []string{"prod1", "prod2"} {
				want := []string{"在 " + target + " 执行", "等待 0 秒", "超时 60 秒", "健康检查后恢复"}
				if d.Host != "" {
					want = []string{"在 gateway 执行", "等待 600 秒", "超时 1800 秒", "健康检查后恢复"}
				}
				summary := d.Summary(target)
				for _, part := range want {
					if !strings.Contains(summary, part) || strings.Contains(summary, "private command") {
						t.Fatalf("wrong plan %s", summary)
					}
				}
			}
		})
	}
}
