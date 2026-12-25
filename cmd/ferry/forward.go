package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/settings"
	"github.com/captain/ferry/internal/ui"
)

var forwardUsage = errors.New(`用法：
  ferry forward <目标> <端口> [--host 127.0.0.1] [--container 名字] [--local-port 端口] [--persistent] [--preset-id ID]
                                  这台电脑上开一个端口（只监听 127.0.0.1），经 SSH 转到服务器那边的地址；
                                  --local-port：指定本机监听端口（默认自动分配）；
                                  --container：端口只在容器里、没映射到主机时，连容器的 IP；
                                  --persistent：持久隧道（不因 30 分钟空闲自动关掉）。
                                  命令行下一直转发到按 Ctrl+C；桌面版临时网页转发空闲 30 分钟后自动关掉
  ferry forward reverse <目标> <远端端口> <本机地址:端口> [--host 127.0.0.1] [--persistent] [--preset-id ID]
                                  反向转发（-R）：在服务器监听端口，转到本机开发服务（如 127.0.0.1:3000）
  ferry forward socks <目标> [--local-port 1080] [--persistent] [--preset-id ID]
                                  动态 SOCKS5 代理（-D）：经 SSH 访问服务器内网
  ferry forward saved [list] [-c 配置] [--target 目标]  查看本机保存的 SSH 隧道端口映射规则
  ferry forward saved save        保存/更新规则（桌面版走 FERRY_TUNNEL_REQ；命令行可用 --target --kind --host --port --local-port --local-addr --container --name --auto-start -c）
  ferry forward saved remove <ID> 删除已保存的隧道规则
  ferry forward up <ID或名称>     一键开启已保存的隧道规则（自动标记持久保活）
  ferry forward list [--include-failed]  活跃的转发，可包含最近的监听异常（桌面版）
  ferry forward drain <隧道ID>  停止接入，等待存量连接结束
  ferry forward close [<本机端口|隧道ID>]  立即断开（不写 = 全部）
  ferry forward probe <目标> <端口>…  从这台电脑直接连服务器的这些端口，看能不能连上
  ferry forward reach <域名> <端口>  这台电脑能不能解析这个域名、连上端口
  ferry forward <目标> <端口> --vhost <域名> [--tls]   按域名转发网站（nginx 一个端口上有几个网站时）：请求里的 Host 换成域名
  ferry forward accounts | save-account | forget-account <目标>   打开网页时自动登录用的账号（桌面版用；参数在 FERRY_WEB_REQ）`)

var reVHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// forwardLocalCmd 不需要先加载当前目录 ferry.yaml 的 forward 子命令（list / drain / close / reach / saved / up）。
func forwardLocalCmd(c *cli, cio *cliIO, rep engine.Reporter, js *ui.JSON, con *ui.Console, st settings.Settings, fail func(error) int) int {
	if len(c.pos) == 0 {
		return fail(forwardUsage)
	}
	switch c.pos[0] {
	case "saved":
		return forwardSavedCmd(c, cio, js, con, fail)
	case "up":
		return forwardUpCmd(c, cio, rep, js, con, st, fail)
	default:
		return forwardCmd(c, cio, nil, js, con, fail)
	}
}

