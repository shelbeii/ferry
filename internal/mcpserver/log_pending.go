package mcpserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/captain/ferry/internal/appdir"
)

var logLockWait = 3 * time.Second

type logStats struct {
	LockWaitMS int64
	Merged     int
	Pending    int
}

func pendingLogDir() string { return filepath.Join(filepath.Dir(LogFile()), "pending") }

func pendingLogs() ([]string, error) {
	dir := pendingLogDir()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			paths = append(paths, filepath.Join(dir, e.Name()))
		}
	}
	return paths, nil
}

// 调用方已经持有文件锁。先原子替换主日志再删除此次快照内的暂存文件。
// 两步之间退出时，通过记录 ID 去重。同一操作的请求与结果有不同的记录 ID。
func mergePendingLogs() (int, error) {
	paths, err := pendingLogs()
	if err != nil || len(paths) == 0 {
		return 0, err
	}
	b, err := os.ReadFile(LogFile())
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	seen := map[string]bool{}
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		var row struct {
			RecordID string `json:"recordId"`
		}
		if json.Unmarshal(line, &row) == nil && row.RecordID != "" {
			seen[row.RecordID] = true
		}
	}
	if len(b) > 0 && b[len(b)-1] != '\n' {
		b = append(b, '\n')
	}
	merged := 0
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			return 0, err
		}
		var row callEntry
		if json.Unmarshal(raw, &row) != nil || row.RecordID == "" {
			return 0, fmt.Errorf("暂存记录 %s 损坏，已保留原文件", filepath.Base(p))
		}
		if !seen[row.RecordID] {
			b = append(b, bytes.TrimSpace(raw)...)
			b = append(b, '\n')
			seen[row.RecordID] = true
			merged++
		}
	}
	if merged > 0 {
		os.Remove(LogFile() + ".idx")
		if err := appdir.WriteFileAtomic(LogFile(), b, 0600); err != nil {
			return 0, err
		}
	}
	for _, p := range paths {
		if err := os.Remove(p); err != nil {
			return merged, err
		}
	}
	return merged, nil
}
