package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

func TestConfigSaveAndApplyProtocol(t *testing.T) {
	f, a, c := configFixture(t)
	if err := os.WriteFile(filepath.Join(f.unitDir, "ferry-cache.service"), []byte("[Service]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.unit("ferry-cache.service").active = "active"
	request := func(op, revision string, content *string) run {
		t.Helper()
		return execConfigured(t, a, "swconfig", &proto.Request{SoftwareConfig: &proto.SoftwareConfigRequest{
			Instance: "cache", ID: c.ID, Operation: op, Revision: revision, Content: content,
		}})
	}
	var doc struct {
		Path, Revision, Apply, Message string
		Running                        bool
	}
	r := request("read", "", nil)
	if r.code != 0 || json.Unmarshal(r.result.Data, &doc) != nil || doc.Path != c.Path || doc.Apply != "restart" || doc.Revision == "" {
		t.Fatal(r.dump())
	}
	original := doc.Revision
	edited := `{"port":6380}`
	r = request("save", original, &edited)
	if r.code != 0 || json.Unmarshal(r.result.Data, &doc) != nil || doc.Revision == "" || doc.Revision == original {
		t.Fatal(r.dump())
	}
	if r := request("apply", original, nil); r.code == 0 {
		t.Fatal("stale revision accepted")
	}
	saved := doc.Revision
	r = request("apply", saved, nil)
	doc.Revision = ""
	if r.code != 0 || json.Unmarshal(r.result.Data, &doc) != nil || doc.Revision != saved || !doc.Running || !strings.Contains(doc.Message, "尚未核实") {
		t.Fatal(r.dump())
	}
}

type applyRuntime struct {
	*fakeSys
	states []string
	n      int
}

func (s *applyRuntime) Shell(string, time.Duration) (string, error) {
	state := s.states[s.n]
	s.n++
	return state, nil
}
func (s *applyRuntime) UnitProps(string) UnitProps { return UnitProps{Active: "active", Sub: "exited"} }
func TestConfigApplyRuntimeFeedback(t *testing.T) {
	for _, tc := range []struct {
		state           string
		pending, failed bool
	}{
		{"running starting", true, false}, {"running healthy", false, false}, {"running", false, false}, {"running unhealthy", false, true}, {"exited", false, true},
	} {
		t.Run(tc.state, func(t *testing.T) {
			a := Agent{Sys: &applyRuntime{fakeSys: newFake(t), states: []string{"running starting", tc.state}}}
			msg, err := a.checkAppliedService(proto.Software{Container: "demo"})
			if (err != nil) != tc.failed || strings.Contains(msg, "健康检查仍在进行") != tc.pending {
				t.Fatal(msg, err)
			}
			msg, err = a.checkAppliedService(proto.Software{Unit: "postgresql.service"})
			if err != nil || !strings.Contains(msg, "尚未核实") {
				t.Fatal(msg, err)
			}
		})
	}
}
