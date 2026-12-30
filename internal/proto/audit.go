package proto

import (
	"fmt"
	"strings"
	"time"
)

// AuditEntry 一条审计记录：谁、什么时候、在哪台服务器上做了什么改动、结果怎样。
// 服务器上记在 <ferryDir>/audit.jsonl（只有 root 能读写）并写一份到 syslog（logger -t ferry-audit），
// 这台电脑上也留一份（<数据目录>/audit.jsonl）。
type AuditEntry struct {
	Time     time.Time `json:"time"`
	RecordID string    `json:"recordId,omitempty"` // 分页快照内同秒记录的稳定标识
	Actor    string    `json:"actor"`              // 操作人：「张三（zhangsan@PC）」，和部署历史一样
	Identity string    `json:"identity,omitempty"` // 远程操作使用的身份
	Source   string    `json:"source,omitempty"`   // journal 表示 SSH 登录会话报告的事件
	Project  string    `json:"project,omitempty"`  // 项目
	Target   string    `json:"target,omitempty"`   // 目标（服务器）
	Host     string    `json:"host,omitempty"`     // 服务器地址（本机那份里有）
	Session  string    `json:"session,omitempty"`  // Ferry 的会话：同一次打开的终端的开、关是同一个
	TaskID   string    `json:"taskId,omitempty"`   // 安装任务 ID
	Kind     string    `json:"kind"`               // 做了什么，见 AuditKinds
	Object   string    `json:"object,omitempty"`   // 对象：应用、文件路径、软件实例、端口、数据库……
	Detail   string    `json:"detail,omitempty"`   // 细节：SQL（截到 2 KB）、大小、时长……（不记文件内容、查询结果、终端里敲的）
	Result   string    `json:"result"`             // ok | failed
	Error    string    `json:"error,omitempty"`    // 失败的原因
}

// AuditQuery 读审计记录的条件。
type AuditQuery struct {
	Page       bool      `json:"page,omitempty"`
	Cursor     string    `json:"cursor,omitempty"`
	Kinds      []string  `json:"kinds,omitempty"`
	ExactActor bool      `json:"exactActor,omitempty"`
	TimeFilter string    `json:"timeFilter,omitempty"` // CLI 的相对时间参数，翻页时仍使用首次求值
	Since      time.Time `json:"since,omitempty,omitzero"`
	Until      time.Time `json:"until,omitempty,omitzero"`
	Kind       string    `json:"kind,omitempty"`   // 类型；以 - 结尾时按前缀（file- = 文件的各种操作）
	Actor      string    `json:"actor,omitempty"`  // 操作人里含这几个字
	Query      string    `json:"query,omitempty"`  // 在操作人、对象、细节、错误等字段中查找（不区分大小写）
	Offset     int       `json:"offset,omitempty"` // 跳过前几条符合条件的记录
	Limit      int       `json:"limit,omitempty"`  // 最多几条（默认 200，最多 2000），新的在前
}

type AuditPage struct {
	Items []AuditEntry `json:"items"`
	Start string       `json:"start"`
	Next  string       `json:"next,omitempty"`
	Total int          `json:"total"`
}

// AuditMaxDetail Detail 最长多少字节。
const AuditMaxDetail = 2048

const AuditJournalMarker = " FERRY_AUDIT_V1="

// AuditKinds 审计记录的类型和中文名。
var AuditKinds = map[string]string{
	"deploy": "部署", "rollback": "回滚", "control": "启停应用", "runjob": "运行定时任务", "runtime": "安装 JDK", "runtime-remove": "卸载 JDK",
	"runtime-install": "安装运行环境", "runtime-uninstall": "卸载运行环境",
	"https-renew":   "续期 HTTPS 证书",
	"secretset":     "更新应用密钥",
	"terminal-open": "打开终端", "terminal-close": "关闭终端",
	"file-save": "保存文件", "file-rename": "改名", "file-remove": "删除文件", "file-upload": "上传文件", "file-mkdir": "新建文件夹",
	"file-compress": "压缩文件", "file-extract": "解压文件",
	"db-exec": "执行 SQL", "redis-exec": "执行 Redis 命令",
	"db-migrate": "数据库迁移", "db-native-migration": "服务器端数据库迁移", "db-tools-install": "安装迁移工具",
	"software-install": "安装软件", "software-remove": "卸载软件", "software-upgrade": "升级软件", "software-restore": "恢复软件",
	"software-control": "启停软件", "software-config": "改软件配置",
	"port": "放行 / 关闭端口", "firewall-on": "打开防火墙", "firewall-off": "关闭防火墙",
	"firewall-install": "安装防火墙", "firewall-uninstall": "卸载防火墙",
	"selinux":          "调整 SELinux",
	"ssh-kick":         "断开 SSH 连接",
	"server-time-sync": "校准服务器时间",
	"monitor-on":       "打开告警", "monitor-off": "关闭告警",
	"backup-on": "打开数据备份", "backup-off": "关闭数据备份", "backup-run": "现在备份", "backup-restore": "恢复备份",
	"backup-fetch": "取回异地备份", "backup-delete": "删除备份",
	"backup-keep-local": "放弃异地补传", "backup-retry-upload": "补传异地备份",
}

// AuditKindText 类型的中文名（不认识的原样）。
func AuditKindText(k string) string {
	if t := AuditKinds[k]; t != "" {
		return t
	}
	return k
}

