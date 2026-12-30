package remote

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
)

// FileClient provides the same file operations over login or elevated SFTP.
type FileClient struct {
	sftpClient    func() (*sftp.Client, error)
	sftpClientCtx func(context.Context) (*sftp.Client, error)
	run           func(context.Context, string, []byte, func(string)) (RunResult, error)
	alive         func() bool
	interrupt     func(*sftp.Client)
}

func (c *FileClient) sftp(ctx context.Context) (*sftp.Client, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ErrCanceled
	}
	if c.sftpClientCtx != nil {
		return c.sftpClientCtx(ctx)
	}
	return c.sftpClient()
}

// Alive 底层 SFTP 会话是否仍存活（未设置探测器时默认返回 true）。
func (c *FileClient) Alive() bool {
	return c != nil && (c.alive == nil || c.alive())
}

// FileEntry 远程目录里的一项。
type FileEntry struct {
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	Mode       string    `json:"mode"` // 如 drwxr-xr-x
	Dir        bool      `json:"dir"`  // 目录（含指向目录的链接）
	Link       bool      `json:"link,omitempty"`
	LinkTarget string    `json:"linkTarget,omitempty"`
	BrokenLink bool      `json:"brokenLink,omitempty"`
	MTime      time.Time `json:"mtime"`
	UID        *uint32   `json:"uid,omitempty"`
	GID        *uint32   `json:"gid,omitempty"`
	Owner      string    `json:"owner,omitempty"`
	Group      string    `json:"group,omitempty"`
}

// WithCommands 返回共享同一底层 SFTP 会话、但绑定到新命令执行通道的 FileClient 副本。
// 常驻提权 SFTP 复用时使用，避免多个请求互相覆写或串用各自的 session/context。
func (c *FileClient) WithCommands(run FileCommand) *FileClient {
	return &FileClient{interrupt: c.interrupt, sftpClient: c.sftpClient, sftpClientCtx: c.sftpClientCtx, run: run, alive: c.alive}
}

// linkTargetsBatchMin 目录下符号链接达到此数量时启用单条 find -L 批量探测；
// 少量链接直接并发 SFTP Stat（1 RTT），避免额外开 SSH exec channel 和派生 find 进程。
var linkTargetsBatchMin = 6

// Home 登录用户的主目录（SFTP 会话的起始目录）。
func (c *FileClient) Home() (string, error) {
	return c.HomeContext(context.Background())
}

// HomeContext 同 Home，支持 ctx 取消。
func (c *FileClient) HomeContext(ctx context.Context) (string, error) {
	s, err := c.sftp(ctx)
	if err != nil {
		return "", err
	}
	stopScan := c.watchScan(ctx, s)
	defer stopScan()
	wd, err := s.Getwd()
	if ctx.Err() != nil {
		return "", ErrCanceled
	}
	return wd, err
}

// ResolveTarget 解析远程路径（跟随符号链接）并返回最终规范路径。
func (c *FileClient) ResolveTarget(p string) (string, error) {
	s, err := c.sftpClient()
	if err != nil {
		return "", err
	}
	return resolveFileTarget(s, p)
}

// FileLocation 目录直接打开；文件（含符号链接）在它所在的目录中定位。
func (c *FileClient) FileLocation(p string) (dir, focus string, err error) {
	s, err := c.sftpClient()
	if err != nil {
		return "", "", err
	}
	p = path.Clean(p)
	st, err := s.Stat(p)
	if err != nil {
		return "", "", fileErr("查看位置", p, err)
	}
	if st.IsDir() {
		return p, "", nil
	}
	return path.Dir(p), path.Base(p), nil
}

// ListDir 列出远程目录：目录在前，各自按名称排序。返回规范化后的绝对路径。
func (c *FileClient) ListDir(dir string) (string, []FileEntry, error) {
	return c.ListDirContext(context.Background(), dir)
}

// ListDirContext 支持取消信号的目录列表。
func (c *FileClient) ListDirContext(ctx context.Context, dir string) (string, []FileEntry, error) {
	return c.ListDirOrdered(ctx, dir, true)
}

// ListDirOrdered allows the desktop to apply its own locale-aware order once.
func (c *FileClient) ListDirOrdered(ctx context.Context, dir string, sorted bool) (string, []FileEntry, error) {
	if ctx.Err() != nil {
		return "", nil, ErrCanceled
	}
	s, err := c.sftp(ctx)
	if err != nil {
		return "", nil, err
	}
	stopScan := c.watchScan(ctx, s)
	defer stopScan()
	if real, err := s.RealPath(dir); err == nil {
		dir = real
	}
	infos, err := s.ReadDirContext(ctx, dir)
	if ctx.Err() != nil {
		return dir, nil, ErrCanceled
	}
	if err != nil {
		return dir, nil, fileErr("打开目录", dir, err)
	}
	out := make([]FileEntry, 0, len(infos))
	var links []int
	for _, fi := range infos {
		e := FileEntry{Name: fi.Name(), Size: fi.Size(), Mode: fi.Mode().String(), Dir: fi.IsDir(), MTime: fi.ModTime()}
		if owner, ok := fi.Sys().(*sftp.FileStat); ok {
			e.UID, e.GID = &owner.UID, &owner.GID
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			e.Link = true
			links = append(links, len(out))
		}
		out = append(out, e)
	}
	// 链接指向的是目录还是文件：数量较多（>= linkTargetsBatchMin，如 /usr/lib64）时一条 find -L 问清，
	// 少量链接直接走并发 SFTP Stat/ReadLink，省去开 SSH exec 通道与派生子进程。
	rest := links
	if len(links) >= linkTargetsBatchMin {
		rest = c.linkTargetsContext(ctx, dir, out, links)
	}
	eachLimit(len(rest), 32, func(i int) {
		if ctx.Err() != nil {
			return
		}
		e := &out[rest[i]]
		p := path.Join(dir, e.Name)
		if e.LinkTarget == "" {
			if target, err := s.ReadLink(p); err == nil {
				e.LinkTarget = target
			}
		}
		if st, err := s.Stat(p); err == nil {
			e.Dir, e.Size, e.BrokenLink = st.IsDir(), st.Size(), false
		} else if isBrokenSymlinkStatErr(err) {
			e.BrokenLink = true
		}
	})
	if ctx.Err() != nil {
		return dir, nil, ErrCanceled
	}
	if !sorted {
		return dir, out, nil
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return dir, out, nil
}

// Mkdir 建远程目录。
func (c *FileClient) Mkdir(p string) error {
	s, err := c.sftpClient()
	if err != nil {
		return err
	}
	return fileErr("新建文件夹", p, s.Mkdir(p))
}

// CreateFile 创建新的空普通文件；目标已存在时拒绝覆盖。
func (c *FileClient) CreateFile(p string) error {
	s, err := c.sftpClient()
	if err != nil {
		return err
	}
	if _, err := s.Lstat(p); err == nil {
		return fmt.Errorf("%s 已经存在", p)
	}
	f, err := s.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return fileErr("新建文件", p, err)
	}
	return fileErr("新建文件", p, f.Close())
}

