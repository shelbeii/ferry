package agent

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/captain/ferry/internal/proto"
)

// 审计记录（ferry audit）：谁、什么时候、在这台服务器上做了什么改动。
//
//	<ferryDir>/audit.jsonl                   一行一条（proto.AuditEntry），只追加，只有 root 能读写
//	<ferryDir>/audit-<时间>.jsonl.gz          超过 20 MB 时轮转出去的，留最近 12 个
//
// 每条同时写一份到 syslog（logger -t ferry-audit）：进 journald，转发出去的日志 root 改了 audit.jsonl 也删不掉。
// 两种来源：改动服务器的 agent 命令（部署、软件、防火墙、告警、备份……）在 Run 里自动记；
// agent 管不到的（终端、文件页、数据库客户端）由本机发 audit 命令来记。

const (
	auditFile     = "audit.jsonl"
	auditRotateAt = 20 << 20
	auditKeep     = 12
)

func (a *Agent) auditPath() string { return filepath.Join(a.ferryDir(), auditFile) }

// auditCmd audit：req.Audit 不为空时追加，否则按 req.AuditQuery 读。
func (a *Agent) auditCmd() int {
	if e := a.req.Audit; e != nil {
		if !reAuditKind.MatchString(e.Kind) {
			return a.result(proto.CodeBadInput, "审计记录的类型无效："+e.Kind, nil)
		}
		if err := a.appendAudit(*e); err != nil {
			return a.result(proto.CodeFailed, "写审计记录失败："+err.Error(), nil)
		}
		return a.result(proto.CodeOK, "", nil)
	}
	q := proto.AuditQuery{}
	if a.req.AuditQuery != nil {
		q = *a.req.AuditQuery
	}
	limit := auditLimit(q.Limit)
	offset := max(q.Offset, 0)
	// 若合并 syslog 中的登录审计，需要至少 offset+limit 条再排序截取
	mergedQuery := q
	mergedQuery.Offset = 0
	mergedQuery.Limit = min(offset+limit, 2000)
	out, err := readAuditCtx(a.ferryDir(), mergedQuery, a.canceled)
	if err != nil {
		return a.result(proto.CodeFailed, "读审计记录失败："+err.Error(), nil)
	}
	if login := a.loginAudit(q); len(login) > 0 {
		out = append(out, login...)
		sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	}
	if offset >= len(out) {
		out = []proto.AuditEntry{}
	} else {
		out = out[offset:min(len(out), offset+limit)]
	}
	return a.result(proto.CodeOK, "", out)
}

func auditLimit(limit int) int {
	if limit <= 0 {
		return 200
	}
	return min(limit, 2000)
}

func (a *Agent) loginAudit(q proto.AuditQuery) []proto.AuditEntry {
	cmd := "journalctl -t ferry-audit --no-pager -o json -n 2000"
	if !q.Since.IsZero() {
		cmd += fmt.Sprintf(" --since @%d", q.Since.Unix())
	}
	if !q.Until.IsZero() {
		cmd += fmt.Sprintf(" --until @%d", q.Until.Unix())
	}
	journal, err := a.Sys.Shell(cmd, 3*time.Second)
	if err != nil {
		return nil
	}
	var out []proto.AuditEntry
	for _, line := range strings.Split(journal, "\n") {
		if a.canceled() {
			break
		}
		if !strings.Contains(line, proto.AuditJournalMarker) {
			continue
		}
		var record struct {
			Message string `json:"MESSAGE"`
			UID     string `json:"_UID"`
		}
		if json.Unmarshal([]byte(line), &record) != nil || record.UID == "" {
			continue
		}
		_, encoded, found := strings.Cut(record.Message, proto.AuditJournalMarker)
		if !found || len(encoded) > 4800 {
			continue
		}
		body, err := base64.RawStdEncoding.DecodeString(encoded)
		var entry proto.AuditEntry
		if err != nil || json.Unmarshal(body, &entry) != nil || entry.Project != a.req.Project || entry.Target != a.req.Target {
			continue
		}
		if !q.Since.IsZero() && entry.Time.Before(q.Since) {
			continue
		}
		if !q.Until.IsZero() && entry.Time.After(q.Until) {
			continue
		}
		if !auditMatch(entry, q) {
			continue
		}
		entry.Source = "journal:uid=" + record.UID
		out = append(out, entry)
	}
	return out
}

