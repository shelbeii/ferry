// Package taskhist 桌面版任务面板的任务记录：每个任务一个文件，重启桌面版后还能看到；
// 按保留天数、总大小、个数清理（和 AI 助手的对话记录一样）。
package taskhist

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/ai"
)

// 任务的状态（和桌面版一致）
const (
	Running     = "running"
	OK          = "ok"
	Failed      = "failed"
	Interrupted = "interrupted" // 桌面版关闭（或异常退出）时还没结束，结果未知
)

// InterruptedMsg 中断的任务显示的说明。
const InterruptedMsg = "桌面版关闭时任务尚未结束，结果待核对，请检查目标端状态和执行记录"

// Record 一个任务。数据库导入等敏感任务在存取时统一脱敏。
type Record struct {
	ID           string          `json:"id"`
	Title        string          `json:"title"`
	Status       string          `json:"status"`
	StartedAt    int64           `json:"startedAt"` // 毫秒
	EndedAt      int64           `json:"endedAt,omitempty"`
	Error        string          `json:"error,omitempty"`
	Config       string          `json:"config,omitempty"`
	Target       string          `json:"target,omitempty"`
	InstallID    string          `json:"installId,omitempty"`
	Progress     json.RawMessage `json:"progress,omitempty"`
	Step         json.RawMessage `json:"step,omitempty"`
	Detail       json.RawMessage `json:"detail,omitempty"`
	Data         json.RawMessage `json:"data,omitempty"`
	Lines        json.RawMessage `json:"lines,omitempty"`
	SQLFile      bool            `json:"sqlFile,omitempty"`
	TargetStates json.RawMessage `json:"targetStates,omitempty"`
	Release      string          `json:"release,omitempty"`
	Operation    string          `json:"operation,omitempty"`
	Cancelled    bool            `json:"cancelled,omitempty"`
}

// Summary 任务列表用的概要（不含输出）。
type Summary struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	StartedAt int64  `json:"startedAt"`
	EndedAt   int64  `json:"endedAt,omitempty"`
	Error     string `json:"error,omitempty"`
	Config    string `json:"config,omitempty"`
	Target    string `json:"target,omitempty"`
	InstallID string `json:"installId,omitempty"`
	Bytes     int64  `json:"bytes"`
	Release   string `json:"release,omitempty"`
	Operation string `json:"operation,omitempty"`
	Cancelled bool   `json:"cancelled,omitempty"`
}

var historyMu sync.Mutex

var reID = regexp.MustCompile(`^[0-9a-z-]{6,40}$`)

func path(dir, id string) (string, error) {
	if !reID.MatchString(id) {
		return "", fmt.Errorf("任务 ID 无效：%q", id)
	}
	return filepath.Join(dir, id+".json"), nil
}

// Save 保存一个任务（只有本人能读：里面有服务器上的输出）。
func Save(dir string, r *Record) error {
	historyMu.Lock()
	defer historyMu.Unlock()
	return save(dir, r)
}
func save(dir string, r *Record) error {
	return writeRecord(dir, r, time.Time{})
}

