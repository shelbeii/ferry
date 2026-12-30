package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"

	"github.com/captain/ferry/internal/ai"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
)

// 服务器上的文件默认以登录用户的身份操作。新建文件夹及选择自动提权的保存可以使用目标配置的 sudo 重试。
// 用连接池里的连接；「新建连接」的服务器只登录，不装 agent。

// DirListing 一个目录的内容。
type DirListing struct {
	Path     string             `json:"path"`
	Home     string             `json:"home"`
	Entries  []remote.FileEntry `json:"entries"`
	Focus    string             `json:"focus,omitempty"`
	Identity string             `json:"identity"`
	CanSudo  bool               `json:"canSudo"`
	Login    string             `json:"login"`
	RunAs    string             `json:"runAs,omitempty"`
}

// ExistsError 要传的文件在那边已经有了：界面问过用户后带 --overwrite 重试。
type ExistsError struct {
	Names []string
}

type fileAccessError struct{ cause error }

func (e *fileAccessError) Error() string { return e.cause.Error() }
func (e *fileAccessError) Unwrap() error { return e.cause }
func (e *fileAccessError) JSONDetail() map[string]any {
	return map[string]any{"kind": "files-permission", "canSudo": true}
}

func (s *session) explainFileError(err error) error {
	var denied remote.FilePermissionError
	if !errors.As(err, &denied) {
		return err
	}
	if s.fileIdentity == "sudo:root" {
		return fmt.Errorf("%w（以 sudo 身份操作）", err)
	}
	err = fmt.Errorf("%w（以登录用户的身份操作）", err)
	if s.canSudoFiles() {
		return &fileAccessError{err}
	}
	return err
}

func (e *ExistsError) Error() string {
	return fmt.Sprintf("已经存在：%s", strings.Join(e.Names, "、"))
}

// JSONDetail --json 输出的附加信息。
func (e *ExistsError) JSONDetail() map[string]any {
	return map[string]any{"kind": "files-exist", "names": e.Names}
}

func (s *session) canSudoFiles() bool {
	return s.allowsSudo() && (s.t.Sudo || s.t.SudoAuth != "")
}

func (s *session) fileClient(asSudo bool) (*remote.FileClient, func(failed bool), error) {
	return s.openFileClient(asSudo, false)
}

func (s *session) openFileClient(asSudo, readOnly bool) (*remote.FileClient, func(failed bool), error) {
	s.fileIdentity = s.t.User
	if !asSudo || s.t.User == "root" {
		return s.c.Files(), func(bool) {}, nil
	}
	if !s.canSudoFiles() {
		return nil, nil, errors.New("此服务器的文件提权未启用，请在目标或连接中设置 sudo 认证")
	}
	s.fileIdentity = "sudo:root"
	openRaw := func() (*remote.FileClient, func(), error) {
		// Only invoke an OpenSSH server installed in a system directory. 'internal-sftp'
		// is an sshd subsystem and cannot be started as an external executable.
		ctx, cancel := context.WithTimeout(s.e.ctx(), 15*time.Second)
		defer cancel()
		var server string
		if cached := s.sftpServer.Load(); cached != nil {
			server = *cached
		} else {
			cmd := `for p in /usr/libexec/openssh/sftp-server /usr/lib/openssh/sftp-server /usr/lib/ssh/sftp-server; do if [ -x "$p" ]; then printf '%s\n' "$p"; exit 0; fi; done; exit 1`
			res, err := s.c.RunContext(ctx, cmd, nil, func(line string) { server = line })
			if err != nil {
				return nil, nil, err
			}
			if res.Code != 0 || (server != "/usr/libexec/openssh/sftp-server" && server != "/usr/lib/openssh/sftp-server" && server != "/usr/lib/ssh/sftp-server") {
				return nil, nil, errors.New("服务器未找到可执行的 OpenSSH sftp-server，无法打开提权文件会话")
			}
			s.sftpServer.Store(&server)
		}
		var pipe *remote.Pipe
		var err error
		if readOnly {
			server += " -R"
		}
		if s.passwordSudo() {
			pipe, err = s.c.StartSudoPipe(s.e.ctx(), "exec "+server, s.sudoPassword)
		} else {
			pipe, err = s.c.StartPipeContext(ctx, s.sudo+"-- "+server)
		}
		if err != nil {
			return nil, nil, s.sudoError(err)
		}
		if readOnly {
			return remote.FilesOverPipe(s.e.ctx(), pipe)
		}
		return remote.FilesOverPipePooled(s.e.ctx(), pipe)
	}
	if readOnly {
		files, closeFiles, err := openRaw()
		if err != nil {
			return nil, nil, err
		}
		return files, func(bool) { closeFiles() }, nil
	}
	// 可写提权 SFTP 会话在当前 SSH 连接内按空闲 TTL 复用，并用 WithCommands 绑定本次请求的 s.runPriv 避免跨请求串扰。
	base, release, err := s.conn.acquireSudoFiles(openRaw)
	if err != nil {
		return nil, nil, err
	}
	return base.WithCommands(s.runPriv), release, nil
}

// fileOpProbeAfter / fileOpProbeTimeout 文件浏览或预览在长时间无任何入站回包时触发底层探活的阈值与超时（测试可缩短）。
var (
	fileOpProbeAfter   = 5 * time.Second
	fileOpProbeTimeout = 3 * time.Second
)

func (e *Engine) withClient(target string, fn func(f *remote.FileClient, s *session) error) error {
	return e.withClientOpts(target, false, fn)
}

func (e *Engine) withReadClient(target string, fn func(f *remote.FileClient, s *session) error) error {
	return e.withClientOpts(target, true, fn)
}

