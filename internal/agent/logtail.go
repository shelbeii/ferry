package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// logtail 打开日志时要的东西一次给齐：选中的运行、服务输出或日志文件的最后几行、持续输出从哪里接着看。
// 以前是 ferry 一条一条地问（列运行、取最新一条、倒着取最后几行），网络慢时每条都要等一个来回。
func (a *Agent) logtail() int {
	if len(a.req.Apps) != 1 {
		return a.result(proto.CodeBadInput, "一次只能查看一个应用的日志", nil)
	}
	s := &a.req.Apps[0]
	n := a.req.Lines
	if n <= 0 {
		n = 200
	}
	n = min(n, maxLogLines)
	run, err := a.pickRun(s, a.req.LogRelease, a.req.LogRun)
	if err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	out := proto.LogTail{Run: run, Text: proto.LogText{Lines: []string{}}}
	follow := a.req.LogFollow && run.Current

	if svc := strings.TrimSpace(a.req.LogService); svc != "" {
		if !a.req.LogJournal || a.req.LogFile != "" {
			return a.result(proto.CodeBadInput, "指定 service 查看 Compose 子服务日志时不能同时指定日志文件", nil)
		}
		tail, err := a.composeServiceTail(s, svc, run, n, follow)
		if err != nil {
			return a.result(proto.CodeBadInput, err.Error(), nil)
		}
		return a.result(proto.CodeOK, "", tail)
	}

	if a.req.LogJournal {
		sh := func(cmd string) (string, error) { return a.Sys.Shell(cmd+" 2>/dev/null", 2*time.Minute) }
		lines, cursor, err := journalTail(sh, s.Unit, run, n)
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		out.Text.Lines, out.Text.Truncated = lines, len(lines) >= n
		if follow {
			out.Follow = journalFollow(s.Unit, run, cursor)
		}
		return a.result(proto.CodeOK, "", out)
	}

	rel := a.req.LogFile
	if rel == "" {
		if a.req.LogDiag == "" {
			return a.result(proto.CodeBadInput, s.Name+" 没有配置 diagLogs，请指定日志文件", nil)
		}
		if isAppSecretsFile(a.req.LogDiag) {
			return a.result(proto.CodeBadInput, "应用密钥文件不能作为日志读取", nil)
		}
		r, ok := logRel(filepath.ToSlash(a.appDir(s.Name)), run, a.req.LogDiag)
		if !ok {
			if !validAbsLogPath(a.req.LogDiag) {
				return a.result(proto.CodeBadInput, "日志文件路径无效："+a.req.LogDiag, nil)
			}
			if err := validateExternalDiagLog(a.req.LogDiag); err != nil {
				return a.result(proto.CodeBadInput, err.Error(), nil)
			}
			if !run.Current {
				return a.result(proto.CodeFailed, fmt.Sprintf("diagLogs 的 %s 不在应用目录的 running/ 或 data/ 下，没有和版本放在一起", a.req.LogDiag), nil)
			}
			out.Stream, out.Path = true, a.req.LogDiag // 不在应用目录下：由 ferry 直接 tail
			return a.result(proto.CodeOK, "", out)
		}
		rel = r
	}
	if !validLogPath(rel) {
		return a.result(proto.CodeBadInput, "日志文件路径无效："+rel, nil)
	}
	if a.req.Around > 0 || a.req.AroundOffset > 0 || strings.HasSuffix(strings.ToLower(rel), ".gz") {
		follow = false // 看某一行/偏移附近、压缩的旧日志：不会再有新内容
	}
	if follow && run.Dir != "" {
		p := path.Join(run.Dir, rel)
		if isAppSecretsFile(p) {
			return a.result(proto.CodeBadInput, "应用密钥文件不能作为日志读取", nil)
		}
		if hasGlob(rel) {
			if err := validateLogGlobTargets(run.Dir, rel); err != nil {
				return a.result(proto.CodeBadInput, err.Error(), nil)
			}
			out.Stream, out.Path = true, p // 有通配符：按天切分的日志会换文件，由 ferry 的脚本跟着换
			return a.result(proto.CodeOK, "", out)
		}
		f, err := openRegular(run.Dir, filepath.FromSlash(rel))
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return a.result(proto.CodeBadInput, err.Error(), nil)
			}
			if err := validateLogPendingPath(run.Dir, rel); err != nil {
				return a.result(proto.CodeBadInput, err.Error(), nil)
			}
			out.Stream, out.Path = true, p // 还没有这个文件：tail -F 等它出现
			return a.result(proto.CodeOK, "", out)
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		text, err := tailEndCancel(f, st.Size(), n, a.canceled)
		if err != nil {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		out.Text = text
		out.Text.File = rel
		// 交由引擎经安全追踪循环（safe_log + O_NOFOLLOW/inode 复核）从断点继续读取，严禁下发裸 tail -F 命令。
		out.Stream, out.Path, out.FollowOffset = true, p, st.Size()+1
		return a.result(proto.CodeOK, "", out)
	}
	src, err := a.logSourceForRun(s, run)
	if err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	if out.Text, err = src.tailAt(rel, n, a.req.Around, a.req.AroundOffset, a.canceled); err != nil {
		return a.result(proto.CodeFailed, err.Error(), nil)
	}
	return a.result(proto.CodeOK, "", out)
}

