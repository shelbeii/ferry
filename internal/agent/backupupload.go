package agent

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httputil"
	"net/url"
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
// 再按策略清理旧备份（appendOnly 只跳过 Ferry 的清理，防覆盖和删除需另外设置存储端策略）。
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
	SHA256      string    `json:"sha256,omitempty"`
	Size        int64     `json:"size,omitempty"`
	ModTime     int64     `json:"modTime,omitempty"`
	Corrupt     bool      `json:"corrupt,omitempty"`
	Policy      string    `json:"policy,omitempty"`
	Destination string    `json:"destination,omitempty"`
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

func loadPendingUploads(root string) ([]pendingUpload, error) {
	data, err := os.ReadFile(pendingUploadsPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取待补传队列失败：%w", err)
	}
	var list []pendingUpload
	if json.Unmarshal(data, &list) != nil || list == nil {
		return nil, errors.New("待补传队列损坏，已暂停自动轮换")
	}
	for _, q := range list {
		if !proto.ValidBackupFile(q.Item, q.File) {
			return nil, errors.New("待补传队列包含无效文件名，已暂停自动轮换")
		}
	}
	return list, nil
}

func savePendingUploads(root string, list []pendingUpload) error {
	if len(list) == 0 {
		list = []pendingUpload{}
	}
	if err := saveJSON0600(pendingUploadsPath(root), list); err != nil {
		return fmt.Errorf("写入待补传队列失败：%w", err)
	}
	return nil
}

// 在本地文件发布前登记。进程在上传中退出也不会让轮换误删唯一副本。
func registerUpload(root string, it proto.BackupItem, r proto.BackupRun) error {
	return registerUploadWithMtime(root, it, r, 0)
}

func registerUploadWithMtime(root string, it proto.BackupItem, r proto.BackupRun, modTime int64) error {
	list, err := loadPendingUploads(root)
	if err != nil {
		return err
	}
	list = append(list, pendingUpload{
		Policy:      deliveryPolicy(it.Upload),
		Destination: deliveryLabel(it.Upload),
		Item:        it.Name,
		File:        r.File,
		FirstFailed: r.Time,
		SHA256:      r.SHA256,
		Size:        r.Size,
		ModTime:     modTime,
	})
	return savePendingUploads(root, list)
}

// unregisterPendingUpload 在 os.Link 同步发布失败且目标文件未落地时回滚刚登记的待补传条目，防止产生永久幽灵缺失告警。
func unregisterPendingUpload(root, item, file string) error {
	list, err := loadPendingUploads(root)
	if err != nil {
		return err
	}
	out := make([]pendingUpload, 0, len(list))
	removed := false
	for _, q := range list {
		if !removed && q.Item == item && q.File == file {
			removed = true
			continue
		}
		out = append(out, q)
	}
	if !removed {
		return nil
	}
	return savePendingUploads(root, out)
}

func (a *Agent) recordDelivery(root string, it proto.BackupItem, file, mode string) error {
	st, err := loadBackupState(root)
	if err != nil {
		return err
	}
	if st.LastUpload == nil {
		st.LastUpload = map[string]time.Time{}
	}
	st.LastUpload[it.Name] = a.Sys.Now()
	if err := saveJSON0600(backupStatePath(root), st); err != nil {
		return fmt.Errorf("记录异地成功时间失败：%w", err)
	}
	p := filepath.Join(backupItemDir(root, it.Name), file)
	if m, ok := readBackupMeta(p); ok && mode != "" {
		m.EncryptedMode = mode
		if err := writeBackupMeta(p, m); err != nil {
			a.warn(proto.EvWarn, "", "更新 %s 加密方式失败：%v", file, err)
		}
	}
	return nil
}

// envMap 读出备份上传所需的环境变量。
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

