package mcpserver

import (
	"bytes"
	"fmt"
	"github.com/captain/ferry/internal/appdir"
	"os"
	"strings"
	"testing"
)

func TestCallIndexRebuildAndCleanup(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	p := LogFile()
	line := `{"tool":"status","client":"test","args":{"channel":"two-step","text":"needle"}}` + "\n"
	if err := os.WriteFile(p, []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	if got := Calls(CallFilter{Channel: "two-step"}, 0, 1); got.Total != 1 || len(got.Items) != 1 {
		t.Fatal(got)
	}
	if b, err := os.ReadFile(p + ".idx"); err != nil || bytes.Contains(b, []byte("needle")) {
		t.Fatal("index includes arguments or missing", err)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0600)
	f.WriteString(line)
	f.Close()
	if got := Calls(CallFilter{Keyword: "needle"}, 1, 1); got.Total != 2 || len(got.Items) != 1 {
		t.Fatal(got)
	}
	os.WriteFile(p+".idx", []byte("broken"), 0600)
	if got := Calls(CallFilter{}, 0, 1); got.Total != 2 {
		t.Fatal(got)
	}
	if CleanAllLog() != 2 {
		t.Fatal("clean")
	}
	if _, err := os.Stat(p + ".idx"); !os.IsNotExist(err) {
		t.Fatal("orphan index")
	}
}

func BenchmarkCallList(b *testing.B) {
	for _, size := range []int{4096, 16384} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			b.Setenv("FERRY_HOME", b.TempDir())
			appdir.Reset()
			b.Cleanup(appdir.Reset)
			line := `{"tool":"status","client":"test","args":{"text":"` + strings.Repeat("x", size) + `"}}` + "\n"
			if err := os.WriteFile(LogFile(), []byte(strings.Repeat(line, 1200)), 0600); err != nil {
				b.Fatal(err)
			}
			Calls(CallFilter{}, 0, 10)
			for b.Loop() {
				if page := Calls(CallFilter{}, 0, 10); page.Total != 1200 {
					b.Fatal(page.Err)
				}
			}
		})
	}
}
