package taskhist

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	csvImportOp = "db import-csv"
	dbMigrateOp = "db migrate-run"
	dbNativeOp  = "db native-run"
	mcpDBExecOp = "mcp db-exec"
)

func isCSVImport(operation, title string) bool {
	return operation == csvImportOp || operation == "import-csv" || strings.HasPrefix(title, "导入 CSV 到 ")
}

func isSQLImportMeta(operation, title string) bool {
	return operation == "db import-sql" || operation == "import-sql" || strings.HasPrefix(title, "执行 SQL 文件") || strings.HasPrefix(title, "还原备份：")
}

func isSQLImport(r *Record) bool {
	return r.SQLFile || isSQLImportMeta(r.Operation, r.Title)
}

func isDBMigrateOrNative(operation, title string) bool {
	return operation == dbMigrateOp || operation == "migrate-run" ||
		operation == dbNativeOp || operation == "native-run" ||
		strings.HasPrefix(title, "迁移数据库 · ") ||
		strings.HasPrefix(title, "服务器端迁移数据库 · ") ||
		strings.HasPrefix(title, "实例物理克隆 · ")
}

func isMCPDBExec(operation, title string) bool {
	return operation == mcpDBExecOp ||
		operation == "db ai-exec" ||
		operation == "ai-exec" ||
		strings.HasPrefix(title, "MCP 改数据库") ||
		strings.HasPrefix(title, "批量改数据库") ||
		strings.HasPrefix(title, "改数据库 ") ||
		strings.HasPrefix(title, "改数据库（") ||
		strings.HasPrefix(title, "执行数据库语句")
}

func isSensitiveTask(r *Record) bool {
	return isMCPDBExec(r.Operation, r.Title) || isCSVImport(r.Operation, r.Title) || isSQLImport(r) || isDBMigrateOrNative(r.Operation, r.Title)
}

type safeMigrateTable struct {
	Schema string `json:"schema,omitempty"`
	Name   string `json:"name,omitempty"`
}

type safeMigrateSummary struct {
	Phase     string             `json:"phase,omitempty"`
	Rows      int64              `json:"rows,omitempty"`
	Created   []safeMigrateTable `json:"created,omitempty"`
	Completed []safeMigrateTable `json:"completed,omitempty"`
	Skipped   []safeMigrateTable `json:"skipped,omitempty"`
}

func (s safeMigrateSummary) empty() bool {
	return s.Phase == "" && s.Rows == 0 && len(s.Created) == 0 && len(s.Completed) == 0 && len(s.Skipped) == 0
}

func scrubMCPDBExec(r *Record) bool {
	before, _ := json.Marshal(r)
	r.Operation = mcpDBExecOp
	r.Lines, r.Progress, r.Step, r.TargetStates, r.Detail = nil, nil, nil, nil, nil
	if len(r.Data) > 0 && string(r.Data) != "null" {
		var batch []struct {
			OK      bool `json:"ok"`
			Skipped bool `json:"skipped"`
		}
		if json.Unmarshal(r.Data, &batch) == nil {
			var safe struct {
				Total     int `json:"total"`
				Succeeded int `json:"succeeded"`
				Failed    int `json:"failed"`
				Skipped   int `json:"skipped"`
			}
			safe.Total = len(batch)
			for _, it := range batch {
				switch {
				case it.Skipped:
					safe.Skipped++
				case it.OK:
					safe.Succeeded++
				default:
					safe.Failed++
				}
			}
			r.Data, _ = json.Marshal(safe)
		} else {
			var safe struct {
				OK         *bool `json:"ok,omitempty"`
				Total      int   `json:"total,omitempty"`
				Succeeded  int   `json:"succeeded,omitempty"`
				Failed     int   `json:"failed,omitempty"`
				Skipped    int   `json:"skipped,omitempty"`
				Statements int   `json:"statements,omitempty"`
			}
			if json.Unmarshal(r.Data, &safe) == nil && (safe.OK != nil || safe.Total > 0 || safe.Succeeded > 0 || safe.Failed > 0 || safe.Skipped > 0 || safe.Statements > 0) {
				r.Data, _ = json.Marshal(safe)
			} else {
				r.Data = nil
			}
		}
	} else {
		r.Data = nil
	}
	switch r.Status {
	case Failed:
		r.Error = "数据库写操作失败，详因仅在当前会话展示，请核对目标库状态"
	case Interrupted:
		r.Error = InterruptedMsg
	default:
		r.Error = ""
	}
	after, _ := json.Marshal(r)
	return string(before) != string(after)
}

