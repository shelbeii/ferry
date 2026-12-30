package agent

import (
	"archive/tar"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
	"github.com/klauspost/compress/zstd"
)

// Ferry 安装的软件（swinstall / swcontrol / swremove / swlogs）。
// 引擎按模板渲染好安装计划（proto.SoftwarePlan），agent 照着做，不需要认识具体软件：
//
//	<ferryDir>/software/<名称>.json      记录：模板、版本、安装目录、单元、端口、日志
//	<ferryDir>/software/env/<名称>.env   只有 root 能读写的环境变量（目录 0700、文件 0600，脱离运行用户可写目录）
//	<ferryDir>/software/.lock            安装 / 卸载互斥
//	<安装目录>/                           程序、配置、数据、日志（归运行用户）
//	/etc/systemd/system/ferry-<名称>.service
//
// 安装顺序：软件源装包 → 运行用户、安装目录 → 解开安装包 → 写文件、改配置 → prepare 步骤
// → 交给运行用户 → init 步骤 → 系统服务启动、等端口 → 就绪后的文件与步骤 → 写记录。中途失败全部撤销。

var (
	reInstName  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	reUserName  = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	reSwVersion = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,40}$`)
	rePkgName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	reEnvKey    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reUnitName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@._-]*\.service$`)
	reAccount   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{2,31}$`)
)

func (a *Agent) swDir() string                { return filepath.Join(a.ferryDir(), "software") }
func (a *Agent) swEnvDir() string             { return filepath.Join(a.swDir(), "env") }
func (a *Agent) swEnvPath(name string) string { return filepath.Join(a.swEnvDir(), name+".env") }
func (a *Agent) swLock() string               { return filepath.Join(a.swDir(), ".lock") }
func (a *Agent) instFile(name string) string  { return filepath.Join(a.swDir(), name+".json") }

// ferryUnitFile 单元文件是 Ferry 生成的（卸载时只删这种）。
func (a *Agent) ferryUnitFile(unit string) bool {
	b, err := os.ReadFile(a.unitPath(unit))
	return err == nil && strings.HasPrefix(string(b), ManagedMarker)
}

func swUnit(name string) string   { return "ferry-" + name + ".service" }
func swEnvFile(dir string) string { return filepath.Join(dir, "ferry.env") } // 旧版安装目录内环境变量路径（用于只读兼容与自动迁移）

// instances Ferry 在这台服务器上装的软件。
func (a *Agent) instances() []proto.SoftwareInstance {
	ents, _ := os.ReadDir(a.swDir())
	var out []proto.SoftwareInstance
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !reInstName.MatchString(name) {
			continue
		}
		if in, err := a.loadInstance(name); err == nil {
			out = append(out, *in)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (a *Agent) loadInstance(name string) (*proto.SoftwareInstance, error) {
	if a.instanceLookup != nil {
		return a.instanceLookup(name)
	}
	if !reInstName.MatchString(name) {
		return nil, fmt.Errorf("名称无效：%q", name)
	}
	b, err := os.ReadFile(a.instFile(name))
	if err != nil {
		return nil, fmt.Errorf("服务器上没有 Ferry 安装的 %s", name)
	}
	var in proto.SoftwareInstance
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, fmt.Errorf("%s 的记录已损坏：%v", name, err)
	}
	if in.Name != name || in.Unit != swUnit(name) || validInstallDir(in.Dir) != nil {
		return nil, fmt.Errorf("%s 的记录无效", name)
	}
	return &in, nil
}

// 安装目录不能是这些目录本身，也不能放在 systemDirs 下面
var (
	topDirs    = []string{"/opt", "/data", "/home", "/srv", "/var", "/var/lib", "/usr/local", "/mnt", "/www"}
	systemDirs = []string{"/proc", "/sys", "/dev", "/etc", "/boot", "/bin", "/sbin", "/lib", "/lib64", "/usr", "/run", "/tmp", "/var/tmp", "/root"}
)

// validInstallDir 安装目录：绝对路径、每一级都是安全的名字、至少两级、不在系统目录下。
func validInstallDir(dir string) error {
	if !strings.HasPrefix(dir, "/") || path.Clean(dir) != dir {
		return fmt.Errorf("安装目录要写绝对路径：%q", dir)
	}
	parts := strings.Split(strings.Trim(dir, "/"), "/")
	if len(parts) < 2 {
		return fmt.Errorf("安装目录 %s 太浅：请写到具体的目录，如 /opt/ferry-software/nacos-3.2.4", dir)
	}
	for _, p := range parts {
		if !reSafe.MatchString(p) {
			return fmt.Errorf("安装目录里只能用字母、数字、点、下划线、横线：%q", dir)
		}
	}
	for _, t := range topDirs {
		if dir == t {
			return fmt.Errorf("安装目录不能是 %s 本身：请写到它下面的目录", dir)
		}
	}
	for _, s := range systemDirs {
		if dir == s || strings.HasPrefix(dir, s+"/") && !strings.HasPrefix(dir, "/usr/local/") {
			return fmt.Errorf("安装目录不能放在系统目录 %s 下", s)
		}
	}
	return nil
}

// maxPackageStrip 安装包解压允许的最大剥离目录层数。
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
	if toks := strings.Fields(s); len(toks) > 0 && scan(strings.Trim(toks[0], "'\"")) {
		return true
	}
	if toks := sdSplit(s); len(toks) > 0 && scan(strings.Trim(toks[0], "'\"")) {
		return true
	}
	return false
}

// inDir 路径在安装目录下（写文件、改配置只能在这里）。
func inDir(dir, p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p) == p && strings.HasPrefix(p, dir+"/")
}

func validatePlan(pl *proto.SoftwarePlan) error {
	switch {
	case pl == nil:
		return errors.New("缺少安装计划")
	case !reInstName.MatchString(pl.Name):
		return fmt.Errorf("名称只能用小写字母、数字、横线，以字母开头：%q", pl.Name)
	case pl.Version != "" && !reSwVersion.MatchString(pl.Version):
		return fmt.Errorf("版本无效：%q", pl.Version)
	case !reUserName.MatchString(pl.User) || (pl.User == "root" && !pl.AllowRoot):
		return fmt.Errorf("运行用户无效（不能是 root）：%q", pl.User)
	case pl.Account != "" && !reAccount.MatchString(pl.Account):
		return fmt.Errorf("账号无效：%q", pl.Account)
	case pl.Exec == "" || hasControlChar(pl.Exec):
		return errors.New("启动命令无效")
	case hasControlChar(pl.Title):
		return errors.New("软件标题不能包含换行或控制字符")
	case pl.Workdir != "" && (hasControlChar(pl.Workdir) || !strings.HasPrefix(pl.Workdir, "/") || path.Clean(pl.Workdir) != pl.Workdir || (pl.System == nil && filepath.Clean(pl.Workdir) != filepath.Clean(pl.Dir) && !hostingPathWithin(pl.Dir, pl.Workdir))):
		return fmt.Errorf("工作目录无效：%q", pl.Workdir)
	case pl.ServiceType != "" && pl.ServiceType != "simple" && pl.ServiceType != "forking":
		return fmt.Errorf("服务类型无效：%q", pl.ServiceType)
	case pl.ReadyMode != "" && pl.ReadyMode != "tcp" && pl.ReadyMode != "http" && pl.ReadyMode != "process":
		return fmt.Errorf("就绪检查模式无效：%q", pl.ReadyMode)
	case pl.ReadyMode != "process" && (pl.ReadyPort < 1 || pl.ReadyPort > 65535):
		return fmt.Errorf("端口无效：%d", pl.ReadyPort)
	case pl.ReadyMode == "http" && strings.TrimSpace(pl.ReadyURL) == "":
		return errors.New("HTTP 就绪检查缺少检查地址")
	case pl.Package == nil && pl.System == nil:
		return errors.New("没有安装包，也没有要从软件源装的包")
	}
	if pl.ReadyMode == "http" {
		if _, err := stepURL(pl.ReadyURL); err != nil {
			return fmt.Errorf("HTTP 就绪检查地址无效：%w", err)
		}
	}
	if err := validInstallDir(pl.Dir); err != nil {
		return err
	}
	if !pl.AllowRoot && hasPrivilegedExecPrefix(pl.Exec) {
		return errors.New("启动命令不能使用 systemd 特权前缀（+、!、!!），除非显式允许 root 运行")
	}
	if execPath := commandExecutable(sdSplit(pl.Exec)); execPath == "" || strings.HasSuffix(execPath, "/") {
		return errors.New("启动命令必须指向程序文件")
	}
	for _, r := range pl.Reach {
		if err := validInstallDir(r); err != nil {
			return err
		}
	}
	for _, list := range [][]int{pl.Ports, pl.UDPPorts} {
		seen := map[int]bool{}
		for _, p := range list {
			if p < 1 || p > 65535 {
				return fmt.Errorf("端口无效：%d", p)
			}
			if seen[p] {
				return fmt.Errorf("端口 %d 重复", p)
			}
			seen[p] = true
		}
	}
	if pk := pl.Package; pk != nil {
		if !reSafe.MatchString(pk.File) || !zipx.IsSHA256(pk.SHA256) {
			return errors.New("安装包信息无效")
		}
		switch pk.Format {
		case "tar.gz", "tar.xz", "tar.bz2", "tar.zst", "tar", "zip", "jar", "binary", "rpm", "deb":
		default:
			return fmt.Errorf("安装包格式 %q 不认识", pk.Format)
		}
		if pk.Strip < 0 || pk.Strip > maxPackageStrip {
			return fmt.Errorf("安装包剥离层数必须是 0～%d 的整数：%d", maxPackageStrip, pk.Strip)
		}
		if pk.Into != "" && !inDir(pl.Dir, pl.Dir+"/"+pk.Into) {
			return fmt.Errorf("安装包要放的位置无效：%q", pk.Into)
		}
	}
	if s := pl.System; s != nil {
		if s.Bundle != "" && ((s.Bundle != "rpm" && s.Bundle != "deb") || pl.Package == nil || pl.Package.Format != "zip") {
			return errors.New("离线系统软件包必须是 RPM 或 DEB 的 ZIP 文件")
		}
		if s.Single != "" && ((s.Single != "rpm" && s.Single != "deb") || pl.Package == nil || pl.Package.Format != s.Single) {
			return errors.New("单个离线系统软件包必须是有效的 RPM 或 DEB 文件")
		}
		if err := validatePackageNames(s.DNF, s.APT); err != nil {
			return err
		}
		for _, u := range s.Disable {
			if !reUnitName.MatchString(u) {
				return fmt.Errorf("服务名无效：%q", u)
			}
		}
	}
	for _, f := range pl.Files {
		if !inDir(pl.Dir, f.Path) {
			return fmt.Errorf("文件只能写在安装目录下：%s", f.Path)
		}
	}
	for _, p := range pl.Props {
		if !inDir(pl.Dir, p.File) {
			return fmt.Errorf("只能改安装目录下的配置：%s", p.File)
		}
	}
	for _, c := range pl.Configs {
		if !inDir(pl.Dir, c.Path) {
			return fmt.Errorf("软件配置必须在安装目录内：%s", c.Path)
		}
		if c.Apply != "" && c.Apply != "restart" && c.Apply != "reload" {
			return fmt.Errorf("无效的配置生效方式：%s", c.Apply)
		}
	}
	if h := pl.Hosting; h != nil {
		if h.System {
			return errors.New("安装计划不能声明已有系统 nginx")
		}
		if pl.Template != "nginx" || !inDir(pl.Dir, h.Config) || !inDir(pl.Dir, h.Sites) || strings.TrimSuffix(h.Prefix, "/") != pl.Dir || !filepath.IsAbs(h.Binary) {
			return errors.New("nginx 托管路径无效")
		}
	}
	if se := pl.SELinux; se != nil {
		for _, x := range []string{se.Files, se.Port, se.Exec} {
			if x != "" && !reSELinuxType.MatchString(x) {
				return fmt.Errorf("SELinux 类型无效：%q", x)
			}
		}
		if se.Exec != "" && !inDir(pl.Dir, commandExecutable(sdSplit(pl.Exec))) {
			return errors.New("SELinux 启动程序标签只能用于安装目录内的文件")
		}
	}
	for k := range pl.Env {
		if !reEnvKey.MatchString(k) {
			return fmt.Errorf("环境变量名无效：%q", k)
		}
	}
	for _, l := range pl.Logs {
		if !validSoftwareLogPath(pl.Dir, l) {
			return fmt.Errorf("软件日志路径无效（须在安装目录内且不含空白或控制字符）：%q", l)
		}
	}
	for _, v := range pl.Env {
		if strings.ContainsAny(v, "\n\r\x00") {
			return errors.New("环境变量的值不能换行")
		}
	}
	return nil
}

// listeningPorts 服务器上正在监听的 TCP 端口；listeningUDP 绑定着的 UDP 端口（测试时替换）。
var (
	listeningPorts = func() map[int]bool { return listenPortsIn("/proc/net") }
	listeningUDP   = func() map[int]bool { return udpPortsIn("/proc/net") }
)

func listenPortsIn(dir string) map[int]bool { return procPorts(dir, []string{"tcp", "tcp6"}, "0A") }

// udpPortsIn 绑定着、没有连接对方的 UDP 端口（状态 07；连着对方的是程序自己往外发用的临时端口）。
func udpPortsIn(dir string) map[int]bool { return procPorts(dir, []string{"udp", "udp6"}, "07") }

// swPortUsers Ferry 装的软件占的端口（键为 tcp/端口、udp/端口）：停着的也算，启动时要用。skip 为不算的实例。
func (a *Agent) swPortUsers(skip string) map[string]string {
	out := map[string]string{}
	for _, in := range a.instances() {
		if in.Name == skip {
			continue
		}
		who := fmt.Sprintf("Ferry 装的 %s（%s）", strings.TrimSpace(in.Title), in.Name)
		tcp := in.AllPorts
		if len(tcp) == 0 { // 老记录只有端口参数
			for _, p := range in.Ports {
				tcp = append(tcp, p)
			}
		}
		for _, p := range tcp {
			out["tcp/"+strconv.Itoa(p)] = who
		}
		for _, p := range in.UDPPorts {
			out["udp/"+strconv.Itoa(p)] = who
		}
	}
	return out
}

func procPorts(dir string, files []string, state string) map[int]bool {
	out := map[int]bool{}
	for _, name := range files {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 4 || f[3] != state {
				continue
			}
			if state == "07" && !strings.HasSuffix(f[2], ":0000") {
				continue
			}
			if _, ph, ok := strings.Cut(f[1], ":"); ok {
				if p, err := strconv.ParseInt(ph, 16, 32); err == nil {
					out[int(p)] = true
				}
			}
		}
	}
	return out
}

// ---------------------------------------------------------------- 安装

func (a *Agent) swinstall() (code int) {
	code = proto.CodeFailed
	if pl := a.req.Install; pl != nil && pl.TaskID != "" {
		if err := validatePlan(pl); err != nil {
			return a.result(proto.CodeBadInput, err.Error(), nil)
		}
		unlock, err := a.beginSoftwareTask(pl)
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		defer unlock()
		defer func() { a.finishSoftwareTask(code) }()
	}
	code = a.swinstallRun()
	if pl := a.req.Install; pl != nil && code != proto.CodeConfirm {
		a.saveLastInstall(pl.Name, code == proto.CodeOK, a.lastMsg)
	}
	return code
}

func (a *Agent) swinstallRun() int {
	pl := a.req.Install
	if err := validatePlan(pl); err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	stage := ""
	if pl.Package != nil && !pl.Package.Cached {
		stage = filepath.Clean(a.req.Stage)
		if filepath.Dir(stage) != a.incomingDir() {
			return a.result(proto.CodeBadInput, "上传目录不在 "+a.incomingDir()+" 下", nil)
		}
		defer a.finishUpload(stage)
	}
	if err := os.MkdirAll(a.swDir(), 0o755); err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	a.installPhase(pl.Name, "等待服务器上的软件操作锁")
	unlock, err := a.Sys.Lock(a.swLock(), 10*time.Minute)
	if err != nil {
		return a.result(proto.CodeLocked, "另一个安装 / 卸载正在进行："+err.Error(), nil)
	}
	defer unlock()

	name, unit := pl.Name, swUnit(pl.Name)
	fail := func(format string, args ...any) int {
		msg := fmt.Sprintf(format, args...)
		a.fail(proto.EvFail, name, "%s", msg)
		if a.lastSELinux != nil {
			return a.result(proto.CodeFailed, msg, proto.FailDetail{SELinux: a.lastSELinux})
		}
		return a.result(proto.CodeFailed, msg, nil)
	}
	// 名称、单元、目录、端口都不能已被占用
	if _, err := os.Stat(a.instFile(name)); err == nil {
		return fail("已经装过名为 %s 的软件：换一个名称，或先卸载它", name)
	}
	if _, err := os.Stat(a.unitPath(unit)); err == nil {
		return fail("服务器上已有系统服务 %s：换一个名称", unit)
	}
	if _, err := os.Stat(a.keptFile(name)); err == nil {
		return fail("名称 %s 被卸载时保留了数据的软件占着：先恢复它，或删掉它保留的数据，或换一个名称", name)
	}
	created := false
	if ents, err := os.ReadDir(pl.Dir); err == nil {
		if len(ents) > 0 {
			return fail("安装目录 %s 已存在且不是空的：换一个目录", pl.Dir)
		}
	} else if !os.IsNotExist(err) {
		return fail("安装目录 %s 无法使用：%v", pl.Dir, err)
	} else {
		created = true
	}
	inUse, udpInUse, users := listeningPorts(), listeningUDP(), a.swPortUsers(name)
	for _, p := range pl.Ports {
		if who := users["tcp/"+strconv.Itoa(p)]; who != "" {
			return fail("端口 %d 已被 %s占用（它停着时也算）：换一个端口", p, who)
		}
		if inUse[p] {
			return fail("端口 %d 已被占用：换一个端口", p)
		}
	}
	for _, p := range pl.UDPPorts {
		if who := users["udp/"+strconv.Itoa(p)]; who != "" {
			return fail("UDP 端口 %d 已被 %s占用（它停着时也算）：换一个端口", p, who)
		}
		if udpInUse[p] {
			return fail("UDP 端口 %d 已被占用：换一个端口", p)
		}
	}
	src := ""
	installed := false
	if pk := pl.Package; pk != nil {
		src = filepath.Join(stage, pk.File)
		if pk.Cached {
			src = filepath.Join(a.swCacheDir(), pk.SHA256)
		}
		if got, size, err := zipx.FileSHA256(src); err != nil || got != pk.SHA256 || size != pk.Size {
			os.Remove(filepath.Join(a.swCacheDir(), pk.SHA256))
			return a.result(proto.CodeVerify, "安装包校验失败（传输中损坏），请重试", nil)
		}
		// 装好了清掉留着的安装包；失败时留着，改好后重新安装不用再上传
		defer func() {
			if installed {
				os.RemoveAll(a.swCacheDir())
			} else {
				a.keepPackage(name, src, pk.SHA256)
			}
		}()
	}
	a.info(proto.EvSoftware, name, "安装 %s 到 %s", strings.TrimSpace(pl.Title+" "+pl.Version), pl.Dir)

	var packages []string
	if s := pl.System; s != nil {
		var offline []string
		if s.Bundle != "" {
			if err := checkSystemBundle(a.pkgManager(), s.Bundle); err != nil {
				return fail("%v", err)
			}
			a.installPhase(name, "检查并解包离线系统软件包")
			dir, err := os.MkdirTemp(a.swDir(), ".bundle-")
			if err != nil {
				return fail("%v", err)
			}
			defer os.RemoveAll(dir)
			offline, err = unpackSystemBundle(src, dir, s.Bundle)
			if err != nil {
				return fail("%v", err)
			}
		} else if s.Single != "" {
			if err := checkSystemBundle(a.pkgManager(), s.Single); err != nil {
				return fail("%v", err)
			}
			a.installPhase(name, "校验单个离线系统软件包")
			dir, err := os.MkdirTemp(a.swDir(), ".single-")
			if err != nil {
				return fail("%v", err)
			}
			defer os.RemoveAll(dir)
			offline, err = prepareSingleSystemPackage(src, dir, s.Single, pl.Package.File)
			if err != nil {
				return fail("%v", err)
			}
		}
		var err error
		if packages, err = a.systemInstall(name, s, proxyEnvPrefix(pl), pl.Package != nil && s.Bundle == "" && s.Single == "", offline...); err != nil {
			var pc *pkgChangesError
			if errors.As(err, &pc) {
				a.warn(proto.EvWarn, name, "%v", err)
				return a.result(proto.CodeConfirm, err.Error(), proto.SwChanges{Packages: pc.pkgs, Changes: pc.changes})
			}
			return fail("%v", err)
		}
	}
	if a.needSEManage(pl) {
		if _, err := a.ensureSEManage(name, pl.System, pl.AllowChanges, proxyEnvPrefix(pl), pl.Dir); err != nil {
			var pc *pkgChangesError
			if errors.As(err, &pc) {
				a.warn(proto.EvWarn, name, "%v", err)
				return a.result(proto.CodeConfirm, err.Error(), proto.SwChanges{Packages: pc.pkgs, Changes: pc.changes})
			}
			return fail("%v", err)
		}
	}
	a.installPhase(name, "准备运行用户和安装目录")
	uid, gid, err := a.ensureUser(pl.User, pl.Dir)
	if err != nil {
		return fail("%v", err)
	}
	// 上级目录 755（运行用户要能进去）；安装目录本身 750，交给运行用户
	if err := mkdirInstallParents(filepath.Dir(pl.Dir)); err != nil {
		return fail("创建安装目录失败：%v", err)
	}
	if err := os.Mkdir(pl.Dir, 0o750); err != nil && !os.IsExist(err) {
		return fail("创建安装目录失败：%v", err)
	}
	// 运行用户要能进安装目录（和装在别处的 JDK）：进不了的上级目录，用户同意过就加上权限
	if err := a.swReach(pl); err != nil {
		if created {
			os.Remove(pl.Dir)
		}
		return fail("%v", err)
	}
	ok := false
	wroteEnv := false
	var se *proto.SwSELinux
	rotate := ""
	defer func() {
		if ok {
			return
		}
		// 失败：拆掉系统服务与标签；若启用了 KeepOnFail 则把解压后的现场移到 .failed/<name> 方便排查
		a.Sys.Systemctl("disable", "--now", unit)
		a.undoSELinux(name, se)
		removeLogrotate(rotate)
		if a.ferryUnitFile(unit) {
			os.Remove(a.unitPath(unit))
			a.Sys.Systemctl("daemon-reload")
		}
		if wroteEnv {
			_ = a.removeManagedSwEnv(name)
		}
		keptFailed := ""
		if pl.KeepOnFail {
			failedDir := filepath.Join(a.swDir(), ".failed")
			dst := filepath.Join(failedDir, name)
			_ = os.RemoveAll(dst)
			if os.MkdirAll(failedDir, 0o750) == nil {
				if os.Rename(pl.Dir, dst) == nil {
					keptFailed = dst
					if !created {
						_ = os.Mkdir(pl.Dir, 0o750)
					}
				}
			}
		}
		if keptFailed != "" {
			a.info(proto.EvSoftware, name, "已撤销系统服务，并保留失败现场目录到 %s（用于排查目录结构或手动试跑；重装成功后自动清理）", keptFailed)
			return
		}
		if created {
			os.RemoveAll(pl.Dir)
		} else {
			clearDir(pl.Dir)
		}
		a.info(proto.EvSoftware, name, "已撤销这次安装")
	}()

	if pk := pl.Package; pk != nil && (pl.System == nil || (pl.System.Bundle == "" && pl.System.Single == "")) {
		a.installPhase(name, "解压安装包")
		if err := a.unpack(name, src, pl.Dir, pk); err != nil {
			return fail("%v", err)
		}
	}
	a.installPhase(name, "写入配置并准备运行环境")
	if err := a.writeFiles(pl, "install"); err != nil {
		return fail("%v", err)
	}
	for _, p := range pl.Props {
		if err := setProperties(p.File, p.Sep, p.Set); err != nil {
			return fail("修改配置 %s 失败：%v", p.File, err)
		}
	}
	if err := a.runSteps(pl, "prepare", nil, nil); err != nil {
		return fail("%v", err)
	}
	if err := a.chownTree(pl.Dir, uid, gid); err != nil {
		return fail("把安装目录交给 %s 失败：%v", pl.User, err)
	}
	// 上级目录不让其他用户进（如 700 的 /data）时，运行用户进不了自己的目录
	if ok, err := a.Sys.AccessAs(pl.User, pl.Dir, 'x'); err == nil && !ok {
		return fail("运行用户 %s 进不了 %s：它的上级目录不允许其他用户进入，换一个安装目录，或给上级目录加上 o+x 权限", pl.User, pl.Dir)
	}
	a.installPhase(name, "初始化")
	if err := a.runSteps(pl, "init", nil, nil); err != nil {
		return fail("%v", err)
	}
	if len(pl.Env) > 0 {
		if err := a.writeManagedSwEnv(name, formatPlanSwEnv(pl)); err != nil {
			return fail("%v", err)
		}
		wroteEnv = true
	}
	se, seErr := a.swSELinux(pl)
	if seErr != nil {
		var pc *pkgChangesError
		if errors.As(seErr, &pc) {
			a.warn(proto.EvWarn, name, "%v", seErr)
			return a.result(proto.CodeConfirm, seErr.Error(), proto.SwChanges{Packages: pc.pkgs, Changes: pc.changes})
		}
	}
	if se != nil {
		se.Types = pl.SELinux
	}
	if pl.Logrotate {
		rotate = a.swLogrotate(name, pl.Logs)
	}
	if err := a.checkSoftwareExec(pl); err != nil {
		return fail("%v", err)
	}
	a.installPhase(name, "启动并验证服务")
	unitText := a.swUnitText(pl)
	if err := a.verifySoftwareUnit(unit, unitText); err != nil {
		return fail("系统服务配置校验失败：%v", err)
	}
	unlockRuntime, err := a.lockUnitRuntimes([]byte(unitText))
	if err != nil {
		return fail("%v", err)
	}
	defer unlockRuntime()
	if err := writeFileAtomic(a.unitPath(unit), []byte(unitText), 0o644); err != nil {
		return fail("写系统服务失败：%v", err)
	}
	if err := a.Sys.Systemctl("daemon-reload"); err != nil {
		return fail("%v", err)
	}
	a.info(proto.EvStart, name, "启动 %s", unit)
	spec := readySpecForPlan(pl)
	spec.UnitText = unitText
	if err := a.Sys.Systemctl("enable", "--now", unit); err != nil {
		a.diag(spec, unit)
		a.softwareSELinuxDiag(pl, unit)
		return fail("%v", err)
	}
	if err := a.waitReady(spec, unit); err != nil {
		a.diag(spec, unit)
		if seBlock := a.softwareSELinuxDiag(pl, unit); seBlock != nil {
			return a.result(proto.CodeFailed, "启动失败："+err.Error(), proto.FailDetail{SELinux: seBlock})
		}
		return a.result(proto.CodeFailed, "启动失败："+err.Error(), nil)
	}
	notes := append([]string{}, pl.Notes...)
	var unset []string
	a.installPhase(name, "验证并完成安装配置")
	if err := a.writeFiles(pl, "ready"); err != nil {
		return fail("%v", err)
	}
	if err := a.runSteps(pl, "ready", &notes, &unset); err != nil {
		return fail("%v", err)
	}
	if len(packages) > 0 {
		if pl.System.Bundle != "" || pl.System.Single != "" {
			notes = append(notes, fmt.Sprintf("从离线包安装了 %d 个系统软件包（卸载此次软件实例时保留）", len(packages)))
		} else {
			notes = append(notes, "从软件源装了 "+strings.Join(packages, " ")+"（卸载时不会删除这些包）")
		}
	}
	instVersion := pl.Version
	if instVersion == "" && pl.System != nil {
		instVersion = a.installedPrimaryVersion(pl.System, packages)
	}
	pkgInto, pkgStrip, pkgFormat := "", 0, ""
	if pl.Package != nil {
		pkgInto, pkgStrip, pkgFormat = pl.Package.Into, pl.Package.Strip, pl.Package.Format
	}
	upgradable := pl.Package != nil && (pl.Package.Into != "" || pl.Package.Format == "jar" || pl.Package.Format == "binary")
	inst := proto.SoftwareInstance{Name: name, Kind: pl.Template, Title: pl.Title, Version: instVersion, Dir: pl.Dir, Unit: unit, User: pl.User, InstallTaskID: pl.TaskID,
		Ports: pl.PortMap, AllPorts: pl.Ports, UDPPorts: pl.UDPPorts, ReadyMode: pl.ReadyMode, ReadyPort: pl.ReadyPort, ReadyURL: pl.ReadyURL, ServiceType: pl.ServiceType, Custom: pl.Custom,
		PackageInto: pkgInto, PackageStrip: pkgStrip, PackageFormat: pkgFormat,
		Logs: pl.Logs, Packages: packages, InstalledAt: a.Sys.Now(), InstalledBy: a.req.Actor, Notes: notes, Unset: unset, Account: pl.Account, Configs: pl.Configs, Hosting: pl.Hosting, SELinux: se,
		Variant: pl.Variant, Logrotate: rotate, Upgradable: upgradable}
	b, _ := json.MarshalIndent(inst, "", "  ")
	if err := writeFileAtomic(a.instFile(name), b, 0o644); err != nil {
		return fail("写安装记录失败：%v", err)
	}
	ok, installed = true, true
	_ = os.RemoveAll(filepath.Join(a.swDir(), ".failed", name))
	a.info(proto.EvReady, name, "%s 已安装并启动", strings.TrimSpace(pl.Title+" "+instVersion))
	return a.result(proto.CodeOK, "", inst)
}

// 应用可能由继承了 0077 umask 的 sshd 启动。只为本次创建的上级目录设置通行权限。
func mkdirInstallParents(dir string) error {
	if info, err := os.Stat(dir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s 不是目录", dir)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := mkdirInstallParents(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil // 已被其他操作创建，后续 swReach 仍会检查
		}
		return err
	}
	return os.Chmod(dir, 0o755)
}

func (a *Agent) checkSoftwareExec(pl *proto.SoftwarePlan) error {
	tokens := sdSplit(pl.Exec)
	executable := commandExecutable(tokens)
	// 检查并自动修复脚本参数（如 `sh /opt/.../start.sh`）的 CRLF 与存在性（严格在 os.Root 内防软链逃逸）
	if scriptArg := findDirScriptArg(tokens, pl.Dir); scriptArg != "" {
		dirRoot, rerr := safeOpenRoot(pl.Dir)
		if rerr != nil {
			return fmt.Errorf("安装目录 %s 无效：%w", pl.Dir, rerr)
		}
		rel := strings.TrimPrefix(scriptArg, pl.Dir+"/")
		sf, sst, serr := openNoFollowInRoot(dirRoot, rel)
		if serr == nil {
			sf.Close()
			dirRoot.Close()
			if !sst.Mode().IsRegular() {
				return fmt.Errorf("启动脚本 %s 必须是普通文件", scriptArg)
			}
			a.fixScriptCRLFInDir(pl.Name, pl.Dir, scriptArg)
		} else {
			dirRoot.Close()
			// 若脚本或其上级为安装目录内的合法符号链接（如 ${dir}/current/start.sh），
			// 解析后确认位于 realDir 内且为普通文件时跳过 CRLF 改写直接放行（绝不通过符号链接改写文件）。
			realDir, derr := filepath.EvalSymlinks(pl.Dir)
			realScript, eerr := filepath.EvalSymlinks(scriptArg)
			if derr != nil || eerr != nil {
				return fmt.Errorf("启动脚本 %s 不可用或包含符号链接：%w", scriptArg, serr)
			}
			if !inDir(filepath.ToSlash(filepath.Clean(realDir)), filepath.ToSlash(filepath.Clean(realScript))) {
				return fmt.Errorf("启动脚本 %s 指向安装目录外，已拒绝", scriptArg)
			}
			st, stErr := os.Stat(realScript)
			if stErr != nil || !st.Mode().IsRegular() {
				return fmt.Errorf("启动脚本 %s 必须是普通文件", scriptArg)
			}
		}
	}
	if !filepath.IsAbs(executable) {
		return nil // systemd 按其默认搜索路径解析简单命令名
	}
	if inDir(pl.Dir, executable) {
		dirRoot, rerr := safeOpenRoot(pl.Dir)
		if rerr != nil {
			return fmt.Errorf("安装目录 %s 无效：%w", pl.Dir, rerr)
		}
		defer dirRoot.Close()
		rel := strings.TrimPrefix(executable, pl.Dir+"/")
		f, st, openErr := openNoFollowInRoot(dirRoot, rel)
		if openErr == nil {
			if !st.Mode().IsRegular() {
				f.Close()
				return fmt.Errorf("启动程序 %s 必须是可执行文件", executable)
			}
			// Windows 下打包的 ZIP/tar 常丢失可执行权限位：仅在确认无符号链接的 fd 上补齐 +x
			if st.Mode().Perm()&0o111 == 0 {
				wantMode := st.Mode().Perm() | 0o755
				var chmodErr error
				if runtime.GOOS == "linux" {
					chmodErr = f.Chmod(wantMode)
				} else {
					chmodErr = dirRoot.Chmod(rel, wantMode)
				}
				if chmodErr != nil {
					f.Close()
					return fmt.Errorf("启动程序 %s 缺少可执行权限且自动添加失败：%w", executable, chmodErr)
				}
				a.info(proto.EvSoftware, pl.Name, "已自动为 %s 添加可执行权限 (+x)", executable)
			}
			f.Close()
			a.fixScriptCRLFInDir(pl.Name, pl.Dir, executable)
		} else {
			// 目标或其父级包含符号链接或不存在：绝不自动 chmod 或改写。
			// 仅当目标解析后为 (a) 目录内有效且已有 +x 的普通文件，或 (b) 受信任的 root 所有且不可组/他人写的系统可执行文件
			// （兼容 MariaDB ${dir}/mariadbd -> /usr/sbin/mariadbd、PostgreSQL ${dir}/bin -> /usr/lib/postgresql/*/bin）且已有 +x 时放行。
			realDir, derr := filepath.EvalSymlinks(pl.Dir)
			realExec, eerr := filepath.EvalSymlinks(executable)
			if derr != nil || eerr != nil {
				return fmt.Errorf("启动程序 %s 不可用：%w", executable, openErr)
			}
			inRealDir := inDir(filepath.ToSlash(filepath.Clean(realDir)), filepath.ToSlash(filepath.Clean(realExec)))
			if !inRealDir {
				if _, rerr := resolveRootOwnedExec(realExec); rerr != nil {
					return fmt.Errorf("启动程序 %s 指向安装目录外且不受信任，已拒绝：%w", executable, rerr)
				}
			}
			st, serr := os.Stat(realExec)
			if serr != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
				return fmt.Errorf("启动程序 %s 包含符号链接或缺少可执行权限，已拒绝自动修改权限", executable)
			}
		}
	} else {
		st, err := os.Stat(executable)
		if err != nil {
			return fmt.Errorf("启动程序 %s 不可用：%w", executable, err)
		}
		if !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
			return fmt.Errorf("启动程序 %s 必须是可执行文件", executable)
		}
	}
	if noExecMount(executable) {
		return fmt.Errorf("启动程序 %s 所在挂载点设置了 noexec", executable)
	}
	if pl.SELinux != nil && pl.SELinux.Exec != "" && a.selinuxEnforcing() && !a.hasSELinuxType(executable, pl.SELinux.Exec) {
		msg := fmt.Sprintf("启动程序 %s 缺少 SELinux 标签 %s，请检查策略工具及安装目录", executable, pl.SELinux.Exec)
		a.detectSELinuxBlock(selinuxDiagInput{
			Operation:  "swinstall",
			Subject:    pl.Name,
			Unit:       swUnit(pl.Name),
			Dir:        pl.Dir,
			Exec:       pl.Exec,
			PlanTypes:  pl.SELinux,
			ForceCause: "missing-label",
			ForceMsg:   msg,
		})
		return errors.New(msg)
	}
	if ok, err := a.Sys.AccessAs(pl.User, executable, 'x'); err == nil && !ok {
		return fmt.Errorf("运行用户 %s 无法执行 %s，请检查权限和上级目录", pl.User, executable)
	}
	if runtime.GOOS == "linux" {
		if err := checkELFExecutable(executable, runtime.GOARCH); err != nil {
			return err
		}
		if err := a.checkELFSharedLibs(executable, pl.Env); err != nil {
			return err
		}
	}
	return nil
}

// findDirScriptArg 当 ExecStart 为 `sh /opt/.../start.sh` 或 `/bin/bash /opt/.../run.sh` 时，返回其中的脚本路径。
func findDirScriptArg(tokens []string, dir string) string {
	if len(tokens) < 2 {
		return ""
	}
	base := path.Base(strings.TrimLeft(tokens[0], "-@:+!"))
	switch base {
	case "sh", "bash", "dash", "zsh":
	default:
		return ""
	}
	for _, tok := range tokens[1:] {
		if strings.HasPrefix(tok, "-") {
			if tok == "-c" {
				return ""
			}
			continue
		}
		if inDir(dir, tok) {
			return tok
		}
		break
	}
	return ""
}

// fixScriptCRLF 若启动脚本以 `#!` 开头且首行含 Windows 换行符 `\r\n`，原地转为 `\n` 避免 systemd 报 203/EXEC。
func (a *Agent) fixScriptCRLF(name, file string) {
	a.fixScriptCRLFInDir(name, filepath.Dir(file), file)
}

