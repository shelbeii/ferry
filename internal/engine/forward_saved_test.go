package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
)

func setupSavedTunnelHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("FERRY_HOME", dir)
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	return dir
}

func TestSavedTunnelsCRUDValidationAndDedup(t *testing.T) {
	home := setupSavedTunnelHome(t)
	cfgA := filepath.Join(home, "proj-a", "ferry.yaml")
	cfgB := filepath.Join(home, "connections.yaml")

	// 初始为空
	list, err := ListSavedTunnels("", "")
	if err != nil {
		t.Fatalf("ListSavedTunnels: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("期望初始为空，实际 %d", len(list))
	}

	// 保存 4 种形态：local(host)、local(container)、reverse、socks
	mysql, err := SaveTunnelPreset(SavedTunnel{
		Name:      "测试库 MySQL",
		Config:    cfgA,
		Target:    "staging",
		Kind:      "local",
		Port:      3306,
		LocalPort: 13306,
		AutoStart: true,
	})
	if err != nil {
		t.Fatalf("保存 MySQL 规则失败：%v", err)
	}
	if !strings.HasPrefix(mysql.ID, "st-") || mysql.Host != "127.0.0.1" || mysql.CreatedAt == "" {
		t.Fatalf("归一化异常：%+v", mysql)
	}

	redis, err := SaveTunnelPreset(SavedTunnel{
		Name:      "容器 Redis",
		Config:    cfgA,
		Target:    "staging",
		Kind:      "local",
		Container: "redis-main",
		Port:      6379,
		LocalPort: 16379,
	})
	if err != nil {
		t.Fatalf("保存容器规则失败：%v", err)
	}
	if redis.Host != "" || redis.Container != "redis-main" {
		t.Fatalf("容器规则字段异常：%+v", redis)
	}

	rev, err := SaveTunnelPreset(SavedTunnel{
		Name:      "本地回调",
		Config:    cfgB,
		Target:    "dev-box",
		Kind:      "reverse",
		Port:      9000,
		LocalAddr: "127.0.0.1:3000",
	})
	if err != nil {
		t.Fatalf("保存反向转发规则失败：%v", err)
	}
	if rev.Host != "127.0.0.1" {
		t.Fatalf("反向转发默认 Host 应为 127.0.0.1：%+v", rev)
	}

	socks, err := SaveTunnelPreset(SavedTunnel{
		Name:      "内网代理",
		Config:    cfgB,
		Target:    "dev-box",
		Kind:      "socks",
		LocalPort: 1080,
		AutoStart: true,
	})
	if err != nil {
		t.Fatalf("保存 SOCKS5 规则失败：%v", err)
	}

	// 同服务器完全重复规则应拒绝
	if _, err := SaveTunnelPreset(SavedTunnel{
		Name:      "重复 MySQL",
		Config:    cfgA,
		Target:    "staging",
		Kind:      "local",
		Host:      "127.0.0.1",
		Port:      3306,
		LocalPort: 13306,
	}); err == nil {
		t.Fatal("同服务器完全相同的规则应被拒绝重复保存")
	}

	// 不同服务器允许使用相同的本机端口（用户不会同时开启或自行切换）
	otherServer, err := SaveTunnelPreset(SavedTunnel{
		Name:      "另一台 MySQL",
		Config:    cfgB,
		Target:    "dev-box",
		Kind:      "local",
		Port:      3306,
		LocalPort: 13306,
	})
	if err != nil {
		t.Fatalf("不同服务器使用相同本机端口应允许保存：%v", err)
	}

	// 编辑保留 ID 和 CreatedAt
	updated, err := SaveTunnelPreset(SavedTunnel{
		ID:        mysql.ID,
		Name:      "测试库 MySQL 主库",
		Config:    cfgA,
		Target:    "staging",
		Kind:      "local",
		Port:      3306,
		LocalPort: 23306,
		AutoStart: false,
	})
	if err != nil {
		t.Fatalf("更新规则失败：%v", err)
	}
	if updated.ID != mysql.ID || updated.CreatedAt != mysql.CreatedAt || updated.LocalPort != 23306 || updated.AutoStart {
		t.Fatalf("更新字段不符：%+v", updated)
	}

	// 按配置和目标过滤
	aList, err := ListSavedTunnels(cfgA, "staging")
	if err != nil || len(aList) != 2 {
		t.Fatalf("按服务器过滤数量不对：len=%d err=%v", len(aList), err)
	}
	bList, err := ListSavedTunnels(cfgB, "dev-box")
	if err != nil || len(bList) != 3 {
		t.Fatalf("按独立连接过滤数量不对：len=%d err=%v", len(bList), err)
	}

	// 按 ID 和名称查找
	gotByID, err := GetSavedTunnel(socks.ID)
	if err != nil || gotByID.Name != "内网代理" {
		t.Fatalf("GetSavedTunnel by ID: %+v %v", gotByID, err)
	}
	gotByName, err := GetSavedTunnel("容器 Redis")
	if err != nil || gotByName.ID != redis.ID {
		t.Fatalf("GetSavedTunnel by Name: %+v %v", gotByName, err)
	}

	// ToForwardSpec 必须启用 Persistent 并绑定 PresetID
	spec := gotByName.ToForwardSpec()
	if !spec.Persistent || spec.PresetID != redis.ID || spec.Container != "redis-main" || spec.LocalPort != 16379 {
		t.Fatalf("ToForwardSpec 不符合预期：%+v", spec)
	}

	// 校验非法参数
	for _, bad := range []SavedTunnel{
		{Config: "", Target: "a", Kind: "local", Port: 3306},
		{Config: cfgA, Target: "", Kind: "local", Port: 3306},
		{Config: cfgA, Target: "a", Kind: "local", Port: 0},
		{Config: cfgA, Target: "a", Kind: "local", Port: 3306, LocalPort: 70000},
		{Config: cfgA, Target: "a", Kind: "local", Host: "10.0.0.1", Container: "redis", Port: 6379},
		{Config: cfgA, Target: "a", Kind: "local", Container: "bad;name", Port: 6379},
		{Config: cfgA, Target: "a", Kind: "reverse", Port: 9000, LocalAddr: "not-a-hostport"},
		{Config: cfgA, Target: "a", Kind: "reverse", Port: 9000, LocalAddr: "127.0.0.1:99999"},
		{Config: cfgA, Target: "a", Kind: "unknown", Port: 80},
	} {
		if _, err := NormalizeSavedTunnel(bad); err == nil {
			t.Errorf("非法配置 %+v 应校验失败", bad)
		}
	}

	// 删除单条
	removed, err := RemoveSavedTunnel(otherServer.ID)
	if err != nil || !removed {
		t.Fatalf("RemoveSavedTunnel: removed=%v err=%v", removed, err)
	}
	if _, err := GetSavedTunnel(otherServer.ID); err == nil {
		t.Fatal("已删除的规则不应再被查到")
	}
}

func TestMoveWithSavedTunnels(t *testing.T) {
	home := setupSavedTunnelHome(t)
	a, b := filepath.Join(home, "a.yaml"), filepath.Join(home, "b.yaml")
	if _, err := SaveTunnelPreset(SavedTunnel{Config: a, Target: "prod", Port: 5432}); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("move failed")
	if n, err := MoveWithSavedTunnels(a, b, func() error {
		if savedTunnelsMu.TryLock() {
			savedTunnelsMu.Unlock()
			t.Fatal("移动操作未持有规则写锁")
		}
		return failed
	}); n != 0 || !errors.Is(err, failed) {
		t.Fatal(n, err)
	}
	if list, err := ListSavedTunnels(a, ""); err != nil || len(list) != 1 {
		t.Fatal(list, err)
	}
	if n, err := MoveWithSavedTunnels(a, b, func() error { return nil }); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if list, err := ListSavedTunnels(b, ""); err != nil || len(list) != 1 {
		t.Fatal(list, err)
	}
}

func TestSavedTunnelRelinkAliasConflict(t *testing.T) {
	home := setupSavedTunnelHome(t)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Skip(err)
	}
	src := filepath.Join(home, "a.yaml")
	for _, cfg := range []string{src, filepath.Join(alias, "b.yaml")} {
		if _, err := SaveTunnelPreset(SavedTunnel{Config: cfg, Target: "prod", Port: 5432}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := MoveWithSavedTunnels(src, filepath.Join(home, "b.yaml"), func() error { t.Fatal("不应执行移动"); return nil }); n != 0 || err == nil {
		t.Fatal(n, err)
	}
}

func TestSavedTunnelRelinkRejectsDuplicateRoutes(t *testing.T) {
	home := setupSavedTunnelHome(t)
	a, b := filepath.Join(home, "a.yaml"), filepath.Join(home, "b.yaml")
	for _, cfg := range []string{a, b} {
		if _, err := SaveTunnelPreset(SavedTunnel{Config: cfg, Target: "prod", Port: 5432, LocalPort: 15432}); err != nil {
			t.Fatal(err)
		}
	}
	if err := CheckSavedTunnelRelink(a, b); err == nil {
		t.Fatal("预检漏掉冲突")
	}
	if n, err := RelinkSavedTunnels(a, b); err == nil || n != 0 {
		t.Fatal(n, err)
	}
	for _, cfg := range []string{a, b} {
		list, err := ListSavedTunnels(cfg, "")
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		list[0].Name = "edited"
		if _, err := SaveTunnelPreset(list[0]); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSavedTunnelsRelinkAndRemoveForTarget(t *testing.T) {
	home := setupSavedTunnelHome(t)
	oldCfg := filepath.Join(home, "old", "ferry.yaml")
	newCfg := filepath.Join(home, "moved", "ferry.yaml")
	connCfg := filepath.Join(home, "connections.yaml")

	if _, err := SaveTunnelPreset(SavedTunnel{Name: "p1", Config: oldCfg, Target: "prod", Kind: "local", Port: 3306}); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveTunnelPreset(SavedTunnel{Name: "p2", Config: oldCfg, Target: "staging", Kind: "local", Port: 6379}); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveTunnelPreset(SavedTunnel{Name: "c1", Config: connCfg, Target: "dev", Kind: "socks", LocalPort: 1080}); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveTunnelPreset(SavedTunnel{Name: "c2", Config: connCfg, Target: "other", Kind: "socks", LocalPort: 1081}); err != nil {
		t.Fatal(err)
	}

	// 迁移项目配置路径：只迁移 oldCfg 的两条，不影响 connections.yaml
	moved, err := RelinkSavedTunnels(oldCfg, newCfg)
	if err != nil {
		t.Fatal(err)
	}
	if moved != 2 {
		t.Fatalf("期望迁移 2 条，实际 %d", moved)
	}
	afterNew, err := ListSavedTunnels(newCfg, "")
	if err != nil || len(afterNew) != 2 {
		t.Fatalf("迁移后新路径应有 2 条：len=%d err=%v", len(afterNew), err)
	}
	afterOld, err := ListSavedTunnels(oldCfg, "")
	if err != nil || len(afterOld) != 0 {
		t.Fatalf("迁移后旧路径应为空：len=%d err=%v", len(afterOld), err)
	}

	// 删除独立连接 dev：仅清理 dev，不影响 other 和项目隧道
	removed, err := RemoveSavedTunnelsForTarget(connCfg, "dev")
	if err != nil || removed != 1 {
		t.Fatalf("RemoveSavedTunnelsForTarget: removed=%d err=%v", removed, err)
	}
	all, err := ListSavedTunnels("", "")
	if err != nil || len(all) != 3 {
		t.Fatalf("剩余规则数应为 3，实际 %d（err=%v）", len(all), err)
	}
}

func TestForwardPersistentDisablesIdleTimeoutAndExposesStructuredInfo(t *testing.T) {
	staleAt := time.Now().Add(-2 * forwardIdle)

	tempFwd := &forward{
		id:     "tun-temp",
		config: "/tmp/ferry.yaml",
		spec:   ForwardSpec{Target: "prod", Kind: "local", Port: 8080, Persistent: false},
		local:  28080,
		last:   staleAt,
	}
	if !tempFwd.idle() {
		t.Fatal("未标记 Persistent 的临时网页转发超过 30 分钟空闲后应判定为空闲")
	}

	persistFwd := &forward{
		id:     "tun-persist",
		config: "/tmp/ferry.yaml",
		spec: ForwardSpec{
			Target:     "prod",
			Kind:       "local",
			Port:       3306,
			LocalPort:  13306,
			PresetID:   "st-abc123",
			Persistent: true,
		},
		local: 13306,
		last:  staleAt,
	}
	if persistFwd.idle() {
		t.Fatal("标记 Persistent 的隧道不得因空闲超时被自动回收")
	}
	info := persistFwd.info()
	if info.Host != "127.0.0.1" || info.Port != 3306 || info.Local != 13306 || info.RequestedLocalPort != 13306 || info.PresetID != "st-abc123" || !info.Persistent {
		t.Fatalf("ForwardInfo 缺少结构化字段：%+v", info)
	}
}
