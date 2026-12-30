package agent

import (
	"archive/tar"
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

const (
	defaultMaxArchiveBytes   = int64(4 << 30)
	defaultMaxArchiveEntries = 200_000
)

type safeExtractOptions struct {
	strip            int
	requireSingleTop bool
	reserved         []string
	maxBytes         int64
	maxEntries       int
	rejectLinks      bool
	allowDangling    bool
	fixedFileMode    os.FileMode // 非零时所有普通文件统一使用此权限（如 deploy extractTar 的 0o644）
	check            func(name string, h *tar.Header) error
}

func (o safeExtractOptions) limitBytes() int64 {
	if o.maxBytes > 0 {
		return o.maxBytes
	}
	return defaultMaxArchiveBytes
}

func (o safeExtractOptions) limitEntries() int {
	if o.maxEntries > 0 {
		return o.maxEntries
	}
	return defaultMaxArchiveEntries
}

func (o safeExtractOptions) isReserved(name string) bool {
	for _, r := range o.reserved {
		if name == r {
			return true
		}
	}
	return false
}

// extractTarSafe 使用 Go os.OpenRoot 与两阶段链接建立安全解压 tar 流，
// 彻底杜绝链式相对符号链接逃逸、硬链接指向非普通文件、以及 setuid/setgid 权限残留。
func extractTarSafe(tr *tar.Reader, dst string, opts safeExtractOptions) error {
	if opts.strip < 0 || opts.strip > maxPackageStrip {
		return fmt.Errorf("压缩包剥离层数无效：%d", opts.strip)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()

	type pendingLink struct {
		rawName, name, target string
		hard                  bool
	}
	var links []pendingLink
	var expanded int64
	maxBytes := opts.limitBytes()
	maxEntries := opts.limitEntries()
	prefix := ""

	for entries := 0; ; entries++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		// 忽略 PAX 全局/扩展头等纯元数据条目
		if h.Typeflag == tar.TypeXHeader || h.Typeflag == tar.TypeXGlobalHeader || h.Typeflag == tar.TypeGNULongName || h.Typeflag == tar.TypeGNULongLink {
			continue
		}
		if h.Size < 0 || h.Size > maxBytes-expanded || entries >= maxEntries {
			return errors.New("归档解压大小或文件数量超出限制")
		}
		expanded += h.Size

		if strings.HasPrefix(h.Name, "/") || strings.Contains(h.Name, "\\") {
			return fmt.Errorf("压缩包里有越界路径：%s", h.Name)
		}
		rawClean := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if rawClean == "." && h.Typeflag == tar.TypeDir {
			continue
		}
		if !runtimeArchivePath(rawClean) {
			return fmt.Errorf("压缩包里有越界路径：%s", h.Name)
		}

		var name string
		switch {
		case opts.requireSingleTop:
			top, rest, _ := strings.Cut(rawClean, "/")
			if prefix == "" {
				prefix = top
			}
			if top != prefix || (rest == "" && h.Typeflag != tar.TypeDir) {
				return errors.New("归档需要包含一个顶级安装目录")
			}
			if rest == "" {
				continue
			}
			name = rest
		case opts.strip > 0:
			rest, err := archivePath(h.Name, opts.strip)
			if err != nil {
				return err
			}
			if rest == "" || rest == "." {
				continue
			}
			name = rest
		default:
			name = rawClean
		}
		if !runtimeArchivePath(name) {
			return fmt.Errorf("压缩包里有越界路径：%s", h.Name)
		}
		if opts.isReserved(name) {
			return fmt.Errorf("归档包含保留的 Ferry 记录文件：%s", name)
		}
		if opts.check != nil {
			if err := opts.check(name, h); err != nil {
				return err
			}
		}

		switch h.Typeflag {
		case tar.TypeDir:
			if err := mkdirRuntimeArchiveDirs(root, name); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := mkdirRuntimeArchiveDirs(root, path.Dir(name)); err != nil {
				return err
			}
			mode := os.FileMode(h.Mode).Perm()&0o755 | 0o600
			if opts.fixedFileMode != 0 {
				mode = opts.fixedFileMode
			}
			out, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			n, copyErr := io.Copy(out, io.LimitReader(tr, h.Size+1))
			if copyErr == nil && n > h.Size {
				copyErr = errors.New("归档条目内容超出声明大小")
			}
			if err := errors.Join(copyErr, out.Close()); err != nil {
				return err
			}
			if err := root.Chmod(name, mode); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if opts.rejectLinks {
				return fmt.Errorf("压缩包里有不支持的条目类型（%c）：%s", h.Typeflag, h.Name)
			}
			target := h.Linkname
			if target == "" || path.IsAbs(target) || strings.Contains(target, "\\") ||
				!runtimeArchivePath(path.Join(path.Dir(name), target)) {
				return fmt.Errorf("压缩包里有指向外部的链接：%s → %s", h.Name, target)
			}
			if err := mkdirRuntimeArchiveDirs(root, path.Dir(name)); err != nil {
				return err
			}
			links = append(links, pendingLink{rawName: h.Name, name: name, target: target, hard: false})
		case tar.TypeLink:
			if opts.rejectLinks {
				return fmt.Errorf("压缩包里有不支持的条目类型（%c）：%s", h.Typeflag, h.Name)
			}
			var target string
			switch {
			case opts.requireSingleTop:
				cleanTarget := path.Clean(strings.TrimPrefix(h.Linkname, "./"))
				if prefix != "" {
					rel, ok := strings.CutPrefix(cleanTarget, prefix+"/")
					if !ok {
						return fmt.Errorf("压缩包里有指向外部的链接：%s → %s", h.Name, h.Linkname)
					}
					target = rel
				} else {
					target = cleanTarget
				}
			case opts.strip > 0:
				lr, err := archivePath(h.Linkname, opts.strip)
				if err != nil || lr == "" || lr == "." {
					return fmt.Errorf("压缩包里有指向外部的链接：%s → %s", h.Name, h.Linkname)
				}
				target = lr
			default:
				target = path.Clean(strings.TrimPrefix(h.Linkname, "./"))
			}
			if !runtimeArchivePath(target) || strings.HasPrefix(h.Linkname, "/") || strings.Contains(h.Linkname, "\\") {
				return fmt.Errorf("压缩包里有指向外部的链接：%s → %s", h.Name, h.Linkname)
			}
			if err := mkdirRuntimeArchiveDirs(root, path.Dir(name)); err != nil {
				return err
			}
			links = append(links, pendingLink{rawName: h.Name, name: name, target: target, hard: true})
		default:
			return fmt.Errorf("压缩包里有不支持的条目类型（%c）：%s", h.Typeflag, h.Name)
		}
	}

	// Pass 2a：先建立硬链接，确保全部硬链接目标均为 Pass 1 解出的普通文件。
	for _, l := range links {
		if !l.hard {
			continue
		}
		if st, err := root.Lstat(l.target); err != nil || !st.Mode().IsRegular() {
			return fmt.Errorf("压缩包里有指向外部的链接（硬链接目标不是包内普通文件）：%s → %s", l.rawName, l.target)
		}
		if err := root.Link(l.target, l.name); err != nil {
			return err
		}
	}
	// Pass 2b：再建立符号链接（此时所有普通文件与目录已就位，os.Root 禁止任何路径穿越）。
	for _, l := range links {
		if l.hard {
			continue
		}
		if err := root.Symlink(l.target, l.name); err != nil {
			return fmt.Errorf("压缩包里有指向外部的链接：%s → %s：%w", l.rawName, l.target, err)
		}
	}
	// Pass 2c：统一通过 os.Root.Stat + 悬空链式语义解析校验全部符号链接（含链式多级软链）不逃逸出 dst。
	for _, l := range links {
		if l.hard {
			continue
		}
		if _, err := root.Stat(l.name); err != nil {
			if opts.allowDangling && errors.Is(err, os.ErrNotExist) {
				if derr := validateSymlinkWithinRoot(root, l.name); derr != nil {
					return fmt.Errorf("压缩包里有指向外部的链接：%s → %s：%w", l.rawName, l.target, derr)
				}
				continue
			}
			return fmt.Errorf("压缩包里有指向外部的链接：%s → %s：%w", l.rawName, l.target, err)
		}
	}
	return nil
}

// validateSymlinkWithinRoot 对悬空（目标暂不存在）的符号链接逐段模拟内核符号链接展开，
// 防止通过「已存在的上级软链 + 暂不存在的中间目录 + ../..」逃逸出解压根目录。
func validateSymlinkWithinRoot(root *os.Root, linkName string) error {
	segs := strings.Split(linkName, "/")
	cur := ""
	expansions := 0
	for len(segs) > 0 {
		seg := segs[0]
		segs = segs[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if cur == "" {
				return errors.New("链接解析越界")
			}
			if i := strings.LastIndexByte(cur, '/'); i >= 0 {
				cur = cur[:i]
			} else {
				cur = ""
			}
			continue
		}
		next := seg
		if cur != "" {
			next = cur + "/" + seg
		}
		st, err := root.Lstat(next)
		if err == nil && st.Mode()&os.ModeSymlink != 0 {
			expansions++
			if expansions > 40 {
				return errors.New("符号链接嵌套过深或存在环路")
			}
			target, rerr := root.Readlink(next)
			if rerr != nil || target == "" || path.IsAbs(target) || strings.Contains(target, "\\") {
				return errors.New("符号链接目标无效")
			}
			tSegs := strings.Split(target, "/")
			segs = append(tSegs, segs...)
			continue
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		cur = next
	}
	return nil
}

// extractZipSafe 使用 Go os.OpenRoot 与两阶段符号链接校验安全解压 zip。
func extractZipSafe(src, dst string, opts safeExtractOptions) error {
	if opts.strip < 0 || opts.strip > maxPackageStrip {
		return fmt.Errorf("压缩包剥离层数无效：%d", opts.strip)
	}
	z, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer z.Close()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()

	type pendingSym struct {
		rawName, name, target string
	}
	var syms []pendingSym
	var expanded int64
	maxBytes := opts.limitBytes()
	maxEntries := opts.limitEntries()

	if len(z.File) > maxEntries {
		return errors.New("归档文件数量超出限制")
	}

	for _, f := range z.File {
		if strings.HasPrefix(f.Name, "/") || strings.Contains(f.Name, "\\") {
			return fmt.Errorf("压缩包里有越界路径：%s", f.Name)
		}
		rawClean := path.Clean(strings.TrimPrefix(f.Name, "./"))
		if rawClean != "." && !runtimeArchivePath(rawClean) {
			return fmt.Errorf("压缩包里有越界路径：%s", f.Name)
		}
		rest, err := archivePath(f.Name, opts.strip)
		if err != nil {
			return err
		}
		if rest == "" || rest == "." {
			continue
		}
		if !runtimeArchivePath(rest) {
			return fmt.Errorf("压缩包里有越界路径：%s", f.Name)
		}
		if opts.isReserved(rest) {
			return fmt.Errorf("归档包含保留的 Ferry 记录文件：%s", rest)
		}
		if f.FileInfo().IsDir() {
			if err := mkdirRuntimeArchiveDirs(root, rest); err != nil {
				return err
			}
			continue
		}
		if err := mkdirRuntimeArchiveDirs(root, path.Dir(rest)); err != nil {
			return err
		}
		if f.Mode()&os.ModeSymlink != 0 {
			if opts.rejectLinks {
				return fmt.Errorf("压缩包里有不支持的符号链接：%s", f.Name)
			}
			rc, err := f.Open()
			if err != nil {
				return err
			}
			linkBytes, err := io.ReadAll(io.LimitReader(rc, 4096))
			rc.Close()
			if err != nil {
				return err
			}
			target := strings.TrimSpace(string(linkBytes))
			if target == "" || path.IsAbs(target) || strings.Contains(target, "\\") ||
				!runtimeArchivePath(path.Join(path.Dir(rest), target)) {
				return fmt.Errorf("压缩包里有指向外部的链接：%s → %s", f.Name, target)
			}
			syms = append(syms, pendingSym{rawName: f.Name, name: rest, target: target})
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode().Perm()&0o755 | 0o600
		out, err := root.OpenFile(rest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			rc.Close()
			return err
		}
		remain := maxBytes - expanded
		n, copyErr := io.Copy(out, io.LimitReader(rc, remain+1))
		rc.Close()
		if copyErr == nil && n > remain {
			copyErr = errors.New("归档解压大小超出限制")
		}
		expanded += n
		if err := errors.Join(copyErr, out.Close()); err != nil {
			return err
		}
		if err := root.Chmod(rest, mode); err != nil {
			return err
		}
	}

	for _, l := range syms {
		if err := root.Symlink(l.target, l.name); err != nil {
			return fmt.Errorf("压缩包里有指向外部的链接：%s → %s：%w", l.rawName, l.target, err)
		}
	}
	for _, l := range syms {
		if _, err := root.Stat(l.name); err != nil {
			if opts.allowDangling && errors.Is(err, os.ErrNotExist) {
				if derr := validateSymlinkWithinRoot(root, l.name); derr != nil {
					return fmt.Errorf("压缩包里有指向外部的链接：%s → %s：%w", l.rawName, l.target, derr)
				}
				continue
			}
			return fmt.Errorf("压缩包里有指向外部的链接：%s → %s：%w", l.rawName, l.target, err)
		}
	}
	return nil
}

// drainGzipTrailer 读完 gzip 剩余字节以校验 CRC 与尾部，防止截断/尾部炸弹。
func drainGzipTrailer(r io.Reader) error {
	_, err := io.CopyN(io.Discard, r, 1<<20)
	if err == io.EOF {
		return nil
	}
	if err == nil {
		return errors.New("归档尾部超出大小限制")
	}
	return err
}
