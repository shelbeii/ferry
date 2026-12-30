package remote

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
)

//go:embed file_archive_linux.py
var fileArchiveProgram string

// errArchiveFallback 远端无法运行 Python 归档脚本时回退到 SFTP 通道实现。
var errArchiveFallback = errors.New("fallback to sftp archive")

type remoteArchiveResult struct {
	OK      bool   `json:"ok"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

func archiveResultError(out remoteArchiveResult) error {
	switch out.Kind {
	case "permission":
		return fs.ErrPermission
	case "notfound":
		return fs.ErrNotExist
	case "exists", "bad", "failed":
		if out.Message != "" {
			return errors.New(out.Message)
		}
	}
	return errors.New("服务器归档操作失败")
}

func (c *FileClient) runRemoteArchive(ctx context.Context, op string, args []string, progress TransferProgress) error {
	if c.run == nil {
		return errArchiveFallback
	}
	token := rand.Text()
	progressPrefix := "P_" + token + "\t"
	resultPrefix := "R_" + token + "\t"
	cmdArgs := make([]string, 0, len(args)+3)
	cmdArgs = append(cmdArgs, sudoQuote(fileArchiveProgram), sudoQuote(op), sudoQuote("--token="+token))
	for _, a := range args {
		cmdArgs = append(cmdArgs, sudoQuote(a))
	}
	var rawResult string
	res, err := c.run(ctx, "/usr/bin/python3 -I -c "+strings.Join(cmdArgs, " "), nil, func(line string) {
		if rest, ok := strings.CutPrefix(line, progressPrefix); ok {
			if progress != nil {
				var frame struct {
					Name  string `json:"name"`
					Done  int64  `json:"done"`
					Total int64  `json:"total"`
				}
				if json.Unmarshal([]byte(rest), &frame) == nil {
					progress(frame.Name, frame.Done, frame.Total)
				}
			}
			return
		}
		if r, ok := strings.CutPrefix(line, resultPrefix); ok {
			rawResult = r
		}
	})
	if ctx.Err() != nil {
		return ErrCanceled
	}
	if err != nil {
		if isCredentialOrConnErr(err) {
			return err
		}
		return errArchiveFallback
	}
	if res.Code != 0 {
		// 非零退出码严禁采信 out.OK == true，防止脚本中途崩溃或协议注入造成静默假成功。
		if rawResult != "" {
			var out remoteArchiveResult
			if json.Unmarshal([]byte(rawResult), &out) == nil && !out.OK {
				return archiveResultError(out)
			}
			return fmt.Errorf("服务器归档操作异常退出（退出码 %d）", res.Code)
		}
		// /usr/bin/python3 不存在或被策略禁止导致无结果行：无缝回退到 SFTP
		return errArchiveFallback
	}
	if rawResult == "" {
		return errArchiveFallback
	}
	var out remoteArchiveResult
	if json.Unmarshal([]byte(rawResult), &out) != nil {
		return errArchiveFallback
	}
	if out.OK {
		return nil
	}
	return archiveResultError(out)
}

func (c *FileClient) absArchivePaths(ctx context.Context, paths ...string) ([]string, error) {
	var home string
	out := make([]string, len(paths))
	for i, p := range paths {
		p = path.Clean(p)
		if !path.IsAbs(p) {
			if home == "" {
				var err error
				home, err = c.HomeContext(ctx)
				if err != nil {
					return nil, err
				}
			}
			p = path.Join(home, p)
		}
		out[i] = p
	}
	return out, nil
}

// CompressFiles writes a ZIP next to the selected files and publishes it after it is complete.
// Prefer running under the same SSH/sudo identity directly on the server to avoid 2x network transfer;
// fall back transparently to SFTP when command execution or python3 is unavailable.
func (c *FileClient) CompressFiles(ctx context.Context, sources []string, destination string, progress func(string)) error {
	var tp TransferProgress
	if progress != nil {
		tp = func(name string, _, _ int64) { progress(name) }
	}
	return c.CompressFilesProgress(ctx, sources, destination, tp)
}

// CompressFilesProgress 同 CompressFiles，支持字节级进度回调。
func (c *FileClient) CompressFilesProgress(ctx context.Context, sources []string, destination string, progress TransferProgress) error {
	if ctx == nil {
		ctx = context.Background()
	}
	dst := path.Clean(destination)
	if len(sources) == 0 || !strings.EqualFold(path.Ext(dst), ".zip") {
		return fileErr("压缩", dst, errors.New("请选择要压缩的项目并指定 .zip 文件名"))
	}
	if c.run != nil {
		if abs, err := c.absArchivePaths(ctx, append([]string{dst}, sources...)...); err == nil {
			rerr := c.runRemoteArchive(ctx, "compress", abs, progress)
			if !errors.Is(rerr, errArchiveFallback) {
				if ctx.Err() != nil && rerr != nil {
					return ErrCanceled
				}
				return fileErr("压缩", dst, rerr)
			}
		} else if ctx.Err() != nil {
			return ErrCanceled
		}
	}
	s, err := c.sftp(ctx)
	if err != nil {
		return err
	}
	stopXfer := c.watchTransfer(ctx, s)
	defer stopXfer()
	var nameProgress func(string)
	if progress != nil {
		nameProgress = func(name string) { progress(name, 0, 0) }
	}
	err = writeRemoteZIP(ctx, s, sources, dst, nameProgress)
	if ctx.Err() != nil && err != nil {
		return ErrCanceled
	}
	return fileErr("压缩", dst, err)
}

func writeRemoteZIP(ctx context.Context, s *sftp.Client, sources []string, dst string, progress func(string)) error {
	if len(sources) == 0 || !strings.EqualFold(path.Ext(dst), ".zip") {
		return errors.New("请选择要压缩的项目并指定 .zip 文件名")
	}
	if err := archiveDestination(s, dst); err != nil {
		return err
	}
	tmp := path.Join(path.Dir(dst), ".ferry-archive-"+rand.Text())
	out, err := s.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	defer s.Remove(tmp)
	defer out.Close()
	if err := out.Chmod(0o600); err != nil {
		return err
	}
	buffer := bufio.NewWriterSize(ctxWriter{ctx: ctx, w: out}, 256<<10)
	z := zip.NewWriter(buffer)
	added := make(map[string]bool, len(sources))
	for _, src := range sources {
		src = path.Clean(src)
		name := path.Base(src)
		if path.Dir(src) != path.Dir(dst) || src == dst || added[name] {
			return errors.New("请选择同一目录中的不同项目，压缩包应保存在同一目录")
		}
		added[name] = true
		info, err := s.Lstat(src)
		if err != nil {
			return err
		}
		if err := addRemoteZIPEntry(ctx, s, z, src, name, info, progress); err != nil {
			return err
		}
	}
	if err := z.Close(); err != nil {
		return err
	}
	if err := buffer.Flush(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return publishArchive(ctx, s, tmp, dst)
}

func addRemoteZIPEntry(ctx context.Context, s *sftp.Client, z *zip.Writer, src, name string, info fs.FileInfo, progress func(string)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !archiveEntryName(name) || (!info.IsDir() && !info.Mode().IsRegular()) {
		return fmt.Errorf("压缩包不支持此文件类型或名称：%s", name)
	}
	h, err := zip.FileInfoHeader(info)
	if err != nil {
		return err
	}
	h.Name = name
	if info.IsDir() {
		h.Name += "/"
	} else {
		h.Method = zip.Deflate
	}
	dst, err := z.CreateHeader(h)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if progress != nil {
			progress(name)
		}
		in, err := s.Open(src)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(ctxWriter{ctx: ctx, w: dst}, ctxReader{ctx: ctx, r: in})
		return err
	}
	children, err := s.ReadDirContext(ctx, src)
	if err != nil {
		return err
	}
	for _, child := range children {
		if !archiveEntryName(child.Name()) || strings.Contains(child.Name(), "/") {
			return fmt.Errorf("不支持的文件名：%s", child.Name())
		}
		if err := addRemoteZIPEntry(ctx, s, z, path.Join(src, child.Name()), name+"/"+child.Name(), child, progress); err != nil {
			return err
		}
	}
	return nil
}

// ExtractArchive expands an archive into a new directory beside it.
// Prefer running directly on the server under the same identity; fall back to SFTP if unavailable.
func (c *FileClient) ExtractArchive(ctx context.Context, source, destination string, progress func(string)) error {
	var tp TransferProgress
	if progress != nil {
		tp = func(name string, _, _ int64) { progress(name) }
	}
	return c.ExtractArchiveProgress(ctx, source, destination, tp)
}

// ExtractArchiveProgress 同 ExtractArchive，支持字节级进度回调。
func (c *FileClient) ExtractArchiveProgress(ctx context.Context, source, destination string, progress TransferProgress) error {
	if ctx == nil {
		ctx = context.Background()
	}
	src, dst := path.Clean(source), path.Clean(destination)
	if c.run != nil {
		if abs, err := c.absArchivePaths(ctx, src, dst); err == nil {
			rerr := c.runRemoteArchive(ctx, "extract", abs, progress)
			if !errors.Is(rerr, errArchiveFallback) {
				if ctx.Err() != nil && rerr != nil {
					return ErrCanceled
				}
				return fileErr("解压", source, rerr)
			}
		} else if ctx.Err() != nil {
			return ErrCanceled
		}
	}
	s, err := c.sftp(ctx)
	if err != nil {
		return err
	}
	stopXfer := c.watchTransfer(ctx, s)
	defer stopXfer()
	var nameProgress func(string)
	if progress != nil {
		nameProgress = func(name string) { progress(name, 0, 0) }
	}
	err = extractRemoteArchive(ctx, s, src, dst, nameProgress)
	if ctx.Err() != nil && err != nil {
		return ErrCanceled
	}
	return fileErr("解压", source, err)
}

const (
	maxArchiveSymlinkTargetLen  = 4096
	maxArchiveSymlinkExpansions = 40
	maxArchiveLinkSteps         = 4096
)

type pendingArchiveHardlink struct {
	rawName   string
	name      string
	rawTarget string
	target    string
}

type pendingArchiveSymlink struct {
	rawName string
	name    string
	target  string
}

type sftpArchiveExtractor struct {
	ctx             context.Context
	s               *sftp.Client
	tmp             string
	progress        func(string)
	dirs            map[string]bool
	nonDirs         map[string]bool
	regFiles        map[string]bool
	hardlinks       []pendingArchiveHardlink
	hardlinkMap     map[string]string
	symlinks        []pendingArchiveSymlink
	symlinkMap      map[string]string
	createdSymlinks []string
}

func newSFTPArchiveExtractor(ctx context.Context, s *sftp.Client, tmp string, progress func(string)) *sftpArchiveExtractor {
	return &sftpArchiveExtractor{
		ctx:         ctx,
		s:           s,
		tmp:         tmp,
		progress:    progress,
		dirs:        make(map[string]bool),
		nonDirs:     make(map[string]bool),
		regFiles:    make(map[string]bool),
		hardlinkMap: make(map[string]string),
		symlinkMap:  make(map[string]string),
	}
}

func archiveAncestorPaths(name string) []string {
	parts := strings.Split(name, "/")
	if len(parts) <= 1 {
		return nil
	}
	out := make([]string, 0, len(parts)-1)
	for i := 1; i < len(parts); i++ {
		out = append(out, strings.Join(parts[:i], "/"))
	}
	return out
}

func stripLeadingDotSlash(raw string) string {
	for strings.HasPrefix(raw, "./") {
		raw = raw[2:]
	}
	return raw
}

func normalizeArchiveEntryName(raw string, isDir bool) (name string, skip bool, ok bool) {
	if raw == "" || strings.HasPrefix(raw, "/") {
		return "", false, false
	}
	name = stripLeadingDotSlash(raw)
	if isDir {
		name = strings.TrimRight(name, "/")
		if name == "" || name == "." {
			return "", true, true
		}
	} else if strings.HasSuffix(name, "/") {
		return "", false, false
	}
	if !archiveEntryName(name) {
		return "", false, false
	}
	return name, false, true
}

func normalizeHardlinkTarget(raw string) (string, bool) {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.HasSuffix(raw, "/") {
		return "", false
	}
	target := stripLeadingDotSlash(raw)
	if !archiveEntryName(target) {
		return "", false
	}
	return target, true
}

func validSymlinkTargetLexical(linkName, target string) bool {
	if target == "" || len(target) > maxArchiveSymlinkTargetLen {
		return false
	}
	if strings.HasPrefix(target, "/") || strings.ContainsAny(target, "\\\x00") {
		return false
	}
	parts := strings.Split(linkName, "/")
	cur := append([]string(nil), parts[:len(parts)-1]...)
	for _, seg := range strings.Split(target, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(cur) == 0 {
				return false
			}
			cur = cur[:len(cur)-1]
			continue
		}
		cur = append(cur, seg)
	}
	return true
}

func validateSymlinkWithinMap(linkName string, symlinkMap map[string]string) error {
	segs := strings.Split(linkName, "/")
	cur := make([]string, 0, len(segs))
	expansions := 0
	steps := 0
	for len(segs) > 0 {
		steps++
		if steps > maxArchiveLinkSteps {
			return errors.New("符号链接解析步骤过多")
		}
		seg := segs[0]
		segs = segs[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(cur) == 0 {
				return errors.New("链接解析越界")
			}
			cur = cur[:len(cur)-1]
			continue
		}
		nextPath := seg
		if len(cur) > 0 {
			nextPath = strings.Join(cur, "/") + "/" + seg
		}
		if target, ok := symlinkMap[nextPath]; ok {
			expansions++
			if expansions > maxArchiveSymlinkExpansions {
				return errors.New("符号链接嵌套过深或存在环路")
			}
			if target == "" || strings.HasPrefix(target, "/") || strings.ContainsAny(target, "\\\x00") {
				return errors.New("符号链接目标无效")
			}
			tSegs := strings.Split(target, "/")
			nextSegs := make([]string, 0, len(tSegs)+len(segs))
			nextSegs = append(nextSegs, tSegs...)
			nextSegs = append(nextSegs, segs...)
			segs = nextSegs
			continue
		}
		cur = append(cur, seg)
	}
	return nil
}

func (e *sftpArchiveExtractor) registerDir(name, raw string) error {
	if e.nonDirs[name] {
		return fmt.Errorf("压缩包包含冲突的条目路径：%s", raw)
	}
	for _, anc := range archiveAncestorPaths(name) {
		if e.nonDirs[anc] {
			return fmt.Errorf("压缩包包含冲突的条目路径：%s", raw)
		}
		e.dirs[anc] = true
	}
	e.dirs[name] = true
	return nil
}

func (e *sftpArchiveExtractor) registerNonDir(name, raw string) error {
	if e.nonDirs[name] || e.dirs[name] {
		return fmt.Errorf("压缩包包含重复或冲突的条目：%s", raw)
	}
	for _, anc := range archiveAncestorPaths(name) {
		if e.nonDirs[anc] {
			return fmt.Errorf("压缩包包含冲突的条目路径：%s", raw)
		}
		e.dirs[anc] = true
	}
	e.nonDirs[name] = true
	return nil
}

func (e *sftpArchiveExtractor) ensureParentDir(name string) error {
	parent := path.Dir(name)
	if parent == "." || parent == "" {
		return nil
	}
	return e.s.MkdirAll(path.Join(e.tmp, parent))
}

func (e *sftpArchiveExtractor) addDir(raw string) error {
	if err := e.ctx.Err(); err != nil {
		return err
	}
	name, skip, ok := normalizeArchiveEntryName(raw, true)
	if skip {
		return nil
	}
	if !ok {
		return fmt.Errorf("压缩包包含不支持的路径或文件类型：%s", raw)
	}
	if err := e.registerDir(name, raw); err != nil {
		return err
	}
	return e.s.MkdirAll(path.Join(e.tmp, name))
}

func (e *sftpArchiveExtractor) addRegular(raw string, mode fs.FileMode, contents io.Reader) error {
	if err := e.ctx.Err(); err != nil {
		return err
	}
	name, _, ok := normalizeArchiveEntryName(raw, false)
	if !ok {
		return fmt.Errorf("压缩包包含不支持的路径或文件类型：%s", raw)
	}
	if err := e.registerNonDir(name, raw); err != nil {
		return err
	}
	if err := e.ensureParentDir(name); err != nil {
		return err
	}
	if e.progress != nil {
		e.progress(name)
	}
	out := path.Join(e.tmp, name)
	f, err := e.s.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	_, err = io.Copy(ctxWriter{ctx: e.ctx, w: f}, ctxReader{ctx: e.ctx, r: contents})
	if err == nil {
		err = f.Chmod(0o600 | (mode.Perm() & 0o100))
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	e.regFiles[name] = true
	return nil
}

func (e *sftpArchiveExtractor) addHardlink(raw, rawTarget string) error {
	if err := e.ctx.Err(); err != nil {
		return err
	}
	name, _, ok := normalizeArchiveEntryName(raw, false)
	if !ok {
		return fmt.Errorf("压缩包包含不支持的路径或文件类型：%s", raw)
	}
	target, ok := normalizeHardlinkTarget(rawTarget)
	if !ok {
		return fmt.Errorf("压缩包包含指向外部的链接：%s → %s", raw, rawTarget)
	}
	if target == name {
		return fmt.Errorf("压缩包包含指向自身的硬链接：%s", raw)
	}
	if err := e.registerNonDir(name, raw); err != nil {
		return err
	}
	if err := e.ensureParentDir(name); err != nil {
		return err
	}
	e.hardlinks = append(e.hardlinks, pendingArchiveHardlink{
		rawName:   raw,
		name:      name,
		rawTarget: rawTarget,
		target:    target,
	})
	e.hardlinkMap[name] = target
	return nil
}

func (e *sftpArchiveExtractor) addSymlink(raw, target string) error {
	if err := e.ctx.Err(); err != nil {
		return err
	}
	name, _, ok := normalizeArchiveEntryName(raw, false)
	if !ok {
		return fmt.Errorf("压缩包包含不支持的路径或文件类型：%s", raw)
	}
	if !validSymlinkTargetLexical(name, target) {
		return fmt.Errorf("压缩包包含指向外部的链接：%s → %s", raw, target)
	}
	if err := e.registerNonDir(name, raw); err != nil {
		return err
	}
	if err := e.ensureParentDir(name); err != nil {
		return err
	}
	e.symlinks = append(e.symlinks, pendingArchiveSymlink{
		rawName: raw,
		name:    name,
		target:  target,
	})
	e.symlinkMap[name] = target
	return nil
}

func (e *sftpArchiveExtractor) copyRegularFileNoOverwrite(srcPath, dstPath string, mode fs.FileMode) error {
	in, err := e.s.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := e.s.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	_, err = io.Copy(ctxWriter{ctx: e.ctx, w: out}, ctxReader{ctx: e.ctx, r: in})
	if err == nil {
		err = out.Chmod(0o600 | (mode.Perm() & 0o100))
	}
	return errors.Join(err, out.Close())
}

func (e *sftpArchiveExtractor) finalizeLinks() error {
	// Pass 2a：先建立硬链接（此时目录中尚未创建任何符号链接），确保全部硬链接目标均为 Pass 1 解出的普通文件。
	for _, l := range e.hardlinks {
		if err := e.ctx.Err(); err != nil {
			return err
		}
		rootTarget := l.target
		for hops := 0; ; hops++ {
			next, ok := e.hardlinkMap[rootTarget]
			if !ok {
				break
			}
			if hops >= maxArchiveSymlinkExpansions {
				return fmt.Errorf("压缩包包含循环硬链接：%s", l.rawName)
			}
			rootTarget = next
		}
		if !e.regFiles[rootTarget] {
			return fmt.Errorf("压缩包包含指向外部或非普通文件的硬链接：%s → %s", l.rawName, l.rawTarget)
		}
		srcPath := path.Join(e.tmp, rootTarget)
		dstPath := path.Join(e.tmp, l.name)
		st, err := e.s.Lstat(srcPath)
		if err != nil || !st.Mode().IsRegular() {
			return fmt.Errorf("压缩包包含指向外部或非普通文件的硬链接：%s → %s", l.rawName, l.rawTarget)
		}
		if _, err := e.s.Lstat(dstPath); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return err
			}
			return fmt.Errorf("压缩包包含重复或冲突的条目：%s", l.rawName)
		}
		if err := e.s.Link(srcPath, dstPath); err != nil {
			if errors.Is(err, sftp.ErrSSHFxOpUnsupported) {
				if cerr := e.copyRegularFileNoOverwrite(srcPath, dstPath, st.Mode()); cerr != nil {
					return cerr
				}
				continue
			}
			return err
		}
	}

	// Pass 2b：在创建任何符号链接前，先基于完整链接图全量校验链式相对软链与环路。
	for _, l := range e.symlinks {
		if err := e.ctx.Err(); err != nil {
			return err
		}
		if err := validateSymlinkWithinMap(l.name, e.symlinkMap); err != nil {
			return fmt.Errorf("压缩包包含指向外部的链接：%s → %s（%s）", l.rawName, l.target, err)
		}
	}
	for _, l := range e.symlinks {
		if err := e.ctx.Err(); err != nil {
			return err
		}
		outPath := path.Join(e.tmp, l.name)
		if _, err := e.s.Lstat(outPath); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return err
			}
			return fmt.Errorf("压缩包包含重复或冲突的条目：%s", l.rawName)
		}
		if err := e.s.Symlink(l.target, outPath); err != nil {
			return err
		}
		e.createdSymlinks = append(e.createdSymlinks, outPath)
	}
	return nil
}

func (e *sftpArchiveExtractor) cleanup() {
	// 先显式 unlink 已创建的符号链接，再有界并发清理临时目录，避免不标准 SFTP 误跟目录软链或取消后长时间阻塞。
	cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := len(e.createdSymlinks) - 1; i >= 0; i-- {
		if cleanCtx.Err() != nil {
			return
		}
		_ = e.s.Remove(e.createdSymlinks[i])
	}
	_ = removeAllSFTP(cleanCtx, e.s, e.tmp)
}

func extractRemoteArchive(ctx context.Context, s *sftp.Client, src, dst string, progress func(string)) error {
	name := strings.ToLower(src)
	isZIP := strings.HasSuffix(name, ".zip")
	if !isZIP && !strings.HasSuffix(name, ".tar.gz") && !strings.HasSuffix(name, ".tgz") {
		return errors.New("仅支持 .zip、.tar.gz、.tgz 压缩包")
	}
	if err := archiveDestination(s, dst); err != nil {
		return err
	}
	info, err := s.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("请选择普通压缩文件")
	}
	in, err := s.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := path.Join(path.Dir(dst), ".ferry-extract-"+rand.Text())
	if err := s.Mkdir(tmp); err != nil {
		return err
	}
	ex := newSFTPArchiveExtractor(ctx, s, tmp, progress)
	published := false
	defer func() {
		if !published {
			ex.cleanup()
		}
	}()
	if err := s.Chmod(tmp, 0o700); err != nil {
		return err
	}
	if isZIP {
		z, err := zip.NewReader(in, info.Size())
		if err != nil {
			return err
		}
		for _, entry := range z.File {
			if err := readZIPEntry(entry, ex); err != nil {
				return err
			}
		}
	} else if err := readTarGzip(in, ex); err != nil {
		return err
	}
	if err := ex.finalizeLinks(); err != nil {
		return err
	}
	if err := publishArchive(ctx, s, tmp, dst); err != nil {
		return err
	}
	published = true
	return nil
}

func readZIPEntry(entry *zip.File, ex *sftpArchiveExtractor) error {
	mode := entry.Mode()
	if mode&fs.ModeSymlink != 0 {
		in, err := entry.Open()
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(in, maxArchiveSymlinkTargetLen+1))
		closeErr := in.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if len(data) > maxArchiveSymlinkTargetLen {
			return fmt.Errorf("压缩包包含过长的符号链接目标：%s", entry.Name)
		}
		return ex.addSymlink(entry.Name, string(data))
	}
	if mode.IsDir() {
		return ex.addDir(entry.Name)
	}
	if !mode.IsRegular() {
		return fmt.Errorf("压缩包包含不支持的文件类型：%s", entry.Name)
	}
	in, err := entry.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	return ex.addRegular(entry.Name, mode, in)
}

func readTarGzip(in io.Reader, ex *sftpArchiveExtractor) error {
	gz, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			// Consume the rest of the stream so gzip can verify its checksum.
			_, err = io.Copy(io.Discard, gz)
			return err
		}
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			continue
		case tar.TypeDir:
			if err := ex.addDir(h.Name); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := ex.addRegular(h.Name, h.FileInfo().Mode(), tr); err != nil {
				return err
			}
		case tar.TypeLink:
			if err := ex.addHardlink(h.Name, h.Linkname); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := ex.addSymlink(h.Name, h.Linkname); err != nil {
				return err
			}
		default:
			return fmt.Errorf("压缩包包含不支持的文件类型：%s", h.Name)
		}
	}
}

func archiveEntryName(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\:\x00\r\n")
}

func archiveDestination(s *sftp.Client, dst string) error {
	if _, err := s.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s 已经存在，请使用其他名字", dst)
	}
	return nil
}

var archivePublish sync.Mutex

func publishArchive(ctx context.Context, s *sftp.Client, temporary, destination string) error {
	archivePublish.Lock()
	defer archivePublish.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := archiveDestination(s, destination); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Use the SFTP rename that rejects an existing destination.
	return s.Rename(temporary, destination)
}
