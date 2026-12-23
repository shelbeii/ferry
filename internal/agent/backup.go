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
	"os"
	"path/filepath"
	"slices"
	"sort"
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
		return a.result(proto.CodeOK, "", proto.BackupStatus{On: cfg.On, Dir: backupDir(root), Items: []proto.BackupItemStatus{}, Files: listBackupFiles(root, b.Name)})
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

// listBackupFiles 备份文件，新的在前。name 空 = 全部。
func listBackupFiles(root, name string) []proto.BackupFile {
	out := []proto.BackupFile{}
	dirs, _ := os.ReadDir(backupDir(root))
	for _, d := range dirs {
		if !d.IsDir() || name != "" && d.Name() != name {
			continue
		}
		ents, _ := os.ReadDir(backupItemDir(root, d.Name()))
		for _, e := range ents {
			if !proto.ValidBackupFile(d.Name(), e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			p := filepath.Join(backupItemDir(root, d.Name()), e.Name())
			bf := proto.BackupFile{Item: d.Name(), Name: e.Name(), Path: filepath.ToSlash(p), Size: info.Size(), Time: info.ModTime()}
			if m, ok := readBackupMeta(p); ok {
				bf.SHA256 = m.SHA256
				bf.EncryptedMode = m.EncryptedMode
			}
			out = append(out, bf)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out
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
	h := sha256.New()
	reader := io.TeeReader(f, h)
	gz, gzipErr := gzip.NewReader(reader)
	if gzipErr == nil {
		_, gzipErr = io.Copy(io.Discard, gz)
		gz.Close()
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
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
	if b.File != "" {
		p, err := backupFilePath(root, b.Name, b.File)
		if err != nil {
			return a.result(proto.CodeBadInput, err.Error(), nil)
		}
		targets = []proto.BackupFile{{Item: b.Name, Name: b.File, Path: filepath.ToSlash(p)}}
	} else {
		targets = listBackupFiles(root, b.Name)
	}
	results := make([]proto.BackupVerifyResult, 0, len(targets))
	failed := 0
	for _, bf := range targets {
		p := filepath.FromSlash(bf.Path)
		res := verifyArchive(p, bf.Item, bf.Name)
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
		return a.result(proto.CodeFailed, fmt.Sprintf("校验发现 %d 份备份异常", failed), out)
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
	// 下划线的排序在旧文件扩展名和 pre-restore 后缀之后，同秒轮换优先保留新文件。
	name := fmt.Sprintf("%s-%s_%019d%s%s%s", it.Name, start.Format("20060102-150405"), time.Now().UnixNano(), id, suffix, backupExt(it.Kind))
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
	if err := os.Link(part, final); err != nil {
		return fail(fmt.Errorf("提交备份失败：%w", err))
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
	n := 0
	for _, f := range listBackupFiles(root, name) {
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

// dumpCommand 备份（restore 为 false）或恢复的命令。数据库在容器里时在容器里执行，
// 密码没写在 envFile 里就用容器自己的 MYSQL_ROOT_PASSWORD / POSTGRES_PASSWORD（1Panel、官方镜像都有）。
func dumpCommand(it proto.BackupItem, env []string, restore bool) string {
	q := shellQuote
	var inner, pwVar, pwFallback string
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
			dataDir := or(it.DataDir, "/data")
			inner = "cat > " + q(filepath.ToSlash(filepath.Join(dataDir, "dump.rdb")))
		} else {
			inner = cli + flags + " --rdb -"
		}
		pwVar, pwFallback = "REDISCLI_AUTH", "$REDIS_PASSWORD"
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
		if hasURI {
			flags += ` --uri="$MONGO_URI"`
		} else {
			if it.Container == "" || it.Host != "" {
				flags += " --host " + q(or(it.Host, "127.0.0.1")) + fmt.Sprintf(" --port %d", orInt(it.Port, 27017))
			} else if it.Port > 0 {
				flags += fmt.Sprintf(" --port %d", it.Port)
			}
			if it.User != "" {
				flags += " --username " + q(it.User)
				if hasPass || it.Container != "" {
					flags += ` --password "$MONGO_PASSWORD"`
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
		if restore {
			inner = prog("mongorestore") + " --archive --drop" + flags
		} else {
			inner = prog("mongodump") + " --archive" + flags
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
	script := fmt.Sprintf(`p="${%s:-%s}"; [ -n "$p" ] && export %s="$p"; exec %s`, pwVar, pwFallback, pwVar, inner)
	return "docker exec -i" + es + " " + q(it.Container) + " sh -c " + q(script)
}

// backupSQLite 优先调用 sqlite3 ".backup" 生成在线一致性快照（兼容 WAL 模式），无 sqlite3 时退回纯 Go 安全拷贝。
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
	bin := "sqlite3"
	if it.Bin != "" {
		bin = filepath.Join(it.Bin, "sqlite3")
	}
	hasCLI := false
	if _, serr := a.Sys.Shell("command -v "+shellQuote(bin)+" >/dev/null 2>&1", 10*time.Second); serr == nil {
		// 假系统 Shell 返回空 err 时仍需确认本地真的存在或测试未注入
		if it.Bin != "" {
			if _, stErr := os.Stat(bin); stErr == nil {
				hasCLI = true
			}
		} else if out, _ := a.Sys.Shell("command -v sqlite3 2>/dev/null", 10*time.Second); strings.TrimSpace(out) != "" {
			hasCLI = true
		}
	}
	readPath := src
	if hasCLI {
		snap := filepath.Join(workDir, fmt.Sprintf(".sqlite-snap-%d.db", a.Sys.Now().UnixNano()))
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
		readPath = snap
	} else if exists(src + "-wal") {
		a.warn(proto.EvWarn, "", "服务器未安装 sqlite3，检测到 %s-wal，已使用文件直拷（建议安装 sqlite3 以确保 WAL 模式在线快照一致）", src)
	}
	f, err := os.Open(readPath)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// restoreSQLite 原子恢复 SQLite 数据库文件，并清理可能残留的 -wal / -shm 伴随文件。
func restoreSQLite(r io.Reader, dst string, sys System) error {
	if dst == "" {
		return errors.New("未配置 sqlite.path")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o640)
	var oldOwner Ownership
	hasOwner := false
	if fi, err := os.Stat(dst); err == nil {
		mode = fi.Mode().Perm()
		if ow, oerr := sys.Ownership(dst); oerr == nil {
			oldOwner, hasOwner = ow, true
		}
	}
	tmp := filepath.Join(filepath.Dir(dst), ".ferry-sqlite-restore-"+filepath.Base(dst))
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = io.Copy(f, r); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err = f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(tmp, mode)
	if hasOwner {
		_ = sys.Lchown(tmp, oldOwner.UID, oldOwner.GID)
	}
	_ = os.Remove(dst + "-wal")
	_ = os.Remove(dst + "-shm")
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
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
	manifest := strings.Join(paths, "\n") + "\n"
	if err := tw.WriteHeader(&tar.Header{Name: ".ferry-paths", Mode: 0o600, Size: int64(len(manifest)), Typeflag: tar.TypeReg, ModTime: time.Now()}); err != nil {
		return err
	}
	io.WriteString(tw, manifest)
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
			h, err := tar.FileInfoHeader(info, link)
			if err != nil {
				return err
			}
			h.Name = strings.TrimPrefix(filepath.ToSlash(path), "/")
			if mode.IsDir() {
				h.Name += "/"
			}
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			if !mode.IsRegular() {
				return nil
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			n, err := io.Copy(tw, io.LimitReader(f, h.Size))
			if err != nil {
				return err
			}
			// 备份时文件变短了：补齐（tar 里每项的大小是写好的）
			for ; n < h.Size; n++ {
				if _, err := tw.Write([]byte{0}); err != nil {
					return err
				}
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
		err = restoreSQLite(gz, it.SQLitePath, a.Sys)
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
	case "sqlite", "redis":
		header := "SQLite format 3\x00"
		if it.Kind == "redis" {
			header = "REDIS"
		}
		buf := make([]byte, len(header))
		if _, err := io.ReadFull(z, buf); err != nil || string(buf) != header {
			return fmt.Errorf("不是 %s 备份", it.Kind)
		}
	}
	n, err := io.Copy(io.Discard, content)
	if err != nil {
		return err
	}
	if n == 0 && it.Kind != "paths" {
		return errors.New("备份内容为空")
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
