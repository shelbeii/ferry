package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/ui"
)

// sshConfigCmd ferry ssh-config list [<路径>] [--json]：只读解析 ~/.ssh/config 主机清单，不执行 ProxyCommand。
func sshConfigCmd(c *cli, cio *cliIO, js *ui.JSON, fail func(error) int) int {
	sub := "list"
	var cfgPath string
	if len(c.pos) > 0 {
		if c.pos[0] == "list" {
			if len(c.pos) > 1 {
				cfgPath = c.pos[1]
			}
		} else {
			cfgPath = c.pos[0]
		}
	}
	if sub != "list" {
		return fail(errors.New("用法：ferry ssh-config list [<路径>] [--json]"))
	}
	if strings.TrimSpace(cfgPath) == "" {
		cfgPath = remote.DefaultSSHConfigPath()
	}
	hosts, err := remote.ParseSSHConfig(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			if js != nil {
				return ok0(js, map[string]any{"path": cfgPath, "hosts": []remote.SSHConfigHost{}})
			}
			fmt.Fprintf(cio.stdout, "未找到 %s\n", cfgPath)
			return 0
		}
		return fail(err)
	}
	if hosts == nil {
		hosts = []remote.SSHConfigHost{}
	}
	if js != nil {
		return ok0(js, map[string]any{"path": cfgPath, "hosts": hosts})
	}
	if len(hosts) == 0 {
		fmt.Fprintf(cio.stdout, "%s 中没有可导入的独立 Host 项\n", cfgPath)
		return 0
	}
	for _, h := range hosts {
		user := h.User
		if user == "" {
			user = "-"
		}
		extra := ""
		if h.ProxyJump != "" {
			extra += "  jump=" + h.ProxyJump
		}
		if h.IgnoredProxyCommand {
			extra += "  (已忽略 ProxyCommand)"
		}
		fmt.Fprintf(cio.stdout, "%-20s %s@%s:%d%s\n", h.Alias, user, h.HostName, h.Port, extra)
	}
	return 0
}
