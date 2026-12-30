package agent

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// SafeFS 原语：统一封装 os.OpenRoot、O_NOFOLLOW、O_NONBLOCK、fd 级 fchmod/fchown 与路径链 root 属主校验，
// 消除在用户可写目录与外部路径中执行权限修正、文件同步与保留目录迁移时的符号链接逃逸与 FIFO 阻塞风险。

// safeOpenRoot 校验 dir 本身不是符号链接且为真实目录后打开 os.Root。
func safeOpenRoot(dir string) (*os.Root, error) {
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("拒绝打开符号链接目录：%s", dir)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("路径不是目录：%s", dir)
	}
	return os.OpenRoot(dir)
}

// safeOpenSubRoot 在已打开的 parentRoot 约束下无符号链接地打开子目录 *os.Root：
// 先经 openNoFollowInRoot 逐级 O_NOFOLLOW 打开目录并保持 fd 锁定 inode，再经 parentRoot.OpenRoot 打开子 Root，
// 并以 os.SameFile 核对二者指向同一目录 inode，彻底消除 Lstat->OpenRoot 竞态及 root 内部软链跳转。
func safeOpenSubRoot(parentRoot *os.Root, rel string) (*os.Root, error) {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return nil, err
	}
	f, st1, err := openNoFollowInRoot(parentRoot, clean)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if !st1.IsDir() {
		return nil, fmt.Errorf("路径不是真实目录：%s", clean)
	}
	subRoot, err := parentRoot.OpenRoot(clean)
	if err != nil {
		return nil, err
	}
	subDir, err := subRoot.Open(".")
	if err != nil {
		_ = subRoot.Close()
		return nil, err
	}
	st2, err := subDir.Stat()
	_ = subDir.Close()
	if err != nil {
		_ = subRoot.Close()
		return nil, err
	}
	if !os.SameFile(st1, st2) {
		_ = subRoot.Close()
		return nil, fmt.Errorf("目录打开期间发生并发替换，已拒绝：%s", clean)
	}
	return subRoot, nil
}

// safeOpenOrCreateDirRoot 从最深的受 root 独占控制的可信祖先目录打开锚点 *os.Root，
// 在该锚点内通过 safeRootEnsureDir + safeOpenSubRoot 逐级校验/创建并打开目标目录 *os.Root，
// 避免在非 root 可写父目录（如遗留 <appDir>/data/acme-web）上执行裸 os.MkdirAll 或 Lstat->OpenRoot 竞态。
func safeOpenOrCreateDirRoot(dir string, mode os.FileMode) (*os.Root, error) {
	if dir == "" || (!filepath.IsAbs(dir) && !strings.HasPrefix(dir, "/")) {
		return nil, fmt.Errorf("目录必须是绝对路径：%q", dir)
	}
	clean := filepath.Clean(filepath.FromSlash(dir))
	if filepath.Dir(clean) == clean {
		return nil, fmt.Errorf("拒绝直接使用文件系统根目录：%s", clean)
	}
	var chain []string
	for cur := clean; ; {
		chain = append(chain, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}

	anchorPath := chain[0]
	anchorIdx := 0
	rootControlled := true
	for i := 0; i < len(chain)-1; i++ {
		d := chain[i]
		uid, m, err := ancestorOwnerOf(d)
		if err != nil {
			if os.IsNotExist(err) {
				break
			}
			return nil, err
		}
		if m&os.ModeSymlink != 0 {
			if !rootControlled || uid != 0 {
				return nil, fmt.Errorf("路径链包含不可信符号链接：%s", d)
			}
			realTarget, rerr := filepath.EvalSymlinks(d)
			if rerr != nil {
				return nil, rerr
			}
			if cerr := checkAncestorsNoUntrustedSymlink(filepath.Dir(realTarget)); cerr != nil {
				return nil, cerr
			}
			ruid, rm, rerr := ancestorOwnerOf(realTarget)
			if rerr != nil {
				return nil, rerr
			}
			if rm&os.ModeSymlink != 0 || !rm.IsDir() {
				return nil, fmt.Errorf("路径链符号链接目标不是真实目录：%s", d)
			}
			anchorPath = filepath.Clean(realTarget)
			anchorIdx = i
			if ruid != 0 || rm.Perm()&0o022 != 0 || rm&os.ModeSticky != 0 {
				rootControlled = false
			}
			continue
		}
		if !m.IsDir() {
			return nil, fmt.Errorf("路径链祖先不是目录：%s", d)
		}
		if i == 0 {
			anchorPath = d
			anchorIdx = 0
			if uid != 0 || m.Perm()&0o022 != 0 || m&os.ModeSticky != 0 {
				rootControlled = false
			}
			continue
		}
		if rootControlled {
			if uid == 0 && m.Perm()&0o022 == 0 && m&os.ModeSticky == 0 {
				anchorPath = filepath.Join(anchorPath, filepath.Base(d))
				anchorIdx = i
			} else {
				rootControlled = false
			}
		}
	}

	rel, err := filepath.Rel(chain[anchorIdx], clean)
	if err != nil {
		return nil, err
	}
	relSlash := filepath.ToSlash(rel)
	anchorRoot, err := safeOpenRoot(anchorPath)
	if err != nil {
		return nil, err
	}
	defer anchorRoot.Close()
	if err := safeRootEnsureDir(anchorRoot, relSlash, mode, -1, -1, false); err != nil {
		return nil, err
	}
	return safeOpenSubRoot(anchorRoot, relSlash)
}

// safeOpenRegular 以 O_NOFOLLOW|O_NONBLOCK 打开普通文件并复核文件类型。
func safeOpenRegular(p string) (*os.File, error) {
	return openRegularNonBlocking(p)
}

// safeReadFileLimit 安全读取不超过 maxBytes 字节的普通文件（拒绝符号链接与 FIFO）。
func safeReadFileLimit(p string, maxBytes int64) ([]byte, error) {
	f, err := safeOpenRegular(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("文件过大：%s", p)
	}
	return data, nil
}

// safeCleanRel 校验并返回安全的 root 内相对路径（使用 / 分隔，不含 .. 或前导 /）。
func safeCleanRel(raw string) (string, error) {
	if raw == "" || strings.Contains(raw, "\\") || strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("无效相对路径：%q", raw)
	}
	if path.IsAbs(raw) {
		return "", fmt.Errorf("路径越界：%q", raw)
	}
	clean := path.Clean(strings.TrimPrefix(raw, "./"))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return "", fmt.Errorf("路径越界：%q", raw)
	}
	return clean, nil
}

