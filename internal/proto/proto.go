// Package proto 定义 ferry（本机引擎）与 ferry-agent（服务器端助手）之间的协议。
//
// 引擎通过 SSH 执行 `ferry-agent <命令>`，把 Request 以 JSON 写入 stdin；
// agent 向 stdout 逐行输出 JSON：若干 {"t":"ev"} 事件，最后一行 {"t":"result"}。
// 进程退出码与 Result.RC 一致。
package proto

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
)

// Version 协议版本。引擎与 agent 版本不一致时 agent 拒绝执行（agent 按内容寻址上传，版本总是匹配的）。
const Version = 20

// 结果码（同时是 agent 的进程退出码）。
const (
	CodeOK       = 0 // 成功
	CodeFailed   = 1 // 有应用失败（已按要求回滚）
	CodeBadInput = 2 // 请求无效
	CodeVerify   = 3 // 上传文件校验未通过，未改动任何应用
	CodeLocked   = 4 // 另一个部署/回滚/启停正在进行
	CodeConfirm  = 5 // 要用户同意后才能继续（数据里说明要同意什么），服务器上没有改动
)

// 应用类型。
const (
	TypeJava   = "java"   // Spring Boot 等可执行 JAR，systemd 管理
	TypeBinary = "binary" // 原生可执行文件（Go、GraalVM Native……），systemd 管理
	TypeStatic = "static" // 静态站点（前端 dist），切换 current 链接后可选执行 reload
	// 下面三种上传的是目录（源码或构建好的目录），由 service.exec 启动，systemd 管理
	TypePython = "python" // Python（FastAPI / Flask / Django……，uvicorn、gunicorn 启动）：依赖在服务器上装进 venv
	TypeNode   = "node"   // Node 服务端（Next.js、NestJS、Express……）：依赖在服务器上装（npm ci）
	TypeDotnet = "dotnet" // .NET（ASP.NET Core 等，dotnet publish 的目录）
)

// DirService 上传目录、作为服务运行的类型（python、node、dotnet）。
func DirService(t string) bool { return t == TypePython || t == TypeNode || t == TypeDotnet }

// Deps 服务器上装依赖（python：venv + pip；node：npm / yarn / pnpm）。依赖文件没变就用上次装好的。
type Deps struct {
	Kind     string `json:"kind"`               // python | node
	Registry string `json:"registry,omitempty"` // pip 的 index-url / npm 的 registry
	Python   string `json:"python,omitempty"`   // 建 venv 用的 Python，默认 python3
	Node     string `json:"node,omitempty"`     // 指定 Node 安装路径，依赖安装与服务使用同一 Node。
}

// Request 一次 agent 调用的输入。不同命令只用到其中一部分字段。
type Request struct {
	Proto   int    `json:"proto"`
	Root    string `json:"root"`    // 服务器上的部署根目录
	Project string `json:"project"` // 项目名
	Target  string `json:"target"`  // 目标名（只用于记录）
	Actor   string `json:"actor"`   // 操作人（本机 用户@主机）

	Apps []AppSpec `json:"apps"` // 本次涉及的应用（已按顺序排列）

	// deploy
	Stage      string        `json:"stage,omitempty"`    // 上传目录
	Releases   []ReleaseSpec `json:"releases,omitempty"` // 每个应用一项
	NoRollback bool          `json:"noRollback,omitempty"`

	// control
	Action string `json:"action,omitempty"` // start | stop | restart

	// secretset
	RestartSecrets bool `json:"restartSecrets,omitempty"`

	// rollback
	ExpectCurrent *string `json:"expectCurrent,omitempty"` // Rollback approval snapshot.
	To            string  `json:"to,omitempty"`            // 目标版本 ID；空 = 当前版本之前最近一个没失败的版本

	// libcache
	Seed bool `json:"seed,omitempty"` // 从各 Java 应用的当前版本抽取依赖到缓存
	// Sites prepare 时同时返回各静态站点当前版本的文件清单（静态站点只传变化的文件）
	Sites bool `json:"sites,omitempty"`
	// DockerImages / DockerLayers prepare 时查询目标服务器 dockerd 已有的镜像 ID 与缓存的层 diffID
	DockerImages []string `json:"dockerImages,omitempty"`
	DockerLayers bool     `json:"dockerLayers,omitempty"`

	// history
	Limit int `json:"limit,omitempty"`
	// HistoryQuery 不为空时按条件分页读，回 HistoryPage；为空时回最近 Limit 条（[]HistoryEntry）
	HistoryQuery *HistoryQuery `json:"historyQuery,omitempty"`

	// logread：读归档的运行日志（LogRun 为空 = 当前运行）
	LogRelease string `json:"logRelease,omitempty"`
	LogRun     string `json:"logRun,omitempty"`
	LogFile    string `json:"logFile,omitempty"` // 相对 shared 的路径；可以有通配符（取最近修改的）；loggrep 为空 = 这次运行的全部文件
	Lines      int    `json:"lines,omitempty"`
	// Around logread：看第 Around 行附近（搜索结果点进来）；0 = 看末尾
	Around int `json:"around,omitempty"`
	// AroundOffset logread：按文件字节偏移直接定位（O(1) Seek）；优先于 Around 用于普通未压缩日志文件
	AroundOffset int64 `json:"aroundOffset,omitempty"`
	// logtail：看服务输出（journald）还是日志文件；LogDiag 为 diagLogs 的第一个（LogFile 为空时看它）；
	// LogService 仅用于 type: compose，按子服务名查看容器日志；LogFollow 之后要持续输出（返回从哪里接着看）
	LogJournal bool   `json:"logJournal,omitempty"`
	LogDiag    string `json:"logDiag,omitempty"`
	LogService string `json:"logService,omitempty"`
	LogFollow  bool   `json:"logFollow,omitempty"`
	// loggrep：关键字、区分大小写、每条结果带前后几行
	Grep        string `json:"grep,omitempty"`
	GrepCase    bool   `json:"grepCase,omitempty"`
	GrepContext int    `json:"grepContext,omitempty"`
	// GrepAll 搜索完整的日志文件。默认每个文件只搜最近 128MB（GB 级日志全读一遍要几十秒）
	GrepAll bool `json:"grepAll,omitempty"`

	// FerryDir 服务器上 ferry 组件的目录（agent、运行环境）
	FerryDir string `json:"ferryDir,omitempty"`
	// runtime：安装上传目录里的 JDK
	Runtime *RuntimeSpec `json:"runtime,omitempty"`
	// RuntimePath 是需要卸载的运行环境的实际程序路径。
	RuntimePath string `json:"runtimePath,omitempty"`

	// preflight：自动修正权限。"plan" 列出将要做的修改（Fixable），"apply" 修改后重新检查（Fixed）
	FixPerms         string `json:"fixPerms,omitempty"`
	AllowPublicPerms bool   `json:"allowPublicPerms,omitempty"`

	// 锁等待：0 = 拿不到立即失败
	LockWaitSec int `json:"lockWaitSec,omitempty"`
	// Detail releases：同时返回运行中的版本的单元文件（部署前比较）
	Detail bool `json:"detail,omitempty"`
	// KeepDir keepscan：列出运行中的版本里这个目录下的（相对站点目录 / 版本目录，"." = 最上层；空 = 不列）
	KeepDir string `json:"keepDir,omitempty"`
	// Monitor monitor：服务器监控的设置
	Monitor *MonitorSpec `json:"monitor,omitempty"`
	// 数据备份：backup 命令
	Backup *BackupSpec `json:"backup,omitempty"`

	// 软件：swinstall 的内容；swcontrol / swremove / swlogs 的实例名（Action、Lines 同上）
	Install        *SoftwarePlan          `json:"install,omitempty"`
	DBTools        string                 `json:"dbTools,omitempty"`
	Instance       string                 `json:"instance,omitempty"`
	SoftwareConfig *SoftwareConfigRequest `json:"softwareConfig,omitempty"`
	SwServiceEdit  *SwServiceEdit         `json:"swServiceEdit,omitempty"`
	Purge          bool                   `json:"purge,omitempty"`   // swremove：连安装目录（数据）一起删除
	LogMain        bool                   `json:"logMain,omitempty"` // swlogs：看软件自己的日志文件（否则看 journald）
	// swcheck：安装前检查（上传之前发现问题，不用白传）
	SwCheck        *SwCheckSpec   `json:"swCheck,omitempty"`
	SwResolve      *SwResolveSpec `json:"swResolve,omitempty"`
	SoftwareTaskID string         `json:"softwareTaskId,omitempty"`
	// swunit：不是 Ferry 装的软件，按系统服务或 Docker 容器启停、看日志（Action 为 start / stop / restart / logs）
	SwUnit      string `json:"swUnit,omitempty"`
	SwContainer string `json:"swContainer,omitempty"`

	// portset：防火墙放行 / 关闭 / 持久化端口（Action 为 open / close / persist）
	Port       int    `json:"port,omitempty"`
	PortEnd    int    `json:"portEnd,omitempty"`    // 可选端口范围上限（> Port 时表示端口范围，如 8000-8100）
	PortProto  string `json:"portProto,omitempty"`  // tcp（默认）| udp
	PortSource string `json:"portSource,omitempty"` // 可选来源 IP / CIDR（如 10.0.0.0/8；空 = 全部来源）
	// KeepPorts 不许关闭的端口（Ferry 连这台服务器用的 SSH 端口）；sshd 监听的端口 agent 自己找
	KeepPorts []int `json:"keepPorts,omitempty"`
	// fwenable：打开防火墙前先放行这些端口（8080/tcp……；SSH 端口 agent 自己加上）；RestartDocker 打开（fwdisable：关闭）后重启 Docker
	Allow         []string `json:"allow,omitempty"`
	RestartDocker bool     `json:"restartDocker,omitempty"`
	// fwinstall / fwuninstall / fwauth-*：防火墙安装、卸载与卸载认证
	FirewallKind          string   `json:"firewallKind,omitempty"`          // firewalld | ufw | nftables | iptables
	FirewallEnable        bool     `json:"firewallEnable,omitempty"`        // fwinstall：安装完成后立即启用（firewalld / ufw）
	FirewallProxy         string   `json:"firewallProxy,omitempty"`         // fwinstall：经本机代理下载时的代理地址
	FirewallNoProxy       []string `json:"firewallNoProxy,omitempty"`       // fwinstall：服务器直连的软件源主机
	FirewallAllowChg      bool     `json:"firewallAllowChg,omitempty"`      // fwinstall：允许顺带改动已装的系统包
	FlushRules            bool     `json:"flushRules,omitempty"`            // fwuninstall：卸载 iptables / nftables 时同时清空当前内核拦截规则
	FirewallToken         string   `json:"firewallToken,omitempty"`         // fwuninstall：认证通过后服务端签发的一次性令牌
	FirewallAuthMethod    string   `json:"firewallAuthMethod,omitempty"`    // fwauth-issue：认证方式（sudo-password | ssh-password | key-passphrase | ssh-key-challenge）
	FirewallChallengeID   string   `json:"firewallChallengeId,omitempty"`   // fwauth-issue：免密密钥认证时的挑战 ID
	FirewallChallengeCode string   `json:"firewallChallengeCode,omitempty"` // fwauth-issue：免密密钥认证时用户输入的挑战码

	// audit：Audit 不为空时追加这一条审计记录；否则按 AuditQuery 读（见 audit.go）
	Audit      *AuditEntry `json:"audit,omitempty"`
	AuditQuery *AuditQuery `json:"auditQuery,omitempty"`

	// selinux：查看状态、切换模式、同步持久化配置或补齐精细策略（见 selinux.go）
	SELinux *SELinuxReq `json:"selinux,omitempty"`
}