// 历史脱敏不改变任务的保留期限。
func writeRecord(dir string, r *Record, modified time.Time) error {
	p, err := path(dir, r.ID)
	if err != nil {
		return err
	}
	switch r.Status {
	case Running, OK, Failed, Interrupted:
	default:
		return fmt.Errorf("任务状态无效：%q", r.Status)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	ai.MakePrivate(dir)
	record := *r
	scrubTaskData(&record)
	b, err := json.Marshal(&record)
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if !modified.IsZero() {
		if err := os.Chtimes(tmp, modified, modified); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return err
	}
	if fi, err := os.Stat(p); err == nil {
		return cacheSummary(dir, fi, summaryOf(&record, fi))
	}
	return nil
}

// save、show、list 和摘要重建共用同一持久化边界。
func scrubTaskData(r *Record) bool {
	if isMCPDBExec(r.Operation, r.Title) {
		return scrubMCPDBExec(r)
	}
	if isCSVImport(r.Operation, r.Title) {
		return scrubCSV(r)
	}
	if isDBMigrateOrNative(r.Operation, r.Title) {
		return scrubDBMigrateOrNative(r)
	}
	if isSQLImport(r) {
		// 只保留计数与固定中止分类，移除 SQL、原始数据库错误及进度文本。
		before, _ := json.Marshal(r)
		var counts struct {
			Attempted int64  `json:"attempted"`
			Failed    int64  `json:"failed"`
			Stmts     int64  `json:"stmts"`
			Last      int64  `json:"lastSuccessfulStatement"`
			Reason    string `json:"stopReason,omitempty"`
		}
		_ = json.Unmarshal(r.Data, &counts)
		_ = json.Unmarshal(r.Detail, &counts)
		switch counts.Reason {
		case "uncommitted-tx", "copy-end", "canceled", "timeout", "gzip", "truncated", "read":
		default:
			counts.Reason = ""
		}
		counts.Attempted = max(counts.Attempted, counts.Stmts)
		r.Operation = "db import-sql"
		r.SQLFile = true
		r.Lines, r.Progress, r.Step, r.Data, r.TargetStates = nil, nil, nil, nil, nil
		r.Detail, _ = json.Marshal(counts)
		if (counts.Failed > 0 || counts.Reason != "") && r.Status == OK {
			r.Status = Failed
		}
		if r.Status == Failed {
			r.Error = fmt.Sprintf("SQL 文件执行失败，尝试 %d 条，报告失败 %d 条，请核对提交状态", counts.Attempted, counts.Failed)
		} else if r.Status == Interrupted {
			r.Error = InterruptedMsg
		} else {
			r.Error = ""
		}
		after, _ := json.Marshal(r)
		return string(before) != string(after)
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(r.Data, &data) != nil || data["password"] == nil ||
		data["target"] == nil || data["unit"] == nil || data["name"] == nil || data["saved"] == nil {
		return false
	}
	delete(data, "password")
	r.Data, _ = json.Marshal(data)
	return true
}

// Load 读一个任务。
func Load(dir, id string) (*Record, error) {
	historyMu.Lock()
	defer historyMu.Unlock()
	r, err := load(dir, id)
	if err != nil {
		return nil, err
	}
	changed := scrubTaskData(r)
	if changed || isSensitiveTask(r) {
		p, _ := path(dir, id)
		fi, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if changed {
			err = writeRecord(dir, r, fi.ModTime())
		} else if _, ok := cachedSummary(dir, id, fi); !ok {
			// 上次可能在替换正文之后、更新缓存之前退出。
			err = cacheSummary(dir, fi, summaryOf(r, fi))
		}
		if err != nil {
			return nil, fmt.Errorf("更新任务历史脱敏记录失败：%w", err)
		}
	}
	return r, nil
}

func load(dir, id string) (*Record, error) {
	p, err := path(dir, id)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("没有这个任务记录（可能已经被清理）：%s", id)
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("任务记录损坏：%v", err)
	}
	if r.ID != id {
		return nil, errors.New("任务记录 ID 与文件名不一致")
	}
	return &r, nil
}

// List 列出任务（最近开始的在前）。读不了的文件跳过。
// interrupt 为 true 时（桌面版刚启动）：还标着进行中的任务改成中断——它们是上次桌面版关闭时没跑完的。
func List(dir string, interrupt bool) ([]Summary, error) {
	items, _, err := ListWithWarnings(dir, interrupt)
	return items, err
}

// ListWithWarnings 列出任务并返回摘要缓存清理期间遇到的异常提示（如权限或非预期子目录）。
func ListWithWarnings(dir string, interrupt bool) ([]Summary, []string, error) {
	historyMu.Lock()
	defer historyMu.Unlock()
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	out := []Summary{}
	validMain := map[string]bool{}
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !reID.MatchString(id) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if summary, ok := cachedSummary(dir, id, fi); ok && (!interrupt || summary.Status != Running) {
			validMain[id] = true
			out = append(out, summary)
			continue
		}
		r, err := load(dir, id)
		if err != nil || r.ID != id {
			_ = os.Remove(summaryFile(dir, id))
			out = append(out, Summary{ID: id, Title: "任务记录损坏", Status: Interrupted, Error: "无法读取任务记录，请检查历史文件 " + id + ".json", Bytes: fi.Size()})
			continue
		}
		validMain[id] = true
		changed := scrubTaskData(r)
		if interrupt && r.Status == Running {
			r.Status, r.EndedAt = Interrupted, fi.ModTime().UnixMilli() // 最后一次保存的时间
			if r.Error == "" {
				r.Error = InterruptedMsg
			}
			changed = true
		}
		if changed {
			if err := writeRecord(dir, r, fi.ModTime()); err != nil {
				return nil, nil, fmt.Errorf("更新任务历史 %s 失败：%w", id, err)
			}
			if fi2, err := os.Stat(filepath.Join(dir, e.Name())); err == nil {
				fi = fi2
			}
		}
		summary := summaryOf(r, fi)
		if !changed {
			if err := cacheSummary(dir, fi, summary); err != nil {
				return nil, nil, err
			}
		}
		out = append(out, summary)
	}
	summaryWarns := pruneSummaries(dir, validMain)
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt > out[j].StartedAt })
	return out, summaryWarns, nil
}

