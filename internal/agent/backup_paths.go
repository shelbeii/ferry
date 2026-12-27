package agent

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func syncBackupDir(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	} // 服务器端实际运行于 Linux
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func restoreJournalPath(root string) string {
	return filepath.Join(backupMeta(root), "restore-paths.json")
}

type restoreEntry struct {
	Path    string `json:"path"`
	Work    string `json:"work"`
	Existed bool   `json:"existed"`
}

func (e restoreEntry) old() string   { return filepath.Join(e.Work, "old") }
func (e restoreEntry) stage() string { return filepath.Join(e.Work, "new") }

// Switching 是已开始切换的项数，包括可能只完成第一次改名的最后一项。
// 每项在自己的文件系统上改名，直到 Committed 持久化才允许删除旧副本。
type restoreJournal struct {
	Entries   []restoreEntry `json:"entries"`
	Switching int            `json:"switching"`
	Committed bool           `json:"committed"`
}

func pathPresent(path string) (bool, error) {
	_, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

func insideRestorePath(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

func validateRestorePaths(root string, paths []string) error {
	if len(paths) == 0 {
		return errors.New("目录备份没有恢复路径")
	}
	for i, p := range paths {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == filepath.Dir(p) || insideRestorePath(backupMeta(root), p) || insideRestorePath(backupDir(root), p) || insideRestorePath(p, backupMeta(root)) || insideRestorePath(p, backupDir(root)) {
			return fmt.Errorf("不允许恢复到 %s，请核对路径与备份目录", p)
		}
		for _, q := range paths[:i] {
			if insideRestorePath(p, q) || insideRestorePath(q, p) {
				return fmt.Errorf("恢复目录重叠：%s 与 %s", p, q)
			}
		}
	}
	return nil
}

// 只允许清单内的相对条目。符号链接最后创建，解包过程不会沿归档中的链接写出暂存目录。
func restoreMember(paths []string, name string) (int, string, error) {
	name = filepath.FromSlash(strings.TrimSuffix(name, "/"))
	if !filepath.IsAbs(name) {
		name = string(filepath.Separator) + name
	}
	if filepath.Clean(name) == name {
		for i, p := range paths {
			if insideRestorePath(name, p) {
				rel, err := filepath.Rel(p, name)
				return i, rel, err
			}
		}
	}
	return 0, "", fmt.Errorf("归档路径与恢复清单不一致：%s", name)
}

// 与源校验共用一次 tar 遍历，按目标分区累计解包空间。实际写满时同样会在切换前退出。
func checkRestorePaths(root string, paths []string, tr *tar.Reader) error {
	if err := validateRestorePaths(root, paths); err != nil {
		return err
	}
	needs := make([]uint64, len(paths))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		i, _, err := restoreMember(paths, h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeLink:
			if _, _, err := restoreMember(paths, h.Linkname); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink:
		default:
			return fmt.Errorf("不支持的归档条目 %s", h.Name)
		}
		needs[i] += uint64(h.Size) + 4096
	}
	byMount := map[string]uint64{}
	for i, p := range paths {
		if needs[i] == 0 {
			return fmt.Errorf("归档中缺少 %s", p)
		}
		parent := filepath.Dir(p)
		for {
			st, err := os.Stat(parent)
			if err == nil {
				if !st.IsDir() {
					return fmt.Errorf("恢复路径的上级不是目录：%s", parent)
				}
				break
			}
			if !os.IsNotExist(err) || parent == filepath.Dir(parent) {
				return err
			}
			parent = filepath.Dir(parent)
		}
		if runtime.GOOS == "windows" {
			continue
		}
		mount, _, free, err := diskUsage(parent)
		if err != nil {
			return err
		}
		byMount[mount] += needs[i]
		if byMount[mount] > free {
			return fmt.Errorf("恢复分区 %s 空间不足，至少需要 %d 字节，仅剩 %d 字节", mount, byMount[mount], free)
		}
	}
	return nil
}

func stageRestorePaths(tr *tar.Reader, sys System, paths []string, entries []restoreEntry) error {
	type member struct {
		dest string
		h    tar.Header
	}
	var dirs, links []member
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		i, rel, err := restoreMember(paths, h.Name)
		if err != nil {
			return err
		}
		dest := filepath.Join(entries[i].stage(), rel)
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dest, 0700); err != nil {
				return err
			}
			dirs = append(dirs, member{dest, *h})
		case tar.TypeLink:
			// 只链接已经写入暂存区的普通文件。此时符号链接尚未创建。
			j, source, err := restoreMember(paths, h.Linkname)
			if err != nil {
				return err
			}
			src := filepath.Join(entries[j].stage(), source)
			st, err := os.Lstat(src)
			if err != nil {
				return err
			}
			if !st.Mode().IsRegular() {
				return fmt.Errorf("硬链接目标不是普通文件：%s", h.Linkname)
			}
			if err := os.Link(src, dest); err != nil {
				return err
			}
		case tar.TypeReg:
			f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if err == nil {
				err = sys.Lchown(dest, h.Uid, h.Gid)
			}
			if err == nil {
				err = f.Chmod(os.FileMode(h.Mode).Perm())
			}
			if err == nil {
				err = os.Chtimes(dest, h.ModTime, h.ModTime)
			}
			if err == nil {
				err = f.Sync()
			}
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return err
			}
		case tar.TypeSymlink:
			links = append(links, member{dest, *h})
		default:
			return fmt.Errorf("不支持的归档条目 %s", h.Name)
		}
	}
	for _, m := range links {
		if err := os.Symlink(m.h.Linkname, m.dest); err != nil {
			return err
		}
		if err := sys.Lchown(m.dest, m.h.Uid, m.h.Gid); err != nil {
			return err
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		m := dirs[i]
		if err := sys.Lchown(m.dest, m.h.Uid, m.h.Gid); err != nil {
			return err
		}
		mode := m.h.FileInfo().Mode() & (os.ModePerm | os.ModeSetgid | os.ModeSticky)
		if err := os.Chtimes(m.dest, m.h.ModTime, m.h.ModTime); err != nil {
			return err
		}
		if err := os.Chmod(m.dest, mode); err != nil {
			return err
		}
		if err := syncBackupDir(m.dest); err != nil {
			return err
		}
	}
	for _, e := range entries {
		if _, err := os.Lstat(e.stage()); err != nil {
			return err
		}
		if err := syncBackupDir(e.Work); err != nil {
			return err
		}
		if err := syncBackupDir(filepath.Dir(e.Path)); err != nil {
			return err
		}
	}
	return nil
}

