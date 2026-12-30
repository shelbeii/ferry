// Package mcpserver ferry mcp：MCP 服务（stdin / stdout），让 Claude Code、Cursor 等编程软件查看 Ferry 的项目、
// 服务器上应用的状态、日志、版本和已装的软件。
//
// 查看的工具直接执行。部署、启停、回滚（changes.go）要在设置里打开「允许编程软件请求改动」，
// 每次都交给打开着的 Ferry 桌面版由用户确认；生产服务器和 aiChanges: false 的服务器始终不行。不能执行任意命令。
// 返回的内容先去掉密码、密钥等敏感信息，再交给编程软件。每次调用记在数据目录的 mcp/calls.jsonl。
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/ai"
	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/approve"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/dbx"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/safe"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// resultLimit 一次返回最多多少字节（太长的保留开头和结尾）。
const resultLimit = 64 << 10

// Options 运行 MCP 服务的参数。
type Options struct {
	Version string
	// Dir 当前目录：编程软件通常在项目目录里启动 ferry mcp，这里的 ferry.yaml 是默认项目
	Dir    string
	Getenv func(string) string
}

// Run 在 stdin / stdout 上提供 MCP 服务，直到对方断开。
func Run(ctx context.Context, o Options) error {
	m, close := New(o)
	defer close()
	dbx.Default.Keep() // 数据库连接在调用之间留着，空闲 10 分钟后关
	defer dbx.Default.Close("")
	return m.Run(ctx, &mcp.StdioTransport{})
}

// maxConcurrentRemote 单个 ferry mcp 进程同时访问远程服务器的上限，防止并发风暴打满 OpenSSH MaxSessions（通常为 10）。
const maxConcurrentRemote = 8

// defaultReadTimeout 远程只读工具未显式指定超时时的兜底上限（防网络半开/远端命令卡死长期占用并发槽位）。
var defaultReadTimeout = 2 * time.Minute

func withReadTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok || defaultReadTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultReadTimeout)
}

type opTrackKey struct{}

func trackOp(ctx context.Context, id string) {
	if id == "" || ctx == nil {
		return
	}
	if p, ok := ctx.Value(opTrackKey{}).(*string); ok && p != nil {
		*p = id
	}
}

type server struct {
	approvalPath string // 构造时固定，异步会话通知不再读取全局路径提供器
	o            Options
	pool         *engine.Pool
	remoteSem    chan struct{} // 远端 SSH/文件/数据库并发限流信号量
	session      string        // 这个 ferry mcp 进程的随机标识（桌面版「这次连接不再接受」按它算）

	mu                sync.Mutex
	closed            bool                       // New 返回的 closeFn 已执行，阻止淘汰定时器在关闭后继续续期
	ops               map[string]*op             // 交给桌面版或本地直接执行的改动
	confirms          map[string]pendingConfirm  // SEP-2322 MRTR 待确认表单（按 requestState）
	plans             map[string]pendingPlan     // 两段式 confirm_change 待确认计划（按 approvalId）
	appCards          map[string]*pendingAppCard // MCP Apps 交互确认卡片（按 approvalId）
	roots             []string                   // 客户端经 MCP Roots 提供的当前工作区目录列表
	helloSent         bool                       // 是否已向桌面端上报过连接能力诊断信息
	watchStop         chan struct{}              // 停止 settings.json 变更监听
	lastToolSig       string                     // 上次广播工具清单时的设置签名
	notifyListChanged func()                     // 触发 MCP notifications/tools/list_changed

	tools      []ToolInfo      // 注册的工具（桌面版「MCP 工具列表」用），按注册的顺序
	toolChange map[string]bool // 工具名 → 是否为改动类工具（tools/list 动态裁剪用）
}

// New 建好 MCP 服务（测试时接到内存里的传输上）；用完调用 closeFn 断开服务器连接并停止设置监听。
func New(o Options) (*mcp.Server, func()) {
	s, m := newServer(o)
	s.startSettingsWatch()
	var once sync.Once
	return m, func() {
		once.Do(func() {
			if s.watchStop != nil {
				close(s.watchStop)
			}
			s.mu.Lock()
			s.closed = true
			for _, card := range s.appCards {
				if card.timer != nil {
					card.timer.Stop()
				}
			}
			s.mu.Unlock()
			approve.Bye(s.approvalPath, s.session)
			s.pool.Close()
		})
	}
}