func (e *Engine) withClientOpts(target string, retryable bool, fn func(f *remote.FileClient, s *session) error) error {
	t, err := e.File.Target(target)
	if err != nil {
		return err
	}
	attempts := 1
	if retryable {
		attempts = 2
	}
	for attempt := range attempts {
		s, err := e.connectSSH(t)
		if err != nil {
			return err
		}
		stopProbe := e.startFileOpProbe(s)
		f, releaseFiles, err := s.fileClient(e.FileSudo)
		if err == nil {
			opErr := fn(f, s)
			releaseFiles(opErr != nil && (!isBenignFileErr(opErr) || !f.Alive() || !s.c.Alive()))
			err = opErr
		}
		stopProbe()
		if err == nil {
			s.close()
			return nil
		}
		if errors.Is(err, remote.ErrCanceled) && e.ctx().Err() != nil && !s.c.OKWithin(reuseCheckAfter) {
			s.broken.Store(true)
		} else if !s.c.Alive() || remote.ConnLost(err) {
			s.broken.Store(true)
		}
		if attempt == 0 && retryable && s.canAutoReconnect() && (!s.c.Alive() || remote.ConnLost(err)) {
			label := s.label
			s.c.Abort()
			s.close()
			e.Rep.Info("到 %s 的连接已断开，正在重新连接…", label)
			continue
		}
		explained := s.explainFileError(err)
		s.close()
		return explained
	}
	return errors.New("连接已断开")
}

// isTransportFileErr 判断错误是否属于底层 SSH/SFTP 管道或协议故障（需要驱逐提权 SFTP 会话）。
func isTransportFileErr(err error) bool {
	if err == nil {
		return false
	}
	return remote.ConnLost(err) ||
		errors.Is(err, sftp.ErrSSHFxConnectionLost) ||
		errors.Is(err, sftp.ErrSSHFxNoConnection) ||
		errors.Is(err, sftp.ErrSSHFxBadMessage) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed)
}

// isBenignFileErr 正常的业务/权限/存在性/归档错误不代表底层提权 SFTP 管道损坏，可继续复用会话。
func isBenignFileErr(err error) bool {
	if err == nil {
		return false
	}
	var perm remote.FilePermissionError
	var changed *remote.FileChangedError
	var exists *ExistsError
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) ||
		errors.Is(err, remote.ErrCanceled) || errors.As(err, &perm) ||
		errors.As(err, &changed) || errors.As(err, &exists) {
		return true
	}
	return !isTransportFileErr(err)
}

// ListDir 列出目录；空路径使用登录用户的主目录，文件路径打开所在目录并返回定位项。
func (e *Engine) ListDir(target, dir string) (*DirListing, error) {
	return e.ListDirOrdered(target, dir, true)
}

func (e *Engine) ListDirOrdered(target, dir string, sorted bool) (*DirListing, error) {
	var out DirListing
	err := e.withReadClient(target, func(c *remote.FileClient, s *session) error {
		out = DirListing{}
		home, err := s.conn.cachedHome(s.fileIdentity, c.Home)
		if err != nil {
			return err
		}
		out.Home = home
		out.Identity, out.CanSudo = s.fileIdentity, s.canSudoFiles()
		out.Login, out.RunAs = s.t.User, s.t.RunAs
		targetDir := dir
		if targetDir == "" {
			targetDir = home
		}
		targetDir, out.Focus, err = c.FileLocation(targetDir)
		if err != nil {
			return err
		}
		out.Path, out.Entries, err = c.ListDirOrdered(e.ctx(), targetDir, sorted)
		if err != nil {
			return err
		}
		if len(out.Entries) > 0 {
			users, groups := s.conn.cachedUserGroups(e.ctx(), c.ReadUserGroups)
			for i := range out.Entries {
				if out.Entries[i].UID != nil {
					out.Entries[i].Owner = users[*out.Entries[i].UID]
				}
				if out.Entries[i].GID != nil {
					out.Entries[i].Group = groups[*out.Entries[i].GID]
				}
			}
		}
		return nil
	})
	return &out, err
}

// CheckAIReadPath 检查 AI/MCP 读取或下载远程文件时的路径安全性，同时校验原始路径和符号链接展开后的真实路径。
func (e *Engine) CheckAIReadPath(target, p string) error {
	if isFerryManagedEnvPath(p) {
		return errors.New("此文件是 Ferry 管理的凭据环境变量文件，不能通过 AI 读取")
	}
	if reason := ai.SensitiveRemotePath(p); reason != "" {
		return errors.New(reason)
	}
	var resolved string
	err := e.withReadClient(target, func(c *remote.FileClient, _ *session) error {
		r, err := c.ResolveTarget(p)
		if err != nil {
			return err
		}
		resolved = r
		return nil
	})
	if err != nil {
		// 仅明确不存在或权限不足留给后续 PreviewFile/Download 返回一致错误；软链环路、瞬时 SFTP 故障等一律 fail-closed。
		var perm remote.FilePermissionError
		var access *fileAccessError
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) || errors.As(err, &perm) || errors.As(err, &access) {
			return nil
		}
		return err
	}
	if isFerryManagedEnvPath(resolved) {
		return fmt.Errorf("此文件是 Ferry 管理的凭据环境变量文件，不能通过 AI 读取（路径指向 %s）", resolved)
	}
	if reason := ai.SensitiveRemotePath(resolved); reason != "" {
		return fmt.Errorf("%s（路径指向 %s）", reason, resolved)
	}
	return nil
}

