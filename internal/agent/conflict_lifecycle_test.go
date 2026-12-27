package agent

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

type auditFaultSys struct {
	*fakeSys
	fail string
}

func (s *auditFaultSys) Systemctl(args ...string) error {
	if s.fail == "late-still-active" && args[0] == "stop" && args[1] != "old.service" {
		return nil
	}
	if s.fail == "late-reload" && args[0] == "daemon-reload" && !s.unit("old.service").enabled {
		return fmt.Errorf("mock rollback daemon-reload failure")
	}
	if strings.Join(args, " ") == s.fail+" old.service" {
		return fmt.Errorf("mock %s failure", s.fail)
	}
	return s.fakeSys.Systemctl(args...)
}

func (s *auditFaultSys) UnitProps(name string) UnitProps {
	p := s.fakeSys.UnitProps(name)
	if s.fail == "unknown" && name == "old.service" {
		p.Enabled = ""
	}
	return p
}

func TestConflictLifecycle(t *testing.T) {
	for _, fault := range []string{"inactive", "disable", "stop", "late", "late-disabled", "late-inactive", "late-reload", "late-still-active", "unknown", "job"} {
		t.Run(fault, func(t *testing.T) {
			f := newFake(t)
			s := javaApp("System")
			if fault == "job" {
				s = jobApp("hourly")
			}
			s.Conflict = []string{"old.service"}
			if err := os.WriteFile(filepath.Join(f.unitDir, "old.service"), []byte("[Service]\n"), 0644); err != nil {
				t.Fatal(err)
			}
			old := f.unit("old.service")
			wasEnabled := fault != "late-disabled"
			wasRunning := fault != "inactive" && fault != "late-inactive"
			old.enabled = wasEnabled
			if wasRunning {
				old.active = "active"
				old.pid = 9
			}
			req := f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{s.Name: []byte("v1")})
			req.Proto, req.Root, req.Actor, req.FerryDir = proto.Version, f.root, "tester", filepath.Join(filepath.Dir(f.root), "ferry-lib")
			if strings.HasPrefix(fault, "late") {
				p := healthFile(filepath.Join(f.root, ".ferry"), s.Name)
				if err := os.MkdirAll(p, 0755); err != nil {
					t.Fatal(err)
				}
			}
			a := &Agent{Sys: &auditFaultSys{f, fault}, Out: io.Discard}
			code := a.Run("deploy", req)
			if fault == "late-still-active" {
				if code == 0 || old.active == "active" || f.unit(s.Unit).active != "active" {
					t.Fatalf("新服务仍运行时不能同时启动旧服务 code=%d old=%s new=%s", code, old.active, f.unit(s.Unit).active)
				}
				return
			}
			if fault != "inactive" && fault != "job" {
				if code == 0 || (old.active == "active") != wasRunning || old.enabled != wasEnabled {
					t.Errorf("部署失败后状态未恢复 code=%d active=%s enabled=%t", code, old.active, old.enabled)
				}
			} else if code != 0 || old.active == "active" || old.enabled {
				t.Errorf("%s: 冲突服务尚未完全停用", fault)
			}
		})
	}
}
