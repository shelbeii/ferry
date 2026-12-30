package agent

// 已有站点的网站目录（static.siteDir）：服务器上原来就有的 nginx / OpenResty（容器里的也行）在用这个目录，
// Ferry 不改它的配置，每次部署、回滚只把那一版的文件换进这个目录。
//
// 换的办法：一个文件一个文件地放（先写到同一个目录里的临时文件再改名，访问不到写了一半的文件），网页（*.html）最后放，
// 新的都放好了再删掉这一版没有的。目录本身不换（容器挂载的、别的程序指着的目录都还是它），属主和原来的目录一样。
// 第一次换之前，把目录里原来的文件整个复制一份到 <应用目录>/site-before-ferry/：第一次部署失败时自动换回去，
// 以后也能在「版本」里「回到接管前」。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

const siteBackupDir = "site-before-ferry"

// siteDirRecord 记下接管的是哪个目录、原来的文件备份在哪。
type siteDirRecord struct {
	Dir    string `json:"dir"`
	Backup string `json:"backup,omitempty"` // 空 = 接管时目录是空的（或没有）
	Time   string `json:"time"`
}

// siteKeepNames 网站目录最上层这些不是站点的文件：不删（证书验证、面板的配置）。
var siteKeepNames = map[string]bool{".well-known": true, ".user.ini": true, ".htaccess": true}

func (a *Agent) siteDirRecordFile(app string) string {
	return filepath.Join(a.appMetaDir(app), "site-dir.json")
}

func (a *Agent) readSiteDirRecord(app string) (siteDirRecord, bool) {
	var r siteDirRecord
	raw, err := os.ReadFile(a.siteDirRecordFile(app))
	if err != nil || json.Unmarshal(raw, &r) != nil || r.Dir == "" {
		return r, false
	}
	return r, true
}

