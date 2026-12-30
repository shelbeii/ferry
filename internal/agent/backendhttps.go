package agent

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

type backendHTTPSState struct {
	Domains  []string `json:"domains"`
	Port     int      `json:"port"`
	Unit     string   `json:"unit"`
	Instance string   `json:"instance,omitempty"`
	Custom   bool     `json:"custom,omitempty"`
}

type backendHTTPSRelease struct {
	Upstream string       `json:"upstream"`
	Health   proto.Health `json:"health"`
}

func (a *Agent) backendHTTPSRelease(app, id string) (backendHTTPSRelease, bool) {
	var release backendHTTPSRelease
	data, err := os.ReadFile(filepath.Join(a.verMetaDir(app, id), "https-release.json"))
	return release, err == nil && json.Unmarshal(data, &release) == nil
}

func validateBackendHTTPS(root string, s *proto.AppSpec) error {
	h := s.HTTPS
	if s.Type == proto.TypeStatic || s.Job != nil || h.Port < 1 || h.Port > 65535 || len(h.TLS.Domains) == 0 ||
		!strings.HasPrefix(h.Config, ManagedMarker) || !strings.Contains(h.Config, proto.BackendHTTPSUpstream) || (h.Cert == "") != (h.Key == "") {
		return fmt.Errorf("%s：后端 HTTPS 配置无效", s.Name)
	}
	if h.Instance != "" {
		if h.Instance != proto.SystemNginxInstance && !reInstName.MatchString(h.Instance) {
			return fmt.Errorf("%s：nginx 实例名无效", s.Name)
		}
	} else {
		if !strings.HasSuffix(h.Unit, ".service") || !reSafe.MatchString(strings.ReplaceAll(h.Unit, "@", "_")) ||
			!strings.HasPrefix(h.UnitText, ManagedMarker) || !reNginxLink.MatchString(s.RuntimeNginx) ||
			!(path.IsAbs(h.Binary) || filepath.IsAbs(h.Binary)) || !(path.IsAbs(h.Prefix) || filepath.IsAbs(h.Prefix)) {
			return fmt.Errorf("%s：本机 HTTPS nginx 的配置无效", s.Name)
		}
		if root != "" {
			wantBin := filepath.Join(filepath.Clean(root), "runtimes", s.RuntimeNginx, "nginx")
			if filepath.Clean(filepath.FromSlash(h.Binary)) != wantBin {
				return fmt.Errorf("%s：本机 HTTPS nginx 程序路径必须为 runtimes/%s/nginx", s.Name, s.RuntimeNginx)
			}
		}
	}
	if h.Instance == "" && (h.Unit == s.Unit || s.ZD != nil && h.Unit != s.ZD.ProxyUnit) {
		return fmt.Errorf("%s：HTTPS 代理单元无效", s.Name)
	}
	return nil
}

func (a *Agent) backendHTTPSFile(app string) string {
	return filepath.Join(a.appMetaDir(app), "https.json")
}

func (a *Agent) readBackendHTTPS(app string) (state backendHTTPSState) {
	b, _ := os.ReadFile(a.backendHTTPSFile(app))
	json.Unmarshal(b, &state)
	return state
}

func (a *Agent) httpsProblem(app, msg string) {
	a.setHTTPSProblem(app, "https-error", msg)
}

func (a *Agent) setHTTPSProblem(app, name, msg string) {
	p := filepath.Join(a.appMetaDir(app), name)
	if msg == "" {
		os.Remove(p)
	} else {
		writeFileAtomic(p, []byte(msg), 0o644)
	}
}

func (a *Agent) backendHTTPSStatus(s *proto.AppSpec) *proto.HTTPSStatus {
	state := a.readBackendHTTPS(s.Name)
	if s.HTTPS == nil && state.Unit == "" {
		return nil
	}
	out := &proto.HTTPSStatus{Domains: state.Domains, Port: state.Port, Custom: state.Custom}
	if state.Unit == "" {
		out.Domains, out.Port, out.Custom = s.HTTPS.TLS.Domains, s.HTTPS.Port, s.HTTPS.Cert != ""
		out.Problem = "HTTPS 尚未配置成功"
	} else {
		out.Active = isRunning(a.unitProps(state.Unit))
		dir := a.tlsDir(s.Name)
		if state.Custom {
			dir = filepath.Join(a.appMetaDir(s.Name), "tls-custom")
		}
		if cert, err := certInfo(dir); err == nil {
			out.Expires, out.Temp = &cert.NotAfter, cert.Subject.CommonName == tempCertName
			if !a.Sys.Now().Before(cert.NotAfter) {
				out.Problem = "证书已到期"
			}
		} else {
			out.Problem = "无法读取 HTTPS 证书"
		}
		if !out.Active {
			out.Problem = "HTTPS 的 nginx 未运行"
		}
	}
	for _, name := range []string{"https-error", "https-renew-error"} {
		if problem, err := os.ReadFile(filepath.Join(a.appMetaDir(s.Name), name)); err == nil {
			out.Problem = string(problem)
			break
		}
	}
	return out
}

