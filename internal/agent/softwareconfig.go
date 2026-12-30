package agent

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/filetext"
	"github.com/captain/ferry/internal/proto"
	"gopkg.in/yaml.v3"
)

func (a *Agent) softwareConfig() int {
	q := a.req.SoftwareConfig
	if q == nil {
		return a.result(proto.CodeBadInput, "缺少软件配置请求", nil)
	}
	it, in, err := a.configSoftware(q)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	if q.Operation == "associate" {
		if err := a.associateConfig(it, q.FilePath); err != nil {
			return a.result(proto.CodeBadInput, err.Error(), nil)
		}
		return a.result(proto.CodeOK, "配置文件已关联", a.discoverConfigs(it, in))
	}
	report := a.discoverConfigs(it, in)
	if q.Operation == "list" {
		return a.result(proto.CodeOK, "", report)
	}
	var selected *proto.SoftwareConfigFile
	for i := range report.Files {
		if report.Files[i].ID == q.ID {
			selected = &report.Files[i]
			break
		}
	}
	if selected == nil {
		return a.result(proto.CodeBadInput, "配置不存在或与此软件不关联，请刷新配置列表", nil)
	}
	c := *selected
	roots := a.configAllowedRoots(it, in, c)
	if q.Operation == "read" {
		doc, _, _, err := a.readConfigChecked(c, roots)
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		return a.result(proto.CodeOK, "", struct {
			*filetext.Document
			Apply string `json:"apply"`
		}{doc, c.Apply})
	}
	if c.ReadOnly != "" {
		return a.result(proto.CodeBadInput, c.ReadOnly, nil)
	}
	dir := a.swDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return a.result(proto.CodeFailed, "无法创建软件配置锁目录："+err.Error(), nil)
	}
	unlock, err := a.Sys.Lock(filepath.Join(dir, "config-"+c.ID+".lock"), 30*time.Second)
	if errors.Is(err, ErrLocked) {
		return a.result(proto.CodeLocked, "另一个操作正在修改此配置，请稍后重试", nil)
	}
	if err != nil {
		return a.result(proto.CodeFailed, "无法锁定软件配置："+err.Error(), nil)
	}
	defer unlock()
	switch q.Operation {
	case "save", "restore":
		if q.Operation == "save" && q.Content == nil {
			return a.result(proto.CodeBadInput, "没有提供文件内容", nil)
		}
		doc, err := a.saveConfigChecked(c, q, roots)
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		return a.result(proto.CodeOK, "配置已保存；需要生效时请执行相应操作", doc)
	case "apply":
		doc, _, _, err := a.readConfigChecked(c, roots)
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		if q.Revision == "" || doc.Revision != q.Revision {
			return a.result(proto.CodeFailed, "配置版本已变化或未经审阅，请重新查看差异后操作", nil)
		}
		if err := a.applySoftwareConfig(it, in, c); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		pending, err := a.checkAppliedService(it)
		if err != nil {
			return a.result(proto.CodeFailed, "命令已接受，但"+err.Error(), nil)
		}
		after, _, _, err := a.readConfigChecked(c, roots)
		if err != nil || after.Revision != q.Revision {
			return a.result(proto.CodeFailed, "命令已接受，但配置在执行期间发生变化或无法读取，请重新核对", nil)
		}
		msg := "命令已接受，服务正在运行，尚未核实进程使用的具体配置值"
		if pending != "" {
			msg = "命令已接受，" + pending
		}
		if it.Kind == "nginx" || it.Kind == "openresty" {
			msg = "配置语法通过校验，" + msg
		}
		return a.result(proto.CodeOK, msg, map[string]any{"message": msg, "running": pending == "", "pending": pending != "", "revision": after.Revision})
	default:
		return a.result(proto.CodeBadInput, "未知配置操作", nil)
	}
}

func (a *Agent) configSoftware(q *proto.SoftwareConfigRequest) (proto.Software, *proto.SoftwareInstance, error) {
	if q.Instance != "" {
		in, err := a.loadInstance(q.Instance)
		if err != nil {
			return proto.Software{}, nil, err
		}
		return proto.Software{Kind: in.Kind, Name: in.Title, Instance: in.Name, Dir: in.Dir, Unit: in.Unit, Via: "systemd", Manager: "Ferry", PID: a.Sys.UnitProps(in.Unit).PID, Hosting: in.Hosting}, in, nil
	}
	if q.Unit == "" && q.Container == "" && q.PID <= 0 {
		return proto.Software{}, nil, errors.New("没有选择软件实例")
	}
	// 1. 优先按单位 / 容器 / 进程号定向单目标查询，避免为打开一个配置而执行全机 swScan（docker ps + 全量 /proc + list-unit-files）。
	instances := a.instances()
	if q.Unit != "" {
		for _, in := range instances {
			if in.Unit == q.Unit {
				loaded, err := a.loadInstance(in.Name)
				if err == nil {
					return proto.Software{Kind: loaded.Kind, Name: loaded.Title, Instance: loaded.Name, Dir: loaded.Dir, Unit: loaded.Unit, Via: "systemd", Manager: "Ferry", PID: a.Sys.UnitProps(loaded.Unit).PID, Hosting: loaded.Hosting}, loaded, nil
				}
			}
		}
		if it, ok := a.configSoftwareByUnit(q.Unit); ok {
			return it, nil, nil
		}
	}
	if q.Container != "" {
		if it, ok := a.configSoftwareByContainer(q.Container); ok {
			return it, nil, nil
		}
	}
	if q.PID > 0 {
		if it, ok := a.configSoftwareByPID(q.PID); ok {
			return it, nil, nil
		}
	}

	// 2. 极少数定向无法识别的场景再回退全机扫描，同时挂接 verCache 与批量 UnitPropsMany 降低开销。
	cache := loadVerCache(filepath.Join(a.ferryDir(), "cache", "versions.json"))
	sc := &swScan{
		proc: "/proc", unitDir: a.Sys.UnitDir(), run: a.Sys.Shell,
		unitProps: a.Sys.UnitProps, unitPropsMany: a.Sys.UnitPropsMany,
		readlink: os.Readlink, listening: func(int) []string { return nil },
		instances: instances, cache: cache,
	}
	for _, it := range sc.scan().Items {
		if q.Unit != "" && it.Unit == q.Unit || q.Container != "" && it.Container == q.Container || q.PID > 0 && it.PID == q.PID {
			if it.Instance != "" {
				in, err := a.loadInstance(it.Instance)
				return it, in, err
			}
			return it, nil, nil
		}
	}
	return proto.Software{}, nil, errors.New("没有找到此软件，可能已卸载或进程已退出，请刷新软件列表")
}