// AppSpec 应用在某个目标上的完整描述。所有模板变量都已由引擎展开。
type AppSpec struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	FileName string `json:"fileName,omitempty"` // java/binary：版本目录里的文件名
	// Deps python、node：部署时在服务器上装依赖；nil = 不装
	Deps *Deps `json:"deps,omitempty"`
	// Executables 上传的目录里要能执行的文件（相对版本目录，如 .NET 自带运行时发布的程序）
	Executables []string `json:"executables,omitempty"`
	// Root 应用自己的部署根目录（应用目录为 <Root>/apps/<Name>）；空 = 请求的 Root
	Root string `json:"root,omitempty"`
	// Java java 应用用的 java（预检时查它的版本）；用 Ferry 提供的 JDK 时为空
	Java string `json:"java,omitempty"`
	// RuntimeJava 用 Ferry 提供的 JDK 的大版本（java 在 <FerryDir>/runtimes/java-<N>/bin/java）
	RuntimeJava int `json:"runtimeJava,omitempty"`
	// RuntimeVersion 锁定的 JDK 版本（如 25.0.4.1+1）：java 在 <FerryDir>/runtimes/<JavaPinLink(版本)>/bin/java，
	// 不用 java-N（同一台服务器上别的项目升级 JDK 影响不到它）
	RuntimeVersion string `json:"runtimeVersion,omitempty"`

	Unit         string               `json:"unit,omitempty"`     // systemd 单元名（含 .service）；static 为空
	UnitText     string               `json:"unitText,omitempty"` // 渲染好的单元文件内容
	Secrets      *AppSecretValues     `json:"secrets,omitempty"`
	Requirements *ServiceRequirements `json:"requirements,omitempty"`
	User         string               `json:"user,omitempty"` // 运行用户：版本目录、shared 目录归它所有
	Conflict     []string             `json:"conflicts,omitempty"`
	// NoAutostart service.autostart: false：部署、启动后不设开机自启
	NoAutostart bool `json:"noAutostart,omitempty"`
	// BootDelaySec service.autostartDelay：开机后等这么多秒再启动（用 systemd 定时器，服务本身不设开机自启）；0 = 开机马上启动
	BootDelaySec int `json:"bootDelaySec,omitempty"`

	SharedDirs []string `json:"sharedDirs,omitempty"` // shared 下要创建的子目录（属主为 User）
	// ArchiveLogs shared 下的日志目录：切换版本时随离开的版本归档，新的运行从空目录开始
	ArchiveLogs []string `json:"archiveLogs,omitempty"`
	// ArchiveLogsSet 是否在配置中显式设置了 service.archiveLogs（为 true 且 ArchiveLogs 为空时表示明确禁用归档）
	ArchiveLogsSet bool     `json:"archiveLogsSet,omitempty"`
	DiagLogs       []string `json:"diagLogs,omitempty"` // 启动失败时输出尾部的日志文件（绝对路径）

	Health Health `json:"health"`

	// static
	Link   string `json:"link,omitempty"`   // 额外维护的一个指向 current 的链接（如 nginx root）
	Reload string `json:"reload,omitempty"` // 切换后执行的命令（sh -c），失败则切回
	// NginxConf 由 Ferry 的 nginx 运行的静态站点（Unit 不为空）：放进版本目录的 nginx.conf
	NginxConf string `json:"nginxConf,omitempty"`
	// RuntimeNginx 用到的 Ferry 提供的 nginx（部署根目录 runtimes 下的链接名：nginx 或 nginx-1.30）
	RuntimeNginx  string   `json:"runtimeNginx,omitempty"`
	NginxInstance string   `json:"nginxInstance,omitempty"`
	SiteNames     []string `json:"siteNames,omitempty"`
	SitePort      string   `json:"sitePort,omitempty"` // static.port：部署前检查端口有没有被别人占着
	// SiteDir static.siteDir：服务器上已有站点的网站目录，每次部署把这一版的文件换进去（不碰 nginx 配置）
	SiteDir string `json:"siteDir,omitempty"`

	KeepReleases int `json:"keepReleases"`

	// Keep 部署时保留服务器上的文件、目录（不用包里的），见 KeepItem
	Keep []KeepItem `json:"keep,omitempty"`

	// Hooks 部署与回滚时在服务器上执行的命令
	Hooks *Hooks `json:"hooks,omitempty"`
	// HookEnv / HookEnvFiles 钩子的环境变量：和服务一样的 env、envFile（以 - 开头表示文件不存在也不报错）
	HookEnv      map[string]string `json:"hookEnv,omitempty"`
	HookEnvFiles []string          `json:"hookEnvFiles,omitempty"`

	// ZD 不停机发布（java / binary）：两个槽位轮流用。设置了时 Unit、UnitText、Health 是槽位 a 的
	ZD *ZeroDowntime `json:"zd,omitempty"`
	// TLS 由 Ferry 的 nginx 运行的站点：自动申请、续期 HTTPS 证书
	TLS   *TLSSpec      `json:"tls,omitempty"`
	HTTPS *BackendHTTPS `json:"https,omitempty"`
	// Job 定时任务：Unit 是 oneshot 的服务（不开机自启），由 Job.Timer 这个定时器按时启动
	Job *JobSpec `json:"job,omitempty"`
	// Docker / Compose 容器应用描述
	Docker  *DockerSpec  `json:"docker,omitempty"`
	Compose *ComposeSpec `json:"compose,omitempty"`
}

type ServiceRequirements struct {
	RequiredEnv        []string            `json:"requiredEnv,omitempty"`
	AvailableSecretEnv []string            `json:"availableSecretEnv,omitempty"`
	Dependencies       []ServiceDependency `json:"dependencies,omitempty"`
}

type ServiceDependency struct {
	Name     string `json:"name"`
	Protocol string `json:"protocol,omitempty"`
	Address  string `json:"address"`
}

// BackendHTTPS 是与应用版本分开配置、由 nginx 提供的 HTTPS 入口。
type BackendHTTPS struct {
	TLS      TLSSpec `json:"tls"`
	Cert     string  `json:"cert,omitempty"`
	Key      string  `json:"key,omitempty"`
	Port     int     `json:"port"`
	HTTP     bool    `json:"http,omitempty"`
	Instance string  `json:"instance,omitempty"`
	Unit     string  `json:"unit,omitempty"`
	UnitText string  `json:"unitText,omitempty"`
	Config   string  `json:"config"`
	Binary   string  `json:"binary,omitempty"`
	Prefix   string  `json:"prefix,omitempty"`
	Upstream string  `json:"upstream,omitempty"`
}

const BackendHTTPSUpstream = "{{FERRY_HTTPS_UPSTREAM}}"

// TLSSpec 自动申请 HTTPS 证书（ACME，默认 Let's Encrypt）。证书放在 .ferry/apps/<app>/tls/，nginx 配置里写这个位置；
// 服务器上的 ferry-acme.timer 每天检查一次，快到期时续期并重新加载 nginx。
type TLSSpec struct {
	Domains []string `json:"domains"`
	Email   string   `json:"email,omitempty"`
	CA      string   `json:"ca"` // ACME 目录地址
	// DNS 用 DNS 验证（aliyun | dnspod | cloudflare）；空 = HTTP 验证（站点的 http 端口要是 80，挑战文件放在 Webroot）
	DNS string `json:"dns,omitempty"`
	// DNSCred DNS 服务商的 API 密钥（本机有就带上，存到服务器上供续期用；不带时用服务器上已经存的）
	DNSCred map[string]string `json:"dnsCred,omitempty"`
	Webroot string            `json:"webroot,omitempty"` // HTTP 验证的文件放在这里（nginx 的 /.well-known/acme-challenge/ 指向它）
}

// MonitorSpec 服务器监控（monitor 命令）：服务器上的定时器每隔几分钟检查一次，有问题时发通知。
// 一台服务器上可以有几个项目各自开着（各自的通知），按「项目 / 目标」区分。
type MonitorSpec struct {
	Action      string `json:"action"` // on | off | status | check（只检查、不发通知）| test（发一条测试告警）| metrics | silence | unsilence
	Project     string `json:"project"`
	Target      string `json:"target"`
	Host        string `json:"host,omitempty"`
	IntervalMin int    `json:"intervalMin,omitempty"` // 默认 5
	DiskPct     int    `json:"diskPct,omitempty"`     // 磁盘用到百分之几告警，默认 90
	InodePct    int    `json:"inodePct,omitempty"`    // inode 用到百分之几告警，默认 90
	AllMounts   *bool  `json:"allMounts,omitempty"`   // 是否扫描全部真实磁盘挂载点，默认 true
	CertDays    int    `json:"certDays,omitempty"`    // HTTPS 证书还剩几天告警，默认 14
	MemPct      int    `json:"memPct,omitempty"`      // 内存用到百分之几告警，默认 90
	LoadX       int    `json:"loadX,omitempty"`       // 负载（15 分钟平均）超过 CPU 核数的几倍告警，默认 2
	// PingURL 每次检查完访问一下的地址（Healthchecks.io、Uptime Kuma 的 Push 监控）：服务器宕机、断网时那边收不到，由那边告警
	PingURL  string           `json:"pingUrl,omitempty"`
	Channels []MonitorChannel `json:"channels,omitempty"`
	// Apps 项目里各应用单元的健康检查（部署时服务器上也会记下最新的；这里给没重新部署过的应用用）
	Apps []MonitorApp `json:"apps,omitempty"`
	// SilenceMinutes / SilenceReason 维护静默窗口（action=silence）
	SilenceMinutes int    `json:"silenceMinutes,omitempty"`
	SilenceReason  string `json:"silenceReason,omitempty"`
	// Range 历史指标查询区间（action=metrics）：24h | 7d
	Range string `json:"range,omitempty"`
}

// MetricSample 一次 monitor-run 采集的轻量系统资源快照。
type MetricSample struct {
	TS           int64   `json:"ts"`
	CPUPct       float64 `json:"cpuPct"`
	MemPct       float64 `json:"memPct"`
	Load1        float64 `json:"load1"`
	Load5        float64 `json:"load5"`
	Load15       float64 `json:"load15"`
	DiskMaxPct   int     `json:"diskMaxPct"`
	NetRxBps     int64   `json:"netRxBps,omitempty"`
	NetTxBps     int64   `json:"netTxBps,omitempty"`
	ProblemCount int     `json:"problemCount,omitempty"`
}

// MonitorEvent 一次告警触发或恢复的历史事件记录。
type MonitorEvent struct {
	EventTime time.Time         `json:"eventTime,omitzero"` // 补发仍指向原事件
	Channels  map[string]string `json:"channels,omitempty"` // 各渠道本次结果，空字符串为成功
	Time      time.Time         `json:"time"`
	Action    string            `json:"action"` // alert | recovered
	Project   string            `json:"project,omitempty"`
	Target    string            `json:"target,omitempty"`
	Lines     []string          `json:"lines"`
	Silenced  bool              `json:"silenced,omitempty"`
	Delivered bool              `json:"delivered"`
	Error     string            `json:"error,omitempty"`
}

// MonitorMetricsResult action=metrics 返回的轻量历史时序指标与告警事件。
type MonitorMetricsResult struct {
	Range   string         `json:"range"`
	Samples []MetricSample `json:"samples"`
	Events  []MonitorEvent `json:"events,omitempty"`
}

// MonitorApp 一个应用单元平时也要通过的健康检查。
type MonitorApp struct {
	App    string `json:"app"`
	Unit   string `json:"unit"`
	Health Health `json:"health"`
}

// MonitorChannel 告警发到哪（地址、加签密钥存在服务器上，只有 root 能读）。
type MonitorChannel struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	URL  string `json:"url,omitempty"`
	Sign string `json:"sign,omitempty"`
}

// MonitorStatus monitor 的结果：开没开、多久检查一次、上次检查的时间、现在有哪些问题。
type MonitorStatus struct {
	On            bool             `json:"on"`
	TimerError    string           `json:"timerError,omitempty"`
	Next          string           `json:"next,omitempty"`
	IntervalMin   int              `json:"intervalMin,omitempty"`
	DiskPct       int              `json:"diskPct,omitempty"`
	InodePct      int              `json:"inodePct,omitempty"`
	AllMounts     *bool            `json:"allMounts,omitempty"`
	CertDays      int              `json:"certDays,omitempty"`
	MemPct        int              `json:"memPct,omitempty"`
	LoadX         int              `json:"loadX,omitempty"`
	PingURL       string           `json:"pingUrl,omitempty"`
	PingError     string           `json:"pingError,omitempty"` // 上次访问 PingURL 失败的原因
	Channels      []string         `json:"channels,omitempty"`  // 发到哪（只有名字）
	LastRun       time.Time        `json:"lastRun,omitzero"`
	SilencedUntil time.Time        `json:"silencedUntil,omitzero"`
	SilenceReason string           `json:"silenceReason,omitempty"`
	PendingCount  int              `json:"pendingCount,omitempty"`
	Problems      []MonitorProblem `json:"problems"`
	RecentEvents  []MonitorEvent   `json:"recentEvents,omitempty"`
	// Sent test：发出去的通知（名字 → 错误；空 = 成功）
	Sent map[string]string `json:"sent,omitempty"`
}

