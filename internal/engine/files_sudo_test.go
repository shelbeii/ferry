package engine

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/remote"
)

// 提权 SFTP 会话在当前连接内复用，空闲超时或遇到非业务故障/连接关闭时自动清理释放。
func TestConnSudoSftpReuseIdleAndFailureEviction(t *testing.T) {
	var opens, closes atomic.Int32
	cn := &conn{sudoSftpIdle: 60 * time.Millisecond}
	openFn := func() (*remote.FileClient, func(), error) {
		opens.Add(1)
		return &remote.FileClient{}, func() { closes.Add(1) }, nil
	}

	// 1. 连续两次获取复用同一实例
	f1, rel1, err := cn.acquireSudoFiles(openFn)
	if err != nil {
		t.Fatal(err)
	}
	rel1(false)

	f2, rel2, err := cn.acquireSudoFiles(openFn)
	if err != nil {
		t.Fatal(err)
	}
	if f1 != f2 || opens.Load() != 1 {
		t.Fatalf("应复用已有提权 SFTP 会话：opens=%d same=%v", opens.Load(), f1 == f2)
	}
	rel2(false)

	// 2. 空闲超过 sudoSftpIdle 后自动关闭释放
	time.Sleep(120 * time.Millisecond)
	if closes.Load() != 1 {
		t.Fatalf("空闲超时后应关闭提权 SFTP，closes=%d", closes.Load())
	}

	// 3. 重新打开后若报告非良性故障（failed=true），释放时立即驱逐关闭
	_, rel3, err := cn.acquireSudoFiles(openFn)
	if err != nil {
		t.Fatal(err)
	}
	if opens.Load() != 2 {
		t.Fatalf("超时后应重新打开，opens=%d", opens.Load())
	}
	rel3(true)
	if closes.Load() != 2 {
		t.Fatalf("异常释放时应立即关闭，closes=%d", closes.Load())
	}

	// 4. conn.close() 立刻清理缓存的提权 SFTP
	_, rel4, err := cn.acquireSudoFiles(openFn)
	if err != nil {
		t.Fatal(err)
	}
	rel4(false)
	cn.close()
	if closes.Load() != 3 {
		t.Fatalf("conn.close 应关闭缓存的提权 SFTP，closes=%d", closes.Load())
	}
}

// Home 目录缓存按操作身份（登录用户 vs sudo:root）严格隔离。
func TestConnCachedHomeIsolatesByIdentity(t *testing.T) {
	cn := &conn{}
	var calls atomic.Int32
	get := func(val string) func() (string, error) {
		return func() (string, error) {
			calls.Add(1)
			return val, nil
		}
	}
	h1, err := cn.cachedHome("deploy", get("/home/deploy"))
	if err != nil || h1 != "/home/deploy" {
		t.Fatalf("deploy home=%q err=%v", h1, err)
	}
	h2, err := cn.cachedHome("deploy", get("/wrong"))
	if err != nil || h2 != "/home/deploy" || calls.Load() != 1 {
		t.Fatalf("同身份应命中缓存：h=%q calls=%d", h2, calls.Load())
	}
	h3, err := cn.cachedHome("sudo:root", get("/root"))
	if err != nil || h3 != "/root" || calls.Load() != 2 {
		t.Fatalf("sudo:root 应独立缓存：h=%q calls=%d", h3, calls.Load())
	}
	// 错误结果不应被缓存
	if _, err := cn.cachedHome("other", func() (string, error) { return "", errors.New("io err") }); err == nil {
		t.Fatal("应返回错误")
	}
	if h4, err := cn.cachedHome("other", get("/home/other")); err != nil || h4 != "/home/other" {
		t.Fatalf("失败后再次查询应成功：h=%q err=%v", h4, err)
	}
}

func TestIsBenignFileErr(t *testing.T) {
	if !isBenignFileErr(remote.FilePermissionError("denied")) {
		t.Error("权限拒绝属于业务错误，不应销毁提权 SFTP")
	}
	if !isBenignFileErr(&remote.FileChangedError{}) {
		t.Error("版本冲突属于业务错误")
	}
	if isBenignFileErr(errors.New("broken pipe")) {
		t.Error("底层管道错误必须驱逐提权 SFTP")
	}
}

func TestSudoRemoveScriptAndParser(t *testing.T) {
	script := buildSudoRemoveScript([]string{"'/root/a.zip'", "'/root/no such'"})
	if script == "" || len(script) < 20 {
		t.Fatalf("脚本为空：%q", script)
	}
	for _, tc := range []struct {
		line string
		kind string
		idx  int
		ok   bool
	}{
		{"FERRY_RM_OK 0", "FERRY_RM_OK", 0, true},
		{"FERRY_RM_MISS 1", "FERRY_RM_MISS", 1, true},
		{"FERRY_RM_FAIL 2", "FERRY_RM_FAIL", 2, true},
		{"random stderr line", "", 0, false},
		{"FERRY_RM_OK -1", "", 0, false},
	} {
		k, i, ok := parseSudoRemoveLine(tc.line)
		if k != tc.kind || i != tc.idx || ok != tc.ok {
			t.Errorf("parseSudoRemoveLine(%q) = (%q, %d, %v), want (%q, %d, %v)", tc.line, k, i, ok, tc.kind, tc.idx, tc.ok)
		}
	}
}
