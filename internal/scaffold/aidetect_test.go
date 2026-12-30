package scaffold

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/captain/ferry/internal/ai"
)

// 假模型（OpenAI 兼容、不支持流式）：按顺序调用工具，记下每次请求的内容。
type fakeAI struct {
	mu      sync.Mutex
	replies []string
	bodies  []string
}

func (f *fakeAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(r.Body)
	f.bodies = append(f.bodies, string(b))
	if len(f.replies) == 0 {
		http.Error(w, `{"error":{"message":"没有更多回复"}}`, 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, f.replies[0])
	f.replies = f.replies[1:]
}

// call 模型这一轮调用一个工具。
func call(id, name string, args any) string {
	a, _ := json.Marshal(args)
	m := map[string]any{"choices": []any{map[string]any{"finish_reason": "tool_calls", "message": map[string]any{
		"role": "assistant", "content": "",
		"tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": string(a)}}},
	}}}, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 10}}
	b, _ := json.Marshal(m)
	return string(b)
}

func say(text string) string {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": text}}}})
	return string(b)
}

func TestAIDetect(t *testing.T) {
	dir := t.TempDir()
	write := func(p, s string) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("server/Cargo.toml", "[package]\nname = \"shop-api\"\n")
	write("server/src/main.rs", "fn main() {}\n")
	write("server/config.toml", "port = 9090\n")
	write(".env", "DB_PASSWORD=super-secret-value\n")
	write("node_modules/x/index.js", "x")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	os.WriteFile(outside, []byte("outside-content"), 0o644)

	app := map[string]any{"name": "shop-api", "type": "binary", "kind": "Rust（Cargo）", "workdir": "server",
		"command": "cargo build --release --target x86_64-unknown-linux-gnu", "artifact": "server/target/x86_64-unknown-linux-gnu/release/shop-api",
		"port": 9090, "reason": "server/Cargo.toml 是 Rust 工程，config.toml 里 port = 9090", "notes": []string{"要装 Linux 交叉编译工具链"}}
	bad := map[string]any{}
	for k, v := range app {
		bad[k] = v
	}
	bad["workdir"] = "srv"
	fm := &fakeAI{replies: []string{
		call("c1", "read_file", map[string]any{"path": ".env"}),
		call("c2", "read_file", map[string]any{"path": "../" + filepath.Base(filepath.Dir(outside)) + "/outside.txt"}),
		call("c3", "find_files", map[string]any{"pattern": "*.toml"}),
		call("c4", "read_file", map[string]any{"path": "server/config.toml"}),
		call("c5", "submit_apps", map[string]any{"apps": []any{bad}, "summary": "x"}),
		call("c6", "submit_apps", map[string]any{"apps": []any{app}, "summary": "找到一个 Rust 后端。"}),
		say("找到一个 Rust 后端，要确认交叉编译。"),
	}}
	srv := httptest.NewServer(fm)
	defer srv.Close()
	p, err := ai.NewProvider(ai.Config{Provider: ai.OpenAI, BaseURL: srv.URL + "/v1", Model: "m", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	var progress []string
	r, err := AIDetect(context.Background(), dir, AIOptions{Provider: p, Hint: "后端是 Rust", Emit: func(ev ai.Event) {
		if ev.Type == "output" {
			progress = append(progress, ev.Text)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Apps) != 1 {
		t.Fatalf("应有 1 个应用：%+v", r.Apps)
	}
	a := r.Apps[0]
	if !a.AI || a.Reason == "" || a.Type != "binary" || a.Workdir != "server" || a.Port != 9090 || len(a.Notes) != 1 {
		t.Fatalf("应用不对：%+v", a)
	}
	if r.Summary != "找到一个 Rust 后端。" || r.Usage.Input == 0 {
		t.Fatalf("总结、用量不对：%q %+v", r.Summary, r.Usage)
	}
	all := strings.Join(fm.bodies, "\n")
	for _, leak := range []string{"super-secret-value", "outside-content"} {
		if strings.Contains(all, leak) {
			t.Fatalf("不该发给模型：%s", leak)
		}
	}
	for _, want := range []string{"不能读", "只能看项目目录里的东西", "server/Cargo.toml", "port = 9090", "workdir srv 不是项目里的目录", "后端是 Rust", "node_modules/（没有展开）"} {
		if !strings.Contains(all, want) && !strings.Contains(all, jsonEscape(want)) {
			t.Fatalf("请求里应有 %q", want)
		}
	}
	if len(progress) == 0 {
		t.Fatal("应有读文件的进展")
	}
}

func jsonEscape(s string) string {
	b, _ := json.Marshal(s)
	return strings.Trim(string(b), `"`)
}

// 模型说完话却没有交回结果：报错，带上它说的话。
func TestAIDetectNoSubmit(t *testing.T) {
	dir := t.TempDir()
	fm := &fakeAI{replies: []string{say("这个目录是空的，没有能部署的东西。")}}
	srv := httptest.NewServer(fm)
	defer srv.Close()
	p, _ := ai.NewProvider(ai.Config{Provider: ai.OpenAI, BaseURL: srv.URL + "/v1", Model: "m", APIKey: "k"})
	_, err := AIDetect(context.Background(), dir, AIOptions{Provider: p})
	if err == nil || !strings.Contains(err.Error(), "目录是空的") {
		t.Fatalf("应报没有结果：%v", err)
	}
}

// 规则认对了的应用原样保留（不标 AI）。
func TestMergeAIAppsKeepsRules(t *testing.T) {
	rules := []Suggestion{{Name: "api", Type: "binary", Workdir: ".", Command: "go build -o build/api .", Artifact: "build/api", Kind: "Go 程序", Notes: []string{"规则的提醒"}}}
	got := mergeAIApps(t.TempDir(), rules, []aiApp{
		{Name: "api", Type: "binary", Workdir: "./", Command: "go build -o build/api .", Artifact: "build/api", Reason: "go.mod"},
		{Name: "API", Type: "static", Workdir: ".", Artifact: "web/dist", Reason: "vite"},
	})
	if len(got) != 2 || got[0].AI || got[0].Notes[0] != "规则的提醒" || !got[1].AI || got[1].Name != "API-2" {
		t.Fatalf("合并不对：%+v", got)
	}
}

func TestSensitive(t *testing.T) {
	for _, n := range []string{".env", ".env.production", "id_rsa", "server.key", "cert.pem", ".npmrc", "keystore.jks"} {
		if !sensitive(n) {
			t.Errorf("%s 应不能读", n)
		}
	}
	for _, n := range []string{".env.example", "application.yml", "pom.xml", "Makefile"} {
		if sensitive(n) {
			t.Errorf("%s 应能读", n)
		}
	}
}

func TestAIGrepFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(p string, b []byte) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("server/config.toml", []byte("port = 9090\npassword=leakedPass99\n"))
	write("Dockerfile", []byte("FROM alpine\nEXPOSE 9090\n"))
	write(".env", []byte("PORT=9090\nSECRET=topsecret\n"))
	write("node_modules/pkg/index.js", []byte("const port = 9090;\n"))
	write("bin/app", []byte{0x00, '9', '0', '9', '0'})

	fs := &aiFS{root: dir}
	out, err := fs.grep("9090", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "server/config.toml:1:") || !strings.Contains(out, "Dockerfile:2:") {
		t.Fatalf("应命中 config.toml 与 Dockerfile：\n%s", out)
	}
	for _, skip := range []string{".env", "node_modules", "bin/app"} {
		if strings.Contains(out, skip) {
			t.Fatalf("不应搜到 %s：\n%s", skip, out)
		}
	}
	onlyToml, err := fs.grep("password", "*.toml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(onlyToml, "leakedPass99") || !strings.Contains(onlyToml, "server/config.toml:2:") {
		t.Fatalf("grep 结果应脱敏且按 glob 过滤：\n%s", onlyToml)
	}
}

func TestAIFSParallelReadRaceAndBudget(t *testing.T) {
	dir := t.TempDir()
	chunk := strings.Repeat("a", 20<<10)
	for i := range 30 {
		p := filepath.Join(dir, "f"+string(rune('a'+i%26))+string(rune('0'+i/26))+".txt")
		if err := os.WriteFile(p, []byte(chunk), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fs := &aiFS{root: dir}
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := "f" + string(rune('a'+i%26)) + string(rune('0'+i/26)) + ".txt"
			_, _ = fs.readFile(name, 0)
		}(i)
	}
	wg.Wait()
	if fs.read > aiReadTotal {
		t.Fatalf("并发读取超出总额度：%d > %d", fs.read, aiReadTotal)
	}
}

func TestMergeAIAppsPreservesFixes(t *testing.T) {
	rules := []Suggestion{{
		Name: "api", Type: "python", Workdir: ".", Artifact: ".", Port: 8000,
		Exec: []string{"${running}/.venv/bin/uvicorn", "main:app"},
	}}
	// AI 修正了 exec 并把误判的端口清零：不能被 sameRule 丢弃
	got := mergeAIApps(t.TempDir(), rules, []aiApp{{
		Name: "api", Type: "python", Workdir: ".", Artifact: ".", Port: 0,
		Exec:   []string{"${running}/.venv/bin/gunicorn", "wsgi:app"},
		Reason: "实际是后台 worker 且用 gunicorn",
	}})
	if len(got) != 1 || !got[0].AI || got[0].Port != 0 || got[0].Exec[0] != "${running}/.venv/bin/gunicorn" {
		t.Fatalf("AI 的修正不应被 sameRule 覆盖：%+v", got)
	}
}

func TestB185ReadFileNonUTF8LargeFileNoInfiniteLoop(t *testing.T) {
	dir := t.TempDir()
	// 构造 > 30 KiB 的非 UTF-8（GBK 中文）文本文件，在偏移 100 与 24 KiB 附近均含非 UTF-8 字节
	data := make([]byte, 32<<10)
	for i := range data {
		data[i] = 'a'
	}
	// GBK "中文" = 0xD6 0xD0 0xCE 0xC4（非合法 UTF-8）
	copy(data[100:], []byte{0xD6, 0xD0, 0xCE, 0xC4})
	copy(data[aiReadMax-2:], []byte{0xD6, 0xD0, 0xCE, 0xC4})
	if err := os.WriteFile(filepath.Join(dir, "legacy-gbk.xml"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	fs := &aiFS{root: dir}
	var offset int64
	reads := 0
	for {
		reads++
		if reads > 5 {
			t.Fatalf("读取 >24KiB 非 UTF-8 文件陷入死循环（reads=%d offset=%d）", reads, offset)
		}
		out, err := fs.readFile("legacy-gbk.xml", offset)
		if err != nil {
			t.Fatalf("第 %d 次 readFile(offset=%d) 失败：%v", reads, offset, err)
		}
		const marker = "要接着读用 offset: "
		idx := strings.Index(out, marker)
		if idx < 0 {
			break
		}
		rest := out[idx+len(marker):]
		var next int64
		for i := 0; i < len(rest) && rest[i] >= '0' && rest[i] <= '9'; i++ {
			next = next*10 + int64(rest[i]-'0')
		}
		if next <= offset {
			t.Fatalf("第 %d 次续读没有向前推进：offset=%d next=%d", reads, offset, next)
		}
		offset = next
	}
	if reads != 2 {
		t.Fatalf("32 KiB 文件应在 2 次读取内读完，实际 %d 次", reads)
	}
	if fs.read != len(data) {
		t.Fatalf("读取预算应正确扣减：got=%d want=%d", fs.read, len(data))
	}

	// 极端情况：预算仅剩 1 字节且首字节为 0xE4，也不得裁剪到 0 字节导致死循环
	fsTiny := &aiFS{root: dir, read: aiReadTotal - 1}
	if err := os.WriteFile(filepath.Join(dir, "tiny.txt"), []byte{0xE4, 0xB8, 0xAD, 'x'}, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := fsTiny.readFile("tiny.txt", 0)
	if err != nil || !strings.Contains(out, "offset: 1") || fsTiny.read != aiReadTotal {
		t.Fatalf("预算剩 1 字节时不得回退至 0 字节：out=%q read=%d err=%v", out, fsTiny.read, err)
	}
}

func TestB185ReadFilePreservesUTF8BoundarySplit(t *testing.T) {
	dir := t.TempDir()
	// 构造恰好让 3 字节 UTF-8 汉字 '中'（E4 B8 AD）跨过 aiReadMax 边界的文件
	var b strings.Builder
	b.WriteString(strings.Repeat("a", aiReadMax-1))
	b.WriteString("中文尾部")
	if err := os.WriteFile(filepath.Join(dir, "utf8.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	fs := &aiFS{root: dir}
	part1, err := fs.readFile("utf8.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(part1, "offset: 24575") {
		t.Fatalf("跨边界的 UTF-8 字符应回退 1 字节到 24575：%q", part1[max(0, len(part1)-100):])
	}
	part2, err := fs.readFile("utf8.txt", aiReadMax-1)
	if err != nil {
		t.Fatal(err)
	}
	if part2 != "中文尾部" {
		t.Fatalf("续读应从完整汉字开始：got=%q", part2)
	}
}
