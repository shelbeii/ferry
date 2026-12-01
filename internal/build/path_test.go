package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractMarkedPATH(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"clean", pathStartMarker + "/opt/homebrew/bin:/usr/bin" + pathEndMarker, "/opt/homebrew/bin:/usr/bin"},
		{"noisy login banner", "Last login: Mon\nwelcome!\n" + pathStartMarker + "/opt/homebrew/bin:/usr/local/bin:/usr/bin" + pathEndMarker + "\nbye", "/opt/homebrew/bin:/usr/local/bin:/usr/bin"},
		{"missing markers", "/usr/bin:/bin", ""},
		{"contains newline rejected", pathStartMarker + "/usr/bin\n/bin" + pathEndMarker, ""},
	}
	for _, tc := range cases {
		if got := extractMarkedPATH(tc.raw); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestMergePathList(t *testing.T) {
	got := mergePathList(":", false,
		"/opt/homebrew/bin:/usr/local/bin:/usr/bin",
		"/usr/bin:/bin:/usr/sbin:/sbin",
		"/opt/homebrew/bin/:/Users/a/.orbstack/bin",
	)
	want := "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin:/Users/a/.orbstack/bin"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	gotWin := mergePathList(";", true, `C:\Tools\bin;D:\Maven\bin`, `c:\tools\bin\;C:\Windows`)
	wantWin := `C:\Tools\bin;D:\Maven\bin;C:\Windows`
	if gotWin != wantWin {
		t.Fatalf("windows merge got %q, want %q", gotWin, wantWin)
	}
}

func TestDarwinFallbackDirsAndExisting(t *testing.T) {
	dirs := DarwinFallbackDirs("/Users/alice")
	joined := strings.Join(dirs, "\n")
	for _, want := range []string{
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/Applications/Docker.app/Contents/Resources/bin",
		filepath.Join("/Users/alice", ".orbstack", "bin"),
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("DarwinFallbackDirs 缺少 %s", want)
		}
	}

	tmp := t.TempDir()
	existDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(existDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fileNotDir := filepath.Join(tmp, "notadir")
	if err := os.WriteFile(fileNotDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := ExistingDirs([]string{existDir, fileNotDir, filepath.Join(tmp, "missing")})
	if len(got) != 1 || got[0] != existDir {
		t.Fatalf("ExistingDirs = %v, want [%s]", got, existDir)
	}
}
