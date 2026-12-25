package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseJournalCursorStripsCursorAndMetadata(t *testing.T) {
	raw := strings.Join([]string{
		"-- Logs begin at Mon 2026-12-01 00:00:00 UTC. --",
		"2026-12-25T10:00:01+0800 host svc[1]: line 1",
		"2026-12-25T10:00:02+0800 host svc[1]: line 2",
		"-- cursor: s=abc123;i=42;b=def;m=100;t=200;x=300",
	}, "\n") + "\n"
	lines, cursor := parseJournalCursor(raw)
	if cursor != "s=abc123;i=42;b=def;m=100;t=200;x=300" {
		t.Fatalf("cursor = %q", cursor)
	}
	if len(lines) != 2 || lines[0] != "2026-12-25T10:00:01+0800 host svc[1]: line 1" || lines[1] != "2026-12-25T10:00:02+0800 host svc[1]: line 2" {
		t.Fatalf("lines = %#v", lines)
	}

	emptyLines, emptyCursor := parseJournalCursor("-- No entries --\n")
	if len(emptyLines) != 0 || emptyCursor != "" {
		t.Fatalf("空日志解析异常：lines=%#v cursor=%q", emptyLines, emptyCursor)
	}
}

func TestWhoProbeCollectPreservesListenAndEstabRows(t *testing.T) {
	proc := t.TempDir()
	pts := t.TempDir()
	os.WriteFile(filepath.Join(proc, "stat"), []byte("btime 1000\n"), 0o644)
	addProc := func(pid, ppid int, cmd string) {
		dir := filepath.Join(proc, fmt.Sprint(pid))
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.ReplaceAll(cmd, " ", "\x00")+"\x00"), 0o644)
		fields := make([]string, 20)
		fields[0] = "S"
		fields[1] = fmt.Sprint(ppid)
		for i := 2; i < 20; i++ {
			fields[i] = "0"
		}
		os.WriteFile(filepath.Join(dir, "stat"), []byte(fmt.Sprintf("%d (proc) %s\n", pid, strings.Join(fields, " "))), 0o644)
	}
	addProc(900, 1, "/usr/sbin/sshd -D")
	addProc(1200, 900, "sshd: root@notty")

	p := &whoProbe{
		proc: proc,
		pts:  pts,
		self: 9999,
		now:  func() time.Time { return time.Unix(2000, 0) },
		run: func(cmd string, _ time.Duration) (string, error) {
			if strings.HasPrefix(cmd, "ss -") {
				return "ESTAB 0 0 10.0.0.2:22 1.2.3.4:50003 users:((\"sshd\",pid=1200,fd=3))\n" +
					"LISTEN 0 128 127.0.0.1:9000 0.0.0.0:* users:((\"sshd\",pid=1200,fd=7))\n", nil
			}
			return "", nil
		},
	}
	got := strings.Join(p.collect(), "\n")
	if !strings.Contains(got, `ESTAB 0 0 10.0.0.2:22 1.2.3.4:50003`) {
		t.Fatalf("应保留 ESTAB 行：\n%s", got)
	}
	if !strings.Contains(got, `LISTEN 0 128 127.0.0.1:9000`) {
		t.Fatalf("应保留反向转发 LISTEN 行：\n%s", got)
	}
}
