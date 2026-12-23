package zipx

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBatch3ReadLayoutRejectsFakeEOCDInComment(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("hello"))
	// 在合法 ZIP 注释中嵌入一个伪造的 EOCD 魔数（0x06054b50），commentLen 不匹配尾部长度
	fake := make([]byte, 22)
	binary.LittleEndian.PutUint32(fake[0:], 0x06054b50)
	binary.LittleEndian.PutUint16(fake[20:], 99) // 故意错位
	_ = zw.SetComment(string(fake) + "extra")
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	layout, err := ReadLayout(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("合法 ZIP 带伪造 EOCD 注释应跳过伪魔数并解析真实 EOCD：%v", err)
	}
	if len(layout.Entries) != 1 || layout.Entries[0].Name != "hello.txt" {
		t.Fatalf("解析条目错误：%#v", layout.Entries)
	}
}

func TestBatch3AssembleRejectsOversizedLibAndPlan(t *testing.T) {
	dir := t.TempDir()
	plan := filepath.Join(dir, "plan.txt")
	pack := filepath.Join(dir, "pack.bin")
	out := filepath.Join(dir, "out.jar")
	sha := strings.Repeat("a", 64)
	libFile := filepath.Join(dir, sha+".jar")
	_ = os.WriteFile(pack, nil, 0o600)
	_ = os.WriteFile(libFile, bytes.Repeat([]byte("x"), 100), 0o600)
	// 计划声称长度 10，但缓存文件实际 100 字节 -> LimitReader(11) 应立即发现长度不符而不是无限读取
	_ = os.WriteFile(plan, []byte("LIB\t"+sha+"\t10\n"), 0o600)
	if err := Assemble(plan, pack, out, func(string) string { return libFile }); err == nil {
		t.Fatal("缓存文件大于声明长度时应失败")
	}
}
