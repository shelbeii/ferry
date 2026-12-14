package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httputil"
	"os"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
)

// 只在用户明确指定取回公钥加密的对象时读取本机身份，不自动使用团队凭据库。
func (e *Engine) backupIdentity(b *proto.BackupSpec, raw string) (*age.X25519Identity, error) {
	if b.Action != "fetch" || !strings.HasSuffix(b.File, ".age") {
		return nil, nil
	}
	for _, it := range b.Items {
		if it.Name != b.Name || it.Upload == nil || len(it.Upload.Recipients) == 0 {
			continue
		}
		if strings.TrimSpace(raw) == "" {
			raw = e.getenv("FERRY_BACKUP_AGE_IDENTITY")
		}
		if strings.TrimSpace(raw) == "" {
			raw = e.getenv(ageIdentityEnv)
		}
		if strings.TrimSpace(raw) == "" {
			return nil, errors.New("公钥加密备份需要在本机设置 FERRY_BACKUP_AGE_IDENTITY（兼容 FERRY_AGE_IDENTITY），请使用备份专用私钥")
		}
		return parseAgeIdentity(raw)
	}
	return nil, nil
}

func (s *session) fetchEncryptedBackup(req *proto.Request, id *age.X25519Identity, out *proto.BackupStatus) error {
	if s.sudo != "" && !s.allowsSudo() {
		return &remote.SudoError{Kind: "sudo-disabled", Message: "此目标未启用 sudo，无法执行需要提权的操作"}
	}
	ctx, cancel := context.WithTimeout(s.e.ctx(), 6*time.Hour)
	defer cancel()
	var pipe *remote.Pipe
	var err error
	if s.passwordSudo() {
		pipe, err = s.c.StartSudoPipe(ctx, s.agentCommand("backup-fetch"), s.sudoPassword)
	} else {
		pipe, err = s.c.StartPipeContext(ctx, s.sudo+s.agentCommand("backup-fetch"))
	}
	if err != nil {
		return s.sudoError(err)
	}
	defer pipe.Close()
	stop := context.AfterFunc(ctx, func() { _ = pipe.Close() })
	defer stop()
	s.prepareRequest(req)
	r, err := exchangeBackup(pipe.Out, pipe.In, req, id, func(ev proto.Event) { s.e.Rep.Event(s.t.Name, ev) })
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		_ = pipe.In.Close()
		return err
	}
	s.auditLocal("backup", req, r)
	if r.RC != proto.CodeOK {
		return &AgentError{Cmd: "backup", RC: r.RC, Msg: r.Msg}
	}
	if err := pipe.Wait(); err != nil {
		return fmt.Errorf("取回通道异常，请核实服务器上的文件：%w", err)
	}
	return json.Unmarshal(r.Data, out)
}

// 首行仅含普通备份请求。先暂存密文再回传，避免 SSH 两个方向同时写满。
// 两端使用独立结束块，只有完整读到 age 认证后的 EOF 才允许服务器提交文件。
func exchangeBackup(in io.Reader, out io.Writer, req *proto.Request, id *age.X25519Identity, event func(proto.Event)) (*proto.Result, error) {
	if err := json.NewEncoder(out).Encode(req); err != nil {
		return nil, err
	}
	r := bufio.NewReader(in)
	var tmp *os.File
	sent := false
	for {
		var line []byte
		for {
			part, more, err := r.ReadLine()
			if err != nil {
				return nil, fmt.Errorf("读取取回结果失败：%w", err)
			}
			if len(line)+len(part) > 64<<20 {
				return nil, errors.New("取回结果过大")
			}
			line = append(line, part...)
			if !more {
				break
			}
		}
		var head struct {
			T string `json:"t"`
		}
		if err := json.Unmarshal(line, &head); err != nil {
			return nil, errors.New("取回协议响应无效")
		}
		switch head.T {
		case "ev":
			var ev proto.Event
			if err := json.Unmarshal(line, &ev); err != nil {
				return nil, err
			}
			event(ev)
		case "cipher":
			if tmp != nil {
				return nil, errors.New("重复的备份密文")
			}
			var err error
			tmp, err = os.CreateTemp(appdir.TempDir(), "backup-*.age")
			if err != nil {
				return nil, err
			}
			defer os.Remove(tmp.Name())
			defer tmp.Close()
			if _, err = io.Copy(tmp, httputil.NewChunkedReader(r)); err != nil {
				return nil, fmt.Errorf("接收备份密文失败：%w", err)
			}
		case "decrypt":
			if tmp == nil || sent {
				return nil, errors.New("解密请求顺序错误")
			}
			if _, err := tmp.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
			dr, err := age.Decrypt(tmp, id)
			if err != nil {
				return nil, errors.New("本机解密失败，私钥与备份公钥不匹配或密文损坏")
			}
			// 不回传与备份格式无关的 age 明文。
			gzipStream := bufio.NewReader(dr)
			if magic, err := gzipStream.Peek(3); err != nil || string(magic) != "\x1f\x8b\x08" {
				return nil, errors.New("解密结果不是 gzip 备份")
			}
			cw := httputil.NewChunkedWriter(out)
			if _, err := io.Copy(cw, gzipStream); err != nil {
				return nil, errors.New("本机解密或回传中断，未提交备份")
			}
			if err := cw.Close(); err != nil {
				return nil, err
			}
			sent = true
		case "result":
			var res proto.Result
			if err := json.Unmarshal(line, &res); err != nil {
				return nil, err
			}
			if res.RC == proto.CodeOK && (!sent || len(res.Data) == 0) {
				return nil, errors.New("未确认完整取回")
			}
			return &res, nil
		default:
			return nil, errors.New("未知取回响应")
		}
	}
}
