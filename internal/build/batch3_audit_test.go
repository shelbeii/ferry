package build

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/config"
)

func TestPlanSupportsGitBuiltinsAndConfigDirInEach(t *testing.T) {
	dir := t.TempDir()
	// Initialize a tiny git repo inside dir so gitinfo.Read resolves commit/branch/short
	gitInit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("git unavailable (%v): %s", err, string(out))
		}
	}
	gitInit("init")
	gitInit("config", "user.email", "test@example.com")
	gitInit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitInit("add", "README.md")
	gitInit("commit", "-m", "initial")

	cfgPath := filepath.Join(dir, "ferry.yaml")
	yml := `
version: 1
project: demo
builds:
  all:
    command: "echo ${git.short} ${git.branch} ${each:mod_path}"
    env:
      GIT_COMMIT: "${git.commit}"
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: a1
    type: binary
    build: all
    vars:
      mod_path: "${configDir}/m1"
    artifact: { path: dist/a1 }
    service: { exec: ["${artifact}"] }
  - name: a2
    type: binary
    build: all
    vars:
      mod_path: "${configDir}/m2"
    artifact: { path: dist/a2 }
    service: { exec: ["${artifact}"] }
`
	if err := os.WriteFile(cfgPath, []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := Plan(f, f.Targets["prod"], f.Ordered())
	if err != nil {
		t.Fatalf("build.Plan failed: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(steps))
	}
	st := steps[0]
	wantEach := dir + "/m1," + dir + "/m2"
	if !strings.Contains(st.Command, wantEach) {
		t.Fatalf("expected ${each:mod_path} to expand ${configDir} (%q), got command=%q", wantEach, st.Command)
	}
	if strings.Contains(st.Command, "${git.") {
		t.Fatalf("expected git placeholders expanded, got command=%q", st.Command)
	}
	foundCommit := false
	for _, kv := range st.Env {
		if strings.HasPrefix(kv, "GIT_COMMIT=") && len(strings.TrimPrefix(kv, "GIT_COMMIT=")) >= 7 {
			foundCommit = true
		}
	}
	if !foundCommit {
		t.Fatalf("expected GIT_COMMIT env var expanded with real commit hash, got env=%v", st.Env)
	}
}