func newServer(o Options) (*server, *mcp.Server) {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	st, _ := loadSettingsCached()
	reconcilePersistedCardStates()
	s := &server{
		approvalPath: approverFile(),
		o:            o,
		pool:         engine.NewPool(time.Duration(max(st.Connect.IdleMinutes, 1)) * time.Minute),
		remoteSem:    make(chan struct{}, maxConcurrentRemote),
		session:      newID() + newID(),
		ops:          map[string]*op{},
		confirms:     map[string]pendingConfirm{},
		plans:        map[string]pendingPlan{},
		appCards:     map[string]*pendingAppCard{},
		watchStop:    make(chan struct{}),
		toolChange:   map[string]bool{},
	}
	m := mcp.NewServer(&mcp.Implementation{Name: "ferry", Title: "Ferry", Version: o.Version},
		&mcp.ServerOptions{
			Instructions:            buildInstructions(st),
			InitializedHandler:      s.onInitialized,
			RootsListChangedHandler: s.onRootsChanged,
			CompletionHandler:       s.handleCompletion,
		})
	m.AddReceivingMiddleware(s.uiMetaMiddleware)
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(true)}

	listProjTool := &mcp.Tool{Name: "list_projects", Title: "Ferry 项目",
		Description: "Ferry 里的项目：每个项目的 ferry.yaml 路径、部署目标（服务器地址、登录用户、是否生产环境）和应用（名称、类型、systemd 单元/容器）。" +
			"其他工具的 project、target、app 参数从这里取。",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}
	listProjHandler := logged(s, "list_projects", func(ctx context.Context, _ struct{}) (any, error) { return s.projects(), nil })
	addTool(s, m, listProjTool, listProjHandler)
	s.notifyListChanged = func() {
		cp := *listProjTool
		mcp.AddTool(m, &cp, listProjHandler)
	}

	addTool(s, m, &mcp.Tool{Name: "app_status", Title: "应用状态",
		Description: "项目里的应用在某台服务器上的状态：是否运行、进程号、监听端口、健康检查、当前版本与部署时间、发现的问题；" +
			"Docker 容器应用还包含 container、image 与容器健康状态；Docker Compose 应用还包含 composeServices（各子服务运行状态、健康状态、退出码、镜像与端口）；" +
			"后端 HTTPS 看 https：域名、证书有效期、入口是否运行及错误；" +
			"定时任务（job）不常驻，看 job：定时器开没开、下次什么时候运行、上次运行的结果（退出码、用了多久）；" +
			"busy 是正在部署、回滚或启停它的人（团队里别人在操作时，等对方做完再动）。",
		Annotations: readOnly},
		logged(s, "app_status", func(ctx context.Context, in statusIn) (any, error) {
			return s.withEngine(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				return e.Status(t, in.Apps)
			})
		}))

	addTool(s, m, &mcp.Tool{Name: "app_logs", Title: "应用日志",
		Description: "看项目里某个应用的日志。source=journal（默认）是服务输出：控制台打印和启动、停止等事件，限在这次运行期间（从当前版本部署或切换过来时算起，期间服务重启过也算在内，重启处有 systemd 的 Stopping、Started 行），取最后 lines 行；" +
			"Docker Compose 应用可传 service（如 api、worker）只查看或搜索该子服务的当前容器日志；" +
			"source=file 是程序自己写的日志文件（默认配置里的 diagLogs，可以用 path 指定 logs/ 下的文件，支持通配符）。" +
			"release/run 看以往某次运行的日志（先用 app_log_runs 列出）。" +
			"给了 keyword 时在日志里搜索包含它的行（带前后两行）。",
		Annotations: readOnly},
		logged(s, "app_logs", func(ctx context.Context, in logsIn) (any, error) {
			return s.withEngine(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				return appLogs(ctx, e, t, in)
			})
		}))

	addTool(s, m, &mcp.Tool{Name: "app_secrets", Title: "应用密钥状态",
		Description: "查询目标上各应用声明的密钥名和本机是否有可用值。无需连接服务器。",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		logged(s, "app_secrets", func(ctx context.Context, in appsIn) (any, error) {
			return s.withEngine(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				return e.AppSecretAvailability(t, in.Apps)
			})
		}))

	addTool(s, m, &mcp.Tool{Name: "app_releases", Title: "应用版本",
		Description: "项目里的应用在某台服务器上保留的版本：哪个在运行、各版本的部署时间、提交、是否失败过。",
		Annotations: readOnly},
		logged(s, "app_releases", func(ctx context.Context, in appsIn) (any, error) {
			return s.withEngine(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				return e.Releases(t, in.Apps)
			})
		}))

	addTool(s, m, &mcp.Tool{Name: "deploy_history", Title: "部署记录",
		Description: "某台服务器上的部署、回滚、启停记录（时间、应用、版本、结果、谁做的；部署成功的还有启动用了几秒、启动期间的错误行数），最近的在前。" +
			"带筛选条件或 page=true 时返回 items、total 和 snapshot；翻页时保持筛选条件，传回 snapshot 并递增 offset。仅传 apps、limit 时默认返回记录数组。",
		Annotations: readOnly},
		logged(s, "deploy_history", func(ctx context.Context, in historyIn) (any, error) {
			if in.Limit <= 0 || in.Limit > 200 {
				in.Limit = 30
			}
			return s.withEngine(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				return e.QueryHistory(t, in.Apps, in.HistoryQuery, in.Page)
			})
		}))

	addTool(s, m, &mcp.Tool{Name: "audit_log", Title: "审计记录",
		Description: "某台服务器上的审计记录：谁、什么时候做了什么改动（部署、回滚、启停，打开终端，保存 / 删除 / 上传文件，数据库里执行的改动语句，" +
			"软件的安装卸载启停、改配置，防火墙、端口，告警、数据备份的开关和恢复），成功还是失败，最近的在前。记录在服务器上，团队里每个人（包括经编程软件、AI 助手做的）都在。" +
			"「昨天谁改了 nginx 配置」「谁删了这个文件」这类问题用它。终端只记开关不记敲的命令，文件不记内容，数据库不记查询结果。",
		Annotations: readOnly},
		logged(s, "audit_log", func(ctx context.Context, in auditIn) (any, error) {
			return s.withEngineAny(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				return e.AuditLog(t, in.query())
			})
		}))

	addTool(s, m, &mcp.Tool{Name: "server_software", Title: "服务器上的软件",
		Description: "某台服务器上已有的软件（MySQL、Redis、Nacos、Nginx、Docker 容器等，包括 1Panel、宝塔装的）：版本、运行状态、监听端口、运行方式；" +
			"以及系统版本、磁盘剩余空间、已占用的端口。Ferry 装的有 instance（实例名），upgradable 为 true 的能用 software_upgrade 升级；" +
			"kept 是卸载时保留了数据的（能用 software_restore 恢复）；lastInstall 是最近一次安装的结果（连接断开没拿到结果时看它）。",
		Annotations: readOnly},
		logged(s, "server_software", func(ctx context.Context, in targetIn) (any, error) {
			return s.withEngineAny(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				r, err := e.Software(t)
				return r.HidePanelEntrances(), err
			})
		}))
	addTool(s, m, &mcp.Tool{Name: "server_ports", Title: "服务器的端口和防火墙",
		Description: "某台服务器上的端口：哪个程序（应用、软件、容器）在监听、监听哪些地址，防火墙（firewalld / ufw）放行了没有、是哪条规则；" +
			"以及防火墙的种类、Ferry 能不能改它。外部连不上某个端口时先看这里。",
		Annotations: readOnly},
		logged(s, "server_ports", func(ctx context.Context, in targetIn) (any, error) {
			return s.withEngineAny(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				return e.Ports(t)
			})
		}))
	addTool(s, m, &mcp.Tool{Name: "ssh_sessions", Title: "服务器上连着的 SSH",
		Description: "某台服务器上已登录的 SSH 连接：登录用户、来源 IP、连上的时间、终端多久没输入、在干什么（终端里的命令、传文件、执行命令），" +
			"以及正在登录、还没通过验证的连接数。「新建连接」的服务器也能用。只读；断开连接要用户在 Ferry 桌面版里操作。",
		Annotations: readOnly},
		logged(s, "ssh_sessions", func(ctx context.Context, in targetIn) (any, error) {
			return s.withEngineAny(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				return e.SSHSessions(t)
			})
		}))
	s.addChangeTools(m)
	s.addMoreTools(m)
	s.addConfigTools(m)
	s.addExtraTools(m)
	s.addFileTools(m)
	s.addAITools(m)
	s.addDataTools(m)
	s.addDBTools(m)
	s.addDBChangeTools(m)
	s.addConfirmTools(m)
	s.addMCPApp(m)
	s.addResources(m)
	s.addPrompts(m)
	return s, m
}

