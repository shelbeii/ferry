package artifact

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/captain/ferry/internal/build"
	"github.com/captain/ferry/internal/flock"
	"github.com/captain/ferry/internal/logmask"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/zipx"
)

type dockerEnvKey struct{}

// WithDockerEnv 把额外的构建环境变量（如设置里的 Build.Path / Build.Env）绑定到 ctx，
// 使本机所有 docker 子命令（check / buildx / build / inspect / save / pull / push）统一按合并后的 PATH 查找并执行 docker。
func WithDockerEnv(ctx context.Context, env []string) context.Context {
	if ctx == nil || len(env) == 0 {
		return ctx
	}
	prev := dockerEnvFromContext(ctx)
	combined := make([]string, 0, len(prev)+len(env))
	combined = append(combined, prev...)
	combined = append(combined, env...)
	return context.WithValue(ctx, dockerEnvKey{}, combined)
}

func dockerEnvFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(dockerEnvKey{}).([]string)
	return v
}

// ResolveDockerBin 按合并后的 PATH（含 Settings.Build.Path 与 macOS 常见 Docker 目录）定位本机 docker 可执行文件。
func ResolveDockerBin(ctx context.Context, extraEnv ...string) (string, []string, error) {
	build.WaitHydrateEnv()
	merged := mergeDockerEnv(os.Environ(), dockerEnvFromContext(ctx), extraEnv)
	bin, err := lookPathInEnv(merged, "docker")
	if err != nil {
		return "", merged, errors.New("本机未找到 docker 命令：构建镜像或使用 docker.transfer: save 需要在本机安装并启动 Docker")
	}
	return bin, merged, nil
}

func dockerCommand(ctx context.Context, extraEnv []string, args ...string) (*exec.Cmd, error) {
	bin, env, err := ResolveDockerBin(ctx, extraEnv...)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	return cmd, nil
}

func mergeDockerEnv(base []string, layers ...[]string) []string {
	return mergeDockerEnvForOS(runtime.GOOS, string(os.PathListSeparator), base, layers...)
}

func mergeDockerEnvForOS(goos, sep string, base []string, layers ...[]string) []string {
	caseInsensitive := goos == "windows"
	normKey := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}
	order := make([]string, 0, len(base))
	idx := make(map[string]int, len(base))
	out := make([]string, 0, len(base))
	apply := func(kv string) {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return
		}
		nk := normKey(k)
		if pos, exists := idx[nk]; exists {
			out[pos] = kv
		} else {
			idx[nk] = len(out)
			order = append(order, nk)
			out = append(out, kv)
		}
	}
	for _, kv := range base {
		apply(kv)
	}
	for _, layer := range layers {
		for _, kv := range layer {
			apply(kv)
		}
	}
	if goos == "darwin" {
		home, _ := os.UserHomeDir()
		fallbacks := build.ExistingDirs(build.DarwinFallbackDirs(home))
		if len(fallbacks) > 0 {
			cur := ""
			if pos, ok := idx["PATH"]; ok {
				_, cur, _ = strings.Cut(out[pos], "=")
			}
			mergedPath := build.MergePathList(sep, cur, strings.Join(fallbacks, sep))
			apply("PATH=" + mergedPath)
		}
	}
	_ = order
	return out
}

func envValue(env []string, key, goos string) string {
	caseInsensitive := goos == "windows"
	val := ""
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if (caseInsensitive && strings.EqualFold(k, key)) || (!caseInsensitive && k == key) {
			val = v
		}
	}
	return val
}

func lookPathInEnv(env []string, name string) (string, error) {
	return lookPathInEnvForOS(env, name, runtime.GOOS, string(os.PathListSeparator))
}

func lookPathInEnvForOS(env []string, name, goos, sep string) (string, error) {
	pathVal := envValue(env, "PATH", goos)
	if pathVal == "" {
		return exec.LookPath(name)
	}
	var exts []string
	if goos == "windows" {
		rawExt := envValue(env, "PATHEXT", goos)
		if rawExt == "" {
			rawExt = ".COM;.EXE;.BAT;.CMD"
		}
		for _, e := range strings.Split(rawExt, sep) {
			e = strings.TrimSpace(e)
			if e != "" {
				if e[0] != '.' {
					e = "." + e
				}
				exts = append(exts, strings.ToLower(e))
			}
		}
	}
	for _, dir := range strings.Split(pathVal, sep) {
		dir = strings.Trim(strings.TrimSpace(dir), `"`)
		if dir == "" {
			continue
		}
		if goos == "windows" {
			base := filepath.Join(dir, name)
			if isExecFile(base, goos) {
				return base, nil
			}
			for _, ext := range exts {
				cand := base + ext
				if isExecFile(cand, goos) {
					return cand, nil
				}
			}
		} else {
			cand := filepath.Join(dir, name)
			if isExecFile(cand, goos) {
				return cand, nil
			}
		}
	}
	return "", exec.ErrNotFound
}

