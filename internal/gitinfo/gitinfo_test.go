package gitinfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestReviewGitStatus(t *testing.T) {
	dir := t.TempDir()
	if Read(dir).Unverified == "" {
		t.Fatal("no repo")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	for _, args := range [][]string{{"init"}, {"-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "test"}} {
		if _, err := git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte("ignore.txt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ignore.txt", "new.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if r := Read(dir); r.Dirty != (name == "new.txt") || r.Unverified != "" {
			t.Fatal(r)
		}
	}
	t.Setenv("PATH", "")
	if Read(dir).Unverified == "" {
		t.Fatal("git unavailable")
	}
}
