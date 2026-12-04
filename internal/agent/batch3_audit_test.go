package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestDumpCommandContainerExplicitPort(t *testing.T) {
	cases := []struct {
		name string
		item proto.BackupItem
		want string
	}{
		{
			name: "mysql container explicit port",
			item: proto.BackupItem{Kind: "mysql", Database: "app", Container: "mysql1", Port: 3307},
			want: "-h 127.0.0.1 -P 3307",
		},
		{
			name: "postgres container explicit port",
			item: proto.BackupItem{Kind: "postgres", Database: "app", Container: "pg1", Port: 5433},
			want: "-p 5433",
		},
		{
			name: "redis container explicit port",
			item: proto.BackupItem{Kind: "redis", Container: "rd1", Port: 6380},
			want: "-p 6380",
		},
		{
			name: "mongodb container explicit port",
			item: proto.BackupItem{Kind: "mongodb", Database: "app", Container: "mg1", Port: 27018},
			want: "--port 27018",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := dumpCommand(tc.item, nil, false)
			if !strings.Contains(cmd, tc.want) {
				t.Fatalf("dumpCommand(%s) = %q, want substring %q", tc.name, cmd, tc.want)
			}
		})
	}
}

func TestComposeSecretsServicesRejectsUnknownService(t *testing.T) {
	spec := &proto.AppSpec{
		Name: "stack",
		Type: proto.TypeCompose,
		Unit: "demo-stack.service",
		Compose: &proto.ComposeSpec{
			Project:         "demo-stack",
			AllServices:     []string{"api", "worker"},
			SecretsServices: []string{"api", "typo-svc"},
		},
	}
	_, err := composeOverrideYAML(spec, "demo", "prod", nil, true)
	if err == nil || !strings.Contains(err.Error(), "typo-svc") {
		t.Fatalf("expected unknown secretsServices error for typo-svc, got: %v", err)
	}
}

type composePullSys struct {
	fakeSys
	shells []string
}

func (c *composePullSys) Shell(cmd string, _ time.Duration) (string, error) {
	c.shells = append(c.shells, cmd)
	if strings.Contains(cmd, " config --services") {
		return "web\ncache\n", nil
	}
	return "", nil
}

func TestComposePullAlwaysRespectsProfiles(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, "stage")
	tmp := filepath.Join(root, "tmp")
	meta := filepath.Join(root, "meta")
	for _, d := range []string{stage, tmp, meta} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Create a valid gzipped tar bundle
	var tb bytes.Buffer
	gw := gzip.NewWriter(&tb)
	tw := tar.NewWriter(gw)
	content := []byte("services:\n  web:\n    image: nginx:alpine\n  cache:\n    image: redis:7\n  debug:\n    image: busybox\n    profiles: [debug]\n")
	if err := tw.WriteHeader(&tar.Header{Name: "compose.yaml", Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "bundle.tar.gz"), tb.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	sys := &composePullSys{}
	a := &Agent{
		Sys: sys,
		Out: io.Discard,
		req: &proto.Request{Project: "demo", Target: "prod"},
	}
	spec := &proto.AppSpec{
		Name: "stack",
		Type: proto.TypeCompose,
		Unit: "demo-stack.service",
		Compose: &proto.ComposeSpec{
			Project:     "demo-stack",
			Files:       []string{"compose.yaml"},
			Profiles:    []string{"prod"},
			Pull:        proto.DockerPullAlways,
			AllServices: []string{"web", "cache", "debug"},
		},
	}
	rel := proto.ReleaseSpec{
		ID:      "r1",
		Compose: &proto.ComposeRelease{Bundle: "bundle.tar.gz"},
	}
	if _, err := a.placeComposeRelease(spec, rel, stage, tmp, meta); err != nil {
		t.Fatalf("placeComposeRelease failed: %v", err)
	}
	var pullCmd string
	for _, cmd := range sys.shells {
		if strings.Contains(cmd, " pull ") {
			pullCmd = cmd
		}
	}
	if pullCmd == "" {
		t.Fatalf("expected docker compose pull command, got calls: %v", sys.shells)
	}
	if strings.Contains(pullCmd, "debug") {
		t.Fatalf("inactive profile service 'debug' should not be pulled: %s", pullCmd)
	}
	if !strings.Contains(pullCmd, "web") || !strings.Contains(pullCmd, "cache") {
		t.Fatalf("expected active profile services web & cache to be pulled: %s", pullCmd)
	}
}

func TestArchiveLogsExplicitEmptyDisablesAutoLogs(t *testing.T) {
	specDisabled := &proto.AppSpec{
		ArchiveLogsSet: true,
		ArchiveLogs:    nil,
	}
	if dirs := dataLogDirs(specDisabled, false); len(dirs) != 0 {
		t.Fatalf("expected archiveLogs: [] (ArchiveLogsSet=true) to disable auto logs, got %v", dirs)
	}
	specDefault := &proto.AppSpec{
		ArchiveLogsSet: false,
		ArchiveLogs:    nil,
	}
	if dirs := dataLogDirs(specDefault, false); len(dirs) != 1 || dirs[0] != "logs" {
		t.Fatalf("expected unset archiveLogs to retain legacy fallback ['logs'], got %v", dirs)
	}
}
