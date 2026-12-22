package remote

import "golang.org/x/sys/unix"

func moveNewDownload(tmp, local string) error {
	return unix.RenamexNp(tmp, local, unix.RENAME_EXCL)
}
