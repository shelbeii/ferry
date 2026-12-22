package taskhist

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type cachedTask struct {
	Version  int   `json:"version"`
	Modified int64 `json:"modified"`
	Summary
}

// v1/v2/v3/v4 的 CSV、SQL、迁移或 MCP db-exec（含旧单库标题「改数据库 …」）错误可能含有业务值或 SQL 字面量。即使正文大小和时间完全匹配也必须重新脱敏并刷新缓存。
const summaryVersion = 5

var summaryTempMaxAge = 5 * time.Minute

func summaryOf(r *Record, fi os.FileInfo) Summary {
	return Summary{ID: r.ID, Title: r.Title, Status: r.Status, StartedAt: r.StartedAt, EndedAt: r.EndedAt,
		Error: r.Error, Config: r.Config, Target: r.Target, InstallID: r.InstallID, Operation: r.Operation, Release: r.Release, Cancelled: r.Cancelled, Bytes: fi.Size()}
}
func summaryFile(dir, id string) string { return filepath.Join(dir, "summaries", id+".json") }

// 写缓存失败时下次可以从正文重建，但不能静默留下含业务值的旧敏感任务摘要。
func cacheSummary(dir string, fi os.FileInfo, s Summary) error {
	file := summaryFile(dir, s.ID)
	if isMCPDBExec(s.Operation, s.Title) || isCSVImport(s.Operation, s.Title) || isSQLImportMeta(s.Operation, s.Title) || isDBMigrateOrNative(s.Operation, s.Title) {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("无法清理旧敏感任务摘要：%w", err)
		}
	}
	if os.MkdirAll(filepath.Dir(file), 0700) != nil {
		return nil
	}
	data, err := json.Marshal(cachedTask{Version: summaryVersion, Modified: fi.ModTime().UnixNano(), Summary: s})
	if err != nil {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(file), "summary-*")
	if err != nil {
		return nil
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil && closeErr == nil {
		_ = os.Rename(f.Name(), file)
	}
	return nil
}
func cachedSummary(dir, id string, fi os.FileInfo) (Summary, bool) {
	var c cachedTask
	data, err := os.ReadFile(summaryFile(dir, id))
	if err != nil || json.Unmarshal(data, &c) != nil || c.ID != id || c.Version != summaryVersion || c.Modified != fi.ModTime().UnixNano() || c.Bytes != fi.Size() {
		return Summary{}, false
	}
	switch c.Status {
	case Running, OK, Failed, Interrupted:
		return c.Summary, true
	}
	return Summary{}, false
}

// pruneSummaries 清理孤立、损坏或旧版本的摘要缓存文件（不删除主任务正文与运行中任务），
// 返回无法清理的异常条目提示（例如非文件目录或权限阻断）。
func pruneSummaries(dir string, validMain map[string]bool) []string {
	sdir := filepath.Join(dir, "summaries")
	ents, err := os.ReadDir(sdir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return []string{"无法读取摘要缓存目录：" + err.Error()}
	}
	var failed []string
	for _, e := range ents {
		name := e.Name()
		full := filepath.Join(sdir, name)
		if e.IsDir() {
			failed = append(failed, name+"（非预期子目录）")
			continue
		}
		id, ok := strings.CutSuffix(name, ".json")
		if !ok {
			if strings.HasPrefix(name, "summary-") {
				if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) >= summaryTempMaxAge {
					if rerr := os.Remove(full); rerr != nil && !os.IsNotExist(rerr) {
						failed = append(failed, name)
					}
				}
			}
			continue
		}
		if validMain != nil && !validMain[id] {
			if rerr := os.Remove(full); rerr != nil && !os.IsNotExist(rerr) {
				failed = append(failed, name)
			}
			continue
		}
		var c cachedTask
		data, err := os.ReadFile(full)
		if err != nil || json.Unmarshal(data, &c) != nil || c.Version != summaryVersion || c.ID != id {
			if rerr := os.Remove(full); rerr != nil && !os.IsNotExist(rerr) {
				failed = append(failed, name)
			}
		}
	}
	return failed
}

// evictSummaries 驱逐所有可重建的摘要缓存（用于仍超限时优先腾出配额），返回释放字节数与删除失败项。
func evictSummaries(dir string) (int64, []string) {
	sdir := filepath.Join(dir, "summaries")
	ents, err := os.ReadDir(sdir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, []string{"无法读取摘要缓存目录：" + err.Error()}
	}
	var freed int64
	var failed []string
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		full := filepath.Join(sdir, e.Name())
		var sz int64
		if fi, err := e.Info(); err == nil {
			sz = fi.Size()
		}
		if rerr := os.Remove(full); rerr == nil {
			freed += sz
		} else if !os.IsNotExist(rerr) {
			failed = append(failed, e.Name())
		}
	}
	return freed, failed
}

func summaryBytes(dir string) int64 {
	ents, err := os.ReadDir(filepath.Join(dir, "summaries"))
	if err != nil {
		return 0
	}
	var sum int64
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if fi, err := e.Info(); err == nil {
			sum += fi.Size()
		}
	}
	return sum
}

func summarySizeOf(dir, id string) int64 {
	if fi, err := os.Stat(summaryFile(dir, id)); err == nil {
		return fi.Size()
	}
	return 0
}

type recordKind int

const (
	recordCorrupt recordKind = iota
	recordRunning
	recordFinished
)

// classifyRecord 只读分类单条任务记录，不产生任何写缓存副作用。
func classifyRecord(dir, id string, fi os.FileInfo) recordKind {
	s, ok := cachedSummary(dir, id, fi)
	if !ok {
		r, err := load(dir, id)
		if err != nil || r.ID != id {
			return recordCorrupt
		}
		s = summaryOf(r, fi)
	}
	switch s.Status {
	case Running:
		return recordRunning
	case OK, Failed, Interrupted:
		return recordFinished
	default:
		return recordCorrupt
	}
}
