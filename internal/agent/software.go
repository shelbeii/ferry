package agent

import (
	"archive/zip"
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// 服务器上已有的软件（software 命令，只读，不改动服务器）：
//   1. 扫描 /proc 里的进程，按程序名 / Java 命令行认出软件；同一软件的子进程（nginx worker、postgres 后端）并到父进程。
//      进程所在的 cgroup 说明它是怎么运行的：systemd 单元、Docker 容器，或直接启动的。
//   2. docker ps -a：补上停止的容器，按镜像名认出进程没认出的容器，取主机端口映射与 1Panel 等标签。
//   3. systemctl list-unit-files：补上装了但没在运行的服务。

// swRule 一种软件怎么认。
type swRule struct {
	kind, name string
	exe        []string // 程序文件名
	java       []string // Java 进程：命令行里有其中之一（主类、jar 名）
	// has 命令行（含程序路径）里还要有其中之一：nginx 是不是 OpenResty、beam.smp 跑的是哪个。
	// exe、java 都为空时只看它（宝塔面板是 python 跑的）
	has    []string
	images []string // 镜像名（去掉仓库地址与标签后的最后一段），也匹配 <名>-xxx
	units  []string // systemd 单元名（不含 .service）；末尾 * 表示前缀
	verArg string   // 取版本：运行 <程序> <verArg>；空 = 不运行程序取版本
	verRe  *regexp.Regexp
}

var (
	reVerNum   = regexp.MustCompile(`(\d+\.\d+(?:\.\d+)*)`)
	reVerMinIO = regexp.MustCompile(`RELEASE\.([0-9TZ:-]+)`)
)

// swRules 认得的软件（顺序 = 列表里的顺序：数据库在前）。
var swRules = []swRule{
	{kind: "mysql", name: "MySQL", exe: []string{"mysqld"}, images: []string{"mysql", "percona"}, units: []string{"mysqld", "mysql"}, verArg: "--version"},
	{kind: "mariadb", name: "MariaDB", exe: []string{"mariadbd"}, images: []string{"mariadb"}, units: []string{"mariadb"}, verArg: "--version"},
	{kind: "postgresql", name: "PostgreSQL", exe: []string{"postgres", "postmaster"}, images: []string{"postgres", "postgis"}, units: []string{"postgresql*"}, verArg: "--version"},
	{kind: "sqlserver", name: "SQL Server", exe: []string{"sqlservr"}, images: []string{"mssql-server"}, units: []string{"mssql-server"}},
	{kind: "mongodb", name: "MongoDB", exe: []string{"mongod"}, images: []string{"mongo"}, units: []string{"mongod"}, verArg: "--version"},
	{kind: "dm", name: "达梦数据库", exe: []string{"dmserver"}, units: []string{"DmService*"}},
	{kind: "kingbase", name: "人大金仓", exe: []string{"kingbase"}, units: []string{"kingbase*"}},
	{kind: "clickhouse", name: "ClickHouse", exe: []string{"clickhouse-server"}, images: []string{"clickhouse-server", "clickhouse"}, units: []string{"clickhouse-server"}, verArg: "--version"},
	{kind: "elasticsearch", name: "Elasticsearch", java: []string{"org.elasticsearch.bootstrap.Elasticsearch"}, images: []string{"elasticsearch"}, units: []string{"elasticsearch"}},
	{kind: "redis", name: "Redis", exe: []string{"redis-server"}, images: []string{"redis"}, units: []string{"redis", "redis-server", "redis_*"}, verArg: "--version"},
	{kind: "valkey", name: "Valkey", exe: []string{"valkey-server"}, images: []string{"valkey"}, units: []string{"valkey", "valkey-server"}, verArg: "--version"},
	{kind: "memcached", name: "Memcached", exe: []string{"memcached"}, images: []string{"memcached"}, units: []string{"memcached"}, verArg: "-V"},
	{kind: "etcd", name: "etcd", exe: []string{"etcd"}, images: []string{"etcd"}, units: []string{"etcd"}, verArg: "--version"},
	{kind: "nacos", name: "Nacos", java: []string{"nacos-server", "-Dnacos.home=", "com.alibaba.nacos.Nacos"}, images: []string{"nacos-server", "nacos"}, units: []string{"nacos"}},
	{kind: "sentinel", name: "Sentinel 控制台", java: []string{"sentinel-dashboard"}, images: []string{"sentinel-dashboard", "sentinel"}, units: []string{"sentinel*"}},
	{kind: "seata", name: "Seata", java: []string{"io.seata.server.ServerApplication", "seata-server"}, images: []string{"seata-server"}, units: []string{"seata*"}},
	{kind: "xxljob", name: "XXL-JOB 调度中心", java: []string{"xxl-job-admin"}, images: []string{"xxl-job-admin"}, units: []string{"xxl-job*"}},
	{kind: "rabbitmq", name: "RabbitMQ", exe: []string{"beam.smp"}, has: []string{"rabbit"}, images: []string{"rabbitmq"}, units: []string{"rabbitmq-server"}},
	{kind: "emqx", name: "EMQX", exe: []string{"beam.smp"}, has: []string{"emqx"}, images: []string{"emqx"}, units: []string{"emqx"}},
	{kind: "kafka", name: "Kafka", java: []string{"kafka.Kafka"}, images: []string{"kafka"}, units: []string{"kafka"}},
	{kind: "zookeeper", name: "ZooKeeper", java: []string{"org.apache.zookeeper.server.quorum.QuorumPeerMain"}, images: []string{"zookeeper"}, units: []string{"zookeeper"}},
	{kind: "rocketmq", name: "RocketMQ", java: []string{"org.apache.rocketmq.namesrv.NamesrvStartup", "org.apache.rocketmq.broker.BrokerStartup"}, images: []string{"rocketmq"}, units: []string{"rocketmq*"}},
	{kind: "minio", name: "MinIO", exe: []string{"minio"}, images: []string{"minio"}, units: []string{"minio"}, verArg: "--version", verRe: reVerMinIO},
	{kind: "zlmediakit", name: "ZLMediaKit", exe: []string{"MediaServer"}, images: []string{"zlmediakit"}},
	{kind: "openresty", name: "OpenResty", exe: []string{"nginx", "openresty"}, has: []string{"openresty"}, images: []string{"openresty"}, units: []string{"openresty"}, verArg: "-v"},
	{kind: "nginx", name: "Nginx", exe: []string{"nginx"}, images: []string{"nginx"}, units: []string{"nginx"}, verArg: "-v"},
	{kind: "httpd", name: "Apache", exe: []string{"httpd", "apache2"}, images: []string{"httpd"}, units: []string{"httpd", "apache2"}, verArg: "-v"},
	{kind: "haproxy", name: "HAProxy", exe: []string{"haproxy"}, images: []string{"haproxy"}, units: []string{"haproxy"}, verArg: "-v"},
	{kind: "tomcat", name: "Tomcat", java: []string{"org.apache.catalina.startup.Bootstrap"}, images: []string{"tomcat"}, units: []string{"tomcat*"}},
	{kind: "jenkins", name: "Jenkins", java: []string{"jenkins.war"}, images: []string{"jenkins"}, units: []string{"jenkins"}},
	{kind: "frps", name: "frp 服务端", exe: []string{"frps"}, images: []string{"frps"}, units: []string{"frps"}, verArg: "-v"},
	{kind: "frpc", name: "frp 客户端", exe: []string{"frpc"}, images: []string{"frpc"}, units: []string{"frpc"}, verArg: "-v"},
	{kind: "prometheus", name: "Prometheus", exe: []string{"prometheus"}, images: []string{"prometheus"}, units: []string{"prometheus"}, verArg: "--version"},
	{kind: "grafana", name: "Grafana", exe: []string{"grafana-server", "grafana"}, images: []string{"grafana", "grafana-oss"}, units: []string{"grafana-server", "grafana"}, verArg: "-v"},
	{kind: "docker", name: "Docker", exe: []string{"dockerd"}, units: []string{"docker"}, verArg: "--version"},
	// 版本：1panel-core version（从它自己的数据库读）；1panel-agent 用同目录的 1panel-core
	{kind: "1panel", name: "1Panel 面板", exe: []string{"1panel", "1panel-core", "1panel-agent"}, units: []string{"1panel", "1panel-core", "1panel-agent"}, verArg: "version"},
	{kind: "bt", name: "宝塔面板", has: []string{"BT-Panel"}, units: []string{"bt"}},
}

// swProc /proc 里的一个进程。
type swProc struct {
	pid, ppid      int
	uid            int      // 进程真实 UID；无法确认时为 -1
	exe            string   // 程序路径（容器里的进程为容器内路径）
	exeFromCmdline bool     // readlink 失败时仅用于规则识别，绝不作为 root 可执行路径
	args           []string // 命令行
	unit           string   // 所在的 systemd 单元
	container      string   // 所在的 Docker 容器 ID
	rule           int      // 认出的软件（swRules 下标），-1 = 不认识
	deleted        bool     // 程序文件在进程启动后被删除或替换了（exe 显示 (deleted)）
}

// swScan 一次查找。依赖的系统操作都是字段，测试时换成假的。
type swScan struct {
	proc      string // /proc
	unitDir   string // 判断单元是不是 Ferry 生成的
	run       func(cmd string, timeout time.Duration) (string, error)
	unitProps func(unit string) UnitProps
	// unitPropsMany 一次读一批单元属性（含 ExecStart）；nil 时按 unitProps 逐个读（测试）
	unitPropsMany func(units []string) map[string]UnitProps
	readlink      func(string) (string, error)
	listening     func(pid int) []string
	instances     []proto.SoftwareInstance // Ferry 装的软件
	appUnits      map[string][3]string     // Ferry 部署的应用的单元：里面的进程属于应用，不算软件

	// cache 存在服务器上的版本缓存（程序文件没变就不再运行它取版本）；nil = 不用（测试）
	cache *verCache
	// exists 程序文件还在不在（进程的程序被删除时，分辨是升级替换了还是删掉了）；nil = 当作在
	exists func(string) bool
	// execCheck 可注入的可执行文件信任校验；nil 且 proc == "/proc" 时默认要求 checkRootOwnedExec。
	execCheck func(string) bool

	procs    map[int]*swProc
	children map[int][]int // 父进程号 → 子进程号（找子孙进程的端口，不用再读一遍 /proc）
	hostNet  string        // /proc/1/ns/net：判断容器是不是用主机网络

	mu        sync.Mutex
	memo      map[string]*verMemo // 版本、软件包版本：同一个程序这次只取一次（几个地方同时要时等第一个取完）
	btimeOnce sync.Once
	btime     int64
}

// verMemo 一个程序这次查到的版本。
type verMemo struct {
	once   sync.Once
	v, raw string
}

// unitPatterns list-unit-files 只列出规则里认得的单元：全量列要 0.6~1.5 秒，按名字过滤后不到 0.3 秒。
func unitPatterns() string {
	var pats []string
	seen := map[string]bool{}
	for _, r := range swRules {
		for _, u := range r.units {
			if u == "" {
				continue
			}
			p := u + ".service" // 规则里的单元名不带后缀
			if seen[p] {
				continue
			}
			seen[p] = true
			pats = append(pats, shellQuote(p))
		}
	}
	return strings.Join(pats, " ")
}

// listUnits 列出规则里认得的 systemd 单元：按单元名过滤，老 systemd 不认参数时退回全量。
// systemd 246 起，按过滤条件未匹配到任何单元时会返回退出码 1 且无输出，此时无需退回全量。
func (sc *swScan) listUnits() (string, error) {
	const cmd = "systemctl list-unit-files --type=service --no-legend --no-pager"
	out, err := sc.run(cmd+" "+unitPatterns(), 15*time.Second)
	if err == nil {
		return out, nil
	}
	if errors.Is(err, errCanceled) {
		return "", err
	}
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) && ec.ExitCode() == 1 && strings.TrimSpace(out) == "" {
		return "", nil
	}
	return sc.run(cmd, 15*time.Second)
}

