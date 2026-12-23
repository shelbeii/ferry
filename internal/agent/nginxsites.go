package agent

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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
	h := in.Hosting
	if !h.System && (!hostingPathWithin(in.Dir, h.Config) || !hostingPathWithin(in.Dir, h.Sites) || strings.TrimSuffix(h.Prefix, "/") != in.Dir || !filepath.IsAbs(h.Binary)) {
		return nil, errors.New("nginx 实例的托管路径记录无效")
	}
	if !h.System {
		if _, err := os.Lstat(h.Sites); err == nil {
			if _, _, _, err := resolveConfigWithinRoots(h.Sites, []string{in.Dir}); err != nil {
				return nil, errors.New("nginx 站点配置目录存在越界符号链接")
			}
		}
	}
	if h.System && s.NginxInstance != proto.SystemNginxInstance {
		return nil, errors.New("软件安装记录不能冒充系统 nginx 实例")
	}
	if !isRunning(a.Sys.UnitProps(in.Unit)) {
		return nil, fmt.Errorf("nginx 实例 %s 未运行，请先在软件中启动它", in.Name)
	}
	return in, nil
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
	return a.publishNginxSiteMode(s, id, true)
}

func (a *Agent) publishNginxSiteMode(s *proto.AppSpec, id string, saveRuntime bool) error {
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
	if err := os.MkdirAll(in.Hosting.Sites, 0o755); err != nil {
		return err
	}
	if !in.Hosting.System {
		if _, _, _, err := resolveConfigWithinRoots(in.Hosting.Sites, []string{in.Dir}); err != nil {
			return errors.New("nginx 站点配置目录存在越界符号链接")
		}
	}
	sitesRoot, err := os.OpenRoot(in.Hosting.Sites)
	if err != nil {
		return err
	}
	defer sitesRoot.Close()
	writeSiteFile := func(data []byte) error {
		var tok [8]byte
		if _, err := rand.Read(tok[:]); err != nil {
			return err
		}
		tmpName := ".ferry-site-" + hex.EncodeToString(tok[:])
		f, err := sitesRoot.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			_ = sitesRoot.Remove(tmpName)
			return err
		}
		if err := f.Chmod(0o644); err != nil {
			f.Close()
			_ = sitesRoot.Remove(tmpName)
			return err
		}
		if err := f.Sync(); err != nil {
			f.Close()
			_ = sitesRoot.Remove(tmpName)
			return err
		}
		if err := f.Close(); err != nil {
			_ = sitesRoot.Remove(tmpName)
			return err
		}
		if err := sitesRoot.Rename(tmpName, base); err != nil {
			_ = sitesRoot.Remove(tmpName)
			return err
		}
		return nil
	}
	var before []byte
	var readErr error
	if st, lerr := sitesRoot.Lstat(base); lerr == nil {
		if !st.Mode().IsRegular() {
			return errors.New("站点配置路径不是普通文件，拒绝覆盖")
		}
		bf, oerr := sitesRoot.Open(base)
		if oerr != nil {
			readErr = oerr
		} else {
			before, readErr = io.ReadAll(io.LimitReader(bf, 4<<20))
			bf.Close()
		}
	} else {
		readErr = lerr
	}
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
		if err := sitesRoot.Remove(base); err != nil && !os.IsNotExist(err) {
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
			copy.User = in.User
			if err := a.tlsPrepare(&copy); err != nil {
				return err
			}
		}
		if err := writeSiteFile(conf); err != nil {
			return err
		}
	}
	revert := func() {
		if readErr == nil {
			_ = writeSiteFile(before)
		} else {
			_ = sitesRoot.Remove(base)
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
		if s.TLS != nil {
			copy := *s
			copy.Unit = in.Unit
			copy.User = in.User
			a.tlsAfterStart(&copy)
		}
	}
	a.info(proto.EvReload, s.Name, "已更新 nginx 实例 %s 的站点配置", in.Name)
	return nil
}

// nginx -t 会打开日志并测试监听端口。普通 runuser 不继承 systemd 给实例的
// CAP_NET_BIND_SERVICE，因而会把正常监听 80/443（或 81）的实例误判为配置错误。
// 和软件配置编辑中的检查一致，由 root agent 校验所选实例，实际重载仍由原服务执行。
func (a *Agent) checkHostingNginx(in *proto.SoftwareInstance) error {
	out, err := a.Sys.Shell(nginxCheckCommand(in.Hosting)+" 2>&1", 15*time.Second)
	if err != nil {
		return fmt.Errorf("%w %s", err, strings.TrimSpace(out))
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
