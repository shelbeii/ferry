package agent

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

type nginxSiteBinding struct{ Instance, File string }

func (a *Agent) siteBindingFile(app string) string {
	return filepath.Join(a.appMetaDir(app), "nginx-site.json")
}
func (a *Agent) readSiteBinding(app string) nginxSiteBinding {
	var b nginxSiteBinding
	raw, _ := os.ReadFile(a.siteBindingFile(app))
	json.Unmarshal(raw, &b)
	return b
}
func (a *Agent) hostingInstance(s *proto.AppSpec) (*proto.SoftwareInstance, error) {
	in, err := a.loadHostingInstance(s.NginxInstance)
	if err != nil {
		if s.NginxInstance == proto.SystemNginxInstance {
			return nil, fmt.Errorf("无法接入系统 nginx：%w", err)
		}
		return nil, fmt.Errorf("请先在软件中安装 nginx 实例 %s：%v", s.NginxInstance, err)
	}
	if in.Kind != "nginx" || in.Hosting == nil {
		return nil, fmt.Errorf("%s 不是支持托管站点的独立 nginx 实例", s.NginxInstance)
	}
	if err := validateHostingPaths(in); err != nil {
		return nil, err
	}
	if in.Hosting.System && s.NginxInstance != proto.SystemNginxInstance {
		return nil, errors.New("软件安装记录不能冒充系统 nginx 实例")
	}
	if !isRunning(a.Sys.UnitProps(in.Unit)) {
		return nil, fmt.Errorf("nginx 实例 %s 未运行，请先在软件中启动它", in.Name)
	}
	return in, nil
}

// validateHostingPaths 校验非系统托管 Nginx 实例的路径记录均在 in.Dir 之内且 sites 目录不存在越界符号链接。
func validateHostingPaths(in *proto.SoftwareInstance) error {
	if in == nil || in.Hosting == nil {
		return errors.New("nginx 实例托管信息为空")
	}
	h := in.Hosting
	if !h.System {
		if !hostingPathWithin(in.Dir, h.Config) || !hostingPathWithin(in.Dir, h.Sites) || strings.TrimSuffix(h.Prefix, "/") != in.Dir || !filepath.IsAbs(h.Binary) {
			return errors.New("nginx 实例的托管路径记录无效")
		}
		if _, err := os.Lstat(h.Sites); err == nil {
			if _, _, _, err := resolveConfigWithinRoots(h.Sites, []string{in.Dir}); err != nil {
				return errors.New("nginx 站点配置目录存在越界符号链接")
			}
		}
	}
	return nil
}

// openHostingSitesRoot 必须在持有 nginx 实例锁之后调用：
// 校验托管路径边界（非系统实例逐级无软链创建 sites 目录），返回锁定在 sites 目录内的 *os.Root。
func openHostingSitesRoot(in *proto.SoftwareInstance, create bool) (*os.Root, error) {
	if err := validateHostingPaths(in); err != nil {
		return nil, err
	}
	if in.Hosting.System {
		if create {
			if err := os.MkdirAll(in.Hosting.Sites, 0o755); err != nil {
				return nil, err
			}
		}
		return os.OpenRoot(in.Hosting.Sites)
	}
	rel, err := filepath.Rel(in.Dir, in.Hosting.Sites)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("nginx 站点配置目录不在实例目录内")
	}
	relSlash := filepath.ToSlash(rel)
	if create {
		if err := os.MkdirAll(in.Dir, 0o755); err != nil {
			return nil, err
		}
	}
	dirRoot, err := safeOpenRoot(in.Dir)
	if err != nil {
		if !create && os.IsNotExist(err) {
			return nil, err
		}
		return nil, errors.New("nginx 实例目录存在不可信符号链接")
	}
	defer dirRoot.Close()
	if create {
		if err := safeRootEnsureDir(dirRoot, relSlash, 0o755, -1, -1, false); err != nil {
			return nil, fmt.Errorf("准备 nginx 站点配置目录失败：%w", err)
		}
	} else {
		st, err := safeRootNoSymlinkChain(dirRoot, relSlash, false)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, err
			}
			return nil, fmt.Errorf("nginx 站点配置目录存在越界符号链接：%w", err)
		}
		if !st.IsDir() {
			return nil, errors.New("nginx 站点配置目录不是真实目录")
		}
	}
	return safeOpenSubRoot(dirRoot, relSlash)
}

