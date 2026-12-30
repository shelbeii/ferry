package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

// dockerLayerCacheCap 服务端 Docker 层缓存目录的 LRU 上限（默认 2 GiB，测试可调）。
var dockerLayerCacheCap int64 = 2 << 30

func (a *Agent) dockerLayerCacheDir() string {
	return filepath.Join(a.cacheRootDir(), "docker-layers")
}

func (a *Agent) ensureDockerLayerCache() (string, error) {
	dir := a.dockerLayerCacheDir()
	for _, p := range []string{a.cacheRootDir(), dir} {
		if err := os.Mkdir(p, 0o700); err != nil && !os.IsExist(err) {
			return "", err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return "", err
		}
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("Docker 层缓存不是普通目录：%s", p)
		}
	}
	return dir, nil
}

// checkDockerHaveImages 返回目标服务器 dockerd 中已经存在的镜像 ID 列表（供引擎走 0 字节 FastPath）。
// 兼容本机 containerd 镜像存储（OCI index/manifest digest）与目标传统 dockerd（config digest）之间的映射。
func (a *Agent) checkDockerHaveImages(ids []string) []string {
	var have []string
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if _, _, err := a.resolveDockerImage(id); err == nil {
			have = append(have, id)
		}
	}
	return have
}

// resolveDockerImage 按原始镜像 ID（或本机 containerd 存储记录的 LocalImageID）定位目标 dockerd 中真实存在的镜像，
// 并返回其已知的 LayerDiffIDs（用于 FastPath 新版本继续保持层缓存引用计数）。
func (a *Agent) resolveDockerImage(ref string) (dockerImageInspect, []string, error) {
	if img, err := a.dockerInspectImage(ref); err == nil {
		return img, a.lookupDockerLayerDiffIDs(img.ID), nil
	}
	if mappedID, diffIDs := a.lookupDockerLocalImageID(ref); mappedID != "" {
		if img, err := a.dockerInspectImage(mappedID); err == nil {
			return img, diffIDs, nil
		}
	}
	return dockerImageInspect{}, nil, fmt.Errorf("目标镜像 %s 在服务器上不存在", shortDigest(ref))
}

func (a *Agent) walkDockerImageMetas(fn func(m *proto.ReleaseDockerMeta) bool) {
	if a.req == nil || a.req.Root == "" {
		return
	}
	appsDir := filepath.Join(a.meta(), "apps")
	appEnts, err := os.ReadDir(appsDir)
	if err != nil {
		return
	}
	for _, ae := range appEnts {
		if !ae.IsDir() {
			continue
		}
		vdir := filepath.Join(appsDir, ae.Name(), "versions")
		vEnts, err := os.ReadDir(vdir)
		if err != nil {
			continue
		}
		for _, ve := range vEnts {
			if !ve.IsDir() {
				continue
			}
			b, err := os.ReadFile(filepath.Join(vdir, ve.Name(), proto.DockerImageMetaFile))
			if err != nil {
				continue
			}
			var m proto.ReleaseDockerMeta
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			if !fn(&m) {
				return
			}
		}
	}
}

func (a *Agent) lookupDockerLocalImageID(localID string) (string, []string) {
	if localID == "" {
		return "", nil
	}
	var foundID string
	var foundDiffs []string
	a.walkDockerImageMetas(func(m *proto.ReleaseDockerMeta) bool {
		if m.LocalImageID == localID && m.ImageID != "" {
			foundID = m.ImageID
			foundDiffs = append([]string(nil), m.LayerDiffIDs...)
			if len(foundDiffs) > 0 {
				return false
			}
		}
		for _, sm := range m.Services {
			if sm.LocalImageID == localID && sm.ImageID != "" {
				foundID = sm.ImageID
				foundDiffs = append([]string(nil), sm.LayerDiffIDs...)
				if len(foundDiffs) > 0 {
					return false
				}
			}
		}
		return true
	})
	return foundID, foundDiffs
}

func (a *Agent) lookupDockerLayerDiffIDs(imageID string) []string {
	if imageID == "" {
		return nil
	}
	var found []string
	a.walkDockerImageMetas(func(m *proto.ReleaseDockerMeta) bool {
		if m.ImageID == imageID && len(m.LayerDiffIDs) > 0 {
			found = append([]string(nil), m.LayerDiffIDs...)
			return false
		}
		for _, sm := range m.Services {
			if sm.ImageID == imageID && len(sm.LayerDiffIDs) > 0 {
				found = append([]string(nil), sm.LayerDiffIDs...)
				return false
			}
		}
		return true
	})
	return found
}

// listDockerLayerCache 列出服务器缓存目录中合法的 Docker 层 diffID 列表。
func (a *Agent) listDockerLayerCache() []string {
	ents, err := os.ReadDir(a.dockerLayerCacheDir())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		diffID, ok := strings.CutSuffix(name, ".tar.gz")
		if !ok || !zipx.IsSHA256(diffID) {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			out = append(out, diffID)
		}
	}
	return out
}

const maxDockerStageMetaBytes = 16 << 20

// readStageRegularWithSHA256 在 stageRoot 约束下以 O_NOFOLLOW|O_NONBLOCK 读取普通文件并计算 SHA-256。
func readStageRegularWithSHA256(stageRoot *os.Root, rel string, maxBytes int64) ([]byte, string, int64, error) {
	f, st, err := openNoFollowInRoot(stageRoot, rel)
	if err != nil {
		return nil, "", 0, err
	}
	defer f.Close()
	if !st.Mode().IsRegular() {
		return nil, "", 0, fmt.Errorf("不是普通文件：%s", rel)
	}
	h := sha256.New()
	data, err := io.ReadAll(io.TeeReader(io.LimitReader(f, maxBytes+1), h))
	if err != nil {
		return nil, "", 0, err
	}
	if int64(len(data)) > maxBytes {
		return nil, "", 0, fmt.Errorf("文件过大：%s", rel)
	}
	return data, hex.EncodeToString(h.Sum(nil)), int64(len(data)), nil
}

