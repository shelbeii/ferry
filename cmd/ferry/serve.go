package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/build"
	"github.com/captain/ferry/internal/dbx"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/settings"
)

const maxRequestBytes = 32 << 20

// 一次只消费一帧。超限后丢弃到换行，保留有限的前缀以便向发送方报错。
func readFrame(r *bufio.Reader, limit int) ([]byte, string, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		if err == nil {
			part = part[:len(part)-1]
		}
		if len(line) < limit+2 {
			line = append(line, part[:min(len(part), limit+2-len(line))]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && err != io.EOF {
			return nil, "", err
		}
		if err == io.EOF && len(line) == 0 {
			return nil, "", io.EOF
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(line) > limit {
			return line, "请求超过 32 MiB，请使用文件导入", nil
		}
		if err == io.EOF {
			return line, "请求不完整，缺少换行", nil
		}
		return line, "", nil
	}
}

// 桌面端把 id 放在第一项，不从用户输入或嵌套的 JSON 猜测请求编号。
func frameID(line []byte) string {
	dec := json.NewDecoder(bytes.NewReader(line[:min(len(line), 1024)]))
	if token, _ := dec.Token(); token != json.Delim('{') {
		return ""
	}
	if key, _ := dec.Token(); key != "id" {
		return ""
	}
	var id string
	if dec.Decode(&id) != nil {
		return ""
	}
	return id
}

// serve 常驻模式（桌面版用）：从 stdin 逐行读请求，并发执行，到服务器的连接在请求之间复用。
//
//	请求 {"id":"1","op":"run","args":["status","prod","--json"],"env":{"FERRY_PASSWORD_PROD":"…"}}
//	     {"id":"1","op":"input","data":"yes\n"}（输出里有 kind=ask 时：用户的回答，yes 或 no）
//	     {"id":"1","op":"cancel"}
//	输出 {"id":"1","outs":["<stdout 的几行>"]} {"id":"1","err":"<stderr 的一行>"} {"id":"1","exit":0}
//	stdout 攒一小会儿（最多 80 毫秒或 1000 行）一起发：日志刷得很快时，桌面版不用每行处理一次
//
// 终端（run terminal <目标>）另有：
//
//	请求 {"id":"1","op":"input","data":"ls\r"}（或 "b64":"…"，原样的字节）
//	     {"id":"1","op":"resize","cols":120,"rows":30}
//	     {"id":"1","op":"flow","pause":true}（桌面版来不及显示时暂停输出，显示完再继续）
//	输出 {"id":"1","tty":"<终端输出>"}
//
// stdin 关闭（桌面版退出）时断开全部连接并退出。
func serve(in io.Reader, out io.Writer) int {
	// 协议独占 stdout：其他地方误写 os.Stdout 的内容改到 stderr，不会打乱协议
	os.Stdout = os.Stderr

	st, _ := settings.Load()
	build.StartHydrateEnv()
	// 以前中途被关掉留下的临时文件（上传到一半的 agent、部署时的打包目录）
	safe.Go("清理临时文件", func() { appdir.CleanTemp(24 * time.Hour) })
	pool := engine.NewPool(st.IdleTimeout())
	defer pool.Close()
	defer waitBgAudit(3 * time.Second)
	dbx.Default.Keep() // 「数据库」的连接在请求之间留着，空闲 10 分钟后关
	defer dbx.Default.Close("")
	defer engine.CloseForwards(0) // 「打开网页」经 SSH 转发开的本机端口

	var mu sync.Mutex
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	send := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		enc.Encode(v)
	}
	send(map[string]any{"ready": true, "version": Version})

	type running struct {
		cancel context.CancelFunc
		tty    *ttyIO
	}
	var (
		reqMu sync.Mutex
		reqs  = map[string]*running{}
		wg    sync.WaitGroup
	)
	find := func(id string) *running {
		reqMu.Lock()
		defer reqMu.Unlock()
		return reqs[id]
	}
	reader := bufio.NewReaderSize(in, 64<<10)
	for {
		line, problem, readErr := readFrame(reader, maxRequestBytes)
		if readErr != nil {
			if readErr != io.EOF {
				fmt.Fprintln(os.Stderr, "ferry serve: 读取请求失败", readErr)
			}
			break
		}
		var req struct {
			ID    string            `json:"id"`
			Op    string            `json:"op"`
			Args  []string          `json:"args"`
			Env   map[string]string `json:"env"`
			Data  string            `json:"data"`
			B64   []byte            `json:"b64"`
			Cols  int               `json:"cols"`
			Rows  int               `json:"rows"`
			Pause bool              `json:"pause"`
		}
		if problem == "" && (json.Unmarshal(line, &req) != nil || req.ID == "") {
			problem = "无法解析的请求"
		}
		if problem != "" {
			if id := frameID(line); id != "" {
				reply := map[string]any{"id": id, "err": problem}
				if find(id) == nil {
					reply["exit"] = 2
				}
				send(reply)
			} else {
				fmt.Fprintln(os.Stderr, "ferry serve:", problem)
			}
			continue
		}
		switch req.Op {
		case "quit":
			send(map[string]any{"id": req.ID, "exit": 0})
			goto shutdown
		case "cancel":
			if r := find(req.ID); r != nil {
				r.cancel()
				r.tty.in.Close()           // 正在等回答的（部署中途问用户）不再等
				r.tty.out.setPaused(false) // 解除流控暂停，防止被取消的终端阻塞在 Write
			}
		case "input": // 终端的键盘输入：放进队列，不阻塞这里读请求
			if r := find(req.ID); r != nil {
				r.tty.in.push([]byte(req.Data))
				r.tty.in.push(req.B64)
			}
		case "resize":
			if r := find(req.ID); r != nil && req.Cols > 0 && req.Rows > 0 {
				r.tty.setSize(req.Cols, req.Rows)
			}
		case "flow":
			if r := find(req.ID); r != nil {
				r.tty.out.setPaused(req.Pause)
			}
		case "run":
			id := req.ID
			ctx, cancel := context.WithCancel(context.Background())
			r := &running{cancel: cancel, tty: newTTY(func(s string) { send(map[string]any{"id": id, "tty": s}) })}
			reqMu.Lock()
			if _, exists := reqs[id]; exists {
				reqMu.Unlock()
				cancel()
				send(map[string]any{"id": id, "err": "重复的活跃请求 ID：" + id})
				continue
			}
			reqs[id] = r
			reqMu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				code := serveOne(ctx, pool, id, req.Args, req.Env, r.tty, send)
				reqMu.Lock()
				if reqs[id] == r {
					delete(reqs, id)
				}
				reqMu.Unlock()
				cancel()
				send(map[string]any{"id": id, "exit": code})
			}()
		default:
			send(map[string]any{"id": req.ID, "err": "未知操作 " + req.Op, "exit": 2})
		}
	}
shutdown:
	// 桌面版退出：取消进行中的请求，关闭输入并解除终端流控暂停，避免停机阻塞。
	reqMu.Lock()
	for _, r := range reqs {
		r.cancel()
		r.tty.in.Close()
		r.tty.out.setPaused(false)
	}
	reqMu.Unlock()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	return 0
}

