package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
)

func TestLoadSaveDefaults(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	s, err := Load()
	if err != nil || s.Connect.TimeoutSec != 15 || s.UI.Theme != "system" || !s.UI.ConfirmClose || !s.UI.Glass || !s.UI.Particles || s.Logs.BuildLogDays != 30 {
		t.Fatalf("默认值：%+v %v", s, err)
	}
	if s.Connect.StatusMinutes != 1 {
		t.Fatalf("自动读取应用状态默认每分钟：%d", s.Connect.StatusMinutes)
	}
	if s.UI.GlassTransparency != DefaultGlassTransparency {
		t.Fatalf("玻璃透明度默认 90：%d", s.UI.GlassTransparency)
	}
	if s.UI.AIStreamEffect != DefaultAIStreamEffect || s.UI.OnboardingDone {
		t.Fatalf("AI 流式动效与首次引导默认值不对：%+v", s.UI)
	}
	if s.UI.TaskKeep != 50 || s.UI.TaskKeepDays != 30 || s.UI.TaskMaxMB != 100 || s.AI.KeepDays != 30 || s.AI.MaxMB != 200 {
		t.Fatalf("保留设置的默认值：%+v %+v", s.UI, s.AI)
	}
	// 没有 AI 模型时是空列表：桌面版直接读 models.length
	if b, _ := json.Marshal(s.AI); !strings.Contains(string(b), `"models":[]`) {
		t.Fatalf("models 应为 []：%s", b)
	}
	s.Build.Env = map[string]string{"JAVA_HOME": "/jdk", "PATH": "ignored"}
	s.Build.Path = []string{"/opt/maven/bin"}
	for _, theme := range []string{"light", "dark", "warm-paper", "warm-dusk", "dimmed-sage", "obsidian"} {
		s.UI.Theme = theme
		if err := Save(s); err != nil {
			t.Fatal(err)
		}
		gotTheme, err := Load()
		if err != nil || gotTheme.UI.Theme != theme {
			t.Fatalf("主题 %s 未保留：%+v %v", theme, gotTheme.UI.Theme, err)
		}
	}
	s.UI.Theme = "weird"
	if err := Save(s); err != nil {
		t.Fatal(err)
	}
	got, _ := Load()
	if got.UI.Theme != "system" || got.Build.Env["JAVA_HOME"] != "/jdk" {
		t.Fatalf("%+v", got)
	}
	env := strings.Join(got.BuildEnv(), "\n")
	if !strings.Contains(env, "JAVA_HOME=/jdk") || !strings.Contains(env, "PATH=/opt/maven/bin"+string(os.PathListSeparator)) || strings.Contains(env, "ignored") {
		t.Fatalf("构建环境：%s", env)
	}
}

// 自动读取应用状态的间隔：旧文件没有这一项按每分钟，负数是关闭，太大的收到 60
func TestStatusMinutes(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	for in, want := range map[string]int{`{}`: 1, `{"connect":{"statusMinutes":5}}`: 5, `{"connect":{"statusMinutes":-1}}`: StatusOff, `{"connect":{"statusMinutes":-7}}`: StatusOff, `{"connect":{"statusMinutes":600}}`: 60} {
		if err := os.WriteFile(appdir.SettingsFile(), []byte(in), 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := Load()
		if err != nil || s.Connect.StatusMinutes != want {
			t.Fatalf("%s → %d %v，应为 %d", in, s.Connect.StatusMinutes, err, want)
		}
	}
}

// 玻璃透明度：旧文件没有这一项按默认值，0 保留（最不透明），超出范围的收到 0～100
func TestGlassTransparency(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	for in, want := range map[string]int{`{}`: DefaultGlassTransparency, `{"ui":{"glassTransparency":0}}`: 0, `{"ui":{"glassTransparency":80}}`: 80, `{"ui":{"glassTransparency":-5}}`: 0, `{"ui":{"glassTransparency":300}}`: 100} {
		if err := os.WriteFile(appdir.SettingsFile(), []byte(in), 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := Load()
		if err != nil || s.UI.GlassTransparency != want {
			t.Fatalf("%s → %d %v，应为 %d", in, s.UI.GlassTransparency, err, want)
		}
	}
}

func TestCleanBuildLogs(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "build-old.log")
	recent := filepath.Join(dir, "build-new.log")
	other := filepath.Join(dir, "keep.txt")
	for _, p := range []string{old, recent, other} {
		os.WriteFile(p, nil, 0o644)
	}
	past := time.Now().AddDate(0, 0, -40)
	os.Chtimes(old, past, past)
	os.Chtimes(other, past, past)
	Defaults().CleanBuildLogs(dir)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("过期日志应删除")
	}
	for _, p := range []string{recent, other} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s 不应删除", p)
		}
	}
}