// validateS3Prefix 校验异地对象存储前缀，拒绝路径穿越段（..）与控制字符。
func validateS3Prefix(prefix string) error {
	if strings.ContainsAny(prefix, "\r\n\x00") {
		return fmt.Errorf("upload.s3.prefix 包含非法控制字符：%q", prefix)
	}
	cleaned := strings.ReplaceAll(strings.TrimSpace(prefix), "\\", "/")
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." {
			return fmt.Errorf("upload.s3.prefix 不能包含路径穿越段 ..：%q", prefix)
		}
	}
	return nil
}

// normalizeS3Prefix 统一规范化 S3 前缀：去除首尾空白与前导斜杠、折叠重复斜杠与 "." 段，
// 非空时确保以单个 "/" 结尾，保证上传、列举、拉取与远端轮换使用完全一致的对象路径。
func normalizeS3Prefix(prefix string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(prefix), "\\", "/")
	if cleaned == "" {
		return ""
	}
	var parts []string
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == "" || seg == "." {
			continue
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "/") + "/"
}

func remoteDir(it proto.BackupItem) string {
	return normalizeS3Prefix(it.Upload.Prefix) + it.Name + "/"
}

// remoteBase 异地的文件名去掉 .age 后是不是这一项的备份文件。
func remoteBase(it proto.BackupItem, name string) (string, bool) {
	base := strings.TrimSuffix(name, ageSuffix)
	return base, proto.ValidBackupFile(it.Name, base)
}

// uploadBackup 只有异地确认成功后才可解除本地保护。
func (a *Agent) uploadBackup(root string, it proto.BackupItem, r *proto.BackupRun) {
	start := a.Sys.Now()
	list, err := loadPendingUploads(root)
	if err != nil {
		r.UploadError = err.Error()
		return
	}
	idx := -1
	for i, q := range list {
		if q.Item == it.Name && q.File == r.File {
			idx = i
			break
		}
	}
	if idx < 0 {
		r.UploadError = "本次备份缺少待补传记录"
		return
	}
	where, mode, err := a.upload(root, it, r.File)
	if err != nil {
		list[idx].LastTry = a.Sys.Now()
		list[idx].Attempts++
		list[idx].LastError = err.Error()
		r.UploadError = errors.Join(err, savePendingUploads(root, list)).Error()
		a.warn(proto.EvWarn, "", "%s 没传到异地，保留本地副本待补传：%s", r.File, r.UploadError)
		return
	}
	r.Uploaded, r.EncryptedMode = where, mode
	if err := a.recordDelivery(root, it, r.File, mode); err != nil {
		r.UploadError = err.Error()
		a.warn(proto.EvWarn, "", "异地已收到 %s，记录送达状态失败，保留待补传副本：%v", r.File, err)
		return
	}
	if err := savePendingUploads(root, append(list[:idx], list[idx+1:]...)); err != nil {
		r.UploadError = err.Error()
		a.warn(proto.EvWarn, "", "异地已收到 %s，但%s", r.File, r.UploadError)
	}
	a.info(proto.EvInfo, "", "已传到异地：%s（%.1f 秒）", where, a.Sys.Now().Sub(start).Seconds())
}

var maxBacklogHashBytes int64 = 32 << 20

