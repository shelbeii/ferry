package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrimCmdBlankLinesAndMultiLineDetection(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantTrim  string
		multiLine bool
	}{
		{"plain single line", "npm ci && npm run build", "npm ci && npm run build", false},
		{"yaml literal block trailing LF", "npm ci && npm run build\n", "npm ci && npm run build", false},
		{"yaml literal block CRLF and blanks", "\r\n  \r\nnpm ci && npm run build\r\n\r\n", "npm ci && npm run build", false},
		{"two lines", "npm ci\nnpm run build\n", "npm ci\nnpm run build", true},
		{"crlf two lines", "mvnw.cmd clean\r\nmvnw.cmd package\r\n", "mvnw.cmd clean\nmvnw.cmd package", true},
		{"only blank lines", "  \n\t\r\n", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := trimCmdBlankLines(tc.in); got != tc.wantTrim {
				t.Fatalf("trimCmdBlankLines(%q) = %q, want %q", tc.in, got, tc.wantTrim)
			}
			if got := isMultiLineCmd(tc.in); got != tc.multiLine {
				t.Fatalf("isMultiLineCmd(%q) = %v, want %v", tc.in, got, tc.multiLine)
			}
		})
	}
}

func TestPrepareCmdScriptBasicAndKnownBatchTools(t *testing.T) {
	dir := t.TempDir()
	script := prepareCmdScript("npm ci\npnpm build\nyarn test\nnpx vite build\nmvn package\nmvnw.cmd clean\ngradlew.bat bootJar\n", dir, nil)

	wantLines := []string{
		"@echo off",
		"call npm ci",
		cmdFailFastLine,
		"call pnpm build",
		cmdFailFastLine,
		"call yarn test",
		cmdFailFastLine,
		"call npx vite build",
		cmdFailFastLine,
		"call mvn package",
		cmdFailFastLine,
		"call mvnw.cmd clean",
		cmdFailFastLine,
		"call gradlew.bat bootJar",
		cmdFailFastLine,
		"",
	}
	want := strings.Join(wantLines, "\r\n")
	if script != want {
		t.Fatalf("prepareCmdScript mismatch:\ngot:\n%s\nwant:\n%s", script, want)
	}
}

