package engine

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/ai"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/proto"
)

type editConfigFixture struct {
	t                     *testing.T
	mode                  string
	paths, saves, applies int
}

func (f *editConfigFixture) CheckAIReadPath(_, path string) error {
	f.paths++
	if path != "/cfg/cache.conf" {
		f.t.Fatalf("path %q", path)
	}
	if f.mode == "blocked" {
		return errors.New("blocked")
	}
	return nil
}
func (f *editConfigFixture) SoftwareConfig(_ string, q *proto.SoftwareConfigRequest) (json.RawMessage, error) {
	switch q.Operation {
	case "read":
		doc := map[string]string{"content": "port 10", "path": "/cfg/cache.conf", "apply": "restart", "revision": "rev1"}
		if f.mode == "readonly" {
			doc["readOnly"] = "read only"
		}
		if f.mode == "changed" && f.paths > 0 {
			doc["revision"] = "changed"
		}
		return json.Marshal(doc)
	case "save":
		f.saves++
		if q.Revision != "rev1" || q.Content == nil || *q.Content != "port 11" {
			f.t.Fatal(q)
		}
		if f.mode == "no-rev" {
			return json.RawMessage(`{"path":"/cfg/cache.conf"}`), nil
		}
		return json.RawMessage(`{"revision":"rev2","path":"/cfg/cache.conf","content":"private-value"}`), nil
	case "apply":
		f.applies++
		if q.Revision != "rev2" || q.Content != nil {
			f.t.Fatal(q)
		}
		if f.mode == "apply-error" {
			return nil, errors.New("配置版本已变化")
		}
		return json.RawMessage(`{"revision":"rev2","message":"健康检查仍在进行"}`), nil
	}
	f.t.Fatal(q)
	return nil, nil
}

func TestAISoftwareConfigApplySavedRevision(t *testing.T) {
	for _, mode := range []string{"ok", "save-only", "no-rev", "apply-error", "changed", "readonly", "blocked"} {
		t.Run(mode, func(t *testing.T) {
			f := &editConfigFixture{t: t, mode: mode}
			tool := (&Engine{}).softwareConfigEditTool(&config.Target{Name: "demo"}, "", f)
			input, _ := json.Marshal(map[string]any{"instance": "cache", "id": "cfg", "old_text": "10", "new_text": "11", "apply": mode != "save-only"})
			ap := tool.Approve(t.Context(), input)
			if mode == "readonly" || mode == "blocked" {
				if ap != nil || f.paths == 0 {
					t.Fatal(ap)
				}
				return
			}
			if ap == nil || ap.State != "rev1" || !strings.Contains(ap.Detail, "/cfg/cache.conf") || mode != "save-only" && ap.Danger == "" {
				t.Fatalf("%+v", ap)
			}
			out, err := tool.Run(ai.WithApprovedState(t.Context(), ap.State), input)
			if mode == "changed" {
				if err == nil || f.saves+f.applies != 0 {
					t.Fatal(err)
				}
				return
			}
			if f.saves != 1 || strings.Contains(out, "private-value") {
				t.Fatal(out, err)
			}
			if mode == "apply-error" || mode == "no-rev" {
				if err == nil || !strings.Contains(err.Error(), "已保存") || mode == "no-rev" && f.applies != 0 || mode == "apply-error" && f.applies != 1 {
					t.Fatal(out, err)
				}
			} else if err != nil || mode == "ok" && (!strings.Contains(out, "健康检查仍在进行") || f.applies != 1) || mode == "save-only" && f.applies != 0 {
				t.Fatal(out, err)
			}
		})
	}
}
