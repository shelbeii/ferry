package taskhist

import (
	"encoding/json"
	"fmt"
	"strings"
)

const csvImportOp = "db import-csv"

func isCSVImport(operation, title string) bool {
	return operation == csvImportOp || operation == "import-csv" || strings.HasPrefix(title, "导入 CSV 到 ")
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