func scrubDBMigrateOrNative(r *Record) bool {
	before, _ := json.Marshal(r)
	isMigrate := r.Operation == dbMigrateOp || r.Operation == "migrate-run" || strings.HasPrefix(r.Title, "迁移数据库 · ")
	if isMigrate {
		r.Operation = dbMigrateOp
	} else {
		r.Operation = dbNativeOp
	}
	origDetail := r.Detail
	r.Lines, r.Progress, r.Step, r.TargetStates, r.Detail = nil, nil, nil, nil, nil
	if isMigrate {
		if len(r.Data) > 0 && string(r.Data) != "null" {
			var safe safeMigrateSummary
			if json.Unmarshal(r.Data, &safe) == nil && !safe.empty() {
				r.Data, _ = json.Marshal(safe)
			} else {
				r.Data = nil
			}
		} else {
			r.Data = nil
		}
		if len(origDetail) > 0 && string(origDetail) != "null" {
			var d struct {
				Migration *safeMigrateSummary `json:"migration,omitempty"`
			}
			if json.Unmarshal(origDetail, &d) == nil && d.Migration != nil && !d.Migration.empty() {
				r.Detail, _ = json.Marshal(d)
			}
		}
	} else if len(r.Data) > 0 && string(r.Data) != "null" {
		var safe struct {
			Method    string `json:"method,omitempty"`
			Tables    int    `json:"tables,omitempty"`
			ElapsedMs int64  `json:"elapsedMs,omitempty"`
		}
		if json.Unmarshal(r.Data, &safe) == nil && (safe.Method != "" || safe.Tables > 0 || safe.ElapsedMs > 0) {
			r.Data, _ = json.Marshal(safe)
		} else {
			r.Data = nil
		}
	} else {
		r.Data = nil
	}
	switch r.Status {
	case Failed:
		if isMigrate {
			r.Error = "数据库迁移失败，详因仅在当前会话展示，请核对目标库状态"
		} else {
			r.Error = "服务器端数据库工具执行失败，详因仅在当前会话展示，请核对目标库状态"
		}
	case Interrupted:
		r.Error = InterruptedMsg
	default:
		r.Error = ""
	}
	after, _ := json.Marshal(r)
	return string(before) != string(after)
}

// 只接收计数、受控的错误类别和行号。错误正文、SQL 参数、COPY 的上下文
// 以及进度和日志都可能包含单元格，不能用替换引号内文本的方式脱敏。
func scrubCSV(r *Record) bool {
	before, _ := json.Marshal(r)
	var counts struct {
		ReadRows int64 `json:"readRows"`
		Rows     int64 `json:"rows"`
		Skipped  int64 `json:"skipped"`
		Mixed    bool  `json:"mixed,omitempty"`
		Unknown  bool  `json:"unknown,omitempty"`
	}
	var detail struct {
		Kind          string `json:"kind"`
		FirstRow      int64  `json:"firstRow,omitempty"`
		LastRow       int64  `json:"lastRow,omitempty"`
		CommittedRows int64  `json:"committedRows,omitempty"`
	}
	if json.Unmarshal(r.Detail, &detail) != nil || (detail.Kind != "csv-format" && detail.Kind != "csv-write") {
		detail.Kind = "csv-import"
		detail.FirstRow, detail.LastRow, detail.CommittedRows = 0, 0, 0
	}
	if detail.FirstRow <= 0 || detail.LastRow < 0 || detail.LastRow > 0 && detail.LastRow < detail.FirstRow {
		detail.FirstRow, detail.LastRow = 0, 0
	}
	r.Operation = csvImportOp
	r.Release, r.InstallID = "", ""
	r.Lines, r.Progress, r.Step, r.TargetStates = nil, nil, nil, nil
	r.Error = ""
	r.Detail = nil
	if r.Status == OK && len(r.Data) > 0 && string(r.Data) != "null" && json.Unmarshal(r.Data, &counts) == nil {
		r.Data, _ = json.Marshal(counts)
	} else {
		r.Data = nil
	}
	switch r.Status {
	case Failed:
		r.Detail, _ = json.Marshal(detail)
		reason := "CSV 导入失败"
		if detail.Kind == "csv-format" {
			reason = "CSV 格式错误"
		} else if detail.Kind == "csv-write" {
			reason = "CSV 写入失败"
		}
		if detail.FirstRow > 0 {
			rows := fmt.Sprint(detail.FirstRow)
			if detail.LastRow > detail.FirstRow {
				rows += fmt.Sprintf("–%d", detail.LastRow)
			}
			reason += "（第 " + rows + " 行）"
		}
		if detail.CommittedRows > 0 {
			reason += fmt.Sprintf("，已提交批次含 %d 条输入", detail.CommittedRows)
		}
		r.Error = reason + "，请核对目标表和已提交批次"
	case Interrupted:
		r.Error = InterruptedMsg
	}
	after, _ := json.Marshal(r)
	return string(before) != string(after)
}
