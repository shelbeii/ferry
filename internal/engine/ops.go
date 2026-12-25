package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"golang.org/x/crypto/ssh"
)

var reComposeSvcName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func (e *Engine) RenewHTTPS(target, app string) error {
	return e.withSession(target, []string{app}, func(s *session, specs []proto.AppSpec) error {
		return s.callData("https-renew", &proto.Request{Apps: specs}, nil)
	})
}

// specs 选中应用的 AppSpec。
func (e *Engine) specs(targetName string, names []string) (*config.Target, []proto.AppSpec, error) {
	t, err := e.File.Target(targetName)
	if err != nil {
		return nil, nil, err
	}
	apps, err := e.File.Select(t, names)
	if err != nil {
		return nil, nil, err
	}
	out := make([]proto.AppSpec, 0, len(apps))
	for _, a := range apps {
		s, err := Spec(e.File, t, a)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, s)
	}
	return t, out, nil
}

func (e *Engine) withSession(targetName string, names []string, fn func(*session, []proto.AppSpec) error) error {
	t, specs, err := e.specs(targetName, names)
	if err != nil {
		return err
	}
	s, err := e.connect(t)
	if err != nil {
		return err
	}
	defer s.close()
	return fn(s, specs)
}

// Status 应用状态。
func (e *Engine) Status(target string, names []string) ([]proto.AppStatus, error) {
	var out []proto.AppStatus
	err := e.withSession(target, names, func(s *session, specs []proto.AppSpec) error {
		return s.callData("status", &proto.Request{Apps: specs}, &out)
	})
	return out, err
}

// Preflight 服务器环境检查。
func (e *Engine) Preflight(target string, names []string) (*proto.Preflight, error) {
	var out proto.Preflight
	err := e.withSession(target, names, func(s *session, specs []proto.AppSpec) error {
		lookup := e.appSecretLookup(s.t)
		for i := range specs {
			if r := specs[i].Requirements; r != nil {
				values, err := appSecretValues(s.t, e.File.App(specs[i].Name), lookup)
				if err != nil {
					return err
				}
				r.AvailableSecretEnv = availableSecretEnv(values)
			}
		}
		fix := agentFixPlan
		if e.Settings.Deploy.KeepPerms {
			fix = ""
		}
		if err := s.callData("preflight", &proto.Request{Apps: specs, FixPerms: fix, AllowPublicPerms: e.Settings.Deploy.AllowPublicPerms}, &out); err != nil {
			return err
		}
		// 单独的预检只列出部署时会自动修正的权限，不修改服务器
		return nil
	})
	return &out, err
}

// Control 启动 / 停止 / 重启。
func (e *Engine) Control(target string, names []string, action string) ([]proto.AppOutcome, error) {
	var out proto.DeployOutcome
	err := e.withSession(target, names, func(s *session, specs []proto.AppSpec) error {
		if err := e.checkDeployer(s.t, map[string]string{"start": "启动", "stop": "停止", "restart": "重启"}[action]); err != nil {
			return err
		}
		if s.t.Production && action != "start" && !e.Yes {
			var list []string
			for _, a := range specs {
				list = append(list, a.Name)
			}
			label := map[string]string{"stop": "停止", "restart": "重启"}[action]
			if !e.confirmProduction(fmt.Sprintf("%s %s 上的 %s？", label, s.t.Name, strings.Join(list, ", ")), []string{s.t.Name}) {
				return ErrCanceled
			}
		}
		r, err := s.call("control", &proto.Request{Apps: specs, Action: action, LockWaitSec: 300})
		if err != nil {
			return err
		}
		if len(r.Data) > 0 {
			_ = json.Unmarshal(r.Data, &out)
		}
		if r.RC != proto.CodeOK {
			ae := &AgentError{Cmd: "control", RC: r.RC, Msg: r.Msg}
			if out.SELinux != nil {
				return &SELinuxBlockedError{Target: s.t.Name, Block: *out.SELinux, Msg: ae.Error()}
			}
			return ae
		}
		return nil
	})
	return out.Apps, err
}

