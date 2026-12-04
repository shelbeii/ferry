package engine

import (
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func TestBuildSpeedTestAdvice(t *testing.T) {
	adv := BuildSpeedTestAdvice(&proto.SpeedTestResult{
		UploadSingleBps:   50 << 10,
		UploadMultiBps:    350 << 10,
		Streams:           8,
		ConfiguredStreams: 1,
		RTTAvgMs:          45,
		JitterMs:          5,
	})
	if !strings.Contains(adv, "单连接限速") || !strings.Contains(adv, "建议调高至 8") {
		t.Fatalf("单路配置遇到单连接限速时应提示调高并发：%s", adv)
	}

	advConfigured := BuildSpeedTestAdvice(&proto.SpeedTestResult{
		UploadSingleBps:   50 << 10,
		UploadMultiBps:    350 << 10,
		Streams:           8,
		ConfiguredStreams: 8,
		RTTAvgMs:          45,
		JitterMs:          5,
	})
	if !strings.Contains(advConfigured, "突破限速") {
		t.Fatalf("已配置多路时应提示突破限速：%s", advConfigured)
	}

	advSaturated := BuildSpeedTestAdvice(&proto.SpeedTestResult{
		UploadSingleBps:   10 << 20,
		UploadMultiBps:    10 << 20,
		Streams:           12,
		ConfiguredStreams: 12,
		RTTAvgMs:          220,
		JitterMs:          55,
	})
	if !strings.Contains(advSaturated, "4～6") || !strings.Contains(advSaturated, "往返延迟") {
		t.Fatalf("饱和上行且高延迟时应同时给出降路与延迟提示：%s", advSaturated)
	}
}