// MonitorProblem 一个问题。
type MonitorProblem struct {
	Key   string    `json:"key"`   // unit:<单元>、disk:<挂载点>、cert:<应用>、firewall……
	Level string    `json:"level"` // bad | warn
	Text  string    `json:"text"`
	Since time.Time `json:"since,omitzero"`
}

// BackupSpec 数据备份（backup 命令）。
//
//	status        查看：开没开、各项上次备份的结果、有几份、待补传数
//	on            打开：记下各项、装上定时器（之后按时备份；部署前要备份的在部署前备份）
//	off           关闭：去掉定时器，已有的备份文件留着
//	before        部署前：开着的话同步各项，执行 beforeDeploy 的；没开什么也不做
//	run           现在备份（Name 空 = 全部）；关着也能用
//	list          列出备份文件（Name 空 = 全部）
//	verify        校验备份文件 SHA-256 与 gzip 完整性（Name/File 空 = 全部）
//	retry-upload  补传之前异地上传失败的备份（Name 空 = 全部）
//	keep-local    经确认只移出指定条目的补传队列，现有文件继续按本地保留策略轮换
//	restore       用 File 恢复 Name（先自动备份一份现在的）
//	delete        删掉 Name 的备份文件 File
//	remote        列出 Name 传到异地（upload）的备份
//	fetch         把异地的 File 取回服务器（解密），之后就能用它恢复
type BackupSpec struct {
	Action  string       `json:"action"`
	Project string       `json:"project"`
	Target  string       `json:"target"`
	Host    string       `json:"host,omitempty"`
	Items   []BackupItem `json:"items,omitempty"`
	Name    string       `json:"name,omitempty"`
	File    string       `json:"file,omitempty"`
	// Force restore：恢复前备份现在的数据失败了也照样恢复
	Force        bool   `json:"force,omitempty"`
	ExpectedSHA  string `json:"expectedSha,omitempty"` // 绑定用户确认时的文件内容
	RestoreID    string `json:"restoreId,omitempty"`
	RetryPolicy  string `json:"retryPolicy,omitempty"`
	ConfirmLocal string `json:"confirmLocal,omitempty"`
	// IncludeFiles status：同时返回所有备份文件列表，避免弹窗发两次请求
	IncludeFiles bool `json:"includeFiles,omitempty"`
}

// BackupItem 一项备份（配置里的 backups，变量已展开）。Kind：mysql | postgres | redis | mongodb | sqlite | paths | command。
type BackupItem struct {
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Database     string   `json:"database,omitempty"`
	Host         string   `json:"host,omitempty"`
	Port         int      `json:"port,omitempty"`
	User         string   `json:"user,omitempty"`
	AuthSource   string   `json:"authSource,omitempty"`
	DataDir      string   `json:"dataDir,omitempty"`
	SQLitePath   string   `json:"sqlitePath,omitempty"`
	Container    string   `json:"container,omitempty"`
	Bin          string   `json:"bin,omitempty"` // mysqldump / pg_dump / redis-cli / mongodump / sqlite3 所在的目录
	Paths        []string `json:"paths,omitempty"`
	Command      string   `json:"command,omitempty"`
	Restore      string   `json:"restore,omitempty"`
	EnvFiles     []string `json:"envFiles,omitempty"`
	OnCalendar   string   `json:"onCalendar"`
	Keep         int      `json:"keep"`
	BeforeDeploy bool     `json:"beforeDeploy,omitempty"`
	// Upload 定时、手动备份完再传一份到对象存储；nil = 不传
	Upload *BackupUpload `json:"upload,omitempty"`
}

// BackupUpload 异地备份的位置（变量已展开）。访问密钥、对称加密密码在 envFile 里；非对称防勒索模式仅需 Recipients 公钥。
type BackupUpload struct {
	Endpoint   string   `json:"endpoint"`
	Bucket     string   `json:"bucket"`
	Region     string   `json:"region,omitempty"`
	Prefix     string   `json:"prefix"` // 以 / 结尾，如 ferry/shop/prod/
	PathStyle  bool     `json:"pathStyle,omitempty"`
	Encrypt    bool     `json:"encrypt"`
	Recipients []string `json:"recipients,omitempty"` // age X25519 公钥（age1...）
	AppendOnly bool     `json:"appendOnly,omitempty"` // 跳过远端旧备份删除
	Keep       int      `json:"keep"`
}

// LocalUploadChoice 在 status 时生成，确认仅适用于这一份归档及当前策略。
type LocalUploadChoice struct {
	Item    string `json:"item"`
	File    string `json:"file"`
	Token   string `json:"token"`
	Missing bool   `json:"missing,omitempty"`
}

// BackupStatus status / on / off / run / verify / retry-upload / keep-local 的结果。
type BackupStatus struct {
	ManualRuns      map[string]BackupRun  `json:"manualRuns,omitempty"`
	On              bool                  `json:"on"`
	TimerError      string                `json:"timerError,omitempty"`
	RetryPolicy     string                `json:"retryPolicy,omitempty"`
	LocalChoices    []LocalUploadChoice   `json:"localChoices,omitempty"`
	PolicyChanges   []string              `json:"policyChanges,omitempty"`
	Dir             string                `json:"dir"` // 备份文件在服务器上的目录
	Items           []BackupItemStatus    `json:"items"`
	Files           []BackupFile          `json:"files,omitempty"`          // list / status --with-files
	PendingUploads  int                   `json:"pendingUploads,omitempty"` // 待补传的异地备份数
	Verified        []BackupVerifyResult  `json:"verified,omitempty"`       // verify 结果
	RestoreFailure  *BackupRestoreFailure `json:"restoreFailure,omitempty"`
	QueueError      string                `json:"queueError,omitempty"`
	RecoveryPending bool                  `json:"recoveryPending,omitempty"`
	Backlog         []BackupBacklog       `json:"backlog,omitempty"`
}

type BackupRestoreFailure struct {
	RestoreID string `json:"restoreId"`
	Code      string `json:"code"`
	Target    string `json:"target"`
	Item      string `json:"item"`
	File      string `json:"file"`
	SHA256    string `json:"sha256"`
}

// BackupBacklog 按备份项汇总。Missing 记录尚未送达且本地已不可用的文件。
type BackupBacklog struct {
	Item         string     `json:"item"`
	Count        int        `json:"count"`
	Bytes        int64      `json:"bytes"`
	Oldest       *time.Time `json:"oldest,omitempty"`
	LastUpload   *time.Time `json:"lastUpload,omitempty"`
	Missing      []string   `json:"missing,omitempty"`
	SpaceWarning string     `json:"spaceWarning,omitempty"`
}

// 同时接受旧秒级名称和带唯一编号的新名称。名称中仍保留可识别的 pre-restore 后缀。
var backupFilename = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*)-\d{8}-\d{6}(_[0-9]{19}[a-f0-9]{16})?(-[a-z-]+)?\.(sql\.gz|tar\.gz|rdb\.gz|archive\.gz|db\.gz|gz)$`)

func ValidBackupFile(item, file string) bool {
	m := backupFilename.FindStringSubmatch(file)
	return len(m) > 0 && m[1] == item
}

// BackupVerifyResult 单个备份文件的完整性校验结果。
type BackupVerifyResult struct {
	State       string `json:"state"` // matched | readable | failed
	Item        string `json:"item"`
	File        string `json:"file"`
	OK          bool   `json:"ok"`
	ExpectedSHA string `json:"expectedSha,omitempty"`
	ActualSHA   string `json:"actualSha,omitempty"`
	GzipOK      bool   `json:"gzipOk"`
	Error       string `json:"error,omitempty"`
}

// BackupItemStatus 一项的情况。Changed：服务器上记的和现在的配置不一样（重新打开或部署一次就同步了）。
type BackupItemStatus struct {
	BackupItem
	Next          string     `json:"next,omitempty"` // 下次定时备份（systemd 的时间）
	TimerError    string     `json:"timerError,omitempty"`
	LastScheduled time.Time  `json:"lastScheduled,omitzero"`
	Last          *BackupRun `json:"last,omitempty"`
	LastOK        *BackupRun `json:"lastOk,omitempty"`
	Count         int        `json:"count"`
	Bytes         int64      `json:"bytes"`
	Changed       bool       `json:"changed,omitempty"`
	Removed       bool       `json:"removed,omitempty"` // 配置里已经没有这一项了（服务器上还开着）
}

// BackupRun 一次备份的结果。Reason：定时 | 部署前 | 手动 | 恢复前。
type BackupRun struct {
	Time   time.Time `json:"time"`
	OK     bool      `json:"ok"`
	Error  string    `json:"error,omitempty"`
	File   string    `json:"file,omitempty"`
	Size   int64     `json:"size,omitempty"`
	SHA256 string    `json:"sha256,omitempty"`
	Sec    float64   `json:"sec"`
	Reason string    `json:"reason"`
	// Uploaded 传到了异地的哪里（s3://桶/文件）；UploadError 没传上去的原因（本机的备份是好的）
	Uploaded      string `json:"uploaded,omitempty"`
	UploadError   string `json:"uploadError,omitempty"`
	EncryptedMode string `json:"encryptedMode,omitempty"` // x25519 | scrypt | ""
}

// BackupFile 服务器上的一个备份文件。
type BackupFile struct {
	Item          string    `json:"item"`
	Name          string    `json:"name"`
	Path          string    `json:"path"` // 服务器上的路径；异地的是 s3://桶/文件
	Size          int64     `json:"size"`
	SHA256        string    `json:"sha256,omitempty"`
	EncryptedMode string    `json:"encryptedMode,omitempty"`
	Time          time.Time `json:"time"`
	// Remote 在异地（remote 列出的）；Local 服务器上已经有同一份了（不用取回）
	Remote bool `json:"remote,omitempty"`
	Local  bool `json:"local,omitempty"`
}

// DefaultCA Let's Encrypt 的 ACME 目录。
const DefaultCA = "https://acme-v02.api.letsencrypt.org/directory"

// ZeroDowntime 不停机发布：新版本在空着的槽位（另一个端口）启动、就绪后再停旧的。
// 槽位的程序目录 apps/<app>/slots/<a|b> 是指向版本目录的链接，running 也是指向运行中的版本的链接。
type ZeroDowntime struct {
	Slots [2]Slot `json:"slots"`
	// DrainSec 新版本就绪、转发切过去之后，等多久再停旧版本（让还在处理的请求做完、注册中心摘掉旧版本）
	DrainSec int `json:"drainSec"`
	// 前面的 Ferry nginx（配置了 listen 时）：单元名、单元文件、nginx 配置（转发到的端口写成 {{FERRY_PORT}}）
	ProxyUnit     string `json:"proxyUnit,omitempty"`
	ProxyUnitText string `json:"proxyUnitText,omitempty"`
	ProxyConf     string `json:"proxyConf,omitempty"`
	ProxyTCP      string `json:"proxyTCP,omitempty"` // 切换后复核本机入口
}

// Slot 一个槽位。
type Slot struct {
	Name     string `json:"name"` // a | b
	Port     int    `json:"port"`
	Unit     string `json:"unit"`
	UnitText string `json:"unitText"`
	Health   Health `json:"health"`
}

// ProxyPort nginx 配置里转发到的端口的占位。
const ProxyPort = "{{FERRY_PORT}}"

// Hooks 部署与回滚时在服务器上执行的命令。
//   - BeforeSwitch：新版本放好之后、停止旧版本之前，工作目录是新版本的目录；失败时不切换，线上照旧
//   - AfterSwitch：新版本就绪之后，工作目录是 running/；失败时回滚（Optional 的只提示）
//   - BeforeRollback：手动回滚切换之前，工作目录是当前运行目录
//   - AfterRollback：手动回滚就绪之后，工作目录是 running/
type Hooks struct {
	BeforeSwitch   []Hook `json:"beforeSwitch,omitempty"`
	AfterSwitch    []Hook `json:"afterSwitch,omitempty"`
	BeforeRollback []Hook `json:"beforeRollback,omitempty"`
	AfterRollback  []Hook `json:"afterRollback,omitempty"`
}

// Hook 一条命令（sh -c），以 User 的身份执行。
type Hook struct {
	Run         string   `json:"run"`
	User        string   `json:"user"`
	TimeoutSec  int      `json:"timeoutSec"`
	Optional    bool     `json:"optional,omitempty"`    // 失败只提示，不中止部署
	Once        bool     `json:"once,omitempty"`        // 多目标部署时仅在首个待切换目标执行
	SecretsAll  bool     `json:"secretsAll,omitempty"`  // 注入全部应用密钥（.ferry-secrets.env）
	SecretNames []string `json:"secretNames,omitempty"` // 仅注入显式声明的密钥名
}

// Health 就绪判断。TCP、HTTP 都为空时：进程持续运行 StableSec 秒即就绪。
type Health struct {
	Host            string `json:"host,omitempty"` // HTTP 虚拟主机的 Host。
	TCP             string `json:"tcp,omitempty"`  // host:port
	HTTP            string `json:"http,omitempty"` // 完整 URL
	Status          []int  `json:"status,omitempty"`
	Contains        string `json:"contains,omitempty"`
	TimeoutSec      int    `json:"timeoutSec"`
	StableSec       int    `json:"stableSec,omitempty"`       // 健康检查通过后还要再稳定运行的秒数
	FastMismatchSec int    `json:"fastMismatchSec,omitempty"` // 进程持续存活且只监听其他端口超过该秒数时提前报错（0 = 仅提示不提前中止）
}

// ReleaseSpec 一个应用本次要发布的版本。
type ReleaseSpec struct {
	App     string `json:"app"`
	ID      string `json:"id"`
	File    string `json:"file"`              // 上传目录中的最终文件名（java/binary 为程序，static 为 tar.gz）
	Plan    string `json:"plan,omitempty"`    // 增量上传：拼装计划文件
	Pack    string `json:"pack,omitempty"`    // 增量上传：原样字节文件
	Archive bool   `json:"archive,omitempty"` // static：File 是 tar.gz，需要解开
	// Site static：站点全部文件的清单（JSON 的 []SiteFile，上传目录中的文件名），存进版本记录，下次部署据此只传变化的文件
	Site       string `json:"site,omitempty"`
	SiteSHA256 string `json:"siteSha256,omitempty"`
	// SiteDelta File 里只有变化的文件：其余的从当前版本复制，按 Site 逐个核对
	SiteDelta bool   `json:"siteDelta,omitempty"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	// Files 附带文件（配置文件等）打成的 tar.gz（上传目录中的文件名）：解到版本目录里，和程序放在一起
	Files       string          `json:"files,omitempty"`
	FilesSHA256 string          `json:"filesSha256,omitempty"`
	FilesSize   int64           `json:"filesSize,omitempty"`
	Docker      *DockerRelease  `json:"docker,omitempty"`
	Compose     *ComposeRelease `json:"compose,omitempty"`
	Meta        ReleaseMeta     `json:"meta"`
}

