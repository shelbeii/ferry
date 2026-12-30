// Package engine 在本机编排一次部署：连接 → 预检 → 构建 → 检查产物 → 上传（增量）→ 服务器逐个切换 → 汇总。
package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/settings"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/artifact"
	"github.com/captain/ferry/internal/build"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/gitinfo"
	"github.com/captain/ferry/internal/jdk"
	"github.com/captain/ferry/internal/nginxrt"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/zipx"
)

// Reporter 过程输出（终端或 JSON）。
type Reporter interface {
	Step(format string, args ...any)
	Info(format string, args ...any)
	Warn(format string, args ...any)
	Error(format string, args ...any)
	Event(target string, ev proto.Event)
	Progress(label string, done, total int64)
	BuildOutput() io.Writer
	Confirm(prompt string) bool
	// Secret 询问密码（不回显）；不能交互时返回 false
	Secret(prompt string) (string, bool)
}

// Engine 一个配置文件上的操作。
type Engine struct {
	DisableAgentInstall bool // Refuse to install or replace the agent for AI and MCP requests.
	File                *config.File
	Rep                 Reporter
	Yes                 bool // 跳过确认
	AcceptNewHostKey    bool
	Settings            settings.Settings
	// Pool 连接池（ferry serve 里）；为空时每次操作新建连接、用完关闭
	Pool *Pool
	// Ctx 本次请求的上下文：取消时中断正在执行的远程命令、上传与构建
	Ctx context.Context
	// Getenv 读环境变量（ferry serve 里每个请求带自己的环境）；为空时用 os.Getenv
	Getenv func(string) string
	// Background 桌面版的后台自动刷新：只用连接池里已有的连接（没有就返回 ErrNotConnected，不新建），
	// 用过也不算「使用」，不推迟空闲断开
	Background        bool
	FileSudo          bool // 本次文件操作显式选择了提权
	AIIncludeDirectDB bool // 内置 AI 助手包含已勾选允许 AI 查询的直连（非 SSH 隧道）数据库

	projectDir        string
	uploadStreamLimit int
	dockerSave        *dockerSaveCache
}

func (e *Engine) ctx() context.Context {
	if e.Ctx != nil {
		return e.Ctx
	}
	return context.Background()
}

func (e *Engine) getenv(k string) string {
	if e.Getenv != nil {
		return e.Getenv(k)
	}
	return os.Getenv(k)
}

// ProjectDir 本项目在数据目录下的目录（构建日志、本机部署历史）。第一次用到时把旧版本放在配置文件旁 .ferry/ 的数据搬过来。
func (e *Engine) ProjectDir() string {
	if e.projectDir == "" {
		if msg, err := appdir.MigrateProject(e.File.Project, e.File.Path); err != nil {
			e.Rep.Warn("迁移旧数据失败：%v", err)
		} else if msg != "" {
			e.Rep.Info("%s", msg)
		}
		e.projectDir = appdir.ProjectDir(e.File.Project, e.File.Path)
	}
	return e.projectDir
}

// DeployOptions 部署选项。
type DeployOptions struct {
	SkipBuild  bool
	Full       bool // 不用增量上传
	NoRollback bool
	// KeepPerms 不自动修正权限（默认会把运行用户访问不了的目录 / 文件、不安全的部署目录改好）
	KeepPerms bool
	// ReviewDigest 可选：审阅部署时读取到的配置摘要（ferry inspect 的 reviewDigest）；不一致时拒绝启动部署。
	ReviewDigest string
	// Keep 这次部署保留服务器上的（应用名 → 列表，代替 ferry.yaml 里的 artifact.keep；没有的应用按配置）
	Keep map[string][]*config.KeepItem
	// Rollout 部署到多台时怎么切换（分批、先发几台、失败时回滚）；没给的项用 ferry.yaml 的 rollout
	Rollout RolloutOptions
}

// DeployReport 部署结果。
// DeployOptionNotes 部署可选项在确认框里的说明（全量上传、失败保留、不改权限、这次保留的文件）。
func DeployOptionNotes(o DeployOptions) []string {
	var out []string
	if o.Full {
		out = append(out, "上传：全量上传（不用增量）")
	}
	if o.NoRollback {
		out = append(out, "失败时：保留失败版本，不自动回滚（排查用）")
	}
	if o.KeepPerms {
		out = append(out, "权限：不自动修正（按服务器上现有的）")
	}
	if len(o.Keep) > 0 {
		if b, err := json.Marshal(o.Keep); err == nil {
			out = append(out, "这次保留服务器上的："+string(b))
		}
	}
	return out
}

type DeployReport struct {
	Target  string `json:"target"`
	Release string `json:"release"`
	// Git 这台服务器上部署的应用都是同一个仓库的同一个提交时是它，否则为空（看 AppGit）
	Git gitinfo.Info `json:"git"`
	// AppGit 各应用的提交（不在 git 仓库里的应用 Commit 为空）
	AppGit  DeployGit          `json:"appGit,omitempty"`
	Apps    []proto.AppOutcome `json:"apps"`
	Upload  int64              `json:"upload"`  // 实际上传字节
	Total   int64              `json:"total"`   // 全量大小
	Elapsed time.Duration      `json:"elapsed"` // 纳秒
	// Error 这台失败的原因（部署到多台时看是哪台）
	Error string `json:"error,omitempty"`
	// Reverted 别的服务器失败后，这台这次部署成功的应用已回滚到部署前的版本（rollout.onFailure: rollback）
	Reverted       bool     `json:"reverted,omitempty"`
	RecoveryIssues []string `json:"recoveryIssues,omitempty"`
	Traffic        string   `json:"traffic,omitempty"` // drained | restored | unknown
}

// ErrCanceled 用户取消。
var ErrCanceled = errors.New("已取消")

// ErrNotConnected 后台自动刷新时没有可用的连接（空闲断开了、手动断开了）。
var ErrNotConnected = errors.New("没有连着服务器，不自动连接")

// item 一个要部署的应用及其产物。
type item struct {
	app          *config.App
	spec         proto.AppSpec
	secrets      *proto.AppSecretValues
	local        string // 本机产物路径（static 为目录）
	file         string // 要上传的文件（static 为打好的 tar.gz）
	sha          string
	size         int64
	buildKey     string // 本目标该应用命中的构建键（用于隔离多目标打包缓存）
	notBefore    time.Time
	localMutable bool // 多目标共享同一本机路径且存在不同构建时为 true，避免增量读取已被后续目标覆盖的目录
	info         *artifact.Info
	// 附带文件：本机路径与放到的位置；打好的 tar.gz 与它的 sha256、大小
	files     []artifact.ExtraFile
	filesTar  string
	filesSHA  string
	filesSize int64
	// site 静态站点各文件的 sha256（和服务器上的版本比，只传变化的）
	site []proto.SiteFile
	// dockerImage type: docker 本机准备好的镜像信息（build 或 transfer: save）
	dockerImage *dockerImageArtifact
	// composeImages / composeBundle type: compose 本机构建的服务镜像与 compose 文件包
	composeImages     map[string]*dockerImageArtifact
	composeBundle     string
	composeBundleSHA  string
	composeBundleSize int64
}

// targetPlan 一个目标上的部署。
type targetPlan struct {
	t     *config.Target
	apps  []*config.App
	items []*item
	s     *session
	pf    *proto.Preflight
	// needRuntimes 服务器上还没有、部署时要安装的 JDK 大版本
	needRuntimes []int
	// needPins 锁定版本、服务器上还没有它自己链接的 JDK（部署时建链接，没装过的先上传）
	needPins []pinNeed
	// needNginx 部署根目录下还没有、部署时要安装的 nginx（链接名：nginx、nginx-1.30）
	needNginx []string
	// before 部署前各应用在运行的版本（读不到、第一次部署时没有）：多台部署失败时回滚到它
	before map[string]string
	// failed onFailure: continue 下在切换前（连接/预检/装运行环境/上传）失败的原因
	failed error
}

// Deploy 部署到一个或多个目标。先并行连接并预检全部目标、确认一次；然后构建（与前面目标完全相同的构建不重复执行）→
// 打包（相同产物去重）→ 同时上传 → 按 rollout 方式切换。
func (e *Engine) Deploy(targets []string, names []string, o DeployOptions) ([]*DeployReport, error) {
	started := time.Now()
	reports, err := e.deploy(targets, names, o)
	e.notifyDeploy(targets, reports, time.Since(started), err)
	return reports, err
}