// fixScriptCRLFInDir 在 os.OpenRoot(dir) 与 O_NOFOLLOW 约束下安全转换启动脚本 CRLF，拒绝跟随符号链接。
func (a *Agent) fixScriptCRLFInDir(name, dir, file string) {
	root, err := safeOpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	rel, err := filepath.Rel(dir, file)
	if err != nil {
		return
	}
	relSlash := filepath.ToSlash(rel)
	b, st, err := safeRootReadFileNoFollow(root, relSlash, 2<<20)
	if err != nil || len(b) == 0 || !bytes.HasPrefix(b, []byte("#!")) {
		return
	}
	firstLine, _, _ := bytes.Cut(b, []byte("\n"))
	if !bytes.Contains(firstLine, []byte("\r")) {
		return
	}
	fixed := bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	uid, gid := -1, -1
	if isRealSystem(a.Sys) && os.Geteuid() == 0 {
		if u, g, ok := fileOwner(st); ok {
			uid, gid = u, g
		}
	}
	if safeRootWriteFile(root, relSlash, fixed, st.Mode().Perm(), uid, gid) == nil {
		a.info(proto.EvSoftware, name, "检测到启动脚本 %s 含 Windows 换行符 (CRLF)，已自动转换为 Linux 换行符 (LF)", file)
	}
}

