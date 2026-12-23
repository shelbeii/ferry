package update

import (
	"context"
	"testing"
)

func TestBatch4SemverValidationAndDownloadFileGuard(t *testing.T) {
	// P1-29: 正式版 > prerelease；拒绝路径穿越字符
	if !IsNewer("0.14.0", "0.14.0-rc.1") {
		t.Fatal("0.14.0 应新于 0.14.0-rc.1")
	}
	if IsNewer("0.14.0-rc.1", "0.14.0") {
		t.Fatal("0.14.0-rc.1 不应新于 0.14.0")
	}
	if !IsNewer("0.14.0-rc.2", "0.14.0-rc.1") {
		t.Fatal("0.14.0-rc.2 应新于 0.14.0-rc.1")
	}
	for _, bad := range []string{"0.14.0/../../pwn", "0.14.0?x=1", "0.14.0#frag", "0.14.0\\evil", "0.14.0-rc..1"} {
		if _, ok := ParseVersion(bad); ok {
			t.Errorf("ParseVersion 应拒绝非法版本 %q", bad)
		}
	}
	if _, err := DownloadFile(context.Background(), Source{}, "0.14.0", "../evil.exe", t.TempDir(), nil); err == nil {
		t.Fatal("DownloadFile 应拒绝含 .. 的文件名")
	}
}
