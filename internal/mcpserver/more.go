package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/captain/ferry/internal/ai"
	"github.com/captain/ferry/internal/approve"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/scaffold"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type commandIn struct {
	targetIn
	Command string `json:"command" jsonschema:"要执行的固定只读诊断：df -h、free -h、uptime、uname -r、uname -m、docker system df 或 docker stats --no-stream"`
}

type buildLogIn struct {
	Project string `json:"project,omitempty" jsonschema:"项目名或 ferry.yaml 路径（省略 = 当前项目）"`
	File    string `json:"file,omitempty" jsonschema:"哪个日志（返回的 files 里的 name）；不填 = 最近一次"`
	Lines   int    `json:"lines,omitempty" jsonschema:"最后多少行，默认 200，最多 2000"`
}

type softwareIn struct {
	targetIn
	Action string `json:"action" jsonschema:"start、stop 或 restart"`
	Name   string `json:"name" jsonschema:"Ferry 装的软件的实例名（server_software 结果里的 instance）"`
	Reason string `json:"reason" jsonschema:"为什么要这样做（显示在 Ferry 的确认框里）"`
}

type portIn struct {
	targetIn
	Action string `json:"action" jsonschema:"open（放行）或 close（关闭）"`
	Port   string `json:"port" jsonschema:"端口，如 8080/tcp、53/udp（不写协议按 tcp）"`
	Reason string `json:"reason" jsonschema:"为什么要这样做（显示在 Ferry 的确认框里）"`
}

type detectIn struct {
	Dir string `json:"dir" jsonschema:"项目目录（代码所在的目录）"`
}

// createSpec 新建项目的内容（字段和 Ferry 新建项目向导一样，转成 scaffold.Spec）。
type createSpec struct {
	ProjectDir string         `json:"projectDir" jsonschema:"项目目录（代码所在的目录）"`
	Project    string         `json:"project" jsonschema:"项目名：小写字母、数字、. _ -（detect_project 给的建议名）"`
	Targets    []createTarget `json:"targets" jsonschema:"部署到哪些服务器（地址、用户等由用户提供，不要编）"`
	Apps       []createApp    `json:"apps" jsonschema:"应用（照 detect_project 的结果填）"`
}

type createTarget struct {
	Production    bool              `json:"production,omitempty" jsonschema:"是否为生产环境，须由用户明确指定，不能根据名称推断"`
	Name          string            `json:"name" jsonschema:"目标名，如 test、prod"`
	Host          string            `json:"host" jsonschema:"服务器地址"`
	Port          int               `json:"port,omitempty" jsonschema:"SSH 端口，默认 22"`
	User          string            `json:"user,omitempty" jsonschema:"登录用户，默认 root"`
	Sudo          bool              `json:"sudo,omitempty" jsonschema:"登录用户不是 root 时用 sudo（部署必需）"`
	SudoAuth      string            `json:"sudoAuth,omitempty" jsonschema:"nopasswd（默认免密）或 password（sudo 密码存系统凭据库）"`
	Auth          string            `json:"auth,omitempty" jsonschema:"key（默认，私钥或 ssh-agent）或 password"`
	IdentityFile  string            `json:"identityFile,omitempty" jsonschema:"私钥文件（相对配置目录或 ~ 开头，勿填本机私密数据目录绝对路径）"`
	Root          string            `json:"root,omitempty" jsonschema:"部署目录，默认 /opt/<项目名>"`
	FerryDir      string            `json:"ferryDir,omitempty" jsonschema:"ferry 组件目录（agent、JDK），默认 /usr/local/lib/ferry"`
	RunAs         string            `json:"runAs,omitempty" jsonschema:"服务的运行用户（非 root）"`
	Arch          string            `json:"arch,omitempty" jsonschema:"amd64 或 arm64，默认连接时识别"`
	HostKey       string            `json:"hostKey,omitempty" jsonschema:"固定的主机公钥指纹 SHA256:...（可选）"`
	NginxInstance string            `json:"nginxInstance,omitempty" jsonschema:"目标上用于托管静态站点的 nginx 实例名（如 system 或独立实例名）"`
	Vars          map[string]string `json:"vars,omitempty" jsonschema:"目标级变量（如多机各自不同的 siteDir、JDK 路径等）"`
}

