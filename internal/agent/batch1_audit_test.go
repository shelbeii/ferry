package agent

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestRequiredEnvChecksComposeEnv(t *testing.T) {
	spec := &proto.AppSpec{
		Name: "stack",
		Type: proto.TypeCompose,
		Compose: &proto.ComposeSpec{
			Project: "shop-stack",
			Files:   []string{"docker-compose.yml"},
			Env: map[string]string{
				"APP_ENV": "prod",
				"EMPTY":   "",
			},
		},
		Requirements: &proto.ServiceRequirements{
			RequiredEnv:        []string{"APP_ENV", "EMPTY", "MISSING", "SECRET_KEY"},
			AvailableSecretEnv: []string{"SECRET_KEY"},
		},
	}
	report := &proto.Preflight{}
	(&Agent{}).checkServiceRequirements(spec, report)
	if len(report.Problems) != 2 {
		t.Fatalf("应仅报告 EMPTY 和 MISSING 两个问题，实际：%v", report.Problems)
	}
	joined := strings.Join(report.Problems, "\n")
	if strings.Contains(joined, "APP_ENV") || strings.Contains(joined, "SECRET_KEY") {
		t.Fatalf("Compose.Env 与密钥中的非空变量不应误报缺失：%v", report.Problems)
	}
	if !strings.Contains(joined, "EMPTY") || !strings.Contains(joined, "MISSING") {
		t.Fatalf("应报出空值与缺失变量：%v", report.Problems)
	}
}

func TestDockerRegistryPullWithPlatform(t *testing.T) {
	f := newFake(t)
	spec := sampleDockerSpec(f.root, "api")
	spec.Docker.Transfer = proto.DockerTransferRegistry
	spec.Docker.Platform = "linux/arm64"

	ref := "registry.example.com/myapp:v1"
	spec.Docker.Image = ref
	inspectCmd := "docker image inspect --format '{{.Id}}\t{{.Size}}\t{{.Architecture}}\t{{.Os}}' " + shellQuote(ref) + " 2>&1"
	pullCmd := "docker pull --platform 'linux/arm64' " + shellQuote(ref) + " 2>&1"

	// 1. pull: always 应带 --platform 拉取
	f.shellOut = map[string]string{
		pullCmd:    "Pulled\n",
		inspectCmd: "sha256:aaaa1111\t2048\tarm64\tlinux\n",
	}
	tmp := t.TempDir()
	meta := t.TempDir()
	ag := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}}
	rel := proto.ReleaseSpec{
		App: "api", ID: "20261202-100001-aaaa",
		Docker: &proto.DockerRelease{SourceImage: ref, Transfer: proto.DockerTransferRegistry, Pull: proto.DockerPullAlways},
	}
	if _, err := ag.placeDockerRelease(&spec, rel, t.TempDir(), tmp, meta); err != nil {
		t.Fatalf("pull always 带 platform 失败：%v", err)
	}
	if !slices.Contains(f.calls, "sh "+pullCmd) {
		t.Fatalf("期望执行带 --platform 的 docker pull，实际命令：%v", f.calls)
	}

	// 2. pull: missing 当本机镜像架构为 amd64 但配置要求 linux/arm64 时应重新按平台拉取
	f2 := newFake(t)
	pulled := false
	wrap := &pullPlatformSys{
		fakeSys:    f2,
		inspectCmd: inspectCmd,
		pullCmd:    pullCmd,
		onPull:     func() { pulled = true },
		isPulled:   func() bool { return pulled },
	}
	ag2 := &Agent{Sys: wrap, Out: io.Discard, req: &proto.Request{Root: f2.root, Project: "shop", Target: "prod"}}
	relMissing := proto.ReleaseSpec{
		App: "api", ID: "20261202-100002-bbbb",
		Docker: &proto.DockerRelease{SourceImage: ref, Transfer: proto.DockerTransferRegistry, Pull: proto.DockerPullMissing},
	}
	dm, err := ag2.placeDockerRelease(&spec, relMissing, t.TempDir(), t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("pull missing 跨架构重拉失败：%v", err)
	}
	if !pulled {
		t.Fatal("本地架构为 amd64 与目标 linux/arm64 不匹配时应触发带 --platform 的重新拉取")
	}
	if dm.Arch != "arm64" {
		t.Fatalf("拉取后镜像架构应为 arm64，实际：%q", dm.Arch)
	}
}

type pullPlatformSys struct {
	*fakeSys
	inspectCmd string
	pullCmd    string
	onPull     func()
	isPulled   func() bool
}

func (p *pullPlatformSys) Shell(cmd string, timeout time.Duration) (string, error) {
	p.calls = append(p.calls, cmd)
	if cmd == p.pullCmd {
		p.onPull()
		return "Pulled\n", nil
	}
	if cmd == p.inspectCmd {
		if p.isPulled() {
			return "sha256:bbbb2222\t2048\tarm64\tlinux\n", nil
		}
		return "sha256:cccc3333\t2048\tamd64\tlinux\n", nil
	}
	return "", nil
}

