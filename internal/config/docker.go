package config

import (
	"fmt"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// Docker type: docker 应用的容器镜像与运行设置。
type Docker struct {
	Build       string            `yaml:"build"`       // 本机 docker build 上下文目录（相对 ferry.yaml）
	Dockerfile  string            `yaml:"dockerfile"`  // Dockerfile 路径（默认 Dockerfile）
	Target      string            `yaml:"target"`      // 多阶段构建的 --target
	Args        map[string]string `yaml:"args"`        // --build-arg（不要放运行时密钥）
	Platform    string            `yaml:"platform"`    // 目标平台，如 linux/amd64；不写按服务器架构
	Image       string            `yaml:"image"`       // 现成镜像，或 build + transfer: registry 的推送目标
	Transfer    string            `yaml:"transfer"`    // save | registry；有 build 默认 save，仅 image 默认 registry
	Pull        string            `yaml:"pull"`        // always（默认）| missing | never
	Ports       []string          `yaml:"ports"`       // -p；未写监听 IP 时默认补 127.0.0.1
	Volumes     []string          `yaml:"volumes"`     // -v；支持 ${data}、${running}、绝对路径、命名卷
	Network     string            `yaml:"network"`     // --network（bridge | host | 自定义网络名）
	ExtraHosts  []string          `yaml:"extraHosts"`  // --add-host，如 host.docker.internal:host-gateway
	User        string            `yaml:"user"`        // 容器内运行用户（--user，如 1000:1000）
	Entrypoint  []string          `yaml:"entrypoint"`  // 覆盖镜像 ENTRYPOINT
	Command     []string          `yaml:"command"`     // 覆盖镜像 CMD 参数（位于镜像 ID 之后）
	StopTimeout *Duration         `yaml:"stopTimeout"` // docker stop -t 秒数，默认 30s
	LogMaxSize  string            `yaml:"logMaxSize"`  // json-file 单文件上限，默认 20m
	Run         []string          `yaml:"run"`         // 透传给 docker run 的额外参数（禁止与托管冲突的项）
}

// TransferOr 实际生效的传输方式：有 build 默认 save，仅 image 默认 registry。
func (d *Docker) TransferOr() string {
	if d == nil {
		return proto.DockerTransferSave
	}
	if d.Transfer != "" {
		return d.Transfer
	}
	if strings.TrimSpace(d.Build) != "" {
		return proto.DockerTransferSave
	}
	return proto.DockerTransferRegistry
}

// PullOr 镜像拉取策略（默认 always）。
func (d *Docker) PullOr() string {
	if d == nil || d.Pull == "" {
		return proto.DockerPullAlways
	}
	return d.Pull
}

// StopTimeoutSec docker stop 优雅停止秒数（默认 30）。
func (d *Docker) StopTimeoutSec() int {
	if d == nil || d.StopTimeout == nil || d.StopTimeout.Std() <= 0 {
		return 30
	}
	return int(d.StopTimeout.Std() / time.Second)
}

// LogMaxSizeOr json-file 日志驱动单文件上限（默认 20m）。
func (d *Docker) LogMaxSizeOr() string {
	if d == nil || d.LogMaxSize == "" {
		return "20m"
	}
	return d.LogMaxSize
}

// NeedsLocalDocker 是否要求本机安装并启动 Docker。
func (d *Docker) NeedsLocalDocker() bool {
	if d == nil {
		return false
	}
	return strings.TrimSpace(d.Build) != "" || d.TransferOr() == proto.DockerTransferSave
}

// Compose type: compose 应用的编排设置。
type Compose struct {
	File               StringList `yaml:"file"`            // compose 文件路径（相对 ferry.yaml），支持单个或多个
	Project            string     `yaml:"project"`         // docker compose -p 项目名，默认跟随 service.unit 去 .service
	Profiles           []string   `yaml:"profiles"`        // --profile
	Transfer           string     `yaml:"transfer"`        // 本地 build 服务的传输方式：save（默认）| registry
	Pull               string     `yaml:"pull"`            // 纯 image 服务拉取策略：always | missing（默认）| never
	StopTimeout        *Duration  `yaml:"stopTimeout"`     // docker compose down --timeout，默认 30s
	SecretsServices    []string   `yaml:"secretsServices"` // 注入应用密钥的服务名；空 = 全部服务
	OneShotServices    []string   `yaml:"oneShotServices"` // 允许 exit 0 退出的一次性初始化服务名
	CompletionServices []string   `yaml:"completionServices"`
	OptionalServices   []string   `yaml:"optionalServices"`
}

// TransferOr Compose 本地构建服务的镜像传输方式（默认 save）。
func (c *Compose) TransferOr() string {
	if c == nil || c.Transfer == "" {
		return proto.DockerTransferSave
	}
	return c.Transfer
}

// PullOr Compose 纯 image 服务的拉取策略（默认 missing）。
func (c *Compose) PullOr() string {
	if c == nil || c.Pull == "" {
		return proto.DockerPullMissing
	}
	return c.Pull
}

// StopTimeoutSec docker compose down 优雅停止秒数（默认 30）。
func (c *Compose) StopTimeoutSec() int {
	if c == nil || c.StopTimeout == nil || c.StopTimeout.Std() <= 0 {
		return 30
	}
	return int(c.StopTimeout.Std() / time.Second)
}

var (
	reDockerPlatform = regexp.MustCompile(`^linux/[a-z0-9._-]+(/[a-z0-9._-]+)?$`)
	reDockerLogSize  = regexp.MustCompile(`^\d+[kKmMgG]$`)
	reDockerVolume   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	reDockerNetwork  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*$`)
	reComposeProject = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	reComposeSvc     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	reDockerHost     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// ValidateDockerPlatform 校验展开后的 docker.platform（允许为空；非空须符合 linux/<arch>[/<variant>]）。
func ValidateDockerPlatform(p string) error {
	p = strings.TrimSpace(p)
	if p == "" {
		return nil
	}
	if !reDockerPlatform.MatchString(p) {
		return fmt.Errorf("格式无效（如 linux/amd64、linux/arm64，当前 %q）", p)
	}
	return nil
}

// NormalizeDockerPort 校验并归一化 Docker 端口映射。
// 简写 "8080:8080" 或 "${port}:8080" 自动补全为 "127.0.0.1:..."，防止默认绑 0.0.0.0 绕过防火墙。
func NormalizeDockerPort(raw string) (normalized, hostIP, hostPort string, exposed bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n\x00") {
		return "", "", "", false, fmt.Errorf("端口映射 %q 无效：不能包含空白或控制字符", raw)
	}
	base, protoSuffix, hasProto := strings.Cut(s, "/")
	if hasProto {
		protoSuffix = strings.ToLower(protoSuffix)
		if protoSuffix != "tcp" && protoSuffix != "udp" {
			return "", "", "", false, fmt.Errorf("端口映射 %q 的协议只能是 tcp 或 udp", raw)
		}
	}
	// 解析 [ip:]hostPort:containerPort（兼容 IPv6 方括号 [::1]:8080:8080）
	var cPort string
	if strings.HasPrefix(base, "[") {
		end := strings.IndexByte(base, ']')
		if end < 0 || end+1 >= len(base) || base[end+1] != ':' {
			return "", "", "", false, fmt.Errorf("端口映射 %q 的 IPv6 地址格式无效", raw)
		}
		hostIP = base[:end+1]
		ipStr := base[1:end]
		if !strings.Contains(ipStr, "${") && net.ParseIP(ipStr) == nil {
			return "", "", "", false, fmt.Errorf("端口映射 %q 的 IPv6 地址无效", raw)
		}
		rest := base[end+2:]
		hp, cp, ok := strings.Cut(rest, ":")
		if !ok || strings.Contains(cp, ":") {
			return "", "", "", false, fmt.Errorf("端口映射 %q 要写成 地址:宿主机端口:容器端口", raw)
		}
		hostPort, cPort = hp, cp
	} else {
		parts := strings.Split(base, ":")
		switch len(parts) {
		case 2:
			hostIP = "127.0.0.1"
			hostPort, cPort = parts[0], parts[1]
		case 3:
			hostIP, hostPort, cPort = parts[0], parts[1], parts[2]
			if hostIP == "" {
				hostIP = "127.0.0.1"
			} else if !strings.Contains(hostIP, "${") && hostIP != "localhost" && net.ParseIP(hostIP) == nil {
				return "", "", "", false, fmt.Errorf("端口映射 %q 的监听地址 %q 无效", raw, hostIP)
			}
		default:
			return "", "", "", false, fmt.Errorf("端口映射 %q 要写成 宿主机端口:容器端口 或 地址:宿主机端口:容器端口（如 127.0.0.1:8080:8080）", raw)
		}
	}
	if err := checkDockerPortNum(hostPort, raw, "宿主机端口"); err != nil {
		return "", "", "", false, err
	}
	if err := checkDockerPortNum(cPort, raw, "容器端口"); err != nil {
		return "", "", "", false, err
	}
	if hostIP == "localhost" {
		hostIP = "127.0.0.1"
	}
	exposed = !isDockerLoopback(hostIP)
	normalized = hostIP + ":" + hostPort + ":" + cPort
	if hasProto {
		normalized += "/" + protoSuffix
	}
	return normalized, hostIP, hostPort, exposed, nil
}

func checkDockerPortNum(p, raw, label string) error {
	if p == "" {
		return fmt.Errorf("端口映射 %q 缺少%s", raw, label)
	}
	if strings.Contains(p, "-") {
		return fmt.Errorf("端口映射 %q 不支持端口范围，请逐条写具体端口", raw)
	}
	if strings.Contains(p, "${") {
		return nil
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("端口映射 %q 的%s %q 无效（须为 1～65535）", raw, label, p)
	}
	return nil
}

func isDockerLoopback(hostIP string) bool {
	if strings.Contains(hostIP, "${") {
		return false
	}
	h := strings.Trim(hostIP, "[]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

var allowedVolumeOpts = map[string]bool{
	"ro": true, "rw": true, "z": true, "Z": true,
	"cached": true, "delegated": true, "consistent": true, "nocopy": true,
	"rprivate": true, "private": true, "rshared": true, "shared": true, "rslave": true, "slave": true,
}

// CheckDockerVolume 校验 Docker 挂载卷（source:target[:options]）。
func CheckDockerVolume(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "\r\n\x00") {
		return fmt.Errorf("挂载卷 %q 无效", raw)
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return fmt.Errorf("挂载卷 %q 要写成 宿主机路径或卷名:容器路径[:ro|rw|z|Z]", raw)
	}
	src, dst := parts[0], parts[1]
	if src == "" || dst == "" {
		return fmt.Errorf("挂载卷 %q 的来源和容器路径都不能为空", raw)
	}
	if strings.Contains(src, `\`) || strings.Contains(dst, `\`) {
		return fmt.Errorf("挂载卷 %q 请使用 / 分隔路径", raw)
	}
	for _, seg := range strings.Split(src, "/") {
		if seg == ".." {
			return fmt.Errorf("挂载卷 %q 不能包含 ..", raw)
		}
	}
	for _, seg := range strings.Split(dst, "/") {
		if seg == ".." {
			return fmt.Errorf("挂载卷 %q 的容器路径不能包含 ..", raw)
		}
	}
	if proto.IsAppSecretsPath(src) || strings.Contains(src, "/"+proto.AppSecretsFile) {
		return fmt.Errorf("挂载卷 %q 不能直接挂载 Ferry 应用密钥文件", raw)
	}
	if !strings.HasPrefix(dst, "/") && !strings.Contains(dst, "${") {
		return fmt.Errorf("挂载卷 %q 的容器路径 %q 必须是绝对路径", raw, dst)
	}
	validSrc := strings.HasPrefix(src, "/") ||
		src == "${data}" || strings.HasPrefix(src, "${data}/") ||
		src == "${shared}" || strings.HasPrefix(src, "${shared}/") ||
		src == "${running}" || strings.HasPrefix(src, "${running}/") ||
		src == "${current}" || strings.HasPrefix(src, "${current}/") ||
		src == "${logs}" || strings.HasPrefix(src, "${logs}/") ||
		strings.Contains(src, "${") ||
		reDockerVolume.MatchString(src)
	if !validSrc {
		return fmt.Errorf("挂载卷 %q 的来源 %q 必须是绝对路径、${data}/...、${running}/... 或合法命名卷名", raw, src)
	}
	if len(parts) == 3 {
		if parts[2] == "" {
			return fmt.Errorf("挂载卷 %q 的选项不能为空", raw)
		}
		for _, opt := range strings.Split(parts[2], ",") {
			if !allowedVolumeOpts[opt] {
				return fmt.Errorf("挂载卷 %q 包含不支持的选项 %q（可用：ro、rw、z、Z 等）", raw, opt)
			}
		}
	}
	return nil
}

// CheckDockerRunArgs 校验 docker.run 透传参数，禁止与 Ferry systemd 托管冲突的 flags。
func CheckDockerRunArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" || strings.ContainsAny(a, "\r\n\x00") {
			return fmt.Errorf("docker.run[%d] 不能为空或包含换行符", i)
		}
		flag, val, hasEq := strings.Cut(a, "=")
		switch flag {
		case "-d", "--detach":
			return fmt.Errorf("docker.run 不能写 %s（Ferry 由 systemd 前台托管容器）", flag)
		case "--name":
			return fmt.Errorf("docker.run 不能写 --name（容器名由 Ferry 按服务单元统一管理）")
		case "--rm":
			return fmt.Errorf("docker.run 不要写 --rm（Ferry 会自动附加 --rm 管理容器生命周期）")
		case "--restart":
			return fmt.Errorf("docker.run 不能写 --restart（请使用 service.restart 由 systemd 统一重启）")
		case "-i", "-t", "-it", "-ti", "--interactive", "--tty":
			return fmt.Errorf("docker.run 不能写 %s（systemd 服务没有交互终端）", flag)
		case "--env-file":
			return fmt.Errorf("docker.run 不能写 --env-file（请使用 service.envFile 或 service.secrets）")
		case "-l", "--label":
			lbl := val
			if !hasEq && i+1 < len(args) {
				lbl = args[i+1]
			}
			if strings.HasPrefix(lbl, "dev.ferry.") {
				return fmt.Errorf("docker.run 不能覆盖保留标签 %q", lbl)
			}
		}
		// 合并短参数，如 -dt / -di / -id
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 && !hasEq {
			if strings.ContainsAny(a[1:], "dit") {
				return fmt.Errorf("docker.run 参数 %q 不能包含 -d/-i/-t 交互或后台标志", a)
			}
		}
	}
	return nil
}

// DockerHTTPSUpstream 当 docker 应用未填 https.upstream 和 service.health 时，尝试从唯一的回环端口映射推断上游地址。
func DockerHTTPSUpstream(a *App) string {
	if a == nil || a.Type != proto.TypeDocker || a.Docker == nil || len(a.Docker.Ports) != 1 {
		return ""
	}
	_, ip, hp, exposed, err := NormalizeDockerPort(a.Docker.Ports[0])
	if err != nil || exposed || strings.Contains(hp, "${") {
		return ""
	}
	if ip == "" || ip == "127.0.0.1" {
		return "127.0.0.1:" + hp
	}
	return ip + ":" + hp
}

// checkDockerApp 校验并归一化 type: docker 应用。
func checkDockerApp(f *File, a *App, where string, units map[string]string, bad func(string, ...any)) {
	d := a.Docker
	s := &a.Service
	if d == nil {
		bad("%s：type: docker 必须填写 docker 配置块（至少包含 build 或 image）", where)
		return
	}
	if a.Compose != nil {
		bad("%s：type: docker 不能填写 compose 配置块", where)
	}
	checkContainerCommon(f, a, where, units, bad)

	if strings.TrimSpace(d.Build) == "" && strings.TrimSpace(d.Image) == "" {
		bad("%s：docker.build 和 docker.image 至少填写一个", where)
	}
	switch d.Transfer {
	case "", proto.DockerTransferSave, proto.DockerTransferRegistry:
	default:
		bad("%s：docker.transfer 只能是 save 或 registry（当前 %q）", where, d.Transfer)
	}
	if d.TransferOr() == proto.DockerTransferRegistry && strings.TrimSpace(d.Image) == "" {
		bad("%s：docker.transfer: registry 时必须填写 docker.image（指定推送或拉取的仓库镜像名）", where)
	}
	switch d.Pull {
	case "", proto.DockerPullAlways, proto.DockerPullMissing, proto.DockerPullNever:
	default:
		bad("%s：docker.pull 只能是 always、missing 或 never（当前 %q）", where, d.Pull)
	}
	if d.Build == "" && (d.Dockerfile != "" || d.Target != "" || len(d.Args) > 0) {
		bad("%s：docker.dockerfile、target、args 只在填写了 docker.build 时有效", where)
	}
	if d.Platform != "" && !strings.Contains(d.Platform, "${") && !reDockerPlatform.MatchString(d.Platform) {
		bad("%s：docker.platform 格式无效（如 linux/amd64、linux/arm64，当前 %q）", where, d.Platform)
	}
	if d.StopTimeout != nil && (d.StopTimeout.Std() < time.Second || d.StopTimeout.Std() > 10*time.Minute) {
		bad("%s：docker.stopTimeout 写 1s～10m（当前 %s）", where, d.StopTimeout.Std())
	}
	if d.LogMaxSize != "" && !reDockerLogSize.MatchString(d.LogMaxSize) {
		bad("%s：docker.logMaxSize 要写大小，如 20m、100m（当前 %q）", where, d.LogMaxSize)
	}
	if d.Network != "" && !strings.Contains(d.Network, "${") && !reDockerNetwork.MatchString(d.Network) {
		bad("%s：docker.network %q 无效", where, d.Network)
	}
	if d.User != "" && strings.ContainsAny(d.User, " \t\r\n\x00") {
		bad("%s：docker.user %q 不能包含空白或控制字符", where, d.User)
	}
	if strings.EqualFold(d.Network, "host") && len(d.Ports) > 0 {
		bad("%s：docker.network: host 时不能同时设置 docker.ports", where)
	}
	hasSlotPort := false
	for i, raw := range d.Ports {
		norm, _, hp, _, err := NormalizeDockerPort(raw)
		if err != nil {
			bad("%s：docker.ports[%d]：%v", where, i, err)
			continue
		}
		d.Ports[i] = norm
		if strings.Contains(hp, "${port}") {
			hasSlotPort = true
		} else if s.ZeroDowntime != nil && !strings.EqualFold(d.Network, "host") {
			bad("%s：开启 zeroDowntime 时 docker.ports[%d]（%s）不能绑定固定宿主机端口，请改为 ${port}（如 127.0.0.1:${port}:8080）", where, i, raw)
		}
	}
	if s.ZeroDowntime != nil && !strings.EqualFold(d.Network, "host") && !hasSlotPort {
		bad("%s：开启 zeroDowntime 时 docker.ports 必须使用 ${port} 映射槽位端口（如 127.0.0.1:${port}:8080）", where)
	}
	for i, v := range d.Volumes {
		if err := CheckDockerVolume(v); err != nil {
			bad("%s：docker.volumes[%d]：%v", where, i, err)
		}
	}
	for i, h := range d.ExtraHosts {
		host, target, ok := strings.Cut(strings.TrimSpace(h), ":")
		if !ok || host == "" || target == "" || strings.ContainsAny(h, " \t\r\n\x00") ||
			(!strings.Contains(host, "${") && !reDockerHost.MatchString(host)) ||
			(!strings.Contains(target, "${") && target != "host-gateway" && net.ParseIP(target) == nil) {
			bad("%s：docker.extraHosts[%d]（%q）要写成 主机名:IP 或 主机名:host-gateway", where, i, h)
		}
	}
	if err := CheckDockerRunArgs(d.Run); err != nil {
		bad("%s：%v", where, err)
	}
	for _, ef := range s.EnvFile {
		if strings.HasPrefix(strings.TrimSpace(ef), "-") {
			bad("%s：type: docker 的 service.envFile（%q）传给 docker run --env-file，不支持 - 前缀；文件必须存在，敏感变量请改用 service.secrets", where, ef)
		}
	}
	if _, ok := s.Env["FERRY_IMAGE"]; ok {
		bad("%s：FERRY_IMAGE 是 Ferry 保留变量名，不能写在 service.env 中", where)
	}
	for _, sec := range s.Secrets {
		if sec.Name == "FERRY_IMAGE" {
			bad("%s：FERRY_IMAGE 是 Ferry 保留变量名，不能写在 service.secrets 中", where)
		}
	}
	if a.Job != nil {
		checkJob(a, where, bad)
	} else {
		normalizeHealth(&s.Health, where, bad)
	}
	if z := s.ZeroDowntime; z != nil {
		checkZD(z, where, bad)
	}
	if a.HTTPS != nil {
		checkAppHTTPS(a, where, units, bad)
	}
}

var reComposeEnvKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func isReservedComposeBuiltinEnv(k string) bool {
	switch k {
	case "data", "shared", "running", "FERRY_DATA_DIR", "FERRY_RUNNING_DIR", "FERRY_APP_DIR":
		return true
	}
	return strings.HasPrefix(k, "FERRY_")
}

func checkComposeEnvEntry(k, v string) error {
	if !reComposeEnvKey.MatchString(k) {
		return fmt.Errorf("Compose 环境变量名无效：%q", k)
	}
	if isReservedComposeBuiltinEnv(k) {
		return fmt.Errorf("Compose 环境变量 %q 为 Ferry 内置保留变量，不允许覆盖", k)
	}
	if strings.ContainsAny(v, "\r\n\x00") {
		return fmt.Errorf("Compose 环境变量 %q 的值不能包含换行符或空字符", k)
	}
	return nil
}

// CheckComposeEnv 校验 Compose 插值环境变量的键名与值，
// 规则与 agent 侧 validateComposeEnv 保持一致：合法 POSIX 标识符、禁止覆盖 data/shared/running/FERRY_*、禁止 \r/\n/\x00。
func CheckComposeEnv(env map[string]string) error {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := checkComposeEnvEntry(k, env[k]); err != nil {
			return err
		}
	}
	return nil
}

// checkComposeApp 校验并归一化 type: compose 应用。
func checkComposeApp(f *File, a *App, where string, units map[string]string, bad func(string, ...any)) {
	c := a.Compose
	s := &a.Service
	if c == nil {
		bad("%s：type: compose 必须填写 compose 配置块", where)
		return
	}
	if a.Docker != nil {
		bad("%s：type: compose 不能填写 docker 配置块", where)
	}
	checkContainerCommon(f, a, where, units, bad)

	if len(c.File) == 0 {
		bad("%s：compose.file 不能为空（如 compose.yaml）", where)
	}
	for i, cf := range c.File {
		cf = strings.TrimSpace(cf)
		if cf == "" || strings.ContainsAny(cf, "\r\n\x00") || strings.Contains(cf, `\`) {
			bad("%s：compose.file[%d]（%q）无效（请使用 / 分隔路径）", where, i, cf)
		}
	}
	if c.Project != "" && !strings.Contains(c.Project, "${") && !reComposeProject.MatchString(c.Project) {
		bad("%s：compose.project %q 无效（小写字母、数字、_ -，且以字母或数字开头）", where, c.Project)
	}
	for i, p := range c.Profiles {
		if strings.TrimSpace(p) == "" || strings.ContainsAny(p, " \t\r\n\x00") {
			bad("%s：compose.profiles[%d] 无效", where, i)
		}
	}
	switch c.Transfer {
	case "", proto.DockerTransferSave, proto.DockerTransferRegistry:
	default:
		bad("%s：compose.transfer 只能是 save 或 registry（当前 %q）", where, c.Transfer)
	}
	switch c.Pull {
	case "", proto.DockerPullAlways, proto.DockerPullMissing, proto.DockerPullNever:
	default:
		bad("%s：compose.pull 只能是 always、missing 或 never（当前 %q）", where, c.Pull)
	}
	if c.StopTimeout != nil && (c.StopTimeout.Std() < time.Second || c.StopTimeout.Std() > 10*time.Minute) {
		bad("%s：compose.stopTimeout 写 1s～10m（当前 %s）", where, c.StopTimeout.Std())
	}
	for i, svc := range c.SecretsServices {
		if !reComposeSvc.MatchString(svc) {
			bad("%s：compose.secretsServices[%d]（%q）不是有效的服务名", where, i, svc)
		}
	}
	roles := map[string]string{}
	for _, group := range []struct {
		name     string
		services []string
	}{
		{"oneShotServices", c.OneShotServices}, {"completionServices", c.CompletionServices}, {"optionalServices", c.OptionalServices},
	} {
		for i, svc := range group.services {
			if !reComposeSvc.MatchString(svc) {
				bad("%s：compose.%s[%d]（%q）不是有效的服务名", where, group.name, i, svc)
			} else if prev := roles[svc]; prev != "" {
				bad("%s：compose.%s 与 %s 重复指定服务 %q", where, group.name, prev, svc)
			}
			roles[svc] = group.name
		}
	}
	if len(s.Env) > 0 {
		keys := make([]string, 0, len(s.Env))
		for k := range s.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if err := checkComposeEnvEntry(k, s.Env[k]); err != nil {
				bad("%s：%v", where, err)
			}
		}
	}
	if len(s.EnvFile) > 0 {
		bad("%s：type: compose 请在 compose.yaml 中写 env_file 或改用 service.secrets，不使用 service.envFile", where)
	}
	if a.Job != nil {
		bad("%s：type: compose 不支持定时任务（job）", where)
	}
	if s.ZeroDowntime != nil {
		bad("%s：type: compose 不支持不停机发布（zeroDowntime）", where)
	}
	normalizeHealth(&s.Health, where, bad)
	if a.HTTPS != nil {
		checkAppHTTPS(a, where, units, bad)
	}
}

// checkContainerCommon docker / compose 共用的基础配置与服务字段校验。
func checkContainerCommon(f *File, a *App, where string, units map[string]string, bad func(string, ...any)) {
	s := &a.Service
	lower := strings.ToLower(a.Name)

	if a.Artifact.Path != "" {
		bad("%s：type: %s 不使用 artifact.path（镜像来源请在 %s 中配置）", where, a.Type, a.Type)
	}
	if len(a.Artifact.Exclude) > 0 {
		bad("%s：type: %s 不使用 artifact.exclude（构建忽略请用 .dockerignore）", where, a.Type)
	}
	if a.Artifact.Verify != (Verify{}) {
		bad("%s：type: %s 不使用 artifact.verify", where, a.Type)
	}
	if len(a.Artifact.Keep) > 0 {
		bad("%s：type: %s 不使用 artifact.keep（持久化文件请用数据卷挂载到 ${data}）", where, a.Type)
	}
	if a.Static.Link != "" || a.Static.Reload != "" || a.Static.Port != "" || a.Static.SiteDir != "" {
		bad("%s：static 只用于 type: static", where)
	}
	if s.Java != "" || s.Runtime != nil || len(s.JvmArgs) > 0 || len(s.Args) > 0 || len(s.Exec) > 0 || s.Workdir != "" {
		bad("%s：type: %s 不使用 service.java、runtime、jvmArgs、args、exec、workdir（覆盖容器入口请用 docker.entrypoint / command）", where, a.Type)
	}

	checkAppSecrets(s, where, bad)

	if s.Unit == "" {
		s.Unit = f.Project + "-" + lower
	}
	if !strings.HasSuffix(s.Unit, ".service") {
		s.Unit += ".service"
	}
	if !reUnit.MatchString(s.Unit) {
		bad("%s：unit %q 无效", where, s.Unit)
	}
	if other, ok := units[s.Unit]; ok {
		bad("%s：unit %s 与 %s 重复", where, s.Unit, other)
	}
	units[s.Unit] = a.Name

	for j, c := range s.Conflicts {
		if !strings.HasSuffix(c, ".service") {
			c += ".service"
			s.Conflicts[j] = c
		}
		if !reUnit.MatchString(c) {
			bad("%s：conflicts 中的 %q 无效", where, c)
		}
	}
	if s.User == "root" {
		bad("%s：service.user 不能是 root（服务应以非 root 用户运行）", where)
	} else if s.User != "" && !reUser.MatchString(s.User) {
		bad("%s：user %q 无效", where, s.User)
	}
	checkServicePreflight(s.Preflight, where, bad)
	if s.ArchiveLogs != nil {
		for _, d := range *s.ArchiveLogs {
			if d == "" || d == "." || strings.HasPrefix(d, "/") || strings.Contains(d, "..") {
				bad("%s：archiveLogs 必须是 shared 下的相对目录（如 logs），当前 %q", where, d)
			}
		}
	}
	for j, c := range s.After {
		if !strings.HasSuffix(c, ".service") && !strings.Contains(c, ".") {
			c += ".service"
			s.After[j] = c
		}
		if !reUnit.MatchString(c) && !reUnitAny.MatchString(c) {
			bad("%s：after 中的 %q 无效，写服务名，如 mysqld、redis、docker", where, c)
		} else if c == s.Unit {
			bad("%s：after 不能写应用自己（%s）", where, c)
		}
	}
	checkRestart(s.Restart, where, bad)
	if d := s.AutostartDelay; d != nil {
		switch {
		case d.Std() < time.Second || d.Std() > time.Hour:
			bad("%s：service.autostartDelay 写 1s～1h（当前 %s），不写 = 开机马上启动", where, d.Std())
		case !s.AutostartOn():
			bad("%s：autostart 是 false（开机不自启）时不用写 service.autostartDelay", where)
		}
	}
}

// ContainerName Docker 容器名：默认取 unit 去掉 .service 后缀（同机多目标修改 service.unit 时自动隔离）。
func (a *App) ContainerName() string {
	return strings.TrimSuffix(a.Service.Unit, ".service")
}

// ComposeProjectName Compose 项目名：显式配置优先，否则与默认容器名一致（小写规范化）。
func (a *App) ComposeProjectName() string {
	if a.Compose != nil && a.Compose.Project != "" {
		return a.Compose.Project
	}
	base := strings.ToLower(strings.TrimSuffix(a.Service.Unit, ".service"))
	base = strings.ReplaceAll(base, ".", "-")
	base = strings.ReplaceAll(base, "@", "-")
	return strings.Trim(base, "-_")
}

// DockerBuildDir 返回 docker.build 展开前或清理后的相对路径。
func DockerDockerfilePath(buildDir, dockerfile string) string {
	if dockerfile == "" {
		return path.Join(buildDir, "Dockerfile")
	}
	if path.IsAbs(dockerfile) {
		return dockerfile
	}
	return path.Join(buildDir, dockerfile)
}