// localBackupState 检查待补传归档在本地是否仍完整可用。
// verifyHash=true 时始终完整校验 SHA-256（无记录摘要的历史条目则校验 gzip 完整性，用于放弃补传确认）；
// verifyHash=false 时仅做 O(1) 尺寸/元数据与已记录损坏标记检查，若 hashSmall=true 则对 <=32MB 或 mtime 已变更的文件补做 SHA-256，
// 避免定时监控或状态查询在队列有多个数 GB 归档时反复全盘哈希。
func localBackupState(root string, q pendingUpload, verifyHash, hashSmall bool) (unusable bool, size int64, reason string) {
	p := filepath.Join(backupItemDir(root, q.Item), q.File)
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return true, 0, "missing"
	}
	if fi.Size() == 0 {
		return true, 0, "empty"
	}
	if q.Corrupt || strings.Contains(q.LastError, "副本摘要已变化") {
		return true, fi.Size(), "corrupt"
	}
	if q.Size > 0 && fi.Size() != q.Size {
		return true, fi.Size(), "corrupt"
	}
	m, metaErr := checkedBackupMeta(p)
	if metaErr != nil {
		return true, fi.Size(), "corrupt"
	}
	if m.Size > 0 && fi.Size() != m.Size {
		return true, fi.Size(), "corrupt"
	}
	expectedSHA := q.SHA256
	if expectedSHA == "" {
		expectedSHA = m.SHA256
	}
	if expectedSHA != "" {
		needHash := verifyHash || (hashSmall && (fi.Size() <= maxBacklogHashBytes || (q.ModTime > 0 && fi.ModTime().UnixNano() != q.ModTime)))
		if needHash {
			got, err := fileSHA256(p)
			if err != nil || !strings.EqualFold(got, expectedSHA) {
				return true, fi.Size(), "corrupt"
			}
		}
	} else if verifyHash {
		if err := checkGzip(p); err != nil {
			return true, fi.Size(), "corrupt"
		}
	}
	return false, fi.Size(), ""
}

// 放弃补传和批准迁移是两个不同决定。绑定目标、归档、原策略和当前目的地，
// 以及本地副本是否仍完整可用；重试次数变化不影响对同一份文件的确认。
func localUploadChoice(root string, b *proto.BackupSpec, q pendingUpload, missing bool) proto.LocalUploadChoice {
	var next string
	if i := findItem(b.Items, q.Item); i >= 0 {
		next = deliveryPolicy(b.Items[i].Upload)
	}
	data, _ := json.Marshal([]any{"keep-local", root, b.Project, b.Target, q.Item, q.File, q.SHA256, q.FirstFailed, q.Policy, next, missing})
	return proto.LocalUploadChoice{Item: q.Item, File: q.File, Missing: missing, Token: fmt.Sprintf("%x", sha256.Sum256(data))}
}

func (a *Agent) backupKeepLocal(root string, b *proto.BackupSpec) int {
	if b.ConfirmLocal == "" || !proto.ValidBackupFile(b.Name, b.File) {
		return a.result(proto.CodeBadInput, "请先查看备份状态并确认要放弃补传的文件", nil)
	}
	unlock, err := lockBackup(a.Sys, root)
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	defer unlock()
	cfg, err := loadBackupConfigWithSys(a.Sys, root)
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	st, err := loadBackupState(root)
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	list, err := loadPendingUploads(root)
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	decision := *b
	if len(decision.Items) == 0 {
		decision.Items = cfg.Items
	}
	for i, entry := range list {
		if entry.Item != b.Name || entry.File != b.File {
			continue
		}
		unusable, _, reason := localBackupState(root, entry, true, true)
		if localUploadChoice(root, &decision, entry, unusable).Token != b.ConfirmLocal {
			// 若大文件静默损坏导致状态页未做哈希而此处检出损坏，记入队列，下次刷新状态即可给出匹配的确认令牌。
			if reason == "corrupt" && !entry.Corrupt {
				list[i].Corrupt = true
				_ = savePendingUploads(root, list)
			}
			break
		}
		if err := savePendingUploads(root, append(list[:i], list[i+1:]...)); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		if unusable {
			a.info(proto.EvInfo, "", "本地副本已缺失或损坏（%s），已按操作人选择放弃 %s/%s 的补传，未记作异地成功", reason, b.Name, b.File)
		} else {
			a.info(proto.EvInfo, "", "已按操作人选择放弃 %s/%s 的补传，未记作异地成功。现有本地归档仍按保留策略轮换", b.Name, b.File)
		}
		return a.result(proto.CodeOK, "", a.backupStatus(root, cfg, st, b.Items))
	}
	return a.result(proto.CodeBadInput, "文件、队列、完整性或策略已变更，请刷新备份状态并重新确认", nil)
}

