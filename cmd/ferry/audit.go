package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/ui"
)

const auditUsage = "用法：ferry audit <目标> [--kind 类型] [--actor 人] [--since 24h|2026-11-01] [--limit 200] [--local]；ferry audit --local（这台电脑上做过的，所有服务器）"

// auditQuery 命令行的筛选条件。--since / --until 可以写时长（24h、7d）或日期。
func auditQuery(c *cli) (proto.AuditQuery, error) {
	q := proto.AuditQuery{Kind: c.flags["kind"], Actor: c.flags["actor"], Query: c.flags["q"]}
	q.Cursor = c.flags["cursor"]
	if k := c.flags["kinds"]; k != "" {
		q.Kinds = strings.Split(k, ",")
	}
	if actor := c.flags["exact-actor"]; actor != "" {
		q.ExactActor = true
		q.Actor = actor
	}
	q.Page = c.has("page") || q.Cursor != "" || len(q.Kinds) > 0 || q.ExactActor || c.has("all")
	if q.Page && (c.flags["since"] != "" || c.flags["until"] != "") {
		q.TimeFilter = c.flags["since"] + "\x00" + c.flags["until"]
	}
	if q.Query == "" {
		q.Query = c.flags["query"]
	}
	if v := c.flags["limit"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return q, fmt.Errorf("--limit 要写正整数：%s", v)
		}
		q.Limit = n
	}
	if v := c.flags["offset"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return q, fmt.Errorf("--offset 要写非负整数：%s", v)
		}
		q.Offset = n
	}
	var err error
	if q.Since, err = parseSinceFlag("since", c.flags["since"], false); err != nil {
		return q, err
	}
	if q.Until, err = parseSinceFlag("until", c.flags["until"], true); err != nil {
		return q, err
	}
	if !q.Since.IsZero() && !q.Until.IsZero() && q.Since.After(q.Until) {
		return q, fmt.Errorf("--since 不能晚于 --until")
	}
	return q, nil
}

func auditOut(cio *cliIO) io.Writer {
	if cio != nil && cio.stdout != nil {
		return cio.stdout
	}
	return os.Stdout
}

// auditExportEnvCmd 直接把前端已加载并筛选好的审计记录写入 CSV，避免导出时再次连接服务器重拉。
func auditExportEnvCmd(ctx context.Context, c *cli, cio *cliIO, js *ui.JSON, fail func(error) int) int {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
	}
	out := c.flags["out"]
	var list []proto.AuditEntry
	if err := json.Unmarshal([]byte(cio.getenv("FERRY_AUDIT_CSV")), &list); err != nil {
		return fail(fmt.Errorf("解析待导出审计记录失败：%v", err))
	}
	if err := writeAuditCSV(ctx, out, list); err != nil {
		return fail(err)
	}
	if js != nil {
		return ok0(js, map[string]any{"path": out, "count": len(list)})
	}
	fmt.Fprintf(auditOut(cio), "已导出 %d 条到 %s\n", len(list), out)
	return 0
}

// auditLocalCmd ferry audit --local：这台电脑上记的（不用读项目配置）。
func localPage(ctx context.Context, c *cli, js *ui.JSON, q proto.AuditQuery, project, target string) (proto.AuditPage, error) {
	var preview func([]proto.AuditEntry)
	if js != nil && c.has("audit-preview") && c.flags["out"] == "" {
		preview = func(rows []proto.AuditEntry) { js.Emit("audit-preview", map[string]any{"data": rows}) }
	}
	return engine.LocalAuditPageContext(ctx, q, project, target, preview)
}

func auditLocalCmd(ctx context.Context, c *cli, cio *cliIO, js *ui.JSON, fail func(error) int) int {
	q, err := auditQuery(c)
	if err != nil {
		return fail(err)
	}
	w := auditOut(cio)
	if q.Page {
		return auditPageCmd(ctx, c, q, func(q proto.AuditQuery) (proto.AuditPage, error) {
			return localPage(ctx, c, js, q, c.flags["project"], c.flags["target"])
		}, js, w, fail)
	}
	list, err := engine.LocalAuditLogContext(ctx, q, c.flags["project"], c.flags["target"])
	if err != nil {
		return fail(err)
	}
	if out := c.flags["out"]; out != "" {
		if err := writeAuditCSV(ctx, out, list); err != nil {
			return fail(err)
		}
		if js != nil {
			return ok0(js, map[string]any{"path": out, "count": len(list)})
		}
		fmt.Fprintf(w, "已导出 %d 条到 %s\n", len(list), out)
		return 0
	}
	if js != nil {
		return ok0(js, list)
	}
	printAudit(w, list)
	return 0
}

