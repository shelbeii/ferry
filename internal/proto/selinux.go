package proto

// SELinuxStatus 服务器 SELinux 运行态与持久化配置的完整快照。
type SELinuxStatus struct {
	Runtime      string   `json:"runtime,omitempty"`      // Enforcing | Permissive | Disabled | ""（无 SELinux）
	Config       string   `json:"config,omitempty"`       // enforcing | permissive | disabled | ""
	ConfigPath   string   `json:"configPath,omitempty"`   // /etc/selinux/config
	LSMActive    bool     `json:"lsmActive,omitempty"`    // selinuxfs 已挂载或 /sys/kernel/security/lsm 含 selinux
	Mismatch     bool     `json:"mismatch,omitempty"`     // 运行态与持久化配置存在重启风险错配
	MismatchKind string   `json:"mismatchKind,omitempty"` // reboot-enforcing | lsm-inactive-enforcing | reboot-permissive | reboot-disabled
	HasSemanage  bool     `json:"hasSemanage,omitempty"`
	StrictInit   bool     `json:"strictInit,omitempty"` // openEuler 等 init_t 严格受限系统，单补 bin_t 仍可能拦读写/联网/execmem
	OS           string   `json:"os,omitempty"`
	BackupPath   string   `json:"backupPath,omitempty"` // 修改 /etc/selinux/config 时生成的备份路径
	RecentAVCs   []string `json:"recentAvcs,omitempty"` // 可选：近期 AVC 拒绝日志
}

// SELinuxDirRule 目录上下文规则（如 /home/ferry-software/nginx -> httpd_sys_rw_content_t）。
type SELinuxDirRule struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

// SELinuxPortRule 端口上下文规则（如 8000/tcp -> http_port_t）。
type SELinuxPortRule struct {
	Port  int    `json:"port"`
	Proto string `json:"proto"` // tcp | udp
	Type  string `json:"type"`
}

// SELinuxFixSpec 保持 Enforcing 时可一键补齐的精细策略项。
type SELinuxFixSpec struct {
	ExecPaths       []string          `json:"execPaths,omitempty"`       // 设为 bin_t
	EnvPaths        []string          `json:"envPaths,omitempty"`        // 设为 etc_t
	FileDirs        []SELinuxDirRule  `json:"fileDirs,omitempty"`        // semanage fcontext + restorecon -R
	Ports           []SELinuxPortRule `json:"ports,omitempty"`           // semanage port
	Booleans        []string          `json:"booleans,omitempty"`        // setsebool -P <name> 1
	AllowPkgChanges bool              `json:"allowPkgChanges,omitempty"` // 安装 semanage 时允许顺带升级已有包
}

// Empty 没有任何需要执行的策略修复项。
func (f *SELinuxFixSpec) Empty() bool {
	return f == nil || (len(f.ExecPaths) == 0 && len(f.EnvPaths) == 0 && len(f.FileDirs) == 0 && len(f.Ports) == 0 && len(f.Booleans) == 0)
}

// SELinuxReq agent selinux 命令请求。
type SELinuxReq struct {
	Action      string          `json:"action"` // status | set-mode | sync-config | apply-fix
	Mode        string          `json:"mode,omitempty"`
	Persist     bool            `json:"persist,omitempty"`
	Fix         *SELinuxFixSpec `json:"fix,omitempty"`
	IncludeAVCs bool            `json:"includeAvcs,omitempty"`
}

// SELinuxBlock 操作被 SELinux 拦截时的结构化诊断载荷。
type SELinuxBlock struct {
	Operation  string          `json:"operation,omitempty"`  // swinstall | swcontrol | swupgrade | swrestore | swservice | deploy | control
	Subject    string          `json:"subject,omitempty"`    // 实例名或应用名
	Unit       string          `json:"unit,omitempty"`       // systemd 单元名
	Dir        string          `json:"dir,omitempty"`        // 安装/部署目录
	Cause      string          `json:"cause"`                // exec-denied | env-file-denied | dir-denied | port-denied | missing-label | runtime-avc
	Summary    string          `json:"summary"`              // 面向用户的直白原因说明
	AVCSamples []string        `json:"avcSamples,omitempty"` // 最多 5 条脱敏后的近期 AVC 拒绝日志
	Status     SELinuxStatus   `json:"status"`               // 拦截发生时服务器的完整 SELinux 状态
	Fix        *SELinuxFixSpec `json:"fix,omitempty"`        // 可选的精细策略修复方案
	Recommend  string          `json:"recommend,omitempty"`  // permissive | apply-fix | sync-config
}

// FailDetail 失败结果附加的结构化诊断数据（软件安装/控制等命令在 CodeFailed 时可选返回）。
type FailDetail struct {
	SELinux *SELinuxBlock `json:"selinux,omitempty"`
}
