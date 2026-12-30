package agent

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

// 数据备份（ferry backup）：配置里的 backups 在服务器上打开后，各项有自己的定时器
// ferry-backup-<目录的短哈希>-<名字>.timer，按时运行 <ferryDir>/ferry-backup backup-run <部署目录> <名字>。
// 打开、关闭随时可以换；关着的时候不定时备份、部署前也不备份，手动备份、恢复照样能用。
//
//	<root>/backups/<名字>/<名字>-20261025-030000.sql.gz   备份文件（只有 root 能读），保留最近 keep 份
//	<root>/.ferry/backup/config.json                       开没开、各项的设置（打开、部署时同步）
//	<root>/.ferry/backup/state.json                        各项最近几次备份的结果

const backupUnitPrefix = "ferry-backup-"

type backupConfig struct {
	On        bool                 `json:"on"`
	EnabledAt map[string]time.Time `json:"enabledAt,omitempty"`
	Project   string               `json:"project"`
	Target    string               `json:"target"`
	Host      string               `json:"host,omitempty"`
	Items     []proto.BackupItem   `json:"items"`
}

type backupState struct {
	LastUpload map[string]time.Time         `json:"lastUpload,omitempty"`
	Scheduled  map[string]time.Time         `json:"scheduled,omitempty"`
	Runs       map[string][]proto.BackupRun `json:"runs"` // 名字 → 最近的结果（新的在后面）
}

func backupMeta(root string) string           { return filepath.Join(root, ".ferry", "backup") }
func backupDir(root string) string            { return filepath.Join(root, "backups") }
func backupItemDir(root, name string) string  { return filepath.Join(backupDir(root), name) }
func backupUnitBase(root, name string) string { return backupUnitPrefix + rootHash(root) + "-" + name }
func backupLock(root string) string           { return filepath.Join(backupMeta(root), "lock") }
func backupConfigPath(root string) string     { return filepath.Join(backupMeta(root), "config.json") }
func backupStatePath(root string) string      { return filepath.Join(backupMeta(root), "state.json") }
func rootHash(root string) string             { s := sha256.Sum256([]byte(root)); return hex.EncodeToString(s[:4]) }
func backupExt(kind string) string {
	switch kind {
	case "mysql", "postgres":
		return ".sql.gz"
	case "paths":
		return ".tar.gz"
	case "redis":
		return ".rdb.gz"
	case "mongodb":
		return ".archive.gz"
	case "sqlite":
		return ".db.gz"
	}
	return ".gz"
}

