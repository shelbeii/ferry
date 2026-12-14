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
	sftpClient func() (*sftp.Client, error)
	run        func(context.Context, string, []byte, func(string)) (RunResult, error)
	alive      func() bool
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
	return &FileClient{sftpClient: c.sftpClient, run: run, alive: c.alive}
}

// linkTargetsBatchMin 目录下符号链接达到此数量时启用单条 find -L 批量探测；
// 少量链接直接并发 SFTP Stat（1 RTT），避免额外开 SSH exec channel 和派生 find 进程。
var linkTargetsBatchMin = 6

// Home 登录用户的主目录（SFTP 会话的起始目录）。
func (c *FileClient) Home() (string, error) {
	s, err := c.sftpClient()
	if err != nil {
		return "", err
	}
	return s.Getwd()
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
	s, err := c.sftpClient()
	if err != nil {
		return "", nil, err
	}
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
		if target, err := s.ReadLink(p); err == nil {
			e.LinkTarget = target
		}
		if st, err := s.Stat(p); err == nil {
			e.Dir, e.Size = st.IsDir(), st.Size()
		} else if errors.Is(err, fs.ErrNotExist) {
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
	s, err := c.sftpClient()
	if err != nil {
		return err
	}
	return fileErr("修改权限", p, s.Chmod(p, mode))
}

// MkdirOwned publishes a new owned directory only under trusted parents.
// Ownership is set on a temporary directory before the requested name becomes visible.
func (c *FileClient) MkdirOwned(p string, uid, gid int) error {
	if !path.IsAbs(p) || path.Clean(p) == "/" {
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
	s, err := c.sftpClient()
	if err != nil {
		return err
	}
	if _, err := s.Lstat(to); err == nil {
		return fmt.Errorf("%s 已经存在", to)
	}
	return fileErr("改名", from, s.Rename(from, to))
}

// RemoveAll 删除远程文件或整个目录。
func (c *FileClient) RemoveAll(p string) error {
	s, err := c.sftpClient()
	if err != nil {
		return err
	}
	if p == "/" || p == "" {
		return errors.New("不能删除根目录")
	}
	if _, err := s.Lstat(p); err != nil {
		return fileErr("删除", p, err)
	}
	return fileErr("删除", p, s.RemoveAll(p))
}

// ExistsRemote 这些路径里已经存在的（上传前检查会不会覆盖）。
func (c *FileClient) ExistsRemote(paths []string) ([]string, error) {
	s, err := c.sftpClient()
	if err != nil {
		return nil, err
	}
	found := make([]bool, len(paths))
	var firstErr error
	var errMu sync.Mutex
	eachLimit(len(paths), 32, func(i int) {
		_, lerr := s.Lstat(paths[i])
		if lerr == nil {
			found[i] = true
			return
		}
		// 连接断开等传输层故障不能静默当成「文件不存在」
		if !errors.Is(lerr, os.ErrNotExist) && !errors.Is(lerr, os.ErrPermission) {
			errMu.Lock()
			if firstErr == nil {
				firstErr = fileErr("检查文件", paths[i], lerr)
			}
			errMu.Unlock()
		}
	})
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

// UploadTree 把本机的文件、文件夹（整个）传到远程目录 dir 下；同名的覆盖（保留原来的权限）。
func (c *FileClient) UploadTree(ctx context.Context, locals []string, dir string, overwrite bool, progress TransferProgress) error {
	s, err := c.sftpClient()
	if err != nil {
		return err
	}
	type item struct {
		local, remote string
		size          int64
		dir           bool
	}
	var items []item
	var total int64
	for _, l := range locals {
		l = filepath.Clean(l)
		base := filepath.Dir(l)
		err := filepath.WalkDir(l, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(base, p)
			it := item{local: p, remote: path.Join(dir, filepath.ToSlash(rel)), dir: d.IsDir()}
			if !d.IsDir() {
				if !d.Type().IsRegular() {
					return nil // 链接、设备等跳过
				}
				fi, err := d.Info()
				if err != nil {
					return err
				}
				it.size = fi.Size()
				total += it.size
			}
			items = append(items, it)
			return nil
		})
		if err != nil {
			return fmt.Errorf("读取 %s：%w", l, err)
		}
	}
	// 先按顺序建目录（上级在前），再同时传几个文件：小文件多时，一个个传每个都要等好几个来回
	var files []item
	for _, it := range items {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		if !it.dir {
			files = append(files, it)
			continue
		}
		if err := s.MkdirAll(it.remote); err != nil {
			return fileErr("新建文件夹", it.remote, err)
		}
	}
	tr := newTransfer(ctx, total, progress)
	defer tr.cancel()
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
		err := uploadFile(tr.ctx, s, it.local, it.remote, mode, overwrite, false, func(d, _ int64) {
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
		tr.add(name, it.size-sent)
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

// DownloadTree 把远程的文件、目录（整个）下载到本机目录 dir 下；同名的覆盖。先写 .part，完整后改名。
func (c *FileClient) DownloadTree(ctx context.Context, remotes []string, dir string, progress TransferProgress) error {
	s, err := c.sftpClient()
	if err != nil {
		return err
	}
	type item struct {
		remote, local string
		size          int64
		dir           bool
	}
	var items []item
	var total int64
	for _, r := range remotes {
		r = path.Clean(r)
		base := path.Dir(r)
		st, err := s.Stat(r)
		if err != nil {
			return fileErr("读取", r, err)
		}
		if !st.IsDir() {
			items = append(items, item{remote: r, local: filepath.Join(dir, path.Base(r)), size: st.Size()})
			total += st.Size()
			continue
		}
		w := s.Walk(r)
		for w.Step() {
			if err := w.Err(); err != nil {
				return fileErr("读取", w.Path(), err)
			}
			fi := w.Stat()
			rel := strings.TrimPrefix(strings.TrimPrefix(w.Path(), base), "/")
			it := item{remote: w.Path(), local: filepath.Join(dir, filepath.FromSlash(rel))}
			switch {
			case fi.IsDir():
				it.dir = true
			case fi.Mode()&fs.ModeSymlink != 0:
				// 目录里的链接：指向文件的照常下载，指向目录的跳过（避免绕圈）
				t, err := s.Stat(w.Path())
				if err != nil || !t.Mode().IsRegular() {
					continue
				}
				it.size = t.Size()
			case !fi.Mode().IsRegular():
				continue
			default:
				it.size = fi.Size()
			}
			total += it.size
			items = append(items, it)
		}
	}
	// 先建好本机的目录，再同时下载几个文件
	var files []item
	for _, it := range items {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		dir := it.local
		if !it.dir {
			files = append(files, it)
			dir = filepath.Dir(it.local)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tr := newTransfer(ctx, total, progress)
	defer tr.cancel()
	eachLimit(len(files), transferParallel, func(i int) {
		it := files[i]
		if tr.ctx.Err() != nil {
			return
		}
		name := strings.TrimPrefix(strings.TrimPrefix(it.remote, path.Dir(remotesBase(remotes, it.remote))), "/")
		var got int64
		n, err := c.downloadFile(tr.ctx, it.remote, it.local, func(d int64) {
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

// remotesBase it 属于 remotes 里的哪一个（显示相对路径用）。
func remotesBase(remotes []string, it string) string {
	for _, r := range remotes {
		r = path.Clean(r)
		if it == r || strings.HasPrefix(it, r+"/") {
			return r
		}
	}
	return it
}

func (c *FileClient) downloadFile(ctx context.Context, remotePath, local string, progress func(done int64)) (int64, error) {
	s, err := c.sftpClient()
	if err != nil {
		return 0, err
	}
	src, err := s.Open(remotePath)
	if err != nil {
		return 0, fileErr("下载", remotePath, err)
	}
	stop := context.AfterFunc(ctx, func() { src.Close() })
	defer stop()
	defer src.Close()
	tmp := filepath.Join(filepath.Dir(local), ".ferry-download-"+rand.Text()+".part")
	dst, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp)
	w := &progressWriter{w: dst, progress: progress}
	n, err := src.WriteTo(w)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		if ctx.Err() != nil {
			return n, ErrCanceled
		}
		return n, fileErr("下载", remotePath, err)
	}
	if err := os.Rename(tmp, local); err != nil {
		return n, err
	}
	return n, nil
}

type progressWriter struct {
	w        io.Writer
	done     int64
	last     time.Time
	progress func(int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.done += int64(n)
	if p.progress != nil && time.Since(p.last) > 200*time.Millisecond {
		p.last = time.Now()
		p.progress(p.done)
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
	return fmt.Errorf("%s %s 失败：%v", op, p, err)
}
