package settings

import (
	"testing"

	"github.com/captain/ferry/internal/secret"
)

func TestBatch3EmailNotifySMTPAllowed(t *testing.T) {
	settingsTransactionHome(t)
	s := Defaults()
	s.Notify.Channels = []NotifyChannel{
		{ID: "mail1", Name: "运维邮件", Kind: "email"},
		{ID: "hook1", Name: "群机器人", Kind: "webhook"},
	}
	_, err := SaveWithSecrets(s, []SecretChange{
		{Kind: "notify-url", ID: "mail1", Value: "smtps://ops:secret@smtp.example.com:465?to=a@example.com"},
		{Kind: "notify-url", ID: "hook1", Value: "https://hooks.example.com/abc"},
	})
	if err != nil {
		t.Fatalf("合法 smtps:// 邮件渠道应保存成功：%v", err)
	}
	got, ok, err := secret.Get(secret.NotifyURLAccount("mail1"))
	if err != nil || !ok || got != "smtps://ops:secret@smtp.example.com:465?to=a@example.com" {
		t.Fatalf("邮件凭据未正确保存：ok=%v err=%v", ok, err)
	}
	// 非 email 渠道不得接受 smtp://
	if _, err := SaveWithSecrets(s, []SecretChange{
		{Kind: "notify-url", ID: "hook1", Value: "smtp://bad.example.com"},
	}); err == nil {
		t.Fatal("非 email 渠道应拒绝 smtp://")
	}
	// email 渠道不得接受 https://
	if _, err := SaveWithSecrets(s, []SecretChange{
		{Kind: "notify-url", ID: "mail1", Value: "https://bad.example.com"},
	}); err == nil {
		t.Fatal("email 渠道应拒绝 https://")
	}
}