// auditCmd ferry audit <目标>：服务器上的审计记录（团队里所有人做的）；加 --local 只看这台电脑上记的这台服务器的。
func auditCmd(c *cli, cio *cliIO, e *engine.Engine, js *ui.JSON, fail func(error) int) int {
	if len(c.pos) == 0 {
		return fail(errors.New(auditUsage))
	}
	q, err := auditQuery(c)
	if err != nil {
		return fail(err)
	}
	w := auditOut(cio)
	var list []proto.AuditEntry
	if c.has("local") {
		if q.Page {
			return auditPageCmd(e.Ctx, c, q, func(q proto.AuditQuery) (proto.AuditPage, error) {
				return localPage(e.Ctx, c, js, q, e.File.Project, c.pos[0])
			}, js, w, fail)
		}
		list, err = engine.LocalAuditLogContext(e.Ctx, q, e.File.Project, c.pos[0])
	} else {
		if q.Page {
			return auditPageCmd(e.Ctx, c, q, func(q proto.AuditQuery) (proto.AuditPage, error) { return e.AuditPage(c.pos[0], q) }, js, w, fail)
		}
		list, err = e.AuditLog(c.pos[0], q)
	}
	if err != nil {
		return fail(err)
	}
	if out := c.flags["out"]; out != "" {
		if err := writeAuditCSV(e.Ctx, out, list); err != nil {
			return fail(err)
		}
		if js != nil {
			return ok0(js, map[string]any{"path": out, "count": len(list)})
		}
		fmt.Fprintf(w, "已导出 %d 条到 %s\n", len(list), out)
		return 0
	}
	if js != nil {
		return ok0(js, list)
	}
	printAudit(w, list)
	return 0
}

func printAudit(w io.Writer, list []proto.AuditEntry) {
	if w == nil {
		w = os.Stdout
	}
	t := &ui.Table{Header: []string{"时间", "操作人", "做了什么", "对象", "细节", "结果"}}
	for _, a := range list {
		d := strings.Join(strings.Fields(a.Detail), " ")
		if r := []rune(d); len(r) > 60 {
			d = string(r[:60]) + "…"
		}
		res := "成功"
		if a.Result == "failed" {
			res = "失败"
			if a.Error != "" {
				res += "：" + a.Error
			}
		}
		t.Rows = append(t.Rows, []string{a.Time.Local().Format("2006-01-02 15:04:05"), a.Actor, proto.AuditKindText(a.Kind), a.Object, d, res})
	}
	if len(list) == 0 {
		fmt.Fprintln(w, "没有审计记录")
		return
	}
	t.Write(w)
}

type auditRead func(proto.AuditQuery) (proto.AuditPage, error)

func auditPageCmd(ctx context.Context, c *cli, q proto.AuditQuery, read auditRead, js *ui.JSON, w io.Writer, fail func(error) int) int {
	if w == nil {
		w = os.Stdout
	}
	p := c.flags["out"]
	if p == "" {
		if c.has("all") {
			return fail(errors.New("导出全部审计记录需要 --out 指定 CSV 文件"))
		}
		page, err := read(q)
		if err != nil {
			return fail(err)
		}
		if js != nil {
			return ok0(js, page)
		}
		printAudit(w, page.Items)
		return 0
	}
	if c.has("all") {
		q.Offset = 0
		if token, _, ok := strings.Cut(q.Cursor, "."); ok {
			q.Cursor = token + ".0"
		}
	}
	fetch := func(q proto.AuditQuery) (proto.AuditPage, error) {
		page, err := read(q)
		if err == nil && js != nil && page.Next != "" {
			js.Info("正在导出审计记录，共 %d 条", page.Total)
		}
		return page, err
	}
	n, err := streamAuditCSV(ctx, p, q, c.has("all"), fetch)
	if err != nil {
		return fail(err)
	}
	if js != nil {
		return ok0(js, map[string]any{"path": p, "count": n})
	}
	fmt.Fprintf(w, "已导出 %d 条到 %s\n", n, p)
	return 0
}

