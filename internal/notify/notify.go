// Package notify 部署通知：部署、回滚结束后把结果发到企业微信、钉钉、飞书的群机器人，或自己的接口。
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/settings"
)

// Event 一次部署或回滚的结果。自定义接口收到的就是它（外加 title、markdown）。
type Event struct {
	Action     string `json:"action"` // deploy | rollback | test | alert（服务器告警）| recovered（告警的问题恢复了）
	OK         bool   `json:"ok"`
	Project    string `json:"project"`
	Target     string `json:"target"`
	Host       string `json:"host,omitempty"`
	Production bool   `json:"production,omitempty"`
	Release    string `json:"release,omitempty"` // 部署的版本；回滚时为回到的版本（读不到时为空）
	Commit     string `json:"commit,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Dirty      bool   `json:"dirty,omitempty"` // 有没提交的修改
	Actor      string `json:"actor"`
	Apps       []App  `json:"apps"`
	// Targets 一次部署到多台服务器时各台的汇总明细（单台部署为空）。
	Targets    []TargetSummary `json:"targets,omitempty"`
	Error      string          `json:"error,omitempty"`
	ElapsedSec int             `json:"elapsedSec,omitempty"`
	Time       time.Time       `json:"time"`
	// Lines 服务器告警：发现的问题（或恢复了的问题），每条一句
	Lines []string `json:"lines,omitempty"`
}

// TargetSummary 多台服务器一次部署中单台的汇总结果。
type TargetSummary struct {
	Target         string   `json:"target"`
	Host           string   `json:"host,omitempty"`
	Production     bool     `json:"production,omitempty"`
	OK             bool     `json:"ok"`
	Reverted       bool     `json:"reverted,omitempty"`
	Traffic        string   `json:"traffic,omitempty"`
	RecoveryIssues []string `json:"recoveryIssues,omitempty"`
	Skipped        bool     `json:"skipped,omitempty"`
	Apps           []App    `json:"apps,omitempty"`
	Error          string   `json:"error,omitempty"`
	ElapsedSec     int      `json:"elapsedSec,omitempty"`
}

// App 一个应用的结果。Result：OK | ROLLED_BACK | FAILED | ROLLBACK_FAILED | SKIPPED | REVERTED
type App struct {
	Name   string `json:"name"`
	Result string `json:"result"`
	Msg    string `json:"msg,omitempty"`
	// Commit、Branch、Dirty 这个应用的提交：各应用不是同一个提交时才有（是同一个时写在 Event 上）
	Commit string `json:"commit,omitempty"`
	Branch string `json:"branch,omitempty"`
	Dirty  bool   `json:"dirty,omitempty"`
}

var resultText = map[string]string{
	"OK":              "成功",
	"ROLLED_BACK":     "失败，已回滚到原来的版本",
	"FAILED":          "失败",
	"ROLLBACK_FAILED": "失败，回滚也失败了，需要人工处理",
	"SKIPPED":         "没有部署（前面的应用失败了）",
	"REVERTED":        "部署成功后又回滚到部署前的版本（别的服务器失败了）",
}

// Title 一行标题：✅ shop 部署成功 · prod 或 ✅ shop 部署成功 · 7 台服务器
func (ev Event) Title() string {
	what := map[string]string{"deploy": "部署", "rollback": "回滚", "test": "测试消息"}[ev.Action]
	if ev.Action == "test" {
		return "🔔 Ferry 部署通知" + what
	}
	where := ev.Project + " · " + ev.Target
	if ev.Project == "" {
		where = ev.Target
	}
	switch ev.Action {
	case "alert":
		return fmt.Sprintf("⚠️ %s 服务器告警（%d 项）", where, len(ev.Lines))
	case "recovered":
		return fmt.Sprintf("✅ %s 恢复正常（%d 项）", where, len(ev.Lines))
	}
	mark, res := "✅", "成功"
	if !ev.OK {
		mark, res = "❌", "失败"
	}
	if len(ev.Targets) > 1 {
		okN, failN, revN, skipN, hasProd := ev.targetStats()
		prod := ""
		if hasProd || ev.Production {
			prod = "（含生产）"
		}
		if ev.OK {
			return fmt.Sprintf("%s %s %s%s · %d 台服务器%s", mark, ev.Project, what, res, len(ev.Targets), prod)
		}
		var parts []string
		if okN > 0 {
			parts = append(parts, fmt.Sprintf("成功 %d", okN))
		}
		if failN > 0 {
			parts = append(parts, fmt.Sprintf("失败 %d", failN))
		}
		if revN > 0 {
			parts = append(parts, fmt.Sprintf("已回滚 %d", revN))
		}
		if skipN > 0 {
			parts = append(parts, fmt.Sprintf("未部署 %d", skipN))
		}
		detail := ""
		if len(parts) > 0 {
			detail = "（" + strings.Join(parts, " / ") + "）"
		}
		return fmt.Sprintf("%s %s %s%s · %d 台服务器%s%s", mark, ev.Project, what, res, len(ev.Targets), detail, prod)
	}
	prod := ""
	if ev.Production {
		prod = "（生产）"
	}
	return fmt.Sprintf("%s %s %s%s · %s%s", mark, ev.Project, what, res, ev.Target, prod)
}

func (ev Event) targetStats() (okN, failN, revN, skipN int, hasProd bool) {
	for _, t := range ev.Targets {
		if t.Production {
			hasProd = true
		}
		switch {
		case t.Skipped:
			skipN++
		case t.Reverted:
			revN++
		case t.OK:
			okN++
		default:
			failN++
		}
	}
	return
}

func formatTargetList(names []string, limit int) string {
	if len(names) <= limit || limit <= 0 {
		return strings.Join(names, "、")
	}
	return strings.Join(names[:limit], "、") + fmt.Sprintf(" 等 %d 台", len(names))
}

func targetFailSummary(t TargetSummary) string {
	if t.Error != "" && len(t.RecoveryIssues) > 0 {
		return cut(oneLine(t.Error), 200)
	}
	var bad []string
	for _, a := range t.Apps {
		if a.Result == "OK" || a.Result == "SKIPPED" {
			continue
		}
		s := a.Name + "：" + orRaw(resultText[a.Result], a.Result)
		if a.Msg != "" {
			s += "（" + cut(oneLine(a.Msg), 120) + "）"
		}
		bad = append(bad, s)
	}
	if len(bad) > 0 {
		return strings.Join(bad, "；")
	}
	if t.Error != "" {
		return cut(oneLine(t.Error), 200)
	}
	return "部署失败"
}

// lines 正文各行（不含标题）。
func (ev Event) lines() []string {
	if ev.Action == "test" {
		return []string{"这是一条测试消息：部署、回滚结束后会在这里通知。", "发自：" + ev.Actor}
	}
	if ev.Action == "alert" || ev.Action == "recovered" {
		out := append([]string{}, ev.Lines...)
		if ev.Host != "" {
			out = append(out, "服务器："+ev.Host)
		}
		return append(out, "时间："+ev.Time.Local().Format("2006-01-02 15:04"))
	}
	var out []string
	if len(ev.Targets) > 1 {
		var appNames []string
		seenApp := map[string]bool{}
		for _, a := range ev.Apps {
			if !seenApp[a.Name] {
				seenApp[a.Name] = true
				appNames = append(appNames, a.Name)
			}
		}
		if len(appNames) > 0 {
			out = append(out, "应用："+strings.Join(appNames, "、"))
		}
		var okNames, skipNames []string
		if ev.OK {
			for _, t := range ev.Targets {
				okNames = append(okNames, t.Target)
			}
			out = append(out, fmt.Sprintf("服务器：%s（共 %d 台，全部成功）", formatTargetList(okNames, 10), len(ev.Targets)))
		} else {
			// 失败与回滚优先排在最前，避免字数截断（企业微信 4KB 上限）把异常原因截掉
			for _, t := range ev.Targets {
				if !t.OK && !t.Reverted && !t.Skipped {
					out = append(out, fmt.Sprintf("❌ %s：%s", t.Target, targetFailSummary(t)))
				}
			}
			for _, t := range ev.Targets {
				if t.Reverted {
					line := fmt.Sprintf("↩️ %s：已回滚到部署前的版本", t.Target)
					if t.Error != "" {
						line += "（" + cut(oneLine(t.Error), 200) + "）"
					}
					out = append(out, line)
				}
			}
			for _, t := range ev.Targets {
				if t.Skipped {
					skipNames = append(skipNames, t.Target)
				} else if t.OK {
					okNames = append(okNames, t.Target)
				}
			}
			if len(skipNames) > 0 {
				out = append(out, fmt.Sprintf("⏭️ 未部署（%d 台）：%s", len(skipNames), formatTargetList(skipNames, 10)))
			}
			if len(okNames) > 0 {
				out = append(out, fmt.Sprintf("✅ 成功（%d 台）：%s", len(okNames), formatTargetList(okNames, 10)))
			}
		}
		if ev.Release != "" {
			out = append(out, "版本："+ev.Release)
		}
		commit := func(label, c, branch string, dirty bool) string {
			l := label + "：" + c
			if branch != "" {
				l += " · " + branch
			}
			if dirty {
				l += "（有没提交的修改）"
			}
			return l
		}
		if ev.Commit != "" {
			out = append(out, commit("提交", ev.Commit, ev.Branch, ev.Dirty))
		} else {
			for _, a := range ev.Apps {
				if a.Commit != "" {
					out = append(out, commit(a.Name+" 的提交", a.Commit, a.Branch, a.Dirty))
				}
			}
		}
		who := "操作人：" + ev.Actor
		if ev.ElapsedSec > 0 {
			who += " · 总用时 " + humanSec(ev.ElapsedSec)
		}
		out = append(out, who)
		return out
	}

	var names []string
	allOK := true
	for _, a := range ev.Apps {
		names = append(names, a.Name)
		allOK = allOK && a.Result == "OK"
	}
	if allOK && len(names) > 0 {
		out = append(out, "应用："+strings.Join(names, "、"))
	} else {
		for _, a := range ev.Apps {
			l := a.Name + "：" + orRaw(resultText[a.Result], a.Result)
			if a.Msg != "" && a.Result != "OK" && a.Result != "SKIPPED" {
				l += "（" + cut(oneLine(a.Msg), 200) + "）"
			}
			out = append(out, l)
		}
	}
	if ev.Release != "" {
		v := "版本：" + ev.Release
		if ev.Action == "rollback" {
			v = "回到版本：" + ev.Release
		}
		out = append(out, v)
	}
	commit := func(label, c, branch string, dirty bool) string {
		l := label + "：" + c
		if branch != "" {
			l += " · " + branch
		}
		if dirty {
			l += "（有没提交的修改）"
		}
		return l
	}
	if ev.Commit != "" {
		out = append(out, commit("提交", ev.Commit, ev.Branch, ev.Dirty))
	} else {
		for _, a := range ev.Apps { // 各应用不是同一个提交：分开写；不在 git 仓库里的应用没有提交，不写
			if a.Commit != "" {
				out = append(out, commit(a.Name+" 的提交", a.Commit, a.Branch, a.Dirty))
			}
		}
	}
	if ev.Error != "" && !ev.OK {
		out = append(out, "原因："+cut(oneLine(ev.Error), 300))
	}
	who := "操作人：" + ev.Actor
	if ev.ElapsedSec > 0 {
		who += " · 用时 " + humanSec(ev.ElapsedSec)
	}
	out = append(out, who)
	if ev.Host != "" {
		out = append(out, "服务器："+ev.Host)
	}
	return out
}

// Markdown 标题 + 正文（企业微信、钉钉、自定义接口用）。
func (ev Event) Markdown() string {
	var b strings.Builder
	b.WriteString("### " + ev.Title() + "\n")
	for _, l := range ev.lines() {
		b.WriteString("- " + mdEscape(l) + "\n")
	}
	return b.String()
}

// Target 一个要发的地方：设置里的通知方式和它的地址、加签密钥。
type Target struct {
	Channel settings.NotifyChannel
	URL     string
	Sign    string
}

// MatchTarget 判断渠道 ch 的范围（scope）与生产筛选（productionOnly）是否匹配指定项目/目标。
func MatchTarget(ch settings.NotifyChannel, project, target string, production bool) bool {
	if ch.Off {
		return false
	}
	if ch.ProductionOnly && !production {
		return false
	}
	if len(ch.Scope) > 0 && !slices.Contains(ch.Scope, project) && !slices.Contains(ch.Scope, project+"/"+target) {
		return false
	}
	return true
}

// MatchOutcome 判断渠道 ch 的成功/失败条件（on）是否匹配 ok。
func MatchOutcome(ch settings.NotifyChannel, ok bool) bool {
	if ch.Off {
		return false
	}
	want := "failure"
	if ok {
		want = "success"
	}
	return len(ch.On) == 0 || slices.Contains(ch.On, want)
}

// Match 这条通知要不要发给 ch。
func Match(ch settings.NotifyChannel, ev Event) bool {
	if ch.Off {
		return false
	}
	if ev.Action == "test" {
		return true
	}
	if ev.Action != "alert" && ev.Action != "recovered" && !MatchOutcome(ch, ev.OK) {
		return false
	}
	if len(ev.Targets) > 0 {
		for _, t := range ev.Targets {
			if MatchTarget(ch, ev.Project, t.Target, t.Production) {
				return true
			}
		}
		return false
	}
	return MatchTarget(ch, ev.Project, ev.Target, ev.Production)
}

// EnvTargets 环境变量里的通知（CI 里用，不用设置、凭据库）：
// FERRY_NOTIFY="dingtalk:https://oapi.dingtalk.com/robot/send?access_token=…"，多个用空格分开；
// 加签密钥放 FERRY_NOTIFY_SECRET（只对第一个）。成功、失败都发。
func EnvTargets(getenv func(string) string) ([]Target, error) {
	var out []Target
	for i, f := range strings.Fields(getenv("FERRY_NOTIFY")) {
		kind, u, ok := strings.Cut(f, ":")
		validScheme := strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") ||
			(kind == "email" && (strings.HasPrefix(u, "smtp://") || strings.HasPrefix(u, "smtps://")))
		if _, known := settings.NotifyKinds[kind]; !ok || !known || !validScheme {
			return nil, fmt.Errorf("环境变量 FERRY_NOTIFY 的第 %d 项要写成 <方式>:<地址>，方式是 wecom、dingtalk、feishu、slack、telegram、email、webhook", i+1)
		}
		t := Target{Channel: settings.NotifyChannel{ID: fmt.Sprintf("env%d", i+1), Name: "FERRY_NOTIFY（" + settings.NotifyKinds[kind] + "）", Kind: kind}, URL: u}
		if i == 0 {
			t.Sign = getenv("FERRY_NOTIFY_SECRET")
		}
		out = append(out, t)
	}
	return out, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Client 发送用的 HTTP 客户端（测试时换掉）。
// 禁用自动重定向：防止 301/302 把 POST 降级为 GET 静默丢告警，也防止 307/308 把签名头与正文跨站转发。
var Client = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: noRedirect,
}

// RetryDelays 瞬时网络错误或 429/5xx 时的重试退避间隔（测试可置零加速）。
var RetryDelays = []time.Duration{250 * time.Millisecond, 750 * time.Millisecond}

// Send 发一条通知。错误信息里不带地址（地址里有令牌/密码）。
func Send(ctx context.Context, t Target, ev Event) error {
	if t.URL == "" {
		return errors.New("没有保存地址")
	}
	if t.Channel.Kind == "email" {
		return sendEmail(ctx, t, ev)
	}
	u, err := url.Parse(t.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return errors.New("地址无效（要以 https:// 开头）")
	}
	now := time.Now()
	var body any
	var extraHeaders map[string]string
	switch t.Channel.Kind {
	case "wecom":
		body = map[string]any{"msgtype": "markdown", "markdown": map[string]string{"content": cutBytes(ev.Markdown(), 4000)}}
	case "dingtalk":
		if t.Sign != "" {
			ts := strconv.FormatInt(now.UnixMilli(), 10)
			q := u.Query()
			q.Set("timestamp", ts)
			q.Set("sign", hmacB64(t.Sign, ts+"\n"+t.Sign))
			u.RawQuery = q.Encode()
		}
		body = map[string]any{"msgtype": "markdown", "markdown": map[string]string{"title": ev.Title(), "text": cutBytes(ev.Markdown(), 18000)}}
	case "feishu":
		color := "green"
		if (!ev.OK && ev.Action != "test" && ev.Action != "recovered") || ev.Action == "alert" {
			color = "red"
		}
		var md []string
		for _, l := range ev.lines() {
			md = append(md, mdEscape(l))
		}
		m := map[string]any{"msg_type": "interactive", "card": map[string]any{
			"config":   map[string]any{"wide_screen_mode": true},
			"header":   map[string]any{"title": map[string]string{"tag": "plain_text", "content": ev.Title()}, "template": color},
			"elements": []any{map[string]string{"tag": "markdown", "content": strings.Join(md, "\n")}},
		}}
		if t.Sign != "" {
			ts := strconv.FormatInt(now.Unix(), 10)
			m["timestamp"], m["sign"] = ts, hmacB64(ts+"\n"+t.Sign, "")
		}
		body = m
	case "slack":
		var sb strings.Builder
		sb.WriteString("*" + ev.Title() + "*")
		for _, l := range ev.lines() {
			sb.WriteString("\n• " + l)
		}
		body = map[string]any{"text": cutBytes(sb.String(), 12000)}
	case "telegram":
		chatID := strings.TrimSpace(u.Query().Get("chat_id"))
		if chatID == "" {
			chatID = strings.TrimSpace(t.Sign)
		}
		if chatID == "" {
			return errors.New("Telegram 通知缺少 chat_id（请在 URL 末尾加 ?chat_id=... 或填在密钥框中）")
		}
		q := u.Query()
		q.Del("chat_id")
		u.RawQuery = q.Encode()
		var sb strings.Builder
		sb.WriteString(ev.Title())
		for _, l := range ev.lines() {
			sb.WriteString("\n- " + l)
		}
		body = map[string]any{
			"chat_id":                  chatID,
			"text":                     cutBytes(sb.String(), 4000),
			"disable_web_page_preview": true,
		}
	default:
		body = struct {
			Event
			Title    string `json:"title"`
			Markdown string `json:"markdown"`
		}{ev, ev.Title(), ev.Markdown()}
	}
	b, _ := json.Marshal(body)
	if (t.Channel.Kind == "webhook" || t.Channel.Kind == "") && t.Sign != "" {
		ts := strconv.FormatInt(now.Unix(), 10)
		sig := hmacHex(t.Sign, ts+"."+string(b))
		extraHeaders = map[string]string{
			"X-Ferry-Timestamp": ts,
			"X-Ferry-Signature": "sha256=" + sig,
		}
	}

	var lastErr error
	attempts := 1 + len(RetryDelays)
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			delay := RetryDelays[attempt-1]
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return fmt.Errorf("发送取消：%v", ctx.Err())
				case <-timer.C:
				}
			}
		}
		retryable, err := sendHTTPOnce(ctx, u.String(), t.Channel.Kind, b, extraHeaders)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable || ctx.Err() != nil {
			return err
		}
	}
	return lastErr
}

func sendHTTPOnce(ctx context.Context, rawURL, kind string, payload []byte, headers map[string]string) (retryable bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(payload))
	if err != nil {
		return false, errors.New("地址无效")
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "ferry")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	cl := Client
	if cl == nil {
		cl = &http.Client{Timeout: 10 * time.Second, CheckRedirect: noRedirect}
	} else if cl.CheckRedirect == nil {
		cp := *cl
		cp.CheckRedirect = noRedirect
		cl = &cp
	}
	resp, err := cl.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // 去掉地址
		}
		return true, fmt.Errorf("发送失败：%v", err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 == 3 {
		return false, fmt.Errorf("接口返回重定向 %d（不支持自动跳转，请直接填写最终的 https:// 回调地址）", resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 {
		isTransient := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return isTransient, fmt.Errorf("接口返回 %d：%s", resp.StatusCode, cut(oneLine(string(rb)), 200))
	}
	if kind == "webhook" || kind == "slack" {
		return false, nil
	}
	if kind == "telegram" {
		var tr struct {
			OK          bool   `json:"ok"`
			Description string `json:"description"`
		}
		if json.Unmarshal(rb, &tr) == nil && !tr.OK {
			return false, fmt.Errorf("Telegram 拒绝了：%s", tr.Description)
		}
		return false, nil
	}
	// 群机器人返回 200 也可能没发出去：errcode / code 不为 0
	var r struct {
		ErrCode *int   `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		Code    *int   `json:"code"`
		Msg     string `json:"msg"`
		SCode   *int   `json:"StatusCode"`
	}
	if json.Unmarshal(rb, &r) != nil {
		return false, nil
	}
	switch {
	case r.ErrCode != nil && *r.ErrCode != 0:
		return false, fmt.Errorf("机器人拒绝了：%s（%d）%s", r.ErrMsg, *r.ErrCode, hint(kind, *r.ErrCode))
	case r.Code != nil && *r.Code != 0:
		return false, fmt.Errorf("机器人拒绝了：%s（%d）%s", r.Msg, *r.Code, hint(kind, *r.Code))
	case r.SCode != nil && *r.SCode != 0:
		return false, fmt.Errorf("机器人拒绝了（%d）", *r.SCode)
	}
	return false, nil
}

