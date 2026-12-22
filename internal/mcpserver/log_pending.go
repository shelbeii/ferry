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
	Corrupt    int
	Warning    string
}

func pendingLogDir() string { return filepath.Join(filepath.Dir(LogFile()), "pending") }

func pendingCorruptDir() string { return filepath.Join(pendingLogDir(), "corrupt") }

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

func corruptPendingCount() int {
	entries, err := os.ReadDir(pendingCorruptDir())
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if e.Type().IsRegular() {
			n++
		}
	}
	return n
}

func quarantinePendingLog(p string) error {
	dir := pendingCorruptDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	dst := filepath.Join(dir, fmt.Sprintf("%020d-%s", time.Now().UnixNano(), filepath.Base(p)))
	if err := os.Rename(p, dst); err == nil {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	if err := appdir.WriteFileAtomic(dst, raw, 0o600); err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

// 调用方已经持有文件锁。先原子替换主日志再删除此次快照内的暂存文件。
// 两步之间退出时，通过记录 ID 去重。同一操作的请求与结果有不同的记录 ID。
// 遇到损坏的暂存文件时将其移入 pending/corrupt/ 隔离，避免永久阻塞正常日志合并、读取与清理。
func mergePendingLogs() (int, int, error) {
	paths, err := pendingLogs()
	if err != nil || len(paths) == 0 {
		return 0, 0, err
	}
	b, err := os.ReadFile(LogFile())
	if err != nil && !os.IsNotExist(err) {
		return 0, 0, err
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
	quarantined := 0
	validPaths := make([]string, 0, len(paths))
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return 0, quarantined, err
		}
		var row callEntry
		if json.Unmarshal(raw, &row) != nil || row.RecordID == "" {
			if qerr := quarantinePendingLog(p); qerr != nil {
				return 0, quarantined, fmt.Errorf("暂存记录 %s 损坏且隔离失败：%w", filepath.Base(p), qerr)
			}
			quarantined++
			continue
		}
		var compact bytes.Buffer
		if json.Compact(&compact, raw) != nil {
			if qerr := quarantinePendingLog(p); qerr != nil {
				return 0, quarantined, fmt.Errorf("暂存记录 %s 格式异常且隔离失败：%w", filepath.Base(p), qerr)
			}
			quarantined++
			continue
		}
		validPaths = append(validPaths, p)
		if !seen[row.RecordID] {
			b = append(b, compact.Bytes()...)
			b = append(b, '\n')
			seen[row.RecordID] = true
			merged++
		}
	}
	if merged > 0 {
		os.Remove(LogFile() + ".idx")
		if err := appdir.WriteFileAtomic(LogFile(), b, 0600); err != nil {
			return 0, quarantined, err
		}
	}
	for _, p := range validPaths {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return merged, quarantined, err
		}
	}
	return merged, quarantined, nil
}
