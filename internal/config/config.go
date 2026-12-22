// Package config 读取并校验 ferry.yaml。
//
// 结构：项目（project） → 构建（builds） → 应用（apps） → 目标服务器（targets）。
// 字符串里可以用 ${变量}，见 vars.go。
package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/captain/ferry/internal/proto"
)

// File ferry.yaml 的内容。
type File struct {
	Version int `yaml:"version"`
	// Kind 空 = 项目配置；connections = 桌面版「新建连接」保存的服务器（只有 targets，见 KindConnections）
	Kind    string             `yaml:"kind"`
	Project string             `yaml:"project"`
	Vars    map[string]string  `yaml:"vars"`
	Git     GitPolicy          `yaml:"git"`
	Builds  map[string]*Build  `yaml:"builds"`
	Targets map[string]*Target `yaml:"targets"`
	Apps    []*App             `yaml:"apps"`
	// Backups 数据备份（数据库、目录、自己写的命令），在服务器上打开后才按时执行，见 backup.go
	Backups []*Backup `yaml:"backups"`
	// Rollout 一次部署到多台时怎么切换（分批、先发几台、失败时回滚），见 rollout.go
	Rollout *Rollout `yaml:"rollout"`

	Path string `yaml:"-"` // 配置文件绝对路径
	Dir  string `yaml:"-"` // 配置文件所在目录：相对路径都相对它
	// LocalVars 值来自本机设置的变量（见 Local）
	LocalVars []string `yaml:"-"`
	// RuntimeVars 本次命令行 --var 或 FERRY_VAR_* 传入的临时变量覆盖（不修改文件，最高变量优先级）
	RuntimeVars map[string]string `yaml:"-"`
	// RuntimeBuiltins 本次运行注入的内置变量（如 release、git.commit、git.short、git.branch、git.tag）
	RuntimeBuiltins map[string]string `yaml:"-"`
	// Warnings 写了不起作用的地方（不挡部署），见 unused.go
	Warnings []Warning `yaml:"-"`
}

// GitPolicy 部署前对本地工作区的要求。
type GitPolicy struct {
	RequireClean bool `yaml:"requireClean"` // 有未提交修改或无法核实构建来源时拒绝部署
}

// Build 一条构建命令。多个应用引用同一条构建时，一次部署只执行一次（${each:变量} 展开成这些应用的值）。
type Build struct {
	Name    string            `yaml:"-"`
	Workdir string            `yaml:"workdir"` // 相对配置目录，默认配置目录
	Command string            `yaml:"command"`
	Shell   string            `yaml:"shell"` // 默认 Windows 为 cmd，其余为 sh
	Env     map[string]string `yaml:"env"`
	Lock    string            `yaml:"lock"` // 构建锁名；同名的构建（跨进程）串行执行。默认按工作目录
}

// BuildRef 应用里的 build：可以是 builds 中的名字，也可以直接写一条构建。
type BuildRef struct {
	Ref    string
	Inline *Build
}

// UnmarshalYAML 支持字符串或对象两种写法。
func (b *BuildRef) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		b.Ref = n.Value
		return nil
	}
	if err := checkKeys(n, "workdir", "command", "shell", "env", "lock"); err != nil {
		return err
	}
	b.Inline = &Build{}
	return n.Decode(b.Inline)
}

