package remote

import "golang.org/x/sys/unix"

func moveNewDownload(tmp, local string) error {
	return unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, local, unix.RENAME_NOREPLACE)
}