func TestPrepareCmdScriptPathExtAndEnvPrecedence(t *testing.T) {
	work := t.TempDir()
	binCmdFirst := filepath.Join(work, "bin1")
	binExeSecond := filepath.Join(work, "bin2")
	subDir := filepath.Join(work, "web")
	for _, d := range []string{binCmdFirst, binExeSecond, subDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// bin1 有 custom.cmd、both.exe、both.cmd、pnpm.exe；bin2 有 custom.exe 与 secondtool.bat；web 有 localweb.cmd
	writeEmpty := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeEmpty(filepath.Join(binCmdFirst, "custom.cmd"))
	writeEmpty(filepath.Join(binCmdFirst, "both.exe"))
	writeEmpty(filepath.Join(binCmdFirst, "both.cmd"))
	writeEmpty(filepath.Join(binCmdFirst, "pnpm.exe"))
	writeEmpty(filepath.Join(binExeSecond, "custom.exe"))
	writeEmpty(filepath.Join(binExeSecond, "secondtool.bat"))
	writeEmpty(filepath.Join(subDir, "localweb.cmd"))

	// 后写入的 PATH 应覆盖先写入的 Path（大小写不敏感）
	env := []string{
		"Path=" + binExeSecond,
		"PATH=" + binCmdFirst + ";" + binExeSecond,
		"PATHEXT=.COM;.EXE;.BAT;.CMD",
	}
	cmd := strings.Join([]string{
		"custom --v",
		"both --v",
		"both.cmd --v",
		"pnpm install",
		"secondtool run",
		`.\node_modules\.bin\vite build`,
		"cd web",
		"localweb pack",
		"cd ..",
		`"C:\Program Files\nodejs\npm.cmd" --version`,
	}, "\n")

	got := prepareCmdScript(cmd, work, env)

	// custom 在 bin1 中首先命中 custom.cmd -> 必须加 call
	if !strings.Contains(got, "\r\ncall custom --v\r\n") {
		t.Fatalf("custom.cmd in PATH should be wrapped with call:\n%s", got)
	}
	// both 同时存在 both.exe 与 both.cmd，且 .EXE 在 PATHEXT 中排前面 -> 不应加 call
	if strings.Contains(got, "call both --v") || !strings.Contains(got, "\r\nboth --v\r\n") {
		t.Fatalf("both.exe takes PATHEXT precedence over both.cmd:\n%s", got)
	}
	// 显式指定 .cmd 后缀 -> 必须加 call
	if !strings.Contains(got, "\r\ncall both.cmd --v\r\n") {
		t.Fatalf("explicit .cmd must be wrapped with call:\n%s", got)
	}
	// pnpm.exe 真实存在于 PATH -> 不应误判为 .cmd
	if strings.Contains(got, "call pnpm install") || !strings.Contains(got, "\r\npnpm install\r\n") {
		t.Fatalf("real pnpm.exe should not be wrapped with call:\n%s", got)
	}
	// bin2 中的 secondtool.bat -> 必须加 call
	if !strings.Contains(got, "\r\ncall secondtool run\r\n") {
		t.Fatalf("secondtool.bat in PATH should be wrapped with call:\n%s", got)
	}
	// 尚未生成的 node_modules\.bin\vite -> 兜底识别并加 call
	if !strings.Contains(got, "\r\ncall .\\node_modules\\.bin\\vite build\r\n") {
		t.Fatalf("node_modules\\.bin tool should be wrapped with call:\n%s", got)
	}
	// cd web 后识别 web\localweb.cmd -> 必须加 call
	if !strings.Contains(got, "\r\ncall localweb pack\r\n") {
		t.Fatalf("cd web + localweb.cmd should be wrapped with call:\n%s", got)
	}
	// 带空格引号路径的 .cmd -> 必须加 call 且保留引号
	if !strings.Contains(got, "\r\ncall \"C:\\Program Files\\nodejs\\npm.cmd\" --version\r\n") {
		t.Fatalf("quoted .cmd path should be wrapped cleanly:\n%s", got)
	}
}

func TestPrepareCmdScriptPreservesBuiltinsCommentsLabelsControlFlowAndCall(t *testing.T) {
	dir := t.TempDir()
	cmd := strings.Join([]string{
		"@echo off",
		":: npm ci should never be rewritten in :: comment",
		"rem npm ci && mvn package should stay untouched in rem",
		"@rem yarn build",
		":build_start",
		`set "MSG=npm & yarn"`,
		"echo.hello",
		"D:",
		"call npm ci",
		"CALL mvnw.cmd clean",
		"@call yarn test",
		"@npm run lint",
		"echo start && npm run build && mvn package",
		"echo hi 2>&1 & npm run postbuild",
		`>build.log npm run report`,
		"if exist package.json npm ci",
		`if /i not "%SKIP%"=="1" npm run build`,
		"if %COUNT% gtr 0 (npm run a && npm run b) else npm run fallback",
		"if exist dist (",
		"  rmdir /s /q dist",
		"  npm run build",
		") else (",
		"  echo clean",
		")",
		"for %%p in (npm yarn) do echo %%p",
		"for %%d in (web admin) do (",
		"  npm run %%d",
		")",
		"npm run build ^",
		"--mode prod",
		"echo literal ^& npm",
		"start /wait tool.cmd",
		"cmd /c tool.cmd",
		"goto :done",
		":done",
		"echo all done",
	}, "\n")

	got := prepareCmdScript(cmd, dir, nil)

	mustContain := []string{
		"\r\n@echo off\r\n:: npm ci should never be rewritten in :: comment\r\n",
		"\r\nrem npm ci && mvn package should stay untouched in rem\r\n",
		"\r\n@rem yarn build\r\n",
		"\r\n:build_start\r\n",
		"\r\nset \"MSG=npm & yarn\"\r\n",
		"\r\necho.hello\r\n",
		"\r\nD:\r\n",
		"\r\ncall npm ci\r\n",
		"\r\nCALL mvnw.cmd clean\r\n",
		"\r\n@call yarn test\r\n",
		"\r\n@call npm run lint\r\n",
		"\r\necho start && call npm run build && call mvn package\r\n",
		"\r\necho hi 2>&1 & call npm run postbuild\r\n",
		"\r\n>build.log call npm run report\r\n",
		"\r\nif exist package.json call npm ci\r\n",
		"\r\nif /i not \"%SKIP%\"==\"1\" call npm run build\r\n",
		"\r\nif %COUNT% gtr 0 (call npm run a && call npm run b) else call npm run fallback\r\n",
		"if exist dist (\r\n  rmdir /s /q dist\r\n  call npm run build\r\n) else (\r\n  echo clean\r\n)\r\n" + cmdFailFastLine + "\r\n",
		"\r\nfor %%p in (npm yarn) do echo %%p\r\n",
		"for %%d in (web admin) do (\r\n  call npm run %%d\r\n)\r\n" + cmdFailFastLine + "\r\n",
		"call npm run build ^\r\n--mode prod\r\n" + cmdFailFastLine + "\r\n",
		"\r\necho literal ^& npm\r\n",
		"\r\nstart /wait tool.cmd\r\n",
		"\r\ncmd /c tool.cmd\r\n",
		"\r\ngoto :done\r\n:done\r\necho all done\r\n",
	}
	for _, want := range mustContain {
		if !strings.Contains(got, want) {
			t.Errorf("missing expected snippet %q in generated script:\n%s", want, got)
		}
	}

	mustNotContain := []string{
		"call call ",
		"CALL call ",
		"call @",
		"in (call npm",
		"call echo",
		"call set ",
		"call rmdir",
		"call start",
		"call cmd",
		"call goto",
		"call rem",
		"call :build_start",
		"call :done",
		"call D:",
		"call --mode",
		"call 1",
		"call tool.cmd",
	}
	for _, bad := range mustNotContain {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected snippet %q in generated script:\n%s", bad, got)
		}
	}
}