// Target 一台目标服务器。
type Target struct {
	Name          string    `yaml:"-"`
	Host          string    `yaml:"host"`
	Port          int       `yaml:"port"`
	User          string    `yaml:"user"`               // SSH 用户，默认 root
	Auth          string    `yaml:"auth"`               // key（默认，私钥 / ssh-agent）或 password（密码不写在这里，见 ferry secret）
	IdentityFile  string    `yaml:"identityFile"`       // 私钥；相对配置目录，支持 ~
	HostKey       string    `yaml:"hostKey"`            // 可选：固定主机公钥指纹 SHA256:...
	Jump          *JumpSpec `yaml:"jump,omitempty"`     // 可选：跳板机（目标名、user@host:port 或内联对象，最多 3 跳）
	Proxy         string    `yaml:"proxy,omitempty"`    // 可选：SSH 代理地址（socks5://、socks5h://、http://、https://）
	Sudo          bool      `yaml:"sudo"`               // 非 root 时用 sudo 执行 agent
	SudoAuth      string    `yaml:"sudoAuth,omitempty"` // 空或 nopasswd 沿用免密；password 提示输入或使用凭据库
	Root          string    `yaml:"root"`               // 部署根目录，默认 /opt/<project>
	RunAs         string    `yaml:"runAs"`              // 默认运行用户
	Arch          string    `yaml:"arch"`               // 可选：amd64 / arm64；与服务器实际不符时报错
	KeepReleases  int       `yaml:"keepReleases"`       // 每个应用保留的版本数，默认 5
	UploadStreams int       `yaml:"uploadStreams"`      // 上传并行连接数（0 = 用设置里的默认值）；VPN 等对单条连接限速时调大
	SecretsFrom   string    `yaml:"secretsFrom"`        // keyring（默认）或 file:<相对路径>.age
	// FerryDir 服务器上存放 ferry 组件的目录：agent 与 Ferry 提供的运行环境（JDK）。默认 /usr/local/lib/ferry；必须归 root、他人不可写
	FerryDir    string                `yaml:"ferryDir"`
	Confirm     *bool                 `yaml:"confirm"` // 部署前是否要求确认，默认 true
	Apps        []string              `yaml:"apps"`    // 可选：只允许部署这些应用
	Vars        map[string]string     `yaml:"vars"`
	AppRuntimes map[string]AppRuntime `yaml:"appRuntimes"` // 当前服务器各应用的运行环境覆盖。
	// Title 显示名（「新建连接」保存的服务器，可以是中文）
	Title string `yaml:"title"`
	// Production 生产服务器：AI 助手的每个改动都要确认（不能「同类不再询问」），界面上标出「生产」
	Production bool `yaml:"production"`
	// Deployers 只有这些人能部署、回滚、启停（各自在设置里填的名字，或 用户@电脑名）；空 = 谁都可以。
	// 是防止误操作的简单名单，不是权限控制：能登录服务器的人都能绕过
	Deployers []string `yaml:"deployers"`
	// AIChanges 是否允许 AI 助手改动这台服务器（逐条确认），默认 true；false = 只能查看
	AIChanges *bool `yaml:"aiChanges"`

	// Plain 只登录、不用 agent（「新建连接」的服务器：终端、文件），不要求 root 或 sudo
	Plain bool `yaml:"-"`
	// Local 套用了的本机设置（登录方式、私钥来自这台电脑，见 Local）；nil = 都按 ferry.yaml
	Local *LocalTarget `yaml:"-"`
	// LocalVars 本机设置里只对这台服务器改了值的变量（已合进 Vars）
	LocalVars []string `yaml:"-"`
}

// AllowAIChanges AI 助手能不能改动这台服务器。
func (t *Target) AllowAIChanges() bool { return t.AIChanges == nil || *t.AIChanges }

// NeedConfirm 部署前是否需要确认。
func (t *Target) NeedConfirm() bool { return t.Confirm == nil || *t.Confirm }

// App 一个可部署的应用。
type App struct {
	Name     string    `yaml:"name"`
	Type     string    `yaml:"type"` // java | binary | static | python | node | dotnet | docker | compose
	Order    int       `yaml:"order"`
	Build    *BuildRef `yaml:"build"`
	Artifact Artifact  `yaml:"artifact"`
	Service  Service   `yaml:"service"`
	Static   Static    `yaml:"static"`
	Docker   *Docker   `yaml:"docker"`
	Compose  *Compose  `yaml:"compose"`
	// Deps python、node：部署时在服务器上装依赖（requirements.txt / package.json），依赖文件没变就用上次装好的
	Deps         Deps              `yaml:"deps"`
	KeepReleases int               `yaml:"keepReleases"`
	Vars         map[string]string `yaml:"vars"`
	// Root 应用自己的部署根目录（应用目录为 <root>/apps/<应用>），可用 ${变量}；不设置 = 目标的 root
	Root string `yaml:"root"`
	// Hooks 部署时在服务器上执行的命令
	Hooks Hooks `yaml:"hooks"`
	// Job 定时任务：按时间表运行一次就结束（systemd 定时器启动），不常驻、不开机自启
	Job   *Job      `yaml:"job"`
	HTTPS *AppHTTPS `yaml:"https"`

	index int // 在配置中的位置，Order 相同时按它排序
}