func (a *Agent) verifySoftwareUnit(unit, text string) error {
	if _, err := a.Sys.Shell("command -v systemd-analyze", 5*time.Second); err != nil {
		return nil
	}
	dir, err := os.MkdirTemp(a.swDir(), ".unit-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, unit)
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		return err
	}
	out, err := a.Sys.Shell("LC_ALL=C systemd-analyze verify --man=no "+shellQuote(file)+" 2>&1", 20*time.Second)
	if err == nil {
		return nil
	}
	var relevant []string
	for _, line := range splitLines(out) {
		if strings.Contains(line, unit) {
			relevant = append(relevant, line)
		}
	}
	if len(relevant) > 0 {
		return fmt.Errorf("%v：%s", err, strings.Join(relevant, " / "))
	}
	return fmt.Errorf("systemd-analyze verify 无法完成：%w", err)
}

func readySpec(name string, logs []string, port, timeout int) *proto.AppSpec {
	if timeout <= 0 {
		timeout = 180
	}
	h := proto.Health{TimeoutSec: timeout, StableSec: 3}
	if port > 0 {
		h.TCP = "127.0.0.1:" + strconv.Itoa(port)
	} else {
		h.StableSec = 5
	}
	s := &proto.AppSpec{Name: name, Health: h}
	if len(logs) > 0 {
		s.DiagLogs = logs[:1]
	}
	return s
}

