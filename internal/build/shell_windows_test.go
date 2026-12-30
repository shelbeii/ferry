//go:build windows

package build

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestWindowsRunner(t *testing.T, workdir string, out *bytes.Buffer) *Runner {
	t.Helper()
	return &Runner{
		LogDir:  filepath.Join(workdir, "_logs"),
		LockDir: filepath.Join(workdir, "_locks"),
		Out:     out,
	}
}

func writeWinBatch(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsMultiLineCmdExecutesAllStepsAndAbortsOnFailure(t *testing.T) {
	work := t.TempDir()
	binDir := filepath.Join(work, "fakebin")
	// 模拟真实 npm.cmd（含 setlocal / endlocal / exit /b），放在自定义 PATH 中
	writeWinBatch(t, filepath.Join(binDir, "fake_npm.cmd"), `
@echo off
setlocal
echo NPM:%*
if "%1"=="fail" (
  endlocal
  exit /b 7
)
if "%1"=="negfail" (
  endlocal
  exit /b -1
)
if "%1"=="touch" (
  echo ok > "%2"
)
endlocal
exit /b 0
`)
	customPath := "PATH=" + binDir + ";" + os.Getenv("PATH")

	t.Run("multi-line .cmd step2 must execute", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		marker := filepath.Join(work, "step2_ran.txt")
		_, err := r.Run(&Step{
			Name:    "multi-ok",
			Command: "fake_npm ci\nfake_npm touch " + marker + "\necho ALL_DONE\n",
			Workdir: work,
			Env:     []string{customPath},
			Lock:    "multi-ok",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v\noutput:\n%s", err, out.String())
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("step 2 did not execute (marker missing): %v\noutput:\n%s", err, out.String())
		}
		got := out.String()
		if !strings.Contains(got, "NPM:ci") || !strings.Contains(got, "ALL_DONE") {
			t.Fatalf("missing expected output:\n%s", got)
		}
	})

	t.Run("step1 failure must abort and never run step2", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		marker := filepath.Join(work, "should_not_exist.txt")
		_, err := r.Run(&Step{
			Name:    "multi-fail",
			Command: "fake_npm fail\nfake_npm touch " + marker + "\necho SHOULD_NOT_PRINT\n",
			Workdir: work,
			Env:     []string{customPath},
			Lock:    "multi-fail",
		})
		if err == nil {
			t.Fatalf("expected build error when step 1 fails, got nil\noutput:\n%s", out.String())
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("step 2 must not execute after step 1 failure, but marker exists")
		}
		if strings.Contains(out.String(), "SHOULD_NOT_PRINT") {
			t.Fatalf("subsequent line executed after step 1 failure:\n%s", out.String())
		}
	})

	t.Run("negative exit code must abort", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		_, err := r.Run(&Step{
			Name:    "multi-negfail",
			Command: "fake_npm negfail\necho AFTER_NEG\n",
			Workdir: work,
			Env:     []string{customPath},
			Lock:    "multi-negfail",
		})
		if err == nil {
			t.Fatalf("expected error on negative exit code, got nil\noutput:\n%s", out.String())
		}
		if strings.Contains(out.String(), "AFTER_NEG") {
			t.Fatalf("line after negative-exit command should not execute:\n%s", out.String())
		}
	})

	t.Run("non-batch command failure in middle line must abort", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		_, err := r.Run(&Step{
			Name:    "mid-exe-fail",
			Command: "cmd /c exit /b 5\necho MASKED_BY_ZERO\n",
			Workdir: work,
			Lock:    "mid-exe-fail",
		})
		if err == nil {
			t.Fatalf("expected build failure when middle command fails, got nil\noutput:\n%s", out.String())
		}
		if strings.Contains(out.String(), "MASKED_BY_ZERO") {
			t.Fatalf("middle command failure was masked by subsequent echo:\n%s", out.String())
		}
	})

	t.Run("yaml single-line with trailing newline executes chain and aborts on failure", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		_, err := r.Run(&Step{
			Name:    "yaml-single-ok",
			Command: "fake_npm ci && fake_npm run build\n",
			Workdir: work,
			Env:     []string{customPath},
			Lock:    "yaml-single-ok",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v\noutput:\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "NPM:ci") || !strings.Contains(out.String(), "NPM:run build") {
			t.Fatalf("both chained commands must execute:\n%s", out.String())
		}

		out.Reset()
		_, err = r.Run(&Step{
			Name:    "yaml-single-fail",
			Command: "fake_npm fail && fake_npm run build\n",
			Workdir: work,
			Env:     []string{customPath},
			Lock:    "yaml-single-fail",
		})
		if err == nil {
			t.Fatalf("expected failure when first chained command fails")
		}
		if strings.Contains(out.String(), "NPM:run build") {
			t.Fatalf("second chained command must not execute after failure:\n%s", out.String())
		}
	})

	t.Run("multi-line && chain followed by next line executes all", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		_, err := r.Run(&Step{
			Name:    "multi-and",
			Command: "fake_npm step1 && fake_npm step2\nfake_npm step3\n",
			Workdir: work,
			Env:     []string{customPath},
			Lock:    "multi-and",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v\noutput:\n%s", err, out.String())
		}
		got := out.String()
		for _, want := range []string{"NPM:step1", "NPM:step2", "NPM:step3"} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in output:\n%s", want, got)
			}
		}
	})
}