type createApp struct {
	Name                      string            `json:"name"`
	Type                      string            `json:"type" jsonschema:"java、binary、static、python、node（Node 服务端，不是前端）、dotnet、docker 或 compose"`
	Workdir                   string            `json:"workdir,omitempty" jsonschema:"构建的目录（相对项目目录）"`
	Command                   string            `json:"command,omitempty" jsonschema:"构建命令；空 = 不构建"`
	Env                       map[string]string `json:"env,omitempty"`
	Artifact                  string            `json:"artifact,omitempty" jsonschema:"产物（相对项目目录）：jar、程序、前端的输出目录；python、node 是要上传的目录，dotnet 是发布的输出目录；docker / compose 不填"`
	Files                     []createFile      `json:"files,omitempty" jsonschema:"java、binary、docker、compose：附带文件（程序要读的配置文件、证书目录等），部署时放到版本目录里，随版本走"`
	Root                      string            `json:"root,omitempty" jsonschema:"应用单独的部署根目录（可选，默认跟随目标 root）"`
	SharedBuild               bool              `json:"sharedBuild,omitempty"`
	BuildGroup                string            `json:"buildGroup,omitempty"`
	GroupCommand              string            `json:"groupCommand,omitempty"`
	Module                    string            `json:"module,omitempty"`
	Unit                      string            `json:"unit,omitempty" jsonschema:"自定义 systemd 单元名（可选）"`
	Java                      string            `json:"java,omitempty" jsonschema:"服务器上 java 的路径（可选）"`
	RuntimeJava               int               `json:"runtimeJava,omitempty" jsonschema:"由 Ferry 提供的 JDK 大版本，如 17"`
	JvmArgs                   []string          `json:"jvmArgs,omitempty"`
	Args                      []string          `json:"args,omitempty"`
	Port                      int               `json:"port,omitempty" jsonschema:"监听端口（健康检查、静态站点用）"`
	Health                    string            `json:"health,omitempty" jsonschema:"tcp、http 或 none"`
	HealthURL                 string            `json:"healthUrl,omitempty"`
	FileLogs                  bool              `json:"fileLogs,omitempty"`
	Link                      string            `json:"link,omitempty" jsonschema:"static（手工接入已有 nginx）：维护指向 running 的符号链接路径"`
	Reload                    string            `json:"reload,omitempty" jsonschema:"static（手工接入已有 nginx）：切换后执行的重载命令"`
	SiteDir                   string            `json:"siteDir,omitempty" jsonschema:"static（接管已有站点）：服务器上已有 nginx/OpenResty 站点的网站目录（绝对路径或 ${变量}）"`
	SiteHealthURL             string            `json:"siteHealthUrl,omitempty" jsonschema:"static（接管已有站点）：可选的首页 HTTP 健康检查地址"`
	NginxInstance             string            `json:"nginxInstance,omitempty" jsonschema:"static（共用 nginx 实例）：实例名或 ${nginxInstance}"`
	Domains                   []string          `json:"domains,omitempty" jsonschema:"static：站点域名列表（同端口多站点时填写）"`
	HTTPSDomains              []string          `json:"httpsDomains,omitempty" jsonschema:"后端/容器应用：启用 HTTPS 自动反代的域名列表"`
	Proxy                     map[string]string `json:"proxy,omitempty" jsonschema:"static：路径前缀 → 后端地址"`
	NoSPA                     bool              `json:"noSpa,omitempty"`
	Exec                      []string          `json:"exec,omitempty" jsonschema:"python、node、dotnet：启动命令，每项一个参数；第一项须为绝对路径（可用 ${running} 表示服务器上运行中的版本目录）或 PATH 中的命令（如 node、dotnet），如 [\"${running}/.venv/bin/uvicorn\", \"main:app\", \"--host\", \"127.0.0.1\", \"--port\", \"8000\"]、[\"node\", \"${running}/dist/main.js\"]、[\"${running}/MyApp\"]"`
	ServiceEnv                map[string]string `json:"serviceEnv,omitempty" jsonschema:"服务运行时的环境变量（如 PORT、ASPNETCORE_URLS、SPRING_PROFILES_ACTIVE）"`
	Exclude                   []string          `json:"exclude,omitempty" jsonschema:"python、node：不上传的文件（.venv、node_modules、.git 等默认就不传）"`
	Registry                  string            `json:"registry,omitempty" jsonschema:"python、node：服务器上装依赖用的镜像源（pip 的 index-url 或 npm registry；国内服务器建议填）"`
	DockerBuild               string            `json:"dockerBuild,omitempty" jsonschema:"docker：本机 docker build 上下文目录（相对项目目录）"`
	Dockerfile                string            `json:"dockerfile,omitempty" jsonschema:"docker：自定义 Dockerfile 路径（相对 dockerBuild）"`
	DockerImage               string            `json:"dockerImage,omitempty" jsonschema:"docker：现成镜像名，或 build + transfer: registry 的推送目标"`
	DockerTransfer            string            `json:"dockerTransfer,omitempty" jsonschema:"docker / compose：镜像传输方式（save 或 registry）"`
	DockerPull                string            `json:"dockerPull,omitempty" jsonschema:"docker：镜像拉取策略（always、missing 或 never）"`
	DockerPorts               []string          `json:"dockerPorts,omitempty" jsonschema:"docker：端口映射列表（如 [\"127.0.0.1:8080:8080\"]）"`
	DockerVolumes             []string          `json:"dockerVolumes,omitempty" jsonschema:"docker：挂载卷列表（如 [\"${data}:/data\"]）"`
	DockerNetwork             string            `json:"dockerNetwork,omitempty" jsonschema:"docker：容器网络（bridge / host / 自定义网络名）"`
	DockerCommand             []string          `json:"dockerCommand,omitempty" jsonschema:"docker：覆盖容器启动命令参数（CMD）"`
	DockerUser                string            `json:"dockerUser,omitempty" jsonschema:"docker：容器内运行用户（如 1000:1000）"`
	ComposeFiles              []string          `json:"composeFiles,omitempty" jsonschema:"compose：compose 文件路径列表（相对项目目录，如 [\"compose.yaml\"]）"`
	ComposeProject            string            `json:"composeProject,omitempty" jsonschema:"compose：docker compose -p 项目名（可选）"`
	ComposePull               string            `json:"composePull,omitempty" jsonschema:"compose：纯 image 子服务拉取策略（always、missing 或 never）"`
	ComposeProfiles           []string          `json:"composeProfiles,omitempty" jsonschema:"compose：启用的 --profile 列表"`
	ComposeOneShotServices    []string          `json:"composeOneShotServices,omitempty" jsonschema:"compose：允许正常退出（exit 0）的一次性初始化服务名列表（如 [\"migrate\"]）"`
	ComposeCompletionServices []string          `json:"composeCompletionServices,omitempty" jsonschema:"必须成功退出后才能就绪的服务"`
	ComposeOptionalServices   []string          `json:"composeOptionalServices,omitempty" jsonschema:"排除在就绪检查之外的服务"`
	ComposeSecretsServices    []string          `json:"composeSecretsServices,omitempty" jsonschema:"compose：只向这些子服务注入应用密钥（不填 = 全部子服务）"`
}

