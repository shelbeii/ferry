package ai

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestSummaryIndex(t *testing.T) {
	dir := t.TempDir()
	c := &Conversation{ID: NewID(), Messages: []Message{{Role: "user", Text: "求助"}}}
	if err := c.Save(dir); err != nil {
		t.Fatal(err)
	}
	p := summaryPath(dir, c.ID)
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p, []byte("broken"), 0600)
	list, err := List(dir)
	if err != nil || len(list) != 1 || list[0].Title != "求助" {
		t.Fatal(list, err)
	}
	if data, _ := os.ReadFile(p); !strings.Contains(string(data), "求助") {
		t.Fatal("summary not rebuilt")
	}
	if Clean(dir, 0, 1, "") != 1 {
		t.Fatal("clean")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("orphan summary")
	}
}
func BenchmarkSummaryList(b *testing.B) {
	for _, size := range []int{64 << 10, 256 << 10} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			dir := b.TempDir()
			for range 100 {
				c := &Conversation{ID: NewID(), Messages: []Message{{Role: "user", Text: "hello"}, {Role: "assistant", Text: strings.Repeat("x", size)}}}
				if err := c.Save(dir); err != nil {
					b.Fatal(err)
				}
			}
			for b.Loop() {
				if rows, err := List(dir); err != nil || len(rows) != 100 {
					b.Fatal(err)
				}
			}
		})
	}
}
