package mcpserver

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/flock"
)

// callEntry 一次工具调用的记录（mcp/calls.jsonl）。
type callEntry struct {
	RecordID string          `json:"recordId,omitempty"`
	Time     time.Time       `json:"time"`
	Client   string          `json:"client,omitempty"` // 编程软件的名称和版本（它自己报的）
	Tool     string          `json:"tool"`
	Op       string          `json:"op,omitempty"`       // 改动的 id（结果那条和请求那条对得上）
	Decision string          `json:"decision,omitempty"` // 同意 / 拒绝 / 按授权自动同意
	Args     json.RawMessage `json:"args,omitempty"`
	OK       bool            `json:"ok"`
	Error    string          `json:"error,omitempty"`
	Ms       int64           `json:"ms"`
}

var (
	logMu     sync.Mutex
	lastClean time.Time // 这个进程上次按天数清理的时间
)

// LogFile 调用记录的位置。
func LogFile() string { return filepath.Join(appdir.SubDir("mcp"), "calls.jsonl") }

func logLockFile() string { return filepath.Join(filepath.Dir(LogFile()), "calls.lock") }

// withLogLock 进程内互斥 + 跨进程文件锁，避免多个 ferry mcp 与桌面端并发追加/清理 calls.jsonl 丢记录或 rename 冲突。
func withLogLock(fn func()) error {
	return lockedCalls(nil, fn)
}

func lockedCalls(stats *logStats, fn func()) error {
	start := time.Now()
	logMu.Lock()
	defer logMu.Unlock()
	unlock, err := flock.Lock(logLockFile(), logLockWait, nil)
	wait := time.Since(start).Milliseconds()
	if stats != nil {
		stats.LockWaitMS = wait
	}
	if err != nil {
		pending, _ := pendingLogs()
		if stats != nil {
			stats.Pending = len(pending)
		}
		return fmt.Errorf("调用记录锁不可用，等待 %d 毫秒，待合并 %d 条：%w", wait, len(pending), err)
	}
	defer unlock()
	n, quarantined, err := mergePendingLogs()
	if err != nil {
		return fmt.Errorf("合并调用记录失败：%w", err)
	}
	totalCorrupt := corruptPendingCount()
	if quarantined > 0 && stats == nil {
		fmt.Fprintf(os.Stderr, "已将 %d 条损坏的 MCP 暂存日志隔离至 %s\n", quarantined, pendingCorruptDir())
	}
	if stats != nil {
		stats.Merged = n
		stats.Corrupt = totalCorrupt
		if totalCorrupt > 0 {
			stats.Warning = fmt.Sprintf("已隔离 %d 条损坏的 MCP 暂存日志到 pending/corrupt/", totalCorrupt)
		}
	}
	fn()
	if stats != nil {
		queued, err := pendingLogs()
		if err != nil {
			return err
		}
		stats.Pending = len(queued)
	}
	return nil
}

func logLimitsLocked() (days int, maxBytes int64) {
	st, _ := loadSettingsCached()
	return st.MCP.LogKeepDays, int64(st.MCP.LogMaxMB) << 20
}

// oldLogFile 0.12.54 及以前超过 10 MB 时换下来的记录；清理时并回 calls.jsonl。
func oldLogFile() string { return filepath.Join(filepath.Dir(LogFile()), "calls.1.jsonl") }

func writeLog(e callEntry) {
	e.RecordID = rand.Text()
	b, err := json.Marshal(e)
	if err != nil {
		fmt.Fprintln(os.Stderr, "调用记录编码失败：", err)
		return
	}
	b = append(b, '\n')
	var appendErr error
	err = withLogLock(func() {
		p := LogFile()
		f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			appendErr = err
			return
		}
		_, appendErr = f.Write(b)
		if closeErr := f.Close(); appendErr == nil {
			appendErr = closeErr
		}
		if appendErr != nil {
			return
		}
		days, maxBytes := logLimitsLocked()
		fi, err := os.Stat(p)
		if (err == nil && maxBytes > 0 && fi.Size() > maxBytes) || time.Since(lastClean) > time.Hour {
			if _, err := cleanLocked(days, maxBytes); err != nil {
				fmt.Fprintln(os.Stderr, "调用记录清理失败：", err)
			}
		}
	})
	if err == nil {
		err = appendErr
	}
	if err == nil {
		return
	}
	// 不持锁时只发布独立文件，绝不修改主日志或另一个进程正在发布的文件。
	name := fmt.Sprintf("%020d-%s.json", time.Now().UnixNano(), e.RecordID)
	if saveErr := appdir.WriteFileAtomic(filepath.Join(pendingLogDir(), name), b, 0600); saveErr != nil {
		fmt.Fprintf(os.Stderr, "调用记录写入失败：%v，暂存失败：%v\n", err, saveErr)
	} else {
		fmt.Fprintf(os.Stderr, "调用记录已暂存，将在下次获取锁时合并：%v\n", err)
	}
}

