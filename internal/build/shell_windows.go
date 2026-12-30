package build

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// cmd.exe 不按 CommandLineToArgv 规则解析参数，直接给出整条命令行。
// 仅含首尾空白行（如 YAML `|` 单行块末尾换行）时按单行直接执行；
// 真正的多行命令会写入经 call 与失败即停改写后的临时 .cmd 脚本，避免子 .cmd/.bat 静默跳过后续步骤。
func cmdExe(command, workdir string, env []string) (*exec.Cmd, func()) {
	trimmed := trimCmdBlankLines(command)
	if strings.Contains(trimmed, "\n") {
		f, err := os.CreateTemp("", "ferry-build-*.cmd")
		if err == nil {
			body := prepareCmdScript(trimmed, workdir, env)
			_, werr := f.WriteString(body)
			cerr := f.Close()
			if werr == nil && cerr == nil {
				p := f.Name()
				c := exec.Command("cmd.exe")
				// 通过 call 执行临时脚本，避免 cmd.exe 在顶层脚本代码块内执行 exit /b 时吞掉非零退出码。
				c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "call "` + p + `""`}
				return c, func() { _ = os.Remove(p) }
			}
			_ = os.Remove(f.Name())
		}
	}
	c := exec.Command("cmd.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + trimmed + `"`}
	return c, nil
}

func defaultShell(command, workdir string, env []string) (*exec.Cmd, func()) {
	return cmdExe(command, workdir, env)
}

func ownGroup(*exec.Cmd) {}

// killTree 结束构建进程及其子进程（cmd.exe 下的 mvn、java 等不会随父进程结束）。
func killTree(c *exec.Cmd) {
	if c.Process == nil {
		return
	}
	k := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(c.Process.Pid))
	k.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	if k.Run() != nil {
		c.Process.Kill()
	}
}