// RunJob 现在运行一次定时任务：等它跑完（输出实时显示），返回结果。不等下次的时间、不影响定时器。
func (e *Engine) RunJob(target, app string) (proto.JobRun, error) {
	var out proto.JobRun
	err := e.withSession(target, []string{app}, func(s *session, specs []proto.AppSpec) error {
		if len(specs) != 1 || specs[0].Job == nil {
			return fmt.Errorf("%s 不是定时任务（配置里没有写 job）", app)
		}
		if err := e.checkDeployer(s.t, "运行"); err != nil {
			return err
		}
		if s.t.Production && !e.Yes {
			if !e.confirmProduction(fmt.Sprintf("现在运行 %s 上的定时任务 %s？", s.t.Name, app), []string{s.t.Name}) {
				return ErrCanceled
			}
		}
		return s.callData("runjob", &proto.Request{Apps: specs}, &out)
	})
	return out, err
}

// Releases 各应用的版本。
func (e *Engine) Releases(target string, names []string) ([]proto.AppReleases, error) {
	var out []proto.AppReleases
	err := e.withSession(target, names, func(s *session, specs []proto.AppSpec) error {
		return s.callData("releases", &proto.Request{Apps: specs}, &out)
	})
	return out, err
}

// Rollback 回滚一个应用到 to（空 = 上一个可用版本；legacy = 接管前）。
func (e *Engine) Rollback(target, app, to string) error {
	return e.RollbackReviewed(target, app, to, nil)
}

// RollbackReviewed binds the rollback to the version inspected by the approver.
// The remote agent checks it while holding the deployment lock.
func (e *Engine) RollbackReviewed(target, app, to string, current *string) error {
	return e.withSession(target, []string{app}, func(s *session, specs []proto.AppSpec) error {
		if len(specs) != 1 {
			return fmt.Errorf("回滚一次只能指定一个应用")
		}
		if err := e.checkDeployer(s.t, "回滚"); err != nil {
			return err
		}
		if (s.t.NeedConfirm() || s.t.Production) && !e.Yes {
			dest := to
			if dest == "" {
				dest = "上一个可用版本"
			}
			prod := []string{}
			if s.t.Production {
				prod = append(prod, s.t.Name)
			}
			if !e.confirmProduction(fmt.Sprintf("回滚 %s@%s 到 %s？", specs[0].Name, s.t.Name, dest), prod) {
				return ErrCanceled
			}
		}
		e.Rep.Step("回滚 %s", specs[0].Name)
		start := time.Now()
		var out proto.AppOutcome
		err := s.callData("rollback", &proto.Request{Apps: specs, To: to, ExpectCurrent: current}, &out)
		e.notifyRollback(s.t, specs[0].Name, out.Release, start, err)
		return err
	})
}

// RollbackPreview resolves the exact destination using the agent's ordering.
func (e *Engine) RollbackPreview(target, app, to string) (current, destination string, err error) {
	reports, err := e.Releases(target, []string{app})
	if err != nil {
		return "", "", err
	}
	if len(reports) != 1 {
		return "", "", fmt.Errorf("无法确认应用 %s 的版本", app)
	}
	return resolveRollbackPreview(reports[0], to)
}

func resolveRollbackPreview(report proto.AppReleases, to string) (current, destination string, err error) {
	for _, r := range report.Releases {
		if r.Current {
			current = r.ID
			break
		}
	}
	if to == "" && report.Previous != nil {
		to = *report.Previous
		if to == "" {
			if report.Legacy {
				return current, "legacy", nil
			}
			return "", "", fmt.Errorf("没有可回滚的版本")
		}
	}
	if to == current && to != "" {
		return "", "", fmt.Errorf("%s 就是当前版本", to)
	}
	if to != "" {
		for _, r := range report.Releases {
			if !r.Failed && r.ID == to {
				return current, r.ID, nil
			}
		}
		if report.Legacy && to == "legacy" {
			return current, "legacy", nil
		}
		return "", "", fmt.Errorf("没有可回滚的版本")
	}
	// 兼容未携带前驱的旧 agent，使用返回的新 → 旧排序，取 current 之后首个未失败版本（兼容同秒部署）
	seenCurrent := current == ""
	for _, r := range report.Releases {
		if !seenCurrent {
			if r.Current || r.ID == current {
				seenCurrent = true
			}
			continue
		}
		if !r.Failed {
			return current, r.ID, nil
		}
	}
	if report.Legacy {
		return current, "legacy", nil
	}
	return "", "", fmt.Errorf("没有可回滚的版本")
}