func splitRootParent(rel string) (parent, base string) {
	if !strings.Contains(rel, "/") {
		return ".", rel
	}
	return path.Dir(rel), path.Base(rel)
}

func joinRootRel(parent, name string) string {
	if parent == "" || parent == "." {
		return name
	}
	return parent + "/" + name
}

func safeRandToken() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// safeRootCreateTemp 在 os.Root 的 dirRel 目录下以 O_CREATE|O_EXCL 创建随机名临时文件。
func safeRootCreateTemp(root *os.Root, dirRel, prefix string, perm os.FileMode) (*os.File, string, error) {
	for range 32 {
		tok, err := safeRandToken()
		if err != nil {
			return nil, "", err
		}
		tmpRel := joinRootRel(dirRel, prefix+tok)
		f, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			return f, tmpRel, nil
		}
		if !os.IsExist(err) {
			return nil, "", err
		}
	}
	return nil, "", errors.New("创建临时文件失败：重试次数耗尽")
}

// safeRootWriteFile 在 os.Root 约束下原子写入普通文件，关闭前通过 fd 设置权限与可选属主。
func safeRootWriteFile(root *os.Root, rel string, data []byte, mode os.FileMode, uid, gid int) error {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return err
	}
	parent, _ := splitRootParent(clean)
	f, tmpRel, err := safeRootCreateTemp(root, parent, ".ferry-tmp-", mode)
	if err != nil {
		return err
	}
	cleanup := func(cause error) error {
		_ = f.Close()
		_ = root.Remove(tmpRel)
		return cause
	}
	if _, err := f.Write(data); err != nil {
		return cleanup(err)
	}
	if err := f.Chmod(mode); err != nil {
		return cleanup(err)
	}
	if uid >= 0 {
		_ = f.Chown(uid, gid)
	}
	if err := f.Sync(); err != nil {
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmpRel)
		return err
	}
	if err := root.Rename(tmpRel, clean); err != nil {
		_ = root.Remove(tmpRel)
		return err
	}
	return nil
}

