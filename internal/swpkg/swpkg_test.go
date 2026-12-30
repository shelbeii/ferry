package swpkg

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/swtpl"
)

func TestIdentify(t *testing.T) {
	tpls := swtpl.Builtin()
	cases := map[string]string{
		"sentinel-dashboard-1.8.10.jar":                      "sentinel 1.8.10",
		"nacos-server-3.2.4.tar.gz":                          "nacos 3.2.4",
		"mysql-8.4.10-linux-glibc2.17-x86_64-minimal.tar.xz": "mysql 8.4.10",
		"mysql-8.4.10-linux-glibc2.28-aarch64.tar.xz":        " ",
		"nacos-server-3.2.4.zip":                             " ",
		"minio":                                              " ",
	}
	for name, want := range cases {
		tp, v, _ := Identify(name, tpls)
		if got := tp + " " + v; got != want {
			t.Errorf("%s → %q，期望 %q", name, got, want)
		}
	}
}

func TestRewrite(t *testing.T) {
	s := Sources{GitHubMirror: "https://ghfast.top/", MySQL: "https://mirror.local/mysql/"}
	if u := s.Rewrite("https://github.com/a/b"); u != "https://ghfast.top/https://github.com/a/b" {
		t.Error(u)
	}
	if u := s.Rewrite("https://cdn.mysql.com/Downloads/x"); u != "https://mirror.local/mysql/Downloads/x" {
		t.Error(u)
	}
	if !Less("1.8.9", "1.8.10") || Less("3.2.4", "3.2.4") {
		t.Error("Less 不对")
	}
}

func TestImportAndFind(t *testing.T) {
	tpls := swtpl.Builtin()
	src, lib := t.TempDir(), t.TempDir()
	jar := filepath.Join(src, "sentinel-dashboard-1.8.10.jar")
	f, _ := os.Create(jar)
	z := zip.NewWriter(f)
	w, _ := z.Create("BOOT-INF/classes/com/alibaba/csp/sentinel/dashboard/App.class")
	w.Write([]byte("x"))
	z.Close()
	f.Close()
	tgz := filepath.Join(src, "nacos-server-3.2.4.tar.gz")
	f, _ = os.Create(tgz)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "nacos/target/nacos-server.jar", Mode: 0o644, Size: 1})
	tw.Write([]byte("x"))
	tw.Close()
	gz.Close()
	f.Close()
	// 自定义安装包：任意程序
	bin := filepath.Join(src, "myserver")
	os.WriteFile(bin, []byte("\x7fELF fake"), 0o755)
	for _, p := range []string{jar, tgz, bin} {
		if _, err := Import(p, lib, tpls); err != nil {
			t.Fatal(err)
		}
	}
	if m := Find(lib, "nacos", ""); m == nil || m.Version != "3.2.4" {
		t.Errorf("Find nacos：%+v", m)
	}
	if m := FindFile(lib, "myserver"); m == nil || m.Template != "" {
		t.Errorf("自定义安装包：%+v", m)
	}
	// 文件名对、内容不对
	bad := filepath.Join(src, "nacos-server-3.2.5.tar.gz")
	os.WriteFile(bad, []byte("<html>"), 0o644)
	if _, err := Import(bad, lib, tpls); err == nil {
		t.Error("坏的安装包应当拒绝")
	}
	if err := Remove(lib, "sentinel-dashboard-1.8.10.jar"); err != nil || len(List(lib)) != 2 {
		t.Errorf("Remove：%v %d", err, len(List(lib)))
	}
}

