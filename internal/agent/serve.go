package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"

	"github.com/captain/ferry/internal/proto"
)

// 常驻时同时做几个请求：费时的扫描（搜日志、软件、端口……）和很快的查看分开排队，
// 几个慢的扫描占满了也不耽误状态、历史这些很快的查看。
const (
	serveLight = 6
	serveHeavy = 3
)

// Serve 常驻（ferry-agent serve）：一行行读请求，同时处理，输出每行前面加请求号（协议见 proto/serve.go）。
// 读到结尾（本机关了这个会话、连接断了）时立即取消全部在途只读请求，等子进程收尾后再返回。只处理 proto.ServeEligible 放行的只读命令。
// 本机取消一个请求（{"id":…,"cancel":true}）时：还在排队的不做了，正在做的停下正在运行的命令。
func Serve(sys System, in io.Reader, out io.Writer) int {
	var wg sync.WaitGroup
	var mu sync.Mutex
	cancels := map[string]context.CancelFunc{}
	cancelAll := func() {
		mu.Lock()
		for _, c := range cancels {
			c()
		}
		mu.Unlock()
	}
	w := &serveOut{w: out, onErr: cancelAll}
	w.line("0", proto.ServeHello+strconv.Itoa(os.Getpid()))
	light := make(chan struct{}, serveLight)
	heavy := make(chan struct{}, serveHeavy)
	// 跨请求共用：防火墙结果（应用状态每分钟刷新，不用每次都起 firewall-cmd）与服务器信息 CPU 基线
	fw := &fwCache{}
	si := &serverInfoState{}
	si.prime("/proc")
	r := bufio.NewReaderSize(in, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var sr proto.ServeRequest
			switch {
			case json.Unmarshal(line, &sr) != nil || sr.ID == "":
				fmt.Fprintf(os.Stderr, "ferry-agent serve：无法解析的请求（%d 字节）\n", len(line))
			case sr.Cancel:
				mu.Lock()
				if cancel := cancels[sr.ID]; cancel != nil {
					cancel()
				}
				mu.Unlock()
			case sr.Req == nil:
				fmt.Fprintf(os.Stderr, "ferry-agent serve：请求 %s 没有内容\n", sr.ID)
			case !proto.ServeEligible(sr.Cmd, sr.Req):
				w.line(sr.ID, resultLine(proto.CodeBadInput, "常驻的 agent 不处理 "+sr.Cmd))
				w.end(sr.ID, proto.CodeBadInput)
			default:
				ctx, cancel := context.WithCancel(context.Background())
				mu.Lock()
				cancels[sr.ID] = cancel
				mu.Unlock()
				sem := light
				if proto.IsServeHeavy(sr.Cmd, sr.Req) {
					sem = heavy
				}
				wg.Add(1)
				// 排队在各自的 goroutine 里等：读请求的循环一直在读，取消随时收得到
				go func() {
					defer wg.Done()
					defer func() {
						mu.Lock()
						delete(cancels, sr.ID)
						mu.Unlock()
						cancel()
					}()
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						w.line(sr.ID, resultLine(proto.CodeFailed, "已取消"))
						w.end(sr.ID, proto.CodeFailed)
						return
					}
					defer func() { <-sem }()
					lw := &serveLines{id: sr.ID, out: w}
					a := &Agent{Sys: ctxSys{System: sys, ctx: ctx}, Out: lw, bgSys: sys, fw: fw, si: si}
					code := a.Run(sr.Cmd, sr.Req) // Run 自己拦下 panic，返回失败的结果
					lw.flush()
					if lw.resultFailed && code == proto.CodeOK {
						code = proto.CodeFailed
					}
					w.end(sr.ID, code)
				}()
			}
		}
		if err != nil {
			break
		}
	}
	// 客户端已断开或关闭输入：立即取消所有在途只读请求，避免重扫描变成孤儿进程。
	cancelAll()
	wg.Wait()
	return 0
}

