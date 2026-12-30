package dbnative

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

const testHelperSrc = `package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

func main() {
	base := os.Args[0]
	for i := len(base) - 1; i >= 0; i-- {
		if base[i] == '/' || base[i] == '\\' {
			base = base[i+1:]
			break
		}
	}
	base = strings.TrimSuffix(strings.ToLower(base), ".exe")
	key := "FERRY_ROLE_" + strings.ToUpper(strings.ReplaceAll(base, "-", "_"))
	for _, a := range os.Args[1:] {
		if a == "--help" {
			if h := os.Getenv(key + "_HELP"); h != "" {
				fmt.Print(h)
				return
			}
			if h := os.Getenv("FERRY_HELPER_HELP"); h != "" {
				fmt.Print(h)
				return
			}
			fmt.Println("--ssl --skip-ssl --ssl-verify-server-cert --skip-ssl-verify-server-cert --protocol")
			return
		}
	}
	if record := os.Getenv(key + "_RECORD"); record != "" {
		_ = os.WriteFile(record, []byte(strings.Join(os.Args[1:], "\n")+"\nPATH="+os.Getenv("PATH")+"\n"), 0o600)
	}
	mode := os.Getenv(key)
	if mode == "" {
		mode = os.Getenv("FERRY_HELPER_MODE")
	}
	switch mode {
	case "sleep-silent":
		time.Sleep(30 * time.Second)
	case "exit-err":
		fmt.Fprintln(os.Stderr, "ERROR 1045: Access denied")
		os.Exit(1)
	case "exit-zero":
		os.Exit(0)
	case "producer-fail-early":
		fmt.Fprintln(os.Stderr, "mysqldump: lock wait timeout")
		os.Exit(2)
	case "write-large":
		chunk := make([]byte, 32*1024)
		for i := range chunk {
			chunk[i] = 'A'
		}
		for i := 0; i < 32; i++ { // 1 MiB > OS pipe buffer
			if _, err := os.Stdout.Write(chunk); err != nil {
				fmt.Fprintf(os.Stderr, "write broken pipe: %v\n", err)
				os.Exit(3)
			}
		}
	case "stream-happy-producer":
		errDone := make(chan struct{})
		go func() {
			defer close(errDone)
			for i := 0; i < 60; i++ {
				fmt.Fprintf(os.Stderr, "producer log line %d\n", i)
			}
		}()
		chunk := make([]byte, 16*1024)
		for i := range chunk {
			chunk[i] = 'Z'
		}
		for i := 0; i < 16; i++ {
			if _, err := os.Stdout.Write(chunk); err != nil {
				os.Exit(4)
			}
		}
		<-errDone
	case "stream-happy-consumer":
		errDone := make(chan struct{})
		go func() {
			defer close(errDone)
			for i := 0; i < 60; i++ {
				fmt.Fprintf(os.Stderr, "consumer log line %d\n", i)
			}
		}()
		n, err := io.Copy(io.Discard, os.Stdin)
		<-errDone
		if err != nil {
			os.Exit(5)
		}
		if outFile := os.Getenv("FERRY_HELPER_COUNT_FILE"); outFile != "" {
			_ = os.WriteFile(outFile, []byte(fmt.Sprintf("%d", n)), 0o600)
		}
	case "ssh-wait-stdin-eof":
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			if sc.Text() == "FERRY_CNF_END" {
				break
			}
		}
		if ready := os.Getenv("FERRY_HELPER_READY_FILE"); ready != "" {
			_ = os.WriteFile(ready, []byte("ready"), 0o600)
		}
		// Keep waiting on stdin until EOF (simulating remote watcher waiting for cancel)
		for sc.Scan() {
		}
		if cleaned := os.Getenv("FERRY_HELPER_CLEANED_FILE"); cleaned != "" {
			_ = os.WriteFile(cleaned, []byte("cleaned"), 0o600)
		}
		os.Exit(143)
	case "ssh-ignore-stdin-eof":
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			if sc.Text() == "FERRY_CNF_END" {
				break
			}
		}
		if ready := os.Getenv("FERRY_HELPER_READY_FILE"); ready != "" {
			_ = os.WriteFile(ready, []byte("ready"), 0o600)
		}
		time.Sleep(30 * time.Second)
	case "mbstream-write-marker":
		_, _ = io.Copy(io.Discard, os.Stdin)
		if marker := os.Getenv("FERRY_HELPER_MBSTREAM_FILE"); marker != "" {
			_ = os.WriteFile(marker, []byte("PATH="+os.Getenv("PATH")), 0o600)
		}
	case "mbstream-partial-fail":
		for i := 1; i+1 < len(os.Args); i++ {
			if os.Args[i] == "-C" {
				_ = os.WriteFile(os.Args[i+1]+"/partial.ibd", []byte("partial"), 0o600)
			}
		}
		os.Exit(1)
	default:
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
}
`

var (
	dispatchBuildOnce sync.Once
	dispatchRootDir   string
	dispatchBinDir    string
	dispatchBuildErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if dispatchRootDir != "" {
		_ = os.RemoveAll(dispatchRootDir)
	}
	os.Exit(code)
}

