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

// 计算上次按计划成功或启用后的首个应执行时间。优先交由主机 systemd 推算（准确处理夏令时与复杂表达式），
// 仅在旧 systemd 不支持 --base-time 或无系统环境时回退到常用表达式的本地推算。
func expectedBackup(sys System, base time.Time, calendar string) (time.Time, error) {
	return expectedBackupIn(sys, base, calendar, time.Local)
}

func expectedBackupIn(sys System, base time.Time, calendar string, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.Local
	}
	base = base.In(loc)
	switch calendar {
	case "minutely":
		return base.Truncate(time.Minute).Add(time.Minute), nil
	case "hourly":
		t := base.Truncate(time.Minute).Add(time.Minute)
		for t.Minute() != 0 {
			t = t.Add(time.Minute)
		}
		return t.In(loc), nil
	case "daily":
		calendar = "*-*-* 00:00:00"
	case "weekly":
		calendar = "Mon *-*-* 00:00:00"
	}
	if sys != nil {
		out, err := sys.Shell(fmt.Sprintf("LC_ALL=C systemd-analyze calendar --base-time=@%d -- %s", base.Unix(), shellQuote(calendar)), 5*time.Second)
		if err == nil {
			var utcFallback time.Time
			for _, line := range strings.Split(out, "\n") {
				trimmed := strings.TrimSpace(line)
				if v, ok := strings.CutPrefix(trimmed, "Next elapse:"); ok {
					if parsed, perr := calendarTimestampIn(strings.TrimSpace(v), loc); perr == nil {
						return parsed, nil
					}
				}
				if v, ok := strings.CutPrefix(trimmed, "(in UTC):"); ok {
					if parsed, perr := calendarTimestampIn(strings.TrimSpace(v), time.UTC); perr == nil {
						utcFallback = parsed.In(loc)
					}
				}
			}
			if !utcFallback.IsZero() {
				return utcFallback, nil
			}
		}
	}
	// 旧 systemd 不支持 --base-time。常用的时刻、星期和星期范围直接从历史基准按日历日重新构造，
	// 避免跨越夏令时跳变日时 AddDate 累积 1 小时偏移，并处理夏令时跳空时刻与回拨重复小时。
	fields := strings.Fields(calendar)
	if len(fields) > 0 && len(fields) <= 3 {
		clockText := fields[len(fields)-1]
		clock, err := time.Parse("15:04:05", clockText)
		if err != nil {
			clock, err = time.Parse("15:04", clockText)
		}
		days := strings.TrimSpace(strings.TrimSuffix(strings.Join(fields[:len(fields)-1], " "), "*-*-*"))
		if err == nil {
			for d := 0; d < 15; d++ {
				cand := time.Date(base.Year(), base.Month(), base.Day()+d, clock.Hour(), clock.Minute(), clock.Second(), 0, base.Location())
				// 夏令时拨快跳空的本地壁钟时间（如 02:30 被规范到 03:30 或 01:30）跳过该日。
				if cand.Hour() != clock.Hour() || cand.Minute() != clock.Minute() || cand.Second() != clock.Second() {
					continue
				}
				if cand.After(base) && calendarDay(days, cand.Weekday()) {
					return cand, nil
				}
				// 夏令时拨慢回拨的重复小时（30 分钟或 60 分钟）：检查同日同壁钟时刻的第二次出现。
				for _, shift := range []time.Duration{30 * time.Minute, time.Hour} {
					cand2 := cand.Add(shift).In(base.Location())
					if cand2.Year() == cand.Year() && cand2.Month() == cand.Month() && cand2.Day() == cand.Day() &&
						cand2.Hour() == clock.Hour() && cand2.Minute() == clock.Minute() && cand2.Second() == clock.Second() &&
						cand2.After(base) && calendarDay(days, cand2.Weekday()) {
						return cand2, nil
					}
				}
			}
		}
	}
	return time.Time{}, fmt.Errorf("无法按历史基准核实备份计划，当前 systemd 可能不支持 --base-time")
}

func calendarDay(expr string, day time.Weekday) bool {
	if expr == "" {
		return true
	}
	weekday := func(s string) int {
		for i := range 7 {
			if strings.EqualFold(time.Weekday(i).String()[:3], s) {
				return i
			}
		}
		return -1
	}
	matches := false
	for _, span := range strings.Split(expr, ",") {
		from, to, ranged := strings.Cut(span, "..")
		if !ranged {
			to = from
		}
		start, end := weekday(from), weekday(to)
		if start < 0 || end < 0 {
			return false
		}
		if (int(day)-start+7)%7 <= (end-start+7)%7 {
			matches = true
		}
	}
	return matches
}

func calendarTimestamp(s string) (time.Time, error) {
	return calendarTimestampIn(s, time.Local)
}

func calendarTimestampIn(s string, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.Local
	}
	// MST 布局会把无法识别的 +08 当作零偏移时区，必须先按数字偏移解析。
	const layout = "Mon 2006-01-02 15:04:05 "
	for _, zone := range []string{"-07:00", "-0700", "-07"} {
		if t, err := time.Parse(layout+zone, s); err == nil {
			return t, nil
		}
	}
	t, err := time.ParseInLocation(layout+"MST", s, loc)
	if err != nil {
		return time.Time{}, err
	}
	name, _ := t.Zone()
	if name != "UTC" && name != "GMT" && t.Location() != loc {
		return time.Time{}, fmt.Errorf("无法识别时区 %s", name)
	}
	return t, nil
}
