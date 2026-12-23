package engine

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/captain/ferry/internal/artifact"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/safe"

	"github.com/captain/ferry/internal/gitinfo"
	"github.com/captain/ferry/internal/jdk"
	"github.com/captain/ferry/internal/nginxrt"
	"github.com/captain/ferry/internal/proto"
)

// AppChange 一个应用这次部署会带上线的改动：线上运行的版本、本地的提交、中间的提交。
type AppChange struct {
	RollbackPoints []string           `json:"rollbackPoints"`
	App            string             `json:"app"`
	Online         *proto.ReleaseMeta `json:"online,omitempty"` // 线上运行的版本；没部署过为空
	Local          gitinfo.Info       `json:"local"`
	gitinfo.Range
	Note string `json:"note,omitempty"` // 给人看的说明（第一次部署、看不到提交、线上比本地新……）
	Warn bool   `json:"warn,omitempty"` // Note 是要留意的（线上有本地没有的提交）
	// UnitDiff 生成的 systemd 单元和线上的比，变了的行（「+ 行」新增、「- 行」去掉）；附带文件新增、改了、去掉的
	UnitDiff     []string `json:"unitDiff,omitempty"`
	FilesAdded   []string `json:"filesAdded,omitempty"`
	FilesChanged []string `json:"filesChanged,omitempty"`
	FilesRemoved []string `json:"filesRemoved,omitempty"`
	// Keep 部署时保留的（artifact.keep）在服务器上的情况和这次会怎么做
	Keep []KeepItemReport `json:"keep,omitempty"`
	// Runtime 这次按什么运行（给人看的）：Ferry 自带的 Nginx、共用的 Nginx、已有站点的网站目录、JDK……
	Runtime string `json:"runtime,omitempty"`
	// Ports 要用的端口已经被别的程序占着（部署会在切换时失败）
	Ports []proto.PortConflict `json:"ports,omitempty"`
}

// localApp 一个应用这次要部署的：生成的单元文件、附带文件的 sha256。
type localApp struct {
	unit  string
	files map[string]string
	zd    *proto.ZeroDowntime
}

// localApps 各应用这次要部署的单元文件、附带文件（和线上的比）。
func localApps(f *config.File, t *config.Target, apps []*config.App) map[string]localApp {
	out := map[string]localApp{}
	for _, a := range apps {
		s, err := Spec(f, t, a)
		if err != nil {
			continue
		}
		la := localApp{unit: s.UnitText, zd: s.ZD}
		if files, err := LocalFiles(f, t, a); err == nil && len(files) > 0 {
			la.files = artifact.FileSums(files)
		}
		out[a.Name] = la
	}
	return out
}

// unitDiff 两份单元文件变了的行（注释、空行不算）。不停机发布的应用两个槽位的路径、端口不同：先都换成槽位 a 的再比。
func unitDiff(old, now string, zd *proto.ZeroDowntime) []string {
	norm := func(s string) string {
		if zd == nil {
			return s
		}
		s = strings.ReplaceAll(s, "/slots/b", "/slots/a")
		re := regexp.MustCompile(`\b` + strconv.Itoa(zd.Slots[1].Port) + `\b`)
		s = re.ReplaceAllString(s, strconv.Itoa(zd.Slots[0].Port))
		s = strings.ReplaceAll(s, "dev.ferry.slot=b", "dev.ferry.slot=a")
		if u0, u1 := zd.Slots[0].Unit, zd.Slots[1].Unit; u0 != "" && u1 != "" {
			s = strings.ReplaceAll(s, "dev.ferry.unit="+u1, "dev.ferry.unit="+u0)
			base := strings.TrimSuffix(u0, ".service")
			if base != "" {
				s = strings.ReplaceAll(s, base+"-b", base+"-a")
			}
		}
		return strings.ReplaceAll(s, "（槽位 b）", "（槽位 a）")
	}
	// 有内容的行（按原来的顺序）和它们的集合
	lines := func(s string) ([]string, map[string]bool) {
		var ls []string
		set := map[string]bool{}
		for _, l := range strings.Split(norm(s), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") && !set[l] {
				ls = append(ls, l)
				set[l] = true
			}
		}
		return ls, set
	}
	ol, oldSet := lines(old)
	nl, ns := lines(now)
	var out []string
	for _, l := range ol {
		if !ns[l] {
			out = append(out, "- "+l)
		}
	}
	for _, l := range nl {
		if !oldSet[l] {
			out = append(out, "+ "+l)
		}
	}
	return out
}

