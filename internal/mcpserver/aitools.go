package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/captain/ferry/internal/ai"
	"github.com/captain/ferry/internal/approve"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 和 Ferry 服务器助手同一套的工具：执行改动服务器的命令、写文件、用模板装软件、保存软件模板、让用户填密码。
// 改动的和 deploy 一样交给 Ferry 桌面版确认、执行；确认框里的内容由桌面版按参数自己算（危险命令标红、写文件显示差异）。
// 用户填的密码只在 Ferry 里填、只记在桌面版：编程软件只拿到代号，执行时由桌面版换成真值，交回的输出里遮住。

// aiActionTool 请求的操作 → 用服务器助手的哪个工具执行。
var aiActionTool = map[string]string{"exec": "run_command", "write-file": "write_file", "patch-file": "patch_file", "install": "software_install", "tpl-save": "save_software_template",
	"sw-upgrade": "software_upgrade", "sw-restore": "software_restore", "sw-backup": "software_backup", "sw-config-edit": "software_config_edit",
	"run-job": "run_job", "backup-fetch": "backup_fetch", "upload-file": "files_upload"}

type patchFileIn struct {
	targetIn
	Path       string `json:"path" jsonschema:"文件的绝对路径"`
	OldText    string `json:"old_text" jsonschema:"原文件中待替换的精确片段（含足够上下文确保唯一匹配）"`
	NewText    string `json:"new_text" jsonschema:"替换后的新片段；写密码时用代号 {{secret:名字}}"`
	ReplaceAll bool   `json:"replace_all,omitempty" jsonschema:"是否替换全部匹配项，默认 false（要求唯一匹配）"`
	Reason     string `json:"reason" jsonschema:"为什么要修改（显示在确认框里）"`
}

type swConfigGetIn struct {
	targetIn
	Instance  string `json:"instance,omitempty" jsonschema:"Ferry 装的软件实例名"`
	Unit      string `json:"unit,omitempty" jsonschema:"非 Ferry 安装的 systemd 服务名，如 nginx.service"`
	Container string `json:"container,omitempty" jsonschema:"Docker 容器名"`
	ID        string `json:"id,omitempty" jsonschema:"配置文件 ID；不填 = 列出全部已发现配置文件"`
}

type swConfigEditIn struct {
	targetIn
	Instance   string `json:"instance,omitempty" jsonschema:"Ferry 装的软件实例名"`
	Unit       string `json:"unit,omitempty" jsonschema:"非 Ferry 安装的 systemd 服务名"`
	Container  string `json:"container,omitempty" jsonschema:"Docker 容器名"`
	ID         string `json:"id" jsonschema:"配置文件 ID（先用 software_config_get 获取）"`
	OldText    string `json:"old_text,omitempty" jsonschema:"局部修改：待替换原文片段"`
	NewText    string `json:"new_text,omitempty" jsonschema:"局部修改：替换后的新片段（支持 {{secret:名字}}）"`
	ReplaceAll bool   `json:"replace_all,omitempty" jsonschema:"是否替换全部匹配项"`
	Content    string `json:"content,omitempty" jsonschema:"完整替换：新配置文件完整内容（支持 {{secret:名字}}）"`
	Apply      bool   `json:"apply,omitempty" jsonschema:"保存后尝试重载或重启软件，返回运行状态"`
	Reason     string `json:"reason" jsonschema:"为什么要修改（显示在确认框里）"`
}

type changeCmdIn struct {
	targetIn
	Command string `json:"command" jsonschema:"要执行的命令（不能需要交互，加 -y 等参数）"`
	Reason  string `json:"reason" jsonschema:"为什么要执行（显示在确认框里）"`
}

type writeFileIn struct {
	targetIn
	Path    string `json:"path" jsonschema:"文件的绝对路径"`
	Content string `json:"content" jsonschema:"文件的完整内容；要写用户填的密码时写代号 {{secret:名字}}"`
	Mode    string `json:"mode,omitempty" jsonschema:"权限（八进制，如 644）；不填 = 新文件 644、已有文件不变"`
	Reason  string `json:"reason" jsonschema:"为什么要改（显示在确认框里）"`
}