var reSSPid = regexp.MustCompile(`pid=(\d+)`)

// ssListeners 一次 ss -lntp 读出宿主机网络里的监听端口（进程号 → 地址:端口）。
// 没有 ss、输出认不出、读不到进程号（不是 root）时返回 nil，调用方仍逐个进程扫 /proc。
func (sc *swScan) ssListeners() map[int][]string {
	out, err := sc.run("ss -lntp 2>/dev/null", 10*time.Second)
	if err != nil {
		return nil
	}
	return parseSSListeners(out)
}

func parseSSListeners(out string) map[int][]string {
	if !strings.Contains(out, "LISTEN") {
		return nil
	}
	by := map[int][]string{}
	for _, line := range splitLines(out) {
		f := strings.Fields(line)
		if len(f) < 4 || f[0] != "LISTEN" {
			continue
		}
		host, port, ok := splitSSAddr(f[3])
		if !ok {
			continue
		}
		for _, m := range reSSPid.FindAllStringSubmatch(line, -1) {
			pid, err := strconv.Atoi(m[1])
			if err != nil || pid <= 0 {
				continue
			}
			by[pid] = append(by[pid], host+":"+port)
		}
	}
	if len(by) == 0 {
		return nil
	}
	return by
}

// splitSSAddr ss 的本地地址（*:8080、[::]:8080、127.0.0.1:9201）→ 主机、端口；认不出的不算。
// 输出和 /proc/net/tcp 那条路一致：通配是 *，IPv4 映射地址写成 IPv4，IPv6 带方括号。
func splitSSAddr(addr string) (host, port string, ok bool) {
	i := strings.LastIndexByte(addr, ':')
	if i < 0 {
		return "", "", false
	}
	host, port = addr[:i], addr[i+1:]
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	switch host {
	case "", "*", "0.0.0.0", "::":
		host = "*"
	default:
		ip := net.ParseIP(host)
		if ip == nil {
			return "", "", false
		}
		if v4 := ip.To4(); v4 != nil {
			host = v4.String()
		} else {
			host = "[" + ip.String() + "]"
		}
	}
	if _, err := strconv.Atoi(port); err != nil {
		return "", "", false
	}
	return host, port, true
}

// mergeListenAddrs 进程树的若干地址合成 listenAddrs 一样的格式（同一端口有 * 时只留 *）。
func mergeListenAddrs(addrs []string) []string {
	hosts := map[int]map[string]bool{}
	for _, a := range addrs {
		i := strings.LastIndexByte(a, ':')
		if i < 0 {
			continue
		}
		port, err := strconv.Atoi(a[i+1:])
		if err != nil {
			continue
		}
		if hosts[port] == nil {
			hosts[port] = map[string]bool{}
		}
		hosts[port][a[:i]] = true
	}
	return formatListen(hosts)
}

