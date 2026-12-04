package engine

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
)

// BackupOptions run / list / restore / delete / download / verify / retry-upload 时：哪一项、哪个文件。
type BackupOptions struct {
	Name         string
	File         string
	Identity     string // fetch 解密防勒索公钥加密备份时显式传入的 age 私钥（不传时自动读 FERRY_AGE_IDENTITY 或本机凭据库）
	Force        bool   // restore：恢复前备份现在的数据失败了也照样恢复
	IncludeFiles bool   // status：同时返回所有备份文件列表
}

// Backup 数据备份：status 查看、on 打开（之后服务器上按时备份）、off 关闭、run 现在备份、list 列出备份文件、
// verify 校验备份完整性、retry-upload 补传失败的异地备份、restore 恢复（先自动备份一份现在的）、delete 删掉一份、remote 列出传到异地的、fetch 把异地的一份取回服务器。
func (e *Engine) Backup(target, action string, o BackupOptions) (proto.BackupStatus, error) {
	var out proto.BackupStatus
	t, err := e.File.Target(target)
	if err != nil {
		return out, err
	}
	if what, mutating := map[string]string{
		"restore": "恢复备份",
		"delete":  "删除备份",
		"run":     "执行备份",
		"on":      "开启定时备份",
		"off":     "关闭定时备份",
	}[action]; mutating {
		if err := e.checkDeployer(t, what); err != nil {
			return out, err
		}
	}
	items, err := e.backupItems(t)
	if err != nil {
		return out, err
	}
	identity := strings.TrimSpace(o.Identity)
	if action == "fetch" && identity == "" {
		for _, it := range items {
			if it.Name == o.Name && it.Upload != nil && len(it.Upload.Recipients) > 0 {
				if id, idErr := e.teamReadIdentity(); idErr == nil {
					identity = id.String()
				}
				break
			}
		}
	}
	spec := proto.BackupSpec{Action: action, Project: e.File.Project, Target: t.Name, Host: t.Host, Items: items, Name: o.Name, File: o.File, Identity: identity, Force: o.Force, IncludeFiles: o.IncludeFiles}
	err = e.withSession(target, []string{}, func(s *session, _ []proto.AppSpec) error {
		if (action == "restore" || action == "delete") && !e.Yes {
			prompt := fmt.Sprintf("删掉 %s 上的备份 %s？", t.Name, o.File)
			if action == "restore" {
				prompt = fmt.Sprintf("用 %s 恢复 %s@%s？现在的数据会被换成备份里的（恢复前会先自动备份一份现在的）", o.File, o.Name, t.Name)
			}
			prod := []string{}
			if t.Production {
				prod = append(prod, t.Name)
			}
			if !e.confirmProduction(prompt, prod) {
				return ErrCanceled
			}
		}
		return s.callData("backup", &proto.Request{Backup: &spec}, &out)
	})
	return out, err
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
		if u := b.Upload; u != nil && u.S3 != nil {
			prefix := ex(u.S3.Prefix)
			if prefix == "" {
				prefix = "ferry/" + e.File.Project + "/" + t.Name + "/"
			}
			if !strings.HasSuffix(prefix, "/") {
				prefix += "/"
			}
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
				Prefix:     prefix,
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
			if err := config.CheckBackupUploadFields(at, it.Upload.Endpoint, it.Upload.Bucket, it.Upload.Region, it.Upload.Recipients); err != nil {
				return nil, err
			}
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

var reBackupFile = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*-\d{8}-\d{6}(-[a-z-]+)?\.(sql\.gz|tar\.gz|rdb\.gz|archive\.gz|db\.gz|gz)$`)

// BackupDownload 把服务器上的一份备份下载到本机目录 dir，返回本机的文件。
func (e *Engine) BackupDownload(target, name, file, dir string) (string, error) {
	if !reBackupFile.MatchString(file) || len(file) <= len(name) || file[:len(name)+1] != name+"-" {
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
		part := local + ".part"
		w, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		pw := &progressWriter{w: w, total: f.Size, report: func(done, total int64) { e.Rep.Progress(file, done, total) }}
		err = s.streamPriv("cat "+shQuote(f.Path), pw, false, nil)
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err == nil && pw.done != f.Size {
			err = fmt.Errorf("没下载完（%s / %s）", humanBytes(pw.done), humanBytes(f.Size))
		}
		if err != nil {
			os.Remove(part)
			return err
		}
		return os.Rename(part, local)
	})
	if err != nil {
		return "", err
	}
	return local, nil
}

type progressWriter struct {
	w           io.Writer
	done, total int64
	last        int64
	report      func(done, total int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.done += int64(n)
	if p.done-p.last >= 1<<20 || p.done == p.total {
		p.last = p.done
		p.report(p.done, p.total)
	}
	return n, err
}