// History 服务器上的部署历史。
func (e *Engine) History(target string, names []string, limit int) ([]proto.HistoryEntry, error) {
	var out []proto.HistoryEntry
	err := e.withSession(target, names, func(s *session, specs []proto.AppSpec) error {
		if len(names) == 0 {
			specs = nil
		}
		return s.callData("history", &proto.Request{Apps: specs, Limit: limit}, &out)
	})
	return out, err
}

// HistoryPage 按条件分页读服务器上的部署历史（新的在前，带符合条件的总条数）。
func (e *Engine) HistoryPage(target string, names []string, q proto.HistoryQuery) (*proto.HistoryPage, error) {
	if !q.Since.IsZero() && !q.Until.IsZero() && q.Since.After(q.Until) {
		return nil, fmt.Errorf("开始时间不能晚于结束时间")
	}
	t, err := e.File.Target(target)
	if err != nil {
		return nil, err
	}
	s, err := e.connect(t)
	if err != nil {
		return nil, err
	}
	defer s.close()
	// 应用名是历史记录里的筛选值，也可以查已经从项目配置里移除的应用。
	q.Apps = names
	var out proto.HistoryPage
	err = s.callData("history", &proto.Request{HistoryQuery: &q}, &out)
	return &out, err
}

// QueryHistory 保持现有调用方的数组响应，带分页或筛选条件时返回 HistoryPage。
func (e *Engine) QueryHistory(target string, names []string, q proto.HistoryQuery, page bool) (any, error) {
	if page || q.NeedsPage() {
		return e.HistoryPage(target, names, q)
	}
	return e.History(target, names, q.Limit)
}

// HostKey 取目标的主机公钥（ferry trust，支持经跳板机或代理连接）。
func (e *Engine) HostKey(target string) (*config.Target, ssh.PublicKey, error) {
	t, err := e.File.Target(target)
	if err != nil {
		return nil, nil, err
	}
	if !t.Jump.Empty() || strings.TrimSpace(t.Proxy) != "" {
		o := e.dialOptions(t, e.credentials(t))
		k, err := remote.ScanHostKeyWithOptions(e.ctx(), o)
		return t, k, err
	}
	k, err := remote.ScanHostKey(t.Host, t.Port)
	return t, k, err
}

// LogOptions 查看日志的选项。
type LogOptions struct {
	Lines        int
	Follow       bool   // 持续输出（只用于当前运行）
	File         bool   // 看日志文件（Path，默认 diagLogs 的第一个）；否则看 journald
	Path         string // 相对 shared；可以有通配符（看最近修改的那个）
	Service      string // 仅 type: compose：按子服务名查看容器日志
	Around       int    // 看第 Around 行附近（搜索结果点进来）
	AroundOffset int64  // 按字节偏移直接定位（O(1) Seek，优先用于普通大日志文件）
	// 以往的运行：Release 为版本，Run 为归档名（空 = 该版本最近一次）。都为空 = 当前运行
	Release, Run string
	// Loaded 最后几行都输出了、开始持续输出前调用（桌面版据此不再显示「读取中」）
	Loaded func()
}

