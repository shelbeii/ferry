package agent

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	systemBundleFilename = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+~:%-]{0,239}$`)
	// maxSystemBundleBytes 离线系统软件包 ZIP 解压总字节上限（默认 2 GiB，按实际解压字节强制截断，防 ZIP 炸弹）。
	maxSystemBundleBytes int64 = 2 << 30
)

func checkSystemBundle(manager, bundle string) error {
	switch bundle {
	case "":
		return nil
	case "rpm":
		if manager == "dnf" || manager == "yum" {
			return nil
		}
	case "deb":
		if manager == "apt-get" {
			return nil
		}
	}
	return fmt.Errorf("%s 离线包不适用于此服务器的软件包管理器 %s", strings.ToUpper(bundle), manager)
}

func unpackSystemBundle(src, dst, bundle string) ([]string, error) {
	z, err := zip.OpenReader(src)
	if err != nil {
		return nil, err
	}
	defer z.Close()
	var files []string
	var written int64
	seen := map[string]bool{}
	for _, entry := range z.File {
		if !strings.EqualFold(path.Ext(entry.Name), "."+bundle) {
			continue
		}
		name := path.Base(entry.Name)
		if !entry.Mode().IsRegular() || !systemBundleFilename.MatchString(name) || seen[name] {
			return nil, fmt.Errorf("离线软件包文件名无效或重复：%q", name)
		}
		remain := maxSystemBundleBytes - written
		if len(files) >= 512 || remain <= 0 || entry.UncompressedSize64 > uint64(remain) {
			return nil, errors.New("离线包集合超过 512 个包或 2 GiB 解压大小")
		}
		seen[name] = true
		local := filepath.Join(dst, name)
		n, err := extractSystemPackage(entry, local, bundle, remain)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", name, err)
		}
		written += n
		files = append(files, local)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("离线包集合里没有 .%s 文件", bundle)
	}
	return files, nil
}

func extractSystemPackage(entry *zip.File, dst, bundle string, limit int64) (int64, error) {
	r, err := entry.Open()
	if err != nil {
		return 0, err
	}
	defer r.Close()
	magic := []byte("!<arch>\n")
	if bundle == "rpm" {
		magic = []byte{0xed, 0xab, 0xee, 0xdb}
	}
	if int64(len(magic)) > limit {
		return 0, errors.New("离线包集合超过 512 个包或 2 GiB 解压大小")
	}
	head := make([]byte, len(magic))
	if _, err := io.ReadFull(r, head); err != nil || !bytes.Equal(head, magic) {
		return 0, fmt.Errorf("文件不是有效的 %s 软件包", strings.ToUpper(bundle))
	}
	return writeEntryLimit(dst, io.MultiReader(bytes.NewReader(head), r), 0o600, limit)
}

func writeEntry(p string, r io.Reader, mode os.FileMode) error {
	_, err := writeEntryLimit(p, r, mode, maxSystemBundleBytes)
	return err
}

func writeEntryLimit(p string, r io.Reader, mode os.FileMode, limit int64) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return 0, err
	}
	out, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return 0, err
	}
	cleanup := func(cause error) (int64, error) {
		_ = out.Close()
		_ = os.Remove(p)
		return 0, cause
	}
	n, err := io.Copy(out, io.LimitReader(r, limit+1))
	if err != nil {
		return cleanup(err)
	}
	if n > limit {
		return cleanup(errors.New("离线包集合超过 512 个包或 2 GiB 解压大小"))
	}
	if err := out.Chmod(mode); err != nil {
		return cleanup(err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(p)
		return 0, err
	}
	return n, nil
}

// checkSingleSystemPackage 校验单个 .rpm / .deb 离线包文件头并复制到临时目录供包管理器使用。
func prepareSingleSystemPackage(src, dst, kind, fileName string) ([]string, error) {
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	magic := []byte("!<arch>\n")
	if kind == "rpm" {
		magic = []byte{0xed, 0xab, 0xee, 0xdb}
	}
	head := make([]byte, len(magic))
	if _, err := io.ReadFull(f, head); err != nil || !bytes.Equal(head, magic) {
		return nil, fmt.Errorf("文件不是有效的 %s 软件包", strings.ToUpper(kind))
	}
	name := path.Base(fileName)
	if !systemBundleFilename.MatchString(name) {
		name = "package." + kind
	}
	local := filepath.Join(dst, name)
	if err := writeEntry(local, io.MultiReader(bytes.NewReader(head), f), 0o600); err != nil {
		return nil, err
	}
	return []string{local}, nil
}

func packageArguments(pkgs, offline []string) string {
	if len(offline) == 0 {
		return strings.Join(pkgs, " ")
	}
	args := make([]string, 0, len(offline))
	for _, path := range offline {
		args = append(args, shellQuote(path))
	}
	return strings.Join(args, " ")
}

// packageManagerArgs 离线包安装时默认关掉软件源（只用包里的本地文件）；当 useRepos 为 true 时允许结合软件源补齐基础依赖。
// apt 的 --no-download 在 apt 2.4（Ubuntu 22.04）里和本地 .deb 一起用会报
// "Pathname to install is not absolute"，所以 apt 改用不加载任何软件源。
func packageManagerArgs(manager string, offline []string, useRepos bool) string {
	if len(offline) == 0 || useRepos {
		return manager
	}
	if manager == "apt-get" {
		return manager + " -o Dir::Etc::sourcelist=/dev/null -o Dir::Etc::sourceparts=/dev/null"
	}
	return manager + " --disablerepo='*'"
}
