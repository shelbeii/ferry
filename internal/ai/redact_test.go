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

func TestR06RedactMongoExtendedJSONSensitiveKeys(t *testing.T) {
	// MongoDB Extended JSON 字符串单元格中的敏感键（含下划线、连字符与驼峰变体）
	doc := `{"_id":{"$oid":"507f1f77bcf86cd799439011"},` +
		`"passphrase":"my-key-passphrase-1",` +
		`"signing_key":"sig-key-secret-2",` +
		`"signingKey":"sig-camel-secret-3",` +
		`"master_key":"master-key-secret-4",` +
		`"master-key":"master-kebab-secret-5",` +
		`"client_key":"client-key-secret-6",` +
		`"encryption_key":"enc-key-secret-7",` +
		`"secret_key":"sec-key-secret-8",` +
		`"access_key":"acc-key-secret-9",` +
		`"private_key":"priv-key-secret-10",` +
		`"api_secret":"api-sec-secret-11",` +
		`"client_secret":"cli-sec-secret-12",` +
		`"primary_key":"keep-primary-id",` +
		`"public_key":"keep-public-id",` +
		`"name":"alice",` +
		`"note":"master plan for signing docs"}`

	out := Redact(doc)
	for _, leaked := range []string{
		"my-key-passphrase-1",
		"sig-key-secret-2",
		"sig-camel-secret-3",
		"master-key-secret-4",
		"master-kebab-secret-5",
		"client-key-secret-6",
		"enc-key-secret-7",
		"sec-key-secret-8",
		"acc-key-secret-9",
		"priv-key-secret-10",
		"api-sec-secret-11",
		"cli-sec-secret-12",
	} {
		if strings.Contains(out, leaked) {
			t.Errorf("R06 MongoDB Extended JSON 敏感值未脱敏 %q：\n%s", leaked, out)
		}
	}
	// 确认普通文本与非敏感键名零误伤
	for _, kept := range []string{
		`"primary_key":"keep-primary-id"`,
		`"public_key":"keep-public-id"`,
		`"name":"alice"`,
		`"note":"master plan for signing docs"`,
		`"passphrase":"******"`,
		`"signing_key":"******"`,
		`"master_key":"******"`,
		`"client_key":"******"`,
		`"encryption_key":"******"`,
	} {
		if !strings.Contains(out, kept) {
			t.Errorf("R06 输出应保留 %q：\n%s", kept, out)
		}
	}
	// 同时验证配置文件行级 passphrase 与 Authorization: Bearer 未受干扰
	cfg := "passphrase super-line-pass\nAuthorization: Bearer my-bearer-tok\n"
	cfgOut := Redact(cfg)
	if strings.Contains(cfgOut, "super-line-pass") || strings.Contains(cfgOut, "my-bearer-tok") {
		t.Fatalf("R06 行级 passphrase 或 Bearer 脱敏失效：%q", cfgOut)
	}
	if !strings.Contains(cfgOut, "Authorization: Bearer ******") {
		t.Fatalf("R06 Authorization: Bearer 格式不应被 reKV 破坏：%q", cfgOut)
	}
}
