package main

import "github.com/captain/ferry/internal/dbx"

// 以下脱敏与摘要逻辑已统一下沉至 internal/dbx/audit_summary.go，供桌面端 CLI 与 MCP 直连路径共享；
// 此处保留轻量委托，消除重复实现漂移并保持包内既有调用与测试兼容。

func sanitizeAuditDBError(kind string) error {
	return dbx.SanitizeAuditDBError(kind)
}

func redisCommandAuditSummary(line string) string {
	return dbx.RedisCommandAuditSummary(line)
}

func redisBatchAuditSummary(lines []string) string {
	return dbx.RedisBatchAuditSummary(lines)
}

func redisEditAuditSummary(e dbx.RedisEdit) string {
	return dbx.RedisEditAuditSummary(e)
}

func mongoWriteAuditSummary(collection string, w dbx.MongoWriteReq, r *dbx.MongoWriteResult) string {
	return dbx.MongoWriteAuditSummary(collection, w, r)
}

func mongoBatchAuditSummary(stmts []string) string {
	return dbx.MongoBatchAuditSummary(stmts)
}
