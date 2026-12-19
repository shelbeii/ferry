package remote

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

func TestDownloadReviewNameCollisions(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	for _, p := range []string{"/one/tree", "/two/tree"} {
		if err := c.sftp.MkdirAll(p); err != nil {
			t.Fatal(err)
		}
	}
	for name, v := range map[string]string{"/one/a.txt": "one", "/two/a.txt": "two", "/two/A.txt": "three", "/one/tree/x": "X", "/two/tree/x": "Y"} {
		writeEditFixture(t, c, name, v)
	}
	dir := t.TempDir()
	inputs := []string{"/one/a.txt", "/two/a.txt", "/two/A.txt", "/one/tree", "/two/tree"}
	check := func() {
		for name, want := range map[string]string{"a.txt": "one", "a (2).txt": "two", "A (3).txt": "three", "tree/x": "X", "tree (2)/x": "Y"} {
			b, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || string(b) != want {
				t.Fatalf("%s=%q,%v", name, b, err)
			}
		}
	}
	if err := c.Files().DownloadTree(t.Context(), inputs, dir, nil); err != nil {
		t.Fatal(err)
	}
	check()
	if err := c.Files().DownloadTree(t.Context(), inputs, dir, nil); err == nil {
		t.Fatal("unexpected replacement")
	}
	if err := c.Files().DownloadTreeWithOverwrite(t.Context(), inputs, dir, true, nil); err != nil {
		t.Fatal(err)
	}
	check()
}
func TestDownloadReviewLateCreation(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	writeEditFixture(t, c, "/a", "incoming")
	dst := filepath.Join(t.TempDir(), "a")
	_, err := c.Files().downloadFile(context.Background(), "/a", dst, false, func(int64) {
		if err := os.WriteFile(dst, []byte("late"), 0600); err != nil {
			t.Fatal(err)
		}
	})
	b, e := os.ReadFile(dst)
	if err == nil || e != nil || string(b) != "late" {
		t.Fatalf("lost concurrent file %q: %v / %v", b, err, e)
	}
}

func TestReviewTreeStopDuringScan(t *testing.T) {
	c := editMemoryClient(t, sftp.InMemHandler())
	if err := c.sftp.MkdirAll("/src/sub"); err != nil {
		t.Fatal(err)
	}
	writeEditFixture(t, c, "/src/sub/a", "data")
	for _, upload := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		local := t.TempDir()
		var labels []string
		progress := func(label string, done, total int64) {
			labels = append(labels, label)
			if len(labels) == 2 {
				cancel()
			}
		}
		var err error
		if upload {
			err = c.Files().UploadTree(ctx, []string{local}, "/new", false, progress)
		} else {
			err = c.Files().DownloadTree(ctx, []string{"/src"}, local, progress)
		}
		cancel()
		if err != ErrCanceled || len(labels) != 2 {
			t.Fatalf("%v %v", labels, err)
		}
		if _, err := c.sftp.Stat("/new"); err == nil {
			t.Fatal("remote directory created")
		}
		if list, err := os.ReadDir(local); err != nil || len(list) != 0 {
			t.Fatalf("local changes %v %v", list, err)
		}
	}
}

func TestReviewCancelBlockedRemoteTree(t *testing.T) {
	handlers := sftp.InMemHandler()
	waiting, release := make(chan struct{}), make(chan struct{})
	handlers.FileList = sizeListHandler{FileLister: handlers.FileList, onList: func() { close(waiting); <-release }}
	c := editMemoryClient(t, handlers)
	if err := c.sftp.Mkdir("/tree"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	defer close(release)
	dst := t.TempDir()
	done := make(chan error, 1)
	go func() { done <- c.Files().DownloadTree(ctx, []string{"/tree"}, dst, nil) }()
	select {
	case <-waiting:
	case <-time.After(2 * time.Second):
		t.Fatal("no list request")
	}
	cancel()
	select {
	case err := <-done:
		if err != ErrCanceled {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting on blocked directory")
	}
	if list, err := os.ReadDir(dst); err != nil || len(list) != 0 {
		t.Fatal("created after cancellation")
	}
}
