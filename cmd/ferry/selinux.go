package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/ui"
)

var selinuxUsage = errors.New(`用法：
  ferry selinux <目标> [--avc]                            查看服务器 SELinux 运行态、重启配置与错配状态
  ferry selinux permissive <目标> [--temp] [-y]           切换为 Permissive（默认持久化写入 /etc/selinux/config 并自动备份）
  ferry selinux enforcing  <目标> [--temp] [-y]           切换为 Enforcing（默认持久化写入 /etc/selinux/config 并自动备份）
  ferry selinux sync       <目标> [-y]                    将 /etc/selinux/config 同步为与当前运行态一致（不改当前运行态）
  ferry selinux fix        <目标> --spec <JSON> [--allow-changes] [-y]
                                                          在 Enforcing 下补齐指定程序/环境文件/目录/端口/布尔项的 SELinux 标签`)

func selinuxCmd(c *cli, e *engine.Engine, js *ui.JSON, con *ui.Console, fail func(error) int) int {
	ok := func(data any) int { return ok0(js, data) }
	if len(c.pos) == 0 {
		return fail(selinuxUsage)
	}
	switch sub := c.pos[0]; sub {
	case "permissive", "enforcing":
		if len(c.pos) < 2 {
			return fail(selinuxUsage)
		}
		persist := !c.has("temp")
		st, err := e.SELinuxSetMode(c.pos[1], sub, persist)
		if err != nil {
			return fail(err)
		}
		if js != nil {
			return ok(st)
		}
		if persist {
			con.OK("SELinux 已切换为 %s（已持久化写入 %s，备份：%s）", st.Runtime, st.ConfigPath, st.BackupPath)
		} else {
			con.OK("SELinux 已临时切换为 %s（未修改 %s，重启后将恢复为 %s）", st.Runtime, st.ConfigPath, st.Config)
		}
		return 0

	case "sync":
		if len(c.pos) < 2 {
			return fail(selinuxUsage)
		}
		st, err := e.SELinuxSyncConfig(c.pos[1])
		if err != nil {
			return fail(err)
		}
		if js != nil {
			return ok(st)
		}
		con.OK("已将 %s 同步为 SELINUX=%s（原文件备份：%s）", st.ConfigPath, st.Config, st.BackupPath)
		return 0

	case "fix":
		if len(c.pos) < 2 || strings.TrimSpace(c.flags["spec"]) == "" {
			return fail(selinuxUsage)
		}
		var spec proto.SELinuxFixSpec
		if err := json.Unmarshal([]byte(c.flags["spec"]), &spec); err != nil {
			return fail(fmt.Errorf("--spec 不是有效的 JSON：%v", err))
		}
		if c.has("allow-changes") {
			spec.AllowPkgChanges = true
		}
		st, err := e.SELinuxApplyFix(c.pos[1], spec)
		if err != nil {
			return fail(err)
		}
		if js != nil {
			return ok(st)
		}
		con.OK("SELinux 策略规则已应用（当前运行态：%s）", st.Runtime)
		return 0

	default:
		target := sub
		if sub == "status" {
			if len(c.pos) < 2 {
				return fail(selinuxUsage)
			}
			target = c.pos[1]
		}
		st, err := e.SELinuxStatus(target, c.has("avc"))
		if err != nil {
			return fail(err)
		}
		if js != nil {
			return ok(st)
		}
		if st == nil || (st.Runtime == "" && st.Config == "") {
			fmt.Println("SELinux   未启用 / 未安装")
			return 0
		}
		fmt.Printf("运行态    %s\n", st.Runtime)
		if st.Config != "" {
			fmt.Printf("重启配置  %s（%s）\n", st.Config, st.ConfigPath)
		}
		fmt.Printf("LSM 激活  %v\n", st.LSMActive)
		fmt.Printf("semanage  %v\n", st.HasSemanage)
		if st.Mismatch {
			con.Warn("运行态与重启配置不一致（%s）", st.MismatchKind)
		}
		for _, avc := range st.RecentAVCs {
			fmt.Printf("AVC       %s\n", avc)
		}
		return 0
	}
}
