// mockgh 为自更新 E2E 提供离线可控的 GitHub Releases 模拟服务（/releases/latest 302、API 元数据与资产下载）。
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "usage: mockgh <listen_addr> <latest_ver> <assets_dir>")
		os.Exit(2)
	}
	addr, latest, dir := os.Args[1], strings.TrimPrefix(os.Args[2], "v"), os.Args[3]

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/shelbeii/ferry/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		loc := "http://" + r.Host + "/shelbeii/ferry/releases/tag/v" + latest
		w.Header().Set("Location", loc)
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/repos/shelbeii/ferry/releases/tags/", func(w http.ResponseWriter, r *http.Request) {
		tag := strings.TrimPrefix(r.URL.Path, "/repos/shelbeii/ferry/releases/tags/")
		ver := strings.TrimPrefix(tag, "v")
		verDir := filepath.Join(dir, ver)
		ents, err := os.ReadDir(verDir)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		type asset struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		}
		var assets []asset
		for _, e := range ents {
			if e.IsDir() {
				continue
			}
			if fi, err := e.Info(); err == nil {
				assets = append(assets, asset{Name: e.Name(), Size: fi.Size()})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"body":         "## " + ver + " E2E Release Notes\n- Ed25519 signature verified",
			"published_at": "2026-12-02T12:00:00Z",
			"assets":       assets,
		})
	})
	mux.HandleFunc("/shelbeii/ferry/releases/download/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/shelbeii/ferry/releases/download/")
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		ver := strings.TrimPrefix(parts[0], "v")
		file := filepath.Base(parts[1])
		p := filepath.Join(dir, ver, file)
		b, err := os.ReadFile(p)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(b)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	if err := http.ListenAndServe(addr, mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
