package engine

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/auditpage"
	"github.com/captain/ferry/internal/jsonlines"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
)

// 审计记录：agent 管不到的改动（终端、文件页、数据库客户端）由这里发给服务器上的 agent 记下（audit 命令，写
// <ferryDir>/audit.jsonl 和 syslog）；这台电脑上也留一份（<数据目录>/audit.jsonl）。改动服务器的 agent 命令
// （部署、软件、防火墙……）agent 自己记，这里只记一份到本机。
// 写不上不影响操作本身（只提醒一次）：记录很要紧，但不能因为它让人没法救火。

// processSession 这次运行的 Ferry 的会话号（桌面版开着期间不变），终端在后面加序号。
var processSession = func() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}()

var termSeq atomic.Int32

// auditEntry 填好操作人、项目、目标的一条。
func (s *session) auditEntry(kind, object, detail string, err error) proto.AuditEntry {
	e := proto.AuditEntry{
		Time: time.Now(), Actor: s.e.actor(), Project: s.e.File.Project, Target: s.t.Name, Host: s.t.Host,
		Session: processSession, Kind: kind, Object: object, Detail: detail, Result: "ok",
	}
	if err != nil {
		e.Result, e.Error = "failed", err.Error()
	}
	return e
}

// audit 记一条：服务器上（有 agent 时写 audit.jsonl + syslog，只登录的「新建连接」只写 syslog）和这台电脑上。
// 本机始终同步落盘；在常驻连接池（ferry serve / MCP）下远端审计走后台异步协程（不阻塞前端主路径），
// 并在 Pool.Close() 时等待收尾；一次性 CLI 模式仍同步写完以免进程提前退出。
func (s *session) audit(e proto.AuditEntry) {
	saveLocalAudit(e)
	if s.e != nil && s.e.Pool != nil && s.conn != nil {
		eng := *s.e
		eng.Rep = quietReporter{}
		sc := &session{conn: s.conn, e: &eng, t: s.t, release: func() {}, agent: s.agent, arch: s.arch}
		if s.e.Pool.goAudit(s.conn, func() { sc.writeRemoteAudit(e, false) }) {
			return
		}
	}
	s.writeRemoteAudit(e, true)
}

func (s *session) writeRemoteAudit(e proto.AuditEntry, warnUser bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if s.agent != "" {
		eng := *s.e
		eng.Ctx = ctx
		eng.Rep = quietReporter{}
		sc := &session{conn: s.conn, e: &eng, t: s.t, release: func() {}, agent: s.agent, arch: s.arch}
		remoteEntry := e
		remoteEntry.Host = ""
		if err := sc.callData("audit", &proto.Request{Audit: &remoteEntry}, nil); err == nil {
			return
		}
	}
	msg := fmt.Sprintf("%s %s %s [%s]", e.Actor, proto.AuditKindText(e.Kind), e.Object, e.Result)
	if e.Identity != "" {
		msg += " [" + e.Identity + "]"
	}
	// A login session can use the system logger without bootstrapping the agent.
	// Keep a bounded record so the remote audit view can still find the event.
	e.Host = ""
	e.Source = "journal"
	e.Detail = string([]rune(e.Detail)[:min(len([]rune(e.Detail)), 240)])
	e.Error = string([]rune(e.Error)[:min(len([]rune(e.Error)), 240)])
	if raw, encErr := json.Marshal(e); encErr == nil && len(raw) <= 3500 {
		msg += proto.AuditJournalMarker + base64.RawStdEncoding.EncodeToString(raw)
	}
	res, logErr := s.c.RunContext(ctx, "logger -t ferry-audit -- "+shQuote(strings.TrimSpace(msg)), nil, nil)
	if logErr == nil && res.Code != 0 {
		logErr = fmt.Errorf("logger 退出码 %d：%s", res.Code, strings.TrimSpace(res.Stderr))
	}
	if logErr != nil && warnUser {
		s.e.warnAuditOnce(logErr)
	}
}

var auditWarned sync.Map

