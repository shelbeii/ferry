package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
)

// BackupOptions 指定备份项、文件及恢复或补传决策所需的确认信息。
type BackupOptions struct {
	Name         string
	File         string
	Identity     string `json:"-"` // 仅在本机解密，禁止序列化到任务或请求。
	Force        bool   // restore：恢复前备份现在的数据失败了也照样恢复
	IncludeFiles bool   // status：同时返回所有备份文件列表
	ExpectedSHA  string
	RestoreID    string
	RetryPolicy  string
	ConfirmLocal string
}

// Backup 数据备份：status 查看、on 打开（之后服务器上按时备份）、off 关闭、run 现在备份、list 列出备份文件、
// verify 校验备份完整性、retry-upload 补传失败的异地备份、keep-local 放弃一份补传、
// restore 恢复（先自动备份一份现在的）、delete 删掉一份、remote 列出传到异地的、fetch 把异地的一份取回服务器。
func (e *Engine) Backup(target, action string, o BackupOptions) (proto.BackupStatus, error) {
	var out proto.BackupStatus
	t, err := e.File.Target(target)
	if err != nil {
		return out, err
	}
	if what, mutating := map[string]string{
		"restore":    "恢复备份",
		"delete":     "删除备份",
		"keep-local": "放弃异地补传",
		"run":        "执行备份",
		"on":         "开启定时备份",
		"off":        "关闭定时备份",
	}[action]; mutating {
		if err := e.checkDeployer(t, what); err != nil {
			return out, err
		}
	} else if action == "retry-upload" && o.RetryPolicy != "" {
		if err := e.checkDeployer(t, "批准异地备份策略迁移"); err != nil {
			return out, err
		}
	}
	items, err := e.backupItems(t)
	if err != nil {
		return out, err
	}
	spec := proto.BackupSpec{RetryPolicy: o.RetryPolicy, ConfirmLocal: o.ConfirmLocal, Action: action, Project: e.File.Project, Target: t.Name, Host: t.Host, Items: items, Name: o.Name, File: o.File, Force: o.Force && o.RestoreID != "", ExpectedSHA: o.ExpectedSHA, RestoreID: o.RestoreID, IncludeFiles: o.IncludeFiles}
	id, err := e.backupIdentity(&spec, o.Identity)
	if err != nil {
		return out, err
	}
	err = e.withSession(target, []string{}, func(s *session, _ []proto.AppSpec) error {
		if (action == "restore" || action == "delete" || action == "keep-local" || (action == "retry-upload" && o.RetryPolicy != "")) && !e.Yes {
			prompt := fmt.Sprintf("删掉 %s 上的备份 %s？", t.Name, o.File)
			if action == "keep-local" {
				prompt = fmt.Sprintf("确认不再补传 %s 上的 %s/%s？未确认异地送达，现有本地文件将按保留策略轮换，可能被删除。", t.Name, o.Name, o.File)
			}
			if action == "retry-upload" {
				prompt = fmt.Sprintf("确认批准 %s 上的待补传备份迁移到新的异地策略并继续补传？", t.Name)
			}
			if action == "restore" {
				prompt = fmt.Sprintf("用 %s 恢复 %s@%s？现在的数据会被换成备份里的（恢复前会先自动备份一份现在的）", o.File, o.Name, t.Name)
				if o.Force {
					prompt = fmt.Sprintf("强制用 %s 恢复 %s@%s？即使恢复前快照失败也会覆盖现有数据，可能无法找回。", o.File, o.Name, t.Name)
				}
			}
			prod := []string{}
			if t.Production {
				prod = append(prod, t.Name)
			}
			if !e.confirmProduction(prompt, prod) {
				return ErrCanceled
			}
		}
		req := &proto.Request{Backup: &spec}
		if id != nil {
			return s.fetchEncryptedBackup(req, id, &out)
		}
		run := func() error {
			r, err := s.call("backup", req)
			if err != nil {
				return err
			}
			return decodeBackupResult(r, &out)
		}
		err := run()
		// 兼容 CLI 直接指定 --force。先按普通流程做快照，只有明确的快照失败才绑定同一份文件重试。
		f := out.RestoreFailure
		if err != nil && action == "restore" && o.Force && o.RestoreID == "" && f != nil && f.Code == "snapshot_failed" &&
			f.Target == t.Name && f.Item == o.Name && f.File == o.File && f.SHA256 != "" && f.RestoreID != "" {
			spec.Force, spec.ExpectedSHA, spec.RestoreID = true, f.SHA256, f.RestoreID
			out = proto.BackupStatus{}
			return run()
		}
		return err
	})
	return out, err
}