// safeRootCopyRegularFile 在 os.Root 约束下原子复制普通文件，并使用 fd 级 fchmod/fchown。
func safeRootCopyRegularFile(root *os.Root, srcPath, dstRel string, mode os.FileMode, uid, gid int) error {
	clean, err := safeCleanRel(dstRel)
	if err != nil {
		return err
	}
	in, err := safeOpenRegular(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	parent, _ := splitRootParent(clean)
	out, tmpRel, err := safeRootCreateTemp(root, parent, ".ferry-tmp-", mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	var chmodErr error
	if copyErr == nil {
		chmodErr = out.Chmod(mode)
	}
	if copyErr == nil && chmodErr == nil && uid >= 0 {
		_ = out.Chown(uid, gid)
	}
	closeErr := out.Close()
	if copyErr != nil || chmodErr != nil || closeErr != nil {
		_ = root.Remove(tmpRel)
		if copyErr != nil {
			return copyErr
		}
		if chmodErr != nil {
			return chmodErr
		}
		return closeErr
	}
	if err := root.Rename(tmpRel, clean); err != nil {
		_ = root.Remove(tmpRel)
		return err
	}
	return nil
}

// safeRootReplaceSymlink 在 os.Root 约束下原子替换符号链接，不使用可预测临时路径。
func safeRootReplaceSymlink(root *os.Root, target, dstRel string, uid, gid int) error {
	clean, err := safeCleanRel(dstRel)
	if err != nil {
		return err
	}
	parent, _ := splitRootParent(clean)
	var tmpRel string
	for range 32 {
		tok, err := safeRandToken()
		if err != nil {
			return err
		}
		cand := joinRootRel(parent, ".ferry-tmp-"+tok)
		err = root.Symlink(target, cand)
		if err == nil {
			tmpRel = cand
			break
		}
		if !os.IsExist(err) {
			return err
		}
	}
	if tmpRel == "" {
		return errors.New("创建临时符号链接失败：重试次数耗尽")
	}
	if uid >= 0 {
		_ = root.Lchown(tmpRel, uid, gid)
	}
	if err := root.Rename(tmpRel, clean); err != nil {
		_ = root.Remove(tmpRel)
		return err
	}
	return nil
}

// safeRootEnsureDir 在 os.Root 内逐级确保 rel 为真实目录（拒绝符号链接），并按 fd 级设置权限与可选属主。
func safeRootEnsureDir(root *os.Root, rel string, mode os.FileMode, uid, gid int, replaceNonDir bool) error {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return err
	}
	parts := strings.Split(clean, "/")
	cur := ""
	for i, part := range parts {
		cur = joinRootRel(cur, part)
		last := i == len(parts)-1
		st, err := root.Lstat(cur)
		if err != nil {
			if !os.IsNotExist(err) {
				return err
			}
			if err := root.Mkdir(cur, mode); err != nil {
				return err
			}
			if err := safeRootChmodChownNoFollow(root, cur, mode, uid, gid); err != nil {
				return err
			}
			continue
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			if !replaceNonDir {
				return fmt.Errorf("路径不是真实目录（拒绝符号链接）：%s", cur)
			}
			if err := root.Remove(cur); err != nil {
				return err
			}
			if err := root.Mkdir(cur, mode); err != nil {
				return err
			}
			if err := safeRootChmodChownNoFollow(root, cur, mode, uid, gid); err != nil {
				return err
			}
			continue
		}
		if last {
			if err := safeRootChmodChownNoFollow(root, cur, mode, uid, gid); err != nil {
				return err
			}
		}
	}
	return nil
}

// safePickTempRel 在 dstRoot 的 parentRel 目录下挑选一个尚不存在的随机名临时相对路径。
func safePickTempRel(dstRoot *os.Root, parentRel, prefix string) (tmpRel, tmpBase string, err error) {
	for range 32 {
		tok, err := safeRandToken()
		if err != nil {
			return "", "", err
		}
		base := prefix + tok
		rel := joinRootRel(parentRel, base)
		if _, err := dstRoot.Lstat(rel); os.IsNotExist(err) {
			return rel, base, nil
		} else if err != nil {
			return "", "", err
		}
	}
	return "", "", errors.New("创建临时迁移路径失败：重试次数耗尽")
}

// safeRootCleanupTemp 清理 os.Root 内的随机临时迁移路径；若内含只读子目录导致首次 RemoveAll 失败，
// 仅在临时目录内部（拒绝符号链接）临时补回 0700 权限后再删，绝不触碰目标路径。
func safeRootCleanupTemp(root *os.Root, tmpRel string) {
	if err := root.RemoveAll(tmpRel); err == nil || os.IsNotExist(err) {
		return
	}
	var makeWritable func(rel string)
	makeWritable = func(rel string) {
		st, err := root.Lstat(rel)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return
		}
		_ = safeRootChmodChownNoFollow(root, rel, st.Mode().Perm()|0o700, -1, -1)
		f, dirSt, err := openNoFollowInRoot(root, rel)
		if err != nil || !dirSt.IsDir() {
			if f != nil {
				_ = f.Close()
			}
			return
		}
		ents, _ := f.ReadDir(-1)
		_ = f.Close()
		for _, e := range ents {
			makeWritable(joinRootRel(rel, e.Name()))
		}
	}
	makeWritable(tmpRel)
	_ = root.RemoveAll(tmpRel)
}

