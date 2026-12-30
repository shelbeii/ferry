package engine

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/agent"
	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/artifact"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

var reExpandedComposeProject = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func validateExpandedComposeProject(proj string) error {
	if proj == "" || strings.ContainsAny(proj, "\r\n\x00") || !reExpandedComposeProject.MatchString(proj) {
		return fmt.Errorf("%q 无效（小写字母、数字、_ -，且以字母或数字开头）", proj)
	}
	return nil
}

func validateExpandedComposeProfile(prof string) error {
	if strings.TrimSpace(prof) == "" || strings.ContainsAny(prof, " \t\r\n\x00") || strings.HasPrefix(prof, "-") {
		return fmt.Errorf("%q 无效（不能为空、包含空白/控制字符或以 - 开头）", prof)
	}
	return nil
}

func validateExpandedComposeFile(p string) error {
	if strings.TrimSpace(p) == "" || strings.ContainsAny(p, "\r\n\x00") || strings.Contains(p, `\`) {
		return fmt.Errorf("%q 无效（请使用 / 分隔路径且不能包含换行符）", p)
	}
	return nil
}

// composeSpecFromApp 展开并组装 type: compose 的 AppSpec.Compose 字段。
// 本地 compose 文件存在时一并解析服务列表、本地构建项和暴露端口；文件缺失时（如在无源码机器上查 status/logs）优雅跳过解析。
func composeSpecFromApp(f *config.File, t *config.Target, a *config.App, sc *config.Scope) (*proto.ComposeSpec, error) {
	c := a.Compose
	if c == nil {
		return nil, fmt.Errorf("%s：缺少 compose 配置", a.Name)
	}
	wrap := func(field string, err error) error { return fmt.Errorf("%s compose.%s：%w", a.Name, field, err) }

	lsc := localScope(f, t, a)
	expandedFiles := make([]string, 0, len(c.File))
	for i, raw := range c.File {
		p, err := lsc.Expand(raw)
		if err != nil {
			return nil, wrap(fmt.Sprintf("file[%d]", i), err)
		}
		if err := validateExpandedComposeFile(p); err != nil {
			return nil, wrap(fmt.Sprintf("file[%d]", i), err)
		}
		expandedFiles = append(expandedFiles, f.LocalPath(p))
	}
	bundled, err := artifact.ComposeRelPaths(f.Dir, expandedFiles)
	if err != nil {
		return nil, wrap("file", err)
	}
	relFiles := make([]string, 0, len(bundled))
	for _, bf := range bundled {
		relFiles = append(relFiles, bf.RelPath)
	}

	proj := a.ComposeProjectName()
	if c.Project != "" {
		if proj, err = sc.Expand(c.Project); err != nil {
			return nil, wrap("project", err)
		}
	}
	if err := validateExpandedComposeProject(proj); err != nil {
		return nil, wrap("project", err)
	}
	profiles, err := sc.ExpandAll(c.Profiles)
	if err != nil {
		return nil, wrap("profiles", err)
	}
	for i, prof := range profiles {
		if err := validateExpandedComposeProfile(prof); err != nil {
			return nil, wrap(fmt.Sprintf("profiles[%d]", i), err)
		}
	}
	env, err := sc.ExpandMap(a.Service.Env)
	if err != nil {
		return nil, fmt.Errorf("%s service.env：%w", a.Name, err)
	}
	if err := config.CheckComposeEnv(env); err != nil {
		return nil, fmt.Errorf("%s service.env：%w", a.Name, err)
	}

	cs := &proto.ComposeSpec{
		Project:            proj,
		Files:              relFiles,
		Profiles:           profiles,
		Transfer:           c.TransferOr(),
		Pull:               c.PullOr(),
		StopTimeoutSec:     c.StopTimeoutSec(),
		SecretsServices:    append([]string{}, c.SecretsServices...),
		OneShotServices:    append([]string{}, c.OneShotServices...),
		CompletionServices: slices.Clone(c.CompletionServices),
		OptionalServices:   slices.Clone(c.OptionalServices),
		Env:                env,
	}

	// 仅在本地文件均存在时尽力解析（支持 plan / preflight / changes）；真正 deploy 时在 prepareComposeItem 严格校验。
	extras, _ := LocalFiles(f, t, a)
	if analysis, err := artifact.AnalyzeCompose(f.Dir, expandedFiles, extras); err == nil {
		cs.AllServices = analysis.AllServices
		for _, bs := range analysis.BuildServices {
			cs.BuildServices = append(cs.BuildServices, bs.Name)
		}
		cs.ExposedPorts = analysis.ExposedPorts
	}
	return cs, nil
}

// composeUnitText 生成 type: compose 的 systemd 单元文件。
// 镜像锁定、托管标签、日志限制与密钥注入全部写入版本目录中的 .ferry-compose.yaml，单元文件本身保持稳定。
func composeUnitText(f *config.File, t *config.Target, a *config.App, sc *config.Scope, cs *proto.ComposeSpec) (string, error) {
	svc := a.Service
	wrap := func(field string, err error) error { return fmt.Errorf("%s %s：%w", a.Name, field, err) }

	if cs == nil {
		return "", fmt.Errorf("%s：缺少 compose 规格", a.Name)
	}
	if err := validateExpandedComposeProject(cs.Project); err != nil {
		return "", wrap("compose.project", err)
	}
	for i, prof := range cs.Profiles {
		if err := validateExpandedComposeProfile(prof); err != nil {
			return "", wrap(fmt.Sprintf("compose.profiles[%d]", i), err)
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

	running := sc.Builtins["running"]
	stopSec := cs.StopTimeoutSec
	if stopSec <= 0 {
		stopSec = 30
	}

	baseCmd := []string{
		"/usr/bin/env", "docker", "compose",
		"-p", cs.Project,
		"--project-directory", running,
		"--env-file", path.Join(running, proto.ComposeEnvFile),
	}
	for _, rf := range cs.Files {
		baseCmd = append(baseCmd, "-f", path.Join(running, rf))
	}
	baseCmd = append(baseCmd, "-f", path.Join(running, proto.ComposeOverrideFile))
	for _, prof := range cs.Profiles {
		baseCmd = append(baseCmd, "--profile", prof)
	}

	startCmd := append(append([]string{}, baseCmd...), "up", "--no-build", "--remove-orphans", "--no-color")
	stopCmd := append(append([]string{}, baseCmd...), "down", "--remove-orphans", "--timeout", strconv.Itoa(stopSec))

	after := []string{"network-online.target", "docker.service"}
	for _, dep := range svc.After {
		if !slices.Contains(after, dep) {
			after = append(after, dep)
		}
	}

	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("%s — 由 ferry 生成，手工修改会在下次部署时被覆盖", agent.ManagedMarker)
	hdr := fmt.Sprintf("# project=%s app=%s target=%s type=compose composeProject=%s", f.Project, a.Name, t.Name, cs.Project)
	if len(cs.OneShotServices) > 0 {
		hdr += " oneShot=" + strings.Join(cs.OneShotServices, ",")
	}
	if len(cs.CompletionServices) > 0 {
		hdr += " completion=" + strings.Join(cs.CompletionServices, ",")
	}
	if len(cs.OptionalServices) > 0 {
		hdr += " optional=" + strings.Join(cs.OptionalServices, ",")
	}
	if dly := svc.AutostartDelay; svc.AutostartOn() && dly != nil {
		hdr += fmt.Sprintf(" bootDelay=%d", int(dly.Std().Seconds()))
	} else if !svc.AutostartOn() {
		hdr += " autostart=no"
	}
	line("%s", oneLine(hdr))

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
	line("Type=simple")
	line("WorkingDirectory=%s", sdEscapePercent(running))
	for _, p := range pre {
		line("ExecStartPre=%s", oneLine(p))
	}
	line("ExecStart=%s", sdCommand(startCmd))
	line("ExecStop=-%s", sdCommand(stopCmd))
	line("Restart=%s", restart)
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
	line("")
	line("[Install]")
	line("WantedBy=multi-user.target")
	for _, l := range extra["install"] {
		line("%s", oneLine(l))
	}
	return b.String(), nil
}

// prepareComposeItem 严格校验 compose 文件与相对挂载、按目标架构构建所有含 build: 的子服务（多目标自动去重）并打包 compose bundle。
func (e *Engine) prepareComposeItem(p *targetPlan, it *item, o DeployOptions, tmp string, built map[string]*dockerImageArtifact) error {
	a := it.app
	c := a.Compose
	lsc := localScope(e.File, p.t, a)
	expandedFiles := make([]string, 0, len(c.File))
	for i, raw := range c.File {
		ex, err := lsc.Expand(raw)
		if err != nil {
			return fmt.Errorf("%s compose.file[%d]：%w", a.Name, i, err)
		}
		if err := validateExpandedComposeFile(ex); err != nil {
			return fmt.Errorf("%s compose.file[%d]：%w", a.Name, i, err)
		}
		expandedFiles = append(expandedFiles, e.File.LocalPath(ex))
	}
	analysis, err := artifact.AnalyzeCompose(e.File.Dir, expandedFiles, it.files)
	if err != nil {
		return fmt.Errorf("%s：%w", a.Name, err)
	}
	// 用最新解析结果更新 spec，确保 agent 拿到的服务列表和暴露端口准确无误。
	it.spec.Compose.AllServices = analysis.AllServices
	for _, group := range [][]string{c.CompletionServices, c.OptionalServices, c.OneShotServices} {
		for _, name := range group {
			if !slices.Contains(analysis.AllServices, name) {
				return fmt.Errorf("%s：Compose 就绪规则中的服务 %q 未定义", a.Name, name)
			}
		}
	}
	it.spec.Compose.BuildServices = nil
	for _, bs := range analysis.BuildServices {
		it.spec.Compose.BuildServices = append(it.spec.Compose.BuildServices, bs.Name)
	}
	it.spec.Compose.ExposedPorts = analysis.ExposedPorts

	dctx := e.dockerCtx()
	if len(analysis.BuildServices) > 0 {
		if err := artifact.CheckLocalDocker(dctx); err != nil {
			return err
		}
	}

	transfer := c.TransferOr()
	wantArch := artifact.DockerArch(p.s.arch)
	platform := "linux/" + wantArch
	it.composeImages = map[string]*dockerImageArtifact{}

	for _, bs := range analysis.BuildServices {
		tag := bs.Image
		if transfer == proto.DockerTransferRegistry && tag == "" {
			return fmt.Errorf("%s：compose.transfer 为 registry，服务 %s 必须在 compose 文件中设置 image: 作为推送目标", a.Name, bs.Name)
		}
		if tag == "" {
			tag = artifact.LocalBuildTag(e.File.Project, a.Name+"-"+bs.Name, wantArch)
		}
		cacheKey := dockerBuildKey(bs.ContextDir, bs.Dockerfile, bs.Target, platform, tag, transfer, bs.Args, it.buildKey, it.notBefore)
		if prev, ok := built[cacheKey]; ok {
			it.composeImages[bs.Name] = prev
			e.Rep.Info("%-12s 复用本次已构建服务镜像 %s（%s，%s）", a.Name+"/"+bs.Name, prev.Ref, prev.Arch, humanBytes(prev.Size))
			continue
		}
		if !o.SkipBuild {
			e.Rep.Step("构建 Compose 服务镜像 %s/%s（%s，%s）", a.Name, bs.Name, tag, platform)
			omit, omitPref := e.dockerBuildOmitEnv()
			err := artifact.BuildDockerImage(dctx, artifact.DockerBuildOptions{
				App:             a.Name + "-" + bs.Name,
				ContextDir:      bs.ContextDir,
				Dockerfile:      bs.Dockerfile,
				Target:          bs.Target,
				Platform:        platform,
				Tag:             tag,
				Args:            bs.Args,
				LogDir:          filepath.Join(e.ProjectDir(), "logs"),
				LockDir:         appdir.LocksDir(),
				Env:             e.buildEnv(),
				OmitEnv:         omit,
				OmitEnvPrefixes: omitPref,
				Out:             e.Rep.BuildOutput(),
				OnWait:          func(lock string) { e.Rep.Warn("另一个构建正在使用构建锁 %s，排队等待……", lock) },
			})
			if err != nil {
				return err
			}
			e.Settings.CleanBuildLogs(filepath.Join(e.ProjectDir(), "logs"))
		}
		info, err := artifact.InspectLocalDockerImage(dctx, tag, wantArch)
		if err != nil {
			return err
		}
		if err := artifact.CheckImagePlatform(info, wantArch); err != nil {
			return fmt.Errorf("%s/%s：%w", a.Name, bs.Name, err)
		}
		if transfer == proto.DockerTransferRegistry && !o.SkipBuild {
			e.Rep.Step("推送服务镜像 %s 到仓库", tag)
			if err := artifact.PushLocalDockerImage(dctx, tag, e.Rep.BuildOutput()); err != nil {
				return err
			}
		}
		art := &dockerImageArtifact{Ref: tag, ID: info.ID, SaveID: info.SaveID, Arch: info.Arch, Size: info.Size}
		built[cacheKey] = art
		it.composeImages[bs.Name] = art
		e.Rep.Info("%-12s Compose 服务镜像 %s（linux/%s，%s）", a.Name+"/"+bs.Name, tag, info.Arch, humanBytes(info.Size))
	}

	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	bundlePath := filepath.Join(tmp, a.Name+".compose.tar.gz")
	n, _, err := artifact.PackComposeBundle(analysis.Files, bundlePath)
	if err != nil {
		return fmt.Errorf("%s 打包 compose 文件失败：%w", a.Name, err)
	}
	sha, sz, err := zipx.FileSHA256(bundlePath)
	if err != nil {
		return err
	}
	it.composeBundle, it.composeBundleSHA, it.composeBundleSize = bundlePath, sha, sz
	e.Rep.Info("%-12s Compose 编排（%d 个文件，%d 个服务，%d 个本地构建）",
		a.Name, n, len(analysis.AllServices), len(analysis.BuildServices))
	return nil
}

// sortedComposeServiceNames 返回 composeImages 的有序服务名列表。
func sortedComposeServiceNames(m map[string]*dockerImageArtifact) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}
