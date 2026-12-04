package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSpeedTestCLIFlagValidation(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "ferry.yaml")
	const yamlText = `version: 1
project: demo
targets:
  prod:
    host: 127.0.0.1
    runAs: app
apps:
  - name: api
    type: binary
    artifact: {path: api}
`
	if err := os.WriteFile(cfg, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}

	connCfg := filepath.Join(t.TempDir(), "connections.yaml")
	const connYAML = `version: 1
kind: connections
targets:
  c1:
    host: 127.0.0.1
`
	if err := os.WriteFile(connCfg, []byte(connYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"speedtest", "-c", cfg}, "用法：ferry speedtest"},
		{[]string{"speedtest", "-c", connCfg}, "用法：ferry speedtest"},
		{[]string{"speedtest", "prod", "-c", cfg, "--streams", "0"}, "1～32"},
		{[]string{"speedtest", "prod", "-c", cfg, "--streams", "64"}, "1～32"},
		{[]string{"speedtest", "prod", "-c", cfg, "--duration", "50ms"}, "200ms～15s"},
	} {
		out, code := runCLI(t, nil, append(tc.args, "--json")...)
		if code == 0 || !strings.Contains(out, tc.want) {
			t.Fatalf("%v 期望失败并包含 %q，实际 code=%d out=%s", tc.args, tc.want, code, out)
		}
	}
}
