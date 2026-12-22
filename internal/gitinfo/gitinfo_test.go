package gitinfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestReviewGitStatus(t *testing.T) {
	dir := t.TempDir()
	nonRepo := Read(dir)
	if nonRepo.Unverified == "" {
		t.Fatal("no repo")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	if !nonRepo.NotRepo || nonRepo.Unverified != "不在 Git 仓库中" {
		t.Fatalf("expected NotRepo=true for non-git dir, got %+v", nonRepo)
	}
	t.Run("non-English locale still detects NotRepo", func(t *testing.T) {
		t.Setenv("LANG", "zh_CN.UTF-8")
		t.Setenv("LC_ALL", "zh_CN.UTF-8")
		t.Setenv("LANGUAGE", "zh_CN:zh")
		locNonRepo := Read(dir)
		if !locNonRepo.NotRepo || locNonRepo.Unverified != "不在 Git 仓库中" {
			t.Fatalf("localized environment broke NotRepo detection: %+v", locNonRepo)
		}
	})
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