func (a *Agent) configSoftwareByUnit(unit string) (proto.Software, bool) {
	p := a.Sys.UnitProps(unit)
	if p.Load == "" || p.Load == "not-found" {
		return proto.Software{}, false
	}
	exe := execStartBin(p.ExecStart)
	var args []string
	if p.PID > 0 {
		if procArgs := a.Sys.ProcArgs(p.PID); len(procArgs) > 0 {
			args = procArgs[0]
			if exe == "" && len(args) > 0 {
				exe = args[0]
			}
		}
	}
	ri := matchRule(exe, args)
	if ri < 0 {
		ri = unitRule(strings.TrimSuffix(unit, ".service"))
	}
	if ri < 0 {
		return proto.Software{}, false
	}
	r := swRules[ri]
	state := "stopped"
	if p.Active == "active" || p.Active == "activating" || p.Active == "reloading" {
		state = "running"
	}
	return proto.Software{Kind: r.kind, Name: r.name, State: state, Via: "systemd", Unit: unit, PID: p.PID, Path: exe}, true
}

func (a *Agent) configSoftwareByContainer(ctr string) (proto.Software, bool) {
	if !reContainerNm.MatchString(ctr) {
		return proto.Software{}, false
	}
	out, err := a.Sys.Shell("docker inspect --format '{{.Config.Image}}\t{{.State.Running}}\t{{.State.Pid}}' "+shellQuote(ctr)+" 2>/dev/null", 10*time.Second)
	if err != nil {
		return proto.Software{}, false
	}
	f := strings.Split(strings.TrimSpace(out), "\t")
	if len(f) < 3 {
		return proto.Software{}, false
	}
	img := strings.TrimSpace(f[0])
	running := strings.TrimSpace(f[1]) == "true"
	pid, _ := strconv.Atoi(strings.TrimSpace(f[2]))
	repo, _, _ := strings.Cut(img, ":")
	ri := imageRule(repo)
	kind, name := "", img
	if ri >= 0 {
		kind, name = swRules[ri].kind, swRules[ri].name
	}
	state := "stopped"
	if running {
		state = "running"
	}
	return proto.Software{Kind: kind, Name: name, State: state, Via: "docker", Container: ctr, Image: img, PID: pid}, true
}

func (a *Agent) configSoftwareByPID(pid int) (proto.Software, bool) {
	argsList := a.Sys.ProcArgs(pid)
	var args []string
	var exe string
	if len(argsList) > 0 && len(argsList[0]) > 0 {
		args = argsList[0]
		exe = args[0]
	}
	if realExe, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe")); err == nil && realExe != "" {
		exe = strings.TrimSuffix(realExe, " (deleted)")
	}
	if exe == "" && len(args) == 0 {
		return proto.Software{}, false
	}
	ri := matchRule(exe, args)
	if ri < 0 {
		return proto.Software{}, false
	}
	r := swRules[ri]
	return proto.Software{Kind: r.kind, Name: r.name, State: "running", Via: "process", PID: pid, Path: exe}, true
}

// execStartBin 从 systemd ExecStart={ path=/usr/sbin/nginx ; argv[]=... } 中提取可执行文件路径。
func execStartBin(execStart string) string {
	if i := strings.Index(execStart, "path="); i >= 0 {
		rest := execStart[i+len("path="):]
		if j := strings.IndexAny(rest, " ;}"); j >= 0 {
			return strings.TrimSpace(rest[:j])
		}
		return strings.TrimSpace(rest)
	}
	return ""
}

var configCandidates = map[string][]string{
	"redis":      {"redis.conf", "/etc/redis.conf", "/etc/redis/redis.conf", "/etc/redis/*.conf"},
	"valkey":     {"valkey.conf", "/etc/valkey/valkey.conf"},
	"nacos":      {"nacos/conf/application.properties", "nacos/conf/nacos-logback.xml", "conf/application.properties", "conf/cluster.conf"},
	"mysql":      {"my.cnf", "/etc/my.cnf", "/etc/my.cnf.d/*.cnf", "/etc/mysql/my.cnf", "/etc/mysql/conf.d/*.cnf", "/etc/mysql/mysql.conf.d/*.cnf"},
	"mariadb":    {"my.cnf", "/etc/my.cnf", "/etc/my.cnf.d/*.cnf", "/etc/mysql/mariadb.conf.d/*.cnf"},
	"postgresql": {"data/postgresql.conf", "data/pg_hba.conf", "/etc/postgresql/*/*/postgresql.conf", "/etc/postgresql/*/*/pg_hba.conf"},
	"nginx":      {"nginx.conf", "/etc/nginx/nginx.conf", "/etc/nginx/conf.d/*.conf", "/etc/nginx/sites-enabled/*"},
	"openresty":  {"conf/nginx.conf", "/usr/local/openresty/nginx/conf/nginx.conf"},
	"mongodb":    {"/etc/mongod.conf"}, "docker": {"/etc/docker/daemon.json"},
	"httpd":   {"/etc/httpd/conf/httpd.conf", "/etc/httpd/conf.d/*.conf", "/etc/apache2/apache2.conf", "/etc/apache2/sites-enabled/*.conf"},
	"haproxy": {"/etc/haproxy/haproxy.cfg"}, "prometheus": {"/etc/prometheus/prometheus.yml"},
	"grafana": {"/etc/grafana/grafana.ini"}, "rabbitmq": {"/etc/rabbitmq/rabbitmq.conf"},
	"elasticsearch": {"config/elasticsearch.yml", "/etc/elasticsearch/elasticsearch.yml"},
	"kafka":         {"config/server.properties"}, "zookeeper": {"conf/zoo.cfg"},
	"frps": {"frps.toml", "/etc/frp/frps.toml"}, "frpc": {"frpc.toml", "/etc/frp/frpc.toml"},
	"tomcat": {"conf/server.xml", "conf/context.xml"}, "1panel": {"/opt/1panel/conf/app.yaml"},
}

var configArgPath = regexp.MustCompile(`(?:^|[\s=])(/[A-Za-z0-9_./@+:-]+\.(?:conf|cnf|properties|ya?ml|json|toml|ini|cfg|xml|env))\b`)

func configID(it proto.Software, p string) string {
	identity := it.Instance + "\x00" + it.Unit + "\x00" + it.Container
	if it.Instance == "" && it.Unit == "" && it.Container == "" {
		identity += "\x00" + it.Kind + "\x00" + it.Path + "\x00" + it.Dir
	}
	sum := sha256.Sum256([]byte(identity + "\x00" + p))
	return hex.EncodeToString(sum[:12])
}