// warnAuditOnce 每台服务器只提醒一次。
func (e *Engine) warnAuditOnce(err error) {
	if e.Rep == nil {
		return
	}
	if _, dup := auditWarned.LoadOrStore(err.Error(), true); dup {
		return
	}
	e.Rep.Warn("审计记录没写到服务器上（只记在了这台电脑上）：%v", err)
}

// quietReporter 写审计记录时不输出东西。
type quietReporter struct{}

func (quietReporter) Step(string, ...any)           {}
func (quietReporter) Info(string, ...any)           {}
func (quietReporter) Warn(string, ...any)           {}
func (quietReporter) Error(string, ...any)          {}
func (quietReporter) Event(string, proto.Event)     {}
func (quietReporter) Progress(string, int64, int64) {}
func (quietReporter) BuildOutput() io.Writer        { return io.Discard }
func (quietReporter) Confirm(string) bool           { return false }
func (quietReporter) Secret(string) (string, bool)  { return "", false }

// withChange 像 withClient，做完再记一条审计（kind、object、detail）。要传的文件已经存在（还没改动）时不记。
func (e *Engine) withChange(target, kind, object, detail string, fn func(*session, *remote.FileClient) error) error {
	return e.withChangeDetail(target, kind, object, func() string { return detail }, fn)
}

// 上传清单在传输过程中确定，结束后再生成审计说明可避免提前重复遍历目录。
func (e *Engine) withChangeDetail(target, kind, object string, detail func() string, fn func(*session, *remote.FileClient) error) error {
	t, err := e.File.Target(target)
	if err != nil {
		return err
	}
	s, err := e.connectSSH(t)
	if err != nil {
		return err
	}
	defer s.close()
	stopProbe := e.startFileOpProbe(s)
	f, releaseFiles, err := s.fileClient(e.FileSudo)
	if err == nil {
		var opErr error
		defer func() { releaseFiles(opErr != nil && !isBenignFileErr(opErr)) }()
		opErr = fn(s, f)
		err = opErr
	}
	stopProbe()
	if err != nil && !s.c.Alive() {
		s.broken.Store(true)
	}
	err = s.explainFileError(err)
	var exists *ExistsError
	if !errors.As(err, &exists) {
		entry := s.auditEntry(kind, object, detail(), err)
		entry.Identity = s.fileIdentity
		if err == nil && kind == "file-save" && e.Pool == nil {
			e.Rep.Step("文件已写入，正在记录审计")
		}
		s.audit(entry)
	}
	return err
}

// Audit 记一条审计：连上目标（数据库客户端经这台服务器连时用）。target 为空时只记在这台电脑上。
func (e *Engine) Audit(target, kind, object, detail string, err error) {
	if target == "" || e.File == nil {
		AuditLocal(e.actor(), kind, object, detail, err)
		return
	}
	t, terr := e.File.Target(target)
	if terr != nil {
		return
	}
	s, cerr := e.connect(t)
	if cerr != nil {
		entry := proto.AuditEntry{Time: time.Now(), Actor: e.actor(), Project: e.File.Project, Target: t.Name, Host: t.Host, Session: processSession,
			Kind: kind, Object: object, Detail: detail, Result: "ok"}
		if err != nil {
			entry.Result, entry.Error = "failed", err.Error()
		}
		saveLocalAudit(entry)
		e.warnAuditOnce(cerr)
		return
	}
	defer s.close()
	s.audit(s.auditEntry(kind, object, detail, err))
}

// AuditLocal 只记在这台电脑上（直接连的数据库，没有经过服务器）。
func AuditLocal(actor, kind, object, detail string, err error) {
	e := proto.AuditEntry{Time: time.Now(), Actor: actor, Session: processSession, Kind: kind, Object: object, Detail: detail, Result: "ok"}
	if err != nil {
		e.Result, e.Error = "failed", err.Error()
	}
	saveLocalAudit(e)
}

// Actor 操作人（记审计、部署历史用）。
func (e *Engine) Actor() string { return e.actor() }