// resultLine 一次性运行时 agent 输出的结果行（不经 Agent 时用）。
func resultLine(code int, msg string) string {
	b, _ := json.Marshal(proto.Result{T: "result", RC: code, Msg: msg})
	return string(b)
}

// serveOut 几个请求共用的输出：一次写完整的一行，不会和别的请求的行交错在一行里。
type serveOut struct {
	mu    sync.Mutex
	w     io.Writer
	onErr func()
}

func (o *serveOut) line(id, s string) {
	o.mu.Lock()
	_, err := io.WriteString(o.w, id+" "+s+"\n")
	o.mu.Unlock()
	if err != nil && o.onErr != nil {
		o.onErr()
	}
}

func (o *serveOut) end(id string, code int) {
	o.line(id, proto.ServeEnd+strconv.Itoa(code))
}

// maxServeLine 一行输出的上限。超过就丢掉这一行、发一条提示，不让常驻 agent 的内存被一行撑爆，
// 也不让本机那边因为读不下这一行而把整个常驻 agent 判成退出。
var maxServeLine = 8 << 20

// serveTooLong 丢掉超长行时发给本机的提示（本机按普通事件显示）。
var serveTooLong = func() string {
	b, _ := json.Marshal(proto.Event{T: "ev", Level: "warn", Code: proto.EvWarn,
		Msg: "有一行输出超过 8 MB，已丢弃（这次查看的结果可能不完整）"})
	return string(b)
}()

// serveResultTooLong 当超长行本身是最终 result 时，改为回传明确失败的 Result，避免本机收到 !end 0 却没有结果。
var serveResultTooLong = resultLine(proto.CodeFailed, "返回结果超过 8 MB 单行上限，已丢弃（请缩小查询范围后重试）")

// serveLines 一个请求的输出：按行切开，每行加上请求号。
type serveLines struct {
	id           string
	out          *serveOut
	buf          []byte
	over         bool // 这一行超过上限：丢掉它剩下的部分
	overRes      bool // 正在丢弃的超长行是一条 result 行
	resultFailed bool // 曾因 result 超长改发失败结果
}

func isResultPrefix(b []byte) bool {
	head := bytes.TrimLeft(b[:min(len(b), 128)], " \t")
	return bytes.HasPrefix(head, []byte(`{"t":"result"`))
}

func (l *serveLines) emitOver() {
	if l.overRes {
		l.resultFailed = true
		l.out.line(l.id, serveResultTooLong)
	} else {
		l.out.line(l.id, serveTooLong)
	}
	l.over = false
	l.overRes = false
}

func (l *serveLines) Write(p []byte) (int, error) {
	origLen := len(p)
	if l.over {
		if i := bytes.IndexByte(p, '\n'); i < 0 {
			return origLen, nil
		} else {
			l.emitOver()
			p = p[i+1:]
		}
	}
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			if len(l.buf) > maxServeLine {
				l.over = true
				l.overRes = isResultPrefix(l.buf)
				if cap(l.buf) > 256<<10 {
					l.buf = nil
				} else {
					l.buf = l.buf[:0]
				}
			}
			break
		}
		if i > maxServeLine {
			l.over = true
			l.overRes = isResultPrefix(l.buf[:i])
			l.emitOver()
		} else {
			l.out.line(l.id, string(l.buf[:i]))
		}
		rem := len(l.buf) - (i + 1)
		if rem == 0 {
			if cap(l.buf) > 256<<10 {
				l.buf = nil
			} else {
				l.buf = l.buf[:0]
			}
		} else {
			copy(l.buf, l.buf[i+1:])
			l.buf = l.buf[:rem]
		}
	}
	return origLen, nil
}

func (l *serveLines) flush() {
	switch {
	case l.over:
		l.emitOver()
	case len(l.buf) > maxServeLine:
		l.over = true
		l.overRes = isResultPrefix(l.buf)
		l.emitOver()
	case len(l.buf) > 0:
		l.out.line(l.id, string(l.buf))
	}
	l.buf = nil
}
