package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
)

func TestBackupFailureRetainsDetails(t *testing.T) {
	status := proto.BackupStatus{Verified: []proto.BackupVerifyResult{
		{State: "matched", OK: true}, {State: "failed", Error: "bad"}, {State: "readable", OK: true},
	}, RestoreFailure: &proto.BackupRestoreFailure{Code: "snapshot_failed", Target: "prod", File: "data"}}
	data, _ := json.Marshal(status)
	var out proto.BackupStatus
	err := decodeBackupResult(&proto.Result{RC: proto.CodeFailed, Msg: "failed", Data: data}, &out)
	if err == nil || len(out.Verified) != 3 || out.Verified[1].Error != "bad" || out.RestoreFailure == nil || out.RestoreFailure.Target != "prod" {
		t.Fatalf("data lost %+v %v", out, err)
	}
}

func TestBackupDownloadComparesDigestBeforePublish(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "db.gz")
	file := proto.BackupFile{Name: "db.gz", Size: 4, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("good")))}
	save := func(text string) error {
		return saveBackupDownload(dest, file, func(w io.Writer) error { _, err := io.WriteString(w, text); return err }, func(int64, int64) {})
	}
	for _, text := range []string{"evil", "x"} {
		if err := save(text); err == nil {
			t.Fatal("invalid download accepted")
		}
		if contents, err := os.ReadDir(filepath.Dir(dest)); err != nil || len(contents) > 0 {
			t.Fatal("bad file published")
		}
	}
	if err := save("good"); err != nil {
		t.Fatal(err)
	}
	if err := save("good"); err == nil {
		t.Fatal("overwrote existing download")
	}
}

func TestBackupDownloadContextCancelCleansTempFile(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "db.gz")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	chunksWritten := 0
	err := saveBackupDownloadContext(ctx, dest, proto.BackupFile{Name: "db.gz", Size: 10 << 20}, func(w io.Writer) error {
		chunk := make([]byte, 32<<10)
		for i := 0; i < 320; i++ {
			if _, err := w.Write(chunk); err != nil {
				return err
			}
			chunksWritten++
			if chunksWritten == 2 {
				cancel()
			}
		}
		return nil
	}, func(int64, int64) {})
	if !errors.Is(err, remote.ErrCanceled) {
		t.Fatalf("期望返回 remote.ErrCanceled，实际：%v", err)
	}
	if chunksWritten > 3 {
		t.Fatalf("取消后未立即停止写入，已写入 %d 块", chunksWritten)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("取消备份下载后不应残留临时文件：%v, %v", entries, err)
	}
}