// safeCopyTreeIntoRoot 将 srcPath（文件、符号链接或目录树）严格复制到 dstRoot 的 dstRel 下，
// 拒绝目标已存在（不忽略 Mkdir EEXIST、普通文件采用 O_CREATE|O_EXCL）并杜绝符号链接逃逸；
// 复制期间保持新建目录为 mode.Perm()|0o700，待遍历结束后按最深优先（后序）统一恢复目录 mtime、属主与最终权限。
func safeCopyTreeIntoRoot(srcPath string, dstRoot *os.Root, dstRel string, uid, gid int, doChown bool) error {
	baseRel, err := safeCleanRel(dstRel)
	if err != nil {
		return err
	}
	applyUID, applyGID := -1, -1
	if doChown {
		applyUID, applyGID = uid, gid
	}
	type copiedRootDir struct {
		rel      string
		perm     os.FileMode
		uid, gid int
		mtime    time.Time
	}
	var dirs []copiedRootDir
	err = filepath.WalkDir(srcPath, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcPath, p)
		if err != nil {
			return err
		}
		targetRel := baseRel
		if rel != "." {
			targetRel = joinRootRel(baseRel, filepath.ToSlash(rel))
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		mode := fi.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			linkTarget, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if err := dstRoot.Symlink(linkTarget, targetRel); err != nil {
				return err
			}
			if doChown {
				_ = dstRoot.Lchown(targetRel, uid, gid)
			} else if u, g, ok := fileOwner(fi); ok && os.Geteuid() == 0 {
				_ = dstRoot.Lchown(targetRel, u, g)
			}
		case mode.IsDir():
			if err := dstRoot.Mkdir(targetRel, mode.Perm()|0o700); err != nil {
				return err
			}
			cu, cg := applyUID, applyGID
			if !doChown {
				if u, g, ok := fileOwner(fi); ok && os.Geteuid() == 0 {
					cu, cg = u, g
				}
			}
			dirs = append(dirs, copiedRootDir{
				rel:   targetRel,
				perm:  mode.Perm(),
				uid:   cu,
				gid:   cg,
				mtime: fi.ModTime(),
			})
		case mode.IsRegular():
			in, err := safeOpenRegular(p)
			if err != nil {
				return err
			}
			out, err := dstRoot.OpenFile(targetRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm())
			if err != nil {
				in.Close()
				return err
			}
			_, copyErr := io.Copy(out, in)
			in.Close()
			var metaErr error
			if copyErr == nil {
				metaErr = out.Chmod(mode.Perm())
			}
			if copyErr == nil && metaErr == nil {
				if doChown {
					_ = out.Chown(uid, gid)
				} else if u, g, ok := fileOwner(fi); ok && os.Geteuid() == 0 {
					_ = out.Chown(u, g)
				}
			}
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if metaErr != nil {
				return metaErr
			}
			if closeErr != nil {
				return closeErr
			}
			_ = safeRootChtimesNoFollow(dstRoot, targetRel, fi.ModTime(), fi.ModTime())
		default:
			return nil
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		_ = safeRootChtimesNoFollow(dstRoot, d.rel, d.mtime, d.mtime)
		if err := safeRootChmodChownNoFollow(dstRoot, d.rel, d.perm, d.uid, d.gid); err != nil {
			return err
		}
	}
	return nil
}