// PreviewFile 查看文本文件（带权限元数据探测，供桌面端判断是否可在线编辑），不在服务器上安装 agent。
func (e *Engine) PreviewFile(target, p string) (*remote.FilePreview, error) {
	var out *remote.FilePreview
	err := e.withReadClient(target, func(c *remote.FileClient, _ *session) error {
		var err error
		out, err = c.PreviewEdit(e.ctx(), p)
		return err
	})
	return out, err
}

// PreviewFileTail 查看大文件末尾最多 1 MiB（未超过上限时与 PreviewFile 一致）。
func (e *Engine) PreviewFileTail(target, p string) (*remote.FilePreview, error) {
	var out *remote.FilePreview
	err := e.withReadClient(target, func(c *remote.FileClient, _ *session) error {
		var err error
		out, err = c.PreviewEditTail(e.ctx(), p)
		return err
	})
	return out, err
}

// PreviewFileReadOnly 纯只读预览文本文件（跳过 /usr/bin/python3 元数据探测，降低 MCP/只读预览延迟）。
func (e *Engine) PreviewFileReadOnly(target, p string) (*remote.FilePreview, error) {
	var out *remote.FilePreview
	err := e.withReadClient(target, func(c *remote.FileClient, _ *session) error {
		var err error
		out, err = c.PreviewFile(e.ctx(), p)
		return err
	})
	return out, err
}

// PreviewFileReadOnlyTail 纯只读预览文本文件末尾最多 1 MiB。
func (e *Engine) PreviewFileReadOnlyTail(target, p string) (*remote.FilePreview, error) {
	var out *remote.FilePreview
	err := e.withReadClient(target, func(c *remote.FileClient, _ *session) error {
		var err error
		out, err = c.PreviewFileTail(e.ctx(), p)
		return err
	})
	return out, err
}

// FileSize 按需统计文件或目录大小；连接管理与文件浏览相同，不安装 agent。
func (e *Engine) FileSize(target, p string) (*remote.FileSize, error) {
	var out *remote.FileSize
	err := e.withReadClient(target, func(c *remote.FileClient, _ *session) error {
		var err error
		out, err = c.FileSize(e.ctx(), p)
		return err
	})
	return out, err
}

// SaveFile 保存完整文本，保留原编码、权限，拒绝覆盖已变化的版本。
func (e *Engine) SaveFile(target, p string, edit remote.FileEdit, sudoIfNeeded bool) (*remote.FilePreview, error) {
	ctx := e.ctx()
	var out *remote.FilePreview
	err := e.withChange(target, "file-save", p, fmt.Sprintf("%d 字节", len(edit.Content)), func(s *session, c *remote.FileClient) error {
		defer func() {
			if out != nil {
				out.Identity = s.fileIdentity
			}
		}()
		prepared, err := c.PrepareEdit(ctx, p, edit)
		if err == nil {
			out, err = c.CommitEdit(ctx, prepared)
		}
		var denied remote.FilePermissionError
		if !sudoIfNeeded || e.FileSudo || !s.canSudoFiles() || !errors.As(err, &denied) {
			return err
		}
		if ctx.Err() != nil {
			return remote.ErrCanceled
		}
		e.Rep.Step("文件写入权限不足，正在以 sudo 保存")
		if prepared != nil {
			s.fileIdentity = "sudo:root"
			elevated := s.c.Files()
			elevated.FileCommands(s.runPriv)
			out, err = elevated.CommitEdit(ctx, prepared)
			return err
		}
		elevated, releaseFiles, err := s.fileClient(true)
		if err != nil {
			return err
		}
		var saveErr error
		defer func() { releaseFiles(saveErr != nil && !isBenignFileErr(saveErr)) }()
		// SaveFile only returns a permission error before committing the replacement.
		// Reuse the original edit so the elevated attempt also checks its revision.
		out, saveErr = elevated.SaveEdit(ctx, p, edit)
		return saveErr
	})
	return out, err
}

// MakeDir 新建文件夹。
func (e *Engine) MakeDir(target, p string) error {
	return e.MakeDirFor(target, p, "")
}

func (e *Engine) MakeDirFor(target, p, owner string) error {
	return e.withChange(target, "file-mkdir", p, "", func(s *session, c *remote.FileClient) error {
		if owner != "" {
			if !e.FileSudo && s.t.User != "root" {
				return errors.New("请先切换到 sudo，再指定新目录属主")
			}
			user := s.t.User
			switch owner {
			case "login":
			case "run-as":
				user = s.t.RunAs
			default:
				return errors.New("目录属主只能选择 login 或 run-as")
			}
			if user == "" {
				return errors.New("这个目标未设置默认运行用户")
			}
			var ids []string
			q := shQuote(user)
			res, err := s.c.RunContext(e.ctx(), "id -u -- "+q+" && id -g -- "+q, nil, func(line string) { ids = append(ids, line) })
			if err != nil {
				return err
			}
			if res.Code != 0 || len(ids) != 2 {
				return fmt.Errorf("无法读取服务器用户 %s 的 UID/GID：%s", user, strings.TrimSpace(res.Stderr))
			}
			uid, uidErr := strconv.Atoi(ids[0])
			gid, gidErr := strconv.Atoi(ids[1])
			if uidErr != nil || gidErr != nil || uid < 0 || gid < 0 {
				return errors.New("服务器返回了无效的 UID/GID")
			}
			return c.MkdirOwned(p, uid, gid)
		}
		err := c.Mkdir(p)
		if e.FileSudo || !errors.Is(err, os.ErrPermission) || !s.canSudoFiles() || p == "" || strings.ContainsRune(p, 0) {
			return err
		}
		remotePath := p
		if !path.IsAbs(p) {
			home, err := c.Home()
			if err != nil {
				return err
			}
			remotePath = strings.TrimRight(home, "/") + "/" + p
		}
		elevated, releaseFiles, err := s.fileClient(true)
		if err != nil {
			return err
		}
		mkErr := elevated.Mkdir(remotePath)
		releaseFiles(mkErr != nil && !isBenignFileErr(mkErr))
		return mkErr
	})
}