func isExecFile(path, goos string) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return false
	}
	if goos == "windows" {
		return true
	}
	return fi.Mode().Perm()&0o111 != 0
}

// DockerArch 将服务器/Go 架构名归一化为 Docker 平台架构名。
func DockerArch(arch string) string {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "armv7l", "arm":
		return "arm"
	default:
		return strings.ToLower(strings.TrimSpace(arch))
	}
}

// CheckLocalDocker 检查本机是否已安装并启动 Docker 引擎。
func CheckLocalDocker(ctx context.Context) error {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd, err := dockerCommand(c, nil, "info", "--format", "{{.ServerVersion}}")
	if err != nil {
		return err
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("本机 Docker 守护进程未运行或无法连接：%s", msg)
	}
	return nil
}

// HasBuildx 检查本机是否支持 docker buildx。
func HasBuildx(ctx context.Context) bool {
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd, err := dockerCommand(c, nil, "buildx", "version")
	if err != nil {
		return false
	}
	return cmd.Run() == nil
}

// DockerBuildOptions 本机 docker build 参数。
type DockerBuildOptions struct {
	App             string
	ContextDir      string
	Dockerfile      string // 可选，绝对路径或相对 ContextDir
	Target          string
	Platform        string // 如 linux/amd64
	Tag             string
	Args            map[string]string
	LogDir          string
	LockDir         string
	Env             []string
	OmitEnv         []string
	OmitEnvPrefixes []string
	Out             io.Writer
	OnWait          func(lock string)
}

func dockerBuildLockName(contextDir string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(contextDir)))
	return "docker-" + hex.EncodeToString(sum[:8])
}

func redactDockerBuildArgs(args []string) []string {
	out := make([]string, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--build-arg" && i+1 < len(args) {
			out[i] = args[i]
			i++
			if k, _, ok := strings.Cut(args[i], "="); ok {
				out[i] = k + "=******"
			} else {
				out[i] = args[i]
			}
			continue
		}
		if rest, ok := strings.CutPrefix(args[i], "--build-arg="); ok {
			if k, _, hasEq := strings.Cut(rest, "="); hasEq {
				out[i] = "--build-arg=" + k + "=******"
			} else {
				out[i] = args[i]
			}
			continue
		}
		out[i] = args[i]
	}
	return out
}

// BuildDockerImage 在本机执行 docker build（优先 buildx --load 保证跨架构与产物可被 docker save 读取）。
func BuildDockerImage(ctx context.Context, opts DockerBuildOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if st, err := os.Stat(opts.ContextDir); err != nil || !st.IsDir() {
		return fmt.Errorf("构建上下文目录 %s 不存在", opts.ContextDir)
	}
	if opts.LockDir != "" {
		lockName := dockerBuildLockName(opts.ContextDir)
		unlock, err := flock.LockContext(ctx, filepath.Join(opts.LockDir, lockName+".lock"), time.Hour, func() {
			if opts.OnWait != nil {
				opts.OnWait(lockName)
			}
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("获取 Docker 构建锁失败：%w", err)
		}
		defer unlock()
	}

	var args []string
	if HasBuildx(WithDockerEnv(ctx, opts.Env)) {
		args = append(args, "buildx", "build", "--load")
	} else {
		args = append(args, "build")
	}
	if opts.Platform != "" {
		args = append(args, "--platform", opts.Platform)
	}
	if opts.Dockerfile != "" {
		args = append(args, "-f", opts.Dockerfile)
	}
	if opts.Target != "" {
		args = append(args, "--target", opts.Target)
	}
	argKeys := make([]string, 0, len(opts.Args))
	for k := range opts.Args {
		argKeys = append(argKeys, k)
	}
	sort.Strings(argKeys)
	var maskCmdParts []string
	for _, k := range argKeys {
		kv := k + "=" + opts.Args[k]
		args = append(args, "--build-arg", kv)
		maskCmdParts = append(maskCmdParts, kv)
	}
	args = append(args, "-t", opts.Tag, opts.ContextDir)

	cmd, err := dockerCommand(ctx, opts.Env, args...)
	if err != nil {
		return err
	}
	maskCmd := ""
	if len(maskCmdParts) > 0 {
		// 使用 \x00 前缀避免将非敏感参数行误当作完整命令替换为 [命令已隐藏]，同时让 logmask 捕获 URL 凭据与键值密文。
		maskCmd = "\x00" + strings.Join(maskCmdParts, "\n")
	}
	// 在 filterEnv 剔除 Ferry 专用环境变量之前构建脱敏器，避免经参数展开的密文绕过脱敏。
	mask := logmask.New(maskCmd, cmd.Env, opts.Args)
	cmd.Dir = opts.ContextDir
	cmd.Env = filterEnv(cmd.Env, opts.OmitEnv, opts.OmitEnvPrefixes)

	var logFile *os.File
	logPath := ""
	if opts.LogDir != "" {
		if err := os.MkdirAll(opts.LogDir, 0o755); err == nil {
			safeApp := strings.Map(func(r rune) rune {
				if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
					return r
				}
				return '_'
			}, opts.App)
			logPath = filepath.Join(opts.LogDir, fmt.Sprintf("build-%s-docker-%s.log", time.Now().Format("20060102-150405"), safeApp))
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600); err == nil {
				logFile = f
				defer logFile.Close()
				loggedCmd := "docker " + strings.Join(redactDockerBuildArgs(args), " ")
				fmt.Fprintf(logFile, "# %s\n# 上下文：%s\n# 命令：%s\n\n",
					time.Now().Format(time.RFC3339),
					mask.Text(opts.ContextDir),
					mask.Text(loggedCmd),
				)
			}
		}
	}

	return runStreamCommand(ctx, cmd, logFile, opts.Out, logPath, "docker build", mask)
}