// 联网查最新版本：FERRY_NET_TEST=1 go test ./internal/swpkg -run Latest -v
func TestLatestNet(t *testing.T) {
	if os.Getenv("FERRY_NET_TEST") == "" {
		t.Skip("需要联网")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, tp := range swtpl.Builtin() {
		for _, v := range tp.Variants {
			if v.Package == nil || v.Package.URL == "" {
				continue
			}
			ver, err := Latest(ctx, Sources{}, v.Package)
			t.Logf("%s：%s %v", tp.ID, ver, err)
			if err != nil {
				t.Error(err)
			}
		}
	}
}

// 列出时按文件内容写明类型（Linux 程序的架构、脚本、不是 Linux 程序），这些不存进记录。
func TestListDescribe(t *testing.T) {
	src, lib := t.TempDir(), t.TempDir()
	ehdr := make([]byte, 64)
	copy(ehdr, "\x7fELF")
	ehdr[elf.EI_CLASS], ehdr[elf.EI_DATA], ehdr[elf.EI_VERSION] = byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(ehdr[16:], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(ehdr[18:], uint16(elf.EM_AARCH64))
	binary.LittleEndian.PutUint32(ehdr[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(ehdr[52:], 64)
	files := map[string][]byte{"minio": ehdr, "run": []byte("#!/bin/sh\n"), "tool.exe": []byte("MZ\x90\x00")}
	for name, b := range files {
		p := filepath.Join(src, name)
		os.WriteFile(p, b, 0o644)
		m, err := Import(p, lib, nil)
		if err != nil {
			t.Fatal(err)
		}
		if name == "minio" && (m.Arch != "arm64" || m.Desc != "Linux 程序（arm64）") {
			t.Errorf("导入返回的也要写明类型：%+v", m)
		}
	}
	want := map[string]string{"minio": "Linux 程序（arm64）", "run": "脚本", "tool.exe": "不是 Linux 程序"}
	for _, m := range List(lib) {
		if m.Format != "binary" || m.Desc != want[m.File] {
			t.Errorf("%s：format=%s desc=%s", m.File, m.Format, m.Desc)
		}
	}
	b, _ := os.ReadFile(metaFile(lib, "minio"))
	var rec map[string]any
	json.Unmarshal(b, &rec)
	for _, k := range []string{"arch", "desc", "format", "path"} {
		if _, ok := rec[k]; ok {
			t.Errorf("记录里不该存 %s：%s", k, b)
		}
	}
}

func makeTestTarGz(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParseMD5Checksum(t *testing.T) {
	const (
		h1 = "d41d8cd98f00b204e9800998ecf8427e"
		h2 = "0123456789abcdef0123456789abcdef"
	)
	valid := []struct {
		name string
		raw  string
		file string
		want string
	}{
		{"bare_lower", h1 + "\n", "pkg.tar.gz", h1},
		{"bare_upper_bom", "\xef\xbb\xbf  " + strings.ToUpper(h1) + " \r\n", "pkg.tar.gz", h1},
		{"gnu_spaces", h1 + "  nacos-server-3.2.4.tar.gz\n", "nacos-server-3.2.4.tar.gz", h1},
		{"gnu_binary_star", h1 + " *nacos-server-3.2.4.tar.gz\n", "nacos-server-3.2.4.tar.gz", h1},
		{"bsd_spaces", "MD5 (nacos-server-3.2.4.tar.gz) = " + strings.ToUpper(h1) + "\n", "nacos-server-3.2.4.tar.gz", h1},
		{"openssl_compact", "MD5(nacos-server-3.2.4.tar.gz)= " + h1, "nacos-server-3.2.4.tar.gz", h1},
		{"multiline_gnu", h2 + "  other.zip\n" + h1 + "  dist/nacos-server-3.2.4.tar.gz\n", "nacos-server-3.2.4.tar.gz", h1},
		{"multiline_bsd", "MD5 (other.zip) = " + h2 + "\nMD5 (nacos-server-3.2.4.tar.gz) = " + h1 + "\n", "nacos-server-3.2.4.tar.gz", h1},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseMD5Checksum([]byte(tc.raw), tc.file)
			if err != nil {
				t.Fatalf("parseMD5Checksum 意外失败：%v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	invalid := []struct {
		name string
		raw  string
		file string
	}{
		{"empty", "", "pkg.tar.gz"},
		{"whitespace_only", "  \r\n\t ", "pkg.tar.gz"},
		{"html_error_page", "<html><head><title>404</title></head><body>Not Found</body></html>", "pkg.tar.gz"},
		{"html_with_stray_hex", "<html><body>\n" + h1 + "\n</body></html>", "pkg.tar.gz"},
		{"non_hex_32", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz  pkg.tar.gz", "pkg.tar.gz"},
		{"too_short_31", h1[:31] + "  pkg.tar.gz", "pkg.tar.gz"},
		{"sha256_64", h1 + h2 + "  pkg.tar.gz", "pkg.tar.gz"},
		{"multiline_missing_target", h2 + "  other.zip\n" + h1 + "  another.tar.gz\n", "pkg.tar.gz"},
		{"multiline_conflicting", h1 + "  pkg.tar.gz\n" + h2 + "  pkg.tar.gz\n", "pkg.tar.gz"},
	}
	for _, tc := range invalid {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			if got, err := parseMD5Checksum([]byte(tc.raw), tc.file); err == nil {
				t.Fatalf("期望拒绝无效校验文件，但解析出 %q", got)
			}
		})
	}
}

func TestDownloadMD5VerificationFailClosed(t *testing.T) {
	archiveBytes := makeTestTarGz(t, map[string]string{
		"nacos/target/nacos-server.jar": "jar-body",
	})
	sumArr := md5.Sum(archiveBytes)
	goodMD5 := hex.EncodeToString(sumArr[:])
	badMD5 := strings.Repeat("0", 32)
	if badMD5 == goodMD5 {
		badMD5 = strings.Repeat("1", 32)
	}

	var md5Status int
	var md5Body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pkg/nacos-server-3.2.4.tar.gz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(archiveBytes)
		case "/pkg/nacos-server-3.2.4.tar.gz.md5":
			w.WriteHeader(md5Status)
			_, _ = w.Write([]byte(md5Body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	basePkg := func(md5URL string) *swtpl.Package {
		return &swtpl.Package{
			URL:    srv.URL + "/pkg/nacos-server-${version}.tar.gz",
			File:   "nacos-server-${version}.tar.gz",
			Format: "tar.gz",
			Strip:  1,
			Check:  "target/nacos-server.jar",
			MD5URL: md5URL,
		}
	}

	// 1. GNU 与 BSD 格式均通过校验并成功入库
	for _, tc := range []struct {
		name string
		body string
	}{
		{"gnu_match", goodMD5 + "  nacos-server-3.2.4.tar.gz\n"},
		{"bsd_match", "MD5 (nacos-server-3.2.4.tar.gz) = " + strings.ToUpper(goodMD5) + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md5Status = http.StatusOK
			md5Body = tc.body
			lib := t.TempDir()
			m, err := Download(context.Background(), Sources{}, "nacos", basePkg(srv.URL+"/pkg/nacos-server-${version}.tar.gz.md5"), "3.2.4", lib, nil)
			if err != nil {
				t.Fatalf("合法 MD5 应下载成功：%v", err)
			}
			if m == nil || m.File != "nacos-server-3.2.4.tar.gz" {
				t.Fatalf("返回元数据异常：%+v", m)
			}
		})
	}

	// 2. fail-closed：校验请求失败、HTML 错误页、空响应、BSD 摘要不匹配、GNU 摘要不匹配、MD5URL 展开失败均必须拒绝入库
	failCases := []struct {
		name   string
		md5URL string
		status int
		body   string
	}{
		{"http_404", srv.URL + "/pkg/nacos-server-${version}.tar.gz.md5", http.StatusNotFound, "not found"},
		{"http_502", srv.URL + "/pkg/nacos-server-${version}.tar.gz.md5", http.StatusBadGateway, "bad gateway"},
		{"html_200", srv.URL + "/pkg/nacos-server-${version}.tar.gz.md5", http.StatusOK, "<html><body>mirror error</body></html>"},
		{"empty_200", srv.URL + "/pkg/nacos-server-${version}.tar.gz.md5", http.StatusOK, "   \n"},
		{"bsd_mismatch", srv.URL + "/pkg/nacos-server-${version}.tar.gz.md5", http.StatusOK, "MD5 (nacos-server-3.2.4.tar.gz) = " + badMD5 + "\n"},
		{"gnu_mismatch", srv.URL + "/pkg/nacos-server-${version}.tar.gz.md5", http.StatusOK, badMD5 + "  nacos-server-3.2.4.tar.gz\n"},
		{"expand_error", srv.URL + "/pkg/${unknown_var}.md5", http.StatusOK, goodMD5},
	}
	for _, tc := range failCases {
		t.Run("fail_closed_"+tc.name, func(t *testing.T) {
			md5Status = tc.status
			md5Body = tc.body
			lib := t.TempDir()
			m, err := Download(context.Background(), Sources{}, "nacos", basePkg(tc.md5URL), "3.2.4", lib, nil)
			if err == nil {
				t.Fatalf("期望拒绝入库，但成功返回：%+v", m)
			}
			if _, statErr := os.Stat(filepath.Join(lib, "nacos-server-3.2.4.tar.gz")); !os.IsNotExist(statErr) {
				t.Fatalf("校验失败时不应将安装包落库：%v", statErr)
			}
			if len(List(lib)) != 0 {
				t.Fatalf("校验失败时不应写入库元数据：%+v", List(lib))
			}
		})
	}
}

func TestImportAndDownloadCheckCloseError(t *testing.T) {
	wantErr := errors.New("simulated disk full on close")
	origClose := closeFile
	t.Cleanup(func() { closeFile = origClose })
	closeFile = func(f *os.File) error {
		_ = f.Close()
		return wantErr
	}

	// 1. Import 在 out.Close() 失败时返回错误并清理临时文件
	srcDir, importLib := t.TempDir(), t.TempDir()
	srcPkg := filepath.Join(srcDir, "mytool.tar.gz")
	archiveBytes := makeTestTarGz(t, map[string]string{"app/bin/mytool": "hello"})
	if err := os.WriteFile(srcPkg, archiveBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Import(srcPkg, importLib, nil); !errors.Is(err, wantErr) {
		t.Fatalf("Import 应返回 Close 错误，实际：%v", err)
	}
	if _, err := os.Stat(filepath.Join(importLib, "mytool.tar.gz")); !os.IsNotExist(err) {
		t.Fatalf("Import Close 失败后不应发布目标文件：%v", err)
	}
	if _, err := os.Stat(filepath.Join(importLib, "mytool.tar.gz.part")); !os.IsNotExist(err) {
		t.Fatalf("Import Close 失败后应清理 .part 临时文件：%v", err)
	}

	// 2. Download 在 tmp.Close() 失败时返回错误并清理临时文件
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archiveBytes)
	}))
	defer srv.Close()

	dlLib := t.TempDir()
	p := &swtpl.Package{
		URL:    srv.URL + "/mytool-${version}.tar.gz",
		File:   "mytool-${version}.tar.gz",
		Format: "tar.gz",
		Strip:  1,
		Check:  "bin/mytool",
	}
	if _, err := Download(context.Background(), Sources{}, "mytool", p, "1.0.0", dlLib, nil); !errors.Is(err, wantErr) {
		t.Fatalf("Download 应返回 Close 错误，实际：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dlLib, "mytool-1.0.0.tar.gz")); !os.IsNotExist(err) {
		t.Fatalf("Download Close 失败后不应发布目标文件：%v", err)
	}
	ents, _ := os.ReadDir(dlLib)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".download-") {
			t.Fatalf("Download Close 失败后应清理临时文件：%s", e.Name())
		}
	}
}
