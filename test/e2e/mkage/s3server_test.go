package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/s3c"
)

func TestSigV4S3ServerRoundTrip(t *testing.T) {
	srv := httptest.NewServer(newSigV4S3("minioadmin", "minioadminpass"))
	defer srv.Close()

	// 探活接口免鉴权
	resp, err := http.Get(srv.URL + "/minio/health/live")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("health probe failed: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()

	ctx := context.Background()
	cl, err := s3c.New(srv.URL, "ferrybkp", "us-east-1", "minioadmin", "minioadminpass", true)
	if err != nil {
		t.Fatal(err)
	}

	// 建桶前列出对象必须返回 NoSuchBucket
	if _, err := cl.List(ctx, "ferry/"); err == nil || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Fatalf("建桶前 List 应报 NoSuchBucket，实际：%v", err)
	}

	// SigV4 建桶（支持幂等 409）
	if err := makeBucket(srv.URL, "ferrybkp", "minioadmin", "minioadminpass"); err != nil {
		t.Fatalf("makeBucket 失败：%v", err)
	}
	if err := makeBucket(srv.URL, "ferrybkp", "minioadmin", "minioadminpass"); err != nil {
		t.Fatalf("重复 makeBucket 应容忍 409，实际：%v", err)
	}

	// 单文件 PUT + 分片上传 + LIST + GET + DELETE
	dir := t.TempDir()
	small := filepath.Join(dir, "small.age")
	if err := os.WriteFile(small, []byte("age-encrypted-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cl.PutFile(ctx, "ferry/bkpproj/bkp-srv/sqldb/sqldb-1.gz.age", small); err != nil {
		t.Fatalf("单文件 PutFile 失败：%v", err)
	}

	cl.PartSize, cl.MultipartAbove = 4, 8
	big := filepath.Join(dir, "big.age")
	if err := os.WriteFile(big, []byte("0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cl.PutFile(ctx, "ferry/bkpproj/bkp-srv/sqldb/sqldb-2.gz.age", big); err != nil {
		t.Fatalf("分片 PutFile 失败：%v", err)
	}

	objs, err := cl.List(ctx, "ferry/bkpproj/bkp-srv/sqldb/")
	if err != nil || len(objs) != 2 {
		t.Fatalf("List 结果不符：objs=%+v err=%v", objs, err)
	}

	var got bytes.Buffer
	if _, err := cl.Get(ctx, "ferry/bkpproj/bkp-srv/sqldb/sqldb-2.gz.age", &got); err != nil || got.String() != "0123456789abcdef" {
		t.Fatalf("Get 分片结果不符：%q err=%v", got.String(), err)
	}

	if err := cl.Delete(ctx, "ferry/bkpproj/bkp-srv/sqldb/sqldb-1.gz.age"); err != nil {
		t.Fatalf("Delete 失败：%v", err)
	}
	if objs, err := cl.List(ctx, "ferry/bkpproj/bkp-srv/sqldb/"); err != nil || len(objs) != 1 {
		t.Fatalf("Delete 后 List 应剩 1 个对象：objs=%+v err=%v", objs, err)
	}

	// 校验错误 AccessKey 与错误 SecretKey 均会被真实 SigV4 验签拦截
	badAK, _ := s3c.New(srv.URL, "ferrybkp", "us-east-1", "wrong-ak", "minioadminpass", true)
	if _, err := badAK.List(ctx, ""); err == nil || !strings.Contains(err.Error(), "InvalidAccessKeyId") {
		t.Fatalf("错误 AccessKey 应返回 InvalidAccessKeyId，实际：%v", err)
	}
	badSK, _ := s3c.New(srv.URL, "ferrybkp", "us-east-1", "minioadmin", "wrong-sk", true)
	if _, err := badSK.List(ctx, ""); err == nil || !strings.Contains(err.Error(), "SignatureDoesNotMatch") {
		t.Fatalf("错误 SecretKey 应返回 SignatureDoesNotMatch，实际：%v", err)
	}
}
