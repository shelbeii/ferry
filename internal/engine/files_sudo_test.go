package engine

import (
	"context"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/remote"
	"github.com/pkg/sftp"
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

func TestConnCachedUserGroups(t *testing.T) {
	cn := &conn{}
	var calls atomic.Int32
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	cn.cachedUserGroups(canceled, func(context.Context) (map[uint32]string, map[uint32]string) {
		calls.Add(1)
		return nil, nil
	})
	if calls.Load() != 1 {
		t.Fatalf("首次调用应触发读取：%d", calls.Load())
	}
	u, g := cn.cachedUserGroups(context.Background(), func(context.Context) (map[uint32]string, map[uint32]string) {
		calls.Add(1)
		return map[uint32]string{0: "root", 1002: "suidao3"}, map[uint32]string{1002: "suidao3"}
	})
	if u[1002] != "suidao3" || g[1002] != "suidao3" || calls.Load() != 2 {
		t.Fatalf("取消后的首次成功查询应缓存结果：u=%v g=%v calls=%d", u, g, calls.Load())
	}
	u2, _ := cn.cachedUserGroups(context.Background(), func(context.Context) (map[uint32]string, map[uint32]string) {
		calls.Add(1)
		return map[uint32]string{1002: "wrong"}, nil
	})
	if u2[1002] != "suidao3" || calls.Load() != 2 {
		t.Fatalf("后续应直接命中缓存：u2=%v calls=%d", u2, calls.Load())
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

func TestParseOctalMode(t *testing.T) {
	for _, tc := range []struct {
		in    string
		mode  os.FileMode
		label string
	}{
		{"644", 0o644, "644"},
		{"0755", 0o755, "755"},
		{"4755", 0o755 | os.ModeSetuid, "4755"},
		{"2750", 0o750 | os.ModeSetgid, "2750"},
		{"1777", 0o777 | os.ModeSticky, "1777"},
	} {
		m, l, err := parseOctalMode(tc.in)
		if err != nil || m != tc.mode || l != tc.label {
			t.Errorf("parseOctalMode(%q) = (%v, %q, %v), want (%v, %q, nil)", tc.in, m, l, err, tc.mode, tc.label)
		}
	}
	for _, bad := range []string{"", "77", "77777", "888", "rwx", "-644"} {
		if _, _, err := parseOctalMode(bad); err == nil {
			t.Errorf("parseOctalMode(%q) 应当拒绝", bad)
		}
	}
}

func TestMoveFilesValidation(t *testing.T) {
	e := &Engine{}
	if err := e.MoveFiles("t", []string{"/"}, "/tmp"); err == nil {
		t.Fatal("不能移动根目录")
	}
	if err := e.MoveFiles("t", []string{"/opt/app"}, "/opt/app/sub"); err == nil {
		t.Fatal("不能把目录移入自身子目录")
	}
	if err := e.MoveFiles("t", []string{"/opt/app/a.log"}, "/opt/app"); err == nil {
		t.Fatal("不能移动到原所在目录")
	}
}

// 缓存的提权 SFTP 管道若在空闲期间被远端关闭，下次获取前应自动驱逐并重建，不再把死管道交给调用方。
func TestConnSudoSftpEvictsDeadPipeBeforeReuse(t *testing.T) {
	dir := t.TempDir()
	var opens, closes atomic.Int32
	var serverConns []net.Conn
	openFn := func() (*remote.FileClient, func(), error) {
		opens.Add(1)
		clientConn, serverConn := net.Pipe()
		srv, err := sftp.NewServer(serverConn, sftp.WithServerWorkingDirectory(dir))
		if err != nil {
			return nil, nil, err
		}
		serverConns = append(serverConns, serverConn)
		go srv.Serve()
		fc, closeFn, err := remote.FilesOverPipePooled(context.Background(), &remote.Pipe{In: clientConn, Out: clientConn})
		if err != nil {
			return nil, nil, err
		}
		return fc, func() {
			closes.Add(1)
			closeFn()
			_ = serverConn.Close()
			_ = srv.Close()
		}, nil
	}

	cn := &conn{sudoSftpIdle: time.Minute}
	defer cn.close()

	f1, rel1, err := cn.acquireSudoFiles(openFn)
	if err != nil {
		t.Fatal(err)
	}
	rel1(false)

	// 模拟远端 sftp-server 进程退出
	_ = serverConns[0].Close()
	deadline := time.Now().Add(time.Second)
	for f1.Alive() && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if f1.Alive() {
		t.Fatal("远端断开后 f1.Alive() 应变为 false")
	}

	// 再次获取时必须自动驱逐 f1 并新建 f2
	f2, rel2, err := cn.acquireSudoFiles(openFn)
	if err != nil {
		t.Fatal(err)
	}
	defer rel2(false)
	if f2 == f1 || opens.Load() != 2 || closes.Load() != 1 {
		t.Fatalf("应驱逐失效会话并重建：same=%v opens=%d closes=%d", f2 == f1, opens.Load(), closes.Load())
	}
	if _, _, err := f2.ListDir("."); err != nil {
		t.Fatalf("重建后的提权 SFTP 应可正常列目录：%v", err)
	}
}