// PushLocalDockerImage 推送本机镜像到仓库。
func PushLocalDockerImage(ctx context.Context, imageRef string, out io.Writer) error {
	cmd, err := dockerCommand(ctx, nil, "push", imageRef)
	if err != nil {
		return err
	}
	return runStreamCommand(ctx, cmd, nil, out, "", "docker push "+imageRef, logmask.New("", cmd.Env))
}

// PullLocalDockerImage 在本机按目标平台拉取镜像（用于仅配置 docker.image 且 transfer: save）。
func PullLocalDockerImage(ctx context.Context, imageRef, platform string, out io.Writer) error {
	args := []string{"pull"}
	if platform != "" {
		args = append(args, "--platform", platform)
	}
	args = append(args, imageRef)
	cmd, err := dockerCommand(ctx, nil, args...)
	if err != nil {
		return err
	}
	return runStreamCommand(ctx, cmd, nil, out, "", "docker pull "+imageRef, logmask.New("", cmd.Env))
}

func filterEnv(env, omit, omitPrefixes []string) []string {
	if len(omit) == 0 && len(omitPrefixes) == 0 {
		return env
	}
	omitUpper := make([]string, len(omit))
	for i, k := range omit {
		omitUpper[i] = strings.ToUpper(k)
	}
	prefUpper := make([]string, len(omitPrefixes))
	for i, p := range omitPrefixes {
		prefUpper[i] = strings.ToUpper(p)
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		uk := strings.ToUpper(key)
		if slices.Contains(omitUpper, uk) || slices.ContainsFunc(prefUpper, func(p string) bool { return strings.HasPrefix(uk, p) }) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func runStreamCommand(ctx context.Context, cmd *exec.Cmd, logFile *os.File, out io.Writer, logPath, label string, mask *logmask.Mask) error {
	if mask == nil {
		mask = logmask.New("", nil)
	}
	filter := mask.Lines()
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	var tail []string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer safe.Recover(label, nil)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 4<<20)
		for sc.Scan() {
			line := filter(sc.Text())
			if logFile != nil {
				fmt.Fprintln(logFile, line)
			}
			tail = append(tail, line)
			if len(tail) > 25 {
				tail = tail[1:]
			}
			if out != nil {
				fmt.Fprintln(out, line)
			}
		}
		io.Copy(io.Discard, pr)
	}()
	err := cmd.Start()
	if err == nil {
		err = cmd.Wait()
	}
	pw.Close()
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		maskedErr := mask.Error(err)
		hint := ""
		if len(tail) > 0 {
			hint = "\n" + strings.Join(tail[max(0, len(tail)-8):], "\n")
		}
		if logPath != "" {
			return fmt.Errorf("%s 失败：%v（日志：%s）%s", label, maskedErr, logPath, hint)
		}
		return fmt.Errorf("%s 失败：%v%s", label, maskedErr, hint)
	}
	return nil
}

// LocalDockerImageInfo 本机 docker image inspect 结果。
type LocalDockerImageInfo struct {
	ID     string // 平台特定镜像 ID（用于本机与远端 FastPath 对比）
	SaveID string // 顶层镜像/索引不可变 ID（用于 docker save；Docker 28+ containerd 存储下与 --platform 子 manifest ID 不同）
	Size   int64
	Arch   string
	OS     string
}

