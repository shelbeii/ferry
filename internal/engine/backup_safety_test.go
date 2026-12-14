package engine

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/captain/ferry/internal/proto"
	"io"
	"os"
	"path/filepath"
	"testing"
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