type FileAccess struct {
	Identity    string `json:"identity"`
	Exists      bool   `json:"exists"`
	Read        bool   `json:"read"`
	Write       bool   `json:"write"`
	Execute     bool   `json:"execute"`
	ParentWrite *bool  `json:"parentWrite,omitempty"`
}

func (e *Engine) FileAccess(target, p string) (FileAccess, error) {
	var out FileAccess
	if !path.IsAbs(p) || strings.ContainsRune(p, 0) {
		return out, errors.New("检查权限需要服务器上的绝对路径")
	}
	script := "p=" + shQuote(p) + `; for flag in e r w x; do if test "-$flag" "$p"; then printf '%s\n' "$flag"; fi; done
if test -f "$p" && resolved=$(readlink -f -- "$p"); then
  parent=${resolved%/*}
  if test -w "${parent:-/}" && test -x "${parent:-/}"; then echo parent-yes; else echo parent-no; fi
fi`
	err := e.withConn(target, func(s *session) error {
		out = FileAccess{Identity: s.t.User}
		run := s.c.RunContext
		if e.FileSudo && s.t.User != "root" {
			if !s.canSudoFiles() {
				return errors.New("此目标未启用文件提权")
			}
			out.Identity = "sudo:root"
			run = s.runPriv
		}
		var checks []string
		res, err := run(e.ctx(), "sh -c "+shQuote(script), nil, func(line string) { checks = append(checks, line) })
		if err != nil {
			return err
		}
		if res.Code != 0 {
			return fmt.Errorf("检查服务器文件权限失败：%s", strings.TrimSpace(res.Stderr))
		}
		for _, check := range checks {
			switch check {
			case "e":
				out.Exists = true
			case "r":
				out.Read = true
			case "w":
				out.Write = true
			case "x":
				out.Execute = true
			case "parent-yes", "parent-no":
				writable := check == "parent-yes"
				out.ParentWrite = &writable
			}
		}
		return nil
	})
	return out, err
}

// RenameFile 改名或移动。
func (e *Engine) RenameFile(target, from, to string) error {
	return e.withChange(target, "file-rename", from, "改成 "+to, func(_ *session, c *remote.FileClient) error { return c.Rename(from, to) })
}

// CreateFile 创建空文件（不覆盖已有文件）。
func (e *Engine) CreateFile(target, p string) error {
	if p == "" || strings.ContainsRune(p, 0) {
		return errors.New("请提供有效的文件路径")
	}
	return e.withChange(target, "file-create", p, "", func(_ *session, c *remote.FileClient) error {
		return c.CreateFile(p)
	})
}

// MoveFiles 将一个或多个远程文件/目录移动到目标目录 dstDir 下，拒绝同名覆盖或移入自身子目录。
func (e *Engine) startFileOpProbe(s *session) func() {
	probeAfter, probeTimeout := fileOpProbeAfter, fileOpProbeTimeout
	if probeAfter <= 0 || s == nil || s.c == nil {
		return func() {}
	}
	watchDone := make(chan struct{})
	ctx := e.ctx()
	safe.Go("文件会话探活", func() {
		tk := time.NewTicker(probeAfter)
		defer tk.Stop()
		for {
			select {
			case <-watchDone:
				return
			case <-ctx.Done():
				return
			case <-tk.C:
				if !s.c.Alive() {
					return
				}
				if s.c.OKWithin(probeAfter) {
					continue
				}
				perr := s.c.PingContext(ctx, probeTimeout)
				if perr != nil && !errors.Is(perr, remote.ErrSlow) && !errors.Is(perr, remote.ErrCanceled) {
					return
				}
			}
		}
	})
	return func() { close(watchDone) }
}