// logSourceForRun 直接复用已定位好的 LogRun 构造 logSource，避免 logtail 重复扫目录。
func (a *Agent) logSourceForRun(s *proto.AppSpec, run proto.LogRun) (*logSource, error) {
	if run.Current {
		if run.Dir == "" {
			return nil, errors.New("还没有部署过")
		}
		return &logSource{Base: run.Dir, Files: run.Files, canceled: a.canceled, wrap: a.cancelable}, nil
	}
	if run.Dir != "" {
		return &logSource{Base: run.Dir, Files: run.Files, canceled: a.canceled, wrap: a.cancelable}, nil
	}
	dir := a.logsDir(s.Name, run.Release)
	if p := filepath.Join(dir, ".pending-"+run.ID); isDir(p) {
		return &logSource{Base: p, Files: run.Files, canceled: a.canceled, wrap: a.cancelable}, nil
	}
	return &logSource{TarGz: filepath.Join(dir, run.ID+".tar.gz"), Files: run.Files, canceled: a.canceled, wrap: a.cancelable}, nil
}

// pickRun 定向定位要看的那次运行：
// - release、id 都为空：仅读取当前运行元数据（不扫描任何历史版本目录）；
// - 指定 release：仅读取该版本的归档，不扫描其他历史版本。
func (a *Agent) pickRun(s *proto.AppSpec, release, id string) (proto.LogRun, error) {
	if release == "" && id == "" {
		cur := a.current(s.Name)
		if cur == "" {
			return proto.LogRun{Current: true, Files: []proto.LogFile{}}, nil // 还没部署过：只看服务输出
		}
		r := proto.LogRun{Release: cur, Current: true, Files: []proto.LogFile{}}
		if run := a.readRun(s.Name); run.Release == cur {
			r.Start = run.Start
		}
		base, dirs := a.currentLogs(s, cur)
		r.Dir = base
		// journald 模式只需 Start/Dir 元数据，无需 WalkDir 扫描磁盘日志文件
		if !a.req.LogJournal {
			r.Files, r.Size = listFiles(base, dirs)
			if r.Files == nil {
				r.Files = []proto.LogFile{}
			}
		}
		return r, nil
	}
	if release != "" && reID.MatchString(release) {
		for _, r := range a.archivedRuns(s.Name, release) {
			if id == "" || r.ID == id {
				return r, nil
			}
		}
	}
	if id != "" {
		return proto.LogRun{}, fmt.Errorf("没有版本 %s 以前运行的日志（%s）", release, id)
	}
	return proto.LogRun{}, fmt.Errorf("没有版本 %s 以前运行的日志", release)
}

// logRel diagLogs 里的绝对路径相对这次运行的日志目录的路径；不在应用目录的 running/、data/ 下时 ok 为 false。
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