// readLog 全部记录，旧的在前。
func readLog() ([][]byte, error) {
	var out [][]byte
	for _, p := range []string{oldLogFile(), LogFile()} {
		b, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		for _, l := range bytes.Split(b, []byte("\n")) {
			if l = bytes.TrimSpace(l); len(l) > 0 && json.Valid(l) {
				out = append(out, l)
			}
		}
	}
	return out, nil
}

// ResultTool 改动结果那条记录在筛选里的「工具」（记录里是「deploy（结果）」这样的动作名）。
const ResultTool = "（结果）"

// ClientConfirmTool 编程软件里确认那条记录在筛选里的「工具」。
const ClientConfirmTool = "（编程软件里确认）"

// changeTools 请求改动服务器的工具。
var changeTools = map[string]bool{
	"deploy": true, "app_control": true, "rollback": true, "software_control": true,
	"port_control": true, "firewall_enable": true, "ssh_disconnect": true,
	"backup_run": true, "backup_fetch": true, "run_job": true,
	"run_change_command": true, "write_file": true, "patch_file": true, "files_upload": true,
	"software_install": true, "software_upgrade": true, "software_restore": true,
	"software_backup": true, "software_config_edit": true, "save_software_template": true, "ask_secret": true,
	"db_execute": true, "redis_execute": true, "config_edit": true,
	"create_project": true, "confirm_change": true,
}

func toolKey(tool string) string {
	if strings.HasSuffix(tool, ResultTool) {
		return ResultTool
	}
	if strings.HasSuffix(tool, ClientConfirmTool) {
		return ClientConfirmTool
	}
	return tool
}

// CallFilter 筛选调用记录；零值 = 全部。
type CallFilter struct {
	Tools   []string  // 只看这些工具（ResultTool = 改动的结果）
	Client  string    // 编程软件（记录里的名称和版本）
	Channel string    // 确认渠道：desktop | mcp-app | elicitation | two-step
	Result  string    // ok = 只看成功，fail = 只看失败
	Changes bool      // 只看改动服务器的（请求和结果）
	Since   time.Time // 不早于
	Until   time.Time // 早于
	Keyword string    // 在参数、错误、编程软件、同意与否里找（不区分大小写）
}

func entryChannel(e *callEntry) string {
	if len(e.Args) > 0 {
		var a struct {
			Channel string `json:"channel"`
		}
		if json.Unmarshal(e.Args, &a) == nil && a.Channel != "" {
			return a.Channel
		}
	}
	// 兼容旧记录：带 Decision 的结果条目若未写 channel 字段，属于桌面端弹窗确认
	if e.Decision != "" && strings.HasSuffix(e.Tool, ResultTool) {
		return "desktop"
	}
	return ""
}

func (f CallFilter) match(e *callEntry) bool {
	key := toolKey(e.Tool)
	switch {
	case len(f.Tools) > 0 && !slices.Contains(f.Tools, key),
		f.Client != "" && e.Client != f.Client,
		f.Channel != "" && entryChannel(e) != f.Channel,
		f.Result == "ok" && !e.OK,
		f.Result == "fail" && e.OK,
		f.Changes && !changeTools[key] && e.Op == "",
		!f.Since.IsZero() && e.Time.Before(f.Since),
		!f.Until.IsZero() && !e.Time.Before(f.Until):
		return false
	}
	if kw := strings.ToLower(strings.TrimSpace(f.Keyword)); kw != "" {
		hay := strings.ToLower(string(e.Args) + "\n" + e.Error + "\n" + e.Client + "\n" + e.Decision + "\n" + e.Tool + "\n" + e.Op)
		return strings.Contains(hay, kw)
	}
	return true
}

