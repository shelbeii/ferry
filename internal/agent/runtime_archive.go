package agent

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"os"
	"path"
	"strings"
)

// Node.js 和 Python 的官方包有一层顶级目录，.NET 的包直接从安装根目录开始。
func extractManagedRuntime(archive, dst, kind string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := extractTarSafe(tar.NewReader(gz), dst, safeExtractOptions{
		requireSingleTop: kind != "dotnet",
		reserved:         []string{managedRuntimeMarker},
	}); err != nil {
		return err
	}
	return drainGzipTrailer(gz)
}

func runtimeArchivePath(name string) bool {
	return name != "." && name != ".." && !strings.HasPrefix(name, "../") &&
		!path.IsAbs(name) && !strings.Contains(name, "\\")
}

// sshd 有时继承严格的 umask。无论归档内目录的先后顺序，应用运行用户都应能进入。
func mkdirRuntimeArchiveDirs(root *os.Root, name string) error {
	if name == "." {
		return nil
	}
	if err := root.Mkdir(name, 0o755); err == nil {
		return root.Chmod(name, 0o755)
	} else if errors.Is(err, os.ErrExist) {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := mkdirRuntimeArchiveDirs(root, path.Dir(name)); err != nil {
		return err
	}
	return mkdirRuntimeArchiveDirs(root, name)
}
