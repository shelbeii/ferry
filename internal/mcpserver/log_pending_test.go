package mcpserver

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/flock"
)

func TestCallLogContention(t *testing.T) {
	if os.Getenv("FERRY_TEST_LOG_WRITER") == "child" {
		appdir.Reset()
		logLockWait = 45 * time.Millisecond
		for i := 1; i < 10; i += 2 {
			writeLog(callEntry{Time: time.Now(), Tool: fmt.Sprintf("t%d", i)})
		}
		return
	}
	logHome(t)
	original := logLockWait
	logLockWait = 50 * time.Millisecond
	defer func() { logLockWait = original }()
	unlock, err := flock.Lock(logLockFile(), time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCallLogContention$")
	cmd.Env = append(os.Environ(), "FERRY_TEST_LOG_WRITER=child")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	called := false
	if err := withLogLock(func() { called = true }); err == nil || called {
		t.Fatalf("锁不可用仍调用回调：%v", err)
	}
	for i := 0; i < 10; i += 2 {
		writeLog(callEntry{Time: time.Now(), Tool: fmt.Sprintf("t%d", i)})
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := TryCleanLog(0, 0, true); err == nil || !strings.Contains(err.Error(), "待合并 10 条") {
		t.Fatalf("清理应返回锁失败：%v", err)
	}
	if _, err := os.Stat(LogFile()); !os.IsNotExist(err) {
		t.Fatalf("主日志不应被改动：%v", err)
	}
	paths, err := pendingLogs()
	if err != nil || len(paths) != 10 {
		t.Fatalf("%v %v", paths, err)
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	unlock = nil
	page := Calls(CallFilter{}, 0, 20)
	if page.Err != nil || page.Merged != 10 || page.Total != 10 {
		t.Fatalf("合并失败：%+v", page)
	}
	if err := appdir.WriteFileAtomic(filepath.Join(pendingLogDir(), "replay.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	writeLog(callEntry{Time: time.Now(), Tool: "t10"})
	page = Calls(CallFilter{}, 0, 20)
	seen := map[string]int{}
	for _, e := range page.Items {
		seen[toolOf(e)]++
	}
	if page.Total != 11 || page.Err != nil {
		t.Fatal(page.Total, page.Err)
	}
	for i := range 11 {
		if seen[fmt.Sprintf("t%d", i)] != 1 {
			t.Fatal(seen)
		}
	}
	if paths, err := pendingLogs(); err != nil || len(paths) != 0 {
		t.Fatal(paths, err)
	}
}
