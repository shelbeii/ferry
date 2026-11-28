package artifact

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/captain/ferry/internal/proto"
	"gopkg.in/yaml.v3"
)

// ComposeBuildService Compose 文件中声明了 build: 的单个服务。
type ComposeBuildService struct {
	Name       string
	ContextDir string            // 本地构建上下文绝对路径
	Dockerfile string            // 自定义 Dockerfile 绝对路径（空 = ContextDir/Dockerfile）
	Target     string            // 多阶段 --target
	Args       map[string]string // --build-arg
	Image      string            // 服务在 compose 中声明的 image:（transfer: registry 时作为推送目标）
}

// ComposeBundledFile 要打进版本包的 compose 文件。
type ComposeBundledFile struct {
	LocalPath string
	RelPath   string // 版本目录中的相对路径（使用 /）
}

// ComposeAnalysis 解析全部 compose 文件后的汇总结果。
type ComposeAnalysis struct {
	AllServices   []string
	BuildServices []ComposeBuildService
	Files         []ComposeBundledFile
	ExposedPorts  []string
	Warnings      []string
}

var reComposeVolumeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// ComposeRelPaths 计算各 compose 文件放入版本目录后的相对路径（不做磁盘读取，适用于 plan / status 等无源码场景）。
func ComposeRelPaths(projectDir string, composeFiles []string) ([]ComposeBundledFile, error) {
	if len(composeFiles) == 0 {
		return nil, fmt.Errorf("compose.file 不能为空")
	}
	absRoot, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	out := make([]ComposeBundledFile, 0, len(composeFiles))
	for _, raw := range composeFiles {
		local := raw
		if !filepath.IsAbs(local) {
			local = filepath.Join(absRoot, filepath.FromSlash(raw))
		}
		local = filepath.Clean(local)
		rel := ""
		if r, err := filepath.Rel(absRoot, local); err == nil {
			r = filepath.ToSlash(r)
			if r != ".." && !strings.HasPrefix(r, "../") && !path.IsAbs(r) {
				rel = path.Clean(r)
			}
		}
		if rel == "" || rel == "." {
			rel = filepath.Base(local)
		}
		if err := proto.CheckContainerExtraFile(rel); err != nil {
			return nil, fmt.Errorf("compose.file %q：%w", raw, err)
		}
		if used[rel] {
			return nil, fmt.Errorf("compose.file 中存在重复路径 %q", rel)
		}
		used[rel] = true
		out = append(out, ComposeBundledFile{LocalPath: local, RelPath: rel})
	}
	return out, nil
}

