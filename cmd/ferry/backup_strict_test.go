package main

import (
	"github.com/captain/ferry/internal/proto"
	"testing"
)

func TestReviewStrictBackup(t *testing.T) {
	st := proto.BackupStatus{ManualRuns: map[string]proto.BackupRun{}}
	if requireUploaded(st) == nil {
		t.Fatal("unknown outcome")
	}
	for _, r := range []proto.BackupRun{{OK: true}, {OK: true, UploadError: "pending"}, {OK: false}, {OK: true, Uploaded: "s3://test"}} {
		st.ManualRuns["a"] = r
		if (requireUploaded(st) == nil) != (r.Uploaded != "") {
			t.Fatalf("%+v", r)
		}
	}
}

func TestReviewDesktopCommandFlags(t *testing.T) {
	for _, args := range [][]string{
		{"backup", "prod", "run", "db", "--require-upload"},
		{"backup", "prod", "status", "--with-files", "-c", "ferry.yaml"},
		{"backup", "prod", "retry-upload", "--retry-policy", "token"},
		{"audit", "prod", "--page", "--local", "--limit", "500", "--audit-preview"},
		{"forward", "drain", "abc123"},
	} {
		if _, err := parseArgs(args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
}
