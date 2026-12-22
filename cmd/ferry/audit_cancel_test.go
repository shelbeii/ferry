package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/settings"
)

func TestAuditCanceledLocalCommandsDoNotExport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dest := filepath.Join(home, "result.csv")
	for _, targeted := range []bool{true, false} {
		args := []string{"--local", "--out", dest}
		if targeted {
			args = append([]string{"dev"}, args...)
		}
		c, err := parseArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		fail := func(err error) int {
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			return 1
		}
		var rc int
		if targeted {
			rc = auditCmd(c, nil, &engine.Engine{File: &config.File{Project: "demo"}, Ctx: ctx}, nil, fail)
		} else {
			rc = auditLocalCmd(ctx, c, nil, nil, fail)
		}
		if _, err := os.Stat(dest); rc != 1 || !os.IsNotExist(err) {
			t.Fatalf("targeted=%v rc=%d 文件 %v", targeted, rc, err)
		}
	}
}

func TestStreamAuditCSVCancelBeforeRenamePreservesDestinationAndCleansTemp(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "audit.csv")
	if err := os.WriteFile(dest, []byte("keep-original"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	origHook := beforeAuditRename
	t.Cleanup(func() { beforeAuditRename = origHook })
	beforeAuditRename = func() {
		cancel()
	}
	_, err := streamAuditCSV(ctx, dest, proto.AuditQuery{}, true, func(proto.AuditQuery) (proto.AuditPage, error) {
		return proto.AuditPage{
			Items: []proto.AuditEntry{{Object: "row1", Actor: "alice"}},
			Total: 1,
		}, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != "keep-original" {
		t.Fatalf("destination file was altered on cancel: got=%q err=%v", got, err)
	}
	// 同目录不得残留 .ferry-audit-*.tmp 临时文件
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".ferry-audit-") {
			t.Fatalf("leftover temp file after cancel: %s", e.Name())
		}
	}
}

func TestAuditExportEnvCanceledDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "env.csv")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c, err := parseArgs([]string{"--out", dest})
	if err != nil {
		t.Fatal(err)
	}
	cio := &cliIO{
		ctx: ctx,
		getenv: func(k string) string {
			if k == "FERRY_AUDIT_CSV" {
				return `[{"object":"x"}]`
			}
			return ""
		},
	}
	var gotErr error
	rc := auditExportEnvCmd(ctx, c, cio, nil, func(err error) int { gotErr = err; return 1 })
	if rc != 1 || !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("expected canceled env export, rc=%d err=%v", rc, gotErr)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("canceled env export created file: %v", err)
	}
}

func TestTaskHistoryOverLimitWarningDistinguishesCorruptFromRunning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	dir := taskHistoryDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 写入一个 > 1MB 的损坏历史文件（没有任何运行中任务）
	if err := os.WriteFile(filepath.Join(dir, "corrupt-01.json"), bytes.Repeat([]byte("{"), (1<<20)+1024), 0o600); err != nil {
		t.Fatal(err)
	}
	var st settings.Settings
	st.UI.TaskMaxMB = 1
	var out bytes.Buffer
	c, _ := parseArgs([]string{"clean"})
	rc := taskHistoryCmd(c, &cliIO{ctx: t.Context(), stdout: &out, stderr: &bytes.Buffer{}, getenv: os.Getenv}, nil, st, func(err error) int {
		t.Fatalf("unexpected error: %v", err)
		return 1
	})
	if rc != 0 {
		t.Fatalf("rc=%d", rc)
	}
	msg := out.String()
	if !strings.Contains(msg, "损坏") || strings.Contains(msg, "运行中和正在保存") {
		t.Fatalf("warning should mention corrupt files without falsely claiming running tasks: %q", msg)
	}
	// 验证 --json 输出包含 corruptCount 与 runningCount
	var jsOut bytes.Buffer
	code := run([]string{"task-history", "list", "--json"}, &cliIO{ctx: t.Context(), stdout: &jsOut, stderr: &bytes.Buffer{}, getenv: os.Getenv, served: true})
	if code != 0 {
		t.Fatalf("json list rc=%d out=%s", code, jsOut.String())
	}
	var last struct {
		Data struct {
			RunningCount int `json:"runningCount"`
			CorruptCount int `json:"corruptCount"`
		} `json:"data"`
	}
	lines := bytes.Split(bytes.TrimSpace(jsOut.Bytes()), []byte("\n"))
	if err := json.Unmarshal(lines[len(lines)-1], &last); err != nil {
		t.Fatal(err)
	}
	if last.Data.RunningCount != 0 || last.Data.CorruptCount != 1 {
		t.Fatalf("expected runningCount=0 corruptCount=1, got %+v", last.Data)
	}
}

func TestStreamAuditCSVMidLoopAndNonAllCancel(t *testing.T) {
	// 1. 分页导出在中途第 2 页被取消（mid-write-loop）时不得覆盖目标文件也不得残留临时文件。
	dir := t.TempDir()
	dest := filepath.Join(dir, "audit-mid.csv")
	if err := os.WriteFile(dest, []byte("original-mid"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	_, err := streamAuditCSV(ctx, dest, proto.AuditQuery{}, true, func(q proto.AuditQuery) (proto.AuditPage, error) {
		calls++
		if calls == 1 {
			return proto.AuditPage{
				Items: []proto.AuditEntry{{Object: "row1", Actor: "alice"}},
				Total: 2,
				Next:  "snap-1.1",
				Start: "snap-1",
			}, nil
		}
		cancel()
		return proto.AuditPage{}, context.Canceled
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on page 2, got: %v", err)
	}
	if got, rerr := os.ReadFile(dest); rerr != nil || string(got) != "original-mid" {
		t.Fatalf("mid-loop cancel altered destination: got=%q err=%v", got, rerr)
	}

	// 2. all=false 单页导出在重命名前取消同样保护原文件并清理临时文件。
	dest2 := filepath.Join(dir, "audit-single.csv")
	if err := os.WriteFile(dest2, []byte("original-single"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	origHook := beforeAuditRename
	t.Cleanup(func() { beforeAuditRename = origHook })
	beforeAuditRename = func() { cancel2() }
	_, err = streamAuditCSV(ctx2, dest2, proto.AuditQuery{Limit: 10}, false, func(q proto.AuditQuery) (proto.AuditPage, error) {
		return proto.AuditPage{Items: []proto.AuditEntry{{Object: "row1", Actor: "bob"}}, Total: 1}, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for all=false, got: %v", err)
	}
	if got, rerr := os.ReadFile(dest2); rerr != nil || string(got) != "original-single" {
		t.Fatalf("all=false cancel altered destination: got=%q err=%v", got, rerr)
	}

	// 3. 非分页 writeAuditCSV 在已取消状态下不创建输出文件。
	dest3 := filepath.Join(dir, "audit-nonpaged.csv")
	ctx3, cancel3 := context.WithCancel(t.Context())
	cancel3()
	if err := writeAuditCSV(ctx3, dest3, []proto.AuditEntry{{Object: "row1"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for non-paged export, got: %v", err)
	}
	if _, serr := os.Stat(dest3); !os.IsNotExist(serr) {
		t.Fatalf("non-paged canceled export should not create file: %v", serr)
	}
}
