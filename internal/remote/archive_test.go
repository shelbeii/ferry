package remote

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/pkg/sftp"
)

func TestRemoteZIPRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "reports", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"reports/.hidden": "hello", "数据.txt": "世界"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := previewTestClient(t, dir)
	ctx := context.Background()
	progress := func(string) {}
	sources := []string{"reports", "数据.txt"}
	if err := c.Files().CompressFiles(ctx, sources, "backup.zip", progress); err != nil {
		t.Fatal(err)
	}
	if err := c.Files().ExtractArchive(ctx, "backup.zip", "unpacked", progress); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"reports/.hidden": "hello", "数据.txt": "世界"} {
		b, err := os.ReadFile(filepath.Join(dir, "unpacked", name))
		if err != nil || string(b) != want {
			t.Fatalf("内容 %s = %q，%v", name, b, err)
		}
	}
	if st, err := os.Stat(filepath.Join(dir, "unpacked", "reports", "empty")); err != nil || !st.IsDir() {
		t.Fatalf("空文件夹未保留：%v", err)
	}
	if err := c.Files().CompressFiles(ctx, sources, "backup.zip", progress); err == nil || !strings.Contains(err.Error(), "已经存在") {
		t.Fatalf("不能覆盖原有压缩包：%v", err)
	}
	if err := c.Files().ExtractArchive(ctx, "backup.zip", "unpacked", progress); err == nil || !strings.Contains(err.Error(), "已经存在") {
		t.Fatalf("不能覆盖原有文件夹：%v", err)
	}
	raced := filepath.Join(dir, "race.zip")
	if err := c.Files().CompressFiles(ctx, sources[:1], "race.zip", func(string) {
		if err := os.WriteFile(raced, []byte("keep"), 0o600); err != nil {
			t.Error(err)
		}
	}); err == nil {
		t.Fatal("压缩期间出现的同名文件不能被覆盖")
	}
	if b, err := os.ReadFile(raced); err != nil || string(b) != "keep" {
		t.Fatalf("同名文件被改动：%q，%v", b, err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := c.Files().ExtractArchive(cancelCtx, "backup.zip", "canceled", func(string) { cancel() }); !errors.Is(err, ErrCanceled) {
		t.Fatalf("解压应能取消：%v", err)
	}
	assertArchiveAbsent(t, dir, "canceled")
}

func TestRemoteArchiveExtraction(t *testing.T) {
	dir := t.TempDir()
	writeArchive := func(name string, write func(*os.File) error) {
		t.Helper()
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(write(f), f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	writeArchive("logs.tar.gz", func(f *os.File) error {
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: "./logs/app.log", Mode: 0o644, Size: 3}); err != nil {
			return err
		}
		_, err := tw.Write([]byte("log"))
		return errors.Join(err, tw.Close(), gz.Close())
	})
	writeArchive("bad.zip", func(f *os.File) error {
		z := zip.NewWriter(f)
		if _, err := z.Create("ordinary.txt"); err != nil {
			return err
		}
		if _, err := z.CreateHeader(&zip.FileHeader{Name: "sub/../outside.txt"}); err != nil {
			return err
		}
		return z.Close()
	})
	c := previewTestClient(t, dir)
	if err := c.Files().ExtractArchive(context.Background(), "logs.tar.gz", "logs", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "logs", "logs", "app.log")); err != nil || string(b) != "log" {
		t.Fatalf("TAR.GZ 内容错误：%q，%v", b, err)
	}
	if err := c.Files().ExtractArchive(context.Background(), "bad.zip", "bad", func(string) {}); err == nil {
		t.Fatal("不安全的归档名称应被拒绝")
	}
	assertArchiveAbsent(t, dir, "bad")
	assertArchiveAbsent(t, dir, "outside.txt")
}

func assertArchiveAbsent(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == name || strings.HasPrefix(entry.Name(), ".ferry-extract-") || strings.HasPrefix(entry.Name(), ".ferry-archive-") {
			t.Errorf("操作留下了未完成的项目：%s", entry.Name())
		}
	}
}

