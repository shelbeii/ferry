package dbx

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/captain/ferry/internal/proto"
)

// SanitizeAuditDBError 将原始数据库报错替换为不含值、口令或文档片段的脱敏审计错误。
// 原始错误仅返回给本次请求调用方，绝不落盘到 audit.jsonl 或远端 syslog。
func SanitizeAuditDBError(kind string) error {
	switch kind {
	case Redis:
		return errors.New("Redis 操作失败，详见本次执行结果")
	case MongoDB:
		return errors.New("MongoDB 操作失败，详见本次执行结果")
	default:
		return errors.New("SQL 操作失败，详见本次执行结果")
	}
}

var redisAuditContainerCmds = map[string]bool{
	"CONFIG": true, "ACL": true, "CLIENT": true, "SCRIPT": true, "FUNCTION": true,
	"CLUSTER": true, "MODULE": true, "OBJECT": true, "MEMORY": true, "XGROUP": true,
	"XINFO": true, "SLOWLOG": true, "LATENCY": true, "PUBSUB": true, "COMMAND": true,
}

// 涉及口令/账号/服务端配置的命令不落任何参数，也不对原始命令做哈希，杜绝离线字典反推。
var redisAuditSecretCmds = map[string]bool{
	"AUTH": true, "HELLO": true, "CONFIG": true, "ACL": true,
}

var redisAuditSingleKeyCmds = map[string]bool{
	"SET": true, "SETEX": true, "PSETEX": true, "SETNX": true, "GETSET": true, "GETDEL": true, "GETEX": true,
	"APPEND": true, "INCR": true, "DECR": true, "INCRBY": true, "DECRBY": true, "INCRBYFLOAT": true,
	"SETRANGE": true, "SETBIT": true, "EXPIRE": true, "PEXPIRE": true, "EXPIREAT": true, "PEXPIREAT": true, "PERSIST": true,
	"HSET": true, "HSETNX": true, "HMSET": true, "HDEL": true, "HINCRBY": true, "HINCRBYFLOAT": true,
	"HEXPIRE": true, "HPEXPIRE": true, "HPERSIST": true,
	"LPUSH": true, "LPUSHX": true, "RPUSH": true, "RPUSHX": true, "LPOP": true, "RPOP": true,
	"LSET": true, "LREM": true, "LTRIM": true, "LINSERT": true,
	"SADD": true, "SREM": true, "SPOP": true,
	"ZADD": true, "ZREM": true, "ZINCRBY": true, "ZPOPMIN": true, "ZPOPMAX": true,
	"ZREMRANGEBYRANK": true, "ZREMRANGEBYSCORE": true, "ZREMRANGEBYLEX": true,
	"XADD": true, "XDEL": true, "XTRIM": true, "XACK": true,
	"PFADD": true, "GEOADD": true,
}

var redisAuditTwoKeyCmds = map[string]bool{
	"RENAME": true, "RENAMENX": true, "COPY": true, "SMOVE": true, "LMOVE": true, "RPOPLPUSH": true,
}

