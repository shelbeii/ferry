package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

func (a *Agent) listJDKs() int {
	if r := a.req.Runtime; r != nil && r.Dir != "" {
		if err := checkJDKLocation(r.Dir); err != nil {
			return a.result(proto.CodeBadInput, err.Error(), nil)
		}
		list := []proto.InstalledJDK{}
		entries, err := os.ReadDir(r.Dir)
		if err != nil && !os.IsNotExist(err) {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		for _, entry := range entries {
			home := filepath.Join(r.Dir, entry.Name())
			if jdk, ok := customJDKAt(home); ok {
				list = append(list, jdk)
			}
		}
		sortJDKs(list)
		return a.result(proto.CodeOK, "", list)
	}
	return a.result(proto.CodeOK, "", a.jdkInventory(a.installedRuntimes()))
}

func readInstalledJDK(home string) (proto.Runtime, bool) {
	var r proto.Runtime
	b, err := os.ReadFile(filepath.Join(home, ".ferry-runtime.json"))
	if err != nil || json.Unmarshal(b, &r) != nil || r.Java == 0 {
		return r, false
	}
	if _, err := os.Stat(filepath.Join(home, "bin", "java")); err != nil {
		return r, false
	}
	r.ID = filepath.Base(home)
	return r, true
}

func installedJDK(home string, r proto.Runtime) proto.InstalledJDK {
	return proto.InstalledJDK{Runtime: r, Arch: r.ID[strings.LastIndexByte(r.ID, '-')+1:],
		Path: filepath.ToSlash(filepath.Join(home, "bin", "java"))}
}

// checkJDKLocation 验证自定义父目录。安装以 root 解包，目录链必须阻止普通用户替换目标。
func checkJDKLocation(dir string) error {
	return checkRuntimeLocation(dir, "JDK")
}

func checkRuntimeLocation(dir, label string) error {
	if !path.IsAbs(dir) || path.Clean(dir) != dir || dir == "/" {
		return fmt.Errorf("%s 安装目录要写服务器上的绝对路径：%q", label, dir)
	}
	if err := validInstallDir(path.Join(dir, "jdk-version")); err != nil {
		return err
	}
	if err := checkJDKParents(dir); err != nil {
		return err
	}
	if noExecMount(nearestDir(dir)) {
		return fmt.Errorf("%s 安装目录所在的挂载点设置了 noexec：%s", label, dir)
	}
	return nil
}

func checkJDKParents(dir string) error {
	parent := filepath.Dir(dir)
	if parent == dir {
		return nil
	}
	if err := checkJDKParents(parent); err != nil {
		return err
	}
	uid, mode, err := ownerOf(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if uid != 0 || !mode.IsDir() || mode.Perm()&0o022 != 0 {
		return fmt.Errorf("运行环境安装位置 %s 必须是 root 所有、其他用户不可写的真实目录", dir)
	}
	return nil
}

// checkRootOwnedChain 校验 dir 及其全部祖先均归 root 所有且非组/其他用户可写，
// 允许 root 所有的系统符号链接目录（兼容 usr-merge 发行版上的 /sbin -> usr/sbin、/bin -> usr/bin 及 JDK 版本软链）。
func checkRootOwnedChain(dir string) error {
	parent := filepath.Dir(dir)
	if parent == dir {
		return nil
	}
	if err := checkRootOwnedChain(parent); err != nil {
		return err
	}
	uid, mode, err := ownerOf(dir)
	if err != nil {
		return err
	}
	if mode&os.ModeSymlink != 0 {
		if uid != 0 {
			return fmt.Errorf("拒绝通过非 root 符号链接目录：%s", dir)
		}
		return nil
	}
	if uid != 0 || !mode.IsDir() || mode.Perm()&0o022 != 0 {
		return fmt.Errorf("程序所在目录 %s 必须是 root 所有且其他用户不可写的目录", dir)
	}
	return nil
}

// resolveRootOwnedExec 校验可执行文件自身路径链、解析后真实路径及全部真实祖先目录均归 root 所有且非组/其他用户可写，
// 并返回已解析的真实路径供调用方直接执行，消除符号链接切换 TOCTOU，同时兼容 usr-merge (/sbin -> usr/sbin)。
func resolveRootOwnedExec(p string) (string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", fmt.Errorf("不可信的可执行路径：%q", p)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if err := checkRootOwnedChain(filepath.Dir(p)); err != nil {
		return "", err
	}
	if err := checkJDKParents(filepath.Dir(real)); err != nil {
		return "", err
	}
	uid, mode, err := ownerOf(real)
	if err != nil {
		return "", err
	}
	if uid != 0 || !mode.IsRegular() || mode.Perm()&0o022 != 0 {
		return "", fmt.Errorf("拒绝以 root 执行非 root 所有或可写程序：%s", real)
	}
	return real, nil
}

// checkRootOwnedExec 校验可执行文件及其全部祖先目录均归 root 所有且非组/其他用户可写。
func checkRootOwnedExec(p string) error {
	_, err := resolveRootOwnedExec(p)
	return err
}

// trustedRuntimeBinaryForUser 校验运行环境二进制是否归 root（含所有祖先）或目标非 root 运行用户所有且非组/其他用户可写，
// 防止多用户主机上共享 /opt/* 下其他用户放置的恶意程序被当前应用的运行用户执行。
func trustedRuntimeBinaryForUser(real, userName string) bool {
	if _, err := resolveRootOwnedExec(real); err == nil {
		return true
	}
	if userName == "" || userName == "root" || !reUserName.MatchString(userName) {
		return false
	}
	u, err := user.Lookup(userName)
	if err != nil {
		return false
	}
	wantUID, err := strconv.Atoi(u.Uid)
	if err != nil || wantUID <= 0 {
		return false
	}
	uid, mode, err := ownerOf(real)
	if err != nil || !mode.IsRegular() || mode.Perm()&0o022 != 0 || (uid != 0 && uid != wantUID) {
		return false
	}
	for dir := filepath.Dir(real); ; {
		parent := filepath.Dir(dir)
		if parent == dir {
			return true
		}
		duid, dmode, derr := ownerOf(dir)
		if derr != nil || !dmode.IsDir() || dmode.Perm()&0o022 != 0 || (duid != 0 && duid != wantUID) {
			return false
		}
		dir = parent
	}
}

func customJDKAt(home string) (proto.InstalledJDK, bool) {
	if !reRuntimeID.MatchString(filepath.Base(home)) || checkJDKParents(home) != nil {
		return proto.InstalledJDK{}, false
	}
	r, ok := readInstalledJDK(home)
	if !ok {
		return proto.InstalledJDK{}, false
	}
	item := installedJDK(home, r)
	item.Custom = true
	return item, true
}

func (a *Agent) jdkLocationsDir() string { return filepath.Join(a.runtimesDir(), ".custom-jdks") }

func (a *Agent) customJDKs() []proto.InstalledJDK {
	dir := a.jdkLocationsDir()
	entries, _ := os.ReadDir(dir)
	var out []proto.InstalledJDK
	for _, entry := range entries {
		if !zipx.IsSHA256(entry.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		home := string(b)
		if !filepath.IsAbs(home) || filepath.Clean(home) != home || jdkLocationKey(home) != entry.Name() {
			continue
		}
		if jdk, ok := customJDKAt(home); ok {
			out = append(out, jdk)
		}
	}
	return out
}

func jdkLocationKey(home string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(home))) }