// ReleaseMeta 写进版本目录的 release.json。
type ReleaseMeta struct {
	ID         string    `json:"id"`
	App        string    `json:"app"`
	SHA256     string    `json:"sha256"`
	Size       int64     `json:"size"`
	Commit     string    `json:"commit,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	Dirty      bool      `json:"dirty,omitempty"`
	BuiltAt    time.Time `json:"builtAt,omitempty"`
	DeployedAt time.Time `json:"deployedAt,omitempty"`
	DeployedBy string    `json:"deployedBy,omitempty"`
	Source     string    `json:"source,omitempty"` // 本机产物路径
	// Files 附带文件放到版本目录里的位置（文件或目录）
	Files []string `json:"files,omitempty"`
	// FileSums 附带文件里每个文件的 sha256（相对版本目录的路径 → sha256）：下次部署时比较哪些文件改了
	FileSums map[string]string `json:"fileSums,omitempty"`
	// Kept 部署时保留了服务器上的（用的不是包里的）：路径，共用的后面带「（共用）」
	Kept   []string           `json:"kept,omitempty"`
	Docker *ReleaseDockerMeta `json:"docker,omitempty"`
}

// reservedFileNames 版本目录里归 Ferry 用的名字（运行日志、站点文件、以前放在版本目录里的 Ferry 文件）：附带文件不能用。
var reservedFileNames = []string{"logs", "www", ".ferry", "release.json", "unit.service", "nginx.conf", ".failed", ".libs-seeded", ".logruns", AppSecretsFile}

// CheckExtraFile 检查附带文件放到的位置 to：版本目录里的相对路径（用 /），不能越界，
// 不能占用程序文件名 program（空 = 不查）和 Ferry 用的名字。
func CheckExtraFile(to, program string) error {
	if to == "" {
		return fmt.Errorf("放到的位置不能为空")
	}
	if strings.Contains(to, `\`) || strings.ContainsFunc(to, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("放到的位置 %q 里有不能用的字符（路径用 /）", to)
	}
	if path.IsAbs(to) {
		return fmt.Errorf("放到的位置 %q 要写相对路径（相对程序所在的目录）", to)
	}
	if c := path.Clean(to); c != to || c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return fmt.Errorf("放到的位置 %q 无效：不能有 .、..、多余的 /", to)
	}
	top, _, _ := strings.Cut(to, "/")
	if program != "" && top == program {
		return fmt.Errorf("放到的位置 %q 和程序文件同名", to)
	}
	for _, r := range reservedFileNames {
		if top == r {
			if r == "logs" {
				return fmt.Errorf("放到的位置 %q 不能用：logs 是程序运行日志的目录", to)
			}
			return fmt.Errorf("放到的位置 %q 不能用：%s 是 Ferry 自己用的名字", to, r)
		}
	}
	return nil
}

// Event agent 输出的过程事件。
type Event struct {
	T     string `json:"t"` // "ev"
	Time  string `json:"time,omitempty"`
	Level string `json:"level"` // info | warn | error
	Code  string `json:"code"`  // 见下方常量
	App   string `json:"app,omitempty"`
	Msg   string `json:"msg"`
}

// 事件码。
const (
	EvInfo         = "INFO"
	EvWarn         = "WARN"
	EvLock         = "LOCK"
	EvCache        = "CACHE"
	EvAssemble     = "ASSEMBLE"
	EvVerify       = "VERIFY"
	EvRelease      = "RELEASE"
	EvStop         = "STOP"
	EvSwitch       = "SWITCH"
	EvUnit         = "UNIT"
	EvStart        = "START"
	EvWait         = "WAIT"
	EvReady        = "READY"
	EvCrash        = "CRASH"
	EvFail         = "FAIL"
	EvDiag         = "DIAG"
	EvRollback     = "ROLLBACK"
	EvAbort        = "ABORT"
	EvPrune        = "PRUNE"
	EvReload       = "RELOAD"
	EvLogs         = "LOGS"
	EvRuntime      = "RUNTIME"
	EvSoftware     = "SOFTWARE"
	EvInstallPhase = "INSTALL_PHASE"
	EvInstallTask  = "INSTALL_TASK"
	EvHeartbeat    = "HEARTBEAT"
	EvFirewall     = "FIREWALL"
	EvHook         = "HOOK"
	EvCert         = "CERT"
	EvKeep         = "KEEP"
)

// Result agent 的最后一行输出。
type Result struct {
	T        string          `json:"t"` // "result"
	RC       int             `json:"rc"`
	Msg      string          `json:"msg,omitempty"`
	AuditErr string          `json:"auditErr,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
}

// ---------------------------------------------------------------- 各命令的结果数据

// Preflight 服务器环境。
type Preflight struct {
	OS             string            `json:"os"`   // /etc/os-release PRETTY_NAME
	Arch           string            `json:"arch"` // amd64 / arm64（agent 编译架构）
	Kernel         string            `json:"kernel"`
	Systemd        int               `json:"systemd"` // 主版本号，0 = 没有 systemd
	SELinux        string            `json:"selinux,omitempty"`
	SELinuxInfo    *SELinuxStatus    `json:"selinuxInfo,omitempty"`
	UID            int               `json:"uid"`
	Users          map[string]bool   `json:"users"`         // 运行用户是否存在
	RootFreeMB     int64             `json:"rootFreeMB"`    // 部署根目录所在分区剩余空间
	RootOwner      string            `json:"rootOwner"`     // 部署根目录属主
	Commands       map[string]string `json:"commands"`      // 需要的命令 → 路径（缺失为空）
	ExistingUnits  map[string]string `json:"existingUnits"` // 单元 → managed（ferry 管理）/ foreign（其他来源）/ 空
	Problems       []string          `json:"problems"`      // 阻止部署的问题
	Warnings       []string          `json:"warnings"`      // 提示
	AgentVersion   string            `json:"agentVersion"`
	ProtoVersion   int               `json:"protoVersion"`
	DeployRootUsed bool              `json:"deployRootUsed"`      // 部署根目录已存在
	AppRoots       []RootInfo        `json:"appRoots,omitempty"`  // 应用单独设置的部署根目录
	Fixable        []string          `json:"fixable,omitempty"`   // FixPerms=plan：部署时会自动修正的权限
	Fixed          []string          `json:"fixed,omitempty"`     // FixPerms=apply：已经修正的权限
	Javas          map[string]Java   `json:"javas,omitempty"`     // 各应用 service.java 的版本
	Runtimes       map[int]Runtime   `json:"runtimes,omitempty"`  // 服务器上 Ferry 提供的 JDK：大版本 → 当前安装的
	JDKs           []Runtime         `json:"jdks,omitempty"`      // 服务器上 Ferry 装过的全部 JDK（锁定版本时按 ID 找）
	JavaPins       map[string]string `json:"javaPins,omitempty"`  // 锁定版本的链接 → 指向的 JDK（ID）
	JavaFound      []Java            `json:"javaFound,omitempty"` // 服务器上找到的其他 JDK
	// Nginx 部署根目录下 Ferry 提供的 nginx：链接名（nginx、nginx-1.30）→ 当前指向的
	Nginx map[string]Runtime `json:"nginx,omitempty"`
	// Docker 服务器上的 Docker / Compose 运行环境（包含容器应用时采集）
	Docker *DockerPreflight `json:"docker,omitempty"`
}

// RuntimeSpec 要安装的运行环境：JDK（上传目录里的 tar.gz，装到 FerryDir）或 nginx（单个程序，装到部署根目录）。
type RuntimeSpec struct {
	Kind      string `json:"kind,omitempty"` // 空 = JDK；nginx
	Arch      string `json:"arch,omitempty"`
	Component string `json:"component,omitempty"` // .NET: aspnetcore、runtime、sdk
	// nginx：链接名（nginx、nginx-1.30）与完整版本
	Link    string `json:"link,omitempty"`
	Version string `json:"version,omitempty"`
	ID      string `json:"id"`   // 如 jdk-17.0.13_11-x64
	Java    int    `json:"java"` // 大版本
	// Dir JDK 装到这个目录下的 <ID> 文件夹；空 = <FerryDir>/runtimes。jdklist 用它限定查找目录。
	Dir string `json:"dir,omitempty"`
	// Pin 锁定版本：在 <FerryDir>/runtimes 下建这个名字的链接指向 <ID>（JavaPinLink），不动 java-N；
	// 服务器上已有 <ID> 时不用上传（File 为空）
	Pin string `json:"pin,omitempty"`
	// KeepDefault 独立安装时保留已有 java-N，或登记自定义位置。File 为空时使用服务器上已有的版本。
	KeepDefault bool   `json:"keepDefault,omitempty"`
	File        string `json:"file"` // 上传目录里的文件名
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
}

// Runtime 服务器上已安装的一个 JDK。
type Runtime struct {
	ID      string `json:"id"`
	Java    int    `json:"java"`
	Version string `json:"version,omitempty"`
}

// InstalledJDK 是服务器上 Ferry 管理的一个 JDK 安装。
type InstalledJDK struct {
	Runtime
	Arch   string `json:"arch"`
	Path   string `json:"path"` // 版本目录下的 bin/java
	Shared bool   `json:"shared"`
	Custom bool   `json:"custom,omitempty"`
}