func (a *Agent) discoverConfigs(it proto.Software, in *proto.SoftwareInstance) *proto.SoftwareConfigs {
	r := &proto.SoftwareConfigs{Software: it, Files: []proto.SoftwareConfigFile{}}
	isNginx := it.Kind == "nginx" || it.Kind == "openresty"
	seen := map[string]bool{}
	var cachedContainerRoots []string
	var containerRootsLoaded bool
	allowedRootsFor := func(p, source string) []string {
		if it.Container != "" {
			if !containerRootsLoaded {
				cachedContainerRoots = a.configAllowedRoots(it, in, proto.SoftwareConfigFile{Path: p, Source: source})
				containerRootsLoaded = true
			}
			return cachedContainerRoots
		}
		return a.configAllowedRoots(it, in, proto.SoftwareConfigFile{Path: p, Source: source})
	}
	add := func(p, label, source string, inplace bool) {
		if len(r.Files) >= 200 || !filepath.IsAbs(p) || seen[p] {
			return
		}
		if roots := allowedRootsFor(p, source); len(roots) > 0 {
			if _, _, _, err := resolveConfigWithinRoots(p, roots); err != nil {
				return
			}
		}
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			return
		}
		seen[p] = true
		c := proto.SoftwareConfigFile{ID: configID(it, p), Path: p, Label: label, Source: source, Apply: "restart", InPlace: inplace}
		if c.Label == "" {
			c.Label = filepath.Base(p)
		}
		switch strings.ToLower(filepath.Ext(p)) {
		case ".json":
			c.Format = "json"
		case ".yaml", ".yml":
			c.Format = "yaml"
		case ".properties":
			c.Format = "properties"
		}
		if isNginx {
			c.Format = "nginx"
			c.Apply = "reload"
		}
		if it.Via == "process" {
			c.Apply = ""
		}
		if !isNginx && it.Manager == "Ferry" && it.Instance == "" {
			c.ReadOnly = "此配置由 Ferry 部署生成，请在应用的 ferry.yaml 中修改；下次部署会覆盖手工改动"
		}
		if file, err := os.Open(p); err == nil {
			prefix := make([]byte, 256)
			n, _ := file.Read(prefix)
			file.Close()
			if isNginx && source != "service" && (strings.HasPrefix(string(prefix[:n]), ManagedMarker) || strings.HasPrefix(string(prefix[:n]), "# 由 ferry 生成")) {
				c.ReadOnly = "此配置由 Ferry 项目管理，请在对应项目的 ferry.yaml 中修改"
			}
		}
		c.Backup = a.hasConfigBackup(c.ID)
		r.Files = append(r.Files, c)
	}
	addGlob := func(pattern, label, source string) {
		matches, _ := filepath.Glob(pattern)
		sort.Strings(matches)
		for _, p := range matches {
			add(p, label, source, false)
		}
	}
	if it.Container != "" {
		a.containerConfigs(it, r, add)
		a.linkedConfigs(it, add)
		return r
	}
	if in != nil {
		for _, c := range in.Configs {
			if isNginx {
				continue // nginx 按实际启动配置和 -T 的 include 结果发现。
			}
			addGlob(c.Path, c.Label, "template")
			for i := range r.Files {
				if r.Files[i].Path == c.Path {
					if c.Format != "" {
						r.Files[i].Format = c.Format
					}
					if c.Apply != "" {
						r.Files[i].Apply = c.Apply
					}
				}
			}
		}
		add(filepath.Join(a.Sys.UnitDir(), in.Unit), "启动参数与系统服务", "service", false)
		if in.Hosting != nil && !isNginx {
			addGlob(filepath.Join(in.Hosting.Sites, "*.conf"), "", "site")
		}
	}
	if isNginx {
		a.discoverNginxConfigs(it, in, r, add)
	} else {
		for _, pattern := range configCandidates[it.Kind] {
			if !filepath.IsAbs(pattern) {
				if it.Dir == "" {
					continue
				}
				pattern = filepath.Join(it.Dir, pattern)
			}
			// Ferry 实例优先自己的目录，避免误列另一套系统实例的配置。
			if in != nil && !inDir(in.Dir, pattern) {
				continue
			}
			addGlob(pattern, "", "known-location")
		}
		var args []string
		if it.Unit != "" {
			// 存在 systemd 单元时仅信任 root 所有的 unit 配置，绝不合并不可信的 /proc/<pid>/cmdline 或子进程树。
			out, _ := a.Sys.Shell("systemctl show -p ExecStart -p EnvironmentFiles --no-pager "+shellQuote(it.Unit), 5*time.Second)
			for _, line := range strings.Split(out, "\n") {
				if env, ok := strings.CutPrefix(line, "EnvironmentFiles="); ok {
					for _, p := range strings.Fields(env) {
						p = strings.TrimPrefix(p, "-")
						if filepath.IsAbs(p) {
							add(p, "环境变量", "environment", false)
						}
					}
					continue
				}
				if strings.HasPrefix(line, "ExecStart=") {
					if _, tail, ok := strings.Cut(line, "argv[]="); ok {
						command, _, _ := strings.Cut(tail, " ; ")
						args = append(args, command)
					} else {
						args = append(args, line)
					}
				}
			}
		} else if it.PID > 0 {
			// 无 systemd 单元的独立进程：只读主进程自身 cmdline，绝不遍历子进程树。
			if isRealSystem(a.Sys) {
				args = readSingleProcCmdline(it.PID)
			} else if procArgs := a.Sys.ProcArgs(it.PID); len(procArgs) > 0 {
				args = procArgs[0]
			}
		}
		for _, m := range configArgPath.FindAllStringSubmatch(strings.Join(args, " "), -1) {
			add(m[1], "", "startup", false)
		}
	}
	for i := range r.Files {
		c := &r.Files[i]
		if c.Source == "site" {
			c.ReadOnly = "项目站点配置由对应项目的 ferry.yaml 管理，请在应用中修改"
		}
		if c.Source == "service" {
			c.Format = "systemd"
			c.Apply = "restart"
		}
	}
	a.linkedConfigs(it, add)
	if len(r.Files) == 0 {
		r.Notes = append(r.Notes, "未找到可确认的文本配置文件；软件可能使用启动参数、数据库或管理面板保存设置")
	}
	if in != nil {
		r.Notes = append(r.Notes, "修改端口或密码后，请核对健康检查及本机保存的凭据；原始文本修改不会自动改写它们")
		if in.Hosting != nil {
			r.Notes = append(r.Notes, "此 nginx 实例可由多个项目共用，修改主配置或重启实例会影响其全部站点")
		}
	}
	return r
}

