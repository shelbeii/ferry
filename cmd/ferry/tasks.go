package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/settings"
	"github.com/captain/ferry/internal/taskhist"
	"github.com/captain/ferry/internal/ui"
)

// taskHistoryDir 任务记录的目录。
func taskHistoryDir() string { return appdir.SubDir("tasks") }

func cleanTaskHistory(st settings.Settings, keep string) taskhist.CleanResult {
	return taskhist.CleanWithUsage(taskHistoryDir(), st.UI.TaskKeepDays, int64(st.UI.TaskMaxMB)<<20, st.UI.TaskKeep, keep)
}

// taskHistoryCmd ferry task-history list [--interrupt] | show <任务> | save | delete <任务…> | clean [--all]：
// 桌面版任务面板的任务记录。save 从环境变量 FERRY_TASK_VALUE 读 JSON。
func taskHistoryCmd(c *cli, cio *cliIO, js *ui.JSON, st settings.Settings, fail func(error) int) int {
	dir := taskHistoryDir()
	action := "list"
	if len(c.pos) > 0 {
		action = c.pos[0]
	}
	usage := func() map[string]any {
		u := taskhist.UsageDetails(dir)
		return map[string]any{
			"count":        u.Count,
			"bytes":        u.Bytes,
			"summaryBytes": u.SummaryBytes,
			"runningCount": u.RunningCount,
			"corruptCount": u.CorruptCount,
			"keepDays":     st.UI.TaskKeepDays,
			"maxMB":        st.UI.TaskMaxMB,
			"keep":         st.UI.TaskKeep,
			"overLimit":    st.UI.TaskMaxMB > 0 && u.Bytes > int64(st.UI.TaskMaxMB)<<20,
		}
	}
	var res map[string]any
	reportLimit := func(summaryWarns ...string) {
		used := res["bytes"].(int64)
		limit := st.UI.TaskMaxMB
		var msgs []string
		if res["overLimit"] == true {
			running, _ := res["runningCount"].(int)
			corrupt, _ := res["corruptCount"].(int)
			var detail string
			switch {
			case running > 0 && corrupt > 0:
				detail = fmt.Sprintf("当前有 %d 个运行中任务和 %d 个损坏的历史文件受保护，请在任务结束后清理、检查损坏文件或调整上限。", running, corrupt)
			case corrupt > 0:
				detail = fmt.Sprintf("当前有 %d 个无法读取或损坏的任务历史文件（未自动删除），请检查任务目录或调整上限。", corrupt)
			case running > 0:
				detail = "运行中和正在保存的记录受保护，请在任务结束后清理或调整上限。"
			case action == "list" || action == "delete":
				detail = "请执行清理或调整上限。"
			case action == "save":
				detail = "正在保存的任务记录受保护，请稍后清理或调整上限。"
			default:
				detail = "请检查任务目录或调整上限。"
			}
			msgs = append(msgs, fmt.Sprintf("任务记录占用 %.2f MB，超过 %d MB 上限。%s", float64(used)/(1<<20), limit, detail))
		}
		if len(summaryWarns) > 0 {
			msgs = append(msgs, fmt.Sprintf("部分摘要缓存未清理（%s），请检查任务目录权限或异常子目录。", strings.Join(summaryWarns, "、")))
		}
		if len(msgs) > 0 {
			msg := strings.Join(msgs, " ")
			res["warning"] = msg
			if js == nil {
				fmt.Fprintln(cio.stdout, msg)
			}
		}
	}
	switch action {
	case "list":
		items, summaryWarns, err := taskhist.ListWithWarnings(dir, c.has("interrupt"))
		if err != nil {
			return fail(err)
		}
		res = usage()
		res["items"] = items
		reportLimit(summaryWarns...)
		if js == nil {
			for _, s := range items {
				fmt.Fprintf(cio.stdout, "%s  %s  %-11s %s\n", s.ID, time.UnixMilli(s.StartedAt).Format("01-02 15:04"), s.Status, s.Title)
			}
			fmt.Fprintf(cio.stdout, "共 %d 个任务，%.1f MB（保留 %d 天、最多 %d MB、最多 %d 个）\n", res["count"],
				float64(res["bytes"].(int64))/(1<<20), st.UI.TaskKeepDays, st.UI.TaskMaxMB, st.UI.TaskKeep)
			return 0
		}
	case "show":
		if len(c.pos) < 2 {
			return fail(errors.New("用法：ferry task-history show <任务 ID>"))
		}
		r, err := taskhist.Load(dir, c.pos[1])
		if err != nil {
			return fail(err)
		}
		if js == nil {
			b, _ := json.MarshalIndent(r, "", "  ")
			fmt.Fprintln(cio.stdout, string(b))
			return 0
		}
		js.Result(true, r, nil)
		return 0
	case "save":
		raw := cio.getenv("FERRY_TASK_VALUE")
		if raw == "" {
			return fail(errors.New("用环境变量 FERRY_TASK_VALUE 提供 JSON"))
		}
		var r taskhist.Record
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return fail(fmt.Errorf("任务记录格式错误：%w", err))
		}
		if err := taskhist.Save(dir, &r); err != nil {
			return fail(err)
		}
		clean := cleanTaskHistory(st, r.ID)
		res = map[string]any{
			"removed":      clean.Removed,
			"bytes":        clean.Bytes,
			"summaryBytes": clean.SummaryBytes,
			"runningCount": clean.RunningCount,
			"corruptCount": clean.CorruptCount,
			"maxMB":        st.UI.TaskMaxMB,
			"overLimit":    clean.OverLimit,
		}
		reportLimit(clean.SummaryWarnings...)
	case "delete":
		if len(c.pos) < 2 {
			return fail(errors.New("用法：ferry task-history delete <任务 ID…>"))
		}
		n, err := taskhist.Delete(dir, c.pos[1:]...)
		if err != nil {
			return fail(err)
		}
		res = usage()
		res["removed"] = n
		reportLimit()
	case "clean":
		var removed []string
		if v, err := strconv.Atoi(c.flags["max-mb"]); err == nil && v > 0 {
			if int64(v) > (1<<43)-1 {
				return fail(errors.New("--max-mb 超出范围"))
			}
			st.UI.TaskMaxMB = v
		}
		var summaryWarns []string
		if c.has("all") {
			removed, summaryWarns = taskhist.CleanAllWithLimit(dir, int64(st.UI.TaskMaxMB)<<20)
			res = usage()
			res["removed"] = len(removed)
			res["ids"] = removed
		} else {
			// 设置里「清理」用表单上（可能还没保存）的值
			if v, err := strconv.Atoi(c.flags["days"]); err == nil && v > 0 {
				st.UI.TaskKeepDays = v
			}
			if v, err := strconv.Atoi(c.flags["keep"]); err == nil && v > 0 {
				st.UI.TaskKeep = v
			}
			clean := cleanTaskHistory(st, "")
			removed = clean.Removed
			summaryWarns = clean.SummaryWarnings
			res = usage()
			res["removed"] = len(removed)
			res["ids"] = removed
		}
		reportLimit(summaryWarns...)
		if js == nil {
			fmt.Fprintf(cio.stdout, "删除了 %d 个任务记录\n", res["removed"])
			return 0
		}
	default:
		return fail(errors.New("用法：ferry task-history list|show|save|delete|clean"))
	}
	if js != nil {
		js.Result(true, res, nil)
	}
	return 0
}