func (e *Engine) deploy(targets []string, names []string, o DeployOptions) ([]*DeployReport, error) {
	if len(targets) == 0 {
		return nil, errors.New("没有指定目标")
	}
	origFile := e.File
	if o.ReviewDigest != "" && o.ReviewDigest != origFile.ReviewDigest() {
		return nil, errors.New("项目配置在审阅后已发生变化，请重新打开部署审阅并核对最新配置")
	}
	id := releaseID()
	f := origFile.WithRuntimeBuiltins(map[string]string{"release": id})
	e.File = f
	defer func() { e.File = origFile }()
	// 预先初始化项目数据目录，避免多台服务器并发切换写 history.jsonl 时竞争迁移。
	_ = e.ProjectDir()
	rp := e.rolloutOf(o.Rollout)
	var plans []*targetPlan
	seen := map[string]bool{}
	for _, tn := range targets {
		t, err := f.Target(tn)
		if err != nil {
			return nil, err
		}
		if seen[t.Name] {
			continue
		}
		seen[t.Name] = true
		apps, err := f.Select(t, names)
		if err != nil {
			return nil, err
		}
		p := &targetPlan{t: t, apps: apps}
		lookup := e.appSecretLookup(t)
		for _, a := range apps {
			spec, err := Spec(f, t, a)
			if err != nil {
				return nil, err
			}
			values, err := appSecretValues(t, a, lookup)
			if err != nil {
				return nil, err
			}
			if keep, ok := o.Keep[a.Name]; ok {
				if spec.Keep, err = KeepSpec(a, spec.FileName, keep); err != nil {
					return nil, fmt.Errorf("%s 这次保留的：%w", a.Name, err)
				}
			}
			tls := spec.TLS
			if spec.HTTPS != nil {
				tls = &spec.HTTPS.TLS
			}
			if tls != nil && tls.DNS != "" {
				// DNS 验证的密钥：服务器上存一份，每天续期时用
				if tls.DNSCred = e.DNSCred(tls.DNS); tls.DNSCred == nil {
					e.Rep.Warn("%s：这台电脑上没有 %s 的 DNS 密钥，用服务器上以前存的（没有的话证书申请不下来，在设置 → 部署里填上）", a.Name, tls.DNS)
				}
			}
			local, err := LocalArtifact(f, t, a)
			if err != nil {
				return nil, err
			}
			files, err := LocalFiles(f, t, a)
			if err != nil {
				return nil, err
			}
			p.items = append(p.items, &item{app: a, spec: spec, secrets: values, local: local, files: files})
		}
		plans = append(plans, p)
	}
	if em := unwrapTargetStateEmitter(e.Rep); em != nil {
		for _, p := range plans {
			em.Emit("target-state", map[string]any{"target": p.t.Name, "phase": "pending", "msg": "等待中", "release": id})
		}
	}
	git := appGits(f, plans)
	if err := e.verifyDeployGit(git); err != nil {
		return nil, err
	}
	if note := localPathVarsNote(f, targets); note != "" {
		e.Rep.Warn("%s", note)
	}
	var deployed []*config.App
	for _, p := range plans {
		for _, it := range p.items {
			deployed = append(deployed, it.app)
		}
	}
	for _, w := range f.AppWarnings(deployed) {
		e.Rep.Warn("%s", w)
	}
	if needsLocalDocker(plans) {
		if err := artifact.CheckLocalDocker(e.dockerCtx()); err != nil {
			return nil, err
		}
	}

	// 先连接、预检全部目标：多台时并行执行；非 continue 模式下任何一台有问题都不开始构建
	defer func() {
		for _, p := range plans {
			if p.s != nil {
				p.s.close()
			}
		}
	}()
	mode := ""
	if !o.KeepPerms && !e.Settings.Deploy.KeepPerms {
		mode = agentFixPlan
	}
	if err := e.connectAndPreflightAll(plans, mode, rp.cont()); err != nil {
		return nil, err
	}

	// 预览时检查回滚能力。切换成功后以 agent 持锁返回的前序版本为准。
	e.fetchReleasesAll(plans, git)

	confirm := false
	var tnames, prod []string
	active := healthyPlans(plans)
	if rp.rollback() && len(active) > 1 {
		if err := requireBaselines(active); err != nil {
			return nil, err
		}
	}
	if len(active) == 0 {
		return nil, errors.New("没有可部署的目标服务器")
	}
	for _, p := range active {
		if err := e.checkDeployer(p.t, "部署"); err != nil {
			return nil, err
		}
		confirm = confirm || p.t.NeedConfirm()
		tnames = append(tnames, p.t.Name)
		if p.t.Production {
			prod = append(prod, p.t.Name)
		}
	}
	if (confirm || len(prod) > 0) && !e.Yes {
		var list []string
		for _, a := range active[0].apps {
			list = append(list, a.Name)
		}
		q := fmt.Sprintf("部署 %s 到 %s（版本 %s，提交 %s）？", strings.Join(list, ", "), strings.Join(tnames, "、"), id, git.Short())
		q = deploymentPreview(active, rp, o.NoRollback) + "\n" + q
		if !e.confirmProduction(q, prod) {
			return nil, ErrCanceled
		}
	}

	// 确认之后、构建之前：并行修正权限并重新检查
	if err := e.fixPermsAll(plans, rp.cont()); err != nil {
		return nil, err
	}

	// 服务器上还没有的运行环境：先本机去重下载，再并行上传安装
	if err := e.installRuntimesAll(plans, rp.cont()); err != nil {
		return nil, err
	}

	tmp, err := os.MkdirTemp(appdir.TempDir(), "deploy-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	built := map[string]builtStep{}
	builtDocker := map[string]*dockerImageArtifact{}
	packs := newPackCache()
	ready := healthyPlans(plans)
	mutableLocals := e.mutableBuildLocals(ready, o.SkipBuild)
	// 1. 按构建签名稳定分组后再依次构建、检查产物、打包（防止 [prod-a, staging, prod-b] 交叉覆盖后误复用）；
	//    上传与滚动切换仍严格按原始 plans 顺序执行。
	for _, p := range e.groupPlansByBuild(ready, o.SkipBuild) {
		if err := e.readyTarget(p, filepath.Join(tmp, p.t.Name), o, built, builtDocker, packs, mutableLocals); err != nil {
			return nil, fmt.Errorf("%s：%w", p.t.Name, err)
		}
	}
	// 2. 同时上传到各健康目标；默认（stop/rollback）有一台没传成功就都不切换；continue 模式下跳过失败台继续切换其余台
	uploadTargets := healthyPlans(plans)
	ups := e.uploadAll(uploadTargets, len(plans) > 1, id, git, tmp, !o.Full)
	var failedUpload []*targetPlan
	var switchPlans []*targetPlan
	var switchUps []uploaded
	for i, u := range ups {
		if u.err != nil {
			failedUpload = append(failedUpload, uploadTargets[i])
			uploadTargets[i].failed = u.err
		} else {
			switchPlans = append(switchPlans, uploadTargets[i])
			switchUps = append(switchUps, u)
		}
	}
	if len(failedUpload) > 0 {
		if !rp.cont() || len(switchPlans) == 0 {
			e.dropStages(uploadTargets, ups)
			for i, u := range ups {
				if u.err != nil {
					return nil, fmt.Errorf("%s 应用产物上传失败，停止切换各服务器的应用版本：%w", uploadTargets[i].t.Name, u.err)
				}
			}
		}
		var names []string
		for _, p := range failedUpload {
			names = append(names, p.t.Name)
		}
		e.Rep.Warn("%s 应用产物上传失败，其余 %d 台服务器已上传", strings.Join(names, "、"), len(switchPlans))
	}
	// 3. 切换：按 rollout 策略（串行 / 全部并行 / 分批 / 灰度）切换
	var switched []*DeployReport
	switchErr := e.checkPreparedRollout(plans, rp, &o.Rollout)
	if switchErr != nil {
		e.dropStages(switchPlans, switchUps)
	} else {
		switched, switchErr = e.switchAllWithMulti(switchPlans, len(plans) > 1, switchUps, id, git, tmp, o)
	}
	for _, r := range switched {
		e.localHistory(r)
	}
	// 将切换前因 onFailure: continue 跳过的失败目标按原始目标顺序合入最终报告与错误摘要。
	byName := make(map[string]*DeployReport, len(switched))
	for _, r := range switched {
		byName[r.Target] = r
	}
	var merged []*DeployReport
	var preFailed []string
	var firstPreErr error
	for _, p := range plans {
		if r := byName[p.t.Name]; r != nil {
			merged = append(merged, r)
		} else if p.failed != nil {
			merged = append(merged, &DeployReport{Target: p.t.Name, Release: id, Error: p.failed.Error()})
			preFailed = append(preFailed, p.t.Name)
			if firstPreErr == nil {
				firstPreErr = fmt.Errorf("%s：%w", p.t.Name, p.failed)
			}
		}
	}
	if len(preFailed) == 0 {
		return merged, switchErr
	}
	if switchErr == nil {
		if len(preFailed) == 1 {
			return merged, firstPreErr
		}
		return merged, fmt.Errorf("%s 失败（%w）", strings.Join(preFailed, "、"), firstPreErr)
	}
	return merged, fmt.Errorf("%s 失败；%w", strings.Join(preFailed, "、"), switchErr)
}

type builtStep struct {
	start   time.Time
	workdir string
}

func normLocalPath(p string) string {
	c := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(c)
	}
	return c
}

func buildStepsSignature(steps []*build.Step) string {
	if len(steps) == 0 {
		return ""
	}
	parts := make([]string, len(steps))
	for i, st := range steps {
		parts[i] = st.Key()
	}
	return strings.Join(parts, "\x00")
}

// groupPlansByBuild 按目标构建签名稳定分组（不改变同一分组内或上传/切换阶段的原始目标顺序），
// 确保共享构建签名（如 [prod-a, staging, prod-b] 中的 prod-a 与 prod-b）连续打包/快照，避免中间其他环境构建覆盖工作区产物。
func (e *Engine) groupPlansByBuild(plans []*targetPlan, skipBuild bool) []*targetPlan {
	if skipBuild || len(plans) <= 2 {
		return plans
	}
	var order []string
	groups := map[string][]*targetPlan{}
	for _, p := range plans {
		steps, _ := build.Plan(e.File, p.t, p.apps)
		sig := buildStepsSignature(steps)
		if _, seen := groups[sig]; !seen {
			order = append(order, sig)
		}
		groups[sig] = append(groups[sig], p)
	}
	out := make([]*targetPlan, 0, len(plans))
	for _, sig := range order {
		out = append(out, groups[sig]...)
	}
	return out
}

// mutableBuildLocals 检测多目标部署中是否存在同一本机产物路径被不同构建步骤覆盖的情况。
func (e *Engine) mutableBuildLocals(plans []*targetPlan, skipBuild bool) map[string]bool {
	if skipBuild || len(plans) <= 1 {
		return nil
	}
	keysByLocal := map[string]map[string]bool{}
	for _, p := range plans {
		steps, err := build.Plan(e.File, p.t, p.apps)
		if err != nil {
			continue
		}
		targetSig := buildStepsSignature(steps)
		appBuildKey := map[*config.App]string{}
		for _, st := range steps {
			k := st.Key()
			for _, a := range st.Apps {
				appBuildKey[a] = k
			}
		}
		for _, it := range p.items {
			if proto.IsContainer(it.app.Type) || it.local == "" {
				continue
			}
			clean := normLocalPath(it.local)
			if keysByLocal[clean] == nil {
				keysByLocal[clean] = map[string]bool{}
			}
			k := appBuildKey[it.app]
			if k == "" {
				// 共享多模块构建输出的次级应用本身未显式挂 build 时，继承当前目标的完整构建签名参与隔离判定
				k = targetSig
			}
			keysByLocal[clean][k] = true
		}
	}
	mutable := map[string]bool{}
	for clean, keys := range keysByLocal {
		if len(keys) > 1 {
			mutable[clean] = true
		}
	}
	return mutable
}

func snapshotArtifactFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// readyTarget 一个目标上：构建、检查产物、打包（还没连服务器做改动）。
func (e *Engine) readyTarget(p *targetPlan, tmp string, o DeployOptions, built map[string]builtStep, builtDocker map[string]*dockerImageArtifact, packs *packCache, mutableLocals map[string]bool) error {
	t, s, items := p.t, p.s, p.items
	if len(e.File.Targets) > 1 {
		e.Rep.Step("目标 %s", t.Name)
	}
	if !o.SkipBuild {
		if err := e.runBuilds(t, p.apps, items, built); err != nil {
			return err
		}
	}
	e.Rep.Step("检查产物")
	for _, it := range items {
		if it.app.Type == proto.TypeDocker {
			if err := e.prepareDockerItem(p, it, o, builtDocker); err != nil {
				return err
			}
			continue
		}
		if it.app.Type == proto.TypeCompose {
			if err := e.prepareComposeItem(p, it, o, tmp, builtDocker); err != nil {
				return err
			}
			continue
		}
		info, err := artifact.Check(it.app, it.local, it.notBefore, s.arch)
		if err != nil {
			return err
		}
		it.info = info
		if err := e.checkJava(p, it); err != nil {
			return err
		}
		note := ""
		if len(info.Notes) > 0 {
			note = "，" + strings.Join(info.Notes, "，")
		}
		if info.Files > 0 {
			e.Rep.Info("%-12s %s（%d 个文件，%s）", it.app.Name, it.local, info.Files, humanBytes(info.Size))
		} else {
			e.Rep.Info("%-12s %s（%s%s）", it.app.Name, filepath.Base(it.local), humanBytes(info.Size), note)
		}
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	var err error
	for _, it := range items {
		if proto.IsContainer(it.app.Type) {
			if err := e.packFiles(it, tmp, packs); err != nil {
				return err
			}
			continue
		}
		it.file = it.local
		if proto.DirService(it.app.Type) {
			excludes := artifact.Excludes(it.app)
			key := dirPackKey(it.app.Type, it.local, excludes, it.spec.Executables, it.buildKey, it.notBefore)
			if packs != nil {
				if cached, ok := packs.dirPacks[key]; ok {
					it.file, it.sha, it.size = cached.file, cached.sha, cached.size
					if err := e.packFiles(it, tmp, packs); err != nil {
						return err
					}
					continue
				}
			}
			it.file = filepath.Join(tmp, it.app.Name+".tar.gz")
			exec := map[string]bool{}
			for _, x := range it.spec.Executables {
				exec[x] = true
			}
			if err := artifact.PackDirExclude(it.local, it.file, excludes, exec); err != nil {
				return fmt.Errorf("%s 打包失败：%w", it.app.Name, err)
			}
			if it.sha, it.size, err = zipx.FileSHA256(it.file); err != nil {
				return err
			}
			if packs != nil {
				packs.dirPacks[key] = packedDir{file: it.file, sha: it.sha, size: it.size}
			}
			if err := e.packFiles(it, tmp, packs); err != nil {
				return err
			}
			continue
		}
		if it.app.Type == proto.TypeStatic {
			if mutableLocals[normLocalPath(it.local)] {
				it.localMutable = true
			}
			excludes := artifact.Excludes(it.app)
			key := dirPackKey(it.app.Type, it.local, excludes, nil, it.buildKey, it.notBefore)
			if packs != nil {
				if cached, ok := packs.dirPacks[key]; ok {
					it.file, it.sha, it.size, it.site = cached.file, cached.sha, cached.size, cached.site
					if err := e.packFiles(it, tmp, packs); err != nil {
						return err
					}
					continue
				}
			}
			it.file = filepath.Join(tmp, it.app.Name+".tar.gz")
			if err := artifact.PackDirOnlyExclude(it.local, it.file, nil, excludes); err != nil {
				return fmt.Errorf("%s 打包失败：%w", it.app.Name, err)
			}
			if it.site, err = artifact.SiteManifestExclude(it.local, excludes); err != nil {
				return fmt.Errorf("%s 读取站点文件失败：%w", it.app.Name, err)
			}
			if it.sha, it.size, err = zipx.FileSHA256(it.file); err != nil {
				return err
			}
			if packs != nil {
				packs.dirPacks[key] = packedDir{file: it.file, sha: it.sha, size: it.size, site: it.site}
			}
			if err := e.packFiles(it, tmp, packs); err != nil {
				return err
			}
			continue
		}
		if mutableLocals[normLocalPath(it.local)] {
			snapKey := fileSnapKey(normLocalPath(it.local), it.buildKey, it.notBefore)
			if packs != nil {
				if cached, ok := packs.fileSnaps[snapKey]; ok {
					it.file, it.sha, it.size = cached.file, cached.sha, cached.size
					if err := e.packFiles(it, tmp, packs); err != nil {
						return err
					}
					continue
				}
			}
			snap := filepath.Join(tmp, it.app.Name+".artifact")
			if err := snapshotArtifactFile(it.local, snap); err != nil {
				return fmt.Errorf("%s 快照构建产物失败：%w", it.app.Name, err)
			}
			it.file = snap
			if it.sha, it.size, err = zipx.FileSHA256(it.file); err != nil {
				return err
			}
			if packs != nil {
				packs.fileSnaps[snapKey] = packedFile{file: it.file, sha: it.sha, size: it.size}
			}
			if err := e.packFiles(it, tmp, packs); err != nil {
				return err
			}
			continue
		}
		if it.sha, it.size, err = zipx.FileSHA256(it.file); err != nil {
			return err
		}
		if err := e.packFiles(it, tmp, packs); err != nil {
			return err
		}
	}
	return nil
}

// switchTarget 一个目标上：让 agent 部署已上传的文件（切换版本、启动、等待就绪）；增量拼装或校验不过时全量上传重试一次。
func (e *Engine) switchTarget(p *targetPlan, u uploaded, id string, git DeployGit, tmp string, o DeployOptions) (*DeployReport, error) {
	started := u.started
	t, s, items := p.t, p.s, p.items
	rep := &DeployReport{Target: t.Name, Release: id, AppGit: DeployGit{}}
	for _, it := range items {
		rep.AppGit[it.app.Name] = git[it.app.Name]
	}
	rep.Git, _ = rep.AppGit.Common()
	delta := u.delta
	for attempt := 0; ; attempt++ {
		req, up, total, err := u.req, u.up, u.total, error(nil)
		if attempt > 0 {
			if req, up, total, err = e.upload(s, items, id, git, tmp, delta); err != nil {
				return nil, err
			}
		}
		rep.Upload += up
		rep.Total = total
		req.NoRollback = o.NoRollback
		if attempt == 0 {
			if err := e.backupBefore(s); err != nil {
				s.discardStage(req.Stage)
				return nil, err
			}
		}
		e.Rep.Step("部署到 %s", t.Name)
		r, err := s.call("deploy", req)
		if err != nil {
			return nil, err
		}
		if r.RC == proto.CodeVerify && delta && attempt == 0 {
			e.Rep.Warn("增量拼装或校验未通过（服务器未改动），改为全量上传重试")
			delta = false
			continue
		}
		var out proto.DeployOutcome
		if len(r.Data) > 0 || r.RC == proto.CodeOK {
			if err := json.Unmarshal(r.Data, &out); err != nil {
				return nil, fmt.Errorf("无法确认部署结果：%w", err)
			}
		}
		rep.Apps = out.Apps
		rep.Elapsed = time.Since(started)
		for _, app := range out.Apps {
			if app.Previous != nil {
				if p.before == nil {
					p.before = map[string]string{}
				}
				p.before[app.App] = *app.Previous
			}
		}
		switch r.RC {
		case proto.CodeOK:
			return rep, nil
		case proto.CodeLocked:
			return rep, errors.New("另一个部署/回滚/启停正在进行，稍后再试")
		case proto.CodeVerify:
			return rep, fmt.Errorf("上传文件校验未通过，未改动任何应用：%s", r.Msg)
		default:
			if out.SELinux != nil {
				return rep, &SELinuxBlockedError{Target: t.Name, Block: *out.SELinux, Msg: "部署失败：" + r.Msg}
			}
			return rep, fmt.Errorf("部署失败：%s", r.Msg)
		}
	}
}

// packFiles 把应用的附带文件打成 tar.gz（放进版本目录、和程序放在一起）；多目标完全相同时复用缓存包。
func (e *Engine) packFiles(it *item, tmp string, packs *packCache) error {
	if len(it.files) == 0 {
		return nil
	}
	key := extraPackKey(it.files, it.buildKey, it.notBefore)
	if packs != nil {
		if cached, ok := packs.extraPacks[key]; ok {
			it.filesTar, it.filesSHA, it.filesSize = cached.tar, cached.sha, cached.size
			e.Rep.Info("%-12s 附带文件 %s（%d 个文件，%s）", it.app.Name, strings.Join(extraNames(it.files), "、"), cached.count, humanBytes(cached.size))
			return nil
		}
	}
	it.filesTar = filepath.Join(tmp, it.app.Name+".files.tar.gz")
	n, size, err := artifact.PackFiles(it.files, it.filesTar)
	if err != nil {
		return fmt.Errorf("%s 的附带文件：%w", it.app.Name, err)
	}
	if it.filesSHA, it.filesSize, err = zipx.FileSHA256(it.filesTar); err != nil {
		return err
	}
	if packs != nil {
		packs.extraPacks[key] = packedExtra{tar: it.filesTar, sha: it.filesSHA, size: it.filesSize, count: n}
	}
	e.Rep.Info("%-12s 附带文件 %s（%d 个文件，%s）", it.app.Name, strings.Join(extraNames(it.files), "、"), n, humanBytes(size))
	return nil
}

func extraNames(files []artifact.ExtraFile) []string {
	names := make([]string, len(files))
	for i, x := range files {
		names[i] = x.To
	}
	return names
}

var (
	releaseIDMu   sync.Mutex
	lastReleaseMS int64
)

// releaseID 生成严格递增的版本 ID：YYYYMMDD-HHMMSS-<3位毫秒><4位随机 base36>。
// 长度 23（后缀 7 位，严格符合 agent 与旧版 agent 的 reID 规则 ^[0-9]{8}-[0-9]{6}-[0-9a-z]{4,12}$），
// 且使用本地时区与进程内单调毫秒下界，保证同一秒甚至同一毫秒内连续多次部署在字典序上依然严格新 > 旧。
func releaseID() string {
	now := time.Now()
	nowMS := now.UnixMilli()
	releaseIDMu.Lock()
	if nowMS <= lastReleaseMS {
		nowMS = lastReleaseMS + 1
	}
	lastReleaseMS = nowMS
	releaseIDMu.Unlock()
	t := time.UnixMilli(nowMS).In(now.Location())
	b := make([]byte, 4)
	rand.Read(b)
	const chars = "0123456789abcdefghijklmnopqrstuvwxyz"
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return fmt.Sprintf("%s-%03d%s", t.Format("20060102-150405"), t.Nanosecond()/1e6, string(b))
}

const (
	agentFixPlan  = "plan"
	agentFixApply = "apply"
)

// preflight 预检。fix 为 plan 时列出部署时会自动修正的权限；apply 时修正后重新检查。
func (e *Engine) preflight(s *session, items []*item, fix string) (*proto.Preflight, error) {
	specs := make([]proto.AppSpec, len(items))
	for i, it := range items {
		specs[i] = it.spec
		if r := it.spec.Requirements; r != nil {
			req := *r
			req.AvailableSecretEnv = availableSecretEnv(it.secrets)
			specs[i].Requirements = &req
		}
	}
	var p proto.Preflight
	if err := s.callData("preflight", &proto.Request{Apps: specs, FixPerms: fix, AllowPublicPerms: e.Settings.Deploy.AllowPublicPerms}, &p); err != nil {
		return nil, err
	}
	if fix != agentFixApply {
		e.Rep.Info("%s，%s，systemd %d", p.OS, p.Arch, p.Systemd)
		for _, w := range p.Warnings {
			e.Rep.Warn("%s", w)
		}
		for _, f := range p.Fixable {
			e.Rep.Info("部署时会自动修正：%s", f)
		}
	}
	for _, f := range p.Fixed {
		e.Rep.Info("已修正：%s", f)
	}
	if len(p.Problems) > 0 {
		for _, pr := range withVarHints(e.File, s.t, items, p.Problems) {
			e.Rep.Error("%s", pr)
		}
		what := "服务器上没有做任何改动"
		if len(p.Fixed) > 0 {
			what = fmt.Sprintf("已自动修正了 %d 处权限，其余的需要手动处理", len(p.Fixed))
		}
		return nil, fmt.Errorf("目标 %s 预检未通过：%d 个问题（见上方说明），处理后重新部署；%s", s.t.Name, len(p.Problems), what)
	}
	return &p, nil
}

// checkJava 构建之后、上传之前：服务器上的 java 版本够不够运行这个 jar。不够时直接停下，服务器上什么都不动。
func (e *Engine) checkJava(p *targetPlan, it *item) error {
	if it.spec.Type != proto.TypeJava || it.info == nil || p.pf == nil {
		return nil
	}
	need := artifact.JavaOf(it.info.ClassMajor)
	if need > 0 && it.spec.RuntimeJava > 0 {
		if it.spec.RuntimeJava >= need {
			return nil
		}
		e.Rep.Error("%s 需要 Java %d 或更高（jar 的 class 文件版本 %d），但配置的 runtime.java 是 %d\n修复：把配置里 %s 的 service.runtime 改成 {java: %d}，Ferry 会自动提供 JDK %d",
			it.app.Name, need, it.info.ClassMajor, it.spec.RuntimeJava, it.app.Name, need, need)
		return &JavaMismatchError{App: it.app.Name, Need: need, Have: it.spec.RuntimeJava}
	}
	j, ok := p.pf.Javas[it.spec.Java]
	if need == 0 || !ok {
		return nil
	}
	if j.Major == 0 {
		e.Rep.Warn("%s：读不出服务器上 %s 的版本（%s），无法确认它能运行需要 Java %d 的 jar", it.app.Name, j.Path, j.Error, need)
		return nil
	}
	if j.Major >= need {
		return nil
	}
	var ok17 []string
	for _, c := range p.pf.JavaFound {
		if c.Major >= need {
			ok17 = append(ok17, fmt.Sprintf("%s（Java %d）", c.Path, c.Major))
		}
	}
	msg := fmt.Sprintf("%s 需要 Java %d 或更高（jar 的 class 文件版本 %d），但 %s 上的 %s 是 Java %d（%s），启动会报 UnsupportedClassVersionError",
		it.app.Name, need, it.info.ClassMajor, p.t.Name, j.Path, j.Major, j.Version)
	fix := fmt.Sprintf("改用 Ferry 提供的 JDK：在配置里 %s 的 service 下写 runtime: {java: %d}（并去掉 java），部署时自动下载并上传；或在服务器上安装 JDK %d+ 后把 service.java 改成它的路径", it.app.Name, need, need)
	if len(ok17) > 0 {
		fix = fmt.Sprintf("服务器上已有：%s，把配置里 %s 的 service.java 改成其中一个；或改用 Ferry 提供的 JDK（service.runtime: {java: %d}）", strings.Join(ok17, "、"), it.app.Name, need)
	}
	e.Rep.Error("%s\n修复：%s", msg, fix)
	return &JavaMismatchError{App: it.app.Name, Need: need, Have: j.Major}
}

// JavaMismatchError 服务器上的 java 不够新（桌面版据此提供「改用 Ferry 提供的 JDK」）。
type JavaMismatchError struct {
	App        string
	Need, Have int
}

func (e *JavaMismatchError) Error() string {
	return fmt.Sprintf("%s 的 java 版本不够（需要 %d，现在是 %d），没有上传，服务器上没有做任何改动", e.App, e.Need, e.Have)
}

// JSONDetail --json 输出的附加信息。
func (e *JavaMismatchError) JSONDetail() map[string]any {
	return map[string]any{"kind": "java-mismatch", "app": e.App, "need": e.Need, "have": e.Have}
}

// pinNeed 一个锁定版本的 JDK：版本、大版本，服务器上已经装过的话是它的 ID（只建链接，不用上传）。
type pinNeed struct {
	version string
	java    int
	have    string
}

// planRuntimes 预检之后：服务器上还没有的 JDK（部署时安装）。
func (e *Engine) planRuntimes(p *targetPlan) {
	seen := map[int]bool{}
	pinned := map[string]bool{}
	for _, it := range p.items {
		n := it.spec.RuntimeJava
		if v := it.spec.RuntimeVersion; n > 0 && v != "" {
			if !pinned[proto.JavaPinLink(v)] {
				pinned[proto.JavaPinLink(v)] = true
				e.planPin(p, it.app.Name, n, v)
			}
			continue
		}
		if n == 0 || seen[n] {
			continue
		}
		seen[n] = true
		if r, ok := p.pf.Runtimes[n]; ok {
			e.Rep.Info("%s 使用服务器上 Ferry 提供的 JDK %d（%s）", it.app.Name, n, r.ID)
			continue
		}
		p.needRuntimes = append(p.needRuntimes, n)
		arch := jdk.ArchOf(p.s.arch)
		if m := jdk.Find(e.Settings.RuntimeDir(), n, arch); m != nil {
			e.Rep.Info("部署时会把 JDK %d 上传到 %s（服务器上还没有；本机已有 %s，%s）", n, p.s.ferryDir+"/runtimes", m.Version, humanBytes(m.Size))
		} else {
			e.Rep.Info("部署时会下载 JDK %d（linux/%s）并上传到 %s（服务器上还没有，本机也没有缓存）", n, arch, p.s.ferryDir+"/runtimes")
		}
	}
}

// planPin 锁定版本的 JDK：服务器上已有它的链接就直接用；装过这个版本（比如别的项目用 java-N 装的）只建链接；
// 都没有时部署时上传（本机没有就按版本下载）。
func (e *Engine) planPin(p *targetPlan, app string, n int, version string) {
	link, arch := proto.JavaPinLink(version), jdk.ArchOf(p.s.arch)
	if id, ok := p.pf.JavaPins[link]; ok {
		e.Rep.Info("%s 使用锁定的 JDK %s（%s）", app, version, id)
		return
	}
	for _, r := range p.pf.JDKs {
		if jdk.MatchID(r.ID, version, arch) {
			e.Rep.Info("%s 锁定 JDK %s：服务器上已经装过（%s），部署时只建链接 %s", app, version, r.ID, link)
			p.needPins = append(p.needPins, pinNeed{version: version, java: n, have: r.ID})
			return
		}
	}
	p.needPins = append(p.needPins, pinNeed{version: version, java: n})
	if m := jdk.FindVersion(e.Settings.RuntimeDir(), version, arch); m != nil {
		e.Rep.Info("部署时会把 JDK %s 上传到 %s（服务器上还没有；本机已有，%s）", version, p.s.ferryDir+"/runtimes", humanBytes(m.Size))
	} else {
		e.Rep.Info("部署时会下载 JDK %s（linux/%s）并上传到 %s（服务器上还没有，本机也没有这个版本）", version, arch, p.s.ferryDir+"/runtimes")
	}
}

// planNginx 预检之后：部署根目录下还没有的 nginx（部署时安装）。
func (e *Engine) planNginx(p *targetPlan) {
	seen := map[string]bool{}
	for _, it := range p.items {
		l := it.spec.RuntimeNginx
		if l == "" || seen[l] {
			continue
		}
		seen[l] = true
		if r, ok := p.pf.Nginx[l]; ok {
			e.Rep.Info("%s 使用部署目录里 Ferry 提供的 nginx %s", it.app.Name, r.Version)
			continue
		}
		p.needNginx = append(p.needNginx, l)
		series := strings.TrimPrefix(strings.TrimPrefix(l, "nginx"), "-")
		arch := nginxrt.ArchOf(p.s.arch)
		where := p.t.Root + "/runtimes"
		if m := nginxrt.Find(e.Settings.NginxDir(), series, arch); m != nil {
			e.Rep.Info("部署时会把 nginx %s 上传到 %s（服务器上还没有；本机已有，%s）", m.Version, where, humanBytes(m.Size))
		} else {
			e.Rep.Info("部署时会下载 nginx %s（linux/%s）并上传到 %s（服务器上还没有，本机也没有）", orStable(series), arch, where)
		}
	}
}

func orStable(series string) string {
	if series == "" {
		return "最新稳定版"
	}
	return series
}

var (
	nginxDownloadFunc = nginxrt.Download
	nginxCacheLocksMu sync.Mutex
	nginxCacheLocks   = map[string]chan struct{}{}
)

func lockNginxCache(ctx context.Context, dir string) (func(), error) {
	key := filepath.Clean(dir)
	if abs, err := filepath.Abs(key); err == nil {
		key = filepath.Clean(abs)
	}
	if real, err := filepath.EvalSymlinks(key); err == nil {
		key = filepath.Clean(real)
	}
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	nginxCacheLocksMu.Lock()
	ch := nginxCacheLocks[key]
	if ch == nil {
		ch = make(chan struct{}, 1)
		nginxCacheLocks[key] = ch
	}
	nginxCacheLocksMu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, remote.ErrCanceled
	}
}