// Logs 输出应用日志。当前运行：journald 从这次运行开始的部分，或日志文件（可持续输出）；
// 以往的运行：journald 在那次运行期间的部分，或归档里的日志文件。
// 选运行、取最后几行都在服务器上一次做完（agent 的 logtail），网络慢时不用来回好几趟；持续输出时再接着看。
func (e *Engine) Logs(target, app string, o LogOptions, out io.Writer, stop <-chan struct{}) error {
	return e.withSession(target, []string{app}, func(s *session, specs []proto.AppSpec) error {
		sp := specs[0]
		if sp.Type == proto.TypeStatic && sp.Unit == "" && sp.NginxInstance == "" {
			return fmt.Errorf("%s 是静态应用，没有服务日志", sp.Name)
		}
		if sp.NginxInstance != "" {
			o.File = true
		}
		svc := strings.TrimSpace(o.Service)
		if svc != "" {
			if o.File {
				return fmt.Errorf("指定 service 查看 Compose 子服务日志时不能同时指定日志文件")
			}
			if sp.Type != proto.TypeCompose || sp.Compose == nil {
				return fmt.Errorf("%s 不是 Docker Compose 应用，不能指定 service", sp.Name)
			}
		}
		if o.Lines <= 0 {
			o.Lines = 200
		}
		req := &proto.Request{Apps: specs, LogRelease: o.Release, LogRun: o.Run, LogJournal: !o.File, LogFile: o.Path,
			LogService: svc, Lines: o.Lines, Around: o.Around, AroundOffset: o.AroundOffset, LogFollow: o.Follow}
		want := o.Path // 要看的文件（可能有通配符）
		if o.File && o.Path == "" {
			if len(sp.DiagLogs) == 0 {
				return fmt.Errorf("%s 没有配置 diagLogs，请指定日志文件", sp.Name)
			}
			req.LogDiag, want = sp.DiagLogs[0], sp.DiagLogs[0]
		}
		var t proto.LogTail
		if err := s.callData("logtail", req, &t); err != nil {
			return err
		}
		if t.Stream { // diagLogs 不在应用目录下、要持续看的文件有通配符或还不存在：直接 tail
			fo := o
			fo.Follow = o.Follow && t.Run.Current && o.Around == 0 && o.AroundOffset == 0 && !isGz(t.Path)
			if fo.Follow && o.Loaded != nil {
				o.Loaded()
			}
			return s.streamPriv(followCmd(fo, t.Path), out, fo.Follow, stop)
		}
		switch {
		case (o.Around > 0 || o.AroundOffset > 0) && t.Text.First > 0: // 已知起始行号：界面据此标行号与高亮
			fmt.Fprintf(out, "==> %s 第 %d 行起\n", t.Text.File, t.Text.First)
		case o.AroundOffset > 0 && t.Text.Highlight > 0: // 超大文件按字节偏移定位：传递相对高亮行序号
			fmt.Fprintf(out, "==> %s 偏移 %d 高亮第 %d 行\n", t.Text.File, o.AroundOffset, t.Text.Highlight)
		case o.File && strings.ContainsAny(want, "*?[") && t.Text.File != "":
			fmt.Fprintf(out, "==> %s\n", t.Text.File) // 通配符匹配到的文件
		}
		for _, l := range t.Text.Lines {
			fmt.Fprintln(out, l)
		}
		if t.Follow == "" {
			return nil
		}
		if o.Loaded != nil {
			o.Loaded()
		}
		return s.streamPriv(t.Follow, out, true, stop)
	})
}

func isGz(p string) bool { return strings.HasSuffix(strings.ToLower(p), ".gz") }

// followCmd 看日志文件末尾（持续输出时跟着看）。file 有通配符时看最近修改的那个；
// 持续输出时每 5 秒看一次有没有更新的文件（按天切分的日志到了第二天换新文件），有就换过去从头接着输出。
func followCmd(o LogOptions, file string) string {
	if !strings.ContainsAny(file, "*?[") {
		cmd := fmt.Sprintf("tail -n %d", o.Lines)
		if o.Follow {
			cmd += " -F"
		}
		if isGz(file) {
			return fmt.Sprintf("sh -c %s", shQuote(fmt.Sprintf("gzip -dc -- %s | tail -n %d", shQuote(file), o.Lines)))
		}
		return cmd + " -- " + shQuote(file)
	}
	newest := "ls -1t -- " + shGlob(file) +
		" 2>/dev/null | grep -vE '(^|/)(\\.ferry-secrets\\.env|\\.ferry-compose-runtime\\.env)(\\.tmp-[^/]*)?$' | head -n 1"
	if !o.Follow {
		return "sh -c " + shQuote(fmt.Sprintf(`f=$(%s); [ -n "$f" ] || { printf '没有匹配 %%s 的日志文件\n' %s >&2; exit 1; }; printf '==> %%s\n' "$f"; tail -n %d -- "$f"`, newest, shQuote(file), o.Lines))
	}
	script := fmt.Sprintf(`cur=; pid=
trap '[ -n "$pid" ] && kill "$pid" 2>/dev/null' EXIT INT TERM HUP
newest() { %s; }
cur=$(newest)
if [ -n "$cur" ]; then printf '==> %%s\n' "$cur"; tail -n %d -F -- "$cur" & pid=$!; else printf '还没有匹配 %%s 的日志文件，出现后自动显示\n' %s; fi
while sleep 5; do
  f=$(newest)
  if [ -n "$f" ] && [ "$f" != "$cur" ]; then
    [ -n "$pid" ] && kill "$pid" 2>/dev/null
    printf '==> 换到新的日志文件：%%s\n' "$f"
    cur=$f; tail -n +1 -F -- "$cur" & pid=$!
  fi
done`, newest, o.Lines, shQuote(file))
	return "sh -c " + shQuote(script)
}