func ptr[T any](v T) *T { return &v }

// ---------------------------------------------------------------- 参数

type targetIn struct {
	Project string `json:"project,omitempty" jsonschema:"项目名或 ferry.yaml 路径（省略 = 当前项目）"`
	Target  string `json:"target,omitempty" jsonschema:"目标服务器名（单目标可省略）"`
}

type statusIn struct {
	targetIn
	Apps []string `json:"apps,omitempty" jsonschema:"只看这些应用；不填 = 这台服务器上的全部应用"`
}

type appsIn = statusIn

type historyIn struct {
	targetIn
	proto.HistoryQuery
	Page bool `json:"page,omitempty" jsonschema:"返回分页信息；只有 apps 和 limit 时也可用"`
}

type auditIn struct {
	targetIn
	Kind       string `json:"kind,omitempty" jsonschema:"只看这种操作：deploy、rollback、control、terminal-open、file-save、file-remove、file-upload、file-rename、db-exec、redis-exec、software-install、software-config、port、firewall-on、monitor-on、backup-restore……；以 - 结尾按前缀（file- = 文件的各种操作，software- = 软件的）"`
	Actor      string `json:"actor,omitempty" jsonschema:"操作人里含这几个字（名字或 用户@电脑）"`
	SinceHours int    `json:"sinceHours,omitempty" jsonschema:"只看最近多少小时的；不填 = 不限"`
	Limit      int    `json:"limit,omitempty" jsonschema:"最多多少条，默认 50，最多 500"`
}

func (in auditIn) query() proto.AuditQuery {
	q := proto.AuditQuery{Kind: in.Kind, Actor: in.Actor, Limit: in.Limit}
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 50
	}
	if in.SinceHours > 0 {
		q.Since = time.Now().Add(-time.Duration(in.SinceHours) * time.Hour)
	}
	return q
}