type swInstallIn struct {
	targetIn
	Template     string            `json:"template,omitempty" jsonschema:"模板 ID（software_templates 里的）"`
	TemplateYAML string            `json:"template_yaml,omitempty" jsonschema:"直接给出的模板内容（试装自己写的模板时用，格式见 template_guide）"`
	Version      string            `json:"version,omitempty" jsonschema:"版本；不填 = 最新"`
	Name         string            `json:"name,omitempty" jsonschema:"实例名；不填 = 模板 ID"`
	In           string            `json:"in,omitempty" jsonschema:"安装位置：放在这个目录下的「实例名-版本」文件夹里；不填 = /opt/ferry-software"`
	Dir          string            `json:"dir,omitempty" jsonschema:"安装目录（完整路径）；填了就不看 in"`
	Package      string            `json:"package,omitempty" jsonschema:"用本机安装包库里的这个文件（software_templates 的 library 里的 file）；没有下载地址的软件、用户自己导入的包要填"`
	Network      string            `json:"network,omitempty" jsonschema:"服务器要从软件源下载时走谁的网络：auto（默认，服务器连不上的经这台电脑）| local（经这台电脑）| server（服务器自己的）"`
	JavaDir      string            `json:"java_dir,omitempty" jsonschema:"需要 JDK 的软件：JDK 装在这个目录下；不填 = Ferry 的公共目录"`
	AllowChanges bool              `json:"allow_changes,omitempty" jsonschema:"从软件源装包会顺带升级、删除已装的包时也继续。只有上一次安装因此停下、你把要改动的包告诉用户并且用户同意后才填 true"`
	Params       map[string]string `json:"params,omitempty" jsonschema:"模板参数（如 port、public）；密码不填时自动生成，用户要自己定密码时先用 ask_secret 让用户填，这里写代号 {{secret:名字}}"`
	Extra        map[string]any    `json:"extra,omitempty" jsonschema:"附加配置：模板参数没有的设置，{\"名称\": \"值\"}（模板有几处 extras 时写成 {\"extras 的 id\": {\"名称\": \"值\"}}）；能写哪些、哪些不能改见 software_templates 的 extras；同名的替换模板里的值，没有的加上；密码写 ask_secret 的代号"`
	Reason       string            `json:"reason" jsonschema:"为什么要装（显示在确认框里）"`
}

type swUpgradeIn struct {
	targetIn
	Name    string `json:"name" jsonschema:"Ferry 装的软件的实例名（server_software 结果里 upgradable 为 true 的 instance）"`
	Version string `json:"version,omitempty" jsonschema:"要升到的版本；不填 = 最新"`
	Package string `json:"package,omitempty" jsonschema:"用本机安装包库里的这个文件（software_templates 的 library 里的 file）"`
	Major   bool   `json:"major,omitempty" jsonschema:"跨大版本升级：只有告诉用户风险、用户同意后才填 true"`
	Reason  string `json:"reason" jsonschema:"为什么要升级（显示在确认框里）"`
}

type swRestoreIn struct {
	targetIn
	Name   string `json:"name" jsonschema:"卸载时保留了数据的软件的实例名（server_software 结果里 kept 的 name）"`
	Reason string `json:"reason" jsonschema:"为什么要恢复（显示在确认框里）"`
}

type swBackupIn struct {
	targetIn
	Name     string `json:"name" jsonschema:"Ferry 装的 MySQL、MariaDB、PostgreSQL 的实例名（server_software 里的 instance）"`
	Database string `json:"database,omitempty" jsonschema:"备份哪个库；不填 = 全部库"`
	Reason   string `json:"reason" jsonschema:"为什么要设置（显示在确认框里）"`
}

type tplSaveIn struct {
	targetIn
	YAML   string `json:"yaml" jsonschema:"模板的完整 YAML（格式见 template_guide）"`
	Reason string `json:"reason,omitempty" jsonschema:"说明（显示在确认框里）"`
}

