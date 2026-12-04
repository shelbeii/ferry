package artifact

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
)

func TestStaticExcludeCheckPackAndManifest(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("index.html", "<html>ok</html>")
	mustWrite("assets/app.js", "console.log(1)")
	mustWrite("assets/app.js.map", "source-map-should-be-excluded")
	mustWrite("debug/secret.txt", "debug-should-be-excluded")

	// 将被排除的文件改成较新时间，校验 newestFile 也会跳过被排除文件
	oldTime := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(filepath.Join(dir, "index.html"), oldTime, oldTime)
	_ = os.Chtimes(filepath.Join(dir, "assets", "app.js"), oldTime, oldTime)

	app := &config.App{
		Name: "web",
		Type: "static",
		Artifact: config.Artifact{
			Path:    dir,
			Exclude: []string{"*.map", "debug"},
		},
	}

	// 1. Check 应只统计未排除的 2 个文件
	info, err := Check(app, dir, time.Time{}, "")
	if err != nil {
		t.Fatalf("Check 失败：%v", err)
	}
	if info.Files != 2 {
		t.Fatalf("预期仅统计 2 个文件（排除 *.map 与 debug/），实际 %d", info.Files)
	}
	wantSize := int64(len("<html>ok</html>") + len("console.log(1)"))
	if info.Size != wantSize {
		t.Fatalf("预期大小 %d，实际 %d", wantSize, info.Size)
	}

	// 2. notBefore 检查应忽略被排除的新文件（因有效文件均为旧文件，应判定早于构建开始）
	if _, err := Check(app, dir, time.Now().Add(-1*time.Minute), ""); err == nil || !strings.Contains(err.Error(), "早于本次构建") {
		t.Fatalf("仅被排除文件是新的时应报早于构建时间，实际：%v", err)
	}

	// 3. SiteManifestExclude 不应包含被排除文件
	manifest, err := SiteManifestExclude(dir, Excludes(app))
	if err != nil {
		t.Fatalf("SiteManifestExclude 失败：%v", err)
	}
	var mPaths []string
	for _, f := range manifest {
		mPaths = append(mPaths, f.Path)
	}
	if !slices.Equal(mPaths, []string{"assets/app.js", "index.html"}) {
		t.Fatalf("manifest 路径异常：%v", mPaths)
	}

	// 4. PackDirOnlyExclude 打包产物不应包含 *.map 和 debug/
	outTar := filepath.Join(t.TempDir(), "web.tar.gz")
	if err := PackDirOnlyExclude(dir, outTar, nil, Excludes(app)); err != nil {
		t.Fatalf("PackDirOnlyExclude 失败：%v", err)
	}
	f, err := os.Open(outTar)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var tarNames []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		tarNames = append(tarNames, h.Name)
	}
	for _, name := range tarNames {
		if strings.HasSuffix(name, ".map") || strings.HasPrefix(name, "debug") {
			t.Fatalf("tar 包中不应包含被排除条目 %q（全部条目：%v）", name, tarNames)
		}
	}
	if !slices.Contains(tarNames, "index.html") || !slices.Contains(tarNames, "assets/app.js") {
		t.Fatalf("tar 包缺少正常静态文件：%v", tarNames)
	}

	// 5. 若误把 index.html 排除，Check 应报错
	badApp := &config.App{
		Name:     "web",
		Type:     "static",
		Artifact: config.Artifact{Path: dir, Exclude: []string{"*.html"}},
	}
	if _, err := Check(badApp, dir, time.Time{}, ""); err == nil || !strings.Contains(err.Error(), "被 artifact.exclude 排除") {
		t.Fatalf("排除入口文件应报错，实际：%v", err)
	}
}
