package dbx

// 这台电脑上按连接、库存的东西：保存的查询（<数据目录>/db/queries/<连接>/<库>/<名称>.sql）
// 和备份（<数据目录>/db/backups/<连接>/<库>/<时间>.sql，就是「导出结构和数据」的文件）。

import (
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/captain/ferry/internal/appdir"
)

// FileItem 保存的查询或备份文件。
type FileItem struct {
	Name     string `json:"name"` // 不带 .sql
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
	Preview  string `json:"preview,omitempty"` // 查询：开头的一段
}

// badName 文件名里不能有的字符（Windows 最严）
const badName = `\/:*?"<>|`

// CheckFileName 查询的名称能不能当文件名。
func CheckFileName(name string) (string, error) {
	n := strings.TrimSpace(name)
	switch {
	case n == "":
		return "", errors.New("请填名称")
	case utf8.RuneCountInString(n) > 100:
		return "", errors.New("名称太长（最多 100 个字）")
	case strings.ContainsAny(n, badName):
		return "", fmt.Errorf("名称里不能有 %s 这些字符", strings.Join(strings.Split(badName, ""), " "))
	case strings.HasSuffix(n, "."), n == "." || n == "..":
		return "", errors.New("名称不能以点结尾")
	case isWindowsReservedName(n):
		return "", fmt.Errorf("名称 %s 是系统保留名，请换一个", n)
	}
	for _, r := range n {
		if r < 32 {
			return "", errors.New("名称里不能有控制字符")
		}
	}
	return n, nil
}

func isWindowsReservedName(s string) bool {
	base, _, _ := strings.Cut(s, ".")
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	}
	return false
}

func isCaseSafeDirPart(s string) bool {
	if n, err := CheckFileName(s); err != nil || n != s || strings.HasPrefix(s, " ") {
		return false
	}
	if isWindowsReservedName(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func legacyDirPart(s string) string {
	if s == "" {
		return "_"
	}
	if n, err := CheckFileName(s); err == nil && n == s && !strings.HasPrefix(s, " ") {
		return s
	}
	return fmt.Sprintf("x%x", sha1.Sum([]byte(s)))[:17]
}

// dirPart 连接 ID、库名当目录名：纯小写安全 ASCII 直接复用，含大写/特殊字符/保留名编码追加摘要后缀，
// 避免 Windows NTFS / macOS APFS 大小写不敏感文件系统上 Sales 与 sales 碰撞混用。
func dirPart(s string) string {
	if s == "" {
		return "_"
	}
	if isCaseSafeDirPart(s) {
		return s
	}
	var prefix strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			prefix.WriteRune(r)
			if prefix.Len() >= 24 {
				break
			}
		}
	}
	sum := sha256.Sum256([]byte(s))
	h := hex.EncodeToString(sum[:6])
	if prefix.Len() == 0 || isWindowsReservedName(prefix.String()) {
		return "x~" + h
	}
	return prefix.String() + "~" + h
}

func migrateLegacySavedLevel(parent, raw string) error {
	want := dirPart(raw)
	legacy := legacyDirPart(raw)
	ents, err := os.ReadDir(parent)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	hasExactDir := func(name string) bool {
		for _, e := range ents {
			if e.IsDir() && e.Name() == name {
				return true
			}
		}
		return false
	}
	if want != legacy {
		if !hasExactDir(want) && hasExactDir(legacy) {
			if err := os.Rename(filepath.Join(parent, legacy), filepath.Join(parent, want)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("迁移历史目录 %s 失败：%w", legacy, err)
			}
		}
		return nil
	}
	// 访问纯小写库（如 sales）时，若磁盘上存在旧版遗留的不同大小写同名目录（如 Sales/），
	// 必须先把旧目录无损迁往其大小写隔离目录；迁移失败或目标已存在时直接报错阻断，防止 Windows/macOS 静默串库。
	for _, e := range ents {
		if e.IsDir() && strings.EqualFold(e.Name(), want) && e.Name() != want {
			migrated := dirPart(e.Name())
			if migrated == e.Name() || hasExactDir(migrated) {
				return fmt.Errorf("检测到历史大小写目录冲突（%s 与 %s），已阻止读写以免串库", e.Name(), migrated)
			}
			if err := os.Rename(filepath.Join(parent, e.Name()), filepath.Join(parent, migrated)); err != nil {
				return fmt.Errorf("迁移历史大小写目录 %s 失败，已阻止读写以免串库：%w", e.Name(), err)
			}
		}
	}
	return nil
}

func savedDirChecked(what, connID, db string) (string, error) {
	base := filepath.Join(appdir.Dir(), "db", what)
	if err := migrateLegacySavedLevel(base, connID); err != nil {
		return "", err
	}
	connDir := filepath.Join(base, dirPart(connID))
	if err := migrateLegacySavedLevel(connDir, db); err != nil {
		return "", err
	}
	return filepath.Join(connDir, dirPart(db)), nil
}

func savedDir(what, connID, db string) string {
	dir, err := savedDirChecked(what, connID, db)
	if err != nil {
		return filepath.Join(appdir.Dir(), "db", what, dirPart(connID), dirPart(db))
	}
	return dir
}

// QueriesDir 保存的查询放在哪里。
func QueriesDir(connID, db string) string { return savedDir("queries", connID, db) }

// BackupsDir 备份放在哪里。
func BackupsDir(connID, db string) string { return savedDir("backups", connID, db) }

func listSQL(dir string, preview bool) ([]FileItem, error) {
	out := []FileItem{}
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".sql") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		it := FileItem{Name: strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())), Path: filepath.Join(dir, e.Name()), Size: info.Size(),
			Modified: info.ModTime().Format("2006-01-02 15:04:05")}
		if preview {
			if b, err := readHead(it.Path, 300); err == nil {
				it.Preview = strings.Join(strings.Fields(b), " ")
			}
		}
		out = append(out, it)
	}
	return out, nil
}