// Artifact 构建产物。
type Artifact struct {
	Path   string `yaml:"path"` // 相对配置目录；static、python、node、dotnet 为目录
	Verify Verify `yaml:"verify"`
	// Exclude 目录里不上传的（python、node、dotnet、static）：文件名或相对路径，可以用 * ?，如 tests、*.log。
	// python 默认不传 .venv、venv、__pycache__、.git……，node 默认不传 node_modules、.git……
	Exclude []string `yaml:"exclude"`
	// Files 附带文件（配置文件等）：和程序放在同一级目录，随版本走（回滚时一起回滚）。只用于 java / binary
	Files []*ExtraFile `yaml:"files"`
	// Keep 部署时保留服务器上的（不用包里的）：配置文件等从运行中的版本带进新版本；shared 的放在 data/ 下共用。
	// 可以只写路径，或 {path, shared}。服务器上还没有时用包里的
	Keep []*KeepItem `yaml:"keep"`
}

// KeepItem 部署时保留的一个文件或目录。
type KeepItem struct {
	Path   string `yaml:"path" json:"path"`
	Shared bool   `yaml:"shared" json:"shared,omitempty"` // 放在 data/ 下共用（上传目录等）：只有一份，回滚时不动
}

// UnmarshalYAML 支持字符串或对象两种写法。
func (k *KeepItem) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		k.Path = n.Value
		return nil
	}
	if err := checkKeys(n, "path", "shared"); err != nil {
		return err
	}
	type plain KeepItem
	return n.Decode((*plain)(k))
}

// Deps 服务器上装依赖的设置。
type Deps struct {
	Off      bool   `yaml:"off"`      // 不在服务器上装（依赖已经在上传的目录里）
	Registry string `yaml:"registry"` // pip 的 index-url（如 https://mirrors.aliyun.com/pypi/simple）/ npm 的 registry（如 https://registry.npmmirror.com）
	Python   string `yaml:"python"`   // 建 venv 用的 Python（如 python3.11、/usr/local/bin/python3.12），默认 python3
}

// ExtraFile 一个附带文件或目录。可以只写本机路径（放过去同名），或 {from, to, exec}。
type ExtraFile struct {
	From string `yaml:"from" json:"from"`           // 本机路径，相对配置目录，可用 ${变量}；目录 = 整个目录
	To   string `yaml:"to" json:"to"`               // 放到版本目录里的相对路径，不写 = from 的文件名
	Exec bool   `yaml:"exec" json:"exec,omitempty"` // 可执行（脚本）
}

// UnmarshalYAML 支持字符串或对象两种写法。
func (x *ExtraFile) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		x.From = n.Value
		return nil
	}
	if err := checkKeys(n, "from", "to", "exec"); err != nil {
		return err
	}
	type plain ExtraFile
	return n.Decode((*plain)(x))
}

// Hooks 部署与回滚时在服务器上执行的命令。
type Hooks struct {
	// BeforeSwitch 新版本放好之后、停止旧版本之前（工作目录是新版本的目录），如数据库迁移；失败时不切换，线上照旧
	BeforeSwitch []*Hook `yaml:"beforeSwitch"`
	// AfterSwitch 新版本就绪之后（工作目录是 running/），如预热、刷新缓存；失败时回滚（optional 的只提示）
	AfterSwitch []*Hook `yaml:"afterSwitch"`
	// BeforeRollback 手动回滚切换之前执行（工作目录是当前运行目录）
	BeforeRollback []*RollbackHook `yaml:"beforeRollback"`
	// AfterRollback 手动回滚成功并就绪后执行（工作目录是 running/）
	AfterRollback []*RollbackHook `yaml:"afterRollback"`
}

// BeforeRollbackHooks 返回与 Hook 兼容的回滚前钩子切片。
func (h *Hooks) BeforeRollbackHooks() []*Hook { return rollbackAsHooks(h.BeforeRollback) }

