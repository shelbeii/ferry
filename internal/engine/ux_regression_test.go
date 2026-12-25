package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
)

func TestParseSSHInternalHandlesHeaderlessAndMultiStateSS(t *testing.T) {
	// 覆盖：1) 正常带 State 列（ESTAB + LISTEN）；2) 某些旧版/单态 ss 省略 State 列（以 Recv-Q 数字起头）
	raw := strings.Join([]string{
		"@@self 9999",
		"@@now 2000",
		"@@ps",
		"900 1 1000 ? /usr/sbin/sshd -D",
		"1200 900 60 ? sshd: root@notty",
		"1201 1200 60 ? /usr/libexec/openssh/sftp-server",
		"1300 900 40 ? sshd: dev@notty",
		"@@ss",
		`ESTAB 0 0 10.0.0.2:22 192.168.1.50:54321 users:(("sshd",pid=1200,fd=3))`,
		`0 0 10.0.0.2:22 192.168.1.88:60001 users:(("sshd",pid=1300,fd=3))`,
		`LISTEN 0 128 127.0.0.1:9090 0.0.0.0:* users:(("sshd",pid=1300,fd=8))`,
	}, "\n")
	rep, _, err := parseSSHInternal(strings.Split(raw, "\n"), "10.0.0.1:12345", 22)
	if err != nil {
		t.Fatalf("parseSSHInternal 失败：%v", err)
	}
	type peer struct {
		from string
		port int
	}
	byPID := map[int]peer{}
	for _, s := range rep.Sessions {
		byPID[s.PID] = peer{s.From, s.FromPort}
	}
	if got := byPID[1200]; got.from != "192.168.1.50" || got.port != 54321 {
		t.Fatalf("PID 1200 应从 ESTAB 行识别来源 IP:Port，实际 %+v", got)
	}
	if got := byPID[1300]; got.from != "192.168.1.88" || got.port != 60001 {
		t.Fatalf("PID 1300 应从无 State 列的 ss 行兜底识别来源 IP:Port，实际 %+v", got)
	}
}

func TestPortCheckRespectsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := &Engine{
		Ctx: ctx,
		File: &config.File{
			Targets: map[string]*config.Target{
				"srv": {Name: "srv", Host: "192.0.2.1", Port: 22},
			},
		},
	}
	start := time.Now()
	_, err := e.PortCheck("srv", []int{80, 443, 8080}, 5*time.Second)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("已取消的 PortCheck 应立即返回 ErrCanceled，实际：%v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("PortCheck 取消响应过慢：%v", time.Since(start))
	}
}