func (a *Agent) software() int {
	start := time.Now()
	sc := &swScan{
		proc:          "/proc",
		unitDir:       a.Sys.UnitDir(),
		run:           a.Sys.Shell,
		unitProps:     a.Sys.UnitProps,
		unitPropsMany: a.Sys.UnitPropsMany,
		readlink:      os.Readlink,
		instances:     a.instances(),
		appUnits:      a.managedUnits(),
		cache:         loadVerCache(filepath.Join(a.ferryDir(), "cache", "versions.json")),
		exists:        func(p string) bool { _, err := os.Stat(p); return err == nil },
	}
	// listening 不设：扫描时用读进程时记下的父子关系找端口
	// 进程/容器/服务扫描与服务器基础元数据（系统、内存、运行环境、磁盘、已占端口）互不相干，并行采集。
	var rep *proto.SoftwareReport
	var meta proto.SoftwareReport
	eachParallel(2, 2, func(i int) {
		if i == 0 {
			rep = sc.scan()
			sc.cache.save()
			return
		}
		meta.Arch = goruntime.GOARCH
		meta.OS = osInfo("/etc/os-release")
		meta.PkgMgr = a.pkgManager()
		addOSFamily(meta.OS, meta.PkgMgr)
		meta.MemTotalMB, meta.MemAvailMB = memInfo("/proc/meminfo")
		meta.Runtimes = a.installedRuntimes()
		meta.JDKs = a.jdkInventory(meta.Runtimes)
		meta.FerryDir = a.ferryDir()
		for _, d := range []string{"/opt", "/data", "/home", "/srv", "/www"} {
			if fi, err := os.Stat(d); err == nil && fi.IsDir() {
				meta.Disks = append(meta.Disks, proto.Disk{Path: d, FreeMB: diskFreeMB(d)})
			}
		}
		meta.Kept, meta.LastInstall = a.keptList(), a.lastInstall()
		// 已占用的端口：在监听的，加上 Ferry 装的软件停着时也要用的
		meta.PortUsers = a.swPortUsers("")
		tcp, udp := listeningPorts(), listeningUDP()
		for k := range meta.PortUsers {
			pr, ps, _ := strings.Cut(k, "/")
			if p, err := strconv.Atoi(ps); err == nil {
				map[string]map[int]bool{"tcp": tcp, "udp": udp}[pr][p] = true
			}
		}
		for p := range tcp {
			meta.Ports = append(meta.Ports, p)
		}
		for p := range udp {
			meta.UDPPorts = append(meta.UDPPorts, p)
		}
		sort.Ints(meta.Ports)
		sort.Ints(meta.UDPPorts)
	})
	rep.Arch = meta.Arch
	rep.OS = meta.OS
	rep.PkgMgr = meta.PkgMgr
	rep.MemTotalMB, rep.MemAvailMB = meta.MemTotalMB, meta.MemAvailMB
	rep.Runtimes = meta.Runtimes
	rep.JDKs = meta.JDKs
	rep.FerryDir = meta.FerryDir
	rep.Disks = meta.Disks
	rep.Kept, rep.LastInstall = meta.Kept, meta.LastInstall
	rep.SELinux = a.probeSELinux()
	rep.PortUsers = meta.PortUsers
	rep.Ports, rep.UDPPorts = meta.Ports, meta.UDPPorts
	rep.Took["合计"] = time.Since(start).Milliseconds()
	return a.result(proto.CodeOK, "", rep)
}