type backupFileMeta struct {
	Item          string    `json:"item"`
	File          string    `json:"file"`
	Kind          string    `json:"kind,omitempty"`
	SHA256        string    `json:"sha256"`
	Size          int64     `json:"size"`
	EncryptedMode string    `json:"encryptedMode,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

// backupMetaFile 返回备份校验侧车元数据的路径，放在 <root>/.ferry/backup/meta/<项>/<文件>.json，
// 避免在 <root>/backups/<项>/ 归档目录中混入非备份文件。
func backupMetaFile(filePath string) string {
	itemDir := filepath.Dir(filePath)
	backupsDir := filepath.Dir(itemDir)
	if filepath.Base(backupsDir) == "backups" {
		root := filepath.Dir(backupsDir)
		return filepath.Join(backupMeta(root), "meta", filepath.Base(itemDir), filepath.Base(filePath)+".json")
	}
	return filepath.Join(itemDir, ".meta", filepath.Base(filePath)+".json")
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeBackupMeta(filePath string, m backupFileMeta) error {
	return saveJSON0600(backupMetaFile(filePath), m)
}

func readBackupMeta(filePath string) (backupFileMeta, bool) {
	m, err := checkedBackupMeta(filePath)
	return m, err == nil && m.SHA256 != ""
}

// 缺失的旧元数据允许降级。存在但不可读的记录不能绕过原摘要校验。
func checkedBackupMeta(filePath string) (backupFileMeta, error) {
	for _, p := range []string{backupMetaFile(filePath), filePath + ".meta.json"} {
		b, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return backupFileMeta{}, err
		}
		var m *backupFileMeta
		if json.Unmarshal(b, &m) != nil || m == nil {
			return backupFileMeta{}, errors.New("备份元数据损坏")
		}
		if m.Item != "" && m.Item != filepath.Base(filepath.Dir(filePath)) || m.File != "" && m.File != filepath.Base(filePath) {
			return backupFileMeta{}, errors.New("元数据中的备份项或文件名不匹配")
		}
		if !zipx.IsSHA256(strings.ToLower(m.SHA256)) {
			return backupFileMeta{}, errors.New("备份元数据缺少有效的 SHA-256 摘要")
		}
		return *m, nil
	}
	return backupFileMeta{}, nil
}

func findItem(items []proto.BackupItem, name string) int {
	return slices.IndexFunc(items, func(it proto.BackupItem) bool { return it.Name == name })
}

// 未配置时允许首次部署，已有配置读不出来或定时器仍在使用但配置缺失时，不能把零值当成「已关闭」。
func loadBackupConfig(root string) (backupConfig, error) {
	return loadBackupConfigWithSys(nil, root)
}

func loadBackupConfigWithSys(sys System, root string) (backupConfig, error) {
	p := backupConfigPath(root)
	var saved struct {
		backupConfig
		Enabled *bool `json:"on"` // 严格区分 false、缺失和 null
	}
	found, err := readOptionalJSON(p, "备份配置", &saved)
	if err != nil {
		return backupConfig{}, err
	}
	if !found {
		if sys != nil {
			stray, rerr := strayBackupTimers(sys, root)
			if rerr != nil {
				return backupConfig{}, rerr
			}
			if len(stray) > 0 {
				return backupConfig{}, fmt.Errorf("备份定时器 %s 仍在使用，配置 %s 缺失，请恢复原文件", stray[0], p)
			}
		}
		return backupConfig{}, nil
	}
	if saved.Enabled == nil || (*saved.Enabled && (saved.Project == "" || saved.Target == "")) {
		return backupConfig{}, fmt.Errorf("备份配置 %s 缺少开关或项目、目标信息，请修复后重试", p)
	}
	saved.On = *saved.Enabled
	return saved.backupConfig, nil
}

func loadBackupState(root string) (backupState, error) {
	path := backupStatePath(root)
	// 缺少 ok 不能解释为失败，缺少 runs 也不能当作没有历史。
	type savedRun struct {
		proto.BackupRun
		Success *bool `json:"ok"`
	}
	var saved struct {
		Scheduled  map[string]time.Time  `json:"scheduled,omitempty"`
		LastUpload map[string]time.Time  `json:"lastUpload"`
		Runs       map[string][]savedRun `json:"runs"`
	}
	found, err := readOptionalJSON(path, "备份状态", &saved)
	if err != nil {
		return backupState{}, err
	}
	st := backupState{Runs: map[string][]proto.BackupRun{}, Scheduled: saved.Scheduled, LastUpload: saved.LastUpload}
	if !found {
		return st, nil
	}
	invalid := fmt.Errorf("备份状态 %s 记录不完整，请修复后重试", path)
	if saved.Runs == nil {
		return backupState{}, invalid
	}
	for name, at := range saved.LastUpload {
		if name == "" || at.IsZero() {
			return backupState{}, invalid
		}
	}
	for name, runs := range saved.Runs {
		if name == "" || runs == nil {
			return backupState{}, invalid
		}
		st.Runs[name] = make([]proto.BackupRun, 0, len(runs))
		for _, r := range runs {
			if r.Time.IsZero() || r.Success == nil {
				return backupState{}, invalid
			}
			r.OK = *r.Success
			st.Runs[name] = append(st.Runs[name], r.BackupRun)
		}
	}
	return st, nil
}

// lockBackup 同一个部署目录同时只做一个备份、恢复（最多等 2 小时）。
func lockBackup(sys System, root string) (func(), error) {
	if err := os.MkdirAll(backupMeta(root), 0o700); err != nil {
		return nil, err
	}
	unlock, err := sys.Lock(backupLock(root), 2*time.Hour)
	if err != nil {
		return nil, err
	}
	if err := recoverPathRestore(root); err != nil {
		unlock()
		return nil, fmt.Errorf("上次目录恢复未完成，已阻止新操作：%w", err)
	}
	return unlock, nil
}

func saveJSON0600(p string, v any) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".backup-json-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), p); err != nil {
		return err
	}
	return syncBackupDir(filepath.Dir(p))
}

// backup 命令。
func (a *Agent) backup() int {
	b := a.req.Backup
	if b == nil || b.Project == "" || b.Target == "" || a.req.Root == "" {
		return a.result(proto.CodeBadInput, "缺少备份的设置", nil)
	}
	root := a.req.Root
	for _, it := range b.Items {
		if !proto.ValidBackupFile(it.Name, it.Name+"-00000000-000000.gz") {
			return a.result(proto.CodeBadInput, "备份的名字不对："+it.Name, nil)
		}
		if it.Upload != nil {
			if err := validateS3Prefix(it.Upload.Prefix); err != nil {
				return a.result(proto.CodeBadInput, it.Name+"："+err.Error(), nil)
			}
		}
	}
	cfg, err := loadBackupConfigWithSys(a.Sys, root)
	if err != nil {
		switch b.Action {
		case "list", "verify", "remote", "fetch", "restore", "run":
			// 仍可用请求中明确给出的备份项救急，不修改服务器配置。
			a.warn(proto.EvWarn, "", "%v", err)
		default:
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
	}
	if b.Action == "before" && !cfg.On {
		return a.result(proto.CodeOK, "", proto.BackupStatus{Dir: backupDir(root), Items: []proto.BackupItemStatus{}})
	}
	st, err := loadBackupState(root)
	if err != nil {
		switch b.Action {
		case "list", "verify", "remote", "fetch":
			// 允许列出、校验和取回归档，不改历史或执行恢复。
			a.warn(proto.EvWarn, "", "%v", err)
		default:
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
	}
	switch b.Action {
	case "", "status":
	case "list":
		files, listErrs := listBackupFilesDetailed(root, b.Name, b.Items)
		if len(listErrs) > 0 {
			var msgs []string
			for _, e := range listErrs {
				msgs = append(msgs, e.Err.Error())
			}
			return a.result(proto.CodeFailed, strings.Join(msgs, "；"), proto.BackupStatus{On: cfg.On, Dir: backupDir(root), Items: []proto.BackupItemStatus{}, Files: files})
		}
		return a.result(proto.CodeOK, "", proto.BackupStatus{On: cfg.On, Dir: backupDir(root), Items: []proto.BackupItemStatus{}, Files: files})
	case "on":
		if len(b.Items) == 0 {
			return a.result(proto.CodeBadInput, "配置里没有 backups：先写上要备份什么", nil)
		}
		cfg = backupConfig{On: true, Project: b.Project, Target: b.Target, Host: b.Host, Items: b.Items}
		if err := a.applyBackup(root, cfg); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		a.info(proto.EvInfo, "", "数据备份已打开：%s", backupPlan(b.Items))
	case "off":
		cfg.On = false
		if cfg.Project == "" {
			cfg.Project, cfg.Target = b.Project, b.Target
		}
		if err := a.applyBackup(root, cfg); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		a.info(proto.EvInfo, "", "数据备份已关闭（已有的备份文件留着，在 %s）", backupDir(root))
	case "before":
		if !sameItems(cfg.Items, b.Items) {
			cfg.Items, cfg.Host = b.Items, b.Host
			if err := a.applyBackup(root, cfg); err != nil {
				return a.result(proto.CodeFailed, err.Error(), nil)
			}
			a.info(proto.EvInfo, "", "备份的设置有变化，已同步到服务器")
		}
		unlock, err := lockBackup(a.Sys, root)
		if err != nil {
			return a.result(proto.CodeFailed, "等别的备份结束超时："+err.Error(), nil)
		}
		defer unlock()
		for _, it := range cfg.Items {
			if !it.BeforeDeploy {
				continue
			}
			a.info(proto.EvInfo, "", "部署前备份 %s…", it.Name)
			r, err := a.runAndRecordBackup(root, it, "部署前", "", "")
			if err != nil {
				return a.result(proto.CodeFailed, err.Error(), nil)
			}
			if !r.OK {
				a.auditErr = fmt.Sprintf("部署前备份 %s 失败（未部署）", it.Name)
				return a.result(proto.CodeFailed, fmt.Sprintf("部署前备份 %s 失败：%s（没有部署。不想在部署前备份的话去掉 beforeDeploy，或关闭数据备份）", it.Name, r.Error), nil)
			}
			a.info(proto.EvInfo, "", "已备份 %s：%s（%s，%.1f 秒）", it.Name, r.File, sizeText(r.Size), r.Sec)
		}
		st, err = loadBackupState(root)
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
	case "run":
		items := b.Items
		if b.Name != "" {
			i := findItem(items, b.Name)
			if i < 0 {
				return a.result(proto.CodeBadInput, "配置里没有备份 "+b.Name, nil)
			}
			items = items[i : i+1]
		}
		if len(items) == 0 {
			return a.result(proto.CodeBadInput, "配置里没有 backups：先写上要备份什么", nil)
		}
		unlock, err := lockBackup(a.Sys, root)
		if err != nil {
			return a.result(proto.CodeFailed, "等别的备份结束超时："+err.Error(), nil)
		}
		defer unlock()
		var failed []string
		runs := make(map[string]proto.BackupRun)
		for _, it := range items {
			a.info(proto.EvInfo, "", "备份 %s…", it.Name)
			r, err := a.runAndRecordBackup(root, it, "手动", "", "")
			if err != nil {
				return a.result(proto.CodeFailed, err.Error(), nil)
			}
			runs[it.Name] = r
			if r.OK {
				a.info(proto.EvInfo, "", "已备份 %s：%s（%s，%.1f 秒）", it.Name, r.File, sizeText(r.Size), r.Sec)
			} else {
				a.warn(proto.EvInfo, "", "备份 %s 失败：%s", it.Name, r.Error)
				failed = append(failed, it.Name)
			}
		}
		st, err = loadBackupState(root)
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		out := a.backupStatus(root, cfg, st, b.Items)
		out.ManualRuns = runs
		if len(failed) > 0 {
			a.auditErr = fmt.Sprintf("备份失败（%d 项失败）", len(failed))
			return a.result(proto.CodeFailed, "备份失败："+strings.Join(failed, "、"), out)
		}
		return a.result(proto.CodeOK, "", out)
	case "verify":
		return a.backupVerify(root, cfg, st, b)
	case "retry-upload":
		return a.backupRetryUpload(root, cfg, b)
	case "keep-local":
		return a.backupKeepLocal(root, b)
	case "restore":
		return a.backupRestore(root, cfg, b)
	case "remote", "fetch":
		i := findItem(b.Items, b.Name)
		if i < 0 {
			return a.result(proto.CodeBadInput, "配置里没有备份 "+b.Name, nil)
		}
		it := b.Items[i]
		if b.Action == "fetch" {
			unlock, err := lockBackup(a.Sys, root)
			if err != nil {
				return a.result(proto.CodeFailed, "等别的备份结束超时："+err.Error(), nil)
			}
			_, err = a.fetchBackup(root, it, b.File)
			unlock()
			if err != nil {
				return a.result(proto.CodeFailed, "取回失败："+err.Error(), nil)
			}
		}
		files, err := a.remoteFiles(root, it)
		if err != nil {
			return a.result(proto.CodeFailed, "读异地的备份失败："+err.Error(), nil)
		}
		if b.Action == "fetch" {
			files = append(listBackupFiles(root, it.Name), files...) // 取回的那份在服务器上了
		}
		out := proto.BackupStatus{On: cfg.On, Dir: backupDir(root), Items: []proto.BackupItemStatus{}, Files: files}
		populateBacklog(root, st, &out, nil)
		return a.result(proto.CodeOK, "", out)
	case "delete":
		unlock, err := lockBackup(a.Sys, root)
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		defer unlock()
		p, err := backupFilePath(root, b.Name, b.File)
		if err != nil {
			return a.result(proto.CodeBadInput, err.Error(), nil)
		}
		if b.ExpectedSHA != "" {
			got, err := fileSHA256(p)
			if err != nil || got != b.ExpectedSHA {
				return a.result(proto.CodeFailed, "文件已变化，请重新核对后删除", nil)
			}
		}
		if err := os.Remove(p); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		_ = os.Remove(backupMetaFile(p))
		_ = os.Remove(p + ".meta.json")
		// 主动删除也不能将未送达的记录标为成功。
		a.info(proto.EvInfo, "", "已删除 %s", p)
		out := proto.BackupStatus{On: cfg.On, Dir: backupDir(root), Items: []proto.BackupItemStatus{}, Files: listBackupFiles(root, b.Name)}
		populateBacklog(root, st, &out, nil)
		return a.result(proto.CodeOK, "", out)
	default:
		return a.result(proto.CodeBadInput, "未知的操作："+b.Action, nil)
	}
	return a.result(proto.CodeOK, "", a.backupStatus(root, cfg, st, b.Items))
}

func sameItems(x, y []proto.BackupItem) bool {
	bx, _ := json.Marshal(x)
	by, _ := json.Marshal(y)
	return string(bx) == string(by)
}

func backupPlan(items []proto.BackupItem) string {
	var p []string
	for _, it := range items {
		s := it.Name + "（" + calendarText(it.OnCalendar)
		if it.BeforeDeploy {
			s += "、部署前"
		}
		p = append(p, s+fmt.Sprintf("，留 %d 份）", it.Keep))
	}
	return strings.Join(p, "、")
}

func calendarText(c string) string {
	switch c {
	case "*-*-* 03:00:00":
		return "每天 3 点"
	case "hourly":
		return "每小时"
	case "Sun *-*-* 03:00:00":
		return "每周日 3 点"
	}
	return c
}

// strayBackupTimers 检查是否存在仍处于启用或运行状态的本目录备份定时器。
func strayBackupTimers(sys System, root string) ([]string, error) {
	if sys == nil {
		return nil, nil
	}
	prefix := backupUnitPrefix + rootHash(root) + "-"
	ents, err := os.ReadDir(sys.UnitDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("无法读取系统单元目录 %s：%w", sys.UnitDir(), err)
	}
	var active []string
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".timer") {
			if monitorTimerInUse(sys.UnitProps(name)) {
				active = append(active, name)
			}
		}
	}
	sort.Strings(active)
	return active, nil
}

// applyBackup 保存设置，装上开着的各项的定时器、去掉其余的（这个部署目录的）。
func (a *Agent) applyBackup(root string, cfg backupConfig) error {
	unlock, err := lockBackup(a.Sys, root)
	if err != nil {
		return fmt.Errorf("等别的备份结束超时：%w", err)
	}
	defer unlock()
	prev, err := loadBackupConfigWithSys(a.Sys, root)
	if err != nil {
		return err
	}
	cfg.EnabledAt = map[string]time.Time{}
	if cfg.On {
		for _, it := range cfg.Items {
			at := a.Sys.Now()
			if i := findItem(prev.Items, it.Name); prev.On && i >= 0 && prev.Items[i].OnCalendar == it.OnCalendar && !prev.EnabledAt[it.Name].IsZero() {
				at = prev.EnabledAt[it.Name]
			}
			cfg.EnabledAt[it.Name] = at
		}
	}
	if hasControlChar(root) || hasControlChar(cfg.Project) || hasControlChar(cfg.Target) {
		return errors.New("备份配置包含非法换行或控制字符")
	}
	for _, it := range cfg.Items {
		if hasControlChar(it.Name) || hasControlChar(it.OnCalendar) {
			return fmt.Errorf("备份项 %q 的名称或时间表达式包含非法换行或控制字符", it.Name)
		}
	}
	// 关闭时先停用并核对定时器，避免失败后把仍在工作的计划显示为已关闭。
	if cfg.On {
		if err := saveJSON0600(backupConfigPath(root), cfg); err != nil {
			return err
		}
	}
	want := map[string]bool{}
	if cfg.On {
		bin, err := a.selfCopy("ferry-backup")
		if err != nil {
			return err
		}
		for _, it := range cfg.Items {
			u := backupUnitBase(root, it.Name)
			want[u] = true
			head := fmt.Sprintf("%s — 由 ferry 生成：数据备份\n# backup root=%s name=%s project=%s target=%s\n", ManagedMarker, root, it.Name, cfg.Project, cfg.Target)
			svc := head + "[Unit]\nDescription=Ferry 数据备份 " + it.Name + "（" + cfg.Project + "）\nAfter=network-online.target\n\n" +
				"[Service]\nType=oneshot\nNice=10\nIOSchedulingClass=idle\nExecStart=" + bin + " backup-run " + systemdQuote(root) + " " + it.Name + "\n"
			timer := head + "[Unit]\nDescription=Ferry 数据备份 " + it.Name + "（定时）\n\n" +
				"[Timer]\nOnCalendar=" + it.OnCalendar + "\nPersistent=true\nRandomizedDelaySec=120\n\n[Install]\nWantedBy=timers.target\n"
			if err := a.installUnit("", u+".service", []byte(svc)); err != nil {
				return err
			}
			changed := !sameFile(a.unitPath(u+".timer"), []byte(timer))
			if err := a.installUnit("", u+".timer", []byte(timer)); err != nil {
				return err
			}
			if changed {
				if err := a.Sys.Systemctl("restart", u+".timer"); err != nil {
					return err
				}
			}
			if err := a.Sys.Systemctl("enable", "--now", u+".timer"); err != nil {
				return fmt.Errorf("打开定时器 %s 失败：%v", u, err)
			}
			if msg := timerFault(a.Sys.UnitProps(u + ".timer")); msg != "" {
				return fmt.Errorf("%s %s", u, msg)
			}
		}
	}
	prefix := backupUnitPrefix + rootHash(root) + "-"
	ents, err := os.ReadDir(a.Sys.UnitDir())
	if err != nil {
		return err
	}
	// 删除任何服务文件前，先停掉所有已移除的调度。
	for _, e := range ents {
		n := e.Name()
		base, timer := strings.CutSuffix(n, ".timer")
		if !timer || !strings.HasPrefix(n, prefix) || want[base] {
			continue
		}
		if err := a.disableTimer(n); err != nil {
			return err
		}
	}
	removed := false
	for _, e := range ents {
		n := e.Name()
		base := strings.TrimSuffix(strings.TrimSuffix(n, ".timer"), ".service")
		if !strings.HasPrefix(n, prefix) || want[base] {
			continue
		}
		if err := os.Remove(filepath.Join(a.Sys.UnitDir(), n)); err != nil {
			return err
		}
		removed = true
	}
	if removed {
		if err := a.Sys.Systemctl("daemon-reload"); err != nil {
			return err
		}
	}
	if !cfg.On {
		return saveJSON0600(backupConfigPath(root), cfg)
	}
	return nil
}

// systemdQuote 单元文件 ExecStart 里的一个参数（路径里有空格时）。
func systemdQuote(s string) string {
	if !strings.ContainsAny(s, " \t\"'\\") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func (a *Agent) backupStatus(root string, cfg backupConfig, st backupState, req []proto.BackupItem) proto.BackupStatus {
	out := proto.BackupStatus{
		On:    cfg.On,
		Dir:   backupDir(root),
		Items: []proto.BackupItemStatus{},
	}
	decisions := proto.BackupSpec{Project: cfg.Project, Target: cfg.Target, Items: req}
	if a.req != nil && a.req.Backup != nil {
		decisions.Project, decisions.Target = a.req.Backup.Project, a.req.Backup.Target
	}
	if len(decisions.Items) == 0 {
		decisions.Items = cfg.Items
	}
	populateBacklog(root, st, &out, &decisions)
	items := req
	if cfg.On {
		items = cfg.Items
	}
	files := listBackupFiles(root, "")
	// 若客户端请求一并返回文件列表（如桌面版备份弹窗），直接复用已扫出的 files，避免发第二次 RPC 与二次扫盘。
	if a.req != nil && a.req.Backup != nil && a.req.Backup.IncludeFiles {
		out.Files = files
	}
	// 开启定时备份时一次批量查询所有 timer 的 NextElapseUSecRealtime，替代 N 次串行 systemctl show --value（同时兼容 systemd 219）。
	var timerProps map[string]UnitProps
	if cfg.On {
		seenTimer := map[string]bool{}
		var timers []string
		addTimer := func(name string) {
			u := backupUnitBase(root, name) + ".timer"
			if !seenTimer[u] {
				seenTimer[u] = true
				timers = append(timers, u)
			}
		}
		for _, it := range items {
			addTimer(it.Name)
		}
		for _, it := range req {
			addTimer(it.Name)
		}
		if len(timers) > 0 {
			timerProps = a.Sys.UnitPropsMany(timers)
		}
	}
	add := func(it proto.BackupItem) proto.BackupItemStatus {
		s := proto.BackupItemStatus{BackupItem: it}
		runs := st.Runs[it.Name]
		if len(runs) > 0 {
			s.Last = &runs[len(runs)-1]
		}
		for i := len(runs) - 1; i >= 0; i-- {
			if runs[i].OK {
				s.LastOK = &runs[i]
				break
			}
		}
		for _, f := range files {
			if f.Item == it.Name {
				s.Count++
				s.Bytes += f.Size
			}
		}
		if cfg.On {
			managed := findItem(cfg.Items, it.Name) >= 0
			s.LastScheduled = scheduledSuccess(st, it.Name)
			if managed {
				tu := backupUnitBase(root, it.Name) + ".timer"
				s.TimerError = timerFault(timerProps[tu])
				if s.TimerError != "" {
					out.TimerError += it.Name + " " + s.TimerError + " "
				}
				if p, ok := timerProps[tu]; ok && p.NextElapse != "" {
					s.Next = sdNext(p.NextElapse)
				} else if p.Load == "" {
					// 极老或模拟系统未提供 NextElapse 字段时兼容回退
					if v, err := a.Sys.Shell("systemctl show -p NextElapseUSecRealtime --value "+tu+" 2>/dev/null", 10*time.Second); err == nil {
						s.Next = sdNext(v)
					}
				}
			}
			if i := findItem(req, it.Name); i < 0 {
				s.Removed = len(req) > 0
			} else {
				s.Changed = !sameItems([]proto.BackupItem{req[i]}, []proto.BackupItem{it})
			}
		}
		return s
	}
	for _, it := range items {
		out.Items = append(out.Items, add(it))
	}
	if cfg.On {
		for _, it := range req {
			if findItem(items, it.Name) < 0 {
				s := add(it)
				s.Changed = true
				out.Items = append(out.Items, s)
			}
		}
	} else {
		if stray, err := strayBackupTimers(a.Sys, root); err != nil {
			out.TimerError += err.Error() + " "
		} else if len(stray) > 0 {
			out.TimerError += fmt.Sprintf("数据备份已关闭，但定时器 %s 仍在使用 ", strings.Join(stray, "、"))
		}
	}
	out.TimerError = strings.TrimSpace(out.TimerError)
	return out
}

// backupFileSortKey 优先提取备份文件名中内嵌的 19 位 UTC UnixNano 时间戳（免疫夏令时回拨与本地时钟偏移）；
// 其次解析旧格式文件名中的 YYYYMMDD-HHMMSS 时间戳（避免拉取/重传旧备份时因 ModTime=now 导致轮换误删新备份）；
// 均不存在时才回退到 fallback（如文件 ModTime 或远端 Modified）。
func backupFileSortKey(name string, fallback time.Time) int64 {
	// 文件名形如：<item>-YYYYMMDD-HHMMSS_<19位UnixNano><8位hex>[-pre-restore].ext[.age]
	if idx := strings.LastIndexByte(name, '_'); idx >= 0 {
		rest := name[idx+1:]
		if len(rest) >= 19 {
			digits := rest[:19]
			allDigit := true
			for i := 0; i < 19; i++ {
				if digits[i] < '0' || digits[i] > '9' {
					allDigit = false
					break
				}
			}
			if allDigit {
				if ns, err := strconv.ParseInt(digits, 10, 64); err == nil && ns > 0 {
					return ns
				}
			}
		}
	}
	// 兼容旧格式文件名：<item>-YYYYMMDD-HHMMSS[-pre-restore].ext[.age]
	// 从右向左扫描并校验前后分隔符边界，避免备份项名称中包含日期片段（如 db-20240101-000000）干扰轮换排序。
	for i := len(name) - 15; i >= 0; i-- {
		if name[i+8] != '-' {
			continue
		}
		if i > 0 && name[i-1] != '-' {
			continue
		}
		if i+15 < len(name) && name[i+15] != '.' && name[i+15] != '-' {
			continue
		}
		cand := name[i : i+15]
		if t, err := time.ParseInLocation("20060102-150405", cand, time.Local); err == nil {
			return t.UnixNano()
		}
	}
	if !fallback.IsZero() {
		return fallback.UnixNano()
	}
	return 0
}

type backupListErr struct {
	Item string
	Err  error
}

// listBackupFiles 备份文件，新的在前。name 空 = 全部。
func listBackupFiles(root, name string) []proto.BackupFile {
	out, _ := listBackupFilesChecked(root, name)
	return out
}

// listBackupFilesChecked 同 listBackupFiles，但严格暴露目录不可读、非目录或 Stat 失败错误（不吞错返回空列表）。
func listBackupFilesChecked(root, name string) ([]proto.BackupFile, error) {
	files, errs := listBackupFilesDetailed(root, name, nil)
	if len(errs) > 0 {
		return nil, errs[0].Err
	}
	return files, nil
}

// listBackupFilesDetailed 扫描备份目录，既保留全部健康条目的文件列表，又完整收集受损/非目录/不可读条目的错误。
func listBackupFilesDetailed(root, name string, knownItems []proto.BackupItem) ([]proto.BackupFile, []backupListErr) {
	out := []proto.BackupFile{}
	var errs []backupListErr
	bdir := backupDir(root)
	scanItemDir := func(itemName, itemDir string) {
		st, serr := os.Stat(itemDir)
		if serr != nil {
			if os.IsNotExist(serr) {
				return
			}
			errs = append(errs, backupListErr{Item: itemName, Err: fmt.Errorf("读取备份目录 %s 失败：%w", itemDir, serr)})
			return
		}
		if !st.IsDir() {
			errs = append(errs, backupListErr{Item: itemName, Err: fmt.Errorf("备份路径不是目录：%s", itemDir)})
			return
		}
		ents, err := os.ReadDir(itemDir)
		if err != nil {
			errs = append(errs, backupListErr{Item: itemName, Err: fmt.Errorf("读取备份目录 %s 失败：%w", itemDir, err)})
			return
		}
		for _, e := range ents {
			if !proto.ValidBackupFile(itemName, e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				errs = append(errs, backupListErr{Item: itemName, Err: fmt.Errorf("读取备份文件 %s/%s 状态失败：%w", itemName, e.Name(), err)})
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			p := filepath.Join(itemDir, e.Name())
			bf := proto.BackupFile{Item: itemName, Name: e.Name(), Path: filepath.ToSlash(p), Size: info.Size(), Time: info.ModTime()}
			if m, ok := readBackupMeta(p); ok {
				bf.SHA256 = m.SHA256
				bf.EncryptedMode = m.EncryptedMode
			}
			out = append(out, bf)
		}
	}

	sortFiles := func() {
		sort.Slice(out, func(i, j int) bool {
			ki := backupFileSortKey(out[i].Name, out[i].Time)
			kj := backupFileSortKey(out[j].Name, out[j].Time)
			if ki != kj {
				return ki > kj
			}
			return out[i].Name > out[j].Name
		})
	}

	if name != "" {
		itemDir := backupItemDir(root, name)
		if _, serr := os.Stat(itemDir); serr != nil && os.IsNotExist(serr) {
			if bst, berr := os.Stat(bdir); berr != nil {
				if !os.IsNotExist(berr) {
					errs = append(errs, backupListErr{Item: name, Err: fmt.Errorf("读取备份目录 %s 失败：%w", bdir, berr)})
				}
			} else if !bst.IsDir() {
				errs = append(errs, backupListErr{Item: name, Err: fmt.Errorf("备份路径不是目录：%s", bdir)})
			}
			return out, errs
		}
		scanItemDir(name, itemDir)
		sortFiles()
		return out, errs
	}

	bst, berr := os.Stat(bdir)
	if berr != nil {
		if os.IsNotExist(berr) {
			return out, nil
		}
		return out, []backupListErr{{Item: "", Err: fmt.Errorf("读取备份目录 %s 失败：%w", bdir, berr)}}
	}
	if !bst.IsDir() {
		return out, []backupListErr{{Item: "", Err: fmt.Errorf("备份路径不是目录：%s", bdir)}}
	}
	dirs, err := os.ReadDir(bdir)
	if err != nil {
		return out, []backupListErr{{Item: "", Err: fmt.Errorf("读取备份目录 %s 失败：%w", bdir, err)}}
	}
	known := make(map[string]bool, len(knownItems))
	for _, it := range knownItems {
		if it.Name != "" {
			known[it.Name] = true
		}
	}
	seen := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		entryName := d.Name()
		seen[entryName] = true
		if !d.IsDir() {
			// backups/ 目录下除隐藏临时文件外只应存放各备份项子目录；任何普通文件/符号链接占用了备份项路径都必须报错。
			if strings.HasPrefix(entryName, ".") {
				continue
			}
			errs = append(errs, backupListErr{Item: entryName, Err: fmt.Errorf("备份路径不是目录：%s", backupItemDir(root, entryName))})
			continue
		}
		scanItemDir(entryName, backupItemDir(root, entryName))
	}
	sortFiles()
	return out, errs
}

func backupFilePath(root, name, file string) (string, error) {
	if !proto.ValidBackupFile(name, file) {
		return "", fmt.Errorf("不是 %s 的备份文件：%s", name, file)
	}
	p := filepath.Join(backupItemDir(root, name), file)
	if info, err := os.Lstat(p); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("没有这份备份：%s", p)
	}
	return p, nil
}

// 在同一文件句柄上计算压缩文件摘要、读取完整 gzip 流，避免两次读盘得到不同版本。
func verifyArchive(p, item, name string) proto.BackupVerifyResult {
	return verifyArchiveCancelable(p, item, name, nil)
}

func verifyArchiveCancelable(p, item, name string, wrap func(io.Reader) io.Reader) proto.BackupVerifyResult {
	res := proto.BackupVerifyResult{Item: item, File: name, State: "failed"}
	m, err := checkedBackupMeta(p)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.ExpectedSHA = m.SHA256
	f, err := os.Open(p)
	if err != nil {
		res.Error = "读取文件失败：" + err.Error()
		return res
	}
	defer f.Close()
	var src io.Reader = f
	if wrap != nil {
		src = wrap(src)
	}
	h := sha256.New()
	reader := io.TeeReader(src, h)
	gz, gzipErr := gzip.NewReader(reader)
	if gzipErr == nil {
		_, gzipErr = io.Copy(io.Discard, gz)
		gz.Close()
	}
	if errors.Is(gzipErr, errCanceled) {
		res.Error = errCanceled.Error()
		return res
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
		if errors.Is(err, errCanceled) {
			res.Error = errCanceled.Error()
			return res
		}
		res.Error = "读取文件失败：" + err.Error()
		return res
	}
	res.ActualSHA = hex.EncodeToString(h.Sum(nil))
	res.GzipOK = gzipErr == nil
	var issues []string
	if m.SHA256 != "" && !strings.EqualFold(m.SHA256, res.ActualSHA) {
		issues = append(issues, "SHA-256 校验和不匹配")
	}
	if gzipErr != nil {
		issues = append(issues, "gzip 完整性校验失败："+gzipErr.Error())
	}
	if len(issues) > 0 {
		res.Error = strings.Join(issues, "；")
		return res
	}
	res.OK = true
	res.State = "matched"
	if m.SHA256 == "" {
		res.State = "readable"
	}
	return res
}

// backupVerify 校验本地备份文件的 SHA-256 与 gzip 完整性（不触碰线上数据）。
func (a *Agent) backupVerify(root string, cfg backupConfig, st backupState, b *proto.BackupSpec) int {
	var targets []proto.BackupFile
	var listErrs []backupListErr
	if b.File != "" {
		p, err := backupFilePath(root, b.Name, b.File)
		if err != nil {
			return a.result(proto.CodeBadInput, err.Error(), nil)
		}
		targets = []proto.BackupFile{{Item: b.Name, Name: b.File, Path: filepath.ToSlash(p)}}
	} else {
		knownItems := append([]proto.BackupItem(nil), cfg.Items...)
		knownItems = append(knownItems, b.Items...)
		targets, listErrs = listBackupFilesDetailed(root, b.Name, knownItems)
	}
	results := make([]proto.BackupVerifyResult, 0, len(targets)+len(listErrs))
	failed := 0
	for _, le := range listErrs {
		failed++
		a.fail(proto.EvFail, "", "列出本地备份失败（%s）：%v", le.Item, le.Err)
		results = append(results, proto.BackupVerifyResult{
			Item:  le.Item,
			File:  "(目录读取失败)",
			State: "failed",
			Error: le.Err.Error(),
		})
	}
	for _, bf := range targets {
		if a.canceled() {
			return a.result(proto.CodeFailed, errCanceled.Error(), nil)
		}
		p := filepath.FromSlash(bf.Path)
		res := verifyArchiveCancelable(p, bf.Item, bf.Name, a.cancelable)
		if a.canceled() {
			return a.result(proto.CodeFailed, errCanceled.Error(), nil)
		}
		switch res.State {
		case "failed":
			failed++
			a.fail(proto.EvFail, "", "校验失败 %s/%s：%s", bf.Item, bf.Name, res.Error)
		case "readable":
			a.warn(proto.EvWarn, "", "%s/%s 仅确认 gzip 可读，缺少原始 SHA-256 摘要", bf.Item, bf.Name)
		default:
			a.info(proto.EvInfo, "", "已匹配记录摘要 %s/%s（sha256:%s）", bf.Item, bf.Name, res.ActualSHA[:12])
		}
		results = append(results, res)
	}
	out := a.backupStatus(root, cfg, st, b.Items)
	out.Verified = results
	if failed > 0 {
		return a.result(proto.CodeFailed, fmt.Sprintf("校验发现 %d 项备份异常", failed), out)
	}
	return a.result(proto.CodeOK, "", out)
}

// backupRetryUpload 补传待重传队列中上次上传失败的异地备份。
func (a *Agent) backupRetryUpload(root string, cfg backupConfig, b *proto.BackupSpec) int {
	items := b.Items
	if len(items) == 0 {
		items = cfg.Items
	}
	unlock, err := lockBackup(a.Sys, root)
	if err != nil {
		return a.result(proto.CodeFailed, "等别的备份结束超时："+err.Error(), nil)
	}
	defer unlock()
	retried, succeeded, lastErr := a.retryPendingUploads(root, items, b.Name)
	st, err := loadBackupState(root)
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	out := a.backupStatus(root, cfg, st, b.Items)
	if retried == 0 && lastErr == nil {
		a.info(proto.EvInfo, "", "没有待补传的异地备份")
		return a.result(proto.CodeOK, "", out)
	}
	if lastErr != nil {
		return a.result(proto.CodeFailed, fmt.Sprintf("补传完成：成功 %d/%d，仍有失败：%v", succeeded, retried, lastErr), out)
	}
	a.info(proto.EvInfo, "", "已全部补传 %d 份异地备份", succeeded)
	return a.result(proto.CodeOK, "", out)
}

// 在持有备份锁时检查历史，长时间备份后再读一次，保留期间写入的异地送达记录。
func (a *Agent) runAndRecordBackup(root string, it proto.BackupItem, reason, suffix, protect string) (proto.BackupRun, error) {
	if _, err := loadBackupState(root); err != nil {
		return proto.BackupRun{}, err
	}
	r := a.runBackup(root, it, reason, suffix, protect)
	if err := a.recordRun(root, it.Name, r); err != nil {
		return r, fmt.Errorf("%s备份 %s 记录失败：%w", reason, it.Name, err)
	}
	return r, nil
}

func (a *Agent) recordRun(root, name string, r proto.BackupRun) error {
	st, err := loadBackupState(root)
	if err != nil {
		return err
	}
	runs := append(st.Runs[name], r)
	if len(runs) > 20 {
		runs = runs[len(runs)-20:]
	}
	st.Runs[name] = runs
	if r.OK && r.Reason == "定时" {
		if st.Scheduled == nil {
			st.Scheduled = map[string]time.Time{}
		}
		st.Scheduled[name] = r.Time
	}
	return saveJSON0600(backupStatePath(root), st)
}

// ---------------------------------------------------------------- 备份

// countWriter 数一共写了多少（压缩前的大小：备份是不是空的）。
type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// runBackup 先写临时文件，再登记待上传、发布归档和轮换。protect 是正在恢复的源文件。
func (a *Agent) runBackup(root string, it proto.BackupItem, reason, suffix, protect string) proto.BackupRun {
	start := a.Sys.Now()
	r := proto.BackupRun{Time: start, Reason: reason}
	fail := func(err error) proto.BackupRun {
		r.Error = err.Error()
		r.Sec = a.Sys.Now().Sub(start).Seconds()
		return r
	}
	dir := backupItemDir(root, it.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail(err)
	}
	os.Chmod(backupDir(root), 0o700)
	id, err := randomHex(8)
	if err != nil {
		return fail(err)
	}
	// 下划线的排序在旧文件扩展名和 pre-restore 后缀之后，同秒轮换优先保留新文件；统一取 start.UnixNano() 并保持单调递增。
	a.mu.Lock()
	ns := start.UnixNano()
	if ns <= a.lastBackupNS {
		ns = a.lastBackupNS + 1
	}
	a.lastBackupNS = ns
	a.mu.Unlock()
	name := fmt.Sprintf("%s-%s_%019d%s%s%s", it.Name, start.Format("20060102-150405"), ns, id, suffix, backupExt(it.Kind))
	if name == protect {
		return fail(errors.New("恢复前快照与源文件同名，请稍后重试"))
	}
	part := filepath.Join(dir, "."+name+".part")
	f, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(err)
	}
	defer os.Remove(part)
	hash := sha256.New()
	gz := gzip.NewWriter(io.MultiWriter(f, hash))
	cw := &countWriter{w: gz}
	switch it.Kind {
	case "paths":
		err = writePathsTar(cw, it.Paths)
	case "sqlite":
		err = a.backupSQLite(dir, it, cw)
	default:
		var env []string
		if env, err = backupEnv(it); err == nil {
			err = a.Sys.Pipe(dumpCommand(it, env, false), env, nil, cw, 6*time.Hour)
		}
	}
	if err == nil && cw.n == 0 {
		err = errors.New("备份出来的内容是空的")
	}
	if cerr := gz.Close(); err == nil {
		err = cerr
	}
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fail(err)
	}
	final := filepath.Join(dir, name)
	info, err := os.Stat(part)
	if err != nil {
		return fail(err)
	}
	r.File, r.Size, r.SHA256 = name, info.Size(), hex.EncodeToString(hash.Sum(nil))
	upload := it.Upload != nil && uploadReasons[reason]
	if upload {
		if err := registerUploadWithMtime(root, it, r, info.ModTime().UnixNano()); err != nil {
			return fail(err)
		}
	}
	// 临时文件和目标同目录，硬链接原子发布，已有同名文件时绝不替换。
	if err := linkBackupFile(part, final); err != nil {
		linkErr := fmt.Errorf("提交备份失败：%w", err)
		if upload {
			if _, stErr := os.Lstat(final); os.IsNotExist(stErr) {
				if rbErr := unregisterPendingUpload(root, it.Name, name); rbErr != nil {
					linkErr = errors.Join(linkErr, fmt.Errorf("回滚待补传登记失败：%w", rbErr))
				}
			}
		}
		return fail(linkErr)
	}
	if err := syncBackupDir(dir); err != nil {
		return fail(err)
	}
	if err := writeBackupMeta(final, backupFileMeta{Item: it.Name, File: name, Kind: it.Kind, SHA256: r.SHA256, Size: r.Size, CreatedAt: start}); err != nil {
		return fail(fmt.Errorf("已保存 %s，但写入 SHA-256 元数据失败，暂停轮换：%w", name, err))
	}
	r.OK = true
	r.Sec = a.Sys.Now().Sub(start).Seconds()
	if upload {
		a.uploadBackup(root, it, &r)
	}
	if err := pruneBackups(root, it.Name, max(1, it.Keep), name, protect); err != nil {
		a.warn(proto.EvWarn, "", "保留现有备份，轮换未完成：%v", err)
	}
	return r
}

// 待补传副本单独保留，不占用普通 keep 配额。队列不可读时禁止清理。
func pruneBackups(root, name string, keep int, keepAlso, protect string) error {
	list, err := loadPendingUploads(root)
	if err != nil {
		return err
	}
	pending := map[string]bool{}
	for _, q := range list {
		if q.Item == name {
			pending[q.File] = true
		}
	}
	files, err := listBackupFilesChecked(root, name)
	if err != nil {
		return err
	}
	n := 0
	for _, f := range files {
		if pending[f.Name] {
			continue
		}
		if f.Name == keepAlso || f.Name == protect || n < keep {
			n++
			continue
		}
		p := filepath.FromSlash(f.Path)
		if err := os.Remove(p); err != nil {
			return err
		}
		os.Remove(backupMetaFile(p))
		os.Remove(p + ".meta.json")
	}
	return nil
}

// backupEnv envFile 里的变量（数据库密码等），NAME=VALUE。
func backupEnv(it proto.BackupItem) ([]string, error) {
	var out []string
	for _, p := range it.EnvFiles {
		vars, err := readEnvFile(p)
		if err != nil {
			return nil, fmt.Errorf("读不了 envFile %s：%v", p, err)
		}
		keys := make([]string, 0, len(vars))
		for k := range vars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = append(out, k+"="+vars[k])
		}
	}
	return out, nil
}

// linkBackupFile 本地备份原子发布硬链接钩子（测试可替换以模拟不支持硬链接的文件系统或配额错误）。
var linkBackupFile = os.Link

// mongoConfigWrappedCmd 将 MongoDB 敏感凭据（MONGO_URI 或 MONGO_PASSWORD）通过 0600 私有临时 YAML 文件
// 与 --config 传入 mongodump/mongorestore，避免明文密码或连接串出现在进程命令行 argv（ps / /proc/<pid>/cmdline）中。
func mongoConfigWrappedCmd(cmdPrefix, cmdSuffix, envVar, yamlKey string) string {
	return fmt.Sprintf(
		`umask 077; _cfg=""; trap 'rm -f "$_cfg"' EXIT HUP INT TERM; set --; `+
			`if [ -n "$%s" ]; then `+
			`_cfg=$(mktemp "${TMPDIR:-/tmp}/.ferry-mongo.XXXXXX" 2>/dev/null) || { _cfg="${TMPDIR:-/tmp}/.ferry-mongo.$$"; (set -C; : >"$_cfg") || exit 1; }; `+
			`_sq="'"; _s=$%s; { printf "%s: '"; while :; do case "$_s" in *"$_sq"*) printf "%%s''" "${_s%%%%"$_sq"*}"; _s=${_s#*"$_sq"} ;; *) printf "%%s" "$_s"; break ;; esac; done; printf "'\n"; } >"$_cfg"; `+
			`set -- --config "$_cfg"; `+
			`fi; `+
			`%s "$@"%s; _rc=$?; rm -f "$_cfg"; exit $_rc`,
		envVar, envVar, yamlKey, cmdPrefix, cmdSuffix,
	)
}