func serveOne(ctx context.Context, pool *engine.Pool, id string, args []string, env map[string]string, tty *ttyIO, send func(any)) (code int) {
	stdout := &batchWriter{emit: func(ls []string) { send(map[string]any{"id": id, "outs": ls}) }}
	stderr := &lineWriter{emit: func(l string) { send(map[string]any{"id": id, "err": l}) }}
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(stderr, "ferry 内部错误：%v\n%s", r, debug.Stack())
			code = 1
		}
		tty.close() // 终端最后的输出先发，再发结果
		stdout.Flush()
		stderr.Flush()
	}()
	getenv := func(k string) string {
		if v, ok := env[k]; ok {
			return v
		}
		return os.Getenv(k)
	}
	return run(args, &cliIO{ctx: ctx, stdout: stdout, stderr: stderr, getenv: getenv, pool: pool, tty: tty, served: true})
}

// batchWriter 按行切分输出，攒一批再回调（最多等 batchWait，或攒满 batchMax 行）。
type batchWriter struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	lines []string
	timer *time.Timer
	emit  func([]string)
}

const (
	batchWait = 80 * time.Millisecond
	batchMax  = 1000
)

func (w *batchWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		i := bytes.IndexByte(w.buf.Bytes(), '\n')
		if i < 0 {
			break
		}
		w.lines = append(w.lines, string(bytes.TrimRight(w.buf.Next(i+1), "\r\n")))
	}
	switch {
	case len(w.lines) >= batchMax:
		w.flushLocked()
	case len(w.lines) > 0 && w.timer == nil:
		w.timer = time.AfterFunc(batchWait, func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.flushLocked()
		})
	}
	return len(p), nil
}

func (w *batchWriter) flushLocked() {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if len(w.lines) > 0 {
		w.emit(w.lines)
		w.lines = nil
	}
}

// Flush 发出攒着的行和最后不带换行的部分（命令结束、发 exit 之前调用）。
func (w *batchWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() > 0 {
		w.lines = append(w.lines, w.buf.String())
		w.buf.Reset()
	}
	w.flushLocked()
}

// lineWriter 按行切分输出，每行回调一次。
type lineWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	emit func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		i := bytes.IndexByte(w.buf.Bytes(), '\n')
		if i < 0 {
			break
		}
		line := string(bytes.TrimRight(w.buf.Next(i+1), "\r\n"))
		w.emit(line)
	}
	return len(p), nil
}

// Flush 输出最后不带换行的部分。
func (w *lineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() > 0 {
		w.emit(w.buf.String())
		w.buf.Reset()
	}
}