// AuditLog 读服务器上的审计记录（新的在前）。
func (e *Engine) AuditLog(target string, q proto.AuditQuery) ([]proto.AuditEntry, error) {
	t, err := e.File.Target(target)
	if err != nil {
		return nil, err
	}
	if t.Plain {
		return nil, errors.New("「新建连接」的服务器没有装 Ferry 的组件，审计记录只在 syslog 里（journalctl -t ferry-audit）")
	}
	s, err := e.connect(t)
	if err != nil {
		return nil, err
	}
	defer s.close()
	var out []proto.AuditEntry
	if err := s.callData("audit", &proto.Request{AuditQuery: &q}, &out); err != nil {
		var ae *AgentError
		if errors.As(err, &ae) && strings.Contains(ae.Msg, "未知命令") {
			return nil, errors.New("服务器上的 Ferry 组件太旧，没有审计记录：重新连接一次就会更新")
		}
		return nil, err
	}
	if out == nil {
		out = []proto.AuditEntry{}
	}
	return out, nil
}

// AuditPage 从同一份服务器快照继续翻页。旧版组件只返回数组，不允许把截断结果当成完整快照。
func (e *Engine) AuditPage(target string, q proto.AuditQuery) (proto.AuditPage, error) {
	var page proto.AuditPage
	t, err := e.File.Target(target)
	if err != nil {
		return page, err
	}
	if t.Plain {
		return page, errors.New("这台服务器没有安装 Ferry 组件，请查看本机记录或系统日志")
	}
	s, err := e.connect(t)
	if err != nil {
		return page, err
	}
	defer s.close()
	q.Page = true
	if err := s.callData("audit", &proto.Request{AuditQuery: &q}, &page); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return page, errors.New("服务器组件不支持审计快照，请更新后重试")
		}
		return page, err
	}
	if page.Start == "" {
		return page, errors.New("未收到完整审计快照")
	}
	return page, nil
}

func LocalAuditPage(q proto.AuditQuery, project, target string) (proto.AuditPage, error) {
	return LocalAuditPageContext(context.Background(), q, project, target, nil)
}

func LocalAuditPageContext(ctx context.Context, q proto.AuditQuery, project, target string, preview func([]proto.AuditEntry)) (proto.AuditPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return proto.AuditPage{}, err
	}
	canceled := func() bool { return ctx.Err() != nil }
	q.Page = true
	root := filepath.Dir(localAuditPath())
	page, err := auditpage.ReadIndexed(root, "local\x00"+project+"\x00"+target, q, func(emit func(proto.AuditEntry, []byte) error) error {
		files, err := localAuditSnapshot()
		if err != nil {
			return err
		}
		defer files.close()
		if preview != nil && q.Offset == 0 {
			rows, err := files.recent(ctx, q, project, target, min(max(q.Limit, 1), 100), 0, 5000)
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(rows) > 0 {
				preview(rows)
			}
		}
		for _, part := range files {
			if err := part.scanIndexed(ctx, func(row proto.AuditEntry, raw []byte) error {
				if project != "" && row.Project != project || target != "" && row.Target != target {
					return nil
				}
				return emit(row, raw)
			}); err != nil {
				return err
			}
		}
		return nil
	}, canceled)
	if ctx.Err() != nil {
		return proto.AuditPage{}, ctx.Err()
	}
	return page, err
}

// ---------------------------------------------------------------- 这台电脑上的那份

var localAuditRotateAt int64 = 20 << 20

var localAuditMu sync.Mutex

func localAuditPath() string { return filepath.Join(appdir.Dir(), "audit.jsonl") }