// journalTail 服务输出（journald）在这次运行期间的最后 n 条，以及最新一条的游标（当前运行，持续输出从它之后接着看）。
// sh 在服务器上执行命令，返回标准输出。
//
// 老版本的 systemd（如 CentOS 7 的 219）定位起点时依次看：游标、--since（不倒着取时）、--until（倒着取时）、-n、-r。所以
//   - --since 加 -n：从 --since 往后取 N 条，不是最后 N 条；
//   - --until 加 -n（不倒着取）：先跳到最后 N 条再按 --until 筛，可能一条都不剩；
//   - -r 加 -n、没有 --until：先跳到倒数第 N 条再往前取，拿到的是倒数第 N～2N 条。
//
// 只有 -r 加 --until 在新老版本上都是从 --until 往前取 N 条、到 --since 为止，所以总是这样取，取回来再倒回正序。
// 当前运行没有结束时间：先取最新一条的游标和时间，倒着取的到那个时间为止
// （新版本不许 --since 和 --cursor 一起用，所以倒着取时用时间）。
func journalTail(sh func(cmd string) (string, error), unit string, run proto.LogRun, n int) ([]string, string, error) {
	if unit == "" {
		return nil, "", errors.New("没有服务单元")
	}
	journal := "journalctl -u " + shellQuote(unit) + " --no-pager"
	bounds := ""
	if !run.Start.IsZero() {
		bounds += " --since " + journalTime(run.Start)
	}
	until, cursor := run.End, ""
	if until.IsZero() {
		out, err := sh(journal + " -q -n 1 -o json")
		if err != nil {
			return nil, "", fmt.Errorf("读取服务输出失败：%v", err)
		}
		var last struct {
			Cursor string `json:"__CURSOR"`
			Time   string `json:"__REALTIME_TIMESTAMP"`
		}
		json.Unmarshal([]byte(strings.TrimSpace(out)), &last)
		usec, err := strconv.ParseInt(last.Time, 10, 64)
		if last.Cursor == "" || err != nil {
			return []string{}, "", nil // 这个服务还没有输出
		}
		// 历史最新日志早于本次运行起点：当前运行尚无新输出，返回空列表与空 cursor（使 journalFollow 自动按 --since 实时等待），
		// 绝不向 journalctl 传入 --since > --until 导致 exit 1。
		if !run.Start.IsZero() && time.UnixMicro(usec).Before(run.Start.Truncate(time.Microsecond)) {
			return []string{}, "", nil
		}
		cursor = last.Cursor
		until = time.UnixMicro(usec + 1) // 多给 1 微秒：不管到点算不算在内，最新一条都取到
	}
	if !run.Start.IsZero() && until.Before(run.Start.Truncate(time.Microsecond)) {
		return []string{}, "", nil
	}
	bounds += " --until " + journalTime(until)
	out, err := sh(fmt.Sprintf("%s -o short-iso -q -r -n %d%s", journal, n, bounds))
	if err != nil {
		return nil, "", fmt.Errorf("读取服务输出失败：%v", err)
	}
	lines := splitLines(reverseEntries(out))
	if lines == nil {
		lines = []string{}
	}
	return lines, cursor, nil
}

// journalFollow 持续输出服务输出的命令：从最新一条（cursor）之后接着看；还没有输出时从这次运行开始看。
func journalFollow(unit string, run proto.LogRun, cursor string) string {
	cmd := "journalctl -u " + shellQuote(unit) + " --no-pager -o short-iso -q -n all -f"
	if cursor != "" {
		return cmd + " --after-cursor " + shellQuote(cursor)
	}
	if !run.Start.IsZero() {
		cmd += " --since " + journalTime(run.Start)
	}
	return cmd
}

// journalTime journalctl 的时间参数：精确到微秒的 @秒数（只到秒时，同一秒里相邻运行的输出会混进来）。
func journalTime(t time.Time) string {
	return fmt.Sprintf("@%d.%06d", t.Unix(), t.Nanosecond()/1000)
}

