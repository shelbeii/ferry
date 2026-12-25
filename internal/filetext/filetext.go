package filetext

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

const (
	Limit      = 1 << 20
	ImageLimit = 4 << 20
)

const (
	controlReadOnlyReason = "此文件包含不可见控制字符（预览已用占位符显示），为避免改动原字节，因此只能查看"
	gb18030ReadOnlyReason = "此文件为 GB18030（GBK）编码，当前仅支持只读预览；如需编辑请下载后修改并上传"
)

type Document struct {
	Identity    string `json:"identity,omitempty"`
	ReadOnly    string `json:"readOnly,omitempty"`
	Backup      bool   `json:"backup"`
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	Content     string `json:"content"`
	Encoding    string `json:"encoding"`
	Truncated   bool   `json:"truncated"`
	Tail        bool   `json:"tail,omitempty"`
	Limit       int    `json:"limit"`
	Unsupported string `json:"unsupported,omitempty"`
	Revision    string `json:"revision,omitempty"` // 完整内容及目标元数据的指纹，保存前校验。
	BOM         bool   `json:"bom"`
	LineEnding  string `json:"lineEnding"`
	ImageMime   string `json:"imageMime,omitempty"` // 二进制图片预览的 MIME 类型（png/jpeg/gif/webp）
	ImageData   string `json:"imageData,omitempty"` // 二进制图片预览的 base64 数据
}

// ImageExtMime 根据文件名后缀判断是否为支持安全预览的二进制图片格式（不含 SVG，SVG 作为文本可编辑并前端单独预览）。
func ImageExtMime(filePath string) string {
	switch strings.ToLower(path.Ext(filePath)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return ""
	}
}