// saveLocalAudit 追加到 <数据目录>/audit.jsonl；超过 20 MB 改名成 audit-<时间>.jsonl，留 5 个。
func saveLocalAudit(e proto.AuditEntry) {
	// 跑测试时只写到 FERRY_HOME 指的测试目录，不碰真的数据目录
	if testing.Testing() && os.Getenv("FERRY_HOME") == "" {
		return
	}
	if appdir.Dir() == "" {
		return
	}
	e.Detail = clipAudit(e.Detail, proto.AuditMaxDetail)
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	localAuditMu.Lock()
	defer localAuditMu.Unlock()
	p := localAuditPath()
	if st, err := os.Stat(p); err == nil && st.Size() >= localAuditRotateAt {
		os.Rename(p, filepath.Join(filepath.Dir(p), "audit-"+time.Now().Format("20060102-150405.000000000")+".jsonl"))
		old, _ := filepath.Glob(filepath.Join(filepath.Dir(p), "audit-*.jsonl"))
		sort.Strings(old)
		for len(old) > 5 {
			os.Remove(old[0])
			old = old[1:]
		}
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	f.Write(append(b, '\n'))
	f.Close()
}

type auditParts []auditPart
type auditPart struct {
	f    *os.File
	size int64
}

func (parts auditParts) close() {
	for _, p := range parts {
		p.f.Close()
	}
}

// 锁内只确定分卷、文件句柄和截止位置。后续追加与轮转不影响本次读取。
func localAuditSnapshot() (auditParts, error) {
	localAuditMu.Lock()
	defer localAuditMu.Unlock()
	path := localAuditPath()
	names, err := filepath.Glob(filepath.Join(filepath.Dir(path), "audit-*.jsonl"))
	if err != nil {
		return nil, err
	}
	var parts auditParts
	for _, name := range append(names, path) {
		f, err := openAuditSnapshot(name)
		if os.IsNotExist(err) && name == path {
			continue
		}
		if err != nil {
			parts.close()
			return nil, err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			parts.close()
			return nil, err
		}
		parts = append(parts, auditPart{f, st.Size()})
	}
	return parts, nil
}

// LocalAuditLog 这台电脑上做过的（新的在前）；target 不为空时只看这台服务器的。
func LocalAuditLog(q proto.AuditQuery, project, target string) ([]proto.AuditEntry, error) {
	return LocalAuditLogContext(context.Background(), q, project, target)
}

func LocalAuditLogContext(ctx context.Context, q proto.AuditQuery, project, target string) ([]proto.AuditEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 2000 {
		limit = 2000
	}
	offset := max(q.Offset, 0)
	files, err := localAuditSnapshot()
	if err != nil {
		return nil, err
	}
	defer files.close()
	return files.recent(ctx, q, project, target, limit, offset, -1)
}

func (files auditParts) recent(ctx context.Context, q proto.AuditQuery, project, target string, limit, offset, budget int) ([]proto.AuditEntry, error) {
	canceled := func() bool { return ctx.Err() != nil }
	out := make([]proto.AuditEntry, 0, min(limit, 200))
	for i := len(files) - 1; i >= 0 && budget != 0 && len(out) < limit; i-- {
		err := jsonlines.Reverse(files[i].f, files[i].size, 64<<10, 1<<20, canceled, func(line []byte) bool {
			if budget == 0 {
				return false
			}
			budget--
			var e proto.AuditEntry
			if json.Unmarshal(line, &e) != nil || !auditpage.Match(e, q) || project != "" && e.Project != project || target != "" && e.Target != target {
				return true
			}
			if offset > 0 {
				offset--
				return true
			}
			out = append(out, e)
			return len(out) < limit
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// AuditMatch 类型（以 - 结尾按前缀）、操作人（含这几个字）、关键词对得上。
func AuditMatch(e proto.AuditEntry, q proto.AuditQuery) bool {
	if k := q.Kind; k != "" {
		if strings.HasSuffix(k, "-") {
			if !strings.HasPrefix(e.Kind, k) {
				return false
			}
		} else if e.Kind != k {
			return false
		}
	}
	if q.Actor != "" && !strings.Contains(strings.ToLower(e.Actor), strings.ToLower(q.Actor)) {
		return false
	}
	if kw := strings.ToLower(strings.TrimSpace(q.Query)); kw != "" {
		if !strings.Contains(strings.ToLower(e.Object), kw) &&
			!strings.Contains(strings.ToLower(e.Detail), kw) &&
			!strings.Contains(strings.ToLower(e.Error), kw) &&
			!strings.Contains(strings.ToLower(e.Actor), kw) {
			return false
		}
	}
	return true
}

func clipAudit(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s[:n])
	if len(r) > 0 && r[len(r)-1] == 0xFFFD {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}
