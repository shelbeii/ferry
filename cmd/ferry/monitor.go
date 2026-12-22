package main

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/ui"
)

const monitorUsage = "用法：ferry monitor <目标> [status | on [--notify ID,…] [--interval 5] [--disk 90] [--inode 90] [--cert-days 14] [--mem 90] [--load 2] [--ping URL] | off | check | test | metrics [--range 24h|7d] | silence <时长如 30m|2h|1d> [--reason 原因] | unsilence]"

// parseSilenceMinutes 把 30m、2h、1d 等时长字符串转成分钟数。
func parseSilenceMinutes(raw string) (int, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, errors.New("请指定静默时长，例如 30m、2h、1d")
	}
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("无效静默时长：%q", raw)
		}
		return n * 24 * 60, nil
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Minute {
		return 0, fmt.Errorf("无效静默时长：%q（示例：30m、2h、1d）", raw)
	}
	return int(d.Minutes()), nil
}

// monitorCmd 服务器监控：服务器上每隔几分钟检查应用、磁盘、证书、端口，有问题时发到设置 → 通知里的地方。
func monitorCmd(c *cli, e *engine.Engine, js *ui.JSON, con *ui.Console, fail func(error) int) int {
	if len(c.pos) == 0 {
		return fail(errors.New(monitorUsage))
	}
	action := "status"
	if len(c.pos) > 1 {
		action = c.pos[1]
	}
	if action == "metrics" {
		rng := c.flags["range"]
		if rng == "" {
			rng = "24h"
		}
		res, err := e.MonitorMetrics(c.pos[0], rng)
		if err != nil {
			return fail(err)
		}
		if js != nil {
			return ok0(js, res)
		}
		fmt.Printf("历史指标（%s）：共 %d 个采样点，%d 条告警事件\n", res.Range, len(res.Samples), len(res.Events))
		for _, s := range res.Samples[max(0, len(res.Samples)-10):] {
			fmt.Printf("  %s  CPU %.1f%%  内存 %.1f%%  负载 %.2f  磁盘最高 %d%%\n",
				time.Unix(s.TS, 0).Local().Format("01-02 15:04"), s.CPUPct, s.MemPct, s.Load1, s.DiskMaxPct)
		}
		return 0
	}
	var silenceMins int
	switch action {
	case "status", "on", "off", "check", "test", "unsilence":
	case "silence":
		if len(c.pos) < 3 {
			return fail(errors.New("用法：ferry monitor <目标> silence <时长如 30m|2h|1d> [--reason 原因]"))
		}
		var err error
		silenceMins, err = parseSilenceMinutes(c.pos[2])
		if err != nil {
			return fail(err)
		}
	default:
		return fail(errors.New(monitorUsage))
	}
	num := func(k string) int {
		n, _ := strconv.Atoi(c.flags[k])
		return n
	}
	var chans []string
	if v := strings.TrimSpace(c.flags["notify"]); v != "" {
		chans = strings.Split(v, ",")
	}
	st, err := e.Monitor(c.pos[0], action, engine.MonitorOptions{
		Channels: chans, IntervalMin: num("interval"), DiskPct: num("disk"), InodePct: num("inode"), CertDays: num("cert-days"),
		MemPct: num("mem"), LoadX: num("load"), PingURL: c.flags["ping"],
		SilenceMinutes: silenceMins, SilenceReason: c.flags["reason"],
	})
	if err != nil {
		return fail(err)
	}
	if js != nil {
		return ok0(js, st)
	}
	printMonitor(con, action, st)
	return 0
}

func printMonitor(con *ui.Console, action string, st proto.MonitorStatus) {
	switch action {
	case "test":
		for name, err := range st.Sent {
			if err == "" {
				con.OK("测试告警已发到「%s」", name)
			} else {
				con.Error("没有发到「%s」：%s", name, err)
			}
		}
		return
	case "check":
		if len(st.Problems) == 0 {
			con.OK("没有发现问题")
		}
		for _, p := range st.Problems {
			con.Warn("%s", p.Text)
		}
		return
	}
	if !st.On {
		if st.TimerError != "" {
			con.Warn("%s", st.TimerError)
			return
		}
		fmt.Println("监控：没开")
		return
	}
	if st.TimerError != "" {
		con.Warn("监控配置已开启，%s", st.TimerError)
	} else {
		fmt.Printf("监控：开着，每 %d 分钟检查一次（磁盘用到 %d%%、证书剩 %d 天时告警），发到 %s\n", st.IntervalMin, st.DiskPct, st.CertDays, strings.Join(st.Channels, "、"))
	}
	if !st.SilencedUntil.IsZero() {
		reason := ""
		if st.SilenceReason != "" {
			reason = "（" + st.SilenceReason + "）"
		}
		fmt.Printf("维护静默：至 %s%s\n", st.SilencedUntil.Local().Format("2006-01-02 15:04"), reason)
	}
	if st.Next != "" {
		fmt.Printf("下次检查：%s\n", st.Next)
	}
	if !st.LastRun.IsZero() {
		fmt.Printf("上次检查：%s\n", st.LastRun.Local().Format("2006-01-02 15:04"))
	}
	if st.PendingCount > 0 {
		con.Warn("%d 条通知尚未全部送达，失败渠道将在 24 小时内重试", st.PendingCount)
	}
	for _, ev := range st.RecentEvents {
		if ev.Error != "" {
			var okCh []string
			for name, errMsg := range ev.Channels {
				if errMsg == "" {
					okCh = append(okCh, name)
				}
			}
			if len(okCh) > 0 {
				sort.Strings(okCh)
				con.Warn("%s 投递记录（已送达：%s）：%s", ev.Time.Local().Format("01-02 15:04"), strings.Join(okCh, "、"), ev.Error)
			} else {
				con.Warn("%s 投递记录：%s", ev.Time.Local().Format("01-02 15:04"), ev.Error)
			}
		}
	}
	if len(st.Problems) == 0 {
		con.OK("现在没有问题")
	}
	for _, p := range st.Problems {
		con.Warn("%s（%s 起）", p.Text, p.Since.Local().Format("01-02 15:04"))
	}
}