// AfterRollbackHooks 返回与 Hook 兼容的回滚后钩子切片。
func (h *Hooks) AfterRollbackHooks() []*Hook { return rollbackAsHooks(h.AfterRollback) }

func rollbackAsHooks(in []*RollbackHook) []*Hook {
	if len(in) == 0 {
		return nil
	}
	out := make([]*Hook, len(in))
	for i, rh := range in {
		if rh != nil {
			out[i] = &Hook{Run: rh.Run, User: rh.User, Timeout: rh.Timeout, Optional: rh.Optional, Secrets: rh.Secrets}
		}
	}
	return out
}

// Any 有没有钩子。
func (h *Hooks) Any() bool {
	return len(h.BeforeSwitch) > 0 || len(h.AfterSwitch) > 0 || len(h.BeforeRollback) > 0 || len(h.AfterRollback) > 0
}

// HookSecrets 钩子是否允许按需读取应用密钥（.ferry-secrets.env）：false（默认）/ true（全部）/ 密钥名列表。
type HookSecrets struct {
	All   bool
	Names []string
}

// Any 是否启用了密钥注入。
func (hs HookSecrets) Any() bool { return hs.All || len(hs.Names) > 0 }

// UnmarshalYAML 支持布尔值（true/false）或密钥名列表（[DB_PASSWORD]）。
func (hs *HookSecrets) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		var b bool
		if err := n.Decode(&b); err != nil {
			return fmt.Errorf("第 %d 行：hooks.secrets 应为布尔值（true/false）或密钥名列表", n.Line)
		}
		hs.All = b
		hs.Names = nil
		return nil
	case yaml.SequenceNode:
		var names []string
		if err := n.Decode(&names); err != nil {
			return fmt.Errorf("第 %d 行：hooks.secrets 应为布尔值（true/false）或密钥名列表", n.Line)
		}
		hs.All = false
		hs.Names = names
		return nil
	default:
		return fmt.Errorf("第 %d 行：hooks.secrets 应为布尔值（true/false）或密钥名列表", n.Line)
	}
}

// Hook 一条命令（sh -c）。可以只写命令，或 {run, user, timeout, optional, once, secrets}。
type Hook struct {
	Run      string      `yaml:"run"`
	User     string      `yaml:"user"`     // 以谁的身份执行，默认应用的运行用户；可以写 root
	Timeout  Duration    `yaml:"timeout"`  // 默认 5m
	Optional bool        `yaml:"optional"` // 失败只提示，不中止部署
	Once     bool        `yaml:"once"`     // 多目标部署时仅在首个待切换目标执行，其余目标跳过
	Secrets  HookSecrets `yaml:"secrets"`  // 是否从 .ferry-secrets.env 注入应用密钥（true 全部，或密钥名列表）
}

// UnmarshalYAML 支持字符串或对象两种写法。
func (h *Hook) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		h.Run = n.Value
		return nil
	}
	if err := checkKeys(n, "run", "user", "timeout", "optional", "once", "secrets"); err != nil {
		return err
	}
	type plain Hook
	return n.Decode((*plain)(h))
}

// RollbackHook 回滚阶段执行的钩子命令（不支持 once）。
type RollbackHook struct {
	Run      string      `yaml:"run"`
	User     string      `yaml:"user"`     // 以谁的身份执行，默认应用的运行用户；可以写 root
	Timeout  Duration    `yaml:"timeout"`  // 默认 5m
	Optional bool        `yaml:"optional"` // 失败只提示，不中止回滚
	Secrets  HookSecrets `yaml:"secrets"`  // 是否从 .ferry-secrets.env 注入应用密钥（true 全部，或密钥名列表）
}

// UnmarshalYAML 支持字符串或对象两种写法；回滚钩子不支持 once。
func (h *RollbackHook) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		h.Run = n.Value
		return nil
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == "once" {
				return fmt.Errorf("第 %d 行：回滚钩子不支持 once（回滚通常按单台服务器触发，请去掉 once）", n.Content[i].Line)
			}
		}
	}
	if err := checkKeys(n, "run", "user", "timeout", "optional", "secrets"); err != nil {
		return err
	}
	type plain RollbackHook
	return n.Decode((*plain)(h))
}