// checkSiteDirSafe 网站目录不能是 Ferry 自己的目录（或包含它）。
func (a *Agent) checkSiteDirSafe(s *proto.AppSpec) error {
	dir := s.SiteDir
	if err := proto.CheckSiteDir(dir); err != nil {
		return err
	}
	for _, own := range []string{a.req.Root, a.appRoot(s.Name), a.req.FerryDir} {
		if own == "" {
			continue
		}
		if inDir(own, dir) || dir == own || inDir(dir, own) {
			return fmt.Errorf("网站目录 %s 和 Ferry 的目录 %s 重叠", dir, own)
		}
	}
	if fi, err := os.Lstat(dir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("网站目录 %s 是符号链接：请填它指向的目录", dir)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s 不是目录", dir)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

// backupSiteDir 第一次接管时把网站目录里原来的文件复制一份。已经备份过（同一个目录）就不再备份。
func (a *Agent) backupSiteDir(s *proto.AppSpec) error {
	if r, ok := a.readSiteDirRecord(s.Name); ok && r.Dir == s.SiteDir {
		return nil
	}
	rec := siteDirRecord{Dir: s.SiteDir, Time: a.Sys.Now().Format("2006-01-02 15:04:05")}
	entries, err := os.ReadDir(s.SiteDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(entries) > 0 {
		backup := filepath.Join(a.appDir(s.Name), siteBackupDir)
		if exists(backup) {
			// 以前接管别的目录时的备份：改个名留着
			old := backup + "-" + a.Sys.Now().Format("20060102-150405")
			if err := os.Rename(backup, old); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(filepath.Dir(backup), 0o755); err != nil {
			return err
		}
		tmp := backup + ".tmp"
		os.RemoveAll(tmp)
		if err := copyTreeOwned(s.SiteDir, tmp); err != nil {
			os.RemoveAll(tmp)
			return fmt.Errorf("备份网站目录原来的文件失败：%v", err)
		}
		if err := os.Rename(tmp, backup); err != nil {
			return err
		}
		rec.Backup = backup
		a.info(proto.EvInfo, s.Name, "网站目录 %s 原来的文件备份在 %s（可以「回到接管前」）", s.SiteDir, backup)
	}
	if err := os.MkdirAll(a.appMetaDir(s.Name), 0o755); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(rec, "", "  ")
	return writeFileAtomic(a.siteDirRecordFile(s.Name), raw, 0o644)
}

// publishSiteDir 把 src（运行中的版本）换进网站目录。
func (a *Agent) publishSiteDir(s *proto.AppSpec, src string) error {
	if err := a.checkSiteDirSafe(s); err != nil {
		return err
	}
	if err := a.backupSiteDir(s); err != nil {
		return err
	}
	n, err := syncSiteFiles(src, s.SiteDir, s.Keep)
	if err != nil {
		return fmt.Errorf("把文件放进网站目录 %s 失败：%v", s.SiteDir, err)
	}
	a.info(proto.EvSwitch, s.Name, "网站目录 %s：换了 %d 个文件", s.SiteDir, n)
	return nil
}

// hasSiteBackup 接管已有站点时备份过原来的文件。
func (a *Agent) hasSiteBackup(s *proto.AppSpec) bool {
	r, ok := a.readSiteDirRecord(s.Name)
	return ok && s.SiteDir != "" && r.Dir == s.SiteDir && r.Backup != "" && realDir(r.Backup)
}

// restoreSiteDir 网站目录换回接管前的文件。
func (a *Agent) restoreSiteDir(s *proto.AppSpec) error {
	r, ok := a.readSiteDirRecord(s.Name)
	if !ok || r.Dir != s.SiteDir {
		return errors.New("没有接管前的网站文件可恢复")
	}
	if err := a.checkSiteDirSafe(s); err != nil {
		return err
	}
	if r.Backup == "" {
		// 接管时是空的：清空（用完即删临时空目录，避免泄漏 /tmp/ferry-empty-*）
		empty, err := os.MkdirTemp("", "ferry-empty-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(empty)
		_, err = syncSiteFiles(empty, s.SiteDir, s.Keep)
		return err
	}
	if _, err := syncSiteFiles(r.Backup, s.SiteDir, s.Keep); err != nil {
		return err
	}
	a.info(proto.EvRollback, s.Name, "网站目录 %s 换回了接管前的文件", s.SiteDir)
	return nil
}

// syncSiteFiles 让 dst 的内容和 src 一样（最上层 .well-known 等始终不动；用户 keep 路径目标已存在时保留、不存在时写入包内默认文件）。
// 全程在 os.OpenRoot(dst) 约束下执行，配合 O_NOFOLLOW 与 fd 级 fchmod/fchown，杜绝非 root Web 用户在同步窗口内以符号链接逃逸写删宿主机文件。
func syncSiteFiles(src, dst string, keep []proto.KeepItem) (int, error) {
	if fi, err := os.Lstat(dst); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return 0, fmt.Errorf("网站目录 %s 是符号链接，拒绝同步", dst)
		}
		if !fi.IsDir() {
			return 0, fmt.Errorf("%s 不是目录", dst)
		}
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return 0, err
		}
	} else {
		return 0, err
	}
	dstRoot, err := safeOpenRoot(dst)
	if err != nil {
		return 0, err
	}
	defer dstRoot.Close()

	uid, gid := -1, -1
	if fi, err := os.Lstat(dst); err == nil {
		if u, g, ok := fileOwner(fi); ok && os.Geteuid() == 0 {
			uid, gid = u, g
		}
	}
	isSiteReserved := func(rel string) bool {
		first := strings.SplitN(rel, "/", 2)[0]
		return siteKeepNames[first]
	}
	isUserKept := func(rel string) bool {
		return proto.KeepMatch(keep, rel)
	}
	type entry struct {
		rel  string
		mode fs.FileMode
	}
	var dirs, files, pages []entry
	want := map[string]bool{}
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if isSiteReserved(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if isUserKept(rel) {
			if _, lerr := dstRoot.Lstat(rel); lerr == nil {
				// 目标已存在：保留服务器上的文件或目录，不覆盖
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			} else if !os.IsNotExist(lerr) {
				return lerr
			}
			// 目标尚不存在（如首次部署到空目录或新增 keep 项）：正常同步发布包内默认文件/目录
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want[rel] = true
		switch {
		case d.IsDir():
			dirs = append(dirs, entry{rel, info.Mode()})
		case strings.HasSuffix(strings.ToLower(rel), ".html") || strings.HasSuffix(strings.ToLower(rel), ".htm"):
			pages = append(pages, entry{rel, info.Mode()})
		default:
			files = append(files, entry{rel, info.Mode()})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, d := range dirs {
		if err := safeRootEnsureDir(dstRoot, d.rel, 0o755, uid, gid, true); err != nil {
			return 0, err
		}
	}
	placed := 0
	put := func(e entry) error {
		from := filepath.Join(src, filepath.FromSlash(e.rel))
		if st, err := dstRoot.Lstat(e.rel); err == nil && st.IsDir() {
			if err := dstRoot.RemoveAll(e.rel); err != nil {
				return err
			}
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		if e.mode&os.ModeSymlink != 0 {
			target, err := os.Readlink(from)
			if err != nil {
				return err
			}
			if cur, err := dstRoot.Readlink(e.rel); err == nil && cur == target {
				return nil
			}
			if err := safeRootReplaceSymlink(dstRoot, target, e.rel, uid, gid); err != nil {
				return err
			}
		} else {
			if !e.mode.IsRegular() {
				return nil
			}
			if same, _ := sameSiteFileRoot(from, dstRoot, e.rel); same {
				return nil
			}
			if err := safeRootCopyRegularFile(dstRoot, from, e.rel, e.mode.Perm()|0o444, uid, gid); err != nil {
				return err
			}
		}
		placed++
		return nil
	}
	for _, list := range [][]entry{files, pages} {
		for _, e := range list {
			if err := put(e); err != nil {
				return placed, err
			}
		}
	}
	// 删掉这一版没有的（深的先删）；全程在 dstRoot 内遍历和删除，防止中间子目录被替换为符号链接越界删除。
	var stale []string
	var maybeEmptyDirs []string
	_ = fs.WalkDir(dstRoot.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil || rel == "." {
			return nil
		}
		if isSiteReserved(rel) || isUserKept(rel) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !want[rel] {
			if d.IsDir() && keepMayContain(keep, rel) {
				maybeEmptyDirs = append(maybeEmptyDirs, rel)
				return nil
			}
			stale = append(stale, rel)
			if d.IsDir() {
				return fs.SkipDir
			}
		}
		return nil
	})
	sort.Sort(sort.Reverse(sort.StringSlice(stale)))
	for _, rel := range stale {
		if err := dstRoot.RemoveAll(rel); err != nil {
			return placed, fmt.Errorf("删除 %s 失败：%v", filepath.Join(dst, filepath.FromSlash(rel)), err)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(maybeEmptyDirs)))
	for _, rel := range maybeEmptyDirs {
		_ = dstRoot.Remove(rel)
	}
	return placed, nil
}

// keepMayContain 判断目录 dirRel 下层是否可能存在匹配 keep 规则（含通配符）的保留文件。
func keepMayContain(keep []proto.KeepItem, dirRel string) bool {
	if len(keep) == 0 || dirRel == "" || dirRel == "." {
		return false
	}
	dirSegs := strings.Split(dirRel, "/")
	for _, k := range keep {
		p := strings.Trim(filepath.ToSlash(k.Path), "/")
		if p == "" {
			continue
		}
		kSegs := strings.Split(p, "/")
		if len(kSegs) <= len(dirSegs) {
			continue
		}
		if ok, _ := path.Match(strings.Join(kSegs[:len(dirSegs)], "/"), dirRel); ok {
			return true
		}
	}
	return false
}

// sameSiteFileRoot 比较 srcPath 与 dstRoot/dstRel 两个普通文件内容是否一致（不跟随符号链接、不阻塞 FIFO）。
func sameSiteFileRoot(srcPath string, dstRoot *os.Root, dstRel string) (bool, error) {
	x, err := safeOpenRegular(srcPath)
	if err != nil {
		return false, err
	}
	defer x.Close()
	fa, err := x.Stat()
	if err != nil {
		return false, err
	}
	y, fb, err := openNoFollowInRoot(dstRoot, dstRel)
	if err != nil {
		return false, err
	}
	defer y.Close()
	if !fb.Mode().IsRegular() || fa.Size() != fb.Size() {
		return false, nil
	}
	bx, by := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		nx, ex := io.ReadFull(x, bx)
		ny, ey := io.ReadFull(y, by)
		if nx != ny || !bytes.Equal(bx[:nx], by[:ny]) {
			return false, nil
		}
		if ex == io.EOF || ex == io.ErrUnexpectedEOF {
			return ey == io.EOF || ey == io.ErrUnexpectedEOF, nil
		}
		if ex != nil {
			return false, ex
		}
	}
}

// copyTreeOwned 整个目录复制（权限、属主、修改时间、符号链接照原样），不跟随符号链接执行 chmod；
// 遍历期间保持新建目录为 mode.Perm()|0o700，待遍历结束后按最深优先（后序）统一恢复目录 mtime、属主与最终权限。
func copyTreeOwned(src, dst string) error {
	type copiedDir struct {
		path     string
		perm     os.FileMode
		uid, gid int
		hasOwner bool
		mtime    time.Time
	}
	var dirs []copiedDir
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if err := os.MkdirAll(to, info.Mode().Perm()|0o700); err != nil {
				return err
			}
			u, g, ok := fileOwner(info)
			dirs = append(dirs, copiedDir{
				path:     to,
				perm:     info.Mode().Perm(),
				uid:      u,
				gid:      g,
				hasOwner: ok && os.Geteuid() == 0,
				mtime:    info.ModTime(),
			})
			return nil
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if err := os.Symlink(target, to); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			in, err := safeOpenRegular(p)
			if err != nil {
				return err
			}
			out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
			if err != nil {
				in.Close()
				return err
			}
			_, copyErr := io.Copy(out, in)
			in.Close()
			if copyErr == nil {
				copyErr = out.Chmod(info.Mode().Perm())
			}
			if copyErr == nil {
				if u, g, ok := fileOwner(info); ok && os.Geteuid() == 0 {
					_ = out.Chown(u, g)
				}
			}
			if cerr := out.Close(); copyErr == nil {
				copyErr = cerr
			}
			if copyErr != nil {
				return copyErr
			}
			_ = safeChtimesNoFollow(to, info.ModTime(), info.ModTime())
			return nil
		default:
			return nil
		}
		if u, g, ok := fileOwner(info); ok && os.Geteuid() == 0 {
			_ = os.Lchown(to, u, g)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		_ = safeChtimesNoFollow(d.path, d.mtime, d.mtime)
		if d.hasOwner {
			_ = safeChownNoFollow(d.path, d.uid, d.gid)
		}
		_ = safeChmodNoFollow(d.path, d.perm)
	}
	return nil
}
