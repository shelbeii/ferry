package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/artifact"
	"github.com/captain/ferry/internal/jdk"
	"github.com/captain/ferry/internal/nginxrt"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
	"golang.org/x/sync/semaphore"
)

// maxDeployPrepParallel 连接、预检、拉取版本、修正权限、安装运行环境等前置准备阶段的并发上限，
// 避免同时向大量服务器发起 SSH 握手触发网关/sshd MaxStartups 限流。
const maxDeployPrepParallel = 8

// 上传排队独立于 rollout 的切换批次。只约束正在传输的主连接，预检保留的
// 空闲 SSH 控制连接不占用传输窗口。多个部署共享同一组配额。
const (
	multiUploadHosts     = 6
	multiUploadStreamCap = 12
	multiUploadBytes     = 12 << 20
)

type uploadQueue struct {
	hosts, streams, bytes *semaphore.Weighted
}

func newUploadQueue() *uploadQueue {
	return &uploadQueue{semaphore.NewWeighted(multiUploadHosts), semaphore.NewWeighted(multiUploadStreamCap), semaphore.NewWeighted(multiUploadBytes)}
}

var sharedUploads = newUploadQueue()

// 主连接也算一路。每路至多 32 个 32 KiB 包；小文件在同一主连接串行，
// pkg/sftp 每文件至多 64 个包。按上界预留，断流时先释放再退避、重新排队。
func (q *uploadQueue) run(ctx context.Context, streams int, small bool, send func() error) error {
	streams = min(max(1, streams), multiUploadStreamCap)
	window := min(max(int64(1<<20), int64(streams)<<20), multiUploadBytes)
	if small {
		streams, window = 1, 2<<20
	}
	if err := q.hosts.Acquire(ctx, 1); err != nil {
		return ErrCanceled
	}
	defer q.hosts.Release(1)
	if err := q.streams.Acquire(ctx, int64(streams)); err != nil {
		return ErrCanceled
	}
	defer q.streams.Release(int64(streams))
	if err := q.bytes.Acquire(ctx, window); err != nil {
		return ErrCanceled
	}
	defer q.bytes.Release(window)
	if ctx.Err() != nil {
		return ErrCanceled
	}
	return send()
}

func uploadStreamBudget(configured, targets int) int {
	if targets <= 1 {
		return configured
	}
	return min(max(1, configured), multiUploadStreamCap/min(targets, multiUploadHosts))
}

// targetStateEmitter 可选接口：向桌面版（ui.JSON）输出每台服务器的实时阶段，终端 Console 不实现此接口。
type targetStateEmitter interface {
	Emit(kind string, fields map[string]any)
}

func unwrapTargetStateEmitter(rep Reporter) targetStateEmitter {
	for rep != nil {
		if em, ok := rep.(targetStateEmitter); ok {
			return em
		}
		switch r := rep.(type) {
		case *targetReporter:
			rep = r.Reporter
		case *interactiveSafeReporter:
			rep = r.Reporter
		default:
			return nil
		}
	}
	return nil
}

func (e *Engine) emitTargetState(target, phase, msg string) {
	if e == nil || target == "" {
		return
	}
	if em := unwrapTargetStateEmitter(e.Rep); em != nil {
		f := map[string]any{"target": target, "phase": phase}
		if msg != "" {
			f["msg"] = msg
		}
		em.Emit("target-state", f)
	}
}

// shouldAbortContinue 判断某个错误即使在 onFailure: continue 下也必须立即中止部署：
// 用户取消，以及需要交互/弹窗处理的凭据、主机公钥、私钥缺失或 Java 版本不匹配等结构化错误。
func shouldAbortContinue(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrCanceled) || errors.Is(err, remote.ErrCanceled) || errors.Is(err, context.Canceled) {
		return true
	}
	var se *SELinuxBlockedError
	if errors.As(err, &se) {
		return false
	}
	var uh *remote.UnknownHostError
	var detail interface{ JSONDetail() map[string]any }
	return errors.As(err, &uh) || errors.As(err, &detail)
}

// interactiveSafeReporter 串行化并发准备阶段可能出现的终端交互提问（Confirm / Secret）。
type interactiveSafeReporter struct {
	Reporter
	mu *sync.Mutex
}

func (r *interactiveSafeReporter) Confirm(prompt string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Reporter.Confirm(prompt)
}

func (r *interactiveSafeReporter) Secret(prompt string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Reporter.Secret(prompt)
}