func restorePathsTar(root string, r io.Reader, sys System, paths []string, rename func(string, string) error) (err error) {
	if err = validateRestorePaths(root, paths); err != nil {
		return err
	}
	tr := tar.NewReader(r)
	h, err := tr.Next()
	if err != nil || h.Name != ".ferry-paths" {
		return errors.New("不是 Ferry 的目录备份")
	}
	journal := restoreJournal{}
	path := restoreJournalPath(root)
	if exists(path) {
		return errors.New("上次目录恢复尚未完成")
	}
	recorded := false
	defer func() {
		if !recorded {
			for _, e := range journal.Entries {
				os.RemoveAll(e.Work)
			}
			return
		}
		if cleanupErr := recoverPathRestore(root); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("目录恢复收尾未完成，已保留恢复记录：%w", cleanupErr))
		}
	}()
	for _, p := range paths {
		parent := filepath.Dir(p)
		if err := os.MkdirAll(parent, 0755); err != nil {
			return err
		}
		existed, err := pathPresent(p)
		if err != nil {
			return err
		}
		work, err := os.MkdirTemp(parent, ".ferry-restore-")
		if err != nil {
			return err
		}
		journal.Entries = append(journal.Entries, restoreEntry{Path: p, Work: work, Existed: existed})
	}
	if err := saveJSON0600(path, journal); err != nil {
		return err
	}
	recorded = true
	if err := stageRestorePaths(tr, sys, paths, journal.Entries); err != nil {
		return err
	}
	for i, e := range journal.Entries {
		journal.Switching = i + 1
		if err := saveJSON0600(path, journal); err != nil {
			return err
		}
		if e.Existed {
			if err := rename(e.Path, e.old()); err != nil {
				return err
			}
			if err := syncRestoreRename(e); err != nil {
				return err
			}
		} else if found, err := pathPresent(e.Path); err != nil || found {
			return fmt.Errorf("恢复目标已变化：%s", e.Path)
		}
		if err := rename(e.stage(), e.Path); err != nil {
			return err
		}
		if err := syncRestoreRename(e); err != nil {
			return err
		}
	}
	journal.Committed = true
	return saveJSON0600(path, journal)
}

func syncRestoreRename(e restoreEntry) error {
	return errors.Join(syncBackupDir(e.Work), syncBackupDir(filepath.Dir(e.Path)))
}

func undoRestoreEntry(e restoreEntry) error {
	old, err := pathPresent(e.old())
	if err != nil {
		return err
	}
	live, err := pathPresent(e.Path)
	if err != nil {
		return err
	}
	staged, err := pathPresent(e.stage())
	if err != nil {
		return err
	}
	if e.Existed && !old {
		if !live || !staged {
			return fmt.Errorf("无法确认原目录与暂存目录状态：%s", e.Path)
		}
		return nil // 未挪走，或逆序还原已经完成
	}
	if live {
		if staged {
			return fmt.Errorf("目标已被重新创建，请人工核对 %s", e.Path)
		}
		if err := os.Rename(e.Path, e.stage()); err != nil {
			return err
		}
	}
	if old {
		if err := os.Rename(e.old(), e.Path); err != nil {
			return err
		}
	}
	return syncRestoreRename(e)
}

// 持锁调用。中断后按磁盘上 old/new 的存在情况识别两次改名之间的状态，可重复执行。
func recoverPathRestore(root string) error {
	path := restoreJournalPath(root)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var journal restoreJournal
	if err := json.Unmarshal(data, &journal); err != nil || journal.Switching < 0 || journal.Switching > len(journal.Entries) || (journal.Committed && journal.Switching != len(journal.Entries)) {
		return fmt.Errorf("目录恢复记录损坏：%s", path)
	}
	var paths []string
	for _, e := range journal.Entries {
		if filepath.Dir(e.Work) != filepath.Dir(e.Path) || !strings.HasPrefix(filepath.Base(e.Work), ".ferry-restore-") || e.Path == e.Work {
			return errors.New("目录恢复记录中的暂存目录无效")
		}
		paths = append(paths, e.Path)
	}
	if err := validateRestorePaths(root, paths); err != nil {
		return err
	}
	if !journal.Committed && journal.Switching > 0 {
		var issues error
		for i := journal.Switching - 1; i >= 0; i-- {
			issues = errors.Join(issues, undoRestoreEntry(journal.Entries[i]))
		}
		if issues != nil {
			return issues
		}
		journal.Switching = 0
		if err := saveJSON0600(path, journal); err != nil {
			return err
		}
	}
	for _, e := range journal.Entries {
		if err := os.RemoveAll(e.Work); err != nil {
			return err
		}
		if err := syncBackupDir(filepath.Dir(e.Path)); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncBackupDir(filepath.Dir(path))
}
