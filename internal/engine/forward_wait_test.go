package engine

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

func TestForwardWaitAndFailureLifecycle(t *testing.T) {
	for _, kind := range []string{"reverse", "local", "socks", "http"} {
		t.Run(kind, func(t *testing.T) {
			key := t.Name()
			open := func() *forward {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				f := &forward{id: key, key: key, ln: ln, spec: ForwardSpec{Kind: kind, Port: 80}}
				f.register()
				t.Cleanup(f.close)
				if kind == "http" {
					go f.serveHTTP()
				} else {
					go f.accept(func(context.Context, net.Conn) {})
				}
				return f
			}
			has := func(incl bool) bool {
				for _, info := range ListForwards(incl) {
					if info.ID == key && info.Failure != "" {
						return true
					}
				}
				return false
			}
			first := open()
			info := first.info()
			first.ln.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if err := info.Wait(ctx); err == nil || !strings.Contains(err.Error(), "监听异常") || ctx.Err() != nil {
				t.Fatal("异常未唤醒等待", err)
			}
			if has(false) || !has(true) {
				t.Fatal("监听异常未隔离")
			}
			second := open()
			if has(true) {
				t.Fatal("重开后残留了旧故障")
			}
			stop, cancelStop := context.WithCancel(t.Context())
			cancelStop()
			if err := info.Wait(stop); err == nil {
				t.Fatal("旧实例丢失异常状态")
			}
			if err := second.info().Wait(stop); err != nil || has(true) {
				t.Fatal("正常关闭被报告为异常", err)
			}
		})
	}
}
