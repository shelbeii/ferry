package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/settings"
)

func sample(ok bool) Event {
	ev := Event{Action: "deploy", OK: ok, Project: "shop", Target: "prod", Production: true, Release: "20261025-100000-abcd",
		Commit: "abc1234", Branch: "main", Actor: "zhangsan@PC（经 Claude Code · MCP）", ElapsedSec: 83, Time: time.Now(),
		Apps: []App{{Name: "api", Result: "OK"}, {Name: "web", Result: "OK"}}}
	if !ok {
		ev.Apps = []App{{Name: "api", Result: "ROLLED_BACK", Msg: "api 启动后退出"}, {Name: "web", Result: "SKIPPED"}}
		ev.Error = "prod：部署失败：api 部署失败"
	}
	return ev
}

type got struct {
	path, query string
	body        map[string]any
}

func server(t *testing.T, reply string) (*httptest.Server, *got) {
	g := &got{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g.path, g.query = r.URL.Path, r.URL.RawQuery
		json.Unmarshal(b, &g.body)
		io.WriteString(w, reply)
	}))
	t.Cleanup(s.Close)
	return s, g
}

func TestMarkdown(t *testing.T) {
	md := sample(true).Markdown()
	for _, want := range []string{"### ✅ shop 部署成功 · prod（生产）", "- 应用：api、web", "- 版本：20261025-100000-abcd", "- 提交：abc1234 · main", "用时 1 分 23 秒"} {
		if !strings.Contains(md, want) {
			t.Errorf("缺 %q：\n%s", want, md)
		}
	}
	// 各应用不是同一个提交：分开写；不在 git 里的（前端）不写提交
	mixed := sample(true)
	mixed.Commit, mixed.Branch = "", ""
	mixed.Apps = []App{{Name: "api", Result: "OK", Commit: "abc1234", Branch: "main", Dirty: true}, {Name: "web", Result: "OK"}}
	md = mixed.Markdown()
	if !strings.Contains(md, "- api 的提交：abc1234 · main（有没提交的修改）") || strings.Contains(md, "web 的提交") || strings.Contains(md, "- 提交：") {
		t.Errorf("分开写：\n%s", md)
	}
	// 只部署了不在 git 里的前端：没有提交这一行
	web := sample(true)
	web.Commit, web.Branch = "", ""
	web.Apps = []App{{Name: "web", Result: "OK"}}
	if md := web.Markdown(); strings.Contains(md, "提交") {
		t.Errorf("前端不在 git 里：\n%s", md)
	}
	md = sample(false).Markdown()
	for _, want := range []string{"❌ shop 部署失败", "- api：失败，已回滚到原来的版本（api 启动后退出）", "- web：没有部署（前面的应用失败了）", "- 原因："} {
		if !strings.Contains(md, want) {
			t.Errorf("缺 %q：\n%s", want, md)
		}
	}
}

func TestSendKinds(t *testing.T) {
	ctx := context.Background()
	s, g := server(t, `{"errcode":0,"errmsg":"ok"}`)
	if err := Send(ctx, Target{Channel: settings.NotifyChannel{Kind: "wecom"}, URL: s.URL + "/send?key=K"}, sample(true)); err != nil {
		t.Fatal(err)
	}
	if g.body["msgtype"] != "markdown" || !strings.Contains(g.body["markdown"].(map[string]any)["content"].(string), "部署成功") {
		t.Fatalf("企业微信：%v", g.body)
	}

	if err := Send(ctx, Target{Channel: settings.NotifyChannel{Kind: "dingtalk"}, URL: s.URL + "/robot/send?access_token=T", Sign: "SEC"}, sample(false)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(g.query, "access_token=T") || !strings.Contains(g.query, "timestamp=") || !strings.Contains(g.query, "sign=") {
		t.Fatalf("钉钉加签：%s", g.query)
	}
	if md := g.body["markdown"].(map[string]any); !strings.Contains(md["title"].(string), "部署失败") {
		t.Fatalf("钉钉：%v", g.body)
	}

	fs, fg := server(t, `{"code":0,"msg":"success"}`)
	if err := Send(ctx, Target{Channel: settings.NotifyChannel{Kind: "feishu"}, URL: fs.URL + "/hook/X", Sign: "SEC"}, sample(false)); err != nil {
		t.Fatal(err)
	}
	card := fg.body["card"].(map[string]any)
	if fg.body["msg_type"] != "interactive" || fg.body["sign"] == nil || card["header"].(map[string]any)["template"] != "red" {
		t.Fatalf("飞书：%v", fg.body)
	}

	ws, wg := server(t, `whatever`)
	if err := Send(ctx, Target{Channel: settings.NotifyChannel{Kind: "webhook"}, URL: ws.URL + "/ferry"}, sample(true)); err != nil {
		t.Fatal(err)
	}
	if wg.body["project"] != "shop" || wg.body["ok"] != true || !strings.Contains(wg.body["markdown"].(string), "部署成功") {
		t.Fatalf("自定义接口：%v", wg.body)
	}
}

func TestSendErrorsHideURL(t *testing.T) {
	ctx := context.Background()
	s, _ := server(t, `{"errcode":310000,"errmsg":"keywords not in content"}`)
	err := Send(ctx, Target{Channel: settings.NotifyChannel{Kind: "dingtalk"}, URL: s.URL + "/robot/send?access_token=SECRET"}, sample(true))
	if err == nil || !strings.Contains(err.Error(), "关键词") || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("%v", err)
	}
	err = Send(ctx, Target{Channel: settings.NotifyChannel{Kind: "wecom"}, URL: "http://127.0.0.1:1/send?key=SECRET"}, sample(true))
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("连不上时不能带出地址：%v", err)
	}
	if err := Send(ctx, Target{Channel: settings.NotifyChannel{Kind: "wecom"}, URL: "ftp://x"}, sample(true)); err == nil {
		t.Fatal("地址无效应报错")
	}
}