// ensureRoleBinDir 在临时托管目录中一次性编译并放置所有测试工具，避免重复编译和杀软反复扫描。
func ensureRoleBinDir(t *testing.T) (managedRoot, binDir string) {
	t.Helper()
	dispatchBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ferry-dbnative-role-helper-")
		if err != nil {
			dispatchBuildErr = err
			return
		}
		dispatchRootDir = dir
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(testHelperSrc), 0o600); err != nil {
			dispatchBuildErr = err
			return
		}
		bdir := filepath.Join(dir, "managed", "mariadb", "bin")
		if err := os.MkdirAll(bdir, 0o755); err != nil {
			dispatchBuildErr = err
			return
		}
		baseBin := filepath.Join(dir, "role-helper")
		if runtime.GOOS == "windows" {
			baseBin += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", baseBin, src)
		if out, err := cmd.CombinedOutput(); err != nil {
			dispatchBuildErr = fmt.Errorf("build role helper: %v: %s", err, out)
			return
		}
		raw, err := os.ReadFile(baseBin)
		if err != nil {
			dispatchBuildErr = err
			return
		}
		for _, name := range []string{"mysqldump", "mysql", "mariadb-backup", "mbstream", "ssh"} {
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			dst := filepath.Join(bdir, name)
			if err := os.Link(baseBin, dst); err != nil {
				if err := os.WriteFile(dst, raw, 0o755); err != nil {
					dispatchBuildErr = err
					return
				}
			}
		}
		dispatchBinDir = bdir
	})
	if dispatchBuildErr != nil {
		t.Fatalf("编译角色测试二进制失败：%v", dispatchBuildErr)
	}
	return filepath.Join(dispatchRootDir, "managed"), dispatchBinDir
}

func roleToolPath(binDir, name string) string {
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		name += ".exe"
	}
	return filepath.Join(binDir, name)
}

func withManagedToolsRoot(t *testing.T, root string) {
	t.Helper()
	prev := managedToolsRoot
	managedToolsRoot = root
	t.Cleanup(func() { managedToolsRoot = prev })
}

// --- B032: mysqlDumpStream & mariaStream deadlock regression tests ---

