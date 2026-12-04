package notify

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/settings"
)

func TestPlan14ChannelsAndRetryAndHMAC(t *testing.T) {
	oldClient, oldDelays := Client, RetryDelays
	RetryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { Client, RetryDelays = oldClient, oldDelays })

	ev := Event{
		Action:  "alert",
		Project: "shop",
		Target:  "prod",
		Host:    "10.0.0.1",
		Time:    time.Now(),
		Lines:   []string{"磁盘 /data 用了 95%"},
	}

	// 1. Webhook HMAC-SHA256 签名 + 503 重试成功
	var attempts atomic.Int32
	var gotSig, gotTS string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		b, _ := io.ReadAll(r.Body)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		gotSig = r.Header.Get("X-Ferry-Signature")
		gotTS = r.Header.Get("X-Ferry-Timestamp")
		gotBody = b
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	Client = srv.Client()

	err := Send(context.Background(), Target{
		Channel: settings.NotifyChannel{Name: "hook", Kind: "webhook"},
		URL:     srv.URL,
		Sign:    "my-webhook-secret",
	}, ev)
	if err != nil {
		t.Fatalf("webhook 503 重试后应成功: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("预期重试 1 次共 2 次请求，实际 %d", attempts.Load())
	}
	wantSig := "sha256=" + hmacHex("my-webhook-secret", gotTS+"."+string(gotBody))
	if gotTS == "" || gotSig != wantSig {
		t.Fatalf("HMAC 签名不匹配: got=%q want=%q ts=%q", gotSig, wantSig, gotTS)
	}

	// 2. Slack
	var slackPayload map[string]any
	slackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&slackPayload)
		_, _ = io.WriteString(w, "ok")
	}))
	defer slackSrv.Close()
	if err := Send(context.Background(), Target{
		Channel: settings.NotifyChannel{Name: "slack", Kind: "slack"},
		URL:     slackSrv.URL,
	}, ev); err != nil {
		t.Fatalf("slack 发送失败: %v", err)
	}
	if txt, _ := slackPayload["text"].(string); !strings.Contains(txt, "shop") || !strings.Contains(txt, "磁盘 /data") {
		t.Fatalf("slack 内容不符: %+v", slackPayload)
	}

	// 3. Telegram
	var tgPayload map[string]any
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&tgPayload)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer tgSrv.Close()
	if err := Send(context.Background(), Target{
		Channel: settings.NotifyChannel{Name: "tg", Kind: "telegram"},
		URL:     tgSrv.URL + "/sendMessage?chat_id=-100999",
	}, ev); err != nil {
		t.Fatalf("telegram 发送失败: %v", err)
	}
	if tgPayload["chat_id"] != "-100999" {
		t.Fatalf("telegram chat_id 错误: %+v", tgPayload)
	}

	// 4. Mock SMTP Email
	smtpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer smtpLn.Close()
	var smtpGot strings.Builder
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := smtpLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.WriteString(c, "220 mock-smtp ready\r\n")
		br := bufio.NewReader(c)
		inData := false
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if inData {
				if line == ".\r\n" {
					inData = false
					_, _ = io.WriteString(c, "250 OK\r\n")
				} else {
					smtpGot.WriteString(line)
				}
				continue
			}
			up := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(up, "EHLO") || strings.HasPrefix(up, "HELO"):
				_, _ = io.WriteString(c, "250-mock\r\n250 OK\r\n")
			case strings.HasPrefix(up, "MAIL FROM:") || strings.HasPrefix(up, "RCPT TO:"):
				_, _ = io.WriteString(c, "250 OK\r\n")
			case up == "DATA":
				inData = true
				_, _ = io.WriteString(c, "354 End data with <CR><LF>.<CR><LF>\r\n")
			case up == "QUIT":
				_, _ = io.WriteString(c, "221 Bye\r\n")
				return
			default:
				_, _ = io.WriteString(c, "250 OK\r\n")
			}
		}
	}()

	err = Send(context.Background(), Target{
		Channel: settings.NotifyChannel{Name: "ops-mail", Kind: "email"},
		URL:     "smtp://" + smtpLn.Addr().String() + "/ferry@example.com?to=ops@example.com",
	}, ev)
	if err != nil {
		t.Fatalf("SMTP 发送失败: %v", err)
	}
	<-done
	if !strings.Contains(smtpGot.String(), "磁盘 /data") {
		t.Fatalf("SMTP 邮件正文缺失告警内容: %s", smtpGot.String())
	}
}
