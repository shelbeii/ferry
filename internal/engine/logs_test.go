package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestShGlob(t *testing.T) {
	if got := shGlob("/opt/my app/logs/app-*.log"); got != `'/opt/my app/logs/app-'*'.log'` {
		t.Errorf("%s", got)
	}
	if got := shGlob("a?b"); got != `'a'?'b'` {
		t.Errorf("%s", got)
	}
}

func TestFollowCmd(t *testing.T) {
	plain := followCmd(LogOptions{Lines: 100, Follow: true}, "/x/logs/app.log")
	if !strings.Contains(plain, "safe_log") || !strings.Contains(plain, "tail -n 100 -f") || strings.Contains(plain, " -F ") {
		t.Errorf("普通文件实时追踪应做符号链接复核并按句柄 -f 追踪：%s", plain)
	}
	plainOnce := followCmd(LogOptions{Lines: 100, Follow: false}, "/x/logs/app.log")
	if !strings.Contains(plainOnce, "safe_log") || !strings.Contains(plainOnce, "tail -n 100 --") || strings.Contains(plainOnce, "sleep 5") {
		t.Errorf("普通文件单次读取应做安全校验且不循环：%s", plainOnce)
	}
	if gz := followCmd(LogOptions{Lines: 50}, "/x/logs/a.log.gz"); !strings.Contains(gz, "gzip -dc") || !strings.Contains(gz, "safe_log") {
		t.Errorf(".gz：%s", gz)
	}
	once := followCmd(LogOptions{Lines: 100}, "/x/logs/app-*.log")
	if !strings.Contains(once, "ls -1td -- ") || !strings.Contains(once, "safe_log") || strings.Contains(once, "sleep 5") {
		t.Errorf("通配符、不持续：%s", once)
	}
	loop := followCmd(LogOptions{Lines: 100, Follow: true}, "/x/logs/app-*.log")
	if !strings.Contains(loop, "ls -1td -- ") || !strings.Contains(loop, "sleep 5 & sp=$!") || !strings.Contains(loop, "换到新的日志文件") || strings.Contains(loop, " -F ") {
		t.Errorf("通配符、持续：%s", loop)
	}
}

func TestParseGrep(t *testing.T) {
	// grep -n -C 1 的输出：两组之间是 --
	out := parseGrep("3-前一行\n4:第一条 ERROR\n5-后一行\n--\n9-前\n10:第二条 error\n", 1)
	if len(out.Matches) != 2 {
		t.Fatalf("%+v", out)
	}
	a, b := out.Matches[0], out.Matches[1]
	if a.Text != "第一条 ERROR" || strings.Join(a.Before, "|") != "前一行" || strings.Join(a.After, "|") != "后一行" {
		t.Errorf("第一条：%+v", a)
	}
	if b.Text != "第二条 error" || strings.Join(b.Before, "|") != "前" || len(b.After) != 0 {
		t.Errorf("第二条：%+v", b)
	}
	// 内容里带冒号、横线
	out = parseGrep("12:2026-10-19T10:00:00+0800 host app[1]: a-b: c\n", 0)
	if len(out.Matches) != 1 || out.Matches[0].Text != "2026-10-19T10:00:00+0800 host app[1]: a-b: c" {
		t.Errorf("%+v", out)
	}
}

func TestJournalAndComposeSearchCmd(t *testing.T) {
	// 无开始时间且未指定 All：默认加 -n 200000 限流（不与 --since 混用）
	cmd := journalSearchCmd("demo-api.service", nil, SearchOptions{Keyword: "ERROR", Limit: 50, Context: 2})
	if !strings.Contains(cmd, " -n 200000 ") || !strings.Contains(cmd, "grep -F -i -C 2 -n -m 51") {
		t.Fatalf("无 since 默认检索命令不对：%s", cmd)
	}
	// 指定 All：不加 -n 限制
	cmdAll := journalSearchCmd("demo-api.service", nil, SearchOptions{Keyword: "ERROR", All: true, Case: true, Limit: 10})
	if strings.Contains(cmdAll, "-n 200000") || strings.Contains(cmdAll, " -i ") {
		t.Fatalf("All/Case 检索命令不对：%s", cmdAll)
	}
	// 有 run.Start：带 --since 且不加 -n 200000（兼容老版 systemd 219）
	ts := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
	cmdRun := journalSearchCmd("demo-api.service", &proto.LogRun{Start: ts}, SearchOptions{Keyword: "warn", Limit: 20})
	if !strings.Contains(cmdRun, "--since ") || strings.Contains(cmdRun, "-n 200000") {
		t.Fatalf("有 since 的检索命令不对：%s", cmdRun)
	}
	// Compose 子服务搜索命令
	ccmd := composeSearchCmd("shop", "api", []proto.LogRun{{Current: true, Start: ts}}, SearchOptions{Keyword: "panic", Limit: 15})
	if !strings.Contains(ccmd, "docker compose -p 'shop' logs") || !strings.Contains(ccmd, "--since '2026-11-28T01:00:00Z'") || !strings.Contains(ccmd, "-- 'api'") {
		t.Fatalf("Compose 搜索命令不对：%s", ccmd)
	}
}