// runTargetsLimited 对 0..n-1 并行执行 fn，并发度不超过 limit（limit <= 1 时顺序执行）。
func runTargetsLimited(n, limit int, fn func(i int)) {
	runTargetsLimitedContext(context.Background(), n, limit, fn)
}

func runTargetsLimitedContext(ctx context.Context, n, limit int, fn func(i int)) {
	if ctx == nil {
		ctx = context.Background()
	}
	if n <= 1 || limit <= 1 {
		for i := range n {
			if ctx.Err() != nil {
				return
			}
			fn(i)
		}
		return
	}
	sem := make(chan struct{}, min(n, limit))
	var wg sync.WaitGroup
	for i := range n {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case sem <- struct{}{}:
		}
		if ctx.Err() != nil {
			<-sem
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(idx)
		}(i)
	}
	wg.Wait()
}

// connectAndPreflightAll 并行连接并预检全部目标服务器（单台保持原样无前缀输出）。
// 在 onFailure: continue 下，单台非交互类连接/预检失败会标记到 p.failed 并继续其余目标。
func (e *Engine) connectAndPreflightAll(plans []*targetPlan, mode string, cont bool) error {
	if len(plans) == 1 {
		p := plans[0]
		s, err := e.connect(p.t)
		if err != nil {
			return err
		}
		p.s = s
		pf, err := e.preflight(s, p.items, mode)
		if err != nil {
			return err
		}
		p.pf = pf
		e.planRuntimes(p)
		e.planNginx(p)
		return nil
	}

	e.Rep.Step("同时连接并预检 %d 台服务器", len(plans))
	var interactMu sync.Mutex
	baseRep := &interactiveSafeReporter{Reporter: e.Rep, mu: &interactMu}
	prog := &mergedProgress{rep: e.Rep, done: make([]int64, len(plans)), total: make([]int64, len(plans))}
	errs := make([]error, len(plans))

	runTargetsLimitedContext(e.ctx(), len(plans), maxDeployPrepParallel, func(i int) {
		p := plans[i]
		defer safe.Recover("连接预检 "+p.t.Name, &errs[i])
		ec := *e
		ec.uploadStreamLimit = uploadStreamBudget(e.uploadStreams(p.t), len(plans))
		ec.Rep = &targetReporter{Reporter: baseRep, target: p.t.Name, prog: prog, i: i}
		ec.emitTargetState(p.t.Name, "connecting", "连接服务器")
		s, err := ec.connect(p.t)
		if err != nil {
			errs[i] = err
			return
		}
		p.s = s
		ec.emitTargetState(p.t.Name, "preflight", "环境预检")
		pf, err := ec.preflight(s, p.items, mode)
		if err != nil {
			errs[i] = err
			return
		}
		p.pf = pf
	})
	prog.finish()

	var firstErr error
	healthy := 0
	for i, p := range plans {
		if err := errs[i]; err != nil {
			if shouldAbortContinue(err) || !cont {
				for j, fp := range plans {
					if ferr := errs[j]; ferr != nil {
						e.emitTargetState(fp.t.Name, "failed", ferr.Error())
						(&targetReporter{Reporter: e.Rep, target: fp.t.Name}).Error("连接或预检失败：%v", ferr)
					}
				}
				return err
			}
			if p.s != nil {
				p.s.close()
				p.s = nil
			}
			p.failed = err
			if firstErr == nil {
				firstErr = fmt.Errorf("%s：%w", p.t.Name, err)
			}
			e.emitTargetState(p.t.Name, "failed", err.Error())
			(&targetReporter{Reporter: e.Rep, target: p.t.Name}).Error("连接或预检失败（%v），按配置忽略失败，继续其余服务器", err)
			continue
		}
		healthy++
		e.planRuntimes(p)
		e.planNginx(p)
	}
	if healthy == 0 && firstErr != nil {
		return firstErr
	}
	return nil
}