// Chmod 修改远程文件或目录权限。
func (c *FileClient) Chmod(p string, mode os.FileMode) error {
	return c.ChmodContext(context.Background(), p, mode)
}

// ChmodContext 同 Chmod，支持 ctx 取消。
func (c *FileClient) ChmodContext(ctx context.Context, p string, mode os.FileMode) error {
	s, err := c.sftp(ctx)
	if err != nil {
		return err
	}
	stopScan := c.watchScan(ctx, s)
	defer stopScan()
	if err := s.Chmod(p, mode); err != nil {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		return fileErr("修改权限", p, err)
	}
	return nil
}

// hasDotDotSegment 检查原始远程路径是否包含 ".." 路径段（禁止借助前驱软链上跳绕过路径校验）。
func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// isBrokenSymlinkStatErr 判断对符号链接执行 SFTP Stat 失败是否由断链或循环软链（ELOOP）导致。
func isBrokenSymlinkStatErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "too many levels of symbolic links") ||
		strings.Contains(msg, "too many links") ||
		strings.Contains(msg, "cannot be resolved by the system") {
		return true
	}
	var se *sftp.StatusError
	return errors.As(err, &se) && se.FxCode() == sftp.ErrSSHFxFailure
}

// isRestrictiveRemoteMode 判断远端文件或目录是否限制了其他用户访问（如 0600、0640、0400、0700、0000）。
func isRestrictiveRemoteMode(fi os.FileInfo) bool {
	if fi == nil {
		return false
	}
	return fi.Mode().Perm()&0o007 == 0
}

// MkdirOwned publishes a new owned directory only under trusted parents.
// Ownership is set on a temporary directory before the requested name becomes visible.
func (c *FileClient) MkdirOwned(p string, uid, gid int) error {
	if hasDotDotSegment(p) {
		return errors.New("指定属主的新文件夹路径不能包含上级目录引用（..）")
	}
	p = path.Clean(p)
	if !path.IsAbs(p) || p == "/" {
		return errors.New("指定属主时需要新文件夹的绝对路径")
	}
	s, err := c.sftpClient()
	if err != nil {
		return err
	}
	parent, err := s.RealPath(path.Dir(p))
	if err != nil {
		return fileErr("查看上级目录", p, err)
	}
	for current := parent; ; current = path.Dir(current) {
		st, err := s.Lstat(current)
		if err != nil {
			return fileErr("查看上级目录", current, err)
		}
		owner, ok := st.Sys().(*sftp.FileStat)
		if !ok || owner.UID != 0 || !st.IsDir() || st.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("上级目录 %s 必须归 root 且组和其他用户不可写，才能安全地指定新目录属主", current)
		}
		if current == "/" {
			break
		}
	}
	tmp := path.Join(parent, ".ferry-directory-"+rand.Text())
	if err := s.Mkdir(tmp); err != nil {
		return fileErr("新建文件夹", p, err)
	}
	defer s.RemoveDirectory(tmp)
	if err := s.Chmod(tmp, 0o750); err != nil {
		return fileErr("设置新目录权限", p, err)
	}
	if err := s.Chown(tmp, uid, gid); err != nil {
		return fileErr("设置新目录属主", p, err)
	}
	return fileErr("新建文件夹", p, s.Rename(tmp, path.Join(parent, path.Base(p))))
}

// Rename 改名或移动（目标已存在时报错）。
func (c *FileClient) Rename(from, to string) error {
	return c.RenameContext(context.Background(), from, to)
}

// RenameContext 同 Rename，支持 ctx 取消。
func (c *FileClient) RenameContext(ctx context.Context, from, to string) error {
	s, err := c.sftp(ctx)
	if err != nil {
		return err
	}
	stopScan := c.watchScan(ctx, s)
	defer stopScan()
	if _, err := s.Lstat(to); err == nil {
		return fmt.Errorf("%s 已经存在", to)
	}
	if ctx.Err() != nil {
		return ErrCanceled
	}
	if err := s.Rename(from, to); err != nil {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		return fileErr("改名", from, err)
	}
	return nil
}

// RemoveAll 删除远程文件或整个目录。
func (c *FileClient) RemoveAll(p string) error {
	return c.RemoveAllContext(context.Background(), p)
}

// RemoveAllContext 删除远程文件、符号链接或目录（不跟随目录符号链接），支持 ctx 取消与并发删文件。
func (c *FileClient) RemoveAllContext(ctx context.Context, p string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ErrCanceled
	}
	clean := path.Clean(p)
	if p == "" || clean == "/" || clean == "." || clean == ".." {
		return errors.New("不能删除根目录")
	}
	if hasDotDotSegment(p) {
		return errors.New("删除路径不能包含上级目录引用（..）")
	}
	s, err := c.sftp(ctx)
	if err != nil {
		return err
	}
	stopXfer := c.watchTransfer(ctx, s)
	defer stopXfer()
	if err := removeAllSFTP(ctx, s, clean); err != nil {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		return fileErr("删除", clean, err)
	}
	return nil
}

