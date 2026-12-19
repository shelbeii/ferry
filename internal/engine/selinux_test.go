package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func TestSELinuxBlockedErrorAndExtract(t *testing.T) {
	blk := &proto.SELinuxBlock{
		Operation: "swinstall",
		Subject:   "minio",
		Unit:      "ferry-minio.service",
		Cause:     "env-file-denied",
		Summary:   "SELinux 拦截了 systemd 读取环境变量文件 /home/ferry-software/minio/ferry.env（Permission denied）",
		Status:    proto.SELinuxStatus{Runtime: "Enforcing", Config: "enforcing", LSMActive: true, StrictInit: true},
		Fix:       &proto.SELinuxFixSpec{EnvPaths: []string{"/home/ferry-software/minio/ferry.env"}},
		Recommend: "permissive",
	}
	raw, _ := json.Marshal(proto.FailDetail{SELinux: blk})
	err := extractSELinuxError("41.127.4.222", raw, "启动 minio 失败")
	seErr, ok := err.(*SELinuxBlockedError)
	if !ok {
		t.Fatalf("期望 *SELinuxBlockedError，实际 %T", err)
	}
	if seErr.Error() != "启动 minio 失败" {
		t.Fatalf("Error() 不符：%q", seErr.Error())
	}
	detail := seErr.JSONDetail()
	if detail["kind"] != "selinux-blocked" || detail["target"] != "41.127.4.222" {
		t.Fatalf("JSONDetail 不符：%v", detail)
	}
	if shouldAbortContinue(seErr) {
		t.Fatalf("多目标部署 onFailure=continue 时，SELinux 阻塞不应中断其余服务器")
	}
	// 非 SELinux 失败负载应返回 nil
	if got := extractSELinuxError("41.127.4.222", []byte(`{}`), "普通失败"); got != nil {
		t.Fatalf("无 SELinux 字段时应返回 nil：%v", got)
	}
}

func TestParseServerInfoSELinux(t *testing.T) {
	t.Run("Permissive + enforcing + LSM 激活 → reboot-enforcing", func(t *testing.T) {
		raw := strings.Replace(serverInfoFixture, "@@end",
			"@@selinux\nenforce\t0\nconfig\tenforcing\nconfig_exists\t1\nlsm\tlockdown,capability,selinux\nsemanage\t0\n@@end", 1)
		r, err := parseServerInfo(strings.Split(raw, "\n"))
		if err != nil {
			t.Fatal(err)
		}
		if r.SELinux == nil || r.SELinux.Runtime != "Permissive" || r.SELinux.Config != "enforcing" ||
			!r.SELinux.LSMActive || !r.SELinux.Mismatch || r.SELinux.MismatchKind != "reboot-enforcing" || r.SELinux.HasSemanage {
			t.Fatalf("SELinux 解析不符：%+v", r.SELinux)
		}
	})

	t.Run("Disabled + enforcing + LSM 未激活 → lsm-inactive-enforcing", func(t *testing.T) {
		raw := strings.Replace(serverInfoFixture, "@@end",
			"@@selinux\ngetenforce\tDisabled\nconfig\tenforcing\nconfig_exists\t1\nlsm\tlockdown,capability,yama\nsemanage\t1\n@@end", 1)
		r, err := parseServerInfo(strings.Split(raw, "\n"))
		if err != nil {
			t.Fatal(err)
		}
		if r.SELinux == nil || r.SELinux.Runtime != "Disabled" || r.SELinux.LSMActive ||
			!r.SELinux.Mismatch || r.SELinux.MismatchKind != "lsm-inactive-enforcing" || !r.SELinux.HasSemanage {
			t.Fatalf("SELinux 解析不符：%+v", r.SELinux)
		}
	})

	t.Run("openEuler 自动识别 strictInit", func(t *testing.T) {
		raw := strings.Replace(serverInfoFixture, `PRETTY_NAME="Rocky Linux 9.5 (Blue Onyx)"`, `ID="openEuler"`+"\n"+`PRETTY_NAME="openEuler 24.03"`, 1)
		raw = strings.Replace(raw, "@@end",
			"@@selinux\nenforce\t1\nconfig\tenforcing\nconfig_exists\t1\nlsm\tcapability,selinux\nsemanage\t1\n@@end", 1)
		r, err := parseServerInfo(strings.Split(raw, "\n"))
		if err != nil {
			t.Fatal(err)
		}
		if r.SELinux == nil || r.SELinux.Runtime != "Enforcing" || !r.SELinux.StrictInit || r.SELinux.Mismatch {
			t.Fatalf("openEuler StrictInit 解析不符：%+v", r.SELinux)
		}
	})

	t.Run("无 @@selinux 或空值（Ubuntu）返回 nil", func(t *testing.T) {
		r, err := parseServerInfo(strings.Split(serverInfoFixture, "\n"))
		if err != nil {
			t.Fatal(err)
		}
		if r.SELinux != nil {
			t.Fatalf("Ubuntu 无 SELinux 时应为 nil：%+v", r.SELinux)
		}
	})
}
