package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/engine"
)

func TestBatch4CLIServeGuardsAndValueFlags(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	defer appdir.Reset()

	// P2-33: --image 与 --database 已在 valueFlags 注册
	if !valueFlags["image"] || !valueFlags["database"] {
		t.Fatal("valueFlags 必须包含 image 与 database")
	}

	// P0-14: 非 serve 直调 ai-exec 必须被拒
	cfg := filepath.Join(t.TempDir(), "ferry.yaml")
	_ = os.WriteFile(cfg, []byte("project: p\ntargets:\n  t:\n    host: 127.0.0.1\n    user: root\n    root: /opt/p\n    runAs: p\napps:\n  - name: a\n    type: static\n    artifact: {path: dist}\n"), 0o644)
	if out, code := runCLI(t, nil, "ai-exec", "-c", cfg, "t", "run_change_command", "--scope", "mcp:1", "--json"); code == 0 {
		t.Fatalf("非 serve 模式下 ai-exec 必须被拒绝：%s", out)
	}

	// P1-27: served 模式下拒绝 validate --from-stdin 与 create --spec -
	runServed := func(args ...string) (string, int) {
		var buf strings.Builder
		pool := engine.NewPool(0)
		defer pool.Close()
		code := run(args, &cliIO{ctx: context.Background(), stdout: &buf, stderr: &buf, getenv: os.Getenv, pool: pool, served: true})
		return buf.String(), code
	}
	if out, code := runServed("validate", "-c", cfg, "--from-stdin", "--json"); code == 0 || !strings.Contains(out, "from-env") {
		t.Fatalf("served 模式下 validate --from-stdin 必须拒绝：%d %s", code, out)
	}
	if out, code := runServed("create", "-c", filepath.Join(t.TempDir(), "new.yaml"), "--spec", "-", "--json"); code == 0 || !strings.Contains(out, "FERRY_CREATE_VALUE") {
		t.Fatalf("served 模式下 create --spec - 必须拒绝：%d %s", code, out)
	}

	// P2-32: LoadProbeContent 必须接受含 rollout 的项目配置
	probeYAML := []byte("version: 1\nproject: p\nrollout:\n  batch: 1\ntargets:\n  t:\n    host: 127.0.0.1\n    user: root\n    root: /opt/p\n    runAs: p\napps:\n  - name: a\n    type: static\n    artifact: {path: dist}\n")
	if _, err := config.LoadProbeContent(probeYAML, cfg); err != nil {
		t.Fatalf("LoadProbeContent 应忽略 rollout 字段：%v", err)
	}
}