// retryPendingUploads 缺少配置、文件丢失和上传失败都保留记录，不能当作送达。
func (a *Agent) retryPendingUploads(root string, items []proto.BackupItem, filterName string) (retried, succeeded int, lastErr error) {
	if _, err := loadBackupState(root); err != nil {
		return 0, 0, err
	}
	list, err := loadPendingUploads(root)
	if err != nil || len(list) == 0 {
		return 0, 0, err
	}
	policy, _ := deliveryChanges(list, items)
	confirmed := policy != "" && a.req != nil && a.req.Backup != nil && a.req.Backup.Action == "retry-upload" && a.req.Backup.RetryPolicy == policy
	var remain []pendingUpload
	delivered := map[string]bool{}
	for _, entry := range list {
		if filterName != "" && filterName != entry.Item {
			remain = append(remain, entry)
			continue
		}
		retried++
		i := findItem(items, entry.Item)
		_, err := backupFilePath(root, entry.Item, entry.File)
		if err == nil && (i < 0 || items[i].Upload == nil) {
			err = errors.New("已停用上传或找不到备份项")
		}
		if err == nil && entry.Policy != deliveryPolicy(items[i].Upload) && !confirmed {
			err = errors.New("备份目的地或加密策略变化，需在备份状态中确认后补传")
		}
		if err == nil {
			if unusable, _, reason := localBackupState(root, entry, true, true); unusable {
				switch reason {
				case "missing":
					err = errors.New("本地备份副本缺失，无法补传")
				case "empty":
					entry.Corrupt = true
					err = errors.New("本地备份副本为空，停止补传")
				default:
					entry.Corrupt = true
					err = errors.New("副本摘要已变化或已损坏，停止补传")
				}
			}
		}
		var where, mode string
		if err == nil {
			where, mode, err = a.upload(root, items[i], entry.File)
		}
		if err == nil {
			err = a.recordDelivery(root, items[i], entry.File, mode)
		}
		if err != nil {
			entry.LastTry = a.Sys.Now()
			entry.Attempts++
			entry.LastError = err.Error()
			remain = append(remain, entry)
			lastErr = err
			a.warn(proto.EvWarn, "", "补传 %s/%s 失败：%v", entry.Item, entry.File, err)
			continue
		}
		succeeded++
		delivered[entry.Item] = true
		a.info(proto.EvInfo, "", "已补传到异地：%s", where)
	}
	if err := savePendingUploads(root, remain); err != nil {
		return retried, succeeded, errors.Join(lastErr, err)
	}
	for _, it := range items {
		if delivered[it.Name] {
			if err := pruneBackups(root, it.Name, max(1, it.Keep), "", ""); err != nil {
				lastErr = err
			}
		}
	}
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
	} else if err := pruneRemote(ctx, c, it, key); err != nil {
		a.warn(proto.EvWarn, "", "删异地多出来的旧备份失败：%v", err)
	}
	return c.Where(key), mode, nil
}