// removeAllSFTP 安全递归删除：基于 Lstat 绝不跟随目录软链，文件/软链并发删除，空目录自底向上清理。
func removeAllSFTP(ctx context.Context, s *sftp.Client, root string) error {
	if root == "" || strings.HasSuffix(root, "/") || hasDotDotSegment(root) {
		return fmt.Errorf("非法的删除路径：%q", root)
	}
	clean := path.Clean(root)
	if clean == "/" || clean == "." || clean == ".." {
		return errors.New("不能删除根目录")
	}
	lst, err := s.Lstat(clean)
	if err != nil {
		return err
	}
	if lst.Mode()&fs.ModeSymlink != 0 || !lst.IsDir() {
		return s.Remove(clean)
	}
	dirs := []string{clean}
	var allDirs []string
	var leafFiles []string
	for len(dirs) > 0 {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		cur := dirs[len(dirs)-1]
		dirs = dirs[:len(dirs)-1]
		allDirs = append(allDirs, cur)
		entries, err := s.ReadDirContext(ctx, cur)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			child := path.Join(cur, ent.Name())
			if ent.Mode()&fs.ModeSymlink == 0 && ent.IsDir() {
				dirs = append(dirs, child)
			} else {
				leafFiles = append(leafFiles, child)
			}
		}
	}
	if len(leafFiles) > 0 {
		var firstErr error
		var errMu sync.Mutex
		eachLimit(len(leafFiles), 16, func(i int) {
			if ctx.Err() != nil {
				return
			}
			errMu.Lock()
			failed := firstErr != nil
			errMu.Unlock()
			if failed {
				return
			}
			if rerr := s.Remove(leafFiles[i]); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
				errMu.Lock()
				if firstErr == nil {
					firstErr = rerr
				}
				errMu.Unlock()
			}
		})
		if ctx.Err() != nil {
			return ErrCanceled
		}
		if firstErr != nil {
			return firstErr
		}
	}
	for i := len(allDirs) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		if err := s.RemoveDirectory(allDirs[i]); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ExistsRemote 这些路径里已经存在的（上传前检查会不会覆盖），支持 ctx 取消。
func (c *FileClient) ExistsRemote(ctx context.Context, paths []string) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, ErrCanceled
	}
	s, err := c.sftpClient()
	if err != nil {
		return nil, err
	}
	stopScan := c.watchScan(ctx, s)
	defer stopScan()
	found := make([]bool, len(paths))
	var firstErr error
	var errMu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)
loop:
	for i := range paths {
		select {
		case <-ctx.Done():
			break loop
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			_, lerr := s.Lstat(paths[idx])
			if lerr == nil {
				found[idx] = true
				return
			}
			if ctx.Err() != nil {
				return
			}
			// 连接断开等传输层故障不能静默当成「文件不存在」
			if !errors.Is(lerr, os.ErrNotExist) && !errors.Is(lerr, os.ErrPermission) {
				errMu.Lock()
				if firstErr == nil {
					firstErr = fileErr("检查文件", paths[idx], lerr)
				}
				errMu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ErrCanceled
	}
	if firstErr != nil {
		return nil, firstErr
	}
	var out []string
	for i, p := range paths {
		if found[i] {
			out = append(out, p)
		}
	}
	return out, nil
}

// eachLimit 同时做 n 件事（最多 limit 件一起），都做完才返回。
// 其中一件 panic 时等其余做完，再在调用方 panic（新开的 goroutine 里 panic 会让整个 ferry serve 退出）。
func eachLimit(n, limit int, fn func(i int)) {
	if n == 0 {
		return
	}
	var wg sync.WaitGroup
	var once sync.Once
	var failed any
	sem := make(chan struct{}, limit)
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					once.Do(func() { failed = fmt.Sprintf("%v\n%s", r, debug.Stack()) })
				}
			}()
			fn(i)
		}()
	}
	wg.Wait()
	if failed != nil {
		panic(failed)
	}
}

// TransferProgress 传输进度：当前文件（相对路径）、全部已传字节、全部字节。
type TransferProgress func(file string, done, total int64)

