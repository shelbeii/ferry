package logmask

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestMaskFieldsAndValues(t *testing.T) {
	const value = "fake-value-09?+"
	m := New("tool --token 'sample-cli' --api-key=sample-key -H 'Authorization: Bearer sample-auth'", []string{"TEST_PASSWORD=" + value}, map[string]string{"signing_key": "dummy-signature"})
	for _, line := range []string{
		"sample-cli sample-key sample-auth dummy-signature", value, "fake-value-09%3F%2B",
		base64.StdEncoding.EncodeToString([]byte(value)),
		"Authorization: Bearer fake-header", "https://user:fake-url@invalid.example/",
		`{"access_token":"fake-body", "password": "fake-password"}`, "token='fake with spaces' --secret fake-secret",
	} {
		out := m.Text(line)
		if !strings.Contains(out, hidden) || strings.Contains(out, "sample-") || strings.Contains(out, "fake") || strings.Contains(out, "dummy-") {
			t.Errorf("未正确遮盖：%s", out)
		}
	}
	filter := m.Lines()
	for _, s := range []string{"-----BEGIN PRIVATE KEY-----", "dummy-content", "-----END PRIVATE KEY-----"} {
		if filter(s) != hidden {
			t.Fatal("private block")
		}
	}
	if filter("compile failed at line 22") != "compile failed at line 22" {
		t.Fatal("missing diagnostics")
	}
	cause := errors.New("退出码 17，sample-auth")
	err := m.Error(cause)
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "17") || strings.Contains(err.Error(), "sample-auth") {
		t.Fatal(err)
	}
}

func TestB165PasswordOnlyURIAndMultiplePEMPrivateKeys(t *testing.T) {
	// 1. 纯密码 URI（空用户名）在正文与命令行中均必须脱敏
	mURI := New("redis-cli -u redis://:cmdOnlySecret@127.0.0.1:6379/0 ping", nil, nil)
	for _, tc := range []struct {
		in, want string
	}{
		{"connecting redis://:prod_pass@10.0.0.5:6379/0 ok", "connecting redis://:******@10.0.0.5:6379/0 ok"},
		{"rediss://:tlsSecret!@cache.internal:6380", "rediss://:******@cache.internal:6380"},
		{"http://:proxyOnlyPass@proxy.corp:8080", "http://:******@proxy.corp:8080"},
		{"echo cmdOnlySecret", "echo ******"},
		{"plain http://127.0.0.1:8080/health ok", "plain http://127.0.0.1:8080/health ok"},
		{"http://127.0.0.1:8080/path user@example.com", "http://127.0.0.1:8080/path user@example.com"},
	} {
		if got := mURI.Text(tc.in); got != tc.want {
			t.Errorf("Text(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// 2. 环境中已有 PEM 私钥时，其通用 BEGIN/END 头尾行不得破坏对另一把 PEM 私钥的脱敏
	key1 := "-----BEGIN RSA PRIVATE KEY-----\nKEY1_SECRET_LINE_AAAA1111\nKEY1_SECRET_LINE_BBBB2222\n-----END RSA PRIVATE KEY-----"
	key2 := "-----BEGIN RSA PRIVATE KEY-----\nKEY2_OTHER_SECRET_CCCC3333\nKEY2_OTHER_SECRET_DDDD4444\n-----END RSA PRIVATE KEY-----"
	mKey := New("deploy", []string{"SSH_PRIVATE_KEY=" + key1}, nil)

	outText := mKey.Text("error loading key:\n" + key2 + "\ndone")
	if strings.Contains(outText, "KEY2_OTHER_SECRET") || strings.Contains(outText, "BEGIN RSA PRIVATE KEY") {
		t.Fatalf("另一把 PEM 私钥正文泄露：%q", outText)
	}
	if !strings.Contains(outText, "error loading key:\n"+hidden+"\ndone") {
		t.Fatalf("PEM 私钥替换结果异常：%q", outText)
	}

	outErr := mKey.Error(errors.New("failed with:\n" + key2))
	if strings.Contains(outErr.Error(), "KEY2_OTHER_SECRET") {
		t.Fatalf("Mask.Error 泄露另一把 PEM 私钥正文：%q", outErr.Error())
	}

	// 已知私钥脱离头尾单独泄露某一行正文时，仍应通过 m.known 脱敏
	if bodyOut := mKey.Text("leak KEY1_SECRET_LINE_AAAA1111 here"); bodyOut != "leak "+hidden+" here" {
		t.Fatalf("已知私钥正文单行泄露未脱敏：%q", bodyOut)
	}
}
