//go:build linux

package agent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// openNoFollowFileOrDir 以 O_RDONLY|O_NOFOLLOW|O_NONBLOCK 打开普通文件或目录，
// 拒绝符号链接、FIFO、设备与套接字，避免权限修改时跟随符号链接或阻塞。
func openNoFollowFileOrDir(p string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !st.Mode().IsRegular() && !st.IsDir() {
		f.Close()
		return nil, nil, fmt.Errorf("拒绝操作特殊文件：%s", p)
	}
	return f, st, nil
}

// openRegularFileNonBlocking 以 O_RDONLY|O_NONBLOCK|O_CLOEXEC 打开普通文件并校验 IsRegular，
// 允许系统路径合法符号链接（如 /usr/bin/java），但绝不因 FIFO 阻塞或读取设备文件。
func openRegularFileNonBlocking(p string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("拒绝读取非普通文件：%s", p)
	}
	return f, st, nil
}

// openRootRegularNonBlocking 在 os.Root 约束下以 O_RDONLY|O_NONBLOCK 打开普通文件并校验 IsRegular，
// 允许 root 内部相对/绝对符号链接（并由 os.Root 阻止逃逸），同时阻断 FIFO 阻塞与设备文件读取。
func openRootRegularNonBlocking(root *os.Root, rel string) (*os.File, os.FileInfo, error) {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return nil, nil, err
	}
	f, err := root.OpenFile(clean, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("拒绝读取非普通文件：%s", clean)
	}
	return f, st, nil
}

// openNoFollowInRoot 在 os.Root 约束下逐级以 O_NOFOLLOW 打开 rel，拒绝路径中任意符号链接（含 root 内部软链）。
func openNoFollowInRoot(root *os.Root, rel string) (*os.File, os.FileInfo, error) {
	if rel == "." || rel == "" {
		f, err := root.Open(".")
		if err != nil {
			return nil, nil, err
		}
		st, err := f.Stat()
		if err != nil || !st.IsDir() {
			f.Close()
			if err != nil {
				return nil, nil, err
			}
			return nil, nil, fmt.Errorf("根目录不是目录")
		}
		return f, st, nil
	}
	clean, err := safeCleanRel(rel)
	if err != nil {
		return nil, nil, err
	}
	rootDir, err := root.Open(".")
	if err != nil {
		return nil, nil, err
	}
	defer rootDir.Close()

	parts := strings.Split(clean, "/")
	curFd := int(rootDir.Fd())
	ownedFd := -1
	closeOwned := func() {
		if ownedFd >= 0 {
			_ = unix.Close(ownedFd)
			ownedFd = -1
		}
	}
	defer closeOwned()

	for _, seg := range parts[:len(parts)-1] {
		nextFd, err := unix.Openat(curFd, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, nil, &os.PathError{Op: "openat", Path: clean, Err: err}
		}
		closeOwned()
		ownedFd = nextFd
		curFd = nextFd
	}
	last := parts[len(parts)-1]
	fd, err := unix.Openat(curFd, last, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "openat", Path: clean, Err: err}
	}
	f := os.NewFile(uintptr(fd), filepath.Join(root.Name(), filepath.FromSlash(clean)))
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !st.Mode().IsRegular() && !st.IsDir() {
		f.Close()
		return nil, nil, fmt.Errorf("拒绝操作特殊文件：%s", clean)
	}
	return f, st, nil
}