func (a *Agent) checkBackendHTTPS(s *proto.AppSpec) error {
	h := s.HTTPS
	unit := h.Unit
	if h.Instance != "" {
		in, err := a.hostingInstance(&proto.AppSpec{NginxInstance: h.Instance})
		if err != nil {
			return err
		}
		unit = in.Unit
	}
	if h.HTTP {
		if msg := a.portBusy(80, unit); msg != "" {
			return fmt.Errorf("%s。可用同一个 nginx 实例，或改用 DNS 验证", msg)
		}
	}
	if msg := a.portBusy(h.Port, unit); msg != "" {
		return errors.New(msg)
	}
	return nil
}

// applyBackendHTTPS 在应用通过健康检查后更新独立 HTTPS 入口。
func (a *Agent) applyBackendHTTPS(s *proto.AppSpec, port int) error {
	if s.HTTPS == nil {
		if err := a.removeBackendHTTPS(s); err != nil {
			a.warn(proto.EvCert, s.Name, "移除 HTTPS 失败：%v", err)
			return err
		}
		return nil
	}
	if err := a.configureBackendHTTPS(s, port); err != nil {
		a.httpsProblem(s.Name, err.Error())
		a.warn(proto.EvCert, s.Name, "HTTPS 没配好：%v", err)
		return err
	}
	a.finishBackendHTTPS(s)
	return nil
}

func (a *Agent) rollbackBackendHTTPS(s *proto.AppSpec, id string) {
	if s.HTTPS == nil || id == LegacyID {
		return
	}
	spec, h := *s, *s.HTTPS
	if release, ok := a.backendHTTPSRelease(s.Name, id); ok {
		h.Upstream = release.Upstream
	}
	spec.HTTPS = &h
	a.applyBackendHTTPS(&spec, 0)
}

func (a *Agent) switchZDProxy(s *proto.AppSpec, port int) error {
	if s.HTTPS == nil || s.HTTPS.Instance != "" {
		return a.zdProxy(s, port)
	}
	if err := a.configureBackendHTTPS(s, port); err != nil {
		a.httpsProblem(s.Name, err.Error())
		a.warn(proto.EvCert, s.Name, "HTTPS 没配好：%v", err)
		if a.readBackendHTTPS(s.Name).Unit != "" {
			return err // 入口正在服务，必须保留它正在转发的槽位。
		}
		if hasHTTPProxyConf(s.ZD.ProxyConf) {
			return a.zdProxy(s, port) // 原有 HTTP 入口仍可继续使用。
		}
		return err
	}
	return nil
}

// hasHTTPProxyConf 判断 ZD ProxyConf 是否为可独立运行的 HTTP 转发配置（而非无 listen 时的 HTTPS 占位注释）。
// 同时兼容旧/当前引擎生成的 "# 由 ferry 生成" 配置头与 ManagedMarker 配置头。
func hasHTTPProxyConf(conf string) bool {
	if !strings.Contains(conf, proto.ProxyPort) {
		return false
	}
	if !strings.HasPrefix(conf, ManagedMarker) && !strings.HasPrefix(conf, "# 由 ferry 生成") {
		return false
	}
	for _, line := range strings.Split(conf, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return true
		}
	}
	return false
}