// InstalledRuntime 是服务器运行环境页中的一份安装。
type InstalledRuntime struct {
	Kind        string `json:"kind"`
	Component   string `json:"component,omitempty"`
	ID          string `json:"id"`
	Version     string `json:"version"`
	Arch        string `json:"arch"`
	Home        string `json:"home"`
	Path        string `json:"path"`
	Java        int    `json:"java,omitempty"`
	Shared      bool   `json:"shared,omitempty"`
	Custom      bool   `json:"custom,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	Unavailable bool   `json:"unavailable,omitempty"`
}

// Java 服务器上的一个 java。
type Java struct {
	Path    string `json:"path"`
	Version string `json:"version,omitempty"` // java -version 里的版本，如 1.8.0_412、17.0.9
	Major   int    `json:"major"`             // 8、17、21；0 = 不知道
	Error   string `json:"error,omitempty"`
}

// RootInfo 应用单独设置的部署根目录。
type RootInfo struct {
	Path   string   `json:"path"`
	Apps   []string `json:"apps"`
	FreeMB int64    `json:"freeMB"` // 所在分区剩余空间，-1 = 未知
}

// Prepared prepare 的结果：本次的上传目录与服务器已缓存的依赖。
type Prepared struct {
	Stage  string   `json:"stage"`
	Libs   []string `json:"libs"`   // 已缓存依赖的 sha256
	Seeded int      `json:"seeded"` // 本次从各应用当前版本抽取的新依赖数
	// Sites 各静态站点当前版本的文件（请求了 Sites 时）；没有当前版本、文件太多时没有这个应用
	Sites map[string][]SiteFile `json:"sites,omitempty"`
	// DockerHaveImages 目标服务器 dockerd 中已经存在的镜像 ID（零字节快路径）
	DockerHaveImages []string `json:"dockerHaveImages,omitempty"`
	// DockerLayers 目标服务器层缓存中已有的 diffID（64 位小写 sha256）
	DockerLayers []string `json:"dockerLayers,omitempty"`
}

// SiteFile 静态站点里的一个文件（路径相对站点目录，用 /）。
type SiteFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// ProbeState 描述实装版本是否需要探测，与本次探测结果 Healthy 分开。
const (
	ProbeRequired = "required"
	ProbeNone     = "none"
	ProbeUnknown  = "unknown"
)

// AppStatus 应用状态。
type AppStatus struct {
	Name       string       `json:"name"`
	Type       string       `json:"type"`
	Unit       string       `json:"unit,omitempty"`
	Active     string       `json:"active,omitempty"` // systemd ActiveState
	Sub        string       `json:"sub,omitempty"`
	PID        int          `json:"pid,omitempty"`
	Since      string       `json:"since,omitempty"`
	Healthy    *bool        `json:"healthy,omitempty"`
	ProbeState string       `json:"probeState,omitempty"` // 空字符串兼容旧 agent
	Current    *ReleaseMeta `json:"current,omitempty"`
	Releases   int          `json:"releases"`
	Problem    string       `json:"problem,omitempty"`
	// Listen 主端口：服务正在监听的业务地址，如 127.0.0.1:9201、*:8080（静态站点为 nginx 的监听地址）
	Listen []string `json:"listen,omitempty"`
	// Extra 附加端口：服务还在监听的其他地址（Sentinel、远程调试、JMX……）及其用途
	Extra []ExtraPort `json:"extra,omitempty"`
	// Port 配置里健康检查用的端口（服务没运行时显示）
	Port string `json:"port,omitempty"`
	// Sites 静态站点：nginx 里 root / alias 指向它的 server（Listen 为这些 server 的监听地址）
	Sites []Site `json:"sites,omitempty"`
	// Serving 静态站点没找到 nginx 站点时的原因
	Serving string `json:"serving,omitempty"`
	// Busy 现在有人在这台服务器上部署、回滚、启停（这个项目的部署目录）
	Busy *LockHolder `json:"busy,omitempty"`
	// Autostart 开机自启（服务；不知道时为空）
	Autostart *bool `json:"autostart,omitempty"`
	// BootDelaySec 开机自启时开机后等多少秒再启动（service.autostartDelay，服务器上的定时器）；0 = 马上
	BootDelaySec int `json:"bootDelaySec,omitempty"`
	// Restart 意外退出后的重启方式（on-failure / always / no）、RestartSec 等多久（如 5s）
	Restart    string `json:"restart,omitempty"`
	RestartSec string `json:"restartSec,omitempty"`
	// Restarts 这次启动（部署、启动、重启）后自动重启过几次
	Restarts int `json:"restarts,omitempty"`
	// Stopped 在 Ferry 里手动停止的（开机也不会起来）
	Stopped bool `json:"stopped,omitempty"`
	// Job 定时任务的下次运行、上次结果（定时任务才有）
	Job             *JobStatus             `json:"job,omitempty"`
	HTTPS           *HTTPSStatus           `json:"https,omitempty"`
	Container       string                 `json:"container,omitempty"`       // 容器名（docker）或 compose 项目名
	Image           string                 `json:"image,omitempty"`           // 当前镜像标识（docker）
	ComposeServices []ComposeServiceStatus `json:"composeServices,omitempty"` // compose 栈内各服务状态
}

type HTTPSStatus struct {
	Domains []string   `json:"domains"`
	Port    int        `json:"port"`
	Expires *time.Time `json:"expires,omitempty"`
	Custom  bool       `json:"custom,omitempty"`
	Temp    bool       `json:"temporary,omitempty"`
	Active  bool       `json:"active"`
	Problem string     `json:"problem,omitempty"`
}

// JobSpec 定时任务（配置里的 job）。
type JobSpec struct {
	Timer     string   `json:"timer"`     // 定时器单元名：<服务名去掉 .service>-schedule.timer
	TimerText string   `json:"timerText"` // 渲染好的定时器单元
	Schedule  []string `json:"schedule"`  // OnCalendar（给人看）
	// RunOnDeploy 部署、回滚后马上运行一次，成功才算部署成功
	RunOnDeploy bool `json:"runOnDeploy,omitempty"`
	TimeoutSec  int  `json:"timeoutSec"` // 最长运行多久
}

// JobStatus 定时任务的情况。
type JobStatus struct {
	Schedule    []string `json:"schedule"`
	TimerActive bool     `json:"timerActive"`    // 定时器开着
	Next        string   `json:"next,omitempty"` // 下次运行（systemd 的时间）
	Running     bool     `json:"running,omitempty"`
	Last        *JobRun  `json:"last,omitempty"` // 上次运行；从没运行过为空
}

// JobRun 一次运行的结果。Result：systemd 的 Result（success、exit-code、timeout、signal……）。
type JobRun struct {
	Start    string  `json:"start,omitempty"`
	End      string  `json:"end,omitempty"`
	Sec      float64 `json:"sec,omitempty"`
	Result   string  `json:"result"`
	ExitCode int     `json:"exitCode"`
	OK       bool    `json:"ok"`
}

// LockHolder 正拿着部署锁的操作：谁、在做什么。
type LockHolder struct {
	Actor  string    `json:"actor"`
	Action string    `json:"action"` // 部署 | 回滚 | 启动 | 停止 | 重启
	Apps   []string  `json:"apps,omitempty"`
	Since  time.Time `json:"since"`
	PID    int       `json:"pid"`
}

// ExtraPort 一个附加端口。
type ExtraPort struct {
	Addr string `json:"addr"`          // 如 *:8721
	Use  string `json:"use,omitempty"` // 用途（识别不出时为空）
	// Risky 这类端口不宜对外开放（没有认证，或能控制进程）
	Risky bool `json:"risky,omitempty"`
	// Firewall 不宜对外、监听了所有地址时，防火墙对它的状态：open | blocked | partial（只对部分来源放行）；
	// 空 = 没查、没有防火墙或看不出来
	Firewall string `json:"firewall,omitempty"`
}

// Site nginx 里提供某个静态站点的一个 server 块。
type Site struct {
	Listen   []string `json:"listen"`             // *:80、127.0.0.1:8080
	SSL      bool     `json:"ssl,omitempty"`      // listen 带 ssl
	Names    []string `json:"names,omitempty"`    // server_name
	Location string   `json:"location,omitempty"` // root / alias 在 location 里时的路径
	File     string   `json:"file,omitempty"`     // 所在配置文件
}

// ReleaseInfo 一个历史版本。
type ReleaseInfo struct {
	ReleaseMeta
	Current bool `json:"current"`
	Failed  bool `json:"failed"`
	LogRuns int  `json:"logRuns,omitempty"` // 归档了几次运行的日志
}

// LogRun 某个版本一次运行的日志：当前运行（在 shared 里），或切换版本时归档的。
type LogRun struct {
	Release string    `json:"release"`
	ID      string    `json:"id,omitempty"` // 归档名（归档时间 20060102-150405）；当前运行为空
	Start   time.Time `json:"start,omitzero"`
	End     time.Time `json:"end,omitzero"`
	Current bool      `json:"current,omitempty"`
	Files   []LogFile `json:"files"`
	Size    int64     `json:"size"` // 日志总大小（以前压缩的归档为压缩后的大小）
	// Dir 归档的日志在服务器上的目录（里面的路径与 shared 下一样）；以前压缩的归档为空
	Dir string `json:"dir,omitempty"`
}

// LogFile 运行日志里的一个文件（路径相对 shared）。
type LogFile struct {
	Path  string    `json:"path"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime,omitzero"` // 最后修改时间（0.12.10 以前的归档没有）
}

// LogText logread 的结果：文件末尾若干行。
type LogText struct {
	Lines     []string `json:"lines"`
	Truncated bool     `json:"truncated"`           // 前面还有更早的行
	File      string   `json:"file,omitempty"`      // 实际读的文件（写了通配符时是匹配到的那个）
	First     int      `json:"first,omitempty"`     // 看某一行附近时：第一行的行号（从 1 数）
	Highlight int      `json:"highlight,omitempty"` // 按字节偏移定位时：匹配行在 Lines 中的 1-based 序号
}

// LogTail logtail 的结果：选中的那次运行和最后几行，一次来回就能显示；持续输出时从哪里接着看。
type LogTail struct {
	Run  LogRun  `json:"run"`
	Text LogText `json:"text"`
	// Follow 持续输出时 ferry 接着运行的命令（从读到的地方之后接着看，不重复也不漏）；空 = 不用接着看
	Follow string `json:"follow,omitempty"`
	// FollowOffset 已有普通应用日志在初次读取后的字节偏移（1-based，供引擎安全追踪循环从断点继续读取）
	FollowOffset int64 `json:"followOffset,omitempty"`
	// Path 日志文件在服务器上的完整路径
	Path string `json:"path,omitempty"`
	// Stream 这里没有读（diagLogs 不在应用目录下、要持续看的文件有通配符或还不存在）：由 ferry 直接 tail Path
	Stream bool `json:"stream,omitempty"`
}

// LogSearch loggrep 的结果。
type LogSearch struct {
	Matches   []LogMatch `json:"matches"`
	Files     int        `json:"files"`     // 搜了几个文件
	Truncated bool       `json:"truncated"` // 结果太多，只返回了前面的
	// TailBytes 有文件太大、只搜了每个文件最近这么多字节；0 = 搜的是完整文件
	TailBytes int64 `json:"tailBytes,omitempty"`
}

// LogMatch 一处搜索结果。
type LogMatch struct {
	File   string   `json:"file"`             // 相对 shared；服务输出为空
	Line   int      `json:"line"`             // 行号（从 1 数）；服务输出或超大文件跳过前段时为 0
	Offset int64    `json:"offset,omitempty"` // 匹配行在普通日志文件中的起始字节偏移（用于 O(1) 定位上下文）
	Text   string   `json:"text"`
	Before []string `json:"before,omitempty"`
	After  []string `json:"after,omitempty"`
}

// AppReleases 某个应用的全部版本（新 → 旧）。
type AppReleases struct {
	Previous *string       `json:"previous,omitempty"` // 按切换历史解析的前驱，空串表示没有，旧版 agent 不返回此字段
	App      string        `json:"app"`
	Releases []ReleaseInfo `json:"releases"`
	Legacy   bool          `json:"legacy"` // 有接管前的旧单元文件，可回到接管前
	// LegacyLabel 接管前的是什么（给人看）：空 = 服务；接管已有站点的是「接管前的网站文件」
	LegacyLabel string `json:"legacyLabel,omitempty"`
	// Unit 运行中的版本保存的单元文件（请求里 Detail 时才有）：部署前比较配置改了什么
	Unit string `json:"unit,omitempty"`
}

// DeployOutcome 部署结果。
type DeployOutcome struct {
	Apps    []AppOutcome  `json:"apps"`
	SELinux *SELinuxBlock `json:"selinux,omitempty"`
}