func (sc *swScan) scan() *proto.SoftwareReport {
	rep := &proto.SoftwareReport{Items: []proto.Software{}, Took: map[string]int64{}}
	step := time.Now()
	took := func(name string) {
		rep.Took[name] = time.Since(step).Milliseconds()
		step = time.Now()
	}
	sc.memo = map[string]*verMemo{}
	sc.readProcs()
	sc.hostNet, _ = sc.readlink(filepath.Join(sc.proc, "1", "ns", "net"))
	// 宿主机网络里的进程：一次 ss -lntp 拿到进程号 → 监听地址，比逐个进程扫 /proc/<pid>/fd 快得多
	// （几十个进程、几千个 fd 要 700 多毫秒）。容器里的进程在别的网络命名空间，ss 看不到，仍按原来的办法读。
	ownListen := sc.listening == nil
	if ownListen {
		sc.listening = func(pid int) []string {
			if pid <= 0 {
				return nil
			}
			return listeningOf(sc.proc, pid, descendants(sc.children, pid))
		}
	}
	var ssPids map[int][]string
	// 读监听端口（扫 fd 或跑 ss）的总耗时；同一个进程这次只算一次（容器里的进程会被
	// 「整理进程」和「整理容器」各查一遍）。
	baseListen := sc.listening
	listenMemo := map[int][]string{}
	var listenNs atomic.Int64
	sc.listening = func(pid int) []string {
		if ownListen {
			if out, ok := listenMemo[pid]; ok {
				return out
			}
		}
		t := time.Now()
		var out []string
		if ssPids != nil && pid > 0 && sc.sameNet(pid) {
			var addrs []string
			for p := range descendants(sc.children, pid) {
				addrs = append(addrs, ssPids[p]...)
			}
			out = mergeListenAddrs(addrs)
		} else {
			out = baseListen(pid)
		}
		listenNs.Add(time.Since(t).Nanoseconds())
		if ownListen {
			listenMemo[pid] = out
		}
		return out
	}
	defer func() { rep.Took["读监听端口"] = listenNs.Load() / int64(time.Millisecond) }()
	instVer := map[string]string{} // Ferry 装的软件：单元 → 安装时记下的版本（不用再运行程序取）
	for _, in := range sc.instances {
		if in.Version != "" && in.Unit != "" {
			instVer[in.Unit] = in.Version
		}
	}

	// 1. 进程：每种软件只取最上层的进程（父进程是同一种软件的不算）
	var found []*swProc
	pids := make([]int, 0, len(sc.procs))
	for pid := range sc.procs {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	seenContainerRule := map[string]bool{}
	for _, pid := range pids {
		p := sc.procs[pid]
		if p.rule < 0 {
			continue
		}
		if pp := sc.procs[p.ppid]; pp != nil && pp.rule == p.rule {
			continue
		}
		if _, ok := sc.appUnits[p.unit]; ok && p.unit != "" {
			continue // 前端站点自带的 nginx 等：在「应用」里看
		}
		// 同一个容器里同一种软件有多个顶层进程（EMQX 会另起一个 beam）：只留最先看到的那个
		if p.container != "" {
			key := p.container + "\x00" + strconv.Itoa(p.rule)
			if seenContainerRule[key] {
				continue
			}
			seenContainerRule[key] = true
		}
		found = append(found, p)
	}
	took("读进程")

	// 2. 要运行命令的几件事互不相干，同时做：读宿主机监听端口(ss)、取各程序的版本、读容器列表、读系统服务列表
	var dk dockerList
	var unitFiles string
	var unitErr error
	tasks := []func(){
		func() { dk = sc.dockerFetch() },
		func() {
			unitFiles, unitErr = sc.listUnits()
		},
	}
	if ownListen {
		tasks = append(tasks, func() {
			t := time.Now()
			ssPids = sc.ssListeners()
			listenNs.Add(time.Since(t).Nanoseconds())
		})
	}
	for _, p := range found {
		if r := swRules[p.rule]; p.container == "" && !p.exeFromCmdline && len(r.java) == 0 && instVer[p.unit] == "" {
			tasks = append(tasks, func() { sc.version(r, p.exe) })
		}
	}
	eachParallel(len(tasks), 8, func(i int) { tasks[i]() })
	took("取版本、读容器和系统服务")

	byContainer := map[string][]int{} // 容器 → 其中认出的软件（items 下标）
	for _, p := range found {
		it := sc.fromProc(p, instVer[p.unit])
		if p.container != "" {
			byContainer[p.container] = append(byContainer[p.container], len(rep.Items))
		}
		rep.Items = append(rep.Items, it)
	}
	took("整理进程")

	// 3. Docker 容器
	var managedPorts []string
	rep.Docker, managedPorts = sc.docker(rep, byContainer, dk)
	took("整理容器")

	// 4. 装了但没在运行（或进程没认出来）的系统服务
	sc.units(rep, unitFiles, unitErr, instVer)
	took("整理系统服务")

	// 5. Ferry 装的软件：标上实例名（可以启停、卸载）；没在运行的批量读一次单元属性
	var missingUnits []string
	for _, in := range sc.instances {
		foundUnit := false
		for j := range rep.Items {
			if rep.Items[j].Unit == in.Unit {
				foundUnit = true
				break
			}
		}
		if !foundUnit && in.Unit != "" {
			missingUnits = append(missingUnits, in.Unit)
		}
	}
	var missingProps map[string]UnitProps
	if len(missingUnits) > 0 && sc.unitPropsMany != nil {
		missingProps = sc.unitPropsMany(missingUnits)
	}
	for _, in := range sc.instances {
		i := -1
		for j := range rep.Items {
			if rep.Items[j].Unit == in.Unit {
				i = j
				break
			}
		}
		if i < 0 {
			p, ok := missingProps[in.Unit]
			if !ok {
				p = sc.unitProps(in.Unit)
			}
			it := proto.Software{State: "stopped", Via: "systemd", Unit: in.Unit, PID: p.PID}
			if p.Active == "active" || p.Active == "activating" || p.Active == "reloading" {
				it.State = "running"
			}
			if p.PID > 0 {
				it.Since, it.Listen = sc.startTime(p.PID), sc.listening(p.PID)
			}
			rep.Items = append(rep.Items, it)
			i = len(rep.Items) - 1
		}
		it := &rep.Items[i]
		it.Kind, it.Name, it.Manager, it.Instance, it.Dir = in.Kind, in.Title, "Ferry", in.Name, in.Dir
		if in.Version != "" {
			it.Version = in.Version
		}
		it.Hosting, it.Account, it.Upgradable = in.Hosting, in.Account, in.Upgradable
		if w := instanceWeb(in); w != nil {
			it.Web = w // 按安装时的参数，比读配置可靠；停着的也知道端口
		}
		if it.Name == "" {
			it.Name = in.Name
		}
	}
	took("整理Ferry实例")

	// Docker 那一行不列容器的端口：那是 docker-proxy 替容器监听的，容器那一行已经有了（含 Ferry 托管的容器应用）
	published := map[string]bool{}
	for _, l := range managedPorts {
		published[l] = true
	}
	for _, it := range rep.Items {
		if it.Via == "docker" {
			for _, l := range it.Listen {
				published[l] = true
			}
		}
	}
	for i := range rep.Items {
		if it := &rep.Items[i]; it.Kind == "docker" {
			var own []string
			for _, l := range it.Listen {
				if !published[l] {
					own = append(own, l)
				}
			}
			it.Listen = own
		}
	}

	for i := range rep.Items {
		markLocal(&rep.Items[i])
	}

	order := func(it proto.Software) int {
		for i, r := range swRules {
			if r.kind == it.Kind {
				return i
			}
		}
		return len(swRules)
	}
	sort.SliceStable(rep.Items, func(i, j int) bool {
		a, b := rep.Items[i], rep.Items[j]
		if oa, ob := order(a), order(b); oa != ob {
			return oa < ob
		}
		if (a.State == "running") != (b.State == "running") {
			return a.State == "running"
		}
		return a.Name+a.Unit+a.Container < b.Name+b.Unit+b.Container
	})
	if os.Geteuid() != 0 && sc.proc == "/proc" {
		rep.Notes = append(rep.Notes, "agent 没有以 root 运行，其他用户的进程可能看不到")
	}
	took("排序")
	return rep
}

// readProcs 读出全部进程，认出其中的软件。进程多的机器上并发扫 /proc 更快。
func (sc *swScan) readProcs() {
	sc.procs = map[int]*swProc{}
	sc.children = map[int][]int{}
	ents, _ := os.ReadDir(sc.proc)
	var pids []int
	for _, e := range ents {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			pids = append(pids, pid)
		}
	}
	found := make([]*swProc, len(pids))
	eachParallel(len(pids), 4, func(i int) {
		pid := pids[i]
		dir := filepath.Join(sc.proc, strconv.Itoa(pid))
		cmd, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		if len(cmd) == 0 {
			return // 内核线程
		}
		p := &swProc{pid: pid, uid: -1, args: strings.Split(strings.TrimRight(string(cmd), "\x00"), "\x00"), rule: -1}
		if st, err := os.ReadFile(filepath.Join(dir, "status")); err == nil {
			if u, ok := procStatusUID(string(st)); ok {
				p.uid = u
			}
		} else if sc.proc != "/proc" {
			p.uid = 0
		}
		if stat, err := os.ReadFile(filepath.Join(dir, "stat")); err == nil {
			if f := statFields(string(stat)); len(f) >= 2 {
				p.ppid, _ = strconv.Atoi(f[1])
			}
		}
		if exe, err := sc.readlink(filepath.Join(dir, "exe")); err == nil {
			p.exe = strings.TrimSuffix(exe, " (deleted)")
			p.deleted = p.exe != exe
		} else {
			p.exe = p.args[0]
			p.exeFromCmdline = true
		}
		if cg, err := os.ReadFile(filepath.Join(dir, "cgroup")); err == nil {
			p.unit, p.container = cgroupOwner(string(cg))
		}
		p.rule = matchRule(p.exe, p.args)
		found[i] = p
	})
	for _, p := range found {
		if p == nil {
			continue
		}
		sc.procs[p.pid] = p
		sc.children[p.ppid] = append(sc.children[p.ppid], p.pid)
	}
}

// statFields /proc/<pid>/stat 里 (comm) 之后的字段：state ppid …（comm 里可能有空格和括号）。
func statFields(s string) []string {
	if i := strings.LastIndexByte(s, ')'); i >= 0 {
		s = s[i+1:]
	}
	return strings.Fields(s)
}