func TestPrepareCmdScriptRespectsExplicitErrorHandling(t *testing.T) {
	dir := t.TempDir()
	cmd := strings.Join([]string{
		"tool.cmd check",
		"if errorlevel 1 echo fallback",
		"tool.cmd probe",
		"if %errorlevel% neq 0 set RECOVERED=1",
		"tool.cmd maybe || echo ignored",
		"echo continuing",
		"npm run build",
	}, "\n")

	got := prepareCmdScript(cmd, dir, nil)
	want := strings.Join([]string{
		"@echo off",
		"call tool.cmd check",
		"if errorlevel 1 echo fallback",
		cmdResetErrorLevelLine,
		"call tool.cmd probe",
		"if %errorlevel% neq 0 set RECOVERED=1",
		cmdResetErrorLevelLine,
		"call tool.cmd maybe || echo ignored",
		cmdResetErrorLevelLine,
		"echo continuing",
		"call npm run build",
		cmdFailFastLine,
		"",
	}, "\r\n")
	if got != want {
		t.Fatalf("explicit error handling mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestR21PrepareCmdScriptErrorLevelResetRules(t *testing.T) {
	dir := t.TempDir()
	cmd := strings.Join([]string{
		"rmdir /s /q dist 2>nul || echo clean",
		"if exist .env.local copy .env.local dist\\",
		"cmd /c exit 2",
		"if errorlevel 1 echo lv1",
		":: comment between chained errorlevel checks",
		"if errorlevel 2 echo lv2",
		"if exist extra.cfg copy extra.cfg dist\\",
		"echo done",
	}, "\n")

	got := prepareCmdScript(cmd, dir, nil)
	want := strings.Join([]string{
		"@echo off",
		"rmdir /s /q dist 2>nul || echo clean",
		cmdResetErrorLevelLine,
		"if exist .env.local copy .env.local dist\\",
		cmdFailFastLine,
		"cmd /c exit 2",
		"if errorlevel 1 echo lv1",
		":: comment between chained errorlevel checks",
		"if errorlevel 2 echo lv2",
		cmdResetErrorLevelLine,
		"if exist extra.cfg copy extra.cfg dist\\",
		cmdFailFastLine,
		"echo done",
		"",
	}, "\r\n")
	if got != want {
		t.Fatalf("errorlevel reset mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestPrepareCmdScriptDoubleCaretAndQuotedCaretDoNotContinue(t *testing.T) {
	dir := t.TempDir()
	cmd := strings.Join([]string{
		"echo literal ^^",
		"npm ci",
		`echo "quoted^"`,
		"npm run build",
	}, "\n")

	got := prepareCmdScript(cmd, dir, nil)
	if !strings.Contains(got, "\r\necho literal ^^\r\ncall npm ci\r\n") {
		t.Fatalf("double caret should not swallow next line:\n%s", got)
	}
	if !strings.Contains(got, "\r\necho \"quoted^\"\r\ncall npm run build\r\n") {
		t.Fatalf("caret inside quotes should not swallow next line:\n%s", got)
	}
}

func TestNormalizeWrapperCommandMultiLineCmd(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"mvnw", "mvnw.cmd", "gradlew", "gradlew.bat"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("echo ok\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, cmd, shell, goos, want string
	}{
		{
			name:  "windows multi-line mvnw gets call",
			cmd:   "./mvnw clean\n./mvnw package -DskipTests",
			shell: "",
			goos:  "windows",
			want:  "call mvnw.cmd clean\ncall mvnw.cmd package -DskipTests",
		},
		{
			name:  "windows multi-line gradlew gets call",
			cmd:   "gradlew clean\n./gradlew :api:bootJar -x test",
			shell: "cmd",
			goos:  "windows",
			want:  "call gradlew.bat clean\ncall gradlew.bat :api:bootJar -x test",
		},
		{
			name:  "windows yaml single-line with trailing newline stays single-line",
			cmd:   "./mvnw clean && ./mvnw package\n",
			shell: "",
			goos:  "windows",
			want:  "mvnw.cmd clean && mvnw.cmd package\n",
		},
		{
			name:  "windows multi-line already called does not double call",
			cmd:   "call ./mvnw clean\nCALL ./gradlew build",
			shell: "",
			goos:  "windows",
			want:  "call mvnw.cmd clean\nCALL gradlew.bat build",
		},
		{
			name:  "windows multi-line @ prefix keeps @ before call",
			cmd:   "@./mvnw clean\n@./mvnw package",
			shell: "",
			goos:  "windows",
			want:  "@call mvnw.cmd clean\n@call mvnw.cmd package",
		},
		{
			name:  "windows multi-line compound and parens",
			cmd:   "echo start & ./mvnw clean\n(./gradlew build)",
			shell: "",
			goos:  "windows",
			want:  "echo start & call mvnw.cmd clean\n(call gradlew.bat build)",
		},
		{
			name:  "windows multi-line rem comment untouched",
			cmd:   "rem ./mvnw clean\n./mvnw package",
			shell: "",
			goos:  "windows",
			want:  "rem ./mvnw clean\ncall mvnw.cmd package",
		},
		{
			name:  "windows single quote does not swallow separator",
			cmd:   "echo don't && ./mvnw clean\n./mvnw package",
			shell: "",
			goos:  "windows",
			want:  "echo don't && call mvnw.cmd clean\ncall mvnw.cmd package",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeWrapperCommand(tc.cmd, dir, tc.shell, tc.goos); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