// shGlob 给 sh 用的通配符路径：通配符（含安全字符类 [...]）以外的部分加单引号，杜绝元字符注入。
func shGlob(p string) string {
	var b strings.Builder
	var lit strings.Builder
	flush := func() {
		if lit.Len() > 0 {
			b.WriteString(shQuote(lit.String()))
			lit.Reset()
		}
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '*' || c == '?' {
			flush()
			b.WriteByte(c)
			continue
		}
		if c == '[' {
			if end := safeGlobClassEnd(p, i); end > i {
				flush()
				b.WriteString(p[i : end+1])
				i = end
				continue
			}
		}
		lit.WriteByte(c)
	}
	flush()
	return b.String()
}

func safeGlobClassEnd(p string, start int) int {
	for i := start + 1; i < len(p); i++ {
		c := p[i]
		if c == ']' {
			if i == start+1 {
				return -1
			}
			return i
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '!' || c == '^' || c == ',' || c == ':' {
			continue
		}
		return -1
	}
	return -1
}

// SearchOptions 搜索日志。
type SearchOptions struct {
	Release, Run string // 哪次运行（都为空 = 当前运行）
	Journal      bool   // 搜服务输出（journald）；否则搜日志文件
	Path         string // 只搜这个文件（可以有通配符）；空 = 这次运行的全部日志文件
	Service      string // 仅 type: compose：只搜这个子服务的容器日志
	DiagLog      bool   // 搜 diagLogs 的第一个文件
	Keyword      string
	Case         bool // 区分大小写
	Context      int  // 每条结果带前后几行
	Limit        int  // 最多几条
	All          bool // 搜完整的日志文件（默认每个大文件只搜最近 128MB）
}

// SearchLogs 在应用的日志里找包含关键字的行。
func (e *Engine) SearchLogs(target, app string, o SearchOptions) (*proto.LogSearch, error) {
	var out proto.LogSearch
	err := e.withSession(target, []string{app}, func(s *session, specs []proto.AppSpec) error {
		sp := specs[0]
		if sp.Type == proto.TypeStatic && sp.Unit == "" && sp.NginxInstance == "" {
			return fmt.Errorf("%s 是静态应用，没有服务日志", sp.Name)
		}
		if sp.NginxInstance != "" {
			o.Journal = false
		}
		if o.Limit <= 0 {
			o.Limit = 300
		}
		if svc := strings.TrimSpace(o.Service); svc != "" {
			if !o.Journal {
				return fmt.Errorf("指定 service 搜索 Compose 子服务日志时不能同时指定 source=file")
			}
			if sp.Type != proto.TypeCompose || sp.Compose == nil || strings.TrimSpace(sp.Compose.Project) == "" {
				return fmt.Errorf("%s 不是 Docker Compose 应用，不能指定 service", sp.Name)
			}
			if !reComposeSvcName.MatchString(svc) {
				return fmt.Errorf("Compose 子服务名无效：%q", svc)
			}
			if len(sp.Compose.AllServices) > 0 && !slices.Contains(sp.Compose.AllServices, svc) {
				return fmt.Errorf("Compose 应用 %s 中没有子服务 %q（可用：%s）", sp.Name, svc, strings.Join(sp.Compose.AllServices, "、"))
			}
			if o.Release != "" || o.Run != "" {
				return fmt.Errorf("按子服务搜索容器日志仅支持当前运行版本；搜索历史运行日志请不指定 service")
			}
			var runs []proto.LogRun
			_ = s.callData("logruns", &proto.Request{Apps: specs, LogJournal: true}, &runs)
			cmd := composeSearchCmd(sp.Compose.Project, svc, runs, o)
			var buf strings.Builder
			if err := s.streamPriv("sh -c "+shQuote(cmd), &buf, false, e.ctx().Done()); err != nil {
				return err
			}
			if e.ctx().Err() != nil {
				return ErrCanceled
			}
			out = parseGrep(buf.String(), min(max(o.Context, 0), 10))
			for i := range out.Matches {
				out.Matches[i].File = svc
			}
			if len(out.Matches) > o.Limit {
				out.Matches, out.Truncated = out.Matches[:o.Limit], true
			}
			return nil
		}
		if o.DiagLog && o.Path == "" {
			if len(sp.DiagLogs) == 0 {
				return fmt.Errorf("%s 没有配置 diagLogs，请指定日志文件", sp.Name)
			}
			rel, ok := logRel(appDirOf(sp, s.t.Root), proto.LogRun{}, sp.DiagLogs[0])
			if !ok {
				return fmt.Errorf("diagLogs 的 %s 不在应用目录的 running/ 或 data/ 下：用 --log 指定日志文件", sp.DiagLogs[0])
			}
			o.Path = rel
		}
		if !o.Journal {
			return s.callData("loggrep", &proto.Request{Apps: specs, LogRelease: o.Release, LogRun: o.Run, LogFile: o.Path,
				Grep: o.Keyword, GrepCase: o.Case, GrepContext: o.Context, GrepAll: o.All, Lines: o.Limit}, &out)
		}
		// 服务输出：定向读取本次或指定运行的时间范围（LogJournal=true 避免全量扫描历史归档目录），交给服务器上的 grep，并透传取消信号。
		var runs []proto.LogRun
		if err := s.callData("logruns", &proto.Request{Apps: specs, LogJournal: true, LogRelease: o.Release, LogRun: o.Run}, &runs); err != nil {
			return err
		}
		var run *proto.LogRun
		for i, r := range runs {
			if (o.Release == "" && o.Run == "" && r.Current) || (o.Release != "" && r.Release == o.Release && !r.Current && (o.Run == "" || r.ID == o.Run)) {
				run = &runs[i]
				break
			}
		}
		ctxLines := min(max(o.Context, 0), 10)
		cmd := journalSearchCmd(sp.Unit, run, o)
		var buf strings.Builder
		if err := s.streamPriv("sh -c "+shQuote(cmd), &buf, false, e.ctx().Done()); err != nil {
			return err
		}
		if e.ctx().Err() != nil {
			return ErrCanceled
		}
		out = parseGrep(buf.String(), ctxLines)
		if len(out.Matches) > o.Limit {
			out.Matches, out.Truncated = out.Matches[:o.Limit], true
		}
		return nil
	})
	return &out, err
}

func composeSearchCmd(project, svc string, runs []proto.LogRun, o SearchOptions) string {
	cmd := fmt.Sprintf("docker compose -p %s logs --no-color --timestamps", shQuote(project))
	for _, r := range runs {
		if r.Current && !r.Start.IsZero() {
			cmd += " --since " + shQuote(r.Start.Truncate(time.Second).UTC().Format(time.RFC3339))
			break
		}
	}
	cmd += " -- " + shQuote(svc) + " 2>&1"
	return appendGrepPipe(cmd, o)
}

func journalSearchCmd(unit string, run *proto.LogRun, o SearchOptions) string {
	cmd := fmt.Sprintf("journalctl -u %s --no-pager -o short-iso", shQuote(unit))
	hasSince := run != nil && !run.Start.IsZero()
	if hasSince {
		cmd += " --since " + journalTime(run.Start)
	}
	if run != nil && !run.End.IsZero() {
		cmd += " --until " + journalTime(run.End)
	}
	// 无开始时间边界且未要求全量检索时，限制最近 20 万行（不与 --since 混用以兼容老版 systemd 219）
	if !o.All && !hasSince {
		cmd += " -n 200000"
	}
	return appendGrepPipe(cmd, o)
}

func appendGrepPipe(cmd string, o SearchOptions) string {
	flags := "-F"
	if !o.Case {
		flags += " -i"
	}
	ctx := min(max(o.Context, 0), 10)
	if ctx > 0 {
		flags += fmt.Sprintf(" -C %d", ctx)
	}
	limit := o.Limit
	if limit <= 0 {
		limit = 300
	}
	return cmd + fmt.Sprintf(" | grep %s -n -m %d -e %s; true", flags, limit+1, shQuote(o.Keyword))
}

// parseGrep grep -n（-C）的输出：匹配行为「行号:内容」，上下文为「行号-内容」，各组之间是「--」。
func parseGrep(text string, ctx int) proto.LogSearch {
	out := proto.LogSearch{Matches: []proto.LogMatch{}, Files: 1}
	var pending []string // 还没归属的上下文行
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		if l == "--" || l == "" {
			pending = nil
			continue
		}
		i := strings.IndexAny(l, ":-")
		if i <= 0 {
			continue
		}
		if _, err := strconv.Atoi(l[:i]); err != nil {
			continue
		}
		body := l[i+1:]
		if l[i] == ':' {
			m := proto.LogMatch{Text: body, Before: pending}
			pending = nil
			out.Matches = append(out.Matches, m)
			continue
		}
		// 上下文：属于上一条结果的「后面」还没满就放进去，否则是下一条的「前面」
		if n := len(out.Matches); n > 0 && len(out.Matches[n-1].After) < ctx && pending == nil {
			out.Matches[n-1].After = append(out.Matches[n-1].After, body)
			continue
		}
		pending = append(pending, body)
		if len(pending) > ctx {
			pending = pending[1:]
		}
	}
	return out
}

