package artifact

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestResolveDockerBinUsesContextAndExtraEnvPath(t *testing.T) {
	dir := t.TempDir()
	binName := "docker"
	if runtime.GOOS == "windows" {
		binName = "docker.cmd"
	}
	fakeBin := filepath.Join(dir, binName)
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 清空进程 PATH，仅通过 WithDockerEnv 注入自定义 PATH，确保不会退回到陈旧的父进程 PATH 查找。
	t.Setenv("PATH", t.TempDir())

	ctx := WithDockerEnv(context.Background(), []string{"PATH=" + dir})
	got, env, err := ResolveDockerBin(ctx)
	if err != nil {
		t.Fatalf("ResolveDockerBin(ctx) 失败：%v", err)
	}
	if !strings.EqualFold(got, fakeBin) {
		t.Fatalf("ResolveDockerBin = %q, want %q", got, fakeBin)
	}
	if !strings.Contains(envValue(env, "PATH", runtime.GOOS), dir) {
		t.Fatalf("merged env 缺少自定义 PATH 目录 %q：%v", dir, envValue(env, "PATH", runtime.GOOS))
	}

	// 也支持仅通过 extraEnv（如 BuildDockerImage 的 opts.Env）覆盖 PATH。
	got2, _, err := ResolveDockerBin(context.Background(), "PATH="+dir)
	if err != nil {
		t.Fatalf("ResolveDockerBin(extraEnv) 失败：%v", err)
	}
	if !strings.EqualFold(got2, fakeBin) {
		t.Fatalf("ResolveDockerBin(extraEnv) = %q, want %q", got2, fakeBin)
	}
}

func TestMergeDockerEnvDeduplicatesKeys(t *testing.T) {
	base := []string{"PATH=/usr/bin:/bin", "FOO=old"}
	merged := mergeDockerEnvForOS("linux", ":", base, []string{"PATH=/custom/bin:/usr/bin", "FOO=new", "BAR=1"})
	if got := envValue(merged, "PATH", "linux"); got != "/custom/bin:/usr/bin" {
		t.Fatalf("PATH = %q", got)
	}
	if got := envValue(merged, "FOO", "linux"); got != "new" {
		t.Fatalf("FOO = %q", got)
	}
	if got := envValue(merged, "BAR", "linux"); got != "1" {
		t.Fatalf("BAR = %q", got)
	}
	// Windows 大小写不敏感覆盖 Path -> PATH
	winMerged := mergeDockerEnvForOS("windows", ";", []string{`Path=C:\Windows`}, []string{`PATH=D:\Docker;C:\Windows`})
	if len(winMerged) != 1 || envValue(winMerged, "PATH", "windows") != `D:\Docker;C:\Windows` {
		t.Fatalf("winMerged = %v", winMerged)
	}
}