// reverseEntries 把 journalctl -r 的输出倒回正序。一条有多行时后面几行以空白开头，跟着它那条一起挪。
func reverseEntries(text string) string {
	var entries []string
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		if l == "" {
			continue
		}
		if n := len(entries); n > 0 && (l[0] == ' ' || l[0] == '\t') {
			entries[n-1] += "\n" + l
			continue
		}
		entries = append(entries, l)
	}
	var b strings.Builder
	for i := len(entries) - 1; i >= 0; i-- {
		b.WriteString(entries[i])
		b.WriteByte('\n')
	}
	return b.String()
}

// validateLogPendingPath 校验尚未创建的日志路径的所有已存在父目录均无越界符号链接。
func validateLogPendingPath(base, rel string) error {
	clean := path.Clean(strings.TrimPrefix(rel, "./"))
	if !runtimeArchivePath(clean) {
		return errors.New("日志文件路径越界")
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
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
		st, err := root.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return errors.New("日志路径包含符号链接，拒绝跟随")
		}
		if i < len(parts)-1 && !st.IsDir() {
			return errors.New("日志父路径不是目录")
		}
	}
	return nil
}

// validateLogGlobTargets 校验通配符日志路径的静态前缀与全部中间通配目录均无符号链接，
// 且当前已匹配的普通文件均为位于 base 内的非密钥文件；与 logread.go:match / engine/ops.go 一致，安全跳过最终叶子轮转软链。
func validateLogGlobTargets(base, rel string) error {
	parts := strings.Split(rel, "/")
	var staticParts []string
	for _, p := range parts {
		if hasGlob(p) {
			break
		}
		staticParts = append(staticParts, p)
	}
	if len(staticParts) > 0 {
		if err := validateLogPendingPath(base, strings.Join(staticParts, "/")); err != nil {
			return err
		}
	}
	// 检查所有中间通配目录段（即使最终文件匹配为空，也不能放行如 logs/evil -> /etc 的符号链接目录）
	for i := len(staticParts); i < len(parts)-1; i++ {
		prefixPat := filepath.Join(base, filepath.FromSlash(strings.Join(parts[:i+1], "/")))
		dirs, err := filepath.Glob(prefixPat)
		if err != nil {
			return fmt.Errorf("日志通配符无效：%w", err)
		}
		for _, d := range dirs {
			st, lerr := os.Lstat(d)
			if lerr != nil {
				if errors.Is(lerr, os.ErrNotExist) {
					continue
				}
				return lerr
			}
			if st.Mode()&os.ModeSymlink != 0 {
				return errors.New("日志路径包含符号链接，拒绝跟随")
			}
		}
	}
	matches, err := filepath.Glob(filepath.Join(base, filepath.FromSlash(rel)))
	if err != nil {
		return fmt.Errorf("日志通配符无效：%w", err)
	}
	root, rerr := os.OpenRoot(base)
	if rerr != nil {
		if os.IsNotExist(rerr) {
			return nil
		}
		return rerr
	}
	defer root.Close()
	for _, m := range matches {
		if isAppSecretsFile(m) {
			return errors.New("应用密钥文件不能作为日志读取")
		}
		mr, err := filepath.Rel(base, m)
		if err != nil {
			return errors.New("日志文件不在日志目录里")
		}
		mrSlash := filepath.ToSlash(mr)
		if mrSlash == "" || mrSlash == "." || mrSlash == ".." || strings.HasPrefix(mrSlash, "../") {
			return errors.New("日志文件不在日志目录里")
		}
		if st, lerr := root.Lstat(mrSlash); lerr == nil && st.Mode()&os.ModeSymlink != 0 {
			// 安全跳过轮转软链（如 logs/current.log -> server-2026.log），避免阻断实时日志跟随。
			continue
		} else if errors.Is(lerr, os.ErrNotExist) {
			continue
		}
		f, err := openRegular(base, mr)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		f.Close()
	}
	return nil
}

