package agent

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/s3c"
)

// 异地备份（backups 的 upload）：定时、手动备份成功后，把这份备份加密、传到 S3 兼容的对象存储，
// 再按策略清理旧备份（appendOnly 模式下跳过远端删除，防服务器沦陷后被勒索删库）。
//
//	<prefix><名字>/<名字>-20261112-030000.sql.gz.age   加密的（age X25519 非对称公钥，或对称口令 FERRY_BACKUP_PASSWORD）
//	<prefix><名字>/<名字>-20261112-030000.sql.gz       没加密的（upload.encrypt: false）
//
// 部署前、恢复前的那份不传（不拖慢部署、恢复；本机有就够了）。传失败不算备份失败，记入待重传队列 pending-uploads.json，
// 下次定时任务或手动 retry-upload 时自动补传。

const (
	passwordVar = "FERRY_BACKUP_PASSWORD"
	ageSuffix   = ".age"
	// ageWorkFactor 加密密码的 scrypt 强度：2^16（约 64 MB 内存，零点几秒）；age 命令行解得开
	ageWorkFactor = 16
)

// uploadReasons 这几种备份做完要传到异地。
var uploadReasons = map[string]bool{"定时": true, "手动": true}

type pendingUpload struct {
	Item        string    `json:"item"`
	File        string    `json:"file"`
	FirstFailed time.Time `json:"firstFailed"`
	LastTry     time.Time `json:"lastTry"`
	Attempts    int       `json:"attempts"`
	LastError   string    `json:"lastError,omitempty"`
}

func pendingUploadsPath(root string) string {
	return filepath.Join(backupMeta(root), "pending-uploads.json")
}

func loadPendingUploads(root string) []pendingUpload {
	var list []pendingUpload
	readJSON(pendingUploadsPath(root), &list)
	return list
}

func savePendingUploads(root string, list []pendingUpload) {
	if len(list) == 0 {
		_ = os.Remove(pendingUploadsPath(root))
		return
	}
	_ = saveJSON0600(pendingUploadsPath(root), list)
}

func enqueuePendingUpload(root, item, file string, now time.Time, errMsg string) {
	list := loadPendingUploads(root)
	for i := range list {
		if list[i].Item == item && list[i].File == file {
			list[i].LastTry = now
			list[i].Attempts++
			list[i].LastError = errMsg
			savePendingUploads(root, list)
			return
		}
	}
	list = append(list, pendingUpload{
		Item:        item,
		File:        file,
		FirstFailed: now,
		LastTry:     now,
		Attempts:    1,
		LastError:   errMsg,
	})
	if len(list) > 200 {
		list = list[len(list)-200:]
	}
	savePendingUploads(root, list)
}

func removePendingUpload(root, item, file string) {
	list := loadPendingUploads(root)
	if len(list) == 0 {
		return
	}
	var kept []pendingUpload
	for _, p := range list {
		if p.Item == item && p.File == file {
			continue
		}
		kept = append(kept, p)
	}
	savePendingUploads(root, kept)
}