// appendAudit 补上时间、操作人、项目、目标，追加一行（O_APPEND、一次写完，几个 agent 同时写也不会交错），再写 syslog。
func (a *Agent) appendAudit(e proto.AuditEntry) error {
	if e.Time.IsZero() {
		e.Time = a.Sys.Now()
	}
	if e.Actor == "" {
		e.Actor = a.req.Actor
	}
	if e.Project == "" {
		e.Project = a.req.Project
	}
	if e.Target == "" {
		e.Target = a.req.Target
	}
	if e.Result == "" {
		e.Result = "ok"
	}
	e.Detail = clipUTF8(e.Detail, proto.AuditMaxDetail)
	e.Object = clipUTF8(e.Object, 1024)
	e.Error = clipUTF8(e.Error, 1024)
	e.Host = ""
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	dir := a.ferryDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// 轮转和追加互斥（拿不到锁也照样追加：记录比轮转要紧）
	if unlock, lerr := a.Sys.Lock(filepath.Join(dir, "audit.lock"), 5*time.Second); lerr == nil {
		defer unlock()
		rotateAudit(dir, a.Sys.Now())
	}
	f, err := os.OpenFile(filepath.Join(dir, auditFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(b, '\n'))
	cerr := f.Close()
	a.Sys.Shell("logger -t ferry-audit -- "+shellQuote(auditText(e)), 10*time.Second)
	if werr != nil {
		return werr
	}
	return cerr
}

// auditText 写进 syslog 的一行。
func auditText(e proto.AuditEntry) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", e.Actor, proto.AuditKindText(e.Kind))
	if e.Object != "" {
		b.WriteString(" " + e.Object)
	}
	if e.Detail != "" {
		d := strings.Join(strings.Fields(e.Detail), " ")
		if r := []rune(d); len(r) > 200 {
			d = string(r[:200]) + "…"
		}
		b.WriteString("（" + d + "）")
	}
	if e.Result == "failed" {
		b.WriteString("：失败")
		if e.Error != "" {
			b.WriteString("，" + strings.Join(strings.Fields(e.Error), " "))
		}
	}
	if e.Project != "" || e.Target != "" {
		fmt.Fprintf(&b, " [%s/%s]", e.Project, e.Target)
	}
	return b.String()
}

// rotateAudit 超过 20 MB 时压缩成 audit-<时间>.jsonl.gz，只留最近 12 个。
func rotateAudit(dir string, now time.Time) {
	p := filepath.Join(dir, auditFile)
	st, err := os.Stat(p)
	if err != nil || st.Size() < auditRotateAt {
		return
	}
	dst := filepath.Join(dir, "audit-"+now.Format("20060102-150405")+".jsonl.gz")
	if err := gzipFile(p, dst); err != nil {
		os.Remove(dst)
		return
	}
	os.Remove(p)
	old := rotatedAudit(dir)
	for len(old) > auditKeep {
		os.Remove(old[len(old)-1])
		old = old[:len(old)-1]
	}
}

func gzipFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	if _, err := io.Copy(zw, in); err != nil {
		out.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// rotatedAudit 轮转出去的文件，新的在前。
func rotatedAudit(dir string) []string {
	ms, _ := filepath.Glob(filepath.Join(dir, "audit-*.jsonl.gz"))
	sort.Sort(sort.Reverse(sort.StringSlice(ms)))
	return ms
}

// readAudit 按条件读，新的在前：先读 audit.jsonl，不够再往前读轮转出去的。
func readAudit(dir string, q proto.AuditQuery) ([]proto.AuditEntry, error) {
	return readAuditCtx(dir, q, nil)
}

func readAuditCtx(dir string, q proto.AuditQuery, canceled func() bool) ([]proto.AuditEntry, error) {
	limit := auditLimit(q.Limit)
	offset := max(q.Offset, 0)
	need := offset + limit
	if need > 4000 {
		need = 4000
	}
	pre := newAuditPrefilter(q)
	out := []proto.AuditEntry{}
	files := append([]string{filepath.Join(dir, auditFile)}, rotatedAudit(dir)...)
	for i, p := range files {
		if canceled != nil && canceled() {
			break
		}
		remain := need - len(out)
		if remain <= 0 {
			break
		}
		got, older, err := readAuditFileBack(p, q, pre, remain, canceled)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			if i == 0 {
				return nil, err
			}
			continue
		}
		out = append(out, got...)
		if len(out) >= need || older {
			break
		}
	}
	if offset >= len(out) {
		return []proto.AuditEntry{}, nil
	}
	return out[offset:min(len(out), offset+limit)], nil
}

type auditPrefilter struct {
	kindNeed  []byte
	actorFold []byte
	queryFold []byte
}

func newAuditPrefilter(q proto.AuditQuery) auditPrefilter {
	var pf auditPrefilter
	if k := q.Kind; k != "" {
		if strings.HasSuffix(k, "-") {
			pf.kindNeed = []byte(`"kind":"` + k)
		} else {
			pf.kindNeed = []byte(`"kind":"` + k + `"`)
		}
	}
	if a := strings.TrimSpace(q.Actor); a != "" {
		if b := []byte(a); !needsJSONEscape(b) {
			pf.actorFold = lowerASCII(b)
		}
	}
	if kw := strings.TrimSpace(q.Query); kw != "" {
		if b := []byte(kw); !needsJSONEscape(b) {
			pf.queryFold = lowerASCII(b)
		}
	}
	return pf
}

func (pf auditPrefilter) quick(line []byte) bool {
	if len(pf.kindNeed) > 0 && !bytes.Contains(line, pf.kindNeed) {
		return false
	}
	if len(pf.actorFold) > 0 && !containsFold(line, pf.actorFold) {
		return false
	}
	if len(pf.queryFold) > 0 && !containsFold(line, pf.queryFold) {
		return false
	}
	return true
}