// AppOutcome 单个应用的部署结果。
type AppOutcome struct {
	App        string  `json:"app"`
	Release    string  `json:"release,omitempty"`
	Previous   *string `json:"previous,omitempty"`   // 部署锁内确认的前序版本。空字符串表示首发，nil 表示未确认。
	BeforeOnce string  `json:"beforeOnce,omitempty"` // 必须成功的前置钩子状态
	Result     string  `json:"result"`               // OK | FAILED | ROLLED_BACK | ROLLBACK_FAILED | SKIPPED | REVERTED（多台部署时别的服务器失败，已回滚到部署前的版本）
	Msg        string  `json:"msg,omitempty"`
	// ReadySec 从启动到就绪用了几秒；PrevReadySec 上一次成功部署时用了几秒（0 = 没有记录）
	ReadySec     int `json:"readySec,omitempty"`
	PrevReadySec int `json:"prevReadySec,omitempty"`
	// ErrorLines 启动时服务输出里有几行错误（error、exception）；PrevErrorLines 上一次成功部署时的（-1 = 没有记录）
	ErrorLines     int `json:"errorLines"`
	PrevErrorLines int `json:"prevErrorLines"`
}

// HistoryEntry 服务器上的一条部署历史（.ferry/history.jsonl）。
type HistoryEntry struct {
	BeforeOnce string    `json:"beforeOnce,omitempty"`
	Time       time.Time `json:"time"`
	Action     string    `json:"action"` // deploy | rollback | start | stop | restart
	App        string    `json:"app"`
	Release    string    `json:"release,omitempty"`
	Result     string    `json:"result"`
	Commit     string    `json:"commit,omitempty"`
	SHA256     string    `json:"sha256,omitempty"`
	Actor      string    `json:"actor,omitempty"`
	Msg        string    `json:"msg,omitempty"`
	// ReadySec 部署成功时，新版本从启动到就绪用了几秒（下次部署时比较）
	ReadySec int `json:"readySec,omitempty"`
	// ErrorLines 部署成功时，启动期间服务输出里的错误行数（nil = 没有记录）
	ErrorLines *int `json:"errorLines,omitempty"`
}

// HistoryQuery 按条件分页读部署历史，新的在前。
type HistoryQuery struct {
	Apps     []string  `json:"apps,omitempty" jsonschema:"只看这些应用；不填为全部"`
	Since    time.Time `json:"since,omitempty,omitzero" jsonschema:"从这个时间起，RFC 3339 格式，含该时间"`
	Until    time.Time `json:"until,omitempty,omitzero" jsonschema:"到这个时间止，RFC 3339 格式，含该时间"`
	Action   []string  `json:"action,omitempty" jsonschema:"操作类型，如 deploy、rollback、start、stop、restart、run"`
	Result   []string  `json:"result,omitempty" jsonschema:"结果，如 OK、FAILED、ROLLED_BACK、ROLLBACK_FAILED"`
	Actor    string    `json:"actor,omitempty" jsonschema:"操作人包含的文字，英文字母不分大小写"`
	Text     string    `json:"text,omitempty" jsonschema:"在应用名、版本、提交、操作人和说明中查找关键词"`
	Offset   int       `json:"offset,omitempty" jsonschema:"跳过多少条符合条件的记录，从 0 开始"`
	Limit    int       `json:"limit,omitempty" jsonschema:"这一页最多几条"`
	Facets   bool      `json:"facets,omitempty" jsonschema:"返回近期记录中的操作人和应用名"`
	Preview  bool      `json:"preview,omitempty" jsonschema:"只检查是否还有下一页，暂不统计总数"`
	Snapshot *int64    `json:"snapshot,omitempty" jsonschema:"继续翻页时传回上一次返回的 snapshot"`
}

// NeedsPage 判断只指定应用和条数的旧查询能否继续使用数组响应。
func (q HistoryQuery) NeedsPage() bool {
	return !q.Since.IsZero() || !q.Until.IsZero() || len(q.Action) != 0 || len(q.Result) != 0 ||
		q.Actor != "" || q.Text != "" || q.Offset != 0 || q.Facets || q.Preview || q.Snapshot != nil
}

// HistoryMaxLimit 一页最多几条。
const HistoryMaxLimit = 500

// HistoryPage 一页部署历史。Total 是符合条件的总条数。
type HistoryPage struct {
	Items      []HistoryEntry `json:"items"`
	More       bool           `json:"more,omitempty"`
	Incomplete []string       `json:"incomplete,omitempty"`
	Total      int            `json:"total"`
	Snapshot   int64          `json:"snapshot"`
	Actors     []string       `json:"actors,omitempty"`
	Apps       []string       `json:"apps,omitempty"`
}

// SoftwareReport software 的结果：服务器上已有的软件（只读查看，不改动服务器）。
type SoftwareReport struct {
	Items []Software `json:"items"`
	// Docker 服务器上的 Docker：空 = 没装；ok = 已读取容器列表；其他为读取不了的原因
	Docker string   `json:"docker,omitempty"`
	Notes  []string `json:"notes,omitempty"` // 结果可能不全的原因等

	// 以下给安装软件用
	Arch     string          `json:"arch,omitempty"`     // amd64 / arm64
	OS       *OSInfo         `json:"os,omitempty"`       // /etc/os-release
	Runtimes map[int]Runtime `json:"runtimes,omitempty"` // 服务器上 Ferry 提供的 JDK
	JDKs     []InstalledJDK  `json:"jdks,omitempty"`     // Ferry 管理的已安装版本
	FerryDir string          `json:"ferryDir,omitempty"` // ferry 组件的目录（公共的 JDK 在它下面的 runtimes）
	Disks    []Disk          `json:"disks,omitempty"`    // 常用目录所在分区的剩余空间
	Ports    []int           `json:"ports,omitempty"`    // 已被占用的 TCP 端口（在监听的，和 Ferry 装的软件停着时也要用的）
	UDPPorts []int           `json:"udpPorts,omitempty"` // 已被占用的 UDP 端口
	// PkgMgr 服务器上的包管理器：dnf | yum | apt-get；没有为空
	PkgMgr string `json:"pkgMgr,omitempty"`
	// MemTotalMB、MemAvailMB 内存总量与可用量（推荐 Java 软件的内存）
	MemTotalMB int64 `json:"memTotalMB,omitempty"`
	MemAvailMB int64 `json:"memAvailMB,omitempty"`
	// PortUsers 端口被谁占着（键为 tcp/端口、udp/端口）：只有知道是谁的才有
	PortUsers map[string]string `json:"portUsers,omitempty"`
	// Kept 卸载时保留了数据的 Ferry 软件（可以恢复）；LastInstall 最近一次安装软件的结果
	Kept        []KeptSoftware `json:"kept,omitempty"`
	LastInstall *SwLastInstall `json:"lastInstall,omitempty"`
	// SELinux 服务器当前的 SELinux 状态（安装弹窗与软件页用于提前预警和快捷处理）
	SELinux *SELinuxStatus `json:"selinux,omitempty"`
	// Took 服务器上各步用了多少毫秒（刷新慢时看慢在哪）
	Took map[string]int64 `json:"took,omitempty"`
}

// OSInfo 服务器的系统（/etc/os-release）。
type OSInfo struct {
	ID      string   `json:"id"`             // rocky、ubuntu……
	Like    []string `json:"like,omitempty"` // ID_LIKE
	Version string   `json:"version,omitempty"`
	Pretty  string   `json:"pretty,omitempty"`
}

// Disk 一个目录所在分区的剩余空间。
type Disk struct {
	Path   string `json:"path"`
	FreeMB int64  `json:"freeMB"`
}

// SoftwarePlan 按模板渲染好的安装计划（swinstall）：agent 照着做，不需要认识具体软件。
type SoftwarePlan struct {
	TaskID   string `json:"taskId,omitempty"`
	Template string `json:"template"` // 模板 ID
	Title    string `json:"title"`    // 软件的显示名（Nacos、MySQL……）
	Name     string `json:"name"`     // 实例名：单元为 ferry-<名称>.service
	Version  string `json:"version,omitempty"`
	Dir      string `json:"dir"`  // 安装目录（程序、配置、数据、日志都在里面）
	User     string `json:"user"` // 运行用户（没有就创建）
	// Reach 运行用户还要能进的目录（装在别处的 JDK）
	Reach []string `json:"reach,omitempty"`
	// FixParents 运行用户进不了安装目录（或 Reach）的上级目录时，给它加上进入的权限（用户已同意）
	FixParents       bool `json:"fixParents,omitempty"`
	AllowPublicPerms bool `json:"allowPublicPerms,omitempty"`
	// AllowChanges 允许在安装软件或其 SELinux 工具（semanage）时顺带改动已装的系统包
	AllowChanges bool `json:"allowChanges,omitempty"`
	// SELinux 开着 SELinux 时给安装目录、端口加的标签（从软件源装的程序受 SELinux 限制）
	SELinux *PlanSELinux `json:"selinux,omitempty"`
	// Logrotate 给 Logs 里的日志文件加上按天轮转（软件自己不轮转日志时）
	Logrotate bool `json:"logrotate,omitempty"`
	// Variant 用的是模板的第几种装法（记进安装记录，升级时用）
	Variant int `json:"variant,omitempty"`
	// Keep 升级时从旧版本带到新版本的文件、目录（安装目录下的相对路径，如 nacos/data）
	Keep []string `json:"keep,omitempty"`

	Package *PlanPackage `json:"package,omitempty"` // 上传目录里的安装包
	System  *PlanSystem  `json:"system,omitempty"`  // 用服务器的软件源装的包
	// Proxy 下载经这台电脑：装包、执行步骤时设成 http_proxy / https_proxy（服务器上只监听 127.0.0.1 的端口，
	// 经 SSH 转到这台电脑）；空 = 用服务器自己的网络。NoProxy 是服务器自己连得上的地址，不经代理
	Proxy   string   `json:"proxy,omitempty"`
	NoProxy []string `json:"noProxy,omitempty"`

	Files []PlanFile  `json:"files,omitempty"`
	Props []PlanProps `json:"props,omitempty"`
	Steps []PlanStep  `json:"steps,omitempty"`

	Exec        string            `json:"exec"`
	Workdir     string            `json:"workdir,omitempty"`
	Env         map[string]string `json:"env,omitempty"`    // 写进只有 root 能读的文件
	EnvRaw      bool              `json:"envRaw,omitempty"` // Env 均为未转义原始值，由 agent 统一按 systemd EnvironmentFile 规范编码
	ServiceType string            `json:"serviceType,omitempty"`
	AllowRoot   bool              `json:"allowRoot,omitempty"`
	KeepOnFail  bool              `json:"keepOnFail,omitempty"`
	Custom      bool              `json:"custom,omitempty"`
	// ReadyMode 就绪模式：tcp（默认）| http | process（仅检测进程稳定存活，不检测端口）
	ReadyMode string `json:"readyMode,omitempty"`
	// ReadyPort 启动后等这个端口能连上（process 模式下为 0）
	ReadyPort    int    `json:"readyPort"`
	ReadyURL     string `json:"readyUrl,omitempty"`
	ReadyTimeout int    `json:"readyTimeout,omitempty"`
	ReadyStable  int    `json:"readyStable,omitempty"`
	// Account 登录用的账号（模板的 account 参数）：记进安装记录给用户看
	Account  string               `json:"account,omitempty"`
	Ports    []int                `json:"ports"`              // 要占用的 TCP 端口（安装前检查有没有被占用）
	UDPPorts []int                `json:"udpPorts,omitempty"` // 要占用的 UDP 端口
	PortMap  map[string]int       `json:"portMap,omitempty"`  // 端口参数（记下来给用户看）
	Logs     []string             `json:"logs,omitempty"`     // 软件自己的日志文件
	Notes    []string             `json:"notes,omitempty"`    // 安装完告诉用户的话
	Configs  []SoftwareConfigFile `json:"configs,omitempty"`
	Hosting  *NginxHosting        `json:"hosting,omitempty"`
}