func matchImageMagic(mime string, b []byte) bool {
	switch mime {
	case "image/png":
		return len(b) >= 8 && bytes.Equal(b[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	case "image/jpeg":
		return len(b) >= 3 && b[0] == 0xff && b[1] == 0xd8 && b[2] == 0xff
	case "image/gif":
		return len(b) >= 6 && (bytes.HasPrefix(b, []byte("GIF87a")) || bytes.HasPrefix(b, []byte("GIF89a")))
	case "image/webp":
		return len(b) >= 12 && bytes.HasPrefix(b, []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP"))
	}
	return false
}

// DecodeImage 若文件是支持的二进制图片格式则编码为 base64 预览文档（上限 4 MiB）。
func DecodeImage(filePath string, r io.Reader, size int64) (*Document, bool, error) {
	mime := ImageExtMime(filePath)
	if mime == "" {
		return nil, false, nil
	}
	if size > ImageLimit {
		return &Document{
			Path:        filePath,
			Size:        size,
			Limit:       ImageLimit,
			Unsupported: "图片文件超过 4 MiB 预览上限，请下载后查看。",
		}, true, nil
	}
	b, err := io.ReadAll(io.LimitReader(r, ImageLimit+1))
	if err != nil {
		return nil, true, err
	}
	if len(b) > ImageLimit {
		return &Document{
			Path:        filePath,
			Size:        size,
			Limit:       ImageLimit,
			Unsupported: "图片文件超过 4 MiB 预览上限，请下载后查看。",
		}, true, nil
	}
	if !matchImageMagic(mime, b) {
		return nil, false, nil
	}
	return &Document{
		Path:      filePath,
		Size:      size,
		Limit:     ImageLimit,
		ImageMime: mime,
		ImageData: base64.StdEncoding.EncodeToString(b),
	}, true, nil
}

const unsupportedMessage = "此文件包含二进制数据或使用了暂不支持的编码，请下载后查看。支持 UTF-8、带 BOM 的 UTF-16 及 GB18030（GBK）文本。"

const binarySniffBytes = 8192

func Decode(r io.Reader) (*Document, error) {
	// 先嗅探前 8 KiB（1 个 SFTP 数据包）：遇到已知二进制魔数立即拒绝，
	// 避免误点 .jar/.tar.gz/.so/.sqlite 等二进制文件时先白下 1 MiB。
	// 使用 io.ReadAll(LimitReader) 而不是 io.ReadFull，避免误吞底层返回的真实 io.ErrUnexpectedEOF。
	head, err := io.ReadAll(io.LimitReader(r, binarySniffBytes))
	if err != nil {
		return nil, err
	}
	if len(head) > 0 && hasBinaryMagic(head) {
		return &Document{Limit: Limit, Unsupported: unsupportedMessage}, nil
	}
	b := head
	if len(head) == binarySniffBytes {
		rest, err := io.ReadAll(io.LimitReader(r, int64(Limit+1-len(head))))
		if err != nil {
			return nil, err
		}
		b = make([]byte, 0, len(head)+len(rest))
		b = append(b, head...)
		b = append(b, rest...)
	}
	out := &Document{Limit: Limit, Truncated: len(b) > Limit}
	digest := fmt.Sprintf("%x", sha256.Sum256(b))
	if out.Truncated {
		b = b[:Limit]
	}
	text, encoding, readOnly, ok := decodePreviewText(b, out.Truncated)
	if !ok {
		out.Unsupported = unsupportedMessage
		return out, nil
	}
	out.Content, out.Encoding = text, encoding
	out.BOM = bytes.HasPrefix(b, []byte{0xef, 0xbb, 0xbf}) || encoding == "UTF-16 LE" || encoding == "UTF-16 BE"
	out.LineEnding = detectLineEnding(text)
	if readOnly != "" {
		out.ReadOnly = readOnly
	} else if !out.Truncated {
		out.Revision = digest
	}
	return out, nil
}

// DecodeTail 预览大文件的末尾最多 Limit 字节；文件未超过 Limit 时退回完整 Decode（保持可编辑）。
func DecodeTail(r io.ReadSeeker, size int64) (*Document, error) {
	if size <= Limit {
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		return Decode(r)
	}
	out := &Document{Limit: Limit, Truncated: true, Tail: true}
	var head [4]byte
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	hn, err := io.ReadFull(r, head[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	h := head[:hn]
	if bytes.HasPrefix(h, []byte{0xff, 0xfe, 0, 0}) || bytes.HasPrefix(h, []byte{0, 0, 0xfe, 0xff}) {
		out.Unsupported = unsupportedMessage
		return out, nil
	}
	var encoding string
	var order binary.ByteOrder
	var bom bool
	switch {
	case bytes.HasPrefix(h, []byte{0xff, 0xfe}):
		encoding, order, bom = "UTF-16 LE", binary.LittleEndian, true
	case bytes.HasPrefix(h, []byte{0xfe, 0xff}):
		encoding, order, bom = "UTF-16 BE", binary.BigEndian, true
	default:
		encoding = "UTF-8"
		bom = bytes.HasPrefix(h, []byte{0xef, 0xbb, 0xbf})
	}
	off := size - Limit
	if order != nil && (off-2)%2 != 0 {
		off++ // 保持 UTF-16 两字节对齐
	}
	if _, err := r.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(r, Limit))
	if err != nil {
		return nil, err
	}
	var rawText string
	if order != nil {
		if len(b)%2 != 0 {
			b = b[:len(b)-1]
		}
		units := make([]uint16, len(b)/2)
		for i := range units {
			units[i] = order.Uint16(b[2*i:])
		}
		// 末尾窗口的开头可能正好切在代理对后半个上，只跳过首个孤立低代理。
		if len(units) > 0 && units[0] >= 0xdc00 && units[0] <= 0xdfff {
			units = units[1:]
		}
		for i := 0; i < len(units); i++ {
			u := units[i]
			if u >= 0xd800 && u <= 0xdbff {
				if i+1 == len(units) || units[i+1] < 0xdc00 || units[i+1] > 0xdfff {
					out.Unsupported = unsupportedMessage
					return out, nil
				}
				i++
			} else if u >= 0xdc00 && u <= 0xdfff {
				out.Unsupported = unsupportedMessage
				return out, nil
			}
		}
		rawText = string(utf16.Decode(units))
	} else {
		// 末尾窗口的开头可能切在多字节 UTF-8 字符中间，跳过最多 3 个续字节。
		utf8Slice := b
		for skip := 0; skip < utf8.UTFMax-1 && len(utf8Slice) > 0 && (utf8Slice[0]&0xc0) == 0x80; skip++ {
			utf8Slice = utf8Slice[1:]
		}
		if utf8.Valid(utf8Slice) {
			rawText = string(utf8Slice)
		} else if !bom {
			gbText, ok := decodeGB18030(b, true, false)
			if !ok {
				out.Unsupported = unsupportedMessage
				return out, nil
			}
			rawText = gbText
			encoding = "GB18030"
		} else {
			out.Unsupported = unsupportedMessage
			return out, nil
		}
	}
	text, hasControl, ok := sanitizePreviewControl(rawText)
	if !ok {
		out.Unsupported = unsupportedMessage
		return out, nil
	}
	out.Content, out.Encoding, out.BOM = text, encoding, bom
	out.LineEnding = detectLineEnding(text)
	if encoding == "GB18030" {
		out.ReadOnly = gb18030ReadOnlyReason
	} else if hasControl {
		out.ReadOnly = controlReadOnlyReason
	}
	return out, nil
}

func detectLineEnding(text string) string {
	if strings.Contains(text, "\r\n") {
		return "CRLF"
	}
	if strings.Contains(text, "\r") {
		return "CR"
	}
	return "LF"
}

func isControlRune(r rune) bool {
	return (r < 0x20 && r != '\t' && r != '\n' && r != '\r' && r != '\f') || r == 0x7f
}

func controlPicture(r rune) rune {
	if r == 0x7f {
		return 0x2421 // ␡
	}
	return 0x2400 + r // ␀..␟
}

func decodeEncoding(b []byte, truncated bool) (string, string, bool) {
	encoding := "UTF-8"
	var text string
	switch {
	case bytes.HasPrefix(b, []byte{0xff, 0xfe, 0, 0}), bytes.HasPrefix(b, []byte{0, 0, 0xfe, 0xff}):
		return "", "", false // UTF-32 的 BOM 不能当成 UTF-16。
	case bytes.HasPrefix(b, []byte{0xff, 0xfe}), bytes.HasPrefix(b, []byte{0xfe, 0xff}):
		var order binary.ByteOrder = binary.LittleEndian
		encoding = "UTF-16 LE"
		if b[0] == 0xfe {
			order, encoding = binary.BigEndian, "UTF-16 BE"
		}
		b = b[2:]
		if len(b)%2 != 0 {
			if !truncated {
				return "", "", false
			}
			b = b[:len(b)-1]
		}
		units := make([]uint16, len(b)/2)
		for i := range units {
			units[i] = order.Uint16(b[2*i:])
		}
		if truncated && len(units) > 0 && units[len(units)-1] >= 0xd800 && units[len(units)-1] <= 0xdbff {
			units = units[:len(units)-1]
		}
		for i := 0; i < len(units); i++ {
			u := units[i]
			if u >= 0xd800 && u <= 0xdbff {
				if i+1 == len(units) || units[i+1] < 0xdc00 || units[i+1] > 0xdfff {
					return "", "", false
				}
				i++
			} else if u >= 0xdc00 && u <= 0xdfff {
				return "", "", false
			}
		}
		text = string(utf16.Decode(units))
	default:
		b = bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})
		if truncated {
			// 预览边界可能正好切在一个 UTF-8 字符中间，只去掉不完整的尾部。
			for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
				if utf8.RuneStart(b[i]) {
					if !utf8.FullRune(b[i:]) {
						b = b[:i]
					}
					break
				}
			}
		}
		if !utf8.Valid(b) {
			return "", "", false
		}
		text = string(b)
	}
	return text, encoding, true
}

func hasUTF16Or32BOM(b []byte) bool {
	return bytes.HasPrefix(b, []byte{0xff, 0xfe}) ||
		bytes.HasPrefix(b, []byte{0xfe, 0xff}) ||
		bytes.HasPrefix(b, []byte{0, 0, 0xfe, 0xff})
}

func hasBinaryMagic(b []byte) bool {
	for _, magic := range [][]byte{
		{0x7f, 'E', 'L', 'F'},
		{0x89, 'P', 'N', 'G'},
		{0x1f, 0x8b},
		{'P', 'K', 0x03, 0x04},
		{0xff, 0xd8, 0xff},
		{'G', 'I', 'F', '8'},
		{'%', 'P', 'D', 'F', '-'},
		[]byte("SQLite format 3\x00"),
	} {
		if bytes.HasPrefix(b, magic) {
			return true
		}
	}
	return false
}

func isCommonCJK(r rune) bool {
	return (r >= 0x4e00 && r <= 0x9fff) ||
		(r >= 0x3000 && r <= 0x303f) ||
		(r >= 0xff00 && r <= 0xffef) ||
		(r >= 0x2010 && r <= 0x2027)
}

// decodeGB18030 尝试将非 UTF-8 内容按 GB18030（GBK）解码用于只读预览。
// 要求排除二进制魔数、无替换符/C1 控制符/私有区字符，且至少包含 2 个常见中文字符并占非 ASCII 字符 90% 以上，
// 防止二进制文件或截断的 UTF-8 被误判成乱码汉字。
func decodeGB18030(b []byte, trimHead, trimTail bool) (string, bool) {
	if len(b) < 4 || hasBinaryMagic(b) || bytes.HasPrefix(b, []byte{0xef, 0xbb, 0xbf}) {
		return "", false
	}
	headMax, tailMax := 0, 0
	if trimHead {
		headMax = min(3, len(b)-1)
	}
	if trimTail {
		tailMax = min(3, len(b)-1)
	}
	for hs := 0; hs <= headMax; hs++ {
		for ts := 0; ts <= tailMax; ts++ {
			if hs+ts >= len(b) {
				continue
			}
			slice := b[hs : len(b)-ts]
			decoded, err := simplifiedchinese.GB18030.NewDecoder().Bytes(slice)
			if err != nil || bytes.Contains(decoded, []byte("\uFFFD")) {
				continue
			}
			s := string(decoded)
			var nonASCII, commonCJK int
			bad := false
			for _, r := range s {
				if r < 0x80 {
					continue
				}
				if (r >= 0x80 && r <= 0x9f) || (r >= 0xe000 && r <= 0xf8ff) || r == utf8.RuneError {
					bad = true
					break
				}
				nonASCII++
				if isCommonCJK(r) {
					commonCJK++
				}
			}
			if bad || commonCJK < 2 || commonCJK*10 < nonASCII*9 {
				continue
			}
			return s, true
		}
	}
	return "", false
}

// decodePreviewText 解码可预览的文本：纯文本正常返回；合法编码但混入少量控制字符
// （如日志中偶发的 0x00 或 ANSI 颜色转义 0x1b）或 GB18030（GBK）编码时，返回只读预览说明，
// 避免破坏原字节，同时仍拦截真正的二进制文件和无 BOM 的 UTF-16。
func decodePreviewText(b []byte, truncated bool) (string, string, string, bool) {
	text, encoding, ok := decodeEncoding(b, truncated)
	readOnly := ""
	if !ok {
		if hasUTF16Or32BOM(b) {
			return "", "", "", false
		}
		gbText, gbOK := decodeGB18030(b, false, truncated)
		if !gbOK {
			return "", "", "", false
		}
		text, encoding, readOnly = gbText, "GB18030", gb18030ReadOnlyReason
	}
	sanitized, hasControl, ok := sanitizePreviewControl(text)
	if !ok {
		return "", "", "", false
	}
	if hasControl && readOnly == "" {
		readOnly = controlReadOnlyReason
	}
	return sanitized, encoding, readOnly, true
}

func sanitizePreviewControl(text string) (string, bool, bool) {
	var total, esc, other int
	for _, r := range text {
		total++
		if isControlRune(r) {
			if r == 0x1b {
				esc++
			} else {
				other++
			}
		}
	}
	if esc == 0 && other == 0 {
		return text, false, true
	}
	if strings.HasPrefix(text, "\x7fELF") || other*50 > total || (other+esc)*5 > total {
		return "", false, false
	}
	sanitized := strings.Map(func(r rune) rune {
		if isControlRune(r) {
			return controlPicture(r)
		}
		return r
	}, text)
	return sanitized, true, true
}

func Text(b []byte, truncated bool) (string, string, bool) {
	text, encoding, ok := decodeEncoding(b, truncated)
	if !ok || strings.ContainsFunc(text, isControlRune) {
		return "", "", false
	}
	return text, encoding, true
}

func Encode(text string, original *Document) ([]byte, error) {
	if !utf8.ValidString(text) || len(text) > Limit*4 {
		return nil, errors.New("内容无效或过大，无法保存")
	}
	if _, _, ok := Text([]byte(text), false); !ok {
		return nil, errors.New("内容包含二进制控制字符，无法作为文本保存")
	}
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	switch original.LineEnding {
	case "CRLF":
		text = strings.ReplaceAll(text, "\n", "\r\n")
	case "CR":
		text = strings.ReplaceAll(text, "\n", "\r")
	}
	var data []byte
	switch original.Encoding {
	case "UTF-8":
		if original.BOM {
			data = append(data, 0xef, 0xbb, 0xbf)
		}
		data = append(data, text...)
	case "UTF-16 LE", "UTF-16 BE":
		var order binary.ByteOrder = binary.LittleEndian
		if original.Encoding == "UTF-16 BE" {
			order = binary.BigEndian
		}
		units := append([]uint16{0xfeff}, utf16.Encode([]rune(text))...)
		data = make([]byte, len(units)*2)
		for i, u := range units {
			order.PutUint16(data[2*i:], u)
		}
	default:
		return nil, errors.New("暂不支持保存此文件编码")
	}
	if len(data) > Limit {
		return nil, errors.New("编辑后的文件超过 1 MiB，请下载后编辑并上传")
	}
	return data, nil
}