// redisContainerRestoreScript 在容器内通过同目录随机临时文件流式写入、保留权限属主、sync 落盘并 mv -f 原子替换 dump.rdb，
// 避免 cat > dump.rdb 原地截断导致中途失败毁损线上 RDB。
func redisContainerRestoreScript(dataDir string) string {
	dir := path.Clean(strings.ReplaceAll(or(dataDir, "/data"), "\\", "/"))
	if !strings.HasPrefix(dir, "/") {
		dir = "/" + dir
	}
	dst := path.Join(dir, "dump.rdb")
	q := shellQuote
	return fmt.Sprintf(
		`set -e; _dir=%s; _dst=%s; `+
			`if [ -L "$_dst" ]; then echo "拒绝覆盖符号链接 $_dst" >&2; exit 1; fi; `+
			`mkdir -p "$_dir"; `+
			`_tmp=$(mktemp "$_dir/.ferry-dump.rdb.XXXXXX" 2>/dev/null) || { _tmp="$_dir/.ferry-dump.rdb.$$"; (umask 077; set -C; : >"$_tmp"); }; `+
			`trap 'rm -f "$_tmp"' EXIT HUP INT TERM; `+
			`chmod 600 "$_tmp" 2>/dev/null || true; `+
			`cat > "$_tmp"; `+
			`if [ -f "$_dst" ]; then `+
			`chmod --reference="$_dst" "$_tmp" 2>/dev/null || { _m=$(stat -c '%%a' "$_dst" 2>/dev/null) && [ -n "$_m" ] && chmod "$_m" "$_tmp" 2>/dev/null; } || true; `+
			`chown --reference="$_dst" "$_tmp" 2>/dev/null || { _o=$(stat -c '%%u:%%g' "$_dst" 2>/dev/null) && [ -n "$_o" ] && chown "$_o" "$_tmp" 2>/dev/null; } || true; `+
			`else `+
			`chmod 640 "$_tmp" 2>/dev/null || true; `+
			`chown --reference="$_dir" "$_tmp" 2>/dev/null || { _o=$(stat -c '%%u:%%g' "$_dir" 2>/dev/null) && [ -n "$_o" ] && chown "$_o" "$_tmp" 2>/dev/null; } || true; `+
			`fi; `+
			`sync "$_tmp" 2>/dev/null || sync 2>/dev/null || true; `+
			`mv -f "$_tmp" "$_dst"; `+
			`sync "$_dir" 2>/dev/null || true; `+
			`trap - EXIT HUP INT TERM`,
		q(dir), q(dst),
	)
}