func (a *Agent) configureBackendHTTPS(s *proto.AppSpec, port int) error {
	h := s.HTTPS
	old := a.readBackendHTTPS(s.Name)
	if old.Unit != "" && (old.Instance != h.Instance || (h.Instance == "" && old.Unit != h.Unit)) {
		return errors.New("HTTPS 已绑定其他 nginx 入口，请先去掉 https 配置并部署一次，再更换入口")
	}
	if err := a.checkBackendHTTPS(s); err != nil {
		return err
	}
	if port == 0 {
		if s.Docker != nil && s.Docker.ExposeWarn {
			a.warn(proto.EvCert, s.Name, "docker.ports 包含非回环地址监听；只经 HTTPS 对外时请改为 127.0.0.1:端口:容器端口，避免容器绕过防火墙直接暴露")
		} else {
			_, upstreamPort, _ := net.SplitHostPort(h.Upstream)
			n, _ := strconv.Atoi(upstreamPort)
			if pid := a.unitProps(s.Unit).PID; n > 0 && pid > 0 {
				for _, listen := range a.Sys.Listening(pid) {
					addr, bound := splitSiteListen(listen)
					if bound == n && (addr == "*" || addr == "0.0.0.0" || addr == "[::]" || addr == "::") {
						a.warn(proto.EvCert, s.Name, "后端端口 %d 也监听非本机地址；只经 HTTPS 对外时请让后端监听 127.0.0.1", n)
						break
					}
				}
			}
		}
	}
	if err := os.MkdirAll(a.appMetaDir(s.Name), 0o755); err != nil {
		return err
	}
	if h.Cert == "" && h.TLS.DNS == "" {
		webroot := filepath.Join(a.appMetaDir(s.Name), "acme-web")
		if filepath.Clean(h.TLS.Webroot) != webroot {
			return errors.New("HTTPS 验证目录与应用不匹配")
		}
		if err := os.MkdirAll(webroot, 0o755); err != nil {
			return err
		}
	}
	conf := filepath.Join(a.appMetaDir(s.Name), "https.conf")
	unit, user := h.Unit, s.User
	var hosted *proto.SoftwareInstance
	if h.Instance != "" {
		in, err := a.hostingInstance(&proto.AppSpec{NginxInstance: h.Instance})
		if err != nil {
			return err
		}
		unlock, err := a.lockNginxInstances(in.Name)
		if err != nil {
			return err
		}
		defer unlock()
		hosted, unit, user = in, in.Unit, a.hostingCertUser(in)
		conf = a.nginxSitePath(s, in)
	} else if s.ZD != nil {
		conf = filepath.Join(a.appMetaDir(s.Name), "proxy.conf")
	}
	if hosted == nil && filepath.Clean(h.Prefix) != filepath.Join(a.appMetaDir(s.Name), "https-nginx") {
		return errors.New("HTTPS nginx 的运行目录与应用不匹配")
	}
	certSpec := proto.AppSpec{Name: s.Name, User: user, Unit: unit, TLS: &h.TLS}
	restoreCert := func() {}
	if h.Cert == "" {
		if err := a.tlsPrepare(&certSpec); err != nil {
			return err
		}
	} else {
		restore, err := a.loadCustomCertificate(s.Name, user, h)
		if err != nil {
			return err
		}
		restoreCert = restore
	}
	upstream := strings.ReplaceAll(h.Upstream, proto.ProxyPort, strconv.Itoa(port))
	text := []byte(strings.ReplaceAll(h.Config, proto.BackendHTTPSUpstream, upstream))
	if err := a.installBackendProxy(s, conf, text, hosted); err != nil {
		restoreCert()
		return err
	}
	state, _ := json.Marshal(backendHTTPSState{Domains: h.TLS.Domains, Port: h.Port, Unit: unit, Instance: h.Instance, Custom: h.Cert != ""})
	if err := writeFileAtomic(a.backendHTTPSFile(s.Name), state, 0o644); err != nil {
		return err
	}
	a.httpsProblem(s.Name, "")
	return nil
}