// CallPage 一页调用记录。
type CallPage struct {
	logStats
	Err     error `json:"-"`
	Count   int
	Bytes   int64
	Items   []json.RawMessage `json:"items"`   // 新的在前
	Total   int               `json:"total"`   // 符合筛选的条数
	Clients []string          `json:"clients"` // 全部记录里出现过的编程软件（筛选下拉用）
	Tools   []string          `json:"tools"`   // 全部记录里出现过的工具
}

// Calls 符合筛选的调用记录，新的在前：跳过 offset 条后最多 limit 条。
func Calls(f CallFilter, offset, limit int) CallPage {
	page := CallPage{Items: []json.RawMessage{}, Clients: []string{}, Tools: []string{}}
	err := lockedCalls(&page.logStats, func() {
		clients, tools := map[string]bool{}, map[string]bool{}
		for _, path := range []string{LogFile(), oldLogFile()} {
			if page.Err = page.readSegment(path, f, offset, limit, clients, tools); page.Err != nil {
				return
			}
		}
	})
	if err != nil {
		page.Err = err
	}
	sort.Strings(page.Clients)
	sort.Strings(page.Tools)
	return page
}

// LogUsage 记录条数和占用的字节数。
func LogUsage() (count int, size int64) {
	page := Calls(CallFilter{}, 0, 0)
	return page.Count, page.Bytes
}

func CleanLog(days int, maxBytes int64) int {
	n, _ := TryCleanLog(days, maxBytes, false)
	return n
}

func CleanAllLog() int {
	n, _ := TryCleanLog(0, 0, true)
	return n
}

// TryCleanLog 主动清理时将锁冲突和写入错误反馈给桌面端，不把失败报告成删除零条。
func TryCleanLog(days int, maxBytes int64, all bool) (int, error) {
	var n int
	var opErr error
	err := withLogLock(func() {
		if !all {
			n, opErr = cleanLocked(days, maxBytes)
			return
		}
		var rows [][]byte
		rows, opErr = readLog()
		if opErr != nil {
			return
		}
		for _, p := range []string{LogFile(), oldLogFile(), LogFile() + ".idx", oldLogFile() + ".idx"} {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				opErr = err
				return
			}
		}
		if err := os.RemoveAll(pendingCorruptDir()); err != nil && !os.IsNotExist(err) {
			opErr = err
			return
		}
		n = len(rows)
	})
	if err != nil {
		return 0, err
	}
	return n, opErr
}

func cleanLocked(days int, maxBytes int64) (int, error) {
	all, err := readLog()
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().AddDate(0, 0, -days)
	keep := all[:0:0]
	var size int64
	for _, l := range all {
		var e struct {
			Time time.Time `json:"time"`
		}
		if json.Unmarshal(l, &e) == nil && days > 0 && e.Time.Before(cutoff) {
			continue
		}
		keep = append(keep, l)
		size += int64(len(l)) + 1
	}
	if maxBytes > 0 && size > maxBytes {
		for len(keep) > 0 && size > maxBytes*9/10 {
			size -= int64(len(keep[0])) + 1
			keep = keep[1:]
		}
	}
	if days > 0 {
		if ents, rerr := os.ReadDir(pendingCorruptDir()); rerr == nil {
			for _, e := range ents {
				if !e.Type().IsRegular() {
					continue
				}
				if fi, ierr := e.Info(); ierr == nil && fi.ModTime().Before(cutoff) {
					_ = os.Remove(filepath.Join(pendingCorruptDir(), e.Name()))
				}
			}
		}
	}
	_, oldErr := os.Stat(oldLogFile())
	if len(keep) == len(all) && os.IsNotExist(oldErr) {
		lastClean = time.Now()
		return 0, nil
	}
	var buf bytes.Buffer
	for _, l := range keep {
		buf.Write(l)
		buf.WriteByte('\n')
	}
	if err := appdir.WriteFileAtomic(LogFile(), buf.Bytes(), 0o600); err != nil {
		return 0, err
	}
	os.Remove(LogFile() + ".idx")
	os.Remove(oldLogFile() + ".idx")
	if err := os.Remove(oldLogFile()); err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	lastClean = time.Now()
	return len(all) - len(keep), nil
}