func extractArchiveCmdToken(t *testing.T, cmd string) string {
	t.Helper()
	const marker = "'--token="
	i := strings.Index(cmd, marker)
	if i < 0 {
		t.Fatalf("远端归档命令缺少随机令牌：%s", cmd)
	}
	rest := cmd[i+len(marker):]
	end := strings.IndexByte(rest, '\'')
	if end <= 0 {
		t.Fatalf("远端归档命令令牌格式无效：%s", cmd)
	}
	return rest[:end]
}

// 远端同身份通道可用时优先在服务器端完成压缩与解压（转发进度、零 SFTP 大文件往返）；
// 远端无 python3 时无缝回退至 SFTP 实现；远端返回的业务错误（如目标已存在）直接返回不重复尝试。
func TestRemoteArchiveCommandAndFallback(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := previewTestClient(t, dir)

	// 1. 远端命令成功路径：验证进度事件与结果处理，不触发 SFTP 读写循环
	var gotCmd string
	var progressItems []string
	fc := c.Files().WithCommands(func(_ context.Context, cmd string, _ []byte, onLine func(string)) (RunResult, error) {
		gotCmd = cmd
		tok := extractArchiveCmdToken(t, cmd)
		onLine("P_" + tok + "\t{\"name\":\"a.txt\",\"done\":0,\"total\":0}")
		onLine("R_" + tok + "\t{\"ok\":true}")
		return RunResult{Code: 0}, nil
	})
	if err := fc.CompressFiles(context.Background(), []string{"/srv/a.txt"}, "/srv/out.zip", func(n string) {
		progressItems = append(progressItems, n)
	}); err != nil {
		t.Fatalf("远端压缩应成功：%v", err)
	}
	if !strings.Contains(gotCmd, "/usr/bin/python3 -I -c ") || !strings.Contains(gotCmd, "'compress'") {
		t.Fatalf("远端命令格式不对：%s", gotCmd)
	}
	if len(progressItems) != 1 || progressItems[0] != "a.txt" {
		t.Fatalf("进度未透传：%v", progressItems)
	}

	// 2. 远端返回目标已存在：直接报错，不回退 SFTP 覆盖
	fcExists := c.Files().WithCommands(func(_ context.Context, cmd string, _ []byte, onLine func(string)) (RunResult, error) {
		tok := extractArchiveCmdToken(t, cmd)
		onLine("R_" + tok + "\t{\"kind\":\"exists\",\"message\":\"/srv/out.zip 已经存在，请使用其他名字\"}")
		return RunResult{Code: 0}, nil
	})
	if err := fcExists.CompressFiles(context.Background(), []string{"/srv/a.txt"}, "/srv/out.zip", nil); err == nil || !strings.Contains(err.Error(), "已经存在") {
		t.Fatalf("远端 exists 错误应直接透传：%v", err)
	}

	// 3. 远端无 python3（退出码 127 且无 R\t 输出）：自动回退 SFTP 完成压缩与解压
	fallbackCalls := 0
	fcFallback := c.Files().WithCommands(func(_ context.Context, _ string, _ []byte, _ func(string)) (RunResult, error) {
		fallbackCalls++
		return RunResult{Code: 127, Stderr: "/usr/bin/python3: not found"}, nil
	})
	if err := fcFallback.CompressFiles(context.Background(), []string{"a.txt"}, "fb.zip", func(string) {}); err != nil {
		t.Fatalf("无 python3 时应无缝回退 SFTP 压缩：%v", err)
	}
	if err := fcFallback.ExtractArchive(context.Background(), "fb.zip", "fb-out", func(string) {}); err != nil {
		t.Fatalf("无 python3 时应无缝回退 SFTP 解压：%v", err)
	}
	if fallbackCalls != 2 {
		t.Fatalf("应各尝试一次远端通道后回退 SFTP，实际 %d 次", fallbackCalls)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "fb-out", "a.txt")); err != nil || string(b) != "hello" {
		t.Fatalf("回退解压结果不对：%q %v", b, err)
	}
}