// hashStageRegularNoFollow 在 stageRoot 约束下以 O_NOFOLLOW|O_NONBLOCK 流式计算普通文件 SHA-256。
func hashStageRegularNoFollow(stageRoot *os.Root, rel string) (string, int64, error) {
	f, st, err := openNoFollowInRoot(stageRoot, rel)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	if !st.Mode().IsRegular() {
		return "", 0, fmt.Errorf("不是普通文件：%s", rel)
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

type dockerLayerVerifiedMeta struct {
	DiffID     string `json:"diffId"`
	BlobSHA256 string `json:"blobSha256"`
	Size       int64  `json:"size"`
}

func dockerLayerVerifiedName(diffID string) string {
	return diffID + ".tar.gz.verified"
}

func writeDockerLayerVerifiedMeta(cacheRoot *os.Root, cacheDir string, meta dockerLayerVerifiedMeta) error {
	if !zipx.IsSHA256(meta.DiffID) || !zipx.IsSHA256(meta.BlobSHA256) || meta.Size <= 0 {
		return fmt.Errorf("缓存层 %s 侧车摘要无效", meta.DiffID)
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	name := dockerLayerVerifiedName(meta.DiffID)
	if runtime.GOOS == "windows" {
		_ = cacheRoot.Remove(name)
	}
	if err := safeRootWriteFile(cacheRoot, name, b, 0o600, -1, -1); err != nil {
		return err
	}
	_ = syncBackupDir(cacheDir)
	return nil
}

func readDockerLayerVerifiedMeta(cacheRoot *os.Root, diffID string) (dockerLayerVerifiedMeta, bool) {
	var meta dockerLayerVerifiedMeta
	b, _, err := safeRootReadFileNoFollow(cacheRoot, dockerLayerVerifiedName(diffID), 4096)
	if err != nil {
		return meta, false
	}
	if json.Unmarshal(b, &meta) != nil {
		return dockerLayerVerifiedMeta{}, false
	}
	if meta.DiffID != diffID || !zipx.IsSHA256(meta.BlobSHA256) || meta.Size <= 0 {
		return dockerLayerVerifiedMeta{}, false
	}
	return meta, true
}

var onDockerLayerGunzip func(diffID string)

// verifyCachedDockerLayer 校验缓存层：拒绝符号链接/非普通文件；
// 当 0700 root:root 缓存目录中存在匹配的 .verified 侧车元数据时，仅核对压缩文件的实际大小与压缩态 SHA-256（零 gunzip 开销且 100% 检测截断/位翻转）；
// 若侧车缺失或不匹配，回退全量 gunzip + DiffID 深度校验并在成功后原子补写侧车。
func verifyCachedDockerLayer(cacheRoot *os.Root, diffID string) error {
	f, st, err := openNoFollowInRoot(cacheRoot, diffID+".tar.gz")
	if err != nil {
		return err
	}
	defer f.Close()
	if !st.Mode().IsRegular() || st.Size() <= 0 {
		return fmt.Errorf("缓存层 %s 不是有效普通文件", diffID[:12])
	}
	if meta, ok := readDockerLayerVerifiedMeta(cacheRoot, diffID); ok {
		if st.Size() != meta.Size {
			return fmt.Errorf("缓存层 %s 大小不匹配（期望 %d，实际 %d）", diffID[:12], meta.Size, st.Size())
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, f)
		if copyErr != nil {
			return copyErr
		}
		got := hex.EncodeToString(h.Sum(nil))
		if n != meta.Size || got != meta.BlobSHA256 {
			return fmt.Errorf("缓存层 %s 压缩摘要不匹配（期望 %s，实际 %s）", diffID[:12], meta.BlobSHA256[:12], got[:12])
		}
		return nil
	}
	return verifyCachedDockerLayerGunzipFile(cacheRoot, f, diffID)
}

// verifyCachedDockerLayerDeep 始终执行全量 gunzip + DiffID 深度校验（用于 docker load 失败后的损坏层排查），
// 校验通过后同步刷新侧车元数据。
func verifyCachedDockerLayerDeep(cacheRoot *os.Root, diffID string) error {
	f, st, err := openNoFollowInRoot(cacheRoot, diffID+".tar.gz")
	if err != nil {
		return err
	}
	defer f.Close()
	if !st.Mode().IsRegular() || st.Size() <= 0 {
		return fmt.Errorf("缓存层 %s 不是有效普通文件", diffID[:12])
	}
	return verifyCachedDockerLayerGunzipFile(cacheRoot, f, diffID)
}

func verifyCachedDockerLayerGunzipFile(cacheRoot *os.Root, f *os.File, diffID string) error {
	if onDockerLayerGunzip != nil {
		onDockerLayerGunzip(diffID)
	}
	blobHash := sha256.New()
	cw := &countWriter{w: blobHash}
	tr := io.TeeReader(f, cw)
	gr, err := gzip.NewReader(tr)
	if err != nil {
		return err
	}
	diffHash := sha256.New()
	_, copyErr := io.Copy(diffHash, gr)
	closeErr := gr.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if extra, rerr := io.Copy(io.Discard, tr); rerr != nil {
		return rerr
	} else if extra > 0 {
		return fmt.Errorf("缓存层 %s 含有异常尾部字节", diffID[:12])
	}
	if got := hex.EncodeToString(diffHash.Sum(nil)); got != diffID {
		return fmt.Errorf("解压内容摘要不匹配（期望 %s，实际 %s）", diffID[:12], got[:12])
	}
	_ = writeDockerLayerVerifiedMeta(cacheRoot, cacheRoot.Name(), dockerLayerVerifiedMeta{
		DiffID:     diffID,
		BlobSHA256: hex.EncodeToString(blobHash.Sum(nil)),
		Size:       cw.n,
	})
	return nil
}

// promoteDockerLayer 以 O_NOFOLLOW|O_NONBLOCK 从非 root 上传目录读取镜像层，在单次流式复制中同步校验
// BlobSHA256、压缩大小、完整 gzip 流与解压后 diffID，写入 root 独占新 inode 临时文件，fchmod+fsync 后原子转正，
// 彻底杜绝符号链接改权、外部硬链接缓存投毒与校验-写入 TOCTOU。
func promoteDockerLayer(stageRoot, cacheRoot *os.Root, cacheDir string, layer proto.DockerPlanLayer) error {
	if !zipx.IsSHA256(layer.BlobSHA256) || layer.Size <= 0 {
		return fmt.Errorf("镜像层 %s 校验元数据无效", layer.DiffID[:12])
	}
	stageRel := "docker-layers/" + layer.DiffID + ".tar.gz"
	in, st, err := openNoFollowInRoot(stageRoot, stageRel)
	if err != nil {
		return fmt.Errorf("打开上传镜像层 %s 失败：%w", layer.DiffID[:12], err)
	}
	inClosed := false
	closeIn := func() {
		if !inClosed {
			_ = in.Close()
			inClosed = true
		}
	}
	defer closeIn()
	if !st.Mode().IsRegular() {
		return fmt.Errorf("上传的镜像层 %s 不是普通文件", layer.DiffID[:12])
	}

	out, tmpRel, err := safeRootCreateTemp(cacheRoot, ".", ".layer-"+layer.DiffID[:12]+"-", 0o600)
	if err != nil {
		return fmt.Errorf("创建镜像层缓存临时文件失败：%w", err)
	}
	cleanup := func(cause error) error {
		_ = out.Close()
		_ = cacheRoot.Remove(tmpRel)
		return cause
	}

	blobHash := sha256.New()
	cw := &countWriter{w: io.MultiWriter(out, blobHash)}
	tr := io.TeeReader(in, cw)
	gr, err := gzip.NewReader(tr)
	if err != nil {
		return cleanup(fmt.Errorf("上传的镜像层 %s 不是有效的 gzip 文件：%v", layer.DiffID[:12], err))
	}
	diffHash := sha256.New()
	_, gunzipErr := io.Copy(diffHash, gr)
	closeGzErr := gr.Close()
	if gunzipErr != nil {
		return cleanup(fmt.Errorf("上传的镜像层 %s gzip 流损坏：%v", layer.DiffID[:12], gunzipErr))
	}
	if closeGzErr != nil {
		return cleanup(fmt.Errorf("上传的镜像层 %s gzip 结尾校验失败：%v", layer.DiffID[:12], closeGzErr))
	}
	// 确认压缩流尾部没有额外未消费字节。
	if extra, rerr := io.Copy(io.Discard, tr); rerr != nil {
		return cleanup(fmt.Errorf("读取上传镜像层 %s 尾部失败：%v", layer.DiffID[:12], rerr))
	} else if extra > 0 {
		return cleanup(fmt.Errorf("上传的镜像层 %s 含有异常尾部字节", layer.DiffID[:12]))
	}
	if gotBlob := hex.EncodeToString(blobHash.Sum(nil)); gotBlob != layer.BlobSHA256 || cw.n != layer.Size {
		return cleanup(fmt.Errorf("上传的镜像层 %s 校验失败", layer.DiffID[:12]))
	}
	if gotDiff := hex.EncodeToString(diffHash.Sum(nil)); gotDiff != layer.DiffID {
		return cleanup(fmt.Errorf("上传的镜像层 %s 解压内容与 diffID 不一致", layer.DiffID[:12]))
	}

	if err := out.Chmod(0o644); err != nil {
		return cleanup(fmt.Errorf("设置镜像层缓存权限失败：%w", err))
	}
	if err := out.Sync(); err != nil {
		return cleanup(fmt.Errorf("落盘镜像层缓存失败：%w", err))
	}
	if err := out.Close(); err != nil {
		_ = cacheRoot.Remove(tmpRel)
		return fmt.Errorf("关闭镜像层缓存失败：%w", err)
	}
	dstRel := layer.DiffID + ".tar.gz"
	if runtime.GOOS == "windows" {
		_ = cacheRoot.Remove(dstRel)
	}
	if err := cacheRoot.Rename(tmpRel, dstRel); err != nil {
		_ = cacheRoot.Remove(tmpRel)
		return fmt.Errorf("转正镜像层缓存失败：%w", err)
	}
	if err := writeDockerLayerVerifiedMeta(cacheRoot, cacheDir, dockerLayerVerifiedMeta{
		DiffID:     layer.DiffID,
		BlobSHA256: layer.BlobSHA256,
		Size:       layer.Size,
	}); err != nil {
		_ = cacheRoot.Remove(dockerLayerVerifiedName(layer.DiffID))
		return fmt.Errorf("写入镜像层校验侧车失败：%w", err)
	}
	_ = syncBackupDir(cacheDir)
	closeIn()
	_ = stageRoot.Remove(stageRel)
	return nil
}

// purgeBadDockerLayers 在 docker load 失败后对本次涉及的缓存层执行全量 gunzip + DiffID 深检并自动剔除损坏条目及其侧车，便于下次部署自愈。
func (a *Agent) purgeBadDockerLayers(appLabel string, cacheRoot *os.Root, diffIDs []string) []string {
	var purged []string
	for _, id := range diffIDs {
		if !zipx.IsSHA256(id) {
			continue
		}
		if err := verifyCachedDockerLayerDeep(cacheRoot, id); err != nil {
			_ = cacheRoot.Remove(id + ".tar.gz")
			_ = cacheRoot.Remove(dockerLayerVerifiedName(id))
			purged = append(purged, id[:12])
			a.warn(proto.EvWarn, appLabel, "已自动清理损坏的 Docker 缓存层 %s（%v），下次部署将重新上传", id[:12], err)
		}
	}
	return purged
}

var (
	verifyCachedDockerLayerFn = verifyCachedDockerLayer
	promoteDockerLayerFn      = promoteDockerLayer
)

// verifyDockerStage 在加锁的 verifyStage 阶段校验所有容器镜像计划与新上传的层，并原子转正到共享层缓存。
// 任意缓存缺失或损坏时自动清理损坏文件并返回错误（触发 deploy 返回 CodeVerify，由引擎自动全量重试）。
func (a *Agent) verifyDockerStage(stage string, apps []proto.AppSpec, rels map[string]proto.ReleaseSpec) error {
	promoted := map[string]bool{}
	verified := map[string]bool{}
	for _, s := range apps {
		r := rels[s.Name]
		if r.Docker != nil {
			if err := a.verifyDockerRelease(s.Name, stage, r.Docker, promoted, verified); err != nil {
				return err
			}
		}
		if r.Compose != nil {
			for svc, dr := range r.Compose.Services {
				dr := dr
				if err := a.verifyDockerRelease(s.Name+"/"+svc, stage, &dr, promoted, verified); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (a *Agent) verifyDockerRelease(label, stage string, dr *proto.DockerRelease, promoted, verified map[string]bool) error {
	if dr == nil || dr.Transfer != proto.DockerTransferSave {
		return nil
	}
	if dr.FastPath {
		if dr.ImageID == "" {
			return fmt.Errorf("%s：FastPath 缺少 ImageID", label)
		}
		if _, _, err := a.resolveDockerImage(dr.ImageID); err != nil {
			return fmt.Errorf("%s：目标镜像 %s 在服务器上已不存在，需重新上传", label, shortDigest(dr.ImageID))
		}
		return nil
	}
	if !reSafe.MatchString(dr.Plan) || !zipx.IsSHA256(dr.PlanSHA256) {
		return fmt.Errorf("%s：镜像计划信息无效", label)
	}
	stageRoot, err := safeOpenRoot(stage)
	if err != nil {
		return fmt.Errorf("%s：打开上传目录失败：%w", label, err)
	}
	defer stageRoot.Close()

	rawPlan, got, _, err := readStageRegularWithSHA256(stageRoot, dr.Plan, maxDockerStageMetaBytes)
	if err != nil || got != dr.PlanSHA256 {
		return fmt.Errorf("%s：镜像计划文件 %s 校验失败", label, dr.Plan)
	}
	var plan proto.DockerPlan
	if err := json.Unmarshal(rawPlan, &plan); err != nil {
		return fmt.Errorf("%s：解析镜像计划失败：%w", label, err)
	}
	if !reSafe.MatchString(plan.ConfigFile) || !zipx.IsSHA256(plan.ConfigSHA256) {
		return fmt.Errorf("%s：镜像配置文件信息无效", label)
	}
	_, cfgGot, cfgSize, err := readStageRegularWithSHA256(stageRoot, plan.ConfigFile, maxDockerStageMetaBytes)
	if err != nil || cfgGot != plan.ConfigSHA256 || cfgSize != plan.ConfigSize {
		return fmt.Errorf("%s：镜像配置文件 %s 校验失败", label, plan.ConfigFile)
	}
	cacheDir, err := a.ensureDockerLayerCache()
	if err != nil {
		return err
	}
	cacheRoot, err := safeOpenRoot(cacheDir)
	if err != nil {
		return fmt.Errorf("%s：打开镜像层缓存目录失败：%w", label, err)
	}
	defer cacheRoot.Close()

	if promoted == nil {
		promoted = map[string]bool{}
	}
	if verified == nil {
		verified = map[string]bool{}
	}
	now := a.Sys.Now()
	for _, layer := range plan.Layers {
		if !zipx.IsSHA256(layer.DiffID) {
			return fmt.Errorf("%s：镜像层 diffID 无效 %q", label, layer.DiffID)
		}
		cachePath := filepath.Join(cacheDir, layer.DiffID+".tar.gz")
		if !layer.Reused {
			if !promoted[layer.DiffID] {
				if err := promoteDockerLayerFn(stageRoot, cacheRoot, cacheDir, layer); err != nil {
					return fmt.Errorf("%s：%w", label, err)
				}
				promoted[layer.DiffID] = true
				verified[layer.DiffID] = true
			}
		}
		if !verified[layer.DiffID] && !promoted[layer.DiffID] {
			if err := verifyCachedDockerLayerFn(cacheRoot, layer.DiffID); err != nil {
				_ = cacheRoot.Remove(layer.DiffID + ".tar.gz")
				_ = cacheRoot.Remove(dockerLayerVerifiedName(layer.DiffID))
				return fmt.Errorf("%s：镜像层缓存 %s 缺失或损坏（已清理，将触发全量重试）", label, layer.DiffID[:12])
			}
			verified[layer.DiffID] = true
		}
		_ = os.Chtimes(cachePath, now, now)
	}
	a.info(proto.EvVerify, label, "镜像计划与 %d 层校验通过", len(plan.Layers))
	return nil
}

// loadDockerImageStream 零落盘流式拼装 Docker Save v1.2 tar 并通过 io.Pipe 直接喂给 docker load。
func (a *Agent) loadDockerImageStream(appLabel, stage string, dr *proto.DockerRelease, anchorTag string) (dockerImageInspect, []string, error) {
	if dr.FastPath {
		a.info(proto.EvInfo, appLabel, "镜像 %s 已在服务器上，跳过加载", shortDigest(dr.ImageID))
		return a.resolveDockerImage(dr.ImageID)
	}
	if !reSafe.MatchString(dr.Plan) {
		return dockerImageInspect{}, nil, fmt.Errorf("镜像计划文件名无效：%q", dr.Plan)
	}
	stageRoot, err := safeOpenRoot(stage)
	if err != nil {
		return dockerImageInspect{}, nil, fmt.Errorf("打开上传目录失败：%w", err)
	}
	defer stageRoot.Close()

	rawPlan, _, _, err := readStageRegularWithSHA256(stageRoot, dr.Plan, maxDockerStageMetaBytes)
	if err != nil {
		return dockerImageInspect{}, nil, fmt.Errorf("读取镜像计划失败：%w", err)
	}
	var plan proto.DockerPlan
	if err := json.Unmarshal(rawPlan, &plan); err != nil {
		return dockerImageInspect{}, nil, fmt.Errorf("解析镜像计划失败：%w", err)
	}
	if !reSafe.MatchString(plan.ConfigFile) {
		return dockerImageInspect{}, nil, fmt.Errorf("镜像配置文件名无效：%q", plan.ConfigFile)
	}
	diffIDs := make([]string, 0, len(plan.Layers))
	seenDiff := map[string]bool{}
	for _, l := range plan.Layers {
		if !zipx.IsSHA256(l.DiffID) {
			return dockerImageInspect{}, nil, fmt.Errorf("镜像层 diffID 无效：%q", l.DiffID)
		}
		if !seenDiff[l.DiffID] {
			seenDiff[l.DiffID] = true
			diffIDs = append(diffIDs, l.DiffID)
		}
	}
	// 目标 dockerd 若已存在该镜像 ID（如本次同批前一个应用刚加载过），直接复用
	if img, err := a.dockerInspectImage(plan.ImageID); err == nil {
		a.info(proto.EvInfo, appLabel, "镜像 %s 已存在，跳过重复加载", shortDigest(plan.ImageID))
		return img, diffIDs, nil
	}
	cfgBytes, _, _, err := readStageRegularWithSHA256(stageRoot, plan.ConfigFile, maxDockerStageMetaBytes)
	if err != nil {
		return dockerImageInspect{}, nil, fmt.Errorf("读取镜像配置失败：%w", err)
	}
	cacheDir, err := a.ensureDockerLayerCache()
	if err != nil {
		return dockerImageInspect{}, nil, err
	}
	cacheRoot, err := safeOpenRoot(cacheDir)
	if err != nil {
		return dockerImageInspect{}, nil, fmt.Errorf("打开镜像层缓存目录失败：%w", err)
	}
	defer cacheRoot.Close()

	hexID := strings.TrimPrefix(plan.ImageID, "sha256:")
	cfgEntryName := hexID + ".json"

	a.info(proto.EvAssemble, appLabel, "流式加载镜像 %s（共 %d 层，复用 %d 层）", shortDigest(plan.ImageID), len(plan.Layers), dr.ReusedLayers)

	pr, pw := io.Pipe()
	writeErrCh := make(chan error, 1)
	go func() {
		err := writeDockerSaveStream(pw, cfgEntryName, cfgBytes, anchorTag, cacheRoot, plan.Layers)
		_ = pw.CloseWithError(err)
		writeErrCh <- err
	}()

	var loadOut bytes.Buffer
	pipeErr := a.Sys.Pipe("docker load", nil, pr, &loadOut, 15*time.Minute)
	_ = pr.Close()
	writeErr := <-writeErrCh
	if writeErr != nil || pipeErr != nil {
		purged := a.purgeBadDockerLayers(appLabel, cacheRoot, diffIDs)
		suffix := ""
		if len(purged) > 0 {
			suffix = fmt.Sprintf("（已自动清理 %d 个损坏缓存层，请重试部署）", len(purged))
		}
		if writeErr != nil {
			return dockerImageInspect{}, nil, fmt.Errorf("拼装镜像流失败：%w%s", writeErr, suffix)
		}
		return dockerImageInspect{}, nil, fmt.Errorf("docker load 失败：%s%s", shortDockerErr(loadOut.String(), pipeErr), suffix)
	}
	img, err := a.dockerInspectImage(plan.ImageID)
	if err != nil && anchorTag != "" {
		img, err = a.dockerInspectImage(anchorTag)
	}
	if err != nil {
		return dockerImageInspect{}, nil, fmt.Errorf("镜像加载后未找到 %s：%v", shortDigest(plan.ImageID), err)
	}
	return img, diffIDs, nil
}

// writeDockerSaveStream 将配置、有序层文件（每层独立路径，兼容重复 diffID）和 manifest.json 流式写入标准 tar。
func writeDockerSaveStream(w io.Writer, cfgName string, cfgBytes []byte, anchorTag string, cacheRoot *os.Root, layers []proto.DockerPlanLayer) error {
	tw := tar.NewWriter(w)
	now := time.Now()
	if err := tw.WriteHeader(&tar.Header{
		Name:     cfgName,
		Mode:     0o644,
		Size:     int64(len(cfgBytes)),
		ModTime:  now,
		Typeflag: tar.TypeReg,
	}); err != nil {
		return err
	}
	if _, err := tw.Write(cfgBytes); err != nil {
		return err
	}

	layerNames := make([]string, len(layers))
	for i, l := range layers {
		f, fi, err := openNoFollowInRoot(cacheRoot, l.DiffID+".tar.gz")
		if err != nil {
			return fmt.Errorf("打开缓存层 %s 失败：%w", l.DiffID[:12], err)
		}
		if !fi.Mode().IsRegular() {
			_ = f.Close()
			return fmt.Errorf("缓存层 %s 不是普通文件", l.DiffID[:12])
		}
		entry := fmt.Sprintf("layers/%03d-%s.tar.gz", i, l.DiffID)
		layerNames[i] = entry
		if err := tw.WriteHeader(&tar.Header{
			Name:     entry,
			Mode:     0o644,
			Size:     fi.Size(),
			ModTime:  fi.ModTime(),
			Typeflag: tar.TypeReg,
		}); err != nil {
			_ = f.Close()
			return err
		}
		_, copyErr := io.Copy(tw, io.LimitReader(f, fi.Size()))
		_ = f.Close()
		if copyErr != nil {
			return copyErr
		}
	}

	manifest := []struct {
		Config   string   `json:"Config"`
		RepoTags []string `json:"RepoTags"`
		Layers   []string `json:"Layers"`
	}{{
		Config:   cfgName,
		RepoTags: []string{anchorTag},
		Layers:   layerNames,
	}}
	mb, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:     "manifest.json",
		Mode:     0o644,
		Size:     int64(len(mb)),
		ModTime:  now,
		Typeflag: tar.TypeReg,
	}); err != nil {
		return err
	}
	if _, err := tw.Write(mb); err != nil {
		return err
	}
	return tw.Close()
}

// pruneDockerLayerCache 在部署锁保护下按引用计数 + LRU 清理超限的 Docker 层缓存。
// 任何仍保留版本（含其他应用）引用的 diffID 永远不会被删除。
func (a *Agent) pruneDockerLayerCache() {
	cacheDir := a.dockerLayerCacheDir()
	ents, err := os.ReadDir(cacheDir)
	if err != nil || len(ents) == 0 {
		return
	}
	inUse := map[string]bool{}
	appsDir := filepath.Join(a.meta(), "apps")
	if appEnts, err := os.ReadDir(appsDir); err == nil {
		for _, ae := range appEnts {
			if !ae.IsDir() {
				continue
			}
			vdir := filepath.Join(appsDir, ae.Name(), "versions")
			vEnts, err := os.ReadDir(vdir)
			if err != nil {
				continue
			}
			for _, ve := range vEnts {
				if !ve.IsDir() {
					continue
				}
				b, err := os.ReadFile(filepath.Join(vdir, ve.Name(), proto.DockerImageMetaFile))
				if err != nil {
					continue
				}
				var m proto.ReleaseDockerMeta
				if json.Unmarshal(b, &m) != nil {
					continue
				}
				for _, id := range m.LayerDiffIDs {
					inUse[id] = true
				}
				for _, sm := range m.Services {
					for _, id := range sm.LayerDiffIDs {
						inUse[id] = true
					}
				}
			}
		}
	}

	type cacheItem struct {
		diffID string
		path   string
		size   int64
		mtime  time.Time
	}
	var total int64
	var evictable []cacheItem
	presentLayers := map[string]bool{}
	var sidecars []string
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if diffID, ok := strings.CutSuffix(name, ".tar.gz.verified"); ok && zipx.IsSHA256(diffID) {
			sidecars = append(sidecars, diffID)
			continue
		}
		diffID, ok := strings.CutSuffix(name, ".tar.gz")
		if !ok || !zipx.IsSHA256(diffID) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		presentLayers[diffID] = true
		total += fi.Size()
		if !inUse[diffID] {
			evictable = append(evictable, cacheItem{
				diffID: diffID,
				path:   filepath.Join(cacheDir, name),
				size:   fi.Size(),
				mtime:  fi.ModTime(),
			})
		}
	}
	for _, diffID := range sidecars {
		if !presentLayers[diffID] {
			_ = os.Remove(filepath.Join(cacheDir, dockerLayerVerifiedName(diffID)))
		}
	}
	if total <= dockerLayerCacheCap {
		return
	}
	sort.Slice(evictable, func(i, j int) bool { return evictable[i].mtime.Before(evictable[j].mtime) })
	removed := 0
	for _, it := range evictable {
		if total <= dockerLayerCacheCap {
			break
		}
		if os.Remove(it.path) == nil {
			_ = os.Remove(filepath.Join(cacheDir, dockerLayerVerifiedName(it.diffID)))
			total -= it.size
			removed++
		}
	}
	if removed > 0 {
		a.info(proto.EvPrune, "", "已清理 %d 个不再引用的 Docker 层缓存", removed)
	}
}

// dockerContainerName 返回应用当前生效的 Docker 容器名（不停机发布时带槽位后缀 -a / -b）。
func dockerContainerName(s *proto.AppSpec) string {
	if s == nil || s.Docker == nil {
		return ""
	}
	name := s.Docker.Container
	if s.ZD != nil {
		if s.Unit == s.ZD.Slots[1].Unit {
			return name + "-b"
		}
		return name + "-a"
	}
	return name
}

// parseDockerContainerFromUnit 从 Ferry 生成的 systemd 单元中提取 docker run --name 后的容器名。
func parseDockerContainerFromUnit(unitBytes []byte) string {
	for _, l := range strings.Split(string(unitBytes), "\n") {
		l = strings.TrimSpace(l)
		if !strings.HasPrefix(l, "ExecStart=") {
			continue
		}
		if !strings.Contains(l, "docker") || !strings.Contains(l, " run ") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(l, "ExecStart="))
		for i := 0; i < len(fields)-1; i++ {
			if fields[i] == "--name" {
				return strings.Trim(fields[i+1], `"'`)
			}
		}
	}
	return ""
}

// installedRuntimeSpec 根据目标版本实际落盘的元数据与单元文件解析其真实运行态（容器/非容器、Compose 项目、Docker 容器名），
// 避免跨类型变更失败回滚、手工回滚或未部署新配置查状态时误用新配置的容器类型或新容器名。
func (a *Agent) installedRuntimeSpec(s *proto.AppSpec, id string, unitBytes []byte) (proto.AppSpec, error) {
	spec := *s
	if id == "" {
		return spec, nil
	}
	if len(unitBytes) == 0 {
		// 对当前生效版本优先读取实际安装到 systemd 的活动单元文件（双槽发布在槽位 b 运行时，
		// versions/<id>/unit.service 可能仍保存着部署前旧槽位的单元，而实装单元文件才是真实启动命令）。
		if id == a.current(s.Name) && s.Unit != "" {
			if b, err := os.ReadFile(a.unitPath(s.Unit)); err == nil && strings.HasPrefix(string(b), ManagedMarker) {
				unitBytes = b
			}
		}
		if len(unitBytes) == 0 {
			if b, err := os.ReadFile(a.verFile(s.Name, id, "unit.service")); err == nil {
				unitBytes = b
			} else if s.Unit != "" {
				if b, err := os.ReadFile(a.unitPath(s.Unit)); err == nil {
					unitBytes = b
				}
			}
		}
	}
	if exists(a.verFile(s.Name, id, composeCheckFile)) {
		spec.Type = proto.TypeCompose
		spec.Docker = nil
		cs, err := a.installedComposeSpec(&spec, id)
		if err != nil {
			return spec, err
		}
		spec.Compose = cs
		return spec, nil
	}
	if hdr := parseComposeUnitHeader(unitBytes); hdr.Project != "" {
		spec.Type = proto.TypeCompose
		spec.Docker = nil
		var cp proto.ComposeSpec
		if s.Compose != nil && s.Compose.Project == hdr.Project {
			cp = *s.Compose
		} else {
			cp = hdr
		}
		cp.Project = hdr.Project
		spec.Compose = &cp
		return spec, nil
	}
	dm := a.readDockerImageMeta(s.Name, id)
	unitCtr := parseDockerContainerFromUnit(unitBytes)
	isDockerRelease := (dm != nil && len(dm.Services) == 0 && (dm.ImageID != "" || dm.AnchorTag != "" || dm.Container != "")) || unitCtr != ""
	if isDockerRelease {
		spec.Type = proto.TypeDocker
		spec.Compose = nil
		var ds proto.DockerSpec
		if s.Docker != nil {
			ds = *s.Docker
		}
		zdSt, hasZD := a.readZD(s.Name)
		switch {
		case unitCtr != "":
			if spec.ZD != nil {
				suffix := "-a"
				if spec.Unit == spec.ZD.Slots[1].Unit {
					suffix = "-b"
				}
				base, hasSuffix := strings.CutSuffix(unitCtr, suffix)
				matchesZD := hasSuffix && base != "" && ((dm != nil && dm.Container != "" && base == dm.Container) || ((dm == nil || dm.Container == "") && hasZD))
				if matchesZD {
					ds.Container = base
				} else {
					spec.ZD = nil
					ds.Container = unitCtr
				}
			} else {
				ds.Container = unitCtr
			}
		case dm != nil && dm.Container != "":
			ds.Container = dm.Container
			if spec.ZD != nil && !hasZD {
				spec.ZD = nil
			} else if spec.ZD == nil && hasZD && len(zdSt.Units) == 2 {
				if spec.Unit == zdSt.Units[1] {
					ds.Container = dm.Container + "-b"
				} else if spec.Unit == zdSt.Units[0] {
					ds.Container = dm.Container + "-a"
				}
			}
		}
		spec.Docker = &ds
		return spec, nil
	}
	if proto.IsContainer(spec.Type) && len(unitBytes) > 0 {
		// 实装版本既无 compose/docker 元数据，其单元文件也不含容器启动命令：按非容器服务处理。
		spec.Type = proto.TypeBinary
		spec.Docker = nil
		spec.Compose = nil
		return spec, nil
	}
	if spec.Type == proto.TypeCompose && spec.Compose != nil {
		cs, err := a.installedComposeSpec(&spec, id)
		if err != nil {
			return spec, err
		}
		spec.Compose = cs
	}
	return spec, nil
}

// parseNumericUser 解析容器的 --user（如 "1000"、"1000:1000"），仅当为纯数字 UID 时返回 ok=true。
func parseNumericUser(u string) (uid, gid int, ok bool) {
	u = strings.TrimSpace(u)
	if u == "" {
		return 0, 0, false
	}
	us, gs, hasGid := strings.Cut(u, ":")
	n, err := strconv.Atoi(us)
	if err != nil || n < 0 {
		return 0, 0, false
	}
	if !hasGid || gs == "" {
		return n, n, true
	}
	g, err := strconv.Atoi(gs)
	if err != nil || g < 0 {
		return 0, 0, false
	}
	return n, g, true
}

// checkDockerPreflight 预检目标服务器的 Docker / Compose 环境与容器应用特有配置。
// 仅在请求包含至少一个 docker / compose 应用时执行，对现有 6 种原生应用零开销、零影响。
func (a *Agent) checkDockerPreflight(p *proto.Preflight) {
	hasDocker, hasCompose := false, false
	for i := range a.req.Apps {
		switch a.req.Apps[i].Type {
		case proto.TypeDocker:
			hasDocker = true
		case proto.TypeCompose:
			hasDocker, hasCompose = true, true
		}
	}
	if !hasDocker {
		return
	}
	dp := proto.DockerPreflight{}
	if out, err := a.Sys.Shell("command -v docker", 5*time.Second); err != nil || strings.TrimSpace(out) == "" {
		dp.Error = "服务器上未安装 docker 命令"
		p.Problems = append(p.Problems, "缺少 Docker：服务器上未找到 docker 命令，请先安装 Docker Engine")
		p.Docker = &dp
		return
	}
	dp.Installed = true
	if out, err := a.Sys.Shell("docker version --format '{{.Server.Version}}' 2>&1", 10*time.Second); err != nil {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = err.Error()
		}
		dp.Error = msg
		p.Problems = append(p.Problems, fmt.Sprintf("Docker 守护进程不可用：%s（请检查 systemctl status docker）", msg))
		p.Docker = &dp
		return
	} else {
		dp.DaemonOK = true
		dp.Version = strings.TrimSpace(out)
	}
	if out, err := a.Sys.Shell("docker info --format '{{.DockerRootDir}}' 2>/dev/null", 10*time.Second); err == nil {
		dp.RootDir = strings.TrimSpace(out)
		if dp.RootDir != "" {
			dp.RootFreeMB = diskFreeMB(dp.RootDir)
			if dp.RootFreeMB >= 0 && dp.RootFreeMB < 2048 {
				p.Warnings = append(p.Warnings, fmt.Sprintf("Docker 镜像存储目录 %s 所在分区剩余空间不足 2 GB（仅剩 %d MB）", dp.RootDir, dp.RootFreeMB))
			}
		}
	}
	if hasCompose {
		if out, err := a.Sys.Shell("docker compose version --short 2>&1", 10*time.Second); err != nil || strings.TrimSpace(out) == "" {
			msg := strings.TrimSpace(out)
			if msg == "" && err != nil {
				msg = err.Error()
			}
			p.Problems = append(p.Problems, fmt.Sprintf("缺少 Docker Compose v2 插件（docker compose）：%s", msg))
		} else {
			dp.ComposeVersion = strings.TrimSpace(out)
		}
	}
	p.Docker = &dp

	for i := range a.req.Apps {
		s := &a.req.Apps[i]
		if !proto.IsContainer(s.Type) {
			continue
		}
		a.checkUnitSupport(s, p)
		a.checkSandboxPaths(s, p)
		if s.Docker != nil {
			if s.Docker.ExposeWarn {
				p.Warnings = append(p.Warnings, fmt.Sprintf("%s：docker.ports 中包含非回环地址监听，Docker 会通过 iptables 规则直接对外暴露该端口并绕过 ufw / firewalld；如仅本机反代请改为 127.0.0.1:端口:容器端口", s.Name))
			}
			if p.SELinux == "Enforcing" {
				for _, v := range s.Docker.Volumes {
					parts := strings.Split(v, ":")
					if len(parts) >= 2 && strings.HasPrefix(parts[0], "/") {
						hasLabelOpt := false
						if len(parts) == 3 {
							for _, opt := range strings.Split(parts[2], ",") {
								if opt == "z" || opt == "Z" {
									hasLabelOpt = true
									break
								}
							}
						}
						if !hasLabelOpt {
							p.Warnings = append(p.Warnings, fmt.Sprintf("%s：SELinux 为 Enforcing，挂载卷 %s 未带 :z 或 :Z 选项，容器可能无权读写该宿主机目录", s.Name, v))
							break
						}
					}
				}
			}
			own := filepath.ToSlash(a.appDir(s.Name))
			for _, ef := range s.Docker.EnvFiles {
				ef = strings.TrimSpace(ef)
				if ef == "" || ef == own || strings.HasPrefix(ef, own+"/") {
					continue
				}
				if _, err := os.Stat(ef); err != nil {
					p.Problems = append(p.Problems, fmt.Sprintf("%s 的环境变量文件 %s 在服务器上不存在（docker run --env-file 要求文件必须存在）", s.Name, ef))
				}
			}
			if s.Docker.Transfer == proto.DockerTransferRegistry && s.Docker.Pull == proto.DockerPullNever && s.Docker.Image != "" {
				if _, err := a.dockerInspectImage(s.Docker.Image); err != nil {
					p.Problems = append(p.Problems, fmt.Sprintf("%s：docker.pull 为 never，但服务器上尚未存在镜像 %s", s.Name, s.Docker.Image))
				}
			}
		}
		if s.Compose != nil && len(s.Compose.ExposedPorts) > 0 {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s：Compose 文件包含非回环暴露端口（%s），Docker 会绕过 ufw / firewalld 直接对外暴露；如仅本机反代请绑定 127.0.0.1", s.Name, strings.Join(s.Compose.ExposedPorts, "、")))
		}
	}
}

// ensureDockerData 准备容器应用的 versions 目录、sharedDirs（如不停机代理 proxy）及 docker.volumes 中引用的 ${data} 子目录。
func (a *Agent) ensureDockerData(s *proto.AppSpec) (int, error) {
	if err := os.MkdirAll(a.versionsDir(s.Name), 0o755); err != nil {
		return 0, err
	}
	uid, gid := 0, 0
	hasUser := false
	if s.User != "" {
		u, g, err := a.Sys.LookupUser(s.User)
		if err != nil {
			return 0, err
		}
		uid, gid, hasUser = u, g, true
	}
	dirs := append(append([]string{}, s.SharedDirs...), s.ArchiveLogs...)
	dataRoot := a.sharedDir(s.Name)
	dataSlash := filepath.ToSlash(dataRoot)

	// 收集 docker.volumes 中指向 ${data} 的宿主机子路径（不覆盖已存在的普通文件）。
	var volDirs []string
	if s.Docker != nil {
		for _, raw := range s.Docker.Volumes {
			switch {
			case strings.HasPrefix(raw, dataSlash+":"):
				volDirs = append(volDirs, "")
			case strings.HasPrefix(raw, dataSlash+"/"):
				rest := raw[len(dataSlash)+1:]
				if rel, _, ok := strings.Cut(rest, ":"); ok && rel != "" {
					volDirs = append(volDirs, rel)
				}
			}
		}
	}
	if s.Type == proto.TypeCompose || len(dirs) > 0 || len(volDirs) > 0 || strings.Contains(s.UnitText, dataSlash) {
		if err := os.MkdirAll(dataRoot, 0o755); err != nil {
			return 0, err
		}
		if hasUser {
			if err := a.Sys.Lchown(dataRoot, uid, gid); err != nil {
				return 0, err
			}
		}
	}
	for _, d := range dirs {
		mode := os.FileMode(0o755)
		if hasUser {
			mode = 0o750
		}
		if err := ensureSafeDataSubdir(a.Sys, dataRoot, d, mode, uid, gid, hasUser, false); err != nil {
			return 0, fmt.Errorf("sharedDirs 越界或无效：%s：%w", d, err)
		}
	}
	ctrUID, ctrGID, hasCtrUser := 0, 0, false
	if s.Docker != nil {
		ctrUID, ctrGID, hasCtrUser = parseNumericUser(s.Docker.User)
	}
	for _, rel := range volDirs {
		if rel == "" {
			if hasCtrUser {
				_ = a.Sys.Lchown(dataRoot, ctrUID, ctrGID)
			}
			continue
		}
		if strings.Contains(rel, "..") {
			return 0, fmt.Errorf("docker.volumes 路径越界：%s", rel)
		}
		p := filepath.Join(dataRoot, filepath.FromSlash(rel))
		if !within(dataRoot, p) {
			return 0, fmt.Errorf("docker.volumes 路径越界：%s", rel)
		}
		if err := ensureSafeDataSubdir(a.Sys, dataRoot, rel, 0o755, ctrUID, ctrGID, hasCtrUser, true); err != nil {
			return 0, fmt.Errorf("docker.volumes 路径无效：%s：%w", rel, err)
		}
	}
	return gid, nil
}

// dockerImageInspect docker image inspect 的基础元数据。
type dockerImageInspect struct {
	ID   string
	Size int64
	Arch string
	OS   string
}

func (a *Agent) dockerInspectImage(ref string) (dockerImageInspect, error) {
	cmd := "docker image inspect --format '{{.Id}}\t{{.Size}}\t{{.Architecture}}\t{{.Os}}' " + shellQuote(ref) + " 2>&1"
	out, err := a.Sys.Shell(cmd, 15*time.Second)
	if err != nil {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = err.Error()
		}
		return dockerImageInspect{}, fmt.Errorf("%s", msg)
	}
	line := strings.TrimSpace(out)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	parts := strings.Split(line, "\t")
	if len(parts) < 1 || parts[0] == "" {
		return dockerImageInspect{}, fmt.Errorf("无法解析镜像 %s 的元数据", ref)
	}
	info := dockerImageInspect{ID: strings.TrimSpace(parts[0])}
	if len(parts) >= 2 {
		info.Size, _ = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	}
	if len(parts) >= 3 {
		info.Arch = strings.TrimSpace(parts[2])
	}
	if len(parts) >= 4 {
		info.OS = strings.TrimSpace(parts[3])
	}
	return info, nil
}

func dockerPullCmd(ref, platform string) string {
	if platform != "" {
		return "docker pull --platform " + shellQuote(platform) + " " + shellQuote(ref) + " 2>&1"
	}
	return "docker pull " + shellQuote(ref) + " 2>&1"
}

func dockerImageMatchesPlatform(img dockerImageInspect, platform string) bool {
	wantOS, rest, ok := strings.Cut(strings.TrimSpace(platform), "/")
	if !ok || wantOS == "" || rest == "" {
		return true
	}
	wantArch, _, _ := strings.Cut(rest, "/")
	norm := func(arch string) string {
		switch strings.ToLower(strings.TrimSpace(arch)) {
		case "x86_64", "amd64":
			return "amd64"
		case "aarch64", "arm64":
			return "arm64"
		default:
			return strings.ToLower(strings.TrimSpace(arch))
		}
	}
	if img.OS != "" && !strings.EqualFold(img.OS, wantOS) {
		return false
	}
	if wantArch == "" {
		return true
	}
	return img.Arch != "" && norm(img.Arch) == norm(wantArch)
}

// placeDockerRelease 获取或加载 Docker 镜像、打上锚定标签，并在版本目录写入 .ferry-image.env 和 image.json。
func (a *Agent) placeDockerRelease(s *proto.AppSpec, rel proto.ReleaseSpec, stage, tmp, metaDir string) (*proto.ReleaseDockerMeta, error) {
	dr := rel.Docker
	if dr == nil {
		return nil, fmt.Errorf("%s：缺少镜像发布信息", s.Name)
	}
	var img dockerImageInspect
	var err error
	var layerDiffIDs []string

	switch dr.Transfer {
	case proto.DockerTransferRegistry:
		ref := dr.SourceImage
		if ref == "" && s.Docker != nil {
			ref = s.Docker.Image
		}
		if ref == "" {
			return nil, fmt.Errorf("%s：transfer: registry 缺少镜像名", s.Name)
		}
		pull := dr.Pull
		if pull == "" {
			pull = proto.DockerPullAlways
		}
		pullPlatform := ""
		if s.Docker != nil {
			pullPlatform = strings.TrimSpace(s.Docker.Platform)
		}
		switch pull {
		case proto.DockerPullAlways:
			if pullPlatform != "" {
				a.info(proto.EvInfo, s.Name, "拉取镜像 %s（%s）", ref, pullPlatform)
			} else {
				a.info(proto.EvInfo, s.Name, "拉取镜像 %s", ref)
			}
			if out, perr := a.Sys.Shell(dockerPullCmd(ref, pullPlatform), 10*time.Minute); perr != nil {
				return nil, fmt.Errorf("拉取镜像 %s 失败：%s", ref, shortDockerErr(out, perr))
			}
			img, err = a.dockerInspectImage(ref)
		case proto.DockerPullMissing:
			img, err = a.dockerInspectImage(ref)
			if err != nil || (pullPlatform != "" && !dockerImageMatchesPlatform(img, pullPlatform)) {
				if err == nil {
					a.info(proto.EvInfo, s.Name, "本地镜像平台（%s/%s）与目标平台 %s 不一致，重新拉取 %s", img.OS, img.Arch, pullPlatform, ref)
				} else if pullPlatform != "" {
					a.info(proto.EvInfo, s.Name, "本地无此镜像，开始拉取 %s（%s）", ref, pullPlatform)
				} else {
					a.info(proto.EvInfo, s.Name, "本地无此镜像，开始拉取 %s", ref)
				}
				if out, perr := a.Sys.Shell(dockerPullCmd(ref, pullPlatform), 10*time.Minute); perr != nil {
					return nil, fmt.Errorf("拉取镜像 %s 失败：%s", ref, shortDockerErr(out, perr))
				}
				img, err = a.dockerInspectImage(ref)
			}
		case proto.DockerPullNever:
			img, err = a.dockerInspectImage(ref)
			if err != nil {
				return nil, fmt.Errorf("docker.pull 为 never，但服务器上没有镜像 %s：%v", ref, err)
			}
		default:
			return nil, fmt.Errorf("未知的拉取策略 %q", pull)
		}
		if err != nil {
			return nil, fmt.Errorf("读取镜像 %s 信息失败：%v", ref, err)
		}
	case proto.DockerTransferSave:
		anchorTag := proto.DockerAnchorTag(a.req.Project, s.Name, rel.ID)
		img, layerDiffIDs, err = a.loadDockerImageStream(s.Name, stage, dr, anchorTag)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%s：未知的镜像传输方式 %q", s.Name, dr.Transfer)
	}

	if img.OS != "" && img.OS != "linux" {
		return nil, fmt.Errorf("镜像系统为 %s，不是 linux", img.OS)
	}

	anchorTag := proto.DockerAnchorTag(a.req.Project, s.Name, rel.ID)
	if out, err := a.Sys.Shell("docker tag "+shellQuote(img.ID)+" "+shellQuote(anchorTag)+" 2>&1", 30*time.Second); err != nil {
		return nil, fmt.Errorf("为镜像打版本标签 %s 失败：%s", anchorTag, shortDockerErr(out, err))
	}

	// 写入版本目录 .ferry-image.env（供 systemd EnvironmentFile 注入 ${FERRY_IMAGE}）
	envContent := "FERRY_IMAGE=" + img.ID + "\n"
	if err := os.WriteFile(filepath.Join(tmp, proto.DockerImageEnvFile), []byte(envContent), 0o640); err != nil {
		return nil, fmt.Errorf("写入 %s 失败：%w", proto.DockerImageEnvFile, err)
	}

	localID := dr.LocalImageID
	if localID == "" && dr.FastPath {
		localID = dr.ImageID
	}
	containerName := ""
	if s.Docker != nil {
		containerName = s.Docker.Container
	}
	dm := &proto.ReleaseDockerMeta{
		ImageID:      img.ID,
		LocalImageID: localID,
		AnchorTag:    anchorTag,
		Container:    containerName,
		SourceImage:  dr.SourceImage,
		Transfer:     dr.Transfer,
		Arch:         img.Arch,
		ImageSize:    img.Size,
		Layers:       dr.Layers,
		ReusedLayers: dr.ReusedLayers,
		ReusedBytes:  dr.ReusedBytes,
		LayerDiffIDs: layerDiffIDs,
	}
	if dm.Arch == "" {
		dm.Arch = dr.Arch
	}
	if dm.ImageSize == 0 {
		dm.ImageSize = dr.ImageSize
	}
	b, _ := json.MarshalIndent(dm, "", "  ")
	if err := os.WriteFile(filepath.Join(metaDir, proto.DockerImageMetaFile), append(b, '\n'), 0o644); err != nil {
		return nil, fmt.Errorf("写入 %s 失败：%w", proto.DockerImageMetaFile, err)
	}
	return dm, nil
}

// placeContainerFiles 把容器应用的附带文件解到版本目录里，仅校验容器保留文件名。
func (a *Agent) placeContainerFiles(src, dir string, gid int) (map[string]string, error) {
	exec := map[string]bool{}
	sums := map[string]string{}
	var tops []string
	err := extractTar(src, dir, func(name string, h *tar.Header) error {
		if err := proto.CheckContainerExtraFile(name); err != nil {
			return err
		}
		top, _, _ := strings.Cut(name, "/")
		if !slices.Contains(tops, top) {
			tops = append(tops, top)
		}
		if h.Typeflag == tar.TypeReg && h.Mode&0o100 != 0 {
			exec[name] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, top := range tops {
		err := filepath.WalkDir(filepath.Join(dir, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if rel, _ := filepath.Rel(dir, p); d.IsDir() || exec[filepath.ToSlash(rel)] {
				mode = 0o755
			}
			if err := os.Chmod(p, mode); err != nil {
				return err
			}
			if !d.IsDir() {
				if sum, _, err := zipx.FileSHA256(p); err == nil {
					rel, _ := filepath.Rel(dir, p)
					sums[filepath.ToSlash(rel)] = sum
				}
			}
			return a.Sys.Lchown(p, 0, gid)
		})
		if err != nil {
			return nil, err
		}
	}
	return sums, nil
}

// readDockerImageMeta 读取版本元数据目录里的 image.json（不存在时返回 nil）。
func (a *Agent) readDockerImageMeta(app, id string) *proto.ReleaseDockerMeta {
	b, err := os.ReadFile(a.verFile(app, id, proto.DockerImageMetaFile))
	if err != nil {
		return nil
	}
	var m proto.ReleaseDockerMeta
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return &m
}

// checkRollbackDockerImage 回滚停旧服务之前，检查目标版本的镜像是否仍在服务器 dockerd 中。
// 若目标版本没有 image.json（如从旧的非容器版本迁移而来），直接放行。
func (a *Agent) checkRollbackDockerImage(s *proto.AppSpec, to string) error {
	m := a.readDockerImageMeta(s.Name, to)
	if m == nil {
		return nil
	}
	if m.ImageID != "" {
		if _, err := a.dockerInspectImage(m.ImageID); err != nil {
			return fmt.Errorf("无法回滚到 %s：目标版本所需的镜像 %s（%s）在服务器上已不存在（可能已被手动清理），当前版本未改动", to, shortDigest(m.ImageID), m.SourceImage)
		}
	}
	for svc, sm := range m.Services {
		if sm.ImageID == "" {
			continue
		}
		if _, err := a.dockerInspectImage(sm.ImageID); err != nil {
			return fmt.Errorf("无法回滚到 %s：服务 %s 所需的镜像 %s 在服务器上已不存在，当前版本未改动", to, svc, shortDigest(sm.ImageID))
		}
	}
	return nil
}

// pruneDockerRelease 删除旧版本时，仅按该版本专属锚定标签执行 docker rmi（借助 dockerd 引用计数，绝不误删其他版本或应用共用的镜像）。
func (a *Agent) pruneDockerRelease(s *proto.AppSpec, id string) {
	m := a.readDockerImageMeta(s.Name, id)
	if m == nil {
		return
	}
	rmi := func(tag string) {
		if tag == "" {
			return
		}
		out, err := a.Sys.Shell("docker rmi "+shellQuote(tag)+" 2>&1", 30*time.Second)
		if err != nil {
			lower := strings.ToLower(out)
			if strings.Contains(lower, "no such image") || strings.Contains(lower, "image is being used") || strings.Contains(lower, "conflict") {
				return
			}
			a.warn(proto.EvPrune, s.Name, "清理旧版本镜像标签 %s 失败：%s", tag, shortDockerErr(out, err))
		}
	}
	rmi(m.AnchorTag)
	for _, sm := range m.Services {
		rmi(sm.AnchorTag)
	}
}

// dockerContainerInfo 单个容器的安全只读状态（严格不读取 .Config.Env，杜绝密钥泄露）。
type dockerContainerInfo struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Image        string `json:"image"`
	ConfigImage  string `json:"configImage"`
	RestartCount int    `json:"restartCount"`
	NetworkMode  string `json:"networkMode"`
	State        struct {
		Status     string `json:"Status"`
		Running    bool   `json:"Running"`
		OOMKilled  bool   `json:"OOMKilled"`
		ExitCode   int    `json:"ExitCode"`
		Error      string `json:"Error"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
		Health     *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"state"`
	Ports map[string][]struct {
		HostIP   string `json:"HostIp"`
		HostPort string `json:"HostPort"`
	} `json:"ports"`
	Mounts []struct {
		Type        string `json:"Type"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"mounts"`
}

func (c *dockerContainerInfo) listenAddrs() []string {
	var out []string
	seen := map[string]bool{}
	for key, bindings := range c.Ports {
		_, protoName, _ := strings.Cut(key, "/")
		suffix := ""
		if protoName != "" && protoName != "tcp" {
			suffix = "/" + protoName
		}
		for _, b := range bindings {
			if b.HostPort == "" {
				continue
			}
			host := b.HostIP
			switch host {
			case "", "0.0.0.0", "::", "[::]":
				host = "*"
			}
			if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
				host = "[" + host + "]"
			}
			addr := host + ":" + b.HostPort + suffix
			if !seen[addr] {
				seen[addr] = true
				out = append(out, addr)
			}
		}
	}
	sort.Strings(out)
	return out
}

// inspectDockerContainer 查询单个容器的运行信息（显式模板，绝不读取 .Config.Env）。
const dockerInspectTmpl = `{"id":{{json .Id}},"name":{{json .Name}},"image":{{json .Image}},"configImage":{{json .Config.Image}},"state":{{json .State}},"restartCount":{{.RestartCount}},"networkMode":{{json .HostConfig.NetworkMode}},"ports":{{json .NetworkSettings.Ports}},"mounts":{{json .Mounts}}}`

func (a *Agent) inspectDockerContainer(name string) (*dockerContainerInfo, error) {
	if name == "" {
		return nil, fmt.Errorf("容器名为空")
	}
	cmd := "docker inspect --type container --format " + shellQuote(dockerInspectTmpl) + " " + shellQuote(name) + " 2>/dev/null"
	out, err := a.Sys.Shell(cmd, 5*time.Second)
	if err != nil || strings.TrimSpace(out) == "" {
		if err == nil {
			err = fmt.Errorf("容器 %s 不存在", name)
		}
		return nil, err
	}
	var info dockerContainerInfo
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// checkDockerContainerHealth 校验单个 Docker 容器的实际运行与健康状态。
// starting 返回 true 表示容器正在运行但内建 HEALTHCHECK 尚处于启动宽限期（starting）。
func checkDockerContainerHealth(info *dockerContainerInfo, err error) (ok, starting bool, problem string) {
	if err != nil || info == nil {
		return false, false, "无法确认容器运行状态"
	}
	status := strings.ToLower(strings.TrimSpace(info.State.Status))
	if !info.State.Running || (status != "" && status != "running") {
		if info.State.OOMKilled {
			return false, false, fmt.Sprintf("容器已因 OOM 退出（%s，退出码 %d）", info.State.Status, info.State.ExitCode)
		}
		return false, false, fmt.Sprintf("容器未运行（%s，退出码 %d）", info.State.Status, info.State.ExitCode)
	}
	if info.State.Health != nil {
		switch strings.ToLower(strings.TrimSpace(info.State.Health.Status)) {
		case "", "none", "healthy":
			return true, false, ""
		case "starting":
			return false, true, "容器健康检查启动中（starting）"
		case "unhealthy":
			return false, false, "容器健康检查未通过（unhealthy）"
		default:
			return false, false, fmt.Sprintf("容器健康状态异常（%s）", info.State.Health.Status)
		}
	}
	return true, false, ""
}

// inspectDockerContainers 批量一次 docker inspect 查询多个容器信息，避免多容器应用 status() 反复启动子进程。
// 即使其中某个容器不存在导致退出码非 0，仍解析其余已返回的有效 JSON 行。
func (a *Agent) inspectDockerContainers(names []string) map[string]*dockerContainerInfo {
	if len(names) == 0 {
		return nil
	}
	var args []string
	seen := map[string]bool{}
	for _, n := range names {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		args = append(args, shellQuote(n))
	}
	if len(args) == 0 {
		return nil
	}
	cmd := "docker inspect --type container --format " + shellQuote(dockerInspectTmpl) + " " + strings.Join(args, " ") + " 2>/dev/null"
	out, _ := a.Sys.Shell(cmd, 8*time.Second)
	if strings.TrimSpace(out) == "" {
		return nil
	}
	res := make(map[string]*dockerContainerInfo, len(args))
	for _, line := range splitLines(out) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var info dockerContainerInfo
		if json.Unmarshal([]byte(line), &info) != nil {
			continue
		}
		key := strings.TrimPrefix(info.Name, "/")
		if key != "" {
			cp := info
			res[key] = &cp
		}
	}
	return res
}

// dockerPortCheckOwner 检查占用 port 的容器是否属于 mine 中的 Ferry 单元（或另一个 Ferry 托管容器）。
// 仅在 portBusy 确认占用方是 docker.service 或容器时才调用，对非容器端口零开销。
func (a *Agent) dockerPortCheckOwner(port int, ctr string, mine []string) (ownedByMine bool, ferryOwnerMsg string) {
	const cmd = `docker ps --filter "label=dev.ferry.managed=true" --no-trunc --format '{{.ID}}	{{.Label "dev.ferry.unit"}}	{{.Label "dev.ferry.project"}}	{{.Label "dev.ferry.app"}}	{{.Ports}}' 2>/dev/null`
	out, err := a.Sys.Shell(cmd, 5*time.Second)
	if err != nil || strings.TrimSpace(out) == "" {
		return false, ""
	}
	portStr := strconv.Itoa(port)
	for _, line := range splitLines(out) {
		parts := strings.Split(line, "\t")
		if len(parts) < 5 {
			continue
		}
		id, unit, proj, app, ports := parts[0], parts[1], parts[2], parts[3], parts[4]
		matched := false
		if ctr != "" && (id == ctr || strings.HasPrefix(id, ctr) || strings.HasPrefix(ctr, id)) {
			matched = true
		}
		if !matched {
			for _, addr := range dockerPorts(ports) {
				if portNum(addr) == port {
					matched = true
					break
				}
			}
		}
		if !matched && strings.Contains(ports, ":"+portStr+"->") {
			matched = true
		}
		if !matched {
			continue
		}
		if unit != "" && slices.Contains(mine, unit) {
			return true, ""
		}
		if app != "" && unit != "" {
			return false, fmt.Sprintf("端口 %d 已被 Ferry 部署的容器应用 %s（项目 %s，服务 %s）占用", port, app, proj, unit)
		}
	}
	return false, ""
}

// dockerSpecPorts 提取 docker.ports 或 compose.exposedPorts 中声明的宿主机端口号列表。
func dockerSpecPorts(s *proto.AppSpec) []int {
	var out []int
	add := func(p int) {
		if p > 0 && p < 65536 && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	extract := func(raw string) {
		base, _, _ := strings.Cut(strings.TrimSpace(raw), "/")
		// 兼容 [::1]:8080:8080 或 127.0.0.1:8080:8080 或 8080:8080
		if strings.HasPrefix(base, "[") {
			if end := strings.IndexByte(base, ']'); end > 0 && end+2 < len(base) {
				base = base[end+2:]
			}
		}
		parts := strings.Split(base, ":")
		switch len(parts) {
		case 2:
			if p, err := strconv.Atoi(parts[0]); err == nil {
				add(p)
			}
		case 3:
			if p, err := strconv.Atoi(parts[1]); err == nil {
				add(p)
			}
		}
	}
	if s.Docker != nil {
		for _, raw := range s.Docker.Ports {
			extract(raw)
		}
	}
	if s.Compose != nil {
		for _, raw := range s.Compose.ExposedPorts {
			extract(raw)
		}
	}
	return out
}

// dockerDiagHints 容器启动失败时的补充诊断提示（OOMKilled、退出码、Docker 错误、Compose 子服务异常）。
func (a *Agent) dockerDiagHints(s *proto.AppSpec) []string {
	if s.Type == proto.TypeCompose {
		return a.composeDiagHints(s)
	}
	if s.Type != proto.TypeDocker || s.Docker == nil {
		return nil
	}
	info, err := a.inspectDockerContainer(dockerContainerName(s))
	if err != nil {
		return nil
	}
	var out []string
	if info.State.OOMKilled {
		out = append(out, fmt.Sprintf("（容器 %s 因内存超限被 OOM 杀死，ExitCode %d；请调大内存限制或排查内存泄漏）", dockerContainerName(s), info.State.ExitCode))
	} else if info.State.ExitCode != 0 && !info.State.Running {
		out = append(out, fmt.Sprintf("（容器 %s 已退出，状态 %s，ExitCode %d）", dockerContainerName(s), info.State.Status, info.State.ExitCode))
	}
	if info.State.Error != "" {
		out = append(out, "（Docker 错误："+info.State.Error+"）")
	}
	return out
}

// dockerRuntimeDetails 填充 appinfo 中 type: docker 的运行环境字段（绝不读取 .Config.Env）。
func (a *Agent) dockerRuntimeDetails(s *proto.AppSpec, f *infoFields, r *proto.AppInfo) {
	f.add("运行环境", "Docker 容器")
	ctr := dockerContainerName(s)
	f.add("容器名", ctr)
	if s.Docker != nil {
		if s.Docker.Image != "" {
			f.add("配置镜像", s.Docker.Image)
		}
		mode := "增量层传输（save）"
		if s.Docker.Transfer == proto.DockerTransferRegistry {
			mode = "镜像仓库拉取（" + s.Docker.Pull + "）"
		}
		f.add("镜像交付方式", mode)
		if s.Docker.Network != "" {
			f.add("容器网络", s.Docker.Network)
		}
		if s.Docker.User != "" {
			f.add("容器内用户", s.Docker.User)
		}
	}
	if cur := a.current(s.Name); cur != "" {
		if m := a.readDockerImageMeta(s.Name, cur); m != nil {
			f.add("部署镜像 ID", m.ImageID)
			f.add("版本锚定标签", m.AnchorTag)
			f.add("镜像架构", m.Arch)
			if m.ImageSize > 0 {
				f.add("镜像大小", sizeText(m.ImageSize))
			}
			if m.Layers > 0 {
				f.add("镜像层复用", fmt.Sprintf("共 %d 层，复用缓存 %d 层（省去 %s）", m.Layers, m.ReusedLayers, sizeText(m.ReusedBytes)))
			}
		}
	}
	if info, err := a.inspectDockerContainer(ctr); err == nil {
		f.add("容器 ID", shortID(info.ID))
		state := info.State.Status
		if info.State.Health != nil && info.State.Health.Status != "" {
			state += "（" + info.State.Health.Status + "）"
		}
		f.add("容器状态", state)
		if info.State.OOMKilled {
			f.add("OOM 记录", "是（容器曾因内存超限被杀）")
		}
		if !info.State.Running && info.State.ExitCode != 0 {
			f.add("上次退出码", strconv.Itoa(info.State.ExitCode))
		}
		if info.RestartCount > 0 {
			f.add("容器重启次数", strconv.Itoa(info.RestartCount))
		}
		if info.NetworkMode != "" {
			f.add("实际网络模式", info.NetworkMode)
		}
		if listen := info.listenAddrs(); len(listen) > 0 {
			f.add("容器端口映射", strings.Join(listen, "\n"))
		}
		for _, m := range info.Mounts {
			if m.Type == "bind" {
				rw := "rw"
				if !m.RW {
					rw = "ro"
				}
				f.path("挂载 "+m.Destination+"（"+rw+"）", m.Source)
			} else if m.Type == "volume" {
				f.add("命名卷 "+m.Destination, m.Source)
			}
		}
	} else if r.Status.Current != nil {
		r.Notes = append(r.Notes, "未能查询到正在运行的容器 "+ctr+"（容器可能已停止或尚未启动）。")
	}
}

func shortDockerErr(out string, err error) string {
	lines := splitLines(strings.TrimSpace(out))
	if len(lines) > 0 {
		msg := strings.Join(lines[max(0, len(lines)-4):], " | ")
		if len(msg) > 400 {
			msg = msg[len(msg)-400:]
		}
		return msg
	}
	if err != nil {
		return err.Error()
	}
	return "未知错误"
}

func shortDigest(d string) string {
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) > 12 {
		return "sha256:" + d[:12]
	}
	return d
}