// appDirOf 应用在服务器上的目录。
// logRel 日志文件 p 相对这次运行的日志目录的路径。日志目录里的路径都以 logs/… 开头：
// 当前运行在 running（p 为 running/logs/…，以前叫 current）或 data（data/logs/…，以前的 shared/logs/…）；
// 以前的运行两种都可能（data 下的切换时移进了版本目录）。
func logRel(appDir string, run proto.LogRun, p string) (string, bool) {
	runDir, cur := path.Join(appDir, "running"), path.Join(appDir, "current")
	data, shared := path.Join(appDir, "data"), path.Join(appDir, "shared")
	// 还没换成新结构的应用改成新写法（${logs}）时，当前运行仍在 shared/logs：running/logs/… 也按 logs/… 找
	pres := []string{runDir, cur, data, shared}
	if run.Current && run.Dir != "" {
		pres = append([]string{run.Dir}, pres...)
	}
	for _, pre := range pres {
		if r, ok := strings.CutPrefix(p, pre+"/"); ok {
			return r, true
		}
	}
	return "", false
}

func appDirOf(sp proto.AppSpec, targetRoot string) string {
	root := sp.Root
	if root == "" {
		root = targetRoot
	}
	return path.Join(root, "apps", sp.Name)
}

// LogRuns 应用的运行日志：当前运行与各版本归档的。
func (e *Engine) LogRuns(target, app string) ([]proto.LogRun, error) {
	var out []proto.LogRun
	err := e.withSession(target, []string{app}, func(s *session, specs []proto.AppSpec) error {
		if specs[0].Type == proto.TypeStatic && specs[0].Unit == "" && specs[0].NginxInstance == "" {
			return fmt.Errorf("%s 是静态应用，没有服务日志", specs[0].Name)
		}
		return s.callData("logruns", &proto.Request{Apps: specs}, &out)
	})
	return out, err
}

