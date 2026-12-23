package engine

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/artifact"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/secret"
)

// dockerImageArtifact 本机构建或拉取完成、准备交付到目标服务器的镜像信息。
type dockerImageArtifact struct {
	Ref    string // 本机镜像引用（用于展示与计划元数据）
	ID     string // 平台特定镜像 sha256:...（用于 FastPath 对比）
	SaveID string // 顶层不可变镜像/索引 sha256:...（用于 docker save）
	Arch   string // amd64 / arm64
	Size   int64
}

func needsLocalDocker(plans []*targetPlan) bool {
	for _, p := range plans {
		for _, it := range p.items {
			if it.app.Type == proto.TypeDocker && it.app.Docker != nil && it.app.Docker.NeedsLocalDocker() {
				return true
			}
			if it.app.Type == proto.TypeCompose && it.spec.Compose != nil && len(it.spec.Compose.BuildServices) > 0 {
				return true
			}
		}
	}
	return false
}

func dockerTargetArch(a *config.App, serverArch string) string {
	if a.Docker != nil && a.Docker.Platform != "" {
		return dockerPlatformArch(a.Docker.Platform, serverArch)
	}
	return artifact.DockerArch(serverArch)
}

func dockerPlatformArch(platform, serverArch string) string {
	if platform != "" {
		if _, rest, ok := strings.Cut(platform, "/"); ok {
			arch, _, _ := strings.Cut(rest, "/")
			if arch != "" {
				return artifact.DockerArch(arch)
			}
		}
	}
	return artifact.DockerArch(serverArch)
}

func (e *Engine) dockerBuildOmitEnv() ([]string, []string) {
	omit := []string{ageIdentityEnv, "FERRY_SSH_KEY", "FERRY_SECRET_VALUE", "FERRY_NOTIFY", "FERRY_NOTIFY_SECRET"}
	for _, app := range e.File.Apps {
		for _, ref := range app.Service.Secrets {
			omit = append(omit, secret.AppEnv(app.Name, ref.Name))
		}
	}
	prefixes := []string{"FERRY_PASSWORD_", "FERRY_SSH_KEY_", "FERRY_PASSPHRASE_", "FERRY_SUDO_", "FERRY_DNS_", "FERRY_SECRET_"}
	return omit, prefixes
}