type logsIn struct {
	targetIn
	App     string `json:"app" jsonschema:"应用名"`
	Source  string `json:"source,omitempty" jsonschema:"journal（服务输出，默认）或 file（程序写的日志文件）"`
	Service string `json:"service,omitempty" jsonschema:"Docker Compose 应用（type: compose）的子服务名，如 api、worker；填了就只看或搜索这个子服务的当前容器日志（仅用于 source=journal）"`
	Path    string `json:"path,omitempty" jsonschema:"日志文件（source 为 file 时），相对运行中版本的目录，如 logs/app/error.log；可以用通配符"`
	Lines   int    `json:"lines,omitempty" jsonschema:"最后多少行，默认 200，最多 2000"`
	Keyword string `json:"keyword,omitempty" jsonschema:"要搜索的关键字；给了就返回包含它的行（带前后两行），最多 100 处。默认不区分大小写（搜 ERROR 也会匹配 error、errors=[]）"`
	Case    bool   `json:"caseSensitive,omitempty" jsonschema:"搜索区分大小写（如只找大写的 ERROR 级别日志）"`
	All     bool   `json:"all,omitempty" jsonschema:"搜索完整的日志文件。默认每个大文件只搜最近 128MB（GB 级日志全读一遍要几十秒）；结果里 tailBytes 不为 0 表示只搜了最近这一段"`
	// 以往的运行：先用 app_log_runs 列出版本与归档名
	Release string `json:"release,omitempty" jsonschema:"以往的运行：版本 ID（不填 = 当前运行）"`
	Run     string `json:"run,omitempty" jsonschema:"以往的运行：归档名（不填 = 该版本最近一次运行）"`
}

func appLogs(ctx context.Context, e *engine.Engine, target string, in logsIn) (any, error) {
	if in.App == "" {
		return nil, errors.New("要指定 app（应用名）")
	}
	file := in.Source == "file"
	if !file && in.Source != "" && in.Source != "journal" {
		return nil, fmt.Errorf("source 只能是 journal 或 file：%s", in.Source)
	}
	if in.Service != "" && file {
		return nil, errors.New("指定 service 查看 Compose 子服务日志时，source 必须是 journal")
	}
	if in.Keyword != "" {
		return e.SearchLogs(target, in.App, engine.SearchOptions{Journal: !file, Path: in.Path, Service: in.Service, Release: in.Release, Run: in.Run,
			DiagLog: file && in.Path == "", Keyword: in.Keyword, Case: in.Case, All: in.All, Context: 2, Limit: 100})
	}
	lines := in.Lines
	if lines <= 0 {
		lines = 200
	}
	lines = min(lines, 2000)
	var buf bytes.Buffer
	stop := make(chan struct{})
	defer context.AfterFunc(ctx, func() { close(stop) })()
	if err := e.Logs(target, in.App, engine.LogOptions{Lines: lines, File: file, Path: in.Path, Service: in.Service, Release: in.Release, Run: in.Run}, &buf, stop); err != nil {
		return nil, err
	}
	if buf.Len() == 0 {
		return "（没有日志）", nil
	}
	return buf.String(), nil
}

// ---------------------------------------------------------------- 项目

type projectInfo struct {
	Name    string       `json:"name"`
	Config  string       `json:"config"`
	Project string       `json:"project,omitempty"`
	Here    bool         `json:"currentDir,omitempty"` // 当前目录的项目（不填 project 时用它）
	Targets []targetInfo `json:"targets,omitempty"`
	Apps    []appInfo    `json:"apps,omitempty"`
	Error   string       `json:"error,omitempty"`
	Note    string       `json:"note,omitempty"`
	// Machine 这台电脑上缺的东西（配置是从别的电脑拿来的：私钥、源码目录不在），在 Ferry 的「本机设置」里补
	Machine []config.MachineProblem `json:"machine,omitempty"`
	file    *config.File
}

type targetInfo struct {
	Name       string   `json:"name"`
	Title      string   `json:"title,omitempty"`
	Host       string   `json:"host"`
	User       string   `json:"user"`
	Root       string   `json:"root"`
	Production bool     `json:"production,omitempty"`
	Apps       []string `json:"apps"`
}

type appInfo struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Unit string `json:"unit,omitempty"`
	// Container / Image / ComposeProject 容器应用（docker / compose）的标识信息
	Container      string `json:"container,omitempty"`
	Image          string `json:"image,omitempty"`
	ComposeProject string `json:"composeProject,omitempty"`
	// Schedule 定时任务（配置里写了 job）按这些时间运行（systemd 的 OnCalendar）；不常驻，用 run_job 现在运行一次
	Schedule []string `json:"schedule,omitempty"`
}