func writeAuditCSV(ctx context.Context, p string, list []proto.AuditEntry) error {
	_, err := streamAuditCSV(ctx, p, proto.AuditQuery{}, false, func(proto.AuditQuery) (proto.AuditPage, error) {
		return proto.AuditPage{Items: list, Total: len(list)}, nil
	})
	return err
}

// beforeAuditRename 仅测试用：在最终 os.Rename 前注入取消等边界条件。
var beforeAuditRename func()

// 流式写入同目录临时文件。快照失效、取消、网络中断或写盘失败时保留原文件。
func streamAuditCSV(ctx context.Context, p string, q proto.AuditQuery, all bool, read auditRead) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".ferry-audit-*.tmp")
	if err != nil {
		return 0, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := f.WriteString("\ufeff"); err != nil {
		return 0, err
	}
	w := csv.NewWriter(f)
	if err := w.Write([]string{"时间", "操作人", "项目", "服务器", "做了什么", "对象", "细节", "结果", "失败原因", "会话", "记录 ID", "来源"}); err != nil {
		return 0, err
	}
	n, total := 0, -1
	remaining := q.Limit
	loaded := !all && q.Page && q.Cursor != "" && remaining > 0
	start := ""
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if loaded {
			q.Limit = min(500, remaining)
		}
		page, err := read(q)
		if err != nil {
			return 0, err
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if total < 0 {
			total, start = page.Total, page.Start
		}
		if page.Start != start || page.Total != total {
			return 0, errors.New("审计快照发生变化，请重新导出")
		}
		for _, a := range page.Items {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			res := "成功"
			if a.Result == "failed" {
				res = "失败"
			}
			row := []string{
				a.Time.Local().Format("2006-01-02 15:04:05"),
				a.Actor,
				a.Project,
				a.Target,
				proto.AuditKindText(a.Kind),
				a.Object,
				a.Detail,
				res,
				a.Error,
				a.Session,
				a.RecordID,
				a.Source,
			}
			for i := range row {
				row[i] = neutralizeCSVFormula(row[i])
			}
			if err := w.Write(row); err != nil {
				return 0, err
			}
			n++
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		w.Flush()
		if err := w.Error(); err != nil {
			return 0, err
		}
		remaining -= len(page.Items)
		if (!all && (!loaded || remaining <= 0)) || page.Next == "" {
			break
		}
		if page.Next == q.Cursor || len(page.Items) == 0 || n >= total {
			return 0, errors.New("审计游标异常，已停止导出")
		}
		q.Cursor = page.Next
	}
	if loaded && remaining != 0 {
		return 0, errors.New("审计记录数与已加载数量不一致，请刷新后重试")
	}
	if all && n != total {
		return 0, fmt.Errorf("审计快照有 %d 条，仅收到 %d 条，已取消导出", total, n)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	if beforeAuditRename != nil {
		beforeAuditRename()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := os.Rename(f.Name(), p); err != nil {
		return 0, err
	}
	return n, nil
}

// neutralizeCSVFormula 中和电子表格公式注入（CSV Injection）：
// 对以 =、+、-、@、\t、\r（或前导空白后以 =、+、-、@）开头的单元格前置单引号 '，
// 仅保留无前导空白的合法纯负数（如 -123、-3.14）与普通时间戳/数字的原样格式。
func neutralizeCSVFormula(cell string) string {
	if cell == "" {
		return ""
	}
	switch cell[0] {
	case '\t', '\r':
		return "'" + cell
	case '=', '+', '@':
		return "'" + cell
	case '-':
		if isPlainNegativeNumber(cell) {
			return cell
		}
		return "'" + cell
	}
	trimmed := strings.TrimLeftFunc(cell, unicode.IsSpace)
	if trimmed == "" {
		return cell
	}
	switch trimmed[0] {
	case '=', '+', '-', '@':
		return "'" + cell
	}
	return cell
}

func isPlainNegativeNumber(s string) bool {
	if len(s) < 2 || s[0] != '-' {
		return false
	}
	seenDot := false
	digits := 0
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '.' && !seenDot && digits > 0 && i+1 < len(s):
			seenDot = true
		default:
			return false
		}
	}
	return digits > 0
}
