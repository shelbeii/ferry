package jdk

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectComputesFullFileSHA256WithTrailingPadding(t *testing.T) {
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	tw := tar.NewWriter(gw)
	writeEntry := func(name, body string) {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	writeEntry("jdk-17/release", "OS_NAME=\"Linux\"\nOS_ARCH=\"x86_64\"\nJAVA_VERSION=\"17.0.13\"\nJAVA_RUNTIME_VERSION=\"17.0.13+11\"\nIMPLEMENTOR=\"Eclipse Adoptium\"\n")
	writeEntry("jdk-17/bin/java", strings.Repeat("ELF", 4096))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	// 添加额外尾部 0 填充，模拟真实 JDK tar.gz 在两个 EOF 块后仍有未读完的字节
	if _, err := gw.Write(make([]byte, 16384)); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "jdk17.tar.gz")
	if err := os.WriteFile(p, gzBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256(gzBuf.Bytes())
	wantHex := hex.EncodeToString(wantSum[:])

	meta, err := Inspect(p)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if meta.SHA256 != wantHex {
		t.Fatalf("Inspect SHA256=%s, want full-file SHA256=%s", meta.SHA256, wantHex)
	}
}
