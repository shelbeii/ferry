package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/ui"
)

const backupUsage = "用法：ferry backup <目标> [status | on | off | run [名字] [--require-upload] | list [名字] | verify [名字 [文件]] | retry-upload [名字] [--retry-policy 令牌] | keep-local <名字> <文件> --confirm-local 令牌 | restore <名字> <文件> [--force] | delete <名字> <文件> | download <名字> <文件> [本机目录] | remote <名字> | fetch <名字> <文件>]"

// backupCmd 数据备份：配置里的 backups 在服务器上打开后按时备份；手动备份、校验、恢复、下载到本机。
func backupCmd(c *cli, e *engine.Engine, js *ui.JSON, con *ui.Console, fail func(error) int) int {
	if len(c.pos) == 0 {
		return fail(errors.New(backupUsage))
	}
	action := "status"
	if len(c.pos) > 1 {
		action = c.pos[1]
	}
	if c.has("require-upload") && action != "run" {
		return fail(errors.New("--require-upload 仅用于 backup run"))
	}
	arg := func(i int) string {
		if len(c.pos) > i {
			return c.pos[i]
		}
		return ""
	}
	o := engine.BackupOptions{RetryPolicy: c.flags["retry-policy"], Name: arg(2), File: arg(3), Force: c.has("force"), IncludeFiles: c.has("with-files"), ExpectedSHA: c.flags["expect"], RestoreID: c.flags["restore-id"]}
	switch action {
	case "status", "on", "off":
		if len(c.pos) > 2 {
			return fail(errors.New(backupUsage))
		}
	case "run", "list", "retry-upload":
		if len(c.pos) > 3 {
			return fail(errors.New(backupUsage))
		}
	case "verify":
		if len(c.pos) > 4 {
			return fail(errors.New(backupUsage))
		}
	case "remote":
		if o.Name == "" || len(c.pos) > 3 {
			return fail(errors.New(backupUsage))
		}
	case "keep-local":
		o.ConfirmLocal = c.flags["confirm-local"]
		if len(c.pos) != 4 || o.Name == "" || o.File == "" || o.ConfirmLocal == "" {
			return fail(errors.New(backupUsage))
		}
	case "restore", "delete", "fetch":
		if o.Name == "" || o.File == "" || len(c.pos) > 4 {
			return fail(errors.New(backupUsage))
		}
	case "download":
		if o.Name == "" || o.File == "" || len(c.pos) > 5 {
			return fail(errors.New(backupUsage))
		}
		dir := arg(4)
		if dir == "" {
			dir, _ = os.Getwd()
		}
		local, err := e.BackupDownload(c.pos[0], o.Name, o.File, dir)
		if err != nil {
			return fail(err)
		}
		if js != nil {
			return ok0(js, map[string]string{"file": local})
		}
		con.OK("已下载到 %s", local)
		return 0
	default:
		return fail(errors.New(backupUsage))
	}
	st, err := e.Backup(c.pos[0], action, o)
	if err == nil && c.has("require-upload") {
		err = requireUploaded(st, o.Name)
	}
	if err != nil {
		if js != nil && (len(st.Verified) > 0 || st.RestoreFailure != nil || len(st.Items) > 0) {
			js.Result(false, st, err)
			return 1
		}
		if js == nil {
			if action == "verify" && len(st.Verified) > 0 {
				printBackupVerify(con, st.Verified)
			} else if len(st.Items) > 0 {
				printBackup(con, st)
			}
		}
		return fail(err)
	}
	if js != nil {
		return ok0(js, st)
	}
	if action == "verify" {
		printBackupVerify(con, st.Verified)
		return 0
	}
	if action == "list" || action == "delete" || action == "remote" || action == "fetch" {
		if action == "fetch" {
			con.OK("已取回服务器：之后可以用 ferry backup <目标> restore %s <文件> 恢复", o.Name)
		}
		printBackupFiles(st.Files)
		return 0
	}
	printBackup(con, st)
	return 0
}

func printBackupVerify(con *ui.Console, list []proto.BackupVerifyResult) {
	if len(list) == 0 {
		fmt.Println("没有可校验的备份文件")
		return
	}
	for _, r := range list {
		sha := r.ActualSHA
		if len(sha) > 12 {
			sha = sha[:12]
		}
		if r.OK && r.ExpectedSHA == "" {
			con.Warn("%s/%s 仅验证 gzip 可读性，缺少原始 SHA-256 摘要", r.Item, r.File)
		} else if r.OK {
			con.OK("%s/%s 校验通过（已匹配 SHA-256 记录 %s，gzip 完整）", r.Item, r.File, sha)
		} else {
			con.Error("%s/%s 校验失败：%s", r.Item, r.File, r.Error)
		}
	}
}