func TestMatch(t *testing.T) {
	ok, bad := sample(true), sample(false)
	ok.Production = false
	cases := []struct {
		ch   settings.NotifyChannel
		ev   Event
		want bool
	}{
		{settings.NotifyChannel{}, ok, true},
		{settings.NotifyChannel{Off: true}, ok, false},
		{settings.NotifyChannel{On: []string{"failure"}}, ok, false},
		{settings.NotifyChannel{On: []string{"failure"}}, bad, true},
		{settings.NotifyChannel{ProductionOnly: true}, ok, false},
		{settings.NotifyChannel{ProductionOnly: true}, bad, true},
		{settings.NotifyChannel{Scope: []string{"other"}}, ok, false},
		{settings.NotifyChannel{Scope: []string{"shop/prod"}}, ok, true},
		{settings.NotifyChannel{Scope: []string{"shop"}}, ok, true},
	}
	for i, c := range cases {
		if Match(c.ch, c.ev) != c.want {
			t.Errorf("%d：%+v", i, c.ch)
		}
	}
}

func TestEnvTargets(t *testing.T) {
	env := map[string]string{"FERRY_NOTIFY": "dingtalk:https://x/robot?access_token=1 webhook:https://y/hook", "FERRY_NOTIFY_SECRET": "S"}
	ts, err := EnvTargets(func(k string) string { return env[k] })
	if err != nil || len(ts) != 2 || ts[0].Channel.Kind != "dingtalk" || ts[0].Sign != "S" || ts[1].Sign != "" || ts[1].URL != "https://y/hook" {
		t.Fatalf("%v %+v", err, ts)
	}
	env["FERRY_NOTIFY"] = "slack:https://hooks.slack.com/services/T/B/X email:smtp://u:p@smtp.example.com:587/a@b.com?to=c@d.com"
	if ts, err := EnvTargets(func(k string) string { return env[k] }); err != nil || len(ts) != 2 {
		t.Fatalf("slack/email 应支持：%v %+v", err, ts)
	}
	env["FERRY_NOTIFY"] = "unknownkind:https://x"
	if _, err := EnvTargets(func(k string) string { return env[k] }); err == nil {
		t.Fatal("不认识的方式应报错")
	}
}

func TestCutBytes(t *testing.T) {
	s := strings.Repeat("部", 10) // 30 字节
	if c := cutBytes(s, 7); c != "部部…" {
		t.Fatalf("%q", c)
	}
}

func TestTargetPartialRecoverySummary(t *testing.T) {
	s := TargetSummary{Target: "a", Error: "部分恢复，需处理 1 项：web 版本冲突", RecoveryIssues: []string{"web 版本冲突"},
		Apps: []App{{Name: "api", Result: "REVERTED"}, {Name: "web", Result: "ROLLBACK_FAILED"}}}
	if got := targetFailSummary(s); got != s.Error {
		t.Fatalf("partial recovery shown as %s", got)
	}
}

