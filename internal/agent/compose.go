package agent

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
	"gopkg.in/yaml.v3"
)

// verifyComposeStage 校验所有 type: compose 应用的 compose 配置包 SHA256。
// （本地构建服务的镜像计划与层已在 verifyDockerStage 中统一校验并转正缓存。）
func (a *Agent) verifyComposeStage(stage string, apps []proto.AppSpec, rels map[string]proto.ReleaseSpec) error {
	var stageRoot *os.Root
	defer func() {
		if stageRoot != nil {
			_ = stageRoot.Close()
		}
	}()
	for _, s := range apps {
		r := rels[s.Name]
		if r.Compose == nil {
			continue
		}
		if !reSafe.MatchString(r.Compose.Bundle) || !zipx.IsSHA256(r.Compose.BundleSHA256) {
			return fmt.Errorf("%s：Compose 配置包信息无效", s.Name)
		}
		if stageRoot == nil {
			var err error
			stageRoot, err = safeOpenRoot(stage)
			if err != nil {
				return fmt.Errorf("%s：打开上传目录失败：%w", s.Name, err)
			}
		}
		got, _, err := hashStageRegularNoFollow(stageRoot, r.Compose.Bundle)
		if err != nil || got != r.Compose.BundleSHA256 {
			return fmt.Errorf("%s：Compose 配置包 %s 校验失败", s.Name, r.Compose.Bundle)
		}
	}
	return nil
}