// fetchReleasesAll 并行读取各健康目标的线上版本信息，再按目标顺序展示改动对比。
func (e *Engine) fetchReleasesAll(plans []*targetPlan, git DeployGit) {
	if len(plans) == 0 {
		return
	}
	results := make([][]proto.AppReleases, len(plans))
	okFlags := make([]bool, len(plans))
	runTargetsLimitedContext(e.ctx(), len(plans), maxDeployPrepParallel, func(i int) {
		p := plans[i]
		if p.failed != nil || p.s == nil {
			return
		}
		var err error
		defer safe.Recover("读取版本 "+p.t.Name, &err)
		specs := make([]proto.AppSpec, 0, len(p.items))
		for _, it := range p.items {
			specs = append(specs, it.spec)
		}
		var rels []proto.AppReleases
		if err = p.s.callData("releases", &proto.Request{Apps: specs, Detail: true}, &rels); err == nil {
			results[i] = rels
			okFlags[i] = true
		}
	})
	for i, p := range plans {
		if !okFlags[i] {
			continue
		}
		rels := results[i]
		p.before = map[string]string{}
		for _, r := range rels {
			p.before[r.App] = "" // 有明确的查询结果，未部署也保留条目
			for _, x := range r.Releases {
				if x.Current {
					p.before[r.App] = x.ID
				}
			}
			if p.before[r.App] == "" && r.Legacy {
				p.before[r.App] = "legacy" // 接管前的（agent 的 LegacyID）
			}
		}
		if len(plans) > 1 {
			e.Rep.Step("%s 要上线的改动", p.t.Name)
		} else {
			e.Rep.Step("要上线的改动")
		}
		local := map[string]localApp{}
		for _, it := range p.items {
			la := localApp{unit: it.spec.UnitText, zd: it.spec.ZD}
			if len(it.files) > 0 {
				la.files = artifact.FileSums(it.files)
			}
			local[it.app.Name] = la
		}
		e.ReportChanges(p.t.Name, changesFrom(git, rels, local))
	}
}