// Delete 删除几个任务，返回删掉几个（本来就没有的不算错）。
func Delete(dir string, ids ...string) (int, error) {
	historyMu.Lock()
	defer historyMu.Unlock()
	n := 0
	for _, id := range ids {
		p, err := path(dir, id)
		if err != nil {
			return n, err
		}
		if r, err := load(dir, id); err == nil && r.Status == Running {
			continue
		}
		err = os.Remove(p)
		if err == nil {
			_ = os.Remove(summaryFile(dir, id))
			n++
		} else if errors.Is(err, os.ErrNotExist) {
			// 主文件已被删除时仍需清理可能残留的孤立摘要缓存。
			_ = os.Remove(summaryFile(dir, id))
		} else {
			return n, err
		}
	}
	return n, nil
}

// UsageInfo 任务历史目录的实际占用与受保护文件构成。
type UsageInfo struct {
	Count        int   `json:"count"`
	Bytes        int64 `json:"bytes"`
	SummaryBytes int64 `json:"summaryBytes,omitempty"`
	RunningCount int   `json:"runningCount,omitempty"`
	CorruptCount int   `json:"corruptCount,omitempty"`
}

// Usage 任务记录一共几个、占多少字节（含 summaries 摘要缓存目录）。
func Usage(dir string) (count int, bytes int64) {
	u := UsageDetails(dir)
	return u.Count, u.Bytes
}

// UsageDetails 统计任务记录数量、总占用字节（含摘要缓存）以及运行中/损坏文件计数。
func UsageDetails(dir string) UsageInfo {
	historyMu.Lock()
	defer historyMu.Unlock()
	return usageDetailsLocked(dir)
}

func usageDetailsLocked(dir string) UsageInfo {
	var u UsageInfo
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		u.Count++
		u.Bytes += fi.Size()
		if !reID.MatchString(id) {
			u.CorruptCount++
			continue
		}
		switch classifyRecord(dir, id, fi) {
		case recordRunning:
			u.RunningCount++
		case recordCorrupt:
			u.CorruptCount++
		}
	}
	u.SummaryBytes = summaryBytes(dir)
	u.Bytes += u.SummaryBytes
	return u
}

// Clean 按设置清理：删掉 days 天前的，再从最旧的删起，直到总大小不超过 maxBytes、个数不超过 maxCount。
// 三个值为 0 时不按它清理；keep 是正在保存的任务，不删。按最后一次保存的时间算新旧。返回删掉的任务 ID。
func Clean(dir string, days int, maxBytes int64, maxCount int, keep string) []string {
	return CleanWithUsage(dir, days, maxBytes, maxCount, keep).Removed
}

type CleanResult struct {
	Removed         []string
	Bytes           int64
	SummaryBytes    int64
	RunningCount    int
	CorruptCount    int
	OverLimit       bool
	SummaryWarnings []string
}