func readHostingSiteFile(sitesRoot *os.Root, base string) ([]byte, error) {
	st, err := sitesRoot.Lstat(base)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("站点配置路径不是普通文件，拒绝操作")
	}
	f, _, err := openNoFollowInRoot(sitesRoot, base)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 4<<20))
}

func writeHostingSiteFile(sitesRoot *os.Root, base string, data []byte) error {
	if st, err := sitesRoot.Lstat(base); err == nil {
		if !st.Mode().IsRegular() {
			return errors.New("站点配置路径不是普通文件，拒绝覆盖")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return safeRootWriteFile(sitesRoot, base, data, 0o644, -1, -1)
}

func removeHostingSiteFile(sitesRoot *os.Root, base string) error {
	st, err := sitesRoot.Lstat(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("站点配置路径不是普通文件，拒绝删除")
	}
	err = sitesRoot.Remove(base)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
func hostingPathWithin(dir, p string) bool {
	if inDir(dir, p) {
		return true
	}
	rel, err := filepath.Rel(dir, p)
	return err == nil && filepath.IsAbs(p) && filepath.Clean(p) == p && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (a *Agent) nginxSitePath(s *proto.AppSpec, in *proto.SoftwareInstance) string {
	sum := sha256.Sum256([]byte(a.req.Root + "\x00" + a.req.Project + "\x00" + s.Name))
	return filepath.Join(in.Hosting.Sites, fmt.Sprintf("ferry-%x.conf", sum[:12]))
}

func (a *Agent) publishNginxSite(s *proto.AppSpec, id string) error {
	return a.publishNginxSiteOpts(s, id, true, true)
}

func (a *Agent) publishNginxSiteMode(s *proto.AppSpec, id string, saveRuntime bool) error {
	return a.publishNginxSiteOpts(s, id, saveRuntime, true)
}

func (a *Agent) publishNginxSiteOpts(s *proto.AppSpec, id string, saveRuntime, runTLSAfterStart bool) error {
	in, err := a.hostingInstance(s)
	if err != nil {
		return err
	}
	unlock, err := a.lockNginxInstances(in.Name)
	if err != nil {
		return err
	}
	defer unlock()
	file := a.nginxSitePath(s, in)
	base := filepath.Base(file)
	binding := a.readSiteBinding(s.Name)
	if binding.Instance != "" && binding.Instance != in.Name && exists(binding.File) {
		return errors.New("此站点还在另一个 nginx 实例中启用，请先在原配置下停止站点，再切换实例")
	}
	sitesRoot, err := openHostingSitesRoot(in, true)
	if err != nil {
		return err
	}
	defer sitesRoot.Close()
	before, readErr := readHostingSiteFile(sitesRoot, base)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	if readErr == nil && !strings.HasPrefix(string(before), ManagedMarker) {
		return errors.New("站点配置已存在且不是 Ferry 生成，拒绝覆盖")
	}
	if id == "" {
		if os.IsNotExist(readErr) {
			return nil
		}
		if err := removeHostingSiteFile(sitesRoot, base); err != nil {
			return err
		}
	} else {
		_, port := splitSiteListen(s.SitePort)
		if listeningPorts()[port] {
			own := false
			for _, l := range a.Sys.Listening(a.Sys.UnitProps(in.Unit).PID) {
				if strings.HasSuffix(l, ":"+strconv.Itoa(port)) {
					own = true
				}
			}
			if !own {
				if msg := a.portBusy(port, in.Unit); msg != "" {
					return errors.New(msg)
				}
			}
		}
		conf, err := os.ReadFile(a.verFile(s.Name, id, "nginx.conf"))
		if err != nil {
			return err
		}
		if !strings.HasPrefix(string(conf), ManagedMarker) {
			return errors.New("站点版本的 nginx 配置没有管理标记")
		}
		if err := a.prepareNginxSiteLogs(s, in.User); err != nil {
			return err
		}
		if s.TLS != nil {
			copy := *s
			copy.Unit = in.Unit
			copy.User = a.hostingCertUser(in)
			if err := a.tlsPrepare(&copy); err != nil {
				return err
			}
		}
		if err := writeHostingSiteFile(sitesRoot, base, conf); err != nil {
			return err
		}
	}
	revert := func() {
		if readErr == nil {
			_ = writeHostingSiteFile(sitesRoot, base, before)
		} else {
			_ = removeHostingSiteFile(sitesRoot, base)
		}
	}
	if err := a.checkHostingNginx(in); err != nil {
		revert()
		return fmt.Errorf("nginx 配置校验失败，原站点配置已保留：%w", err)
	}
	if err := a.Sys.Systemctl("reload", in.Unit); err != nil {
		revert()
		if rollback := a.Sys.Systemctl("reload", in.Unit); rollback != nil {
			return fmt.Errorf("重新加载 nginx 失败：%v；已还原配置文件，但重新加载原配置也失败：%v", err, rollback)
		}
		return fmt.Errorf("重新加载 nginx 失败，已重新加载原配置：%v", err)
	}
	if id != "" {
		rollbackLive := func(cause error) error {
			revert()
			if rerr := a.Sys.Systemctl("reload", in.Unit); rerr != nil {
				return fmt.Errorf("%v；已还原配置文件，但重新加载原配置失败：%v", cause, rerr)
			}
			return cause
		}
		if saveRuntime || !exists(filepath.Join(a.verMetaDir(s.Name, id), "nginx-runtime.json")) {
			if err := a.saveNginxRuntime(s, id); err != nil {
				return rollbackLive(err)
			}
		}
		b, _ := json.Marshal(nginxSiteBinding{Instance: in.Name, File: file})
		if err := writeFileAtomic(a.siteBindingFile(s.Name), b, 0o644); err != nil {
			return rollbackLive(err)
		}
		os.Remove(filepath.Join(a.appMetaDir(s.Name), "site-disabled"))
		if s.TLS != nil && runTLSAfterStart {
			copy := *s
			copy.Unit = in.Unit
			copy.User = a.hostingCertUser(in)
			a.tlsAfterStart(&copy)
		}
	}
	a.info(proto.EvReload, s.Name, "已更新 nginx 实例 %s 的站点配置", in.Name)
	return nil
}

// systemNginxMasterUser 读取系统 nginx systemd 单元的 User= 属性，区分 root master 与非 root master。
func (a *Agent) systemNginxMasterUser(unit string) (string, bool) {
	if unit == "" {
		unit = "nginx.service"
	}
	cmd := "systemctl show " + unit + " -p LoadState -p ExecStart -p User --no-pager"
	if unit != "nginx.service" {
		cmd = "systemctl show " + shellQuote(unit) + " -p LoadState -p ExecStart -p User --no-pager"
	}
	out, err := a.Sys.Shell(cmd, 5*time.Second)
	if err != nil {
		return "", false
	}
	_, user, known := parseSystemctlNginxShow(out)
	return user, known
}

// hostingCertUser 返回托管/系统 Nginx 读取 TLS 证书私钥所需的属组对应用户：
//   - 非系统托管实例：master 以 in.User 运行，证书属组归 in.User；
//   - 系统 nginx.service：仅当 systemd User= 为空/root/0（root master）时保持 root:root 最小权限，
//     若系统 nginx.service 配置了非 root User=，则返回该非 root 用户以便 master 能读取证书私钥。
func (a *Agent) hostingCertUser(in *proto.SoftwareInstance) string {
	if in == nil {
		return "root"
	}
	if in.Hosting == nil || !in.Hosting.System {
		return in.User
	}
	masterUser, known := a.systemNginxMasterUser(in.Unit)
	if known {
		if masterUser == "" || masterUser == "root" || masterUser == "0" {
			return "root"
		}
		if in.User != "" && in.User != "root" && in.User != "0" {
			return in.User
		}
		return masterUser
	}
	if in.User != "" && in.User != "root" && in.User != "0" {
		return in.User
	}
	return "root"
}

// hostingCheckCommand 校验托管/系统 Nginx 二进制属主链并按其实际运行身份构造降权后的 nginx -t 命令：
// 托管非 root 实例与配置了非 root User= 的系统 nginx.service 统一经 setpriv(+CAP_NET_BIND_SERVICE)/runuser/su 降权校验，
// 绝不以 UID 0 解析用户可写配置，杜绝 load_module 本地提权。
func (a *Agent) hostingCheckCommand(in *proto.SoftwareInstance) (string, error) {
	cmd, _, _, err := a.hostingCheckTarget(in)
	return cmd, err
}

func (a *Agent) hostingCheckTarget(in *proto.SoftwareInstance) (cmd, runUser, bin string, err error) {
	if in == nil || in.Hosting == nil {
		return "", "", "", errors.New("nginx 实例托管信息为空")
	}
	h := *in.Hosting
	if isRealSystem(a.Sys) {
		realBin, checkErr := resolveRootOwnedExec(h.Binary)
		if checkErr != nil {
			return "", "", "", fmt.Errorf("拒绝以 root 执行不可信的 nginx 程序 %s：%w", h.Binary, checkErr)
		}
		h.Binary = realBin
	}
	if h.System {
		masterUser, known := a.systemNginxMasterUser(in.Unit)
		if known {
			runUser = masterUser
		} else if isRealSystem(a.Sys) {
			pid := a.Sys.UnitProps(in.Unit).PID
			if pid <= 0 {
				return "", "", "", fmt.Errorf("无法确认系统 nginx 服务（%s）运行用户，已拒绝以 root 校验配置", in.Unit)
			}
			st, stErr := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
			if stErr != nil {
				return "", "", "", fmt.Errorf("无法确认系统 nginx 进程（PID %d）属主，已拒绝以 root 校验配置", pid)
			}
			uid, ok := procStatusUID(string(st))
			if !ok {
				return "", "", "", fmt.Errorf("无法解析系统 nginx 进程（PID %d）UID，已拒绝以 root 校验配置", pid)
			}
			if uid != 0 {
				runUser = strconv.Itoa(uid)
			}
		}
	} else {
		runUser = strings.TrimSpace(in.User)
		if isRealSystem(a.Sys) && runUser == "" {
			return "", "", "", fmt.Errorf("托管 nginx 实例 %s 缺少运行用户，已拒绝以 root 校验配置", in.Name)
		}
	}
	cmd, err = nginxDropPrivCommand(runUser, nginxCheckCommand(&h))
	return cmd, runUser, h.Binary, err
}

// checkHostingNginx 以与所选 Nginx 实例一致的最小权限校验配置（非 root 实例降权并仅保留 CAP_NET_BIND_SERVICE）。
func (a *Agent) checkHostingNginx(in *proto.SoftwareInstance) error {
	cmd, runUser, bin, err := a.hostingCheckTarget(in)
	if err != nil {
		return err
	}
	out, err := a.Sys.Shell(cmd+" 2>&1", 15*time.Second)
	if err != nil {
		msg := strings.TrimSpace(out)
		if hint := nginxBindPermissionHint(runUser, bin, out); hint != "" {
			msg += " " + hint
		}
		return fmt.Errorf("%w %s", err, msg)
	}
	if strings.Contains(out, "conflicting server name") {
		return errors.New(strings.TrimSpace(out))
	}
	return nil
}

// root 校验之前准备本站点的日志，避免 nginx -t 创建 root 属主的文件后，
// 非 root master 重载时打不开。只处理生成的两个日志，不截断现有内容。
func (a *Agent) prepareNginxSiteLogs(s *proto.AppSpec, user string) error {
	uid, gid, err := a.Sys.LookupUser(user)
	if err != nil {
		return err
	}
	logs := filepath.Join(a.sharedDir(s.Name), "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		return err
	}
	fi, err := os.Lstat(logs)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("站点日志目录不是普通目录：%s", logs)
	}
	for _, name := range []string{"access.log", "error.log"} {
		file := filepath.Join(logs, name)
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
		if err == nil {
			err = f.Close()
		}
		if err != nil && !os.IsExist(err) {
			return err
		}
		fi, err := os.Lstat(file)
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("站点日志不是普通文件：%s", file)
		}
		if err := a.Sys.Lchown(file, uid, gid); err != nil {
			return err
		}
	}
	return a.Sys.Lchown(logs, uid, gid)
}

// standaloneUnits 这个应用以前自带 nginx 时的单元（Ferry 生成的，同一项目、同一应用）：改用 nginx 实例后不再需要。
func (a *Agent) standaloneUnits(s *proto.AppSpec) []string {
	var out []string
	for unit, v := range a.managedUnits() {
		if v[0] == a.req.Project && v[1] == s.Name && (v[2] == "" || a.req.Target == "" || v[2] == a.req.Target) {
			out = append(out, unit)
		}
	}
	sort.Strings(out)
	return out
}

// retireUnits 改用 nginx 实例成功后：停用并删掉自带 nginx 的单元。
func (a *Agent) retireUnits(s *proto.AppSpec, units []string) {
	for _, u := range units {
		if err := a.Sys.Systemctl("disable", u); err != nil {
			a.warn(proto.EvWarn, s.Name, "取消 %s 的开机自启失败：%v", u, err)
		}
		if err := os.Remove(a.unitPath(u)); err != nil && !os.IsNotExist(err) {
			a.warn(proto.EvWarn, s.Name, "删除 %s 失败：%v", a.unitPath(u), err)
			continue
		}
		a.info(proto.EvInfo, s.Name, "已删除原来自带 nginx 的服务 %s（改用 nginx 实例 %s）", u, s.NginxInstance)
	}
	if len(units) > 0 {
		if err := a.Sys.Systemctl("daemon-reload"); err != nil {
			a.warn(proto.EvWarn, s.Name, "%v", err)
		}
	}
}

func splitSiteListen(s string) (string, int) {
	host := ""
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		host = s[:i]
		s = s[i+1:]
	}
	p, _ := strconv.Atoi(s)
	return host, p
}
func (a *Agent) controlNginxSite(s *proto.AppSpec, action string) error {
	cur := a.current(s.Name)
	if cur == "" {
		return errors.New("站点还没有部署")
	}
	if action == "stop" {
		if err := a.publishNginxSite(s, ""); err != nil {
			return err
		}
		return writeFileAtomic(filepath.Join(a.appMetaDir(s.Name), "site-disabled"), []byte("disabled\n"), 0o644)
	}
	if err := a.publishNginxSite(s, cur); err != nil {
		return err
	}
	return a.waitProbe(s)
}
func (a *Agent) nginxSiteStatus(s *proto.AppSpec, st *proto.AppStatus) {
	in, err := a.loadHostingInstance(s.NginxInstance)
	if err != nil || in.Hosting == nil {
		st.Active = "inactive"
		st.Problem = "所选 nginx 实例不存在"
		if err != nil {
			st.Problem = "nginx 实例检测失败：" + err.Error()
		}
		return
	}
	p := a.unitProps(in.Unit)
	st.Unit = in.Unit
	st.PID = p.PID
	st.Since = p.Since
	st.Active = p.Active
	st.Sub = p.Sub
	st.Port = healthPort(s.Health)
	if !exists(a.nginxSitePath(s, in)) {
		st.Active = "inactive"
		st.PID = 0
		st.Problem = "站点已停用或尚未发布"
		return
	}
	st.Listen = []string{s.SitePort}
	st.Sites = []proto.Site{{Listen: []string{s.SitePort}, Names: s.SiteNames, File: a.nginxSitePath(s, in)}}
	if isRunning(p) && (s.Health.TCP != "" || s.Health.HTTP != "") {
		ok := a.Sys.Probe(s.Health) == nil
		st.Healthy = &ok
	}
}