// SoftwareTask 安装任务的服务器记录。只保存阶段、结果码和实例名。
type SoftwareTask struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Phase         string    `json:"phase"`
	Status        string    `json:"status"`
	Code          int       `json:"code"`
	StartedAt     time.Time `json:"startedAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
	Current       bool      `json:"current,omitempty"`
	PasswordUnset bool      `json:"passwordUnset,omitempty"`
}

// PlanPackage 上传的安装包怎么放。
type PlanPackage struct {
	File   string `json:"file"` // 上传目录里的文件名
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Format string `json:"format"`          // tar.gz | tar.xz | zip | jar | binary
	Strip  int    `json:"strip,omitempty"` // 解压时去掉几层目录
	Into   string `json:"into,omitempty"`  // 安装目录下的相对路径（jar / binary 为文件名）
	Check  string `json:"check,omitempty"` // 解开后必须有的文件（相对 Into）
	// Cached 上次安装失败时留在服务器上的同一个安装包（swcheck 报告有），不用再上传
	Cached bool `json:"cached,omitempty"`
}

// SwCheckSpec swcheck 要检查的：安装目录、运行用户、装在别处的 JDK、服务器上有没有留着的安装包。不填的不查。
type SwCheckSpec struct {
	Dir          string       `json:"dir,omitempty"`
	User         string       `json:"user,omitempty"`
	AllowRoot    bool         `json:"allowRoot,omitempty"`
	Java         int          `json:"java,omitempty"`    // 要的 JDK 大版本
	JavaDir      string       `json:"javaDir,omitempty"` // 放 JDK 的目录（JDK 装在它下面以版本命名的文件夹里；空 = Ferry 的公共目录）
	PackageSHA   string       `json:"packageSha,omitempty"`
	System       *PlanSystem  `json:"system,omitempty"`
	NeedXZ       bool         `json:"needXz,omitempty"`
	ExecuteInDir bool         `json:"executeInDir,omitempty"`
	SELinux      *PlanSELinux `json:"selinux,omitempty"`
}

// SwCheck swcheck 的结果。
type SwCheck struct {
	// Blocked 运行用户进不了的上级目录（从上往下）
	Blocked []BlockedDir `json:"blocked,omitempty"`
	// DirBusy 安装目录已存在且不是空的
	DirBusy bool `json:"dirBusy,omitempty"`
	// JavaHome JavaDir 里已有的 Ferry 装的这个大版本的 JDK（直接用）；没有为空
	JavaHome string `json:"javaHome,omitempty"`
	// Cached 服务器上留着这个安装包（上次安装失败时）
	Cached bool `json:"cached,omitempty"`
	// 安装目录所在分区（目录还不存在时看最近的上级目录）：可用空间（MB，-1 = 不知道）、可用 inode（-1 = 不限制）、是否只读
	FreeMB   int64 `json:"freeMB"`
	Inodes   int64 `json:"inodes"`
	ReadOnly bool  `json:"readOnly,omitempty"`
	// StageFreeMB 上传安装包的目录（Ferry 组件目录下）所在分区的可用空间
	StageFreeMB      int64    `json:"stageFreeMB"`
	MissingPackages  []string `json:"missingPackages,omitempty"`
	RequiredPackages []string `json:"requiredPackages,omitempty"` // 缺少的模板依赖，不含尽力安装的辅助工具
}

// SwResolveSpec 通过安装计划选中的下载线路模拟系统包事务。
type SwResolveSpec struct {
	Packages []string `json:"packages"`
	Proxy    string   `json:"proxy,omitempty"`
	NoProxy  []string `json:"noProxy,omitempty"`
}

type SwResolution struct {
	Packages []string `json:"packages,omitempty"`
	Changes  []string `json:"changes,omitempty"`
}

// BlockedDir 运行用户进不去的目录。
type BlockedDir struct {
	Path  string `json:"path"`
	Owner string `json:"owner,omitempty"`
	Mode  string `json:"mode,omitempty"` // drwx------
}

// PlanSystem 用服务器的软件源安装。
type PlanSystem struct {
	Bundle   string   `json:"bundle,omitempty"`   // 安装包是要交给包管理器的 ZIP（rpm 或 deb）
	Single   string   `json:"single,omitempty"`   // 单个离线系统包文件（rpm 或 deb）
	UseRepos bool     `json:"useRepos,omitempty"` // 安装本地系统包时允许结合软件源补齐缺失基础依赖
	DNF      []string `json:"dnf,omitempty"`
	APT      []string `json:"apt,omitempty"`
	Disable  []string `json:"disable,omitempty"` // 装包时系统自带、被自动启动的服务：停掉并禁用（原来就在运行的不动）
	Require  string   `json:"require,omitempty"`
	// AllowChanges 用户同意了装包时顺带升级、删除已装的包（没同意时演练出有这些变化就停下来问）
	AllowChanges bool `json:"allowChanges,omitempty"`
}

// PlanSELinux 安装目录、端口的 SELinux 类型（如 redis_var_lib_t、redis_port_t）。
type PlanSELinux struct {
	Files string `json:"files,omitempty"`
	Port  string `json:"port,omitempty"`
	Exec  string `json:"exec,omitempty"` // 仅给安装目录内的启动程序设置标签
}

// SwSELinux 安装时加上的 SELinux 标签（卸载时去掉）：Files 为加了标签的目录；Types 为用的类型（恢复时重新加上）。
type SwSELinux struct {
	Files    string       `json:"files,omitempty"`
	ExecPath string       `json:"execPath,omitempty"`
	EnvPath  string       `json:"envPath,omitempty"`
	Ports    []int        `json:"ports,omitempty"`
	Types    *PlanSELinux `json:"types,omitempty"`
}

// KeptSoftware 卸载时保留了安装目录（数据）的软件：以后可以恢复（swrestore），或连数据一起删掉。
type KeptSoftware struct {
	SoftwareInstance
	RemovedAt time.Time `json:"removedAt"`
	// UnitText 原来的系统服务单元（恢复时照原样写回）；LogrotateText 原来的日志轮转配置
	UnitText      string `json:"unitText"`
	LogrotateText string `json:"logrotateText,omitempty"`
}

// SwLastInstall 这台服务器上最近一次安装软件的结果（连接断开、本机没拿到结果时，回来能看到）。
type SwLastInstall struct {
	Name string    `json:"name"`
	OK   bool      `json:"ok"`
	Msg  string    `json:"msg,omitempty"`
	Time time.Time `json:"time"`
}

// SwChanges 装包会顺带改动的已装包（swinstall 返回 CodeConfirm 时的数据）。
type SwChanges struct {
	Packages []string `json:"packages"` // 要装的包
	Changes  []string `json:"changes"`  // 如「openssl-libs（升级）」
}

// PlanFile 要写的文件。
type PlanFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Mode    uint32 `json:"mode,omitempty"` // 默认 0640
	At      string `json:"at,omitempty"`   // install（默认）| ready
}

// PlanProps 修改配置文件里的项。
type PlanProps struct {
	File string            `json:"file"`
	Sep  string            `json:"sep,omitempty"` // 默认 =
	Set  map[string]string `json:"set"`
}

// PlanStep 在服务器上执行的一步（root）。
type PlanStep struct {
	At      string    `json:"at,omitempty"` // prepare（默认）| init | ready
	Run     string    `json:"run,omitempty"`
	HTTP    *PlanHTTP `json:"http,omitempty"`
	Timeout int       `json:"timeout,omitempty"`
	Error   string    `json:"error,omitempty"`
	Soft    string    `json:"soft,omitempty"`
	// Sets 这一步让这个参数（如 password）生效：soft 失败时记进 SoftwareInstance.Unset
	Sets string `json:"sets,omitempty"`
}

// PlanHTTP 就绪后调用的接口。
type PlanHTTP struct {
	Post          string            `json:"post"`
	Form          map[string]string `json:"form,omitempty"`
	Retry         int               `json:"retry,omitempty"`
	ResponseField string            `json:"responseField,omitempty"`
	Login         *PlanHTTP         `json:"login,omitempty"` // 同源登录，取 ResponseField 作为本次请求的 accessToken
}

// SoftwareInstance Ferry 安装的一个软件（<ferryDir>/software/<名称>.json）。
type SoftwareInstance struct {
	InstallTaskID string         `json:"installTaskId,omitempty"`
	Name          string         `json:"name"`
	Kind          string         `json:"kind"`  // 模板 ID
	Title         string         `json:"title"` // 显示名
	Version       string         `json:"version,omitempty"`
	Dir           string         `json:"dir"`
	Unit          string         `json:"unit"`
	User          string         `json:"user"`
	Ports         map[string]int `json:"ports,omitempty"`
	// AllPorts、UDPPorts 占用的全部 TCP、UDP 端口（含附加端口）：停着时别的软件也不能用
	AllPorts      []int     `json:"allPorts,omitempty"`
	UDPPorts      []int     `json:"udpPorts,omitempty"`
	ReadyMode     string    `json:"readyMode,omitempty"`
	ReadyPort     int       `json:"readyPort"`
	ReadyURL      string    `json:"readyUrl,omitempty"`
	ServiceType   string    `json:"serviceType,omitempty"`
	Custom        bool      `json:"custom,omitempty"`
	PackageInto   string    `json:"packageInto,omitempty"`
	PackageStrip  int       `json:"packageStrip,omitempty"`
	PackageFormat string    `json:"packageFormat,omitempty"`
	Logs          []string  `json:"logs,omitempty"`
	Packages      []string  `json:"packages,omitempty"` // 从软件源装的包（卸载时不删，告诉用户）
	InstalledAt   time.Time `json:"installedAt"`
	InstalledBy   string    `json:"installedBy,omitempty"`
	Notes         []string  `json:"notes,omitempty"`
	// Account 登录用的账号（密码在本机凭据库里）
	Account string `json:"account,omitempty"`
	// Upgradable 用安装包装的（程序单独放在安装目录下的一个位置）：可以换新版本的安装包升级
	Upgradable bool `json:"upgradable,omitempty"`
	// Variant 模板的第几种装法；Logrotate 加上的日志轮转配置文件（卸载时删除）
	Variant   int    `json:"variant,omitempty"`
	Logrotate string `json:"logrotate,omitempty"`
	// Unset 没能生效的参数（设置它的步骤失败了，如 Nacos 管理员密码）：生成的值不能当作可用的交给用户
	Unset   []string             `json:"unset,omitempty"`
	Configs []SoftwareConfigFile `json:"configs,omitempty"`
	Hosting *NginxHosting        `json:"hosting,omitempty"`
	SELinux *SwSELinux           `json:"selinux,omitempty"`
}

// SwServiceView 读取已安装软件的 systemd 服务定义（用于安装后在线微调启动命令、环境变量与就绪检查）。
type SwServiceView struct {
	Instance    string            `json:"instance"`
	Unit        string            `json:"unit"`
	Dir         string            `json:"dir"`
	User        string            `json:"user"`
	Exec        string            `json:"exec"`
	Workdir     string            `json:"workdir,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	ServiceType string            `json:"serviceType,omitempty"`
	ReadyMode   string            `json:"readyMode,omitempty"`
	ReadyPort   int               `json:"readyPort,omitempty"`
	ReadyURL    string            `json:"readyUrl,omitempty"`
	Logs        []string          `json:"logs,omitempty"`
}