type askSecretIn struct {
	targetIn
	Fields  []ai.SecretField `json:"fields" jsonschema:"要填的项（最多 5 项）：name 是代号里的名字（小写字母开头，只能有小写字母、数字、下划线），label 是给用户看的说明，kind 为 password（默认）或 text，confirm 为 true 时输两遍"`
	Purpose string           `json:"purpose" jsonschema:"要这些做什么（显示在 Ferry 的输入框上）"`
}

func (s *server) addAITools(m *mcp.Server) {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(true)}
	change := func() *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)}
	}
	const how = changeHow
	const secrets = "用到密码先调用 ask_secret 获取代号；"

	addTool(s, m, &mcp.Tool{Name: "run_change_command", Title: "执行改动服务器的命令",
		Description: "在服务器上执行一条会改动服务器的 shell 命令（以登录用户执行，需要 root 时加 sudo），返回输出与退出码，最多 30 分钟。" +
			"Ferry 的固定诊断命令直接执行（和 run_command 一样），其他命令逐项在 Ferry 确认。命令不能需要交互，不要在前台运行长期服务；改配置文件用 write_file，装软件先看 software_templates。" +
			secrets + "命令里写环境变量 \"$FERRY_SECRET_<名字大写>\"（带双引号），执行时由 Ferry 赋值，用到它的命令每次都要确认。" + how,
		Annotations: change()},
		loggedReq(s, "run_change_command", func(ctx context.Context, req *mcp.CallToolRequest, in changeCmdIn) (any, error) {
			cmd := strings.TrimSpace(in.Command)
			if cmd == "" {
				return nil, errors.New("command 是空的")
			}
			if _, err := ai.FixedDiagnostic(cmd); err == nil {
				return s.withEngineAny(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
					return e.RunReadOnly(t, cmd)
				})
			}
			return s.aiChange(ctx, req, in.targetIn, "exec", map[string]string{"command": cmd, "purpose": in.Reason}, in.Reason)
		}))

	addTool(s, m, &mcp.Tool{Name: "write_file", Title: "写文件",
		Description: "在服务器上写一个文本文件（整个内容），改配置文件用它：确认框里显示和原文件的差异，写之前自动把原文件备份为 <文件>.ferry-bak-<时间>，以 root 写。" +
			"先请用户核对原文件位置及内容。" + secrets + "内容里写代号 {{secret:名字}}，写入时换成真值。" + how,
		Annotations: change()},
		loggedReq(s, "write_file", func(ctx context.Context, req *mcp.CallToolRequest, in writeFileIn) (any, error) {
			if !strings.HasPrefix(in.Path, "/") {
				return nil, errors.New("path 要写绝对路径")
			}
			if proto.IsAppSecretsPath(in.Path) {
				return nil, errors.New("此文件由 Ferry 管理，请在应用详情中更新密钥")
			}
			return s.aiChange(ctx, req, in.targetIn, "write-file", map[string]string{"path": in.Path, "content": in.Content, "mode": in.Mode}, in.Reason)
		}))

	addTool(s, m, &mcp.Tool{Name: "patch_file", Title: "局部修改文件",
		Description: "局部修改服务器上的文本文件（最大 2 MiB，适合大型 nginx.conf、my.cnf、application.yml）：用精确匹配的 old_text 替换为 new_text，无需重写整份文件，保留原权限并自动备份原文件。" +
			secrets + "new_text 中可用 {{secret:名字}} 引用安全输入。" + how,
		Annotations: change()},
		loggedReq(s, "patch_file", func(ctx context.Context, req *mcp.CallToolRequest, in patchFileIn) (any, error) {
			if !strings.HasPrefix(in.Path, "/") {
				return nil, errors.New("path 要写绝对路径")
			}
			if proto.IsAppSecretsPath(in.Path) {
				return nil, errors.New("此文件由 Ferry 管理，请在应用详情中更新密钥")
			}
			if in.OldText == "" {
				return nil, errors.New("old_text 不能为空")
			}
			return s.aiChange(ctx, req, in.targetIn, "patch-file", map[string]any{
				"path": in.Path, "old_text": in.OldText, "new_text": in.NewText, "replace_all": in.ReplaceAll,
			}, in.Reason)
		}))

	addTool(s, m, &mcp.Tool{Name: "software_config_get", Title: "查看软件配置",
		Description: "列出服务器上软件（Nginx、MySQL、Redis、Nacos、Docker 容器等）的配置文件或读取指定 id 的配置内容。不填 id 时列出配置文件；填 id 时读取内容与 revision。",
		Annotations: readOnly},
		logged(s, "software_config_get", func(ctx context.Context, in swConfigGetIn) (any, error) {
			raw, err := json.Marshal(map[string]string{"instance": in.Instance, "unit": in.Unit, "container": in.Container, "id": in.ID})
			if err != nil {
				return nil, err
			}
			return s.withEngineAny(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
				return e.AIExec(t, engine.MCPScope(s.session), "software_config_get", raw, "", "", nil)
			})
		}))

	addTool(s, m, &mcp.Tool{Name: "software_config_edit", Title: "修改软件配置",
		Description: "修改服务器上软件的配置文件（核对 revision、自动备份、校验语法/nginx -t，可选 apply 重载或重启并检查运行状态）。优先用 old_text + new_text 局部修改。" +
			secrets + how,
		Annotations: change()},
		loggedReq(s, "software_config_edit", func(ctx context.Context, req *mcp.CallToolRequest, in swConfigEditIn) (any, error) {
			if strings.TrimSpace(in.ID) == "" {
				return nil, errors.New("id 不能为空（先用 software_config_get 获取）")
			}
			return s.aiChange(ctx, req, in.targetIn, "sw-config-edit", map[string]any{
				"instance": in.Instance, "unit": in.Unit, "container": in.Container, "id": in.ID,
				"old_text": in.OldText, "new_text": in.NewText, "replace_all": in.ReplaceAll,
				"content": in.Content, "apply": in.Apply,
			}, in.Reason)
		}))

	addTool(s, m, &mcp.Tool{Name: "software_templates", Title: "软件模板库",
		Description: "Ferry 软件模板库里能装的软件（数据库、缓存、中间件等）：模板 ID、名称、说明、参数、各种装法（适用系统），以及 extras（参数没有的设置能补充到哪里、常用项、不能改的项）。用 software_install 安装。",
		Annotations: readOnly},
		logged(s, "software_templates", func(ctx context.Context, in targetIn) (any, error) {
			return s.aiReadOnly(ctx, in, "software_templates")
		}))

	addTool(s, m, &mcp.Tool{Name: "template_guide", Title: "软件模板的格式",
		Description: "软件模板（YAML）的格式说明：自己写模板试装（software_install 的 template_yaml）或保存（save_software_template）前先看。",
		Annotations: readOnly},
		logged(s, "template_guide", func(ctx context.Context, in targetIn) (any, error) {
			return s.aiReadOnly(ctx, in, "template_guide")
		}))

	addTool(s, m, &mcp.Tool{Name: "software_install", Title: "用模板装软件",
		Description: "用 Ferry 的软件模板在服务器上安装软件：自动按系统选装法、建 systemd 服务（ferry-<名称>.service）、检查端口；" +
			"密码不填时随机生成并存进用户的凭据库（不会告诉你）。template 填模板库里的 ID；也可以用 template_yaml 直接给一个模板试装。" +
			"参数里没有的设置（如 MySQL 的 innodb_buffer_pool_size）写在 extra 里，不要为此另写模板。" + how,
		Annotations: change()},
		loggedReq(s, "software_install", func(ctx context.Context, req *mcp.CallToolRequest, in swInstallIn) (any, error) {
			if in.Template == "" && strings.TrimSpace(in.TemplateYAML) == "" {
				return nil, errors.New("要给出 template（模板 ID）或 template_yaml")
			}
			input := map[string]any{"template": in.Template, "template_yaml": in.TemplateYAML, "version": in.Version, "name": in.Name, "params": in.Params,
				"in": in.In, "dir": in.Dir, "package": in.Package, "network": in.Network, "java_dir": in.JavaDir, "allow_changes": in.AllowChanges}
			if len(in.Extra) > 0 {
				input["extra"] = in.Extra
			}
			return s.aiChange(ctx, req, in.targetIn, "install", input, in.Reason)
		}))

	addTool(s, m, &mcp.Tool{Name: "software_upgrade", Title: "升级 Ferry 装的软件",
		Description: "把 Ferry 用安装包装的软件（server_software 里 upgradable 为 true 的）升级到新版本：换掉程序，配置、数据带到新版本，新版本放不上、起不来时自动换回旧版本。" +
			"version 不填 = 最新；没有下载地址的软件先让用户在 Ferry 里导入新版本的安装包，用 package 指定。跨大版本升级可能不兼容：先告诉用户风险、建议先备份（backup_run），用户同意后再填 major: true。" +
			"从软件源装的软件不能在这里升级。" + how,
		Annotations: change()},
		loggedReq(s, "software_upgrade", func(ctx context.Context, req *mcp.CallToolRequest, in swUpgradeIn) (any, error) {
			if !reSoftware.MatchString(in.Name) {
				return nil, fmt.Errorf("软件名称不对：%q（用 server_software 结果里的 instance）", in.Name)
			}
			input := map[string]any{"name": in.Name, "version": in.Version, "package": in.Package, "major": in.Major}
			return s.aiChange(ctx, req, in.targetIn, "sw-upgrade", input, in.Reason)
		}))

	addTool(s, m, &mcp.Tool{Name: "software_restore", Title: "恢复保留了数据的软件",
		Description: "恢复卸载时保留了数据的 Ferry 软件（server_software 结果里 kept 列出的）：照原样建回系统服务、启动，密码还是原来的。" + how,
		Annotations: change()},
		loggedReq(s, "software_restore", func(ctx context.Context, req *mcp.CallToolRequest, in swRestoreIn) (any, error) {
			if !reSoftware.MatchString(in.Name) {
				return nil, fmt.Errorf("软件名称不对：%q（用 server_software 结果里 kept 的 name）", in.Name)
			}
			return s.aiChange(ctx, req, in.targetIn, "sw-restore", map[string]any{"name": in.Name}, in.Reason)
		}))

	addTool(s, m, &mcp.Tool{Name: "software_backup", Title: "给 Ferry 装的数据库设置备份",
		Description: "给 Ferry 装的 MySQL、MariaDB、PostgreSQL 设置数据备份：在服务器上写好只有 root 能读的备份密码文件，在项目 ferry.yaml 的 backups 里加上一项。" +
			"加好后要用户在 Ferry 的「数据备份」里打开才按时备份（你不能替用户打开）；现在就要备份一份用 backup_run。" + how,
		Annotations: change()},
		loggedReq(s, "software_backup", func(ctx context.Context, req *mcp.CallToolRequest, in swBackupIn) (any, error) {
			if !reSoftware.MatchString(in.Name) {
				return nil, fmt.Errorf("软件名称不对：%q（用 server_software 结果里的 instance）", in.Name)
			}
			return s.aiChange(ctx, req, in.targetIn, "sw-backup", map[string]any{"name": in.Name, "database": in.Database}, in.Reason)
		}))

	addTool(s, m, &mcp.Tool{Name: "save_software_template", Title: "保存软件模板",
		Description: "把一个软件模板保存到用户的模板库（Ferry「设置 → 运行环境」里的软件模板），以后在 Ferry 的「软件」里能直接用它安装。格式见 template_guide，保存前检查格式。" +
			"target 只用来确定是哪个项目的请求，不连服务器。" + how,
		Annotations: change()},
		loggedReq(s, "save_software_template", func(ctx context.Context, req *mcp.CallToolRequest, in tplSaveIn) (any, error) {
			if strings.TrimSpace(in.YAML) == "" {
				return nil, errors.New("yaml 是空的")
			}
			return s.aiChange(ctx, req, in.targetIn, "tpl-save", map[string]string{"yaml": in.YAML}, in.Reason)
		}))

	addTool(s, m, &mcp.Tool{Name: "ask_secret", Title: "让用户填密码",
		Description: "需要用户提供密码、账号、密钥等敏感信息时用它：Ferry 桌面版弹出输入框让用户填，值只留在用户电脑上的 Ferry 里，你只拿到代号 {{secret:名字}}，看不到值。" +
			"不要让用户在对话里直接发密码。之后在 run_change_command 的命令里用环境变量 \"$FERRY_SECRET_<名字大写>\"，在 write_file 的内容、software_install 的参数里写代号。" +
			"代号只在这次连接里有效（ferry mcp 重启后要重新填）。需要用户在 Ferry 设置里允许编程软件请求改动；最多等 40 秒，没填完返回 id，再用 task_status 查。",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)}},
		loggedReq(s, "ask_secret", func(ctx context.Context, req *mcp.CallToolRequest, in askSecretIn) (any, error) {
			if err := ai.CheckSecretFields(in.Fields); err != nil {
				return nil, err
			}
			return s.change(ctx, req, in.targetIn, approve.Request{Action: "secret", Fields: in.Fields, Reason: in.Purpose})
		}))
}