func readHead(path string, n int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b := make([]byte, n)
	k, _ := f.Read(b)
	s := string(b[:k])
	for !utf8.ValidString(s) && len(s) > 0 { // 别截断半个字
		s = s[:len(s)-1]
	}
	return s, nil
}

// ListQueries 保存的查询，按名称排。
func ListQueries(connID, db string) ([]FileItem, error) {
	dir, err := savedDirChecked("queries", connID, db)
	if err != nil {
		return nil, err
	}
	items, err := listSQL(dir, true)
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name) })
	return items, nil
}

func queryPath(connID, db, name string) (string, error) {
	n, err := CheckFileName(name)
	if err != nil {
		return "", err
	}
	dir, err := savedDirChecked("queries", connID, db)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, n+".sql"), nil
}

// ReadQuery 读一个保存的查询。
func ReadQuery(connID, db, name string) (string, error) {
	p, err := queryPath(connID, db, name)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("没有叫 %s 的查询（可能已经删了）", name)
	}
	return string(b), err
}

// SaveQuery 保存查询。old 是原来的名称（改名时）；overwrite 为 false 时采用原子独占写入禁止覆盖同名查询。
func SaveQuery(connID, db, name, old, text string, overwrite bool) (string, error) {
	p, err := queryPath(connID, db, name)
	if err != nil {
		return "", err
	}
	name = strings.TrimSuffix(filepath.Base(p), ".sql")
	op := ""
	if old != "" && old != name {
		op, err = queryPath(connID, db, old)
		if err != nil {
			return "", err
		}
	}
	// 仅在路径完全相同，或底层文件系统确认指向同一物理文件（如 Windows/macOS 仅改大小写）时视为同一个查询；
	// 在 Linux 大小写敏感文件系统上，report.sql 与 Report.sql 为两个独立文件，禁止静默覆写。
	sameFile := old != "" && old == name
	if !sameFile && op != "" {
		if oldInfo, errOld := os.Stat(op); errOld == nil {
			if newInfo, errNew := os.Stat(p); errNew == nil && os.SameFile(oldInfo, newInfo) {
				sameFile = true
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	if !overwrite && !sameFile {
		// 使用 O_CREATE|O_EXCL 原子独占创建，消除并发写/悬空符号链接 TOCTOU 竞态。
		if err := writeFileExclusive(p, []byte(text)); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return "", fmt.Errorf("已经有叫 %s 的查询了", name)
			}
			return "", err
		}
	} else if sameFile && op != "" {
		// 仅改大小写时先写临时文件确认落盘成功，再改名替换，避免写盘失败留下半改名状态。
		tmp, err := stageTempFile(filepath.Dir(p), []byte(text))
		if err != nil {
			return "", err
		}
		if err := os.Rename(op, p); err != nil {
			_ = os.Remove(tmp)
			return "", fmt.Errorf("改名失败：%w", err)
		}
		if err := os.Rename(tmp, p); err != nil {
			_ = os.Remove(tmp)
			_ = os.Rename(p, op)
			return "", fmt.Errorf("保存查询失败：%w", err)
		}
		op = ""
	} else {
		if err := writeFileAtomic(p, []byte(text)); err != nil {
			return "", err
		}
	}
	if op != "" {
		if err := os.Remove(op); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return name, fmt.Errorf("新查询已保存为 %s，但删除旧文件 %s 失败：%w", name, filepath.Base(op), err)
		}
	}
	return name, nil
}

func writeFileExclusive(p string, b []byte) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(p)
		return err
	}
	return nil
}

func stageTempFile(dir string, b []byte) (string, error) {
	f, err := os.CreateTemp(dir, ".ferry-query-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	_ = f.Chmod(0o600)
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

// RenameQuery 改名（不改内容）。
func RenameQuery(connID, db, old, name string) (string, error) {
	text, err := ReadQuery(connID, db, old)
	if err != nil {
		return "", err
	}
	return SaveQuery(connID, db, name, old, text, false)
}

// DeleteQuery 删掉一个保存的查询。
func DeleteQuery(connID, db, name string) error {
	p, err := queryPath(connID, db, name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func writeFileAtomic(p string, b []byte) error {
	return appdir.WriteFileAtomic(p, b, 0o600)
}

// ListBackups 备份，新的在前。
func ListBackups(connID, db string) ([]FileItem, error) {
	dir, err := savedDirChecked("backups", connID, db)
	if err != nil {
		return nil, err
	}
	items, err := listSQL(dir, false)
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name > items[j].Name })
	return items, nil
}

// NewBackupPath 新备份的文件（按时间起名）。
func NewBackupPath(connID, db string, now time.Time) (string, error) {
	dir, err := savedDirChecked("backups", connID, db)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(dir, now.Format("2006-01-02_150405.000000000")+"_"+rand.Text()+".sql"), nil
}

// BackupPath 一个备份文件的路径（名称来自列表，检查过不会跑到目录外面）。
func BackupPath(connID, db, name string) (string, error) {
	n, err := CheckFileName(name)
	if err != nil {
		return "", err
	}
	dir, err := savedDirChecked("backups", connID, db)
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, n+".sql")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("没有这个备份：%s（可能已经删了）", name)
	}
	return p, nil
}

// DeleteBackup 删掉一个备份。
func DeleteBackup(connID, db, name string) error {
	p, err := BackupPath(connID, db, name)
	if err != nil {
		return err
	}
	return os.Remove(p)
}