func isSafeRedisToken(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func safeAuditToken(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(min(len(s), maxRunes))
	n := 0
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsControl(r) {
			r = ' '
		}
		if n >= maxRunes {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

func safeRedisRStr(r RStr) string {
	if r.B64 != "" {
		if b, err := base64.StdEncoding.DecodeString(r.B64); err == nil {
			return fmt.Sprintf("<binary:%dB>", len(b))
		}
		return "<binary>"
	}
	return safeAuditToken(r.T, 96)
}

// RedisCommandAuditSummary 生成单条 Redis 写命令的脱敏审计摘要：
// 仅保留命令名、子命令或目标键名及参数数量，绝不落盘值、口令、脚本体或 ACL 规则。
func RedisCommandAuditSummary(line string) string {
	args, err := SplitRedisArgs(line)
	if err != nil || len(args) == 0 {
		return "REDIS"
	}
	cmd := strings.ToUpper(args[0])
	if !isSafeRedisToken(cmd) {
		return fmt.Sprintf("REDIS args=%d", len(args)-1)
	}
	if redisAuditSecretCmds[cmd] {
		if redisAuditContainerCmds[cmd] && len(args) > 1 {
			sub := strings.ToUpper(args[1])
			if isSafeRedisToken(sub) {
				return fmt.Sprintf("%s %s args=%d", cmd, sub, len(args)-2)
			}
		}
		return fmt.Sprintf("%s args=%d", cmd, len(args)-1)
	}
	sum := sha256.Sum256([]byte(line))
	hash := fmt.Sprintf("sha256=%x", sum[:12])
	if redisAuditContainerCmds[cmd] {
		if len(args) > 1 {
			sub := strings.ToUpper(args[1])
			if isSafeRedisToken(sub) {
				return fmt.Sprintf("%s %s args=%d %s", cmd, sub, len(args)-2, hash)
			}
		}
		return fmt.Sprintf("%s args=%d %s", cmd, len(args)-1, hash)
	}
	switch {
	case redisAuditSingleKeyCmds[cmd] && len(args) >= 2:
		return fmt.Sprintf("%s key=%s args=%d %s", cmd, safeAuditToken(args[1], 96), len(args)-1, hash)
	case redisAuditTwoKeyCmds[cmd] && len(args) >= 3:
		return fmt.Sprintf("%s key=%s to=%s args=%d %s", cmd, safeAuditToken(args[1], 96), safeAuditToken(args[2], 96), len(args)-1, hash)
	case cmd == "DEL" || cmd == "UNLINK":
		if len(args) == 2 {
			return fmt.Sprintf("%s key=%s %s", cmd, safeAuditToken(args[1], 96), hash)
		}
		if len(args) > 2 {
			return fmt.Sprintf("%s keys=%d %s", cmd, len(args)-1, hash)
		}
	case cmd == "MSET" || cmd == "MSETNX":
		return fmt.Sprintf("%s keys=%d args=%d %s", cmd, (len(args)-1)/2, len(args)-1, hash)
	}
	if len(args) > 1 {
		return fmt.Sprintf("%s args=%d %s", cmd, len(args)-1, hash)
	}
	return fmt.Sprintf("%s %s", cmd, hash)
}

// RedisBatchAuditSummary 生成批量 Redis AI 写命令的脱敏审计摘要（格式对齐 SQLSummary）。
func RedisBatchAuditSummary(lines []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "请求 %d 条", len(lines))
	for i, l := range lines {
		if b.Len() >= proto.AuditMaxDetail {
			break
		}
		fmt.Fprintf(&b, "\n#%d %s", i+1, RedisCommandAuditSummary(l))
	}
	return b.String()
}

// RedisEditAuditSummary 生成桌面端 Redis 可视化编辑的脱敏审计摘要：
// 绝不记录 Value、Orig、Field、Score 或 Stream Pairs 内容。
func RedisEditAuditSummary(e RedisEdit) string {
	op := safeAuditToken(strings.ToLower(e.Op), 32)
	if op == "" {
		op = "edit"
	}
	parts := []string{"redis", op}
	if op == "del" {
		if len(e.Keys) == 1 {
			if k := safeRedisRStr(e.Keys[0]); k != "" {
				parts = append(parts, "key="+k)
			}
		}
		parts = append(parts, fmt.Sprintf("keys=%d", len(e.Keys)))
		return strings.Join(parts, " ")
	}
	if k := safeRedisRStr(e.Key); k != "" {
		parts = append(parts, "key="+k)
	}
	switch op {
	case "rename":
		if nk := safeRedisRStr(e.NewKey); nk != "" {
			parts = append(parts, "newKey="+nk)
		}
	case "new":
		if typ := safeAuditToken(strings.ToLower(e.Type), 24); typ != "" {
			parts = append(parts, "type="+typ)
		}
		if len(e.Pairs) > 0 {
			parts = append(parts, fmt.Sprintf("fields=%d", len(e.Pairs)/2))
		}
		if e.TTL > 0 {
			parts = append(parts, fmt.Sprintf("ttl=%d", e.TTL))
		}
	case "expire":
		parts = append(parts, fmt.Sprintf("ttl=%d", e.TTL))
	case "hset", "hdel":
		parts = append(parts, "fields=1")
		if e.Orig != nil {
			parts = append(parts, "rename=true")
		}
	case "lset", "ldel":
		parts = append(parts, fmt.Sprintf("index=%d", e.Index))
	case "push":
		parts = append(parts, fmt.Sprintf("head=%t", e.Head))
	case "sadd", "srem", "zadd", "zrem":
		parts = append(parts, "members=1")
	case "xadd":
		parts = append(parts, fmt.Sprintf("fields=%d", len(e.Pairs)/2))
	case "xdel":
		parts = append(parts, "entries=1")
	}
	return strings.Join(parts, " ")
}

func jsonObjectFieldCount(raw string) int {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return 0
	}
	return len(m)
}

func mongoUpdateFieldCount(raw string) int {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		return 0
	}
	total := 0
	hasOp := false
	for k, v := range top {
		if strings.HasPrefix(k, "$") {
			hasOp = true
			var sub map[string]json.RawMessage
			if json.Unmarshal(v, &sub) == nil {
				total += len(sub)
			} else {
				total++
			}
		}
	}
	if hasOp {
		return total
	}
	return len(top)
}

