package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/engine"
)

func TestSavedTunnelRelativeFilter(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("FERRY_HOME", dir)
	appdir.Reset()
	defer appdir.Reset()
	path := filepath.Join(dir, "ferry.yaml")
	if err := os.WriteFile(path, []byte("version: 1\nproject: demo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out, code := runCLI(t, nil, "forward", "saved", "save", "--target", "prod", "--port", "5432", "-c", "ferry.yaml", "--json")
	if code != 0 {
		t.Fatal(out)
	}
	check := func(p string, want int) {
		t.Helper()
		out, code = runCLI(t, nil, "forward", "saved", "list", "-c", p, "--json")
		var list []engine.SavedTunnel
		extractJSONResultData(t, out, &list)
		if code != 0 || len(list) != want {
			t.Fatalf("filter=%q: %s", p, out)
		}
	}
	for _, p := range []string{path, "ferry.yaml", "./ferry.yaml"} {
		check(p, 1)
	}
	if runtime.GOOS == "windows" {
		check("FERRY.YAML", 1)
	}
	if err := os.Mkdir("sub", 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir("sub")
	check("ferry.yaml", 0)
	check("../ferry.yaml", 1)
	check(path, 1)
	if runtime.GOOS != "windows" {
		link := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		check(filepath.Join(link, "ferry.yaml"), 1)
	}
}

func TestMoveConfigRejectsTunnelCollisionBeforeMoving(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FERRY_HOME", dir)
	appdir.Reset()
	defer appdir.Reset()
	src, dst := filepath.Join(dir, "ferry.yaml"), filepath.Join(dir, "moved.yaml")
	const data = "version: 1\nproject: demo\ntargets:\n  prod: {host: example.org, user: dev, runAs: svc}\napps:\n  - {name: demo, type: binary, artifact: {path: app}}\n"
	if err := os.WriteFile(src, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{src, dst} {
		if _, err := engine.SaveTunnelPreset(engine.SavedTunnel{Target: "prod", Port: 5432, Config: path}); err != nil {
			t.Fatal(err)
		}
	}
	out, code := runCLI(t, nil, "move-config", dst, "-c", src, "--json")
	if code == 0 || !strings.Contains(out, "相同路由") {
		t.Fatal(code, out)
	}
	if got, err := os.ReadFile(src); err != nil || string(got) != data {
		t.Fatal("源配置被改动", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("不应生成目标配置", err)
	}
	for _, path := range []string{src, dst} {
		if list, err := engine.ListSavedTunnels(path, ""); err != nil || len(list) != 1 {
			t.Fatal(err, list)
		}
	}
}

func TestMoveConfigReportsTunnelWriteFailure(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows rename behavior")
	}
	dir := t.TempDir()
	t.Setenv("FERRY_HOME", dir)
	appdir.Reset()
	defer appdir.Reset()
	path := filepath.Join(dir, "ferry.yaml")
	if err := os.WriteFile(path, []byte("version: 1\nproject: demo\ntargets:\n  prod: {host: example.org, user: dev, runAs: svc}\napps:\n  - {name: demo, type: binary, artifact: {path: app}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := engine.SaveTunnelPreset(engine.SavedTunnel{Target: "prod", Port: 5432, Config: path})
	if err != nil {
		t.Fatal(err)
	}
	fp, err := os.Open(appdir.Path("tunnels.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer fp.Close()
	out, code := runCLI(t, nil, "move-config", filepath.Join(dir, "moved.yaml"), "-c", path, "--json")
	if code == 0 || !strings.Contains(out, "隧道规则") {
		t.Fatal(code, out)
	}
	list, err := engine.ListSavedTunnels("", "")
	if err != nil || len(list) != 1 {
		t.Fatal(err, list)
	}
	if list[0].Config != path {
		t.Fatal(list)
	}
	if err := fp.Close(); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir, "moved.yaml")
	for _, want := range []int{1, 0} {
		n, err := engine.RelinkSavedTunnels(path, moved)
		if err != nil || n != want {
			t.Fatal(n, err)
		}
		list, err := engine.ListSavedTunnels(moved, "")
		if err != nil || len(list) != 1 || list[0].Config != moved {
			t.Fatal(err, list)
		}
	}
}
