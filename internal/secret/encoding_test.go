package secret

import (
	"strings"
	"testing"
)

func TestKeyringValueEncoding(t *testing.T) {
	plain := "e2e-target-only!@#$"
	if got := encodeKeyringValueForOS("linux", plain); got != plain {
		t.Fatalf("普通 ASCII 密码不应改变存储格式：%q -> %q", plain, got)
	}
	if got := decodeKeyringValueForOS("linux", plain); got != plain {
		t.Fatalf("读取旧版未编码值应原样返回：%q", got)
	}

	cases := []string{
		"  ferry-e2e-q'\"$X\\ space `中文  ",
		"leading-space ",
		" trailing-space",
		`back\slash`,
		"中文密码",
		"ferry-b64v1:already-prefixed",
	}
	for _, tc := range cases {
		enc := encodeKeyringValueForOS("linux", tc)
		if !strings.HasPrefix(enc, encodedSecretPrefix) {
			t.Fatalf("Linux 下含特殊字符的值 %q 应编码保存，实际 %q", tc, enc)
		}
		if strings.ContainsAny(enc, " \t\r\n\\") {
			t.Fatalf("编码结果不应含空白或反斜杠：%q", enc)
		}
		if dec := decodeKeyringValueForOS("linux", enc); dec != tc {
			t.Fatalf("Linux 解码回环不一致：want=%q got=%q", tc, dec)
		}
		if got := encodeKeyringValueForOS("windows", tc); got != tc {
			t.Fatalf("非 Linux 平台编码应保持原值：%q -> %q", tc, got)
		}
		if got := decodeKeyringValueForOS("windows", tc); got != tc {
			t.Fatalf("非 Linux 平台解码应保持原值：%q -> %q", tc, got)
		}
	}
}
