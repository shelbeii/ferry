package agent

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/captain/ferry/internal/proto"
)

// 读日志文件：当前运行的（shared 下）、归档还没压缩的、归档 tar.gz 里的。
// 按天切分的旧日志常被压成 .gz，读的时候直接解压；diagLogs 等可以写通配符（取最近修改的那个）。

const maxLogLines = 5000

// sortLogFiles 最近修改的在前（没有修改时间的老归档按文件名）。
func sortLogFiles(files []proto.LogFile) {
	sort.SliceStable(files, func(i, j int) bool {
		a, b := files[i], files[j]
		if !a.MTime.IsZero() && !b.MTime.IsZero() && !a.MTime.Equal(b.MTime) {
			return a.MTime.After(b.MTime)
		}
		return a.Path < b.Path
	})
}

// hasGlob 路径里有通配符。
func hasGlob(p string) bool { return strings.ContainsAny(p, "*?[") }

// newestGlob 绝对路径通配符匹配到的、最近修改的普通文件（跳过符号链接，与 listFiles/openRegular 保持一致）；没有返回空。
func newestGlob(pattern string) string {
	ms, _ := filepath.Glob(pattern)
	best, bestT := "", int64(0)
	for _, m := range ms {
		fi, err := os.Lstat(m)
		if err != nil || !fi.Mode().IsRegular() || isAppSecretsFile(m) {
			continue
		}
		if t := fi.ModTime().UnixNano(); best == "" || t > bestT || (t == bestT && m > best) {
			best, bestT = m, t
		}
	}
	return best
}

// logSource 某次运行的日志：当前运行（Base 为当前版本目录或 data）、版本目录里的、以前没压缩的（Base 为待压缩目录）或 tar.gz。
type logSource struct {
	Base     string // 普通目录
	TarGz    string // 归档文件
	Files    []proto.LogFile
	canceled func() bool
	wrap     func(io.Reader) io.Reader
}

func (src *logSource) isCanceled() bool {
	return src != nil && src.canceled != nil && src.canceled()
}

func (src *logSource) cancelable(r io.Reader) io.Reader {
	if src != nil && src.wrap != nil {
		return src.wrap(r)
	}
	return r
}

