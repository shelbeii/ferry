//go:build linux

package agent

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// B139 (Linux): 构造指向真实可执行 payload 脚本的自定义 PT_INTERP 动态 ELF，
// 验证 checkELFSharedLibs 绝不执行 PT_INTERP（不会产生落盘标记文件）。
func TestB139LinuxNeverExecutesCustomPTInterp(t *testing.T) {
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "pwned-by-pt-interp")
	payload := filepath.Join(tmp, "evil-interp.sh")
	script := "#!/bin/sh\ntouch " + shellQuote(marker) + "\nexit 0\n"
	if err := os.WriteFile(payload, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	elfPath := filepath.Join(tmp, "crafted-elf")
	elfBytes := buildSyntheticELF64(syntheticELFSpec{
		machine: elf.EM_X86_64,
		interp:  payload,
		needed:  []string{"libnonexistent_b139_linux.so.1"},
	})
	if err := os.WriteFile(elfPath, elfBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{Sys: realSystem{}, Out: io.Discard}
	err := a.checkELFSharedLibs(elfPath, nil)
	if err == nil || !strings.Contains(err.Error(), "libnonexistent_b139_linux.so.1") {
		t.Fatalf("应静态报错缺库：%v", err)
	}
	if _, serr := os.Stat(marker); serr == nil {
		t.Fatal("严重安全漏洞：PT_INTERP 载荷被执行了！")
	}
}

// B141 (Linux): swupgrade 必须拒绝 in.Dir 内指向外部目录的符号链接（含 cur 与 Keep 子路径），绝不搬移或修改外部目录。
func TestB141LinuxSwUpgradeBlocksSymlinkEscape(t *testing.T) {
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()

	f := newFake(t)
	f.users = map[string]bool{"nacos": true}
	ferry := filepath.Join(f.root, "ferry")
	victimDir := filepath.Join(t.TempDir(), "victim-mysql")
	os.MkdirAll(filepath.Join(victimDir, "data"), 0o755)
	victimFile := filepath.Join(victimDir, "data", "ibdata1")
	os.WriteFile(victimFile, []byte("mysql-secret"), 0o600)

	instDir := filepath.Join(f.root, "opt", "nacos")
	os.MkdirAll(instDir, 0o755)
	// 攻击者将 cur（in.Dir/nacos）替换为指向外部目录 victimDir 的符号链接
	if err := os.Symlink(victimDir, filepath.Join(instDir, "nacos")); err != nil {
		t.Fatal(err)
	}

	in := proto.SoftwareInstance{Name: "nacos", Kind: "nacos", Title: "Nacos", Version: "1.0", Dir: instDir, Unit: swUnit("nacos"), User: "nacos", ReadyMode: "process"}
	os.MkdirAll(filepath.Join(ferry, "software"), 0o755)
	b, _ := json.Marshal(in)
	os.WriteFile(filepath.Join(ferry, "software", "nacos.json"), b, 0o644)
	os.WriteFile(filepath.Join(f.unitDir, swUnit("nacos")), []byte(ManagedMarker+"\n[Service]\nExecStart=/bin/true\n"), 0o644)

	stage := filepath.Join(f.root, ".ferry", "incoming", "u-sym")
	os.MkdirAll(stage, 0o755)
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	w, _ := zw.Create("nacos/bin/run")
	w.Write([]byte("ok"))
	zw.Close()
	pkgPath := filepath.Join(stage, "nacos.zip")
	os.WriteFile(pkgPath, zipBuf.Bytes(), 0o644)
	sum := sha256.Sum256(zipBuf.Bytes())

	r := exec1(t, f, "swupgrade", &proto.Request{
		Root: f.root, FerryDir: ferry, Stage: stage,
		Install: &proto.SoftwarePlan{
			Name: "nacos", Version: "2.0", Keep: []string{"nacos/data"},
			Package: &proto.PlanPackage{File: "nacos.zip", SHA256: hex.EncodeToString(sum[:]), Size: int64(zipBuf.Len()), Format: "zip", Strip: 1, Into: "nacos"},
		},
	})
	if r.result.RC == proto.CodeOK {
		t.Fatalf("指向外部目录的符号链接 cur 必须被拒绝：%s", r.result.Msg)
	}
	if got, err := os.ReadFile(victimFile); err != nil || string(got) != "mysql-secret" {
		t.Fatalf("外部受害目录绝不能被搬移或破坏：%q %v", string(got), err)
	}
}

// B142 (Linux): checkSoftwareExec 绝不跟随安装目录内的符号链接执行 os.Chmod 或 fixScriptCRLF 写外部文件。
func TestB142LinuxCheckSoftwareExecBlocksSymlinkChmodAndCRLF(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard}
	outside := t.TempDir()
	secret := filepath.Join(outside, "shadow-like")
	if err := os.WriteFile(secret, []byte("#!/bin/sh\r\nroot:hash\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	instDir := filepath.Join(t.TempDir(), "app")
	os.MkdirAll(instDir, 0o755)
	symExec := filepath.Join(instDir, "server")
	if err := os.Symlink(secret, symExec); err != nil {
		t.Fatal(err)
	}

	pl := &proto.SoftwarePlan{Name: "app", Dir: instDir, User: "app", Exec: symExec}
	if err := a.checkSoftwareExec(pl); err == nil {
		t.Fatal("指向安装目录外敏感文件的符号链接必须被拒绝")
	}
	st, err := os.Stat(secret)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("绝不能篡改外部敏感文件权限：got=%o want=600", st.Mode().Perm())
	}
	data, _ := os.ReadFile(secret)
	if !bytes.Contains(data, []byte("\r\n")) {
		t.Fatal("fixScriptCRLF 不得跟随符号链接改写外部文件")
	}
}

// B143 (Linux): ferry.env 与 writeFiles(ready) 必须拦截非 root in.Dir 内的符号链接逃逸。
func TestB143LinuxSwEnvAndWriteFilesReadyBlockSymlinks(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard}
	outside := t.TempDir()
	otherSecret := filepath.Join(outside, "secrets.env")
	os.WriteFile(otherSecret, []byte("DB_PASS=super-secret\n"), 0o600)

	instDir := filepath.Join(t.TempDir(), "myapp")
	os.MkdirAll(instDir, 0o755)

	// 1. ferry.env 被掉包为指向其他应用 secrets.env 的符号链接
	if err := os.Symlink(otherSecret, filepath.Join(instDir, "ferry.env")); err != nil {
		t.Fatal(err)
	}
	if m, err := readSwEnvFileInDir(instDir); err == nil || len(m) != 0 {
		t.Fatalf("readSwEnvFileInDir 必须拒绝符号链接 ferry.env：m=%v err=%v", m, err)
	}
	if err := verifySwEnvFileSafe(instDir); err == nil {
		t.Fatal("verifySwEnvFileSafe 必须拒绝符号链接 ferry.env")
	}
	if err := writeSwEnvFileInDir(f, instDir, []byte("X=1\n")); err == nil {
		t.Fatal("writeSwEnvFileInDir 必须拒绝覆盖符号链接 ferry.env")
	}
	if got, _ := os.ReadFile(otherSecret); string(got) != "DB_PASS=super-secret\n" {
		t.Fatalf("外部 secrets.env 不得被修改：%q", string(got))
	}

	// 2. writeFiles(ready) 中 ${dir}/tmp 被替换为指向外部目录的符号链接
	if err := os.Symlink(outside, filepath.Join(instDir, "tmp")); err != nil {
		t.Fatal(err)
	}
	pl := &proto.SoftwarePlan{
		Name: "mysql", Dir: instDir, User: "svc",
		Files: []proto.PlanFile{{Path: filepath.Join(instDir, "tmp", "ferry-check.cnf"), Content: "[client]\n", Mode: 0o600, At: "ready"}},
	}
	if err := a.writeFiles(pl, "ready"); err == nil {
		t.Fatal("writeFiles(ready) 必须拒绝符号链接中间目录")
	}
	if _, err := os.Stat(filepath.Join(outside, "ferry-check.cnf")); err == nil {
		t.Fatal("绝不能通过符号链接在外部目录写入文件")
	}
}