// AnalyzeCompose 原文解析 compose 文件（绝不做 Ferry ${VAR} 展开），提取服务、本地 build、暴露端口并校验相对挂载安全性。
func AnalyzeCompose(projectDir string, composeFiles []string, extraFiles []ExtraFile) (*ComposeAnalysis, error) {
	bundled, err := ComposeRelPaths(projectDir, composeFiles)
	if err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, err
	}
	extraTargets := map[string]bool{}
	for _, ef := range extraFiles {
		to := strings.TrimRight(strings.TrimPrefix(path.Clean(filepath.ToSlash(ef.To)), "./"), "/")
		if to != "" && to != "." {
			extraTargets[to] = true
		}
	}
	bundledRel := map[string]bool{}
	for _, bf := range bundled {
		bundledRel[bf.RelPath] = true
	}

	type svcMerged struct {
		name  string
		image string
		build *ComposeBuildService
	}
	services := map[string]*svcMerged{}
	exposedSet := map[string]bool{}
	var exposedPorts []string

	for _, bf := range bundled {
		raw, err := os.ReadFile(bf.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("读取 compose 文件 %s 失败：%w", bf.RelPath, err)
		}
		var doc struct {
			Services map[string]yaml.Node `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("解析 compose 文件 %s 失败：%w", bf.RelPath, err)
		}
		composeDir := filepath.Dir(bf.LocalPath)
		composeRelDir := path.Dir(bf.RelPath)
		for name, node := range doc.Services {
			if node.Kind != yaml.MappingNode && node.Kind != 0 {
				continue
			}
			cur := services[name]
			if cur == nil {
				cur = &svcMerged{name: name}
				services[name] = cur
			}
			var svc struct {
				Image   string      `yaml:"image"`
				Build   yaml.Node   `yaml:"build"`
				Ports   []yaml.Node `yaml:"ports"`
				Volumes []yaml.Node `yaml:"volumes"`
			}
			if err := node.Decode(&svc); err != nil {
				return nil, fmt.Errorf("%s 中的服务 %s 格式无效：%w", bf.RelPath, name, err)
			}
			if strings.TrimSpace(svc.Image) != "" {
				cur.image = strings.TrimSpace(svc.Image)
			}
			if svc.Build.Kind != 0 {
				bs, err := parseComposeBuild(name, composeDir, svc.Build)
				if err != nil {
					return nil, fmt.Errorf("%s 服务 %s：%w", bf.RelPath, name, err)
				}
				cur.build = bs
			}
			for _, pn := range svc.Ports {
				if p, exposed := parseComposePort(pn); exposed && !exposedSet[p] {
					exposedSet[p] = true
					exposedPorts = append(exposedPorts, p)
				}
			}
			for _, vn := range svc.Volumes {
				if err := checkComposeVolume(absRoot, composeDir, composeRelDir, name, vn, extraTargets, bundledRel); err != nil {
					return nil, fmt.Errorf("%s：%w", bf.RelPath, err)
				}
			}
		}
	}

	if len(services) == 0 {
		return nil, fmt.Errorf("compose 文件中未定义任何 services")
	}

	allNames := make([]string, 0, len(services))
	var builds []ComposeBuildService
	for name, cur := range services {
		allNames = append(allNames, name)
		if cur.build != nil {
			bs := *cur.build
			if bs.Image == "" {
				bs.Image = cur.image
			}
			builds = append(builds, bs)
		}
	}
	sort.Strings(allNames)
	sort.Slice(builds, func(i, j int) bool { return builds[i].Name < builds[j].Name })
	sort.Strings(exposedPorts)

	return &ComposeAnalysis{
		AllServices:   allNames,
		BuildServices: builds,
		Files:         bundled,
		ExposedPorts:  exposedPorts,
	}, nil
}

func parseComposeBuild(svcName, composeDir string, node yaml.Node) (*ComposeBuildService, error) {
	bs := &ComposeBuildService{Name: svcName}
	switch node.Kind {
	case yaml.ScalarNode:
		ctx := strings.TrimSpace(node.Value)
		if ctx == "" {
			return nil, fmt.Errorf("build 上下文不能为空")
		}
		bs.ContextDir = resolveComposeLocalPath(composeDir, ctx)
	case yaml.MappingNode:
		var obj struct {
			Context    string    `yaml:"context"`
			Dockerfile string    `yaml:"dockerfile"`
			Target     string    `yaml:"target"`
			Args       yaml.Node `yaml:"args"`
		}
		if err := node.Decode(&obj); err != nil {
			return nil, fmt.Errorf("build 配置无效：%w", err)
		}
		ctx := strings.TrimSpace(obj.Context)
		if ctx == "" {
			ctx = "."
		}
		bs.ContextDir = resolveComposeLocalPath(composeDir, ctx)
		if df := strings.TrimSpace(obj.Dockerfile); df != "" {
			if filepath.IsAbs(df) {
				bs.Dockerfile = df
			} else {
				bs.Dockerfile = filepath.Join(bs.ContextDir, filepath.FromSlash(df))
			}
		}
		bs.Target = strings.TrimSpace(obj.Target)
		if obj.Args.Kind != 0 {
			bs.Args = parseComposeBuildArgs(obj.Args)
		}
	default:
		return nil, fmt.Errorf("build 配置类型不支持")
	}
	return bs, nil
}

func resolveComposeLocalPath(baseDir, raw string) string {
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw)
	}
	return filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(raw)))
}

func parseComposeBuildArgs(node yaml.Node) map[string]string {
	out := map[string]string{}
	switch node.Kind {
	case yaml.MappingNode:
		var m map[string]string
		if node.Decode(&m) == nil {
			for k, v := range m {
				out[k] = v
			}
		}
	case yaml.SequenceNode:
		var list []string
		if node.Decode(&list) == nil {
			for _, item := range list {
				if k, v, ok := strings.Cut(item, "="); ok && strings.TrimSpace(k) != "" {
					out[strings.TrimSpace(k)] = v
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseComposePort 解析 compose ports 中的一项，返回归一化端口串和是否对外（非回环）暴露。
func parseComposePort(node yaml.Node) (string, bool) {
	switch node.Kind {
	case yaml.ScalarNode:
		s := strings.TrimSpace(node.Value)
		if s == "" || strings.Contains(s, "${") {
			return "", false
		}
		base, protoSuffix, hasProto := strings.Cut(s, "/")
		if hasProto {
			protoSuffix = strings.ToLower(protoSuffix)
		} else {
			protoSuffix = "tcp"
		}
		var hostIP, hostPort, cPort string
		if strings.HasPrefix(base, "[") {
			end := strings.IndexByte(base, ']')
			if end < 0 || end+2 >= len(base) || base[end+1] != ':' {
				return "", false
			}
			hostIP = base[1:end]
			hp, cp, ok := strings.Cut(base[end+2:], ":")
			if !ok {
				return "", false
			}
			hostPort, cPort = hp, cp
		} else {
			parts := strings.Split(base, ":")
			switch len(parts) {
			case 2:
				hostIP, hostPort, cPort = "0.0.0.0", parts[0], parts[1]
			case 3:
				hostIP, hostPort, cPort = parts[0], parts[1], parts[2]
				if hostIP == "" {
					hostIP = "0.0.0.0"
				}
			default:
				return "", false
			}
		}
		if _, err := strconv.Atoi(hostPort); err != nil {
			return "", false
		}
		if isLoopbackHost(hostIP) {
			return "", false
		}
		if protoSuffix != "tcp" {
			return fmt.Sprintf("%s:%s:%s/%s", hostIP, hostPort, cPort, protoSuffix), true
		}
		return fmt.Sprintf("%s:%s:%s", hostIP, hostPort, cPort), true
	case yaml.MappingNode:
		var m struct {
			HostIP    string `yaml:"host_ip"`
			Published string `yaml:"published"`
			Target    int    `yaml:"target"`
			Protocol  string `yaml:"protocol"`
		}
		if node.Decode(&m) != nil || m.Published == "" || strings.Contains(m.Published, "${") {
			return "", false
		}
		if _, err := strconv.Atoi(m.Published); err != nil {
			return "", false
		}
		ip := strings.TrimSpace(m.HostIP)
		if ip == "" {
			ip = "0.0.0.0"
		}
		if isLoopbackHost(ip) {
			return "", false
		}
		target := strconv.Itoa(m.Target)
		if m.Target <= 0 {
			target = m.Published
		}
		if m.Protocol != "" && strings.ToLower(m.Protocol) != "tcp" {
			return fmt.Sprintf("%s:%s:%s/%s", ip, m.Published, target, strings.ToLower(m.Protocol)), true
		}
		return fmt.Sprintf("%s:%s:%s", ip, m.Published, target), true
	}
	return "", false
}

func isLoopbackHost(host string) bool {
	h := strings.Trim(strings.TrimSpace(host), "[]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// checkComposeVolume 校验 compose 卷挂载：禁止相对路径逃逸项目目录或直接把数据目录挂到版本目录里。
func checkComposeVolume(projectRoot, composeDir, composeRelDir, svc string, node yaml.Node, extraTargets, bundledRel map[string]bool) error {
	var src, dst string
	switch node.Kind {
	case yaml.ScalarNode:
		parts := strings.Split(strings.TrimSpace(node.Value), ":")
		if len(parts) < 2 {
			return nil
		}
		src, dst = parts[0], parts[1]
	case yaml.MappingNode:
		var v struct {
			Type   string `yaml:"type"`
			Source string `yaml:"source"`
			Target string `yaml:"target"`
		}
		if node.Decode(&v) != nil {
			return nil
		}
		if v.Type != "" && v.Type != "bind" {
			return nil
		}
		src, dst = strings.TrimSpace(v.Source), strings.TrimSpace(v.Target)
	default:
		return nil
	}
	if src == "" {
		return nil
	}
	// 绝对路径、变量路径（${data}/...、${FERRY_DATA_DIR}/...）、合法命名卷均放行
	if strings.HasPrefix(src, "/") || strings.Contains(src, "${") || strings.Contains(src, "$") {
		if proto.IsAppSecretsPath(src) || strings.Contains(src, "/"+proto.AppSecretsFile) || strings.Contains(src, proto.ComposeRuntimeEnvFile) {
			return fmt.Errorf("服务 %s 不能将 Ferry 应用密钥文件作为数据卷挂载：%s", svc, src)
		}
		return nil
	}
	if !strings.HasPrefix(src, ".") && !strings.Contains(src, "/") && reComposeVolumeName.MatchString(src) {
		return nil // 命名卷
	}
	// 相对路径 bind mount：必须不逃逸项目根目录，且必须由 artifact.files（或 compose bundle）显式随版本分发
	if strings.Contains(src, `\`) {
		return fmt.Errorf("服务 %s 挂载路径 %q 请使用 / 分隔", svc, src)
	}
	resolvedLocal := filepath.Clean(filepath.Join(composeDir, filepath.FromSlash(src)))
	relToRoot, err := filepath.Rel(projectRoot, resolvedLocal)
	if err != nil || relToRoot == ".." || strings.HasPrefix(filepath.ToSlash(relToRoot), "../") {
		return fmt.Errorf("服务 %s 的相对挂载 %q 超出了项目目录范围；持久数据请改为 ${data}/... 或宿主机绝对路径", svc, src)
	}
	relInVersion := path.Clean(path.Join(composeRelDir, src))
	if relInVersion == ".." || strings.HasPrefix(relInVersion, "../") {
		return fmt.Errorf("服务 %s 的相对挂载 %q 超出了版本目录范围；持久数据请改为 ${data}/... 或宿主机绝对路径", svc, src)
	}
	if coveredByExtra(relInVersion, extraTargets) || bundledRel[relInVersion] {
		return nil
	}
	return fmt.Errorf("服务 %s 挂载了相对路径 %q（目标 %s）：为避免切换版本或回滚时数据丢失，持久数据目录请改为 ${data}/... 或命名卷；若是随版本分发的配置文件，请加入 artifact.files（to: %s）",
		svc, src, dst, relInVersion)
}

func coveredByExtra(rel string, extraTargets map[string]bool) bool {
	rel = strings.TrimRight(rel, "/")
	if extraTargets[rel] {
		return true
	}
	for t := range extraTargets {
		if strings.HasPrefix(rel, t+"/") {
			return true
		}
	}
	return false
}

// PackComposeBundle 把所有 compose.file 按相对路径打包为 tar.gz，供上传到目标服务器版本目录。
func PackComposeBundle(files []ComposeBundledFile, outTarGz string) (int, int64, error) {
	f, err := os.Create(outTarGz)
	if err != nil {
		return 0, 0, err
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	var total int64
	for _, bf := range files {
		fi, err := os.Stat(bf.LocalPath)
		if err != nil {
			tw.Close()
			gw.Close()
			f.Close()
			os.Remove(outTarGz)
			return 0, 0, fmt.Errorf("读取 %s 失败：%w", bf.RelPath, err)
		}
		if fi.IsDir() {
			tw.Close()
			gw.Close()
			f.Close()
			os.Remove(outTarGz)
			return 0, 0, fmt.Errorf("compose.file %s 是目录，不是文件", bf.RelPath)
		}
		hdr := &tar.Header{
			Name:     bf.RelPath,
			Mode:     0o644,
			Size:     fi.Size(),
			ModTime:  fi.ModTime(),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			tw.Close()
			gw.Close()
			f.Close()
			os.Remove(outTarGz)
			return 0, 0, err
		}
		src, err := os.Open(bf.LocalPath)
		if err != nil {
			tw.Close()
			gw.Close()
			f.Close()
			os.Remove(outTarGz)
			return 0, 0, err
		}
		n, copyErr := io.Copy(tw, src)
		src.Close()
		if copyErr != nil {
			tw.Close()
			gw.Close()
			f.Close()
			os.Remove(outTarGz)
			return 0, 0, copyErr
		}
		total += n
	}
	if err := tw.Close(); err != nil {
		gw.Close()
		f.Close()
		os.Remove(outTarGz)
		return 0, 0, err
	}
	if err := gw.Close(); err != nil {
		f.Close()
		os.Remove(outTarGz)
		return 0, 0, err
	}
	if err := f.Close(); err != nil {
		os.Remove(outTarGz)
		return 0, 0, err
	}
	return len(files), total, nil
}
