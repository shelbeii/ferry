package main

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/ui"
)

func speedTestCmd(c *cli, cio *cliIO, e *engine.Engine, js *ui.JSON, fail func(error) int) int {
	if len(c.pos) != 1 {
		return fail(errors.New("用法：ferry speedtest <目标> [--streams N] [--duration 1.6s]"))
	}
	var p engine.SpeedTestParams
	if raw := c.flags["streams"]; raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 32 {
			return fail(errors.New("--streams 需为 1～32 之间的整数"))
		}
		p.Streams = n
	}
	if raw := c.flags["duration"]; raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 200*time.Millisecond || d > 15*time.Second {
			return fail(errors.New("--duration 需为 200ms～15s 之间的时长（如 1.6s、3s）"))
		}
		p.PhaseDuration = d
	}

	r, err := e.SpeedTest(c.pos[0], p)
	if err != nil {
		return fail(err)
	}
	if js != nil {
		return ok0(js, r)
	}

	w := cio.stdout
	fmt.Fprintf(w, "目标服务器：%s（%s）\n", r.Target, r.Host)
	fmt.Fprintf(w, "SSH 往返延迟：平均 %.1f ms（最小 %.1f ms / 最大 %.1f ms · 抖动 %.1f ms）\n",
		r.RTTAvgMs, r.RTTMinMs, r.RTTMaxMs, r.JitterMs)
	fmt.Fprintf(w, "单路上传速度：%s/s（≈ %.1f Mbps）\n", formatSpeedBytes(r.UploadSingleBps), bpsToMbps(r.UploadSingleBps))
	if r.Streams > 1 {
		fmt.Fprintf(w, "%d 路并行上传：%s/s（≈ %.1f Mbps，%.2fx）\n",
			r.Streams, formatSpeedBytes(r.UploadMultiBps), bpsToMbps(r.UploadMultiBps), r.MultiGain)
	}
	fmt.Fprintf(w, "下载速度：    %s/s（≈ %.1f Mbps）\n", formatSpeedBytes(r.DownloadBps), bpsToMbps(r.DownloadBps))
	if r.Advice != "" {
		fmt.Fprintf(w, "诊断建议：    %s\n", r.Advice)
	}
	return 0
}

func bpsToMbps(bps int64) float64 {
	return float64(bps) * 8 / 1_000_000
}

func formatSpeedBytes(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.2f MB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