// 旧版本只有一个模型：转成模型列表里的一个，成为默认模型
func TestAIModelsMigrate(t *testing.T) {
	s := Settings{AI: AI{Provider: "openai", BaseURL: " https://api.deepseek.com/v1 ", Model: "deepseek-chat"}}
	s.normalize()
	if len(s.AI.Models) != 1 || s.AI.Default != LegacyModelID || s.AI.Provider != "" {
		t.Fatalf("迁移：%+v", s.AI)
	}
	m := s.AI.Models[0]
	if m.ID != LegacyModelID || m.Name != "deepseek-chat" || m.BaseURL != "https://api.deepseek.com/v1" || m.Provider != "openai" {
		t.Fatalf("模型：%+v", m)
	}
	// ID 重复或无效时重新编号；思考强度不认识的清空；默认模型不存在时用第一个
	s = Settings{AI: AI{Default: "nope", Models: []AIModel{
		{ID: "ds", Provider: "openai", Model: "deepseek-chat", Effort: "high"},
		{ID: "ds", Model: "claude-opus-5-5", Effort: "huge"},
		{ID: "Bad ID!", Name: "千问", Provider: "openai", Model: "qwen-plus"},
	}}}
	s.normalize()
	ids := []string{s.AI.Models[0].ID, s.AI.Models[1].ID, s.AI.Models[2].ID}
	if ids[0] != "ds" || ids[1] == "ds" || ids[2] == "" || s.AI.Default != "ds" {
		t.Fatalf("ID：%v 默认 %s", ids, s.AI.Default)
	}
	if s.AI.Models[1].Provider != "anthropic" || s.AI.Models[1].Effort != "" || s.AI.Models[0].Effort != "high" {
		t.Fatalf("%+v", s.AI.Models)
	}
	// 自己设置的思考档位：去掉不合规、重复、none；默认档位要是设置里有的
	s = Settings{AI: AI{Models: []AIModel{{ID: "a", Provider: "openai", Model: "deepseek-flash", Effort: "max", Levels: []AIEffort{
		{Label: " 关闭 ", Value: "off"}, {Label: "高", Value: "high"}, {Label: "", Value: "max"}, {Label: "x", Value: "high"},
		{Label: "不设置", Value: "none"}, {Label: "坏", Value: "a b"}, {Label: "空", Value: ""},
	}}, {ID: "b", Effort: "low", Levels: []AIEffort{{Label: "高", Value: "high"}}}}}}
	s.normalize()
	if got := s.AI.Models[0].Levels; len(got) != 3 || got[0] != (AIEffort{"关闭", "off"}) || got[2] != (AIEffort{"max", "max"}) || s.AI.Models[0].Effort != "max" {
		t.Fatalf("档位：%+v", s.AI.Models[0])
	}
	if s.AI.Models[1].Effort != "" || !s.AI.Models[1].ValidEffort("high") || s.AI.Models[1].ValidEffort("low") {
		t.Fatalf("档位外的默认值：%+v", s.AI.Models[1])
	}
	s = Settings{AI: AI{Default: "ds", Models: []AIModel{{ID: "ds", Provider: "openai", Model: "deepseek-chat", Effort: "high"}}}}
	s.normalize()
	if m, ok := s.AI.FindModel(""); !ok || m.ID != "ds" {
		t.Fatalf("默认模型：%+v", m)
	}
	if _, ok := s.AI.FindModel("missing"); ok {
		t.Fatal("没有的模型")
	}
}