// Verify 上传前对产物的检查。
type Verify struct {
	SpringBoot *SpringBootVerify `yaml:"springBoot"`
	Static     *StaticVerify     `yaml:"static"`
	MinSize    int64             `yaml:"minSize"`
}

// SpringBootVerify Spring Boot fat jar 检查。
type SpringBootVerify struct {
	RequireLibs  []string `yaml:"requireLibs"`  // BOOT-INF/lib 下必须存在的依赖（通配符，如 my-common-core-*.jar）
	NonEmptyLibs bool     `yaml:"nonEmptyLibs"` // requireLibs 匹配到的依赖里必须有 .class
}

// StaticVerify 静态目录检查。
type StaticVerify struct {
	Index string `yaml:"index"` // 必须存在的文件，默认 index.html
}

// Service systemd 服务（java / binary）。
type Service struct {
	Unit        string `yaml:"unit"` // 默认 <project>-<app>（小写），自动补 .service
	Description string `yaml:"description"`
	User        string `yaml:"user"`    // 默认目标的 runAs
	Workdir     string `yaml:"workdir"` // 默认 ${running}（运行中的版本目录）
	Java        string `yaml:"java"`    // java 可执行文件，默认 /usr/bin/java
	// Runtime 由 Ferry 提供运行环境（自动下载 JDK、上传到服务器）；设置后不要再写 java
	Runtime      *Runtime          `yaml:"runtime"`
	JvmArgs      []string          `yaml:"jvmArgs"`
	Args         []string          `yaml:"args"`
	Exec         []string          `yaml:"exec"` // 完整命令行，设置后忽略 java/jvmArgs/args
	Env          map[string]string `yaml:"env"`
	EnvFile      StringList        `yaml:"envFile"` // 可多个；以 - 开头表示文件不存在也不报错
	Secrets      []SecretRef       `yaml:"secrets"`
	ExecStartPre []string          `yaml:"execStartPre"`
	Conflicts    []string          `yaml:"conflicts"` // 启动前停掉的单元（如同一端口的旧服务）
	SharedDirs   []string          `yaml:"sharedDirs"`
	DiagLogs     []string          `yaml:"diagLogs"`
	// ArchiveLogs shared 下的日志目录，切换版本时随离开的版本归档；不写时为 sharedDirs 里的 logs（有的话），[] 表示不归档
	ArchiveLogs *[]string         `yaml:"archiveLogs"`
	Health      Health            `yaml:"health"`
	Preflight   *ServicePreflight `yaml:"preflight"`
	// Restart 意外退出后怎么重启；不写 = 出错退出时 5 秒后重启，一直重启
	Restart *Restart `yaml:"restart"`
	// Autostart 开机自启；不写 = 是。手动「停止」的应用开机不会自己起来，「启动」后恢复
	Autostart *bool `yaml:"autostart"`
	// AutostartDelay 开机后等多久再启动（服务器上用 systemd 定时器 OnBootSec）；不写 = 开机马上启动。只影响开机，部署、重启不等
	AutostartDelay *Duration `yaml:"autostartDelay"`
	// After 开机时等这些服务先启动再启动应用（如 mysqld、redis、docker），自动补 .service
	After     []string  `yaml:"after"`
	UnitExtra UnitExtra `yaml:"unitExtra"`
	// ZeroDowntime 不停机发布：新版本在另一个端口启动、就绪后再停旧的
	ZeroDowntime *ZeroDowntime `yaml:"zeroDowntime"`
}

// ServicePreflight 运行服务前，验证目标机上提供的变量与外部依赖。
type ServicePreflight struct {
	RequiredEnv  []string            `yaml:"requiredEnv"`
	Dependencies []ServiceDependency `yaml:"dependencies"`
}

type ServiceDependency struct {
	Name     string `yaml:"name"`
	Protocol string `yaml:"protocol"`
	Address  string `yaml:"address"`
}

// AutostartOn 开机自启（不写时是）。
func (s *Service) AutostartOn() bool { return s.Autostart == nil || *s.Autostart }