func readySpecForPlan(pl *proto.SoftwarePlan) *proto.AppSpec {
	timeout := pl.ReadyTimeout
	if timeout <= 0 {
		timeout = 180
	}
	stable := pl.ReadyStable
	h := proto.Health{TimeoutSec: timeout, StableSec: stable}
	switch pl.ReadyMode {
	case "process":
		if h.StableSec <= 0 {
			h.StableSec = 5
		}
	case "http":
		h.HTTP = pl.ReadyURL
		if h.StableSec <= 0 {
			h.StableSec = 3
		}
	default:
		if pl.ReadyPort > 0 {
			h.TCP = "127.0.0.1:" + strconv.Itoa(pl.ReadyPort)
			if h.StableSec <= 0 {
				h.StableSec = 3
			}
			if pl.Custom {
				// 自定义安装允许在持续监听错误端口 25s 后快速失败并给出明确端口提示，避免干等 180s
				h.FastMismatchSec = 25
			}
		} else if h.StableSec <= 0 {
			h.StableSec = 5
		}
	}
	s := &proto.AppSpec{Name: pl.Name, Health: h}
	if len(pl.Logs) > 0 {
		s.DiagLogs = pl.Logs[:1]
	}
	return s
}

func readySpecForInstance(in *proto.SoftwareInstance, timeout int) *proto.AppSpec {
	if timeout <= 0 {
		timeout = 240
	}
	h := proto.Health{TimeoutSec: timeout, StableSec: 3}
	switch in.ReadyMode {
	case "process":
		h.StableSec = 5
	case "http":
		if in.ReadyURL != "" {
			h.HTTP = in.ReadyURL
		} else if in.ReadyPort > 0 {
			h.TCP = "127.0.0.1:" + strconv.Itoa(in.ReadyPort)
		}
	default:
		if in.ReadyPort > 0 {
			h.TCP = "127.0.0.1:" + strconv.Itoa(in.ReadyPort)
		} else {
			h.StableSec = 5
		}
	}
	s := &proto.AppSpec{Name: in.Name, Health: h}
	if len(in.Logs) > 0 {
		s.DiagLogs = in.Logs[:1]
	}
	return s
}

func (a *Agent) installedPrimaryVersion(s *proto.PlanSystem, installed []string) string {
	mgr := a.pkgManager()
	var cands []string
	cands = append(cands, installed...)
	for _, p := range systemPackages(s, mgr) {
		for _, c := range strings.Split(p, "|") {
			cands = append(cands, c)
		}
	}
	for _, pkg := range cands {
		if pkg == "" || strings.HasSuffix(pkg, ".rpm") || strings.HasSuffix(pkg, ".deb") {
			continue
		}
		var cmd string
		if mgr == "apt-get" {
			cmd = "dpkg-query -W -f='${Version}' " + shellQuote(pkg) + " 2>/dev/null"
		} else {
			cmd = "rpm -q --qf '%{VERSION}' " + shellQuote(pkg) + " 2>/dev/null"
		}
		out, err := a.Sys.Shell(cmd, 10*time.Second)
		if err == nil {
			v := strings.TrimSpace(out)
			if i := strings.IndexByte(v, ':'); i >= 0 {
				v = v[i+1:]
			}
			if i := strings.IndexByte(v, '-'); i >= 0 {
				v = v[:i]
			}
			if reSwVersion.MatchString(v) {
				return v
			}
		}
	}
	return ""
}

