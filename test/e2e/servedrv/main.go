// servedrv 启动常驻 `ferry serve` 子进程并通过本地 HTTP 暴露同步 /run、后台订阅 /bg、事件查询 /events 与退出 /quit，
// 供 Windows Git Bash / Linux / macOS E2E 脚本无 FIFO 阻塞地测试隧道转发、日常数据库客户端和桌面端在线审批中心。
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
)

type serveMsg struct {
	Ready   bool     `json:"ready"`
	Version string   `json:"version"`
	ID      string   `json:"id"`
	Outs    []string `json:"outs"`
	Err     string   `json:"err"`
	Exit    *int     `json:"exit"`
}

type waiter struct {
	mu   sync.Mutex
	outs []string
	errs []string
	exit int
	done chan struct{}
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: servedrv <listen_addr> <ferry_bin>")
		os.Exit(2)
	}
	addr, ferryBin := os.Args[1], os.Args[2]

	cmd := exec.Command(ferryBin, "serve")
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		panic(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		panic(err)
	}
	if err := cmd.Start(); err != nil {
		panic(err)
	}

	var (
		writeMu sync.Mutex
		waitMu  sync.Mutex
		waiters = map[string]*waiter{}
		bgMu    sync.Mutex
		bgIDs   = map[string]bool{}
		events  []string
		seq     atomic.Int64
		readyCh = make(chan string, 1)
	)

	sendLine := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = stdin.Write(append(b, '\n'))
		return err
	}

	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 32<<20)
		readySent := false
		for sc.Scan() {
			raw := sc.Text()
			var m serveMsg
			if json.Unmarshal([]byte(raw), &m) != nil {
				continue
			}
			if m.Ready && !readySent {
				readySent = true
				readyCh <- m.Version
				continue
			}
			bgMu.Lock()
			isBG := bgIDs[m.ID]
			if isBG {
				events = append(events, m.Outs...)
				if m.Err != "" {
					events = append(events, m.Err)
				}
			}
			bgMu.Unlock()

			waitMu.Lock()
			w := waiters[m.ID]
			waitMu.Unlock()
			if w != nil {
				w.mu.Lock()
				w.outs = append(w.outs, m.Outs...)
				if m.Err != "" {
					w.errs = append(w.errs, m.Err)
				}
				if m.Exit != nil {
					w.exit = *m.Exit
					waitMu.Lock()
					delete(waiters, m.ID)
					waitMu.Unlock()
					close(w.done)
				}
				w.mu.Unlock()
			}
		}
	}()

	ver := <-readyCh

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "ready %s\n", ver)
	})
	mux.HandleFunc("/bg", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Args []string          `json:"args"`
			Env  map[string]string `json:"env"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		id := fmt.Sprintf("bg-%d", seq.Add(1))
		bgMu.Lock()
		bgIDs[id] = true
		bgMu.Unlock()
		if err := sendLine(map[string]any{"id": id, "op": "run", "args": req.Args, "env": req.Env}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":%q}`+"\n", id)
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, _ *http.Request) {
		bgMu.Lock()
		cp := append([]string(nil), events...)
		bgMu.Unlock()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(strings.Join(cp, "\n") + "\n"))
	})
	mux.HandleFunc("/run", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Args []string          `json:"args"`
			Env  map[string]string `json:"env"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		id := fmt.Sprintf("req-%d", seq.Add(1))
		wt := &waiter{done: make(chan struct{})}
		waitMu.Lock()
		waiters[id] = wt
		waitMu.Unlock()
		if err := sendLine(map[string]any{"id": id, "op": "run", "args": req.Args, "env": req.Env}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		<-wt.done
		wt.mu.Lock()
		body := strings.Join(append(wt.outs, wt.errs...), "\n")
		code := wt.exit
		wt.mu.Unlock()
		if code != 0 {
			w.WriteHeader(http.StatusInternalServerError)
		}
		_, _ = w.Write([]byte(body + "\n"))
	})
	mux.HandleFunc("/quit", func(w http.ResponseWriter, _ *http.Request) {
		_ = sendLine(map[string]any{"id": "quit", "op": "quit"})
		_ = stdin.Close()
		_, _ = w.Write([]byte("bye\n"))
		go func() {
			_ = cmd.Wait()
			os.Exit(0)
		}()
	})

	if err := http.ListenAndServe(addr, mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
