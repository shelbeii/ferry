package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/remote"
)

type ServerClock struct {
	UnixMillis       int64 `json:"unixMillis"`
	ClientUnixMillis int64 `json:"clientUnixMillis"` // 本机在 SSH 往返中点的时间
	UTCOffsetMinutes int   `json:"utcOffsetMinutes"`
}

const serverClockRead = `LC_ALL=C date '+%s %3N %z'`

func (e *Engine) ServerTime(target string) (*ServerClock, error) {
	var clock *ServerClock
	err := e.withConn(target, func(s *session) error {
		ctx, cancel := context.WithTimeout(e.ctx(), 10*time.Second)
		defer cancel()
		var line string
		var received time.Time
		start := time.Now()
		res, err := s.c.RunContext(ctx, serverClockRead, nil, func(out string) {
			line, received = out, time.Now()
		})
		if err != nil {
			if ctx.Err() == context.DeadlineExceeded {
				return errors.New("读取服务器时间超时")
			}
			return err
		}
		if res.Code != 0 {
			return fmt.Errorf("读取服务器时间失败：%s", strings.TrimSpace(res.Stderr))
		}
		clock, err = parseServerClock(line, start.Add(received.Sub(start)/2))
		return err
	})
	return clock, err
}

func parseServerClock(line string, clientAt time.Time) (*ServerClock, error) {
	invalid := errors.New("服务器返回的时间格式无效")
	fields := strings.Fields(line)
	if len(fields) != 3 {
		return nil, invalid
	}
	sec, err := strconv.ParseInt(fields[0], 10, 64)
	// JavaScript Date 的有效范围，也防止秒数乘以 1000 时溢出。
	if err != nil || sec < -8640000000000 || sec >= 8640000000000 {
		return nil, invalid
	}
	millis, err := strconv.Atoi(fields[1])
	if err != nil || millis < 0 || millis > 999 {
		// 部分 date 不认识 %N，只提供秒级精度。取该秒中点。
		if fields[1] != "%3N" && fields[1] != "3N" {
			return nil, invalid
		}
		millis = 500
	}
	zone, err := time.Parse("-0700", fields[2])
	if err != nil {
		return nil, invalid
	}
	_, offset := zone.Zone()
	return &ServerClock{UnixMillis: sec*1000 + int64(millis), ClientUnixMillis: clientAt.UnixMilli(), UTCOffsetMinutes: offset / 60}, nil
}

// 时间从 stdin 传入，等 SSH 通道及 sudo 认证就绪后才取本机时间。
// 优先按纳秒设置（GNU coreutils），不支持小数秒（BusyBox / Alpine）时自动回退为整数 Unix 秒。
const serverClockSet = `sh -c 'IFS= read -r stamp && { date -u -s "@$stamp" >/dev/null 2>&1 || exec date -u -s "@${stamp%%.*}" >/dev/null; }'`

func (e *Engine) SyncServerTime(target string) error {
	t, err := e.File.Target(target)
	if err != nil {
		return err
	}
	s, err := e.connectSSH(t)
	if err != nil {
		return err
	}
	defer s.close()
	// 改时钟后连接断开时结果可能未知，不重发写操作。
	err = s.setServerClock()
	if !isPrivilegeError(err) {
		s.audit(s.auditEntry("server-time-sync", target, "以本机时间校准服务器时钟", err))
	}
	return err
}

// serverClockSetTimeout 校准服务器时钟的默认超时（测试可缩短）。
var serverClockSetTimeout = 20 * time.Second

func (s *session) setServerClock() error {
	if s.sudo != "" && !s.allowsSudo() {
		return &remote.SudoError{Kind: "sudo-disabled", Message: "校准服务器时间需要 root 或启用 sudo"}
	}
	ctx, cancel := context.WithTimeout(s.e.ctx(), serverClockSetTimeout)
	defer cancel()
	var pipe *remote.Pipe
	var err error
	if s.passwordSudo() {
		pipe, err = s.c.StartSudoPipe(ctx, serverClockSet, s.sudoPassword)
		err = s.sudoError(err)
	} else {
		pipe, err = s.c.StartPipeContext(ctx, s.sudo+serverClockSet)
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && s.e.ctx().Err() == nil {
			return errors.New("同步服务器时间超时（20s）")
		}
		return err
	}
	defer pipe.Close()
	stop := context.AfterFunc(ctx, func() { pipe.Close() })
	defer stop()
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && s.e.ctx().Err() == nil {
			return errors.New("同步服务器时间超时（20s）")
		}
		return remote.ErrCanceled
	}
	now := time.Now()
	_, writeErr := fmt.Fprintf(pipe.In, "%d.%09d\n", now.Unix(), now.Nanosecond())
	pipe.In.Close()
	_, readErr := io.Copy(io.Discard, pipe.Out)
	waitErr := pipe.Wait()
	if ctx.Err() != nil {
		return errors.New("未收到校准结果，请刷新确认服务器当前时间")
	}
	if s.sudo != "" && waitErr != nil {
		if err := remote.ExplainSudoError(pipe.Stderr()); err != nil {
			return err
		}
	}
	if err := errors.Join(waitErr, writeErr, readErr); err != nil {
		if msg := strings.TrimSpace(pipe.Stderr()); msg != "" {
			return fmt.Errorf("校准服务器时间失败：%s", msg)
		}
		return fmt.Errorf("未能确认服务器时间已校准，请刷新核对：%w", err)
	}
	return nil
}