func printBackup(con *ui.Console, st proto.BackupStatus) {
	if st.QueueError != "" {
		con.Error("%s", st.QueueError)
	}
	if st.RecoveryPending {
		con.Warn("目录恢复未完成，请暂停相关写入；下次持锁操作将先处理恢复记录")
	}
	for _, b := range st.Backlog {
		if b.LastUpload != nil {
			con.Info("%s 最近异地成功 %s", b.Item, b.LastUpload.Local().Format("2006-01-02 15:04"))
		}
		if b.Oldest != nil {
			con.Warn("%s 未送达 %d 份，占用 %d 字节，最早积压 %s（%s）", b.Item, b.Count, b.Bytes, b.Oldest.Local().Format("2006-01-02 15:04"), max(time.Since(*b.Oldest).Truncate(time.Minute), 0))
		}
		if len(b.Missing) > 0 {
			con.Error("%s 本地已缺失：%s", b.Item, strings.Join(b.Missing, "、"))
		}
		if b.SpaceWarning != "" {
			con.Warn("%s", b.SpaceWarning)
		}
	}
	for _, choice := range st.LocalChoices {
		warning := "本地文件将按保留策略轮换"
		if choice.Missing {
			warning = "本地文件不可用，可能没有可恢复的副本"
		}
		con.Warn("如决定放弃补传（%s），确认后可执行 ferry backup <目标> keep-local %s %s --confirm-local %s", warning, choice.Item, choice.File, choice.Token)
	}
	if len(st.Items) == 0 {
		fmt.Println("配置里没有 backups（要备份什么）：见 docs/config.md 的「数据备份」")
		return
	}
	if st.RetryPolicy != "" {
		con.Warn("需确认异地补传变更 %s，确认后给 retry-upload 加 --retry-policy %s", strings.Join(st.PolicyChanges, "；"), st.RetryPolicy)
	}
	if st.TimerError != "" {
		con.Warn("备份配置已启用，%s", st.TimerError)
	} else if st.On {
		fmt.Printf("数据备份：开着，备份文件在服务器的 %s\n", st.Dir)
	} else {
		fmt.Println("数据备份：没开（不定时备份、部署前也不备份；ferry backup <目标> on 打开。手动备份、恢复照样能用）")
	}
	if st.PendingUploads > 0 {
		con.Warn("有 %d 份异地备份待补传：可运行 ferry backup <目标> retry-upload 立即补传", st.PendingUploads)
	}
	for _, it := range st.Items {
		what := map[string]string{
			"mysql":    "MySQL " + it.Database,
			"postgres": "PostgreSQL " + it.Database,
			"redis":    "Redis",
			"mongodb":  "MongoDB " + it.Database,
			"sqlite":   "SQLite " + it.SQLitePath,
			"paths":    strings.Join(it.Paths, "、"),
			"command":  "命令",
		}[it.Kind]
		when := calendarText(it.OnCalendar)
		if it.BeforeDeploy {
			when += "、部署前"
		}
		fmt.Printf("\n%s（%s）：%s，留 %d 份；现在有 %d 份（%s）\n", it.Name, what, when, it.Keep, it.Count, human(it.Bytes))
		if it.TimerError != "" {
			con.Warn("%s：%s", it.Name, it.TimerError)
		}
		if !it.LastScheduled.IsZero() {
			fmt.Printf("  上次按计划成功 %s\n", it.LastScheduled.Local().Format("2006-01-02 15:04"))
		}
		if it.Next != "" && st.On {
			fmt.Printf("  下次：%s\n", it.Next)
		}
		if it.Upload != nil {
			enc := "不加密"
			if len(it.Upload.Recipients) > 0 {
				enc = "防勒索公钥加密"
			} else if it.Upload.Encrypt {
				enc = "口令加密"
			}
			keepText := fmt.Sprintf("留 %d 份", it.Upload.Keep)
			if it.Upload.AppendOnly {
				keepText = "仅追加不删远端，存储端保护未核验"
			}
			fmt.Printf("  异地：s3://%s/%s%s/（%s，%s）\n", it.Upload.Bucket, it.Upload.Prefix, it.Name, enc, keepText)
			if len(it.Upload.Recipients) > 0 {
				fmt.Println("  取回时在本机解密，请在本机设置 FERRY_BACKUP_AGE_IDENTITY")
			}
		}
		if it.Last != nil {
			r := it.Last
			if r.OK {
				con.OK("上次（%s，%s）：%s，%s", r.Reason, r.Time.Local().Format("01-02 15:04"), r.File, human(r.Size))
				if r.Uploaded != "" {
					con.OK("  已传到异地：%s", r.Uploaded)
				} else if r.UploadError != "" {
					con.Warn("  没传到异地：%s", r.UploadError)
				}
			} else {
				con.Error("上次（%s，%s）失败：%s", r.Reason, r.Time.Local().Format("01-02 15:04"), r.Error)
			}
		}
		switch {
		case it.Removed:
			con.Warn("配置里已经没有这一项了：关闭再打开（或部署一次）后去掉")
		case it.Changed:
			con.Warn("配置改过了，服务器上还是旧的：ferry backup <目标> on 或部署一次后同步")
		}
	}
}

func printBackupFiles(fs []proto.BackupFile) {
	if len(fs) == 0 {
		fmt.Println("还没有备份文件")
		return
	}
	for _, f := range fs {
		where := ""
		switch {
		case f.Remote && f.Local:
			where = "  异地（服务器上也有）"
		case f.Remote:
			where = "  异地"
		}
		fmt.Printf("%-10s %-48s %10s  %s%s\n", f.Item, f.Name, human(f.Size), f.Time.Local().Format("2006-01-02 15:04"), where)
	}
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

func requireUploaded(st proto.BackupStatus, selected string) error {
	check := func(name string) error {
		r, ok := st.ManualRuns[name]
		if !ok {
			return fmt.Errorf("无法核实 %s 本次异地备份结果", name)
		}
		if !r.OK || r.Uploaded == "" || r.UploadError != "" {
			return fmt.Errorf("%s 未确认异地备份完成，请检查异地配置和补传队列", name)
		}
		return nil
	}
	if selected != "" {
		return check(selected)
	}
	if len(st.ManualRuns) == 0 {
		return errors.New("无法核实本次异地备份结果")
	}
	for _, item := range st.Items {
		if _, ok := st.ManualRuns[item.Name]; !item.Removed && !ok {
			return fmt.Errorf("无法核实 %s 本次异地备份结果", item.Name)
		}
	}
	for name := range st.ManualRuns {
		if err := check(name); err != nil {
			return err
		}
	}
	return nil
}
