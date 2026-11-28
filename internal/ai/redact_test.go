package ai

import (
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	in := strings.Join([]string{
		"spring.datasource.password=S3cretPass",
		`"apiKey": "abcd1234efgh"`,
		"requirepass myRedisPass",
		"jdbc:mysql://app:dbpass123@10.0.0.5:3306/app",
		"Authorization: Bearer abc.def.ghi",
		"mysql -uroot -pRootPass123 -e 'show databases'",
		"redis-cli -a redispass ping",
		"--password=xyz789",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEow\nAAAA\n-----END RSA PRIVATE KEY-----",
		"PasswordAuthentication no",
		"password=$DB_PASSWORD",
	}, "\n")
	out := Redact(in)
	for _, leaked := range []string{"S3cretPass", "abcd1234efgh", "myRedisPass", "dbpass123", "abc.def.ghi", "RootPass123", "redispass", "xyz789", "MIIEow"} {
		if strings.Contains(out, leaked) {
			t.Errorf("没遮住 %q：\n%s", leaked, out)
		}
	}
	for _, kept := range []string{"spring.datasource.password=", "PasswordAuthentication no", "$DB_PASSWORD", "mysql -uroot -p", "@10.0.0.5:3306/app"} {
		if !strings.Contains(out, kept) {
			t.Errorf("应保留 %q：\n%s", kept, out)
		}
	}
	if Redact("Filesystem  Size  Used\n/dev/sda1  50G  45G") != "Filesystem  Size  Used\n/dev/sda1  50G  45G" {
		t.Error("普通输出不应改动")
	}
}

func TestRedactQuotedValues(t *testing.T) {
	in := "password=\"sample with spaces\"\napiKey: 'sample with quote \\' inside'\npassword={{secret:demo}}"
	want := "password=\"******\"\napiKey: '******'\npassword={{secret:demo}}"
	if got := Redact(in); got != want {
		t.Fatalf("Redact = %q, want %q", got, want)
	}
}

// 用通配符、{a,b} 写敏感文件也不能自动读
func TestSensitivePatterns(t *testing.T) {
	if ReadOnly("cat /root/.ss?/id_*") == nil || ReadOnly("cat ~/.ssh/{id_rsa,x}") == nil {
		t.Error("应拒绝")
	}
	if err := ReadOnly("ls /var/log/*.log"); err != nil {
		t.Errorf("普通通配符应放行：%v", err)
	}
}

func TestRedactKeepsSecretTokens(t *testing.T) {
	in := "代号 {{secret:db_pw}}，命令里用 \"$FERRY_SECRET_DB_PW\"；password=hunter2 {{secret:x}}"
	got := Redact(in)
	if !strings.Contains(got, "{{secret:db_pw}}") || !strings.Contains(got, "{{secret:x}}") || strings.Contains(got, "hunter2") {
		t.Fatalf("Redact = %q", got)
	}
}

func TestRedactHardening(t *testing.T) {
	in := strings.Join([]string{
		`mysql -uroot -p'S3cr3t!' -e 'show databases'`,
		`mysql -uroot -p"My Pass 123"`,
		`redis-cli --pass myredispass ping`,
		`mysql://root:{{secret:db_pw}}@127.0.0.1:3306/shop`,
		`mysql -uroot -p'{{secret:db_pw}}'`,
		"token=" + "ghp_" + "1234567890abcdefghijklmnopqrstuvwxyzABCD",
		"key=" + "AIza" + "SyDummyGoogleApiKey12345678901234567890",
		"aws=" + "ASIA" + "IOSFODNN7EXAMPLE",
		"slack=" + "xoxb" + "-1234567890-123456789012-abcdefghijklmnop",
		"-----BEGIN PGP PRIVATE KEY BLOCK-----\nsecretpgpdata\n-----END PGP PRIVATE KEY BLOCK-----",
	}, "\n")
	out := Redact(in)
	for _, leaked := range []string{
		"S3cr3t!", "My Pass 123", "myredispass",
		"1234567890abcdefghijklmnopqrstuvwxyzABCD",
		"SyDummyGoogleApiKey12345678901234567890",
		"IOSFODNN7EXAMPLE",
		"1234567890-123456789012-abcdefghijklmnop",
		"secretpgpdata",
	} {
		if strings.Contains(out, leaked) {
			t.Errorf("未脱敏 %q：\n%s", leaked, out)
		}
	}
	if !strings.Contains(out, "mysql://root:{{secret:db_pw}}@127.0.0.1:3306/shop") {
		t.Errorf("URL 中的 secret 代号被误伤：\n%s", out)
	}
	if !strings.Contains(out, `mysql -uroot -p'{{secret:db_pw}}'`) {
		t.Errorf("命令行引号中的 secret 代号被误伤：\n%s", out)
	}
}