// prepareDockerItem 为一个 type: docker 应用准备镜像（本机 build/push/pull 与架构校验；多目标同架构自动去重）。
func (e *Engine) prepareDockerItem(p *targetPlan, it *item, o DeployOptions, built map[string]*dockerImageArtifact) error {
	a := it.app
	d := a.Docker
	transfer := d.TransferOr()
	sc := localScope(e.File, p.t, a)
	platformSpec := ""
	if it.spec.Docker != nil {
		platformSpec = strings.TrimSpace(it.spec.Docker.Platform)
	}
	if platformSpec == "" && strings.TrimSpace(d.Platform) != "" {
		expanded, err := sc.Expand(d.Platform)
		if err != nil {
			return fmt.Errorf("%s docker.platform：%w", a.Name, err)
		}
		platformSpec = strings.TrimSpace(expanded)
		if err := config.ValidateDockerPlatform(platformSpec); err != nil {
			return fmt.Errorf("%s docker.platform：%w", a.Name, err)
		}
	}
	wantArch := dockerPlatformArch(platformSpec, p.s.arch)
	platform := platformSpec
	if platform == "" {
		platform = "linux/" + wantArch
	}

	// 情形 1：无本机构建 + transfer: registry → 目标服务器自行拉取
	if strings.TrimSpace(d.Build) == "" && transfer == proto.DockerTransferRegistry {
		if platformSpec != "" {
			e.Rep.Info("%-12s Docker 镜像 %s（服务器拉取：%s，%s）", a.Name, it.spec.Docker.Image, it.spec.Docker.Pull, platformSpec)
		} else {
			e.Rep.Info("%-12s Docker 镜像 %s（服务器拉取：%s）", a.Name, it.spec.Docker.Image, it.spec.Docker.Pull)
		}
		return nil
	}

	// 情形 2：有本机 docker.build
	if strings.TrimSpace(d.Build) != "" {
		buildDirRel, err := sc.Expand(d.Build)
		if err != nil {
			return fmt.Errorf("%s docker.build：%w", a.Name, err)
		}
		contextDir := e.File.LocalPath(buildDirRel)
		dockerfile := ""
		if d.Dockerfile != "" {
			df, err := sc.Expand(d.Dockerfile)
			if err != nil {
				return fmt.Errorf("%s docker.dockerfile：%w", a.Name, err)
			}
			if filepath.IsAbs(df) {
				dockerfile = df
			} else {
				dockerfile = filepath.Join(contextDir, filepath.FromSlash(df))
			}
		}
		targetStage, err := sc.Expand(d.Target)
		if err != nil {
			return fmt.Errorf("%s docker.target：%w", a.Name, err)
		}
		buildArgs, err := sc.ExpandMap(d.Args)
		if err != nil {
			return fmt.Errorf("%s docker.args：%w", a.Name, err)
		}
		tag := it.spec.Docker.Image
		if tag == "" {
			tag = artifact.LocalBuildTag(e.File.Project, a.Name, wantArch)
		}
		cacheKey := dockerBuildKey(contextDir, dockerfile, targetStage, platform, tag, transfer, buildArgs, it.buildKey, it.notBefore)
		if prev, ok := built[cacheKey]; ok {
			it.dockerImage = prev
			e.Rep.Info("%-12s 复用本次已构建镜像 %s（%s，%s）", a.Name, prev.Ref, prev.Arch, humanBytes(prev.Size))
			return nil
		}
		dctx := e.dockerCtx()
		if !o.SkipBuild {
			e.Rep.Step("构建 Docker 镜像 %s（%s，%s）", a.Name, tag, platform)
			omit, omitPref := e.dockerBuildOmitEnv()
			err := artifact.BuildDockerImage(dctx, artifact.DockerBuildOptions{
				App:             a.Name,
				ContextDir:      contextDir,
				Dockerfile:      dockerfile,
				Target:          targetStage,
				Platform:        platform,
				Tag:             tag,
				Args:            buildArgs,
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
			return fmt.Errorf("%s：%w", a.Name, err)
		}
		if transfer == proto.DockerTransferRegistry && !o.SkipBuild {
			e.Rep.Step("推送镜像 %s 到仓库", tag)
			if err := artifact.PushLocalDockerImage(dctx, tag, e.Rep.BuildOutput()); err != nil {
				return err
			}
		}
		art := &dockerImageArtifact{Ref: tag, ID: info.ID, SaveID: info.SaveID, Arch: info.Arch, Size: info.Size}
		built[cacheKey] = art
		it.dockerImage = art
		e.Rep.Info("%-12s Docker 镜像 %s（linux/%s，%s）", a.Name, tag, info.Arch, humanBytes(info.Size))
		return nil
	}

	// 情形 3：仅配置 docker.image + transfer: save（本机镜像或本机按目标架构拉取后增量传输）
	dctx := e.dockerCtx()
	ref := it.spec.Docker.Image
	pull := d.PullOr()
	info, inspectErr := artifact.InspectLocalDockerImage(dctx, ref, wantArch)
	needPull := false
	switch pull {
	case proto.DockerPullAlways:
		needPull = true
	case proto.DockerPullMissing:
		needPull = inspectErr != nil || info.Arch == "" || artifact.CheckImagePlatform(info, wantArch) != nil
	case proto.DockerPullNever:
		if inspectErr != nil {
			return fmt.Errorf("%s：docker.pull 为 never，但本机不存在镜像 %s：%v", a.Name, ref, inspectErr)
		}
	}
	if needPull {
		e.Rep.Step("本机拉取镜像 %s（%s）", ref, platform)
		if err := artifact.PullLocalDockerImage(dctx, ref, platform, e.Rep.BuildOutput()); err != nil {
			return err
		}
		info, inspectErr = artifact.InspectLocalDockerImage(dctx, ref, wantArch)
		if inspectErr != nil {
			return inspectErr
		}
	}
	if err := artifact.CheckImagePlatform(info, wantArch); err != nil {
		return fmt.Errorf("%s：%w", a.Name, err)
	}
	it.dockerImage = &dockerImageArtifact{Ref: ref, ID: info.ID, SaveID: info.SaveID, Arch: info.Arch, Size: info.Size}
	e.Rep.Info("%-12s Docker 镜像 %s（linux/%s，%s）", a.Name, ref, info.Arch, humanBytes(info.Size))
	return nil
}

func dockerBuildKey(ctxDir, dockerfile, target, platform, tag, transfer string, args map[string]string, buildKey string, notBefore time.Time) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var argParts []string
	for _, k := range keys {
		argParts = append(argParts, k+"="+args[k])
	}
	var nb string
	if !notBefore.IsZero() {
		nb = strconv.FormatInt(notBefore.UnixNano(), 10)
	}
	return strings.Join([]string{ctxDir, dockerfile, target, platform, tag, transfer, strings.Join(argParts, "\x00"), buildKey, nb}, "\x01")
}

func shortDockerDigest(d string) string {
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) > 12 {
		return "sha256:" + d[:12]
	}
	return d
}