// InspectLocalDockerImage 读取本机镜像的 ID、大小、架构和操作系统。
// 若给出 wantArch 且本机 Docker 支持 --platform（Docker 28+ containerd 存储），优先按目标平台查询。
func InspectLocalDockerImage(ctx context.Context, imageRef string, wantArch ...string) (*LocalDockerImageInfo, error) {
	c, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	const format = "{{.Id}}\t{{.Size}}\t{{.Architecture}}\t{{.Os}}"
	var out []byte
	var err error
	arch := ""
	if len(wantArch) > 0 {
		arch = DockerArch(wantArch[0])
	}
	runInspect := func(args ...string) ([]byte, error) {
		cmd, err := dockerCommand(c, nil, args...)
		if err != nil {
			return nil, err
		}
		return cmd.CombinedOutput()
	}
	usedPlatform := false
	if arch != "" {
		out, err = runInspect("image", "inspect", "--platform", "linux/"+arch, "--format", format, imageRef)
		if err != nil && strings.Contains(strings.ToLower(string(out)), "unknown flag") {
			out, err = runInspect("image", "inspect", "--format", format, imageRef)
		} else if err == nil {
			usedPlatform = true
		}
	} else {
		out, err = runInspect("image", "inspect", "--format", format, imageRef)
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("检查本机镜像 %s 失败：%s", imageRef, msg)
	}
	line := strings.TrimSpace(string(out))
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	parts := strings.Split(line, "\t")
	if len(parts) < 1 || parts[0] == "" {
		return nil, fmt.Errorf("无法解析本机镜像 %s 的元数据", imageRef)
	}
	info := &LocalDockerImageInfo{ID: strings.TrimSpace(parts[0])}
	info.SaveID = info.ID
	if len(parts) >= 2 {
		info.Size, _ = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	}
	if len(parts) >= 3 {
		info.Arch = DockerArch(parts[2])
	}
	if len(parts) >= 4 {
		info.OS = strings.ToLower(strings.TrimSpace(parts[3]))
	}
	if usedPlatform {
		if topOut, topErr := runInspect("image", "inspect", "--format", "{{.Id}}", imageRef); topErr == nil {
			topLine := strings.TrimSpace(string(topOut))
			if i := strings.IndexByte(topLine, '\n'); i >= 0 {
				topLine = strings.TrimSpace(topLine[:i])
			}
			if topLine != "" {
				info.SaveID = topLine
			}
		}
	}
	return info, nil
}

// CheckImagePlatform 校验镜像操作系统为 linux 且架构匹配目标服务器。
func CheckImagePlatform(info *LocalDockerImageInfo, wantArch string) error {
	if info == nil {
		return errors.New("缺少镜像元数据")
	}
	if info.OS != "" && info.OS != "linux" {
		return fmt.Errorf("镜像操作系统为 %s，不是 linux", info.OS)
	}
	want := DockerArch(wantArch)
	if want != "" && info.Arch != "" && info.Arch != want {
		return fmt.Errorf("镜像架构为 linux/%s，与目标服务器（linux/%s）不匹配；请在配置中设置 docker.platform: linux/%s 或使用对应架构镜像", info.Arch, want, want)
	}
	return nil
}

// DockerSplitResult 镜像按层拆分结果。
type DockerSplitResult struct {
	Plan            proto.DockerPlan
	PlanPath        string // 本机 docker-plan.json 路径
	PlanFile        string // 上传目录内的计划文件名
	PlanSHA256      string
	PlanSize        int64
	ConfigPath      string // 本机 config json 路径
	ConfigFile      string // 上传目录内的 config 文件名
	ReusedLayers    int
	ReusedBytes     int64
	UploadBytes     int64 // 本次需上传的新层 + config + plan 字节数
	NewLayerDiffIDs []string
}

// SaveDockerImageTar 从本机 dockerd 导出镜像到指定 tar 文件（兼容多架构 --platform 回退）。
func SaveDockerImageTar(ctx context.Context, imageRef, targetArch, outTar string) error {
	if err := os.MkdirAll(filepath.Dir(outTar), 0o755); err != nil {
		return err
	}
	// Docker 28+ containerd 存储下，多架构索引镜像需传 --platform 仅导出目标架构；旧版 CLI 不支持该参数时自动回退。
	runSave := func(withPlatform bool) error {
		args := []string{"save"}
		if withPlatform && targetArch != "" {
			args = append(args, "--platform", "linux/"+DockerArch(targetArch))
		}
		args = append(args, "-o", outTar, imageRef)
		cmd, err := dockerCommand(ctx, nil, args...)
		if err != nil {
			return err
		}
		var errBuf bytes.Buffer
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			msg := strings.TrimSpace(errBuf.String())
			if msg == "" {
				msg = err.Error()
			}
			return errors.New(msg)
		}
		return nil
	}
	if err := runSave(targetArch != ""); err != nil {
		if targetArch != "" && strings.Contains(strings.ToLower(err.Error()), "unknown flag") {
			if err2 := runSave(false); err2 != nil {
				return fmt.Errorf("docker save %s 失败：%s", imageRef, err2.Error())
			}
		} else {
			return fmt.Errorf("docker save %s 失败：%s", imageRef, err.Error())
		}
	}
	return nil
}