// 备份命令失败时仍需逐文件校验结果和快照失败凭据，不改变其他命令的解码约定。
func decodeBackupResult(r *proto.Result, out *proto.BackupStatus) error {
	if len(r.Data) > 0 {
		if err := json.Unmarshal(r.Data, out); err != nil {
			return fmt.Errorf("读取备份结果失败：%w", err)
		}
	}
	if r.RC != proto.CodeOK {
		return &AgentError{Cmd: "backup", RC: r.RC, Msg: r.Msg}
	}
	return nil
}

// backupItems 配置里在这个目标上的备份，变量已展开。
func (e *Engine) backupItems(t *config.Target) ([]proto.BackupItem, error) {
	out := []proto.BackupItem{}
	sc := &config.Scope{
		Builtins: map[string]string{"project": e.File.Project, "target": t.Name, "host": t.Host, "root": t.Root},
		Layers:   e.File.VarLayers(t.Vars),
	}
	for _, b := range e.File.Backups {
		if !b.AppliesTo(t.Name) {
			continue
		}
		it := proto.BackupItem{Name: b.Name, Kind: b.Kind(), OnCalendar: b.OnCalendar(), Keep: b.KeepN(), BeforeDeploy: b.BeforeDeploy}
		var errs []error
		ex := func(s string) string {
			v, err := sc.Expand(s)
			if err != nil {
				errs = append(errs, err)
			}
			return v
		}
		for _, db := range []*config.DBBackup{b.MySQL, b.Postgres} {
			if db != nil {
				it.Database, it.Host, it.Port, it.User, it.Container, it.Bin = ex(db.Database), ex(db.Host), db.Port, ex(db.User), ex(db.Container), ex(db.Bin)
			}
		}
		if rd := b.Redis; rd != nil {
			it.Host, it.Port, it.User, it.Container, it.Bin = ex(rd.Host), rd.Port, ex(rd.User), ex(rd.Container), ex(rd.Bin)
			if rd.DataDir != "" {
				it.DataDir = path.Clean(ex(rd.DataDir))
			}
		}
		if mg := b.MongoDB; mg != nil {
			it.Database, it.Host, it.Port, it.User, it.AuthSource, it.Container, it.Bin = ex(mg.Database), ex(mg.Host), mg.Port, ex(mg.User), ex(mg.AuthSource), ex(mg.Container), ex(mg.Bin)
		}
		if sq := b.SQLite; sq != nil {
			it.SQLitePath = path.Clean(ex(sq.Path))
			it.Bin = ex(sq.Bin)
		}
		for _, p := range b.Paths {
			it.Paths = append(it.Paths, path.Clean(ex(p)))
		}
		for _, p := range b.EnvFile {
			it.EnvFiles = append(it.EnvFiles, ex(p))
		}
		it.Command, it.Restore = ex(b.Command), ex(b.Restore)
		var rawUploadPrefix string
		if u := b.Upload; u != nil && u.S3 != nil {
			rawUploadPrefix = ex(u.S3.Prefix)
			keep := u.Keep
			if keep <= 0 {
				keep = b.KeepN()
			}
			var recipients []string
			for _, pk := range u.AllRecipients() {
				if v := strings.TrimSpace(ex(pk)); v != "" {
					recipients = append(recipients, v)
				}
			}
			it.Upload = &proto.BackupUpload{
				Endpoint:   ex(u.S3.Endpoint),
				Bucket:     ex(u.S3.Bucket),
				Region:     ex(u.S3.Region),
				Prefix:     rawUploadPrefix,
				PathStyle:  u.S3.PathStyle,
				Encrypt:    u.EncryptOn(),
				Recipients: recipients,
				AppendOnly: u.AppendOnly,
				Keep:       keep,
			}
		}
		if len(errs) > 0 {
			return nil, fmt.Errorf("backups.%s：%v", b.Name, errs[0])
		}
		at := "backups." + b.Name
		if it.Kind == "mysql" || it.Kind == "postgres" || it.Kind == "redis" || it.Kind == "mongodb" || it.Kind == "sqlite" {
			if err := config.CheckBackupDBFields(at, it.Kind, it.Database, it.Host, it.User, it.AuthSource, it.Container, it.Bin); err != nil {
				return nil, err
			}
		}
		if it.Kind == "redis" && it.DataDir != "" && (!path.IsAbs(it.DataDir) || it.DataDir == "/") {
			return nil, fmt.Errorf("%s：redis.dataDir 要写服务器上的绝对路径（当前 %q）", at, it.DataDir)
		}
		if it.Upload != nil {
			if err := config.CheckBackupUploadFields(at, it.Upload.Endpoint, it.Upload.Bucket, it.Upload.Region, it.Upload.Recipients, rawUploadPrefix); err != nil {
				return nil, err
			}
			prefix := config.NormalizeS3Prefix(rawUploadPrefix)
			if prefix == "" {
				prefix = config.NormalizeS3Prefix("ferry/" + e.File.Project + "/" + t.Name + "/")
			}
			it.Upload.Prefix = prefix
		}
		for _, p := range it.Paths {
			if !path.IsAbs(p) || p == "/" {
				return nil, fmt.Errorf("backups.%s：paths 要写服务器上的绝对路径，不能是 /（当前 %q）", b.Name, p)
			}
		}
		if it.Kind == "sqlite" && (!path.IsAbs(it.SQLitePath) || it.SQLitePath == "/") {
			return nil, fmt.Errorf("backups.%s：sqlite.path 要写服务器上的绝对路径（当前 %q）", b.Name, it.SQLitePath)
		}
		out = append(out, it)
	}
	return out, nil
}

