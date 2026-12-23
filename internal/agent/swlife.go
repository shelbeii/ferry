package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

// Ferry 装的软件装好以后：日志轮转、卸载时保留数据（以后能恢复）、升级、最近一次安装的结果。
//
//	<ferryDir>/software/.kept/<名称>.json      卸载时保留了数据的：原来的记录、单元、日志轮转配置
//	<ferryDir>/software/.last-install.json   最近一次安装的结果（连接断开时本机没拿到，回来能看到）
//	/etc/logrotate.d/ferry-<名称>            日志按天轮转（模板写了 logrotate 的）

// logrotateDir 日志轮转配置的目录（测试时替换）。
var logrotateDir = "/etc/logrotate.d"

func (a *Agent) keptDir() string             { return filepath.Join(a.swDir(), ".kept") }
func (a *Agent) keptFile(name string) string { return filepath.Join(a.keptDir(), name+".json") }
func (a *Agent) lastInstallFile() string     { return filepath.Join(a.swDir(), ".last-install.json") }
func swLogrotateFile(name string) string     { return filepath.Join(logrotateDir, "ferry-"+name) }
func swOldDir(dir string) string             { return filepath.Join(dir, ".ferry-old") }
func (a *Agent) loadKept(name string) (*proto.KeptSoftware, error) {
	if !reInstName.MatchString(name) {
		return nil, fmt.Errorf("名称无效：%q", name)
	}
	b, err := os.ReadFile(a.keptFile(name))
	if err != nil {
		return nil, fmt.Errorf("服务器上没有卸载时保留了数据的 %s", name)
	}
	var k proto.KeptSoftware
	if err := json.Unmarshal(b, &k); err != nil || k.Name != name || validInstallDir(k.Dir) != nil {
		return nil, fmt.Errorf("%s 的保留记录无效", name)
	}
	return &k, nil
}

