package dbx

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func TestR15_AuditSummaryRedisAndMongoAndError(t *testing.T) {
	t.Run("SanitizeAuditDBError", func(t *testing.T) {
		if got := SanitizeAuditDBError(Redis).Error(); !strings.Contains(got, "Redis") {
			t.Fatalf("SanitizeAuditDBError(Redis) = %q", got)
		}
		if got := SanitizeAuditDBError(MongoDB).Error(); !strings.Contains(got, "MongoDB") {
			t.Fatalf("SanitizeAuditDBError(MongoDB) = %q", got)
		}
		if got := SanitizeAuditDBError(Postgres).Error(); !strings.Contains(got, "SQL") {
			t.Fatalf("SanitizeAuditDBError(Postgres) = %q", got)
		}
		if got := SanitizeAuditDBError(MySQL).Error(); !strings.Contains(got, "SQL") {
			t.Fatalf("SanitizeAuditDBError(MySQL) = %q", got)
		}
	})

	t.Run("RedisCommandAuditSummary", func(t *testing.T) {
		// SET：保留键名与参数个数及 sha256，绝不泄露值
		setSum := RedisCommandAuditSummary(`SET session:tok1 "SuperSecretTokenValue999" EX 3600`)
		if !strings.HasPrefix(setSum, "SET key=session:tok1 args=4 sha256=") {
			t.Fatalf("unexpected SET summary: %q", setSum)
		}
		if strings.Contains(setSum, "SuperSecretTokenValue999") {
			t.Fatalf("SET summary leaked secret value: %q", setSum)
		}

		// CONFIG SET requirepass：属于 secret+container 命令，绝不落参数也不输出 sha256
		cfgSum := RedisCommandAuditSummary(`CONFIG SET requirepass "TopSecretRedisPass!"`)
		if cfgSum != "CONFIG SET args=2" {
			t.Fatalf("CONFIG SET summary = %q, want %q", cfgSum, "CONFIG SET args=2")
		}
		if strings.Contains(cfgSum, "TopSecretRedisPass") || strings.Contains(cfgSum, "sha256=") {
			t.Fatalf("CONFIG SET leaked password or hash: %q", cfgSum)
		}

		// ACL SETUSER：绝不落口令/规则也不输出 sha256
		aclSum := RedisCommandAuditSummary(`ACL SETUSER alice on >UltraSecretACLPass ~* +@all`)
		if aclSum != "ACL SETUSER args=5" {
			t.Fatalf("ACL SETUSER summary = %q, want %q", aclSum, "ACL SETUSER args=5")
		}
		if strings.Contains(aclSum, "UltraSecretACLPass") || strings.Contains(aclSum, "alice") || strings.Contains(aclSum, "sha256=") {
			t.Fatalf("ACL SETUSER leaked secret or hash: %q", aclSum)
		}

		// AUTH / HELLO：不落参数、不输出 sha256
		if got := RedisCommandAuditSummary(`AUTH default MySecretAuthPass`); got != "AUTH args=2" {
			t.Fatalf("AUTH summary = %q, want %q", got, "AUTH args=2")
		}
		if got := RedisCommandAuditSummary(`HELLO 3 AUTH default MySecretAuthPass`); got != "HELLO args=4" {
			t.Fatalf("HELLO summary = %q, want %q", got, "HELLO args=4")
		}

		// 双键命令 RENAME
		renSum := RedisCommandAuditSummary(`RENAME old:key new:key`)
		if !strings.HasPrefix(renSum, "RENAME key=old:key to=new:key args=2 sha256=") {
			t.Fatalf("RENAME summary = %q", renSum)
		}

		// DEL 单键 vs 多键
		if got := RedisCommandAuditSummary(`DEL user:1`); !strings.HasPrefix(got, "DEL key=user:1 sha256=") {
			t.Fatalf("DEL single summary = %q", got)
		}
		if got := RedisCommandAuditSummary(`DEL user:1 user:2 user:3`); !strings.HasPrefix(got, "DEL keys=3 sha256=") {
			t.Fatalf("DEL multi summary = %q", got)
		}

		// MSET：只记录键数与参数数，绝不泄露值
		msetSum := RedisCommandAuditSummary(`MSET k1 secretVal1 k2 secretVal2`)
		if !strings.HasPrefix(msetSum, "MSET keys=2 args=4 sha256=") || strings.Contains(msetSum, "secretVal1") {
			t.Fatalf("MSET summary = %q", msetSum)
		}

		// 非法或解析失败行
		if got := RedisCommandAuditSummary(`SET "unterminated`); got != "REDIS" {
			t.Fatalf("unterminated line summary = %q, want REDIS", got)
		}
	})

	t.Run("RedisBatchAuditSummary", func(t *testing.T) {
		lines := []string{
			`SET api:key "SecretVal1"`,
			`CONFIG SET requirepass "SecretPass2"`,
			`ACL SETUSER bob on >SecretACL3 +get`,
		}
		got := RedisBatchAuditSummary(lines)
		if !strings.HasPrefix(got, "请求 3 条\n#1 SET key=api:key args=2 sha256=") {
			t.Fatalf("unexpected batch summary:\n%s", got)
		}
		if !strings.Contains(got, "\n#2 CONFIG SET args=2") || !strings.Contains(got, "\n#3 ACL SETUSER args=4") {
			t.Fatalf("missing expected lines:\n%s", got)
		}
		for _, secret := range []string{"SecretVal1", "SecretPass2", "SecretACL3", "bob"} {
			if strings.Contains(got, secret) {
				t.Fatalf("batch summary leaked %q:\n%s", secret, got)
			}
		}

		// 超过 proto.AuditMaxDetail 时自动截断，防止单条审计过长
		many := make([]string, 300)
		for i := range many {
			many[i] = `SET very:long:key:name:0123456789abcdef "val"`
		}
		capped := RedisBatchAuditSummary(many)
		if len(capped) > proto.AuditMaxDetail+256 {
			t.Fatalf("RedisBatchAuditSummary exceeded detail cap: %d", len(capped))
		}
	})

	t.Run("RedisEditAuditSummary", func(t *testing.T) {
		orig := RStr{T: "old_secret_field"}
		hset := RedisEditAuditSummary(RedisEdit{
			Op:    "hset",
			Key:   RStr{T: "cfg:app"},
			Field: RStr{T: "password"},
			Value: "PlainHashSecret",
			Orig:  &orig,
		})
		if hset != "redis hset key=cfg:app fields=1 rename=true" {
			t.Fatalf("hset summary = %q", hset)
		}
		for _, leak := range []string{"PlainHashSecret", "old_secret_field", "password"} {
			if strings.Contains(hset, leak) {
				t.Fatalf("RedisEditAuditSummary leaked %q: %q", leak, hset)
			}
		}

		binKey := RStr{B64: base64.StdEncoding.EncodeToString([]byte{0xde, 0xad, 0xbe, 0xef})}
		delOne := RedisEditAuditSummary(RedisEdit{Op: "del", Keys: []RStr{binKey}})
		if delOne != "redis del key=<binary:4B> keys=1" {
			t.Fatalf("binary del summary = %q", delOne)
		}
		newKey := RedisEditAuditSummary(RedisEdit{
			Op:    "new",
			Key:   RStr{T: "stream:events"},
			Type:  "stream",
			TTL:   60,
			Pairs: []string{"token", "SecretStreamVal", "user", "alice"},
		})
		if newKey != "redis new key=stream:events type=stream fields=2 ttl=60" || strings.Contains(newKey, "SecretStreamVal") {
			t.Fatalf("new summary = %q", newKey)
		}
	})

	t.Run("MongoWriteAuditSummary", func(t *testing.T) {
		ins := MongoWriteAuditSummary("users", MongoWriteReq{
			Op:       "insert",
			Document: `{"email":"a@example.com","password":"PlainMongoPassword","token":"tok123"}`,
		}, &MongoWriteResult{InsertedID: "secret-oid-999"})
		if ins != "mongo insert collection=users docFields=3 inserted=1" {
			t.Fatalf("insert summary = %q", ins)
		}
		for _, leak := range []string{"PlainMongoPassword", "tok123", "a@example.com", "secret-oid-999"} {
			if strings.Contains(ins, leak) {
				t.Fatalf("MongoWriteAuditSummary leaked %q: %q", leak, ins)
			}
		}

		upd := MongoWriteAuditSummary("users", MongoWriteReq{
			Op:     "update",
			Filter: `{"_id":"u1"}`,
			Update: `{"$set":{"password":"NewSecret","role":"admin"},"$inc":{"version":1}}`,
		}, &MongoWriteResult{Matched: 2, Modified: 1})
		if upd != "mongo update collection=users filterFields=1 updateFields=3 matched=2 modified=1" {
			t.Fatalf("update summary = %q", upd)
		}
		if strings.Contains(upd, "NewSecret") || strings.Contains(upd, "u1") {
			t.Fatalf("update summary leaked values: %q", upd)
		}

		idx := MongoWriteAuditSummary("users", MongoWriteReq{
			Op:        "create-index",
			IndexKeys: `{"email":1,"tenant":1}`,
			IndexName: "idx_email_tenant",
			Unique:    true,
		}, nil)
		if idx != "mongo create-index collection=users indexKeys=2 unique=true index=idx_email_tenant" {
			t.Fatalf("create-index summary = %q", idx)
		}
	})

	t.Run("MongoBatchAuditSummary", func(t *testing.T) {
		stmts := []string{
			`{"operation":"insertOne","collection":"secrets","document":{"api_key":"SecretMongoKey1","name":"k1"}}`,
			`{"operation":"updateMany","collection":"users","filter":{"role":"guest"},"changes":{"password":"SecretMongoPass2"}}`,
			`{"operation":"renameCollection","collection":"old_col","to":"new_col"}`,
			`not-json`,
		}
		got := MongoBatchAuditSummary(stmts)
		wantParts := []string{
			"请求 4 条",
			"#1 insertOne collection=secrets docFields=2",
			"#2 updateMany collection=users filterFields=1 changeFields=1",
			"#3 renameCollection collection=old_col to=new_col",
			"#4 MONGO",
		}
		for _, p := range wantParts {
			if !strings.Contains(got, p) {
				t.Fatalf("MongoBatchAuditSummary missing %q:\n%s", p, got)
			}
		}
		for _, leak := range []string{"SecretMongoKey1", "SecretMongoPass2", "guest"} {
			if strings.Contains(got, leak) {
				t.Fatalf("MongoBatchAuditSummary leaked %q:\n%s", leak, got)
			}
		}
	})
}