// CheckUploadNames 在确认覆盖或写入前拒绝同批重名及越界路径（如 .. 或文件系统根目录），覆盖选项只针对传输前已有的文件。
func CheckUploadNames(locals []string) error {
	seen := make(map[string]bool, len(locals))
	for _, local := range locals {
		if strings.TrimSpace(local) == "" {
			return fmt.Errorf("上传路径不能为空")
		}
		clean := filepath.Clean(local)
		if clean == "." {
			if seen["."] {
				return fmt.Errorf("本批上传有多个同名项 %q，请改名或分开上传", ".")
			}
			seen["."] = true
			continue
		}
		name := filepath.Base(clean)
		if name == ".." || name == "." || name == "/" || name == `\` || name == string(filepath.Separator) || clean == filepath.VolumeName(clean)+string(filepath.Separator) || clean == filepath.VolumeName(clean) {
			return fmt.Errorf("不支持直接上传上级目录或根目录 %q", local)
		}
		if seen[name] {
			return fmt.Errorf("本批上传有多个同名项 %q，请改名或分开上传", name)
		}
		seen[name] = true
	}
	return nil
}

// UploadTree 把本机的文件、文件夹（整个）传到远程目录 dir 下。
func (c *FileClient) UploadTree(ctx context.Context, locals []string, dir string, overwrite bool, progress TransferProgress) error {
	if ctx.Err() != nil {
		return ErrCanceled
	}
	if err := CheckUploadNames(locals); err != nil {
		return err
	}
	scan := scanProgress(ctx, progress)
	if err := scan(0); err != nil {
		return err
	}
	s, err := c.sftp(ctx)
	if err != nil {
		return err
	}
	type item struct {
		local, remote string
		size          int64
		info          os.FileInfo
		dir           bool
	}
	var items []item
	var total int64
	// 选择当前目录和另一条路径时，顶层名称不同，展开后仍可能写入同一项。
	var destinations map[string]bool
	if len(locals) > 1 {
		destinations = make(map[string]bool)
	}
	for _, l := range locals {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		l = filepath.Clean(l)
		base := filepath.Dir(l)
		err := walkUpload(ctx, l, func(p string, d fs.DirEntry, err error) error {
			if e := scan(len(items) + 1); e != nil {
				return e
			}
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(base, p)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			if relSlash == ".." || strings.HasPrefix(relSlash, "../") {
				return fmt.Errorf("上传路径越出目标目录：%s", p)
			}
			it := item{local: p, remote: path.Join(dir, relSlash), dir: d.IsDir()}
			if !d.IsDir() {
				if !d.Type().IsRegular() {
					return nil // 链接、设备等跳过
				}
				fi, err := d.Info()
				if err != nil {
					return err
				}
				it.size = fi.Size()
				it.info = fi
				total += it.size
			}
			if destinations != nil {
				if destinations[it.remote] {
					return fmt.Errorf("本批上传有多个同名项 %q，请改名或分开上传", it.remote)
				}
				destinations[it.remote] = true
			}
			items = append(items, it)
			return nil
		})
		if err != nil {
			if ctx.Err() != nil {
				return ErrCanceled
			}
			return fmt.Errorf("读取 %s：%w", l, err)
		}
	}
	// 先按顺序建目录（上级在前），再同时传几个文件：小文件多时，一个个传每个都要等好几个来回
	if ctx.Err() != nil {
		return ErrCanceled
	}
	if progress != nil {
		progress(fmt.Sprintf("扫描完成，共 %d 项", len(items)), 0, total)
	}
	stopXfer := c.watchTransfer(ctx, s)
	defer stopXfer()
	var files []item
	var dirsToMake []string
	for _, it := range items {
		if !it.dir {
			files = append(files, it)
		} else {
			dirsToMake = append(dirsToMake, it.remote)
		}
	}
	// walkUpload 已保证父目录在子目录之前：跟踪已建目录避免对每层目录重复 MkdirAll 祖先 Stat。
	ensuredDirs := map[string]bool{path.Clean(dir): true}
	var lastDirProg time.Time
	for idx, d := range dirsToMake {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		if progress != nil && len(dirsToMake) >= 8 && (lastDirProg.IsZero() || time.Since(lastDirProg) > 200*time.Millisecond) {
			progress(fmt.Sprintf("创建目录 %d / %d", idx+1, len(dirsToMake)), 0, total)
			lastDirProg = time.Now()
		}
		parent := path.Dir(d)
		var mkErr error
		if ensuredDirs[parent] {
			mkErr = s.Mkdir(d)
			if mkErr != nil {
				// 目标目录可能已存在，校验确实是目录则复用，否则回退 MkdirAll 获取明确错误
				if st, serr := s.Stat(d); serr == nil && st.IsDir() {
					mkErr = nil
				} else {
					mkErr = s.MkdirAll(d)
				}
			}
		} else {
			mkErr = s.MkdirAll(d)
		}
		if mkErr != nil {
			if ctx.Err() != nil {
				return ErrCanceled
			}
			return fileErr("新建文件夹", d, mkErr)
		}
		ensuredDirs[d] = true
	}
	tr := newTransfer(ctx, total, progress)
	defer tr.cancel()
	// 仅由外层 stopXfer 监视调用方 ctx 取消；单文件业务失败仅通过 tr.cancel() 让兄弟协程自然收尾并清理远端 .part，不强拆健康 SFTP 会话。
	eachLimit(len(files), transferParallel, func(i int) {
		it := files[i]
		if tr.ctx.Err() != nil {
			return
		}
		mode := os.FileMode(0o644)
		if overwrite {
			if st, err := s.Stat(it.remote); err == nil {
				mode = st.Mode().Perm() // 覆盖时保留原来的权限
			}
		}
		name := strings.TrimPrefix(strings.TrimPrefix(it.remote, dir), "/")
		var sent int64
		err := uploadFile(tr.ctx, s, it.local, it.remote, mode, overwrite, false, it.info, func(d, _ int64) {
			tr.add(name, d-sent)
			sent = d
		})
		if err != nil {
			if !errors.Is(err, ErrCanceled) {
				err = fileErr("上传", it.remote, err)
			}
			tr.fail(err)
			return
		}
		if it.size > sent {
			tr.add(name, it.size-sent)
		}
		tr.complete(name)
	})
	return tr.result(ctx)
}

// transferParallel 传文件夹时同时传几个文件。
const transferParallel = 8

// transfer 同时传几个文件时的总进度和第一个错误。
type transfer struct {
	ctx       context.Context
	cancel    context.CancelFunc
	total     int64
	done      atomic.Int64
	progress  TransferProgress
	mu        sync.Mutex
	err       error
	completed []string
}

func newTransfer(ctx context.Context, total int64, progress TransferProgress) *transfer {
	t := &transfer{total: total, progress: progress}
	t.ctx, t.cancel = context.WithCancel(ctx)
	return t
}

// add 又传了 n 字节（file 是正在传的文件）。
func (t *transfer) add(file string, n int64) {
	d := t.done.Add(n)
	if t.progress != nil {
		t.mu.Lock()
		t.progress(file, d, t.total)
		t.mu.Unlock()
	}
}

// fail 记下第一个错误，停下其余的。
func (t *transfer) fail(err error) {
	t.mu.Lock()
	if t.err == nil {
		t.err = err
	}
	t.mu.Unlock()
	t.cancel()
}

func (t *transfer) complete(name string) {
	t.mu.Lock()
	t.completed = append(t.completed, name)
	t.mu.Unlock()
}

// result 都结束后：外面取消了是 ErrCanceled，否则是第一个错误。
func (t *transfer) result(parent context.Context) error {
	err := t.err
	if parent.Err() != nil {
		err = ErrCanceled
	}
	if err == nil || len(t.completed) == 0 {
		return err
	}
	sort.Strings(t.completed)
	list := strings.Join(t.completed[:min(8, len(t.completed))], "、")
	if len(t.completed) > 8 {
		list += fmt.Sprintf(" 等 %d 项", len(t.completed))
	}
	if errors.Is(err, ErrCanceled) {
		return fmt.Errorf("已完成 %s；其余项已取消", list)
	}
	return fmt.Errorf("已完成 %s；其余项未全部处理：%w", list, err)
}

// DownloadTree 下载远程文件、目录，默认不覆盖已有项。
func (c *FileClient) DownloadTree(ctx context.Context, remotes []string, dir string, progress TransferProgress) error {
	return c.DownloadTreeWithOverwrite(ctx, remotes, dir, false, progress)
}

// 每个选中项独立分配根名，同一目录内的大小写冲突也在传输前解决。
type downloadNames map[string]bool

func (names downloadNames) reserve(parent, name string, directory bool) (string, error) {
	if !filepath.IsLocal(name) || name == "." || strings.ContainsAny(name, "/\\:") || strings.TrimRight(name, " .") != name {
		return "", fmt.Errorf("文件名 %q 无法安全保存到本机，请改名后下载", name)
	}
	ext := ""
	if !directory {
		ext = filepath.Ext(name)
		if ext == name {
			ext = ""
		}
	}
	for n := 1; ; n++ {
		next := name
		if n > 1 {
			next = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, ext), n, ext)
		}
		dst := filepath.Join(parent, next)
		key := strings.ToUpper(dst)
		if !names[key] {
			names[key] = true
			return dst, nil
		}
	}
}

func (c *FileClient) DownloadTreeWithOverwrite(ctx context.Context, remotes []string, dir string, overwrite bool, progress TransferProgress) error {
	_, err := c.DownloadTreeWithOptions(ctx, remotes, dir, DownloadOptions{Overwrite: overwrite}, progress)
	return err
}

type DownloadOptions struct {
	Overwrite    bool
	KeepPaths    bool
	SkipExisting bool
}

// DownloadMapping 按选择顺序返回根项和发生改名的子项，不为大目录复制每个文件的路径。
type DownloadMapping struct {
	Remote  string `json:"remote"`
	Local   string `json:"local"`
	Renamed bool   `json:"renamed,omitempty"`
	Skipped bool   `json:"skipped,omitempty"`
}

type DownloadConflict struct{ Names []string }

func (e *DownloadConflict) Error() string {
	return "下载目标已存在：" + strings.Join(e.Names, "、")
}

func (c *FileClient) DownloadTreeWithOptions(ctx context.Context, remotes []string, dir string, opts DownloadOptions, progress TransferProgress) ([]DownloadMapping, error) {
	if opts.SkipExisting && opts.Overwrite {
		return nil, errors.New("跳过已有项与覆盖不能同时选择")
	}
	var mappings []DownloadMapping
	if err := c.downloadTree(ctx, remotes, dir, opts, progress, &mappings); err != nil {
		return nil, err
	}
	return mappings, nil
}

func (c *FileClient) downloadTree(ctx context.Context, remotes []string, dir string, opts DownloadOptions, progress TransferProgress, mappings *[]DownloadMapping) (result error) {
	scan := scanProgress(ctx, progress)
	if err := scan(0); err != nil {
		return err
	}
	s, err := c.sftp(ctx)
	if err != nil {
		return err
	}
	scanning := true
	watch := c.newSFTPWatch(ctx, s, scanCancelGrace)
	defer func() {
		if scanning {
			watch.stop()
			if ctx.Err() != nil {
				result = ErrCanceled
			}
		}
	}()
	type item struct {
		remote, local string
		size          int64
		source        os.FileInfo
		dir           bool
		existed       bool
		parent        bool // 保留远程路径时的中间目录，可以复用已有的真实目录
		renamed       bool
	}
	var items []item
	var total int64
	names := downloadNames{}
	var conflicts []string
	parentsByPath := map[string]string{"/": dir}
	parentRenamedByPath := map[string]bool{"/": false}
	rootParent := func(r string) (string, bool, error) {
		if !opts.KeepPaths {
			return dir, false, nil
		}
		if !path.IsAbs(r) {
			return "", false, errors.New("保留远程目录需要绝对路径")
		}
		remoteParent, localParent, renamed := "/", dir, false
		for _, part := range strings.Split(strings.Trim(path.Dir(r), "/"), "/") {
			if part == "" {
				continue
			}
			remoteParent = path.Join(remoteParent, part)
			if cached, ok := parentsByPath[remoteParent]; ok {
				localParent = cached
				renamed = renamed || parentRenamedByPath[remoteParent]
				continue
			}
			next, err := names.reserve(localParent, part, true)
			if err != nil {
				return "", false, err
			}
			if st, err := os.Lstat(next); err == nil {
				if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
					return "", false, fmt.Errorf("下载目录冲突 %s", next)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", false, err
			}
			items = append(items, item{local: next, dir: true, parent: true})
			renamed = renamed || filepath.Base(next) != part
			parentsByPath[remoteParent] = next
			parentRenamedByPath[remoteParent] = renamed
			localParent = next
		}
		return localParent, renamed, nil
	}
	// KeepPaths 优先扫描已选祖先，只去重实际遍历到的路径。
	// 未被递归跟随的目录软链及其子项仍可作为显式选择单独下载。
	ordered := make([]string, len(remotes))
	selected := make(map[string]bool, len(remotes))
	parents := map[string]bool{}
	for i, r := range remotes {
		clean := path.Clean(r)
		if r == "" || clean == "." || clean == "/" {
			return fmt.Errorf("不能下载根目录 %q", r)
		}
		if opts.KeepPaths && !path.IsAbs(clean) {
			return errors.New("保留远程目录需要绝对路径")
		}
		ordered[i] = clean
		selected[clean] = true
	}
	if opts.KeepPaths {
		roots := make([]string, 0, len(ordered))
		added := map[string]bool{}
		for _, p := range ordered {
			var ancestors []string
			for anc := path.Dir(p); anc != "/"; anc = path.Dir(anc) {
				parents[anc] = true
				if selected[anc] && !added[anc] {
					ancestors = append(ancestors, anc)
				}
			}
			for i := len(ancestors) - 1; i >= 0; i-- {
				roots = append(roots, ancestors[i])
				added[ancestors[i]] = true
			}
			if !added[p] {
				roots = append(roots, p)
				added[p] = true
			}
		}
		ordered = roots
	}
	seenKeep := map[string]bool{}
	skippedDirs := map[string]bool{}
	for _, r := range ordered {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		if opts.KeepPaths {
			if seenKeep[r] {
				continue
			}
			for anc := path.Dir(r); anc != "/"; anc = path.Dir(anc) {
				if skippedDirs[anc] {
					seenKeep[r] = true
					break
				}
			}
			if seenKeep[r] {
				continue
			}
			seenKeep[r] = true
		}
		if err := scan(len(items) + 1); err != nil {
			return err
		}
		watch.begin()
		lst, err := s.Lstat(r)
		watch.end()
		if err != nil {
			return fileErr("读取", r, err)
		}
		st := lst
		if lst.Mode()&fs.ModeSymlink != 0 {
			if ctx.Err() != nil {
				return ErrCanceled
			}
			watch.begin()
			st, err = s.Stat(r)
			watch.end()
			if err != nil {
				return fileErr("读取", r, err)
			}
		}
		if !st.IsDir() && !st.Mode().IsRegular() {
			return fmt.Errorf("不支持下载特殊文件 %s", r)
		}
		base, parentRenamed, err := rootParent(r)
		if err != nil {
			return err
		}
		root, err := names.reserve(base, path.Base(r), st.IsDir())
		if err != nil {
			return err
		}
		mapping := DownloadMapping{Remote: r, Local: root, Renamed: parentRenamed || filepath.Base(root) != path.Base(r)}
		if st.IsDir() && opts.KeepPaths {
			parentsByPath[r] = root
			parentRenamedByPath[r] = mapping.Renamed
		}
		if !opts.Overwrite {
			if _, err := os.Lstat(root); err == nil {
				if opts.SkipExisting {
					if opts.KeepPaths && st.IsDir() {
						skippedDirs[r] = true
					}
					mapping.Skipped = true
					*mappings = append(*mappings, mapping)
				} else {
					rel, _ := filepath.Rel(dir, root)
					conflicts = append(conflicts, rel)
				}
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		*mappings = append(*mappings, mapping)
		if !st.IsDir() {
			items = append(items, item{remote: r, local: root, size: st.Size(), source: st})
			total += st.Size()
			continue
		}
		// 直接使用 ReadDirContext 遍历目录：不依赖 SFTP RealPath 是否展开符号链接（pkg/sftp.NewServer 与部分受限服务端不解引用软链），
		// 根目录本身是目录软链时可稳定进入；子层级遇到目录软链则按 Lstat 模式跳过，避免成环，且始终保留原始软链路径前缀。
		const maxRemoteWalkDepth = 128
		items = append(items, item{remote: r, local: root, dir: true, source: st})
		type dirTask struct {
			remote string
			local  string
			depth  int
		}
		stack := []dirTask{{remote: r, local: root, depth: 0}}
		for len(stack) > 0 && ctx.Err() == nil {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if err := scan(len(items)); err != nil {
				return err
			}
			watch.begin()
			entries, rerr := s.ReadDirContext(ctx, cur.remote)
			watch.end()
			if rerr != nil {
				return fileErr("读取", cur.remote, rerr)
			}
			sort.Slice(entries, func(i, j int) bool {
				return entries[i].Name() < entries[j].Name()
			})
			var subdirs []dirTask
			for _, fi := range entries {
				if err := scan(len(items) + 1); err != nil {
					return err
				}
				if ctx.Err() != nil {
					return ErrCanceled
				}
				name := fi.Name()
				if name == "" || name == "." || name == ".." {
					continue
				}
				wp := path.Join(cur.remote, name)
				var size int64
				isDir := false
				switch {
				case fi.Mode()&fs.ModeSymlink != 0:
					// 目录里的链接：指向文件的照常下载，指向目录或失效链接跳过（避免绕圈与无效占位）
					watch.begin()
					t, serr := s.Stat(wp)
					watch.end()
					if serr != nil {
						if ctx.Err() != nil {
							return ErrCanceled
						}
						continue
					}
					if !t.Mode().IsRegular() {
						continue
					}
					fi = t
					size = t.Size()
				case fi.IsDir():
					if cur.depth+1 > maxRemoteWalkDepth {
						return fmt.Errorf("远程目录层级超过 %d 层，可能存在循环挂载：%s", maxRemoteWalkDepth, wp)
					}
					isDir = true
				case fi.Mode().IsRegular():
					size = fi.Size()
				default:
					continue
				}
				local, err := names.reserve(cur.local, name, isDir)
				if err != nil {
					return err
				}
				renamed := filepath.Base(local) != name
				if opts.KeepPaths {
					if selected[wp] {
						seenKeep[wp] = true
					}
					if isDir && parents[wp] {
						parentsByPath[wp] = local
						parentRenamedByPath[wp] = renamed || parentRenamedByPath[cur.remote]
					}
				}
				it := item{remote: wp, local: local, dir: isDir, size: size, source: fi, renamed: renamed}
				if renamed {
					*mappings = append(*mappings, DownloadMapping{Remote: wp, Local: local, Renamed: true})
				}
				total += size
				items = append(items, it)
				if isDir {
					subdirs = append(subdirs, dirTask{remote: wp, local: local, depth: cur.depth + 1})
				}
			}
			for i := len(subdirs) - 1; i >= 0; i-- {
				stack = append(stack, subdirs[i])
			}
		}
	}
	// 先建好本机的目录，再同时下载几个文件
	watch.stop()
	scanning = false
	if ctx.Err() != nil {
		return ErrCanceled
	}
	if len(conflicts) > 0 {
		return &DownloadConflict{Names: conflicts}
	}
	if progress != nil {
		progress(fmt.Sprintf("扫描完成，共 %d 项", len(items)), 0, total)
	}
	for i := range items {
		it := &items[i]
		if ctx.Err() != nil {
			return ErrCanceled
		}
		st, err := os.Lstat(it.local)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		it.existed = true
		if (!opts.Overwrite && !it.parent) || it.dir != st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("下载目标已存在或类型冲突 %s，请改名或选择其他目录", it.local)
		}
	}
	var files []item
	for _, it := range items {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		dir := it.local
		if !it.dir {
			files = append(files, it)
			continue
		}
		dirMode := os.FileMode(0o755)
		if isRestrictiveRemoteMode(it.source) {
			dirMode = 0o700
		}
		if err := os.Mkdir(dir, dirMode); err != nil {
			st, e := os.Lstat(dir)
			if !it.existed || !os.IsExist(err) || e != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
				return err
			}
		}
	}
	tr := newTransfer(ctx, total, progress)
	defer tr.cancel()
	// 仅将外层用户取消上下文 ctx 绑定到 newSFTPWatch（800ms 强拆看门狗）；
	// 单文件业务失败通过 tr.cancel() 让兄弟协程协作早退并自然关闭远端句柄，不误杀健康的共享 SFTP 会话。
	eachLimit(len(files), transferParallel, func(i int) {
		it := files[i]
		if tr.ctx.Err() != nil {
			return
		}
		name, _ := filepath.Rel(dir, it.local)
		var got int64
		n, err := c.downloadCheckedFile(ctx, tr.ctx, it.remote, it.local, it.existed, it.source, func(d int64) {
			tr.add(name, d-got)
			got = d
		})
		if err != nil {
			tr.fail(err)
			return
		}
		tr.add(name, n-got)
		tr.complete(name)
	})
	return tr.result(ctx)
}

func (c *FileClient) downloadFile(ctx context.Context, remotePath, local string, overwrite bool, progress func(done int64)) (int64, error) {
	return c.downloadCheckedFile(ctx, ctx, remotePath, local, overwrite, nil, progress)
}

func (c *FileClient) downloadCheckedFile(abortCtx, workCtx context.Context, remotePath, local string, overwrite bool, expected os.FileInfo, progress func(done int64)) (int64, error) {
	if workCtx == nil {
		workCtx = abortCtx
	}
	if abortCtx == nil {
		abortCtx = workCtx
	}
	if workCtx.Err() != nil {
		return 0, ErrCanceled
	}
	s, err := c.sftp(workCtx)
	if err != nil {
		return 0, err
	}
	watch := c.newSFTPWatch(abortCtx, s, transferCancelGrace)
	defer watch.stop()
	watch.begin()
	src, err := s.Open(remotePath)
	if err != nil {
		if workCtx.Err() != nil {
			return 0, ErrCanceled
		}
		return 0, fileErr("下载", remotePath, err)
	}
	closeSource := sync.OnceFunc(func() {
		watch.begin()
		_ = src.Close()
		watch.end()
	})
	defer closeSource()
	if workCtx.Err() != nil {
		return 0, ErrCanceled
	}
	before, err := src.Stat()
	watch.end()
	if workCtx.Err() != nil {
		return 0, ErrCanceled
	}
	if err != nil {
		return 0, fileErr("检查下载源", remotePath, err)
	}
	if expected != nil && (before.Size() != expected.Size() || !before.ModTime().Equal(expected.ModTime())) {
		return 0, fmt.Errorf("扫描后远程文件 %s 已变化，请重新下载", remotePath)
	}
	fileMode := os.FileMode(0o666)
	if isRestrictiveRemoteMode(before) {
		fileMode = 0o600
	}
	tmp := filepath.Join(filepath.Dir(local), ".ferry-download-"+rand.Text()+".part")
	dst, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp)
	if workCtx.Err() != nil {
		_ = dst.Close()
		return 0, ErrCanceled
	}
	w := &progressWriter{ctx: workCtx, w: dst, progress: progress, watch: watch}
	watch.begin()
	n, err := src.WriteTo(w)
	// 复核并关闭远端句柄后立即结束取消监视，避免本地刷盘或清理误伤可复用的 SFTP 会话。
	var after os.FileInfo
	var statErr error
	if err == nil && workCtx.Err() == nil {
		after, statErr = src.Stat()
	}
	closeSource()
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		if workCtx.Err() != nil {
			return n, ErrCanceled
		}
		return n, fileErr("下载", remotePath, err)
	}
	if workCtx.Err() != nil {
		return n, ErrCanceled
	}
	if statErr != nil {
		return n, fileErr("复核下载源", remotePath, statErr)
	}
	if n != before.Size() || after.Size() != n || !after.ModTime().Equal(before.ModTime()) {
		return n, fmt.Errorf("下载中远程文件 %s 已变化（预期 %d 字节，收到 %d 字节）", remotePath, before.Size(), n)
	}
	if overwrite {
		err = os.Rename(tmp, local)
	} else {
		err = commitNewDownload(tmp, local)
	}
	if err != nil {
		return n, err
	}
	return n, nil
}

// 新文件只允许独占提交。优先使用同目录无覆盖移动（不依赖硬链接），
// 旧内核或文件系统不支持时再试硬链接。两者都不可用也不能退回会覆盖的 Rename。
func commitNewDownload(tmp, local string) error {
	moveErr := moveNewDownload(tmp, local)
	if moveErr == nil {
		return nil
	}
	if errors.Is(moveErr, os.ErrExist) {
		return &os.PathError{Op: "下载", Path: local, Err: moveErr}
	}
	err := os.Link(tmp, local)
	if err == nil || errors.Is(err, os.ErrExist) {
		return err
	}
	return fmt.Errorf("无法无覆盖保存到 %s，请检查写入权限以及文件系统是否支持无覆盖移动或硬链接（移动失败：%v）：%w", local, moveErr, err)
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if c.ctx != nil && c.ctx.Err() != nil {
		return 0, ErrCanceled
	}
	n, err := c.r.Read(p)
	if c.ctx != nil && c.ctx.Err() != nil {
		return n, ErrCanceled
	}
	return n, err
}

type ctxReadSeeker struct {
	ctx context.Context
	rs  io.ReadSeeker
}

func (c ctxReadSeeker) Read(p []byte) (int, error) {
	if c.ctx != nil && c.ctx.Err() != nil {
		return 0, ErrCanceled
	}
	n, err := c.rs.Read(p)
	if c.ctx != nil && c.ctx.Err() != nil {
		return n, ErrCanceled
	}
	return n, err
}

func (c ctxReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if c.ctx != nil && c.ctx.Err() != nil {
		return 0, ErrCanceled
	}
	return c.rs.Seek(offset, whence)
}

type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c ctxWriter) Write(p []byte) (int, error) {
	if c.ctx != nil && c.ctx.Err() != nil {
		return 0, ErrCanceled
	}
	n, err := c.w.Write(p)
	if c.ctx != nil && c.ctx.Err() != nil {
		return n, ErrCanceled
	}
	return n, err
}

type progressWriter struct {
	watch    *sftpWatch
	ctx      context.Context
	w        io.Writer
	done     int64
	last     time.Time
	progress func(int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	if p.ctx != nil && p.ctx.Err() != nil {
		return 0, ErrCanceled
	}
	// WriteTo 同步调用 Write。此时调用方正写本地文件或等待进度回调，
	// 返回后才会继续接收或排空 SFTP 请求。
	p.watch.end()
	defer p.watch.begin()
	n, err := p.w.Write(b)
	p.done += int64(n)
	if p.ctx != nil && p.ctx.Err() != nil {
		return n, ErrCanceled
	}
	if p.progress != nil && time.Since(p.last) > 200*time.Millisecond {
		p.last = time.Now()
		p.progress(p.done)
		if p.ctx != nil && p.ctx.Err() != nil {
			return n, ErrCanceled
		}
	}
	return n, err
}

// FilePermissionError 表示服务器拒绝了文件操作。
type FilePermissionError string

func (e FilePermissionError) Error() string { return string(e) }
func (FilePermissionError) Unwrap() error   { return fs.ErrPermission }

// fileErr 把 SFTP 的错误换成看得懂的话。
func fileErr(op, p string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case errors.Is(err, fs.ErrPermission) || strings.Contains(msg, "permission denied"):
		return FilePermissionError(fmt.Sprintf("%s %s 失败：没有权限", op, p))
	case errors.Is(err, fs.ErrNotExist) || strings.Contains(msg, "not exist") || strings.Contains(msg, "no such file"):
		return fmt.Errorf("%s %s 失败：不存在", op, p)
	}
	return fmt.Errorf("%s %s 失败：%w", op, p, err)
}

// 使用小批次枚举本地目录，避免首个大目录读完、排序后才响应取消。
func walkUpload(ctx context.Context, root string, visit fs.WalkDirFunc) error {
	st, err := os.Lstat(root)
	if err != nil {
		return err
	}
	type entry struct {
		path string
		de   fs.DirEntry
	}
	stack := []entry{{root, fs.FileInfoToDirEntry(st)}}
	for len(stack) > 0 {
		it := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if err := visit(it.path, it.de, nil); err != nil {
			return err
		}
		if !it.de.IsDir() {
			continue
		}
		d, err := os.Open(it.path)
		if err != nil {
			return err
		}
		for {
			if ctx.Err() != nil {
				d.Close()
				return ErrCanceled
			}
			batch, readErr := d.ReadDir(128)
			for _, child := range batch {
				name := filepath.Join(it.path, child.Name())
				if child.IsDir() {
					stack = append(stack, entry{name, child})
					continue
				}
				if err := visit(name, child, nil); err != nil {
					d.Close()
					return err
				}
			}
			if readErr != nil {
				d.Close()
				if readErr != io.EOF {
					return readErr
				}
				break
			}
		}
	}
	return nil
}

func scanProgress(ctx context.Context, progress TransferProgress) func(int) error {
	var last time.Time
	firstItem := true
	return func(count int) error {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		if progress != nil && (last.IsZero() || firstItem && count > 0 || time.Since(last) > 150*time.Millisecond) {
			if count > 0 {
				firstItem = false
			}
			progress(fmt.Sprintf("扫描中，已发现 %d 项", count), 0, 0)
			last = time.Now()
		}
		if ctx.Err() != nil {
			return ErrCanceled
		}
		return nil
	}
}

// transferCancelGrace 取消后等待在途 SFTP 请求排空的宽限期。下载只在等待远端时
// 计时。超时后中断当前 SFTP 子会话，保留主 SSH 连接。
var transferCancelGrace = 800 * time.Millisecond

const scanCancelGrace = 150 * time.Millisecond

// 正常枚举可直接退出。远端阻塞超过宽限期时只中断当前 SFTP 子会话。
func (c *FileClient) watchScan(ctx context.Context, s *sftp.Client) func() {
	return c.watchCancelGrace(ctx, s, scanCancelGrace)
}

func (c *FileClient) watchTransfer(ctx context.Context, s *sftp.Client) func() {
	return c.watchCancelGrace(ctx, s, transferCancelGrace)
}

func (c *FileClient) watchCancelGrace(ctx context.Context, s *sftp.Client, grace time.Duration) func() {
	w := c.newSFTPWatch(ctx, s, grace)
	w.begin()
	return w.stop
}

// sftpWatch 只在取消后仍等待 SFTP 时计时。一个操作只注册一次取消回调，
// 正常传输在本地写入和远端读取之间切换时不分配定时器。
type sftpWatch struct {
	mu         sync.Mutex
	waiting    bool
	canceled   bool
	timer      *time.Timer
	grace      time.Duration
	interrupt  func()
	stopCancel func() bool
}

func (c *FileClient) newSFTPWatch(ctx context.Context, s *sftp.Client, grace time.Duration) *sftpWatch {
	w := &sftpWatch{grace: grace}
	w.interrupt = func() {
		if c.interrupt != nil {
			c.interrupt(s)
		} else {
			go s.Close()
		}
	}
	w.stopCancel = context.AfterFunc(ctx, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.canceled = true
		if w.waiting {
			w.armLocked()
		}
	})
	return w
}

func (w *sftpWatch) begin() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.waiting && w.canceled && w.interrupt != nil {
		w.armLocked()
	}
	w.waiting = true
}

func (w *sftpWatch) armLocked() {
	var timer *time.Timer
	timer = time.AfterFunc(w.grace, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		// Stop 时过期回调可能已经在等锁。只允许当前等待阶段的定时器中断会话。
		if w.timer == timer {
			w.interrupt()
			w.interrupt = nil
		}
	})
	w.timer = timer
}

func (w *sftpWatch) end() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.waiting = false
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

func (w *sftpWatch) stop() {
	w.stopCancel()
	w.end()
}