// ExportAndSplitDockerImage 从本机 dockerd 导出镜像 tar 并按 diffID 增量拆分，仅提取服务器没有的层。
func ExportAndSplitDockerImage(ctx context.Context, imageRef, targetArch string, haveDiffIDs map[string]bool, outDir, layerDir, prefix string, full bool) (*DockerSplitResult, error) {
	return ExportAndSplitDockerImageAs(ctx, imageRef, imageRef, targetArch, haveDiffIDs, outDir, layerDir, prefix, full)
}

// ExportAndSplitDockerImageAs 从本机 dockerd 按 saveRef（推荐不可变 ImageID）导出并拆分镜像，同时将 sourceTag 记录为计划来源标签。
func ExportAndSplitDockerImageAs(ctx context.Context, saveRef, sourceTag, targetArch string, haveDiffIDs map[string]bool, outDir, layerDir, prefix string, full bool) (*DockerSplitResult, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(layerDir, 0o755); err != nil {
		return nil, err
	}
	tmpTar := filepath.Join(outDir, prefix+".export.tar")
	defer os.Remove(tmpTar)

	if err := SaveDockerImageTar(ctx, saveRef, targetArch, tmpTar); err != nil {
		return nil, err
	}
	res, err := SplitDockerImageTar(tmpTar, sourceTag, targetArch, haveDiffIDs, outDir, layerDir, prefix, full)
	if err != nil {
		return nil, err
	}
	return res, nil
}

type dockerSaveManifest struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
}

type ociDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations"`
	Platform    *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	} `json:"platform"`
}

type ociIndex struct {
	Manifests []ociDescriptor `json:"manifests"`
}

type ociManifest struct {
	Config ociDescriptor   `json:"config"`
	Layers []ociDescriptor `json:"layers"`
}