func TestWindowsMultiLineWrapperMvnwAndGradlew(t *testing.T) {
	work := t.TempDir()
	writeWinBatch(t, filepath.Join(work, "mvnw.cmd"), `
@echo off
setlocal
if "%1"=="fail" (
  echo MVNW_FAIL
  endlocal
  exit /b 4
)
echo MVNW:%*
endlocal
exit /b 0
`)
	writeWinBatch(t, filepath.Join(work, "gradlew.bat"), `
@echo off
echo GRADLEW:%*
exit /b 0
`)

	var out bytes.Buffer
	r := newTestWindowsRunner(t, work, &out)
	_, err := r.Run(&Step{
		Name:    "wrappers-ok",
		Command: "./mvnw clean\n./mvnw package -DskipTests\n./gradlew bootJar\n",
		Workdir: work,
		Lock:    "wrappers-ok",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v\noutput:\n%s", err, out.String())
	}
	got := out.String()
	for _, want := range []string{"MVNW:clean", "MVNW:package -DskipTests", "GRADLEW:bootJar"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in output:\n%s", want, got)
		}
	}

	out.Reset()
	_, err = r.Run(&Step{
		Name:    "wrappers-fail",
		Command: "./mvnw fail\n./gradlew bootJar\n",
		Workdir: work,
		Lock:    "wrappers-fail",
	})
	if err == nil {
		t.Fatalf("expected failure when ./mvnw fail exits non-zero")
	}
	if strings.Contains(out.String(), "GRADLEW:bootJar") {
		t.Fatalf("gradlew must not execute after mvnw failure:\n%s", out.String())
	}
}

