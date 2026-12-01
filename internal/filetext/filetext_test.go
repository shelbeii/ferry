package filetext

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf16"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func utf16WithBOM(s string, order binary.ByteOrder) []byte {
	units := append([]uint16{0xfeff}, utf16.Encode([]rune(s))...)
	b := make([]byte, 2*len(units))
	for i, u := range units {
		order.PutUint16(b[2*i:], u)
	}
	return b
}

func TestDecodeControlCharsReadOnlyPreview(t *testing.T) {
	t.Run("log-with-nul", func(t *testing.T) {
		line := "2026/12/01 14:19:30.458 [E] [WTPlan.go:518] err:readObjectStart: expect { or n, but found \x00, error found in #0 byte\n"
		doc, err := Decode(strings.NewReader(line))
		if err != nil {
			t.Fatal(err)
		}
		if doc.Unsupported != "" || doc.ReadOnly == "" || doc.Revision != "" || doc.Encoding != "UTF-8" {
			t.Fatalf("含偶发 NUL 的日志应允许只读预览且禁止编辑：%+v", doc)
		}
		if strings.ContainsRune(doc.Content, 0) || !strings.ContainsRune(doc.Content, '␀') {
			t.Fatalf("NUL 应替换为可见占位符：%q", doc.Content)
		}
	})

	t.Run("log-with-ansi-escape", func(t *testing.T) {
		line := "\x1b[32mINFO\x1b[0m server started on :8080\n\x1b[31mERROR\x1b[0m timeout\n"
		doc, err := Decode(strings.NewReader(line))
		if err != nil {
			t.Fatal(err)
		}
		if doc.Unsupported != "" || doc.ReadOnly == "" || doc.Revision != "" {
			t.Fatalf("含 ANSI 转义符的日志应允许只读预览：%+v", doc)
		}
		if strings.ContainsRune(doc.Content, 0x1b) || !strings.ContainsRune(doc.Content, '␛') {
			t.Fatalf("ESC 应替换为可见占位符：%q", doc.Content)
		}
	})

	t.Run("utf16-with-nul", func(t *testing.T) {
		raw := utf16WithBOM(strings.Repeat("日志内容正常输出\r\n", 8)+"found \x00 here\r\n", binary.LittleEndian)
		doc, err := Decode(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if doc.Unsupported != "" || doc.ReadOnly == "" || doc.Revision != "" || doc.Encoding != "UTF-16 LE" || doc.LineEnding != "CRLF" {
			t.Fatalf("带 BOM 的 UTF-16 含偶发控制字符应允许只读预览：%+v", doc)
		}
		if !strings.ContainsRune(doc.Content, '␀') {
			t.Fatalf("应包含 NUL 占位符：%q", doc.Content)
		}
	})

	t.Run("truncated-log-with-nul", func(t *testing.T) {
		raw := "2026/12/01 [E] found \x00 here\n" + strings.Repeat("a", Limit)
		doc, err := Decode(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if !doc.Truncated || doc.Unsupported != "" || doc.ReadOnly == "" || doc.Revision != "" {
			t.Fatalf("超大且含控制字符的日志应截断并只读预览：%+v", doc)
		}
		if !strings.ContainsRune(doc.Content, '␀') {
			t.Fatal("截断预览中也应替换控制字符")
		}
	})
}

func TestDecodeStillRejectsBinary(t *testing.T) {
	utf16NoBOM := make([]byte, 0, 200)
	for _, r := range strings.Repeat("Hello World ", 8) {
		utf16NoBOM = append(utf16NoBOM, byte(r), 0)
	}
	elfPadded := append([]byte("\x7fELF"), bytes.Repeat([]byte("a"), 500)...)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"elf-header", []byte("\x7fELF\x02\x01\x00")},
		{"elf-padded", elfPadded},
		{"short-nul", []byte("text\x00more")},
		{"single-nul", []byte{0}},
		{"utf16-without-bom", utf16NoBOM},
		{"dense-nul", append(bytes.Repeat([]byte("a"), 100), bytes.Repeat([]byte{0}, 5)...)},
		{"dense-esc", bytes.Repeat([]byte("\x1b"), 10)},
		{"png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}},
		{"invalid-utf8", []byte("invalid\xe4\xb8")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := Decode(bytes.NewReader(tc.data))
			if err != nil || doc.Unsupported == "" || doc.Content != "" || doc.Encoding != "" {
				t.Fatalf("二进制或损坏编码必须拒绝预览：%+v, %v", doc, err)
			}
		})
	}
}

func TestTextAndEncodeRemainStrictOnControlChars(t *testing.T) {
	logWithNul := strings.Repeat("a", 200) + "\x00"
	if _, _, ok := Text([]byte(logWithNul), false); ok {
		t.Fatal("Text 必须继续拒绝任何控制字符")
	}
	if _, _, ok := Text([]byte("hello\x7fworld"), false); ok {
		t.Fatal("Text 必须拒绝 DEL 控制字符")
	}
	orig := &Document{Encoding: "UTF-8", LineEnding: "LF"}
	if _, err := Encode(logWithNul, orig); err == nil {
		t.Fatal("Encode 必须拒绝保存包含控制字符的内容")
	}
}