func TestMultiTargetMarkdown(t *testing.T) {
	allOK := Event{
		Action: "deploy", OK: true, Project: "gztunnel", Target: "s1 等 3 台", Production: true,
		Release: "20261130-170000-abcd", Commit: "abc1234", Branch: "main", Actor: "ops", ElapsedSec: 42,
		Apps: []App{{Name: "api", Result: "OK"}, {Name: "web", Result: "OK"}},
		Targets: []TargetSummary{
			{Target: "s1", OK: true, Production: true},
			{Target: "s2", OK: true},
			{Target: "s3", OK: true},
		},
	}
	md := allOK.Markdown()
	for _, want := range []string{"### ✅ gztunnel 部署成功 · 3 台服务器（含生产）", "- 应用：api、web", "- 服务器：s1、s2、s3（共 3 台，全部成功）", "总用时 42 秒"} {
		if !strings.Contains(md, want) {
			t.Errorf("全部成功汇总缺 %q：\n%s", want, md)
		}
	}

	partial := Event{
		Action: "deploy", OK: false, Project: "gztunnel", Target: "s1 等 4 台",
		Release: "20261130-170000-abcd", Actor: "ops", ElapsedSec: 75,
		Apps: []App{{Name: "api", Result: "OK"}},
		Targets: []TargetSummary{
			{Target: "s1", OK: true},
			{Target: "s2", OK: false, Apps: []App{{Name: "api", Result: "ROLLED_BACK", Msg: "健康检查超时"}}, Error: "api 没有就绪"},
			{Target: "s3", OK: false, Reverted: true},
			{Target: "s4", OK: false, Skipped: true},
		},
	}
	pmd := partial.Markdown()
	partial.Targets[2].Error = "s3 观察期间出了问题"
	if got := partial.Markdown(); !strings.Contains(got, "↩️ s3：已回滚到部署前的版本（s3 观察期间出了问题）") {
		t.Errorf("missing original observation issue: %s", got)
	}
	for _, want := range []string{
		"### ❌ gztunnel 部署失败 · 4 台服务器（成功 1 / 失败 1 / 已回滚 1 / 未部署 1）",
		"❌ s2：api：失败，已回滚到原来的版本（健康检查超时）",
		"↩️ s3：已回滚到部署前的版本",
		"⏭️ 未部署（1 台）：s4",
		"✅ 成功（1 台）：s1",
	} {
		if !strings.Contains(pmd, want) {
			t.Errorf("部分失败汇总缺 %q：\n%s", want, pmd)
		}
	}
	// 失败明细应排在成功列表之前，避免 4KB 截断丢失错误原因
	if strings.Index(pmd, "❌ s2") > strings.Index(pmd, "✅ 成功") {
		t.Errorf("失败明细应优先展示：\n%s", pmd)
	}
}

func TestSendDisablesRedirects(t *testing.T) {
	if Client.CheckRedirect == nil {
		t.Fatal("默认 notify.Client 必须禁用自动重定向")
	}
	oldClient, oldDelays := Client, RetryDelays
	RetryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { Client, RetryDelays = oldClient, oldDelays })

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "<html>ok</html>")
	}))
	t.Cleanup(target.Close)

	var statusCode atomic.Int32
	var redirHits atomic.Int32
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirHits.Add(1)
		w.Header().Set("Location", target.URL+"/land?access_token=TOPSECRET")
		w.WriteHeader(int(statusCode.Load()))
		_, _ = io.WriteString(w, `<a href="`+target.URL+`/land?access_token=TOPSECRET">Redirect</a>`)
	}))
	t.Cleanup(redir.Close)

	ev := sample(false)
	cases := []struct {
		code int
		kind string
		sign string
	}{
		{http.StatusMovedPermanently, "webhook", "hmac-secret"},
		{http.StatusFound, "wecom", ""},
		{http.StatusSeeOther, "dingtalk", "SEC"},
		{http.StatusTemporaryRedirect, "webhook", "hmac-secret"},
		{http.StatusPermanentRedirect, "slack", ""},
		{http.StatusTemporaryRedirect, "feishu", "SEC"},
		{http.StatusFound, "telegram", "-100999"},
	}
	for _, c := range cases {
		statusCode.Store(int32(c.code))
		redirHits.Store(0)
		targetHits.Store(0)
		err := Send(context.Background(), Target{
			Channel: settings.NotifyChannel{Kind: c.kind},
			URL:     redir.URL + "/hook?access_token=TOPSECRET",
			Sign:    c.sign,
		}, ev)
		if err == nil {
			t.Fatalf("status=%d kind=%s：遇到重定向必须报错而非静默成功", c.code, c.kind)
		}
		if !strings.Contains(err.Error(), "重定向") || !strings.Contains(err.Error(), "https://") {
			t.Fatalf("status=%d kind=%s：错误信息应说明重定向并提示填写最终地址：%v", c.code, c.kind, err)
		}
		if strings.Contains(err.Error(), "TOPSECRET") {
			t.Fatalf("status=%d kind=%s：错误信息不得泄露令牌：%v", c.code, c.kind, err)
		}
		if got := targetHits.Load(); got != 0 {
			t.Fatalf("status=%d kind=%s：重定向目标收到了 %d 次请求，期望 0 次", c.code, c.kind, got)
		}
		if got := redirHits.Load(); got != 1 {
			t.Fatalf("status=%d kind=%s：3xx 不应重试，期望请求 1 次，实际 %d 次", c.code, c.kind, got)
		}
	}

	// 即便外部替换了一个未设置 CheckRedirect 的 Client，也不应跟随重定向且不修改外部对象
	custom := &http.Client{Timeout: 5 * time.Second}
	Client = custom
	statusCode.Store(http.StatusTemporaryRedirect)
	targetHits.Store(0)
	if err := Send(context.Background(), Target{
		Channel: settings.NotifyChannel{Kind: "webhook"},
		URL:     redir.URL + "/hook",
		Sign:    "hmac-secret",
	}, ev); err == nil || targetHits.Load() != 0 {
		t.Fatalf("自定义未设 CheckRedirect 的 Client 也不应跟随重定向：err=%v targetHits=%d", err, targetHits.Load())
	}
	if custom.CheckRedirect != nil {
		t.Fatal("sendHTTPOnce 不应修改调用方传入的 Client.CheckRedirect")
	}
}