// dumpCommand 备份（restore 为 false）或恢复的命令。数据库在容器里时在容器里执行，
// 密码没写在 envFile 里就用容器自己的 MYSQL_ROOT_PASSWORD / POSTGRES_PASSWORD（1Panel、官方镜像都有）。
func dumpCommand(it proto.BackupItem, env []string, restore bool) string {
	q := shellQuote
	var inner, pwVar, pwFallback string
	useExec := true
	switch it.Kind {
	case "command":
		if restore {
			return it.Restore
		}
		return it.Command
	case "mysql":
		user := or(it.User, "root")
		flags := " -u " + q(user)
		if it.Container == "" || it.Host != "" {
			flags += " -h " + q(or(it.Host, "127.0.0.1")) + fmt.Sprintf(" -P %d", orInt(it.Port, 3306))
		} else if it.Port > 0 {
			flags += " -h 127.0.0.1" + fmt.Sprintf(" -P %d", it.Port)
		}
		db := " " + q(it.Database)
		if it.Database == "*" { // 全部库
			db = ""
			if !restore {
				db = " --all-databases"
			}
		}
		client, dump := `"$(command -v mysql || command -v mariadb || echo mysql)"`, `"$(command -v mysqldump || command -v mariadb-dump || echo mysqldump)"`
		if it.Bin != "" {
			client, dump = q(it.Bin+"/mysql"), q(it.Bin+"/mysqldump")
		}
		if restore {
			inner = client + flags + db
		} else {
			gtid := `$(` + dump + ` --help 2>/dev/null | grep -q -- '--set-gtid-purged' && echo '--set-gtid-purged=OFF')`
			inner = dump + " --single-transaction --quick --routines --triggers --events --hex-blob " + gtid + flags + db
		}
		pwVar, pwFallback = "MYSQL_PWD", "$MYSQL_ROOT_PASSWORD"
		if user != "root" {
			pwFallback = "$MYSQL_PASSWORD"
		}
	case "postgres":
		user := q(or(it.User, "postgres"))
		if it.User == "" && it.Container != "" {
			user = `"${POSTGRES_USER:-postgres}"`
		}
		flags := " -U " + user
		if it.Container == "" || it.Host != "" {
			flags += " -h " + q(or(it.Host, "127.0.0.1")) + fmt.Sprintf(" -p %d", orInt(it.Port, 5432))
		} else if it.Port > 0 {
			flags += fmt.Sprintf(" -p %d", it.Port)
		}
		prog := func(n string) string { // 写了 bin 时用那个目录里的
			if it.Bin == "" {
				return n
			}
			return q(it.Bin + "/" + n)
		}
		switch {
		case it.Database == "*" && restore: // 全部库：pg_dumpall 的输出连 postgres 库执行
			inner = prog("psql") + " -q" + flags + " -d postgres"
		case it.Database == "*":
			inner = prog("pg_dumpall") + " --clean --if-exists" + flags
		case restore:
			inner = prog("psql") + " -q -v ON_ERROR_STOP=1" + flags + " -d " + q(it.Database)
		default:
			inner = prog("pg_dump") + " --clean --if-exists" + flags + " " + q(it.Database)
		}
		pwVar, pwFallback = "PGPASSWORD", "$POSTGRES_PASSWORD"
	case "redis":
		cli := "redis-cli"
		if it.Bin != "" {
			cli = q(it.Bin + "/redis-cli")
		}
		flags := ""
		if it.Container == "" || it.Host != "" {
			flags += " -h " + q(or(it.Host, "127.0.0.1")) + fmt.Sprintf(" -p %d", orInt(it.Port, 6379))
		} else if it.Port > 0 {
			flags += fmt.Sprintf(" -p %d", it.Port)
		}
		if it.User != "" {
			flags += " --user " + q(it.User)
		}
		if restore {
			inner = redisContainerRestoreScript(it.DataDir)
			useExec = false
		} else {
			inner = cli + flags + " --rdb -"
			pwVar, pwFallback = "REDISCLI_AUTH", "$REDIS_PASSWORD"
		}
	case "mongodb":
		prog := func(n string) string {
			if it.Bin == "" {
				return n
			}
			return q(it.Bin + "/" + n)
		}
		hasURI := false
		hasPass := false
		for _, kv := range env {
			k, _, _ := strings.Cut(kv, "=")
			if k == "MONGO_URI" {
				hasURI = true
			}
			if k == "MONGO_PASSWORD" {
				hasPass = true
			}
		}
		flags := ""
		secretEnv, secretKey := "", ""
		if hasURI {
			secretEnv, secretKey = "MONGO_URI", "uri"
		} else {
			if it.Container == "" || it.Host != "" {
				flags += " --host " + q(or(it.Host, "127.0.0.1")) + fmt.Sprintf(" --port %d", orInt(it.Port, 27017))
			} else if it.Port > 0 {
				flags += fmt.Sprintf(" --port %d", it.Port)
			}
			if it.User != "" {
				flags += " --username " + q(it.User)
				if hasPass || it.Container != "" {
					secretEnv, secretKey = "MONGO_PASSWORD", "password"
				}
				flags += " --authenticationDatabase " + q(or(it.AuthSource, "admin"))
			}
		}
		if it.Database != "" && it.Database != "*" {
			if restore {
				flags += " --nsInclude=" + q(it.Database+".*")
			} else {
				flags += " --db " + q(it.Database)
			}
		}
		cmdPrefix := prog("mongodump") + " --archive"
		if restore {
			cmdPrefix = prog("mongorestore") + " --archive --drop"
		}
		if secretEnv != "" {
			inner = mongoConfigWrappedCmd(cmdPrefix, flags, secretEnv, secretKey)
			useExec = false
		} else {
			inner = cmdPrefix + flags
		}
		pwVar, pwFallback = "MONGO_PASSWORD", "$MONGO_INITDB_ROOT_PASSWORD"
	}
	if it.Container == "" {
		return inner
	}
	// 容器里：envFile 里的变量用 -e 传进去
	var es string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		es += " -e " + q(k)
	}
	var script string
	switch {
	case pwVar == "":
		script = inner
	case useExec:
		script = fmt.Sprintf(`p="${%s:-%s}"; [ -n "$p" ] && export %s="$p"; exec %s`, pwVar, pwFallback, pwVar, inner)
	default:
		script = fmt.Sprintf(`p="${%s:-%s}"; [ -n "$p" ] && export %s="$p"; %s`, pwVar, pwFallback, pwVar, inner)
	}
	return "docker exec -i" + es + " " + q(it.Container) + " sh -c " + q(script)
}

