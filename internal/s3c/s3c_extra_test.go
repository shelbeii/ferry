package s3c

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPutFileZeroBytesDoesNotUseChunkedEncoding(t *testing.T) {
	var gotCL int64 = -999
	var gotTE []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCL = r.ContentLength
		gotTE = r.TransferEncoding
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cl, err := New(srv.URL, "bucket", "us-east-1", "ak", "sk", true)
	if err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(t.TempDir(), "empty.bin")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cl.PutFile(context.Background(), "empty.bin", empty); err != nil {
		t.Fatalf("0 字节 PutFile 失败：%v", err)
	}
	if gotCL != 0 || len(gotTE) != 0 {
		t.Fatalf("0 字节 PUT 不应发送 chunked：ContentLength=%d TE=%v", gotCL, gotTE)
	}
}

func TestDoDoesNotFollowRedirectAndListErrorsOnTruncatedWithoutToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") == "2" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>`))
			return
		}
		w.Header().Set("Location", "http://127.0.0.1:1/redirected")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	cl, err := New(srv.URL, "bucket", "us-east-1", "ak", "sk", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.Delete(context.Background(), "k"); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("307 重定向应直接返回 307 错误而非自动跟随：%v", err)
	}
	if _, err := cl.List(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "截断") {
		t.Fatalf("IsTruncated=true 且无 NextContinuationToken 应报错：%v", err)
	}
}