func (a *Agent) installBackendProxy(s *proto.AppSpec, conf string, text []byte, hosted *proto.SoftwareInstance) error {
	h := s.HTTPS
	if hosted != nil {
		sitesRoot, err := openHostingSitesRoot(hosted, true)
		if err != nil {
			return err
		}
		defer sitesRoot.Close()
		base := filepath.Base(conf)
		before, readErr := readHostingSiteFile(sitesRoot, base)
		if readErr != nil && !os.IsNotExist(readErr) {
			return readErr
		}
		if readErr == nil && !strings.HasPrefix(string(before), ManagedMarker) {
			return errors.New("站点配置已存在且不是 Ferry 生成")
		}
		if err := writeHostingSiteFile(sitesRoot, base, text); err != nil {
			return err
		}
		revert := func(err error) error {
			if readErr == nil {
				_ = writeHostingSiteFile(sitesRoot, base, before)
			} else {
				_ = removeHostingSiteFile(sitesRoot, base)
			}
			return err
		}
		if err := a.checkHostingNginx(hosted); err != nil {
			return revert(err)
		}
		if err := a.reloadUnitAndWait(hosted.Unit); err != nil {
			return revert(err)
		}
		return nil
	}
	if a.req != nil && a.req.Root != "" && s.RuntimeNginx != "" {
		wantBin := filepath.Join(a.nginxDir(), s.RuntimeNginx, "nginx")
		if filepath.Clean(filepath.FromSlash(h.Binary)) != wantBin {
			return fmt.Errorf("本机 HTTPS nginx 程序路径无效：%s", h.Binary)
		}
	}
	before, err := os.ReadFile(conf)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	unitBefore, err := os.ReadFile(a.unitPath(h.Unit))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if unitBefore != nil && !strings.HasPrefix(string(unitBefore), ManagedMarker) {
		return errors.New("HTTPS 单元已存在且不是 Ferry 生成")
	}
	if err := writeFileAtomic(conf, text, 0o644); err != nil {
		return err
	}
	revert := func(err error) error {
		if before == nil {
			os.Remove(conf)
		} else {
			writeFileAtomic(conf, before, 0o644)
		}
		return err
	}
	uid, gid, err := a.Sys.LookupUser(s.User)
	if err != nil {
		return revert(err)
	}
	if err := os.MkdirAll(h.Prefix, 0o755); err != nil {
		return revert(err)
	}
	if err := safeChmodNoFollow(h.Prefix, 0o755); err != nil {
		return revert(err)
	}
	for _, sub := range []string{"run", "tmp", "tmp/client_body", "tmp/proxy", "tmp/fastcgi", "tmp/uwsgi", "tmp/scgi"} {
		if err := ensureSafeDataSubdir(a.Sys, h.Prefix, sub, 0o750, uid, gid, true, false); err != nil {
			return revert(err)
		}
	}
	prefixRoot, err := safeOpenRoot(h.Prefix)
	if err != nil {
		return revert(err)
	}
	defer prefixRoot.Close()
	// 在 os.Root 约束下安全创建 run/nginx.pid 并移交服务用户，消除软链逃逸与属主竞态。
	pidRel := "run/nginx.pid"
	if st, lerr := prefixRoot.Lstat(pidRel); lerr == nil {
		if !st.Mode().IsRegular() {
			return revert(errors.New("nginx.pid 不是普通文件"))
		}
		if isRealSystem(a.Sys) {
			if err := safeRootChmodChownNoFollow(prefixRoot, pidRel, 0o640, uid, gid); err != nil {
				return revert(err)
			}
		} else if err := a.Sys.Lchown(filepath.Join(h.Prefix, "run", "nginx.pid"), uid, gid); err != nil {
			return revert(err)
		}
	} else if os.IsNotExist(lerr) {
		pf, oerr := prefixRoot.OpenFile(pidRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
		if oerr != nil {
			return revert(oerr)
		}
		if isRealSystem(a.Sys) {
			if cerr := pf.Chown(uid, gid); cerr != nil {
				_ = pf.Close()
				return revert(cerr)
			}
		}
		if cerr := pf.Close(); cerr != nil {
			return revert(cerr)
		}
		if !isRealSystem(a.Sys) {
			if err := a.Sys.Lchown(filepath.Join(h.Prefix, "run", "nginx.pid"), uid, gid); err != nil {
				return revert(err)
			}
		}
	} else {
		return revert(lerr)
	}
	bin := h.Binary
	if isRealSystem(a.Sys) {
		realBin, checkErr := resolveRootOwnedExec(bin)
		if checkErr != nil {
			return revert(fmt.Errorf("拒绝以 root 执行不可信的 nginx 程序 %s：%w", bin, checkErr))
		}
		bin = realBin
	}
	innerCmd := shellQuote(bin) + " -t -q -e stderr -p " + shellQuote(h.Prefix+"/") + " -c " + shellQuote(conf)
	cmd, err := nginxDropPrivCommand(s.User, innerCmd)
	if err != nil {
		return revert(err)
	}
	if out, err := a.Sys.Shell(cmd+" 2>&1", 15*time.Second); err != nil {
		msg := strings.TrimSpace(out)
		if hint := nginxBindPermissionHint(s.User, bin, out); hint != "" {
			msg += " " + hint
		}
		return revert(fmt.Errorf("nginx 配置检查失败：%s %w", msg, err))
	}
	restoreUnit := func(err error) error {
		if unitBefore == nil {
			os.Remove(a.unitPath(h.Unit))
		} else {
			writeFileAtomic(a.unitPath(h.Unit), unitBefore, 0o644)
		}
		a.Sys.Systemctl("daemon-reload")
		return revert(err)
	}
	if err := a.installUnit(s.Name, h.Unit, []byte(h.UnitText)); err != nil {
		return restoreUnit(err)
	}
	if isRunning(a.unitProps(h.Unit)) {
		if err := a.reloadUnitAndWait(h.Unit); err != nil {
			return restoreUnit(err)
		}
	} else if err := a.Sys.Systemctl("start", h.Unit); err != nil {
		return restoreUnit(err)
	}
	if err := a.Sys.Systemctl("enable", h.Unit); err != nil {
		a.warn(proto.EvCert, s.Name, "启用 HTTPS 开机自启失败：%v", err)
	}
	return nil
}

func (a *Agent) loadCustomCertificate(app, user string, h *proto.BackendHTTPS) (func(), error) {
	cert, err := infoReadFile(h.Cert, 1024*1024)
	if err != nil {
		return nil, fmt.Errorf("读取证书：%w", err)
	}
	key, err := infoReadFile(h.Key, 1024*1024)
	if err != nil {
		return nil, fmt.Errorf("读取证书私钥：%w", err)
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return nil, fmt.Errorf("证书与私钥无效：%w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	now := a.Sys.Now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return nil, errors.New("自带证书不在有效期内")
	}
	for _, d := range h.TLS.Domains {
		if !slices.Contains(leaf.DNSNames, d) {
			if err := leaf.VerifyHostname(d); err != nil {
				return nil, err
			}
		}
	}
	_, gid, err := a.Sys.LookupUser(user)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(a.appMetaDir(app), "tls-custom")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	if err := a.Sys.Lchown(dir, 0, gid); err != nil {
		return nil, err
	}
	type certPart struct {
		file     string
		previous []byte
	}
	var saved []certPart
	restore := func() {
		for _, part := range saved {
			if part.previous == nil {
				os.Remove(part.file)
			} else if writeFileAtomic(part.file, part.previous, 0o640) == nil {
				a.Sys.Lchown(part.file, 0, gid)
			}
		}
	}
	for name, data := range map[string][]byte{certFile: cert, certKeyFile: key} {
		p := filepath.Join(dir, name)
		previous, err := os.ReadFile(p)
		if err != nil && !os.IsNotExist(err) {
			restore()
			return nil, err
		}
		saved = append(saved, certPart{p, previous})
		if err := writeFileAtomic(p, data, 0o640); err != nil {
			restore()
			return nil, err
		}
		if err := a.Sys.Lchown(p, 0, gid); err != nil {
			restore()
			return nil, err
		}
	}
	return restore, nil
}

func (a *Agent) finishBackendHTTPS(s *proto.AppSpec) {
	state := a.readBackendHTTPS(s.Name)
	if state.Unit == "" || state.Custom {
		if state.Custom {
			os.Remove(a.acmeRecordPath(s.Name))
			a.httpsRenewalProblem(s.Name, "")
		}
		return
	}
	user := s.User
	if state.Instance != "" {
		if in, err := a.loadHostingInstance(state.Instance); err == nil {
			user = a.hostingCertUser(in)
		}
	}
	a.configureRenewal(&proto.AppSpec{Name: s.Name, Unit: state.Unit, User: user, TLS: &s.HTTPS.TLS}, true)
}

func (a *Agent) removeBackendHTTPS(s *proto.AppSpec) error {
	old := a.readBackendHTTPS(s.Name)
	if old.Unit == "" {
		a.httpsProblem(s.Name, "")
		a.httpsRenewalProblem(s.Name, "")
		return nil
	}
	if old.Instance != "" {
		in, err := a.loadHostingInstance(old.Instance)
		if err != nil {
			return err
		}
		if in.Kind != "nginx" || in.Hosting == nil {
			return fmt.Errorf("%s 不是支持托管站点的独立 nginx 实例", old.Instance)
		}
		if in.Hosting.System && old.Instance != proto.SystemNginxInstance {
			return errors.New("软件安装记录不能冒充系统 nginx 实例")
		}
		if err := validateHostingPaths(in); err != nil {
			return err
		}
		unlock, err := a.lockNginxInstances(old.Instance)
		if err != nil {
			return err
		}
		defer unlock()
		sitesRoot, err := openHostingSitesRoot(in, false)
		if err != nil {
			if !os.IsNotExist(err) {
				return err
			}
		} else {
			defer sitesRoot.Close()
			base := filepath.Base(a.nginxSitePath(s, in))
			before, readErr := readHostingSiteFile(sitesRoot, base)
			if readErr != nil && !os.IsNotExist(readErr) {
				return readErr
			}
			if readErr == nil && len(before) > 0 {
				if !strings.HasPrefix(string(before), ManagedMarker) {
					return errors.New("nginx 站点配置已由其他程序接管")
				}
				if err := removeHostingSiteFile(sitesRoot, base); err != nil {
					return err
				}
				if err := a.reloadHosting(in); err != nil {
					_ = writeHostingSiteFile(sitesRoot, base, before)
					return err
				}
			}
		}
	} else if s.ZD == nil || s.ZD.ProxyUnit != old.Unit {
		if exists(a.unitPath(old.Unit)) {
			if b, err := os.ReadFile(a.unitPath(old.Unit)); err != nil || !strings.HasPrefix(string(b), ManagedMarker) {
				return errors.New("HTTPS 单元已由其他程序接管")
			}
			if err := a.Sys.Systemctl("disable", "--now", old.Unit); err != nil {
				return err
			}
			if err := os.Remove(a.unitPath(old.Unit)); err != nil {
				return err
			}
			a.Sys.Systemctl("daemon-reload")
		}
	}
	for _, p := range []string{a.acmeRecordPath(s.Name), a.backendHTTPSFile(s.Name)} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, dir := range []string{a.tlsDir(s.Name), filepath.Join(a.appMetaDir(s.Name), "tls-custom")} {
		os.Remove(filepath.Join(dir, certKeyFile))
		os.Remove(filepath.Join(dir, certFile))
		os.Remove(dir)
	}
	a.httpsProblem(s.Name, "")
	a.httpsRenewalProblem(s.Name, "")
	return nil
}

func (a *Agent) acmeRecordPath(app string) string {
	return filepath.Join(a.acmeDir(), "apps", app+".json")
}

func (a *Agent) renewBackendHTTPS() int {
	if len(a.req.Apps) != 1 {
		return a.result(proto.CodeBadInput, "请选择一个应用", nil)
	}
	app := a.req.Apps[0].Name
	err := a.renewSavedBackendHTTPS(app, true)
	if errors.Is(err, ErrLocked) {
		return a.result(proto.CodeLocked, err.Error(), nil)
	}
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	return a.result(proto.CodeOK, "HTTPS 证书已续期", nil)
}

func (a *Agent) renewSavedBackendHTTPS(app string, force bool) error {
	unlock, err := a.lock(0)
	if err != nil {
		return err
	}
	defer unlock()
	state := a.readBackendHTTPS(app)
	if state.Unit == "" || state.Custom {
		return errors.New("此应用没有由 Ferry 自动续期的 HTTPS 证书")
	}
	if !isRunning(a.unitProps(state.Unit)) {
		if force {
			return errors.New("HTTPS 的 nginx 未运行")
		}
		return nil
	}
	var rec acmeRecord
	data, err := os.ReadFile(a.acmeRecordPath(app))
	if err != nil {
		return fmt.Errorf("无法读取 HTTPS 续期配置，请重新部署：%w", err)
	}
	if err := json.Unmarshal(data, &rec); err != nil || rec.App != app || rec.Unit != state.Unit {
		return errors.New("HTTPS 续期配置无效，请重新部署")
	}
	if err := a.ensureCert(rec, force); err != nil {
		a.httpsRenewalProblem(app, "续期失败："+err.Error())
		return err
	}
	a.httpsRenewalProblem(app, "")
	return nil
}

func (a *Agent) httpsRenewalProblem(app, msg string) {
	a.setHTTPSProblem(app, "https-renew-error", msg)
}
