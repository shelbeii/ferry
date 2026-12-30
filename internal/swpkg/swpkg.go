// Package swpkg 本机的软件安装包库：下载、导入任何安装包，按模板认出是哪个软件、哪个版本，查最新版本。
// 安装软件时 Ferry 把这里的安装包上传到服务器。
package swpkg

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/artifact"
	"github.com/captain/ferry/internal/jdk"
	"github.com/captain/ferry/internal/swtpl"
	"github.com/klauspost/compress/zstd"
)

// Sources 下载源。
type Sources struct {
	GitHubMirror string // GitHub 加速前缀，如 https://ghfast.top/
	MySQL        string // 替换 https://cdn.mysql.com 的镜像；空 = 官方
}

// Rewrite 按下载源改写地址。
func (s Sources) Rewrite(u string) string {
	if s.GitHubMirror != "" && strings.HasPrefix(u, "https://github.com/") {
		return strings.TrimRight(s.GitHubMirror, "/") + "/" + u
	}
	if s.MySQL != "" && strings.HasPrefix(u, "https://cdn.mysql.com/") {
		return strings.TrimRight(s.MySQL, "/") + strings.TrimPrefix(u, "https://cdn.mysql.com")
	}
	return u
}

// ---------------------------------------------------------------- 库

// Meta 库里的一个安装包。
type Meta struct {
	ID       string    `json:"id"`                 // 文件名
	Template string    `json:"template,omitempty"` // 认出的模板；空 = 没认出（自定义安装用）
	Version  string    `json:"version,omitempty"`
	File     string    `json:"file"`
	SHA256   string    `json:"sha256"`
	Size     int64     `json:"size"`
	Source   string    `json:"source,omitempty"`
	Added    time.Time `json:"added"`
	FullPath string    `json:"path,omitempty"`
	// 以下在列出时按文件内容填，不存进记录
	Format string `json:"format,omitempty"` // tar.gz / tar.xz / zip / jar / binary
	Arch   string `json:"arch,omitempty"`   // binary 是 Linux 程序时：amd64 / arm64
	Desc   string `json:"desc,omitempty"`   // 给人看的：Linux 程序（arm64）、tar.gz 压缩包……
	Bundle string `json:"bundle,omitempty"` // ZIP 中的离线系统包类型（rpm / deb）
}

// describe 按文件内容补上格式、程序架构。
func (m *Meta) describe() {
	m.Format = swtpl.FormatOf("", m.File)
	m.Bundle = ""
	switch m.Format {
	case "zip":
		m.Desc = "zip 压缩包"
		if preview, err := InspectArchive(context.Background(), m.FullPath, "zip", 0); err == nil && preview.Bundle != "" {
			m.Bundle = preview.Bundle
			m.Desc = strings.ToUpper(m.Bundle) + " 离线系统包"
		}
	case "jar":
		m.Desc = "jar 包"
	case "rpm":
		if FileHead(m.FullPath, 4) == "\xed\xab\xee\xdb" {
			m.Bundle = "rpm"
			m.Desc = "RPM 系统软件包"
		} else {
			m.Desc = "无效的 RPM 包"
		}
	case "deb":
		if FileHead(m.FullPath, 8) == "!<arch>\n" {
			m.Bundle = "deb"
			m.Desc = "DEB 系统软件包"
		} else {
			m.Desc = "无效的 DEB 包"
		}
	case "binary":
		arch, err := artifact.ELFArch(m.FullPath)
		switch {
		case err == nil:
			m.Arch, m.Desc = arch, "Linux 程序（"+arch+"）"
		case strings.HasPrefix(FileHead(m.FullPath, 4), "#!"):
			m.Desc = "脚本"
		case FileHead(m.FullPath, 4) == "\x7fELF":
			m.Desc = "Linux 程序（架构不支持）"
		default:
			m.Desc = "不是 Linux 程序"
		}
	default:
		m.Desc = m.Format + " 压缩包"
	}
}

// FileHead 文件开头 n 个字节（读不了时为空）。
func FileHead(p string, n int) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	b := make([]byte, n)
	k, _ := io.ReadFull(f, b)
	return string(b[:k])
}

func metaFile(dir, file string) string { return filepath.Join(dir, ".meta", file+".json") }

