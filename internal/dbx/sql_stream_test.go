package dbx

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func gzipScript(t *testing.T, s string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := io.WriteString(w, s); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSQLProgressSourceUnits(t *testing.T) {
	const plain = "SELECT 1;\n"
	expanded := strings.Repeat(plain, 1000)
	gbk, err := simplifiedchinese.GB18030.NewEncoder().String("SELECT '中文';\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		raw       []byte
		decoded   string
		converted bool
	}{
		{"gzip", gzipScript(t, expanded), expanded, true},
		{"gbk", []byte(gbk), "SELECT '中文';\n", true},
		{"gbk-gzip", gzipScript(t, gbk), "SELECT '中文';\n", true},
		{"bom-gzip", gzipScript(t, "\uFEFF"+plain), plain, true},
		{"bom", []byte("\uFEFF" + plain), plain, false},
		{"utf8", []byte(plain), plain, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := openSQLReader(bytes.NewReader(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if r.gz != nil {
				defer r.gz.Close()
			}
			buf, err := io.ReadAll(r)
			if err != nil || string(buf) != tc.decoded || r.transformed != tc.converted {
				t.Fatalf("解码失败 %v", err)
			}
			size, read := int64(len(tc.raw)), r.bom+int64(len(buf))
			for _, complete := range []bool{false, true} {
				done, total := r.progress(read-1, size, read, complete)
				if complete && (total != read || done != total) || !complete && (done != read-1 || tc.converted && total != 0 || !tc.converted && total != size) {
					t.Fatalf("complete=%v 进度 %d/%d，物理 %d 解析 %d", complete, done, total, size, read)
				}
			}
		})
	}
}

func TestSQLReadErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		err         error
		code, label string
	}{
		{errMissingCopyEnd, "copy-end", `COPY 数据缺少结束标记 \.`},
		{io.ErrUnexpectedEOF, "truncated", "截断"},
		{gzip.ErrHeader, "gzip", "gzip"},
		{gzip.ErrChecksum, "gzip", "校验"},
		{context.Canceled, "canceled", "取消"},
		{context.DeadlineExceeded, "timeout", "超时"},
		{errors.New("PRIVATE"), "read", "读取或解析"},
	} {
		e := &ImportSQLStoppedError{Result: ImportResult{Stopped: true, Stmts: 2, LastSuccessfulStatement: 1}, Cause: fmt.Errorf("PRIVATE: %w", tc.err)}
		d := e.JSONDetail()
		raw, err := json.Marshal(d)
		if err != nil || !errors.Is(e, tc.err) || strings.Contains(e.Error()+string(raw), "PRIVATE") || !strings.Contains(e.Error(), tc.label) || d["stopReason"] != tc.code || d["lastSuccessfulStatement"] != int64(1) {
			t.Fatalf("分类 %s: %v %s", tc.code, e, raw)
		}
	}
}

func TestSQLReadFailureDuringProbeAndCopy(t *testing.T) {
	fault := errors.New("PRIVATE read error")
	for _, head := range []string{"", "S", "SELECT 1;"} {
		r, err := openSQLReader(io.MultiReader(strings.NewReader(head), iotest.ErrReader(fault)))
		if !errors.Is(err, fault) || r != nil {
			t.Fatalf("文件头读错未中止 %v", err)
		}
	}
	for _, keepGoing := range []bool{true, false} {
		input := io.MultiReader(strings.NewReader("SELECT 1;\nCOPY t FROM stdin;\n123\n"), iotest.ErrReader(fault))
		var read int64
		ran := 0
		err := eachStatementWithCopy(t.Context(), Postgres, input, 3, &read, func(stmts []string, _ []int64) bool {
			ran += len(stmts)
			return true
		}, func(_ string, data io.Reader, _ func() int64) bool {
			if _, err := io.Copy(io.Discard, data); !errors.Is(err, fault) {
				t.Fatalf("COPY 原因丢失 %v", err)
			}
			return keepGoing
		})
		if !errors.Is(err, fault) || ran != 1 {
			t.Fatalf("原始 I/O 错误被覆盖或继续执行：%v，语句 %d", err, ran)
		}
	}
}

func TestSQLCopyMissingTerminator(t *testing.T) {
	for _, suffix := range []string{"", "1", "1\n"} {
		for _, chunk := range []int{3, 1024} {
			var read int64
			err := eachStatementWithCopy(t.Context(), Postgres, strings.NewReader("COPY t FROM stdin;\n"+suffix), chunk, &read,
				func([]string, []int64) bool { t.Fatal("COPY 被当作普通 SQL"); return false },
				func(_ string, r io.Reader, _ func() int64) bool { _, _ = io.Copy(io.Discard, r); return false })
			if !errors.Is(err, errMissingCopyEnd) {
				t.Fatalf("chunk %d suffix %q: %v", chunk, suffix, err)
			}
		}
	}
}

func TestSQLDamagedGzipIsNotEOF(t *testing.T) {
	for _, length := range []int{10, 1200000} {
		for _, checksum := range []bool{true, false} {
			src := gzipScript(t, "-- "+strings.Repeat("x", length)+"\nSELECT 1;")
			want := io.ErrUnexpectedEOF
			if checksum {
				src[len(src)-8] ^= 1
				want = gzip.ErrChecksum
			} else {
				src = src[:len(src)-3]
			}
			r, err := openSQLReader(bytes.NewReader(src))
			if err == nil {
				var read int64
				err = eachStatement(t.Context(), MySQL, r, 1<<20, &read, func([]string, []int64) bool { t.Fatal("执行了损坏的尾块"); return false })
				r.gz.Close()
			}
			if !errors.Is(err, want) {
				t.Fatalf("length=%d want=%v got=%v", length, want, err)
			}
		}
	}
}
