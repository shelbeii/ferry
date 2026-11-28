package artifact

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func makeRawLayerTar(t *testing.T, name, content string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zstdBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeTarEntries(t *testing.T, outPath string, entries map[string][]byte) {
	t.Helper()
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	for name, data := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSplitClassicDockerSaveAndIncrementalReuse(t *testing.T) {
	l1Raw, l1Diff := makeRawLayerTar(t, "base.txt", strings.Repeat("base-layer-", 200))
	l2Raw, l2Diff := makeRawLayerTar(t, "app.txt", "version-1-code")

	cfgBytes, _ := json.Marshal(map[string]any{
		"os":           "linux",
		"architecture": "amd64",
		"rootfs": map[string]any{
			"type":     "layers",
			"diff_ids": []string{"sha256:" + l1Diff, "sha256:" + l2Diff},
		},
	})
	cfgSum := sha256.Sum256(cfgBytes)
	cfgName := hex.EncodeToString(cfgSum[:]) + ".json"

	manifestBytes, _ := json.Marshal([]map[string]any{{
		"Config":   cfgName,
		"RepoTags": []string{"myapp:v1"},
		"Layers":   []string{"layer1/layer.tar", "layer2/layer.tar"},
	}})

	tarPath := filepath.Join(t.TempDir(), "save.tar")
	writeTarEntries(t, tarPath, map[string][]byte{
		cfgName:            cfgBytes,
		"manifest.json":    manifestBytes,
		"layer1/layer.tar": l1Raw,               // 未压缩 tar
		"layer2/layer.tar": gzipBytes(t, l2Raw), // 已 gzip
	})

	outDir := filepath.Join(t.TempDir(), "out")
	layerDir := filepath.Join(outDir, "docker-layers")

	// 假设服务器已经缓存了 base 层 l1Diff
	res, err := SplitDockerImageTar(tarPath, "myapp:v1", "amd64", map[string]bool{l1Diff: true}, outDir, layerDir, "api", false)
	if err != nil {
		t.Fatalf("SplitDockerImageTar 失败：%v", err)
	}
	if res.Plan.ImageID != "sha256:"+hex.EncodeToString(cfgSum[:]) {
		t.Fatalf("ImageID 不匹配：%s", res.Plan.ImageID)
	}
	if res.ReusedLayers != 1 || len(res.NewLayerDiffIDs) != 1 || res.NewLayerDiffIDs[0] != l2Diff {
		t.Fatalf("增量复用统计异常：%+v", res)
	}
	if !res.Plan.Layers[0].Reused || res.Plan.Layers[1].Reused {
		t.Fatalf("层复用标记异常：%+v", res.Plan.Layers)
	}
	// l1 不应写出到 layerDir，l2 应写出且为有效 gzip 且解压后与 l2Raw 完全一致
	if _, err := os.Stat(filepath.Join(layerDir, l1Diff+".tar.gz")); err == nil {
		t.Error("已缓存的 l1 层不应重新写出")
	}
	l2File, err := os.Open(filepath.Join(layerDir, l2Diff+".tar.gz"))
	if err != nil {
		t.Fatalf("缺失层 l2 未写出：%v", err)
	}
	defer l2File.Close()
	gr, err := gzip.NewReader(l2File)
	if err != nil {
		t.Fatalf("l2 不是合法 gzip：%v", err)
	}
	gotRaw, _ := io.ReadAll(gr)
	gr.Close()
	if !bytes.Equal(gotRaw, l2Raw) {
		t.Error("l2 解压内容与原始层不一致")
	}

	// 架构不匹配时应报错
	if _, err := SplitDockerImageTar(tarPath, "myapp:v1", "arm64", nil, t.TempDir(), t.TempDir(), "api", true); err == nil || !strings.Contains(err.Error(), "架构") {
		t.Fatalf("架构不匹配时应拒绝，实际：%v", err)
	}
}

func TestSplitOCIArchiveWithAttestationAndZstd(t *testing.T) {
	l1Raw, l1Diff := makeRawLayerTar(t, "zstd-file.txt", strings.Repeat("hello-zstd-", 150))
	l1Zstd := zstdBytes(t, l1Raw)
	l1BlobSum := sha256.Sum256(l1Zstd)
	l1BlobHex := hex.EncodeToString(l1BlobSum[:])

	cfgBytes, _ := json.Marshal(map[string]any{
		"os":           "linux",
		"architecture": "arm64",
		"rootfs": map[string]any{
			"type":     "layers",
			"diff_ids": []string{"sha256:" + l1Diff},
		},
	})
	cfgSum := sha256.Sum256(cfgBytes)
	cfgHex := hex.EncodeToString(cfgSum[:])

	imgManifestBytes, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": "sha256:" + cfgHex, "size": len(cfgBytes)},
		"layers":        []map[string]any{{"mediaType": "application/vnd.oci.image.layer.v1.tar+zstd", "digest": "sha256:" + l1BlobHex, "size": len(l1Zstd)}},
	})
	imgManifestSum := sha256.Sum256(imgManifestBytes)
	imgManifestHex := hex.EncodeToString(imgManifestSum[:])

	// 构造含 attestation（unknown/unknown）与目标 arm64 清单的 OCI index.json（无 manifest.json）
	indexBytes, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"manifests": []map[string]any{
			{
				"mediaType":   "application/vnd.oci.image.manifest.v1+json",
				"digest":      "sha256:0000000000000000000000000000000000000000000000000000000000000000",
				"platform":    map[string]string{"os": "unknown", "architecture": "unknown"},
				"annotations": map[string]string{"vnd.docker.reference.type": "attestation-manifest"},
			},
			{
				"mediaType": "application/vnd.oci.image.manifest.v1+json",
				"digest":    "sha256:" + imgManifestHex,
				"platform":  map[string]string{"os": "linux", "architecture": "arm64"},
			},
		},
	})

	tarPath := filepath.Join(t.TempDir(), "oci.tar")
	writeTarEntries(t, tarPath, map[string][]byte{
		"index.json":                     indexBytes,
		"blobs/sha256/" + imgManifestHex: imgManifestBytes,
		"blobs/sha256/" + cfgHex:         cfgBytes,
		"blobs/sha256/" + l1BlobHex:      l1Zstd,
	})

	outDir := filepath.Join(t.TempDir(), "out")
	layerDir := filepath.Join(outDir, "docker-layers")
	res, err := SplitDockerImageTar(tarPath, "myapp:arm", "arm64", nil, outDir, layerDir, "api", false)
	if err != nil {
		t.Fatalf("OCI + zstd 拆分失败：%v", err)
	}
	if res.Plan.Arch != "arm64" || len(res.NewLayerDiffIDs) != 1 || res.NewLayerDiffIDs[0] != l1Diff {
		t.Fatalf("OCI 拆分结果异常：%+v", res)
	}
	// 验证 zstd 层已被转换为合法 gzip 且内容与原始 l1Raw 完全一致
	f, err := os.Open(filepath.Join(layerDir, l1Diff+".tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("转换后的层应为 gzip：%v", err)
	}
	got, _ := io.ReadAll(gr)
	gr.Close()
	if !bytes.Equal(got, l1Raw) {
		t.Error("zstd 转 gzip 后的层内容与原始 tar 不一致")
	}
}