// diffFiles 附带文件：新增、改了、去掉的（old 是线上版本记下的，nil = 没有记录）。
func diffFiles(old, now map[string]string) (added, changed, removed []string) {
	for p, sum := range now {
		switch o, ok := old[p]; {
		case !ok:
			added = append(added, p)
		case o != sum:
			changed = append(changed, p)
		}
	}
	for p := range old {
		if _, ok := now[p]; !ok {
			removed = append(removed, p)
		}
	}
	sort.Strings(added)
	sort.Strings(changed)
	sort.Strings(removed)
	return
}

const maxChangeCommits = 20

// betweenCommits 两个提交之间的差距（测试里换掉，用来数调用次数）。
var betweenCommits = gitinfo.Between

func availableRollbackPoints(r proto.AppReleases) []string {
	points := []string{}
	for _, x := range r.Releases {
		if !x.Failed && x.ID != "" {
			points = append(points, x.ID)
		}
	}
	if r.Legacy {
		points = append(points, "接管前")
	}
	return points
}

// changesFrom 按各应用线上的版本算出改动：每个应用和它自己代码所在的仓库比。local 是这次要部署的单元文件、附带文件（可以为 nil）。
func changesFrom(gits DeployGit, rels []proto.AppReleases, local map[string]localApp) []AppChange {
	var out []AppChange
	// 同一个仓库、同一对提交的应用只查一次 git：一次预览里十几个应用不用各跑一遍
	type rangeKey struct{ top, from, to string }
	ranges := map[rangeKey]gitinfo.Range{}
	for _, r := range rels {
		git := gits[r.App]
		c := AppChange{App: r.App, Local: git, RollbackPoints: availableRollbackPoints(r)}
		for _, x := range r.Releases {
			if x.Current {
				m := x.ReleaseMeta
				c.Online = &m
			}
		}
		switch {
		case git.Unverified != "" && git.Commit == "":
			c.Warn = true
			c.Note = "构建来源未核实，" + git.Unverified
		case c.Online == nil:
			c.Note = "第一次部署"
		case git.Commit == "":
			c.Note = "本地不是 git 仓库，看不到提交"
		case c.Online.Commit == "":
			c.Note = "线上的版本没有记下提交（不在 git 仓库里构建的）"
		case c.Online.Commit == git.Commit:
			c.Note = "和线上是同一个提交"
			c.Known = true
		default:
			k := rangeKey{git.Top, c.Online.Commit, git.Commit}
			r, ok := ranges[k]
			if !ok {
				r = betweenCommits(git.Top, c.Online.Commit, git.Commit, maxChangeCommits)
				ranges[k] = r
			}
			c.Range = r
			switch {
			case !c.Known:
				c.Note = fmt.Sprintf("线上的提交 %s 不在本地仓库里（别的电脑上提交的？先 git pull 再部署）", short(c.Online.Commit))
				c.Warn = true
			case c.Behind > 0:
				c.Note = fmt.Sprintf("线上有 %d 个提交本地没有（线上可能是别的分支，或别人刚部署了更新的版本）：这次部署会把它们去掉", c.Behind)
				c.Warn = true
			}
		}
		if git.Unverified != "" && git.Commit != "" {
			c.Warn = true
			c.Note = strings.TrimSpace(c.Note + " 构建来源未核实，" + git.Unverified)
		}
		if git.Dirty && c.Online != nil {
			if c.Note != "" {
				c.Note += "；"
			}
			c.Note += "本地有没提交的修改，也会带上线"
		}
		if la, ok := local[r.App]; ok && c.Online != nil {
			if r.Unit != "" && la.unit != "" {
				c.UnitDiff = unitDiff(r.Unit, la.unit, la.zd)
			}
			if c.Online.FileSums != nil || len(la.files) > 0 {
				c.FilesAdded, c.FilesChanged, c.FilesRemoved = diffFiles(c.Online.FileSums, la.files)
			}
		}
		out = append(out, c)
	}
	return out
}

