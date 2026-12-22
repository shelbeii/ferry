package proto

import (
	"fmt"
	"strings"
)

// 容器应用类型。
const (
	TypeDocker  = "docker"  // 单容器镜像应用（systemd 前台托管 docker run）
	TypeCompose = "compose" // Docker Compose 多服务栈应用（systemd 前台托管 docker compose up）
)

// IsContainer 是否为容器类应用（docker / compose）。
func IsContainer(t string) bool { return t == TypeDocker || t == TypeCompose }

// 容器应用在版本目录及元数据目录中使用的文件名（均以 .ferry- 开头，避免与用户文件冲突）。
const (
	DockerImageEnvFile    = ".ferry-image.env"
	DockerImageMetaFile   = "image.json"
	ComposeOverrideFile   = ".ferry-compose.yaml"
	ComposeEnvFile        = ".ferry-compose.env"
	ComposeRuntimeEnvFile = ".ferry-compose-runtime.env"
)

// 容器传输与拉取模式。
const (
	DockerTransferSave     = "save"
	DockerTransferRegistry = "registry"

	DockerPullAlways  = "always"
	DockerPullMissing = "missing"
	DockerPullNever   = "never"
)

// Ferry 写入容器的统一标签键，用于端口冲突豁免、软件页过滤与运行详情识别。
const (
	DockerLabelManaged = "dev.ferry.managed"
	DockerLabelProject = "dev.ferry.project"
	DockerLabelApp     = "dev.ferry.app"
	DockerLabelTarget  = "dev.ferry.target"
	DockerLabelUnit    = "dev.ferry.unit"
	DockerLabelSlot    = "dev.ferry.slot"
)

// 容器应用版本目录保留文件名（仅对 docker / compose 校验，不污染 java / binary 的全局保留列表）。
var containerReservedFileNames = []string{
	DockerImageEnvFile,
	ComposeOverrideFile,
	ComposeEnvFile,
	ComposeRuntimeEnvFile,
}

// CheckContainerExtraFile 检查容器应用的附带文件目标路径。
func CheckContainerExtraFile(to string) error {
	if err := CheckExtraFile(to, ""); err != nil {
		return err
	}
	top, _, _ := strings.Cut(to, "/")
	for _, r := range containerReservedFileNames {
		if top == r {
			return fmt.Errorf("放到的位置 %q 不能用：%s 是 Ferry 自己用的名字", to, r)
		}
	}
	return nil
}

// DockerAnchorTag 每个版本在目标服务器 dockerd 中的专属锚定标签（防 docker image prune 误删 + 按标签精准引用计数清理）。
func DockerAnchorTag(project, app, releaseID string) string {
	return fmt.Sprintf("ferry.local/%s/%s:%s",
		dockerRepoSegment(project), dockerRepoSegment(app), dockerTagSegment(releaseID))
}

// ComposeAnchorTag Compose 中每个本地构建服务的专属锚定标签。
func ComposeAnchorTag(project, app, service, releaseID string) string {
	return fmt.Sprintf("ferry.local/%s/%s-%s:%s",
		dockerRepoSegment(project), dockerRepoSegment(app), dockerRepoSegment(service), dockerTagSegment(releaseID))
}

func dockerRepoSegment(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "._-")
	if out == "" {
		return "app"
	}
	return out
}

func dockerTagSegment(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.TrimLeft(b.String(), ".-")
	if out == "" {
		return "release"
	}
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}

// DockerSpec type: docker 应用在目标服务器上的完整描述。
type DockerSpec struct {
	Container      string   `json:"container"`                // 基础容器名（不停机发布槽位加 -a / -b）
	Image          string   `json:"image,omitempty"`          // 仓库镜像名或构建可读标签
	Platform       string   `json:"platform,omitempty"`       // 目标平台（如 linux/amd64、linux/arm64）
	Transfer       string   `json:"transfer"`                 // save | registry
	Pull           string   `json:"pull,omitempty"`           // always | missing | never
	Ports          []string `json:"ports,omitempty"`          // 已展开并归一化的端口映射（-p 参数）
	Volumes        []string `json:"volumes,omitempty"`        // 已展开的数据卷挂载（-v 参数）
	EnvFiles       []string `json:"envFiles,omitempty"`       // 宿主机 --env-file 路径
	Network        string   `json:"network,omitempty"`        // --network
	User           string   `json:"user,omitempty"`           // 容器内 --user
	StopTimeoutSec int      `json:"stopTimeoutSec,omitempty"` // docker stop -t 秒数
	ExposeWarn     bool     `json:"exposeWarn,omitempty"`     // 有非回环地址端口映射（绕过 firewalld/ufw）
}

// ComposeSpec type: compose 应用在目标服务器上的完整描述。
type ComposeSpec struct {
	Project            string            `json:"project"`                   // docker compose -p 项目名
	Files              []string          `json:"files"`                     // 版本目录内的相对 compose 文件路径
	Profiles           []string          `json:"profiles,omitempty"`        // --profile
	Transfer           string            `json:"transfer,omitempty"`        // save | registry
	Pull               string            `json:"pull,omitempty"`            // always | missing | never
	StopTimeoutSec     int               `json:"stopTimeoutSec,omitempty"`  // docker compose down --timeout
	SecretsServices    []string          `json:"secretsServices,omitempty"` // 注入应用密钥的服务名（空 = 全部）
	OneShotServices    []string          `json:"oneShotServices,omitempty"` // 允许 exit 0 的一次性初始化服务
	CompletionServices []string          `json:"completionServices,omitempty"`
	OptionalServices   []string          `json:"optionalServices,omitempty"`
	BuildServices      []string          `json:"buildServices,omitempty"` // 本机构建的服务名列表
	AllServices        []string          `json:"allServices,omitempty"`   // compose 栈中的全部服务名（供 override 注入标签/日志限制）
	ExposedPorts       []string          `json:"exposedPorts,omitempty"`  // 检测到的非回环暴露端口
	Env                map[string]string `json:"env,omitempty"`           // service.env（写入 .ferry-compose.env 供 compose 插值）
}

