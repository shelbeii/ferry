package artifact

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/flock"
)

func writeFakeDockerCLI(t *testing.T, dir, shBody, cmdBody string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		p := filepath.Join(dir, "docker.cmd")
		if err := os.WriteFile(p, []byte("@echo off\r\n"+cmdBody), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := filepath.Join(dir, "docker")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+shBody), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRedactDockerBuildArgs(t *testing.T) {
	in := []string{
		"buildx", "build", "--load",
		"--platform", "linux/amd64",
		"--build-arg", "NPM_TOKEN=ghp_secret_123",
		"--build-arg", "PIP_INDEX_URL=https://user:pass@pypi.internal/simple?a=b",
		"--build-arg=GH_TOKEN=tok=with=eq",
		"--build-arg", "NO_VALUE_KEY",
		"--build-arg=NO_VALUE_EQ",
		"-t", "myapp:v1", "/ctx",
	}
	got := redactDockerBuildArgs(in)
	want := []string{
		"buildx", "build", "--load",
		"--platform", "linux/amd64",
		"--build-arg", "NPM_TOKEN=******",
		"--build-arg", "PIP_INDEX_URL=******",
		"--build-arg=GH_TOKEN=******",
		"--build-arg", "NO_VALUE_KEY",
		"--build-arg=NO_VALUE_EQ",
		"-t", "myapp:v1", "/ctx",
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("redactDockerBuildArgs:\n got: %q\nwant: %q", got, want)
	}
	// 不得原地修改输入切片
	if in[6] != "NPM_TOKEN=ghp_secret_123" {
		t.Fatalf("原始参数被意外改写：%q", in[6])
	}
}

func TestBuildDockerImageRedactsBuildArgsMasksOutputAndSetsLogMode(t *testing.T) {
	binDir := t.TempDir()
	ctxDir := t.TempDir()
	logDir := t.TempDir()

	const (
		npmToken     = "ghp_super_secret_token_98765"
		pypiPass     = "pypi_secret_pass_54321"
		omittedToken = "ferry_omit_secret_11111"
		bearerToken  = "bearer_secret_22222"
		keyBody      = "MIIEvgIBADANBgSecretKeyBody"
		plainVal     = "plain_non_secret_val_xyz"
	)

	shScript := strings.Join([]string{
		`if [ "$1" = "buildx" ]; then exit 1; fi`,
		`echo "Step 1/2 : FROM alpine:3.20"`,
		`echo "npm secret: ` + npmToken + `"`,
		`echo "pypi url: https://alice:` + pypiPass + `@pypi.internal/simple"`,
		`echo "pypi raw pass: ` + pypiPass + `"`,
		`echo "omitted secret: ` + omittedToken + `"`,
		`echo "Authorization: Bearer ` + bearerToken + `"`,
		`echo "-----BEGIN PRIVATE KEY-----"`,
		`echo "` + keyBody + `"`,
		`echo "-----END PRIVATE KEY-----"`,
		`echo "build failed with token ` + npmToken + `" 1>&2`,
		`exit 1`,
	}, "\n") + "\n"

	cmdScript := strings.Join([]string{
		`if "%~1"=="buildx" exit /b 1`,
		`echo Step 1/2 : FROM alpine:3.20`,
		`echo npm secret: ` + npmToken,
		`echo pypi url: https://alice:` + pypiPass + `@pypi.internal/simple`,
		`echo pypi raw pass: ` + pypiPass,
		`echo omitted secret: ` + omittedToken,
		`echo Authorization: Bearer ` + bearerToken,
		`echo -----BEGIN PRIVATE KEY-----`,
		`echo ` + keyBody,
		`echo -----END PRIVATE KEY-----`,
		`echo build failed with token ` + npmToken + ` 1>&2`,
		`exit /b 1`,
	}, "\r\n") + "\r\n"

	writeFakeDockerCLI(t, binDir, shScript, cmdScript)

	var outBuf bytes.Buffer
	err := BuildDockerImage(context.Background(), DockerBuildOptions{
		App:        "demo-api",
		ContextDir: ctxDir,
		Tag:        "demo-api:test",
		Args: map[string]string{
			"NPM_TOKEN":     npmToken,
			"PIP_INDEX_URL": "https://alice:" + pypiPass + "@pypi.internal/simple",
			"PLAIN_ARG":     plainVal,
		},
		LogDir:  logDir,
		Env:     []string{"PATH=" + binDir, "FERRY_API_TOKEN=" + omittedToken},
		OmitEnv: []string{"FERRY_API_TOKEN"},
		Out:     &outBuf,
	})
	if err == nil {
		t.Fatal("期望 fake docker 返回失败")
	}

	ents, readDirErr := os.ReadDir(logDir)
	if readDirErr != nil || len(ents) != 1 {
		t.Fatalf("应生成 1 个构建日志，实际：%v %v", len(ents), readDirErr)
	}
	logPath := filepath.Join(logDir, ents[0].Name())
	if runtime.GOOS != "windows" {
		fi, statErr := os.Stat(logPath)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("Docker 构建日志权限应为 0600，实际：%04o", perm)
		}
	}
	logBytes, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	logText := string(logBytes)
	outText := outBuf.String()
	errText := err.Error()

	// 1. 日志头部命令中所有 --build-arg 值都必须脱敏
	for _, wantHeader := range []string{
		"--build-arg NPM_TOKEN=******",
		"--build-arg PIP_INDEX_URL=******",
		"--build-arg PLAIN_ARG=******",
	} {
		if !strings.Contains(logText, wantHeader) {
			t.Fatalf("构建日志命令头缺少脱敏占位 %q：\n%s", wantHeader, logText)
		}
	}
	if strings.Contains(logText, plainVal) {
		t.Fatalf("日志命令头不应以明文记录 --build-arg 值 %q：\n%s", plainVal, logText)
	}

	// 2. 日志文件、实时输出与错误摘要均不得泄漏任何敏感凭据或私钥体
	secrets := []string{npmToken, pypiPass, omittedToken, bearerToken, keyBody}
	for _, secret := range secrets {
		if strings.Contains(logText, secret) {
			t.Errorf("构建日志泄漏敏感值 %q：\n%s", secret, logText)
		}
		if strings.Contains(outText, secret) {
			t.Errorf("实时输出泄漏敏感值 %q：\n%s", secret, outText)
		}
		if strings.Contains(errText, secret) {
			t.Errorf("错误摘要泄漏敏感值 %q：\n%s", secret, errText)
		}
	}

	// 3. 正常输出与脱敏占位保留完整
	if !strings.Contains(logText, "Step 1/2 : FROM alpine:3.20") || !strings.Contains(outText, "Step 1/2 : FROM alpine:3.20") {
		t.Fatalf("正常构建日志行被意外破坏：\nlog=%s\nout=%s", logText, outText)
	}
	if !strings.Contains(errText, "build failed with token ******") {
		t.Fatalf("错误摘要尾部未包含脱敏后的报错行：%s", errText)
	}
}

