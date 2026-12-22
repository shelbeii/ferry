package agent

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/captain/ferry/internal/auditpage"
	"github.com/captain/ferry/internal/proto"
)

func (a *Agent) auditPage(q proto.AuditQuery) (proto.AuditPage, error) {
	dir := a.ferryDir()
	source := func(emit auditpage.Emit) error {
		if err := a.scanAuditFiles(dir, emit); err != nil {
			return err
		}
		return a.scanLoginAudit(q, emit)
	}
	return auditpage.Read(dir, "server\x00"+a.req.Project+"\x00"+a.req.Target, q, source, a.canceled)
}

func (a *Agent) scanAuditFiles(dir string, emit auditpage.Emit) error {
	if a.canceled() {
		return context.Canceled
	}
	// 在锁内固定文件集合及文件长度，扫描时不阻止其他请求追加审计。
	unlock, err := a.Sys.Lock(filepath.Join(dir, "audit.lock"), 5*time.Second)
	if err != nil {
		return err
	}
	files := rotatedAudit(dir)
	slices.Reverse(files)
	files = append(files, filepath.Join(dir, auditFile))
	var opened []*os.File
	defer func() {
		for _, f := range opened {
			f.Close()
		}
	}()
	var sizes []int64
	for _, p := range files {
		f, err := os.Open(p)
		if os.IsNotExist(err) && p == a.auditPath() {
			continue
		}
		if err != nil {
			unlock()
			return err
		}
		opened = append(opened, f)
		st, err := f.Stat()
		if err != nil {
			unlock()
			return err
		}
		sizes = append(sizes, st.Size())
	}
	unlock()
	for i, f := range opened {
		if a.canceled() {
			return context.Canceled
		}
		if err := auditpage.ScanReader(cancelReader{r: io.LimitReader(f, sizes[i]), canceled: a.canceled}, strings.HasSuffix(f.Name(), ".gz"), emit); err != nil {
			return err
		}
	}
	if a.canceled() {
		return context.Canceled
	}
	return nil
}

// 只接受登录通道的结构化标记，普通审计的 syslog 副本不重复计入。
func (a *Agent) scanLoginAudit(q proto.AuditQuery, emit auditpage.Emit) error {
	if a.canceled() {
		return context.Canceled
	}
	args := []string{"-t", "ferry-audit", "--no-pager", "-o", "json"}
	if !q.Since.IsZero() {
		args = append(args, "--since", fmt.Sprintf("@%d", q.Since.Unix()))
	}
	if !q.Until.IsZero() {
		end := q.Until.Unix()
		if q.Until.Nanosecond() > 0 {
			end++
		}
		args = append(args, "--until", fmt.Sprintf("@%d", end))
	}
	scan := func(r io.Reader) error {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64<<10), 4<<20)
		for sc.Scan() {
			if a.canceled() {
				return context.Canceled
			}
			line := sc.Text()
			if !strings.Contains(line, proto.AuditJournalMarker) {
				continue
			}
			var record struct {
				Message string `json:"MESSAGE"`
				UID     string `json:"_UID"`
				Cursor  string `json:"__CURSOR"`
			}
			if json.Unmarshal(sc.Bytes(), &record) != nil || record.UID == "" {
				continue
			}
			_, encoded, ok := strings.Cut(record.Message, proto.AuditJournalMarker)
			if !ok || len(encoded) > 4800 {
				continue
			}
			b, err := base64.RawStdEncoding.DecodeString(encoded)
			var e proto.AuditEntry
			if err != nil || json.Unmarshal(b, &e) != nil || e.Project != a.req.Project || e.Target != a.req.Target || !auditpage.Match(e, q) {
				continue
			}
			e.Source = "journal:uid=" + record.UID
			e.RecordID = record.Cursor
			if err := emit(e); err != nil {
				return err
			}
		}
		return sc.Err()
	}
	sys, parent := a.Sys, context.Background()
	if cs, ok := a.Sys.(ctxSys); ok {
		sys, parent = cs.System, cs.ctx
	}
	switch sys.(type) {
	case realSystem, *realSystem:
		// Shell 的返回值有长度上限。直接逐行读取 journalctl，避免大日志被截断。
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "journalctl", args...)
		r, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		err = scan(r)
		if err != nil {
			cancel()
		}
		waitErr := cmd.Wait()
		if err != nil {
			return err
		}
		if a.canceled() {
			return context.Canceled
		}
		return waitErr
	default:
		text, err := a.Sys.Shell("journalctl "+strings.Join(args, " "), 30*time.Second)
		if err != nil {
			return err
		}
		if err := scan(strings.NewReader(text)); err != nil {
			return err
		}
		if a.canceled() {
			return context.Canceled
		}
		return nil
	}
}

type cancelReader struct {
	r        io.Reader
	canceled func() bool
}

func (c cancelReader) Read(p []byte) (int, error) {
	if c.canceled() {
		return 0, context.Canceled
	}
	return c.r.Read(p)
}