func absSFTPTestClient(t *testing.T) *Client {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	server, err := sftp.NewServer(serverConn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clientConn.Close(); serverConn.Close(); server.Close() })
	go server.Serve()
	ftp, err := sftp.NewClientPipe(clientConn, clientConn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ftp.Close() })
	return &Client{sftp: ftp}
}

func requireSymlinkSupport(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		probeDir := t.TempDir()
		if err := os.Symlink("a", filepath.Join(probeDir, "b")); err != nil {
			t.Skipf("Windows 无符号链接权限，跳过：%v", err)
		}
	}
}

func writeTestTarGz(t *testing.T, dst string, entries []struct {
	header tar.Header
	body   string
}) {
	t.Helper()
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := e.header
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag != tar.TypeXGlobalHeader && h.Mode == 0 {
			if h.Typeflag == tar.TypeDir {
				h.Mode = 0o755
			} else {
				h.Mode = 0o644
			}
		}
		if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeRegA {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeRegA {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(tw.Close(), gz.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
}

func writeTestZip(t *testing.T, dst string, write func(*zip.Writer) error) {
	t.Helper()
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	if err := errors.Join(write(zw), zw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
}

// buildJDKLikeTarGz 模拟 BellSoft / OpenJDK Linux 安装包结构：
// 包含先于目标出现的相对软链接、先于目标出现的硬链接（含 ./ 前缀与链式硬链接）、
// 链式相对软链接、合法包内悬空软链接、PAX 全局头及可执行文件。
func buildJDKLikeTarGz(t *testing.T, archivePath string, includeSymlinks bool) {
	t.Helper()
	type entry = struct {
		header tar.Header
		body   string
	}
	entries := []entry{
		{header: tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "bellsoft-jdk-test"}}},
		{header: tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}},
		{header: tar.Header{Name: "jdk-17.0.21.1/", Typeflag: tar.TypeDir, Mode: 0o755}},
		// 硬链接故意出现在原文件之前，且使用 ./ 前缀和链式硬链接
		{header: tar.Header{Name: "jdk-17.0.21.1/legal/java.sql/LICENSE", Typeflag: tar.TypeLink, Linkname: "jdk-17.0.21.1/legal/java.logging/LICENSE"}},
		{header: tar.Header{Name: "jdk-17.0.21.1/legal/java.logging/LICENSE", Typeflag: tar.TypeLink, Linkname: "./jdk-17.0.21.1/legal/java.base/LICENSE"}},
	}
	if includeSymlinks {
		longDir := strings.Repeat("module-segment-", 8) // > 100 字节，触发 PAX/GNU 长路径与长链接头
		entries = append(entries,
			// 复现真实报错条目：java.prefs/ADDITIONAL_LICENSE_INFO 先于 java.base 出现
			entry{header: tar.Header{Name: "jdk-17.0.21.1/legal/java.prefs/ADDITIONAL_LICENSE_INFO", Typeflag: tar.TypeSymlink, Linkname: "../java.base/ADDITIONAL_LICENSE_INFO"}},
			// 显式目录条目故意晚于其子条目出现（验证目录幂等创建不误报冲突）
			entry{header: tar.Header{Name: "jdk-17.0.21.1/legal/java.prefs/", Typeflag: tar.TypeDir, Mode: 0o755}},
			// 链式相对软链接（常见于 .so 动态库版本链）
			entry{header: tar.Header{Name: "jdk-17.0.21.1/lib/libjsig.so", Typeflag: tar.TypeSymlink, Linkname: "libjsig.so.1"}},
			entry{header: tar.Header{Name: "jdk-17.0.21.1/lib/libjsig.so.1", Typeflag: tar.TypeSymlink, Linkname: "libjsig.so.1.0"}},
			// 超过 100 字节的长路径 + 长软链接目标（验证 PAX 扩展头解析）
			entry{header: tar.Header{Name: "jdk-17.0.21.1/docs/" + longDir + "/real.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "LONG-LINK-OK"},
			entry{header: tar.Header{Name: "jdk-17.0.21.1/docs/long-link", Typeflag: tar.TypeSymlink, Linkname: longDir + "/real.txt"}},
			// 合法的包内悬空相对软链接
			entry{header: tar.Header{Name: "jdk-17.0.21.1/logs/latest", Typeflag: tar.TypeSymlink, Linkname: "app.log"}},
		)
	}
	entries = append(entries,
		entry{header: tar.Header{Name: "jdk-17.0.21.1/legal/java.base/ADDITIONAL_LICENSE_INFO", Typeflag: tar.TypeReg, Mode: 0o644}, body: "GPLv2+CE"},
		entry{header: tar.Header{Name: "jdk-17.0.21.1/legal/java.base/LICENSE", Typeflag: tar.TypeReg, Mode: 0o644}, body: "OPENJDK-LICENSE"},
		entry{header: tar.Header{Name: "jdk-17.0.21.1/lib/libjsig.so.1.0", Typeflag: tar.TypeReg, Mode: 0o755}, body: "ELF-JSIG"},
		entry{header: tar.Header{Name: "jdk-17.0.21.1/bin/java", Typeflag: tar.TypeReg, Mode: 0o755}, body: "#!/bin/sh\necho java\n"},
	)
	writeTestTarGz(t, archivePath, entries)
}

func verifyJDKLikeExtraction(t *testing.T, outDir string, checkSymlinks bool) {
	t.Helper()
	// 硬链接（含先于目标与链式硬链接）
	for _, rel := range []string{
		"jdk-17.0.21.1/legal/java.base/LICENSE",
		"jdk-17.0.21.1/legal/java.logging/LICENSE",
		"jdk-17.0.21.1/legal/java.sql/LICENSE",
	} {
		b, err := os.ReadFile(filepath.Join(outDir, filepath.FromSlash(rel)))
		if err != nil || string(b) != "OPENJDK-LICENSE" {
			t.Fatalf("硬链接/普通文件 %s 读取失败：%q, %v", rel, b, err)
		}
	}
	// 可执行文件与权限
	javaBin := filepath.Join(outDir, "jdk-17.0.21.1", "bin", "java")
	if b, err := os.ReadFile(javaBin); err != nil || !strings.Contains(string(b), "echo java") {
		t.Fatalf("bin/java 内容错误：%q, %v", b, err)
	}
	if runtime.GOOS != "windows" {
		stBin, err := os.Stat(javaBin)
		if err != nil || stBin.Mode().Perm() != 0o700 {
			t.Fatalf("bin/java 权限应为 0700，实际：%o, %v", stBin.Mode().Perm(), err)
		}
		stLic, err := os.Stat(filepath.Join(outDir, "jdk-17.0.21.1", "legal", "java.base", "LICENSE"))
		if err != nil || stLic.Mode().Perm() != 0o600 {
			t.Fatalf("LICENSE 权限应为 0600，实际：%o, %v", stLic.Mode().Perm(), err)
		}
		stHard, err := os.Stat(filepath.Join(outDir, "jdk-17.0.21.1", "legal", "java.sql", "LICENSE"))
		if err != nil || !os.SameFile(stLic, stHard) {
			t.Fatalf("硬链接应指向同一 inode：%v", err)
		}
	}
	if !checkSymlinks {
		return
	}
	// 验证软链接目标字符串原样保留且可正确读取目标文件
	prefLic := filepath.Join(outDir, "jdk-17.0.21.1", "legal", "java.prefs", "ADDITIONAL_LICENSE_INFO")
	gotTarget, err := os.Readlink(prefLic)
	if err != nil || gotTarget != "../java.base/ADDITIONAL_LICENSE_INFO" {
		t.Fatalf("软链接目标错误：%q, %v", gotTarget, err)
	}
	if b, err := os.ReadFile(prefLic); err != nil || string(b) != "GPLv2+CE" {
		t.Fatalf("通过软链接读取失败：%q, %v", b, err)
	}
	// 链式相对软链接
	soLink := filepath.Join(outDir, "jdk-17.0.21.1", "lib", "libjsig.so")
	if b, err := os.ReadFile(soLink); err != nil || string(b) != "ELF-JSIG" {
		t.Fatalf("链式软链接读取失败：%q, %v", b, err)
	}
	// 超长 PAX 软链接
	longLink := filepath.Join(outDir, "jdk-17.0.21.1", "docs", "long-link")
	if b, err := os.ReadFile(longLink); err != nil || string(b) != "LONG-LINK-OK" {
		t.Fatalf("超长 PAX 软链接读取失败：%q, %v", b, err)
	}
	// 合法包内悬空软链接
	dangling := filepath.Join(outDir, "jdk-17.0.21.1", "logs", "latest")
	if got, err := os.Readlink(dangling); err != nil || got != "app.log" {
		t.Fatalf("合法悬空软链接未保留：%q, %v", got, err)
	}
}

func TestRemoteArchiveExtractHardlinksAndPAXHeaderSFTP(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "jdk-hardlinks.tar.gz")
	buildJDKLikeTarGz(t, archive, false)

	c := previewTestClient(t, dir)
	if err := c.Files().ExtractArchive(context.Background(), "jdk-hardlinks.tar.gz", "jdk-out", func(string) {}); err != nil {
		t.Fatalf("含硬链接与 PAX 头的 tar.gz 解压应成功：%v", err)
	}
	verifyJDKLikeExtraction(t, filepath.Join(dir, "jdk-out"), false)
}

func TestRemoteArchiveExtractSymlinksAndZipSFTP(t *testing.T) {
	requireSymlinkSupport(t)
	if runtime.GOOS == "windows" {
		t.Skip("absSFTPTestClient 依赖 POSIX 路径，在 Unix/Linux 环境验证 SFTP 相对软链接")
	}
	dir := t.TempDir()
	archive := filepath.Join(dir, "bellsoft-jdk17.tar.gz")
	buildJDKLikeTarGz(t, archive, true)

	c := absSFTPTestClient(t)
	outTar := filepath.Join(dir, "jdk-unpacked")
	if err := c.Files().ExtractArchive(context.Background(), archive, outTar, func(string) {}); err != nil {
		t.Fatalf("SFTP 通道解压含软/硬链接的 JDK tar.gz 失败：%v", err)
	}
	verifyJDKLikeExtraction(t, outTar, true)

	// 验证含相对软链接的 .zip 解压
	zipPath := filepath.Join(dir, "with-symlink.zip")
	writeTestZip(t, zipPath, func(zw *zip.Writer) error {
		hLink := &zip.FileHeader{Name: "app/bin/run"}
		hLink.SetMode(os.ModeSymlink | 0o777)
		wLink, err := zw.CreateHeader(hLink)
		if err != nil {
			return err
		}
		if _, err := wLink.Write([]byte("../lib/run.sh")); err != nil {
			return err
		}
		hFile := &zip.FileHeader{Name: "app/lib/run.sh"}
		hFile.SetMode(0o755)
		wFile, err := zw.CreateHeader(hFile)
		if err != nil {
			return err
		}
		_, err = wFile.Write([]byte("#!/bin/sh\necho ok\n"))
		return err
	})
	outZip := filepath.Join(dir, "zip-unpacked")
	if err := c.Files().ExtractArchive(context.Background(), zipPath, outZip, func(string) {}); err != nil {
		t.Fatalf("SFTP 通道解压含软链接的 zip 失败：%v", err)
	}
	linkPath := filepath.Join(outZip, "app", "bin", "run")
	if got, err := os.Readlink(linkPath); err != nil || got != "../lib/run.sh" {
		t.Fatalf("zip 软链接目标不对：%q, %v", got, err)
	}
	if b, err := os.ReadFile(linkPath); err != nil || !strings.Contains(string(b), "echo ok") {
		t.Fatalf("通过 zip 软链接读取失败：%q, %v", b, err)
	}
}

func runMaliciousArchiveCases(t *testing.T, dir string, extract func(src, dst string) error) {
	t.Helper()
	type tarCase struct {
		name    string
		entries []struct {
			header tar.Header
			body   string
		}
		wantErr string
	}
	type entry = struct {
		header tar.Header
		body   string
	}
	cases := []tarCase{
		{
			name: "absolute-symlink",
			entries: []entry{
				{header: tar.Header{Name: "a/evil", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
			},
			wantErr: "指向外部",
		},
		{
			name: "escaping-relative-symlink",
			entries: []entry{
				{header: tar.Header{Name: "a/evil", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"}},
			},
			wantErr: "指向外部",
		},
		{
			name: "chained-dangling-symlink-escape",
			entries: []entry{
				{header: tar.Header{Name: "a/b/c/", Typeflag: tar.TypeDir}},
				{header: tar.Header{Name: "a/b/c/up1", Typeflag: tar.TypeSymlink, Linkname: "../../.."}},
				{header: tar.Header{Name: "a/b/c/esc", Typeflag: tar.TypeSymlink, Linkname: "up1/notyet/../../../etc/passwd"}},
			},
			wantErr: "指向外部",
		},
		{
			name: "multi-hop-parent-symlink-escape",
			entries: []entry{
				{header: tar.Header{Name: "a/b/up", Typeflag: tar.TypeSymlink, Linkname: ".."}},
				{header: tar.Header{Name: "a/up2", Typeflag: tar.TypeSymlink, Linkname: ".."}},
				{header: tar.Header{Name: "a/b/esc", Typeflag: tar.TypeSymlink, Linkname: "up/up2/../etc/passwd"}},
			},
			wantErr: "指向外部",
		},
		{
			name: "symlink-loop",
			entries: []entry{
				{header: tar.Header{Name: "a/l1", Typeflag: tar.TypeSymlink, Linkname: "l2"}},
				{header: tar.Header{Name: "a/l2", Typeflag: tar.TypeSymlink, Linkname: "l1"}},
			},
			wantErr: "环路",
		},
		{
			name: "symlink-dir-collision-sym-first",
			entries: []entry{
				{header: tar.Header{Name: "a/sub", Typeflag: tar.TypeSymlink, Linkname: ".."}},
				{header: tar.Header{Name: "a/sub/evil.txt", Typeflag: tar.TypeReg}, body: "boom"},
			},
			wantErr: "冲突",
		},
		{
			name: "symlink-dir-collision-reg-first",
			entries: []entry{
				{header: tar.Header{Name: "a/sub/evil.txt", Typeflag: tar.TypeReg}, body: "boom"},
				{header: tar.Header{Name: "a/sub", Typeflag: tar.TypeSymlink, Linkname: ".."}},
			},
			wantErr: "冲突",
		},
		{
			name: "hardlink-outside",
			entries: []entry{
				{header: tar.Header{Name: "a/h", Typeflag: tar.TypeLink, Linkname: "../outside"}},
			},
			wantErr: "指向外部",
		},
		{
			name: "hardlink-absolute",
			entries: []entry{
				{header: tar.Header{Name: "a/h", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"}},
			},
			wantErr: "指向外部",
		},
		{
			name: "hardlink-to-symlink",
			entries: []entry{
				{header: tar.Header{Name: "a/base.txt", Typeflag: tar.TypeReg}, body: "ok"},
				{header: tar.Header{Name: "a/sym", Typeflag: tar.TypeSymlink, Linkname: "base.txt"}},
				{header: tar.Header{Name: "a/hard", Typeflag: tar.TypeLink, Linkname: "a/sym"}},
			},
			wantErr: "非普通文件",
		},
		{
			name: "hardlink-to-dir",
			entries: []entry{
				{header: tar.Header{Name: "a/dir/", Typeflag: tar.TypeDir}},
				{header: tar.Header{Name: "a/hard", Typeflag: tar.TypeLink, Linkname: "a/dir"}},
			},
			wantErr: "非普通文件",
		},
		{
			name: "hardlink-missing-target",
			entries: []entry{
				{header: tar.Header{Name: "a/hard", Typeflag: tar.TypeLink, Linkname: "a/missing.txt"}},
			},
			wantErr: "非普通文件",
		},
		{
			name: "hardlink-loop",
			entries: []entry{
				{header: tar.Header{Name: "a/h1", Typeflag: tar.TypeLink, Linkname: "a/h2"}},
				{header: tar.Header{Name: "a/h2", Typeflag: tar.TypeLink, Linkname: "a/h1"}},
			},
			wantErr: "循环硬链接",
		},
		{
			name: "unsupported-fifo",
			entries: []entry{
				{header: tar.Header{Name: "a/pipe", Typeflag: tar.TypeFifo, Mode: 0o600}},
			},
			wantErr: "不支持的文件类型",
		},
		{
			name: "root-slash-dir",
			entries: []entry{
				{header: tar.Header{Name: "/", Typeflag: tar.TypeDir}},
			},
			wantErr: "不支持的路径",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(dir, tc.name+".tar.gz")
			dst := filepath.Join(dir, "out-"+tc.name)
			writeTestTarGz(t, src, tc.entries)
			err := extract(src, dst)
			if err == nil {
				t.Fatalf("恶意归档 %s 必须被拒绝", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("恶意归档 %s 报错不符合预期：got=%v want~=%q", tc.name, err, tc.wantErr)
			}
			assertArchiveAbsent(t, dir, "out-"+tc.name)
		})
	}

	t.Run("zip-chained-symlink-escape", func(t *testing.T) {
		src := filepath.Join(dir, "evil-chain.zip")
		dst := filepath.Join(dir, "out-evil-chain")
		writeTestZip(t, src, func(zw *zip.Writer) error {
			h1 := &zip.FileHeader{Name: "a/b/c/up1"}
			h1.SetMode(os.ModeSymlink | 0o777)
			w1, err := zw.CreateHeader(h1)
			if err != nil {
				return err
			}
			if _, err := w1.Write([]byte("../../..")); err != nil {
				return err
			}
			h2 := &zip.FileHeader{Name: "a/b/c/esc"}
			h2.SetMode(os.ModeSymlink | 0o777)
			w2, err := zw.CreateHeader(h2)
			if err != nil {
				return err
			}
			_, err = w2.Write([]byte("up1/notyet/../../../etc/passwd"))
			return err
		})
		err := extract(src, dst)
		if err == nil || !strings.Contains(err.Error(), "指向外部") {
			t.Fatalf("ZIP 链式软链逃逸必须被拒绝：%v", err)
		}
		assertArchiveAbsent(t, dir, "out-evil-chain")
	})

	t.Run("zip-oversized-symlink-target", func(t *testing.T) {
		src := filepath.Join(dir, "oversized-sym.zip")
		dst := filepath.Join(dir, "out-oversized-sym")
		writeTestZip(t, src, func(zw *zip.Writer) error {
			h := &zip.FileHeader{Name: "a/sym"}
			h.SetMode(os.ModeSymlink | 0o777)
			w, err := zw.CreateHeader(h)
			if err != nil {
				return err
			}
			_, err = w.Write([]byte(strings.Repeat("a", maxArchiveSymlinkTargetLen+10)))
			return err
		})
		err := extract(src, dst)
		if err == nil || !strings.Contains(err.Error(), "过长") {
			t.Fatalf("超长 ZIP 软链目标必须被拒绝：%v", err)
		}
		assertArchiveAbsent(t, dir, "out-oversized-sym")
	})
}

func TestRemoteArchiveSecurityRejectionsSFTP(t *testing.T) {
	dir := t.TempDir()
	c := previewTestClient(t, dir)
	runMaliciousArchiveCases(t, dir, func(src, dst string) error {
		return c.Files().ExtractArchive(context.Background(), filepath.Base(src), filepath.Base(dst), func(string) {})
	})
}

// TestRemoteArchivePythonScriptEndToEnd 在具备 /usr/bin/python3 的 Unix/Linux 环境（含 Docker CI）
// 直接执行嵌入的 file_archive_linux.py，全链路验证 JDK 样式 tar.gz、含软链 zip 以及全部安全越界用例。
func TestRemoteArchivePythonScriptEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file_archive_linux.py 仅运行在远端 Linux 宿主机")
	}
	pyBin := "/usr/bin/python3"
	if _, err := os.Stat(pyBin); err != nil {
		if found, lerr := exec.LookPath("python3"); lerr == nil {
			pyBin = found
		} else {
			t.Skip("当前环境未安装 python3，跳过远端脚本端到端测试")
		}
	}

	dir := t.TempDir()
	c := absSFTPTestClient(t)
	fc := c.Files().WithCommands(func(ctx context.Context, cmd string, stdin []byte, onLine func(string)) (RunResult, error) {
		actualCmd := cmd
		if pyBin != "/usr/bin/python3" {
			actualCmd = strings.Replace(actualCmd, "/usr/bin/python3", pyBin, 1)
		}
		ex := exec.CommandContext(ctx, "/bin/sh", "-c", actualCmd)
		if len(stdin) > 0 {
			ex.Stdin = strings.NewReader(string(stdin))
		}
		stdout, err := ex.StdoutPipe()
		if err != nil {
			return RunResult{}, err
		}
		stderr, err := ex.StderrPipe()
		if err != nil {
			return RunResult{}, err
		}
		if err := ex.Start(); err != nil {
			return RunResult{}, err
		}
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			if onLine != nil {
				onLine(sc.Text())
			}
		}
		errBytes, _ := io.ReadAll(stderr)
		waitErr := ex.Wait()
		code := 0
		if waitErr != nil {
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				code = ee.ExitCode()
			} else {
				return RunResult{Stderr: string(errBytes)}, waitErr
			}
		}
		return RunResult{Code: code, Stderr: string(errBytes)}, nil
	})

	// 1. 验证 JDK 风格 tar.gz（含相对软链接、硬链接、链式链接、悬空软链、PAX 全局头）
	jdkTar := filepath.Join(dir, "bellsoft-jdk17.0.21.1+5-linux-aarch64.tar.gz")
	buildJDKLikeTarGz(t, jdkTar, true)
	jdkOut := filepath.Join(dir, "jdk-out")
	var progress []string
	if err := fc.ExtractArchive(context.Background(), jdkTar, jdkOut, func(name string) {
		progress = append(progress, name)
	}); err != nil {
		t.Fatalf("远端 Python 脚本解压 JDK tar.gz 失败：%v", err)
	}
	if len(progress) == 0 {
		t.Fatal("远端 Python 解压未上报任何文件进度")
	}
	verifyJDKLikeExtraction(t, jdkOut, true)

	// 2. 验证含相对软链接的 .zip
	zipSrc := filepath.Join(dir, "app-links.zip")
	writeTestZip(t, zipSrc, func(zw *zip.Writer) error {
		h1 := &zip.FileHeader{Name: "app/current"}
		h1.SetMode(os.ModeSymlink | 0o777)
		w1, err := zw.CreateHeader(h1)
		if err != nil {
			return err
		}
		if _, err := w1.Write([]byte("releases/v1")); err != nil {
			return err
		}
		h2 := &zip.FileHeader{Name: "app/releases/v1/hello.txt"}
		h2.SetMode(0o644)
		w2, err := zw.CreateHeader(h2)
		if err != nil {
			return err
		}
		_, err = w2.Write([]byte("hello-zip-symlink"))
		return err
	})
	zipOut := filepath.Join(dir, "zip-out")
	if err := fc.ExtractArchive(context.Background(), zipSrc, zipOut, func(string) {}); err != nil {
		t.Fatalf("远端 Python 脚本解压含软链 zip 失败：%v", err)
	}
	if b, err := os.ReadFile(filepath.Join(zipOut, "app", "current", "hello.txt")); err != nil || string(b) != "hello-zip-symlink" {
		t.Fatalf("通过 zip 目录软链读取失败：%q, %v", b, err)
	}

	// 3. 验证全部恶意越界/环路/冲突/非法类型归档均被 Python 脚本拒绝且不留残留
	secDir := filepath.Join(dir, "sec")
	if err := os.MkdirAll(secDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runMaliciousArchiveCases(t, secDir, func(src, dst string) error {
		return fc.ExtractArchive(context.Background(), src, dst, func(string) {})
	})
}