func writeNginxMetaAtomic(dir string, m *nginxrt.Meta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".nginx-meta-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o644); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, m.ID+".json")); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func nginxLinkRequired(p *targetPlan, link string) bool {
	for _, it := range p.items {
		if it.spec.RuntimeNginx == link && (it.spec.HTTPS == nil ||
			it.app.Service.ZeroDowntime != nil && it.app.Service.ZeroDowntime.Listen != "") {
			return true
		}
	}
	return false
}

// installNginx 安装部署根目录下还没有的 nginx：本机库里没有就下载，上传后由 agent 校验、放好、更新链接。
func (e *Engine) installNginx(p *targetPlan) error {
	return e.installNginxWithPrefetch(p, nil)
}

func (e *Engine) installNginxWithPrefetch(p *targetPlan, prefetchedErr map[string]error) error {
	arch := nginxrt.ArchOf(p.s.arch)
	for _, l := range p.needNginx {
		series := strings.TrimPrefix(strings.TrimPrefix(l, "nginx"), "-")
		var err error
		if ferr := prefetchedErr[series+"|"+arch]; ferr != nil {
			err = ferr
		} else {
			err = e.installNginxLink(p, l)
		}
		if err != nil {
			if nginxLinkRequired(p, l) {
				return err
			}
			e.Rep.Warn("%s 的 HTTPS nginx 安装失败，继续部署应用：%v", p.t.Name, err)
		}
	}
	return nil
}