type flakyProbeSys struct {
	*fakeSys
	failUntil time.Time
	failAt    time.Time
	failedMid bool
}

func (s *flakyProbeSys) Probe(proto.Health) error {
	if s.now.Before(s.failUntil) {
		return errors.New("starting")
	}
	if !s.failAt.IsZero() && !s.failedMid && !s.now.Before(s.failAt) {
		s.failedMid = true
		return errors.New("transient blip")
	}
	return nil
}

func TestWaitProbeHonorsStableSec(t *testing.T) {
	// 1. 要求稳定 3s，中途在 t+2s 闪断一次，应重置计时直到连续稳定满 3s 才通过
	f := newFake(t)
	start := f.now
	sys := &flakyProbeSys{
		fakeSys:   f,
		failUntil: start.Add(500 * time.Millisecond),
		failAt:    start.Add(2 * time.Second),
	}
	a := &Agent{Sys: sys, Out: io.Discard, req: &proto.Request{}}
	spec := &proto.AppSpec{
		Name:   "web",
		Type:   proto.TypeStatic,
		Health: proto.Health{HTTP: "http://127.0.0.1:8080/", TimeoutSec: 20, StableSec: 3},
	}
	if err := a.waitProbe(spec); err != nil {
		t.Fatalf("waitProbe 应在闪断后重新稳定通过：%v", err)
	}
	if elapsed := f.now.Sub(start); elapsed < 5*time.Second {
		t.Fatalf("闪断发生在 t+2s 且要求稳定 3s，总耗时应 >= 5s，实际 %v", elapsed)
	}

	// 2. 超时不足以满足 StableSec 时必须失败
	f2 := newFake(t)
	sys2 := &flakyProbeSys{fakeSys: f2, failUntil: f2.now.Add(2 * time.Second)}
	a2 := &Agent{Sys: sys2, Out: io.Discard, req: &proto.Request{}}
	specShort := &proto.AppSpec{
		Name:   "web",
		Type:   proto.TypeStatic,
		Health: proto.Health{HTTP: "http://127.0.0.1:8080/", TimeoutSec: 3, StableSec: 5},
	}
	if err := a2.waitProbe(specShort); err == nil {
		t.Fatal("超时前未达到 StableSec 时 waitProbe 应返回失败")
	}
}

func TestSyncSiteFilesWildcardKeepAndStaleDir(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	mustWrite := func(root, rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 服务器旧目录：有受通配符保护的 config/env.js、旧文件 config/old.css、以及只在新版中不存在的 legacy/custom.json
	mustWrite(dst, "index.html", "old-index")
	mustWrite(dst, "config/env.js", "server-secret-config")
	mustWrite(dst, "config/old.css", "stale-css")
	mustWrite(dst, "legacy/custom.json", "keep-in-stale-dir")
	mustWrite(dst, "legacy/remove.txt", "should-be-removed")
	mustWrite(dst, "gone/a.txt", "should-be-removed-dir")

	// 新版本：包含 config/env.js（应跳过不覆盖）与 config/theme.css，完全没有 legacy/ 和 gone/
	mustWrite(src, "index.html", "new-index")
	mustWrite(src, "config/env.js", "pkg-default-config")
	mustWrite(src, "config/theme.css", "new-css")

	keep := []proto.KeepItem{
		{Path: "config/*.js"},
		{Path: "legacy/*.json"},
	}
	if _, err := syncSiteFiles(src, dst, keep); err != nil {
		t.Fatalf("syncSiteFiles 失败：%v", err)
	}

	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(rel)))
		if err != nil {
			return "<none>"
		}
		return string(b)
	}
	if read("index.html") != "new-index" {
		t.Fatalf("index.html 应更新，实际 %q", read("index.html"))
	}
	if read("config/env.js") != "server-secret-config" {
		t.Fatalf("匹配通配符 config/*.js 的文件应保留服务器原内容，实际 %q", read("config/env.js"))
	}
	if read("config/theme.css") != "new-css" {
		t.Fatalf("未匹配 keep 的新文件应写入，实际 %q", read("config/theme.css"))
	}
	if read("config/old.css") != "<none>" {
		t.Fatalf("未匹配 keep 的旧文件应删除，实际 %q", read("config/old.css"))
	}
	if read("legacy/custom.json") != "keep-in-stale-dir" {
		t.Fatalf("新版不含 legacy 目录时，匹配 legacy/*.json 的文件仍必须保留，实际 %q", read("legacy/custom.json"))
	}
	if read("legacy/remove.txt") != "<none>" {
		t.Fatalf("legacy 目录下未匹配 keep 的旧文件应删除，实际 %q", read("legacy/remove.txt"))
	}
	if _, err := os.Stat(filepath.Join(dst, "gone")); !os.IsNotExist(err) {
		t.Fatalf("不涉及 keep 的废弃目录 gone 应被整目录删除，err=%v", err)
	}
}