// fixPermsAll 并行修正各目标可自动修复的权限问题。
func (e *Engine) fixPermsAll(plans []*targetPlan, cont bool) error {
	var todo []*targetPlan
	for _, p := range plans {
		if p.failed == nil && p.s != nil && p.pf != nil && len(p.pf.Fixable) > 0 {
			todo = append(todo, p)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	if len(todo) == 1 {
		p := todo[0]
		ec := e
		if len(plans) > 1 {
			cp := *e
			prog := &mergedProgress{rep: e.Rep, done: []int64{0}, total: []int64{0}}
			defer prog.finish()
			cp.Rep = &targetReporter{Reporter: e.Rep, target: p.t.Name, prog: prog}
			ec = &cp
			defer p.s.useEngine(&cp)()
		}
		ec.Rep.Step("自动修正 %s 上的问题（权限、运行用户）", p.t.Name)
		pf, err := ec.preflight(p.s, p.items, agentFixApply)
		if err != nil {
			ec.emitTargetState(p.t.Name, "failed", err.Error())
			if cont && !shouldAbortContinue(err) && countHealthy(plans) > 1 {
				p.failed = err
				p.s.close()
				p.s = nil
				ec.Rep.Error("自动修正权限失败（%v），按配置忽略失败，继续其余服务器", err)
				return nil
			}
			if len(plans) > 1 {
				ec.Rep.Error("自动修正权限失败：%v", err)
			}
			return err
		}
		p.pf = pf
		return nil
	}

	e.Rep.Step("同时自动修正 %d 台服务器上的权限问题", len(todo))
	errs := make([]error, len(todo))
	prog := &mergedProgress{rep: e.Rep, done: make([]int64, len(todo)), total: make([]int64, len(todo))}
	runTargetsLimitedContext(e.ctx(), len(todo), maxDeployPrepParallel, func(i int) {
		p := todo[i]
		defer safe.Recover("修正权限 "+p.t.Name, &errs[i])
		ec := *e
		ec.Rep = &targetReporter{Reporter: e.Rep, target: p.t.Name, prog: prog, i: i}
		defer p.s.useEngine(&ec)()
		pf, err := ec.preflight(p.s, p.items, agentFixApply)
		if err != nil {
			errs[i] = err
			return
		}
		p.pf = pf
	})
	prog.finish()

	var firstErr error
	for i, p := range todo {
		if err := errs[i]; err != nil {
			if shouldAbortContinue(err) || !cont {
				for j, fp := range todo {
					if ferr := errs[j]; ferr != nil {
						e.emitTargetState(fp.t.Name, "failed", ferr.Error())
						(&targetReporter{Reporter: e.Rep, target: fp.t.Name}).Error("自动修正权限失败：%v", ferr)
					}
				}
				return err
			}
			p.failed = err
			if p.s != nil {
				p.s.close()
				p.s = nil
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("%s：%w", p.t.Name, err)
			}
			e.emitTargetState(p.t.Name, "failed", err.Error())
			(&targetReporter{Reporter: e.Rep, target: p.t.Name}).Error("自动修正权限失败（%v），按配置忽略失败，继续其余服务器", err)
		}
	}
	if countHealthy(plans) == 0 && firstErr != nil {
		return firstErr
	}
	return nil
}

// installRuntimesAll 为各健康目标安装缺失的 JDK 与 Nginx：
// 先在本机去重下载一次（避免多台并发下载同一包冲突），再并行上传安装到各目标服务器。
func (e *Engine) installRuntimesAll(plans []*targetPlan, cont bool) error {
	var todo []*targetPlan
	for _, p := range plans {
		if p.failed == nil && p.s != nil && (len(p.needPins) > 0 || len(p.needRuntimes) > 0 || len(p.needNginx) > 0) {
			todo = append(todo, p)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	if len(todo) == 1 {
		p := todo[0]
		ec := e
		if len(plans) > 1 {
			cp := *e
			prog := &mergedProgress{rep: e.Rep, done: []int64{0}, total: []int64{0}}
			defer prog.finish()
			cp.Rep = &targetReporter{Reporter: e.Rep, target: p.t.Name, prog: prog}
			ec = &cp
			defer p.s.useEngine(&cp)()
		}
		ec.emitTargetState(p.t.Name, "runtime", "安装运行环境")
		err := ec.installRuntimes(p)
		if err == nil {
			err = ec.installNginx(p)
		}
		if err != nil {
			ec.emitTargetState(p.t.Name, "failed", err.Error())
			if cont && !shouldAbortContinue(err) && countHealthy(plans) > 1 {
				p.failed = err
				p.s.close()
				p.s = nil
				ec.Rep.Error("安装运行环境失败（%v），按配置忽略失败，继续其余服务器", err)
				return nil
			}
			if len(plans) > 1 {
				ec.Rep.Error("安装运行环境失败：%v", err)
			}
			return fmt.Errorf("%s：%w", p.t.Name, err)
		}
		return nil
	}

	// 1. 先本机去重下载全部缺失的 JDK 与 Nginx 包
	seenJDK := map[string]bool{}
	failedJDK := map[string]error{}
	seenNginx := map[string]bool{}
	failedNginx := map[string]error{}
	var downloadErr error
	markDownloadFailed := func(p *targetPlan, err error) error {
		e.emitTargetState(p.t.Name, "failed", err.Error())
		if !cont || shouldAbortContinue(err) {
			(&targetReporter{Reporter: e.Rep, target: p.t.Name}).Error("安装运行环境失败：%v", err)
			return fmt.Errorf("%s：%w", p.t.Name, err)
		}
		p.failed = err
		if p.s != nil {
			p.s.close()
			p.s = nil
		}
		if downloadErr == nil {
			downloadErr = fmt.Errorf("%s：%w", p.t.Name, err)
		}
		(&targetReporter{Reporter: e.Rep, target: p.t.Name}).Error("安装运行环境失败（%v），按配置忽略失败，继续其余服务器", err)
		return nil
	}
	var readyTodo []*targetPlan
	for _, p := range todo {
		if e.ctx().Err() != nil {
			return remote.ErrCanceled
		}
		arch := jdk.ArchOf(p.s.arch)
		var targetErr error
		for _, pn := range p.needPins {
			if pn.have != "" {
				continue
			}
			k := fmt.Sprintf("pin|%s|%s", pn.version, arch)
			if ferr := failedJDK[k]; ferr != nil {
				targetErr = ferr
				break
			}
			if seenJDK[k] {
				continue
			}
			seenJDK[k] = true
			if _, err := e.jdkPackage(p.s, pn.java, pn.version); err != nil {
				failedJDK[k] = err
				targetErr = err
				break
			}
		}
		if targetErr == nil {
			for _, n := range p.needRuntimes {
				k := fmt.Sprintf("java|%d|%s", n, arch)
				if ferr := failedJDK[k]; ferr != nil {
					targetErr = ferr
					break
				}
				if seenJDK[k] {
					continue
				}
				seenJDK[k] = true
				if _, err := e.jdkPackage(p.s, n, ""); err != nil {
					failedJDK[k] = err
					targetErr = err
					break
				}
			}
		}
		if targetErr != nil {
			if err := markDownloadFailed(p, targetErr); err != nil {
				return err
			}
			continue
		}
		ngxArch := nginxrt.ArchOf(p.s.arch)
		var nginxRequiredErr error
		for _, l := range p.needNginx {
			if e.ctx().Err() != nil {
				return remote.ErrCanceled
			}
			series := strings.TrimPrefix(strings.TrimPrefix(l, "nginx"), "-")
			k := series + "|" + ngxArch
			ferr := failedNginx[k]
			if ferr == nil && !seenNginx[k] {
				seenNginx[k] = true
				if _, err := e.nginxPackage(series, ngxArch); err != nil {
					if shouldAbortContinue(err) || e.ctx().Err() != nil {
						return remote.ErrCanceled
					}
					failedNginx[k] = err
					ferr = err
					e.Rep.Warn("下载 nginx %s 失败：%v", orStable(series), err)
				}
			}
			if ferr != nil && nginxLinkRequired(p, l) {
				nginxRequiredErr = ferr
				break
			}
		}
		if nginxRequiredErr != nil {
			if err := markDownloadFailed(p, nginxRequiredErr); err != nil {
				return err
			}
			continue
		}
		readyTodo = append(readyTodo, p)
	}
	todo = readyTodo
	if len(todo) == 0 {
		if countHealthy(plans) == 0 && downloadErr != nil {
			return downloadErr
		}
		return nil
	}

	// 2. 并行上传安装到各目标
	e.Rep.Step("同时为 %d 台服务器安装运行环境", len(todo))
	errs := make([]error, len(todo))
	prog := &mergedProgress{rep: e.Rep, done: make([]int64, len(todo)), total: make([]int64, len(todo))}
	runTargetsLimitedContext(e.ctx(), len(todo), maxDeployPrepParallel, func(i int) {
		p := todo[i]
		defer safe.Recover("安装运行环境 "+p.t.Name, &errs[i])
		ec := *e
		ec.Rep = &targetReporter{Reporter: e.Rep, target: p.t.Name, prog: prog, i: i}
		ec.uploadStreamLimit = uploadStreamBudget(e.uploadStreams(p.t), len(todo))
		defer p.s.useEngine(&ec)()
		ec.emitTargetState(p.t.Name, "runtime", "安装运行环境")
		if err := ec.installRuntimes(p); err != nil {
			errs[i] = err
			return
		}
		if err := ec.installNginxWithPrefetch(p, failedNginx); err != nil {
			errs[i] = err
			return
		}
	})
	prog.finish()

	var firstErr error
	for i, p := range todo {
		if err := errs[i]; err != nil {
			if shouldAbortContinue(err) || !cont {
				for j, fp := range todo {
					if ferr := errs[j]; ferr != nil {
						e.emitTargetState(fp.t.Name, "failed", ferr.Error())
						(&targetReporter{Reporter: e.Rep, target: fp.t.Name}).Error("安装运行环境失败：%v", ferr)
					}
				}
				return fmt.Errorf("%s：%w", p.t.Name, err)
			}
			p.failed = err
			if p.s != nil {
				p.s.close()
				p.s = nil
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("%s：%w", p.t.Name, err)
			}
			e.emitTargetState(p.t.Name, "failed", err.Error())
			(&targetReporter{Reporter: e.Rep, target: p.t.Name}).Error("安装运行环境失败（%v），按配置忽略失败，继续其余服务器", err)
		}
	}
	if countHealthy(plans) == 0 && firstErr != nil {
		return firstErr
	}
	return nil
}

func countHealthy(plans []*targetPlan) int {
	n := 0
	for _, p := range plans {
		if p.failed == nil && p.s != nil {
			n++
		}
	}
	return n
}

func healthyPlans(plans []*targetPlan) []*targetPlan {
	var out []*targetPlan
	for _, p := range plans {
		if p.failed == nil && p.s != nil {
			out = append(out, p)
		}
	}
	return out
}

// packCache 多台服务器部署同一份本地目录、单文件产物快照或附带文件时，避免重复打包/快照与重复算 SHA256。
type packCache struct {
	dirPacks   map[string]packedDir
	extraPacks map[string]packedExtra
	fileSnaps  map[string]packedFile
}

type packedDir struct {
	file string
	sha  string
	size int64
	site []proto.SiteFile
}

type packedExtra struct {
	tar   string
	sha   string
	size  int64
	count int
}

type packedFile struct {
	file string
	sha  string
	size int64
}

func newPackCache() *packCache {
	return &packCache{
		dirPacks:   map[string]packedDir{},
		extraPacks: map[string]packedExtra{},
		fileSnaps:  map[string]packedFile{},
	}
}

func fileSnapKey(local, buildKey string, notBefore time.Time) string {
	return fmt.Sprintf("%s|%s|%d", local, buildKey, notBefore.UnixNano())
}

func dirPackKey(kind, local string, excludes, execs []string, buildKey string, notBefore time.Time) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%d", kind, local, strings.Join(excludes, ","), strings.Join(execs, ","), buildKey, notBefore.UnixNano())
}

func extraPackKey(files []artifact.ExtraFile, buildKey string, notBefore time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%d|", buildKey, notBefore.UnixNano())
	for _, f := range files {
		fmt.Fprintf(&b, "%s->%s:%v;", f.Local, f.To, f.Exec)
	}
	return b.String()
}

// dockerSaveCache 多台服务器同时上传同一 Docker/Compose 镜像时，本机 docker save 只执行一次，
// 其余服务器并发读取该只读 tar 按各自缺失的层做增量拆分。
type dockerSaveCache struct {
	dir string
	mu  sync.Mutex
	m   map[string]*dockerSaveEntry
}

type dockerSaveEntry struct {
	done chan struct{}
	path string
	err  error
}

func newDockerSaveCache(dir string) *dockerSaveCache {
	return &dockerSaveCache{dir: dir, m: map[string]*dockerSaveEntry{}}
}

func (c *dockerSaveCache) get(ctx context.Context, imageRef, targetArch string) (string, error) {
	key := imageRef + "|" + artifact.DockerArch(targetArch)
	c.mu.Lock()
	ent, ok := c.m[key]
	if !ok {
		ent = &dockerSaveEntry{done: make(chan struct{})}
		c.m[key] = ent
		c.mu.Unlock()
		func() {
			defer func() {
				if r := recover(); r != nil {
					ent.err = fmt.Errorf("导出镜像异常：%v", r)
				}
				close(ent.done)
			}()
			sum := sha256.Sum256([]byte(key))
			tarPath := filepath.Join(c.dir, "docker-save-"+hex.EncodeToString(sum[:8])+".tar")
			ent.err = artifact.SaveDockerImageTar(ctx, imageRef, targetArch, tarPath)
			if ent.err == nil {
				ent.path = tarPath
			}
		}()
		return ent.path, ent.err
	}
	c.mu.Unlock()
	select {
	case <-ent.done:
		return ent.path, ent.err
	case <-ctx.Done():
		return "", ErrCanceled
	}
}

// uploaded 一个目标上传的结果：交给 agent 部署的请求、实际上传 / 全量字节、是否增量。
type uploaded struct {
	req       *proto.Request
	up, total int64
	delta     bool
	started   time.Time
	err       error
}

// uploadAll 同时上传到各目标（每台用自己的连接）：网络慢、服务器多时省下的时间最多。
// 只有一台时照常输出；多台时各台的输出前面带上服务器名，进度合成一个（各台加起来），并自适应分配每台上传流数避免连接风暴。
func (e *Engine) uploadAll(plans []*targetPlan, multiTarget bool, id string, git DeployGit, tmp string, delta bool) []uploaded {
	out := make([]uploaded, len(plans))
	started := time.Now()
	if len(plans) == 0 {
		return out
	}
	if len(plans) == 1 {
		p := plans[0]
		ec := e
		if multiTarget {
			cp := *e
			prog := &mergedProgress{rep: e.Rep, done: []int64{0}, total: []int64{0}}
			defer prog.finish()
			cp.Rep = &targetReporter{Reporter: e.Rep, target: p.t.Name, prog: prog}
			ec = &cp
			defer p.s.useEngine(&cp)()
		}
		ec.emitTargetState(p.t.Name, "uploading", "上传产物")
		req, up, total, err := ec.upload(p.s, p.items, id, git, filepath.Join(tmp, p.t.Name), delta)
		out[0] = uploaded{req: req, up: up, total: total, delta: delta, started: started, err: err}
		if err != nil {
			ec.emitTargetState(p.t.Name, "failed", err.Error())
			ec.Rep.Error("上传失败：%v", err)
		}
		return out
	}
	e.Rep.Step("同时上传到 %d 台服务器", len(plans))
	prog := &mergedProgress{rep: e.Rep, done: make([]int64, len(plans)), total: make([]int64, len(plans))}
	dockerCache := newDockerSaveCache(tmp)
	runTargetsLimitedContext(e.ctx(), len(plans), multiUploadStreamCap, func(i int) {
		p := plans[i]
		defer safe.Recover("上传到 "+p.t.Name, &out[i].err)
		if e.ctx().Err() != nil {
			out[i].err = ErrCanceled
			return
		}
		ec := *e
		ec.Rep = &targetReporter{Reporter: e.Rep, target: p.t.Name, prog: prog, i: i}
		ec.uploadStreamLimit = uploadStreamBudget(e.uploadStreams(p.t), len(plans))
		ec.dockerSave = dockerCache
		defer p.s.useEngine(&ec)()
		ec.emitTargetState(p.t.Name, "uploading", "上传产物")
		req, up, total, err := ec.upload(p.s, p.items, id, git, filepath.Join(tmp, p.t.Name), delta)
		out[i] = uploaded{req: req, up: up, total: total, delta: delta, started: started, err: err}
		if err != nil {
			ec.emitTargetState(p.t.Name, "failed", err.Error())
			ec.Rep.Error("上传失败：%v", err)
		}
	})
	prog.finish()
	return out
}

// dropStages 不切换的目标：删掉已经上传的文件（删不掉也没关系，服务器 12 小时后自己清理）。
func (e *Engine) dropStages(plans []*targetPlan, ups []uploaded) {
	for i, u := range ups {
		if u.req != nil && u.req.Stage != "" && plans[i].s != nil {
			plans[i].s.discardStage(u.req.Stage)
		}
	}
}

// targetReporter 同时上传或切换时某一台的输出：前面带服务器名，进度交给 mergedProgress 合成一个。
type targetReporter struct {
	Reporter
	target string
	prog   *mergedProgress
	i      int
}

func (r *targetReporter) message(kind string, fallback func(string, ...any), format string, args ...any) {
	msg := r.target + "：" + fmt.Sprintf(format, args...)
	if em := unwrapTargetStateEmitter(r.Reporter); em != nil {
		em.Emit(kind, map[string]any{"target": r.target, "msg": msg})
		return
	}
	fallback("%s", msg)
}
func (r *targetReporter) Step(format string, args ...any) {
	r.message("step", r.Reporter.Step, format, args...)
}
func (r *targetReporter) Info(format string, args ...any) {
	r.message("info", r.Reporter.Info, format, args...)
}
func (r *targetReporter) Warn(format string, args ...any) {
	r.message("warn", r.Reporter.Warn, format, args...)
}
func (r *targetReporter) Error(format string, args ...any) {
	r.message("error", r.Reporter.Error, format, args...)
}
func (r *targetReporter) Progress(label string, done, total int64) {
	r.prog.set(r.i, label, done, total)
}

// Event agent 报的事件：应用名后面带上服务器（hk@e2e-a），没有应用的写在说明前面。
func (r *targetReporter) Event(target string, ev proto.Event) {
	if ev.App != "" {
		ev.App += "@" + r.target
	} else {
		ev.Msg = r.target + "：" + ev.Msg
	}
	r.Reporter.Event(target, ev)
}
func (r *targetReporter) BuildOutput() io.Writer { return r.Reporter.BuildOutput() }

// mergedProgress 各台的上传进度加起来，作为一个进度输出（最多每 100 毫秒一次）。
type mergedProgress struct {
	mu          sync.Mutex
	rep         Reporter
	done, total []int64
	last        time.Time
}

func (m *mergedProgress) set(i int, label string, done, total int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.done[i], m.total[i] = done, total
	if time.Since(m.last) < 100*time.Millisecond {
		return
	}
	m.last = time.Now()
	var d, t int64
	for j := range m.done {
		d += m.done[j]
		t += m.total[j]
	}
	if t > 0 && d < t {
		msg := fmt.Sprintf("%d 台服务器", len(m.done))
		if len(m.done) == 1 && label != "" {
			msg = label
		}
		m.rep.Progress(msg, d, t)
	}
}

func (m *mergedProgress) finish() {
	m.mu.Lock()
	defer m.mu.Unlock()
	var t int64
	for _, x := range m.total {
		t += x
	}
	m.rep.Progress("", t, t)
}