func TestMCPConfirmSettings(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	// 默认值：在 Ferry 桌面端确认，命中高危强制回退桌面端
	s, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if s.MCP.ConfirmInClient() || s.MCP.AllowAllInClient() || s.MCP.FallbackTwoStep() || !s.MCP.DangerRequiresDesktop() || s.MCP.CardAutoResume() {
		t.Fatalf("默认 MCP 确认设置不对：%+v", s.MCP)
	}

	// 合法值保存与读取
	off := false
	s.MCP.AllowChanges = true
	s.MCP.ConfirmIn = "client"
	s.MCP.ClientConfirmScope = "all"
	s.MCP.ClientConfirmFallback = "two_step"
	s.MCP.ForceDesktopOnDanger = &off
	s.MCP.CardWaitMode = "auto_resume"
	if err := Save(s); err != nil {
		t.Fatal(err)
	}
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !got.MCP.ConfirmInClient() || !got.MCP.AllowAllInClient() || !got.MCP.FallbackTwoStep() || got.MCP.DangerRequiresDesktop() || !got.MCP.CardAutoResume() {
		t.Fatalf("保存后的 MCP 确认设置不对：%+v", got.MCP)
	}

	// 非法值被规范化回安全默认
	if err := os.WriteFile(appdir.SettingsFile(), []byte(`{"mcp":{"confirmIn":"bogus","clientConfirmScope":"weird","clientConfirmFallback":"magic","cardWaitMode":"invalid"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	norm, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if norm.MCP.ConfirmIn != "" || norm.MCP.ClientConfirmScope != "" || norm.MCP.ClientConfirmFallback != "" || norm.MCP.CardWaitMode != "" || !norm.MCP.DangerRequiresDesktop() {
		t.Fatalf("非法值未规范化：%+v", norm.MCP)
	}
}

func TestAIStreamEffectAndOnboarding(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	s, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if s.UI.AIStreamEffect != "laser" || s.UI.OnboardingDone {
		t.Fatalf("默认流式动效或首次引导状态不对：%+v", s.UI)
	}

	for _, eff := range []string{"laser", "arc", "ink-float", "decode", "none"} {
		s.UI.AIStreamEffect = eff
		s.UI.OnboardingDone = true
		if err := Save(s); err != nil {
			t.Fatal(err)
		}
		got, err := Load()
		if err != nil || got.UI.AIStreamEffect != eff || !got.UI.OnboardingDone {
			t.Fatalf("样式 %s 保存读取失败：%+v %v", eff, got.UI, err)
		}
	}

	// 旧配置文件缺省字段或非法值时自动回落默认（激光蚀刻）
	for _, raw := range []string{`{}`, `{"ui":{"aiStreamEffect":"unknown"}}`, `{"ui":{"aiStreamEffect":""}}`} {
		if err := os.WriteFile(appdir.SettingsFile(), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := Load()
		if err != nil || got.UI.AIStreamEffect != DefaultAIStreamEffect {
			t.Fatalf("%s 未回落默认：%q %v", raw, got.UI.AIStreamEffect, err)
		}
	}
}

func TestDeployParallelAndOnFailureSettings(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	s, err := Load()
	if err != nil || s.Deploy.Parallel || s.Deploy.OnFailure != "" {
		t.Fatalf("默认部署设置不对：%+v %v", s.Deploy, err)
	}
	for _, v := range []string{"stop", "rollback", "continue"} {
		s.Deploy.Parallel = true
		s.Deploy.OnFailure = v
		if err := Save(s); err != nil {
			t.Fatal(err)
		}
		got, err := Load()
		if err != nil || !got.Deploy.Parallel || got.Deploy.OnFailure != v {
			t.Fatalf("保存读取 %s 失败：%+v %v", v, got.Deploy, err)
		}
	}
	if err := os.WriteFile(appdir.SettingsFile(), []byte(`{"deploy":{"parallel":true,"onFailure":"bogus"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load()
	if err != nil || !got.Deploy.Parallel || got.Deploy.OnFailure != "" {
		t.Fatalf("非法 onFailure 应回落空值：%+v %v", got.Deploy, err)
	}
}
