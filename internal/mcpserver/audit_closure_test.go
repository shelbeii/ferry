package mcpserver

import (
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/approve"
	"github.com/captain/ferry/internal/settings"
)

func TestAuditAllNonCoreActionsMappedAndBlockedWhenGroupDisabled(t *testing.T) {
	// 核心/免工具组映射的动作
	coreActions := map[string]bool{
		"deploy": true, "start": true, "stop": true, "restart": true, "rollback": true,
		"run-job": true, "secret": true,
	}
	for action := range actionNames {
		if coreActions[action] {
			continue
		}
		toolName, ok := actionToolName[action]
		if !ok {
			t.Fatalf("非核心动作 %q 缺少 actionToolName 映射，可能导致关闭工具组后 fail-open", action)
		}
		grp, inMap := toolGroupByName[toolName]
		if !inMap || grp == "" || grp == "core" {
			t.Fatalf("动作 %q 映射的工具 %q 未归属到非 core 工具组（实际：%q）", action, toolName, grp)
		}
		st := settings.Settings{
			MCP: settings.MCP{
				DisabledToolGroups: []string{grp},
			},
		}
		if reason := actionDisabledReason(st, action); reason == "" {
			t.Fatalf("禁用工具组 %q 后，动作 %q 未被 actionDisabledReason 拦截", grp, action)
		}
		// 同时验证 prepareRequestWithPool 在入口即拦截该动作
		t.Setenv("FERRY_HOME", t.TempDir())
		appdir.Reset()
		defer appdir.Reset()
		if err := settings.Save(st); err != nil {
			t.Fatal(err)
		}
		req := &approve.Request{Action: action}
		if err := prepareRequestWithPool(req, nil, nil, false); err == nil {
			t.Fatalf("禁用工具组 %q 后，prepareRequestWithPool 必须拒绝动作 %q", grp, action)
		}
	}
}

func TestAuditR3OverlappingProjectURIsDoNotPanic(t *testing.T) {
	if p, ok := parseProjectConfigURI("ferry://projects/config"); ok || p != "" {
		t.Fatalf("重叠前后缀 URI 必须返回 false 且不得 panic：p=%q ok=%v", p, ok)
	}
	if p, tg, ok := parseTargetStatusURI("ferry://projects/status"); ok || p != "" || tg != "" {
		t.Fatalf("重叠前后缀状态 URI 必须返回 false 且不得 panic：p=%q tg=%q ok=%v", p, tg, ok)
	}
	if p, ok := parseProjectConfigURI("ferry://projects/demo/config"); !ok || p != "demo" {
		t.Fatalf("合法配置 URI 应解析成功：p=%q ok=%v", p, ok)
	}
	if p, tg, ok := parseTargetStatusURI("ferry://projects/demo/prod/status"); !ok || p != "demo" || tg != "prod" {
		t.Fatalf("合法状态 URI 应解析成功：p=%q tg=%q ok=%v", p, tg, ok)
	}
}
