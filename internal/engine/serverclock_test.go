package engine

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/secret"
	"golang.org/x/crypto/ssh"
)

func TestServerClockReadAndSyncOverSSH(t *testing.T) {
	isolateFerryHome(t)
	var clock atomic.Int64
	clock.Store(1796640000123)
	d := newServeSSHDWithExec(t, func(cmd string, ch ssh.Channel) uint32 {
		switch {
		case cmd == serverClockRead:
			ms := clock.Load()
			fmt.Fprintf(ch, "%d %03d +0530\n", ms/1000, ms%1000)
		case cmd == serverClockSet:
			raw, err := io.ReadAll(ch)
			if err != nil {
				return 1
			}
			stamp, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
			if err != nil {
				return 1
			}
			clock.Store(int64(stamp * 1000))
		case strings.HasPrefix(cmd, "logger "):
		default:
			return 127
		}
		return 0
	})
	target := &config.Target{Name: "prod", Host: "127.0.0.1", Port: d.port, User: "root", Auth: "password", HostKey: ssh.FingerprintSHA256(d.key), Plain: true}
	e := &Engine{File: &config.File{Targets: map[string]*config.Target{"prod": target}}, Rep: &recRep{}, Getenv: func(key string) string {
		if key == secret.PasswordEnv(target.Name) {
			return "test-password"
		}
		return ""
	}}
	before, err := e.ServerTime(target.Name)
	if err != nil || before.UnixMillis != 1796640000123 || before.UTCOffsetMinutes != 330 {
		t.Fatalf("首次读取服务器时间：%+v, %v", before, err)
	}
	start := time.Now().UnixMilli()
	if err := e.SyncServerTime(target.Name); err != nil {
		t.Fatal(err)
	}
	after, err := e.ServerTime(target.Name)
	if err != nil || after.UnixMillis < start || after.UnixMillis > time.Now().UnixMilli() || after.UTCOffsetMinutes != before.UTCOffsetMinutes {
		t.Fatalf("校准应使用本机时间，按服务器时区显示：%+v, %v", after, err)
	}
	entries, err := LocalAuditLog(proto.AuditQuery{Kind: "server-time-sync"}, "", target.Name)
	if err != nil || len(entries) != 1 || entries[0].Result != "ok" {
		t.Fatalf("校准审计记录：%+v, %v", entries, err)
	}
}

func TestParseServerClockFallbackAndInvalidOutput(t *testing.T) {
	clock, err := parseServerClock("1700000000 %3N -0430", time.UnixMilli(1700000000200))
	if err != nil || clock.UnixMillis != 1700000000500 || clock.ClientUnixMillis != 1700000000200 || clock.UTCOffsetMinutes != -270 {
		t.Fatalf("仅支持秒级精度的 date：%+v, %v", clock, err)
	}
	for _, output := range []string{"", "bad 100 +0000", "1700000000 9999 +0000", "1700000000 000 invalid", "9223372036854775807 000 +0000"} {
		if clock, err := parseServerClock(output, time.Now()); err == nil {
			t.Fatalf("应拒绝 %q，实际：%+v", output, clock)
		}
	}
}