// List 库里的安装包（按模板、版本从新到旧）。
func List(dir string) []Meta {
	migrate(dir)
	ents, _ := os.ReadDir(filepath.Join(dir, ".meta"))
	var out []Meta
	for _, e := range ents {
		var m Meta
		b, err := os.ReadFile(filepath.Join(dir, ".meta", e.Name()))
		if err != nil || json.Unmarshal(b, &m) != nil {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, m.File)); err != nil || fi.Size() != m.Size {
			continue
		}
		m.FullPath = filepath.Join(dir, m.File)
		m.describe()
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Template != out[j].Template {
			return out[i].Template < out[j].Template
		}
		if out[i].Version != out[j].Version {
			return Less(out[j].Version, out[i].Version)
		}
		return out[i].File < out[j].File
	})
	return out
}

// migrate 0.12.7 的记录（库目录下的 <名>.meta.json，种类叫 kind）搬到 .meta 下。
func migrate(dir string) {
	old, _ := filepath.Glob(filepath.Join(dir, "*.meta.json"))
	for _, p := range old {
		var m struct {
			Meta
			Kind string `json:"kind"`
		}
		b, err := os.ReadFile(p)
		if err == nil && json.Unmarshal(b, &m) == nil && m.File != "" {
			m.Meta.Template, m.Meta.ID = m.Kind, m.File
			if save(dir, &m.Meta) != nil {
				continue
			}
		}
		os.Remove(p)
	}
}

// Find 某个模板的安装包：version 为空取最新。
func Find(dir, template, version string) *Meta {
	for _, m := range List(dir) {
		if m.Template == template && (version == "" || m.Version == version) {
			return &m
		}
	}
	return nil
}

// FindFile 按文件名找。
func FindFile(dir, file string) *Meta {
	for _, m := range List(dir) {
		if m.File == file {
			return &m
		}
	}
	return nil
}

// Remove 从库里删除。
func Remove(dir, id string) error {
	m := FindFile(dir, id)
	if m == nil {
		return fmt.Errorf("本机没有 %s", id)
	}
	os.Remove(filepath.Join(dir, m.File))
	return os.Remove(metaFile(dir, m.File))
}

// Less 按数字逐段比较版本。
func Less(a, b string) bool {
	num := func(s string) []int {
		var out []int
		for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r < '0' || r > '9' }) {
			n, _ := strconv.Atoi(p)
			out = append(out, n)
		}
		return out
	}
	x, y := num(a), num(b)
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	return len(x) < len(y)
}

// Identify 按官方文件名认出是哪个模板的安装包、哪个版本；认不出返回空。
func Identify(name string, templates []*swtpl.Template) (template, version string, pkg *swtpl.Package) {
	for _, t := range templates {
		for _, v := range t.Variants {
			if ver, ok := v.Package.MatchFile(name); ok {
				return t.ID, ver, v.Package
			}
		}
	}
	return "", "", nil
}

