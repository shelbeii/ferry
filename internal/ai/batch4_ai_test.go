package ai

import (
	"strings"
	"testing"
)

func TestBatch4RedactNulBypassAndDangerShell(t *testing.T) {
	// P1-28: 含 NUL 字节的密码不得短路 Redact
	in := "password=supersecret\x00tail\nAuthorization: Bearer tok\x00123456\nhttps://u:pw\x00xyz@example.com"
	out := Redact(in)
	for _, leak := range []string{"supersecret", "tok\x00123456", "pw\x00xyz"} {
		if strings.Contains(out, leak) {
			t.Fatalf("含 NUL 字节绕过了 Redact：%q -> %q", leak, out)
		}
	}
	// 合法 {{secret:db_pw}} 代号仍应完整保留
	kept := Redact("password={{secret:db_pw}} other_secret=realvalue123")
	if !strings.Contains(kept, "{{secret:db_pw}}") || strings.Contains(kept, "realvalue123") {
		t.Fatalf("合法占位符保留或真实密码遮盖异常：%q", kept)
	}

	// P2-38: sh -c -- 与带版本号解释器必须识别危险命令
	for _, cmd := range []string{
		`sh -c -- "rm -rf /tmp/x"`,
		`bash -lc -- "systemctl stop nginx"`,
		`php8.2 -r "unlink('/etc/hosts')"`,
		`nodejs -e "require('fs').rmSync('/tmp/a')"`,
		`perl5.38 -e "unlink '/tmp/a'"`,
	} {
		if Danger(cmd) == "" {
			t.Errorf("Danger 应识别高危命令：%s", cmd)
		}
	}
}