func (e *Engine) nginxPackage(series, arch string) (*nginxrt.Meta, error) {
	dir := e.Settings.NginxDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 nginx 缓存目录失败：%w", err)
	}
	unlock, err := lockNginxCache(e.ctx(), dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if m := nginxrt.Find(dir, series, arch); m != nil {
		return m, nil
	}
	src := e.Settings.Runtime.NginxSource
	if src == "" {
		src = nginxrt.DefaultSource
	}
	e.Rep.Step("下载 nginx %s（linux/%s，%s）", orStable(series), arch, src)
	// 直接传入最终缓存目录 dir，复用 nginxrt.Download 内置的跨进程 flock + 原子二进制落盘 + 原子元数据写入，
	// 避免绕过 .nginxrt.lock 做无锁改名和重复写元数据（锁序恒为 nginxCacheLocks -> nginxrt.lockDir，无死锁）。
	m, err := nginxDownloadFunc(e.ctx(), src, series, arch, dir, func(done, total int64) { e.Rep.Progress("nginx", done, total) })
	if err != nil {
		return nil, fmt.Errorf("下载 nginx 失败：%w（可以在设置 → 运行环境里换下载源，或手动导入下载好的 nginx）", err)
	}
	if _, err := os.Stat(filepath.Join(dir, m.ID+".json")); os.IsNotExist(err) {
		if err := writeNginxMetaAtomic(dir, m); err != nil {
			return nil, fmt.Errorf("写入 nginx 缓存元数据失败：%w", err)
		}
	}
	e.Rep.Info("已下载 nginx %s（%s），存放在 %s", m.Version, humanBytes(m.Size), dir)
	return m, nil
}

func (e *Engine) installNginxLink(p *targetPlan, l string) error {
	s := p.s
	series := strings.TrimPrefix(strings.TrimPrefix(l, "nginx"), "-")
	arch := nginxrt.ArchOf(s.arch)
	dir := e.Settings.NginxDir()
	m, err := e.nginxPackage(series, arch)
	if err != nil {
		return err
	}
	e.Rep.Step("上传 nginx %s 到 %s 的 %s/runtimes", m.Version, p.t.Name, p.t.Root)
	var prep proto.Prepared
	if err := s.callData("prepare", &proto.Request{}, &prep); err != nil {
		return err
	}
	item := remote.UploadItem{Local: filepath.Join(dir, m.File), Remote: remote.Join(prep.Stage, m.File), Mode: 0o640, Size: m.Size}
	if err := e.uploadItems(s, []remote.UploadItem{item}, m.Size, m.Size); err != nil {
		s.discardStage(prep.Stage)
		return fmt.Errorf("上传 nginx 失败：%w", err)
	}
	var r proto.Runtime
	spec := &proto.RuntimeSpec{Kind: "nginx", ID: m.ID, Link: l, Version: m.Version, File: m.File, SHA256: m.SHA256, Size: m.Size}
	if err := s.callData("runtime", &proto.Request{Root: p.t.Root, Stage: prep.Stage, Runtime: spec}, &r); err != nil {
		return fmt.Errorf("安装 nginx 失败：%w", err)
	}
	if p.pf.Nginx == nil {
		p.pf.Nginx = map[string]proto.Runtime{}
	}
	p.pf.Nginx[l] = r
	return nil
}

// installRuntimes 安装服务器上还没有的 JDK：本机缓存没有就下载，上传后由 agent 校验、解开、更新 java-N 链接；
// 锁定版本的建它自己的链接。
func (e *Engine) installRuntimes(p *targetPlan) error {
	for _, pn := range p.needPins {
		if err := e.installPin(p.s, pn); err != nil {
			return err
		}
	}
	for _, n := range p.needRuntimes {
		r, err := e.installJDK(p.s, n, "")
		if err != nil {
			return err
		}
		if p.pf.Runtimes == nil {
			p.pf.Runtimes = map[int]proto.Runtime{}
		}
		p.pf.Runtimes[n] = r
	}
	return nil
}

// installJDK 把 JDK n 装到服务器上（部署、安装软件都用）。
// dir 不为空时装到这个目录（装软件时用户指定的），否则装到 Ferry 的公共目录。
func (e *Engine) installJDK(s *session, n int, dir string) (proto.Runtime, error) {
	m, err := e.jdkPackage(s, n, "")
	if err != nil {
		return proto.Runtime{}, err
	}
	return e.uploadJDK(s, m, proto.RuntimeSpec{Dir: dir})
}

// installPin 锁定版本的 JDK：服务器上装过就只建链接，否则上传这个版本（本机没有就按版本下载）。
func (e *Engine) installPin(s *session, pn pinNeed) error {
	link := proto.JavaPinLink(pn.version)
	if pn.have != "" {
		spec := &proto.RuntimeSpec{ID: pn.have, Java: pn.java, Version: pn.version, Pin: link}
		if err := s.callData("runtime", &proto.Request{Runtime: spec}, nil); err != nil {
			return fmt.Errorf("锁定 JDK %s 失败：%w", pn.version, err)
		}
		return nil
	}
	m, err := e.jdkPackage(s, pn.java, pn.version)
	if err != nil {
		return err
	}
	_, err = e.uploadJDK(s, m, proto.RuntimeSpec{Pin: link})
	return err
}

func (e *Engine) buildEnv() []string {
	build.WaitHydrateEnv()
	return e.Settings.BuildEnv()
}

func (e *Engine) dockerCtx() context.Context {
	return artifact.WithDockerEnv(e.ctx(), e.buildEnv())
}