// keptList 卸载时保留了数据的软件（目录已经被手动删掉的不列）。
func (a *Agent) keptList() []proto.KeptSoftware {
	ents, _ := os.ReadDir(a.keptDir())
	var out []proto.KeptSoftware
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		if k, err := a.loadKept(name); err == nil {
			if _, err := os.Stat(k.Dir); err == nil {
				k.UnitText, k.LogrotateText = "", ""
				out = append(out, *k)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// saveLastInstall 记下这次安装的结果。
func (a *Agent) saveLastInstall(name string, ok bool, msg string) {
	if !reInstName.MatchString(name) {
		return
	}
	b, _ := json.Marshal(proto.SwLastInstall{Name: name, OK: ok, Msg: msg, Time: a.Sys.Now()})
	writeFileAtomic(a.lastInstallFile(), b, 0o644)
}

func (a *Agent) lastInstall() *proto.SwLastInstall {
	b, err := os.ReadFile(a.lastInstallFile())
	if err != nil {
		return nil
	}
	var l proto.SwLastInstall
	if json.Unmarshal(b, &l) != nil {
		return nil
	}
	return &l
}

// ---------------------------------------------------------------- 日志轮转

// logrotateText 日志按天轮转：留 14 天、压缩，超过 100 MB 提前轮转；copytruncate 不用通知软件重新打开日志。
func logrotateText(name string, logs []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s（软件 %s）：日志按天轮转，卸载时删除\n", ManagedMarker, name)
	b.WriteString(strings.Join(logs, " "))
	b.WriteString(" {\n    daily\n    rotate 14\n    maxsize 100M\n    missingok\n    notifempty\n    compress\n    delaycompress\n    copytruncate\n}\n")
	return b.String()
}

// swLogrotate 写日志轮转配置；服务器上没有 logrotate 时跳过。返回写好的文件。
func (a *Agent) swLogrotate(name string, logs []string) string {
	if len(logs) == 0 {
		return ""
	}
	if fi, err := os.Stat(logrotateDir); err != nil || !fi.IsDir() {
		a.info(proto.EvSoftware, name, "服务器上没有 logrotate：日志不会自动轮转，留意 %s 的大小", strings.Join(logs, " "))
		return ""
	}
	f := swLogrotateFile(name)
	if err := writeFileAtomic(f, []byte(logrotateText(name, logs)), 0o644); err != nil {
		a.warn(proto.EvWarn, name, "写日志轮转配置 %s 失败：%v", f, err)
		return ""
	}
	a.info(proto.EvSoftware, name, "日志按天轮转（留 14 天）：%s", f)
	return f
}

// removeLogrotate 删掉 Ferry 写的日志轮转配置。
func removeLogrotate(f string) {
	if f == "" || filepath.Dir(f) != logrotateDir {
		return
	}
	if b, err := os.ReadFile(f); err == nil && strings.HasPrefix(string(b), "# "+ManagedMarker) {
		os.Remove(f)
	}
}

// ---------------------------------------------------------------- 看记录、恢复

// swinfo Ferry 装的软件的记录（升级、设置备份时用）；没有时看卸载时保留了数据的。
func (a *Agent) swinfo() int {
	if in, err := a.loadInstance(a.req.Instance); err == nil {
		return a.result(proto.CodeOK, "", in)
	}
	if k, err := a.loadKept(a.req.Instance); err == nil {
		return a.result(proto.CodeOK, "kept", k.SoftwareInstance)
	}
	return a.result(proto.CodeBadInput, "服务器上没有 Ferry 安装的 "+a.req.Instance, nil)
}

// swrestore 恢复卸载时保留了数据的软件：照原样写回系统服务，启动、等就绪，写回安装记录。
func (a *Agent) swrestore() int {
	name := a.req.Instance
	k, err := a.loadKept(name)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	unlock, err := a.Sys.Lock(a.swLock(), 10*time.Minute)
	if err != nil {
		return a.result(proto.CodeLocked, "另一个安装 / 卸载正在进行："+err.Error(), nil)
	}
	defer unlock()
	fail := func(format string, args ...any) int {
		msg := fmt.Sprintf(format, args...)
		a.fail(proto.EvFail, name, "%s", msg)
		if a.lastSELinux != nil {
			return a.result(proto.CodeFailed, msg, proto.FailDetail{SELinux: a.lastSELinux})
		}
		return a.result(proto.CodeFailed, msg, nil)
	}
	unit := swUnit(name)
	if _, err := os.Stat(a.instFile(name)); err == nil {
		return fail("已经有名为 %s 的软件了：先卸载它再恢复", name)
	}
	if _, err := os.Stat(a.unitPath(unit)); err == nil {
		return fail("服务器上已有系统服务 %s：先删掉它再恢复", unit)
	}
	if _, err := os.Stat(k.Dir); err != nil {
		return fail("保留的安装目录 %s 已经不在了：恢复不了", k.Dir)
	}
	if !strings.HasPrefix(k.UnitText, ManagedMarker) {
		return fail("%s 的保留记录里没有系统服务：恢复不了", name)
	}
	if _, _, err := a.Sys.LookupUser(k.User); err != nil {
		return fail("运行用户 %s 已经不在了：恢复不了（%v）", k.User, err)
	}
	inUse, udpInUse, users := listeningPorts(), listeningUDP(), a.swPortUsers(name)
	for _, p := range k.AllPorts {
		if who := users["tcp/"+strconv.Itoa(p)]; who != "" || inUse[p] {
			return fail("端口 %d 现在被%s占用了：先停掉它再恢复", p, orText(who, "别的程序"))
		}
	}
	for _, p := range k.UDPPorts {
		if who := users["udp/"+strconv.Itoa(p)]; who != "" || udpInUse[p] {
			return fail("UDP 端口 %d 现在被%s占用了：先停掉它再恢复", p, orText(who, "别的程序"))
		}
	}
	a.info(proto.EvSoftware, name, "恢复 %s（%s）", strings.TrimSpace(k.Title+" "+k.Version), k.Dir)
	in := k.SoftwareInstance
	ok := false
	defer func() {
		if ok {
			return
		}
		a.Sys.Systemctl("disable", "--now", unit)
		a.undoSELinux(name, in.SELinux)
		removeLogrotate(in.Logrotate)
		if a.ferryUnitFile(unit) {
			os.Remove(a.unitPath(unit))
			a.Sys.Systemctl("daemon-reload")
		}
	}()
	if k.SELinux != nil || strings.HasPrefix(k.Dir, "/home/") {
		var types *proto.PlanSELinux
		if k.SELinux != nil {
			types = k.SELinux.Types
		}
		var env map[string]string
		if _, err := os.Stat(swEnvFile(k.Dir)); err == nil {
			env = map[string]string{"_": ""}
		}
		pl := &proto.SoftwarePlan{Name: name, Dir: k.Dir, Ports: k.AllPorts, Exec: lastUnitValue(k.UnitText, "ExecStart"), Env: env, SELinux: types}
		in.SELinux, _ = a.swSELinux(pl)
		if in.SELinux != nil && types != nil {
			in.SELinux.Types = types
		}
	}
	in.Logrotate = ""
	if k.LogrotateText != "" {
		in.Logrotate = a.swLogrotate(name, k.Logs)
	}
	if err := writeFileAtomic(a.unitPath(unit), []byte(k.UnitText), 0o644); err != nil {
		return fail("写系统服务失败：%v", err)
	}
	if err := a.Sys.Systemctl("daemon-reload"); err != nil {
		return fail("%v", err)
	}
	a.info(proto.EvStart, name, "启动 %s", unit)
	if err := a.Sys.Systemctl("enable", "--now", unit); err != nil {
		a.instSELinuxDiag("swrestore", &in)
		return fail("%v", err)
	}
	spec := readySpecForInstance(&in, 300)
	if err := a.waitReady(spec, unit); err != nil {
		a.diag(spec, unit)
		if a.instSELinuxDiag("swrestore", &in) == nil {
			a.selinuxHint(name)
		}
		return fail("恢复后启动失败：%v", err)
	}
	b, _ := json.MarshalIndent(in, "", "  ")
	if err := writeFileAtomic(a.instFile(name), b, 0o644); err != nil {
		return fail("写安装记录失败：%v", err)
	}
	os.Remove(a.keptFile(name))
	ok = true
	a.info(proto.EvReady, name, "%s 已恢复并启动", strings.TrimSpace(k.Title+" "+k.Version))
	return a.result(proto.CodeOK, "", in)
}

func orText(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// ---------------------------------------------------------------- 升级

// validKeep 升级时带过去的路径：安装目录下的相对路径。
func validKeep(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && path.Clean(p) == p && p != "." && p != ".." && !strings.HasPrefix(p, "../")
}

// swupgrade 换成新版本的程序：停下 → 旧程序挪到 .ferry-old → 放上新的 → 配置、数据（Keep）挪过去 → 启动、等就绪。
// 起不来时换回旧的程序再启动。数据目录不动（数据库新版本启动时自己升级数据）。
func (a *Agent) swupgrade() int {
	pl := a.req.Install
	if pl == nil || pl.Package == nil {
		return a.result(proto.CodeBadInput, "缺少新版本的安装包", nil)
	}
	in, err := a.loadInstance(pl.Name)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	pk := pl.Package
	if !reSafe.MatchString(pk.File) || !zipx.IsSHA256(pk.SHA256) || (pl.Version != "" && !reSwVersion.MatchString(pl.Version)) {
		return a.result(proto.CodeBadInput, "安装包信息无效", nil)
	}
	into := pk.Into
	if into == "" && (pk.Format == "jar" || pk.Format == "binary") {
		into = pk.File
	}
	if !validKeep(into) {
		return a.result(proto.CodeBadInput, "这个软件的程序直接放在安装目录里，和配置、数据混在一起：不能自动升级", nil)
	}
	for _, k := range pl.Keep {
		if !validKeep(k) {
			return a.result(proto.CodeBadInput, fmt.Sprintf("要带过去的路径无效：%q", k), nil)
		}
	}
	stage := ""
	if !pk.Cached {
		stage = filepath.Clean(a.req.Stage)
		if filepath.Dir(stage) != a.incomingDir() {
			return a.result(proto.CodeBadInput, "上传目录不在 "+a.incomingDir()+" 下", nil)
		}
		defer a.finishUpload(stage)
	}
	unlock, err := a.Sys.Lock(a.swLock(), 10*time.Minute)
	if err != nil {
		return a.result(proto.CodeLocked, "另一个安装 / 卸载正在进行："+err.Error(), nil)
	}
	defer unlock()
	name := in.Name
	fail := func(format string, args ...any) int {
		msg := fmt.Sprintf(format, args...)
		a.fail(proto.EvFail, name, "%s", msg)
		if a.lastSELinux != nil {
			return a.result(proto.CodeFailed, msg, proto.FailDetail{SELinux: a.lastSELinux})
		}
		return a.result(proto.CodeFailed, msg, nil)
	}
	src := filepath.Join(stage, pk.File)
	if pk.Cached {
		src = filepath.Join(a.swCacheDir(), pk.SHA256)
	}
	if got, size, err := zipx.FileSHA256(src); err != nil || got != pk.SHA256 || size != pk.Size {
		os.Remove(filepath.Join(a.swCacheDir(), pk.SHA256))
		return a.result(proto.CodeVerify, "安装包校验失败（传输中损坏），请重试", nil)
	}
	uid, gid, err := a.Sys.LookupUser(in.User)
	if err != nil {
		return fail("运行用户 %s 不在了：%v", in.User, err)
	}
	cur := filepath.Join(in.Dir, filepath.FromSlash(into))
	if _, err := os.Stat(cur); err != nil {
		return fail("找不到现在的程序 %s：不能自动升级", cur)
	}
	oldRoot := swOldDir(in.Dir)
	os.RemoveAll(oldRoot)
	if err := os.MkdirAll(oldRoot, 0o750); err != nil {
		return fail("%v", err)
	}
	old := filepath.Join(oldRoot, filepath.Base(cur))
	a.info(proto.EvSoftware, name, "升级 %s：%s → %s", in.Title, orText(in.Version, "（未知版本）"), pl.Version)

	a.info(proto.EvStop, name, "停止 %s", in.Unit)
	a.Sys.Systemctl("stop", in.Unit)
	if p := a.Sys.UnitProps(in.Unit); isRunning(p) || p.PID != 0 {
		return fail("%s 没有停下来（%s/%s）：没有升级", in.Unit, p.Active, p.Sub)
	}
	if err := os.Rename(cur, old); err != nil {
		a.Sys.Systemctl("start", in.Unit)
		return fail("挪开旧程序失败：%v", err)
	}
	var moved [][2]string // 带过去的：新位置 → 旧位置（换回时挪回去）
	restore := func(why string) int {
		for i := len(moved) - 1; i >= 0; i-- {
			os.MkdirAll(filepath.Dir(moved[i][1]), 0o755)
			os.Rename(moved[i][0], moved[i][1])
		}
		os.RemoveAll(cur)
		if err := os.Rename(old, cur); err != nil {
			return fail("%s；换回旧程序也失败了（%v）：旧程序在 %s", why, err, old)
		}
		os.RemoveAll(oldRoot)
		a.Sys.Systemctl("start", in.Unit)
		spec := readySpecForInstance(in, 300)
		if err := a.waitReady(spec, in.Unit); err != nil {
			return fail("%s；已换回 %s，但它也没能启动：%v", why, in.Version, err)
		}
		return fail("%s；已换回 %s 并启动", why, orText(in.Version, "原来的版本"))
	}
	if err := a.unpack(name, src, in.Dir, &proto.PlanPackage{File: pk.File, Format: pk.Format, Strip: pk.Strip, Into: into, Check: pk.Check}); err != nil {
		return restore(fmt.Sprintf("放上新版本失败：%v", err))
	}
	for _, k := range pl.Keep {
		rel, ok := strings.CutPrefix(k, into+"/")
		if !ok {
			continue // 不在程序目录里的配置、数据没有被挪开，不用带
		}
		from := filepath.Join(old, filepath.FromSlash(rel))
		to := filepath.Join(cur, filepath.FromSlash(rel))
		if _, err := os.Lstat(from); err != nil {
			continue
		}
		os.RemoveAll(to)
		os.MkdirAll(filepath.Dir(to), 0o755)
		if err := os.Rename(from, to); err != nil {
			return restore(fmt.Sprintf("把 %s 带到新版本失败：%v", k, err))
		}
		moved = append(moved, [2]string{to, from})
	}
	if err := a.chownTree(cur, uid, gid); err != nil {
		return restore(fmt.Sprintf("把新程序交给 %s 失败：%v", in.User, err))
	}
	a.restoreSELinuxLabels(in)
	a.info(proto.EvStart, name, "启动 %s", in.Unit)
	a.Sys.Systemctl("start", in.Unit)
	spec := readySpecForInstance(in, 300)
	if err := a.waitReady(spec, in.Unit); err != nil {
		a.diag(spec, in.Unit)
		a.instSELinuxDiag("swupgrade", in)
		a.Sys.Systemctl("stop", in.Unit)
		return restore(fmt.Sprintf("%s 起不来：%v", pl.Version, err))
	}
	os.RemoveAll(oldRoot)
	os.Remove(filepath.Join(a.swCacheDir(), pk.SHA256))
	in.Version = pl.Version
	b, _ := json.MarshalIndent(in, "", "  ")
	if err := writeFileAtomic(a.instFile(name), b, 0o644); err != nil {
		return fail("写安装记录失败：%v", err)
	}
	a.info(proto.EvReady, name, "%s 已升级到 %s", in.Title, pl.Version)
	return a.result(proto.CodeOK, "", in)
}

// ---------------------------------------------------------------- 服务设置编辑（swservice）

// swservice 查看或修改 Ferry 已安装软件的启动命令、环境变量、工作目录、就绪检查与日志路径；
// 修改后自动校验 systemd 单元并重启验证，启动失败时自动回滚回修改前的配置。
func (a *Agent) swservice() int {
	in, err := a.loadInstance(a.req.Instance)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	action := a.req.Action
	if action == "" {
		action = "get"
	}
	switch action {
	case "get":
		unitText, _ := os.ReadFile(a.unitPath(in.Unit))
		execStart := strings.ReplaceAll(lastUnitValue(string(unitText), "ExecStart"), "%%", "%")
		workdir := lastUnitValue(string(unitText), "WorkingDirectory")
		svcType := lastUnitValue(string(unitText), "Type")
		if svcType == "" {
			svcType = in.ServiceType
		}
		if svcType == "" {
			svcType = "simple"
		}
		envMap := readSwEnvFile(swEnvFile(in.Dir))
		readyMode := in.ReadyMode
		if readyMode == "" {
			if in.ReadyPort > 0 {
				readyMode = "tcp"
			} else {
				readyMode = "process"
			}
		}
		return a.result(proto.CodeOK, "", proto.SwServiceView{
			Instance:    in.Name,
			Unit:        in.Unit,
			Dir:         in.Dir,
			User:        in.User,
			Exec:        execStart,
			Workdir:     workdir,
			Env:         envMap,
			ServiceType: svcType,
			ReadyMode:   readyMode,
			ReadyPort:   in.ReadyPort,
			ReadyURL:    in.ReadyURL,
			Logs:        in.Logs,
		})
	case "save":
		ed := a.req.SwServiceEdit
		if ed == nil {
			return a.result(proto.CodeBadInput, "缺少服务修改内容", nil)
		}
		ed.Exec = strings.TrimSpace(ed.Exec)
		if ed.Exec == "" || hasControlChar(ed.Exec) {
			return a.result(proto.CodeBadInput, "启动命令无效", nil)
		}
		if execPath := commandExecutable(sdSplit(ed.Exec)); execPath == "" || strings.HasSuffix(execPath, "/") {
			return a.result(proto.CodeBadInput, "启动命令必须指向程序文件", nil)
		}
		if ed.ServiceType == "" {
			ed.ServiceType = "simple"
		}
		if ed.ServiceType != "simple" && ed.ServiceType != "forking" {
			return a.result(proto.CodeBadInput, "服务类型只能是 simple 或 forking", nil)
		}
		if ed.ReadyMode == "" {
			if ed.ReadyPort > 0 {
				ed.ReadyMode = "tcp"
			} else {
				ed.ReadyMode = "process"
			}
		}
		switch ed.ReadyMode {
		case "tcp":
			if ed.ReadyPort < 1 || ed.ReadyPort > 65535 {
				return a.result(proto.CodeBadInput, fmt.Sprintf("就绪端口无效：%d", ed.ReadyPort), nil)
			}
		case "http":
			if _, err := stepURL(ed.ReadyURL); err != nil {
				return a.result(proto.CodeBadInput, "HTTP 就绪检查地址无效："+err.Error(), nil)
			}
		case "process":
			ed.ReadyPort = 0
		default:
			return a.result(proto.CodeBadInput, "就绪检查模式只能是 tcp、http 或 process", nil)
		}
		if ed.Workdir != "" && (hasControlChar(ed.Workdir) || (!inDir(in.Dir, ed.Workdir) && ed.Workdir != in.Dir)) {
			return a.result(proto.CodeBadInput, "工作目录必须在安装目录内："+ed.Workdir, nil)
		}
		for k, v := range ed.Env {
			if !reEnvKey.MatchString(k) || hasControlChar(v) {
				return a.result(proto.CodeBadInput, fmt.Sprintf("环境变量无效：%q", k), nil)
			}
		}
		cleanLogs := make([]string, 0, len(ed.Logs))
		for _, l := range ed.Logs {
			if l == "" {
				continue
			}
			if !validSoftwareLogPath(in.Dir, l) {
				return a.result(proto.CodeBadInput, "日志文件必须在安装目录内且不含空白或控制字符："+l, nil)
			}
			cleanLogs = append(cleanLogs, l)
		}
		ed.Logs = cleanLogs
		unlock, err := a.Sys.Lock(a.swLock(), 10*time.Minute)
		if err != nil {
			return a.result(proto.CodeLocked, "另一个安装 / 卸载正在进行："+err.Error(), nil)
		}
		defer unlock()

		var seTypes *proto.PlanSELinux
		if in.SELinux != nil {
			seTypes = in.SELinux.Types
		}
		pl := &proto.SoftwarePlan{
			Name:         in.Name,
			Title:        in.Title,
			Version:      in.Version,
			Dir:          in.Dir,
			User:         in.User,
			AllowRoot:    in.User == "root",
			Exec:         ed.Exec,
			Workdir:      ed.Workdir,
			Env:          ed.Env,
			ServiceType:  ed.ServiceType,
			ReadyMode:    ed.ReadyMode,
			ReadyPort:    ed.ReadyPort,
			ReadyURL:     ed.ReadyURL,
			ReadyTimeout: ed.ReadyTimeout,
			Ports:        in.AllPorts,
			UDPPorts:     in.UDPPorts,
			Hosting:      in.Hosting,
			SELinux:      seTypes,
			Logs:         ed.Logs,
			Custom:       in.Custom,
		}
		if ed.ReadyPort > 0 {
			found := false
			for _, p := range pl.Ports {
				if p == ed.ReadyPort {
					found = true
					break
				}
			}
			if !found {
				pl.Ports = append(append([]int{}, pl.Ports...), ed.ReadyPort)
			}
		}
		if err := a.checkSoftwareExec(pl); err != nil {
			if a.lastSELinux != nil {
				return a.result(proto.CodeFailed, err.Error(), proto.FailDetail{SELinux: a.lastSELinux})
			}
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		newUnit := swUnitText(pl)
		if err := a.verifySoftwareUnit(in.Unit, newUnit); err != nil {
			return a.result(proto.CodeFailed, "系统服务配置校验失败："+err.Error(), nil)
		}

		wasRunning := isRunning(a.Sys.UnitProps(in.Unit))
		// 备份旧的单元文件和 env 文件以便启动失败时自动回滚
		oldUnit, _ := os.ReadFile(a.unitPath(in.Unit))
		envPath := swEnvFile(in.Dir)
		oldEnv, oldEnvErr := os.ReadFile(envPath)
		hadOldEnv := oldEnvErr == nil

		writeEnv := func(m map[string]string) error {
			if len(m) == 0 {
				os.Remove(envPath)
				return nil
			}
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var b strings.Builder
			for _, k := range keys {
				fmt.Fprintf(&b, "%s=%s\n", k, m[k])
			}
			if err := writeFileAtomic(envPath, []byte(b.String()), 0o600); err != nil {
				return err
			}
			a.Sys.Lchown(envPath, 0, 0)
			return nil
		}
		rollback := func(why string) int {
			var rbErrs []string
			if len(oldUnit) > 0 {
				if err := writeFileAtomic(a.unitPath(in.Unit), oldUnit, 0o644); err != nil {
					rbErrs = append(rbErrs, "恢复服务单元失败："+err.Error())
				}
			}
			if hadOldEnv {
				if err := writeFileAtomic(envPath, oldEnv, 0o600); err != nil {
					rbErrs = append(rbErrs, "恢复环境变量失败："+err.Error())
				} else {
					a.Sys.Lchown(envPath, 0, 0)
				}
			} else {
				_ = os.Remove(envPath)
			}
			if err := a.Sys.Systemctl("daemon-reload"); err != nil {
				rbErrs = append(rbErrs, "daemon-reload 失败："+err.Error())
			}
			if wasRunning {
				if err := a.Sys.Systemctl("restart", in.Unit); err != nil {
					rbErrs = append(rbErrs, "重启原服务失败："+err.Error())
				}
			} else {
				if err := a.Sys.Systemctl("stop", in.Unit); err != nil {
					rbErrs = append(rbErrs, "停止服务失败："+err.Error())
				}
			}
			suffix := "；已自动回滚到修改前的服务配置"
			if len(rbErrs) > 0 {
				suffix = "；自动回滚未完全成功（" + strings.Join(rbErrs, "；") + "），请检查服务状态"
			}
			if a.lastSELinux != nil {
				return a.result(proto.CodeFailed, why+suffix, proto.FailDetail{SELinux: a.lastSELinux})
			}
			return a.result(proto.CodeFailed, why+suffix, nil)
		}
		if err := writeEnv(ed.Env); err != nil {
			return a.result(proto.CodeFailed, "写环境变量文件失败："+err.Error(), nil)
		}
		if err := writeFileAtomic(a.unitPath(in.Unit), []byte(newUnit), 0o644); err != nil {
			return rollback("写系统服务失败：" + err.Error())
		}
		if err := a.Sys.Systemctl("daemon-reload"); err != nil {
			return rollback(err.Error())
		}
		a.info(proto.EvStart, in.Name, "应用服务设置并重启 %s", in.Unit)
		if err := a.Sys.Systemctl("restart", in.Unit); err != nil {
			spec := readySpecForPlan(pl)
			spec.UnitText = newUnit
			a.diag(spec, in.Unit)
			a.instSELinuxDiag("swservice", in)
			return rollback(err.Error())
		}
		spec := readySpecForPlan(pl)
		spec.UnitText = newUnit
		if err := a.waitReady(spec, in.Unit); err != nil {
			a.diag(spec, in.Unit)
			a.instSELinuxDiag("swservice", in)
			return rollback("重启验证失败：" + err.Error())
		}
		in.ServiceType = ed.ServiceType
		in.ReadyMode = ed.ReadyMode
		in.ReadyPort = ed.ReadyPort
		in.ReadyURL = ed.ReadyURL
		in.Logs = ed.Logs
		if len(ed.Logs) == 0 {
			removeLogrotate(in.Logrotate)
			in.Logrotate = ""
		} else {
			in.Logrotate = a.swLogrotate(in.Name, ed.Logs)
		}
		if ed.ReadyPort > 0 {
			if in.Ports == nil {
				in.Ports = map[string]int{}
			}
			in.Ports["port"] = ed.ReadyPort
			in.AllPorts = pl.Ports
		}
		b, _ := json.MarshalIndent(in, "", "  ")
		if err := writeFileAtomic(a.instFile(in.Name), b, 0o644); err != nil {
			return a.result(proto.CodeFailed, "写安装记录失败："+err.Error(), nil)
		}
		a.info(proto.EvReady, in.Name, "服务设置已更新并验证通过")
		return a.result(proto.CodeOK, "", in)
	default:
		return a.result(proto.CodeBadInput, "未知操作："+action, nil)
	}
}

func readSwEnvFile(file string) map[string]string {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, line := range splitLines(string(b)) {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if k, v, ok := strings.Cut(t, "="); ok {
			out[strings.TrimSpace(k)] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ---------------------------------------------------------------- 告警

// swMonitor Ferry 装的软件：开机自启的没在运行、在反复重启（在 Ferry 里停掉的会取消开机自启，不算）。
func (a *Agent) swMonitor() []finding {
	return a.swMonitorInstances(a.instances())
}

func (a *Agent) swMonitorInstances(instances []proto.SoftwareInstance) []finding {
	var out []finding
	for _, in := range instances {
		p := a.unitProps(in.Unit)
		enabled := strings.TrimSpace(p.Enabled)
		if enabled == "" {
			enabled, _ = a.Sys.Shell("systemctl is-enabled "+shellQuote(in.Unit)+" 2>/dev/null", 10*time.Second)
			enabled = strings.TrimSpace(enabled)
		}
		if enabled != "enabled" {
			continue
		}
		what := strings.TrimSpace(in.Title + "（" + in.Name + "）")
		switch {
		case p.Sub == "auto-restart":
			out = append(out, finding{proto.MonitorProblem{Key: "sw:" + in.Name, Level: "bad", Text: fmt.Sprintf("软件 %s启动失败，正在反复重启（%s）", what, in.Unit)}, ""})
		case p.Active == "failed" || p.Active == "inactive":
			out = append(out, finding{proto.MonitorProblem{Key: "sw:" + in.Name, Level: "bad", Text: fmt.Sprintf("软件 %s停了（%s，%s）", what, in.Unit, p.Active)}, ""})
		}
	}
	return out
}