// projects Ferry 桌面版里的项目，加上当前目录 / 工作区的（不在列表里时）。
// 始终完整返回每个项目的配置与实时 MachineProblems 检测结果，保证不缺字段、不读旧数据。
func (s *server) projects() []projectInfo {
	st, _ := loadSettingsCached()
	here := s.currentDirConfig()
	var out []projectInfo
	seen := map[string]bool{}
	add := func(name, path string) {
		p := describeWith(name, path, true)
		if seen[strings.ToLower(p.Config)] {
			return
		}
		seen[strings.ToLower(p.Config)] = true
		p.Here = here != "" && samePath(p.Config, here)
		out = append(out, p)
	}
	for _, p := range st.Desktop.Projects {
		add(p.Name, p.Path)
	}
	if here != "" {
		add("", here)
	}
	if conn := appdir.Path("connections.yaml"); fileExists(conn) {
		add(connectionsName, conn)
	}
	return out
}

// connectionsName「新建连接」的服务器在项目列表里的名称。
const connectionsName = "新建连接"

func describe(name, path string) projectInfo {
	return describeWith(name, path, true)
}

func describeWith(name, path string, withMachine bool) projectInfo {
	p := projectInfo{Name: name, Config: path}
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		if found, err := config.Find(path); err == nil {
			p.Config = found
		}
	}
	if abs, err := filepath.Abs(p.Config); err == nil {
		p.Config = abs
	}
	f, err := loadConfigCached(p.Config)
	if err != nil {
		p.Error = err.Error()
		if p.Name == "" {
			p.Name = filepath.Base(filepath.Dir(p.Config))
		}
		return p
	}
	p.file = f
	p.Project = f.Project
	if p.Name == "" {
		p.Name = f.Project
	}
	if withMachine && f.Kind != config.KindConnections {
		p.Machine = f.MachineProblems()
	}
	if f.Kind == config.KindConnections {
		p.Note = "Ferry「新建连接」保存的服务器（非项目）：支持服务器诊断、文件、端口、软件与日志查询（不支持项目级部署/应用工具）"
	}
	for _, n := range f.TargetNames() {
		t := f.Targets[n]
		ti := targetInfo{Name: t.Name, Title: t.Title, Host: t.Host, User: t.User, Root: t.Root, Production: t.Production, Apps: []string{}}
		for _, a := range f.Ordered() {
			if t.Allows(a.Name) {
				ti.Apps = append(ti.Apps, a.Name)
			}
		}
		p.Targets = append(p.Targets, ti)
	}
	for _, a := range f.Ordered() {
		ai := appInfo{Name: a.Name, Type: a.Type}
		if a.Type != "static" {
			ai.Unit = a.Service.Unit
		}
		if a.Type == proto.TypeDocker && a.Docker != nil {
			ai.Container = a.ContainerName()
			ai.Image = a.Docker.Image
		}
		if a.Type == proto.TypeCompose && a.Compose != nil {
			ai.ComposeProject = a.ComposeProjectName()
		}
		if a.Job != nil {
			ai.Schedule = a.Job.Schedule
		}
		p.Apps = append(p.Apps, ai)
	}
	return p
}