func TestWindowsMultiLineControlFlowContinuationAndRecovery(t *testing.T) {
	work := t.TempDir()
	subDir := filepath.Join(work, "sub")
	spaceDir := filepath.Join(work, "my tools")
	writeWinBatch(t, filepath.Join(work, "tool.cmd"), `
@echo off
if "%1"=="fail" exit /b 3
echo TOOL:%*
exit /b 0
`)
	writeWinBatch(t, filepath.Join(subDir, "subhelper.bat"), `
@echo off
echo SUBHELPER:%*
exit /b 0
`)
	writeWinBatch(t, filepath.Join(spaceDir, "spaced.cmd"), `
@echo off
echo SPACED:%*
exit /b 0
`)

	t.Run("if else for labels caret continuation cd and quoted path", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		cmd := strings.Join([]string{
			"rem tool.cmd should not run in comment",
			":: tool.cmd should not run in double-colon comment",
			"call tool.cmd already_called",
			"@tool.cmd at_prefixed",
			"if exist tool.cmd (",
			"  tool.cmd in_if_1",
			"  tool.cmd in_if_2",
			") else (",
			"  echo NO_ELSE",
			")",
			"for %%x in (a b) do tool.cmd loop_%%x",
			"tool.cmd line1 ^",
			"line2",
			`"` + filepath.Join(spaceDir, "spaced.cmd") + `" hello`,
			"cd sub",
			"subhelper ok",
			"cd ..",
			"goto :finish",
			"echo SKIPPED_BY_GOTO",
			":finish",
			"echo FINISHED",
		}, "\n")
		_, err := r.Run(&Step{
			Name:    "control-flow",
			Command: cmd,
			Workdir: work,
			Lock:    "control-flow",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v\noutput:\n%s", err, out.String())
		}
		got := out.String()
		for _, want := range []string{
			"TOOL:already_called",
			"TOOL:at_prefixed",
			"TOOL:in_if_1",
			"TOOL:in_if_2",
			"TOOL:loop_a",
			"TOOL:loop_b",
			"TOOL:line1 line2",
			"SPACED:hello",
			"SUBHELPER:ok",
			"FINISHED",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in output:\n%s", want, got)
			}
		}
		if strings.Contains(got, "SKIPPED_BY_GOTO") || strings.Contains(got, "NO_ELSE") {
			t.Fatalf("unexpected branch executed:\n%s", got)
		}
	})

	t.Run("explicit or-fallback and if-errorlevel handling are preserved", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		cmd := strings.Join([]string{
			"tool.cmd fail || echo RECOVERED_OR",
			"echo AFTER_OR",
			"tool.cmd fail",
			"if errorlevel 1 echo RECOVERED_IF",
			"tool.cmd final_ok",
		}, "\n")
		_, err := r.Run(&Step{
			Name:    "explicit-recovery",
			Command: cmd,
			Workdir: work,
			Lock:    "explicit-recovery",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v\noutput:\n%s", err, out.String())
		}
		got := out.String()
		for _, want := range []string{"RECOVERED_OR", "AFTER_OR", "RECOVERED_IF", "TOOL:final_ok"} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in output:\n%s", want, got)
			}
		}
	})

	t.Run("exit /b inside if block propagates non-zero exit code", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		cmd := strings.Join([]string{
			"if 1==1 (",
			"  echo FAILING_IN_BLOCK",
			"  exit /b 9",
			")",
			"echo AFTER_BLOCK",
		}, "\n")
		_, err := r.Run(&Step{
			Name:    "block-exit",
			Command: cmd,
			Workdir: work,
			Lock:    "block-exit",
		})
		if err == nil {
			t.Fatalf("expected non-zero exit from exit /b 9 inside if block, got nil\noutput:\n%s", out.String())
		}
		if strings.Contains(out.String(), "AFTER_BLOCK") {
			t.Fatalf("code after exit /b 9 block should not run:\n%s", out.String())
		}
	})
}

