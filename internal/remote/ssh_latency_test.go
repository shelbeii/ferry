package remote

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestClientLatencyWarmSingleProbeAndColdDoubleProbe(t *testing.T) {
	var calls atomic.Int32
	c := &Client{
		probeSend: func() error {
			calls.Add(1)
			time.Sleep(2 * time.Millisecond)
			return nil
		},
	}

	// 冷连接（从未 markOK）：发 2 次保活探针取小值
	if _, err := c.Latency(time.Second, 0); err != nil {
		t.Fatalf("冷连接测延迟失败：%v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("冷连接应发 2 次探针，实际 %d 次", got)
	}

	// 上一次测完后已 markOK（30s 内活跃）：下一次测延迟只发 1 次探针
	calls.Store(0)
	if _, err := c.Latency(time.Second, 0); err != nil {
		t.Fatalf("热连接测延迟失败：%v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("30s 内活跃连接应只发 1 次探针，实际 %d 次", got)
	}

	// maxAge 内命中缓存：0 次探针
	calls.Store(0)
	if _, err := c.Latency(time.Second, 5*time.Second); err != nil {
		t.Fatalf("缓存测延迟失败：%v", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("maxAge 内不应重新发探针，实际 %d 次", got)
	}
}
