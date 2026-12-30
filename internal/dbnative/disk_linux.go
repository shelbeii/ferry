//go:build linux

package dbnative

import "syscall"

func diskFree(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	if st.Bsize <= 0 {
		return 0, errDiskFreeUnsupported
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
