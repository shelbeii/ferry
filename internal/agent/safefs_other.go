//go:build !linux

package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func openNoFollowFileOrDir(p string) (*os.File, os.FileInfo, error) {
	st, err := os.Lstat(p)
	if err != nil {
		return nil, nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("拒绝打开符号链接：%s", p)
	}
	if !st.Mode().IsRegular() && !st.IsDir() {
		return nil, nil, fmt.Errorf("拒绝操作特殊文件：%s", p)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, err
	}
	return f, st, nil
}

func openRegularFileNonBlocking(p string) (*os.File, os.FileInfo, error) {
	st, err := os.Stat(p)
	if err != nil {
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("拒绝读取非普通文件：%s", p)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, err
	}
	return f, st, nil
}

func openRootRegularNonBlocking(root *os.Root, rel string) (*os.File, os.FileInfo, error) {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return nil, nil, err
	}
	st, err := root.Stat(clean)
	if err != nil {
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("拒绝读取非普通文件：%s", clean)
	}
	f, err := root.Open(clean)
	if err != nil {
		return nil, nil, err
	}
	return f, st, nil
}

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
			return nil, nil, errors.New("根目录不是目录")
		}
		return f, st, nil
	}
	clean, err := safeCleanRel(rel)
	if err != nil {
		return nil, nil, err
	}
	parts := strings.Split(clean, "/")
	cur := ""
	for i, seg := range parts {
		cur = joinRootRel(cur, seg)
		st, err := root.Lstat(cur)
		if err != nil {
			return nil, nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("拒绝打开符号链接：%s", cur)
		}
		if i < len(parts)-1 && !st.IsDir() {
			return nil, nil, fmt.Errorf("中间路径不是目录：%s", cur)
		}
	}
	st, err := root.Lstat(clean)
	if err != nil {
		return nil, nil, err
	}
	if !st.Mode().IsRegular() && !st.IsDir() {
		return nil, nil, fmt.Errorf("拒绝操作特殊文件：%s", clean)
	}
	f, err := root.Open(clean)
	if err != nil {
		return nil, nil, err
	}
	return f, st, nil
}

func safeChmodNoFollow(p string, mode os.FileMode) error {
	st, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("拒绝修改符号链接权限：%s", p)
	}
	return os.Chmod(p, mode)
}

func safeChownNoFollow(p string, uid, gid int) error {
	st, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("拒绝修改符号链接属主：%s", p)
	}
	return os.Lchown(p, uid, gid)
}

func safeRootChmodChownNoFollow(root *os.Root, rel string, mode os.FileMode, uid, gid int) error {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return err
	}
	st, err := root.Lstat(clean)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("拒绝修改符号链接权限：%s", clean)
	}
	if err := root.Chmod(clean, mode); err != nil {
		return err
	}
	if uid >= 0 {
		_ = root.Lchown(clean, uid, gid)
	}
	return nil
}

func safeRootChownChmodOwnedNoFollow(root *os.Root, rel string, allowedUIDs []int, uid, gid int, calcMode func(os.FileMode) (os.FileMode, bool)) error {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return err
	}
	st, err := root.Lstat(clean)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("拒绝修改符号链接权限：%s", clean)
	}
	if len(allowedUIDs) > 0 {
		if curUID, _, ok := fileOwner(st); ok && !slices.Contains(allowedUIDs, curUID) {
			return fmt.Errorf("属主已变更，拒绝修改 %s", clean)
		}
	}
	if err := root.Lchown(clean, uid, gid); err != nil {
		return err
	}
	if calcMode != nil {
		if wantMode, need := calcMode(st.Mode()); need {
			if err := root.Chmod(clean, wantMode); err != nil {
				return err
			}
		}
	}
	return nil
}

func safeSetFACLNoFollow(string, string, byte) (bool, error) {
	return false, nil
}

func safeChtimesNoFollow(p string, atime, mtime time.Time) error {
	st, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("拒绝修改符号链接时间戳：%s", p)
	}
	return os.Chtimes(p, atime, mtime)
}

func safeRootChtimesNoFollow(root *os.Root, rel string, atime, mtime time.Time) error {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return err
	}
	st, err := safeRootNoSymlinkChain(root, clean, false)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("拒绝修改符号链接时间戳：%s", clean)
	}
	return root.Chtimes(clean, atime, mtime)
}

var safeMoveRename = os.Rename

func safeMoveIntoRoot(srcPath string, dstRoot *os.Root, dstRel string, uid, gid int, doChown bool) error {
	clean, err := safeCleanRel(dstRel)
	if err != nil {
		return err
	}
	parentRel, _ := splitRootParent(clean)
	if parentRel != "." {
		st, err := safeRootNoSymlinkChain(dstRoot, parentRel, false)
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return fmt.Errorf("父路径不是真实目录：%s", parentRel)
		}
	}
	if _, err := dstRoot.Lstat(clean); err == nil {
		return os.ErrExist
	} else if !os.IsNotExist(err) {
		return err
	}
	dstPath := filepath.Join(dstRoot.Name(), filepath.FromSlash(clean))
	if err := safeMoveRename(srcPath, dstPath); err == nil {
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return os.ErrExist
	}
	tmpRel, _, err := safePickTempRel(dstRoot, parentRel, ".ferry-move-")
	if err != nil {
		return err
	}
	if cerr := safeCopyTreeIntoRoot(srcPath, dstRoot, tmpRel, uid, gid, doChown); cerr != nil {
		safeRootCleanupTemp(dstRoot, tmpRel)
		return cerr
	}
	if _, lerr := dstRoot.Lstat(clean); lerr == nil {
		safeRootCleanupTemp(dstRoot, tmpRel)
		return os.ErrExist
	} else if !os.IsNotExist(lerr) {
		safeRootCleanupTemp(dstRoot, tmpRel)
		return lerr
	}
	if rerr := dstRoot.Rename(tmpRel, clean); rerr != nil {
		safeRootCleanupTemp(dstRoot, tmpRel)
		return rerr
	}
	return os.RemoveAll(srcPath)
}