// Check 检查安装包：格式对不对、里面有没有 check 指定的文件（tar.xz 只看文件头）。
func Check(file, format string, strip int, check string) error {
	if strip < 0 {
		return fmt.Errorf("剥离目录层数不能为负数：%d", strip)
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	base := filepath.Base(file)
	inside := func(name string) bool {
		clean := path.Clean(strings.TrimPrefix(strings.ReplaceAll(name, "\\", "/"), "./"))
		if clean == "." || clean == "" || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
			return false
		}
		parts := strings.Split(clean, "/")
		if strip < 0 || len(parts) <= strip {
			return false
		}
		return strings.HasPrefix(strings.Join(parts[strip:], "/"), check)
	}
	switch format {
	case "jar", "zip":
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		z, err := zip.NewReader(f, fi.Size())
		if err != nil {
			return fmt.Errorf("%s 不是 %s：%w", base, format, err)
		}
		if check == "" {
			return nil
		}
		for _, e := range z.File {
			if format == "jar" && strings.Contains(e.Name, check) || format == "zip" && inside(e.Name) {
				return nil
			}
		}
		return fmt.Errorf("%s 里没有 %s：不是这个软件的安装包", base, check)
	case "tar.gz", "tar.bz2", "tar.zst", "tar":
		var r io.Reader = f
		switch format {
		case "tar.gz":
			gz, err := gzip.NewReader(f)
			if err != nil {
				return fmt.Errorf("%s 不是 tar.gz：%w", base, err)
			}
			defer gz.Close()
			r = gz
		case "tar.bz2":
			head := make([]byte, 3)
			if _, err := io.ReadFull(f, head); err != nil || !bytes.Equal(head, []byte("BZh")) {
				return fmt.Errorf("%s 不是 tar.bz2", base)
			}
			f.Seek(0, io.SeekStart)
			r = bzip2.NewReader(f)
		case "tar.zst":
			zr, err := zstd.NewReader(f)
			if err != nil {
				return fmt.Errorf("%s 不是 tar.zst：%w", base, err)
			}
			defer zr.Close()
			r = zr
		}
		tr := tar.NewReader(r)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				if check == "" {
					return nil
				}
				return fmt.Errorf("%s 里没有 %s：不是这个软件的安装包", base, check)
			}
			if err != nil {
				return fmt.Errorf("%s 已损坏：%w", base, err)
			}
			if check != "" && inside(h.Name) {
				return nil
			}
		}
	case "tar.xz":
		head := make([]byte, 6)
		if _, err := io.ReadFull(f, head); err != nil || !bytes.Equal(head, []byte{0xFD, '7', 'z', 'X', 'Z', 0}) {
			return fmt.Errorf("%s 不是 tar.xz", base)
		}
	case "rpm":
		head := make([]byte, 4)
		if _, err := io.ReadFull(f, head); err != nil || !bytes.Equal(head, []byte{0xed, 0xab, 0xee, 0xdb}) {
			return fmt.Errorf("%s 不是有效的 RPM 软件包", base)
		}
	case "deb":
		head := make([]byte, 8)
		if _, err := io.ReadFull(f, head); err != nil || string(head) != "!<arch>\n" {
			return fmt.Errorf("%s 不是有效的 DEB 软件包", base)
		}
	}
	return nil
}

// Import 把本机的安装包加入库：官方文件名的按模板认出版本并检查内容；其他的当作自定义安装包。
func Import(file, dir string, templates []*swtpl.Template) (*Meta, error) {
	name := filepath.Base(file)
	tpl, ver, pkg := Identify(name, templates)
	if pkg != nil {
		vs := swtpl.Vars{"version": ver}
		check, _ := vs.Expand(pkg.Check)
		if err := Check(file, swtpl.FormatOf(pkg.Format, name), pkg.Strip, check); err != nil {
			return nil, err
		}
	} else if err := Check(file, swtpl.FormatOf("", name), 0, ""); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, ".meta"), 0o755); err != nil {
		return nil, err
	}
	dst := filepath.Join(dir, name)
	in, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	out, err := os.Create(dst + ".part")
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(out, h), in)
	closeErr := closeFile(out)
	if err != nil {
		os.Remove(dst + ".part")
		return nil, err
	}
	if closeErr != nil {
		os.Remove(dst + ".part")
		return nil, fmt.Errorf("写入安装包失败：%w", closeErr)
	}
	if err := os.Rename(dst+".part", dst); err != nil {
		os.Remove(dst + ".part")
		return nil, err
	}
	m := &Meta{ID: name, Template: tpl, Version: ver, File: name, SHA256: hex.EncodeToString(h.Sum(nil)), Size: size, Source: "导入：" + file}
	return m, save(dir, m)
}

func save(dir string, m *Meta) error {
	m.Added = time.Now()
	m.FullPath = filepath.Join(dir, m.File)
	m.describe()
	rec := *m
	rec.FullPath, rec.Format, rec.Arch, rec.Desc, rec.Bundle = "", "", "", "", ""
	b, _ := json.MarshalIndent(rec, "", "  ")
	os.MkdirAll(filepath.Join(dir, ".meta"), 0o755)
	return os.WriteFile(metaFile(dir, m.File), b, 0o644)
}

// ---------------------------------------------------------------- 版本与下载