// Restart 意外退出后的重启。也可以只写 when：restart: always。
type Restart struct {
	// When on-failure（默认）：出错退出、被信号杀掉（含 kill -9、内存不够被系统杀掉）时重启；
	// always：任何退出都重启（含正常退出、被 kill 结束）；no：不重启。用 Ferry 或 systemctl 停止的都不会重启
	When string `yaml:"when"`
	// Delay 等多久再重启，默认 5s
	Delay *Duration `yaml:"delay"`
	// Max Within 时间内最多重启几次，超过就不再重启（应用停着，服务器告警会报）；0 / 不写 = 一直重启
	Max int `yaml:"max"`
	// Within 和 Max 一起用，默认 10m
	Within *Duration `yaml:"within"`
}

// 重启方式
const (
	RestartOnFailure = "on-failure"
	RestartAlways    = "always"
	RestartNo        = "no"
)

// UnmarshalYAML restart: always 这样的简写，或完整的写法。
func (r *Restart) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		r.When = strings.TrimSpace(n.Value)
		if n.Tag == "!!bool" && r.When == "false" { // restart: no / false 被 YAML 当成布尔值
			r.When = RestartNo
		}
		return nil
	}
	if err := checkKeys(n, "when", "delay", "max", "within"); err != nil {
		return err
	}
	type plain Restart
	return n.Decode((*plain)(r))
}

// WhenOr 重启方式（不写时 on-failure）。
func (r *Restart) WhenOr() string {
	if r == nil || r.When == "" {
		return RestartOnFailure
	}
	return r.When
}

// DelayOr 重启前等的时间（不写时 5 秒）。
func (r *Restart) DelayOr() time.Duration {
	if r == nil || r.Delay == nil {
		return 5 * time.Second
	}
	return r.Delay.Std()
}

// WithinOr 限制重启次数的时间段（不写时 10 分钟）。
func (r *Restart) WithinOr() time.Duration {
	if r == nil || r.Within == nil {
		return 10 * time.Minute
	}
	return r.Within.Std()
}

// ZeroDowntime 不停机发布。两个端口轮流用；${port} 是这次启动用的端口，程序还会拿到环境变量 SERVER_PORT、PORT。
type ZeroDowntime struct {
	Ports []int `yaml:"ports"` // 两个端口，轮流用
	// Listen 直接对外的应用：Ferry 的 nginx 监听这个端口（8080 或 0.0.0.0:8080），转发到运行中的版本
	Listen string `yaml:"listen"`
	// Drain 新版本接上之后等多久再停旧版本（还在处理的请求做完、注册中心摘掉旧版本），默认 30s
	Drain *Duration `yaml:"drain"`
	// Nginx listen 用的 nginx 版本系列，如 1.30；不写 = 服务器上 Ferry 已装的（没有就装最新稳定版）
	Nginx string `yaml:"nginx"`
}

// DrainSec 停旧版本之前等的秒数。
func (z *ZeroDowntime) DrainSec() int {
	if z.Drain == nil {
		return 30
	}
	return int(z.Drain.Std() / time.Second)
}

// Runtime Ferry 提供的运行环境。
type Runtime struct {
	Java int `yaml:"java"` // JDK 大版本，如 17、21
	// Version 锁定完整版本（如 25.0.4.1+1）：只用这个版本，单元文件指向它自己的链接，不用整台服务器共用的 java-N；
	// 空 = 用服务器上 java-N 当前指向的（同一台服务器上用 java-N 的项目共用一个 JDK）
	Version string `yaml:"version"`
}

// DefaultFerryDir 服务器上 ferry 组件的默认目录。
const DefaultFerryDir = "/usr/local/lib/ferry"

// RuntimeJava Ferry 提供的 JDK 在服务器上的 java（指向该大版本当前安装的 JDK 的固定链接）。
func (t *Target) RuntimeJava(major int) string {
	return t.FerryDir + "/runtimes/java-" + itoa(major) + "/bin/java"
}

// RuntimeJavaVersion 锁定版本的 JDK 在服务器上的 java（这个版本自己的链接，见 proto.JavaPinLink）。
func (t *Target) RuntimeJavaVersion(version string) string {
	return t.FerryDir + "/runtimes/" + proto.JavaPinLink(version) + "/bin/java"
}