// runBuilds 执行构建。built 记录本次已执行过的构建（命令、目录、环境完全相同的不再执行），值为开始时间与工作目录。
func (e *Engine) runBuilds(t *config.Target, apps []*config.App, items []*item, built map[string]builtStep) error {
	steps, err := build.Plan(e.File, t, apps)
	if err != nil {
		return err
	}
	runner := &build.Runner{
		LogDir:  filepath.Join(e.ProjectDir(), "logs"),
		LockDir: appdir.LocksDir(),
		Env:     e.buildEnv(),
		Out:     e.Rep.BuildOutput(),
		OnWait:  func(lock string) { e.Rep.Warn("另一个构建正在使用构建锁 %s，排队等待……", lock) },
		Ctx:     e.Ctx,
	}
	runner.OmitEnv, runner.OmitEnvPrefixes = e.buildOmitEnv()
	targetSig := buildStepsSignature(steps)
	var latestStart time.Time
	for _, st := range steps {
		key := st.Key()
		prev, done := built[key]
		start := prev.start
		if done {
			e.Rep.Info("构建 %s 本次已执行过，复用产物", st.Name)
		} else {
			e.Rep.Step("构建 %s", st.Name)
			if err := e.checkBusyArtifacts(t, st); err != nil {
				return err
			}
			start, err = runner.Run(st)
			if err != nil {
				var be *build.Error
				if errors.As(err, &be) {
					for _, l := range be.Tail {
						e.Rep.Error("%s", l)
					}
				}
				return err
			}
			// 新的构建可能覆盖工作目录内先前构建写入的产物：失效所有同目录或嵌套目录的旧 built 缓存，杜绝跨环境复用到被覆盖的旧产物
			curDir := normLocalPath(st.Workdir)
			for bk, bs := range built {
				if bk != key && (curDir == "" || bs.workdir == "" || pathsOverlap(curDir, bs.workdir)) {
					delete(built, bk)
				}
			}
			built[key] = builtStep{start: start, workdir: curDir}
			e.Settings.CleanBuildLogs(runner.LogDir)
			e.Rep.Info("构建完成（%s）", time.Since(start).Round(time.Second))
		}
		if start.After(latestStart) {
			latestStart = start
		}
		for _, a := range st.Apps {
			for _, it := range items {
				if it.app == a {
					it.notBefore = start
					it.buildKey = key
				}
			}
		}
	}
	if targetSig != "" {
		for _, it := range items {
			if it.buildKey == "" {
				it.buildKey = targetSig
				it.notBefore = latestStart
			}
		}
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
}

// upload 准备上传目录并上传；delta 时 Java 应用只传服务器没有的依赖和其余字节。
func (e *Engine) upload(s *session, items []*item, id string, gits DeployGit, tmp string, delta bool) (*proto.Request, int64, int64, error) {
	specs := make([]proto.AppSpec, len(items))
	hasJava, hasStatic, hasDockerSave := false, false, false
	var dockerImages []string
	for i, it := range items {
		specs[i] = it.spec
		hasJava = hasJava || it.app.Type == proto.TypeJava
		hasStatic = hasStatic || it.app.Type == proto.TypeStatic
		if it.app.Type == proto.TypeDocker && it.spec.Docker != nil && it.spec.Docker.Transfer == proto.DockerTransferSave {
			hasDockerSave = true
			if it.dockerImage != nil && it.dockerImage.ID != "" {
				dockerImages = append(dockerImages, it.dockerImage.ID)
			}
		}
		if it.app.Type == proto.TypeCompose && it.spec.Compose != nil && it.spec.Compose.Transfer == proto.DockerTransferSave && len(it.composeImages) > 0 {
			hasDockerSave = true
			for _, svc := range sortedComposeServiceNames(it.composeImages) {
				if img := it.composeImages[svc]; img != nil && img.ID != "" {
					dockerImages = append(dockerImages, img.ID)
				}
			}
		}
	}
	var prep proto.Prepared
	if err := s.callData("prepare", &proto.Request{
		Apps:         specs,
		Seed:         delta && hasJava,
		Sites:        delta && hasStatic,
		DockerImages: dockerImages,
		DockerLayers: delta && hasDockerSave,
	}, &prep); err != nil {
		return nil, 0, 0, err
	}
	uploaded := false
	defer func() {
		if !uploaded {
			s.discardStage(prep.Stage)
		}
	}()
	have := map[string]bool{}
	for _, l := range prep.Libs {
		have[l] = true
	}
	haveDockerImages := map[string]bool{}
	for _, img := range prep.DockerHaveImages {
		haveDockerImages[img] = true
	}
	haveDockerLayers := map[string]bool{}
	for _, l := range prep.DockerLayers {
		haveDockerLayers[l] = true
	}
	dtmp := filepath.Join(tmp, fmt.Sprintf("delta-%d", time.Now().UnixNano()))
	libDir := filepath.Join(dtmp, "libs")
	dockerLayerDir := filepath.Join(dtmp, "docker-layers")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		return nil, 0, 0, err
	}
	var files []upFile
	var upBytes, total int64
	req := &proto.Request{Apps: specs, Stage: prep.Stage}
	for i, it := range items {
		specs[i].Secrets = it.secrets
		git := gits[it.app.Name] // 这个应用自己的代码的提交；不在 git 仓库里的为空
		if it.app.Type == proto.TypeDocker {
			var dr *proto.DockerRelease
			source := it.spec.Docker.Image
			if it.spec.Docker.Transfer == proto.DockerTransferSave {
				img := it.dockerImage
				source = img.Ref
				if delta && haveDockerImages[img.ID] {
					dr = &proto.DockerRelease{
						ImageID:      img.ID,
						LocalImageID: img.ID,
						SourceImage:  img.Ref,
						Transfer:     proto.DockerTransferSave,
						Arch:         img.Arch,
						ImageSize:    img.Size,
						FastPath:     true,
					}
					total += img.Size
					e.Rep.Info("%-12s 镜像 %s 服务器已存在，0 字节跳过上传", it.app.Name, shortDockerDigest(img.ID))
				} else {
					splitRes, err := e.exportAndSplitDocker(img, haveDockerLayers, dtmp, dockerLayerDir, it.app.Name, !delta)
					if err != nil {
						return nil, 0, 0, err
					}
					for _, diffID := range splitRes.NewLayerDiffIDs {
						haveDockerLayers[diffID] = true
					}
					dr = &proto.DockerRelease{
						ImageID:      splitRes.Plan.ImageID,
						LocalImageID: img.ID,
						SourceImage:  img.Ref,
						Transfer:     proto.DockerTransferSave,
						Arch:         splitRes.Plan.Arch,
						Plan:         splitRes.PlanFile,
						PlanSHA256:   splitRes.PlanSHA256,
						Layers:       len(splitRes.Plan.Layers),
						ReusedLayers: splitRes.ReusedLayers,
						ReusedBytes:  splitRes.ReusedBytes,
						UploadBytes:  splitRes.UploadBytes,
						ImageSize:    img.Size,
					}
					files = append(files,
						upFile{splitRes.PlanPath, splitRes.PlanFile},
						upFile{splitRes.ConfigPath, splitRes.ConfigFile},
					)
					upBytes += splitRes.PlanSize + splitRes.Plan.ConfigSize
					if img.Size > 0 {
						total += img.Size
					} else {
						total += splitRes.UploadBytes + splitRes.ReusedBytes
					}
					if splitRes.ReusedLayers > 0 {
						e.Rep.Info("%-12s 镜像增量：%d 层（复用 %d 层，省去 %s），本次上传 %s",
							it.app.Name, len(splitRes.Plan.Layers), splitRes.ReusedLayers, humanBytes(splitRes.ReusedBytes), humanBytes(splitRes.UploadBytes))
					} else {
						e.Rep.Info("%-12s 镜像分层：%d 层，本次上传 %s",
							it.app.Name, len(splitRes.Plan.Layers), humanBytes(splitRes.UploadBytes))
					}
				}
			} else {
				dr = &proto.DockerRelease{
					SourceImage: it.spec.Docker.Image,
					Transfer:    it.spec.Docker.Transfer,
					Pull:        it.spec.Docker.Pull,
					Arch:        s.arch,
				}
			}
			rel := proto.ReleaseSpec{
				App:    it.app.Name,
				ID:     id,
				Docker: dr,
				Meta:   proto.ReleaseMeta{Commit: git.Commit, Branch: git.Branch, Dirty: git.Dirty, DeployedBy: e.actor(), Source: source},
			}
			if it.filesTar != "" {
				rel.Files, rel.FilesSHA256, rel.FilesSize = it.app.Name+".files.tar.gz", it.filesSHA, it.filesSize
				rel.Meta.Files = extraNames(it.files)
				files = append(files, upFile{it.filesTar, rel.Files})
				upBytes += it.filesSize
				total += it.filesSize
			}
			req.Releases = append(req.Releases, rel)
			continue
		}
		if it.app.Type == proto.TypeCompose {
			cr := &proto.ComposeRelease{
				Bundle:       it.app.Name + ".compose.tar.gz",
				BundleSHA256: it.composeBundleSHA,
				BundleSize:   it.composeBundleSize,
			}
			files = append(files, upFile{it.composeBundle, cr.Bundle})
			upBytes += it.composeBundleSize
			total += it.composeBundleSize
			if len(it.composeImages) > 0 {
				cr.Services = map[string]proto.DockerRelease{}
				transfer := it.spec.Compose.Transfer
				for _, svc := range sortedComposeServiceNames(it.composeImages) {
					img := it.composeImages[svc]
					if transfer == proto.DockerTransferSave {
						if delta && haveDockerImages[img.ID] {
							cr.Services[svc] = proto.DockerRelease{
								ImageID:      img.ID,
								LocalImageID: img.ID,
								SourceImage:  img.Ref,
								Transfer:     proto.DockerTransferSave,
								Arch:         img.Arch,
								ImageSize:    img.Size,
								FastPath:     true,
							}
							total += img.Size
							e.Rep.Info("%-12s 镜像 %s 服务器已存在，0 字节跳过上传", it.app.Name+"/"+svc, shortDockerDigest(img.ID))
						} else {
							splitRes, err := e.exportAndSplitDocker(img, haveDockerLayers, dtmp, dockerLayerDir, it.app.Name+"-"+svc, !delta)
							if err != nil {
								return nil, 0, 0, err
							}
							for _, diffID := range splitRes.NewLayerDiffIDs {
								haveDockerLayers[diffID] = true
							}
							cr.Services[svc] = proto.DockerRelease{
								ImageID:      splitRes.Plan.ImageID,
								LocalImageID: img.ID,
								SourceImage:  img.Ref,
								Transfer:     proto.DockerTransferSave,
								Arch:         splitRes.Plan.Arch,
								Plan:         splitRes.PlanFile,
								PlanSHA256:   splitRes.PlanSHA256,
								Layers:       len(splitRes.Plan.Layers),
								ReusedLayers: splitRes.ReusedLayers,
								ReusedBytes:  splitRes.ReusedBytes,
								UploadBytes:  splitRes.UploadBytes,
								ImageSize:    img.Size,
							}
							files = append(files,
								upFile{splitRes.PlanPath, splitRes.PlanFile},
								upFile{splitRes.ConfigPath, splitRes.ConfigFile},
							)
							upBytes += splitRes.PlanSize + splitRes.Plan.ConfigSize
							if img.Size > 0 {
								total += img.Size
							} else {
								total += splitRes.UploadBytes + splitRes.ReusedBytes
							}
							if splitRes.ReusedLayers > 0 {
								e.Rep.Info("%-12s 镜像增量：%d 层（复用 %d 层，省去 %s），本次上传 %s",
									it.app.Name+"/"+svc, len(splitRes.Plan.Layers), splitRes.ReusedLayers, humanBytes(splitRes.ReusedBytes), humanBytes(splitRes.UploadBytes))
							} else {
								e.Rep.Info("%-12s 镜像分层：%d 层，本次上传 %s",
									it.app.Name+"/"+svc, len(splitRes.Plan.Layers), humanBytes(splitRes.UploadBytes))
							}
						}
					} else {
						cr.Services[svc] = proto.DockerRelease{
							SourceImage: img.Ref,
							Transfer:    proto.DockerTransferRegistry,
							Pull:        proto.DockerPullAlways,
							Arch:        img.Arch,
							ImageSize:   img.Size,
						}
					}
				}
			}
			rel := proto.ReleaseSpec{
				App:     it.app.Name,
				ID:      id,
				Compose: cr,
				Meta:    proto.ReleaseMeta{Commit: git.Commit, Branch: git.Branch, Dirty: git.Dirty, DeployedBy: e.actor(), Source: strings.Join(it.spec.Compose.Files, ", ")},
			}
			if it.filesTar != "" {
				rel.Files, rel.FilesSHA256, rel.FilesSize = it.app.Name+".files.tar.gz", it.filesSHA, it.filesSize
				rel.Meta.Files = extraNames(it.files)
				files = append(files, upFile{it.filesTar, rel.Files})
				upBytes += it.filesSize
				total += it.filesSize
			}
			req.Releases = append(req.Releases, rel)
			continue
		}
		rel := proto.ReleaseSpec{App: it.app.Name, ID: id, SHA256: it.sha, Size: it.size, Archive: it.app.Type == proto.TypeStatic || proto.DirService(it.app.Type),
			Meta: proto.ReleaseMeta{Commit: git.Commit, Branch: git.Branch, Dirty: git.Dirty, DeployedBy: e.actor(), Source: it.local}}
		if it.notBefore.IsZero() {
			if st, err := os.Stat(it.file); err == nil {
				rel.Meta.BuiltAt = st.ModTime()
			}
		} else {
			rel.Meta.BuiltAt = it.notBefore
		}
		rel.File = it.spec.FileName
		if it.app.Type == proto.TypeStatic || proto.DirService(it.app.Type) {
			rel.File = it.app.Name + ".tar.gz"
		}
		total += it.size
		usedDelta := false
		if delta && it.app.Type == proto.TypeJava {
			plan := filepath.Join(dtmp, rel.File+".plan")
			pack := filepath.Join(dtmp, rel.File+".pack")
			before := len(have)
			snapshot := make(map[string]bool, len(have))
			for k := range have {
				snapshot[k] = true
			}
			st, err := zipx.Split(it.file, plan, pack, libDir, have)
			switch {
			case err != nil:
				e.Rep.Warn("%s 无法增量拆分（%v），全量上传", it.app.Name, err)
				have = snapshot
			case st.UploadBytes() > it.size*8/10:
				// 几乎没有可复用的依赖：直接全量，省得服务器拼装
				have = snapshot
				removeNewLibs(libDir, snapshot)
			default:
				usedDelta = true
				rel.Plan, rel.Pack = rel.File+".plan", rel.File+".pack"
				files = append(files, upFile{plan, rel.Plan}, upFile{pack, rel.Pack})
				upBytes += st.RawBytes
				e.Rep.Info("%-12s 增量：上传 %s（新依赖 %d 个），复用缓存 %s，全量 %s", it.app.Name,
					humanBytes(st.UploadBytes()), len(have)-before, humanBytes(st.ReusedBytes), humanBytes(it.size))
			}
		}
		if it.app.Type == proto.TypeStatic {
			manifest, pack, err := e.siteDelta(it, &rel, prep.Sites[it.app.Name], delta, dtmp)
			if err != nil {
				return nil, 0, 0, err
			}
			files = append(files, manifest)
			if fi, err := os.Stat(manifest.local); err == nil {
				upBytes += fi.Size()
			}
			if pack != nil {
				files = append(files, *pack)
				upBytes += rel.Size
				usedDelta = true
			}
		}
		if !usedDelta {
			files = append(files, upFile{it.file, rel.File})
			upBytes += it.size
		}
		if it.filesTar != "" {
			rel.Files, rel.FilesSHA256, rel.FilesSize = it.app.Name+".files.tar.gz", it.filesSHA, it.filesSize
			rel.Meta.Files = extraNames(it.files)
			files = append(files, upFile{it.filesTar, rel.Files})
			upBytes += it.filesSize
			total += it.filesSize
		}
		req.Releases = append(req.Releases, rel)
	}
	libs, _ := os.ReadDir(libDir)
	if len(libs) > 0 {
		if err := s.c.MkdirAll(remote.Join(prep.Stage, "libs")); err != nil {
			return nil, 0, 0, err
		}
		for _, l := range libs {
			files = append(files, upFile{filepath.Join(libDir, l.Name()), "libs/" + l.Name()})
			if fi, err := l.Info(); err == nil {
				upBytes += fi.Size()
			}
		}
	}
	dockerLayers, _ := os.ReadDir(dockerLayerDir)
	if len(dockerLayers) > 0 {
		if err := s.c.MkdirAll(remote.Join(prep.Stage, "docker-layers")); err != nil {
			return nil, 0, 0, err
		}
		for _, l := range dockerLayers {
			files = append(files, upFile{filepath.Join(dockerLayerDir, l.Name()), "docker-layers/" + l.Name()})
			if fi, err := l.Info(); err == nil {
				upBytes += fi.Size()
			}
		}
	}
	uploads := make([]remote.UploadItem, 0, len(files))
	for _, uf := range files {
		var size int64
		if fi, err := os.Stat(uf.local); err == nil {
			size = fi.Size()
		}
		uploads = append(uploads, remote.UploadItem{Local: uf.local, Remote: remote.Join(prep.Stage, uf.remote), Mode: 0o640, Size: size})
	}
	if len(uploads) > 0 {
		if err := e.uploadItems(s, uploads, upBytes, total); err != nil {
			if !errors.Is(err, remote.ErrCanceled) {
				s.broken.Store(true)
			}
			return nil, 0, 0, err
		}
	}
	uploaded = true
	return req, upBytes, total, nil
}