func TestDecodeTail(t *testing.T) {
	t.Run("small-file-keeps-full-editable", func(t *testing.T) {
		raw := []byte("line1\nline2\n")
		doc, err := DecodeTail(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		if doc.Truncated || doc.Tail || doc.Revision == "" || doc.Content != "line1\nline2\n" {
			t.Fatalf("未超限文件应保持完整可编辑：%+v", doc)
		}
	})

	t.Run("large-utf8-skips-partial-leading-rune", func(t *testing.T) {
		for _, cut := range []int{1, 2, 3} {
			// "😀" 占 4 字节，恰好跨过 size-Limit 边界
			tail := strings.Repeat("b", Limit-cut) + "LATEST_LINE\n"
			raw := []byte("OLD_HEAD\n" + strings.Repeat("a", 16) + "😀" + tail[12:])
			// 精确构造使 size - Limit 落在 "😀" 的第 cut 字节上
			suffix := strings.Repeat("x", Limit-(4-cut)-len("LATEST_LINE\n")) + "LATEST_LINE\n"
			raw = []byte("HEAD_" + "😀" + suffix)
			doc, err := DecodeTail(bytes.NewReader(raw), int64(len(raw)))
			if err != nil {
				t.Fatal(err)
			}
			if !doc.Truncated || !doc.Tail || doc.Revision != "" || doc.Unsupported != "" {
				t.Fatalf("cut=%d 大文件末尾预览失败：%+v", cut, doc)
			}
			if !strings.HasSuffix(doc.Content, "LATEST_LINE\n") || strings.ContainsRune(doc.Content, '\uFFFD') {
				t.Fatalf("cut=%d 末尾内容损坏", cut)
			}
		}
	})

	t.Run("large-utf8-tail-with-nul", func(t *testing.T) {
		raw := []byte(strings.Repeat("a", Limit+100) + "err: found \x00 at tail\n")
		doc, err := DecodeTail(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		if !doc.Truncated || !doc.Tail || doc.ReadOnly == "" || !strings.HasSuffix(doc.Content, "err: found ␀ at tail\n") {
			t.Fatalf("末尾含 NUL 的大日志应可只读预览：%+v", doc)
		}
	})

	t.Run("large-utf16-tail-surrogate-boundary", func(t *testing.T) {
		for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
			// 超过 Limit 字节的 UTF-16 文本，确保代理对跨边界也不报错
			text := "HEAD" + "😀" + strings.Repeat("a", Limit/2+5) + "TAIL\n"
			raw := utf16WithBOM(text, order)
			doc, err := DecodeTail(bytes.NewReader(raw), int64(len(raw)))
			if err != nil {
				t.Fatal(err)
			}
			if !doc.Truncated || !doc.Tail || doc.Unsupported != "" || !strings.HasSuffix(doc.Content, "TAIL\n") {
				t.Fatalf("UTF-16 末尾预览失败：encoding=%s unsupported=%q err=%v", doc.Encoding, doc.Unsupported, err)
			}
		}
	})

	t.Run("large-utf32-rejected", func(t *testing.T) {
		raw := append([]byte{0xff, 0xfe, 0, 0}, bytes.Repeat([]byte{0x41, 0, 0, 0}, Limit/4+4)...)
		doc, err := DecodeTail(bytes.NewReader(raw), int64(len(raw)))
		if err != nil || doc.Unsupported == "" {
			t.Fatalf("UTF-32 大文件仍应拒绝预览：%+v, %v", doc, err)
		}
	})
}

func TestDecodeGB18030ReadOnlyPreview(t *testing.T) {
	enc := simplifiedchinese.GB18030.NewEncoder()
	t.Run("gbk-log-file", func(t *testing.T) {
		src := "2026/12/01 [INFO] 服务启动成功，监听端口 8080\r\n配置文件加载完成\r\n"
		gb, err := enc.Bytes([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := Decode(bytes.NewReader(gb))
		if err != nil {
			t.Fatal(err)
		}
		if doc.Unsupported != "" || doc.Encoding != "GB18030" || doc.ReadOnly == "" || doc.Revision != "" || doc.Content != src || doc.LineEnding != "CRLF" {
			t.Fatalf("GB18030 日志应可只读预览：%+v", doc)
		}
	})

	t.Run("gbk-large-head-and-tail", func(t *testing.T) {
		line, err := enc.Bytes([]byte("日志内容正常输出，当前状态运行中\n"))
		if err != nil {
			t.Fatal(err)
		}
		// 构造超过 1 MiB 且故意让边界落在双字节汉字中间的 GBK 文件
		tailMark, _ := enc.Bytes([]byte("最新一条末尾日志\n"))
		raw := append([]byte("A"), bytes.Repeat(line, Limit/len(line)+10)...)
		raw = append(raw, tailMark...)
		head, err := Decode(bytes.NewReader(raw))
		if err != nil || !head.Truncated || head.Unsupported != "" || head.Encoding != "GB18030" || head.ReadOnly == "" {
			t.Fatalf("大 GBK 开头预览失败：%+v, %v", head, err)
		}
		tail, err := DecodeTail(bytes.NewReader(raw), int64(len(raw)))
		if err != nil || !tail.Truncated || !tail.Tail || tail.Unsupported != "" || tail.Encoding != "GB18030" || !strings.HasSuffix(tail.Content, "最新一条末尾日志\n") {
			t.Fatalf("大 GBK 末尾预览失败：%+v, %v", tail, err)
		}
	})

	t.Run("binary-magic-and-truncated-utf8-not-misdetected-as-gbk", func(t *testing.T) {
		for _, data := range [][]byte{
			[]byte("invalid\xe4\xb8"),
			{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0xb0, 0xa1, 0xb0, 0xa2},
			{'P', 'K', 0x03, 0x04, 0xb0, 0xa1, 0xb0, 0xa2},
		} {
			doc, err := Decode(bytes.NewReader(data))
			if err != nil || doc.Unsupported == "" {
				t.Fatalf("不应把 %x 误判为 GB18030：%+v, %v", data, doc, err)
			}
		}
	})
}
