package agent

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// 操作选项、策略确认和统计必须来自同一次队列读取，避免定时补传并发更新时显示互相矛盾的状态。
func populateBacklog(root string, st backupState, out *proto.BackupStatus, decisions *proto.BackupSpec) {
	out.RecoveryPending = exists(restoreJournalPath(root))
	list, err := loadPendingUploads(root)
	if err != nil {
		out.QueueError = err.Error()
		return
	}
	out.PendingUploads = len(list)
	if decisions != nil {
		out.RetryPolicy, out.PolicyChanges = deliveryChanges(list, decisions.Items)
	}
	stats := map[string]*proto.BackupBacklog{}
	get := func(name string) *proto.BackupBacklog {
		if stats[name] == nil {
			stats[name] = &proto.BackupBacklog{Item: name}
		}
		return stats[name]
	}
	for name, t := range st.LastUpload {
		get(name).LastUpload = &t
	}
	for name, runs := range st.Runs {
		for i := len(runs) - 1; i >= 0; i-- {
			if runs[i].Uploaded != "" {
				b := get(name)
				if b.LastUpload == nil {
					b.LastUpload = &runs[i].Time
				}
				break
			}
		}
	}
	for _, q := range list {
		b := get(q.Item)
		b.Count++
		if b.Oldest == nil || q.FirstFailed.Before(*b.Oldest) {
			b.Oldest = &q.FirstFailed
		}
		unusable, size, _ := localBackupState(root, q, false, decisions != nil)
		b.Bytes += size
		if decisions != nil {
			out.LocalChoices = append(out.LocalChoices, localUploadChoice(root, decisions, q, unusable))
		}
		if unusable {
			b.Missing = append(b.Missing, q.File)
		}
	}
	for _, b := range stats {
		if b.Count > 0 {
			if _, used, free, err := diskUsage(backupItemDir(root, b.Item)); err == nil && (used >= 90 || free < uint64(b.Bytes/int64(b.Count))) {
				b.SpaceWarning = fmt.Sprintf("备份分区已用 %d%%，剩余 %s，请尽快补传或扩容", used, sizeText(int64(free)))
			}
		}
		out.Backlog = append(out.Backlog, *b)
	}
	sort.Slice(out.Backlog, func(i, j int) bool { return out.Backlog[i].Item < out.Backlog[j].Item })
}

func backlogText(b proto.BackupBacklog) string {
	text := fmt.Sprintf("数据备份 %s 未送达 %d 份，待补传占用 %s", b.Item, b.Count, sizeText(b.Bytes))
	if b.Oldest != nil {
		text += fmt.Sprintf("，最早积压 %s（%s）", b.Oldest.Local().Format("2006-01-02 15:04"), max(time.Since(*b.Oldest).Truncate(time.Minute), 0))
	}
	if b.LastUpload != nil {
		text += "，最近异地成功 " + b.LastUpload.Local().Format("2006-01-02 15:04")
	}
	if len(b.Missing) > 0 {
		text += fmt.Sprintf("，本地缺失 %d 份：%s", len(b.Missing), strings.Join(b.Missing[:min(3, len(b.Missing))], "、"))
	}
	if b.SpaceWarning != "" {
		text += "。" + b.SpaceWarning
	}
	return text
}
