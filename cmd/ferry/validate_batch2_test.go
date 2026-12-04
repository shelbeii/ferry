package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
)

func TestValidateCLIWarningsStrictAndLocal(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	defer appdir.Reset()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ferry.yaml")
	yml := `
version: 1
project: valdemo
vars:
  db_host: ""
targets:
  prod:
    host: 10.0.0.1
    user: root
    runAs: app
    root: /opt/demo
apps:
  - name: api
    type: binary
    artifact: { path: dist/api }
    service:
      exec: ["${artifact}"]
      preflight:
        dependencies:
          - name: mysql
            protocol: tcp
            address: "${db_host}:3306"
      env:
        EXT: "${env:FERRY_CLI_TEST_UNSET_ENV_777}"
`
	if err := os.WriteFile(cfgPath, []byte(yml), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Default validate: warnings returned in JSON, exit code 0
	out, code := runCLI(t, nil, "validate", "-c", cfgPath, "--json")
	if code != 0 {
		t.Fatalf("expected exit 0 with warnings, got %d: %s", code, out)
	}
	var res struct {
		OK   bool `json:"ok"`
		Data struct {
			Warnings []config.Warning `json:"warnings"`
		} `json:"data"`
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(line, `"kind":"result"`) {
			if err := json.Unmarshal([]byte(line), &res); err != nil {
				t.Fatalf("unmarshal result: %v (%s)", err, line)
			}
		}
	}
	if !res.OK || len(res.Data.Warnings) == 0 {
		t.Fatalf("expected ok=true with warnings in JSON result, got: %s", out)
	}

	// 2. --strict promotes spec warnings to errors (exit 1)
	outStrict, codeStrict := runCLI(t, nil, "validate", "-c", cfgPath, "--strict", "--json")
	if codeStrict == 0 {
		t.Fatalf("expected --strict to fail on unresolved env/placeholder vars, got: %s", outStrict)
	}

	// 3. Undefined var (not declared in vars) is always a hard error even without --strict
	ymlTypo := strings.Replace(yml, "${db_host}", "${undefined_typo}", 1)
	outTypo, codeTypo := runCLI(t, map[string]string{"FERRY_CONFIG_CONTENT": ymlTypo},
		"validate", "-c", cfgPath, "--from-env", "--json")
	if codeTypo == 0 || !strings.Contains(outTypo, "undefined_typo") {
		t.Fatalf("expected hard error for undefined var via --from-env, got %d: %s", codeTypo, outTypo)
	}

	// 4. --from-env applies local.json vars so placeholder resolved by local.json passes --strict
	f, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.WriteLocal(f, &config.Local{
		Vars: map[string]string{"db_host": "10.0.0.8"},
	}); err != nil {
		t.Fatal(err)
	}
	ymlLocalOnly := strings.Replace(yml, `EXT: "${env:FERRY_CLI_TEST_UNSET_ENV_777}"`, `EXT: "ok"`, 1)
	outLocal, codeLocal := runCLI(t, map[string]string{"FERRY_CONFIG_CONTENT": ymlLocalOnly},
		"validate", "-c", cfgPath, "--from-env", "--strict", "--json")
	if codeLocal != 0 {
		t.Fatalf("expected --from-env to load local.json vars and pass --strict, got %d: %s", codeLocal, outLocal)
	}
}