// matchRule 进程是哪种软件；-1 = 不认识。
func matchRule(exe string, args []string) int {
	base := path.Base(exe)
	if base == "." || base == "/" {
		return -1
	}
	line := exe + " " + strings.Join(args, " ")
	isJava := base == "java" || (len(args) > 0 && path.Base(args[0]) == "java")
	for i, r := range swRules {
		switch {
		case len(r.java) > 0:
			if isJava && containsAny(line, r.java) {
				return i
			}
		case len(r.exe) > 0:
			if contains(r.exe, base) && (len(r.has) == 0 || containsAny(line, r.has)) {
				return i
			}
		case len(r.has) > 0:
			if containsAny(line, r.has) {
				return i
			}
		}
	}
	return -1
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func containsAny(s string, subs []string) bool {
	for _, v := range subs {
		if strings.Contains(s, v) {
			return true
		}
	}
	return false
}

var reContainerID = regexp.MustCompile(`^(?:docker-|libpod-|cri-containerd-)?([0-9a-f]{64})(?:\.scope)?$`)

// cgroupOwner 从 /proc/<pid>/cgroup 看进程由谁运行：systemd 单元，或 Docker 容器（取最里层的）。
func cgroupOwner(cg string) (unit, container string) {
	var p string
	for _, line := range strings.Split(cg, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 {
			continue
		}
		switch {
		case parts[0] == "0" && parts[1] == "": // cgroup v2
			p = parts[2]
		case parts[1] == "name=systemd" && p == "": // cgroup v1
			p = parts[2]
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if m := reContainerID.FindStringSubmatch(seg); m != nil {
			unit, container = "", m[1]
			continue
		}
		if strings.HasSuffix(seg, ".service") && !strings.HasPrefix(seg, "user@") {
			unit, container = seg, ""
		}
	}
	return unit, container
}

// fromProc 一个认出的进程 → 软件。known 是 Ferry 安装时记下的版本（有就不再运行程序取）。
func (sc *swScan) fromProc(p *swProc, known string) proto.Software {
	r := swRules[p.rule]
	it := proto.Software{Kind: r.kind, Name: r.name, State: "running", PID: p.pid, Since: sc.startTime(p.pid)}
	switch {
	case p.container != "":
		it.Via, it.Container = "docker", shortID(p.container)
	case p.unit != "":
		it.Via, it.Unit = "systemd", p.unit
		if sc.ferryUnit(p.unit) {
			it.Manager = "Ferry"
		}
	default:
		it.Via = "process"
	}
	listen := sc.listening(p.pid)
	if p.container != "" && !sc.sameNet(p.pid) {
		it.Inner = listen // 容器自己的网络：主机端口看 docker 的端口映射
	} else {
		it.Listen = listen
	}
	if len(r.java) > 0 {
		it.Path, it.Version = sc.javaInfo(p)
		if it.Version == "" && p.container == "" && it.Path != p.exe {
			it.Version = sc.pkgVersion(it.Path)
		}
	} else {
		it.Path = p.exe
		switch {
		case p.container != "": // 容器里的程序在主机上运行不了，版本看镜像标签
		case known != "":
			it.Version = known
		case p.exeFromCmdline:
			it.Version = sc.pkgVersion(p.exe)
		default:
			it.Version = sc.version(r, p.exe)
		}
		if p.deleted && p.container == "" {
			// 运行中的程序文件被换掉了：版本是磁盘上的新文件的，进程还在用旧的
			it.Replaced = "replaced"
			if sc.exists != nil && !sc.exists(p.exe) {
				it.Replaced = "deleted"
			}
		}
	}
	if it.Kind == "mysql" && !p.exeFromCmdline && strings.Contains(sc.versionRaw(r, p.exe), "MariaDB") {
		it.Kind, it.Name = "mariadb", "MariaDB"
	}
	if strings.HasPrefix(it.Path, "/www/server/") && it.Manager == "" {
		it.Manager = "宝塔面板"
	}
	it.Web = sc.webOf(it.Kind, p, listen)
	return it
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// sameNet 进程是否在主机的网络里（容器用 host 网络时，它监听的就是主机端口）。
func (sc *swScan) sameNet(pid int) bool {
	ns, err := sc.readlink(filepath.Join(sc.proc, strconv.Itoa(pid), "ns", "net"))
	return err == nil && sc.hostNet != "" && ns == sc.hostNet
}

// bootTime /proc/stat 的开机时间（Unix 秒），一次扫描只读一次。
func (sc *swScan) bootTime() int64 {
	sc.btimeOnce.Do(func() {
		st, err := os.ReadFile(filepath.Join(sc.proc, "stat"))
		if err != nil {
			return
		}
		for _, line := range strings.Split(string(st), "\n") {
			if v, ok := strings.CutPrefix(line, "btime "); ok {
				sc.btime, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				return
			}
		}
	})
	return sc.btime
}

// startTime 进程的启动时间（RFC3339）：stat 第 22 个字段（开机后的时钟周期数，按每秒 100 个）+ 开机时间。
func (sc *swScan) startTime(pid int) string {
	bt := sc.bootTime()
	if bt <= 0 {
		return ""
	}
	stat, err := os.ReadFile(filepath.Join(sc.proc, strconv.Itoa(pid), "stat"))
	if err != nil {
		return ""
	}
	f := statFields(string(stat))
	if len(f) < 20 {
		return ""
	}
	ticks, err := strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return ""
	}
	return time.Unix(bt+ticks/100, 0).Format(time.RFC3339)
}

// ferryUnit 单元文件是不是 Ferry 生成的。
func (sc *swScan) ferryUnit(unit string) bool {
	b, err := os.ReadFile(filepath.Join(sc.unitDir, unit))
	return err == nil && strings.HasPrefix(string(b), ManagedMarker)
}

func (sc *swScan) canExecVersion(bin string) bool {
	if sc.execCheck != nil {
		return sc.execCheck(bin)
	}
	if sc.proc == "/proc" {
		return checkRootOwnedExec(bin) == nil
	}
	return true
}

// version 主机上的程序的版本：运行 <程序> <verArg>；取不到时看它属于哪个软件包。
func (sc *swScan) version(r swRule, exe string) string {
	if !strings.HasPrefix(exe, "/") {
		return ""
	}
	bin := exe
	if path.Base(exe) == "1panel-agent" { // 没有 version 命令（运行它会再启动一个）
		bin = path.Join(path.Dir(exe), "1panel-core")
	}
	v, _ := sc.remember("ver\x00"+r.kind+"\x00"+exe, bin, func() (string, string) {
		v, out := "", ""
		if r.verArg != "" && sc.canExecVersion(bin) {
			execBin := bin
			if sc.proc == "/proc" && sc.execCheck == nil {
				realBin, err := resolveRootOwnedExec(bin)
				if err != nil {
					execBin = ""
				} else {
					execBin = realBin
				}
			}
			if execBin != "" {
				out, _ = sc.run(shellQuote(execBin)+" "+r.verArg+" 2>&1", 5*time.Second)
				re := r.verRe
				if re == nil {
					re = reVerNum
				}
				if m := re.FindStringSubmatch(out); m != nil {
					v = m[1]
				}
				if len(out) > 512 { // 只用来认 MariaDB：留开头就够
					out = out[:512]
				}
			}
		}
		if v == "" {
			v = sc.pkgVersion(exe)
		}
		return v, out
	})
	return v
}

// versionRaw 取版本时程序输出的原文（认 MariaDB 用）；这次没有运行它取版本时为空。
func (sc *swScan) versionRaw(r swRule, exe string) string {
	sc.mu.Lock()
	m := sc.memo["ver\x00"+r.kind+"\x00"+exe]
	sc.mu.Unlock()
	if m == nil {
		return ""
	}
	m.once.Do(func() {}) // 正在取的等它取完
	return m.raw
}

// pkgVersion 文件所属软件包的版本（rpm 或 dpkg）；不属于任何软件包为空。
func (sc *swScan) pkgVersion(file string) string {
	if !strings.HasPrefix(file, "/") {
		return ""
	}
	v, _ := sc.remember("pkg\x00"+file, file, func() (string, string) {
		q := shellQuote(file)
		cmd := `rpm -qf --qf '%{VERSION}\n' ` + q + ` 2>/dev/null || { p=$(dpkg -S ` + q + ` 2>/dev/null | head -n 1 | sed 's/: .*//'); ` +
			`[ -n "$p" ] && dpkg-query -W -f='${Version}\n' "$p"; }`
		out, _ := sc.run(cmd, 5*time.Second)
		// 不属于软件包时 rpm 输出 file … is not owned by any package
		if lines := splitLines(out); len(lines) > 0 && !strings.Contains(lines[0], " ") {
			if m := reVerNum.FindStringSubmatch(lines[0]); m != nil {
				return m[1], ""
			}
		}
		return "", ""
	})
	return v
}

// remember 取版本：这次已经取过（或正在取）的直接用；服务器上的缓存里有、并且 file 还是当时那个文件的也直接用；
// 都没有才运行 get，结果记进缓存。同时要同一个的，等第一个取完。
func (sc *swScan) remember(key, file string, get func() (v, raw string)) (string, string) {
	sc.mu.Lock()
	if sc.memo == nil {
		sc.memo = map[string]*verMemo{}
	}
	m := sc.memo[key]
	if m == nil {
		m = &verMemo{}
		sc.memo[key] = m
	}
	sc.mu.Unlock()
	m.once.Do(func() {
		var ok bool
		if m.v, m.raw, ok = sc.cache.get(key, file); !ok {
			m.v, m.raw = get()
			sc.cache.put(key, file, m.v, m.raw)
		}
	})
	return m.v, m.raw
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

var reJarVer = regexp.MustCompile(`-v?(\d+(?:\.\d+)+)(?:[-.][0-9A-Za-z]+)*\.[jw]ar$`)

// javaInfo Java 软件的位置（jar，或 -D….home 指的目录）与版本（jar 文件名或 MANIFEST 里的）。
func (sc *swScan) javaInfo(p *swProc) (where, ver string) {
	jar := ""
	for i, a := range p.args {
		if a == "-jar" && i+1 < len(p.args) {
			jar = p.args[i+1]
			break
		}
	}
	if jar == "" {
		for _, a := range p.args {
			if strings.HasPrefix(a, "-D") && strings.Contains(a, ".home=") {
				_, where, _ = strings.Cut(a, "=")
				return where, ""
			}
		}
		return p.exe, ""
	}
	if m := reJarVer.FindStringSubmatch(jar); m != nil {
		return jar, m[1]
	}
	// 从进程的根目录读 jar：通过 os.OpenRoot + O_NONBLOCK 限制在 /proc/<pid>/root 内，防路径穿越与 FIFO 阻塞
	full := jar
	if !strings.HasPrefix(full, "/") {
		if cwd, err := sc.readlink(filepath.Join(sc.proc, strconv.Itoa(p.pid), "cwd")); err == nil {
			full = path.Join(cwd, full)
		}
	}
	return jar, manifestVersionInRoot(filepath.Join(sc.proc, strconv.Itoa(p.pid), "root"), full)
}

const (
	maxManifestJarSize   = 256 << 20 // 256 MiB
	maxManifestFileBytes = 64 << 10  // 64 KiB
)

// manifestVersionInRoot 在 procRoot 边界内以 O_NONBLOCK 读取普通 JAR 文件的 Implementation-Version。
func manifestVersionInRoot(procRoot, full string) string {
	fh, st, err := openProcRootRegular(procRoot, full)
	if err != nil {
		return ""
	}
	defer fh.Close()
	return readManifestVersion(fh, st.Size())
}

// manifestVersion jar 里 META-INF/MANIFEST.MF 的 Implementation-Version。
func manifestVersion(jar string) string {
	fh, st, err := openRegularFileNonBlocking(jar)
	if err != nil {
		return ""
	}
	defer fh.Close()
	return readManifestVersion(fh, st.Size())
}

func readManifestVersion(fh *os.File, size int64) string {
	if size <= 0 || size > maxManifestJarSize {
		return ""
	}
	z, err := zip.NewReader(fh, size)
	if err != nil {
		return ""
	}
	for _, f := range z.File {
		if f.Name != "META-INF/MANIFEST.MF" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return ""
		}
		defer rc.Close()
		s := bufio.NewScanner(io.LimitReader(rc, maxManifestFileBytes))
		for s.Scan() {
			if v, ok := strings.CutPrefix(s.Text(), "Implementation-Version:"); ok {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

// ---------------------------------------------------------------- Docker

// dockerPS docker ps --format '{{json .}}' 的一行。
type dockerPS struct {
	ID, Names, Image, State, Status, Ports, Labels string
}

// dockerList 读到的容器列表。
type dockerList struct {
	noCmd      bool   // 服务器上没有 docker 命令
	status     string // SoftwareReport.Docker：ok，或读取不了的原因
	containers []dockerPS
	locations  map[string][]proto.SoftwareLocation
}

// dockerFetch 运行 docker 命令读容器列表与各容器在主机上的位置（只运行命令，和其他读取同时做）。
func (sc *swScan) dockerFetch() dockerList {
	if _, err := sc.run("command -v docker", 5*time.Second); err != nil {
		return dockerList{noCmd: true}
	}
	out, err := sc.run("docker ps -a --no-trunc --format '{{json .}}'", 15*time.Second)
	if err != nil {
		msg := strings.TrimSpace(out)
		if strings.Contains(msg, "Cannot connect to the Docker daemon") || strings.Contains(msg, "Is the docker daemon running") {
			return dockerList{status: "Docker 没有运行"}
		}
		if msg == "" {
			msg = err.Error()
		}
		return dockerList{status: "读取容器列表失败：" + msg}
	}
	var containers []dockerPS
	for _, line := range splitLines(out) {
		var c dockerPS
		if json.Unmarshal([]byte(line), &c) == nil && c.ID != "" {
			containers = append(containers, c)
		}
	}
	return dockerList{status: "ok", containers: containers, locations: sc.dockerLocations(containers)}
}

// docker 给进程认出的软件补上容器信息，再补上其他容器。返回 SoftwareReport.Docker 与 Ferry 托管容器的映射端口。
func (sc *swScan) docker(rep *proto.SoftwareReport, byContainer map[string][]int, dk dockerList) (string, []string) {
	if dk.noCmd {
		if len(byContainer) > 0 {
			rep.Notes = append(rep.Notes, "有软件在容器里运行，但服务器上没有 docker 命令，读不到容器名与端口映射")
		}
		return "", nil
	}
	if dk.status != "ok" {
		return dk.status, nil
	}
	containers, locations := dk.containers, dk.locations
	// 容器的顶层进程：没认出软件的运行中容器也要 PID、端口、启动时间
	top := map[string]int{}
	for pid, p := range sc.procs {
		if p.container == "" {
			continue
		}
		if pp := sc.procs[p.ppid]; pp != nil && pp.container == p.container {
			continue
		}
		if cur, ok := top[p.container]; !ok || pid < cur {
			top[p.container] = pid
		}
	}
	dropIdx := map[int]bool{}
	var managedPorts []string
	for _, c := range containers {
		// Ferry 托管的容器应用（dev.ferry.managed=true）归属「应用」页管理，不混入第三方「软件」列表。
		if parseLabels(c.Labels)[proto.DockerLabelManaged] == "true" {
			managedPorts = append(managedPorts, dockerPorts(c.Ports)...)
			for _, i := range byContainer[c.ID] {
				dropIdx[i] = true
			}
			continue
		}
		name := strings.TrimPrefix(strings.Split(c.Names, ",")[0], "/")
		repo, tag := splitImage(c.Image)
		manager := containerManager(name, c.Labels)
		running := c.State == "running" || (c.State == "" && strings.HasPrefix(c.Status, "Up"))
		ports := dockerPorts(c.Ports)
		portMap := dockerPortMap(c.Ports)
		fill := func(it *proto.Software) {
			if len(it.Inner) > 0 {
				mapWeb(it.Web, portMap) // 容器自己的网络：网页的端口是容器里的
			}
			it.Via, it.Container, it.Image, it.Status = "docker", name, c.Image, c.Status
			it.Locations = locations[c.ID]
			if manager != "" {
				it.Manager = manager
			}
			if it.Version == "" && tag != "" && tag != "latest" {
				it.Version = tag
			}
			if len(it.Inner) > 0 || len(it.Listen) == 0 {
				it.Listen = ports
			}
		}
		if idx, ok := byContainer[c.ID]; ok {
			for _, i := range idx {
				// 旧版 MariaDB 镜像里的程序也叫 mysqld
				if r := imageRule(repo); r >= 0 && swRules[r].kind == "mariadb" && rep.Items[i].Kind == "mysql" {
					rep.Items[i].Kind, rep.Items[i].Name = "mariadb", "MariaDB"
				}
				fill(&rep.Items[i])
			}
			continue
		}
		it := proto.Software{Name: repo, State: "stopped"}
		if r := imageRule(repo); r >= 0 {
			it.Kind, it.Name = swRules[r].kind, swRules[r].name
		}
		if it.Name == "" {
			it.Name = name
		}
		if running {
			it.State = "running"
			if pid := top[c.ID]; pid > 0 {
				it.PID, it.Since = pid, sc.startTime(pid)
				l := sc.listening(pid)
				if sc.sameNet(pid) {
					it.Listen = l
				} else {
					it.Inner = l
				}
				it.Web = sc.webOf(it.Kind, nil, l)
			}
		}
		fill(&it)
		rep.Items = append(rep.Items, it)
	}
	if len(dropIdx) > 0 {
		kept := make([]proto.Software, 0, len(rep.Items)-len(dropIdx))
		for i, it := range rep.Items {
			if !dropIdx[i] {
				kept = append(kept, it)
			}
		}
		rep.Items = kept
	}
	return "ok", managedPorts
}

// dockerLocations 只返回主机上可用的 Compose 目录与持久化挂载；不把容器内部路径当成主机路径。
func (sc *swScan) dockerLocations(containers []dockerPS) map[string][]proto.SoftwareLocation {
	locations := map[string][]proto.SoftwareLocation{}
	add := func(id, label, p string) {
		if !path.IsAbs(p) {
			return
		}
		p = path.Clean(p)
		for _, loc := range locations[id] {
			if loc.Path == p {
				return
			}
		}
		locations[id] = append(locations[id], proto.SoftwareLocation{Label: label, Path: p})
	}
	var ids []string
	for _, c := range containers {
		labels := parseLabels(c.Labels)
		if labels[proto.DockerLabelManaged] == "true" {
			continue
		}
		ids = append(ids, shellQuote(c.ID))
		add(c.ID, "Compose 目录", labels["com.docker.compose.project.working_dir"])
	}
	if len(ids) == 0 {
		return locations
	}
	// 只取位置所需的字段，避免读取并传回容器环境变量等敏感配置。
	out, _ := sc.run(`docker inspect --format '{"id":{{json .Id}},"mounts":{{json .Mounts}}}' `+strings.Join(ids, " "), 15*time.Second)
	for _, line := range splitLines(out) {
		var c struct {
			ID     string
			Mounts []struct{ Type, Source, Destination string }
		}
		if json.Unmarshal([]byte(line), &c) != nil || c.ID == "" {
			continue
		}
		for _, m := range c.Mounts {
			if m.Type == "bind" || m.Type == "volume" {
				add(c.ID, "挂载 "+m.Destination, m.Source)
			}
		}
	}
	return locations
}

// splitImage registry:5000/a/mysql:8.4@sha256:… → mysql、8.4。
func splitImage(img string) (repo, tag string) {
	img, _, _ = strings.Cut(img, "@")
	if strings.HasPrefix(img, "sha256:") {
		return "", ""
	}
	slash := strings.LastIndexByte(img, '/')
	last := img[slash+1:]
	repo, tag, _ = strings.Cut(last, ":")
	if repo == "server" && slash >= 0 && strings.EqualFold(img[:slash], "mcr.microsoft.com/mssql") {
		repo = "mssql-server"
	}
	return repo, tag
}

// imageRule 镜像名是哪种软件。
func imageRule(repo string) int {
	repo = strings.ToLower(repo)
	for i, r := range swRules {
		for _, p := range r.images {
			if repo == p || strings.HasPrefix(repo, p+"-") || strings.HasPrefix(repo, p+"_") {
				return i
			}
		}
	}
	return -1
}

// containerManager 容器是用什么装的：1Panel 的应用商店，或某个 docker compose 项目。
func containerManager(name, labels string) string {
	l := parseLabels(labels)
	if l["createdBy"] == "1Panel" || strings.HasPrefix(name, "1Panel-") {
		return "1Panel"
	}
	if p := l["com.docker.compose.project"]; p != "" {
		return "Docker Compose（" + p + "）"
	}
	return ""
}

// parseLabels a=b,c=d（值里可能有逗号：没有 = 的部分接到上一个值后面）。
func parseLabels(s string) map[string]string {
	out := map[string]string{}
	last := ""
	for _, part := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			if last != "" {
				out[last] += "," + part
			}
			continue
		}
		out[k], last = v, k
	}
	return out
}

// dockerPorts 0.0.0.0:3306->3306/tcp, :::3306->3306/tcp, 33060/tcp → *:3306（只要映射到主机的）。
func dockerPorts(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		host, _, ok := strings.Cut(strings.TrimSpace(part), "->")
		if !ok {
			continue
		}
		suffix := "" // tcp 不写，其他（udp）写上
		if _, p, ok := strings.Cut(part, "/"); ok && strings.TrimSpace(p) != "tcp" {
			suffix = "/" + strings.TrimSpace(p)
		}
		i := strings.LastIndexByte(host, ':')
		if i < 0 {
			continue
		}
		addr, port := host[:i], host[i+1:]
		switch addr {
		case "0.0.0.0", "::", "[::]", "":
			addr = "*"
		}
		if strings.Contains(addr, ":") && !strings.HasPrefix(addr, "[") {
			addr = "[" + addr + "]"
		}
		a := addr + ":" + port + suffix
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

// ---------------------------------------------------------------- systemd

// units 补上装了、但进程里没找到的系统服务（停止的，或进程没认出来的）。out、err 是 systemctl list-unit-files 的结果。
func (sc *swScan) units(rep *proto.SoftwareReport, out string, err error, instVer map[string]string) {
	if err != nil {
		return
	}
	have := map[string]bool{}
	pids := map[int]bool{}
	for _, it := range rep.Items {
		have[it.Unit] = true
		pids[it.PID] = true
	}
	type cand struct {
		unit    string
		rule    int
		p       UnitProps
		exe     string
		bundled bool
	}
	var cands []cand
	for _, line := range splitLines(out) {
		f := strings.Fields(line)
		if len(f) == 0 || !strings.HasSuffix(f[0], ".service") || strings.Contains(f[0], "@") || have[f[0]] {
			continue
		}
		if _, ok := sc.appUnits[f[0]]; ok {
			continue
		}
		if len(f) > 1 && (f[1] == "masked" || f[1] == "alias") {
			continue
		}
		if r := unitRule(strings.TrimSuffix(f[0], ".service")); r >= 0 {
			have[f[0]] = true
			cands = append(cands, cand{unit: f[0], rule: r})
		}
	}
	// 单元的属性和程序路径一次读出来：不用每个单元起两次 systemctl
	units := make([]string, len(cands))
	for i := range cands {
		units[i] = cands[i].unit
	}
	props := sc.propsMany(units)
	// 各单元的状态、版本互不相干：同时读
	eachParallel(len(cands), 8, func(i int) {
		c := &cands[i]
		c.p = props[c.unit]
		if c.p.Load == "not-found" {
			return
		}
		c.exe = execStartPath(c.p.ExecStart)
		c.bundled = sc.isInactiveNginxPackageUnit(c.unit, c.exe, c.p)
		if !c.bundled && c.exe != "" && instVer[c.unit] == "" {
			sc.version(swRules[c.rule], c.exe)
		}
	})
	for _, c := range cands {
		p := c.p
		if c.bundled || p.Load == "not-found" || (p.PID > 0 && pids[p.PID]) {
			continue
		}
		it := proto.Software{Kind: swRules[c.rule].kind, Name: swRules[c.rule].name, State: "stopped", Via: "systemd", Unit: c.unit}
		if sc.ferryUnit(c.unit) {
			it.Manager = "Ferry"
		}
		if p.Active == "active" || p.Active == "activating" || p.Active == "reloading" {
			it.State = "running"
		}
		if p.PID > 0 {
			it.PID, it.Since = p.PID, sc.startTime(p.PID)
			it.Listen = sc.listening(p.PID)
			pids[p.PID] = true
		}
		if c.exe != "" {
			it.Path = c.exe
			if it.Version = instVer[c.unit]; it.Version == "" {
				it.Version = sc.version(swRules[c.rule], c.exe)
			}
		}
		if strings.HasPrefix(it.Path, "/www/server/") && it.Manager == "" {
			it.Manager = "宝塔面板"
		}
		rep.Items = append(rep.Items, it)
	}
}

// isInactiveNginxPackageUnit 判断系统包附带的默认服务是否已经由共享同一程序的 Ferry 实例代替。
func (sc *swScan) isInactiveNginxPackageUnit(unit, exe string, p UnitProps) bool {
	if unit != "nginx.service" || exe == "" || p.Load != "loaded" || p.Active != "inactive" || p.PID != 0 || p.Enabled != "disabled" || p.DropInPaths != "" {
		return false
	}
	if p.FragmentPath != "/usr/lib/systemd/system/nginx.service" && p.FragmentPath != "/lib/systemd/system/nginx.service" {
		return false
	}
	for _, in := range sc.instances {
		if in.Kind == "nginx" && in.Unit != "" && in.Unit != unit && in.Hosting != nil && !in.Hosting.System && in.Hosting.Binary == exe && sc.ferryUnit(in.Unit) {
			return true
		}
	}
	return false
}

// unitRule 单元名是哪种软件。
func unitRule(name string) int {
	for i, r := range swRules {
		for _, u := range r.units {
			if p, ok := strings.CutSuffix(u, "*"); ok {
				if strings.HasPrefix(name, p) {
					return i
				}
			} else if name == u {
				return i
			}
		}
	}
	return -1
}

var reExecPath = regexp.MustCompile(`path=([^ ;]+)`)

// execStartPath ExecStart 属性里的程序（{ path=/usr/bin/x ; argv[]=... }）。
func execStartPath(v string) string {
	if m := reExecPath.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	return ""
}

// propsMany 一次读一批单元的属性；没有批量实现时逐个读。
func (sc *swScan) propsMany(units []string) map[string]UnitProps {
	if sc.unitPropsMany != nil {
		return sc.unitPropsMany(units)
	}
	out := make(map[string]UnitProps, len(units))
	for _, unit := range units {
		out[unit] = sc.unitProps(unit)
	}
	return out
}

// osFamily 不写 ID_LIKE（或写得不全）的发行版属于哪一系：模板的装法按 rhel、debian 选。
var osFamily = map[string]string{
	"openeuler": "rhel", "kylin": "rhel", "anolis": "rhel", "alinux": "rhel", "tencentos": "rhel", "opencloudos": "rhel",
	"euleros": "rhel", "hce": "rhel", "uos": "rhel", "ctyunos": "rhel", "bclinux": "rhel", "nfs": "rhel", "rocky": "rhel", "almalinux": "rhel", "ol": "rhel",
	"deepin": "debian", "kali": "debian", "linuxmint": "ubuntu",
}

// addOSFamily 把发行版所属的系补进 Like：先按名字（osFamily），再按服务器上实际的包管理器
// （麒麟、统信桌面版用 apt，服务器版用 dnf：同一个 ID 两种都有，以包管理器为准）。
func addOSFamily(o *proto.OSInfo, mgr string) {
	if o == nil {
		return
	}
	has := func(f string) bool {
		if strings.EqualFold(o.ID, f) {
			return true
		}
		for _, l := range o.Like {
			if strings.EqualFold(l, f) {
				return true
			}
		}
		return false
	}
	add := func(f string) {
		if !has(f) {
			o.Like = append(o.Like, f)
		}
	}
	rhel := has("rhel") || has("centos") || has("fedora")
	deb := has("debian") || has("ubuntu")
	switch {
	case mgr == "dnf" || mgr == "yum":
		if !rhel {
			add("rhel")
		}
	case mgr == "apt-get":
		if !deb {
			add("debian")
		}
	case !rhel && !deb:
		if f := osFamily[strings.ToLower(o.ID)]; f != "" {
			add(f)
		}
	}
}

// pkgManager 服务器上的包管理器：dnf | yum | apt-get；都没有为空。
func (a *Agent) pkgManager() string {
	for _, m := range []string{"dnf", "yum", "apt-get"} {
		if _, err := a.Sys.Shell("command -v "+m, 10*time.Second); err == nil {
			return m
		}
	}
	return ""
}

// memInfoKB 读取 /proc/meminfo 中的内存总量与可用量（kB）及是否存在有效 MemAvailable 字段。
// 严格区分“解析到 0 kB（内存 100% 耗尽）”与“字段缺失”，避免 < 1 MB 截断为 0 MB 后误跳过内存告警。
func memInfoKB(file string) (totalKB, availKB int64, hasAvail bool) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, 0, false
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		n, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil || n < 0 {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			totalKB = n
		case "MemAvailable:":
			availKB = n
			hasAvail = true
		}
	}
	return totalKB, availKB, hasAvail
}

// memInfo 内存总量与可用量（MB）；读不到为 0。
func memInfo(file string) (total, avail int64) {
	totalKB, availKB, _ := memInfoKB(file)
	return totalKB / 1024, availKB / 1024
}

// osInfo /etc/os-release：选模板的装法用。
func osInfo(file string) *proto.OSInfo {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	o := &proto.OSInfo{}
	for _, l := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			o.ID = v
		case "ID_LIKE":
			o.Like = strings.Fields(v)
		case "VERSION_ID":
			o.Version = v
		case "PRETTY_NAME":
			o.Pretty = v
		}
	}
	return o
}
