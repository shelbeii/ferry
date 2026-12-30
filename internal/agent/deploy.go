package agent

import (
	"archive/tar"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

const staleIncoming = 12 * time.Hour

// ---------------------------------------------------------------- prepare

// prepare 创建本次的上传目录（交给 SSH 登录用户，便于非 root 用 SFTP 上传），
// 按需从各 Java 应用的当前版本抽取依赖，返回已缓存的依赖列表。
func (a *Agent) prepare() int {
	if err := a.ensureMeta(); err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	a.cleanIncoming()
	id := a.Sys.Now().Format("20060102-150405") + "-" + randHex(4)
	stage := filepath.Join(a.incomingDir(), id)
	if err := os.Mkdir(stage, 0o700); err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	ready := false
	defer func() {
		if !ready {
			a.finishUpload(stage)
		}
	}()
	// sudo 执行时把上传目录交给登录用户
	if uid, err := strconv.Atoi(os.Getenv("SUDO_UID")); err == nil && uid != 0 {
		gid, _ := strconv.Atoi(os.Getenv("SUDO_GID"))
		if err := a.Sys.Lchown(stage, uid, gid); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
	}
	out := proto.Prepared{Stage: stage}
	if a.req.Seed {
		if err := a.ensureUploadCache(stage); err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		for _, s := range a.req.Apps {
			if s.Type != proto.TypeJava {
				continue
			}
			out.Seeded += a.seedFrom(s, a.uploadCacheDir(stage))
		}
		if out.Seeded > 0 {
			a.info(proto.EvCache, "", "从服务器现有版本抽取了 %d 个依赖", out.Seeded)
		}
	}
	if a.req.Sites {
		for _, s := range a.req.Apps {
			if s.Type != proto.TypeStatic {
				continue
			}
			if files := a.siteFiles(s.Name); files != nil {
				if out.Sites == nil {
					out.Sites = map[string][]proto.SiteFile{}
				}
				out.Sites[s.Name] = files
			}
		}
	}
	if len(a.req.DockerImages) > 0 {
		out.DockerHaveImages = a.checkDockerHaveImages(a.req.DockerImages)
	}
	if a.req.DockerLayers {
		out.DockerLayers = a.listDockerLayerCache()
	}
	ents, _ := os.ReadDir(a.uploadCacheDir(stage))
	for _, e := range ents {
		n := e.Name()
		if strings.HasSuffix(n, ".jar") && zipx.IsSHA256(strings.TrimSuffix(n, ".jar")) {
			out.Libs = append(out.Libs, strings.TrimSuffix(n, ".jar"))
		}
	}
	ready = true
	return a.result(proto.CodeOK, "", out)
}

// seedFrom 为本次上传抽取依赖：当前版本，以及还没切换过去的最新版本
// （比如第一次部署失败留下的：改好配置再部署时只传变了的部分）。
func (a *Agent) seedFrom(s proto.AppSpec, cache string) int {
	n := 0
	cur := a.current(s.Name)
	if cur != "" {
		n += a.seedRelease(s, cur, cache)
	}
	if ids := a.listReleases(s.Name); len(ids) > 0 && ids[0] != cur {
		n += a.seedRelease(s, ids[0], cache)
	}
	return n
}

func (a *Agent) seedRelease(s proto.AppSpec, cur, cache string) int {
	dir := a.releaseDir(s.Name, cur)
	if _, err := os.Stat(filepath.Join(dir, s.FileName)); err != nil {
		return 0
	}
	n, err := zipx.ExtractLibs(filepath.Join(dir, s.FileName), cache)
	if err != nil {
		a.warn(proto.EvCache, s.Name, "抽取依赖失败（本次多传一些）：%v", err)
		return n
	}
	return n
}

func (a *Agent) cleanIncoming() {
	ents, _ := os.ReadDir(a.incomingDir())
	for _, e := range ents {
		fi, err := e.Info()
		if err == nil && reID.MatchString(e.Name()) && a.Sys.Now().Sub(fi.ModTime()) > staleIncoming {
			a.finishUpload(filepath.Join(a.incomingDir(), e.Name()))
		}
	}
	// 进程退出在删除上传目录与删除缓存之间：下次 prepare 补清理孤立缓存。
	caches, _ := os.ReadDir(a.cacheRootDir())
	for _, e := range caches {
		if !reID.MatchString(e.Name()) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(a.incomingDir(), e.Name())); os.IsNotExist(err) {
			os.RemoveAll(filepath.Join(a.cacheRootDir(), e.Name()))
		}
	}
	// 旧版本的全局依赖缓存已不再使用；有旧上传待处理时留到下一次再清理。
	if active, err := os.ReadDir(a.incomingDir()); err == nil && len(active) == 0 {
		os.RemoveAll(filepath.Join(a.cacheRootDir(), "lib"))
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

// ---------------------------------------------------------------- deploy

func (a *Agent) deploy() int {
	req := a.req
	stage := filepath.Clean(req.Stage)
	if filepath.Dir(stage) != a.incomingDir() {
		return a.result(proto.CodeBadInput, "上传目录不在 "+a.incomingDir()+" 下："+req.Stage, nil)
	}
	defer a.finishUpload(stage) // 成功、失败、校验失败或拿不到锁，都清理本次上传及依赖。
	if len(req.Releases) != len(req.Apps) {
		return a.result(proto.CodeBadInput, "releases 与 apps 数量不一致", nil)
	}
	rels := map[string]proto.ReleaseSpec{}
	for _, r := range req.Releases {
		if !reID.MatchString(r.ID) {
			return a.result(proto.CodeBadInput, "版本信息无效："+r.App, nil)
		}
		if r.Docker == nil && r.Compose == nil {
			if !reSafe.MatchString(r.File) || !zipx.IsSHA256(r.SHA256) {
				return a.result(proto.CodeBadInput, "版本信息无效："+r.App, nil)
			}
		} else {
			if r.Docker != nil && r.Docker.Transfer == proto.DockerTransferSave && !r.Docker.FastPath {
				if !reSafe.MatchString(r.Docker.Plan) || !zipx.IsSHA256(r.Docker.PlanSHA256) {
					return a.result(proto.CodeBadInput, "Docker 镜像计划信息无效："+r.App, nil)
				}
			}
			if r.Compose != nil {
				if !reSafe.MatchString(r.Compose.Bundle) || !zipx.IsSHA256(r.Compose.BundleSHA256) {
					return a.result(proto.CodeBadInput, "Compose 配置包信息无效："+r.App, nil)
				}
				for svc, dr := range r.Compose.Services {
					if dr.Transfer == proto.DockerTransferSave && !dr.FastPath {
						if !reSafe.MatchString(dr.Plan) || !zipx.IsSHA256(dr.PlanSHA256) {
							return a.result(proto.CodeBadInput, fmt.Sprintf("Compose 子服务镜像计划信息无效：%s/%s", r.App, svc), nil)
						}
					}
				}
			}
		}
		if (r.Plan != "" && !reSafe.MatchString(r.Plan)) || (r.Pack != "" && !reSafe.MatchString(r.Pack)) ||
			(r.Files != "" && !reSafe.MatchString(r.Files)) || (r.Site != "" && !reSafe.MatchString(r.Site)) {
			return a.result(proto.CodeBadInput, "增量或附加文件名无效："+r.App, nil)
		}
		rels[r.App] = r
	}
	for _, s := range req.Apps {
		r, ok := rels[s.Name]
		if !ok {
			return a.result(proto.CodeBadInput, "缺少版本信息："+s.Name, nil)
		}
		switch {
		case s.Type == proto.TypeDocker && r.Docker == nil:
			return a.result(proto.CodeBadInput, "缺少 Docker 镜像发布信息："+s.Name, nil)
		case s.Type == proto.TypeCompose && r.Compose == nil:
			return a.result(proto.CodeBadInput, "缺少 Compose 发布信息："+s.Name, nil)
		case !proto.IsContainer(s.Type) && (!reSafe.MatchString(r.File) || !zipx.IsSHA256(r.SHA256)):
			return a.result(proto.CodeBadInput, "版本信息无效："+s.Name, nil)
		}
	}
	if _, err := os.Stat(stage); err != nil {
		return a.result(proto.CodeBadInput, "上传目录不存在："+stage, nil)
	}

	unlock, err := a.lock(time.Duration(req.LockWaitSec) * time.Second)
	if errors.Is(err, ErrLocked) {
		return a.result(proto.CodeLocked, err.Error(), nil)
	}
	if err != nil {
		return a.result(proto.CodeFailed, "加锁失败："+err.Error(), nil)
	}
	defer unlock()

	if err := a.verifyStage(stage, req.Apps, rels); err != nil {
		a.fail(proto.EvAbort, "", "%v；未改动任何应用", err)
		return a.result(proto.CodeVerify, err.Error(), nil)
	}

	var out proto.DeployOutcome
	failed := ""
	var skipped []string
	for i := range req.Apps {
		s := &req.Apps[i]
		rel := rels[s.Name]
		if failed != "" {
			skipped = append(skipped, s.Name)
			out.Apps = append(out.Apps, proto.AppOutcome{App: s.Name, Release: rel.ID, Result: "SKIPPED"})
			continue
		}
		o := a.deployOne(s, rel, stage)
		out.Apps = append(out.Apps, o)
		if o.Result != "OK" {
			failed = s.Name
		}
	}
	if failed != "" {
		out.SELinux = a.lastSELinux
		if len(skipped) > 0 {
			a.fail(proto.EvAbort, strings.Join(skipped, ","), "因 %s 失败未部署，保持原版本", failed)
		}
		return a.result(proto.CodeFailed, failed+" 部署失败", out)
	}
	return a.result(proto.CodeOK, "", out)
}

// verifyStage 收下新依赖、拼装增量文件、核对全部文件的 sha256 与大小。任何一步失败都不动应用。
func (a *Agent) verifyStage(stage string, apps []proto.AppSpec, rels map[string]proto.ReleaseSpec) error {
	if err := a.ensureUploadCache(stage); err != nil {
		return err
	}
	libs := filepath.Join(stage, "libs")
	if ents, err := os.ReadDir(libs); err == nil {
		for _, e := range ents {
			sha := strings.TrimSuffix(e.Name(), ".jar")
			if !zipx.IsSHA256(sha) || !strings.HasSuffix(e.Name(), ".jar") {
				return fmt.Errorf("上传的依赖文件名无效：%s", e.Name())
			}
			src := filepath.Join(libs, e.Name())
			got, _, err := zipx.FileSHA256(src)
			if err != nil || got != sha {
				return fmt.Errorf("上传的依赖 %s 校验失败", sha[:12])
			}
			dst := filepath.Join(a.uploadCacheDir(stage), e.Name())
			if _, err := os.Stat(dst); err == nil {
				os.Remove(src)
				continue
			}
			if err := moveFile(src, dst); err != nil {
				return err
			}
			os.Chmod(dst, 0o644)
		}
	}
	for _, s := range apps {
		r := rels[s.Name]
		if r.Plan == "" {
			continue
		}
		a.info(proto.EvAssemble, s.Name, "%s", r.File)
		plan := filepath.Join(stage, r.Plan)
		pack := filepath.Join(stage, r.Pack)
		if err := zipx.Assemble(plan, pack, filepath.Join(stage, r.File), a.cachedLib); err != nil {
			a.purgeBadLibs(plan)
			return fmt.Errorf("%s 拼装失败：%v", s.Name, err)
		}
		if got, _, err := zipx.FileSHA256(filepath.Join(stage, r.File)); err == nil && got != r.SHA256 {
			a.purgeBadLibs(plan)
		}
		os.Remove(plan)
		os.Remove(pack)
	}
	for _, s := range apps {
		r := rels[s.Name]
		if !proto.IsContainer(s.Type) {
			p := filepath.Join(stage, r.File)
			got, size, err := zipx.FileSHA256(p)
			if err != nil {
				return fmt.Errorf("%s 缺少上传文件 %s", s.Name, r.File)
			}
			if size != r.Size {
				return fmt.Errorf("%s 文件大小不一致（%d ≠ %d）", s.Name, size, r.Size)
			}
			if got != r.SHA256 {
				return fmt.Errorf("%s sha256 不一致，文件在传输中损坏", s.Name)
			}
			a.info(proto.EvVerify, s.Name, "%s", got[:12])
		}
		if r.Files == "" {
			continue
		}
		if s.Type != proto.TypeJava && s.Type != proto.TypeBinary && !proto.IsContainer(s.Type) {
			return fmt.Errorf("%s：附带文件只用于 java、binary、docker、compose", s.Name)
		}
		got, size, err := zipx.FileSHA256(filepath.Join(stage, r.Files))
		if err != nil {
			return fmt.Errorf("%s 缺少上传文件 %s", s.Name, r.Files)
		}
		if size != r.FilesSize || got != r.FilesSHA256 {
			return fmt.Errorf("%s 的附带文件校验失败，文件在传输中损坏", s.Name)
		}
	}
	// 静态站点只传了变化的文件：在上传目录里拼出完整站点并逐个核对
	for _, s := range apps {
		r := rels[s.Name]
		if r.Site == "" {
			continue
		}
		if s.Type != proto.TypeStatic {
			return fmt.Errorf("%s：文件清单只用于静态站点", s.Name)
		}
		if got, _, err := zipx.FileSHA256(filepath.Join(stage, r.Site)); err != nil || got != r.SiteSHA256 {
			return fmt.Errorf("%s 的文件清单校验失败，文件在传输中损坏", s.Name)
		}
		if r.SiteDelta {
			if err := a.assembleSite(s, stage, r); err != nil {
				return fmt.Errorf("%s 拼装站点失败：%v", s.Name, err)
			}
		}
	}
	if err := a.verifyDockerStage(stage, apps, rels); err != nil {
		return err
	}
	if err := a.verifyComposeStage(stage, apps, rels); err != nil {
		return err
	}
	return nil
}

func (a *Agent) cachedLib(sha string) string {
	return filepath.Join(a.uploadCacheDir(a.req.Stage), sha+".jar")
}

// purgeBadLibs 拼装失败时逐个核对计划用到的缓存依赖，删掉内容与文件名（sha256）不符的，下次不再复用。
func (a *Agent) purgeBadLibs(plan string) {
	f, err := os.Open(plan)
	if err != nil {
		return
	}
	steps, _ := zipx.ParsePlan(f)
	f.Close()
	for _, s := range steps {
		if s.Raw {
			continue
		}
		p := a.cachedLib(s.SHA256)
		got, _, err := zipx.FileSHA256(p)
		if err == nil && got != s.SHA256 {
			os.Remove(p)
			a.warn(proto.EvCache, "", "缓存依赖 %s 已损坏，已删除", s.SHA256[:12])
		}
	}
}

// ---------------------------------------------------------------- 单个应用

// isService 由 systemd 运行的应用：java、binary、目录类服务、容器类应用，以及由 Ferry 的 nginx 运行的静态站点。
func isService(s *proto.AppSpec) bool {
	return s.Type == proto.TypeJava || s.Type == proto.TypeBinary || proto.DirService(s.Type) || proto.IsContainer(s.Type) || servedStatic(s)
}

// servedStatic 由 Ferry 提供的 nginx 运行的静态站点（static.port）。
func servedStatic(s *proto.AppSpec) bool { return s.Type == proto.TypeStatic && s.Unit != "" }

func isRunning(p UnitProps) bool {
	return p.Active == "active" || p.Active == "activating" || p.Active == "reloading"
}

// deployOne 放置新版本 → 切换 → 启动 → 等待就绪；失败时回滚该应用。
func (a *Agent) deployOne(s *proto.AppSpec, rel proto.ReleaseSpec, stage string) proto.AppOutcome {
	o := proto.AppOutcome{App: s.Name, Release: rel.ID}
	if s.Hooks != nil {
		for _, h := range s.Hooks.BeforeSwitch {
			if h.Once && !h.Optional {
				o.BeforeOnce = "not-started"
				break
			}
		}
	}
	failNow := func(err error) proto.AppOutcome {
		a.fail(proto.EvFail, s.Name, "%v", err)
		o.Result, o.Msg = "FAILED", err.Error()
		a.addHistory(proto.HistoryEntry{Action: "deploy", App: s.Name, Release: rel.ID, Result: o.Result,
			Commit: rel.Meta.Commit, SHA256: rel.SHA256, Msg: o.Msg, BeforeOnce: o.BeforeOnce})
		return o
	}
	if err := a.ensureAppRoot(s.Name); err != nil {
		return failNow(err)
	}
	if err := a.reconcileZD(s); err != nil {
		return failNow(err)
	}
	a.applySlot(s)
	prev, err := a.deploymentBaseline(s.Name)
	if err != nil {
		return failNow(err)
	}
	baseline := prev
	if baseline == "" && a.hasLegacy(s) {
		baseline = LegacyID
	}
	o.Previous = &baseline
	gid := 0
	if proto.IsContainer(s.Type) {
		g, err := a.ensureDockerData(s)
		if err != nil {
			return failNow(err)
		}
		gid = g
	} else if isService(s) {
		uid, g, err := a.Sys.LookupUser(s.User)
		if err != nil {
			return failNow(err)
		}
		gid = g
		if err := a.ensureShared(s, uid, gid); err != nil {
			return failNow(err)
		}
	}
	if err := a.placeRelease(s, rel, stage, gid); err != nil {
		return failNow(err)
	}
	if s.Type == proto.TypeDotnet {
		if err := a.checkDotnetRelease(s.UnitText, a.runningDir(s.Name), a.releaseDir(s.Name, rel.ID)); err != nil {
			a.markFailed(s.Name, rel.ID)
			return failNow(err)
		}
	}
	a.info(proto.EvRelease, s.Name, "%s（上一版本 %s）", rel.ID, orNone(prev))
	if s.Hooks != nil {
		// 切换前的命令（如数据库迁移）：失败时不切换，线上照旧
		ph := hookPhase{name: "beforeSwitch", label: "切换前的命令", dir: a.releaseDir(s.Name, rel.ID), beforeOnce: &o.BeforeOnce}
		if err := a.runHooks(s, ph, s.Hooks.BeforeSwitch, rel.ID, prev); err != nil {
			a.markFailed(s.Name, rel.ID)
			if prev != "" {
				return failNow(fmt.Errorf("%v；没有切换，线上还是 %s", err, prev))
			}
			return failNow(fmt.Errorf("%v；没有切换", err))
		}
	}

	var res, msg string
	a.readySec = 0
	if isService(s) {
		if s.ZD != nil {
			res, msg = a.zdSwitch(s, rel.ID, prev, true)
		} else {
			if err := a.leaveZD(s); err != nil {
				return failNow(err)
			}
			res, msg = a.switchService(s, rel.ID, prev)
		}
		a.finishLogArchives(s)
	} else {
		res, msg = a.switchStatic(s, rel.ID, prev)
	}
	o.Result, o.Msg = res, msg
	var errLines *int
	if res == "OK" && isService(s) && a.readySec > 0 {
		o.ReadySec, o.PrevReadySec = a.readySec, a.lastReadySec(s.Name)
		a.compareReady(s.Name, o.ReadySec, o.PrevReadySec)
		n := a.errorLines
		errLines = &n
		o.ErrorLines, o.PrevErrorLines = n, a.lastErrorLines(s.Name)
		a.compareErrors(s.Name, o.ErrorLines, o.PrevErrorLines)
	}
	a.addHistory(proto.HistoryEntry{Action: "deploy", App: s.Name, Release: rel.ID, Result: res,
		Commit: rel.Meta.Commit, SHA256: rel.SHA256, Msg: msg, ReadySec: o.ReadySec, ErrorLines: errLines, BeforeOnce: o.BeforeOnce})
	if res == "OK" {
		if s.Type != proto.TypeStatic && s.ZD == nil {
			a.applyBackendHTTPS(s, 0)
		}
		if baseline == "" && a.hasLegacy(s) {
			baseline = LegacyID
		}
		a.pruneReleases(s, prev)
		a.dropEmptyData(s)
	}
	return o
}

func orNone(s string) string {
	if s == "" {
		return "无"
	}
	return s
}

// ensureShared 创建 data 目录与 sharedDirs（归运行用户）；用不到 data 时不建。
func (a *Agent) ensureShared(s *proto.AppSpec, uid, gid int) error {
	if err := os.MkdirAll(a.versionsDir(s.Name), 0o755); err != nil {
		return err
	}
	dirs := append(append([]string{}, s.SharedDirs...), s.ArchiveLogs...)
	// data 只在用到时才建：sharedDirs、或单元文件里写了它（如工作目录）
	if len(dirs) == 0 && !strings.Contains(s.UnitText, filepath.ToSlash(a.sharedDir(s.Name))) {
		return nil
	}
	dataRoot := a.sharedDir(s.Name)
	if err := os.MkdirAll(dataRoot, 0o750); err != nil {
		return err
	}
	if err := a.Sys.Lchown(dataRoot, uid, gid); err != nil {
		return err
	}
	for _, d := range dirs {
		if err := ensureSafeDataSubdir(a.Sys, dataRoot, d, 0o750, uid, gid, true, false); err != nil {
			return fmt.Errorf("sharedDirs %s：%w", d, err)
		}
	}
	return nil
}

// ensureSafeDataSubdir 使用 os.OpenRoot 逐级校验/创建 dataRoot 下的子目录并安全移交属主，
// 防止应用或容器用户在多级路径中放入中间符号链接诱导 root 越界创建或 Lchown 宿主机目录。
func ensureSafeDataSubdir(sys System, dataRoot, rawRel string, mode os.FileMode, uid, gid int, doChown, skipFinalFile bool) error {
	if rawRel == "" || rawRel == "." {
		return nil
	}
	if strings.Contains(rawRel, "\\") || path.IsAbs(rawRel) {
		return fmt.Errorf("路径越界：%s", rawRel)
	}
	clean := path.Clean(strings.TrimPrefix(rawRel, "./"))
	if !runtimeArchivePath(clean) {
		return fmt.Errorf("路径越界：%s", rawRel)
	}
	root, err := os.OpenRoot(dataRoot)
	if err != nil {
		return err
	}
	defer root.Close()
	parts := strings.Split(clean, "/")
	cur := ""
	for i, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		last := i == len(parts)-1
		st, err := root.Lstat(cur)
		if err != nil {
			if !os.IsNotExist(err) {
				return err
			}
			if err := root.Mkdir(cur, mode); err != nil {
				return err
			}
			if err := root.Chmod(cur, mode); err != nil {
				return err
			}
			if doChown {
				if isRealSystem(sys) {
					if err := root.Lchown(cur, uid, gid); err != nil {
						return err
					}
				} else if err := sys.Lchown(filepath.Join(dataRoot, filepath.FromSlash(cur)), uid, gid); err != nil {
					return err
				}
			}
			continue
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("拒绝符号链接路径：%s", cur)
		}
		if !st.IsDir() {
			if last && skipFinalFile {
				return nil
			}
			return fmt.Errorf("路径不是目录：%s", cur)
		}
		if last && doChown {
			if isRealSystem(sys) {
				if err := root.Lchown(cur, uid, gid); err != nil {
					return err
				}
			} else if err := sys.Lchown(filepath.Join(dataRoot, filepath.FromSlash(cur)), uid, gid); err != nil {
				return err
			}
		}
	}
	return nil
}

// placeRelease 在 versions/.tmp-<id> 里放好程序，Ferry 的文件（release.json 等）放进 .ferry/versions/<id>/，再改名为正式版本目录。
// 版本目录归 root：服务进程只能读（组 = 运行用户的组），不能改，root 写 failed 等标记也不会被符号链接劫持；
// 只有运行时的日志目录（logs/）归运行用户，由开始运行时建。
func (a *Agent) placeRelease(s *proto.AppSpec, rel proto.ReleaseSpec, stage string, gid int) error {
	if err := os.MkdirAll(a.versionsDir(s.Name), 0o755); err != nil {
		return err
	}
	final := a.releaseDir(s.Name, rel.ID)
	if exists(final) || exists(a.verMetaDir(s.Name, rel.ID)) {
		return fmt.Errorf("版本 %s 已存在", rel.ID)
	}
	tmp := filepath.Join(a.versionsDir(s.Name), ".tmp-"+rel.ID)
	os.RemoveAll(tmp)
	dirMode := os.FileMode(0o755)
	if isService(s) {
		dirMode = 0o750
	}
	if err := os.Mkdir(tmp, dirMode); err != nil {
		return err
	}
	meta := a.verMetaDir(s.Name, rel.ID)
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(tmp)
			os.RemoveAll(meta)
		}
	}()
	// .ferry 本身运行用户要能进（Ferry 的 nginx 读 .ferry/nginx.conf），里面各版本的文件只有 root 能看
	if err := os.MkdirAll(a.appMetaDir(s.Name), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(meta, 0o750); err != nil {
		return err
	}
	if s.ZD == nil {
		if err := saveJSON0600(filepath.Join(meta, "probe.json"), appHealth{Unit: s.Unit, Health: s.Health, Release: rel.ID}); err != nil {
			return err
		}
	}
	if s.HTTPS != nil && s.ZD == nil {
		b, _ := json.Marshal(backendHTTPSRelease{Upstream: s.HTTPS.Upstream, Health: s.Health})
		if err := os.WriteFile(filepath.Join(meta, "https-release.json"), b, 0o640); err != nil {
			return err
		}
	}
	src := filepath.Join(stage, rel.File)
	var fileSums map[string]string
	var kept []string
	var dockerMeta *proto.ReleaseDockerMeta
	switch s.Type {
	case proto.TypeDocker:
		var err error
		if dockerMeta, err = a.placeDockerRelease(s, rel, stage, tmp, meta); err != nil {
			return err
		}
		if rel.Files != "" {
			sums, err := a.placeContainerFiles(filepath.Join(stage, rel.Files), tmp, gid)
			if err != nil {
				return fmt.Errorf("放附带文件失败：%v", err)
			}
			fileSums = sums
		}
		if err := os.WriteFile(filepath.Join(meta, "unit.service"), []byte(s.UnitText), 0o644); err != nil {
			return err
		}
	case proto.TypeCompose:
		var err error
		if dockerMeta, err = a.placeComposeRelease(s, rel, stage, tmp, meta); err != nil {
			return err
		}
		if rel.Files != "" {
			sums, err := a.placeContainerFiles(filepath.Join(stage, rel.Files), tmp, gid)
			if err != nil {
				return fmt.Errorf("放附带文件失败：%v", err)
			}
			fileSums = sums
		}
		if err := os.WriteFile(filepath.Join(meta, "unit.service"), []byte(s.UnitText), 0o644); err != nil {
			return err
		}
	case proto.TypeStatic:
		site := tmp // 站点文件直接放在版本目录里；Ferry 的 nginx 的放在 www/（日志 logs/ 与它并列）
		if servedStatic(s) {
			site = filepath.Join(tmp, dirWWW)
			if err := os.Mkdir(site, 0o755); err != nil {
				return err
			}
		}
		if rel.SiteDelta {
			if err := placeSite(stage, s.Name, site); err != nil {
				return fmt.Errorf("放置站点文件失败：%v", err)
			}
		} else if err := extractTarGz(src, site); err != nil {
			return fmt.Errorf("解压失败：%v", err)
		}
		var err error
		if kept, err = a.keepFiles(s, site); err != nil {
			return err
		}
		if rel.Site != "" { // 文件清单随版本保存：下次部署据此只传变化的文件（保留的不记：用的是服务器上的）
			if files, err := readSiteManifest(filepath.Join(stage, rel.Site)); err == nil {
				b, _ := json.Marshal(dropKept(files, s.Keep))
				os.WriteFile(filepath.Join(meta, siteManifest), b, 0o644)
			}
		}
		if servedStatic(s) || s.NginxInstance != "" {
			// 单元与 nginx 配置随版本保存（回滚时一起回滚）；共享 Nginx 实例无独立 unit.service，不写空文件
			if s.UnitText != "" {
				if err := os.WriteFile(filepath.Join(meta, "unit.service"), []byte(s.UnitText), 0o644); err != nil {
					return err
				}
			}
			if err := os.WriteFile(filepath.Join(meta, "nginx.conf"), []byte(s.NginxConf), 0o644); err != nil {
				return err
			}
		}
	case proto.TypePython, proto.TypeNode, proto.TypeDotnet:
		if err := a.placeDirApp(s, src, tmp, gid); err != nil {
			return err
		}
		var err error
		if kept, err = a.keepFiles(s, tmp); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(meta, "unit.service"), []byte(s.UnitText), 0o644); err != nil {
			return err
		}
	default:
		dst := filepath.Join(tmp, s.FileName)
		if err := moveFile(src, dst); err != nil {
			return err
		}
		mode := os.FileMode(0o640)
		if s.Type == proto.TypeBinary {
			mode = 0o750
		}
		if err := os.Chmod(dst, mode); err != nil {
			return err
		}
		if err := a.Sys.Lchown(dst, 0, gid); err != nil {
			return err
		}
		if rel.Files != "" {
			sums, err := a.placeFiles(filepath.Join(stage, rel.Files), tmp, s.FileName, gid)
			if err != nil {
				return fmt.Errorf("放附带文件失败：%v", err)
			}
			fileSums = sums
		}
		var err error
		if kept, err = a.keepFiles(s, tmp); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(meta, "unit.service"), []byte(s.UnitText), 0o644); err != nil {
			return err
		}
	}
	if err := saveJobTimer(meta, s); err != nil {
		return err
	}
	if isService(s) && s.Type != proto.TypeCompose {
		file := filepath.Join(tmp, proto.AppSecretsFile)
		if lexists(file) {
			return fmt.Errorf("%s 是 Ferry 管理的应用密钥文件，发布包不能占用", proto.AppSecretsFile)
		}
		if s.Secrets != nil {
			data, _ := appSecretsContent(*s.Secrets)
			if err := writeAppSecrets(file, data); err != nil {
				return err
			}
		}
	}
	m := rel.Meta
	m.ID, m.App, m.SHA256, m.Size = rel.ID, s.Name, rel.SHA256, rel.Size
	m.FileSums = fileSums
	m.Kept = kept
	m.Docker = dockerMeta
	if dockerMeta != nil && m.Size == 0 {
		m.Size = dockerMeta.ImageSize
	}
	m.DeployedAt = a.Sys.Now()
	if m.DeployedBy == "" {
		m.DeployedBy = a.req.Actor
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(filepath.Join(meta, "release.json"), append(b, '\n'), 0o644); err != nil {
		return err
	}
	if isService(s) {
		if err := a.Sys.Lchown(tmp, 0, gid); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, final); err != nil {
		return err
	}
	ok = true
	if s.Deps != nil {
		a.pruneDeps(s.Name)
	}
	return nil
}

