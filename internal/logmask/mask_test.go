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