// AuditOf 改动服务器的 agent 命令记哪种审计、对象、细节；查看的命令 ok 为 false。agent 做完记到服务器上，
// 本机按同样的规则记一份到这台电脑上。
func AuditOf(cmd string, q *Request) (kind, object, detail string, ok bool) {
	apps := func() string {
		var ns []string
		for _, s := range q.Apps {
			ns = append(ns, s.Name)
		}
		return strings.Join(ns, "、")
	}
	switch cmd {
	case "deploy":
		var ids []string
		for _, r := range q.Releases {
			ids = append(ids, r.App+" "+r.ID)
		}
		return "deploy", apps(), strings.Join(ids, "、"), true
	case "rollback":
		d := "上一个版本"
		if q.To != "" {
			d = q.To
		}
		return "rollback", apps(), "回滚到 " + d, true
	case "control":
		return "control", apps(), q.Action, true
	case "secretset":
		return "secretset", apps(), "", true
	case "runjob":
		return "runjob", apps(), "", true
	case "https-renew":
		return "https-renew", apps(), "", true
	case "runtime":
		if q.Runtime != nil {
			if q.Runtime.Kind != "" && q.Runtime.Kind != "nginx" {
				return "runtime-install", q.Runtime.ID, q.Runtime.Dir, true
			}
			return "runtime", q.Runtime.ID, "", true
		}
		return "runtime", "", "", true
	case "jdkremove":
		if q.Runtime != nil {
			return "runtime-remove", q.Runtime.ID, q.Runtime.Dir, true
		}
		return "runtime-remove", "", "", true
	case "runtimeremove":
		return "runtime-uninstall", q.RuntimePath, "", true
	case "db-tools-install":
		return "db-tools-install", q.DBTools, "", true
	case "swinstall", "swupgrade":
		k := map[string]string{"swinstall": "software-install", "swupgrade": "software-upgrade"}[cmd]
		if p := q.Install; p != nil {
			return k, p.Name, strings.TrimSpace(p.Title + " " + p.Version), true
		}
		return k, "", "", true
	case "swcontrol":
		return "software-control", q.Instance, q.Action, true
	case "swunit":
		if q.Action == "logs" {
			return "", "", "", false
		}
		o := q.SwUnit
		if q.SwContainer != "" {
			o = "容器 " + q.SwContainer
		}
		return "software-control", o, q.Action, true
	case "swremove":
		d := "保留数据"
		if q.Purge {
			d = "连数据一起删除"
		}
		return "software-remove", q.Instance, d, true
	case "swrestore":
		return "software-restore", q.Instance, "", true
	case "swconfig":
		c := q.SoftwareConfig
		if c == nil || (c.Operation != "save" && c.Operation != "restore" && c.Operation != "apply" && c.Operation != "associate") {
			return "", "", "", false
		}
		o := c.Instance
		if o == "" {
			o = c.Unit
			if o == "" {
				o = c.Container
			}
		}
		return "software-config", o, c.Operation + " " + c.FilePath, true
	case "portset":
		pr := q.PortProto
		if pr == "" {
			pr = "tcp"
		}
		target := fmt.Sprintf("%d/%s", q.Port, pr)
		if q.PortEnd > q.Port {
			target = fmt.Sprintf("%d-%d/%s", q.Port, q.PortEnd, pr)
		}
		detail := q.Action
		if q.PortSource != "" {
			detail += " source=" + q.PortSource
		}
		return "port", target, detail, true
	case "fwenable":
		return "firewall-on", "", "放行 " + strings.Join(q.Allow, " "), true
	case "fwdisable":
		return "firewall-off", "", "", true
	case "fwinstall":
		d := "仅安装"
		if q.FirewallEnable {
			d = "安装并启用"
			if len(q.Allow) > 0 {
				d += "，放行 " + strings.Join(q.Allow, " ")
			}
		}
		return "firewall-install", q.FirewallKind, d, true
	case "fwuninstall":
		d := "保留配置"
		if q.Purge {
			d = "同时清除配置"
		}
		return "firewall-uninstall", q.FirewallKind, d, true
	case "monitor":
		if m := q.Monitor; m != nil && (m.Action == "on" || m.Action == "off") {
			return "monitor-" + m.Action, m.Project + "/" + m.Target, "", true
		}
	case "backup":
		if b := q.Backup; b != nil {
			switch b.Action {
			case "on", "off", "run", "restore", "fetch", "delete":
				return "backup-" + b.Action, b.Name, b.File, true
			case "keep-local":
				return "backup-keep-local", b.Name, b.File + "，操作人选择不再补传，不计为异地送达，现有文件按本地策略轮换", true
			case "retry-upload":
				detail := ""
				if b.RetryPolicy != "" {
					detail = "操作人已确认按变更后的异地策略继续补传"
				}
				return "backup-retry-upload", b.Name, detail, true
			}
		}
	case "selinux":
		if s := q.SELinux; s != nil {
			switch s.Action {
			case "set-mode":
				d := s.Mode
				if s.Persist {
					d += "（持久化）"
				} else {
					d += "（临时）"
				}
				return "selinux", "mode", d, true
			case "sync-config":
				return "selinux", "config", "同步重启配置与当前运行态", true
			case "apply-fix":
				var parts []string
				if s.Fix != nil {
					if n := len(s.Fix.ExecPaths); n > 0 {
						parts = append(parts, fmt.Sprintf("%d 个程序标签", n))
					}
					if n := len(s.Fix.EnvPaths); n > 0 {
						parts = append(parts, fmt.Sprintf("%d 个环境文件标签", n))
					}
					if n := len(s.Fix.FileDirs); n > 0 {
						parts = append(parts, fmt.Sprintf("%d 个目录标签", n))
					}
					if n := len(s.Fix.Ports); n > 0 {
						parts = append(parts, fmt.Sprintf("%d 个端口标签", n))
					}
					if n := len(s.Fix.Booleans); n > 0 {
						parts = append(parts, fmt.Sprintf("%d 个布尔项", n))
					}
				}
				return "selinux", "policy", strings.Join(parts, "、"), true
			}
		}
	}
	return "", "", "", false
}