func envMap(it proto.BackupItem) (map[string]string, error) {
	list, err := backupEnv(it)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, kv := range list {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m, nil
}

// s3For 这一项的对象存储：访问密钥从 envFile 读（S3_ACCESS_KEY_ID / AWS_ACCESS_KEY_ID 都认）。
func s3For(it proto.BackupItem, env map[string]string) (*s3c.Client, error) {
	u := it.Upload
	ak, sk := env["S3_ACCESS_KEY_ID"], env["S3_SECRET_ACCESS_KEY"]
	if ak == "" {
		ak, sk = env["AWS_ACCESS_KEY_ID"], env["AWS_SECRET_ACCESS_KEY"]
	}
	if ak == "" || sk == "" {
		return nil, fmt.Errorf("envFile（%s）里没有对象存储的访问密钥：写上 S3_ACCESS_KEY_ID=… 和 S3_SECRET_ACCESS_KEY=…", strings.Join(it.EnvFiles, "、"))
	}
	return s3c.New(u.Endpoint, u.Bucket, u.Region, ak, sk, u.PathStyle)
}

func remoteDir(it proto.BackupItem) string { return it.Upload.Prefix + it.Name + "/" }

// remoteBase 异地的文件名去掉 .age 后是不是这一项的备份文件。
func remoteBase(it proto.BackupItem, name string) (string, bool) {
	base := strings.TrimSuffix(name, ageSuffix)
	return base, reBackupFile.MatchString(base) && strings.HasPrefix(base, it.Name+"-")
}

// uploadBackup 把刚做好的这份传到异地；结果记在 r 里（Uploaded / UploadError）。失败时加入待补传队列。
func (a *Agent) uploadBackup(root string, it proto.BackupItem, r *proto.BackupRun) {
	if it.Upload == nil || !r.OK {
		return
	}
	start := a.Sys.Now()
	where, mode, err := a.upload(root, it, r.File)
	if err != nil {
		r.UploadError = err.Error()
		enqueuePendingUpload(root, it.Name, r.File, a.Sys.Now(), err.Error())
		a.warn(proto.EvWarn, "", "%s 没传到异地（已加入待补传队列）：%v（服务器上的这份是好的）", r.File, err)
		return
	}
	r.Uploaded = where
	r.EncryptedMode = mode
	removePendingUpload(root, it.Name, r.File)
	// 回写加密模式到 sidecar meta
	p := filepath.Join(backupItemDir(root, it.Name), r.File)
	if m, ok := readBackupMeta(p); ok && mode != "" {
		m.EncryptedMode = mode
		writeBackupMeta(p, m)
	}
	a.info(proto.EvInfo, "", "已传到异地：%s（%.1f 秒）", where, a.Sys.Now().Sub(start).Seconds())
}

// retryPendingUploads 尝试补传待重传队列中的备份文件。filterName 为空时补传全部项。
func (a *Agent) retryPendingUploads(root string, items []proto.BackupItem, filterName string) (retried, succeeded int, lastErr error) {
	list := loadPendingUploads(root)
	if len(list) == 0 {
		return 0, 0, nil
	}
	byName := map[string]proto.BackupItem{}
	for _, it := range items {
		byName[it.Name] = it
	}
	var remain []pendingUpload
	for _, entry := range list {
		if filterName != "" && entry.Item != filterName {
			remain = append(remain, entry)
			continue
		}
		it, ok := byName[entry.Item]
		if !ok || it.Upload == nil {
			// 该项已关闭上传或删除配置，清理陈旧记录
			continue
		}
		localPath := filepath.Join(backupItemDir(root, entry.Item), entry.File)
		if !exists(localPath) {
			// 本地备份已被轮换删除，无法再传
			continue
		}
		retried++
		where, mode, err := a.upload(root, it, entry.File)
		if err != nil {
			entry.LastTry = a.Sys.Now()
			entry.Attempts++
			entry.LastError = err.Error()
			remain = append(remain, entry)
			lastErr = err
			a.warn(proto.EvWarn, "", "补传 %s/%s 仍失败：%v", entry.Item, entry.File, err)
			continue
		}
		succeeded++
		if m, ok := readBackupMeta(localPath); ok && mode != "" {
			m.EncryptedMode = mode
			writeBackupMeta(localPath, m)
		}
		a.info(proto.EvInfo, "", "已补传到异地：%s", where)
	}
	savePendingUploads(root, remain)
	return retried, succeeded, lastErr
}

func (a *Agent) upload(root string, it proto.BackupItem, file string) (string, string, error) {
	env, err := envMap(it)
	if err != nil {
		return "", "", err
	}
	c, err := s3For(it, env)
	if err != nil {
		return "", "", err
	}
	src := filepath.Join(backupItemDir(root, it.Name), file)
	key := remoteDir(it) + file
	mode := ""
	switch {
	case len(it.Upload.Recipients) > 0:
		tmp := filepath.Join(backupItemDir(root, it.Name), "."+file+ageSuffix+".part")
		defer os.Remove(tmp)
		if err := encryptFileRecipients(src, tmp, it.Upload.Recipients); err != nil {
			return "", "", fmt.Errorf("公钥加密失败：%v", err)
		}
		src, key, mode = tmp, key+ageSuffix, "x25519"
	case it.Upload.Encrypt:
		pass := env[passwordVar]
		if pass == "" {
			return "", "", fmt.Errorf("envFile（%s）里没有加密用的密码：写上 %s=…（记在别处一份，取回时要用；或改用 upload.publicKey 防勒索公钥加密；不想加密的话写 encrypt: false）", strings.Join(it.EnvFiles, "、"), passwordVar)
		}
		tmp := filepath.Join(backupItemDir(root, it.Name), "."+file+ageSuffix+".part")
		defer os.Remove(tmp)
		if err := encryptFile(src, tmp, pass); err != nil {
			return "", "", fmt.Errorf("加密失败：%v", err)
		}
		src, key, mode = tmp, key+ageSuffix, "scrypt"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	a.info(proto.EvInfo, "", "传到异地 %s…", c.Where(key))
	if err := c.PutFile(ctx, key, src); err != nil {
		return "", "", err
	}
	if it.Upload.AppendOnly {
		a.info(proto.EvInfo, "", "已启用 appendOnly 仅追加模式，保留异地历史备份不执行删除")
	} else if err := pruneRemote(ctx, c, it); err != nil {
		a.warn(proto.EvWarn, "", "删异地多出来的旧备份失败：%v", err)
	}
	return c.Where(key), mode, nil
}

// pruneRemote 异地只留最近 keep 份。
func pruneRemote(ctx context.Context, c *s3c.Client, it proto.BackupItem) error {
	objs, err := c.List(ctx, remoteDir(it))
	if err != nil {
		return err
	}
	var mine []s3c.Object
	for _, o := range objs {
		if _, ok := remoteBase(it, path.Base(o.Key)); ok && path.Dir(o.Key)+"/" == remoteDir(it) {
			mine = append(mine, o)
		}
	}
	sort.Slice(mine, func(i, j int) bool { return path.Base(mine[i].Key) > path.Base(mine[j].Key) })
	keep := max(it.Upload.Keep, 1)
	for i := keep; i < len(mine); i++ {
		if err := c.Delete(ctx, mine[i].Key); err != nil {
			return err
		}
	}
	return nil
}

func encryptFile(src, dst, pass string) error {
	rcp, err := age.NewScryptRecipient(pass)
	if err != nil {
		return err
	}
	rcp.SetWorkFactor(ageWorkFactor)
	return encryptFileWithRecipients(src, dst, rcp)
}

func encryptFileRecipients(src, dst string, keys []string) error {
	rcps := make([]age.Recipient, 0, len(keys))
	for _, k := range keys {
		r, err := age.ParseX25519Recipient(strings.TrimSpace(k))
		if err != nil {
			return fmt.Errorf("无效的 age 公钥 %q：%v", k, err)
		}
		rcps = append(rcps, r)
	}
	if len(rcps) == 0 {
		return errors.New("未提供任何 age 公钥")
	}
	return encryptFileWithRecipients(src, dst, rcps...)
}

func encryptFileWithRecipients(src, dst string, rcps ...age.Recipient) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w, err := age.Encrypt(out, rcps...)
	if err == nil {
		_, err = io.Copy(w, in)
		if cerr := w.Close(); err == nil {
			err = cerr
		}
	}
	if serr := out.Sync(); err == nil {
		err = serr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// ---------------------------------------------------------------- 列出、取回

// remoteFiles 异地的备份（新的在前）；服务器上已经有同一份的标上 Local。
func (a *Agent) remoteFiles(root string, it proto.BackupItem) ([]proto.BackupFile, error) {
	if it.Upload == nil {
		return nil, fmt.Errorf("备份 %s 没有设 upload（传到异地）", it.Name)
	}
	env, err := envMap(it)
	if err != nil {
		return nil, err
	}
	c, err := s3For(it, env)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	objs, err := c.List(ctx, remoteDir(it))
	if err != nil {
		return nil, err
	}
	out := []proto.BackupFile{}
	encMode := ""
	if len(it.Upload.Recipients) > 0 {
		encMode = "x25519"
	} else if it.Upload.Encrypt {
		encMode = "scrypt"
	}
	for _, o := range objs {
		name := path.Base(o.Key)
		base, ok := remoteBase(it, name)
		if !ok || path.Dir(o.Key)+"/" != remoteDir(it) {
			continue
		}
		m := ""
		if strings.HasSuffix(name, ageSuffix) {
			m = encMode
		}
		out = append(out, proto.BackupFile{Item: it.Name, Name: name, Path: c.Where(o.Key), Size: o.Size, Time: o.Modified, Remote: true,
			EncryptedMode: m,
			Local:         exists(filepath.Join(backupItemDir(root, it.Name), base))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out, nil
}

// fetchBackup 把异地的 file 下载回服务器的备份目录（加密的先解密），返回服务器上的文件名。
func (a *Agent) fetchBackup(root string, it proto.BackupItem, file string) (string, error) {
	return a.fetchBackupWithIdentity(root, it, file, "")
}

// fetchBackupWithIdentity 同 fetchBackup，并支持内存传入的 X25519 age 私钥解密防勒索公钥加密备份。
func (a *Agent) fetchBackupWithIdentity(root string, it proto.BackupItem, file, ageIdentity string) (string, error) {
	if it.Upload == nil {
		return "", fmt.Errorf("备份 %s 没有设 upload（传到异地）", it.Name)
	}
	base, ok := remoteBase(it, file)
	if !ok || strings.ContainsAny(file, "/\\") {
		return "", fmt.Errorf("不是 %s 的备份文件：%s", it.Name, file)
	}
	dir := backupItemDir(root, it.Name)
	final := filepath.Join(dir, base)
	if exists(final) {
		return "", fmt.Errorf("服务器上已经有这一份了：%s", final)
	}
	env, err := envMap(it)
	if err != nil {
		return "", err
	}
	encrypted := strings.HasSuffix(file, ageSuffix)
	var ids []age.Identity
	if encrypted {
		if rawID := strings.TrimSpace(ageIdentity); rawID != "" {
			id, err := age.ParseX25519Identity(rawID)
			if err != nil {
				return "", fmt.Errorf("提供的 age 私钥无效：%v", err)
			}
			ids = append(ids, id)
		}
		if envID := strings.TrimSpace(env["FERRY_AGE_IDENTITY"]); envID != "" {
			if id, err := age.ParseX25519Identity(envID); err == nil {
				ids = append(ids, id)
			}
		}
		if pass := env[passwordVar]; pass != "" {
			id, err := age.NewScryptIdentity(pass)
			if err != nil {
				return "", err
			}
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			if len(it.Upload.Recipients) > 0 {
				return "", fmt.Errorf("这份备份使用防勒索公钥加密：请在本机配置 age 私钥（FERRY_AGE_IDENTITY 或本机凭据库）后重新取回")
			}
			return "", fmt.Errorf("这份是加密的：envFile（%s）里要有当初加密用的密码 %s=…", strings.Join(it.EnvFiles, "、"), passwordVar)
		}
	}
	c, err := s3For(it, env)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	os.Chmod(backupDir(root), 0o700)
	dl := filepath.Join(dir, "."+file+".download")
	defer os.Remove(dl)
	f, err := os.OpenFile(dl, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	a.info(proto.EvInfo, "", "从异地下载 %s…", c.Where(remoteDir(it)+file))
	if _, err := c.Get(ctx, remoteDir(it)+file, f); err != nil {
		return "", err
	}
	part := filepath.Join(dir, "."+base+".part")
	defer os.Remove(part)
	if encrypted {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		if err := decryptToIdentities(f, part, len(it.Upload.Recipients) > 0, ids...); err != nil {
			return "", err
		}
	} else {
		f.Close()
		if err := os.Rename(dl, part); err != nil {
			return "", err
		}
	}
	if err := checkGzip(part); err != nil {
		return "", fmt.Errorf("取回的文件不对（不是完整的 gzip）：%v", err)
	}
	if err := os.Rename(part, final); err != nil {
		return "", err
	}
	if sha, err := fileSHA256(final); err == nil {
		var sz int64
		if st, err := os.Stat(final); err == nil {
			sz = st.Size()
		}
		writeBackupMeta(final, backupFileMeta{
			Item:      it.Name,
			File:      base,
			Kind:      it.Kind,
			SHA256:    sha,
			Size:      sz,
			CreatedAt: a.Sys.Now(),
		})
	}
	a.info(proto.EvInfo, "", "已取回 %s：现在可以用它恢复", final)
	return base, nil
}

func decryptToIdentities(r io.Reader, dst string, asymmetric bool, ids ...age.Identity) error {
	dr, err := age.Decrypt(r, ids...)
	if err != nil {
		var wrong *age.NoIdentityMatchError
		if errors.As(err, &wrong) || strings.Contains(err.Error(), "incorrect passphrase") {
			if asymmetric {
				return errors.New("解密失败：提供的 age 私钥与加密时的公钥不匹配")
			}
			return fmt.Errorf("解密失败：%s 不是当初加密用的密码", passwordVar)
		}
		return fmt.Errorf("解密失败：%v", err)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, dr)
	if err != nil {
		err = fmt.Errorf("解密失败：%v", err)
	}
	if serr := out.Sync(); err == nil {
		err = serr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// checkGzip 整个读一遍，确认是完整的 gzip（校验和对得上）。
func checkGzip(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, zr)
	return err
}
