package filetext

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

func TestDecodeImageFormats(t *testing.T) {
	cases := []struct {
		name string
		path string
		raw  []byte
		mime string
	}{
		{"png", "/srv/logo.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01}, "image/png"},
		{"jpeg", "/srv/photo.JPG", []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}, "image/jpeg"},
		{"gif89a", "/srv/anim.gif", []byte("GIF89a\x01\x00\x01\x00"), "image/gif"},
		{"webp", "/srv/banner.webp", []byte("RIFF\x10\x00\x00\x00WEBPextra"), "image/webp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, handled, err := DecodeImage(tc.path, bytes.NewReader(tc.raw), int64(len(tc.raw)))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !handled || doc == nil {
				t.Fatalf("expected handled=true and non-nil doc")
			}
			if doc.ImageMime != tc.mime {
				t.Fatalf("mime = %q, want %q", doc.ImageMime, tc.mime)
			}
			got, err := base64.StdEncoding.DecodeString(doc.ImageData)
			if err != nil || !bytes.Equal(got, tc.raw) {
				t.Fatalf("decoded image mismatch: err=%v len=%d", err, len(got))
			}
		})
	}
}

func TestDecodeImageEdgeCases(t *testing.T) {
	// Fake extension with text content -> handled=false so caller falls back to text decode
	doc, handled, err := DecodeImage("/srv/fake.png", strings.NewReader("plain text file"), 15)
	if err != nil || handled || doc != nil {
		t.Fatalf("expected fake png fallback: doc=%v handled=%v err=%v", doc, handled, err)
	}

	// SVG is intentionally text-editable, not binary image
	if mime := ImageExtMime("/srv/icon.svg"); mime != "" {
		t.Fatalf("expected empty ImageExtMime for svg, got %q", mime)
	}

	// Over 4 MiB limit returns unsupported message
	doc, handled, err = DecodeImage("/srv/huge.png", bytes.NewReader(nil), ImageLimit+1)
	if err != nil || !handled || doc == nil {
		t.Fatalf("expected handled oversized doc: doc=%v handled=%v err=%v", doc, handled, err)
	}
	if !strings.Contains(doc.Unsupported, "4 MiB") {
		t.Fatalf("expected 4 MiB warning, got %q", doc.Unsupported)
	}
}