// UnitExtra 追加到单元文件各段的原样行。
type UnitExtra struct {
	Unit    []string `yaml:"unit"`
	Service []string `yaml:"service"`
	Install []string `yaml:"install"`
}

// Health 就绪判断。
type Health struct {
	TCP      string   `yaml:"tcp"` // host:port 或 port（= 127.0.0.1:port）
	HTTP     string   `yaml:"http"`
	Status   []int    `yaml:"status"`
	Contains string   `yaml:"contains"`
	Timeout  Duration `yaml:"timeout"` // 默认 180s
	Stable   Duration `yaml:"stable"`  // 就绪后还要稳定运行多久；无健康检查时默认 10s
}

// Static 静态站点。两种方式：
//   - 设置 port：由 Ferry 提供的 nginx 单独运行这个站点（systemd 服务，nginx 装在部署目录里，不碰服务器上已有的 nginx）
//   - 不设置 port：只放文件，由服务器上已有的 nginx 提供（用 link、reload 配合）
type Static struct {
	NginxInstance string   `yaml:"nginxInstance"` // 软件中预先安装的独立 nginx 实例。
	Domains       []string `yaml:"domains"`       // 同一实例按域名托管多个站点；空为默认站点。
	Link          string   `yaml:"link"`          // 可选：额外维护的链接（nginx root 指向它）
	// SiteDir 服务器上已有站点（原来就有的 nginx / OpenResty，容器里的也行）的网站目录：每次部署把这一版的文件换进去，不改 nginx 配置
	SiteDir string `yaml:"siteDir"`
	Reload  string `yaml:"reload"` // 可选：切换后执行，如 nginx -t && nginx -s reload
	Health  Health `yaml:"health"`

	// Port 监听端口：8081，或 127.0.0.1:8081 只让本机访问
	Port string `yaml:"port"`
	// Nginx 用哪个系列的 nginx，如 1.30；不写 = 服务器上 Ferry 已装的（没有就装最新稳定版）
	Nginx string `yaml:"nginx"`
	// SPA 前端路由（history 模式）：找不到的路径都返回 index.html。默认 true
	SPA *bool `yaml:"spa"`
	// Proxy 反向代理：路径前缀 → 后端地址，如 /prod-api/: http://127.0.0.1:8080/
	Proxy map[string]string `yaml:"proxy"`
	// MaxBody 请求体上限（上传文件经代理时），默认 100m
	MaxBody string `yaml:"maxBody"`
	// Server 原样加到 nginx server 块里的配置行
	Server []string `yaml:"server"`
	// HTTPS 自动申请、续期证书（Let's Encrypt）
	HTTPS *HTTPS `yaml:"https"`
}

// HTTPS 由服务器上的 Ferry 申请、每天检查续期的证书。
type HTTPS struct {
	Domains []string `yaml:"domains"` // 证书里的域名
	Email   string   `yaml:"email"`   // 证书服务的联系邮箱（到期提醒），可以不填
	Port    string   `yaml:"port"`    // https 端口，默认 443
	// DNS 用 DNS 验证：aliyun | dnspod | cloudflare（密钥在 Ferry 的设置里填）；不写 = HTTP 验证（static.port 要是 80）
	DNS string `yaml:"dns"`
	// Redirect http 访问跳到 https，默认 true
	Redirect *bool `yaml:"redirect"`
	// CA 证书服务：letsencrypt（默认）| letsencrypt-staging（测试用，证书浏览器不认）| ACME 目录地址
	CA string `yaml:"ca"`
}

// AppHTTPS 为常驻后端应用配置 HTTPS 反向代理。
type AppHTTPS struct {
	HTTPS         `yaml:",inline"`
	Upstream      string `yaml:"upstream"`
	NginxInstance string `yaml:"nginxInstance"`
	MaxBody       string `yaml:"maxBody"`
	WebSocket     *bool  `yaml:"websocket"`
	Cert          string `yaml:"cert"`
	Key           string `yaml:"key"`
}

// CAURL ACME 目录地址。
func (h *HTTPS) CAURL() string {
	switch h.CA {
	case "", "letsencrypt":
		return "https://acme-v02.api.letsencrypt.org/directory"
	case "letsencrypt-staging":
		return "https://acme-staging-v02.api.letsencrypt.org/directory"
	}
	return h.CA
}

