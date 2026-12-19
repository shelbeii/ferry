package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 只操作测试目录内的 unit 文件和链接，绝不连接宿主机的 systemd。
type offlineSystemctl struct {
	*fakeSys
	root string
}

func (s offlineSystemctl) Systemctl(args ...string) error {
	return exec.Command("systemctl", append([]string{"--root=" + s.root}, args...)...).Run()
}

func (s offlineSystemctl) UnitProps(unit string) UnitProps {
	out, _ := exec.Command("systemctl", "--root="+s.root, "is-enabled", unit).Output()
	return UnitProps{Enabled: strings.TrimSpace(string(out))}
}

func TestRestoreEnabledSystemctlOffline(t *testing.T) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl unavailable")
	}
	sys := offlineSystemctl{newFake(t), t.TempDir()}
	a := &Agent{Sys: sys}
	for _, prefix := range []string{"etc", "run"} {
		if err := os.MkdirAll(filepath.Join(sys.root, prefix, "systemd", "system"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, unit := range []string{"test.service", "test.timer"} {
		t.Run(unit, func(t *testing.T) {
			text := "[Service]\nExecStart=/bin/true\n"
			if strings.HasSuffix(unit, ".timer") {
				text = "[Timer]\nOnCalendar=daily\n"
			}
			text += "[Install]\nWantedBy=multi-user.target\n"
			if err := os.WriteFile(filepath.Join(sys.root, "etc", "systemd", "system", unit), []byte(text), 0644); err != nil {
				t.Fatal(err)
			}
			for _, state := range []string{"enabled-runtime", "enabled", "disabled", "enabled-runtime", "disabled"} {
				if err := a.restoreEnabled(unit, state); err != nil {
					t.Fatal(err)
				}
				if got := sys.UnitProps(unit).Enabled; got != state {
					t.Fatalf("got %s, want %s", got, state)
				}
				for _, prefix := range []string{"run", "etc"} {
					want := prefix == "run" && state == "enabled-runtime" || prefix == "etc" && state == "enabled"
					_, err := os.Readlink(filepath.Join(sys.root, prefix, "systemd", "system", "multi-user.target.wants", unit))
					if (want && err != nil) || (!want && !os.IsNotExist(err)) {
						t.Fatalf("unexpected %s link for %s: %v", prefix, state, err)
					}
				}
			}
		})
	}
}
