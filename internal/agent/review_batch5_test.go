package agent

import (
	"encoding/json"
	"github.com/captain/ferry/internal/proto"
	"os"
	"strings"
	"testing"
)

type reviewExited struct{ *fakeSys }

func (s reviewExited) UnitProps(name string) UnitProps {
	return UnitProps{Active: "failed", Sub: "exited"}
}

func TestReviewConfigVersionAndRuntime(t *testing.T) {
	f, a, c := configFixture(t)
	doc, _, _, err := a.readConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	q := &proto.SoftwareConfigRequest{Instance: "cache", ID: c.ID, Operation: "apply", Revision: "stale"}
	req := &proto.Request{FerryDir: a.req.FerryDir, SoftwareConfig: q}
	if r := execConfigured(t, a, "swconfig", req); r.code == proto.CodeOK || !strings.Contains(r.result.Msg, "版本") {
		t.Fatal(r.dump())
	}
	if err := os.WriteFile(f.unitDir+"/ferry-cache.service", []byte("[Service]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	q.Revision = doc.Revision
	a.Sys = reviewExited{f}
	if r := execConfigured(t, a, "swconfig", req); r.code == proto.CodeOK || !strings.Contains(r.result.Msg, "未稳定运行") {
		t.Fatal(r.dump())
	}
	a.Sys = f
	f.unit("ferry-cache.service").active = "active"
	r := execConfigured(t, a, "swconfig", req)
	if r.code != proto.CodeOK || !strings.Contains(r.result.Msg, "尚未核实") {
		t.Fatal(r.dump())
	}
}

func TestReviewBackupLocalOnlyAndDeferred(t *testing.T) {
	f := newFake(t)
	data := t.TempDir()
	if err := os.WriteFile(data+"/sample", []byte("snapshot"), 0600); err != nil {
		t.Fatal(err)
	}
	items := []proto.BackupItem{{Name: "local", Kind: "paths", Paths: []string{data}, Keep: 2}, {Name: "external", Kind: "paths", Paths: []string{data}, Keep: 2, Upload: &proto.BackupUpload{Bucket: "bucket", Encrypt: true}}}
	r := exec1(t, f, "backup", &proto.Request{Root: f.root, Backup: &proto.BackupSpec{Action: "run", Project: "demo", Target: "dev", Items: items}})
	var st proto.BackupStatus
	if r.code != proto.CodeOK || json.Unmarshal(r.result.Data, &st) != nil || !st.ManualRuns["local"].OK || !st.ManualRuns["external"].OK || st.ManualRuns["external"].UploadError == "" || st.PendingUploads != 1 {
		t.Fatal(r.dump())
	}
}