// safeChmodNoFollow 以 O_NOFOLLOW 打开文件描述符后执行 fchmod，绝不跟随符号链接。
func safeChmodNoFollow(p string, mode os.FileMode) error {
	f, _, err := openNoFollowFileOrDir(p)
	if err != nil {
		return err
	}
	err = f.Chmod(mode)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// safeChownNoFollow 以 O_NOFOLLOW 打开文件描述符后执行 fchown，绝不跟随符号链接。
func safeChownNoFollow(p string, uid, gid int) error {
	f, _, err := openNoFollowFileOrDir(p)
	if err != nil {
		return err
	}
	err = f.Chown(uid, gid)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// safeRootChmodChownNoFollow 在 os.Root 约束下无跟随打开 fd 并执行 fchmod 与可选 fchown。
func safeRootChmodChownNoFollow(root *os.Root, rel string, mode os.FileMode, uid, gid int) error {
	f, _, err := openNoFollowInRoot(root, rel)
	if err != nil {
		return err
	}
	err = f.Chmod(mode)
	if err == nil && uid >= 0 {
		err = f.Chown(uid, gid)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// safeRootChownChmodOwnedNoFollow 在 os.Root 约束下无跟随打开 fd，复核属主在 allowedUIDs 内后执行 fchown 与按需 fchmod。
func safeRootChownChmodOwnedNoFollow(root *os.Root, rel string, allowedUIDs []int, uid, gid int, calcMode func(os.FileMode) (os.FileMode, bool)) error {
	f, st, err := openNoFollowInRoot(root, rel)
	if err != nil {
		return err
	}
	defer f.Close()
	if len(allowedUIDs) > 0 {
		curUID, _, ok := fileOwner(st)
		if !ok || !slices.Contains(allowedUIDs, curUID) {
			return fmt.Errorf("属主已变更，拒绝修改 %s", rel)
		}
	}
	if err := f.Chown(uid, gid); err != nil {
		return err
	}
	if calcMode != nil {
		if wantMode, need := calcMode(st.Mode()); need {
			if err := f.Chmod(wantMode); err != nil {
				return err
			}
		}
	}
	return nil
}

// safeSetFACLNoFollow 先以 O_NOFOLLOW|O_NONBLOCK 打开目标 fd，再通过 /proc/self/fd/3 执行 getfacl/setfacl，
// 彻底杜绝 setfacl 跟随符号链接修改任意敏感文件（如 /etc/shadow）的权限。
func safeSetFACLNoFollow(user, p string, flag byte) (bool, error) {
	if _, err := exec.LookPath("setfacl"); err != nil {
		return false, nil
	}
	f, _, err := openNoFollowFileOrDir(p)
	if err != nil {
		return true, fmt.Errorf("拒绝修改符号链接或特殊文件的 ACL：%w", err)
	}
	defer f.Close()

	const fdPath = "/proc/self/fd/3"
	perms := string(flag)
	getCmd := exec.Command("getfacl", "-p", "--omit-header", fdPath)
	getCmd.ExtraFiles = []*os.File{f}
	if cur, gerr := getCmd.Output(); gerr == nil {
		for _, l := range strings.Split(string(cur), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), "user:"+user+":"); ok {
				v, _, _ = strings.Cut(v, "\t")
				for _, c := range strings.TrimSpace(v) {
					if c != '-' && !strings.ContainsRune(perms, c) {
						perms += string(c)
					}
				}
			}
		}
	}
	setCmd := exec.Command("setfacl", "-m", fmt.Sprintf("u:%s:%s", user, perms), fdPath)
	setCmd.ExtraFiles = []*os.File{f}
	out, err := setCmd.CombinedOutput()
	if err != nil {
		if strings.Contains(strings.ToLower(string(out)), "not supported") {
			return false, nil
		}
		return true, fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	return true, nil
}

// safeChtimesNoFollow 以 AT_SYMLINK_NOFOLLOW 设置时间戳，绝不跟随符号链接。
func safeChtimesNoFollow(p string, atime, mtime time.Time) error {
	ts := []unix.Timespec{
		unix.NsecToTimespec(atime.UnixNano()),
		unix.NsecToTimespec(mtime.UnixNano()),
	}
	return unix.UtimesNanoAt(unix.AT_FDCWD, p, ts, unix.AT_SYMLINK_NOFOLLOW)
}

// safeRootChtimesNoFollow 在 os.Root 约束下逐级 O_NOFOLLOW 打开父目录后以 AT_SYMLINK_NOFOLLOW 设置时间戳。
func safeRootChtimesNoFollow(root *os.Root, rel string, atime, mtime time.Time) error {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return err
	}
	parentRel, base := splitRootParent(clean)
	parentDir, st, err := openNoFollowInRoot(root, parentRel)
	if err != nil {
		return err
	}
	defer parentDir.Close()
	if !st.IsDir() {
		return fmt.Errorf("父路径不是真实目录：%s", parentRel)
	}
	ts := []unix.Timespec{
		unix.NsecToTimespec(atime.UnixNano()),
		unix.NsecToTimespec(mtime.UnixNano()),
	}
	return unix.UtimesNanoAt(int(parentDir.Fd()), base, ts, unix.AT_SYMLINK_NOFOLLOW)
}

var safeMoveRenameat2 = unix.Renameat2

func safePlaceNoReplace(parentFd int, tmpBase, base string) error {
	err := safeMoveRenameat2(parentFd, tmpBase, parentFd, base, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.EEXIST) {
		return os.ErrExist
	}
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
		var existing unix.Stat_t
		if serr := unix.Fstatat(parentFd, base, &existing, unix.AT_SYMLINK_NOFOLLOW); serr == nil {
			return os.ErrExist
		} else if !errors.Is(serr, unix.ENOENT) {
			return serr
		}
		var tmpSt unix.Stat_t
		if terr := unix.Fstatat(parentFd, tmpBase, &tmpSt, unix.AT_SYMLINK_NOFOLLOW); terr == nil && (tmpSt.Mode&unix.S_IFMT) != unix.S_IFDIR {
			lerr := unix.Linkat(parentFd, tmpBase, parentFd, base, 0)
			if lerr == nil {
				_ = unix.Unlinkat(parentFd, tmpBase, 0)
				return nil
			}
			if errors.Is(lerr, unix.EEXIST) {
				return os.ErrExist
			}
		}
		return unix.Renameat(parentFd, tmpBase, parentFd, base)
	}
	return err
}

// safeMoveIntoRoot 将 root 所有隔离暂存目录里的 srcPath 原子落位到 dstRoot/dstRel，
// 通过目录 fd + renameat2(RENAME_NOREPLACE) 杜绝中间符号链接逃逸与目标覆盖竞态；
// 跨分区或文件系统不支持 RENAME_NOREPLACE 时先复制到同父目录随机临时名，再原子无覆盖落位，
// 任意错误只清理临时名，绝不删除已存在的目标数据。
func safeMoveIntoRoot(srcPath string, dstRoot *os.Root, dstRel string, uid, gid int, doChown bool) error {
	clean, err := safeCleanRel(dstRel)
	if err != nil {
		return err
	}
	parentRel, base := splitRootParent(clean)
	parentDir, st, err := openNoFollowInRoot(dstRoot, parentRel)
	if err != nil {
		return err
	}
	defer parentDir.Close()
	if !st.IsDir() {
		return fmt.Errorf("父路径不是真实目录：%s", parentRel)
	}
	err = safeMoveRenameat2(unix.AT_FDCWD, srcPath, int(parentDir.Fd()), base, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.EEXIST) {
		return os.ErrExist
	}
	if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
		// 先检查目标是否已存在，避免无谓的跨分区复制；最终仍通过 RENAME_NOREPLACE 原子落位防竞态。
		var existing unix.Stat_t
		if serr := unix.Fstatat(int(parentDir.Fd()), base, &existing, unix.AT_SYMLINK_NOFOLLOW); serr == nil {
			return os.ErrExist
		} else if !errors.Is(serr, unix.ENOENT) {
			return &os.PathError{Op: "fstatat", Path: clean, Err: serr}
		}
		tmpRel, tmpBase, perr := safePickTempRel(dstRoot, parentRel, ".ferry-move-")
		if perr != nil {
			return perr
		}
		if cerr := safeCopyTreeIntoRoot(srcPath, dstRoot, tmpRel, uid, gid, doChown); cerr != nil {
			safeRootCleanupTemp(dstRoot, tmpRel)
			return cerr
		}
		if rerr := safePlaceNoReplace(int(parentDir.Fd()), tmpBase, base); rerr != nil {
			safeRootCleanupTemp(dstRoot, tmpRel)
			return rerr
		}
		return os.RemoveAll(srcPath)
	}
	return err
}