// upFile 要上传的一个文件：本机路径、上传目录里的名字。
type upFile struct{ local, remote string }

// siteDelta 静态站点：写好文件清单 manifest（总要上传，服务器存进版本记录，下次据此比较）；
// 服务器上有当前版本、变化的不多时，只把变化的文件打成增量包 pack（rel 改成增量），否则 pack 为空，照常全量上传。
func (e *Engine) siteDelta(it *item, rel *proto.ReleaseSpec, remote []proto.SiteFile, delta bool, dir string) (manifest upFile, pack *upFile, err error) {
	b, err := json.Marshal(it.site)
	if err != nil {
		return manifest, nil, err
	}
	manifest = upFile{filepath.Join(dir, it.app.Name+".site.json"), it.app.Name + ".site.json"}
	if err := os.WriteFile(manifest.local, b, 0o644); err != nil {
		return manifest, nil, err
	}
	if rel.SiteSHA256, _, err = zipx.FileSHA256(manifest.local); err != nil {
		return manifest, nil, err
	}
	rel.Site = manifest.remote
	if !delta || remote == nil || it.localMutable {
		return manifest, nil, nil
	}
	var total int64
	for _, f := range it.site {
		total += f.Size
	}
	changed, bytes := artifact.SiteChanges(it.site, remote)
	// 保留的总是带上包里的（服务器上没有时用它）：服务器上的可能被改过，不能当作「没变」从当前版本复制
	for _, f := range it.site {
		if proto.KeepMatch(it.spec.Keep, f.Path) && !changed[f.Path] {
			changed[f.Path] = true
			bytes += f.Size
		}
	}
	if bytes > total*8/10 { // 几乎都变了：直接全量，省得服务器拼装
		return manifest, nil, nil
	}
	p := upFile{filepath.Join(dir, it.app.Name+".delta.tar.gz"), it.app.Name + ".delta.tar.gz"}
	if err := artifact.PackDirOnlyExclude(it.local, p.local, changed, artifact.Excludes(it.app)); err != nil {
		e.Rep.Warn("%s 无法增量打包（%v），全量上传", it.app.Name, err)
		return manifest, nil, nil
	}
	sha, size, err := zipx.FileSHA256(p.local)
	if err != nil {
		return manifest, nil, err
	}
	rel.File, rel.SHA256, rel.Size, rel.SiteDelta = p.remote, sha, size, true
	e.Rep.Info("%-12s 增量：上传 %d 个变化的文件（%s），%d 个沿用服务器上的，全部 %s", it.app.Name,
		len(changed), humanBytes(size), len(it.site)-len(changed), humanBytes(it.size))
	return manifest, &p, nil
}

// exportAndSplitDocker 导出并增量拆分 Docker 镜像：优先按不可变顶层 SaveID 导出（保留 img.Ref 作为展示元数据），多目标并行上传时共享同一次 docker save 归档。
func (e *Engine) exportAndSplitDocker(img *dockerImageArtifact, haveDiffIDs map[string]bool, outDir, layerDir, prefix string, full bool) (*artifact.DockerSplitResult, error) {
	dctx := e.dockerCtx()
	saveRef := strings.TrimSpace(img.SaveID)
	if saveRef == "" {
		saveRef = strings.TrimSpace(img.ID)
	}
	if saveRef == "" {
		saveRef = img.Ref
	}
	if e.dockerSave != nil {
		tarPath, err := e.dockerSave.get(dctx, saveRef, img.Arch)
		if err != nil {
			return nil, err
		}
		return artifact.SplitDockerImageTar(tarPath, img.Ref, img.Arch, haveDiffIDs, outDir, layerDir, prefix, full)
	}
	return artifact.ExportAndSplitDockerImageAs(dctx, saveRef, img.Ref, img.Arch, haveDiffIDs, outDir, layerDir, prefix, full)
}

// parallelMin 小于这个大小时不开额外连接（建连接的开销比省下的时间多）。
const parallelMin = 8 << 20

// uploadStreams 目标的上传并行连接数：目标配置优先，其次设置；多台并行上传时受 uploadStreamLimit 约束。
func (e *Engine) uploadStreams(t *config.Target) int {
	n := 1
	if t.UploadStreams > 0 {
		n = t.UploadStreams
	} else if e.Settings.Connect.UploadStreams > 0 {
		n = e.Settings.Connect.UploadStreams
	}
	if e.uploadStreamLimit > 0 && e.uploadStreamLimit < n {
		return e.uploadStreamLimit
	}
	return n
}

// uploadRetries 上传时连接断了、卡住了，最多重新连接几次（每次接着传剩下的）。
const uploadRetries = 5

type uploadHint struct {
	Streams int       `json:"streams"`
	Until   time.Time `json:"until"`
}

func uploadHintPath(t *config.Target) string {
	address := fmt.Sprintf("%s:%d/%s", strings.ToLower(t.Host), t.Port, t.User)
	key := sha256.Sum256([]byte(address))
	return filepath.Join(appdir.Dir(), "upload-hints", fmt.Sprintf("%x.json", key))
}

func limitUploadStreams(data []byte, maxStreams int, now time.Time) int {
	var hint uploadHint
	if json.Unmarshal(data, &hint) == nil && hint.Streams > 0 && hint.Until.After(now) {
		return min(hint.Streams, maxStreams)
	}
	return maxStreams
}