var noRedirect = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Latest 安装包的最新版本。GitHub 的看 releases/latest 跳转到哪个标签（不用 API：同一出口 IP 每小时只能调 60 次）；
// probe 从 fallback 起把最后一段加 1，试地址是否存在。都没有时返回 fallback。
func Latest(ctx context.Context, src Sources, p *swtpl.Package) (string, error) {
	if p == nil {
		return "", errors.New("这种装法不用安装包")
	}
	switch {
	case p.GitHub != "":
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://github.com/"+p.GitHub+"/releases/latest", nil)
		req.Header.Set("User-Agent", "ferry")
		resp, err := noRedirect.Do(req)
		if err != nil {
			return "", fmt.Errorf("查询最新版本失败：%w", err)
		}
		resp.Body.Close()
		loc := resp.Header.Get("Location")
		i := strings.LastIndex(loc, "/tag/")
		if i < 0 {
			return "", fmt.Errorf("查询最新版本失败：HTTP %d", resp.StatusCode)
		}
		v := strings.TrimPrefix(loc[i+5:], "v")
		if !validPkgVersion(v) {
			return "", fmt.Errorf("最新版本的标签格式无效：%q", loc[i+5:])
		}
		return v, nil
	case p.Probe != "" && p.Fallback != "":
		dot := strings.LastIndexByte(p.Fallback, '.')
		n, err := strconv.Atoi(p.Fallback[dot+1:])
		if dot < 0 || err != nil {
			return p.Fallback, nil
		}
		best := ""
		var lastNetErr error
		for i := n; i < n+12; i++ {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			v := p.Fallback[:dot+1] + strconv.Itoa(i)
			u, _ := swtpl.Vars{"version": v}.Expand(p.Probe)
			ok, netErr := exists(ctx, src.Rewrite(u))
			if netErr != nil {
				lastNetErr = netErr
				break
			}
			if ok {
				best = v
			} else if best != "" {
				break
			}
		}
		if best == "" {
			if lastNetErr != nil {
				return "", fmt.Errorf("查询最新版本失败：%w", lastNetErr)
			}
			return "", errors.New("查询最新版本失败：下载地址都打不开")
		}
		return best, nil
	}
	if p.Fallback != "" {
		return p.Fallback, nil
	}
	return "", errors.New("这个模板没有写怎么查最新版本：请填写版本")
}

func validPkgVersion(v string) bool {
	if v == "" || len(v) > 64 || strings.Contains(v, "..") {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			c == '.' || c == '_' || c == '+' || c == '-'
		if !ok {
			return false
		}
	}
	return v[0] != '.' && v[0] != '-'
}

func validPkgFileName(file string) bool {
	return file != "" && filepath.Base(file) == file && !strings.ContainsAny(file, "/\\\x00") && file != "." && file != ".." && !strings.Contains(file, "..")
}

func exists(ctx context.Context, u string) (bool, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	req.Header.Set("User-Agent", "ferry")
	resp, err := noRedirect.Do(req)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK, nil
}

