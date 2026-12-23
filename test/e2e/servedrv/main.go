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

func runOnce(ferryBin string, args []string) int {
	cmd := exec.Command(ferryBin, "serve")
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	sendLine := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = stdin.Write(append(b, '\n'))
		return err
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	ready := false
	exitCode := 1
	gotExit := false
	for sc.Scan() {
		var m serveMsg
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Ready && !ready {
			ready = true
			if err := sendLine(map[string]any{"id": "once-1", "op": "run", "args": args}); err != nil {
				fmt.Fprintln(os.Stderr, err)
				break
			}
			continue
		}
		if m.ID != "once-1" {
			continue
		}
		for _, ln := range m.Outs {
			fmt.Fprintln(os.Stdout, ln)
		}
		if m.Err != "" {
			fmt.Fprintln(os.Stderr, m.Err)
		}
		if m.Exit != nil {
			exitCode = *m.Exit
			gotExit = true
			break
		}
	}
	_ = sendLine(map[string]any{"id": "quit", "op": "quit"})
	_ = stdin.Close()
	_ = cmd.Wait()
	if !gotExit {
		return 1
	}
	return exitCode
}

func resultField(field string) int {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	for sc.Scan() {
		var env struct {
			Kind string         `json:"kind"`
			Data map[string]any `json:"data"`
		}
		if json.Unmarshal(sc.Bytes(), &env) != nil || env.Kind != "result" || env.Data == nil {
			continue
		}
		if v, ok := env.Data[field].(string); ok {
			fmt.Println(v)
			return 0
		}
	}
	return 0
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "--result-field" {
		os.Exit(resultField(os.Args[2]))
	}
	if len(os.Args) >= 3 && os.Args[1] == "--once" {
		ferryBin := os.Args[2]
		args := os.Args[3:]
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}
		os.Exit(runOnce(ferryBin, args))
	}
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: servedrv <listen_addr> <ferry_bin> | servedrv --once <ferry_bin> -- <args...>")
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