func (a *Agent) containerConfigs(it proto.Software, r *proto.SoftwareConfigs, add func(string, string, string, bool)) {
	out, err := a.Sys.Shell("docker inspect "+shellQuote(it.Container), 10*time.Second)
	if err != nil {
		r.Notes = append(r.Notes, "无法读取容器挂载信息："+err.Error())
		return
	}
	var containers []struct {
		Mounts []struct {
			Type, Source, Destination string
			RW                        bool
		}
	}
	if json.Unmarshal([]byte(out), &containers) != nil || len(containers) != 1 {
		return
	}
	for _, m := range containers[0].Mounts {
		if m.Type != "bind" && m.Type != "volume" {
			continue
		}
		st, err := os.Lstat(m.Source)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if st.Mode().IsRegular() {
			if configArgPath.MatchString(" "+m.Destination) || strings.Contains(strings.ToLower(m.Destination), "conf") {
				add(m.Source, m.Destination, "container-file", true)
			}
			continue
		}
		if !st.IsDir() {
			continue
		}
		for _, candidate := range configCandidates[it.Kind] {
			if !strings.HasPrefix(candidate, m.Destination+"/") {
				continue
			}
			pattern := filepath.Join(m.Source, strings.TrimPrefix(candidate, m.Destination+"/"))
			matches, _ := filepath.Glob(pattern)
			for _, p := range matches {
				if mst, merr := os.Lstat(p); merr != nil || mst.Mode()&os.ModeSymlink != 0 {
					continue
				}
				add(p, m.Destination+"/"+strings.TrimPrefix(p, m.Source+string(filepath.Separator)), "container-volume", false)
			}
		}
	}
	if len(r.Files) == 0 {
		r.Notes = append(r.Notes, "未发现持久化挂载的配置文件；容器内部临时文件暂不提供写入，请先将配置挂载到宿主机")
	}
}

func (a *Agent) backupConfigPath(id string) string {
	return filepath.Join(a.swDir(), "config-backups", id+".json")
}
func (a *Agent) hasConfigBackup(id string) bool {
	_, err := os.Stat(a.backupConfigPath(id))
	return err == nil
}

type configBackup struct {
	Path     string
	Content  []byte
	Mode     os.FileMode
	UID, GID int
	At       time.Time
}

func localConfigRevision(target string, raw []byte, st os.FileInfo) string {
	meta, _ := configMetadata(st)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%x\x00%d\x00%d\x00%s", target, sha256.Sum256(raw), st.ModTime().UnixNano(), st.Mode(), meta))))
}

func (a *Agent) readConfig(c proto.SoftwareConfigFile) (*filetext.Document, []byte, string, error) {
	return a.readConfigChecked(c, nil)
}

func (a *Agent) readConfigChecked(c proto.SoftwareConfigFile, roots []string) (*filetext.Document, []byte, string, error) {
	var (
		f   *os.File
		p   string
		err error
	)
	if len(roots) > 0 {
		realRoot, rel, realP, rerr := resolveConfigWithinRoots(c.Path, roots)
		if rerr != nil {
			return nil, nil, "", rerr
		}
		p = realP
		if rel == "." {
			// 允许根本身即配置文件（如 /etc/redis.conf），打开父目录句柄校验非软链。
			realRoot = filepath.Dir(realP)
			rel = filepath.Base(realP)
		}
		rootHandle, oerr := os.OpenRoot(realRoot)
		if oerr != nil {
			return nil, nil, "", oerr
		}
		defer rootHandle.Close()
		f, err = rootHandle.Open(rel)
	} else {
		p, err = filepath.EvalSymlinks(c.Path)
		if err != nil {
			return nil, nil, "", err
		}
		if isSensitiveConfigFile(p) {
			return nil, nil, "", errors.New("敏感系统或密钥文件不能作为软件配置访问")
		}
		f, err = os.Open(p)
	}
	if err != nil {
		return nil, nil, "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, nil, "", err
	}
	if !st.Mode().IsRegular() {
		return nil, nil, "", errors.New("只能编辑普通文本文件")
	}
	b, err := io.ReadAll(io.LimitReader(f, filetext.Limit+1))
	if err != nil {
		return nil, nil, "", err
	}
	doc, err := filetext.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, nil, "", err
	}
	doc.Path, doc.Size, doc.Backup = c.Path, st.Size(), a.hasConfigBackup(c.ID)
	if c.ReadOnly != "" {
		doc.ReadOnly = c.ReadOnly
	}
	if _, linked := configMetadata(st); linked && !c.InPlace && doc.ReadOnly == "" {
		doc.ReadOnly = "此配置有多个硬链接，无法安全替换"
	}
	if doc.Revision != "" {
		doc.Revision = localConfigRevision(p, b, st)
	}
	return doc, b, p, nil
}

func (a *Agent) saveConfig(c proto.SoftwareConfigFile, q *proto.SoftwareConfigRequest) (*filetext.Document, error) {
	return a.saveConfigChecked(c, q, nil)
}

