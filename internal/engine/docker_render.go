package engine

import (
	"fmt"
	"net"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/captain/ferry/internal/agent"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
)

var (
	reExpandedDockerNetwork = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*$`)
	reExpandedDockerHost    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

func validateExpandedDockerImage(image string) error {
	if image == "" {
		return nil
	}
	if strings.ContainsAny(image, " \t\r\n\x00") || strings.HasPrefix(image, "-") {
		return fmt.Errorf("%q 不能包含空白、控制字符或以 - 开头", image)
	}
	return nil
}

func validateExpandedDockerNetwork(netName string, portCount int) error {
	if netName == "" {
		return nil
	}
	if strings.ContainsAny(netName, " \t\r\n\x00") || !reExpandedDockerNetwork.MatchString(netName) {
		return fmt.Errorf("%q 无效", netName)
	}
	if strings.EqualFold(netName, "host") && portCount > 0 {
		return fmt.Errorf("docker.network: host 时不能同时设置 docker.ports")
	}
	return nil
}

func validateExpandedDockerUser(user string) error {
	if user == "" {
		return nil
	}
	if strings.ContainsAny(user, " \t\r\n\x00") || strings.HasPrefix(user, "-") {
		return fmt.Errorf("%q 不能包含空白、控制字符或以 - 开头", user)
	}
	return nil
}

func validateExpandedDockerExtraHost(h string) error {
	if strings.ContainsAny(h, " \t\r\n\x00") {
		return fmt.Errorf("%q 要写成 主机名:IP 或 主机名:host-gateway", h)
	}
	host, target, ok := strings.Cut(h, ":")
	if !ok || host == "" || target == "" || strings.HasPrefix(host, "-") ||
		!reExpandedDockerHost.MatchString(host) ||
		(target != "host-gateway" && net.ParseIP(target) == nil) {
		return fmt.Errorf("%q 要写成 主机名:IP 或 主机名:host-gateway", h)
	}
	return nil
}

func validateExpandedDockerEnvFile(ef string) error {
	if strings.TrimSpace(ef) == "" || strings.ContainsAny(ef, "\r\n\x00") {
		return fmt.Errorf("type: docker 的 service.envFile（%q）无效", ef)
	}
	if strings.HasPrefix(strings.TrimSpace(ef), "-") {
		return fmt.Errorf("type: docker 的 service.envFile（%q）传给 docker run --env-file，不支持 - 前缀；文件必须存在，敏感变量请改用 service.secrets", ef)
	}
	return nil
}

// dockerSpecFromApp 展开并组装 type: docker 的 AppSpec.Docker 字段。
func dockerSpecFromApp(a *config.App, sc *config.Scope) (*proto.DockerSpec, error) {
	d := a.Docker
	if d == nil {
		return nil, fmt.Errorf("%s：缺少 docker 配置", a.Name)
	}
	wrap := func(field string, err error) error { return fmt.Errorf("%s docker.%s：%w", a.Name, field, err) }
	image, err := sc.Expand(d.Image)
	if err != nil {
		return nil, wrap("image", err)
	}
	if err := validateExpandedDockerImage(image); err != nil {
		return nil, wrap("image", err)
	}
	platform, err := sc.Expand(d.Platform)
	if err != nil {
		return nil, wrap("platform", err)
	}
	if strings.ContainsAny(platform, "\r\n\x00") {
		return nil, wrap("platform", fmt.Errorf("格式无效（当前 %q）", platform))
	}
	platform = strings.TrimSpace(platform)
	if err := config.ValidateDockerPlatform(platform); err != nil {
		return nil, wrap("platform", err)
	}
	netName, err := sc.Expand(d.Network)
	if err != nil {
		return nil, wrap("network", err)
	}
	if err := validateExpandedDockerNetwork(netName, len(d.Ports)); err != nil {
		return nil, wrap("network", err)
	}
	user, err := sc.Expand(d.User)
	if err != nil {
		return nil, wrap("user", err)
	}
	if err := validateExpandedDockerUser(user); err != nil {
		return nil, wrap("user", err)
	}
	extraHosts, err := sc.ExpandAll(d.ExtraHosts)
	if err != nil {
		return nil, wrap("extraHosts", err)
	}
	for i, h := range extraHosts {
		if err := validateExpandedDockerExtraHost(h); err != nil {
			return nil, wrap(fmt.Sprintf("extraHosts[%d]", i), err)
		}
	}
	envFiles, err := sc.ExpandAll(a.Service.EnvFile)
	if err != nil {
		return nil, fmt.Errorf("%s service.envFile：%w", a.Name, err)
	}
	for i, ef := range envFiles {
		if err := validateExpandedDockerEnvFile(ef); err != nil {
			return nil, fmt.Errorf("%s service.envFile[%d]：%w", a.Name, i, err)
		}
	}
	spec := &proto.DockerSpec{
		Container:      a.ContainerName(),
		Image:          image,
		Platform:       platform,
		Transfer:       d.TransferOr(),
		Pull:           d.PullOr(),
		EnvFiles:       envFiles,
		Network:        netName,
		User:           user,
		StopTimeoutSec: d.StopTimeoutSec(),
	}
	for i, raw := range d.Ports {
		p, err := sc.Expand(raw)
		if err != nil {
			return nil, wrap(fmt.Sprintf("ports[%d]", i), err)
		}
		norm, _, _, exposed, err := config.NormalizeDockerPort(p)
		if err != nil {
			return nil, wrap(fmt.Sprintf("ports[%d]", i), err)
		}
		spec.Ports = append(spec.Ports, norm)
		if exposed {
			spec.ExposeWarn = true
		}
	}
	for i, raw := range d.Volumes {
		v, err := sc.Expand(raw)
		if err != nil {
			return nil, wrap(fmt.Sprintf("volumes[%d]", i), err)
		}
		if err := config.CheckDockerVolume(v); err != nil {
			return nil, wrap(fmt.Sprintf("volumes[%d]", i), err)
		}
		spec.Volumes = append(spec.Volumes, v)
	}
	return spec, nil
}

// dockerUnitText 生成 type: docker 的 systemd 单元文件。
// 镜像 ID 不写进单元文本，而是通过 <running>/.ferry-image.env 中的 FERRY_IMAGE 注入，
// 保证同配置重新部署不触发无意义的 unitDiff / daemon-reload；
// service.env 与 service.secrets 均由 systemd 加载，docker run 仅传 -e KEY（不含值），杜绝密钥泄露到命令行或进程表。
func dockerUnitText(f *config.File, t *config.Target, a *config.App, sc *config.Scope, slot string) (string, error) {
	d := a.Docker
	svc := a.Service
	wrap := func(field string, err error) error { return fmt.Errorf("%s %s：%w", a.Name, field, err) }

	env, err := sc.ExpandMap(svc.Env)
	if err != nil {
		return "", wrap("service.env", err)
	}
	envFiles, err := sc.ExpandAll(svc.EnvFile)
	if err != nil {
		return "", wrap("service.envFile", err)
	}
	for i, ef := range envFiles {
		if err := validateExpandedDockerEnvFile(ef); err != nil {
			return "", wrap(fmt.Sprintf("service.envFile[%d]", i), err)
		}
	}
	pre, err := sc.ExpandAll(svc.ExecStartPre)
	if err != nil {
		return "", wrap("service.execStartPre", err)
	}
	extra := map[string][]string{}
	for sec, lines := range map[string][]string{"unit": svc.UnitExtra.Unit, "service": svc.UnitExtra.Service, "install": svc.UnitExtra.Install} {
		if extra[sec], err = sc.ExpandAll(lines); err != nil {
			return "", wrap("service.unitExtra."+sec, err)
		}
	}
	desc := svc.Description
	if desc == "" {
		desc = f.Project + " " + a.Name
	}
	if desc, err = sc.Expand(desc); err != nil {
		return "", wrap("service.description", err)
	}

	ports := make([]string, 0, len(d.Ports))
	for i, raw := range d.Ports {
		p, err := sc.Expand(raw)
		if err != nil {
			return "", wrap(fmt.Sprintf("docker.ports[%d]", i), err)
		}
		norm, _, _, _, err := config.NormalizeDockerPort(p)
		if err != nil {
			return "", wrap(fmt.Sprintf("docker.ports[%d]", i), err)
		}
		ports = append(ports, norm)
	}
	volumes := make([]string, 0, len(d.Volumes))
	for i, raw := range d.Volumes {
		v, err := sc.Expand(raw)
		if err != nil {
			return "", wrap(fmt.Sprintf("docker.volumes[%d]", i), err)
		}
		if err := config.CheckDockerVolume(v); err != nil {
			return "", wrap(fmt.Sprintf("docker.volumes[%d]", i), err)
		}
		volumes = append(volumes, v)
	}
	netName, err := sc.Expand(d.Network)
	if err != nil {
		return "", wrap("docker.network", err)
	}
	if err := validateExpandedDockerNetwork(netName, len(ports)); err != nil {
		return "", wrap("docker.network", err)
	}
	extraHosts, err := sc.ExpandAll(d.ExtraHosts)
	if err != nil {
		return "", wrap("docker.extraHosts", err)
	}
	for i, h := range extraHosts {
		if err := validateExpandedDockerExtraHost(h); err != nil {
			return "", wrap(fmt.Sprintf("docker.extraHosts[%d]", i), err)
		}
	}
	user, err := sc.Expand(d.User)
	if err != nil {
		return "", wrap("docker.user", err)
	}
	if err := validateExpandedDockerUser(user); err != nil {
		return "", wrap("docker.user", err)
	}
	entrypoint, err := sc.ExpandAll(d.Entrypoint)
	if err != nil {
		return "", wrap("docker.entrypoint", err)
	}
	command, err := sc.ExpandAll(d.Command)
	if err != nil {
		return "", wrap("docker.command", err)
	}
	runArgs, err := sc.ExpandAll(d.Run)
	if err != nil {
		return "", wrap("docker.run", err)
	}
	if err := config.CheckDockerRunArgs(runArgs); err != nil {
		return "", fmt.Errorf("%s：%w", a.Name, err)
	}

	ctr := a.ContainerName()
	unitName := svc.Unit
	if slot != "" {
		ctr = ctr + "-" + slot
		if slot == "b" {
			unitName = strings.TrimSuffix(svc.Unit, ".service") + "-b.service"
		}
	}

	argv := []string{
		"/usr/bin/env", "docker", "run",
		"--rm",
		"--name", ctr,
		"--label", proto.DockerLabelManaged + "=true",
		"--label", proto.DockerLabelProject + "=" + f.Project,
		"--label", proto.DockerLabelApp + "=" + a.Name,
		"--label", proto.DockerLabelTarget + "=" + t.Name,
		"--label", proto.DockerLabelUnit + "=" + unitName,
	}
	if slot != "" {
		argv = append(argv, "--label", proto.DockerLabelSlot+"="+slot)
	}
	argv = append(argv,
		"--log-driver", "json-file",
		"--log-opt", "max-size="+d.LogMaxSizeOr(),
		"--log-opt", "max-file=3",
	)
	for _, p := range ports {
		argv = append(argv, "-p", p)
	}
	for _, v := range volumes {
		argv = append(argv, "-v", v)
	}
	if netName != "" {
		argv = append(argv, "--network", netName)
	}
	for _, h := range extraHosts {
		argv = append(argv, "--add-host", h)
	}
	if user != "" {
		argv = append(argv, "--user", user)
	}
	if len(entrypoint) > 0 {
		argv = append(argv, "--entrypoint", entrypoint[0])
	}
	// 宿主机 envFile 放在 -e KEY 之前，保持 envFile < service.env < service.secrets 优先级。
	for _, ef := range envFiles {
		argv = append(argv, "--env-file", ef)
	}
	// 只传变量名不传值：由 docker CLI 从 systemd 注入的进程环境中读取并转发给容器。
	fwdSet := map[string]bool{}
	for k := range env {
		fwdSet[k] = true
	}
	for _, sec := range svc.Secrets {
		fwdSet[sec.Name] = true
	}
	fwdKeys := make([]string, 0, len(fwdSet))
	for k := range fwdSet {
		fwdKeys = append(fwdKeys, k)
	}
	sort.Strings(fwdKeys)
	for _, k := range fwdKeys {
		argv = append(argv, "-e", k)
	}
	argv = append(argv, runArgs...)
	argv = append(argv, "${FERRY_IMAGE}")
	if len(entrypoint) > 1 {
		argv = append(argv, entrypoint[1:]...)
	}
	argv = append(argv, command...)

	after := []string{"network-online.target", "docker.service"}
	for _, dep := range svc.After {
		if !slices.Contains(after, dep) {
			after = append(after, dep)
		}
	}

	stopSec := d.StopTimeoutSec()
	running := sc.Builtins["running"]

	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("%s — 由 ferry 生成，手工修改会在下次部署时被覆盖", agent.ManagedMarker)
	job := a.Job
	if job != nil {
		line("# project=%s app=%s target=%s job=yes", f.Project, a.Name, t.Name)
	} else if dly := svc.AutostartDelay; svc.AutostartOn() && dly != nil {
		line("# project=%s app=%s target=%s bootDelay=%d", f.Project, a.Name, t.Name, int(dly.Std().Seconds()))
	} else if svc.AutostartOn() {
		line("# project=%s app=%s target=%s", f.Project, a.Name, t.Name)
	} else {
		line("# project=%s app=%s target=%s autostart=no", f.Project, a.Name, t.Name)
	}
	line("[Unit]")
	line("Description=%s", oneLine(desc))
	line("After=%s", strings.Join(after, " "))
	line("Requires=docker.service")
	line("Wants=network-online.target")
	if len(svc.Conflicts) > 0 {
		line("Conflicts=%s", strings.Join(svc.Conflicts, " "))
	}
	r := svc.Restart
	restart := r.WhenOr()
	if job != nil {
		restart = config.RestartNo
	}
	if restart != config.RestartNo && r != nil && r.Max > 0 {
		line("StartLimitIntervalSec=%s", sdSeconds(r.WithinOr()))
		line("StartLimitBurst=%d", r.Max)
	} else if restart != config.RestartNo && r.DelayOr() < 2*time.Second {
		line("StartLimitIntervalSec=0")
	}
	for _, l := range extra["unit"] {
		line("%s", oneLine(l))
	}
	line("")
	line("[Service]")
	if job != nil {
		line("Type=oneshot")
	} else {
		line("Type=simple")
	}
	line("WorkingDirectory=%s", sdEscapePercent(running))
	line("EnvironmentFile=%s", sdEscapePercent(path.Join(running, proto.DockerImageEnvFile)))
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		line("Environment=%s", sdQuote(k+"="+env[k], true))
	}
	for _, p := range pre {
		line("ExecStartPre=%s", oneLine(p))
	}
	line("ExecStartPre=-/usr/bin/env docker rm -f %s", sdQuote(ctr, false))
	line("ExecStart=%s", sdCommand(argv))
	line("ExecStop=-/usr/bin/env docker stop -t %d %s", stopSec, sdQuote(ctr, false))
	line("ExecStopPost=-/usr/bin/env docker rm -f %s", sdQuote(ctr, false))
	if job != nil {
		line("TimeoutStartSec=%s", sdSeconds(job.TimeoutOr()))
	} else {
		line("Restart=%s", restart)
	}
	if restart != config.RestartNo {
		line("RestartSec=%s", sdSeconds(r.DelayOr()))
		if r != nil && r.Max > 0 {
			line("StartLimitInterval=%s", sdSeconds(r.WithinOr()))
			line("StartLimitBurst=%d", r.Max)
		} else if r.DelayOr() < 2*time.Second {
			line("StartLimitInterval=0")
		}
	}
	line("TimeoutStopSec=%d", stopSec+15)
	for _, l := range extra["service"] {
		line("%s", oneLine(l))
	}
	if len(svc.Secrets) > 0 {
		line("%s", proto.AppSecretsDirective(running))
	}
	if job != nil {
		return b.String(), nil
	}
	line("")
	line("[Install]")
	line("WantedBy=multi-user.target")
	for _, l := range extra["install"] {
		line("%s", oneLine(l))
	}
	return b.String(), nil
}
