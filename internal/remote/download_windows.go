package remote

import "golang.org/x/sys/windows"

// 同目录移动，禁止替换现有目标。在 FAT32/exFAT 等不支持硬链接的卷上也无需先占位。
func moveNewDownload(tmp, local string) error {
	from, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(local)
	if err != nil {
		return err
	}
	return windows.MoveFile(from, to)
}