func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if filepath.Separator == '\\' {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// resolve 按 project 参数找项目：项目名、ferry.yaml 或项目目录的路径；不填时用当前目录的，或唯一的那个。
func (s *server) resolve(project string) (*config.File, error) {
	p, err := s.find(project)
	if err != nil {
		return nil, err
	}
	if p.Error != "" {
		return nil, fmt.Errorf("项目 %s：%s", p.Name, p.Error)
	}
	return p.file, nil
}

// find 同 resolve，配置有错的项目也返回（看、改配置时用）。
// 优先按名称/路径精准定位单个项目（避免解析其余无关项目）；按名称未命中时自动回退全量扫描匹配 ferry.yaml 里的 project 字段，绝不漏找任何项目。
func (s *server) find(project string) (projectInfo, error) {
	st, _ := loadSettingsCached()
	here := s.currentDirConfig()
	project = strings.TrimSpace(project)

	if project == "" {
		if here != "" {
			regName := ""
			for _, dp := range st.Desktop.Projects {
				if samePath(dp.Path, here) || samePath(filepath.Dir(dp.Path), filepath.Dir(here)) {
					regName = dp.Name
					break
				}
			}
			p := describeWith(regName, here, false)
			p.Here = true
			return p, nil
		}
		if len(st.Desktop.Projects) == 1 {
			dp := st.Desktop.Projects[0]
			return describeWith(dp.Name, dp.Path, false), nil
		}
	} else {
		// 精准路径或登记名命中：只解析目标项目本身
		for _, dp := range st.Desktop.Projects {
			if strings.EqualFold(dp.Name, project) || samePath(dp.Path, project) || samePath(filepath.Dir(dp.Path), project) {
				p := describeWith(dp.Name, dp.Path, false)
				p.Here = here != "" && samePath(p.Config, here)
				return p, nil
			}
		}
		if strings.EqualFold(connectionsName, project) {
			if conn := appdir.Path("connections.yaml"); fileExists(conn) {
				return describeWith(connectionsName, conn, false), nil
			}
		}
		if here != "" && (samePath(here, project) || samePath(filepath.Dir(here), project)) {
			p := describeWith("", here, false)
			p.Here = true
			return p, nil
		}
	}

	// 回退完整扫描（支持按 ferry.yaml 内部 project 字段匹配，以及报错时完整列出全部可用项目）
	list := s.projects()
	names := func() string {
		var n []string
		for _, p := range list {
			n = append(n, p.Name+"（"+p.Config+"）")
		}
		if len(n) == 0 {
			return "Ferry 里还没有项目"
		}
		return "可用的项目：" + strings.Join(n, "、")
	}
	if project == "" {
		for _, p := range list {
			if p.Here {
				return p, nil
			}
		}
		var real []projectInfo // 只有一个项目时用它（「新建连接」的服务器不算项目）
		for _, p := range list {
			if p.Name != connectionsName {
				real = append(real, p)
			}
		}
		if len(real) == 1 {
			return real[0], nil
		}
		return projectInfo{}, errors.New("要用 project 参数指定项目。" + names())
	}
	for _, p := range list {
		if strings.EqualFold(p.Name, project) || strings.EqualFold(p.Project, project) {
			return p, nil
		}
	}
	for _, p := range list {
		if samePath(p.Config, project) || samePath(filepath.Dir(p.Config), project) {
			return p, nil
		}
	}
	return projectInfo{}, fmt.Errorf("没有这个项目：%s。%s", project, names())
}

// withEngine 找到项目和目标，用一个不输出任何东西的 Engine 执行 fn。连接在调用之间复用。
func (s *server) withEngine(ctx context.Context, project, target string, fn func(e *engine.Engine, target string) (any, error)) (any, error) {
	return s.engineFor(ctx, project, target, false, fn)
}

// withEngineAny 同 withEngine，「新建连接」的服务器也行（只读命令用）。
func (s *server) withEngineAny(ctx context.Context, project, target string, fn func(e *engine.Engine, target string) (any, error)) (any, error) {
	return s.engineFor(ctx, project, target, true, fn)
}

func (s *server) engineFor(ctx context.Context, project, target string, conn bool, fn func(e *engine.Engine, target string) (any, error)) (any, error) {
	f, err := s.resolve(project)
	if err != nil {
		return nil, err
	}
	if f.Kind == config.KindConnections && !conn {
		return nil, errors.New("「新建连接」保存的服务器不是项目，不支持项目级应用部署/监控/备份工具（请使用服务器级工具：run_command、server_info、server_ports、server_software、software_logs、software_config_get、files_*、audit_log、ssh_sessions 等）")
	}
	names := f.TargetNames()
	if target == "" {
		if len(names) != 1 {
			return nil, fmt.Errorf("要用 target 参数指定部署目标：%s", strings.Join(names, "、"))
		}
		target = names[0]
	}
	if _, err := f.Target(target); err != nil {
		return nil, err // 错误里已列出可用的目标
	}
	st, _ := loadSettingsCached()
	ctx, cancel := withReadTimeout(ctx)
	defer cancel()
	if s.remoteSem != nil {
		select {
		case s.remoteSem <- struct{}{}:
			defer func() { <-s.remoteSem }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	e := &engine.Engine{File: f, Rep: quiet{}, Settings: st, AcceptNewHostKey: st.Connect.AcceptNewHostKey,
		Pool: s.pool, Ctx: ctx, Getenv: s.o.Getenv, DisableAgentInstall: true}
	return fn(e, target)
}

// ---------------------------------------------------------------- 调用

// logged 包装工具：结果转成文本、去掉敏感信息、限制长度，并记下这次调用。
func logged[In any](s *server, name string, fn func(context.Context, In) (any, error)) mcp.ToolHandlerFor[In, any] {
	return loggedReq(s, name, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (any, error) { return fn(ctx, in) })
}

// clientName 编程软件自己报的名称和版本（去掉控制字符并限制长度，防止污染审计日志）。
func clientName(req *mcp.CallToolRequest) string {
	if req != nil && req.Session != nil {
		if p := req.Session.InitializeParams(); p != nil && p.ClientInfo != nil {
			raw := strings.TrimSpace(p.ClientInfo.Name + " " + p.ClientInfo.Version)
			var b strings.Builder
			for _, r := range raw {
				if r < 0x20 || r == 0x7f {
					b.WriteByte(' ')
				} else {
					b.WriteRune(r)
				}
			}
			clean := strings.Join(strings.Fields(b.String()), " ")
			if rs := []rune(clean); len(rs) > 80 {
				return string(rs[:80])
			}
			return clean
		}
	}
	return ""
}

var (
	// reSensitiveJSONKey 与 internal/ai/redact.go 的 reKV 保持同一敏感键语义，并补充 passphrase 与常见 *_key 变体。
	reSensitiveJSONKey = regexp.MustCompile(`(?i)(?:password|passwd|pwd|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|secret[_-]?key|signing[_-]?key|encryption[_-]?key|master[_-]?key|client[_-]?key|credential|requirepass|masterauth|authorization)`)
	rePureSecretToken  = regexp.MustCompile(`^\{\{\s*secret:[a-z][a-z0-9_]{0,39}\s*\}\}$`)
	reEnvVarRef        = regexp.MustCompile(`^\$(?:\{[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*)$`)
	jsonNotSecret      = map[string]bool{
		"yes": true, "no": true, "true": true, "false": true, "on": true, "off": true,
		"none": true, "null": true, "nil": true, "required": true, "optional": true,
		"": true, "******": true, "<hidden>": true, "xxx": true,
	}
)

func isSensitiveJSONKey(key string) bool {
	return key != "" && reSensitiveJSONKey.MatchString(key)
}

func redactSensitiveString(val string) string {
	trimmed := strings.TrimSpace(val)
	if jsonNotSecret[strings.ToLower(trimmed)] || rePureSecretToken.MatchString(trimmed) || reEnvVarRef.MatchString(trimmed) {
		return val
	}
	return "******"
}

const maxEmbeddedJSONDepth = 4

func tableColumnName(col any) string {
	switch c := col.(type) {
	case string:
		return c
	case map[string]any:
		name, _ := c["name"].(string)
		return name
	}
	return ""
}

// redactEmbeddedJSON 对嵌在字符串值里的合法 JSON 对象/数组（如 MongoDB Extended JSON 单元格、
// SQL JSON 列或 calls.jsonl 中的 JSON 参数）递归执行键名感知脱敏；非 JSON 或无改动时原样返回。
func redactEmbeddedJSON(val string, depth int) (string, bool) {
	if depth >= maxEmbeddedJSONDepth {
		return "", false
	}
	trimmed := strings.TrimSpace(val)
	if len(trimmed) < 2 {
		return "", false
	}
	first, last := trimmed[0], trimmed[len(trimmed)-1]
	if !((first == '{' && last == '}') || (first == '[' && last == ']')) {
		return "", false
	}
	if !json.Valid([]byte(trimmed)) {
		return "", false
	}
	var nested any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&nested); err != nil {
		return "", false
	}
	redacted, changed := redactJSONTreeDepth(nested, 0, depth+1)
	if !changed {
		return val, true
	}
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(redacted); err != nil {
		return "", false
	}
	return strings.TrimSuffix(out.String(), "\n"), true
}

func redactJSONString(val string, sensitive bool, maxFieldBytes, depth int) string {
	var out string
	if sensitive {
		out = redactSensitiveString(val)
	} else if redacted, ok := redactEmbeddedJSON(val, depth); ok {
		out = redacted
	} else {
		out = ai.Redact(val)
	}
	if maxFieldBytes > 0 {
		out = ai.Clip(out, maxFieldBytes)
	}
	return out
}

// redactJSONTree 保留 JSON 键名上下文进行脱敏：
//   - 对敏感键名（password/secret/token/api_key/requirepass 等）下的明文字符串强制脱敏；
//   - 对 {path/key/name: "...PASSWORD", value: "..."} 形式的配置修改/键值条目同步脱敏 value；
//   - 对 db_query 返回的 {columns: [...], rows: [[...]]} 表格结果按敏感列名脱敏对应单元格
//     （兼容 string 列名与真实 dbx.AIResult 的 {"name":"...","type":"..."} 对象列）；
//   - 对嵌在字符串中的合法 JSON 对象/数组（如 MongoDB Extended JSON 单元格）递归执行键名脱敏；
//   - 保留 {{secret:...}} 代号、纯环境变量引用（$VAR / ${VAR}）以及布尔/占位符白名单。
func redactJSONTree(x any, maxFieldBytes int) any {
	out, _ := redactJSONTreeDepth(x, maxFieldBytes, 0)
	return out
}

func redactJSONTreeDepth(x any, maxFieldBytes, depth int) (any, bool) {
	changed := false
	var walk func(any) any
	walk = func(node any) any {
		switch t := node.(type) {
		case string:
			out := redactJSONString(t, false, maxFieldBytes, depth)
			if out != t {
				changed = true
			}
			return out
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
			return t
		case map[string]any:
			sensitiveValueField := false
			for _, idKey := range []string{"path", "key", "name"} {
				if idVal, ok := t[idKey].(string); ok && isSensitiveJSONKey(idVal) {
					sensitiveValueField = true
					break
				}
			}
			// 检测表格结果 {columns: [...], rows: [[...]]} 的敏感列索引
			var sensitiveCols map[int]bool
			if cols, ok := t["columns"].([]any); ok {
				if _, hasRows := t["rows"].([]any); hasRows {
					for i, col := range cols {
						if isSensitiveJSONKey(tableColumnName(col)) {
							if sensitiveCols == nil {
								sensitiveCols = map[int]bool{}
							}
							sensitiveCols[i] = true
						}
					}
				}
			}
			for k, v := range t {
				if k == "rows" && len(sensitiveCols) > 0 {
					if rows, ok := v.([]any); ok {
						for ri, row := range rows {
							cells, ok := row.([]any)
							if !ok {
								rows[ri] = walk(row)
								continue
							}
							for ci, cell := range cells {
								if s, ok := cell.(string); ok && sensitiveCols[ci] {
									out := redactJSONString(s, true, maxFieldBytes, depth)
									if out != s {
										changed = true
									}
									cells[ci] = out
								} else {
									cells[ci] = walk(cell)
								}
							}
						}
						t[k] = rows
						continue
					}
				}
				if s, ok := v.(string); ok {
					sensitive := isSensitiveJSONKey(k) || (k == "value" && sensitiveValueField)
					out := redactJSONString(s, sensitive, maxFieldBytes, depth)
					if out != s {
						changed = true
					}
					t[k] = out
					continue
				}
				t[k] = walk(v)
			}
			return t
		}
		return node
	}
	return walk(x), changed
}

// redactLogArgs 写入 calls.jsonl 前对入参做敏感信息脱敏与体积截断，避免密码/Token 明文落盘或大文件撑爆日志。
func redactLogArgs(in any) json.RawMessage {
	const (
		maxFieldBytes = 2048
		maxTotalBytes = 8192
	)
	b, err := json.Marshal(in)
	if err != nil || len(b) == 0 || string(b) == "null" || string(b) == "{}" {
		return b
	}
	var tree any
	if json.Unmarshal(b, &tree) != nil {
		s, _ := json.Marshal(ai.Clip(ai.Redact(string(b)), maxFieldBytes))
		return s
	}
	redacted, err := json.Marshal(redactJSONTree(tree, maxFieldBytes))
	if err != nil {
		return nil
	}
	if len(redacted) <= maxTotalBytes {
		return redacted
	}
	clipped, _ := json.Marshal(map[string]any{
		"_truncated": true,
		"_bytes":     len(redacted),
		"preview":    ai.Clip(string(redacted), maxTotalBytes-256),
	})
	return clipped
}

// loggedReq 同 logged，工具要用到请求本身（编程软件的名称、进度通知）。
func loggedReq[In any](s *server, name string, fn func(context.Context, *mcp.CallToolRequest, In) (any, error)) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		start := time.Now()
		var trackedOp string
		callCtx := context.WithValue(ctx, opTrackKey{}, &trackedOp)
		// 工具内部出错（panic）只让这一次调用失败，不让整个 ferry mcp 退出（编程软件里 Ferry 的工具会全部断开）
		v, err := func() (v any, err error) {
			defer safe.Recover("工具 "+name, &err)
			if st, _ := loadSettingsCached(); toolDisabledReason(st, name) != "" {
				return nil, errors.New(toolDisabledReason(st, name))
			}
			if req != nil && req.Params != nil && req.Params.RequestState != "" {
				return s.resumeMRTR(callCtx, req)
			}
			return fn(callCtx, req, in)
		}()
		client := clientName(req)
		args := redactLogArgs(in)
		writeLog(callEntry{Time: start, Client: client, Tool: name, Op: trackedOp, Args: args, OK: err == nil, Error: errText(err),
			Ms: time.Since(start).Milliseconds()})
		if err != nil {
			if ctx.Err() != nil {
				err = errors.New("已取消")
			}
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: ai.Redact(err.Error())}}}, nil, nil
		}
		if res, ok := v.(*mcp.CallToolResult); ok { // 要编程软件先问用户（确认改动），回答后再调一次
			return res, nil, nil
		}
		text, ok := v.(string)
		if ok {
			text = ai.Redact(text)
		} else {
			text = redactJSON(v)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: ai.Clip(text, resultLimit)}}}, nil, nil
	}
}

// redactJSON 转成 JSON，保留键名上下文去掉敏感信息（整段文本一起处理会吃掉引号，JSON 就坏了）。
func redactJSON(v any) string {
	b, _ := json.Marshal(v)
	var tree any
	if json.Unmarshal(b, &tree) != nil {
		return ai.Redact(string(b))
	}
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false) // 日志里的 ==>、<、& 原样给编程软件
	enc.SetIndent("", " ")
	enc.Encode(redactJSONTree(tree, 0))
	return strings.TrimRight(out.String(), "\n")
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return ai.Redact(err.Error())
}

// quiet 不输出步骤、进度；不能交互（问确认、问密码都当作否）。stdout 是 MCP 的通道，不能写别的东西。
type quiet struct{}

func (quiet) Step(string, ...any)           {}
func (quiet) Info(string, ...any)           {}
func (quiet) Warn(string, ...any)           {}
func (quiet) Error(string, ...any)          {}
func (quiet) Event(string, proto.Event)     {}
func (quiet) Progress(string, int64, int64) {}
func (quiet) BuildOutput() io.Writer        { return io.Discard }
func (quiet) Confirm(string) bool           { return false }
func (quiet) Secret(string) (string, bool)  { return "", false }