func forwardSavedCmd(c *cli, cio *cliIO, js *ui.JSON, con *ui.Console, fail func(error) int) int {
	ok := func(data any) int { return ok0(js, data) }
	sub := "list"
	if len(c.pos) > 1 {
		sub = c.pos[1]
	}
	switch sub {
	case "list":
		list, err := engine.ListSavedTunnels(c.flags["config"], c.flags["target"])
		if err != nil {
			return fail(err)
		}
		if js != nil {
			return ok(list)
		}
		if len(list) == 0 {
			fmt.Fprintln(cio.stdout, "暂无已保存的 SSH 隧道规则")
			return 0
		}
		for _, item := range list {
			auto := ""
			if item.AutoStart {
				auto = " [自动]"
			}
			label := item.Name
			if label == "" {
				label = "-"
			}
			fmt.Fprintf(cio.stdout, "%-16s %-7s %-18s %-20s %s%s\n", item.ID, item.Kind, item.Target, label, formatSavedTunnelCLI(item), auto)
		}
		return 0
	case "save":
		var in engine.SavedTunnel
		if raw := strings.TrimSpace(cio.getenv("FERRY_TUNNEL_REQ")); raw != "" {
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return fail(fmt.Errorf("FERRY_TUNNEL_REQ 格式错误：%w", err))
			}
		} else {
			cfgPath := c.flags["config"]
			if cfgPath == "" {
				var err error
				if cfgPath, err = config.Find("."); err != nil {
					return fail(err)
				}
			}
			in = engine.SavedTunnel{
				ID:        c.flags["id"],
				Name:      c.flags["name"],
				Config:    cfgPath,
				Target:    c.flags["target"],
				Kind:      c.flags["kind"],
				Host:      c.flags["host"],
				LocalAddr: c.flags["local-addr"],
				Container: c.flags["container"],
				AutoStart: c.has("auto-start"),
			}
			if v := strings.TrimSpace(c.flags["port"]); v != "" {
				p, err := strconv.Atoi(v)
				if err != nil {
					return fail(errors.New("--port 应为数字"))
				}
				in.Port = p
			}
			if v := strings.TrimSpace(c.flags["local-port"]); v != "" {
				p, err := strconv.Atoi(v)
				if err != nil {
					return fail(errors.New("--local-port 应为数字"))
				}
				in.LocalPort = p
			}
		}
		saved, err := engine.SaveTunnelPreset(in)
		if err != nil {
			return fail(err)
		}
		if con != nil {
			con.OK("已保存隧道规则 %s（%s）", saved.ID, formatSavedTunnelCLI(*saved))
		}
		return ok(saved)
	case "remove":
		if len(c.pos) < 3 {
			return fail(errors.New("用法：ferry forward saved remove <规则 ID>"))
		}
		removed, err := engine.RemoveSavedTunnel(c.pos[2])
		if err != nil {
			return fail(err)
		}
		if !removed {
			return fail(fmt.Errorf("没有找到隧道规则：%s", c.pos[2]))
		}
		if con != nil {
			con.OK("已删除隧道规则 %s", c.pos[2])
		}
		return ok(map[string]any{"removed": c.pos[2]})
	default:
		return fail(errors.New("用法：ferry forward saved [list|save|remove <ID>]"))
	}
}

func formatSavedTunnelCLI(t engine.SavedTunnel) string {
	switch t.Kind {
	case "reverse":
		h := t.Host
		if h == "" {
			h = "127.0.0.1"
		}
		return fmt.Sprintf("远端 %s:%d → 本机 %s", h, t.Port, t.LocalAddr)
	case "socks":
		if t.LocalPort > 0 {
			return fmt.Sprintf("socks5://127.0.0.1:%d", t.LocalPort)
		}
		return "socks5://127.0.0.1:(自动)"
	default:
		lp := "(自动)"
		if t.LocalPort > 0 {
			lp = strconv.Itoa(t.LocalPort)
		}
		if t.Container != "" {
			return fmt.Sprintf("127.0.0.1:%s → 容器 %s:%d", lp, t.Container, t.Port)
		}
		h := t.Host
		if h == "" {
			h = "127.0.0.1"
		}
		return fmt.Sprintf("127.0.0.1:%s → %s:%d", lp, h, t.Port)
	}
}

func forwardUpCmd(c *cli, cio *cliIO, rep engine.Reporter, js *ui.JSON, con *ui.Console, st settings.Settings, fail func(error) int) int {
	ok := func(data any) int { return ok0(js, data) }
	if len(c.pos) < 2 {
		return fail(errors.New("用法：ferry forward up <规则 ID 或名称>"))
	}
	saved, err := engine.GetSavedTunnel(c.pos[1])
	if err != nil {
		return fail(err)
	}
	f, err := config.LoadWithLocal(saved.Config)
	if err != nil {
		return fail(fmt.Errorf("读取隧道关联配置 %s 失败：%w", saved.Config, err))
	}
	e := &engine.Engine{
		File:             f,
		Rep:              rep,
		Settings:         st,
		AcceptNewHostKey: st.Connect.AcceptNewHostKey,
		Pool:             cio.pool,
		Ctx:              cio.ctx,
		Getenv:           cio.getenv,
	}
	info, err := e.OpenForwardSpec(saved.ToForwardSpec())
	if err != nil {
		return fail(err)
	}
	var readyMsg string
	switch info.Kind {
	case "reverse":
		readyMsg = fmt.Sprintf("已开启反向转发：%s（经 %s），按 Ctrl+C 停止", info.To, info.Server)
	case "socks":
		readyMsg = fmt.Sprintf("已开启 SOCKS5 代理：socks5://127.0.0.1:%d（经 %s），按 Ctrl+C 停止", info.Local, info.Server)
	default:
		readyMsg = fmt.Sprintf("已转发：127.0.0.1:%d → %s（经 %s），按 Ctrl+C 停止", info.Local, info.To, info.Server)
	}
	return waitForward(cio, js, con, fail, ok, info, readyMsg)
}