type imageConfigDoc struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	RootFS       struct {
		Type    string   `json:"type"`
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`
}

// SplitDockerImageTar 解析 docker save 产出的归档（同时兼容传统 manifest.json 与 Docker 25+ OCI index.json），
// 跳过服务器已缓存的 diffID 层，仅将缺失层提取并统一转为 gzip 压缩写入 layerDir/<diffID>.tar.gz。
func SplitDockerImageTar(tarPath, sourceTag, targetArch string, haveDiffIDs map[string]bool, outDir, layerDir, prefix string, full bool) (*DockerSplitResult, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(layerDir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.Open(tarPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// Pass 1：扫描归档，记录每个条目大小与硬链指向，顺便读取小体积元数据文件（manifest.json、index.json、*.json）
	sizes := map[string]int64{}
	hardlinks := map[string]string{}
	metaBlobs := map[string][]byte{}
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("读取镜像归档失败：%w", err)
		}
		name := cleanTarPath(h.Name)
		if h.Typeflag == tar.TypeLink {
			hardlinks[name] = cleanTarPath(h.Linkname)
			continue
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA {
			continue
		}
		sizes[name] = h.Size
		isMeta := name == "manifest.json" || name == "index.json" || strings.HasSuffix(name, ".json")
		if isMeta && h.Size <= 16<<20 {
			b, err := io.ReadAll(io.LimitReader(tr, 16<<20))
			if err != nil {
				return nil, fmt.Errorf("读取 %s 失败：%w", name, err)
			}
			metaBlobs[name] = b
		}
	}
	resolveTarName := func(p string) string {
		cur := cleanTarPath(p)
		for range 8 {
			target, ok := hardlinks[cur]
			if !ok || target == "" || target == cur {
				break
			}
			cur = target
		}
		return cur
	}

	readBlob := func(tarName string) ([]byte, error) {
		tarName = resolveTarName(tarName)
		if b, ok := metaBlobs[tarName]; ok {
			return b, nil
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		r := tar.NewReader(f)
		for {
			h, err := r.Next()
			if err == io.EOF {
				return nil, fmt.Errorf("归档中缺少文件 %s", tarName)
			}
			if err != nil {
				return nil, err
			}
			if (h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeRegA) && cleanTarPath(h.Name) == tarName {
				b, err := io.ReadAll(io.LimitReader(r, 16<<20))
				if err != nil {
					return nil, err
				}
				metaBlobs[tarName] = b
				return b, nil
			}
		}
	}

	wantArch := DockerArch(targetArch)
	configBytes, configDoc, layerPaths, err := resolveImageMetadata(metaBlobs, readBlob, wantArch)
	if err != nil {
		return nil, err
	}

	if configDoc.OS != "" && strings.ToLower(configDoc.OS) != "linux" {
		return nil, fmt.Errorf("镜像系统为 %s，不是 linux", configDoc.OS)
	}
	imgArch := DockerArch(configDoc.Architecture)
	if wantArch != "" && imgArch != "" && imgArch != wantArch {
		return nil, fmt.Errorf("镜像架构为 linux/%s，与目标服务器（linux/%s）不匹配", imgArch, wantArch)
	}
	if len(configDoc.RootFS.DiffIDs) != len(layerPaths) {
		return nil, fmt.Errorf("镜像元数据异常：rootfs.diff_ids 数量（%d）与层文件数量（%d）不一致", len(configDoc.RootFS.DiffIDs), len(layerPaths))
	}

	cfgSum := sha256.Sum256(configBytes)
	imageID := "sha256:" + hex.EncodeToString(cfgSum[:])

	configFile := prefix + ".config.json"
	configPath := filepath.Join(outDir, configFile)
	if err := os.WriteFile(configPath, configBytes, 0o644); err != nil {
		return nil, err
	}

	// 计算每层的 diffID 并决定哪些层需要提取
	diffIDs := make([]string, len(layerPaths))
	needExtract := map[string]string{} // tarPath -> diffID（同一 diffID 只提取一次）
	needDiffSet := map[string]bool{}
	reusedLayers := 0
	var reusedBytes, imageSize int64

	for i, rawDiff := range configDoc.RootFS.DiffIDs {
		diffID := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(rawDiff)), "sha256:")
		if !zipx.IsSHA256(diffID) {
			return nil, fmt.Errorf("镜像层 diffID 无效：%q", rawDiff)
		}
		diffIDs[i] = diffID
		lp := resolveTarName(layerPaths[i])
		sz := sizes[lp]
		imageSize += sz
		if !full && haveDiffIDs != nil && haveDiffIDs[diffID] {
			reusedLayers++
			reusedBytes += sz
			continue
		}
		if !needDiffSet[diffID] {
			needDiffSet[diffID] = true
			needExtract[lp] = diffID
		}
	}

	// Pass 2：按需提取缺失层，并统一归一化为 gzip（已 gzip 直拷，zstd 解压再 gzip，未压缩 tar 直接 gzip）
	type extractedMeta struct {
		sha  string
		size int64
	}
	extracted := map[string]extractedMeta{}
	var newDiffIDs []string
	var uploadBytes int64

	if len(needExtract) > 0 {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		r := tar.NewReader(f)
		for len(extracted) < len(needDiffSet) {
			h, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("提取镜像层失败：%w", err)
			}
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA {
				continue
			}
			name := cleanTarPath(h.Name)
			diffID, ok := needExtract[name]
			if !ok {
				continue
			}
			if _, done := extracted[diffID]; done {
				continue
			}
			dst := filepath.Join(layerDir, diffID+".tar.gz")
			blobSHA, blobSize, err := normalizeLayerToGzip(r, dst)
			if err != nil {
				return nil, fmt.Errorf("处理镜像层 %s 失败：%w", diffID[:12], err)
			}
			extracted[diffID] = extractedMeta{sha: blobSHA, size: blobSize}
			newDiffIDs = append(newDiffIDs, diffID)
			uploadBytes += blobSize
		}
		for lp, diffID := range needExtract {
			if _, ok := extracted[diffID]; !ok {
				return nil, fmt.Errorf("归档中缺少镜像层文件 %s（%s）", lp, diffID[:12])
			}
		}
	}

	planLayers := make([]proto.DockerPlanLayer, len(diffIDs))
	for i, diffID := range diffIDs {
		if !full && haveDiffIDs != nil && haveDiffIDs[diffID] {
			planLayers[i] = proto.DockerPlanLayer{
				DiffID: diffID,
				Size:   sizes[resolveTarName(layerPaths[i])],
				Reused: true,
			}
		} else {
			em := extracted[diffID]
			planLayers[i] = proto.DockerPlanLayer{
				DiffID:     diffID,
				BlobSHA256: em.sha,
				Size:       em.size,
				Reused:     false,
			}
		}
	}

	plan := proto.DockerPlan{
		ImageID:      imageID,
		SourceTag:    sourceTag,
		Arch:         imgArch,
		ConfigFile:   configFile,
		ConfigSHA256: hex.EncodeToString(cfgSum[:]),
		ConfigSize:   int64(len(configBytes)),
		ImageSize:    imageSize + int64(len(configBytes)),
		Layers:       planLayers,
	}
	planBytes, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return nil, err
	}
	planFile := prefix + ".docker-plan.json"
	planPath := filepath.Join(outDir, planFile)
	if err := os.WriteFile(planPath, append(planBytes, '\n'), 0o644); err != nil {
		return nil, err
	}
	planSHA, planSize, err := zipx.FileSHA256(planPath)
	if err != nil {
		return nil, err
	}
	uploadBytes += int64(len(configBytes)) + planSize

	return &DockerSplitResult{
		Plan:            plan,
		PlanPath:        planPath,
		PlanFile:        planFile,
		PlanSHA256:      planSHA,
		PlanSize:        planSize,
		ConfigPath:      configPath,
		ConfigFile:      configFile,
		ReusedLayers:    reusedLayers,
		ReusedBytes:     reusedBytes,
		UploadBytes:     uploadBytes,
		NewLayerDiffIDs: newDiffIDs,
	}, nil
}

// resolveImageMetadata 从 manifest.json 或 OCI index.json 解析目标平台镜像的 config JSON 与有序层路径列表。
func resolveImageMetadata(metaBlobs map[string][]byte, readBlob func(string) ([]byte, error), wantArch string) ([]byte, imageConfigDoc, []string, error) {
	// 1. 优先解析经典 manifest.json（传统 docker save 与 Docker 25+ 均提供）
	if raw, ok := metaBlobs["manifest.json"]; ok && len(bytes.TrimSpace(raw)) > 0 {
		var manifests []dockerSaveManifest
		if err := json.Unmarshal(raw, &manifests); err == nil && len(manifests) > 0 {
			var fallbackBytes []byte
			var fallbackDoc imageConfigDoc
			var fallbackLayers []string
			for _, m := range manifests {
				if m.Config == "" {
					continue
				}
				cfgBytes, err := readBlob(m.Config)
				if err != nil {
					continue
				}
				var doc imageConfigDoc
				if json.Unmarshal(cfgBytes, &doc) != nil {
					continue
				}
				if fallbackBytes == nil {
					fallbackBytes, fallbackDoc, fallbackLayers = cfgBytes, doc, m.Layers
				}
				if (doc.OS == "" || strings.EqualFold(doc.OS, "linux")) &&
					(wantArch == "" || DockerArch(doc.Architecture) == wantArch) {
					return cfgBytes, doc, m.Layers, nil
				}
			}
			if fallbackBytes != nil {
				return fallbackBytes, fallbackDoc, fallbackLayers, nil
			}
		}
	}

	// 2. 回退解析 OCI Image Layout 的 index.json（含嵌套 Image Index 与 attestation 过滤）
	rawIdx, ok := metaBlobs["index.json"]
	if !ok || len(bytes.TrimSpace(rawIdx)) == 0 {
		return nil, imageConfigDoc{}, nil, errors.New("镜像归档中既没有 manifest.json 也没有 index.json，无法解析")
	}
	return resolveOCIIndex(rawIdx, readBlob, wantArch, 0)
}

func resolveOCIIndex(rawIdx []byte, readBlob func(string) ([]byte, error), wantArch string, depth int) ([]byte, imageConfigDoc, []string, error) {
	if depth > 4 {
		return nil, imageConfigDoc{}, nil, errors.New("OCI 镜像索引嵌套过深")
	}
	var idx ociIndex
	if err := json.Unmarshal(rawIdx, &idx); err != nil {
		return nil, imageConfigDoc{}, nil, fmt.Errorf("解析 OCI index.json 失败：%w", err)
	}
	var fallbackBytes []byte
	var fallbackDoc imageConfigDoc
	var fallbackLayers []string

	for _, desc := range idx.Manifests {
		// 跳过 BuildKit attestation（platform=unknown/unknown 或 annotation 标记）
		if desc.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
			continue
		}
		if desc.Platform != nil && (desc.Platform.OS == "unknown" || desc.Platform.Architecture == "unknown") {
			continue
		}
		blobPath, ok := digestBlobPath(desc.Digest)
		if !ok {
			continue
		}
		// 嵌套 Image Index
		if strings.Contains(desc.MediaType, "index") || strings.Contains(desc.MediaType, "manifest.list") {
			subRaw, err := readBlob(blobPath)
			if err != nil {
				continue
			}
			if cb, doc, lp, err := resolveOCIIndex(subRaw, readBlob, wantArch, depth+1); err == nil {
				if (doc.OS == "" || strings.EqualFold(doc.OS, "linux")) &&
					(wantArch == "" || DockerArch(doc.Architecture) == wantArch) {
					return cb, doc, lp, nil
				}
				if fallbackBytes == nil {
					fallbackBytes, fallbackDoc, fallbackLayers = cb, doc, lp
				}
			}
			continue
		}
		// 如果描述符已明确平台且不匹配，先跳过（除非还没有候选）
		mRaw, err := readBlob(blobPath)
		if err != nil {
			continue
		}
		var m ociManifest
		if json.Unmarshal(mRaw, &m) != nil || m.Config.Digest == "" {
			continue
		}
		cfgPath, ok := digestBlobPath(m.Config.Digest)
		if !ok {
			continue
		}
		cfgBytes, err := readBlob(cfgPath)
		if err != nil {
			continue
		}
		var doc imageConfigDoc
		if json.Unmarshal(cfgBytes, &doc) != nil {
			continue
		}
		layerPaths := make([]string, 0, len(m.Layers))
		valid := true
		for _, l := range m.Layers {
			lp, ok := digestBlobPath(l.Digest)
			if !ok {
				valid = false
				break
			}
			layerPaths = append(layerPaths, lp)
		}
		if !valid {
			continue
		}
		if fallbackBytes == nil {
			fallbackBytes, fallbackDoc, fallbackLayers = cfgBytes, doc, layerPaths
		}
		if (doc.OS == "" || strings.EqualFold(doc.OS, "linux")) &&
			(wantArch == "" || DockerArch(doc.Architecture) == wantArch) {
			return cfgBytes, doc, layerPaths, nil
		}
	}
	if fallbackBytes != nil {
		return fallbackBytes, fallbackDoc, fallbackLayers, nil
	}
	return nil, imageConfigDoc{}, nil, errors.New("OCI 镜像索引中未找到可用的 linux 镜像清单")
}

func digestBlobPath(digest string) (string, bool) {
	hexPart, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(digest)), "sha256:")
	if !ok || !zipx.IsSHA256(hexPart) {
		return "", false
	}
	return "blobs/sha256/" + hexPart, true
}

func cleanTarPath(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	p = strings.TrimPrefix(p, "./")
	return path.Clean(p)
}

// normalizeLayerToGzip 自动识别输入层的格式（gzip / zstd / 未压缩 tar），统一以 gzip 写出到 dst，
// 并返回最终压缩文件的 sha256 与字节大小。
func normalizeLayerToGzip(src io.Reader, dst string) (string, int64, error) {
	br := bufio.NewReaderSize(src, 64<<10)
	magic, _ := br.Peek(4)

	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return "", 0, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()

	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(f, h)}

	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		// 已是 gzip：直接原样写出
		if _, err := io.Copy(cw, br); err != nil {
			return "", 0, err
		}
	case len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		// zstd：解压后以 gzip.BestSpeed 重新压缩（避免依赖目标服务器 dockerd 版本对 zstd 的支持）
		zr, err := zstd.NewReader(br)
		if err != nil {
			return "", 0, fmt.Errorf("打开 zstd 层失败：%w", err)
		}
		defer zr.Close()
		gw, err := gzip.NewWriterLevel(cw, gzip.BestSpeed)
		if err != nil {
			return "", 0, err
		}
		if _, err := io.Copy(gw, zr); err != nil {
			gw.Close()
			return "", 0, err
		}
		if err := gw.Close(); err != nil {
			return "", 0, err
		}
	default:
		// 未压缩 tar（docker save 默认输出）：流式 gzip.BestSpeed 压缩
		gw, err := gzip.NewWriterLevel(cw, gzip.BestSpeed)
		if err != nil {
			return "", 0, err
		}
		if _, err := io.Copy(gw, br); err != nil {
			gw.Close()
			return "", 0, err
		}
		if err := gw.Close(); err != nil {
			return "", 0, err
		}
	}
	if err := f.Close(); err != nil {
		return "", 0, err
	}
	if runtime.GOOS == "windows" {
		_ = os.Remove(dst)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return "", 0, err
	}
	ok = true
	return hex.EncodeToString(h.Sum(nil)), cw.n, nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// LocalBuildTag 为没有配置 docker.image 的 build + save 应用生成合法的本机临时构建标签。
func LocalBuildTag(project, app, arch string) string {
	seg := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		var b strings.Builder
		for _, r := range s {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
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
	return fmt.Sprintf("ferry-build/%s/%s:%s", seg(project), seg(app), seg(arch))
}