// DockerRelease 一次发布中单个 Docker 镜像的交付描述。
type DockerRelease struct {
	ImageID      string `json:"imageId,omitempty"`      // 期望的镜像 ID（sha256:...）
	LocalImageID string `json:"localImageId,omitempty"` // 本机构建端 docker inspect 返回的镜像 ID（兼容 containerd 镜像存储与传统 dockerd 之间的 0 字节 FastPath）
	SourceImage  string `json:"sourceImage,omitempty"`  // 构建来源或仓库镜像名
	Transfer     string `json:"transfer"`               // save | registry
	Pull         string `json:"pull,omitempty"`         // always | missing | never
	Arch         string `json:"arch,omitempty"`         // linux 目标架构（amd64 / arm64）
	Plan         string `json:"plan,omitempty"`         // 上传目录里的 docker-plan.json 文件名
	PlanSHA256   string `json:"planSha256,omitempty"`   // 计划文件 sha256
	FastPath     bool   `json:"fastPath,omitempty"`     // 目标服务器 dockerd 已有此镜像 ID，0 字节上传
	Layers       int    `json:"layers,omitempty"`       // 总层数
	ReusedLayers int    `json:"reusedLayers,omitempty"` // 复用缓存层数
	ReusedBytes  int64  `json:"reusedBytes,omitempty"`  // 复用层估算字节数
	UploadBytes  int64  `json:"uploadBytes,omitempty"`  // 本次实际上传的层+配置字节数
	ImageSize    int64  `json:"imageSize,omitempty"`    // 镜像大小
}

// ComposeRelease 一次发布中 Compose 栈的交付描述。
type ComposeRelease struct {
	Services     map[string]DockerRelease `json:"services,omitempty"`     // 本地 build 服务名 → 镜像交付信息
	Bundle       string                   `json:"bundle,omitempty"`       // compose 文件打成的 tar.gz 文件名
	BundleSHA256 string                   `json:"bundleSha256,omitempty"` // bundle sha256
	BundleSize   int64                    `json:"bundleSize,omitempty"`
}

// DockerPlan 本机写入上传目录的镜像拼装计划（供 agent 校验层并流式 docker load）。
type DockerPlan struct {
	ImageID      string            `json:"imageId"`
	SourceTag    string            `json:"sourceTag,omitempty"`
	Arch         string            `json:"arch"`
	ConfigFile   string            `json:"configFile"`   // 上传目录里的 config json 文件名
	ConfigSHA256 string            `json:"configSha256"` // config json sha256
	ConfigSize   int64             `json:"configSize"`
	ImageSize    int64             `json:"imageSize,omitempty"`
	Layers       []DockerPlanLayer `json:"layers"`
}

// DockerPlanLayer 镜像的一层（按 diffID 内容寻址，服务端统一按 gzip 缓存与流式拼装）。
type DockerPlanLayer struct {
	DiffID     string `json:"diffId"`               // 未压缩 tar 的 64 位小写 sha256（不含 sha256: 前缀）
	BlobSHA256 string `json:"blobSha256,omitempty"` // 本次新上传压缩文件的 sha256
	Size       int64  `json:"size,omitempty"`       // 压缩文件大小
	Reused     bool   `json:"reused,omitempty"`     // 复用服务器层缓存
}

// DockerPreflight 服务器端 Docker 运行环境预检结果。
type DockerPreflight struct {
	Installed      bool   `json:"installed"`
	Version        string `json:"version,omitempty"`
	DaemonOK       bool   `json:"daemonOk"`
	RootDir        string `json:"rootDir,omitempty"`
	RootFreeMB     int64  `json:"rootFreeMB"`
	ComposeVersion string `json:"composeVersion,omitempty"`
	Error          string `json:"error,omitempty"`
}

// ReleaseDockerMeta 写入 release.json 与 image.json 的镜像部署元数据。
type ReleaseDockerMeta struct {
	ImageID      string                       `json:"imageId,omitempty"`
	LocalImageID string                       `json:"localImageId,omitempty"`
	AnchorTag    string                       `json:"anchorTag,omitempty"`
	Container    string                       `json:"container,omitempty"`
	SourceImage  string                       `json:"sourceImage,omitempty"`
	Transfer     string                       `json:"transfer,omitempty"`
	Arch         string                       `json:"arch,omitempty"`
	ImageSize    int64                        `json:"imageSize,omitempty"`
	Layers       int                          `json:"layers,omitempty"`
	ReusedLayers int                          `json:"reusedLayers,omitempty"`
	ReusedBytes  int64                        `json:"reusedBytes,omitempty"`
	LayerDiffIDs []string                     `json:"layerDiffIds,omitempty"` // 供层缓存引用计数清理使用
	Services     map[string]ReleaseDockerMeta `json:"services,omitempty"`     // compose 各服务的镜像记录
}

// ComposeServiceStatus Compose 栈内单个子服务的运行状态。
type ComposeServiceStatus struct {
	Service   string   `json:"service"`
	Container string   `json:"container,omitempty"`
	State     string   `json:"state"`
	Health    string   `json:"health,omitempty"`
	ExitCode  int      `json:"exitCode,omitempty"`
	Image     string   `json:"image,omitempty"`
	Ports     []string `json:"ports,omitempty"`
}