func (e *Engine) MoveFiles(target string, sources []string, dstDir string) error {
	if len(sources) == 0 || dstDir == "" || strings.ContainsRune(dstDir, 0) {
		return errors.New("请指定要移动的项目和目标目录")
	}
	dstDir = path.Clean(dstDir)
	for _, src := range sources {
		if src == "" || strings.ContainsRune(src, 0) {
			return errors.New("源路径无效")
		}
		clean := path.Clean(src)
		if clean == "/" {
			return errors.New("不能移动根目录")
		}
		if dstDir == clean || strings.HasPrefix(dstDir, clean+"/") {
			return fmt.Errorf("不能把 %s 移动到它自身或子目录中", clean)
		}
		if path.Dir(clean) == dstDir {
			return fmt.Errorf("%s 已经在目标目录中", path.Base(clean))
		}
	}
	return e.withChange(target, "file-move", strings.Join(sources, "、"), "移到 "+dstDir, func(_ *session, c *remote.FileClient) error {
		dsts := make([]string, len(sources))
		for i, src := range sources {
			dsts[i] = path.Join(dstDir, path.Base(path.Clean(src)))
		}
		exist, err := c.ExistsRemote(e.ctx(), dsts)
		if err != nil {
			return err
		}
		if len(exist) > 0 {
			return fmt.Errorf("目标目录已存在：%s", strings.Join(baseNames(exist), "、"))
		}
		for i, src := range sources {
			if e.ctx().Err() != nil {
				return remote.ErrCanceled
			}
			if err := c.RenameContext(e.ctx(), path.Clean(src), dsts[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// parseOctalMode 将 3~4 位八进制权限字符串（如 644、0755、4755）转换为 Go os.FileMode。
func parseOctalMode(raw string) (os.FileMode, string, error) {
	s := strings.TrimSpace(raw)
	if len(s) < 3 || len(s) > 4 {
		return 0, "", errors.New("权限必须是 3~4 位八进制数字（如 644、755、0750）")
	}
	for _, ch := range s {
		if ch < '0' || ch > '7' {
			return 0, "", errors.New("权限必须是 3~4 位八进制数字（0-7）")
		}
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil || v > 0o7777 {
		return 0, "", errors.New("无效的八进制权限值")
	}
	mode := os.FileMode(v & 0o777)
	if v&0o4000 != 0 {
		mode |= os.ModeSetuid
	}
	if v&0o2000 != 0 {
		mode |= os.ModeSetgid
	}
	if v&0o1000 != 0 {
		mode |= os.ModeSticky
	}
	if v > 0o777 {
		return mode, fmt.Sprintf("%04o", v), nil
	}
	return mode, fmt.Sprintf("%03o", v), nil
}

// ChmodFiles 修改一个或多个远程路径的权限。
func (e *Engine) ChmodFiles(target, modeStr string, paths []string) error {
	if len(paths) == 0 {
		return errors.New("请指定要修改权限的路径")
	}
	mode, label, err := parseOctalMode(modeStr)
	if err != nil {
		return err
	}
	for _, p := range paths {
		if p == "" || strings.ContainsRune(p, 0) {
			return errors.New("路径无效")
		}
	}
	return e.withChange(target, "file-chmod", strings.Join(paths, "、"), "权限改为 "+label, func(_ *session, c *remote.FileClient) error {
		var firstErr error
		var errMu sync.Mutex
		ctx := e.ctx()
		sem := make(chan struct{}, min(len(paths), 12))
		var wg sync.WaitGroup
		for _, p := range paths {
			if ctx.Err() != nil {
				break
			}
			errMu.Lock()
			failed := firstErr != nil
			errMu.Unlock()
			if failed {
				break
			}
			sem <- struct{}{}
			wg.Add(1)
			go func(targetPath string) {
				defer wg.Done()
				defer func() { <-sem }()
				if ctx.Err() != nil {
					return
				}
				if err := c.ChmodContext(ctx, targetPath, mode); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
				}
			}(p)
		}
		wg.Wait()
		if ctx.Err() != nil {
			return remote.ErrCanceled
		}
		return firstErr
	})
}

// CompressFiles packs files in the same directory into a new ZIP.
func (e *Engine) CompressFiles(target string, sources []string, destination string) error {
	return e.withChange(target, "file-compress", destination, strings.Join(baseNames(sources), "、"), func(_ *session, c *remote.FileClient) error {
		return c.CompressFilesProgress(e.ctx(), sources, destination, e.Rep.Progress)
	})
}

// ExtractArchive writes the contents of an archive into a new directory.
func (e *Engine) ExtractArchive(target, source, destination string) error {
	return e.withChange(target, "file-extract", source, destination, func(_ *session, c *remote.FileClient) error {
		return c.ExtractArchiveProgress(e.ctx(), source, destination, e.Rep.Progress)
	})
}

// buildSudoRemoveScript 构造单次提权删除脚本：逐项校验存在性并用索引回传结果，
// 既保持单次 SSH 往返删除深层目录的性能，又保留对不存在项/部分失败项的精确报错语义。
func buildSudoRemoveScript(quoted []string) string {
	return "i=0; rc=0; for p in " + strings.Join(quoted, " ") + `; do ` +
		`if [ ! -e "$p" ] && [ ! -L "$p" ]; then printf 'FERRY_RM_MISS %d\n' "$i"; rc=1; ` +
		`elif rm -rf -- "$p"; then printf 'FERRY_RM_OK %d\n' "$i"; ` +
		`else printf 'FERRY_RM_FAIL %d\n' "$i"; rc=1; fi; ` +
		`i=$((i+1)); done; exit $rc`
}

func parseSudoRemoveLine(line string) (kind string, idx int, ok bool) {
	for _, prefix := range []string{"FERRY_RM_OK ", "FERRY_RM_MISS ", "FERRY_RM_FAIL "} {
		if rest, found := strings.CutPrefix(strings.TrimSpace(line), prefix); found {
			n, err := strconv.Atoi(strings.TrimSpace(rest))
			if err == nil && n >= 0 {
				return strings.TrimSpace(prefix), n, true
			}
		}
	}
	return "", 0, false
}

func hasDotDotPathSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func sanitizeRemovePaths(paths []string) ([]string, error) {
	cleaned := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			return nil, fmt.Errorf("不能删除根目录")
		}
		if strings.ContainsRune(p, 0) {
			return nil, fmt.Errorf("删除路径包含非法字符")
		}
		clean := path.Clean(p)
		if clean == "/" || clean == "." {
			return nil, fmt.Errorf("不能删除根目录")
		}
		if hasDotDotPathSegment(p) || clean == ".." {
			return nil, errors.New("删除路径不能包含上级目录引用（..）")
		}
		cleaned = append(cleaned, clean)
	}
	return cleaned, nil
}

// RemoveFiles 删除文件或整个目录。
func (e *Engine) RemoveFiles(target string, paths []string) error {
	cleaned, err := sanitizeRemovePaths(paths)
	if err != nil {
		return err
	}
	quoted := make([]string, 0, len(cleaned))
	for _, p := range cleaned {
		quoted = append(quoted, shQuote(p))
	}
	return e.withChange(target, "file-remove", strings.Join(cleaned, "、"), "", func(s *session, c *remote.FileClient) error {
		if e.FileSudo {
			// 提权删除优先走单条提权脚本逐项校验 + rm -rf，避免数百文件目录经 SFTP 逐项删除耗时过久，
			// 同时精确识别不存在或失败的条目；若 sudoers 仅授权 sftp-server 导致脚本未执行，则回退 SFTP。
			var completed []string
			var failures []error
			var failedPaths []string
			seen := 0
			script := buildSudoRemoveScript(quoted)
			res, runErr := s.runPriv(e.ctx(), "sh -c "+shQuote(script), nil, func(line string) {
				kind, idx, ok := parseSudoRemoveLine(line)
				if !ok || idx >= len(cleaned) {
					return
				}
				seen++
				switch kind {
				case "FERRY_RM_OK":
					completed = append(completed, cleaned[idx])
				case "FERRY_RM_MISS":
					failures = append(failures, fmt.Errorf("删除 %s 失败：%w", cleaned[idx], os.ErrNotExist))
				case "FERRY_RM_FAIL":
					failedPaths = append(failedPaths, cleaned[idx])
				}
			})
			if runErr == nil && res.Code == 0 && seen == len(cleaned) && len(failures) == 0 && len(failedPaths) == 0 {
				return nil
			}
			if seen > 0 {
				// 脚本已执行：对 rm 失败的项再尝试经 SFTP 获取明确错误（或兜底带 stderr 报错）
				for _, fp := range failedPaths {
					if e.ctx().Err() != nil {
						failures = append(failures, remote.ErrCanceled)
						break
					}
					if err := c.RemoveAllContext(e.ctx(), fp); err != nil {
						failures = append(failures, err)
					} else {
						completed = append(completed, fp)
					}
				}
				if len(failures) == 0 && len(completed) < len(cleaned) {
					if runErr != nil {
						failures = append(failures, runErr)
					} else if msg := strings.TrimSpace(res.Stderr); msg != "" {
						failures = append(failures, errors.New(msg))
					} else {
						failures = append(failures, fmt.Errorf("删除失败（退出码 %d）", res.Code))
					}
				}
				if len(failures) > 0 && len(completed) > 0 {
					return fmt.Errorf("已删除 %s，其他项处理失败：%w", strings.Join(completed, "、"), errors.Join(failures...))
				}
				return errors.Join(failures...)
			}
			// sudoers 不允许执行 shell 命令时，完整回退到提权 SFTP 逐项删除
			for _, p := range cleaned {
				if e.ctx().Err() != nil {
					failures = append(failures, remote.ErrCanceled)
					break
				}
				if err := c.RemoveAllContext(e.ctx(), p); err != nil {
					failures = append(failures, err)
				} else {
					completed = append(completed, p)
				}
			}
			if len(failures) > 0 && len(completed) > 0 {
				return fmt.Errorf("已删除 %s，其他项处理失败：%w", strings.Join(completed, "、"), errors.Join(failures...))
			}
			return errors.Join(failures...)
		}
		// 先用一条 rm -rf 删（支持 ctx 取消）：SFTP 每个文件、目录都要一次往返，几百个文件的文件夹经过隧道要好几分钟
		if res, err := s.c.RunContext(e.ctx(), "rm -rf -- "+strings.Join(quoted, " "), nil, nil); err == nil && res.Code == 0 {
			return nil
		} else if e.ctx().Err() != nil {
			return remote.ErrCanceled
		}
		// 没删干净（没权限），或这个账号不能执行命令（只开了 SFTP）：用 SFTP 删剩下的，出错时说清楚是哪个
		left, err := c.ExistsRemote(e.ctx(), cleaned)
		if err != nil {
			return err
		}
		for _, p := range left {
			if e.ctx().Err() != nil {
				return remote.ErrCanceled
			}
			if err := c.RemoveAllContext(e.ctx(), p); err != nil {
				return err
			}
		}
		return nil
	})
}

// Upload 把本机的文件、文件夹传到远程目录 dir；overwrite 为 false 时同名的先报出来（ExistsError）。
func (e *Engine) Upload(target string, locals []string, dir string, overwrite bool) error {
	if err := remote.CheckUploadNames(locals); err != nil {
		return err
	}
	var names []string
	seenDest := map[string]bool{}
	checkAppSecretDst := func(dst string) error {
		if proto.IsAppSecretsPath(dst) {
			return fmt.Errorf("此文件由 Ferry 管理（%s），禁止通过文件上传覆盖，请在应用详情中更新密钥", dst)
		}
		return nil
	}
	checkTreeAppSecrets := func(localDir, remoteRoot string) error {
		return filepath.WalkDir(localDir, func(cur string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if cur == localDir || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			rel, rerr := filepath.Rel(localDir, cur)
			if rerr != nil {
				return rerr
			}
			return checkAppSecretDst(path.Join(remoteRoot, filepath.ToSlash(rel)))
		})
	}
	addDest := func(name string) error {
		dst := path.Join(dir, name)
		if err := checkAppSecretDst(dst); err != nil {
			return err
		}
		if seenDest[dst] {
			return fmt.Errorf("本批上传有多个同名项 %q，请改名或分开上传", name)
		}
		seenDest[dst] = true
		names = append(names, dst)
		return nil
	}
	for _, l := range locals {
		clean := filepath.Clean(l)
		if clean == "." {
			if _, err := os.Stat(clean); err != nil {
				return fmt.Errorf("本机没有 %s", l)
			}
			ents, rerr := os.ReadDir(clean)
			if rerr != nil {
				return rerr
			}
			for _, ent := range ents {
				if !ent.IsDir() && !ent.Type().IsRegular() {
					continue
				}
				if err := addDest(ent.Name()); err != nil {
					return err
				}
				if ent.IsDir() {
					if err := checkTreeAppSecrets(filepath.Join(clean, ent.Name()), path.Join(dir, ent.Name())); err != nil {
						return err
					}
				}
			}
			continue
		}
		fi, err := os.Lstat(l)
		if err != nil {
			return fmt.Errorf("本机没有 %s", l)
		}
		if !fi.IsDir() && !fi.Mode().IsRegular() {
			continue
		}
		base := filepath.Base(clean)
		if err := addDest(base); err != nil {
			return err
		}
		if fi.IsDir() {
			if err := checkTreeAppSecrets(clean, path.Join(dir, base)); err != nil {
				return err
			}
		}
	}
	var size int64 = -1
	detail := func() string {
		txt := uploadDetail(locals, overwrite)
		if size >= 0 {
			txt += "，共 " + humanBytes(size)
		}
		return txt
	}
	return e.withChangeDetail(target, "file-upload", dir, detail, func(_ *session, c *remote.FileClient) error {
		if !overwrite && len(names) > 0 {
			exist, err := c.ExistsRemote(e.ctx(), names)
			if err != nil {
				return err
			}
			if len(exist) > 0 {
				return &ExistsError{Names: baseNames(exist)}
			}
		}
		return c.UploadTree(e.ctx(), locals, dir, overwrite, func(file string, done, total int64) {
			if total > 0 || strings.HasPrefix(file, "扫描完成") {
				size = total
			}
			e.Rep.Progress(file, done, total)
		})
	})
}

// Download 把远程的文件、目录下载到本机目录 dir；overwrite 为 false 时同名的先报出来（ExistsError）。
func (e *Engine) Download(target string, remotes []string, dir string, overwrite bool) error {
	_, err := e.DownloadWithOptions(target, remotes, dir, remote.DownloadOptions{Overwrite: overwrite})
	return err
}

// DownloadWithOptions 由同一次远端枚举决定预检、确认及最终保存名，包括目录和文件的重名规则。
func (e *Engine) DownloadWithOptions(target string, remotes []string, dir string, opts remote.DownloadOptions) ([]remote.DownloadMapping, error) {
	if opts.Overwrite && opts.SkipExisting {
		return nil, errors.New("跳过已有项与覆盖不能同时选择")
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("本机没有文件夹 %s", dir)
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	var mappings []remote.DownloadMapping
	err = e.withClient(target, func(c *remote.FileClient, _ *session) error {
		var err error
		mappings, err = c.DownloadTreeWithOptions(e.ctx(), remotes, dir, opts, e.Rep.Progress)
		var conflict *remote.DownloadConflict
		if errors.As(err, &conflict) {
			return &ExistsError{Names: conflict.Names}
		}
		return err
	})
	return mappings, err
}

// NewDownloadDir 由创建目录这一步独占名称，避免多个 AI/MCP 请求在同一秒共用目录。
func NewDownloadDir(base string) (string, error) {
	if err := os.MkdirAll(base, 0700); err != nil {
		return "", err
	}
	stamp := time.Now().Format("20060102-150405")
	for i := 1; ; i++ {
		name := stamp
		if i > 1 {
			name = fmt.Sprintf("%s-%d", stamp, i)
		}
		dir := filepath.Join(base, name)
		err := os.Mkdir(dir, 0700)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		return dir, nil
	}
}

func baseNames(ps []string) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = path.Base(p)
	}
	return out
}

// uploadDetail 审计里记传了哪些（本机的文件名、总大小），不记内容。
func uploadDetail(locals []string, overwrite bool) string {
	var names []string
	for _, l := range locals {
		names = append(names, filepath.Base(l))
	}
	d := fmt.Sprintf("%s，共 %d 项", strings.Join(names, "、"), len(names))
	if overwrite {
		d += "，覆盖同名的"
	}
	return d
}

// FileSearchMatch 远端目录搜索的一条结果（按文件名或内容 grep）。
type FileSearchMatch struct {
	Path    string `json:"path"`
	Dir     bool   `json:"dir,omitempty"`
	Line    int    `json:"line,omitempty"`
	Preview string `json:"preview,omitempty"`
}

// FileSearchResult 远端文件搜索结果。
type FileSearchResult struct {
	Dir       string            `json:"dir"`
	Mode      string            `json:"mode"` // name | content
	Query     string            `json:"query"`
	Matches   []FileSearchMatch `json:"matches"`
	Truncated bool              `json:"truncated,omitempty"`
	Identity  string            `json:"identity"`
}

// buildFileSearchScript 安全构造参数化 find / grep 搜索命令（拒绝注入与逃逸，跳过 .git/node_modules/.venv）。
func buildFileSearchScript(dir, query, mode string, maxDepth, maxResults int) (string, error) {
	if !path.IsAbs(dir) || strings.ContainsRune(dir, 0) {
		return "", errors.New("搜索目录必须是服务器上的绝对路径")
	}
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 256 || strings.ContainsAny(query, "\x00\r\n") {
		return "", errors.New("请输入有效的搜索关键词（不超过 256 字符且不含换行）")
	}
	if mode == "" {
		mode = "name"
	}
	if mode != "name" && mode != "content" {
		return "", fmt.Errorf("搜索模式只能是 name 或 content（当前 %q）", mode)
	}
	if maxDepth <= 0 {
		maxDepth = 6
	}
	if maxDepth > 12 {
		maxDepth = 12
	}
	if maxResults <= 0 {
		maxResults = 100
	}
	if maxResults > 200 {
		maxResults = 200
	}
	limit := maxResults + 1
	if mode == "name" {
		pattern := query
		if !strings.ContainsAny(pattern, "*?") {
			pattern = "*" + pattern + "*"
		}
		// GNU find 支持 -printf '%y\t%p\n' 区分目录与文件；BusyBox 等精简 find 自动回退 -print；
		// 远端同样包裹 timeout（若存在）防止客户端取消或超时后 find 仍在服务器上空转。
		script := fmt.Sprintf(
			`d=%s; q=%s; t=""; command -v timeout >/dev/null 2>&1 && t="timeout -k 5s 15s"; if find /dev/null -maxdepth 0 -printf '' 2>/dev/null; then $t find "$d" -maxdepth %d \( -name .git -o -name node_modules -o -name .venv \) -prune -o -iname "$q" -printf '%%y\t%%p\n' 2>/dev/null; else $t find "$d" -maxdepth %d \( -name .git -o -name node_modules -o -name .venv \) -prune -o -iname "$q" -print 2>/dev/null; fi | head -n %d`,
			shQuote(dir), shQuote(pattern), maxDepth, maxDepth, limit,
		)
		return script, nil
	}
	// 内容搜索：固定字符串 -F + -e <query> 彻底防止连字符参数注入与正则 ReDoS；远端包裹 timeout 防泄露失控 grep。
	script := fmt.Sprintf(
		`t=""; command -v timeout >/dev/null 2>&1 && t="timeout -k 5s 15s"; $t grep -rnIF --max-count=5 --exclude-dir=.git --exclude-dir=node_modules --exclude-dir=.venv -e %s -- %s 2>/dev/null | head -n %d`,
		shQuote(query), shQuote(dir), limit,
	)
	return script, nil
}

func parseFileSearchOutput(dir, mode string, lines []string, maxResults int) ([]FileSearchMatch, bool) {
	if maxResults <= 0 {
		maxResults = 100
	}
	truncated := len(lines) > maxResults
	if truncated {
		lines = lines[:maxResults]
	}
	out := make([]FileSearchMatch, 0, len(lines))
	cleanDir := path.Clean(dir)
	for _, raw := range lines {
		if raw == "" {
			continue
		}
		if mode == "name" {
			if len(raw) > 2 && raw[1] == '\t' {
				kind := raw[0]
				p := raw[2:]
				if path.Clean(p) == cleanDir {
					continue
				}
				out = append(out, FileSearchMatch{Path: p, Dir: kind == 'd'})
				continue
			}
			if path.Clean(raw) == cleanDir {
				continue
			}
			out = append(out, FileSearchMatch{Path: raw})
			continue
		}
		// grep -rnIF 输出：/path/to/file:123:line text
		idx1 := strings.IndexByte(raw, ':')
		if idx1 <= 0 {
			continue
		}
		rest := raw[idx1+1:]
		idx2 := strings.IndexByte(rest, ':')
		if idx2 <= 0 {
			continue
		}
		ln, err := strconv.Atoi(rest[:idx2])
		if err != nil || ln <= 0 {
			continue
		}
		preview := strings.TrimSpace(rest[idx2+1:])
		if len(preview) > 240 {
			preview = preview[:240] + "…"
		}
		out = append(out, FileSearchMatch{Path: raw[:idx1], Line: ln, Preview: preview})
	}
	return out, truncated
}

// SearchFiles 在服务器指定目录下递归搜索文件名或文件内容，受限深、结果数上限和 15 秒超时保护。
func (e *Engine) SearchFiles(target, dir, query, mode string, maxDepth, maxResults int) (*FileSearchResult, error) {
	if mode == "" {
		mode = "name"
	}
	if maxResults <= 0 {
		maxResults = 100
	}
	if maxResults > 200 {
		maxResults = 200
	}
	script, err := buildFileSearchScript(dir, query, mode, maxDepth, maxResults)
	if err != nil {
		return nil, err
	}
	var out *FileSearchResult
	err = e.withConn(target, func(s *session) error {
		identity := s.t.User
		run := s.c.RunContext
		if e.FileSudo && s.t.User != "root" {
			if !s.canSudoFiles() {
				return errors.New("此目标未启用文件提权")
			}
			identity = "sudo:root"
			run = s.runPriv
		}
		ctx, cancel := context.WithTimeout(e.ctx(), 15*time.Second)
		defer cancel()
		var lines []string
		_, err := run(ctx, "sh -c "+shQuote(script), nil, func(line string) {
			lines = append(lines, line)
		})
		if e.ctx().Err() != nil {
			return remote.ErrCanceled
		}
		if err != nil && len(lines) == 0 {
			if ctx.Err() == context.DeadlineExceeded && s.c.Alive() {
				return errors.New("搜索超时（目录过大，请缩小搜索范围或关键词）")
			}
			return err
		}
		matches, truncated := parseFileSearchOutput(dir, mode, lines, maxResults)
		if ctx.Err() == context.DeadlineExceeded {
			truncated = true
		}
		out = &FileSearchResult{
			Dir:       path.Clean(dir),
			Mode:      mode,
			Query:     strings.TrimSpace(query),
			Matches:   matches,
			Truncated: truncated,
			Identity:  identity,
		}
		return nil
	})
	return out, err
}
