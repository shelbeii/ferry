package ui

import (
	"bytes"
	"strings"
	"testing"
)

func TestConsoleScanProgress(t *testing.T) {
	for _, tty := range []bool{false, true} {
		var buf bytes.Buffer
		c := NewConsoleTo(&buf, false)
		c.tty = tty
		c.Progress("扫描中，已发现 0 项", 0, 0)
		c.Progress("扫描中，已发现 1 项", 0, 0)
		c.Progress("扫描完成，共 2 项", 0, 8)
		c.Progress("name", 8, 8)
		c.Progress("扫描中，已发现 0 项", 0, 0)
		c.Progress("扫描完成，共 0 项", 0, 0)
		c.OK("结束")
		text := buf.String()
		if strings.Count(text, "已发现 0 项") != 2 || !strings.Contains(text, "扫描完成，共 2 项") || !strings.Contains(text, "100%") || !strings.Contains(text, "扫描完成，共 0 项") || strings.Contains(text, "已发现 1 项") != tty || c.progress {
			t.Fatal(tty, text)
		}
	}
}
