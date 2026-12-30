// Package swtpl 软件模板：一种软件怎么装（参数、按服务器系统分的变体、安装步骤）。
//
// 内置模板随 Ferry 发布（builtin/*.yaml），用户自己的模板放在数据目录的 software/templates 下，
// 同 ID 时用户的覆盖内置的。安装时按服务器的系统、架构选出变体，填上参数渲染成 proto.SoftwarePlan 交给 agent 执行。
//
// 字符串里可以用 ${变量}：
//
//	${name} ${dir} ${user} ${version} ${java} ${package} ${host}   内置变量
//	${参数}                    参数的值（bool 为 true / false）
//	${参数?是|否}              bool 参数为 true 时取「是」，否则取「否」
//	${参数+1000}               数字参数加上一个数
//	${random:24}               随机字母数字串；${base64random:48} 再做 base64
package swtpl

import (
	"crypto/rand"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/captain/ferry/internal/proto"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Template 一种软件。
type Template struct {
	ID       string `yaml:"id" json:"id"`
	Name     string `yaml:"name" json:"name"`
	Category string `yaml:"category" json:"category"` // 数据库、缓存、中间件、存储、其他……
	Desc     string `yaml:"desc" json:"desc"`
	Homepage string `yaml:"homepage,omitempty" json:"homepage,omitempty"`
	// Origin 谁写的：ai = AI 助手保存的（安装前界面会提醒看一下步骤）；空 = 内置或用户自己写的
	Origin   string    `yaml:"origin,omitempty" json:"origin,omitempty"`
	Params   []Param   `yaml:"params,omitempty" json:"params"`
	Variants []Variant `yaml:"variants" json:"variants"`
	// Extras 安装时可以补充的配置项（参数没有覆盖到的设置），见 extra.go
	Extras []Extra `yaml:"extras,omitempty" json:"extras,omitempty"`

	Builtin bool   `yaml:"-" json:"builtin"`
	File    string `yaml:"-" json:"file,omitempty"` // 用户模板的文件
	// Overrides 用户模板覆盖了同 ID 的内置模板
	Overrides bool `yaml:"-" json:"overrides,omitempty"`
}

// Param 安装时填的一个参数（界面按它生成表单）。
type Param struct {
	Key     string   `yaml:"key" json:"key"`
	Label   string   `yaml:"label" json:"label"`
	Type    string   `yaml:"type" json:"type"` // text | port | password | account | bool | memory | select | number
	Default string   `yaml:"default,omitempty" json:"default,omitempty"`
	Options []string `yaml:"options,omitempty" json:"options,omitempty"` // select 的选项
	Help    string   `yaml:"help,omitempty" json:"help,omitempty"`
	// Offsets port 参数：还要占用的端口（主端口加上这些数，如 Nacos 的 +1000）
	Offsets []int `yaml:"offsets,omitempty" json:"offsets,omitempty"`
	// Proto port 参数：tcp（默认）| udp | both（TCP 和 UDP 都用）
	Proto string `yaml:"proto,omitempty" json:"proto,omitempty"`
}

// TCP、UDP 端口参数用不用 TCP / UDP。
func (p *Param) TCP() bool { return p.Proto != "udp" }
func (p *Param) UDP() bool { return p.Proto == "udp" || p.Proto == "both" }

// Variant 一种装法：适用的系统与架构、程序从哪来、怎么配置和运行。
type Variant struct {
	Label string   `yaml:"label" json:"label"`                   // 如「官方安装包」「系统软件源」
	OS    []string `yaml:"os,omitempty" json:"os,omitempty"`     // /etc/os-release 的 ID 或 ID_LIKE（rhel、debian……）；空 = 任何 Linux
	Arch  []string `yaml:"arch,omitempty" json:"arch,omitempty"` // amd64 / arm64；空 = 任何
	Note  string   `yaml:"note,omitempty" json:"note,omitempty"` // 给用户看的说明（如需要服务器能访问软件源）
	Java  int      `yaml:"java,omitempty" json:"java,omitempty"` // 需要 Ferry 提供的 JDK
	User  string   `yaml:"user" json:"user"`                     // 默认运行用户

	Package *Package `yaml:"package,omitempty" json:"package,omitempty"` // 上传安装包
	// System 用服务器的软件源装这些包（dnf / yum / apt 自动选）
	System *System `yaml:"system,omitempty" json:"system,omitempty"`

	Files   []File              `yaml:"files,omitempty" json:"files,omitempty"`
	Props   []Props             `yaml:"props,omitempty" json:"props,omitempty"`
	Steps   []Step              `yaml:"steps,omitempty" json:"steps,omitempty"`
	Service Service             `yaml:"service" json:"service"`
	Logs    []string            `yaml:"logs,omitempty" json:"logs,omitempty"` // 软件自己的日志文件（第一个为主日志）
	Notes   []string            `yaml:"notes,omitempty" json:"notes,omitempty"`
	Configs []ConfigFile        `yaml:"configs,omitempty" json:"configs,omitempty"`
	Hosting *proto.NginxHosting `yaml:"hosting,omitempty" json:"hosting,omitempty"`
	// SELinux 开着 SELinux 时给安装目录、端口加的类型（从软件源装的程序受 SELinux 限制），如 {files: redis_var_lib_t, port: redis_port_t}
	SELinux *proto.PlanSELinux `yaml:"selinux,omitempty" json:"selinux,omitempty"`
	// Logrotate logs 里的日志按天轮转（软件自己不轮转日志时写 true）
	Logrotate bool `yaml:"logrotate,omitempty" json:"logrotate,omitempty"`
	// Upgrade 升级（换新版本的安装包）时：keep 是从旧程序目录带到新版本的数据（安装目录下的相对路径）；configs 里的配置自动带上
	Upgrade *Upgrade `yaml:"upgrade,omitempty" json:"upgrade,omitempty"`
}

// Upgrade 升级时的做法。
type Upgrade struct {
	Keep []string `yaml:"keep,omitempty" json:"keep,omitempty"`
}

type ConfigFile struct {
	Label  string `yaml:"label" json:"label"`
	Path   string `yaml:"path" json:"path"`
	Format string `yaml:"format,omitempty" json:"format,omitempty"`
	Apply  string `yaml:"apply,omitempty" json:"apply,omitempty"`
}

// Package 上传到服务器的安装包。
type Package struct {
	URL         string   `yaml:"url,omitempty" json:"url,omitempty"`                 // 下载地址；空 = 只能导入
	File        string   `yaml:"file,omitempty" json:"file,omitempty"`               // 官方文件名（导入时按它认出是哪个模板、哪个版本）
	GitHub      string   `yaml:"github,omitempty" json:"github,omitempty"`           // 最新版本看这个仓库的 releases/latest；下载走 GitHub 加速
	Probe       string   `yaml:"probe,omitempty" json:"probe,omitempty"`             // 最新版本：从 fallback 起把最后一段加 1，试这个地址是否存在
	Fallback    string   `yaml:"fallback,omitempty" json:"fallback,omitempty"`       // 查不到最新版本时用的版本
	Recommended string   `yaml:"recommended,omitempty" json:"recommended,omitempty"` // 安装时优先使用的已验证版本
	Mirrors     []string `yaml:"mirrors,omitempty" json:"mirrors,omitempty"`         // url 下载不到时依次试这些地址
	Size        string   `yaml:"size,omitempty" json:"size,omitempty"`               // 大约多大
	Format      string   `yaml:"format,omitempty" json:"format,omitempty"`           // tar.gz | tar.xz | zip | jar | binary；空 = 按文件名
	Strip       int      `yaml:"strip,omitempty" json:"strip,omitempty"`             // 解压时去掉几层目录
	Into        string   `yaml:"into,omitempty" json:"into,omitempty"`               // 解到安装目录下的哪里（jar / binary 为文件名）
	Check       string   `yaml:"check,omitempty" json:"check,omitempty"`             // 压缩包里必须有的文件（去掉 strip 之后的路径）
	MD5URL      string   `yaml:"md5,omitempty" json:"md5,omitempty"`                 // 校验用的 md5 文件地址
}

// System 用服务器的软件源安装。
type System struct {
	DNF     []string `yaml:"dnf,omitempty" json:"dnf,omitempty"`         // dnf / yum 的包名
	APT     []string `yaml:"apt,omitempty" json:"apt,omitempty"`         // apt 的包名
	Disable []string `yaml:"disable,omitempty" json:"disable,omitempty"` // 装完后停掉并禁用的系统自带服务（Ferry 用自己的服务运行）
	Require string   `yaml:"require,omitempty" json:"require,omitempty"` // 装完后必须有的程序
}

// File 要写的文件。
type File struct {
	Path    string `yaml:"path" json:"path"`
	Content string `yaml:"content" json:"content"`
	Mode    string `yaml:"mode,omitempty" json:"mode,omitempty"` // 默认 0640
	At      string `yaml:"at,omitempty" json:"at,omitempty"`     // install（默认）| ready（就绪后改写）
	If      string `yaml:"if,omitempty" json:"if,omitempty"`     // bool 参数为 true 时才写（!参数 = 为 false 时）
}

// Props 修改配置文件里的项（key=value 或 key value）。
type Props struct {
	File           string            `yaml:"file" json:"file"`
	Sep            string            `yaml:"sep,omitempty" json:"sep,omitempty"` // 默认 =
	Set            map[string]string `yaml:"set" json:"set"`
	VersionPattern string            `yaml:"versionPattern,omitempty" json:"versionPattern,omitempty"` // 只应用于匹配的版本
}

// Step 在服务器上执行的一步（root）。
type Step struct {
	At      string `yaml:"at,omitempty" json:"at,omitempty"` // prepare（默认，交给运行用户之前）| init（交给运行用户之后、启动之前）| ready（启动就绪之后）
	Run     string `yaml:"run,omitempty" json:"run,omitempty"`
	HTTP    *HTTP  `yaml:"http,omitempty" json:"http,omitempty"`
	Timeout int    `yaml:"timeout,omitempty" json:"timeout,omitempty"` // 秒，默认 600
	Error   string `yaml:"error,omitempty" json:"error,omitempty"`     // 失败时告诉用户的话
	Soft    string `yaml:"soft,omitempty" json:"soft,omitempty"`       // 失败不算安装失败，只提示这句话
	If      string `yaml:"if,omitempty" json:"if,omitempty"`
	// Sets 这一步让哪个参数生效（如 password：设置管理员密码）；soft 失败时 Ferry 不把这个值当作可用的交给用户
	Sets string `yaml:"sets,omitempty" json:"sets,omitempty"`
}

// HTTP 就绪后调用的接口（如初始化管理员密码）。
type HTTP struct {
	Post          string            `yaml:"post" json:"post"`
	Form          map[string]string `yaml:"form,omitempty" json:"form,omitempty"`
	Retry         int               `yaml:"retry,omitempty" json:"retry,omitempty"`                 // 重试秒数
	ResponseField string            `yaml:"responseField,omitempty" json:"responseField,omitempty"` // 必须有非空字符串的 JSON 字段
}

// Service 怎么运行（systemd 单元 ferry-<名称>.service）。
type Service struct {
	Exec       string            `yaml:"exec" json:"exec"`
	Workdir    string            `yaml:"workdir,omitempty" json:"workdir,omitempty"`
	Env        map[string]string `yaml:"env,omitempty" json:"env,omitempty"` // 写进只有 root 能读的文件（密码放这里）
	Type       string            `yaml:"type,omitempty" json:"type,omitempty"`
	AllowRoot  bool              `yaml:"allowRoot,omitempty" json:"allowRoot,omitempty"`
	KeepOnFail bool              `yaml:"keepOnFail,omitempty" json:"keepOnFail,omitempty"`
	Ready      Ready             `yaml:"ready" json:"ready"`
}

// Ready 就绪判断：默认等 TCP 端口能连上；mode=process 时仅检测进程稳定存活（无端口/UDP/后台任务服务）；mode=http 时检测本机 HTTP 响应。
type Ready struct {
	Mode    string `yaml:"mode,omitempty" json:"mode,omitempty"`       // tcp（默认）| http | process
	Port    string `yaml:"port,omitempty" json:"port,omitempty"`       // tcp / http 模式需要端口；process 模式可留空
	URL     string `yaml:"url,omitempty" json:"url,omitempty"`         // http 模式的本机检查地址，如 http://127.0.0.1:${port}/health
	Timeout int    `yaml:"timeout,omitempty" json:"timeout,omitempty"` // 秒，默认 180
	Stable  int    `yaml:"stable,omitempty" json:"stable,omitempty"`   // 稳定持续秒数（默认 tcp/http 为 3，process 为 5）
}

//go:embed builtin/*.yaml
var builtinFS embed.FS

var reID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// Parse 解析并检查一个模板。
func Parse(b []byte) (*Template, error) {
	var t Template
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("模板格式不对：%w", err)
	}
	return &t, t.Validate()
}