// clearDir 清空目录（目录是原来就有的空目录时，失败后恢复原样）。
func clearDir(dir string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

func (a *Agent) installDBTools() int {
	pkg := a.req.DBTools
	var binaries []string
	var system *proto.PlanSystem
	switch pkg {
	case "mydumper":
		binaries = []string{"mydumper", "myloader"}
		system = &proto.PlanSystem{APT: []string{"mydumper"}, DNF: []string{"mydumper"}}
	case "mysql-shell":
		binaries = []string{"mysqlsh"}
		system = &proto.PlanSystem{APT: []string{"mysql-shell"}, DNF: []string{"mysql-shell"}}
	case "postgresql-client":
		binaries = []string{"pg_dump", "pg_restore"}
		system = &proto.PlanSystem{APT: []string{"postgresql-client"}, DNF: []string{"postgresql"}}
	default:
		return a.result(proto.CodeBadInput, "不支持的数据库迁移工具", nil)
	}
	if _, err := a.systemInstall(pkg, system, proxyEnvPrefix(a.req.Install), false); err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	for _, binary := range binaries {
		if _, err := exec.LookPath(binary); err != nil {
			return a.result(proto.CodeFailed, "安装后仍找不到 "+binary+"，请检查软件包和执行服务器的 PATH", nil)
		}
	}
	return a.result(proto.CodeOK, "迁移工具已安装", nil)
}

func systemPackages(s *proto.PlanSystem, mgr string) []string {
	switch mgr {
	case "dnf", "yum":
		return s.DNF
	case "apt-get":
		return s.APT
	}
	return nil
}

func validatePackageNames(lists ...[]string) error {
	for _, names := range lists {
		for _, name := range names {
			for _, candidate := range strings.Split(name, "|") {
				if !rePkgName.MatchString(candidate) {
					return fmt.Errorf("软件包名无效：%q", name)
				}
			}
		}
	}
	return nil
}

func (a *Agent) installedPackages(mgr string, pkgs []string) (have, want, alts []string) {
	// 已经装着的包不交给包管理器：apt install 会顺手把它升级，升级脚本还会重启正在用它的系统服务
	for _, p := range pkgs {
		cands := strings.Split(p, "|")
		got := ""
		for _, c := range cands {
			if a.pkgInstalled(mgr, c) {
				got = c
				break
			}
		}
		switch {
		case got != "":
			have = append(have, got)
		case len(cands) == 1:
			want = append(want, p)
		default:
			alts = append(alts, p)
		}
	}
	return have, want, alts
}

// systemInstall 用服务器的软件源装包；装包时被自动启动的系统自带服务停掉并禁用（原来就在运行的不动）。
// env 不为空时下载经这台电脑（proxyEnvPrefix）。deps 为 true 时只是安装包需要的系统库：没有包管理器时跳过（后面的检查会说缺什么）。
// 包名可以写几个候选（a|b）：用已经装着的，或软件源里有的第一个（不同发行版、版本包名不同，如 libaio1t64|libaio1）。
func (a *Agent) systemInstall(name string, s *proto.PlanSystem, env string, deps bool, offline ...string) ([]string, error) {
	mgr := a.pkgManager()
	pkgs := systemPackages(s, mgr)
	if len(pkgs) == 0 && len(offline) == 0 {
		if deps {
			a.warn(proto.EvWarn, name, "服务器上没有 dnf / yum / apt：需要的系统库没有自动安装")
			return nil, nil
		}
		return nil, errors.New("这种装法用不了这台服务器的软件包管理器（需要 dnf / yum / apt）：换一种装法")
	}
	have, want, alts := a.installedPackages(mgr, pkgs)
	run := func(phase, cmd string, timeout time.Duration) (string, error) {
		return a.installShell(name, phase, cmd, timeout)
	}
	if len(alts) > 0 && len(offline) == 0 {
		want = append(want, pickPackages(run, mgr, env, alts)...)
	}
	if len(have) > 0 {
		a.info(proto.EvSoftware, name, "服务器上已经装着 %s：直接用，不升级", strings.Join(have, " "))
	}
	if len(want)+len(alts)+len(offline) == 0 {
		return nil, a.checkRequire(s)
	}
	pkgs = want
	// 装包前就有的系统服务（原来就装着、或用户自己建的）不动；只停掉这次装包新建出来的
	before := map[string]bool{}
	for _, u := range s.Disable {
		p := a.Sys.UnitProps(u)
		before[u] = isRunning(p) || p.Load == "loaded"
	}
	via := "服务器自己的网络"
	if env != "" {
		via = "下载经这台电脑"
	}
	if len(offline) > 0 {
		via = "离线包"
		if s.UseRepos {
			via = "本地包 + 软件源补齐依赖"
		}
		pkgs = make([]string, 0, len(offline))
		for _, file := range offline {
			pkgs = append(pkgs, filepath.Base(file))
		}
	}
	// 先演练一遍：软件源里没有这个包时说清楚；会顺带升级、删除已装的包时停下来问用户（升级会让用到它们的程序换版本）
	a.installPhase(name, fmt.Sprintf("解析软件源和依赖（%s，%s）", mgr, via))
	changes, err := pkgChanges(run, mgr, env, pkgs, offline, s.UseRepos)
	if err != nil {
		return nil, err
	}
	if len(changes) > 0 && !s.AllowChanges {
		return nil, &pkgChangesError{pkgs: pkgs, changes: changes}
	}
	if len(changes) > 0 {
		a.warn(proto.EvWarn, name, "装 %s 会顺带改动已装的包：%s（已同意）", strings.Join(pkgs, " "), strings.Join(changes, "、"))
	}
	if len(offline) > 0 {
		a.installPhase(name, fmt.Sprintf("安装离线系统软件包（%s）", mgr))
	} else {
		a.installPhase(name, fmt.Sprintf("下载并安装系统软件包（%s，%s）", mgr, via))
	}
	cmd := env + packageManagerArgs(mgr, offline, s.UseRepos) + " install -y " + packageArguments(pkgs, offline)
	if mgr == "apt-get" {
		cmd = env + "DEBIAN_FRONTEND=noninteractive " + packageManagerArgs(mgr, offline, s.UseRepos) + " install -y --no-upgrade " + packageArguments(pkgs, offline)
	}
	out, err := a.installShell(name, "安装系统软件包", cmd+" 2>&1", 20*time.Minute)
	if err != nil {
		lines := splitLines(out)
		if len(lines) > 8 {
			lines = lines[len(lines)-8:]
		}
		hint := "服务器连不上软件源时，安装时把下载方式选成「经这台电脑」"
		if env != "" {
			hint = "下载经这台电脑：这台电脑也要能访问这些软件源"
		}
		if len(offline) > 0 {
			hint = "检查离线包的发行版、架构和依赖是否齐全"
		}
		return nil, fmt.Errorf("安装系统软件包 %s 失败（%s）：%v %s", strings.Join(pkgs, " "), hint, err, safePackageOutput(strings.Join(lines, " / ")))
	}
	for _, u := range s.Disable {
		if before[u] {
			if isRunning(a.Sys.UnitProps(u)) {
				a.warn(proto.EvWarn, name, "%s 原来就有，没有动它", u)
			}
			continue
		}
		a.Sys.Systemctl("disable", "--now", u)
	}
	return pkgs, a.checkRequire(s)
}

// checkRequire 软件源装好后必须有的程序。
func (a *Agent) checkRequire(s *proto.PlanSystem) error {
	if s.Require != "" {
		if _, err := os.Stat(s.Require); err != nil {
			return fmt.Errorf("软件源装好了，但没有 %s：这个软件源里的包可能不一样", s.Require)
		}
	}
	return nil
}

// pkgChangesError 装包会顺带升级、删除已装的包：要用户同意（服务器上还没有改动）。
type pkgChangesError struct{ pkgs, changes []string }

func (e *pkgChangesError) Error() string {
	return fmt.Sprintf("从软件源装 %s 会顺带改动服务器上已装的包：%s。用到这些包的程序可能要重启才会用上新版本；还没有安装，服务器上没有改动",
		strings.Join(e.pkgs, " "), strings.Join(e.changes, "、"))
}

type packageShell func(phase, cmd string, timeout time.Duration) (string, error)

// pkgChanges 演练装包（dnf --assumeno、apt-get -s）：会升级、降级、删除的已装包（新装的不算）。
// 演练必须得出事务结果；仓库错误或超时不能当作没有包变更。
func pkgChanges(run packageShell, mgr, env string, pkgs, offline []string, useRepos bool) ([]string, error) {
	list := packageArguments(pkgs, offline)
	base := packageManagerArgs(mgr, offline, useRepos)
	cmd := env + "LC_ALL=C " + base + " install --assumeno " + list + " 2>&1"
	if mgr == "apt-get" {
		cmd = env + "LC_ALL=C DEBIAN_FRONTEND=noninteractive " + base + " -s install --no-upgrade " + list + " 2>&1"
	}
	out, err := run("解析软件源和依赖", cmd, 8*time.Minute)
	missing := missingPkgs(out, pkgs)
	if len(missing) > 0 && mgr == "apt-get" && len(offline) == 0 {
		// 软件包索引太旧时先更新再试
		updated, updateErr := run("刷新 APT 软件包索引", env+"LC_ALL=C DEBIAN_FRONTEND=noninteractive apt-get update 2>&1", 8*time.Minute)
		if updateErr != nil {
			return nil, packageResolutionError(updated, updateErr)
		}
		out, err = run("解析软件源和依赖", cmd, 8*time.Minute)
		missing = missingPkgs(out, pkgs)
		if (err != nil || len(missing) > 0) && (strings.Contains(updated, "Failed to fetch") || strings.Contains(updated, "Some index files failed to download")) {
			return nil, packageResolutionError(updated, errors.New("APT 未能完整刷新软件包索引"))
		}
	}
	if len(missing) > 0 {
		if err != nil && (strings.Contains(out, "Failed to download metadata for repo") || strings.Contains(out, "Cannot find a valid baseurl for repo:")) {
			return nil, packageResolutionError(out, err)
		}
		return nil, fmt.Errorf("服务器的软件源里没有 %s：这个系统的软件源可能不提供它（或改了名字），换一种装法，或先给服务器加上提供它的软件源", strings.Join(missing, " "))
	}
	refused := strings.Contains(out, "Operation aborted") || strings.Contains(out, "Exiting on user command")
	if err != nil && !((mgr == "dnf" || mgr == "yum") && strings.Contains(out, "Transaction Summary") && refused) {
		return nil, packageResolutionError(out, err)
	}
	return parsePkgChanges(out), nil
}

func packageResolutionError(output string, err error) error {
	if strings.Contains(output, "you do not have any GPG public keys installed") {
		return errors.New("解析软件源和依赖失败：启用的软件源要求 GPG 校验，但缺少签名公钥。请按软件源提供方的说明配置仓库的签名密钥，再重新预检")
	}
	hint := ""
	if strings.Contains(output, "mirrorlist.centos.org") && strings.Contains(output, "Cannot find a valid baseurl for repo:") {
		hint = "CentOS 的旧镜像列表已停用。请配置可用的归档软件源及目标软件包的来源，或使用 RPM 离线 ZIP。"
	}
	lines := splitLines(output)
	if len(lines) > 8 {
		lines = lines[len(lines)-8:]
	}
	return fmt.Errorf("解析软件源和依赖失败：%s%v %s", hint, err, safePackageOutput(strings.Join(lines, " / ")))
}

// 代理 URL 包含此会话的凭据，包管理器可能把它写进错误输出。
var packageProxyInOutput = regexp.MustCompile(`(?i)https?://[^/\s@]+@[^\s"'<>]+`)

func safePackageOutput(output string) string {
	return packageProxyInOutput.ReplaceAllString(output, "[代理地址已隐藏]")
}

// missingPkgs 演练输出里说找不到的包。
func missingPkgs(out string, pkgs []string) []string {
	var miss []string
	for _, p := range pkgs {
		for _, pat := range []string{"No match for argument: " + p, "No package " + p + " available", "Unable to locate package " + p, "Package '" + p + "' has no installation candidate", "Package " + p + " is not available"} {
			if strings.Contains(out, pat) {
				miss = append(miss, p)
				break
			}
		}
	}
	return miss
}

// parsePkgChanges 演练输出里要升级、降级、删除的已装包：dnf / yum 按段落标题（Upgrading:、Updating for dependencies:、Removing:……），
// apt 按 Inst 包名 [旧版本]、Remv 包名。
func parsePkgChanges(out string) []string {
	var changes []string
	seen := map[string]bool{}
	add := func(name, what string) {
		if name != "" && !seen[name] {
			seen[name] = true
			changes = append(changes, name+"（"+what+"）")
		}
	}
	what, wrapped := "", false
	for _, l := range splitLines(out) {
		f := strings.Fields(l)
		if wrapped { // 包名太长时 dnf 把后面几列折到下一行
			wrapped = false
			continue
		}
		switch {
		case len(f) >= 3 && f[0] == "Inst" && strings.HasPrefix(f[2], "["):
			add(f[1], "升级")
		case len(f) >= 2 && f[0] == "Remv":
			add(f[1], "删除")
		case strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), "transaction summary"):
			what = ""
		case l != "" && l[0] != ' ' && strings.HasSuffix(strings.TrimSpace(l), ":"):
			h := strings.ToLower(l)
			switch {
			case strings.Contains(h, "upgrad") || strings.Contains(h, "updat"):
				what = "升级"
			case strings.Contains(h, "downgrad"):
				what = "降级"
			case strings.Contains(h, "remov") || strings.Contains(h, "eras"):
				what = "删除"
			default:
				what = ""
			}
		case what != "" && len(f) > 0 && l[0] == ' ' && f[0] != "replacing" && !strings.HasPrefix(f[0], "="):
			add(f[0], what)
			wrapped = len(f) == 1
		}
	}
	return changes
}