func (a *Agent) sqliteCLIBin(it proto.BackupItem) (string, bool) {
	bin := "sqlite3"
	if it.Bin != "" {
		bin = filepath.Join(it.Bin, "sqlite3")
	}
	if _, serr := a.Sys.Shell("command -v "+shellQuote(bin)+" >/dev/null 2>&1", 10*time.Second); serr == nil {
		if it.Bin != "" {
			if _, stErr := os.Stat(bin); stErr == nil {
				return bin, true
			}
		} else if out, _ := a.Sys.Shell("command -v sqlite3 2>/dev/null", 10*time.Second); strings.TrimSpace(out) != "" {
			return bin, true
		}
	}
	return "", false
}

func (a *Agent) checkSQLiteQuickCheck(bin, dbPath string) error {
	if bin == "" {
		return nil
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return err
	}
	u := url.URL{Path: filepath.ToSlash(abs)}
	uri := "file:" + u.EscapedPath() + "?mode=ro&immutable=1"
	defer func() {
		for _, suf := range []string{"-wal", "-shm", "-journal"} {
			_ = os.Remove(dbPath + suf)
		}
	}()
	const sqlCmd = "PRAGMA trusted_schema=OFF; PRAGMA quick_check;"
	// 使用 SQLite 只读 immutable URI 与 trusted_schema=OFF，杜绝 WAL 库产生残留 -wal/-shm 伴随文件及不受信任 schema 执行面。
	out, err := a.Sys.Shell(shellQuote(bin)+" -readonly "+shellQuote(uri)+" "+shellQuote(sqlCmd), 10*time.Minute)
	if err != nil && strings.Contains(strings.ToLower(err.Error()+out), "unknown option") {
		out, err = a.Sys.Shell(shellQuote(bin)+" "+shellQuote(uri)+" "+shellQuote(sqlCmd), 10*time.Minute)
	}
	if err != nil {
		return fmt.Errorf("sqlite3 PRAGMA quick_check 失败：%v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		return fmt.Errorf("SQLite 完整性校验未通过（PRAGMA quick_check）：%s", strings.TrimSpace(out))
	}
	return nil
}

// backupSQLite 优先调用 sqlite3 ".backup" 生成在线一致性快照并执行 quick_check（兼容 WAL 模式），
// 无 sqlite3 时拒绝带非空 WAL / rollback journal 的直拷，并将单次拷贝快照落盘校验后输出，彻底消除校验-拷贝 TOCTOU。
func (a *Agent) backupSQLite(workDir string, it proto.BackupItem, w io.Writer) error {
	src := it.SQLitePath
	if src == "" {
		return errors.New("未配置 sqlite.path")
	}
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("找不到 SQLite 文件 %s：%v", src, err)
	}
	if info.IsDir() {
		return fmt.Errorf("sqlite.path 是目录不是文件：%s", src)
	}
	bin, hasCLI := a.sqliteCLIBin(it)
	snap := filepath.Join(workDir, fmt.Sprintf(".sqlite-snap-%d.db", a.Sys.Now().UnixNano()))
	if hasCLI {
		if strings.ContainsAny(snap, "\r\n\x00'\"") {
			return fmt.Errorf("SQLite 快照路径包含非法字符：%q", snap)
		}
		defer os.Remove(snap)
		// 对含空格路径使用 SQLite 点命令双引号转义，防止 .backup 参数截断或注入
		dotArg := `.backup "` + strings.ReplaceAll(strings.ReplaceAll(snap, `\`, `\\`), `"`, `\"`) + `"`
		cmd := shellQuote(bin) + " " + shellQuote(src) + " " + shellQuote(dotArg)
		if _, err := a.Sys.Shell(cmd, 30*time.Minute); err != nil {
			return fmt.Errorf("sqlite3 .backup 失败：%v", err)
		}
		if err := a.checkSQLiteQuickCheck(bin, snap); err != nil {
			return err
		}
		if err := validateSQLiteFile(snap); err != nil {
			return fmt.Errorf("SQLite 快照校验失败：%w", err)
		}
		f, err := os.Open(snap)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	}

	// 无 sqlite3 CLI：检查非空 -wal 或 -journal，且不吞掉权限类 Stat 错误。
	for _, sidecar := range []struct {
		suffix string
		label  string
	}{{"-wal", "WAL 日志"}, {"-journal", "回滚日志"}} {
		fi, serr := os.Stat(src + sidecar.suffix)
		if serr != nil && !os.IsNotExist(serr) {
			return fmt.Errorf("检查 SQLite %s %s%s 失败：%w", sidecar.label, src, sidecar.suffix, serr)
		}
		if serr == nil && fi.Size() > 0 {
			return fmt.Errorf("检测到非空%s %s%s（%d 字节），但服务器未安装 sqlite3，无法安全生成一致性快照，请先安装 sqlite3", sidecar.label, src, sidecar.suffix, fi.Size())
		}
	}
	// 单次读取落盘到工作目录临时快照，核验源库读取期间未变更，再对同一份快照做全页结构校验后写入归档。
	sf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sf.Close()
	st1, err := sf.Stat()
	if err != nil {
		return err
	}
	if !st1.Mode().IsRegular() {
		return fmt.Errorf("SQLite 路径不是普通文件：%s", src)
	}
	defer os.Remove(snap)
	tf, err := os.OpenFile(snap, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, cerr := io.Copy(tf, io.LimitReader(sf, st1.Size()+1))
	closeErr := tf.Close()
	if cerr != nil {
		return cerr
	}
	if closeErr != nil {
		return closeErr
	}
	st2, serr := sf.Stat()
	if serr != nil {
		return fmt.Errorf("校验 SQLite 源库状态失败：%w", serr)
	}
	if n != st1.Size() || st2.Size() != st1.Size() || !st2.ModTime().Equal(st1.ModTime()) {
		return fmt.Errorf("备份期间 SQLite 源库 %s 发生变化，已中止以防生成损坏快照（建议安装 sqlite3 使用在线 .backup）", src)
	}
	// 复制完成后再次确认期间未产生 -wal / -journal
	for _, suf := range []string{"-wal", "-journal"} {
		if fi, werr := os.Stat(src + suf); werr == nil && fi.Size() > 0 {
			return fmt.Errorf("备份期间检测到活跃 SQLite 事务日志 %s%s，已中止以防生成不一致快照", src, suf)
		}
	}
	if err := validateSQLiteFile(snap); err != nil {
		return fmt.Errorf("SQLite 源库校验失败：%w", err)
	}
	vf, err := os.Open(snap)
	if err != nil {
		return err
	}
	defer vf.Close()
	_, err = io.Copy(w, vf)
	return err
}

// restoreSQLite 原子恢复 SQLite 数据库文件：拒绝符号链接/非普通文件，在 os.OpenRoot 内以 fd 级设置权限与属主
// （目标缺失时继承父目录属主且不吞错），完成全页结构校验与 immutable 只读 quick_check 后隔离旧伴随文件并原子替换。
func (a *Agent) restoreSQLite(r io.Reader, it proto.BackupItem) error {
	dst := it.SQLitePath
	if dst == "" {
		return errors.New("未配置 sqlite.path")
	}
	parentDir := filepath.Dir(dst)
	baseName := filepath.Base(dst)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o640)
	var owner Ownership
	hasOwner := false
	if fi, err := os.Lstat(dst); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return fmt.Errorf("拒绝覆盖符号链接或非普通文件 %s", dst)
		}
		mode = fi.Mode().Perm() &^ 0o002
		if ow, oerr := a.Sys.Ownership(dst); oerr == nil {
			owner, hasOwner = ow, true
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if ow, oerr := a.Sys.Ownership(parentDir); oerr == nil {
		// 原库文件缺失重建时继承父目录属主，避免落盘为 root:root 导致非 root 应用无权读写。
		owner, hasOwner = ow, true
	}
	parentRoot, err := os.OpenRoot(parentDir)
	if err != nil {
		return err
	}
	defer parentRoot.Close()

	tok, err := randomHex(6)
	if err != nil {
		return err
	}
	tmpName := ".ferry-sqlite-restore-" + tok + "-" + baseName
	tmpPath := filepath.Join(parentDir, tmpName)
	f, err := parentRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	sidecars := []string{"-wal", "-shm", "-journal"}
	cleanupTmp := func() {
		_ = parentRoot.Remove(tmpName)
		for _, suf := range sidecars {
			_ = parentRoot.Remove(tmpName + suf)
		}
	}
	if _, err = io.Copy(f, r); err != nil {
		_ = f.Close()
		cleanupTmp()
		return err
	}
	if err = f.Chmod(mode); err != nil {
		_ = f.Close()
		cleanupTmp()
		return fmt.Errorf("设置 %s 权限失败：%w", dst, err)
	}
	if hasOwner {
		if isRealSystem(a.Sys) {
			if err := f.Chown(owner.UID, owner.GID); err != nil {
				_ = f.Close()
				cleanupTmp()
				return fmt.Errorf("设置 %s 属主失败：%w", dst, err)
			}
		} else if err := a.Sys.Lchown(tmpPath, owner.UID, owner.GID); err != nil {
			_ = f.Close()
			cleanupTmp()
			return fmt.Errorf("设置 %s 属主失败：%w", dst, err)
		}
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		cleanupTmp()
		return err
	}
	if err = f.Close(); err != nil {
		cleanupTmp()
		return err
	}
	if err := validateSQLiteFile(tmpPath); err != nil {
		cleanupTmp()
		return fmt.Errorf("待恢复 SQLite 文件校验失败：%w", err)
	}
	if bin, ok := a.sqliteCLIBin(it); ok {
		if err := a.checkSQLiteQuickCheck(bin, tmpPath); err != nil {
			cleanupTmp()
			return err
		}
	}
	for _, suf := range sidecars {
		_ = parentRoot.Remove(tmpName + suf)
	}

	// 热回滚日志也会在下一次打开时回放，必须与旧主库一起隔离。
	type stagedSidecar struct{ origName, stagedName, origPath, stagedPath string }
	var staged []stagedSidecar
	restoreStaged := func(cause error) error {
		for _, sc := range staged {
			if err := parentRoot.Rename(sc.stagedName, sc.origName); err != nil {
				cause = errors.Join(cause, fmt.Errorf("旧伴随文件仍在 %s，恢复到 %s 失败：%w", sc.stagedPath, sc.origPath, err))
			}
		}
		cleanupTmp()
		return cause
	}
	for _, suf := range sidecars {
		origName := baseName + suf
		origPath := dst + suf
		if fi, serr := parentRoot.Lstat(origName); serr == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				return restoreStaged(fmt.Errorf("旧伴随文件 %s 不是普通文件，已取消恢复", origPath))
			}
			stagedName := ".ferry-sqlite-old-" + tok + "-" + origName
			stagedPath := filepath.Join(parentDir, stagedName)
			if rerr := parentRoot.Rename(origName, stagedName); rerr != nil {
				return restoreStaged(fmt.Errorf("移出旧伴随文件 %s 失败：%w", origPath, rerr))
			}
			staged = append(staged, stagedSidecar{origName: origName, stagedName: stagedName, origPath: origPath, stagedPath: stagedPath})
		} else if !os.IsNotExist(serr) {
			return restoreStaged(fmt.Errorf("检查旧伴随文件 %s 失败：%w", origPath, serr))
		}
	}
	if err := parentRoot.Rename(tmpName, baseName); err != nil {
		return restoreStaged(err)
	}
	for _, sc := range staged {
		_ = parentRoot.Remove(sc.stagedName)
	}
	// 防止替换瞬间有并发读重建出旧伴随文件
	for _, suf := range sidecars {
		if rerr := parentRoot.Remove(baseName + suf); rerr != nil && !os.IsNotExist(rerr) {
			return fmt.Errorf("清理恢复后伴随文件 %s%s 失败：%w", dst, suf, rerr)
		}
	}
	return syncBackupDir(parentDir)
}

// restoreRedisHost 将解压后的 RDB 原子写入 dataDir/dump.rdb，并保留原文件或数据目录的属主与权限（全程 fd 级 Chmod/Chown 防软链竞态）。
func (a *Agent) restoreRedisHost(r io.Reader, dataDir string) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(dataDir, "dump.rdb")
	mode := os.FileMode(0o640)
	var owner Ownership
	hasOwner := false
	if fi, err := os.Lstat(dst); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return fmt.Errorf("拒绝覆盖非普通文件 %s", dst)
		}
		mode = fi.Mode().Perm() &^ 0o002
		if ow, oerr := a.Sys.Ownership(dst); oerr == nil {
			owner, hasOwner = ow, true
		}
	} else if ow, oerr := a.Sys.Ownership(dataDir); oerr == nil {
		owner, hasOwner = ow, true
	}
	dataRoot, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer dataRoot.Close()
	var tok [8]byte
	if _, err := rand.Read(tok[:]); err != nil {
		return err
	}
	tmpName := ".ferry-dump.rdb-" + hex.EncodeToString(tok[:])
	f, err := dataRoot.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cleanup := func() { _ = dataRoot.Remove(tmpName) }
	if _, err = io.Copy(f, r); err != nil {
		f.Close()
		cleanup()
		return err
	}
	if err = f.Chmod(mode); err != nil {
		f.Close()
		cleanup()
		return err
	}
	if hasOwner {
		if isRealSystem(a.Sys) {
			if err := f.Chown(owner.UID, owner.GID); err != nil {
				f.Close()
				cleanup()
				return fmt.Errorf("设置 %s 属主失败：%w", dst, err)
			}
		} else if err := a.Sys.Lchown(filepath.Join(dataDir, tmpName), owner.UID, owner.GID); err != nil {
			f.Close()
			cleanup()
			return fmt.Errorf("设置 %s 属主失败：%w", dst, err)
		}
	}
	if err = f.Sync(); err != nil {
		f.Close()
		cleanup()
		return err
	}
	if err = f.Close(); err != nil {
		cleanup()
		return err
	}
	if err := dataRoot.Rename(tmpName, "dump.rdb"); err != nil {
		cleanup()
		return err
	}
	a.info(proto.EvInfo, "", "已写入 %s（请重启 Redis 服务使新 RDB 生效）", dst)
	return nil
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func orInt(n, def int) int {
	if n == 0 {
		return def
	}
	return n
}

// writePathsTar 把这些目录、文件打成 tar（第一项 .ferry-paths 记着有哪些路径，恢复时用）。保留属主、权限、链接。
func writePathsTar(w io.Writer, paths []string) error {
	tw := tar.NewWriter(w)
	hardLinks := make(map[string]string)
	manifest := strings.Join(paths, "\n") + "\n"
	if err := tw.WriteHeader(&tar.Header{Name: ".ferry-paths", Mode: 0o600, Size: int64(len(manifest)), Typeflag: tar.TypeReg, ModTime: time.Now()}); err != nil {
		return err
	}
	if _, err := io.WriteString(tw, manifest); err != nil {
		return err
	}
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil {
			return fmt.Errorf("没有 %s", p)
		}
		err := filepath.Walk(p, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			mode := info.Mode()
			if !mode.IsRegular() && !mode.IsDir() && mode&os.ModeSymlink == 0 {
				return nil // 套接字、管道……
			}
			link := ""
			if mode&os.ModeSymlink != 0 {
				if link, err = os.Readlink(path); err != nil {
					return err
				}
			}
			if !mode.IsRegular() {
				h, err := tar.FileInfoHeader(info, link)
				if err != nil {
					return err
				}
				h.Name = strings.TrimPrefix(filepath.ToSlash(path), "/")
				if mode.IsDir() {
					h.Format = tar.FormatPAX
					h.Name += "/"
				}
				return tw.WriteHeader(h)
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				return err
			}
			if !st.Mode().IsRegular() || !os.SameFile(info, st) {
				return fmt.Errorf("备份期间路径 %s 被替换为其他文件或非普通文件，已中止备份", path)
			}
			h, err := tar.FileInfoHeader(st, "")
			if err != nil {
				return err
			}
			h.Name = strings.TrimPrefix(filepath.ToSlash(path), "/")
			if id, multiple := configMetadata(st); multiple {
				if original, ok := hardLinks[id]; ok {
					h.Typeflag, h.Linkname, h.Size = tar.TypeLink, original, 0
					return tw.WriteHeader(h)
				}
				hardLinks[id] = h.Name
			}
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			n, err := io.Copy(tw, io.LimitReader(f, h.Size))
			if err != nil {
				return err
			}
			if n != h.Size {
				return fmt.Errorf("备份期间文件 %s 被截断（预期 %d 字节，实际读取 %d 字节），已中止备份", path, h.Size, n)
			}
			var extra [1]byte
			k, rerr := f.Read(extra[:])
			if k > 0 {
				return fmt.Errorf("备份期间文件 %s 发生增长（原 %d 字节），已中止备份", path, h.Size)
			}
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return fmt.Errorf("校验文件 %s 结尾失败：%w", path, rerr)
			}
			st2, serr := f.Stat()
			if serr != nil {
				return fmt.Errorf("校验文件 %s 状态失败：%w", path, serr)
			}
			if st2.Size() != h.Size || !st2.ModTime().Equal(st.ModTime()) {
				return fmt.Errorf("备份期间文件 %s 被修改（原 %d 字节，现 %d 字节），已中止备份", path, h.Size, st2.Size())
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

// ---------------------------------------------------------------- 恢复

func (a *Agent) backupRestore(root string, cfg backupConfig, b *proto.BackupSpec) int {
	i := findItem(b.Items, b.Name)
	var it proto.BackupItem
	switch {
	case i >= 0:
		it = b.Items[i]
	case findItem(cfg.Items, b.Name) >= 0:
		it = cfg.Items[findItem(cfg.Items, b.Name)]
	default:
		return a.result(proto.CodeBadInput, "配置里没有备份 "+b.Name, nil)
	}
	if it.Kind == "command" && it.Restore == "" {
		return a.result(proto.CodeBadInput, "备份 "+it.Name+" 没写 restore（怎么恢复）：自己写的备份命令要写上恢复的命令", nil)
	}
	unlock, err := lockBackup(a.Sys, root)
	if err != nil {
		return a.result(proto.CodeFailed, "等别的备份结束超时："+err.Error(), nil)
	}
	defer unlock()
	p, err := backupFilePath(root, it.Name, b.File)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	if !strings.HasSuffix(b.File, backupExt(it.Kind)) {
		return a.result(proto.CodeBadInput, fmt.Sprintf("%s 不是 %s 的备份（种类不一样）", b.File, it.Kind), nil)
	}
	f, err := os.Open(p)
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	defer f.Close()
	var digest string
	if err := a.checkRestoreSource(f, it, &digest); err != nil {
		return a.result(proto.CodeFailed, "备份源校验失败，未执行恢复："+err.Error(), nil)
	}
	// 绑定源文件、目标与恢复配置。即使文件内容相同也不能跨目标、跨条目复用确认。
	binding, _ := json.Marshal([]any{root, b.Project, b.Target, b.Host, it, b.File, digest})
	restoreID := fmt.Sprintf("%x", sha256.Sum256(binding))
	if (b.ExpectedSHA != "" && !strings.EqualFold(b.ExpectedSHA, digest)) || (b.RestoreID != "" && (b.RestoreID != restoreID || b.ExpectedSHA == "")) {
		return a.result(proto.CodeFailed, "恢复目标、文件或配置已变化，请重新选择备份并确认", nil)
	}
	// 先备份一份现在的：恢复错了还能回去
	a.info(proto.EvInfo, "", "恢复前先备份现在的 %s…", it.Name)
	r, err := a.runAndRecordBackup(root, it, "恢复前", "-pre-restore", b.File)
	if err != nil {
		return a.result(proto.CodeFailed, err.Error()+"（没有恢复）", nil)
	}
	st, err := loadBackupState(root)
	if err != nil {
		return a.result(proto.CodeFailed, err.Error()+"（没有恢复）", nil)
	}
	if r.OK {
		a.info(proto.EvInfo, "", "已备份现在的 %s：%s", it.Name, r.File)
	} else if !b.Force || b.RestoreID == "" {
		failure := &proto.BackupRestoreFailure{Code: "snapshot_failed", Target: b.Target, Item: it.Name, File: b.File, SHA256: digest, RestoreID: restoreID}
		a.auditErr = fmt.Sprintf("恢复前备份 %s 失败（未执行恢复）", it.Name)
		return a.result(proto.CodeFailed, "恢复前备份现在的数据失败："+r.Error+"（没有恢复。确定不要这份的话加 --force 再恢复）", proto.BackupStatus{RestoreFailure: failure})
	} else {
		a.warn(proto.EvInfo, "", "恢复前备份现在的数据失败（%s），照样恢复", r.Error)
	}
	a.info(proto.EvInfo, "", "用 %s 恢复 %s…", b.File, it.Name)
	start := a.Sys.Now()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return a.result(proto.CodeFailed, "备份文件坏了："+err.Error(), nil)
	}
	defer gz.Close()
	switch it.Kind {
	case "paths":
		err = restorePathsTar(root, gz, a.Sys, it.Paths, os.Rename)
	case "sqlite":
		err = a.restoreSQLite(gz, it)
	case "redis":
		if it.Container == "" {
			if it.DataDir == "" {
				err = errors.New("Redis 恢复需要配置 redis.dataDir（或 container）以写入 dump.rdb")
			} else {
				err = a.restoreRedisHost(gz, it.DataDir)
			}
		} else {
			var env []string
			if env, err = backupEnv(it); err == nil {
				err = a.Sys.Pipe(dumpCommand(it, env, true), env, gz, io.Discard, 6*time.Hour)
			}
		}
	default:
		var env []string
		if env, err = backupEnv(it); err == nil {
			err = a.Sys.Pipe(dumpCommand(it, env, true), env, gz, io.Discard, 6*time.Hour)
		}
	}
	if err != nil {
		msg := "恢复失败：" + err.Error()
		auditMsg := fmt.Sprintf("恢复 %s（%s）失败，详情请核查当前会话或数据库日志", it.Name, it.Kind)
		if r.OK {
			msg += "（恢复前的数据在 " + r.File + "）"
			auditMsg += "（恢复前的数据在 " + r.File + "）"
		}
		a.auditErr = auditMsg
		return a.result(proto.CodeFailed, msg, nil)
	}
	a.info(proto.EvInfo, "", "已恢复 %s（%.1f 秒）", it.Name, a.Sys.Now().Sub(start).Seconds())
	return a.result(proto.CodeOK, "", a.backupStatus(root, cfg, st, b.Items))
}

// 在备份锁内完整读完压缩流，包括尾部校验，然后从同一文件描述符恢复。
func (a *Agent) checkRestoreSource(f *os.File, it proto.BackupItem, digest *string) error {
	m, err := checkedBackupMeta(f.Name())
	if err != nil {
		return err
	}
	if m.Kind != "" && m.Kind != it.Kind {
		return errors.New("元数据中的备份类型不匹配")
	}
	stat, err := f.Stat()
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() || (m.Size != 0 && m.Size != stat.Size()) {
		return errors.New("备份文件类型或大小不符")
	}
	h := sha256.New()
	z, err := gzip.NewReader(io.TeeReader(f, h))
	if err != nil {
		return err
	}
	defer z.Close()
	var content io.Reader = z
	switch it.Kind {
	case "paths":
		tr := tar.NewReader(z)
		first, err := tr.Next()
		if err != nil || first.Name != ".ferry-paths" || first.Typeflag != tar.TypeReg || first.Size <= 0 || first.Size > 1<<20 {
			return errors.New("不是 Ferry 的目录备份")
		}
		manifest, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		got := strings.Split(strings.TrimSuffix(string(manifest), "\n"), "\n")
		want := slices.Clone(it.Paths)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			return errors.New("目录备份中的路径与当前备份项不一致，请核对恢复目标")
		}
		if err := checkRestorePaths(a.req.Root, got, tr); err != nil {
			return err
		}
	case "mysql", "postgres":
		// 两种导出均为纯文本 SQL。旧备份没有元数据时也要拦下误选的二进制归档。
		reader := bufio.NewReader(z)
		start, err := reader.Peek(512)
		if err != nil && err != io.EOF {
			return err
		}
		if bytes.IndexByte(start, 0) >= 0 || bytes.HasPrefix(start, []byte("REDIS00")) ||
			(it.Kind == "mysql" && bytes.HasPrefix(start, []byte("--\n-- PostgreSQL database dump"))) ||
			(it.Kind == "postgres" && (bytes.HasPrefix(start, []byte("-- MySQL dump")) || bytes.HasPrefix(start, []byte("-- MariaDB dump")))) {
			return fmt.Errorf("文件头与 %s SQL 备份不符", it.Kind)
		}
		content = reader
	case "sqlite":
		if _, err := validateSQLiteStream(z); err != nil {
			return err
		}
		content = nil
	case "redis":
		header := "REDIS"
		buf := make([]byte, len(header))
		if _, err := io.ReadFull(z, buf); err != nil || string(buf) != header {
			return fmt.Errorf("不是 %s 备份", it.Kind)
		}
	}
	if content != nil {
		n, err := io.Copy(io.Discard, content)
		if err != nil {
			return err
		}
		if n == 0 && it.Kind != "paths" {
			return errors.New("备份内容为空")
		}
	}
	*digest = hex.EncodeToString(h.Sum(nil))
	if m.SHA256 == "" {
		a.warn(proto.EvInfo, "", "备份没有 SHA-256 记录，仅确认了压缩流完整，无法比对原始摘要")
	} else if !strings.EqualFold(m.SHA256, *digest) {
		return errors.New("SHA-256 与备份记录不一致")
	}
	_, err = f.Seek(0, io.SeekStart)
	return err
}

// ---------------------------------------------------------------- 定时器

// BackupRun ferry-backup backup-run <部署目录> <名字>：定时器按时运行。
func BackupRun(sys System, out io.Writer, root, name string) int {
	root = filepath.Clean(root)
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	a := &Agent{Sys: sys, Out: out, Plain: true, req: &proto.Request{FerryDir: filepath.Dir(exe), Root: root}, appRoots: map[string]string{}}
	cfg, err := loadBackupConfigWithSys(sys, root)
	if err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	i := findItem(cfg.Items, name)
	if !cfg.On || i < 0 {
		fmt.Fprintf(out, "%s 的数据备份 %s 没有开着：不备份\n", root, name)
		return 0
	}
	unlock, err := lockBackup(sys, root)
	if err != nil {
		fmt.Fprintln(out, "等别的备份结束超时：", err)
		return 1
	}
	defer unlock()
	r, err := a.runAndRecordBackup(root, cfg.Items[i], "定时", "", "")
	if err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	if !r.OK {
		fmt.Fprintf(out, "备份 %s 失败：%s\n", name, r.Error)
		return 1
	}
	fmt.Fprintf(out, "已备份 %s：%s（%s，%.1f 秒）\n", name, r.File, sizeText(r.Size), r.Sec)
	// 自动补传之前失败的异地备份（不含刚失败的这一份）
	if r.UploadError == "" {
		if _, _, err := a.retryPendingUploads(root, cfg.Items, name); err != nil {
			fmt.Fprintf(out, "补传未完成：%v\n", err)
			return 1
		}
	}
	if r.UploadError != "" {
		return 1 // 定时器记成失败，journalctl 里看得到；告警会提醒
	}
	return 0
}

// backupProblems 监控用：开着的备份里最近一次失败了的。
func backupProblems(root, project, target string) []proto.MonitorProblem {
	return backupProblemsAt(root, project, target, nil)
}
func backupProblemsAt(root, project, target string, sys System) []proto.MonitorProblem {
	cfg, err := loadBackupConfigWithSys(sys, root)
	if err != nil {
		return []proto.MonitorProblem{{Key: "backup-config", Level: "bad", Text: err.Error()}}
	}
	if !cfg.On {
		if sys != nil && (cfg.Project == "" || cfg.Project == project) && (cfg.Target == "" || cfg.Target == target) {
			if stray, rerr := strayBackupTimers(sys, root); rerr != nil {
				return []proto.MonitorProblem{{Key: "backup-timer-stray", Level: "bad", Text: rerr.Error()}}
			} else if len(stray) > 0 {
				return []proto.MonitorProblem{{Key: "backup-timer-stray", Level: "bad", Text: fmt.Sprintf("数据备份已关闭，但定时器 %s 仍在使用", strings.Join(stray, "、"))}}
			}
		}
		return nil
	}
	if cfg.Project != project || cfg.Target != target {
		return nil
	}
	st, err := loadBackupState(root)
	var out []proto.MonitorProblem
	if err != nil {
		out = append(out, proto.MonitorProblem{Key: "backup-state", Level: "bad", Text: err.Error()})
	}
	var status proto.BackupStatus
	populateBacklog(root, st, &status, nil)
	if status.QueueError != "" {
		out = append(out, proto.MonitorProblem{Key: "backup-queue", Level: "bad", Text: status.QueueError})
	}
	if status.RecoveryPending {
		out = append(out, proto.MonitorProblem{Key: "backup-recovery", Level: "bad", Text: "目录恢复未完成，请暂停相关写入并核对恢复进度"})
	}
	for _, b := range status.Backlog {
		if b.Count == 0 {
			continue
		}
		level := "warn"
		if len(b.Missing) > 0 || b.SpaceWarning != "" {
			level = "bad"
		}
		out = append(out, proto.MonitorProblem{Key: "backup-upload:" + b.Item, Level: level, Text: backlogText(b)})
	}
	for _, it := range cfg.Items {
		if it.OnCalendar != "" {
			now := time.Now()
			if sys != nil {
				now = sys.Now()
				if msg := timerFault(sys.UnitProps(backupUnitBase(root, it.Name) + ".timer")); msg != "" {
					out = append(out, proto.MonitorProblem{Key: "backup-timer:" + it.Name, Level: "bad", Text: it.Name + " " + msg})
				}
			}
			base := scheduledSuccess(st, it.Name)
			if t := cfg.EnabledAt[it.Name]; t.After(base) {
				base = t
			}
			if base.IsZero() {
				if fi, e := os.Stat(backupConfigPath(root)); e == nil {
					base = fi.ModTime()
				}
			}
			if err == nil && !base.IsZero() {
				due, e := expectedBackup(sys, base, it.OnCalendar)
				if e != nil {
					out = append(out, proto.MonitorProblem{Key: "backup-calendar:" + it.Name, Level: "warn", Text: "无法核实 " + it.Name + " 的备份计划"})
				} else if now.After(due.Add(15 * time.Minute)) {
					out = append(out, proto.MonitorProblem{Key: "backup-overdue:" + it.Name, Level: "bad", Text: fmt.Sprintf("%s 计划于 %s 备份，超过 15 分钟仍无定时成功记录", it.Name, due.Format("01-02 15:04"))})
				}
			}
		}
		runs := st.Runs[it.Name]
		if len(runs) == 0 {
			continue
		}
		r := runs[len(runs)-1]
		if r.OK {
			continue
		}
		out = append(out, proto.MonitorProblem{Key: "backup:" + it.Name, Level: "bad", Text: fmt.Sprintf("数据备份 %s 失败了（%s，%s）：%s", it.Name, r.Reason, r.Time.Local().Format("01-02 15:04"), firstLine(r.Error))})
	}
	return out
}