// verifySafeAccessTarget 校验自动修权目标 p：
//  1. 叶子路径 p 绝不能是符号链接，且必须是普通文件或目录；
//  2. 路径链中若出现符号链接，只允许位于 root 所有、不可组/其他写且非 sticky 祖先链下的 root 符号链接
//     （兼容 macOS /var -> /private/var、usr-merge /sbin -> usr/sbin 及软链 TMPDIR），拒绝任何非 root 或用户可写目录内的符号链接；
//  3. 返回经 EvalSymlinks 解析后的规范真实路径，便于调用方再次核验 protectedPath/otherHome。
func verifySafeAccessTarget(p string) (string, error) {
	if p == "" || (!filepath.IsAbs(p) && !strings.HasPrefix(p, "/")) {
		return "", fmt.Errorf("无效绝对路径：%q", p)
	}
	clean := filepath.Clean(filepath.FromSlash(p))
	fi, err := os.Lstat(clean)
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("拒绝修改符号链接权限：%s", p)
	}
	if !fi.Mode().IsRegular() && !fi.IsDir() {
		return "", fmt.Errorf("拒绝修改特殊文件权限：%s", p)
	}
	// 逐级检查所有祖先目录，防止非 root 用户在可写父目录中布置中间符号链接。
	if err := checkAncestorsNoUntrustedSymlink(filepath.Dir(clean)); err != nil {
		return "", err
	}
	realP, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", err
	}
	rfi, err := os.Lstat(realP)
	if err != nil {
		return "", err
	}
	if rfi.Mode()&os.ModeSymlink != 0 || (!rfi.Mode().IsRegular() && !rfi.IsDir()) {
		return "", fmt.Errorf("目标解析后不是普通文件或目录：%s", p)
	}
	return filepath.ToSlash(filepath.Clean(realP)), nil
}

var ancestorOwnerOf = ownerOf

// checkAncestorsNoUntrustedSymlink 逐级检查祖先目录链；遇到符号链接时，
// 必须满足该符号链接本身及其全部上级目录均归 root 所有、非组/其他用户可写且非 sticky。
func checkAncestorsNoUntrustedSymlink(dir string) error {
	var chain []string
	for cur := dir; ; {
		chain = append(chain, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	// 从根向下检查：记录当前前缀是否完全受 root 独占控制。
	rootControlled := true
	for i := len(chain) - 1; i >= 0; i-- {
		d := chain[i]
		uid, mode, err := ancestorOwnerOf(d)
		if err != nil {
			return err
		}
		if mode&os.ModeSymlink != 0 {
			if !rootControlled || uid != 0 {
				return fmt.Errorf("路径链包含不可信符号链接：%s", d)
			}
			continue
		}
		if !mode.IsDir() {
			return fmt.Errorf("路径链祖先不是目录：%s", d)
		}
		if uid != 0 || mode.Perm()&0o022 != 0 || mode&os.ModeSticky != 0 {
			rootControlled = false
		}
	}
	return nil
}

// verifyRootOwnedPathChain 校验路径 p 自身路径链、解析后真实路径及全部真实祖先目录均归 root 所有
// 且非组/其他用户可写、非 sticky（复用于可执行文件与受信任系统路径校验）。
func verifyRootOwnedPathChain(p string) (string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", fmt.Errorf("不可信的路径：%q", p)
	}
	realP, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if err := checkRootOwnedChain(filepath.Dir(p)); err != nil {
		return "", err
	}
	if err := checkRootOwnedRealChain(realP); err != nil {
		return "", err
	}
	return realP, nil
}

func checkRootOwnedRealChain(p string) error {
	parent := filepath.Dir(p)
	if parent != p {
		if err := checkRootOwnedRealChain(parent); err != nil {
			return err
		}
	}
	uid, mode, err := ownerOf(p)
	if err != nil {
		return err
	}
	if mode&os.ModeSymlink != 0 {
		return fmt.Errorf("真实路径不能包含符号链接：%s", p)
	}
	if uid != 0 || mode.Perm()&0o022 != 0 || mode&os.ModeSticky != 0 {
		return fmt.Errorf("路径 %s 必须是 root 所有且其他用户不可写", p)
	}
	return nil
}

// cleanProcRootRel 将进程内路径规范化为严格位于 /proc/<pid>/root 内的相对路径（不含前导 / 或 ..），
// 防止 filepath.Join("/proc/<pid>/root", "/../../../../etc/...") 词法折叠逃逸出进程根目录。
func cleanProcRootRel(p string) string {
	if p == "" || strings.ContainsRune(p, 0) {
		return ""
	}
	rel := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(p)), "/")
	if rel == "" || rel == "." || strings.HasPrefix(rel, "../") || rel == ".." {
		return ""
	}
	return rel
}