var (
	composeEnvFileEscapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`)
	reComposeEnvKey       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func isReservedComposeBuiltinEnv(k string) bool {
	switch k {
	case "data", "shared", "running", "FERRY_DATA_DIR", "FERRY_RUNNING_DIR", "FERRY_APP_DIR":
		return true
	}
	return strings.HasPrefix(k, "FERRY_")
}

// validateComposeEnv 校验 Compose 插值环境变量的键名与值，防止换行注入、控制字符及覆盖 Ferry 内置路径变量。
func validateComposeEnv(env map[string]string) error {
	for k, v := range env {
		if !reComposeEnvKey.MatchString(k) {
			return fmt.Errorf("Compose 环境变量名无效：%q", k)
		}
		if isReservedComposeBuiltinEnv(k) {
			return fmt.Errorf("Compose 环境变量 %q 为 Ferry 内置保留变量，不允许覆盖", k)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("Compose 环境变量 %q 的值不能包含换行符或空字符", k)
		}
	}
	return nil
}

// composeRuntimeEnvContent 生成供 Compose env_file 使用的双引号转义 KEY="VALUE" 行。
// Docker Compose 的 env_file 默认按 dotenv 解析并展开未转义的 $VAR、去除无引号首尾空格；
// 双引号内仅转义 \、"、$（不转义反引号），可在全版本 Compose v2+ 中原样保留所有字面字符。
func composeRuntimeEnvContent(values proto.AppSecretValues) ([]byte, []string) {
	names := make([]string, 0, len(values))
	for k := range values {
		names = append(names, k)
	}
	slices.Sort(names)
	var b strings.Builder
	for _, k := range names {
		fmt.Fprintf(&b, "%s=\"%s\"\n", k, composeEnvFileEscapes.Replace(values[k]))
	}
	return []byte(b.String()), names
}

// composeInterpolationEnvContent 生成供 docker compose --env-file 使用的环境变量文件：
// 先校验键名/保留键/换行字符，再统一采用双引号 dotenv 安全序列化（转义 \、"、$），
// 防止行内 # 注释截断、首尾空格丢失、未闭合引号报错、换行注入与覆盖内置路径变量。
func composeInterpolationEnvContent(builtins, env map[string]string) ([]byte, error) {
	if err := validateComposeEnv(env); err != nil {
		return nil, err
	}
	merged := map[string]string{}
	for k, v := range env {
		merged[k] = v
	}
	for k, v := range builtins {
		if !reComposeEnvKey.MatchString(k) {
			return nil, fmt.Errorf("内置 Compose 环境变量名无效：%q", k)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return nil, fmt.Errorf("内置 Compose 环境变量 %q 包含非法字符", k)
		}
		merged[k] = v
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=\"%s\"\n", k, composeEnvFileEscapes.Replace(merged[k]))
	}
	return []byte(b.String()), nil
}

// composeOverrideYAML 渲染 .ferry-compose.yaml 覆盖文件：
// 1. 锁定所有本地构建服务的精确镜像 ID（防覆盖与支持精准回滚）
// 2. 给所有服务统一注入 dev.ferry.* 标签和有界 json-file 日志配置
// 3. 当启用 service.secrets 时向目标服务挂载 .ferry-compose-runtime.env
func composeOverrideYAML(s *proto.AppSpec, project, target string, serviceImages map[string]string, hasSecrets bool) ([]byte, error) {
	svcSet := map[string]bool{}
	for _, n := range s.Compose.AllServices {
		if n != "" {
			svcSet[n] = true
		}
	}
	for n := range serviceImages {
		if n != "" {
			svcSet[n] = true
		}
	}
	if len(s.Compose.AllServices) > 0 {
		for _, n := range s.Compose.SecretsServices {
			if n != "" && !svcSet[n] {
				return nil, fmt.Errorf("%s：compose.secretsServices 中的服务 %q 不在 Compose 文件定义的服务列表中（可用：%s）",
					s.Name, n, strings.Join(s.Compose.AllServices, "、"))
			}
		}
	} else {
		for _, n := range s.Compose.SecretsServices {
			if n != "" {
				svcSet[n] = true
			}
		}
	}
	svcNames := make([]string, 0, len(svcSet))
	for n := range svcSet {
		svcNames = append(svcNames, n)
	}
	sort.Strings(svcNames)

	type logCfg struct {
		Driver  string            `yaml:"driver"`
		Options map[string]string `yaml:"options"`
	}
	type svcOverride struct {
		Image   string            `yaml:"image,omitempty"`
		Labels  map[string]string `yaml:"labels"`
		Logging logCfg            `yaml:"logging"`
		EnvFile []string          `yaml:"env_file,omitempty"`
	}
	doc := struct {
		Services map[string]svcOverride `yaml:"services"`
	}{
		Services: make(map[string]svcOverride, len(svcNames)),
	}
	for _, svc := range svcNames {
		ov := svcOverride{
			Image: serviceImages[svc],
			Labels: map[string]string{
				proto.DockerLabelManaged: "true",
				proto.DockerLabelProject: project,
				proto.DockerLabelApp:     s.Name,
				proto.DockerLabelTarget:  target,
				proto.DockerLabelUnit:    s.Unit,
			},
			Logging: logCfg{
				Driver: "json-file",
				Options: map[string]string{
					"max-size": "20m",
					"max-file": "3",
				},
			},
		}
		if hasSecrets && (len(s.Compose.SecretsServices) == 0 || slices.Contains(s.Compose.SecretsServices, svc)) {
			ov.EnvFile = []string{proto.ComposeRuntimeEnvFile}
		}
		doc.Services[svc] = ov
	}
	var buf bytes.Buffer
	buf.WriteString("# 由 ferry 自动生成，请勿手工修改\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

// placeComposeRelease 解压 Compose 配置包、加载或拉取所有子服务镜像、写入覆盖文件与环境变量，并落盘 image.json。
func (a *Agent) placeComposeRelease(s *proto.AppSpec, rel proto.ReleaseSpec, stage, tmp, metaDir string) (*proto.ReleaseDockerMeta, error) {
	if s.Compose == nil || rel.Compose == nil {
		return nil, fmt.Errorf("%s：缺少 Compose 发布信息", s.Name)
	}
	bundleSrc := filepath.Join(stage, rel.Compose.Bundle)
	if err := extractTar(bundleSrc, tmp, func(name string, _ *tar.Header) error {
		return proto.CheckContainerExtraFile(name)
	}); err != nil {
		return nil, fmt.Errorf("解压 Compose 配置包失败：%w", err)
	}

	serviceImages := map[string]string{}
	metaServices := map[string]proto.ReleaseDockerMeta{}
	var totalImageSize int64

	svcKeys := make([]string, 0, len(rel.Compose.Services))
	for svc := range rel.Compose.Services {
		svcKeys = append(svcKeys, svc)
	}
	sort.Strings(svcKeys)

	for _, svc := range svcKeys {
		dr := rel.Compose.Services[svc]
		anchorTag := proto.ComposeAnchorTag(a.req.Project, s.Name, svc, rel.ID)
		var img dockerImageInspect
		var layerDiffIDs []string
		var err error

		switch dr.Transfer {
		case proto.DockerTransferSave:
			img, layerDiffIDs, err = a.loadDockerImageStream(s.Name+"/"+svc, stage, &dr, anchorTag)
		case proto.DockerTransferRegistry:
			ref := dr.SourceImage
			if ref == "" {
				return nil, fmt.Errorf("%s/%s：transfer: registry 缺少镜像名", s.Name, svc)
			}
			a.info(proto.EvInfo, s.Name, "拉取服务 %s 镜像 %s", svc, ref)
			if out, perr := a.Sys.Shell("docker pull "+shellQuote(ref)+" 2>&1", 10*time.Minute); perr != nil {
				return nil, fmt.Errorf("拉取 %s/%s 镜像 %s 失败：%s", s.Name, svc, ref, shortDockerErr(out, perr))
			}
			img, err = a.dockerInspectImage(ref)
		default:
			return nil, fmt.Errorf("%s/%s：未知的镜像传输方式 %q", s.Name, svc, dr.Transfer)
		}
		if err != nil {
			return nil, err
		}
		if img.OS != "" && img.OS != "linux" {
			return nil, fmt.Errorf("%s/%s 镜像系统为 %s，不是 linux", s.Name, svc, img.OS)
		}
		if out, err := a.Sys.Shell("docker tag "+shellQuote(img.ID)+" "+shellQuote(anchorTag)+" 2>&1", 30*time.Second); err != nil {
			return nil, fmt.Errorf("为服务 %s 镜像打标签 %s 失败：%s", svc, anchorTag, shortDockerErr(out, err))
		}
		serviceImages[svc] = img.ID
		sz := img.Size
		if sz == 0 {
			sz = dr.ImageSize
		}
		totalImageSize += sz
		arch := img.Arch
		if arch == "" {
			arch = dr.Arch
		}
		localID := dr.LocalImageID
		if localID == "" && dr.FastPath {
			localID = dr.ImageID
		}
		metaServices[svc] = proto.ReleaseDockerMeta{
			ImageID:      img.ID,
			LocalImageID: localID,
			AnchorTag:    anchorTag,
			SourceImage:  dr.SourceImage,
			Transfer:     dr.Transfer,
			Arch:         arch,
			ImageSize:    sz,
			Layers:       dr.Layers,
			ReusedLayers: dr.ReusedLayers,
			ReusedBytes:  dr.ReusedBytes,
			LayerDiffIDs: layerDiffIDs,
		}
	}

	// 写入 .ferry-compose.env（供 compose.yaml 插值使用，内置 ${data} / ${running} 等路径变量）
	dataSlash := filepath.ToSlash(a.sharedDir(s.Name))
	runningSlash := filepath.ToSlash(a.runningDir(s.Name))
	appSlash := filepath.ToSlash(a.appDir(s.Name))
	builtins := map[string]string{
		"data":              dataSlash,
		"shared":            dataSlash,
		"running":           runningSlash,
		"FERRY_DATA_DIR":    dataSlash,
		"FERRY_RUNNING_DIR": runningSlash,
		"FERRY_APP_DIR":     appSlash,
	}
	envBytes, err := composeInterpolationEnvContent(builtins, s.Compose.Env)
	if err != nil {
		return nil, fmt.Errorf("生成 %s 失败：%w", proto.ComposeEnvFile, err)
	}
	if err := os.WriteFile(filepath.Join(tmp, proto.ComposeEnvFile), envBytes, 0o600); err != nil {
		return nil, fmt.Errorf("写入 %s 失败：%w", proto.ComposeEnvFile, err)
	}

	// 写入 .ferry-compose-runtime.env（仅存 service.secrets，纯 KEY=VALUE，0600，不经 compose 插值）
	hasSecrets := s.Secrets != nil
	if hasSecrets {
		rtFile := filepath.Join(tmp, proto.ComposeRuntimeEnvFile)
		if lexists(rtFile) {
			return nil, fmt.Errorf("%s 是 Ferry 管理的密钥文件，发布包不能占用", proto.ComposeRuntimeEnvFile)
		}
		rtBytes, _ := composeRuntimeEnvContent(*s.Secrets)
		if err := writeAppSecrets(rtFile, rtBytes); err != nil {
			return nil, fmt.Errorf("写入 %s 失败：%w", proto.ComposeRuntimeEnvFile, err)
		}
	}

	overrideBytes, err := composeOverrideYAML(s, a.req.Project, a.req.Target, serviceImages, hasSecrets)
	if err != nil {
		return nil, fmt.Errorf("生成 %s 失败：%w", proto.ComposeOverrideFile, err)
	}
	if err := os.WriteFile(filepath.Join(tmp, proto.ComposeOverrideFile), overrideBytes, 0o644); err != nil {
		return nil, fmt.Errorf("写入 %s 失败：%w", proto.ComposeOverrideFile, err)
	}

	// 处理纯 image: 子服务的镜像拉取策略（在停旧版本之前完成网络拉取，缩小切换中断窗口）
	var pureServices []string
	for _, svc := range s.Compose.AllServices {
		if _, built := serviceImages[svc]; !built {
			pureServices = append(pureServices, svc)
		}
	}
	if len(pureServices) > 0 {
		pull := s.Compose.Pull
		if pull == "" {
			pull = proto.DockerPullMissing
		}
		switch pull {
		case proto.DockerPullAlways:
			pullServices := pureServices
			if len(s.Compose.Profiles) > 0 {
				if activeOut, aerr := a.Sys.Shell(buildComposeCommand(s.Compose, tmp)+" config --services 2>&1", 30*time.Second); aerr == nil {
					activeSet := map[string]bool{}
					for _, line := range splitLines(activeOut) {
						if name := strings.TrimSpace(line); name != "" {
							activeSet[name] = true
						}
					}
					var filtered []string
					for _, svc := range pureServices {
						if activeSet[svc] {
							filtered = append(filtered, svc)
						}
					}
					pullServices = filtered
				}
			}
			if len(pullServices) > 0 {
				cmd := buildComposeCommand(s.Compose, tmp) + " pull " + joinShellArgs(pullServices) + " 2>&1"
				a.info(proto.EvInfo, s.Name, "拉取 Compose 服务镜像（%s）", strings.Join(pullServices, "、"))
				if out, err := a.Sys.Shell(cmd, 10*time.Minute); err != nil {
					return nil, fmt.Errorf("拉取 Compose 服务镜像失败：%s", shortDockerErr(out, err))
				}
			}
		case proto.DockerPullNever:
			baseCmd := buildComposeCommand(s.Compose, tmp)
			// 隔离 stderr，避免 Compose v2.25+ 的 WARN（如废弃 version 字段提示）混入 stdout 被误当作镜像名。
			out, err := a.Sys.Shell(baseCmd+" config --images 2>/dev/null", 30*time.Second)
			if err != nil {
				if diagOut, _ := a.Sys.Shell(baseCmd+" config --images 2>&1", 15*time.Second); strings.TrimSpace(diagOut) != "" {
					out = diagOut
				}
				return nil, fmt.Errorf("读取 Compose 镜像列表失败：%s", shortDockerErr(out, err))
			}
			for _, imgRef := range splitLines(out) {
				imgRef = strings.TrimSpace(imgRef)
				if imgRef == "" {
					continue
				}
				if _, ierr := a.dockerInspectImage(imgRef); ierr != nil {
					return nil, fmt.Errorf("compose.pull 为 never，但服务器上尚未存在镜像 %s", imgRef)
				}
			}
		}
	}

	dm := &proto.ReleaseDockerMeta{
		Transfer:  s.Compose.Transfer,
		ImageSize: totalImageSize,
		Services:  metaServices,
	}
	b, _ := json.MarshalIndent(dm, "", "  ")
	if err := os.WriteFile(filepath.Join(metaDir, proto.DockerImageMetaFile), append(b, '\n'), 0o644); err != nil {
		return nil, fmt.Errorf("写入 %s 失败：%w", proto.DockerImageMetaFile, err)
	}
	// 保存与当前版本绑定的 Compose 就绪检查配置（不含环境变量与密钥），供状态检查与回滚按实装版本核对。
	chk := composeReleaseCheck{
		Project:            s.Compose.Project,
		Files:              append([]string(nil), s.Compose.Files...),
		Profiles:           append([]string(nil), s.Compose.Profiles...),
		OneShotServices:    append([]string(nil), s.Compose.OneShotServices...),
		CompletionServices: append([]string(nil), s.Compose.CompletionServices...),
		OptionalServices:   append([]string(nil), s.Compose.OptionalServices...),
		AllServices:        append([]string(nil), s.Compose.AllServices...),
	}
	if err := saveJSON0600(filepath.Join(metaDir, composeCheckFile), chk); err != nil {
		return nil, fmt.Errorf("写入 %s 失败：%w", composeCheckFile, err)
	}
	return dm, nil
}

const composeCheckFile = "compose-check.json"

type composeReleaseCheck struct {
	Project            string   `json:"project,omitempty"`
	Files              []string `json:"files,omitempty"`
	Profiles           []string `json:"profiles,omitempty"`
	OneShotServices    []string `json:"oneShotServices,omitempty"`
	CompletionServices []string `json:"completionServices,omitempty"`
	OptionalServices   []string `json:"optionalServices,omitempty"`
	AllServices        []string `json:"allServices,omitempty"`
}

func (a *Agent) installedComposeSpec(s *proto.AppSpec, id string) (*proto.ComposeSpec, error) {
	if id == "" {
		id = a.current(s.Name)
	}
	if id == "" {
		return s.Compose, nil
	}
	var chk composeReleaseCheck
	found, err := readOptionalJSON(a.verFile(s.Name, id, composeCheckFile), "Compose 检查记录", &chk)
	if err != nil {
		return nil, err
	}
	if !found {
		return s.Compose, nil
	}
	if strings.TrimSpace(chk.Project) == "" || len(chk.Files) == 0 {
		return nil, fmt.Errorf("版本 %s 的 Compose 检查记录不完整", id)
	}
	var cp proto.ComposeSpec
	if s.Compose != nil {
		cp = *s.Compose
	}
	cp.Project = chk.Project
	cp.Files = chk.Files
	cp.Profiles = chk.Profiles
	cp.OneShotServices = chk.OneShotServices
	cp.CompletionServices = chk.CompletionServices
	cp.OptionalServices = chk.OptionalServices
	if len(chk.AllServices) > 0 {
		cp.AllServices = chk.AllServices
	}
	return &cp, nil
}

func buildComposeCommand(c *proto.ComposeSpec, dir string) string {
	args := []string{
		"docker", "compose",
		"-p", c.Project,
		"--project-directory", dir,
		"--env-file", filepath.Join(dir, proto.ComposeEnvFile),
	}
	for _, rf := range c.Files {
		args = append(args, "-f", filepath.Join(dir, filepath.FromSlash(rf)))
	}
	args = append(args, "-f", filepath.Join(dir, proto.ComposeOverrideFile))
	for _, p := range c.Profiles {
		args = append(args, "--profile", p)
	}
	return joinShellArgs(args)
}

func joinShellArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " ")
}

type composePSItem struct {
	Name       string `json:"Name"`
	Service    string `json:"Service"`
	State      string `json:"State"`
	Health     string `json:"Health"`
	ExitCode   int    `json:"ExitCode"`
	Image      string `json:"Image"`
	Publishers []struct {
		URL           string `json:"URL"`
		PublishedPort int    `json:"PublishedPort"`
		TargetPort    int    `json:"TargetPort"`
		Protocol      string `json:"Protocol"`
	} `json:"Publishers"`
}

// composePS 查询指定 Compose 项目下全部容器状态，兼容 v2.21+ NDJSON 与旧版 JSON 数组。
func (a *Agent) composePS(project string) ([]proto.ComposeServiceStatus, error) {
	if strings.TrimSpace(project) == "" {
		return nil, fmt.Errorf("Compose 项目名为空")
	}
	cmd := "docker compose -p " + shellQuote(project) + " ps --all --format json 2>/dev/null"
	out, err := a.Sys.Shell(cmd, 8*time.Second)
	if err != nil {
		return nil, err
	}
	return parseComposePS(out)
}

func parseComposePS(raw string) ([]proto.ComposeServiceStatus, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	var items []composePSItem
	if strings.HasPrefix(s, "[") {
		if err := json.Unmarshal([]byte(s), &items); err != nil {
			return nil, err
		}
	} else {
		for _, line := range splitLines(s) {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var it composePSItem
			if err := json.Unmarshal([]byte(line), &it); err != nil {
				return nil, err
			}
			items = append(items, it)
		}
	}
	out := make([]proto.ComposeServiceStatus, 0, len(items))
	for _, it := range items {
		seenPort := map[string]bool{}
		var ports []string
		for _, pub := range it.Publishers {
			if pub.PublishedPort <= 0 {
				continue
			}
			host := pub.URL
			switch host {
			case "", "0.0.0.0", "::", "[::]":
				host = "*"
			}
			if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
				host = "[" + host + "]"
			}
			addr := fmt.Sprintf("%s:%d", host, pub.PublishedPort)
			if pub.Protocol != "" && !strings.EqualFold(pub.Protocol, "tcp") {
				addr += "/" + strings.ToLower(pub.Protocol)
			}
			if !seenPort[addr] {
				seenPort[addr] = true
				ports = append(ports, addr)
			}
		}
		sort.Strings(ports)
		svcName := it.Service
		if svcName == "" {
			svcName = it.Name
		}
		out = append(out, proto.ComposeServiceStatus{
			Service:   svcName,
			Container: it.Name,
			State:     strings.ToLower(strings.TrimSpace(it.State)),
			Health:    strings.ToLower(strings.TrimSpace(it.Health)),
			ExitCode:  it.ExitCode,
			Image:     it.Image,
			Ports:     ports,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].Container < out[j].Container
	})
	return out, nil
}

// 使用与 up 完全相同的覆盖、变量和 profile。输出可能含密钥，不回显也不落盘。
func (a *Agent) composeExpected(s *proto.AppSpec) (map[string]int, error) {
	out, err := a.Sys.Shell(buildComposeCommand(s.Compose, a.runningDir(s.Name))+" config --format json 2>/dev/null", 15*time.Second)
	var model struct {
		Services map[string]struct {
			Scale  *int
			Deploy struct{ Replicas *int }
		}
	}
	if err != nil || json.Unmarshal([]byte(out), &model) != nil || len(model.Services) == 0 {
		return nil, fmt.Errorf("无法读取启用的 Compose 服务与副本数，请检查 compose config --format json")
	}
	expected := map[string]int{}
	for name, svc := range model.Services {
		n := 1
		if svc.Scale != nil {
			n = *svc.Scale
		} else if svc.Deploy.Replicas != nil {
			n = *svc.Deploy.Replicas
		}
		if n < 0 {
			return nil, fmt.Errorf("服务 %s 副本数无效", name)
		}
		if n > 0 && !slices.Contains(s.Compose.OptionalServices, name) {
			expected[name] = n
		}
	}
	if len(expected) == 0 {
		return nil, fmt.Errorf("没有参与就绪检查的 Compose 服务")
	}
	return expected, nil
}

func (a *Agent) checkComposeHealth(c *proto.ComposeSpec, expected map[string]int) ([]proto.ComposeServiceStatus, bool, string) {
	svcs, err := a.composePS(c.Project)
	return a.checkComposeHealthWithPS(c, expected, svcs, err)
}

func (a *Agent) checkComposeHealthWithPS(c *proto.ComposeSpec, expected map[string]int, svcs []proto.ComposeServiceStatus, err error) ([]proto.ComposeServiceStatus, bool, string) {
	if err != nil {
		return nil, false, fmt.Sprintf("查询 Compose 容器状态失败：%v", err)
	}
	if len(svcs) == 0 {
		return nil, false, "Compose 栈中尚未启动任何容器"
	}
	counts := map[string]int{}
	for _, sv := range svcs {
		if (expected != nil && expected[sv.Service] == 0) || slices.Contains(c.OptionalServices, sv.Service) {
			continue
		}
		counts[sv.Service]++
		if slices.Contains(c.CompletionServices, sv.Service) {
			if sv.State == "exited" && sv.ExitCode == 0 {
				continue
			}
			return svcs, false, fmt.Sprintf("服务 %s 尚未成功完成（%s，退出码 %d）", sv.Service, sv.State, sv.ExitCode)
		}
		if slices.Contains(c.OneShotServices, sv.Service) {
			if sv.State == "exited" && sv.ExitCode == 0 {
				continue
			}
			if sv.State == "running" {
				continue
			}
			return svcs, false, fmt.Sprintf("初始化服务 %s 状态异常（%s，退出码 %d）", sv.Service, sv.State, sv.ExitCode)
		}
		if sv.State != "running" {
			return svcs, false, fmt.Sprintf("服务 %s 未运行（%s，退出码 %d）", sv.Service, sv.State, sv.ExitCode)
		}
		if sv.Health == "unhealthy" {
			return svcs, false, fmt.Sprintf("服务 %s 健康检查未通过（unhealthy）", sv.Service)
		}
		if sv.Health == "starting" {
			return svcs, false, fmt.Sprintf("服务 %s 健康检查启动中（starting）", sv.Service)
		}
	}
	for name, n := range expected {
		if counts[name] != n {
			return svcs, false, fmt.Sprintf("服务 %s 副本数不符（实际 %d，期望 %d）", name, counts[name], n)
		}
	}
	return svcs, true, ""
}

func composeListenAddrs(svcs []proto.ComposeServiceStatus) []string {
	seen := map[string]bool{}
	var out []string
	for _, sv := range svcs {
		for _, p := range sv.Ports {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	return out
}

// composeDiagHints Compose 启动失败时的子服务退出/健康状态提示。
func (a *Agent) composeDiagHints(s *proto.AppSpec) []string {
	if s.Type != proto.TypeCompose || s.Compose == nil {
		return nil
	}
	svcs, err := a.composePS(s.Compose.Project)
	if err != nil || len(svcs) == 0 {
		return nil
	}
	var out []string
	for _, sv := range svcs {
		if sv.State != "running" {
			if (slices.Contains(s.Compose.OneShotServices, sv.Service) || slices.Contains(s.Compose.CompletionServices, sv.Service)) && sv.State == "exited" && sv.ExitCode == 0 {
				continue
			}
			out = append(out, fmt.Sprintf("（Compose 服务 %s 状态：%s，退出码 %d）", sv.Service, sv.State, sv.ExitCode))
		} else if sv.Health == "unhealthy" {
			out = append(out, fmt.Sprintf("（Compose 服务 %s 健康检查未通过：unhealthy）", sv.Service))
		}
	}
	return out
}

// composeRuntimeDetails 填充 appinfo 中 type: compose 的运行环境字段（不读取任何密钥内容）。
func (a *Agent) composeRuntimeDetails(s *proto.AppSpec, f *infoFields, r *proto.AppInfo) {
	f.add("运行环境", "Docker Compose 栈")
	if s.Compose != nil {
		cs := s.Compose
		if installed, err := a.installedComposeSpec(s, a.current(s.Name)); err == nil && installed != nil {
			cs = installed
		}
		f.add("Compose 项目名", cs.Project)
		if len(cs.Files) > 0 {
			f.add("Compose 文件", strings.Join(cs.Files, "、"))
		}
		if len(cs.Profiles) > 0 {
			f.add("启用 Profiles", strings.Join(cs.Profiles, "、"))
		}
		if len(cs.OneShotServices) > 0 {
			f.add("允许退出的服务", strings.Join(cs.OneShotServices, "、"))
		}
		if len(cs.CompletionServices) > 0 {
			f.add("须完成的服务", strings.Join(cs.CompletionServices, "、"))
		}
		if len(cs.OptionalServices) > 0 {
			f.add("可选服务", strings.Join(cs.OptionalServices, "、"))
		}
		if len(cs.SecretsServices) > 0 {
			f.add("密钥注入服务", strings.Join(cs.SecretsServices, "、"))
		}
	}
	if cur := a.current(s.Name); cur != "" {
		if m := a.readDockerImageMeta(s.Name, cur); m != nil && len(m.Services) > 0 {
			keys := make([]string, 0, len(m.Services))
			for k := range m.Services {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var lines []string
			for _, k := range keys {
				sm := m.Services[k]
				line := fmt.Sprintf("%s：%s（%s）", k, shortDigest(sm.ImageID), sm.AnchorTag)
				if sm.Layers > 0 {
					line += fmt.Sprintf(" · 共 %d 层，复用 %d 层", sm.Layers, sm.ReusedLayers)
				}
				lines = append(lines, line)
			}
			f.add("本地构建镜像", strings.Join(lines, "\n"))
		}
	}
	if len(r.Status.ComposeServices) > 0 {
		var lines []string
		for _, sv := range r.Status.ComposeServices {
			st := sv.State
			if sv.Health != "" {
				st += "（" + sv.Health + "）"
			}
			if sv.State != "running" && sv.ExitCode != 0 {
				st += fmt.Sprintf(" 退出码 %d", sv.ExitCode)
			}
			line := fmt.Sprintf("%s · %s · %s", sv.Service, st, sv.Image)
			if len(sv.Ports) > 0 {
				line += " · " + strings.Join(sv.Ports, ", ")
			}
			lines = append(lines, line)
		}
		f.add("子服务状态", strings.Join(lines, "\n"))
	}
}

var reComposeService = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// composeServiceTail 读取 Compose 栈内指定子服务的容器日志末尾 n 行（可选按 run.Start 限定本次运行起始时间）。
func (a *Agent) composeServiceTail(s *proto.AppSpec, service string, run proto.LogRun, n int, follow bool) (proto.LogTail, error) {
	if !reComposeService.MatchString(service) {
		return proto.LogTail{}, fmt.Errorf("Compose 子服务名无效：%q", service)
	}
	if !run.Current {
		return proto.LogTail{}, fmt.Errorf("按子服务查看容器日志仅支持当前运行版本；查看历史运行日志请不指定 service")
	}
	cur := a.current(s.Name)
	runtimeSpec, err := a.installedRuntimeSpec(s, cur, nil)
	if err != nil {
		return proto.LogTail{}, err
	}
	if runtimeSpec.Type != proto.TypeCompose || runtimeSpec.Compose == nil || strings.TrimSpace(runtimeSpec.Compose.Project) == "" {
		return proto.LogTail{}, fmt.Errorf("service 参数仅支持 Docker Compose 应用")
	}
	cs := runtimeSpec.Compose
	if len(cs.AllServices) > 0 && !slices.Contains(cs.AllServices, service) {
		return proto.LogTail{}, fmt.Errorf("Compose 应用 %s 中没有子服务 %q（可用：%s）", s.Name, service, strings.Join(cs.AllServices, "、"))
	}
	cmd := fmt.Sprintf("docker compose -p %s logs --no-color --timestamps --tail %d", shellQuote(cs.Project), n)
	if !run.Start.IsZero() {
		cmd += " --since " + shellQuote(run.Start.Truncate(time.Second).UTC().Format(time.RFC3339))
	}
	cmd += " -- " + shellQuote(service) + " 2>&1"
	out, err := a.Sys.Shell(cmd, 2*time.Minute)
	if err != nil {
		return proto.LogTail{}, fmt.Errorf("读取 Compose 子服务 %s 日志失败：%s", service, shortDockerErr(out, err))
	}
	lines := splitLines(out)
	if lines == nil {
		lines = []string{}
	}
	res := proto.LogTail{
		Run:  run,
		Text: proto.LogText{File: service, Lines: lines, Truncated: len(lines) >= n},
	}
	if follow {
		res.Follow = fmt.Sprintf("docker compose -p %s logs --no-color --timestamps -f --tail 0 -- %s", shellQuote(cs.Project), shellQuote(service))
	}
	return res, nil
}

// unitComposeInfo 从 Ferry 生成的 systemd 单元头部解析 composeProject 和 oneShot（供 monitor 使用）。
func unitComposeInfo(unitPath string) (c proto.ComposeSpec) {
	b, err := os.ReadFile(unitPath)
	if err != nil {
		return c
	}
	return parseComposeUnitHeader(b)
}

func parseComposeUnitHeader(b []byte) (c proto.ComposeSpec) {
	for i, l := range strings.Split(string(b), "\n") {
		if i > 3 {
			break
		}
		if strings.HasPrefix(l, "# project=") {
			for _, kv := range strings.Fields(strings.TrimPrefix(l, "# ")) {
				if v, ok := strings.CutPrefix(kv, "composeProject="); ok {
					c.Project = v
				} else if v, ok := strings.CutPrefix(kv, "oneShot="); ok && v != "" {
					c.OneShotServices = strings.Split(v, ",")
				} else if v, ok := strings.CutPrefix(kv, "completion="); ok && v != "" {
					c.CompletionServices = strings.Split(v, ",")
				} else if v, ok := strings.CutPrefix(kv, "optional="); ok && v != "" {
					c.OptionalServices = strings.Split(v, ",")
				}
			}
		}
	}
	return c
}