func (a *Agent) saveConfigChecked(c proto.SoftwareConfigFile, q *proto.SoftwareConfigRequest, roots []string) (*filetext.Document, error) {
	doc, raw, target, err := a.readConfigChecked(c, roots)
	if err != nil {
		return nil, err
	}
	if q.Revision == "" || doc.Revision != q.Revision {
		return nil, errors.New("配置已被其他操作修改，请复制草稿后重新读取")
	}
	if doc.ReadOnly != "" {
		return nil, errors.New(doc.ReadOnly)
	}
	if doc.Truncated || doc.Unsupported != "" {
		return nil, errors.New("只能保存完整加载的文本文件，最大 1 MiB")
	}
	var content []byte
	if q.Operation == "restore" {
		b, err := os.ReadFile(a.backupConfigPath(c.ID))
		if err != nil {
			return nil, err
		}
		var backup configBackup
		if json.Unmarshal(b, &backup) != nil || backup.Path != target {
			return nil, errors.New("备份目标与当前文件不一致")
		}
		content = backup.Content
	} else {
		content, err = filetext.Encode(*q.Content, doc)
		if err != nil {
			return nil, err
		}
	}
	decoded, err := filetext.Decode(bytes.NewReader(content))
	if err != nil {
		return nil, err
	}
	if c.Format == "json" && !json.Valid([]byte(decoded.Content)) {
		return nil, errors.New("JSON 语法错误，未保存")
	}
	if c.Format == "yaml" {
		var v any
		if err := yaml.Unmarshal([]byte(decoded.Content), &v); err != nil {
			return nil, fmt.Errorf("YAML 语法错误，未保存：%v", err)
		}
	}
	owner, err := a.Sys.Ownership(target)
	if err != nil {
		return nil, fmt.Errorf("无法读取原文件权限：%v", err)
	}
	backup := configBackup{Path: target, Content: raw, Mode: owner.Perm, UID: owner.UID, GID: owner.GID, At: a.Sys.Now()}
	var token [10]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	// 通过 os.OpenRoot 限制临时文件创建、重命名与原地写入严格在目标所在已校验目录内，消除 TOCTOU 软链逃逸。
	var dirRoot *os.Root
	var targetRel, tmpRel, tmp string
	if len(roots) > 0 {
		realRoot, rel, realP, rerr := resolveConfigWithinRoots(c.Path, roots)
		if rerr != nil {
			return nil, rerr
		}
		if realP != target {
			return nil, errors.New("保存期间配置目标发生变化，原文件未覆盖")
		}
		if rel == "." {
			realRoot = filepath.Dir(realP)
			rel = filepath.Base(realP)
		}
		dirRoot, err = os.OpenRoot(realRoot)
		if err != nil {
			return nil, err
		}
		defer dirRoot.Close()
		targetRel = rel
		tmpRel = filepath.Join(filepath.Dir(rel), ".ferry-config-"+hex.EncodeToString(token[:]))
		tmp = filepath.Join(realRoot, tmpRel)
	} else {
		dirRoot, err = os.OpenRoot(filepath.Dir(target))
		if err != nil {
			return nil, err
		}
		defer dirRoot.Close()
		targetRel = filepath.Base(target)
		tmpRel = ".ferry-config-" + hex.EncodeToString(token[:])
		tmp = filepath.Join(filepath.Dir(target), tmpRel)
	}
	staged, err := dirRoot.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	defer dirRoot.Remove(tmpRel)
	defer staged.Close()
	if _, err := staged.Write(content); err != nil {
		return nil, err
	}
	if isRealSystem(a.Sys) {
		if err := staged.Chown(owner.UID, owner.GID); err != nil {
			return nil, err
		}
	} else if err := a.Sys.Lchown(tmp, owner.UID, owner.GID); err != nil {
		return nil, err
	}
	if err := staged.Chmod(owner.Perm); err != nil {
		return nil, err
	}
	original, err := dirRoot.Open(targetRel)
	if err != nil {
		return nil, err
	}
	err = preserveConfigMetadata(original, staged, c.InPlace)
	original.Close()
	if err != nil {
		return nil, fmt.Errorf("无法保留文件权限元数据：%w", err)
	}
	if err := staged.Sync(); err != nil {
		return nil, err
	}
	if err := staged.Close(); err != nil {
		return nil, err
	}
	latest, _, resolved, err := a.readConfigChecked(c, roots)
	if err != nil {
		return nil, err
	}
	if latest.Revision != q.Revision || resolved != target {
		return nil, errors.New("保存期间配置发生变化，原文件未覆盖")
	}
	if err := os.MkdirAll(filepath.Dir(a.backupConfigPath(c.ID)), 0o700); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(backup)
	if err := writeFileAtomic(a.backupConfigPath(c.ID), b, 0o600); err != nil {
		return nil, err
	}
	if c.InPlace {
		// 单文件 bind mount 保留 inode，通过 os.Root 句柄防软链替换，失败时恢复完整备份。
		err = writeConfigInPlaceRoot(dirRoot, targetRel, content)
		if err != nil {
			if restore := writeConfigInPlaceRoot(dirRoot, targetRel, raw); restore != nil {
				return nil, fmt.Errorf("保存失败：%v；恢复备份失败：%v", err, restore)
			}
			return nil, err
		}
	} else if err := dirRoot.Rename(tmpRel, targetRel); err != nil {
		return nil, err
	}
	result, written, actual, err := a.readConfigChecked(c, roots)
	if err != nil {
		return nil, fmt.Errorf("文件已写入，但重新读取失败，请刷新确认：%v", err)
	}
	if actual != target || !bytes.Equal(written, content) {
		return nil, errors.New("文件已写入，但目标或内容在写入后发生变化，请重新核对")
	}
	return result, nil
}

func writeConfigInPlaceRoot(root *os.Root, rel string, b []byte) error {
	st, err := root.Lstat(rel)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("只能原位写入普通配置文件")
	}
	f, err := root.OpenFile(rel, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.WriteAt(b, 0); err != nil {
		return err
	}
	if err = f.Truncate(int64(len(b))); err != nil {
		return err
	}
	return f.Sync()
}

func (a *Agent) applySoftwareConfig(it proto.Software, in *proto.SoftwareInstance, c proto.SoftwareConfigFile) error {
	if c.Apply == "" {
		return errors.New("此进程没有可用的服务管理方式，请按原启动方式重新加载")
	}
	if it.Kind == "nginx" || it.Kind == "openresty" {
		cmd := ""
		var checkUser, checkBin string
		if it.Container != "" {
			cmd = "docker exec " + shellQuote(it.Container) + " nginx -t"
		} else {
			inv, err := a.nginxConfigInvocation(it, in)
			if err != nil {
				return err
			}
			cmd, err = a.prepareNginxCommand(it, in, &inv, "-t")
			if err != nil {
				return err
			}
			checkUser, checkBin = inv.user, inv.binary
		}
		out, err := a.Sys.Shell(cmd+" 2>&1", 15*time.Second)
		if err != nil {
			msg := strings.TrimSpace(out)
			if hint := nginxBindPermissionHint(checkUser, checkBin, out); hint != "" {
				msg += " " + hint
			}
			return fmt.Errorf("配置校验失败，尚未生效：%s %v", msg, err)
		}
	}
	if it.Container != "" {
		cmd := "docker restart " + shellQuote(it.Container)
		if c.Apply == "reload" {
			cmd = "docker kill --signal=HUP " + shellQuote(it.Container)
		}
		out, err := a.Sys.Shell(cmd, 60*time.Second)
		if err != nil {
			return fmt.Errorf("%v：%s", err, strings.TrimSpace(out))
		}
		return nil
	}
	if !reUnitName.MatchString(it.Unit) {
		return errors.New("无法确认要操作的系统服务")
	}
	if c.Source == "service" {
		if err := a.Sys.Systemctl("daemon-reload"); err != nil {
			return err
		}
	}
	return a.Sys.Systemctl(c.Apply, it.Unit)
}

func nginxCheckCommand(h *proto.NginxHosting) string {
	return shellQuote(h.Binary) + " -t -p " + shellQuote(strings.TrimSuffix(h.Prefix, "/")+"/") + " -c " + shellQuote(h.Config)
}