// readAuditFileBack 读取单个审计文件并返回最新在前的匹配记录（最多 need 条）。
// 普通 audit.jsonl 从文件尾部 64KB/128KB 分块逆序读取，满足 need 条或时间早于 Since 即提前停止；
// 轮转的 .jsonl.gz 流式扫描并按有界环形缓冲仅保留最新的 need 条。
func readAuditFileBack(p string, q proto.AuditQuery, pre auditPrefilter, need int, canceled func() bool) (list []proto.AuditEntry, older bool, err error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if !strings.HasSuffix(p, ".gz") {
		st, err := f.Stat()
		if err != nil {
			return nil, false, err
		}
		if st.Size() == 0 {
			return nil, false, nil
		}
		// 容忍多进程并发追加时的极小时间戳乱序（10 秒窗口）后再提前截断
		stopBefore := time.Time{}
		if !q.Since.IsZero() {
			stopBefore = q.Since.Add(-10 * time.Second)
		}
		err = eachLineBackCancel(f, st.Size(), canceled, func(line []byte) bool {
			// 快速提取时间判断早停（仅对标准 {"time":"..."} 紧凑格式生效）
			if !q.Since.IsZero() && bytes.HasPrefix(line, historyTimeKey) {
				if t, ok := lineTime(line); ok {
					if t.Before(q.Since) {
						older = true
						if t.Before(stopBefore) {
							return false
						}
						return true
					}
					if !q.Until.IsZero() && t.After(q.Until) {
						return true
					}
				}
			}
			if !pre.quick(line) {
				return true
			}
			var e proto.AuditEntry
			if json.Unmarshal(line, &e) != nil {
				return true
			}
			if !q.Since.IsZero() && e.Time.Before(q.Since) {
				older = true
				if e.Time.Before(stopBefore) {
					return false
				}
				return true
			}
			if !q.Until.IsZero() && e.Time.After(q.Until) {
				return true
			}
			if !auditMatch(e, q) {
				return true
			}
			list = append(list, e)
			return len(list) < need
		})
		return list, older, err
	}

	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, false, err
	}
	defer zr.Close()
	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	ring := make([]proto.AuditEntry, 0, min(need, 256))
	ringStart := 0
	for sc.Scan() {
		if canceled != nil && canceled() {
			break
		}
		line := sc.Bytes()
		if !pre.quick(line) {
			if !q.Since.IsZero() && bytes.HasPrefix(line, historyTimeKey) {
				if t, ok := lineTime(line); ok && t.Before(q.Since) {
					older = true
				}
			}
			continue
		}
		var e proto.AuditEntry
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if !q.Since.IsZero() && e.Time.Before(q.Since) {
			older = true
			continue
		}
		if !q.Until.IsZero() && e.Time.After(q.Until) {
			continue
		}
		if !auditMatch(e, q) {
			continue
		}
		if len(ring) < need {
			ring = append(ring, e)
		} else {
			ring[ringStart] = e
			ringStart = (ringStart + 1) % need
		}
	}
	if len(ring) == 0 {
		return nil, older, sc.Err()
	}
	// 环形缓冲里是旧到新，反转为新到旧
	out := make([]proto.AuditEntry, 0, len(ring))
	if len(ring) < need || ringStart == 0 {
		for i := len(ring) - 1; i >= 0; i-- {
			out = append(out, ring[i])
		}
	} else {
		for i := ringStart - 1; i >= 0; i-- {
			out = append(out, ring[i])
		}
		for i := len(ring) - 1; i >= ringStart; i-- {
			out = append(out, ring[i])
		}
	}
	return out, older, sc.Err()
}

// auditMatch 类型（以 - 结尾按前缀）、操作人（含这几个字）、关键词对得上。
func auditMatch(e proto.AuditEntry, q proto.AuditQuery) bool {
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

// clipUTF8 截到 n 字节以内（不截断半个字），截了的加「…」。
func clipUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}

var reAuditKind = regexp.MustCompile(`^[a-z]+(-[a-z]+)*$`)

// auditRun 改动服务器的命令做完后记一条（成功、失败都记）。没有操作人的（定时器自己运行的备份、告警）不记。
func (a *Agent) auditRun(cmd string, code int) {
	if a.req == nil || a.req.Actor == "" {
		return
	}
	kind, object, detail, ok := proto.AuditOf(cmd, a.req)
	if !ok {
		return
	}
	e := proto.AuditEntry{Kind: kind, Object: object, Detail: detail, Result: "ok"}
	if cmd == "swinstall" && a.req.Install != nil {
		e.TaskID = a.req.Install.TaskID
	}
	if code != proto.CodeOK {
		e.Result, e.Error = "failed", a.lastMsg
	}
	if err := a.appendAudit(e); err != nil {
		fmt.Fprintf(os.Stderr, "ferry-agent：写审计记录失败：%v\n", err)
	}
}