// validateExternalDiagLog 校验应用目录之外的绝对路径 diagLogs（支持通配符）：
// 对静态祖先链使用 checkAncestorsNoUntrustedSymlink（允许 root 所有且不可写的系统/数据盘软链，如 /var/log -> /mnt/data/log 与 macOS /var -> /private/var），
// 拒绝任何非 root 或可写父目录内的符号链接、中间通配符软链目录及应用密钥文件；通配符展开时跳过叶子轮转软链。
func validateExternalDiagLog(p string) error {
	if isAppSecretsFile(p) {
		return errors.New("应用密钥文件不能作为日志读取")
	}
	native := filepath.Clean(filepath.FromSlash(p))
	parentDir := filepath.Dir(native)
	staticParent := parentDir
	for hasGlob(staticParent) {
		up := filepath.Dir(staticParent)
		if up == staticParent {
			break
		}
		staticParent = up
	}
	if !hasGlob(staticParent) {
		anc := staticParent
		for anc != filepath.Dir(anc) {
			if _, serr := os.Lstat(anc); serr == nil {
				break
			} else if !errors.Is(serr, os.ErrNotExist) {
				return serr
			}
			anc = filepath.Dir(anc)
		}
		if err := checkAncestorsNoUntrustedSymlink(anc); err != nil {
			return fmt.Errorf("日志路径包含不可信符号链接，拒绝跟随：%w", err)
		}
		if realAnc, rerr := filepath.EvalSymlinks(anc); rerr == nil {
			if err := checkAncestorsNoUntrustedSymlink(realAnc); err != nil {
				return fmt.Errorf("日志路径包含不可信符号链接，拒绝跟随：%w", err)
			}
		}
	}
	if hasGlob(parentDir) {
		relMid, rerr := filepath.Rel(staticParent, parentDir)
		if rerr == nil && relMid != "." && relMid != ".." {
			cur := staticParent
			for _, seg := range strings.Split(filepath.ToSlash(relMid), "/") {
				cur = filepath.Join(cur, seg)
				if !hasGlob(cur) {
					continue
				}
				dirs, err := filepath.Glob(cur)
				if err != nil {
					return fmt.Errorf("日志通配符无效：%w", err)
				}
				for _, d := range dirs {
					if st, lerr := os.Lstat(d); lerr == nil && st.Mode()&os.ModeSymlink != 0 {
						return errors.New("日志路径包含符号链接，拒绝跟随")
					}
				}
			}
		}
	}
	if hasGlob(native) {
		matches, err := filepath.Glob(native)
		if err != nil {
			return fmt.Errorf("日志通配符无效：%w", err)
		}
		for _, m := range matches {
			if isAppSecretsFile(m) {
				return errors.New("应用密钥文件不能作为日志读取")
			}
			st, lerr := os.Lstat(m)
			if lerr != nil {
				if errors.Is(lerr, os.ErrNotExist) {
					continue
				}
				return lerr
			}
			if st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if err := validateExternalLogFile(m); err != nil {
				return err
			}
		}
		return nil
	}
	return validateExternalLogFile(native)
}

func validateExternalLogFile(p string) error {
	if isAppSecretsFile(p) {
		return errors.New("应用密钥文件不能作为日志读取")
	}
	st, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return errors.New("日志路径包含符号链接，拒绝跟随")
	}
	if !st.Mode().IsRegular() {
		return errors.New("不是普通文件")
	}
	if realP, rerr := filepath.EvalSymlinks(p); rerr == nil && isAppSecretsFile(realP) {
		return errors.New("应用密钥文件不能作为日志读取")
	}
	return nil
}

// safeRealSubdir 确认 data/d 及其全部中间目录均为真实目录（不含符号链接），避免 rotateLogs 跟随中间软链。
func safeRealSubdir(data, d string) bool {
	if d == "" || d == "." || strings.Contains(d, "\\") || path.IsAbs(d) {
		return false
	}
	clean := path.Clean(strings.TrimPrefix(d, "./"))
	if !runtimeArchivePath(clean) {
		return false
	}
	root, err := os.OpenRoot(data)
	if err != nil {
		return false
	}
	defer root.Close()
	cur := ""
	for _, part := range strings.Split(clean, "/") {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		st, err := root.Lstat(cur)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return false
		}
	}
	return true
}