// aiChange 用服务器助手的工具改动服务器：交给桌面版确认、执行。
func (s *server) aiChange(ctx context.Context, req *mcp.CallToolRequest, in targetIn, action string, input any, reason string) (any, error) {
	b, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	return s.change(ctx, req, in, approve.Request{Action: action, Tool: aiActionTool[action], Input: b, Reason: reason})
}

// aiReadOnly 只读的工具：ferry mcp 自己执行。
func (s *server) aiReadOnly(ctx context.Context, in targetIn, tool string) (any, error) {
	return s.withEngineAny(ctx, in.Project, in.Target, func(e *engine.Engine, t string) (any, error) {
		out, err := e.AIExec(t, engine.MCPScope(s.session), tool, json.RawMessage("{}"), "", "", nil)
		if err != nil {
			return nil, err
		}
		return out, nil
	})
}

// aiDetail 确认框里显示的内容（按服务器助手的确认内容）：一句说明、以 root、每次都要确认的原因、完整的命令或差异。
func aiDetail(ap *ai.Approval) []string {
	var out []string
	head := ap.Title
	if ap.AsRoot {
		head += "（以 root 执行）"
	}
	out = append(out, head)
	if ap.Destination != "" {
		out = append(out, ap.Destination)
	}
	if ap.Once != "" && ap.Danger == "" {
		out = append(out, "每次都要确认："+ap.Once)
	}
	if ap.Detail != "" {
		out = append(out, ap.Detail)
	}
	return out
}