// pruneRemote 异地只留最近 keep 份：按文件名内嵌的 UTC UnixNano（回退 LastModified）定序，
// 免疫夏令时回拨或时钟漂移，并始终保护本次刚上传成功的 protectKey。
func pruneRemote(ctx context.Context, c *s3c.Client, it proto.BackupItem, protectKey string) error {
	dir := remoteDir(it)
	objs, err := c.List(ctx, dir)
	if err != nil {
		return err
	}
	var mine []s3c.Object
	for _, o := range objs {
		name, ok := strings.CutPrefix(o.Key, dir)
		if !ok || name == "" || strings.Contains(name, "/") {
			continue
		}
		if _, valid := remoteBase(it, name); valid {
			mine = append(mine, o)
		}
	}
	sort.Slice(mine, func(i, j int) bool {
		bi, bj := path.Base(mine[i].Key), path.Base(mine[j].Key)
		ki := backupFileSortKey(bi, mine[i].Modified)
		kj := backupFileSortKey(bj, mine[j].Modified)
		if ki != kj {
			return ki > kj
		}
		return bi > bj
	})
	keep := max(it.Upload.Keep, 1)
	kept := 0
	for _, o := range mine {
		if o.Key == protectKey || kept < keep {
			kept++
			continue
		}
		if err := c.Delete(ctx, o.Key); err != nil {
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
	dir := remoteDir(it)
	objs, err := c.List(ctx, dir)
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
		name, ok := strings.CutPrefix(o.Key, dir)
		if !ok || name == "" || strings.Contains(name, "/") {
			continue
		}
		base, valid := remoteBase(it, name)
		if !valid {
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
	sort.Slice(out, func(i, j int) bool {
		ki := backupFileSortKey(out[i].Name, out[i].Time)
		kj := backupFileSortKey(out[j].Name, out[j].Time)
		if ki != kj {
			return ki > kj
		}
		return out[i].Name > out[j].Name
	})
	return out, nil
}

// FetchBackupStream 是专用双向 SSH 通道。首行请求仍走普通 backup 的校验、锁和审计。
// 客户端在收到 decrypt 前不会写下一帧，首行之后的 stdin 用于回传 gzip。
func FetchBackupStream(sys System, in io.Reader, out io.Writer) int {
	a := &Agent{Sys: sys, Out: out, backupInput: in}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	var req proto.Request
	if !sc.Scan() || json.Unmarshal(sc.Bytes(), &req) != nil || req.Backup == nil || req.Backup.Action != "fetch" {
		return a.result(proto.CodeBadInput, "取回备份请求无效", nil)
	}
	return a.Run("backup", &req)
}

// fetchBackup 把异地的 file 下载回服务器的备份目录，返回服务器上的文件名。
func (a *Agent) fetchBackup(root string, it proto.BackupItem, file string) (string, error) {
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
	localDecrypt := encrypted && len(it.Upload.Recipients) > 0
	if localDecrypt && a.backupInput == nil {
		return "", errors.New("公钥加密备份必须通过支持本机解密的 Ferry 客户端取回")
	}
	if encrypted && !localDecrypt && env[passwordVar] == "" {
		return "", fmt.Errorf("这份是加密的：envFile（%s）里要有当初加密用的密码 %s=…", strings.Join(it.EnvFiles, "、"), passwordVar)
	}
	c, err := s3For(it, env)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	os.Chmod(backupDir(root), 0o700)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	a.info(proto.EvInfo, "", "从异地下载 %s…", c.Where(remoteDir(it)+file))
	part := filepath.Join(dir, "."+base+".part")
	defer os.Remove(part)
	if localDecrypt {
		if err := a.fetchThroughClient(ctx, c, remoteDir(it)+file, part); err != nil {
			return "", err
		}
	} else {
		dl := filepath.Join(dir, "."+file+".download")
		defer os.Remove(dl)
		f, err := os.OpenFile(dl, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0600)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if _, err := c.Get(ctx, remoteDir(it)+file, f); err != nil {
			return "", err
		}
		if encrypted {
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return "", err
			}
			id, err := age.NewScryptIdentity(env[passwordVar])
			if err != nil {
				return "", err
			}
			dr, err := age.Decrypt(f, id)
			if err != nil {
				var wrong *age.NoIdentityMatchError
				if errors.As(err, &wrong) || strings.Contains(err.Error(), "incorrect passphrase") {
					return "", fmt.Errorf("解密失败：%s 不是当初加密用的密码", passwordVar)
				}
				return "", fmt.Errorf("解密失败：%w", err)
			}
			if err := writeFetchedFile(dr, part); err != nil {
				return "", err
			}
		} else {
			if err := f.Close(); err != nil {
				return "", err
			}
			if err := os.Rename(dl, part); err != nil {
				return "", err
			}
		}
	}
	if err := checkGzip(part); err != nil {
		return "", fmt.Errorf("取回的文件不对（不是完整的 gzip）：%v", err)
	}
	sha, err := fileSHA256(part)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(part)
	if err != nil {
		return "", err
	}
	if err := os.Link(part, final); err != nil {
		return "", err
	}
	if err := writeBackupMeta(final, backupFileMeta{Item: it.Name, File: base, Kind: it.Kind, SHA256: sha, Size: st.Size(), CreatedAt: a.Sys.Now()}); err != nil {
		return "", fmt.Errorf("已取回 %s，但保存校验摘要失败：%w", base, err)
	}
	a.info(proto.EvInfo, "", "已取回 %s：现在可以用它恢复", final)
	return base, nil
}

// 线上的二进制流用 chunked 分帧。中途断开不会产生结束块，不能将半份明文发布为备份。
func (a *Agent) fetchThroughClient(ctx context.Context, c *s3c.Client, key, dst string) error {
	if _, err := io.WriteString(a.Out, "{\"t\":\"cipher\"}\n"); err != nil {
		return err
	}
	cw := httputil.NewChunkedWriter(a.Out)
	_, err := c.Get(ctx, key, cw)
	if cerr := cw.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if _, err := io.WriteString(a.Out, "{\"t\":\"decrypt\"}\n"); err != nil {
		return err
	}
	return writeFetchedFile(httputil.NewChunkedReader(a.backupInput), dst)
}

func writeFetchedFile(dr io.Reader, dst string) error {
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
	defer zr.Close()
	_, err = io.Copy(io.Discard, zr)
	return err
}

func deliveryPolicy(u *proto.BackupUpload) string {
	if u == nil {
		return ""
	}
	recipients := append([]string(nil), u.Recipients...)
	sort.Strings(recipients)
	prefix := normalizeS3Prefix(u.Prefix)
	b, _ := json.Marshal([]any{u.Endpoint, u.Bucket, u.Region, prefix, u.PathStyle, u.Encrypt, recipients, u.AppendOnly})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func deliveryLabel(u *proto.BackupUpload) string {
	if u == nil {
		return "已停用"
	}
	host := "默认端点"
	if endpoint, err := url.Parse(u.Endpoint); err == nil && endpoint.Host != "" {
		host = endpoint.Host
	}
	mode := "未加密"
	if u.Encrypt {
		mode = "密码加密"
	}
	if len(u.Recipients) > 0 {
		mode = fmt.Sprintf("公钥加密，%d 个接收人", len(u.Recipients))
	}
	return fmt.Sprintf("%s/%s/%s（%s，策略 %.12s）", host, u.Bucket, normalizeS3Prefix(u.Prefix), mode, deliveryPolicy(u))
}

// 绑定每一份待转移的文件及新旧策略，配置或积压变化后原确认失效。
func deliveryChanges(list []pendingUpload, items []proto.BackupItem) (string, []string) {
	h := sha256.New()
	counts := map[string]int{}
	for _, entry := range list {
		i := findItem(items, entry.Item)
		if i < 0 || items[i].Upload == nil {
			continue
		}
		u := items[i].Upload
		next := deliveryPolicy(u)
		if entry.Policy == next {
			continue
		}
		old := entry.Destination
		if old == "" {
			old = "历史策略未知"
		}
		counts[entry.Item+" "+old+" → "+deliveryLabel(u)]++
		_ = json.NewEncoder(h).Encode([]string{entry.Item, entry.File, entry.SHA256, entry.Policy, next})
	}
	if len(counts) == 0 {
		return "", nil
	}
	var lines []string
	for k, v := range counts {
		lines = append(lines, fmt.Sprintf("%d 份 %s", v, k))
	}
	sort.Strings(lines)
	return fmt.Sprintf("%x", h.Sum(nil)), lines
}