func (a *Agent) configLinksFile(it proto.Software) string {
	return filepath.Join(a.swDir(), "config-links", configID(it, "links")+".json")
}
func (a *Agent) linkedConfigs(it proto.Software, add func(string, string, string, bool)) {
	b, _ := os.ReadFile(a.configLinksFile(it))
	var paths []string
	json.Unmarshal(b, &paths)
	for _, p := range paths {
		add(p, "", "manual", it.Container != "")
	}
}
func (a *Agent) configAllowedRoots(it proto.Software, in *proto.SoftwareInstance, c proto.SoftwareConfigFile) []string {
	var roots []string
	if it.Container != "" {
		out, err := a.Sys.Shell("docker inspect "+shellQuote(it.Container), 10*time.Second)
		if err == nil {
			var rows []struct {
				Mounts []struct{ Source, Type string }
			}
			if json.Unmarshal([]byte(out), &rows) == nil {
				for _, row := range rows {
					for _, m := range row.Mounts {
						if (m.Type == "bind" || m.Type == "volume") && m.Source != "" {
							roots = append(roots, m.Source)
						}
					}
				}
			}
		}
		if len(roots) == 0 {
			return []string{"\x00invalid"}
		}
		return roots
	}
	if in != nil {
		if c.Source == "service" {
			return []string{filepath.Join(a.Sys.UnitDir(), in.Unit)}
		}
		if in.Dir != "" {
			roots = append(roots, in.Dir)
		}
		if in.Hosting != nil && in.Hosting.System {
			roots = append(roots, "/etc/nginx", "/usr/local/openresty")
		}
		if len(roots) == 0 {
			return []string{"\x00invalid"}
		}
		return roots
	}
	if it.Dir != "" {
		roots = append(roots, it.Dir)
	}
	if it.Kind != "" {
		roots = append(roots, "/etc/"+it.Kind, "/etc/"+it.Kind+".conf")
		if c.Source != "manual" {
			for _, pat := range configCandidates[it.Kind] {
				if filepath.IsAbs(pat) {
					base := pat
					if i := strings.IndexAny(base, "*?["); i >= 0 {
						base = filepath.Dir(base[:i])
					}
					roots = append(roots, base)
				}
			}
		}
	}
	if c.Source == "service" || c.Source == "environment" || c.Source == "startup" || c.Source == "main" || c.Source == "include" {
		if u := a.Sys.UnitDir(); u != "" {
			roots = append(roots, u)
		}
		// 对非受管系统进程的启动/环境/nginx -T 配置文件：
		// 1. 严禁放行敏感系统目录（/、/etc、/root、/etc/ssh、/etc/sudoers.d、/etc/pam.d 等）及敏感文件；
		// 2. 对无 systemd 的独立非 nginx 进程（c.Source == "startup" 且 it.Unit == ""），
		//    绝不因 /proc/<pid>/cmdline 盲目将任意 root 目录加入允许根；非 root 进程只允许属主匹配的自身非敏感目录。
		if c.Source != "service" && c.Path != "" && !isSensitiveConfigFile(c.Path) {
			dir := filepath.Clean(filepath.Dir(c.Path))
			allowDir := func(d string) bool {
				d = filepath.Clean(d)
				if d == "" || d == filepath.Dir(d) || isSensitiveConfigDir(d, it.Kind) {
					return false
				}
				if isRealSystem(a.Sys) {
					if checkRootOwnedChain(d) != nil {
						return false
					}
					realDir, derr := filepath.EvalSymlinks(d)
					if derr != nil {
						return false
					}
					realDir = filepath.Clean(realDir)
					return realDir != filepath.Dir(realDir) && !isSensitiveConfigDir(realDir, it.Kind) && checkJDKParents(realDir) == nil
				}
				// 非真实系统（单元测试使用 fakeSys）：兼容 macOS /var -> /private/var 与 Windows 8.3 短路径祖先，
				// 同时拒绝把符号链接目录本身加入允许根（resolveConfigWithinRoots 仍会校验目标文件不越界）。
				st, lerr := os.Lstat(d)
				if lerr != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
					return false
				}
				if realDir, derr := filepath.EvalSymlinks(d); derr == nil && isSensitiveConfigDir(filepath.Clean(realDir), it.Kind) {
					return false
				}
				return true
			}
			isUntrustedProcStartup := it.Unit == "" && c.Source == "startup" && it.Kind != "nginx" && it.Kind != "openresty"
			if isUntrustedProcStartup {
				if a.allowStandaloneProcConfigDir(it, dir, c.Path) {
					roots = append(roots, dir)
				}
			} else if allowDir(dir) {
				roots = append(roots, dir)
				if filepath.Base(dir) == "sites-enabled" {
					parent := filepath.Dir(dir)
					if allowDir(parent) {
						roots = append(roots, parent)
					}
				}
			} else if it.Unit != "" && (c.Source == "startup" || c.Source == "environment") && isEtcRootDir(dir) {
				// 来自可信 systemd ExecStart / EnvironmentFiles、直接位于 /etc 下的非敏感自定义配置文件
				//（如 /etc/redis-6380.conf）：仿照 configCandidates 仅放行精确单文件根，绝不放行整个 /etc 目录。
				if allowTrustedEtcFile(a.Sys, c.Path) {
					roots = append(roots, filepath.Clean(c.Path))
				}
			}
		}
	}
	if len(roots) == 0 {
		return []string{"\x00invalid"}
	}
	return roots
}

func (a *Agent) procOwnerUID(pid int) (int, bool) {
	if pid <= 0 {
		return 0, false
	}
	if a != nil && a.procUIDLookup != nil {
		return a.procUIDLookup(pid)
	}
	if isRealSystem(a.Sys) {
		st, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
		if err != nil {
			return 0, false
		}
		return procStatusUID(string(st))
	}
	return 0, false
}