var paramTypes = map[string]bool{"text": true, "port": true, "password": true, "account": true, "bool": true, "memory": true, "select": true, "number": true}

// Validate 检查模板。
func (t *Template) Validate() error {
	if !reID.MatchString(t.ID) {
		return fmt.Errorf("模板 id 只能用小写字母、数字、横线，以字母开头：%q", t.ID)
	}
	if t.Name == "" {
		return fmt.Errorf("模板 %s 缺少 name", t.ID)
	}
	keys := map[string]bool{}
	for _, p := range t.Params {
		if !regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`).MatchString(p.Key) {
			return fmt.Errorf("模板 %s：参数名无效 %q", t.ID, p.Key)
		}
		if builtinVars[p.Key] {
			return fmt.Errorf("模板 %s：参数名 %s 和内置变量重名", t.ID, p.Key)
		}
		if !paramTypes[p.Type] {
			return fmt.Errorf("模板 %s：参数 %s 的类型 %q 不认识（text、port、password、account、bool、memory、select、number）", t.ID, p.Key, p.Type)
		}
		switch p.Proto {
		case "", "tcp", "udp", "both":
			if p.Proto != "" && p.Type != "port" {
				return fmt.Errorf("模板 %s：参数 %s 不是 port，不能写 proto", t.ID, p.Key)
			}
		default:
			return fmt.Errorf("模板 %s：参数 %s 的 proto 只能是 tcp、udp、both", t.ID, p.Key)
		}
		keys[p.Key] = true
	}
	if len(t.Variants) == 0 {
		return fmt.Errorf("模板 %s 没有 variants", t.ID)
	}
	for i, v := range t.Variants {
		where := fmt.Sprintf("模板 %s 的第 %d 种装法", t.ID, i+1)
		if v.Package == nil && v.System == nil {
			return fmt.Errorf("%s：要写 package（上传安装包）或 system（系统软件源）", where)
		}
		exec := strings.Fields(v.Service.Exec)
		switch v.Service.Type {
		case "", "simple", "forking":
		default:
			return fmt.Errorf("%s：service.type 只能是 simple 或 forking", where)
		}
		readyMode := v.Service.Ready.Mode
		switch readyMode {
		case "", "tcp", "http", "process":
		default:
			return fmt.Errorf("%s：service.ready.mode 只能是 tcp、http 或 process", where)
		}
		needPort := readyMode != "process"
		if len(exec) == 0 || (needPort && v.Service.Ready.Port == "") {
			return fmt.Errorf("%s：缺少 service.exec 或 service.ready.port", where)
		}
		if readyMode == "http" && strings.TrimSpace(v.Service.Ready.URL) == "" {
			return fmt.Errorf("%s：service.ready.mode 为 http 时需要填写 service.ready.url", where)
		}
		if strings.HasSuffix(strings.Trim(exec[0], "'\""), "/") {
			return fmt.Errorf("%s：service.exec 必须指向程序文件", where)
		}
		if v.User == "" || (v.User == "root" && !v.Service.AllowRoot) {
			return fmt.Errorf("%s：user 要写一个非 root 的运行用户", where)
		}
		if !v.Service.AllowRoot && hasPrivilegedExecPrefix(v.Service.Exec) {
			return fmt.Errorf("%s：service.exec 不能使用 systemd 特权前缀（+、!、!!），除非显式声明 service.allowRoot: true", where)
		}
		for _, c := range v.Configs {
			if c.Path == "" || (c.Apply != "" && c.Apply != "reload" && c.Apply != "restart") {
				return fmt.Errorf("%s：configs 需要 path，apply 只能是 reload 或 restart", where)
			}
		}
		if se := v.SELinux; se != nil {
			for _, x := range []string{se.Files, se.Port, se.Exec} {
				if x != "" && !regexp.MustCompile(`^[a-z][a-z0-9_]*_t$`).MatchString(x) {
					return fmt.Errorf("%s：selinux 的类型要写成 xxx_t：%q", where, x)
				}
			}
		}
		if v.Hosting != nil && t.ID != "nginx" {
			return fmt.Errorf("%s：hosting 只用于 nginx 模板", where)
		}
		if p := v.Package; p != nil {
			switch p.Format {
			case "", "tar.gz", "tar.xz", "tar.bz2", "tar.zst", "tar", "zip", "jar", "binary", "rpm", "deb":
			default:
				return fmt.Errorf("%s：package.format 只能是 tar.gz、tar.xz、tar.bz2、tar.zst、tar、zip、jar、binary、rpm、deb", where)
			}
			if p.Strip < 0 || p.Strip > maxPackageStrip {
				return fmt.Errorf("%s：package.strip 必须是 0～%d 的整数：%d", where, maxPackageStrip, p.Strip)
			}
		}
		for _, s := range v.Steps {
			if (s.Run == "") == (s.HTTP == nil) {
				return fmt.Errorf("%s：每一步要写 run 或 http 其中之一", where)
			}
			switch s.At {
			case "", "prepare", "init", "ready":
			default:
				return fmt.Errorf("%s：步骤的 at 只能是 prepare、init、ready", where)
			}
			if s.Sets != "" && !keys[s.Sets] {
				return fmt.Errorf("%s：步骤的 sets 要写参数名，没有参数 %s", where, s.Sets)
			}
		}
		for _, p := range v.Props {
			if _, err := regexp.Compile(p.VersionPattern); err != nil {
				return fmt.Errorf("%s：props.versionPattern 无效：%w", where, err)
			}
		}
		// 用到的变量都要有；随机串不能太长（AI 写错成很大的数时会一下子用掉大量内存）
		var unknown, badRandom []string
		walk(&v, func(s string) {
			scanExprs(s, func(name string) {
				if !keys[name] && !builtinVars[name] {
					unknown = append(unknown, name)
				}
			}, func(raw, ns string) {
				if n, err := strconv.Atoi(ns); err != nil || n < 1 || n > maxRandom {
					badRandom = append(badRandom, raw)
				}
			})
		})
		walkConds(&v, func(cond string) {
			name, ok := condVar(cond)
			if !ok {
				return
			}
			if name == "" {
				unknown = append(unknown, strings.TrimSpace(cond))
				return
			}
			if !keys[name] && !builtinVars[name] {
				unknown = append(unknown, name)
			}
		})
		if len(badRandom) > 0 {
			return fmt.Errorf("%s：随机串 %s 的长度要写 1～%d", where, strings.Join(dedupe(badRandom), "、"), maxRandom)
		}
		if len(unknown) > 0 {
			return fmt.Errorf("%s：用到了没有定义的变量 %s", where, strings.Join(dedupe(unknown), "、"))
		}
	}
	return t.validateExtras(keys)
}

// maxRandom ${random:N} 最长多少。
const maxRandom = 1024

// maxPackageStrip package.strip 允许的最大剥离目录层数。
const maxPackageStrip = 16

// hasPrivilegedExecPrefix 检查 systemd ExecStart 首个可执行项前是否带有提权前缀（+、!、!!），
// 包括与其它 systemd 前缀（-、@、:）组合或外层加引号的写法。
func hasPrivilegedExecPrefix(exec string) bool {
	s := strings.TrimSpace(exec)
	if s == "" {
		return false
	}
	scan := func(str string) bool {
		for i := 0; i < len(str); i++ {
			switch str[i] {
			case '+', '!':
				return true
			case '-', '@', ':':
				continue
			default:
				return false
			}
		}
		return false
	}
	if scan(s) {
		return true
	}
	if toks := strings.Fields(s); len(toks) > 0 {
		if scan(strings.Trim(toks[0], "'\"")) {
			return true
		}
	}
	return false
}

var builtinVars = map[string]bool{"name": true, "dir": true, "user": true, "version": true, "java": true, "package": true, "host": true, "random": true, "base64random": true}

// ---------------------------------------------------------------- 加载

// Builtin 内置模板。
func Builtin() []*Template {
	ents, _ := builtinFS.ReadDir("builtin")
	var out []*Template
	for _, e := range ents {
		b, _ := builtinFS.ReadFile("builtin/" + e.Name())
		t, err := Parse(b)
		if err != nil {
			panic(fmt.Sprintf("内置模板 %s：%v", e.Name(), err)) // 测试会发现
		}
		t.Builtin = true
		out = append(out, t)
	}
	return out
}

// BuiltinSource 内置模板的原文（「复制为我的模板」用）。
func BuiltinSource(id string) ([]byte, error) {
	if !reID.MatchString(id) {
		return nil, fmt.Errorf("模板 ID 不合法：%q", id)
	}
	b, err := builtinFS.ReadFile("builtin/" + id + ".yaml")
	if err != nil {
		return nil, fmt.Errorf("没有内置模板 %s", id)
	}
	return b, nil
}

func templateFilePriority(fileName, id string) int {
	switch {
	case fileName == id+".yaml":
		return 3
	case fileName == id+".yml":
		return 2
	case strings.HasSuffix(fileName, ".yaml"):
		return 1
	default:
		return 0
	}
}

// All 内置 + 用户目录里的模板（同 ID 用户的优先；用户目录内 .yaml 优先于 .yml）；读不了的用户模板放在 errs 里。
func All(userDir string) (list []*Template, errs []error) {
	byID := map[string]*Template{}
	builtinIDs := map[string]bool{}
	for _, t := range Builtin() {
		byID[t.ID] = t
		builtinIDs[t.ID] = true
	}
	ents, _ := os.ReadDir(userDir)
	for _, e := range ents {
		if e.IsDir() || !(strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml")) {
			continue
		}
		p := filepath.Join(userDir, e.Name())
		b, err := os.ReadFile(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		t, err := Parse(b)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s：%w", e.Name(), err))
			continue
		}
		t.File = p
		if builtinIDs[t.ID] {
			t.Overrides = true
		}
		if old, ok := byID[t.ID]; ok && !old.Builtin {
			if templateFilePriority(e.Name(), t.ID) > templateFilePriority(filepath.Base(old.File), t.ID) {
				byID[t.ID] = t
			}
			continue
		}
		byID[t.ID] = t
	}
	for _, t := range byID {
		list = append(list, t)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Category != list[j].Category {
			return catOrder(list[i].Category) < catOrder(list[j].Category)
		}
		return list[i].ID < list[j].ID
	})
	return list, errs
}

var categories = []string{"数据库", "缓存", "中间件", "存储", "Web 服务器", "工具", "其他", "自定义"}

func catOrder(c string) int {
	for i, x := range categories {
		if x == c {
			return i
		}
	}
	return len(categories)
}

// Find 按 ID 找模板。
func Find(userDir, id string) (*Template, error) {
	list, _ := All(userDir)
	for _, t := range list {
		if t.ID == id {
			return t, nil
		}
	}
	return nil, fmt.Errorf("没有模板 %q", id)
}

// Save 把模板存进用户目录（文件名 <id>.yaml），并清理同 ID 残留的 <id>.yml。
func Save(userDir string, content []byte) (*Template, error) {
	t, err := Parse(content)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		return nil, err
	}
	p := filepath.Join(userDir, t.ID+".yaml")
	if err := os.WriteFile(p, content, 0o644); err != nil {
		return nil, err
	}
	legacy := filepath.Join(userDir, t.ID+".yml")
	if err := os.Remove(legacy); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("已写入 %s，但清理旧文件 %s 失败：%w", filepath.Base(p), filepath.Base(legacy), err)
	}
	t.File = p
	return t, nil
}

// Delete 删除用户模板（内置的删不了）；若 .yaml 与 .yml 并存则一并删除。
func Delete(userDir, id string) error {
	if !reID.MatchString(id) {
		return fmt.Errorf("模板 ID 不合法：%q", id)
	}
	removed := false
	var removeErr error
	for _, ext := range []string{".yaml", ".yml"} {
		p := filepath.Join(userDir, id+ext)
		if err := os.Remove(p); err == nil {
			removed = true
		} else if !os.IsNotExist(err) && removeErr == nil {
			removeErr = err
		}
	}
	if removeErr != nil {
		return removeErr
	}
	if !removed {
		return fmt.Errorf("没有自己的模板 %s（内置模板不能删除）", id)
	}
	return nil
}

// ---------------------------------------------------------------- 选变体

// OS 服务器的系统（/etc/os-release）。
type OS struct {
	ID      string   `json:"id"`      // rocky、ubuntu……
	Like    []string `json:"like"`    // ID_LIKE：rhel centos fedora / debian
	Version string   `json:"version"` // VERSION_ID
	Pretty  string   `json:"pretty"`
}

// Fits 变体能不能用在这台服务器上；不能时返回原因。
func (v *Variant) Fits(os OS, arch string) (bool, string) {
	if len(v.Arch) > 0 && !contains(v.Arch, arch) {
		return false, "不支持 " + arch + " 架构"
	}
	if len(v.OS) > 0 {
		ok := contains(v.OS, os.ID)
		for _, l := range os.Like {
			ok = ok || contains(v.OS, l)
		}
		if !ok {
			name := os.Pretty
			if name == "" {
				name = os.ID
			}
			return false, "只适用于 " + strings.Join(v.OS, "、") + " 系列，这台服务器是 " + name
		}
	}
	return true, ""
}

// Pick 适合这台服务器的第一种装法；want ≥ 0 时用指定的（也要适合）。
func (t *Template) Pick(os OS, arch string, want int) (int, error) {
	if want >= 0 {
		if want >= len(t.Variants) {
			return -1, fmt.Errorf("%s 没有第 %d 种装法", t.Name, want+1)
		}
		if ok, why := t.Variants[want].Fits(os, arch); !ok {
			return -1, fmt.Errorf("%s 的「%s」%s", t.Name, t.Variants[want].Label, why)
		}
		return want, nil
	}
	var whys []string
	for i := range t.Variants {
		if ok, why := t.Variants[i].Fits(os, arch); ok {
			return i, nil
		} else {
			whys = append(whys, t.Variants[i].Label+"："+why)
		}
	}
	return -1, fmt.Errorf("%s 没有适合这台服务器的装法（%s）", t.Name, strings.Join(whys, "；"))
}

// ---------------------------------------------------------------- 渲染

// Vars 渲染用的变量。
type Vars map[string]string

// varNames 字符串里用到的变量名（与 Expand 同源的配对花括号解析，完整提取嵌套三元的外层条件与分支变量）。
func varNames(s string) []string {
	var out []string
	scanExprs(s, func(name string) {
		out = append(out, name)
	}, nil)
	return out
}

func scanExprs(s string, onVar func(string), onRandom func(raw, nStr string)) {
	scanExprsDepth(s, onVar, onRandom, 0)
}

func scanExprsDepth(s string, onVar func(string), onRandom func(raw, nStr string), depth int) {
	if depth > maxExpandDepth {
		return
	}
	for i := 0; i < len(s); {
		if i+2 < len(s) && s[i] == '$' && s[i+1] == '$' && s[i+2] == '{' {
			i += 3
			continue
		}
		if i+1 < len(s) && s[i] == '$' && s[i+1] == '{' {
			end := findBalancedBrace(s, i+2)
			if end < 0 {
				i += 2
				continue
			}
			e := s[i+2 : end]
			raw := s[i : end+1]
			scanOneExpr(e, raw, onVar, onRandom, depth+1)
			i = end + 1
			continue
		}
		next := strings.IndexByte(s[i+1:], '$')
		if next < 0 {
			return
		}
		i += 1 + next
	}
}

func scanOneExpr(e, raw string, onVar func(string), onRandom func(raw, nStr string), depth int) {
	if strings.HasPrefix(e, "random:") || strings.HasPrefix(e, "base64random:") {
		if onRandom != nil {
			_, ns, _ := strings.Cut(e, ":")
			onRandom(raw, ns)
		}
		return
	}
	if i := indexTopLevel(e, '?'); i >= 0 {
		if onVar != nil {
			onVar(strings.TrimSpace(e[:i]))
		}
		rest := e[i+1:]
		if pipe := indexTopLevel(rest, '|'); pipe >= 0 {
			scanExprsDepth(rest[:pipe], onVar, onRandom, depth)
			scanExprsDepth(rest[pipe+1:], onVar, onRandom, depth)
		} else {
			scanExprsDepth(rest, onVar, onRandom, depth)
		}
		return
	}
	if i := indexTopLevel(e, '+'); i >= 0 {
		if onVar != nil {
			onVar(strings.TrimSpace(e[:i]))
		}
		return
	}
	if onVar != nil {
		onVar(strings.TrimSpace(e))
	}
}

// Truthy bool 参数的值算不算「是」。
func Truthy(v string) bool { return v == "true" || v == "1" || v == "yes" }

// Expand 把 ${…} 换成值。支持嵌套三元（${public?…${password}…|}）与 $${…} 字面量转义，
// 代入的变量值本身不再二次展开，避免含 ${...} 或 | / } 的合法密码被破坏。
func (vs Vars) Expand(s string) (string, error) {
	var b strings.Builder
	if err := vs.expandInto(&b, s, 0); err != nil {
		return "", err
	}
	return b.String(), nil
}

// maxExpanded 一个字符串展开后最长多少：防止模板与变量组合展开后耗尽内存。
const maxExpanded = 4 << 20

const maxExpandDepth = 16

func (vs Vars) expandInto(b *strings.Builder, s string, depth int) error {
	if depth > maxExpandDepth {
		return fmt.Errorf("模板表达式嵌套过深（超过 %d 层）", maxExpandDepth)
	}
	appendChunk := func(chunk string) error {
		if b.Len()+len(chunk) > maxExpanded {
			return fmt.Errorf("展开变量后太长（超过 %d MB，是不是模板或参数重复展开过大？）", maxExpanded>>20)
		}
		b.WriteString(chunk)
		return nil
	}
	for i := 0; i < len(s); {
		if i+2 < len(s) && s[i] == '$' && s[i+1] == '$' && s[i+2] == '{' {
			if err := appendChunk("${"); err != nil {
				return err
			}
			i += 3
			continue
		}
		if i+1 < len(s) && s[i] == '$' && s[i+1] == '{' {
			end := findBalancedBrace(s, i+2)
			if end < 0 {
				if err := appendChunk(s[i : i+2]); err != nil {
					return err
				}
				i += 2
				continue
			}
			expr := s[i+2 : end]
			if err := vs.evalExprInto(b, expr, s[i:end+1], depth+1); err != nil {
				return err
			}
			i = end + 1
			continue
		}
		// 批量拷贝到下一个 '$' 之前，保持线性开销
		next := strings.IndexByte(s[i+1:], '$')
		if next < 0 {
			return appendChunk(s[i:])
		}
		if err := appendChunk(s[i : i+1+next]); err != nil {
			return err
		}
		i += 1 + next
	}
	return nil
}

// findBalancedBrace 从 start（紧跟在 "${" 之后）扫描到配对的 '}'，正确配对嵌套的 "${...}" 与转义 "$${...}"。
func findBalancedBrace(s string, start int) int {
	depth := 1
	for i := start; i < len(s); i++ {
		if s[i] == '$' && i+2 < len(s) && s[i+1] == '$' && s[i+2] == '{' {
			depth++
			i += 2
			continue
		}
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			depth++
			i++
			continue
		}
		if s[i] == '}' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// indexTopLevel 在嵌套深度为 0 时查找目标分隔符（忽略嵌套 ${...} 与转义 $${...} 内部的字符）。
func indexTopLevel(s string, target byte) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '$' && i+2 < len(s) && s[i+1] == '$' && s[i+2] == '{' {
			depth++
			i += 2
			continue
		}
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			depth++
			i++
			continue
		}
		if s[i] == '}' && depth > 0 {
			depth--
			continue
		}
		if depth == 0 && s[i] == target {
			return i
		}
	}
	return -1
}

func (vs Vars) evalExprInto(b *strings.Builder, e, raw string, depth int) error {
	appendVal := func(v string) error {
		if b.Len()+len(v) > maxExpanded {
			return fmt.Errorf("展开变量后太长（超过 %d MB，是不是模板或参数重复展开过大？）", maxExpanded>>20)
		}
		b.WriteString(v)
		return nil
	}
	if strings.HasPrefix(e, "random:") || strings.HasPrefix(e, "base64random:") {
		_, ns, _ := strings.Cut(e, ":")
		n, err1 := strconv.Atoi(ns)
		if err1 != nil || n < 1 || n > maxRandom {
			return fmt.Errorf("%s：长度要写 1～%d", raw, maxRandom)
		}
		if strings.HasPrefix(e, "base64") {
			return appendVal(base64.StdEncoding.EncodeToString([]byte(RandomString(n))))
		}
		return appendVal(RandomString(n))
	}
	if i := indexTopLevel(e, '?'); i >= 0 {
		cond := strings.TrimSpace(e[:i])
		rest := e[i+1:]
		yes, no := rest, ""
		if pipe := indexTopLevel(rest, '|'); pipe >= 0 {
			yes, no = rest[:pipe], rest[pipe+1:]
		}
		v, ok := vs[cond]
		if !ok {
			return fmt.Errorf("没有变量 %s", raw)
		}
		if Truthy(v) {
			return vs.expandInto(b, yes, depth)
		}
		return vs.expandInto(b, no, depth)
	}
	if i := indexTopLevel(e, '+'); i >= 0 {
		name := strings.TrimSpace(e[:i])
		val, ok := vs[name]
		if !ok {
			return fmt.Errorf("没有变量 %s", raw)
		}
		a, err1 := strconv.Atoi(val)
		bVal, err2 := strconv.Atoi(strings.TrimSpace(e[i+1:]))
		if err1 != nil || err2 != nil {
			return fmt.Errorf("%s 不是数字", raw)
		}
		return appendVal(strconv.Itoa(a + bVal))
	}
	v, ok := vs[strings.TrimSpace(e)]
	if !ok {
		return fmt.Errorf("没有变量 %s", raw)
	}
	// 直接写入变量字面值，不做二次展开。
	return appendVal(v)
}

// condVar 解析 File.If / Step.If 中的条件变量名（支持 "flag" 与 "!flag"）；空条件返回 ok=false。
func condVar(c string) (string, bool) {
	c = strings.TrimSpace(c)
	if c == "" {
		return "", false
	}
	if n, neg := strings.CutPrefix(c, "!"); neg {
		return strings.TrimSpace(n), true
	}
	return c, true
}

// Cond if 条件：参数名（为 true 时）或 !参数名（为 false 时）；空 = 总是。
func (vs Vars) Cond(c string) bool {
	name, ok := condVar(c)
	if !ok {
		return true
	}
	if strings.HasPrefix(strings.TrimSpace(c), "!") {
		return !Truthy(vs[name])
	}
	return Truthy(vs[name])
}

// RandomString 随机字母数字串（避开容易看错的 0O1lI）。
func RandomString(n int) string {
	const chars = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789"
	b := make([]byte, n)
	for i := range b {
		k, _ := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		b[i] = chars[k.Int64()]
	}
	return string(b)
}

// walk 对变体里每个会渲染的字符串调用 fn。
func walk(v *Variant, fn func(string)) {
	if p := v.Package; p != nil {
		for _, s := range append([]string{p.URL, p.File, p.Into, p.Check, p.Probe, p.MD5URL}, p.Mirrors...) {
			fn(s)
		}
	}
	for _, f := range v.Files {
		fn(f.Path)
		fn(f.Content)
	}
	for _, p := range v.Props {
		fn(p.File)
		for _, val := range p.Set {
			fn(val)
		}
	}
	for _, s := range v.Steps {
		fn(s.Run)
		if s.HTTP != nil {
			fn(s.HTTP.Post)
			for _, val := range s.HTTP.Form {
				fn(val)
			}
		}
	}
	fn(v.Service.Exec)
	fn(v.Service.Workdir)
	fn(v.Service.Ready.Port)
	fn(v.Service.Ready.URL)
	for _, val := range v.Service.Env {
		fn(val)
	}
	for _, s := range append(append([]string{}, v.Logs...), v.Notes...) {
		fn(s)
	}
	for _, c := range v.Configs {
		fn(c.Path)
	}
	if h := v.Hosting; h != nil {
		fn(h.Binary)
		fn(h.Config)
		fn(h.Prefix)
		fn(h.Sites)
	}
	if v.System != nil {
		fn(v.System.Require)
	}
}

// walkConds 对变体里每个 File.If / Step.If 条件表达式调用 fn。
func walkConds(v *Variant, fn func(string)) {
	for _, f := range v.Files {
		fn(f.If)
	}
	for _, s := range v.Steps {
		fn(s.If)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// MatchFile 文件名是不是这个安装包（官方文件名）；是的话返回其中的版本。
func (p *Package) MatchFile(name string) (version string, ok bool) {
	if p == nil || p.File == "" {
		return "", false
	}
	parts := strings.Split(p.File, "${version}")
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	re, err := regexp.Compile("^" + strings.Join(parts, `([0-9A-Za-z][0-9A-Za-z._+-]*?)`) + "$")
	if err != nil {
		return "", false
	}
	m := re.FindStringSubmatch(name)
	if m == nil {
		return "", false
	}
	if len(m) > 1 {
		version = m[1]
	}
	return version, true
}

// FormatOf 安装包的格式：写了 format 用它，否则按文件名。
func FormatOf(format, file string) string {
	if format != "" {
		return format
	}
	switch f := strings.ToLower(file); {
	case strings.HasSuffix(f, ".tar.gz"), strings.HasSuffix(f, ".tgz"):
		return "tar.gz"
	case strings.HasSuffix(f, ".tar.xz"), strings.HasSuffix(f, ".txz"):
		return "tar.xz"
	case strings.HasSuffix(f, ".tar.bz2"), strings.HasSuffix(f, ".tbz2"), strings.HasSuffix(f, ".tbz"):
		return "tar.bz2"
	case strings.HasSuffix(f, ".tar.zst"), strings.HasSuffix(f, ".tzst"):
		return "tar.zst"
	case strings.HasSuffix(f, ".tar"):
		return "tar"
	case strings.HasSuffix(f, ".zip"):
		return "zip"
	case strings.HasSuffix(f, ".jar"), strings.HasSuffix(f, ".war"):
		return "jar"
	case strings.HasSuffix(f, ".rpm"):
		return "rpm"
	case strings.HasSuffix(f, ".deb"):
		return "deb"
	}
	return "binary"
}

// IsArchiveFormat 判断是否为压缩包归档格式。
func IsArchiveFormat(format string) bool {
	switch format {
	case "tar.gz", "tar.xz", "tar.bz2", "tar.zst", "tar", "zip":
		return true
	}
	return false
}

// ErrNoPackage 变体要上传安装包，但没有下载地址，本机库里也没有。
var ErrNoPackage = errors.New("需要先导入安装包")