// pickPackages 候选包名里软件源中有的第一个（apt 的索引里一个都没有时先更新索引）；都查不到时用第一个，装的时候报错。
func pickPackages(run packageShell, mgr, env string, alts []string) []string {
	exists := func(p string) bool {
		cmd := env + mgr + " -q list " + shellQuote(p) + " >/dev/null 2>&1"
		if mgr == "apt-get" {
			cmd = "apt-cache show " + shellQuote(p) + " 2>/dev/null | grep -q '^Package:'"
		}
		_, err := run("查询候选软件包", cmd, 5*time.Minute)
		return err == nil
	}
	var out []string
	for _, alt := range alts {
		cands := strings.Split(alt, "|")
		got := ""
		for round := 0; round < 2 && got == ""; round++ {
			for _, c := range cands {
				if exists(c) {
					got = c
					break
				}
			}
			if got == "" && round == 0 && mgr == "apt-get" {
				run("刷新 APT 软件包索引", env+"DEBIAN_FRONTEND=noninteractive apt-get update 2>&1", 10*time.Minute)
				continue
			}
			break
		}
		if got == "" {
			got = cands[0]
		}
		out = append(out, got)
	}
	return out
}

// pkgInstalled 包已经装在服务器上。
func (a *Agent) pkgInstalled(mgr, pkg string) bool {
	cmd := "rpm -q --quiet " + shellQuote(pkg)
	if mgr == "apt-get" {
		cmd = "dpkg-query -W -f='${Status}' " + shellQuote(pkg) + " 2>/dev/null | grep -q 'install ok installed'"
	}
	_, err := a.Sys.Shell(cmd, 30*time.Second)
	return err == nil
}

// ensureUser 运行用户：没有就创建（系统用户，不能登录）。
func (a *Agent) ensureUser(name, home string) (int, int, error) {
	if uid, gid, err := a.Sys.LookupUser(name); err == nil {
		return uid, gid, nil
	}
	a.info(proto.EvSoftware, "", "创建运行用户 %s", name)
	nologin := "/sbin/nologin"
	if _, err := os.Stat(nologin); err != nil {
		nologin = "/usr/sbin/nologin"
	}
	if !reUserName.MatchString(name) {
		return 0, 0, fmt.Errorf("运行用户名无效：%q", name)
	}
	if out, err := a.Sys.Shell(fmt.Sprintf("useradd -r -M -s %s -d %s -- %s", nologin, shellQuote(home), shellQuote(name)), time.Minute); err != nil {
		return 0, 0, fmt.Errorf("创建运行用户 %s 失败：%v %s", name, err, strings.TrimSpace(out))
	}
	return a.Sys.LookupUser(name)
}

// createRunUser 部署时创建应用的运行用户：系统用户、不能登录，有家目录（有的程序会往家目录写缓存）。
func (a *Agent) createRunUser(name string) error {
	nologin := "/sbin/nologin"
	if _, err := os.Stat(nologin); err != nil {
		nologin = "/usr/sbin/nologin"
	}
	if !reUserName.MatchString(name) {
		return fmt.Errorf("运行用户名无效：%q", name)
	}
	if out, err := a.Sys.Shell(fmt.Sprintf("useradd -r -m -s %s -- %s", nologin, shellQuote(name)), time.Minute); err != nil {
		return fmt.Errorf("创建运行用户 %s 失败：%v %s", name, err, strings.TrimSpace(out))
	}
	if _, _, err := a.Sys.LookupUser(name); err != nil {
		return fmt.Errorf("创建运行用户 %s 后仍查不到它：%v", name, err)
	}
	return nil
}

// unpack 把安装包放进安装目录（通过 os.OpenRoot 防非 root 属主目录内的符号链接逃逸）。
func (a *Agent) unpack(name, src, dir string, pk *proto.PlanPackage) error {
	dirRoot, err := safeOpenRoot(dir)
	if err != nil {
		return fmt.Errorf("安装目录 %s 无效：%w", dir, err)
	}
	defer dirRoot.Close()

	dst := dir
	intoRel := ""
	if pk.Into != "" {
		var cerr error
		intoRel, cerr = safeCleanRel(pk.Into)
		if cerr != nil {
			return fmt.Errorf("安装包目标位置无效：%w", cerr)
		}
		dst = filepath.Join(dir, filepath.FromSlash(intoRel))
	}
	switch pk.Format {
	case "jar", "binary":
		targetRel := intoRel
		if targetRel == "" {
			var cerr error
			targetRel, cerr = safeCleanRel(pk.File)
			if cerr != nil {
				return fmt.Errorf("安装包文件名无效：%w", cerr)
			}
		}
		if parent, _ := splitRootParent(targetRel); parent != "." {
			if err := safeRootEnsureDir(dirRoot, parent, 0o755, -1, -1, false); err != nil {
				return err
			}
		}
		if st, lerr := dirRoot.Lstat(targetRel); lerr == nil && st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("拒绝覆盖符号链接：%s", targetRel)
		}
		mode := os.FileMode(0o644)
		if pk.Format == "binary" {
			mode = 0o755
		}
		return safeRootCopyRegularFile(dirRoot, src, targetRel, mode, -1, -1)
	}
	a.info(proto.EvSoftware, name, "解压安装包")
	if intoRel != "" {
		if err := safeRootEnsureDir(dirRoot, intoRel, 0o755, -1, -1, false); err != nil {
			return err
		}
	}
	switch pk.Format {
	case "tar.gz":
		err = extractTarGzStrip(src, dst, pk.Strip)
	case "tar.bz2":
		err = extractTarBz2Strip(src, dst, pk.Strip)
	case "tar.zst":
		err = extractTarZstStrip(src, dst, pk.Strip)
	case "tar":
		err = extractTarStrip(src, dst, pk.Strip)
	case "zip":
		err = extractZip(src, dst, pk.Strip)
	case "tar.xz":
		if _, e := a.Sys.Shell("command -v xz", 10*time.Second); e != nil {
			return errors.New("服务器上没有 xz，解不开 .tar.xz：先安装 xz（yum install -y xz 或 apt install -y xz-utils）")
		}
		err = a.extractTarXzStrip(src, dst, pk.Strip)
	}
	if err != nil {
		return fmt.Errorf("解压失败：%v", err)
	}
	if pk.Check != "" {
		checkRel, cerr := safeCleanRel(pk.Check)
		if cerr != nil {
			return fmt.Errorf("安装包校验路径无效：%w", cerr)
		}
		if intoRel != "" {
			checkRel = joinRootRel(intoRel, checkRel)
		}
		if _, err := dirRoot.Stat(checkRel); err != nil {
			return fmt.Errorf("安装包里没有 %s：不是这个软件的安装包？", pk.Check)
		}
	}
	return nil
}

// archivePath 去掉前 strip 层目录后的相对路径；越界或 strip 非法的返回错误，去完为空的返回空。
func archivePath(name string, strip int) (string, error) {
	if strip < 0 || strip > maxPackageStrip {
		return "", fmt.Errorf("压缩包剥离层数无效：%d", strip)
	}
	n := path.Clean(strings.TrimPrefix(name, "./"))
	if path.IsAbs(n) || n == ".." || strings.HasPrefix(n, "../") {
		return "", fmt.Errorf("压缩包里有越界路径：%s", name)
	}
	parts := strings.Split(n, "/")
	if len(parts) <= strip {
		return "", nil
	}
	rest := strings.Join(parts[strip:], "/")
	if rest == ".." || strings.HasPrefix(rest, "../") {
		return "", fmt.Errorf("压缩包里有越界路径：%s", name)
	}
	return rest, nil
}

func (a *Agent) extractTarXzStrip(src, dst string, strip int) error {
	pr, pw := io.Pipe()
	pipeErrCh := make(chan error, 1)
	go func() {
		err := a.Sys.Pipe("xz -dc -- "+shellQuote(src), nil, nil, pw, 10*time.Minute)
		_ = pw.CloseWithError(err)
		pipeErrCh <- err
	}()
	extractErr := extractTarReader(tar.NewReader(pr), dst, strip)
	if extractErr != nil {
		_ = pr.CloseWithError(extractErr)
		<-pipeErrCh
		return extractErr
	}
	if err := drainGzipTrailer(pr); err != nil {
		_ = pr.CloseWithError(err)
		<-pipeErrCh
		return err
	}
	_ = pr.Close()
	return <-pipeErrCh
}

// extractTarGzStrip 解开 tar.gz（去掉前 strip 层目录），保留可执行位与目录内的符号链接；越界的一律拒绝。
func extractTarGzStrip(src, dst string, strip int) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := extractTarReader(tar.NewReader(gz), dst, strip); err != nil {
		return err
	}
	return drainGzipTrailer(gz)
}

func extractTarBz2Strip(src, dst string, strip int) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return extractTarReader(tar.NewReader(bzip2.NewReader(f)), dst, strip)
}

func extractTarZstStrip(src, dst string, strip int) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		return err
	}
	defer zr.Close()
	return extractTarReader(tar.NewReader(zr), dst, strip)
}

func extractTarStrip(src, dst string, strip int) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return extractTarReader(tar.NewReader(f), dst, strip)
}

