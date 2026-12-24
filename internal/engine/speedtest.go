package engine

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
)

// SpeedTestParams 网络测速调用参数。
type SpeedTestParams struct {
	Streams       int
	PhaseDuration time.Duration
}

// SpeedTest 测量本机到目标服务器的 SSH 往返延迟、抖动、单路上传、多路并行上传与下载速度（全程内存流式读写，不落盘）。
func (e *Engine) SpeedTest(target string, p SpeedTestParams) (*proto.SpeedTestResult, error) {
	var out *proto.SpeedTestResult
	err := e.withConn(target, func(s *session) error {
		cfgStreams := e.uploadStreams(s.t)
		streams := p.Streams
		if streams <= 0 {
			streams = cfgStreams
		}
		if streams <= 1 {
			streams = 6
		}
		if streams > 32 {
			streams = 32
		}

		opts := s.opts
		opts.OnNewHostKey = nil // 主连接已完成主机公钥校验
		var (
			dialedMu sync.Mutex
			dialed   []*remote.Client
			dialFn   func(context.Context) (*remote.Client, error)
		)
		defer func() {
			dialedMu.Lock()
			list := dialed
			dialedMu.Unlock()
			s.conn.untrackSpeedExtras(list)
		}()
		if opts.Host != "" {
			dialFn = func(ctx context.Context) (*remote.Client, error) {
				c, err := remote.DialContext(ctx, opts)
				if err != nil {
					return nil, err
				}
				dialedMu.Lock()
				dialed = append(dialed, c)
				dialedMu.Unlock()
				s.conn.trackSpeedExtra(c)
				return c, nil
			}
		}

		m, err := remote.RunSpeedTest(e.ctx(), s.c, remote.SpeedTestOptions{
			Streams:       streams,
			PhaseDuration: p.PhaseDuration,
			Dial:          dialFn,
			OnPhase: func(stage string, step, total int) {
				if step < total {
					e.Rep.Step("%s", stage)
				}
				e.Rep.Progress(stage, int64(step*25), 100)
			},
		})
		if err != nil {
			return err
		}

		res := &proto.SpeedTestResult{
			Target:            s.t.Name,
			Host:              s.t.Host,
			RTTMinMs:          roundMs(m.RTTMin),
			RTTAvgMs:          roundMs(m.RTTAvg),
			RTTMaxMs:          roundMs(m.RTTMax),
			JitterMs:          roundMs(m.Jitter),
			UploadSingleBps:   m.UploadSingleBps,
			UploadMultiBps:    m.UploadMultiBps,
			Streams:           m.Streams,
			ConfiguredStreams: cfgStreams,
			DownloadBps:       m.DownloadBps,
			DurationMs:        m.Duration.Milliseconds(),
		}
		if m.UploadSingleBps > 0 && m.Streams > 1 {
			res.MultiGain = math.Round((float64(m.UploadMultiBps)/float64(m.UploadSingleBps))*100) / 100
		} else if m.UploadSingleBps > 0 {
			res.MultiGain = 1
		}
		res.Advice = BuildSpeedTestAdvice(res)
		out = res
		return nil
	})
	return out, err
}

func roundMs(d time.Duration) float64 {
	return math.Round(float64(d.Microseconds())/10) / 100
}

// BuildSpeedTestAdvice 根据单路/多路吞吐比值、配置并发路数和往返延迟生成可读的诊断建议。
func BuildSpeedTestAdvice(r *proto.SpeedTestResult) string {
	if r == nil {
		return ""
	}
	var tip string
	if r.UploadSingleBps > 0 && r.Streams > 1 {
		gain := float64(r.UploadMultiBps) / float64(r.UploadSingleBps)
		switch {
		case gain >= 1.6:
			if r.ConfiguredStreams <= 1 {
				tip = fmt.Sprintf("检测到明显的单连接限速（%d 路并行提速 %.1f 倍）；当前上传并行连接数为 %d，建议调高至 %d 以显著加快大文件部署",
					r.Streams, gain, max(1, r.ConfiguredStreams), r.Streams)
			} else {
				tip = fmt.Sprintf("检测到单连接限速，%d 路并行较单路提速 %.1f 倍；部署大文件时多路并行（当前配置 %d 路）能有效突破限速",
					r.Streams, gain, r.ConfiguredStreams)
			}
		case gain < 1.2:
			if r.ConfiguredStreams > 8 {
				tip = fmt.Sprintf("单路已基本跑满当前总上行带宽（%d 路仅 %.1f 倍），过多并发连接收益有限，上传并行连接数设为 4～6 即可",
					r.Streams, gain)
			} else {
				tip = "单路已基本跑满当前总上行带宽，瓶颈在本机或服务器出口带宽而非单连接限速"
			}
		default:
			tip = fmt.Sprintf("%d 路并行较单路提速 %.1f 倍，当前并发上传配置合理", r.Streams, gain)
		}
	}
	if r.RTTAvgMs >= 180 || r.JitterMs >= 40 {
		latTip := fmt.Sprintf("往返延迟 %.0f ms（抖动 %.1f ms）偏高，交互式终端可能偶有顿挫", r.RTTAvgMs, r.JitterMs)
		if tip != "" {
			tip += "；" + latTip
		} else {
			tip = latTip
		}
	}
	return tip
}
