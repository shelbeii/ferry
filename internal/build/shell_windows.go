package build

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// cmd.exe 不按 CommandLineToArgv 规则解析参数，直接给出整条命令行。
// 多行命令会写入临时 .cmd 脚本执行，避免 cmd.exe /c 在首个换行处截断后续命令。
func cmdExe(command string) (*exec.Cmd, func()) {
	if strings.ContainsAny(command, "\r\n") {
		f, err := os.CreateTemp("", "ferry-build-*.cmd")
		if err == nil {
			body := "@echo off\r\n" + strings.ReplaceAll(strings.ReplaceAll(command, "\r\n", "\n"), "\n", "\r\n") + "\r\n"
			_, werr := f.WriteString(body)
			cerr := f.Close()
			if werr == nil && cerr == nil {
				p := f.Name()
				c := exec.Command("cmd.exe")
				c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c ""` + p + `""`}
				return c, func() { _ = os.Remove(p) }
			}
			_ = os.Remove(f.Name())
		}
	}
	c := exec.Command("cmd.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + command + `"`}
	return c, nil
}

func defaultShell(command string) (*exec.Cmd, func()) { return cmdExe(command) }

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
