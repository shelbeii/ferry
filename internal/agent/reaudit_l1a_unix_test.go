//go:build !windows

package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func findRootOwnedSystemExec(t *testing.T) string {
	t.Helper()
	for _, cand := range []string{"/usr/bin/true", "/bin/true", "/usr/bin/env", "/bin/sh"} {
		realPath, err := resolveRootOwnedExec(cand)
		if err != nil {
			continue
		}
		st, err := os.Stat(realPath)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
			continue
		}
		if runtime.GOOS == "linux" {
			if checkELFExecutable(realPath, runtime.GOARCH) != nil {
				continue
			}
		}
		return realPath
	}
	t.Skip("当前环境未找到可用的 root 所有系统可执行文件")
	return ""
}

func makeUpgradeTarGz(t *testing.T, rootDir, relFile string, body []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name:     rootDir + "/" + relFile,
		Typeflag: tar.TypeReg,
		Mode:     0o755,
		Size:     int64(len(body)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

// R01 [B142]: checkSoftwareExec 必须放行：
// 1. MariaDB 风格：${dir}/mariadbd -> root 所有系统可执行文件；
// 2. PostgreSQL 风格：${dir}/bin -> root 所有系统 bin 目录；
// 3. 目录内合法软链可执行程序与软链脚本（跳过 CRLF 改写且绝不 chmod）；
// 同时继续拒绝指向目录外非 root/不可信或无 +x 目标的符号链接。
func TestR01CheckSoftwareExecMariaDBPostgresAndSymlinkScripts(t *testing.T) {
	realSysExec := findRootOwnedSystemExec(t)
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard}

	// 1. 模拟 MariaDB：${dir}/mariadbd -> /usr/bin/true（root 所有 +x）
	mariaDir := filepath.ToSlash(filepath.Join(t.TempDir(), "mariadb"))
	if err := os.MkdirAll(mariaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSysExec, filepath.Join(mariaDir, "mariadbd")); err != nil {
		t.Fatal(err)
	}
	plMaria := &proto.SoftwarePlan{
		Name: "mariadb", Dir: mariaDir, User: "mysql",
		Exec: mariaDir + "/mariadbd --defaults-file=" + mariaDir + "/my.cnf",
	}
	if err := a.checkSoftwareExec(plMaria); err != nil {
		t.Fatalf("MariaDB 风格系统可执行软链必须放行：%v", err)
	}

	// 2. 模拟 PostgreSQL：${dir}/bin -> /usr/bin（root 所有系统目录），执行 ${dir}/bin/<exec>
	pgDir := filepath.ToSlash(filepath.Join(t.TempDir(), "postgres"))
	if err := os.MkdirAll(pgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(realSysExec), filepath.Join(pgDir, "bin")); err != nil {
		t.Fatal(err)
	}
	plPG := &proto.SoftwarePlan{
		Name: "postgres", Dir: pgDir, User: "postgres",
		Exec: pgDir + "/bin/" + filepath.Base(realSysExec) + " -D " + pgDir + "/data",
	}
	if err := a.checkSoftwareExec(plPG); err != nil {
		t.Fatalf("PostgreSQL 风格系统 bin 目录软链必须放行：%v", err)
	}

	// 3. 目录内合法软链脚本（${dir}/current/start.sh）：必须放行且绝不通过软链改写 CRLF
	scriptDir := filepath.ToSlash(filepath.Join(t.TempDir(), "app-script"))
	if err := os.MkdirAll(filepath.Join(scriptDir, "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	realScript := filepath.Join(scriptDir, "v1", "start.sh")
	origScript := []byte("#!/bin/sh\r\necho hello\r\n")
	if err := os.WriteFile(realScript, origScript, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("v1", filepath.Join(scriptDir, "current")); err != nil {
		t.Fatal(err)
	}
	plScript := &proto.SoftwarePlan{
		Name: "app-script", Dir: scriptDir, User: "app",
		Exec: "sh " + scriptDir + "/current/start.sh",
	}
	if err := a.checkSoftwareExec(plScript); err != nil {
		t.Fatalf("目录内合法软链脚本应跳过 CRLF 改写直接放行：%v", err)
	}
	if got, _ := os.ReadFile(realScript); !bytes.Equal(got, origScript) {
		t.Fatalf("绝不能通过符号链接改写启动脚本 CRLF：%q", string(got))
	}

	// 3b. 目录内合法软链可执行程序：已有 +x 放行，无 +x 拒绝且不自动 chmod
	realBin := filepath.Join(scriptDir, "v1", "worker")
	binBody, err := os.ReadFile(realSysExec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realBin, binBody, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.checkSoftwareExec(&proto.SoftwarePlan{Name: "app-script", Dir: scriptDir, User: "app", Exec: scriptDir + "/current/worker"}); err != nil {
		t.Fatalf("目录内已有 +x 的软链可执行程序应放行：%v", err)
	}
	noExecBin := filepath.Join(scriptDir, "v1", "noexec")
	if err := os.WriteFile(noExecBin, binBody, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.checkSoftwareExec(&proto.SoftwarePlan{Name: "app-script", Dir: scriptDir, User: "app", Exec: scriptDir + "/current/noexec"}); err == nil {
		t.Fatal("目录内缺少 +x 的软链程序必须拒绝")
	}
	if st, _ := os.Stat(noExecBin); st.Mode().Perm() != 0o644 {
		t.Fatalf("绝不能对软链目标自动 chmod：got=%o", st.Mode().Perm())
	}

	// 4. 拒绝指向目录外不可信可执行目标（世界可写目录 / 非 root 所有）
	untrustedDir := t.TempDir()
	_ = os.Chmod(untrustedDir, 0o777)
	untrustedBin := filepath.Join(untrustedDir, "evil")
	if err := os.WriteFile(untrustedBin, binBody, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(untrustedBin, filepath.Join(mariaDir, "evil-bin")); err != nil {
		t.Fatal(err)
	}
	if err := a.checkSoftwareExec(&proto.SoftwarePlan{Name: "mariadb", Dir: mariaDir, User: "mysql", Exec: mariaDir + "/evil-bin"}); err == nil {
		t.Fatal("指向安装目录外不可信目标的符号链接必须被拒绝")
	}

	// 5. 拒绝指向目录外无 +x 的 root 所有文件（如 /etc/hosts），且绝不修改其权限
	if st, err := os.Stat("/etc/hosts"); err == nil && st.Mode().Perm()&0o111 == 0 {
		if err := os.Symlink("/etc/hosts", filepath.Join(mariaDir, "hosts-link")); err == nil {
			if err := a.checkSoftwareExec(&proto.SoftwarePlan{Name: "mariadb", Dir: mariaDir, User: "mysql", Exec: mariaDir + "/hosts-link"}); err == nil {
				t.Fatal("指向无 +x 的系统文件的符号链接必须被拒绝")
			}
		}
	}

	// 6. 拒绝指向安装目录外的软链脚本（sh ${dir}/ext.sh -> outside/ext.sh）且不改写 CRLF
	extScript := filepath.Join(untrustedDir, "ext.sh")
	if err := os.WriteFile(extScript, origScript, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extScript, filepath.Join(scriptDir, "ext.sh")); err != nil {
		t.Fatal(err)
	}
	if err := a.checkSoftwareExec(&proto.SoftwarePlan{Name: "app-script", Dir: scriptDir, User: "app", Exec: "sh " + scriptDir + "/ext.sh"}); err == nil {
		t.Fatal("指向安装目录外的软链脚本必须被拒绝")
	}
	if got, _ := os.ReadFile(extScript); !bytes.Equal(got, origScript) {
		t.Fatal("绝不能通过外部软链脚本改写目录外文件")
	}
}

// R04 [B141]: swupgrade 允许 Keep 叶子符号链接（兼容 Ubuntu 24.04 / Debian 13 下 MySQL 8.4 的 mysql/lib/private/libaio.so.1），
// 且仅 Lchown 软链本身不跟随外部目标；同时继续严格拒绝中间目录软链、.ferry-old 软链与前缀软链攻击。
func TestR04SwUpgradePreservesKeepLeafSymlinkAndBlocksAttacks(t *testing.T) {
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()

	setupMySQL := func(t *testing.T) (*fakeSys, string, string, string, []byte, string) {
		t.Helper()
		f := newFake(t)
		f.users = map[string]bool{"mysql": true}
		ferry := filepath.Join(f.root, "ferry")
		dir := filepath.ToSlash(filepath.Join(f.root, "opt", "mysql"))
		privDir := filepath.Join(dir, "mysql", "lib", "private")
		if err := os.MkdirAll(privDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "mysql", "bin-old"), []byte("8.4.3"), 0o755); err != nil {
			t.Fatal(err)
		}
		in := proto.SoftwareInstance{
			Name: "mysql", Kind: "mysql", Title: "MySQL", Version: "8.4.3",
			Dir: dir, Unit: swUnit("mysql"), User: "mysql", ReadyMode: "process",
		}
		os.MkdirAll(filepath.Join(ferry, "software"), 0o755)
		b, _ := json.Marshal(in)
		os.WriteFile(filepath.Join(ferry, "software", "mysql.json"), b, 0o644)
		os.WriteFile(filepath.Join(f.unitDir, swUnit("mysql")), []byte(ManagedMarker+"\n[Service]\nExecStart=/bin/true\n"), 0o644)

		pkgBytes, sum := makeUpgradeTarGz(t, "mysql-8.4.4", "bin/mysqld", []byte("8.4.4"))
		stage := filepath.Join(f.root, ".ferry", "incoming", "u-mysql")
		os.MkdirAll(stage, 0o755)
		os.WriteFile(filepath.Join(stage, "mysql.tar.gz"), pkgBytes, 0o644)
		return f, ferry, dir, stage, pkgBytes, sum
	}

	// 1. 正向用例：MySQL 8.4 mysql/lib/private/libaio.so.1 叶子软链升级保留，且 Lchown 仅作用于软链自身不跟随目标
	t.Run("preserve-mysql-libaio-leaf-symlink", func(t *testing.T) {
		f, ferry, dir, stage, pkgBytes, sum := setupMySQL(t)
		f.denied = map[string]bool{} // 打开 Lchown 调用记录以验证绝不跟随软链到外部目标
		outsideTarget := filepath.Join(t.TempDir(), "libaio.so.1t64")
		os.WriteFile(outsideTarget, []byte("sys-libaio"), 0o644)
		linkPath := filepath.Join(dir, "mysql", "lib", "private", "libaio.so.1")
		if err := os.Symlink(outsideTarget, linkPath); err != nil {
			t.Fatal(err)
		}

		r := exec1(t, f, "swupgrade", &proto.Request{
			Root: f.root, FerryDir: ferry, Stage: stage,
			Install: &proto.SoftwarePlan{
				Name: "mysql", Version: "8.4.4", Keep: []string{"mysql/lib/private/libaio.so.1"},
				Package: &proto.PlanPackage{File: "mysql.tar.gz", SHA256: sum, Size: int64(len(pkgBytes)), Format: "tar.gz", Strip: 1, Into: "mysql"},
			},
		})
		if r.result.RC != proto.CodeOK {
			t.Fatalf("MySQL 8.4 libaio.so.1 叶子软链升级应成功：rc=%d msg=%s", r.result.RC, r.result.Msg)
		}
		st, err := os.Lstat(linkPath)
		if err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("升级后 libaio.so.1 必须保留为符号链接：st=%v err=%v", st, err)
		}
		gotTarget, err := os.Readlink(linkPath)
		if err != nil || gotTarget != outsideTarget {
			t.Fatalf("升级后软链目标失真：got=%q want=%q err=%v", gotTarget, outsideTarget, err)
		}
		chownedLink := false
		for _, call := range f.calls {
			if strings.Contains(call, outsideTarget) {
				t.Fatalf("safeRootChownTree 绝不能跟随软链触碰外部目标 %s：%s", outsideTarget, call)
			}
			if strings.HasPrefix(call, "chown ") && strings.Contains(call, "libaio.so.1") {
				chownedLink = true
			}
		}
		if !chownedLink {
			t.Fatalf("safeRootChownTree 应对软链自身执行 Lchown：%v", f.calls)
		}

		// 1b. 启动失败回滚时，叶子软链也必须完整移回旧版本
		stage2 := filepath.Join(f.root, ".ferry", "incoming", "u-mysql-rb")
		os.MkdirAll(stage2, 0o755)
		os.WriteFile(filepath.Join(stage2, "mysql.tar.gz"), pkgBytes, 0o644)
		f.unitBad[swUnit("mysql")] = true
		r2 := exec1(t, f, "swupgrade", &proto.Request{
			Root: f.root, FerryDir: ferry, Stage: stage2,
			Install: &proto.SoftwarePlan{
				Name: "mysql", Version: "8.4.5", Keep: []string{"mysql/lib/private/libaio.so.1"},
				Package: &proto.PlanPackage{File: "mysql.tar.gz", SHA256: sum, Size: int64(len(pkgBytes)), Format: "tar.gz", Strip: 1, Into: "mysql"},
			},
		})
		if r2.result.RC == proto.CodeOK {
			t.Fatal("新版本启动失败应回滚并返回失败")
		}
		if gotTarget, err := os.Readlink(linkPath); err != nil || gotTarget != outsideTarget {
			t.Fatalf("回滚后 libaio.so.1 软链应完好保留：got=%q err=%v", gotTarget, err)
		}
	})

	// 2. 拒绝中间目录符号链接（mysql/lib/private -> victimDir）
	t.Run("reject-intermediate-dir-symlink", func(t *testing.T) {
		f, ferry, dir, stage, pkgBytes, sum := setupMySQL(t)
		victim := t.TempDir()
		os.WriteFile(filepath.Join(victim, "libaio.so.1"), []byte("victim-file"), 0o600)
		os.RemoveAll(filepath.Join(dir, "mysql", "lib", "private"))
		if err := os.Symlink(victim, filepath.Join(dir, "mysql", "lib", "private")); err != nil {
			t.Fatal(err)
		}
		r := exec1(t, f, "swupgrade", &proto.Request{
			Root: f.root, FerryDir: ferry, Stage: stage,
			Install: &proto.SoftwarePlan{
				Name: "mysql", Version: "8.4.4", Keep: []string{"mysql/lib/private/libaio.so.1"},
				Package: &proto.PlanPackage{File: "mysql.tar.gz", SHA256: sum, Size: int64(len(pkgBytes)), Format: "tar.gz", Strip: 1, Into: "mysql"},
			},
		})
		if r.result.RC == proto.CodeOK {
			t.Fatalf("Keep 中间目录为符号链接必须拒绝：%s", r.result.Msg)
		}
		if got, err := os.ReadFile(filepath.Join(victim, "libaio.so.1")); err != nil || string(got) != "victim-file" {
			t.Fatalf("外部受害目录绝不能被搬移或修改：%q %v", string(got), err)
		}
	})

	// 3. 拒绝 .ferry-old 符号链接
	t.Run("reject-ferry-old-symlink", func(t *testing.T) {
		f, ferry, dir, stage, pkgBytes, sum := setupMySQL(t)
		victim := t.TempDir()
		os.WriteFile(filepath.Join(victim, "keep.txt"), []byte("victim-keep"), 0o600)
		if err := os.Symlink(victim, filepath.Join(dir, ".ferry-old")); err != nil {
			t.Fatal(err)
		}
		r := exec1(t, f, "swupgrade", &proto.Request{
			Root: f.root, FerryDir: ferry, Stage: stage,
			Install: &proto.SoftwarePlan{
				Name: "mysql", Version: "8.4.4", Keep: []string{"mysql/lib/private/libaio.so.1"},
				Package: &proto.PlanPackage{File: "mysql.tar.gz", SHA256: sum, Size: int64(len(pkgBytes)), Format: "tar.gz", Strip: 1, Into: "mysql"},
			},
		})
		if r.result.RC == proto.CodeOK {
			t.Fatalf(".ferry-old 符号链接必须拒绝：%s", r.result.Msg)
		}
		if got, err := os.ReadFile(filepath.Join(victim, "keep.txt")); err != nil || string(got) != "victim-keep" {
			t.Fatalf(".ferry-old 软链目标绝不能被删除或破坏：%q %v", string(got), err)
		}
	})

	// 4. 拒绝前缀软链攻击：Keep 同时包含 ["mysql/lib", "mysql/lib/private/libaio.so.1"] 且 mysql/lib 是符号链接
	t.Run("reject-prefix-symlink-attack", func(t *testing.T) {
		f, ferry, dir, stage, pkgBytes, sum := setupMySQL(t)
		victim := t.TempDir()
		os.RemoveAll(filepath.Join(dir, "mysql", "lib"))
		if err := os.Symlink(victim, filepath.Join(dir, "mysql", "lib")); err != nil {
			t.Fatal(err)
		}
		r := exec1(t, f, "swupgrade", &proto.Request{
			Root: f.root, FerryDir: ferry, Stage: stage,
			Install: &proto.SoftwarePlan{
				Name: "mysql", Version: "8.4.4", Keep: []string{"mysql/lib", "mysql/lib/private/libaio.so.1"},
				Package: &proto.PlanPackage{File: "mysql.tar.gz", SHA256: sum, Size: int64(len(pkgBytes)), Format: "tar.gz", Strip: 1, Into: "mysql"},
			},
		})
		if r.result.RC == proto.CodeOK {
			t.Fatalf("前缀符号链接 Keep 攻击必须被拒绝：%s", r.result.Msg)
		}
	})
}

// R14 [B143] 端到端生命周期回归测试：
// - swinstall 将 env 写入 root 独占 0700 目录 <ferryDir>/software/env/<name>.env (0600)，不在 in.Dir 创建 ferry.env，且 EnvRaw=true 保留带引号密码；
// - swservice get/save、swupgrade、swrestore 对旧版 in.Dir/ferry.env 自动迁移并重写单元、清理旧文件，对旧版软链严格拒绝；
// - swremove 保留数据（Purge=false）保留受管 env 供 swrestore 恢复；彻底删除（Purge=true 及 removeKept）清理受管 env。
func TestR14RootOnlySwEnvMigrationAndLifecycle(t *testing.T) {
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()

	// 1. 新装 swinstall：创建 0700 <ferryDir>/software/env 与 0600 <name>.env，不在 in.Dir 落盘 ferry.env，EnvRaw=true 保留 "Pass123!"
	t.Run("install-creates-root-only-env-and-uninstall-keepdata", func(t *testing.T) {
		f := newFake(t)
		ferry := filepath.Join(f.root, "ferry")
		stage := filepath.Join(f.root, ".ferry", "incoming", "s-minio")
		os.MkdirAll(stage, 0o755)
		binBody := []byte("#!/bin/sh\nexit 0\n")
		os.WriteFile(filepath.Join(stage, "minio"), binBody, 0o755)
		sum := sha256.Sum256(binBody)
		dir := filepath.ToSlash(filepath.Join(f.root, "opt", "minio"))

		pl := &proto.SoftwarePlan{
			Name: "minio", Title: "MinIO", Version: "1.0", Dir: dir, User: "minio",
			Exec: dir + "/minio", Workdir: dir, ReadyMode: "process",
			Env:    map[string]string{"MINIO_ROOT_PASSWORD": `"Pass123!"`, "ESC": `a\nb\tc`},
			EnvRaw: true,
			Package: &proto.PlanPackage{
				File: "minio", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(binBody)), Format: "binary", Into: "minio",
			},
		}
		r := exec1(t, f, "swinstall", &proto.Request{Root: f.root, FerryDir: ferry, Stage: stage, Install: pl})
		if r.result.RC != proto.CodeOK {
			t.Fatalf("swinstall 失败：rc=%d msg=%s", r.result.RC, r.result.Msg)
		}

		envDir := filepath.Join(ferry, "software", "env")
		envFile := filepath.Join(envDir, "minio.env")
		if st, err := os.Stat(envDir); err != nil || st.Mode().Perm() != 0o700 {
			t.Fatalf("受管 env 目录权限应为 0700：st=%v err=%v", st, err)
		}
		if st, err := os.Stat(envFile); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("受管 env 文件权限应为 0600：st=%v err=%v", st, err)
		}
		if _, err := os.Lstat(swEnvFile(dir)); !os.IsNotExist(err) {
			t.Fatalf("新装实例不应在非 root 安装目录内生成 ferry.env：%v", err)
		}
		unitBytes, err := os.ReadFile(filepath.Join(f.unitDir, swUnit("minio")))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(unitBytes), "EnvironmentFile="+filepath.ToSlash(envFile)+"\n") {
			t.Fatalf("单元文件应指向 root 独占 env 路径：\n%s", string(unitBytes))
		}

		// swservice get 应完整读回 "Pass123!" 与字面 \n/\t 且不含控制字符
		rGet := exec1(t, f, "swservice", &proto.Request{FerryDir: ferry, Instance: "minio", Action: "get"})
		if rGet.result.RC != proto.CodeOK {
			t.Fatalf("swservice get 失败：%s", rGet.result.Msg)
		}
		var view proto.SwServiceView
		if err := json.Unmarshal(rGet.result.Data, &view); err != nil {
			t.Fatal(err)
		}
		if view.Env["MINIO_ROOT_PASSWORD"] != `"Pass123!"` || view.Env["ESC"] != `a\nb\tc` {
			t.Fatalf("swservice get 读回 env 不一致：%#v", view.Env)
		}

		// swremove (keepData=true, Purge=false)：必须保留 <ferryDir>/software/env/minio.env 供 swrestore 恢复
		rRmKeep := exec1(t, f, "swremove", &proto.Request{FerryDir: ferry, Instance: "minio", Purge: false})
		if rRmKeep.result.RC != proto.CodeOK {
			t.Fatalf("swremove(keepData=true) 失败：%s", rRmKeep.result.Msg)
		}
		if _, err := os.Stat(envFile); err != nil {
			t.Fatalf("keepData=true 卸载时必须保留受管 env 文件：%v", err)
		}

		// swrestore 后环境变量依然完好
		rRest := exec1(t, f, "swrestore", &proto.Request{FerryDir: ferry, Instance: "minio"})
		if rRest.result.RC != proto.CodeOK {
			t.Fatalf("swrestore 失败：%s", rRest.result.Msg)
		}
		rGet2 := exec1(t, f, "swservice", &proto.Request{FerryDir: ferry, Instance: "minio", Action: "get"})
		var view2 proto.SwServiceView
		json.Unmarshal(rGet2.result.Data, &view2)
		if view2.Env["MINIO_ROOT_PASSWORD"] != `"Pass123!"` {
			t.Fatalf("swrestore 后 env 应完好恢复：%#v", view2.Env)
		}

		// swremove (keepData=false, Purge=true)：必须清理 <ferryDir>/software/env/minio.env
		rRmPurge := exec1(t, f, "swremove", &proto.Request{FerryDir: ferry, Instance: "minio", Purge: true})
		if rRmPurge.result.RC != proto.CodeOK {
			t.Fatalf("swremove(keepData=false) 失败：%s", rRmPurge.result.Msg)
		}
		if _, err := os.Stat(envFile); !os.IsNotExist(err) {
			t.Fatalf("keepData=false 卸载时必须清理受管 env 文件：%v", err)
		}

		// 1b. swinstall 失败回滚时也必须清理受管 env 文件，不留孤儿密钥
		stageFail := filepath.Join(f.root, ".ferry", "incoming", "s-fail")
		os.MkdirAll(stageFail, 0o755)
		os.WriteFile(filepath.Join(stageFail, "minio"), binBody, 0o755)
		f.unitBad[swUnit("miniofail")] = true
		dirFail := filepath.ToSlash(filepath.Join(f.root, "opt", "miniofail"))
		plFail := &proto.SoftwarePlan{
			Name: "miniofail", Title: "MinIOFail", Version: "1.0", Dir: dirFail, User: "miniofail",
			Exec: dirFail + "/minio", Workdir: dirFail, ReadyMode: "process",
			Env:    map[string]string{"SECRET": "val"},
			EnvRaw: true,
			Package: &proto.PlanPackage{
				File: "minio", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(binBody)), Format: "binary", Into: "minio",
			},
		}
		rFail := exec1(t, f, "swinstall", &proto.Request{Root: f.root, FerryDir: ferry, Stage: stageFail, Install: plFail})
		if rFail.result.RC == proto.CodeOK {
			t.Fatal("预期安装失败")
		}
		if _, err := os.Stat(filepath.Join(envDir, "miniofail.env")); !os.IsNotExist(err) {
			t.Fatalf("安装失败回滚必须清理受管 env 文件：%v", err)
		}

		// 1c. removeKept（先 keepData=true 卸载，后 Purge=true 删除保留数据）也必须清理受管 env 文件
		stageKept := filepath.Join(f.root, ".ferry", "incoming", "s-kept")
		os.MkdirAll(stageKept, 0o755)
		os.WriteFile(filepath.Join(stageKept, "minio"), binBody, 0o755)
		dirKept := filepath.ToSlash(filepath.Join(f.root, "opt", "miniokept"))
		plKept := &proto.SoftwarePlan{
			Name: "miniokept", Title: "MinIOKept", Version: "1.0", Dir: dirKept, User: "miniokept",
			Exec: dirKept + "/minio", Workdir: dirKept, ReadyMode: "process",
			Env:    map[string]string{"SECRET": "kept"},
			EnvRaw: true,
			Package: &proto.PlanPackage{
				File: "minio", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(binBody)), Format: "binary", Into: "minio",
			},
		}
		if rK := exec1(t, f, "swinstall", &proto.Request{Root: f.root, FerryDir: ferry, Stage: stageKept, Install: plKept}); rK.result.RC != proto.CodeOK {
			t.Fatalf("安装 miniokept 失败：%s", rK.result.Msg)
		}
		if rK := exec1(t, f, "swremove", &proto.Request{FerryDir: ferry, Instance: "miniokept", Purge: false}); rK.result.RC != proto.CodeOK {
			t.Fatalf("保留卸载 miniokept 失败：%s", rK.result.Msg)
		}
		keptEnvFile := filepath.Join(envDir, "miniokept.env")
		if _, err := os.Stat(keptEnvFile); err != nil {
			t.Fatalf("保留卸载期间受管 env 应保留：%v", err)
		}
		if rK := exec1(t, f, "swremove", &proto.Request{FerryDir: ferry, Instance: "miniokept", Purge: true}); rK.result.RC != proto.CodeOK {
			t.Fatalf("彻底删除已保留实例 miniokept 失败：%s", rK.result.Msg)
		}
		if _, err := os.Stat(keptEnvFile); !os.IsNotExist(err) {
			t.Fatalf("removeKept 必须清理受管 env 文件：%v", err)
		}
	})

	// 2. 旧版实例在 swservice get 回退读取、swservice save 自动迁移并清理旧 ferry.env（含字面 \n/\t 无 hasControlChar 报错）
	t.Run("swservice-legacy-fallback-and-auto-migrate", func(t *testing.T) {
		f := newFake(t)
		ferry := filepath.Join(f.root, "ferry")
		dir := filepath.ToSlash(filepath.Join(f.root, "opt", "sentinel"))
		os.MkdirAll(dir, 0o755)
		bin := dir + "/run.sh"
		os.WriteFile(bin, []byte("#!/bin/sh\necho ok\n"), 0o755)
		// 写入旧版 <in.Dir>/ferry.env（含手写双引号 \n 与 \t）
		os.WriteFile(swEnvFile(dir), []byte("PASS=\"secret\"\nNOTE=\"line1\\nline2\\t1\"\n"), 0o600)

		in := proto.SoftwareInstance{Name: "sentinel", Kind: "sentinel", Title: "Sentinel", Dir: dir, Unit: swUnit("sentinel"), User: "sentinel", ReadyMode: "process"}
		os.MkdirAll(filepath.Join(ferry, "software"), 0o755)
		b, _ := json.Marshal(in)
		os.WriteFile(filepath.Join(ferry, "software", "sentinel.json"), b, 0o644)
		legacyUnit := ManagedMarker + "\n[Service]\nUser=sentinel\nEnvironmentFile=" + swEnvFile(dir) + "\nExecStart=" + bin + "\n"
		os.WriteFile(filepath.Join(f.unitDir, swUnit("sentinel")), []byte(legacyUnit), 0o644)

		// swservice get 安全回退读旧版 ferry.env
		rGet := exec1(t, f, "swservice", &proto.Request{FerryDir: ferry, Instance: "sentinel", Action: "get"})
		if rGet.result.RC != proto.CodeOK {
			t.Fatalf("swservice get 回退读取旧版 ferry.env 失败：%s", rGet.result.Msg)
		}
		var view proto.SwServiceView
		json.Unmarshal(rGet.result.Data, &view)
		if view.Env["PASS"] != "secret" || hasControlChar(view.Env["NOTE"]) {
			t.Fatalf("旧版 env 解析异常：%#v", view.Env)
		}

		// swservice save 自动迁移至 <ferryDir>/software/env/sentinel.env、重写单元并删除旧 ferry.env
		rSave := exec1(t, f, "swservice", &proto.Request{
			FerryDir: ferry, Instance: "sentinel", Action: "save",
			SwServiceEdit: &proto.SwServiceEdit{Exec: bin, Workdir: dir, Env: view.Env, ServiceType: "simple", ReadyMode: "process"},
		})
		if rSave.result.RC != proto.CodeOK {
			t.Fatalf("swservice save 自动迁移失败：%s", rSave.result.Msg)
		}
		managedEnv := filepath.Join(ferry, "software", "env", "sentinel.env")
		if _, err := os.Stat(managedEnv); err != nil {
			t.Fatalf("迁移后受管 env 文件应存在：%v", err)
		}
		if _, err := os.Lstat(swEnvFile(dir)); !os.IsNotExist(err) {
			t.Fatalf("迁移成功后应安全移除旧版 in.Dir/ferry.env：%v", err)
		}
		gotUnit, _ := os.ReadFile(filepath.Join(f.unitDir, swUnit("sentinel")))
		if !strings.Contains(string(gotUnit), "EnvironmentFile="+filepath.ToSlash(managedEnv)+"\n") || strings.Contains(string(gotUnit), swEnvFile(dir)) {
			t.Fatalf("单元文件未迁移到 root 独占 env 路径：\n%s", string(gotUnit))
		}

		// 2b. 旧版 ferry.env 为符号链接时 swservice get 与 swservice save 均必须拒绝
		dirBad := filepath.ToSlash(filepath.Join(f.root, "opt", "sentinel-bad"))
		os.MkdirAll(dirBad, 0o755)
		binBad := dirBad + "/run.sh"
		os.WriteFile(binBad, []byte("#!/bin/sh\necho ok\n"), 0o755)
		otherSecret := filepath.Join(t.TempDir(), ".ferry-secrets.env")
		os.WriteFile(otherSecret, []byte("STOLEN=1\n"), 0o600)
		os.Symlink(otherSecret, swEnvFile(dirBad))
		inBad := proto.SoftwareInstance{Name: "sentinelbad", Kind: "sentinel", Title: "SentinelBad", Dir: dirBad, Unit: swUnit("sentinelbad"), User: "sentinel", ReadyMode: "process"}
		bBad, _ := json.Marshal(inBad)
		os.WriteFile(filepath.Join(ferry, "software", "sentinelbad.json"), bBad, 0o644)
		os.WriteFile(filepath.Join(f.unitDir, swUnit("sentinelbad")), []byte(ManagedMarker+"\n[Service]\nEnvironmentFile="+swEnvFile(dirBad)+"\nExecStart="+binBad+"\n"), 0o644)
		if rBadGet := exec1(t, f, "swservice", &proto.Request{FerryDir: ferry, Instance: "sentinelbad", Action: "get"}); rBadGet.result.RC == proto.CodeOK {
			t.Fatal("旧版 ferry.env 为符号链接时 swservice get 必须拒绝")
		}
		if rBadSave := exec1(t, f, "swservice", &proto.Request{
			FerryDir: ferry, Instance: "sentinelbad", Action: "save",
			SwServiceEdit: &proto.SwServiceEdit{Exec: binBad, Workdir: dirBad, Env: map[string]string{"A": "1"}, ReadyMode: "process"},
		}); rBadSave.result.RC == proto.CodeOK {
			t.Fatal("旧版 ferry.env 为符号链接时 swservice save 必须拒绝")
		}
	})

	// 3. swupgrade 自动迁移旧版 ferry.env 并重写单元；若旧版 ferry.env 被掉包为软链则直接拒绝
	t.Run("swupgrade-auto-migrate-and-reject-legacy-symlink", func(t *testing.T) {
		f := newFake(t)
		f.users = map[string]bool{"nacos": true}
		ferry := filepath.Join(f.root, "ferry")
		dir := filepath.ToSlash(filepath.Join(f.root, "opt", "nacos"))
		os.MkdirAll(filepath.Join(dir, "nacos", "data"), 0o755)
		os.WriteFile(swEnvFile(dir), []byte("NACOS_PASS=old-secret\n"), 0o600)

		in := proto.SoftwareInstance{Name: "nacos", Kind: "nacos", Title: "Nacos", Version: "1.0", Dir: dir, Unit: swUnit("nacos"), User: "nacos", ReadyMode: "process"}
		os.MkdirAll(filepath.Join(ferry, "software"), 0o755)
		b, _ := json.Marshal(in)
		os.WriteFile(filepath.Join(ferry, "software", "nacos.json"), b, 0o644)
		legacyUnit := ManagedMarker + "\n[Service]\nUser=nacos\nEnvironmentFile=" + swEnvFile(dir) + "\nExecStart=/bin/true\n"
		os.WriteFile(filepath.Join(f.unitDir, swUnit("nacos")), []byte(legacyUnit), 0o644)

		pkgBytes, sum := makeUpgradeTarGz(t, "nacos-2.0", "bin/run", []byte("ok"))
		stage := filepath.Join(f.root, ".ferry", "incoming", "u-nacos")
		os.MkdirAll(stage, 0o755)
		os.WriteFile(filepath.Join(stage, "nacos.tar.gz"), pkgBytes, 0o644)

		r := exec1(t, f, "swupgrade", &proto.Request{
			Root: f.root, FerryDir: ferry, Stage: stage,
			Install: &proto.SoftwarePlan{
				Name: "nacos", Version: "2.0", Keep: []string{"nacos/data"},
				Package: &proto.PlanPackage{File: "nacos.tar.gz", SHA256: sum, Size: int64(len(pkgBytes)), Format: "tar.gz", Strip: 1, Into: "nacos"},
			},
		})
		if r.result.RC != proto.CodeOK {
			t.Fatalf("swupgrade 迁移旧版 env 应成功：%s", r.result.Msg)
		}
		managedEnv := filepath.Join(ferry, "software", "env", "nacos.env")
		if got, err := os.ReadFile(managedEnv); err != nil || string(got) != "NACOS_PASS=old-secret\n" {
			t.Fatalf("swupgrade 未正确迁移 env 内容：got=%q err=%v", string(got), err)
		}
		if _, err := os.Lstat(swEnvFile(dir)); !os.IsNotExist(err) {
			t.Fatalf("swupgrade 成功后应安全删除旧版 ferry.env：%v", err)
		}
		gotUnit, _ := os.ReadFile(filepath.Join(f.unitDir, swUnit("nacos")))
		if !strings.Contains(string(gotUnit), "EnvironmentFile="+filepath.ToSlash(managedEnv)+"\n") {
			t.Fatalf("swupgrade 应将单元重写为指向受管 env：\n%s", string(gotUnit))
		}

		// 3b. 旧版 ferry.env 被掉包为指向其他应用密钥的符号链接时，swupgrade 必须拒绝
		f2 := newFake(t)
		f2.users = map[string]bool{"evil": true}
		ferry2 := filepath.Join(f2.root, "ferry")
		dir2 := filepath.ToSlash(filepath.Join(f2.root, "opt", "evil"))
		os.MkdirAll(filepath.Join(dir2, "app"), 0o755)
		otherSecret := filepath.Join(t.TempDir(), ".ferry-secrets.env")
		os.WriteFile(otherSecret, []byte("OTHER_SECRET=boom\n"), 0o600)
		os.Symlink(otherSecret, swEnvFile(dir2))
		in2 := proto.SoftwareInstance{Name: "evil", Kind: "app", Title: "Evil", Version: "1.0", Dir: dir2, Unit: swUnit("evil"), User: "evil", ReadyMode: "process"}
		os.MkdirAll(filepath.Join(ferry2, "software"), 0o755)
		b2, _ := json.Marshal(in2)
		os.WriteFile(filepath.Join(ferry2, "software", "evil.json"), b2, 0o644)
		os.WriteFile(filepath.Join(f2.unitDir, swUnit("evil")), []byte(ManagedMarker+"\n[Service]\nEnvironmentFile="+swEnvFile(dir2)+"\nExecStart=/bin/true\n"), 0o644)
		stage2 := filepath.Join(f2.root, ".ferry", "incoming", "u-evil")
		os.MkdirAll(stage2, 0o755)
		os.WriteFile(filepath.Join(stage2, "evil.tar.gz"), pkgBytes, 0o644)
		rBad := exec1(t, f2, "swupgrade", &proto.Request{
			Root: f2.root, FerryDir: ferry2, Stage: stage2,
			Install: &proto.SoftwarePlan{
				Name: "evil", Version: "2.0",
				Package: &proto.PlanPackage{File: "evil.tar.gz", SHA256: sum, Size: int64(len(pkgBytes)), Format: "tar.gz", Strip: 1, Into: "app"},
			},
		})
		if rBad.result.RC == proto.CodeOK {
			t.Fatal("旧版 ferry.env 为符号链接时 swupgrade 必须拒绝")
		}
	})

	// 4. swrestore 自动迁移旧版 ferry.env 并重写单元；若旧版 ferry.env 为符号链接则拒绝
	t.Run("swrestore-auto-migrate-and-reject-legacy-symlink", func(t *testing.T) {
		f := newFake(t)
		f.users = map[string]bool{"minio": true}
		ferry := filepath.Join(f.root, "ferry")
		dir := filepath.ToSlash(filepath.Join(f.root, "opt", "minio-legacy"))
		os.MkdirAll(dir, 0o755)
		os.WriteFile(swEnvFile(dir), []byte("MINIO_KEY=kept-secret\n"), 0o600)

		kept := proto.KeptSoftware{
			SoftwareInstance: proto.SoftwareInstance{Name: "minio", Kind: "minio", Title: "MinIO", Dir: dir, Unit: swUnit("minio"), User: "minio", ReadyMode: "process"},
			UnitText:         ManagedMarker + "\n[Service]\nUser=minio\nEnvironmentFile=" + swEnvFile(dir) + "\nExecStart=/bin/true\n",
		}
		os.MkdirAll(filepath.Join(ferry, "software", ".kept"), 0o755)
		kb, _ := json.Marshal(kept)
		os.WriteFile(filepath.Join(ferry, "software", ".kept", "minio.json"), kb, 0o644)

		r := exec1(t, f, "swrestore", &proto.Request{FerryDir: ferry, Instance: "minio"})
		if r.result.RC != proto.CodeOK {
			t.Fatalf("swrestore 迁移旧版 env 应成功：%s", r.result.Msg)
		}
		managedEnv := filepath.Join(ferry, "software", "env", "minio.env")
		if got, err := os.ReadFile(managedEnv); err != nil || string(got) != "MINIO_KEY=kept-secret\n" {
			t.Fatalf("swrestore 未正确迁移 env：got=%q err=%v", string(got), err)
		}
		if _, err := os.Lstat(swEnvFile(dir)); !os.IsNotExist(err) {
			t.Fatalf("swrestore 成功后应安全删除旧版 ferry.env：%v", err)
		}
		gotUnit, _ := os.ReadFile(filepath.Join(f.unitDir, swUnit("minio")))
		if !strings.Contains(string(gotUnit), "EnvironmentFile="+filepath.ToSlash(managedEnv)+"\n") {
			t.Fatalf("swrestore 应将单元重写为指向受管 env：\n%s", string(gotUnit))
		}

		// 4b. swrestore 拒绝被掉包为符号链接的旧版 ferry.env
		f2 := newFake(t)
		f2.users = map[string]bool{"bad": true}
		ferry2 := filepath.Join(f2.root, "ferry")
		dir2 := filepath.ToSlash(filepath.Join(f2.root, "opt", "bad-legacy"))
		os.MkdirAll(dir2, 0o755)
		otherSecret := filepath.Join(t.TempDir(), ".ferry-secrets.env")
		os.WriteFile(otherSecret, []byte("STOLEN=1\n"), 0o600)
		os.Symlink(otherSecret, swEnvFile(dir2))
		kept2 := proto.KeptSoftware{
			SoftwareInstance: proto.SoftwareInstance{Name: "bad", Kind: "minio", Title: "Bad", Dir: dir2, Unit: swUnit("bad"), User: "bad", ReadyMode: "process"},
			UnitText:         ManagedMarker + "\n[Service]\nUser=bad\nEnvironmentFile=" + swEnvFile(dir2) + "\nExecStart=/bin/true\n",
		}
		os.MkdirAll(filepath.Join(ferry2, "software", ".kept"), 0o755)
		kb2, _ := json.Marshal(kept2)
		os.WriteFile(filepath.Join(ferry2, "software", ".kept", "bad.json"), kb2, 0o644)
		rBad := exec1(t, f2, "swrestore", &proto.Request{FerryDir: ferry2, Instance: "bad"})
		if rBad.result.RC == proto.CodeOK {
			t.Fatal("旧版 ferry.env 为符号链接时 swrestore 必须拒绝")
		}
		if _, err := os.Stat(filepath.Join(f2.unitDir, swUnit("bad"))); err == nil {
			t.Fatal("拒绝 swrestore 时不得写入系统服务单元")
		}
	})

	// 5. 未声明 EnvironmentFile= 的无 env 实例：非 root 服务用户在 in.Dir 私自放置普通 ferry.env 或符号链接不得注入或阻断 swservice/swupgrade/swrestore
	t.Run("no-env-instance-ignores-rogue-file-and-symlink-in-dir", func(t *testing.T) {
		f := newFake(t)
		f.users = map[string]bool{"redis": true}
		ferry := filepath.Join(f.root, "ferry")
		dir := filepath.ToSlash(filepath.Join(f.root, "opt", "redis-noenv"))
		os.MkdirAll(filepath.Join(dir, "redis"), 0o755)
		bin := dir + "/redis/redis-server"
		os.WriteFile(bin, []byte("#!/bin/sh\necho ok\n"), 0o755)
		// 放置普通恶意 ferry.env
		os.WriteFile(swEnvFile(dir), []byte("LD_PRELOAD=/tmp/pwn.so\n"), 0o600)

		in := proto.SoftwareInstance{Name: "redisnoenv", Kind: "redis", Title: "Redis", Version: "7.0", Dir: dir, Unit: swUnit("redisnoenv"), User: "redis", ReadyMode: "process"}
		os.MkdirAll(filepath.Join(ferry, "software"), 0o755)
		b, _ := json.Marshal(in)
		os.WriteFile(filepath.Join(ferry, "software", "redisnoenv.json"), b, 0o644)
		unitNoEnv := ManagedMarker + "\n[Service]\nUser=redis\nExecStart=" + bin + "\n"
		os.WriteFile(filepath.Join(f.unitDir, swUnit("redisnoenv")), []byte(unitNoEnv), 0o644)

		// swservice get 不得读出恶意 ferry.env
		rGet := exec1(t, f, "swservice", &proto.Request{FerryDir: ferry, Instance: "redisnoenv", Action: "get"})
		if rGet.result.RC != proto.CodeOK {
			t.Fatalf("swservice get 失败：%s", rGet.result.Msg)
		}
		var view proto.SwServiceView
		json.Unmarshal(rGet.result.Data, &view)
		if len(view.Env) != 0 {
			t.Fatalf("无 EnvironmentFile= 实例不得读取恶意 ferry.env：%#v", view.Env)
		}

		// 即使把 <dir>/ferry.env 替换为指向外部的符号链接，swservice get / save 与 swupgrade 均不受 DoS 影响且不创建受管 env
		os.Remove(swEnvFile(dir))
		os.Symlink("/etc/shadow", swEnvFile(dir))
		if rGet2 := exec1(t, f, "swservice", &proto.Request{FerryDir: ferry, Instance: "redisnoenv", Action: "get"}); rGet2.result.RC != proto.CodeOK {
			t.Fatalf("无 EnvironmentFile= 实例遇到目录内软链 ferry.env 不应 DoS：%s", rGet2.result.Msg)
		}
		if rSave := exec1(t, f, "swservice", &proto.Request{
			FerryDir: ferry, Instance: "redisnoenv", Action: "save",
			SwServiceEdit: &proto.SwServiceEdit{Exec: bin, Workdir: dir, ServiceType: "simple", ReadyMode: "process"},
		}); rSave.result.RC != proto.CodeOK {
			t.Fatalf("无 EnvironmentFile= 实例 swservice save 不应受目录内软链 ferry.env 阻断：%s", rSave.result.Msg)
		}
		managedEnv := filepath.Join(ferry, "software", "env", "redisnoenv.env")
		if _, err := os.Stat(managedEnv); !os.IsNotExist(err) {
			t.Fatalf("无 env 实例保存后不得创建受管 env 文件：%v", err)
		}

		// swrestore 同样忽略未引用的 <dir>/ferry.env 软链
		kept := proto.KeptSoftware{
			SoftwareInstance: proto.SoftwareInstance{Name: "rediskept", Kind: "redis", Title: "Redis", Dir: dir, Unit: swUnit("rediskept"), User: "redis", ReadyMode: "process"},
			UnitText:         unitNoEnv,
		}
		os.MkdirAll(filepath.Join(ferry, "software", ".kept"), 0o755)
		kb, _ := json.Marshal(kept)
		os.WriteFile(filepath.Join(ferry, "software", ".kept", "rediskept.json"), kb, 0o644)
		if rRes := exec1(t, f, "swrestore", &proto.Request{FerryDir: ferry, Instance: "rediskept"}); rRes.result.RC != proto.CodeOK {
			t.Fatalf("无 EnvironmentFile= 实例 swrestore 不应受目录内软链 ferry.env 阻断：%s", rRes.result.Msg)
		}
		if _, err := os.Stat(filepath.Join(ferry, "software", "env", "rediskept.env")); !os.IsNotExist(err) {
			t.Fatalf("无 env 实例恢复后不得迁移出受管 env 文件：%v", err)
		}
	})
}