func extractTarReader(tr *tar.Reader, dst string, strip int) error {
	return extractTarSafe(tr, dst, safeExtractOptions{
		strip:         strip,
		allowDangling: true,
	})
}

// extractZip 解开 zip（去掉前 strip 层目录），并安全展开目录内的相对符号链接。
func extractZip(src, dst string, strip int) error {
	return extractZipSafe(src, dst, safeExtractOptions{
		strip:         strip,
		allowDangling: true,
	})
}

func validSoftwareLogPath(dir, p string) bool {
	if p == "" || hasControlChar(p) || strings.ContainsAny(p, " \t\v\f\r\n\x00'\"{}#") {
		return false
	}
	for _, r := range p {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return inDir(dir, p) || hostingPathWithin(dir, p)
}

// writeFiles 在 os.OpenRoot(pl.Dir) 约束下写 at 阶段的文件，拒绝任何中间或目标符号链接逃逸，
// 就绪后（ready）写入的文件在关闭前通过 fd 设置运行用户属主。
func (a *Agent) writeFiles(pl *proto.SoftwarePlan, at string) error {
	var todo []proto.PlanFile
	for _, f := range pl.Files {
		fa := f.At
		if fa == "" {
			fa = "install"
		}
		if fa == at {
			todo = append(todo, f)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	root, err := safeOpenRoot(pl.Dir)
	if err != nil {
		return fmt.Errorf("安装目录 %s 无效：%w", pl.Dir, err)
	}
	defer root.Close()

	realSys := isRealSystem(a.Sys)
	rootUID, rootGID := -1, -1
	fakeUID, fakeGID := -1, -1
	if at == "ready" {
		if uid, gid, uerr := a.Sys.LookupUser(pl.User); uerr == nil {
			fakeUID, fakeGID = uid, gid
			if realSys && os.Geteuid() == 0 {
				rootUID, rootGID = uid, gid
			}
		}
	}
	for _, f := range todo {
		if !inDir(pl.Dir, f.Path) {
			return fmt.Errorf("文件只能写在安装目录下：%s", f.Path)
		}
		rel, err := safeCleanRel(strings.TrimPrefix(f.Path, pl.Dir+"/"))
		if err != nil {
			return fmt.Errorf("写 %s 失败：%v", f.Path, err)
		}
		mode := os.FileMode(f.Mode)
		if mode == 0 {
			mode = 0o640
		}
		parent, _ := splitRootParent(rel)
		if parent != "." {
			if err := safeRootEnsureDir(root, parent, 0o755, rootUID, rootGID, false); err != nil {
				return fmt.Errorf("准备目录 %s 失败：%v", f.Path, err)
			}
		}
		if st, lerr := root.Lstat(rel); lerr == nil && st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("拒绝写入符号链接文件：%s", f.Path)
		}
		if err := safeRootWriteFile(root, rel, []byte(f.Content), mode&0o777, rootUID, rootGID); err != nil {
			return fmt.Errorf("写 %s 失败：%v", f.Path, err)
		}
		if at == "ready" && !realSys && fakeUID >= 0 {
			a.Sys.Lchown(f.Path, fakeUID, fakeGID)
		}
	}
	return nil
}

// runSteps 执行 at 阶段的步骤；soft 的失败只提示（加到 notes），它要设置的参数记进 unset。
func (a *Agent) runSteps(pl *proto.SoftwarePlan, at string, notes, unset *[]string) error {
	for _, s := range pl.Steps {
		sa := s.At
		if sa == "" {
			sa = "prepare"
		}
		if sa != at {
			continue
		}
		var err error
		if s.HTTP != nil {
			err = a.stepHTTP(s.HTTP)
		} else {
			timeout := time.Duration(s.Timeout) * time.Second
			if timeout <= 0 {
				timeout = 10 * time.Minute
			}
			var out string
			out, err = a.Sys.Shell(proxyEnvPrefix(pl)+"cd "+shellQuote(pl.Dir)+" && { "+s.Run+"\n} 2>&1", timeout)
			if err != nil {
				lines := splitLines(strings.TrimSpace(out))
				if len(lines) > 10 {
					lines = lines[len(lines)-10:]
				}
				if len(lines) > 0 {
					err = fmt.Errorf("%v：%s", err, strings.Join(lines, " / "))
				}
			}
		}
		if err == nil {
			continue
		}
		if s.Soft != "" {
			a.warn(proto.EvWarn, pl.Name, "%s（%v）", s.Soft, err)
			if notes != nil {
				*notes = append(*notes, s.Soft)
			}
			if unset != nil && s.Sets != "" {
				*unset = append(*unset, s.Sets)
			}
			continue
		}
		if s.Error != "" {
			return fmt.Errorf("%s（%v）", s.Error, err)
		}
		return fmt.Errorf("执行失败：%s（%v）", firstLine(s.Run), err)
	}
	return nil
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if len(l) > 120 {
		l = l[:120] + "…"
	}
	return l
}

// stepHTTP 就绪后调用接口（只能调本机）。
func (a *Agent) stepHTTP(h *proto.PlanHTTP) error {
	u, err := stepURL(h.Post)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	var token string
	if login := h.Login; login != nil {
		loginURL, err := stepURL(login.Post)
		if err != nil || loginURL.Scheme != u.Scheme || loginURL.Host != u.Host || login.ResponseField == "" || login.Login != nil {
			return errors.New("登录和调用必须使用同一本机接口地址，并指定令牌字段")
		}
		token, err = a.postStepHTTP(client, login, "")
		if err != nil {
			return fmt.Errorf("调用接口前登录失败：%w", err)
		}
	}
	_, err = a.postStepHTTP(client, h, token)
	return err
}

func stepURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		return nil, errors.New("只能调用本机的 HTTP 或 HTTPS 接口")
	}
	return u, nil
}

func (a *Agent) postStepHTTP(client *http.Client, h *proto.PlanHTTP, token string) (string, error) {
	form := url.Values{}
	for k, v := range h.Form {
		form.Set(k, v)
	}
	body := form.Encode()
	deadline := a.Sys.Now().Add(time.Duration(h.Retry) * time.Second)
	for {
		req, err := http.NewRequest(http.MethodPost, h.Post, strings.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if token != "" {
			req.Header.Set("accessToken", token)
		}
		resp, err := client.Do(req)
		if err == nil {
			var value string
			if resp.StatusCode/100 == 2 {
				value, err = readResponseField(resp.Body, h.ResponseField)
			} else {
				err = fmt.Errorf("%s 返回 %d", h.Post, resp.StatusCode)
			}
			resp.Body.Close()
			if err == nil {
				return value, nil
			}
		}
		if !a.Sys.Now().Before(deadline) {
			return "", err
		}
		a.Sys.Sleep(2 * time.Second)
	}
}

func readResponseField(body io.Reader, field string) (string, error) {
	if field == "" {
		return "", nil
	}
	var response map[string]json.RawMessage
	var value string
	if err := json.NewDecoder(io.LimitReader(body, 64<<10)).Decode(&response); err != nil ||
		json.Unmarshal(response[field], &value) != nil || value == "" {
		return "", fmt.Errorf("接口未返回有效的 %s 字段", field)
	}
	return value, nil
}

// swUnitText 软件的 systemd 单元（环境变量统一指向 root 独占目录 <ferryDir>/software/env/<name>.env）。
func (a *Agent) swUnitText(pl *proto.SoftwarePlan) string {
	var b strings.Builder
	svcType := pl.ServiceType
	if svcType == "" {
		svcType = "simple"
	}
	fmt.Fprintf(&b, "%s（软件 %s）\n", ManagedMarker, pl.Name)
	fmt.Fprintf(&b, "[Unit]\nDescription=%s %s (%s)\nAfter=network.target\n\n[Service]\nType=%s\n", pl.Title, pl.Version, pl.Name, svcType)
	fmt.Fprintf(&b, "User=%s\n", pl.User)
	if pl.Workdir != "" {
		fmt.Fprintf(&b, "WorkingDirectory=%s\n", pl.Workdir)
	}
	if len(pl.Env) > 0 {
		fmt.Fprintf(&b, "EnvironmentFile=%s\n", filepath.ToSlash(a.swEnvPath(pl.Name)))
	}
	// systemd 会把 % 当说明符：写成 %%
	fmt.Fprintf(&b, "ExecStart=%s\n", strings.ReplaceAll(pl.Exec, "%", "%%"))
	if pl.Hosting != nil {
		fmt.Fprintf(&b, "ExecReload=/bin/kill -HUP $MAINPID\n")
	}
	lowPort := pl.Hosting != nil // 共享 nginx 后续添加的站点可能使用 80 / 443。
	for _, ports := range [][]int{pl.Ports, pl.UDPPorts} {
		for _, port := range ports {
			if port < 1024 {
				lowPort = true
			}
		}
	}
	if lowPort {
		b.WriteString("AmbientCapabilities=CAP_NET_BIND_SERVICE\n")
	}
	b.WriteString("Restart=on-failure\nRestartSec=5\nLimitNOFILE=65535\nSuccessExitStatus=143\nTimeoutStopSec=60\n\n[Install]\nWantedBy=multi-user.target\n")
	return b.String()
}

// setProperties 改配置文件里的项（sep 为 = 或空格）：有这一行就替换，没有就加在最后。
func setProperties(file, sep string, kv map[string]string) error {
	if sep == "" {
		sep = "="
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	lines := strings.Split(string(b), "\n")
	done := map[string]bool{}
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		var k string
		if sep == "=" {
			k, _, _ = strings.Cut(t, "=")
		} else {
			k, _, _ = strings.Cut(t, " ")
		}
		k = strings.TrimSpace(k)
		if v, want := kv[k]; want {
			lines[i] = k + sep + v
			done[k] = true
		}
	}
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !done[k] {
			lines = append(lines, k+sep+kv[k])
		}
	}
	fi, _ := os.Stat(file)
	mode := os.FileMode(0o640)
	if fi != nil {
		mode = fi.Mode().Perm()
	}
	return os.WriteFile(file, []byte(strings.Join(lines, "\n")), mode)
}

// ---------------------------------------------------------------- 启停、卸载、日志

