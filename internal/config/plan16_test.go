package config

import (
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
)

func TestPlan16BackupEnginesAndAntiRansomwareConfig(t *testing.T) {
	id1, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	id2, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	cfg := `
version: 1
project: shop
targets:
  prod:
    host: 10.0.0.1
    runAs: svc
apps:
  - name: api
    type: binary
    artifact: {path: api}
backups:
  - name: db-prod
    mysql: { database: shop }
    envFile: /etc/ferry/s3.env
    upload:
      s3: { endpoint: https://oss-cn-hangzhou.aliyuncs.com, bucket: company-bak }
      publicKey: ` + id1.Recipient().String() + `
      recipients:
        - ` + id1.Recipient().String() + `
        - ` + id2.Recipient().String() + `
      appendOnly: true
  - name: cache
    redis: { host: 127.0.0.1, port: 6379, user: backup, dataDir: /var/lib/redis }
    envFile: /etc/ferry/redis.env
  - name: docs
    mongodb: { database: app, authSource: admin, user: mongobak }
    envFile: /etc/ferry/mongo.env
  - name: localdb
    sqlite: { path: /opt/gitea/data/gitea.db }
`
	f, err := LoadContent([]byte(cfg), filepath.Join(t.TempDir(), "ferry.yaml"))
	if err != nil {
		t.Fatalf("合法 Plan 16 备份配置应通过：%v", err)
	}
	if len(f.Backups) != 4 {
		t.Fatalf("预期 4 项备份，实际 %d", len(f.Backups))
	}
	u := f.Backups[0].Upload
	if !u.IsAsymmetric() || !u.EncryptOn() || !u.AppendOnly {
		t.Fatalf("upload 非对称配置异常：%+v", u)
	}
	if rcps := u.AllRecipients(); len(rcps) != 2 {
		t.Fatalf("AllRecipients 应去重保留 2 个公钥：%v", rcps)
	}
	if f.Backups[1].Kind() != "redis" || f.Backups[2].Kind() != "mongodb" || f.Backups[3].Kind() != "sqlite" {
		t.Fatalf("Kind 不符：%s %s %s", f.Backups[1].Kind(), f.Backups[2].Kind(), f.Backups[3].Kind())
	}
}

func TestPlan16BackupValidationErrors(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	run := func(backupsYAML string) error {
		y := "version: 1\nproject: shop\ntargets:\n  prod:\n    host: 10.0.0.1\n    runAs: svc\napps:\n  - name: api\n    type: binary\n    artifact: {path: api}\nbackups:\n" + backupsYAML
		_, err := LoadContent([]byte(y), filepath.Join(t.TempDir(), "ferry.yaml"))
		return err
	}
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "multiple engines",
			yaml: "  - name: bad\n    redis: { port: 6379 }\n    sqlite: { path: /data/a.db }\n",
			want: "要写一个，且只写一个",
		},
		{
			name: "invalid age publicKey",
			yaml: "  - name: bad\n    sqlite: { path: /data/a.db }\n    envFile: /etc/s3.env\n    upload:\n      s3: { endpoint: https://s3.example.com, bucket: bkt }\n      publicKey: not-an-age-key\n",
			want: "公钥",
		},
		{
			name: "publicKey with encrypt false",
			yaml: "  - name: bad\n    sqlite: { path: /data/a.db }\n    envFile: /etc/s3.env\n    upload:\n      s3: { endpoint: https://s3.example.com, bucket: bkt }\n      publicKey: " + id.Recipient().String() + "\n      encrypt: false\n",
			want: "不能设置 encrypt: false",
		},
		{
			name: "relative sqlite path",
			yaml: "  - name: bad\n    sqlite: { path: data/a.db }\n",
			want: "sqlite.path 要写服务器上的绝对路径",
		},
		{
			name: "restore on redis",
			yaml: "  - name: bad\n    redis: { port: 6379 }\n    restore: echo hi\n",
			want: "restore 只在 command 时用",
		},
	}
	for _, tc := range cases {
		err := run(tc.yaml)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("[%s] 期望错误包含 %q，实际：%v", tc.name, tc.want, err)
		}
	}
}