// journalTime journalctl 的时间参数：精确到微秒的 @秒数（只到秒时，同一秒里相邻运行的输出会混进来）。
func journalTime(t time.Time) string {
	return fmt.Sprintf("@%d.%06d", t.Unix(), t.Nanosecond()/1000)
}

// Software 服务器上已有的软件（只读查看）。
func (e *Engine) Software(target string) (*proto.SoftwareReport, error) {
	t, err := e.File.Target(target)
	if err != nil {
		return nil, err
	}
	s, err := e.connect(t)
	if err != nil {
		return nil, err
	}
	defer s.close()
	var out proto.SoftwareReport
	if err := s.callData("software", &proto.Request{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// nameConfirmer 能要求输入文字确认的输出（终端）。
type nameConfirmer interface {
	ConfirmName(prompt, want string) bool
}

// ConfirmProduction 对含生产目标的操作要求输入目标名确认（供命令行多目标操作复用）。
func (e *Engine) ConfirmProduction(prompt string, prod []string) bool {
	return e.confirmProduction(prompt, prod)
}

// confirmProduction 有生产服务器（prod 不为空）时要输入服务器名（多台用逗号连起来）才执行；没有时按普通的 y/n 确认。
// 输出不支持输入文字时（如 --json）退回 y/n。
func (e *Engine) confirmProduction(prompt string, prod []string) bool {
	if len(prod) == 0 {
		return e.Rep.Confirm(prompt)
	}
	nc, ok := e.Rep.(nameConfirmer)
	if !ok {
		return e.Rep.Confirm(prompt)
	}
	return nc.ConfirmName(prompt+"\n"+strings.Join(prod, "、")+" 是生产服务器，会影响线上业务。", strings.Join(prod, ","))
}