// CleanWithUsage 按总占用（含运行中任务、损坏文件与摘要缓存）执行已结束任务的清理配额，同时保护运行中、keep 和损坏记录。
func CleanWithUsage(dir string, days int, maxBytes int64, maxCount int, keep string) CleanResult {
	historyMu.Lock()
	defer historyMu.Unlock()
	ents, _ := os.ReadDir(dir)
	type f struct {
		id   string
		mod  time.Time
		size int64
	}
	var files []f
	var used int64
	var runningCount, corruptCount int
	validMain := map[string]bool{}
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		used += fi.Size()
		if !reID.MatchString(id) {
			corruptCount++
			continue
		}
		switch classifyRecord(dir, id, fi) {
		case recordRunning:
			validMain[id] = true
			runningCount++
		case recordFinished:
			validMain[id] = true
			files = append(files, f{id, fi.ModTime(), fi.Size()})
		default:
			corruptCount++
			_ = os.Remove(summaryFile(dir, id))
		}
	}
	summaryWarnings := pruneSummaries(dir, validMain)
	sumBytes := summaryBytes(dir)
	used += sumBytes
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) }) // 最旧的在前
	count := len(files)
	removed := []string{}
	for _, x := range files {
		if keep != "" && x.id == keep {
			continue
		}
		old := days > 0 && time.Since(x.mod) > time.Duration(days)*24*time.Hour
		big := maxBytes > 0 && used > maxBytes
		many := maxCount > 0 && count > maxCount
		if !old && !big && !many {
			continue
		}
		sSize := summarySizeOf(dir, x.id)
		if os.Remove(filepath.Join(dir, x.id+".json")) == nil {
			if rerr := os.Remove(summaryFile(dir, x.id)); rerr == nil {
				sumBytes -= sSize
				used -= sSize
			} else if !os.IsNotExist(rerr) {
				summaryWarnings = append(summaryWarnings, x.id+".json")
			}
			removed = append(removed, x.id)
			used -= x.size
			count--
		}
	}
	if sumBytes < 0 {
		sumBytes = 0
	}
	if used < 0 {
		used = 0
	}
	// 若清理已结束任务后仍超出配额、且回收可重建的摘要缓存即可回到配额内，优先驱逐摘要缓存腾出空间（避免主正文已超限时反复抖动重建缓存）。
	if maxBytes > 0 && used > maxBytes && sumBytes > 0 && used-sumBytes <= maxBytes {
		freed, evictWarn := evictSummaries(dir)
		summaryWarnings = append(summaryWarnings, evictWarn...)
		sumBytes = max(0, sumBytes-freed)
		used = max(0, used-freed)
	}
	return CleanResult{
		Removed:         removed,
		Bytes:           used,
		SummaryBytes:    sumBytes,
		RunningCount:    runningCount,
		CorruptCount:    corruptCount,
		OverLimit:       maxBytes > 0 && used > maxBytes,
		SummaryWarnings: summaryWarnings,
	}
}

// CleanAll 只删除已经结束的任务，并顺带清理孤立与过期摘要缓存。
func CleanAll(dir string) int {
	ids, _ := CleanAllIDs(dir)
	return len(ids)
}

// CleanAllIDs 只删除已经结束的任务，返回实际删除的任务 ID 列表与摘要缓存清理告警。
func CleanAllIDs(dir string) ([]string, []string) {
	return CleanAllWithLimit(dir, 0)
}

// CleanAllWithLimit 删除所有已结束任务；若设置了 maxBytes 且仍超限、驱逐可重建摘要缓存可回到配额内，则一并驱逐摘要缓存。
func CleanAllWithLimit(dir string, maxBytes int64) ([]string, []string) {
	historyMu.Lock()
	defer historyMu.Unlock()
	ents, _ := os.ReadDir(dir)
	removed := []string{}
	validMain := map[string]bool{}
	var used int64
	var warnings []string
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if !reID.MatchString(id) {
			used += fi.Size()
			continue
		}
		kind := classifyRecord(dir, id, fi)
		if kind != recordFinished {
			used += fi.Size()
			if kind == recordRunning {
				validMain[id] = true
			}
			continue
		}
		if os.Remove(filepath.Join(dir, e.Name())) == nil {
			if rerr := os.Remove(summaryFile(dir, id)); rerr != nil && !os.IsNotExist(rerr) {
				warnings = append(warnings, id+".json")
			}
			removed = append(removed, id)
		} else {
			used += fi.Size()
			validMain[id] = true
		}
	}
	warnings = append(warnings, pruneSummaries(dir, validMain)...)
	if maxBytes > 0 {
		sumBytes := summaryBytes(dir)
		if used+sumBytes > maxBytes && sumBytes > 0 && used <= maxBytes {
			_, evictWarns := evictSummaries(dir)
			warnings = append(warnings, evictWarns...)
		}
	}
	return removed, warnings
}

// RelinkConfig 配置文件移动了：把 from 的任务改记成 to。返回改了几个。
func RelinkConfig(dir, from, to string) int {
	items, err := List(dir, false)
	if err != nil {
		return 0
	}
	n := 0
	for _, s := range items {
		if !samePath(s.Config, from) {
			continue
		}
		r, err := Load(dir, s.ID)
		if err != nil {
			continue
		}
		r.Config = to
		if Save(dir, r) == nil {
			n++
		}
	}
	return n
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	return a == b || (runtime.GOOS == "windows" && strings.EqualFold(a, b))
}
