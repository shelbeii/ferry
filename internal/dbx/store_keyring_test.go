package dbx

import (
	"errors"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/appdir"
	"github.com/zalando/go-keyring"
)

func TestSaveAndRemoveWithoutKeyringWhenSavePasswordDisabled(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	keyring.MockInitWithError(errors.New("The name org.freedesktop.secrets was not provided by any .service files"))
	t.Cleanup(keyring.MockInit)

	// 新建不记住密码、无 AI 账号的连接：不得访问系统凭据库
	saved, err := Save(Conn{
		Name:         "headless-pg",
		Kind:         Postgres,
		Host:         "127.0.0.1",
		Port:         5432,
		User:         "postgres",
		Database:     "opsdb",
		SavePassword: false,
	}, nil, nil)
	if err != nil {
		t.Fatalf("无系统凭据库时新建 SavePassword=false 连接失败：%v", err)
	}

	// 编辑保持 SavePassword=false 且无 AI 账号：同样不应访问凭据库
	saved.Database = "opsdb2"
	updated, err := Save(*saved, nil, nil)
	if err != nil {
		t.Fatalf("无系统凭据库时更新 SavePassword=false 连接失败：%v", err)
	}
	if updated.Database != "opsdb2" {
		t.Fatalf("更新未落盘：got %q", updated.Database)
	}

	// 显式开启 SavePassword 并提供密码时，仍必须把系统凭据库错误清晰暴露给调用方
	pw := "secret-pw"
	wantSave := *updated
	wantSave.SavePassword = true
	if _, err := Save(wantSave, &pw, nil); err == nil || !strings.Contains(err.Error(), "org.freedesktop.secrets") {
		t.Fatalf("开启 SavePassword 写入凭据库失败应报错，实际：%v", err)
	}

	// 删除原本未保存密码的连接：不得因删除不存在的凭据而报错
	if err := Remove(updated.ID); err != nil {
		t.Fatalf("无系统凭据库时删除 SavePassword=false 连接失败：%v", err)
	}
}