type createFile struct {
	From string `json:"from" jsonschema:"本机路径（相对项目目录）：文件或目录"`
	To   string `json:"to,omitempty" jsonschema:"放到服务器上叫什么（相对程序所在的目录，如 config/application.yml）；不填 = 同名"`
	Exec bool   `json:"exec,omitempty" jsonschema:"可执行（脚本）"`
}

type createIn struct {
	Spec   createSpec `json:"spec" jsonschema:"项目的内容"`
	Config string     `json:"config,omitempty" jsonschema:"ferry.yaml 放在哪里；不填 = 项目目录下的 ferry.yaml。已有文件不会覆盖"`
	Reason string     `json:"reason" jsonschema:"为什么要新建（显示在 Ferry 的确认框里）"`
}

var reBuildLog = regexp.MustCompile(`^build-[0-9]{8}-[0-9]{6}-[A-Za-z0-9._-]+\.log$`)

func (s *server) addMoreTools(m *mcp.Server) {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(true)}

	addTool(s, m, &mcp.Tool{Name: "run_command", Title: "执行只读命令",
		Description: "执行 Ferry 提供的固定服务器诊断。" + ai.FixedDiagnosticHelp,
		Annotations: readOnly},
		logged(s, "run_command", func(ctx context.Context, in commandIn) (any, error) {
			return s.withEngineAny(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				return e.RunReadOnly(t, in.Command)
			})
		}))

	addTool(s, m, &mcp.Tool{Name: "build_log", Title: "构建日志",
		Description: "本机最近的构建日志（部署时在本机执行构建命令的完整输出）。构建失败时用它看完整的编译错误。返回最近几次的列表和其中一个的最后 lines 行。",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		logged(s, "build_log", func(ctx context.Context, in buildLogIn) (any, error) {
			f, err := s.resolve(in.Project)
			if err != nil {
				return nil, err
			}
			if f.Kind == config.KindConnections {
				return nil, errors.New("「新建连接」的服务器没有构建")
			}
			if in.File != "" && !reBuildLog.MatchString(in.File) {
				return nil, fmt.Errorf("日志名不对：%s（用 files 里的 name）", in.File)
			}
			e := &engine.Engine{File: f, Rep: quiet{}, Ctx: ctx}
			files := e.BuildLogs(10)
			if len(files) == 0 {
				return "（这个项目还没有构建日志：部署时在本机构建才会有）", nil
			}
			pick := files[0]
			if in.File != "" {
				found := false
				for _, x := range e.BuildLogs(200) {
					if x.Name == in.File {
						pick, found = x, true
					}
				}
				if !found {
					return nil, fmt.Errorf("没有这个日志：%s", in.File)
				}
			}
			lines := in.Lines
			if lines <= 0 {
				lines = 200
			}
			text, err := tailFile(pick.Path, min(lines, 2000))
			if err != nil {
				return nil, err
			}
			return map[string]any{"file": pick.Name, "time": pick.Time, "files": files, "content": text}, nil
		}))

	const confirmHow = changeHow
	addTool(s, m, &mcp.Tool{Name: "software_control", Title: "启停 Ferry 装的软件",
		Description: "启动、停止或重启 Ferry 在服务器上装的软件（MySQL、Redis、Nacos 等；先用 server_software 看 instance）。" + confirmHow,
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)}},
		loggedReq(s, "software_control", func(ctx context.Context, req *mcp.CallToolRequest, in softwareIn) (any, error) {
			if in.Action != "start" && in.Action != "stop" && in.Action != "restart" {
				return nil, fmt.Errorf("action 只能是 start、stop、restart：%s", in.Action)
			}
			if !reSoftware.MatchString(in.Name) {
				return nil, fmt.Errorf("软件名称不对：%q（用 server_software 结果里的 instance）", in.Name)
			}
			return s.change(ctx, req, in.targetIn, approve.Request{Action: "sw-" + in.Action, Software: in.Name, Reason: in.Reason})
		}))

	addTool(s, m, &mcp.Tool{Name: "port_control", Title: "放行 / 关闭端口",
		Description: "用服务器的防火墙（firewalld / ufw / iptables）放行或关闭一个端口（运行时和永久配置一起改；先用 server_ports 看现状）。" +
			"SSH 端口不能关；Docker 映射的端口不经过防火墙，关闭时在 Docker 的 DOCKER-USER 规则链里拦外部访问（本机、其他容器照常能连）。" + confirmHow,
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)}},
		loggedReq(s, "port_control", func(ctx context.Context, req *mcp.CallToolRequest, in portIn) (any, error) {
			if in.Action != "open" && in.Action != "close" {
				return nil, fmt.Errorf("action 只能是 open、close：%s", in.Action)
			}
			p := strings.TrimSpace(in.Port)
			if !strings.Contains(p, "/") {
				p += "/tcp"
			}
			if !validPort(p) {
				return nil, fmt.Errorf("端口不对：%q（写 8080/tcp 或 53/udp）", in.Port)
			}
			return s.change(ctx, req, in.targetIn, approve.Request{Action: "port-" + in.Action, Port: p, Reason: in.Reason})
		}))

	addTool(s, m, &mcp.Tool{Name: "detect_project", Title: "识别项目",
		Description: "识别一个目录里的后端 / 前端 / 容器应用（Maven、Gradle、Go、Node 前端、Python 的 FastAPI / Flask / Django、Node 服务端的 NestJS / Next.js / Express、ASP.NET Core、Dockerfile、Docker Compose……），" +
			"给出建议的项目名、各应用的构建命令、产物、启动命令、端口。新建项目前先用它。只读，不改任何东西。",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		logged(s, "detect_project", func(ctx context.Context, in detectIn) (any, error) {
			if strings.TrimSpace(in.Dir) == "" {
				return nil, errors.New("要指定 dir（项目目录）")
			}
			return scaffold.Detect(in.Dir)
		}))

	addTool(s, m, &mcp.Tool{Name: "create_project", Title: "新建项目",
		Description: "在 Ferry 里新建项目：按 spec 生成 ferry.yaml（不覆盖已有文件）并加入项目列表，不连服务器、不部署。" +
			"spec 照 detect_project 填应用，服务器信息由用户提供，不要编造。需展示 ferry.yaml 经用户确认后创建；新服务器首次连接前需核对主机公钥；超时返回 id 用 task_status 查。",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(false)}},
		loggedReq(s, "create_project", func(ctx context.Context, req *mcp.CallToolRequest, in createIn) (any, error) {
			return s.create(ctx, req, in)
		}))
}

