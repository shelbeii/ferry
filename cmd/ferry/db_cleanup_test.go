package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/dbx"
)

func TestDBCleanupCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	invoke := func(served bool, conn dbx.Conn, args ...string) map[string]any {
		t.Helper()
		input, _ := json.Marshal(conn)
		var out bytes.Buffer
		code := run(append([]string{"db"}, args...), &cliIO{ctx: t.Context(), stdout: &out, stderr: &out, served: served, getenv: func(k string) string {
			if k == "FERRY_DB_CONN" {
				return string(input)
			}
			return os.Getenv(k)
		}})
		var result map[string]any
		if code != 0 || json.Unmarshal(out.Bytes(), &result) != nil {
			t.Fatalf("%v: %d %s", args, code, out.String())
		}
		return result
	}
	local := dbx.Conn{Name: "local", Kind: dbx.SQLite, File: filepath.Join(home, "test.sqlite")}
	saved := invoke(true, local, "save")
	id, ok := saved["id"].(string)
	if !ok || id == "" || saved["pendingCount"] != float64(0) || saved["name"] != "local" {
		t.Fatal(saved)
	}
	if listed := invoke(false, local, "list"); listed["pendingCount"] != float64(0) {
		t.Fatal(listed)
	}
	if removed := invoke(true, local, "remove", id); removed["removed"] != id || removed["pendingCount"] != float64(0) {
		t.Fatal(removed)
	}
	if retry := invoke(false, local, "cleanup-credentials"); retry["pendingCount"] != float64(0) {
		t.Fatal(retry)
	}
}