// R21 (B164): 真实 Windows cmd.exe 端到端回归测试：
// 在 || 兜底与 if errorlevel 处理之后自动通过 `(call )` 归零残留 errorlevel，
// 确保后续条件为假的 if exist 或带重定向的 echo 不误触发 cmdFailFastLine，
// 同时保持连续 if errorlevel 链的语义与真实失败命令的失败即停。
func TestR21WindowsErrorLevelResetAfterOrAndIfErrorLevel(t *testing.T) {
	work := t.TempDir()

	t.Run("or-fallback followed by false if-exist and echo succeeds", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		cmd := strings.Join([]string{
			"rmdir /s /q nonexistent_dir 2>nul || echo clean",
			"if exist nonexistent_file echo nope",
			"echo ok",
		}, "\n")
		_, err := r.Run(&Step{
			Name:    "r21-or-ifexist",
			Command: cmd,
			Workdir: work,
			Lock:    "r21-or-ifexist",
		})
		if err != nil {
			t.Fatalf("expected exit 0, got err=%v\noutput:\n%s", err, out.String())
		}
		got := out.String()
		if !strings.Contains(got, "clean") || !strings.Contains(got, "ok") {
			t.Fatalf("missing expected output:\n%s", got)
		}
		if strings.Contains(got, "nope") {
			t.Fatalf("false if-exist branch must not run:\n%s", got)
		}
	})

	t.Run("or-fallback followed by redirected echo succeeds", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		logFile := filepath.Join(work, "out.log")
		cmd := strings.Join([]string{
			"cmd /c exit 2 || echo recovered",
			"echo building > out.log",
			"echo after_redir",
		}, "\n")
		_, err := r.Run(&Step{
			Name:    "r21-or-redir",
			Command: cmd,
			Workdir: work,
			Lock:    "r21-or-redir",
		})
		if err != nil {
			t.Fatalf("expected exit 0, got err=%v\noutput:\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "recovered") || !strings.Contains(out.String(), "after_redir") {
			t.Fatalf("missing expected output:\n%s", out.String())
		}
		b, rerr := os.ReadFile(logFile)
		if rerr != nil || !strings.Contains(string(b), "building") {
			t.Fatalf("redirected log missing expected content: err=%v content=%q", rerr, string(b))
		}
	})

	t.Run("if-errorlevel handler followed by false if-exist succeeds", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		cmd := strings.Join([]string{
			"cmd /c exit 2",
			"if errorlevel 1 echo warn",
			"if exist nonexistent_file echo nope",
			"echo after_warn",
		}, "\n")
		_, err := r.Run(&Step{
			Name:    "r21-iferr-ifexist",
			Command: cmd,
			Workdir: work,
			Lock:    "r21-iferr-ifexist",
		})
		if err != nil {
			t.Fatalf("expected exit 0, got err=%v\noutput:\n%s", err, out.String())
		}
		got := out.String()
		if !strings.Contains(got, "warn") || !strings.Contains(got, "after_warn") {
			t.Fatalf("missing expected output:\n%s", got)
		}
		if strings.Contains(got, "nope") {
			t.Fatalf("false if-exist branch must not run:\n%s", got)
		}
	})

	t.Run("chained if-errorlevel checks preserve errorlevel between them", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		cmd := strings.Join([]string{
			"cmd /c exit 2",
			"if errorlevel 1 echo saw_ge_1",
			"if errorlevel 2 echo saw_ge_2",
			"if exist nonexistent_file echo nope",
			"echo chain_ok",
		}, "\n")
		_, err := r.Run(&Step{
			Name:    "r21-chained-iferr",
			Command: cmd,
			Workdir: work,
			Lock:    "r21-chained-iferr",
		})
		if err != nil {
			t.Fatalf("expected exit 0, got err=%v\noutput:\n%s", err, out.String())
		}
		got := out.String()
		for _, want := range []string{"saw_ge_1", "saw_ge_2", "chain_ok"} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in output:\n%s", want, got)
			}
		}
	})

	t.Run("genuine failing command still fails fast", func(t *testing.T) {
		var out bytes.Buffer
		r := newTestWindowsRunner(t, work, &out)
		cmd := strings.Join([]string{
			"rmdir /s /q nonexistent_dir 2>nul || echo clean",
			"cmd /c exit 5",
			"echo SHOULD_NOT_PRINT",
		}, "\n")
		_, err := r.Run(&Step{
			Name:    "r21-real-fail",
			Command: cmd,
			Workdir: work,
			Lock:    "r21-real-fail",
		})
		if err == nil {
			t.Fatalf("expected failure on cmd /c exit 5, got nil\noutput:\n%s", out.String())
		}
		if strings.Contains(out.String(), "SHOULD_NOT_PRINT") {
			t.Fatalf("subsequent line must not execute after real failure:\n%s", out.String())
		}
	})
}