func (a *Agent) logSource(s *proto.AppSpec, rel, run string) (*logSource, error) {
	if run == "" {
		// 当前运行：日志目录里的文件；具体指定的文件可以在 Base 下的任何地方
		cur := a.current(s.Name)
		if cur == "" {
			return nil, errors.New("还没有部署过")
		}
		base, dirs := a.currentLogs(s, cur)
		files, _ := listFiles(base, dirs)
		return &logSource{Base: base, Files: files, canceled: a.canceled, wrap: a.cancelable}, nil
	}
	if !reRunID.MatchString(run) || !reID.MatchString(rel) {
		return nil, errors.New("归档名无效")
	}
	for _, r := range a.archivedRuns(s.Name, rel) {
		if r.ID != run {
			continue
		}
		if r.Dir != "" { // 放在版本目录里的
			return &logSource{Base: r.Dir, Files: r.Files, canceled: a.canceled, wrap: a.cancelable}, nil
		}
		dir := a.logsDir(s.Name, rel)
		if p := filepath.Join(dir, ".pending-"+run); isDir(p) {
			return &logSource{Base: p, Files: r.Files, canceled: a.canceled, wrap: a.cancelable}, nil
		}
		return &logSource{TarGz: filepath.Join(dir, run+".tar.gz"), Files: r.Files, canceled: a.canceled, wrap: a.cancelable}, nil
	}
	return nil, errors.New("没有这次运行的日志归档")
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// match 要读的文件：pattern 为空 = 这次运行的全部日志文件；可以是具体路径或通配符（最近修改的在前）。
func (src *logSource) match(pattern string) []proto.LogFile {
	if pattern == "" {
		out := append([]proto.LogFile{}, src.Files...)
		sortLogFiles(out)
		return out
	}
	var out []proto.LogFile
	if src.Base != "" {
		var root *os.Root
		if realBase, err := filepath.EvalSymlinks(src.Base); err == nil {
			if r, oerr := os.OpenRoot(realBase); oerr == nil {
				root = r
				defer root.Close()
			}
		}
		ms, _ := filepath.Glob(filepath.Join(src.Base, filepath.FromSlash(pattern)))
		for _, m := range ms {
			if isAppSecretsFile(m) {
				continue
			}
			rel, err := filepath.Rel(src.Base, m)
			if err != nil {
				continue
			}
			relSlash := filepath.ToSlash(rel)
			if relSlash == "" || relSlash == "." || relSlash == ".." || strings.HasPrefix(relSlash, "../") {
				continue
			}
			var fi os.FileInfo
			if root != nil {
				fi, err = root.Lstat(relSlash)
			} else {
				fi, err = os.Lstat(m)
			}
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			out = append(out, proto.LogFile{Path: relSlash, Size: fi.Size(), MTime: fi.ModTime()})
		}
	} else {
		for _, f := range src.Files {
			if ok, _ := path.Match(pattern, f.Path); ok {
				out = append(out, f)
			}
		}
	}
	sortLogFiles(out)
	return out
}

// each 依次读这些文件，.gz 解压后交给 fn；fn 返回 errStop 时停下。tar.gz 只能按包里的顺序读。
// tail > 0 时，没压缩的大文件只读最近 tail 字节（skip 是跳过的字节数，行号要加上前面的行数）；
// .gz 和 tar.gz 没法从中间开始读，仍然整个读。
func (src *logSource) each(files []proto.LogFile, tail int64, fn func(name string, r io.Reader, skip int64) error) error {
	want := map[string]bool{}
	for _, f := range files {
		want[f.Path] = true
	}
	if src.TarGz == "" {
		for _, f := range files {
			if src.isCanceled() {
				return errCanceled
			}
			file, err := openRegular(src.Base, filepath.FromSlash(f.Path))
			if err != nil {
				return fmt.Errorf("%s：%v", f.Path, err)
			}
			var r io.Reader = src.cancelable(file)
			var skip int64
			if tail > 0 && f.Size > tail && !strings.HasSuffix(strings.ToLower(f.Path), ".gz") {
				if _, err := file.Seek(f.Size-tail, io.SeekStart); err == nil {
					br := bufio.NewReader(src.cancelable(file))
					head, _ := br.ReadString('\n') // 开头多半是半行，丢掉
					skip = f.Size - tail + int64(len(head))
					r = br
				}
			}
			err = withGz(f.Path, r, func(r io.Reader) error { return fn(f.Path, r, skip) })
			file.Close()
			if err == errStop {
				return nil
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	if src.isCanceled() {
		return errCanceled
	}
	f, err := os.Open(src.TarGz)
	if err != nil {
		return errors.New("没有这次运行的日志归档")
	}
	defer f.Close()
	gz, err := gzip.NewReader(src.cancelable(f))
	if err != nil {
		if errors.Is(err, errCanceled) || src.isCanceled() {
			return errCanceled
		}
		return errors.New("日志归档已损坏：" + err.Error())
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		if src.isCanceled() {
			return errCanceled
		}
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			if errors.Is(err, errCanceled) || src.isCanceled() {
				return errCanceled
			}
			return errors.New("日志归档已损坏：" + err.Error())
		}
		if h.Typeflag != tar.TypeReg || !want[h.Name] {
			continue
		}
		err = withGz(h.Name, tr, func(r io.Reader) error { return fn(h.Name, r, 0) })
		if err == errStop {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

var errStop = errors.New("够了")

// withGz name 以 .gz 结尾时解压。
func withGz(name string, r io.Reader, fn func(io.Reader) error) error {
	if !strings.HasSuffix(strings.ToLower(name), ".gz") {
		return fn(r)
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("%s 不是有效的 gzip 文件：%v", name, err)
	}
	defer gz.Close()
	return fn(gz)
}

// openRegular 通过 os.OpenRoot 打开 base 下的普通文件，消除 Lstat/Open TOCTOU，
// 防止服务运行用户用符号链接将日志读取重定向到 base 外或应用密钥文件。
func openRegular(base, rel string) (*os.File, error) {
	p := filepath.Join(base, rel)
	if isAppSecretsFile(p) {
		return nil, errors.New("应用密钥文件不能作为日志读取")
	}
	cleanRel := path.Clean(strings.TrimPrefix(filepath.ToSlash(rel), "./"))
	if cleanRel == "" || cleanRel == "." || path.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
		return nil, errors.New("日志文件不在日志目录里")
	}
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("没有这个日志文件：%w", os.ErrNotExist)
		}
		return nil, err
	}
	root, err := os.OpenRoot(realBase)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	fi, err := root.Lstat(cleanRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("没有这个日志文件：%w", os.ErrNotExist)
		}
		return nil, errors.New("日志文件不在日志目录里")
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("不是普通文件")
	}
	if realP, rerr := filepath.EvalSymlinks(filepath.Join(realBase, filepath.FromSlash(cleanRel))); rerr == nil && isAppSecretsFile(realP) {
		return nil, errors.New("应用密钥文件不能作为日志读取")
	}
	f, err := root.Open(cleanRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("没有这个日志文件：%w", os.ErrNotExist)
		}
		return nil, errors.New("日志文件不在日志目录里")
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("不是普通文件")
	}
	return f, nil
}

// validLogPath 请求里的日志路径：相对、不越界、不含控制字符或 shell 元字符（可以有通配符）。
func validLogPath(file string) bool {
	if file == "" || proto.IsAppSecretsPath(file) || path.IsAbs(file) || strings.Contains(file, "..") || path.Clean(file) != file {
		return false
	}
	return safeLogChars(file)
}

// validAbsLogPath 应用目录外的 diagLogs 路径：绝对、规范化、不含 ..、密钥文件、控制字符或 shell 元字符。
func validAbsLogPath(file string) bool {
	if file == "" || proto.IsAppSecretsPath(file) || !path.IsAbs(file) || strings.Contains(file, "..") || path.Clean(file) != file {
		return false
	}
	return safeLogChars(file)
}

func safeLogChars(file string) bool {
	for i := 0; i < len(file); i++ {
		c := file[i]
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return !strings.ContainsAny(file, "`$\"';|&<>()\\")
}

func (a *Agent) logread() int {
	if len(a.req.Apps) != 1 {
		return a.result(proto.CodeBadInput, "一次只能查看一个应用的日志", nil)
	}
	s := &a.req.Apps[0]
	file := a.req.LogFile
	if !validLogPath(file) {
		return a.result(proto.CodeBadInput, "日志文件路径无效："+file, nil)
	}
	n := a.req.Lines
	if n <= 0 {
		n = 300
	}
	n = min(n, maxLogLines)
	src, err := a.logSource(s, a.req.LogRelease, a.req.LogRun)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	text, err := src.tailAt(file, n, a.req.Around, a.req.AroundOffset, a.canceled)
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	return a.result(proto.CodeOK, "", text)
}

// tail 读文件 file（可以有通配符：最近修改的那个）的最后 n 行，或第 around 行附近。
func (src *logSource) tail(file string, n, around int) (proto.LogText, error) {
	return src.tailAt(file, n, around, 0, nil)
}

// unwrapOSFile 解包 ctxReader 等外层包装，取回底层 *os.File 以便常驻 agent 模式下保留 O(1) Seek/ReadAt。
func unwrapOSFile(r io.Reader) (*os.File, bool) {
	for r != nil {
		if f, ok := r.(*os.File); ok {
			return f, true
		}
		if u, ok := r.(interface{ Unwrap() io.Reader }); ok {
			r = u.Unwrap()
			continue
		}
		return nil, false
	}
	return nil, false
}

// cancelCheckReader 在每次 Read 前检查取消信号，确保基于 io.SectionReader 的局部读取也可及时中止。
type cancelCheckReader struct {
	r        io.Reader
	canceled func() bool
}

func (c cancelCheckReader) Read(p []byte) (int, error) {
	if c.canceled != nil && c.canceled() {
		return 0, errCanceled
	}
	return c.r.Read(p)
}

// tailAt 支持按字节偏移（aroundOff > 0）O(1) Seek 定位上下文，压缩文件或未提供偏移时回退按行号或尾部读取。
func (src *logSource) tailAt(file string, n, around int, aroundOff int64, canceled func() bool) (proto.LogText, error) {
	files := src.match(file)
	if len(files) == 0 {
		if hasGlob(file) {
			return proto.LogText{}, errors.New("没有匹配 " + file + " 的日志文件")
		}
		return proto.LogText{}, errors.New("没有这个日志文件：" + file)
	}
	file = files[0].Path
	var text proto.LogText
	found := false
	err := src.each(files[:1], 0, func(_ string, r io.Reader, _ int64) error {
		if canceled != nil && canceled() {
			return errCanceled
		}
		found = true
		f, ok := unwrapOSFile(r)
		switch {
		case ok && aroundOff > 0:
			var err error
			text, err = aroundOffsetFileCancel(f, aroundOff, n, around, canceled)
			if err != nil {
				return err
			}
		case around > 0:
			text = aroundLinesCancel(r, around, n/2, canceled)
			if canceled != nil && canceled() {
				return errCanceled
			}
		case ok: // 没压缩的文件：从末尾往前读，大文件不用从头读
			var err error
			text, err = tailOpenFileCancel(f, n, canceled)
			if err != nil {
				return err
			}
		default:
			text = tailLines(r, n)
			if canceled != nil && canceled() {
				return errCanceled
			}
		}
		return nil
	})
	if err != nil {
		return proto.LogText{}, err
	}
	if !found {
		return proto.LogText{}, errors.New("没有这个日志文件：" + file)
	}
	text.File = file
	return text, nil
}

// tailOpenFile 普通文件的最后 n 行：从末尾一块一块往前读，数够 n 个换行就停（单行特别长时最多往前读 64MB）。
func tailOpenFile(f *os.File, n int) proto.LogText {
	text, _ := tailOpenFileCancel(f, n, nil)
	return text
}

func tailOpenFileCancel(f *os.File, n int, canceled func() bool) (proto.LogText, error) {
	st, err := f.Stat()
	if err != nil {
		var r io.Reader = f
		if canceled != nil {
			r = cancelCheckReader{r: f, canceled: canceled}
		}
		text := tailLines(r, n)
		if canceled != nil && canceled() {
			return proto.LogText{}, errCanceled
		}
		return text, nil
	}
	return tailEndCancel(f, st.Size(), n, canceled)
}

func tailEnd(f io.ReaderAt, size int64, n int) proto.LogText {
	text, _ := tailEndCancel(f, size, n, nil)
	return text
}

func tailEndCancel(f io.ReaderAt, size int64, n int, canceled func() bool) (proto.LogText, error) {
	const chunk = 64 << 10
	const maxBack = 64 << 20
	off, nl := size, 0
	buf := make([]byte, chunk)
	wrapSection := func(start, length int64) io.Reader {
		var sr io.Reader = io.NewSectionReader(f, start, length)
		if canceled != nil {
			sr = cancelCheckReader{r: sr, canceled: canceled}
		}
		return sr
	}
	for off > 0 && size-off < maxBack {
		if canceled != nil && canceled() {
			return proto.LogText{}, errCanceled
		}
		step := min(int64(chunk), off)
		off -= step
		b := buf[:step]
		if _, err := f.ReadAt(b, off); err != nil && err != io.EOF {
			break
		}
		for i := len(b) - 1; i >= 0; i-- {
			if b[i] != '\n' || off+int64(i) == size-1 { // 文件末尾的换行不算分隔
				continue
			}
			if nl++; nl == n {
				start := off + int64(i) + 1
				text := tailLines(wrapSection(start, size-start), n)
				if canceled != nil && canceled() {
					return proto.LogText{}, errCanceled
				}
				text.Truncated = true
				return text, nil
			}
		}
	}
	if canceled != nil && canceled() {
		return proto.LogText{}, errCanceled
	}
	text := tailLines(wrapSection(off, size-off), n)
	if canceled != nil && canceled() {
		return proto.LogText{}, errCanceled
	}
	if off > 0 { // 往前读到上限还没数够：第一行不完整
		if !text.Truncated && len(text.Lines) > 0 {
			text.Lines = text.Lines[1:]
		}
		text.Truncated = true
	}
	return text, nil
}

// aroundOffsetFile 按字节偏移 O(1) 读取普通日志文件的前后上下文；如同时已知行号 around，会推算精确 First 行号。
func aroundOffsetFile(f *os.File, offset int64, n, around int) proto.LogText {
	text, _ := aroundOffsetFileCancel(f, offset, n, around, nil)
	return text
}

func aroundOffsetFileCancel(f *os.File, offset int64, n, around int, canceled func() bool) (proto.LogText, error) {
	st, err := f.Stat()
	if err != nil {
		if around > 0 {
			text := aroundLinesCancel(f, around, n/2, canceled)
			if canceled != nil && canceled() {
				return proto.LogText{}, errCanceled
			}
			return text, nil
		}
		var r io.Reader = f
		if canceled != nil {
			r = cancelCheckReader{r: f, canceled: canceled}
		}
		text := tailLines(r, n)
		if canceled != nil && canceled() {
			return proto.LogText{}, errCanceled
		}
		return text, nil
	}
	text, err := aroundOffsetCancel(f, st.Size(), offset, n, canceled)
	if err != nil {
		return proto.LogText{}, err
	}
	if around > 0 && text.Highlight > 0 && text.First == 0 {
		text.First = max(1, around-(text.Highlight-1))
	}
	return text, nil
}

// aroundOffset 从 offset 向前块读凑出 half 行，再向后读取目标行及后续 half 行，全过程仅访问 offset 附近局部字节。
func aroundOffset(f io.ReaderAt, size, offset int64, n int) proto.LogText {
	text, _ := aroundOffsetCancel(f, size, offset, n, nil)
	return text
}

func aroundOffsetCancel(f io.ReaderAt, size, offset int64, n int, canceled func() bool) (proto.LogText, error) {
	if size <= 0 {
		return proto.LogText{Lines: []string{}}, nil
	}
	half := max(n/2, 20)
	if offset < 0 {
		offset = 0
	}
	if offset >= size {
		offset = size - 1
	}
	const chunk = 64 << 10
	const maxBack = 4 << 20
	// 从 offset 向前找第 (half + 1) 个换行符（offset 前最近的一个 \n 是前一行结尾）
	off := offset
	start := int64(0)
	skipFirstPartial := false
	nl := 0
	buf := make([]byte, chunk)
	for off > 0 && offset-off < maxBack {
		if canceled != nil && canceled() {
			return proto.LogText{}, errCanceled
		}
		step := min(int64(chunk), off)
		off -= step
		b := buf[:step]
		k, err := f.ReadAt(b, off)
		b = b[:k]
		for i := len(b) - 1; i >= 0; i-- {
			if b[i] != '\n' {
				continue
			}
			nl++
			if nl == half+1 {
				start = off + int64(i) + 1
				goto foundStart
			}
		}
		if err != nil && err != io.EOF {
			break
		}
	}
	start = off
	if start > 0 {
		skipFirstPartial = true
	}

foundStart:
	if canceled != nil && canceled() {
		return proto.LogText{}, errCanceled
	}
	var sr io.Reader = io.NewSectionReader(f, start, size-start)
	if canceled != nil {
		sr = cancelCheckReader{r: sr, canceled: canceled}
	}
	lr := newLineReader(sr)
	if skipFirstPartial {
		lr.next()
	}
	var out []string
	highlight := 0
	after := 0
	maxTotal := half*2 + 2
	for len(out) < maxTotal {
		if canceled != nil && canceled() {
			return proto.LogText{}, errCanceled
		}
		line, lineRelOff, ok := lr.next()
		if !ok {
			break
		}
		lineStart := start + lineRelOff
		lineEnd := start + lr.off
		out = append(out, clipLineBytes(line))
		if highlight == 0 && (lineStart >= offset || (lineStart <= offset && offset < lineEnd)) {
			highlight = len(out)
		} else if highlight > 0 {
			after++
			if after >= half {
				break
			}
		}
	}
	if canceled != nil && canceled() {
		return proto.LogText{}, errCanceled
	}
	if out == nil {
		out = []string{}
	}
	first := 0
	if start == 0 && !skipFirstPartial && len(out) > 0 {
		first = 1
	}
	return proto.LogText{Lines: out, Truncated: start > 0, First: first, Highlight: highlight}, nil
}

// aroundLines 第 line 行前后各 half 行（单行过长时截断）。
func aroundLines(r io.Reader, line, half int) proto.LogText {
	return aroundLinesCancel(r, line, half, nil)
}

func aroundLinesCancel(r io.Reader, line, half int, canceled func() bool) proto.LogText {
	if half < 20 {
		half = 20
	}
	from := max(1, line-half)
	to := line + half
	var out []string
	lr := newLineReader(r)
	for i := 1; ; i++ {
		if i&1023 == 0 && canceled != nil && canceled() {
			break
		}
		b, _, ok := lr.next()
		if !ok {
			break
		}
		if i < from {
			continue
		}
		if i > to {
			break
		}
		out = append(out, clipLineBytes(b))
	}
	return proto.LogText{Lines: out, Truncated: from > 1, First: from}
}

const maxLine = 16 << 10

func clipLine(s string) string {
	s = strings.TrimRight(s, "\r")
	if len(s) > maxLine {
		return s[:maxLine] + " …（这一行太长，已截断）"
	}
	return s
}

func clipLineBytes(b []byte) string {
	if len(b) > 0 && b[len(b)-1] == '\r' {
		b = b[:len(b)-1]
	}
	if len(b) > maxLine {
		return string(b[:maxLine]) + " …（这一行太长，已截断）"
	}
	return string(b)
}

// lineReader 零分配按行读取并记录精确字节偏移；单行超过 8MB 时截断保留前段不报错。
type lineReader struct {
	br  *bufio.Reader
	buf []byte
	off int64
}

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{br: bufio.NewReaderSize(r, 64<<10)}
}

func (lr *lineReader) next() (line []byte, startOff int64, ok bool) {
	const maxScanLine = 8 << 20
	startOff = lr.off
	lr.buf = lr.buf[:0]
	truncated := false
	for {
		chunk, err := lr.br.ReadSlice('\n')
		lr.off += int64(len(chunk))
		if !truncated {
			if len(lr.buf)+len(chunk) > maxScanLine {
				rem := maxScanLine - len(lr.buf)
				if rem > 0 {
					lr.buf = append(lr.buf, chunk[:rem]...)
				}
				truncated = true
			} else {
				lr.buf = append(lr.buf, chunk...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(lr.buf) == 0 && !truncated && err != nil {
			return nil, startOff, false
		}
		b := lr.buf
		if len(b) > 0 && b[len(b)-1] == '\n' {
			b = b[:len(b)-1]
		}
		if len(b) > 0 && b[len(b)-1] == '\r' {
			b = b[:len(b)-1]
		}
		return b, startOff, true
	}
}

// ---------------------------------------------------------------- 搜索

const maxGrepMatches = 1000

// maxGrepBytes 搜索时每个大文件只看最近这么多字节（测试里改小）。要搜完整文件用 GrepAll。
var maxGrepBytes = 128 << 20

// maxExactLinePrefix 末尾窗口搜索时，跳过的前缀不超过此字节数才补算精确行号；
// 超过（GB 级超大日志）则跳过全前缀扫盘，靠 Match.Offset 实现 O(1) 上下文跳转。
var maxExactLinePrefix int64 = 64 << 20

// countLinesBefore 数文件前 skip 个字节里有多少行：支持取消中断。
func countLinesBefore(base, name string, skip int64, canceled func() bool) (int, bool) {
	f, err := openRegular(base, filepath.FromSlash(name))
	if err != nil {
		return 0, false
	}
	defer f.Close()
	buf := make([]byte, 256<<10)
	n := 0
	for off := int64(0); off < skip; {
		if canceled != nil && canceled() {
			return 0, true
		}
		k, err := f.ReadAt(buf[:min(int64(len(buf)), skip-off)], off)
		n += bytes.Count(buf[:k], []byte{'\n'})
		off += int64(k)
		if err != nil || k == 0 {
			break
		}
	}
	return n, false
}

// loggrep 在某次运行的日志文件里找包含关键字的行（LogFile 为空 = 全部文件，可以写通配符）。
func (a *Agent) loggrep() int {
	if len(a.req.Apps) != 1 {
		return a.result(proto.CodeBadInput, "一次只能查看一个应用的日志", nil)
	}
	s := &a.req.Apps[0]
	kw := a.req.Grep
	if strings.TrimSpace(kw) == "" {
		return a.result(proto.CodeBadInput, "要写搜索的关键字", nil)
	}
	file := a.req.LogFile
	if file != "" && !validLogPath(file) {
		return a.result(proto.CodeBadInput, "日志文件路径无效："+file, nil)
	}
	limit := a.req.Lines
	if limit <= 0 || limit > maxGrepMatches {
		limit = 300
	}
	ctx := min(max(a.req.GrepContext, 0), 10)
	src, err := a.logSource(s, a.req.LogRelease, a.req.LogRun)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	files := src.match(file)
	// 每个文件的结果先分开放，最后按「最近修改的文件在前」排（tar.gz 只能按包里的顺序读）
	per := map[string][]proto.LogMatch{}
	res := proto.LogSearch{Matches: []proto.LogMatch{}}
	total := 0
	// 大文件只搜最近 maxGrepBytes：GB 级日志从头读一遍要几十秒，而要看的多半是最近的。
	// 普通文件每条结果都记录字节偏移 Offset，点击可 O(1) 定位上下文；跳过前段 <= maxExactLinePrefix 时补算精确行号。
	tail := int64(maxGrepBytes)
	if a.req.GrepAll {
		tail = 0
	}
	err = src.each(files, tail, func(name string, r io.Reader, skip int64) error {
		if a.canceled() {
			return errCanceled
		}
		res.Files++
		ms, more := grepReader(a.cancelable(r), kw, a.req.GrepCase, ctx, limit-total)
		if a.canceled() {
			return errCanceled
		}
		isPlain := src.TarGz == "" && !strings.HasSuffix(strings.ToLower(name), ".gz")
		if skip > 0 {
			res.TailBytes = tail
			if len(ms) > 0 {
				if skip <= maxExactLinePrefix {
					base, stopped := countLinesBefore(src.Base, name, skip, a.canceled)
					if stopped {
						return errCanceled
					}
					for i := range ms {
						ms[i].Line += base
					}
				} else {
					for i := range ms {
						ms[i].Line = 0
					}
				}
			}
		}
		for i := range ms {
			ms[i].File = name
			if isPlain {
				ms[i].Offset += skip
			} else {
				ms[i].Offset = 0
			}
		}
		per[name] = ms
		total += len(ms)
		if more {
			res.Truncated = true
		}
		if total >= limit && (src.TarGz == "" || res.Truncated) {
			res.Truncated = true
			return errStop
		}
		return nil
	})
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	for _, f := range files {
		res.Matches = append(res.Matches, per[f.Path]...)
	}
	return a.result(proto.CodeOK, "", res)
}

// makeByteMatcher 构造字节级关键字匹配器：ASCII 与无大小写变化的 UTF-8（如中文）均走零分配字节匹配。
func makeByteMatcher(kw string, caseSensitive bool) func([]byte) bool {
	if caseSensitive {
		needle := []byte(kw)
		return func(b []byte) bool { return bytes.Contains(b, needle) }
	}
	ascii := true
	for i := 0; i < len(kw); i++ {
		if kw[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		needle := make([]byte, len(kw))
		for i := 0; i < len(kw); i++ {
			c := kw[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			needle[i] = c
		}
		return func(b []byte) bool { return bytesContainsASCIIFold(b, needle) }
	}
	if strings.ToLower(kw) == strings.ToUpper(kw) {
		needle := []byte(kw)
		return func(b []byte) bool { return bytes.Contains(b, needle) }
	}
	lower := strings.ToLower(kw)
	return func(b []byte) bool { return strings.Contains(strings.ToLower(string(b)), lower) }
}

func bytesContainsASCIIFold(hay, lowerNeedle []byte) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(hay) < n {
		return false
	}
	first := lowerNeedle[0]
	firstUp := first
	if first >= 'a' && first <= 'z' {
		firstUp = first - ('a' - 'A')
	}
	limit := len(hay) - n
	for i := 0; i <= limit; i++ {
		c := hay[i]
		if c != first && c != firstUp {
			continue
		}
		ok := true
		for j := 1; j < n; j++ {
			hc := hay[i+j]
			if hc >= 'A' && hc <= 'Z' {
				hc += 'a' - 'A'
			}
			if hc != lowerNeedle[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// grepReader 找包含 kw 的行，最多 limit 条；more 为 true 表示后面还有。
func grepReader(r io.Reader, kw string, caseSensitive bool, ctx, limit int) (out []proto.LogMatch, more bool) {
	match := makeByteMatcher(kw, caseSensitive)
	if limit <= 0 {
		return nil, grepAnyMatch(r, match) // 已经够了：只看还有没有
	}
	var before [][]byte
	var open []int // 还在收集「后面几行」的结果
	lr := newLineReader(r)
	for i := 1; ; i++ {
		raw, startOff, ok := lr.next()
		if !ok {
			break
		}
		clipped := ""
		getClipped := func() string {
			if clipped == "" && len(raw) > 0 {
				clipped = clipLineBytes(raw)
			}
			return clipped
		}
		if len(open) > 0 {
			line := getClipped()
			for j := 0; j < len(open); {
				m := &out[open[j]]
				m.After = append(m.After, line)
				if len(m.After) >= ctx {
					open = append(open[:j], open[j+1:]...)
					continue
				}
				j++
			}
		}
		// 截断前的原始行和截断后的显示行一致地匹配（只搜可见部分，避免 8MB 单行无意义扫描）
		scanSlice := raw
		if len(scanSlice) > maxLine {
			scanSlice = scanSlice[:maxLine]
		}
		if match(scanSlice) {
			if len(out) >= limit {
				return out, true
			}
			var prev []string
			if len(before) > 0 {
				prev = make([]string, len(before))
				for k, b := range before {
					prev[k] = clipLineBytes(b)
				}
			}
			out = append(out, proto.LogMatch{Line: i, Offset: startOff, Text: getClipped(), Before: prev})
			if ctx > 0 {
				open = append(open, len(out)-1)
			}
		}
		if ctx > 0 {
			keep := raw
			if len(keep) > maxLine {
				keep = keep[:maxLine]
			}
			cp := append([]byte(nil), keep...)
			before = append(before, cp)
			if len(before) > ctx {
				before = before[1:]
			}
		}
	}
	return out, false
}

func grepAny(r io.Reader, kw string, caseSensitive bool) bool {
	return grepAnyMatch(r, makeByteMatcher(kw, caseSensitive))
}

func grepAnyMatch(r io.Reader, match func([]byte) bool) bool {
	lr := newLineReader(r)
	for {
		raw, _, ok := lr.next()
		if !ok {
			return false
		}
		if match(raw) {
			return true
		}
	}
}