// Download 下载某个模板的安装包（version 版本）到库里。
func Download(ctx context.Context, src Sources, template string, p *swtpl.Package, version, dir string, progress jdk.Progress) (*Meta, error) {
	if p == nil || p.URL == "" {
		return nil, swtpl.ErrNoPackage
	}
	if p.Strip < 0 {
		return nil, fmt.Errorf("剥离目录层数不能为负数：%d", p.Strip)
	}
	if !validPkgVersion(version) {
		return nil, fmt.Errorf("安装包版本号无效：%q", version)
	}
	vs := swtpl.Vars{"version": version}
	file, err := vs.Expand(p.File)
	if err != nil || file == "" {
		file = path.Base(p.URL)
		file, _ = vs.Expand(file)
	}
	if !validPkgFileName(file) {
		return nil, fmt.Errorf("安装包文件名无效：%q", file)
	}
	var urls []string
	for _, u := range append([]string{p.URL}, p.Mirrors...) {
		x, err := vs.Expand(u)
		if err != nil {
			return nil, err
		}
		urls = append(urls, src.Rewrite(x))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	var sum, used string
	var lastErr error
	for _, u := range urls {
		if err := tmp.Truncate(0); err != nil {
			lastErr = err
			break
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			lastErr = err
			break
		}
		sum, lastErr = jdk.Fetch(ctx, u, tmp, progress)
		if lastErr == nil {
			used = u
			break
		}
		if errors.Is(lastErr, context.Canceled) {
			break
		}
	}
	closeErr := closeFile(tmp)
	if lastErr != nil {
		return nil, lastErr
	}
	if closeErr != nil {
		return nil, fmt.Errorf("写入下载安装包失败：%w", closeErr)
	}
	check, _ := vs.Expand(p.Check)
	if err := Check(tmp.Name(), swtpl.FormatOf(p.Format, file), p.Strip, check); err != nil {
		return nil, fmt.Errorf("下载的文件不对（%v）：可能是下载源返回了错误页面，换个下载源或手动下载后导入", err)
	}
	if p.MD5URL != "" {
		mu, err := vs.Expand(p.MD5URL)
		if err != nil || strings.TrimSpace(mu) == "" {
			if err == nil {
				err = errors.New("校验地址为空")
			}
			return nil, fmt.Errorf("展开安装包 MD5 校验地址失败：%w", err)
		}
		b, err := jdk.Get(ctx, src.Rewrite(mu), 16<<10)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("获取安装包 MD5 校验文件失败（%w）：换个下载源或手动下载后导入", err)
		}
		want, err := parseMD5Checksum(b, file)
		if err != nil {
			return nil, fmt.Errorf("解析安装包 MD5 校验文件失败（%w）：可能是下载源返回了错误页面，换个下载源或手动下载后导入", err)
		}
		got, err := fileMD5(tmp.Name())
		if err != nil {
			return nil, fmt.Errorf("计算下载安装包 MD5 失败：%w", err)
		}
		if got != want {
			return nil, fmt.Errorf("下载的安装包校验失败（md5 %s，应为 %s），请重试", got[:min(len(got), 8)], want[:min(len(want), 8)])
		}
	}
	fi, err := os.Stat(tmp.Name())
	if err != nil {
		return nil, err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, file)); err != nil {
		return nil, err
	}
	m := &Meta{ID: file, Template: template, Version: version, File: file, SHA256: sum, Size: fi.Size(), Source: used}
	return m, save(dir, m)
}

var (
	closeFile = func(f *os.File) error { return f.Close() }
	reMD5Bare = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	reMD5GNU  = regexp.MustCompile(`^\\?([0-9a-fA-F]{32})[ \t]+\*?(.+)$`)
	reMD5BSD  = regexp.MustCompile(`^(?i:md5)[ \t]*\((.+)\)[ \t]*=[ \t]*([0-9a-fA-F]{32})$`)
)

// parseMD5Checksum 严格解析 MD5 校验文件，同时兼容裸 32 位 hex、GNU md5sum 与 BSD/OpenSSL 格式。
// 任何非空非注释行无法解析，或文件为空、多条目中缺少/冲突目标文件名时均返回错误（fail-closed）。
func parseMD5Checksum(raw []byte, expectedFile string) (string, error) {
	s := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	type entry struct {
		hash string
		name string
	}
	var entries []entry
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		switch {
		case reMD5Bare.MatchString(line):
			entries = append(entries, entry{hash: strings.ToLower(line)})
		case reMD5GNU.MatchString(line):
			m := reMD5GNU.FindStringSubmatch(line)
			entries = append(entries, entry{hash: strings.ToLower(m[1]), name: strings.TrimSpace(m[2])})
		case reMD5BSD.MatchString(line):
			m := reMD5BSD.FindStringSubmatch(line)
			entries = append(entries, entry{hash: strings.ToLower(m[2]), name: strings.TrimSpace(m[1])})
		default:
			return "", fmt.Errorf("校验文件格式无法识别")
		}
	}
	if len(entries) == 0 {
		return "", errors.New("校验文件为空或不包含有效的 MD5 摘要")
	}
	if len(entries) == 1 {
		return entries[0].hash, nil
	}
	wantBase := path.Base(strings.ReplaceAll(strings.TrimSpace(expectedFile), "\\", "/"))
	matched := ""
	for _, e := range entries {
		if e.name == "" {
			continue
		}
		name := strings.Trim(e.name, "\"'")
		base := path.Base(strings.ReplaceAll(name, "\\", "/"))
		if base == wantBase {
			if matched != "" && matched != e.hash {
				return "", fmt.Errorf("校验文件中 %s 存在冲突的 MD5 摘要", wantBase)
			}
			matched = e.hash
		}
	}
	if matched == "" {
		return "", fmt.Errorf("校验文件中未找到 %s 对应的 MD5 摘要", wantBase)
	}
	return matched, nil
}

func fileMD5(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