func TestB032MysqlDumpStreamConsumerEarlyExitNoDeadlock(t *testing.T) {
	_, binDir := ensureRoleBinDir(t)
	dumpBin := roleToolPath(binDir, "mysqldump")
	clientBin := roleToolPath(binDir, "mysql")

	t.Setenv("FERRY_ROLE_MYSQLDUMP", "sleep-silent")
	t.Setenv("FERRY_ROLE_MYSQL", "exit-err")

	tr := &transfer{
		spec: proto.DBTransfer{
			Engine:  "mysql",
			Scope:   "database",
			Threads: 4,
			Source:  proto.DBEndpoint{Host: "10.0.0.1", Port: 3306, User: "u", Password: "p", Database: "src"},
			Target:  proto.DBEndpoint{Host: "10.0.0.2", Port: 3306, User: "u", Password: "p", Database: "dst"},
		},
		result:     proto.DBTransferResult{Method: myDumpStream},
		dumpTool:   dumpBin,
		clientTool: clientBin,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := tr.mysqlDumpStream(ctx, t.TempDir())
	if err == nil {
		t.Fatal("consumer 提前报错退出应返回错误")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("mysqlDumpStream 死锁超时：%v", err)
	}
	if !strings.Contains(err.Error(), "mysql") {
		t.Fatalf("期望错误归因于 mysql 客户端，实际：%v", err)
	}
}

func TestB032MysqlDumpStreamConsumerEarlyZeroExitNoDeadlock(t *testing.T) {
	_, binDir := ensureRoleBinDir(t)
	dumpBin := roleToolPath(binDir, "mysqldump")
	clientBin := roleToolPath(binDir, "mysql")

	t.Setenv("FERRY_ROLE_MYSQLDUMP", "sleep-silent")
	t.Setenv("FERRY_ROLE_MYSQL", "exit-zero")

	tr := &transfer{
		spec: proto.DBTransfer{
			Engine:  "mysql",
			Scope:   "database",
			Threads: 4,
			Source:  proto.DBEndpoint{Host: "10.0.0.1", Port: 3306, User: "u", Password: "p", Database: "src"},
			Target:  proto.DBEndpoint{Host: "10.0.0.2", Port: 3306, User: "u", Password: "p", Database: "dst"},
		},
		result:     proto.DBTransferResult{Method: myDumpStream},
		dumpTool:   dumpBin,
		clientTool: clientBin,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := tr.mysqlDumpStream(ctx, t.TempDir())
	if err == nil {
		t.Fatal("consumer 未读到流 EOF 提前退出 0 不应误判成功")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("mysqlDumpStream 死锁超时：%v", err)
	}
}

func TestB032MysqlDumpStreamProducerFailsFirst(t *testing.T) {
	_, binDir := ensureRoleBinDir(t)
	dumpBin := roleToolPath(binDir, "mysqldump")
	clientBin := roleToolPath(binDir, "mysql")

	t.Setenv("FERRY_ROLE_MYSQLDUMP", "producer-fail-early")
	t.Setenv("FERRY_ROLE_MYSQL", "sleep-silent")

	tr := &transfer{
		spec: proto.DBTransfer{
			Engine:  "mysql",
			Scope:   "database",
			Threads: 4,
			Source:  proto.DBEndpoint{Host: "10.0.0.1", Port: 3306, User: "u", Password: "p", Database: "src"},
			Target:  proto.DBEndpoint{Host: "10.0.0.2", Port: 3306, User: "u", Password: "p", Database: "dst"},
		},
		result:     proto.DBTransferResult{Method: myDumpStream},
		dumpTool:   dumpBin,
		clientTool: clientBin,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := tr.mysqlDumpStream(ctx, t.TempDir())
	if err == nil {
		t.Fatal("producer 提前失败应返回错误")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("producer 失败后 consumer 未被取消导致超时：%v", err)
	}
	if !strings.Contains(err.Error(), "mysqldump") {
		t.Fatalf("期望错误归因于 mysqldump，实际：%v", err)
	}
}

func TestB032AndB044MysqlDumpStreamHappyPathConcurrentEmit(t *testing.T) {
	_, binDir := ensureRoleBinDir(t)
	dumpBin := roleToolPath(binDir, "mysqldump")
	clientBin := roleToolPath(binDir, "mysql")
	countFile := filepath.Join(t.TempDir(), "count.txt")

	t.Setenv("FERRY_ROLE_MYSQLDUMP", "stream-happy-producer")
	t.Setenv("FERRY_ROLE_MYSQL", "stream-happy-consumer")
	t.Setenv("FERRY_HELPER_COUNT_FILE", countFile)

	// 验证不加锁的调用方回调在并发 progress + stderr 日志下不会被并发重入（t.outputMu 兜底保护）
	var inCallback atomic.Int32
	var events int
	tr := &transfer{
		spec: proto.DBTransfer{
			Engine:  "mysql",
			Scope:   "database",
			Threads: 4,
			Source:  proto.DBEndpoint{Host: "10.0.0.1", Port: 3306, User: "u", Password: "p", Database: "src"},
			Target:  proto.DBEndpoint{Host: "10.0.0.2", Port: 3306, User: "u", Password: "p", Database: "dst"},
		},
		result:     proto.DBTransferResult{Method: myDumpStream},
		dumpTool:   dumpBin,
		clientTool: clientBin,
		output: func(e proto.DBTransferEvent) {
			if n := inCallback.Add(1); n != 1 {
				t.Errorf("t.output 被并发重入：%d", n)
			}
			events++
			inCallback.Add(-1)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tr.mysqlDumpStream(ctx, t.TempDir()); err != nil {
		t.Fatalf("mysqlDumpStream 正常路径失败：%v", err)
	}
	raw, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(raw)) != "262144" {
		t.Fatalf("传输字节数 = %q, want 262144", string(raw))
	}
	if events == 0 {
		t.Fatal("预期收到流式传输事件")
	}
}

func TestB032MariaStreamConsumerEarlyZeroExitNoDeadlock(t *testing.T) {
	managedRoot, _ := ensureRoleBinDir(t)
	withManagedToolsRoot(t, managedRoot)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("FERRY_ROLE_MARIADB_BACKUP", "write-large")
	t.Setenv("FERRY_ROLE_MBSTREAM", "exit-zero")

	tr := &transfer{
		spec: proto.DBTransfer{
			Engine:    "mysql",
			Scope:     "instance",
			Threads:   4,
			Directory: t.TempDir(),
			Source:    proto.DBEndpoint{Host: "127.0.0.1", Port: 3306, User: "root", Password: "p"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := tr.mariaStream(ctx)
	if err == nil {
		t.Fatal("mbstream 提前退出 0 而 producer 仍有大量输出时应触发 SIGPIPE/EPIPE 报错")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("mariaStream 因未关闭管道读端发生死锁超时：%v", err)
	}
}

// --- B050: mariaStream uses findTool & toolPathEnv() ---

func TestB050MariaStreamUsesFindToolAndToolPathEnv(t *testing.T) {
	managedRoot, binDir := ensureRoleBinDir(t)
	withManagedToolsRoot(t, managedRoot)

	// 清空系统 PATH，验证 mariaStream 必须走 findTool + toolPathEnv 才能找到托管目录工具
	t.Setenv("PATH", t.TempDir())
	prodRecord := filepath.Join(t.TempDir(), "prod.txt")
	mbMarker := filepath.Join(t.TempDir(), "mb.txt")
	t.Setenv("FERRY_ROLE_MARIADB_BACKUP", "exit-zero")
	t.Setenv("FERRY_ROLE_MARIADB_BACKUP_RECORD", prodRecord)
	t.Setenv("FERRY_ROLE_MBSTREAM", "mbstream-write-marker")
	t.Setenv("FERRY_HELPER_MBSTREAM_FILE", mbMarker)

	targetDir := filepath.Join(t.TempDir(), "maria-target")
	if err := os.Mkdir(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tr := &transfer{
		spec: proto.DBTransfer{
			Engine:    "mysql",
			Scope:     "instance",
			Threads:   4,
			Directory: targetDir,
			Source:    proto.DBEndpoint{Host: "127.0.0.1", Port: 3306, User: "root", Password: "p", TLS: "off"},
		},
	}
	if err := tr.mariaStream(context.Background()); err != nil {
		t.Fatalf("托管目录工具执行 mariaStream 失败：%v", err)
	}
	prodData, err := os.ReadFile(prodRecord)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prodData), "PATH="+binDir) {
		t.Fatalf("producer 未注入 toolPathEnv，记录：%s", string(prodData))
	}
	mbData, err := os.ReadFile(mbMarker)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mbData), "PATH="+binDir) {
		t.Fatalf("consumer 未注入 toolPathEnv，记录：%s", string(mbData))
	}
}

func TestB050PhysicalCleansEmptyDirOnEarlyFailure(t *testing.T) {
	t.Run("removes-empty-dir-on-early-failure", func(t *testing.T) {
		withManagedToolsRoot(t, t.TempDir())
		t.Setenv("PATH", t.TempDir())

		targetDir := filepath.Join(t.TempDir(), "new-maria-dir")
		tr := &transfer{
			spec: proto.DBTransfer{
				Engine:    "mysql",
				Scope:     "instance",
				Threads:   4,
				Directory: targetDir,
				Source:    proto.DBEndpoint{Host: "127.0.0.1", Port: 3306, User: "root", Password: "p"},
			},
			result: proto.DBTransferResult{Method: maPhysical},
		}
		err := tr.physical(context.Background())
		if err == nil {
			t.Fatal("缺少工具时 physical 应返回错误")
		}
		if _, statErr := os.Stat(targetDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("失败前未写入文件时应清理空目标目录，但目录仍存在：statErr=%v", statErr)
		}
	})

	t.Run("preserves-non-empty-dir-on-partial-failure", func(t *testing.T) {
		managedRoot, _ := ensureRoleBinDir(t)
		withManagedToolsRoot(t, managedRoot)
		t.Setenv("PATH", t.TempDir())
		t.Setenv("FERRY_ROLE_MARIADB_BACKUP", "sleep-silent")
		t.Setenv("FERRY_ROLE_MBSTREAM", "mbstream-partial-fail")

		targetDir := filepath.Join(t.TempDir(), "partial-maria-dir")
		tr := &transfer{
			spec: proto.DBTransfer{
				Engine:    "mysql",
				Scope:     "instance",
				Threads:   4,
				Directory: targetDir,
				Source:    proto.DBEndpoint{Host: "127.0.0.1", Port: 3306, User: "root", Password: "p", TLS: "off"},
			},
			result: proto.DBTransferResult{Method: maPhysical},
		}
		err := tr.physical(context.Background())
		if err == nil || !strings.Contains(err.Error(), "部分文件所在目录") {
			t.Fatalf("写入部分文件后失败应保留目录并提示部分文件所在目录，实际：%v", err)
		}
		if _, statErr := os.Stat(filepath.Join(targetDir, "partial.ibd")); statErr != nil {
			t.Fatalf("已写入的部分文件不应被删除：%v", statErr)
		}
	})
}

// --- B051: mariaStream TLS handling ---

func TestB051MysqlClientTLSArgs(t *testing.T) {
	maria106Help := "  --ssl  Enable SSL\n  --ssl-verify-server-cert  Verify cert\n"
	maria114Help := "  --ssl  (use --skip-ssl)\n  --ssl-verify-server-cert  (use --skip-ssl-verify-server-cert)\n"
	mysql8Help := "  --ssl-mode=name  SSL connection mode\n"
	onlyCAHelp := "  --ssl-ca=name  CA file\n"

	cases := []struct {
		name      string
		tlsMode   string
		help      string
		mariaDef  bool
		want      []string
		wantError bool
	}{
		{"maria106-off", "off", maria106Help, true, []string{"--skip-ssl"}, false},
		{"maria106-require", "require", maria106Help, true, []string{"--ssl", "--skip-ssl-verify-server-cert"}, false},
		{"maria106-verify", "verify", maria106Help, true, []string{"--ssl", "--ssl-verify-server-cert"}, false},
		{"maria114-default", "", maria114Help, true, []string{"--skip-ssl-verify-server-cert"}, false},
		{"maria114-off", "off", maria114Help, true, []string{"--skip-ssl"}, false},
		{"maria114-require", "require", maria114Help, true, []string{"--ssl", "--skip-ssl-verify-server-cert"}, false},
		{"maria114-verify", "verify", maria114Help, true, []string{"--ssl", "--ssl-verify-server-cert"}, false},
		{"mysql8-off", "off", mysql8Help, false, []string{"--ssl-mode=DISABLED"}, false},
		{"mysql8-require", "require", mysql8Help, false, []string{"--ssl-mode=REQUIRED"}, false},
		{"mysql8-verify", "verify", mysql8Help, false, []string{"--ssl-mode=VERIFY_IDENTITY"}, false},
		{"mysql8-default", "", mysql8Help, false, nil, false},
		{"no-ssl-flag-require-err", "require", onlyCAHelp, true, nil, true},
		{"no-ssl-flag-verify-err", "verify", onlyCAHelp, true, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mysqlClientTLSArgs(tc.tlsMode, tc.help, tc.mariaDef)
			if tc.wantError {
				if err == nil {
					t.Fatalf("期望报错，但返回 args=%v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("意外错误：%v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("args = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestB051MariaStreamLocalHonorsTLS(t *testing.T) {
	managedRoot, _ := ensureRoleBinDir(t)
	withManagedToolsRoot(t, managedRoot)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("FERRY_ROLE_MARIADB_BACKUP", "exit-zero")
	t.Setenv("FERRY_ROLE_MBSTREAM", "exit-zero")

	cases := []struct {
		name     string
		host     string
		tls      string
		wantArgs []string
		forbid   []string
	}{
		{"off", "127.0.0.1", "off", []string{"--host=127.0.0.1", "--skip-ssl"}, []string{"--ssl", "--ssl-verify-server-cert"}},
		{"require", "127.0.0.1", "require", []string{"--host=127.0.0.1", "--ssl", "--skip-ssl-verify-server-cert"}, []string{"--skip-ssl"}},
		{"verify-localhost", "localhost", "verify", []string{"--protocol=TCP", "--host=localhost", "--ssl", "--ssl-verify-server-cert"}, []string{"--skip-ssl", "--skip-ssl-verify-server-cert"}},
		{"default", "127.0.0.1", "", []string{"--host=127.0.0.1", "--skip-ssl-verify-server-cert"}, []string{"--skip-ssl", "--ssl-verify-server-cert"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := filepath.Join(t.TempDir(), "args.txt")
			t.Setenv("FERRY_ROLE_MARIADB_BACKUP_RECORD", rec)
			tr := &transfer{
				spec: proto.DBTransfer{
					Engine:    "mysql",
					Scope:     "instance",
					Threads:   4,
					Directory: t.TempDir(),
					Source:    proto.DBEndpoint{Host: tc.host, Port: 3306, User: "root", Password: "p", TLS: tc.tls},
				},
			}
			if err := tr.mariaStream(context.Background()); err != nil {
				t.Fatalf("mariaStream 失败：%v", err)
			}
			raw, err := os.ReadFile(rec)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			for _, want := range tc.wantArgs {
				if !slices.Contains(lines, want) {
					t.Fatalf("缺少参数 %q，实际参数：%v", want, lines)
				}
			}
			for _, bad := range tc.forbid {
				if slices.Contains(lines, bad) {
					t.Fatalf("不应包含参数 %q，实际参数：%v", bad, lines)
				}
			}
		})
	}
}

func TestB051AndB052MariaRemoteScriptAndSSHArgs(t *testing.T) {
	args := mariaSSHArgs("db-prod", "true")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "ServerAliveInterval=") || !strings.Contains(joined, "ServerAliveCountMax=") {
		t.Fatalf("mariaSSHArgs 缺少保活配置：%v", args)
	}

	scriptVerify := mariaRemoteScript(mariaHost(proto.DBEndpoint{Host: "db.example.com", TLS: "verify"}, true), 3306, 4, "verify", "deadbeef")
	if strings.Contains(scriptVerify, "mariadb --defaults-file=\"$cnf\" --host=127.0.0.1 --port=3306 --skip-ssl") {
		t.Fatal("远端核验不应硬编码 --skip-ssl")
	}
	if !strings.Contains(scriptVerify, `db_host='db.example.com'`) {
		t.Fatalf("TLS=verify 远端应按 source.Host 校验证书主机名，脚本：\n%s", scriptVerify)
	}
	if !strings.Contains(scriptVerify, `tls_mode='verify'`) || !strings.Contains(scriptVerify, `$client_tls`) || !strings.Contains(scriptVerify, `$backup_tls`) {
		t.Fatal("远端脚本应为 mariadb 与 mariadb-backup 统一传递探测后的 TLS 参数")
	}
	if !strings.Contains(scriptVerify, "FERRY_CNF_END") || !strings.Contains(scriptVerify, "exec 3<&0") {
		t.Fatal("远端脚本应通过保持打开的 stdin 控制通道接收凭据并监控断连")
	}
	if strings.Contains(scriptVerify, "password=") {
		t.Fatal("远端脚本文本中不应包含明文密码")
	}

	scriptRequire := mariaRemoteScript(mariaHost(proto.DBEndpoint{Host: "db.example.com", TLS: "require"}, true), 3306, 4, "require", "deadbeef")
	if !strings.Contains(scriptRequire, `db_host='127.0.0.1'`) || !strings.Contains(scriptRequire, `tls_mode='require'`) {
		t.Fatalf("TLS=require 远端脚本参数异常")
	}
}

// --- B052: mariaStream remote cancel graceful stdin close + fallback + live POSIX sh test ---

func waitFileExists(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("等待文件超时：%s", path)
}

func TestB052MariaStreamRemoteCancelGracefulStdinClose(t *testing.T) {
	managedRoot, _ := ensureRoleBinDir(t)
	withManagedToolsRoot(t, managedRoot)
	t.Setenv("PATH", t.TempDir())

	readyFile := filepath.Join(t.TempDir(), "ready")
	cleanedFile := filepath.Join(t.TempDir(), "cleaned")
	t.Setenv("FERRY_ROLE_SSH", "ssh-wait-stdin-eof")
	t.Setenv("FERRY_ROLE_MBSTREAM", "sleep-silent")
	t.Setenv("FERRY_HELPER_READY_FILE", readyFile)
	t.Setenv("FERRY_HELPER_CLEANED_FILE", cleanedFile)

	tr := &transfer{
		spec: proto.DBTransfer{
			Engine:    "mysql",
			Scope:     "instance",
			Threads:   4,
			Directory: t.TempDir(),
			SourceSSH: "db-source",
			Source:    proto.DBEndpoint{Host: "10.0.0.9", Port: 3306, User: "root", Password: "secret", TLS: "require"},
		},
		mariaSourceID: "abc123",
		sshStopGrace:  2 * time.Second,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- tr.mariaStream(ctx)
	}()

	waitFileExists(t, readyFile, 3*time.Second)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消后期望 context.Canceled，实际：%v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("取消远程 mariaStream 超时")
	}

	if _, err := os.Stat(cleanedFile); err != nil {
		t.Fatalf("取消时未先关闭 ssh stdin 触发远端清理就被强杀：%v", err)
	}
}

func TestB052MariaStreamRemoteConsumerErrorTriggersGracefulStop(t *testing.T) {
	managedRoot, _ := ensureRoleBinDir(t)
	withManagedToolsRoot(t, managedRoot)
	t.Setenv("PATH", t.TempDir())

	cleanedFile := filepath.Join(t.TempDir(), "cleaned")
	t.Setenv("FERRY_ROLE_SSH", "ssh-wait-stdin-eof")
	t.Setenv("FERRY_ROLE_MBSTREAM", "exit-err")
	t.Setenv("FERRY_HELPER_CLEANED_FILE", cleanedFile)

	tr := &transfer{
		spec: proto.DBTransfer{
			Engine:    "mysql",
			Scope:     "instance",
			Threads:   4,
			Directory: t.TempDir(),
			SourceSSH: "db-source",
			Source:    proto.DBEndpoint{Host: "10.0.0.9", Port: 3306, User: "root", Password: "secret", TLS: "require"},
		},
		mariaSourceID: "abc123",
		sshStopGrace:  2 * time.Second,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := tr.mariaStream(ctx)
	if err == nil || !strings.Contains(err.Error(), "mbstream") {
		t.Fatalf("期望返回 mbstream 错误，实际：%v", err)
	}
	if _, statErr := os.Stat(cleanedFile); statErr != nil {
		t.Fatalf("mbstream 失败时未通过关闭 ssh stdin 通知远端清理：%v", statErr)
	}
}

func TestB052MariaStreamRemoteCancelFallbackForceKill(t *testing.T) {
	managedRoot, _ := ensureRoleBinDir(t)
	withManagedToolsRoot(t, managedRoot)
	t.Setenv("PATH", t.TempDir())

	readyFile := filepath.Join(t.TempDir(), "ready")
	t.Setenv("FERRY_ROLE_SSH", "ssh-ignore-stdin-eof")
	t.Setenv("FERRY_ROLE_MBSTREAM", "sleep-silent")
	t.Setenv("FERRY_HELPER_READY_FILE", readyFile)

	tr := &transfer{
		spec: proto.DBTransfer{
			Engine:    "mysql",
			Scope:     "instance",
			Threads:   4,
			Directory: t.TempDir(),
			SourceSSH: "db-source",
			Source:    proto.DBEndpoint{Host: "10.0.0.9", Port: 3306, User: "root", Password: "secret", TLS: "require"},
		},
		mariaSourceID: "abc123",
		sshStopGrace:  150 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- tr.mariaStream(ctx)
	}()

	waitFileExists(t, readyFile, 3*time.Second)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("强杀兜底后期望 context.Canceled，实际：%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("远端 ssh 忽略 stdin 关闭后宽限期强杀兜底未生效")
	}
}

func TestB052MariaRemoteScriptLivePOSIXCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh 远端脚本实测仅在 Unix/Linux 执行")
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("无可用 sh")
	}
	fakeBin := t.TempDir()
	markerDir := t.TempDir()
	mariaArgsFile := filepath.Join(markerDir, "mariadb.args")
	backupInfoFile := filepath.Join(markerDir, "backup.info")

	fakeMaria := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "--help" ]; then
    printf '%s\n' '--ssl  Enable SSL' '--ssl-verify-server-cert  Verify cert' '--protocol=name  Protocol'
    exit 0
  fi
done
printf '%s\n' "$@" > ` + shellQuote(mariaArgsFile) + `
printf '%s\n' 'expected-source-id'
`
	fakeBackup := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "--help" ]; then
    printf '%s\n' '--ssl  Enable SSL' '--ssl-verify-server-cert  Verify cert'
    exit 0
  fi
done
cnf=""
for a in "$@"; do
  case "$a" in
    --defaults-file=*) cnf=${a#--defaults-file=} ;;
  esac
done
# 模拟等待备份锁（先派生子睡眠进程再写 info，既消除无 setsid 时的派生竞态，也实测会连同子进程一并终止）
sleep 60 &
sp=$!
printf '%s\n%s\n' "$$" "$cnf" > ` + shellQuote(backupInfoFile+".tmp") + `
mv -f ` + shellQuote(backupInfoFile+".tmp") + ` ` + shellQuote(backupInfoFile) + `
wait "$sp"
`
	if err := os.WriteFile(filepath.Join(fakeBin, "mariadb"), []byte(fakeMaria), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeBin, "mariadb-backup"), []byte(fakeBackup), 0o755); err != nil {
		t.Fatal(err)
	}

	script := mariaRemoteScript("127.0.0.1", 3306, 4, "require", "expected-source-id")
	cmd := exec.Command(shPath, "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = inR
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = inR.Close()

	if _, err := io.WriteString(inW, "[client]\nuser=\"root\"\npassword=\"topsecret\"\nFERRY_CNF_END\n"); err != nil {
		t.Fatal(err)
	}

	waitFileExists(t, backupInfoFile, 3*time.Second)

	// 验证 mariadb 身份核验阶段收到了 --ssl 与 --skip-ssl-verify-server-cert（不再硬编码 --skip-ssl）
	mArgs, err := os.ReadFile(mariaArgsFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mArgs), "\n--skip-ssl\n") || !strings.Contains(string(mArgs), "--ssl\n") || !strings.Contains(string(mArgs), "--skip-ssl-verify-server-cert") {
		t.Fatalf("远端 mariadb 核验参数未按 source.TLS=require 生成：%q", string(mArgs))
	}

	infoRaw, err := os.ReadFile(backupInfoFile)
	if err != nil {
		t.Fatal(err)
	}
	infoLines := strings.Split(strings.TrimSpace(string(infoRaw)), "\n")
	if len(infoLines) < 2 {
		t.Fatalf("backup.info 内容异常：%q", string(infoRaw))
	}
	backupPID := infoLines[0]
	cnfPath := infoLines[1]
	if _, err := os.Stat(cnfPath); err != nil {
		t.Fatalf("备份运行期间凭据文件应存在：%v", err)
	}

	// 模拟取消 / SSH 通道关闭：关闭 stdin
	_ = inW.Close()

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case waitErr := <-done:
		if waitErr == nil {
			t.Fatalf("取消后远端脚本应以非零状态退出，stderr=%s", stderr.String())
		}
	case <-time.After(4 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("关闭 stdin 后远端脚本未终止 mariadb-backup 并退出，stderr=%s", stderr.String())
	}

	// 验证凭据文件与临时目录已彻底删除
	if _, err := os.Stat(cnfPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("取消后密码临时文件 %s 仍残留：statErr=%v", cnfPath, err)
	}
	if _, err := os.Stat(filepath.Dir(cnfPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("取消后远端临时目录 %s 仍残留：statErr=%v", filepath.Dir(cnfPath), err)
	}
	// 验证远端 mariadb-backup 进程已不存在（无孤儿驻留）
	if exec.Command(shPath, "-c", "kill -0 "+backupPID+" 2>/dev/null").Run() == nil {
		t.Fatalf("取消后远端 mariadb-backup 进程 %s 仍在孤儿运行", backupPID)
	}
}

// --- Fake SQL driver for B044 (mysqlClone) & B053 (checkTempSpace) ---

type fakeSQLBehavior struct {
	mu          sync.Mutex
	onQuery     func(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error)
	onExec      func(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error)
	activeQuery atomic.Int32
	closed      atomic.Bool
}

var (
	fakeSQLMu       sync.Mutex
	fakeSQLSeq      int
	fakeSQLRegistry = map[string]*fakeSQLBehavior{}
)

func init() {
	sql.Register("dbnative_fake", &fakeSQLDriver{})
}

type fakeSQLDriver struct{}

func (d *fakeSQLDriver) Open(name string) (driver.Conn, error) {
	fakeSQLMu.Lock()
	b := fakeSQLRegistry[name]
	fakeSQLMu.Unlock()
	if b == nil {
		return nil, fmt.Errorf("unknown fake sql behavior %q", name)
	}
	return &fakeSQLConn{b: b}, nil
}

type fakeSQLConn struct{ b *fakeSQLBehavior }

func (c *fakeSQLConn) Prepare(query string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakeSQLConn) Close() error                              { return nil }
func (c *fakeSQLConn) Begin() (driver.Tx, error)                 { return nil, errors.New("unused") }

func (c *fakeSQLConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.b.activeQuery.Add(1)
	defer c.b.activeQuery.Add(-1)
	if c.b.onQuery != nil {
		return c.b.onQuery(ctx, query, args)
	}
	return &fakeSQLRows{}, nil
}

func (c *fakeSQLConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.b.onExec != nil {
		return c.b.onExec(ctx, query, args)
	}
	return driver.RowsAffected(0), nil
}

type fakeSQLRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *fakeSQLRows) Columns() []string { return r.cols }
func (r *fakeSQLRows) Close() error      { return nil }
func (r *fakeSQLRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func openFakeDB(t *testing.T, b *fakeSQLBehavior) *sql.DB {
	t.Helper()
	fakeSQLMu.Lock()
	fakeSQLSeq++
	name := fmt.Sprintf("fake-%d", fakeSQLSeq)
	fakeSQLRegistry[name] = b
	fakeSQLMu.Unlock()
	t.Cleanup(func() {
		fakeSQLMu.Lock()
		delete(fakeSQLRegistry, name)
		fakeSQLMu.Unlock()
	})
	db, err := sql.Open("dbnative_fake", name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// --- B044: mysqlClone waits for poll goroutine exit before returning ---

func TestB044MysqlCloneWaitsForPollGoroutineExit(t *testing.T) {
	pollStarted := make(chan struct{}, 4)
	pollCanceled := make(chan struct{})
	var pollFinished atomic.Bool
	var cloneReturned atomic.Bool
	var lateEmit atomic.Bool
	var lateQuery atomic.Bool

	var startOnce sync.Once
	var cancelOnce sync.Once
	beh := &fakeSQLBehavior{
		onQuery: func(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "CONNECTION_ID") {
				return &fakeSQLRows{cols: []string{"id"}, data: [][]driver.Value{{int64(42)}}}, nil
			}
			if strings.Contains(query, "clone_progress") {
				if cloneReturned.Load() {
					lateQuery.Store(true)
				}
				startOnce.Do(func() { close(pollStarted) })
				<-ctx.Done()
				cancelOnce.Do(func() { close(pollCanceled) })
				// 故意延迟一小段时间再返回，确保 mysqlClone 必须等待轮询协程彻底退出后才能返回
				time.Sleep(40 * time.Millisecond)
				pollFinished.Store(true)
				return nil, ctx.Err()
			}
			return &fakeSQLRows{}, nil
		},
		onExec: func(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
			if strings.HasPrefix(query, "CLONE INSTANCE") {
				select {
				case <-pollStarted:
				case <-time.After(3 * time.Second):
					return nil, errors.New("轮询协程未启动")
				}
			}
			return driver.RowsAffected(0), nil
		},
	}
	targetDB := openFakeDB(t, beh)
	tr := &transfer{
		spec: proto.DBTransfer{
			Engine:    "mysql",
			Scope:     "instance",
			Threads:   4,
			Directory: "/var/lib/mysql-clone",
			Source:    proto.DBEndpoint{Host: "10.0.0.1", Port: 3306, User: "donor", Password: "p", TLS: "off"},
		},
		target:            targetDB,
		clonePollInterval: 5 * time.Millisecond,
		output: func(e proto.DBTransferEvent) {
			if cloneReturned.Load() {
				lateEmit.Store(true)
			}
		},
	}

	if err := tr.mysqlClone(context.Background()); err != nil {
		t.Fatalf("mysqlClone 失败：%v", err)
	}
	cloneReturned.Store(true)

	if !pollFinished.Load() {
		t.Fatal("mysqlClone 在轮询协程彻底退出前就已返回")
	}
	select {
	case <-pollCanceled:
	default:
		t.Fatal("mysqlClone 返回前未取消正在进行的轮询查询上下文")
	}
	if lateQuery.Load() || lateEmit.Load() {
		t.Fatalf("mysqlClone 返回后仍存在并发查询或事件输出：lateQuery=%v lateEmit=%v", lateQuery.Load(), lateEmit.Load())
	}
}

// --- B053: checkTempSpace distinguishes free == 0 from unsupported statfs ---

func TestB053CheckTempSpaceDistinguishesZeroFreeFromUnsupported(t *testing.T) {
	makeSourceDB := func(size int64) *sql.DB {
		return openFakeDB(t, &fakeSQLBehavior{
			onQuery: func(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
				return &fakeSQLRows{
					cols: []string{"TABLE_NAME", "DATA_LENGTH"},
					data: [][]driver.Value{{"orders", size}},
				}, nil
			},
		})
	}

	t.Run("zero-free-with-data-returns-disk-space-problem", func(t *testing.T) {
		tr := &transfer{
			spec: proto.DBTransfer{
				Engine:  "mysql",
				Scope:   "database",
				TempDir: t.TempDir(),
				Source:  proto.DBEndpoint{Database: "app"},
			},
			result: proto.DBTransferResult{Method: myDumper},
			source: makeSourceDB(100 << 20),
			diskFreeFn: func(string) (uint64, error) {
				return 0, nil
			},
		}
		err := tr.checkTempSpace(context.Background(), nil)
		var prob *proto.DBTransferProblem
		if !errors.As(err, &prob) || prob.Code != "disk-space" {
			t.Fatalf("free==0 且 err==nil 应返回 disk-space 预检错误，实际：%v", err)
		}
		if !strings.Contains(prob.Message, "0 B") {
			t.Fatalf("错误信息应明确提示 0 B 剩余空间，实际：%s", prob.Message)
		}
	})

	t.Run("zero-free-even-with-empty-db-returns-disk-space-problem", func(t *testing.T) {
		tr := &transfer{
			spec: proto.DBTransfer{
				Engine:  "mysql",
				Scope:   "database",
				TempDir: t.TempDir(),
				Source:  proto.DBEndpoint{Database: "empty_app"},
			},
			result: proto.DBTransferResult{Method: myDumper},
			source: makeSourceDB(0),
			diskFreeFn: func(string) (uint64, error) {
				return 0, nil
			},
		}
		err := tr.checkTempSpace(context.Background(), nil)
		var prob *proto.DBTransferProblem
		if !errors.As(err, &prob) || prob.Code != "disk-space" {
			t.Fatalf("满盘 (free==0) 即使源库为 0 字节也应拦截，实际：%v", err)
		}
	})

	t.Run("unsupported-platform-skips-check", func(t *testing.T) {
		tr := &transfer{
			spec: proto.DBTransfer{
				Engine:  "mysql",
				Scope:   "database",
				TempDir: t.TempDir(),
				Source:  proto.DBEndpoint{Database: "app"},
			},
			result: proto.DBTransferResult{Method: myDumper},
			source: makeSourceDB(100 << 20),
			diskFreeFn: func(string) (uint64, error) {
				return 0, errDiskFreeUnsupported
			},
		}
		if err := tr.checkTempSpace(context.Background(), nil); err != nil {
			t.Fatalf("不支持空间检测的平台应跳过检查，实际：%v", err)
		}
	})

	t.Run("statfs-error-skips-check", func(t *testing.T) {
		tr := &transfer{
			spec: proto.DBTransfer{
				Engine:  "mysql",
				Scope:   "database",
				TempDir: t.TempDir(),
				Source:  proto.DBEndpoint{Database: "app"},
			},
			result: proto.DBTransferResult{Method: myDumper},
			source: makeSourceDB(100 << 20),
			diskFreeFn: func(string) (uint64, error) {
				return 0, errors.New("permission denied")
			},
		}
		if err := tr.checkTempSpace(context.Background(), nil); err != nil {
			t.Fatalf("statfs 失败应跳过检查，实际：%v", err)
		}
	})

	t.Run("sufficient-space-passes", func(t *testing.T) {
		tr := &transfer{
			spec: proto.DBTransfer{
				Engine:  "mysql",
				Scope:   "database",
				TempDir: t.TempDir(),
				Source:  proto.DBEndpoint{Database: "app"},
			},
			result: proto.DBTransferResult{Method: myDumper},
			source: makeSourceDB(100 << 20),
			diskFreeFn: func(string) (uint64, error) {
				return 10 << 30, nil
			},
		}
		if err := tr.checkTempSpace(context.Background(), nil); err != nil {
			t.Fatalf("空间充足不应报错：%v", err)
		}
	})

	if runtime.GOOS != "linux" {
		t.Run("non-linux-diskFree-returns-unsupported-sentinel", func(t *testing.T) {
			free, err := diskFree(t.TempDir())
			if free != 0 || !errors.Is(err, errDiskFreeUnsupported) {
				t.Fatalf("非 Linux 平台 diskFree = (%d, %v), want (0, errDiskFreeUnsupported)", free, err)
			}
		})
	}
}
