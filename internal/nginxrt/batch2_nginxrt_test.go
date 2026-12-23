package nginxrt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDownloadRequiresValidCaseInsensitiveChecksum(t *testing.T) {
	elf := append([]byte("\x7fELF"), make([]byte, 32)...)
	sum := sha256.Sum256(elf)
	shaHex := hex.EncodeToString(sum[:])

	var checksum string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.json" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"contents": []Entry{{
					Name: "nginx", Version: "1.28.0", Arch: "x86_64", OS: "linux",
					Filename: "nginx-1.28.0-x86_64-linux", Size: int64(len(elf)), Checksum: checksum,
				}},
			})
			return
		}
		_, _ = w.Write(elf)
	}))
	defer srv.Close()

	// 1. 空校验和应拒绝
	checksum = ""
	if _, err := Download(context.Background(), srv.URL, "1.28", "x86_64", t.TempDir(), nil); err == nil {
		t.Fatal("缺少校验和时必须拒绝")
	}
	// 2. 未知算法应拒绝
	checksum = "md5:deadbeef"
	if _, err := Download(context.Background(), srv.URL, "1.28", "x86_64", t.TempDir(), nil); err == nil {
		t.Fatal("未知校验算法时必须拒绝")
	}
	// 3. 大写 SHA256: 匹配应通过，错值应拒绝
	checksum = "SHA256:" + "0000000000000000000000000000000000000000000000000000000000000000"
	if _, err := Download(context.Background(), srv.URL, "1.28", "x86_64", t.TempDir(), nil); err == nil {
		t.Fatal("大写 SHA256 错误值必须拒绝")
	}
	checksum = "SHA256:" + shaHex
	if _, err := Download(context.Background(), srv.URL, "1.28", "x86_64", t.TempDir(), nil); err != nil {
		t.Fatalf("大写 SHA256 正确值应通过：%v", err)
	}
}