// tailFile 文件的最后 n 行。
func tailFile(path string, n int) (string, error) { return engine.TailFile(path, n) }

// ---------------------------------------------------------------- 新建项目

// generateProject 按向导的内容生成 ferry.yaml，静态与渲染校验都通过才行；目标位置已有文件时报错（不会覆盖）。
func generateProject(spec json.RawMessage, path string) (string, error) {
	var sp scaffold.Spec
	if err := json.Unmarshal(spec, &sp); err != nil {
		return "", fmt.Errorf("项目内容格式不对：%v", err)
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("ferry.yaml 要用完整路径")
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext != ".yaml" && ext != ".yml" {
		return "", fmt.Errorf("配置文件路径 %s 必须以 .yaml 或 .yml 结尾", path)
	}
	if fi, err := os.Stat(path); err == nil {
		if fi.IsDir() {
			return "", fmt.Errorf("%s 是一个目录，请指定具体配置文件名（如 ferry.yaml）", path)
		}
		return "", fmt.Errorf("%s 已经有了，不会覆盖：可以在 Ferry 里直接添加它", path)
	}
	if fi, err := os.Stat(sp.ProjectDir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("项目目录不存在：%s", sp.ProjectDir)
	}
	content, err := scaffold.Generate(sp, path)
	if err != nil {
		return "", err
	}
	f, err := config.LoadContent([]byte(content), path)
	if err != nil {
		return "", fmt.Errorf("生成的配置有问题：%v", err)
	}
	if err := engine.ValidateSpecs(f); err != nil {
		return "", fmt.Errorf("生成的配置有问题：%v", err)
	}
	return content, nil
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func createDetail(spec json.RawMessage) []string {
	var sp scaffold.Spec
	if json.Unmarshal(spec, &sp) != nil {
		return nil
	}
	var detail []string
	for _, t := range sp.Targets {
		user := t.User
		if user == "" {
			user = "root"
		}
		detail = append(detail, fmt.Sprintf("服务器 %s：%s@%s，部署目录 %s，运行用户 %s", t.Name, user, t.Host, orDash(t.Root), orDash(t.RunAs)))
	}
	for _, a := range sp.Apps {
		var line string
		switch a.Type {
		case "docker":
			src := orDash(a.DockerImage)
			if a.DockerBuild != "" {
				src = "build " + a.DockerBuild
				if a.DockerImage != "" {
					src += " → " + a.DockerImage
				}
			}
			line = fmt.Sprintf("应用 %s（docker）：镜像 %s", a.Name, src)
			if len(a.DockerPorts) > 0 {
				line += "，端口 " + strings.Join(a.DockerPorts, "、")
			}
		case "compose":
			line = fmt.Sprintf("应用 %s（compose）：文件 %s", a.Name, orDash(strings.Join(a.ComposeFiles, "、")))
		default:
			line = fmt.Sprintf("应用 %s（%s）：构建 %s，产物 %s", a.Name, a.Type, orDash(a.Command), orDash(a.Artifact))
			if len(a.Exec) > 0 {
				line += "，启动 " + strings.Join(a.Exec, " ")
			}
		}
		detail = append(detail, line)
	}
	return detail
}

func (s *server) create(ctx context.Context, req *mcp.CallToolRequest, in createIn) (any, error) {
	if req != nil && req.Params != nil && req.Params.RequestState != "" {
		return s.resumeMRTR(ctx, req)
	}
	var sp scaffold.Spec // 字段名和向导一样：转一下
	b, _ := json.Marshal(in.Spec)
	if err := json.Unmarshal(b, &sp); err != nil {
		return nil, err
	}
	sp.ProjectDir = strings.TrimSpace(sp.ProjectDir)
	if abs, err := filepath.Abs(sp.ProjectDir); err == nil && sp.ProjectDir != "" {
		sp.ProjectDir = abs
	}
	path := strings.TrimSpace(in.Config)
	if path == "" {
		path = filepath.Join(sp.ProjectDir, config.DefaultFileName)
	} else if !filepath.IsAbs(path) && sp.ProjectDir != "" {
		path = filepath.Join(sp.ProjectDir, path)
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	raw, _ := json.Marshal(sp)
	if _, err := generateProject(raw, path); err != nil {
		return nil, err
	}
	r := approve.Request{ID: newID(), Session: s.session, Client: clientName(req), Action: "create",
		Project: sp.Project, Config: path, Spec: raw, Detail: createDetail(raw), Reason: strings.TrimSpace(in.Reason)}
	return s.ask(ctx, req, r)
}

// ---------------------------------------------------------------- 提示（编程软件里显示成可以直接选的命令）

func (s *server) addPrompts(m *mcp.Server) {
	arg := func(name, desc string, required bool) *mcp.PromptArgument {
		return &mcp.PromptArgument{Name: name, Description: desc, Required: required}
	}
	text := func(desc, body string) *mcp.GetPromptResult {
		return &mcp.GetPromptResult{Description: desc, Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: body}}}}
	}
	where := func(a map[string]string) string {
		w := "项目 " + orDash(a["project"])
		if a["target"] != "" {
			w += "、服务器 " + a["target"]
		}
		return w
	}
	m.AddPrompt(&mcp.Prompt{Name: "diagnose", Title: "排查应用故障",
		Description: "用 Ferry 查看服务器上某个应用的状态、日志，找出问题原因",
		Arguments:   []*mcp.PromptArgument{arg("app", "应用名", true), arg("project", "项目名（不填 = 当前目录的项目）", false), arg("target", "服务器（目标名）", false), arg("symptom", "现象，如「接口 500」「启动不了」", false)}},
		func(ctx context.Context, r *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			a := r.Params.Arguments
			return text("排查应用故障", fmt.Sprintf(`用 Ferry 的工具排查 %s 上的应用 %s。现象：%s。
步骤：
1. list_projects 确认项目、服务器和应用名（没指定服务器时问我用哪台，生产服务器只看不改）。
2. app_status 与 app_info 看是否在运行、端口、健康检查、当前版本；Docker / Compose 应用重点看容器状态、OOM 记录、挂载卷及 composeServices 各子服务状态。
3. app_logs 看最近的日志（Compose 应用可按 service 只查异常子服务）；用 keyword 搜 ERROR、Exception、Caused by，找到第一处出错。需要时看 source=file 的日志文件。
4. 用 run_command 运行固定诊断（如 df -h、free -h、docker system df、docker stats --no-stream），端口和日志请使用相应的结构化工具。
5. 对照代码找原因，给出结论和依据（哪条日志、哪个命令的输出）和修改建议。不要自己部署或重启，要做的话先问我。`,
				where(a), a["app"], orDash(a["symptom"]))), nil
		})
	m.AddPrompt(&mcp.Prompt{Name: "check_after_deploy", Title: "部署后检查",
		Description: "部署完检查应用是否正常：状态、健康检查、启动日志里的错误",
		Arguments:   []*mcp.PromptArgument{arg("app", "应用名（不填 = 这台服务器上的全部）", false), arg("project", "项目名", false), arg("target", "服务器（目标名）", false)}},
		func(ctx context.Context, r *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			a := r.Params.Arguments
			return text("部署后检查", fmt.Sprintf(`检查 %s 上刚部署的应用 %s 是否正常：
1. deploy_history 看最近一次部署的结果和版本。
2. app_status 看是否在运行、健康检查是否通过、监听端口对不对。
3. app_logs 看这次启动以来的日志，用 keyword 搜 ERROR、Exception、WARN，列出值得注意的地方。
4. 有问题时说明原因和建议；需要回滚时先问我，不要自己回滚。`, where(a), orDash(a["app"]))), nil
		})
	m.AddPrompt(&mcp.Prompt{Name: "pre_deploy_review", Title: "发布前检查",
		Description: "部署前检查代码差异、服务器预检、目标环境和正在运行的任务，降低上线风险",
		Arguments:   []*mcp.PromptArgument{arg("project", "项目名（不填 = 当前目录的项目）", false), arg("target", "服务器（目标名）", false), arg("app", "应用名（不填 = 全部）", false)}},
		func(ctx context.Context, r *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			a := r.Params.Arguments
			return text("发布前检查", fmt.Sprintf(`对 %s 的应用 %s 做一次部署前检查（只读，不要直接发起部署）：
1. list_projects 确认项目、目标是否为生产环境及本机缺失项（machine）。
2. app_status 看应用当前状态与是否有别人正在部署（busy）。
3. deploy_changes 看这次上线会包含的提交、systemd 单元变化与附带文件变化（注意 warn 字段）。
4. preflight 检查磁盘空间、JDK / 运行环境、Docker Engine 与 Compose v2、镜像存储空间、目录权限与端口占用（注意容器非回环端口绕过防火墙警告）。
5. 汇总检查结论、风险点与建议部署参数，等我确认后再决定是否部署。`, where(a), orDash(a["app"]))), nil
		})
	m.AddPrompt(&mcp.Prompt{Name: "db_diagnose", Title: "排查数据库问题",
		Description: "先看表结构与索引，再用受限只读查询定位数据异常或慢查原因",
		Arguments:   []*mcp.PromptArgument{arg("connection", "数据库连接名（db_connections 里的 name）", false), arg("database", "库名", false), arg("question", "要排查的数据问题", false)}},
		func(ctx context.Context, r *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			a := r.Params.Arguments
			return text("排查数据库问题", fmt.Sprintf(`帮我排查数据库问题（连接：%s，库：%s，问题：%s）：
1. db_connections 确认可用的数据库连接与类型（SQL / Redis / MongoDB）。
2. db_schema 先看目标库的表结构、字段类型、索引与估算行数，不要盲猜列名。
3. 用带明确条件与 LIMIT 的只读 db_query / redis_query 核查数据。
4. 给出问题根因与修复方案；如果需要修改数据，先说明影响范围，等我确认后再执行。`, orDash(a["connection"]), orDash(a["database"]), orDash(a["question"]))), nil
		})
	m.AddPrompt(&mcp.Prompt{Name: "server_audit", Title: "服务器健康与安全巡检",
		Description: "全面巡检服务器资源、告警、端口防火墙、SSH 登录和最近审计记录",
		Arguments:   []*mcp.PromptArgument{arg("project", "项目名（不填 = 当前目录的项目）", false), arg("target", "服务器（目标名）", false)}},
		func(ctx context.Context, r *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			a := r.Params.Arguments
			return text("服务器健康与安全巡检", fmt.Sprintf(`对 %s 做一次只读健康与安全巡检：
1. server_info 与 server_check 看 CPU、内存、磁盘/inode 使用率及网络延迟。
2. monitor_status(check=true) 检查应用、磁盘、证书、备份与定时任务告警。
3. server_ports 与 ssh_sessions 检查对外开放端口、防火墙状态与当前登录会话。
4. audit_log(sinceHours=72) 查看最近 72 小时的变更与操作记录。
5. 按严重程度输出巡检报告与改进建议，不要直接修改服务器。`, where(a))), nil
		})
}
