package remote

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/sftp"
)

func TestDownloadRejectsChangedSourceAfterScan(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	writeEditFixture(t, c, "/file", strings.Repeat("0", 1048576))
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("ORIGINAL"), 0600); err != nil {
		t.Fatal(err)
	}
	var changed bool
	err := c.Files().DownloadTreeWithOverwrite(t.Context(), []string{"/file"}, dir, true, func(label string, d, total int64) {
		if strings.HasPrefix(label, "扫描完成") && !changed {
			changed = true
			writeEditFixture(t, c, "/file", "new")
		}
	})
	b, e := os.ReadFile(file)
	if !changed || err == nil || e != nil || string(b) != "ORIGINAL" {
		t.Fatalf("changed=%v err=%v read=%v size=%d", changed, err, e, len(b))
	}
}

func TestDownloadGrowthAndEmptyFiles(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	writeEditFixture(t, c, "/empty", "")
	writeEditFixture(t, c, "/growing", "a")
	dir := t.TempDir()
	dest := filepath.Join(dir, "growing")
	if err := os.WriteFile(dest, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	err := c.Files().DownloadTreeWithOverwrite(t.Context(), []string{"/empty", "/growing"}, dir, true, func(label string, _, _ int64) {
		if strings.HasPrefix(label, "扫描完成") {
			writeEditFixture(t, c, "/growing", "abc")
		}
	})
	if err == nil {
		t.Fatal("远端增长应阻止覆盖")
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "original" {
		t.Fatal(err, string(got))
	}
	if err := c.Files().DownloadTreeWithOverwrite(t.Context(), []string{"/empty"}, dir, true, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "empty")); err != nil || len(got) != 0 {
		t.Fatal(err, len(got))
	}
}

func TestDownloadRejectsTruncationInFlight(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	writeEditFixture(t, c, "/file", strings.Repeat("0", 4<<20))
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("ORIGINAL"), 0600); err != nil {
		t.Fatal(err)
	}
	var changed bool
	err := c.Files().DownloadTreeWithOverwrite(t.Context(), []string{"/file"}, dir, true, func(label string, d, total int64) {
		if d > 0 && d < total && !changed {
			changed = true
			if e := c.sftp.Truncate("/file", 0); e != nil {
				t.Error(e)
			}
		}
	})
	b, e := os.ReadFile(file)
	if !changed || err == nil || e != nil || string(b) != "ORIGINAL" {
		t.Fatalf("changed=%v err=%v read=%v size=%d", changed, err, e, len(b))
	}
}