// forwardCmd ferry forward …（「软件」页「打开网页」与 SSH 隧道管理用）。
func forwardCmd(c *cli, cio *cliIO, e *engine.Engine, js *ui.JSON, con *ui.Console, fail func(error) int) int {
	ok := func(data any) int { return ok0(js, data) }
	if len(c.pos) == 0 {
		return fail(forwardUsage)
	}
	parseLocalPort := func() (int, error) {
		if v := strings.TrimSpace(c.flags["local-port"]); v != "" {
			p, err := strconv.Atoi(v)
			if err != nil || p <= 0 || p > 65535 {
				return 0, errors.New("--local-port 要写 1～65535 的端口")
			}
			return p, nil
		}
		return 0, nil
	}
	switch c.pos[0] {
	case "list":
		return ok(engine.ListForwards(c.has("include-failed")))
	case "drain":
		if len(c.pos) != 2 {
			return fail(forwardUsage)
		}
		if err := engine.DrainForward(c.pos[1]); err != nil {
			return fail(err)
		}
		return ok(engine.Forwards())
	case "close":
		n := 0
		if len(c.pos) > 1 {
			if p, err := strconv.Atoi(c.pos[1]); err == nil {
				n = engine.CloseForwards(p)
			} else {
				n = engine.CloseForwardByID(c.pos[1])
			}
		} else {
			n = engine.CloseForwards(0)
		}
		if js == nil {
			con.OK("关掉了 %d 个转发", n)
		}
		return ok(map[string]int{"closed": n})
	case "reverse":
		if len(c.pos) < 4 {
			return fail(forwardUsage)
		}
		remotePort, err := strconv.Atoi(c.pos[2])
		if err != nil {
			return fail(errors.New("远端端口不对：" + c.pos[2]))
		}
		info, err := e.OpenForwardSpec(engine.ForwardSpec{
			Target:     c.pos[1],
			Kind:       "reverse",
			Host:       c.flags["host"],
			Port:       remotePort,
			LocalAddr:  c.pos[3],
			PresetID:   strings.TrimSpace(c.flags["preset-id"]),
			Persistent: c.has("persistent"),
		})
		if err != nil {
			return fail(err)
		}
		return waitForward(cio, js, con, fail, ok, info, fmt.Sprintf("已开启反向转发：%s（经 %s），按 Ctrl+C 停止", info.To, info.Server))
	case "socks":
		if len(c.pos) < 2 {
			return fail(forwardUsage)
		}
		lp, err := parseLocalPort()
		if err != nil {
			return fail(err)
		}
		info, err := e.OpenForwardSpec(engine.ForwardSpec{
			Target:     c.pos[1],
			Kind:       "socks",
			LocalPort:  lp,
			PresetID:   strings.TrimSpace(c.flags["preset-id"]),
			Persistent: c.has("persistent"),
		})
		if err != nil {
			return fail(err)
		}
		return waitForward(cio, js, con, fail, ok, info, fmt.Sprintf("已开启 SOCKS5 代理：socks5://127.0.0.1:%d（经 %s），按 Ctrl+C 停止", info.Local, info.Server))
	case "accounts", "save-account", "forget-account":
		// 网页登录用的账号（带密码）：只给桌面版
		if !cio.served {
			return fail(errors.New("ferry forward " + c.pos[0] + " 只能由 Ferry 桌面版调用"))
		}
		if len(c.pos) < 2 {
			return fail(forwardUsage)
		}
		var req struct {
			engine.WebQuery
			User string `json:"user"`
		}
		if err := json.Unmarshal([]byte(cio.getenv("FERRY_WEB_REQ")), &req); err != nil {
			return fail(fmt.Errorf("FERRY_WEB_REQ 格式不对：%w", err))
		}
		switch c.pos[0] {
		case "accounts":
			list, err := e.WebAccounts(c.pos[1], req.WebQuery)
			if err != nil {
				return fail(err)
			}
			return ok(list)
		case "save-account":
			if strings.TrimSpace(req.User) == "" {
				return fail(errors.New("要填账号"))
			}
			if err := e.SaveWebAccount(c.pos[1], req.WebQuery, strings.TrimSpace(req.User), cio.getenv("FERRY_WEB_PASSWORD")); err != nil {
				return fail(err)
			}
		default:
			if err := e.ForgetWebAccount(c.pos[1], req.WebQuery, req.User); err != nil {
				return fail(err)
			}
		}
		return ok(map[string]any{})
	case "reach":
		// 用域名直接打开网站前：这台电脑能不能解析这个域名、连上端口
		if len(c.pos) < 3 {
			return fail(forwardUsage)
		}
		port, err := strconv.Atoi(c.pos[2])
		if err != nil {
			return fail(forwardUsage)
		}
		return ok(engine.Reach(c.pos[1], port, 4*time.Second))
	case "probe":
		if len(c.pos) < 3 {
			return fail(forwardUsage)
		}
		var ports []int
		for _, a := range c.pos[2:] {
			for _, s := range strings.Split(a, ",") {
				p, err := strconv.Atoi(strings.TrimSpace(s))
				if err != nil || p <= 0 || p > 65535 {
					return fail(errors.New("端口不对：" + s))
				}
				ports = append(ports, p)
			}
		}
		res, err := e.PortCheck(c.pos[1], ports, 3*time.Second)
		if err != nil {
			return fail(err)
		}
		return ok(res)
	}
	if len(c.pos) < 2 {
		return fail(forwardUsage)
	}
	port, err := strconv.Atoi(c.pos[1])
	if err != nil {
		return fail(forwardUsage)
	}
	lp, err := parseLocalPort()
	if err != nil {
		return fail(err)
	}
	spec := engine.ForwardSpec{
		Target:     c.pos[0],
		Host:       c.flags["host"],
		Port:       port,
		LocalPort:  lp,
		Container:  c.flags["container"],
		VHost:      strings.ToLower(strings.TrimSpace(c.flags["vhost"])),
		TLS:        c.has("tls"),
		PresetID:   strings.TrimSpace(c.flags["preset-id"]),
		Persistent: c.has("persistent"),
	}
	if spec.VHost != "" && !reVHost.MatchString(spec.VHost) {
		return fail(errors.New("--vhost 要写域名"))
	}
	if spec.Host != "" && spec.Container != "" {
		return fail(errors.New("--host 和 --container 只能用一个"))
	}
	info, err := e.OpenForward(spec)
	if err != nil {
		return fail(err)
	}
	return waitForward(cio, js, con, fail, ok, info, fmt.Sprintf("已转发：127.0.0.1:%d → %s（经 %s），按 Ctrl+C 停止", info.Local, info.To, info.Server))
}

var waitForwardInfo = func(info *engine.ForwardInfo, ctx context.Context) error {
	return info.Wait(ctx)
}

func waitForward(cio *cliIO, js *ui.JSON, con *ui.Console, fail func(error) int, ok func(any) int, info *engine.ForwardInfo, readyMsg string) int {
	if cio.served {
		return ok(info)
	}
	// 命令行：一直转发到被打断；--json 模式下 con 为空，改由结构化日志与结束结果输出。
	if js != nil {
		js.Info("%s", readyMsg)
	} else {
		con.OK("%s", readyMsg)
	}
	ctx := cio.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	if err := waitForwardInfo(info, ctx); err != nil {
		return fail(err)
	}
	if js != nil {
		return ok(info)
	}
	return 0
}
