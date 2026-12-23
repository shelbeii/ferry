package secret

import "testing"

func TestBatch3KeyringDecodeSymmetricByOS(t *testing.T) {
	tricky := "ferry-b64v1:YWJj" // 形如编码前缀的合法真实密码
	if got := decodeKeyringValueForOS("windows", encodeKeyringValueForOS("windows", tricky)); got != tricky {
		t.Fatalf("Windows 不应误解码 ferry-b64v1: 开头密钥：got %q want %q", got, tricky)
	}
	if got := decodeKeyringValueForOS("darwin", encodeKeyringValueForOS("darwin", tricky)); got != tricky {
		t.Fatalf("macOS 不应误解码 ferry-b64v1: 开头密钥：got %q want %q", got, tricky)
	}
	if got := decodeKeyringValueForOS("linux", encodeKeyringValueForOS("linux", tricky)); got != tricky {
		t.Fatalf("Linux 往返应保持原值：got %q want %q", got, tricky)
	}
}