func short(commit string) string {
	if len(commit) > 8 {
		return commit[:8]
	}
	return commit
}

// ReportChanges 部署前列出要上线的改动：线上版本相同的应用写在一起。
func (e *Engine) ReportChanges(target string, cs []AppChange) {
	type group struct {
		apps []string
		c    AppChange
	}
	var groups []*group
	idx := map[string]*group{}
	for _, c := range cs {
		key := c.Note + "|"
		if c.Online != nil {
			key += c.Online.Commit + "|" + c.Online.ID
		}
		if g, ok := idx[key]; ok && (c.Online == nil || g.c.Online != nil) {
			g.apps = append(g.apps, c.App)
			continue
		}
		g := &group{apps: []string{c.App}, c: c}
		idx[key] = g
		groups = append(groups, g)
	}
	for _, g := range groups {
		c := g.c
		what := strings.Join(g.apps, "、")
		if c.Online == nil {
			if c.Warn {
				e.Rep.Warn("%s：%s（%s）", what, c.Note, target)
			} else {
				e.Rep.Info("%s：%s（%s）", what, c.Note, target)
			}
			continue
		}
		head := fmt.Sprintf("%s：线上 %s（%s %s 部署）→ 本次 %s", what, orDash(short(c.Online.Commit)),
			c.Online.DeployedAt.Local().Format("01-02 15:04"), c.Online.DeployedBy, c.Local.Short())
		if c.Ahead > 0 {
			head += fmt.Sprintf("，新增 %d 个提交", c.Ahead)
		}
		e.Rep.Info("%s", head)
		for i, x := range c.Commits {
			if i == 5 {
				e.Rep.Info("    …还有 %d 个", c.Ahead-5)
				break
			}
			e.Rep.Info("    %s %s（%s，%s）", x.Hash, x.Subject, x.Author, x.Date)
		}
		if c.Note != "" {
			if c.Warn {
				e.Rep.Warn("%s：%s", what, c.Note)
			} else {
				e.Rep.Info("    %s", c.Note)
			}
		}
	}
	// 配置、附带文件每个应用不一样，分开列
	for _, c := range cs {
		if len(c.UnitDiff) > 0 {
			e.Rep.Info("%s 的 systemd 单元有变化：", c.App)
			for i, l := range c.UnitDiff {
				if i == 12 {
					e.Rep.Info("    …还有 %d 行", len(c.UnitDiff)-12)
					break
				}
				e.Rep.Info("    %s", l)
			}
		}
		var fs []string
		if len(c.FilesAdded) > 0 {
			fs = append(fs, "新增 "+strings.Join(c.FilesAdded, "、"))
		}
		if len(c.FilesChanged) > 0 {
			fs = append(fs, "改了 "+strings.Join(c.FilesChanged, "、"))
		}
		if len(c.FilesRemoved) > 0 {
			fs = append(fs, "去掉 "+strings.Join(c.FilesRemoved, "、"))
		}
		if len(fs) > 0 {
			e.Rep.Info("%s 的附带文件：%s", c.App, strings.Join(fs, "；"))
		}
		for _, k := range c.Keep {
			name := k.Path
			if k.Shared {
				name += "（共用）"
			}
			if k.Differs {
				e.Rep.Warn("%s 保留 %s：%s", c.App, name, k.Note)
			} else {
				e.Rep.Info("%s 保留 %s：%s", c.App, name, k.Note)
			}
		}
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// Changes 这次部署会带上线的改动（不改动服务器）：连上目标读线上的版本，和本地的提交比。
func (e *Engine) Changes(target string, names []string) ([]AppChange, error) {
	git, _, err := e.DeployPreview(target, names)
	if err != nil {
		return nil, err
	}
	t, err := e.File.Target(target)
	if err != nil {
		return nil, err
	}
	apps, err := e.File.Select(t, names)
	if err != nil {
		return nil, err
	}
	var rels []proto.AppReleases
	var keeps []proto.KeepScan
	var pc *proto.PortCheck
	arch := ""
	specOf := map[string]proto.AppSpec{}
	err = e.withSession(target, names, func(s *session, specs []proto.AppSpec) error {
		arch = s.arch
		for _, sp := range specs {
			specOf[sp.Name] = sp
		}
		var withKeep []proto.AppSpec
		for _, sp := range specs {
			if len(sp.Keep) > 0 {
				withKeep = append(withKeep, sp)
			}
		}
		// 三条查看互不相干：同时发给常驻 agent（各协程使用独立 session 包装，避免并发重连时竞争写同一 *session 字段）
		forkSession := func() *session {
			return &session{conn: s.conn, e: s.e, t: s.t, release: func() {}, agent: s.agent, arch: s.arch}
		}
		var wg sync.WaitGroup
		var relsErr error
		wg.Add(3)
		safe.Go("读取线上版本", func() {
			defer wg.Done()
			gs := forkSession()
			defer gs.close()
			if err := gs.callData("releases", &proto.Request{Apps: specs, Detail: true}, &rels); err != nil {
				relsErr = err
			}
		})
		safe.Go("检查端口占用", func() {
			defer wg.Done()
			gs := forkSession()
			defer gs.close()
			// 端口有没有被别的程序占着、服务器上已有哪些 JDK 和 nginx（读不到——服务器上的组件太旧等——不影响看改动）
			var got proto.PortCheck
			if err := gs.callData("portcheck", &proto.Request{Apps: specs}, &got); err == nil {
				pc = &got
			}
		})
		safe.Go("检查保留文件", func() {
			defer wg.Done()
			if len(withKeep) == 0 {
				return
			}
			gs := forkSession()
			defer gs.close()
			// 读不到（服务器上的 agent 太旧等）不影响看改动
			var got []proto.KeepScan
			if err := gs.callData("keepscan", &proto.Request{Apps: withKeep}, &got); err == nil {
				keeps = got
			}
		})
		wg.Wait()
		return relsErr
	})
	if err != nil {
		return nil, err
	}
	cs := changesFrom(git, rels, localApps(e.File, t, apps))
	for i := range cs {
		if sp, ok := specOf[cs[i].App]; ok {
			cs[i].Runtime = e.runtimeDesc(sp, pc, arch)
		}
		if pc != nil {
			for _, b := range pc.Ports {
				if b.App == cs[i].App {
					cs[i].Ports = append(cs[i].Ports, b)
				}
			}
		}
		for _, ks := range keeps {
			if ks.App != cs[i].App {
				continue
			}
			for _, a := range apps {
				if a.Name == ks.App {
					cs[i].Keep = keepReports(e.File, t, a, ks)
				}
			}
		}
	}
	return cs, nil
}

// runtimeDesc 应用这次按什么运行（审阅部署时给人看）：用服务器上已有的，还是要上传本机的、先下载。
// pc 是服务器上的情况（读不到时为 nil，只说按什么运行）。原生程序没有可说的，返回空。
func (e *Engine) runtimeDesc(s proto.AppSpec, pc *proto.PortCheck, arch string) string {
	switch s.Type {
	case proto.TypeStatic:
		switch {
		case s.SiteDir != "":
			return "只换服务器上已有站点网站目录里的文件：" + s.SiteDir + "（不改 nginx 配置）"
		case s.NginxInstance == proto.SystemNginxInstance:
			return "服务器上的系统 Nginx（nginx.service）托管，端口 " + s.SitePort
		case s.NginxInstance != "":
			return "共用的 Nginx 实例 " + s.NginxInstance + " 托管，端口 " + s.SitePort
		case s.Unit != "":
			return e.nginxDesc(s, pc, arch) + "，单独运行在 " + s.SitePort + " 端口（服务 " + s.Unit + "）"
		case s.Link != "":
			return "只放文件：" + s.Link + " 指向当前版本，由服务器上已有的 nginx 提供"
		}
		return "只放文件，由服务器上已有的 nginx 提供"
	case proto.TypeJava:
		switch {
		case s.RuntimeVersion != "" || s.RuntimeJava > 0:
			return e.jdkDesc(s, pc, arch)
		case s.Java != "":
			return "服务器上的 Java：" + s.Java
		}
	case proto.TypePython, proto.TypeNode, proto.TypeDotnet:
		for _, line := range strings.Split(s.UnitText, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart="); ok {
				if f := strings.Fields(strings.TrimLeft(v, "-@+!:")); len(f) > 0 {
					return "服务器上的程序：" + f[0]
				}
			}
		}
	case proto.TypeDocker:
		if s.Docker != nil {
			mode := "增量层传输"
			if s.Docker.Transfer == proto.DockerTransferRegistry {
				mode = "仓库拉取（" + s.Docker.Pull + "）"
			}
			if s.Docker.Image != "" {
				return fmt.Sprintf("Docker 容器（%s，%s）", s.Docker.Image, mode)
			}
			return "Docker 容器（本机构建，" + mode + "）"
		}
		return "Docker 容器"
	case proto.TypeCompose:
		if s.Compose != nil {
			return "Docker Compose（项目 " + s.Compose.Project + "）"
		}
		return "Docker Compose"
	}
	return ""
}

// nginxDesc Ferry 自带的 nginx：服务器上有了、本机有（上传）、要下载。
func (e *Engine) nginxDesc(s proto.AppSpec, pc *proto.PortCheck, arch string) string {
	series := strings.TrimPrefix(strings.TrimPrefix(s.RuntimeNginx, "nginx"), "-")
	if pc == nil {
		return "Ferry 自带的 Nginx " + orStable(series) + "（服务器上没有时先下载）"
	}
	if r, ok := pc.Nginx[s.RuntimeNginx]; ok {
		return "用服务器上已有的 Nginx " + orText(r.Version, r.ID)
	}
	if m := nginxrt.Find(e.Settings.NginxDir(), series, nginxrt.ArchOf(arch)); m != nil {
		return "将上传 Nginx " + m.Version + "（本机已有，服务器上还没有）"
	}
	return "将下载 Nginx " + orStable(series) + "（本机和服务器上都还没有）并上传"
}

// jdkDesc Ferry 提供的 JDK：服务器上有了、本机有（上传）、要下载。
func (e *Engine) jdkDesc(s proto.AppSpec, pc *proto.PortCheck, arch string) string {
	a := jdk.ArchOf(arch)
	if v := s.RuntimeVersion; v != "" {
		if pc == nil {
			return "Ferry 提供的 JDK " + v + "（服务器上没有时先下载）"
		}
		if _, ok := pc.JavaPins[proto.JavaPinLink(v)]; ok {
			return "用服务器上已有的 JDK " + v
		}
		for _, r := range pc.JDKs {
			if jdk.MatchID(r.ID, v, a) {
				return "用服务器上已有的 JDK " + v + "（装过，只建链接）"
			}
		}
		if m := jdk.FindVersion(e.Settings.RuntimeDir(), v, a); m != nil {
			return "将上传 JDK " + v + "（本机已有，服务器上还没有）"
		}
		return "将下载 JDK " + v + "（本机和服务器上都还没有）并上传"
	}
	n := s.RuntimeJava
	if pc == nil {
		return fmt.Sprintf("Ferry 提供的 JDK %d（服务器上没有时先下载）", n)
	}
	if r, ok := pc.Runtimes[n]; ok {
		return fmt.Sprintf("用服务器上已有的 JDK %d（%s）", n, orText(r.Version, r.ID))
	}
	if m := jdk.Find(e.Settings.RuntimeDir(), n, a); m != nil {
		return fmt.Sprintf("将上传 JDK %d（%s，本机已有，服务器上还没有）", n, m.Version)
	}
	return fmt.Sprintf("将下载 JDK %d 的最新版（本机和服务器上都还没有）并上传", n)
}

func orText(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