func (a *Agent) swcontrol() int {
	in, err := a.loadInstance(a.req.Instance)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	action := a.req.Action
	if action != "start" && action != "stop" && action != "restart" {
		return a.result(proto.CodeBadInput, "未知操作："+action, nil)
	}
	if action != "stop" {
		unitText, _ := os.ReadFile(a.unitPath(in.Unit))
		if err := a.verifyInstanceEnvSafe(in.Name, in.Dir, string(unitText)); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
	}
	label := map[string]string{"start": "启动", "stop": "停止", "restart": "重启"}[action]
	a.info(proto.EvSoftware, in.Name, "%s %s", label, in.Unit)
	// 停止时同时取消开机自启（是有意停的：重启服务器后也不启动，告警也不报）；启动时恢复开机自启
	args := []string{action, in.Unit}
	switch action {
	case "stop":
		args = []string{"disable", "--now", in.Unit}
	case "start":
		args = []string{"enable", "--now", in.Unit}
	}
	if err := a.Sys.Systemctl(args...); err != nil {
		a.fail(proto.EvFail, in.Name, "%v", err)
		if action != "stop" {
			if seBlock := a.instSELinuxDiag("swcontrol", in); seBlock != nil {
				return a.result(proto.CodeFailed, err.Error(), proto.FailDetail{SELinux: seBlock})
			}
		}
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	if action != "stop" {
		spec := readySpecForInstance(in, 240)
		if err := a.waitReady(spec, in.Unit); err != nil {
			a.diag(spec, in.Unit)
			if seBlock := a.instSELinuxDiag("swcontrol", in); seBlock != nil {
				return a.result(proto.CodeFailed, err.Error(), proto.FailDetail{SELinux: seBlock})
			}
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
	}
	return a.result(proto.CodeOK, "", nil)
}

func (a *Agent) swremove() int {
	in, err := a.loadInstance(a.req.Instance)
	if err != nil {
		if k, kerr := a.loadKept(a.req.Instance); kerr == nil {
			return a.removeKept(k)
		}
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	if in.Hosting != nil {
		hostUnlock, err := a.Sys.Lock(filepath.Join(a.swDir(), "nginx-"+in.Name+".lock"), 30*time.Second)
		if err != nil {
			return a.result(proto.CodeLocked, err.Error(), nil)
		}
		defer hostUnlock()
		sites, _ := filepath.Glob(filepath.Join(in.Hosting.Sites, "*.conf"))
		if len(sites) > 0 {
			return a.result(proto.CodeBadInput, "此 nginx 仍有项目站点，请先停用或迁移站点后再卸载", nil)
		}
	}
	unlock, err := a.Sys.Lock(a.swLock(), 10*time.Minute)
	if err != nil {
		return a.result(proto.CodeLocked, "另一个安装 / 卸载正在进行："+err.Error(), nil)
	}
	defer unlock()
	a.info(proto.EvSoftware, in.Name, "停止并删除系统服务 %s", in.Unit)
	unitText, _ := os.ReadFile(a.unitPath(in.Unit))
	rotateText := ""
	if in.Logrotate != "" {
		if b, err := os.ReadFile(in.Logrotate); err == nil {
			rotateText = string(b)
		}
	}
	stopErr := a.Sys.Systemctl("disable", "--now", in.Unit)
	// 确认停下来了才删：还在运行时删目录，数据会在使用中被删掉（单元文件已经不在、停止报错但进程已退出的可以继续）
	if p := a.Sys.UnitProps(in.Unit); isRunning(p) || p.Active == "deactivating" || p.PID != 0 {
		why := ""
		if stopErr != nil {
			why = "：" + stopErr.Error()
		}
		msg := fmt.Sprintf("%s 没有停下来（%s/%s）%s。没有删除任何东西，查看日志处理后再卸载", in.Unit, p.Active, p.Sub, why)
		a.fail(proto.EvFail, in.Name, "%s", msg)
		return a.result(proto.CodeFailed, msg, nil)
	}
	if a.ferryUnitFile(in.Unit) {
		if err := os.Remove(a.unitPath(in.Unit)); err != nil {
			msg := fmt.Sprintf("删除系统服务 %s 失败：%v。安装记录保留，可以再卸载一次", in.Unit, err)
			a.fail(proto.EvFail, in.Name, "%s", msg)
			return a.result(proto.CodeFailed, msg, nil)
		}
	}
	a.Sys.Systemctl("daemon-reload")
	a.undoSELinux(in.Name, in.SELinux)
	removeLogrotate(in.Logrotate)
	if a.req.Purge {
		a.info(proto.EvSoftware, in.Name, "删除安装目录 %s（含数据）", in.Dir)
		if err := os.RemoveAll(in.Dir); err != nil {
			msg := fmt.Sprintf("删除 %s 失败：%v。服务已停止并删除，安装记录保留，处理后可以再卸载一次", in.Dir, err)
			a.fail(proto.EvFail, in.Name, "%s", msg)
			return a.result(proto.CodeFailed, msg, nil)
		}
		_ = a.removeManagedSwEnv(in.Name)
	} else {
		// 记下原来的记录、系统服务：以后可以在「软件」里恢复
		k := proto.KeptSoftware{SoftwareInstance: *in, RemovedAt: a.Sys.Now(), UnitText: string(unitText), LogrotateText: rotateText}
		b, _ := json.MarshalIndent(k, "", "  ")
		os.MkdirAll(a.keptDir(), 0o755)
		if err := writeFileAtomic(a.keptFile(in.Name), b, 0o644); err != nil {
			a.warn(proto.EvWarn, in.Name, "记下保留的数据失败（%v）：以后不能在 Ferry 里恢复，目录 %s 还在", err, in.Dir)
		}
		a.info(proto.EvSoftware, in.Name, "安装目录 %s（含数据）保留：以后可以在「软件」里恢复，或删掉数据", in.Dir)
	}
	if len(in.Packages) > 0 {
		a.info(proto.EvSoftware, in.Name, "从软件源装的 %s 没有删除（可能还有别的程序在用），不需要的话手动卸载", strings.Join(in.Packages, " "))
	}
	if err := os.Remove(a.instFile(in.Name)); err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	a.info(proto.EvSoftware, in.Name, "已卸载")
	return a.result(proto.CodeOK, "", nil)
}

// removeKept 删掉卸载时保留的数据（安装目录）和记录；只是 purge 时才删目录。
func (a *Agent) removeKept(k *proto.KeptSoftware) int {
	if !a.req.Purge {
		return a.result(proto.CodeBadInput, fmt.Sprintf("%s 已经卸载了（保留着数据 %s）：要删掉数据的话选「连数据一起删除」", k.Name, k.Dir), nil)
	}
	unlock, err := a.Sys.Lock(a.swLock(), 10*time.Minute)
	if err != nil {
		return a.result(proto.CodeLocked, "另一个安装 / 卸载正在进行："+err.Error(), nil)
	}
	defer unlock()
	if _, err := os.Stat(a.instFile(k.Name)); err == nil {
		return a.result(proto.CodeBadInput, k.Name+" 已经恢复了：先卸载它", nil)
	}
	a.info(proto.EvSoftware, k.Name, "删除保留的安装目录 %s（含数据）", k.Dir)
	if err := os.RemoveAll(k.Dir); err != nil {
		msg := fmt.Sprintf("删除 %s 失败：%v", k.Dir, err)
		a.fail(proto.EvFail, k.Name, "%s", msg)
		return a.result(proto.CodeFailed, msg, nil)
	}
	_ = a.removeManagedSwEnv(k.Name)
	os.Remove(a.keptFile(k.Name))
	a.info(proto.EvSoftware, k.Name, "已删除")
	return a.result(proto.CodeOK, "", nil)
}

func (a *Agent) swlogs() int {
	in, err := a.loadInstance(a.req.Instance)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	n := a.req.Lines
	if n <= 0 || n > 5000 {
		n = 200
	}
	if a.req.LogMain {
		if len(in.Logs) == 0 {
			return a.result(proto.CodeFailed, "这个软件没有单独的日志文件：看系统服务输出", nil)
		}
		f := in.Logs[0]
		if !validSoftwareLogPath(in.Dir, f) {
			return a.result(proto.CodeBadInput, "日志路径不在安装目录内："+f, nil)
		}
		rel, err := filepath.Rel(in.Dir, f)
		if err != nil {
			return a.result(proto.CodeBadInput, "日志路径无效："+f, nil)
		}
		displayPath := f
		if hasGlob(f) {
			matchedRel, gerr := newestGlobInDir(in.Dir, rel)
			if gerr != nil {
				return a.result(proto.CodeFailed, "读 "+f+" 失败："+gerr.Error(), nil)
			}
			rel = matchedRel
			displayPath = filepath.ToSlash(filepath.Join(in.Dir, filepath.FromSlash(matchedRel)))
		}
		fh, err := openRegular(in.Dir, rel)
		if err != nil {
			return a.result(proto.CodeFailed, "读 "+displayPath+" 失败："+err.Error(), nil)
		}
		defer fh.Close()
		text := tailOpenFile(fh, n)
		if text.Lines == nil {
			text.Lines = []string{}
		}
		return a.result(proto.CodeOK, displayPath, text)
	}
	lines := a.Sys.Journal(in.Unit, n, time.Time{})
	return a.result(proto.CodeOK, "journalctl -u "+in.Unit, proto.LogText{Lines: lines, Truncated: len(lines) >= n})
}

// newestGlobInDir 在 os.OpenRoot(base) 约束下安全展开相对通配符路径，
// 跳过所有符号链接目录/文件及应用密钥文件，返回最近修改的普通文件相对路径。
func newestGlobInDir(base, relPattern string) (string, error) {
	cleanPat, err := safeCleanRel(filepath.ToSlash(relPattern))
	if err != nil {
		return "", errors.New("日志路径不在安装目录内")
	}
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("没有这个日志文件：%w", os.ErrNotExist)
		}
		return "", err
	}
	root, err := os.OpenRoot(realBase)
	if err != nil {
		return "", err
	}
	defer root.Close()

	segs := strings.Split(cleanPat, "/")
	for _, seg := range segs {
		if _, merr := path.Match(seg, ""); merr != nil {
			return "", fmt.Errorf("日志通配符无效：%w", merr)
		}
	}

	const maxEntries = 10000
	visited := 0
	bestRel := ""
	bestMTime := int64(0)

	var walk func(curDir string, idx int) error
	walk = func(curDir string, idx int) error {
		if idx >= len(segs) || visited >= maxEntries {
			return nil
		}
		seg := segs[idx]
		last := idx == len(segs)-1
		if !hasGlob(seg) {
			next := joinRootRel(curDir, seg)
			st, lerr := root.Lstat(next)
			if lerr != nil {
				return nil
			}
			if st.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			if last {
				if !st.Mode().IsRegular() || isAppSecretsFile(filepath.Join(realBase, filepath.FromSlash(next))) {
					return nil
				}
				if t := st.ModTime().UnixNano(); bestRel == "" || t > bestMTime || (t == bestMTime && next > bestRel) {
					bestRel, bestMTime = next, t
				}
				return nil
			}
			if !st.IsDir() {
				return nil
			}
			return walk(next, idx+1)
		}
		openDir := curDir
		if openDir == "" {
			openDir = "."
		}
		df, oerr := root.Open(openDir)
		if oerr != nil {
			return nil
		}
		ents, rerr := df.ReadDir(-1)
		df.Close()
		if rerr != nil {
			return nil
		}
		for _, e := range ents {
			visited++
			if visited > maxEntries {
				break
			}
			name := e.Name()
			ok, merr := path.Match(seg, name)
			if merr != nil || !ok {
				continue
			}
			next := joinRootRel(curDir, name)
			st, lerr := root.Lstat(next)
			if lerr != nil || st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if last {
				if !st.Mode().IsRegular() || isAppSecretsFile(filepath.Join(realBase, filepath.FromSlash(next))) {
					continue
				}
				if t := st.ModTime().UnixNano(); bestRel == "" || t > bestMTime || (t == bestMTime && next > bestRel) {
					bestRel, bestMTime = next, t
				}
				continue
			}
			if st.IsDir() {
				if err := walk(next, idx+1); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := walk("", 0); err != nil {
		return "", err
	}
	if bestRel == "" {
		return "", fmt.Errorf("没有匹配到日志文件：%w", os.ErrNotExist)
	}
	return bestRel, nil
}