// MongoWriteAuditSummary 生成 MongoDB 写操作的脱敏审计摘要：
// 仅记录操作类型、集合名、字段/索引计数与影响条数，绝不落盘文档体、筛选值、更新值或 InsertedID。
func MongoWriteAuditSummary(collection string, w MongoWriteReq, r *MongoWriteResult) string {
	op := safeAuditToken(strings.ToLower(w.Op), 32)
	if op == "" {
		op = "write"
	}
	parts := []string{"mongo", op}
	if col := safeAuditToken(collection, 96); col != "" {
		parts = append(parts, "collection="+col)
	}
	if strings.TrimSpace(w.Document) != "" {
		parts = append(parts, fmt.Sprintf("docFields=%d", jsonObjectFieldCount(w.Document)))
	}
	if strings.TrimSpace(w.Filter) != "" {
		parts = append(parts, fmt.Sprintf("filterFields=%d", jsonObjectFieldCount(w.Filter)))
	}
	if strings.TrimSpace(w.Update) != "" {
		parts = append(parts, fmt.Sprintf("updateFields=%d", mongoUpdateFieldCount(w.Update)))
	}
	if op == "create-index" {
		parts = append(parts, fmt.Sprintf("indexKeys=%d", jsonObjectFieldCount(w.IndexKeys)))
		parts = append(parts, fmt.Sprintf("unique=%t", w.Unique))
	}
	if name := safeAuditToken(w.IndexName, 96); name != "" {
		parts = append(parts, "index="+name)
	}
	if r != nil {
		switch op {
		case "replace", "update":
			parts = append(parts, fmt.Sprintf("matched=%d", r.Matched), fmt.Sprintf("modified=%d", r.Modified))
		case "delete":
			parts = append(parts, fmt.Sprintf("deleted=%d", r.Deleted))
		case "insert":
			parts = append(parts, "inserted=1")
		}
	}
	return strings.Join(parts, " ")
}

type auditAIMongoStmt struct {
	Operation  string          `json:"operation"`
	Collection string          `json:"collection"`
	Filter     json.RawMessage `json:"filter,omitempty"`
	Document   json.RawMessage `json:"document,omitempty"`
	Changes    json.RawMessage `json:"changes,omitempty"`
	To         string          `json:"to,omitempty"`
}

// MongoBatchAuditSummary 生成批量 MongoDB AI 写操作的脱敏审计摘要（格式对齐 SQLSummary）。
func MongoBatchAuditSummary(stmts []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "请求 %d 条", len(stmts))
	for i, s := range stmts {
		if b.Len() >= proto.AuditMaxDetail {
			break
		}
		var st auditAIMongoStmt
		if err := json.Unmarshal([]byte(s), &st); err != nil || strings.TrimSpace(st.Operation) == "" {
			fmt.Fprintf(&b, "\n#%d MONGO", i+1)
			continue
		}
		parts := []string{safeAuditToken(st.Operation, 32)}
		if col := safeAuditToken(st.Collection, 96); col != "" {
			parts = append(parts, "collection="+col)
		}
		if to := safeAuditToken(st.To, 96); to != "" {
			parts = append(parts, "to="+to)
		}
		if len(st.Document) > 0 {
			parts = append(parts, fmt.Sprintf("docFields=%d", jsonObjectFieldCount(string(st.Document))))
		}
		if len(st.Filter) > 0 {
			parts = append(parts, fmt.Sprintf("filterFields=%d", jsonObjectFieldCount(string(st.Filter))))
		}
		if len(st.Changes) > 0 {
			parts = append(parts, fmt.Sprintf("changeFields=%d", jsonObjectFieldCount(string(st.Changes))))
		}
		fmt.Fprintf(&b, "\n#%d %s", i+1, strings.Join(parts, " "))
	}
	return b.String()
}
