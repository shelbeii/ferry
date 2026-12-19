package taskhist

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

type cachedTask struct {
	Version  int   `json:"version"`
	Modified int64 `json:"modified"`
	Summary
}

// v1 的 CSV 错误可能含有业务值。即使正文大小和时间完全匹配也必须重新脱敏。
const summaryVersion = 2

func summaryOf(r *Record, fi os.FileInfo) Summary {
	return Summary{ID: r.ID, Title: r.Title, Status: r.Status, StartedAt: r.StartedAt, EndedAt: r.EndedAt,
		Error: r.Error, Config: r.Config, Target: r.Target, InstallID: r.InstallID, Operation: r.Operation, Release: r.Release, Cancelled: r.Cancelled, Bytes: fi.Size()}
}
func summaryFile(dir, id string) string { return filepath.Join(dir, "summaries", id+".json") }

// 写缓存失败时下次可以从正文重建，但不能静默留下含业务值的旧 CSV 摘要。
func cacheSummary(dir string, fi os.FileInfo, s Summary) error {
	file := summaryFile(dir, s.ID)
	if isCSVImport(s.Operation, s.Title) {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("无法清理旧 CSV 任务摘要：%w", err)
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
func finished(dir, id string, fi os.FileInfo) bool {
	s, ok := cachedSummary(dir, id, fi)
	if !ok {
		r, err := load(dir, id)
		if err != nil || r.ID != id {
			return false
		}
		changed := scrubTaskData(r)
		s = summaryOf(r, fi)
		if !changed {
			cacheSummary(dir, fi, s)
		}
	}
	return s.Status == OK || s.Status == Failed || s.Status == Interrupted
}
