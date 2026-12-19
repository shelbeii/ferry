package agent

import (
	"fmt"
	"strings"
	"time"
)

func timerFault(p UnitProps) string {
	if p.Active == "active" && p.Enabled == "enabled" {
		return ""
	}
	return fmt.Sprintf("定时器异常（%s / %s），请重新启用", p.Active, p.Enabled)
}
func scheduledSuccess(st backupState, name string) time.Time {
	last := st.Scheduled[name]
	for _, r := range st.Runs[name] {
		if r.OK && r.Reason == "定时" && r.Time.After(last) {
			last = r.Time
		}
	}
	return last
}

// 计算上次按计划成功或启用后的首个应执行时间。自定义表达式交给主机自己的 systemd。
func expectedBackup(sys System, base time.Time, calendar string) (time.Time, error) {
	base = base.Local()
	switch calendar {
	case "hourly":
		return base.Add(time.Hour).Add(-time.Duration(base.Minute())*time.Minute - time.Duration(base.Second())*time.Second), nil
	case "daily":
		calendar = "*-*-* 00:00:00"
	case "weekly":
		calendar = "Mon *-*-* 00:00:00"
	}
	fields := strings.Fields(calendar)
	if len(fields) > 0 && len(fields) <= 3 {
		clock, err := time.Parse("15:04:05", fields[len(fields)-1])
		if err == nil && len(fields) >= 2 && fields[len(fields)-2] == "*-*-*" {
			next := time.Date(base.Year(), base.Month(), base.Day(), clock.Hour(), clock.Minute(), clock.Second(), 0, base.Location())
			for range 8 {
				if next.After(base) && (len(fields) == 2 || next.Format("Mon") == fields[0]) {
					return next, nil
				}
				next = next.AddDate(0, 0, 1)
			}
		}
	}
	if sys != nil {
		out, err := sys.Shell(fmt.Sprintf("LC_ALL=C systemd-analyze calendar --base-time=@%d -- %s", base.Unix(), shellQuote(calendar)), 5*time.Second)
		if err == nil {
			for _, line := range strings.Split(out, "\n") {
				if v, ok := strings.CutPrefix(strings.TrimSpace(line), "Next elapse:"); ok {
					return time.ParseInLocation("Mon 2006-01-02 15:04:05 MST", strings.TrimSpace(v), time.Local)
				}
			}
		}
	}
	return time.Time{}, fmt.Errorf("无法解析备份计划")
}