// SwServiceEdit 更新已安装软件的服务定义。
type SwServiceEdit struct {
	Exec         string            `json:"exec"`
	Workdir      string            `json:"workdir,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	ServiceType  string            `json:"serviceType,omitempty"`
	ReadyMode    string            `json:"readyMode,omitempty"`
	ReadyPort    int               `json:"readyPort,omitempty"`
	ReadyURL     string            `json:"readyUrl,omitempty"`
	ReadyTimeout int               `json:"readyTimeout,omitempty"`
	Logs         []string          `json:"logs,omitempty"`
}

// Software 服务器上找到的一个软件（一个运行中的实例，或装了没运行的服务 / 容器）。
type Software struct {
	Kind    string `json:"kind,omitempty"` // mysql、redis、nacos……；认不出的容器为空
	Name    string `json:"name"`           // 显示名：MySQL、Redis；认不出的容器为镜像名
	Version string `json:"version,omitempty"`
	State   string `json:"state"` // running | stopped
	// Via 运行方式：systemd（系统服务）| docker（容器）| process（直接启动的进程）
	Via       string `json:"via"`
	Unit      string `json:"unit,omitempty"`      // systemd 单元
	Container string `json:"container,omitempty"` // 容器名
	Image     string `json:"image,omitempty"`     // 容器的镜像
	Status    string `json:"status,omitempty"`    // 容器状态原文（docker ps 的 STATUS，如 Exited (0) 3 days ago）
	// Manager 装它的工具：1Panel、宝塔面板、Ferry、Docker Compose（项目名）……；认不出为空
	Manager string `json:"manager,omitempty"`
	PID     int    `json:"pid,omitempty"`
	Since   string `json:"since,omitempty"` // 启动时间（RFC3339）
	// Listen 主机上能访问的监听地址：进程监听的，或容器映射到主机的端口
	Listen []string `json:"listen,omitempty"`
	// Inner 容器里监听、没有映射到主机的端口（外部访问不到）
	Inner []string `json:"inner,omitempty"`
	Path  string   `json:"path,omitempty"` // 程序（Java 软件为 jar 或安装目录）；容器里的为容器内路径
	// Instance Ferry 安装的软件的实例名（可以启停、看日志、卸载）；其他来源的为空
	Instance string `json:"instance,omitempty"`
	Account  string `json:"account,omitempty"` // Ferry 安装的：登录用的账号
	// Upgradable Ferry 用安装包装的：可以升级
	Upgradable bool               `json:"upgradable,omitempty"`
	Hosting    *NginxHosting      `json:"hosting,omitempty"`
	Dir        string             `json:"dir,omitempty"`       // Ferry 安装的：安装目录
	Locations  []SoftwareLocation `json:"locations,omitempty"` // 容器在主机上的位置
	// Web 能在浏览器里打开的网页：控制台、管理面板、网站
	Web []WebPanel `json:"web,omitempty"`
	// Replaced 运行中的程序文件在它启动后被换掉了：replaced（升级、重装替换了，Version 是新文件的，重启后才生效）|
	// deleted（程序文件已经删了）；没换为空
	Replaced string `json:"replaced,omitempty"`
}

// HidePanelEntrances 去掉 1Panel、宝塔面板的安全入口（给 AI 看的时候：入口是防扫描的，不发给模型）。
func (r *SoftwareReport) HidePanelEntrances() *SoftwareReport {
	if r == nil {
		return r
	}
	for i := range r.Items {
		it := &r.Items[i]
		if it.Kind != "1panel" && it.Kind != "bt" || len(it.Web) == 0 {
			continue
		}
		web := append([]WebPanel(nil), it.Web...)
		for j := range web {
			if web[j].Path != "" && web[j].Path != "/" {
				web[j].Path, web[j].Note = "/", "安全入口不给 AI 看：请用户在 Ferry「软件」页的「打开面板」里打开"
			}
		}
		it.Web = web
	}
	return r
}

// WebPanel 软件的一个网页（Nacos 控制台、1Panel 面板……）。
type WebPanel struct {
	Label  string `json:"label"`  // 控制台、面板、网站 :80
	Scheme string `json:"scheme"` // http | https
	// Port 主机上的端口；0 = 只在容器里监听、没有映射到主机（只能经服务器连容器的地址）
	Port  int `json:"port,omitempty"`
	Inner int `json:"inner,omitempty"` // 容器里的端口（Port 为 0 时用）
	// Local 只在服务器本机监听（127.0.0.1）：这台电脑直接连不上，要经 SSH 转发
	Local bool   `json:"local,omitempty"`
	Path  string `json:"path,omitempty"` // 以 / 开头；1Panel、宝塔的安全入口也在这里
	Note  string `json:"note,omitempty"` // 默认账号、怎么登录
	// Host 网站的域名（nginx 的 server_name）：同一个端口上有几个网站时按它分，打开时要用它当地址（经转发时改请求里的 Host）
	Host string `json:"host,omitempty"`
}

type SoftwareLocation struct {
	Label string `json:"label"`
	Path  string `json:"path"`
}

// PortReport ports 的结果：服务器上的端口与防火墙（portset 改完也返回它）。
type PortReport struct {
	Firewall Firewall   `json:"firewall"`
	Ports    []PortInfo `json:"ports"`
	// DockerGuard 有 Docker 映射的端口时：Ferry 能不能在 Docker 的 DOCKER-USER 规则链里拦外部访问
	DockerGuard *DockerGuard `json:"dockerGuard,omitempty"`
	Notes       []string     `json:"notes,omitempty"` // 结果可能不全的原因等
}

// DockerGuard 拦 Docker 映射端口的外部访问（不经过 firewalld / ufw）。
type DockerGuard struct {
	OK     bool     `json:"ok"`
	Iface  string   `json:"iface,omitempty"`  // 主外网卡（默认路由的网卡）
	Ifaces []string `json:"ifaces,omitempty"` // 实际防护的全部外网卡列表（多网卡服务器）
	Why    string   `json:"why,omitempty"`    // 拦不了的原因
}

// Firewall 服务器的防火墙。
type Firewall struct {
	// Kind firewalld | ufw | iptables | nftables；空 = 没找到防火墙
	Kind   string `json:"kind,omitempty"`
	Active bool   `json:"active"`
	// Manage Ferry 能不能放行 / 关闭端口（firewalld / ufw / 可安全管理的 iptables）
	Manage bool   `json:"manage"`
	Zone   string `json:"zone,omitempty"` // firewalld：查看、改动的区域（默认路由那张网卡的区域）
	// Zones firewalld 活跃/可用区域概览（多网卡排查用）
	Zones []string `json:"zones,omitempty"`
	Why   string   `json:"why,omitempty"` // 不能改或需注意的原因
	// Rules 放行的规则（给人看）：ssh、8080/tcp、9000-9100/tcp、3306/tcp 只允许 10.0.0.0/8……
	Rules []string `json:"rules,omitempty"`
	// RawRules 防火墙原始规则摘要（供桌面端/排障只读查看，截断至安全上限）
	RawRules string `json:"rawRules,omitempty"`
	// PersistHint 持久化方式提示（主要用于 iptables，如 /etc/sysconfig/iptables 或仅运行时）
	PersistHint string `json:"persistHint,omitempty"`
	// Uncertain 规则中存在自定义跳转链/集合等无法完全静态判定的内容
	Uncertain bool `json:"uncertain,omitempty"`
	// Enable 装了没开、Ferry 能打开（firewalld、ufw）
	Enable bool `json:"enable,omitempty"`
	// Disable 在运行、Ferry 能关掉（firewalld、ufw）
	Disable bool `json:"disable,omitempty"`
	// Docker 服务器上的 Docker 正在运行（打开、关闭、卸载 firewalld / iptables 后要重启它，容器的端口映射才正常）
	Docker bool `json:"docker,omitempty"`
	// PkgMgr 服务器软件包管理器（dnf | yum | apt-get）；空 = 不支持自动安装 / 卸载防火墙
	PkgMgr string `json:"pkgMgr,omitempty"`
	// Installed 服务器上已安装的防火墙列表（用于显示、冲突检查与卸载）
	Installed []FirewallItem `json:"installed,omitempty"`
	// UninstallAuth 卸载防火墙所需的认证方式（由本机引擎按目标认证配置填充）
	UninstallAuth *FirewallAuth `json:"uninstallAuth,omitempty"`
}

// FirewallItem 服务器上已安装的一种防火墙。
type FirewallItem struct {
	Kind      string `json:"kind"`                // firewalld | ufw | nftables | iptables
	Active    bool   `json:"active"`              // 是否正在运行或拦截流量
	Manage    bool   `json:"manage,omitempty"`    // Ferry 能否图形化管理端口
	Uninstall bool   `json:"uninstall,omitempty"` // 能否通过 Ferry 卸载
	Why       string `json:"why,omitempty"`       // 不能卸载时的原因
}

// FirewallAuth 卸载防火墙前的身份认证要求。
type FirewallAuth struct {
	// Method 认证方式：sudo-password | ssh-password | key-passphrase | ssh-key-challenge
	Method              string `json:"method"`
	Prompt              string `json:"prompt"`
	User                string `json:"user,omitempty"`
	Host                string `json:"host,omitempty"`
	Port                int    `json:"port,omitempty"`
	Production          bool   `json:"production,omitempty"`
	CanPasswordFallback bool   `json:"canPasswordFallback,omitempty"`
}

// FirewallChallenge 免密 SSH 密钥目标卸载防火墙时服务端签发的一次性认证挑战。
type FirewallChallenge struct {
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	Kind      string    `json:"kind"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// FirewallTicket 卸载认证通过后服务端签发的一次性卸载凭证。
type FirewallTicket struct {
	Token     string    `json:"token"`
	Kind      string    `json:"kind"`
	Method    string    `json:"method"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// PortInfo 一个端口：有程序在监听的，或防火墙放行了的。
type PortInfo struct {
	Port  int    `json:"port"`
	Proto string `json:"proto"` // tcp | udp
	// Listen 监听的地址（*、127.0.0.1、[::1]……）；没有程序在监听时为空
	Listen    []string `json:"listen,omitempty"`
	PID       int      `json:"pid,omitempty"`
	Process   string   `json:"process,omitempty"`   // 程序名
	Unit      string   `json:"unit,omitempty"`      // 所在的 systemd 单元
	Ferry     bool     `json:"ferry,omitempty"`     // Unit 是 Ferry 生成的（部署的应用、装的软件）
	Docker    bool     `json:"docker,omitempty"`    // Docker 映射到主机的端口（防火墙规则管不住）
	Container string   `json:"container,omitempty"` // Docker 映射的端口：容器名
	SSH       bool     `json:"ssh,omitempty"`       // SSH 端口：不能关闭
	// Iface 监听的是具体地址时，地址所在的网卡（virbr0、eth1……）
	Iface string `json:"iface,omitempty"`
	// Internal 只在内部的虚拟网卡上监听（libvirt、Docker 的网桥……）：外部连不到
	Internal bool `json:"internal,omitempty"`
	// Docker 映射的端口
	CtrPort int  `json:"ctrPort,omitempty"` // 映射到容器里的端口
	Guard   bool `json:"guard,omitempty"`   // Ferry 在 DOCKER-USER 里拦着外部访问
	// Manager 容器是谁建的：1Panel | compose；空 = 直接 docker run 或认不出
	Manager        string `json:"manager,omitempty"`
	ComposeFile    string `json:"composeFile,omitempty"`    // compose：配置文件
	ComposeDir     string `json:"composeDir,omitempty"`     // compose：工作目录
	ComposeService string `json:"composeService,omitempty"` // compose：服务名
	// Firewall 防火墙对它：open 放行 | blocked 拦截 | partial 只放行部分来源；空 = 没有防火墙或看不出来
	Firewall string   `json:"firewall,omitempty"`
	Rule     string   `json:"rule,omitempty"`    // 起作用的规则：8080/tcp、服务 http（80/tcp 443/tcp）、范围 8000-8100/tcp……
	Sources  []string `json:"sources,omitempty"` // 只对部分来源放行时的来源 IP / CIDR 列表
	Temp     bool     `json:"temp,omitempty"`    // 放行只在这次开机有效（没写进永久配置）
}

// evLabels 事件代码给人看的名称（代码本身留在协议与 --json 输出里，程序按代码判断）。
var evLabels = map[string]string{
	EvInfo:         "信息",
	EvWarn:         "注意",
	EvLock:         "加锁",
	EvCache:        "缓存",
	EvAssemble:     "组装",
	EvVerify:       "校验",
	EvRelease:      "新版本",
	EvStop:         "停止",
	EvSwitch:       "切换",
	EvUnit:         "单元文件",
	EvStart:        "启动",
	EvWait:         "等待就绪",
	EvReady:        "已就绪",
	EvCrash:        "崩溃",
	EvFail:         "失败",
	EvDiag:         "诊断",
	EvRollback:     "回滚",
	EvAbort:        "中止",
	EvPrune:        "清理",
	EvReload:       "重新加载",
	EvLogs:         "日志",
	EvRuntime:      "运行环境",
	EvSoftware:     "软件",
	EvInstallPhase: "安装",
	EvInstallTask:  "安装任务",
	EvHeartbeat:    "进度",
	EvFirewall:     "防火墙",
	EvHook:         "部署命令",
	EvCert:         "证书",
	EvKeep:         "保留",
}

// EvLabel 事件代码的中文名称；不认识的代码原样返回。
func EvLabel(code string) string {
	if l, ok := evLabels[code]; ok {
		return l
	}
	return code
}

// JavaPinLink 锁定 JDK 版本时服务器上的链接名：java-<版本>，+ 换成 _，去掉 -LTS 之类的后缀（25.0.4.1+1 → java-25.0.4.1_1）。
func JavaPinLink(version string) string {
	v, _, _ := strings.Cut(version, "-")
	return "java-" + strings.ReplaceAll(v, "+", "_")
}

// RepoProbe 服务器上软件包管理器用的软件源（agent repoprobe）：服务器自己连不连得上。
type RepoProbe struct {
	Manager string     `json:"manager"` // dnf / yum / apt-get；空 = 没有
	Hosts   []RepoHost `json:"hosts"`
}

// RepoHost 一个软件源地址。
type RepoHost struct {
	Scheme string `json:"scheme"` // http / https / ftp
	Host   string `json:"host"`   // 主机名或 IP
	Port   int    `json:"port"`
	OK     bool   `json:"ok"`
	Err    string `json:"err,omitempty"`
}
