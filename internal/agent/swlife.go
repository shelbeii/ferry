package agent

import (
	"encoding/json"
	"errors"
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
	unitText := k.UnitText
	usesLegacyEnv := unitReferencesLegacySwEnv(unitText, k.Dir)
	if err := a.verifyManagedSwEnvSafe(name); err != nil {
		return fail("%v", err)
	}
	var legacyEnvBytes []byte
	hadLegacyEnv := false
	if usesLegacyEnv {
		if err := verifySwEnvFileSafe(k.Dir); err != nil {
			return fail("%v", err)
		}
		var legacyEnvErr error
		legacyEnvBytes, legacyEnvErr = readSwEnvBytesInDir(k.Dir)
		if legacyEnvErr == nil {
			hadLegacyEnv = true
		} else if !os.IsNotExist(legacyEnvErr) {
			return fail("%v", legacyEnvErr)
		}
	}
	migratedEnvCreated := false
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
		if migratedEnvCreated {
			_ = a.removeManagedSwEnv(name)
		}
	}()
	if hadLegacyEnv {
		if _, mErr := a.readManagedSwEnvBytes(name); os.IsNotExist(mErr) {
			if err := a.writeManagedSwEnv(name, legacyEnvBytes); err != nil {
				return fail("迁移环境变量文件失败：%v", err)
			}
			migratedEnvCreated = true
		} else if mErr != nil {
			return fail("检查环境变量文件失败：%v", mErr)
		}
	}
	if usesLegacyEnv {
		unitText, _ = rewriteUnitLegacySwEnv(unitText, k.Dir, a.swEnvPath(name))
	}
	if err := a.verifyInstanceEnvSafe(name, k.Dir, unitText); err != nil {
		return fail("%v", err)
	}
	if k.SELinux != nil || strings.HasPrefix(k.Dir, "/home/") || strings.HasPrefix(filepath.ToSlash(a.swEnvPath(name)), "/home/") {
		var types *proto.PlanSELinux
		if k.SELinux != nil {
			types = k.SELinux.Types
		}
		var env map[string]string
		if _, err := os.Stat(a.swEnvPath(name)); err == nil {
			env = map[string]string{"_": ""}
		} else if hadLegacyEnv {
			env = map[string]string{"_": ""}
		}
		pl := &proto.SoftwarePlan{Name: name, Dir: k.Dir, Ports: k.AllPorts, Exec: lastUnitValue(unitText, "ExecStart"), Env: env, SELinux: types}
		in.SELinux, _ = a.swSELinux(pl)
		if in.SELinux != nil && types != nil {
			in.SELinux.Types = types
		}
	}
	in.Logrotate = ""
	if k.LogrotateText != "" {
		in.Logrotate = a.swLogrotate(name, k.Logs)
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
	if hadLegacyEnv {
		_ = removeSwEnvFileInDir(k.Dir)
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
	if pk.Strip < 0 || pk.Strip > maxPackageStrip {
		return a.result(proto.CodeBadInput, fmt.Sprintf("安装包剥离层数必须是 0～%d 的整数：%d", maxPackageStrip, pk.Strip), nil)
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
	dirRoot, err := safeOpenRoot(in.Dir)
	if err != nil {
		return fail("安装目录 %s 无法安全打开（拒绝符号链接）：%v", in.Dir, err)
	}
	defer dirRoot.Close()

	intoRel, err := safeCleanRel(into)
	if err != nil {
		return fail("程序路径无效：%v", err)
	}
	oldUnitBytes, oldUnitErr := os.ReadFile(a.unitPath(in.Unit))
	oldUnitText := string(oldUnitBytes)
	usesLegacyEnv := unitReferencesLegacySwEnv(oldUnitText, in.Dir)
	checkEnvSafety := func(unitText string) error {
		return a.verifyInstanceEnvSafe(name, in.Dir, unitText)
	}
	checkUpgradePaths := func() error {
		if _, err := safeRootNoSymlinkChain(dirRoot, intoRel, false); err != nil {
			return fmt.Errorf("找不到现在的程序或存在符号链接 %s：%w", filepath.Join(in.Dir, filepath.FromSlash(intoRel)), err)
		}
		var keepRels []string
		symlinkKeeps := map[string]bool{}
		for _, k := range pl.Keep {
			rel, ok := strings.CutPrefix(k, intoRel+"/")
			if !ok {
				continue
			}
			keepRel := joinRootRel(intoRel, rel)
			keepRels = append(keepRels, keepRel)
			st, kerr := safeRootCheckKeepPath(dirRoot, keepRel, true)
			if kerr != nil && !os.IsNotExist(kerr) {
				return fmt.Errorf("保留路径 %s 包含符号链接，拒绝升级：%w", k, kerr)
			}
			if kerr == nil && st.Mode()&os.ModeSymlink != 0 {
				symlinkKeeps[keepRel] = true
			}
		}
		for symKeep := range symlinkKeeps {
			prefix := symKeep + "/"
			for _, other := range keepRels {
				if strings.HasPrefix(other, prefix) {
					return fmt.Errorf("保留路径 %s 是符号链接且为 %s 的上级路径，拒绝升级", symKeep, other)
				}
			}
		}
		if st, lerr := dirRoot.Lstat(".ferry-old"); lerr == nil && st.Mode()&os.ModeSymlink != 0 {
			return errors.New("安装目录内 .ferry-old 是符号链接，拒绝升级")
		}
		return nil
	}
	cur := filepath.Join(in.Dir, filepath.FromSlash(intoRel))
	if err := checkUpgradePaths(); err != nil {
		return fail("%v", err)
	}
	if err := checkEnvSafety(oldUnitText); err != nil {
		return fail("%v", err)
	}
	oldRel := joinRootRel(".ferry-old", path.Base(intoRel))
	old := filepath.Join(in.Dir, filepath.FromSlash(oldRel))
	a.info(proto.EvSoftware, name, "升级 %s：%s → %s", in.Title, orText(in.Version, "（未知版本）"), pl.Version)

	a.info(proto.EvStop, name, "停止 %s", in.Unit)
	a.Sys.Systemctl("stop", in.Unit)
	if p := a.Sys.UnitProps(in.Unit); isRunning(p) || p.PID != 0 {
		return fail("%s 没有停下来（%s/%s）：没有升级", in.Unit, p.Active, p.Sub)
	}
	safeStartUnit := func(unitText string) error {
		if err := a.verifyInstanceEnvSafe(name, in.Dir, unitText); err != nil {
			return err
		}
		return a.Sys.Systemctl("start", in.Unit)
	}
	// 服务停下后再次核验无符号链接，阻断运行期间篡改
	if err := checkEnvSafety(oldUnitText); err != nil {
		return fail("%v", err)
	}
	if err := checkUpgradePaths(); err != nil {
		_ = safeStartUnit(oldUnitText)
		return fail("%v", err)
	}
	if err := dirRoot.RemoveAll(".ferry-old"); err != nil {
		_ = safeStartUnit(oldUnitText)
		return fail("清理旧升级暂存目录失败：%v", err)
	}
	if err := dirRoot.Mkdir(".ferry-old", 0o700); err != nil {
		_ = safeStartUnit(oldUnitText)
		return fail("创建升级暂存目录失败：%v", err)
	}
	if err := dirRoot.Rename(intoRel, oldRel); err != nil {
		_ = dirRoot.RemoveAll(".ferry-old")
		_ = safeStartUnit(oldUnitText)
		return fail("挪开旧程序失败：%v", err)
	}
	migratedEnvCreated := false
	migratedUnit := false
	var moved [][2]string // 带过去的（root 内相对路径）：新位置 → 旧位置（换回时挪回去）
	restore := func(why string) int {
		if migratedUnit && oldUnitErr == nil && len(oldUnitBytes) > 0 {
			_ = writeFileAtomic(a.unitPath(in.Unit), oldUnitBytes, 0o644)
			_ = a.Sys.Systemctl("daemon-reload")
		}
		if migratedEnvCreated {
			_ = a.removeManagedSwEnv(name)
		}
		var restoreErrs []string
		for i := len(moved) - 1; i >= 0; i-- {
			toRel, fromRel := moved[i][0], moved[i][1]
			if parent, _ := splitRootParent(fromRel); parent != "." {
				if err := safeRootEnsureDir(dirRoot, parent, 0o755, -1, -1, false); err != nil {
					restoreErrs = append(restoreErrs, fmt.Sprintf("准备回滚目录 %s 失败：%v", fromRel, err))
					continue
				}
			}
			if err := dirRoot.Rename(toRel, fromRel); err != nil {
				restoreErrs = append(restoreErrs, fmt.Sprintf("将 %s 移回旧版本失败：%v", toRel, err))
			}
		}
		if len(restoreErrs) > 0 {
			return fail("%s；回滚保留数据时出错（%s）：为避免丢失数据未删除 %s，旧版本位于 %s，请手工检查恢复", why, strings.Join(restoreErrs, "；"), cur, old)
		}
		if err := dirRoot.RemoveAll(intoRel); err != nil {
			return fail("%s；清理新版本目录失败（%v）：旧程序仍在 %s", why, err, old)
		}
		if err := dirRoot.Rename(oldRel, intoRel); err != nil {
			return fail("%s；换回旧程序也失败了（%v）：旧程序在 %s", why, err, old)
		}
		_ = dirRoot.RemoveAll(".ferry-old")
		if err := safeStartUnit(oldUnitText); err != nil {
			return fail("%s；已换回 %s，但启动前校验或启动失败：%v", why, orText(in.Version, "原来的版本"), err)
		}
		spec := readySpecForInstance(in, 300)
		if err := a.waitReady(spec, in.Unit); err != nil {
			return fail("%s；已换回 %s，但它也没能启动：%v", why, in.Version, err)
		}
		return fail("%s；已换回 %s 并启动", why, orText(in.Version, "原来的版本"))
	}
	if err := a.unpack(name, src, in.Dir, &proto.PlanPackage{File: pk.File, Format: pk.Format, Strip: pk.Strip, Into: intoRel, Check: pk.Check}); err != nil {
		return restore(fmt.Sprintf("放上新版本失败：%v", err))
	}
	for _, k := range pl.Keep {
		rel, ok := strings.CutPrefix(k, intoRel+"/")
		if !ok {
			continue // 不在程序目录里的配置、数据没有被挪开，不用带
		}
		fromRel := joinRootRel(oldRel, rel)
		toRel := joinRootRel(intoRel, rel)
		fromSt, err := safeRootCheckKeepPath(dirRoot, fromRel, true)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return restore(fmt.Sprintf("保留路径 %s 存在符号链接，拒绝迁移：%v", k, err))
		}
		if fromSt.Mode()&os.ModeSymlink != 0 {
			prefix := rel + "/"
			for _, otherK := range pl.Keep {
				if otherRel, ok2 := strings.CutPrefix(otherK, intoRel+"/"); ok2 && strings.HasPrefix(otherRel, prefix) {
					return restore(fmt.Sprintf("保留路径 %s 是符号链接且为 %s 的上级路径，拒绝迁移", k, otherK))
				}
			}
		}
		if _, err := safeRootCheckKeepPath(dirRoot, toRel, true); err != nil && !os.IsNotExist(err) {
			return restore(fmt.Sprintf("目标保留路径 %s 存在符号链接，拒绝覆盖：%v", k, err))
		}
		if err := dirRoot.RemoveAll(toRel); err != nil {
			return restore(fmt.Sprintf("清理新版本中同名路径 %s 失败：%v", k, err))
		}
		if parent, _ := splitRootParent(toRel); parent != "." {
			if err := safeRootEnsureDir(dirRoot, parent, 0o755, -1, -1, false); err != nil {
				return restore(fmt.Sprintf("准备目标目录 %s 失败：%v", k, err))
			}
		}
		if err := dirRoot.Rename(fromRel, toRel); err != nil {
			return restore(fmt.Sprintf("把 %s 带到新版本失败：%v", k, err))
		}
		moved = append(moved, [2]string{toRel, fromRel})
	}
	if err := safeRootChownTree(a.Sys, dirRoot, intoRel, uid, gid); err != nil {
		return restore(fmt.Sprintf("把新程序交给 %s 失败：%v", in.User, err))
	}
	a.restoreSELinuxLabels(in)
	// 自动将旧版单元引用的 <in.Dir>/ferry.env 迁移至 root 独占目录 <ferryDir>/software/env/<name>.env，并重写服务单元。
	hadLegacyEnv := false
	activeUnitText := oldUnitText
	if usesLegacyEnv {
		legacyEnvBytes, legacyEnvErr := readSwEnvBytesInDir(in.Dir)
		if legacyEnvErr == nil {
			hadLegacyEnv = true
			if _, mErr := a.readManagedSwEnvBytes(name); os.IsNotExist(mErr) {
				if err := a.writeManagedSwEnv(name, legacyEnvBytes); err != nil {
					return restore(fmt.Sprintf("迁移环境变量文件失败：%v", err))
				}
				migratedEnvCreated = true
			} else if mErr != nil {
				return restore(fmt.Sprintf("检查环境变量文件失败：%v", mErr))
			}
		} else if !os.IsNotExist(legacyEnvErr) {
			return restore(fmt.Sprintf("检查旧版环境变量文件失败：%v", legacyEnvErr))
		}
	}
	if usesLegacyEnv && oldUnitErr == nil {
		if newUnitText, changed := rewriteUnitLegacySwEnv(oldUnitText, in.Dir, a.swEnvPath(name)); changed {
			if err := writeFileAtomic(a.unitPath(in.Unit), []byte(newUnitText), 0o644); err != nil {
				return restore(fmt.Sprintf("更新系统服务配置失败：%v", err))
			}
			if err := a.Sys.Systemctl("daemon-reload"); err != nil {
				return restore(err.Error())
			}
			migratedUnit = true
			activeUnitText = newUnitText
		}
	}
	a.info(proto.EvStart, name, "启动 %s", in.Unit)
	if err := safeStartUnit(activeUnitText); err != nil {
		a.instSELinuxDiag("swupgrade", in)
		return restore(fmt.Sprintf("%s 启动失败：%v", pl.Version, err))
	}
	spec := readySpecForInstance(in, 300)
	if err := a.waitReady(spec, in.Unit); err != nil {
		a.diag(spec, in.Unit)
		a.instSELinuxDiag("swupgrade", in)
		a.Sys.Systemctl("stop", in.Unit)
		return restore(fmt.Sprintf("%s 起不来：%v", pl.Version, err))
	}
	if hadLegacyEnv {
		_ = removeSwEnvFileInDir(in.Dir)
	}
	_ = dirRoot.RemoveAll(".ferry-old")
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
		envMap, envErr := a.readSwEnvFile(in.Name, in.Dir, string(unitText))
		if envErr != nil && !os.IsNotExist(envErr) {
			return a.result(proto.CodeFailed, "读取环境变量文件失败："+envErr.Error(), nil)
		}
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
		if in.User != "root" && hasPrivilegedExecPrefix(ed.Exec) {
			return a.result(proto.CodeBadInput, "启动命令不能使用 systemd 特权前缀（+、!、!!），除非该服务以 root 运行", nil)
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
		newUnit := a.swUnitText(pl)
		if err := a.verifySoftwareUnit(in.Unit, newUnit); err != nil {
			return a.result(proto.CodeFailed, "系统服务配置校验失败："+err.Error(), nil)
		}

		wasRunning := isRunning(a.Sys.UnitProps(in.Unit))
		// 备份旧的单元文件和 env 文件以便启动失败时自动回滚（严格在 os.Root + O_NOFOLLOW 内读取）
		oldUnit, _ := os.ReadFile(a.unitPath(in.Unit))
		oldManagedEnv, oldManagedErr := a.readManagedSwEnvBytes(in.Name)
		if oldManagedErr != nil && !os.IsNotExist(oldManagedErr) {
			return a.result(proto.CodeFailed, "读取现有环境变量文件失败："+oldManagedErr.Error(), nil)
		}
		hadOldManaged := oldManagedErr == nil
		hadOldLegacy := false
		if unitReferencesLegacySwEnv(string(oldUnit), in.Dir) {
			_, oldLegacyErr := readSwEnvBytesInDir(in.Dir)
			hadOldLegacy = oldLegacyErr == nil
			if oldLegacyErr != nil && !os.IsNotExist(oldLegacyErr) {
				return a.result(proto.CodeFailed, "读取现有环境变量文件失败："+oldLegacyErr.Error(), nil)
			}
		}

		unlockRuntime, err := a.lockUnitRuntimes([]byte(newUnit))
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		defer unlockRuntime()

		writeEnv := func(m map[string]string) error {
			if len(m) == 0 {
				return a.removeManagedSwEnv(in.Name)
			}
			return a.writeManagedSwEnv(in.Name, formatSwEnvContent(m))
		}
		rollback := func(why string) int {
			var rbErrs []string
			if len(oldUnit) > 0 {
				if err := writeFileAtomic(a.unitPath(in.Unit), oldUnit, 0o644); err != nil {
					rbErrs = append(rbErrs, "恢复服务单元失败："+err.Error())
				}
			}
			if hadOldManaged {
				if err := a.writeManagedSwEnv(in.Name, oldManagedEnv); err != nil {
					rbErrs = append(rbErrs, "恢复环境变量失败："+err.Error())
				}
			} else if err := a.removeManagedSwEnv(in.Name); err != nil {
				rbErrs = append(rbErrs, "清理环境变量失败："+err.Error())
			}
			if err := a.Sys.Systemctl("daemon-reload"); err != nil {
				rbErrs = append(rbErrs, "daemon-reload 失败："+err.Error())
			}
			if wasRunning {
				if err := a.verifyInstanceEnvSafe(in.Name, in.Dir, string(oldUnit)); err != nil {
					rbErrs = append(rbErrs, "回滚后环境变量校验失败："+err.Error())
				} else if err := a.Sys.Systemctl("restart", in.Unit); err != nil {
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
		// 服务已切换至 root 独占环境路径并验证就绪，安全移除旧版安装目录内 ferry.env（非符号链接复核）。
		if hadOldLegacy {
			_ = removeSwEnvFileInDir(in.Dir)
		}
		in.ServiceType = ed.ServiceType
		in.ReadyMode = ed.ReadyMode
		in.ReadyPort = ed.ReadyPort
		in.ReadyURL = ed.ReadyURL
		in.Logs = ed.Logs
		if len(ed.Logs) == 0 {
			removeLogrotate(in.Logrotate)
			in.Logrotate = ""
		} else if in.Logrotate != "" {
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

const maxSwEnvBytes = 1 << 20

// safeRootCheckKeepPath 校验升级保留路径：所有已存在的父目录链必须是真实目录（零符号链接），
// 仅允许叶子条目自身为符号链接（兼容 MySQL 8.4 的 mysql/lib/private/libaio.so.1）。
func safeRootCheckKeepPath(root *os.Root, rel string, allowMissing bool) (os.FileInfo, error) {
	clean, err := safeCleanRel(rel)
	if err != nil {
		return nil, err
	}
	if parent, _ := splitRootParent(clean); parent != "." {
		pst, err := safeRootNoSymlinkChain(root, parent, allowMissing)
		if err != nil {
			return nil, err
		}
		if pst != nil && !pst.IsDir() {
			return nil, fmt.Errorf("父路径不是真实目录：%s", parent)
		}
	}
	st, err := root.Lstat(clean)
	if err != nil {
		if os.IsNotExist(err) && allowMissing {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	return st, nil
}

func validSwEnvName(name string) error {
	if !reSafe.MatchString(name) || strings.Contains(name, "..") || name == "." {
		return fmt.Errorf("软件名称无效：%q", name)
	}
	return nil
}

// openSwEnvRoot 打开 root 独占的 <ferryDir>/software/env 目录句柄（0700 root:root），拒绝符号链接。
func (a *Agent) openSwEnvRoot(create bool) (*os.Root, error) {
	if create {
		if err := os.MkdirAll(a.swDir(), 0o755); err != nil {
			return nil, err
		}
	}
	swRoot, err := safeOpenRoot(a.swDir())
	if err != nil {
		return nil, err
	}
	defer swRoot.Close()
	if create {
		uid, gid := -1, -1
		if isRealSystem(a.Sys) && os.Geteuid() == 0 {
			uid, gid = 0, 0
		}
		if err := safeRootEnsureDir(swRoot, "env", 0o700, uid, gid, false); err != nil {
			return nil, err
		}
		if !isRealSystem(a.Sys) {
			a.Sys.Lchown(a.swEnvDir(), 0, 0)
		}
	} else {
		st, err := swRoot.Lstat("env")
		if err != nil {
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return nil, errors.New("软件环境变量目录异常（包含符号链接或非目录），已拒绝操作")
		}
	}
	return swRoot.OpenRoot("env")
}

// verifyManagedSwEnvSafe 校验 <ferryDir>/software/env/<name>.env 若存在则绝非符号链接且为普通文件。
func (a *Agent) verifyManagedSwEnvSafe(name string) error {
	if err := validSwEnvName(name); err != nil {
		return err
	}
	envRoot, err := a.openSwEnvRoot(false)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("检查软件环境变量目录失败：%w", err)
	}
	defer envRoot.Close()
	st, err := envRoot.Lstat(name + ".env")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("检查环境变量文件 %s.env 失败：%w", name, err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return fmt.Errorf("环境变量文件 %s.env 异常（包含符号链接或非普通文件），已拒绝操作", name)
	}
	return nil
}

// readManagedSwEnvBytes 在 os.Root + O_NOFOLLOW 约束下读取 <ferryDir>/software/env/<name>.env 原始字节。
func (a *Agent) readManagedSwEnvBytes(name string) ([]byte, error) {
	if err := validSwEnvName(name); err != nil {
		return nil, err
	}
	envRoot, err := a.openSwEnvRoot(false)
	if err != nil {
		return nil, err
	}
	defer envRoot.Close()
	file := name + ".env"
	st, err := envRoot.Lstat(file)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("环境变量文件 %s 是符号链接或非普通文件，已拒绝读取", file)
	}
	b, _, err := safeRootReadFileNoFollow(envRoot, file, maxSwEnvBytes)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// writeManagedSwEnv 在 root 独占目录 <ferryDir>/software/env 下原子写入 0600 root:root 的 <name>.env。
func (a *Agent) writeManagedSwEnv(name string, data []byte) error {
	if err := validSwEnvName(name); err != nil {
		return err
	}
	envRoot, err := a.openSwEnvRoot(true)
	if err != nil {
		return err
	}
	defer envRoot.Close()
	file := name + ".env"
	if st, lerr := envRoot.Lstat(file); lerr == nil && st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("环境变量文件 %s 是符号链接，已拒绝覆盖", file)
	}
	uid, gid := -1, -1
	if isRealSystem(a.Sys) && os.Geteuid() == 0 {
		uid, gid = 0, 0
	}
	if err := safeRootWriteFile(envRoot, file, data, 0o600, uid, gid); err != nil {
		return err
	}
	if !isRealSystem(a.Sys) {
		a.Sys.Lchown(a.swEnvPath(name), 0, 0)
	}
	return nil
}

// removeManagedSwEnv 安全删除 <ferryDir>/software/env/<name>.env（拒绝符号链接）。
func (a *Agent) removeManagedSwEnv(name string) error {
	if err := validSwEnvName(name); err != nil {
		return err
	}
	envRoot, err := a.openSwEnvRoot(false)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer envRoot.Close()
	file := name + ".env"
	st, err := envRoot.Lstat(file)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return fmt.Errorf("环境变量文件 %s 是符号链接或非普通文件，已拒绝删除", file)
	}
	if err := envRoot.Remove(file); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// readSwEnvFile 优先读取新路径 <ferryDir>/software/env/<name>.env；
// 仅当 systemd 单元确实引用了旧版 <dir>/ferry.env 时才安全回退读取旧版路径，防止无 EnvironmentFile= 的实例被非 root 进程注入或 DoS。
func (a *Agent) readSwEnvFile(name, dir, unitText string) (map[string]string, error) {
	b, err := a.readManagedSwEnvBytes(name)
	if err == nil {
		return parseSwEnvContent(string(b)), nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if !unitReferencesLegacySwEnv(unitText, dir) {
		return nil, os.ErrNotExist
	}
	return readSwEnvFileInDir(dir)
}

// unitReferencesLegacySwEnv 判断 systemd 单元是否仍引用了旧版 <dir>/ferry.env。
func unitReferencesLegacySwEnv(unitText, dir string) bool {
	if unitText == "" || dir == "" {
		return false
	}
	legacySlash := filepath.ToSlash(filepath.Clean(swEnvFile(dir)))
	for _, v := range allUnitValues(unitText, "EnvironmentFile") {
		v = strings.TrimPrefix(strings.TrimSpace(v), "-")
		if filepath.ToSlash(filepath.Clean(v)) == legacySlash {
			return true
		}
	}
	return false
}

// rewriteUnitLegacySwEnv 将单元中指向旧版 <dir>/ferry.env 的 EnvironmentFile= 改写为 root 独占的 newEnvPath。
func rewriteUnitLegacySwEnv(unitText, dir, newEnvPath string) (string, bool) {
	if unitText == "" || dir == "" || newEnvPath == "" {
		return unitText, false
	}
	legacySlash := filepath.ToSlash(filepath.Clean(swEnvFile(dir)))
	target := filepath.ToSlash(newEnvPath)
	lines := strings.Split(unitText, "\n")
	changed := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "EnvironmentFile=") {
			continue
		}
		rawVal := strings.TrimSpace(strings.TrimPrefix(trimmed, "EnvironmentFile="))
		prefix := ""
		if strings.HasPrefix(rawVal, "-") {
			prefix = "-"
			rawVal = strings.TrimSpace(rawVal[1:])
		}
		if filepath.ToSlash(filepath.Clean(rawVal)) == legacySlash {
			lines[i] = "EnvironmentFile=" + prefix + target
			changed = true
		}
	}
	return strings.Join(lines, "\n"), changed
}

// verifyInstanceEnvSafe 在启动/重启软件服务前核验受管环境变量文件安全；若单元仍指向旧版 <dir>/ferry.env（或未能读取单元）则一并校验旧版路径。
func (a *Agent) verifyInstanceEnvSafe(name, dir, unitText string) error {
	if err := a.verifyManagedSwEnvSafe(name); err != nil {
		return err
	}
	if unitText == "" || unitReferencesLegacySwEnv(unitText, dir) {
		if err := verifySwEnvFileSafe(dir); err != nil {
			return err
		}
	}
	return nil
}

// verifySwEnvFileSafe 校验 dir/ferry.env 若存在则绝非符号链接且为普通文件，防非 root 服务用户掉包 ferry.env 注入跨应用密钥。
func verifySwEnvFileSafe(dir string) error {
	root, err := safeOpenRoot(dir)
	if err != nil {
		return fmt.Errorf("安装目录 %s 无效：%w", dir, err)
	}
	defer root.Close()
	st, err := root.Lstat("ferry.env")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("检查环境变量文件 ferry.env 失败：%w", err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return errors.New("环境变量文件 ferry.env 异常（包含符号链接或非普通文件），已拒绝操作")
	}
	return nil
}

// readSwEnvBytesInDir 在 os.OpenRoot(dir) + O_NOFOLLOW 约束下读取 ferry.env 原始字节。
func readSwEnvBytesInDir(dir string) ([]byte, error) {
	if isAppSecretsFile(swEnvFile(dir)) {
		return nil, errors.New("禁止读取应用密钥文件")
	}
	root, err := safeOpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	st, err := root.Lstat("ferry.env")
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return nil, errors.New("环境变量文件 ferry.env 是符号链接或非普通文件，已拒绝读取")
	}
	b, _, err := safeRootReadFileNoFollow(root, "ferry.env", maxSwEnvBytes)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// readSwEnvFileInDir 安全读取并按 systemd EnvironmentFile 规范解析 dir/ferry.env。
func readSwEnvFileInDir(dir string) (map[string]string, error) {
	b, err := readSwEnvBytesInDir(dir)
	if err != nil {
		return nil, err
	}
	return parseSwEnvContent(string(b)), nil
}

// writeSwEnvFileInDir 在 os.OpenRoot(dir) 约束下原子写入 0600 root:root 的 ferry.env，拒绝覆盖符号链接。
func writeSwEnvFileInDir(sys System, dir string, data []byte) error {
	if isAppSecretsFile(swEnvFile(dir)) {
		return errors.New("禁止写入应用密钥文件")
	}
	root, err := safeOpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if st, lerr := root.Lstat("ferry.env"); lerr == nil && st.Mode()&os.ModeSymlink != 0 {
		return errors.New("环境变量文件 ferry.env 是符号链接，已拒绝覆盖")
	}
	uid, gid := -1, -1
	if isRealSystem(sys) && os.Geteuid() == 0 {
		uid, gid = 0, 0
	}
	if err := safeRootWriteFile(root, "ferry.env", data, 0o600, uid, gid); err != nil {
		return err
	}
	if !isRealSystem(sys) {
		sys.Lchown(swEnvFile(dir), 0, 0)
	}
	return nil
}

// removeSwEnvFileInDir 在 os.OpenRoot(dir) 约束下安全删除旧版 ferry.env（拒绝删除符号链接或非普通文件）。
func removeSwEnvFileInDir(dir string) error {
	root, err := safeOpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	st, err := root.Lstat("ferry.env")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return errors.New("环境变量文件 ferry.env 是符号链接或非普通文件，已拒绝删除")
	}
	if err := root.Remove("ferry.env"); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// formatSwEnvValue 按 systemd EnvironmentFile 规范对值进行引号包裹与转义，
// 防止末尾反斜杠触发续行吞并下一变量、或首尾空白/引号导致语义失真。
func formatSwEnvValue(s string) string {
	if !strings.ContainsAny(s, "\"'\\") && strings.TrimSpace(s) == s {
		return s
	}
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func formatSwEnvContent(m map[string]string) []byte {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, formatSwEnvValue(m[k]))
	}
	return []byte(b.String())
}

// isAlreadyEnvQuoted 判断值是否已由上游（如 swtpl.EnvValue）按双引号形式转义编码，避免 swinstall 二次转义。
func isAlreadyEnvQuoted(s string) bool {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return false
	}
	escaped := false
	for i := 1; i < len(s)-1; i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return false
		}
	}
	return !escaped
}

// formatPlanSwEnv 编码安装计划中的环境变量：新版 engine 置 EnvRaw=true 时直接按原始值统一编码，不做启发式引号猜测；
// 仅在兼容旧版 engine（EnvRaw=false）时回退到 formatInstallSwEnv。
func formatPlanSwEnv(pl *proto.SoftwarePlan) []byte {
	if pl == nil || len(pl.Env) == 0 {
		return nil
	}
	if pl.EnvRaw {
		return formatSwEnvContent(pl.Env)
	}
	return formatInstallSwEnv(pl.Env)
}

func formatInstallSwEnv(m map[string]string) []byte {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		v := m[k]
		if !isAlreadyEnvQuoted(v) {
			v = formatSwEnvValue(v)
		}
		fmt.Fprintf(&b, "%s=%s\n", k, v)
	}
	return []byte(b.String())
}

func readSwEnvFile(file string) map[string]string {
	if isAppSecretsFile(file) {
		return nil
	}
	dir := filepath.Dir(file)
	base := filepath.Base(file)
	root, err := safeOpenRoot(dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	b, _, err := safeRootReadFileNoFollow(root, base, maxSwEnvBytes)
	if err != nil {
		return nil
	}
	return parseSwEnvContent(string(b))
}

// parseSwEnvContent 按 systemd EnvironmentFile 规则解析环境变量文件：
// 支持 #/; 注释、行尾反斜杠续行、双引号转义还原、单引号字面量与未加引号的反斜杠转义。
func parseSwEnvContent(text string) map[string]string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	rawLines := strings.Split(text, "\n")
	out := map[string]string{}

	for i := 0; i < len(rawLines); i++ {
		line := strings.TrimLeft(rawLines[i], " \t")
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		// 合并续行：统计末尾连续反斜杠数量，奇数个表示续行（单引号块内的反斜杠在下方解析时处理）。
		var logical strings.Builder
		logical.WriteString(line)
		for i+1 < len(rawLines) && hasLineContinuation(logical.String()) {
			cur := logical.String()
			logical.Reset()
			logical.WriteString(cur[:len(cur)-1])
			i++
			logical.WriteString(rawLines[i])
		}
		k, rawVal, ok := strings.Cut(logical.String(), "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		out[k] = parseSystemdEnvValue(rawVal)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func hasLineContinuation(s string) bool {
	if !strings.HasSuffix(s, `\`) {
		return false
	}
	// 如果处于未闭合的单引号值内，systemd 不将单引号里的反斜杠当作续行符
	if _, val, ok := strings.Cut(s, "="); ok {
		v := strings.TrimLeft(val, " \t")
		if strings.HasPrefix(v, "'") && strings.Count(v, "'")%2 == 1 {
			return false
		}
	}
	bs := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		bs++
	}
	return bs%2 == 1
}

func parseSystemdEnvValue(raw string) string {
	s := strings.TrimLeft(raw, " \t")
	if s == "" {
		return ""
	}
	switch s[0] {
	case '"':
		var b strings.Builder
		escaped := false
		for i := 1; i < len(s); i++ {
			c := s[i]
			if escaped {
				// 与 systemd EnvironmentFile（env-file.c）一致：双引号内仅按反斜杠还原字符本身，
				// 不做 C 风格 \n/\r/\t 控制字符展开（避免污染值并在二次保存时触发 hasControlChar）。
				b.WriteByte(c)
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				return b.String()
			}
			b.WriteByte(c)
		}
		if escaped {
			b.WriteByte('\\')
		}
		return b.String()
	case '\'':
		if end := strings.IndexByte(s[1:], '\''); end >= 0 {
			return s[1 : 1+end]
		}
		return s[1:]
	default:
		// 未加引号：剥离尾部未转义空白并展开反斜杠转义
		var b strings.Builder
		escaped := false
		lastNonSpace := 0
		for i := 0; i < len(s); i++ {
			c := s[i]
			if escaped {
				b.WriteByte(c)
				lastNonSpace = b.Len()
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			b.WriteByte(c)
			if c != ' ' && c != '\t' {
				lastNonSpace = b.Len()
			}
		}
		if escaped {
			b.WriteByte('\\')
			lastNonSpace = b.Len()
		}
		return b.String()[:lastNonSpace]
	}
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
