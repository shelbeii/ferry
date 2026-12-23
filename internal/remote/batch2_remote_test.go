package remote

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pkg/sftp"
)

func TestParseSSHConfigExplicitPort22FirstMatchWins(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config")
	body := `
Host prod
  HostName 10.0.0.10
  Port 22
  User deploy

Host *
  Port 2222
  User root
`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	hosts, err := ParseSSHConfig(cfg)
	if err != nil {
		t.Fatalf("ParseSSHConfig failed: %v", err)
	}
	if len(hosts) != 1 || hosts[0].Port != 22 || hosts[0].User != "deploy" {
		t.Fatalf("显式 Port 22 不得被后续 Host * 覆盖：%+v", hosts)
	}
}

func TestFileClientRemoveAllRejectsCleanRoot(t *testing.T) {
	fc := &FileClient{sftpClient: func() (*sftp.Client, error) { return nil, nil }}
	for _, p := range []string{"", "/", "///", "/.", "/a/..", "."} {
		if err := fc.RemoveAll(p); err == nil {
			t.Errorf("RemoveAll(%q) 应当拒绝", p)
		}
	}
}
