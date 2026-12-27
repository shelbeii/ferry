package agent

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBackupPathsLinuxFidelity(t *testing.T) {
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "shared")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(dir, 0755))
	first := filepath.Join(dir, "a")
	second := filepath.Join(dir, "b")
	must(os.WriteFile(first, []byte("one"), 0600))
	must(os.Link(first, second))
	must(os.Chmod(dir, os.ModeSetgid|os.ModeSticky|0770))
	stamp := time.Unix(1700000000, 123456789)
	must(os.Chtimes(dir, stamp, stamp))
	var buf bytes.Buffer
	if err := writePathsTar(&buf, []string{dir}); err != nil {
		t.Fatal(err)
	}
	if err := restorePathsTar(f.root, &buf, f, []string{dir}, os.Rename); err != nil {
		t.Fatal(err)
	}
	a, err := os.Stat(first)
	must(err)
	b, err := os.Stat(second)
	must(err)
	d, err := os.Stat(dir)
	must(err)
	if !os.SameFile(a, b) || d.Mode()&(os.ModeSetgid|os.ModeSticky) != os.ModeSetgid|os.ModeSticky || !d.ModTime().Equal(stamp) {
		t.Errorf("硬链接或目录元数据丢失 %v %v", d.Mode(), d.ModTime())
	}
}

func TestBackupPathsRejectExternalHardlink(t *testing.T) {
	f := newFake(t)
	base := t.TempDir()
	dir := filepath.Join(base, "shared")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "keep")
	if err := os.WriteFile(outside, []byte("intact"), 0600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, h := range []*tar.Header{
		{Name: ".ferry-paths", Typeflag: tar.TypeReg},
		{Name: filepath.Join(dir, "link"), Typeflag: tar.TypeLink, Linkname: outside},
	} {
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := restorePathsTar(f.root, &buf, f, []string{dir}, os.Rename); err == nil {
		t.Fatal("不应接受清单外的硬链接目标")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "intact" {
		t.Fatal(err, string(got))
	}
}