// backupBefore 部署前：服务器上开着数据备份的话同步设置，执行 beforeDeploy 的备份；失败了不部署。
func (e *Engine) backupBefore(s *session) error {
	items, err := e.backupItems(s.t)
	if err != nil {
		return err
	}
	spec := proto.BackupSpec{Action: "before", Project: e.File.Project, Target: s.t.Name, Host: s.t.Host, Items: items}
	return s.callData("backup", &proto.Request{Backup: &spec}, nil)
}

// BackupDownload 把服务器上的一份备份下载到本机目录 dir，返回本机的文件。
func (e *Engine) BackupDownload(target, name, file, dir string) (string, error) {
	if !proto.ValidBackupFile(name, file) {
		return "", fmt.Errorf("不是 %s 的备份文件：%s", name, file)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("本机没有文件夹 %s", dir)
	}
	local := filepath.Join(dir, file)
	if _, err := os.Stat(local); err == nil {
		return "", fmt.Errorf("%s 已经有了", local)
	}
	err := e.withSession(target, []string{}, func(s *session, _ []proto.AppSpec) error {
		var st proto.BackupStatus
		spec := proto.BackupSpec{Action: "list", Project: e.File.Project, Target: s.t.Name, Name: name}
		if err := s.callData("backup", &proto.Request{Backup: &spec}, &st); err != nil {
			return err
		}
		var f *proto.BackupFile
		for i := range st.Files {
			if st.Files[i].Name == file {
				f = &st.Files[i]
			}
		}
		if f == nil {
			return fmt.Errorf("服务器上没有这份备份：%s", file)
		}
		if f.SHA256 == "" {
			e.Rep.Warn("服务器没有 %s 的原始摘要，下载只能核对大小", file)
		}
		return saveBackupDownloadContext(e.ctx(), local, *f, func(w io.Writer) error { return s.streamPriv("cat "+shQuote(f.Path), w, false, e.ctx().Done()) }, func(done, total int64) { e.Rep.Progress(file, done, total) })
	})
	if err != nil {
		return "", err
	}
	return local, nil
}

func saveBackupDownload(local string, f proto.BackupFile, stream func(io.Writer) error, report func(int64, int64)) error {
	return saveBackupDownloadContext(context.Background(), local, f, stream, report)
}

func saveBackupDownloadContext(ctx context.Context, local string, f proto.BackupFile, stream func(io.Writer) error, report func(int64, int64)) error {
	if ctx != nil && ctx.Err() != nil {
		return remote.ErrCanceled
	}
	w, err := os.CreateTemp(filepath.Dir(local), ".ferry-download-*.part")
	if err != nil {
		return err
	}
	defer os.Remove(w.Name())
	h := sha256.New()
	pw := &progressWriter{ctx: ctx, w: io.MultiWriter(w, h), total: f.Size, report: report}
	err = stream(pw)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return remote.ErrCanceled
		}
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return remote.ErrCanceled
	}
	if pw.done != f.Size {
		return fmt.Errorf("没下载完（%s / %s）", humanBytes(pw.done), humanBytes(f.Size))
	}
	if f.SHA256 != "" && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), f.SHA256) {
		return fmt.Errorf("下载的 %s 与服务器记录的 SHA-256 不符，未保存", f.Name)
	}
	return os.Link(w.Name(), local)
}

type progressWriter struct {
	ctx         context.Context
	w           io.Writer
	done, total int64
	last        int64
	report      func(done, total int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	if p.ctx != nil && p.ctx.Err() != nil {
		return 0, remote.ErrCanceled
	}
	n, err := p.w.Write(b)
	p.done += int64(n)
	if p.ctx != nil && p.ctx.Err() != nil {
		return n, remote.ErrCanceled
	}
	if p.done-p.last >= 1<<20 || p.done == p.total {
		p.last = p.done
		p.report(p.done, p.total)
	}
	return n, err
}
