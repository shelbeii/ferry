package secret

import (
	"reflect"
	"testing"
)

// R32 (B223): NeedError.JSONDetail() 在 Config 为空时省略 "config"（向后兼容），
// 非空时输出 "config" 供跨项目同名目标精确路由 SecretDialog。
func TestR32NeedErrorJSONDetailOptionalConfig(t *testing.T) {
	plain := &NeedError{
		Kind:    KindPassword,
		Target:  "prod",
		Key:     "",
		Account: "password:prod",
		Env:     "FERRY_PASSWORD_PROD",
		Prompt:  "请输入密码",
	}
	gotPlain := plain.JSONDetail()
	if _, hasConfig := gotPlain["config"]; hasConfig {
		t.Fatalf("Config 为空时 JSONDetail 不应包含 config 字段：%v", gotPlain)
	}
	wantPlain := map[string]any{
		"kind":    "password-required",
		"target":  "prod",
		"key":     "",
		"env":     "FERRY_PASSWORD_PROD",
		"account": "password:prod",
		"prompt":  "请输入密码",
	}
	if !reflect.DeepEqual(gotPlain, wantPlain) {
		t.Fatalf("got=%v want=%v", gotPlain, wantPlain)
	}

	withCfg := &NeedError{
		Kind:     KindPassphrase,
		Target:   "prod",
		Key:      "/keys/id_ed25519",
		Account:  "passphrase:/keys/id_ed25519",
		Env:      "FERRY_KEY_PASSPHRASE",
		Rejected: true,
		Prompt:   "私钥密码不正确",
		Config:   "/work/projB/ferry.yaml",
	}
	gotWithCfg := withCfg.JSONDetail()
	wantWithCfg := map[string]any{
		"kind":    "passphrase-rejected",
		"target":  "prod",
		"key":     "/keys/id_ed25519",
		"env":     "FERRY_KEY_PASSPHRASE",
		"account": "passphrase:/keys/id_ed25519",
		"prompt":  "私钥密码不正确",
		"config":  "/work/projB/ferry.yaml",
	}
	if !reflect.DeepEqual(gotWithCfg, wantWithCfg) {
		t.Fatalf("got=%v want=%v", gotWithCfg, wantWithCfg)
	}
}