func TestPushAndPullDockerImageMaskOutput(t *testing.T) {
	binDir := t.TempDir()
	const regToken = "reg_secret_push_token_77777"
	shScript := `echo "push auth Bearer ` + regToken + `" 1>&2; exit 1` + "\n"
	cmdScript := "echo push auth Bearer " + regToken + " 1>&2\r\nexit /b 1\r\n"
	writeFakeDockerCLI(t, binDir, shScript, cmdScript)

	ctx := WithDockerEnv(context.Background(), []string{"PATH=" + binDir})
	var pushOut bytes.Buffer
	if err := PushLocalDockerImage(ctx, "example.com/app:v1", &pushOut); err == nil {
		t.Fatal("PushLocalDockerImage 应返回错误")
	} else if strings.Contains(err.Error(), regToken) || strings.Contains(pushOut.String(), regToken) {
		t.Fatalf("PushLocalDockerImage 泄漏令牌：err=%v out=%s", err, pushOut.String())
	}

	var pullOut bytes.Buffer
	if err := PullLocalDockerImage(ctx, "example.com/app:v1", "linux/amd64", &pullOut); err == nil {
		t.Fatal("PullLocalDockerImage 应返回错误")
	} else if strings.Contains(err.Error(), regToken) || strings.Contains(pullOut.String(), regToken) {
		t.Fatalf("PullLocalDockerImage 泄漏令牌：err=%v out=%s", err, pullOut.String())
	}
}

func TestBuildDockerImageLockRespectsContextCancel(t *testing.T) {
	ctxDir := t.TempDir()
	lockDir := t.TempDir()
	lockName := dockerBuildLockName(ctxDir)

	unlock, err := flock.Lock(filepath.Join(lockDir, lockName+".lock"), time.Second, nil)
	if err != nil {
		t.Fatalf("预先获取构建锁失败：%v", err)
	}
	defer unlock()

	// 1. 等锁期间取消 ctx：应立即中断并返回 context.Canceled
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	waitedLock := ""
	start := time.Now()
	err = BuildDockerImage(ctx, DockerBuildOptions{
		App:        "demo",
		ContextDir: ctxDir,
		Tag:        "demo:test",
		LockDir:    lockDir,
		OnWait: func(lock string) {
			waitedLock = lock
			cancel()
		},
	})
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("等锁期间取消 ctx 应返回 context.Canceled，实际：%v", err)
	}
	if waitedLock != lockName {
		t.Fatalf("OnWait 锁名 = %q, want %q", waitedLock, lockName)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("等锁取消响应过慢：%v", elapsed)
	}

	// 2. 已取消的 ctx：直接返回 context.Canceled，不触发等锁
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	onWaitCalled := false
	err = BuildDockerImage(canceledCtx, DockerBuildOptions{
		App:        "demo",
		ContextDir: ctxDir,
		Tag:        "demo:test",
		LockDir:    lockDir,
		OnWait:     func(string) { onWaitCalled = true },
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消 ctx 应返回 context.Canceled，实际：%v", err)
	}
	if onWaitCalled {
		t.Fatal("已取消 ctx 不应进入等锁回调")
	}

	// 3. 超时 ctx：应返回 context.DeadlineExceeded 而非阻塞 1 小时
	timeoutCtx, cancelTimeout := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancelTimeout()
	start = time.Now()
	err = BuildDockerImage(timeoutCtx, DockerBuildOptions{
		App:        "demo",
		ContextDir: ctxDir,
		Tag:        "demo:test",
		LockDir:    lockDir,
	})
	elapsed = time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("等锁超时应返回 context.DeadlineExceeded，实际：%v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("等锁超时响应过慢：%v", elapsed)
	}
}