// installCustomJDK 在公共运行环境锁内调用。先登记路径，清单只返回已完整安装的目录。
func (a *Agent) installCustomJDK(r *proto.RuntimeSpec, stage string) int {
	if err := checkJDKLocation(r.Dir); err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	home := filepath.Join(r.Dir, r.ID)
	if err := checkJDKParents(home); err != nil {
		return a.result(proto.CodeBadInput, err.Error(), nil)
	}
	installed, exists := readInstalledJDK(home)
	if !exists || installed.Java != r.Java {
		exists = false
		if stage == "" {
			return a.result(proto.CodeFailed, "服务器上没有可用的 "+home, nil)
		}
		if entries, err := os.ReadDir(home); err == nil {
			if len(entries) > 0 {
				return a.result(proto.CodeFailed, "JDK 目录已被占用："+home, nil)
			}
			_ = os.Remove(home) // 仅移除已验证为空的目录以便原子换上
		} else if !os.IsNotExist(err) {
			return a.result(proto.CodeFailed, err.Error(), nil)
		}
		if err := mkdirInstallParents(r.Dir); err != nil {
			return a.result(proto.CodeFailed, "创建 JDK 安装目录失败："+err.Error(), nil)
		}
	}
	location := filepath.Join(a.jdkLocationsDir(), jdkLocationKey(home))
	if !sameFile(location, []byte(home)) {
		if err := os.MkdirAll(a.jdkLocationsDir(), 0o700); err != nil {
			return a.result(proto.CodeFailed, "登记 JDK 安装位置失败："+err.Error(), nil)
		}
		if err := writeFileAtomic(location, []byte(home), 0o600); err != nil {
			return a.result(proto.CodeFailed, "登记 JDK 安装位置失败："+err.Error(), nil)
		}
	}
	if exists {
		a.info(proto.EvRuntime, "", "JDK %d 已在 %s", r.Java, home)
		return a.result(proto.CodeOK, "", installed)
	}
	if code, msg := a.unpackJDK(r, stage, home); code != proto.CodeOK {
		os.Remove(location)
		return a.result(code, msg, nil)
	}
	ver := r.Version
	if ver == "" {
		ver = strings.TrimPrefix(r.ID, "jdk-")
	}
	a.info(proto.EvRuntime, "", "JDK %d 已安装：%s", r.Java, home)
	return a.result(proto.CodeOK, "", proto.Runtime{ID: r.ID, Java: r.Java, Version: ver})
}