// openProcRootRegular 通过 os.OpenRoot(procRoot) 与非阻塞打开读取进程根目录内的普通文件，
// 限制符号链接不逃逸出 procRoot，并拒绝 FIFO、设备文件（如 /dev/zero）与目录。
// 注：Linux 上 /proc/<pid>/root 本身是内核提供的魔法符号链接，因此这里使用 os.OpenRoot 而非 safeOpenRoot。
func openProcRootRegular(procRoot, p string) (*os.File, os.FileInfo, error) {
	if procRoot == "" {
		return nil, nil, errors.New("缺少进程根目录")
	}
	rel := cleanProcRootRel(p)
	if rel == "" {
		return nil, nil, fmt.Errorf("无效进程路径：%q", p)
	}
	root, err := os.OpenRoot(procRoot)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	return openRootRegularNonBlocking(root, rel)
}

// safeRootReadFileNoFollow 在 os.Root 约束下逐级 O_NOFOLLOW 打开并读取不超过 maxBytes 字节的普通文件。
func safeRootReadFileNoFollow(root *os.Root, rel string, maxBytes int64) ([]byte, os.FileInfo, error) {
	f, st, err := openNoFollowInRoot(root, rel)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	if !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("拒绝读取非普通文件：%s", rel)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, nil, fmt.Errorf("文件过大：%s", rel)
	}
	return data, st, nil
}

// safeRootNoSymlinkChain 逐级校验 root 内 rel 路径链不包含任何符号链接，且所有已存在的中间段均为真实目录。
// allowMissing 为 true 时允许目标或其尚未创建的后缀不存在（但所有已存在的祖先仍必须是非软链真实目录）。
func safeRootNoSymlinkChain(root *os.Root, rel string, allowMissing bool) (os.FileInfo, error) {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(clean, "/")
	cur := ""
	var lastInfo os.FileInfo
	for i, seg := range parts {
		cur = joinRootRel(cur, seg)
		st, err := root.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) && allowMissing {
				return nil, os.ErrNotExist
			}
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("路径包含符号链接，已拒绝：%s", cur)
		}
		if i < len(parts)-1 && !st.IsDir() {
			return nil, fmt.Errorf("中间路径不是真实目录：%s", cur)
		}
		lastInfo = st
	}
	return lastInfo, nil
}

// safeRootChownTree 在 os.Root 约束下递归修改 rel 树内所有条目的属主，绝不跟随任何符号链接。
func safeRootChownTree(sys System, root *os.Root, rel string, uid, gid int) error {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return err
	}
	if _, err := safeRootNoSymlinkChain(root, clean, false); err != nil {
		return err
	}
	realSys := isRealSystem(sys)
	var walk func(curRel string) error
	walk = func(curRel string) error {
		st, err := root.Lstat(curRel)
		if err != nil {
			return err
		}
		fullPath := filepath.Join(root.Name(), filepath.FromSlash(curRel))
		if st.Mode()&os.ModeSymlink != 0 {
			if realSys {
				return root.Lchown(curRel, uid, gid)
			}
			return sys.Lchown(fullPath, uid, gid)
		}
		if !st.IsDir() {
			if realSys {
				return root.Lchown(curRel, uid, gid)
			}
			return sys.Lchown(fullPath, uid, gid)
		}
		f, dirSt, err := openNoFollowInRoot(root, curRel)
		if err != nil {
			return err
		}
		if !dirSt.IsDir() {
			f.Close()
			return fmt.Errorf("路径不是真实目录：%s", curRel)
		}
		ents, rerr := f.ReadDir(-1)
		var chownErr error
		if realSys {
			chownErr = f.Chown(uid, gid)
		}
		f.Close()
		if !realSys {
			chownErr = sys.Lchown(fullPath, uid, gid)
		}
		if chownErr != nil {
			return chownErr
		}
		if rerr != nil {
			return rerr
		}
		for _, e := range ents {
			if err := walk(joinRootRel(curRel, e.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(clean)
}