// prepareAI 桌面版收到用助手工具改动的请求：按参数重新算确认框里的内容（不用请求方给的）。
func prepareAI(e *engine.Engine, r *approve.Request) error {
	tool, ok := aiActionTool[r.Action]
	if !ok || r.Tool != tool {
		return fmt.Errorf("操作和工具对不上：%s / %s", r.Action, r.Tool)
	}
	ap, err := e.AIApproval(r.Target, engine.MCPScope(r.Session), tool, r.Input)
	if err != nil {
		return err
	}
	if ap == nil {
		return errors.New("没有要确认的改动：参数不对、文件内容没变，或者用到的密码还没填（先用 ask_secret）")
	}
	r.Detail, r.Danger = aiDetail(ap), ap.Danger
	r.AIState, r.AIScope = ap.State, ap.Scope
	return nil
}

// aiPreview ferry mcp 这边先算一遍确认框里的内容（在编程软件里确认时给用户看；交给桌面版后它会重新算）。
// 用到的密码只在桌面版里，这边算不出来时显示参数本身。
func aiPreview(e *engine.Engine, target string, r approve.Request) ([]string, string) {
	if r.Action == "secret" {
		var out []string
		for _, f := range r.Fields {
			out = append(out, "要填："+f.Label)
		}
		return out, ""
	}
	if ap, err := e.AIApproval(target, engine.MCPScope(r.Session), r.Tool, r.Input); err == nil && ap != nil {
		return aiDetail(ap), ap.Danger
	}
	var in map[string]any
	json.Unmarshal(r.Input, &in)
	b, _ := json.MarshalIndent(in, "", "  ")
	return []string{ai.Clip(string(b), 8000)}, ""
}