// uploadItems 上传：总量大时切片多连接并行（应对 VPN 等对单条连接的限速），否则用一条连接逐个上传。
// 连接断了、卡住了时重新连接，只传还没传完的片（大文件）或重传（小文件）；断过一次就少用几路，网络撑不住那么多连接。
func (e *Engine) uploadItems(s *session, items []remote.UploadItem, upBytes, total int64) error {
	// 实际传输的是各文件的大小（增量时含拼装计划等），进度按它算，不会超过 100%
	var sent int64
	for _, it := range items {
		sent += it.Size
	}
	if sent > 0 {
		upBytes = sent
	}
	streams := e.uploadStreams(s.t)
	hint := ""
	if upBytes >= parallelMin {
		hint = uploadHintPath(s.t)
		data, _ := os.ReadFile(hint)
		if learned := limitUploadStreams(data, streams, time.Now()); learned < streams {
			e.Rep.Info("沿用这条连接最近成功的上传并行度：%d 路", learned)
			streams = learned
		}
	}
	state := &remote.UploadState{}
	for attempt := 1; ; attempt++ {
		send := func() error { return e.uploadOnce(s, items, upBytes, total, streams, state, attempt == 1) }
		var err error
		if e.uploadStreamLimit > 0 {
			err = sharedUploads.run(e.ctx(), streams, upBytes < parallelMin, send)
		} else {
			err = send()
		}
		if err == nil {
			if hint != "" && attempt > 1 {
				data, _ := json.Marshal(uploadHint{Streams: streams, Until: time.Now().Add(30 * time.Minute)})
				_ = appdir.WriteFileAtomic(hint, data, 0o600)
			}
			e.Rep.Progress("", upBytes, upBytes)
			return nil
		}
		if e.ctx().Err() != nil || errors.Is(err, remote.ErrCanceled) || !remote.ConnLost(err) || attempt > uploadRetries {
			return err
		}
		if streams > 2 {
			streams = (streams + 1) / 2
		}
		wait := time.Duration(attempt*attempt) * 3 * time.Second // 3、12、27…… 秒：给隧道、VPN 恢复的时间
		left := upBytes - state.Done()
		e.Rep.Warn("上传时连接断了（%v）：%d 秒后重新连接，接着传剩下的 %s（已传完 %s），改用 %d 路（第 %d / %d 次重试）",
			err, int(wait.Seconds()), humanBytes(left), humanBytes(state.Done()), streams, attempt, uploadRetries)
		select {
		case <-time.After(wait):
		case <-e.ctx().Done():
			return ErrCanceled
		}
		// 断的、卡住的可能只是额外的几路：主连接还好就接着用（连接池里别的操作也在用它）
		if !s.c.Alive() {
			if err := s.reconnect(); err != nil {
				e.Rep.Warn("重新连接失败：%v", err)
			}
		} else if perr := s.c.PingContext(e.ctx(), 10*time.Second); perr != nil {
			if errors.Is(perr, remote.ErrCanceled) {
				return ErrCanceled
			}
			if errors.Is(perr, remote.ErrSlow) {
				s.c.ResetSFTP()
			} else if err := s.reconnect(); err != nil {
				e.Rep.Warn("重新连接失败：%v", err)
			}
		} else {
			s.c.ResetSFTP() // SSH 连接还在，SFTP 可能断了
		}
	}
}

// smallUploadParallel 小文件同时传几个。
const smallUploadParallel = 8

// eachUntilErr 对 0..n-1 调用 fn，最多 limit 个同时；有一个出错后不再开始新的，等手上的做完，返回第一个错误。
func eachUntilErr(n, limit int, fn func(i int) error) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	sem := make(chan struct{}, limit)
	for i := range n {
		mu.Lock()
		stop := first != nil
		mu.Unlock()
		if stop {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		safe.Go("同时上传", func() {
			defer wg.Done()
			defer func() { <-sem }()
			var err error
			func() {
				defer safe.Recover("同时上传", &err)
				err = fn(i)
			}()
			if err != nil {
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return first
}

// uploadOnce 上传一次：大文件用 UploadParallelWithOptions（主连接 0 等待开传 + 后台异步分波加路 + 短时复用），小文件同连接并行传。
func (e *Engine) uploadOnce(s *session, items []remote.UploadItem, upBytes, total int64, streams int, state *remote.UploadState, first bool) error {
	if upBytes < parallelMin {
		if first {
			e.Rep.Step("上传 %d 个文件，共 %s（全量 %s）", len(items), humanBytes(upBytes), humanBytes(total))
		}
		// 小文件同时传几个：每个文件要建、写、关、改权限、改名，一来一回好几次，一个个传时文件多就慢在往返上
		var mu sync.Mutex
		per := make([]int64, len(items))
		var sum int64
		parallel := smallUploadParallel
		if e.uploadStreamLimit > 0 {
			parallel = 1
		}
		return eachUntilErr(len(items), parallel, func(i int) error {
			it := items[i]
			label := path.Base(it.Remote)
			return s.c.UploadStageContext(e.ctx(), it.Local, it.Remote, it.Mode, func(d, _ int64) {
				if e.ctx().Err() != nil {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if e.ctx().Err() != nil {
					return
				}
				sum += d - per[i]
				per[i] = d
				e.Rep.Progress(label, sum, upBytes)
			})
		})
	}
	if first {
		if streams > 1 {
			e.Rep.Step("上传 %d 个文件，共 %s（全量 %s，%d 路并行）", len(items), humanBytes(upBytes), humanBytes(total), streams)
		} else {
			e.Rep.Step("上传 %d 个文件，共 %s（全量 %s）", len(items), humanBytes(upBytes), humanBytes(total))
		}
	}
	var cached []*remote.Client
	if streams > 1 && s.conn != nil {
		cached = s.conn.takeUploadExtras(streams - 1)
	}
	opts := s.opts
	opts.OnNewHostKey = nil // 主连接已经记录过主机公钥
	uopts := remote.UploadOptions{
		Extra:      cached,
		MaxStreams: streams,
		OnExtraDone: func(c *remote.Client, healthy bool) {
			if s.conn != nil {
				s.conn.releaseUploadExtra(c, healthy && e.Pool != nil && e.uploadStreamLimit == 0)
			} else if c != nil {
				c.Close()
			}
		},
	}
	if streams > 1 && opts.Host != "" {
		uopts.DialExtra = func(dctx context.Context) (*remote.Client, error) {
			c, err := remote.DialContext(dctx, opts)
			if err != nil {
				return nil, err
			}
			if s.conn != nil {
				s.conn.trackUploadExtra(c)
			}
			return c, nil
		}
		uopts.OnDialWarn = func(err error, active int) {
			e.Rep.Warn("额外上传连接建立失败（%v），用 %d 路继续上传", err, active)
		}
	}
	if e.uploadStreamLimit > 0 {
		// 多目标并行上传时进一步收紧单目标在途窗口，避免多目标叠加打爆出口队列
		uopts.TotalInFlight = 2 << 20
	}
	var mu sync.Mutex
	var last time.Time
	return remote.UploadParallelWithOptions(e.ctx(), s.c, uopts, items, state, func(done int64, label string) {
		if e.ctx().Err() != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if e.ctx().Err() != nil {
			return
		}
		if time.Since(last) < 150*time.Millisecond && done < upBytes {
			return
		}
		last = time.Now()
		e.Rep.Progress(path.Base(label), done, upBytes)
	})
}

// removeNewLibs 删掉本次拆分新写出的依赖（不在 keep 里的）。
func removeNewLibs(dir string, keep map[string]bool) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		sha := strings.TrimSuffix(e.Name(), ".jar")
		if !keep[sha] {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

var localHistoryMu sync.Mutex

// localHistory 本机部署历史：<项目目录>/history.jsonl
func (e *Engine) localHistory(r *DeployReport) {
	dir := e.ProjectDir()
	localHistoryMu.Lock()
	defer localHistoryMu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	fh, err := os.OpenFile(filepath.Join(dir, "history.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer fh.Close()
	for _, a := range r.Apps {
		b, _ := json.Marshal(map[string]any{
			"time": time.Now().Format(time.RFC3339), "target": r.Target, "app": a.App, "release": r.Release,
			"result": a.Result, "commit": r.AppGit[a.App].Commit, "dirty": r.AppGit[a.App].Dirty, "actor": e.actor(), "msg": a.Msg,
			"error": r.Error, "beforeOnce": a.BeforeOnce, "traffic": r.Traffic, "recoveryIssues": r.RecoveryIssues,
		})
		fh.Write(append(b, '\n'))
	}
}

// deploymentPreview 只展示预检时读到的状态。前序版本仍由切换时的 agent 确认。
func deploymentPreview(plans []*targetPlan, r rolloutPlan, noRollback bool) string {
	var b strings.Builder
	b.WriteString("确认后、构建前可能修正权限或安装 JDK、Nginx。构建失败不会撤销已完成的服务器变更。")
	for _, p := range plans {
		env := "非生产"
		if p.t.Production {
			env = "生产"
		}
		fmt.Fprintf(&b, "\n%s（%s） %s@%s:%d", p.t.Name, env, p.t.User, p.t.Host, p.t.Port)
		if p.t.Sudo {
			b.WriteString(" · sudo")
		}
		b.WriteString(" · 部署前回滚点 ")
		for i, app := range p.apps {
			if i > 0 {
				b.WriteString("、")
			}
			id, ok := p.before[app.Name]
			switch {
			case !ok:
				id = "未能确认"
			case id == "":
				id = "暂无"
			case id == "legacy":
				id = "接管前"
			}
			fmt.Fprintf(&b, "%s=%s", app.Name, id)
		}
	}
	if len(plans) > 1 {
		fmt.Fprintf(&b, "\n每批最多 %d 台", min(len(plans), r.effectiveBatch(len(plans))))
		if r.canary > 0 && r.canary < len(plans) {
			fmt.Fprintf(&b, "，首批灰度 %d 台，观察 %s", r.canary, r.observe)
		}
		fmt.Fprintf(&b, "，跨机失败策略 %s", r.onFailure)
	}
	if noRollback {
		b.WriteString("\n单机失败保留失败版本")
	} else {
		b.WriteString("\n单机失败时尝试回到切换前的版本，共享数据需单独恢复")
	}
	return b.String()
}