// allowStandaloneProcConfigDir 校验无 systemd 独立进程从 /proc/<pid>/cmdline 声明的配置目录：
// 绝不放行敏感系统目录；非 root 进程严禁动态加入 root 或他人的目录，只允许进程自身 UID 拥有且不可他人写的非软链目录与文件。
func (a *Agent) allowStandaloneProcConfigDir(it proto.Software, dir, file string) bool {
	dir = filepath.Clean(dir)
	if dir == "" || dir == filepath.Dir(dir) || isSensitiveConfigDir(dir, it.Kind) || isSensitiveConfigFile(file) {
		return false
	}
	procUID, ok := a.procOwnerUID(it.PID)
	if !ok {
		return false
	}
	st, err := os.Lstat(dir)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return false
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	realDir = filepath.Clean(realDir)
	if realDir == filepath.Dir(realDir) || isSensitiveConfigDir(realDir, it.Kind) {
		return false
	}
	if procUID != 0 {
		// 非 root 进程：禁止访问 root 私有/系统目录，目录与目标文件均须归该进程 UID 所有且非符号链接。
		// 始终拒绝其他用户可写（0o002）；若设置了组写位（0o020），仅当目录 GID 为该进程用户的独占私有组（UPG，兼容 umask 0002 的 0775）时放行。
		dirUID, dirGID, dirPerm, okDir := a.pathOwnerInfo(dir)
		fileUID, _, filePerm, okFile := a.pathOwnerInfo(file)
		if !okDir || !okFile {
			return false
		}
		if dirUID != procUID || fileUID != procUID {
			return false
		}
		if dirPerm&0o002 != 0 || filePerm&os.ModeSymlink != 0 {
			return false
		}
		if dirPerm&0o020 != 0 && !a.isPrivateUserGroup(procUID, dirGID) {
			return false
		}
		return true
	}
	// root 进程：仍拒绝无关 /etc/<other> 目录，只允许 root 独占控制的非敏感目录
	slashReal := filepath.ToSlash(realDir)
	if strings.HasPrefix(slashReal, "/etc/") {
		if it.Kind == "" || (slashReal != "/etc/"+it.Kind && !strings.HasPrefix(slashReal, "/etc/"+it.Kind+"/")) {
			return false
		}
	}
	if isRealSystem(a.Sys) {
		return checkRootOwnedChain(dir) == nil && checkJDKParents(realDir) == nil
	}
	return true
}

func (a *Agent) pathOwnerInfo(p string) (uid, gid int, mode os.FileMode, ok bool) {
	if isRealSystem(a.Sys) {
		fi, err := os.Lstat(p)
		if err != nil {
			return 0, 0, 0, false
		}
		u, g, hasOwner := fileOwner(fi)
		if !hasOwner {
			u2, m2, err2 := ownerOf(p)
			if err2 != nil {
				return 0, 0, 0, false
			}
			return u2, -1, m2, true
		}
		return u, g, fi.Mode(), true
	}
	if o, err := a.Sys.Ownership(p); err == nil {
		return o.UID, o.GID, o.Perm, true
	}
	if realP, err := filepath.EvalSymlinks(p); err == nil {
		if o, oerr := a.Sys.Ownership(realP); oerr == nil {
			return o.UID, o.GID, o.Perm, true
		}
	}
	return 0, 0, 0, false
}

// isPrivateUserGroup 校验 gid 是否为 uid 的独占用户私有组（UPG），用于安全放行默认 umask 0002 的 0775 目录。
func (a *Agent) isPrivateUserGroup(uid, gid int) bool {
	if uid <= 0 || gid <= 0 {
		return false
	}
	if a != nil && a.privateGroupCheck != nil {
		return a.privateGroupCheck(uid, gid)
	}
	passwdBytes, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return false
	}
	groupBytes, err := os.ReadFile("/etc/group")
	if err != nil {
		return false
	}
	return isPrivateUserGroupFromFiles(uid, gid, string(passwdBytes), string(groupBytes))
}

// isPrivateUserGroupFromFiles 根据 /etc/passwd 与 /etc/group 判断 gid 是否严格仅属于 uid（主组匹配、无其他用户同主组、/etc/group 无其他成员）。
func isPrivateUserGroupFromFiles(uid, gid int, passwdText, groupText string) bool {
	if uid <= 0 || gid <= 0 {
		return false
	}
	var userName string
	foundUser := false
	for _, line := range strings.Split(passwdText, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 4 {
			continue
		}
		pUID, err1 := strconv.Atoi(strings.TrimSpace(parts[2]))
		pGID, err2 := strconv.Atoi(strings.TrimSpace(parts[3]))
		if err1 != nil || err2 != nil {
			continue
		}
		if pUID == uid {
			if pGID != gid {
				return false
			}
			if foundUser && parts[0] != userName {
				return false
			}
			userName = parts[0]
			foundUser = true
		} else if pGID == gid {
			return false
		}
	}
	if !foundUser || userName == "" {
		return false
	}
	foundGroup := false
	for _, line := range strings.Split(groupText, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 4 {
			continue
		}
		gGID, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err != nil || gGID != gid {
			continue
		}
		foundGroup = true
		members := strings.TrimSpace(parts[3])
		if members == "" {
			continue
		}
		for _, m := range strings.Split(members, ",") {
			m = strings.TrimSpace(m)
			if m != "" && m != userName {
				return false
			}
		}
	}
	return foundGroup
}

// etcConfigDir /etc 目录路径（默认 /etc，测试时可覆盖以做端到端文件校验）。
var etcConfigDir = "/etc"

func isEtcRootDir(dir string) bool {
	s := filepath.ToSlash(filepath.Clean(dir))
	etc := filepath.ToSlash(filepath.Clean(etcConfigDir))
	return s == "/etc" || s == etc
}

func allowTrustedEtcFile(sys System, p string) bool {
	clean := filepath.Clean(p)
	if isSensitiveConfigFile(clean) || !isEtcRootDir(filepath.Dir(clean)) {
		return false
	}
	if isRealSystem(sys) {
		if checkRootOwnedChain(filepath.Dir(clean)) != nil {
			return false
		}
		st, err := os.Lstat(clean)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			return false
		}
		realP, err := filepath.EvalSymlinks(clean)
		if err != nil || isSensitiveConfigFile(realP) {
			return false
		}
		return true
	}
	if st, err := os.Lstat(clean); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func isFerrySecretEnvDir(s string) bool {
	return strings.HasSuffix(s, "/software/env") ||
		strings.Contains(s, "/software/env/") ||
		strings.HasSuffix(s, "/backup-env") ||
		strings.Contains(s, "/backup-env/")
}

var sensitiveConfigDirs = []string{
	"/root",
	"/etc/ssh",
	"/etc/sudoers.d",
	"/etc/pam.d",
	"/etc/security",
	"/etc/ld.so.conf.d",
	"/etc/systemd",
	"/etc/cron.d",
	"/etc/cron.daily",
	"/etc/cron.hourly",
	"/etc/cron.weekly",
	"/etc/cron.monthly",
	"/etc/ssl/private",
	"/etc/pki",
	"/etc/audit",
	"/etc/polkit-1",
	"/etc/selinux",
	"/etc/NetworkManager",
	"/proc",
	"/sys",
	"/dev",
	"/boot",
}