type conflictBefore struct {
	unit    string
	running bool
	enabled string
}

// 服务和定时任务共用同一项成功条件。复查实际状态，避免切换期间被其他单元重新拉起。
func (a *Agent) disableConflicts(app string, conflicts []conflictBefore) error {
	for _, c := range conflicts {
		props := a.Sys.UnitProps(c.unit)
		if props.Load == "not-found" {
			continue
		}
		if props.Enabled == "" {
			return fmt.Errorf("无法确认冲突服务 %s 的自启状态", c.unit)
		}
		if isRunning(props) {
			return fmt.Errorf("冲突服务再次启动：%s", c.unit)
		}
		if props.Enabled != "enabled" && props.Enabled != "enabled-runtime" {
			continue
		}
		if err := a.disableUnit(c.unit, false); err != nil {
			return fmt.Errorf("取消 %s 的开机自启失败：%w", c.unit, err)
		}
		a.info(proto.EvInfo, app, "已取消 %s 的开机自启", c.unit)
	}
	return nil
}

func (a *Agent) restoreConflicts(app string, conflicts []conflictBefore) error {
	var errs []error
	for i := len(conflicts) - 1; i >= 0; i-- {
		c := conflicts[i]
		if c.enabled != "" {
			if err := a.restoreEnabled(c.unit, c.enabled); err != nil {
				errs = append(errs, fmt.Errorf("恢复 %s 自启失败：%w", c.unit, err))
			}
		}
		if !c.running || isRunning(a.Sys.UnitProps(c.unit)) {
			continue
		}
		a.info(proto.EvStart, app, "恢复 %s", c.unit)
		if err := a.Sys.Systemctl("start", c.unit); err != nil {
			errs = append(errs, err)
			continue
		}
		legacy := proto.AppSpec{Name: app, Unit: c.unit}
		if err := a.waitReady(&legacy, c.unit); err != nil {
			a.diag(&legacy, c.unit)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// switchService 停止 → 切换 → 写单元 → 启动 → 等待就绪；失败回滚。返回结果与说明。
func (a *Agent) switchService(s *proto.AppSpec, id, prev string) (string, string) {
	// 站点端口被别的程序占着：新版本起不来，先不停旧版本
	for _, p := range sitePorts(s) {
		if msg := a.portBusy(p, append([]string{s.Unit}, s.Conflict...)...); msg != "" {
			a.fail(proto.EvFail, s.Name, "%s", msg)
			a.markFailed(s.Name, id)
			if prev != "" {
				return "FAILED", msg + "；没有切换，线上还是 " + prev
			}
			return "FAILED", msg + "；没有切换"
		}
	}
	before, err := a.serviceBefore(s)
	if err != nil {
		a.fail(proto.EvFail, s.Name, "读取切换前的单元状态失败：%v", err)
		a.markFailed(s.Name, id)
		return "FAILED", err.Error()
	}
	if before.unit != nil && !strings.HasPrefix(string(before.unit), ManagedMarker) {
		if err := a.saveLegacy(s.Unit, before.unit, s.Name); err != nil {
			a.fail(proto.EvFail, s.Name, "保存接管前的单元文件失败：%v", err)
			a.markFailed(s.Name, id)
			return "FAILED", err.Error()
		}
	}
	var conflicts []conflictBefore
	abort := func(cause error) (string, string) {
		a.markFailed(s.Name, id)
		a.fail(proto.EvFail, s.Name, "%v", cause)
		if err := a.restoreConflicts(s.Name, conflicts); err != nil {
			a.fail(proto.EvRollback, s.Name, "恢复冲突服务失败：%v", err)
			return "ROLLBACK_FAILED", errors.Join(cause, err).Error()
		}
		return "FAILED", cause.Error()
	}
	for _, unit := range s.Conflict {
		props := a.Sys.UnitProps(unit)
		if props.Load == "not-found" {
			continue
		}
		if props.Enabled == "" {
			return abort(fmt.Errorf("无法确认冲突服务 %s 的自启状态", unit))
		}
		running := isRunning(props)
		conflicts = append(conflicts, conflictBefore{unit, running, props.Enabled})
		if running {
			a.info(proto.EvStop, s.Name, "停止冲突的服务 %s", unit)
			if err := a.Sys.Systemctl("stop", unit); err != nil {
				return abort(fmt.Errorf("停止冲突服务 %s 失败：%w", unit, err))
			}
			if isRunning(a.Sys.UnitProps(unit)) {
				return abort(fmt.Errorf("冲突服务 %s 仍在运行", unit))
			}
		}
	}
	if err := a.pauseSchedule(before); err != nil {
		return abort(fmt.Errorf("暂停旧定时器失败：%w", err))
	}
	wasActive := isRunning(before.props)
	if wasActive {
		if before.job {
			a.warn(proto.EvWarn, s.Name, "定时任务正在运行：这次运行会被停掉")
		}
		a.info(proto.EvStop, s.Name, "%s", s.Unit)
		if err := a.Sys.Systemctl("stop", s.Unit); err != nil {
			a.warn(proto.EvWarn, s.Name, "%v", err)
		}
	}
	a.rotateLogs(s, prev)
	// 以前的目录结构这时才换（服务已停下，没有人在用旧路径）；失败也能退回去，因为切换前的单元文件会还原
	fail := func(msg string) (string, string) {
		a.markFailed(s.Name, id)
		if a.req.NoRollback {
			a.warn(proto.EvWarn, s.Name, "按 --no-rollback 保留失败版本")
			return "FAILED", msg
		}
		if err := a.restoreService(s, id, prev, before, conflicts); err != nil {
			a.fail(proto.EvRollback, s.Name, "回滚失败：%v；请人工处理", err)
			return "ROLLBACK_FAILED", msg + "；回滚失败：" + err.Error()
		}
		return "ROLLED_BACK", msg
	}

	if err := a.activate(s, id); err != nil {
		return fail("切换版本失败：" + err.Error())
	}
	a.info(proto.EvSwitch, s.Name, "running → %s", id)
	a.markRun(s, id)
	if err := a.syncNginxConf(s, id); err != nil {
		return fail(err.Error())
	}
	if err := a.tlsPrepare(s); err != nil {
		return fail("准备 HTTPS 证书失败：" + err.Error())
	}
	if err := a.installUnit(s.Name, s.Unit, []byte(s.UnitText)); err != nil {
		return fail(err.Error())
	}
	if isJob(s) {
		if err := a.installJob(s); err != nil {
			return fail(err.Error())
		}
		if err := a.runJobOnDeploy(s); err != nil {
			a.diag(s, s.Unit)
			return fail(err.Error())
		}
		if s.Hooks != nil {
			ph := hookPhase{name: "afterSwitch", label: "切换后的命令", dir: a.runningDir(s.Name)}
			if err := a.runHooks(s, ph, s.Hooks.AfterSwitch, id, prev); err != nil {
				a.fail(proto.EvFail, s.Name, "%v", err)
				return fail(err.Error())
			}
		}
		// 必需钩子通过才恢复调度，失败时原来的手动停止标记仍在。
		if err := a.startJob(s); err != nil {
			return fail(err.Error())
		}
		if err := a.disableConflicts(s.Name, conflicts); err != nil {
			return fail(err.Error())
		}
		if err := a.clearAppHealth(s.Name); err != nil {
			return fail(err.Error())
		}
		if err := a.markStopped(s.Name, false); err != nil {
			return fail(err.Error())
		}
		return "OK", ""
	}
	if err := a.removeJobTimer(s.Unit); err != nil {
		return fail("清理旧定时器失败：" + err.Error())
	}
	if err := a.autostart(s, s.Unit); err != nil {
		return fail("设置开机自启失败：" + err.Error())
	}
	a.info(proto.EvStart, s.Name, "%s", s.Unit)
	if err := a.Sys.Systemctl("restart", s.Unit); err != nil {
		a.diag(s, s.Unit)
		a.appSELinuxDiag("deploy", s, s.Unit)
		return fail(err.Error())
	}
	if err := a.waitReady(s, s.Unit); err != nil {
		a.diag(s, s.Unit)
		a.appSELinuxDiag("deploy", s, s.Unit)
		return fail(err.Error())
	}
	a.tlsAfterStart(s) // 站点起来了：需要时申请 HTTPS 证书（失败只提示）
	if s.Hooks != nil {
		ph := hookPhase{name: "afterSwitch", label: "切换后的命令", dir: a.runningDir(s.Name)}
		if err := a.runHooks(s, ph, s.Hooks.AfterSwitch, id, prev); err != nil {
			a.fail(proto.EvFail, s.Name, "%v", err)
			return fail(err.Error())
		}
	}
	if err := a.disableConflicts(s.Name, conflicts); err != nil {
		return fail(err.Error())
	}
	if err := a.saveAppHealth(s.Name, s.Unit, s.Health); err != nil {
		return fail(err.Error())
	}
	if err := a.markStopped(s.Name, false); err != nil {
		return fail(err.Error())
	}
	return "OK", ""
}

// installUnit 写单元文件（内容变化时）并 daemon-reload。
func (a *Agent) installUnit(app, unit string, text []byte) error {
	unlock, err := a.lockUnitRuntimes(text)
	if err != nil {
		return err
	}
	defer unlock()

	p := a.unitPath(unit)
	if sameFile(p, text) {
		return nil
	}
	if err := writeFileAtomic(p, text, 0o644); err != nil {
		return fmt.Errorf("写单元文件失败：%v", err)
	}
	if err := a.Sys.Systemctl("daemon-reload"); err != nil {
		return err
	}
	a.info(proto.EvUnit, app, "已更新 %s", p)
	return nil
}

func (a *Agent) saveLegacy(unit string, text []byte, app string) error {
	dir := a.legacyDir(app)
	p := filepath.Join(dir, unit)
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	a.info(proto.EvUnit, app, "接管 %s，原单元文件保存在 %s", unit, p)
	return os.WriteFile(p, text, 0o644)
}

// restoreService 回到部署前：切回上一版本（或删掉 current）、还原单元文件、按部署前的状态拉起。
// 失败版本 failed 这次的日志归档到它名下，便于排查。
func (a *Agent) restoreService(s *proto.AppSpec, failed, prev string, old serviceBeforeSwitch, conflicts []conflictBefore) (retErr error) {
	before := old.unit
	wasActive := !old.job && !old.stopped && isRunning(old.props) // 不重放原来正在执行的 oneshot
	stopFailed := func(unit string) error {
		if !isRunning(a.Sys.UnitProps(unit)) {
			return nil
		}
		if err := a.Sys.Systemctl("stop", unit); err != nil {
			return fmt.Errorf("停止失败版本 %s 失败：%w", unit, err)
		}
		if isRunning(a.Sys.UnitProps(unit)) {
			return fmt.Errorf("失败版本 %s 仍在运行，已中止回滚以免冲突", unit)
		}
		return nil
	}
	if isJob(s) {
		if err := stopFailed(s.Job.Timer); err != nil {
			return err
		}
	}
	if err := stopFailed(s.Unit); err != nil {
		return err
	}
	// 失败版本已停止。切回链接、重载或恢复定时器失败也不能跳过旧服务的恢复。
	// 若停止本身失败，前面直接返回，避免两个冲突服务同时运行。
	defer func() {
		if len(conflicts) > 0 {
			retErr = errors.Join(retErr, a.restoreConflicts(s.Name, conflicts))
		}
	}()
	a.rotateLogs(s, failed)
	if prev != "" {
		if err := a.activate(s, prev); err != nil {
			return err
		}
		a.markRun(s, prev)
		if err := a.syncNginxConf(s, prev); err != nil {
			return err
		}
	} else {
		if err := a.deactivate(s.Name); err != nil {
			return err
		}
		a.markRun(s, "")
	}
	if before != nil && strings.HasPrefix(string(before), ManagedMarker) {
		before = []byte(rewriteOldPaths(a.appDir(s.Name), filepath.Join(a.appMetaDir(s.Name), "nginx.conf"), string(before), servedStatic(s)))
		a.ensureDataFor(s, string(before))
	}
	if before == nil {
		if _, err := os.Stat(a.unitPath(s.Unit)); err == nil {
			if err := a.disableUnit(s.Unit, false); err != nil {
				return err
			}
			if err := os.Remove(a.unitPath(s.Unit)); err != nil {
				return err
			}
			if err := a.Sys.Systemctl("daemon-reload"); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	} else {
		if err := a.installUnit(s.Name, s.Unit, before); err != nil {
			return err
		}
		enabled := old.props.Enabled
		if old.stopped {
			enabled = "disabled"
		}
		if err := a.restoreEnabled(s.Unit, enabled); err != nil {
			return err
		}
	}
	for _, timer := range old.timers {
		if err := a.restoreTimer(s.Name, timer); err != nil {
			return fmt.Errorf("还原定时器 %s 失败：%w", timer.name, err)
		}
	}
	if wasActive && before != nil {
		if err := a.Sys.Systemctl("restart", s.Unit); err != nil {
			return err
		}
		spec := *s
		if prev == "" {
			spec = proto.AppSpec{Name: s.Name, Unit: s.Unit}
		} else {
			var rerr error
			spec, rerr = a.installedRuntimeSpec(s, prev, before)
			if rerr != nil {
				return rerr
			}
			spec.Health = old.probe.Health
		}
		if err := a.waitReady(&spec, s.Unit); err != nil {
			a.diag(&spec, s.Unit)
			return err
		}
	}
	// 即使健康记录写回失败，也要先恢复冲突单元的自启和运行状态。
	restoredConflicts := false
	for _, c := range conflicts {
		if c.running {
			restoredConflicts = true
			break
		}
	}
	conflictErr := a.restoreConflicts(s.Name, conflicts)
	conflicts = nil // 已尝试恢复，后续错误不能再次执行 start
	if prev != "" && !old.job {
		if err := a.saveCurrentProbe(s.Name, old.probe); err != nil {
			return errors.Join(err, conflictErr)
		}
	} else if err := a.clearAppHealth(s.Name); err != nil {
		return errors.Join(err, conflictErr)
	}
	if conflictErr != nil {
		return conflictErr
	}
	switch {
	case prev != "" && old.job:
		a.info(proto.EvRollback, s.Name, "已回滚到 %s 并恢复调度状态", prev)
	case prev != "" && wasActive:
		a.info(proto.EvRollback, s.Name, "已回滚到 %s 并恢复运行", prev)
	case prev != "":
		a.info(proto.EvRollback, s.Name, "已切回 %s；部署前未运行，保持停止", prev)
	case restoredConflicts || (wasActive && before != nil):
		a.info(proto.EvRollback, s.Name, "已恢复到接管前的服务")
	default:
		a.info(proto.EvRollback, s.Name, "首次部署失败，保持停止")
	}
	return nil
}

// staticRollbackSpec 预先捕获回滚目标 prev 的实际运行态（端口、域名、Nginx 实例和实装探针），
// 避免新版本变更端口或探针失败回滚时拿新配置检查端口、覆写旧版本 nginx-runtime.json 或跳过旧版本探针校验。
func (a *Agent) staticRollbackSpec(s *proto.AppSpec, prev string) proto.AppSpec {
	prevSpec := *s
	if prev == "" {
		prevSpec.Health = proto.Health{}
		return prevSpec
	}
	hasRuntime := a.loadNginxRuntime(&prevSpec, prev)
	if !hasRuntime {
		prevSpec.Health = proto.Health{}
		if prevSpec.NginxInstance != "" {
			if conf, err := os.ReadFile(a.verFile(s.Name, prev, "nginx.conf")); err == nil {
				for _, server := range parseNginx(string(conf)) {
					if len(server.listen) > 0 {
						prevSpec.SitePort = strings.TrimPrefix(server.listen[0], "*:")
					}
					prevSpec.SiteNames = server.names
					break
				}
			}
		}
	}
	if probe, err := a.releaseProbe(&prevSpec, prev); err == nil && (!probe.Unknown || !hasRuntime) {
		prevSpec.Health = probe.Health
	}
	return prevSpec
}

// switchStatic 切换 current、维护额外链接、reload、可选健康检查；失败切回。
func (a *Agent) switchStatic(s *proto.AppSpec, id, prev string) (string, string) {
	if binding := a.readSiteBinding(s.Name); s.NginxInstance != "" && prev != "" && binding.Instance != "" && binding.Instance != s.NginxInstance {
		return a.switchNginxInstance(s, id, prev, binding)
	}
	prevSpec := a.staticRollbackSpec(s, prev)
	disabled := s.NginxInstance != "" && exists(filepath.Join(a.appMetaDir(s.Name), "site-disabled"))
	published := false
	applySpec := func(spec *proto.AppSpec, target string, saveRuntime, publishNginx, runTLSAfterStart bool) error {
		if target == "" {
			if err := a.deactivate(spec.Name); err != nil {
				return err
			}
		} else if err := a.activate(spec, target); err != nil {
			return err
		}
		if spec.Link != "" && target != "" {
			want := a.runningDir(spec.Name)
			if got, err := a.Sys.ReadLink(spec.Link); err != nil || got != want {
				if err := os.MkdirAll(filepath.Dir(spec.Link), 0o755); err != nil {
					return err
				}
				if err := a.Sys.SwitchLink(spec.Link, want); err != nil {
					return err
				}
				a.info(proto.EvSwitch, spec.Name, "%s → %s", spec.Link, want)
			}
		}
		if spec.SiteDir != "" {
			if target != "" {
				if err := a.publishSiteDir(spec, a.runningDir(spec.Name)); err != nil {
					return err
				}
			} else if _, ok := a.readSiteDirRecord(spec.Name); ok {
				// 第一次部署失败：网站目录换回接管前的
				if err := a.restoreSiteDir(spec); err != nil {
					return err
				}
			}
		}
		if spec.Reload != "" {
			out, err := a.Sys.Shell(spec.Reload, 60*time.Second)
			if err != nil {
				for _, l := range lastLines(out, 8) {
					a.fail(proto.EvDiag, spec.Name, "%s", l)
				}
				return fmt.Errorf("reload 失败：%v", err)
			}
			a.info(proto.EvReload, spec.Name, "%s", spec.Reload)
		}
		if spec.NginxInstance != "" && publishNginx {
			return a.publishNginxSiteOpts(spec, target, saveRuntime, runTLSAfterStart)
		}
		return nil
	}
	// 以前自带 nginx、现在改用 nginx 实例：先快照 ACME 记录与原独立运行用户，再停掉原来的服务（占着同一个端口），成功后删掉，失败时完整恢复
	var (
		old, stopped       []string
		acmeBefore         []byte
		acmeReadErr        error
		prevStandaloneUser string
	)
	if s.NginxInstance != "" {
		old = a.standaloneUnits(s)
		if len(old) > 0 {
			acmeBefore, acmeReadErr = os.ReadFile(a.acmeRecordPath(s.Name))
			if acmeReadErr != nil && !os.IsNotExist(acmeReadErr) {
				a.fail(proto.EvFail, s.Name, "读取原 ACME 续期记录失败：%v", acmeReadErr)
				return "FAILED", acmeReadErr.Error()
			}
			for _, u := range old {
				if isRunning(a.Sys.UnitProps(u)) {
					if b, rerr := os.ReadFile(a.unitPath(u)); rerr == nil {
						if user := standaloneUnitUser(b); user != "" {
							prevStandaloneUser = user
							break
						}
					}
				}
			}
			if prevStandaloneUser == "" {
				for _, u := range old {
					if b, rerr := os.ReadFile(a.unitPath(u)); rerr == nil {
						if user := standaloneUnitUser(b); user != "" {
							prevStandaloneUser = user
							break
						}
					}
				}
			}
			if prevStandaloneUser == "" && prev != "" {
				if b, rerr := os.ReadFile(a.verFile(s.Name, prev, "unit.service")); rerr == nil {
					prevStandaloneUser = standaloneUnitUser(b)
				}
			}
			if prevStandaloneUser == "" && acmeReadErr == nil {
				var prevRec acmeRecord
				if json.Unmarshal(acmeBefore, &prevRec) == nil && prevRec.User != "" {
					prevStandaloneUser = prevRec.User
				}
			}
			if prevStandaloneUser == "" {
				prevStandaloneUser = s.User
			}
		}
		for _, u := range old {
			if isRunning(a.Sys.UnitProps(u)) {
				a.info(proto.EvStop, s.Name, "停止原来自带 nginx 的服务 %s（改用 nginx 实例 %s）", u, s.NginxInstance)
				if err := a.Sys.Systemctl("stop", u); err != nil {
					a.warn(proto.EvWarn, s.Name, "%v", err)
				}
				stopped = append(stopped, u)
			}
		}
	}
	err := applySpec(s, id, true, true, len(old) == 0)
	if err == nil {
		if s.NginxInstance != "" {
			published = true
		}
		a.info(proto.EvSwitch, s.Name, "running → %s", id)
		if s.Health.TCP != "" || s.Health.HTTP != "" {
			err = a.waitProbe(s)
		}
	}
	if err == nil && s.Hooks != nil {
		ph := hookPhase{name: "afterSwitch", label: "切换后的命令", dir: a.runningDir(s.Name)}
		err = a.runHooks(s, ph, s.Hooks.AfterSwitch, id, prev)
	}
	if err == nil {
		if s.NginxInstance != "" && len(old) > 0 && s.TLS != nil {
			if in, herr := a.loadHostingInstance(s.NginxInstance); herr == nil && in != nil && in.Hosting != nil {
				cp := *s
				cp.Unit = in.Unit
				cp.User = a.hostingCertUser(in)
				a.tlsAfterStart(&cp)
			}
		}
		a.retireUnits(s, old)
		return "OK", ""
	}
	a.fail(proto.EvFail, s.Name, "%v", err)
	if a.cmd == "deploy" {
		a.markFailed(s.Name, id)
	}
	if a.req.NoRollback {
		return "FAILED", err.Error()
	}
	clearSiteBinding := func() error {
		if rerr := os.Remove(a.siteBindingFile(s.Name)); rerr != nil && !os.IsNotExist(rerr) {
			return rerr
		}
		return nil
	}
	if len(old) > 0 {
		// 旧版本是自带 nginx 运行的：仅当新站点已实际发布到实例时才撤下它并清理绑定，随后恢复 ACME 记录与 TLS 属组、换回旧版本、重启原来的服务并校验就绪状态。
		if published {
			if rerr := a.publishNginxSiteOpts(s, "", false, false); rerr != nil {
				a.fail(proto.EvRollback, s.Name, "撤下实例站点失败：%v", rerr)
				return "ROLLBACK_FAILED", fmt.Sprintf("%v；撤下实例站点失败：%v", err, rerr)
			}
			if rerr := clearSiteBinding(); rerr != nil {
				a.fail(proto.EvRollback, s.Name, "清理实例站点绑定失败：%v", rerr)
				return "ROLLBACK_FAILED", fmt.Sprintf("%v；清理实例站点绑定失败：%v", err, rerr)
			}
		}
		if acmeReadErr == nil {
			if rerr := os.MkdirAll(filepath.Dir(a.acmeRecordPath(s.Name)), 0o700); rerr != nil {
				a.fail(proto.EvRollback, s.Name, "恢复 ACME 续期记录失败：%v", rerr)
				return "ROLLBACK_FAILED", fmt.Sprintf("%v；恢复 ACME 续期记录失败：%v", err, rerr)
			}
			if rerr := writeFileAtomic(a.acmeRecordPath(s.Name), acmeBefore, 0o600); rerr != nil {
				a.fail(proto.EvRollback, s.Name, "恢复 ACME 续期记录失败：%v", rerr)
				return "ROLLBACK_FAILED", fmt.Sprintf("%v；恢复 ACME 续期记录失败：%v", err, rerr)
			}
		} else if os.IsNotExist(acmeReadErr) {
			if rerr := os.Remove(a.acmeRecordPath(s.Name)); rerr != nil && !os.IsNotExist(rerr) {
				a.fail(proto.EvRollback, s.Name, "清理 ACME 续期记录失败：%v", rerr)
				return "ROLLBACK_FAILED", fmt.Sprintf("%v；清理 ACME 续期记录失败：%v", err, rerr)
			}
		}
		if exists(a.tlsDir(s.Name)) && prevStandaloneUser != "" {
			if rerr := a.chownTLSDir(s.Name, prevStandaloneUser); rerr != nil {
				a.fail(proto.EvRollback, s.Name, "恢复 TLS 证书属组失败：%v", rerr)
				return "ROLLBACK_FAILED", fmt.Sprintf("%v；恢复 TLS 证书属组失败：%v", err, rerr)
			}
		}
		if prev != "" {
			if rerr := a.activate(s, prev); rerr != nil {
				a.fail(proto.EvRollback, s.Name, "切回 %s 失败：%v", prev, rerr)
				return "ROLLBACK_FAILED", err.Error()
			}
		} else if rerr := a.deactivate(s.Name); rerr != nil {
			a.fail(proto.EvRollback, s.Name, "撤销首次切换失败：%v", rerr)
			return "ROLLBACK_FAILED", err.Error()
		}
		for _, u := range stopped {
			if rerr := a.Sys.Systemctl("start", u); rerr != nil {
				a.fail(proto.EvRollback, s.Name, "启动原来的服务 %s 失败：%v", u, rerr)
				return "ROLLBACK_FAILED", err.Error()
			}
			standaloneSpec := proto.AppSpec{Name: s.Name, Unit: u}
			if prev != "" {
				if p, perr := a.releaseProbe(&standaloneSpec, prev); perr == nil && !p.Unknown {
					standaloneSpec.Health = p.Health
				}
			}
			if rerr := a.waitReady(&standaloneSpec, u); rerr != nil {
				a.diag(&standaloneSpec, u)
				a.fail(proto.EvRollback, s.Name, "恢复原服务 %s 后健康检查失败：%v", u, rerr)
				return "ROLLBACK_FAILED", fmt.Sprintf("%v；恢复原服务 %s 失败：%v", err, u, rerr)
			}
		}
		a.info(proto.EvRollback, s.Name, "已切回 %s，仍由原来自带的 nginx 运行", orNone(prev))
		return "ROLLED_BACK", err.Error()
	}
	if prev != "" && disabled {
		if rerr := applySpec(&prevSpec, prev, false, false, false); rerr != nil {
			a.fail(proto.EvRollback, s.Name, "切回 %s 失败：%v", prev, rerr)
			return "ROLLBACK_FAILED", err.Error()
		}
		if published {
			if rerr := a.publishNginxSiteOpts(&prevSpec, "", false, false); rerr != nil {
				a.fail(proto.EvRollback, s.Name, "恢复站点停用状态失败：%v", rerr)
				return "ROLLBACK_FAILED", fmt.Sprintf("%v；恢复站点停用状态失败：%v", err, rerr)
			}
		}
		if rerr := writeFileAtomic(filepath.Join(a.appMetaDir(s.Name), "site-disabled"), []byte("disabled\n"), 0o644); rerr != nil {
			a.fail(proto.EvRollback, s.Name, "恢复站点停用标记失败：%v", rerr)
			return "ROLLBACK_FAILED", fmt.Sprintf("%v；恢复站点停用标记失败：%v", err, rerr)
		}
		a.info(proto.EvRollback, s.Name, "已切回 %s（保持部署前已停用状态）", prev)
		return "ROLLED_BACK", err.Error()
	}
	if rerr := applySpec(&prevSpec, prev, false, published, true); rerr != nil {
		a.fail(proto.EvRollback, s.Name, "切回 %s 失败：%v", orNone(prev), rerr)
		return "ROLLBACK_FAILED", err.Error()
	}
	if prev == "" && published {
		if rerr := clearSiteBinding(); rerr != nil {
			a.fail(proto.EvRollback, s.Name, "清理实例站点绑定失败：%v", rerr)
			return "ROLLBACK_FAILED", fmt.Sprintf("%v；清理实例站点绑定失败：%v", err, rerr)
		}
	}
	checkPrevProbe := prev != "" && (prevSpec.Health.TCP != "" || prevSpec.Health.HTTP != "")
	if checkPrevProbe && !published && prevSpec.NginxInstance != "" {
		if in, herr := a.loadHostingInstance(prevSpec.NginxInstance); herr != nil || in == nil || !isRunning(a.Sys.UnitProps(in.Unit)) {
			checkPrevProbe = false
		}
	}
	if checkPrevProbe {
		if perr := a.waitProbe(&prevSpec); perr != nil {
			a.fail(proto.EvRollback, s.Name, "切回 %s 后健康检查失败：%v", prev, perr)
			return "ROLLBACK_FAILED", fmt.Sprintf("%v；切回 %s 后健康检查失败：%v", err, prev, perr)
		}
	}
	a.info(proto.EvRollback, s.Name, "已切回 %s", orNone(prev))
	return "ROLLED_BACK", err.Error()
}

func lastLines(s string, n int) []string {
	lines := splitLines(strings.TrimSpace(s))
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// ---------------------------------------------------------------- 就绪与诊断

// waitReady 等健康检查通过（并稳定 StableSec 秒）。进程退出（failed / inactive / auto-restart / 主进程号变化）立即判失败。
func (a *Agent) waitReady(s *proto.AppSpec, unit string) error {
	var expected map[string]int
	if s.Type == proto.TypeCompose && s.Compose != nil {
		var err error
		expected, err = a.composeExpected(s)
		if err != nil {
			return err
		}
	}
	h := s.Health
	timeout := time.Duration(h.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	stable := time.Duration(h.StableSec) * time.Second
	probe := h.TCP != "" || h.HTTP != ""
	start := a.Sys.Now()
	if a.waitStart == nil {
		a.waitStart = map[string]time.Time{}
	}
	a.waitStart[unit] = start
	deadline := start.Add(timeout)
	what := h.TCP
	if h.HTTP != "" {
		what = h.HTTP
	}
	if what == "" {
		what = fmt.Sprintf("稳定运行 %ds", h.StableSec)
	}
	a.info(proto.EvWait, s.Name, "%s（最多 %ds）", what, int(timeout.Seconds()))
	pid0 := 0
	var okSince time.Time
	var lastErr error
	var mismatchSince time.Time
	var mismatchWarned string
	var lastListenCheck time.Time
	round := 0
	for {
		now := a.Sys.Now()
		p := a.Sys.UnitProps(unit)
		crashed := p.Active == "failed" || p.Active == "inactive" || p.Sub == "auto-restart" ||
			(pid0 != 0 && p.PID != pid0)
		if crashed {
			if p.ExecMainStatus != 0 {
				a.fail(proto.EvCrash, s.Name, "进程已退出（%s/%s，%s，退出状态 %d）", p.Active, p.Sub, p.Result, p.ExecMainStatus)
			} else {
				a.fail(proto.EvCrash, s.Name, "进程已退出（%s/%s）", p.Active, p.Sub)
			}
			return fmt.Errorf("%s 启动后退出", s.Name)
		}
		if pid0 == 0 && p.PID != 0 {
			pid0 = p.PID
		}
		healthy := p.Active == "active"
		if healthy && s.Type == proto.TypeDocker {
			if ctr := dockerContainerName(s); ctr != "" {
				info, err := a.inspectDockerContainer(ctr)
				if ok, starting, prob := checkDockerContainerHealth(info, err); !ok {
					if !starting && info != nil {
						status := strings.ToLower(strings.TrimSpace(info.State.Status))
						if (!info.State.Running || (status != "" && status != "running")) && status != "created" && status != "restarting" {
							a.fail(proto.EvCrash, s.Name, "%s", prob)
							return errors.New(prob)
						}
						if info.State.Health != nil && strings.EqualFold(info.State.Health.Status, "unhealthy") {
							a.fail(proto.EvFail, s.Name, "%s", prob)
							return errors.New(prob)
						}
					}
					healthy, lastErr = false, errors.New(prob)
				}
			}
		}
		if healthy && s.Type == proto.TypeCompose && s.Compose != nil {
			if _, ok, prob := a.checkComposeHealth(s.Compose, expected); !ok {
				healthy, lastErr = false, errors.New(prob)
			}
		}
		if healthy && probe {
			if err := a.Sys.Probe(h); err != nil {
				healthy, lastErr = false, err
				if h.TCP != "" && p.PID > 0 && now.Sub(start) >= 8*time.Second && (lastListenCheck.IsZero() || now.Sub(lastListenCheck) >= 8*time.Second) {
					lastListenCheck = now
					if addrs := a.processListeningTCP(p.PID); len(addrs) > 0 {
						if mismatchMsg := describePortMismatch(h.TCP, addrs); mismatchMsg != "" {
							if mismatchWarned != mismatchMsg {
								mismatchWarned = mismatchMsg
								a.warn(proto.EvWarn, s.Name, "进程已运行（PID %d），但%s", p.PID, mismatchMsg)
							}
							if mismatchSince.IsZero() {
								mismatchSince = now
							}
							if h.FastMismatchSec > 0 && now.Sub(mismatchSince) >= time.Duration(h.FastMismatchSec)*time.Second {
								msg := fmt.Sprintf("进程已启动（PID %d），但%s；无需继续干等，可修改端口或启动命令后重新安装", p.PID, mismatchMsg)
								a.fail(proto.EvFail, s.Name, "%s", msg)
								return errors.New(msg)
							}
						} else {
							mismatchSince = time.Time{}
						}
					}
				}
			}
		}
		if healthy {
			mismatchSince = time.Time{}
			if okSince.IsZero() {
				okSince = now
			}
			if now.Sub(okSince) >= stable {
				a.readySec = max(int(now.Sub(start).Seconds()), 1) // 1 秒内就绪的也记下（0 是没有记录）
				a.errorLines = countErrorLines(a.Sys.Journal(unit, 5000, start.Add(-3*time.Second)))
				a.info(proto.EvReady, s.Name, "%s（%ds）", what, int(now.Sub(start).Seconds()))
				return nil
			}
		} else {
			okSince = time.Time{}
		}
		if !now.Before(deadline) {
			msg := fmt.Sprintf("等待 %ds 仍未就绪", int(timeout.Seconds()))
			if lastErr != nil {
				msg += "：" + lastErr.Error()
			}
			if h.TCP != "" && p.PID > 0 {
				if addrs := a.processListeningTCP(p.PID); len(addrs) > 0 {
					if mismatchMsg := describePortMismatch(h.TCP, addrs); mismatchMsg != "" {
						msg += "（进程正在运行，" + mismatchMsg + "）"
					}
				}
			}
			a.fail(proto.EvFail, s.Name, "%s", msg)
			return errors.New(msg)
		}
		a.Sys.Sleep(waitBackoff(round))
		round++
	}
}

// processListeningTCP 查询指定 PID 及其直接子进程当前正在监听的 TCP 地址（如 0.0.0.0:9000）。
func (a *Agent) processListeningTCP(pid int) []string {
	if pid <= 0 {
		return nil
	}
	out, err := a.Sys.Shell(fmt.Sprintf("pids=$(ps -o pid= --ppid %d 2>/dev/null; echo %d); ss -tlnp 2>/dev/null | awk 'NR>1 {print $4, $6}'", pid, pid), 5*time.Second)
	if err != nil || strings.TrimSpace(out) == "" {
		return nil
	}
	pidsOut, _ := a.Sys.Shell(fmt.Sprintf("ps -o pid= --ppid %d 2>/dev/null; echo %d", pid, pid), 3*time.Second)
	wanted := map[string]bool{strconv.Itoa(pid): true}
	for _, f := range strings.Fields(pidsOut) {
		wanted[f] = true
	}
	return parseSSListeningForPIDs(out, wanted)
}

// parseSSListeningForPIDs 解析 `ss -tlnp` 输出中的 local_addr 与 users 信息，筛出属于目标 PID 集合的监听地址。
func parseSSListeningForPIDs(out string, pids map[string]bool) []string {
	seen := map[string]bool{}
	var addrs []string
	for _, line := range splitLines(out) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		addr := fields[0]
		rest := strings.Join(fields[1:], " ")
		matched := false
		for pid := range pids {
			if strings.Contains(rest, "pid="+pid+",") || strings.Contains(rest, "pid="+pid+")") {
				matched = true
				break
			}
		}
		if matched && !seen[addr] {
			seen[addr] = true
			addrs = append(addrs, addr)
		}
	}
	return addrs
}

// describePortMismatch 对比期望的 TCP 探活目标（如 127.0.0.1:8080）与进程实际监听地址。
func describePortMismatch(expectedTCP string, listening []string) string {
	_, wantPort, err := net.SplitHostPort(expectedTCP)
	if err != nil || wantPort == "" || len(listening) == 0 {
		return ""
	}
	samePortOtherHost := false
	for _, addr := range listening {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		if port == wantPort {
			if host == "*" || host == "0.0.0.0" || host == "::" || host == "127.0.0.1" || host == "::1" {
				return ""
			}
			samePortOtherHost = true
		}
	}
	if samePortOtherHost {
		return fmt.Sprintf("仅监听在 %s（未绑定 127.0.0.1:%s）", strings.Join(listening, "、"), wantPort)
	}
	return fmt.Sprintf("实际监听在 %s，而非等待的端口 %s", strings.Join(listening, "、"), wantPort)
}

// waitBackoff 等就绪时两次检查之间的间隔：开头密一点（多数应用一两秒内就绪，固定等 2 秒是白等），
// 之后拉长到 2 秒，不给 systemd 和健康检查添太多负担。一次部署十个应用能省十几秒。
func waitBackoff(round int) time.Duration {
	switch {
	case round < 2:
		return 300 * time.Millisecond
	case round < 4:
		return 500 * time.Millisecond
	case round < 8:
		return time.Second
	default:
		return 2 * time.Second
	}
}

// waitProbe 只做健康检查（static）。
func (a *Agent) waitProbe(s *proto.AppSpec) error {
	timeout := time.Duration(s.Health.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	stable := time.Duration(s.Health.StableSec) * time.Second
	if stable < 0 {
		stable = 0
	}
	deadline := a.Sys.Now().Add(timeout)
	var okSince time.Time
	var lastErr error
	round := 0
	for {
		err := a.Sys.Probe(s.Health)
		now := a.Sys.Now()
		if err == nil {
			if okSince.IsZero() {
				okSince = now
			}
			if now.Sub(okSince) >= stable {
				if stable > 0 {
					a.info(proto.EvReady, s.Name, "健康检查通过并稳定 %ds", int(stable.Seconds()))
				} else {
					a.info(proto.EvReady, s.Name, "健康检查通过")
				}
				return nil
			}
		} else {
			lastErr = err
			okSince = time.Time{}
		}
		if !now.Before(deadline) {
			if lastErr != nil {
				return fmt.Errorf("健康检查未通过：%v", lastErr)
			}
			return fmt.Errorf("健康检查未在 %ds 内稳定满 %ds", int(timeout.Seconds()), int(stable.Seconds()))
		}
		a.Sys.Sleep(waitBackoff(round))
		round++
	}
}

// diag 合并本次启动的 systemd 输出和应用日志，把具体的根因放在尾部日志前面。
// 使用应用密钥时不再屏蔽日志，而是对已知密钥值做精准脱敏。
func (a *Agent) diag(s *proto.AppSpec, unit string) {
	red := a.appSecretRedactor(s, "")
	if red.Active() || a.hasAppSecrets(s, unit) {
		a.info(proto.EvDiag, s.Name, "此服务使用应用密钥，诊断日志已自动脱敏")
	}
	var lines []string
	for _, p := range s.DiagLogs {
		if hasGlob(p) { // 按天命名的日志：看最近修改的那个
			if p = newestGlob(p); p == "" {
				continue
			}
		}
		if isAppSecretsFile(p) {
			continue
		}
		ls, err := tailFile(p, 200)
		if err != nil {
			continue
		}
		for _, l := range ls {
			if !isStackLine(l) && strings.TrimSpace(l) != "" {
				lines = append(lines, l)
			}
		}
	}
	since := a.Sys.Now().Add(-time.Minute)
	if t, ok := a.waitStart[unit]; ok {
		since = t.Add(-3 * time.Second) // 启动命令在开始等待前一刻发出
	}
	journal := a.Sys.Journal(unit, 120, since)
	lines = append(lines, diagnosticLines(journal)...)
	var reasons []string
	for _, l := range lines {
		lower := strings.ToLower(l)
		for _, marker := range []string{"status=203/exec", "permission denied", "address already in use", "executable path specifies a directory", "error while loading shared libraries", "caused by:", "could not be found", "connection refused", "failed to initialize plugin config"} {
			if strings.Contains(lower, marker) {
				reasons = append(reasons, l)
				break
			}
		}
	}
	if len(reasons) > 8 {
		reasons = reasons[len(reasons)-8:]
	}
	tail := lines[max(0, len(lines)-8):]
	display := append(append([]string{}, reasons...), tail...)
	display = append(display, exitHints(append(reasons, journal...), s.UnitText)...)
	display = append(display, a.inUseHints(s, lines, unit)...)
	display = append(display, a.dockerDiagHints(s)...)
	seen := map[string]bool{}
	for _, l := range display {
		l = red.Redact(l)
		if seen[l] {
			continue
		}
		seen[l] = true
		if len(l) > 400 {
			l = l[:400] + "…"
		}
		a.fail(proto.EvDiag, s.Name, "%s", l)
	}
	hint := "journalctl -u " + unit
	if len(s.DiagLogs) > 0 {
		hint = strings.Join(s.DiagLogs, " ") + " ；" + hint
	}
	a.info(proto.EvDiag, s.Name, "完整日志：%s", hint)
}

func diagnosticLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if !isStackLine(line) && strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// exitHints 日志里常见的启动失败退出码：用直白的话说明，找得到的话直接指出缺的文件。
func exitHints(lines []string, unit string) []string {
	has := func(s string) bool {
		for _, l := range lines {
			if strings.Contains(l, s) {
				return true
			}
		}
		return false
	}
	var out []string
	switch {
	case has("226/NAMESPACE"):
		out = append(out, "（226/NAMESPACE：systemd 准备服务的隔离环境失败，常见原因是单元里 ReadWritePaths 等写的目录在服务器上不存在；"+
			"建好目录，或改配置 unitExtra 里的路径，不一定存在的路径前面加 -）")
	case has("status=127"):
		out = append(out, "（status=127：找不到要执行的命令。启动命令里的脚本，或脚本里要执行的程序不在服务器上）")
	case has("203/EXEC"):
		out = append(out, "（203/EXEC：启动命令的程序不存在或不能执行）")
	case has("200/CHDIR"):
		out = append(out, "（200/CHDIR：进不去工作目录：目录不存在，或运行用户没有权限）")
	case has("217/USER"):
		out = append(out, "（217/USER：运行用户在服务器上不存在）")
	case has("Failed to load environment files"):
		envPermDenied := false
		for _, l := range lines {
			if strings.Contains(l, "Failed to load environment files") {
				low := strings.ToLower(l)
				if strings.Contains(low, "permission denied") || strings.Contains(low, "eacces") {
					envPermDenied = true
					break
				}
			}
		}
		if envPermDenied {
			out = append(out, "（读取环境变量文件被拒绝 Permission denied：常见原因是 SELinux 拦截了 systemd 读取 /home 等目录下的环境文件，或文件/上级目录权限不足）")
		} else {
			out = append(out, "（环境变量文件不存在：检查配置里的 service.envFile）")
		}
	}
	if has("status=127") || has("203/EXEC") {
		for _, v := range append(unitValues(unit, "ExecStartPre"), unitValues(unit, "ExecStart")...) {
			for _, n := range execNeeds("ExecStart", v) {
				if n.reason != "program" && n.must == "" {
					continue
				}
				if _, err := os.Stat(n.path); err != nil {
					out = append(out, "服务器上没有 "+n.path)
				}
			}
		}
	}
	return out
}

// pruneReleases 保留最近 KeepReleases 个版本；当前版本与上一个可回滚版本永远保留。
func (a *Agent) pruneReleases(s *proto.AppSpec, previous string) {
	cur := a.current(s.Name)
	keep := map[string]bool{cur: true, a.previousGood(s.Name, cur): true}
	keep[previous] = true
	ids := a.listReleases(s.Name)
	var removed []string
	for i, id := range ids {
		if i < s.KeepReleases || keep[id] {
			continue
		}
		if proto.IsContainer(s.Type) {
			a.pruneDockerRelease(s, id)
		}
		if os.RemoveAll(a.releaseDir(s.Name, id)) == nil {
			os.RemoveAll(a.verMetaDir(s.Name, id))
			removed = append(removed, id)
		}
	}
	ents, _ := os.ReadDir(a.versionsDir(s.Name))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			os.RemoveAll(filepath.Join(a.versionsDir(s.Name), e.Name()))
		}
	}
	if len(removed) > 0 {
		a.info(proto.EvPrune, s.Name, "清理旧版本 %s", strings.Join(removed, ", "))
	}
	if proto.IsContainer(s.Type) {
		a.pruneDockerLayerCache()
	}
}

// placeFiles 把附带文件解到版本目录 dir 里（和程序放在一起）：归 root、组为运行用户的组，程序能读、不能改
// （目录 0750，文件 0640，可执行的 0750）。不能占用程序文件名和 Ferry 用的名字，已有的文件不覆盖。
func (a *Agent) placeFiles(src, dir, program string, gid int) (map[string]string, error) {
	exec := map[string]bool{}
	sums := map[string]string{}
	var tops []string
	err := extractTar(src, dir, func(name string, h *tar.Header) error {
		if err := proto.CheckExtraFile(name, program); err != nil {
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
			mode := os.FileMode(0o640)
			if rel, _ := filepath.Rel(dir, p); d.IsDir() || exec[filepath.ToSlash(rel)] {
				mode = 0o750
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

// ---------------------------------------------------------------- tar.gz

// extractTarGz 安全解压：只接受普通文件和目录，拒绝绝对路径、..、链接与设备文件。
func extractTarGz(src, dst string) error { return extractTar(src, dst, nil) }

// extractTar 同 extractTarGz；check 不为空时先用它检查每个条目（name 为整理过的相对路径，用 /）。
func extractTar(src, dst string, check func(name string, h *tar.Header) error) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := extractTarSafe(tar.NewReader(gz), dst, safeExtractOptions{
		rejectLinks:   true,
		fixedFileMode: 0o644,
		check:         check,
	}); err != nil {
		return err
	}
	return drainGzipTrailer(gz)
}

// lastReadySec 上一次成功部署这个应用时，从启动到就绪用了几秒（部署历史里最近的一条；没有记录为 0）。
func (a *Agent) lastReadySec(app string) int {
	lines, _ := tailFile(filepath.Join(a.meta(), "history.jsonl"), 400)
	for i := len(lines) - 1; i >= 0; i-- {
		var e proto.HistoryEntry
		if json.Unmarshal([]byte(lines[i]), &e) == nil && e.App == app && e.Action == "deploy" && e.Result == "OK" && e.ReadySec > 0 {
			return e.ReadySec
		}
	}
	return 0
}

// compareReady 新版本启动得比上一次慢很多时提醒（慢一倍以上且多了 10 秒以上：多半是启动时多做了事、连不上依赖在重试）。
func (a *Agent) compareReady(app string, now, prev int) {
	switch {
	case prev == 0:
		a.info(proto.EvReady, app, "这次从启动到就绪用了 %d 秒", now)
	case now >= prev*2 && now-prev >= 10:
		a.warn(proto.EvReady, app, "这次启动用了 %d 秒，上次只要 %d 秒：看看日志里有没有在重试连接、初始化变慢", now, prev)
	default:
		a.info(proto.EvReady, app, "这次从启动到就绪用了 %d 秒（上次 %d 秒）", now, prev)
	}
}

// reErrorLine 服务输出里算作错误的行：ERROR 级别的日志、异常（Java 的 Exception、Go 的 panic）。
var reErrorLine = regexp.MustCompile(`(?i)\b(error|fatal|panic)\b|exception|错误|异常`)

// countErrorLines 启动期间的输出里有几行错误（堆栈的 at ... 行不算，一个异常只算一次）。
func countErrorLines(lines []string) int {
	n := 0
	for _, l := range lines {
		if !isStackLine(l) && reErrorLine.MatchString(l) {
			n++
		}
	}
	return n
}

// lastErrorLines 上一次成功部署这个应用时，启动期间的错误行数（没有记录为 -1）。
func (a *Agent) lastErrorLines(app string) int {
	lines, _ := tailFile(filepath.Join(a.meta(), "history.jsonl"), 400)
	for i := len(lines) - 1; i >= 0; i-- {
		var e proto.HistoryEntry
		if json.Unmarshal([]byte(lines[i]), &e) == nil && e.App == app && e.Action == "deploy" && e.Result == "OK" && e.ErrorLines != nil {
			return *e.ErrorLines
		}
	}
	return -1
}

// compareErrors 启动期间的错误比上一次多了时提醒（多 5 行以上，或者以前没有、这次有）。
func (a *Agent) compareErrors(app string, now, prev int) {
	switch {
	case now == 0:
		return
	case prev < 0:
		a.warn(proto.EvReady, app, "启动期间服务输出里有 %d 行错误（error、exception），看看日志", now)
	case now > prev+5 || (prev == 0 && now > 0):
		a.warn(proto.EvReady, app, "启动期间有 %d 行错误，上次是 %d 行：看看日志里多出来的是什么", now, prev)
	default:
		a.info(proto.EvReady, app, "启动期间有 %d 行错误（上次 %d 行）", now, prev)
	}
}