// sendEmail 通过标准库 net/smtp 发送邮件通知。
// 地址格式：smtp://[user[:pass]@]host[:port]/from?to=a@b.com,c@d.com 或 smtps://...（密码也可写在加签密钥字段中）。
func sendEmail(ctx context.Context, t Target, ev Event) error {
	u, err := url.Parse(strings.TrimSpace(t.URL))
	if err != nil || (u.Scheme != "smtp" && u.Scheme != "smtps") || u.Hostname() == "" {
		return errors.New("邮件地址格式无效，应为 smtp://user:pass@smtp.example.com:587/from@example.com?to=ops@example.com")
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "smtps" {
			port = "465"
		} else {
			port = "587"
		}
	}
	from := strings.TrimPrefix(strings.TrimSpace(u.Path), "/")
	if from == "" && u.User != nil {
		from = u.User.Username()
	}
	if from == "" || strings.ContainsAny(from, "\r\n") {
		return errors.New("邮件通知缺少合法发件人地址")
	}
	var to []string
	for _, addr := range strings.Split(u.Query().Get("to"), ",") {
		addr = strings.TrimSpace(addr)
		if addr != "" {
			if strings.ContainsAny(addr, "\r\n") {
				return errors.New("收件人邮箱包含非法换行符")
			}
			to = append(to, addr)
		}
	}
	if len(to) == 0 {
		return errors.New("邮件通知缺少收件人（请在地址中指定 ?to=ops@example.com）")
	}
	var user, pass string
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}
	if pass == "" && t.Sign != "" {
		pass = t.Sign
	}

	subject := strings.NewReplacer("\r", " ", "\n", " ").Replace(ev.Title())
	var body strings.Builder
	body.WriteString("From: " + from + "\r\n")
	body.WriteString("To: " + strings.Join(to, ", ") + "\r\n")
	body.WriteString("Subject: =?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(subject)) + "?=\r\n")
	body.WriteString("MIME-Version: 1.0\r\n")
	body.WriteString("Content-Type: text/plain; charset=UTF-8\r\n\r\n")
	body.WriteString(ev.Title() + "\r\n\r\n")
	for _, l := range ev.lines() {
		body.WriteString("- " + l + "\r\n")
	}

	addr := net.JoinHostPort(host, port)
	d := &net.Dialer{Timeout: 10 * time.Second}
	var nc net.Conn
	if u.Scheme == "smtps" {
		raw, derr := d.DialContext(ctx, "tcp", addr)
		if derr != nil {
			return fmt.Errorf("连接 SMTP 服务器失败：%v", derr)
		}
		tlsConn := tls.Client(raw, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if herr := tlsConn.HandshakeContext(ctx); herr != nil {
			_ = raw.Close()
			return fmt.Errorf("SMTP TLS 握手失败：%v", herr)
		}
		nc = tlsConn
	} else {
		raw, derr := d.DialContext(ctx, "tcp", addr)
		if derr != nil {
			return fmt.Errorf("连接 SMTP 服务器失败：%v", derr)
		}
		nc = raw
	}
	stop := context.AfterFunc(ctx, func() { _ = nc.Close() })
	defer stop()

	cl, err := smtp.NewClient(nc, host)
	if err != nil {
		_ = nc.Close()
		return fmt.Errorf("SMTP 初始化失败：%v", err)
	}
	defer cl.Close()

	if u.Scheme == "smtp" {
		if ok, _ := cl.Extension("STARTTLS"); ok {
			if err := cl.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
				return fmt.Errorf("SMTP STARTTLS 失败：%v", err)
			}
		}
	}
	if user != "" {
		if ok, _ := cl.Extension("AUTH"); ok {
			if err := cl.Auth(smtp.PlainAuth("", user, pass, host)); err != nil {
				return fmt.Errorf("SMTP 认证失败：%v", err)
			}
		}
	}
	if err := cl.Mail(from); err != nil {
		return fmt.Errorf("SMTP 发件人被拒：%v", err)
	}
	for _, rcpt := range to {
		if err := cl.Rcpt(rcpt); err != nil {
			return fmt.Errorf("SMTP 收件人被拒：%v", err)
		}
	}
	w, err := cl.Data()
	if err != nil {
		return fmt.Errorf("SMTP 写入正文失败：%v", err)
	}
	if _, err := io.WriteString(w, body.String()); err != nil {
		_ = w.Close()
		return fmt.Errorf("SMTP 写入正文失败：%v", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("SMTP 提交失败：%v", err)
	}
	_ = cl.Quit()
	return nil
}

func hmacHex(key, msg string) string {
	h := hmac.New(sha256.New, []byte(key))
	h.Write([]byte(msg))
	return hex.EncodeToString(h.Sum(nil))
}

// hint 常见错误码的说明。
func hint(kind string, code int) string {
	switch {
	case kind == "dingtalk" && code == 310000:
		return "：钉钉机器人的安全设置没通过——设了「自定义关键词」的，关键词加上「部署」或「Ferry」；设了「加签」的，把加签密钥填上"
	case kind == "feishu" && (code == 19021 || code == 19022):
		return "：飞书机器人设了签名校验，把密钥填上，并确认这台电脑的时间准确"
	case kind == "feishu" && code == 19024:
		return "：飞书机器人设了「自定义关键词」，关键词加上「部署」或「Ferry」"
	case kind == "wecom" && code == 93000:
		return "：企业微信机器人的地址无效或已删除"
	}
	return ""
}

func hmacB64(key, msg string) string {
	h := hmac.New(sha256.New, []byte(key))
	h.Write([]byte(msg))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func humanSec(s int) string {
	if s < 60 {
		return fmt.Sprintf("%d 秒", s)
	}
	return fmt.Sprintf("%d 分 %d 秒", s/60, s%60)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// cutBytes 按字节截断（企业微信的 markdown 最多 4096 字节），不截断半个字符。
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xc0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}

// mdEscape 去掉会被当成 markdown 格式的字符（应用名、错误信息里的 * _ ` 等）。
func mdEscape(s string) string {
	return strings.NewReplacer("*", "＊", "`", "'", "<", "‹", ">", "›", "[", "［", "]", "］").Replace(s)
}

func orRaw(s, raw string) string {
	if s == "" {
		return raw
	}
	return s
}
