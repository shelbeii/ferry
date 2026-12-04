package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateFromStdinLargeConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ferry.yaml")
	if err := os.WriteFile(cfgPath, []byte("version: 1\nproject: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 构造超过 40 KiB 的配置文本（超过 Windows 32KB 环境变量限制）
	var sb strings.Builder
	sb.WriteString("version: 1\nproject: large-demo\nvars:\n")
	pad := strings.Repeat("a", 80)
	for i := 0; i < 550; i++ {
		fmt.Fprintf(&sb, "  KEY_%04d: %s\n", i, pad)
	}
	sb.WriteString("targets:\n  prod:\n    host: 10.0.0.1\n    user: root\n    runAs: demo\n    root: /opt/demo\napps:\n  - name: api\n    type: binary\n    artifact:\n      path: api\n")
	payload := sb.String()
	if len(payload) < 40_000 {
		t.Fatalf("测试配置太小: %d", len(payload))
	}

	var out bytes.Buffer
	cio := &cliIO{
		ctx:    context.Background(),
		stdin:  strings.NewReader(payload),
		stdout: &out,
		stderr: &out,
		getenv: os.Getenv,
	}
	code := run([]string{"-c", cfgPath, "--json", "validate", "--from-stdin"}, cio)
	if code != 0 {
		t.Fatalf("validate --from-stdin 退出码=%d 输出=%s", code, out.String())
	}
	var res struct {
		OK   bool `json:"ok"`
		Data struct {
			Project string `json:"project"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &res); err != nil {
		t.Fatalf("解析 JSON 失败: %v (%s)", err, out.String())
	}
	if !res.OK || res.Data.Project != "large-demo" {
		t.Fatalf("校验结果不符: %+v", res)
	}
}