// HTTPSPort https 监听的端口（默认 443）。
func (h *HTTPS) HTTPSPort() string {
	if h.Port == "" {
		return "443"
	}
	return h.Port
}

// IsRedirect http 是否跳到 https（默认是）。
func (h *HTTPS) IsRedirect() bool { return h.Redirect == nil || *h.Redirect }

// Served 由 Ferry 提供的 nginx 运行（设置了 port）。
func (s *Static) Served() bool { return s.Port != "" }

// IsSPA 是否按前端路由处理（默认是）。
func (s *Static) IsSPA() bool { return s.SPA == nil || *s.SPA }

// NginxLink 服务器上 nginx 的链接名：nginx-1.30，或不指定系列时的 nginx。
func (s *Static) NginxLink() string {
	if s.Nginx == "" {
		return "nginx"
	}
	return "nginx-" + s.Nginx
}

// RuntimeNginx Ferry 提供的 nginx 在服务器上的路径：放在部署根目录下（与其他项目、系统里的 nginx 互不影响）。
func (t *Target) RuntimeNginx(link string) string {
	return t.Root + "/runtimes/" + link + "/nginx"
}

// Duration 支持 "90s"、"2m" 或纯数字（秒）。
type Duration time.Duration

// UnmarshalYAML 解析时长。
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v := strings.TrimSpace(n.Value)
	if v == "" {
		*d = 0
		return nil
	}
	if sec, err := strconv.Atoi(v); err == nil {
		*d = Duration(time.Duration(sec) * time.Second)
		return nil
	}
	p, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("第 %d 行：无效的时长 %q", n.Line, v)
	}
	*d = Duration(p)
	return nil
}

// Std 转为 time.Duration。
func (d Duration) Std() time.Duration { return time.Duration(d) }

// StringList 支持单个字符串或字符串列表。
type StringList []string

// UnmarshalYAML 解析字符串或列表。
func (l *StringList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		if n.Value == "" {
			*l = nil
		} else {
			*l = StringList{n.Value}
		}
		return nil
	}
	var v []string
	if err := n.Decode(&v); err != nil {
		return err
	}
	*l = v
	return nil
}

// checkKeys 自定义解码时检查未知字段（yaml.v3 的 KnownFields 不会传进自定义 UnmarshalYAML）。
func checkKeys(n *yaml.Node, allowed ...string) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("第 %d 行：应为对象", n.Line)
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i].Value
		if k == "<<" {
			continue
		}
		ok := false
		for _, a := range allowed {
			if a == k {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("第 %d 行：未知字段 %q（可用：%s）。%s", n.Content[i].Line, k, strings.Join(allowed, ", "), UnknownHint)
		}
	}
	return nil
}

func itoa(n int) string { return strconv.Itoa(n) }

// Job 定时任务。程序照常构建、部署、回滚，只是不常驻：到点由 systemd 定时器启动，运行完就结束。
type Job struct {
	// Schedule 什么时候运行（可以写几个）：daily（每天 0 点）| hourly | weekly | minutely | systemd 的 OnCalendar，如 "*-*-* 02:30:00"、"Mon..Fri 09:00"
	Schedule StringList `yaml:"schedule"`
	// Timeout 一次最长运行多久，超过就停掉（算失败），默认 6h
	Timeout *Duration `yaml:"timeout"`
	// CatchUp 关机、停着的时候错过的那次，开机后补跑一次，默认 true
	CatchUp *bool `yaml:"catchUp"`
	// RunOnDeploy 部署、回滚后马上运行一次，成功才算部署成功（数据迁移这类）；默认 false
	RunOnDeploy bool `yaml:"runOnDeploy"`
}

// TimeoutOr 一次最长运行多久。
func (j *Job) TimeoutOr() time.Duration {
	if j.Timeout == nil || j.Timeout.Std() <= 0 {
		return 6 * time.Hour
	}
	return j.Timeout.Std()
}

// CatchUpOn 错过的要不要补跑。
func (j *Job) CatchUpOn() bool { return j.CatchUp == nil || *j.CatchUp }