func isSensitiveConfigDir(dir, kind string) bool {
	s := filepath.ToSlash(filepath.Clean(dir))
	if s == "/" || isEtcRootDir(s) || isFerrySecretEnvDir(s) {
		return true
	}
	for _, blocked := range sensitiveConfigDirs {
		if s == blocked || strings.HasPrefix(s, blocked+"/") {
			return true
		}
	}
	if kind != "docker" && (s == "/etc/docker" || strings.HasPrefix(s, "/etc/docker/")) {
		return true
	}
	return false
}

func isSensitiveConfigFile(p string) bool {
	if isAppSecretsFile(p) {
		return true
	}
	s := filepath.ToSlash(filepath.Clean(p))
	base := strings.ToLower(path.Base(s))
	if base == "ferry.env" || strings.HasPrefix(base, "ferry.env.") ||
		base == "ferry-backup.env" || strings.HasPrefix(base, "ferry-backup.env.") {
		return true
	}
	if isFerrySecretEnvDir(s) || isFerrySecretEnvDir(path.Dir(s)) {
		return true
	}
	switch s {
	case "/etc/ferry-backup.env", "/etc/ld.so.conf", "/etc/passwd", "/etc/shadow", "/etc/gshadow", "/etc/sudoers", "/etc/fstab", "/etc/hosts", "/etc/resolv.conf":
		return true
	}
	if etcConfigDir != "/etc" && isEtcRootDir(filepath.Dir(s)) {
		switch base {
		case "ferry-backup.env", "ld.so.conf", "passwd", "shadow", "gshadow", "sudoers", "fstab", "hosts", "resolv.conf":
			return true
		}
	}
	if strings.HasPrefix(s, "/root/") || strings.HasPrefix(s, "/etc/ssh/") || strings.HasPrefix(s, "/etc/sudoers.d/") ||
		strings.HasPrefix(s, "/etc/pam.d/") || strings.HasPrefix(s, "/etc/ld.so.conf.d/") {
		return true
	}
	return false
}

func resolveConfigWithinRoots(p string, roots []string) (realRoot, rel, realP string, err error) {
	if isSensitiveConfigFile(p) {
		return "", "", "", errors.New("敏感系统或密钥文件不能作为软件配置访问")
	}
	realP, err = filepath.EvalSymlinks(p)
	if err != nil {
		return "", "", "", err
	}
	realP = filepath.Clean(realP)
	if isSensitiveConfigFile(realP) {
		return "", "", "", errors.New("敏感系统或密钥文件不能作为软件配置访问")
	}
	for _, root := range roots {
		if root == "" || root == "\x00invalid" {
			continue
		}
		if rst, lerr := os.Lstat(root); lerr == nil && rst.Mode()&os.ModeSymlink != 0 {
			// 严禁把已被替换为软链的宿主机路径（特别是容器单文件 bind mount）经 EvalSymlinks 解析后作为允许根。
			continue
		}
		rr, rerr := filepath.EvalSymlinks(root)
		if rerr != nil {
			continue
		}
		rr = filepath.Clean(rr)
		if realP == rr {
			return rr, ".", realP, nil
		}
		if hostingPathWithin(rr, realP) {
			r, relErr := filepath.Rel(rr, realP)
			if relErr == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
				return rr, r, realP, nil
			}
		}
	}
	return "", "", "", errors.New("配置文件符号链接解析后越界，已拒绝访问")
}

func (a *Agent) associateConfig(it proto.Software, p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return errors.New("请填写配置文件的绝对路径")
	}
	var roots []string
	if it.Dir != "" {
		roots = append(roots, it.Dir)
	}
	if it.Kind != "" {
		roots = append(roots, "/etc/"+it.Kind, "/etc/"+it.Kind+".conf")
	}
	if it.Container != "" {
		out, err := a.Sys.Shell("docker inspect "+shellQuote(it.Container), 10*time.Second)
		if err != nil {
			return err
		}
		var rows []struct {
			Mounts []struct{ Source, Type string }
		}
		json.Unmarshal([]byte(out), &rows)
		for _, row := range rows {
			for _, m := range row.Mounts {
				if (m.Type == "bind" || m.Type == "volume") && m.Source != "" {
					roots = append(roots, m.Source)
				}
			}
		}
	}
	allowed := false
	for _, r := range roots {
		if p == r || hostingPathWithin(r, p) {
			allowed = true
			break
		}
	}
	if !allowed {
		return errors.New("配置路径应位于此软件的安装目录、对应的 /etc 配置目录，或此容器的持久化挂载内")
	}
	if _, _, _, err := resolveConfigWithinRoots(p, roots); err != nil {
		return errors.New("配置文件符号链接指向允许目录之外，拒绝关联")
	}
	doc, _, _, err := a.readConfigChecked(proto.SoftwareConfigFile{ID: configID(it, p), Path: p, Source: "manual"}, roots)
	if err != nil {
		return err
	}
	if doc.Unsupported != "" {
		return errors.New(doc.Unsupported)
	}
	file := a.configLinksFile(it)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	unlock, err := a.Sys.Lock(file+".lock", 15*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	b, _ := os.ReadFile(file)
	var paths []string
	json.Unmarshal(b, &paths)
	for _, old := range paths {
		if p == old {
			return nil
		}
	}
	if len(paths) >= 100 {
		return errors.New("此软件关联的配置文件已达上限")
	}
	paths = append(paths, p)
	b, _ = json.Marshal(paths)
	return writeFileAtomic(file, b, 0o644)
}

// 返回非空提示表示命令已接受，但还不能确认进程就绪。保留两次检查，
// 避免 Docker 的长启动宽限期阻塞配置锁。
func (a *Agent) checkAppliedService(it proto.Software) (string, error) {
	var pending string
	for range 2 {
		a.Sys.Sleep(500 * time.Millisecond)
		pending = ""
		if it.Container != "" {
			out, err := a.Sys.Shell("docker inspect -f '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' "+shellQuote(it.Container), 5*time.Second)
			if err != nil {
				return "", errors.New("无法读取容器状态，请检查容器和日志")
			}
			switch strings.TrimSpace(out) {
			case "running", "running healthy", "running none":
			case "running starting":
				pending = "容器已启动，健康检查仍在进行，请稍后核对"
			case "running unhealthy":
				return "", errors.New("容器健康检查失败，请检查容器日志")
			default:
				return "", errors.New("尚未确认容器正常运行，请检查容器状态和日志")
			}
		} else if p := a.Sys.UnitProps(it.Unit); p.Active != "active" || p.Sub == "auto-restart" {
			return "", fmt.Errorf("服务未稳定运行（%s / %s），请检查日志", p.Active, p.Sub)
		} else if p.Sub == "exited" {
			pending = "服务单元为 active (exited)，尚未核实实际服务进程，请检查对应实例"
		}
	}
	return pending, nil
}
