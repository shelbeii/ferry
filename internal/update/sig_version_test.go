package update

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
)

func TestVersionBoundSignatureAndAntiReplay(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sums := []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  ferry-linux-amd64\n")
	sig, err := SignSumsVersion(priv.Seed(), sums, "v0.21.0")
	if err != nil {
		t.Fatal(err)
	}
	keys := []ed25519.PublicKey{pub}

	// 同版本验签通过
	if err := VerifySumsVersion(sums, sig, "0.21.0", keys); err != nil {
		t.Fatalf("同版本应验签通过：%v", err)
	}
	// 旧客户端只走 VerifySums（忽略 version/vsig）也通过
	if err := VerifySums(sums, sig, keys); err != nil {
		t.Fatalf("向后兼容 VerifySums 应通过：%v", err)
	}
	// 镜像站用 0.21.0 签名冒充 0.22.0 回放降级必须拦截
	if err := VerifySumsVersion(sums, sig, "0.22.0", keys); err == nil {
		t.Fatal("版本不匹配应拒绝回放降级")
	}
	// 篡改 version 头但保留原 vsig 必须拦截
	tampered := []byte(strings.Replace(string(sig), "version: 0.21.0", "version: 0.22.0", 1))
	if err := VerifySumsVersion(sums, tampered, "0.22.0", keys); err == nil {
		t.Fatal("篡改 version 头应验签失败")
	}
	// 剥离 version / vsig 头时，指定 expectedVersion 必须 fail-closed 拒绝（防降级重放）
	legacySig, err := SignSums(priv.Seed(), sums)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifySumsVersion(sums, legacySig, "0.20.6", keys); err == nil {
		t.Fatal("缺少 version/vsig 时应拒绝（防止剥离降级攻击）")
	}
	// VerifySums（expectedVersion 为空）仍兼容验证旧签名
	if err := VerifySums(sums, legacySig, keys); err != nil {
		t.Fatalf("未指定目标版本的 VerifySums 应通过：%v", err)
	}
}