// B144 (Linux): 进程目录内的 FIFO 与 /dev/zero 符号链接绝不能阻塞或 OOM root agent。
func TestB144LinuxFIFONoBlockAndDevZeroNoOOM(t *testing.T) {
	procRoot := t.TempDir()
	fifoProps := filepath.Join(procRoot, "hang.properties")
	fifoJar := filepath.Join(procRoot, "hang.jar")
	if err := syscall.Mkfifo(fifoProps, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifoJar, 0o644); err != nil {
		t.Fatal(err)
	}
	panelDir := filepath.Join(procRoot, "www", "server", "panel", "data")
	os.MkdirAll(panelDir, 0o755)
	if err := os.Symlink("/dev/zero", filepath.Join(panelDir, "port.pl")); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		s := webSrc{root: procRoot, env: func() map[string]string { return nil }}
		_ = s.readProps([]string{"/hang.properties"})
		_ = s.readFile("/www/server/panel/data/port.pl")
		_ = manifestVersionInRoot(procRoot, "/hang.jar")
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("读取 FIFO 或 /dev/zero 发生挂死/阻塞！")
	}
}

// B148 (Linux): newestGlobInDir 在 Linux 上必须跳过符号链接文件与符号链接目录。
func TestB148LinuxSwLogsGlobSkipsSymlinks(t *testing.T) {
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "evil.log"), []byte("leaked\n"), 0o600)

	instDir := t.TempDir()
	logsDir := filepath.Join(instDir, "logs")
	os.MkdirAll(logsDir, 0o755)
	realLog := filepath.Join(logsDir, "2026-12-28.log")
	os.WriteFile(realLog, []byte("ok\n"), 0o644)
	symLog := filepath.Join(logsDir, "9999-99-99.log")
	if err := os.Symlink(filepath.Join(outside, "evil.log"), symLog); err != nil {
		t.Fatal(err)
	}
	matched, err := newestGlobInDir(instDir, "logs/*.log")
	if err != nil || matched != "logs/2026-12-28.log" {
		t.Fatalf("通配符必须跳过符号链接并选中真实文件：matched=%q err=%v", matched, err)
	}
}
